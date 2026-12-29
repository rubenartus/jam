// Package widget turns files with a little front matter into dashboard tiles.
package widget

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"jam/internal/engine"
)

const maxFile = 512 << 10

type Widget struct {
	Key      string          `json:"key"` // shared/<file> or local/<file>
	File     string          `json:"file"`
	Title    string          `json:"title"`
	Type     string          `json:"type"` // md, html or builtin
	Builtin  string          `json:"builtin,omitempty"`
	Size     string          `json:"size"`
	Height   string          `json:"height"`
	Place    string          `json:"place"`
	Slot     string          `json:"slot,omitempty"` // team or timeline: replaces that box
	Order    float64         `json:"order"`
	Tone     string          `json:"tone"`
	By       string          `json:"by,omitempty"`
	For      string          `json:"for,omitempty"`
	Expires  int64           `json:"expires,omitempty"`
	Hidden   bool            `json:"hidden,omitempty"`
	HTML     string          `json:"html,omitempty"` // rendered markdown
	Doc      string          `json:"-"`              // raw html document
	Data     json.RawMessage `json:"data,omitempty"`
	DataPath string          `json:"dataPath,omitempty"`
	Rev      string          `json:"rev"`
	Changed  int64           `json:"changed,omitempty"`
	Problems []string        `json:"problems,omitempty"`
	Broken   bool            `json:"broken,omitempty"`
}

type Settings struct {
	Title    string   `json:"title"`
	Theme    string   `json:"theme"`
	Accent   string   `json:"accent"`
	Density  string   `json:"density"`
	Style    string   `json:"style,omitempty"` // changes whenever the style files do
	Problems []string `json:"problems,omitempty"`
}

var (
	Builtins = []string{"sync", "people", "conflicts", "decisions", "changes", "messages"}
	sizes    = []string{"small", "medium", "wide", "full"}
	heights  = []string{"auto", "short", "medium", "tall"}
	places   = []string{"top", "main", "bottom"}
	tones    = []string{"plain", "good", "warn", "bad", "accent"}
	titles   = map[string]string{"sync": "Sync", "people": "Who is where", "conflicts": "Conflicts", "decisions": "Decisions", "changes": "Latest changes", "messages": "Messages"}
	defaults = map[string]Widget{
		"sync":      {Size: "small", Order: 10, Place: "top"},
		"people":    {Size: "medium", Order: 20, Place: "top"},
		"conflicts": {Size: "small", Order: 30, Place: "top"},
		"decisions": {Size: "medium", Order: 60, Place: "main"},
		"changes":   {Size: "medium", Order: 70, Place: "main"},
		"messages":  {Size: "medium", Order: 80, Place: "main"},
	}
)

// Front splits front matter from the body. Only flat "key: value" lines exist.
func Front(src string) (map[string]string, string, []string) {
	m := map[string]string{}
	src = strings.TrimPrefix(strings.ReplaceAll(src, "\r\n", "\n"), "\ufeff")
	src2 := strings.TrimLeft(src, "\n ")
	open, end := "---\n", "\n---"
	if strings.HasPrefix(src2, "<!--\n---\n") || strings.HasPrefix(src2, "<!--\n") && !strings.HasPrefix(src2, "<!--\n<") {
		// HTML files may keep the front matter in a comment.
		rest := strings.TrimPrefix(src2, "<!--\n")
		i := strings.Index(rest, "-->")
		if i < 0 {
			return m, src, []string{"the comment with the settings never ends"}
		}
		head := strings.Trim(strings.TrimSpace(rest[:i]), "-\n ")
		p := parseLines(head, m)
		return m, rest[i+3:], p
	}
	if !strings.HasPrefix(src2, open) {
		return m, src, nil
	}
	rest := src2[len(open):]
	if strings.HasPrefix(rest, "---") {
		return m, strings.TrimPrefix(rest, "---"), nil
	}
	i := strings.Index(rest, end)
	if i < 0 {
		return m, src, []string{"the front matter starts with --- but never ends with ---"}
	}
	body := rest[i+len(end):]
	if j := strings.IndexByte(body, '\n'); j >= 0 {
		body = body[j+1:]
	} else {
		body = ""
	}
	return m, body, parseLines(rest[:i], m)
}

func parseLines(head string, m map[string]string) []string {
	var probs []string
	for _, l := range strings.Split(head, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || t[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			probs = append(probs, fmt.Sprintf("this line is not \"key: value\": %s", t))
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
			if j := strings.IndexByte(v[1:], v[0]); j >= 0 {
				v = v[1 : j+1]
			}
		} else if j := strings.Index(v, " #"); j >= 0 {
			v = strings.TrimSpace(v[:j])
		}
		m[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return probs
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

var md = goldmark.New(goldmark.WithExtensions(extension.GFM))

// Markdown renders safely: raw HTML inside it is dropped by the renderer.
func Markdown(s string) (string, error) {
	var b bytes.Buffer
	if err := md.Convert([]byte(s), &b); err != nil {
		return "", err
	}
	return imgRe.ReplaceAllStringFunc(b.String(), func(t string) string {
		m := imgRe.FindStringSubmatch(t)
		if strings.Contains(m[1], ":") || strings.HasPrefix(m[1], "/") {
			return t
		}
		return `<img src="/files/` + strings.TrimPrefix(m[1], "./") + `"`
	}), nil
}

var imgRe = regexp.MustCompile(`<img src="([^"]*)"`)
var durRe = regexp.MustCompile(`^(\d+)\s*(m|min|h|d)$`)

func parse(root, dir, scope, name string, now time.Time) Widget {
	w := Widget{Key: scope + "/" + name, File: filepath.ToSlash(filepath.Join(dir, name)), Size: "medium", Height: "auto", Place: "main", Order: 50, Tone: "plain"}
	w.Title = strings.TrimSuffix(name, filepath.Ext(name))
	bad := func(f string, a ...any) { w.Problems = append(w.Problems, fmt.Sprintf(f, a...)) }
	broken := func(f string, a ...any) Widget {
		bad(f, a...)
		w.Broken, w.Type = true, "md"
		return w
	}
	if w.Title == "team" || w.Title == "timeline" {
		w.Slot = w.Title
		w.Title = strings.ToUpper(w.Title[:1]) + w.Title[1:]
	}
	full, err := Inside(root, filepath.Join(dir, name))
	if err != nil {
		return broken("%v", err)
	}
	fi, err := os.Stat(full)
	if err != nil {
		return broken("the file could not be read: %v", err)
	}
	w.Changed = fi.ModTime().UnixMilli()
	w.Rev = strconv.FormatInt(fi.ModTime().UnixNano(), 36) + strconv.FormatInt(fi.Size(), 36)
	if fi.Size() > maxFile {
		return broken("the file is %d KB; widgets may have up to %d KB. Put big data into its own file and point to it with data:", fi.Size()>>10, maxFile>>10)
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return broken("the file could not be read: %v", err)
	}
	m, body, probs := Front(string(b))
	w.Problems = append(w.Problems, probs...)
	w.Type = "md"
	if filepath.Ext(name) == ".html" {
		w.Type = "html"
	}
	if bi := m["widget"]; bi != "" {
		if !contains(Builtins, bi) {
			return broken("widget: %s does not exist. Use one of: %s", bi, strings.Join(Builtins, ", "))
		}
		w.Type, w.Builtin = "builtin", bi
		d := defaults[bi]
		w.Title, w.Size, w.Order, w.Place = titles[bi], d.Size, d.Order, d.Place
	}
	choice := func(k string, dst *string, of []string) {
		if v, ok := m[k]; ok {
			if contains(of, strings.ToLower(v)) {
				*dst = strings.ToLower(v)
			} else {
				bad("%s: %s is unknown, using %s. Possible: %s", k, v, *dst, strings.Join(of, ", "))
			}
		}
	}
	choice("size", &w.Size, sizes)
	choice("height", &w.Height, heights)
	choice("place", &w.Place, places)
	choice("tone", &w.Tone, tones)
	if v := m["title"]; v != "" {
		w.Title = v
	}
	w.By, w.For = m["by"], m["for"]
	if v, ok := m["order"]; ok {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			w.Order = f
		} else {
			bad("order: %s is not a number", v)
		}
	}
	if v, ok := m["hidden"]; ok {
		w.Hidden = v == "true" || v == "yes"
	}
	if v, ok := m["expires"]; ok {
		if d := durRe.FindStringSubmatch(v); d != nil {
			n, _ := strconv.Atoi(d[1])
			unit := map[string]time.Duration{"m": time.Minute, "min": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[d[2]]
			w.Expires = fi.ModTime().Add(time.Duration(n) * unit).UnixMilli()
		} else if t, err := time.Parse(time.RFC3339, v); err == nil {
			w.Expires = t.UnixMilli()
		} else if t, err := time.ParseInLocation("2006-01-02 15:04", v, time.Local); err == nil {
			w.Expires = t.UnixMilli()
		} else {
			bad("expires: %s is not understood. Use 30m, 2h, 3d or 2026-12-31 18:00", v)
		}
		if w.Expires > 0 && now.UnixMilli() > w.Expires {
			w.Hidden = true
		}
	}
	for k := range m {
		switch k {
		case "title", "widget", "size", "height", "place", "order", "tone", "by", "for", "hidden", "expires", "data":
		default:
			bad("%s: is not a known setting and is ignored", k)
		}
	}
	if v := m["data"]; v != "" {
		w.DataPath = v
		p, err := Inside(root, v)
		if err != nil {
			bad("data: %v", err)
		} else if di, err := os.Stat(p); err != nil {
			bad("data: %s does not exist (yet)", v)
		} else if di.Size() > 2<<20 {
			bad("data: %s is larger than 2 MB", v)
		} else if c, err := os.ReadFile(p); err == nil {
			w.Rev += strconv.FormatInt(di.ModTime().UnixNano(), 36)
			if json.Valid(c) {
				w.Data = c
			} else {
				w.Data, _ = json.Marshal(string(c)) // CSV and friends arrive as text
			}
		}
		if w.Type == "md" {
			bad("data: only works in .html widgets")
		}
	}
	switch w.Type {
	case "html":
		w.Doc = body
		if strings.TrimSpace(body) == "" {
			return broken("the widget has no content")
		}
	case "md":
		h, err := Markdown(body)
		if err != nil {
			return broken("the text could not be displayed: %v", err)
		}
		w.HTML = h
	}
	return w
}

// Inside resolves a project path and refuses to leave the project.
func Inside(root, p string) (string, error) {
	p = strings.TrimPrefix(p, "res://")
	full := filepath.Join(root, filepath.FromSlash(p))
	real, err := filepath.EvalSymlinks(full)
	if err != nil {
		real = full
	}
	rr, err := filepath.EvalSymlinks(root)
	if err != nil {
		rr = root
	}
	for _, x := range [][2]string{{full, root}, {real, rr}} {
		if x[0] != x[1] && !strings.HasPrefix(x[0], x[1]+string(filepath.Separator)) && real != full {
			return "", fmt.Errorf("%s is outside the project", p)
		}
		if rel, err := filepath.Rel(x[1], x[0]); err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return "", fmt.Errorf("%s is outside the project", p)
		}
	}
	// Judge the place it really is, whatever links lead there.
	rel, _ := filepath.Rel(rr, real)
	segs := strings.Split(strings.ToLower(filepath.ToSlash(rel)), "/")
	segs = append(segs, strings.Split(strings.ToLower(filepath.ToSlash(p)), "/")...)
	hidden := engine.IsSecret(rel) || engine.IsSecret(p)
	for i, seg := range segs {
		// Folders like .claude and .godot belong to one person or computer.
		hidden = hidden || strings.HasPrefix(seg, ".") && strings.Trim(seg, ".") != "" && seg != ".jam"
		if hidden || seg == ".jam" && i+1 < len(segs) && segs[i+1] == "local" && !(i+2 < len(segs) && segs[i+2] == "widgets") {
			return "", fmt.Errorf("%s is not readable from the dashboard", p)
		}
	}
	return real, nil
}

// readPlain reads one of the fixed files, unless it is a link, which
// may lead out of the project, or huge.
func readPlain(root, p string) ([]byte, error) {
	f := filepath.Join(root, p)
	fi, err := os.Lstat(f)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 4<<20 {
		return nil, fmt.Errorf("%s has to be an ordinary file", p)
	}
	return os.ReadFile(f)
}

const (
	SharedDir = ".jam/widgets"
	LocalDir  = ".jam/local/widgets"
)

// Load reads all widgets. A file in the local folder replaces the shared one
// of the same name. The page itself shows the team and the timeline; "widget:"
// adds one of the built-in tiles among the others.
func Load(root, human string, now time.Time) ([]Widget, Settings) {
	st := Settings{Title: filepath.Base(root), Theme: "auto", Accent: "", Density: "normal"}
	if b, err := readPlain(root, "project.godot"); err == nil {
		if m := nameRe.FindSubmatch(b); m != nil {
			st.Title = string(m[1])
		}
	}
	for _, f := range []string{".jam/dashboard.md", ".jam/local/dashboard.md"} {
		b, err := readPlain(root, f)
		if err != nil {
			continue
		}
		m, _, probs := Front(string(b))
		for _, p := range probs {
			st.Problems = append(st.Problems, f+": "+p)
		}
		for k, v := range m {
			switch {
			case k == "title" && v != "":
				st.Title = v
			case k == "theme" && contains([]string{"auto", "light", "dark"}, v):
				st.Theme = v
			case k == "accent" && accentRe.MatchString(v):
				st.Accent = v
			case k == "density" && contains([]string{"normal", "compact"}, v):
				st.Density = v
			default:
				st.Problems = append(st.Problems, fmt.Sprintf("%s: %s: %s is not possible. Known: title; theme (auto, light, dark); accent (a color like #2f7d5b); density (normal, compact)", f, k, v))
			}
		}
	}
	if css, probs := Style(root); css != "" || len(probs) > 0 {
		h := fnv.New32a()
		h.Write([]byte(css))
		st.Style = strconv.FormatUint(uint64(h.Sum32()), 36)
		st.Problems = append(st.Problems, probs...)
	}
	byName := map[string]Widget{}
	for _, d := range [][2]string{{SharedDir, "shared"}, {LocalDir, "local"}} {
		es, err := os.ReadDir(filepath.Join(root, d[0]))
		if err != nil {
			continue
		}
		for _, e := range es {
			n := e.Name()
			if e.IsDir() || n[0] == '.' || filepath.Ext(n) != ".md" && filepath.Ext(n) != ".html" {
				continue
			}
			byName[n] = parse(root, d[0], d[1], n, now)
		}
	}
	out := []Widget{}
	for _, w := range byName {
		if w.For != "" && w.For != "all" && w.For != human {
			w.Hidden = true
		}
		out = append(out, w)
	}
	rank := map[string]int{"top": 0, "main": 1, "bottom": 2}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if rank[a.Place] != rank[b.Place] {
			return rank[a.Place] < rank[b.Place]
		}
		if a.Order != b.Order {
			return a.Order < b.Order
		}
		return a.Key < b.Key
	})
	return out, st
}

// Style returns the project's own style sheet for the page, shared first, then
// the one for this computer only.
func Style(root string) (string, []string) {
	var b strings.Builder
	var probs []string
	for _, d := range []string{".jam", ".jam/local"} {
		for _, n := range []string{"dashboard.css", "dashboard.style"} {
			f := d + "/" + n
			if _, err := os.Lstat(filepath.Join(root, f)); err != nil {
				continue
			}
			p := filepath.Join(root, f)
			if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
				probs = append(probs, f+" has to be an ordinary file")
				continue
			}
			c, err := os.ReadFile(p)
			switch {
			case err != nil:
				probs = append(probs, f+": "+err.Error())
			case len(c) > maxFile:
				probs = append(probs, fmt.Sprintf("%s is %d KB; up to %d KB are possible", f, len(c)>>10, maxFile>>10))
			default:
				if o, x := strings.Count(string(c), "{"), strings.Count(string(c), "}"); o != x {
					probs = append(probs, fmt.Sprintf("%s: %d opening and %d closing braces", f, o, x))
				}
				b.Write(c)
				b.WriteString("\n")
			}
		}
	}
	return b.String(), probs
}

var nameRe = regexp.MustCompile(`(?m)^config/name="([^"]+)"`)
var accentRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
