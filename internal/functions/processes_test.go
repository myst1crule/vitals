package functions

import (
	"testing"

	"vitals/internal/collectors"
)

func TestProcessesGPUColumns(t *testing.T) {
	old, oldRoot := processSnapshot, collectors.ProcRoot
	collectors.ProcRoot = t.TempDir() // no command lines: "[name]"
	t.Cleanup(func() { processSnapshot, collectors.ProcRoot = old, oldRoot })
	base := []collectors.ProcInfo{{PID: 1, Name: "init", CPU: 1, User: "root", Group: "system", State: "S"}}

	check := func(snap []collectors.ProcInfo, want map[string]any, absent ...string) *Table {
		t.Helper()
		processSnapshot = func() []collectors.ProcInfo { return snap }
		tb, err := processes()
		if err != nil {
			t.Fatal(err)
		}
		tb.Name = "processes"
		addCharts(tb)
		idx := map[string]int{}
		for i, c := range tb.Columns {
			idx[c.Key] = i
		}
		for _, r := range tb.Rows {
			if len(r) != len(tb.Columns) {
				t.Fatalf("row of %d values for %d columns", len(r), len(tb.Columns))
			}
		}
		last := tb.Rows[len(tb.Rows)-1]
		for k, v := range want {
			i, ok := idx[k]
			if !ok {
				t.Errorf("no column %s", k)
			} else if last[i] != v {
				t.Errorf("%s = %v, want %v", k, last[i], v)
			}
		}
		for _, k := range absent {
			if _, ok := idx[k]; ok {
				t.Errorf("column %s without a GPU", k)
			}
		}
		return tb
	}

	tb := check(base, map[string]any{"name": "init", "cpu": 1.0, "state": "S", "cmd": "[init]"}, "gpu", "gpu_engines", "gpu_mem")
	if _, ok := tb.Charts["gpu"]; ok || len(tb.DefaultCharts) != 3 {
		t.Errorf("charts without a GPU: %v %v", tb.Charts, tb.DefaultCharts)
	}

	// a GPU open on a kernel without statistics: which process, no %
	check(append(base, collectors.ProcInfo{PID: 9, Name: "ffmpeg", State: "S", GPUClients: 1, GPUEngines: "open (no usage stats)"}),
		map[string]any{"name": "ffmpeg", "gpu_engines": "open (no usage stats)", "gpu_mem": 0.0, "state": "S"}, "gpu")

	tb = check(append(base, collectors.ProcInfo{PID: 9, Name: "ffmpeg", CPU: 3, State: "R", GPU: 45.678, GPUEngines: "video 46%", GPUMem: 12.34, GPUClients: 1, GPUStats: true}),
		map[string]any{"name": "ffmpeg", "cpu": 3.0, "gpu": 45.68, "gpu_engines": "video 46%", "gpu_mem": 12.3, "state": "R", "cmd": "[ffmpeg]"})
	if _, ok := tb.Charts["gpu"]; !ok || len(tb.DefaultCharts) != 4 || tb.DefaultCharts[1][0] != "gpu" || tb.DefaultCharts[0][0] != "cpu" {
		t.Errorf("charts with a GPU: %v %v", tb.Charts, tb.DefaultCharts)
	}
}
