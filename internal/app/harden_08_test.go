package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPluginInUnusualProjectFiles(t *testing.T) {
	other := `"res://addons/a/plugin.cfg"`
	for name, in := range map[string]string{
		"empty":              "",
		"comment names it":   "config_version=5\n\n; res://addons/jam/plugin.cfg was here\n",
		"text names it":      "config_version=5\n\n[application]\n\nconfig/description=\"see res://addons/jam/plugin.cfg\"\n",
		"spaces":             "config_version=5\n\n[editor_plugins]\n\nenabled = PackedStringArray( " + other + " )\n",
		"several lines":      "config_version=5\n\n[editor_plugins]\n\nenabled=PackedStringArray(\n\t" + other + ",\n)\n\n[input]\n",
		"no list":            "config_version=5\n\n[editor_plugins]\n\n[zylann]\n\nenabled=PackedStringArray(\"x\")\n",
		"other section's":    "config_version=5\n\n[zylann]\n\nenabled=PackedStringArray(\"x\")\n",
		"section in a text":  "config_version=5\n\n[application]\n\nconfig/description=\"a\n[editor_plugins]\nb\"\n",
		"section in comment": "config_version=5\n\n;[editor_plugins]\n\n[input]\n",
		"windows":            "config_version=5\r\n\r\n[editor_plugins]\r\n\r\nenabled=PackedStringArray(" + other + ")\r\n",
		"bracket in a path":  "config_version=5\n\n[editor_plugins]\n\nenabled=PackedStringArray(\"res://addons/a (b)/plugin.cfg\")\n",
	} {
		out, did := enablePlugin(in)
		if !did || !pluginOn(out) {
			t.Errorf("%s: not enabled:\n%s", name, out)
		}
		if again, did := enablePlugin(out); did || again != out {
			t.Errorf("%s: changed twice:\n%s", name, again)
		}
		if strings.Contains(in, "\r\n") != strings.Contains(out, "\r\n") || strings.Contains(in, "\r\n") && strings.Count(out, "\n") != strings.Count(out, "\r\n") {
			t.Errorf("%s: mixed line ends: %q", name, out)
		}
		if strings.Contains(in, "\"x\"") && !strings.Contains(out, "[zylann]\n\nenabled=PackedStringArray(\"x\")") {
			t.Errorf("%s: changed another section:\n%s", name, out)
		}
		for _, l := range strings.Fields(in) {
			if !strings.Contains(out, strings.Trim(l, ",)")) {
				t.Errorf("%s: %s is gone:\n%s", name, l, out)
			}
		}
	}
}

func godotDir(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for f, s := range files {
		p := filepath.Join(root, f)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func have(root, f string) bool { _, err := os.Stat(filepath.Join(root, f)); return err == nil }

func TestPluginGoesOnlyWhereItBelongs(t *testing.T) {
	foreign := "[plugin]\n\nname=\"Jam\"\ndescription=\"\"\nauthor=\"somebody\"\nversion=\"1.0\"\nscript=\"jam.gd\"\n"
	root := godotDir(t, map[string]string{"project.godot": "config_version=5\n", "addons/jam/plugin.cfg": foreign})
	if m := ensureGodot(root); m != "" || have(root, "addons/jam/jam_3.gd") {
		t.Fatal("took over another plugin's folder: ", m)
	}
	for _, old := range []string{"config_version=4\n\n[editor_plugins]\n\nenabled=PoolStringArray( )\n", "config_version=5\n\n[application]\n\nconfig/features=PackedStringArray(\"4.1\", \"Forward Plus\")\n"} {
		root = godotDir(t, map[string]string{"project.godot": old})
		if m := ensureGodot(root); m != "" || have(root, "addons") {
			t.Fatal("installed in a Godot that cannot run it: ", m)
		}
	}
	root = godotDir(t, map[string]string{"client/project.godot": "config_version=5\n", "server/project.godot": "config_version=5\n", "addons/x/project.godot": "config_version=5\n"})
	ensureGodot(root)
	if !have(root, "client/addons/jam/jam_3.gd") || !have(root, "server/addons/jam/jam_3.gd") || have(root, "addons/x/addons") {
		t.Fatal("client and server both need it")
	}
	root = godotDir(t, map[string]string{"project.godot": "config_version=5\n"})
	out := t.TempDir()
	if err := os.Symlink(out, filepath.Join(root, "addons")); err != nil {
		t.Fatal(err)
	}
	if ensureGodot(root); have(out, "jam") {
		t.Fatal("wrote outside of the project")
	}
}

func TestPluginStaysOffWhenTurnedOff(t *testing.T) {
	a, _ := two(t)
	off := "config_version=5\n"
	a.write("project.godot", off)
	a.jam("setup", "godot")
	on := a.read("project.godot")
	if !pluginOn(on) {
		t.Fatal(on)
	}
	a.jam("sync")
	// Godot has written its own memory over the file: nobody decided that.
	a.write("project.godot", off)
	if ensureGodot(a.dir); a.read("project.godot") != on {
		t.Fatal("not protected any more")
	}
	// Turned off in Godot's settings: the plugin leaves a note.
	a.write("project.godot", off)
	a.write("addons/jam/"+turnedOff, "x")
	if ensureGodot(a.dir); a.read("project.godot") != off {
		t.Fatal("turned on against the human's will")
	}
	if s, _ := a.try("doctor"); !strings.Contains(s, "turned the plugin off") || !strings.Contains(s, "jam setup godot") {
		t.Fatal(s)
	}
	a.jam("setup", "godot")
	if a.read("project.godot") != on || have(a.dir, "addons/jam/"+turnedOff) {
		t.Fatal("not back")
	}
	// Turned off, and the folder deleted.
	a.jam("sync")
	a.write("project.godot", off)
	if err := os.RemoveAll(filepath.Join(a.dir, "addons")); err != nil {
		t.Fatal(err)
	}
	if ensureGodot(a.dir); have(a.dir, "addons") {
		t.Fatal("came back after it was removed")
	}
}

// Replacing a script under a running editor can crash Godot. So a new version
// comes next to the old one, and only plugin.cfg changes.
func TestLoadedPluginScriptIsNeverReplaced(t *testing.T) {
	c, _ := assets.ReadFile("assets/godot/plugin.cfg")
	for _, f := range []string{pluginScript(), pluginScript() + ".uid"} {
		if _, err := assets.ReadFile("assets/godot/" + f); err != nil {
			t.Fatal("version and file name differ: ", err)
		}
	}
	if !strings.Contains(string(c), `script="`+pluginScript()+`"`) {
		t.Fatal("plugin.cfg names another script")
	}
	cfg := func(v int) string {
		s := strings.ReplaceAll(string(c), pluginScript(), fmt.Sprintf("jam_%d.gd", v))
		return strings.Replace(s, fmt.Sprintf(`version="%d"`, addonVersion()), fmt.Sprintf(`version="%d"`, v), 1)
	}
	for _, v := range []int{addonVersion() - 1, addonVersion() + 1} { // from an older one; a teammate has a newer one
		old := fmt.Sprintf("addons/jam/jam_%d.gd", v)
		root := godotDir(t, map[string]string{"project.godot": "config_version=5\n", old: "loaded", "addons/jam/plugin.cfg": cfg(v)})
		ensureGodot(root)
		b, _ := os.ReadFile(filepath.Join(root, old))
		now := pluginVersion(filepath.Join(root, "addons/jam"))
		if string(b) != "loaded" || now != max(v, addonVersion()) || have(root, "addons/jam/"+pluginScript()) != (v < addonVersion()) {
			t.Fatal(v, now, string(b))
		}
	}
}

func TestBothInstallThePluginAtOnce(t *testing.T) {
	a, b := two(t)
	a.jam("pause")
	b.jam("pause")
	for _, p := range []*pc{a, b} {
		p.write("project.godot", "config_version=5\n\n[application]\n\nconfig/name=\"G\"\n")
		p.jam("setup", "godot")
	}
	a.jam("resume")
	b.jam("resume")
	a.write("x.gd", "1")
	b.wants("x.gd", "1")
	b.write("y.gd", "1")
	a.wants("y.gd", "1")
	for _, p := range []*pc{a, b} {
		if s := p.read("project.godot"); strings.Count(s, pluginRes) != 1 || strings.Contains(p.jam("status"), "Conflict") {
			t.Fatal(s, p.jam("status"))
		}
	}
}

// plugin plays the Godot plugin: one report, and what jam answers.
func (p *pc) plugin(body map[string]any) (changed []string, next float64, ok bool) {
	r, ok := loadRunningAt(p.dir)
	if !ok {
		return nil, 0, false
	}
	c := &Client{run: r, hc: httpClient()}
	body["pid"], body["plugin"], body["root"] = os.Getpid(), 3, p.dir
	out, err := c.post("/api/editor", body, time.Second)
	if err != nil {
		return nil, 0, false
	}
	var m struct {
		Changed []string
		Next    float64
	}
	if json.Unmarshal(out, &m) != nil || m.Next == 0 {
		return nil, 0, false
	}
	return m.Changed, m.Next, true
}

func TestEditorHearsWhatItMissed(t *testing.T) {
	a, b := two(t)
	sc := "[gd_scene format=3]\n\n[node name=\"L\" type=\"Node2D\"]\n"
	a.write("l.tscn", sc)
	b.wants("l.tscn", sc)
	started := time.Now().UnixMilli()
	_, since, ok := b.plugin(map[string]any{"scene": "res://l.tscn", "since": 0, "started": started})
	if !ok {
		t.Fatal("no answer")
	}
	time.Sleep(2 * time.Millisecond) // the change is from a later moment
	b.jam("stop")
	a.write("l.tscn", sc+"\n[node name=\"Tom\" type=\"Node2D\" parent=\".\"]\n")
	a.jam("sync")
	b.jam("start", "--no-hooks")
	b.eventually("the new version", func() bool { return strings.Contains(b.read("l.tscn"), "Tom") })
	for what, from := range map[string]float64{"where it was": since, "nothing (version 2)": 0} {
		b.eventually("told, when the editor knows "+what, func() bool {
			ch, _, _ := b.plugin(map[string]any{"scene": "res://l.tscn", "since": from, "started": started})
			return contains(ch, "res://l.tscn")
		})
	}
}

func TestJamStartsUnderUnsavedWork(t *testing.T) {
	a, b := two(t)
	sc := "[gd_scene format=3]\n\n[node name=\"L\" type=\"Node2D\"]\n"
	a.write("l.tscn", sc)
	a.write("project.godot", "config_version=5\n")
	b.wants("l.tscn", sc)
	b.eventually("plugin", func() bool { return have(b.dir, "addons/jam/plugin.cfg") })
	b.jam("sync")
	b.jam("stop")
	_ = os.MkdirAll(filepath.Join(b.dir, ".godot", "editor"), 0o755)
	a.write("l.tscn", sc+"\n[node name=\"Tom\" type=\"Node2D\" parent=\".\"]\n")
	a.jam("sync")
	stop, done := make(chan bool), make(chan bool)
	go func() { // Godot is open, and calls every second
		defer close(done)
		for !have(b.dir, ".git/jam/daemon.json") {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(time.Second)
		for {
			b.plugin(map[string]any{"scene": "res://l.tscn", "unsaved": []string{"res://l.tscn"}, "since": 0, "started": 1})
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
			}
		}
	}()
	defer func() { close(stop); <-done }()
	b.jam("start", "--no-hooks")
	b.eventually("held back", func() bool { return strings.Contains(b.jam("status"), "Held back: l.tscn") })
	if b.read("l.tscn") != sc {
		t.Fatal("overwritten under unsaved work")
	}
}

func TestTwoGodotProjects(t *testing.T) {
	a, _ := two(t)
	a.write("client/project.godot", "config_version=5\n")
	a.write("server/project.godot", "config_version=5\n")
	a.eventually("project found", func() bool { return a.jam("setup", "godot") != "" })
	r, _ := loadRunningAt(a.dir)
	c := &Client{run: r, hc: httpClient()}
	if _, err := c.post("/api/editor", map[string]any{"root": filepath.Join(a.dir, "server") + "/", "scene": "res://s.tscn", "unsaved": []string{"res://s.tscn"}, "pid": os.Getpid(), "started": 1}, time.Second); err != nil {
		t.Fatal(err)
	}
	if s := a.jam("status"); !strings.Contains(s, "unsaved: server/s.tscn") {
		t.Fatal(s)
	}
}

// The plugin has to follow the same rules as every caller: no token before the
// proof. This checks the text, because the tests cannot start Godot.
func TestPluginAsksForProof(t *testing.T) {
	b, err := assets.ReadFile("assets/godot/jam_3.gd")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, x := range []string{`"/api/proof"`, `"jam proof\n"`} {
		if !strings.Contains(s, x) {
			t.Error("missing: ", x)
		}
	}
	if strings.Count(s, "X-Jam-Token") != 1 || strings.Contains(s, "class_name") {
		t.Error("the token goes out in one place only, and no global names")
	}
}

func TestRunningPluginScriptWaits(t *testing.T) {
	a, b := two(t)
	a.write("addons/x/x.gd", "1\n")
	b.wants("addons/x/x.gd", "1\n")
	report := map[string]any{"since": 0, "started": 1, "running": []string{"res://addons/x/x.gd"}}
	if _, _, ok := b.plugin(report); !ok {
		t.Fatal("no answer")
	}
	b.hook("claude", "sB", "SessionStart", nil)
	if d := denied(b.edit("sB", "addons/x/x.gd")); !strings.Contains(d, "crash Godot") {
		t.Fatal(d)
	}
	if d := denied(b.edit("sB", "addons/x/x.gd")); d != "" {
		t.Fatal("stopped twice: ", d)
	}
	a.write("addons/x/x.gd", "2\n")
	a.write("y.gd", "2\n")
	b.wants("y.gd", "2\n")
	b.eventually("waits", func() bool { return strings.Contains(b.jam("status"), "Held back: addons/x/x.gd") })
	if strings.Contains(b.jam("status"), "unsaved: addons") || b.read("addons/x/x.gd") != "1\n" {
		t.Fatal(b.read("addons/x/x.gd"), b.jam("status"))
	}
	report["running"] = []string{} // Godot is closed
	b.plugin(report)
	b.wants("addons/x/x.gd", "2\n")
}
