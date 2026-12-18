package notify

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vitals/internal/health"
)

type captured struct {
	Method, Path, Query string
	Header              http.Header
	Body                string
}

func (c captured) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(c.Body), &m); err != nil {
		t.Fatalf("%s: %v: %s", c.Path, err, c.Body)
	}
	return m
}

func (c captured) form(t *testing.T) url.Values {
	t.Helper()
	v, err := url.ParseQuery(c.Body)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func testEvent(status string) health.Event {
	return health.Event{When: 1700000000, Alert: "disk_full", Hostname: "web1", Host: "g1", Chart: "disk_space._", Context: "disk.space",
		OldStatus: "CLEAR", Status: status, ValueStr: "97%", Summary: "Disk / is 97% full", Info: "Free some space.", Class: "Utilization",
		Instance: "g1|disk_space._|disk_full", Units: "%"}
}

func TestMoreChannels(t *testing.T) {
	var mu sync.Mutex
	var got []captured
	reply := map[string]string{
		"/topics/alerts":             `{"offsets":[{"partition":0,"offset":12}]}`,
		"/kave/KEY1/sms/send.json":   `{"return":{"status":200,"message":"ok"}}`,
		"/api/v2/events/ingest":      `{"reportCount":1,"eventIngestResults":[{"status":"OK"}]}`,
		"/services/collector/event":  `{"text":"Success","code":0}`,
		"/api/global/em/jsonv2":      `{"result":{"Default Bulk Endpoint":"1 events were inserted"}}`,
		"/topics/broken":             `{"offsets":[{"error_code":40403,"error":"topic not found"}]}`,
		"/kave/BADKEY/sms/send.json": `{"return":{"status":418,"message":"credit is not enough"}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, captured{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone(), string(b)})
		mu.Unlock()
		if r.URL.Path == "/messages" {
			w.WriteHeader(201)
		}
		io.WriteString(w, reply[r.URL.Path])
	}))
	defer srv.Close()
	defer func(a, b, c, e, f string, g func(string) string) {
		prowlURL, pushbulletURL, messagebirdURL, kavenegarURL, ilertURL, snsURL = a, b, c, e, f, g
	}(prowlURL, pushbulletURL, messagebirdURL, kavenegarURL, ilertURL, snsURL)
	prowlURL, pushbulletURL, messagebirdURL = srv.URL+"/publicapi/add", srv.URL+"/v2/pushes", srv.URL+"/messages"
	kavenegarURL, ilertURL = srv.URL+"/kave/", srv.URL+"/api/events"
	snsURL = func(region string) string { return srv.URL + "/sns/" + region }

	d := New(func() []Channel { return nil }, "https://vitals.example")
	last := func() captured {
		mu.Lock()
		defer mu.Unlock()
		return got[len(got)-1]
	}
	send := func(typ string, ev health.Event, s map[string]string) captured {
		t.Helper()
		if err := d.Send(Channel{Name: typ, Type: typ, Settings: s}, ev); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		return last()
	}
	crit, clear := testEvent("CRITICAL"), testEvent("CLEAR")

	c := send("alerta", crit, map[string]string{"url": srv.URL + "/api/", "api_key": "k1"})
	if m := c.json(t); c.Path != "/api/alert" || c.Header.Get("Authorization") != "Key k1" || m["severity"] != "critical" || m["resource"] != "web1" || m["environment"] != "Production" {
		t.Errorf("alerta %s %v", c.Path, m)
	}
	if m := send("alerta", clear, map[string]string{"url": srv.URL + "/api"}).json(t); m["severity"] != "cleared" {
		t.Errorf("alerta clear %v", m)
	}

	c = send("awssns", crit, map[string]string{"topic_arn": "arn:aws:sns:eu-west-2:123456789012:ops", "access_key": "AKIDEXAMPLE", "secret_key": "secret"})
	f := c.form(t)
	if c.Path != "/sns/eu-west-2" || f.Get("Action") != "Publish" || f.Get("TopicArn") != "arn:aws:sns:eu-west-2:123456789012:ops" ||
		f.Get("Subject") != "[CRITICAL] disk_full on web1: 97%" || !strings.Contains(f.Get("Message"), "Disk / is 97% full") ||
		!strings.HasPrefix(c.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/") || !strings.Contains(c.Header.Get("Authorization"), "/eu-west-2/sns/aws4_request") {
		t.Errorf("sns %s %v %v", c.Path, f, c.Header)
	}

	c = send("dynatrace", crit, map[string]string{"url": srv.URL, "token": "dt0c01.x", "entity_selector": `type(HOST),entityName("web1")`})
	if m := c.json(t); c.Header.Get("Authorization") != "Api-Token dt0c01.x" || m["eventType"] != "CUSTOM_ALERT" || m["entitySelector"] == nil {
		t.Errorf("dynatrace %v", m)
	}
	if m := send("dynatrace", clear, map[string]string{"url": srv.URL, "token": "t"}).json(t); m["eventType"] != "CUSTOM_INFO" {
		t.Errorf("dynatrace clear %v", m)
	}

	if m := send("flock", crit, map[string]string{"url": srv.URL + "/flock"}).json(t); !strings.Contains(m["text"].(string), "disk_full") {
		t.Errorf("flock %v", m)
	}

	c = send("ilert", crit, map[string]string{"integration_key": "il1"})
	if m := c.json(t); c.Path != "/api/events" || m["integrationKey"] != "il1" || m["eventType"] != "ALERT" || m["alertKey"] != crit.Instance {
		t.Errorf("ilert %v", m)
	}
	if m := send("ilert", clear, map[string]string{"integration_key": "il1"}).json(t); m["eventType"] != "RESOLVE" {
		t.Errorf("ilert clear %v", m)
	}

	c = send("kafka", crit, map[string]string{"url": srv.URL + "/topics/alerts", "username": "u", "password": "p"})
	if u, p, _ := (&http.Request{Header: c.Header}).BasicAuth(); c.Header.Get("Content-Type") != "application/vnd.kafka.json.v2+json" || u != "u" || p != "p" || !strings.Contains(c.Body, `"records":[{"key":"g1|disk_space._|disk_full"`) {
		t.Errorf("kafka %v %s", c.Header, c.Body)
	}
	if err := d.Send(Channel{Type: "kafka", Settings: map[string]string{"url": srv.URL + "/topics/broken"}}, crit); err == nil || !strings.Contains(err.Error(), "topic not found") {
		t.Errorf("kafka error %v", err)
	}

	c = send("kavenegar", crit, map[string]string{"api_key": "KEY1", "sender": "1000", "receptors": "0912000, 0935000"})
	if f := c.form(t); f.Get("receptor") != "0912000,0935000" || f.Get("sender") != "1000" {
		t.Errorf("kavenegar %v", f)
	}
	if err := d.Send(Channel{Type: "kavenegar", Settings: map[string]string{"api_key": "BADKEY", "receptors": "1"}}, crit); err == nil || !strings.Contains(err.Error(), "credit") {
		t.Errorf("kavenegar error %v", err)
	}

	c = send("messagebird", crit, map[string]string{"access_key": "live_x", "originator": "Vitals", "recipients": "31612345678"})
	if f := c.form(t); c.Header.Get("Authorization") != "AccessKey live_x" || f.Get("recipients") != "31612345678" || f.Get("datacoding") != "auto" {
		t.Errorf("messagebird %v", f)
	}

	c = send("prowl", crit, map[string]string{"api_key": "a1, a2"})
	if f := c.form(t); f.Get("apikey") != "a1,a2" || f.Get("priority") != "2" || f.Get("url") == "" {
		t.Errorf("prowl %v", f)
	}

	n := len(got)
	send("pushbullet", crit, map[string]string{"access_token": "o.x", "recipients": "a@example.com #ops"})
	if len(got) != n+2 {
		t.Fatalf("pushbullet sent %d", len(got)-n)
	}
	if m := got[n].json(t); got[n].Header.Get("Access-Token") != "o.x" || m["email"] != "a@example.com" || m["type"] != "link" {
		t.Errorf("pushbullet %v", m)
	}
	if m := got[n+1].json(t); m["channel_tag"] != "ops" {
		t.Errorf("pushbullet channel %v", m)
	}

	c = send("servicenow", crit, map[string]string{"url": srv.URL, "username": "admin", "password": "pw"})
	recs := c.json(t)["records"].([]any)
	if r := recs[0].(map[string]any); r["severity"] != "1" || r["node"] != "web1" || r["message_key"] != crit.Instance || r["time_of_event"] != "2023-11-14 22:13:20" {
		t.Errorf("servicenow %v", r)
	}

	if m := send("signl4", clear, map[string]string{"url": srv.URL + "/webhook/secret"}).json(t); m["X-S4-Status"] != "resolved" || m["X-S4-ExternalID"] != crit.Instance {
		t.Errorf("signl4 %v", m)
	}

	c = send("smseagle", crit, map[string]string{"url": srv.URL, "access_token": "tok", "recipients": "123,456"})
	if m := c.json(t); c.Path != "/api/v2/messages/sms" || c.Header.Get("access-token") != "tok" || len(m["to"].([]any)) != 2 || m["text"] == nil {
		t.Errorf("smseagle %s %v", c.Path, m)
	}
	c = send("smseagle", crit, map[string]string{"url": srv.URL, "access_token": "tok", "recipients": "123", "message_type": "ring", "duration": "20"})
	if m := c.json(t); c.Path != "/api/v2/calls/ring" || m["duration"] != 20.0 || m["text"] != nil {
		t.Errorf("smseagle ring %s %v", c.Path, m)
	}

	c = send("splunk", crit, map[string]string{"url": srv.URL, "token": "hec", "index": "ops"})
	if m := c.json(t); c.Header.Get("Authorization") != "Splunk hec" || m["index"] != "ops" || m["host"] != "web1" || m["event"].(map[string]any)["severity"] != "critical" {
		t.Errorf("splunk %v", m)
	}

	if err := d.Send(Channel{Type: "smstools3", Settings: map[string]string{"recipients": "1"}}, crit); err == nil {
		t.Error("smstools3 from the UI was accepted")
	}
}

func TestSMSTools(t *testing.T) {
	dir := t.TempDir()
	d := New(func() []Channel { return nil }, "")
	if err := d.Send(Channel{Type: "smstools3", Source: "config", Settings: map[string]string{"recipients": "491701234567, 491707654321", "spool_dir": dir}}, testEvent("WARNING")); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(files) != 2 {
		t.Fatalf("%v", files)
	}
	b, _ := os.ReadFile(files[0])
	if !strings.HasPrefix(string(b), "To: 4917") || !strings.Contains(string(b), "\n\n[WARNING] disk_full on web1") {
		t.Errorf("%q", b)
	}
	if hidden, _ := filepath.Glob(filepath.Join(dir, ".*")); len(hidden) != 0 {
		t.Errorf("left %v", hidden)
	}
}

func TestSyslog(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	sock := filepath.Join(t.TempDir(), "log")
	local, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	defer func(s []string) { syslogSockets = s }(syslogSockets)
	syslogSockets = []string{filepath.Join(t.TempDir(), "missing"), sock}

	d := New(func() []Channel { return nil }, "")
	targets := "daemon.notice@" + pc.LocalAddr().String() + "/myapp local0@" + pc.LocalAddr().String() + "/ /"
	if err := d.Send(Channel{Type: "syslog", Settings: map[string]string{"targets": targets}}, testEvent("CRITICAL")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	pc.SetDeadline(time.Now().Add(3 * time.Second))
	n, _, _ := pc.ReadFrom(buf)
	if l := string(buf[:n]); !strings.HasPrefix(l, "<29>") || !strings.Contains(l, " myapp[") || !strings.HasSuffix(l, "]: [CRITICAL] disk_full on web1: 97%: Disk / is 97% full") {
		t.Errorf("remote %q", l)
	}
	n, _, _ = pc.ReadFrom(buf)
	if l := string(buf[:n]); !strings.HasPrefix(l, "<130>") || !strings.Contains(l, " vitals[") { // local0.crit
		t.Errorf("remote 2 %q", l)
	}
	local.SetDeadline(time.Now().Add(3 * time.Second))
	n, _, _ = local.ReadFrom(buf)
	if l := string(buf[:n]); !strings.HasPrefix(l, "<178>") || !strings.Contains(l, " vitals[") { // local6.crit
		t.Errorf("local %q", l)
	}

	if err := d.Send(Channel{Type: "syslog", Settings: map[string]string{"targets": "@" + pc.LocalAddr().String() + "/x", "format": "rfc5424"}}, testEvent("CLEAR")); err != nil {
		t.Fatal(err)
	}
	n, _, _ = pc.ReadFrom(buf)
	if l := string(buf[:n]); !strings.HasPrefix(l, "<182>1 2") || !strings.Contains(l, " x ") { // local6.info
		t.Errorf("5424 %q", l)
	}
	if _, err := parseSyslogTarget("nope.crit/x", 22, 2); err == nil {
		t.Error("bad facility accepted")
	}
}

func TestIRC(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var mu sync.Mutex
	var seen []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc := bufio.NewScanner(conn)
				nicks := 0
				for sc.Scan() {
					l := sc.Text()
					mu.Lock()
					seen = append(seen, l)
					mu.Unlock()
					m := parseIRC(l)
					switch m.cmd {
					case "NICK":
						if nicks++; nicks == 1 {
							io.WriteString(conn, ":srv 433 * "+m.params[0]+" :Nickname is already in use\r\n")
						}
					case "USER":
						io.WriteString(conn, "PING :abc\r\n")
					case "PONG":
						io.WriteString(conn, ":srv 001 bot :Welcome\r\n:srv 005 bot CHANTYPES=# :are supported\r\n")
					case "PRIVMSG":
						if m.params[0] == "#closed" {
							io.WriteString(conn, ":srv 404 bot #closed :Cannot send to channel\r\n")
						}
					case "QUIT":
						io.WriteString(conn, "ERROR :Closing link\r\n")
						return
					}
				}
			}(conn)
		}
	}()
	d := New(func() []Channel { return nil }, "")
	ch := Channel{Type: "irc", Settings: map[string]string{"server": ln.Addr().String(), "channels": "#ops, alice", "nick": "web1.example"}}
	if err := d.Send(ch, testEvent("WARNING")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	log := strings.Join(seen, "\n")
	mu.Unlock()
	for _, want := range []string{"NICK web1-example", "NICK web1-example_", "USER web1-example 0 * :Vitals", "PONG :abc", "JOIN #ops",
		"PRIVMSG #ops :🟠 [WARNING] disk_full on web1: 97%", "PRIVMSG #ops :Disk / is 97% full", "PRIVMSG alice :🟠 [WARNING]", "QUIT :bye"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in\n%s", want, log)
		}
	}
	if strings.Contains(log, "JOIN alice") {
		t.Error("joined a nick")
	}
	ch.Settings["channels"] = "#closed"
	if err := d.Send(ch, testEvent("WARNING")); err == nil || !strings.Contains(err.Error(), "Cannot send to channel") {
		t.Errorf("want 404 error, got %v", err)
	}
}

func TestParseIRC(t *testing.T) {
	m := parseIRC("@time=x :nick!u@h PRIVMSG #chan :hello there :)\r\n")
	if m.cmd != "PRIVMSG" || len(m.params) != 2 || m.params[1] != "hello there :)" {
		t.Errorf("%+v", m)
	}
	if m := parseIRC("PING :irc.example"); m.cmd != "PING" || m.params[0] != "irc.example" {
		t.Errorf("%+v", m)
	}
}

func TestTypesComplete(t *testing.T) {
	defer func(s []string) { syslogSockets = s }(syslogSockets)
	syslogSockets = nil
	seen := map[string]bool{}
	for _, ti := range Types {
		if seen[ti.Type] {
			t.Errorf("duplicate %s", ti.Type)
		}
		seen[ti.Type] = true
		// every type must be handled by Send (an empty channel fails on a
		// missing setting, never with "unknown channel type")
		d := &Dispatcher{client: http.DefaultClient}
		err := d.Send(Channel{Type: ti.Type, Settings: map[string]string{}}, testEvent("WARNING"))
		if err != nil && strings.Contains(err.Error(), "unknown channel type") {
			t.Errorf("%s not handled", ti.Type)
		}
	}
}
