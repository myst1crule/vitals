// Package model holds the shared data types: charts, dimensions and node info.
package model

import (
	"math"
	"strconv"
)

// Dimension algorithms (same semantics as the classic external-plugin protocol).
const (
	AlgAbsolute    = "absolute"
	AlgIncremental = "incremental"
	AlgPctOfAbsRow = "percentage-of-absolute-row"
	AlgPctOfIncRow = "percentage-of-incremental-row"
)

// DimDef describes one dimension (series) of a chart.
type DimDef struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Algorithm  string  `json:"algorithm,omitempty"`
	Multiplier float64 `json:"multiplier,omitempty"`
	Divisor    float64 `json:"divisor,omitempty"`
	Hidden     bool    `json:"hidden,omitempty"`
}

// ChartDef describes a chart: a set of dimensions sharing units and update frequency.
type ChartDef struct {
	ID          string            `json:"id"`
	Title       string            `json:"title"`
	Units       string            `json:"units"`
	Section     string            `json:"section"` // top-level menu, e.g. "System"
	Family      string            `json:"family"`  // submenu, e.g. "cpu"
	Context     string            `json:"context"` // chart "kind", shared by instances
	Type        string            `json:"chart_type"`
	Priority    int               `json:"priority"`
	UpdateEvery int               `json:"update_every"`
	Plugin      string            `json:"plugin,omitempty"`
	Module      string            `json:"module,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Dims        []DimDef          `json:"dimensions"`
}

// Clone returns a deep copy.
func (c *ChartDef) Clone() *ChartDef {
	n := *c
	n.Dims = append([]DimDef(nil), c.Dims...)
	if c.Labels != nil {
		n.Labels = make(map[string]string, len(c.Labels))
		for k, v := range c.Labels {
			n.Labels[k] = v
		}
	}
	return &n
}

// Normalize fills in defaults.
func (c *ChartDef) Normalize() {
	if c.UpdateEvery <= 0 {
		c.UpdateEvery = 1
	}
	if c.Type == "" {
		c.Type = "line"
	}
	if c.Context == "" {
		c.Context = c.ID
	}
	if c.Section == "" {
		c.Section = SectionFor(c.ID)
	}
	if c.Family == "" {
		c.Family = c.Section
	}
	for i := range c.Dims {
		d := &c.Dims[i]
		if d.Name == "" {
			d.Name = d.ID
		}
		if d.Algorithm == "" {
			d.Algorithm = AlgAbsolute
		}
		if d.Multiplier == 0 {
			d.Multiplier = 1
		}
		if d.Divisor == 0 {
			d.Divisor = 1
		}
	}
}

// SectionFor guesses a menu section from the chart's type prefix.
func SectionFor(id string) string {
	prefix := id
	for i := 0; i < len(id); i++ {
		if id[i] == '.' {
			prefix = id[:i]
			break
		}
	}
	switch prefix {
	case "system":
		return "System Overview"
	case "cpu":
		return "CPUs"
	case "mem":
		return "Memory"
	case "disk", "disk_ops", "disk_util":
		return "Disks"
	case "disk_space", "disk_inodes":
		return "Mount Points"
	case "net", "ipv4", "ipv6":
		return "Networking"
	case "apps":
		return "Applications"
	case "users":
		return "Users"
	case "cgroup", "services":
		return "Containers & Services"
	case "sensors":
		return "Sensors"
	case "anomaly_detection":
		return "Anomaly Detection"
	}
	return prefix
}

// HostInfo describes a node.
type HostInfo struct {
	GUID           string            `json:"guid"`
	Hostname       string            `json:"hostname"`
	OS             string            `json:"os"`
	OSVersion      string            `json:"os_version"`
	Kernel         string            `json:"kernel"`
	Arch           string            `json:"arch"`
	Virtualization string            `json:"virtualization,omitempty"`
	Container      string            `json:"container,omitempty"`
	Cores          int               `json:"cores"`
	CPUModel       string            `json:"cpu_model,omitempty"`
	RAMBytes       int64             `json:"ram_bytes"`
	AgentVersion   string            `json:"agent_version"`
	BootTime       int64             `json:"boot_time,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	MLEnabled      bool              `json:"ml_enabled"`
	URL            string            `json:"url,omitempty"`
}

// Floats marshals NaN as null.
type Floats []float64

func (f Floats) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, len(f)*8+2)
	b = append(b, '[')
	for i, v := range f {
		if i > 0 {
			b = append(b, ',')
		}
		b = AppendFloat(b, v)
	}
	return append(b, ']'), nil
}

func (f *Floats) UnmarshalJSON(b []byte) error {
	var raw []*float64
	if err := jsonUnmarshal(b, &raw); err != nil {
		return err
	}
	out := make([]float64, len(raw))
	for i, p := range raw {
		if p == nil {
			out[i] = math.NaN()
		} else {
			out[i] = *p
		}
	}
	*f = out
	return nil
}

// AppendFloat appends v in compact JSON form (null for NaN/Inf).
func AppendFloat(b []byte, v float64) []byte {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return append(b, "null"...)
	}
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.AppendInt(b, int64(v), 10)
	}
	return strconv.AppendFloat(b, v, 'g', 7, 64)
}
