package tscn

import (
	"errors"
	"strings"
	"testing"
)

const base = `[gd_scene load_steps=2 format=3 uid="uid://b1"]

[ext_resource type="Script" uid="uid://s1" path="res://player.gd" id="1_abc"]

[node name="Level" type="Node2D" unique_id=1]

[node name="Player" type="Node2D" parent="." unique_id=2]
position = Vector2(10, 10)
script = ExtResource("1_abc")

[node name="Platform" type="Node2D" parent="." unique_id=3]
position = Vector2(50, 50)

[node name="Box" type="Node2D" parent="." unique_id=4]

[connection signal="ready" from="Player" to="." method="_on_ready"]
`

func node(name, parent, id, body string) string {
	return "\n[node name=\"" + name + "\" type=\"Node2D\" parent=\"" + parent + "\" unique_id=" + id + "]\n" + body
}
func addNode(s, n string) string {
	return strings.Replace(s, "\n[connection", n+"\n[connection", 1)
}

func mustMerge(t *testing.T, b, o, th string) string {
	t.Helper()
	a, err := Merge(b, o, th)
	if err != nil {
		t.Fatalf("merge failed: %v", err)
	}
	if _, err := parse(a); err != nil {
		t.Fatalf("result does not parse: %v\n%s", err, a)
	}
	return a
}
func mustConflict(t *testing.T, b, o, th, want string) {
	t.Helper()
	_, err := Merge(b, o, th)
	var c *Conflict
	if !errors.As(err, &c) {
		t.Fatalf("want conflict, got %v", err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("conflict %q lacks %q", err, want)
	}
}

func TestRoundTrip(t *testing.T) {
	d, err := parse(base)
	if err != nil {
		t.Fatal(err)
	}
	if d.String() != base {
		t.Fatalf("changed on round trip:\n%s", d.String())
	}
}

func TestBothAppendNodes(t *testing.T) {
	r := mustMerge(t, base, addNode(base, node("Enemy", ".", "10", "")), addNode(base, node("Coin", ".", "11", "visible = false\n")))
	if !strings.Contains(r, `"Enemy"`) || !strings.Contains(r, `"Coin"`) || !strings.Contains(r, "visible = false") {
		t.Fatal(r)
	}
	if strings.Index(r, "[connection") < strings.Index(r, `"Enemy"`) {
		t.Fatal("connection moved before nodes:\n" + r)
	}
}

func TestDifferentPropsSameNode(t *testing.T) {
	r := mustMerge(t, base, strings.Replace(base, "50, 50", "99, 50", 1), strings.Replace(base, "Vector2(50, 50)\n", "Vector2(50, 50)\nrotation = 1.5\n", 1))
	if !strings.Contains(r, "99, 50") || !strings.Contains(r, "rotation = 1.5") {
		t.Fatal(r)
	}
}

func TestSamePropConflict(t *testing.T) {
	mustConflict(t, base, strings.Replace(base, "50, 50", "99, 50", 1), strings.Replace(base, "50, 50", "50, 7", 1), "position")
}

func TestSameNameConflict(t *testing.T) {
	mustConflict(t, base, addNode(base, node("Enemy", ".", "10", "")), addNode(base, node("Enemy", ".", "11", "")), "both sides have a node called Enemy")
}

func TestDeleteVersusEdit(t *testing.T) {
	del := strings.Replace(base, "[node name=\"Box\" type=\"Node2D\" parent=\".\" unique_id=4]\n\n", "", 1)
	if del == base {
		t.Fatal("setup")
	}
	mustConflict(t, base, del, strings.Replace(base, "unique_id=4]\n", "unique_id=4]\nvisible = false\n", 1), "deleted")
	mustConflict(t, base, del, addNode(base, node("Gem", "Box", "12", "")), "lost its parent")
	if r := mustMerge(t, base, del, base); strings.Contains(r, `"Box"`) {
		t.Fatal("deletion lost")
	}
}

func TestResourceRemovedWhileUsed(t *testing.T) {
	ours := strings.Replace(strings.Replace(base, "[ext_resource type=\"Script\" uid=\"uid://s1\" path=\"res://player.gd\" id=\"1_abc\"]\n\n", "", 1), "script = ExtResource(\"1_abc\")\n", "", 1)
	theirs := strings.Replace(base, "unique_id=4]\n", "unique_id=4]\nscript = ExtResource(\"1_abc\")\n", 1)
	mustConflict(t, base, ours, theirs, "which the other side removed")
}

func TestLoadSteps(t *testing.T) {
	ext := func(id string) string {
		return strings.Replace(strings.Replace(base, "load_steps=2", "load_steps=3", 1), "id=\"1_abc\"]\n", "id=\"1_abc\"]\n[ext_resource type=\"Script\" path=\"res://"+id+".gd\" id=\""+id+"\"]\n", 1)
	}
	r := mustMerge(t, base, ext("2_x"), ext("2_y"))
	if !strings.Contains(r, "load_steps=4") || !strings.Contains(r, "2_x") || !strings.Contains(r, "2_y") {
		t.Fatal(r)
	}
}

func TestRenameAndEdit(t *testing.T) {
	r := mustMerge(t, base, strings.Replace(base, `name="Platform"`, `name="Ledge"`, 1), strings.Replace(base, "50, 50", "1, 2", 1))
	if !strings.Contains(r, `name="Ledge"`) || !strings.Contains(r, "1, 2") {
		t.Fatal(r)
	}
}

func TestGodotAddsIDsWhileSomeoneEditsByHand(t *testing.T) {
	bare := "[gd_scene format=3]\n\n[node name=\"One\" type=\"Node2D\"]\n\n[node name=\"P\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 1)\n\n[node name=\"E\" type=\"Node2D\" parent=\".\"]\n"
	saved := strings.NewReplacer("type=\"Node2D\"]\n\n[node name=\"P\"", "type=\"Node2D\" unique_id=5]\n\n[node name=\"P\"", "parent=\".\"]\npos", "parent=\".\" unique_id=6]\npos", "parent=\".\"]\n", "parent=\".\" unique_id=7]\n").Replace(bare)
	hand := strings.Replace(bare, "(1, 1)", "(8, 8)", 1) + "\n[node name=\"New\" type=\"Node2D\" parent=\".\"]\n"
	for _, r := range []string{mustMerge(t, bare, saved, hand), mustMerge(t, bare, hand, saved)} {
		for _, w := range []string{"(8, 8)", "unique_id=6", "unique_id=7", `"New"`} {
			if !strings.Contains(r, w) {
				t.Fatalf("missing %s in\n%s", w, r)
			}
		}
		if strings.Count(r, "[node ") != 4 {
			t.Fatal(r)
		}
	}
}

const proj = `; Engine configuration file.
; It's best edited using the editor UI.

config_version=5

[application]

config/name="Jam"
config/features=PackedStringArray("4.7", "Forward Plus")

[input]

jump={
"deadzone": 0.2,
"events": [Object(InputEventKey,"keycode":32,"script":null)
]
}
`

func TestProjectInputs(t *testing.T) {
	o := proj + "dash={\n\"deadzone\": 0.2,\n\"events\": []\n}\n"
	th := proj + "hook={\n\"deadzone\": 0.5,\n\"events\": []\n}\n"
	r := mustMerge(t, proj, o, th)
	for _, w := range []string{"jump={", "dash={", "hook={", "config_version=5", "; Engine", "[input]\n\njump"} {
		if !strings.Contains(r, w) {
			t.Fatalf("missing %q in\n%s", w, r)
		}
	}
	d, _ := parse(proj)
	if d.String() != proj {
		t.Fatalf("round trip:\n%q\n%q", d.String(), proj)
	}
}

func TestMultilineStringWithBracketsAndQuotes(t *testing.T) {
	s := "[gd_scene format=3]\n\n[sub_resource type=\"GDScript\" id=\"g\"]\nscript/source = \"extends Node\n[node name=\\\"fake\\\"]\nvar a = \\\"x]\\\"\n\"\n\n[node name=\"A b\" type=\"Node\"]\nscript = SubResource(\"g\")\n"
	d, err := parse(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.secs) != 4 || d.String() != s {
		t.Fatalf("%d sections\n%s", len(d.secs), d.String())
	}
}

func TestGarbageNeverPanics(t *testing.T) {
	for _, s := range []string{"", "[", "[]", "[node", "a", "=", "[node name=\"x]", "[node name=\"x\" name]", "<<<<<<< a\n", "x={\n", "\x00\xff", "[node name=\"a\\\\\" type=\"b\"]"} {
		_, _ = Merge(s, s, s)
		_, _ = Merge(base, s, base)
	}
}

func FuzzMerge(f *testing.F) {
	f.Add(base, addNode(base, node("E", ".", "10", "")), base)
	f.Add(proj, proj, proj+"a=1\n")
	f.Fuzz(func(t *testing.T, b, o, th string) {
		r, err := Merge(b, o, th)
		if err == nil {
			if _, e := parse(r); e != nil {
				t.Fatalf("merged into something unreadable: %v\n%q", e, r)
			}
		}
	})
}
