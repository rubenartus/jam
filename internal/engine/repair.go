package engine

import (
	"bytes"
	"errors"
	"fmt"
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
	From string `json:"from"` // commits
	To   string `json:"to"`
	Tree string `json:"tree"` // what was being written: To, without held files
}

func (e *Engine) mend() error {
	m := e.st.Move
	if m == nil {
		return nil
	}
	head := e.R.Rev("HEAD")
	other := m.Tree
	want := m.From
	if head == m.To {
		want, other = m.Tree, m.From
	} else if head != m.From {
		e.st.Move = nil // git was used by hand since; nothing is known any more
		return e.save()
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
		now, err := e.readDisk(c.Path)
		if err != nil {
			return err
		}
		if now == w || now.ID == w.ID {
			continue
		}
		if now != o && now.ID != "" && !e.partOf(now, o) && !e.partOf(now, w) {
			continue // somebody has edited it since
		}
		if err := e.writeDisk(c.Path, w); err != nil {
			return fmt.Errorf("an update was cut off and could not be undone yet: %w", err)
		}
		e.H.Wrote(c.Path, 0)
	}
	_ = os.Remove(e.index())
	e.st.Move = nil
	return e.save()
}

// partOf reports whether a is only the beginning of b.
func (e *Engine) partOf(a, b side) bool {
	if a.ID == "" || b.ID == "" {
		return false
	}
	x, err := e.R.Blob(a.ID)
	if err != nil {
		return false
	}
	y, err := e.R.Blob(b.ID)
	if err != nil {
		return true // cannot be read, such as a file whose download failed
	}
	return len(x) < len(y) && bytes.HasPrefix(y, x)
}

var lockRe = regexp.MustCompile(`'([^']+\.lock)': File exists`)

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
	fi, serr := os.Stat(p)
	if serr != nil || time.Since(fi.ModTime()) < time.Minute || !strings.HasPrefix(p, e.R.GitDir) || filepath.Base(p) == "index.lock" {
		return false
	}
	return os.Remove(p) == nil
}

// heal deals with empty files in git's database, as a power failure leaves them.
func (e *Engine) heal(err error) bool {
	if err == nil {
		return false
	}
	t := err.Error()
	var g *gitx.Err
	if errors.As(err, &g) {
		t += g.Stderr
	}
	if !strings.Contains(t, "is empty") && !strings.Contains(t, "corrupt") && !strings.Contains(t, "bad object") && !strings.Contains(t, "unable to read") && !strings.Contains(t, "not a valid object") {
		return false
	}
	if time.Since(e.healed) < time.Minute {
		return false
	}
	e.healed = time.Now()
	n := 0
	ds, _ := filepath.Glob(filepath.Join(e.R.GitDir, "objects", "??", "*"))
	for _, f := range ds {
		if fi, err := os.Stat(f); err == nil && fi.Size() == 0 && os.Remove(f) == nil {
			n++
		}
	}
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

// healRef sets the branch back to what was last known to be shared, if it does
// not point to anything readable. The files on disk stay, so what was added
// since is recorded again.
func (e *Engine) healRef() bool {
	if e.st.LastRemote == "" {
		return false
	}
	h := e.R.Rev("HEAD^{tree}")
	if h != "" {
		if _, err := e.R.Run("ls-tree", "-r", "HEAD"); err == nil {
			return false
		}
	}
	if e.R.Rev(e.st.LastRemote+"^{tree}") == "" {
		return false
	}
	f := filepath.Join(e.R.CommonDir(), filepath.FromSlash(e.branchRef()))
	if b, err := os.ReadFile(f); err == nil && len(strings.TrimSpace(string(b))) != e.hexLen {
		_ = os.Remove(f)
	}
	if _, err := e.R.Run("update-ref", "-m", "jam: repaired", e.branchRef(), e.st.LastRemote); err != nil {
		return false
	}
	e.warnOnce("repaired", "The project's git data was damaged, probably by a power failure, and has been repaired. Your files are as they were.")
	return true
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
