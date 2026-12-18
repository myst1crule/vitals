package notify

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Message is a free-form notification, such as an AI report.
type Message struct {
	Title string // one line
	Text  string // Markdown
	Link  string // optional: where to read the whole message
}

// MessageTypes are the channel types that can carry a Message. Incident
// tools (PagerDuty, Opsgenie, ...) and SMS only take alerts.
var MessageTypes = map[string]bool{
	"webhook": true, "slack": true, "mattermost": true, "rocketchat": true, "discord": true, "teams": true,
	"googlechat": true, "telegram": true, "ntfy": true, "gotify": true, "pushover": true, "matrix": true,
	"email": true, "exec": true, "flock": true, "pushbullet": true,
}

// clip shortens text to n bytes on a line or rune boundary and points to the
// full message.
func clip(m Message, n int) string {
	if len(m.Text) <= n {
		return m.Text
	}
	more := "\n\n…"
	if m.Link != "" {
		more = "\n\n… (continued: " + m.Link + ")"
	}
	cut := n - len(more)
	if cut < 0 {
		cut = 0
	}
	s := m.Text[:cut]
	if i := strings.LastIndex(s, "\n"); i > cut/2 {
		s = s[:i]
	}
	for len(s) > 0 && !utf8Start(s[len(s)-1]) {
		s = s[:len(s)-1]
	}
	return strings.TrimRight(s, " \n") + more
}

func utf8Start(b byte) bool { return b < 0x80 || b >= 0xC0 }

// SendMessage delivers m to channel c.
func (d *Dispatcher) SendMessage(c Channel, m Message) error {
	err := d.sendMessage(c, m)
	st := "sent"
	if err != nil {
		st = "failed"
	}
	r := Delivery{When: time.Now().Unix(), Channel: c.Name, Type: c.Type, Alert: m.Title, Host: hostname(), Status: st}
	if err != nil {
		r.Error = err.Error()
	}
	d.record(r)
	return err
}

func (d *Dispatcher) sendMessage(c Channel, m Message) error {
	s := c.Settings
	if s == nil {
		s = map[string]string{}
	}
	if !MessageTypes[c.Type] {
		return fmt.Errorf("%s channels only carry alerts", c.Type)
	}
	full := m.Text
	if m.Link != "" {
		full += "\n\n" + m.Link
	}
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
		return d.post(s["url"], map[string]any{"type": "report", "title": m.Title, "message": m.Text, "link": m.Link}, h)
	case "slack", "mattermost", "rocketchat":
		if err := req(c, "url"); err != nil {
			return err
		}
		p := map[string]any{"text": "*" + m.Title + "*\n" + clip(m, 35000)}
		if s["channel"] != "" {
			p["channel"] = s["channel"]
		}
		return d.post(s["url"], p, nil)
	case "discord":
		if err := req(c, "url"); err != nil {
			return err
		}
		return d.post(s["url"], map[string]any{"username": "Vitals", "embeds": []map[string]any{{
			"title": trunc(m.Title, 250), "description": clip(m, 4000), "url": m.Link, "color": 0x3b82f6,
			"timestamp": time.Now().UTC().Format(time.RFC3339)}}}, nil)
	case "teams":
		if err := req(c, "url"); err != nil {
			return err
		}
		return d.post(s["url"], map[string]any{"@type": "MessageCard", "@context": "https://schema.org/extensions", "themeColor": "3b82f6",
			"summary": m.Title, "title": m.Title, "text": clip(m, 20000)}, nil)
	case "googlechat":
		if err := req(c, "url"); err != nil {
			return err
		}
		return d.post(s["url"], map[string]any{"text": "*" + m.Title + "*\n" + clip(m, 4000)}, nil)
	case "telegram":
		if err := req(c, "bot_token", "chat_id"); err != nil {
			return err
		}
		return d.post("https://api.telegram.org/bot"+s["bot_token"]+"/sendMessage", map[string]any{"chat_id": s["chat_id"], "text": m.Title + "\n\n" + clip(m, 3900), "disable_web_page_preview": true}, nil)
	case "ntfy":
		if err := req(c, "topic"); err != nil {
			return err
		}
		server := strings.TrimRight(s["server"], "/")
		if server == "" {
			server = "https://ntfy.sh"
		}
		h := map[string]string{"Title": m.Title, "Markdown": "yes", "Tags": "memo"}
		if m.Link != "" {
			h["Click"] = m.Link
		}
		if s["token"] != "" {
			h["Authorization"] = "Bearer " + s["token"]
		}
		return d.post(server+"/"+url.PathEscape(s["topic"]), clip(m, 4000), h)
	case "gotify":
		if err := req(c, "server", "token"); err != nil {
			return err
		}
		return d.post(strings.TrimRight(s["server"], "/")+"/message?token="+url.QueryEscape(s["token"]), map[string]any{
			"title": m.Title, "message": full, "priority": 3, "extras": map[string]any{"client::display": map[string]string{"contentType": "text/markdown"}}}, nil)
	case "pushover":
		if err := req(c, "token", "user"); err != nil {
			return err
		}
		v := url.Values{"token": {s["token"]}, "user": {s["user"]}, "title": {trunc(m.Title, 250)}, "message": {clip(m, 1000)}, "priority": {"-1"}}
		if m.Link != "" {
			v.Set("url", m.Link)
		}
		return d.post("https://api.pushover.net/1/messages.json", v, nil)
	case "matrix":
		if err := req(c, "homeserver", "room_id", "access_token"); err != nil {
			return err
		}
		txn := strconv.FormatInt(time.Now().UnixNano(), 10)
		u := strings.TrimRight(s["homeserver"], "/") + "/_matrix/client/v3/rooms/" + url.PathEscape(s["room_id"]) + "/send/m.room.message/" + txn
		return d.post(u, map[string]any{"msgtype": "m.text", "body": m.Title + "\n\n" + full}, map[string]string{"Authorization": "Bearer " + s["access_token"], "__method": "PUT"})
	case "flock":
		if err := req(c, "url"); err != nil {
			return err
		}
		return d.post(s["url"], map[string]any{"sendAs": map[string]string{"name": "Vitals"}, "text": m.Title + "\n\n" + clip(m, 3800)}, nil)
	case "pushbullet":
		if err := req(c, "access_token"); err != nil {
			return err
		}
		return d.pushbullet(s, m.Title, clip(m, 8000), m.Link)
	case "email":
		return d.email(c, m.Title, time.Now(), full)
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
		cmd.Env = append(os.Environ(), "VITALS_MESSAGE_TYPE=report", "VITALS_MESSAGE_TITLE="+m.Title, "VITALS_MESSAGE_LINK="+m.Link)
		cmd.Stdin = bytes.NewReader([]byte(m.Text))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %s", err, trunc(string(out), 200))
		}
		return nil
	}
	return fmt.Errorf("unknown channel type %q", c.Type)
}
