// Package auth implements users, roles, sessions and API tokens.
package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"vitals/internal/state"
)

// Roles, lowest to highest.
const (
	RoleNone      = 0
	RoleAnonymous = 1 // read-only metrics/alerts/dashboards without login
	RoleViewer    = 2 // + functions (processes, connections, logs)
	RoleManager   = 3 // + alerts, silences, notifications, dashboards
	RoleAdmin     = 4 // + users, tokens, nodes
)

// RoleLevel maps a role name to its level.
func RoleLevel(r string) int {
	switch r {
	case "admin":
		return RoleAdmin
	case "manager":
		return RoleManager
	case "viewer":
		return RoleViewer
	case "anonymous":
		return RoleAnonymous
	}
	return RoleNone
}

// Identity is the caller of a request.
type Identity struct {
	User  string `json:"user"`
	Role  string `json:"role"`
	Level int    `json:"-"`
	Token string `json:"-"`
}

type session struct {
	user    string
	expires time.Time
}

// Auth authenticates requests.
type Auth struct {
	st            *state.Store
	Enabled       bool
	AnonymousRead bool

	mu       sync.Mutex
	sessions map[string]session
	fails    map[string][]time.Time
}

// New creates the authenticator.
func New(st *state.Store, enabled, anonymousRead bool) *Auth {
	return &Auth{st: st, Enabled: enabled, AnonymousRead: anonymousRead, sessions: map[string]session{}, fails: map[string][]time.Time{}}
}

const iterations = 120_000

// HashPassword returns hash and salt (hex).
func HashPassword(pw string) (string, string) {
	salt := make([]byte, 16)
	rand.Read(salt)
	h, _ := pbkdf2.Key(sha256.New, pw, salt, iterations, 32)
	return hex.EncodeToString(h), hex.EncodeToString(salt)
}

func checkPassword(pw, hash, salt string) bool {
	s, err := hex.DecodeString(salt)
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(hash)
	if err != nil {
		return false
	}
	h, _ := pbkdf2.Key(sha256.New, pw, s, iterations, 32)
	return subtle.ConstantTimeCompare(h, want) == 1
}

func randToken(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func tokenHash(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// EnsureAdmin creates an admin user if no users exist. Returns the generated password ("" if none created).
func (a *Auth) EnsureAdmin(password string) (string, error) {
	if len(a.st.Users()) > 0 {
		if password != "" {
			h, s := HashPassword(password)
			return "", a.st.PutUser(state.User{Username: "admin", Role: "admin", Hash: h, Salt: s})
		}
		return "", nil
	}
	gen := ""
	if password == "" {
		password = randToken(9)
		gen = password
	}
	h, s := HashPassword(password)
	return gen, a.st.PutUser(state.User{Username: "admin", Role: "admin", Hash: h, Salt: s})
}

// SetPassword changes a user's password.
func (a *Auth) SetPassword(user, pw string) error {
	u, ok := a.st.User(user)
	if !ok {
		return errors.New("no such user")
	}
	u.Hash, u.Salt = HashPassword(pw)
	return a.st.PutUser(u)
}

var ErrBadLogin = errors.New("invalid username or password")
var ErrThrottled = errors.New("too many failed attempts, try again in a minute")

// Login validates credentials and returns a session token.
func (a *Auth) Login(user, pw, ip string) (string, error) {
	a.mu.Lock()
	var recent []time.Time
	for _, t := range a.fails[ip] {
		if time.Since(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	a.fails[ip] = recent
	a.mu.Unlock()
	if len(recent) >= 10 {
		return "", ErrThrottled
	}
	u, ok := a.st.User(user)
	if !ok || u.Disabled || !checkPassword(pw, u.Hash, u.Salt) {
		a.mu.Lock()
		a.fails[ip] = append(a.fails[ip], time.Now())
		a.mu.Unlock()
		return "", ErrBadLogin
	}
	tok := randToken(24)
	a.mu.Lock()
	a.sessions[tok] = session{user: user, expires: time.Now().Add(7 * 24 * time.Hour)}
	a.mu.Unlock()
	return tok, nil
}

// Logout invalidates a session.
func (a *Auth) Logout(tok string) {
	a.mu.Lock()
	delete(a.sessions, tok)
	a.mu.Unlock()
}

// DropUserSessions removes all sessions of a user.
func (a *Auth) DropUserSessions(user string) {
	a.mu.Lock()
	for k, s := range a.sessions {
		if s.user == user {
			delete(a.sessions, k)
		}
	}
	a.mu.Unlock()
}

// CreateToken creates an API token, returning the secret once.
func (a *Auth) CreateToken(name, role, owner string) (string, state.Token, error) {
	secret := "vt_" + randToken(20)
	t := state.Token{ID: state.NewID(), Name: name, Hash: tokenHash(secret), Role: role, Owner: owner, Created: time.Now().Unix()}
	return secret, t, a.st.PutToken(t)
}

// Identify returns the caller identity.
func (a *Auth) Identify(r *http.Request) Identity {
	if !a.Enabled {
		return Identity{User: "admin", Role: "admin", Level: RoleAdmin}
	}
	// API token
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		secret := strings.TrimPrefix(h, "Bearer ")
		th := tokenHash(secret)
		for _, t := range a.st.Tokens() {
			if subtle.ConstantTimeCompare([]byte(t.Hash), []byte(th)) == 1 {
				a.st.TouchToken(t.ID)
				return Identity{User: t.Owner + " (token " + t.Name + ")", Role: t.Role, Level: RoleLevel(t.Role)}
			}
		}
	}
	// session cookie
	if c, err := r.Cookie("vitals_session"); err == nil {
		a.mu.Lock()
		s, ok := a.sessions[c.Value]
		if ok && time.Now().After(s.expires) {
			delete(a.sessions, c.Value)
			ok = false
		}
		a.mu.Unlock()
		if ok {
			if u, found := a.st.User(s.user); found && !u.Disabled {
				return Identity{User: u.Username, Role: u.Role, Level: RoleLevel(u.Role), Token: c.Value}
			}
		}
	}
	if a.AnonymousRead {
		return Identity{User: "", Role: "anonymous", Level: RoleAnonymous}
	}
	return Identity{Level: RoleNone}
}
