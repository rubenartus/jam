package engine

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"jam/internal/gitx"
)

// move is written down before the working folder is changed and removed after.
// If it is still there, the change was cut off: by a full disk, a failed
// download or a crash. What is half done then must not pass for somebody's work.
type move struct {
	From string   `json:"from"` // commits; From is empty for the very first files
	To   string   `json:"to"`
	Tree string   `json:"tree"`           // what was being written: To, without held files
	Held []string `json:"held,omitempty"` // files that are held only because of this move
}

func (e *Engine) mend() error {
	if err := e.rescue(); err != nil {
		return err
	}
	m := e.st.Move
	if m == nil {
		return nil
	}
	head, err := e.R.Find("HEAD")
	if err != nil {
		return err
	}
	want, other, known := m.From, m.Tree, true
	switch head {
	case m.To:
		want, other = m.Tree, m.From
	case m.From:
		// It will be done again, and then finds out anew what has to wait.
		for _, p := range m.Held {
			e.letGo(p)
		}
	default:
		known = false // git was used by hand since, or its data was repaired
	}
	ch, err := e.R.Diff(want, other)
	if err != nil {
		return err
	}
	for _, c := range ch {
		w, o := side{c.Old[0], c.Old[1]}, side{c.New[0], c.New[1]}
		if _, held := e.st.Held[c.Path]; held {
			continue
		}
		now, at, err := e.readDiskAt(c.Path)
		if err != nil {
			return err
		}
		if now == w || now.ID == w.ID {
			continue
		}
		if now.ID != "" && now != o {
			mine, err := e.partOf(now, w)
			if err != nil {
				return err
			}
			if half, err := e.partOf(now, o); err != nil {
				return err
			} else if !half && !mine {
				continue // somebody has edited it since
			}
			if mine { // or somebody has shortened it since
				e.keep(c.Path, now)
			}
		} else if !known {
			if now.ID != "" {
				continue
			}
			if t, err := e.R.EntryAt(head, c.Path); err != nil {
				return err
			} else if t.ID == "" {
				continue
			}
		}
		if _, err := e.writeDisk(c.Path, w, at); err != nil {
			return fmt.Errorf("an update was cut off and could not be undone yet: %w", err)
		}
		e.H.Wrote(c.Path, 0)
	}
	if head == m.To {
		if err := e.noteShared(head); err != nil {
			return err
		}
	}
	_ = os.Remove(e.index())
	e.st.Move = nil
	return e.save()
}

// letGo forgets that a file is held, together with its conflict.
func (e *Engine) letGo(p string) {
	if h, ok := e.st.Held[p]; ok && h.Conflict != "" {
		delete(e.st.Conflicts, h.Conflict)
		_ = os.RemoveAll(e.BundleDir(h.Conflict))
	}
	delete(e.st.Held, p)
}

// rescue looks through what an update that was cut off had taken out of the
// project. An edit made at that very moment may be in there and nowhere else.
func (e *Engine) rescue() error {
	for _, base := range []string{e.R.JamDir, filepath.Join(e.R.Root, ".jam", "local")} {
		dir := filepath.Join(base, "incoming")
		if !exists(dir) {
			continue
		}
		// While files are still being prepared, nothing has been taken out.
		ready := filepath.Join(dir, "ready")
		err := filepath.WalkDir(ready, func(f string, d os.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			p := strings.TrimPrefix(f, ready+"/")
			if n, q, ok := strings.Cut(p, "/"); ok && strings.HasPrefix(n, oldDir) {
				p = q
			}
			id, err := e.R.Line("hash-object", "--path="+p, "--", f)
			if err != nil {
				return err
			}
			if have, err := e.R.Find(id + "^{blob}"); err != nil || have != "" {
				return err // recorded, or one that has just arrived
			}
			to, err := e.keepAs(p)
			if err != nil {
				return err
			}
			if err := os.Rename(f, to); err != nil {
				return err
			}
			e.H.Warn("kept", fmt.Sprintf("An update was cut off while %s was being saved. That version is in %s", p, e.rel(to)))
			return nil
		})
		if err != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) rel(f string) string {
	r, _ := filepath.Rel(e.R.Root, f)
	return filepath.ToSlash(r)
}

// keep puts a version that is about to be replaced and may be in no commit
// where its owner can find it.
func (e *Engine) keep(p string, s side) string {
	b, err := e.R.Blob(s.ID)
	if err != nil || len(b) == 0 {
		return ""
	}
	f, err := e.keepAs(p)
	if err != nil || WriteAtomic(f, b, 0o600) != nil {
		return ""
	}
	return e.rel(f)
}

// partOf reports whether a is only the beginning of one of the others. A
// computer that lost power can leave zeros where the rest should be.
func (e *Engine) partOf(a side, others ...side) (bool, error) {
	x, err := e.R.Blob(a.ID)
	if err != nil {
		return false, err
	}
	cut := bytes.TrimRight(x, "\x00")
	for _, b := range others {
		if b.ID == "" {
			continue
		}
		y, err := e.R.Blob(b.ID)
		if err != nil {
			if damaged(err) && !e.healed.IsZero() {
				continue // it cannot be had again; better keep what is there
			}
			return false, err
		}
		if len(x) <= len(y) && len(cut) < len(y) && bytes.HasPrefix(y, cut) {
			return true, nil
		}
	}
	return false, nil
}

var lockRe = regexp.MustCompile(`'([^']+\.lock)': File exists`)

type seenLock struct{ made, seen time.Time }

// abandoned says whether a lock file is older than limit. The clock of a
// computer can jump, so a lock that was watched for that long counts too.
func (e *Engine) abandoned(p string, limit time.Duration) bool {
	fi, err := os.Stat(p)
	if err != nil {
		delete(e.locks, p)
		return false
	}
	l, ok := e.locks[p]
	if !ok || !l.made.Equal(fi.ModTime()) {
		if e.locks == nil {
			e.locks = map[string]seenLock{}
		}
		l = seenLock{fi.ModTime(), now()}
		e.locks[p] = l
	}
	return time.Since(l.made) > limit || now().Sub(l.seen) > limit
}

var now = time.Now // for tests

// unlock removes a lock that a killed git left behind. Git holds these for
// moments only, so one that is a minute old belongs to nobody.
func (e *Engine) unlock(err error) bool {
	if err == nil {
		return false
	}
	m := lockRe.FindStringSubmatch(err.Error())
	if m == nil {
		var g *gitx.Err
		if errors.As(err, &g) {
			m = lockRe.FindStringSubmatch(g.Stderr)
		}
	}
	if m == nil {
		return false
	}
	p := m[1]
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.R.Root, p)
	}
	if !e.abandoned(p, time.Minute) || !strings.HasPrefix(p, e.R.GitDir) || filepath.Base(p) == "index.lock" {
		return false
	}
	return os.Remove(p) == nil
}

// damaged says whether git complains about its database.
func damaged(err error) bool {
	if err == nil {
		return false
	}
	t := err.Error()
	var g *gitx.Err
	if errors.As(err, &g) {
		t += g.Stderr
	}
	return damageRe.MatchString(remoteRe.ReplaceAllString(t, ""))
}

var remoteRe = regexp.MustCompile(`(?m)^remote:.*$`) // what the server says is about its own
var damageRe = regexp.MustCompile(`is empty|corrupt|bad (tree )?object|failed to unpack tree|unable to (read|unpack)|not a valid object|Could not read [0-9a-f]{40}`)

// heal deals with empty files in git's database, as a power failure leaves them.
func (e *Engine) heal(err error) bool {
	if !damaged(err) {
		return false
	}
	if time.Since(e.healed) < time.Minute {
		return false
	}
	e.healed = time.Now()
	n := 0
	ds, _ := filepath.Glob(filepath.Join(e.R.CommonDir(), "objects", "??", "*"))
	e.outside(func() {
		for _, f := range ds {
			if e.badObject(f) && os.Remove(f) == nil {
				n++
			}
		}
	})
	if e.C.Remote != "" {
		// What was shared before can be had again.
		e.outside(func() {
			_, _ = e.R.RunOpt(gitx.Opt{Network: true, Timeout: 30 * time.Minute}, "fetch", "--quiet", "--refetch", "--no-tags", "--no-write-fetch-head", e.C.Remote, "+refs/heads/"+e.C.Branch+":"+e.remoteRef())
		})
		n++
	}
	if e.healRef() {
		n++
	}
	_ = os.Remove(e.index())
	return n > 0
}

// badObject says whether a file in git's database does not hold what its name
// promises. Git would never write it again, because it seems to be there.
func (e *Engine) badObject(f string) bool {
	name := filepath.Base(filepath.Dir(f)) + filepath.Base(f)
	if len(name) != e.hexLen {
		return false
	}
	r, err := os.Open(f)
	if err != nil {
		return false
	}
	defer r.Close()
	h := sha1.New()
	if e.hexLen == 64 {
		h = sha256.New()
	}
	z, err := zlib.NewReader(bufio.NewReader(r))
	if err == nil {
		_, err = io.Copy(h, z)
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return false // the disk could not read it now
	}
	return err != nil || hex.EncodeToString(h.Sum(nil)) != name
}

// whole says whether a commit and all that was never shared before it is there.
func (e *Engine) whole(c string) (bool, error) {
	args := []string{"rev-list", "--objects", "--quiet", c}
	if e.st.LastRemote != "" && e.R.Rev(e.st.LastRemote+"^{tree}") != "" {
		args = append(args, "^"+e.st.LastRemote)
	}
	_, err := e.R.RunOpt(gitx.Opt{Timeout: 10 * time.Minute}, args...)
	if gitx.Code(err) < 0 {
		return false, err
	}
	return err == nil, nil
}

// lastWhole finds the newest state of the branch that is still complete.
func (e *Engine) lastWhole() string {
	b, _ := os.ReadFile(filepath.Join(e.R.CommonDir(), "logs", filepath.FromSlash(e.branchRef())))
	ls := strings.Split(string(b), "\n")
	for i, n := len(ls)-1, 0; i >= 0 && n < 200; i-- {
		f := strings.Fields(ls[i])
		if len(f) < 2 || len(f[1]) != e.hexLen {
			continue
		}
		n++
		if e.st.LastRemote != "" && e.R.IsAncestor(f[1], e.st.LastRemote) {
			break
		}
		if ok, err := e.whole(f[1]); err != nil {
			return ""
		} else if ok {
			return f[1]
		}
	}
	return e.st.LastRemote
}

// healRef sets the branch back to its newest complete state, if it does not
// point to one. The files on disk stay, so what was added since is recorded
// again.
func (e *Engine) healRef() bool {
	h, err := e.R.Find("HEAD^{tree}")
	if err != nil && !damaged(err) {
		return false // git could not run just now
	}
	if h != "" {
		if _, err := e.R.Run("ls-tree", "-r", "HEAD"); err == nil || gitx.Code(err) < 0 {
			if ok, err := e.whole("HEAD"); ok || err != nil {
				return false
			}
		}
	}
	good := e.lastWhole()
	if good == "" || e.R.Rev(good+"^{tree}") == "" {
		return false
	}
	f := filepath.Join(e.R.CommonDir(), filepath.FromSlash(e.branchRef()))
	if b, err := os.ReadFile(f); err == nil && len(strings.TrimSpace(string(b))) != e.hexLen {
		_ = os.Remove(f)
	}
	if _, err := e.R.Run("update-ref", "-m", "jam: repaired", e.branchRef(), good); err != nil {
		return false
	}
	e.warnOnce("repaired", "The project's git data was damaged, probably by a power failure, and has been repaired. Your files are as they were.")
	return true
}

// looseMax is how many of the 256 folders' share of single objects is fine.
var looseMax = 27 // about 7000 in all, as in git gc --auto

// tidy packs the many small files that a long jam leaves in git's database.
// It never deletes a version, not even one that no commit has.
func (e *Engine) tidy() (busy chan struct{}) {
	if now().Sub(e.tidied) < time.Hour || !e.tidyMu.TryLock() {
		return nil
	}
	e.tidied = now()
	dir := filepath.Join(e.R.CommonDir(), "objects")
	if l, _ := os.ReadDir(filepath.Join(dir, "17")); len(l) <= looseMax {
		e.tidyMu.Unlock()
		return nil
	}
	busy = make(chan struct{})
	go func() { // this can take a minute, and nobody has to wait for it
		defer close(busy)
		defer e.tidyMu.Unlock()
		if fi, err := os.Stat(filepath.Join(dir, "maintenance.lock")); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
			_ = os.Remove(filepath.Join(dir, "maintenance.lock")) // from a git that was killed
		}
		o := gitx.Opt{Timeout: 30 * time.Minute, Apart: true}
		if _, err := e.R.RunOpt(o, "-c", "pack.threads=1", "maintenance", "run", "--quiet", "--task=loose-objects"); err == nil {
			_, _ = e.R.RunOpt(o, "prune-packed", "--quiet")
		}
	}()
	return busy
}

// aside moves a file out of the way that cannot stay at its path, because it
// is a folder for everybody else (or the other way round).
func (e *Engine) moveAside(p string, h Held) error {
	mine, err := e.readDisk(p)
	if err != nil {
		return err
	}
	if h.Conflict != "" {
		delete(e.st.Conflicts, h.Conflict)
		_ = os.RemoveAll(e.BundleDir(h.Conflict))
	}
	c := &Conflict{ID: e.H.NewConflictID(), Path: p, At: time.Now().UnixMilli(), Base: h.Base, Ours: mine, Structural: true,
		Why: "a file on one side is a folder on the other; the shared version was kept", OursBy: Author{Human: e.C.Human}}
	e.st.Conflicts[c.ID] = c
	delete(e.st.Held, p)
	e.writeBundle(c)
	if err := e.save(); err != nil {
		return err
	}
	if err := os.Remove(e.disk(p)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	e.H.Conflict(c, false)
	return nil
}
