package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"jam/internal/gitx"
)

func loose10(e *Engine) int {
	fs, _ := filepath.Glob(filepath.Join(e.R.GitDir, "objects", "??", "*"))
	return len(fs)
}

// A weekend leaves tens of thousands of small objects behind. They are
// cleaned up, and nothing that somebody may still need is lost.
func TestTidy(t *testing.T) {
	os10, many := presenceOld, looseMany
	presenceOld, looseMany = -1, 1
	defer func() { presenceOld, looseMany = os10, many }()
	r := newRemote(t)
	a, b := newBox(t, r, "tom"), newBox(t, r, "ben")
	for i := 0; i < 15; i++ {
		a.write("a.gd", fmt.Sprintf("version %d\n", i))
		a.SetPeerState([]byte(fmt.Sprintf(`{"n":%d}`, i)))
		a.sync()
		b.SetPeerState([]byte(fmt.Sprintf(`{"m":%d}`, i)))
		b.sync()
	}
	// What only jam's notes know, and what a human left behind.
	kept, _ := a.R.HashWrite([]byte("a version in an open conflict\n"))
	tree := a.R.Rev("HEAD^{tree}")
	lost, err := a.R.RunOpt(gitx.Opt{Env: a.identity()}, "commit-tree", tree, "-m", "jam: presence of mind")
	if err != nil {
		t.Fatal(err)
	}
	before := loose10(a.Engine)
	hist, _ := a.R.Run("rev-list", "--objects", "--all")
	if err := a.Tidy(); err != nil {
		t.Fatal(err)
	}
	if n := loose10(a.Engine); n > 12 {
		t.Fatalf("%d of %d objects left", n, before)
	}
	for _, id := range []string{kept, strings.TrimSpace(lost)} {
		if a.R.Rev(id+"^{object}") == "" {
			t.Fatal("removed something it does not know:", id)
		}
	}
	if now, _ := a.R.Run("rev-list", "--objects", "--all"); now != hist {
		t.Fatal("the history has changed")
	}
	if out, err := a.R.Run("fsck", "--full"); err != nil {
		t.Fatal(out, err)
	}
	a.write("a.gd", "after\n")
	a.SetPeerState([]byte(`{"n":"after"}`))
	a.sync()
	b.sync()
	b.want("a.gd", "after\n")
	if _, news := b.PeerStates(nil); string(news[a.C.PeerID]) != `{"n":"after"}` {
		t.Fatalf("%q", news)
	}
}
