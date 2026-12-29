package hub

import (
	"os"
	"path/filepath"
	"testing"

	"jam/internal/engine"
)

// A crash can come between writing a conflict down and telling an agent. It
// would wait forever, because nobody knows of it.
func TestConflictFromBeforeACrashIsTold(t *testing.T) {
	h, err := New(filepath.Join(t.TempDir(), "hub.json"), t.TempDir(), "p1", "tom")
	if err != nil {
		t.Fatal(err)
	}
	open := map[string]*engine.Conflict{"c1-tom": {ID: "c1-tom", Path: "a.gd", Why: "both sides changed the same lines"}}
	for i := 0; i < 2; i++ { // once is enough
		h.SyncConflicts(open)
	}
	if len(h.l.Me.Conflicts) != 1 || h.l.Me.Conflicts[0].Path != "a.gd" {
		t.Fatal(h.l.Me.Conflicts)
	}
	n := 0
	for _, x := range h.l.Notices {
		if x.Ref == "c1-tom" {
			n++
		}
	}
	if n != 1 {
		t.Fatal("told", n, "times")
	}
	h.SyncConflicts(nil)
	if len(h.l.Me.Conflicts) != 0 {
		t.Fatal(h.l.Me.Conflicts)
	}
}

// A full disk while saving: what was not saved is saved as soon as it can be.
func TestSaveAgainAfterAFullDisk(t *testing.T) {
	d := filepath.Join(t.TempDir(), "sub")
	_ = os.MkdirAll(d, 0o755)
	f := filepath.Join(d, "hub.json")
	h, err := New(f, t.TempDir(), "p1", "tom")
	if err != nil {
		t.Fatal(err)
	}
	h.Poke()
	_ = os.Rename(d, d+"-away")
	if h.Save() == nil {
		t.Fatal("should have failed")
	}
	_ = os.Rename(d+"-away", d)
	_ = os.Remove(f)
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatal("never saved again")
	}
}
