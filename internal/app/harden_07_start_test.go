package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// with runs jam with extra or changed variables.
func (p *pc) with(env []string, args ...string) (string, int) {
	p.t.Helper()
	c := exec.Command(bin, args...)
	c.Dir, c.Env = p.dir, append(p.env(), env...)
	b, _ := c.CombinedOutput()
	return string(b), c.ProcessState.ExitCode()
}

func TestStrangeAddresses(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.write("project.godot", "config_version=5\n")
	mark := filepath.Join(a.home, "mark")
	_ = os.WriteFile(filepath.Join(a.home, "gitconfig"), []byte("[protocol \"ext\"]\n\tallow = always\n"), 0o644)
	for _, u := range []string{"--upload-pack=touch '" + mark + "';.git", "ext::touch " + strings.ReplaceAll(mark, " ", "% ") + " x@y.git", "ext::sh -c touch% " + mark + " a@b:c", "-oProxyCommand=touch " + mark + "@x:y.git", "https://x/y\n.git"} {
		for _, args := range [][]string{{"start", "--", u}, {"start", u}, {u}, {"join", "--", u, "new"}} {
			if out, code := a.try(args...); code == 0 || strings.Contains(out, "panic") {
				t.Errorf("%q: exit %d: %s", args, code, out)
			}
		}
		if _, err := os.Stat(mark); err == nil {
			t.Fatalf("%q started a program", u)
		}
	}
	if a.read(".git/config") != "<none>" {
		t.Error("something was set up", a.read(".git/config"))
	}
}

func TestTokenInAddressIsNeverShown(t *testing.T) {
	t.Parallel()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer s.Close()
	host := strings.TrimPrefix(s.URL, "http://")
	a := newPC(t, "tom")
	a.git("init", "-q")
	a.git("remote", "add", "origin", "http://ghp_TOKEN@"+host+"/x.git")
	env := []string{"no_proxy=127.0.0.1"}
	for _, args := range [][]string{{"start", "--name", "tom"}, {"start", "http://SECRET:ghp_TOKEN@" + host + "/other.git"}, {"start", "http://ghp_TOKEN@" + host + "/other.git"}} {
		out, code := a.with(env, args...)
		if code == 0 || strings.Contains(out, "TOKEN") || strings.Contains(out, "SECRET") {
			t.Errorf("%v: exit %d: %s", args, code, out)
		}
	}
	b := newPC(t, "ben")
	if out, code := b.with(env, "http://ghp_TOKEN@"+host+"/x.git"); code == 0 || strings.Contains(out, "TOKEN") {
		t.Errorf("exit %d: %s", code, out)
	}
	// It was reachable once, and the token has run out since.
	hub := hubRepo(t)
	c := newPC(t, "zoe")
	c.jam("start", hub, "--name", "zoe")
	c.jam("stop")
	c.git("remote", "set-url", "origin", "http://ghp_TOKEN@"+host+"/x.git")
	_, _ = c.with(env, "start")
	for _, cmd := range []string{"status", "status --json", "sync", "doctor", "logs"} {
		if out, _ := c.with(env, strings.Fields(cmd)...); strings.Contains(out, "TOKEN") {
			t.Errorf("jam %s: %s", cmd, out)
		}
	}
	if s := c.git("log", "-p", "--all", "--format=%B"); strings.Contains(s, "TOKEN") {
		t.Error("the token is in what jam publishes")
	}
}

// A program in the project folder must not stand in for a real one, also if
// PATH has an empty entry or a dot, as after "export PATH=$PATH:".
func TestProgramsInTheProject(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q")
	mark := filepath.Join(a.home, "mark")
	for _, n := range []string{"git", "ssh", "jam", "git-remote-odd"} {
		a.write(n, "#!/bin/sh\ntouch '"+mark+"'\n")
		_ = os.Chmod(filepath.Join(a.dir, n), 0o755)
	}
	for _, path := range []string{".:" + os.Getenv("PATH"), ":" + os.Getenv("PATH")} {
		if out, code := a.with([]string{"PATH=" + path}, "start", "ssh://nobody@localhost:1/x.git"); code == 0 || strings.Contains(out, "not installed") {
			t.Errorf("exit %d: %s", code, out)
		}
		if _, err := os.Stat(mark); err == nil {
			t.Fatal("a program from the project folder was started with PATH", path[:5])
		}
	}
}

// Ctrl-C while the project is being copied: nothing goes on in secret, and
// the same command works afterwards.
func TestInterruptedCopy(t *testing.T) {
	t.Parallel()
	hub := hubRepo(t)
	a, b := newPC(t, "tom"), newPC(t, "ben")
	a.git("init", "-q", "-b", "main")
	a.write("a.gd", "1")
	a.git("add", ".")
	a.git("commit", "-qm", "x")
	a.git("push", "-q", hub, "main:jam")
	// A server that takes its time.
	slow := filepath.Join(b.home, "slow")
	if err := os.WriteFile(slow, []byte("#!/bin/sh\necho $$ >> '"+slow+".pids'\n[ -e '"+slow+".go' ] || sleep 40\nexec git-upload-pack \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.home, "gitconfig"), []byte("[remote \"x\"]\n\turl = "+hub+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wrap := filepath.Join(b.home, "bin")
	_ = os.Mkdir(wrap, 0o755)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(filepath.Join(wrap, "git"), []byte("#!/bin/sh\nfor a; do [ \"$a\" = clone ] && exec '"+real+"' -c protocol.version=2 clone -q --upload-pack \"'"+slow+"'\" '"+hub+"' '"+b.dir+"'; done\nexec '"+real+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(b.env(), "PATH="+wrap+":"+os.Getenv("PATH"))
	c := exec.Command(bin, "start", hub, "--name", "ben")
	c.Dir, c.Env = b.dir, env
	var out strings.Builder
	c.Stdout, c.Stderr = &out, &out
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	b.eventuallyQuiet("the copy begins", func() bool { s, _ := os.ReadFile(slow + ".pids"); return len(s) > 1 })
	_ = c.Process.Signal(syscall.SIGINT)
	_ = c.Wait()
	if c.ProcessState.ExitCode() != 130 || !strings.Contains(out.String(), "again") {
		t.Errorf("exit %d: %s", c.ProcessState.ExitCode(), out.String())
	}
	if l, _ := os.ReadDir(b.dir); len(l) > 0 {
		t.Fatal("left behind", l)
	}
	_ = os.WriteFile(slow+".go", nil, 0o644)
	if out, code := b.with([]string{"PATH=" + wrap + ":" + os.Getenv("PATH")}, "start", hub, "--name", "ben"); code != 0 || b.read("a.gd") != "1" {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func (p *pc) eventuallyQuiet(what string, f func() bool) {
	p.t.Helper()
	for i := 0; i < 600; i++ {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.t.Fatal("never happened: ", what)
}

// Being ended is not a yes to the questions.
func TestEndedFormMeansNo(t *testing.T) {
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		if signal.Ignored(sig) { // run with nohup: then jam has to ignore it, too
			continue
		}
		a := newPC(t, "tom")
		a.write("project.godot", "config_version=5\n")
		s := a.screen()
		s.sees("What do the others call you?")
		s.signal(sig)
		s.ends()
		if a.read(".git/HEAD") != "<none>" || a.read(".jam/x") != "<none>" {
			t.Fatal(sig, "started jam", s.text())
		}
	}
}

// With a screen reader everything is plain text, and no question comes that
// makes no sense.
func TestAccessible(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.write("project.godot", "config_version=5\n")
	s := a.screenWith([]string{"ACCESSIBLE=1"})
	s.sees("Branch for the jam")
	s.in("\r")
	s.sees("May Claude Code use jam")
	s.in("n\r")
	s.sees("jam is running")
	s.ends()
	s = a.screenWith([]string{"ACCESSIBLE=1"})
	s.sees("Sync: ")
	s.ends()
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.Contains(s.out.String(), "\x1b") {
		t.Fatalf("%q", s.out.String())
	}
}

// A folder in the project may have the same name as the branch.
func TestFolderNamedLikeTheBranch(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q", "-b", "main")
	a.write("jam/a.gd", "1")
	a.git("add", ".")
	a.git("commit", "-qm", "x")
	a.git("branch", "jam")
	a.write("b.gd", "1")
	a.git("add", ".")
	a.git("commit", "-qm", "y")
	a.jam("start", "--name", "tom")
	if s := a.git("branch", "--show-current"); s != "jam\n" {
		t.Fatal(s)
	}
	for _, onto := range []string{"-x", "a:b", "a b", ""} {
		if out, code := a.try("milestone", "works", "--onto="+onto); onto != "" && (code == 0 || !strings.Contains(out, "name of a branch")) {
			t.Errorf("%q: exit %d: %s", onto, code, out)
		}
	}
}

func TestOptionsWithSpaces(t *testing.T) {
	args, f, err := parseArgs("ask", []string{"Which?", "--options=Big jump|Small", "- a text", "--no option at all"})
	if err != nil || f["options"] != "Big jump|Small" || len(args) != 3 {
		t.Fatal(args, f, err)
	}
}
