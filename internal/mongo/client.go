package mongo

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options is a parsed connection string.
type Options struct {
	Hosts       []string // host:port
	Username    string
	Password    string
	AuthSource  string
	Mechanism   string // SCRAM-SHA-256, SCRAM-SHA-1, or empty to negotiate
	Database    string // from the path of the URI
	TLS         bool
	TLSInsecure bool
	TLSCAFile   string
	Timeout     time.Duration
}

// lookupSRV and lookupTXT resolve mongodb+srv:// names; variables for tests.
var (
	lookupSRV = net.LookupSRV
	lookupTXT = net.LookupTXT
)

// ParseURI reads mongodb:// and mongodb+srv:// connection strings.
func ParseURI(uri string) (*Options, error) {
	srv := strings.HasPrefix(uri, "mongodb+srv://")
	if !srv && !strings.HasPrefix(uri, "mongodb://") {
		return nil, fmt.Errorf("a MongoDB URI starts with mongodb:// or mongodb+srv://")
	}
	rest := uri[strings.Index(uri, "://")+3:]
	o := &Options{Timeout: 10 * time.Second}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		cred := rest[:at]
		rest = rest[at+1:]
		u, p, _ := strings.Cut(cred, ":")
		var err error
		if o.Username, err = url.PathUnescape(u); err != nil {
			return nil, fmt.Errorf("bad username in the URI")
		}
		if o.Password, err = url.PathUnescape(p); err != nil {
			return nil, fmt.Errorf("bad password in the URI")
		}
	}
	hostPart, pathPart, _ := strings.Cut(rest, "/")
	dbPart, query, _ := strings.Cut(pathPart, "?")
	if q2, ok := strings.CutPrefix(hostPart, "?"); ok { // mongodb://host?x (no slash)
		hostPart, query = "", q2
	} else if h, q, ok := strings.Cut(hostPart, "?"); ok {
		hostPart, query = h, q
	}
	o.Database, _ = url.PathUnescape(dbPart)
	opts, err := url.ParseQuery(query)
	if err != nil {
		return nil, fmt.Errorf("bad options in the URI: %v", err)
	}
	if srv {
		o.TLS = true
		_, addrs, err := lookupSRV("mongodb", "tcp", hostPart)
		if err != nil {
			return nil, fmt.Errorf("SRV lookup of %s: %v", hostPart, err)
		}
		for _, a := range addrs {
			o.Hosts = append(o.Hosts, net.JoinHostPort(strings.TrimSuffix(a.Target, "."), strconv.Itoa(int(a.Port))))
		}
		if txts, err := lookupTXT(hostPart); err == nil {
			for _, t := range txts {
				if extra, err := url.ParseQuery(t); err == nil {
					for k, v := range extra {
						if _, set := opts[k]; !set {
							opts[k] = v
						}
					}
				}
			}
		}
	} else {
		for _, h := range strings.Split(hostPart, ",") {
			if h = strings.TrimSpace(h); h == "" {
				continue
			}
			if _, _, err := net.SplitHostPort(h); err != nil {
				h = net.JoinHostPort(strings.Trim(h, "[]"), "27017")
			}
			o.Hosts = append(o.Hosts, h)
		}
	}
	if len(o.Hosts) == 0 {
		return nil, fmt.Errorf("no host in the MongoDB URI")
	}
	for k, vs := range opts {
		v := vs[len(vs)-1]
		switch strings.ToLower(k) {
		case "authsource":
			o.AuthSource = v
		case "authmechanism":
			o.Mechanism = strings.ToUpper(v)
		case "tls", "ssl":
			o.TLS = v == "true"
		case "tlsinsecure", "tlsallowinvalidcertificates":
			o.TLSInsecure = v == "true"
		case "tlscafile":
			o.TLSCAFile = v
		case "connecttimeoutms":
			if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
				o.Timeout = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if o.AuthSource == "" {
		o.AuthSource = o.Database
		if o.AuthSource == "" {
			o.AuthSource = "admin"
		}
	}
	if o.Mechanism != "" && o.Mechanism != "SCRAM-SHA-256" && o.Mechanism != "SCRAM-SHA-1" {
		return nil, fmt.Errorf("authMechanism %s is not supported (SCRAM-SHA-256 and SCRAM-SHA-1 are)", o.Mechanism)
	}
	return o, nil
}

// Client is one connection to the primary of a deployment.
type Client struct {
	opt *Options

	mu      sync.Mutex
	conn    net.Conn
	rd      *bufio.Reader
	reqID   int32
	maxBSON int
	maxMsg  int
	maxDocs int
}

// New makes a client; it connects on first use.
func New(opt *Options) *Client { return &Client{opt: opt} }

// Close drops the connection.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop()
}

func (c *Client) drop() {
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}

func (c *Client) dial(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: c.opt.Timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	if c.opt.TLS {
		host, _, _ := net.SplitHostPort(addr)
		cfg := &tls.Config{ServerName: host, InsecureSkipVerify: c.opt.TLSInsecure}
		if c.opt.TLSCAFile != "" {
			pem, err := os.ReadFile(c.opt.TLSCAFile)
			if err != nil {
				conn.Close()
				return err
			}
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(pem)
			cfg.RootCAs = pool
		}
		tc := tls.Client(conn, cfg)
		tc.SetDeadline(time.Now().Add(c.opt.Timeout))
		if err := tc.Handshake(); err != nil {
			conn.Close()
			return err
		}
		conn = tc
	}
	c.conn, c.rd = conn, bufio.NewReader(conn)
	return nil
}

// connect finds the writable primary and authenticates.
func (c *Client) connect(ctx context.Context) error {
	tried := map[string]bool{}
	queue := append([]string(nil), c.opt.Hosts...)
	var last error
	for len(queue) > 0 {
		addr := queue[0]
		queue = queue[1:]
		if tried[addr] {
			continue
		}
		tried[addr] = true
		if err := c.dial(ctx, addr); err != nil {
			last = err
			continue
		}
		hello := D{{"hello", int32(1)}, {"client", D{{"driver", D{{"name", "vitals"}, {"version", "1"}}}, {"os", D{{"type", "linux"}}}}}}
		if c.opt.Username != "" && c.opt.Mechanism == "" {
			hello = append(hello, E{"saslSupportedMechs", c.opt.AuthSource + "." + c.opt.Username})
		}
		hello = append(hello, E{"$db", "admin"})
		r, err := c.command(hello)
		if err != nil {
			c.drop()
			last = err
			continue
		}
		if r["isWritablePrimary"] != true && r["ismaster"] != true {
			if p, ok := r["primary"].(string); ok && p != "" {
				queue = append([]string{p}, queue...)
			}
			c.drop()
			last = fmt.Errorf("%s is not the primary", addr)
			continue
		}
		c.maxBSON, c.maxMsg, c.maxDocs = int(num(r["maxBsonObjectSize"])), int(num(r["maxMessageSizeBytes"])), int(num(r["maxWriteBatchSize"]))
		if c.maxBSON <= 0 {
			c.maxBSON = 16 << 20
		}
		if c.maxDocs <= 0 {
			c.maxDocs = 100000
		}
		if c.opt.Username != "" {
			mech := c.opt.Mechanism
			if mech == "" {
				mech = "SCRAM-SHA-1"
				if ms, ok := r["saslSupportedMechs"].([]any); ok {
					for _, m := range ms {
						if m == "SCRAM-SHA-256" {
							mech = "SCRAM-SHA-256"
						}
					}
				}
			}
			if err := c.auth(mech); err != nil {
				c.drop()
				return fmt.Errorf("authentication: %v", err)
			}
		}
		return nil
	}
	if last == nil {
		last = fmt.Errorf("no host to connect to")
	}
	return last
}

// command sends one OP_MSG and returns the reply's body, failing on ok: 0.
func (c *Client) command(cmd D) (map[string]any, error) {
	body, err := Marshal(cmd)
	if err != nil {
		return nil, err
	}
	c.reqID++
	msg := make([]byte, 0, len(body)+21)
	msg = binary.LittleEndian.AppendUint32(msg, uint32(len(body)+21))
	msg = binary.LittleEndian.AppendUint32(msg, uint32(c.reqID))
	msg = binary.LittleEndian.AppendUint32(msg, 0)
	msg = binary.LittleEndian.AppendUint32(msg, 2013) // OP_MSG
	msg = binary.LittleEndian.AppendUint32(msg, 0)    // flags
	msg = append(msg, 0)                              // section kind 0: body
	msg = append(msg, body...)
	c.conn.SetDeadline(time.Now().Add(c.opt.Timeout + 20*time.Second))
	if _, err := c.conn.Write(msg); err != nil {
		return nil, err
	}
	r, err := ReadMessage(c.rd)
	if err != nil {
		return nil, err
	}
	if num(r["ok"]) != 1 {
		return r, fmt.Errorf("%v (code %v)", r["errmsg"], r["code"])
	}
	return r, nil
}

// ReadMessage reads one OP_MSG and returns its body document.
func ReadMessage(rd io.Reader) (map[string]any, error) {
	var hdr [16]byte
	if _, err := io.ReadFull(rd, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.LittleEndian.Uint32(hdr[:]))
	if n < 21 || n > 64<<20 {
		return nil, fmt.Errorf("bad message length %d", n)
	}
	if op := binary.LittleEndian.Uint32(hdr[12:]); op != 2013 {
		return nil, fmt.Errorf("unexpected opcode %d", op)
	}
	b := make([]byte, n-16)
	if _, err := io.ReadFull(rd, b); err != nil {
		return nil, err
	}
	flags := binary.LittleEndian.Uint32(b)
	b = b[4:]
	if flags&1 != 0 { // checksum present
		b = b[:len(b)-4]
	}
	var body map[string]any
	for len(b) > 0 {
		kind := b[0]
		b = b[1:]
		switch kind {
		case 0:
			d, used, err := readDoc(b)
			if err != nil {
				return nil, err
			}
			body = d
			b = b[used:]
		case 1:
			if len(b) < 4 {
				return nil, fmt.Errorf("short section")
			}
			sz := int(binary.LittleEndian.Uint32(b))
			if sz > len(b) {
				return nil, fmt.Errorf("bad section size")
			}
			b = b[sz:]
		default:
			return nil, fmt.Errorf("unknown section kind %d", kind)
		}
	}
	if body == nil {
		return nil, fmt.Errorf("reply has no body")
	}
	return body, nil
}

// ---- SCRAM (RFC 5802, RFC 7677) ----

// Scram is one client side of a SCRAM exchange.
type Scram struct {
	hash     func() hash.Hash
	user     string
	password string // already prepared (SCRAM-SHA-1: MongoDB's MD5 digest)
	nonce    string
	first    string // client-first-message-bare
	authMsg  string
	salted   []byte
}

// NewScram starts an exchange; nonce is random when empty.
func NewScram(mech, user, password, nonce string) (*Scram, error) {
	s := &Scram{user: user, nonce: nonce}
	switch mech {
	case "SCRAM-SHA-256":
		s.hash, s.password = sha256.New, password
	case "SCRAM-SHA-1":
		s.hash = sha1.New
		sum := md5.Sum([]byte(user + ":mongo:" + password))
		s.password = hex.EncodeToString(sum[:])
	default:
		return nil, fmt.Errorf("unknown mechanism %s", mech)
	}
	if s.nonce == "" {
		b := make([]byte, 24)
		rand.Read(b)
		s.nonce = base64.StdEncoding.EncodeToString(b)
	}
	name := strings.NewReplacer("=", "=3D", ",", "=2C").Replace(user)
	s.first = "n=" + name + ",r=" + s.nonce
	return s, nil
}

// ClientFirst is the first message.
func (s *Scram) ClientFirst() string { return "n,," + s.first }

func (s *Scram) hmac(key []byte, msg string) []byte {
	m := hmac.New(s.hash, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

// ClientFinal answers the server's first message.
func (s *Scram) ClientFinal(serverFirst string) (string, error) {
	var nonce, salt string
	iter := 0
	for _, kv := range strings.Split(serverFirst, ",") {
		if len(kv) < 2 || kv[1] != '=' {
			continue
		}
		switch kv[0] {
		case 'r':
			nonce = kv[2:]
		case 's':
			salt = kv[2:]
		case 'i':
			iter, _ = strconv.Atoi(kv[2:])
		case 'e':
			return "", fmt.Errorf("server: %s", kv[2:])
		}
	}
	if !strings.HasPrefix(nonce, s.nonce) || len(nonce) == len(s.nonce) {
		return "", fmt.Errorf("the server's nonce does not extend ours")
	}
	if iter < 4096 {
		return "", fmt.Errorf("too few iterations (%d)", iter)
	}
	saltB, err := base64.StdEncoding.DecodeString(salt)
	if err != nil {
		return "", fmt.Errorf("bad salt")
	}
	s.salted, err = pbkdf2.Key(s.hash, s.password, saltB, iter, s.hash().Size())
	if err != nil {
		return "", err
	}
	withoutProof := "c=biws,r=" + nonce
	s.authMsg = s.first + "," + serverFirst + "," + withoutProof
	clientKey := s.hmac(s.salted, "Client Key")
	h := s.hash()
	h.Write(clientKey)
	stored := h.Sum(nil)
	sig := s.hmac(stored, s.authMsg)
	proof := make([]byte, len(clientKey))
	for i := range proof {
		proof[i] = clientKey[i] ^ sig[i]
	}
	return withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof), nil
}

// Verify checks the server's final message, proving it knows the password.
func (s *Scram) Verify(serverFinal string) error {
	if e, ok := strings.CutPrefix(serverFinal, "e="); ok {
		return fmt.Errorf("server: %s", e)
	}
	v, ok := strings.CutPrefix(serverFinal, "v=")
	if !ok {
		return fmt.Errorf("unexpected server final message")
	}
	want := base64.StdEncoding.EncodeToString(s.hmac(s.hmac(s.salted, "Server Key"), s.authMsg))
	if !hmac.Equal([]byte(v), []byte(want)) {
		return fmt.Errorf("the server's signature is wrong")
	}
	return nil
}

func (c *Client) auth(mech string) error {
	s, err := NewScram(mech, c.opt.Username, c.opt.Password, "")
	if err != nil {
		return err
	}
	db := c.opt.AuthSource
	r, err := c.command(D{{"saslStart", int32(1)}, {"mechanism", mech}, {"payload", Binary{Data: []byte(s.ClientFirst())}},
		{"autoAuthorize", int32(1)}, {"options", D{{"skipEmptyExchange", true}}}, {"$db", db}})
	if err != nil {
		return err
	}
	cid := r["conversationId"]
	pl, _ := r["payload"].(Binary)
	final, err := s.ClientFinal(string(pl.Data))
	if err != nil {
		return err
	}
	r, err = c.command(D{{"saslContinue", int32(1)}, {"conversationId", cid}, {"payload", Binary{Data: []byte(final)}}, {"$db", db}})
	if err != nil {
		return err
	}
	pl, _ = r["payload"].(Binary)
	if err := s.Verify(string(pl.Data)); err != nil {
		return err
	}
	for i := 0; r["done"] != true && i < 2; i++ {
		if r, err = c.command(D{{"saslContinue", int32(1)}, {"conversationId", cid}, {"payload", Binary{}}, {"$db", db}}); err != nil {
			return err
		}
	}
	return nil
}

// Insert writes documents to db.coll, in as many commands as the server's
// limits need. It returns how many were inserted.
func (c *Client) Insert(ctx context.Context, db, coll string, docs []D) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		if err := c.connect(ctx); err != nil {
			return 0, err
		}
	}
	total := 0
	limit := c.maxBSON - 16<<10
	for len(docs) > 0 {
		var batch []D
		size := 0
		for len(docs) > 0 && len(batch) < c.maxDocs {
			enc, err := Marshal(docs[0])
			if err != nil {
				return total, err
			}
			if len(batch) > 0 && size+len(enc)+16 > limit {
				break
			}
			size += len(enc) + 16
			batch = append(batch, docs[0])
			docs = docs[1:]
		}
		r, err := c.command(D{{"insert", coll}, {"documents", batch}, {"ordered", false}, {"$db", db}})
		if err != nil {
			c.drop()
			return total, err
		}
		total += int(num(r["n"]))
		if we, ok := r["writeErrors"].([]any); ok && len(we) > 0 {
			first, _ := we[0].(map[string]any)
			return total, fmt.Errorf("%d documents not written: %v", len(we), first["errmsg"])
		}
	}
	return total, nil
}
