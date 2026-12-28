package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinishAgainAndAgain(t *testing.T) {
	a, b := two(t)
	n := func() int { return len(strings.Fields(a.git("rev-list", "main"))) }
	a.write("one.gd", "1")
	a.jam("milestone", "Jumping works")
	before := n()
	a.write("two.gd", "2")
	a.jam("finish", "-m", "Milestone 2", "--push", "--without-jam")
	b.eventually("two arrives", func() bool { return b.read("two.gd") == "2" })
	b.write("three.gd", "3")
	b.jam("milestone", "Milestone 3") // the other one goes on top
	a.jam("sync")
	a.write("four.gd", "4")
	a.jam("finish", "-m", "Milestone 4", "--push")
	if n() != before+3 || a.git("show", "main:three.gd") != "3" || !strings.HasPrefix(a.git("log", "-1", "--format=%s", "main"), "Milestone 4") {
		t.Fatal(a.git("log", "--stat", "main"))
	}
	// Work that somebody put on main by hand is never undone, even when it
	// kept the note of an earlier finish.
	msg := a.git("log", "-1", "--format=%B", "main")
	wt := filepath.Join(filepath.Dir(a.dir), "by-hand")
	a.git("worktree", "add", "-q", wt, "main")
	if err := os.WriteFile(filepath.Join(wt, "byhand.gd"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.git("-C", wt, "add", "byhand.gd")
	a.git("-C", wt, "commit", "-q", "-m", msg)
	a.write("five.gd", "5")
	if out, code := a.try("finish", "-m", "no"); code == 0 || !strings.Contains(out, "never came into the jam") {
		t.Fatal(code, out)
	}
}

func TestMilestones(t *testing.T) {
	a, b := two(t)
	if s := a.jam("milestone"); !strings.Contains(s, "No milestones yet") {
		t.Fatal(s)
	}
	m := a.mcp("some-program") // agents without a usable shell can do it as well
	a.write("one.gd", "1")
	if s, bad := m.jam("milestone", "Jumping", "works"); bad || !strings.Contains(s, "The jam goes on") {
		t.Fatal(s)
	}
	if s := a.jam("milestone", "again"); !strings.Contains(s, "Nothing new") {
		t.Fatal(s)
	}
	b.eventually("ben sees it", func() bool {
		return strings.Contains(b.jam("inbox", "--as", "x"), "Milestone: Jumping works") || strings.Contains(b.jam("milestone"), "Milestone: Jumping works")
	})
	// Ben saved one that was never pushed; Tom's came first. Both survive.
	b.wants("one.gd", "1")
	b.write("two.gd", "2")
	b.jam("finish", "-m", "only here")
	a.wants("two.gd", "2")
	a.write("three.gd", "3")
	a.jam("milestone", "Three")
	b.wants("three.gd", "3")
	b.write("four.gd", "4")
	b.jam("milestone", "Four")
	if s := a.jam("milestone"); strings.Count(s, "Milestone: ") != 3 || !strings.Contains(strings.Split(s, "\n")[0], "Four") {
		t.Fatal(s)
	}
	if s := a.jam("status"); !strings.Contains(s, "in sync") {
		t.Fatal(s)
	}
	// Without a connection nothing is half done.
	was := a.git("rev-parse", "main")
	a.git("remote", "set-url", "origin", filepath.Join(filepath.Dir(a.dir), "gone.git"))
	a.write("five.gd", "5")
	if out, code := a.try("milestone", "Five"); code == 0 || a.git("rev-parse", "main") != was {
		t.Fatal(code, out)
	}
}
