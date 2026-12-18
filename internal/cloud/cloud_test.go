package cloud

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The worked example of AWS's Signature Version 4 documentation.
func TestSigV4Example(t *testing.T) {
	key := SigningKey("wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "20150830", "us-east-1", "iam")
	if got := hex.EncodeToString(key); got != "c4afb1cc5771d871763a393e44b703571b55cc28424d1a5e86da6ed3c154a4b9" {
		t.Fatalf("signing key %s", got)
	}
	req, _ := http.NewRequest("GET", "https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08", nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	Sign(req, nil, AWSCreds{AccessKey: "AKIDEXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}, "us-east-1", "iam",
		time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, SignedHeaders=content-type;host;x-amz-date, " +
		"Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization:\n got %s\nwant %s", got, want)
	}
}

func TestAWSCredentialChain(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "")
	cred := filepath.Join(dir, "credentials")
	os.WriteFile(cred, []byte("[default]\naws_access_key_id = AKFILE\naws_secret_access_key = sfile\n\n[ops]\naws_access_key_id=AKOPS\naws_secret_access_key=sops\n"), 0o600)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", cred)

	a := &AWS{AccessKey: "AKGIVEN", SecretKey: "s"}
	if c, _ := a.Creds(context.Background()); c.AccessKey != "AKGIVEN" {
		t.Errorf("given keys: %+v", c)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "AKENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "senv")
	if c, _ := (&AWS{}).Creds(context.Background()); c.AccessKey != "AKENV" {
		t.Errorf("environment: %+v", c)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	if c, _ := (&AWS{}).Creds(context.Background()); c.AccessKey != "AKFILE" {
		t.Errorf("file: %+v", c)
	}
	if c, _ := (&AWS{Profile: "ops"}).Creds(context.Background()); c.AccessKey != "AKOPS" {
		t.Errorf("profile: %+v", c)
	}

	// no file: the EC2 instance role through IMDSv2
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "none"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && r.URL.Path == "/latest/api/token":
			w.Write([]byte("tok"))
		case r.Header.Get("X-aws-ec2-metadata-token") != "tok":
			w.WriteHeader(401)
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/":
			w.Write([]byte("myrole"))
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/myrole":
			json.NewEncoder(w).Encode(map[string]string{"AccessKeyId": "ASIAROLE", "SecretAccessKey": "srole", "Token": "sess",
				"Expiration": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	old := imdsHost
	imdsHost = srv.URL
	defer func() { imdsHost = old }()
	c, err := (&AWS{}).Creds(context.Background())
	if err != nil || c.AccessKey != "ASIAROLE" || c.Token != "sess" {
		t.Errorf("instance role: %+v %v", c, err)
	}
}

func TestGoogleServiceAccountToken(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	var tokenURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			w.WriteHeader(400)
			return
		}
		parts := strings.Split(r.Form.Get("assertion"), ".")
		if len(parts) != 3 {
			w.WriteHeader(400)
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
			w.WriteHeader(401)
			return
		}
		cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]any
		json.Unmarshal(cb, &claims)
		if claims["iss"] != "svc@proj.iam.gserviceaccount.com" || claims["aud"] != tokenURI || claims["scope"] != "https://www.googleapis.com/auth/pubsub" {
			w.WriteHeader(403)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "ya29.test", "expires_in": 3599})
	}))
	defer srv.Close()
	tokenURI = srv.URL + "/token"
	sa, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "svc@proj.iam.gserviceaccount.com", "private_key": pemKey, "token_uri": tokenURI, "project_id": "proj"})
	path := filepath.Join(t.TempDir(), "sa.json")
	os.WriteFile(path, sa, 0o600)
	g := &Google{CredentialsFile: path, Scope: "https://www.googleapis.com/auth/pubsub"}
	tok, err := g.Token(context.Background())
	if err != nil || tok != "ya29.test" {
		t.Fatalf("token %q %v", tok, err)
	}
	if g.ProjectID() != "proj" {
		t.Errorf("project %q", g.ProjectID())
	}
}
