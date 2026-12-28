package engine

import (
	"io/fs"
	"syscall"
)

func statExtra(fi fs.FileInfo) (int64, uint64) {
	if s, ok := fi.Sys().(*syscall.Stat_t); ok {
		return s.Ctimespec.Sec*1e9 + s.Ctimespec.Nsec, s.Ino
	}
	return 0, 0
}
