package app

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func (p *pc) inTerminal(dir, typed string) string {
	c := exec.Command(bin)
	c.Dir, c.Env = dir, p.env()
	f, err := pty.Start(c)
	if err != nil {
		p.t.Fatal(err)
	}
	defer f.Close()
	go func() { time.Sleep(700 * time.Millisecond); _, _ = f.WriteString(typed) }()
	var out strings.Builder
	b := make([]byte, 4096)
	for {
		n, err := f.Read(b)
		out.Write(b[:n])
		if err != nil {
			break
		}
	}
	_ = c.Wait()
	return out.String()
}

func TestJamAlone(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	if s := a.inTerminal(a.dir, ""); !strings.Contains(s, "no project in this folder") {
		t.Fatal(s)
	}
	a.git("init", "-q", "-b", "main")
	if s := a.jam(); !strings.Contains(s, "GET GOING") || a.read(".git/jam/config.json") != "<none>" {
		t.Fatal("a program that looks around starts nothing", s)
	}
	if s := a.inTerminal(a.dir, "n\n"); !strings.Contains(s, "Nothing was changed") || a.read(".git/jam/config.json") != "<none>" {
		t.Fatal(s)
	}
	if s := a.inTerminal(a.dir, "\nn\n"); !strings.Contains(s, "jam is running") || !strings.Contains(s, "May Claude Code use jam") || strings.Contains(a.read(".claude/settings.local.json"), "Bash(jam") {
		t.Fatal(s)
	}
	if s := a.jam(); !strings.Contains(s, "this computer") {
		t.Fatal("status when it runs", s)
	}
	a.jam("stop")
	if s := a.inTerminal(a.dir, ""); strings.Contains(s, "Branch for the jam") || !strings.Contains(s, "jam is running") {
		t.Fatal("asks only the first time", s)
	}
	if s := a.jam("--name", "zoe"); !strings.Contains(s, "You are zoe") {
		t.Fatal(s)
	}
	if out, code := a.try("statsu"); code == 0 || !strings.Contains(out, "unknown command") {
		t.Fatal(out)
	}
}

func TestWhichBranch(t *testing.T) {
	t.Parallel()
	hub := hubRepo(t)
	a, b, c := newPC(t, "tom"), newPC(t, "ben"), newPC(t, "zoe")
	a.git("init", "-q", "-b", "master")
	a.git("config", "user.name", "Tom Miller")
	a.write("a.gd", "1")
	a.git("add", ".")
	a.git("commit", "-qm", "first")
	a.git("remote", "add", "origin", hub)
	a.git("push", "-q", "origin", "master")
	s := a.inTerminal(a.dir, "bad..name\nmaster\nlive/night\ny\n")
	for _, w := range []string{"many small automatic commits", "clean commit on master", "cannot be the name", "Type master again", "jam is running"} {
		if !strings.Contains(s, w) {
			t.Fatal(w, "missing in", s)
		}
	}
	if x := a.git("branch", "--show-current"); x != "live/night\n" {
		t.Fatal(x)
	}
	// Whoever joins lands on the same branch without knowing its name.
	if s := b.jam("start", hub, "--name", "ben"); !strings.Contains(s, "Using the branch live/night, like tom") {
		t.Fatal(s)
	}
	a.write("b.gd", "2")
	b.wants("b.gd", "2")
	b.jam("milestone", "Works") // the main branch is called master here
	if x := b.git("log", "-1", "--format=%s", "origin/master"); x != "Milestone: Works\n" || strings.Contains(b.git("branch", "-a"), "main") {
		t.Fatal(x, b.git("branch", "-a"))
	}
	c.git("clone", "-q", hub, ".")
	if s := c.inTerminal(c.dir, "n\n"); !strings.Contains(s, "already uses the branch live/night") || !strings.Contains(s, "Enter = live/night") || !strings.Contains(s, "Nothing was changed") {
		t.Fatal(s)
	}
	if s := c.jam("start", "--name", "zoe", "--branch", "own"); !strings.Contains(s, "Careful") {
		t.Fatal(s)
	}
	a.eventually("tom is told", func() bool { return strings.Contains(a.jam("status"), "on the branch own: files are NOT shared") })
}
