package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"jam/internal/gitx"
)

// Everything jam writes into the project goes through this file. A new version
// is prepared outside the project and then swapped with the old one in a
// single step. What comes out of the swap is looked at: if a program saved the
// file at that very moment, its version goes back and is combined later.

// stamp tells whether a file was touched. The zero stamp means: no file.
type stamp struct {
	mode         fs.FileMode
	size         int64
	mtime, ctime int64
	ino          uint64
}

func stampOf(p string) (stamp, error) {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return stamp{}, nil
	}
	if err != nil {
		return stamp{}, err
	}
	return stampFrom(fi), nil
}

func stampFrom(fi fs.FileInfo) stamp {
	ct, ino := statExtra(fi)
	return stamp{fi.Mode(), fi.Size(), fi.ModTime().UnixNano(), ct, ino}
}

// same ignores the time that a rename itself changes.
func (s stamp) same(t stamp) bool { s.ctime = t.ctime; return s == t }

func fileOrLink(m fs.FileMode) bool { return m.IsRegular() || m&fs.ModeSymlink != 0 }

// see is stampOf for a path in the project. What lies behind a link is not in
// the project.
func (e *Engine) see(p string) (stamp, error) {
	if e.blocker(p) != "" {
		return stamp{}, nil
	}
	return stampOf(e.disk(p))
}

// blocker returns the first parent of p that exists and is not a real folder.
func (e *Engine) blocker(p string) string {
	for i, c := range p {
		if c != '/' {
			continue
		}
		fi, err := os.Lstat(e.disk(p[:i]))
		if err != nil {
			return ""
		}
		if !fi.IsDir() {
			return p[:i]
		}
	}
	return ""
}

// setAside keeps something that only exists here but whose place is needed.
func (e *Engine) setAside(p string) error {
	to, err := e.keepAs(p)
	if err != nil {
		return err
	}
	if err := os.Rename(e.disk(p), to); err != nil {
		return err
	}
	step("set aside")
	rel, _ := filepath.Rel(e.R.Root, to)
	e.warnOnce("kept", fmt.Sprintf("%s was only on this computer, and a shared file needs its place. Yours is now %s", p, rel))
	return nil
}

// ownFolder makes sure that .jam/local is a real folder of this project. As a
// link it would carry private files to some other place.
func (e *Engine) ownFolder() error {
	for _, d := range []string{".jam", ".jam/local"} {
		if fi, err := os.Lstat(e.disk(d)); err == nil && !fi.IsDir() {
			if err := os.Remove(e.disk(d)); err != nil {
				return err
			}
			e.warnOnce("unsafe", fmt.Sprintf("%s was not a folder but a link or a file. jam removed it, because it keeps private files there.", d))
		}
	}
	return os.MkdirAll(e.disk(".jam/local"), 0o755)
}

func (e *Engine) keepAs(p string) (string, error) {
	if err := e.ownFolder(); err != nil {
		return "", err
	}
	dir := filepath.Join(e.R.Root, ".jam", "local", "kept")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	n := path.Base(p)
	if len(n) > 150 {
		n = n[len(n)-150:]
	}
	for i := time.Now().UnixMilli(); ; i++ {
		if to := filepath.Join(dir, fmt.Sprintf("%d-%s", i, n)); !exists(to) {
			return to, nil
		}
	}
}

// staging is a folder for files that are about to be moved into the project.
type staging struct {
	e    *Engine
	dir  string
	sub  string // "new" while files are prepared, then "ready"
	n    int
	outs []out
	left bool // something went wrong: rescue has to look through it
}

const oldDir = ".jam-old-" // in "ready", for files that were deleted

type out struct {
	p, bin string
	was    stamp
	gone   bool // deleted, not replaced
}

func (e *Engine) stage() (*staging, error) {
	dir := e.R.JamDir
	if !sameDevice(dir, e.R.Root) {
		dir = filepath.Join(e.R.Root, ".jam", "local")
		if err := e.ownFolder(); err != nil {
			return nil, err
		}
	}
	if err := e.rescue(); err != nil {
		return nil, err
	}
	dir = filepath.Join(dir, "incoming")
	if err := os.MkdirAll(filepath.Join(dir, "new"), 0o755); err != nil {
		return nil, err
	}
	return &staging{e: e, dir: dir, sub: "new"}, nil
}

func (s *staging) close() {
	if !s.left {
		_ = os.RemoveAll(s.dir)
	}
}
func (s *staging) at(p string) string { return filepath.Join(s.dir, s.sub, filepath.FromSlash(p)) }

// bin is where p goes when it is deleted. The path shows what it was.
func (s *staging) bin(p string) (string, error) {
	s.n++
	b := s.at(fmt.Sprintf("%s%d/%s", oldDir, s.n, p))
	return b, os.MkdirAll(filepath.Dir(b), 0o755)
}

// flushed tells tests what has safely reached the disk.
var flushed = func(p string) {}

// ready ends the preparation. The new files are on the disk before the first
// one gets its place: after a power failure an empty file would pass for
// somebody's work.
func (s *staging) ready() error {
	todo := make(chan string)
	errs := make(chan error, 8)
	for i := 0; i < cap(errs); i++ {
		go func() {
			var bad error
			for f := range todo {
				h, err := os.Open(f)
				if err != nil {
					bad = err
					continue
				}
				// On a Mac this only hands it to the drive, which is quick.
				// Saving jam's notes afterwards makes the drive write it all.
				if err := syscall.Fsync(int(h.Fd())); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
					bad = fmt.Errorf("could not write %s: %w", f, err)
				} else {
					flushed(strings.TrimPrefix(f, s.at("")+"/"))
				}
				h.Close()
			}
			errs <- bad
		}()
	}
	err := filepath.WalkDir(s.at(""), func(f string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			todo <- f
		}
		return err
	})
	close(todo)
	for i := 0; i < cap(errs); i++ {
		err = errors.Join(err, <-errs)
	}
	if err != nil {
		return err
	}
	if err := os.Rename(s.at(""), filepath.Join(s.dir, "ready")); err != nil {
		return err
	}
	s.sub = "ready"
	step("ready")
	return nil
}

// checkout lets git write these files of an index, with all its filters. It
// happens outside the project, so a full disk or a failed download is harmless.
func (s *staging) checkout(index string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	w := filepath.Join(s.dir, "new")
	_, err := s.e.R.RunOpt(gitx.Opt{Dir: w, Timeout: 30 * time.Minute, Stdin: []byte(strings.Join(paths, "\x00") + "\x00"),
		Env: []string{"GIT_INDEX_FILE=" + index, "GIT_DIR=" + s.e.R.GitDir, "GIT_WORK_TREE=" + w}}, "checkout-index", "-f", "-z", "--stdin")
	return err
}

// place moves the prepared version of p into the project. want is what was
// there when the update was worked out. False means that something else is
// there now, which is left alone.
func (s *staging) place(p string, want stamp) (bool, error) {
	e, src, dst := s.e, s.at(p), s.e.disk(p)
	ours, err := stampOf(src)
	if err != nil {
		return false, err
	}
	defer func() {
		if now, err := stampOf(dst); err == nil && now.same(ours) {
			e.written(p, now)
		}
	}()
	for b := e.blocker(p); b != ""; b = e.blocker(p) {
		if err := e.setAside(b); err != nil {
			return false, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	if fi, err := os.Lstat(dst); err == nil && fi.IsDir() {
		dropEmpty(dst)
		if exists(dst) {
			if err := e.setAside(p); err != nil {
				return false, err
			}
		}
	}
	for i := 0; i < 5; i++ {
		now, err := stampOf(dst)
		if err != nil {
			return false, err
		}
		if now != want {
			return false, nil
		}
		if beforeSwap != nil {
			beforeSwap(p)
		}
		if now == (stamp{}) {
			err = renameNew(src, dst)
			if errors.Is(err, fs.ErrExist) {
				return false, nil
			}
		} else if err = exchange(src, dst); err == nil {
			step("swapped")
			return s.check(out{p: p, bin: src, was: want})
		}
		switch {
		case err == nil:
			step("placed")
			return true, nil
		case errors.Is(err, fs.ErrNotExist):
			continue // it vanished just now: look again
		case errors.Is(err, syscall.EXDEV): // a disk mounted inside the project
			if src, err = nearby(src, dst); err != nil {
				return false, err
			}
			defer os.Remove(src)
		case noExchange(err): // the disk cannot swap: the shortest gap there is
			return true, os.Rename(src, dst)
		default:
			return false, err
		}
	}
	return false, nil
}

// remove takes p out of the project, under the same rules.
func (s *staging) remove(p string, want stamp) (bool, error) {
	dst := s.e.disk(p)
	now, err := s.e.see(p)
	if err != nil || now == (stamp{}) {
		return true, err
	}
	if now.mode.IsDir() {
		_ = os.Remove(dst) // a submodule that was never filled
		return true, nil
	}
	if now != want {
		return false, nil
	}
	if beforeSwap != nil {
		beforeSwap(p)
	}
	bin, err := s.bin(p)
	if err != nil {
		return false, err
	}
	err = os.Rename(dst, bin)
	step("removed")
	if errors.Is(err, syscall.EXDEV) {
		return true, os.Remove(dst)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	ok, err := s.check(out{p: p, bin: bin, was: want, gone: true})
	if ok {
		for d := filepath.Dir(dst); len(d) > len(s.e.R.Root) && os.Remove(d) == nil; d = filepath.Dir(d) {
		}
	}
	return ok, err
}

// check looks at what was taken out of the project. If somebody had changed it
// or is writing to it, it goes back.
func (s *staging) check(o out) (bool, error) {
	now, err := stampOf(o.bin)
	if err != nil {
		return false, err
	}
	if now.same(o.was) && !beingWritten(o.bin) {
		o.was = now
		s.outs = append(s.outs, o)
		return true, nil
	}
	return false, s.giveBack(o)
}

func (s *staging) giveBack(o out) (err error) {
	defer func() { s.left = s.left || err != nil }() // it is only in there
	dst := s.e.disk(o.p)
	if !o.gone {
		ours, err := stampOf(dst)
		if err == nil && ours != (stamp{}) {
			if err = exchange(o.bin, dst); err == nil {
				step("given back")
				if now, _ := stampOf(o.bin); now.same(ours) {
					return nil
				}
				// Saved once more between the two swaps: the newest stays.
				_ = exchange(o.bin, dst)
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err == nil && renameNew(o.bin, dst) == nil {
		return nil
	}
	to, err := s.e.keepAs(o.p)
	if err == nil {
		err = os.Rename(o.bin, to)
	}
	return err
}

// late looks once more at everything that was taken out: a program that had
// the file open may have written to it since. It returns those paths.
func (s *staging) late() (ps []string, err error) {
	for _, o := range s.outs {
		if now, _ := stampOf(o.bin); now == (stamp{}) || now.same(o.was) {
			continue
		}
		if err := s.giveBack(o); err != nil {
			return ps, err
		}
		ps = append(ps, o.p)
	}
	s.outs = nil
	return ps, nil
}

// beforeSwap lets tests save a file at the worst moment.
var beforeSwap func(p string)

// dropEmpty removes a folder that holds nothing but empty folders.
func dropEmpty(d string) {
	es, _ := os.ReadDir(d)
	for _, x := range es {
		if !x.IsDir() {
			return
		}
		dropEmpty(filepath.Join(d, x.Name()))
	}
	_ = os.Remove(d)
}

// nearby copies a prepared file next to where it belongs.
func nearby(src, dst string) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(dst), ".x.jam-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer f.Close()
	fi, err := os.Lstat(src)
	if err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		var l string
		if l, err = os.Readlink(src); err == nil {
			_ = os.Remove(tmp)
			err = os.Symlink(l, tmp)
		}
	} else if err == nil {
		var in *os.File
		if in, err = os.Open(src); err == nil {
			_, err = io.Copy(f, in)
			in.Close()
		}
		if err == nil {
			err = f.Chmod(fi.Mode().Perm())
		}
	}
	if err != nil {
		os.Remove(tmp)
	}
	return tmp, err
}

// linkNew is renameNew for disks that cannot do it in one step.
func linkNew(a, b string) error {
	err := os.Link(a, b)
	if err == nil {
		return os.Remove(a)
	}
	if errors.Is(err, fs.ErrExist) || exists(b) {
		return fs.ErrExist
	}
	return os.Rename(a, b)
}

func sameDevice(a, b string) bool {
	x, e1 := os.Stat(a)
	y, e2 := os.Stat(b)
	if e1 != nil || e2 != nil {
		return true
	}
	s, ok1 := x.Sys().(*syscall.Stat_t)
	t, ok2 := y.Sys().(*syscall.Stat_t)
	return !ok1 || !ok2 || s.Dev == t.Dev
}
