package webpush

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := decode(strings.Join(strings.Fields(s), ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The example of RFC 8291 section 5 and appendix A.
func TestRFC8291Vector(t *testing.T) {
	as, err := ecdh.P256().NewPrivateKey(mustDecode(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	sub := Subscription{
		P256dh: "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
		Auth:   "BTBZMqHH6r4Tts7J_aSIgg",
	}
	got, err := encrypt(sub, []byte("When I grow up, I want to be a watermelon"), as, mustDecode(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	want := `DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml
		mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT
		pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN`
	if b64(got) != strings.Join(strings.Fields(want), "") {
		t.Errorf("ciphertext:\n got %s\nwant %s", b64(got), strings.Join(strings.Fields(want), ""))
	}
}

// browser is the receiving side: it decrypts as a user agent does.
type browser struct {
	key  *ecdh.PrivateKey
	auth []byte
}

func newBrowser(t *testing.T) *browser {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := make([]byte, 16)
	rand.Read(a)
	return &browser{key: k, auth: a}
}

func (b *browser) sub(endpoint string) Subscription {
	return Subscription{Endpoint: endpoint, P256dh: b64(b.key.PublicKey().Bytes()), Auth: b64(b.auth)}
}

func (b *browser) decrypt(body []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, errors.New("short")
	}
	salt, rs, idlen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	if rs != 4096 || idlen != 65 {
		return nil, errors.New("bad header")
	}
	asRaw := body[21 : 21+idlen]
	as, err := ecdh.P256().NewPublicKey(asRaw)
	if err != nil {
		return nil, err
	}
	secret, _ := b.key.ECDH(as)
	prkKey, _ := hkdf.Extract(sha256.New, secret, b.auth)
	ikm, _ := hkdf.Expand(sha256.New, prkKey, "WebPush: info\x00"+string(b.key.PublicKey().Bytes())+string(asRaw), 32)
	prk, _ := hkdf.Extract(sha256.New, ikm, salt)
	cek, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	blk, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(blk)
	plain, err := gcm.Open(nil, nonce, body[21+idlen:], nil)
	if err != nil {
		return nil, err
	}
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		return nil, errors.New("no last-record delimiter")
	}
	return plain[:len(plain)-1], nil
}

func TestRoundTrip(t *testing.T) {
	br := newBrowser(t)
	for _, n := range []int{0, 1, 100, MaxPayload} {
		msg := make([]byte, n)
		rand.Read(msg)
		body, err := Encrypt(br.sub("https://x"), msg)
		if err != nil {
			t.Fatal(n, err)
		}
		if n == MaxPayload && len(body) != recordSize {
			t.Errorf("a full message is %d bytes, want %d", len(body), recordSize)
		}
		got, err := br.decrypt(body)
		if err != nil || string(got) != string(msg) {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
	if _, err := Encrypt(br.sub("https://x"), make([]byte, MaxPayload+1)); err != ErrTooLarge {
		t.Errorf("oversized payload: %v", err)
	}
	if _, err := Encrypt(Subscription{P256dh: br.sub("").P256dh, Auth: "AAAA"}, nil); err == nil {
		t.Error("short auth secret accepted")
	}
	if _, err := Encrypt(Subscription{P256dh: "BAAA", Auth: b64(br.auth)}, nil); err == nil {
		t.Error("bad public key accepted")
	}
}

// verifyVAPID checks an Authorization header as a push service does.
func verifyVAPID(t *testing.T, hdr, endpoint string) map[string]any {
	t.Helper()
	rest, ok := strings.CutPrefix(hdr, "vapid t=")
	if !ok {
		t.Fatalf("header %q", hdr)
	}
	jwt, k, ok := strings.Cut(rest, ", k=")
	if !ok {
		t.Fatalf("header %q", hdr)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt %q", jwt)
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), mustDecode(t, k))
	if err != nil {
		t.Fatal(err)
	}
	sig := mustDecode(t, parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("bad signature")
	}
	var head, claims map[string]any
	json.Unmarshal(mustDecode(t, parts[0]), &head)
	json.Unmarshal(mustDecode(t, parts[1]), &claims)
	if head["alg"] != "ES256" || head["typ"] != "JWT" {
		t.Errorf("jwt header %v", head)
	}
	return claims
}

func TestSend(t *testing.T) {
	keys, err := GenerateKeys()
	if err != nil || !keys.Valid() {
		t.Fatal(err)
	}
	br := newBrowser(t)
	var got []byte
	var hdr http.Header
	status := http.StatusCreated
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header.Clone()
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
		if status != http.StatusCreated {
			io.WriteString(w, `{"reason":"expired"}`)
		}
	}))
	defer srv.Close()
	s := &Sender{Keys: keys, Subject: "mailto:ops@example.com", Client: srv.Client()}
	sub := br.sub(srv.URL + "/push/abc")
	err = s.Send(context.Background(), sub, Message{Payload: []byte(`{"title":"hi"}`), TTL: time.Hour, Urgency: "high", Topic: TopicFor("x")})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := br.decrypt(got)
	if err != nil || string(plain) != `{"title":"hi"}` {
		t.Errorf("payload %q %v", plain, err)
	}
	if hdr.Get("TTL") != "3600" || hdr.Get("Urgency") != "high" || hdr.Get("Content-Encoding") != "aes128gcm" || len(hdr.Get("Topic")) != 32 {
		t.Errorf("headers %v", hdr)
	}
	claims := verifyVAPID(t, hdr.Get("Authorization"), sub.Endpoint)
	exp := int64(claims["exp"].(float64))
	if claims["aud"] != srv.URL || claims["sub"] != "mailto:ops@example.com" || exp < time.Now().Unix() || exp > time.Now().Add(24*time.Hour).Unix() {
		t.Errorf("claims %v", claims)
	}
	if !strings.HasSuffix(hdr.Get("Authorization"), ", k="+keys.Public) {
		t.Errorf("k= is not the public key: %s", hdr.Get("Authorization"))
	}

	status = http.StatusGone
	err = s.Send(context.Background(), sub, Message{Payload: []byte("x")})
	var pe *Error
	if !errors.As(err, &pe) || !pe.Gone() || !strings.Contains(err.Error(), "expired") {
		t.Errorf("gone: %v", err)
	}
	status = http.StatusTooManyRequests
	if err = s.Send(context.Background(), sub, Message{Payload: []byte("x")}); !errors.As(err, &pe) || pe.Gone() {
		t.Errorf("429: %v", err)
	}
}

func TestCheckEndpoint(t *testing.T) {
	for _, x := range []struct {
		url string
		ok  bool
	}{
		{"https://fcm.googleapis.com/fcm/send/abc:def", true},
		{"https://updates.push.services.mozilla.com/wpush/v2/gAAA", true},
		{"https://web.push.apple.com/QGuQ", true},
		{"https://wns2-par02p.notify.windows.com/w/?token=x", true},
		{"https://jmt17.google.com/fcm/send/cyN9Q:APA91b", true},
		{"https://google.com.evil.example/x", false},
		{"http://fcm.googleapis.com/fcm/send/abc", false},
		{"https://push.apple.com.evil.example/x", false},
		{"https://evilpush.apple.com/x", false},
		{"https://127.0.0.1/x", false},
		{"https://localhost/x", false},
		{"https://user@fcm.googleapis.com/x", false},
		{"not a url", false},
	} {
		if err := CheckEndpoint(x.url, nil); (err == nil) != x.ok {
			t.Errorf("%s: %v", x.url, err)
		}
	}
	if err := CheckEndpoint("https://push.example.org/x", []string{"push.example.org"}); err != nil {
		t.Error(err)
	}
	if err := CheckEndpoint("https://anything.example/x", []string{"*"}); err != nil {
		t.Error(err)
	}
}

func TestKeys(t *testing.T) {
	k, _ := GenerateKeys()
	if len(mustDecode(t, k.Private)) != 32 || len(mustDecode(t, k.Public)) != 65 {
		t.Errorf("key sizes: %+v", k)
	}
	k2, _ := GenerateKeys()
	if (Keys{Private: k.Private, Public: k2.Public}).Valid() {
		t.Error("mismatched pair accepted")
	}
	if len(TopicFor("a")) != 32 || TopicFor("a") == TopicFor("b") {
		t.Error("topics")
	}
}
