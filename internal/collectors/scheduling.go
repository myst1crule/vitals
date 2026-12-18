package collectors

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"vitals/internal/model"
)

// IdleJitter measures how late the agent wakes up from a 20ms sleep, like
// Netdata's idlejitter plugin: a sign of CPU contention or scheduler latency.
type IdleJitter struct {
	once     sync.Once
	mu       sync.Mutex
	min, max time.Duration
	sum      time.Duration
	n        int
	chart    *model.ChartDef
}

func NewIdleJitter() *IdleJitter { return &IdleJitter{} }

func (j *IdleJitter) Name() string { return "idlejitter" }

func (j *IdleJitter) Init() error {
	j.once.Do(func() {
		go func() {
			const sleep = 20 * time.Millisecond
			for {
				t := time.Now()
				time.Sleep(sleep)
				d := time.Since(t) - sleep
				if d < 0 {
					d = 0
				}
				j.mu.Lock()
				if j.n == 0 || d < j.min {
					j.min = d
				}
				if d > j.max {
					j.max = d
				}
				j.sum += d
				j.n++
				j.mu.Unlock()
			}
		}()
	})
	return nil
}

func (j *IdleJitter) Collect(b *Batch) error {
	j.mu.Lock()
	n, mn, mx, sum := j.n, j.min, j.max, j.sum
	j.n, j.min, j.max, j.sum = 0, 0, 0, 0
	j.mu.Unlock()
	if n == 0 {
		return nil
	}
	if j.chart == nil {
		j.chart = &model.ChartDef{ID: "system.idlejitter", Section: "System Overview", Family: "idlejitter", Context: "system.idlejitter",
			Title: "CPU idle jitter", Units: "microseconds lost/s", Type: "line", Priority: 800, UpdateEvery: 1, Plugin: "idlejitter",
			Dims: dims(model.AlgAbsolute, 1, 1, "min", "max", "average")}
	}
	b.Emit(j.chart, map[string]float64{"min": float64(mn.Microseconds()), "max": float64(mx.Microseconds()), "average": float64(sum.Microseconds()) / float64(n)})
	return nil
}

// TC reports Linux traffic control (QoS) classes, like Netdata's tc plugin.
// It runs the host's "tc" command for the interfaces that have classes.
type TC struct {
	bin      string
	ifaces   []string
	scanned  time.Time
	charts   map[string]*model.ChartDef
	classMap map[string]string // class id -> name from /etc/iproute2/tc_cls
}

func NewTC() *TC { return &TC{charts: map[string]*model.ChartDef{}} }

func (t *TC) Name() string { return "tc" }

func (t *TC) Init() error {
	bin, err := exec.LookPath("tc")
	if err != nil {
		return fmt.Errorf("tc (iproute2) is not installed")
	}
	t.bin = bin
	t.classMap = map[string]string{}
	for _, l := range mustLines(hostPath("/etc/iproute2/tc_cls")) {
		if f := strings.Fields(l); len(f) >= 2 && !strings.HasPrefix(f[0], "#") {
			t.classMap[f[0]] = f[1]
		}
	}
	return nil
}

type tcClass struct {
	id, kind, parent        string
	bytes, packets, dropped float64
	tokens, ctokens         float64
	leaf                    bool
}

var tcKinds = map[string]bool{"htb": true, "hfsc": true, "cbq": true, "drr": true, "qfq": true, "ets": true, "prio": true}

func parseTC(out []byte) []tcClass {
	var classes []tcClass
	var cur *tcClass
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		switch {
		case f[0] == "class" && len(f) >= 3:
			classes = append(classes, tcClass{kind: f[1], id: f[2], leaf: true})
			cur = &classes[len(classes)-1]
			for i := 3; i+1 < len(f); i++ {
				if f[i] == "parent" {
					cur.parent = f[i+1]
				}
			}
		case cur == nil:
		case f[0] == "Sent" && len(f) >= 7:
			cur.bytes, cur.packets = pf(f[1]), pf(f[3])
			cur.dropped = pf(strings.TrimSuffix(f[6], ","))
		case f[0] == "tokens:" && len(f) >= 4:
			cur.tokens, cur.ctokens = pf(f[1]), pf(f[3])
		}
	}
	parents := map[string]bool{}
	for _, c := range classes {
		parents[c.parent] = true
	}
	out2 := classes[:0]
	for _, c := range classes {
		if !tcKinds[c.kind] {
			continue
		}
		c.leaf = !parents[c.id]
		out2 = append(out2, c)
	}
	return out2
}

func (t *TC) run(iface string) []tcClass {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, t.bin, "-s", "class", "show", "dev", iface).Output()
	if err != nil {
		return nil
	}
	return parseTC(out)
}

func (t *TC) Collect(b *Batch) error {
	if time.Since(t.scanned) > time.Minute {
		t.scanned = time.Now()
		t.ifaces = nil
		names, _ := os.ReadDir(sysPath("class/net"))
		for _, n := range names {
			if len(t.run(n.Name())) > 0 {
				t.ifaces = append(t.ifaces, n.Name())
			}
		}
		sort.Strings(t.ifaces)
	}
	for i, iface := range t.ifaces {
		classes := t.run(iface)
		if len(classes) == 0 {
			continue
		}
		var ids []string
		for _, c := range classes {
			ids = append(ids, c.id)
		}
		vals := map[string]map[string]float64{"qos": {}, "qos_packets": {}, "qos_dropped": {}, "qos_tokens": {}, "qos_ctokens": {}}
		for _, c := range classes {
			vals["qos"][c.id] = c.bytes
			vals["qos_packets"][c.id] = c.packets
			vals["qos_dropped"][c.id] = c.dropped
			vals["qos_tokens"][c.id] = c.tokens
			vals["qos_ctokens"][c.id] = c.ctokens
		}
		for j, m := range []struct {
			id, title, units, typ, alg string
			mul, div                   float64
		}{
			{"qos", "Class usage", "kilobits/s", "stacked", model.AlgIncremental, 8, 1000},
			{"qos_packets", "Class packets", "packets/s", "stacked", model.AlgIncremental, 1, 1},
			{"qos_dropped", "Class dropped packets", "packets/s", "stacked", model.AlgIncremental, 1, 1},
			{"qos_tokens", "Class tokens", "tokens", "line", model.AlgAbsolute, 1, 1},
			{"qos_ctokens", "Class ctokens", "ctokens", "line", model.AlgAbsolute, 1, 1},
		} {
			id := "tc." + m.id + "_" + sanitize(iface)
			cd := t.charts[id]
			if cd == nil {
				cd = &model.ChartDef{ID: id, Section: "Quality of Service", Family: iface, Context: "tc." + m.id, Title: m.title, Units: m.units, Type: m.typ,
					Priority: 7000 + i*10 + j, UpdateEvery: 1, Plugin: "tc", Labels: map[string]string{"device": iface}}
				t.charts[id] = cd
			}
			if setDims(cd, m.alg, m.mul, m.div, ids) {
				for k := range cd.Dims {
					if n := t.classMap[cd.Dims[k].ID]; n != "" {
						cd.Dims[k].Name = n
					}
					// parent classes double count their leaves in stacked charts
					if m.typ == "stacked" && !classes[k].leaf {
						cd.Dims[k].Hidden = true
					}
				}
			}
			b.Emit(cd, vals[m.id])
		}
	}
	return nil
}
