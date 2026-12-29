package engine

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"strings"

	"jam/internal/gitx"
)

// What arrives through the shared branch may change the project, and nothing
// else. This file knows the paths for which that is not a matter of course.

const (
	whyRuns     = "this file can start programs on this computer by itself, so it was not put in place yet"
	whyStranger = "this computer had its own, unshared file with this name"
)

// Commit messages come from others. What separates them in git's output is
// different in every run, so that no message can contain it.
var sepRec, sepField, sepEnd = separators()

func separators() (string, string, string) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	x := "jam-" + hex.EncodeToString(b)
	return x + "-r", x + "-f", x + "-e"
}

// fold spells a name the way the most forgiving disk reads it: macOS ignores
// upper and lower case and some invisible characters, Windows also what
// follows a colon, and dots and spaces at the end.
func fold(n string) string {
	n = strings.Map(func(r rune) rune {
		if r >= 0x200c && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x206a && r <= 0x206f || r == 0xfeff {
			return -1
		}
		return r
	}, n)
	if i := strings.IndexAny(n, ":\\"); i > 0 {
		n = n[:i]
	}
	return strings.ToLower(strings.TrimRight(n, " ."))
}

// badName says whether no file or folder of a project may have this name. No
// git makes such an entry by itself; somebody built it by hand.
func badName(n string) bool {
	if n == "" || n == "." || n == ".." || len(n) > 255 || strings.Contains(n, "/") {
		return true
	}
	f := fold(n)
	return f == ".git" || f == "git~1"
}

// badPath is badName for a whole path. A disk takes about 1000 bytes on a Mac.
func badPath(p, mode string) bool {
	if len(p) > 900 {
		return true
	}
	for _, n := range strings.Split(p, "/") {
		if badName(n) {
			return true
		}
	}
	return mode == "120000" && strings.HasPrefix(fold(path.Base(p)), ".gitmodules")
}

func foldPath(p string) string {
	ps := strings.Split(p, "/")
	for i := range ps {
		ps[i] = fold(ps[i])
	}
	return strings.Join(ps, "/")
}

// ownFile is for files that belong to one computer. They are neither taken
// from the others nor deleted because the others do not have them.
func ownFile(p, mode string) bool {
	p = foldPath(p)
	switch p {
	case ".jam", ".jam/local", ".jam/widgets": // folders, never a file or a link to somewhere else
		return true
	}
	return strings.HasPrefix(p, ".jam/local/") || strings.HasSuffix("/"+p, "/.claude/settings.local.json") || strings.HasSuffix("/"+p, "/.opencode/plugins/jam.js")
}

// Agent programs and editors read these on their own and start what they name.
// Project code, such as scripts and Godot plugins, is not meant: running that
// is what a shared project is for.
var runFiles = []string{
	".claude/settings.json", ".mcp.json",
	".codex/config.toml", ".codex/hooks.json",
	"opencode.json", "opencode.jsonc",
	".cursor/hooks.json", ".cursor/mcp.json",
	".gemini/settings.json",
	".vscode/tasks.json", ".vscode/mcp.json",
}
var runDirs = []string{
	".claude/hooks/", ".codex/hooks/", ".cursor/hooks/", ".gemini/hooks/", ".gemini/extensions/",
	".opencode/", // plugins, tools and settings
}

// runsByItself reports whether a new version of this file could make a
// computer run something merely by being there.
func runsByItself(p, mode string) bool {
	p = "/" + foldPath(p)
	for _, f := range runFiles {
		if strings.HasSuffix(p, "/"+f) || mode == "120000" && strings.HasSuffix(p, "/"+path.Dir(f)) && path.Dir(f) != "." {
			return true
		}
	}
	for _, d := range runDirs {
		if strings.Contains(p, "/"+d) || mode == "120000" && strings.HasSuffix(p+"/", "/"+d) {
			return true
		}
	}
	return false
}

// behindLink reports whether a folder on the way to this file is a link. For
// git the file does not exist then, and writing it would change another place.
func (e *Engine) behindLink(p string) bool { return e.linkOver(p) != "" }

func (e *Engine) linkOver(p string) string {
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		if fi, err := os.Lstat(e.disk(d)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return d
		}
	}
	return ""
}

// notForSharing says whether a file that was never shared is so on purpose.
func (e *Engine) notForSharing(p string) bool {
	if isSecret(p) && !e.C.AllowSecrets {
		return true
	}
	_, err := e.R.Run("check-ignore", "-q", "--no-index", "--", p)
	return err == nil
}

// inspect looks at the new shared state before anything is done with it, and
// returns the commit to go on with: the same one, or one on top without the
// entries that no project may have.
func (e *Engine) inspect(head, remote string) (string, error) {
	// A few hundred bytes can describe billions of files. This way of counting
	// them needs no memory in git; everything after it does.
	_, err := e.R.RunOpt(gitx.Opt{Max: 64 << 20}, "ls-tree", "-r", "-z", "--name-only", "--full-tree", remote)
	if gitx.TooMuch(err) {
		return "", e.pause("unsafe", "the latest shared state has far more files than a project can have. Nothing of it was taken over. Look at the last commits on the git server and take back the one that did this")
	}
	ch, err := e.R.Diff(head, remote)
	if err != nil {
		return "", err
	}
	bad := map[string]bool{}
	own := map[string]side{}
	var names []string
	for _, c := range ch {
		switch {
		case c.Status == "D":
			continue
		case badPath(c.Path, c.New[0]):
			bad[c.Path] = true
		case c.Status == "A" && ownFile(c.Path, c.New[0]):
			own[c.Path] = side{}
		default:
			continue
		}
		if len(names) < 3 {
			names = append(names, fmt.Sprintf("%.60q", c.Path))
		}
	}
	if len(bad)+len(own) == 0 {
		return remote, nil
	}
	stuck := func() (string, error) {
		return "", e.pause("unsafe", "the latest shared state has paths that no project may have, such as "+names[0]+". Nothing of it was taken over. Look at the last commits on the git server and take back the one that did this")
	}
	tree, err := e.R.Find(remote + "^{tree}")
	if err != nil {
		return "", err
	}
	if len(bad) > 0 {
		left := 2000
		if tree, err = e.without(tree, "", bad, &left); err != nil {
			return "", err // git could not run: try again
		} else if left < 0 {
			return stuck()
		}
	}
	if tree, err = e.editTree(tree, own); err != nil {
		return stuck()
	}
	id, err := e.R.RunOpt(gitx.Opt{Env: e.identity()}, "commit-tree", tree, "-p", remote, "-m", "jam: removed what must not be shared, for "+oneLine(e.C.Human))
	if err != nil {
		return "", err
	}
	id = strings.TrimSpace(id)
	// Git has the last word on what is a possible path.
	if _, err := e.idxTry("read-tree", id); err != nil {
		return stuck()
	}
	e.warnOnce("unsafe", fmt.Sprintf("The shared branch had entries that must not be shared or that no project may have (%s). jam took them out for everybody and did not put them on this computer. If nobody did this by mistake, somebody is trying to do harm: tell your human.", strings.Join(names, ", ")))
	return id, nil
}

func (e *Engine) idxTry(args ...string) (string, error) {
	idx := e.index() + ".try"
	_ = os.Remove(idx + ".lock") // left by one that was killed
	defer os.Remove(idx)
	return e.R.RunOpt(gitx.Opt{Env: []string{"GIT_INDEX_FILE=" + idx}}, args...)
}

// without rebuilds the folders that lead to bad entries. Git's own tools for
// this need an index, and an index refuses such paths.
func (e *Engine) without(tree, at string, bad map[string]bool, left *int) (string, error) {
	if *left--; *left < 0 {
		return tree, nil
	}
	out, err := e.R.Run("ls-tree", "-z", "--full-tree", tree)
	if err != nil {
		return "", err
	}
	var keep strings.Builder
	n := 0
	seen := map[string]bool{}
	for _, rec := range strings.Split(out, "\x00") {
		meta, name, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 || badName(name) || badPath(at+name, f[0]) || seen[name] {
			continue
		}
		seen[name] = true
		id := f[2]
		if f[1] == "tree" && under(bad, at+name+"/") {
			if id, err = e.without(id, at+name+"/", bad, left); err != nil {
				return "", err
			}
			if ls, err := e.R.Run("ls-tree", id); err != nil {
				return "", err
			} else if ls == "" {
				continue
			}
		}
		n++
		fmt.Fprintf(&keep, "%s %s %s\t%s\x00", f[0], f[1], id, name)
	}
	id, err := e.R.RunOpt(gitx.Opt{Stdin: []byte(keep.String())}, "mktree", "-z")
	return strings.TrimSpace(id), err
}

func under(m map[string]bool, dir string) bool {
	for p := range m {
		if strings.HasPrefix(p, dir) {
			return true
		}
	}
	return false
}
