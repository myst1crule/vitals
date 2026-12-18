// Package notify delivers alert events to notification channels.
// Every integration is available: there are no tiers.
package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/health"
)

// Channel is a notification destination.
type Channel struct {
	ID         string            `json:"id" yaml:"id"`
	Name       string            `json:"name" yaml:"name"`
	Type       string            `json:"type" yaml:"type"`
	Enabled    bool              `json:"enabled" yaml:"enabled"`
	Severities []string          `json:"severities,omitempty" yaml:"severities,omitempty"` // critical, warning, clear
	Alerts     string            `json:"alerts,omitempty" yaml:"alerts,omitempty"`         // simple pattern on alert name
	Hosts      string            `json:"hosts,omitempty" yaml:"hosts,omitempty"`           // simple pattern on hostname
	Classes    string            `json:"classes,omitempty" yaml:"classes,omitempty"`       // simple pattern on alert class
	To         string            `json:"to,omitempty" yaml:"to,omitempty"`                 // only alerts whose "to" matches
	Settings   map[string]string `json:"settings" yaml:"settings"`
	Source     string            `json:"source,omitempty" yaml:"-"`
}

// Field describes one setting of a channel type (for the UI).
type Field struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Secret   bool   `json:"secret,omitempty"`
	Required bool   `json:"required,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

// TypeInfo describes a channel type.
type TypeInfo struct {
	Type   string  `json:"type"`
	Name   string  `json:"name"`
	Fields []Field `json:"fields"`
	UIOnly bool    `json:"-"`
}

// Types lists all supported channel types.
var Types = []TypeInfo{
	{Type: "webhook", Name: "Webhook (JSON)", Fields: []Field{{Key: "url", Label: "URL", Required: true}, {Key: "method", Label: "Method", Hint: "POST"}, {Key: "headers", Label: "Extra headers", Hint: "Key: Value; Key2: Value2"}, {Key: "secret", Label: "Bearer token", Secret: true}}},
	{Type: "slack", Name: "Slack", Fields: []Field{{Key: "url", Label: "Incoming webhook URL", Required: true, Secret: true}, {Key: "channel", Label: "Channel override"}}},
	{Type: "discord", Name: "Discord", Fields: []Field{{Key: "url", Label: "Webhook URL", Required: true, Secret: true}}},
	{Type: "teams", Name: "Microsoft Teams", Fields: []Field{{Key: "url", Label: "Incoming webhook / Workflow URL", Required: true, Secret: true}}},
	{Type: "telegram", Name: "Telegram", Fields: []Field{{Key: "bot_token", Label: "Bot token", Required: true, Secret: true}, {Key: "chat_id", Label: "Chat ID", Required: true}}},
	{Type: "pagerduty", Name: "PagerDuty", Fields: []Field{{Key: "routing_key", Label: "Integration (routing) key", Required: true, Secret: true}}},
	{Type: "opsgenie", Name: "Opsgenie", Fields: []Field{{Key: "api_key", Label: "API key", Required: true, Secret: true}, {Key: "api_url", Label: "API URL", Hint: "https://api.opsgenie.com (EU: https://api.eu.opsgenie.com)"}}},
	{Type: "splunk-oncall", Name: "Splunk On-Call (VictorOps)", Fields: []Field{{Key: "url", Label: "REST endpoint URL incl. routing key", Required: true, Secret: true}}},
	{Type: "alertmanager", Name: "Prometheus Alertmanager", Fields: []Field{{Key: "url", Label: "Alertmanager URL", Required: true, Hint: "http://alertmanager:9093"}}},
	{Type: "ntfy", Name: "ntfy", Fields: []Field{{Key: "server", Label: "Server", Hint: "https://ntfy.sh"}, {Key: "topic", Label: "Topic", Required: true}, {Key: "token", Label: "Access token", Secret: true}}},
	{Type: "gotify", Name: "Gotify", Fields: []Field{{Key: "server", Label: "Server URL", Required: true}, {Key: "token", Label: "App token", Required: true, Secret: true}}},
	{Type: "pushover", Name: "Pushover", Fields: []Field{{Key: "token", Label: "Application token", Required: true, Secret: true}, {Key: "user", Label: "User key", Required: true, Secret: true}}},
	{Type: "mattermost", Name: "Mattermost", Fields: []Field{{Key: "url", Label: "Incoming webhook URL", Required: true, Secret: true}}},
	{Type: "rocketchat", Name: "Rocket.Chat", Fields: []Field{{Key: "url", Label: "Incoming webhook URL", Required: true, Secret: true}}},
	{Type: "googlechat", Name: "Google Chat", Fields: []Field{{Key: "url", Label: "Space webhook URL", Required: true, Secret: true}}},
	{Type: "matrix", Name: "Matrix", Fields: []Field{{Key: "homeserver", Label: "Homeserver URL", Required: true}, {Key: "room_id", Label: "Room ID", Required: true}, {Key: "access_token", Label: "Access token", Required: true, Secret: true}}},
	{Type: "twilio", Name: "SMS (Twilio)", Fields: []Field{{Key: "account_sid", Label: "Account SID", Required: true}, {Key: "auth_token", Label: "Auth token", Required: true, Secret: true}, {Key: "from", Label: "From number", Required: true}, {Key: "to", Label: "To numbers (comma separated)", Required: true}}},
	{Type: "email", Name: "Email (SMTP)", Fields: []Field{{Key: "host", Label: "SMTP host", Required: true}, {Key: "port", Label: "Port", Hint: "587"}, {Key: "username", Label: "Username"}, {Key: "password", Label: "Password", Secret: true}, {Key: "from", Label: "From", Required: true}, {Key: "to", Label: "To (comma separated)", Required: true}, {Key: "tls", Label: "TLS mode", Hint: "starttls | tls | none"}}},
	{Type: "exec", Name: "Custom script (config file only)", UIOnly: true, Fields: []Field{{Key: "command", Label: "Command", Required: true}}},
}

// Delivery is a notification attempt record.
type Delivery struct {
	When    int64  `json:"when"`
	Channel string `json:"channel"`
	Type    string `json:"type"`
	Alert   string `json:"alert"`
	Host    string `json:"host"`
	Status  string `json:"status"`
	Error   string `json:"error,omitempty"`
	Test    bool   `json:"test,omitempty"`
}

// Dispatcher routes events to channels.
type Dispatcher struct {
	channels  func() []Channel
	publicURL string
	queue     chan health.Event
	client    *http.Client

	mu      sync.Mutex
	history []Delivery
	aws     awsCache
}

// New creates a dispatcher. channels returns the current channel list.
func New(channels func() []Channel, publicURL string) *Dispatcher {
	d := &Dispatcher{channels: channels, publicURL: strings.TrimRight(publicURL, "/"), queue: make(chan health.Event, 2000), client: &http.Client{Timeout: 15 * time.Second}}
	for i := 0; i < 4; i++ {
		go d.worker()
	}
	return d
}

// Notify queues an event.
func (d *Dispatcher) Notify(ev health.Event) {
	select {
	case d.queue <- ev:
	default:
		log.Printf("notify: queue full, dropping %s", ev.Alert)
	}
}

// History returns recent deliveries.
func (d *Dispatcher) History() []Delivery {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := append([]Delivery(nil), d.history...)
	sort.Slice(out, func(i, j int) bool { return out[i].When > out[j].When })
	return out
}

func (d *Dispatcher) record(r Delivery) {
	d.mu.Lock()
	d.history = append(d.history, r)
	if len(d.history) > 500 {
		d.history = d.history[len(d.history)-500:]
	}
	d.mu.Unlock()
}

func matchSimple(pattern, s string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "*" {
		return true
	}
	for _, p := range strings.Fields(pattern) {
		neg := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		if ok, _ := path.Match(p, s); ok {
			return !neg
		}
	}
	return false
}

func severityOf(ev health.Event) string {
	switch ev.Status {
	case "CRITICAL":
		return "critical"
	case "WARNING":
		return "warning"
	}
	return "clear"
}

func wants(c Channel, ev health.Event) bool {
	if !c.Enabled {
		return false
	}
	if len(c.Severities) > 0 {
		ok := false
		for _, s := range c.Severities {
			if strings.EqualFold(s, severityOf(ev)) {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	if c.To != "" && ev.To != "" && !matchSimple(c.To, ev.To) {
		return false
	}
	return matchSimple(c.Alerts, ev.Alert) && matchSimple(c.Hosts, ev.Hostname) && matchSimple(c.Classes, ev.Class)
}

func (d *Dispatcher) worker() {
	for ev := range d.queue {
		for _, c := range d.channels() {
			if !wants(c, ev) {
				continue
			}
			var err error
			for attempt := 0; attempt < 3; attempt++ {
				if err = d.Send(c, ev); err == nil {
					break
				}
				time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
			}
			r := Delivery{When: time.Now().Unix(), Channel: c.Name, Type: c.Type, Alert: ev.Alert, Host: ev.Hostname, Status: ev.Status}
			if err != nil {
				r.Error = err.Error()
				log.Printf("notify: %s (%s): %v", c.Name, c.Type, err)
			}
			d.record(r)
		}
	}
}

// Test sends a test notification synchronously.
func (d *Dispatcher) Test(c Channel) error {
	ev := health.Event{When: time.Now().Unix(), Alert: "test_notification", Hostname: hostname(), Chart: "test", Context: "test", OldStatus: "CLEAR", Status: "WARNING",
		ValueStr: "42%", Summary: "Test notification", Info: "This is a test notification from Vitals. If you can read this, the channel works.", Class: "Test", Instance: "test|test|test"}
	err := d.Send(c, ev)
	r := Delivery{When: time.Now().Unix(), Channel: c.Name, Type: c.Type, Alert: ev.Alert, Host: ev.Hostname, Status: ev.Status, Test: true}
	if err != nil {
		r.Error = err.Error()
	}
	d.record(r)
	return err
}

func hostname() string { h, _ := os.Hostname(); return h }

// ---- formatting ----

func emoji(st string) string {
	switch st {
	case "CRITICAL":
		return "🔴"
	case "WARNING":
		return "🟠"
	case "CLEAR":
		return "🟢"
	}
	return "⚪"
}

func color(st string) string {
	switch st {
	case "CRITICAL":
		return "#e5484d"
	case "WARNING":
		return "#f5a524"
	case "CLEAR":
		return "#30a46c"
	}
	return "#8b8d98"
}

func title(ev health.Event) string {
	verb := ev.Status
	if ev.Status == "CLEAR" || ev.Status == "REMOVED" {
		verb = "RECOVERED"
	}
	return fmt.Sprintf("[%s] %s on %s: %s", verb, ev.Alert, ev.Hostname, ev.ValueStr)
}

func dur(s int64) string {
	if s <= 0 {
		return ""
	}
	return (time.Duration(s) * time.Second).String()
}

func (d *Dispatcher) link(ev health.Event) string {
	if d.publicURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/#/alerts?host=%s&alert=%s", d.publicURL, url.QueryEscape(ev.Host), url.QueryEscape(ev.Alert))
}

func (d *Dispatcher) text(ev health.Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", emoji(ev.Status), title(ev))
	if ev.Summary != "" {
		fmt.Fprintf(&b, "%s\n", ev.Summary)
	}
	if ev.Info != "" {
		fmt.Fprintf(&b, "%s\n", ev.Info)
	}
	fmt.Fprintf(&b, "Chart: %s | Status: %s → %s", ev.Chart, ev.OldStatus, ev.Status)
	if s := dur(ev.Duration); s != "" {
		fmt.Fprintf(&b, " (was %s for %s)", strings.ToLower(ev.OldStatus), s)
	}
	if l := d.link(ev); l != "" {
		fmt.Fprintf(&b, "\n%s", l)
	}
	return b.String()
}

// ---- delivery ----

func (d *Dispatcher) post(u string, body any, headers map[string]string) error {
	var rd io.Reader
	ct := "application/json"
	switch b := body.(type) {
	case string:
		rd, ct = strings.NewReader(b), "text/plain; charset=utf-8"
	case url.Values:
		rd, ct = strings.NewReader(b.Encode()), "application/x-www-form-urlencoded"
	default:
		js, _ := json.Marshal(body)
		rd = bytes.NewReader(js)
	}
	method := "POST"
	if m := headers["__method"]; m != "" {
		method = m
		delete(headers, "__method")
	}
	req, err := http.NewRequest(method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", ct)
	req.Header.Set("User-Agent", "vitals-notify")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func req(c Channel, keys ...string) error {
	for _, k := range keys {
		if strings.TrimSpace(c.Settings[k]) == "" {
			return fmt.Errorf("setting %q is required", k)
		}
	}
	return nil
}

// Send delivers one event to one channel.
func (d *Dispatcher) Send(c Channel, ev health.Event) error {
	s := c.Settings
	if s == nil {
		s = map[string]string{}
		c.Settings = s
	}
	txt := d.text(ev)
	switch c.Type {
	case "webhook":
		if err := req(c, "url"); err != nil {
			return err
		}
		h := map[string]string{}
		if s["method"] != "" {
			h["__method"] = strings.ToUpper(s["method"])
		}
		for _, kv := range strings.Split(s["headers"], ";") {
			if i := strings.Index(kv, ":"); i > 0 {
				h[strings.TrimSpace(kv[:i])] = strings.TrimSpace(kv[i+1:])
			}
		}
		if s["secret"] != "" {
			h["Authorization"] = "Bearer " + s["secret"]
		}
		payload := map[string]any{"event": ev, "value": ev.Value, "title": title(ev), "message": txt, "severity": severityOf(ev), "link": d.link(ev)}
		return d.post(s["url"], payload, h)
	case "slack", "mattermost", "rocketchat":
		if err := req(c, "url"); err != nil {
			return err
		}
		p := map[string]any{"text": emoji(ev.Status) + " " + title(ev), "attachments": []map[string]any{{
			"color": color(ev.Status), "title": ev.Summary, "text": ev.Info, "title_link": d.link(ev),
			"fields": []map[string]any{{"title": "Chart", "value": ev.Chart, "short": true}, {"title": "Status", "value": ev.OldStatus + " → " + ev.Status, "short": true}},
			"footer": "Vitals", "ts": ev.When}}}
		if s["channel"] != "" {
			p["channel"] = s["channel"]
		}
		return d.post(s["url"], p, nil)
	case "discord":
		if err := req(c, "url"); err != nil {
			return err
		}
		col, _ := strconv.ParseInt(strings.TrimPrefix(color(ev.Status), "#"), 16, 64)
		return d.post(s["url"], map[string]any{"username": "Vitals", "embeds": []map[string]any{{
			"title": emoji(ev.Status) + " " + title(ev), "description": strings.TrimSpace(ev.Summary + "\n" + ev.Info), "color": col, "url": d.link(ev),
			"fields":    []map[string]any{{"name": "Chart", "value": ev.Chart, "inline": true}, {"name": "Status", "value": ev.OldStatus + " → " + ev.Status, "inline": true}},
			"timestamp": time.Unix(ev.When, 0).UTC().Format(time.RFC3339)}}}, nil)
	case "teams":
		if err := req(c, "url"); err != nil {
			return err
		}
		return d.post(s["url"], map[string]any{"@type": "MessageCard", "@context": "https://schema.org/extensions", "themeColor": strings.TrimPrefix(color(ev.Status), "#"),
			"summary": title(ev), "title": emoji(ev.Status) + " " + title(ev), "text": strings.ReplaceAll(txt, "\n", "<br>")}, nil)
	case "googlechat":
		if err := req(c, "url"); err != nil {
			return err
		}
		return d.post(s["url"], map[string]any{"text": txt}, nil)
	case "telegram":
		if err := req(c, "bot_token", "chat_id"); err != nil {
			return err
		}
		return d.post("https://api.telegram.org/bot"+s["bot_token"]+"/sendMessage", map[string]any{"chat_id": s["chat_id"], "text": txt, "disable_web_page_preview": true}, nil)
	case "pagerduty":
		if err := req(c, "routing_key"); err != nil {
			return err
		}
		action := "trigger"
		if ev.Status == "CLEAR" || ev.Status == "REMOVED" {
			action = "resolve"
		}
		sev := map[string]string{"CRITICAL": "critical", "WARNING": "warning"}[ev.Status]
		if sev == "" {
			sev = "info"
		}
		return d.post("https://events.pagerduty.com/v2/enqueue", map[string]any{"routing_key": s["routing_key"], "event_action": action, "dedup_key": ev.Instance,
			"payload": map[string]any{"summary": title(ev), "source": ev.Hostname, "severity": sev, "component": ev.Component, "group": ev.Type, "class": ev.Class,
				"custom_details": map[string]any{"info": ev.Info, "chart": ev.Chart, "value": ev.ValueStr, "previous_status": ev.OldStatus}},
			"links": linkList(d.link(ev))}, nil)
	case "opsgenie":
		if err := req(c, "api_key"); err != nil {
			return err
		}
		base := strings.TrimRight(s["api_url"], "/")
		if base == "" {
			base = "https://api.opsgenie.com"
		}
		h := map[string]string{"Authorization": "GenieKey " + s["api_key"]}
		alias := strings.ReplaceAll(ev.Instance, "|", "_")
		if ev.Status == "CLEAR" || ev.Status == "REMOVED" {
			return d.post(base+"/v2/alerts/"+url.PathEscape(alias)+"/close?identifierType=alias", map[string]any{"source": "vitals", "note": title(ev)}, h)
		}
		prio := "P3"
		if ev.Status == "CRITICAL" {
			prio = "P1"
		}
		return d.post(base+"/v2/alerts", map[string]any{"message": trunc(title(ev), 130), "alias": alias, "description": txt, "priority": prio, "source": ev.Hostname,
			"tags": []string{ev.Class, ev.Type, ev.Component}, "entity": ev.Hostname}, h)
	case "splunk-oncall":
		if err := req(c, "url"); err != nil {
			return err
		}
		mt := map[string]string{"CRITICAL": "CRITICAL", "WARNING": "WARNING"}[ev.Status]
		if mt == "" {
			mt = "RECOVERY"
		}
		return d.post(s["url"], map[string]any{"message_type": mt, "entity_id": ev.Instance, "entity_display_name": title(ev), "state_message": txt, "monitoring_tool": "vitals", "host_name": ev.Hostname}, nil)
	case "alertmanager":
		if err := req(c, "url"); err != nil {
			return err
		}
		a := map[string]any{"labels": map[string]string{"alertname": ev.Alert, "instance": ev.Hostname, "severity": severityOf(ev), "chart": ev.Chart, "context": ev.Context, "source": "vitals"},
			"annotations": map[string]string{"summary": ev.Summary, "description": ev.Info, "value": ev.ValueStr}, "startsAt": time.Unix(ev.When, 0).UTC().Format(time.RFC3339)}
		if l := d.link(ev); l != "" {
			a["generatorURL"] = l
		}
		if ev.Status == "CLEAR" || ev.Status == "REMOVED" {
			a["endsAt"] = time.Unix(ev.When, 0).UTC().Format(time.RFC3339)
		}
		return d.post(strings.TrimRight(s["url"], "/")+"/api/v2/alerts", []any{a}, nil)
	case "ntfy":
		if err := req(c, "topic"); err != nil {
			return err
		}
		server := strings.TrimRight(s["server"], "/")
		if server == "" {
			server = "https://ntfy.sh"
		}
		prio := map[string]string{"CRITICAL": "urgent", "WARNING": "high"}[ev.Status]
		if prio == "" {
			prio = "default"
		}
		h := map[string]string{"Title": title(ev), "Priority": prio, "Tags": strings.ToLower(ev.Status)}
		if l := d.link(ev); l != "" {
			h["Click"] = l
		}
		if s["token"] != "" {
			h["Authorization"] = "Bearer " + s["token"]
		}
		return d.post(server+"/"+url.PathEscape(s["topic"]), strings.TrimSpace(ev.Summary+"\n"+ev.Info), h)
	case "gotify":
		if err := req(c, "server", "token"); err != nil {
			return err
		}
		prio := map[string]int{"CRITICAL": 10, "WARNING": 7}[ev.Status]
		if prio == 0 {
			prio = 3
		}
		return d.post(strings.TrimRight(s["server"], "/")+"/message?token="+url.QueryEscape(s["token"]), map[string]any{"title": title(ev), "message": txt, "priority": prio}, nil)
	case "pushover":
		if err := req(c, "token", "user"); err != nil {
			return err
		}
		prio := map[string]string{"CRITICAL": "1", "WARNING": "0"}[ev.Status]
		if prio == "" {
			prio = "-1"
		}
		v := url.Values{"token": {s["token"]}, "user": {s["user"]}, "title": {title(ev)}, "message": {strings.TrimSpace(ev.Summary + "\n" + ev.Info)}, "priority": {prio}}
		if l := d.link(ev); l != "" {
			v.Set("url", l)
		}
		return d.post("https://api.pushover.net/1/messages.json", v, nil)
	case "matrix":
		if err := req(c, "homeserver", "room_id", "access_token"); err != nil {
			return err
		}
		txn := strconv.FormatInt(time.Now().UnixNano(), 10)
		u := strings.TrimRight(s["homeserver"], "/") + "/_matrix/client/v3/rooms/" + url.PathEscape(s["room_id"]) + "/send/m.room.message/" + txn
		return d.post(u, map[string]any{"msgtype": "m.text", "body": txt}, map[string]string{"Authorization": "Bearer " + s["access_token"], "__method": "PUT"})
	case "twilio":
		if err := req(c, "account_sid", "auth_token", "from", "to"); err != nil {
			return err
		}
		for _, to := range strings.Split(s["to"], ",") {
			if to = strings.TrimSpace(to); to == "" {
				continue
			}
			v := url.Values{"To": {to}, "From": {s["from"]}, "Body": {trunc(title(ev)+" - "+ev.Summary, 300)}}
			r, _ := http.NewRequest("POST", "https://api.twilio.com/2010-04-01/Accounts/"+url.PathEscape(s["account_sid"])+"/Messages.json", strings.NewReader(v.Encode()))
			r.SetBasicAuth(s["account_sid"], s["auth_token"])
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, err := d.client.Do(r)
			if err != nil {
				return err
			}
			resp.Body.Close()
			if resp.StatusCode >= 300 {
				return fmt.Errorf("twilio: HTTP %d", resp.StatusCode)
			}
		}
		return nil
	case "email":
		return d.email(c, title(ev), time.Unix(ev.When, 0), txt)
	case "exec":
		if c.Source != "config" {
			return fmt.Errorf("exec channels can only be defined in the config file")
		}
		if err := req(c, "command"); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", s["command"])
		cmd.Env = append(os.Environ(), "ALERT_NAME="+ev.Alert, "ALERT_STATUS="+ev.Status, "ALERT_OLD_STATUS="+ev.OldStatus, "ALERT_HOST="+ev.Hostname,
			"ALERT_CHART="+ev.Chart, "ALERT_VALUE="+ev.ValueStr, "ALERT_SUMMARY="+ev.Summary, "ALERT_INFO="+ev.Info, "ALERT_CLASS="+ev.Class, "ALERT_TITLE="+title(ev))
		js, _ := json.Marshal(ev)
		cmd.Stdin = bytes.NewReader(js)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %s", err, trunc(string(out), 200))
		}
		return nil
	}
	if ok, err := d.sendMore(c, ev); ok {
		return err
	}
	return fmt.Errorf("unknown channel type %q", c.Type)
}

func linkList(l string) []map[string]string {
	if l == "" {
		return nil
	}
	return []map[string]string{{"href": l, "text": "Open in Vitals"}}
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func (d *Dispatcher) email(c Channel, subject string, when time.Time, txt string) error {
	s := c.Settings
	if err := req(c, "host", "from", "to"); err != nil {
		return err
	}
	port := s["port"]
	if port == "" {
		port = "587"
	}
	addr := net.JoinHostPort(s["host"], port)
	var to []string
	for _, t := range strings.Split(s["to"], ",") {
		if t = strings.TrimSpace(t); t != "" {
			to = append(to, t)
		}
	}
	msg := "From: " + s["from"] + "\r\nTo: " + strings.Join(to, ", ") + "\r\nSubject: " + mime.QEncoding.Encode("utf-8", subject) +
		"\r\nDate: " + when.Format(time.RFC1123Z) + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + strings.ReplaceAll(txt, "\n", "\r\n") + "\r\n"
	var auth smtp.Auth
	if s["username"] != "" {
		auth = smtp.PlainAuth("", s["username"], s["password"], s["host"])
	}
	mode := strings.ToLower(s["tls"])
	if mode == "" && port == "465" {
		mode = "tls"
	}
	if mode != "tls" {
		if mode == "none" {
			// plain connection without STARTTLS
			cl, err := smtp.Dial(addr)
			if err != nil {
				return err
			}
			defer cl.Close()
			if auth != nil {
				if err := cl.Auth(auth); err != nil {
					return err
				}
			}
			return sendVia(cl, s["from"], to, msg)
		}
		return smtp.SendMail(addr, auth, s["from"], to, []byte(msg))
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", addr, &tls.Config{ServerName: s["host"]})
	if err != nil {
		return err
	}
	cl, err := smtp.NewClient(conn, s["host"])
	if err != nil {
		return err
	}
	defer cl.Close()
	if auth != nil {
		if err := cl.Auth(auth); err != nil {
			return err
		}
	}
	return sendVia(cl, s["from"], to, msg)
}

func sendVia(cl *smtp.Client, from string, to []string, msg string) error {
	if err := cl.Mail(from); err != nil {
		return err
	}
	for _, t := range to {
		if err := cl.Rcpt(t); err != nil {
			return err
		}
	}
	w, err := cl.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return cl.Quit()
}
