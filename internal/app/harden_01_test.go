package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// "jam finish" and "jam milestone" are killed at any git call, or one of those
// calls cannot run. Main must keep what it has, and the next try must work.
// CRASH_EVERY=1 tries every place.
func TestFinishIsCutOff(t *testing.T) {
	every := 4
	fmt.Sscan(os.Getenv("CRASH_EVERY"), &every)
	a, _ := two(t)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	a.write("one.gd", "1")
	a.jam("finish", "-m", "First result") // only here, not pushed
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
n=$(($(cat "$CRASH_DIR/n")+1)); echo $n >"$CRASH_DIR/n"
if [ $n = "$CRASH_AT" ]; then case $CRASH_HOW in
before) kill -9 $PPID; exit 1;;
after) "$REAL_GIT" "$@"; kill -9 $PPID; exit 1;;
fail) echo "fatal: unable to create thread: Resource temporarily unavailable" >&2; exit 128;;
esac; fi
exec "$REAL_GIT" "$@"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	subjects := func() string { return a.git("log", "--format=%s", "main") }
	last := "First result"
	for i, how := range []string{"fail", "before", "after"} {
		for at := i + 1; ; at += every {
			name := fmt.Sprintf("Result %s %d", how, at)
			a.write("two.gd", name)
			a.jam("sync")
			_ = os.WriteFile(filepath.Join(dir, "n"), []byte("0"), 0o644)
			c := exec.Command(bin, "finish", "-m", name, "--without-jam")
			c.Dir = a.dir
			c.Env = append(a.env(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "CRASH_DIR="+dir, "REAL_GIT="+real, fmt.Sprint("CRASH_AT=", at), "CRASH_HOW="+how)
			out, _ := c.CombinedOutput()
			n := 0
			b, _ := os.ReadFile(filepath.Join(dir, "n"))
			fmt.Sscan(string(b), &n)
			if s := subjects(); !strings.Contains(s, "First result") || !strings.Contains(s, last+"\n") {
				t.Fatalf("%s at %d: main lost earlier results. %s\n%s", how, at, out, s)
			}
			a.jam("finish", "-m", name, "--without-jam")
			if s := subjects(); strings.Count(s, name+"\n") != 1 || a.git("show", "main:two.gd") != name {
				t.Fatalf("%s at %d: %s", how, at, s)
			}
			last = name
			if n < at {
				break
			}
		}
	}
}

// A lock left by a killed "jam finish --without-jam" blocked it for ever.
func TestFinishAfterAKilledOne(t *testing.T) {
	a, _ := two(t)
	a.write("one.gd", "1")
	if err := os.WriteFile(filepath.Join(a.dir, ".git", "jam", "index.finish.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	a.jam("finish", "-m", "Result", "--without-jam")
}
