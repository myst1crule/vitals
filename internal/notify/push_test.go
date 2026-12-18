package notify

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"vitals/internal/health"
	"vitals/internal/webpush"
)

type memPush struct {
	mu   sync.Mutex
	devs []PushDevice
}

func (m *memPush) PushDevices() []PushDevice {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]PushDevice(nil), m.devs...)
}

func (m *memPush) PutPushDevice(d PushDevice) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.devs {
		if m.devs[i].ID == d.ID {
			m.devs[i] = d
			return nil
		}
	}
	m.devs = append(m.devs, d)
	return nil
}

func (m *memPush) DeletePushDevice(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.devs[:0]
	for _, d := range m.devs {
		if d.ID != id {
			out = append(out, d)
		}
	}
	m.devs = out
	return nil
}

func device(t *testing.T, id, user, endpoint, alerts, hosts string) PushDevice {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	rand.Read(auth)
	enc := base64.RawURLEncoding.EncodeToString
	return PushDevice{ID: id, User: user, Name: id, Endpoint: endpoint, P256dh: enc(k.PublicKey().Bytes()), Auth: enc(auth), Alerts: alerts, Hosts: hosts}
}

func TestPusher(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]http.Header{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], r.Header.Clone())
		mu.Unlock()
		if len(b) < 86 || !strings.HasPrefix(r.Header.Get("Authorization"), "vapid t=") {
			w.WriteHeader(400)
			return
		}
		if r.URL.Path == "/gone" {
			w.WriteHeader(http.StatusGone)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	st := &memPush{}
	for _, d := range []PushDevice{
		device(t, "all", "ann", srv.URL+"/all", "all", ""),
		device(t, "crit", "ann", srv.URL+"/crit", "critical", ""),
		device(t, "off", "ann", srv.URL+"/off", "off", ""),
		device(t, "db", "bob", srv.URL+"/db", "all", "db*"),
		device(t, "gone", "bob", srv.URL+"/gone", "all", ""),
		device(t, "disabled", "eve", srv.URL+"/disabled", "all", ""),
	} {
		st.PutPushDevice(d)
	}
	keys, _ := webpush.GenerateKeys()
	d := New(func() []Channel { return nil }, "")
	p := NewPusher(st, keys, "mailto:ops@example.com", d)
	p.sender.Client = srv.Client()
	p.Allowed = func(u string) bool { return u != "eve" }

	ev := func(host, old, st string) health.Event {
		return health.Event{When: time.Now().Unix(), Alert: "cpu_busy", Hostname: host, Host: "g-" + host, Chart: "system.cpu", Instance: "g|system.cpu|cpu_busy",
			OldStatus: old, Status: st, ValueStr: "97%", Summary: "CPU is busy"}
	}
	for _, e := range []health.Event{ev("web1", "CLEAR", "WARNING"), ev("web1", "WARNING", "CRITICAL"), ev("db1", "CRITICAL", "CLEAR")} {
		p.Notify(e)
	}
	want := map[string]int{"/all": 3, "/crit": 2, "/db": 1, "/gone": 1}
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		done := len(got["/all"]) == 3 && len(got["/crit"]) == 2 && len(got["/db"]) == 1 && len(got["/gone"]) >= 1
		mu.Unlock()
		if done || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	for path, n := range want {
		if len(got[path]) != n {
			t.Errorf("%s got %d pushes, want %d", path, len(got[path]), n)
		}
	}
	if len(got["/off"]) != 0 || len(got["/disabled"]) != 0 {
		t.Errorf("pushed to a device that is off or to a disabled user: %v", got)
	}
	urg := []string{}
	for _, h := range got["/all"] {
		urg = append(urg, h.Get("Urgency"))
	}
	mu.Unlock()
	if strings.Count(strings.Join(urg, ","), "high") != 1 {
		t.Errorf("urgencies %v, want one high (the critical)", urg)
	}
	// the expired subscription was removed after its first push
	for _, dv := range st.PushDevices() {
		if dv.ID == "gone" {
			t.Error("gone device kept")
		}
		if dv.ID == "all" && dv.LastSent == 0 {
			t.Error("last_sent not recorded")
		}
	}
	hist := d.History()
	gone := false
	for _, h := range hist {
		if h.Type == "push" && strings.Contains(h.Error, "device removed") {
			gone = true
		}
	}
	if len(hist) < 7 || !gone {
		t.Errorf("history: %+v", hist)
	}

	// a test push waits for the push service
	devs := st.PushDevices()
	if err := p.Test(devs[0]); err != nil {
		t.Errorf("test push: %v", err)
	}
	bad := device(t, "bad", "ann", srv.URL+"/gone", "all", "")
	if err := p.Test(bad); err == nil {
		t.Error("test push to a gone endpoint succeeded")
	}
}

func TestPushPayload(t *testing.T) {
	var m pushMessage
	e := health.Event{When: 100, Alert: "disk_space_usage", Hostname: "db1", Host: "g2", Instance: "g2|disk_space./|disk_space_usage", OldStatus: "WARNING",
		Status: "CRITICAL", ValueStr: "97%", Summary: "Disk / is almost full", Info: strings.Repeat("x", 5000), Duration: 300}
	b := pushPayload(e, false)
	if len(b) > webpush.MaxPayload {
		t.Fatalf("payload of %d bytes", len(b))
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.Title, "disk_space_usage on db1") || !strings.HasPrefix(m.Body, "Disk / is almost full\n") ||
		!strings.HasSuffix(m.Body, "…") || m.Tag != e.Instance || m.URL != "./#/alerts?host=g2&alert=disk_space_usage" {
		t.Errorf("message %+v", m)
	}
	e.Info = ""
	json.Unmarshal(pushPayload(e, false), &m)
	if !strings.Contains(m.Body, "Was warning for 5m0s.") {
		t.Errorf("body %q", m.Body)
	}
	var nilPusher *Pusher
	nilPusher.Notify(e) // no pusher configured
}
