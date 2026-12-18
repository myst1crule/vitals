// Package state persists objects managed from the dashboard: notification
// channels, silencing rules, custom alerts, dashboards, users, API tokens and
// the audit log.
package state

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"vitals/internal/health"
	"vitals/internal/notify"
)

// Dashboard is a user-built dashboard. Spec is owned by the UI.
type Dashboard struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Owner       string          `json:"owner,omitempty"`
	Created     int64           `json:"created"`
	Updated     int64           `json:"updated"`
	Spec        json.RawMessage `json:"spec"`
}

// User is a dashboard account.
type User struct {
	Username string `json:"username"`
	Role     string `json:"role"` // admin | manager | viewer
	Hash     string `json:"hash,omitempty"`
	Salt     string `json:"salt,omitempty"`
	Created  int64  `json:"created"`
	Disabled bool   `json:"disabled,omitempty"`
}

// Token is an API token.
type Token struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Hash     string `json:"hash,omitempty"`
	Role     string `json:"role"`
	Owner    string `json:"owner"`
	Created  int64  `json:"created"`
	LastUsed int64  `json:"last_used,omitempty"`
}

// AuditEntry records a change.
type AuditEntry struct {
	When   int64  `json:"when"`
	User   string `json:"user"`
	IP     string `json:"ip,omitempty"`
	Action string `json:"action"`
	Target string `json:"target,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type data struct {
	Channels   []notify.Channel    `json:"channels"`
	Silences   []health.Silence    `json:"silences"`
	Alerts     []*health.Def       `json:"alerts"`
	Dashboards []Dashboard         `json:"dashboards"`
	Users      []User              `json:"users"`
	Tokens     []Token             `json:"tokens"`
	Push       []notify.PushDevice `json:"push_devices,omitempty"`
	// Extra holds settings other packages own (e.g. "ai", "ai_reports").
	Extra map[string]json.RawMessage `json:"extra,omitempty"`
}

// Store is the persistent state.
type Store struct {
	dir string
	mu  sync.RWMutex
	d   data

	auditMu sync.Mutex
	audit   []AuditEntry
	onAlert []func()
}

// Open loads state from dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir}
	if b, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		if err := json.Unmarshal(b, &s.d); err != nil {
			return nil, err
		}
	}
	for _, a := range s.d.Alerts {
		a.Source = "custom"
	}
	for i := range s.d.Channels {
		s.d.Channels[i].Source = "ui"
	}
	if f, err := os.Open(filepath.Join(dir, "audit.jsonl")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var e AuditEntry
			if json.Unmarshal(sc.Bytes(), &e) == nil {
				s.audit = append(s.audit, e)
			}
		}
		f.Close()
		if len(s.audit) > 5000 {
			s.audit = s.audit[len(s.audit)-5000:]
		}
	}
	return s, nil
}

func (s *Store) save() error {
	b, err := json.MarshalIndent(s.d, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "state.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, "state.json"))
}

// NewID returns a random id.
func NewID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// OnAlertsChanged registers a callback for custom alert changes.
func (s *Store) OnAlertsChanged(fn func()) { s.onAlert = append(s.onAlert, fn) }

func (s *Store) alertsChanged() {
	for _, fn := range s.onAlert {
		go fn()
	}
}

// ---- settings owned by other packages ----

// Extra returns the stored value of key (nil when unset).
func (s *Store) Extra(key string) json.RawMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append(json.RawMessage(nil), s.d.Extra[key]...)
}

// PutExtra stores v (JSON-encoded) under key; nil deletes it.
func (s *Store) PutExtra(key string, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v == nil {
		delete(s.d.Extra, key)
		return s.save()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if s.d.Extra == nil {
		s.d.Extra = map[string]json.RawMessage{}
	}
	s.d.Extra[key] = b
	return s.save()
}

// ---- channels ----

func (s *Store) Channels() []notify.Channel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]notify.Channel(nil), s.d.Channels...)
}

func (s *Store) PutChannel(c notify.Channel) (notify.Channel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.Source = "ui"
	if c.ID == "" {
		c.ID = NewID()
	}
	for i := range s.d.Channels {
		if s.d.Channels[i].ID == c.ID {
			// keep secrets the UI did not resend
			for k, v := range s.d.Channels[i].Settings {
				if nv, ok := c.Settings[k]; ok && nv == "********" {
					c.Settings[k] = v
				}
			}
			s.d.Channels[i] = c
			return c, s.save()
		}
	}
	s.d.Channels = append(s.d.Channels, c)
	return c, s.save()
}

func (s *Store) DeleteChannel(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.d.Channels[:0]
	for _, c := range s.d.Channels {
		if c.ID != id {
			out = append(out, c)
		}
	}
	s.d.Channels = out
	return s.save()
}

// ---- silences ----

func (s *Store) Silences() []health.Silence {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]health.Silence(nil), s.d.Silences...)
}

func (s *Store) PutSilence(x health.Silence) (health.Silence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if x.ID == "" {
		x.ID = NewID()
	}
	for i := range s.d.Silences {
		if s.d.Silences[i].ID == x.ID {
			s.d.Silences[i] = x
			return x, s.save()
		}
	}
	s.d.Silences = append(s.d.Silences, x)
	return x, s.save()
}

func (s *Store) DeleteSilence(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.d.Silences[:0]
	for _, x := range s.d.Silences {
		if x.ID != id {
			out = append(out, x)
		}
	}
	s.d.Silences = out
	return s.save()
}

// ---- custom alerts ----

func (s *Store) Alerts() []*health.Def {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]*health.Def(nil), s.d.Alerts...)
}

func (s *Store) PutAlert(d *health.Def) error {
	s.mu.Lock()
	d.Source = "custom"
	replaced := false
	for i := range s.d.Alerts {
		if s.d.Alerts[i].Key() == d.Key() {
			s.d.Alerts[i] = d
			replaced = true
		}
	}
	if !replaced {
		s.d.Alerts = append(s.d.Alerts, d)
	}
	err := s.save()
	s.mu.Unlock()
	s.alertsChanged()
	return err
}

func (s *Store) DeleteAlert(name string) error {
	s.mu.Lock()
	out := s.d.Alerts[:0]
	for _, a := range s.d.Alerts {
		if a.Name != name {
			out = append(out, a)
		}
	}
	s.d.Alerts = out
	err := s.save()
	s.mu.Unlock()
	s.alertsChanged()
	return err
}

// ---- dashboards ----

func (s *Store) Dashboards() []Dashboard {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Dashboard(nil), s.d.Dashboards...)
}

func (s *Store) PutDashboard(d Dashboard) (Dashboard, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	d.Updated = now
	if d.ID == "" {
		d.ID = NewID()
	}
	for i := range s.d.Dashboards {
		if s.d.Dashboards[i].ID == d.ID {
			d.Created = s.d.Dashboards[i].Created
			s.d.Dashboards[i] = d
			return d, s.save()
		}
	}
	d.Created = now
	s.d.Dashboards = append(s.d.Dashboards, d)
	return d, s.save()
}

func (s *Store) DeleteDashboard(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.d.Dashboards[:0]
	for _, d := range s.d.Dashboards {
		if d.ID != id {
			out = append(out, d)
		}
	}
	s.d.Dashboards = out
	return s.save()
}

// ---- users & tokens ----

func (s *Store) Users() []User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]User(nil), s.d.Users...)
}

func (s *Store) User(name string) (User, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.d.Users {
		if u.Username == name {
			return u, true
		}
	}
	return User{}, false
}

func (s *Store) PutUser(u User) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.d.Users {
		if s.d.Users[i].Username == u.Username {
			if u.Hash == "" {
				u.Hash, u.Salt = s.d.Users[i].Hash, s.d.Users[i].Salt
			}
			u.Created = s.d.Users[i].Created
			s.d.Users[i] = u
			return s.save()
		}
	}
	u.Created = time.Now().Unix()
	s.d.Users = append(s.d.Users, u)
	return s.save()
}

func (s *Store) DeleteUser(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.d.Users[:0]
	for _, u := range s.d.Users {
		if u.Username != name {
			out = append(out, u)
		}
	}
	s.d.Users = out
	return s.save()
}

func (s *Store) Tokens() []Token {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Token(nil), s.d.Tokens...)
}

func (s *Store) PutToken(t Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.d.Tokens {
		if s.d.Tokens[i].ID == t.ID {
			s.d.Tokens[i] = t
			return s.save()
		}
	}
	s.d.Tokens = append(s.d.Tokens, t)
	return s.save()
}

// TouchToken updates last-used without forcing a save every request.
func (s *Store) TouchToken(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	for i := range s.d.Tokens {
		if s.d.Tokens[i].ID == id && now-s.d.Tokens[i].LastUsed > 300 {
			s.d.Tokens[i].LastUsed = now
			s.save()
		}
	}
}

func (s *Store) DeleteToken(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.d.Tokens[:0]
	for _, t := range s.d.Tokens {
		if t.ID != id {
			out = append(out, t)
		}
	}
	s.d.Tokens = out
	return s.save()
}

// ---- push devices ----

// PushDevices returns the devices subscribed to push notifications.
func (s *Store) PushDevices() []notify.PushDevice {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]notify.PushDevice(nil), s.d.Push...)
}

// PutPushDevice adds or replaces a device (by ID).
func (s *Store) PutPushDevice(d notify.PushDevice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.ID == "" {
		d.ID = NewID()
	}
	for i := range s.d.Push {
		if s.d.Push[i].ID == d.ID {
			s.d.Push[i] = d
			return s.save()
		}
	}
	s.d.Push = append(s.d.Push, d)
	return s.save()
}

// DeletePushDevice removes a device.
func (s *Store) DeletePushDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.d.Push[:0]
	for _, d := range s.d.Push {
		if d.ID != id {
			out = append(out, d)
		}
	}
	s.d.Push = out
	return s.save()
}

// ---- audit ----

// Audit records an entry.
func (s *Store) Audit(e AuditEntry) {
	if e.When == 0 {
		e.When = time.Now().Unix()
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	s.audit = append(s.audit, e)
	if len(s.audit) > 5000 {
		s.audit = s.audit[len(s.audit)-5000:]
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "audit.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		b, _ := json.Marshal(e)
		f.Write(append(b, '\n'))
		f.Close()
	}
}

// AuditLog returns recent entries, newest first.
func (s *Store) AuditLog(limit int) []AuditEntry {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	var out []AuditEntry
	for i := len(s.audit) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		out = append(out, s.audit[i])
	}
	return out
}
