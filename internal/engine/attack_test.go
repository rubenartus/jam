package engine

// Reproductions of sync-engine bugs. Every test asserts the CORRECT behaviour,
// so a FAIL means that the bug is there.
// Run: repro/run-engine.sh [regexp]

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (b *box) try() Result { b.t.Helper(); return b.Engine.Sync(true) }
func (b *box) head(p string) string {
	s, ok := b.R.TreeEntry("HEAD", p)
	if !ok {
		return "<none>"
	}
	x, _ := b.R.Blob(s.ID)
	return string(x)
}
func (b *box) everInHistory(s string) bool {
	out, _ := b.R.Run("log", "--all", "--format=%h", "-S"+s)
	return strings.TrimSpace(out) != ""
}
func duo(t *testing.T) (*box, *box) {
	r := newRemote(t)
	a := newBox(t, r, "ann")
	a.write("seed.txt", "seed\n")
	a.sync()
	b := newBox(t, r, "bob")
	b.sync()
	return a, b
}
func (b *box) settle(o *box)            { b.t.Helper(); b.sync(); o.sync(); b.sync(); o.sync() }
func (b *box) reopen() (*Engine, error) { return New(b.R, b.C, b.h) }

// 1: held file; the other side turns that name into a folder
func TestAttackHeldFileBecomesFolder(t *testing.T) {
	for _, why := range []string{"unsaved", "conflict"} {
		t.Run(why, func(t *testing.T) {
			a, b := duo(t)
			a.write("x", "one\ntwo\n")
			a.settle(b)
			if why == "unsaved" {
				b.h.unsaved["x"] = true
				a.write("x", "ONE\ntwo\n")
				a.sync()
				b.sync()
			} else {
				a.write("x", "AAA\ntwo\n")
				b.write("x", "BBB\ntwo\n")
				a.sync()
				b.sync()
			}
			a.rm("x")
			a.write("x/inner.txt", "precious inner\n")
			a.write("x/inner2.txt", "precious inner2\n")
			a.sync()
			r := b.try()
			t.Logf("bob: %+v", r)
			b.write("other.txt", "z")
			r = b.try()
			t.Logf("bob: %+v", r)
			a.try()
			a.want("x/inner.txt", "precious inner\n")
		})
	}
}

// 2: unshared local file/folder where a shared folder/file arrives
func TestAttackIgnoredFileMeetsFolder(t *testing.T) {
	a, b := duo(t)
	os.WriteFile(filepath.Join(b.R.GitDir, "info", "exclude"), []byte("build\n"), 0o644)
	b.write("build", "local file")
	a.write("build/x.txt", "x")
	a.write("later.txt", "1")
	a.sync()
	r := b.try()
	if r.State != "ok" {
		t.Fatalf("stuck: %+v", r)
	}
}
func TestAttackIgnoredFolderMeetsFile(t *testing.T) {
	a, b := duo(t)
	os.WriteFile(filepath.Join(b.R.GitDir, "info", "exclude"), []byte("build\n"), 0o644)
	b.write("build/out.txt", "local")
	a.write("build", "x")
	a.sync()
	r := b.try()
	if r.State != "ok" {
		t.Fatalf("stuck: %+v", r)
	}
}
func TestAttackFolderWithIgnoredLeftoverReplacedByFile(t *testing.T) {
	a, b := duo(t)
	a.write(".gitignore", "*.tmp\n")
	a.write("d/f.txt", "f")
	a.settle(b)
	b.write("d/cache.tmp", "local")
	a.rm("d")
	a.write("d", "now a file")
	a.sync()
	r := b.try()
	if r.State != "ok" {
		t.Fatalf("stuck: %+v", r)
	}
}

// 3: a tracked file outgrows the limit here, the other side edits it
func TestAttackGrownLargeFileThenRemoteEdit(t *testing.T) {
	a, b := duo(t)
	b.C.MaxFile = 1000
	a.write("big.dat", strings.Repeat("a", 900))
	a.settle(b)
	b.write("big.dat", strings.Repeat("b", 2000))
	b.sync()
	a.write("big.dat", strings.Repeat("c", 800))
	a.write("unrelated.txt", "hello")
	a.sync()
	r := b.try()
	t.Logf("%+v conf=%d", r, len(b.Snapshot().Conflicts))
	b.want("unrelated.txt", "hello")
}

// 3b: same, tracked folder that becomes a nested repo
func TestAttackTrackedFolderBecomesNestedRepo(t *testing.T) {
	a, b := duo(t)
	a.write("addon/f.txt", "1")
	a.settle(b)
	sh(t, filepath.Join(b.R.Root, "addon"), "git", "init", "-q")
	b.write("addon/f.txt", "2 local")
	b.sync()
	a.write("addon/f.txt", "3 remote")
	a.write("unrelated.txt", "hello")
	a.sync()
	r := b.try()
	t.Logf("%+v", r)
	b.want("unrelated.txt", "hello")
}

// 4: edits made to a held file, then --take ours/theirs
func TestAttackTakeOursDropsNewerEdits(t *testing.T) {
	a, b := duo(t)
	a.write("f", "1\n")
	a.settle(b)
	a.write("f", "ann\n")
	b.write("f", "bob\n")
	a.sync()
	b.sync()
	c := b.only()
	b.write("f", "bob\nBOB-KEPT-WORKING-HERE\n")
	b.sync()
	if _, _, err := b.Resolve(c.ID, "ours", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	if !strings.Contains(b.read("f"), "KEPT-WORKING") && !b.everInHistory("KEPT-WORKING") {
		t.Fatalf("newer text is gone from disk and history; f=%q", b.read("f"))
	}
}

// 5: git commit by hand while a file is held
func TestAttackManualCommitWhileHeld(t *testing.T) {
	a, b := duo(t)
	a.write("f", "1\n")
	a.settle(b)
	a.write("f", "ann\n")
	b.write("f", "bob\n")
	a.sync()
	b.sync()
	b.only()
	sh(t, b.R.Root, "git", "add", "-A")
	sh(t, b.R.Root, "git", "commit", "-qm", "by hand")
	b.sync()
	a.sync()
	t.Logf("open conflicts at bob: %d", len(b.Snapshot().Conflicts))
	a.want("f", "ann\n")
}

// 6: engine.json emptied by a power failure while a conflict is open
func TestAttackStateFileLost(t *testing.T) {
	a, b := duo(t)
	a.write("f", "1\n")
	a.settle(b)
	a.write("f", "ann\n")
	b.write("f", "bob\n")
	a.sync()
	b.sync()
	b.only()
	os.Truncate(b.stateFile(), 0)
	_, err := b.reopen()
	t.Logf("first start: %v", err)
	e, err := b.reopen()
	if err != nil {
		t.Fatal(err)
	}
	b.Engine = e
	b.sync()
	a.sync()
	a.want("f", "ann\n")
}

// 7: leftover git ref locks
func TestAttackRefLocks(t *testing.T) {
	for _, l := range []string{"refs/heads/jam.lock", "refs/jam/remote/jam.lock", "index.lock", "packed-refs.lock", "jam/index.lock", "HEAD.lock"} {
		t.Run(l, func(t *testing.T) {
			a, b := duo(t)
			p := filepath.Join(b.R.GitDir, l)
			os.WriteFile(p, nil, 0o644)
			old := time.Now().Add(-time.Hour)
			os.Chtimes(p, old, old)
			b.write("n", "from bob")
			a.write("m", "from ann")
			a.sync()
			t0 := time.Now()
			r := b.try()
			b.try()
			r = b.try()
			a.try()
			t.Logf("%+v %v", r, time.Since(t0))
			st := sh(t, b.R.Root, "git", "status", "--short")
			if r.State != "ok" || a.read("n") != "from bob" || b.read("m") != "from ann" || st != "" {
				t.Fatalf("not recovered: %+v; a.n=%q b.m=%q status=%q", r, a.read("n"), b.read("m"), st)
			}
		})
	}
}

// 8: truncated objects/refs, as after a power failure
func TestAttackEmptyObjects(t *testing.T) {
	for _, k := range []string{"HEAD", "HEAD^{tree}", "HEAD:f", "ref"} {
		t.Run(k, func(t *testing.T) {
			a, b := duo(t)
			b.write("f", "content f\n")
			b.sync() // pushed: the server has everything
			a.sync()
			if k == "ref" {
				os.Truncate(filepath.Join(b.R.GitDir, "refs/heads/jam"), 0)
			} else {
				id := b.R.Rev(k)
				p := filepath.Join(b.R.GitDir, "objects", id[:2], id[2:])
				os.Chmod(p, 0o644)
				if err := os.Truncate(p, 0); err != nil {
					t.Fatal(err)
				}
			}
			e, err := b.reopen()
			if err != nil {
				t.Fatal(err)
			}
			b.Engine = e
			b.write("g", "after crash")
			a.write("h", "more")
			a.write("f", "content f\nmore\n")
			a.sync()
			var r Result
			for i := 0; i < 3; i++ {
				r = b.try()
			}
			a.try()
			t.Logf("%+v", r)
			if r.State != "ok" || a.read("g") != "after crash" || b.read("h") != "more" {
				t.Fatalf("not recovered: %+v a.g=%q b.h=%q", r, a.read("g"), b.read("h"))
			}
		})
	}
}

// 9: --allow-deletes given when nothing is missing any more stays armed
func TestAttackAllowDeletesStaysArmed(t *testing.T) {
	a, b := duo(t)
	for i := 0; i < 20; i++ {
		a.write(fmt.Sprintf("d/%d", i), "x")
	}
	a.settle(b)
	b.rm("d")
	b.try()
	b.RestoreDeleted()
	b.Resume(true, false)
	b.sync()
	b.sync()
	b.rm("d")
	r := b.try()
	if r.State != "paused" {
		t.Fatalf("second mass delete was not stopped: %+v", r)
	}
}

// 9b: a small project
func TestAttackSmallProjectWipe(t *testing.T) {
	a, b := duo(t)
	for i := 0; i < 8; i++ {
		a.write(fmt.Sprintf("d/%d", i), "x")
	}
	a.settle(b)
	b.rm("d")
	b.rm("seed.txt")
	r := b.try()
	if r.State != "paused" {
		t.Fatalf("a wiped folder of 9 files was shared: %+v", r)
	}
}

const base3 = `[gd_scene load_steps=2 format=3 uid="uid://a"]

[ext_resource type="Script" path="res://m.gd" id="1"]

[node name="Root" type="Node2D"]

[node name="Child" type="Node2D" parent="."]
position = Vector2(1, 1)

[node name="Mid" type="Node2D" parent="."]

[node name="Group" type="Node2D" parent="."]
`

// 10: reparenting plus any edit by the other side
func TestAttackSceneReparent(t *testing.T) {
	a, b := duo(t)
	a.write("s.tscn", base3)
	a.settle(b)
	a.write("s.tscn", strings.Replace(base3, "[node name=\"Child\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 1)\n\n", "", 1)+
		"\n[node name=\"Child\" type=\"Node2D\" parent=\"Group\"]\nposition = Vector2(1, 1)\n")
	b.write("s.tscn", strings.Replace(base3, `[node name="Mid" type="Node2D" parent="."]`, "[node name=\"Mid\" type=\"Node2D\" parent=\".\"]\nvisible = false", 1))
	b.sync()
	a.sync()
	b.sync()
	t.Logf("conflicts a=%d\n%s", len(a.Snapshot().Conflicts), b.read("s.tscn"))
}
func TestAttackSceneReparentIDs(t *testing.T) {
	bs := `[gd_scene format=3 uid="uid://a"]

[node name="Root" type="Node2D" unique_id=1]

[node name="Child" type="Node2D" parent="." unique_id=2]
position = Vector2(1, 1)

[node name="Mid" type="Node2D" parent="." unique_id=3]

[node name="Group" type="Node2D" parent="." unique_id=4]
`
	a, b := duo(t)
	a.write("s.tscn", bs)
	a.settle(b)
	a.write("s.tscn", strings.Replace(bs, "[node name=\"Child\" type=\"Node2D\" parent=\".\" unique_id=2]\nposition = Vector2(1, 1)\n\n", "", 1)+
		"\n[node name=\"Child\" type=\"Node2D\" parent=\"Group\" unique_id=2]\nposition = Vector2(1, 1)\n")
	b.write("s.tscn", strings.Replace(bs, `parent="." unique_id=3]`, "parent=\".\" unique_id=3]\nvisible = false", 1))
	b.sync()
	a.sync()
	b.sync()
	g := b.read("s.tscn")
	t.Logf("conflicts a=%d\n%s", len(a.Snapshot().Conflicts), g)
	if i, j := strings.Index(g, `name="Child"`), strings.Index(g, `name="Group"`); i < j {
		t.Fatal("child is written before its new parent")
	}
}

// 11: one side only changes the order of nodes
func TestAttackSceneReorder(t *testing.T) {
	a, b := duo(t)
	a.write("s.tscn", base3)
	a.settle(b)
	a.write("s.tscn", strings.Replace(base3, "[node name=\"Child\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 1)\n\n", "", 1)+
		"\n[node name=\"Child\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 1)\n")
	b.write("s.tscn", strings.Replace(base3, `[node name="Mid" type="Node2D" parent="."]`, "[node name=\"Mid\" type=\"Node2D\" parent=\".\"]\nvisible = false", 1))
	b.sync()
	a.sync()
	b.sync()
	g := a.read("s.tscn")
	if strings.Index(g, `name="Child"`) < strings.Index(g, `name="Group"`) && len(a.Snapshot().Conflicts) == 0 {
		t.Fatalf("ann's new order vanished without a conflict")
	}
}

// 11b: rename of a parent + new child, in a scene that has any instance
func TestAttackSceneLostParentWithInstance(t *testing.T) {
	bs := strings.Replace(base3, `[node name="Mid" type="Node2D" parent="."]`, `[node name="Mid" parent="." instance=ExtResource("1")]`, 1)
	a, b := duo(t)
	a.write("s.tscn", bs)
	a.settle(b)
	a.write("s.tscn", strings.Replace(bs, `name="Group"`, `name="Enemies"`, 1))
	b.write("s.tscn", bs+"\n[node name=\"Orc\" type=\"Node2D\" parent=\"Group\"]\n")
	b.sync()
	a.sync()
	b.sync()
	g := a.read("s.tscn")
	if strings.Contains(g, `parent="Group"`) && !strings.Contains(g, `name="Group"`) && len(a.Snapshot().Conflicts) == 0 {
		t.Fatalf("Orc has no parent, and no conflict was reported\n%s", g)
	}
}

// 11c: comments below the first section
func TestAttackSceneComments(t *testing.T) {
	bs := "[a]\n\n; keep me\nx=1\ny=2\n\n[b]\n\nz=1\n"
	a, b := duo(t)
	a.write("project.godot", bs)
	a.settle(b)
	a.write("project.godot", strings.Replace(bs, "x=1", "x=5", 1))
	b.write("project.godot", strings.Replace(bs, "z=1", "z=5", 1))
	b.sync()
	a.sync()
	if !strings.Contains(a.read("project.godot"), "keep me") {
		t.Fatal("comment lost")
	}
}

// 12: both change different settings of one .import file
func TestAttackImportSettings(t *testing.T) {
	bs := "[remap]\nimporter=\"wav\"\n\n[params]\nloop=false\na=1\nb=1\nc=1\nd=1\nrate=1\n"
	a, b := duo(t)
	a.write("s.wav.import", bs)
	a.settle(b)
	a.write("s.wav.import", strings.Replace(bs, "loop=false", "loop=true", 1))
	b.write("s.wav.import", strings.Replace(bs, "rate=1", "rate=2", 1))
	b.sync()
	a.sync()
	g := a.read("s.wav.import")
	if !strings.Contains(g, "loop=true") && len(a.Snapshot().Conflicts) == 0 {
		t.Fatalf("ann's loop=true vanished silently")
	}
}

// 13: leftover of jam's own atomic write
func TestAttackTempLeftover(t *testing.T) {
	a, b := duo(t)
	b.write(".player.gd.jam-12345", "half a fi")
	b.sync()
	a.sync()
	if a.read(".player.gd.jam-12345") != "<none>" {
		t.Fatal("jam's temp file is shared with everybody")
	}
}

// 14: .godot is not scanned but is committed when nothing ignores it
func TestAttackDotGodot(t *testing.T) {
	a, b := duo(t)
	a.write("sub/.godot/cache.bin", "x")
	a.write("y", "y")
	a.sync()
	b.sync()
	if b.read("sub/.godot/cache.bin") != "<none>" {
		t.Fatal(".godot cache is shared")
	}
}

// 15: names that JSON cannot hold
func TestAttackLatin1NameHeld(t *testing.T) {
	a, b := duo(t)
	n := "caf\xe9.txt"
	if os.WriteFile(b.at(n), nil, 0o644) != nil {
		t.Skip("this disk only takes names that are valid text")
	}
	b.rm(n)
	a.write(n, "1\n")
	a.settle(b)
	a.write(n, "ann\n")
	b.write(n, "bob\n")
	a.sync()
	b.sync()
	b.only()
	b.Engine, _ = b.reopen()
	b.sync()
	a.sync()
	a.want(n, "ann\n")
}

// 16: odd names all the way round
func TestAttackOddNames(t *testing.T) {
	a, b := duo(t)
	ns := []string{"new\nline.txt", " lead", "trail ", "tab\tx", "q\"uote", "back\\slash", ":(glob)*.x", "*star", "[b]", "-dash", "~t", "a~HEAD", "é-nfc", "e\u0301-nfd", "日本/語.txt", "!bang", "#hash", "émpty/ü"}
	for _, n := range ns {
		a.write(n, "1\n2\n3\n")
	}
	a.write("empty", "")
	a.settle(b)
	for _, n := range ns {
		b.want(n, "1\n2\n3\n")
	}
	b.want("empty", "")
	for _, n := range ns {
		a.write(n, "A\n2\n3\n")
		b.write(n, "B\n2\n3\n")
	}
	a.sync()
	b.sync()
	if g := len(b.Snapshot().Conflicts); g != len(ns) {
		t.Fatalf("%d conflicts, want %d", g, len(ns))
	}
	for _, n := range ns {
		b.write(n, "AB\n2\n3\n")
		if _, _, err := b.Resolve(n, "", false); err != nil {
			t.Fatal(n, err)
		}
	}
	b.sync()
	a.sync()
	for _, n := range ns {
		a.want(n, "AB\n2\n3\n")
		b.want(n, "AB\n2\n3\n")
	}
	for _, n := range ns {
		b.rm(n)
	}
	b.allowDeletes = true
	b.sync()
	a.sync()
	for _, n := range ns {
		a.want(n, "<none>")
	}
}

// 17: CRLF and attributes arriving mid-way must not ping-pong
func TestAttackCRLF(t *testing.T) {
	a, b := duo(t)
	a.write("w.txt", "1\r\n2\r\n3\r\n4\r\n5\r\n")
	a.write("w.tscn", strings.ReplaceAll(base3, "\n", "\r\n"))
	a.settle(b)
	b.write(".gitattributes", "* text=auto eol=lf\n")
	b.sync()
	a.sync()
	a.write("w.txt", "1x\r\n2\r\n3\r\n4\r\n5\r\n")
	b.write("w.txt", "1\n2\n3\n4\n5y\n")
	for i := 0; i < 6; i++ {
		a.sync()
		b.sync()
	}
	h := a.R.Rev("HEAD")
	for i := 0; i < 4; i++ {
		a.sync()
		b.sync()
	}
	t.Logf("a=%q b=%q conf %d %d", a.read("w.txt"), b.read("w.txt"), len(a.Snapshot().Conflicts), len(b.Snapshot().Conflicts))
	if a.R.Rev("HEAD") != h {
		t.Fatal("commits go on for ever")
	}
}

// 17b: eol=crlf tree-wide
func TestAttackCRLFCheckout(t *testing.T) {
	a, b := duo(t)
	a.write(".gitattributes", "*.txt text eol=crlf\n")
	a.write("w.txt", "1\r\n2\r\n3\r\n4\r\n5\r\n")
	a.settle(b)
	a.write("w.txt", "1a\r\n2\r\n3\r\n4\r\n5\r\n")
	b.write("w.txt", "1\r\n2\r\n3\r\n4\r\n5b\r\n")
	a.sync()
	b.sync()
	a.sync()
	a.want("w.txt", "1a\r\n2\r\n3\r\n4\r\n5b\r\n")
	b.want("w.txt", "1a\r\n2\r\n3\r\n4\r\n5b\r\n")
}

// 18: conflict on a file, then deleted by the other side / by us
func TestAttackConflictThenDeleted(t *testing.T) {
	a, b := duo(t)
	a.write("f", "1\n")
	a.settle(b)
	a.write("f", "ann\n")
	b.write("f", "bob\n")
	a.sync()
	b.sync()
	a.rm("f")
	a.sync()
	b.sync()
	b.want("f", "bob\n")
	b.write("f", "both\n")
	_, _, err := b.Resolve("f", "", false)
	t.Log("resolve:", err)
	if err != nil {
		_, _, err = b.Resolve("f", "ours", false)
		t.Log("ours:", err)
	}
	b.sync()
	a.sync()
	t.Logf("a=%q b=%q", a.read("f"), b.read("f"))
	if a.read("f") != b.read("f") || a.read("f") != "both\n" {
		t.Fatalf("resolution lost")
	}
	// us
	a.write("f", "ann2\n")
	b.write("f", "bob2\n")
	a.sync()
	b.sync()
	b.rm("f")
	if _, _, err := b.Resolve("f", "", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	a.sync()
	a.want("f", "<none>")
}

// 19: three people on one file
func TestAttackThree(t *testing.T) {
	r := newRemote(t)
	a := newBox(t, r, "ann")
	a.write("f", "0\n")
	a.sync()
	b := newBox(t, r, "bob")
	b.sync()
	c := newBox(t, r, "cat")
	c.sync()
	a.write("f", "a\n")
	b.write("f", "b\n")
	c.write("f", "c\n")
	a.sync()
	b.sync()
	c.sync()
	b.write("f", "a\nb\n")
	if _, _, e := b.Resolve("f", "", false); e != nil {
		t.Fatal(e)
	}
	b.sync()
	c.sync()
	c.write("f", "a\nc\n")
	_, _, e := c.Resolve("f", "", false)
	t.Log(e)
	if e != nil {
		c.write("f", "a\nb\nc\n")
		if _, _, e := c.Resolve("f", "", false); e != nil {
			t.Fatal(e)
		}
	}
	c.sync()
	a.sync()
	b.sync()
	a.want("f", c.read("f"))
	b.want("f", c.read("f"))
	if !strings.Contains(a.read("f"), "b") {
		t.Fatal("b lost: ", a.read("f"))
	}
}

// 20: user git operations
func TestAttackUserGit(t *testing.T) {
	a, b := duo(t)
	a.write("f", "1\n2\n3\n")
	a.settle(b)
	b.write("f", "1\n2\n3b\n")
	sh(t, b.R.Root, "git", "stash", "-q")
	b.sync()
	a.write("f", "1a\n2\n3\n")
	a.sync()
	b.sync()
	sh(t, b.R.Root, "git", "stash", "pop", "-q")
	b.sync()
	a.sync()
	a.want("f", "1a\n2\n3b\n")
	sh(t, b.R.Root, "git", "reset", "-q", "--hard", "HEAD~1")
	b.sync()
	a.sync()
	a.want("f", "1a\n2\n3b\n")
	b.want("f", "1a\n2\n3b\n")
	b.write("g", "g")
	b.sync()
	sh(t, b.R.Root, "git", "commit", "-q", "--amend", "-m", "amended")
	b.sync()
	a.sync()
	b.sync()
	a.want("g", "g")
	sh(t, b.R.Root, "git", "checkout", "-q", "-b", "feature")
	b.write("h", "h")
	sh(t, b.R.Root, "git", "add", "-A")
	sh(t, b.R.Root, "git", "commit", "-qm", "h")
	if r := b.try(); r.State != "paused" {
		t.Fatal(r)
	}
	sh(t, b.R.Root, "git", "checkout", "-q", "jam")
	sh(t, b.R.Root, "git", "merge", "-q", "--no-ff", "-m", "m", "feature")
	b.sync()
	a.sync()
	a.want("h", "h")
	a.noConflicts()
	b.noConflicts()
}

// 21: file changed type, exec bit
func TestAttackTypes(t *testing.T) {
	a, b := duo(t)
	a.write("f", "1\n")
	a.write("d/x", "x")
	a.settle(b)
	a.rm("f")
	a.write("f/in", "in")
	a.settle(b)
	b.want("f/in", "in")
	b.rm("f")
	b.write("f", "file again")
	b.settle(a)
	a.want("f", "file again")
	a.rm("f")
	os.Symlink("seed.txt", filepath.Join(a.R.Root, "f"))
	a.settle(b)
	b.want("f", "seed\n")
	a.rm("d")
	os.Symlink(".", filepath.Join(a.R.Root, "d"))
	a.settle(b)
	b.want("d/seed.txt", "seed\n")
	b.rm("d")
	b.write("d/x", "real")
	b.settle(a)
	a.want("d/x", "real")
	os.Chmod(filepath.Join(a.R.Root, "seed.txt"), 0o755)
	b.write("seed.txt", "seed\nmore\n")
	a.settle(b)
	b.settle(a)
	fi, _ := os.Stat(filepath.Join(b.R.Root, "seed.txt"))
	if fi.Mode()&0o111 == 0 || a.read("seed.txt") != "seed\nmore\n" {
		t.Fatal("exec bit or edit lost")
	}
	os.Symlink("dangling", filepath.Join(a.R.Root, "l"))
	os.Symlink("other", filepath.Join(b.R.Root, "l"))
	a.sync()
	b.sync()
	b.only()
	b.rm("seed.txt")
	b.rm("F")
	a.noConflicts()
}

// 22: case-only rename
func TestAttackCaseRename(t *testing.T) {
	a, b := duo(t)
	a.write("Dir/Player.gd", "p\n")
	a.settle(b)
	os.Rename(filepath.Join(a.R.Root, "Dir/Player.gd"), filepath.Join(a.R.Root, "Dir/player.gd"))
	a.settle(b)
	b.want("Dir/player.gd", "p\n")
	b.want("Dir/Player.gd", "<none>")
	os.Rename(filepath.Join(a.R.Root, "Dir"), filepath.Join(a.R.Root, "dir"))
	a.settle(b)
	b.want("dir/player.gd", "p\n")
	b.want("Dir/player.gd", "<none>")
	if !b.real("dir/player.gd") {
		t.Fatal("the new spelling did not arrive")
	}
	for i := 0; i < 8; i++ {
		b.write(fmt.Sprintf("Levels/l%d.gd", i), fmt.Sprint(i))
	}
	b.settle(a)
	os.Rename(filepath.Join(b.R.Root, "Levels"), filepath.Join(b.R.Root, "levels"))
	b.write("levels/l3.gd", "changed too")
	b.settle(a)
	if !a.real("levels/l3.gd") || !a.real("levels/l7.gd") || a.read("levels/l3.gd") != "changed too" {
		t.Fatal("renamed folder", a.h.warns, b.h.warns)
	}
	if s := sh(t, a.R.Root, "git", "ls-tree", "-r", "--name-only", "HEAD"); strings.Contains(s, "Levels") || strings.Contains(s, "Dir") {
		t.Fatal("old names are still shared:", s)
	}
}

// 22b: a rename while the other edits, differing only in case
func TestAttackCaseTwoWays(t *testing.T) {
	a, b := duo(t)
	a.write("p.gd", "1\n2\n3\n4\n5\n6\n")
	a.settle(b)
	os.Rename(filepath.Join(a.R.Root, "p.gd"), filepath.Join(a.R.Root, "Pl.gd"))
	os.Rename(filepath.Join(b.R.Root, "p.gd"), filepath.Join(b.R.Root, "PL.gd"))
	a.sync()
	r := b.try()
	a.try()
	t.Logf("%+v a=%q/%q b=%q/%q warns %v", r, a.read("Pl.gd"), a.read("PL.gd"), b.read("Pl.gd"), b.read("PL.gd"), b.h.warns)
}

// 23: .gitignore changes mid-way
func TestAttackIgnoreMidway(t *testing.T) {
	a, b := duo(t)
	a.write("log/x.log", "1")
	a.settle(b)
	a.write(".gitignore", "*.log\n")
	a.settle(b)
	b.write("log/x.log", "2")
	b.settle(a) // still tracked
	a.want("log/x.log", "2")
	sh(t, a.R.Root, "git", "rm", "-q", "--cached", "log/x.log")
	r := a.try()
	r2 := b.try()
	t.Logf("%+v %+v; a=%q b=%q", r, r2, a.read("log/x.log"), b.read("log/x.log"))
	a.write("log/y.log", "ay")
	b.write("log/y.log", "by")
	a.write(".gitignore", "\n")
	a.sync()
	b.sync()
	t.Logf("b conflicts %d y=%q", len(b.Snapshot().Conflicts), b.read("log/y.log"))
	if len(b.Snapshot().Conflicts) != 1 {
		t.Fatal("expected a conflict on y.log")
	}
}

// 24: LFS attributes outside the top .gitattributes
func TestAttackLFSNestedAttributes(t *testing.T) {
	for _, where := range []string{".gitattributes", "assets/.gitattributes"} {
		t.Run(strings.ReplaceAll(where, "/", "_"), func(t *testing.T) {
			needLFS(t)
			r := newRemote(t)
			a := newBox(t, r, "ann")
			sh(t, a.R.Root, "git", "lfs", "install", "--local")
			a.write(where, "*.bin filter=lfs diff=lfs merge=lfs -text\n")
			a.write("assets/x.bin", "BINARY CONTENT")
			res := a.try()
			t.Logf("ann %+v", res)
			b := newBox(t, r, "bob")
			sh(t, b.R.Root, "git", "lfs", "install", "--local")
			res = b.try()
			t.Logf("bob %+v", res)
			b.want("assets/x.bin", "BINARY CONTENT")
			a.write("assets/x.bin", "BINARY CONTENT A")
			b.write("assets/x.bin", "BINARY CONTENT B")
			a.sync()
			b.sync()
			if _, _, err := b.Resolve("assets/x.bin", "theirs", false); err != nil {
				t.Fatal(err)
			}
			b.sync()
			b.want("assets/x.bin", "BINARY CONTENT A")
		})
	}
}

// 25: remote refuses / rewrites
func TestAttackRemoteRefuses(t *testing.T) {
	a, b := duo(t)
	url := strings.TrimSpace(sh(t, a.R.Root, "git", "config", "remote.origin.url"))
	hook := filepath.Join(url, "hooks", "pre-receive")
	os.MkdirAll(filepath.Dir(hook), 0o755)
	os.WriteFile(hook, []byte("#!/bin/sh\necho protected branch\nexit 1\n"), 0o755)
	a.write("x", "x")
	r := a.try()
	t.Logf("%+v", r)
	os.Remove(hook)
	a.sync()
	b.sync()
	b.want("x", "x")
	os.Rename(url, url+".gone")
	a.write("x", "x2")
	r = a.try()
	t.Logf("%+v", r)
	os.Rename(url+".gone", url)
	a.sync()
	b.sync()
	b.want("x", "x2")
}

// 26: a tree entry that is a submodule, changed on both sides
func TestAttackSubmodule(t *testing.T) {
	a, b := duo(t)
	set := func(x *box, id string) {
		sh(t, x.R.Root, "git", "update-index", "--add", "--cacheinfo", "160000,"+id+",lib")
		sh(t, x.R.Root, "git", "commit", "-qm", "sub")
	}
	mk := func(x *box) string {
		d := filepath.Join(x.R.Root, "lib")
		os.MkdirAll(d, 0o755)
		sh(t, d, "git", "init", "-q")
		sh(t, d, "git", "commit", "-q", "--allow-empty", "-m", fmt.Sprint(time.Now().UnixNano()))
		return strings.TrimSpace(sh(t, d, "git", "rev-parse", "HEAD"))
	}
	set(a, mk(a))
	a.sync()
	b.sync()
	a.sync()
	h := func(x *box) string { o, _ := x.R.Run("ls-tree", "HEAD", "lib"); return o }
	t.Logf("a %q b %q", h(a), h(b))
	if h(a) == "" {
		t.Fatal("submodule vanished")
	}
	set(a, mk(a))
	set(b, mk(b))
	a.try()
	r := b.try()
	a.try()
	t.Logf("%+v a %q b %q conf %d", r, h(a), h(b), len(b.Snapshot().Conflicts))
	if h(a) == "" {
		t.Fatal("submodule entry was deleted for everyone after a both-sides change")
	}
}

// 27: Git LFS object cannot be downloaded: the old file must stay, nothing may be shared as deleted
func TestAttackLFSDownloadFails(t *testing.T) {
	needLFS(t)
	r := newRemote(t)
	a, b := newBox(t, r, "ann"), newBox(t, r, "bob")
	sh(t, a.R.Root, "git", "lfs", "install", "--local")
	sh(t, b.R.Root, "git", "lfs", "install", "--local")
	a.write(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	a.write("x.bin", "OLD")
	a.write("n.txt", "1")
	a.sync()
	b.sync()
	b.want("x.bin", "OLD")
	a.write("x.bin", "NEW")
	a.write("n.txt", "2")
	a.write("z.txt", "z")
	a.sync()
	os.Rename(filepath.Join(r, "lfs", "objects"), filepath.Join(r, "lfs", "gone"))
	x := b.try()
	t.Logf("1: %s %s", x.State, firstLine(x.Text))
	x = b.try()
	t.Logf("2: %s %s", x.State, firstLine(x.Text))
	t.Logf("bob: x=%q n=%q z=%q conflicts=%v", b.read("x.bin"), b.read("n.txt"), b.read("z.txt"), b.Snapshot().Conflicts)
	os.RemoveAll(filepath.Join(r, "lfs", "objects"))
	os.Rename(filepath.Join(r, "lfs", "gone"), filepath.Join(r, "lfs", "objects"))
	x = b.try()
	t.Logf("server back: %s %s", x.State, firstLine(x.Text))
	a.try()
	t.Logf("bob: x=%q conflicts=%d; log %s", b.read("x.bin"), len(b.Snapshot().Conflicts), sh(t, b.R.Root, "git", "log", "--format=%an %s", "--name-status", "-4"))
	a.want("x.bin", "NEW")
	b.want("x.bin", "NEW")
	b.noConflicts()
}

// 28: neighbouring settings in one .import file
func TestAttackImportNeighbours(t *testing.T) {
	bs := "[params]\n\nloop=false\nrate=1\n"
	a, b := duo(t)
	a.write("s.wav.import", bs)
	a.settle(b)
	a.write("s.wav.import", strings.Replace(bs, "loop=false", "loop=true", 1))
	b.write("s.wav.import", strings.Replace(bs, "rate=1", "rate=2", 1))
	b.sync()
	a.sync()
	if !strings.Contains(a.read("s.wav.import"), "loop=true") && len(a.Snapshot().Conflicts) == 0 && len(a.h.warns) == 0 {
		t.Fatalf("ann's loop=true vanished without any notice: %q", a.read("s.wav.import"))
	}
}

func needLFS(t *testing.T) {
	if exec.Command("git", "lfs", "version").Run() != nil {
		t.Skip("needs git-lfs")
	}
}
