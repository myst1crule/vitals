package collectors

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestCPUByProcess(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	// a stand-in plugin that uses some CPU
	cmd := exec.Command("sh", "-c", "i=0; while [ $i -lt 300000 ]; do i=$((i+1)); done; sleep 5")
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	h := testHost(t)
	s := NewSelf(nil, nil)
	running := true
	s.Src.Plugins = func() []PluginState {
		return []PluginState{{Name: "go.d", Running: running, PID: cmd.Process.Pid}, {Name: "python.d", Running: false}}
	}
	s.cpuByProcess(&Batch{T: 1000, host: h, plugin: "self"})
	time.Sleep(1500 * time.Millisecond)
	s.cpuByProcess(&Batch{T: 1005, host: h, plugin: "self"})
	c := s.charts["vitals.cpu"]
	if c == nil || len(c.Dims) != 2 || c.Dims[0].ID != "vitals" || c.Dims[1].ID != "go_d" {
		t.Fatalf("chart %+v", c)
	}
	var v map[string]float64
	for _, ch := range h.Charts() {
		if ch.Def().ID == "vitals.cpu" {
			v = ch.LastValues()
		}
	}
	if v["go_d"] <= 0 {
		t.Errorf("plugin CPU %v", v)
	}
	// a plugin that stopped keeps its dimension
	running = false
	s.cpuByProcess(&Batch{T: 1010, host: h, plugin: "self"})
	if len(c.Dims) != 2 {
		t.Errorf("dims after the plugin stopped: %+v", c.Dims)
	}
}
