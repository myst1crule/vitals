package health

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"vitals/internal/pattern"
)

// Netdata health.d support: Vitals reads the alert files of a Netdata
// installation (stock and user) at runtime, in Netdata's own format.

// ParseNetdataHealth parses one health.d file. Definitions that cannot be
// read are skipped and reported; the rest are returned.
func ParseNetdataHealth(r io.Reader, source string) ([]*Def, []error) {
	var defs []*Def
	var errs []error
	var cur *Def
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	lineNo, start := 0, 0
	var buf strings.Builder
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if buf.Len() == 0 {
			start = lineNo
			if line == "" || line[0] == '#' {
				continue
			}
		}
		if strings.HasSuffix(line, "\\") {
			buf.WriteString(strings.TrimSuffix(line, "\\"))
			buf.WriteByte(' ')
			continue
		}
		buf.WriteString(line)
		full := strings.TrimSpace(buf.String())
		buf.Reset()
		if full == "" {
			continue
		}
		k, v, ok := strings.Cut(full, ":")
		if !ok {
			errs = append(errs, fmt.Errorf("%s:%d: expected 'key: value'", source, start))
			continue
		}
		k = strings.ToLower(strings.Join(strings.Fields(k), " "))
		v = strings.TrimSpace(v)
		switch k {
		case "alarm", "template":
			cur = &Def{Name: v, Kind: k, Source: source}
			defs = append(defs, cur)
			continue
		}
		if cur == nil {
			errs = append(errs, fmt.Errorf("%s:%d: %q before any alarm or template", source, start, k))
			continue
		}
		if err := setNetdataKey(cur, k, v); err != nil {
			errs = append(errs, fmt.Errorf("%s:%d: %s: %v", source, start, cur.Name, err))
		}
	}
	if err := sc.Err(); err != nil {
		errs = append(errs, fmt.Errorf("%s: %v", source, err))
	}
	return defs, errs
}

func setNetdataKey(d *Def, k, v string) error {
	switch k {
	case "on":
		d.On = v
	case "class":
		d.Class = v
	case "type":
		d.Type = v
	case "component":
		d.Component = v
	case "lookup":
		d.Lookup = v
	case "calc":
		d.Calc = v
	case "every":
		d.Every = v
	case "green":
		d.Green = v
	case "red":
		d.Red = v
	case "warn":
		d.Warn = v
	case "crit":
		d.Crit = v
	case "to":
		d.To = v
	case "exec":
		d.Exec = v
	case "units":
		d.Units = v
	case "summary":
		d.Summary = v
	case "info":
		d.Info = v
	case "delay":
		d.Delay = v
	case "repeat":
		d.Repeat = v
	case "options":
		d.Options = v
	case "os":
		d.OS = v
	case "hosts":
		d.Hosts = v
	case "charts":
		d.Charts = v
	case "families":
		d.Families = v
	case "plugin":
		d.Plugin = v
	case "module":
		d.Module = v
	case "chart labels":
		d.Labels = labelMap(v)
	case "host labels":
		d.HostLabels = labelMap(v)
	case "enabled":
		b := !(v == "no" || v == "false" || v == "off" || v == "0")
		d.Enabled = &b
	default:
		return fmt.Errorf("unknown key %q", k)
	}
	return nil
}

func labelMap(v string) map[string]string {
	ls := pattern.ParseLabels(v)
	if len(ls) == 0 {
		return nil
	}
	m := make(map[string]string, len(ls))
	for _, r := range ls {
		m[r.Key] = r.Pattern
	}
	return m
}

// NetdataHealth says where a Netdata installation keeps its alerts.
type NetdataHealth struct {
	StockDir string // e.g. /usr/lib/netdata/conf.d/health.d
	UserDir  string // e.g. /etc/netdata/health.d
	// Conf is a netdata.conf whose [health] section is honoured:
	// "enabled", "enable stock health configuration" and "enabled alarms".
	Conf string
}

// NetdataHealthSettings is the [health] section of a netdata.conf.
type NetdataHealthSettings struct {
	Enabled       bool
	Stock         bool
	EnabledAlerts string // simple pattern of alert names
}

// ReadNetdataHealthSettings reads the [health] section of a netdata.conf.
// A missing file or key keeps Netdata's defaults.
func ReadNetdataHealthSettings(path string) NetdataHealthSettings {
	s := NetdataHealthSettings{Enabled: true, Stock: true, EnabledAlerts: "*"}
	f, err := os.Open(path)
	if err != nil {
		return s
	}
	defer f.Close()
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
		if section != "health" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		yes := !(v == "no" || v == "false" || v == "off" || v == "0")
		switch k {
		case "enabled":
			s.Enabled = yes
		case "enable stock health configuration":
			s.Stock = yes
		case "enabled alarms", "enabled alerts":
			if v != "" {
				s.EnabledAlerts = v
			}
		}
	}
	return s
}

// Load reads the installation's alert files. A user file replaces the stock
// file of the same name (as in Netdata); definitions from user files are
// returned after stock ones, so they win over stock definitions with the
// same Key.
func (n NetdataHealth) Load() ([]*Def, []error) {
	set := NetdataHealthSettings{Enabled: true, Stock: true, EnabledAlerts: "*"}
	if n.Conf != "" {
		set = ReadNetdataHealthSettings(n.Conf)
	}
	if !set.Enabled {
		return nil, nil
	}
	files := map[string]string{} // base name -> path
	user := map[string]bool{}
	if set.Stock && n.StockDir != "" {
		for _, p := range confFiles(n.StockDir) {
			files[filepath.Base(p)] = p
		}
	}
	if n.UserDir != "" {
		for _, p := range confFiles(n.UserDir) {
			files[filepath.Base(p)] = p
			user[filepath.Base(p)] = true
		}
	}
	names := make([]string, 0, len(files))
	for b := range files {
		names = append(names, b)
	}
	sort.Slice(names, func(i, j int) bool {
		if user[names[i]] != user[names[j]] {
			return !user[names[i]]
		}
		return names[i] < names[j]
	})
	var defs []*Def
	var errs []error
	for _, b := range names {
		p := files[b]
		f, err := os.Open(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		src := "netdata: " + p
		ds, es := ParseNetdataHealth(f, src)
		f.Close()
		defs = append(defs, ds...)
		errs = append(errs, es...)
	}
	if set.EnabledAlerts != "*" {
		for _, d := range defs {
			if !pattern.Match(set.EnabledAlerts, d.Name) {
				off := false
				d.Enabled = &off
			}
		}
	}
	return defs, errs
}

func confFiles(dir string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, "*.conf"))
	sort.Strings(m)
	return m
}

// WithoutCovered drops the definitions of base that apply to a chart or
// context some definition in by already covers.
func WithoutCovered(base, by []*Def) []*Def {
	on := map[string]bool{}
	for _, d := range by {
		// only definitions that can apply to this (Linux) agent count
		if !d.IsEnabled() || d.OS != "" && !pattern.Match(d.OS, "linux") {
			continue
		}
		if p, ok := d.HostLabels["_os"]; ok && !pattern.Match(p, "linux") {
			continue
		}
		on[d.On] = true
	}
	var out []*Def
	for _, d := range base {
		if !on[d.On] {
			out = append(out, d)
		}
	}
	return out
}
