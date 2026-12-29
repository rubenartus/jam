package engine

import (
	"strings"
	"testing"

	"jam/internal/tscn"
)

const import03 = "[remap]\n\nimporter=\"scene\"\nuid=\"uid://a\"\n\n[deps]\n\nsource_file=\"res://m.glb\"\n\n[params]\n\nnodes/root_name=\"\"\nmeshes/lods=true\nmeshes/shadow=true\n_subresources={}\n"

// A setting that spans lines must stay whole when both changed the file.
func TestImportSettingsOverSeveralLines(t *testing.T) {
	a, b := pair(t, map[string]string{"m.glb.import": import03})
	a.write("m.glb.import", strings.Replace(import03, "shadow=true", "shadow=false", 1))
	b.write("m.glb.import", strings.Replace(import03, "_subresources={}", "_subresources={\n\"nodes\": {\n\"PATH:Cube\": {\n\"generate/physics\": true\n}\n}\n}", 1))
	a.sync()
	b.sync()
	a.sync()
	for _, x := range []string{a.read("m.glb.import"), b.read("m.glb.import")} {
		if err := tscn.Check(x); err != nil || !strings.Contains(x, "\"generate/physics\": true\n}\n}\n}\n") || !strings.Contains(x, "shadow=false") {
			t.Fatalf("%v\n%s", err, x)
		}
	}
}

func TestImportSameSettingTwice(t *testing.T) {
	a, b := pair(t, map[string]string{"m.glb.import": import03})
	a.write("m.glb.import", strings.Replace(import03, "root_name=\"\"", "root_name=\"A\"", 1))
	b.write("m.glb.import", strings.Replace(import03, "root_name=\"\"", "root_name=\"B\"", 1))
	a.sync()
	b.sync()
	if c := b.only(); !strings.Contains(c.Why, "root_name") {
		t.Fatal(c.Why)
	}
	a.want("m.glb.import", strings.Replace(import03, "root_name=\"\"", "root_name=\"A\"", 1))
}

func TestImportOtherImporterStaysWhole(t *testing.T) {
	a, b := pair(t, map[string]string{"i.png.import": "[remap]\n\nimporter=\"texture\"\nuid=\"uid://a\"\n\n[params]\n\ncompress/mode=0\nmipmaps=false\n"})
	font := "[remap]\n\nimporter=\"font_data_image\"\nuid=\"uid://a\"\n\n[params]\n\ncolumns=1\n"
	a.write("i.png.import", font)
	b.write("i.png.import", "[remap]\n\nimporter=\"texture\"\nuid=\"uid://b\"\n\n[params]\n\ncompress/mode=0\nmipmaps=false\n")
	a.sync()
	b.sync()
	b.want("i.png.import", font)
}

const scene03 = "[gd_scene format=3]\n\n[ext_resource type=\"Script\" path=\"res://a.gd\" id=\"1\"]\n\n[node name=\"R\" type=\"Node2D\" unique_id=1]\n\n[node name=\"A\" type=\"Node2D\" parent=\".\" unique_id=2]\nscript = ExtResource(\"1\")\n\n[node name=\"B\" type=\"Node2D\" parent=\".\" unique_id=3]\nposition = Vector2(1, 1)\n\n[node name=\"C\" type=\"Node2D\" parent=\".\" unique_id=4]\nposition = Vector2(1, 1)\n\n[node name=\"D\" type=\"Node2D\" parent=\".\" unique_id=5]\nposition = Vector2(1, 1)\n"

// One renames a scene and removes a resource, the other uses that resource.
// For git both fit together, but Godot could not open the result.
func TestRenamedSceneIsMergedByMeaning(t *testing.T) {
	a, b := pair(t, map[string]string{"old.tscn": scene03})
	a.rm("old.tscn")
	a.write("new.tscn", strings.Replace(strings.Replace(scene03, "[ext_resource type=\"Script\" path=\"res://a.gd\" id=\"1\"]\n\n", "", 1), "script = ExtResource(\"1\")\n", "", 1))
	a.allowDeletes = true
	b.write("old.tscn", strings.Replace(scene03, "unique_id=5]\n", "unique_id=5]\nscript = ExtResource(\"1\")\n", 1))
	a.sync()
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		for _, n := range []string{"new.tscn", "old.tscn"} {
			if s := x.read(n); s != "<none>" && tscn.Check(s) != nil {
				t.Fatalf("%s is broken now: %v\n%s", n, tscn.Check(s), s)
			}
		}
	}
	if c := b.only(); c.Path != "new.tscn" {
		t.Fatal(c)
	}
}

// Half a file of one person must not be glued into the good one of the others.
func TestHalfASceneIsNotMerged(t *testing.T) {
	a, b := pair(t, map[string]string{"s.tscn": scene03})
	good := strings.Replace(scene03, "res://a.gd", "res://b.gd", 1)
	a.write("s.tscn", good)
	b.write("s.tscn", scene03[:strings.LastIndex(scene03, " 1)")])
	a.sync()
	b.sync()
	a.sync()
	a.want("s.tscn", good)
	if c := b.only(); c.Path != "s.tscn" {
		t.Fatal(c)
	}
}
