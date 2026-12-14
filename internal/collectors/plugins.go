package collectors

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"vitals/internal/engine"
	"vitals/internal/model"
)

// PluginManager runs external plugins that speak the classic text protocol:
//
//	CHART type.id name title units [family [context [charttype [priority [update_every [options [plugin [module]]]]]]]]
//	DIMENSION id [name [algorithm [multiplier [divisor [options]]]]]
//	BEGIN type.id [microseconds]
//	SET id = value
//	END
//
// Any executable named *.plugin in the plugin directories is started.
type PluginManager struct {
	Dirs        []string
	UpdateEvery int
	host        *engine.Host

	mu     sync.Mutex
	status map[string]string
}

func NewPluginManager(h *engine.Host, dirs []string, every int) *PluginManager {
	if every <= 0 {
		every = 1
	}
	return &PluginManager{Dirs: dirs, UpdateEvery: every, host: h, status: map[string]string{}}
}

// Start launches all plugins found.
func (pm *PluginManager) Start(ctx context.Context) {
	seen := map[string]bool{}
	for _, dir := range pm.Dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.plugin"))
		for _, f := range files {
			st, err := os.Stat(f)
			if err != nil || st.IsDir() || st.Mode()&0o111 == 0 || seen[filepath.Base(f)] {
				continue
			}
			seen[filepath.Base(f)] = true
			go pm.supervise(ctx, f)
		}
	}
}

// Status returns plugin states.
func (pm *PluginManager) Status() map[string]string {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	out := map[string]string{}
	for k, v := range pm.status {
		out[k] = v
	}
	return out
}

func (pm *PluginManager) setStatus(name, s string) {
	pm.mu.Lock()
	pm.status[name] = s
	pm.mu.Unlock()
}

func (pm *PluginManager) supervise(ctx context.Context, path string) {
	name := strings.TrimSuffix(filepath.Base(path), ".plugin")
	backoff := 5 * time.Second
	for {
		pm.setStatus(name, "running")
		start := time.Now()
		disabled, err := pm.run(ctx, path, name)
		if ctx.Err() != nil {
			return
		}
		if disabled {
			pm.setStatus(name, "disabled by plugin")
			log.Printf("plugin %s: disabled itself", name)
			return
		}
		msg := "exited"
		if err != nil {
			msg = err.Error()
		}
		pm.setStatus(name, "restarting: "+msg)
		if time.Since(start) > time.Minute {
			backoff = 5 * time.Second
		} else if backoff < 5*time.Minute {
			backoff *= 2
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}

func (pm *PluginManager) run(ctx context.Context, path, name string) (bool, error) {
	cmd := exec.CommandContext(ctx, path, strconv.Itoa(pm.UpdateEvery))
	env := os.Environ()
	for _, kv := range [][2]string{
		{"UPDATE_EVERY", strconv.Itoa(pm.UpdateEvery)},
		{"PLUGINS_DIR", filepath.Dir(path)},
		{"HOST_PREFIX", ""},
	} {
		env = append(env, "VITALS_"+kv[0]+"="+kv[1], "NETDATA_"+kv[0]+"="+kv[1])
	}
	cmd.Env = env
	cmd.Stderr = &prefixWriter{prefix: "plugin " + name + ": "}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	disabled := pm.parse(out, name)
	err = cmd.Wait()
	return disabled, err
}

type prefixWriter struct{ prefix string }

func (w *prefixWriter) Write(p []byte) (int, error) {
	for _, l := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if l != "" {
			log.Print(w.prefix + l)
		}
	}
	return len(p), nil
}

// splitWords splits a protocol line honoring single/double quotes.
func splitWords(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	inWord := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
		case ch == '"' || ch == '\'':
			quote = ch
			inWord = true
		case ch == ' ' || ch == '\t':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(ch)
			inWord = true
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}

func arg(w []string, i int) string {
	if i < len(w) {
		return w[i]
	}
	return ""
}

// ParseProtocol consumes protocol lines from r into host h. Exposed for tests and for
// feeding data over other transports.
func (pm *PluginManager) parse(r interface{ Read([]byte) (int, error) }, plugin string) bool {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	charts := map[string]*model.ChartDef{}
	var cur *model.ChartDef
	var curVals map[string]float64
	var inBegin *model.ChartDef
	for sc.Scan() {
		w := splitWords(sc.Text())
		if len(w) == 0 {
			continue
		}
		switch w[0] {
		case "CHART":
			full := arg(w, 1)
			if full == "" {
				continue
			}
			prio, _ := strconv.Atoi(arg(w, 8))
			ue, _ := strconv.Atoi(arg(w, 9))
			if ue <= 0 {
				ue = pm.UpdateEvery
			}
			c := charts[full]
			if c == nil {
				c = &model.ChartDef{ID: full}
				charts[full] = c
			}
			c.Title, c.Units, c.Family, c.Context, c.Type = arg(w, 3), arg(w, 4), arg(w, 5), arg(w, 6), arg(w, 7)
			if c.Context == "" {
				c.Context = full
			}
			if c.Priority = prio; prio == 0 {
				c.Priority = 90000
			}
			c.UpdateEvery = ue
			if p := arg(w, 11); p != "" {
				c.Plugin = p
			} else {
				c.Plugin = plugin
			}
			c.Module = arg(w, 12)
			typePrefix := full
			if i := strings.Index(full, "."); i > 0 {
				typePrefix = full[:i]
			}
			c.Section = model.SectionFor(full)
			if c.Section == typePrefix {
				c.Section = typePrefix
			}
			if strings.Contains(arg(w, 10), "obsolete") {
				c.Labels = map[string]string{"obsolete": "true"}
			}
			cur = c
		case "DIMENSION":
			if cur == nil || len(w) < 2 {
				continue
			}
			alg := arg(w, 3)
			switch alg {
			case "", "absolute":
				alg = model.AlgAbsolute
			case "incremental":
				alg = model.AlgIncremental
			case "percentage-of-absolute-row":
				alg = model.AlgPctOfAbsRow
			case "percentage-of-incremental-row":
				alg = model.AlgPctOfIncRow
			default:
				alg = model.AlgAbsolute
			}
			mul, _ := strconv.ParseFloat(arg(w, 4), 64)
			div, _ := strconv.ParseFloat(arg(w, 5), 64)
			d := model.DimDef{ID: w[1], Name: arg(w, 2), Algorithm: alg, Multiplier: mul, Divisor: div, Hidden: strings.Contains(arg(w, 6), "hidden")}
			replaced := false
			for i := range cur.Dims {
				if cur.Dims[i].ID == d.ID {
					cur.Dims[i] = d
					replaced = true
				}
			}
			if !replaced {
				cur.Dims = append(cur.Dims, d)
			}
		case "CLABEL":
			if cur != nil && len(w) >= 3 {
				if cur.Labels == nil {
					cur.Labels = map[string]string{}
				}
				cur.Labels[w[1]] = w[2]
			}
		case "BEGIN":
			inBegin = charts[arg(w, 1)]
			curVals = map[string]float64{}
		case "SET":
			if inBegin == nil || len(w) < 2 {
				continue
			}
			// "SET id = value" or "SET id=value"
			id, val := w[1], arg(w, 3)
			if i := strings.Index(id, "="); i > 0 {
				id, val = id[:i], id[i+1:]
			} else if arg(w, 2) != "=" {
				val = arg(w, 2)
			}
			if val == "" {
				continue
			}
			if v, err := strconv.ParseFloat(val, 64); err == nil {
				curVals[id] = v
			}
		case "END":
			if inBegin != nil {
				every := int64(inBegin.UpdateEvery)
				t := time.Now().Unix()
				t -= t % every
				pm.host.DefineChart(inBegin).Collect(t, curVals)
			}
			inBegin = nil
		case "DISABLE":
			return true
		case "FLUSH", "VARIABLE", "HOST_LABEL", "CLABEL_COMMIT", "OVERWRITE", "FUNCTION", "HOST_DEFINE", "HOST_DEFINE_END", "HOST":
			// accepted but not needed
		}
	}
	return false
}

// ParseString is a test helper.
func (pm *PluginManager) ParseString(s string) bool {
	return pm.parse(strings.NewReader(s), "test")
}

var _ = fmt.Sprintf
