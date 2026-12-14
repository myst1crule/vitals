package functions

import "syscall"

func statfs(path string) (size, used, avail, pct, ipct float64) {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil || st.Blocks == 0 {
		return
	}
	bs := float64(st.Bsize)
	gib := float64(1 << 30)
	size = float64(st.Blocks) * bs / gib
	free := float64(st.Bfree) * bs / gib
	avail = float64(st.Bavail) * bs / gib
	used = size - free
	if used+avail > 0 {
		pct = used * 100 / (used + avail)
	}
	if st.Files > 0 {
		ipct = float64(st.Files-st.Ffree) * 100 / float64(st.Files)
	}
	return
}
