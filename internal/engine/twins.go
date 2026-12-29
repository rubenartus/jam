package engine

import (
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
)

// Two files whose names differ only in upper and lower case can come from
// Linux. A disk that ignores case has room for one of them. The other is held:
// it stays as it is for everybody else, and never gets the content of the first.

// twins returns, for a commit, each file that has no place here, and the file
// that has it ("" if that is a folder).
func (e *Engine) twins(rev string) (map[string]string, error) {
	if !e.icase || rev == "" {
		return nil, nil
	}
	out, err := e.R.Run("ls-tree", "-r", "-z", "--name-only", rev)
	if err != nil {
		return nil, err
	}
	dirs := map[string]bool{}
	same := map[string][]string{}
	for _, p := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		l := strings.ToLower(p)
		same[l] = append(same[l], p)
		for d := path.Dir(l); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	t := map[string]string{}
	for l, ps := range same {
		if dirs[l] {
			for _, p := range ps {
				t[p] = ""
			}
			continue
		}
		if len(ps) < 2 {
			continue
		}
		w, err := e.winner(rev, ps)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			if p != w {
				t[p] = w
			}
		}
	}
	return t, nil
}

// winner tells which of the names the file on disk belongs to.
func (e *Engine) winner(rev string, ps []string) (string, error) {
	sort.Strings(ps)
	for _, p := range ps {
		if h, ok := e.st.Held[p]; ok && h.Twin != "" {
			return h.Twin, nil
		}
	}
	if d, err := e.readDisk(ps[0]); err == nil && d.ID != "" {
		for _, p := range ps {
			for _, r := range []string{"HEAD", rev} {
				if s, err := e.R.EntryAt(r, p); err != nil {
					return "", err
				} else if s.ID == d.ID {
					return p, nil
				}
			}
		}
		es, _ := os.ReadDir(path.Dir(e.disk(ps[0])))
		for _, x := range es {
			for _, p := range ps {
				if x.Name() == path.Base(p) {
					return p, nil
				}
			}
		}
	}
	return ps[0], nil
}

func (e *Engine) warnTwin(p, w string) {
	if w == "" {
		w = "a folder"
	}
	e.warnOnce("case", fmt.Sprintf("%s and %s differ only in upper and lower case. This computer's disk cannot hold both, so %s is missing here. The others still have it. Ask somebody on Linux to rename one of them.", p, w, p))
}

// holdTwins finds twins that came with a clone or a commit by hand.
func (e *Engine) holdTwins(head string) error {
	if !e.icase || head == e.twinsAt {
		return nil
	}
	t, err := e.twins(head)
	if err != nil {
		return err
	}
	for p, w := range t {
		if _, held := e.st.Held[p]; !held {
			te, err := e.R.EntryAt(head, p)
			if err != nil {
				return err
			}
			s := side(te)
			e.st.Held[p] = Held{Reason: ReasonLocal, Base: s, Shared: &s, Twin: w}
			e.warnTwin(p, w)
		}
	}
	e.twinsAt = head
	return e.save()
}

// addTwins records the file on disk under its own name. "git add" could put it
// under the other one.
func (e *Engine) addTwins() error {
	now := map[string]side{}
	for _, h := range e.st.Held {
		if h.Twin == "" {
			continue
		}
		if _, held := e.st.Held[h.Twin]; held {
			continue
		}
		s, err := e.readDisk(h.Twin)
		if err != nil {
			return err
		}
		now[h.Twin] = s
	}
	if len(now) == 0 {
		return nil
	}
	_, err := e.idxIn(e.indexInfo(now), "update-index", "-z", "--index-info")
	return err
}

// freeTwin puts a file in its place once the other name is gone.
func (e *Engine) freeTwin(p string) (bool, error) {
	t, err := e.twins("HEAD")
	if err != nil {
		return false, err
	}
	if _, still := t[p]; still {
		return false, nil
	}
	s, err := e.R.EntryAt("HEAD", p)
	if err != nil {
		return false, err
	}
	if s.ID != "" {
		at, err := e.see(p)
		if err != nil || at != (stamp{}) {
			return false, err
		}
		if done, err := e.writeDisk(p, side(s), at); err != nil || !done {
			return false, err
		}
	}
	delete(e.st.Held, p)
	return true, nil
}
