package mongo

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"
)

// RFC 7677, section 3.
func TestScramSHA256Vector(t *testing.T) {
	s, _ := NewScram("SCRAM-SHA-256", "user", "pencil", "rOprNGfwEbeRWgbNEkqO")
	if s.ClientFirst() != "n,,n=user,r=rOprNGfwEbeRWgbNEkqO" {
		t.Fatal(s.ClientFirst())
	}
	final, err := s.ClientFinal("r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096")
	if err != nil {
		t.Fatal(err)
	}
	if want := "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="; final != want {
		t.Errorf("client final\n got %s\nwant %s", final, want)
	}
	if err := s.Verify("v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="); err != nil {
		t.Error(err)
	}
	if s.Verify("v=AAAA") == nil {
		t.Error("a wrong server signature was accepted")
	}
}

// The SCRAM-SHA-1 example of MongoDB's authentication specification, where
// the password is first digested as MD5("user:mongo:pencil").
func TestScramSHA1MongoVector(t *testing.T) {
	s, _ := NewScram("SCRAM-SHA-1", "user", "pencil", "fyko+d2lbbFgONRv9qkxdawL")
	final, err := s.ClientFinal("r=fyko+d2lbbFgONRv9qkxdawLHo+Vgk7qvUOKUwuWLIWg4l/9SraGMHEE,s=rQ9ZY3MntBeuP3E1TDVC4w==,i=10000")
	if err != nil {
		t.Fatal(err)
	}
	if want := "c=biws,r=fyko+d2lbbFgONRv9qkxdawLHo+Vgk7qvUOKUwuWLIWg4l/9SraGMHEE,p=MC2T8BvbmWRckDw8oWl5IVghwCY="; final != want {
		t.Errorf("client final\n got %s\nwant %s", final, want)
	}
	if err := s.Verify("v=UMWeI25JD1yNYZRMpZ4VHvhZ9e0="); err != nil {
		t.Error(err)
	}
}

func TestBSONRoundTrip(t *testing.T) {
	now := time.UnixMilli(1700000000123)
	b, err := Marshal(D{{"s", "héllo"}, {"f", 1.5}, {"i", int32(-7)}, {"l", int64(1) << 40}, {"t", true}, {"n", nil},
		{"d", D{{"x", "y"}}}, {"a", []any{"one", int32(2)}}, {"bin", Binary{Subtype: 0, Data: []byte{1, 2}}}, {"when", now},
		{"m", map[string]string{"k": "v"}}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := Unmarshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if m["s"] != "héllo" || m["f"] != 1.5 || m["i"] != int32(-7) || m["l"] != int64(1)<<40 || m["t"] != true || m["n"] != nil {
		t.Errorf("scalars: %v", m)
	}
	if m["d"].(map[string]any)["x"] != "y" || m["a"].([]any)[1] != int32(2) || m["m"].(map[string]any)["k"] != "v" {
		t.Errorf("nested: %v", m)
	}
	if bin := m["bin"].(Binary); len(bin.Data) != 2 || !m["when"].(time.Time).Equal(now) {
		t.Errorf("binary/time: %v", m)
	}
	if _, err := Unmarshal(b[:len(b)-3]); err == nil {
		t.Error("a truncated document decoded")
	}
}

func TestParseURI(t *testing.T) {
	o, err := ParseURI("mongodb://us%40er:p%3Ass@db1,db2:27018/metrics?authSource=admin&tls=true&connectTimeoutMS=2000")
	if err != nil {
		t.Fatal(err)
	}
	if o.Username != "us@er" || o.Password != "p:ss" || strings.Join(o.Hosts, " ") != "db1:27017 db2:27018" || o.Database != "metrics" ||
		o.AuthSource != "admin" || !o.TLS || o.Timeout != 2*time.Second {
		t.Errorf("%+v", o)
	}
	lookupSRV = func(service, proto, name string) (string, []*net.SRV, error) {
		return "", []*net.SRV{{Target: "shard-00.example.net.", Port: 27017}}, nil
	}
	lookupTXT = func(name string) ([]string, error) { return []string{"authSource=admin&replicaSet=rs0"}, nil }
	defer func() { lookupSRV, lookupTXT = net.LookupSRV, net.LookupTXT }()
	o, err = ParseURI("mongodb+srv://u:p@cluster0.example.net/")
	if err != nil || o.Hosts[0] != "shard-00.example.net:27017" || !o.TLS || o.AuthSource != "admin" {
		t.Errorf("srv: %+v %v", o, err)
	}
	if _, err := ParseURI("mongodb://h/?authMechanism=GSSAPI"); err == nil {
		t.Error("an unsupported mechanism was accepted")
	}
}

// fakeMongo speaks enough of the protocol for a client: hello, SCRAM-SHA-256
// for user "vitals" / "s3cret", and insert.
func fakeMongo(t *testing.T, inserted chan<- []any) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	salt := []byte("0123456789abcdef")
	salted, _ := pbkdf2.Key(sha256.New, "s3cret", salt, 4096, 32)
	mac := func(k []byte, m string) []byte { h := hmac.New(sha256.New, k); h.Write([]byte(m)); return h.Sum(nil) }
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				rd := bufio.NewReader(conn)
				var first, serverFirst string
				authed := false
				reply := func(doc D) {
					body, _ := Marshal(doc)
					msg := binary.LittleEndian.AppendUint32(nil, uint32(len(body)+21))
					msg = binary.LittleEndian.AppendUint32(msg, 1)
					msg = binary.LittleEndian.AppendUint32(msg, 1)
					msg = binary.LittleEndian.AppendUint32(msg, 2013)
					msg = binary.LittleEndian.AppendUint32(msg, 0)
					msg = append(append(msg, 0), body...)
					conn.Write(msg)
				}
				for {
					cmd, err := ReadMessage(rd)
					if err != nil {
						return
					}
					switch {
					case cmd["hello"] != nil:
						reply(D{{"isWritablePrimary", true}, {"maxBsonObjectSize", int32(16 << 20)}, {"maxWriteBatchSize", int32(3)},
							{"saslSupportedMechs", []any{"SCRAM-SHA-1", "SCRAM-SHA-256"}}, {"ok", 1.0}})
					case cmd["saslStart"] != nil:
						first = strings.TrimPrefix(string(cmd["payload"].(Binary).Data), "n,,")
						cnonce := first[strings.Index(first, "r=")+2:]
						serverFirst = "r=" + cnonce + "SRV,s=" + base64.StdEncoding.EncodeToString(salt) + ",i=4096"
						reply(D{{"conversationId", int32(1)}, {"payload", Binary{Data: []byte(serverFirst)}}, {"done", false}, {"ok", 1.0}})
					case cmd["saslContinue"] != nil:
						final := string(cmd["payload"].(Binary).Data)
						i := strings.Index(final, ",p=")
						authMsg := first + "," + serverFirst + "," + final[:i]
						ck := mac(salted, "Client Key")
						st := sha256.Sum256(ck)
						sig := mac(st[:], authMsg)
						proof, _ := base64.StdEncoding.DecodeString(final[i+3:])
						for k := range proof {
							proof[k] ^= sig[k]
						}
						if p := sha256.Sum256(proof); !hmac.Equal(p[:], st[:]) {
							reply(D{{"ok", 0.0}, {"errmsg", "Authentication failed."}, {"code", int32(18)}})
							continue
						}
						authed = true
						v := "v=" + base64.StdEncoding.EncodeToString(mac(mac(salted, "Server Key"), authMsg))
						reply(D{{"conversationId", int32(1)}, {"payload", Binary{Data: []byte(v)}}, {"done", true}, {"ok", 1.0}})
					case cmd["insert"] != nil:
						if !authed {
							reply(D{{"ok", 0.0}, {"errmsg", "requires authentication"}, {"code", int32(13)}})
							continue
						}
						docs := cmd["documents"].([]any)
						inserted <- docs
						reply(D{{"n", int32(len(docs))}, {"ok", 1.0}})
					default:
						reply(D{{"ok", 0.0}, {"errmsg", "no such command"}})
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func TestInsertWithAuth(t *testing.T) {
	ch := make(chan []any, 10)
	addr := fakeMongo(t, ch)
	o, _ := ParseURI("mongodb://vitals:s3cret@" + addr + "/?authSource=admin")
	c := New(o)
	defer c.Close()
	docs := []D{{{"v", 1.0}}, {{"v", 2.0}}, {{"v", 3.0}}, {{"v", 4.0}}, {{"v", 5.0}}}
	n, err := c.Insert(context.Background(), "netdata", "metrics", docs)
	if err != nil || n != 5 {
		t.Fatalf("inserted %d: %v", n, err)
	}
	// maxWriteBatchSize is 3: two commands
	if a, b := len(<-ch), len(<-ch); a != 3 || b != 2 {
		t.Errorf("batches %d and %d", a, b)
	}

	o2, _ := ParseURI("mongodb://vitals:wrong@" + addr + "/")
	if _, err := New(o2).Insert(context.Background(), "netdata", "metrics", docs); err == nil || !strings.Contains(err.Error(), "Authentication failed") {
		t.Errorf("wrong password: %v", err)
	}
}
