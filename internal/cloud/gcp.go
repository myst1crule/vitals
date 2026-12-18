package cloud

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Google gets OAuth access tokens for Google Cloud APIs: from a service
// account key file (CredentialsFile, else GOOGLE_APPLICATION_CREDENTIALS),
// or from the metadata server when running on Google Cloud.
type Google struct {
	CredentialsFile string
	Scope           string
	Client          *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

// metadataHost is the GCE metadata server; a variable for tests.
var metadataHost = "http://metadata.google.internal"

type serviceAccount struct {
	Type        string `json:"type"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
	ProjectID   string `json:"project_id"`
}

// ProjectID returns the project of the service account key, if there is one.
func (g *Google) ProjectID() string {
	sa, err := g.account()
	if err != nil || sa == nil {
		return ""
	}
	return sa.ProjectID
}

func (g *Google) account() (*serviceAccount, error) {
	path := g.CredentialsFile
	if path == "" {
		path = os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	}
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var sa serviceAccount
	if err := json.Unmarshal(b, &sa); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if sa.Type != "service_account" || sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, fmt.Errorf("%s is not a service account key", path)
	}
	if sa.TokenURI == "" {
		sa.TokenURI = "https://oauth2.googleapis.com/token"
	}
	return &sa, nil
}

// Token returns a valid access token.
func (g *Google) Token(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token != "" && time.Until(g.expires) > 2*time.Minute {
		return g.token, nil
	}
	cl := g.Client
	if cl == nil {
		cl = &http.Client{Timeout: 15 * time.Second}
	}
	sa, err := g.account()
	if err != nil {
		return "", err
	}
	var tok string
	var ttl int
	if sa != nil {
		tok, ttl, err = g.exchange(ctx, cl, sa)
	} else {
		tok, ttl, err = g.metadata(ctx, cl)
		if err != nil {
			err = fmt.Errorf("no Google credentials: give a service account key file or set GOOGLE_APPLICATION_CREDENTIALS (%v)", err)
		}
	}
	if err != nil {
		return "", err
	}
	g.token, g.expires = tok, time.Now().Add(time.Duration(ttl)*time.Second)
	return tok, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// SignJWT makes an RS256 JWT with the given claims.
func SignJWT(key *rsa.PrivateKey, claims map[string]any) (string, error) {
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	unsigned := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + b64(sig), nil
}

// ParseRSAKey reads a PEM private key (PKCS#8 or PKCS#1).
func ParseRSAKey(pemText string) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode([]byte(pemText))
	if blk == nil {
		return nil, fmt.Errorf("no PEM key")
	}
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, fmt.Errorf("not an RSA key")
	}
	return x509.ParsePKCS1PrivateKey(blk.Bytes)
}

func (g *Google) exchange(ctx context.Context, cl *http.Client, sa *serviceAccount) (string, int, error) {
	key, err := ParseRSAKey(sa.PrivateKey)
	if err != nil {
		return "", 0, err
	}
	now := time.Now().Unix()
	jwt, err := SignJWT(key, map[string]any{"iss": sa.ClientEmail, "scope": g.Scope, "aud": sa.TokenURI, "iat": now, "exp": now + 3600})
	if err != nil {
		return "", 0, err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {jwt}}
	req, err := http.NewRequestWithContext(ctx, "POST", sa.TokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return readToken(cl, req)
}

func (g *Google) metadata(ctx context.Context, cl *http.Client) (string, int, error) {
	u := metadataHost + "/computeMetadata/v1/instance/service-accounts/default/token"
	if g.Scope != "" {
		u += "?scopes=" + url.QueryEscape(g.Scope)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	return readToken(cl, req)
}

func readToken(cl *http.Client, req *http.Request) (string, int, error) {
	resp, err := cl.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	var r struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	json.NewDecoder(resp.Body).Decode(&r)
	if resp.StatusCode != 200 || r.AccessToken == "" {
		return "", 0, fmt.Errorf("token: HTTP %d %s %s", resp.StatusCode, r.Error, r.Description)
	}
	if r.ExpiresIn <= 0 {
		r.ExpiresIn = 3000
	}
	return r.AccessToken, r.ExpiresIn, nil
}
