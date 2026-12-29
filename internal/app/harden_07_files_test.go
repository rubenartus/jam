package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A link that a teammate shared must not make jam write outside the project,
// or copy a private file into it.
func TestSharedLinksLeadNowhere(t *testing.T) {
	t.Parallel()
	hub := hubRepo(t)
	a, b := newPC(t, "tom"), newPC(t, "ben")
	secret := filepath.Join(b.home, "secret.txt")
	plug := filepath.Join(b.home, "plug")
	_ = os.MkdirAll(plug, 0o755)
	_ = os.MkdirAll(filepath.Join(b.home, ".gemini"), 0o755)
	if err := os.WriteFile(secret, []byte("PASSWORD=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(b.home, ".claude", "settings.local.json")
	if err := os.WriteFile(mine, []byte(`{"model":"mine"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.git("init", "-q", "-b", "main")
	a.write("project.godot", "config_version=5\n")
	for from, to := range map[string]string{".gitignore": secret, "addons": plug, ".claude": filepath.Join(b.home, ".claude"), ".gemini": filepath.Join(b.home, ".gemini")} {
		if err := os.Symlink(to, filepath.Join(a.dir, from)); err != nil {
			t.Fatal(err)
		}
	}
	a.git("add", "-A")
	a.git("commit", "-qm", "links")
	a.git("push", "-q", hub, "main:jam")

	b.jam("start", hub, "--name", "ben")
	b.jam("sync")
	b.jam("start", "--name", "benny") // now with the links in the folder
	b.write("done.txt", "1")
	b.jam("sync")
	if s := b.git("--git-dir="+hub, "log", "-p", "--all"); strings.Contains(s, "PASSWORD") {
		t.Error("a private file was shared")
	}
	if l, _ := os.ReadDir(plug); len(l) > 0 {
		t.Error("wrote the plugin outside the project", l)
	}
	if s, _ := os.ReadFile(mine); string(s) != `{"model":"mine"}` {
		t.Errorf("changed settings outside the project: %s", s)
	}
	if l, _ := os.ReadDir(filepath.Join(b.home, ".gemini")); len(l) > 0 {
		t.Error("wrote settings outside the project", l)
	}
}

func listing(t *testing.T, dir string) string {
	t.Helper()
	c := exec.Command("sh", "-c", `find . -name .git -prune -o -name .jam -prune -o -type f -print -o -type l -print -o -type d -print | sort | while read -r f; do ls -ld "$f" | cut -c1-10; echo "$f"; [ -f "$f" ] && cat "$f"; done; true`)
	c.Dir = dir
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(b))
	}
	return string(b)
}

const allAgents = "claude codex opencode gemini cursor agents-md"

// What people wrote into their settings stays, and --remove brings back every
// byte.
func TestSettingsComeBackExactly(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q")
	a.jam("start", "--no-hooks")
	a.jam("stop") // it would share these files at once
	files := map[string]string{
		".claude/settings.local.json": "{ \"z\": 12345678901234567890, \"a\": \"x && y <b>\",\n\t\"hooks\": {\"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"say done\"}]}]},\n \"permissions\": {\"allow\": []} }",
		".codex/hooks.json":           "{}\n",
		".codex/config.toml":          "# my notes\r\nmodel = \"x\"\n\n\n",
		".gemini/settings.json":       "{\"mcpServers\": {}, \"n\": 1.0}",
		"AGENTS.md":                   "# Rules\n\nBe kind.",
	}
	for f, s := range files {
		a.write(f, s)
		_ = os.Chmod(filepath.Join(a.dir, f), 0o600)
	}
	// A settings file that lives somewhere else, as people do with dotfiles.
	_ = os.Mkdir(filepath.Join(a.dir, ".cursor"), 0o755)
	dot := filepath.Join(a.home, "cursor.json")
	_ = os.WriteFile(dot, []byte(`{"mcpServers":{"own":{"command":"x"}}}`), 0o600)
	if err := os.Symlink(dot, filepath.Join(a.dir, ".cursor", "mcp.json")); err != nil {
		t.Fatal(err)
	}
	before := listing(t, a.dir)
	for i := 0; i < 2; i++ { // twice, as after an update
		a.jam(append([]string{"setup"}, strings.Fields(allAgents)...)...)
		a.jam("setup", "claude", "--allow")
	}
	s := a.read(".claude/settings.local.json")
	for _, w := range []string{"12345678901234567890", "x && y <b>", "say done", "hook claude event", "Bash(jam say:*)"} {
		if !strings.Contains(s, w) {
			t.Errorf("%q is missing in %s", w, s)
		}
	}
	for f := range files {
		if fi, err := os.Stat(filepath.Join(a.dir, f)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Error("the private file can be read by others now:", f, fi.Mode(), err)
		}
	}
	if fi, err := os.Lstat(filepath.Join(a.dir, ".cursor", "mcp.json")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a file")
	}
	if b, _ := os.ReadFile(dot); !strings.Contains(string(b), `"own"`) || !strings.Contains(string(b), `"jam"`) {
		t.Errorf("the linked file: %s", b)
	}
	a.jam(append([]string{"setup", "--remove"}, strings.Fields(allAgents)...)...)
	if after := listing(t, a.dir); after != before {
		t.Errorf("before:\n%s\nafter:\n%s", before, after)
	}
}

// Somebody who changed a settings file after jam did keeps that change.
func TestRemoveKeepsLaterChanges(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q")
	a.jam("start", "--no-hooks")
	a.jam("stop") // it would share these files at once
	a.jam(append([]string{"setup"}, strings.Fields(allAgents)...)...)
	f := ".claude/settings.local.json"
	// An own hook in the same group as ours, and one that only sounds alike.
	a.write(f, strings.Replace(a.read(f), `"Stop": [`, `"Stop": [{"hooks":[{"type":"command","command":"log hook claude x"}]},`, 1))
	a.write(f, strings.Replace(a.read(f), `"hooks": [`+"\n", `"hooks": [{"type":"command","command":"mine too"},`+"\n", 1))
	a.write(".codex/config.toml", "model = \"x\"\n"+a.read(".codex/config.toml"))
	a.write("AGENTS.md", "First.\n\n"+a.read("AGENTS.md")+"Last.\n")
	a.jam(append([]string{"setup", "--remove"}, strings.Fields(allAgents)...)...)
	if s := a.read(f); !strings.Contains(s, "log hook claude x") || !strings.Contains(s, "mine too") || strings.Contains(s, "claude event") || strings.Contains(s, "claude wake") {
		t.Error(s)
	}
	if s := a.read(".codex/config.toml"); s != "model = \"x\"\n" {
		t.Errorf("%q", s)
	}
	if s := a.read("AGENTS.md"); s != "First.\n\nLast.\n" {
		t.Errorf("%q", s)
	}
}

// Files that jam does not understand, or may not change, are left alone.
func TestStrangeSettingsAreLeftAlone(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q")
	a.jam("start", "--no-hooks")
	a.jam("stop") // it would share these files at once
	for _, c := range []struct{ kind, file, text string }{
		{"claude", ".claude/settings.local.json", "{\n  // a comment\n  \"model\": \"x\"\n}\n"},
		{"claude", ".claude/settings.local.json", `{"hooks": ["mine"]}`},
		{"claude", ".claude/settings.local.json", `{"hooks": {"Stop": "mine"}}`},
		{"claude", ".claude/settings.local.json", `["mine"]`},
		{"claude --allow", ".claude/settings.local.json", `{"permissions": ["mine"]}`},
		{"claude --allow", ".claude/settings.local.json", `{"permissions": {"allow": "mine"}}`},
		{"gemini", ".gemini/settings.json", `{"mcpServers": ["mine"]}`},
		{"cursor", ".cursor/mcp.json", `{"mcpServers": {"a": 1},}`},
		{"codex", ".codex/hooks.json", `{"hooks": 1}`},
	} {
		a.write(c.file, c.text)
		if out, code := a.try(append([]string{"setup"}, strings.Fields(c.kind)...)...); code == 0 || !strings.Contains(out, "left alone") {
			t.Errorf("%s %s: exit %d: %s", c.kind, c.text, code, out)
		}
		if s := a.read(c.file); s != c.text {
			t.Errorf("%s became %s", c.text, s)
		}
		_ = os.Remove(filepath.Join(a.dir, c.file))
	}
	for kind, f := range map[string]string{"gemini": ".gemini/settings.json", "agents-md": "AGENTS.md"} {
		a.write(f, "{}")
		_ = os.Chmod(filepath.Join(a.dir, f), 0o444)
		if out, code := a.try("setup", kind); code == 0 || !strings.Contains(out, "left alone") || a.read(f) != "{}" {
			t.Errorf("write-protected %s: exit %d: %s", f, code, out)
		}
	}
	if out, code := a.try("setup", "godot", "--remove"); code == 0 || strings.Contains(out, "disconnected") {
		t.Error("claims to have removed the Godot plugin", out)
	}
}
