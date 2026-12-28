package widget

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, root, p, s string) {
	f := filepath.Join(root, p)
	os.MkdirAll(filepath.Dir(f), 0o755)
	if err := os.WriteFile(f, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}
func get(t *testing.T, ws []Widget, key string) Widget {
	for _, w := range ws {
		if w.Key == key {
			return w
		}
	}
	t.Fatalf("no widget %s", key)
	return Widget{}
}

func TestLoad(t *testing.T) {
	r := t.TempDir()
	put(t, r, ".jam/widgets/ideas.md", "---\ntitle: \"Ideas: hot\"  # comment\nsize: wide\nplace: top\norder: -5\ntone: good\nexpires: 2h\nnope: 1\n---\n- [x] hook\n- [ ] flip\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n![s](shots/a b.png)\n<script>alert(1)</script>\n[x](javascript:alert(1))\n")
	put(t, r, ".jam/widgets/c.html", "<!--\ntitle: Chart\ndata: stats.json\nsize: huge\n-->\n<b>hi</b>")
	put(t, r, "stats.json", `{"a":1}`)
	put(t, r, ".jam/widgets/plain.md", "just text")
	put(t, r, ".jam/widgets/open.md", "---\ntitle: x\nno end")
	put(t, r, ".jam/widgets/old.md", "---\nexpires: 2020-01-01 10:00\n---\nx")
	put(t, r, ".jam/widgets/evil.html", "---\ndata: ../../etc/passwd\n---\nx")
	put(t, r, ".jam/widgets/ben.md", "---\nfor: ben\n---\nx")
	put(t, r, ".jam/widgets/sync.md", "---\nwidget: sync\nsize: full\n---\n")
	put(t, r, ".jam/widgets/what.md", "---\nwidget: weather\n---\n")
	put(t, r, ".jam/local/widgets/plain.md", "---\ntitle: mine\n---\nx")
	put(t, r, ".jam/dashboard.md", "---\ntitle: Train Game\naccent: #aa3300\ntheme: neon\n---\n")
	ws, st := Load(r, "tom", time.Now())
	if st.Title != "Train Game" || len(st.Problems) != 1 {
		t.Fatalf("%+v", st)
	}
	i := get(t, ws, "shared/ideas.md")
	if i.Title != "Ideas: hot" || i.Size != "wide" || ws[0].Key != "shared/ideas.md" || i.Expires == 0 || i.Hidden || len(i.Problems) != 1 {
		t.Fatalf("%+v", i)
	}
	for _, w := range []string{`type="checkbox"`, "<table>", `src="/files/shots/a%20b.png"`} {
		if !strings.Contains(i.HTML, w) && !strings.Contains(w, "src=") {
			t.Fatalf("missing %s in %s", w, i.HTML)
		}
	}
	if strings.Contains(i.HTML, "<script") || strings.Contains(i.HTML, "javascript:") {
		t.Fatal("unsafe", i.HTML)
	}
	c := get(t, ws, "shared/c.html")
	if c.Title != "Chart" || string(c.Data) != `{"a":1}` || c.Size != "medium" || len(c.Problems) != 1 || !strings.Contains(c.Doc, "<b>hi") {
		t.Fatalf("%+v", c)
	}
	if w := get(t, ws, "local/plain.md"); w.Title != "mine" {
		t.Fatal(w)
	}
	if w := get(t, ws, "shared/open.md"); len(w.Problems) == 0 {
		t.Fatal("no problem reported")
	}
	if !get(t, ws, "shared/old.md").Hidden || !get(t, ws, "shared/ben.md").Hidden {
		t.Fatal("not hidden")
	}
	if w := get(t, ws, "shared/evil.html"); w.Data != nil || len(w.Problems) == 0 {
		t.Fatalf("leaked %s", w.Data)
	}
	if !get(t, ws, "shared/what.md").Broken {
		t.Fatal("unknown builtin")
	}
	n := 0
	for _, w := range ws {
		if w.Builtin == "sync" {
			n++
		}
	}
	if n != 1 {
		t.Fatal("built-in tiles only appear where a file asks for them", n)
	}
}

func TestInside(t *testing.T) {
	r := t.TempDir()
	put(t, r, "a/b.png", "x")
	os.Symlink("/etc", filepath.Join(r, "out"))
	if _, err := Inside(r, "a/b.png"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../x", "a/../../x", "out/passwd", ".git/config"} {
		if _, err := Inside(r, p); err == nil {
			t.Fatal("allowed", p)
		}
	}
}
