package tscn

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"
)

func n3(name, parent, id, body string) string {
	return "\n[node name=\"" + name + "\" type=\"Node2D\" parent=\"" + parent + "\" unique_id=" + id + "]\n" + body
}

const h3 = "[gd_scene format=3 uid=\"uid://a\"]\n\n"
const r3 = "[node name=\"R\" type=\"Node2D\" unique_id=1]\n"

func order(t *testing.T, r string, names ...string) {
	t.Helper()
	at := -1
	for _, n := range names {
		i := strings.Index(r, n)
		if i <= at {
			t.Fatalf("%s is not in its place (want %v):\n%s", n, names, r)
		}
		at = i
	}
}

// Only the numbers of the other side changed: that has to stay as it is, to the byte.
func TestOneSidedChangeIsKeptToTheByte(t *testing.T) {
	for _, x := range []string{"\ufeff" + base, strings.ReplaceAll(base, "\n", "\r\n"), base + "\n\n; end\n\n", "", strings.TrimSpace(base)} {
		for _, v := range [][3]string{{base, x, base}, {base, base, x}, {base, x, x}, {x, x, x}} {
			if r, err := Merge(v[0], v[1], v[2]); err != nil || r != x {
				t.Fatalf("%v: %q became %q", err, x, r)
			}
		}
	}
}

// Text pasted from Windows has \r\n inside a string, in a file that has \n.
func TestCarriageReturnInsideAString(t *testing.T) {
	b := h3 + r3 + n3("L", ".", "2", "text = \"one\r\ntwo\"\n") + n3("M", ".", "3", "")
	r := good(t, b, strings.Replace(b, "unique_id=3]\n", "unique_id=3]\nvisible = false\n", 1), strings.Replace(b, "two\"\n", "two\"\nrotation = 1.0\n", 1), "one\r\ntwo", "visible", "rotation")
	if strings.Count(r, "\r") != 1 {
		t.Fatalf("%q", r)
	}
	// A whole file with \r\n stays one.
	c := strings.ReplaceAll(strings.ReplaceAll(b, "\r", ""), "\n", "\r\n")
	r = good(t, c, strings.Replace(c, "unique_id=3]\r\n", "unique_id=3]\r\nvisible = false\r\n", 1), strings.Replace(c, "two\"\r\n", "two\"\r\nrotation = 1.0\r\n", 1), "visible", "rotation")
	if strings.Count(r, "\r\n") != strings.Count(r, "\n") {
		t.Fatalf("mixed line ends: %q", r)
	}
}

// Godot puts names with special characters in quotes, also with a = in them.
func TestQuotedPropertyNames(t *testing.T) {
	b := h3 + r3 + "\"metadata/a=b\" = \"x\"\nposition = Vector2(1, 1)\n" + n3("M", ".", "3", "")
	r := good(t, b, strings.Replace(b, `= "x"`, `= "y"`, 1), strings.Replace(b, "(1, 1)", "(2, 2)", 1), `"metadata/a=b" = "y"`, "(2, 2)")
	if strings.Count(r, "[node") != 2 {
		t.Fatal(r)
	}
	p := "config_version=5\n\n[input]\n\n\"a = \\\"b\"={\n\"deadzone\": 0.2\n}\n"
	good(t, p, p+"c={\n\"deadzone\": 0.2\n}\n", p+"\"d e\"={\n\"deadzone\": 0.2\n}\n", "c={", `"d e"={`)
}

// Both change the draw order or one changes other orders as well.
func TestOrderOfNodes(t *testing.T) {
	ext := func(l ...string) string {
		s := h3
		for _, x := range l {
			s += "[ext_resource type=\"Script\" path=\"res://" + x + ".gd\" id=\"" + x + "\"]\n"
		}
		return s + "\n"
	}
	n := func(l ...string) string {
		s := r3
		for _, x := range l {
			s += n3(x, ".", fmt.Sprint(int(x[0])), "")
		}
		return s
	}
	// Theirs only sorts the resources, ours moves a node to the back.
	r := good(t, ext("x", "y")+n("A", "B", "C"), ext("x", "y")+n("C", "A", "B"), ext("y", "x")+n("A", "B", "C"))
	order(t, r, `"C"`, `"A"`, `"B"`)
	// Each moves another node.
	r = good(t, h3+n("A", "B", "C", "D", "E"), h3+n("B", "A", "C", "D", "E"), h3+n("A", "B", "C", "E", "D"))
	order(t, r, `"B"`, `"A"`, `"C"`, `"E"`, `"D"`)
	// Wishes that cannot both come true.
	bad(t, h3+n("A", "B", "C"), h3+n("B", "A", "C"), h3+n("A", "C", "B"), "order")
}

func TestOrderOfAutoloads(t *testing.T) {
	p := func(l ...string) string {
		s := "config_version=5\n\n[autoload]\n\n"
		for _, x := range l {
			s += x + "=\"*res://" + x + ".gd\"\n"
		}
		return s
	}
	r := good(t, p("A", "B"), p("B", "A"), p("A", "B", "C"), "C=")
	order(t, r, "B=", "A=")
	bad(t, p("A", "B"), p("A", "B", "C"), strings.Replace(p("A", "B", "C"), "C.gd", "D.gd", 1), "C is")
	bad(t, p("A", "B", "C"), p("B", "A", "C"), p("A", "C", "B"), "order")
}

// Lists written as numbered properties: number 2 can be another thing on the other side.
func TestNumberedLists(t *testing.T) {
	menu := func(l ...string) string {
		s := h3 + "[node name=\"R\" type=\"PopupMenu\" unique_id=1]\nitem_count = " + fmt.Sprint(len(l)) + "\n"
		for i, x := range l {
			for _, y := range strings.Split(x, "|") {
				s += fmt.Sprintf("item_%d/%s\n", i, y)
			}
		}
		return s
	}
	a, b, c := `text = "a"`, `text = "b"`, `text = "c"`
	ic := "|checkable = 1"
	bad(t, menu(a, b, c), menu(b, c), menu(a, b, c+ic), "item_2")
	bad(t, menu(a, b, c), menu(b, a, c), menu(a+ic, b, c), "item_0")
	bad(t, menu(a, b), menu(a), menu(a, b, c), "item_")
	good(t, menu(a, b, c), menu(a, b, c, `text = "d"`), menu(a+ic, b, c), "item_count = 4", "item_3/text", "item_0/checkable")
	good(t, menu(a, b, c), menu(a, b, c+ic), menu(a+ic, b, c), "item_2/checkable", "item_0/checkable")
	tr := func(l ...string) string {
		s := h3 + "[sub_resource type=\"Animation\" id=\"a\"]\n"
		for i, x := range l {
			for _, y := range strings.Split(x, "|") {
				s += fmt.Sprintf("tracks/%d/%s\n", i, y)
			}
		}
		return s + "\n" + r3 + "x = SubResource(\"a\")\n"
	}
	t1, t2 := "type = \"value\"|path = NodePath(\"q:x\")|interp = 1|keys = 1", "type = \"value\"|path = NodePath(\"w:x\")|interp = 1|keys = 2"
	good(t, tr(t1, t2), tr(t1, strings.Replace(t2, "interp = 1", "interp = 2", 1)), tr(t1, strings.Replace(t2, "keys = 2", "keys = 3", 1)), "interp = 2", "keys = 3")
	bad(t, tr(t1, t2), tr(t2), tr(strings.Replace(t1, "interp = 1", "interp = 0", 1), t2), "tracks/0")
}

func TestPathsToRenamedNodes(t *testing.T) {
	b := h3 + strings.Replace(r3, "Node2D", "Node", 1) + n3("A", ".", "2", "") + n3("B", ".", "3", "") + n3("K", "B", "4", "")
	hook := func(s, body string) string { return s + n3("T", "B", "9", body) }
	ren := strings.Replace(b, `name="A"`, `name="Hero"`, 1)
	good(t, b, ren, hook(b, "target = NodePath(\"../../A\")\n"), `NodePath("../../Hero")`)
	good(t, b, ren, hook(b, "target = NodePath(\"../../A:position\")\nlist = [NodePath(\"../../A\"), NodePath(\"../K\")]\n"), `NodePath("../../Hero:position")`, `[NodePath("../../Hero"), NodePath("../K")]`)
	del := strings.Replace(b, n3("A", ".", "2", ""), "", 1)
	bad(t, b, del, hook(b, "target = NodePath(\"../../A\")\n"), "A")
	// The one who points somewhere is moved.
	b2 := hook(b, "target = NodePath(\"../../A\")\n")
	mv := strings.Replace(strings.Replace(b2, `name="T" type="Node2D" parent="B"`, `name="T" type="Node2D" parent="."`, 1), "../../A", "../A", 1)
	good(t, b2, mv, strings.Replace(strings.Replace(b2, `name="A"`, `name="Hero"`, 1), "../../A", "../../Hero", 1), `NodePath("../Hero")`)
	// An animation, relative to the parent of its player.
	anim := func(tracks string) string {
		return h3 + "[sub_resource type=\"Animation\" id=\"an\"]\nlength = 1.0\n" + tracks + "\n[sub_resource type=\"AnimationLibrary\" id=\"l\"]\n_data = {\n&\"w\": SubResource(\"an\")\n}\n\n" + r3 + n3("A", ".", "2", "") + "\n[node name=\"P\" type=\"AnimationPlayer\" parent=\".\" unique_id=5]\nlibraries/ = SubResource(\"l\")\n"
	}
	tr := "tracks/0/type = \"value\"\ntracks/0/path = NodePath(\"A:position\")\n"
	good(t, anim(""), strings.Replace(anim(""), `name="A"`, `name="Hero"`, 1), anim(tr), `NodePath("Hero:position")`)
}

func TestNodePathsListIsASet(t *testing.T) {
	n := func(l, body string) string {
		return h3 + r3 + n3("A", ".", "2", "") + "\n[node name=\"S\" type=\"Node2D\" parent=\".\" unique_id=3 node_paths=PackedStringArray(" + l + ")]\n" + body
	}
	x, y, z := "x = NodePath(\"../A\")\n", "y = NodePath(\"../A\")\n", "z = NodePath(\"../A\")\n"
	good(t, n(`"x"`, x), n(`"x", "y"`, x+y), n(`"x", "z"`, x+z), `node_paths=PackedStringArray("x", `, `"y"`, `"z"`)
}

// Godot writes a space after "binds=".
func TestConnectionWithBinds(t *testing.T) {
	b := h3 + r3 + n3("A", ".", "2", "") + "\n[connection signal=\"ready\" from=\"A\" to=\".\" method=\"_x\" flags=3 binds= [true, \"a b\"]]\n"
	good(t, b, strings.Replace(b, "unique_id=2]", "unique_id=2]\nvisible = false", 1), strings.ReplaceAll(b, `"A"`, `"Q"`), `from="Q" to="." method="_x" flags=3 binds= [true, "a b"]]`)
}

// A new node stays behind its sibling, not behind where that one went.
func TestNewNodeAfterAMovedOne(t *testing.T) {
	b := h3 + r3 + n3("A", ".", "2", "") + n3("B", ".", "3", "") + n3("C", ".", "4", "")
	mv := h3 + r3 + n3("A", ".", "2", "") + n3("C", "A", "4", "") + n3("B", ".", "3", "")
	order(t, good(t, b, b+n3("New", ".", "5", ""), mv), `"A" type`, `"C"`, `"B"`, `"New"`)
}

// Nobody's new connection may vanish without a word.
func TestConnectionToDeletedNode(t *testing.T) {
	b := h3 + r3 + n3("A", ".", "2", "") + n3("B", ".", "3", "")
	del := h3 + r3 + n3("B", ".", "3", "")
	bad(t, b, del, b+"\n[connection signal=\"ready\" from=\"A\" to=\".\" method=\"_x\"]\n", "A")
	if r := good(t, b+"\n[connection signal=\"ready\" from=\"A\" to=\".\" method=\"_x\"]\n", del, b+"\n[connection signal=\"ready\" from=\"A\" to=\".\" method=\"_x\"]\n"+"[connection signal=\"ready\" from=\"B\" to=\".\" method=\"_x\"]\n"); strings.Contains(r, `from="A"`) {
		t.Fatal(r)
	}
}

func TestTypeChangedWhilePropertiesChange(t *testing.T) {
	b := h3 + r3 + n3("A", ".", "2", "position = Vector2(1, 1)\n")
	bad(t, b, strings.Replace(b, `name="A" type="Node2D"`, `name="A" type="Node3D"`, 1), strings.Replace(b, "(1, 1)\n", "(1, 1)\nskew = 0.5\n", 1), "type")
	s := h3 + "[sub_resource type=\"RectangleShape2D\" id=\"s\"]\n\n" + r3 + "shape = SubResource(\"s\")\n"
	bad(t, s, strings.Replace(s, "Rectangle", "Circle", 1), strings.Replace(s, "id=\"s\"]\n", "id=\"s\"]\nsize = Vector2(1, 2)\n", 1), "type")
}

// Godot writes "a = 1", people also write "a=1".
func TestSpacesAreNoChange(t *testing.T) {
	b := h3 + r3 + "a=1\nb = 1 \n"
	good(t, b, h3+r3+"a = 1\nb = 1\n", h3+r3+"a=2\nb = 1 \nc=1\n", "2\n", "c=1\n")
}

// Godot gives equal ids to what two people add to one scene. Equal shapes of
// two nodes still are two shapes: changing one later must not change the other.
func TestEqualShapesOfDifferentNodes(t *testing.T) {
	b := h3 + r3
	add := func(n, id string) string {
		return h3 + "[sub_resource type=\"BoxShape3D\" id=\"s\"]\n\n" + r3 + n3(n, ".", id, "shape = SubResource(\"s\")\n")
	}
	good(t, b, add("A", "2"), add("B", "3"), `SubResource("s")`, `SubResource("s_2")`)
	if r := good(t, b, add("A", "2")+"x = 1\n", add("A", "2")+"y = 1\n"); strings.Contains(r, "s_2") {
		t.Fatal("the same node has one shape", r)
	}
}

func TestEditableChildrenTurnedOff(t *testing.T) {
	b := h3 + "[ext_resource type=\"PackedScene\" path=\"res://i.tscn\" id=\"1\"]\n\n" + r3 + "\n[node name=\"I\" parent=\".\" unique_id=9 instance=ExtResource(\"1\")]\n"
	on := "\n[editable path=\"I\"]\n"
	bad(t, b+on, b, b+"\n[node name=\"Tag\" parent=\"I\" index=\"0\" unique_id=10 groups=[\"x\"]]\n"+on, "Editable Children of I")
	good(t, b+on, b, b+n3("Own", "I", "11", "")+on, `"Own"`)
}

func TestTwoUniqueNames(t *testing.T) {
	b := h3 + r3 + n3("A", ".", "2", "") + n3("B", ".", "3", "")
	add := func(p, id string) string { return b + n3("HP", p, id, "unique_name_in_owner = true\n") }
	bad(t, b, add("A", "7"), add("B", "8"), "%HP")
}

// A scene written by hand has no ids. Both open and save it: each editor makes its own.
func TestBothEditorsAddIDs(t *testing.T) {
	bare := "[gd_scene format=3]\n\n[node name=\"R\" type=\"Node2D\"]\n\n[node name=\"P\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 1)\n\n[node name=\"K\" type=\"Node2D\" parent=\"P\"]\n"
	ids := func(a, b, c string) string {
		s := strings.Replace(bare, "type=\"Node2D\"]", "type=\"Node2D\" unique_id="+a+"]", 1)
		s = strings.Replace(s, "parent=\".\"]", "parent=\".\" unique_id="+b+"]", 1)
		return strings.Replace(s, "parent=\"P\"]", "parent=\"P\" unique_id="+c+"]", 1)
	}
	r := good(t, bare, strings.Replace(ids("1", "2", "3"), "(1, 1)", "(5, 5)", 1), ids("11", "12", "13")+n3("New", "P", "14", ""), "(5, 5)", `"New"`)
	if strings.Count(r, "[node") != 4 {
		t.Fatal(r)
	}
}

// A sub-resource has to stand above the ones that use it.
func TestResourcesStandBeforeTheirUsers(t *testing.T) {
	s := func(id, body string) string {
		return "[sub_resource type=\"Resource\" id=\"" + id + "\"]\n" + body + "\n"
	}
	use := func(id string) string { return "metadata/x = SubResource(\"" + id + "\")\n" }
	b := h3 + s("a", "") + s("b", "") + r3 + "metadata/l = [SubResource(\"a\"), SubResource(\"b\")]\n"
	o := strings.Replace(b, s("a", ""), s("a", "")+s("c", ""), 1)
	o = strings.Replace(o, s("b", ""), s("b", use("c")), 1)
	th := h3 + s("b", "") + s("a", "") + r3 + "metadata/l = [SubResource(\"a\"), SubResource(\"b\")]\n"
	r := good(t, b, o, th)
	order(t, r, `id="c"`, `SubResource("c")`)
	// Two people make a circle.
	bad(t, b, strings.Replace(b, s("a", ""), "", 1)[:len(h3)]+s("b", "")+s("a", use("b"))+b[strings.Index(b, "[node"):], strings.Replace(b, s("b", ""), s("b", use("a")), 1), "each other")
}

func TestReferencesInsideStringsAreText(t *testing.T) {
	b := h3 + r3
	o := b + n3("A", ".", "2", "text = \"use SubResource(9) or ExtResource(1)\"\n")
	th := b + n3("B", ".", "3", "")
	good(t, b, o, th, "use SubResource(9) or ExtResource(1)")
}

// What is not understood must not be glued together line by line.
func TestCommentsAtTheTopOfOurs(t *testing.T) {
	good(t, proj, strings.Replace(proj, "; Engine", "; Our engine", 1), strings.Replace(proj, `"Jam"`, `"Jim"`, 1), "; Our engine", "Jim")
}

func TestAnchorsBelongTogether(t *testing.T) {
	b := h3 + "[node name=\"C\" type=\"Control\" unique_id=1]\nlayout_mode = 3\nanchors_preset = 0\noffset_right = 40.0\noffset_bottom = 40.0\n"
	full := h3 + "[node name=\"C\" type=\"Control\" unique_id=1]\nlayout_mode = 3\nanchors_preset = 15\nanchor_right = 1.0\nanchor_bottom = 1.0\n"
	bad(t, b, full, strings.Replace(b, "offset_right", "offset_left = -20.0\noffset_right", 1), "anchors")
}

// 20 MB and 100000 parts: seconds, not hours.
func TestHugeScenes(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	var b strings.Builder
	b.WriteString(h3)
	const n = 10000
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "[sub_resource type=\"RectangleShape2D\" id=\"s%d\"]\nsize = Vector2(%d, 1)\n\n", i, i)
	}
	b.WriteString(r3)
	for i := 0; i < n; i++ {
		b.WriteString(n3(fmt.Sprintf("N%d", i), ".", fmt.Sprint(i+2), fmt.Sprintf("shape = SubResource(\"s%d\")\n", i)))
	}
	x := b.String()
	o, th := x, x
	var ao, at strings.Builder
	for i := 0; i < 3000; i++ {
		ao.WriteString(n3(fmt.Sprintf("O%d", i), "N3", fmt.Sprint(1000000+i), ""))
		at.WriteString(n3(fmt.Sprintf("T%d", i), "N3", fmt.Sprint(2000000+i), ""))
	}
	o, th = o+ao.String(), strings.Replace(th, "id=\"s7\"]\nsize = Vector2(7, 1)", "id=\"s7\"]\nsize = Vector2(8, 1)", 1)+at.String()
	// And one value with very many lines.
	x += "d = {\n" + strings.Repeat("\"a\": 1,\n", 300000) + "\"b\": 2\n}\n"
	many := x[strings.LastIndex(x, "d = {"):]
	o, th = strings.Replace(o, "[node name=\"O0\"", "[node name=\"Big\" type=\"Node2D\" parent=\".\" unique_id=999999]\n"+many+"\n[node name=\"O0\"", 1), th+many
	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := Merge(x, o, th); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		t.Log(len(x)>>20, "MB", time.Since(start))
	case <-time.After(120 * time.Second):
		t.Fatal("still not done")
	}
}

func TestNotUnderstoodIsNotAConflict(t *testing.T) {
	_, err := Merge(base, base+"x", base+"y")
	var c *Conflict
	if err == nil || errors.As(err, &c) {
		t.Fatal(err)
	}
}

const rich = h3 + `[ext_resource type="Script" path="res://a.gd" id="1"]
[ext_resource type="PackedScene" path="res://i.tscn" id="2"]

[sub_resource type="Animation" id="an"]
length = 1.0
tracks/0/type = "value"
tracks/0/path = NodePath("A:position")
tracks/0/keys = {
"times": PackedFloat32Array(0, 1)
}
tracks/1/type = "value"
tracks/1/path = NodePath("B/K:position")

[sub_resource type="AnimationLibrary" id="lib"]
_data = {
&"w": SubResource("an")
}

[sub_resource type="Theme" id="th"]
"x=y/z" = 1

[node name="R" type="Node2D" unique_id=1]

[node name="A" type="Node2D" parent="." unique_id=2 groups=["a", "b"]]
script = ExtResource("1")

[node name="B" type="Node2D" parent="." unique_id=3 node_paths=PackedStringArray("t")]
t = NodePath("../A")
text = "x ]
[node name=\"no\"]
\\"

[node name="K" type="Label" parent="B" unique_id=4]
theme = SubResource("th")
anchors_preset = 15

[node name="I" parent="." unique_id=5 instance=ExtResource("2")]

[node name="In" parent="I" index="0" unique_id=6]
visible = false

[node name="P" type="AnimationPlayer" parent="." unique_id=7]
libraries/ = SubResource("lib")

[node name="M" type="PopupMenu" parent="." unique_id=8]
item_count = 2
item_0/text = "a"
item_1/text = "b"

[connection signal="ready" from="A" to="." method="_x"]
[connection signal="ready" from="B/K" to="B" method="_x"]

[editable path="I"]
`

// what a file says, without the order
func content(t *testing.T, s string) string {
	d, err := parse(s)
	if err != nil {
		t.Fatalf("%v\n%s", err, s)
	}
	file := map[string]string{} // the number of a file does not matter
	for _, x := range d.secs {
		if x.kind == "ext_resource" {
			file[unq(x.attrs["id"])] = x.attrs["path"]
		}
	}
	plain := func(v string) string {
		return calls(v, func(fn, id string) (string, bool) { return file[id], fn == "ExtResource" })
	}
	var l []string
	for _, x := range d.secs {
		key := x.key
		if x.kind == "ext_resource" {
			key = x.attrs["path"]
		} else if x.kind == "node" {
			key = nodePath(x)
		}
		for k, v := range x.attrs {
			if k != "id" && k != "unique_id" {
				l = append(l, key+"|"+k+"|"+plain(v))
			}
		}
		for _, p := range x.props {
			l = append(l, key+"|"+p.key+"="+plain(p.raw))
		}
	}
	sort.Strings(l)
	return strings.Join(l, "\n")
}

// laws are true for all merges, whatever is in the files.
func laws(t *testing.T, b, o, th string) bool {
	r, err := Merge(b, o, th)
	q, err2 := Merge(b, th, o)
	var c1, c2 *Conflict
	if errors.As(err, &c1) != errors.As(err2, &c2) || (err == nil) != (err2 == nil) {
		if Check(b) != nil {
			return false // was broken before
		}
		t.Fatalf("only one direction is a conflict: %v / %v\n%s\n-----\n%s", err, err2, o, th)
	}
	if err != nil {
		if strings.Contains(err.Error(), "would be broken") {
			t.Fatal(err)
		}
		if c1 != nil && strings.ContainsAny(err.Error(), "\x02") {
			t.Fatalf("%q", err)
		}
		return false
	}
	d, perr := parse(r)
	if perr != nil {
		t.Fatalf("unreadable: %v\n%s", perr, r)
	}
	if strings.Contains(strings.ReplaceAll(r, "\x02", "")+"\x02", "\x02\x02") || strings.Count(r, "\x02") > strings.Count(b+o+th, "\x02") {
		t.Fatalf("a place was left over: %q", r)
	}
	if o != b && th != b && o != th {
		if again := d.String(); strings.ReplaceAll(again, "\n", "") != strings.ReplaceAll(r, "\n", "") && !crlf(r) {
			t.Fatalf("not stable:\n%q\n%q", r, again)
		}
	}
	if Check(b) == nil && Check(o) == nil && Check(th) == nil {
		if err := Check(r); err != nil {
			t.Fatalf("good files became a bad one: %v\n%s", err, r)
		}
	}
	// Everything that one side wrote is in the result, and nothing else.
	say := func(x string) map[string]bool {
		m := map[string]bool{}
		d, err := parse(x)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range d.secs {
			for _, p := range s.props {
				if !strings.Contains(p.raw, "Path(") && !strings.Contains(p.raw, "Resource(") && p.key != "enabled" {
					m[strings.TrimSpace(p.key+"="+p.raw)] = true
				}
			}
		}
		return m
	}
	sb, so, st, sr := say(b), say(o), say(th), say(r)
	for i, m := range []map[string]bool{so, st, sr} {
		for k := range m {
			if i < 2 && !sb[k] && !sr[k] || i == 2 && !so[k] && !st[k] {
				t.Fatalf("%d: %q was lost or made up:\n%s\n-----\n%s\n-----\n%s", i, k, o, th, r)
			}
		}
	}
	if !strings.Contains(r+q, `_2"`) && content(t, r) != content(t, q) {
		t.Fatalf("the direction matters\n%s\n%s", r, q)
	}
	return true
}

// Thousands of random edits, line by line and block by block, on both sides.
func TestRandomEdits(t *testing.T) {
	rounds := 1000
	if testing.Short() {
		rounds = 200
	}
	merged := 0
	for seed := 0; seed < rounds; seed++ {
		rnd := rand.New(rand.NewSource(int64(seed)))
		edit := func(tag string) string {
			bl := strings.Split(strings.TrimSuffix(rich, "\n"), "\n\n")
			for n := 1 + rnd.Intn(3); n > 0; n-- {
				i := 1 + rnd.Intn(len(bl)-1)
				l := strings.Split(bl[i], "\n")
				switch rnd.Intn(9) {
				case 0:
					bl = append(bl[:i:i], bl[i+1:]...)
				case 1:
					j := 1 + rnd.Intn(len(bl)-1)
					bl[i], bl[j] = bl[j], bl[i]
				case 2:
					bl[i] += "\nnew_" + tag + " = NodePath(\"../A\")"
				case 3:
					bl[i] = strings.Replace(bl[i], `name="`, `name="`+tag, 1)
				case 4:
					bl[i] = strings.NewReplacer("Node2D", "Node", "true", "false", "= 1", "= 2", `"a"`, `"`+tag+`"`).Replace(bl[i])
				case 5:
					bl = append(bl[:i+1:i+1], append([]string{"[node name=\"N" + tag + "\" type=\"Node\" parent=\"B\" unique_id=" + fmt.Sprint(100+rnd.Intn(4)) + "]\nx = SubResource(\"th\")"}, bl[i+1:]...)...)
				case 6:
					if len(l) > 1 {
						j := 1 + rnd.Intn(len(l)-1)
						bl[i] = strings.Join(append(l[:j:j], l[j+1:]...), "\n")
					}
				case 7:
					bl[i] = strings.Replace(bl[i], `parent="."`, `parent="A"`, 1)
				case 8:
					bl = append(bl[:3:3], append([]string{"[sub_resource type=\"Theme\" id=\"n\"]\na = \"" + tag + "\""}, bl[3:]...)...)
				}
				if len(bl) < 3 {
					break
				}
			}
			return strings.Join(bl, "\n\n") + "\n"
		}
		if laws(t, rich, edit("a"), edit("b")) {
			merged++
		}
	}
	if merged < rounds/10 {
		t.Fatalf("only %d of %d could be merged", merged, rounds)
	}
	t.Log(merged, "of", rounds, "merged")
}

// lineEdits changes a text: each three bytes of e are one edit of a line.
func lineEdits(b string, e []byte) string {
	l := strings.Split(b, "\n")
	for ; len(e) >= 3 && len(l) > 0; e = e[3:] {
		i, j := int(e[1])%len(l), int(e[2])%len(l)
		switch e[0] % 7 {
		case 0:
			l = append(l[:i:i], l[i+1:]...)
		case 1:
			l[i], l[j] = l[j], l[i]
		case 2:
			l = append(l[:i:i], append([]string{l[j]}, l[i:]...)...)
		case 3:
			l[i] = strings.Replace(l[i], "\"", "\""+string(rune('a'+e[2]%26)), 1)
		case 4:
			l[i] += string(rune(e[2]))
		case 5:
			l[i] = strings.Replace(l[i], "1", fmt.Sprint(e[2]%8), 1)
		case 6:
			l = append(l[:i:i], append([]string{"", "[node name=\"X\" parent=\".\" unique_id=" + fmt.Sprint(e[2]%9) + "]"}, l[i:]...)...)
		}
	}
	return strings.Join(l, "\n")
}

func FuzzLaws(f *testing.F) {
	for _, x := range []string{rich, proj, base} {
		f.Add(x, []byte{0, 9, 0, 3, 20, 4}, []byte{1, 5, 30, 2, 12, 3})
		f.Add(x, []byte{4, 9, 0, 5, 20, 40}, []byte{1, 25, 10, 6, 12, 33})
	}
	f.Fuzz(func(t *testing.T, b string, e1, e2 []byte) {
		laws(t, b, lineEdits(b, e1), lineEdits(b, e2))
	})
}
