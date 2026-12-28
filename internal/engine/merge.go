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
		if path.Ext(p) == ".import" && base.ID != "" && ours.ID != "" {
			b, e1 := e.R.Blob(base.ID)
			o, e2 := e.R.Blob(ours.ID)
			t, e3 := e.R.Blob(theirs.ID)
			if e1 == nil && e2 == nil && e3 == nil {
				if m, ok := mergeKeys(b, o, t); ok {
					id, err := e.R.HashWrite(m)
					return side{mode, id}, err
				}
			}
		}
		return theirs, nil
	}
	switch {
	case ours.ID == "":
		return side{}, errors.New("one side deleted the file, the other changed it")
	case theirs.ID == "":
		return side{}, errors.New("one side changed the file, the other deleted it")
	}
	if ours.Mode == "120000" || theirs.Mode == "120000" {
		return side{}, errors.New("a link was changed on both sides")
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
		return side{}, errors.New("both sides changed a binary file; one version has to be chosen")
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
		// Not understood: fall through to a text merge.
	}
	out, clean, err := e.mergeText(b, o, t)
	if err != nil {
		return side{}, err
	}
	if !clean {
		return side{}, errors.New("both sides changed the same lines")
	}
	id, err := e.R.HashWrite(out)
	return side{mode, id}, err
}

// mergeKeys combines "key=value" files line by line, whatever their neighbours
// are. The shared version wins where both changed the same key.
func mergeKeys(b, o, t []byte) ([]byte, bool) {
	read := func(x []byte) map[string]string {
		m := map[string]string{}
		sec := ""
		for _, l := range strings.Split(string(x), "\n") {
			if strings.HasPrefix(l, "[") {
				sec = l
			}
			if k, v, ok := strings.Cut(l, "="); ok {
				m[sec+k] = v
			}
		}
		return m
	}
	bm, om := read(b), read(o)
	var out []string
	sec := ""
	for _, l := range strings.Split(string(t), "\n") {
		if strings.HasPrefix(l, "[") {
			sec = l
		}
		if k, v, ok := strings.Cut(l, "="); ok {
			if bv, in := bm[sec+k]; in && bv == v {
				if ov, in := om[sec+k]; in {
					l = k + "=" + ov
				}
			}
		}
		out = append(out, l)
	}
	return []byte(strings.Join(out, "\n")), true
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

type mergeTree struct {
	tree  string
	paths []string
	st    map[string][4]side
	kinds []string
}

func (e *Engine) rawMerge(ours, theirs string, renames bool) (*mergeTree, error) {
	args := []string{}
	if !renames {
		args = append(args, "-c", "merge.renames=false", "-c", "diff.renames=false")
	}
	args = append(args, "merge-tree", "--write-tree", "--allow-unrelated-histories", "--messages", "-z", ours, theirs)
	out, err := e.R.Run(args...)
	if c := gitx.Code(err); c != 0 && c != 1 {
		return nil, err
	}
	f := strings.Split(out, "\x00")
	m := &mergeTree{tree: f[0], st: map[string][4]side{}}
	i := 1
	for ; i < len(f) && f[i] != ""; i++ {
		meta, p, ok := strings.Cut(f[i], "\t")
		w := strings.Fields(meta)
		if !ok || len(w) != 3 {
			return nil, fmt.Errorf("could not read git's merge result: %q", f[i])
		}
		s, seen := m.st[p]
		if !seen {
			m.paths = append(m.paths, p)
		}
		s[w[2][0]-'0'] = side{w[0], w[1]}
		m.st[p] = s
	}
	// Messages: <number of paths> paths... <kind> <text>
	for i++; i < len(f); {
		n := 0
		if _, err := fmt.Sscanf(f[i], "%d", &n); err != nil {
			break
		}
		if i+n+2 >= len(f) {
			break
		}
		m.kinds = append(m.kinds, f[i+n+1])
		i += n + 3
	}
	return m, nil
}

func (m *mergeTree) complex() bool {
	for _, k := range m.kinds {
		switch k {
		case "Auto-merging", "CONFLICT (contents)", "CONFLICT (binary)", "CONFLICT (modify/delete)":
		default:
			return true
		}
	}
	return false
}

// mergeCommits works entirely inside git's database. For every file that
// cannot be combined, the result keeps the already published version, so what
// everyone else runs never breaks; our version is reported as a conflict.
func (e *Engine) mergeCommits(ours, theirs string) (string, []rawConflict, error) {
	m, err := e.rawMerge(ours, theirs, true)
	if err != nil {
		return "", nil, err
	}
	if m.complex() {
		if m, err = e.rawMerge(ours, theirs, false); err != nil {
			return "", nil, err
		}
	}
	var confs []rawConflict
	edits := map[string]side{}
	for _, p := range m.paths {
		s := m.st[p]
		if _, inOurs := e.R.TreeEntry(ours, p); !inOurs {
			if _, inTheirs := e.R.TreeEntry(theirs, p); !inTheirs {
				// A file on one side is a folder on the other. The folder stays.
				rc := rawConflict{Path: p, Structural: true, Base: s[1], Ours: s[2], Theirs: s[3], Why: "a file on one side is a folder on the other; the folder was kept"}
				if i := strings.LastIndex(p, "~"); i > 0 {
					rc.Path = p[:i]
				}
				edits[p] = side{}
				confs = append(confs, rc)
				continue
			}
		}
		r, err := e.merge3(p, s[1], s[2], s[3])
		if err == nil {
			edits[p] = r
			continue
		}
		edits[p] = s[3]
		confs = append(confs, rawConflict{Path: p, Base: s[1], Ours: s[2], Theirs: s[3], Why: err.Error()})
	}
	// Scenes git merged line by line are merged again by meaning, because a
	// clean text merge can still be a broken scene.
	bases, _ := e.R.Run("merge-base", "--all", ours, theirs)
	if bl := strings.Fields(bases); len(bl) == 1 {
		dt, err := e.R.Diff(bl[0], theirs)
		if err != nil {
			return "", nil, err
		}
		do, err := e.R.Diff(bl[0], ours)
		if err != nil {
			return "", nil, err
		}
		mine := map[string]bool{}
		for _, c := range do {
			mine[c.Path] = c.Status == "M"
		}
		for _, c := range dt {
			if _, done := edits[c.Path]; done || c.Status != "M" || !mine[c.Path] || !tscn.Handles(c.Path) {
				continue
			}
			b, _ := e.R.TreeEntry(bl[0], c.Path)
			o, _ := e.R.TreeEntry(ours, c.Path)
			t, _ := e.R.TreeEntry(theirs, c.Path)
			r, err := e.merge3(c.Path, side(b), side(o), side(t))
			if err != nil {
				confs = append(confs, rawConflict{Path: c.Path, Base: side(b), Ours: side(o), Theirs: side(t), Why: err.Error()})
				r = side(t)
			}
			edits[c.Path] = r
		}
	}
	tree, err := e.editTree(m.tree, edits)
	return tree, confs, err
}

// editTree returns tree with some files replaced (or removed, for a zero side).
func (e *Engine) editTree(tree string, edits map[string]side) (string, error) {
	if len(edits) == 0 {
		return tree, nil
	}
	idx := filepath.Join(e.R.JamDir, "index.edit")
	_ = os.Remove(idx)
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
