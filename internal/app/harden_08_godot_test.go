package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests need a real Godot: JAM_TEST_GODOT=/path/to/godot go test -run RealGodot
//
// probe is a second plugin that starts before jam's. first runs when it starts
// and later some seconds after; then the editor quits.
func realGodot(t *testing.T, project, first, later string) (root, result string) {
	t.Helper()
	bin := os.Getenv("JAM_TEST_GODOT")
	if bin == "" {
		t.Skip("set JAM_TEST_GODOT to a Godot 4.3 or newer")
	}
	root = godotDir(t, map[string]string{
		"project.godot":             project + "\n[editor_plugins]\n\nenabled=PackedStringArray(\"res://addons/a_probe/plugin.cfg\")\n",
		"addons/a_probe/plugin.cfg": "[plugin]\n\nname=\"probe\"\ndescription=\"\"\nauthor=\"\"\nversion=\"1\"\nscript=\"p.gd\"\n",
		"addons/a_probe/p.gd": "@tool\nextends EditorPlugin\nconst F = \"res://project.godot\"\nfunc _enter_tree():\n\tawait _first()\n\tawait get_tree().create_timer(8.0).timeout\n\tvar r = await _later()\n\tvar f = FileAccess.open(\"res://result.txt\", FileAccess.WRITE)\n\tf.store_string(str(r))\n\tf.close()\n\tget_tree().quit()\nfunc put(a, b):\n\tvar s = FileAccess.get_file_as_string(F).replace(a, b)\n\tvar f = FileAccess.open(F, FileAccess.WRITE)\n\tf.store_string(s)\n\tf.close()\n" +
			"func _first():\n" + body(first) + "func _later():\n" + body(later),
	})
	ensureGodot(root)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, bin, "--headless", "--editor", "--path", root)
	c.Env = append(os.Environ(), "HOME="+t.TempDir())
	out, _ := c.CombinedOutput()
	b, err := os.ReadFile(filepath.Join(root, "result.txt"))
	if err != nil {
		t.Fatalf("no result\n%s", out)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, "SCRIPT ERROR") || strings.Contains(l, "jam_") {
			t.Error(l)
		}
	}
	return root, string(b)
}

func body(s string) string { return "\t" + strings.ReplaceAll(s, "\n", "\n\t") + "\n" }

const oddProject = "; my own comment\nconfig_version=5\n\n\n[application]\nconfig/name = \"t\"   \n\n; about the window\n[display]\n\nwindow/size/viewport_width=600\nwindow/size/viewport_height=  400\n\n[input]\n\njump={\n\"deadzone\": 0.2,\n\"events\": [Object(InputEventKey,\"resource_local_to_scene\":false,\"resource_name\":\"\",\"device\":-1,\"window_id\":0,\"alt_pressed\":false,\"shift_pressed\":false,\"ctrl_pressed\":false,\"meta_pressed\":false,\"pressed\":false,\"keycode\":32,\"physical_keycode\":0,\"key_label\":0,\"unicode\":0,\"location\":0,\"echo\":false,\"script\":null)]\n}\n"

// A setting that arrives after Godot has read the file and before the plugin
// began must get into Godot's memory, or the next save removes it for everybody.
func TestRealGodotSettingArrivesAtStart(t *testing.T) {
	root, got := realGodot(t, oddProject,
		"put(\"viewport_width=600\", \"viewport_width=777\\nwindow/size/resizable=false\")",
		"var r = [ProjectSettings.get_setting(\"display/window/size/viewport_width\"), ProjectSettings.get_setting(\"display/window/size/resizable\")]\nProjectSettings.set_setting(\"layer_names/2d_physics/layer_1\", \"walls\")\nProjectSettings.save()\nreturn r")
	b, _ := os.ReadFile(filepath.Join(root, "project.godot"))
	if got != "[777, false]" || !strings.Contains(string(b), "viewport_width=777") || !strings.Contains(string(b), "walls") || strings.Count(string(b), "config_version") != 1 {
		t.Fatalf("%s\n%s", got, b)
	}
}

func TestRealGodotNormalStartWritesNothing(t *testing.T) {
	_, got := realGodot(t, oddProject, "set_meta(\"m\", FileAccess.get_md5(F))", "return FileAccess.get_md5(F) == get_meta(\"m\")")
	if got != "true" {
		t.Fatal("project.godot was written without need")
	}
}

// The human changes a setting, which Godot writes a moment later, and turns the
// plugin off and on. The file is the older one here.
func TestRealGodotPluginOffAndOnKeepsSettings(t *testing.T) {
	root, got := realGodot(t, oddProject, "pass",
		"EditorInterface.set_plugin_enabled(\"jam\", false)\nawait get_tree().create_timer(1.0).timeout\nEditorInterface.set_plugin_enabled(\"jam\", true)\nProjectSettings.set_setting(\"display/window/size/viewport_width\", 888)\nawait get_tree().create_timer(2.0).timeout\nvar r = ProjectSettings.get_setting(\"display/window/size/viewport_width\")\nProjectSettings.save()\nawait get_tree().create_timer(6.0).timeout\nreturn [r, ProjectSettings.get_setting(\"display/window/size/viewport_width\")]")
	b, _ := os.ReadFile(filepath.Join(root, "project.godot"))
	if got != "[888, 888]" || !strings.Contains(string(b), "viewport_width=888") || have(root, "addons/jam/"+turnedOff) {
		t.Fatalf("%s\n%s", got, b)
	}
}

// A shader tab that is open but not changed kept the old text. Saving it undid
// what others had done, and jam had been told that it was taken in.
func TestRealGodotOpenShaderTakesInChanges(t *testing.T) {
	_, got := realGodot(t, oddProject, "pass", `const S = "res://s.gdshader"
var put_shader = func(v):
	var f = FileAccess.open(S, FileAccess.WRITE)
	f.store_string("shader_type canvas_item;\nvoid fragment() { COLOR.r = %s; }\n" % v)
	f.close()
put_shader.call("0.1")
EditorInterface.get_resource_filesystem().scan()
await get_tree().create_timer(2.0).timeout
EditorInterface.edit_resource(load(S))
await get_tree().create_timer(2.0).timeout
var jam
for n in get_tree().root.find_children("*", "", true, false):
	if n.get_script() and n.get_script().resource_path.begins_with("res://addons/jam/"): jam = n
jam._list_files()
jam._unsaved()
put_shader.call("0.5")
jam._todo[S] = 7
jam._scan = true
await get_tree().create_timer(6.0).timeout
var tabs = []
for e in get_tree().root.find_children("*", "CodeEdit", true, false):
	if "shader_type" in e.text: tabs.append(e.text.contains("0.5"))
return [load(S).code.contains("0.5"), tabs, jam._acks.get(S), S in jam._unsaved()]`)
	if got != "[true, [true], 7, false]" {
		t.Fatal(got)
	}
}

// Somebody who only works in Godot is told once that jam is not running.
func TestRealGodotSaysOnceThatJamIsOff(t *testing.T) {
	for auto, want := range map[string]string{"true": "[false, true]", "false": "[false, false]"} {
		_, got := realGodot(t, oddProject, `DirAccess.make_dir_recursive_absolute("res://.git/jam")
var f = FileAccess.open("res://.git/jam/config.json", FileAccess.WRITE)
f.store_string("{\"auto\": `+auto+`}")
f.close()`, `var jam
for n in get_tree().root.find_children("*", "", true, false):
	if n.get_script() and n.get_script().resource_path.begins_with("res://addons/jam/"): jam = n
var early = jam._told.has("jam")
await get_tree().create_timer(18.0).timeout
return [early, jam._told.has("jam")]`)
		if got != want {
			t.Fatal(auto, got)
		}
	}
}
