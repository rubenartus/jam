package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The project folder is moved while jam runs, and jam is started again there.
func TestHardenMovedProject(t *testing.T) {
	a, b := two(t)
	b.wants("player.gd", "1\n2\n3\n4\n5\n6\n7\n")
	old := b.dir
	b.dir = filepath.Join(filepath.Dir(old), "moved game")
	if err := os.Rename(old, b.dir); err != nil {
		t.Fatal(err)
	}
	b.jam("start")
	b.write("after.gd", "moved\n")
	a.wants("after.gd", "moved\n")
	if _, err := os.Stat(old); err == nil {
		t.Fatal("something was written to the old place")
	}
}

// The folder goes away for good: the background process ends by itself.
func TestHardenProjectGone(t *testing.T) {
	_, b := two(t)
	r, _ := loadRunningAt(b.dir)
	dir := b.dir
	b.dir = b.home // where the test cleans up from
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600 && exec.Command("kill", "-0", fmt.Sprint(r.PID)).Run() == nil; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if exec.Command("kill", "-0", fmt.Sprint(r.PID)).Run() == nil {
		t.Fatal("still running")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("jam created the folder again")
	}
}

// A program writes slowly while jam polls. The others never get half a file.
func TestHardenSlowWriter(t *testing.T) {
	a, b := two(t)
	b.jam("set", "poll", "1")
	line := strings.Repeat("x", 99) + "\n"
	for n := 0; n < 3; n++ {
		f, err := os.Create(filepath.Join(b.dir, "slow.txt"))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 60; i++ {
			fmt.Fprint(f, line)
			time.Sleep(25 * time.Millisecond)
		}
		fmt.Fprintf(f, "END %d\n", n)
		f.Close()
		a.wants("slow.txt", strings.Repeat(line, 60)+fmt.Sprintf("END %d\n", n))
	}
	for _, c := range strings.Fields(b.git("log", "--format=%h", "--", "slow.txt")) {
		if s := b.git("cat-file", "blob", c+":slow.txt"); !strings.Contains(s, "END") {
			t.Errorf("%d bytes of an unfinished file were shared", len(s))
		}
	}
	b.write("now.txt", "now\n") // asked for at once: must be part of it
	b.jam("sync")
	if s := b.git("show", "HEAD:now.txt"); s != "now\n" {
		t.Fatal(s)
	}
}

// Somebody who has the project already joins the jam. Ignored files in the
// folder must survive, whatever the shared branch puts in their place.
func TestHardenJoinKeepsIgnoredFiles(t *testing.T) {
	r := hubRepo(t)
	a, b := newPC(t, "tom"), newPC(t, "ben")
	a.write("project.godot", "config_version=5\n")
	a.write(".gitignore", "*.local.json\nnotes\n")
	a.write(".claude/x.md", "x\n")
	a.git("init", "-q", "-b", "main")
	a.git("add", "-A")
	a.git("commit", "-qm", "start")
	a.git("push", "-q", r, "main")
	b.git("clone", "-q", r, ".")
	b.write(".claude/settings.local.json", "private to ben\n")
	b.write("notes", "ben's notes\n")
	a.git("remote", "add", "origin", r)
	a.git("checkout", "-q", "-b", "jam")
	a.git("rm", "-rq", ".claude")
	if err := os.Symlink("elsewhere", filepath.Join(a.dir, ".claude")); err != nil {
		t.Fatal(err)
	}
	a.write("notes/a.txt", "a\n")
	a.git("add", "-f", ".claude", "notes/a.txt")
	a.git("commit", "-qm", "links")
	a.git("push", "-q", "origin", "jam")
	b.jam("start", "--name", "Ben", "--branch", "jam")
	b.wants("notes/a.txt", "a\n")
	for _, s := range []string{"private to ben", "ben's notes"} {
		if out, err := exec.Command("grep", "-rqs", s, "--exclude-dir=.git", b.dir).CombinedOutput(); err != nil {
			t.Fatalf("%q was destroyed %s", s, out)
		}
	}
}
