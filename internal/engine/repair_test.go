package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// git dies half way through writing an update.
func TestHalfWrittenUpdateIsNotShared(t *testing.T) {
	old := ""
	for i := 0; i < 4000; i++ {
		old += fmt.Sprintf("line %d\n", i)
	}
	a, b := pair(t, map[string]string{"t.txt": old, "gone.txt": "x\n", "mine.txt": "1\n"})
	from := b.R.Rev("HEAD")
	neu := "added on top\n" + old
	a.write("t.txt", neu)
	a.write("gone.txt", "y\n")
	a.write("mine.txt", "2\n")
	a.sync()
	to := a.R.Rev("HEAD")
	sh(t, b.R.Root, "git", "fetch", "-q", "origin", "jam")
	b.st.Move = &move{From: from, To: to, Tree: to}
	b.write("t.txt", neu[:20000])
	b.rm("gone.txt")
	b.write("mine.txt", "1\nedited meanwhile\n")
	_ = b.save()
	b.sync()
	a.sync()
	if a.read("t.txt") != neu || b.read("t.txt") != neu || b.read("gone.txt") != "y\n" {
		t.Fatal(len(a.read("t.txt")), len(b.read("t.txt")), b.read("gone.txt"))
	}
	if s := b.read("mine.txt"); !strings.Contains(s, "edited meanwhile") || len(b.Snapshot().Conflicts) != 1 {
		t.Fatal("an edit made meanwhile has to survive", s, b.Snapshot().Conflicts)
	}
}

func TestStaleLocks(t *testing.T) {
	a, b := pair(t, map[string]string{"f": "1\n"})
	for _, l := range []string{"refs/heads/jam.lock", "HEAD.lock"} {
		p := filepath.Join(b.R.GitDir, l)
		_ = os.WriteFile(p, nil, 0o644)
		b.write("g", l)
		if r := b.try(); r.State != "error" || !strings.Contains(r.Text, ".lock") {
			t.Fatal("a fresh lock may belong to somebody", r)
		}
		old := os.Chtimes(p, hourAgo(), hourAgo())
		if old != nil {
			t.Fatal(old)
		}
		b.sync()
		a.sync()
		if a.read("g") != l {
			t.Fatal(a.read("g"))
		}
	}
}

func hourAgo() time.Time { return time.Now().Add(-time.Hour) }
