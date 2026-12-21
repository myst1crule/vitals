package functions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"vitals/internal/collectors"
)

// The sources of the log explorer: the systemd journal, the text logs the
// node keeps (found by looking, since every system puts them somewhere
// else), and the logs of its containers, read through the Docker API.

// HostRoot is where the host's files are seen from Vitals: "" when it runs
// on the host, "/host" in a container that has the host's /var/log mounted
// at /host/var/log. Log files are shown under their host paths.
var HostRoot string

// errPartial tells runLogs that a reader left out entries of the range.
var errPartial = errors.New("some entries of the range were left out")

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
		out = append(out, Option{"file:" + f.path, filepath.Base(f.path) + " — " + filepath.Dir(f.path)})
	}
	cs := containers()
	if len(cs) > 1 {
		out = append(out, Option{"docker", fmt.Sprintf("All containers (%d)", len(cs))})
	}
	for _, c := range cs {
		label := c.Name + " — container"
		if c.State != "" && c.State != "running" {
			label += " (" + c.State + ")"
		}
		out = append(out, Option{"docker:" + c.Name, label})
	}
	return out
}

// containers lists the containers whose logs can be read; tests replace it.
var containers = collectors.Containers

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
			if l.path == f {
				return fileReader(l.real), nil
			}
		}
		return nil, fmt.Errorf("%s is not a log file this node offers", f)
	}
	if src == "docker" || strings.HasPrefix(src, "docker:") {
		name, one := strings.CutPrefix(src, "docker:")
		var pick []collectors.Container
		for _, c := range containers() {
			if !one || c.Name == name {
				pick = append(pick, c)
			}
		}
		if len(pick) == 0 {
			if one {
				return nil, fmt.Errorf("there is no container %q on this node", name)
			}
			return nil, fmt.Errorf("no containers on this node")
		}
		return containerReader(pick), nil
	}
	return nil, fmt.Errorf("unknown log source %q", src)
}

// ---- log files ----

type logFile struct {
	path string // as the host names it: shown, and the source's id
	real string // where Vitals reads it
}

// well-known logs come first in the list, in this order
var logRank = []string{"/var/log/syslog", "/var/log/messages", "/var/log/kern.log", "/var/log/auth.log", "/var/log/secure",
	"/var/log/daemon.log", "/var/log/user.log", "/var/log/cron", "/var/log/cron.log", "/var/log/maillog", "/var/log/mail.log",
	"/var/log/dmesg", "/var/log/boot.log", "/var/log/audit/audit.log"}

const maxLogFiles = 300

var (
	// rotated or compressed copies (the reader takes the ".1" copy itself)
	reRotatedLog = regexp.MustCompile(`(?i)(\.\d+|[-_.]\d{8}(\d{2,6})?|[-_.]\d{4}-\d\d-\d\d([-_T]\d\d[-:]?\d\d([-:]?\d\d)?)?)(\.(gz|xz|bz2|zst|lz4|z|zip))?$`)
	// files that are not text logs
	reNotLog   = regexp.MustCompile(`(?i)\.(gz|xz|bz2|zst|lz4|z|zip|tar|tgz|7z|old|bak|swp|pid|lock|sock|db|db-wal|db-shm|sqlite\d?|journal~?|bin|dat|idx|pos)$`)
	binaryLogs = map[string]bool{"wtmp": true, "btmp": true, "lastlog": true, "faillog": true, "utmp": true, "tallylog": true}
)

var files struct {
	sync.Mutex
	key  string
	at   time.Time
	list []logFile
}

// logFileList finds the text logs: every current log under /var/log (the
// host's, in a container) and the files, directories and globs in LogFiles.
// The result is kept for 30 seconds.
func logFileList() []logFile {
	key := HostRoot + "\x00" + strings.Join(LogFiles, "\x00")
	files.Lock()
	defer files.Unlock()
	if files.key == key && time.Since(files.at) < 30*time.Second {
		return files.list
	}
	seen := map[string]bool{}
	var out []logFile
	add := func(real string) {
		if len(out) >= maxLogFiles || seen[real] {
			return
		}
		seen[real] = true
		if !isTextLog(real) {
			return
		}
		show := real
		if HostRoot != "" && strings.HasPrefix(real, HostRoot+"/") {
			show = strings.TrimPrefix(real, HostRoot)
		}
		out = append(out, logFile{path: show, real: real})
	}
	scanLogDir(filepath.Join(HostRoot, "/var/log"), 3, add)
	for _, p := range LogFiles {
		for _, real := range resolveLogPath(p) {
			if st, err := os.Stat(real); err == nil && st.IsDir() {
				scanLogDir(real, 3, add)
			} else {
				add(real)
			}
		}
	}
	rank := func(p string) int {
		for i, r := range logRank {
			if r == p {
				return i
			}
		}
		return len(logRank)
	}
	// the well-known logs, then the rest of /var/log, then the configured ones
	varlog := func(p string) bool { return strings.HasPrefix(p, "/var/log/") }
	sort.SliceStable(out, func(i, j int) bool {
		a, b := rank(out[i].path), rank(out[j].path)
		if a != b {
			return a < b
		}
		if va, vb := varlog(out[i].path), varlog(out[j].path); va != vb {
			return va
		}
		return out[i].path < out[j].path
	})
	files.key, files.at, files.list = key, time.Now(), out
	return out
}

// resolveLogPath expands a configured path or glob. A path that is not
// there as given is looked for under HostRoot too, so the host's paths can
// be configured in a container.
func resolveLogPath(p string) []string {
	try := func(p string) []string {
		if strings.ContainsAny(p, "*?[") {
			m, _ := filepath.Glob(p)
			return m
		}
		if _, err := os.Stat(p); err == nil {
			return []string{p}
		}
		return nil
	}
	if m := try(p); len(m) > 0 || HostRoot == "" || !filepath.IsAbs(p) {
		return m
	}
	return try(filepath.Join(HostRoot, p))
}

// scanLogDir calls add with the current log files under dir, depth levels
// down. It doesn't follow links to directories, and skips the journal's.
func scanLogDir(dir string, depth int, add func(string)) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		name := e.Name()
		p := filepath.Join(dir, name)
		switch {
		case e.IsDir():
			if depth > 1 && name != "journal" && !strings.HasPrefix(name, ".") {
				scanLogDir(p, depth-1, add)
			}
		case binaryLogs[name] || reNotLog.MatchString(name) || reRotatedLog.MatchString(name) || strings.HasPrefix(name, "."):
		default:
			add(p)
		}
	}
}

// isTextLog says whether a path is a non-empty regular file whose last
// bytes are text.
func isTextLog(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return false
	}
	n := min(st.Size(), 4096)
	b := make([]byte, n)
	if _, err := f.ReadAt(b, st.Size()-n); err != nil && err != io.EOF {
		return false
	}
	return bytes.IndexByte(b, 0) < 0
}

// ---- container logs ----

// containerLogCap is the most lines one query reads from containers; with
// several containers each gets its share (at least 2000 lines).
var containerLogCap = 50000

// containerLogs reads a container's log lines; tests replace it.
var containerLogs = collectors.ContainerLogs

// containerReader reads the logs of containers through the Docker API,
// newest first, as the other readers do.
func containerReader(cs []collectors.Container) logReader {
	return func(ctx context.Context, q logQuery, fn func(logEntry) bool) error {
		lower, upper := q.after, q.before
		if q.anchor > 0 { // paging and live tail need only one side of the anchor
			a := q.anchor / 1e6
			if q.tail || q.direction == "forward" {
				lower = max(lower, a)
			} else {
				upper = min(upper, a+1)
			}
		}
		per := containerLogCap
		if len(cs) > 1 {
			per = max(2000, containerLogCap/len(cs))
		}
		// Docker applies tail before since and until: a tail only helps
		// when the range reaches the present, and then it saves reading
		// the whole log from its start.
		recent := upper >= time.Now().Unix()-5
		type line struct {
			collectors.LogLine
			c int
		}
		var (
			mu    sync.Mutex
			all   []line
			cut   bool
			errs  []error
			wg    sync.WaitGroup
			limit = make(chan struct{}, 4)
		)
		for i, c := range cs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				limit <- struct{}{}
				defer func() { <-limit }()
				o := collectors.LogOptions{Since: time.Unix(lower, 0), Until: time.Unix(upper, 999999999)}
				if recent {
					o.Tail = per + 1
				}
				ring := make([]collectors.LogLine, 0, min(per, 4096))
				n := 0
				err := containerLogs(ctx, c.ID, o, func(l collectors.LogLine) bool {
					if len(ring) < per {
						ring = append(ring, l)
					} else {
						ring[n%per] = l
					}
					n++
					return true
				})
				mu.Lock()
				defer mu.Unlock()
				if err != nil && ctx.Err() == nil {
					errs = append(errs, fmt.Errorf("%s: %w", c.Name, err))
				}
				if n > per {
					cut = true
				}
				for _, l := range ring {
					all = append(all, line{l, i})
				}
			}()
		}
		wg.Wait()
		if len(all) == 0 && len(errs) > 0 {
			return errs[0]
		}
		sort.SliceStable(all, func(i, j int) bool { return all[i].Time.After(all[j].Time) })
		p := newLineParser(time.Now())
		for _, l := range all {
			if !fn(containerEntry(p, cs[l.c], l.LogLine)) {
				return nil
			}
		}
		if cut {
			errs = append([]error{errPartial}, errs...)
		}
		return errors.Join(errs...)
	}
}

// containerEntry makes a log entry of a container's line, with the fields
// Docker's journald driver gives (CONTAINER_NAME, CONTAINER_ID,
// IMAGE_NAME). The line's own level, if it names one, is its priority;
// otherwise stdout is info and stderr notice.
func containerEntry(p *lineParser, c collectors.Container, l collectors.LogLine) logEntry {
	e := p.parse(l.Text)
	if !l.Time.IsZero() {
		e.ts = l.Time.UnixMicro()
	}
	head := l.Text
	if len(head) > 120 {
		head = head[:120]
	}
	if l.Stderr && e.fields["PRIORITY"] == "6" && !reLevel.MatchString(head) {
		e.fields["PRIORITY"] = "5"
	}
	e.fields["CONTAINER_NAME"] = c.Name
	e.fields["CONTAINER_ID"] = c.ID[:min(12, len(c.ID))]
	set(e.fields, "IMAGE_NAME", c.Image)
	e.fields["STREAM"] = "stdout"
	if l.Stderr {
		e.fields["STREAM"] = "stderr"
	}
	if _, ok := e.fields["SYSLOG_IDENTIFIER"]; !ok {
		e.fields["SYSLOG_IDENTIFIER"] = c.Name
	}
	return e
}
