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

// isOurs recognises a hook that jam wrote, whatever jam was called then.
func isOurs(hook any, kind string) bool {
	h, _ := hook.(map[string]any)
	c, _ := h["command"].(string)
	return strings.HasSuffix(c, " hook "+kind+" event") || strings.HasSuffix(c, " hook "+kind+" wake")
}

// mergeHooks adds jam's hooks to a settings file and leaves the rest alone.
func mergeHooks(r *gitx.Repo, kind, bin string, remove bool) error {
	u, err := openUser(r, hookRel(kind))
	if err != nil {
		return err
	}
	if remove && !u.existed {
		return nil
	}
	root, err := u.object()
	if err != nil {
		return err
	}
	hooks, err := part[map[string]any](u, root, "hooks")
	if err != nil {
		return err
	}
	if hooks == nil {
		hooks = map[string]any{}
	}
	had := false
	for ev := range hooks {
		gs, err := part[[]any](u, hooks, ev)
		if err != nil {
			return err
		}
		keep := []any{}
		for _, g := range gs {
			m, _ := g.(map[string]any)
			hs, _ := m["hooks"].([]any)
			own := []any{}
			for _, h := range hs {
				if !isOurs(h, kind) {
					own = append(own, h)
				}
			}
			if len(own) == len(hs) {
				keep = append(keep, g)
				continue
			}
			had = true
			if len(own) > 0 { // the person added something to our group
				m["hooks"] = own
				keep = append(keep, m)
			}
		}
		if len(keep) == 0 && len(gs) > 0 {
			delete(hooks, ev)
		} else {
			hooks[ev] = keep
		}
	}
	if remove && !had {
		return nil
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
		return u.drop()
	}
	out, err := toJSON(root)
	if err != nil {
		return err
	}
	return u.write(out, had)
}

func hookRel(kind string) string {
	if kind == "codex" {
		return ".codex/hooks.json"
	}
	return ".claude/settings.local.json"
}

func hookFile(r *gitx.Repo, kind string) string { return filepath.Join(r.Root, hookRel(kind)) }

// ignoreLocally keeps files that only make sense on this computer out of git.
func ignoreLocally(r *gitx.Repo, pats ...string) error {
	out, err := r.Line("rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(r.Root, out)
	}
	b, err := os.ReadFile(out)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err // never replace what cannot be read
	}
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
	if to, err := filepath.EvalSymlinks(out); err == nil {
		out = to
	}
	return writeKept(out, []byte(s+add))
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
	rel := hookRel(kind)
	if err := ignoreLocally(r, "/"+rel); err != nil {
		return err
	}
	if out, _ := r.Run("ls-files", "--", rel); strings.TrimSpace(out) != "" {
		return fmt.Errorf("%s is shared in this project, but the hooks only fit this computer. Move it out of git first: git rm --cached %s", rel, rel)
	}
	if err := mergeHooks(r, kind, selfPath(), false); err != nil {
		return err
	}
	if kind == "codex" { // its shell cannot reach jam, MCP can
		return setupCodexMCP(r, false)
	}
	return nil
}

const tomlStart, tomlEnd = "# >>> jam (added by jam setup codex)", "# <<< jam"

func setupCodexMCP(r *gitx.Repo, remove bool) error {
	u, err := openUser(r, ".codex/config.toml")
	if err != nil {
		return err
	}
	s := string(u.old)
	i := strings.Index(s, tomlStart)
	if i >= 0 {
		j := strings.Index(s[i:], tomlEnd)
		if j < 0 {
			return fmt.Errorf("%s has a damaged jam section; remove it by hand", u.rel)
		}
		s = strings.TrimRight(s[:i], "\n") + "\n" + strings.TrimLeft(s[i+j+len(tomlEnd):], "\n")
		s = strings.TrimLeft(s, "\n")
	}
	if remove {
		if i < 0 {
			return nil
		}
		if strings.TrimSpace(s) == "" {
			return u.drop()
		}
		return u.write([]byte(s), true)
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
	return u.write([]byte(s), i >= 0)
}

// mcpFiles lists programs that read their MCP servers from a JSON file in the
// project.
var mcpFiles = map[string]string{"gemini": ".gemini/settings.json", "cursor": ".cursor/mcp.json"}

func setupMCP(r *gitx.Repo, kind string, remove bool) error {
	rel := mcpFiles[kind]
	if out, _ := r.Run("ls-files", "--", rel); !remove && strings.TrimSpace(out) != "" {
		return fmt.Errorf("%s is shared in this project, but the entry only fits this computer. Add it to your personal %s settings instead; the text is shown by: jam setup mcp", rel, kind)
	}
	u, err := openUser(r, rel)
	if err != nil {
		return err
	}
	root, err := u.object()
	if err != nil {
		return err
	}
	m, err := part[map[string]any](u, root, "mcpServers")
	if err != nil {
		return err
	}
	if m == nil {
		m = map[string]any{}
	}
	_, had := m["jam"]
	if remove && !had {
		return nil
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
		return u.drop()
	}
	out, err := toJSON(root)
	if err != nil {
		return err
	}
	return u.write(out, had)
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
	u, err := openUser(r, ".opencode/plugins/jam.js")
	if err != nil {
		return err
	}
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
	if u.existed && string(u.old) == js {
		return nil
	}
	return writeKept(u.path, []byte(js))
}

const agentsMark = "<!-- jam -->"

const agentsText = agentsMark + `
## Working together live (jam)

This folder is synced live with other people and their agents. Do not run git commit, pull, push, stash, checkout or reset here.

- At the start, and before each new step, run ` + "`jam inbox --as NAME`" + ` and act on what it says. NAME is a short name you choose once, for example gemini.
- Before editing a file: ` + "`jam look FILE --as NAME`" + `. Before a bigger piece of work: ` + "`jam claim FILES \"why\" --as NAME`" + `.
- When you would otherwise be idle, run ` + "`jam wait --as NAME`" + `; it returns as soon as someone needs you.
- ` + "`jam guide`" + ` explains conflicts, decisions and the dashboard.
`

// setupAgentsMD covers agent programs without hooks.
func setupAgentsMD(r *gitx.Repo, remove bool) error {
	u, err := openUser(r, "AGENTS.md")
	if err != nil {
		return err
	}
	s := string(u.old)
	if had := strings.Contains(s, agentsMark); had != remove {
		return nil
	}
	if remove {
		if !strings.Contains(s, agentsText) {
			return errors.New("the jam section in AGENTS.md was changed by someone. Delete it by hand; it starts with " + agentsMark)
		}
		if s = strings.Replace(s, agentsText, "", 1); strings.TrimSpace(s) == "" {
			return u.drop()
		}
		return u.write([]byte(s), true)
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if s != "" {
		s += "\n"
	}
	return u.write([]byte(s+agentsText), false)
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

func readClaude(r *gitx.Repo) (u *userFile, root, perms map[string]any, allow []any, err error) {
	if u, err = openUser(r, hookRel("claude")); err != nil {
		return
	}
	if root, err = u.object(); err != nil {
		return
	}
	if perms, err = part[map[string]any](u, root, "permissions"); err == nil {
		allow, err = part[[]any](u, perms, "allow")
	}
	return
}

func claudeAllowed(r *gitx.Repo) bool {
	_, _, _, l, err := readClaude(r)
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
	u, root, p, l, err := readClaude(r)
	if err != nil {
		return err
	}
	have := map[any]bool{}
	for _, x := range l {
		if s, ok := x.(string); ok {
			have[s] = true
		}
	}
	had := strings.Contains(string(u.old), " hook claude ")
	for _, x := range claudeRules() {
		if !have[x] {
			l = append(l, x)
		}
	}
	if p == nil {
		p = map[string]any{}
	}
	p["allow"] = l
	root["permissions"] = p
	out, err := toJSON(root)
	if err != nil {
		return err
	}
	if err := ignoreLocally(r, "/"+u.rel); err != nil {
		return err
	}
	return u.write(out, had)
}

func forbidClaude(r *gitx.Repo) error {
	u, root, p, l, err := readClaude(r)
	if err != nil || p == nil {
		return err
	}
	ours := map[string]bool{}
	for _, x := range claudeRules() {
		ours[x] = true
	}
	keep := []any{}
	for _, x := range l {
		if s, ok := x.(string); !ok || !ours[s] {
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
	if len(root) == 0 {
		return u.drop()
	}
	out, err := toJSON(root)
	if err != nil {
		return err
	}
	return u.write(out, true)
}

// disconnect takes jam out of the settings of one agent program.
func disconnect(r *gitx.Repo, kind string) error {
	files := map[string][]string{"claude": {hookRel("claude")}, "codex": {hookRel("codex"), ".codex/config.toml"}, "gemini": {mcpFiles["gemini"]}, "cursor": {mcpFiles["cursor"]}, "agents-md": {"AGENTS.md"}}
	for _, f := range files[kind] {
		u, err := openUser(r, f)
		if err != nil {
			return err
		}
		if done, err := u.restore(); err != nil {
			return err
		} else if done {
			continue
		}
		switch f { // changed since: take out only what is ours
		case ".codex/config.toml":
			err = setupCodexMCP(r, true)
		case "AGENTS.md":
			err = setupAgentsMD(r, true)
		case hookRel(kind):
			if kind == "claude" {
				err = forbidClaude(r)
			}
			if err == nil {
				err = mergeHooks(r, kind, "", true)
			}
		default:
			err = setupMCP(r, kind, true)
		}
		if err != nil {
			return err
		}
	}
	if kind == "opencode" {
		return setupOpenCode(r, true)
	}
	return nil
}
