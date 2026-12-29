package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"jam/internal/gitx"
)

// nosy runs something at the moment the engine calls Warn, which is between
// reading HEAD and reading the files.
type nosy struct {
	*fakeHost
	f func()
}

func (n *nosy) Warn(code, text string) {
	if n.f != nil {
		n.f()
		n.f = nil
	}
	n.fakeHost.Warn(code, text)
}

// kept collects everything jam put aside on this computer.
func (b *box) kept() string {
	var s strings.Builder
	fs, _ := filepath.Glob(filepath.Join(b.R.Root, ".jam", "local", "kept", "*"))
	for _, f := range fs {
		c, _ := os.ReadFile(f)
		s.Write(c)
	}
	return s.String()
}

// git checkout changes the files first and says so afterwards. What is half
// switched in between is not an edit.
func TestHardenCheckoutHalfWay(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "jam\n", "y": "jam\n", "z": "jam\n"})
	lock := filepath.Join(b.R.GitDir, "index.lock")
	os.WriteFile(lock, nil, 0o644) // git is at work
	b.write("x", "main\n")
	b.write("y", "main\n")
	b.try()
	a.sync()
	a.want("x", "jam\n")
	b.write("x", "jam\n")
	b.write("y", "jam\n")
	b.write("z", "edit\n")
	os.Remove(lock)
	b.sync()
	a.sync()
	a.want("x", "jam\n")
	a.want("z", "edit\n")
	// The clock was set back since: the lock seems to come from the future.
	os.WriteFile(lock, nil, 0o644)
	later := time.Now().Add(5 * time.Hour)
	os.Chtimes(lock, later, later)
	b.try()
	now = func() time.Time { return time.Now().Add(3 * time.Minute) }
	b.write("z", "later\n")
	b.sync()
	now = time.Now
	a.sync()
	a.want("z", "later\n")
	os.Remove(lock)
	// Left behind by a git that was killed: it must not stop the jam for long.
	os.WriteFile(lock, nil, 0o644)
	os.Chtimes(lock, hourAgo(), hourAgo())
	b.write("z", "again\n")
	b.sync()
	a.sync()
	a.want("z", "again\n")
}

func TestHardenCheckoutDuringCommit(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "jam\n", "y": "jam\n"})
	sh(t, b.R.Root, "git", "checkout", "-q", "-b", "other")
	b.write("x", "other\n")
	sh(t, b.R.Root, "git", "commit", "-qam", "other")
	sh(t, b.R.Root, "git", "checkout", "-q", "jam")
	b.H = &nosy{b.h, func() { sh(t, b.R.Root, "git", "checkout", "-q", "other") }}
	b.write(".env", "SECRET=1\n") // makes jam warn at the right moment
	b.try()
	a.sync()
	a.want("x", "jam\n")
	sh(t, b.R.Root, "git", "checkout", "-q", "jam")
	b.sync()
	a.sync()
	a.want("x", "jam\n")
	b.want("x", "jam\n")
}

// git stash pop and git merge --squash leave conflict markers in the files
// without a merge being "in progress".
func TestHardenMarkersOfStashPop(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1\n"})
	b.write("x", "mine\n")
	sh(t, b.R.Root, "git", "stash", "-q")
	a.write("x", "theirs\n")
	a.sync()
	b.sync()
	if _, err := b.R.Run("stash", "pop", "-q"); err == nil || !strings.Contains(b.read("x"), "<<<<<<<") {
		t.Fatal("no conflict to test with", b.read("x"))
	}
	r := b.try()
	a.sync()
	a.want("x", "theirs\n")
	if r.State != "paused" || !strings.Contains(r.Text, "git add") {
		t.Fatal(r)
	}
	b.write("x", "both\n")
	sh(t, b.R.Root, "git", "add", "x")
	b.sync()
	a.sync()
	a.want("x", "both\n")
}

// What was written while jam was paused is in no history yet.
func TestHardenRestoreWhilePaused(t *testing.T) {
	_, b := pair(t, map[string]string{"x": "1\n"})
	v, _ := b.History("x", 1)
	b.Pause()
	b.write("x", "an hour of work\n")
	if err := b.Restore("x", v[0].Commit); err != nil {
		t.Fatal(err)
	}
	b.want("x", "1\n")
	if !strings.Contains(b.kept(), "an hour of work") && !b.everInHistory("an hour of work") {
		t.Fatal("gone for ever")
	}
}

// The versions of a conflict that began in an editor are in no history.
func TestHardenTakeTheirsKeepsMine(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1\n"})
	b.h.unsaved["x"] = true
	a.write("x", "theirs\n")
	a.sync()
	b.sync()
	b.write("x", "saved in the editor\n")
	b.h.unsaved = map[string]bool{}
	b.sync()
	if _, _, err := b.Resolve(b.only().ID, "theirs", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	if !strings.Contains(b.kept(), "saved in the editor") && !b.everInHistory("saved in the editor") {
		t.Fatal("gone for ever")
	}
}

func TestHardenFolderTakesHeldFile(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1\n"})
	a.write("x", "ann\n")
	b.write("x", "bob\n")
	a.sync()
	b.sync()
	b.write("x", "bob, and hours more\n")
	a.rm("x")
	a.write("x/y", "folder\n")
	a.sync()
	b.sync()
	c := b.only()
	if !c.Structural {
		t.Fatal(c)
	}
	_, text, err := b.Resolve(c.ID, "", false)
	if err != nil {
		t.Fatal(err)
	}
	b.sync()
	if !strings.Contains(b.kept(), "hours more") && !b.everInHistory("hours more") {
		t.Fatalf("gone for ever, although jam said %q", text)
	}
}

// Somebody chooses "ours" for what they were shown, not for what came later.
func TestHardenTakeOursAfterNews(t *testing.T) {
	a, b := pair(t, map[string]string{"x": lines, "bin": "\x00base"})
	a.write("x", strings.Replace(lines, "5\n", "ann\n", 1))
	b.write("x", strings.Replace(lines, "5\n", "bob\n", 1))
	a.write("bin", "\x00ann")
	b.write("bin", "\x00bob")
	a.sync()
	b.sync()
	a.write("x", "NEW ON TOP\n"+strings.Replace(lines, "5\n", "ann\n", 1))
	a.write("bin", "\x00ann2")
	a.sync()
	b.sync()
	if _, _, err := b.Resolve("x", "ours", false); err != nil {
		t.Fatal(err)
	}
	b.want("x", "NEW ON TOP\n"+strings.Replace(lines, "5\n", "bob\n", 1))
	_, _, err := b.Resolve("bin", "ours", false)
	if err == nil || !strings.Contains(err.Error(), "again") {
		t.Fatal("a version nobody here has seen was thrown away", err)
	}
	if got := b.read(".jam/local/conflicts/" + b.only().ID + "/theirs"); got != "\x00ann2" {
		t.Fatalf("%q", got)
	}
	if _, _, err := b.Resolve("bin", "ours", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	a.sync()
	a.want("bin", "\x00bob")
	a.want("x", b.read("x"))
}

func (b *box) again(t *testing.T) {
	r, err := gitx.Open(b.R.Root)
	if err != nil {
		t.Fatal(err)
	}
	if b.Engine, err = New(r, b.C, b.h); err != nil {
		t.Fatal(err)
	}
}

func TestHardenShallowAndPartialClones(t *testing.T) {
	for _, how := range []string{"--depth=1", "--filter=blob:none", "deepen later"} {
		t.Run(how, func(t *testing.T) {
			remote := newRemote(t)
			sh(t, remote, "git", "config", "uploadpack.allowFilter", "true")
			a := newBox(t, remote, "ann")
			for _, s := range []string{"1", "2", "3"} {
				a.write("x", lines+s+"\n")
				a.write("only"+s, s)
				a.sync()
			}
			b := newBox(t, remote, "bob")
			d := filepath.Join(t.TempDir(), "clone")
			if how == "deepen later" {
				sh(t, "", "git", "clone", "-q", "-b", "jam", "file://"+remote, d)
			} else {
				sh(t, "", "git", "clone", "-q", how, "-b", "jam", "file://"+remote, d)
			}
			r, err := gitx.Open(d)
			if err != nil {
				t.Fatal(err)
			}
			if b.Engine, err = New(r, b.C, b.h); err != nil {
				t.Fatal(err)
			}
			b.sync()
			if how == "deepen later" {
				a.write("only4", "4")
				a.sync()
				sh(t, d, "git", "fetch", "-q", "--depth=1", "origin", "jam")
			}
			b.write("x", "bob\n"+b.read("x"))
			a.write("x", a.read("x")+"ann\n")
			a.sync()
			b.sync()
			a.sync()
			if a.read("x") != b.read("x") || !strings.Contains(a.read("x"), "ann") || !strings.Contains(a.read("x"), "bob") {
				t.Fatal(a.read("x"), b.read("x"), b.Snapshot())
			}
			b.noConflicts()
		})
	}
}

// main is brought into the jam by hand, twice, while others go on.
func TestHardenMainMergedIn(t *testing.T) {
	a, b := pair(t, map[string]string{"x": lines, "y": "1\n"})
	base := a.R.Rev("HEAD")
	sh(t, a.R.Root, "git", "branch", "main", base)
	for _, n := range []string{"one", "two"} {
		sh(t, a.R.Root, "git", "checkout", "-q", "main")
		a.write("from-main", n)
		a.write("x", n+"\n"+a.read("x"))
		sh(t, a.R.Root, "git", "add", "-A")
		sh(t, a.R.Root, "git", "commit", "-qm", n)
		sh(t, a.R.Root, "git", "checkout", "-q", "jam")
		b.write("x", b.read("x")+"bob "+n+"\n")
		b.sync()
		sh(t, a.R.Root, "git", "merge", "-q", "-m", "main", "main")
		a.sync()
		b.sync()
		a.sync()
	}
	a.want("x", "two\none\n"+lines+"bob one\nbob two\n")
	b.want("x", a.read("x"))
	b.want("from-main", "two")
}

// Everybody has to agree to a rewritten history once, and nobody loses files.
func TestHardenHistoryRewritten(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1\n", "y": "1\n"})
	a.write("x", "2\n")
	a.sync()
	b.sync()
	id := strings.TrimSpace(sh(t, a.R.Root, "git", "commit-tree", "-m", "all in one", "HEAD^{tree}"))
	sh(t, a.R.Root, "git", "push", "-q", "-f", "origin", id+":refs/heads/jam")
	b.write("y", "bob\n")
	for _, x := range []*box{a, b} {
		if r := x.try(); x == a && r.State != "paused" {
			t.Fatal(r)
		}
		x.Resume(false, true)
		x.sync()
	}
	for i := 0; i < 2; i++ {
		a.sync()
		b.sync()
	}
	a.want("y", b.read("y"))
	a.want("x", "2\n")
	if len(b.Snapshot().Conflicts) == 0 {
		a.want("y", "bob\n")
	}
	at := a.R.Rev("HEAD")
	a.sync()
	b.sync()
	if a.R.Rev("HEAD") != at || b.R.Rev("HEAD") != at {
		t.Fatal("no rest")
	}
}

// A long jam makes a small file for every version of everything. They get
// packed, and nothing goes, not even what no commit has.
func TestHardenManyObjectsArePacked(t *testing.T) {
	a, _ := pair(t, map[string]string{"x": "1\n"})
	var ids []string
	in17 := 0
	for i := 0; in17 == 0 || i < 50; i++ {
		id, err := a.R.HashWrite([]byte(fmt.Sprint("loose ", i)))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if strings.HasPrefix(id, "17") {
			in17++
		}
	}
	old := looseMax
	looseMax = 0
	defer func() { looseMax = old }()
	a.tidied = time.Time{}
	busy := a.tidy()
	if busy == nil {
		t.Fatal("nothing was done")
	}
	<-busy
	if out := sh(t, a.R.Root, "git", "count-objects"); !strings.HasPrefix(out, "0 ") {
		t.Fatal(out)
	}
	for _, id := range ids {
		if _, err := a.R.Blob(id); err != nil {
			t.Fatal(err)
		}
	}
	sh(t, a.R.Root, "git", "fsck", "--full", "--strict")
}

// Everybody at once, really at the same time.
func TestHardenAllAtOnce(t *testing.T) {
	remote := newRemote(t)
	var bs []*box
	for _, n := range []string{"ann", "bob", "cat", "dan"} {
		b := newBox(t, remote, n)
		if n == "ann" {
			b.write("x", lines)
		}
		b.sync()
		bs = append(bs, b)
	}
	const rounds = 3
	var wg sync.WaitGroup
	for _, b := range bs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				b.write(fmt.Sprintf("%s/%d", b.h.name, i), "new\n")
				b.SetPeerState([]byte(fmt.Sprintf(`{"n":%d}`, i)))
				if r := b.Engine.Sync(true); r.State == "error" && !strings.Contains(r.Text, "too quickly") {
					t.Errorf("%s: %+v", b.h.name, r)
				}
			}
		}()
	}
	wg.Wait()
	for i := 0; i < 2; i++ {
		for _, b := range bs {
			b.sync()
		}
	}
	for _, b := range bs {
		b.noConflicts()
		if n := len(b.list(false)); n != 1+rounds*len(bs) || b.files() != bs[0].files() {
			t.Errorf("%s has %d files", b.h.name, n)
		}
	}
}

// The editor has not reloaded a file yet that an agent has just combined.
// The same conflict must not begin again, and an old save still be noticed.
func TestHardenResolvedWhileEditorIsBehind(t *testing.T) {
	a, b := pair(t, map[string]string{"x.gd": lines})
	b.h.open, b.h.acked = true, map[string]int64{}
	a.write("x.gd", strings.Replace(lines, "2\n", "ann\n", 1))
	a.sync()
	b.sync() // lands, the editor does not react
	b.h.agent = map[string]bool{"x.gd": true}
	b.write("x.gd", strings.Replace(b.read("x.gd"), "5\n", "bob\n", 1))
	a.write("x.gd", strings.Replace(a.read("x.gd"), "5\n", "ann too\n", 1))
	a.sync()
	b.sync()
	b.write("x.gd", strings.Replace(lines, "5\n", "bob and ann\n", 1)) // drops the first change, too
	if _, _, err := b.Resolve(b.only().ID, "", false); err != nil {
		t.Fatal(err)
	}
	b.sync()
	b.noConflicts()
	a.sync()
	a.want("x.gd", strings.Replace(lines, "5\n", "bob and ann\n", 1))
	b.h.agent = nil
	b.write("x.gd", lines+"typed\n") // the editor saves what it had from the start
	b.sync()
	b.noConflicts()
	b.want("x.gd", strings.Replace(lines, "5\n", "bob and ann\n", 1)+"typed\n")
}

// The same with the real git, made slow, while jam syncs all the time.
func TestHardenSlowGitByHand(t *testing.T) {
	for _, cmd := range []string{"checkout -q other", "reset -q --hard HEAD~1", "merge -q other", "rebase -q other"} {
		t.Run(cmd, func(t *testing.T) {
			fs := map[string]string{".gitattributes": "*.txt filter=slow\n"}
			for i := 0; i < 5; i++ {
				fs[fmt.Sprintf("f%d.txt", i)] = "jam\n"
			}
			a, b := pair(t, fs)
			for i := 0; i < 5; i++ {
				a.write(fmt.Sprintf("f%d.txt", i), "jam 2\n")
			}
			a.sync()
			b.sync()
			sh(t, b.R.Root, "git", "checkout", "-q", "-b", "other")
			for i := 0; i < 5; i++ {
				b.write(fmt.Sprintf("f%d.txt", i), "other\n")
			}
			sh(t, b.R.Root, "git", "commit", "-qam", "other")
			sh(t, b.R.Root, "git", "checkout", "-q", "jam")
			sh(t, b.R.Root, "git", "config", "filter.slow.smudge", "sleep 0.1; cat")
			seen := map[string]bool{} // every state that got shared
			done := make(chan error, 1)
			go func() { _, err := b.R.Run(strings.Fields(cmd)...); done <- err }()
			for over := false; !over; {
				select {
				case err := <-done:
					if over = true; err != nil {
						t.Fatal(err)
					}
				default:
				}
				b.try()
				out, _ := a.R.Run("ls-remote", "origin", "refs/heads/jam")
				seen[strings.Fields(out)[0]] = true
			}
			a.sync()
			for id := range seen {
				first := ""
				for i := 0; i < 5; i++ {
					te, ok := a.R.TreeEntry(id, fmt.Sprintf("f%d.txt", i))
					if !ok || first != "" && te.ID != first {
						t.Fatalf("a mixture was shared in %s", id)
					}
					first = te.ID
					if b := a.readTree(side(te)); b != "jam 2\n" && !strings.HasSuffix(cmd, "-q other") {
						t.Fatalf("%q was shared, which nobody wanted", b)
					} else if strings.HasPrefix(cmd, "checkout") && b != "jam 2\n" {
						t.Fatalf("another branch was shared: %q", b)
					}
				}
			}
		})
	}
}

// Two people move the same file to the same place, and one of them puts a new
// one where it was. Git takes the new one for an edit of the moved one.
func TestHardenMovedTwiceAndReplaced(t *testing.T) {
	for _, edit := range []string{"", "bob's line\n"} {
		a, b := pair(t, map[string]string{"old/f.gd": lines})
		mv := func(x *box, s string) {
			x.rm("old/f.gd")
			x.write("new/f.gd", s)
		}
		mv(a, lines)
		a.write("old/f.gd", "something\nelse\n")
		mv(b, edit+lines)
		a.sync()
		b.sync()
		for _, c := range b.Snapshot().Conflicts { // moved away here, changed there: somebody looks at it
			if _, _, err := b.Resolve(c.ID, map[bool]string{true: "theirs", false: "ours"}[c.Path == "old/f.gd"], false); err != nil {
				t.Fatal(err)
			}
		}
		b.sync()
		a.sync()
		for _, x := range []*box{a, b} {
			x.want("old/f.gd", "something\nelse\n")
			x.want("new/f.gd", edit+lines)
		}
	}
}

// jam dies while it tells git what to leave out. Git then adds everything, a
// held file as well, and the next start must not take that for real.
func TestHardenKilledWhileAdding(t *testing.T) {
	a, b := pair(t, map[string]string{"x": "1\n", "y": "1\n"})
	a.write("x", "ann\n")
	b.write("x", "bob\n")
	a.sync()
	b.sync()
	b.only()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\ncase \" $* \" in *' --pathspec-from-file=- '*) \"$REAL_GIT\" \"$@\" </dev/null; kill -9 $PPID; exit 1;; esac\nexec \"$REAL_GIT\" \"$@\"\n"), 0o755)
	c := exec.Command(os.Args[0], "-test.run=^TestHardenKilledChild$")
	c.Env = append(os.Environ(), "KILLED_IN="+b.R.Root, "REAL_GIT="+real, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := c.CombinedOutput(); err == nil {
		t.Fatalf("was not killed: %s", out)
	}
	b.again(t)
	at := b.R.Rev("HEAD")
	b.write("y", "2\n")
	b.sync()
	if out := sh(t, b.R.Root, "git", "log", "-p", at+"..", "--", "x"); out != "" {
		t.Fatalf("ann's version was taken back for a moment:\n%s", out)
	}
	a.sync()
	a.want("y", "2\n")
	a.want("x", "ann\n")
	b.want("x", "bob\n")
	b.only()
}

func TestHardenKilledChild(t *testing.T) {
	d := os.Getenv("KILLED_IN")
	if d == "" {
		t.Skip("only runs as a helper of TestHardenKilledWhileAdding")
	}
	openBox(t, d, "ben").Engine.Sync(true)
}

func enemy(uid, name, speed, more string) string {
	return "[gd_scene format=3 uid=\"uid://" + uid + "\"]\n\n[node name=\"" + name + "\" type=\"Node2D\"]\nposition = Vector2(1, 1)\nscale = Vector2(2, 2)\nspeed = " + speed + "\n\n[node name=\"Sprite\" type=\"Sprite2D\" parent=\".\"]\n\n[node name=\"Shape\" type=\"CollisionShape2D\" parent=\".\"]\n" + more
}

// Scenes are often alike. If two of them are moved, an edit has to follow the
// right one, whoever moves and whoever edits, and nothing may vanish.
func TestHardenAlikeScenesAreMoved(t *testing.T) {
	node := func(n string) string { return "\n[node name=\"" + n + "\" type=\"Node2D\" parent=\".\"]\n" }
	for _, moverFirst := range []bool{true, false} {
		for _, names := range [][2]string{{"m/bat.tscn", "m/rat.tscn"}, {"m/rat.tscn", "m/bat.tscn"}, {"m/one.tscn", "m/two.tscn"}} {
			a, b := pair(t, map[string]string{"bat.tscn": enemy("aa", "Bat", "1", ""), "rat.tscn": enemy("bb", "Rat", "2", "")})
			mv := func() {
				a.rm("bat.tscn")
				a.rm("rat.tscn")
				a.write(names[0], enemy("aa", "Bat", "1", node("MovedBat")))
				a.write(names[1], enemy("bb", "Rat", "2", node("MovedRat")))
			}
			mv()
			b.write("bat.tscn", enemy("aa", "Bat", "1", node("EditBat")))
			b.write("rat.tscn", enemy("bb", "Rat", "2", node("EditRat")))
			first, then := a, b
			if !moverFirst {
				first, then = b, a
			}
			first.sync()
			then.sync()
			seen := then.files()
			for _, c := range then.Snapshot().Conflicts { // whatever could not be combined is at least there
				seen += then.readTree(c.Ours) + then.readTree(c.Theirs)
			}
			for _, w := range []string{"MovedBat", "MovedRat", "EditBat", "EditRat"} {
				if !strings.Contains(seen, w) {
					t.Errorf("%v %v: %s vanished without a word:\n%s", moverFirst, names, w, seen)
				}
			}
			for p, w := range map[string]string{names[0]: "Rat\"", names[1]: "Bat\""} {
				if strings.Contains(then.read(p), w) {
					t.Errorf("%v %v: %s got what belongs to the other:\n%s", moverFirst, names, p, then.read(p))
				}
			}
		}
	}
}

// One of two alike scenes is moved, the other deleted, and somebody edits the
// deleted one. The edit belongs into neither the moved scene nor nowhere.
func TestHardenAlikeSceneIsDeleted(t *testing.T) {
	node := func(n string) string { return "\n[node name=\"" + n + "\" type=\"Node2D\" parent=\".\"]\n" }
	for _, moverFirst := range []bool{true, false} {
		a, b := pair(t, map[string]string{"bat.tscn": enemy("aa", "Bat", "1", ""), "rat.tscn": enemy("bb", "Rat", "2", "")})
		a.rm("bat.tscn")
		a.rm("rat.tscn")
		moved := enemy("aa", "Bat", "1", node("MovedBat"))
		a.write("m/flying.tscn", moved)
		b.write("rat.tscn", enemy("bb", "Rat", "2", node("EditRat")))
		first, then := a, b
		if !moverFirst {
			first, then = b, a
		}
		first.sync()
		then.sync()
		then.want("m/flying.tscn", moved)
		if c := then.only(); c.Path != "rat.tscn" || !strings.Contains(then.readTree(c.Ours)+then.readTree(c.Theirs), "EditRat") {
			t.Fatal(c)
		}
	}
}

// Two people add the same picture. What Godot wrote by itself settles by
// itself; a setting that one of them has changed does not vanish.
func TestHardenSamePictureTwice(t *testing.T) {
	imp := func(uid, mode string) string {
		return "[remap]\n\nimporter=\"texture\"\nuid=\"uid://" + uid + "\"\n\n[deps]\n\nsource_file=\"res://a.png\"\n\n[params]\n\ncompress/mode=" + mode + "\nmipmaps/generate=false\n"
	}
	a, b := pair(t, map[string]string{"x": "1\n"})
	a.write("same.png.import", imp("a", "0"))
	b.write("same.png.import", imp("b", "0"))
	a.write("set.png.import", imp("c", "0"))
	b.write("set.png.import", imp("d", "2"))
	a.sync()
	b.sync()
	b.want("same.png.import", imp("a", "0"))
	if c := b.only(); c.Path != "set.png.import" {
		t.Fatal(c)
	}
	b.want("set.png.import", imp("d", "2"))
}
