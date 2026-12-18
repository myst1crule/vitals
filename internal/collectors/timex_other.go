//go:build !linux

package collectors

func (p *Proc) timex(b *Batch) {}
