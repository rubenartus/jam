package engine

import (
	"errors"
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

func statExtra(fi fs.FileInfo) (int64, uint64) {
	if s, ok := fi.Sys().(*syscall.Stat_t); ok {
		return s.Ctimespec.Sec*1e9 + s.Ctimespec.Nsec, s.Ino
	}
	return 0, 0
}

// exchange swaps two files in one step.
func exchange(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }

// renameNew renames without ever replacing a file.
func renameNew(a, b string) error {
	err := unix.RenamexNp(a, b, unix.RENAME_EXCL)
	if noExchange(err) {
		return linkNew(a, b)
	}
	return err
}

func noExchange(err error) bool {
	return errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP)
}

// beingWritten cannot be known on a Mac without asking every process.
func beingWritten(string) bool { return false }
