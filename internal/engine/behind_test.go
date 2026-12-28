package engine

import (
	"strings"
	"testing"
)

const small = "[gd_scene format=3]\n\n[node name=\"L\" type=\"Node2D\"]\n\n[node name=\"P\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 1)\n"

// An editor that has not noticed a new version saves its old one.
func TestSavingAnOldVersionLosesNothing(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": small})
	b.h.open, b.h.acked = true, map[string]int64{}
	enemy := small + "\n[node name=\"Enemy\" type=\"Node2D\" parent=\".\"]\n"
	a.write("l.tscn", enemy)
	a.sync()
	b.sync()
	b.write("l.tscn", strings.Replace(small, "(1, 1)", "(9, 9)", 1))
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		if s := x.read("l.tscn"); !strings.Contains(s, "Enemy") || !strings.Contains(s, "(9, 9)") {
			t.Fatal(s)
		}
	}
	// It now has what it saved. Saving once more without reloading is fine too.
	b.write("l.tscn", strings.Replace(small, "(1, 1)", "(9, 8)", 1))
	b.sync()
	if s := b.read("l.tscn"); !strings.Contains(s, "Enemy") || !strings.Contains(s, "(9, 8)") {
		t.Fatal(s)
	}
	// Once it has caught up, removing the enemy is meant.
	b.h.acked["l.tscn"] = 99
	b.write("l.tscn", strings.Replace(small, "(1, 1)", "(9, 8)", 1))
	b.sync()
	a.sync()
	if s := a.read("l.tscn"); strings.Contains(s, "Enemy") {
		t.Fatal("came back", s)
	}
	if r := b.sync(); r.State != "ok" || len(b.Snapshot().Held) != 0 {
		t.Fatal(r, b.Snapshot())
	}
}

func TestSavingAnOldVersionThatClashes(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": small, "x.gd": "a\nb\nc\n"})
	b.h.open, b.h.acked = true, map[string]int64{}
	a.write("x.gd", "a\nTOM\nc\n")
	a.sync()
	b.sync()
	b.write("x.gd", "a\nBEN\nc\n")
	if r := b.sync(); r.State != "ok" || len(b.Snapshot().Conflicts) != 1 {
		t.Fatal(r, b.Snapshot())
	}
	a.sync()
	if a.read("x.gd") != "a\nTOM\nc\n" {
		t.Fatal(a.read("x.gd"))
	}
}

// An agent on the same computer changes what the editor has open.
func TestAgentAndEditorOnOneComputer(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": small})
	b.h.open, b.h.acked, b.h.agent = true, map[string]int64{}, map[string]bool{"l.tscn": true}
	b.write("l.tscn", small+"\n[node name=\"Coin\" type=\"Node2D\" parent=\".\"]\n")
	b.sync()
	b.h.agent = nil
	if b.h.wrote["l.tscn"] == 0 {
		t.Fatal("the editor was not told")
	}
	b.write("l.tscn", strings.Replace(small, "(1, 1)", "(5, 5)", 1))
	b.sync()
	a.sync()
	if s := a.read("l.tscn"); !strings.Contains(s, "Coin") || !strings.Contains(s, "(5, 5)") {
		t.Fatal(s)
	}
}
