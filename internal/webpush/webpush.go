// Package webpush sends Web Push messages (RFC 8030) to browsers and
// phones: payloads are encrypted with aes128gcm (RFC 8291, RFC 8188) and
// requests carry a VAPID signature (RFC 8292), so they work with every
// browser's push service without an account with any of them.
package webpush

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Keys is a VAPID key pair: the application server's identity.
type Keys struct {
	Private string `json:"private"` // base64url P-256 scalar (32 bytes)
	Public  string `json:"public"`  // base64url uncompressed point (65 bytes)
}

// GenerateKeys makes a new VAPID key pair.
func GenerateKeys() (Keys, error) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return Keys{}, err
	}
	return Keys{Private: b64(k.Bytes()), Public: b64(k.PublicKey().Bytes())}, nil
}

// Valid reports whether the keys are a usable pair.
func (k Keys) Valid() bool {
	d, err := decode(k.Private)
	if err != nil {
		return false
	}
	priv, err := ecdh.P256().NewPrivateKey(d)
	return err == nil && b64(priv.PublicKey().Bytes()) == strings.TrimRight(k.Public, "=")
}

// Subscription is what a browser's PushManager.subscribe() returns.
type Subscription struct {
	Endpoint string
	P256dh   string // the browser's public key, base64url
	Auth     string // the 16-byte authentication secret, base64url
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// decode accepts base64url or standard base64, padded or not.
func decode(s string) ([]byte, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	s = strings.NewReplacer("+", "-", "/", "_").Replace(s)
	return base64.RawURLEncoding.DecodeString(s)
}

// MaxPayload is the largest plaintext one message carries (RFC 8291 §4).
const MaxPayload = 3993

const recordSize = 4096

// ErrTooLarge is returned for payloads over MaxPayload.
var ErrTooLarge = errors.New("webpush: payload larger than 3993 bytes")

// Encrypt encrypts payload for sub with a fresh key pair and salt.
func Encrypt(sub Subscription, payload []byte) ([]byte, error) {
	as, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return encrypt(sub, payload, as, salt)
}

func encrypt(sub Subscription, payload []byte, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(payload) > MaxPayload {
		return nil, ErrTooLarge
	}
	uaRaw, err := decode(sub.P256dh)
	if err != nil {
		return nil, fmt.Errorf("webpush: bad p256dh key: %v", err)
	}
	ua, err := ecdh.P256().NewPublicKey(uaRaw)
	if err != nil {
		return nil, fmt.Errorf("webpush: bad p256dh key: %v", err)
	}
	auth, err := decode(sub.Auth)
	if err != nil || len(auth) != 16 {
		return nil, errors.New("webpush: the auth secret must be 16 bytes")
	}
	secret, err := as.ECDH(ua)
	if err != nil {
		return nil, err
	}
	asPub := as.PublicKey().Bytes()
	prkKey, err := hkdf.Extract(sha256.New, secret, auth)
	if err != nil {
		return nil, err
	}
	ikm, err := hkdf.Expand(sha256.New, prkKey, "WebPush: info\x00"+string(uaRaw)+string(asPub), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// one record: the payload and the last-record delimiter
	plain := append(append(make([]byte, 0, len(payload)+1), payload...), 0x02)
	out := make([]byte, 0, 86+len(plain)+gcm.Overhead())
	out = append(out, salt...)
	out = binary.BigEndian.AppendUint32(out, recordSize)
	out = append(out, byte(len(asPub)))
	out = append(out, asPub...)
	return gcm.Seal(out, nonce, plain, nil), nil
}

// Authorization returns the VAPID header value for endpoint. subject is a
// mailto: or https: contact for the push service's operators.
func Authorization(endpoint string, k Keys, subject string, exp time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "", errors.New("webpush: bad endpoint")
	}
	d, err := decode(k.Private)
	if err != nil {
		return "", errors.New("webpush: bad VAPID private key")
	}
	priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d)
	if err != nil {
		return "", fmt.Errorf("webpush: bad VAPID private key: %v", err)
	}
	claims, _ := json.Marshal(map[string]any{"aud": u.Scheme + "://" + u.Host, "exp": exp.Unix(), "sub": subject})
	signing := b64([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64(claims)
	sum := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return "vapid t=" + signing + "." + b64(sig) + ", k=" + strings.TrimRight(k.Public, "="), nil
}

// Message is one push.
type Message struct {
	Payload []byte
	TTL     time.Duration // how long the push service keeps it for an offline device
	Urgency string        // very-low | low | normal | high
	Topic   string        // a newer message with the same topic replaces an undelivered one
}

// Error is a push service's refusal.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string {
	msg := "push service answered " + strconv.Itoa(e.Status)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// Gone reports whether the subscription no longer exists (the user
// unsubscribed, uninstalled the app or the browser rotated it).
func (e *Error) Gone() bool { return e.Status == http.StatusNotFound || e.Status == http.StatusGone }

// Sender sends pushes signed with Keys.
type Sender struct {
	Keys    Keys
	Subject string
	Client  *http.Client
}

// Send delivers m to sub.
func (s *Sender) Send(ctx context.Context, sub Subscription, m Message) error {
	body, err := Encrypt(sub, m.Payload)
	if err != nil {
		return err
	}
	auth, err := Authorization(sub.Endpoint, s.Keys, s.Subject, time.Now().Add(12*time.Hour))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	ttl := int(m.TTL / time.Second)
	if ttl < 0 {
		ttl = 0
	}
	req.Header.Set("TTL", strconv.Itoa(ttl))
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", auth)
	if m.Urgency != "" {
		req.Header.Set("Urgency", m.Urgency)
	}
	if m.Topic != "" {
		req.Header.Set("Topic", m.Topic)
	}
	c := s.Client
	if c == nil {
		c = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode/100 == 2 {
		return nil
	}
	msg := strings.Join(strings.Fields(string(b)), " ")
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return &Error{Status: resp.StatusCode, Body: msg}
}

// DefaultServices are the push services of Chrome, Edge, Firefox, Safari
// and the browsers built on them (Chromium builds without Google's API
// keys get endpoints on *.google.com). A leading "*." matches any subdomain.
var DefaultServices = []string{"fcm.googleapis.com", "android.googleapis.com", "*.google.com", "*.push.services.mozilla.com", "*.push.apple.com", "*.notify.windows.com"}

// CheckEndpoint accepts an https endpoint on one of the allowed services,
// so that subscriptions cannot point the server at other hosts.
func CheckEndpoint(endpoint string, allowed []string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("the push endpoint must be an https URL")
	}
	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) != nil {
		return errors.New("the push endpoint must be a push service, not an IP address")
	}
	if len(allowed) == 0 {
		allowed = DefaultServices
	}
	for _, a := range allowed {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "*" || a == host {
			return nil
		}
		if rest, ok := strings.CutPrefix(a, "*."); ok && strings.HasSuffix(host, "."+rest) {
			return nil
		}
	}
	return fmt.Errorf("%s is not a known push service (allow it with push.services in vitals.yaml)", host)
}

// TopicFor makes a Topic header value (at most 32 base64url characters)
// from any string.
func TopicFor(s string) string {
	sum := sha256.Sum256([]byte(s))
	return b64(sum[:])[:32]
}
