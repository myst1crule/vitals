package functions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The log explorer: a query engine over the systemd journal and plain log
// files, with the same model as Netdata's logs functions: a time range, a
// full-text query, facets (fields whose values can be filtered, each with
// the number of matching entries), a histogram, and pages of entries
// anchored on a timestamp that can be followed live.

// LogFiles lists extra log files (globs) the explorer can read, besides the
// ones it finds itself under /var/log.
var LogFiles []string

// MaxLogScan is the most entries one query reads. Older entries in the
// range are left out (the response says so).
var MaxLogScan = 250000

// LogsInfo is the log-explorer part of a Table.
type LogsInfo struct {
	Source     string              `json:"source"`
	Sources    []Option            `json:"sources"`
	After      int64               `json:"after"`
	Before     int64               `json:"before"`
	Facets     []LogFacet          `json:"facets,omitempty"`
	Histogram  *Histogram          `json:"histogram,omitempty"`
	Histograms []Option            `json:"histograms,omitempty"` // fields the histogram can be split by
	Items      LogItems            `json:"items"`
	Anchor     int64               `json:"anchor,omitempty"` // usec
	Direction  string              `json:"direction"`
	Newest     int64               `json:"newest,omitempty"` // usec of the newest matching entry
	Oldest     int64               `json:"oldest,omitempty"`
	Partial    bool                `json:"partial,omitempty"`
	Filters    map[string][]string `json:"filters,omitempty"`
}

// LogFacet is a field with the number of entries for each of its values.
type LogFacet struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Options []FacetOption `json:"options"`
}

// FacetOption is one value of a facet.
type FacetOption struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// Histogram counts matching entries over time, split by the values of a field.
type Histogram struct {
	Field   string    `json:"field"`
	Name    string    `json:"name"`
	Step    int64     `json:"step"` // seconds
	Series  []Option  `json:"series"`
	Buckets [][]int64 `json:"buckets"` // [start, count of series 0, 1, ...]
}

// LogItems says how many entries a query read, matched and returned.
type LogItems struct {
	Evaluated int `json:"evaluated"`
	Matched   int `json:"matched"`
	Returned  int `json:"returned"`
	Max       int `json:"max_to_return"`
}

// logEntry is one log record: its time (usec) and its fields.
type logEntry struct {
	ts     int64
	fields map[string]string
}

// logQuery is a parsed log-explorer request.
type logQuery struct {
	source    string
	after     int64 // seconds
	before    int64
	anchor    int64 // usec, 0 = newest
	direction string
	last      int
	query     string
	filters   map[string][]string
	histogram string
	dataOnly  bool
	tail      bool
}

// reserved arguments; every other argument filters a field (FIELD=v1,v2).
var logArgs = map[string]bool{"source": true, "after": true, "before": true, "anchor": true, "direction": true, "last": true,
	"query": true, "histogram": true, "data_only": true, "tail": true, "facets": true, "if_modified_since": true, "delta": true,
	"since": true, "priority": true, "unit": true, "limit": true, "sampling": true, "info": true}

func parseLogQuery(args map[string]string, now time.Time) logQuery {
	q := logQuery{source: args["source"], direction: "backward", last: 200, query: strings.TrimSpace(args["query"]),
		filters: map[string][]string{}, histogram: args["histogram"]}
	num := func(k string) int64 { v, _ := strconv.ParseFloat(args[k], 64); return int64(v) }
	q.before, q.after = num("before"), num("after")
	// relative times, as in Netdata: negative or small values count back from now
	if q.before <= 0 {
		q.before = now.Unix() + q.before
	}
	if q.after < 0 {
		q.after = q.before + q.after
	}
	if s := num("since"); q.after == 0 && s > 0 { // the older "since" argument (seconds back)
		q.after = q.before - s
	}
	if q.after == 0 {
		q.after = q.before - 3600
	}
	if q.after > q.before {
		q.after, q.before = q.before, q.after
	}
	q.anchor = num("anchor")
	if d := args["direction"]; d == "forward" {
		q.direction = d
	}
	if n := int(num("last")); n > 0 {
		q.last = min(n, 5000)
	} else if n := int(num("limit")); n > 0 {
		q.last = min(n, 5000)
	}
	q.dataOnly = isTrue(args["data_only"])
	q.tail = isTrue(args["tail"])
	for k, v := range args {
		if logArgs[k] || v == "" || strings.HasPrefix(k, "__") {
			continue
		}
		q.filters[k] = splitList(v)
	}
	// the older arguments of the logs function
	if p := args["priority"]; p != "" {
		if lo, hi, ok := strings.Cut(p, ".."); ok {
			a, _ := strconv.Atoi(lo)
			b, _ := strconv.Atoi(hi)
			for i := a; i <= b && i < 8; i++ {
				q.filters["PRIORITY"] = append(q.filters["PRIORITY"], strconv.Itoa(i))
			}
		} else {
			q.filters["PRIORITY"] = splitList(p)
		}
	}
	if u := args["unit"]; u != "" {
		q.filters["_SYSTEMD_UNIT"] = splitList(u)
	}
	return q
}

func isTrue(s string) bool { return s == "true" || s == "1" || s == "yes" }

func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ---- sources ----

// logReader reads entries newest first within [after, before], calling fn
// until it returns false.
type logReader func(ctx context.Context, q logQuery, fn func(logEntry) bool) error

func hasJournal() bool {
	_, err := exec.LookPath("journalctl")
	return err == nil
}

// logSources lists the sources this node can search.
func logSources() []Option {
	var out []Option
	if hasJournal() {
		out = append(out, Option{"journal", "systemd journal (all)"}, Option{"journal:system", "systemd journal (system)"}, Option{"journal:user", "systemd journal (users)"})
		if st, err := os.Stat("/var/log/journal/remote"); err == nil && st.IsDir() {
			out = append(out, Option{"journal:remote", "systemd journal (remote)"})
		}
	}
	for _, f := range logFileList() {
		out = append(out, Option{"file:" + f, filepath.Base(f) + " — " + filepath.Dir(f)})
	}
	return out
}

var stdLogFiles = []string{"/var/log/syslog", "/var/log/messages", "/var/log/auth.log", "/var/log/secure", "/var/log/kern.log",
	"/var/log/daemon.log", "/var/log/cron", "/var/log/maillog", "/var/log/mail.log", "/var/log/dpkg.log", "/var/log/dnf.log",
	"/var/log/nginx/*.log", "/var/log/apache2/*.log", "/var/log/httpd/*log", "/var/log/postgresql/*.log", "/var/log/mysql/*.log",
	"/var/log/redis/*.log", "/var/log/haproxy.log", "/var/log/fail2ban.log", "/var/log/ufw.log", "/var/log/audit/audit.log"}

func logFileList() []string {
	seen := map[string]bool{}
	var out []string
	for _, g := range append(append([]string{}, stdLogFiles...), LogFiles...) {
		m, _ := filepath.Glob(g)
		for _, f := range m {
			if seen[f] {
				continue
			}
			if st, err := os.Stat(f); err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

func defaultLogSource() string {
	if s := logSources(); len(s) > 0 {
		return s[0].ID
	}
	return ""
}

// readerFor returns the reader of a source; a file must be one the explorer lists.
func readerFor(src string) (logReader, error) {
	if src == "journal" || strings.HasPrefix(src, "journal:") {
		if !hasJournal() {
			return nil, fmt.Errorf("journalctl is not available on this node")
		}
		var extra []string
		switch src {
		case "journal:system":
			extra = []string{"--system"}
		case "journal:user":
			extra = []string{"--user"}
		case "journal:remote":
			extra = []string{"--directory=/var/log/journal/remote"}
		}
		return journalReader(extra), nil
	}
	if f, ok := strings.CutPrefix(src, "file:"); ok {
		for _, l := range logFileList() {
			if l == f {
				return fileReader(f), nil
			}
		}
		return nil, fmt.Errorf("%s is not a log file this node offers", f)
	}
	return nil, fmt.Errorf("unknown log source %q", src)
}

// journalCmd runs journalctl; tests replace it.
var journalCmd = func(ctx context.Context, args []string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	var stderr strings.Builder
	cmd.Stderr = &limitedWriter{&stderr, 4096}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return out, func() error {
		err := cmd.Wait()
		if err != nil && ctx.Err() == nil && stderr.Len() > 0 {
			return fmt.Errorf("journalctl: %s", strings.TrimSpace(stderr.String()))
		}
		return nil
	}, nil
}

type limitedWriter struct {
	w *strings.Builder
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if room := l.n - l.w.Len(); room > 0 {
		l.w.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func journalReader(extra []string) logReader {
	return func(ctx context.Context, q logQuery, fn func(logEntry) bool) error {
		args := append([]string{"-o", "json", "--no-pager", "-r", "--since", "@" + strconv.FormatInt(q.after, 10),
			"--until", "@" + strconv.FormatInt(q.before, 10)}, extra...)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		out, wait, err := journalCmd(ctx, args)
		if err != nil {
			return err
		}
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 256*1024), 8<<20)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			e := logEntry{fields: make(map[string]string, len(m))}
			for k, v := range m {
				if k == "__CURSOR" || k == "__MONOTONIC_TIMESTAMP" || k == "__SEQNUM" || k == "__SEQNUM_ID" {
					continue
				}
				e.fields[k] = str(v)
			}
			e.ts, _ = strconv.ParseInt(e.fields["__REALTIME_TIMESTAMP"], 10, 64)
			delete(e.fields, "__REALTIME_TIMESTAMP")
			if !fn(e) {
				cancel()
				break
			}
		}
		out.Close()
		return wait()
	}
}

// fileReader reads a log file (and its first rotation) backwards.
func fileReader(path string) logReader {
	return func(ctx context.Context, q logQuery, fn func(logEntry) bool) error {
		var lastTS int64
		for i, p := range []string{path, path + ".1"} {
			f, err := os.Open(p)
			if err != nil {
				if i == 0 {
					return err
				}
				return nil
			}
			st, _ := f.Stat()
			if lastTS == 0 {
				lastTS = st.ModTime().UnixMicro()
			}
			parser := newLineParser(st.ModTime())
			stop := false
			err = readBackwards(f, st.Size(), func(line string) bool {
				if ctx.Err() != nil {
					stop = true
					return false
				}
				e := parser.parse(line)
				if e.ts == 0 {
					e.ts = lastTS // a continuation line: the time of its neighbour
				} else {
					lastTS = e.ts
				}
				if e.ts > q.before*1e6+999999 {
					return true
				}
				if e.ts < q.after*1e6 {
					stop = true
					return false
				}
				if !fn(e) {
					stop = true
					return false
				}
				return true
			})
			f.Close()
			if err != nil || stop {
				return err
			}
		}
		return nil
	}
}

// readBackwards calls fn with the lines of f, last line first.
func readBackwards(f *os.File, size int64, fn func(string) bool) error {
	const chunk = 64 * 1024
	var rest []byte
	pos := size
	for pos > 0 {
		n := int64(chunk)
		if pos < n {
			n = pos
		}
		pos -= n
		buf := make([]byte, n, n+int64(len(rest)))
		if _, err := f.ReadAt(buf, pos); err != nil && err != io.EOF {
			return err
		}
		buf = append(buf, rest...)
		for {
			i := bytes.LastIndexByte(buf, '\n')
			if i < 0 {
				break
			}
			line := strings.TrimRight(string(buf[i+1:]), "\r")
			buf = buf[:i]
			if line != "" && !fn(line) {
				return nil
			}
		}
		rest = buf
		if len(rest) > 4<<20 { // a line longer than 4 MiB: give it up
			rest = rest[len(rest)-4<<20:]
		}
	}
	if line := strings.TrimRight(string(rest), "\r"); line != "" {
		fn(line)
	}
	return nil
}

// ---- line formats ----

type lineParser struct {
	year  int
	mtime time.Time
}

func newLineParser(mtime time.Time) *lineParser { return &lineParser{year: mtime.Year(), mtime: mtime} }

var (
	reRFC5424 = regexp.MustCompile(`^<(\d{1,3})>1 (\S+) (\S+) (\S+) (\S+) (\S+) (-|\[.*?\]) ?(.*)$`)
	reSyslog  = regexp.MustCompile(`^(?:<(\d{1,3})>)?([A-Z][a-z]{2} [ 0-9]\d \d\d:\d\d:\d\d|\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:?\d\d)?) (\S+) ([^:\[\s]+)(?:\[(\d+)\])?: ?(.*)$`)
	reAccess  = regexp.MustCompile(`^(\S+) \S+ (\S+) \[([^\]]+)\] "(\S+) (\S+)(?: (\S+))?" (\d{3}) (\d+|-)(?: "([^"]*)" "([^"]*)")?`)
	reISO     = regexp.MustCompile(`^\[?(\d{4}-\d\d-\d\d[ T]\d\d:\d\d:\d\d(?:[.,]\d+)?(?: ?(?:Z|[+-]\d\d:?\d\d|UTC|GMT|[A-Z]{1,2}[SD]T|CES?T|EES?T|WES?T|JST|IST|MSK)\b)?)\]?\s*(.*)$`)
	reLevel   = regexp.MustCompile(`(?i)\b(emerg|emergency|alert|crit|critical|fatal|panic|err|error|warn|warning|notice|info|debug|trace)\b`)
	reLogfmt  = regexp.MustCompile(`(\w[\w.\-]*)=("(?:[^"\\]|\\.)*"|\S*)`)
)

var levelPrio = map[string]string{"emerg": "0", "emergency": "0", "panic": "0", "alert": "1", "crit": "2", "critical": "2", "fatal": "2",
	"err": "3", "error": "3", "eror": "3", "warn": "4", "warning": "4", "notice": "5", "info": "6", "information": "6", "debug": "7", "trace": "7", "dbug": "7"}

func (p *lineParser) parse(line string) logEntry {
	e := logEntry{fields: map[string]string{}}
	if strings.HasPrefix(line, "{") && strings.HasSuffix(strings.TrimSpace(line), "}") && p.json(line, &e) {
		return e
	}
	if m := reRFC5424.FindStringSubmatch(line); m != nil {
		pri, _ := strconv.Atoi(m[1])
		e.fields["PRIORITY"], e.fields["SYSLOG_FACILITY"] = strconv.Itoa(pri%8), strconv.Itoa(pri/8)
		e.ts = parseAnyTime(m[2], p.year)
		set(e.fields, "_HOSTNAME", m[3])
		set(e.fields, "SYSLOG_IDENTIFIER", m[4])
		set(e.fields, "_PID", m[5])
		set(e.fields, "SYSLOG_MSGID", m[6])
		e.fields["MESSAGE"] = m[8]
		return e
	}
	if m := reSyslog.FindStringSubmatch(line); m != nil {
		if m[1] != "" {
			pri, _ := strconv.Atoi(m[1])
			e.fields["PRIORITY"], e.fields["SYSLOG_FACILITY"] = strconv.Itoa(pri%8), strconv.Itoa(pri/8)
		}
		e.ts = parseAnyTime(m[2], p.year)
		if e.ts > p.mtime.Add(48*time.Hour).UnixMicro() { // a December line read in January
			e.ts = parseAnyTime(m[2], p.year-1)
		}
		e.fields["_HOSTNAME"], e.fields["SYSLOG_IDENTIFIER"] = m[3], m[4]
		set(e.fields, "_PID", m[5])
		e.fields["MESSAGE"] = m[6]
		if _, ok := e.fields["PRIORITY"]; !ok {
			e.fields["PRIORITY"] = guessPriority(m[6])
		}
		return e
	}
	if m := reAccess.FindStringSubmatch(line); m != nil {
		if t, err := time.Parse("02/Jan/2006:15:04:05 -0700", m[3]); err == nil {
			e.ts = t.UnixMicro()
		}
		e.fields["CLIENT"], e.fields["METHOD"], e.fields["URL"], e.fields["STATUS"] = m[1], m[4], m[5], m[7]
		set(e.fields, "USER", strings.Trim(m[2], "-"))
		set(e.fields, "PROTOCOL", m[6])
		set(e.fields, "BYTES", strings.Trim(m[8], "-"))
		set(e.fields, "REFERER", strings.Trim(m[9], "-"))
		set(e.fields, "USER_AGENT", strings.Trim(m[10], "-"))
		e.fields["STATUS_CLASS"] = m[7][:1] + "xx"
		switch m[7][0] {
		case '5':
			e.fields["PRIORITY"] = "3"
		case '4':
			e.fields["PRIORITY"] = "4"
		default:
			e.fields["PRIORITY"] = "6"
		}
		e.fields["MESSAGE"] = line
		return e
	}
	if kv := reLogfmt.FindAllStringSubmatch(line, -1); len(kv) >= 3 && strings.Count(line, "=") >= 3 {
		for _, m := range kv {
			v := m[2]
			if strings.HasPrefix(v, `"`) {
				if u, err := strconv.Unquote(v); err == nil {
					v = u
				}
			}
			p.field(&e, m[1], v)
		}
		if _, ok := e.fields["MESSAGE"]; !ok {
			e.fields["MESSAGE"] = line
		}
		return e
	}
	if m := reISO.FindStringSubmatch(line); m != nil {
		e.ts = parseAnyTime(strings.Replace(m[1], ",", ".", 1), p.year)
		e.fields["MESSAGE"] = m[2]
		e.fields["PRIORITY"] = guessPriority(m[2])
		return e
	}
	e.fields["MESSAGE"] = line
	e.fields["PRIORITY"] = guessPriority(line)
	return e
}

func set(m map[string]string, k, v string) {
	if v != "" && v != "-" {
		m[k] = v
	}
}

func guessPriority(msg string) string {
	head := msg
	if len(head) > 120 {
		head = head[:120]
	}
	if m := reLevel.FindStringSubmatch(head); m != nil {
		return levelPrio[strings.ToLower(m[1])]
	}
	return "6"
}

// json reads a JSON log line (one object per line).
func (p *lineParser) json(line string, e *logEntry) bool {
	var m map[string]any
	if json.Unmarshal([]byte(line), &m) != nil {
		return false
	}
	var flat func(prefix string, m map[string]any)
	flat = func(prefix string, m map[string]any) {
		for k, v := range m {
			if sub, ok := v.(map[string]any); ok && prefix == "" {
				flat(k+"_", sub)
				continue
			}
			p.field(e, prefix+k, str(v))
		}
	}
	flat("", m)
	if _, ok := e.fields["MESSAGE"]; !ok {
		e.fields["MESSAGE"] = line
	}
	return true
}

// field maps the usual names of structured logs to the journal's.
func (p *lineParser) field(e *logEntry, k, v string) {
	switch strings.ToLower(k) {
	case "time", "ts", "timestamp", "@timestamp", "t", "datetime":
		if e.ts == 0 {
			if e.ts = parseAnyTime(v, p.year); e.ts != 0 {
				return
			}
		}
	case "level", "lvl", "severity", "loglevel", "log.level", "levelname":
		if pr, ok := levelPrio[strings.ToLower(v)]; ok {
			e.fields["PRIORITY"] = pr
			return
		}
	case "msg", "message", "log":
		if _, ok := e.fields["MESSAGE"]; !ok {
			e.fields["MESSAGE"] = v
			return
		}
	case "host", "hostname":
		e.fields["_HOSTNAME"] = v
		return
	case "app", "logger", "service", "component", "name":
		if _, ok := e.fields["SYSLOG_IDENTIFIER"]; !ok {
			e.fields["SYSLOG_IDENTIFIER"] = v
		}
	case "pid":
		e.fields["_PID"] = v
		return
	}
	key := strings.ToUpper(strings.NewReplacer(".", "_", "-", "_", "@", "").Replace(k))
	e.fields[key] = v
}

// parseAnyTime understands RFC 3339, syslog stamps, epoch numbers and the
// usual "2006-01-02 15:04:05" forms, returning usec (0 when unknown).
func parseAnyTime(s string, year int) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		switch {
		case f > 1e17: // nsec
			return int64(f / 1e3)
		case f > 1e14: // usec
			return int64(f)
		case f > 1e11: // msec
			return int64(f * 1e3)
		case f > 1e8:
			return int64(f * 1e6)
		}
		return 0
	}
	for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999Z0700", "2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999 -0700", "2006-01-02 15:04:05.999999999 MST", "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999",
		"2006/01/02 15:04:05.999999999", "02/Jan/2006:15:04:05 -0700"} {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t.UnixMicro()
		}
	}
	if t, err := time.ParseInLocation("Jan _2 15:04:05", s, time.Local); err == nil {
		return t.AddDate(year, 0, 0).UnixMicro()
	}
	return 0
}

// ---- the query engine ----

// fields that are never facets
var noFacet = map[string]bool{"MESSAGE": true, "_SOURCE_REALTIME_TIMESTAMP": true, "_SOURCE_MONOTONIC_TIMESTAMP": true, "_PID": true,
	"_CMDLINE": true, "_CAP_EFFECTIVE": true, "SYSLOG_TIMESTAMP": true, "SYSLOG_RAW": true, "CODE_LINE": true, "_STREAM_ID": true,
	"INVOCATION_ID": true, "_SYSTEMD_INVOCATION_ID": true, "TID": true, "_TID": true, "SYSLOG_PID": true,
	"URL": true, "BYTES": true, "REFERER": true, "USER_AGENT": true, "CLIENT": true, "_AUDIT_SESSION": true, "N_RESTARTS": true}

// facets shown first, in this order
var facetOrder = []string{"PRIORITY", "SYSLOG_IDENTIFIER", "_SYSTEMD_UNIT", "_SYSTEMD_USER_UNIT", "UNIT", "USER_UNIT", "_HOSTNAME",
	"_TRANSPORT", "_COMM", "_EXE", "_UID", "_GID", "SYSLOG_FACILITY", "CONTAINER_NAME", "IMAGE_NAME", "STATUS_CLASS", "STATUS", "METHOD",
	"ERRNO", "_BOOT_ID", "_SYSTEMD_SLICE", "_NAMESPACE", "_RUNTIME_SCOPE"}

const maxFacetValues = 300

func facetRank(f string) int {
	for i, x := range facetOrder {
		if x == f {
			return i
		}
	}
	return len(facetOrder)
}

// ftsMatcher compiles a full-text query: words must all match (AND); a
// word with * is a wildcard pattern; a leading ! negates it. Matching is
// case-insensitive and looks at every field.
type ftsMatcher struct {
	pos, neg []*regexp.Regexp
}

func compileFTS(q string) *ftsMatcher {
	if q == "" {
		return nil
	}
	m := &ftsMatcher{}
	for _, w := range strings.Fields(q) {
		neg := strings.HasPrefix(w, "!")
		w = strings.TrimPrefix(w, "!")
		if w == "" {
			continue
		}
		parts := strings.Split(w, "*")
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		re := regexp.MustCompile("(?i)" + strings.Join(parts, ".*"))
		if neg {
			m.neg = append(m.neg, re)
		} else {
			m.pos = append(m.pos, re)
		}
	}
	return m
}

func (m *ftsMatcher) match(e logEntry) bool {
	if m == nil {
		return true
	}
	any := func(re *regexp.Regexp) bool {
		for _, v := range e.fields {
			if re.MatchString(v) {
				return true
			}
		}
		return false
	}
	for _, re := range m.neg {
		if any(re) {
			return false
		}
	}
	for _, re := range m.pos {
		if !any(re) {
			return false
		}
	}
	return true
}

// runLogs runs a query and builds the explorer's table.
func runLogs(ctx context.Context, q logQuery, read logReader) (*Table, error) {
	fts := compileFTS(q.query)
	filterSet := map[string]map[string]bool{}
	for f, vs := range q.filters {
		s := map[string]bool{}
		for _, v := range vs {
			s[v] = true
		}
		filterSet[f] = s
	}
	if q.histogram == "" {
		q.histogram = "PRIORITY"
	}
	step := histogramStep(q.before - q.after)
	start := q.after / step * step
	nb := int((q.before-start)/step) + 1
	hist := map[string][]int64{}
	counts := map[string]map[string]int{}
	big := map[string]bool{} // fields with too many values to be facets
	info := &LogsInfo{Source: q.source, After: q.after, Before: q.before, Direction: q.direction, Anchor: q.anchor, Filters: q.filters}
	var rows []logEntry
	ring := 0 // forward paging keeps the entries closest to the anchor
	scanned := 0
	err := read(ctx, q, func(e logEntry) bool {
		scanned++
		if scanned > MaxLogScan {
			info.Partial = true
			return false
		}
		if q.dataOnly && q.anchor > 0 && e.ts <= q.anchor && (q.tail || q.direction == "forward") {
			return false // a live tail needs only what is newer than the anchor
		}
		info.Items.Evaluated++
		if !fts.match(e) {
			return true
		}
		failed, failedField := 0, ""
		for f, s := range filterSet {
			if !s[valueOf(e, f)] {
				failed++
				failedField = f
				if failed > 1 {
					break
				}
			}
		}
		if !q.dataOnly && failed <= 1 {
			for f, v := range e.fields {
				if noFacet[f] || big[f] || failed == 1 && f != failedField || len(v) > 200 {
					continue
				}
				c := counts[f]
				if c == nil {
					c = map[string]int{}
					counts[f] = c
				}
				if _, ok := c[v]; !ok && len(c) >= maxFacetValues {
					big[f] = true
					delete(counts, f)
					continue
				}
				c[v]++
			}
		}
		if failed > 0 {
			return true
		}
		info.Items.Matched++
		if info.Newest == 0 || e.ts > info.Newest {
			info.Newest = e.ts
		}
		if info.Oldest == 0 || e.ts < info.Oldest {
			info.Oldest = e.ts
		}
		if !q.dataOnly {
			b := int((e.ts/1e6 - start) / step)
			if b >= 0 && b < nb {
				v := valueOf(e, q.histogram)
				if hist[v] == nil {
					hist[v] = make([]int64, nb)
				}
				hist[v][b]++
			}
		}
		switch {
		case q.anchor == 0 || q.tail && e.ts > q.anchor: // the newest entries
			if len(rows) < q.last {
				rows = append(rows, e)
			} else if q.dataOnly {
				return false
			}
		case q.tail:
		case q.direction == "forward": // the entries just after the anchor
			if e.ts > q.anchor {
				if len(rows) < q.last {
					rows = append(rows, e)
				} else {
					rows[ring%q.last] = e
					ring++
				}
			}
		case e.ts < q.anchor: // the entries just before it
			if len(rows) < q.last {
				rows = append(rows, e)
			} else if q.dataOnly {
				return false
			}
		}
		return true
	})
	if err != nil && info.Items.Evaluated == 0 {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].ts > rows[j].ts })
	info.Items.Returned, info.Items.Max = len(rows), q.last
	if !q.dataOnly {
		info.Facets = buildFacets(counts, q.filters)
		info.Histogram = buildHistogram(hist, q.histogram, start, step, nb)
		for _, f := range info.Facets {
			info.Histograms = append(info.Histograms, Option{f.ID, f.Name})
		}
	}
	t := &Table{Title: "Logs", Sort: "timestamp", Desc: true, Logs: info, Rows: [][]any{},
		Columns: []Column{{Key: "timestamp", Label: "Time", Type: "time"}, {Key: "PRIORITY", Label: "Priority", Type: "status"},
			{Key: "SYSLOG_IDENTIFIER", Label: "Source", Type: "string"}, {Key: "_SYSTEMD_UNIT", Label: "Unit", Type: "string"},
			{Key: "_HOSTNAME", Label: "Host", Type: "string"}, {Key: "MESSAGE", Label: "Message", Type: "string", Wide: true},
			{Key: "fields", Label: "Fields", Type: "detail"}}}
	for _, e := range rows {
		src := e.fields["SYSLOG_IDENTIFIER"]
		if src == "" {
			src = e.fields["_COMM"]
		}
		unit := e.fields["_SYSTEMD_UNIT"]
		if unit == "" {
			unit = e.fields["_SYSTEMD_USER_UNIT"]
		}
		msg := e.fields["MESSAGE"]
		if len(msg) > 16384 {
			msg = msg[:16384] + "…"
		}
		t.Rows = append(t.Rows, []any{float64(e.ts) / 1e6, prioName(e.fields["PRIORITY"]), src, unit, e.fields["_HOSTNAME"], msg, e.fields})
	}
	if err != nil {
		t.Info = err.Error()
	}
	return t, nil
}

func valueOf(e logEntry, f string) string { return e.fields[f] }

func histogramStep(span int64) int64 {
	for _, s := range []int64{1, 2, 5, 10, 15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 10800, 21600, 43200, 86400, 172800, 604800} {
		if span/s <= 150 {
			return s
		}
	}
	return 604800
}

func buildFacets(counts map[string]map[string]int, filters map[string][]string) []LogFacet {
	var out []LogFacet
	for f, c := range counts {
		_, filtered := filters[f]
		// a facet is worth showing when it splits the entries into a few groups
		if !filtered && (len(c) < 2 && facetRank(f) == len(facetOrder) || len(c) == 0) {
			continue
		}
		if !filtered && facetRank(f) == len(facetOrder) && len(c) > 50 && allNumeric(c) {
			continue // a measurement (durations, sizes), not a category
		}
		lf := LogFacet{ID: f, Name: facetName(f)}
		for v, n := range c {
			lf.Options = append(lf.Options, FacetOption{ID: v, Name: valueName(f, v), Count: n})
		}
		// filtered values stay listed even when nothing matches them now
		for _, v := range filters[f] {
			if _, ok := c[v]; !ok {
				lf.Options = append(lf.Options, FacetOption{ID: v, Name: valueName(f, v)})
			}
		}
		if f == "PRIORITY" || f == "SYSLOG_FACILITY" {
			sort.Slice(lf.Options, func(i, j int) bool { return atoiOr(lf.Options[i].ID, 99) < atoiOr(lf.Options[j].ID, 99) })
		} else {
			sort.Slice(lf.Options, func(i, j int) bool {
				if lf.Options[i].Count != lf.Options[j].Count {
					return lf.Options[i].Count > lf.Options[j].Count
				}
				return lf.Options[i].Name < lf.Options[j].Name
			})
		}
		out = append(out, lf)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := facetRank(out[i].ID), facetRank(out[j].ID)
		if ri != rj {
			return ri < rj
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > 60 {
		out = out[:60]
	}
	return out
}

func allNumeric(c map[string]int) bool {
	for v := range c {
		if _, err := strconv.ParseFloat(v, 64); err != nil {
			return false
		}
	}
	return true
}

func atoiOr(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

func buildHistogram(hist map[string][]int64, field string, start, step int64, nb int) *Histogram {
	h := &Histogram{Field: field, Name: facetName(field), Step: step}
	type ser struct {
		id    string
		total int64
	}
	var ss []ser
	for v, b := range hist {
		var t int64
		for _, n := range b {
			t += n
		}
		ss = append(ss, ser{v, t})
	}
	if field == "PRIORITY" || field == "SYSLOG_FACILITY" {
		sort.Slice(ss, func(i, j int) bool { return atoiOr(ss[i].id, 99) < atoiOr(ss[j].id, 99) })
	} else {
		sort.Slice(ss, func(i, j int) bool {
			return ss[i].total > ss[j].total || ss[i].total == ss[j].total && ss[i].id < ss[j].id
		})
	}
	// at most 12 series: the rest are summed into "other"
	var other []int64
	if len(ss) > 12 {
		other = make([]int64, nb)
		for _, s := range ss[11:] {
			for i, n := range hist[s.id] {
				other[i] += n
			}
		}
		ss = ss[:11]
	}
	for _, s := range ss {
		h.Series = append(h.Series, Option{s.id, valueName(field, s.id)})
	}
	if other != nil {
		h.Series = append(h.Series, Option{"\x00other", "other"})
	}
	for b := 0; b < nb; b++ {
		row := []int64{start + int64(b)*step}
		for _, s := range ss {
			row = append(row, hist[s.id][b])
		}
		if other != nil {
			row = append(row, other[b])
		}
		h.Buckets = append(h.Buckets, row)
	}
	return h
}

// ---- display names ----

var facetNames = map[string]string{"PRIORITY": "Priority", "SYSLOG_IDENTIFIER": "Syslog identifier", "_SYSTEMD_UNIT": "Unit",
	"_SYSTEMD_USER_UNIT": "User unit", "UNIT": "Unit acted on", "USER_UNIT": "User unit acted on", "_HOSTNAME": "Host",
	"_TRANSPORT": "Transport", "_COMM": "Command", "_EXE": "Executable", "_UID": "User", "_GID": "Group", "SYSLOG_FACILITY": "Facility",
	"CONTAINER_NAME": "Container", "IMAGE_NAME": "Image", "STATUS_CLASS": "Status class", "STATUS": "HTTP status", "METHOD": "Method",
	"ERRNO": "Error number", "_BOOT_ID": "Boot", "_SYSTEMD_SLICE": "Slice", "_NAMESPACE": "Namespace", "_RUNTIME_SCOPE": "Scope",
	"_AUDIT_LOGINUID": "Login user", "_SYSTEMD_OWNER_UID": "Owner user", "OBJECT_UID": "Object user"}

func facetName(f string) string {
	if n := facetNames[f]; n != "" {
		return n
	}
	return f
}

var facilityNames = []string{"kern", "user", "mail", "daemon", "auth", "syslog", "lpr", "news", "uucp", "cron", "authpriv", "ftp",
	"ntp", "security", "console", "solaris-cron", "local0", "local1", "local2", "local3", "local4", "local5", "local6", "local7"}

func prioName(v string) string {
	if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < len(prioNames) {
		return prioNames[n]
	}
	if v == "" {
		return "info"
	}
	return v
}

func valueName(field, v string) string {
	if v == "" {
		return "[unset]"
	}
	switch field {
	case "PRIORITY":
		return prioName(v)
	case "SYSLOG_FACILITY":
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < len(facilityNames) {
			return facilityNames[n]
		}
	case "_UID", "_AUDIT_LOGINUID", "_SYSTEMD_OWNER_UID", "OBJECT_UID":
		if u := userName(v); u != "" {
			return u + " (" + v + ")"
		}
	case "_GID":
		if g := groupName(v); g != "" {
			return g + " (" + v + ")"
		}
	case "_BOOT_ID":
		if len(v) > 12 {
			return v[:12]
		}
	}
	return v
}

var (
	idNamesOnce        sync.Once
	uidNames, gidNames map[string]string
)

func loadIDNames() {
	read := func(p string) map[string]string {
		m := map[string]string{}
		b, _ := os.ReadFile(p)
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Split(l, ":")
			if len(f) > 2 {
				m[f[2]] = f[0]
			}
		}
		return m
	}
	uidNames, gidNames = read("/etc/passwd"), read("/etc/group")
}

func userName(id string) string  { idNamesOnce.Do(loadIDNames); return uidNames[id] }
func groupName(id string) string { idNamesOnce.Do(loadIDNames); return gidNames[id] }

// logs is the built-in log explorer function.
func logs(args map[string]string) (*Table, error) {
	q := parseLogQuery(args, time.Now())
	sources := logSources()
	if len(sources) == 0 {
		return nil, fmt.Errorf("no systemd journal or log file is available on this node")
	}
	if q.source == "" {
		q.source = sources[0].ID
	}
	read, err := readerFor(q.source)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	t, err := runLogs(ctx, q, read)
	if err != nil {
		return nil, err
	}
	t.Logs.Sources = sources
	return t, nil
}
