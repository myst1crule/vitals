package plugind

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config is the "plugins" section of the agent configuration.
type Config struct {
	// Enabled turns external plugins on or off as a whole (default on).
	Enabled *bool `yaml:"enabled"`
	// RunNew runs every plugin found unless it is disabled (default on),
	// like "enable running new plugins" in netdata.conf.
	RunNew *bool `yaml:"run_new"`
	// UpdateEvery is the default collection frequency in seconds.
	UpdateEvery int `yaml:"update_every"`
	// Directories are extra plugin directories. Vitals' own directories and
	// the plugin directories of a Netdata installation are always searched.
	Directories []string `yaml:"directories"`
	// AutodetectNetdata searches the usual Netdata install locations (default on).
	AutodetectNetdata *bool `yaml:"autodetect_netdata"`
	// Netdata directories handed to plugins. Empty means: derived from the
	// location of the plugin, as a Netdata installation lays them out.
	NetdataUserConfigDir  string `yaml:"netdata_user_config_dir"`
	NetdataStockConfigDir string `yaml:"netdata_stock_config_dir"`
	NetdataStockDataDir   string `yaml:"netdata_stock_data_dir"`
	// ReadNetdataConf applies the [plugins] and [plugin:NAME] sections of
	// netdata.conf in the Netdata user config directory (default on).
	ReadNetdataConf *bool `yaml:"read_netdata_conf"`
	// LogLevel is passed to plugins as NETDATA_LOG_LEVEL (default info).
	LogLevel string `yaml:"log_level"`
	// Plugin holds per-plugin settings, keyed by plugin name (e.g. "go.d").
	Plugin map[string]PluginConfig `yaml:"plugin"`
}

// PluginConfig holds the settings of one plugin.
type PluginConfig struct {
	Enabled        *bool  `yaml:"enabled"`
	UpdateEvery    int    `yaml:"update_every"`
	CommandOptions string `yaml:"command_options"`
}

func on(b *bool, def bool) bool {
	if b == nil {
		return def
	}
	return *b
}

// vitalsDirs are Vitals' own plugin directories.
var vitalsDirs = []string{"/etc/vitals/plugins.d", "/usr/libexec/vitals/plugins.d"}

// netdataDirs are the plugin directories of the usual Netdata installations:
// distribution packages, the static build in /opt/netdata, builds from source,
// the copy that packaging/netdata-plugins.sh installs, the copy the container
// downloads into its data volume (VITALS_NETDATA_PLUGINS), and the directory
// for custom plugins.
var netdataDirs = []string{
	"/usr/libexec/netdata/plugins.d",
	"/usr/lib/netdata/plugins.d",
	"/opt/netdata/usr/libexec/netdata/plugins.d",
	"/usr/local/libexec/netdata/plugins.d",
	"/opt/vitals/netdata/usr/libexec/netdata/plugins.d",
	"/var/lib/vitals/netdata-plugins/usr/libexec/netdata/plugins.d",
	"/etc/netdata/custom-plugins.d",
	"/opt/netdata/etc/netdata/custom-plugins.d",
}

// layout is the set of Netdata directories that belong to a plugin directory.
type layout struct {
	userConfig, stockConfig, stockData string
	netdata                            bool // the directory is part of a Netdata installation
}

// layoutFor derives the Netdata directories from where a plugin directory is:
//
//	<prefix>/libexec/netdata/plugins.d -> <prefix>/lib/netdata/conf.d, <prefix>/share/netdata, <root>/etc/netdata
//	<prefix>/lib/netdata/plugins.d     -> <prefix>/lib/netdata/conf.d, <prefix>/share/netdata, <root>/etc/netdata
//	<root>/etc/netdata/custom-plugins.d -> <root>/etc/netdata, ...
//
// where <root> is <prefix> without a trailing /usr.
func layoutFor(dir string) layout {
	dir = filepath.Clean(dir)
	var prefix string
	switch {
	case strings.HasSuffix(dir, "/libexec/netdata/plugins.d"):
		prefix = strings.TrimSuffix(dir, "/libexec/netdata/plugins.d")
	case strings.HasSuffix(dir, "/lib/netdata/plugins.d"):
		prefix = strings.TrimSuffix(dir, "/lib/netdata/plugins.d")
	case strings.HasSuffix(dir, "/etc/netdata/custom-plugins.d"):
		root := strings.TrimSuffix(dir, "/etc/netdata/custom-plugins.d")
		usr := root + "/usr"
		if root == "" {
			usr = "/usr"
		}
		return layout{userConfig: root + "/etc/netdata", stockConfig: usr + "/lib/netdata/conf.d", stockData: usr + "/share/netdata", netdata: true}
	default:
		return layout{}
	}
	root := strings.TrimSuffix(prefix, "/usr")
	if prefix == "/usr/local" {
		root = "/usr/local"
	}
	return layout{userConfig: root + "/etc/netdata", stockConfig: prefix + "/lib/netdata/conf.d", stockData: prefix + "/share/netdata", netdata: true}
}

// NetdataConfigDirs returns the user and stock configuration directories of
// the first Netdata installation found (for example /etc/netdata and
// /usr/lib/netdata/conf.d), or empty strings.
func NetdataConfigDirs(c *Config, extra []string) (user, stock string) {
	for _, d := range c.candidateDirs(extra) {
		l := layoutFor(d)
		if l.netdata && (exists(filepath.Join(l.stockConfig, "health.d")) || exists(filepath.Join(l.userConfig, "health.d"))) {
			return l.userConfig, l.stockConfig
		}
	}
	return "", ""
}

// candidateDirs lists the plugin directories to search, without duplicates.
func (c *Config) candidateDirs(extra []string) []string {
	var dirs []string
	dirs = append(dirs, extra...)
	dirs = append(dirs, c.Directories...)
	dirs = append(dirs, vitalsDirs...)
	if on(c.AutodetectNetdata, true) {
		dirs = append(dirs, netdataDirs...)
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if d == "" {
			continue
		}
		key := filepath.Clean(d)
		if r, err := filepath.EvalSymlinks(key); err == nil {
			key = r
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, filepath.Clean(d))
	}
	return out
}

// pluginName returns the plugin name of a file, or "" when the file name
// does not mark a plugin (*.plugin, *_plugin or *-plugin).
func pluginName(file string) string {
	for _, sfx := range []string{".plugin", "_plugin", "-plugin"} {
		if len(file) > len(sfx) && strings.HasSuffix(file, sfx) {
			return strings.TrimSuffix(file, sfx)
		}
	}
	return ""
}

// netdataConf holds the plugin settings found in a netdata.conf.
type netdataConf struct {
	runNew  *bool
	enabled map[string]bool
	every   map[string]int
	options map[string]string
}

// readNetdataConf reads the [plugins] and [plugin:NAME] sections of a netdata.conf.
func readNetdataConf(path string) *netdataConf {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	nc := &netdataConf{enabled: map[string]bool{}, every: map[string]int{}, options: map[string]string{}}
	section := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch {
		case section == "plugins":
			b, isBool := iniBool(v)
			if !isBool {
				continue
			}
			if k == "enable running new plugins" {
				nc.runNew = &b
			} else if k != "check for new plugins every" {
				nc.enabled[k] = b
			}
		case strings.HasPrefix(section, "plugin:"):
			name := strings.TrimPrefix(section, "plugin:")
			switch k {
			case "update every":
				if n := parseDurationSeconds(v); n > 0 {
					nc.every[name] = n
				}
			case "command options":
				nc.options[name] = v
			}
		}
	}
	return nc
}

func iniBool(v string) (bool, bool) {
	switch strings.ToLower(v) {
	case "yes", "on", "true", "1", "auto":
		return true, true
	case "no", "off", "false", "0":
		return false, true
	}
	return false, false
}

// parseDurationSeconds accepts "5", "5s", "2m", "1h".
func parseDurationSeconds(v string) int {
	v = strings.TrimSpace(v)
	mul := 1
	switch {
	case strings.HasSuffix(v, "ms"):
		return 1
	case strings.HasSuffix(v, "s"):
		v = strings.TrimSuffix(v, "s")
	case strings.HasSuffix(v, "m"):
		v, mul = strings.TrimSuffix(v, "m"), 60
	case strings.HasSuffix(v, "h"):
		v, mul = strings.TrimSuffix(v, "h"), 3600
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0
	}
	return n * mul
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
