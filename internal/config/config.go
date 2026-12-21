// Package config loads the YAML configuration.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"

	"vitals/internal/ai"
	"vitals/internal/collectors"
	"vitals/internal/export"
	"vitals/internal/health"
	"vitals/internal/ml"
	"vitals/internal/notify"
	"vitals/internal/plugind"
	"vitals/internal/stream"
)

// Config is the agent configuration.
type Config struct {
	Hostname string            `yaml:"hostname"`
	DataDir  string            `yaml:"data_dir"`
	Labels   map[string]string `yaml:"labels"`

	Web struct {
		Listen    string `yaml:"listen"`
		PublicURL string `yaml:"public_url"`
		TLSCert   string `yaml:"tls_cert"`
		TLSKey    string `yaml:"tls_key"`
	} `yaml:"web"`

	Auth struct {
		Enabled       *bool  `yaml:"enabled"`
		AnonymousRead *bool  `yaml:"anonymous_read"`
		AdminPassword string `yaml:"admin_password"`
	} `yaml:"auth"`

	Storage struct {
		Tier0MB    int64 `yaml:"tier0_disk_mb"`
		Tier1MB    int64 `yaml:"tier1_disk_mb"`
		Tier2MB    int64 `yaml:"tier2_disk_mb"`
		Tier1Every int64 `yaml:"tier1_every_seconds"`
		Tier2Every int64 `yaml:"tier2_every_seconds"`
	} `yaml:"storage"`

	ML ml.Config `yaml:"ml"`

	Collectors struct {
		Proc       *bool                   `yaml:"proc"`
		Apps       *bool                   `yaml:"apps"`
		Cgroups    *bool                   `yaml:"cgroups"`
		Sensors    *bool                   `yaml:"sensors"`
		IdleJitter *bool                   `yaml:"idlejitter"`
		TC         *bool                   `yaml:"tc"`
		Autodetect *bool                   `yaml:"autodetect"`
		AppsGroups []collectors.AppGroup   `yaml:"apps_groups"`
		PluginDirs []string                `yaml:"plugin_dirs"`
		ProcRoot   string                  `yaml:"proc_root"`
		SysRoot    string                  `yaml:"sys_root"`
		Prometheus []collectors.PromJob    `yaml:"prometheus"`
		Nginx      []collectors.ServiceJob `yaml:"nginx"`
		Apache     []collectors.ServiceJob `yaml:"apache"`
		Redis      []collectors.ServiceJob `yaml:"redis"`
		Memcached  []collectors.ServiceJob `yaml:"memcached"`
		HTTPCheck  []collectors.ServiceJob `yaml:"httpcheck"`
		PortCheck  []collectors.ServiceJob `yaml:"portcheck"`
		X509Check  []collectors.ServiceJob `yaml:"x509check"`
		DNSQuery   []collectors.ServiceJob `yaml:"dnsquery"`
	} `yaml:"collectors"`

	Health struct {
		Enabled     *bool         `yaml:"enabled"`
		StockAlerts *bool         `yaml:"stock_alerts"`
		Dirs        []string      `yaml:"config_dirs"`
		Alerts      []*health.Def `yaml:"alerts"`
		// NetdataAlerts loads a Netdata installation's alert files
		// (health.d, in Netdata's format): auto (when one is found), yes or no.
		NetdataAlerts   string `yaml:"netdata_alerts"`
		NetdataStockDir string `yaml:"netdata_stock_dir"` // default: detected, e.g. /usr/lib/netdata/conf.d/health.d
		NetdataUserDir  string `yaml:"netdata_user_dir"`  // default: detected, e.g. /etc/netdata/health.d
	} `yaml:"health"`

	Notifications struct {
		Channels []notify.Channel `yaml:"channels"`
	} `yaml:"notifications"`

	Stream struct {
		stream.Config `yaml:",inline"`
		AcceptAPIKeys []string `yaml:"accept_api_keys"`
	} `yaml:"stream"`

	Exporting []export.Config `yaml:"exporting"`

	// Logs configures the log explorer (the "logs" function).
	// NetdataAPI serves Netdata's agent API at the root of another address,
	// such as ":19999", for tools that expect a Netdata agent there. It is
	// always available under /netdata/ on the dashboard port.
	Push struct {
		// Subject is the mailto: or https: contact given to push services.
		Subject string `yaml:"subject"`
		// Services are the push service hosts devices may subscribe with
		// ("*.example.com" matches subdomains, "*" any host).
		Services []string `yaml:"services"`
	} `yaml:"push"`
	NetdataAPI struct {
		Listen string `yaml:"listen"`
	} `yaml:"netdata_api"`

	Logs struct {
		// Files are extra log files (globs) to offer, besides the systemd
		// journal and the usual files under /var/log.
		Files []string `yaml:"files"`
		// MaxScan is the most entries one query reads (default 250000).
		MaxScan int `yaml:"max_scan"`
	} `yaml:"logs"`

	// Statsd is a StatsD server compatible with Netdata's (enabled by
	// default on 127.0.0.1:8125, UDP and TCP).
	Statsd collectors.StatsdConfig `yaml:"statsd"`

	// Plugins configures external collectors: Netdata's plugins (go.d,
	// python.d, charts.d, ...) and custom ones speaking the same protocol.
	Plugins plugind.Config `yaml:"plugins"`

	// AI configures the troubleshooting assistant, AI reports and the MCP
	// server. Settings saved in the dashboard take precedence.
	AI struct {
		ai.Settings `yaml:",inline"`
		Reports     []ai.Schedule `yaml:"reports"`
		MCP         struct {
			Enabled *bool `yaml:"enabled"`
		} `yaml:"mcp"`
	} `yaml:"ai"`
}

// On returns *b or def when unset.
func On(b *bool, def bool) bool {
	if b == nil {
		return def
	}
	return *b
}

// Default returns the default configuration.
func Default() *Config {
	c := &Config{}
	c.DataDir = "/var/lib/vitals"
	c.Web.Listen = ":19990"
	c.Storage.Tier0MB, c.Storage.Tier1MB, c.Storage.Tier2MB = 512, 256, 128
	c.Storage.Tier1Every, c.Storage.Tier2Every = 60, 3600
	c.ML = ml.DefaultConfig()
	c.Collectors.PluginDirs = []string{"/etc/vitals/plugins.d", "/usr/libexec/vitals/plugins.d"}
	c.Health.Dirs = []string{"/etc/vitals/health.d"}
	c.Statsd.ConfDirs = []string{"/etc/vitals/statsd.d"}
	c.Stream.Replay = time.Hour
	c.Stream.Failback = 5 * time.Minute
	c.AI.Settings = ai.Defaults()
	return c
}

// applyEnv lets containers override a few settings without a config file.
func (c *Config) applyEnv() {
	if v := os.Getenv("VITALS_HOSTNAME"); v != "" {
		c.Hostname = v
	}
	if v := os.Getenv("VITALS_STREAM_DESTINATION"); v != "" {
		c.Stream.Destination = v
	}
	if v := os.Getenv("VITALS_NETDATA_API_LISTEN"); v != "" {
		c.NetdataAPI.Listen = v
	}
	if v := os.Getenv("VITALS_STREAM_API_KEY"); v != "" {
		c.Stream.APIKey = v
	}
	// more log files, directories or globs, separated by commas or spaces
	if v := os.Getenv("VITALS_LOG_PATHS"); v != "" {
		c.Logs.Files = append(c.Logs.Files, strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' || unicode.IsSpace(r) })...)
	}
}

// Load reads path (if non-empty) over the defaults.
func Load(path string) (*Config, error) {
	c := Default()
	if path == "" {
		c.applyEnv()
		return c, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i := range c.AI.Reports {
		r := &c.AI.Reports[i]
		r.Source = "config"
		if r.ID == "" {
			r.ID = fmt.Sprintf("config-%d", i)
		}
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("%s: ai.reports[%d]: %w", path, i, err)
		}
	}
	for i := range c.Notifications.Channels {
		ch := &c.Notifications.Channels[i]
		ch.Source = "config"
		if ch.ID == "" {
			ch.ID = fmt.Sprintf("config-%d", i)
		}
		if ch.Name == "" {
			ch.Name = ch.Type
		}
	}
	for _, a := range c.Health.Alerts {
		a.Source = "config"
	}
	c.applyEnv()
	return c, nil
}

// LoadAlertDirs reads all *.yaml/*.yml alert files from dirs, and *.conf
// files written in Netdata's health.d format.
func LoadAlertDirs(dirs []string) ([]*health.Def, error) {
	var out []*health.Def
	var errs []string
	for _, d := range dirs {
		confs, _ := filepath.Glob(filepath.Join(d, "*.conf"))
		for _, f := range confs {
			fh, err := os.Open(f)
			if err != nil {
				return nil, err
			}
			defs, es := health.ParseNetdataHealth(fh, "file:"+filepath.Base(f))
			fh.Close()
			for _, e := range es {
				errs = append(errs, e.Error())
			}
			out = append(out, defs...)
		}
		files, _ := filepath.Glob(filepath.Join(d, "*.y*ml"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			var defs []*health.Def
			if err := yaml.Unmarshal(b, &defs); err != nil {
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			for _, def := range defs {
				def.Source = "file:" + filepath.Base(f)
			}
			out = append(out, defs...)
		}
	}
	if len(errs) > 0 {
		return out, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return out, nil
}
