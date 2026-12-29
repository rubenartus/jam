package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"jam/internal/gitx"
)

// integrate brings the shared branch into this folder.
func (e *Engine) integrate() (pulled, conflicts int, err error) {
	remote, err := e.R.Find(e.remoteRef())
	if err != nil {
		return 0, 0, err
	}
	if remote == "" {
		e.st.LastRemote = ""
		return 0, 0, nil
	}
	if e.st.LastRemote != "" && e.st.LastRemote != remote && !e.acceptRemote {
		if ok, err := e.R.Has(e.st.LastRemote, remote); err != nil {
			return 0, 0, err
		} else if !ok {
			if e.C.Remote != "" && exists(filepath.Join(e.R.CommonDir(), "shallow")) { // the link may only be missing here
				e.outside(func() {
					_, err = e.R.RunOpt(gitx.Opt{Network: true, Timeout: 30 * time.Minute}, "fetch", "--quiet", "--unshallow", "--no-tags", "--no-write-fetch-head", e.C.Remote, "+refs/heads/"+e.C.Branch+":"+e.remoteRef())
				})
				if err != nil {
					return 0, 0, err
				}
				return 0, 0, errDirty
			}
			return 0, 0, e.pause("rewritten", "someone rewrote the history of the shared branch (a force push). To take the new history in anyway: jam resume --accept-remote")
		}
	}
	if e.st.Pause == "rewritten" {
		e.unpause()
	}
	head, err := e.R.Find("HEAD")
	if err != nil {
		return 0, 0, err
	}
	if head == remote || head != "" && e.R.IsAncestor(remote, head) {
		if e.st.Pause == "unsafe" {
			e.unpause()
		}
		e.st.LastRemote = remote
		return 0, 0, nil
	}
	tip, err := e.inspect(head, remote)
	if err != nil {
		return 0, 0, err
	}
	if e.st.Pause == "unsafe" {
		e.unpause()
	}
	target := tip
	var confs []rawConflict
	if head != "" && !e.R.IsAncestor(head, remote) {
		var tree string
		if tree, confs, err = e.mergeCommits(head, tip); err != nil {
			return 0, 0, err
		}
		id, err := e.R.RunOpt(gitx.Opt{Env: e.identity()}, "commit-tree", tree, "-p", head, "-p", tip, "-m", "jam: merge for "+oneLine(e.C.Human))
		if err != nil {
			return 0, 0, err
		}
		target = strings.TrimSpace(id)
	}
	in := e.incoming(head, target, remote)
	fresh := map[string]*Conflict{}
	for _, rc := range confs {
		c := &Conflict{ID: e.H.NewConflictID(), Path: rc.Path, Why: rc.Why, At: time.Now().UnixMilli(),
			Base: rc.Base, Ours: rc.Ours, Theirs: rc.Theirs, Structural: rc.Structural, Runs: runsByItself(rc.Path, rc.Theirs.Mode)}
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

// ourselves says who made the version of p on this disk, which may not have
// been recorded yet.
func (e *Engine) ourselves(p string) Author {
	agents, intent := e.H.WhoTouched([]string{p})
	return Author{Human: e.C.Human, Agent: oneLine(strings.Join(agents, ", ")), Intent: oneLine(intent)}
}

// plain takes out of a text from a commit what could steer a terminal or start
// a line of its own in what an agent reads.
func plain(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, s)
	if r := []rune(s); len(r) > 300 {
		s = string(r[:299]) + "…"
	}
	return oneLine(s)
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
			a.Human = plain(v)
		case "Jam-Agent":
			a.Agent = plain(v)
		case "Jam-Intent":
			a.Intent = plain(v)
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
		a.Human = plain(name)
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
	args := []string{"log", "--no-merges", "--no-renames", "--name-status", "-z", "--format=" + sepRec + "%H" + sepField + "%an" + sepField + "%B" + sepEnd, remote}
	if head != "" {
		args = append(args, "^"+head)
	}
	seen := map[string]bool{}
	var in []Incoming
	// A single commit in between may have described billions of files. Then
	// what changed is still told, only not by whom.
	out, err := e.R.RunOpt(gitx.Opt{Timeout: 10 * time.Second}, args...)
	if err != nil {
		for _, c := range ch {
			in = append(in, Incoming{Path: c.Path, Status: c.Status})
		}
		return in
	}
	for _, rec := range strings.Split(out, sepRec)[1:] {
		meta, files, _ := strings.Cut(rec, sepEnd)
		id, meta, _ := strings.Cut(meta, sepField)
		name, body, _ := strings.Cut(meta, sepField)
		a := parseAuthor(body)
		if a.Human == "" {
			a.Human = plain(name)
		}
		if a.Human == e.C.Human && strings.Contains(body, "\nJam-Human: ") && e.madeHere(id) {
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

// madeHere reports whether this computer made a commit. Anybody can write our
// name into one.
func (e *Engine) madeHere(id string) bool {
	out, err := e.R.Run("log", "-g", "--format=%H", e.branchRef(), "--")
	return err != nil || strings.Contains(out, id)
}

func (e *Engine) disk(p string) string { return filepath.Join(e.R.Root, filepath.FromSlash(p)) }

// readDisk stores the file as it is on disk right now and returns that version.
func (e *Engine) readDisk(p string) (side, error) {
	s, _, err := e.readDiskAt(p)
	return s, err
}

// readDiskAt also tells how to recognise the file again. A file that changes
// while it is read is read once more.
func (e *Engine) readDiskAt(p string) (s side, at stamp, err error) {
	if badPath(p, "") {
		return side{}, at, fmt.Errorf("%q is not a path of this project", p)
	}
	for i := 0; i < 5; i++ {
		if at, err = e.see(p); err != nil {
			return side{}, at, err
		}
		if at.mode.IsDir() {
			return side{}, stamp{}, nil
		}
		if !fileOrLink(at.mode) || at == (stamp{}) {
			return side{}, at, nil
		}
		if s, err = e.readOnce(p, at.mode); err == nil {
			var now stamp
			if now, err = e.see(p); err == nil && now == at {
				return s, at, nil
			}
		}
	}
	if err == nil {
		err = errDirty
	}
	return side{}, at, err
}

func (e *Engine) readOnce(p string, m os.FileMode) (side, error) {
	mode := "100644"
	if m&os.ModeSymlink != 0 {
		l, err := os.Readlink(e.disk(p))
		if err != nil {
			return side{}, err
		}
		id, err := e.R.HashWrite([]byte(l))
		return side{"120000", id}, err
	}
	if m&0o111 != 0 {
		mode = "100755"
	}
	// --path applies the same line-ending and LFS filters as a normal add.
	out, err := e.R.RunOpt(gitx.Opt{Timeout: 10 * time.Minute}, "hash-object", "-w", "--path="+p, "--", e.disk(p))
	return side{mode, strings.TrimSpace(out)}, err
}

// writeDisk puts one version of a file on disk through git, so filters apply.
// want is the file it replaces; false means that somebody changed that just now.
func (e *Engine) writeDisk(p string, s side, want stamp) (bool, error) {
	if badPath(p, "") {
		return false, fmt.Errorf("%q is not a path of this project", p)
	}
	st, err := e.stage()
	if err != nil {
		return false, err
	}
	defer st.close()
	if s.ID == "" {
		if err := st.ready(); err != nil {
			return false, err
		}
		return st.remove(p, want)
	}
	if err := os.MkdirAll(filepath.Dir(st.at(p)), 0o755); err != nil {
		return false, err
	}
	if s.Mode == "120000" {
		b, err := e.R.Blob(s.ID)
		if err != nil {
			return false, err
		}
		if err := os.Symlink(string(b), st.at(p)); err != nil {
			return false, err
		}
		return st.swap(p, want)
	}
	out, err := e.R.RunOpt(gitx.Opt{Timeout: 30 * time.Minute}, "cat-file", "--filters", "--path="+p, s.ID)
	if err != nil {
		return false, err
	}
	mode := os.FileMode(0o644)
	if s.Mode == "100755" {
		mode = 0o755
	}
	if err := os.WriteFile(st.at(p), []byte(out), mode); err != nil {
		return false, err
	}
	return st.swap(p, want)
}

// swap is ready and place for a single file.
func (s *staging) swap(p string, want stamp) (bool, error) {
	if err := s.ready(); err != nil {
		return false, err
	}
	ok, err := s.place(p, want)
	if err != nil {
		s.left = true
		return ok, err
	}
	again, err := s.late()
	return ok && len(again) == 0, err
}

// apply moves the working folder from commit old to commit to.
func (e *Engine) apply(old, to string, fresh map[string]*Conflict) error {
	if mark, err := e.gitMark(); err != nil {
		return err
	} else if err := e.undisturbed(mark); err != nil {
		return err
	}
	ch, err := e.R.Diff(old, to)
	if err != nil {
		return err
	}
	unsaved := e.H.Unsaved()
	needed := e.needed(unsaved)
	newHeld := map[string]Held{}
	skip := map[string]side{} // left alone on disk, recorded as the old version
	materialize := map[string]side{}
	var oldErr error
	before := map[string]side{}
	for _, c := range ch {
		before[c.Path] = side{c.Old[0], c.Old[1]}
	}
	oldSide := func(p string) side {
		if s, ok := before[p]; ok {
			return s
		}
		s, err := e.R.EntryAt(old, p)
		if err != nil {
			oldErr = err
		}
		return side(s)
	}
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
	var ps []string
	for _, c := range ch {
		ps = append(ps, c.Path)
	}
	for _, p := range e.lfsMissing(to, ps) {
		if e.left == nil {
			e.left = map[string]string{}
		}
		e.left[p] = "lfs"
	}
	twins, err := e.twins(to)
	if err != nil {
		return err
	}
	for p, w := range twins {
		if _, held := e.st.Held[p]; !held {
			h := Held{Reason: ReasonLocal, Base: oldSide(p), Twin: w}
			newHeld[p], skip[p] = h, h.Base
			e.warnTwin(p, w)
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
		if c.Status == "D" && ownFile(p, c.Old[0]) { // no longer shared, but still needed here
			skip[p] = oldSide(p)
			continue
		}
		if old != "" && c.Status != "D" && runsByItself(p, c.New[0]) {
			mine, err := e.readDisk(p)
			if err != nil {
				return err
			}
			if mine.ID != c.New[1] {
				o := side{c.Old[0], c.Old[1]}
				x := &Conflict{ID: e.H.NewConflictID(), Path: p, At: time.Now().UnixMilli(), Base: o, Ours: mine, Theirs: side{c.New[0], c.New[1]},
					Why: whyRuns, Runs: true, Unshared: mine != o, OursBy: Author{Human: e.C.Human}, TheirsBy: e.lastAuthor(p, to, old)}
				fresh[p] = x
				newHeld[p] = Held{Reason: ReasonConflict, Base: o, Conflict: x.ID}
				skip[p] = o
				continue
			}
		}
		if e.leftOut(p) {
			o := oldSide(p)
			newHeld[p] = Held{Reason: ReasonLocal, Base: o}
			skip[p] = o
			continue
		}
		if scene := needed[p]; scene != "" && c.Status == "D" && !unsaved[p] && !inside(ch, p) {
			o := oldSide(p)
			newHeld[p] = Held{Reason: ReasonUnsaved, Base: o, For: scene}
			skip[p] = o
			continue
		}
		if unsaved[p] && !inside(ch, p) {
			o := oldSide(p)
			if l := e.caught(p); len(l) > 0 { // release needs to know what the editor has
				e.st.Behind[p] = l
			} else {
				delete(e.st.Behind, p)
			}
			newHeld[p] = Held{Reason: ReasonUnsaved, Base: o}
			skip[p] = o
			continue
		}
		if l := e.linkOver(p); l != "" && icaseGone[strings.ToLower(l)] {
			continue // the link makes room for a folder
		}
		if c.Status == "A" && exists(e.disk(p)) && !(e.icase && icaseGone[strings.ToLower(p)]) {
			fi, err := os.Lstat(e.disk(p))
			if err == nil && !fi.IsDir() && e.blocker(p) == "" {
				strangers = append(strangers, local{p})
			}
		}
	}
	if oldErr != nil {
		return oldErr
	}
	known := map[string]stamp{} // what the update may replace
	// A file that exists here but was never shared (ignored, or held back)
	// meets a shared one with the same name.
	for _, s := range strangers {
		mine, at, err := e.readDiskAt(s.path)
		if err != nil {
			return err
		}
		te, err := e.R.EntryAt(to, s.path)
		if err != nil {
			return err
		}
		if mine.ID == te.ID || machineMade(s.path) { // Godot wrote its own a moment ago
			known[s.path] = at
			continue
		}
		c := &Conflict{ID: e.H.NewConflictID(), Path: s.path, At: time.Now().UnixMilli(), Ours: mine, Theirs: side(te),
			Why: whyStranger, Unshared: true, OursBy: Author{Human: e.C.Human}}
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
	var write, del, links []string
	for _, c := range ch {
		p := c.Path
		if _, left := skip[p]; left {
			continue
		}
		switch {
		case c.New[0] == "160000":
			links = append(links, p)
		case c.New[0] != "":
			write = append(write, p)
		}
		if c.New[0] == "" || c.New[0] == "160000" && c.Old[0] != "160000" && c.Old[0] != "" {
			del = append(del, p)
		}
		if c.Old[0] != "" {
			at, err := e.see(p)
			if err != nil {
				return err
			}
			if !at.mode.IsDir() {
				known[p] = at
			}
			if at != (stamp{}) && !e.unchanged(p, at) {
				return errDirty
			}
		}
	}
	// Only now ask git whether these files are still what they were: whatever
	// happens to them from here on shows in their stamp.
	if old != "" {
		out, err := e.idx("diff-files", "--name-only", "-z", "--ignore-submodules")
		if err != nil {
			return err
		}
		touched := map[string]bool{}
		for _, p := range strings.Split(out, "\x00") {
			touched[p] = true
		}
		for _, p := range append(append([]string{}, write...), del...) {
			if !touched[p] {
				continue
			}
			if now, at, err := e.readDiskAt(p); err != nil || at != known[p] || now != oldSide(p) {
				e.block = fmt.Errorf("a file here is in the way of an update: %s keeps changing", p)
				return errDirty
			}
		}
	}
	next := e.index() + ".next"
	defer os.Remove(next)
	_ = os.Remove(next)
	_ = os.Remove(next + ".lock") // left by one that was killed
	if old != "" {                // git replaces an index, it never writes into one
		if err := os.Link(e.index(), next); err != nil {
			b, err := os.ReadFile(e.index())
			if err != nil {
				return err
			}
			if err := os.WriteFile(next, b, 0o644); err != nil {
				return err
			}
		}
	}
	inNext := gitx.Opt{Env: []string{"GIT_INDEX_FILE=" + next}, Timeout: 10 * time.Minute}
	if _, err := e.R.RunOpt(inNext, "read-tree", "-m", "-i", to); err != nil {
		return err
	}
	st, err := e.stage()
	if err != nil {
		return err
	}
	defer st.close()
	if err := st.checkout(next, write); err != nil {
		return err
	}
	if err := st.ready(); err != nil {
		return err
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
			if c.Why == whyStranger || c.Why == whyRuns {
				delete(fresh, p)
			}
		}
		_ = e.save()
	}
	for _, c := range fresh {
		e.st.Conflicts[c.ID] = c
	}
	e.st.Move = &move{From: old, To: to, Tree: target}
	for p := range newHeld {
		e.st.Move.Held = append(e.st.Move.Held, p)
	}
	landed := map[string]int64{}
	was, wasGen := e.st.Behind, e.st.Gen
	if len(ch) > 0 {
		keep := map[string][]Step{}
		for p := range was {
			if l := e.recent(p); len(l) > 0 {
				keep[p] = append([]Step{}, l...)
			}
		}
		e.st.Behind = keep
		for _, c := range ch {
			if _, left := skip[c.Path]; !left {
				landed[c.Path] = 0
				if c.Status == "M" {
					landed[c.Path] = e.land(c.Path, side{c.Old[0], c.Old[1]}, side{c.New[0], c.New[1]})
				}
			}
		}
	}
	if err := e.save(); err != nil { // nothing has been touched yet
		e.st.Behind, e.st.Gen, e.st.Move = was, wasGen, nil
		undo()
		return err
	}
	// Somebody saved one of these files in this very moment. Their version
	// stays, and is combined with the new one like that of any held file.
	anyLate := false
	late := func(p string) {
		h := Held{Reason: ReasonLocal, Base: oldSide(p)}
		newHeld[p], e.st.Held[p] = h, h
		e.st.Move.Held = append(e.st.Move.Held, p)
		anyLate = true
		delete(landed, p)
		if e.st.Behind[p] = was[p]; len(was[p]) == 0 {
			delete(e.st.Behind, p)
		}
	}
	move := func() error {
		for _, p := range del {
			if ok, err := st.remove(p, known[p]); err != nil {
				return err
			} else if !ok {
				late(p)
			}
		}
		for _, p := range links {
			if e.blocker(p) == "" {
				_ = os.MkdirAll(e.disk(p), 0o755)
			}
		}
		for _, p := range write {
			if ok, err := st.place(p, known[p]); err != nil {
				return err
			} else if !ok {
				late(p)
			}
		}
		again, err := st.late()
		for _, p := range again {
			late(p)
		}
		return err
	}
	if err := move(); err != nil { // what is half done is undone by mend
		st.left = true
		e.st.Behind, e.st.Gen = was, wasGen
		undo()
		return fmt.Errorf("an update could not be put into the folder: %w", err)
	}
	for p, g := range landed {
		e.H.Wrote(p, g)
	}
	if anyLate { // must be known before the branch moves, or they would undo it
		if err := e.save(); err != nil {
			return err
		}
	}
	for p, s := range materialize {
		if !exists(e.disk(p)) {
			if err := e.put(p, s); err != nil {
				return err
			}
		}
	}
	// Lets the next look at the folder, and "git status", go quickly.
	_, _ = e.R.RunOpt(inNext, "update-index", "-q", "--refresh")
	if err := os.Rename(next, e.index()); err != nil {
		return err
	}
	if err := e.moveHead(to, old); err != nil {
		return e.blocked(err)
	}
	if err := e.noteShared(to); err != nil {
		return err
	}
	e.st.Move = nil
	return e.save()
}

// noteShared remembers what everybody else has now of the files held here.
func (e *Engine) noteShared(head string) error {
	now := map[string]*side{}
	for p := range e.st.Held {
		t, err := e.R.EntryAt(head, p)
		if err != nil {
			return err
		}
		s := side(t)
		now[p] = &s
	}
	for p, h := range e.st.Held {
		h.Shared = now[p]
		e.st.Held[p] = h
	}
	return nil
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
	needed := e.needed(unsaved)
	changed := false
	for p, h := range e.st.Held {
		if h.Reason == ReasonConflict {
			if e.st.Conflicts[h.Conflict] == nil { // never happens unless state was edited
				delete(e.st.Held, p)
				changed = true
			}
			continue
		}
		if h.Reason == ReasonOwn {
			continue
		}
		if e.restless[p] { // being saved right now
			e.growing = true
			continue
		}
		if h.For != "" && needed[p] != "" {
			if h.For != needed[p] {
				h.For = needed[p]
				e.st.Held[p] = h
			}
			continue
		}
		agent := unsaved[p] && h.Reason == ReasonUnsaved && (e.H.AgentWrote(p) || e.H.Writer(p) == Other)
		if unsaved[p] && !agent || h.Reason == ReasonLocal && e.leftOut(p) {
			continue
		}
		if h.Twin != "" {
			if free, err := e.freeTwin(p); err != nil {
				return false, err
			} else if free {
				changed = true
			}
			continue
		}
		mine, at, err := e.readDiskAt(p)
		if errors.Is(err, errDirty) {
			continue // being written right now
		}
		if err != nil {
			return false, err
		}
		base := h.Base
		other := agent
		switch {
		case mine == h.Base:
			if agent {
				continue
			}
		case agent:
			// Somebody else wrote it under the editor, which would replace that
			// with its next save. So it goes on now, and the save is combined.
			e.land(p, h.Base, mine)
		case e.foreign(p):
			other = true // the editor still has an older version
		default:
			// Saved by an editor that may not even have had the version from
			// before the wait.
			l := e.st.Behind[p]
			if e.H.EditorOpen() {
				l = e.caught(p)
			}
			if len(l) > 0 {
				base = l[0].Base
			}
			// What it has already, whatever jam knows of that, is no change of its own.
			for _, x := range l {
				if r, err := e.merge3(p, base, mine, x.Disk); err != nil || r.ID != mine.ID || x.Disk.ID == "" {
					break
				}
				base = x.Disk
			}
		}
		te, err := e.R.EntryAt("HEAD", p)
		if err != nil {
			return false, err
		}
		theirs := side(te)
		if s, over := e.replaced(p); over { // an agent wrote it just before the save
			if both, err := e.merge3(p, h.Base, s, theirs); err == nil {
				theirs = both
			} else if e.isClash(err) {
				e.savedOver(p, s)
			} else {
				e.remember(p, s)
				return false, err
			}
		}
		r, merr := e.merge3(p, base, mine, theirs)
		if merr != nil && !e.isClash(merr) {
			return false, merr
		}
		if merr != nil {
			c := &Conflict{ID: e.H.NewConflictID(), Path: p, Why: merr.Error(), At: time.Now().UnixMilli(), Base: base, Ours: mine, Theirs: theirs,
				OursBy: e.ourselves(p), TheirsBy: e.lastAuthor(p, "HEAD", "")}
			e.st.Conflicts[c.ID] = c
			e.st.Held[p] = Held{Reason: ReasonConflict, Base: base, Conflict: c.ID, Shared: &theirs}
			if err := e.save(); err != nil {
				return false, err
			}
			e.writeBundle(c)
			e.H.Conflict(c, false)
			continue
		}
		if r != mine {
			if ok, err := e.writeDisk(p, r, at); err != nil {
				return false, err
			} else if !ok {
				continue // saved again this very moment
			}
		}
		// The editor has now what it saved, which may be less than what is there.
		if !other && mine != h.Base {
			delete(e.st.Behind, p)
		}
		if r != mine || other {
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

// savedOver keeps what an agent wrote and an editor replaced, if both cannot be
// combined.
func (e *Engine) savedOver(p string, s side) {
	if f := e.keep(p, s); f != "" {
		e.H.Warn("kept", fmt.Sprintf("Godot saved over an agent's edit of %s, and both changed the same place. The agent's version is in %s", p, f))
	}
}

func (e *Engine) BundleDir(id string) string {
	return filepath.Join(e.R.Root, ".jam", "local", "conflicts", id)
}

// writeBundle puts all versions of a conflicting file where an agent can open
// them, together with a merge attempt that marks the exact spots.
func (e *Engine) writeBundle(c *Conflict) {
	dir := e.BundleDir(c.ID)
	if e.ownFolder() != nil {
		return
	}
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
	if err := e.begin(); err != nil {
		return nil, "", err
	}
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
	te, err := e.R.EntryAt("HEAD", c.Path)
	if err != nil {
		return nil, "", err
	}
	theirs := side(te)
	if c.Structural {
		if c.Ours.ID != "" && !e.inHistory(c, c.Ours) {
			kept, err := e.keepVersion(c.ID, c.Path, c.Ours)
			if err != nil {
				return nil, "", err
			}
			return done("closed. Your version is in " + kept)
		}
		if c.Ours.ID == "" {
			return done("closed. The file of the others is still in the history of the shared branch")
		}
		return done("closed. Your version is still in the history of the shared branch")
	}
	own := c.Unshared && e.notForSharing(c.Path)
	switch take {
	case "theirs":
		if c.Runs && theirs != c.Theirs { // nobody has agreed to this version
			c.Theirs, c.TheirsBy = theirs, e.lastAuthor(c.Path, "HEAD", "")
			c.Refreshed++
			e.writeBundle(c)
			if err := e.save(); err != nil {
				return nil, "", err
			}
			return nil, "", fmt.Errorf("the shared version of %s has changed since you were asked. Look at the new one in %s, ask your human again, then repeat this", c.Path, e.relBundle(c.ID))
		}
		mine, err := e.readDisk(c.Path)
		if err != nil {
			return nil, "", err
		}
		text := "the shared version is now in your folder"
		if mine.ID != "" && mine.ID != theirs.ID && (c.Unshared || !e.inHistory(c, mine)) {
			kept, err := e.keepVersion(c.ID, c.Path, mine)
			if err != nil {
				return nil, "", err
			}
			if kept != "" {
				text += ", yours is in " + kept
			}
		}
		if err := e.put(c.Path, theirs); err != nil {
			return nil, "", err
		}
		return done(text)
	case "ours": // as it is on disk now, which may be newer than when this began
		if (own || c.Runs) && !force {
			e.st.Held[c.Path] = Held{Reason: ReasonOwn, Shared: &theirs}
			return done("your version stays on this computer and is not shared; the others keep theirs. To take the shared one later: jam restore " + c.Path + " HEAD")
		}
	case "":
	default:
		return nil, "", fmt.Errorf("--take must be ours or theirs, not %q", take)
	}
	mine, err := e.readDisk(c.Path)
	if err != nil {
		return nil, "", err
	}
	if !force && take == "" {
		if own {
			return nil, "", fmt.Errorf("your %s was never shared, and it is ignored or may hold secrets. Choose a side: jam resolve %s --take ours keeps yours here without sharing it, --take theirs puts yours aside in .jam/local/kept", c.Path, c.ID)
		}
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
	if theirs != c.Theirs && !(force && take == "ours") {
		// The other side moved on while this was being resolved. The resolved
		// file already contains their older version, so that is the base now.
		r, merr := e.merge3(c.Path, c.Theirs, mine, theirs)
		if merr != nil && !e.isClash(merr) {
			return nil, "", merr
		}
		if merr == nil && c.Runs { // nobody has agreed to this version
			merr = errors.New("the shared version changed again after this conflict began")
		}
		if merr != nil {
			if take == "ours" {
				merr = errors.New("the shared version changed again after this conflict began")
			}
			c.Base, c.Ours, c.Theirs, c.Why = c.Theirs, mine, theirs, merr.Error()
			c.TheirsBy = e.lastAuthor(c.Path, "HEAD", "")
			c.Refreshed++
			e.st.Held[c.Path] = Held{Reason: ReasonConflict, Base: c.Base, Conflict: c.ID, Shared: &theirs}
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
	// An editor may still have a version from before this one was combined. This
	// result knows them all, so it must not count as an old save.
	delete(e.fresh, c.Path)
	if now, err := e.readDisk(c.Path); err == nil && now == mine && mine.ID != "" {
		old := len(e.caught(c.Path)) > 0
		if old || take == "" && (e.H.AgentWrote(c.Path) || e.H.Unsaved()[c.Path]) {
			if g := e.land(c.Path, c.Ours, mine); g > 0 {
				e.H.Wrote(c.Path, g)
			}
		} else if take == "" {
			e.note(c.Path, c.Ours, mine)
		}
	}
	if take == "ours" {
		return done("your version will replace the shared one")
	}
	return done("resolved")
}

// inHistory says whether a commit from shortly before this conflict, or later,
// has our version. Older ones are not searched: that can take long.
func (e *Engine) inHistory(c *Conflict, s side) bool {
	out, err := e.R.Run("--literal-pathspecs", "log", "-1", fmt.Sprintf("--since=%d", c.At/1000-24*3600), "--format=%h", "--find-object="+s.ID, "HEAD", "--", c.Path)
	return err == nil && strings.TrimSpace(out) != ""
}

// keepVersion puts a version aside that is about to be replaced and says where.
func (e *Engine) keepVersion(name, p string, s side) (string, error) {
	if s.ID == "" || s.Mode == "160000" {
		return "", nil
	}
	if err := e.ownFolder(); err != nil {
		return "", fmt.Errorf("your version could not be put aside, so nothing was changed: %w", err)
	}
	args := []string{"cat-file", "--filters", "--path=" + p, s.ID}
	if s.Mode == "120000" {
		args = []string{"cat-file", "blob", s.ID}
	}
	b, err := e.R.Run(args...)
	if err != nil {
		return "", err
	}
	n := filepath.Base(p)
	rel := ".jam/local/kept/" + name + "-" + n[max(0, len(n)-150):]
	err = os.MkdirAll(filepath.Dir(e.disk(rel)), 0o755)
	if err == nil {
		err = WriteAtomic(e.disk(rel), []byte(b), 0o600)
	}
	if err != nil {
		return "", fmt.Errorf("your version could not be put aside, so nothing was changed: %w", err)
	}
	return rel, nil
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
	if err := e.begin(); err != nil {
		return 0, err
	}
	out, err := e.R.Run("ls-tree", "-r", "-z", "--name-only", "HEAD")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range strings.Split(out, "\x00") {
		if p == "" || exists(e.disk(p)) {
			continue
		}
		s, err := e.R.EntryAt("HEAD", p)
		if err != nil {
			return n, err
		}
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
	args := []string{"--literal-pathspecs", "log", fmt.Sprintf("-%d", n), "--no-merges", "--format=%h%x00%ct%x00%an%x00%B" + sepRec, "HEAD"}
	if p != "" {
		args = append(args, "--", p)
	}
	out, err := e.R.Run(args...)
	if err != nil {
		return nil, err
	}
	var vs []Version
	for _, rec := range strings.Split(out, sepRec) {
		f := strings.SplitN(strings.TrimLeft(rec, "\n"), "\x00", 4)
		if len(f) < 4 {
			continue
		}
		v := Version{Commit: f[0], By: parseAuthor(f[3]), Title: plain(firstLine(f[3]))}
		fmt.Sscan(f[1], &v.At)
		if v.By.Human == "" {
			v.By.Human = plain(f[2])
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
	if err := e.begin(); err != nil {
		return err
	}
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
	mine, err := e.readDisk(p)
	if err != nil {
		return err
	}
	if t, err := e.R.EntryAt("HEAD", p); err != nil {
		return err
	} else if mine.ID != "" && mine.ID != s.ID && mine.ID != t.ID { // paused, or written this very moment
		f, err := e.keepVersion(time.Now().Format("20060102-150405"), p, mine)
		if err != nil {
			return err
		}
		if f != "" {
			e.H.Warn("kept", fmt.Sprintf("%s had changes that were not shared yet when it was restored. They are in %s", p, f))
		}
	}
	if e.st.Held[p].Reason == ReasonOwn { // from now on it is shared again
		delete(e.st.Held, p)
	}
	return e.put(p, side(s))
}

// put writes one version on request, and lets the editor know.
func (e *Engine) put(p string, s side) error {
	if e.behindLink(p) {
		if s.ID == "" {
			return nil
		}
		return fmt.Errorf("a folder of %s is a link to another place on this computer, so nothing was written there. Replace the link with a real folder first", p)
	}
	old, at, err := e.readDiskAt(p)
	if err != nil {
		return err
	}
	if ok, err := e.writeDisk(p, s, at); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%s was changed in this very moment. Try again", p)
	}
	g := e.land(p, old, s)
	if err := e.save(); err != nil {
		return err
	}
	e.H.Wrote(p, g)
	return nil
}
