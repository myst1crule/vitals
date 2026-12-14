package collectors

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"vitals/internal/model"
)

// Sensors reads thermal zones, hwmon chips and batteries from sysfs.
type Sensors struct {
	charts map[string]*model.ChartDef
}

func NewSensors() *Sensors { return &Sensors{charts: map[string]*model.ChartDef{}} }

func (s *Sensors) Name() string { return "sensors" }

func (s *Sensors) Init() error {
	z, _ := filepath.Glob(sysPath("class/thermal/thermal_zone*/temp"))
	h, _ := filepath.Glob(sysPath("class/hwmon/hwmon*/*_input"))
	p, _ := filepath.Glob(sysPath("class/power_supply/*/capacity"))
	if len(z)+len(h)+len(p) == 0 {
		return fmt.Errorf("no sensors found")
	}
	return nil
}

func (s *Sensors) emit(b *Batch, id, family, ctx, title, units string, prio int, div float64, vals map[string]float64) {
	if len(vals) == 0 {
		return
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	c := s.charts[id]
	if c == nil || len(c.Dims) != len(keys) {
		c = &model.ChartDef{ID: id, Section: "Sensors", Family: family, Context: ctx, Title: title, Units: units, Type: "line", Priority: prio, UpdateEvery: 1, Plugin: "sensors",
			Dims: dims(model.AlgAbsolute, 1, div, keys...)}
		s.charts[id] = c
	}
	b.Emit(c, vals)
}

func (s *Sensors) Collect(b *Batch) error {
	zones := map[string]float64{}
	files, _ := filepath.Glob(sysPath("class/thermal/thermal_zone*/temp"))
	for _, f := range files {
		dir := filepath.Dir(f)
		if v, ok := readInt(f); ok {
			name := readString(filepath.Join(dir, "type"))
			if name == "" {
				name = filepath.Base(dir)
			}
			zones[sanitize(name+"_"+strings.TrimPrefix(filepath.Base(dir), "thermal_zone"))] = float64(v)
		}
	}
	s.emit(b, "sensors.thermal_zones", "thermal", "sensors.thermal", "Thermal zones temperature", "Celsius", 40000, 1000, zones)

	chips, _ := filepath.Glob(sysPath("class/hwmon/hwmon*"))
	sort.Strings(chips)
	for i, chip := range chips {
		name := readString(filepath.Join(chip, "name"))
		if name == "" {
			name = filepath.Base(chip)
		}
		cid := sanitize(name + "_" + strings.TrimPrefix(filepath.Base(chip), "hwmon"))
		for _, kind := range []struct {
			prefix, ctx, title, units string
			div                       float64
		}{
			{"temp", "sensors.temperature", "Temperature", "Celsius", 1000},
			{"fan", "sensors.fan", "Fan speed", "RPM", 1},
			{"in", "sensors.voltage", "Voltage", "Volts", 1000},
			{"power", "sensors.power", "Power", "Watts", 1e6},
			{"curr", "sensors.current", "Current", "Amperes", 1000},
		} {
			inputs, _ := filepath.Glob(filepath.Join(chip, kind.prefix+"[0-9]*_input"))
			vals := map[string]float64{}
			for _, in := range inputs {
				v, ok := readInt(in)
				if !ok {
					continue
				}
				base := strings.TrimSuffix(filepath.Base(in), "_input")
				label := readString(filepath.Join(chip, base+"_label"))
				if label == "" {
					label = base
				}
				vals[sanitize(label)] = float64(v)
			}
			s.emit(b, "sensors."+kind.prefix+"_"+cid, name, kind.ctx, kind.title+" ("+name+")", kind.units, 40100+i*10, kind.div, vals)
		}
	}

	bats, _ := filepath.Glob(sysPath("class/power_supply/*/capacity"))
	caps := map[string]float64{}
	for _, f := range bats {
		if v, ok := readInt(f); ok {
			caps[sanitize(filepath.Base(filepath.Dir(f)))] = float64(v)
		}
	}
	s.emit(b, "powersupply.capacity", "power supply", "powersupply.capacity", "Battery capacity", "percentage", 41000, 1, caps)
	return nil
}
