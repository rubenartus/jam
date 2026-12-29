package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"jam/internal/engine"
)

// findGodot returns the folder with project.godot, relative to root ("." for
// the root itself), or "-".
func findGodot(root string) string {
	if all := findGodots(root); len(all) > 0 {
		return all[0]
	}
	return "-"
}

// findGodots lists all Godot projects in the repository, such as a client and
// a server. A repository full of examples gets the plugin only in the first.
func findGodots(root string) []string {
	if _, err := os.Stat(filepath.Join(root, "project.godot")); err == nil {
		return []string{"."}
	}
	var out []string
	for _, pat := range []string{"*/project.godot", "*/*/project.godot"} {
		m, _ := filepath.Glob(filepath.Join(root, pat))
		for _, f := range m {
			rel, _ := filepath.Rel(root, filepath.Dir(f))
			rel = filepath.ToSlash(rel)
			if !strings.HasPrefix(rel, ".") && !strings.HasPrefix(filepath.Base(rel), ".") && !strings.HasPrefix(rel, "addons/") {
				out = append(out, rel)
			}
		}
	}
	if len(out) > maxGodots {
		out = out[:1]
	}
	return out
}

const (
	maxGodots = 5
	pluginRes = "res://addons/jam/plugin.cfg"
	turnedOff = "turned_off.txt" // written by the plugin when the human turns it off
)

var (
	enabledRe = regexp.MustCompile(`^enabled[ \t]*=[ \t]*PackedStringArray\(`)
	configRe  = regexp.MustCompile(`(?m)^config_version[ \t]*=[ \t]*(\d+)`)
	oldGodot  = regexp.MustCompile(`(?m)^config/features[ \t]*=.*"4\.[0-2]"`)
	ourScript = regexp.MustCompile(`(?m)^script="(plugin|jam_\d+)\.gd"`)
)

// editorPlugins finds the list of enabled plugins in a project.godot. at is
// the place right after the section's title, or -1; from and to enclose the
// list, or are -1. Only the start of a line outside of a text counts.
func editorPlugins(src string) (at, from, to int) {
	at, from, to = -1, -1, -1
	in, text := false, false
	for i, start := 0, true; i < len(src); i++ {
		if start && !text {
			start = false
			rest := src[i:]
			switch {
			case strings.HasPrefix(rest, "[") && !in:
				if strings.HasPrefix(rest, "[editor_plugins]") {
					in, at = true, i+len("[editor_plugins]")
				}
			case strings.HasPrefix(rest, "["):
				return
			case strings.HasPrefix(rest, ";"):
				if n := strings.IndexByte(rest, '\n'); n >= 0 {
					i += n
					start = true
					continue
				}
				return
			case in:
				if m := enabledRe.FindString(rest); m != "" {
					from = i + len(m)
					for j, q := from, false; j < len(src); j++ {
						if src[j] == '"' {
							q = !q
						} else if src[j] == ')' && !q {
							return at, from, j
						}
					}
					return at, -1, -1
				}
			}
		}
		switch src[i] {
		case '\\':
			if text {
				i++
			}
		case '"':
			text = !text
		case '\n':
			start = true
		}
	}
	return
}

func pluginOn(src string) bool {
	_, from, to := editorPlugins(src)
	return from >= 0 && strings.Contains(src[from:to], `"`+pluginRes+`"`)
}

// enablePlugin edits project.godot; done is false when nothing had to change.
func enablePlugin(src string) (string, bool) {
	q := `"` + pluginRes + `"`
	nl := "\n"
	if strings.Contains(src, "\r\n") {
		nl = "\r\n"
	}
	at, from, to := editorPlugins(src)
	switch {
	case pluginOn(src):
		return src, false
	case from >= 0:
		in := strings.TrimRight(strings.TrimSpace(src[from:to]), ", \t\r\n")
		if in != "" {
			in += ", "
		}
		return src[:from] + in + q + src[to:], true
	case at >= 0:
		return src[:at] + nl + nl + "enabled=PackedStringArray(" + q + ")" + src[at:], true
	}
	return strings.TrimRight(src, "\r\n") + nl + nl + "[editor_plugins]" + nl + nl + "enabled=PackedStringArray(" + q + ")" + nl, true
}

// noPlugin says why the plugin cannot or must not be in a Godot project. asked
// is true when the human wants it now, whatever was decided before.
func noPlugin(root, sub string, asked bool) string {
	dir := filepath.Join(root, sub)
	addon := filepath.Join(dir, "addons", "jam")
	name := filepath.ToSlash(filepath.Join(sub, "project.godot"))
	b, err := os.ReadFile(filepath.Join(dir, "project.godot"))
	if err != nil {
		return "cannot read " + name
	}
	if m := configRe.FindSubmatch(b); m != nil && len(m[1]) == 1 && m[1][0] < '5' {
		return name + " is from Godot 3; the plugin needs Godot 4.3 or newer"
	}
	if oldGodot.Match(b) {
		return name + " is from Godot 4.0 to 4.2; the plugin needs Godot 4.3 or newer"
	}
	if c, err := os.ReadFile(filepath.Join(addon, "plugin.cfg")); err == nil && len(c) > 0 && !ourScript.Match(c) {
		return filepath.ToSlash(filepath.Join(sub, "addons/jam")) + " belongs to another plugin, which jam leaves alone"
	}
	if _, err := behind(root, filepath.ToSlash(filepath.Join(sub, "addons/jam")), nil); err != nil {
		return err.Error()
	}
	if asked || pluginOn(string(b)) {
		return ""
	}
	if _, err := os.Stat(filepath.Join(addon, turnedOff)); err == nil {
		return "somebody turned the plugin off in " + name + "; to have it back: jam setup godot"
	}
	if _, err := os.Stat(addon); err != nil {
		// It was there once, and is neither there nor wanted any more.
		c := exec.Command("git", "log", "-1", "--format=%h", "HEAD", "--", filepath.ToSlash(filepath.Join(sub, "addons/jam/plugin.cfg")))
		c.Dir = root
		if out, err := c.Output(); err == nil && len(out) > 0 {
			return "somebody removed the plugin from " + name + "; to have it back: jam setup godot"
		}
	}
	return ""
}

// ensureGodot installs or updates the plugin. It returns a message when it did
// something.
func ensureGodot(root string) string {
	m, _ := installGodot(root, false)
	return m
}

func installGodot(root string, asked bool) (string, error) {
	var out []string
	var no error
	for _, sub := range findGodots(root) {
		if why := noPlugin(root, sub, asked); why != "" {
			no = errors.New(why)
			continue
		}
		if asked {
			_ = os.Remove(filepath.Join(root, sub, "addons", "jam", turnedOff))
		}
		if m := ensurePlugin(root, sub); m != "" {
			out = append(out, m)
		}
	}
	return strings.Join(out, "; "), no
}

func ensurePlugin(root, sub string) string {
	dir := filepath.Join(root, sub)
	msg := ""
	newer := pluginVersion(filepath.Join(dir, "addons", "jam")) > addonVersion() // from a teammate
	// The script first: plugin.cfg points to it. An older script stays, because
	// a running editor has it loaded.
	for _, f := range []string{pluginScript(), pluginScript() + ".uid", "plugin.cfg"} {
		if newer {
			break
		}
		want, err := assets.ReadFile("assets/godot/" + f)
		if err != nil {
			return ""
		}
		dst, err := behind(root, filepath.ToSlash(filepath.Join(sub, "addons/jam", f)), nil)
		if err != nil {
			return "the Godot plugin was not installed: " + err.Error()
		}
		have, err := os.ReadFile(dst)
		if err == nil && string(have) == string(want) {
			continue
		}
		if os.MkdirAll(filepath.Dir(dst), 0o755) != nil || engine.WriteAtomic(dst, want, 0o644) != nil {
			return "could not write the Godot plugin to " + dst
		}
		msg = "installed the Godot plugin in " + filepath.ToSlash(filepath.Join(sub, "addons/jam"))
	}
	pf, err := behind(root, filepath.ToSlash(filepath.Join(sub, "project.godot")), nil)
	if err != nil {
		return "the Godot plugin was not enabled: " + err.Error()
	}
	b, err := os.ReadFile(pf)
	if err != nil {
		return msg
	}
	if out, did := enablePlugin(string(b)); did {
		if writeKept(pf, []byte(out)) == nil {
			msg = "installed and enabled the Godot plugin in " + filepath.ToSlash(filepath.Join(sub, "addons/jam"))
		}
	}
	ig := filepath.Join(dir, ".gitignore")
	if fi, err := os.Lstat(ig); err == nil && !fi.Mode().IsRegular() {
		return msg // git does not follow a link here, and it could lead to a private file
	}
	g, err := os.ReadFile(ig)
	if (err == nil || errors.Is(err, os.ErrNotExist)) && !regexp.MustCompile(`(?m)^/?\.godot/?\s*$`).Match(g) {
		s := string(g)
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		_ = writeKept(ig, []byte(s+".godot/\n"))
	}
	return msg
}

// deafEditor warns when Godot is open on this project, but without the plugin:
// it was started before jam came to the project.
func (d *Daemon) deafEditor(sub string) {
	dir := filepath.Join(d.repo.Root, sub)
	out, err := exec.Command("ps", "-axww", "-o", "args=").Output()
	if err == nil && editorOn(string(out), dir) && d.hub.Once("deaf", 2*time.Hour) {
		d.hub.Warn("deaf", "Godot is open on this project, but jam's plugin does not run in it. Unsaved work is not protected, and a save there can undo what others changed. Please ask your human to save everything and restart Godot once (or to enable the plugin \"jam\" in Project Settings > Plugins).")
	}
}

// editorOn looks for a Godot editor on dir in a list of command lines.
func editorOn(ps, dir string) bool {
	for _, l := range strings.Split(ps, "\n") {
		w := " " + l + " "
		if !strings.Contains(strings.ToLower(w), "godot") || !strings.Contains(w, " --editor ") && !strings.Contains(w, " -e ") {
			continue
		}
		if _, rest, ok := strings.Cut(w, " "+dir); ok {
			rest = strings.TrimPrefix(strings.TrimPrefix(rest, "/"), "project.godot")
			if rest == " " || strings.HasPrefix(rest, " -") {
				return true
			}
		}
	}
	return false
}

var verLine = regexp.MustCompile(`(?m)^version="?(\d+)"?`)

func pluginVersion(dir string) int {
	b, _ := os.ReadFile(filepath.Join(dir, "plugin.cfg"))
	return verNum(b)
}

// pluginScript is the script of this version. Each version has its own name.
func pluginScript() string { return fmt.Sprintf("jam_%d.gd", addonVersion()) }

func addonVersion() int { b, _ := assets.ReadFile("assets/godot/plugin.cfg"); return verNum(b) }

func verNum(b []byte) int {
	m := verLine.FindSubmatch(b)
	n := 0
	if m != nil {
		for _, c := range m[1] {
			n = n*10 + int(c-'0')
		}
	}
	return n
}
