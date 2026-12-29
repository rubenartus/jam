package app

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
)

// screen is a person in front of a modern terminal.
type screen struct {
	t    *testing.T
	in   func(string)
	mu   sync.Mutex
	out  strings.Builder
	done chan struct{}
	kill func()

	signal func(os.Signal)
	pid    func() string
}

func (p *pc) screen(args ...string) *screen { return p.screenWith(nil, args...) }

func (p *pc) screenWith(env []string, args ...string) *screen {
	p.t.Helper()
	c := exec.Command(bin, args...)
	c.Dir = p.dir
	for _, e := range p.env() {
		if e != "TERM=dumb" && !strings.HasPrefix(e, "CI=") && !strings.HasPrefix(e, "CODEX") && !strings.HasPrefix(e, "NO_COLOR") {
			c.Env = append(c.Env, e)
		}
	}
	c.Env = append(c.Env, "TERM=xterm-256color", "COLORTERM=truecolor")
	c.Env = append(c.Env, env...)
	f, err := pty.StartWithSize(c, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		p.t.Fatal(err)
	}
	s := &screen{t: p.t, done: make(chan struct{}), in: func(k string) { _, _ = f.WriteString(k) }, kill: func() { _ = c.Process.Kill() }, signal: func(x os.Signal) { _ = c.Process.Signal(x) }, pid: func() string { return strconv.Itoa(c.Process.Pid) }}
	go func() {
		b := make([]byte, 8192)
		for {
			n, err := f.Read(b)
			s.mu.Lock()
			s.out.Write(b[:n])
			s.mu.Unlock()
			if err != nil {
				_ = c.Wait()
				f.Close()
				close(s.done)
				return
			}
		}
	}()
	p.t.Cleanup(s.kill)
	return s
}

func (s *screen) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ansi.Strip(s.out.String())
}

func (s *screen) sees(w string) {
	s.t.Helper()
	for i := 0; i < 200; i++ {
		// The screen is drawn in pieces, spaces may be jumps of the cursor.
		if strings.Contains(strings.ReplaceAll(s.text(), " ", ""), strings.ReplaceAll(w, " ", "")) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.t.Fatalf("never saw %q in\n%s", w, s.text())
}

func (s *screen) ends() {
	s.t.Helper()
	select {
	case <-s.done:
	case <-time.After(30 * time.Second):
		s.t.Fatal("did not end:", s.text())
	}
}

func TestFormsAndLiveView(t *testing.T) {
	t.Parallel()
	hub := hubRepo(t)
	a, b := newPC(t, "tom"), newPC(t, "ben")
	a.git("init", "-q", "-b", "main")
	a.write("a.gd", "1")
	a.git("add", ".")
	a.git("commit", "-qm", "first")
	a.git("remote", "add", "origin", hub)
	a.git("push", "-q", "origin", "main")

	s := a.screen()
	s.sees("What do the others call you?")
	s.in("\x03") // ctrl+c
	s.ends()
	if a.read(".git/jam/config.json") != "<none>" || !strings.Contains(s.text(), "Nothing was changed") {
		t.Fatal("cancelling must change nothing", s.text())
	}

	s = a.screen()
	s.sees("What do the others call you?")
	s.in("\x15tom\r") // ctrl+u: empty the line first
	s.sees("Which branch for the jam?")
	s.in("\r")
	s.sees("May Claude Code use jam")
	s.in("y")
	s.sees("is running in")
	s.sees("The others join with")
	s.ends()
	if x := a.git("branch", "--show-current"); x != "jam\n" {
		t.Fatal(x)
	}
	if !strings.Contains(a.read(".claude/settings.local.json"), "Bash(jam") {
		t.Fatal("the yes for Claude Code got lost")
	}

	b.jam("start", hub, "--name", "ben")
	s = a.screen()
	s.sees("TIMELINE")
	s.sees("in sync")
	s.sees("ben")
	b.jam("ask", "Which jump?", "--options", "Snappy|Floaty")
	s.sees("Which jump?")
	b.write("from_ben.gd", "x")
	s.sees("from_ben.gd")
	b.jam("say", "look at \x1b]0;evil\x07\x1b[31mthis")
	s.sees("look at")
	s.in("a")
	s.sees("Something else")
	s.in("\x1b[B\r") // down, enter
	s.sees("Recorded for")
	b.eventually("the answer", func() bool { return strings.Contains(b.jam("decisions"), "Floaty") })
	s.in("m")
	s.sees("Message")
	s.in("\r")
	time.Sleep(300 * time.Millisecond)
	s.in("hello from the live view\r")
	s.sees("Sent to all")
	b.eventually("the message", func() bool { return strings.Contains(b.jam("inbox"), "hello from the live view") })
	s.in("m")
	time.Sleep(300 * time.Millisecond)
	s.in("\x1b") // esc: back
	time.Sleep(300 * time.Millisecond)
	s.in("q")
	s.ends()
	if !strings.Contains(s.text(), "keeps running in the background") {
		t.Fatal(s.text())
	}
	s.mu.Lock()
	raw := s.out.String()
	s.mu.Unlock()
	if strings.Contains(raw, "\x1b]0;evil") {
		t.Fatal("a message could control the terminal")
	}

	for cmd, want := range map[string]string{"status": "TEAM", "help": "GET GOING", "log": "from_ben.gd", "doctor": "Checkup", "decisions": "Which jump?", "guide": "", "nonsense": "unknown command", "say hi": "Sent to all"} {
		s := a.screen(strings.Fields(cmd)...)
		s.ends()
		if x := s.text(); !strings.Contains(x, want) || strings.Contains(x, "panic") {
			t.Fatal(cmd, x)
		}
	}
}

// Agents and scripts must keep getting the words they know, whatever the
// terminal can do.
func TestPlainForPrograms(t *testing.T) {
	a, _ := two(t)
	if s := a.jam("status"); !strings.HasPrefix(s, "Sync: ") || strings.Contains(s, "\x1b") {
		t.Fatal(s)
	}
	for _, e := range []string{"JAM_AGENT=tom-1", "CLAUDECODE=1", "JAM_PLAIN=1"} {
		c := exec.Command(bin, "status")
		c.Dir, c.Env = a.dir, append(a.env(), "TERM=xterm-256color", e)
		f, err := pty.Start(c)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 1<<16)
		n, _ := f.Read(b)
		_ = c.Wait()
		f.Close()
		if s := string(b[:n]); !strings.HasPrefix(s, "Sync: ") || strings.Contains(s, "\x1b") {
			t.Fatalf("%s: %q", e, s)
		}
	}
}
