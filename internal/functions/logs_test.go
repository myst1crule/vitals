package functions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeJournal replaces journalctl with entries made here (newest first).
func fakeJournal(t *testing.T, entries []map[string]any) {
	old := journalCmd
	t.Cleanup(func() { journalCmd = old })
	journalCmd = func(ctx context.Context, args []string) (io.ReadCloser, func() error, error) {
		var b strings.Builder
		for _, e := range entries {
			j, _ := json.Marshal(e)
			b.Write(j)
			b.WriteByte('\n')
		}
		return io.NopCloser(strings.NewReader(b.String())), func() error { return nil }, nil
	}
}

func jentry(ts int64, prio, ident, unit, msg string) map[string]any {
	return map[string]any{"__REALTIME_TIMESTAMP": fmt.Sprint(ts * 1e6), "__CURSOR": "c", "PRIORITY": prio, "SYSLOG_IDENTIFIER": ident,
		"_SYSTEMD_UNIT": unit, "_HOSTNAME": "web1", "MESSAGE": msg, "_TRANSPORT": "journal"}
}

func facet(info *LogsInfo, id string) map[string]int {
	for _, f := range info.Facets {
		if f.ID == id {
			m := map[string]int{}
			for _, o := range f.Options {
				m[o.ID] = o.Count
			}
			return m
		}
	}
	return nil
}

func TestLogExplorerJournal(t *testing.T) {
	now := int64(1_700_000_000)
	var es []map[string]any
	// 60 entries, one every 10 s, newest first: nginx errors, sshd warnings, cron info
	for i := 0; i < 60; i++ {
		ts := now - int64(i)*10
		switch i % 3 {
		case 0:
			es = append(es, jentry(ts, "3", "nginx", "nginx.service", fmt.Sprintf("upstream timed out #%d", i)))
		case 1:
			es = append(es, jentry(ts, "4", "sshd", "ssh.service", fmt.Sprintf("Failed password for root #%d", i)))
		default:
			es = append(es, jentry(ts, "6", "CRON", "cron.service", fmt.Sprintf("session opened #%d", i)))
		}
	}
	fakeJournal(t, es)
	run := func(args map[string]string) *Table {
		t.Helper()
		args["after"], args["before"] = fmt.Sprint(now-600), fmt.Sprint(now)
		q := parseLogQuery(args, time.Unix(now, 0))
		tab, err := runLogs(context.Background(), q, journalReader(nil))
		if err != nil {
			t.Fatal(err)
		}
		return tab
	}

	tab := run(map[string]string{"last": "10"})
	if len(tab.Rows) != 10 || tab.Logs.Items.Matched != 60 || tab.Logs.Items.Evaluated != 60 {
		t.Fatalf("rows %d matched %d evaluated %d", len(tab.Rows), tab.Logs.Items.Matched, tab.Logs.Items.Evaluated)
	}
	if tab.Rows[0][0].(float64) != float64(now) || tab.Rows[0][1] != "err" || tab.Rows[0][2] != "nginx" {
		t.Fatalf("first row %v", tab.Rows[0][:6])
	}
	if p := facet(tab.Logs, "PRIORITY"); p["3"] != 20 || p["4"] != 20 || p["6"] != 20 {
		t.Fatalf("priority facet %v", p)
	}
	// _TRANSPORT has one value and is a known facet: it is listed
	if facet(tab.Logs, "_TRANSPORT") == nil {
		t.Fatal("transport facet missing")
	}
	if facet(tab.Logs, "MESSAGE") != nil {
		t.Fatal("MESSAGE must not be a facet")
	}
	h := tab.Logs.Histogram
	if h == nil || h.Field != "PRIORITY" || len(h.Series) != 3 || h.Series[0].Name != "err" {
		t.Fatalf("histogram %+v", h)
	}
	var total int64
	for _, b := range h.Buckets {
		for _, n := range b[1:] {
			total += n
		}
	}
	if total != 60 {
		t.Fatalf("histogram total %d", total)
	}

	// filtering: the filtered facet keeps the counts of its other values
	tab = run(map[string]string{"PRIORITY": "3,4"})
	if tab.Logs.Items.Matched != 40 {
		t.Fatalf("matched %d", tab.Logs.Items.Matched)
	}
	if p := facet(tab.Logs, "PRIORITY"); p["6"] != 20 || p["3"] != 20 {
		t.Fatalf("own-filter counts %v", p)
	}
	if u := facet(tab.Logs, "SYSLOG_IDENTIFIER"); u["CRON"] != 0 || u["nginx"] != 20 {
		t.Fatalf("other facets must follow the filter: %v", u)
	}

	// full-text search with a wildcard and a negation
	tab = run(map[string]string{"query": "fail*root !#1"})
	if tab.Logs.Items.Matched != 15 { // the 20 sshd lines, but not #1, #10, #13, #16, #19
		t.Fatalf("fts matched %d", tab.Logs.Items.Matched)
	}

	// paging backwards from the oldest returned row
	tab = run(map[string]string{"last": "25"})
	anchor := int64(tab.Rows[24][0].(float64) * 1e6)
	tab2 := run(map[string]string{"last": "25", "anchor": fmt.Sprint(anchor)})
	if len(tab2.Rows) != 25 || int64(tab2.Rows[0][0].(float64)*1e6) >= anchor {
		t.Fatalf("page 2 %d rows, first %v (anchor %d)", len(tab2.Rows), tab2.Rows[0][0], anchor)
	}
	// forward from an old anchor returns the entries just after it
	old := (now - 300) * 1e6
	tab3 := run(map[string]string{"last": "5", "anchor": fmt.Sprint(old), "direction": "forward"})
	if len(tab3.Rows) != 5 || tab3.Rows[4][0].(float64) != float64(now-290) || tab3.Rows[0][0].(float64) != float64(now-250) {
		t.Fatalf("forward page %v .. %v", tab3.Rows[0][0], tab3.Rows[len(tab3.Rows)-1][0])
	}
	// a live tail returns only what is newer than the anchor, without facets
	tab4 := run(map[string]string{"anchor": fmt.Sprint((now - 25) * 1e6), "tail": "true", "data_only": "true"})
	if len(tab4.Rows) != 3 || tab4.Logs.Facets != nil {
		t.Fatalf("tail %d rows, facets %v", len(tab4.Rows), tab4.Logs.Facets)
	}
	// every field is kept for the details
	if f := tab4.Rows[0][6].(map[string]string); f["_TRANSPORT"] != "journal" || f["__CURSOR"] != "" {
		t.Fatalf("detail fields %v", f)
	}
}

func TestLogLineFormats(t *testing.T) {
	mt := time.Date(2024, 3, 10, 12, 0, 0, 0, time.Local)
	p := newLineParser(mt)
	cases := []struct {
		line  string
		want  map[string]string
		hasTS bool
	}{
		{"Mar 10 11:59:01 web1 sshd[812]: Failed password for invalid user admin", map[string]string{"_HOSTNAME": "web1", "SYSLOG_IDENTIFIER": "sshd", "_PID": "812", "PRIORITY": "4", "MESSAGE": "Failed password for invalid user admin"}, true},
		{"2024-03-10T11:59:01.123456+00:00 db1 postgres[99]: ERROR: deadlock detected", map[string]string{"_HOSTNAME": "db1", "SYSLOG_IDENTIFIER": "postgres", "PRIORITY": "3"}, true},
		{"<34>1 2024-03-10T11:00:00Z host1 su - ID47 - 'su root' failed", map[string]string{"PRIORITY": "2", "SYSLOG_FACILITY": "4", "SYSLOG_IDENTIFIER": "su", "SYSLOG_MSGID": "ID47", "MESSAGE": "'su root' failed"}, true},
		{`10.0.0.5 - bob [10/Mar/2024:11:58:00 +0000] "GET /api/x HTTP/1.1" 502 120 "-" "curl/8"`, map[string]string{"CLIENT": "10.0.0.5", "USER": "bob", "METHOD": "GET", "STATUS": "502", "STATUS_CLASS": "5xx", "PRIORITY": "3", "USER_AGENT": "curl/8"}, true},
		{`{"time":"2024-03-10T11:57:00Z","level":"warn","msg":"cache miss","service":"api","http":{"status":404}}`, map[string]string{"PRIORITY": "4", "MESSAGE": "cache miss", "SYSLOG_IDENTIFIER": "api", "HTTP_STATUS": "404"}, true},
		{`time=2024-03-10T11:56:00Z level=error msg="disk full" component=store`, map[string]string{"PRIORITY": "3", "MESSAGE": "disk full", "SYSLOG_IDENTIFIER": "store"}, true},
		{"2024-03-10 11:55:00,123 WARNING worker stalled", map[string]string{"PRIORITY": "4", "MESSAGE": "WARNING worker stalled"}, true},
		{"    at com.example.Foo(Foo.java:12)", map[string]string{"PRIORITY": "6"}, false},
		// no level named: known failures still stand out
		{"Mar 10 11:54:00 nas kernel: Out of memory: Killed process 4242 (ffmpeg)", map[string]string{"PRIORITY": "3", "SYSLOG_IDENTIFIER": "kernel"}, true},
		{"Mar 10 11:53:00 nas kernel: blk_update_request: I/O error, dev sdb, sector 1234", map[string]string{"PRIORITY": "3"}, true},
		{"Mar 10 11:52:00 nas smbd[90]: connection refused", map[string]string{"PRIORITY": "4"}, true},
		{"Mar 10 11:51:00 nas kernel: md0: resync done", map[string]string{"PRIORITY": "6"}, true},
		{"Mar 10 11:50:00 nas app[9]: failover of node b complete", map[string]string{"PRIORITY": "6"}, true},
	}
	for _, c := range cases {
		e := p.parse(c.line)
		for k, v := range c.want {
			if e.fields[k] != v {
				t.Errorf("%q: %s = %q, want %q", c.line, k, e.fields[k], v)
			}
		}
		if (e.ts != 0) != c.hasTS {
			t.Errorf("%q: ts %d", c.line, e.ts)
		}
	}
	// a December line in a file written in January belongs to last year
	jan := newLineParser(time.Date(2025, 1, 2, 0, 0, 0, 0, time.Local))
	if e := jan.parse("Dec 31 23:00:00 h x: y"); time.UnixMicro(e.ts).Year() != 2024 {
		t.Errorf("year rollover: %v", time.UnixMicro(e.ts))
	}
}

func TestLogFileReader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	base := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	var b strings.Builder
	for i := 0; i < 5000; i++ { // > one 64 KiB chunk
		ts := base.Add(time.Duration(i) * 300 * time.Millisecond)
		lvl := "info"
		if i%100 == 0 {
			lvl = "error"
		}
		fmt.Fprintf(&b, "time=%s level=%s msg=\"request %d done\" route=/r%d\n", ts.Format(time.RFC3339Nano), lvl, i, i%4)
	}
	os.WriteFile(path, []byte(b.String()), 0o644)
	old := LogFiles
	LogFiles = []string{filepath.Join(dir, "*.log")}
	t.Cleanup(func() { LogFiles = old })

	tab, err := Run("logs", map[string]string{"source": "file:" + path, "after": fmt.Sprint(base.Unix()), "before": fmt.Sprint(time.Now().Unix()), "last": "50"})
	if err != nil {
		t.Fatal(err)
	}
	if tab.Logs.Items.Matched != 5000 || len(tab.Rows) != 50 {
		t.Fatalf("matched %d rows %d", tab.Logs.Items.Matched, len(tab.Rows))
	}
	if tab.Rows[0][5] != "request 4999 done" {
		t.Fatalf("newest row %v", tab.Rows[0][5])
	}
	if p := facet(tab.Logs, "PRIORITY"); p["3"] != 50 {
		t.Fatalf("priority %v", p)
	}
	if r := facet(tab.Logs, "ROUTE"); r["/r1"] != 1250 {
		t.Fatalf("route facet %v", r)
	}
	// only listed files can be read
	if _, err := Run("logs", map[string]string{"source": "file:/etc/shadow"}); err == nil {
		t.Fatal("an unlisted file was readable")
	}
	found := false
	for _, s := range logSources() {
		found = found || s.ID == "file:"+path
	}
	if !found {
		t.Fatal("configured file not listed as a source")
	}
}

func TestLogsFromNetdata(t *testing.T) {
	// the shape of a Netdata logs-function response, written for this test
	body := `{"status":200,"type":"table","has_history":true,"help":"journal",
	 "required_params":[{"id":"__logs_sources","name":"Sources","type":"multiselect","options":[{"id":"all","name":"all","defaultSelected":true},{"id":"system","name":"system"}]}],
	 "facets":[{"id":"PRIORITY","name":"PRIORITY","order":1,"options":[{"id":"3","name":"error","count":4},{"id":"6","name":"info","count":10}]}],
	 "histogram":{"id":"PRIORITY","name":"PRIORITY","chart":{"result":{"labels":["time","3","6"],"data":[[1700000000000,[1,0,0],[2,0,0]],[1700000060000,[3,0,0],[8,0,0]]]},"view":{"dimensions":{"ids":["3","6"],"names":["error","info"]}}}},
	 "available_histograms":[{"id":"PRIORITY","name":"PRIORITY"}],
	 "columns":{"timestamp":{"index":0,"type":"timestamp","transform":"datetime_usec"},"rowOptions":{"index":1,"type":"none","visualization":"rowOptions"},
	   "MESSAGE":{"index":2,"name":"MESSAGE","type":"string","visible":true},"PRIORITY":{"index":3,"type":"string","visible":true},"_COMM":{"index":4,"type":"string","visible":false}},
	 "data":[[1700000061000000,{"severity":"critical"},"boom","3","app"]],
	 "items":{"evaluated":14,"matched":14,"returned":1,"max_to_return":200}}`
	tab, err := FromNetdata("systemd-journal", 200, "application/json", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	l := tab.Logs
	if l == nil || len(l.Sources) != 2 || l.Source != "all" || len(tab.Selectors) != 0 {
		t.Fatalf("sources %+v selectors %+v", l, tab.Selectors)
	}
	if facet(l, "PRIORITY")["6"] != 10 || l.Histogram.Step != 60 || l.Histogram.Series[1].Name != "info" || l.Histogram.Buckets[1][2] != 8 {
		t.Fatalf("facets/histogram %+v %+v", l.Facets, l.Histogram)
	}
	if len(tab.Rows) != 1 || tab.Rows[0][0].(float64) != 1700000061 || tab.Rows[0][1] != "err" || tab.Rows[0][2] != "app" || tab.Rows[0][5] != "boom" {
		t.Fatalf("row %v", tab.Rows)
	}
}

func TestFunctionCharts(t *testing.T) {
	body := `{"status":200,"type":"table","columns":{"Name":{"index":0,"type":"string","visible":true},"CPU":{"index":1,"type":"float","visible":true,"units":"%"},
	 "Mem":{"index":2,"type":"integer","visible":false},"Kind":{"index":3,"type":"string","visible":false}},
	 "data":[["a",1.5,10,"x"],["b",2,20,"y"]],
	 "charts":{"cpu":{"name":"CPU","type":"stacked-bar","columns":["CPU"]},"mem":{"name":"Memory","type":"stacked-bar","columns":["Mem","Gone"]},"none":{"name":"N","columns":["Gone"]}},
	 "default_charts":[["cpu","Kind"],["none","Kind"]],"group_by":{"Kind":{"name":"Group by Kind","columns":["Kind"]}}}`
	tab, err := FromNetdata("x", 200, "application/json", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(tab.Charts) != 2 || len(tab.Charts["mem"].Columns) != 1 || len(tab.DefaultCharts) != 1 || len(tab.GroupBy) != 1 || tab.GroupBy[0].Name != "Kind" {
		t.Fatalf("charts %+v default %v group %v", tab.Charts, tab.DefaultCharts, tab.GroupBy)
	}
	hidden := 0
	for _, c := range tab.Columns {
		if c.Type == "hidden" {
			hidden++
		}
	}
	if hidden != 2 || len(tab.Rows[0]) != 4 {
		t.Fatalf("hidden columns %d, row %v", hidden, tab.Rows[0])
	}
	p, _ := Run("mount-points", nil)
	if p == nil || p.Charts["space"].Name == "" || len(p.DefaultCharts) == 0 {
		t.Fatalf("built-in charts %+v", p)
	}
}
