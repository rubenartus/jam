package engine

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"jam/internal/gitx"
)

// looseMany is how many single objects are too many. Git itself cleans up at
// 6700, but its own cleaning is off: it could remove versions that only jam's
// notes still refer to.
var looseMany = 5000

// Tidy keeps git's database small and quick through days of small commits. It
// packs what belongs to the history and removes old presence notes. Nothing
// else is ever removed. It may run while a sync is going on.
func (e *Engine) Tidy() error {
	objects := filepath.Join(e.R.CommonDir(), "objects")
	n := 0
	for _, d := range []string{"17", "5b", "a3", "e8"} { // a sample; names are evenly spread
		es, _ := os.ReadDir(filepath.Join(objects, d))
		n += len(es)
	}
	if n*64 < looseMany {
		return nil
	}
	if _, err := e.R.RunOpt(gitx.Opt{Timeout: 30 * time.Minute}, "-c", "pack.threads=1", "-c", "pack.windowMemory=100m", "-c", "core.bigFileThreshold=2m", "repack", "-d", "-l", "-q"); err != nil {
		return err
	}
	return e.dropPresence(objects)
}

// dropPresence removes the notes about who is around that newer ones have
// replaced: a commit without a parent, its folder and its one file. The file
// has the time in it, so nothing else can be using it.
func (e *Engine) dropPresence(objects string) error {
	var ids []string
	ds, _ := filepath.Glob(filepath.Join(objects, "[0-9a-f][0-9a-f]"))
	for _, d := range ds {
		es, _ := os.ReadDir(d)
		for _, x := range es {
			if len(x.Name()) != e.hexLen-2 {
				continue
			}
			if fi, err := x.Info(); err == nil && time.Since(fi.ModTime()) > presenceOld {
				ids = append(ids, filepath.Base(d)+x.Name())
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	in := []byte(strings.Join(ids, "\n") + "\n")
	out, err := e.R.RunOpt(gitx.Opt{Stdin: in, Timeout: 10 * time.Minute}, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return err
	}
	var commits []string
	for _, l := range strings.Split(out, "\n") {
		if id, ok := strings.CutSuffix(l, " commit"); ok {
			commits = append(commits, id)
		}
	}
	refs, err := e.R.Run("for-each-ref", "--format=%(objectname)")
	if err != nil {
		return err
	}
	for len(commits) > 0 {
		part := commits[:min(len(commits), 500)]
		commits = commits[len(part):]
		var ask strings.Builder
		for _, id := range part {
			if !strings.Contains(refs, id) {
				ask.WriteString(id + "\n")
			}
		}
		if ask.Len() == 0 {
			continue
		}
		out, err := e.R.RunOpt(gitx.Opt{Stdin: []byte(ask.String()), Timeout: 5 * time.Minute}, "log", "--stdin", "--no-walk=unsorted", "--format=%H %T%x00%P%x00%B%x01")
		if err != nil {
			return err
		}
		for _, rec := range strings.Split(out, "\x01") {
			f := strings.Split(strings.TrimSpace(rec), "\x00")
			if len(f) != 3 || f[1] != "" || strings.TrimSpace(f[2]) != "jam: presence" {
				continue
			}
			id, tree, _ := strings.Cut(f[0], " ")
			ls, err := e.R.Run("ls-tree", tree)
			w := strings.Fields(ls)
			if err != nil || len(w) != 4 || w[3] != "state.json" {
				continue
			}
			for _, x := range []string{id, tree, w[2]} { // from the top, so that a crash leaves nothing dangling
				_ = os.Remove(filepath.Join(objects, x[:2], x[2:]))
			}
		}
	}
	return nil
}

var presenceOld = time.Hour
