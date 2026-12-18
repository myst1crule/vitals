package notify

// Push notifications to the dashboard installed on phones and desktops
// (Web Push). Each signed-in user registers their own devices and chooses
// what reaches them, as with Netdata's mobile app.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"vitals/internal/health"
	"vitals/internal/webpush"
)

// PushDevice is a browser or phone subscribed to alerts.
type PushDevice struct {
	ID       string `json:"id"`
	User     string `json:"user"`
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	Auth     string `json:"auth"`
	// Alerts is "all" (warnings, criticals and recoveries), "critical"
	// (criticals and their recoveries) or "off".
	Alerts    string `json:"alerts"`
	Hosts     string `json:"hosts,omitempty"` // hostname patterns
	Created   int64  `json:"created"`
	LastSent  int64  `json:"last_sent,omitempty"`
	LastError string `json:"last_error,omitempty"`
}

// PushStore keeps the devices.
type PushStore interface {
	PushDevices() []PushDevice
	PutPushDevice(PushDevice) error
	DeletePushDevice(id string) error
}

// Pusher sends alert events to the devices that want them.
type Pusher struct {
	st     PushStore
	sender *webpush.Sender
	d      *Dispatcher
	queue  chan health.Event
	// Allowed reports whether a device's owner may still receive alerts
	// (the account exists and is enabled).
	Allowed func(user string) bool

	mu   sync.Mutex
	sent map[string]int64 // device id -> last LastSent written
}

// NewPusher starts a pusher. d receives the delivery history (may be nil).
func NewPusher(st PushStore, keys webpush.Keys, subject string, d *Dispatcher) *Pusher {
	p := &Pusher{st: st, sender: &webpush.Sender{Keys: keys, Subject: subject}, d: d, queue: make(chan health.Event, 1000), sent: map[string]int64{}}
	go p.worker() // one worker keeps each device's notifications in order
	return p
}

// PublicKey is the VAPID key browsers subscribe with.
func (p *Pusher) PublicKey() string { return p.sender.Keys.Public }

// Notify queues an alert event.
func (p *Pusher) Notify(ev health.Event) {
	if p == nil {
		return
	}
	select {
	case p.queue <- ev:
	default:
		log.Printf("push: queue full, dropping %s", ev.Alert)
	}
}

func (p *Pusher) worker() {
	for ev := range p.queue {
		var wg sync.WaitGroup
		for _, dev := range p.st.PushDevices() {
			if p.wants(dev, ev) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					p.deliver(dev, ev, false)
				}()
			}
		}
		wg.Wait()
	}
}

func (p *Pusher) wants(dev PushDevice, ev health.Event) bool {
	if p.Allowed != nil && !p.Allowed(dev.User) {
		return false
	}
	switch dev.Alerts {
	case "off":
		return false
	case "critical":
		if ev.Status != "CRITICAL" && ev.OldStatus != "CRITICAL" {
			return false
		}
	}
	return matchSimple(dev.Hosts, ev.Hostname)
}

// pushMessage is what the service worker receives.
type pushMessage struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	Tag    string `json:"tag"`
	URL    string `json:"url"`
	Status string `json:"status"`
	When   int64  `json:"when"`
	Test   bool   `json:"test,omitempty"`
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func pushPayload(ev health.Event, test bool) []byte {
	var body []string
	if ev.Summary != "" {
		body = append(body, ev.Summary)
	}
	if ev.Info != "" && ev.Info != ev.Summary {
		body = append(body, ev.Info)
	}
	if s := dur(ev.Duration); s != "" && ev.OldStatus != "" && ev.OldStatus != "UNINITIALIZED" && ev.OldStatus != "UNDEFINED" {
		body = append(body, fmt.Sprintf("Was %s for %s.", strings.ToLower(ev.OldStatus), s))
	}
	m := pushMessage{Title: clipText(emoji(ev.Status)+" "+title(ev), 200), Body: clipText(strings.Join(body, "\n"), 1500),
		Tag: ev.Instance, Status: ev.Status, When: ev.When, Test: test,
		URL: "./#/alerts?host=" + url.QueryEscape(ev.Host) + "&alert=" + url.QueryEscape(ev.Alert)}
	if m.Tag == "" {
		m.Tag = ev.Hostname + "|" + ev.Alert
	}
	b, _ := json.Marshal(m)
	return b
}

func (p *Pusher) deliver(dev PushDevice, ev health.Event, test bool) error {
	urgency := "normal"
	if ev.Status == "CRITICAL" {
		urgency = "high"
	}
	msg := webpush.Message{Payload: pushPayload(ev, test), TTL: 24 * time.Hour, Urgency: urgency, Topic: webpush.TopicFor(ev.Instance + ev.Hostname)}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err = p.sender.Send(ctx, webpush.Subscription{Endpoint: dev.Endpoint, P256dh: dev.P256dh, Auth: dev.Auth}, msg)
		cancel()
		var pe *webpush.Error
		if err == nil || errors.As(err, &pe) && (pe.Gone() || pe.Status/100 == 4 && pe.Status != 429) || test {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
	}
	var pe *webpush.Error
	gone := errors.As(err, &pe) && pe.Gone()
	if gone {
		log.Printf("push: %s's device %q unsubscribed; removing it", dev.User, dev.Name)
		p.st.DeletePushDevice(dev.ID)
	} else {
		p.note(dev, err)
	}
	if p.d != nil {
		r := Delivery{When: time.Now().Unix(), Channel: "push: " + dev.Name + " (" + dev.User + ")", Type: "push", Alert: ev.Alert, Host: ev.Hostname, Status: ev.Status, Test: test}
		if err != nil {
			r.Error = err.Error()
			if gone {
				r.Error += " (device removed)"
			}
		}
		p.d.record(r)
	}
	return err
}

// note records a device's last delivery, writing state only on changes
// or every ten minutes.
func (p *Pusher) note(dev PushDevice, err error) {
	now := time.Now().Unix()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	p.mu.Lock()
	last := p.sent[dev.ID]
	write := msg != dev.LastError || err == nil && now-last >= 600
	if write && err == nil {
		p.sent[dev.ID] = now
	}
	p.mu.Unlock()
	if !write {
		return
	}
	for _, cur := range p.st.PushDevices() {
		if cur.ID == dev.ID {
			if err == nil {
				cur.LastSent = now
			}
			cur.LastError = msg
			p.st.PutPushDevice(cur)
			return
		}
	}
}

// Test sends a test notification to dev and waits for the push service.
func (p *Pusher) Test(dev PushDevice) error {
	ev := health.Event{When: time.Now().Unix(), Alert: "test_notification", Hostname: hostname(), Chart: "test", Context: "test",
		OldStatus: "CLEAR", Status: "WARNING", ValueStr: "42%", Summary: "Test notification",
		Info: "Push notifications reach this device.", Instance: "vitals-test-" + dev.ID}
	return p.deliver(dev, ev, true)
}

// Notifiers sends events to several notifiers.
type Notifiers []health.Notifier

// Notify implements health.Notifier.
func (ns Notifiers) Notify(ev health.Event) {
	for _, n := range ns {
		if n != nil {
			n.Notify(ev)
		}
	}
}
