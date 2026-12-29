package app

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests run the real program: two or three folders stand for as many
// computers, each with its own background process.

var bin string

func TestMain(m *testing.M) {
	d, err := os.MkdirTemp("", "jam-e2e-")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(d, "jam bin", "jam") // a space in the path on purpose
	out, err := exec.Command("go", "build", "-ldflags", "-X jam/internal/app.Version=test", "-o", bin, "../../cmd/jam").CombinedOutput()
	if err != nil {
		fmt.Println(string(out))
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}

type pc struct {
	t         *testing.T
	dir, home string
	as        string
}

func (p *pc) env() []string {
	var e []string
	for _, x := range os.Environ() {
		if !strings.HasPrefix(x, "CLAUDE") && !strings.HasPrefix(x, "JAM_") && !strings.HasPrefix(x, "GIT_") {
			e = append(e, x)
		}
	}
	return append(e, "HOME="+p.home, "GIT_CONFIG_GLOBAL="+filepath.Join(p.home, "gitconfig"), "GIT_CONFIG_NOSYSTEM=1", "TERM=dumb")
}

func (p *pc) try(args ...string) (string, int) {
	p.t.Helper()
	c := exec.Command(bin, args...)
	c.Dir = p.dir
	c.Env = p.env()
	if p.as != "" {
		c.Env = append(c.Env, "JAM_AGENT="+p.as)
	}
	b, err := c.CombinedOutput()
	code := 0
	if x, ok := err.(*exec.ExitError); ok {
		code = x.ExitCode()
	} else if err != nil {
		p.t.Fatal(err)
	}
	return string(b), code
}

func (p *pc) jam(args ...string) string {
	p.t.Helper()
	s, code := p.try(args...)
	if code != 0 {
		p.t.Fatalf("jam %v: exit %d\n%s", args, code, s)
	}
	return s
}

func (p *pc) git(args ...string) string {
	p.t.Helper()
	c := exec.Command("git", args...)
	c.Dir = p.dir
	c.Env = append(p.env(), "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@x", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@x")
	b, err := c.CombinedOutput()
	if err != nil {
		p.t.Fatalf("git %v: %v\n%s", args, err, b)
	}
	return string(b)
}

func (p *pc) write(f, s string) {
	p.t.Helper()
	f = filepath.Join(p.dir, f)
	_ = os.MkdirAll(filepath.Dir(f), 0o755)
	if err := os.WriteFile(f, []byte(s), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pc) read(f string) string {
	b, err := os.ReadFile(filepath.Join(p.dir, f))
	if err != nil {
		return "<none>"
	}
	return string(b)
}

func (p *pc) eventually(what string, f func() bool) {
	p.t.Helper()
	for i := 0; i < 300; i++ {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	s, _ := p.try("status")
	l, _ := p.try("logs")
	p.t.Fatalf("never happened: %s\n%s\n%s", what, s, l)
}

func (p *pc) wants(f, s string) {
	p.t.Helper()
	p.eventually(f+" = "+s, func() bool { return p.read(f) == s })
}

// hook plays an agent program calling its hooks.
func (p *pc) hook(kind, session, event string, extra map[string]any) map[string]any {
	p.t.Helper()
	in := map[string]any{"hook_event_name": event, "session_id": session, "cwd": p.dir}
	for k, v := range extra {
		in[k] = v
	}
	b, _ := json.Marshal(in)
	c := exec.Command(bin, "hook", kind, "event")
	c.Dir = p.dir
	c.Env = p.env()
	c.Stdin = strings.NewReader(string(b))
	out, err := c.Output()
	if err != nil {
		p.t.Fatalf("hook %s: %v", event, err)
	}
	m := map[string]any{}
	if len(strings.TrimSpace(string(out))) > 0 {
		if err := json.Unmarshal(out, &m); err != nil {
			p.t.Fatalf("hook %s printed %q", event, out)
		}
	}
	return m
}

func ctx(m map[string]any) string {
	h, _ := m["hookSpecificOutput"].(map[string]any)
	s, _ := h["additionalContext"].(string)
	return s
}

func denied(m map[string]any) string {
	h, _ := m["hookSpecificOutput"].(map[string]any)
	if h["permissionDecision"] != "deny" {
		return ""
	}
	return h["permissionDecisionReason"].(string)
}

func (p *pc) edit(session, f string) map[string]any {
	return p.hook("claude", session, "PreToolUse", map[string]any{"tool_name": "Edit", "tool_input": map[string]any{"file_path": filepath.Join(p.dir, f)}})
}

func (p *pc) edited(session, f, s string) string {
	p.t.Helper()
	p.write(f, s)
	return ctx(p.hook("claude", session, "PostToolUse", map[string]any{"tool_name": "Edit", "tool_input": map[string]any{"file_path": filepath.Join(p.dir, f)}}))
}

func newPC(t *testing.T, name string) *pc {
	t.Helper()
	base := t.TempDir()
	p := &pc{t: t, dir: filepath.Join(base, name+" game"), home: filepath.Join(base, "home")}
	_ = os.MkdirAll(p.dir, 0o755)
	_ = os.MkdirAll(filepath.Join(p.home, ".claude"), 0o755)
	t.Cleanup(func() { p.try("stop") })
	return p
}

func hubRepo(t *testing.T) string {
	d := filepath.Join(t.TempDir(), "hub.git")
	if b, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", d).CombinedOutput(); err != nil {
		t.Fatal(string(b))
	}
	return d
}

func two(t *testing.T) (*pc, *pc) {
	t.Helper()
	t.Parallel()
	r := hubRepo(t)
	a, b := newPC(t, "tom"), newPC(t, "ben")
	a.write("project.godot", "config_version=5\n")
	a.write("player.gd", "1\n2\n3\n4\n5\n6\n7\n")
	a.jam("start", r, "--name", "Tom")
	b.jam("start", r, "--name", "Ben")
	return a, b
}

func TestStartAndSync(t *testing.T) {
	a, b := two(t)
	b.wants("player.gd", "1\n2\n3\n4\n5\n6\n7\n")
	b.write("enemy.gd", "boo\n")
	a.wants("enemy.gd", "boo\n")
	if !strings.Contains(a.read("addons/jam/jam_3.gd"), "EditorPlugin") || !strings.Contains(b.read("project.godot"), "addons/jam/plugin.cfg") {
		t.Fatal("no plugin")
	}
	a.eventually("a clean git status", func() bool { return a.git("status", "--porcelain") == "" })
	a.eventually("ben is online", func() bool { return strings.Contains(a.jam("status"), "ben: online") })
	a.jam("doctor")
	if out := a.jam("start"); !strings.Contains(out, "already running") {
		t.Fatal(out)
	}
	if out := b.jam("stop"); !strings.Contains(out, "stopped") {
		t.Fatal(out)
	}
	if out, code := b.try("status"); code == 0 || !strings.Contains(out, "jam start") {
		t.Fatal(out)
	}
	a.eventually("ben is offline", func() bool { return strings.Contains(a.jam("status"), "ben: offline") })
	b.write("late.gd", "late\n")
	b.jam("start")
	a.wants("late.gd", "late\n")
}

func TestClaimHoldsBackOnce(t *testing.T) {
	a, b := two(t)
	br := ctx(a.hook("claude", "sA", "SessionStart", map[string]any{"source": "startup"}))
	if !strings.Contains(br, "You are tom-1") || !strings.Contains(br, "jam claim") {
		t.Fatal(br)
	}
	b.hook("claude", "sB", "SessionStart", nil)
	a.as = "tom-1"
	a.jam("claim", "player.gd", "wall jump", "--for", "10m")
	b.eventually("claim arrives", func() bool { return strings.Contains(b.jam("status"), "wall jump") })
	if d := denied(b.edit("sB", "player.gd")); !strings.Contains(d, "tom-1 is working on player.gd: wall jump") {
		t.Fatal(d)
	}
	if d := denied(b.edit("sB", "player.gd")); d != "" {
		t.Fatal("held back twice", d)
	}
	if d := denied(b.edit("sB", "other.gd")); d != "" {
		t.Fatal(d)
	}
	a.jam("release")
	b.eventually("released", func() bool { return !strings.Contains(b.jam("status"), "claim k1") })
	// Codex patches name their files inside the patch.
	a.jam("claim", "levels/", "level 2")
	b.eventually("claim arrives", func() bool { return strings.Contains(b.jam("status"), "level 2") })
	m := b.hook("codex", "cx", "PreToolUse", map[string]any{"tool_name": "apply_patch", "tool_input": map[string]any{"command": "*** Begin Patch\n*** Update File: levels/two.tscn\n@@\n*** End Patch"}})
	if d := denied(m); !strings.Contains(d, "level 2") {
		t.Fatal(d)
	}
}

func TestNewsIsInjectedOnce(t *testing.T) {
	a, b := two(t)
	a.hook("claude", "sA", "SessionStart", nil)
	b.hook("claude", "sB", "SessionStart", nil)
	b.as = "ben-1"
	b.jam("intent", "tuning enemies")
	b.edit("sB", "enemy.gd")
	b.edited("sB", "enemy.gd", "x\n")
	a.wants("enemy.gd", "x\n")
	var got string
	a.eventually("news", func() bool {
		got = ctx(a.hook("claude", "sA", "UserPromptSubmit", map[string]any{"prompt": "hi"}))
		return got != ""
	})
	if !strings.Contains(got, "CHANGED by ben-1 (working on: tuning enemies): enemy.gd (new)") {
		t.Fatal(got)
	}
	if s := ctx(a.hook("claude", "sA", "UserPromptSubmit", nil)); s != "" {
		t.Fatal("told twice", s)
	}
	b.eventually("tom-1 is known", func() bool { return strings.Contains(b.jam("status"), "tom-1") })
	b.jam("say", "--to", "tom-1", "is the jump done?")
	a.eventually("message", func() bool {
		got = ctx(a.hook("claude", "sA", "PostToolUse", map[string]any{"tool_name": "Read"}))
		return strings.Contains(got, "MESSAGE from ben-1") && strings.Contains(got, "is the jump done?")
	})
	if out, code := b.try("say", "--to", "bob", "x"); code == 0 || !strings.Contains(out, `nobody is called "bob"`) {
		t.Fatal(out)
	}
}

// wake starts the background hook the way Claude Code does.
func (p *pc) wake(session string) (*exec.Cmd, *strings.Builder) {
	c := exec.Command(bin, "hook", "claude", "wake")
	c.Dir, c.Env = p.dir, p.env()
	c.Stdin = strings.NewReader(fmt.Sprintf(`{"hook_event_name":"Stop","session_id":%q,"cwd":%q}`, session, p.dir))
	var e strings.Builder
	c.Stderr = &e
	if err := c.Start(); err != nil {
		p.t.Fatal(err)
	}
	return c, &e
}

func exitCode(t *testing.T, c *exec.Cmd) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
		return c.ProcessState.ExitCode()
	case <-time.After(20 * time.Second):
		_ = c.Process.Kill()
		t.Fatal("the waiting hook never came back")
	}
	return -1
}

func TestIdleAgentIsWoken(t *testing.T) {
	a, b := two(t)
	a.hook("claude", "sA", "SessionStart", nil)
	b.hook("claude", "sB", "SessionStart", nil)
	b.as = "ben-1"
	w1, _ := a.wake("sA")
	time.Sleep(300 * time.Millisecond)
	w2, err2 := a.wake("sA") // a newer one replaces it without waking anybody
	if c := exitCode(t, w1); c != 0 {
		t.Fatal("replaced waiter exit", c)
	}
	b.write("boring.gd", "1\n") // ordinary changes do not wake anyone
	a.wants("boring.gd", "1\n")
	time.Sleep(500 * time.Millisecond)
	if w2.ProcessState != nil {
		t.Fatal("woken by a file change")
	}
	b.eventually("tom known", func() bool { return strings.Contains(b.jam("status"), "tom-1") })
	b.jam("say", "--to", "tom", "need you")
	if c := exitCode(t, w2); c != 2 || !strings.Contains(err2.String(), "need you") {
		t.Fatal(c, err2.String())
	}
	// Prompting cancels the waiter: the agent is awake anyway.
	w3, _ := a.wake("sA")
	time.Sleep(300 * time.Millisecond)
	a.hook("claude", "sA", "UserPromptSubmit", nil)
	if c := exitCode(t, w3); c != 0 {
		t.Fatal(c)
	}
	// It survives a restart of the background process.
	w4, err4 := a.wake("sA")
	time.Sleep(300 * time.Millisecond)
	a.jam("stop")
	a.jam("start")
	b.jam("say", "--to", "tom-1", "still there?")
	if c := exitCode(t, w4); c != 2 || !strings.Contains(err4.String(), "still there?") {
		t.Fatal(c, err4.String())
	}
}

func TestConflictFromStartToEnd(t *testing.T) {
	a, b := two(t)
	a.hook("claude", "sA", "SessionStart", nil)
	b.hook("claude", "sB", "SessionStart", nil)
	a.as, b.as = "tom-1", "ben-1"
	a.jam("intent", "higher jump")
	b.jam("intent", "wall jump")
	b.jam("pause")
	a.edit("sA", "player.gd")
	a.edited("sA", "player.gd", "1\n2\n3\nTOM\n5\n6\n7\n")
	a.jam("sync")
	b.edit("sB", "player.gd")
	b.edited("sB", "player.gd", "1\n2\n3\nBEN\n5\n6\n7\n")
	b.as = ""
	b.jam("resume")
	stop := b.hook("claude", "sB", "Stop", nil)
	r, _ := stop["reason"].(string)
	for _, w := range []string{"CONFLICT c1-ben in player.gd", "both sides changed the same lines", "ben-1 (working on: wall jump)", "tom-1 (working on: higher jump)", "jam resolve c1-ben"} {
		if !strings.Contains(r, w) {
			t.Fatalf("missing %q in %s", w, r)
		}
	}
	a.wants("player.gd", "1\n2\n3\nTOM\n5\n6\n7\n")
	var got string
	a.eventually("tom hears of it", func() bool {
		got += ctx(a.hook("claude", "sA", "UserPromptSubmit", nil))
		return strings.Contains(got, "ben-1 is combining both")
	})
	if d := denied(a.edit("sA", "player.gd")); !strings.Contains(d, "resolving a conflict") {
		t.Fatal(d)
	}
	if s := b.hook("claude", "sB", "Stop", map[string]any{"stop_hook_active": true}); len(s) != 0 {
		t.Fatal("endless loop", s)
	}
	if s, _ := b.hook("claude", "sB", "Stop", nil)["reason"].(string); !strings.Contains(s, "still open") {
		t.Fatal("no reminder", s)
	}
	if out, code := b.try("resolve", "c1"); code == 0 {
		t.Fatal(out)
	}
	b.write("player.gd", "1\n2\n3\nTOM+BEN\n5\n6\n7\n")
	b.jam("resolve", "c1", "--note", "both jumps kept")
	a.wants("player.gd", "1\n2\n3\nTOM+BEN\n5\n6\n7\n")
	a.eventually("tom hears it is resolved", func() bool {
		return strings.Contains(ctx(a.hook("claude", "sA", "UserPromptSubmit", nil)), "both jumps kept")
	})
	if out := a.jam("conflicts"); !strings.Contains(out, "No open") {
		t.Fatal(out)
	}
}

func TestDecision(t *testing.T) {
	a, b := two(t)
	a.hook("claude", "sA", "SessionStart", nil)
	b.hook("claude", "old", "SessionStart", nil)
	b.hook("claude", "sB", "UserPromptSubmit", nil) // Ben talks to this one
	a.as = "tom-1"
	a.eventually("ben known", func() bool { return strings.Contains(a.jam("status"), "ben-2") })
	out := a.jam("ask", "How high?", "--options", "3 tiles|4 tiles", "--context", "Level 1 is built for 3")
	if !strings.Contains(out, "ask your own human (tom)") {
		t.Fatal(out)
	}
	w, e := b.wake("sB")
	if c := exitCode(t, w); c != 2 || !strings.Contains(e.String(), "DECISION d1-tom needed from your human (ben)") || !strings.Contains(e.String(), "3 tiles | 4 tiles") {
		t.Fatal(c, e.String())
	}
	if s := ctx(b.hook("claude", "old", "UserPromptSubmit", nil)); strings.Contains(s, "DECISION") {
		t.Fatal("both agents were asked")
	}
	a.jam("answer", "d1", "4 tiles")
	b.as = "ben-2"
	b.jam("answer", "d1-tom", "3 tiles.")
	var got string
	a.eventually("different answers", func() bool {
		got += ctx(a.hook("claude", "sA", "PostToolUse", map[string]any{"tool_name": "Read"}))
		return strings.Contains(got, "ANSWERS DIFFER")
	})
	b.jam("answer", "d1", "4 Tiles")
	a.eventually("decided", func() bool {
		got += ctx(a.hook("claude", "sA", "PostToolUse", map[string]any{"tool_name": "Read"}))
		return strings.Contains(got, "DECIDED d1-tom")
	})
	b.eventually("ben hears it", func() bool {
		return strings.Contains(b.jam("decisions"), "decided")
	})
	if out, code := b.try("decide", "d1", "x"); code == 0 {
		t.Fatal(out)
	}
}

func TestUnsavedSceneInGodot(t *testing.T) {
	a, b := two(t)
	sc := "[gd_scene format=3]\n\n[node name=\"L\" type=\"Node2D\"]\n"
	a.write("l.tscn", sc)
	b.wants("l.tscn", sc)
	b.hook("claude", "sB", "SessionStart", nil)
	a.hook("claude", "sA", "SessionStart", nil)
	r, _ := loadRunningAt(b.dir)
	c := &Client{run: r, hc: httpClient()}
	stop := make(chan bool)
	unsaved := make(chan []string, 1)
	unsaved <- []string{"res://l.tscn"}
	changed := make(chan string, 100)
	go func() { // the plugin
		cur := []string{}
		since := 0.0
		for {
			select {
			case <-stop:
				return
			case cur = <-unsaved:
			default:
			}
			out, err := c.post("/api/editor", map[string]any{"scene": "res://l.tscn", "selected": []string{"P"}, "unsaved": cur, "since": since}, time.Second)
			if err == nil {
				var m map[string]any
				_ = json.Unmarshal(out, &m)
				since, _ = m["next"].(float64)
				for _, x := range m["changed"].([]any) {
					changed <- x.(string)
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	defer close(stop)
	a.eventually("tom sees ben's editor", func() bool { return strings.Contains(a.jam("status"), "unsaved: l.tscn") })
	if d := denied(b.edit("sB", "l.tscn")); !strings.Contains(d, "unsaved changes") || !strings.Contains(d, "Ctrl+S") {
		t.Fatal(d)
	}
	if d := denied(a.edit("sA", "l.tscn")); !strings.Contains(d, "ben has l.tscn open in Godot with unsaved changes") {
		t.Fatal(d)
	}
	a.write("l.tscn", sc+"\n[node name=\"Tom\" type=\"Node2D\" parent=\".\"]\n")
	a.write("x.gd", "x")
	b.wants("x.gd", "x")
	b.eventually("shown as waiting", func() bool { return strings.Contains(b.jam("status"), "Held back: l.tscn") })
	if b.read("l.tscn") != sc {
		t.Fatal("overwritten")
	}
	b.write("l.tscn", sc+"\n[node name=\"Ben\" type=\"Node2D\" parent=\".\"]\n")
	unsaved <- nil
	b.eventually("both nodes", func() bool { s := b.read("l.tscn"); return strings.Contains(s, "Tom") && strings.Contains(s, "Ben") })
	a.eventually("both nodes", func() bool { s := a.read("l.tscn"); return strings.Contains(s, "Tom") && strings.Contains(s, "Ben") })
	b.eventually("editor told to reload", func() bool {
		for len(changed) > 0 {
			if <-changed == "res://l.tscn" {
				return true
			}
		}
		return false
	})
}

func TestRiskyGit(t *testing.T) {
	a, _ := two(t)
	a.hook("claude", "s", "SessionStart", nil)
	run := func(cmd string) string {
		return denied(a.hook("claude", "s", "PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": cmd}}))
	}
	for _, c := range []string{"git stash", "cd x && git reset --hard HEAD~1", "git checkout main", "git checkout -- .", "git clean -fd", "git pull --rebase", "git -C . rebase main", "git push --force"} {
		if run(c) == "" {
			t.Errorf("not noticed: %s", c)
		}
		if run(c) != "" {
			t.Errorf("not allowed the second time: %s", c)
		}
	}
	for _, c := range []string{"git status", "git log --stat", "git diff HEAD~2", "echo git", "ls stash", "git show HEAD:a.gd", "git checkout -- a.gd b.gd"} {
		if d := run(c); d != "" {
			t.Errorf("wrongly stopped: %s", c)
		}
	}
}

func TestHooksNeverGetInTheWay(t *testing.T) {
	a, _ := two(t)
	a.jam("stop")
	for _, in := range []string{"", "{", "null", `{"session_id":"x"}`, `{"hook_event_name":"PreToolUse","session_id":"x","cwd":"/nowhere"}`} {
		for _, w := range []string{"event", "wake"} {
			c := exec.Command(bin, "hook", "claude", w)
			c.Dir, c.Env, c.Stdin = a.dir, a.env(), strings.NewReader(in)
			if out, err := c.CombinedOutput(); err != nil || len(out) > 0 {
				t.Fatalf("%q: %v %s", in, err, out)
			}
		}
	}
	// Stopped on purpose: a new session must not start it again.
	if m := a.hook("claude", "x", "SessionStart", nil); len(m) != 0 {
		t.Fatal(m)
	}
	a.jam("start")
	r, _ := loadRunningAt(a.dir)
	_ = syscall.Kill(r.PID, syscall.SIGKILL)
	time.Sleep(200 * time.Millisecond)
	// Crashed: the next session brings it back.
	if m := a.hook("claude", "x", "SessionStart", nil); !strings.Contains(ctx(m), "You are tom-1") {
		t.Fatal(m)
	}
}

func TestSettingsFileSurvives(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q")
	a.write(".claude/settings.local.json", `{"permissions":{"allow":["Bash(ls)"]},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`)
	a.jam("start", "--name", "tom")
	a.jam("setup", "claude")
	s := a.read(".claude/settings.local.json")
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) != nil || !strings.Contains(s, "say done") || !strings.Contains(s, "Bash(ls)") || strings.Count(s, "claude wake") != 1 || !strings.Contains(s, `"asyncRewake": true`) {
		t.Fatal(s)
	}
	if out := a.git("status", "--porcelain"); out != "" {
		t.Fatal("hooks would be shared:", out)
	}
	a.jam("setup", "claude", "--remove")
	if s = a.read(".claude/settings.local.json"); strings.Contains(s, " hook claude") || !strings.Contains(s, "say done") {
		t.Fatal(s)
	}
	a.write(".claude/settings.local.json", `{broken`)
	if out, code := a.try("setup", "claude"); code == 0 || a.read(".claude/settings.local.json") != "{broken" {
		t.Fatal(out)
	}
}

func TestJoiningAnExistingProject(t *testing.T) {
	t.Parallel()
	r := hubRepo(t)
	a, b := newPC(t, "tom"), newPC(t, "ben")
	for _, p := range []*pc{a, b} {
		p.git("init", "-q", "-b", "main")
		p.git("remote", "add", "origin", r)
	}
	a.write("game.gd", "1\n")
	a.git("add", "-A")
	a.git("commit", "-qm", "first")
	a.git("push", "-q", "origin", "main")
	b.git("pull", "-q", "origin", "main")
	a.write("game.gd", "1\n2\n") // uncommitted work comes along
	a.jam("start", "--name", "tom")
	b.write("own.gd", "mine\n")
	b.jam("start", "--name", "tom") // the same name twice
	b.wants("game.gd", "1\n2\n")
	a.wants("own.gd", "mine\n")
	if s := b.jam("status"); !strings.Contains(s, "tom2 (this computer)") {
		t.Fatal(s)
	}
	if s := a.git("log", "--format=%s", "main"); s != "first\n" {
		t.Fatal("main was touched", s)
	}
	// A folder with something else in it must not be mixed in.
	c := newPC(t, "kim")
	c.write("different.gd", "x")
	if out, code := c.try("start", r+"-nope"); code == 0 || !strings.Contains(out, "could not reach") {
		t.Fatal(out)
	}
	if out, code := c.try("start", r); code == 0 || !strings.Contains(out, "empty folder") {
		t.Fatal(out)
	}
	// The end of the jam.
	a.jam("finish", "-m", "Our game", "--push", "--without-jam")
	if s := a.git("log", "--format=%s", "origin/main"); s != "Our game\nfirst\n" {
		t.Fatal(s)
	}
	if s := a.git("ls-tree", "-r", "--name-only", "main"); strings.Contains(s, ".jam/") || !strings.Contains(s, "own.gd") {
		t.Fatal(s)
	}
}

func TestDashboard(t *testing.T) {
	a, b := two(t)
	a.write(".jam/widgets/ideas.md", "---\ntitle: Ideas\nsize: wdie\n---\n- [ ] hook\n")
	b.eventually("widget arrives", func() bool { return strings.Contains(b.jam("dashboard"), "Ideas (.jam/widgets/ideas.md)") })
	if s := b.jam("dashboard"); !strings.Contains(s, "size: wdie is unknown") {
		t.Fatal(s)
	}
	b.write(".jam/local/widgets/mine.html", "<!--\ntitle: Mine\n-->\n<script>jam.onUpdate(()=>{})</script>")
	r, _ := loadRunningAt(b.dir)
	get := func(path, host string) (int, string, string) {
		c := exec.Command("curl", "-s", "-i", "--noproxy", "*", "-H", "Host: "+host, "--path-as-is", fmt.Sprintf("http://127.0.0.1:%d%s", r.Port, path))
		o, _ := c.Output()
		code := 0
		fmt.Sscanf(string(o), "HTTP/1.1 %d", &code)
		h, body, _ := strings.Cut(string(o), "\r\n\r\n")
		return code, h, body
	}
	if c, h, body := get("/w/local/mine.html", "localhost"); c != 200 || !strings.Contains(h, "sandbox allow-scripts") || !strings.Contains(body, "jam.onUpdate(()") {
		t.Fatal(c, h, body)
	}
	b.write("shot.png", "png")
	if c, _, body := get("/files/shot.png", "localhost"); c != 200 || body != "png" {
		t.Fatal(c)
	}
	for _, p := range []string{"/files/player.gd", "/files/../../../etc/passwd", "/files/.git/config", "/files/%2e%2e/x.png", "/w/shared/../../x", "/api/run"} {
		if c, _, _ := get(p, "localhost"); c == 200 {
			t.Fatal("open:", p)
		}
	}
	if c, _, _ := get("/", "evil.example"); c != 403 {
		t.Fatal("foreign host name accepted", c)
	}
	if _, err := (&Client{run: Running{Port: r.Port, Token: "wrong"}, hc: httpClient()}).post("/api/run", Req{Cmd: "pause"}, time.Second); err == nil {
		t.Fatal("wrong token accepted")
	}
	if a.jam("stop"); strings.Contains(b.read(".git/info/exclude"), ".jam/local") == false {
		t.Fatal("local widgets would be shared")
	}
	if s := b.git("ls-files", ".jam"); strings.Contains(s, "local") {
		t.Fatal(s)
	}
}

func TestCheckCommand(t *testing.T) {
	a, b := two(t)
	b.hook("claude", "sB", "SessionStart", nil)
	b.jam("set", "check", "! grep -q BROKEN player.gd || { echo player is broken; exit 3; }")
	a.write("player.gd", "BROKEN\n")
	var got string
	b.eventually("check fails", func() bool {
		got += ctx(b.hook("claude", "sB", "UserPromptSubmit", nil))
		return strings.Contains(got, "CHECK FAILED") && strings.Contains(got, "player is broken")
	})
	a.write("player.gd", "fine\n")
	b.eventually("check passes", func() bool {
		got += ctx(b.hook("claude", "sB", "UserPromptSubmit", nil))
		return strings.Contains(got, "passes again")
	})
}

func TestThreeAgentsOneFolder(t *testing.T) {
	a, _ := two(t)
	a.hook("claude", "one", "SessionStart", nil)
	a.hook("claude", "two", "SessionStart", nil)
	a.as = "tom-1"
	a.jam("claim", "player.gd", "jump")
	if d := denied(a.edit("two", "player.gd")); !strings.Contains(d, "tom-1 is working on player.gd") {
		t.Fatal(d)
	}
	a.jam("say", "hello all")
	if s := ctx(a.hook("claude", "two", "UserPromptSubmit", nil)); !strings.Contains(s, "hello all") {
		t.Fatal(s)
	}
	a.hook("claude", "one", "SessionEnd", nil)
	a.as = ""
	if s := a.jam("status"); strings.Contains(s, "claim k1") {
		t.Fatal("a finished session keeps its claim", s)
	}
	// Its name is free again.
	a.as = ""
	if s := ctx(a.hook("claude", "three", "SessionStart", nil)); !strings.Contains(s, "You are tom-1") {
		t.Fatal(s)
	}
}

func TestWrongUse(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"status"}, 1, "jam start"},
		{[]string{"lock"}, 2, "jam claim"},
		{[]string{"say", "--too", "x"}, 2, "--to"},
		{[]string{"guide", "nope"}, 2, "widgets"},
		{[]string{"join"}, 2, "where to"},
		{[]string{"claim", "--help"}, 0, "--for VALUE"},
		{[]string{"guide", "widgets"}, 0, "front"},
		{nil, 0, "GET GOING"},
	} {
		out, code := a.try(c.args...)
		if code != c.code || !strings.Contains(out, c.want) && c.want != "front" {
			t.Errorf("jam %v: %d %s", c.args, code, out)
		}
	}
}

// The same over a real network protocol, with three computers at once.
func TestOverTheNetwork(t *testing.T) {
	t.Parallel()
	r := hubRepo(t)
	port := 20000 + os.Getpid()%20000
	g := exec.Command("git", "daemon", "--reuseaddr", "--export-all", "--enable=receive-pack", "--listen=127.0.0.1", fmt.Sprintf("--port=%d", port), "--base-path="+filepath.Dir(r))
	g.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := g.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-g.Process.Pid, syscall.SIGKILL); _ = g.Wait() })
	u := fmt.Sprintf("git://127.0.0.1:%d/hub.git", port)
	time.Sleep(500 * time.Millisecond)
	ps := []*pc{newPC(t, "tom"), newPC(t, "ben"), newPC(t, "kim")}
	for i, p := range ps {
		if i == 0 {
			p.write("a.gd", "1\n")
		}
		p.jam("start", u, "--name", []string{"tom", "ben", "kim"}[i], "--poll", "0.5")
	}
	for round := 0; round < 4; round++ {
		for i, p := range ps {
			p.write(fmt.Sprintf("r%d-%d.gd", round, i), "x\n") // everyone uploads at the same moment
		}
		for _, p := range ps {
			for i := range ps {
				p.wants(fmt.Sprintf("r%d-%d.gd", round, i), "x\n")
			}
		}
	}
	// The server goes away and comes back.
	_ = syscall.Kill(-g.Process.Pid, syscall.SIGSTOP)
	_ = syscall.Kill(-g.Process.Pid, syscall.SIGCONT)
	ps[0].write("after.gd", "y\n")
	ps[2].wants("after.gd", "y\n")
}

func TestPlugin(t *testing.T) {
	for _, in := range []string{
		"config_version=5\n",
		"config_version=5\n\n[editor_plugins]\n\nenabled=PackedStringArray()\n\n[input]\n",
		"config_version=5\n\n[editor_plugins]\n\nenabled=PackedStringArray(\"res://addons/a/plugin.cfg\")\n",
	} {
		out, did := enablePlugin(in)
		if !did || strings.Count(out, pluginRes) != 1 || strings.Count(out, "[editor_plugins]") != 1 || strings.Contains(in, "addons/a") != strings.Contains(out, `"res://addons/a/plugin.cfg", "`) {
			t.Fatal(out)
		}
		if again, did := enablePlugin(out); did || again != out {
			t.Fatal("changed twice")
		}
	}
}
