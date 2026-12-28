package app

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func release(t *testing.T, tag string, body []byte, lie bool) *httptest.Server {
	name := "jam-" + runtime.GOOS + "-" + runtime.GOARCH
	h := sha256.Sum256(body)
	sum := fmt.Sprintf("%x", h)
	if lie {
		sum = strings.Repeat("0", 64)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/latest":
			http.Redirect(w, r, "/tag/"+tag, http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS"):
			fmt.Fprintf(w, "%s  %s\n", sum, name)
		case strings.HasSuffix(r.URL.Path, "/"+name):
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestUpgradeChecksBeforeItReplaces(t *testing.T) {
	old, v := site, Version
	defer func() { site, Version = old, v }()
	Version = "0.9.9"
	self, _ := os.Executable()
	before, _ := os.ReadFile(self)
	for _, c := range []struct {
		body string
		lie  bool
		want string
	}{{"#!/bin/sh\necho jam 0.10.0\n", true, "checksum"}, {"#!/bin/sh\nexit 1\n", false, "does not run here"}} {
		site = release(t, "v0.10.0", []byte(c.body), c.lie).URL
		if _, err := upgrade(false); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatal(c.want, err)
		}
	}
	if s, err := upgrade(true); err != nil || !strings.Contains(s, "0.10.0 is available") {
		t.Fatal(s, err)
	}
	if now, _ := os.ReadFile(self); string(now) != string(before) {
		t.Fatal("changed although something was wrong")
	}
	if l, _ := filepath.Glob(filepath.Join(filepath.Dir(self), ".jam.new.*")); len(l) > 0 {
		t.Fatal("left behind", l)
	}
	Version = "0.10.0"
	if s, err := upgrade(false); err != nil || !strings.Contains(s, "newest") {
		t.Fatal(s, err)
	}
}

func TestInstaller(t *testing.T) {
	src, _ := filepath.Abs("../../install.sh")
	script, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	prog, _ := os.ReadFile(bin)
	run := func(home string, s *httptest.Server) (string, error) {
		c := exec.Command("sh") // as in: curl ... | sh
		c.Stdin = strings.NewReader(string(script))
		c.Env = []string{"HOME=" + home, "SHELL=/bin/zsh", "PATH=" + os.Getenv("PATH"), "JAM_SITE=" + s.URL + "/download/v1", "no_proxy=127.0.0.1"}
		c.SysProcAttr = noTerminal()
		b, err := c.CombinedOutput()
		return string(b), err
	}
	h := t.TempDir()
	out, err := run(h, release(t, "v1", prog, false))
	if err != nil || !strings.Contains(out, "Installed jam") || !strings.Contains(out, "Nothing was changed") {
		t.Fatal(out, err)
	}
	if _, err := os.Stat(filepath.Join(h, ".zshrc")); err == nil {
		t.Fatal("changed the profile without asking", out)
	}
	h = t.TempDir()
	if out, err = run(h, release(t, "v1", prog, true)); err == nil || !strings.Contains(out, "checksum") {
		t.Fatal(out, err)
	}
	if _, err := os.Stat(filepath.Join(h, ".local/bin/jam")); err == nil {
		t.Fatal("installed a damaged file")
	}
}

func TestAllowClaude(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q")
	a.write(".claude/settings.local.json", `{"permissions":{"allow":["Bash(ls:*)"]},"model":"x"}`)
	a.jam("start", "--name", "tom")
	if s := a.read(".claude/settings.local.json"); strings.Contains(s, "Bash(jam") {
		t.Fatal("allowed without asking", s)
	}
	if s, _ := a.try("doctor"); !strings.Contains(s, "jam setup claude --allow") {
		t.Fatal(s)
	}
	a.jam("setup", "claude", "--allow")
	a.jam("setup", "claude", "--allow")
	s := a.read(".claude/settings.local.json")
	if strings.Count(s, "Bash(jam say:*)") != 1 || strings.Contains(s, "jam run") || strings.Contains(s, "jam set") || strings.Contains(s, "jam:*") || !strings.Contains(s, "hook claude event") {
		t.Fatal(s)
	}
	a.jam("setup", "claude", "--remove")
	if s := a.read(".claude/settings.local.json"); strings.Contains(s, "jam") || !strings.Contains(s, "Bash(ls:*)") {
		t.Fatal(s)
	}
}
