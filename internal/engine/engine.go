// Package engine keeps one working folder in step with a shared git branch.
//
// The rules it lives by:
//   - Merging happens inside git's database. Only finished files reach the
//     working folder, never conflict markers.
//   - A file that cannot be combined, or that someone has open with unsaved
//     changes, is "held": the shared version is recorded, the file on disk is
//     left alone, and everything else keeps flowing.
//   - Nothing is ever thrown away. Every version stays in the branch history.
package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"jam/internal/gitx"
)

const (
	ReasonConflict = "conflict"
	ReasonUnsaved  = "unsaved"
	ReasonLocal    = "local" // not shared from here at the moment, such as a file that got too big
)

type Held struct {
	Reason   string `json:"reason"`
	Base     side   `json:"base"` // what the file on disk was derived from
	Conflict string `json:"conflict,omitempty"`
	Shared   *side  `json:"shared,omitempty"` // what everybody else has at this path
}

func (s side) MarshalJSON() ([]byte, error) { return json.Marshal([2]string{s.Mode, s.ID}) }
func (s *side) UnmarshalJSON(b []byte) error {
	var a [2]string
	err := json.Unmarshal(b, &a)
	s.Mode, s.ID = a[0], a[1]
	return err
}

type Author struct {
	Human  string `json:"human"`
	Agent  string `json:"agent,omitempty"`
	Intent string `json:"intent,omitempty"`
}

type Conflict struct {
	ID         string `json:"id"`
	Path       string `json:"path"`
	Why        string `json:"why"`
	At         int64  `json:"at"`
	Base       side   `json:"base"`
	Ours       side   `json:"ours"`
	Theirs     side   `json:"theirs"`
	Structural bool   `json:"structural,omitempty"`
	OursBy     Author `json:"oursBy"`
	TheirsBy   Author `json:"theirsBy"`
	Refreshed  int    `json:"refreshed,omitempty"`
}

type Incoming struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	By     Author `json:"by"`
}

// Host is what the engine asks of, and tells, the rest of jam.
type Host interface {
	// WhoTouched says who changed these files on this computer, and why.
	WhoTouched(paths []string) (agents []string, intent string)
	// Unsaved lists files open in an editor with unsaved changes.
	Unsaved() map[string]bool
	Incoming(in []Incoming)
	Conflict(c *Conflict, refreshed bool)
	Warn(code, text string)
	NewConflictID() string
	// Wrote reports a file the engine has written. gen is its number in
	// State.Behind, or 0; the editor names it once it has caught up.
	Wrote(path string, gen int64)
	// EditorOpen says whether an editor is running that reports to jam.
	EditorOpen() bool
	// EditorHolds says whether an editor may still have the version from
	// before landing gen, which happened at the given time (ms).
	EditorHolds(path string, gen, at int64) bool
	// AgentWrote says whether an agent, not the editor, wrote this file.
	AgentWrote(path string) bool
}

type State struct {
	Held       map[string]Held      `json:"held"`
	Conflicts  map[string]*Conflict `json:"conflicts"`
	LastRemote string               `json:"lastRemote"`
	Behind     map[string][]Step    `json:"behind,omitempty"`
	Gen        int64                `json:"gen,omitempty"`
	Move       *move                `json:"move,omitempty"`
	Forgot     bool                 `json:"forgot,omitempty"` // this file was lost: do not trust differences
	Pause      string               `json:"pause,omitempty"`  // code
	PauseText  string               `json:"pauseText,omitempty"`
}

type Config struct {
	Branch       string
	Remote       string // "" for local only
	Human        string
	PeerID       string
	MaxFile      int64
	AllowSecrets bool
}

type Engine struct {
	R     *gitx.Repo
	C     Config
	H     Host
	mu    sync.Mutex
	st    State
	saved []byte
	warn  map[string]bool

	hexLen   int
	healed   time.Time
	left     map[string]string // paths and folders not shared from here, with why
	growing  bool              // a big file is still being written
	lfsAt    string
	lfs      bool
	scanMu   sync.Mutex
	ignored  map[string]bool
	ignoreAt time.Time
	ignSig   string
	icase    bool

	allowDeletes  bool
	acceptRemote  bool
	block         error // why the last attempt did not work
	peerState     []byte
	peerDirty     bool
	remoteLost    bool
	LastSync      time.Time
	LastErr       string
	NetErr        string
	Ahead, Behind int
}

func New(r *gitx.Repo, c Config, h Host) (*Engine, error) {
	if c.MaxFile == 0 {
		c.MaxFile = 95 << 20
	}
	e := &Engine{R: r, C: c, H: h, warn: map[string]bool{}, hexLen: 40}
	if r.Config("extensions.objectformat") == "sha256" {
		e.hexLen = 64
	}
	e.icase = r.Config("core.ignorecase") == "true"
	if err := e.neverShare(); err != nil {
		return nil, err
	}
	e.st = State{Held: map[string]Held{}, Conflicts: map[string]*Conflict{}}
	if b, err := os.ReadFile(e.stateFile()); err == nil {
		if json.Unmarshal(b, &e.st) != nil || len(b) == 0 {
			_ = os.Rename(e.stateFile(), e.stateFile()+".broken")
			e.st = State{}
			if p, err := os.ReadFile(e.stateFile() + ".prev"); err != nil || json.Unmarshal(p, &e.st) != nil {
				e.st = State{}
			}
			e.st.Forgot = true
			_ = e.save()
		}
	} else if exists(e.stateFile() + ".prev") {
		e.st.Forgot = true
	}
	if e.st.Held == nil {
		e.st.Held = map[string]Held{}
	}
	if e.st.Conflicts == nil {
		e.st.Conflicts = map[string]*Conflict{}
	}
	return e, nil
}

// neverShare keeps some things out of git on this computer, whatever the
// project's own .gitignore says.
func (e *Engine) neverShare() error {
	f := filepath.Join(e.R.CommonDir(), "info", "exclude")
	b, _ := os.ReadFile(f)
	s := string(b)
	add := ""
	for _, p := range []string{"/.jam/local/", ".DS_Store", ".*.jam-*", ".godot/"} {
		if !strings.Contains("\n"+s+"\n", "\n"+p+"\n") {
			add += p + "\n"
		}
	}
	if add == "" {
		return nil
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return WriteAtomic(f, []byte(s+add), 0o644)
}

func (e *Engine) stateFile() string { return filepath.Join(e.R.JamDir, "engine.json") }

func (e *Engine) save() error {
	b, err := json.MarshalIndent(e.st, "", " ")
	if err != nil {
		return err
	}
	if !bytes.Equal(b, e.saved) {
		if e.saved != nil {
			_ = WriteAtomic(e.stateFile()+".prev", e.saved, 0o644)
		}
		if err := writeAtomic(e.stateFile(), b, 0o644, true); err != nil {
			return err
		}
		e.saved = b
	}
	return nil
}

func WriteAtomic(p string, b []byte, mode os.FileMode) error { return writeAtomic(p, b, mode, false) }

func writeAtomic(p string, b []byte, mode os.FileMode, sync bool) error {
	f, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".jam-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if err == nil && sync {
		err = f.Sync()
	}
	if e := f.Chmod(mode); err == nil {
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func (e *Engine) Snapshot() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.copyState()
}

// ChangedPaths lists files that differ from the last recorded state. It takes
// no lock, so it never has to wait for the network.
func (e *Engine) ChangedPaths() []string {
	out, err := e.R.Run("status", "--porcelain", "-z", "--no-renames", "--untracked-files=all")
	if err != nil {
		return nil
	}
	var ps []string
	for _, l := range strings.Split(out, "\x00") {
		if len(l) > 3 {
			ps = append(ps, l[3:])
		}
	}
	return ps
}

func (e *Engine) copyState() State {
	s := e.st
	s.Held = map[string]Held{}
	for k, v := range e.st.Held {
		s.Held[k] = v
	}
	s.Behind = nil
	s.Conflicts = map[string]*Conflict{}
	for k, v := range e.st.Conflicts {
		c := *v
		s.Conflicts[k] = &c
	}
	return s
}

func (e *Engine) warnOnce(code, text string) {
	if !e.warn[code+text] {
		e.warn[code+text] = true
		e.H.Warn(code, text)
	}
}

var errDirty = errors.New("files changed while syncing")
var errPaused = errors.New("paused")

func (e *Engine) pause(code, text string) error {
	if e.st.Pause != code || e.st.PauseText != text {
		e.st.Pause, e.st.PauseText = code, text
		_ = e.save()
		e.H.Warn("paused", "Sync is paused: "+text)
	}
	return errPaused
}

func (e *Engine) unpause() {
	if e.st.Pause != "" {
		e.st.Pause, e.st.PauseText = "", ""
		_ = e.save()
	}
}

func (e *Engine) index() string { return filepath.Join(e.R.JamDir, "index") }
func (e *Engine) idx(args ...string) (string, error) {
	return e.R.RunOpt(gitx.Opt{Env: []string{"GIT_INDEX_FILE=" + e.index()}, Timeout: 10 * time.Minute}, args...)
}
func (e *Engine) idxIn(in []byte, args ...string) (string, error) {
	return e.R.RunOpt(gitx.Opt{Env: []string{"GIT_INDEX_FILE=" + e.index()}, Stdin: in, Timeout: 10 * time.Minute}, args...)
}

func (e *Engine) branchRef() string { return "refs/heads/" + e.C.Branch }
func (e *Engine) remoteRef() string { return "refs/jam/remote/" + e.C.Branch }

// preflight refuses to work while the user (or an agent) is in the middle of
// something else with git.
func (e *Engine) preflight() error {
	if e.st.Pause == "user" {
		return errPaused
	}
	head, _ := e.R.Line("symbolic-ref", "-q", "HEAD")
	if head != e.branchRef() {
		if b, err := os.ReadFile(filepath.Join(e.R.GitDir, "HEAD")); head == "" && err == nil && strings.TrimSpace(string(b)) == "ref: "+e.branchRef() && e.healRef() {
			return nil
		}
		on := strings.TrimPrefix(head, "refs/heads/")
		if on == "" {
			on = "a detached commit"
		}
		return e.pause("branch", fmt.Sprintf("this folder is on %s instead of the shared branch %q. Go back with: git checkout %s", on, e.C.Branch, e.C.Branch))
	}
	for f, what := range map[string]string{"MERGE_HEAD": "merge", "rebase-merge": "rebase", "rebase-apply": "rebase", "CHERRY_PICK_HEAD": "cherry-pick", "REVERT_HEAD": "revert", "BISECT_LOG": "bisect"} {
		if _, err := os.Stat(filepath.Join(e.R.GitDir, f)); err == nil {
			return e.pause("busy", fmt.Sprintf("a git %s is in progress in this folder. Finish or abort it and sync continues by itself", what))
		}
	}
	if e.st.Pause == "branch" || e.st.Pause == "busy" {
		e.unpause()
	}
	return nil
}

func (e *Engine) Scan() Scan {
	e.scanMu.Lock()
	defer e.scanMu.Unlock()
	now := time.Now()
	sig := ""
	for _, f := range []string{filepath.Join(e.R.Root, ".gitignore"), filepath.Join(e.R.GitDir, "info", "exclude")} {
		if fi, err := os.Stat(f); err == nil {
			sig += fi.ModTime().String()
		}
	}
	if e.ignored == nil || sig != e.ignSig || now.Sub(e.ignoreAt) > 20*time.Second {
		ig := map[string]bool{}
		if out, err := e.R.Run("ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory"); err == nil {
			for _, p := range strings.Split(out, "\x00") {
				if p != "" {
					ig[strings.TrimSuffix(p, "/")] = true
				}
			}
		}
		e.ignored, e.ignoreAt, e.ignSig = ig, now, sig
	}
	return scanDir(e.R.Root, e.ignored, e.C.MaxFile)
}

func exclude(p string) string { return ":(top,exclude,literal)" + p }

func (e *Engine) tracked(paths []string) map[string]bool {
	m := map[string]bool{}
	if len(paths) == 0 {
		return m
	}
	args := append([]string{"--literal-pathspecs", "ls-files", "-z", "--"}, paths...)
	out, err := e.idx(args...)
	if err != nil {
		return m
	}
	for _, p := range strings.Split(out, "\x00") {
		m[p] = true
	}
	return m
}

func (e *Engine) isLFS(p string) bool {
	out, _ := e.R.Run("check-attr", "-z", "filter", "--", p)
	return strings.Contains(out, "\x00lfs\x00")
}

// commit records the working folder. It returns the new HEAD.
func (e *Engine) commit() (string, error) {
	if err := e.mend(); err != nil {
		return "", err
	}
	head := e.R.Rev("HEAD")
	headTree := ""
	if head != "" {
		headTree = e.R.Rev("HEAD^{tree}")
	}
	if e.readIndexTree() != head || !exists(e.index()) {
		_ = os.Remove(e.index() + ".lock")
		var err error
		if head == "" {
			_ = os.Remove(e.index())
		} else {
			if _, err = e.idx("read-tree", "--reset", head); err != nil { // damaged by a crash: start over
				_ = os.Remove(e.index())
				_, err = e.idx("read-tree", "--reset", head)
			}
		}
		if err != nil {
			_ = os.Remove(e.index())
			return head, err
		}
	}
	sc := e.Scan()
	e.left = map[string]string{}
	e.growing = false
	shared := map[string]side{} // what a commit by hand has published of a held file
	for p, h := range e.st.Held {
		if h.Shared != nil && head != "" {
			if t, _ := e.R.TreeEntry(head, p); side(t) != *h.Shared {
				shared[p] = *h.Shared
			}
		}
	}
	if len(shared) > 0 {
		if _, err := e.idxIn(e.indexInfo(shared), "update-index", "-z", "--index-info"); err != nil {
			_ = os.Remove(e.index())
			return head, err
		}
	}
	var skip []string
	for p := range e.st.Held {
		skip = append(skip, p)
	}
	// What Godot writes next to a file belongs to it.
	aside := func(p string) { skip = append(skip, p, p+".import", p+".uid") }
	for _, p := range sc.Growing {
		skip = append(skip, p)
		e.left[p], e.growing = "growing", true
	}
	for _, p := range sc.Nested {
		skip = append(skip, p)
		e.left[p] = "nested"
		if !e.tracked([]string{p})[p] {
			e.warnOnce("nested", fmt.Sprintf("%s is a separate git repository inside this project, so it is not shared. Delete %s/.git to share its files.", p, p))
		}
	}
	for _, p := range sc.Large {
		if !e.isLFS(p) {
			aside(p)
			e.left[p] = "large"
			e.warnOnce("large", fmt.Sprintf("%s is larger than %d MB, which most git hosts refuse, so it is not shared. Make it smaller, use Git LFS, or add it to .gitignore.", p, e.C.MaxFile>>20))
		}
	}
	if len(sc.Secrets) > 0 && !e.C.AllowSecrets {
		tr := e.tracked(sc.Secrets)
		for _, p := range sc.Secrets {
			if !tr[p] {
				aside(p)
				e.warnOnce("secret", fmt.Sprintf("%s looks like it holds passwords or keys, so it is not shared. Add it to .gitignore, or share it on purpose with: git add -f %q && git commit -m share", p, p))
			}
		}
	}
	if e.icase {
		if err := e.recase(); err != nil {
			return head, err
		}
	} else {
		skip = append(skip, e.caseTwins()...)
	}
	sort.Strings(skip)
	spec := "."
	for _, p := range skip {
		spec += "\x00" + exclude(p)
	}
	var addErr error
	for i := 0; i < 4; i++ {
		_, addErr = e.idxIn([]byte(spec), "add", "-A", "--ignore-errors", "--pathspec-from-file=-", "--pathspec-file-nul")
		if addErr == nil {
			break
		}
		time.Sleep(time.Duration(50*(i+1)) * time.Millisecond) // a file vanished while git looked at it
	}
	if addErr != nil {
		msg := addErr.Error()
		if strings.Contains(msg, "Permission denied") || strings.Contains(msg, "unable to index") {
			e.warnOnce("unreadable", "Some files could not be read and are not shared: "+firstLine(msg))
		} else if !strings.Contains(msg, "did not match any files") {
			_ = os.Remove(e.index())
			return head, addErr
		}
	}
	tree, err := e.idx("write-tree")
	if err != nil {
		_ = os.Remove(e.index())
		return head, err
	}
	tree = strings.TrimSpace(tree)
	if tree == headTree || head == "" && e.isEmpty(tree) {
		if e.st.Pause == "deletes" {
			e.unpause()
		}
		return head, nil
	}
	ch, err := e.R.Diff(headTree, tree)
	if err != nil {
		return head, err
	}
	if err := e.guardDeletes(headTree, ch); err != nil {
		return head, err
	}
	if old, err := e.stale(ch); err != nil {
		return head, err
	} else if old {
		return head, errDirty // again, with those files held
	}
	paths := make([]string, len(ch))
	for i, c := range ch {
		paths[i] = c.Path
	}
	if e.st.Forgot {
		return head, e.distrust(ch)
	}
	agents, intent := e.H.WhoTouched(paths)
	msg := e.message(ch, agents, intent)
	args := []string{"commit-tree", tree, "-F", "-"}
	if head != "" {
		args = append(args, "-p", head)
	}
	id, err := e.R.RunOpt(gitx.Opt{Stdin: []byte(msg), Env: e.identity()}, args...)
	if err != nil {
		return head, err
	}
	id = strings.TrimSpace(id)
	if err := e.moveHead(id, head); err != nil {
		return head, e.blocked(err)
	}
	for _, c := range ch { // the editor on this computer has to notice agents too
		if c.Status == "M" && e.H.AgentWrote(c.Path) {
			if g := e.land(c.Path, side{c.Old[0], c.Old[1]}, side{c.New[0], c.New[1]}); g > 0 {
				if err := e.save(); err != nil {
					return id, err
				}
				e.H.Wrote(c.Path, g)
			}
		}
	}
	return id, nil
}

// Entry is one step of the shared history, with the files it touched.
type Entry struct {
	ID    string   `json:"id"`
	At    int64    `json:"at"` // ms
	By    Author   `json:"by"`
	Files []string `json:"files"` // "M path"
	More  int      `json:"more,omitempty"`
}

// Recent lists the latest changes of everybody, newest first.
func (e *Engine) Recent(n int) []Entry {
	out, err := e.R.Run("log", fmt.Sprintf("-%d", n), "--no-merges", "--no-renames", "--name-status", "-z", "--format=%x01%h%x02%ct%x02%an%x02%B%x03", "HEAD")
	if err != nil {
		return nil
	}
	var es []Entry
	for _, rec := range strings.Split(out, "\x01")[1:] {
		meta, files, _ := strings.Cut(rec, "\x03")
		m := strings.SplitN(meta, "\x02", 4)
		if len(m) < 4 {
			continue
		}
		x := Entry{ID: m[0], By: parseAuthor(m[3])}
		fmt.Sscan(m[1], &x.At)
		x.At *= 1000
		if x.By.Human == "" {
			x.By.Human = m[2]
		}
		f := strings.Split(strings.Trim(files, "\x00\n"), "\x00")
		for i := 0; i+1 < len(f); i += 2 {
			if len(x.Files) < 12 {
				x.Files = append(x.Files, f[i][:1]+" "+f[i+1])
			} else {
				x.More++
			}
		}
		es = append(es, x)
	}
	return es
}

// blocked tells apart "changed meanwhile, try again" from a real obstacle.
func (e *Engine) blocked(err error) error {
	if e.unlock(err) {
		return errDirty
	}
	e.block = err
	if errors.Is(err, errDirty) {
		return err
	}
	return errDirty
}

// Growing reports whether something waits for a big file to be complete.
func (e *Engine) Growing() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.growing }

// distrust runs once after jam's own notes were lost. A file that differs from
// the shared version may be new work, or an old version that was held back. So
// an agent looks at each of them instead of one replacing the other.
func (e *Engine) distrust(ch []gitx.Change) error {
	old := map[string]side{}
	var fresh []*Conflict
	for _, c := range ch {
		if c.Status != "M" || machineMade(c.Path) {
			continue
		}
		mine, theirs := side{c.New[0], c.New[1]}, side{c.Old[0], c.Old[1]}
		x := &Conflict{ID: e.H.NewConflictID(), Path: c.Path, At: time.Now().UnixMilli(), Ours: mine, Theirs: theirs,
			Why: "jam lost its notes and cannot tell which version is newer", OursBy: Author{Human: e.C.Human}, TheirsBy: e.lastAuthor(c.Path, "HEAD", "")}
		e.st.Conflicts[x.ID] = x
		e.st.Held[c.Path] = Held{Reason: ReasonConflict, Conflict: x.ID, Shared: &theirs}
		old[c.Path] = theirs
		fresh = append(fresh, x)
	}
	e.st.Forgot = false
	if err := e.save(); err != nil {
		return err
	}
	for _, x := range fresh {
		e.writeBundle(x)
		e.H.Conflict(x, false)
	}
	if len(old) > 0 {
		if _, err := e.idxIn(e.indexInfo(old), "update-index", "-z", "--index-info"); err != nil {
			_ = os.Remove(e.index())
		}
	}
	return errDirty
}

// outside runs something slow without keeping others from jam's state. Only
// Sync moves the branch, and there is one Sync at a time.
func (e *Engine) outside(f func()) {
	e.mu.Unlock()
	defer e.mu.Lock()
	f()
}

func (e *Engine) SetHuman(n string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.C.Human = n
}

func (e *Engine) isEmpty(tree string) bool {
	out, err := e.R.Run("ls-tree", tree)
	return err == nil && out == ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		s = s[:i]
	}
	return s
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func (e *Engine) indexMark() string { return filepath.Join(e.R.JamDir, "index.of") }
func (e *Engine) readIndexTree() string {
	b, _ := os.ReadFile(e.indexMark())
	return string(b)
}

// moveHead advances the branch and leaves the user's own index matching it, so
// "git status" stays clean and nobody has to know jam was here.
func (e *Engine) moveHead(to, from string) error {
	old := from
	if old == "" {
		old = strings.Repeat("0", e.hexLen)
	}
	if _, err := e.R.Run("update-ref", "-m", "jam", e.branchRef(), to, old); err != nil {
		return err
	}
	_ = os.WriteFile(e.indexMark(), []byte(to), 0o644)
	e.shareIndex()
	return nil
}

func (e *Engine) shareIndex() {
	b, err := os.ReadFile(e.index())
	if err != nil {
		return
	}
	dst := filepath.Join(e.R.GitDir, "index")
	lock := dst + ".lock"
	for i := 0; i < 10; i++ {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			if fi, serr := os.Stat(lock); serr == nil && time.Since(fi.ModTime()) > 30*time.Minute {
				_ = os.Remove(lock) // left behind by a git that was killed
			}
			time.Sleep(30 * time.Millisecond) // git itself is using it right now
			continue
		}
		_, err = f.Write(b)
		if e2 := f.Close(); err == nil {
			err = e2
		}
		if err == nil {
			err = os.Rename(lock, dst)
		}
		if err != nil {
			os.Remove(lock)
		}
		return
	}
}

func (e *Engine) identity() []string {
	name, mail := e.R.Config("user.name"), e.R.Config("user.email")
	if name == "" {
		name = e.C.Human
	}
	if name == "" {
		name = "jam"
	}
	if mail == "" {
		mail = "jam@localhost"
	}
	return []string{"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + mail, "GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + mail}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (e *Engine) message(ch []gitx.Change, agents []string, intent string) string {
	var names []string
	for _, c := range ch {
		if len(names) == 3 {
			break
		}
		names = append(names, filepath.Base(c.Path))
	}
	s := fmt.Sprintf("jam: %s: %s", e.C.Human, strings.Join(names, ", "))
	if n := len(ch) - len(names); n > 0 {
		s += fmt.Sprintf(" and %d more", n)
	}
	s = oneLine(s) + "\n\nJam-Human: " + oneLine(e.C.Human) + "\n"
	if len(agents) > 0 {
		s += "Jam-Agent: " + oneLine(strings.Join(agents, ", ")) + "\n"
	}
	if intent = oneLine(intent); intent != "" {
		s += "Jam-Intent: " + intent + "\n"
	}
	return s
}

// guardDeletes stops a wiped folder (a wrong checkout, an rm -rf, an unplugged
// drive) from wiping everyone else's.
func (e *Engine) guardDeletes(headTree string, ch []gitx.Change) error {
	if e.allowDeletes {
		e.unpause()
		return nil
	}
	n := 0
	for _, c := range ch {
		if c.Status == "D" {
			n++
		}
	}
	if n >= 4 {
		out, err := e.R.Run("ls-tree", "-r", "--name-only", "-z", headTree)
		if err != nil {
			return err
		}
		total := strings.Count(out, "\x00")
		if adds := len(ch) - n; adds < n && (n >= 10 && n*10 >= total*4 || n*10 >= total*8) {
			_ = os.Remove(e.index())
			return e.pause("deletes", fmt.Sprintf("%d of %d files disappeared at once. Nothing was deleted for the others. If that was intended: jam resume --allow-deletes. To bring the files back: jam restore --deleted", n, total))
		}
	}
	if e.st.Pause == "deletes" {
		e.unpause()
	}
	return nil
}

// recase notices renames that only change upper and lower case, on disks that
// treat both names as the same file (macOS). Git does not see those, and Godot
// on Linux would not find the file.
func (e *Engine) recase() error {
	out, err := e.idx("ls-files", "-z")
	if err != nil || out == "" {
		return err
	}
	ps := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	known := map[string]bool{} // files and folders as they are shared
	for _, p := range ps {
		for d := p; d != "." && !known[d]; d = path.Dir(d) {
			known[d] = true
		}
	}
	type dir struct{ exact, fold map[string]string }
	dirs := map[string]*dir{}
	list := func(d string) *dir {
		if x := dirs[d]; x != nil {
			return x
		}
		x := &dir{map[string]string{}, map[string]string{}}
		es, _ := os.ReadDir(filepath.Join(e.R.Root, d))
		for _, y := range es {
			x.exact[y.Name()] = y.Name()
			x.fold[strings.ToLower(y.Name())] = y.Name()
		}
		dirs[d] = x
		return x
	}
	var gone []string
	for _, p := range ps {
		if _, held := e.st.Held[p]; held {
			continue
		}
		now := ""
		for _, part := range strings.Split(p, "/") {
			l := list(now)
			if l.exact[part] == "" {
				// A name others use for a folder of their own is not a rename.
				if r := l.fold[strings.ToLower(part)]; r != "" && !known[path.Join(now, r)] {
					part = r
				}
			}
			now = path.Join(now, part)
		}
		if now != p {
			gone = append(gone, p)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	_, err = e.idxIn([]byte(strings.Join(gone, "\x00")+"\x00"), "update-index", "-z", "--force-remove", "--stdin")
	return err
}

// caseTwins finds new files that differ from another only in upper and lower
// case. macOS cannot hold both, so they are not shared.
func (e *Engine) caseTwins() []string {
	out, err := e.R.Run("ls-files", "-z", "--others", "--exclude-standard")
	if err != nil || out == "" {
		return nil
	}
	news := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	cur, err := e.idx("ls-files", "-z")
	if err != nil {
		return nil
	}
	have := map[string]string{}
	for _, p := range strings.Split(cur, "\x00") {
		if p != "" && exists(filepath.Join(e.R.Root, p)) {
			have[strings.ToLower(p)] = p
		}
	}
	var skip []string
	for _, p := range news {
		l := strings.ToLower(p)
		if o, ok := have[l]; ok && o != p {
			skip = append(skip, p)
			e.warnOnce("case", fmt.Sprintf("%s and %s differ only in upper and lower case. A Mac cannot hold both, so %s is not shared. Rename one of them.", p, o, p))
			continue
		}
		have[l] = p
	}
	return skip
}

type Result struct {
	State     string // ok, paused, offline, error
	Text      string
	Pulled    int
	Pushed    bool
	Conflicts int
}

// Sync records local changes, brings in everyone else's, and shares the result.
func (e *Engine) Sync(network bool) Result {
	e.mu.Lock()
	defer e.mu.Unlock()
	res := Result{State: "ok"}
	fail := func(err error) Result {
		if errors.Is(err, errPaused) {
			res.State, res.Text = "paused", e.st.PauseText
			if res.Text == "" {
				res.Text = "paused by request; continue with: jam resume"
			}
			return res
		}
		res.State, res.Text = "error", err.Error()
		e.LastErr = err.Error()
		return res
	}
	defer func() { e.allowDeletes = false }()
	if network && e.C.Remote != "" {
		// Record first: work must be safe even while the network is slow.
		if e.preflight() == nil {
			_, _ = e.commit()
		}
		// Then fetch: who is around matters even while file sync is paused.
		err := e.fetch()
		if e.heal(err) { // newer versions of git notice damage here already
			err = e.fetch()
		}
		if e.NetErr = ""; err != nil {
			e.NetErr = err.Error()
		}
	}
	if err := e.preflight(); err != nil {
		if network && e.NetErr == "" {
			_ = e.push(false)
		}
		return fail(err)
	}
	e.block = nil
	for try := 0; ; try++ {
		if try == 12 {
			if e.block != nil {
				return fail(e.block)
			}
			return fail(errors.New("files keep changing too quickly to sync; trying again shortly"))
		}
		if try > 0 {
			time.Sleep(time.Duration(40*try) * time.Millisecond)
		}
		if _, err := e.commit(); err != nil {
			if errors.Is(err, errDirty) {
				continue
			}
			if errors.Is(err, errPaused) && network && e.NetErr == "" {
				_ = e.push(false)
			}
			if e.heal(err) || e.unlock(err) {
				continue
			}
			return fail(err)
		}
		if let, err := e.release(); err != nil {
			if e.heal(err) || e.unlock(err) {
				continue
			}
			return fail(err)
		} else if let { // the files just let go of are part of this sync
			if _, err := e.commit(); err != nil && !errors.Is(err, errDirty) {
				return fail(err)
			}
		}
		n, c, err := e.integrate()
		res.Pulled += n
		res.Conflicts += c
		if errors.Is(err, errDirty) {
			continue
		}
		if err != nil {
			if e.heal(err) || e.unlock(err) {
				continue
			}
			return fail(err)
		}
		e.count()
		if !network || e.C.Remote == "" || e.NetErr != "" {
			break
		}
		err = e.push(true)
		if errors.Is(err, errDirty) { // someone was faster: take theirs in and try again
			if err := e.fetch(); err != nil {
				e.NetErr = err.Error()
				break
			}
			continue
		}
		if err != nil {
			if e.heal(err) {
				continue
			}
			e.NetErr = err.Error()
			break
		}
		res.Pushed = true
		break
	}
	e.count()
	e.LastErr = ""
	if e.NetErr != "" {
		res.State, res.Text = "offline", e.NetErr
		return res
	}
	if network {
		e.LastSync = time.Now()
	}
	return res
}

func (e *Engine) count() {
	e.Ahead, e.Behind = 0, 0
	r := e.R.Rev(e.remoteRef())
	if r == "" {
		return
	}
	out, err := e.R.Run("rev-list", "--left-right", "--count", "HEAD..."+r)
	if err == nil {
		fmt.Sscan(out, &e.Ahead, &e.Behind)
	}
}

func (e *Engine) fetch() error {
	var err error
	e.outside(func() {
		_, err = e.R.RunOpt(gitx.Opt{Network: true, Timeout: 5 * time.Minute}, "-c", "http.lowSpeedLimit=100", "-c", "http.lowSpeedTime=20", "fetch", "--quiet", "--prune", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", e.C.Remote,
			"+refs/heads/"+e.C.Branch+"*:"+e.remoteRef()+"*", "+refs/jam/peers/*:refs/jam/peers/*")
	})
	if e.unlock(err) {
		e.outside(func() {
			_, err = e.R.RunOpt(gitx.Opt{Network: true, Timeout: 5 * time.Minute}, "-c", "http.lowSpeedLimit=100", "-c", "http.lowSpeedTime=20", "fetch", "--quiet", "--prune", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", e.C.Remote,
				"+refs/heads/"+e.C.Branch+"*:"+e.remoteRef()+"*", "+refs/jam/peers/*:refs/jam/peers/*")
		})
	}
	return err
}

// SetPeerState hands over what this computer wants the others to know.
func (e *Engine) SetPeerState(b []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !bytes.Equal(b, e.peerState) {
		e.peerState, e.peerDirty = b, true
	}
}

func (e *Engine) writePeerState() error {
	blob, err := e.R.HashWrite(e.peerState)
	if err != nil {
		return err
	}
	tree, err := e.R.RunOpt(gitx.Opt{Stdin: []byte("100644 blob " + blob + "\tstate.json\n")}, "mktree")
	if err != nil {
		return err
	}
	c, err := e.R.RunOpt(gitx.Opt{Env: e.identity()}, "commit-tree", strings.TrimSpace(tree), "-m", "jam: presence")
	if err != nil {
		return err
	}
	_, err = e.R.Run("update-ref", "refs/jam/self", strings.TrimSpace(c))
	return err
}

// PeerStates returns what every other computer last shared, by peer id.
func (e *Engine) PeerStates(known map[string]string) (map[string]string, map[string][]byte) {
	refs := map[string]string{}
	news := map[string][]byte{}
	out, err := e.R.Run("for-each-ref", "--format=%(refname) %(objectname)", "refs/jam/peers/")
	if err != nil {
		return known, news
	}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		ref, id, ok := strings.Cut(l, " ")
		peer := strings.TrimPrefix(ref, "refs/jam/peers/")
		if !ok || peer == e.C.PeerID {
			continue
		}
		refs[peer] = id
		if known[peer] != id {
			if b, err := e.R.Run("cat-file", "blob", id+":state.json"); err == nil && len(b) < 4<<20 {
				news[peer] = []byte(b)
			}
		}
	}
	return refs, news
}

// usesLFS looks for LFS rules in any .gitattributes of the project.
func (e *Engine) usesLFS(head string) bool {
	if e.lfsAt != head {
		_, err := e.R.Run("grep", "-q", "filter=lfs", head, "--", ":(glob)**/.gitattributes")
		e.lfs, e.lfsAt = err == nil, head
	}
	return e.lfs
}

func (e *Engine) push(files bool) error {
	var specs []string
	head := e.R.Rev("HEAD")
	remote := e.R.Rev(e.remoteRef())
	files = files && head != "" && head != remote
	if files {
		specs = append(specs, head+":"+e.branchRef())
	}
	if e.peerDirty && e.peerState != nil {
		if err := e.writePeerState(); err != nil {
			return err
		}
		specs = append(specs, "+refs/jam/self:refs/jam/peers/"+e.C.PeerID)
	}
	if len(specs) == 0 {
		return nil
	}
	args := []string{"-c", "http.lowSpeedLimit=100", "-c", "http.lowSpeedTime=30", "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no"}
	args = append(args, "--no-verify") // hooks are for humans who push now and then
	var out string
	var err error
	if files && e.usesLFS(head) {
		e.outside(func() {
			_, err = e.R.RunOpt(gitx.Opt{Network: true, Timeout: 30 * time.Minute}, "lfs", "push", e.C.Remote, e.branchRef())
		})
		if err != nil {
			return fmt.Errorf("Git LFS could not upload the big files: %s", firstRemoteLine(err.Error()))
		}
	}
	e.outside(func() {
		out, err = e.R.RunOpt(gitx.Opt{Network: true, Timeout: 10 * time.Minute}, append(append(args, e.C.Remote), specs...)...)
	})
	okFiles, okPeer := false, false
	reason := ""
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(l, "\t")
		if len(f) < 3 {
			continue
		}
		_, dst, _ := strings.Cut(f[1], ":")
		good := !strings.HasPrefix(f[0], "!")
		if dst == e.branchRef() {
			okFiles = good
			if !good {
				reason = f[2]
			}
		} else if strings.HasPrefix(dst, "refs/jam/peers/") {
			okPeer = good
			if !good && reason == "" {
				reason = f[2]
			}
		}
	}
	if okPeer {
		e.peerDirty = false
	}
	if files && okFiles {
		_, _ = e.R.Run("update-ref", e.remoteRef(), head)
		e.st.LastRemote = head
		_ = e.save()
	}
	if err == nil {
		return nil
	}
	if files && !okFiles && (strings.Contains(reason, "fetch first") || strings.Contains(reason, "non-fast-forward") ||
		strings.Contains(reason, "stale info") || strings.Contains(reason, "cannot lock ref") || strings.Contains(reason, "failed to update ref") || strings.Contains(reason, "reference already exists")) {
		return errDirty
	}
	if reason != "" {
		return fmt.Errorf("the git server refused the upload: %s. %s", reason, firstRemoteLine(err.Error()))
	}
	return err
}

func firstRemoteLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "remote:") && strings.TrimSpace(l[7:]) != "" {
			return strings.TrimSpace(l[7:])
		}
	}
	return ""
}
