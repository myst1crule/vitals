//go:build !linux

package collectors

import "os"

type rawFile struct{ f *os.File }

func openRaw(path string) (rawFile, error) {
	f, err := os.Open(path)
	return rawFile{f}, err
}

func (f rawFile) read(b []byte) (int, error) { return f.f.Read(b) }

func (f rawFile) close() { f.f.Close() }
