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
	type col struct {
		key string
		c   ndColumn
	}
	var cols []col
	for k, c := range r.Columns {
		if c.Dummy || c.Visual == "rowOptions" || c.Type == "none" || (c.Visible != nil && !*c.Visible) {
			continue
		}
		cols = append(cols, col{k, c})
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
	return t, nil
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
