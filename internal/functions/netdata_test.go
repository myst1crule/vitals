package functions

import (
	"reflect"
	"strings"
	"testing"
)

func TestFromNetdataTable(t *testing.T) {
	body := `{"status":200,"type":"table","has_history":false,"help":"Top queries","default_sort_column":"calls",
	"columns":{
	  "query":{"index":0,"name":"Query","type":"string","visible":true,"full_width":true},
	  "calls":{"index":1,"name":"Calls","type":"integer","visible":true},
	  "time":{"index":2,"name":"Time","type":"duration","visible":true},
	  "db":{"index":3,"name":"Database","type":"string","visible":true,"filter":"multiselect"},
	  "hidden":{"index":4,"name":"Hidden","type":"string","visible":false},
	  "rowOptions":{"index":5,"name":"rowOptions","type":"none","visualization":"rowOptions","dummy":true},
	  "cpu":{"index":6,"name":"CPU","type":"bar-with-integer","units":"%","visible":true},
	  "tags":{"index":7,"name":"Tags","type":"string","visible":true}},
	"data":[["SELECT 1",10,1.5,"app","x",{"severity":"normal"},12.5,["a","b"]],
	        ["SELECT 2",30,2.5,"billing","y",null,50,[]]]}`
	tb, err := FromNetdata("mysql:top-queries", 200, "application/json", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var keys, types []string
	for _, c := range tb.Columns {
		keys = append(keys, c.Key)
		types = append(types, c.Type)
	}
	if !reflect.DeepEqual(keys, []string{"query", "calls", "time", "db", "cpu", "tags"}) {
		t.Fatalf("columns: %v (hidden and dummy columns must be dropped)", keys)
	}
	if !reflect.DeepEqual(types, []string{"string", "number", "duration", "string", "percent", "string"}) {
		t.Fatalf("column types: %v", types)
	}
	if len(tb.Rows) != 2 || len(tb.Rows[0]) != 6 || tb.Rows[0][0] != "SELECT 1" || tb.Rows[0][5] != "a, b" {
		t.Fatalf("rows: %v", tb.Rows)
	}
	if tb.Sort != "calls" || tb.Info != "Top queries" || !reflect.DeepEqual(tb.Facets, []string{"db"}) {
		t.Fatalf("sort %q info %q facets %v", tb.Sort, tb.Info, tb.Facets)
	}
}

func TestFromNetdataErrorsAndText(t *testing.T) {
	if _, err := FromNetdata("x", 400, "application/json", []byte(`{"status":400,"error_message":"missing job"}`)); err == nil || !strings.Contains(err.Error(), "missing job") {
		t.Fatalf("error not reported: %v", err)
	}
	tb, err := FromNetdata("x", 200, "text/plain", []byte("line one\nline two\n"))
	if err != nil || len(tb.Rows) != 2 {
		t.Fatalf("text output: %v %+v", err, tb)
	}
}

func TestRequiredSelectors(t *testing.T) {
	body := `{"required_params":[{"id":"job","name":"Job","type":"select","options":[{"id":"a","name":"A"},{"id":"b","name":"B","defaultSelected":true}]}]}`
	sel := RequiredSelectors([]byte(body))
	if len(sel) != 1 || sel[0].ID != "job" || len(sel[0].Options) != 2 {
		t.Fatalf("selectors: %+v", sel)
	}
	if args := DefaultArgs(sel); args["job"] != "b" {
		t.Fatalf("default args: %v", args)
	}
}
