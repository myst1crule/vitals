package collectors

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"vitals/internal/model"
)

// PromJob configures a Prometheus endpoint scrape.
type PromJob struct {
	Name       string            `yaml:"name" json:"name"`
	URL        string            `yaml:"url" json:"url"`
	Every      int               `yaml:"update_every" json:"update_every"`
	MaxSeries  int               `yaml:"max_series" json:"max_series"`
	Headers    map[string]string `yaml:"headers" json:"headers,omitempty"`
	Username   string            `yaml:"username" json:"username,omitempty"`
	Password   string            `yaml:"password" json:"-"`
	Selector   []string          `yaml:"selector" json:"selector,omitempty"` // metric name prefixes to keep
	autodetect bool
}

// Prometheus scrapes any endpoint exposing the Prometheus text format and turns
// each metric family into a chart (counters become per-second rates).
type Prometheus struct {
	job    PromJob
	client *http.Client
	charts map[string]*model.ChartDef
	series int
}

func NewPrometheus(job PromJob) *Prometheus {
	if job.Every <= 0 {
		job.Every = 5
	}
	if job.MaxSeries <= 0 {
		job.MaxSeries = 3000
	}
	return &Prometheus{job: job, client: &http.Client{Timeout: 4 * time.Second}, charts: map[string]*model.ChartDef{}}
}

func (p *Prometheus) Name() string         { return "prometheus/" + p.job.Name }
func (p *Prometheus) Every() time.Duration { return time.Duration(p.job.Every) * time.Second }

func (p *Prometheus) fetch() (io.ReadCloser, error) {
	req, err := http.NewRequest("GET", p.job.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/plain;version=0.0.4")
	for k, v := range p.job.Headers {
		req.Header.Set(k, v)
	}
	if p.job.Username != "" {
		req.SetBasicAuth(p.job.Username, p.job.Password)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func (p *Prometheus) Init() error {
	body, err := p.fetch()
	if err != nil {
		return err
	}
	defer body.Close()
	fams := parsePromText(body)
	if len(fams) == 0 {
		return fmt.Errorf("no metrics found at %s", p.job.URL)
	}
	return nil
}

type promSample struct {
	labels string
	value  float64
}

type promFamily struct {
	name    string
	typ     string
	help    string
	samples []promSample
	order   int
}

// parsePromText parses the Prometheus text exposition format.
func parsePromText(r io.Reader) map[string]*promFamily {
	fams := map[string]*promFamily{}
	types := map[string]string{}
	helps := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	n := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			f := strings.Fields(line)
			if len(f) >= 4 && f[1] == "TYPE" {
				types[f[2]] = f[3]
			} else if len(f) >= 3 && f[1] == "HELP" {
				helps[f[2]] = strings.Join(f[3:], " ")
			}
			continue
		}
		name, labels, rest := line, "", ""
		if i := strings.IndexByte(line, '{'); i >= 0 {
			j := strings.LastIndexByte(line, '}')
			if j < i {
				continue
			}
			name, labels, rest = line[:i], normLabels(line[i+1:j]), strings.TrimSpace(line[j+1:])
		} else {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			name, rest = f[0], strings.Join(f[1:], " ")
		}
		vf := strings.Fields(rest)
		if len(vf) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(vf[0], 64)
		if err != nil {
			continue
		}
		// map histogram/summary suffixes back to the family
		fam, typ := name, types[name]
		for _, suf := range []string{"_bucket", "_sum", "_count"} {
			if strings.HasSuffix(name, suf) {
				base := strings.TrimSuffix(name, suf)
				if t := types[base]; t == "histogram" || t == "summary" {
					fam, typ = name, map[string]string{"_bucket": "histogram_bucket", "_sum": "counter", "_count": "counter"}[suf]
					if suf == "_bucket" {
						fam = base + "_bucket"
					}
				}
			}
		}
		if typ == "" || typ == "untyped" {
			typ = "gauge"
			if strings.HasSuffix(name, "_total") {
				typ = "counter"
			}
		}
		pfm := fams[fam]
		if pfm == nil {
			pfm = &promFamily{name: fam, typ: typ, help: helps[strings.TrimSuffix(strings.TrimSuffix(fam, "_bucket"), "_total")], order: n}
			if pfm.help == "" {
				pfm.help = helps[fam]
			}
			n++
			fams[fam] = pfm
		}
		pfm.samples = append(pfm.samples, promSample{labels: labels, value: v})
	}
	return fams
}

// normLabels returns a stable "k=v,k2=v2" form of a label set.
func normLabels(s string) string {
	var parts []string
	for len(s) > 0 {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			break
		}
		k := strings.TrimSpace(strings.TrimLeft(s[:eq], ", "))
		s = s[eq+1:]
		if len(s) == 0 || s[0] != '"' {
			break
		}
		var v strings.Builder
		i := 1
		for ; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				i++
				v.WriteByte(s[i])
				continue
			}
			if s[i] == '"' {
				break
			}
			v.WriteByte(s[i])
		}
		parts = append(parts, k+"="+v.String())
		if i+1 > len(s) {
			break
		}
		s = s[i+1:]
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func (p *Prometheus) Collect(b *Batch) error {
	body, err := p.fetch()
	if err != nil {
		return err
	}
	fams := parsePromText(body)
	body.Close()
	names := make([]string, 0, len(fams))
	for k := range fams {
		names = append(names, k)
	}
	sort.Strings(names)
	jid := sanitize(p.job.Name)
	for _, name := range names {
		f := fams[name]
		if len(p.job.Selector) > 0 {
			keep := false
			for _, s := range p.job.Selector {
				if strings.HasPrefix(name, s) {
					keep = true
				}
			}
			if !keep {
				continue
			}
		}
		id := "prometheus_" + jid + "." + sanitize(name)
		c := p.charts[id]
		if c == nil {
			if p.series+len(f.samples) > p.job.MaxSeries {
				continue
			}
			units, alg := "value", model.AlgAbsolute
			if f.typ == "counter" || f.typ == "histogram_bucket" {
				units, alg = "events/s", model.AlgIncremental
				if strings.Contains(name, "_bytes") {
					units = "bytes/s"
				} else if strings.Contains(name, "_seconds") {
					units = "seconds/s"
				}
			} else if strings.HasSuffix(name, "_bytes") {
				units = "bytes"
			} else if strings.HasSuffix(name, "_seconds") {
				units = "seconds"
			} else if strings.HasSuffix(name, "_ratio") {
				units = "ratio"
			}
			title := f.help
			if title == "" {
				title = name
			}
			fam := name
			if i := strings.IndexByte(name, '_'); i > 0 {
				fam = name[:i]
			}
			c = &model.ChartDef{ID: id, Title: title, Units: units, Section: p.job.Name, Family: fam, Context: "prometheus." + name, Type: "line",
				Priority: 70000 + f.order, UpdateEvery: p.job.Every, Plugin: "prometheus", Module: p.job.Name, Labels: map[string]string{"_alg": alg}}
			p.charts[id] = c
		}
		alg := c.Labels["_alg"]
		vals := map[string]float64{}
		known := map[string]bool{}
		for _, d := range c.Dims {
			known[d.ID] = true
		}
		for _, s := range f.samples {
			did := s.labels
			if did == "" {
				did = "value"
			}
			if !known[did] {
				if p.series >= p.job.MaxSeries {
					continue
				}
				p.series++
				known[did] = true
				c.Dims = append(c.Dims, model.DimDef{ID: did, Name: did, Algorithm: alg, Multiplier: 1, Divisor: 1})
			}
			vals[did] = s.value
		}
		if len(c.Dims) > 0 {
			b.Emit(c, vals)
		}
	}
	return nil
}
