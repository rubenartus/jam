package engine

import (
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"
)

const bigScene = "[gd_scene format=3]\n\n[node name=\"L\" type=\"Node2D\"]\n\n" +
	"[node name=\"P\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 1)\n\n" +
	"[node name=\"Q\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(2, 2)\n\n" +
	"[node name=\"R\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(3, 3)\n"

// swap applies "old new" pairs.
func swap(s string, p ...string) string {
	for i := 0; i < len(p); i += 2 {
		s = strings.Replace(s, p[i], p[i+1], 1)
	}
	return s
}

func has(t *testing.T, b *box, p string, want ...string) {
	t.Helper()
	s := b.read(p)
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Fatalf("%s: %s lost %s:\n%s", b.h.name, p, w, s)
		}
	}
}

// One change lands, the editor has not reloaded it when its human begins to
// edit, and a second change arrives. The save comes from before the first.
func TestSecondChangeWhileUnsavedKeepsTheFirst(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked = true, map[string]int64{}
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
	a.sync()
	b.sync()
	b.h.unsaved["l.tscn"] = true
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)", "(2, 2)", "(22, 22)"))
	a.sync()
	b.sync()
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
	delete(b.h.unsaved, "l.tscn")
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.noConflicts()
		has(t, x, "l.tscn", "(11, 11)", "(22, 22)", "(33, 33)")
	}
}

// An agent writes a file that already waits because its human has unsaved work
// in it. The human's save must not swallow the agent's edit.
func TestAgentWritesAWaitingFile(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked = true, map[string]int64{}
	b.h.unsaved["l.tscn"] = true
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
	a.sync()
	b.sync()
	b.write("l.tscn", swap(bigScene, "(2, 2)", "(22, 22)")) // the agent
	b.h.agent = map[string]bool{"l.tscn": true}
	b.sync()
	b.h.agent = nil
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)")) // the human
	delete(b.h.unsaved, "l.tscn")
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.noConflicts()
		has(t, x, "l.tscn", "(11, 11)", "(22, 22)", "(33, 33)")
	}
}

// An agent resolves a conflict while the human still has "ours" open. The next
// save comes from there and must not undo what the other side did.
func TestSavingAfterAnAgentResolved(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked = true, map[string]int64{}
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)", "(2, 2)", "(20, 20)"))
	a.sync()
	ours := swap(bigScene, "(1, 1)", "(10, 10)")
	b.write("l.tscn", ours)
	b.sync()
	c := b.only()
	b.write("l.tscn", swap(bigScene, "(1, 1)", "(15, 15)", "(2, 2)", "(20, 20)"))
	b.h.agent = map[string]bool{"l.tscn": true}
	if _, _, err := b.Resolve(c.ID, "", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	b.h.agent = nil
	b.write("l.tscn", swap(ours, "(3, 3)", "(33, 33)"))
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.noConflicts()
		has(t, x, "l.tscn", "(15, 15)", "(20, 20)", "(33, 33)")
	}
}

// An agent changes the same value twice while the editor has not caught up.
// That is no conflict of the agent with itself.
func TestAgentWritesTwiceUnderAnOpenEditor(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked = true, map[string]int64{}
	b.h.unsaved["l.tscn"] = true
	b.h.agent = map[string]bool{"l.tscn": true}
	b.write("l.tscn", swap(bigScene, "(1, 1)", "(10, 10)"))
	b.sync()
	b.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
	b.sync()
	b.noConflicts()
	b.h.agent = nil
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
	delete(b.h.unsaved, "l.tscn")
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.noConflicts()
		has(t, x, "l.tscn", "(11, 11)", "(33, 33)")
	}
}

// A command or VS Code writes a file under the editor. Nobody tells jam, but
// the editor's reports show a little later that it was not the editor.
func TestUnknownWriterUnderAnOpenEditor(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked = true, map[string]int64{}
	b.h.unsaved["l.tscn"] = true
	b.h.writer = map[string]Writer{"l.tscn": Unknown}
	b.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
	b.sync()
	b.h.writer = map[string]Writer{"l.tscn": Other}
	b.sync()
	b.h.writer = map[string]Writer{"l.tscn": Editor}
	delete(b.h.unsaved, "l.tscn")
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.noConflicts()
		has(t, x, "l.tscn", "(11, 11)", "(33, 33)")
	}
}

// An agent writes a scene, and a second later the human saves the older one from
// the editor. jam has not synced in between.
func TestSaveRightAfterAnAgent(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		a, b := pair(t, map[string]string{"l.tscn": bigScene})
		b.h.open, b.h.acked = true, map[string]int64{}
		if waiting {
			b.h.unsaved["l.tscn"] = true
			a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
			a.sync()
			b.sync()
		}
		b.write("l.tscn", swap(bigScene, "(2, 2)", "(22, 22)")) // the agent
		b.Seen("l.tscn")
		b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)")) // the human
		b.h.writer = map[string]Writer{"l.tscn": Editor}
		delete(b.h.unsaved, "l.tscn")
		b.sync()
		a.sync()
		for _, x := range []*box{a, b} {
			x.noConflicts()
			has(t, x, "l.tscn", "(22, 22)", "(33, 33)")
			if waiting {
				has(t, x, "l.tscn", "(11, 11)")
			}
		}
	}
}

// The editor has not taken in the first change yet and saves in the very moment
// in which the second one is put into the folder.
func TestSaveWhileTheSecondChangeIsWritten(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked = true, map[string]int64{}
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
	a.sync()
	b.sync()
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)", "(2, 2)", "(22, 22)"))
	a.sync()
	did := false
	beforeSwap = func(p string) {
		if p == "l.tscn" && !did {
			did = true
			b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
		}
	}
	defer func() { beforeSwap = nil }()
	b.sync()
	if !did {
		t.Fatal("nothing was swapped")
	}
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.noConflicts()
		has(t, x, "l.tscn", "(11, 11)", "(22, 22)", "(33, 33)")
	}
}

// The hook of an agent, or the report of the editor, comes a moment after the
// file. Until then nobody guesses who wrote it.
func TestLateHookOfAnAgent(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked, b.h.writer = true, map[string]int64{}, map[string]Writer{"l.tscn": Unknown}
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(10, 10)"))
	a.sync()
	b.sync()
	b.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)")) // read what tom wrote, changed it again
	b.sync()
	b.noConflicts()
	b.h.agent = map[string]bool{"l.tscn": true}
	b.sync()
	a.sync()
	b.noConflicts()
	has(t, a, "l.tscn", "(11, 11)")
}

// As above, but the editor's report of its save comes only after a sync.
func TestLateReportOfASaveOverAnAgent(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked, b.h.writer = true, map[string]int64{}, map[string]Writer{"l.tscn": Unknown}
	b.write("l.tscn", swap(bigScene, "(2, 2)", "(22, 22)"))
	b.Seen("l.tscn")
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
	b.sync()
	b.h.writer["l.tscn"] = Editor
	b.sync()
	a.sync()
	b.noConflicts()
	has(t, a, "l.tscn", "(22, 22)", "(33, 33)")
}

// Tom renames a scene and removes a script. Ben has unsaved changes in a scene
// that uses both, and Godot could not save that without the old files.
func TestFilesOfAnUnsavedSceneStay(t *testing.T) {
	child := strings.Replace(bigScene, `name="L"`, `name="C"`, 1)
	par := "[gd_scene format=3]\n\n[ext_resource type=\"PackedScene\" path=\"res://child.tscn\" id=\"1_a\"]\n" +
		strings.TrimPrefix(bigScene, "[gd_scene format=3]\n") + "\n[node name=\"I\" parent=\".\" instance=ExtResource(\"1_a\")]\n"
	sub := "[ext_resource type=\"Script\" path=\"res://s.gd\" id=\"1_s\"]\n"
	child = strings.Replace(child, "\n\n", "\n\n"+sub+"\n", 1)
	a, b := pair(t, map[string]string{"g/project.godot": "x\n", "g/child.tscn": child, "g/par.tscn": par, "g/s.gd": "a\n", "g/s.gd.uid": "uid://s\n", "g/other.gd": "b\n"})
	b.h.open, b.h.acked = true, map[string]int64{}
	b.h.unsaved["g/par.tscn"] = true
	a.write("g/kid.tscn", strings.Replace(child, sub+"\n", "", 1))
	a.write("g/par.tscn", strings.Replace(par, "child.tscn", "kid.tscn", 1))
	a.rm("g/child.tscn")
	a.rm("g/s.gd")
	a.rm("g/s.gd.uid")
	a.rm("g/other.gd")
	a.sync()
	b.sync()
	b.sync()
	b.want("g/child.tscn", child)
	b.want("g/s.gd", "a\n")
	b.want("g/s.gd.uid", "uid://s\n")
	b.want("g/other.gd", "<none>")
	b.write("g/par.tscn", strings.Replace(par, "(3, 3)", "(33, 33)", 1))
	delete(b.h.unsaved, "g/par.tscn")
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.noConflicts()
		has(t, x, "g/par.tscn", "kid.tscn", "(33, 33)")
		x.want("g/child.tscn", "<none>")
		x.want("g/s.gd", "<none>")
		x.want("g/s.gd.uid", "<none>")
	}
}

// The agent's file is too young to be shared when jam looks at it. Then the
// editor saves its older version over it.
func TestSaveOverAFileThatStillRests(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked, b.h.writer = true, map[string]int64{}, map[string]Writer{"l.tscn": Unknown}
	b.C.Quiet = time.Hour
	b.write("l.tscn", swap(bigScene, "(2, 2)", "(22, 22)"))
	b.Seen("l.tscn")
	b.sync()
	b.C.Quiet = 0
	b.h.writer["l.tscn"] = Editor
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
	b.sync()
	a.sync()
	b.noConflicts()
	has(t, a, "l.tscn", "(22, 22)", "(33, 33)")
}

// jam combines a save with a change by others and writes the result. The editor
// takes that in, and its human goes on with the same node. That is no conflict
// of the human with their own earlier save.
func TestOwnResultIsNobodysChange(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked, b.h.writer = true, map[string]int64{}, map[string]Writer{}
	b.h.unsaved["l.tscn"] = true
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
	a.sync()
	b.sync()
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
	delete(b.h.unsaved, "l.tscn")
	b.h.writer["l.tscn"] = Unknown // of the file that jam writes now
	b.sync()
	b.h.acked["l.tscn"] = b.st.Gen
	b.h.writer["l.tscn"] = Other
	b.sync()
	b.h.writer["l.tscn"] = Editor
	b.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)", "(3, 3)", "(34, 34)"))
	b.sync()
	b.noConflicts()
	a.sync()
	has(t, a, "l.tscn", "(11, 11)", "(34, 34)")
}

// The report of a save over an agent's edit arrives in the middle of a sync.
func TestReportInTheMiddleOfASync(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked, b.h.writer = true, map[string]int64{}, map[string]Writer{"l.tscn": Editor}
	b.write("l.tscn", swap(bigScene, "(2, 2)", "(22, 22)"))
	b.Seen("l.tscn")
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
	answers = []Writer{Unknown}
	defer func() { answers = nil }()
	b.sync()
	b.sync()
	a.sync()
	b.noConflicts()
	has(t, a, "l.tscn", "(22, 22)", "(33, 33)")
}

// The editor has a change already, only jam does not know that. Saving it is no
// conflict with the next change of the same value. One that lacks a part of it
// still counts as old.
func TestSaveThatHasTheChangeAlready(t *testing.T) {
	for _, all := range []bool{true, false} {
		a, b := pair(t, map[string]string{"l.tscn": bigScene})
		b.h.open, b.h.acked = true, map[string]int64{}
		v1 := swap(bigScene, "(1, 1)", "(10, 10)", "(2, 2)", "(20, 20)")
		a.write("l.tscn", v1)
		a.sync()
		b.sync()
		b.h.unsaved["l.tscn"] = true
		if all {
			a.write("l.tscn", swap(v1, "(10, 10)", "(11, 11)"))
			a.sync()
			b.sync() // waits
			b.write("l.tscn", swap(v1, "(3, 3)", "(33, 33)"))
		} else {
			b.write("l.tscn", swap(bigScene, "(1, 1)", "(10, 10)", "(3, 3)", "(33, 33)"))
		}
		a.sync()
		delete(b.h.unsaved, "l.tscn")
		b.sync()
		a.sync()
		b.noConflicts()
		has(t, a, "l.tscn", "(20, 20)", "(33, 33)")
		if all {
			has(t, a, "l.tscn", "(11, 11)")
		}
	}
}

// A command changes a scene that is unsaved in Godot. Before it is clear who that
// was, a change by somebody else makes the file wait.
func TestCommandThenAWait(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.open, b.h.acked, b.h.writer = true, map[string]int64{}, map[string]Writer{"l.tscn": Unknown}
	b.h.unsaved["l.tscn"] = true
	b.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
	b.sync()
	a.sync()
	a.write("l.tscn", swap(a.read("l.tscn"), "(2, 2)", "(22, 22)"))
	a.sync()
	b.sync()
	b.h.writer["l.tscn"] = Other
	b.sync()
	b.h.writer["l.tscn"] = Editor
	b.write("l.tscn", swap(bigScene, "(3, 3)", "(33, 33)"))
	delete(b.h.unsaved, "l.tscn")
	b.sync()
	a.sync()
	b.noConflicts()
	has(t, a, "l.tscn", "(11, 11)", "(22, 22)", "(33, 33)")
}

// Godot is just starting, and reads a file before its plugin can report.
func TestChangeWhileGodotStarts(t *testing.T) {
	a, b := pair(t, map[string]string{"l.tscn": bigScene})
	b.h.acked = map[string]int64{}
	a.write("l.tscn", swap(bigScene, "(1, 1)", "(11, 11)"))
	a.sync()
	b.sync()
	b.h.open = true
	b.write("l.tscn", swap(bigScene, "(2, 2)", "(22, 22)"))
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		has(t, x, "l.tscn", "(11, 11)", "(22, 22)")
	}
}

// Godot on both computers makes its own .uid for a new script, on this one in
// the very moment the other's arrives. That is nothing to bother people with.
func TestUidWrittenWhileTheOtherArrives(t *testing.T) {
	a, b := pair(t, map[string]string{"x.gd": "a\n", ".gitignore": "*.uid\n"})
	b.write("x.gd.uid", "uid://ben\n")
	b.sync()
	a.write(".gitignore", "\n")
	a.write("x.gd.uid", "uid://tom\n")
	a.sync()
	b.sync()
	b.noConflicts()
	b.want("x.gd.uid", "uid://tom\n")
}

// answers are given by Writer one after the other, before anything else.
var answers []Writer

func (h *fakeHost) Writer(p string) Writer {
	if len(answers) > 0 {
		w := answers[0]
		answers = answers[1:]
		return w
	}
	if w, ok := h.writer[p]; ok {
		return w
	}
	return Editor
}

// memoryEditor is what matters of an open editor with jam's plugin: it keeps scenes in
// memory, reloads a changed one unless it has unsaved work, and then says so.
type memoryEditor struct {
	*box
	mem, last map[string]string // in memory; what it wrote last
	dirty     map[string]bool
	todo      map[string]int64
}

func (g *memoryEditor) edit(p, node, v string) {
	g.mem[p] = setNode(g.mem[p], node, v)
	g.dirty[p] = true
}

func (g *memoryEditor) save(p string) {
	g.write(p, g.mem[p])
	g.last[p] = g.mem[p]
	delete(g.dirty, p)
}

// report is one round trip of the plugin: what is unsaved goes to jam, what
// has changed on disk comes back.
func (g *memoryEditor) report() {
	g.h.unsaved = map[string]bool{}
	for p := range g.dirty {
		g.h.unsaved[p] = true
	}
	for p, n := range g.h.wrote {
		g.todo[p] = max(g.todo[p], n)
	}
	g.h.wrote = nil
	for p, n := range g.todo {
		if g.dirty[p] {
			continue
		}
		delete(g.todo, p)
		if s := g.read(p); s != g.last[p] {
			g.mem[p] = s
			g.h.acked[p] = max(g.h.acked[p], n)
		}
	}
}

func setNode(s, node, v string) string {
	i := strings.Index(s, `[node name="`+node+`"`)
	j := i + strings.Index(s[i:], "position = ")
	k := j + strings.Index(s[j:], "\n")
	return s[:j] + "position = Vector2(" + v + ", 0)" + s[k:]
}

func getNode(s, node string) string {
	i := strings.Index(s, `[node name="`+node+`"`)
	if i < 0 {
		return "<none>"
	}
	_, r, _ := strings.Cut(s[i:], "Vector2(")
	v, _, _ := strings.Cut(r, ",")
	return v
}

// Two people with open editors, and an agent on each computer, change the same
// scenes for a long time. Each has a node of their own, so nothing ever
// clashes, and in the end every node must have the value it got last.
// EDITOR_SEEDS=first-last EDITOR_ROUNDS=n
func TestEditorsAndAgentsLoseNothing(t *testing.T) {
	lo, hi, rounds := 1, 2, 40
	if s := os.Getenv("EDITOR_SEEDS"); s != "" {
		fmt.Sscanf(s, "%d-%d", &lo, &hi)
	}
	if s := os.Getenv("EDITOR_ROUNDS"); s != "" {
		fmt.Sscan(s, &rounds)
	}
	for seed := lo; seed <= hi; seed++ {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) { editorsModel(t, int64(seed), rounds) })
	}
}

func editorsModel(t *testing.T, seed int64, rounds int) {
	rnd := rand.New(rand.NewSource(seed))
	src := "[gd_scene format=3]\n\n[node name=\"L\" type=\"Node2D\"]\n"
	for _, n := range []string{"tom", "tomA", "ben", "benA", "X"} {
		src += "\n[node name=\"" + n + "\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 0)\n"
	}
	files := map[string]string{"a.tscn": src, "b.tscn": src}
	a, b := pair(t, files)
	var gs []*memoryEditor
	want := map[string]string{}
	for _, x := range []*box{a, b} {
		x.h.open, x.h.acked, x.h.writer, x.h.agent = true, map[string]int64{}, map[string]Writer{}, map[string]bool{}
		g := &memoryEditor{x, map[string]string{}, map[string]string{}, map[string]bool{}, map[string]int64{}}
		for p, s := range files {
			g.mem[p] = s
			for _, n := range []string{"tom", "tomA", "ben", "benA"} {
				want[p+" "+n] = "1"
			}
		}
		gs = append(gs, g)
	}
	var lg []string
	note := func(f string, a ...any) { lg = append(lg, fmt.Sprintf(f, a...)) }
	unsaved := map[string]string{}
	save := func(g *memoryEditor, p string) {
		g.save(p)
		g.h.writer[p] = Editor
		k := p + " " + g.h.name
		if v := unsaved[k]; v != "" {
			want[k] = v
			delete(unsaved, k)
		}
	}
	sync := func(g *memoryEditor) {
		g.sync()
		g.h.agent = map[string]bool{}
	}
	check := func() {
		for i := 0; i < 3; i++ {
			for _, g := range gs {
				if i == 0 {
					for p := range g.dirty {
						save(g, p)
					}
				}
				sync(g)
				g.report()
			}
		}
		for _, g := range gs {
			for _, c := range g.Snapshot().Conflicts {
				t.Fatalf("%s: conflict on %s: %s\n%s", g.h.name, c.Path, c.Why, strings.Join(lg, "\n"))
			}
			for k, v := range want {
				p, n, _ := strings.Cut(k, " ")
				if got := getNode(g.read(p), n); got != v {
					t.Fatalf("%s: %s is %s, want %s\n%s", g.h.name, k, got, v, strings.Join(lg, "\n"))
				}
			}
		}
	}
	for i := 1; i <= rounds; i++ {
		g := gs[rnd.Intn(2)]
		p := []string{"a.tscn", "b.tscn"}[rnd.Intn(2)]
		v := fmt.Sprint(1000 + i)
		what := ""
		switch rnd.Intn(8) {
		case 0, 1:
			what = "edit"
			g.edit(p, g.h.name, v)
			unsaved[p+" "+g.h.name] = v
		case 2, 3:
			what = "save"
			save(g, p)
		case 4:
			what = "agent"
			g.write(p, setNode(g.read(p), g.h.name+"A", v))
			g.h.agent[p] = true
			g.h.writer[p] = Unknown
			g.Seen(p)
			want[p+" "+g.h.name+"A"] = v
		case 5:
			if !g.h.unsaved[p] || !g.dirty[p] {
				continue
			}
			what = "command"
			g.write(p, setNode(g.read(p), g.h.name+"A", v))
			g.h.writer[p] = Other
			want[p+" "+g.h.name+"A"] = v
		case 6:
			what = "report"
			g.report()
		}
		note("%d %s %s %s", i, g.h.name, what, p)
		if what != "edit" || rnd.Intn(2) == 0 {
			if rnd.Intn(4) > 0 { // the plugin reports a save at once, most of the time
				g.report()
				note("  reported")
			}
			sync(g)
			note("  synced")
		}
		if i%20 == 0 {
			check()
			note("ok")
		}
	}
	check()
}
