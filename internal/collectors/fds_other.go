//go:build !linux

package collectors

import "os"

// countFDs returns how many file descriptors pid has open, or -1 if they
// cannot be read.
func countFDs(pid string) float64 {
	f, err := os.Open(procPath(pid, "fd"))
	if err != nil {
		return -1
	}
	defer f.Close()
	n := 0
	for {
		names, err := f.Readdirnames(256)
		n += len(names)
		if err != nil {
			break
		}
	}
	return float64(n)
}
