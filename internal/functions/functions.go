// Package functions implements on-demand live tables ("Functions"):
// processes, network connections, systemd journal logs and services.
package functions

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"vitals/internal/collectors"
)

// Column describes a table column.
type Column struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Type  string `json:"type"` // string | number | percent | time | duration | status
	Unit  string `json:"unit,omitempty"`
	Wide  bool   `json:"wide,omitempty"`
}

// Table is a function result.
type Table struct {
	Name    string   `json:"name"`
	Title   string   `json:"title"`
	Info    string   `json:"info,omitempty"`
	Columns []Column `json:"columns"`
	Rows    [][]any  `json:"rows"`
	Sort    string   `json:"sort"`
	Desc    bool     `json:"desc"`
	Updated int64    `json:"updated"`
	Facets  []string `json:"facets,omitempty"` // columns suitable for filtering
	// Selectors are parameters the function needs, with their choices.
	Selectors []Selector `json:"selectors,omitempty"`
	Source    string     `json:"source,omitempty"`
	// Logs is set by log explorers (has_history functions).
	Logs *LogsInfo `json:"logs,omitempty"`
	// Charts aggregate numeric columns, grouped by the values of a column
	// (Netdata's "charts", "default_charts" and "group_by").
	Charts        map[string]FnChart `json:"charts,omitempty"`
	DefaultCharts [][]string         `json:"default_charts,omitempty"` // [chart id, group-by id]
	GroupBy       []FnGroupBy        `json:"group_by,omitempty"`
}

// FnGroupBy is a column charts can be grouped by.
type FnGroupBy struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Column string `json:"column"`
}

// FnChart sums columns of a function table (or counts its rows when it
// names none) for each value of a group-by column.
type FnChart struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"` // bar | stacked-bar | doughnut
	Columns []string `json:"columns"`
}

// Info describes an available function.
type Info struct {
	Name        string   `json:"name"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Params      []string `json:"params,omitempty"`
	Source      string   `json:"source,omitempty"`   // "built-in" or the plugin that offers it
	Tags        string   `json:"tags,omitempty"`     // e.g. "top", "logs"
	MinRole     string   `json:"min_role,omitempty"` // role needed to run it
	Refresh     int      `json:"refresh,omitempty"`  // suggested auto-refresh, seconds
}

// List returns the functions available on this node.
func List() []Info {
	out := []Info{
		{Name: "processes", Title: "Processes", Description: "Live process table with CPU, memory, threads and disk I/O"},
		{Name: "network-connections", Title: "Network connections", Description: "Open TCP/UDP sockets with owning process"},
	}
	if len(logSources()) > 0 {
		out = append(out, Info{Name: "logs", Title: "Logs", Description: "Explore the systemd journal and log files: full-text search, facets, histogram and live tail", Tags: "logs"})
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		out = append(out, Info{Name: "systemd-services", Title: "systemd services", Description: "State of all systemd service units"})
	}
	out = append(out, Info{Name: "mount-points", Title: "Mount points", Description: "Mounted filesystems and their usage"})
	return out
}

// IsBuiltin reports whether name is one of the built-in functions.
func IsBuiltin(name string) bool {
	switch name {
	case "processes", "network-connections", "logs", "systemd-services", "mount-points":
		return true
	}
	return false
}

// Run executes a function.
func Run(name string, args map[string]string) (*Table, error) {
	var t *Table
	var err error
	switch name {
	case "processes":
		t, err = processes()
	case "network-connections":
		t, err = connections()
	case "logs":
		t, err = logs(args)
	case "systemd-services":
		t, err = services()
	case "mount-points":
		t, err = mounts()
	default:
		return nil, fmt.Errorf("unknown function %q", name)
	}
	if t != nil {
		if t.Rows == nil {
			t.Rows = [][]any{}
		}
		t.Name = name
		t.Updated = time.Now().Unix()
		addCharts(t)
	}
	return t, err
}

func gb(cols ...string) []FnGroupBy {
	var out []FnGroupBy
	for _, c := range cols {
		k, n, _ := strings.Cut(c, "=")
		out = append(out, FnGroupBy{ID: k, Name: n, Column: k})
	}
	return out
}

// addCharts adds the charts of the built-in tables.
func addCharts(t *Table) {
	switch t.Name {
	case "processes":
		t.Charts = map[string]FnChart{"cpu": {"CPU", "stacked-bar", []string{"cpu"}}, "memory": {"Memory", "stacked-bar", []string{"rss", "swap"}},
			"io": {"Disk I/O", "stacked-bar", []string{"read", "write"}}, "threads": {"Threads", "bar", []string{"threads"}}, "count": {"Processes", "bar", nil}}
		hasGPU := false
		for _, c := range t.Columns {
			hasGPU = hasGPU || c.Key == "gpu"
		}
		if hasGPU {
			t.Charts["gpu"] = FnChart{"GPU", "stacked-bar", []string{"gpu"}}
		}
		t.GroupBy = gb("group=App group", "container=Container", "user=User", "name=Name", "state=State")
		t.DefaultCharts = [][]string{{"cpu", "group"}, {"io", "group"}, {"memory", "group"}}
		for _, r := range t.Rows {
			if r[2] != hostContainer { // with containers running, show what each uses
				t.DefaultCharts = [][]string{{"cpu", "container"}, {"io", "container"}, {"memory", "container"}}
				break
			}
		}
		if hasGPU {
			t.DefaultCharts = append(t.DefaultCharts[:1:1], append([][]string{{"gpu", t.DefaultCharts[0][1]}}, t.DefaultCharts[1:]...)...)
		}
	case "network-connections":
		t.Charts = map[string]FnChart{"count": {"Connections", "bar", nil}, "queues": {"Socket queues", "stacked-bar", []string{"txq", "rxq"}}}
		t.GroupBy = gb("state=State", "process=Process", "protocol=Protocol", "remote=Remote address", "lport=Local port")
		t.DefaultCharts = [][]string{{"count", "state"}, {"count", "process"}}
	case "mount-points":
		t.Charts = map[string]FnChart{"space": {"Disk space", "stacked-bar", []string{"used", "avail"}}, "count": {"Mount points", "bar", nil}}
		t.GroupBy = gb("fstype=Type", "device=Device", "mount=Mount point")
		t.DefaultCharts = [][]string{{"space", "mount"}}
	case "systemd-services":
		t.Charts = map[string]FnChart{"count": {"Services", "bar", nil}}
		t.GroupBy = gb("active=Active", "sub=Sub-state", "load=Load")
		t.DefaultCharts = [][]string{{"count", "sub"}}
	}
}

// hostContainer is the container column of processes that run outside any
// container (container names cannot contain parentheses).
const hostContainer = "(host)"

// processSnapshot is the apps collector's process table (replaced in tests).
var processSnapshot = collectors.ProcessSnapshot

func processes() (*Table, error) {
	snap := processSnapshot()
	if snap == nil {
		return nil, fmt.Errorf("the apps collector is disabled")
	}
	pids := make([]int, len(snap))
	for i, p := range snap {
		pids[i] = p.PID
	}
	ctr := collectors.ProcessContainers(pids)
	// GPU columns when a process has a GPU open: its busiest engine (with
	// the kernel's per-client busy time), the engines it uses and its memory
	var gpuOpen, gpuStats bool
	for _, p := range snap {
		gpuOpen = gpuOpen || p.GPUClients > 0
		gpuStats = gpuStats || p.GPUStats
	}
	t := &Table{Title: "Processes", Sort: "cpu", Desc: true, Facets: []string{"container", "user", "group", "state"}}
	// what tells processes apart comes first, so it fits a phone's width
	t.Columns = []Column{{"pid", "PID", "number", "", false}, {"name", "Name", "string", "", false}, {"container", "Container", "string", "", false},
		{"cpu", "CPU", "percent", "%", false}}
	if gpuStats {
		t.Columns = append(t.Columns, Column{"gpu", "GPU", "percent", "%", false})
	}
	t.Columns = append(t.Columns, Column{"rss", "Memory", "number", "MiB", false}, Column{"swap", "Swap", "number", "MiB", false},
		Column{"read", "Read", "number", "KiB/s", false}, Column{"write", "Write", "number", "KiB/s", false})
	if gpuOpen {
		t.Columns = append(t.Columns, Column{"gpu_engines", "GPU engines", "string", "", false}, Column{"gpu_mem", "GPU memory", "number", "MiB", false})
	}
	t.Columns = append(t.Columns, Column{"threads", "Threads", "number", "", false},
		Column{"user", "User", "string", "", false}, Column{"group", "App group", "string", "", false}, Column{"state", "State", "string", "", false},
		Column{"uptime", "Uptime", "duration", "s", false}, Column{"ppid", "PPID", "number", "", false}, Column{"cmd", "Command", "string", "", true})
	for _, p := range snap {
		cmd := strings.TrimSpace(strings.ReplaceAll(readFile(filepath.Join(collectors.ProcRoot, strconv.Itoa(p.PID), "cmdline")), "\x00", " "))
		if cmd == "" {
			cmd = "[" + p.Name + "]"
		}
		if len(cmd) > 300 {
			cmd = cmd[:300] + "…"
		}
		c := ctr[p.PID]
		if c == "" {
			c = hostContainer
		}
		row := []any{p.PID, p.Name, c, round(p.CPU, 2)}
		if gpuStats {
			row = append(row, round(p.GPU, 2))
		}
		row = append(row, round(p.RSS, 1), round(p.Swap, 1), round(p.ReadKBs, 1), round(p.WriteKBs, 1))
		if gpuOpen {
			row = append(row, p.GPUEngines, round(p.GPUMem, 1))
		}
		t.Rows = append(t.Rows, append(row, p.Threads, p.User, p.Group, p.State, int64(p.Uptime), p.PPID, cmd))
	}
	return t, nil
}

func round(v float64, d int) float64 {
	p := 1.0
	for i := 0; i < d; i++ {
		p *= 10
	}
	return float64(int64(v*p+0.5)) / p
}

func readFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

var tcpStates = map[string]string{"01": "ESTABLISHED", "02": "SYN_SENT", "03": "SYN_RECV", "04": "FIN_WAIT1", "05": "FIN_WAIT2", "06": "TIME_WAIT",
	"07": "CLOSE", "08": "CLOSE_WAIT", "09": "LAST_ACK", "0A": "LISTEN", "0B": "CLOSING"}

func decodeAddr(s string) (string, int) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return s, 0
	}
	port, _ := strconv.ParseInt(parts[1], 16, 32)
	b, err := hex.DecodeString(parts[0])
	if err != nil {
		return parts[0], int(port)
	}
	// each 32-bit word is little-endian
	for i := 0; i+4 <= len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	ip := net.IP(b)
	if v4 := ip.To4(); v4 != nil && len(b) == 16 {
		return v4.String(), int(port)
	}
	return ip.String(), int(port)
}

func socketOwners() map[string][2]string {
	out := map[string][2]string{}
	dirs, _ := os.ReadDir(collectors.ProcRoot)
	for _, d := range dirs {
		if _, err := strconv.Atoi(d.Name()); err != nil {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(collectors.ProcRoot, d.Name(), "fd"))
		if err != nil {
			continue
		}
		var comm string
		for _, fd := range fds {
			l, err := os.Readlink(filepath.Join(collectors.ProcRoot, d.Name(), "fd", fd.Name()))
			if err != nil || !strings.HasPrefix(l, "socket:[") {
				continue
			}
			if comm == "" {
				comm = strings.TrimSpace(readFile(filepath.Join(collectors.ProcRoot, d.Name(), "comm")))
			}
			out[l[8:len(l)-1]] = [2]string{d.Name(), comm}
		}
	}
	return out
}

func connections() (*Table, error) {
	owners := socketOwners()
	t := &Table{Title: "Network connections", Sort: "state", Facets: []string{"protocol", "state", "process"},
		Columns: []Column{{"protocol", "Protocol", "string", "", false}, {"state", "State", "string", "", false}, {"local", "Local address", "string", "", false},
			{"lport", "Local port", "number", "", false}, {"remote", "Remote address", "string", "", false}, {"rport", "Remote port", "number", "", false},
			{"pid", "PID", "number", "", false}, {"process", "Process", "string", "", false}, {"txq", "Send queue", "number", "", false}, {"rxq", "Receive queue", "number", "", false}}}
	for _, proto := range []string{"tcp", "tcp6", "udp", "udp6"} {
		f, err := os.Open(filepath.Join(collectors.ProcRoot, "net", proto))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		first := true
		for sc.Scan() {
			if first {
				first = false
				continue
			}
			fl := strings.Fields(sc.Text())
			if len(fl) < 10 {
				continue
			}
			la, lp := decodeAddr(fl[1])
			ra, rp := decodeAddr(fl[2])
			st := tcpStates[fl[3]]
			if strings.HasPrefix(proto, "udp") {
				st = map[bool]string{true: "LISTEN", false: "CONNECTED"}[rp == 0]
			}
			q := strings.Split(fl[4], ":")
			var tx, rx int64
			if len(q) == 2 {
				tx, _ = strconv.ParseInt(q[0], 16, 64)
				rx, _ = strconv.ParseInt(q[1], 16, 64)
			}
			own := owners[fl[9]]
			pid, _ := strconv.Atoi(own[0])
			t.Rows = append(t.Rows, []any{proto, st, la, lp, ra, rp, pid, own[1], tx, rx})
		}
		f.Close()
	}
	return t, nil
}

var prioNames = []string{"emerg", "alert", "crit", "err", "warning", "notice", "info", "debug"}

func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any: // journal stores non-UTF8 messages as byte arrays
		b := make([]byte, 0, len(x))
		for _, c := range x {
			if f, ok := c.(float64); ok {
				b = append(b, byte(f))
			}
		}
		return string(b)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func sanitizeArg(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ':' || r == '.' || r == '@' || r == '_' || r == ' ' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return -1
	}, strings.TrimLeft(s, "-")) // never allow injecting options
}

func services() (*Table, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "list-units", "--type=service", "--all", "--no-legend", "--no-pager", "--plain").Output()
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("systemctl: %v", err)
	}
	t := &Table{Title: "systemd services", Sort: "active", Facets: []string{"load", "active", "sub"},
		Columns: []Column{{"unit", "Unit", "string", "", false}, {"load", "Load", "string", "", false}, {"active", "Active", "status", "", false},
			{"sub", "Sub-state", "string", "", false}, {"description", "Description", "string", "", true}}}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) < 4 {
			continue
		}
		t.Rows = append(t.Rows, []any{f[0], f[1], f[2], f[3], strings.Join(f[4:], " ")})
	}
	sort.SliceStable(t.Rows, func(i, j int) bool { return t.Rows[i][2].(string) == "failed" && t.Rows[j][2].(string) != "failed" })
	return t, nil
}

func mounts() (*Table, error) {
	t := &Table{Title: "Mount points", Sort: "used_pct", Desc: true, Facets: []string{"fstype"},
		Columns: []Column{{"mount", "Mount point", "string", "", false}, {"device", "Device", "string", "", false}, {"fstype", "Type", "string", "", false},
			{"size", "Size", "number", "GiB", false}, {"used", "Used", "number", "GiB", false}, {"avail", "Available", "number", "GiB", false},
			{"used_pct", "Used", "percent", "%", false}, {"inodes_pct", "Inodes used", "percent", "%", false}, {"options", "Options", "string", "", true}}}
	f, err := os.Open(filepath.Join(collectors.ProcRoot, "self/mounts"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fl := strings.Fields(sc.Text())
		if len(fl) < 4 {
			continue
		}
		size, used, avail, pct, ipct := statfs(fl[1])
		if size == 0 {
			continue
		}
		t.Rows = append(t.Rows, []any{fl[1], fl[0], fl[2], round(size, 2), round(used, 2), round(avail, 2), round(pct, 1), round(ipct, 1), fl[3]})
	}
	return t, nil
}
