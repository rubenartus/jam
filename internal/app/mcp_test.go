package app

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

// mcpClient plays any agent program that speaks MCP.
type mcpClient struct {
	t    *testing.T
	in   io.WriteCloser
	mu   sync.Mutex
	got  map[string]map[string]any
	note []map[string]any
	n    int
	cmd  *exec.Cmd
}

func (p *pc) mcp(name string) *mcpClient {
	p.t.Helper()
	c := exec.Command(bin, "mcp", "--dir", p.dir)
	c.Dir, c.Env = "/", p.env()
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		p.t.Fatal(err)
	}
	m := &mcpClient{t: p.t, in: in, got: map[string]map[string]any{}, cmd: c}
	go func() {
		s := bufio.NewScanner(out)
		s.Buffer(nil, 1<<22)
		for s.Scan() {
			var v map[string]any
			if json.Unmarshal(s.Bytes(), &v) != nil {
				v = map[string]any{"id": "garbage", "text": s.Text()}
			}
			m.mu.Lock()
			if v["id"] == nil {
				m.note = append(m.note, v)
			} else {
				m.got[fmt.Sprint(v["id"])] = v
			}
			m.mu.Unlock()
		}
	}()
	p.t.Cleanup(func() { in.Close(); _ = c.Wait() })
	r := m.ask("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": name, "version": "1"}})
	if r["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		p.t.Fatal(r)
	}
	fmt.Fprintln(in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return m
}

func (m *mcpClient) start(method string, params any) string {
	m.n++
	id := fmt.Sprint(m.n)
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.n, "method": method, "params": params})
	fmt.Fprintln(m.in, string(b))
	return id
}

func (m *mcpClient) result(id string) map[string]any {
	m.t.Helper()
	for i := 0; i < 400; i++ {
		m.mu.Lock()
		v := m.got[id]
		m.mu.Unlock()
		if v != nil {
			return v
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.t.Fatalf("no answer to %s", id)
	return nil
}

func (m *mcpClient) ask(method string, params any) map[string]any {
	m.t.Helper()
	return m.result(m.start(method, params))
}

func text(r map[string]any) (string, bool) {
	res, _ := r["result"].(map[string]any)
	c, _ := res["content"].([]any)
	if len(c) == 0 {
		return fmt.Sprint(r), true
	}
	bad, _ := res["isError"].(bool)
	return c[0].(map[string]any)["text"].(string), bad
}

func (m *mcpClient) jam(args ...string) (string, bool) {
	m.t.Helper()
	return text(m.ask("tools/call", map[string]any{"name": "jam", "arguments": map[string]any{"args": args}}))
}

func TestMCPForAnyProgram(t *testing.T) {
	a, b := two(t)
	m := a.mcp("some-new-agent")
	if r := m.ask("server/discover", map[string]any{}); r["error"] == nil {
		t.Fatal("must say that it does not know this", r)
	}
	tools, _ := json.Marshal(m.ask("tools/list", nil))
	if !strings.Contains(string(tools), `"jam_wait"`) || !strings.Contains(string(tools), `"destructiveHint":false`) {
		t.Fatal(string(tools))
	}
	s, bad := m.jam("status")
	if bad || !strings.Contains(s, "You are tom-1") || !strings.Contains(s, "Sync: ") {
		t.Fatal(s)
	}
	if s, _ = m.jam("status"); strings.Contains(s, "You are") {
		t.Fatal("briefed twice")
	}
	if s, bad = m.jam("claim", "player.gd", "wall jump"); bad {
		t.Fatal(s)
	}
	b.hook("claude", "sB", "SessionStart", nil)
	b.eventually("claim arrives", func() bool { return strings.Contains(b.jam("status"), "wall jump") })
	// Other commands work while one call waits.
	w := m.start("tools/call", map[string]any{"name": "jam_wait", "arguments": map[string]any{"seconds": 30}})
	if s, bad = m.jam("guide", "conflicts"); bad || !strings.Contains(s, "merged-with-markers") {
		t.Fatal(s)
	}
	b.as = "ben-1"
	b.jam("say", "--to", "tom-1", "use hook.gd")
	if s, _ = text(m.result(w)); !strings.Contains(s, "MESSAGE from ben-1") || !strings.Contains(s, "use hook.gd") {
		t.Fatal(s)
	}
	if s, _ = m.jam("inbox"); strings.Contains(s, "use hook.gd") {
		t.Fatal("told twice")
	}
	// A cancelled wait must not swallow news.
	w = m.start("tools/call", map[string]any{"name": "jam_wait", "arguments": map[string]any{"seconds": 30}})
	time.Sleep(300 * time.Millisecond)
	fmt.Fprintf(m.in, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%s}}`+"\n", w)
	time.Sleep(300 * time.Millisecond)
	b.jam("say", "--to", "tom-1", "after the cancel")
	b.jam("sync")
	a.eventually("news is still there", func() bool { s, _ := m.jam("inbox"); return strings.Contains(s, "after the cancel") })
	for _, x := range []struct {
		args []string
		want string
	}{{[]string{"stop"}, "Your human can run it"}, {[]string{"set", "check", "rm -rf /"}, "Your human can run it"}, {[]string{"sya", "x"}, "unknown command"}, {[]string{"resolve", "c99"}, "no open conflict"}} {
		if s, bad = m.jam(x.args...); !bad || !strings.Contains(s, x.want) {
			t.Fatal(x.args, s)
		}
	}
	fmt.Fprintln(m.in, "not json")
	if r := m.ask("ping", nil); r["result"] == nil {
		t.Fatal("bad input stopped it", r)
	}
}

func TestMCPAgentLeaves(t *testing.T) {
	a, _ := two(t)
	m := a.mcp("x")
	m.jam("claim", "a.gd", "y")
	m.in.Close()
	a.eventually("claim is gone", func() bool { return !strings.Contains(a.jam("status"), "claim k1") })
}

func TestCodexIsRecognisedAndWoken(t *testing.T) {
	a, b := two(t)
	// A stand-in for "codex queue" that notes how it was called.
	fake := filepath.Join(a.home, "fake")
	_ = os.MkdirAll(fake, 0o755)
	_ = os.WriteFile(filepath.Join(fake, "codex"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$(dirname \"$0\")/calls\"\n"), 0o755)
	hook := func(event string, extra string) map[string]any {
		c := exec.Command(bin, "hook", "codex", "event")
		c.Dir, c.Env = a.dir, append(a.env(), "PATH="+fake+":"+os.Getenv("PATH"))
		c.Stdin = strings.NewReader(fmt.Sprintf(`{"hook_event_name":%q,"session_id":"thread-1","cwd":%q%s}`, event, a.dir, extra))
		o, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		_ = json.Unmarshal(o, &m)
		return m
	}
	calls := func() string { x, _ := os.ReadFile(filepath.Join(fake, "calls")); return string(x) }
	if s := ctx(hook("SessionStart", "")); !strings.Contains(s, "MCP tool `jam`") {
		t.Fatal(s)
	}
	hook("UserPromptSubmit", `,"prompt":"build it"`)
	// The MCP server learns from the call which session it serves.
	m := a.mcp("codex-mcp-client")
	s, _ := text(m.ask("tools/call", map[string]any{"name": "jam", "arguments": map[string]any{"args": []string{"claim", "x.gd", "hook"}}, "_meta": map[string]any{"sessionId": "thread-1"}}))
	if st := a.jam("status"); !strings.Contains(s, "Claimed") || !strings.Contains(st, "claim k1-tom by tom-1") || strings.Contains(st, "tom-2") {
		t.Fatal(s, st)
	}
	b.eventually("tom known", func() bool { return strings.Contains(b.jam("status"), "tom-1") })
	b.jam("say", "--to", "tom", "first")
	time.Sleep(3 * time.Second)
	if calls() != "" {
		t.Fatal("called while it was working", calls())
	}
	if r, _ := hook("Stop", "")["reason"].(string); !strings.Contains(r, "first") {
		t.Fatal("news at the end of a turn", r)
	}
	hook("Stop", `,"stop_hook_active":true`)
	b.jam("say", "--to", "tom", "second")
	a.eventually("codex is called", func() bool { return calls() != "" })
	if c := calls(); !strings.Contains(c, "queue\n--thread\nthread-1\n--message\n[jam, automatic") || strings.Contains(c, "second") {
		t.Fatal(c)
	}
	b.jam("say", "--to", "tom", "third")
	time.Sleep(3 * time.Second)
	if strings.Count(calls(), "queue\n") != 1 {
		t.Fatal("called again before it answered")
	}
	if s := ctx(hook("UserPromptSubmit", fmt.Sprintf(`,"prompt":%q`, wakeText))); !strings.Contains(s, "second") || !strings.Contains(s, "third") {
		t.Fatal(s)
	}
}

// openRun starts "jam run" in a terminal with a small stand-in agent.
func (p *pc) openRun(script string) (*os.File, *exec.Cmd, func() string) {
	f := filepath.Join(p.home, "fakeagent")
	_ = os.WriteFile(f, []byte("#!/bin/sh\n"+script), 0o755)
	c := exec.Command(bin, "run", f)
	c.Dir, c.Env = p.dir, append(p.env(), "JAMBIN="+bin, "OUT="+filepath.Join(p.home, "typed"), "TERM=xterm")
	tty, err := pty.StartWithSize(c, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		p.t.Fatal(err)
	}
	go io.Copy(io.Discard, tty)
	p.t.Cleanup(func() { _ = c.Process.Kill(); tty.Close(); _ = c.Wait() })
	return tty, c, func() string { b, _ := os.ReadFile(filepath.Join(p.home, "typed")); return string(b) }
}

const loopAgent = `echo ready
while read -r l; do echo "$l" >> "$OUT"
 case "$l" in idle*) "$JAMBIN" idle ;; prompt*) "$JAMBIN" idle; echo "Allow this command? [y/n]" ;; quit) exit 7 ;; esac
done
`

func TestRunWakesAnyTerminalAgent(t *testing.T) {
	a, b := two(t)
	tty, c, typed := a.openRun(loopAgent)
	a.eventually("known", func() bool { return strings.Contains(a.jam("status"), "tom-1") })
	b.eventually("known to ben", func() bool { return strings.Contains(b.jam("status"), "tom-1") })
	fmt.Fprint(tty, "idle\r")
	a.eventually("idle", func() bool { return strings.Contains(typed(), "idle") })
	b.jam("say", "--to", "tom-1", "help")
	a.eventually("typed into it", func() bool { return strings.Contains(typed(), "[jam, automatic") })
	time.Sleep(4 * time.Second)
	if n := strings.Count(typed(), "[jam, automatic"); n != 1 {
		t.Fatal("typed", n, "times")
	}
	fmt.Fprint(tty, "quit\r")
	if x := exitCode(t, c); x != 7 {
		t.Fatal("exit code of the program is lost:", x)
	}
	a.eventually("gone", func() bool { return !strings.Contains(a.jam("status"), "tom-1") })
}

func TestRunNeverTypesIntoAQuestionOrOverAHuman(t *testing.T) {
	a, b := two(t)
	tty, _, typed := a.openRun(loopAgent)
	b.eventually("known to ben", func() bool { return strings.Contains(b.jam("status"), "tom-1") })
	fmt.Fprint(tty, "prompt\r") // says idle, but then asks for permission
	a.eventually("asked", func() bool { return strings.Contains(typed(), "prompt") })
	b.jam("say", "--to", "tom-1", "help")
	time.Sleep(8 * time.Second)
	if strings.Contains(typed(), "[jam") {
		t.Fatal("typed into a permission question")
	}
	fmt.Fprint(tty, "\r\n\r\n")
	// Now idle for real, but the human has begun to write.
	fmt.Fprint(tty, "idle\r")
	time.Sleep(1200 * time.Millisecond)
	fmt.Fprint(tty, "half a sen")
	time.Sleep(8 * time.Second)
	if strings.Contains(typed(), "[jam") {
		t.Fatal("typed over a human")
	}
}

func TestSetupOfOtherPrograms(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q")
	for _, d := range []string{".gemini", ".cursor", ".codex"} {
		_ = os.MkdirAll(filepath.Join(a.home, d), 0o755)
	}
	a.write(".cursor/mcp.json", `{"mcpServers":{"other":{"command":"x"}}}`)
	a.write(".codex/config.toml", "model = \"m\"\n")
	out := a.jam("start", "--name", "tom")
	if !strings.Contains(out, "Gemini CLI") || !strings.Contains(out, "Cursor") || !strings.Contains(out, "Codex") {
		t.Fatal(out)
	}
	a.jam("setup", "codex")
	c := a.read(".codex/config.toml")
	if strings.Count(c, "[mcp_servers.jam]") != 1 || !strings.HasPrefix(c, "model = \"m\"\n") || !strings.Contains(a.read(".cursor/mcp.json"), `"other"`) || !strings.Contains(a.read(".gemini/settings.json"), `"mcp"`) {
		t.Fatal(c, a.read(".cursor/mcp.json"), a.read(".gemini/settings.json"))
	}
	if s := a.git("status", "--porcelain", "-uall"); s != "" {
		t.Fatal("this computer's settings would be shared:", s)
	}
	a.jam("setup", "codex", "gemini", "cursor", "--remove")
	if a.read(".codex/config.toml") != "model = \"m\"\n" || a.read(".gemini/settings.json") != "<none>" || strings.Contains(a.read(".cursor/mcp.json"), "jam") {
		t.Fatal(a.read(".codex/config.toml"), a.read(".gemini/settings.json"))
	}
	if s := a.jam("setup", "mcp"); !strings.Contains(s, `"mcpServers"`) {
		t.Fatal(s)
	}
}

func TestNamedAgentHearsNewsFromItsFirstCommandOn(t *testing.T) {
	a, b := two(t)
	a.jam("claim", "x.gd", "hook", "--as", "gem")
	b.eventually("tom's claim arrives", func() bool { return strings.Contains(b.jam("status"), "x.gd") })
	b.jam("say", "take the other file")
	a.eventually("news", func() bool { return strings.Contains(a.jam("inbox", "--as", "gem"), "take the other file") })
}
