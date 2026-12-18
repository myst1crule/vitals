package functions

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Selector is a parameter a function needs, offered as a list of choices
// (the "required_params" of Netdata functions).
type Selector struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Help     string   `json:"help,omitempty"`
	Multi    bool     `json:"multi,omitempty"`
	Options  []Option `json:"options"`
	Selected string   `json:"selected,omitempty"`
}

// Option is one choice of a Selector.
type Option struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ndColumn struct {
	Index        int     `json:"index"`
	Name         string  `json:"name"`
	Type         string  `json:"type"`
	Visible      *bool   `json:"visible"`
	Dummy        bool    `json:"dummy"`
	Visual       string  `json:"visualization"`
	Units        string  `json:"units"`
	Sort         string  `json:"sort"`
	Filter       string  `json:"filter"`
	FullWidth    bool    `json:"full_width"`
	Wrap         bool    `json:"wrap"`
	Transform    string  `json:"transform"`
	Max          float64 `json:"max"`
	ValueOptions struct {
		Units     string `json:"units"`
		Transform string `json:"transform"`
	} `json:"value_options"`
}

type ndParam struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Help    string `json:"help"`
	Type    string `json:"type"`
	Options []struct {
		ID              string `json:"id"`
		Name            string `json:"name"`
		DefaultSelected bool   `json:"defaultSelected"`
		Disabled        bool   `json:"disabled"`
	} `json:"options"`
}

type ndResponse struct {
	Status         int                 `json:"status"`
	Type           string              `json:"type"`
	HasHistory     bool                `json:"has_history"`
	Help           string              `json:"help"`
	Data           []json.RawMessage   `json:"data"`
	Columns        map[string]ndColumn `json:"columns"`
	DefaultSort    string              `json:"default_sort_column"`
	RequiredParams []ndParam           `json:"required_params"`
	ErrorMessage   string              `json:"error_message"`
	ErrorMessage2  string              `json:"errorMessage"`
	Message        string              `json:"message"`
	Charts         map[string]FnChart  `json:"charts"`
	DefaultCharts  [][]string          `json:"default_charts"`
	GroupBy        map[string]struct {
		Name    string   `json:"name"`
		Columns []string `json:"columns"`
	} `json:"group_by"`
	// log explorers (Netdata's facets API)
	Facets []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Order   int    `json:"order"`
		Options []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Count int    `json:"count"`
		} `json:"options"`
	} `json:"facets"`
	Histogram *struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Chart struct {
			Result struct {
				Labels []string            `json:"labels"`
				Data   [][]json.RawMessage `json:"data"`
			} `json:"result"`
			View struct {
				Dimensions struct {
					IDs   []string `json:"ids"`
					Names []string `json:"names"`
				} `json:"dimensions"`
			} `json:"view"`
		} `json:"chart"`
	} `json:"histogram"`
	AvailableHistograms []Option `json:"available_histograms"`
	Items               struct {
		Evaluated   int `json:"evaluated"`
		Matched     int `json:"matched"`
		Returned    int `json:"returned"`
		MaxToReturn int `json:"max_to_return"`
	} `json:"items"`
}

// RequiredSelectors extracts the parameters a Netdata function response asks for.
func RequiredSelectors(body []byte) []Selector {
	var r ndResponse
	if json.Unmarshal(body, &r) != nil {
		return nil
	}
	return selectors(r.RequiredParams)
}

// DefaultArgs returns the default choice of every selector.
func DefaultArgs(sel []Selector) map[string]string {
	out := map[string]string{}
	for _, s := range sel {
		if s.Selected != "" {
			out[s.ID] = s.Selected
		} else if len(s.Options) > 0 {
			out[s.ID] = s.Options[0].ID
		}
	}
	return out
}

func selectors(ps []ndParam) []Selector {
	var out []Selector
	for _, p := range ps {
		if p.ID == "" || p.Type != "" && p.Type != "select" && p.Type != "multiselect" {
			continue
		}
		s := Selector{ID: p.ID, Name: p.Name, Help: p.Help, Multi: p.Type == "multiselect"}
		if s.Name == "" {
			s.Name = p.ID
		}
		for _, o := range p.Options {
			if o.Disabled {
				continue
			}
			n := o.Name
			if n == "" {
				n = o.ID
			}
			s.Options = append(s.Options, Option{ID: o.ID, Name: n})
			if o.DefaultSelected && s.Selected == "" {
				s.Selected = o.ID
			}
		}
		out = append(out, s)
	}
	return out
}

// FromNetdata converts the JSON response of a Netdata-protocol function into
// a Table. Tables (including log explorers) keep their visible columns;
// other response types are shown as their JSON document.
func FromNetdata(name string, code int, contentType string, body []byte) (*Table, error) {
	if !strings.Contains(contentType, "json") && contentType != "" {
		t := &Table{Name: name, Title: name, Columns: []Column{{"text", "Output", "string", "", true}}}
		for _, l := range strings.Split(strings.TrimRight(string(body), "\n"), "\n") {
			t.Rows = append(t.Rows, []any{l})
		}
		if code >= 400 {
			return nil, fmt.Errorf("%s", strings.TrimSpace(string(body)))
		}
		return t, nil
	}
	var r ndResponse
	if err := json.Unmarshal(body, &r); err != nil {
		if code >= 400 {
			return nil, fmt.Errorf("the function failed with HTTP %d", code)
		}
		return nil, fmt.Errorf("the function returned invalid JSON: %v", err)
	}
	if r.Status == 0 {
		r.Status = code
	}
	if r.Status >= 400 || code >= 400 {
		msg := firstNonEmpty(r.ErrorMessage, r.ErrorMessage2, r.Message)
		if msg == "" {
			msg = fmt.Sprintf("the function failed with HTTP %d", max(r.Status, code))
		}
		return nil, fmt.Errorf("%s", msg)
	}
	t := &Table{Name: name, Title: name, Info: r.Help, Selectors: selectors(r.RequiredParams)}
	if len(r.Columns) == 0 {
		// not a table (e.g. a flame graph or topology): show the document
		pretty, _ := json.MarshalIndent(json.RawMessage(body), "", "  ")
		t.Info = strings.TrimSpace(r.Help + " This function returns a \"" + r.Type + "\" view; Vitals shows its raw data.")
		t.Columns = []Column{{"json", "Response", "string", "", true}}
		for _, l := range strings.Split(string(pretty), "\n") {
			t.Rows = append(t.Rows, []any{l})
		}
		return t, nil
	}
	if r.HasHistory && (len(r.Facets) > 0 || r.Histogram != nil) {
		return logsFromNetdata(t, &r), nil
	}
	needed := map[string]bool{}
	for _, c := range r.Charts {
		for _, k := range c.Columns {
			needed[k] = true
		}
	}
	for _, g := range r.GroupBy {
		if len(g.Columns) > 0 {
			needed[g.Columns[0]] = true
		}
	}
	type col struct {
		key    string
		c      ndColumn
		hidden bool
	}
	var cols []col
	for k, c := range r.Columns {
		hidden := c.Visible != nil && !*c.Visible
		if c.Dummy || c.Visual == "rowOptions" || c.Type == "none" || hidden && !needed[k] {
			continue
		}
		cols = append(cols, col{k, c, hidden})
	}
	sort.Slice(cols, func(i, j int) bool { return cols[i].c.Index < cols[j].c.Index })
	for _, c := range cols {
		unit := firstNonEmpty(c.c.ValueOptions.Units, c.c.Units)
		typ := "string"
		switch c.c.Type {
		case "integer", "float", "bar-with-integer", "number":
			typ = "number"
			if u := strings.ToLower(unit); u == "%" || u == "percent" || u == "percentage" {
				typ, unit = "percent", "%"
			}
		case "duration":
			typ = "duration"
		case "timestamp":
			typ = "time"
		}
		label := c.c.Name
		if label == "" {
			label = c.key
		}
		if c.hidden {
			typ = "hidden"
		}
		t.Columns = append(t.Columns, Column{Key: c.key, Label: label, Type: typ, Unit: unit, Wide: c.c.FullWidth || c.c.Wrap})
		if typ == "string" && (c.c.Filter == "multiselect" || c.c.Filter == "facet") && len(t.Facets) < 6 {
			t.Facets = append(t.Facets, c.key)
		}
		if c.key == r.DefaultSort {
			t.Sort, t.Desc = c.key, c.c.Sort != "ascending"
		}
	}
	for _, raw := range r.Data {
		var row []any
		if json.Unmarshal(raw, &row) != nil {
			continue
		}
		out := make([]any, len(cols))
		for i, c := range cols {
			if c.c.Index < 0 || c.c.Index >= len(row) {
				continue
			}
			out[i] = cellValue(row[c.c.Index], c.c)
		}
		t.Rows = append(t.Rows, out)
	}
	if t.Sort == "" && len(t.Columns) > 0 {
		t.Sort = t.Columns[0].Key
		t.Desc = false
	}
	// function charts
	have := map[string]bool{}
	for _, c := range t.Columns {
		have[c.Key] = true
	}
	for id, c := range r.Charts {
		var keep []string
		for _, k := range c.Columns {
			if have[k] {
				keep = append(keep, k)
			}
		}
		if len(keep) == 0 {
			continue
		}
		if t.Charts == nil {
			t.Charts = map[string]FnChart{}
		}
		t.Charts[id] = FnChart{Name: firstNonEmpty(c.Name, id), Type: c.Type, Columns: keep}
	}
	for id, g := range r.GroupBy {
		if len(g.Columns) > 0 && have[g.Columns[0]] {
			t.GroupBy = append(t.GroupBy, FnGroupBy{ID: id, Name: strings.TrimPrefix(firstNonEmpty(g.Name, id), "Group by "), Column: g.Columns[0]})
		}
	}
	sort.Slice(t.GroupBy, func(i, j int) bool { return t.GroupBy[i].Name < t.GroupBy[j].Name })
	for _, d := range r.DefaultCharts {
		if len(d) == 2 {
			if _, ok := t.Charts[d[0]]; ok {
				t.DefaultCharts = append(t.DefaultCharts, d)
			}
		}
	}
	return t, nil
}

// logsFromNetdata converts the response of a Netdata log explorer (the
// systemd-journal or windows-events plugin) into Vitals' log model.
func logsFromNetdata(t *Table, r *ndResponse) *Table {
	info := &LogsInfo{Direction: "backward", Filters: map[string][]string{}}
	info.Items = LogItems{Evaluated: r.Items.Evaluated, Matched: r.Items.Matched, Returned: r.Items.Returned, Max: r.Items.MaxToReturn}
	var sel []Selector
	for _, s := range t.Selectors {
		if s.ID == "__logs_sources" {
			info.Sources = s.Options
			info.Source = s.Selected
			continue
		}
		sel = append(sel, s)
	}
	t.Selectors = sel
	for _, f := range r.Facets {
		lf := LogFacet{ID: f.ID, Name: firstNonEmpty(f.Name, f.ID)}
		for _, o := range f.Options {
			lf.Options = append(lf.Options, FacetOption{ID: o.ID, Name: firstNonEmpty(o.Name, o.ID), Count: o.Count})
		}
		info.Facets = append(info.Facets, lf)
	}
	info.Histograms = r.AvailableHistograms
	if h := r.Histogram; h != nil && len(h.Chart.Result.Labels) > 1 {
		hist := &Histogram{Field: h.ID, Name: firstNonEmpty(h.Name, h.ID)}
		labels := h.Chart.Result.Labels[1:]
		names := h.Chart.View.Dimensions.Names
		for i, l := range labels {
			n := l
			if len(names) == len(labels) {
				n = names[i]
			}
			hist.Series = append(hist.Series, Option{l, n})
		}
		var prev int64
		for _, row := range h.Chart.Result.Data {
			if len(row) == 0 {
				continue
			}
			var ts float64
			json.Unmarshal(row[0], &ts)
			b := []int64{int64(ts / 1000)}
			for _, cell := range row[1:] {
				var v float64
				var arr []float64
				if json.Unmarshal(cell, &arr) == nil && len(arr) > 0 {
					v = arr[0]
				} else {
					json.Unmarshal(cell, &v)
				}
				b = append(b, int64(v))
			}
			if prev > 0 && hist.Step == 0 {
				hist.Step = b[0] - prev
			}
			prev = b[0]
			hist.Buckets = append(hist.Buckets, b)
		}
		if hist.Step <= 0 {
			hist.Step = 1
		}
		if n := len(hist.Buckets); n > 0 {
			info.After, info.Before = hist.Buckets[0][0], hist.Buckets[n-1][0]+hist.Step
		}
		info.Histogram = hist
	}
	// rows: the fixed columns of the explorer, and every field for the details
	tsCol := -1
	byName := map[string]int{}
	for k, c := range r.Columns {
		if c.Visual == "rowOptions" || c.Dummy {
			continue
		}
		if c.Type == "timestamp" && tsCol < 0 {
			tsCol = c.Index
			continue
		}
		byName[k] = c.Index
	}
	t.Title = "Logs"
	t.Sort, t.Desc = "timestamp", true
	t.Columns = []Column{{Key: "timestamp", Label: "Time", Type: "time"}, {Key: "PRIORITY", Label: "Priority", Type: "status"},
		{Key: "SYSLOG_IDENTIFIER", Label: "Source", Type: "string"}, {Key: "_SYSTEMD_UNIT", Label: "Unit", Type: "string"},
		{Key: "_HOSTNAME", Label: "Host", Type: "string"}, {Key: "MESSAGE", Label: "Message", Type: "string", Wide: true},
		{Key: "fields", Label: "Fields", Type: "detail"}}
	for _, raw := range r.Data {
		var row []any
		if json.Unmarshal(raw, &row) != nil {
			continue
		}
		fields := map[string]string{}
		for k, i := range byName {
			if i >= 0 && i < len(row) && row[i] != nil {
				if v := str(row[i]); v != "" {
					fields[k] = v
				}
			}
		}
		var ts float64
		if tsCol >= 0 && tsCol < len(row) {
			ts, _ = row[tsCol].(float64)
		}
		usec := int64(ts)
		if ts < 1e14 { // msec or sec
			usec = int64(ts * 1e3)
			if ts < 1e11 {
				usec = int64(ts * 1e6)
			}
		}
		if info.Newest == 0 || usec > info.Newest {
			info.Newest = usec
		}
		if info.Oldest == 0 || usec < info.Oldest {
			info.Oldest = usec
		}
		src := firstNonEmpty(fields["SYSLOG_IDENTIFIER"], fields["_COMM"], fields["Provider"])
		unit := firstNonEmpty(fields["_SYSTEMD_UNIT"], fields["_SYSTEMD_USER_UNIT"], fields["Channel"])
		t.Rows = append(t.Rows, []any{float64(usec) / 1e6, prioName(firstNonEmpty(fields["PRIORITY"], fields["Level"])), src, unit,
			firstNonEmpty(fields["_HOSTNAME"], fields["Computer"]), firstNonEmpty(fields["MESSAGE"], fields["Message"]), fields})
	}
	if info.Items.Returned == 0 {
		info.Items.Returned = len(t.Rows)
	}
	t.Logs = info
	t.Facets = nil
	return t
}

// IsLogsFunction reports whether a function is a log explorer, so that
// callers pass it the explorer's arguments with Netdata's names.
func IsLogsFunction(name, tags string) bool {
	return name == "logs" || strings.Contains(tags, "logs") || strings.HasSuffix(name, "systemd-journal") || strings.HasSuffix(name, "windows-events")
}

func cellValue(v any, c ndColumn) any {
	switch x := v.(type) {
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			parts = append(parts, fmt.Sprint(e))
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		b, _ := json.Marshal(x)
		return string(b)
	case float64:
		if c.Type == "timestamp" {
			switch tr := firstNonEmpty(c.ValueOptions.Transform, c.Transform); {
			case strings.Contains(tr, "usec"):
				return x / 1e6
			case strings.Contains(tr, "ms") || tr == "datetime" || x > 1e11:
				return x / 1e3
			}
		}
		return x
	}
	return v
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
