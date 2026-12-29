package engine

// Crash safety. A second computer runs a script that records, merges, applies,
// holds, releases, resolves, restores and pauses. A stand-in for git counts its
// calls and kills jam before, during or after one of them, or lets that one
// call fail; the engine's own file writes are counted the same way. Then jam
// starts again, finishes the script, and nothing may be lost, taken back or
// half shared.
// CRASH_EVERY=n takes every n-th place (1: all), CRASH_FROM shifts the start,
// CRASH_HOW_ALL=before,after,during,cut,late,fail,write picks the kinds. With
// "cut" and "late" git lives on when jam is killed: with nothing of what jam
// wanted to tell it, or starting only when the next jam is at work already.
// CRASH_DELAY is how long git runs with "during", CRASH_ONLY=add,push limits
// all this to some git commands, CRASH_SHARD=1/4 to a part of the places,
// CRASH_THIN=90 takes only every third of the first 90 git calls.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"jam/internal/gitx"
)

const gitStandIn = `#!/bin/sh
n=$(($(cat "$CRASH_DIR/n")+1)); echo $n >"$CRASH_DIR/n"
echo "$n $*" >>"$CRASH_DIR/log"
if [ "$n" = "$CRASH_AT" ]; then case $CRASH_HOW in
before) kill -9 $PPID; exit 1;;
after) "$REAL_GIT" "$@"; kill -9 $PPID; exit 1;;
during) exec 3<&0; "$REAL_GIT" "$@" <&3 & sleep "${CRASH_DELAY:-0.003}"; kill -9 $PPID $!; exit 1;;
cut) kill -9 $PPID; "$REAL_GIT" "$@" </dev/null; exit 1;;
late) kill -9 $PPID; sleep 0.7; exec "$REAL_GIT" "$@";;
fail) echo "fatal: unable to create thread: Resource temporarily unavailable" >&2; exit 128;;
esac; fi
exec "$REAL_GIT" "$@"
`

func big(tok string) string {
	var s strings.Builder
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&s, "%s line %d\n", tok, i)
	}
	return s.String()
}

func openBox(t *testing.T, d, name string) *box {
	t.Helper()
	r, err := gitx.Open(d)
	if err != nil { // jam says so and is started again
		r, err = gitx.Open(d)
	}
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{t: t, name: name, unsaved: map[string]bool{}}
	h.n = int(os.Getpid()) * 100 // ids stay unique over restarts
	c := Config{Branch: "jam", Remote: "origin", Human: name, PeerID: name}
	e, err := New(r, c, h)
	if err != nil {
		e, err = New(r, c, h)
	}
	if err != nil {
		t.Fatal(err)
	}
	return &box{e, t, h}
}

// patient syncs until it works. A lock that a killed git left behind is
// respected for a minute, which passes at once here.
func patient(b *box) {
	for i := 0; i < 6; i++ {
		r := b.Engine.Sync(true)
		if r.State == "ok" {
			return
		}
		if strings.Contains(r.Text, ".lock") {
			was := now()
			now = func() time.Time { return was.Add(2 * time.Minute) }
		}
	}
}

// crashScript is what the second computer does. Edits are made once, however
// often it is started: a file per step says what is done already.
func crashScript(b *box, dir string) error {
	c := openBox(b.t, filepath.Join(dir, "c"), "cat") // joins with an empty folder
	patient(c)
	once := func(k string, f func()) {
		if m := filepath.Join(dir, "did-"+k); !exists(m) {
			f()
			_ = os.WriteFile(m, nil, 0o644)
		}
	}
	syncB := func() {
		patient(b)
	}
	saved := exists(filepath.Join(dir, "did-save"))
	b.h.unsaved = map[string]bool{"uns.txt": !saved}
	once("edit", func() {
		b.write("mine.txt", "TOKmine2\nTOKmine1\n")
		b.write("mrg.txt", b.read("mrg.txt")+"TOKmrgB\n")
		b.write("conf.txt", "conf by b\n")
		b.write("dir/newB.txt", "TOKnewB\n")
	})
	syncB()
	// The other side goes on with a file that waits here.
	a := openBox(b.t, filepath.Join(dir, "a"), "tom")
	once("again", func() { a.write("conf.txt", "TOKconfA\nTOKconfA2\n") })
	patient(a)
	syncB()
	once("save", func() { b.write("uns.txt", b.read("uns.txt")+"TOKunsB\n") })
	b.h.unsaved = map[string]bool{}
	syncB()
	once("combine", func() { b.write("conf.txt", "TOKconfA\nTOKconfA2\nTOKconfB\n") })
	if !exists(filepath.Join(dir, "did-resolve")) {
		for _, c := range b.Snapshot().Conflicts {
			if c.Path != "conf.txt" {
				return fmt.Errorf("conflict on %s: %s", c.Path, c.Why)
			}
			// It changes again meanwhile, so that the first answer is that; and
			// one of the tries may be the one that cannot run.
			for i := 0; i < 3; i++ {
				if _, _, err := b.Resolve(c.ID, "", i > 0); err == nil {
					break
				}
			}
		}
		if len(b.Snapshot().Conflicts) > 0 {
			return fmt.Errorf("conflicts stay open: %v", b.Snapshot().Conflicts)
		}
		once("resolve", func() {})
	}
	syncB()
	if !exists(filepath.Join(dir, "did-restore")) {
		old := strings.TrimSpace(b.read(".jam/local/first"))
		if b.Restore("back.txt", old) != nil {
			if err := b.Restore("back.txt", old); err != nil {
				return err
			}
		}
		once("restore", func() {})
	}
	syncB()
	_ = b.Pause()
	once("late", func() { b.write("late.txt", "TOKlate\n") })
	_ = b.Resume(false, false)
	syncB()
	return nil
}

func TestCrashChild(t *testing.T) {
	dir := os.Getenv("CRASH_DIR")
	if dir == "" {
		t.Skip("only runs as a helper of TestCrashEverywhere")
	}
	if how := os.Getenv("CRASH_HOW"); how == "write" || how == "" {
		n, at := 0, 0
		fmt.Sscan(os.Getenv("CRASH_AT"), &at)
		step = func(string) {
			if n++; n == at {
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				select {}
			}
		}
		defer func() { _ = os.WriteFile(filepath.Join(dir, "steps"), []byte(fmt.Sprint(n)), 0o644) }()
	}
	if err := crashScript(openBox(t, filepath.Join(dir, "b"), "ben"), dir); err != nil {
		t.Fatal(err)
	}
}

var crashTok = regexp.MustCompile(`TOK\w+`)

func TestCrashEverywhere(t *testing.T) {
	every, from := 97, 1
	fmt.Sscan(os.Getenv("CRASH_EVERY"), &every)
	fmt.Sscan(os.Getenv("CRASH_FROM"), &from)
	hows := "before,after,during,cut,late,fail,write"
	if s := os.Getenv("CRASH_HOW_ALL"); s != "" {
		hows = s
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	top := t.TempDir()
	bin := filepath.Join(top, "bin")
	_ = os.MkdirAll(bin, 0o755)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(gitStandIn), 0o755); err != nil {
		t.Fatal(err)
	}

	tpl := filepath.Join(top, "tpl")
	sh(t, "", "git", "init", "-q", "--bare", "-b", "main", filepath.Join(tpl, "remote.git"))
	for _, n := range []string{"a", "b", "c"} {
		sh(t, tpl, "git", "clone", "-q", "remote.git", n)
		sh(t, filepath.Join(tpl, n), "git", "remote", "set-url", "origin", "../remote.git")
		sh(t, filepath.Join(tpl, n), "git", "symbolic-ref", "HEAD", "refs/heads/jam")
	}
	a, b := openBox(t, filepath.Join(tpl, "a"), "tom"), openBox(t, filepath.Join(tpl, "b"), "ben")
	for p, s := range map[string]string{"mine.txt": "TOKmine1\n", "mrg.txt": lines, "conf.txt": "conf\n", "uns.txt": lines,
		"big.txt": big("one"), "gone.txt": "gone\n", "back.txt": "TOKback\n", "z.txt": "TOKz1\n"} {
		a.write(p, s)
	}
	a.sync()
	b.sync()
	first := a.R.Rev("HEAD")
	b.write(".jam/local/first", first)
	a.write("back.txt", "newer\n")
	a.sync()
	b.sync()
	a.write("mrg.txt", "TOKmrgA\n"+lines)
	a.write("conf.txt", "TOKconfA\n")
	a.write("uns.txt", "TOKunsA\n"+lines)
	a.write("big.txt", big("two"))
	a.write("dir/newA.txt", "TOKnewA\n")
	a.write("z.txt", "TOKz1\nTOKz2\n")
	a.rm("gone.txt")
	a.sync()

	run := func(dir, how string, at int) (string, error) {
		c := exec.Command(os.Args[0], "-test.run=^TestCrashChild$", "-test.count=1")
		_ = os.WriteFile(filepath.Join(dir, "n"), []byte("0"), 0o644)
		c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "REAL_GIT="+real, "CRASH_DIR="+dir, fmt.Sprint("CRASH_AT=", at), "CRASH_HOW="+how)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	check := func(t *testing.T, dir string) {
		b, a, c := openBox(t, filepath.Join(dir, "b"), "ben"), openBox(t, filepath.Join(dir, "a"), "tom"), openBox(t, filepath.Join(dir, "c"), "cat")
		if err := crashScript(b, dir); err != nil {
			t.Fatal(err)
		}
		if t.Failed() {
			return
		}
		patient(b)
		patient(a)
		patient(c)
		b.sync()
		a.sync()
		b.sync()
		c.sync()
		c.noConflicts()
		if x, y := a.files(), c.files(); x != y {
			t.Errorf("not the same for who joined:\n%.1500s\n---\n%.1500s", x, y)
		}
		if x, y := a.files(), b.files(); x != y {
			t.Errorf("not the same on both:\n%.1500s\n---\n%.1500s", x, y)
		}
		if n := len(b.Snapshot().Held) + len(b.Snapshot().Conflicts); n > 0 {
			t.Errorf("still held: %v %v", b.Snapshot().Held, b.Snapshot().Conflicts)
		}
		want := map[string]string{"mine.txt": "TOKmine2\nTOKmine1\n", "mrg.txt": "TOKmrgA\n" + lines + "TOKmrgB\n", "conf.txt": "TOKconfA\nTOKconfA2\nTOKconfB\n",
			"uns.txt": "TOKunsA\n" + lines + "TOKunsB\n", "big.txt": big("two"), "gone.txt": "<none>", "back.txt": "TOKback\n", "z.txt": "TOKz1\nTOKz2\n",
			"dir/newA.txt": "TOKnewA\n", "dir/newB.txt": "TOKnewB\n", "late.txt": "TOKlate\n"}
		for p, s := range want {
			if g := a.read(p); g != s {
				t.Errorf("%s is %.80q (%d), want %.80q (%d)", p, g, len(g), s, len(s))
			}
		}
		// Nothing was taken back or half shared on the way, not even for a moment.
		for _, l := range strings.Split(strings.TrimSpace(sh(t, a.R.Root, "git", "rev-list", "--parents", "HEAD", "^"+first)), "\n") {
			f := strings.Fields(l)
			toks := map[string]bool{}
			for _, k := range crashTok.FindAllString(sh(t, a.R.Root, "git", "grep", "-h", "-e", "TOK", f[0], "--", "."), -1) {
				toks[k] = true
			}
			for _, p := range f[1:] {
				for _, k := range crashTok.FindAllString(sh(t, a.R.Root, "git", "grep", "-h", "-e", "TOK", p, "--", "."), -1) {
					if !toks[k] && k != "TOKback" {
						t.Errorf("%s took back %s:\n%s", f[0], k, sh(t, a.R.Root, "git", "show", "--stat", f[0]))
					}
				}
			}
			if s := sh(t, a.R.Root, "git", "show", f[0]+":big.txt"); s != big("one") && s != big("two") {
				t.Errorf("%s has %d bytes of big.txt", f[0], len(s))
			}
		}
		for _, x := range []*box{a, b, c} {
			if s := sh(t, x.R.Root, "git", "fsck", "--full", "--no-dangling"); strings.Contains(s, "missing") || strings.Contains(s, "error") {
				t.Error(s)
			}
			if s := sh(t, x.R.Root, "git", "status", "--porcelain"); s != "" {
				t.Errorf("git status of %s: %s", x.h.name, s)
			}
		}
	}

	try := func(t *testing.T, how string, at int) string {
		dir := filepath.Join(top, fmt.Sprintf("%s-%d", how, at))
		sh(t, "", "cp", "-a", tpl, dir)
		out, err := run(dir, how, at)
		if at == 0 || how == "fail" {
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		} else if err == nil {
			t.Fatal("was not killed")
		}
		check(t, dir)
		if !t.Failed() || at == 0 {
			t.Cleanup(func() { os.RemoveAll(dir) })
		}
		return dir
	}
	dir := try(t, "", 0) // undisturbed, to count
	calls, steps := 0, 0
	fmt.Sscan(readAll(filepath.Join(dir, "n")), &calls)
	fmt.Sscan(readAll(filepath.Join(dir, "steps")), &steps)
	t.Logf("%d git calls, %d steps of file writes", calls, steps)
	if calls < 50 || steps < 10 {
		t.Fatal("the stand-in for git was not used")
	}
	shard, shards := 0, 1
	fmt.Sscanf(os.Getenv("CRASH_SHARD"), "%d/%d", &shard, &shards)
	thin := 0
	fmt.Sscan(os.Getenv("CRASH_THIN"), &thin)
	names := strings.Split(readAll(filepath.Join(dir, "log")), "\n")
	wanted := func(at int) bool {
		only := os.Getenv("CRASH_ONLY")
		if only == "" || at > len(names) {
			return only == ""
		}
		for _, w := range strings.Split(only, ",") {
			if strings.Contains(names[at-1]+" ", " "+w+" ") {
				return true
			}
		}
		return false
	}
	for i, how := range strings.Split(hows, ",") {
		n := calls
		if how == "write" {
			n = steps
		}
		for at := (from+i*5-1)%every + 1; at <= n; at += every {
			if how != "write" && (!wanted(at) || at < thin && at%3 != 0) || at/3%shards != shard%shards {
				continue
			}
			t.Run(fmt.Sprintf("%s-%d", how, at), func(t *testing.T) { try(t, how, at) })
		}
	}
}

// One git call that cannot run (no memory, too many processes or open files)
// must not read as "there is nothing here": files were deleted because of it.
func TestGitCannotRunOnce(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	a, b := pair(t, map[string]string{"mrg.txt": lines, "uns.txt": lines, "x.txt": "x\n", "y.txt": "y\n", "z.txt": "z\n"})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(gitStandIn), 0o755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("CRASH_DIR", dir)
	t.Setenv("CRASH_HOW", "fail")
	t.Setenv("REAL_GIT", real)
	top, end, tail := lines, lines, lines
	for at := 1; ; at += 7 {
		k := fmt.Sprintf("k%d\n", at)
		top, end, tail = k+top, end+k, tail+"u"+k
		a.write("mrg.txt", k+a.read("mrg.txt"))
		a.write("uns.txt", k+a.read("uns.txt"))
		a.write("dir/new.txt", k)
		a.sync()
		b.h.unsaved = map[string]bool{"uns.txt": true}
		b.write("mrg.txt", b.read("mrg.txt")+k)
		_ = os.WriteFile(filepath.Join(dir, "n"), []byte("0"), 0o644)
		_ = os.Setenv("CRASH_AT", fmt.Sprint(at))
		_ = os.Setenv("PATH", dir+string(os.PathListSeparator)+path)
		b.try()
		b.write("uns.txt", b.read("uns.txt")+"u"+k)
		b.h.unsaved = map[string]bool{}
		b.try()
		_ = os.Setenv("PATH", path)
		b.sync()
		a.sync()
		b.sync()
		b.noConflicts()
		for _, x := range []*box{a, b} {
			x.want("x.txt", "x\n")
			x.want("y.txt", "y\n")
			x.want("z.txt", "z\n")
			x.want("dir/new.txt", k)
			x.want("mrg.txt", top+strings.TrimPrefix(end, lines))
			x.want("uns.txt", top+strings.TrimPrefix(tail, lines))
		}
		n := 0
		if fmt.Sscan(readAll(filepath.Join(dir, "n")), &n); n < at {
			t.Logf("%d calls", n)
			return
		}
	}
}

// dieWhen runs f and stops it for good, as a crash would, at the first step
// of a file write for which when is true. Then jam starts again.
func (b *box) dieWhen(when func(string) bool, f func()) {
	b.t.Helper()
	died := false
	step = func(what string) {
		if !died && when(what) {
			died = true
			panic("crash")
		}
	}
	func() {
		defer func() { step = func(string) {}; _ = recover() }()
		f()
	}()
	if !died {
		b.t.Fatal("it never came to the crash")
	}
	e, err := b.reopen()
	if err != nil {
		b.t.Fatal(err)
	}
	b.Engine = e
}

// Bob's file waits in a conflict. Ann changes hers again, and bob's computer
// dies right after that was taken in: it must not put ann's older one back.
func TestCrashDoesNotTakeBackAHeldFile(t *testing.T) {
	a, b, _ := openConflict(t)
	p := ""
	for q := range b.Snapshot().Held {
		p = q
	}
	was := a.read(p)
	a.write(p, was+"ann again\n")
	a.sync()
	before := b.R.Rev("HEAD")
	b.dieWhen(func(w string) bool { return w == "written" && b.R.Rev("HEAD") != before }, func() { b.try() })
	b.sync()
	a.sync()
	a.want(p, was+"ann again\n")
}

// A crash between holding a file and taking the change in must not leave a
// second conflict for the same file behind.
func TestCrashLeavesOneConflict(t *testing.T) {
	a, b := pair(t, map[string]string{"f": "1\n"})
	a.write("f", "ann\n")
	b.write("f", "bob\n")
	a.sync()
	n := 0
	b.dieWhen(func(w string) bool {
		if w == "renamed" && len(b.st.Held) > 0 {
			n++
		}
		return n == 2 // engine.json, after engine.json.prev
	}, func() {
		b.try()
	})
	b.sync()
	c := b.only()
	if !exists(b.BundleDir(c.ID)) {
		t.Fatal("the versions to combine are missing")
	}
}

// The very first files arrive, and the disk is full or the computer dies.
func TestHalfOfTheFirstFilesIsNotShared(t *testing.T) {
	a, _ := pair(t, map[string]string{"big.txt": big("one"), "x.txt": "x\n"})
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	url := strings.TrimSpace(sh(t, a.R.Root, "git", "remote", "get-url", "origin"))
	c := newBox(t, url, "cat")
	dir, path := t.TempDir(), os.Getenv("PATH")
	half := filepath.Join(dir, "half")
	_ = os.WriteFile(half, []byte(big("one")[:50000]), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
case "$*" in *"read-tree -m -u"*) cp "$HALF" big.txt; echo "error: unable to write file big.txt: No space left on device" >&2; exit 128;; esac
exec "$REAL_GIT" "$@"
`), 0o755)
	t.Setenv("REAL_GIT", real)
	t.Setenv("HALF", half)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+path)
	c.try()
	_ = os.Setenv("PATH", path)
	e, err := c.reopen()
	if err != nil {
		t.Fatal(err)
	}
	c.Engine = e
	c.sync()
	c.noConflicts()
	c.want("big.txt", big("one"))
	a.sync()
	a.want("big.txt", big("one"))
}

// The power fails right after bob's computer took in ann's changes: whatever
// was not flushed to the disk by then is empty.
func TestPowerFailureAfterAnUpdate(t *testing.T) {
	a, b := pair(t, map[string]string{"x.txt": "1\n", "y.txt": lines, "z.gd": lines})
	a.write("x.txt", "2\n")
	a.write("y.txt", "top\n"+lines)
	a.write("dir/new.txt", "new\n")
	a.sync()
	b.write("y.txt", lines+"bottom\n")
	var mu sync.Mutex
	safe := map[string]bool{}
	flushed = func(p string) { mu.Lock(); safe[p] = true; mu.Unlock() }
	defer func() { flushed = func(string) {} }()
	b.sync()
	for _, p := range []string{"x.txt", "y.txt", "dir/new.txt"} {
		if !safe[p] {
			if err := os.Truncate(b.disk(p), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	e, err := b.reopen()
	if err != nil {
		t.Fatal(err)
	}
	b.Engine = e
	b.sync()
	a.sync()
	a.want("x.txt", "2\n")
	a.want("y.txt", "top\n"+lines+"bottom\n")
	a.want("dir/new.txt", "new\n")
}

// jam dies after the branch has moved and before the user's own index follows.
// A commit by hand would then take everything back that has arrived.
func TestCrashLeavesTheIndexBehind(t *testing.T) {
	for _, k := range []string{"crash", "lock"} {
		t.Run(k, func(t *testing.T) {
			a, b := pair(t, map[string]string{"x.txt": "1\n", "y.txt": "1\n"})
			ix, mark := filepath.Join(b.R.GitDir, "index"), readAll(b.indexMark())
			old := readAll(ix)
			a.write("x.txt", "2\n")
			a.sync()
			if k == "crash" {
				b.sync()
				_ = os.WriteFile(ix, []byte(old), 0o644)
				_ = os.WriteFile(b.indexMark(), []byte(mark), 0o644)
				e, err := b.reopen()
				if err != nil {
					t.Fatal(err)
				}
				b.Engine = e
			} else { // another git was busy for longer than jam waits
				_ = os.WriteFile(ix+".lock", nil, 0o644)
				before := time.Now().Add(-5 * time.Minute) // while a lock is fresh jam does nothing at all
				_ = os.Chtimes(ix+".lock", before, before)
				b.sync()
				_ = os.Remove(ix + ".lock")
			}
			b.sync()
			b.write("y.txt", "2\n")
			sh(t, b.R.Root, "git", "add", "y.txt")
			sh(t, b.R.Root, "git", "commit", "-qm", "by hand")
			if s := sh(t, b.R.Root, "git", "show", "HEAD:x.txt"); s != "2\n" {
				t.Fatalf("the commit by hand took it back to %q", s)
			}
		})
	}
}

// The clock was set back after a git had died: its lock is from the future.
func TestLockFromTheFuture(t *testing.T) {
	_, b := pair(t, map[string]string{"f": "1\n"})
	p := filepath.Join(b.R.GitDir, "refs/heads/jam.lock")
	_ = os.WriteFile(p, nil, 0o644)
	later := time.Now().Add(5 * time.Hour)
	_ = os.Chtimes(p, later, later)
	b.write("f", "2\n")
	if r := b.try(); r.State != "error" {
		t.Fatal("a fresh lock may belong to somebody", r)
	}
	now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	defer func() { now = time.Now }()
	b.sync()
}

// Offline for a while, then the power fails: the newest commits are cut off or
// missing. The older ones made offline must survive, and work goes on.
func TestPowerFailureOffline(t *testing.T) {
	for _, k := range []string{"HEAD", "HEAD^{tree}", "HEAD:f", "HEAD~1:f", "HEAD~1"} {
		for _, how := range []string{"half", "zeros", "gone"} {
			t.Run(k+" "+how, func(t *testing.T) {
				a, b := pair(t, map[string]string{"f": "1\n", "g": "1\n"})
				for _, s := range []string{"early work\n", "2\n" + lines, "3\n" + lines} {
					b.write("f", s)
					b.Engine.Sync(false)
				}
				id := b.R.Rev(k)
				p := filepath.Join(b.R.GitDir, "objects", id[:2], id[2:])
				_ = os.Chmod(p, 0o644)
				switch x := []byte(readAll(p)); how {
				case "half":
					_ = os.WriteFile(p, x[:len(x)/2], 0o644)
				case "zeros":
					_ = os.WriteFile(p, make([]byte, len(x)), 0o644)
				default:
					_ = os.Remove(p)
				}
				e, err := b.reopen()
				if err != nil {
					t.Fatal(err)
				}
				b.Engine = e
				a.write("g", "2\n")
				a.sync()
				b.write("new", "after\n")
				for i := 0; i < 4 && b.try().State != "ok"; i++ {
				}
				b.sync()
				a.sync()
				a.want("f", "3\n"+lines)
				a.want("new", "after\n")
				b.want("g", "2\n")
				a.noConflicts()
				b.noConflicts()
				if !a.everInHistory("early work") {
					t.Error("the work from before is not in the history any more")
				}
				if s := sh(t, a.R.Root, "git", "fsck", "--full", "--no-dangling"); strings.Contains(s, "missing") {
					t.Error(s)
				}
			})
		}
	}
}

// Work that was never recorded, because sync is paused, is not lost by a restore.
func TestRestoreKeepsUnsharedWork(t *testing.T) {
	_, b := pair(t, map[string]string{"f.gd": "1\n"})
	first := b.R.Rev("HEAD")
	_ = b.Pause()
	b.write("f.gd", "an hour of work\n")
	if err := b.Restore("f.gd", first); err != nil {
		t.Fatal(err)
	}
	b.want("f.gd", "1\n")
	fs, _ := filepath.Glob(filepath.Join(b.R.Root, ".jam/local/kept/*"))
	if len(fs) != 1 || readAll(fs[0]) != "an hour of work\n" || !strings.Contains(strings.Join(b.h.warns, " "), filepath.Base(fs[0])) {
		t.Fatal(fs, b.h.warns)
	}
}

// A file that cannot be read just now (too many open files) is not an empty one.
func TestUnreadableIsNotEmpty(t *testing.T) {
	_, b := pair(t, map[string]string{"f": "1\n"})
	for _, p := range []string{filepath.Join(b.R.GitDir, "info", "exclude"), b.stateFile()} {
		was := readAll(p)
		_ = os.Remove(p)
		if err := os.Symlink(p, p); err != nil { // reading this fails, replacing it works
			t.Skip(err)
		}
		if _, err := b.reopen(); err == nil {
			t.Errorf("%s was taken for an empty file", filepath.Base(p))
		}
		_ = os.Remove(p)
		_ = os.WriteFile(p, []byte(was), 0o644)
	}
	if _, err := b.reopen(); err != nil {
		t.Fatal(err)
	}
	h := filepath.Join(b.R.GitDir, "HEAD")
	was := readAll(h)
	_ = os.Remove(h)
	_ = os.Symlink(h, h)
	if r := b.try(); r.State != "error" {
		t.Errorf("%+v", r)
	}
	_ = os.Remove(h)
	_ = os.WriteFile(h, []byte(was), 0o644)
	b.sync()
}

// Killed between any two moves of files, while a program saves some of them at
// the worst moment: right before the swap, and once more right after it.
func TestCrashBetweenSwaps(t *testing.T) {
	every := 3
	fmt.Sscan(os.Getenv("CRASH_EVERY"), &every)
	files := map[string]string{"blk.txt": "x\n", ".gitignore": "blk\n"}
	for i := 0; i < 5; i++ {
		files[fmt.Sprintf("f%d.txt", i)] = lines
		files[fmt.Sprintf("d%d.txt", i)] = lines
	}
	a, b := pair(t, files)
	b.write("blk", "TOKonlyhere\n") // ignored, and in the way of a folder
	for i := 0; i < 5; i++ {
		a.write(fmt.Sprintf("f%d.txt", i), "TOKa\n"+lines)
		if i < 3 {
			a.rm(fmt.Sprintf("d%d.txt", i))
		}
	}
	a.write("dir/n.txt", "TOKn\n")
	a.write(".gitignore", "")
	a.write("blk/x.txt", "TOKx\n")
	a.sync()
	url := strings.TrimSpace(sh(t, b.R.Root, "git", "remote", "get-url", "origin"))
	for _, late := range []string{"no", "before", "after"} {
		for at := 1; ; at += every {
			top := t.TempDir()
			dir := filepath.Join(top, "b")
			sh(t, "", "cp", "-a", b.R.Root, dir)
			sh(t, "", "cp", "-a", url, filepath.Join(top, "remote.git"))
			sh(t, dir, "git", "remote", "set-url", "origin", "../remote.git")
			c := exec.Command(os.Args[0], "-test.run=^TestCrashSwapChild$", "-test.count=1")
			c.Env = append(os.Environ(), "CRASH_SWAP="+dir, fmt.Sprint("CRASH_AT=", at), "CRASH_LATE="+late)
			out, err := c.CombinedOutput()
			if x, ok := err.(*exec.ExitError); ok && x.ExitCode() != -1 {
				t.Fatalf("%s", out)
			}
			b2 := openBox(t, dir, "ben")
			for i := 0; i < 4; i++ {
				b2.try()
			}
			b2.sync()
			n := newBox(t, filepath.Join(top, "remote.git"), "new")
			n.sync()
			where := fmt.Sprintf("late %s, killed at %d", late, at)
			for i := 0; i < 5; i++ {
				if s := n.read(fmt.Sprintf("f%d.txt", i)); !strings.Contains(s, "TOKa\n"+lines) {
					t.Errorf("%s: f%d.txt is %q for the others", where, i, s)
				}
			}
			for p, s := range map[string]string{"dir/n.txt": "TOKn\n", "blk/x.txt": "TOKx\n"} {
				if n.read(p) != s || b2.read(p) != s {
					t.Errorf("%s: %s is %q and %q", where, p, n.read(p), b2.read(p))
				}
			}
			for _, k := range []string{"TOKonlyhere", "TOKsaved-f3.txt", "TOKsaved-d1.txt", "TOKagain-f3.txt"} {
				if strings.HasPrefix(k, "TOKsaved") && late != "before" || strings.HasPrefix(k, "TOKagain") && late != "after" {
					continue
				}
				if k != "TOKonlyhere" && !exists(filepath.Join(dir, ".git", "saved-"+k)) {
					continue // it was killed before that
				}
				if err := exec.Command("grep", "-rq", "--exclude-dir=.git", k, dir).Run(); err != nil {
					t.Errorf("%s: %s is gone. Warnings: %v", where, k, b2.h.warns)
				}
			}
			for _, p := range b2.list(false) {
				if strings.Contains(p, ".jam-") {
					t.Errorf("%s: left behind: %s", where, p)
				}
			}
			if exists(filepath.Join(dir, ".git", "jam", "incoming")) {
				t.Errorf("%s: incoming is still there", where)
			}
			if t.Failed() {
				return
			}
			if err == nil {
				t.Logf("late %s: %d steps", late, at)
				break
			}
		}
	}
}

// The same for a single file that was written on request (restore, resolve):
// no update is noted down then, but what was taken out is looked at all the same.
func TestCrashLeavesAnEditOfASingleFile(t *testing.T) {
	_, b := pair(t, map[string]string{"f.gd": lines})
	in := filepath.Join(b.R.JamDir, "incoming", "ready")
	_ = os.MkdirAll(in, 0o755)
	_ = os.WriteFile(filepath.Join(in, "f.gd"), []byte("saved just then\n"), 0o644)
	b.write("f.gd", "x\n")
	b.sync()
	fs, _ := filepath.Glob(filepath.Join(b.R.Root, ".jam/local/kept/*f.gd"))
	if len(fs) != 1 || readAll(fs[0]) != "saved just then\n" || !strings.Contains(strings.Join(b.h.warns, " "), filepath.Base(fs[0])) {
		t.Fatal(fs, b.h.warns)
	}
}

func TestCrashSwapChild(t *testing.T) {
	dir := os.Getenv("CRASH_SWAP")
	if dir == "" {
		t.Skip("only runs as a helper of TestCrashBetweenSwaps")
	}
	b := openBox(t, dir, "ben")
	late := os.Getenv("CRASH_LATE")
	save := func(k, p string) {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return
		}
		_, _ = f.WriteString(k + "\n")
		_ = f.Close()
		_ = os.WriteFile(filepath.Join(dir, ".git", "saved-"+k), nil, 0o644)
	}
	last := ""
	beforeSwap = func(p string) {
		last = p
		if late == "before" && (p == "f3.txt" || p == "d1.txt") {
			save("TOKsaved-"+p, b.disk(p))
		}
	}
	n, at := 0, 0
	fmt.Sscan(os.Getenv("CRASH_AT"), &at)
	step = func(what string) {
		if late == "after" && what == "swapped" && last == "f3.txt" { // it had the file open
			save("TOKagain-f3.txt", filepath.Join(b.R.JamDir, "incoming", "ready", "f3.txt"))
		}
		if n++; n == at {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	b.try()
}

// jam is killed right after it has started a git, which goes on alone. Files
// are held here meanwhile, and no work of the others may be taken back.
func TestGitOutlivesJam(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	a, b := pair(t, map[string]string{"conf.txt": "1\n", "uns.txt": lines, "x.txt": "1\n"})
	a.write("conf.txt", "TOKa\n")
	a.write("uns.txt", "TOKa\n"+lines)
	b.write("conf.txt", "ben\n")
	b.h.unsaved = map[string]bool{"uns.txt": true}
	a.sync()
	b.sync()
	b.only()
	a.write("x.txt", "TOKx\n")
	a.sync()
	url := strings.TrimSpace(sh(t, b.R.Root, "git", "remote", "get-url", "origin"))
	for _, c := range []struct{ how, cmd string }{{"cut", "add -A"}, {"late", "add -A"}, {"late", "update-ref -m jam"}} {
		t.Run(c.how+" "+c.cmd, func(t *testing.T) {
			top := t.TempDir()
			dir := filepath.Join(top, "b")
			sh(t, "", "cp", "-a", b.R.Root, dir)
			sh(t, "", "cp", "-a", url, filepath.Join(top, "remote.git"))
			sh(t, dir, "git", "remote", "set-url", "origin", "../remote.git")
			bin := filepath.Join(top, "bin")
			_ = os.MkdirAll(bin, 0o755)
			alone := map[string]string{"cut": `"$REAL_GIT" "$@" </dev/null`, "late": `sleep 0.7; "$REAL_GIT" "$@"`}[c.how]
			_ = os.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
case "$*" in *"`+c.cmd+`"*) kill -9 $PPID; `+alone+`; : >"$DONE"; exit 1;; esac
exec "$REAL_GIT" "$@"
`), 0o755)
			done := filepath.Join(top, "done")
			x := exec.Command(os.Args[0], "-test.run=^TestSyncChild$", "-test.count=1")
			x.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "REAL_GIT="+real, "DONE="+done, "SYNC_CHILD="+dir)
			if out, err := x.CombinedOutput(); err == nil {
				t.Fatalf("was not killed\n%s", out)
			}
			b2 := openBox(t, dir, "ben") // at once, while that git is still there
			b2.h.unsaved = map[string]bool{"uns.txt": true}
			b2.try()
			for i := 0; i < 3000 && !exists(done); i++ {
				time.Sleep(10 * time.Millisecond)
			}
			for i := 0; i < 3; i++ {
				b2.try()
			}
			b2.sync()
			for _, r := range strings.Fields(sh(t, dir, "git", "rev-list", "HEAD", "^"+b.R.Rev("HEAD"))) {
				if s := sh(t, dir, "git", "show", r+":conf.txt", r+":uns.txt", r+":x.txt"); strings.Count(s, "TOKa") != 2 {
					t.Fatalf("%s takes ann's work back: %q", r, s)
				}
			}
			if s := sh(t, dir, "git", "show", "HEAD:x.txt"); s != "TOKx\n" || b2.read("x.txt") != s || b2.read("conf.txt") != "ben\n" {
				t.Fatalf("%q %q %q", s, b2.read("x.txt"), b2.read("conf.txt"))
			}
		})
	}
}

// A program that git had started, here a filter, stays in the background and
// keeps everything it was given open. That must not stop sync for ever.
func TestSomethingHoldsTheLockForEver(t *testing.T) {
	a, b := pair(t, map[string]string{"x.bin": "1\n", ".gitattributes": "*.bin filter=stay\n"})
	dir := t.TempDir()
	stay := filepath.Join(dir, "stay")
	_ = os.WriteFile(stay, []byte("#!/bin/sh\nsleep 600 >/dev/null 2>&1 </dev/null &\necho $! >>'"+dir+"/pids'\ncat\n"), 0o755)
	t.Cleanup(func() {
		for _, p := range strings.Fields(readAll(filepath.Join(dir, "pids"))) {
			_ = exec.Command("kill", "-9", p).Run()
		}
	})
	sh(t, b.R.Root, "git", "config", "filter.stay.clean", "'"+stay+"'")
	b.write("x.bin", "2\n")
	b.sync() // the running jam does not care
	e, err := b.reopen()
	if err != nil {
		t.Fatal(err)
	}
	b.Engine = e
	b.write("y.txt", "y\n")
	if r := b.try(); r.State != "error" || !strings.Contains(r.Text, "by itself") {
		t.Fatalf("does not wait: %+v", r)
	}
	now = func() time.Time { return time.Now().Add(3 * time.Minute) }
	defer func() { now = time.Now }()
	b.sync()
	a.sync()
	a.want("x.bin", "2\n")
	a.want("y.txt", "y\n")
}

// An agent's edit is recorded, and jam dies before it has noted that the open
// editor still has the older version. Its next save must not undo the edit.
func TestCrashForgetsWhatTheEditorHas(t *testing.T) {
	a, b := pair(t, map[string]string{"p.gd": lines})
	b.h.open = true
	b.h.agent = map[string]bool{"p.gd": true}
	b.write("p.gd", "agent\n"+lines)
	before := b.R.Rev("HEAD")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
"$REAL_GIT" "$@"; r=$?
case "$*" in *"update-ref -m jam"*) kill -9 $PPID;; esac
exit $r
`), 0o755)
	c := exec.Command(os.Args[0], "-test.run=^TestAgentChild$", "-test.count=1")
	c.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "REAL_GIT="+real, "AGENT_CHILD="+b.R.Root)
	if out, err := c.CombinedOutput(); err == nil {
		t.Fatalf("was not killed\n%s", out)
	}
	if b.R.Rev("HEAD") == before {
		t.Fatal("the edit was not recorded")
	}
	e, err := b.reopen()
	if err != nil {
		t.Fatal(err)
	}
	b.Engine = e
	b.h.agent = nil
	b.write("p.gd", lines+"editor\n") // it never saw the agent's version
	b.sync()
	b.sync()
	a.sync()
	a.want("p.gd", "agent\n"+lines+"editor\n")
}

func TestAgentChild(t *testing.T) {
	d := os.Getenv("AGENT_CHILD")
	if d == "" {
		t.Skip("only runs as a helper of TestCrashForgetsWhatTheEditorHas")
	}
	b := openBox(t, d, "ben")
	b.h.open = true
	b.h.agent = map[string]bool{"p.gd": true}
	b.try()
}

func TestSyncChild(t *testing.T) {
	d := os.Getenv("SYNC_CHILD")
	if d == "" {
		t.Skip("only runs as a helper of TestGitOutlivesJam")
	}
	b := openBox(t, d, "ben")
	b.h.unsaved = map[string]bool{"uns.txt": true}
	b.try()
}

func readAll(p string) string { b, _ := os.ReadFile(p); return string(b) }
