// Package plugind runs external data collection plugins that speak the
// Netdata external plugin protocol ("plugins.d"): Netdata's own plugins
// (go.d.plugin, python.d.plugin, charts.d.plugin, apps.plugin, ebpf.plugin,
// ...) and any custom plugin written for it.
//
// It implements the whole plugin side of the protocol: charts, dimensions
// and data (including float dimensions and explicit collection times),
// chart and host labels, variables for alerts, virtual nodes, functions
// (registration, calls, payloads, cancellation, progress) and dynamic
// configuration, so collectors that wait for their jobs to be enabled start
// collecting. Plugins are started, restarted and disabled following the
// same rules as Netdata.
package plugind

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"vitals/internal/engine"
)

// Options configure a Manager.
type Options struct {
	Config      Config
	ExtraDirs   []string // additional plugin directories (collectors.plugin_dirs)
	DataDir     string   // agent data directory; plugin state goes under DataDir/netdata
	HostPrefix  string   // NETDATA_HOST_PREFIX (e.g. /host in containers)
	Hostname    string
	ListenPort  string
	Version     string
	DisableApps bool // apps.plugin defaults to off because the built-in apps collector covers it
}

// Manager discovers, runs and supervises plugins.
type Manager struct {
	opt      Options
	eng      *engine.Engine
	local    *engine.Host
	invocate string
	ndconf   *netdataConf

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	plugins map[string]*Plugin // by name
	funcs   map[string]*Function
	calls   map[string]*call
	configs map[string]*ConfigEntity
	intent  map[string]bool // dyncfg id -> enabled (user choice, persisted)
}

// Plugin is one plugin executable and its runtime state.
type Plugin struct {
	Name     string
	Path     string
	every    int
	options  []string
	layout   layout
	enabled  bool
	disabled string // why it is not running, when enabled is false

	// runtime, guarded by Manager.mu
	state      string
	reason     string
	pid        int
	started    time.Time
	runs       int
	everUseful bool
	useless    int
	sess       *session
	stderr     []string
	logged     int
	logWindow  time.Time
	restart    chan struct{}
}

// New creates a manager for the local node.
func New(eng *engine.Engine, local *engine.Host, opt Options) *Manager {
	if opt.Config.UpdateEvery <= 0 {
		opt.Config.UpdateEvery = 1
	}
	b := make([]byte, 16)
	rand.Read(b)
	m := &Manager{opt: opt, eng: eng, local: local, invocate: hex.EncodeToString(b),
		plugins: map[string]*Plugin{}, funcs: map[string]*Function{}, calls: map[string]*call{},
		configs: map[string]*ConfigEntity{}, intent: map[string]bool{}}
	m.loadIntent()
	return m
}

// Enabled reports whether plugins run at all.
func (m *Manager) Enabled() bool { return on(m.opt.Config.Enabled, true) }

// Start scans the plugin directories, starts the plugins and keeps looking
// for new ones every minute.
func (m *Manager) Start(ctx context.Context) {
	m.ctx, m.cancel = context.WithCancel(ctx)
	if !m.Enabled() {
		return
	}
	for _, d := range []string{"lib", "cache", "log", "lib/lock"} {
		os.MkdirAll(filepath.Join(m.opt.DataDir, "netdata", d), 0o755)
	}
	m.scan()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		tk := time.NewTicker(time.Minute)
		defer tk.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-tk.C:
				m.scan()
			}
		}
	}()
}

// Stop asks plugins to exit, then terminates them.
func (m *Manager) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
	}
}

// scan finds plugins that are not known yet and starts the enabled ones.
func (m *Manager) scan() {
	cfg := &m.opt.Config
	dirs := cfg.candidateDirs(m.opt.ExtraDirs)
	if m.ndconf == nil && on(cfg.ReadNetdataConf, true) {
		for _, d := range dirs {
			if l := m.layoutOf(d); l.netdata {
				if nc := readNetdataConf(filepath.Join(l.userConfig, "netdata.conf")); nc != nil {
					m.ndconf = nc
					log.Printf("plugins: using plugin settings from %s", filepath.Join(l.userConfig, "netdata.conf"))
					break
				}
			}
		}
	}
	type found struct{ name, path, dir string }
	var list []found
	seen := map[string]bool{}
	for _, d := range dirs {
		ents, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range ents {
			name := pluginName(e.Name())
			if name == "" || seen[name] || name == "otel-signal-viewer" {
				continue
			}
			p := filepath.Join(d, e.Name())
			st, err := os.Stat(p)
			if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
				continue
			}
			seen[name] = true
			list = append(list, found{name, p, d})
		}
	}
	// prefer the Go IPMI plugin over the C one when both are installed
	if seen["ipmi"] && seen["freeipmi"] {
		keep := list[:0]
		for _, f := range list {
			if f.name != "freeipmi" || !m.wantEnabled("ipmi") {
				keep = append(keep, f)
			}
		}
		list = keep
	}
	for _, f := range list {
		m.mu.Lock()
		_, known := m.plugins[f.name]
		m.mu.Unlock()
		if known {
			continue
		}
		p := &Plugin{Name: f.name, Path: f.path, layout: m.layoutOf(f.dir), restart: make(chan struct{}, 1)}
		p.every, p.options = m.settings(f.name)
		p.enabled = m.wantEnabled(f.name)
		if !p.enabled {
			p.state, p.reason = "disabled", m.disabledReason(f.name)
		} else {
			p.state = "starting"
		}
		m.mu.Lock()
		m.plugins[f.name] = p
		m.mu.Unlock()
		if p.enabled {
			log.Printf("plugins: starting %s (%s)", f.name, f.path)
			m.wg.Add(1)
			go m.supervise(p)
		}
	}
}

// layoutOf returns the Netdata directories for a plugin directory, applying
// configured overrides. Directories that are not part of a Netdata
// installation borrow the layout of one found on the system, if any.
func (m *Manager) layoutOf(dir string) layout {
	cfg := &m.opt.Config
	l := layoutFor(dir)
	if !l.netdata {
		for _, d := range netdataDirs {
			if exists(d) {
				l = layoutFor(d)
				l.netdata = false
				break
			}
		}
		if l.userConfig == "" {
			l = layout{userConfig: "/etc/vitals", stockConfig: "/usr/lib/vitals/conf.d", stockData: "/usr/share/vitals"}
		}
	}
	if cfg.NetdataUserConfigDir != "" {
		l.userConfig = cfg.NetdataUserConfigDir
	}
	if cfg.NetdataStockConfigDir != "" {
		l.stockConfig = cfg.NetdataStockConfigDir
	}
	if cfg.NetdataStockDataDir != "" {
		l.stockData = cfg.NetdataStockDataDir
	}
	return l
}

func (m *Manager) wantEnabled(name string) bool {
	cfg := &m.opt.Config
	if pc, ok := cfg.Plugin[name]; ok && pc.Enabled != nil {
		return *pc.Enabled
	}
	if m.ndconf != nil {
		if b, ok := m.ndconf.enabled[name]; ok {
			return b
		}
	}
	switch name {
	case "slabinfo":
		return false
	case "apps":
		if m.opt.DisableApps {
			return false
		}
	}
	runNew := on(cfg.RunNew, true)
	if cfg.RunNew == nil && m.ndconf != nil && m.ndconf.runNew != nil {
		runNew = *m.ndconf.runNew
	}
	return runNew
}

func (m *Manager) disabledReason(name string) string {
	cfg := &m.opt.Config
	if pc, ok := cfg.Plugin[name]; ok && pc.Enabled != nil {
		return "disabled in the Vitals configuration"
	}
	if m.ndconf != nil {
		if _, ok := m.ndconf.enabled[name]; ok {
			return "disabled in netdata.conf"
		}
	}
	switch name {
	case "slabinfo":
		return "off by default"
	case "apps":
		if m.opt.DisableApps {
			return "off because the built-in apps collector is on"
		}
	}
	return "new plugins are not run automatically"
}

func (m *Manager) settings(name string) (int, []string) {
	every := m.opt.Config.UpdateEvery
	opts := ""
	if m.ndconf != nil {
		if v, ok := m.ndconf.every[name]; ok {
			every = v
		}
		opts = m.ndconf.options[name]
	}
	if pc, ok := m.opt.Config.Plugin[name]; ok {
		if pc.UpdateEvery > 0 {
			every = pc.UpdateEvery
		}
		if pc.CommandOptions != "" {
			opts = pc.CommandOptions
		}
	}
	return every, strings.Fields(opts)
}

// env builds the environment Netdata gives to plugins.
func (m *Manager) env(p *Plugin) []string {
	base := filepath.Join(m.opt.DataDir, "netdata")
	var userDirs []string
	for _, d := range m.opt.Config.candidateDirs(m.opt.ExtraDirs) {
		if filepath.Clean(d) != filepath.Dir(p.Path) && exists(d) {
			userDirs = append(userDirs, d)
		}
	}
	path := os.Getenv("PATH")
	if path == "" {
		path = "/bin:/usr/bin"
	}
	path += ":/sbin:/usr/sbin:/usr/local/bin:/usr/local/sbin"
	level := m.opt.Config.LogLevel
	if level == "" {
		level = "info"
	}
	set := map[string]string{
		"NETDATA_UPDATE_EVERY":           strconv.Itoa(p.every),
		"NETDATA_VERSION":                "v" + strings.TrimPrefix(m.opt.Version, "v"),
		"NETDATA_HOSTNAME":               m.opt.Hostname,
		"NETDATA_CONFIG_DIR":             p.layout.userConfig,
		"NETDATA_USER_CONFIG_DIR":        p.layout.userConfig,
		"NETDATA_STOCK_CONFIG_DIR":       p.layout.stockConfig,
		"NETDATA_STOCK_DATA_DIR":         p.layout.stockData,
		"NETDATA_PLUGINS_DIR":            filepath.Dir(p.Path),
		"NETDATA_USER_PLUGINS_DIRS":      strings.Join(userDirs, " "),
		"NETDATA_WEB_DIR":                filepath.Join(base, "web"),
		"NETDATA_CACHE_DIR":              filepath.Join(base, "cache"),
		"NETDATA_LIB_DIR":                filepath.Join(base, "lib"),
		"NETDATA_LOCK_DIR":               filepath.Join(base, "lib", "lock"),
		"NETDATA_LOG_DIR":                filepath.Join(base, "log"),
		"NETDATA_HOST_PREFIX":            m.opt.HostPrefix,
		"NETDATA_DEBUG_FLAGS":            "0x0000000000000000",
		"NETDATA_INVOCATION_ID":          m.invocate,
		"NETDATA_LOG_METHOD":             "stderr",
		"NETDATA_LOG_FORMAT":             "logfmt",
		"NETDATA_LOG_LEVEL":              level,
		"NETDATA_ERRORS_THROTTLE_PERIOD": "1200",
		"NETDATA_ERRORS_PER_PERIOD":      "200",
		"NETDATA_LISTEN_PORT":            m.opt.ListenPort,
		"PATH":                           path,
		"PYTHONPATH":                     os.Getenv("PYTHONPATH"),
		"PYTHONUNBUFFERED":               "1",
		"LC_ALL":                         "C",
	}
	if info := m.local.Info(); info.OS != "" {
		set["NETDATA_SYSTEM_OS_NAME"] = info.OS
		set["NETDATA_SYSTEM_OS_VERSION"] = info.OSVersion
		set["NETDATA_SYSTEM_KERNEL_VERSION"] = info.Kernel
		set["NETDATA_SYSTEM_ARCHITECTURE"] = machineArch(info.Arch)
		set["NETDATA_SYSTEM_CPU_LOGICAL_CPU_COUNT"] = strconv.Itoa(info.Cores)
		set["NETDATA_SYSTEM_TOTAL_RAM"] = strconv.FormatInt(info.RAMBytes, 10)
		set["NETDATA_SYSTEM_VIRTUALIZATION"] = info.Virtualization
		set["NETDATA_SYSTEM_CONTAINER"] = info.Container
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if _, over := set[k]; !over {
			env = append(env, kv)
		}
	}
	for k, v := range set {
		env = append(env, k+"="+v)
	}
	return env
}

// supervise runs a plugin and restarts it following Netdata's rules:
//   - DISABLE, or a kill by a signal other than SIGTERM/SIGPIPE, disables it;
//   - a non-zero exit before any useful output since the agent started disables it;
//   - a non-zero exit after useful output restarts it after 10 x update_every;
//   - a zero exit restarts it after update_every (10 x when it never produced
//     useful output); more than 10 runs in a row without useful output disable it.
func (m *Manager) supervise(p *Plugin) {
	defer m.wg.Done()
	for m.ctx.Err() == nil {
		res := m.runOnce(p)
		if m.ctx.Err() != nil {
			m.setState(p, "stopped", "")
			return
		}
		m.mu.Lock()
		p.runs++
		if res.useful {
			p.everUseful = true
			p.useless = 0
		} else {
			p.useless++
		}
		ever, useless, every := p.everUseful, p.useless, p.every
		m.mu.Unlock()

		wait := time.Duration(10*every) * time.Second
		reason := res.describe()
		switch {
		case res.disabled:
			m.disable(p, "the plugin disabled itself")
			return
		case res.startErr != nil:
			m.disable(p, "cannot start: "+res.startErr.Error())
			return
		case res.signal != 0 && res.signal != syscall.SIGTERM && res.signal != syscall.SIGPIPE && !res.killedByUs:
			m.disable(p, "killed by signal "+res.signal.String())
			return
		case res.code != 0 && !ever && !res.killedByUs:
			m.disable(p, reason+" before collecting anything")
			return
		case res.code == 0 && ever && !res.killedByUs:
			wait = time.Duration(every) * time.Second
		case res.killReason == "restarted on request" || res.killReason == "asked to be restarted":
			wait = time.Second
		}
		if useless > 10 {
			m.disable(p, fmt.Sprintf("%d runs in a row without collecting anything (last: %s)", useless, reason))
			return
		}
		if wait < time.Second {
			wait = time.Second
		}
		m.setState(p, "restarting", reason+"; restarting in "+wait.String())
		log.Printf("plugins: %s %s, restarting in %s", p.Name, reason, wait)
		select {
		case <-m.ctx.Done():
			m.setState(p, "stopped", "")
			return
		case <-time.After(wait):
		case <-p.restart:
		}
	}
}

func (m *Manager) disable(p *Plugin, why string) {
	log.Printf("plugins: %s disabled: %s", p.Name, why)
	m.setState(p, "disabled", why)
}

func (m *Manager) setState(p *Plugin, state, reason string) {
	m.mu.Lock()
	p.state, p.reason = state, reason
	if state != "running" {
		p.pid = 0
	}
	m.mu.Unlock()
}

type runResult struct {
	useful, disabled, killedByUs bool
	code                         int
	signal                       syscall.Signal
	startErr                     error
	killReason                   string
}

func (r runResult) describe() string {
	switch {
	case r.killReason != "":
		return r.killReason
	case r.signal != 0:
		return "was killed by " + r.signal.String()
	case r.code != 0:
		return fmt.Sprintf("exited with code %d", r.code)
	}
	return "exited"
}

// runOnce starts the plugin, feeds its output to the parser and waits for it.
func (m *Manager) runOnce(p *Plugin) runResult {
	args := append([]string{strconv.Itoa(p.every)}, p.options...)
	cmd := exec.Command(p.Path, args...)
	cmd.Env = m.env(p)
	cmd.Dir = filepath.Dir(p.Path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return runResult{startErr: err}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return runResult{startErr: err}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return runResult{startErr: err}
	}
	if err := cmd.Start(); err != nil {
		return runResult{startErr: err}
	}
	s := newSession(m, p, stdin)
	m.mu.Lock()
	p.sess, p.state, p.reason, p.pid, p.started = s, "running", "", cmd.Process.Pid, time.Now()
	m.mu.Unlock()

	stderrDone := make(chan struct{})
	go func() {
		m.readStderr(p, stderr)
		close(stderrDone)
	}()
	parsed := make(chan struct{})
	go func() {
		s.run(stdout)
		close(parsed)
	}()

	idle := time.Duration(max(120, 2*p.every)) * time.Second
	var res runResult
	killed := false
	kill := func(reason string) {
		if killed {
			return
		}
		killed = true
		res.killReason, res.killedByUs = reason, true
		s.send("QUIT")
		pid := cmd.Process.Pid
		go func() {
			time.Sleep(time.Second)
			syscall.Kill(-pid, syscall.SIGTERM)
			time.Sleep(3 * time.Second)
			syscall.Kill(-pid, syscall.SIGKILL)
		}()
	}
	stop := m.ctx.Done()
	tk := time.NewTicker(5 * time.Second)
loop:
	for {
		select {
		case <-parsed:
			break loop
		case <-stop:
			stop = nil
			kill("stopped")
		case <-s.exitCh:
			kill("restarted on request")
		case <-tk.C:
			if time.Since(s.lastLine()) > idle {
				kill(fmt.Sprintf("sent nothing for %s", idle))
			}
			s.checkStale()
		}
	}
	tk.Stop()
	if s.isDisabled() || s.exitRequested() {
		// the plugin is done; make sure it goes away
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		go func(pid int) {
			time.Sleep(3 * time.Second)
			syscall.Kill(-pid, syscall.SIGKILL)
		}(cmd.Process.Pid)
	}
	// let the last error lines arrive before the pipes are closed
	select {
	case <-stderrDone:
	case <-time.After(2 * time.Second):
	}
	err = cmd.Wait()
	s.close()
	res.useful, res.disabled = s.wasUseful(), s.isDisabled()
	if ee, ok := err.(*exec.ExitError); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				res.signal = ws.Signal()
			} else {
				res.code = ws.ExitStatus()
			}
		}
	}
	if s.exitRequested() && res.killReason == "" {
		res.killReason, res.killedByUs = "asked to be restarted", true
	}
	m.pluginGone(p, s)
	return res
}

// readStderr logs a plugin's stderr (rate limited) and keeps its last lines.
func (m *Manager) readStderr(p *Plugin, r io.Reader) {
	br := newLineReader(r, 64<<10)
	for {
		line, err := br.next()
		if err != nil {
			return
		}
		if line == "" {
			continue
		}
		msg := formatLogLine(line)
		m.mu.Lock()
		p.stderr = append(p.stderr, msg)
		if len(p.stderr) > 60 {
			p.stderr = p.stderr[len(p.stderr)-60:]
		}
		now := time.Now()
		if now.Sub(p.logWindow) > time.Minute {
			p.logWindow, p.logged = now, 0
		}
		p.logged++
		show := p.logged <= 30
		if p.logged == 31 {
			log.Printf("plugin %s: too many log lines, muting for a minute", p.Name)
		}
		m.mu.Unlock()
		if show {
			log.Printf("plugin %s: %s", p.Name, msg)
		}
	}
}

// formatLogLine turns a logfmt line (time=... level=info msg="...") into a short message.
func formatLogLine(line string) string {
	if !strings.Contains(line, "msg=") {
		return line
	}
	f := logfmt(line)
	msg := f["msg"]
	if msg == "" {
		return line
	}
	var b strings.Builder
	if lv := f["level"]; lv != "" {
		b.WriteString(lv + ": ")
	}
	b.WriteString(msg)
	var ctx []string
	for _, k := range []string{"module", "job", "collector", "plugin"} {
		if v := f[k]; v != "" {
			ctx = append(ctx, k+"="+v)
		}
	}
	if len(ctx) > 0 {
		b.WriteString(" (" + strings.Join(ctx, " ") + ")")
	}
	return b.String()
}

func logfmt(s string) map[string]string {
	out := map[string]string{}
	i := 0
	for i < len(s) {
		for i < len(s) && s[i] == ' ' {
			i++
		}
		k := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' {
			i++
		}
		key := s[k:i]
		if i >= len(s) || s[i] != '=' {
			continue
		}
		i++
		var val string
		if i < len(s) && s[i] == '"' {
			i++
			var b strings.Builder
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				b.WriteByte(s[i])
				i++
			}
			i++
			val = b.String()
		} else {
			v := i
			for i < len(s) && s[i] != ' ' {
				i++
			}
			val = s[v:i]
		}
		out[key] = val
	}
	return out
}

// pluginGone cleans up after a plugin process ended.
func (m *Manager) pluginGone(p *Plugin, s *session) {
	m.mu.Lock()
	if p.sess == s {
		p.sess = nil
	}
	for name, f := range m.funcs {
		if f.sess == s {
			delete(m.funcs, name)
		}
	}
	for id, c := range m.configs {
		if c.Plugin == p.Name {
			c.Status = "orphan"
		}
		_ = id
	}
	var pending []*call
	for tx, c := range m.calls {
		if c.sess == s {
			pending = append(pending, c)
			delete(m.calls, tx)
		}
	}
	m.mu.Unlock()
	for _, c := range pending {
		c.finish(&Result{Code: 503, ContentType: "application/json", Body: []byte(`{"status":503,"error_message":"the plugin exited"}`)})
	}
}

// RestartPlugin restarts a running plugin, or starts a disabled one again.
func (m *Manager) RestartPlugin(name string) error {
	m.mu.Lock()
	p := m.plugins[name]
	if p == nil {
		m.mu.Unlock()
		return fmt.Errorf("no plugin %q", name)
	}
	if !p.enabled {
		m.mu.Unlock()
		return fmt.Errorf("plugin %s is %s", name, p.reason)
	}
	s, state := p.sess, p.state
	if state == "disabled" {
		p.state, p.reason, p.useless, p.everUseful = "starting", "", 0, false
		m.mu.Unlock()
		m.wg.Add(1)
		go m.supervise(p)
		return nil
	}
	m.mu.Unlock()
	if s != nil {
		s.requestExit()
	} else {
		select {
		case p.restart <- struct{}{}:
		default:
		}
	}
	return nil
}

// ---- status ----

// PluginStatus describes a plugin for the dashboard.
type PluginStatus struct {
	Name        string   `json:"name"`
	Path        string   `json:"path"`
	Netdata     bool     `json:"netdata"`
	Enabled     bool     `json:"enabled"`
	State       string   `json:"state"`
	Reason      string   `json:"reason,omitempty"`
	PID         int      `json:"pid,omitempty"`
	Started     int64    `json:"started,omitempty"`
	Runs        int      `json:"runs"`
	UpdateEvery int      `json:"update_every"`
	Options     string   `json:"command_options,omitempty"`
	Charts      int      `json:"charts"`
	VirtualNode int      `json:"virtual_nodes"`
	Functions   []string `json:"functions,omitempty"`
	Jobs        int      `json:"jobs"`
	JobsRunning int      `json:"jobs_running"`
	JobsFailed  int      `json:"jobs_failed"`
	Log         []string `json:"log,omitempty"`
	ConfigDir   string   `json:"config_dir"`
}

// Status lists all plugins found.
func (m *Manager) Status() []PluginStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PluginStatus, 0, len(m.plugins))
	for _, p := range m.plugins {
		st := PluginStatus{Name: p.Name, Path: p.Path, Netdata: p.layout.netdata, Enabled: p.enabled, State: p.state, Reason: p.reason,
			PID: p.pid, Runs: p.runs, UpdateEvery: p.every, Options: strings.Join(p.options, " "), Log: append([]string(nil), p.stderr...),
			ConfigDir: p.layout.userConfig}
		if !p.started.IsZero() {
			st.Started = p.started.Unix()
		}
		if s := p.sess; s != nil {
			st.Charts, st.VirtualNode = s.counts()
		}
		names := map[string]bool{}
		for _, f := range m.funcs {
			if f.Plugin == p.Name && !names[f.Name] {
				names[f.Name] = true
				st.Functions = append(st.Functions, f.Name)
			}
		}
		sort.Strings(st.Functions)
		for _, c := range m.configs {
			if c.Plugin == p.Name && c.Type == "job" {
				st.Jobs++
				switch c.Status {
				case "running":
					st.JobsRunning++
				case "failed":
					st.JobsFailed++
				}
			}
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ---- functions ----

// Function is a function registered by a plugin.
type Function struct {
	Name     string `json:"name"`
	Host     string `json:"host,omitempty"` // GUID of the virtual node it belongs to; empty for this agent
	Plugin   string `json:"plugin"`
	Command  string `json:"-"`
	Help     string `json:"help"`
	Tags     string `json:"tags,omitempty"`
	Access   uint32 `json:"-"`
	Priority int    `json:"priority"`
	Timeout  int    `json:"timeout"`
	Version  int    `json:"version"`
	MinLevel int    `json:"min_level"` // Vitals role level needed to run it
	sess     *session
}

// Functions lists the functions registered by running plugins.
func (m *Manager) Functions() []Function {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Function, 0, len(m.funcs))
	for _, f := range m.funcs {
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// funcKey keys the function table: a function belongs to this agent (scope
// "") or to one virtual node (its GUID), as in Netdata, where FUNCTION GLOBAL
// and functions announced before any HOST line are the agent's.
func funcKey(scope, name string) string { return scope + "\x00" + name }

// scope maps a node GUID to a function scope.
func (m *Manager) scope(host string) string {
	if host == "" || host == m.local.GUID() {
		return ""
	}
	return host
}

// FunctionsOn lists the plugin functions of one node: this agent's when host
// is empty or the agent's GUID, otherwise those of that virtual node.
func (m *Manager) FunctionsOn(host string) []Function {
	sc := m.scope(host)
	var out []Function
	for _, f := range m.Functions() {
		if f.Host == sc {
			out = append(out, f)
		}
	}
	return out
}

// HasFunction reports whether a plugin registered name on host.
func (m *Manager) HasFunction(host, name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.funcs[funcKey(m.scope(host), name)]
	return ok
}

// Access bits of the protocol's permission bitmap.
const (
	accessSignedID       = 1 << 0
	accessSameSpace      = 1 << 1
	accessCommercial     = 1 << 2
	accessAnonymousData  = 1 << 3
	accessSensitiveData  = 1 << 4
	accessViewConfig     = 1 << 5
	accessEditConfig     = 1 << 6
	accessViewNotify     = 1 << 7
	accessEditNotify     = 1 << 8
	accessViewSilencing  = 1 << 9
	accessEditSilencing  = 1 << 10
	accessAll            = 0x7FF
	accessMemberCompat   = accessSignedID | accessSameSpace | accessAnonymousData | accessSensitiveData
	accessAdminCompat    = accessMemberCompat | accessViewConfig | accessEditConfig
	levelAnonymous       = 1
	levelViewer          = 2
	levelManager         = 3
	levelAdmin           = 4
	defaultFunctionLevel = levelViewer
)

// AccessForLevel maps a Vitals role level to the permission bitmap passed to
// plugins. Nothing is reserved for paid plans: every bit a role can have is set.
func AccessForLevel(level int) uint32 {
	switch {
	case level >= levelAdmin:
		return accessAll
	case level >= levelManager:
		return accessMemberCompat | accessCommercial | accessViewConfig | accessViewNotify | accessViewSilencing | accessEditSilencing
	case level >= levelViewer:
		return accessMemberCompat | accessCommercial | accessViewSilencing
	case level >= levelAnonymous:
		return accessAnonymousData
	}
	return 0
}

// parseAccess reads a function's access requirement: "any", "member",
// "admin" (space or pipe separated names) or a hex bitmap.
func parseAccess(s string) uint32 {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return accessMemberCompat
	}
	if strings.HasPrefix(s, "0x") {
		if v, err := strconv.ParseUint(s[2:], 16, 32); err == nil {
			return uint32(v)
		}
	}
	var a uint32
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == '|' || r == ',' }) {
		switch w {
		case "any", "anonymous-data":
			a |= accessAnonymousData
		case "member":
			a |= accessMemberCompat
		case "admin":
			a |= accessAdminCompat
		case "signed-id":
			a |= accessSignedID
		case "same-space":
			a |= accessSameSpace
		case "sensitive-data":
			a |= accessSensitiveData
		case "view-agent-config":
			a |= accessViewConfig
		case "edit-agent-config":
			a |= accessEditConfig
		}
	}
	return a
}

// levelForAccess is the lowest Vitals role whose permissions cover a.
func levelForAccess(a uint32) int {
	for _, l := range []int{levelAnonymous, levelViewer, levelManager, levelAdmin} {
		if AccessForLevel(l)&a == a {
			return l
		}
	}
	return levelAdmin
}

// Result is a function response.
type Result struct {
	Code        int    `json:"status"`
	ContentType string `json:"content_type"`
	Expires     int64  `json:"expires,omitempty"`
	Body        []byte `json:"-"`
}

type call struct {
	tx   string
	sess *session
	done chan *Result
	once sync.Once
}

func (c *call) finish(r *Result) {
	c.once.Do(func() { c.done <- r; close(c.done) })
}

// ErrNoFunction is returned for functions no plugin offers.
var ErrNoFunction = errors.New("no plugin offers this function")

// CallFunction runs a function a plugin registered on host (see FunctionsOn). args are appended to
// the command as "key:value" words. level is the caller's role level.
func (m *Manager) CallFunction(host, name string, args map[string]string, level int, who string) (*Result, error) {
	sc := m.scope(host)
	m.mu.Lock()
	f := m.funcs[funcKey(sc, name)]
	m.mu.Unlock()
	if f == nil {
		return nil, ErrNoFunction
	}
	if level < f.MinLevel {
		return nil, fmt.Errorf("the %s function needs a %s role", name, levelName(f.MinLevel))
	}
	cmd := f.Command
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := strings.ReplaceAll(strings.TrimSpace(args[k]), " ", "_")
		if k == "" || strings.ContainsAny(k, " \t") {
			continue
		}
		if v == "" {
			cmd += " " + k
		} else {
			cmd += " " + k + ":" + v
		}
	}
	timeout := time.Duration(f.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if timeout > 2*time.Minute {
		timeout = 2 * time.Minute
	}
	return m.invoke(f.sess, cmd, nil, "", AccessForLevel(level), who, timeout)
}

func levelName(l int) string {
	switch l {
	case levelAdmin:
		return "admin"
	case levelManager:
		return "manager"
	case levelViewer:
		return "viewer"
	}
	return "anonymous"
}

// invoke sends a function call to a plugin and waits for its result.
func (m *Manager) invoke(s *session, command string, payload []byte, contentType string, access uint32, who string, timeout time.Duration) (*Result, error) {
	if s == nil {
		return nil, errors.New("the plugin is not running")
	}
	b := make([]byte, 16)
	rand.Read(b)
	tx := hex.EncodeToString(b)
	c := &call{tx: tx, sess: s, done: make(chan *Result, 1)}
	m.mu.Lock()
	m.calls[tx] = c
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.calls, tx)
		m.mu.Unlock()
	}()
	command = strings.ReplaceAll(command, `"`, "'")
	source := strings.ReplaceAll("method=vitals,"+who, `"`, "'")
	secs := int(timeout.Seconds())
	var msg string
	if payload != nil {
		if contentType == "" {
			contentType = "application/json"
		}
		msg = fmt.Sprintf("FUNCTION_PAYLOAD %s %d \"%s\" \"0x%x\" \"%s\" \"%s\"\n%s\nFUNCTION_PAYLOAD_END", tx, secs, command, access, source, contentType, payload)
	} else {
		msg = fmt.Sprintf("FUNCTION %s %d \"%s\" \"0x%x\" \"%s\"", tx, secs, command, access, source)
	}
	if !s.send(msg) {
		return nil, errors.New("the plugin is not accepting calls")
	}
	select {
	case r := <-c.done:
		if r == nil {
			return nil, errors.New("no response")
		}
		return r, nil
	case <-time.After(timeout + 2*time.Second):
		s.send("FUNCTION_CANCEL " + tx)
		return nil, fmt.Errorf("the plugin did not answer within %s", timeout)
	}
}

// deliver completes a pending call with a plugin's response.
func (m *Manager) deliver(tx string, r *Result) {
	m.mu.Lock()
	c := m.calls[tx]
	m.mu.Unlock()
	if c != nil {
		c.finish(r)
	}
}

// ---- dynamic configuration ----

// ConfigEntity is a dynamically configurable item announced by a plugin
// (a collector module template or a data collection job).
type ConfigEntity struct {
	ID         string   `json:"id"`
	Plugin     string   `json:"plugin"`
	Status     string   `json:"status"`
	Type       string   `json:"type"`
	Path       string   `json:"path"`
	SourceType string   `json:"source_type"`
	Source     string   `json:"source"`
	Commands   []string `json:"commands"`
	Enabled    bool     `json:"enabled"`
	Updated    int64    `json:"updated"`
	Message    string   `json:"message,omitempty"`
	sess       *session
}

func (c *ConfigEntity) supports(cmd string) bool {
	for _, x := range c.Commands {
		if x == cmd {
			return true
		}
	}
	return false
}

// Configs lists the dynamic configuration entities.
func (m *Manager) Configs() []ConfigEntity {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ConfigEntity, 0, len(m.configs))
	for _, c := range m.configs {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// configCreated registers an entity and, like Netdata, immediately tells the
// plugin to enable or disable it according to the user's last choice. Only
// jobs and single configurations are told: a module template is not something
// a plugin runs (go.d answers "invalid config ID format"), and turning one off
// turns off its jobs instead.
func (m *Manager) configCreated(s *session, c *ConfigEntity) {
	m.mu.Lock()
	enabled, chosen := m.intent[c.ID]
	if !chosen {
		enabled = c.Status != "disabled"
	}
	if enabled && c.Type == "job" && m.templateOffLocked(c.ID) {
		enabled = false
	}
	c.Enabled = enabled
	c.sess = s
	c.Updated = time.Now().Unix()
	m.configs[c.ID] = c
	m.mu.Unlock()
	if c.Type == "template" && c.supports("add") {
		// give the plugin back the jobs users added to this module
		for _, sc := range m.savedDyncfgs() {
			if sc.Template != c.ID || sc.Update {
				continue
			}
			if cur, exists := m.configEntity(sc.ID); exists && cur.Status != "orphan" {
				continue // the plugin announced it already
			}
			sc := sc
			go func() {
				r, err := m.invoke(s, "config "+c.ID+" add "+sc.Name, sc.Payload, "application/json", accessAll, "role=admin,user=vitals,reason=restore", 2*time.Minute)
				if err != nil {
					log.Printf("plugins: %s: restoring job %s: %v", s.p.Name, sc.ID, err)
				} else if r.Code >= 300 {
					log.Printf("plugins: %s: restoring job %s: %s", s.p.Name, sc.ID, responseMessage(r))
				}
			}()
		}
	}
	if c.Type == "template" || !c.supports("enable") && !c.supports("disable") {
		return
	}
	cmd := "enable"
	if !enabled {
		cmd = "disable"
	}
	var update *savedConfig
	if sc, ok := m.loadDyncfg(c.ID); ok && sc.Update && c.Type == "job" && c.supports("update") && c.SourceType != "dyncfg" {
		update = &sc // a job from a file that the user edited
	}
	go func() {
		if update != nil {
			r, err := m.invoke(s, "config "+c.ID+" update", update.Payload, "application/json", accessAll, "role=admin,user=vitals,reason=restore", 2*time.Minute)
			if err == nil && r.Code >= 300 {
				err = errors.New(responseMessage(r))
			}
			if err != nil {
				log.Printf("plugins: %s: restoring the edited configuration of %s: %v", s.p.Name, c.ID, err)
			}
		}
		r, err := m.invoke(s, "config "+c.ID+" "+cmd, nil, "", accessAll, "role=admin,user=vitals,reason=startup", 2*time.Minute)
		msg := ""
		if err != nil {
			msg = err.Error()
		} else if r.Code >= 300 {
			msg = responseMessage(r)
		}
		if msg != "" {
			log.Printf("plugins: %s: %s %s: %s", s.p.Name, cmd, c.ID, msg)
		}
		m.mu.Lock()
		if cur := m.configs[c.ID]; cur != nil {
			cur.Message = msg
		}
		m.mu.Unlock()
	}()
}

func (m *Manager) configStatus(id, status string) {
	m.mu.Lock()
	if c := m.configs[id]; c != nil {
		c.Status = status
		c.Updated = time.Now().Unix()
	}
	m.mu.Unlock()
}

func (m *Manager) configDeleted(id string) {
	m.mu.Lock()
	delete(m.configs, id)
	m.mu.Unlock()
}

// ConfigCommand runs a dynamic configuration command (enable, disable,
// restart, get, schema, userconfig, remove, update, add, test) on an entity.
// "add" (on a module template) needs the new job's name as an extra
// argument; "test" may take one. As Netdata does, Vitals keeps the jobs
// users add or edit and gives them back to the plugin when it restarts, and
// remembers enable/disable choices.
func (m *Manager) ConfigCommand(id, cmd string, payload []byte, who string, extra ...string) (*Result, error) {
	m.mu.Lock()
	c := m.configs[id]
	var cc ConfigEntity
	if c != nil {
		cc = *c
	}
	m.mu.Unlock()
	if c == nil {
		return nil, fmt.Errorf("unknown configuration %q", id)
	}
	if cc.Status == "orphan" {
		return nil, errors.New("the plugin that owns this configuration is not running")
	}
	supported := cc.supports(cmd) || (cmd == "enable" || cmd == "disable") && (cc.supports("enable") || cc.supports("disable"))
	if !supported {
		return nil, fmt.Errorf("%s does not support %q", id, cmd)
	}
	if cc.Type == "template" && (cmd == "enable" || cmd == "disable" || cmd == "restart") {
		return m.templateCommand(cc, cmd, who)
	}
	if cmd == "enable" && cc.Type == "job" {
		m.mu.Lock()
		off := m.templateOffLocked(id)
		m.mu.Unlock()
		if off {
			return nil, fmt.Errorf("its module %s is disabled: enable the module first", lastPart(templateOf(id)))
		}
	}
	line := "config " + id + " " + cmd
	name := ""
	if len(extra) > 0 {
		name = extra[0]
	}
	if cmd == "add" {
		if !validJobName(name) {
			return nil, errors.New("a job name is needed: letters, digits, '.', '-' and '_'")
		}
		if _, dup := m.configEntity(id + ":" + name); dup {
			return nil, fmt.Errorf("a job named %q already exists", name)
		}
	}
	if name != "" {
		if !validJobName(name) {
			return nil, fmt.Errorf("invalid name %q", name)
		}
		line += " " + name
	}
	var ctype string
	if len(payload) > 0 {
		ctype = "application/json"
	}
	r, err := m.invoke(cc.sess, line, payload, ctype, accessAll, who, 2*time.Minute)
	if err != nil {
		return nil, err
	}
	if r.Code < 200 || r.Code >= 300 {
		return r, nil
	}
	switch cmd {
	case "enable", "disable":
		m.mu.Lock()
		m.intent[id] = cmd == "enable"
		if cur := m.configs[id]; cur != nil {
			cur.Enabled = cmd == "enable"
			if cmd == "disable" {
				cur.Status = "disabled"
			}
		}
		m.mu.Unlock()
		m.saveIntent()
	case "add":
		jobID := id + ":" + name
		m.saveDyncfg(savedConfig{ID: jobID, Template: id, Name: name, Payload: payload, Plugin: cc.Plugin})
		m.mu.Lock()
		m.intent[jobID] = true
		m.mu.Unlock()
		m.saveIntent()
	case "update":
		m.saveDyncfg(savedConfig{ID: id, Template: templateOf(id), Name: lastPart(id), Payload: payload, Plugin: cc.Plugin, Update: true})
	case "remove":
		m.dropDyncfg(id)
		m.mu.Lock()
		delete(m.intent, id)
		m.mu.Unlock()
		m.saveIntent()
	}
	return r, nil
}

// templateOffLocked reports whether the user turned off the module template
// a job belongs to. m.mu must be held.
func (m *Manager) templateOffLocked(jobID string) bool {
	tpl := templateOf(jobID)
	if t := m.configs[tpl]; t == nil || t.Type != "template" {
		return false
	}
	on, chosen := m.intent[tpl]
	return chosen && !on
}

// templateCommand runs enable, disable or restart on a module template the
// way Netdata does: the plugin is not asked about the template itself; the
// choice is remembered and applied to each of the module's jobs. Enabling
// the module leaves the jobs the user disabled one by one disabled.
func (m *Manager) templateCommand(tpl ConfigEntity, cmd, who string) (*Result, error) {
	type target struct {
		id   string
		cmd  string
		sess *session
	}
	var jobs []target
	m.mu.Lock()
	if cmd != "restart" {
		m.intent[tpl.ID] = cmd == "enable"
		if cur := m.configs[tpl.ID]; cur != nil {
			cur.Enabled = cmd == "enable"
			cur.Updated = time.Now().Unix()
		}
	}
	for id, c := range m.configs {
		if c.Type != "job" || c.Status == "orphan" || templateOf(id) != tpl.ID {
			continue
		}
		send := cmd
		if on, chosen := m.intent[id]; cmd == "enable" && chosen && !on {
			send = "disable"
		}
		if cmd == "restart" && !c.Enabled {
			continue
		}
		if !c.supports(send) && !(send == "enable" || send == "disable") {
			continue
		}
		jobs = append(jobs, target{id, send, c.sess})
	}
	m.mu.Unlock()
	if cmd != "restart" {
		m.saveIntent()
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].id < jobs[j].id })
	var failed []string
	for _, j := range jobs {
		r, err := m.invoke(j.sess, "config "+j.id+" "+j.cmd, nil, "", accessAll, who, 2*time.Minute)
		if err == nil && (r.Code < 200 || r.Code >= 300) {
			err = errors.New(responseMessage(r))
		}
		m.mu.Lock()
		if cur := m.configs[j.id]; cur != nil {
			if err != nil {
				cur.Message = err.Error()
			} else if j.cmd != "restart" {
				cur.Enabled = j.cmd == "enable"
				cur.Message = ""
				if j.cmd == "disable" {
					cur.Status = "disabled"
				}
			}
		}
		m.mu.Unlock()
		if err != nil {
			failed = append(failed, lastPart(j.id)+": "+err.Error())
		}
	}
	msg := fmt.Sprintf("applied to %d job(s) of %s", len(jobs), lastPart(tpl.ID))
	if len(failed) > 0 {
		msg += "; failed for " + strings.Join(failed, "; ")
	}
	body, _ := json.Marshal(map[string]any{"status": 200, "message": msg})
	return &Result{Code: 200, ContentType: "application/json", Body: body}, nil
}

func (m *Manager) configEntity(id string) (ConfigEntity, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.configs[id]; c != nil {
		return *c, true
	}
	return ConfigEntity{}, false
}

func validJobName(n string) bool {
	if n == "" || len(n) > 120 {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func templateOf(id string) string {
	if i := strings.LastIndexByte(id, ':'); i > 0 {
		return id[:i]
	}
	return ""
}

func lastPart(id string) string { return id[strings.LastIndexByte(id, ':')+1:] }

// savedConfig is a job a user added, or a job whose configuration a user
// changed, through dynamic configuration.
type savedConfig struct {
	ID       string          `json:"id"`
	Template string          `json:"template"`
	Name     string          `json:"name"`
	Plugin   string          `json:"plugin"`
	Update   bool            `json:"update,omitempty"` // an edited job the plugin itself announces
	Payload  json.RawMessage `json:"payload"`
	Saved    int64           `json:"saved"`
}

func (m *Manager) dyncfgDir() string { return filepath.Join(m.opt.DataDir, "netdata", "dyncfg") }

func (m *Manager) dyncfgPath(id string) string {
	return filepath.Join(m.dyncfgDir(), url.PathEscape(id)+".json")
}

func (m *Manager) saveDyncfg(c savedConfig) {
	if m.opt.DataDir == "" {
		return
	}
	if old, ok := m.loadDyncfg(c.ID); ok && !old.Update {
		c.Update = false // still a job the user added
	}
	c.Saved = time.Now().Unix()
	b, _ := json.MarshalIndent(c, "", "  ")
	os.MkdirAll(m.dyncfgDir(), 0o700)
	tmp := m.dyncfgPath(c.ID) + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil { // payloads may hold passwords
		os.Rename(tmp, m.dyncfgPath(c.ID))
	}
}

func (m *Manager) dropDyncfg(id string) { os.Remove(m.dyncfgPath(id)) }

func (m *Manager) loadDyncfg(id string) (savedConfig, bool) {
	var c savedConfig
	b, err := os.ReadFile(m.dyncfgPath(id))
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, false
	}
	return c, true
}

func (m *Manager) savedDyncfgs() []savedConfig {
	ents, _ := os.ReadDir(m.dyncfgDir())
	var out []savedConfig
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var c savedConfig
		if b, err := os.ReadFile(filepath.Join(m.dyncfgDir(), e.Name())); err == nil && json.Unmarshal(b, &c) == nil && c.ID != "" {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func responseMessage(r *Result) string {
	var v struct {
		Message  string `json:"message"`
		Error    string `json:"error_message"`
		ErrorAlt string `json:"errorMessage"`
	}
	if json.Unmarshal(r.Body, &v) == nil {
		for _, s := range []string{v.Error, v.ErrorAlt, v.Message} {
			if s != "" {
				return s
			}
		}
	}
	s := strings.TrimSpace(string(r.Body))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	if s == "" {
		s = "HTTP " + strconv.Itoa(r.Code)
	}
	return s
}

func (m *Manager) intentPath() string {
	return filepath.Join(m.opt.DataDir, "netdata", "dyncfg-enabled.json")
}

func (m *Manager) loadIntent() {
	b, err := os.ReadFile(m.intentPath())
	if err != nil {
		return
	}
	json.Unmarshal(b, &m.intent)
}

func (m *Manager) saveIntent() {
	m.mu.Lock()
	b, _ := json.MarshalIndent(m.intent, "", "  ")
	m.mu.Unlock()
	os.MkdirAll(filepath.Dir(m.intentPath()), 0o755)
	tmp := m.intentPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, m.intentPath())
	}
}

// machineArch spells an architecture as uname -m does, which is what Netdata
// passes to plugins.
func machineArch(a string) string {
	switch a {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "i686"
	case "arm":
		return "armv7l"
	}
	return a
}
