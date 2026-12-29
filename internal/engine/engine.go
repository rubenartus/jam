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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"jam/internal/gitx"
)

const (
	ReasonConflict = "conflict"
	ReasonUnsaved  = "unsaved"
	ReasonOwn      = "own"   // this computer keeps a version of its own, by choice
	ReasonLocal    = "local" // not shared from here at the moment, such as a file that got too big
)

type Held struct {
	Reason   string `json:"reason"`
	Base     side   `json:"base"` // what the file on disk was derived from
	Conflict string `json:"conflict,omitempty"`
	Shared   *side  `json:"shared,omitempty"` // what everybody else has at this path
	For      string `json:"for,omitempty"`    // an unsaved scene that needs this file, which the others removed
	Twin     string `json:"twin,omitempty"`   // this disk has room for only one of the two names, and this is the other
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
	Runs       bool   `json:"runs,omitempty"`     // the file can start programs by itself
	Unshared   bool   `json:"unshared,omitempty"` // ours was never shared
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
	// Writer says who wrote what is on disk at this path now.
	Writer(path string) Writer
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

// Names on Linux are bytes and need not be valid text, but JSON only holds
// text. Such a name is written down as bytes.
func nameOut(p string) string {
	if utf8.ValidString(p) {
		return p
	}
	return "\x00" + hex.EncodeToString([]byte(p))
}

func nameIn(p string) string {
	if strings.HasPrefix(p, "\x00") {
		if b, err := hex.DecodeString(p[1:]); err == nil {
			return string(b)
		}
	}
	return p
}

func (s State) names(f func(string) string) State {
	held, behind, confs := map[string]Held{}, map[string][]Step{}, map[string]*Conflict{}
	for p, h := range s.Held {
		h.Twin = f(h.Twin)
		held[f(p)] = h
	}
	for p, b := range s.Behind {
		behind[f(p)] = b
	}
	for id, c := range s.Conflicts {
		if c != nil {
			x := *c
			x.Path = f(x.Path)
			confs[id] = &x
		}
	}
	s.Held, s.Behind, s.Conflicts = held, behind, confs
	return s
}

type stateJSON State

func (s State) MarshalJSON() ([]byte, error) { return json.Marshal(stateJSON(s.names(nameOut))) }
func (s *State) UnmarshalJSON(b []byte) error {
	var x stateJSON
	err := json.Unmarshal(b, &x)
	*s = State(x).names(nameIn)
	return err
}

type Config struct {
	Branch       string
	Remote       string // "" for local only
	Human        string
	PeerID       string
	MaxFile      int64
	AllowSecrets bool
	Quiet        time.Duration // how long a file must rest before it is shared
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
	unshared bool // the user's own index is behind the branch
	locks    map[string]seenLock
	healed   time.Time
	tidyMu   sync.Mutex
	tidied   time.Time
	left     map[string]string // paths and folders not shared from here, with why
	growing  bool              // a big file is still being written
	fresh    map[string]anonymous
	own      map[string]stamp // files as jam itself wrote them
	notedMu  sync.Mutex
	noted    map[string]agentNote // what agents wrote, stored the moment they said so
	others   map[string]stamp     // files not written by the editor, as they were then
	lfsAt    string
	lfs      bool
	scanMu   sync.Mutex
	ignored  map[string]bool
	ignoreAt time.Time
	ignSig   string
	icase    bool
	seen     map[string]seen
	restless map[string]bool // young files in the last commit
	sly      map[string]bool // changed behind git's back
	twinsAt  string
	pass     int
	lfsReady bool
	lfsAsked time.Time

	alone     bool      // no git of an earlier jam is at work any more
	busySince time.Time // since when begin has been waiting for that
	trusted   bool      // the index was made by this process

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
	r.Busy = filepath.Join(r.JamDir, "busy")
	e := &Engine{R: r, C: c, H: h, warn: map[string]bool{}, hexLen: 40, seen: map[string]seen{}, sly: map[string]bool{}}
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
			e.st.Gen = time.Now().UnixMilli() // numbers an editor has acknowledged must not come again
			_ = e.save()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err // too many open files, a sick disk: these notes are not lost
	} else if exists(e.stateFile() + ".prev") {
		e.st.Forgot = true
		e.st.Gen = time.Now().UnixMilli()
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
	b, err := os.ReadFile(f)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err // or what the user keeps private would be written over, and shared
	}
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
		if err := WriteDurable(e.stateFile(), b, 0o644); err != nil {
			return err
		}
		e.saved = b
	}
	return nil
}

// WriteDurable is WriteAtomic for what must still be there after a power failure.
func WriteDurable(p string, b []byte, mode os.FileMode) error { return writeAtomic(p, b, mode, true) }

func WriteAtomic(p string, b []byte, mode os.FileMode) error { return writeAtomic(p, b, mode, false) }

// step lets tests stop the program between the parts of a file write.
var step = func(what string) {}

func writeAtomic(p string, b []byte, mode os.FileMode, sync bool) error {
	f, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".jam-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if err == nil && sync {
		if err = f.Sync(); err == nil {
			flushed(p)
		}
	}
	if e := f.Chmod(mode); err == nil {
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	step("written")
	if err == nil {
		err = os.Rename(tmp, p)
	}
	step("renamed")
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
	s.Behind = map[string][]Step{}
	for k, v := range e.st.Behind {
		s.Behind[k] = v
	}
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

// begin waits, once after every start, for a git that an earlier jam had
// started before it was killed. That one may still change files, the branch or
// the index, and it may have heard only half of what it was told, such as which
// files to leave out. So its index is not used either: see commit.
//
// The wait has an end. Something git had started, such as a filter or a helper
// that stays in the background, can hold the lock for as long as it lives.
func (e *Engine) begin() error {
	for i := 0; !e.alone; i++ {
		ok, err := e.R.Idle()
		if err != nil {
			return err
		}
		if e.alone = ok; ok {
			break
		}
		if e.busySince.IsZero() {
			e.busySince = now()
		}
		if now().Sub(e.busySince) > 2*time.Minute {
			e.alone = true
			break
		}
		if i == 100 {
			return errors.New("jam was stopped in the middle of its work, and git is still busy with it. Sync goes on by itself when that is done, in two minutes at the latest")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

func (e *Engine) index() string { return filepath.Join(e.R.JamDir, "index") }
func (e *Engine) idx(args ...string) (string, error) {
	return e.idxIn(nil, args...)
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
	head, err := e.R.Line("symbolic-ref", "-q", "HEAD")
	if head != e.branchRef() {
		if b, ferr := os.ReadFile(filepath.Join(e.R.GitDir, "HEAD")); head == "" && ferr == nil && strings.TrimSpace(string(b)) == "ref: "+e.branchRef() {
			if e.healRef() {
				return nil
			}
			return err // git could not run; the folder is on the right branch
		} else if err != nil && gitx.Code(err) != 1 && ferr != nil {
			return ferr // it cannot be read just now, which says nothing about the branch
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
	// git stash pop and git merge --squash leave conflict markers behind
	// without saying that anything is in progress.
	if out, err := e.R.Run("ls-files", "--unmerged", "-z"); err == nil && out != "" {
		_, p, _ := strings.Cut(strings.SplitN(out, "\x00", 2)[0], "\t")
		return e.pause("busy", fmt.Sprintf("git could not combine %s by itself and has probably left conflict markers in it. Correct the file, then run: git add %q. Sync continues by itself", p, p))
	}
	if e.st.Pause == "branch" || e.st.Pause == "busy" {
		e.unpause()
	}
	return nil
}

// gitMark notices git at work by hand in this folder. Git changes the files
// first and says what it did last, so anything read meanwhile may be half of
// one state and half of another. Every such command writes git's index, and
// holds a lock on it until it is done.
func (e *Engine) gitMark() (string, error) {
	f := filepath.Join(e.R.GitDir, "index")
	if exists(f+".lock") && !e.abandoned(f+".lock", 2*time.Minute) { // older: git was killed, or waits for a human
		e.block = errors.New("git is at work in this folder. Sync continues by itself when it is done")
		return "", errDirty
	}
	fi, err := os.Stat(f)
	if err != nil {
		return "", nil
	}
	_, ino := statExtra(fi)
	return fmt.Sprint(fi.ModTime().UnixNano(), fi.Size(), ino), nil
}

// undisturbed says whether nobody has used git here since mark was taken.
func (e *Engine) undisturbed(mark string) error {
	now, err := e.gitMark()
	if err != nil {
		return err
	}
	if now == mark {
		if b, err := os.ReadFile(filepath.Join(e.R.GitDir, "HEAD")); err == nil && strings.TrimSpace(string(b)) == "ref: "+e.branchRef() {
			return nil
		}
		if head, _ := e.R.Line("symbolic-ref", "-q", "HEAD"); head == e.branchRef() {
			return nil
		}
	}
	return errDirty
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
	e.pass++
	s := scanDir(e.R.Root, e.ignored, e.C.MaxFile, e.young)
	s.Young = append(s.Young, e.vanished()...)
	return s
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
	begun := time.Now()
	if err := e.mend(); err != nil {
		return "", err
	}
	if err := e.settle(); err != nil {
		return "", err
	}
	mark, err := e.gitMark()
	if err != nil {
		return "", err
	}
	head, err := e.R.Find("HEAD")
	if err != nil {
		return "", err
	}
	headTree := ""
	if head != "" {
		if headTree, err = e.R.Find("HEAD^{tree}"); err != nil {
			return head, err
		}
	}
	if mark := e.readIndexTree(); mark != head || !e.trusted || !exists(e.index()) {
		if mark != head && mark != "" && head != "" {
			// A crash right after the branch moved leaves the user's index as it
			// was before, and the next "git commit" by hand would undo the rest.
			if _, err := e.R.Run("diff-index", "--cached", "--quiet", mark, "--"); gitx.Code(err) != 1 {
				e.unshared = true
			}
		}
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
		e.trusted = true
	}
	for _, c := range e.st.Conflicts { // cut off before they were written, or cleaned away
		if !exists(e.BundleDir(c.ID)) {
			e.writeBundle(c)
		}
	}
	if head != "" && e.usesLFS(head) {
		e.hasLFS()
	}
	if err := e.holdTwins(head); err != nil {
		return head, err
	}
	if id, err := e.keepAgents(head); err != nil {
		return head, err
	} else if id != head {
		return id, errDirty // again, now with the editor's version
	}
	sc := e.Scan()
	if err := e.recheck(); err != nil {
		_ = os.Remove(e.index())
		return head, err
	}
	e.left = map[string]string{}
	e.growing = false
	e.restless = map[string]bool{}
	for _, p := range sc.Young {
		e.restless[p] = true
	}
	shared := map[string]side{} // what a commit by hand has published of a held file
	for p, h := range e.st.Held {
		if h.Shared != nil && head != "" {
			t, err := e.R.EntryAt(head, p)
			if err != nil {
				return head, err
			}
			if side(t) != *h.Shared {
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
	for p, h := range e.st.Held {
		skip = append(skip, p)
		if h.Twin != "" {
			skip = append(skip, h.Twin)
		}
	}
	// What Godot writes next to a file belongs to it.
	aside := func(p string) { skip = append(skip, p, p+".import", p+".uid") }
	for _, p := range sc.Odd {
		skip = append(skip, p)
		e.left[p] = "odd"
		if e.tracked([]string{p})[p] {
			e.warnOnce("odd", fmt.Sprintf("%s is a pipe, socket or device here, but a normal file for the others. It is left as it is on both sides.", p))
		}
	}
	for _, p := range sc.Cloud {
		real := path.Join(path.Dir(p), strings.TrimSuffix(path.Base(p)[1:], ".icloud"))
		skip = append(skip, p, real)
		e.left[real] = "cloud"
		e.warnOnce("cloud", fmt.Sprintf("%s is only in iCloud at the moment, so jam leaves it alone. Turn on Keep Downloaded for the project folder in Finder, or move the project out of iCloud.", real))
	}
	for _, p := range sc.Growing {
		skip = append(skip, p)
		e.left[p], e.growing = "growing", true
	}
	for p := range e.doubtful() {
		if _, held := e.st.Held[p]; !held && e.asking(p) {
			skip = append(skip, p)
			e.left[p], e.growing = "asking", true
		}
	}
	for _, p := range sc.Nested {
		skip = append(skip, p)
		e.left[p] = "nested"
		if !e.tracked([]string{p})[p] {
			e.warnOnce("nested", fmt.Sprintf("%s is a separate git repository inside this project, so it is not shared. Delete %s/.git to share its files.", p, p))
		}
	}
	for _, p := range sc.Large {
		if !e.isLFS(p) || !e.hasLFS() {
			aside(p)
			e.left[p], e.left[p+".import"], e.left[p+".uid"] = "large", "large", "large"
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
		if addErr != nil && strings.Contains(addErr.Error(), "paths are ignored by one of your") && !strings.Contains(addErr.Error(), "error: ") {
			addErr = nil // a held file in an ignored folder; everything else was added
		}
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
	if err := e.addTwins(); err != nil {
		_ = os.Remove(e.index())
		return head, err
	}
	tree, err := e.idx("write-tree")
	if err != nil {
		_ = os.Remove(e.index())
		return head, err
	}
	tree = strings.TrimSpace(tree)
	if tree, err = e.putBack(headTree, tree, sc.Young); err != nil {
		_ = os.Remove(e.index())
		return head, err
	}
	if tree == headTree {
		if e.st.Pause == "deletes" {
			e.unpause()
		}
		if e.unshared {
			e.unshared = !e.shareIndex()
		}
		return head, nil
	}
	if err := e.undisturbed(mark); err != nil {
		return head, err
	}
	ch, err := e.R.Diff(headTree, tree)
	if err != nil {
		return head, err
	}
	if len(ch) == 0 { // an empty folder, before the first files
		return head, nil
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
	if err := e.undisturbed(mark); err != nil {
		return head, err
	}
	// The editor on this computer has to notice agents too. That it still has
	// the older version is noted before the branch moves: if jam died in between,
	// its next save would undo what the agent did.
	landed := map[string]int64{}
	was := e.st.Behind
	e.st.Behind = map[string][]Step{}
	for p, l := range was {
		e.st.Behind[p] = append([]Step{}, l...)
	}
	for _, c := range ch {
		if c.Status == "M" && e.foreign(c.Path) {
			if g := e.land(c.Path, side{c.Old[0], c.Old[1]}, side{c.New[0], c.New[1]}); g > 0 {
				landed[c.Path] = g
			}
		} else if c.Status == "M" && !e.isOwn(c.Path) {
			e.note(c.Path, side{c.Old[0], c.Old[1]}, side{c.New[0], c.New[1]})
		}
	}
	if len(landed) > 0 {
		err = e.save()
	}
	if err == nil {
		if err = e.moveHead(id, head); err != nil {
			err = e.blocked(err)
		}
	}
	if err != nil {
		e.st.Behind = was
		return head, err
	}
	for p, g := range landed {
		e.H.Wrote(p, g)
	}
	e.others = nil
	e.forgetAgents(paths, begun)
	return id, nil
}

// putBack takes changes out of the index that must not be shared yet, and
// returns the tree without them. They stay on disk.
func (e *Engine) putBack(headTree, tree string, young []string) (string, error) {
	if tree == headTree && len(e.st.Held) == 0 {
		return tree, nil
	}
	ch, err := e.R.Diff(headTree, tree)
	if err != nil {
		return "", err
	}
	old := map[string]side{}
	was := map[string]side{}
	var ps []string
	for _, c := range ch {
		was[c.Path] = side{c.Old[0], c.Old[1]}
		ps = append(ps, c.Path)
	}
	for _, p := range e.unripe(ch, young) {
		old[p] = was[p]
		e.left[p], e.growing = "growing", true
	}
	for p, h := range e.st.Held {
		if h.Reason == ReasonLocal {
			ps = append(ps, p)
		}
	}
	for _, p := range e.lfsMissing(tree, ps) {
		if _, changed := was[p]; changed {
			old[p] = was[p]
		}
		e.left[p] = "lfs"
	}
	if len(old) == 0 {
		return tree, nil
	}
	if _, err := e.idxIn(e.indexInfo(old), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	t, err := e.idx("write-tree")
	return strings.TrimSpace(t), err
}

// lfsMissing returns those of the paths that Git LFS has to handle, if it is
// not installed here. Without it git would share the whole big file, or put a
// little text file where a picture should be.
func (e *Engine) lfsMissing(tree string, ps []string) (hit []string) {
	if len(ps) == 0 || !e.usesLFS(tree) || e.hasLFS() {
		return nil
	}
	tmp := filepath.Join(e.R.JamDir, "index.attr")
	defer os.Remove(tmp)
	env := []string{"GIT_INDEX_FILE=" + tmp}
	if _, err := e.R.RunOpt(gitx.Opt{Env: env}, "read-tree", tree); err != nil {
		return nil
	}
	out, err := e.R.RunOpt(gitx.Opt{Env: env, Stdin: []byte(strings.Join(ps, "\x00") + "\x00")}, "check-attr", "--cached", "-z", "--stdin", "filter")
	if err != nil {
		return nil
	}
	f := strings.Split(out, "\x00")
	for i := 0; i+2 < len(f); i += 3 {
		if f[i+2] == "lfs" {
			hit = append(hit, f[i])
		}
	}
	if len(hit) > 0 {
		e.warnOnce("lfs", fmt.Sprintf("This project keeps big files such as %s in Git LFS, which is not set up on this computer. Those files are neither sent nor updated here. Install git-lfs, then run: git lfs install && git lfs pull", hit[0]))
	}
	return hit
}

func (e *Engine) hasLFS() bool {
	wait := 10 * time.Second
	if e.lfsReady {
		wait = 10 * time.Minute
	}
	if time.Since(e.lfsAsked) > wait {
		e.R.Always()
		_, err := e.R.Run("lfs", "version")
		e.lfsReady = err == nil && (e.R.Config("filter.lfs.process") != "" || e.R.Config("filter.lfs.clean") != "")
		e.lfsAsked = time.Now()
		if e.lfsReady {
			e.R.Always()
		} else { // settings may be left from an earlier installation: every git add would fail
			e.R.Always("-c", "filter.lfs.process=", "-c", "filter.lfs.clean=", "-c", "filter.lfs.smudge=", "-c", "filter.lfs.required=false")
		}
	}
	return e.lfsReady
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
	out, err := e.R.RunOpt(gitx.Opt{Timeout: 5 * time.Second}, "log", fmt.Sprintf("-%d", n), "--no-merges", "--no-renames", "--name-status", "-z", "--format="+sepRec+"%h"+sepField+"%ct"+sepField+"%an"+sepField+"%B"+sepEnd, "HEAD")
	if err != nil {
		return nil
	}
	var es []Entry
	for _, rec := range strings.Split(out, sepRec)[1:] {
		meta, files, _ := strings.Cut(rec, sepEnd)
		m := strings.SplitN(meta, sepField, 4)
		if len(m) < 4 {
			continue
		}
		x := Entry{ID: m[0], By: parseAuthor(m[3])}
		fmt.Sscan(m[1], &x.At)
		x.At *= 1000
		if x.By.Human == "" {
			x.By.Human = plain(m[2])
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

// Growing reports whether something waits for a file to be complete.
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
			Why: "jam lost its notes and cannot tell which version is newer", Runs: runsByItself(c.Path, theirs.Mode), Unshared: e.notForSharing(c.Path), OursBy: Author{Human: e.C.Human}, TheirsBy: e.lastAuthor(c.Path, "HEAD", "")}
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
	e.unshared = !e.shareIndex()
	_ = os.WriteFile(e.indexMark(), []byte(to), 0o644)
	return nil
}

func (e *Engine) shareIndex() bool {
	b, err := os.ReadFile(e.index())
	if err != nil {
		return true // it is made anew from the branch, and shared with the next change
	}
	dst := filepath.Join(e.R.GitDir, "index")
	lock := dst + ".lock"
	for i := 0; i < 10; i++ {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			if e.abandoned(lock, 30*time.Minute) {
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
		return err == nil
	}
	return false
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
	if err := e.begin(); err != nil {
		return fail(err)
	}
	if _, err := os.Stat(e.R.GitDir); err != nil {
		return fail(fmt.Errorf("the project folder %s is not there. If you moved it, run jam in its new place. If it is on another disk, connect that", e.R.Root))
	}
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
			if err := e.preflight(); err != nil {
				return fail(err)
			}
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
			if errors.Is(err, errPaused) && network && e.NetErr == "" {
				_ = e.push(false) // the others should know, and talk about it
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
		e.tidy()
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

const maxPeers = 500

// PeerStates returns what every other computer last shared, by peer id.
func (e *Engine) PeerStates(known map[string]string) (map[string]string, map[string][]byte) {
	refs := map[string]string{}
	news := map[string][]byte{}
	out, err := e.R.Run("for-each-ref", "--format=%(refname) %(objectname)", "refs/jam/peers/")
	if err != nil {
		return known, news
	}
	ls := strings.Split(strings.TrimSpace(out), "\n")
	// Anybody can add thousands. Who is known already goes first.
	sort.SliceStable(ls, func(i, j int) bool {
		k := func(l string) bool {
			r, _, _ := strings.Cut(l, " ")
			return known[strings.TrimPrefix(r, "refs/jam/peers/")] != ""
		}
		return k(ls[i]) && !k(ls[j])
	})
	for _, l := range ls {
		ref, id, ok := strings.Cut(l, " ")
		peer := strings.TrimPrefix(ref, "refs/jam/peers/")
		if !ok || peer == e.C.PeerID || len(peer) > 100 {
			continue
		}
		if len(refs) == maxPeers {
			e.warnOnce("peers", fmt.Sprintf("More than %d computers are registered in this repository; the others are ignored. See: git ls-remote %s 'refs/jam/peers/*'", maxPeers, e.C.Remote))
			break
		}
		refs[peer] = id
		if known[peer] != id {
			if b, err := e.R.PeerState(id); err == nil {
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
	head, err := e.R.Find("HEAD")
	if err != nil {
		return err
	}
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
	if files && e.usesLFS(head) && e.hasLFS() {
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
	if damaged(err) { // here, not on the server
		return err
	}
	if m := tooBig.FindString(err.Error()); m != "" {
		return fmt.Errorf("the git server refused the upload: %s. That file was committed by hand. To take it out again: git reset --soft %s   Your files stay as they are, and jam then shares everything but this one", m, e.remoteRef())
	}
	if reason != "" {
		return fmt.Errorf("the git server refused the upload: %s. %s", reason, firstRemoteLine(err.Error()))
	}
	return err
}

// tooBig is what GitHub and GitLab say about files over their limit.
var tooBig = regexp.MustCompile(`(?i)file \S.* is [0-9.]+ ?MB; this (is larger than|exceeds) [^.\n]*`)

func firstRemoteLine(s string) string {
	for _, l := range strings.Split(strings.TrimPrefix(s, "git push: "), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "remote:") && strings.TrimSpace(l[7:]) != "" {
			return strings.TrimSpace(l[7:])
		}
	}
	return ""
}
