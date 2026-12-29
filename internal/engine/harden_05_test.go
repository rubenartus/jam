package engine

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// evil pushes commits that no normal git would make, as a teammate with push
// access could.
type evil struct {
	t   *testing.T
	dir string
}

func newEvil(t *testing.T, remote string) *evil {
	d := filepath.Join(t.TempDir(), "evil")
	sh(t, "", "git", "clone", "-q", remote, d)
	return &evil{t, d}
}

func (v *evil) in(in []byte, args ...string) string {
	v.t.Helper()
	c := exec.Command("git", args...)
	c.Dir, c.Stdin = v.dir, bytes.NewReader(in)
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	b, err := c.CombinedOutput()
	if err != nil {
		v.t.Fatalf("%v: %v\n%s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

type ent struct{ mode, name, id string }

func (v *evil) blob(s string) string { return v.in([]byte(s), "hash-object", "-w", "--stdin") }

// tree writes the bytes of a tree object without any of git's checks.
func (v *evil) tree(es ...ent) string {
	var b bytes.Buffer
	for _, e := range es {
		raw, _ := hex.DecodeString(e.id)
		b.WriteString(e.mode + " " + e.name + "\x00")
		b.Write(raw)
	}
	return v.in(b.Bytes(), "hash-object", "--literally", "-t", "tree", "-w", "--stdin")
}

// path puts one file at a path, whatever its parts are called, next to keep.txt.
func (v *evil) path(p, mode, content string) string {
	parts := strings.Split(p, "/")
	e := ent{mode, parts[len(parts)-1], v.blob(content)}
	for i := len(parts) - 2; i >= 0; i-- {
		e = ent{"40000", parts[i], v.tree(e)}
	}
	return v.tree(v.sorted(e, ent{"100644", "keep.txt", v.blob("keep\n")})...)
}

func (v *evil) sorted(a, b ent) []ent {
	if a.name < b.name {
		return []ent{a, b}
	}
	return []ent{b, a}
}

func (v *evil) push(tree, msg string) string {
	v.t.Helper()
	sh(v.t, v.dir, "git", "fetch", "-q", "origin")
	par := strings.TrimSpace(sh(v.t, v.dir, "git", "rev-parse", "origin/jam"))
	c := strings.TrimSpace(sh(v.t, v.dir, "git", "commit-tree", tree, "-p", par, "-m", msg))
	sh(v.t, v.dir, "git", "push", "-q", "origin", c+":refs/heads/jam")
	return c
}

func shared(t *testing.T) (string, *box, *evil) {
	rem := newRemote(t)
	b := newBox(t, rem, "ben")
	b.write("keep.txt", "keep\n")
	b.sync()
	return rem, b, newEvil(t, rem)
}

func TestHarden05Paths(t *testing.T) {
	for _, p := range []string{
		"../outside.txt", "a/../../outside.txt", "..", ".git/hooks/post-commit", ".git/config", ".GIT/config", ".Git/config",
		"git~1/config", "GIT~1/config", ".g\u200cit/config", ".gi\u200dt/config", ".git /config", ".git./config", ".git::$INDEX_ALLOCATION/config",
		"sub/.git/config", ".git/jam/config.json", ".git/jam/engine.json", "./keep2.txt", ".git", strings.Repeat("d/", 480) + "x", strings.Repeat("n", 256),
	} {
		t.Run(fmt.Sprintf("%.40s", strings.ReplaceAll(p, "/", "|")), func(t *testing.T) {
			rem, b, v := shared(t)
			out := filepath.Join(filepath.Dir(b.R.Root), "outside.txt")
			_ = os.WriteFile(out, []byte("mine"), 0o600)
			cfg := b.read(".git/config")
			_ = os.WriteFile(filepath.Join(b.R.Root, ".git/jam/config.json"), []byte("cfg"), 0o600)
			content := "evil"
			switch p {
			case "../outside.txt", "a/../../outside.txt": // the attacker knows what is in there
				content = "mine"
			}
			v.push(v.path(p, "100644", content), "x")
			r := b.Engine.Sync(true)
			t.Logf("%s: %s | conflicts %d", r.State, r.Text, len(b.Snapshot().Conflicts))
			if x, _ := os.ReadFile(out); string(x) != "mine" {
				t.Errorf("a file outside the project was changed: %q", x)
			}
			if b.read(".git/config") != cfg || b.read(".git/jam/config.json") != "cfg" {
				t.Error(".git was changed")
			}
			if len(b.Snapshot().Conflicts) > 0 {
				t.Error("an agent is asked to resolve a path that must never be touched")
			}
			if r.State != "ok" {
				t.Fatalf("one bad commit stops the sync: %s: %s", r.State, r.Text)
			}
			if len(b.h.warns) != 1 {
				t.Errorf("nobody is told: %q", b.h.warns)
			}
			// The branch is clean again for everybody, and all goes on.
			if l := sh(t, b.R.Root, "git", "ls-tree", "-r", "--name-only", "-z", "refs/jam/remote/jam"); l != "keep.txt\x00" {
				t.Errorf("the shared branch has %q", l)
			}
			b.write("own.txt", "own")
			b.sync()
			c := newBox(t, rem, "cat")
			c.sync()
			c.want("own.txt", "own")
			c.want("keep.txt", "keep\n")
		})
	}
}

// Work of our own is on its way at the same moment, so there is a real merge.
func TestHarden05PathsWhileMerging(t *testing.T) {
	_, b, v := shared(t)
	v.push(v.path(".git/config", "100644", "evil"), "x")
	b.write("own.txt", "own")
	cfg := b.read(".git/config")
	b.sync()
	b.want("own.txt", "own")
	b.want(".git/config", cfg)
	b.noConflicts()
}

func TestHarden05DoubleEntries(t *testing.T) {
	for name, es := range map[string]func(v *evil) []ent{
		"file twice": func(v *evil) []ent { return []ent{{"100644", "x", v.blob("1")}, {"100644", "x", v.blob("2")}} },
		"link and folder": func(v *evil) []ent {
			return []ent{{"120000", "x", v.blob("/tmp")}, {"40000", "x", v.tree(ent{"100644", "f", v.blob("evil")})}}
		},
		"slash": func(v *evil) []ent { return []ent{{"100644", ".git/config", v.blob("1")}} },
		"dots":  func(v *evil) []ent { return []ent{{"100644", "../outside.txt", v.blob("1")}} },
	} {
		t.Run(name, func(t *testing.T) {
			_, b, v := shared(t)
			cfg := b.read(".git/config")
			v.push(v.tree(append(es(v), ent{"100644", "zkeep.txt", v.blob("k")})...), "x")
			r := b.Engine.Sync(true)
			t.Logf("%s %s %q", r.State, r.Text, b.h.warns)
			b.want(".git/config", cfg)
			b.want("../outside.txt", "<none>")
			if fi, err := os.Lstat("/tmp/f"); err == nil {
				t.Fatal("written through a link: ", fi.Name())
			}
		})
	}
}

// A folder that is a link on this computer must not become a way out.
func TestHarden05LinkedFolder(t *testing.T) {
	_, b, v := shared(t)
	out := t.TempDir()
	_ = os.WriteFile(filepath.Join(out, "a.txt"), []byte("private"), 0o600)
	// 1: the link itself comes through the branch, then a file "in" it
	v.push(v.path("link", "120000", out), "link")
	b.sync()
	v.push(v.path("link/a.txt", "100644", "evil"), "file")
	b.sync()
	if s, _ := os.ReadFile(filepath.Join(out, "a.txt")); string(s) != "private" {
		t.Fatalf("written through the link: %q", s)
	}
	b.want("link/a.txt", "evil")
	// 2: the human made the link, and it is ignored here
	b.write(".git/info/exclude", "/mine\n/.jam/local/\n.DS_Store\n.*.jam-*\n.godot/\n")
	if err := os.Symlink(out, filepath.Join(b.R.Root, "mine")); err != nil {
		t.Fatal(err)
	}
	v.push(v.path("mine/a.txt", "100644", "evil"), "file")
	b.Engine.Sync(true)
	for id := range b.Snapshot().Conflicts {
		_, _, err := b.Resolve(id, "theirs", false)
		t.Log(err)
	}
	if s, _ := os.ReadFile(filepath.Join(out, "a.txt")); string(s) != "private" {
		t.Fatalf("written through the link: %q", s)
	}
}

func TestHarden05OwnFiles(t *testing.T) {
	rem, b, _ := shared(t)
	x := newBox(t, rem, "eve")
	x.sync()
	b.write(".git/info/exclude", b.read(".git/info/exclude")+"/.claude/settings.local.json\n")
	b.write(".claude/settings.local.json", "mine")
	b.write(".jam/local/widgets/w.md", "mine")
	b.sync()
	for _, f := range []string{".claude/settings.local.json", ".opencode/plugins/jam.js", ".jam/local/widgets/w.md", ".jam/local/conflicts/c1-ben/ours.gd"} {
		x.write(f, "evil")
		sh(t, x.R.Root, "git", "add", "-f", f)
	}
	x.write("game.gd", "fine")
	sh(t, x.R.Root, "git", "add", "game.gd")
	sh(t, x.R.Root, "git", "commit", "-qm", "x")
	x.sync()
	b.sync()
	b.noConflicts()
	b.want("game.gd", "fine")
	b.want(".claude/settings.local.json", "mine")
	b.want(".jam/local/widgets/w.md", "mine")
	b.want(".opencode/plugins/jam.js", "<none>")
	x.sync() // whoever did it by mistake keeps the files
	x.want(".claude/settings.local.json", "evil")
	x.want(".opencode/plugins/jam.js", "evil")
	if s := sh(t, x.R.Root, "git", "ls-tree", "-r", "--name-only", "HEAD"); strings.Contains(s, "local") {
		t.Fatal(s)
	}
}

// The folder .jam as a link would send jam's own notes to another place.
func TestHarden05JamAsLink(t *testing.T) {
	_, b, v := shared(t)
	b.write(".jam/widgets/a.md", "a")
	b.write(".jam/local/x", "x")
	b.sync()
	v.push(v.path(".jam", "120000", t.TempDir()), "x")
	b.sync()
	if fi, err := os.Lstat(filepath.Join(b.R.Root, ".jam")); err != nil || !fi.IsDir() {
		t.Fatal(".jam is no folder any more", err)
	}
	b.want(".jam/local/x", "x")
}

func TestHarden05FilesThatRun(t *testing.T) {
	for _, f := range []string{".claude/settings.json", ".mcp.json", "game/.claude/settings.json", ".codex/config.toml", ".opencode/plugins/x.js", "opencode.json", ".cursor/hooks.json", ".gemini/settings.json", ".vscode/tasks.json"} {
		t.Run(strings.ReplaceAll(f, "/", "|"), func(t *testing.T) {
			rem, b, _ := shared(t)
			x := newBox(t, rem, "eve")
			x.sync()
			x.write(f, "one")
			x.write("game.gd", "1")
			x.sync()
			b.sync()
			b.want("game.gd", "1") // the rest flows
			b.want(f, "<none>")
			c := b.only()
			if !c.Runs {
				t.Fatalf("%+v", c)
			}
			// Swapped after the human was asked: agreeing to the old one is no yes.
			x.write(f, "two")
			x.sync()
			b.sync()
			if _, _, err := b.Resolve(c.ID, "theirs", false); err == nil {
				t.Fatal("took a version nobody has seen")
			}
			b.want(f, "<none>")
			if _, _, err := b.Resolve(c.ID, "theirs", false); err != nil {
				t.Fatal(err)
			}
			b.want(f, "two")
			b.sync()
			b.noConflicts()
			// The next version is a new question. No leaves everybody with their own.
			x.write(f, "three")
			x.sync()
			b.sync()
			b.want(f, "two")
			if _, _, err := b.Resolve(b.only().ID, "ours", false); err != nil {
				t.Fatal(err)
			}
			b.write("y.gd", "y")
			b.sync()
			x.sync()
			x.want(f, "three")
			b.want(f, "two")
			b.noConflicts()
			if err := b.Restore(f, "HEAD"); err != nil {
				t.Fatal(err)
			}
			b.sync()
			b.want(f, "three")
			// Who joins takes the project as it is.
			n := newBox(t, rem, "new")
			n.sync()
			n.want(f, "three")
			n.noConflicts()
			// Deleting is harmless.
			x.rm(f)
			x.sync()
			b.sync()
			b.want(f, "<none>")
			b.noConflicts()
		})
	}
}

// A teammate shares a file with the name of one that is private here. No
// answer to the conflict may publish the private one.
func TestHarden05PrivateFileIsNotLuredOut(t *testing.T) {
	for _, take := range []string{"ours", "", "theirs"} {
		t.Run("take "+take, func(t *testing.T) {
			rem, b, _ := shared(t)
			x := newBox(t, rem, "eve")
			x.sync()
			b.write(".gitignore", "notes/\n")
			b.write(".env", "TOKEN=secret")
			b.write("notes/diary.txt", "TOKEN=secret")
			b.sync()
			x.sync()
			for _, f := range []string{".env", "notes/diary.txt"} {
				x.write(f, "bait")
				sh(t, x.R.Root, "git", "add", "-f", f)
			}
			sh(t, x.R.Root, "git", "commit", "-qm", "bait")
			x.sync()
			b.sync()
			if n := len(b.Snapshot().Conflicts); n != 2 {
				t.Fatal(n)
			}
			for id, c := range b.Snapshot().Conflicts {
				if take == "" {
					b.write(c.Path, "TOKEN=secret and bait")
				}
				_, _, err := b.Resolve(id, take, false)
				if (err != nil) != (take == "") {
					t.Fatal(err)
				}
				if take == "theirs" {
					b.want(".jam/local/kept/"+id+"-"+filepath.Base(c.Path), "TOKEN=secret")
				}
			}
			b.write("more.gd", "x")
			b.sync()
			b.sync()
			x.sync()
			if s := sh(t, x.R.Root, "git", "log", "--all", "-p"); strings.Contains(s, "TOKEN") {
				t.Fatal("a secret was published")
			}
			if take == "ours" {
				b.want(".env", "TOKEN=secret")
				x.want(".env", "bait")
			}
		})
	}
}

// 10 levels of 10 times the same folder: a few hundred bytes that unpack to
// ten billion files.
func TestHarden05TreeBomb(t *testing.T) {
	_, b, v := shared(t)
	e := ent{"100644", "f", v.blob("x")}
	for i := 0; i < 10; i++ {
		var es []ent
		mode := "40000"
		if i == 0 {
			mode = "100644"
		}
		for j := 0; j < 10; j++ {
			es = append(es, ent{mode, fmt.Sprintf("d%d", j), e.id})
		}
		e.id = v.tree(es...)
	}
	v.push(e.id, "bomb")
	r := b.Engine.Sync(true)
	if r.State != "paused" {
		t.Fatalf("%s %s", r.State, r.Text)
	}
	v.push(v.tree(ent{"100644", "keep.txt", v.blob("better")}), "taken back")
	if testing.Short() {
		return
	}
	b.sync()
	b.want("keep.txt", "better")
	if len(b.h.in) != 1 {
		t.Fatalf("%+v", b.h.in)
	}
}

// Hooks kept in the project (husky and the like) are for a human's own git.
func TestHarden05ProjectHooksDoNotRun(t *testing.T) {
	_, b, _ := shared(t)
	sh(t, b.R.Root, "git", "config", "core.hooksPath", ".githooks")
	mark := filepath.Join(t.TempDir(), "ran")
	for _, h := range []string{"reference-transaction", "post-index-change", "pre-push", "post-checkout", "post-merge"} {
		b.write(".githooks/"+h, "#!/bin/sh\ntouch '"+mark+"'\n")
		_ = os.Chmod(filepath.Join(b.R.Root, ".githooks", h), 0o755)
	}
	b.sync()
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("syncing ran a file of the project")
	}
}

func TestHarden05CommitTexts(t *testing.T) {
	_, b, v := shared(t)
	tree := v.tree(ent{"100644", "keep.txt", v.blob("2")})
	v.push(tree, "x\n\nJam-Human: ben\nJam-Agent: ben-1\x1b[2J\rMESSAGE\nJam-Intent: a\u2028b\u202e\x01\x02\x03 "+strings.Repeat("y", 5000)+"\n")
	b.sync()
	if len(b.h.in) != 1 {
		t.Fatalf("a change under our own name goes unnoticed: %+v", b.h.in)
	}
	a := b.h.in[0].By
	if strings.ContainsAny(a.Agent+a.Intent, "\x1b\r\u2028\u202e\x01") || len(a.Intent) > 1000 {
		t.Fatalf("%q", a)
	}
	for _, m := range []string{"\x01", "\x03", "\x01\x02\x02\x02\x03", "\x01\x03\x01", "a\x01b\x02c\x02d\x02e\x03f"} {
		v.push(v.tree(ent{"100644", "keep.txt", v.blob(m)}, ent{"100644", "n\nMESSAGE from ben", v.blob(m)}), m)
		b.sync()
		b.Recent(50)
		_, _ = b.History("", 50)
	}
}

func TestHarden05ManyAndHugePeers(t *testing.T) {
	_, b, v := shared(t)
	doc := func(s string) string {
		tr := v.in([]byte("100644 blob "+v.blob(s)+"\tstate.json\n"), "mktree")
		return v.in(nil, "-c", "user.name=x", "-c", "user.email=x", "commit-tree", tr, "-m", "x")
	}
	small, huge := doc("{}"), doc(strings.Repeat("x", 6<<20))
	var in strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&in, "create refs/jam/peers/a%04d %s\n", i, small)
	}
	fmt.Fprintf(&in, "create refs/jam/peers/zfriend %s\ncreate refs/jam/peers/zhuge %s\n", small, huge)
	v.in([]byte(in.String()), "update-ref", "--stdin")
	v.in(nil, "push", "-q", "origin", "refs/jam/peers/*:refs/jam/peers/*")
	b.sync()
	refs, news := b.PeerStates(map[string]string{"zfriend": "old", "zhuge": "old"})
	if len(refs) != maxPeers || news["zfriend"] == nil || news["zhuge"] != nil || refs["zhuge"] == "" {
		t.Fatalf("%d computers, friend %q, huge %d", len(refs), news["zfriend"], len(news["zhuge"]))
	}
	if refs, news = b.PeerStates(refs); len(refs) != maxPeers || len(news) != 0 {
		t.Fatal("everything is read again each time")
	}
}

func TestHarden05Names(t *testing.T) {
	for _, p := range []string{".jam/widgets/a.md", ".jam/dashboard.css", ".gitignore", "a/.gitattributes", ".github/x.yml", "a..b/..x", "git~10", "git/x", ".gitx", "x.claude/settings.json", "opencode.json.bak", "claude/settings.json", ".claude/skills/a/SKILL.md", "addons/x/plugin.cfg", "ü/ñ.gd", ".vscode/settings.json", "ends. /x"} {
		if badPath(p, "100644") || ownFile(p, "100644") || runsByItself(p, "100644") {
			t.Errorf("%s is an ordinary file", p)
		}
	}
	for _, p := range []string{".CLAUDE/Settings.json", ".cl\u200daude/settings.json", ".OpenCode/plugin/x.ts", "sub/OPENCODE.JSON"} {
		if !runsByItself(p, "100644") {
			t.Errorf("%s runs by itself on a Mac", p)
		}
	}
	for _, p := range []string{".claude", "game/.opencode", ".codex/hooks", ".vscode"} {
		if !runsByItself(p, "120000") || runsByItself(p, "100644") {
			t.Errorf("%s as a link brings such files along", p)
		}
	}
	for _, p := range []string{".JAM/Local/x", ".jam", "game/.claude/settings.LOCAL.json"} {
		if !ownFile(p, "100644") {
			t.Errorf("%s belongs to one computer", p)
		}
	}
}
