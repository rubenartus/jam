package widget

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Whatever a teammate shares for the dashboard, private files stay private.
func TestHarden05NoPrivateFiles(t *testing.T) {
	out := t.TempDir()
	put(t, out, "key", "config/name=\"SECRET\"\n---\ntitle: SECRET\n---\nSECRET")
	put(t, out, "w.md", "SECRET")
	put(t, out, "w.html", "SECRET")
	r := t.TempDir()
	put(t, r, ".jam/widgets/d.html", "---\ndata: link.json\n---\nx")
	put(t, r, ".jam/widgets/e.html", "---\ndata: .jam/local/conflicts/x\n---\nx")
	put(t, r, ".jam/widgets/f.html", "---\ndata: .ENV\n---\nx")
	put(t, r, ".jam/widgets/g.html", "---\ndata: dir/key\n---\nx")
	put(t, r, ".jam/local/conflicts/x", "SECRET")
	put(t, r, ".ENV", "SECRET")
	for l, to := range map[string]string{"project.godot": "key", ".jam/dashboard.md": "key", ".jam/dashboard.css": "key", ".jam/widgets/w.md": "w.md", ".jam/widgets/w.html": "w.html", "link.json": "key", "dir": ""} {
		if err := os.Symlink(filepath.Join(out, to), filepath.Join(r, l)); err != nil {
			t.Fatal(err)
		}
	}
	ws, st := Load(r, "tom", time.Now())
	css, _ := Style(r)
	all := css + st.Title
	for _, w := range ws {
		b, _ := json.Marshal(w)
		all += w.Doc + string(b)
	}
	b, _ := json.Marshal(st)
	if all += string(b); strings.Contains(all, "SECRET") {
		t.Fatal(all)
	}
}
