package export

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vitals/internal/mongo"
)

var samples = []Sample{
	{Host: "g1", Hostname: "web1", Chart: "disk.sda", Context: "disk.io", Family: "sda", Dim: "reads", Units: "KiB/s", T: 1700000000, V: 12.5,
		Labels: map[string]string{"device": "sda", "_alg": "x"}},
	{Host: "g1", Hostname: "web1", Chart: "disk.sda", Context: "disk.io", Family: "sda", Dim: "writes", Units: "KiB/s", T: 1700000000, V: -3,
		Labels: map[string]string{"device": "sda"}},
}

// tcpSink accepts connections and returns what they sent, line by line.
func tcpSink(t *testing.T) (string, func() []string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var lines []string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				mu.Lock()
				lines = append(lines, sc.Text())
				mu.Unlock()
			}
			c.Close()
		}
	}()
	return ln.Addr().String(), func() []string {
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func TestGraphiteAndJSONLines(t *testing.T) {
	addr, got := tcpSink(t)
	x := New(nil, Config{Type: "graphite", Destination: addr, SendLabels: true})
	if err := x.send(samples); err != nil {
		t.Fatal(err)
	}
	l := got()
	if len(l) != 2 || l[0] != "vitals.web1.disk_sda.reads;device=sda 12.5 1700000000" {
		t.Errorf("graphite: %q", l)
	}

	addr2, got2 := tcpSink(t)
	x = New(nil, Config{Type: "json", Destination: addr2})
	if err := x.send(samples); err != nil {
		t.Fatal(err)
	}
	l = got2()
	var rec map[string]any
	if len(l) != 2 || json.Unmarshal([]byte(l[1]), &rec) != nil || rec["dimension"] != "writes" || rec["value"] != -3.0 {
		t.Errorf("json lines: %q", l)
	}
}

func TestHTTPVariantsAndBuffering(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	fail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if fail {
			w.WriteHeader(503)
			return
		}
		bodies = append(bodies, string(b))
	}))
	defer srv.Close()
	x := New(nil, Config{Type: "graphite", Destination: srv.URL + "/graphite", BufferOnFailures: 2})
	x.cycle(samples[:1])
	x.cycle(samples[1:])
	x.cycle(samples[:1]) // a third failure: the oldest cycle is dropped
	if st := x.Stats(); st.Lost != 1 || len(x.pending) != 2 {
		t.Errorf("after failures: %+v pending %d", st, len(x.pending))
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	x.cycle(samples[1:])
	if len(bodies) != 1 || strings.Count(bodies[0], "\n") != 3 || len(x.pending) != 0 {
		t.Errorf("buffered samples were not sent with the next cycle: %q", bodies)
	}
	if !strings.HasPrefix(bodies[0], "vitals.web1.disk_sda.writes -3 ") {
		t.Errorf("order: %q", bodies[0])
	}
}

func TestKinesis(t *testing.T) {
	var got map[string]any
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header.Clone()
		json.NewDecoder(r.Body).Decode(&got)
		json.NewEncoder(w).Encode(map[string]any{"FailedRecordCount": 0, "Records": []any{map[string]string{"SequenceNumber": "1"}}})
	}))
	defer srv.Close()
	x := New(nil, Config{Type: "kinesis", Destination: srv.URL, Stream: "metrics", Region: "eu-west-1", AccessKey: "AKID", SecretKey: "secret"})
	if err := x.send(samples); err != nil {
		t.Fatal(err)
	}
	if hdr.Get("X-Amz-Target") != "Kinesis_20131202.PutRecords" || !strings.Contains(hdr.Get("Authorization"), "Credential=AKID/") ||
		!strings.Contains(hdr.Get("Authorization"), "/eu-west-1/kinesis/aws4_request") {
		t.Errorf("headers: %v", hdr)
	}
	recs := got["Records"].([]any)
	data, _ := base64.StdEncoding.DecodeString(recs[0].(map[string]any)["Data"].(string))
	if got["StreamName"] != "metrics" || strings.Count(string(data), "\n") != 2 || !strings.Contains(string(data), `"dimension":"reads"`) {
		t.Errorf("records: %v / %s", got, data)
	}
}

func TestPubSub(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	var published map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			json.NewEncoder(w).Encode(map[string]any{"access_token": "tok123", "expires_in": 3600})
		case "/v1/projects/proj/topics/vitals:publish":
			auth = r.Header.Get("Authorization")
			json.NewDecoder(r.Body).Decode(&published)
			w.Write([]byte(`{"messageIds":["1"]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	sa, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "x@proj.iam.gserviceaccount.com", "project_id": "proj",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "token_uri": srv.URL + "/token"})
	path := filepath.Join(t.TempDir(), "sa.json")
	os.WriteFile(path, sa, 0o600)
	x := New(nil, Config{Type: "pubsub", Destination: srv.URL, Topic: "vitals", CredentialsFile: path})
	if err := x.send(samples); err != nil {
		t.Fatal(err)
	}
	msgs, _ := published["messages"].([]any)
	if auth != "Bearer tok123" || len(msgs) != 1 {
		t.Fatalf("auth %q, published %v", auth, published)
	}
	data, _ := base64.StdEncoding.DecodeString(msgs[0].(map[string]any)["data"].(string))
	if strings.Count(string(data), "\n") != 2 {
		t.Errorf("data %s", data)
	}
}

func TestMongoDB(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	docs := make(chan []any, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		rd := bufio.NewReader(c)
		for {
			cmd, err := mongo.ReadMessage(rd)
			if err != nil {
				return
			}
			var reply mongo.D
			if cmd["hello"] != nil {
				reply = mongo.Doc("isWritablePrimary", true, "ok", 1.0)
			} else {
				if cmd["insert"] != "samples" || cmd["$db"] != "ops" {
					reply = mongo.Doc("ok", 0.0, "errmsg", "wrong namespace")
				} else {
					d := cmd["documents"].([]any)
					docs <- d
					reply = mongo.Doc("n", int32(len(d)), "ok", 1.0)
				}
			}
			body, _ := mongo.Marshal(reply)
			msg := binary.LittleEndian.AppendUint32(nil, uint32(len(body)+21))
			msg = binary.LittleEndian.AppendUint32(msg, 1)
			msg = binary.LittleEndian.AppendUint32(msg, 1)
			msg = binary.LittleEndian.AppendUint32(msg, 2013)
			msg = binary.LittleEndian.AppendUint32(msg, 0)
			c.Write(append(append(msg, 0), body...))
		}
	}()
	x := New(nil, Config{Type: "mongodb", Destination: "mongodb://" + ln.Addr().String() + "/ops", Collection: "samples", SendLabels: true})
	if err := x.send(samples); err != nil {
		t.Fatal(err)
	}
	d := <-docs
	first := d[0].(map[string]any)
	if len(d) != 2 || first["dimension"] != "reads" || first["value"] != 12.5 || first["timestamp"] != int64(1700000000) ||
		first["labels"].(map[string]any)["device"] != "sda" || !first["time"].(time.Time).Equal(time.Unix(1700000000, 0)) {
		t.Errorf("documents: %v", d)
	}
}
