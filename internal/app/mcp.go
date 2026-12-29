package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"jam/internal/gitx"
)

// The MCP server lets any agent program use jam. MCP itself has no reliable
// way to start a turn in an idle agent, so there are two halves: whatever the
// agent calls also brings the news it has not seen, and jam_wait stays open
// until someone needs it.

type rpc struct {
	V      string          `json:"jsonrpc"`
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result any             `json:"result,omitempty"`
	Error  *rpcErr         `json:"error,omitempty"`
}

type rpcErr struct {
	Code int    `json:"code"`
	Msg  string `json:"message"`
}

type mcp struct {
	dir   string
	out   *json.Encoder
	mu    sync.Mutex
	key   string
	kind  string
	hello map[string]bool
	stop  map[string]chan struct{}
}

func (m *mcp) send(v rpc) {
	v.V = "2.0"
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = m.out.Encode(v)
}

var mcpVersions = map[string]bool{"2024-11-05": true, "2025-03-26": true, "2025-06-18": true, "2025-11-25": true}

func mcpMain(dir string, in io.Reader, out io.Writer) error {
	m := &mcp{dir: dir, out: json.NewEncoder(out), hello: map[string]bool{}, stop: map[string]chan struct{}{}, kind: "mcp"}
	m.out.SetEscapeHTML(false)
	if m.key = os.Getenv("JAM_AGENT"); m.key == "" {
		if s := os.Getenv("CLAUDE_CODE_SESSION_ID"); s != "" {
			m.key = "claude:" + s
		}
	}
	var wg sync.WaitGroup
	r := bufio.NewReaderSize(in, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var q rpc
			if json.Unmarshal(line, &q) != nil {
				m.send(rpc{ID: json.RawMessage("null"), Error: &rpcErr{-32700, "that was not JSON"}})
			} else {
				m.handle(q, &wg)
			}
		}
		if err != nil {
			break
		}
	}
	m.mu.Lock()
	for _, c := range m.stop {
		close(c)
	}
	m.stop = map[string]chan struct{}{}
	mine := []string{}
	for k := range m.hello {
		if strings.HasPrefix(k, "mcp:") {
			mine = append(mine, k)
		}
	}
	m.mu.Unlock()
	wg.Wait()
	for _, k := range mine { // the program is gone, and with it this agent
		if c, _, err := m.client(false); err == nil {
			_, _ = c.call(Req{As: k, Cmd: "bye"})
		}
	}
	return nil
}

func (m *mcp) client(start bool) (*Client, *gitx.Repo, error) {
	r, err := gitx.Open(m.dir)
	if err != nil {
		return nil, nil, errNotSetUp
	}
	cfg, err := loadConfig(r)
	if err != nil {
		return nil, nil, err
	}
	if !start {
		if c, ok := client(r); ok {
			return c, r, nil
		}
		return nil, nil, errNotSetUp
	}
	c, err := ensure(r, cfg)
	return c, r, err
}

func obj(props map[string]any, req ...string) map[string]any {
	if req == nil {
		req = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false}
}

const mcpCommands = "status, claim, release, look, intent, say, inbox, conflicts, resolve, ask, answer, decide, decisions, log, history, restore, sync, pause, resume, dashboard, guide, help, idle"

func mcpTools() []any {
	hints := map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false, "openWorldHint": false}
	return []any{
		map[string]any{
			"name": "jam", "title": "jam", "annotations": hints,
			"description": "Work live on this project together with other people and their agents. Runs one jam command; every answer also brings news you have not seen yet (changed files, messages, conflicts, decisions). Commands: " + mcpCommands + ". Examples: [\"status\"], [\"claim\", \"player.gd\", \"wall jump\"], [\"say\", \"--to\", \"ben\", \"is the hook done?\"], [\"resolve\", \"c1-ben\"], [\"guide\", \"widgets\"]. [\"help\"] explains all of them.",
			"inputSchema": obj(map[string]any{"args": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "The command and its arguments, one word or quoted text per item"}}, "args"),
		},
		map[string]any{
			"name": "jam_wait", "title": "Wait for teammates", "annotations": hints,
			"description": "Blocks until someone needs you: a message, a conflict to resolve, a decision, or an answer. Use it when you depend on a reply, or at the end of your work so that you stay reachable. If it returns without news, you may call it again or end your turn.",
			"inputSchema": obj(map[string]any{"seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 840, "description": "How long to wait at most. Default 50, which every program allows; more only if yours does."}}),
		},
	}
}

func (m *mcp) handle(q rpc, wg *sync.WaitGroup) {
	if q.ID == nil {
		if q.Method == "notifications/cancelled" {
			var p struct {
				ID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(q.Params, &p)
			m.mu.Lock()
			if c := m.stop[string(p.ID)]; c != nil {
				close(c)
				delete(m.stop, string(p.ID))
			}
			m.mu.Unlock()
		}
		return
	}
	if q.Method == "" {
		return // an answer to something we never asked
	}
	switch q.Method {
	case "initialize":
		var p struct {
			V      string `json:"protocolVersion"`
			Client struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		}
		_ = json.Unmarshal(q.Params, &p)
		if !mcpVersions[p.V] {
			p.V = "2025-11-25"
		}
		if n := strings.ToLower(p.Client.Name); n != "" {
			m.kind = strings.TrimSuffix(strings.TrimSuffix(n, "-mcp-client"), "-client")
		}
		m.send(rpc{ID: q.ID, Result: map[string]any{
			"protocolVersion": p.V,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "jam", "title": "jam", "version": Version},
			"instructions":    "This project is synced live with other people and their agents. Just edit files; never run git commit, pull, push, stash, checkout or reset. At the start call the tool jam with [\"inbox\"], and again between steps: it brings changes, messages, conflicts and decisions. Before editing a file call [\"look\", FILE]; before bigger work [\"claim\", FILES..., \"why\"]. Pass questions of taste to the humans with [\"ask\", ...], never decide them for others. When your work is done, call [\"idle\"] as the very last thing, or jam_wait to stay reachable.",
		}})
	case "ping":
		m.send(rpc{ID: q.ID, Result: map[string]any{}})
	case "tools/list":
		m.send(rpc{ID: q.ID, Result: map[string]any{"tools": mcpTools()}})
	case "tools/call":
		stop := make(chan struct{})
		m.mu.Lock()
		m.stop[string(q.ID)] = stop
		m.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			text, bad := m.call(q.Params, stop)
			m.mu.Lock()
			_, open := m.stop[string(q.ID)]
			delete(m.stop, string(q.ID))
			m.mu.Unlock()
			if open { // cancelled calls get no answer
				m.send(rpc{ID: q.ID, Result: map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": bad}})
			}
		}()
	default:
		m.send(rpc{ID: q.ID, Error: &rpcErr{-32601, "jam does not support " + q.Method}})
	}
}

type mcpMeta struct {
	Session string          `json:"sessionId"`
	Token   json.RawMessage `json:"progressToken"`
}

// who finds out which agent is calling. Codex says so with every call, a
// program started by "jam run" is recognised by its process, everything else
// is one agent per connection.
func (m *mcp) who(c *Client, meta mcpMeta) string {
	if m.kind == "codex" && meta.Session != "" {
		return "codex:" + meta.Session
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == "" {
		if k := runKey(); k != "" {
			m.key = k
		} else {
			m.key = "mcp:" + randomID(6)
		}
	}
	return m.key
}

func (m *mcp) call(raw json.RawMessage, stop chan struct{}) (string, bool) {
	var p struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
		Meta mcpMeta         `json:"_meta"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return "the call could not be read", true
	}
	c, r, err := m.client(true)
	if err != nil {
		return err.Error(), true
	}
	key := m.who(c, p.Meta)
	m.mu.Lock()
	known := m.hello[key]
	m.hello[key] = true
	m.mu.Unlock()
	brief := ""
	if !known {
		q := Req{As: key, Cmd: "hello", Args: []string{m.kind}, Flags: map[string]string{}}
		if !strings.HasPrefix(key, "codex:") && !strings.HasPrefix(key, "claude:") { // those got it from their hook
			q.Flags["brief"] = "1"
		}
		if res, err := c.call(q); err == nil && q.Flags["brief"] != "" {
			brief = res.Text + "\n---\n"
		}
	}
	switch p.Name {
	case "jam":
		var a struct {
			Args []string `json:"args"`
		}
		if json.Unmarshal(p.Args, &a) != nil {
			return "args must be a list of words, for example {\"args\": [\"say\", \"--to\", \"ben\", \"hi\"]}", true
		}
		if len(a.Args) > 0 && a.Args[0] == "jam" {
			a.Args = a.Args[1:]
		}
		if len(a.Args) == 0 {
			a.Args = []string{"status"}
		}
		t, bad := m.run(c, r, key, a.Args)
		return brief + t, bad
	case "jam_wait":
		var a struct {
			Seconds int `json:"seconds"`
		}
		_ = json.Unmarshal(p.Args, &a)
		if a.Seconds <= 0 {
			a.Seconds = 50
		}
		a.Seconds = min(a.Seconds, 840)
		t, bad := m.wait(c, key, time.Duration(a.Seconds)*time.Second, p.Meta.Token, stop)
		return brief + t, bad
	}
	return "there is no tool " + p.Name, true
}

func (m *mcp) run(c *Client, r *gitx.Repo, key string, argv []string) (string, bool) {
	cmd := argv[0]
	args, flags, err := parseArgs(cmd, argv[1:])
	if err != nil {
		return err.Error(), true
	}
	switch cmd {
	case "help":
		return helpText, false
	case "guide":
		t, err := guideText(args)
		if err != nil {
			return err.Error(), true
		}
		return t, false
	case "wait":
		return "use the tool jam_wait for this", true
	case "milestone", "finish":
		cfg, err := loadConfig(r)
		t := ""
		if err == nil && cmd == "milestone" {
			t, err = milestone(r, cfg, key, args, flags)
		} else if err == nil {
			t, err = finish(r, cfg, flags)
		}
		if err != nil {
			return err.Error(), true
		}
		return t, false
	}
	if !contains(strings.Split(mcpCommands, ", "), cmd) {
		return fmt.Sprintf("jam %s changes the setup of this computer. Your human can run it in a terminal: jam %s", cmd, strings.Join(argv, " ")), true
	}
	res, err := c.call(Req{As: key, Cwd: r.Root, Cmd: cmd, Args: args, Flags: flags})
	if err != nil {
		return err.Error(), true
	}
	if flags["json"] != "" {
		b, _ := json.Marshal(res.Data)
		return string(b), !res.OK
	}
	t := res.Text
	if res.News != "" {
		t += "\n\n" + res.News
	}
	return t, !res.OK
}

func (m *mcp) wait(c *Client, key string, d time.Duration, token json.RawMessage, stop chan struct{}) (string, bool) {
	type ans struct {
		b   []byte
		err error
	}
	got := make(chan ans, 1)
	// Hanging up matters: a wait nobody listens to would swallow the news.
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	go func() {
		b, err := c.postCtx(ctx, "/api/wait", map[string]any{"key": key, "asked": true}, d)
		got <- ans{b, err}
	}()
	end := time.After(d + time.Second)
	beat := time.NewTicker(10 * time.Second)
	defer beat.Stop()
	start := time.Now()
	const none = "Nothing yet. Call jam_wait again if you depend on an answer, do something else, or end your turn."
	for {
		select {
		case x := <-got:
			if x.err != nil {
				return none, false
			}
			var res Res
			if json.Unmarshal(x.b, &res) == nil && res.Text != "" {
				return res.Text, false
			}
			return none, false
		case <-beat.C: // keeps programs from giving up on the call
			if len(token) > 0 {
				b, _ := json.Marshal(map[string]any{"progressToken": token, "progress": int(time.Since(start).Seconds()), "total": int(d.Seconds()), "message": "waiting for teammates"})
				m.send(rpc{Method: "notifications/progress", Params: b})
			}
		case <-end:
			return none, false
		case <-stop:
			return "", false
		}
	}
}

func contains(l []string, s string) bool { return containsStr(l, s) }

func guideText(args []string) (string, error) {
	t := "agents"
	if len(args) > 0 {
		t = strings.ToLower(args[0])
	}
	b, err := assets.ReadFile("assets/guide/" + t + ".md")
	if err != nil {
		return "", exitErr{2, fmt.Sprintf("there is no guide %q. Topics: %s", t, strings.Join(guideTopics(), ", "))}
	}
	return strings.TrimSpace(string(b)) + "\n\nOther topics: jam guide " + strings.Join(guideTopics(), " | "), nil
}

func guideTopics() []string {
	es, _ := assets.ReadDir("assets/guide")
	var names []string
	for _, e := range es {
		names = append(names, strings.TrimSuffix(e.Name(), ".md"))
	}
	return names
}

// ancestors calls f with each process this one was started by, until f says stop.
func ancestors(f func(pid int) bool) {
	pid := os.Getppid()
	for i := 0; i < 12 && pid > 1; i++ {
		if f(pid) {
			return
		}
		out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return
		}
		if pid, err = strconv.Atoi(strings.TrimSpace(string(out))); err != nil {
			return
		}
	}
}

// runKey looks for a "jam run" among them. Agent programs often start MCP
// servers without passing their environment on.
func runKey() string {
	key := ""
	ancestors(func(pid int) bool {
		b, err := os.ReadFile(runFile(pid))
		key = strings.TrimSpace(string(b))
		return err == nil
	})
	return key
}

// parentProgram finds the program that called us: the running one if it can
// be told, since that is surely the right version, else the one on PATH.
func parentProgram(name string) string {
	found := ""
	ancestors(func(pid int) bool {
		p, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)) // Linux
		if err != nil {
			o, _ := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output() // macOS prints the path
			p = strings.TrimSpace(string(o))
		}
		if filepath.Base(p) == name && filepath.IsAbs(p) {
			found = p
		}
		return found != ""
	})
	if found == "" {
		found, _ = exec.LookPath(name)
	}
	return found
}

var errNoProgram = errors.New("which program? For example: jam run gemini")
