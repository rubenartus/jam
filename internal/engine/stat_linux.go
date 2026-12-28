package engine

import (
	"io/fs"
	"syscall"
)

func statExtra(fi fs.FileInfo) (int64, uint64) {
	if s, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int64(s.Ctim.Sec)*1e9 + int64(s.Ctim.Nsec), s.Ino
	}
	return 0, 0
}
