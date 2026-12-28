package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"jam/internal/gitx"
)

// integrate brings the shared branch into this folder.
func (e *Engine) integrate() (pulled, conflicts int, err error) {
	remote := e.R.Rev(e.remoteRef())
	if remote == "" {
		e.st.LastRemote = ""
		return 0, 0, nil
	}
	if e.st.LastRemote != "" && e.st.LastRemote != remote && !e.acceptRemote && !e.R.IsAncestor(e.st.LastRemote, remote) {
		return 0, 0, e.pause("rewritten", "someone rewrote the history of the shared branch (a force push). To take the new history in anyway: jam resume --accept-remote")
	}
	if e.st.Pause == "rewritten" {
		e.unpause()
	}
	head := e.R.Rev("HEAD")
	if head == remote || head != "" && e.R.IsAncestor(remote, head) {
		e.st.LastRemote = remote
		return 0, 0, nil
	}
	target := remote
	var confs []rawConflict
	if head != "" && !e.R.IsAncestor(head, remote) {
		var tree string
		if tree, confs, err = e.mergeCommits(head, remote); err != nil {
			return 0, 0, err
		}
		id, err := e.R.RunOpt(gitx.Opt{Env: e.identity()}, "commit-tree", tree, "-p", head, "-p", remote, "-m", "jam: merge for "+oneLine(e.C.Human))
		if err != nil {
			return 0, 0, err
		}
		target = strings.TrimSpace(id)
	}
	in := e.incoming(head, target, remote)
	fresh := map[string]*Conflict{}
	for _, rc := range confs {
		c := &Conflict{ID: e.H.NewConflictID(), Path: rc.Path, Why: rc.Why, At: time.Now().UnixMilli(),
			Base: rc.Base, Ours: rc.Ours, Theirs: rc.Theirs, Structural: rc.Structural}
		c.OursBy = e.lastAuthor(rc.Path, head, remote)
		c.TheirsBy = e.lastAuthor(rc.Path, remote, head)
		fresh[rc.Path] = c
	}
	if err := e.apply(head, target, fresh); err != nil {
		return 0, 0, err
	}
	e.st.LastRemote = remote
	e.acceptRemote = false
	if err := e.save(); err != nil {
		return 0, 0, err
	}
	for _, c := range fresh {
		e.writeBundle(c)
		e.H.Conflict(c, false)
	}
	if len(in) > 0 {
		e.H.Incoming(in)
	}
	return len(in), len(fresh), nil
}

func parseAuthor(body string) Author {
	var a Author
	for _, l := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(l, ": ")
		if !ok {
			continue
		}
		switch k {
		case "Jam-Human":
			a.Human = v
		case "Jam-Agent":
			a.Agent = v
		case "Jam-Intent":
			a.Intent = v
		}
	}
	return a
}

func (e *Engine) lastAuthor(p, in, notIn string) Author {
	args := []string{"--literal-pathspecs", "log", "-1", "--no-merges", "--format=%an%x00%B", in}
	if notIn != "" {
		args = append(args, "^"+notIn)
	}
	out, err := e.R.Run(append(args, "--", p)...)
	if err != nil {
		return Author{}
	}
	name, body, _ := strings.Cut(out, "\x00")
	a := parseAuthor(body)
	if a.Human == "" {
		a.Human = strings.TrimSpace(name)
	}
	return a
}

// incoming lists the files other people changed, with who and why.
func (e *Engine) incoming(head, target, remote string) []Incoming {
	// Only what really changes here: work that was replaced again, or that
	// waits in a conflict on another computer, is not news.
	ch, err := e.R.Diff(head, target)
	if err != nil {
		return nil
	}
	real := map[string]string{}
	for _, c := range ch {
		real[c.Path] = c.Status
	}
	args := []string{"log", "--no-merges", "--no-renames", "--name-status", "-z", "--format=%x01%an%x02%B%x03", remote}
	if head != "" {
		args = append(args, "^"+head)
	}
	out, err := e.R.Run(args...)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var in []Incoming
	for _, rec := range strings.Split(out, "\x01")[1:] {
		meta, files, _ := strings.Cut(rec, "\x03")
		name, body, _ := strings.Cut(meta, "\x02")
		a := parseAuthor(body)
		if a.Human == "" {
			a.Human = name
		}
		if a.Human == e.C.Human && strings.Contains(body, "\nJam-Human: ") {
			continue // our own earlier work coming back is not news
		}
		f := strings.Split(strings.Trim(files, "\x00\n"), "\x00")
		for i := 0; i+1 < len(f); i += 2 {
			p := f[i+1]
			if st := real[p]; st != "" && !seen[p] { // newest first
				seen[p] = true
				in = append(in, Incoming{Path: p, Status: st, By: a})
			}
		}
	}
	return in
}

func (e *Engine) disk(p string) string { return filepath.Join(e.R.Root, filepath.FromSlash(p)) }

// readDisk stores the file as it is on disk right now and returns that version.
func (e *Engine) readDisk(p string) (side, error) {
	fi, err := os.Lstat(e.disk(p))
	if errors.Is(err, os.ErrNotExist) || err != nil && strings.Contains(err.Error(), "not a directory") {
		return side{}, nil
	}
	if err != nil {
		return side{}, err
	}
	if fi.IsDir() {
		return side{}, nil
	}
	mode := "100644"
	if fi.Mode()&os.ModeSymlink != 0 {
		l, err := os.Readlink(e.disk(p))
		if err != nil {
			return side{}, err
		}
		id, err := e.R.HashWrite([]byte(l))
		return side{"120000", id}, err
	}
	if fi.Mode()&0o111 != 0 {
		mode = "100755"
	}
	// --path applies the same line-ending and LFS filters as a normal add.
	out, err := e.R.Run("hash-object", "-w", "--path="+p, "--", e.disk(p))
	return side{mode, strings.TrimSpace(out)}, err
}

// writeDisk puts one version of a file on disk through git, so filters apply.
func (e *Engine) writeDisk(p string, s side) error {
	if s.ID == "" {
		err := os.Remove(e.disk(p))
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err == nil {
			for d := filepath.Dir(e.disk(p)); d != e.R.Root && len(d) > len(e.R.Root); d = filepath.Dir(d) {
				if os.Remove(d) != nil {
					break
				}
			}
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.disk(p)), 0o755); err != nil {
		return err
	}
	if s.Mode == "120000" {
		b, err := e.R.Blob(s.ID)
		if err != nil {
			return err
		}
		_ = os.Remove(e.disk(p))
		return os.Symlink(string(b), e.disk(p))
	}
	out, err := e.R.Run("cat-file", "--filters", "--path="+p, s.ID)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if s.Mode == "100755" {
		mode = 0o755
	}
	if err := WriteAtomic(e.disk(p), []byte(out), mode); err != nil {
		return err
	}
	return nil
}

var notUpToDate = regexp.MustCompile(`not uptodate|would be overwritten|Updating the following directories would lose|local changes`)

// apply moves the working folder from commit old to commit to.
func (e *Engine) apply(old, to string, fresh map[string]*Conflict) error {
	ch, err := e.R.Diff(old, to)
	if err != nil {
		return err
	}
	unsaved := e.H.Unsaved()
	newHeld := map[string]Held{}
	skip := map[string]side{} // left alone on disk, recorded as the old version
	materialize := map[string]side{}
	oldSide := func(p string) side { s, _ := e.R.TreeEntry(old, p); return side(s) }
	for p, c := range fresh {
		if c.Structural {
			continue
		}
		newHeld[p] = Held{Reason: ReasonConflict, Base: c.Base, Conflict: c.ID}
		skip[p] = oldSide(p)
		if skip[p].ID == "" && c.Ours.ID != "" {
			materialize[p] = c.Ours // they renamed what we edited: our edit follows the new name
		}
	}
	icaseGone := map[string]bool{}
	for _, c := range ch {
		if c.Status == "D" {
			icaseGone[strings.ToLower(c.Path)] = true
		}
	}
	// A held file whose name is a folder for the others now, or lies in one.
	for p, h := range e.st.Held {
		for _, c := range ch {
			if c.Status == "A" && (strings.HasPrefix(c.Path, p+"/") || strings.HasPrefix(p, c.Path+"/")) {
				if err := e.moveAside(p, h); err != nil {
					return err
				}
				break
			}
		}
	}
	for p := range newHeld {
		for _, c := range ch {
			if c.Status == "A" && strings.HasPrefix(c.Path, p+"/") {
				delete(newHeld, p)
				delete(skip, p)
			}
		}
	}
	type local struct{ path string }
	var strangers []local
	for _, c := range ch {
		p := c.Path
		if _, done := skip[p]; done {
			continue
		}
		if _, held := e.st.Held[p]; held {
			skip[p] = oldSide(p)
			continue
		}
		if e.leftOut(p) {
			o := oldSide(p)
			newHeld[p] = Held{Reason: ReasonLocal, Base: o}
			skip[p] = o
			continue
		}
		if unsaved[p] && !inside(ch, p) {
			o := oldSide(p)
			newHeld[p] = Held{Reason: ReasonUnsaved, Base: o}
			skip[p] = o
			continue
		}
		if c.Status == "A" && exists(e.disk(p)) && !(e.icase && icaseGone[strings.ToLower(p)]) {
			fi, err := os.Lstat(e.disk(p))
			if err == nil && !fi.IsDir() {
				strangers = append(strangers, local{p})
			}
		}
	}
	// A file that exists here but was never shared (ignored, or held back)
	// meets a shared one with the same name.
	for _, s := range strangers {
		mine, err := e.readDisk(s.path)
		if err != nil {
			return err
		}
		te, _ := e.R.TreeEntry(to, s.path)
		if mine.ID == te.ID {
			if err := os.Remove(e.disk(s.path)); err != nil {
				return err
			}
			continue
		}
		c := &Conflict{ID: e.H.NewConflictID(), Path: s.path, At: time.Now().UnixMilli(), Ours: mine, Theirs: side(te),
			Why: "this computer had its own, unshared file with this name", OursBy: Author{Human: e.C.Human}}
		c.TheirsBy = e.lastAuthor(s.path, to, old)
		fresh[s.path] = c
		newHeld[s.path] = Held{Reason: ReasonConflict, Conflict: c.ID}
		skip[s.path] = side{}
	}
	target := to
	if len(skip) > 0 {
		if target, err = e.editTree(to+"^{tree}", skip); err != nil {
			return err
		}
	}
	// Remember what is held before touching anything: if the computer dies
	// here, the next start still knows not to share those files.
	for p, h := range newHeld {
		e.st.Held[p] = h
	}
	undo := func() {
		for p := range newHeld {
			delete(e.st.Held, p)
		}
		for p, c := range fresh {
			delete(e.st.Conflicts, c.ID)
			if c.Why == "this computer had its own, unshared file with this name" {
				delete(fresh, p)
			}
		}
		_ = e.save()
	}
	for _, c := range fresh {
		e.st.Conflicts[c.ID] = c
	}
	if old != "" {
		e.st.Move = &move{From: old, To: to, Tree: target}
	}
	landed := map[string]int64{}
	was, wasGen := e.st.Behind, e.st.Gen
	if len(ch) > 0 {
		e.st.Behind = map[string][]Step{}
		for p, l := range was {
			e.st.Behind[p] = append([]Step{}, l...)
		}
		for _, c := range ch {
			if _, left := skip[c.Path]; !left {
				landed[c.Path] = 0
				if c.Status == "M" {
					landed[c.Path] = e.land(c.Path, side{c.Old[0], c.Old[1]}, side{c.New[0], c.New[1]})
				}
			}
		}
	}
	if err := e.save(); err != nil {
		return err
	}
	args := []string{"read-tree", "-m", "-u"}
	if old == "" {
		empty, err := e.R.RunOpt(gitx.Opt{Stdin: []byte{}}, "mktree")
		if err != nil {
			return err
		}
		args = append(args, strings.TrimSpace(empty), target)
	} else {
		args = append(args, old, target)
	}
	if _, err := e.idx(args...); err != nil {
		e.st.Behind, e.st.Gen = was, wasGen
		clean := notUpToDate.MatchString(err.Error()) // git looked first and touched nothing
		if clean {
			e.st.Move = nil
		}
		undo()
		_ = os.Remove(e.index())
		if clean {
			e.block = fmt.Errorf("a file here is in the way of an update: %s", firstLine(strings.TrimPrefix(err.Error(), "git read-tree: ")))
			return errDirty
		}
		return err
	}
	for p, g := range landed {
		e.H.Wrote(p, g)
	}
	for p, s := range materialize {
		if !exists(e.disk(p)) {
			if err := e.put(p, s); err != nil {
				return err
			}
		}
	}
	if len(skip) > 0 {
		now := map[string]side{}
		for p := range skip {
			s, _ := e.R.TreeEntry(to, p)
			now[p] = side(s)
		}
		if _, err := e.idxIn(e.indexInfo(now), "update-index", "-z", "--index-info"); err != nil {
			_ = os.Remove(e.index())
		}
	}
	if err := e.moveHead(to, old); err != nil {
		return e.blocked(err)
	}
	e.st.Move = nil
	for p, h := range e.st.Held {
		t, _ := e.R.TreeEntry(to, p)
		s := side(t)
		h.Shared = &s
		e.st.Held[p] = h
	}
	return e.save()
}

func inside(ch []gitx.Change, p string) bool {
	for _, c := range ch {
		if strings.HasPrefix(c.Path, p+"/") {
			return true
		}
	}
	return false
}

// leftOut says whether this file is not shared from here at the moment.
func (e *Engine) leftOut(p string) bool {
	if e.left[p] != "" {
		return true
	}
	for d := filepath.ToSlash(filepath.Dir(p)); d != "."; d = filepath.ToSlash(filepath.Dir(d)) {
		if e.left[d] != "" {
			return true
		}
	}
	return false
}

// release lets go of files whose editor saved (or closed) them, combining the
// saved version with whatever arrived meanwhile.
func (e *Engine) release() (bool, error) {
	if len(e.st.Held) == 0 {
		return false, nil
	}
	unsaved := e.H.Unsaved()
	changed := false
	for p, h := range e.st.Held {
		if h.Reason == ReasonConflict {
			if e.st.Conflicts[h.Conflict] == nil { // never happens unless state was edited
				delete(e.st.Held, p)
				changed = true
			}
			continue
		}
		if unsaved[p] || h.Reason == ReasonLocal && e.leftOut(p) {
			continue
		}
		mine, err := e.readDisk(p)
		if err != nil {
			return false, err
		}
		te, _ := e.R.TreeEntry("HEAD", p)
		theirs := side(te)
		r, merr := e.merge3(p, h.Base, mine, theirs)
		if merr != nil {
			c := &Conflict{ID: e.H.NewConflictID(), Path: p, Why: merr.Error(), At: time.Now().UnixMilli(), Base: h.Base, Ours: mine, Theirs: theirs,
				OursBy: Author{Human: e.C.Human}, TheirsBy: e.lastAuthor(p, "HEAD", "")}
			e.st.Conflicts[c.ID] = c
			e.st.Held[p] = Held{Reason: ReasonConflict, Base: h.Base, Conflict: c.ID, Shared: &theirs}
			if err := e.save(); err != nil {
				return false, err
			}
			e.writeBundle(c)
			e.H.Conflict(c, false)
			continue
		}
		if r != mine {
			if again, _ := e.readDisk(p); again != mine {
				continue // saved again this very moment
			}
			if err := e.writeDisk(p, r); err != nil {
				return false, err
			}
		}
		// The editor has now what it saved, which may be less than what is there.
		delete(e.st.Behind, p)
		if r != mine {
			e.H.Wrote(p, e.land(p, mine, r))
		}
		delete(e.st.Held, p)
		changed = true
	}
	if changed {
		return true, e.save()
	}
	return false, nil
}

func (e *Engine) BundleDir(id string) string {
	return filepath.Join(e.R.Root, ".jam", "local", "conflicts", id)
}

// writeBundle puts all versions of a conflicting file where an agent can open
// them, together with a merge attempt that marks the exact spots.
func (e *Engine) writeBundle(c *Conflict) {
	dir := e.BundleDir(c.ID)
	_ = os.RemoveAll(dir)
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	ext := filepath.Ext(c.Path)
	var v [3][]byte
	for i, s := range []struct {
		n string
		s side
	}{{"base", c.Base}, {"ours", c.Ours}, {"theirs", c.Theirs}} {
		if s.s.ID == "" {
			continue
		}
		b, err := e.R.Run("cat-file", "--filters", "--path="+c.Path, s.s.ID)
		if err != nil {
			continue
		}
		v[i] = []byte(b)
		_ = os.WriteFile(filepath.Join(dir, s.n+ext), v[i], 0o644)
	}
	if c.Ours.ID != "" && c.Theirs.ID != "" && !isBinary(v[1]) && !isBinary(v[2]) {
		if m, _, err := e.mergeText(v[0], v[1], v[2]); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "merged-with-markers"+ext), m, 0o644)
		}
	}
}

func (e *Engine) find(id string) (*Conflict, error) {
	if c := e.st.Conflicts[id]; c != nil {
		return c, nil
	}
	var hit *Conflict
	for _, c := range e.st.Conflicts {
		if c.Path == id || strings.HasPrefix(c.ID, id+"-") {
			if hit != nil {
				return nil, fmt.Errorf("%q matches more than one conflict; use the full id", id)
			}
			hit = c
		}
	}
	if hit == nil { // the same file, spelled differently (case or accents on macOS)
		if f, err := os.Lstat(e.disk(id)); err == nil {
			for _, c := range e.st.Conflicts {
				if g, err := os.Lstat(e.disk(c.Path)); err == nil && os.SameFile(f, g) {
					hit = c
				}
			}
		}
	}
	if hit == nil {
		return nil, fmt.Errorf("there is no open conflict %q on this computer. See: jam conflicts", id)
	}
	return hit, nil
}

var markerRe = regexp.MustCompile(`(?m)^(<<<<<<< |>>>>>>> |\|\|\|\|\|\|\| )`)

// Resolve finishes a conflict. take is "", "ours" or "theirs".
func (e *Engine) Resolve(id, take string, force bool) (*Conflict, string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := e.find(id)
	if err != nil {
		return nil, "", err
	}
	done := func(text string) (*Conflict, string, error) {
		delete(e.st.Conflicts, c.ID)
		if h, ok := e.st.Held[c.Path]; ok && h.Conflict == c.ID {
			delete(e.st.Held, c.Path)
		}
		_ = os.RemoveAll(e.BundleDir(c.ID))
		return c, text, e.save()
	}
	te, _ := e.R.TreeEntry("HEAD", c.Path)
	theirs := side(te)
	if c.Structural {
		return done("closed. Your version is still in " + "the history of the shared branch")
	}
	switch take {
	case "theirs":
		if mine, err := e.readDisk(c.Path); err == nil && mine.ID != "" && mine != theirs && mine != c.Ours {
			if b, err := e.R.Blob(mine.ID); err == nil {
				kept := filepath.Join(e.R.Root, ".jam", "local", "kept", c.ID+"-"+filepath.Base(c.Path))
				if os.MkdirAll(filepath.Dir(kept), 0o755) == nil {
					_ = os.WriteFile(kept, b, 0o644)
				}
			}
		}
		if err := e.put(c.Path, theirs); err != nil {
			return nil, "", err
		}
		return done("the shared version is now in your folder")
	case "ours": // as it is on disk now, which may be newer than when this began
		return done("your version will replace the shared one")
	case "":
	default:
		return nil, "", fmt.Errorf("--take must be ours or theirs, not %q", take)
	}
	mine, err := e.readDisk(c.Path)
	if err != nil {
		return nil, "", err
	}
	if !force {
		if mine == c.Ours {
			return nil, "", fmt.Errorf("%s still holds exactly your old version. Write the combined result into it first, or choose a side: jam resolve %s --take ours|theirs", c.Path, c.ID)
		}
		if mine.ID != "" {
			b, err := e.R.Blob(mine.ID)
			if err != nil {
				return nil, "", err
			}
			if !isBinary(b) && markerRe.Match(b) {
				return nil, "", fmt.Errorf("%s still contains conflict markers (<<<<<<< or >>>>>>>). Remove them, then run this again", c.Path)
			}
		}
	}
	if theirs != c.Theirs {
		// The other side moved on while this was being resolved. The resolved
		// file already contains their older version, so that is the base now.
		r, merr := e.merge3(c.Path, c.Theirs, mine, theirs)
		if merr != nil {
			c.Base, c.Ours, c.Theirs, c.Why = c.Theirs, mine, theirs, merr.Error()
			c.TheirsBy = e.lastAuthor(c.Path, "HEAD", "")
			c.Refreshed++
			e.st.Held[c.Path] = Held{Reason: ReasonConflict, Base: c.Base, Conflict: c.ID}
			e.writeBundle(c)
			if err := e.save(); err != nil {
				return nil, "", err
			}
			e.H.Conflict(c, true)
			return nil, "", fmt.Errorf("the other side changed %s again while you were resolving it, and the new change touches the same place. Your result is safe in the file; the versions in %s are updated. Combine once more, then run this again", c.Path, e.relBundle(c.ID))
		}
		if r != mine {
			if err := e.put(c.Path, r); err != nil {
				return nil, "", err
			}
		}
	}
	return done("resolved")
}

func (e *Engine) relBundle(id string) string { return ".jam/local/conflicts/" + id + "/" }

func (e *Engine) Pause() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.st.Pause, e.st.PauseText = "user", ""
	return e.save()
}

func (e *Engine) Resume(allowDeletes, acceptRemote bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.st.Pause == "deletes" && !allowDeletes:
		return errors.New("say what to do with the missing files: jam resume --allow-deletes (delete them for everyone) or jam restore --deleted (bring them back)")
	case e.st.Pause == "rewritten" && !acceptRemote:
		return errors.New("the shared history was rewritten. To take it in anyway: jam resume --accept-remote")
	}
	e.allowDeletes, e.acceptRemote = allowDeletes, acceptRemote
	if e.st.Pause == "user" {
		e.st.Pause, e.st.PauseText = "", ""
	}
	return e.save()
}

// RestoreDeleted brings back every shared file that is missing on disk.
func (e *Engine) RestoreDeleted() (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out, err := e.R.Run("ls-tree", "-r", "-z", "--name-only", "HEAD")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range strings.Split(out, "\x00") {
		if p == "" || exists(e.disk(p)) {
			continue
		}
		s, _ := e.R.TreeEntry("HEAD", p)
		if err := e.put(p, side(s)); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

type Version struct {
	Commit string `json:"commit"`
	At     int64  `json:"at"`
	By     Author `json:"by"`
	Title  string `json:"title"`
}

func (e *Engine) History(p string, n int) ([]Version, error) {
	args := []string{"--literal-pathspecs", "log", fmt.Sprintf("-%d", n), "--no-merges", "--format=%h%x00%ct%x00%an%x00%B%x01", "HEAD"}
	if p != "" {
		args = append(args, "--", p)
	}
	out, err := e.R.Run(args...)
	if err != nil {
		return nil, err
	}
	var vs []Version
	for _, rec := range strings.Split(out, "\x01") {
		f := strings.SplitN(strings.TrimLeft(rec, "\n"), "\x00", 4)
		if len(f) < 4 {
			continue
		}
		v := Version{Commit: f[0], By: parseAuthor(f[3]), Title: firstLine(f[3])}
		fmt.Sscan(f[1], &v.At)
		if v.By.Human == "" {
			v.By.Human = f[2]
		}
		vs = append(vs, v)
	}
	return vs, nil
}

// Restore puts an older version of one file back on disk; it is then shared
// like any other edit.
func (e *Engine) Restore(p, rev string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.R.Rev(rev + "^{commit}")
	if c == "" {
		return fmt.Errorf("there is no version %q. See: jam history %s", rev, p)
	}
	if h, ok := e.st.Held[p]; ok && h.Reason == ReasonConflict {
		return fmt.Errorf("%s has an open conflict (%s); resolve that first", p, h.Conflict)
	}
	s, ok := e.R.TreeEntry(c, p)
	if !ok {
		return fmt.Errorf("%s did not exist in version %s", p, rev)
	}
	return e.put(p, side(s))
}

// put writes one version on request, and lets the editor know.
func (e *Engine) put(p string, s side) error {
	old, _ := e.readDisk(p)
	if err := e.writeDisk(p, s); err != nil {
		return err
	}
	g := e.land(p, old, s)
	if err := e.save(); err != nil {
		return err
	}
	e.H.Wrote(p, g)
	return nil
}
