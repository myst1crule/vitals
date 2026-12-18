package web

import (
	"mime"
	"net/http"
	"strings"
	"time"

	"vitals/internal/auth"
	"vitals/internal/notify"
	"vitals/internal/state"
	"vitals/internal/webpush"
)

// Push notifications: each user registers the browsers and phones that
// should receive alerts.

func init() { mime.AddExtensionType(".webmanifest", "application/manifest+json") }

type pushDeviceView struct {
	ID        string `json:"id"`
	User      string `json:"user"`
	Name      string `json:"name"`
	Endpoint  string `json:"endpoint"`
	Service   string `json:"service"`
	Alerts    string `json:"alerts"`
	Hosts     string `json:"hosts"`
	Created   int64  `json:"created"`
	LastSent  int64  `json:"last_sent,omitempty"`
	LastError string `json:"last_error,omitempty"`
}

func viewDevice(d notify.PushDevice) pushDeviceView {
	svc := d.Endpoint
	if i := strings.Index(svc, "://"); i >= 0 {
		svc = svc[i+3:]
	}
	svc, _, _ = strings.Cut(svc, "/")
	return pushDeviceView{ID: d.ID, User: d.User, Name: d.Name, Endpoint: d.Endpoint, Service: svc, Alerts: d.Alerts, Hosts: d.Hosts,
		Created: d.Created, LastSent: d.LastSent, LastError: d.LastError}
}

func (s *Server) pushStatus(_ http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if s.Push == nil {
		return map[string]any{"available": false}, nil
	}
	all := r.URL.Query().Get("all") != "" && id.Level >= auth.RoleAdmin
	devs := []pushDeviceView{}
	for _, d := range s.State.PushDevices() {
		if all || d.User == id.User {
			devs = append(devs, viewDevice(d))
		}
	}
	return map[string]any{"available": true, "public_key": s.Push.PublicKey(), "devices": devs}, nil
}

// ownDevice finds a device the caller may change.
func (s *Server) ownDevice(devID string, id auth.Identity) (notify.PushDevice, error) {
	for _, d := range s.State.PushDevices() {
		if d.ID == devID {
			if d.User != id.User && id.Level < auth.RoleAdmin {
				return d, httpError{403, "this device belongs to " + d.User}
			}
			return d, nil
		}
	}
	return notify.PushDevice{}, notFound("device")
}

func (s *Server) putPushDevice(_ http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if s.Push == nil {
		return nil, httpError{503, "push notifications are not available"}
	}
	var in struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
		Alerts *string `json:"alerts"`
		Hosts  *string `json:"hosts"`
		// Replaces is the endpoint of the subscription this one renews.
		Replaces string `json:"replaces"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	var dev notify.PushDevice
	if in.ID != "" {
		d, err := s.ownDevice(in.ID, id)
		if err != nil {
			return nil, err
		}
		dev = d
	} else {
		if err := webpush.CheckEndpoint(in.Endpoint, s.Cfg.Push.Services); err != nil {
			return nil, bad("%v", err)
		}
		if _, err := webpush.Encrypt(webpush.Subscription{Endpoint: in.Endpoint, P256dh: in.Keys.P256dh, Auth: in.Keys.Auth}, nil); err != nil {
			return nil, bad("%v", err)
		}
		mine := 0
		for _, d := range s.State.PushDevices() {
			if d.Endpoint == in.Endpoint || in.Replaces != "" && d.Endpoint == in.Replaces && d.User == id.User {
				// the same browser: it now belongs to whoever signed in on it
				dev = d
			} else if d.User == id.User {
				mine++
			}
		}
		if dev.ID == "" && mine >= 25 {
			return nil, bad("you have 25 devices already; remove some first")
		}
		if dev.ID == "" || dev.User != id.User {
			dev = notify.PushDevice{ID: dev.ID, Alerts: "all", Created: time.Now().Unix()}
		}
		dev.User, dev.Endpoint, dev.P256dh, dev.Auth, dev.LastError = id.User, in.Endpoint, in.Keys.P256dh, in.Keys.Auth, ""
		if dev.Name == "" {
			dev.Name = deviceName(r.UserAgent())
		}
	}
	if n := strings.TrimSpace(in.Name); n != "" {
		if len(n) > 80 {
			n = n[:80]
		}
		dev.Name = n
	}
	if in.Alerts != nil {
		switch *in.Alerts {
		case "all", "critical", "off":
			dev.Alerts = *in.Alerts
		default:
			return nil, bad("alerts must be all, critical or off")
		}
	}
	if in.Hosts != nil {
		dev.Hosts = strings.TrimSpace(*in.Hosts)
	}
	if dev.ID == "" {
		dev.ID = state.NewID()
	}
	if err := s.State.PutPushDevice(dev); err != nil {
		return nil, err
	}
	s.audit(r, id, "push.device.save", dev.Name, "alerts: "+dev.Alerts+", hosts: "+dev.Hosts)
	return viewDevice(dev), nil
}

func (s *Server) deletePushDevice(_ http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	d, err := s.ownDevice(r.PathValue("id"), id)
	if err != nil {
		return nil, err
	}
	if err := s.State.DeletePushDevice(d.ID); err != nil {
		return nil, err
	}
	s.audit(r, id, "push.device.delete", d.Name, d.User)
	return nil, nil
}

func (s *Server) testPushDevice(_ http.ResponseWriter, r *http.Request, id auth.Identity) (any, error) {
	if s.Push == nil {
		return nil, httpError{503, "push notifications are not available"}
	}
	d, err := s.ownDevice(r.PathValue("id"), id)
	if err != nil {
		return nil, err
	}
	if err := s.Push.Test(d); err != nil {
		return nil, httpError{502, err.Error()}
	}
	return nil, nil
}

// deviceName guesses "Chrome on Android" from a User-Agent.
func deviceName(ua string) string {
	browser := "Browser"
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "OPR/"):
		browser = "Opera"
	case strings.Contains(ua, "SamsungBrowser"):
		browser = "Samsung Internet"
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/"), strings.Contains(ua, "CriOS/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	osName := ""
	switch {
	case strings.Contains(ua, "iPhone"):
		osName = "iPhone"
	case strings.Contains(ua, "iPad"):
		osName = "iPad"
	case strings.Contains(ua, "Android"):
		osName = "Android"
	case strings.Contains(ua, "Mac OS X"):
		osName = "macOS"
	case strings.Contains(ua, "Windows"):
		osName = "Windows"
	case strings.Contains(ua, "CrOS"):
		osName = "ChromeOS"
	case strings.Contains(ua, "Linux"):
		osName = "Linux"
	}
	if osName == "" {
		return browser
	}
	return browser + " on " + osName
}
