package app

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"jam/internal/gitx"
)

func (p *pc) pid() int { x, _ := loadRunningAt(p.dir); return x.PID }

// kill ends the background process the hard way.
func (p *pc) kill() int {
	p.t.Helper()
	n := p.pid()
	if n == 0 || syscall.Kill(n, syscall.SIGKILL) != nil {
		p.t.Fatal("no background process to kill")
	}
	p.eventually("the process is gone", func() bool { return dead(n) })
	return n
}

// dead also takes a process for gone that only waits to be collected.
func dead(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	o, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return strings.HasPrefix(strings.TrimSpace(string(o)), "Z") || strings.TrimSpace(string(o)) == ""
}

// After a crash several programs notice at the same moment that jam is off.
// All of them start it; one must win and the others must find it.
func TestManyStartsAtOnce(t *testing.T) {
	a, _ := two(t)
	for round := 0; round < 4; round++ {
		a.kill()
		var wg sync.WaitGroup
		var mu sync.Mutex
		bad := ""
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if s, code := a.try("status"); code != 0 {
					mu.Lock()
					bad = s
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if bad != "" {
			t.Fatalf("round %d: %s", round, bad)
		}
		a.jam("status")
	}
}

// Without its run file nobody could find the background process any more, and
// no other could start in its place.
func TestRunFileComesBack(t *testing.T) {
	a, _ := two(t)
	was := a.pid()
	_ = os.Remove(filepath.Join(a.dir, ".git/jam/daemon.json"))
	a.eventually("found again", func() bool { return a.pid() == was })
	a.jam("status")
}

// The project folder is moved while jam runs.
func TestFolderMoved(t *testing.T) {
	a, b := two(t)
	was := a.pid()
	old := a.dir
	a.dir = filepath.Join(filepath.Dir(old), "moved")
	if err := os.Rename(old, a.dir); err != nil {
		t.Fatal(err)
	}
	a.eventually("the old process ends", func() bool { return dead(was) })
	a.jam("status")
	a.write("after.gd", "here\n")
	b.wants("after.gd", "here\n")
	if _, err := os.Stat(old); err == nil {
		t.Fatal("the old folder was made again")
	}
}

// The folder is deleted and the project cloned again at the same place. The
// old process must not touch the new one.
func TestFolderReplaced(t *testing.T) {
	a, b := two(t)
	b.wants("player.gd", "1\n2\n3\n4\n5\n6\n7\n")
	was := a.pid()
	url := strings.TrimSpace(a.git("remote", "get-url", "origin"))
	if err := os.Rename(a.dir, a.dir+" old"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(a.dir + " old"); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(a.dir, 0o755)
	a.git("clone", "-q", url, ".")
	a.eventually("the old process ends", func() bool { return dead(was) })
	if _, err := os.Stat(filepath.Join(a.dir, ".git/jam")); err == nil {
		t.Fatal("the old process wrote into the new project")
	}
	b.write("still.gd", "x\n")
	time.Sleep(time.Second)
	if b.read("player.gd") == "<none>" {
		t.Fatal("files disappeared for the others")
	}
}

// jam was killed in the middle of an agent's long turn. The next tool call
// starts it again; the agent does not wait for that.
func TestToolCallStartsJamAgain(t *testing.T) {
	a, b := two(t)
	a.hook("claude", "s", "SessionStart", nil)
	was := a.kill()
	a.edited("s", "x.gd", "made while jam was off\n")
	b.wants("x.gd", "made while jam was off\n")
	if n := a.pid(); n == was || n == 0 {
		t.Fatal("not started again")
	}
	a.jam("stop") // on purpose: hooks leave it off
	a.edited("s", "y.gd", "1\n")
	a.hook("claude", "s", "UserPromptSubmit", nil)
	time.Sleep(700 * time.Millisecond)
	if _, code := a.try("status"); code == 0 {
		t.Fatal("jam came back after it was stopped")
	}
}

// All agents are idle when jam is killed. The program that waits for news
// brings it back, or nobody could reach them.
func TestWaitingAgentStartsJamAgain(t *testing.T) {
	a, b := two(t)
	a.hook("claude", "s", "SessionStart", nil)
	a.hook("claude", "s", "UserPromptSubmit", nil)
	a.hook("claude", "s", "Stop", nil)
	c, out := a.wake("s")
	a.eventually("idle", func() bool { return strings.Contains(a.jam("status"), "tom-1: idle") })
	b.eventually("tom-1 known", func() bool { return strings.Contains(b.jam("status"), "tom-1") })
	was := a.kill()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	a.eventually("back", func() bool { n := a.pid(); return n != was && n != 0 })
	b.jam("say", "--to", "tom-1", "are you there?", "--as", "ben-1")
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = c.Process.Kill()
		t.Fatal("never woken")
	}
	if !strings.Contains(out.String(), "are you there?") {
		t.Fatal(out.String())
	}
}

// Whatever an agent program sends, a hook ends well and soon.
func TestHooksTakeAnything(t *testing.T) {
	a, _ := two(t)
	big := strings.Repeat("x", 9<<20)
	inputs := map[string]string{
		"empty": "", "null": "null", "text": "hello", "cut": `{"hook_event_name":"PreToolUse","session_id":"s`,
		"list": "[]", "number": "5", "binary": "\x00\xff\xfe{",
		"no session":  `{"hook_event_name":"PreToolUse"}`,
		"wrong types": `{"hook_event_name":"PreToolUse","session_id":"s","cwd":5,"tool_name":["Edit"],"tool_input":"no","prompt":{}}`,
		"null input":  `{"hook_event_name":"PreToolUse","session_id":"s","tool_name":"Edit","tool_input":null}`,
		"path types":  `{"hook_event_name":"PreToolUse","session_id":"s","tool_name":"Edit","tool_input":{"file_path":{"a":1}}}`,
		"odd path":    `{"hook_event_name":"PreToolUse","session_id":"s","tool_name":"Write","tool_input":{"file_path":"a\u0000b\n../../..//etc"}}`,
		"command":     `{"hook_event_name":"PreToolUse","session_id":"s","tool_name":"Bash","tool_input":{"command":[1,null,{"a":2}]}}`,
		"huge":        `{"hook_event_name":"PostToolUse","session_id":"s","tool_name":"Write","tool_input":{"file_path":"a.gd","content":"` + big + `"}}`,
		"deep":        `{"hook_event_name":"PostToolUse","session_id":"s","tool_response":` + strings.Repeat("[", 20000) + strings.Repeat("]", 20000) + `}`,
		"event":       `{"hook_event_name":"SomethingNew","session_id":"s"}`,
	}
	for name, in := range inputs {
		for _, kind := range []string{"claude", "codex", "opencode"} {
			c := exec.Command(bin, "hook", kind, "event")
			c.Dir, c.Env, c.Stdin = a.dir, a.env(), strings.NewReader(in)
			start := time.Now()
			out, err := c.CombinedOutput()
			if err != nil {
				t.Errorf("%s/%s: %v %s", name, kind, err, out)
			}
			if s := strings.TrimSpace(string(out)); s != "" && !json.Valid([]byte(s)) {
				t.Errorf("%s/%s printed %q", name, kind, s)
			}
			if d := time.Since(start); d > 9*time.Second {
				t.Errorf("%s/%s took %s", name, kind, d)
			}
		}
	}
	a.jam("status")
}

// A field jam does not need has another type in some version of the agent
// program. The rest still counts.
func TestHookWithUnexpectedTypes(t *testing.T) {
	a, _ := two(t)
	m := a.hook("claude", "s", "SessionStart", map[string]any{"source": map[string]any{"a": 1}, "agent_id": 7, "stop_hook_active": "no"})
	if !strings.Contains(ctx(m), "You are tom-1") {
		t.Fatalf("no briefing: %v", m)
	}
}

// Another program sits at the port from the run file and never answers. Every
// tool call of an agent would wait for it.
func TestHookIsQuickWhenSomethingElseAnswers(t *testing.T) {
	a, _ := two(t)
	a.hook("claude", "s", "SessionStart", nil)
	a.kill()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	f := filepath.Join(a.dir, ".git/jam/daemon.json")
	b, _ := os.ReadFile(f)
	var x map[string]any
	_ = json.Unmarshal(b, &x)
	x["port"] = l.Addr().(*net.TCPAddr).Port
	b, _ = json.Marshal(x)
	_ = os.WriteFile(f, b, 0o600)
	start := time.Now()
	a.edit("s", "x.gd")
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("one tool call waited %s", d)
	}
}

// Commands an agent runs carry a name that stays its own, even when its human
// is renamed or it was silent for so long that another took its number.
func TestShellKnowsItsSession(t *testing.T) {
	a, _ := two(t)
	envFile := filepath.Join(t.TempDir(), "env")
	in, _ := json.Marshal(map[string]any{"hook_event_name": "SessionStart", "session_id": "s", "cwd": a.dir})
	c := exec.Command(bin, "hook", "claude", "event")
	c.Dir, c.Env, c.Stdin = a.dir, append(a.env(), "CLAUDE_ENV_FILE="+envFile), strings.NewReader(string(in))
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	b, _ := os.ReadFile(envFile)
	as := strings.Trim(strings.TrimSpace(strings.TrimPrefix(string(b), "export JAM_AGENT=")), "'")
	if as == "" {
		t.Fatalf("no name: %q", b)
	}
	a.jam("start", "--name", "Tomas")
	a.as = as
	a.jam("claim", "x.gd", "mine")
	a.as = ""
	s := a.jam("status")
	if !strings.Contains(s, "by tomas-1") || strings.Contains(s, "tomas-2") {
		t.Fatalf("a second agent appeared out of nothing:\n%s", s)
	}
}

// The server is unreachable all weekend: the log must not grow without end.
func TestLogStaysSmall(t *testing.T) {
	a, _ := two(t)
	f := filepath.Join(a.dir, ".git/jam/log.txt")
	b := []byte(strings.Repeat("a long line from the past\n", 120000))
	if err := os.WriteFile(f, append(b, "the last line\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	a.eventually("cut", func() bool { fi, err := os.Stat(f); return err == nil && fi.Size() < 1<<20 })
	if o, _ := os.ReadFile(f + ".old"); !strings.Contains(string(o), "the last line") {
		t.Fatal("the last lines are gone")
	}
}

// A run command must not hang jam's check for ever.
func TestCheckLeavesNoProcess(t *testing.T) {
	a, b := two(t)
	mark := filepath.Join(t.TempDir(), "pid")
	a.jam("set", "check", fmt.Sprintf("(echo $BASHPID; sh -c 'echo $PPID' ) >/dev/null; sleep 300 & echo $! > '%s'; exit 1", mark))
	b.write("n.gd", "1\n")
	a.eventually("the check failed", func() bool { return strings.Contains(a.jam("status"), "Check: fails") })
	p, _ := os.ReadFile(mark)
	n, _ := strconv.Atoi(strings.TrimSpace(string(p)))
	if n == 0 {
		t.Fatal("did not run")
	}
	a.eventually("nothing is left of it", func() bool { return dead(n) })
}

// jam hangs, and OpenCode cannot say whose session it is. The agent's tools
// must work all the same.
func TestOpenCodeWorksWithoutJam(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("needs node")
	}
	t.Parallel()
	d := t.TempDir()
	fake := filepath.Join(d, "jam")
	_ = os.WriteFile(fake, []byte("#!/bin/sh\necho x >> \"$0.calls\"\nexec sleep 30\n"), 0o755)
	js, _ := assets.ReadFile("assets/opencode.js")
	src := strings.Replace(strings.Replace(string(js), "__JAM__", fake, 1), "PATIENCE = 12000", "PATIENCE = 300", 1)
	_ = os.WriteFile(filepath.Join(d, "p.mjs"), []byte(src), 0o644)
	_ = os.WriteFile(filepath.Join(d, "t.mjs"), []byte(`
import p from "./p.mjs"
let n = 0
const h = await p.default?.server ?? p.server
const x = await h({ directory: "/", client: { session: { get: async () => { if (n++ % 2) return {}; throw new Error("down") } } } })
for (let i = 0; i < 2; i++) {
  await x["tool.execute.before"]({ sessionID: "s", tool: "edit" }, { args: { filePath: "/a" } })
  await x["tool.execute.before"]({ sessionID: "s", tool: "bash" }, { args: null })
  const o = { output: "fine" }
  await x["tool.execute.after"]({ sessionID: "s", tool: "edit", args: {} }, o)
  if (o.output !== "fine") throw new Error(o.output)
}
console.log("done")
process.exit(0)
`), 0o644)
	c := exec.Command("node", filepath.Join(d, "t.mjs"))
	c.WaitDelay = time.Second
	start := time.Now()
	out, err := c.CombinedOutput()
	if err != nil && !strings.Contains(string(out), "done") {
		t.Fatal(err, string(out))
	}
	if time.Since(start) > 20*time.Second {
		t.Fatal("held up for", time.Since(start))
	}
	if b, _ := os.ReadFile(fake + ".calls"); strings.Count(string(b), "x") > 3 { // one step, the briefing and the goodbye
		t.Fatalf("waited %d times", strings.Count(string(b), "x"))
	}
}

// The background process hangs. An agent makes many tool calls; they must not
// all wait. What was written to the agent meanwhile arrives when jam is back.
func TestHangingJamDoesNotSlowAgents(t *testing.T) {
	a, _ := two(t)
	a.hook("claude", "s", "SessionStart", nil)
	a.jam("say", "--to", "tom-1", "read this later", "--as", "other")
	n := a.pid()
	_ = syscall.Kill(n, syscall.SIGSTOP)
	defer func() { _ = syscall.Kill(n, syscall.SIGCONT) }()
	start := time.Now()
	for i := 0; i < 6; i++ {
		a.edited("s", "x.gd", "1\n")
	}
	if d := time.Since(start); d > 12*time.Second {
		t.Fatalf("six tool calls took %s", d)
	}
	_ = syscall.Kill(n, syscall.SIGCONT)
	a.jam("status")
	_ = os.Remove(filepath.Join(a.dir, ".git/jam/stuck")) // half a minute later
	if s := ctx(a.hook("claude", "s", "PostToolUse", map[string]any{"tool_name": "Read"})); !strings.Contains(s, "read this later") {
		t.Fatalf("lost: %q", s)
	}
}

// Requests that waited in line while jam hung are answered to nobody. They
// must not use up news.
func TestLateHookTakesNoNews(t *testing.T) {
	a, _ := two(t)
	a.hook("claude", "s", "SessionStart", nil)
	a.jam("say", "--to", "tom-1", "still here?", "--as", "other")
	x, _ := loadRunningAt(a.dir)
	c := &Client{run: x, hc: httpClient()}
	for _, ev := range []string{"PostToolUse", "UserPromptSubmit", "Stop", "SessionStart"} {
		in, _ := json.Marshal(map[string]any{"hook_event_name": ev, "session_id": "s", "cwd": a.dir})
		if _, err := c.post("/api/hook", HookReq{Kind: "claude", Input: in, Until: time.Now().Add(-time.Second).UnixMilli()}, 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if s := ctx(a.hook("claude", "s", "UserPromptSubmit", nil)); !strings.Contains(s, "still here?") {
		t.Fatalf("lost: %q", s)
	}
}

// Without git on the PATH the project looked as if it had never been set up.
func TestSaysThatGitIsMissing(t *testing.T) {
	a, _ := two(t)
	c := exec.Command(bin, "status")
	c.Dir, c.Env = a.dir, []string{"HOME=" + a.home, "PATH=/nowhere"}
	out, err := c.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "git is not installed") {
		t.Fatalf("%s", out)
	}
}

// jam was restarted by the very prompt that ended the idle time (as after an
// update). The program that waited before must not wait on: it would wake the
// agent after its human has pressed stop.
func TestOldWaiterEndsAfterRestart(t *testing.T) {
	a, _ := two(t)
	a.hook("claude", "s", "SessionStart", nil)
	a.hook("claude", "s", "UserPromptSubmit", nil)
	a.hook("claude", "s", "Stop", nil)
	c, out := a.wake("s")
	a.eventually("idle", func() bool { return strings.Contains(a.jam("status"), "tom-1: idle") })
	a.kill()
	a.hook("claude", "s", "UserPromptSubmit", nil)
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err, out.String())
		}
	case <-time.After(20 * time.Second):
		_ = c.Process.Kill()
		t.Fatal("still waiting")
	}
}

// A script holds a lock and a pipe while it calls jam. The background process
// lives on after it and must not keep either.
func TestKeepsNothingOfItsCaller(t *testing.T) {
	a, _ := two(t)
	a.hook("claude", "s", "SessionStart", nil)
	for _, how := range []string{"start", "tool call", "wake"} {
		t.Run(how, func(t *testing.T) {
			if how != "wake" {
				a.kill()
			}
			_ = os.Remove(filepath.Join(a.dir, ".git/jam/relaunch"))
			lock := filepath.Join(t.TempDir(), "lock")
			f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer pr.Close()
			c := exec.Command(bin, "start")
			in := fmt.Sprintf(`{"hook_event_name":"PostToolUse","session_id":"s","cwd":%q,"tool_name":"Read"}`, a.dir)
			if how != "start" {
				c = exec.Command(bin, "hook", "claude", map[string]string{"tool call": "event", "wake": "wake"}[how])
				c.Stdin = strings.NewReader(in)
			}
			c.Dir, c.Env, c.ExtraFiles = a.dir, a.env(), []*os.File{f, pw} // 3 and 4, open for its children too
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			f.Close()
			pw.Close()
			if how == "wake" {
				defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
			} else if err := c.Wait(); err != nil {
				t.Fatal(err)
			}
			a.eventually("jam runs", func() bool { _, code := a.try("status"); return code == 0 })
			a.eventually("the lock is free", func() bool {
				g, err := os.Open(lock)
				if err != nil {
					t.Fatal(err)
				}
				defer g.Close()
				return syscall.Flock(int(g.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
			})
			_ = pr.SetReadDeadline(time.Now().Add(10 * time.Second))
			if _, err := pr.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
				t.Fatal("the pipe is still open:", err)
			}
		})
	}
}

// One program starts jam while another stops it. The one that was still
// waiting for its turn must not take over afterwards.
func TestStopWinsOverWaitingStart(t *testing.T) {
	a, _ := two(t)
	a.jam("stop")
	r, err := gitx.Open(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := loadConfig(r)
	cfg.Auto = true
	_ = cfg.save(r)
	lock, err := lockRepo(r)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(bin, "daemon")
	c.Dir, c.Env = a.dir, a.env()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond) // it has read the settings and waits
	cfg.Auto = false
	_ = cfg.save(r)
	lock.Close()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = c.Process.Kill()
		t.Fatal("jam runs although it was stopped")
	}
}

// Settings and notes written by a later version of jam, with fields this one
// does not know: everything still starts and syncs.
func TestFilesOfALaterVersion(t *testing.T) {
	a, b := two(t)
	b.wants("player.gd", "1\n2\n3\n4\n5\n6\n7\n")
	a.kill()
	for _, f := range []string{"config.json", "hub.json", "engine.json", "daemon.json"} {
		p := filepath.Join(a.dir, ".git/jam", f)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(f, err)
		}
		m["laterField"] = map[string]any{"x": []int{1}}
		raw, _ = json.Marshal(m)
		_ = os.WriteFile(p, raw, 0o600)
	}
	a.write("n.gd", "1\n")
	a.jam("status")
	b.wants("n.gd", "1\n")
	m := a.hook("claude", "s", "SessionStart", map[string]any{"later": []int{1}})
	if !strings.Contains(ctx(m), "You are tom-1") {
		t.Fatal(m)
	}
	if _, err := os.Stat(filepath.Join(a.dir, ".git/jam/hub.json.broken")); err == nil {
		t.Fatal("thrown away")
	}
}

// Started by a script or at login, with nothing to read from and nobody
// looking: jam took /dev/null for a person at a terminal, asked it a question
// and ended without a word.
func TestStartWithoutTerminal(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.write("project.godot", "config_version=5\n")
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	c := exec.Command(bin, "start", hubRepo(t), "--name", "Tom")
	c.Dir, c.Env = a.dir, append(a.env(), "TERM=xterm")
	c.Stdin, c.Stdout, c.Stderr = null, null, null
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	if a.pid() == 0 {
		t.Fatal("jam does not run")
	}
}
