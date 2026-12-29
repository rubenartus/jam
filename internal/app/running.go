package app

import (
	"errors"
	"sync"
	"syscall"
	"time"

	"jam/internal/hub"
)

// Godot crashes when the script of a running editor plugin is replaced by one
// with other variables, and takes all unsaved work with it. The plugin names
// those scripts, and jam leaves them as they are until that Godot is closed.
type inEditor struct {
	mu sync.Mutex
	by map[int]loaded // by process
}

type loaded struct {
	at    time.Time
	files []string
}

func (l *inEditor) set(pid int, files []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.by == nil {
		l.by = map[int]loaded{}
	}
	delete(l.by, pid)
	if pid > 0 && len(files) > 0 {
		l.by[pid] = loaded{time.Now(), files}
	}
}

func (l *inEditor) files() map[string]bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]bool{}
	for pid, x := range l.by {
		if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) || time.Since(x.at) > 15*time.Minute {
			delete(l.by, pid)
			continue
		}
		for _, f := range x.files {
			out[f] = true
		}
	}
	return out
}

// host is what the engine asks about this computer.
type host struct {
	*hub.Hub
	d *Daemon
}

// Unsaved lists what must not be written now.
func (h host) Unsaved() map[string]bool {
	m := h.Hub.Unsaved()
	for f := range h.d.running.files() {
		m[f] = true
	}
	return m
}
