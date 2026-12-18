package collectors

import (
	"syscall"

	"vitals/internal/model"
)

// timex reports the kernel's view of clock synchronization (adjtimex), like
// Netdata's timex plugin.
func (p *Proc) timex(b *Batch) {
	var tx syscall.Timex
	state, err := syscall.Adjtimex(&tx)
	if err != nil {
		return
	}
	const staUnsync = 0x0040   // STA_UNSYNC
	const staClockErr = 0x1000 // STA_CLOCKERR
	const timeError = 5        // TIME_ERROR
	synced := state != timeError && tx.Status&staUnsync == 0
	b.Emit(p.chart("system.clock_sync_state", func() *model.ChartDef {
		return def("System Overview", "clock synchronization", "system.clock_sync_state", "System clock synchronization state", "state", "line", 1100, dims(model.AlgAbsolute, 1, 1, "state"))
	}), map[string]float64{"state": b2f(synced)})
	b.Emit(p.chart("system.clock_status", func() *model.ChartDef {
		return def("System Overview", "clock synchronization", "system.clock_status", "System clock status", "status", "line", 1101, dims(model.AlgAbsolute, 1, 1, "unsync", "clockerr"))
	}), map[string]float64{"unsync": b2f(tx.Status&staUnsync != 0), "clockerr": b2f(tx.Status&staClockErr != 0)})
	// offset is in microseconds, or nanoseconds when STA_NANO is set
	off := float64(tx.Offset)
	if tx.Status&0x2000 != 0 {
		off /= 1000
	}
	b.Emit(p.chart("system.clock_sync_offset", func() *model.ChartDef {
		return def("System Overview", "clock synchronization", "system.clock_sync_offset", "Computed time offset between local system and reference clock", "milliseconds", "line", 1102, dims(model.AlgAbsolute, 1, 1000, "offset"))
	}), map[string]float64{"offset": off})
}
