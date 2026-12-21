package functions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"vitals/internal/collectors"
)

func TestLogFileDiscovery(t *testing.T) {
	root := t.TempDir() // the host's files, as a container sees them
	write := func(p, s string) {
		full := filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	line := time.Now().Format(time.RFC3339) + " nas kernel: md0: resync done\n"
	write("var/log/messages", line)
	write("var/log/syslog", line)
	write("var/log/messages-20251201", line) // rotated (dateext)
	write("var/log/kern.log.1", line)        // rotated (the reader takes it itself)
	write("var/log/old.log.2.gz", line)      // compressed
	write("var/log/wtmp", "binary")          // a login record
	write("var/log/bin.log", "a\x00b\x00c")  // binary contents
	write("var/log/empty.log", "")           // nothing to read
	write("var/log/journal/abc/system.journal", line)
	write("var/log/samba/log.smbd", line) // no .log suffix, still a log
	write("var/log/nginx/access.log", line)
	write("var/log/app/app-2025-12-21.log", line) // a daily log, named by date
	write("var/log/Xorg.0.log", line)
	write("var/log/a/b/c/too-deep.log", line)
	write("volume1/apps/frigate/frigate.log", line) // configured by its host path
	write("volume1/apps/other/x.log", line)         // a configured directory

	oldRoot, oldFiles := HostRoot, LogFiles
	t.Cleanup(func() { HostRoot, LogFiles = oldRoot, oldFiles })
	HostRoot = root
	LogFiles = []string{"/volume1/apps/frigate/*.log", "/volume1/apps/other", "/nowhere/*.log"}

	var got []string
	for _, f := range logFileList() {
		got = append(got, f.path)
		if f.real != filepath.Join(root, f.path) {
			t.Errorf("%s is read from %s", f.path, f.real)
		}
	}
	want := []string{"/var/log/syslog", "/var/log/messages", "/var/log/Xorg.0.log", "/var/log/app/app-2025-12-21.log",
		"/var/log/nginx/access.log", "/var/log/samba/log.smbd", "/volume1/apps/frigate/frigate.log", "/volume1/apps/other/x.log"}
	if !slices.Equal(got, want) {
		t.Fatalf("found\n%v\nwant\n%v", got, want)
	}
	// a found file is a source, and reads
	tab, err := Run("logs", map[string]string{"source": "file:/var/log/messages", "after": "-3600"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tab.Rows) != 1 || tab.Rows[0][5] != "md0: resync done" || tab.Rows[0][2] != "kernel" {
		t.Fatalf("rows %v", tab.Rows)
	}
	// files outside the list stay unreadable, also through the host root
	for _, src := range []string{"file:/var/log/wtmp", "file:" + filepath.Join(root, "var/log/messages"), "file:/etc/shadow"} {
		if _, err := readerFor(src); err == nil {
			t.Errorf("%s is readable", src)
		}
	}
}

// fakeDocker serves container logs the way Docker does: the last Tail
// lines first, then Since and Until.
type fakeDocker struct {
	lines map[string][]collectors.LogLine // by container ID, oldest first
	asked []collectors.LogOptions
}

func (d *fakeDocker) install(t *testing.T, cs []collectors.Container) {
	oldC, oldL, oldCap := containers, containerLogs, containerLogCap
	t.Cleanup(func() { containers, containerLogs, containerLogCap = oldC, oldL, oldCap })
	containers = func() []collectors.Container { return cs }
	containerLogs = func(ctx context.Context, id string, o collectors.LogOptions, fn func(collectors.LogLine) bool) error {
		d.asked = append(d.asked, o)
		ls := d.lines[id]
		if ls == nil {
			return fmt.Errorf("configured logging driver does not support reading")
		}
		if o.Tail > 0 && len(ls) > o.Tail {
			ls = ls[len(ls)-o.Tail:]
		}
		for _, l := range ls {
			if l.Time.Before(o.Since) {
				continue
			}
			if l.Time.After(o.Until) {
				break
			}
			if !fn(l) {
				break
			}
		}
		return nil
	}
}

func TestContainerLogs(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	at := func(sec int) time.Time { return now.Add(time.Duration(sec) * time.Second) }
	cs := []collectors.Container{
		{ID: "aaaaaaaaaaaa1111", Name: "frigate", Image: "ghcr.io/blakeblackshear/frigate:stable", State: "running"},
		{ID: "bbbbbbbbbbbb2222", Name: "web", Image: "nginx", State: "running"},
		{ID: "cccccccccccc3333", Name: "nolog", Image: "x", State: "exited"},
	}
	d := &fakeDocker{lines: map[string][]collectors.LogLine{
		"aaaaaaaaaaaa1111": {
			{Time: at(-50), Stderr: true, Text: "2025-12-21 09:00:00.123456789  [INFO]    frigate.app : Starting Frigate"},
			{Time: at(-40), Stderr: true, Text: "Traceback (most recent call last):"},
			{Time: at(-30), Stderr: true, Text: "2025-12-21 09:00:20.0  [ERROR]   frigate.video : camera1: ffmpeg exited"},
		},
		"bbbbbbbbbbbb2222": {
			{Time: at(-45), Text: `{"level":"warn","msg":"slow upstream","ms":1200}`},
			{Time: at(-38), Stderr: true, Text: "worker 3 started"},
			{Time: at(-35), Text: "plain stdout line"},
		},
	}}
	d.install(t, cs)

	tab, err := Run("logs", map[string]string{"source": "docker", "after": "-3600"})
	if err != nil {
		t.Fatal(err)
	}
	var msgs, srcs []string
	for _, r := range tab.Rows {
		msgs = append(msgs, r[5].(string))
		srcs = append(srcs, r[2].(string))
	}
	wantMsgs := []string{"[ERROR]   frigate.video : camera1: ffmpeg exited", "plain stdout line", "worker 3 started",
		"Traceback (most recent call last):", "slow upstream", "[INFO]    frigate.app : Starting Frigate"}
	if !slices.Equal(msgs, wantMsgs) || !slices.Equal(srcs, []string{"frigate", "web", "web", "frigate", "web", "frigate"}) {
		t.Fatalf("rows newest first:\n%q\n%q", msgs, srcs)
	}
	if ts := tab.Rows[0][0].(float64); int64(ts) != at(-30).Unix() {
		t.Fatalf("time %v, want Docker's %v", ts, at(-30).Unix())
	}
	// the line's own level wins (a traceback is an error); stderr without
	// one is notice, stdout info
	if p := facet(tab.Logs, "PRIORITY"); p["3"] != 2 || p["4"] != 1 || p["5"] != 1 || p["6"] != 2 {
		t.Fatalf("priorities %v", p)
	}
	if c := facet(tab.Logs, "CONTAINER_NAME"); c["frigate"] != 3 || c["web"] != 3 {
		t.Fatalf("containers %v", c)
	}
	if s := facet(tab.Logs, "STREAM"); s["stderr"] != 4 || s["stdout"] != 2 {
		t.Fatalf("streams %v", s)
	}
	// a container whose driver keeps no logs doesn't hide the others
	if !strings.Contains(tab.Info, "nolog") || strings.Contains(tab.Info, "left out") {
		t.Fatalf("info %q", tab.Info)
	}
	// a range reaching now asks Docker for a tail
	if d.asked[0].Tail == 0 {
		t.Fatalf("no tail for a recent range: %+v", d.asked[0])
	}

	// one container
	tab, err = Run("logs", map[string]string{"source": "docker:web", "after": "-3600"})
	if err != nil || len(tab.Rows) != 3 || tab.Rows[0][5] != "plain stdout line" {
		t.Fatalf("%v %v", err, tab.Rows)
	}
	if _, err := Run("logs", map[string]string{"source": "docker:nosuch"}); err == nil {
		t.Fatal("an unknown container was readable")
	}
	// the sources list them
	var ids []string
	for _, s := range logSources() {
		ids = append(ids, s.ID)
	}
	for _, id := range []string{"docker", "docker:frigate", "docker:web", "docker:nolog"} {
		if !slices.Contains(ids, id) {
			t.Fatalf("source %s missing from %v", id, ids)
		}
	}
}

func TestContainerLogsLimits(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	var ls []collectors.LogLine
	for i := 0; i < 40; i++ {
		ls = append(ls, collectors.LogLine{Time: now.Add(time.Duration(i-40) * time.Minute), Text: fmt.Sprintf("line %d", i)})
	}
	c := collectors.Container{ID: "dddddddddddd4444", Name: "chatty", State: "running"}
	d := &fakeDocker{lines: map[string][]collectors.LogLine{c.ID: ls}}
	d.install(t, []collectors.Container{c})
	containerLogCap = 10

	// more lines than the cap: the newest are kept, and the result says it is partial
	tab, err := Run("logs", map[string]string{"source": "docker:chatty", "after": "-7200", "last": "100"})
	if err != nil {
		t.Fatal(err)
	}
	if !tab.Logs.Partial || len(tab.Rows) != 10 || tab.Rows[0][5] != "line 39" || tab.Rows[9][5] != "line 30" {
		t.Fatalf("partial %v rows %d first %v last %v", tab.Logs.Partial, len(tab.Rows), tab.Rows[0][5], tab.Rows[len(tab.Rows)-1][5])
	}
	// an older range can't use a tail (Docker applies it first): the whole
	// range is read and its newest lines kept
	d.asked = nil
	before := now.Add(-20 * time.Minute).Unix()
	tab, err = Run("logs", map[string]string{"source": "docker:chatty", "after": fmt.Sprint(before - 3600), "before": fmt.Sprint(before)})
	if err != nil {
		t.Fatal(err)
	}
	if d.asked[0].Tail != 0 || tab.Rows[0][5] != "line 20" || len(tab.Rows) != 10 {
		t.Fatalf("tail %d first %v rows %d", d.asked[0].Tail, tab.Rows[0][5], len(tab.Rows))
	}
	// paging back from an anchor asks only for what is older
	d.asked = nil
	anchor := now.Add(-25 * time.Minute)
	tab, err = Run("logs", map[string]string{"source": "docker:chatty", "after": "-7200", "anchor": fmt.Sprint(anchor.UnixMicro()), "last": "3"})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.asked[0].Until.Unix(); got != anchor.Unix()+1 {
		t.Fatalf("until %v, want %v", got, anchor.Unix()+1)
	}
	if len(tab.Rows) != 3 || tab.Rows[0][5] != "line 14" {
		t.Fatalf("rows %v", tab.Rows)
	}
	// a live tail asks only for what is newer than the anchor
	d.asked = nil
	anchor = now.Add(-3 * time.Minute)
	if _, err := Run("logs", map[string]string{"source": "docker:chatty", "after": "-7200", "anchor": fmt.Sprint(anchor.UnixMicro()), "tail": "true", "data_only": "true"}); err != nil {
		t.Fatal(err)
	}
	if got := d.asked[0].Since.Unix(); got != anchor.Unix() {
		t.Fatalf("since %v, want %v", got, anchor.Unix())
	}
}
