package widget

import (
	"testing"
	"time"
)

// A shared widget must not be able to name one person's private files as data.
func TestPrivateData(t *testing.T) {
	r := t.TempDir()
	for _, f := range []string{".claude/settings.local.json", ".godot/export_credentials.cfg", "keys/release.keystore", "server.pem", ".npmrc", "a/.env.local"} {
		put(t, r, f, `"private"`)
		put(t, r, ".jam/widgets/x.html", "<!--\ndata: "+f+"\n-->\nx")
		ws, _ := Load(r, "tom", time.Now())
		if w := get(t, ws, "shared/x.html"); w.Data != nil || len(w.Problems) == 0 {
			t.Errorf("%s: %s %v", f, w.Data, w.Problems)
		}
	}
	for _, f := range []string{"stats.json", "./data/a.json", ".jam/data.json", "a/../b.json"} {
		put(t, r, "a/x", "")
		put(t, r, f, `"fine"`)
		if _, err := Inside(r, f); err != nil {
			t.Error(err)
		}
	}
}
