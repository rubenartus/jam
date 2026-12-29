package app

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// "jam run" must be invisible: the same words, exit codes and signals.
func TestRunIsTransparent(t *testing.T) {
	a, _ := two(t)
	a.write("odd.sh", "#!/bin/sh\nfor x; do printf '<%s>' \"$x\"; done\necho\nexit 7\n")
	run := func(script string, more ...string) (string, int, time.Duration) {
		c := exec.Command(bin, append([]string{"run", "sh", "-c", script, "sh"}, more...)...)
		c.Dir, c.Env = a.dir, a.env()
		f, err := pty.StartWithSize(c, &pty.Winsize{Rows: 33, Cols: 77})
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		start := time.Now()
		end := time.AfterFunc(40*time.Second, func() { _ = c.Process.Kill() })
		defer end.Stop()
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
		return out.String(), c.ProcessState.ExitCode(), time.Since(start)
	}
	if out, code, _ := run(`for x; do printf '<%s>' "$x"; done; stty size; exit 7`, "a b", "", "$HOME", "'\"\\", "-x", "--help"); code != 7 || !strings.Contains(out, `<a b><><$HOME><'"\><-x><--help>33 77`) {
		t.Errorf("exit %d: %q", code, out)
	}
	if _, code, _ := run("kill -TERM $$"); code != 143 {
		t.Error("ended by a signal: exit", code)
	}
	// A server that the agent left behind keeps the terminal open.
	if out, code, d := run("echo last words; trap '' HUP; sleep 45 & exit 3"); code != 3 || d > 20*time.Second || !strings.Contains(out, "last words") {
		t.Errorf("waited %s for something in the background, exit %d: %q", d, code, out)
	}
	// All of the output arrives, however much it is.
	if out, _, _ := run("seq 1 200000; echo END"); !strings.Contains(out, "199999\r\n200000\r\nEND") {
		t.Errorf("output is missing: ...%q", out[max(0, len(out)-60):])
	}
}

func TestRunPutsTheTerminalBack(t *testing.T) {
	a, _ := two(t)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT} {
		// A shell around it, as in a real terminal, that looks afterwards.
		c := exec.Command("sh", "-c", `"$0" run sh -c 'echo ready $PPID; exec sleep 30'; echo code $?; stty -a`, bin)
		c.Dir, c.Env = a.dir, a.env()
		f, err := pty.Start(c)
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		b := make([]byte, 4096)
		sent := false
		end := time.AfterFunc(60*time.Second, func() { _ = c.Process.Kill() })
		for {
			n, err := f.Read(b)
			out.Write(b[:n])
			if i := strings.Index(out.String(), "ready "); i >= 0 && !sent && strings.Contains(out.String()[i:], "\n") {
				sent = true
				_ = exec.Command("kill", "-"+map[syscall.Signal]string{syscall.SIGTERM: "TERM", syscall.SIGINT: "INT", syscall.SIGQUIT: "QUIT"}[sig], strings.Fields(out.String()[i:])[1]).Run()
			}
			if err != nil {
				break
			}
		}
		end.Stop()
		_ = c.Wait()
		f.Close()
		// Some versions of stty print one setting per line.
		if s := " " + strings.Join(strings.Fields(out.String()), " ") + " "; !strings.Contains(s, " icanon ") || !strings.Contains(s, " echo ") || !strings.Contains(s, " code ") {
			t.Errorf("%v: %s", sig, s)
		}
	}
}
