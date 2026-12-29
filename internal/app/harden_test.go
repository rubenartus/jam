package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A teammate's link must not turn jam's own writing into a change of git's
// settings or hooks.
func TestNoLinkIntoGit(t *testing.T) {
	d := t.TempDir()
	if err := os.MkdirAll(filepath.Join(d, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(d, ".git", "config"), []byte("[core]\n"), 0o644)
	_ = os.Symlink(".git/config", filepath.Join(d, "project.godot"))
	_ = ensureGodot(d)
	if b, _ := os.ReadFile(filepath.Join(d, ".git", "config")); string(b) != "[core]\n" {
		t.Fatalf("git's settings were changed: %s", b)
	}
}

// Another start at the same moment keeps the new program open for writing for
// an instant. That must not look like a program that does not run.
func TestUpgradeWhileOthersStart(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	for i := 0; i < 4; i++ {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("true").Run()
				}
			}
		}()
	}
	for i := 0; i < 15; i++ {
		TestUpgradeTrustsNothing(t)
	}
}
