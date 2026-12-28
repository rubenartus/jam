package app

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"jam/internal/engine"
	"jam/internal/gitx"
)

func shellQuote(s string) string {
	if !strings.ContainsAny(s, " '\"$`\\!*?[](){}<>|&;~#\t") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func selfPath() string {
	p, err := os.Executable()
	if err != nil {
		return "jam"
	}
	// Prefer the name on PATH: a package manager may move the real file.
	if q, err := exec.LookPath("jam"); err == nil {
		a, _ := filepath.EvalSymlinks(q)
		b, _ := filepath.EvalSymlinks(p)
		if a == b {
			if abs, err := filepath.Abs(q); err == nil {
				return abs
			}
		}
	}
	return p
}

type hookDef struct {
	event, matcher, arg string
	timeout             int
	rewake              bool
}

func hookDefs(kind string) []hookDef {
	edits := "Edit|Write|MultiEdit|NotebookEdit|Bash"
	if kind == "codex" {
		edits = "apply_patch|Edit|Write|Bash"
	}
	d := []hookDef{
		{event: "SessionStart", arg: "event", timeout: 20},
		{event: "UserPromptSubmit", arg: "event", timeout: 10},
		{event: "PreToolUse", matcher: edits, arg: "event", timeout: 10},
		{event: "PostToolUse", arg: "event", timeout: 10},
		{event: "Stop", arg: "event", timeout: 10},
	}
	if kind == "codex" {
		d = append(d, hookDef{event: "SessionEnd", arg: "event", timeout: 3})
	}
	if kind == "claude" {
		// This one stays behind while the agent is idle and wakes it up. Not
		// at SessionStart: Claude Code waits for those hooks before it begins.
		d = append(d, hookDef{event: "Stop", arg: "wake", timeout: 86400, rewake: true},
			hookDef{event: "SessionEnd", arg: "event", timeout: 3})
	}
	return d
}

func isOurs(group any, kind string) bool {
	b, _ := json.Marshal(group)
	return strings.Contains(string(b), " hook "+kind+" ")
}

// mergeHooks adds jam's hooks to a settings file and leaves the rest alone.
func mergeHooks(file, kind, bin string, remove bool) error {
	root := map[string]any{}
	b, err := os.ReadFile(file)
	if err == nil && len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &root); err != nil {
			return fmt.Errorf("%s is not valid JSON, so it was left alone: %v", file, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for ev, v := range hooks {
		gs, ok := v.([]any)
		if !ok {
			continue
		}
		keep := []any{}
		for _, g := range gs {
			if !isOurs(g, kind) {
				keep = append(keep, g)
			}
		}
		if len(keep) == 0 {
			delete(hooks, ev)
		} else {
			hooks[ev] = keep
		}
	}
	if !remove {
		for _, d := range hookDefs(kind) {
			h := map[string]any{"type": "command", "command": shellQuote(bin) + " hook " + kind + " " + d.arg, "timeout": d.timeout}
			if d.rewake {
				h["asyncRewake"] = true
			}
			g := map[string]any{"hooks": []any{h}}
			if d.matcher != "" {
				g["matcher"] = d.matcher
			}
			gs, _ := hooks[d.event].([]any)
			hooks[d.event] = append(gs, g)
		}
	}
	if len(hooks) > 0 {
		root["hooks"] = hooks
	} else {
		delete(root, "hooks")
	}
	if remove && len(root) == 0 {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if string(out)+"\n" == string(b) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return engine.WriteAtomic(file, append(out, '\n'), 0o644)
}

func hookFile(r *gitx.Repo, kind string) string {
	if kind == "codex" {
		return filepath.Join(r.Root, ".codex", "hooks.json")
	}
	return filepath.Join(r.Root, ".claude", "settings.local.json")
}

// ignoreLocally keeps files that only make sense on this computer out of git.
func ignoreLocally(r *gitx.Repo, pats ...string) error {
	out, err := r.Line("rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(r.Root, out)
	}
	b, _ := os.ReadFile(out)
	s := string(b)
	add := ""
	for _, p := range pats {
		if !strings.Contains("\n"+s+"\n", "\n"+p+"\n") {
			add += p + "\n"
		}
	}
	if add == "" {
		return nil
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	return engine.WriteAtomic(out, []byte(s+add), 0o644)
}

func present(kind string) bool {
	if _, err := exec.LookPath(kind); err == nil {
		return true
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(h, "."+kind))
	return err == nil
}

func setupAgent(r *gitx.Repo, kind string) error {
	f := hookFile(r, kind)
	rel, _ := filepath.Rel(r.Root, f)
	if err := ignoreLocally(r, "/"+filepath.ToSlash(rel)); err != nil {
		return err
	}
	if out, _ := r.Run("ls-files", "--", rel); strings.TrimSpace(out) != "" {
		return fmt.Errorf("%s is shared in this project, but the hooks only fit this computer. Move it out of git first: git rm --cached %s", rel, rel)
	}
	if err := mergeHooks(f, kind, selfPath(), false); err != nil {
		return err
	}
	if kind == "codex" { // its shell cannot reach jam, MCP can
		return setupCodexMCP(r, false)
	}
	return nil
}

const tomlStart, tomlEnd = "# >>> jam (added by jam setup codex)", "# <<< jam"

func setupCodexMCP(r *gitx.Repo, remove bool) error {
	f := filepath.Join(r.Root, ".codex", "config.toml")
	b, err := os.ReadFile(f)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s := string(b)
	if i := strings.Index(s, tomlStart); i >= 0 {
		j := strings.Index(s[i:], tomlEnd)
		if j < 0 {
			return fmt.Errorf("%s has a damaged jam section; remove it by hand", f)
		}
		s = strings.TrimRight(s[:i], "\n") + "\n" + strings.TrimLeft(s[i+j+len(tomlEnd):], "\n")
		s = strings.TrimLeft(s, "\n")
	}
	if remove {
		if strings.TrimSpace(s) == "" {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		}
		return engine.WriteAtomic(f, []byte(s), 0o644)
	}
	if out, _ := r.Run("ls-files", "--", ".codex/config.toml"); strings.TrimSpace(out) != "" {
		return fmt.Errorf(".codex/config.toml is shared in this project, but the entry only fits this computer. Add jam yourself: codex mcp add jam -- %s mcp --dir %s", shellQuote(selfPath()), shellQuote(r.Root))
	}
	if strings.Contains(s, "[mcp_servers.jam]") {
		return nil // set up by hand
	}
	if err := ignoreLocally(r, "/.codex/config.toml"); err != nil {
		return err
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if s != "" {
		s += "\n"
	}
	q := func(x string) string { b, _ := json.Marshal(x); return string(b) }
	s += tomlStart + "\n[mcp_servers.jam]\ncommand = " + q(selfPath()) + "\nargs = [\"mcp\", \"--dir\", " + q(r.Root) + "]\ntool_timeout_sec = 900\n" + tomlEnd + "\n"
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return engine.WriteAtomic(f, []byte(s), 0o644)
}

// mcpFiles lists programs that read their MCP servers from a JSON file in the
// project.
var mcpFiles = map[string]string{"gemini": ".gemini/settings.json", "cursor": ".cursor/mcp.json"}

func setupMCP(r *gitx.Repo, kind string, remove bool) error {
	rel := mcpFiles[kind]
	f := filepath.Join(r.Root, rel)
	if out, _ := r.Run("ls-files", "--", rel); !remove && strings.TrimSpace(out) != "" {
		return fmt.Errorf("%s is shared in this project, but the entry only fits this computer. Add it to your personal %s settings instead; the text is shown by: jam setup mcp", rel, kind)
	}
	root := map[string]any{}
	b, err := os.ReadFile(f)
	if err == nil && len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &root); err != nil {
			return fmt.Errorf("%s is not valid JSON, so it was left alone: %v", rel, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m, _ := root["mcpServers"].(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	delete(m, "jam")
	if !remove {
		m["jam"] = mcpEntry(r)
		if err := ignoreLocally(r, "/"+rel); err != nil {
			return err
		}
	}
	if root["mcpServers"] = m; len(m) == 0 {
		delete(root, "mcpServers")
	}
	if remove && len(root) == 0 {
		_ = os.Remove(f)
		return nil
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return engine.WriteAtomic(f, append(out, '\n'), 0o644)
}

func mcpEntry(r *gitx.Repo) map[string]any {
	return map[string]any{"command": selfPath(), "args": []string{"mcp", "--dir", r.Root}}
}

//go:embed assets/opencode.js
var openCodeJS string

func openCodeFile(r *gitx.Repo) string {
	return filepath.Join(r.Root, ".opencode", "plugins", "jam.js")
}

func openCodePlugin() (string, error) {
	q, err := json.Marshal(selfPath())
	return strings.Replace(openCodeJS, `"__JAM__"`, string(q), 1), err
}

// setupOpenCode installs the plugin that OpenCode 1 and 2 load by themselves.
func setupOpenCode(r *gitx.Repo, remove bool) error {
	f := openCodeFile(r)
	if remove {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		_ = os.Remove(filepath.Dir(f)) // only if nothing else is in there
		_ = os.Remove(filepath.Dir(filepath.Dir(f)))
		return nil
	}
	const rel = ".opencode/plugins/jam.js"
	if out, _ := r.Run("ls-files", "--", rel); strings.TrimSpace(out) != "" {
		return fmt.Errorf("%s is shared in this project, but it only fits this computer. Take it out of git first: git rm --cached %s", rel, rel)
	}
	// OpenCode 1 puts libraries for plugins next to them.
	if err := ignoreLocally(r, "/"+rel, "/.opencode/node_modules/"); err != nil {
		return err
	}
	js, err := openCodePlugin()
	if err != nil {
		return err
	}
	if b, err := os.ReadFile(f); err == nil && string(b) == js {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return engine.WriteAtomic(f, []byte(js), 0o644)
}

const agentsMark = "<!-- jam -->"

// setupAgentsMD covers agent programs without hooks.
func setupAgentsMD(r *gitx.Repo) error {
	f := filepath.Join(r.Root, "AGENTS.md")
	b, _ := os.ReadFile(f)
	s := string(b)
	if strings.Contains(s, agentsMark) {
		return nil
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if s != "" {
		s += "\n"
	}
	return engine.WriteAtomic(f, []byte(s+agentsMark+`
## Working together live (jam)

This folder is synced live with other people and their agents. Do not run git commit, pull, push, stash, checkout or reset here.

- At the start, and before each new step, run `+"`jam inbox --as NAME`"+` and act on what it says. NAME is a short name you choose once, for example gemini.
- Before editing a file: `+"`jam look FILE --as NAME`"+`. Before a bigger piece of work: `+"`jam claim FILES \"why\" --as NAME`"+`.
- When you would otherwise be idle, run `+"`jam wait --as NAME`"+`; it returns as soon as someone needs you.
- `+"`jam guide`"+` explains conflicts, decisions and the dashboard.
`), 0o644)
}

// everyday are the commands an agent needs. Not among them: "run" and "set",
// which can start other programs, and what ends or changes the setup.
var everyday = strings.Split(mcpCommands+", wait, milestone, conflicts, version", ", ")

func claudeRules() []string {
	var l []string
	for _, c := range everyday {
		if r := "Bash(jam " + c + ":*)"; !containsStr(l, r) {
			l = append(l, r)
		}
	}
	return l
}

func readClaude(r *gitx.Repo) (map[string]any, []any, error) {
	root := map[string]any{}
	b, err := os.ReadFile(hookFile(r, "claude"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &root); err != nil {
			return nil, nil, fmt.Errorf("%s is not valid JSON, so it was left alone: %v", hookFile(r, "claude"), err)
		}
	}
	p, _ := root["permissions"].(map[string]any)
	l, _ := p["allow"].([]any)
	return root, l, nil
}

func claudeAllowed(r *gitx.Repo) bool {
	_, l, err := readClaude(r)
	if err != nil {
		return true // nothing sensible to say about it
	}
	for _, x := range l {
		if x == "Bash(jam say:*)" || x == "Bash(jam:*)" {
			return true
		}
	}
	return false
}

// allowClaude lets Claude Code run the everyday commands here without asking.
// Only ever done because the human said so.
func allowClaude(r *gitx.Repo) error {
	root, l, err := readClaude(r)
	if err != nil {
		return err
	}
	have := map[any]bool{}
	for _, x := range l {
		have[x] = true
	}
	for _, x := range claudeRules() {
		if !have[x] {
			l = append(l, x)
		}
	}
	p, _ := root["permissions"].(map[string]any)
	if p == nil {
		p = map[string]any{}
	}
	p["allow"] = l
	root["permissions"] = p
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	f := hookFile(r, "claude")
	if err := ignoreLocally(r, "/.claude/settings.local.json"); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return engine.WriteAtomic(f, append(out, '\n'), 0o644)
}

func forbidClaude(r *gitx.Repo) error {
	root, l, err := readClaude(r)
	p, _ := root["permissions"].(map[string]any)
	if err != nil || p == nil {
		return err
	}
	ours := map[any]bool{}
	for _, x := range claudeRules() {
		ours[x] = true
	}
	keep := []any{}
	for _, x := range l {
		if !ours[x] {
			keep = append(keep, x)
		}
	}
	if len(keep) == len(l) {
		return nil
	}
	if p["allow"] = keep; len(keep) == 0 {
		delete(p, "allow")
	}
	if len(p) == 0 {
		delete(root, "permissions")
	}
	f := hookFile(r, "claude")
	if len(root) == 0 {
		return os.Remove(f)
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return engine.WriteAtomic(f, append(out, '\n'), 0o644)
}
