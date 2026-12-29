package engine

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"jam/internal/gitx"
)

type fakeHost struct {
	open    bool
	writer  map[string]Writer
	acked   map[string]int64
	wrote   map[string]int64
	agent   map[string]bool
	t       *testing.T
	name    string
	unsaved map[string]bool
	in      []Incoming
	conf    []*Conflict
	warns   []string
	n       int
}

func (h *fakeHost) WhoTouched([]string) ([]string, string) {
	return []string{h.name + "-1"}, "testing " + h.name
}
func (h *fakeHost) Unsaved() map[string]bool     { return h.unsaved }
func (h *fakeHost) Incoming(in []Incoming)       { h.in = append(h.in, in...) }
func (h *fakeHost) Conflict(c *Conflict, r bool) { h.conf = append(h.conf, c) }
func (h *fakeHost) Warn(code, text string)       { h.warns = append(h.warns, code+": "+text) }
func (h *fakeHost) Wrote(p string, g int64) {
	if h.wrote == nil {
		h.wrote = map[string]int64{}
	}
	h.wrote[p] = g
}
func (h *fakeHost) EditorOpen() bool                       { return h.open }
func (h *fakeHost) EditorHolds(p string, g, at int64) bool { return h.open && h.acked[p] < g }
func (h *fakeHost) AgentWrote(p string) bool               { return h.agent[p] }
func (h *fakeHost) NewConflictID() string                  { h.n++; return fmt.Sprintf("c%d-%s", h.n, h.name) }

type box struct {
	*Engine
	t *testing.T
	h *fakeHost
}

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command(args[0], args[1:]...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@x", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@x")
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, b)
	}
	return string(b)
}

func newRemote(t *testing.T) string {
	d := filepath.Join(t.TempDir(), "remote.git")
	sh(t, "", "git", "init", "-q", "--bare", "-b", "main", d)
	return d
}

func newBox(t *testing.T, remote, name string) *box {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	d := filepath.Join(t.TempDir(), name+" proj ü") // spaces and umlauts on purpose
	sh(t, "", "git", "clone", "-q", remote, d)
	sh(t, d, "git", "symbolic-ref", "HEAD", "refs/heads/jam")
	r, err := gitx.Open(d)
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{t: t, name: name, unsaved: map[string]bool{}}
	e, err := New(r, Config{Branch: "jam", Remote: "origin", Human: name, PeerID: name}, h)
	if err != nil {
		t.Fatal(err)
	}
	return &box{e, t, h}
}

func (b *box) write(p, s string) {
	b.t.Helper()
	f := filepath.Join(b.R.Root, p)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(s), 0o644); err != nil {
		b.t.Fatal(err)
	}
}
func (b *box) rm(p string) { os.RemoveAll(filepath.Join(b.R.Root, p)) }
func (b *box) read(p string) string {
	c, err := os.ReadFile(filepath.Join(b.R.Root, p))
	if err != nil {
		return "<none>"
	}
	return string(c)
}
func (b *box) sync() Result {
	b.t.Helper()
	r := b.Engine.Sync(true)
	if r.State != "ok" {
		b.t.Fatalf("%s: sync %s: %s", b.h.name, r.State, r.Text)
	}
	return r
}

// real says how a file is spelled on disk; a Mac also opens it by other names.
func (b *box) real(p string) bool {
	es, _ := os.ReadDir(filepath.Dir(filepath.Join(b.R.Root, p)))
	for _, e := range es {
		if e.Name() == filepath.Base(p) {
			return filepath.Dir(p) == "." || b.real(filepath.Dir(p))
		}
	}
	return false
}
func (b *box) want(p, s string) {
	b.t.Helper()
	if s == "<none>" && b.icase && !b.real(p) {
		return
	}
	if g := b.read(p); g != s {
		b.t.Fatalf("%s: %s is %q, want %q", b.h.name, p, g, s)
	}
}
func (b *box) noConflicts() {
	b.t.Helper()
	for _, c := range b.Snapshot().Conflicts {
		b.t.Fatalf("%s: unexpected conflict on %s: %s", b.h.name, c.Path, c.Why)
	}
}
func (b *box) only() *Conflict {
	b.t.Helper()
	cs := b.Snapshot().Conflicts
	if len(cs) != 1 {
		b.t.Fatalf("%s: %d conflicts, want 1: %v", b.h.name, len(cs), cs)
	}
	for _, c := range cs {
		return c
	}
	return nil
}
func (b *box) files() string {
	var l []string
	filepath.WalkDir(b.R.Root, func(p string, d os.DirEntry, _ error) error {
		rel, _ := filepath.Rel(b.R.Root, p)
		if d.IsDir() && (d.Name() == ".git" || rel == ".jam") {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			l = append(l, rel+"="+b.read(rel))
		}
		return nil
	})
	sort.Strings(l)
	return strings.Join(l, "\n")
}

func pair(t *testing.T, files map[string]string) (*box, *box) {
	r := newRemote(t)
	a, b := newBox(t, r, "tom"), newBox(t, r, "ben")
	for p, s := range files {
		a.write(p, s)
	}
	a.sync()
	b.sync()
	return a, b
}

const lines = "1\n2\n3\n4\n5\n6\n7\n8\n9\n"

func TestBasicBothWays(t *testing.T) {
	a, b := pair(t, map[string]string{"a.gd": lines, "dir/with space/ü.txt": "x"})
	b.want("dir/with space/ü.txt", "x")
	a.write("a.gd", strings.Replace(lines, "1\n", "one\n", 1))
	b.write("a.gd", strings.Replace(lines, "9\n", "nine\n", 1))
	b.write("new.png", "\x00\x01bin")
	a.sync()
	b.sync()
	a.sync()
	w := strings.Replace(strings.Replace(lines, "1\n", "one\n", 1), "9\n", "nine\n", 1)
	a.want("a.gd", w)
	b.want("a.gd", w)
	a.want("new.png", "\x00\x01bin")
	if s := sh(t, a.R.Root, "git", "status", "--porcelain"); s != "" {
		t.Fatalf("git status is not clean: %q", s)
	}
	if len(a.h.in) == 0 || a.h.in[len(a.h.in)-1].By.Agent != "ben-1" || a.h.in[0].By.Intent != "testing ben" {
		t.Fatalf("attribution: %+v", a.h.in)
	}
	for _, i := range b.h.in {
		if i.By.Human == "ben" {
			t.Fatal("told about own change")
		}
	}
}

func TestDeleteRenameModeSymlink(t *testing.T) {
	a, b := pair(t, map[string]string{"keep.txt": "k", "gone/x.txt": "x", "run.sh": "#!/bin/sh\n", "old.gd": lines})
	a.rm("gone")
	os.Chmod(filepath.Join(a.R.Root, "run.sh"), 0o755)
	os.Rename(filepath.Join(a.R.Root, "old.gd"), filepath.Join(a.R.Root, "new.gd"))
	os.Symlink("keep.txt", filepath.Join(a.R.Root, "link"))
	b.write("old.gd", strings.Replace(lines, "5\n", "five\n", 1)) // edit meets rename
	a.sync()
	b.sync()
	a.sync()
	b.noConflicts()
	if exists(filepath.Join(b.R.Root, "gone")) {
		t.Fatal("empty folder left behind")
	}
	for _, x := range []*box{a, b} {
		x.want("new.gd", strings.Replace(lines, "5\n", "five\n", 1))
		x.want("old.gd", "<none>")
		if fi, _ := os.Stat(filepath.Join(x.R.Root, "run.sh")); fi.Mode()&0o100 == 0 {
			t.Fatal("not executable")
		}
		if l, _ := os.Readlink(filepath.Join(x.R.Root, "link")); l != "keep.txt" {
			t.Fatal("link", l)
		}
	}
}

func TestConflictHoldsOneFileOnly(t *testing.T) {
	a, b := pair(t, map[string]string{"p.gd": lines, "other.gd": "o\n"})
	a.write("p.gd", strings.Replace(lines, "5", "A", 1))
	b.write("p.gd", strings.Replace(lines, "5", "B", 1))
	b.write("fine.gd", "fine")
	a.sync()
	b.sync()
	c := b.only()
	if c.Path != "p.gd" || c.OursBy.Agent != "ben-1" || c.TheirsBy.Agent != "tom-1" {
		t.Fatalf("%+v", c)
	}
	b.want("p.gd", strings.Replace(lines, "5", "B", 1)) // still ours, no markers
	m := b.read(".jam/local/conflicts/" + c.ID + "/merged-with-markers.gd")
	if !strings.Contains(m, "<<<<<<< ours") || !strings.Contains(m, ">>>>>>> theirs") {
		t.Fatal(m)
	}
	a.h.in = nil
	a.sync()
	for _, i := range a.h.in {
		if i.Path == "p.gd" {
			t.Fatal("told about a change that did not reach this computer")
		}
	}
	a.want("fine.gd", "fine") // the rest went through
	a.want("p.gd", strings.Replace(lines, "5", "A", 1))
	// Everything else keeps flowing both ways while it is open.
	a.write("other.gd", "o2\n")
	b.write("fine.gd", "finer")
	a.sync()
	b.sync()
	a.sync()
	b.want("other.gd", "o2\n")
	a.want("fine.gd", "finer")
	b.want("p.gd", strings.Replace(lines, "5", "B", 1))

	if _, _, err := b.Resolve(c.ID, "", false); err == nil || !strings.Contains(err.Error(), "still holds exactly your old version") {
		t.Fatal(err)
	}
	b.write("p.gd", m)
	if _, _, err := b.Resolve(c.ID, "", false); err == nil || !strings.Contains(err.Error(), "conflict markers") {
		t.Fatal(err)
	}
	b.write("p.gd", strings.Replace(lines, "5", "AB", 1))
	if _, _, err := b.Resolve("p.gd", "", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	a.sync()
	a.want("p.gd", strings.Replace(lines, "5", "AB", 1))
	b.noConflicts()
	if exists(b.BundleDir(c.ID)) {
		t.Fatal("bundle left")
	}
}

func openConflict(t *testing.T) (*box, *box, *Conflict) {
	a, b := pair(t, map[string]string{"p.gd": lines})
	a.write("p.gd", strings.Replace(lines, "5", "A", 1))
	b.write("p.gd", strings.Replace(lines, "5", "B", 1))
	a.sync()
	b.sync()
	return a, b, b.only()
}

func TestTheyMoveOnWhileWeResolve(t *testing.T) {
	a, b, c := openConflict(t)
	a.write("p.gd", strings.Replace(strings.Replace(lines, "5", "A", 1), "1\n", "top\n", 1)) // elsewhere
	a.sync()
	b.sync()
	b.write("p.gd", strings.Replace(lines, "5", "AB", 1))
	if _, _, err := b.Resolve(c.ID, "", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	a.sync()
	a.want("p.gd", strings.Replace(strings.Replace(lines, "5", "AB", 1), "1\n", "top\n", 1))
}

func TestTheyChangeTheSamePlaceWhileWeResolve(t *testing.T) {
	a, b, c := openConflict(t)
	a.write("p.gd", strings.Replace(lines, "5", "A2", 1))
	a.sync()
	b.sync()
	b.write("p.gd", strings.Replace(lines, "5", "AB", 1))
	if _, _, err := b.Resolve(c.ID, "", false); err == nil {
		t.Fatal("must not overwrite the newer version")
	}
	if c = b.only(); c.Refreshed != 1 {
		t.Fatal(c)
	}
	b.want("p.gd", strings.Replace(lines, "5", "AB", 1))
	b.write("p.gd", strings.Replace(lines, "5", "A2B", 1))
	if _, _, err := b.Resolve(c.ID, "", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	a.sync()
	a.want("p.gd", strings.Replace(lines, "5", "A2B", 1))
}

func TestTakeSides(t *testing.T) {
	a, b, c := openConflict(t)
	if _, _, err := b.Resolve(c.ID, "theirs", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	b.want("p.gd", a.read("p.gd"))
	a, b, c = openConflict(t)
	if _, _, err := b.Resolve(c.ID, "ours", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	a.sync()
	a.want("p.gd", strings.Replace(lines, "5", "B", 1))
}

func TestDeleteVersusEdit(t *testing.T) {
	for _, weDelete := range []bool{true, false} {
		a, b := pair(t, map[string]string{"p.gd": lines})
		ed, del := a, b
		if !weDelete {
			ed, del = b, a
		}
		ed.write("p.gd", "edited\n")
		del.rm("p.gd")
		a.sync()
		b.sync()
		c := b.only()
		if weDelete {
			b.want("p.gd", "<none>")
		} else {
			b.want("p.gd", "edited\n")
		}
		take := "theirs"
		if !weDelete {
			take = "ours"
		}
		if _, _, err := b.Resolve(c.ID, take, false); err != nil {
			t.Fatal(err)
		}
		b.sync()
		a.sync()
		a.want("p.gd", "edited\n")
		b.want("p.gd", "edited\n")
	}
}

func TestBothAddSameFile(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "x"})
	a.write("same.gd", "tom\n")
	b.write("same.gd", "ben\n")
	a.write("hero.png.import", "uid=1\n")
	b.write("hero.png.import", "uid=2\n")
	a.write("a.gd.uid", "uid://aaa\n")
	b.write("a.gd.uid", "uid://bbb\n")
	a.sync()
	b.sync()
	if c := b.only(); c.Path != "same.gd" {
		t.Fatal(c)
	}
	b.want("hero.png.import", "uid=1\n") // Godot's own files settle by themselves
	b.want("a.gd.uid", "uid://aaa\n")
}

func TestBinaryConflict(t *testing.T) {
	a, b := pair(t, map[string]string{"i.png": "\x00one"})
	a.write("i.png", "\x00two")
	b.write("i.png", "\x00three")
	a.sync()
	b.sync()
	c := b.only()
	if !strings.Contains(c.Why, "binary") {
		t.Fatal(c.Why)
	}
	b.want("i.png", "\x00three")
}

func TestFileVersusFolder(t *testing.T) {
	for _, first := range []bool{true, false} {
		a, b := pair(t, map[string]string{"x": "x"})
		f, d := a, b
		if !first {
			f, d = b, a
		}
		f.write("thing", "a file\n")
		d.write("thing/inside.txt", "a folder\n")
		a.sync()
		b.sync()
		a.sync()
		b.sync()
		for _, x := range []*box{a, b} {
			x.want("thing/inside.txt", "a folder\n")
		}
		c := b.only()
		if !c.Structural || c.Path != "thing" {
			t.Fatalf("%+v", c)
		}
		if _, _, err := b.Resolve(c.ID, "", false); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBothRenameTheSameFile(t *testing.T) {
	a, b := pair(t, map[string]string{"old.gd": lines, "x": "x"})
	os.Rename(filepath.Join(a.R.Root, "old.gd"), filepath.Join(a.R.Root, "a.gd"))
	os.Rename(filepath.Join(b.R.Root, "old.gd"), filepath.Join(b.R.Root, "b.gd"))
	a.sync()
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.want("a.gd", lines)
		x.want("b.gd", lines)
	}
}

func TestTheyRenameWhatWeEditInTheSamePlace(t *testing.T) {
	a, b := pair(t, map[string]string{"old.gd": lines, "x": "x"})
	a.rm("old.gd")
	a.write("new.gd", strings.Replace(lines, "5", "A", 1))
	b.write("old.gd", strings.Replace(lines, "5", "B", 1))
	a.sync()
	b.sync()
	c := b.only()
	b.want(c.Path, strings.Replace(lines, "5", "B", 1)) // our edit is still on disk
	a.sync()
	a.want("new.gd", strings.Replace(lines, "5", "A", 1))
}

func TestUnsavedFileIsLeftAloneThenCombined(t *testing.T) {
	sc := "[gd_scene format=3]\n\n[node name=\"L\" type=\"Node2D\"]\n\n[node name=\"P\" type=\"Node2D\" parent=\".\"]\nposition = Vector2(1, 1)\n"
	a, b := pair(t, map[string]string{"l.tscn": sc, "o": "1"})
	b.h.unsaved["l.tscn"] = true
	a.write("l.tscn", sc+"\n[node name=\"Enemy\" type=\"Node2D\" parent=\".\"]\n")
	a.write("o", "2")
	a.sync()
	b.sync()
	b.want("l.tscn", sc)
	b.want("o", "2")
	a.write("l.tscn", sc+"\n[node name=\"Enemy\" type=\"Node2D\" parent=\".\"]\nvisible = false\n") // and again
	a.sync()
	b.sync()
	b.want("l.tscn", sc)
	// Ben saves his old copy with his own change.
	delete(b.h.unsaved, "l.tscn")
	b.write("l.tscn", strings.Replace(sc, "(1, 1)", "(9, 9)", 1))
	b.sync()
	b.noConflicts()
	got := b.read("l.tscn")
	if !strings.Contains(got, "Enemy") || !strings.Contains(got, "(9, 9)") || !strings.Contains(got, "visible = false") {
		t.Fatal(got)
	}
	a.sync()
	a.want("l.tscn", got)
}

func TestUnsavedClosedWithoutSaving(t *testing.T) {
	a, b := pair(t, map[string]string{"l.gd": lines})
	b.h.unsaved["l.gd"] = true
	a.write("l.gd", "new\n")
	a.sync()
	b.sync()
	b.want("l.gd", lines)
	delete(b.h.unsaved, "l.gd")
	b.sync()
	b.want("l.gd", "new\n")
	a.sync()
	a.want("l.gd", "new\n")
}

func TestUnsavedThenRealConflict(t *testing.T) {
	a, b := pair(t, map[string]string{"l.gd": lines})
	b.h.unsaved["l.gd"] = true
	a.write("l.gd", strings.Replace(lines, "5", "A", 1))
	a.sync()
	b.sync()
	delete(b.h.unsaved, "l.gd")
	b.write("l.gd", strings.Replace(lines, "5", "B", 1))
	b.sync()
	c := b.only()
	b.write("l.gd", strings.Replace(lines, "5", "AB", 1))
	if _, _, err := b.Resolve(c.ID, "", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	a.sync()
	a.want("l.gd", strings.Replace(lines, "5", "AB", 1))
}

func TestMassDeleteIsStopped(t *testing.T) {
	fs := map[string]string{}
	for i := 0; i < 20; i++ {
		fs[fmt.Sprintf("d/f%d", i)] = "x"
	}
	a, b := pair(t, fs)
	a.rm("d")
	if r := a.Engine.Sync(true); r.State != "paused" || !strings.Contains(r.Text, "20 of 20") {
		t.Fatalf("%+v", r)
	}
	b.sync()
	b.want("d/f3", "x")
	if err := a.Resume(false, false); err == nil {
		t.Fatal("resume must ask what to do")
	}
	if n, err := a.RestoreDeleted(); n != 20 || err != nil {
		t.Fatal(n, err)
	}
	a.sync()
	a.rm("d")
	a.Engine.Sync(true)
	if err := a.Resume(true, false); err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	b.want("d/f3", "<none>")
}

func TestWrongBranchPausesAndRecovers(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1"})
	sh(t, a.R.Root, "git", "checkout", "-q", "-b", "feature")
	a.write("x", "2")
	if r := a.Engine.Sync(true); r.State != "paused" || !strings.Contains(r.Text, "git checkout jam") {
		t.Fatalf("%+v", r)
	}
	b.sync()
	b.want("x", "1")
	sh(t, a.R.Root, "git", "checkout", "-q", "jam")
	a.sync()
	b.sync()
	b.want("x", "2")
}

func TestUserCommitsByHand(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1"})
	a.write("x", "2")
	sh(t, a.R.Root, "git", "add", "-A")
	sh(t, a.R.Root, "git", "commit", "-qm", "by hand")
	a.sync()
	b.sync()
	b.want("x", "2")
	if b.h.in[len(b.h.in)-1].By.Human != "x" {
		t.Fatalf("%+v", b.h.in)
	}
}

func TestForcePushIsNoticed(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1"})
	first := a.R.Rev("HEAD")
	a.write("x", "2")
	a.sync()
	b.sync()
	sh(t, a.R.Root, "git", "push", "-qf", "origin", first+":refs/heads/jam")
	if r := b.Engine.Sync(true); r.State != "paused" || !strings.Contains(r.Text, "--accept-remote") {
		t.Fatalf("%+v", r)
	}
	if err := b.Resume(false, true); err != nil {
		t.Fatal(err)
	}
	b.sync()
}

func TestRemoteBranchDeletedComesBack(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1"})
	sh(t, a.R.Root, "git", "push", "-q", "origin", ":refs/heads/jam")
	b.write("y", "2")
	b.sync()
	a.sync()
	a.want("y", "2")
}

func TestGuards(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1", ".gitignore": "ign/\n*.log\n"})
	a.C.MaxFile = 1000
	a.write("big.bin", strings.Repeat("z", 2000))
	a.write(".env", "KEY=1")
	a.write("sub/id_rsa", "k")
	a.write("ign/deep/file", "i")
	a.write("a.log", "l")
	a.write("Twin.gd", "1")
	a.sync()
	if !a.icase {
		a.write("twin.gd", "2")
	}
	a.write("nested/f", "n")
	sh(t, filepath.Join(a.R.Root, "nested"), "git", "init", "-q")
	a.write("ok.gd", "ok")
	a.sync()
	b.sync()
	b.want("ok.gd", "ok")
	b.want("Twin.gd", "1")
	for _, p := range []string{"big.bin", ".env", "sub/id_rsa", "ign/deep/file", "a.log", "twin.gd", "nested/f"} {
		b.want(p, "<none>")
	}
	w := strings.Join(a.h.warns, "\n")
	for _, k := range []string{"large: big.bin", "secret: .env", "secret: sub/id_rsa", "case: twin.gd", "nested: nested"} {
		if !strings.Contains(w, k) && !(a.icase && k == "case: twin.gd") {
			t.Fatalf("no warning %q in\n%s", k, w)
		}
	}
	n := len(a.h.warns)
	a.write("ok.gd", "ok2")
	a.sync()
	if len(a.h.warns) != n {
		t.Fatal("warned twice")
	}
	// A shared file that grows too big keeps its last shared version.
	a.write("ok.gd", strings.Repeat("y", 3000))
	a.sync()
	b.sync()
	b.want("ok.gd", "ok2")
}

func TestUnsharedLocalFileMeetsSharedOne(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1"})
	b.write(".env", "BEN=1") // held back as a secret
	b.write(".npmrc", "same")
	a.write(".env", "TOM=1")
	a.write(".npmrc", "same")
	sh(t, a.R.Root, "git", "add", "-f", ".env", ".npmrc")
	sh(t, a.R.Root, "git", "commit", "-qm", "on purpose")
	a.sync()
	b.sync()
	b.want(".env", "BEN=1")
	if c := b.only(); c.Path != ".env" {
		t.Fatal(c)
	}
	a.write("x", "2")
	a.sync()
	b.sync()
	b.want("x", "2")
}

func TestOfflineThenCatchUp(t *testing.T) {
	a, b := pair(t, map[string]string{"x": lines})
	r := a.R.Config("remote.origin.url")
	os.Rename(r, r+".off")
	a.write("x", strings.Replace(lines, "1\n", "a\n", 1))
	if res := a.Engine.Sync(true); res.State != "offline" {
		t.Fatalf("%+v", res)
	}
	a.write("x", strings.Replace(a.read("x"), "2\n", "b\n", 1))
	a.Engine.Sync(true)
	if a.Ahead != 2 {
		t.Fatal("ahead", a.Ahead)
	}
	os.Rename(r+".off", r)
	b.write("x", strings.Replace(lines, "9\n", "z\n", 1))
	b.sync()
	a.sync()
	b.sync()
	a.want("x", b.read("x"))
	if !strings.HasPrefix(a.read("x"), "a\nb\n") || !strings.HasSuffix(a.read("x"), "z\n") {
		t.Fatal(a.read("x"))
	}
}

func TestBothStartFromNothing(t *testing.T) {
	r := newRemote(t)
	a, b := newBox(t, r, "tom"), newBox(t, r, "ben")
	a.write("a", "1")
	b.write("b", "2")
	b.Engine.commit() // before seeing the other one
	a.sync()
	b.sync()
	a.sync()
	a.want("b", "2")
	b.want("a", "1")
}

func TestCrashWhileApplying(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1\n", "y": "1\n"})
	a.write("x", "2\n")
	a.sync()
	// Files are written but the branch did not move yet, and git left a lock.
	b.write("x", "2\n")
	os.WriteFile(b.index()+".lock", nil, 0o644)
	os.WriteFile(b.index(), []byte("garbage"), 0o644)
	os.Remove(b.indexMark())
	b.sync()
	b.noConflicts()
	b.want("x", "2\n")
}

func TestPeerStates(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1"})
	a.SetPeerState([]byte(`{"human":"tom"}`))
	a.sync()
	b.sync()
	refs, news := b.PeerStates(nil)
	if string(news["tom"]) != `{"human":"tom"}` {
		t.Fatal(news)
	}
	if _, news = b.PeerStates(refs); len(news) != 0 {
		t.Fatal("told twice")
	}
	// Presence still gets out while files are paused.
	b.Pause()
	b.SetPeerState([]byte(`{"human":"ben"}`))
	b.Engine.Sync(true)
	a.sync()
	if _, news = a.PeerStates(nil); string(news["ben"]) != `{"human":"ben"}` {
		t.Fatal(news)
	}
	if s := sh(t, a.R.Root, "git", "branch", "-a"); strings.Contains(s, "peers") {
		t.Fatal("presence shows up as a branch", s)
	}
}

func TestRestore(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1\n"})
	b.write("x", "2\n")
	b.sync()
	a.sync()
	v, err := a.History("x", 10)
	if err != nil || len(v) != 2 || v[0].By.Human != "ben" {
		t.Fatalf("%v %+v", err, v)
	}
	if err := a.Restore("x", v[1].Commit); err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	b.want("x", "1\n")
}

// Three computers make random edits at random moments. In the end everyone
// must have the same files, and no line anyone wrote may have vanished.
func TestRandomEditsConverge(t *testing.T) {
	rounds := 4
	if testing.Short() {
		rounds = 1
	}
	for seed := int64(1); seed <= int64(rounds); seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			rem := newRemote(t)
			bs := []*box{newBox(t, rem, "tom"), newBox(t, rem, "ben"), newBox(t, rem, "kim")}
			for f := 0; f < 4; f++ {
				bs[0].write(fmt.Sprintf("f%d.txt", f), strings.Repeat("line\n", 30))
			}
			for _, b := range bs {
				b.sync()
			}
			written := map[string]bool{}
			n := 0
			for step := 0; step < 90; step++ {
				b := bs[rng.Intn(3)]
				switch rng.Intn(5) {
				case 0, 1, 2:
					p := fmt.Sprintf("f%d.txt", rng.Intn(4))
					if b.read(p) == "<none>" {
						continue
					}
					l := strings.SplitAfter(b.read(p), "\n")
					n++
					mark := fmt.Sprintf("%s-%d", b.h.name, n)
					i := rng.Intn(len(l))
					l = append(l[:i], append([]string{mark + "\n"}, l[i:]...)...)
					b.write(p, strings.Join(l, ""))
					written[mark] = true
				case 3:
					n++
					b.write(fmt.Sprintf("n%d.txt", n), "new\n")
				case 4:
					b.sync()
					for id, c := range b.Snapshot().Conflicts { // an agent combining both sides
						d := b.read(".jam/local/conflicts/" + id + "/merged-with-markers.txt")
						var keep []string
						inBase := false
						for _, x := range strings.SplitAfter(d, "\n") {
							switch {
							case strings.HasPrefix(x, "|||||||"):
								inBase = true
							case strings.HasPrefix(x, "======="):
								inBase = false
							case strings.HasPrefix(x, "<<<<<<<"), strings.HasPrefix(x, ">>>>>>>"), inBase:
							default:
								keep = append(keep, x)
							}
						}
						// Anything typed after the conflict began must survive too.
						have := strings.Join(keep, "")
						for _, x := range strings.SplitAfter(b.read(c.Path), "\n") {
							if strings.Contains(x, "-") && !strings.Contains(have, x) {
								keep = append(keep, x)
							}
						}
						b.write(c.Path, strings.Join(keep, ""))
						b.Resolve(id, "", true)
					}
				}
			}
			for i := 0; i < 12; i++ {
				for _, b := range bs {
					b.sync()
					for id := range b.Snapshot().Conflicts {
						c := b.Snapshot().Conflicts[id]
						th := b.read(".jam/local/conflicts/" + id + "/theirs.txt")
						all := th
						for _, x := range strings.SplitAfter(b.read(c.Path), "\n") {
							if strings.Contains(x, "-") && !strings.Contains(all, x) {
								all += x
							}
						}
						b.write(c.Path, all)
						b.Resolve(id, "", true)
					}
				}
			}
			for _, b := range bs[1:] {
				if b.files() != bs[0].files() {
					t.Fatalf("%s and tom differ", b.h.name)
				}
			}
			all := bs[0].files()
			for m := range written {
				if !strings.Contains(all, m+"\n") {
					t.Errorf("lost %s", m)
				}
			}
			if strings.Contains(all, "<<<<") {
				t.Fatal("markers leaked")
			}
		})
	}
}

// Someone keeps typing while syncs run at full speed.
func TestConstantWriting(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "", "z": "0"})
	stop := make(chan bool)
	done := make(chan int)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				done <- n
				return
			default:
			}
			n++
			f, _ := os.OpenFile(filepath.Join(b.R.Root, "x"), os.O_APPEND|os.O_WRONLY, 0)
			fmt.Fprintf(f, "%d\n", n)
			f.Close()
			time.Sleep(3 * time.Millisecond)
		}
	}()
	for i := 0; i < 12; i++ {
		a.write("z", fmt.Sprint(i))
		a.sync()
		b.Engine.Sync(true)
	}
	stop <- true
	n := <-done
	b.sync()
	a.sync()
	b.want("z", "11")
	if g := strings.Count(a.read("x"), "\n"); g != n {
		t.Fatalf("%d of %d lines arrived", g, n)
	}
}

func TestSpeed(t *testing.T) {
	fs := map[string]string{}
	for i := 0; i < 2000; i++ {
		fs[fmt.Sprintf("dir%d/file%d.gd", i%40, i)] = fmt.Sprintf("content %d\n", i)
	}
	a, b := pair(t, fs)
	s := time.Now()
	for i := 0; i < 5; i++ {
		a.write("dir1/file1.gd", fmt.Sprint(i))
		a.sync()
		b.sync()
	}
	t.Logf("one edit, sent and received, 2000 files: %v", time.Since(s)/5)
	s = time.Now()
	for i := 0; i < 5; i++ {
		a.sync()
	}
	t.Logf("nothing to do: %v", time.Since(s)/5)
	s = time.Now()
	for i := 0; i < 50; i++ {
		a.Scan()
	}
	t.Logf("scan: %v", time.Since(s)/50)
}
