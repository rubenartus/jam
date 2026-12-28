package tscn

import (
	"encoding/base64"
	"strings"
	"testing"
)

const top = "[gd_scene format=4 uid=\"uid://a\"]\n\n"
const rootNode = "[node name=\"R\" type=\"Node2D\" unique_id=1]\n"

func good(t *testing.T, b, o, th string, want ...string) string {
	t.Helper()
	var first string
	for i, x := range [][2]string{{o, th}, {th, o}} { // the direction must not matter
		r, err := Merge(b, x[0], x[1])
		if err != nil {
			t.Fatalf("direction %d: %v", i, err)
		}
		for _, w := range want {
			if !strings.Contains(r, w) {
				t.Fatalf("direction %d: %q is missing in\n%s", i, w, r)
			}
		}
		if again, err := Merge(r, r, r); err != nil || again != r {
			t.Fatalf("not stable: %v\n%s\n%s", err, r, again)
		}
		if i == 0 {
			first = r
		}
	}
	return first
}

func bad(t *testing.T, b, o, th, why string) {
	t.Helper()
	for _, x := range [][2]string{{o, th}, {th, o}} {
		r, err := Merge(b, x[0], x[1])
		if err == nil || !strings.Contains(err.Error(), why) || strings.Contains(err.Error(), "@") {
			t.Fatalf("want a conflict about %q, got %v\n%s", why, err, r)
		}
	}
}

func TestRenamedParentKeepsNewChildren(t *testing.T) {
	inst := "[gd_scene format=4]\n\n[ext_resource type=\"PackedScene\" path=\"res://i.tscn\" id=\"1\"]\n\n" + rootNode + "\n[node name=\"I\" parent=\".\" unique_id=9 instance=ExtResource(\"1\")]\n\n"
	for _, h := range []string{top + rootNode + "\n", inst} {
		b := h + "[node name=\"P\" type=\"Node2D\" parent=\".\" unique_id=2]\n\n[node name=\"K\" type=\"Node2D\" parent=\"P\" unique_id=4]\n"
		o := strings.ReplaceAll(strings.ReplaceAll(b, `name="P"`, `name="Q"`), `parent="P"`, `parent="Q"`)
		th := b + "\n[node name=\"C\" type=\"Node2D\" parent=\"P/K\" unique_id=3]\n\n[connection signal=\"ready\" from=\"P/K\" to=\".\" method=\"_x\"]\n"
		r := good(t, b, o, th, `name="C" type="Node2D" parent="Q/K"`, `from="Q/K" to="."`)
		if strings.Contains(r, `"P"`) || strings.Contains(r, `"P/`) {
			t.Fatal(r)
		}
	}
}

func TestMovedUnderALaterNode(t *testing.T) {
	n := func(name, parent, id string) string {
		return "\n[node name=\"" + name + "\" type=\"Node2D\" parent=\"" + parent + "\" unique_id=" + id + "]\n"
	}
	b := top + rootNode + n("A", ".", "2") + n("B", ".", "3") + n("C", ".", "4")
	o := top + rootNode + n("B", ".", "3") + n("A", "B", "2") + n("C", ".", "4")
	th := top + rootNode + n("A", ".", "2") + n("X", "A", "5") + n("B", ".", "3") + n("C2", ".", "4")
	r := good(t, b, o, th, `name="X" type="Node2D" parent="B/A"`, `name="C2"`)
	if strings.Index(r, `name="B"`) > strings.Index(r, `name="A"`) || strings.Index(r, `name="A"`) > strings.Index(r, `name="X"`) {
		t.Fatal("a parent has to come first", r)
	}
	// Each moves one under the other.
	bad(t, b, top+rootNode+n("B", ".", "3")+n("A", "B", "2")+n("C", ".", "4"), top+rootNode+n("A", ".", "2")+n("B", "A", "3")+n("C", ".", "4"), "lost its parent")
	// One deletes the place where the other adds something.
	bad(t, b, top+rootNode+n("B", ".", "3")+n("C", ".", "4"), b+n("X", "A", "5"), "node X lost its parent A")
}

func TestSameNumberForDifferentThings(t *testing.T) {
	add := func(path, id, node, uid string) string {
		return top + "[ext_resource type=\"Script\" path=\"" + path + "\" id=\"" + id + "\"]\n\n[sub_resource type=\"RectangleShape2D\" id=\"s\"]\nsize = Vector2(" + uid + ", 1)\n\n" + rootNode + "\n[node name=\"" + node + "\" type=\"Node2D\" parent=\".\" unique_id=" + uid + "]\nscript = ExtResource(\"" + id + "\")\nshape = SubResource(\"s\")\n"
	}
	b := top + rootNode
	r := good(t, b, add("res://a.gd", "1", "A", "2"), add("res://b.gd", "1", "B", "3"), "res://a.gd", "res://b.gd", "Vector2(2, 1)", "Vector2(3, 1)", `ExtResource("1_2")`, `SubResource("s_2")`)
	if strings.Count(r, "[ext_resource") != 2 || strings.Count(r, "[sub_resource") != 2 {
		t.Fatal(r)
	}
	r = good(t, b, add("res://a.gd", "1", "A", "2"), add("res://a.gd", "7", "B", "3"))
	if strings.Count(r, "[ext_resource") != 1 || strings.Count(r, `ExtResource("7")`)+strings.Count(r, `ExtResource("1")`) != 2 {
		t.Fatal("the same file needs only one number", r)
	}
}

func TestSetsAndTiles(t *testing.T) {
	g := func(s string) string {
		return "config_version=5\n\n[editor_plugins]\n\nenabled=PackedStringArray(" + s + ")\n"
	}
	good(t, g(`"a", "z"`), g(`"a", "b", "z"`), g(`"a", "c"`), `"b"`, `"c"`, `"a"`)
	if r, _ := Merge(g(`"a", "z"`), g(`"a", "b", "z"`), g(`"a", "c"`)); strings.Contains(r, `"z"`) {
		t.Fatal("a removed plugin came back", r)
	}
	n := func(s string) string {
		return top + "[node name=\"R\" type=\"Node2D\" unique_id=1 groups=[" + s + "]]\n"
	}
	good(t, n(`"x"`), n(`"x", "enemy"`), n(`"x", "boss"`), `"enemy"`, `"boss"`)

	cell := func(x, y, what byte) string { return string([]byte{x, 0, y, 0, what, 0, 0, 0, 0, 0, 0, 0}) }
	m := func(cells ...string) string {
		return top + "[node name=\"R\" type=\"TileMapLayer\" unique_id=1]\ntile_map_data = PackedByteArray(\"" + base64.StdEncoding.EncodeToString([]byte("\x00\x00"+strings.Join(cells, ""))) + "\")\n"
	}
	a, b, c, d := cell(1, 1, 0), cell(2, 1, 0), cell(3, 1, 0), cell(4, 1, 0)
	if r := good(t, m(a, b), m(a, b, c), m(b, d)); r != m(b, d, c) {
		t.Fatal(r, m(b, d, c))
	}
	bad(t, m(a), m(cell(1, 1, 5)), m(cell(1, 1, 6)), "different tiles on 1 of the same cells, the first at (1, 1)")
}
