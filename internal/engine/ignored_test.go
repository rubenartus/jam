package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// jam puts a file for this computer only into .claude, so git calls the whole
// folder ignored. What comes into it later is for everybody.
func TestSharedFileInAFolderOfIgnoredOnes(t *testing.T) {
	a, b := pair(t, map[string]string{"f": "1\n"})
	if err := os.WriteFile(filepath.Join(a.R.GitDir, "info/exclude"), []byte("/.claude/settings.local.json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.write(".claude/settings.local.json", "mine\n")
	a.C.Quiet = 20 * time.Millisecond
	a.Scan()
	time.Sleep(50 * time.Millisecond)
	a.sync()
	a.write(".claude/commands/jump.md", "Jump\n")
	a.write(".claude/secrets.json", "{}\n")
	for i := 0; i < 4; i++ {
		time.Sleep(50 * time.Millisecond)
		a.sync()
	}
	b.sync()
	b.want(".claude/commands/jump.md", "Jump\n")
	for _, f := range []string{".claude/settings.local.json", ".claude/secrets.json"} {
		if _, err := os.Stat(filepath.Join(b.R.Root, f)); err == nil {
			t.Error(f, "was shared")
		}
	}
}
