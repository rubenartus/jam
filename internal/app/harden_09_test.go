package app

import (
	"testing"
	"time"

	"jam/internal/engine"
)

func TestLongWaitIsNoticed(t *testing.T) {
	since, at := map[string]time.Time{}, time.Now()
	held := map[string]engine.Held{"l.tscn": {Reason: engine.ReasonUnsaved}, "x.gd": {Reason: engine.ReasonConflict}}
	if l := overdue(held, since, at); len(l) != 0 {
		t.Fatal(l)
	}
	if l := overdue(held, since, at.Add(waitLong)); len(l) != 1 || l[0] != "l.tscn" {
		t.Fatal(l)
	}
	overdue(nil, since, at.Add(waitLong))
	if l := overdue(held, since, at.Add(waitLong)); len(l) != 0 {
		t.Fatal("an earlier wait counts for a new one", l)
	}
}

func TestEditorWithoutPluginIsFound(t *testing.T) {
	for l, want := range map[string]bool{
		"/Applications/Godot.app/Contents/MacOS/Godot --path /p/my game --editor": true,
		"/usr/bin/godot4 -e /p/my game/project.godot":                             true,
		"/usr/bin/godot4 --editor --path /p/my game/":                             true,
		"/usr/bin/godot4 --path /p/my game":                                       false, // the game
		"/usr/bin/godot4 --editor --path /p/my game 2":                            false,
		"vim -e /p/my game": false,
	} {
		if editorOn("init\n"+l+"\n", "/p/my game") != want {
			t.Error(l)
		}
	}
}
