// Package config loads the YAML configuration.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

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
	} `yaml:"health"`

	Notifications struct {
		Channels []notify.Channel `yaml:"channels"`
	} `yaml:"notifications"`

	Stream struct {
		stream.Config `yaml:",inline"`
		AcceptAPIKeys []string `yaml:"accept_api_keys"`
	} `yaml:"stream"`

	Exporting []export.Config `yaml:"exporting"`

	// Plugins configures external collectors: Netdata's plugins (go.d,
	// python.d, charts.d, ...) and custom ones speaking the same protocol.
	Plugins plugind.Config `yaml:"plugins"`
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
	c.Stream.Replay = time.Hour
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
	if v := os.Getenv("VITALS_STREAM_API_KEY"); v != "" {
		c.Stream.APIKey = v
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

// LoadAlertDirs reads all *.yaml/*.yml alert files from dirs.
func LoadAlertDirs(dirs []string) ([]*health.Def, error) {
	var out []*health.Def
	for _, d := range dirs {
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
	return out, nil
}
