package web

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"vitals/internal/notify"
	"vitals/internal/webpush"
)

func TestPushDevices(t *testing.T) {
	s, _ := ndServer(t, true)
	keys, _ := webpush.GenerateKeys()
	s.Push = notify.NewPusher(s.State, keys, "mailto:ops@example.com", nil)
	h := s.Handler()
	tok := func(user, role string) string {
		secret, _, err := s.Auth.CreateToken("t", role, user)
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}
	ann, bob, admin := tok("ann", "viewer"), tok("bob", "viewer"), tok("root", "admin")
	call := func(method, path, token, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Mobile Safari/537.36")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		b, _ := io.ReadAll(w.Result().Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		return w.Code, m
	}
	k, _ := ecdh.P256().GenerateKey(rand.Reader)
	enc := base64.RawURLEncoding.EncodeToString
	sub := func(endpoint string) string {
		b, _ := json.Marshal(map[string]any{"endpoint": endpoint, "keys": map[string]string{"p256dh": enc(k.PublicKey().Bytes()), "auth": enc(make([]byte, 16))}})
		return string(b)
	}
	const ep = "https://fcm.googleapis.com/fcm/send/abc:123"

	if code, _ := call("GET", "/api/v1/push", "", ""); code != 401 {
		t.Errorf("anonymous: %d", code)
	}
	code, st := call("GET", "/api/v1/push", ann, "")
	if code != 200 || st["public_key"] != keys.Public || len(st["devices"].([]any)) != 0 {
		t.Errorf("status: %d %v", code, st)
	}
	for _, x := range []string{sub("https://evil.example/x"), sub("http://fcm.googleapis.com/fcm/send/x"), sub("https://127.0.0.1/x"),
		`{"endpoint":"` + ep + `","keys":{"p256dh":"xx","auth":"yy"}}`} {
		if code, m := call("POST", "/api/v1/push/devices", ann, x); code != 400 {
			t.Errorf("accepted %s: %d %v", x, code, m)
		}
	}
	code, dev := call("POST", "/api/v1/push/devices", ann, sub(ep))
	if code != 200 || dev["name"] != "Chrome on Android" || dev["alerts"] != "all" || dev["service"] != "fcm.googleapis.com" || dev["user"] != "ann (token t)" {
		t.Fatalf("subscribe: %d %v", code, dev)
	}
	id := dev["id"].(string)
	if code, m := call("POST", "/api/v1/push/devices", ann, `{"id":"`+id+`","alerts":"critical","hosts":"db*","name":"My phone"}`); code != 200 ||
		m["alerts"] != "critical" || m["hosts"] != "db*" || m["name"] != "My phone" {
		t.Errorf("update: %d %v", code, m)
	}
	if code, _ := call("POST", "/api/v1/push/devices", ann, `{"id":"`+id+`","alerts":"sometimes"}`); code != 400 {
		t.Errorf("bad alerts value: %d", code)
	}
	// subscribing again from the same browser updates the device
	if code, m := call("POST", "/api/v1/push/devices", ann, sub(ep)); code != 200 || m["id"] != id || m["alerts"] != "critical" {
		t.Errorf("resubscribe: %d %v", code, m)
	}
	// other users neither see nor change it
	if _, m := call("GET", "/api/v1/push", bob, ""); len(m["devices"].([]any)) != 0 {
		t.Errorf("bob sees %v", m["devices"])
	}
	for _, x := range []struct{ method, path, body string }{
		{"DELETE", "/api/v1/push/devices/" + id, ""},
		{"POST", "/api/v1/push/devices/" + id + "/test", "{}"},
		{"POST", "/api/v1/push/devices", `{"id":"` + id + `","alerts":"off"}`},
	} {
		if code, _ := call(x.method, x.path, bob, x.body); code != 403 {
			t.Errorf("bob %s %s: %d", x.method, x.path, code)
		}
	}
	if code, _ := call("DELETE", "/api/v1/push/devices/nope", ann, ""); code != 404 {
		t.Errorf("unknown device: %d", code)
	}
	// admins see everyone's devices
	if _, m := call("GET", "/api/v1/push?all=1", admin, ""); len(m["devices"].([]any)) != 1 {
		t.Errorf("admin list: %v", m)
	}
	// when bob signs in on the same browser, the device becomes his
	if code, m := call("POST", "/api/v1/push/devices", bob, sub(ep)); code != 200 || m["id"] != id || m["user"] != "bob (token t)" || m["alerts"] != "all" {
		t.Errorf("takeover: %d %v", code, m)
	}
	if _, m := call("GET", "/api/v1/push", ann, ""); len(m["devices"].([]any)) != 0 {
		t.Errorf("ann still has %v", m["devices"])
	}
	if code, _ := call("DELETE", "/api/v1/push/devices/"+id, bob, ""); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if len(s.State.PushDevices()) != 0 {
		t.Errorf("devices left: %v", s.State.PushDevices())
	}
}

func TestDeviceName(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1": "Safari on iPhone",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36 Edg/131.0":                   "Edge on Windows",
		"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0":                                                                  "Firefox on Linux",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15":                   "Safari on macOS",
		"curl/8": "Browser",
	} {
		if got := deviceName(ua); got != want {
			t.Errorf("%s: %s, want %s", ua, got, want)
		}
	}
}
