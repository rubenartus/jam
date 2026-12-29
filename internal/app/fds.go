package app

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// ownFiles lets go of files that whoever called us had open, such as a lock or
// a pipe: they are not meant for us, and a process that lives on would keep
// them for days. With shut they are closed, otherwise only what we start does
// not get them. Files that Go opens itself are marked already.
func ownFiles(shut bool) {
	es, _ := os.ReadDir("/dev/fd")
	for _, e := range es {
		n, err := strconv.Atoi(e.Name())
		if err != nil || n < 3 {
			continue
		}
		if fl, err := unix.FcntlInt(uintptr(n), unix.F_GETFD, 0); err != nil || fl&unix.FD_CLOEXEC != 0 {
			continue
		}
		if shut {
			_ = unix.Close(n)
		} else {
			unix.CloseOnExec(n)
		}
	}
}
