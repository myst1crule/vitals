package notify

// More channel types: incident tools, SMS gateways, chat and plain
// protocols (IRC, syslog), so that every destination Netdata's
// alarm-notify.sh or Netdata Cloud can send to is covered.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/cloud"
	"vitals/internal/health"
)

// Service endpoints; tests point them at fakes.
var (
	prowlURL       = "https://api.prowlapp.com/publicapi/add"
	pushbulletURL  = "https://api.pushbullet.com/v2/pushes"
	messagebirdURL = "https://rest.messagebird.com/messages"
	kavenegarURL   = "https://api.kavenegar.com/v1/"
	ilertURL       = "https://api.ilert.com/api/events"
	snsURL         = func(region string) string { return "https://sns." + region + ".amazonaws.com/" }
	syslogSockets  = []string{"/dev/log", "/var/run/syslog", "/var/run/log"}
)

// moreTypes are appended to Types.
var moreTypes = []TypeInfo{
	{Type: "alerta", Name: "Alerta", Fields: []Field{{Key: "url", Label: "API URL", Required: true, Hint: "https://alerta.example.com/api"}, {Key: "api_key", Label: "API key", Secret: true}, {Key: "environment", Label: "Environment", Hint: "Production"}}},
	{Type: "awssns", Name: "Amazon SNS", Fields: []Field{{Key: "topic_arn", Label: "Topic ARN", Required: true, Hint: "arn:aws:sns:us-east-1:123456789012:alerts"}, {Key: "region", Label: "Region", Hint: "taken from the topic ARN"}, {Key: "access_key", Label: "Access key ID", Hint: "empty: environment, ~/.aws/credentials, or the instance/task role"}, {Key: "secret_key", Label: "Secret access key", Secret: true}, {Key: "profile", Label: "Profile in ~/.aws/credentials"}}},
	{Type: "dynatrace", Name: "Dynatrace", Fields: []Field{{Key: "url", Label: "Environment URL", Required: true, Hint: "https://abc12345.live.dynatrace.com"}, {Key: "token", Label: "API token (events.ingest)", Required: true, Secret: true}, {Key: "entity_selector", Label: "Entity selector", Hint: `type(HOST),entityName.equals("web1")`}, {Key: "event_type", Label: "Event type", Hint: "CUSTOM_ALERT (cleared alerts are sent as CUSTOM_INFO)"}}},
	{Type: "flock", Name: "Flock", Fields: []Field{{Key: "url", Label: "Incoming webhook URL", Required: true, Secret: true}}},
	{Type: "ilert", Name: "ilert", Fields: []Field{{Key: "integration_key", Label: "Alert source integration key", Required: true, Secret: true}, {Key: "url", Label: "Events API URL", Hint: "https://api.ilert.com/api/events"}}},
	{Type: "irc", Name: "IRC", Fields: []Field{{Key: "server", Label: "Server", Required: true, Hint: "irc.libera.chat:6697"}, {Key: "tls", Label: "TLS", Hint: "true | false (default: true on port 6697)"}, {Key: "channels", Label: "Channels or nicks", Required: true, Hint: "#ops, #alerts"}, {Key: "nick", Label: "Nickname", Hint: "vt-<hostname>"}, {Key: "realname", Label: "Real name", Hint: "Vitals"}, {Key: "password", Label: "Server password", Secret: true}}},
	{Type: "kafka", Name: "Kafka (REST proxy)", Fields: []Field{{Key: "url", Label: "Topic URL", Required: true, Hint: "http://kafka-rest:8082/topics/vitals-alerts"}, {Key: "username", Label: "Username"}, {Key: "password", Label: "Password", Secret: true}}},
	{Type: "kavenegar", Name: "SMS (Kavenegar)", Fields: []Field{{Key: "api_key", Label: "API key", Required: true, Secret: true}, {Key: "sender", Label: "Sender number"}, {Key: "receptors", Label: "Recipients (comma separated)", Required: true}}},
	{Type: "messagebird", Name: "SMS (MessageBird)", Fields: []Field{{Key: "access_key", Label: "Access key", Required: true, Secret: true}, {Key: "originator", Label: "Originator", Required: true}, {Key: "recipients", Label: "Recipients (comma separated)", Required: true}}},
	{Type: "prowl", Name: "Prowl (iOS)", Fields: []Field{{Key: "api_key", Label: "API key(s), comma separated", Required: true, Secret: true}}},
	{Type: "pushbullet", Name: "Pushbullet", Fields: []Field{{Key: "access_token", Label: "Access token", Required: true, Secret: true}, {Key: "recipients", Label: "Recipients", Hint: "emails and #channel tags; empty: your own devices"}, {Key: "source_device", Label: "Source device iden"}}},
	{Type: "servicenow", Name: "ServiceNow (Event Management)", Fields: []Field{{Key: "url", Label: "Instance URL", Required: true, Hint: "https://acme.service-now.com"}, {Key: "username", Label: "Username", Required: true}, {Key: "password", Label: "Password", Required: true, Secret: true}}},
	{Type: "signl4", Name: "SIGNL4", Fields: []Field{{Key: "url", Label: "Webhook URL (with team secret)", Required: true, Secret: true}}},
	{Type: "smseagle", Name: "SMSEagle", Fields: []Field{{Key: "url", Label: "Device URL", Required: true, Hint: "https://smseagle.local"}, {Key: "access_token", Label: "API access token", Required: true, Secret: true}, {Key: "recipients", Label: "Phone numbers (comma separated)", Required: true}, {Key: "message_type", Label: "Message type", Hint: "sms | mms | ring | tts | tts_advanced"}, {Key: "duration", Label: "Call duration (s)", Hint: "10"}, {Key: "voice_id", Label: "Voice ID (tts_advanced)"}}},
	{Type: "splunk", Name: "Splunk (HTTP Event Collector)", Fields: []Field{{Key: "url", Label: "HEC URL", Required: true, Hint: "https://splunk.example.com:8088"}, {Key: "token", Label: "HEC token", Required: true, Secret: true}, {Key: "index", Label: "Index"}, {Key: "sourcetype", Label: "Source type", Hint: "vitals:alert"}}},
	{Type: "syslog", Name: "Syslog", Fields: []Field{{Key: "targets", Label: "Targets", Hint: "[[facility.level][@host[:port]]/]prefix, space separated; empty: local syslog"}, {Key: "facility", Label: "Default facility", Hint: "local6"}, {Key: "format", Label: "Format", Hint: "rfc3164 | rfc5424"}, {Key: "protocol", Label: "Remote protocol", Hint: "udp | tcp"}}},
	{Type: "smstools3", Name: "SMS (smstools3, config file only)", UIOnly: true, Fields: []Field{{Key: "recipients", Label: "Phone numbers (comma separated)", Required: true}, {Key: "spool_dir", Label: "Outgoing spool directory", Hint: "/var/spool/sms/outgoing"}}},
}

func init() { Types = append(Types, moreTypes...) }

func cleared(ev health.Event) bool { return ev.Status == "CLEAR" || ev.Status == "REMOVED" }

func list(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// do sends req and returns the body; non-2xx is an error.
func (d *Dispatcher) do(req *http.Request) ([]byte, error) {
	req.Header.Set("User-Agent", "vitals-notify")
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return b, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(trunc(string(b), 400)))
	}
	return b, nil
}

// awsCache keeps one credential chain per set of AWS settings, so
// temporary credentials are reused until they expire.
type awsCache struct {
	mu sync.Mutex
	m  map[string]*cloud.AWS
}

func (d *Dispatcher) awsFor(s map[string]string) *cloud.AWS {
	key := s["access_key"] + "\x00" + s["secret_key"] + "\x00" + s["profile"]
	d.aws.mu.Lock()
	defer d.aws.mu.Unlock()
	if d.aws.m == nil {
		d.aws.m = map[string]*cloud.AWS{}
	}
	a := d.aws.m[key]
	if a == nil {
		a = &cloud.AWS{AccessKey: s["access_key"], SecretKey: s["secret_key"], Profile: s["profile"], Client: d.client}
		d.aws.m[key] = a
	}
	return a
}

// sendMore handles the channel types in moreTypes.
func (d *Dispatcher) sendMore(c Channel, ev health.Event) (bool, error) {
	s := c.Settings
	txt := d.text(ev)
	sev := severityOf(ev)
	switch c.Type {
	case "alerta":
		if err := req(c, "url"); err != nil {
			return true, err
		}
		env := s["environment"]
		if env == "" {
			env = "Production"
		}
		asev := map[string]string{"critical": "critical", "warning": "warning"}[sev]
		if asev == "" {
			asev = "cleared"
		}
		group := ev.Class
		if group == "" {
			group = "Performance"
		}
		attrs := map[string]any{"chart": ev.Chart, "context": ev.Context}
		if l := d.link(ev); l != "" {
			attrs["moreInfo"] = fmt.Sprintf(`<a href="%s" target="_blank">View in Vitals</a>`, l)
		}
		h := map[string]string{}
		if s["api_key"] != "" {
			h["Authorization"] = "Key " + s["api_key"]
		}
		return true, d.post(strings.TrimRight(s["url"], "/")+"/alert", map[string]any{
			"resource": ev.Hostname, "event": ev.Alert, "environment": env, "severity": asev, "service": []string{"Vitals"},
			"group": group, "value": ev.ValueStr, "text": strings.TrimSpace(ev.Summary + " " + ev.Info), "origin": "vitals/" + ev.Hostname,
			"type": "vitalsAlert", "tags": []string{"chart:" + ev.Chart, "context:" + ev.Context}, "attributes": attrs,
			"createTime": time.Unix(ev.When, 0).UTC().Format("2006-01-02T15:04:05.000Z"),
		}, h)

	case "awssns":
		if err := req(c, "topic_arn"); err != nil {
			return true, err
		}
		region := s["region"]
		if region == "" {
			region = cloud.RegionFromARN(s["topic_arn"])
		}
		if region == "" {
			return true, fmt.Errorf("no region in the topic ARN; set region")
		}
		body := url.Values{"Action": {"Publish"}, "Version": {"2010-03-31"}, "TopicArn": {s["topic_arn"]},
			"Subject": {snsSubject(title(ev))}, "Message": {txt}}.Encode()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := d.awsFor(s).Do(ctx, d.client, "POST", snsURL(region), region, "sns", []byte(body),
			map[string]string{"Content-Type": "application/x-www-form-urlencoded; charset=utf-8"})
		return true, err

	case "dynatrace":
		if err := req(c, "url", "token"); err != nil {
			return true, err
		}
		et := s["event_type"]
		if et == "" {
			et = "CUSTOM_ALERT"
		}
		if cleared(ev) {
			et = "CUSTOM_INFO"
		}
		props := map[string]string{"source": "Vitals", "host": ev.Hostname, "alert": ev.Alert, "chart": ev.Chart, "context": ev.Context,
			"status": ev.Status, "previous status": ev.OldStatus, "value": ev.ValueStr, "summary": ev.Summary, "info": ev.Info}
		if l := d.link(ev); l != "" {
			props["link"] = l
		}
		p := map[string]any{"eventType": et, "title": title(ev), "properties": props}
		if s["entity_selector"] != "" {
			p["entitySelector"] = s["entity_selector"]
		}
		js, _ := json.Marshal(p)
		r, _ := http.NewRequest("POST", strings.TrimRight(s["url"], "/")+"/api/v2/events/ingest", bytes.NewReader(js))
		r.Header.Set("Content-Type", "application/json; charset=utf-8")
		r.Header.Set("Authorization", "Api-Token "+s["token"])
		b, err := d.do(r)
		if err != nil {
			return true, err
		}
		var out struct {
			Results []struct {
				Status string `json:"status"`
			} `json:"eventIngestResults"`
		}
		if json.Unmarshal(b, &out) == nil {
			for _, x := range out.Results {
				if x.Status != "" && x.Status != "OK" {
					return true, fmt.Errorf("dynatrace: event %s", x.Status)
				}
			}
		}
		return true, nil

	case "flock":
		if err := req(c, "url"); err != nil {
			return true, err
		}
		return true, d.post(s["url"], map[string]any{
			"sendAs": map[string]string{"name": "Vitals on " + ev.Hostname},
			"text":   emoji(ev.Status) + " " + title(ev),
			"attachments": []map[string]any{{"title": ev.Summary, "description": strings.TrimSpace(ev.Info + "\nChart: " + ev.Chart + " | " + ev.OldStatus + " → " + ev.Status),
				"color": color(ev.Status), "url": d.link(ev)}},
		}, nil)

	case "ilert":
		if err := req(c, "integration_key"); err != nil {
			return true, err
		}
		u := s["url"]
		if u == "" {
			u = ilertURL
		}
		et, prio := "ALERT", "HIGH"
		if cleared(ev) {
			et = "RESOLVE"
		} else if ev.Status == "WARNING" {
			prio = "LOW"
		}
		p := map[string]any{"integrationKey": s["integration_key"], "eventType": et, "summary": trunc(title(ev), 255), "details": txt,
			"alertKey": ev.Instance, "priority": prio}
		if l := d.link(ev); l != "" {
			p["links"] = []map[string]string{{"href": l, "text": "Open in Vitals"}}
		}
		return true, d.post(u, p, nil)

	case "irc":
		if err := req(c, "server", "channels"); err != nil {
			return true, err
		}
		lines := []string{emoji(ev.Status) + " " + title(ev)}
		if ev.Summary != "" {
			lines = append(lines, ev.Summary)
		}
		if l := d.link(ev); l != "" {
			lines = append(lines, l)
		}
		return true, ircSend(s, lines)

	case "kafka":
		if err := req(c, "url"); err != nil {
			return true, err
		}
		val := map[string]any{"event": ev, "title": title(ev), "message": txt, "severity": sev, "link": d.link(ev), "source": "vitals"}
		var js []byte
		ct := "application/vnd.kafka.json.v2+json"
		if strings.Contains(s["url"], "/v3/clusters/") {
			// REST proxy v3 (Confluent Cloud): one record per request
			js, _ = json.Marshal(map[string]any{"key": map[string]any{"type": "STRING", "data": ev.Instance}, "value": map[string]any{"type": "JSON", "data": val}})
			ct = "application/json"
		} else {
			js, _ = json.Marshal(map[string]any{"records": []map[string]any{{"key": ev.Instance, "value": val}}})
		}
		r, err := http.NewRequest("POST", s["url"], bytes.NewReader(js))
		if err != nil {
			return true, err
		}
		r.Header.Set("Content-Type", ct)
		r.Header.Set("Accept", "application/vnd.kafka.v2+json, application/json")
		if s["username"] != "" {
			r.SetBasicAuth(s["username"], s["password"])
		}
		b, err := d.do(r)
		if err != nil {
			return true, err
		}
		var out struct {
			Offsets []struct {
				ErrorCode *int   `json:"error_code"`
				Error     string `json:"error"`
			} `json:"offsets"`
			ErrorCode int    `json:"error_code"`
			Message   string `json:"message"`
		}
		if json.Unmarshal(b, &out) == nil {
			for _, o := range out.Offsets {
				if o.ErrorCode != nil && *o.ErrorCode != 0 {
					return true, fmt.Errorf("kafka: %s (code %d)", o.Error, *o.ErrorCode)
				}
			}
			if out.ErrorCode >= 400 {
				return true, fmt.Errorf("kafka: %s (code %d)", out.Message, out.ErrorCode)
			}
		}
		return true, nil

	case "kavenegar":
		if err := req(c, "api_key", "receptors"); err != nil {
			return true, err
		}
		v := url.Values{"receptor": {strings.Join(list(s["receptors"]), ",")}, "message": {trunc(title(ev)+"\n"+ev.Summary, 300)}}
		if s["sender"] != "" {
			v.Set("sender", s["sender"])
		}
		r, _ := http.NewRequest("POST", kavenegarURL+url.PathEscape(s["api_key"])+"/sms/send.json", strings.NewReader(v.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		b, err := d.do(r)
		if err != nil {
			return true, err
		}
		var out struct {
			Return struct {
				Status  int    `json:"status"`
				Message string `json:"message"`
			} `json:"return"`
		}
		if json.Unmarshal(b, &out) == nil && out.Return.Status != 0 && out.Return.Status != 200 {
			return true, fmt.Errorf("kavenegar: %s (%d)", out.Return.Message, out.Return.Status)
		}
		return true, nil

	case "messagebird":
		if err := req(c, "access_key", "originator", "recipients"); err != nil {
			return true, err
		}
		v := url.Values{"originator": {s["originator"]}, "recipients": {strings.Join(list(s["recipients"]), ",")},
			"body": {trunc(title(ev)+" - "+ev.Summary, 300)}, "datacoding": {"auto"}}
		return true, d.post(messagebirdURL, v, map[string]string{"Authorization": "AccessKey " + s["access_key"]})

	case "prowl":
		if err := req(c, "api_key"); err != nil {
			return true, err
		}
		prio := map[string]string{"critical": "2", "warning": "1"}[sev]
		if prio == "" {
			prio = "0"
		}
		v := url.Values{"apikey": {strings.Join(list(s["api_key"]), ",")}, "application": {"Vitals"}, "priority": {prio},
			"event": {trunc(title(ev), 1024)}, "description": {trunc(strings.TrimSpace(ev.Summary+"\n"+ev.Info), 10000)}}
		if l := d.link(ev); l != "" {
			v.Set("url", l)
		}
		return true, d.post(prowlURL, v, nil)

	case "pushbullet":
		if err := req(c, "access_token"); err != nil {
			return true, err
		}
		return true, d.pushbullet(s, emoji(ev.Status)+" "+title(ev), strings.TrimSpace(ev.Summary+"\n"+ev.Info), d.link(ev))

	case "servicenow":
		if err := req(c, "url", "username", "password"); err != nil {
			return true, err
		}
		snSev := map[string]string{"critical": "1", "warning": "4"}[sev]
		if snSev == "" {
			snSev = "0"
		}
		info, _ := json.Marshal(map[string]any{"chart": ev.Chart, "context": ev.Context, "value": ev.ValueStr, "units": ev.Units,
			"previous_status": ev.OldStatus, "class": ev.Class, "component": ev.Component, "link": d.link(ev)})
		js, _ := json.Marshal(map[string]any{"records": []map[string]any{{
			"source": "Vitals", "event_class": "Vitals", "node": ev.Hostname, "type": ev.Alert, "resource": ev.Chart,
			"metric_name": ev.Context, "severity": snSev, "description": txt, "message_key": ev.Instance,
			"time_of_event": time.Unix(ev.When, 0).UTC().Format("2006-01-02 15:04:05"), "additional_info": string(info)}}})
		r, err := http.NewRequest("POST", strings.TrimRight(s["url"], "/")+"/api/global/em/jsonv2", bytes.NewReader(js))
		if err != nil {
			return true, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		r.SetBasicAuth(s["username"], s["password"])
		_, err = d.do(r)
		return true, err

	case "signl4":
		if err := req(c, "url"); err != nil {
			return true, err
		}
		st := "new"
		if cleared(ev) {
			st = "resolved"
		}
		return true, d.post(s["url"], map[string]any{"Title": title(ev), "Message": txt, "Host": ev.Hostname, "Chart": ev.Chart,
			"Value": ev.ValueStr, "Severity": sev, "Link": d.link(ev),
			"X-S4-ExternalID": ev.Instance, "X-S4-Status": st, "X-S4-SourceSystem": "Vitals", "X-S4-Service": ev.Class}, nil)

	case "smseagle":
		if err := req(c, "url", "access_token", "recipients"); err != nil {
			return true, err
		}
		mt := strings.ToLower(s["message_type"])
		path := map[string]string{"": "/api/v2/messages/sms", "sms": "/api/v2/messages/sms", "mms": "/api/v2/messages/mms",
			"ring": "/api/v2/calls/ring", "tts": "/api/v2/calls/tts", "tts_advanced": "/api/v2/calls/tts_advanced", "tts_adv": "/api/v2/calls/tts_advanced"}[mt]
		if path == "" {
			return true, fmt.Errorf("unknown message_type %q", s["message_type"])
		}
		p := map[string]any{"to": list(s["recipients"])}
		if mt != "ring" {
			p["text"] = trunc(title(ev)+"\n"+ev.Summary, 600)
		}
		if strings.HasPrefix(mt, "tts") || mt == "ring" {
			dur := 10
			if n, err := strconv.Atoi(s["duration"]); err == nil && n > 0 {
				dur = n
			}
			p["duration"] = dur
		}
		if strings.HasPrefix(mt, "tts_adv") {
			if n, err := strconv.Atoi(s["voice_id"]); err == nil {
				p["voice_id"] = n
			}
		}
		return true, d.post(strings.TrimRight(s["url"], "/")+path, p, map[string]string{"access-token": s["access_token"]})

	case "splunk":
		if err := req(c, "url", "token"); err != nil {
			return true, err
		}
		u := strings.TrimRight(s["url"], "/")
		if !strings.Contains(u, "/services/collector") {
			u += "/services/collector/event"
		}
		st := s["sourcetype"]
		if st == "" {
			st = "vitals:alert"
		}
		p := map[string]any{"time": ev.When, "host": ev.Hostname, "source": "vitals", "sourcetype": st,
			"event": map[string]any{"alert": ev.Alert, "status": ev.Status, "old_status": ev.OldStatus, "severity": sev, "chart": ev.Chart,
				"context": ev.Context, "value": ev.ValueStr, "units": ev.Units, "summary": ev.Summary, "info": ev.Info, "class": ev.Class,
				"type": ev.Type, "component": ev.Component, "duration": ev.Duration, "link": d.link(ev), "title": title(ev)}}
		if s["index"] != "" {
			p["index"] = s["index"]
		}
		return true, d.post(u, p, map[string]string{"Authorization": "Splunk " + s["token"]})

	case "syslog":
		return true, syslogSend(s, sev, title(ev)+": "+strings.TrimSpace(ev.Summary))

	case "smstools3":
		if c.Source != "config" {
			return true, fmt.Errorf("smstools3 channels can only be defined in the config file")
		}
		if err := req(c, "recipients"); err != nil {
			return true, err
		}
		dir := s["spool_dir"]
		if dir == "" {
			dir = "/var/spool/sms/outgoing"
		}
		return true, smstools(dir, list(s["recipients"]), trunc(title(ev), 160))
	}
	return false, nil
}

func (d *Dispatcher) pushbullet(s map[string]string, ttl, body, link string) error {
	targets := list(s["recipients"])
	if len(targets) == 0 {
		targets = []string{""}
	}
	for _, t := range targets {
		p := map[string]any{"type": "note", "title": ttl, "body": body}
		if link != "" {
			p["type"], p["url"] = "link", link
		}
		if strings.HasPrefix(t, "#") {
			p["channel_tag"] = t[1:]
		} else if t != "" {
			p["email"] = t
		}
		if s["source_device"] != "" {
			p["source_device_iden"] = s["source_device"]
		}
		if err := d.post(pushbulletURL, p, map[string]string{"Access-Token": s["access_token"]}); err != nil {
			return err
		}
	}
	return nil
}

// snsSubject makes a valid SNS subject: printable ASCII, one line, under
// 100 characters.
func snsSubject(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > 99 {
		out = out[:96] + "..."
	}
	return out
}

func smstools(dir string, to []string, msg string) error {
	for _, n := range to {
		var rnd [6]byte
		rand.Read(rnd[:])
		name := "vitals-" + hex.EncodeToString(rnd[:])
		// smsd skips names starting with a dot, so write there first
		tmp := filepath.Join(dir, "."+name)
		if err := os.WriteFile(tmp, []byte("To: "+n+"\n\n"+msg+"\n"), 0o640); err != nil {
			return err
		}
		if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	return nil
}

// ---- IRC ----

func ircNick(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("-_[]\\^{}|", r):
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	n := b.String()
	if len(n) > 16 {
		n = n[:16]
	}
	return n
}

type ircLine struct {
	cmd    string
	params []string
}

func parseIRC(l string) ircLine {
	l = strings.TrimRight(l, "\r\n")
	if strings.HasPrefix(l, "@") { // message tags
		if i := strings.IndexByte(l, ' '); i > 0 {
			l = l[i+1:]
		}
	}
	if strings.HasPrefix(l, ":") {
		i := strings.IndexByte(l, ' ')
		if i < 0 {
			return ircLine{}
		}
		l = l[i+1:]
	}
	head, trailing, hasTrailing := strings.Cut(l, " :")
	if strings.HasPrefix(l, ":") { // no command, only trailing
		return ircLine{}
	}
	f := strings.Fields(head)
	if len(f) == 0 {
		return ircLine{}
	}
	out := ircLine{cmd: strings.ToUpper(f[0]), params: f[1:]}
	if hasTrailing {
		out.params = append(out.params, trailing)
	}
	return out
}

var ircSendErrors = map[string]bool{"401": true, "403": true, "404": true, "405": true, "471": true, "473": true, "474": true, "475": true, "477": true, "489": true}

func ircSend(s map[string]string, lines []string) error {
	addr := s["server"]
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = addr, ""
	}
	useTLS := port == "6697"
	if v := strings.ToLower(s["tls"]); v != "" {
		useTLS = v == "true" || v == "yes" || v == "1" || v == "on"
	}
	if port == "" {
		port = "6667"
		if useTLS {
			port = "6697"
		}
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if useTLS {
		conn, err = tls.DialWithDialer(dialer, "tcp", net.JoinHostPort(host, port), &tls.Config{ServerName: host})
	} else {
		conn, err = dialer.Dial("tcp", net.JoinHostPort(host, port))
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(45 * time.Second))
	w := bufio.NewWriter(conn)
	send := func(format string, a ...any) {
		l := fmt.Sprintf(format, a...)
		l = strings.NewReplacer("\r", " ", "\n", " ").Replace(l)
		if len(l) > 450 {
			l = l[:450]
		}
		w.WriteString(l + "\r\n")
		w.Flush()
	}
	nick := s["nick"]
	if nick == "" {
		nick = "vt-" + hostname()
	}
	nick = ircNick(nick)
	real := s["realname"]
	if real == "" {
		real = "Vitals"
	}
	if s["password"] != "" {
		send("PASS %s", s["password"])
	}
	send("NICK %s", nick)
	send("USER %s 0 * :%s", nick, real)

	rd := bufio.NewScanner(conn)
	rd.Buffer(make([]byte, 4096), 64<<10)
	tries := 0
	registered := false
	for !registered && rd.Scan() {
		m := parseIRC(rd.Text())
		switch m.cmd {
		case "PING":
			send("PONG :%s", strings.Join(m.params, " "))
		case "001":
			registered = true
		case "432", "433", "436", "437": // nick invalid or in use
			if tries++; tries > 3 {
				return fmt.Errorf("irc: nickname %s is not available", nick)
			}
			if len(nick) >= 16 {
				nick = nick[:15]
			}
			nick += "_"
			send("NICK %s", nick)
		case "ERROR", "464", "465":
			return fmt.Errorf("irc: %s", strings.Join(m.params, " "))
		}
	}
	if !registered {
		if err := rd.Err(); err != nil {
			return fmt.Errorf("irc: %v", err)
		}
		return fmt.Errorf("irc: connection closed before registration")
	}
	for _, ch := range list(s["channels"]) {
		if strings.ContainsAny(ch[:1], "#&+!") {
			send("JOIN %s", ch)
		}
		for _, l := range lines {
			send("PRIVMSG %s :%s", ch, l)
		}
	}
	send("QUIT :bye")
	// read to the end so errors are seen and nothing is left unread
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	var errs []string
	for rd.Scan() {
		m := parseIRC(rd.Text())
		if m.cmd == "PING" {
			send("PONG :%s", strings.Join(m.params, " "))
		}
		if ircSendErrors[m.cmd] && len(m.params) > 1 {
			errs = append(errs, strings.Join(m.params[1:], " "))
		}
		if m.cmd == "ERROR" {
			break
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("irc: %s", strings.Join(errs, "; "))
	}
	return nil
}

// ---- syslog ----

var facilities = map[string]int{"kern": 0, "user": 1, "mail": 2, "daemon": 3, "auth": 4, "syslog": 5, "lpr": 6, "news": 7, "uucp": 8, "cron": 9,
	"authpriv": 10, "ftp": 11, "local0": 16, "local1": 17, "local2": 18, "local3": 19, "local4": 20, "local5": 21, "local6": 22, "local7": 23}
var levels = map[string]int{"emerg": 0, "alert": 1, "crit": 2, "err": 3, "error": 3, "warning": 4, "warn": 4, "notice": 5, "info": 6, "debug": 7}

type syslogTarget struct {
	facility, level int
	host            string // host:port, empty for local
	tag             string
}

// parseSyslogTarget reads Netdata's [[facility.level][@host[:port]]/]prefix.
func parseSyslogTarget(t string, facility, level int) (syslogTarget, error) {
	out := syslogTarget{facility: facility, level: level, tag: "vitals"}
	head := ""
	if i := strings.LastIndex(t, "/"); i >= 0 {
		head, t = t[:i], t[i+1:]
	}
	if t != "" {
		out.tag = t
	}
	if i := strings.Index(head, "@"); i >= 0 {
		out.host, head = head[i+1:], head[:i]
		if _, _, err := net.SplitHostPort(out.host); err != nil {
			out.host = net.JoinHostPort(strings.Trim(out.host, "[]"), "514")
		}
	}
	if head != "" {
		fac, lvl, _ := strings.Cut(head, ".")
		f, ok := facilities[strings.ToLower(fac)]
		if !ok {
			return out, fmt.Errorf("syslog: unknown facility %q", fac)
		}
		out.facility = f
		if lvl != "" {
			l, ok := levels[strings.ToLower(lvl)]
			if !ok {
				return out, fmt.Errorf("syslog: unknown level %q", lvl)
			}
			out.level = l
		}
	}
	return out, nil
}

func syslogSend(s map[string]string, sev, msg string) error {
	facility := facilities["local6"]
	if f := strings.ToLower(s["facility"]); f != "" {
		v, ok := facilities[f]
		if !ok {
			return fmt.Errorf("syslog: unknown facility %q", f)
		}
		facility = v
	}
	level := map[string]int{"critical": 2, "warning": 4}[sev]
	if sev == "clear" {
		level = 6
	}
	targets := strings.Fields(s["targets"])
	if len(targets) == 0 {
		targets = []string{""}
	}
	rfc5424 := strings.EqualFold(s["format"], "rfc5424")
	tcp := strings.EqualFold(s["protocol"], "tcp")
	var errs []string
	for _, t := range targets {
		st, err := parseSyslogTarget(t, facility, level)
		if err == nil {
			err = st.send(msg, rfc5424, tcp, time.Now())
		}
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func (st syslogTarget) format(msg string, rfc5424, remote bool, now time.Time) string {
	pri := st.facility*8 + st.level
	msg = strings.NewReplacer("\r", " ", "\n", " ").Replace(msg)
	if rfc5424 {
		return fmt.Sprintf("<%d>1 %s %s %s %d - - %s", pri, now.UTC().Format("2006-01-02T15:04:05.000000Z"), hostname(), st.tag, os.Getpid(), msg)
	}
	if remote {
		return fmt.Sprintf("<%d>%s %s %s[%d]: %s", pri, now.Format(time.Stamp), hostname(), st.tag, os.Getpid(), msg)
	}
	return fmt.Sprintf("<%d>%s %s[%d]: %s", pri, now.Format(time.Stamp), st.tag, os.Getpid(), msg)
}

func (st syslogTarget) send(msg string, rfc5424, tcp bool, now time.Time) error {
	if st.host == "" {
		line := st.format(msg, rfc5424, false, now)
		var last error
		for _, p := range syslogSockets {
			for _, n := range []string{"unixgram", "unix"} {
				c, err := net.DialTimeout(n, p, 2*time.Second)
				if err != nil {
					last = err
					continue
				}
				if n == "unix" {
					line += "\n"
				}
				_, err = c.Write([]byte(line))
				c.Close()
				return err
			}
		}
		return fmt.Errorf("syslog: no local syslog socket: %v", last)
	}
	line := st.format(msg, rfc5424, true, now)
	if tcp {
		c, err := net.DialTimeout("tcp", st.host, 10*time.Second)
		if err != nil {
			return err
		}
		defer c.Close()
		c.SetDeadline(now.Add(10 * time.Second))
		_, err = fmt.Fprintf(c, "%d %s", len(line), line) // RFC 6587 octet counting
		return err
	}
	c, err := net.DialTimeout("udp", st.host, 10*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte(line))
	return err
}
