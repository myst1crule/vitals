// Package cloud signs requests for AWS (Signature Version 4) and gets OAuth
// tokens for Google Cloud, so exporters and notification channels can talk
// to Kinesis, SNS and Pub/Sub without their SDKs.
package cloud

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// AWSCreds are AWS credentials; Token is set for temporary ones.
type AWSCreds struct {
	AccessKey, SecretKey, Token string
	Expires                     time.Time
}

// AWS finds credentials the way the AWS CLI does: the keys given, then
// AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY / AWS_SESSION_TOKEN, then the
// shared credentials file (AWS_PROFILE, default "default"), then the ECS
// task role, then the EC2 instance role. Temporary credentials are cached
// until shortly before they expire.
type AWS struct {
	AccessKey, SecretKey, SessionToken string
	Profile                            string

	Client *http.Client // for the ECS and EC2 credential endpoints

	mu     sync.Mutex
	cached *AWSCreds
}

// Endpoints of the ECS and EC2 credential services; variables for tests.
var (
	ecsHost  = "http://169.254.170.2"
	imdsHost = "http://169.254.169.254"
)

// Creds returns usable credentials.
func (a *AWS) Creds(ctx context.Context) (AWSCreds, error) {
	if a.AccessKey != "" && a.SecretKey != "" {
		return AWSCreds{AccessKey: a.AccessKey, SecretKey: a.SecretKey, Token: a.SessionToken}, nil
	}
	if k, s := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"); k != "" && s != "" {
		return AWSCreds{AccessKey: k, SecretKey: s, Token: os.Getenv("AWS_SESSION_TOKEN")}, nil
	}
	if c, ok := a.fromFile(); ok {
		return c, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cached != nil && time.Until(a.cached.Expires) > 5*time.Minute {
		return *a.cached, nil
	}
	cl := a.Client
	if cl == nil {
		cl = &http.Client{Timeout: 5 * time.Second}
	}
	var c *AWSCreds
	var err error
	if rel := os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"); rel != "" {
		c, err = roleCreds(ctx, cl, ecsHost+rel, nil)
	} else if full := os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"); full != "" {
		var h map[string]string
		if t := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN"); t != "" {
			h = map[string]string{"Authorization": t}
		}
		c, err = roleCreds(ctx, cl, full, h)
	} else {
		c, err = imdsCreds(ctx, cl)
	}
	if err != nil {
		return AWSCreds{}, fmt.Errorf("no AWS credentials: set an access key, AWS_ACCESS_KEY_ID, ~/.aws/credentials, or run with an instance or task role (%v)", err)
	}
	a.cached = c
	return *c, nil
}

func (a *AWS) fromFile() (AWSCreds, bool) {
	path := os.Getenv("AWS_SHARED_CREDENTIALS_FILE")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return AWSCreds{}, false
		}
		path = filepath.Join(home, ".aws", "credentials")
	}
	f, err := os.Open(path)
	if err != nil {
		return AWSCreds{}, false
	}
	defer f.Close()
	profile := a.Profile
	if profile == "" {
		profile = os.Getenv("AWS_PROFILE")
	}
	if profile == "" {
		profile = "default"
	}
	var c AWSCreds
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			in = strings.TrimSpace(line[1:len(line)-1]) == profile
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !in || !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "aws_access_key_id":
			c.AccessKey = strings.TrimSpace(v)
		case "aws_secret_access_key":
			c.SecretKey = strings.TrimSpace(v)
		case "aws_session_token":
			c.Token = strings.TrimSpace(v)
		}
	}
	return c, c.AccessKey != "" && c.SecretKey != ""
}

type roleResp struct {
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	Token           string `json:"Token"`
	Expiration      string `json:"Expiration"`
}

func roleCreds(ctx context.Context, cl *http.Client, u string, h map[string]string) (*AWSCreds, error) {
	body, err := get(ctx, cl, "GET", u, h)
	if err != nil {
		return nil, err
	}
	var r roleResp
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	if r.AccessKeyID == "" {
		return nil, fmt.Errorf("no credentials in the response from %s", u)
	}
	exp, _ := time.Parse(time.RFC3339, r.Expiration)
	if exp.IsZero() {
		exp = time.Now().Add(15 * time.Minute)
	}
	return &AWSCreds{AccessKey: r.AccessKeyID, SecretKey: r.SecretAccessKey, Token: r.Token, Expires: exp}, nil
}

// imdsCreds reads the instance role's credentials with IMDSv2.
func imdsCreds(ctx context.Context, cl *http.Client) (*AWSCreds, error) {
	tok, err := get(ctx, cl, "PUT", imdsHost+"/latest/api/token", map[string]string{"X-aws-ec2-metadata-token-ttl-seconds": "21600"})
	if err != nil {
		return nil, err
	}
	h := map[string]string{"X-aws-ec2-metadata-token": string(tok)}
	role, err := get(ctx, cl, "GET", imdsHost+"/latest/meta-data/iam/security-credentials/", h)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(strings.SplitN(string(role), "\n", 2)[0])
	if name == "" {
		return nil, fmt.Errorf("the instance has no role")
	}
	return roleCreds(ctx, cl, imdsHost+"/latest/meta-data/iam/security-credentials/"+name, h)
}

func get(ctx context.Context, cl *http.Client, method, u string, h map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	return b, nil
}

// RegionFromARN returns the region of an ARN (arn:aws:sns:REGION:account:name).
func RegionFromARN(arn string) string {
	p := strings.Split(arn, ":")
	if len(p) > 3 {
		return p[3]
	}
	return ""
}

func hmacSHA(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// SigningKey derives the SigV4 key for a day, region and service.
func SigningKey(secret, day, region, service string) []byte {
	k := hmacSHA([]byte("AWS4"+secret), day)
	k = hmacSHA(k, region)
	k = hmacSHA(k, service)
	return hmacSHA(k, "aws4_request")
}

// awsEscape is URI encoding as SigV4 wants it: everything but unreserved
// characters, spaces as %20.
func awsEscape(s string, path bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || (path && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// Sign adds SigV4 headers (X-Amz-Date, X-Amz-Security-Token, Authorization)
// to req, whose body is body.
func Sign(req *http.Request, body []byte, c AWSCreds, region, service string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	if c.Token != "" {
		req.Header.Set("X-Amz-Security-Token", c.Token)
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	// canonical headers: host plus every header set on the request
	hdrs := map[string]string{"host": host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "user-agent" {
			continue
		}
		hdrs[lk] = strings.Join(strings.Fields(strings.Join(v, ",")), " ")
	}
	names := make([]string, 0, len(hdrs))
	for k := range hdrs {
		names = append(names, k)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, k := range names {
		ch.WriteString(k + ":" + hdrs[k] + "\n")
	}
	signed := strings.Join(names, ";")

	// canonical query: keys and values encoded, sorted
	q := req.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var qs []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			qs = append(qs, awsEscape(k, false)+"="+awsEscape(v, false))
		}
	}
	p := req.URL.EscapedPath()
	if p == "" {
		p = "/"
	}
	if u, err := url.PathUnescape(p); err == nil {
		p = awsEscape(u, true)
	}
	canon := strings.Join([]string{req.Method, p, strings.Join(qs, "&"), ch.String(), signed, sha256hex(body)}, "\n")
	scope := day + "/" + region + "/" + service + "/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256hex([]byte(canon))
	sig := hex.EncodeToString(hmacSHA(SigningKey(c.SecretKey, day, region, service), toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.AccessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

// Do signs and sends a request to an AWS service; it returns the response
// body, or an error with AWS's message for a non-2xx status.
func (a *AWS) Do(ctx context.Context, cl *http.Client, method, u, region, service string, body []byte, headers map[string]string) ([]byte, error) {
	c, err := a.Creds(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	Sign(req, body, c, region, service, time.Now())
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return b, fmt.Errorf("%s: HTTP %d: %s", service, resp.StatusCode, strings.TrimSpace(string(b[:min(len(b), 400)])))
	}
	return b, nil
}
