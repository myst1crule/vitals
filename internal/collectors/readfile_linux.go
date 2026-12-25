package collectors

import (
	"os"
	"syscall"
)

// rawFile reads a file with plain system calls. /proc and /sys files are
// read thousands of times a second; an *os.File adds an allocation, a
// finalizer and an epoll registration attempt to each of them.
type rawFile int

func openRaw(path string) (rawFile, error) {
	for {
		fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return -1, &os.PathError{Op: "open", Path: path, Err: err}
		}
		return rawFile(fd), nil
	}
}

func (f rawFile) read(b []byte) (int, error) {
	for {
		n, err := syscall.Read(int(f), b)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		return n, nil
	}
}

func (f rawFile) close() { syscall.Close(int(f)) }
