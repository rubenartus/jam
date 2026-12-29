package engine

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"jam/internal/gitx"
	"jam/internal/tscn"
)

// side is one version of a file; a zero ID means the file does not exist.
type side struct{ Mode, ID string }

type rawConflict struct {
	Path               string
	Base, Ours, Theirs side
	Why                string
	Structural         bool // our version could not stay at its own path
}

func isBinary(b []byte) bool {
	if len(b) > 8000 {
		b = b[:8000]
	}
	return bytes.IndexByte(b, 0) >= 0
}

// machineMade files are written by Godot on each computer. When both sides
// made one, either will do as long as everyone has the same: the shared wins.
func machineMade(p string) bool {
	e := path.Ext(p)
	return e == ".import" || e == ".uid"
}

// clash is why two versions cannot be combined. Any other error means that git
// could not do its work just now, which says nothing about the versions.
type clash string

func (c clash) Error() string { return string(c) }

func (e *Engine) isClash(err error) bool {
	var c clash
	var s *tscn.Conflict
	// What stays unreadable after a repair must not stop everything else.
	return errors.As(err, &c) || errors.As(err, &s) || damaged(err) && !e.healed.IsZero()
}

// merge3 combines two versions of one file. Err is nil when it worked.
func (e *Engine) merge3(p string, base, ours, theirs side) (side, error) {
	mode := theirs.Mode
	if ours.Mode != base.Mode && ours.Mode != "" || theirs.Mode == "" {
		mode = ours.Mode
	}
	switch {
	case ours.ID == theirs.ID:
		return side{mode, theirs.ID}, nil
	case ours.ID == base.ID && theirs.ID == "":
		return side{}, nil
	case ours.ID == base.ID:
		return side{mode, theirs.ID}, nil
	case theirs.ID == base.ID && ours.ID == "":
		return side{}, nil
	case theirs.ID == base.ID:
		return side{mode, ours.ID}, nil
	}
	if ours.Mode == "160000" || theirs.Mode == "160000" { // a git submodule: one commit has to win
		return theirs, nil
	}
	if machineMade(p) && theirs.ID != "" {
		// Import settings may have been changed on purpose on both sides.
		if path.Ext(p) == ".import" && ours.ID != "" {
			var b []byte
			var e1 error
			if base.ID != "" {
				b, e1 = e.R.Blob(base.ID)
			}
			o, e2 := e.R.Blob(ours.ID)
			t, e3 := e.R.Blob(theirs.ID)
			if err := errors.Join(e1, e2, e3); err != nil {
				return side{}, err
			}
			m, err := tscn.MergeImport(string(b), string(o), string(t))
			if err == nil {
				id, err := e.R.HashWrite([]byte(m))
				return side{mode, id}, err
			}
			if c := (*tscn.Conflict)(nil); errors.As(err, &c) {
				return side{}, err
			}
		}
		return theirs, nil
	}
	switch {
	case ours.ID == "":
		return side{}, clash("one side deleted the file, the other changed it")
	case theirs.ID == "":
		return side{}, clash("one side changed the file, the other deleted it")
	}
	if ours.Mode == "120000" || theirs.Mode == "120000" {
		return side{}, clash("a link was changed on both sides")
	}
	o, err := e.R.Blob(ours.ID)
	if err != nil {
		return side{}, err
	}
	t, err := e.R.Blob(theirs.ID)
	if err != nil {
		return side{}, err
	}
	var b []byte
	if base.ID != "" {
		if b, err = e.R.Blob(base.ID); err != nil {
			return side{}, err
		}
	}
	if isBinary(o) || isBinary(t) || isBinary(b) {
		return side{}, clash("both sides changed a binary file; one version has to be chosen")
	}
	if tscn.Handles(p) && base.ID != "" {
		out, err := tscn.Merge(string(b), string(o), string(t))
		if err == nil {
			id, err := e.R.HashWrite([]byte(out))
			return side{mode, id}, err
		}
		var c *tscn.Conflict
		if errors.As(err, &c) {
			return side{}, err
		}
		// A merge line by line could glue a broken file together and share it.
		return side{}, clash(fmt.Sprintf("both sides changed it, and one version is not complete or not in Godot's format (%v)", err))
	}
	out, clean, err := e.mergeText(b, o, t)
	if err != nil {
		return side{}, err
	}
	if !clean {
		return side{}, clash("both sides changed the same lines")
	}
	id, err := e.R.HashWrite(out)
	return side{mode, id}, err
}

func (e *Engine) mergeText(b, o, t []byte) ([]byte, bool, error) {
	dir, err := os.MkdirTemp(e.R.JamDir, "merge-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	for n, c := range map[string][]byte{"base": b, "ours": o, "theirs": t} {
		if err := os.WriteFile(filepath.Join(dir, n), c, 0o600); err != nil {
			return nil, false, err
		}
	}
	out, err := e.R.RunOpt(gitx.Opt{Dir: dir}, "merge-file", "-p", "-L", "ours", "-L", "base", "-L", "theirs", "--diff3", "ours", "base", "theirs")
	c := gitx.Code(err)
	if c == 0 {
		return []byte(out), true, nil
	}
	if c > 0 && c < 128 {
		return []byte(out), false, nil
	}
	return nil, false, err
}

const whyFolder = "a file on one side is a folder on the other; the folder was kept"

// base finds what two versions of the project have in common. Branches that
// met more than once (somebody merged by hand) have several such commits;
// these are merged first, as git does it.
func (e *Engine) base(ours, theirs string) (string, error) {
	out, err := e.R.Run("merge-base", "--all", ours, theirs)
	if err != nil && gitx.Code(err) != 1 {
		return "", err
	}
	all := strings.Fields(out)
	if len(all) == 0 {
		if e.st.LastRemote == "" {
			return "", nil
		}
		// They had a common past. If a commit is missing, every file would
		// look as if both sides had made it.
		if ok, err := e.whole(ours); err != nil {
			return "", err
		} else if !ok {
			return "", errors.New("bad object: a part of the history is missing here")
		}
		return "", nil
	}
	b := all[0]
	for _, next := range all[1:] {
		out, err := e.R.Run("merge-tree", "--write-tree", "--allow-unrelated-histories", b, next)
		if c := gitx.Code(err); c != 0 && c != 1 {
			return "", err
		}
		b, err = e.R.RunOpt(gitx.Opt{Env: e.identity()}, "commit-tree", firstLine(out), "-p", b, "-p", next, "-m", "jam: common past")
		if err != nil {
			return "", err
		}
		b = strings.TrimSpace(b)
	}
	return b, nil
}

// mergeCommits works entirely inside git's database. For every file that
// cannot be combined, the result keeps the already published version, so what
// everyone else runs never breaks; our version is reported as a conflict.
//
// It goes by path, and does not leave this to git merge-tree: that one puts
// scenes together line by line, takes alike files for each other when it
// follows a rename, and can drop a file that both sides moved without a word.
func (e *Engine) mergeCommits(ours, theirs string) (string, []rawConflict, error) {
	base, err := e.base(ours, theirs)
	if err != nil {
		return "", nil, err
	}
	do, err := e.R.Diff(base, ours)
	if err != nil {
		return "", nil, err
	}
	dt, err := e.R.Diff(base, theirs)
	if err != nil {
		return "", nil, err
	}
	out, err := e.R.Run("ls-tree", "-r", "-z", "--name-only", "--full-tree", theirs)
	if err != nil {
		return "", nil, err
	}
	files := map[string]bool{} // of the result
	for _, p := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		files[p] = p != ""
	}
	mine, they := map[string]bool{}, map[string]side{}
	for _, c := range do {
		mine[c.Path] = true
	}
	for _, c := range dt {
		they[c.Path] = side{c.New[0], c.New[1]}
	}
	edits := map[string]side{}  // where the result differs from theirs
	all := map[string][3]side{} // changed on both sides: base, ours, theirs
	look := false
	for _, c := range do {
		b, o := side{c.Old[0], c.Old[1]}, side{c.New[0], c.New[1]}
		t, both := they[c.Path]
		switch {
		case !both:
			edits[c.Path], files[c.Path] = o, o.ID != ""
		case o.ID != "" || t.ID != "": // or both deleted it
			all[c.Path], files[c.Path] = [3]side{b, o, t}, true
			look = look || o.ID == "" || t.ID == "" || b.ID == ""
		}
	}
	if look && base != "" {
		if err := e.follow(base, ours, theirs, mine, they, all, edits, files); err != nil {
			return "", nil, err
		}
	}
	dirs := map[string]bool{}
	for p, there := range files {
		for d := path.Dir(p); there && d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	var confs []rawConflict
	for p, there := range files {
		if !there || !dirs[p] {
			continue
		}
		b, e1 := e.R.EntryAt(base, p)
		o, e2 := e.R.EntryAt(ours, p)
		t, e3 := e.R.EntryAt(theirs, p)
		if err := errors.Join(e1, e2, e3); err != nil {
			return "", nil, err
		}
		confs = append(confs, rawConflict{Path: p, Structural: true, Base: side(b), Ours: side(o), Theirs: side(t), Why: whyFolder})
		edits[p] = side{}
		delete(all, p)
	}
	for p, v := range all {
		r, err := e.merge3(p, v[0], v[1], v[2])
		if err != nil {
			if !e.isClash(err) {
				return "", nil, err
			}
			confs = append(confs, rawConflict{Path: p, Base: v[0], Ours: v[1], Theirs: v[2], Why: err.Error()})
			r = v[2]
		}
		edits[p] = r
	}
	tree, err := e.editTree(theirs+"^{tree}", edits)
	return tree, confs, err
}

// follow lets a change go along with a file that the other side has renamed.
// Where the new name is taken by something else, the file stays a conflict
// between "deleted" and "changed" under its old name.
func (e *Engine) follow(base, ours, theirs string, mine map[string]bool, they map[string]side, all map[string][3]side, edits map[string]side, files map[string]bool) error {
	ro, err := e.renames(base, ours)
	if err != nil {
		return err
	}
	rt, err := e.renames(base, theirs)
	if err != nil {
		return err
	}
	for p, old := range ro {
		if v, both := all[p]; both { // both have put something there: the same file?
			if rt[p] == old {
				b, err := e.R.EntryAt(base, old)
				if err != nil {
					return err
				}
				v[0] = side(b)
				all[p] = v
			}
			continue
		}
		if v, ok := all[old]; ok && v[1].ID == "" {
			all[p] = [3]side{v[0], edits[p], v[2]}
			delete(all, old)
			edits[old], files[old] = side{}, false
		}
	}
	for p, old := range rt {
		if v, ok := all[old]; ok && v[2].ID == "" && !mine[p] {
			all[p] = [3]side{v[0], v[1], they[p]}
			delete(all, old)
			files[old] = false
		}
	}
	return nil
}

// renames lists the files that got a new name between two commits: new to old.
func (e *Engine) renames(from, to string) (map[string]string, error) {
	out, err := e.R.Run("diff-tree", "-r", "-z", "-M", "--diff-filter=R", "--name-status", from, to)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	f := strings.Split(out, "\x00")
	for i := 0; i+2 < len(f); i += 3 {
		m[f[i+2]] = f[i+1]
	}
	return m, nil
}

// editTree returns tree with some files replaced (or removed, for a zero side).
func (e *Engine) editTree(tree string, edits map[string]side) (string, error) {
	if len(edits) == 0 {
		return tree, nil
	}
	idx := filepath.Join(e.R.JamDir, "index.edit")
	_ = os.Remove(idx)
	_ = os.Remove(idx + ".lock") // left by one that was killed
	defer os.Remove(idx)
	env := []string{"GIT_INDEX_FILE=" + idx}
	if _, err := e.R.RunOpt(gitx.Opt{Env: env}, "read-tree", tree); err != nil {
		return "", err
	}
	if _, err := e.R.RunOpt(gitx.Opt{Env: env, Stdin: e.indexInfo(edits)}, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	s, err := e.R.RunOpt(gitx.Opt{Env: env}, "write-tree")
	return strings.TrimSpace(s), err
}

func (e *Engine) indexInfo(edits map[string]side) []byte {
	var b bytes.Buffer
	for p, s := range edits { // removals first, so that a/b can replace a
		if s.ID == "" {
			fmt.Fprintf(&b, "0 %s\t%s\x00", strings.Repeat("0", e.hexLen), p)
		}
	}
	for p, s := range edits {
		if s.ID != "" {
			fmt.Fprintf(&b, "%s %s\t%s\x00", s.Mode, s.ID, p)
		}
	}
	return b.Bytes()
}
