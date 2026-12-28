package app

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"jam/internal/engine"
)

// findGodot returns the folder with project.godot, relative to root ("." for
// the root itself), or "-".
func findGodot(root string) string {
	if _, err := os.Stat(filepath.Join(root, "project.godot")); err == nil {
		return "."
	}
	for _, pat := range []string{"*/project.godot", "*/*/project.godot"} {
		m, _ := filepath.Glob(filepath.Join(root, pat))
		for _, f := range m {
			rel, _ := filepath.Rel(root, filepath.Dir(f))
			if !strings.HasPrefix(rel, ".") && !strings.HasPrefix(filepath.Base(rel), ".") {
				return filepath.ToSlash(rel)
			}
		}
	}
	return "-"
}

const pluginRes = "res://addons/jam/plugin.cfg"

var enabledRe = regexp.MustCompile(`(?m)^enabled=PackedStringArray\(([^)]*)\)`)

// enablePlugin edits project.godot; done is false when nothing had to change.
func enablePlugin(src string) (string, bool) {
	if strings.Contains(src, pluginRes) {
		return src, false
	}
	q := `"` + pluginRes + `"`
	sec := strings.Index(src, "[editor_plugins]")
	if sec >= 0 {
		rest := src[sec:]
		if m := enabledRe.FindStringSubmatchIndex(rest); m != nil {
			in := strings.TrimSpace(rest[m[2]:m[3]])
			if in != "" {
				in += ", "
			}
			return src[:sec] + rest[:m[2]] + in + q + rest[m[3]:], true
		}
		nl := sec + len("[editor_plugins]")
		return src[:nl] + "\n\nenabled=PackedStringArray(" + q + ")" + src[nl:], true
	}
	return strings.TrimRight(src, "\n") + "\n\n[editor_plugins]\n\nenabled=PackedStringArray(" + q + ")\n", true
}

// ensureGodot installs or updates the plugin. It returns a message when it did
// something.
func ensureGodot(root string) string {
	sub := findGodot(root)
	if sub == "-" {
		return ""
	}
	dir := filepath.Join(root, sub)
	msg := ""
	for _, f := range []string{"jam_2.gd", "jam_2.gd.uid", "plugin.cfg"} { // the script first: plugin.cfg points to it
		want, err := assets.ReadFile("assets/godot/" + f)
		if err != nil {
			return ""
		}
		dst := filepath.Join(dir, "addons", "jam", f)
		have, err := os.ReadFile(dst)
		if err == nil && (string(have) == string(want) || pluginVersion(filepath.Dir(dst)) > addonVersion()) {
			continue // up to date, or a teammate already has a newer one
		}
		if os.MkdirAll(filepath.Dir(dst), 0o755) != nil || engine.WriteAtomic(dst, want, 0o644) != nil {
			return "could not write the Godot plugin to " + dst
		}
		msg = "installed the Godot plugin in " + filepath.ToSlash(filepath.Join(sub, "addons/jam"))
	}
	pf := filepath.Join(dir, "project.godot")
	b, err := os.ReadFile(pf)
	if err != nil {
		return msg
	}
	if out, did := enablePlugin(string(b)); did {
		if engine.WriteAtomic(pf, []byte(out), 0o644) == nil {
			msg = "installed and enabled the Godot plugin in " + filepath.ToSlash(filepath.Join(sub, "addons/jam"))
		}
	}
	ig := filepath.Join(dir, ".gitignore")
	g, _ := os.ReadFile(ig)
	if !regexp.MustCompile(`(?m)^/?\.godot/?\s*$`).Match(g) {
		s := string(g)
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		_ = engine.WriteAtomic(ig, []byte(s+".godot/\n"), 0o644)
	}
	return msg
}

var verLine = regexp.MustCompile(`(?m)^version="?(\d+)"?`)

func pluginVersion(dir string) int {
	b, _ := os.ReadFile(filepath.Join(dir, "plugin.cfg"))
	return verNum(b)
}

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
