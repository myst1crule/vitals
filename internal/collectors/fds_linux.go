package collectors

import (
	"encoding/binary"
	"os"
	"sync"
	"syscall"
)

var direntBufs = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// countFDs returns how many file descriptors pid has open, or -1 if they
// cannot be read (another user's process when not running as root). It
// counts the directory entries of /proc/<pid>/fd without making a string of
// each name.
func countFDs(pid string) float64 {
	f, err := os.Open(procPath(pid, "fd"))
	if err != nil {
		return -1
	}
	defer f.Close()
	bp := direntBufs.Get().(*[]byte)
	defer direntBufs.Put(bp)
	buf := *bp
	fd := int(f.Fd())
	n := 0
	for {
		m, err := syscall.Getdents(fd, buf)
		if err != nil {
			if n == 0 {
				return -1
			}
			break
		}
		if m <= 0 {
			break
		}
		// linux_dirent64: ino u64, off s64, reclen u16, type u8, name
		for off := 0; off+19 < m; {
			rl := int(binary.LittleEndian.Uint16(buf[off+16:]))
			if rl == 0 {
				break
			}
			if name := buf[off+19:]; !(name[0] == '.' && (name[1] == 0 || name[1] == '.' && name[2] == 0)) {
				n++
			}
			off += rl
		}
	}
	return float64(n)
}
