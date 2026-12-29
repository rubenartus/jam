package gitx

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestErrorsHideTokens(t *testing.T) {
	for in, want := range map[string]string{
		"fatal: could not read Password for 'https://ghp_abc@github.com': no": "fatal: could not read Password for 'https://github.com': no",
		"To https://u:p@ss@host.org/x.git rejected":                           "To https://host.org/x.git rejected",
		"ssh://git:pw@host/x":     "ssh://git@host/x",
		"ssh://git@host/x":        "ssh://git@host/x",
		"git@github.com:you/x":    "git@github.com:you/x",
		"see https://a.b/c?d=e@f": "see https://a.b/c?d=e@f",
	} {
		if s := (&Err{Args: []string{"x"}, Stderr: in}).Error(); s != "git x: "+want {
			t.Errorf("%s became %s", in, s)
		}
	}
}

// Whoever starts jam from a git hook or alias passes on settings that are
// only meant for that one command. The background process would keep them.
func TestForeignEnvironment(t *testing.T) {
	d := t.TempDir()
	if _, err := Exec(d, Opt{}, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"GIT_AUTHOR_DATE": "@86400 +0000", "GIT_COMMITTER_DATE": "@86400 +0000", "GIT_CONFIG": "/nowhere", "GIT_CONFIG_PARAMETERS": "'user.name=wrong'", "GIT_TRACE_SETUP": "1", "GIT_TRACE2": "1", "GIT_SHALLOW_FILE": "/nowhere", "GIT_ATTR_SOURCE": "nothing"} {
		t.Setenv(k, v)
	}
	if _, err := Exec(d, Opt{}, "config", "user.name", "right"); err != nil {
		t.Fatal(err)
	}
	if s, err := Exec(d, Opt{}, "config", "--get", "user.name"); strings.TrimSpace(s) != "right" {
		t.Error(s, err)
	}
	if _, err := Exec(d, Opt{Env: []string{"GIT_AUTHOR_EMAIL=x", "GIT_COMMITTER_EMAIL=x"}}, "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "x"); err != nil {
		t.Fatal(err)
	}
	if s, err := Exec(d, Opt{}, "log", "-1", "--format=%at %ct"); strings.Contains(s, "86400") {
		t.Error("commits get a wrong time", s, err)
	}
	if _, err := Exec(d, Opt{}, "rev-parse", "--verify", "nothing"); err == nil || strings.Contains(err.Error(), "trace") || strings.Contains(err.Error(), "setup:") {
		t.Error(err)
	}
}

func TestAbortEndsWhatRuns(t *testing.T) {
	defer func() { running.off = false }()
	d := t.TempDir()
	mark := filepath.Join(d, "mark")
	got := make(chan error, 1)
	go func() {
		_, err := Exec(d, Opt{}, "-c", "alias.slow=!echo $$ > mark; exec sleep 60", "slow")
		got <- err
	}()
	for i := 0; ; i++ {
		if b, _ := os.ReadFile(mark); len(b) > 1 {
			break
		}
		if i > 1000 {
			t.Fatal("did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	Abort()
	select {
	case err := <-got:
		if err == nil {
			t.Fatal("ended well?")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running")
	}
	b, _ := os.ReadFile(mark)
	for i := 0; ; i++ {
		s, _ := exec.Command("ps", "-o", "stat=", "-p", strings.TrimSpace(string(b))).Output()
		if s := strings.TrimSpace(string(s)); s == "" || s[0] == 'Z' {
			break
		}
		if i > 300 {
			t.Fatal("its helper is still running")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := Exec(d, Opt{}, "version"); err == nil {
		t.Fatal("started something new")
	}
}
