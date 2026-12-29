package app

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// setup is a computer on which somebody runs the installer.
type setup07 struct {
	t                *testing.T
	home, tools, sh  string
	script           string
	server           *httptest.Server
	asked            chan string
	uname, cpu, prog string
	extra            []string
	leaveOut         string
}

func newSetup(t *testing.T) *setup07 {
	b, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	s := &setup07{t: t, home: filepath.Join(base, "home of tom"), tools: filepath.Join(base, "tools"), script: string(b), sh: "sh", asked: make(chan string, 1000), uname: "Linux", cpu: "x86_64", prog: "#!/bin/sh\necho jam 1.0.0\n"}
	_ = os.MkdirAll(s.home, 0o755)
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.asked <- path.Base(r.URL.Path)
		if path.Base(r.URL.Path) != "SHA256SUMS" {
			_, _ = w.Write([]byte(s.prog))
			return
		}
		for _, n := range []string{"linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64"} {
			fmt.Fprintf(w, "%x  jam-%s\n", sha256.Sum256([]byte(s.prog)), n)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *setup07) command() *exec.Cmd {
	_ = os.RemoveAll(s.tools)
	_ = os.MkdirAll(s.tools, 0o755)
	// Some of these may be wrappers that pass on to the next one of the same
	// name, so a second folder behind the first holds the last ones found.
	last := s.tools + " 2"
	_ = os.RemoveAll(last)
	_ = os.MkdirAll(last, 0o755)
	for _, n := range strings.Fields("sh cat tr mkdir rm awk cut chmod mv cp grep sed dirname pwd touch curl wget sha256sum shasum openssl perl git env") {
		if strings.Contains(" "+s.leaveOut+" ", " "+n+" ") {
			continue
		}
		for _, d := range filepath.SplitList(os.Getenv("PATH")) {
			p := filepath.Join(d, n)
			if fi, err := os.Stat(p); err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
				continue
			}
			_ = os.Symlink(p, filepath.Join(s.tools, n)) // only works for the first
			_ = os.Remove(filepath.Join(last, n))
			_ = os.Symlink(p, filepath.Join(last, n))
		}
	}
	for n, text := range map[string]string{"uname": "[ \"$1\" = -m ] && echo " + s.cpu + " || echo " + s.uname, "sysctl": "[ -n \"$ROSETTA\" ] && echo 1", "xattr": "exit 1"} {
		_ = os.WriteFile(filepath.Join(s.tools, n), []byte("#!/bin/sh\n"+text+"\n"), 0o755)
	}
	f := strings.Fields(s.sh)
	bin, err := exec.LookPath(f[0])
	if err != nil {
		s.t.Fatal(err)
	}
	c := exec.Command(bin, f[1:]...)
	c.Dir = s.home
	c.Stdin = strings.NewReader(s.script)
	c.Env = append([]string{"HOME=" + s.home, "SHELL=/bin/bash", "PATH=" + s.tools + ":" + last, "JAM_SITE=" + s.server.URL, "no_proxy=127.0.0.1"}, s.extra...)
	return c
}

func (s *setup07) run() (string, int) {
	c := s.command()
	c.SysProcAttr = noTerminal()
	b, _ := c.CombinedOutput()
	return string(b), c.ProcessState.ExitCode()
}

// answer runs it in a terminal, as in: curl ... | sh
func (s *setup07) answer(a string) string {
	c := s.command()
	f, err := pty.StartWithAttrs(c, nil, &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 1})
	if err != nil {
		s.t.Fatal(err)
	}
	defer f.Close()
	end := time.AfterFunc(60*time.Second, func() { _ = c.Process.Kill() })
	defer end.Stop()
	var out strings.Builder
	b := make([]byte, 4096)
	for {
		n, err := f.Read(b)
		out.Write(b[:n])
		if strings.Contains(out.String(), "[Y/n]") && a != "" {
			_, _ = f.WriteString(a)
			a = ""
		}
		if err != nil {
			break
		}
	}
	_ = c.Wait()
	return out.String()
}

func shells() []string {
	l := []string{"sh"}
	for _, x := range []string{"dash", "bash --posix", "busybox sh", "ksh", "zsh --emulate sh"} {
		if _, err := exec.LookPath(strings.Fields(x)[0]); err == nil {
			l = append(l, x)
		}
	}
	return l
}

func TestInstallerCutOff(t *testing.T) {
	t.Parallel()
	s := newSetup(t)
	whole := strings.TrimRight(s.script, "\n")
	for n := 0; n <= len(whole)-len(`main "$@"`); n += 61 {
		s.script = whole[:n]
		s.run()
		if l, _ := os.ReadDir(s.home); len(l) > 0 || len(s.asked) > 0 {
			t.Fatalf("the first %d bytes already did something: %v, ending in %q", n, l, s.script[max(0, n-60):])
		}
	}
}

func TestInstallerKnowsTheComputer(t *testing.T) {
	t.Parallel()
	for _, c := range [][]string{{"Linux", "x86_64", "jam-linux-amd64"}, {"Linux", "aarch64", "jam-linux-arm64"}, {"Darwin", "arm64", "jam-darwin-arm64"}, {"Darwin", "x86_64", "jam-darwin-amd64"}, {"Darwin", "x86_64", "jam-darwin-arm64", "ROSETTA=1"}, {"Linux", "x86_64", "jam-linux-amd64", "ROSETTA=1"}, {"Linux", "riscv64", ""}, {"FreeBSD", "amd64", ""}} {
		s := newSetup(t)
		s.uname, s.cpu, s.extra = c[0], c[1], c[3:]
		out, code := s.run()
		got := ""
		if len(s.asked) > 0 {
			got = <-s.asked
		}
		if got != c[2] || (code == 0) != (c[2] != "") {
			t.Errorf("%v: asked for %q, exit %d: %s", c, got, code, out)
		}
	}
}

func TestInstallerOnOddComputers(t *testing.T) {
	t.Parallel()
	installed := func(s *setup07) bool { _, err := os.Stat(filepath.Join(s.home, ".local/bin/jam")); return err == nil }
	for _, sh := range shells() {
		for _, out := range []string{"", "curl", "sha256sum", "sha256sum shasum", "curl sha256sum shasum"} {
			if strings.Contains(out, "curl") {
				if _, err := exec.LookPath("wget"); err != nil {
					continue
				}
			}
			s := newSetup(t)
			s.sh, s.leaveOut = sh, out
			if text, code := s.run(); code != 0 || !installed(s) {
				t.Errorf("%s without %q: exit %d: %s", sh, out, code, text)
			}
		}
		for _, c := range []struct{ out, want string }{{"curl wget", "curl or wget"}, {"sha256sum shasum openssl", "needed to check"}} {
			if sh == "busybox sh" {
				continue // it can have these programs built in
			}
			s := newSetup(t)
			s.sh, s.leaveOut = sh, c.out
			if text, code := s.run(); code == 0 || !strings.Contains(text, c.want) || installed(s) {
				t.Errorf("%s without %q: exit %d: %s", sh, c.out, code, text)
			}
		}
		bad := func(what, want string, f func(s *setup07)) {
			s := newSetup(t)
			s.sh = sh
			f(s)
			text, code := s.run()
			if code == 0 || !strings.Contains(text, want) {
				t.Errorf("%s, %s: exit %d: %s", sh, what, code, text)
			}
			if l, _ := filepath.Glob(filepath.Join(s.home, ".local/bin/.jam*")); len(l) > 0 {
				t.Errorf("%s, %s: left behind %v", sh, what, l)
			}
		}
		bad("a folder called jam", "is a folder", func(s *setup07) { _ = os.MkdirAll(filepath.Join(s.home, ".local/bin/jam"), 0o755) })
		if os.Getuid() != 0 { // a broken installer would write to /.local
			bad("no home", "HOME is not set", func(s *setup07) { s.extra = []string{"HOME="} })
		}
		bad("a file in the way", "cannot be made", func(s *setup07) { _ = os.WriteFile(filepath.Join(s.home, ".local"), nil, 0o644) })
		bad("a program that does not run", "does not run", func(s *setup07) { s.prog = "#!/bin/sh\nexit 1\n" })
		bad("no server", "did not work", func(s *setup07) { s.server.Close() })
	}
	if runtime.GOOS == "linux" && os.Getuid() != 0 {
		s := newSetup(t)
		_ = os.MkdirAll(filepath.Join(s.home, ".local/bin"), 0o755)
		_ = os.Chmod(filepath.Join(s.home, ".local/bin"), 0o555)
		if text, code := s.run(); code == 0 || !strings.Contains(text, "may not write") {
			t.Error(code, text)
		}
	}
}

func TestInstallerReplacesOnlyItsOwn(t *testing.T) {
	t.Parallel()
	s := newSetup(t)
	d := filepath.Join(s.home, ".local/bin")
	_ = os.MkdirAll(d, 0o755)
	other := filepath.Join(s.home, "my build of jam")
	_ = os.WriteFile(other, []byte("mine"), 0o755)
	_ = os.Symlink(other, filepath.Join(d, "jam"))
	s.script = "umask 0\n" + s.script
	if out, code := s.run(); code != 0 {
		t.Fatal(out)
	}
	if b, _ := os.ReadFile(other); string(b) != "mine" {
		t.Error("wrote through the link")
	}
	fi, err := os.Lstat(filepath.Join(d, "jam"))
	if err != nil || fi.Mode() != 0o755 {
		t.Error(fi.Mode(), err)
	}
}

// The PATH line lands where that shell reads it, once, and works.
func TestInstallerPath(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ shell, uname, have, extra, want string }{
		{"/bin/bash", "Linux", "", "", ".bashrc"},
		{"/bin/bash", "Darwin", "", "", ".bash_profile"},
		{"/bin/bash", "Darwin", ".profile", "", ".profile"},
		{"/bin/zsh", "Darwin", "", "", ".zshrc"},
		{"/bin/zsh", "Linux", "", "ZDOTDIR=%/my zsh", "my zsh/.zshrc"},
		{"/usr/bin/fish", "Linux", "", "", ".config/fish/conf.d/jam.fish"},
		{"/bin/dash", "Linux", "", "", ".profile"},
		{"", "Linux", "", "", ".profile"},
	} {
		s := newSetup(t)
		s.uname = c.uname
		s.extra = []string{"SHELL=" + c.shell}
		if c.extra != "" {
			s.extra = append(s.extra, strings.Replace(c.extra, "%", s.home, 1))
		}
		if c.have != "" {
			_ = os.WriteFile(filepath.Join(s.home, c.have), []byte("# mine"), 0o600)
		}
		out := s.answer("y\n")
		again := s.answer("y\n")
		b, _ := os.ReadFile(filepath.Join(s.home, c.want))
		if n := strings.Count(string(b), ".local/bin"); n != 1 || !strings.Contains(again, "Open a new terminal") || c.have != "" && !strings.HasPrefix(string(b), "# mine\n") {
			t.Errorf("%+v: %d lines in %q\n%s\n%s", c, n, b, out, again)
			continue
		}
		if !strings.HasSuffix(c.want, ".fish") {
			x := exec.Command("sh", "-c", `. "$1"; jam version`, "sh", filepath.Join(s.home, c.want))
			x.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + s.home}
			if o, err := x.CombinedOutput(); err != nil || string(o) != "jam 1.0.0\n" {
				t.Errorf("%+v: %s %v", c, o, err)
			}
		}
	}
	// Settings that cannot be changed are no reason to fail.
	s := newSetup(t)
	_ = os.Mkdir(filepath.Join(s.home, ".bashrc"), 0o755)
	if out := s.answer("y\n"); !strings.Contains(out, "cannot be changed") || !strings.Contains(out, "Next:") {
		t.Error(out)
	}
	s = newSetup(t)
	if out := s.answer("n\n"); !strings.Contains(out, "Nothing was changed") {
		t.Error(out)
	}
	if _, err := os.Stat(filepath.Join(s.home, ".bashrc")); err == nil {
		t.Error("changed it all the same")
	}
}
