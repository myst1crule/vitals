// Package functions implements on-demand live tables ("Functions"):
// processes, network connections, systemd journal logs and services.
package functions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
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
	if _, err := exec.LookPath("journalctl"); err == nil {
		out = append(out, Info{Name: "logs", Title: "Logs (systemd journal)", Description: "Search the systemd journal", Params: []string{"since", "priority", "unit", "query", "limit"}})
	} else if logFile() != "" {
		out = append(out, Info{Name: "logs", Title: "Logs (" + logFile() + ")", Description: "Search the system log", Params: []string{"query", "limit"}})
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
		t.Name = name
		t.Updated = time.Now().Unix()
	}
	return t, err
}

func processes() (*Table, error) {
	snap := collectors.ProcessSnapshot()
	if snap == nil {
		return nil, fmt.Errorf("the apps collector is disabled")
	}
	t := &Table{Title: "Processes", Sort: "cpu", Desc: true, Facets: []string{"user", "group", "state"},
		Columns: []Column{{"pid", "PID", "number", "", false}, {"name", "Name", "string", "", false}, {"cmd", "Command", "string", "", true},
			{"user", "User", "string", "", false}, {"group", "App group", "string", "", false}, {"state", "State", "string", "", false},
			{"cpu", "CPU", "percent", "%", false}, {"rss", "Memory", "number", "MiB", false}, {"swap", "Swap", "number", "MiB", false},
			{"threads", "Threads", "number", "", false}, {"read", "Read", "number", "KiB/s", false}, {"write", "Write", "number", "KiB/s", false},
			{"uptime", "Uptime", "duration", "s", false}, {"ppid", "PPID", "number", "", false}}}
	for _, p := range snap {
		cmd := strings.TrimSpace(strings.ReplaceAll(readFile(filepath.Join(collectors.ProcRoot, strconv.Itoa(p.PID), "cmdline")), "\x00", " "))
		if cmd == "" {
			cmd = "[" + p.Name + "]"
		}
		if len(cmd) > 300 {
			cmd = cmd[:300] + "…"
		}
		t.Rows = append(t.Rows, []any{p.PID, p.Name, cmd, p.User, p.Group, p.State, round(p.CPU, 2), round(p.RSS, 1), round(p.Swap, 1), p.Threads,
			round(p.ReadKBs, 1), round(p.WriteKBs, 1), int64(p.Uptime), p.PPID})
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

func logFile() string {
	for _, f := range []string{"/var/log/syslog", "/var/log/messages"} {
		if _, err := os.Stat(f); err == nil {
			return f
		}
	}
	return ""
}

var prioNames = []string{"emerg", "alert", "crit", "err", "warning", "notice", "info", "debug"}

func logs(args map[string]string) (*Table, error) {
	limit, _ := strconv.Atoi(args["limit"])
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	t := &Table{Title: "Logs", Sort: "time", Desc: true, Facets: []string{"priority", "source", "unit"},
		Columns: []Column{{"time", "Time", "time", "", false}, {"priority", "Priority", "status", "", false}, {"source", "Source", "string", "", false},
			{"unit", "Unit", "string", "", false}, {"pid", "PID", "number", "", false}, {"message", "Message", "string", "", true}}}
	if _, err := exec.LookPath("journalctl"); err == nil {
		cargs := []string{"-o", "json", "--no-pager", "-n", strconv.Itoa(limit), "-r"}
		if s := args["since"]; s != "" {
			if _, err := strconv.Atoi(strings.TrimPrefix(s, "-")); err == nil {
				s = "-" + strings.TrimPrefix(s, "-") + "s"
			}
			cargs = append(cargs, "--since", sanitizeArg(s))
		}
		if p := args["priority"]; p != "" {
			cargs = append(cargs, "-p", sanitizeArg(p))
		}
		if u := args["unit"]; u != "" {
			cargs = append(cargs, "-u", sanitizeArg(u))
		}
		if q := args["query"]; q != "" {
			cargs = append(cargs, "-g", q, "--case-sensitive=false")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "journalctl", cargs...).Output()
		if err != nil && len(out) == 0 {
			if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
				return nil, fmt.Errorf("journalctl: %s", strings.TrimSpace(string(ee.Stderr)))
			}
			return t, nil // no matches
		}
		for _, line := range bytes.Split(out, []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var m map[string]any
			if json.Unmarshal(line, &m) != nil {
				continue
			}
			ts, _ := strconv.ParseInt(str(m["__REALTIME_TIMESTAMP"]), 10, 64)
			prio, _ := strconv.Atoi(str(m["PRIORITY"]))
			pn := "info"
			if prio >= 0 && prio < len(prioNames) {
				pn = prioNames[prio]
			}
			src := str(m["SYSLOG_IDENTIFIER"])
			if src == "" {
				src = str(m["_COMM"])
			}
			pid, _ := strconv.Atoi(str(m["_PID"]))
			t.Rows = append(t.Rows, []any{ts / 1e6, pn, src, str(m["_SYSTEMD_UNIT"]), pid, str(m["MESSAGE"])})
		}
		return t, nil
	}
	lf := logFile()
	if lf == "" {
		return nil, fmt.Errorf("no journal or syslog file available")
	}
	lines, err := tail(lf, limit*4)
	if err != nil {
		return nil, err
	}
	q := strings.ToLower(args["query"])
	for i := len(lines) - 1; i >= 0 && len(t.Rows) < limit; i-- {
		l := lines[i]
		if q != "" && !strings.Contains(strings.ToLower(l), q) {
			continue
		}
		t.Rows = append(t.Rows, []any{nil, "info", "", "", 0, l})
	}
	return t, nil
}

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

func tail(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, _ := f.Stat()
	off := st.Size() - int64(n)*200
	if off < 0 {
		off = 0
	}
	f.Seek(off, 0)
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	if off > 0 && len(out) > 0 {
		out = out[1:]
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out, nil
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
