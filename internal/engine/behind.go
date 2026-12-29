package engine

import (
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"jam/internal/gitx"
)

// An editor keeps files in memory. After a new version has landed on disk, it
// holds the old one until it has reloaded, and saving would silently bring the
// old one back. So every landing is remembered, with the version from before,
// until the editor says that it has caught up. Whatever is written to such a
// file meanwhile is taken to come from the old version and is combined with
// the new one. For a program that knew the new version the result is the same.

// Step is one landing an editor may not have noticed yet.
type Step struct {
	Gen  int64 `json:"gen"`
	At   int64 `json:"at"`
	Base side  `json:"base"` // what was there before
	Disk side  `json:"disk"` // what jam wrote
}

func editable(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".tscn", ".tres", ".gd", ".gdshader", ".gdshaderinc", ".godot", ".cs", ".json", ".txt", ".md", ".cfg", ".csv", ".ini",
		".scn", ".res", ".material", ".theme":
		return true
	}
	return false
}

func (e *Engine) land(p string, base, disk side) int64 {
	if base.ID == "" || !editable(p) {
		return 0
	}
	if e.st.Behind == nil {
		e.st.Behind = map[string][]Step{}
	}
	e.st.Gen++
	e.st.Behind[p] = append(e.recent(p), Step{Gen: e.st.Gen, At: time.Now().UnixMilli(), Base: base, Disk: disk})
	return e.st.Gen
}

// Writer says who wrote what is on disk now, as far as that is known.
type Writer int

const (
	Unknown Writer = iota
	Editor         // an open editor, which therefore has it
	Other          // an agent, a command, another program
)

// anonymous is a change made on this computer by nobody knows whom.
type anonymous struct {
	old side
	at  time.Time
}

// foreign says whether the file on disk was written by an agent or another
// program, not by the editor. The hub answers for an agent only once, so the
// answer is kept for as long as the file stays the same.
func (e *Engine) foreign(p string) bool {
	at, err := e.see(p)
	if err != nil || e.isOwn(p) {
		return false
	}
	if e.H.AgentWrote(p) || e.H.Writer(p) == Other {
		if e.others == nil {
			e.others = map[string]stamp{}
		}
		e.others[p] = at
	}
	was, ok := e.others[p]
	return ok && was == at
}

// Seen stores what an agent has just written. An editor may replace it within
// a second, before the next sync has had a look. It does not wait for a sync.
func (e *Engine) Seen(p string) {
	if !e.H.EditorOpen() || !editable(p) {
		return
	}
	s, err := e.readDisk(p)
	if err == nil && s.ID != "" {
		e.remember(p, s)
	}
}

// agentNote is what an agent wrote, and when jam heard of it.
type agentNote struct {
	side side
	at   time.Time
}

// forgetAgents drops what agents wrote to these files before the commit that
// holds them now was begun.
func (e *Engine) forgetAgents(paths []string, begun time.Time) {
	e.notedMu.Lock()
	defer e.notedMu.Unlock()
	for _, p := range paths {
		if e.noted[p].at.Before(begun) {
			delete(e.noted, p)
		}
	}
}

func (e *Engine) remember(p string, s side) {
	e.notedMu.Lock()
	defer e.notedMu.Unlock()
	if e.noted == nil {
		e.noted = map[string]agentNote{}
	}
	e.noted[p] = agentNote{s, time.Now()}
}

// replaced takes out what an agent wrote to a file, if an editor has saved
// something else over it since.
func (e *Engine) replaced(p string) (side, bool) {
	e.notedMu.Lock()
	n, ok := e.noted[p]
	e.notedMu.Unlock()
	s := n.side
	if !ok {
		return side{}, false
	}
	now, err := e.readDisk(p)
	if err != nil {
		return side{}, false
	}
	over := now != s && now.ID != "" && e.H.Writer(p) == Editor
	e.notedMu.Lock()
	defer e.notedMu.Unlock()
	if e.noted[p] == n && over {
		delete(e.noted, p)
	}
	return s, over
}

// keepAgents records what an agent wrote and an editor replaced at once, as if
// there had been a sync in between. The index is at head.
func (e *Engine) keepAgents(head string) (string, error) {
	begun := time.Now()
	e.notedMu.Lock()
	var ps []string
	for p := range e.noted {
		ps = append(ps, p)
	}
	e.notedMu.Unlock()
	for _, p := range ps {
		if _, held := e.st.Held[p]; held || head == "" {
			continue // release looks after it
		}
		s, over := e.replaced(p)
		if s.ID == "" {
			continue
		}
		t, err := e.R.EntryAt(head, p)
		if err != nil {
			e.remember(p, s)
			return head, err
		}
		old := side(t)
		if old.ID == "" && over || old == s {
			e.forgetAgents([]string{p}, begun)
			continue
		}
		if !over {
			continue
		}
		fail := func(err error) (string, error) {
			e.remember(p, s)
			_ = os.Remove(e.index())
			return head, err
		}
		if _, err := e.idxIn(e.indexInfo(map[string]side{p: s}), "update-index", "-z", "--index-info"); err != nil {
			return fail(err)
		}
		tree, err := e.idx("write-tree")
		if err != nil {
			return fail(err)
		}
		agents, intent := e.H.WhoTouched([]string{p})
		msg := e.message([]gitx.Change{{Path: p, Status: "M"}}, agents, intent)
		id, err := e.R.RunOpt(gitx.Opt{Stdin: []byte(msg), Env: e.identity()}, "commit-tree", strings.TrimSpace(tree), "-F", "-", "-p", head)
		if err != nil {
			return fail(err)
		}
		id = strings.TrimSpace(id)
		e.H.AgentWrote(p) // that was this one
		g := e.land(p, old, s)
		if err := e.save(); err != nil {
			return fail(err)
		}
		if err := e.moveHead(id, head); err != nil {
			return fail(e.blocked(err))
		}
		e.H.Wrote(p, g)
		return id, nil
	}
	return head, nil
}

// note remembers a local change until it is clear who made it. Commands,
// scripts and other editors do not tell jam what they write.
func (e *Engine) note(p string, old, now side) {
	if !e.H.EditorOpen() || !editable(p) || old.ID == "" || now.ID == "" {
		return
	}
	if e.fresh == nil {
		e.fresh = map[string]anonymous{}
	}
	if f, ok := e.fresh[p]; ok {
		old = f.old
	}
	e.fresh[p] = anonymous{old, time.Now()}
}

// settle tells the editor about local changes it did not make itself.
func (e *Engine) settle() error {
	if len(e.fresh) == 0 {
		return nil
	}
	unsaved := e.H.Unsaved()
	did := false
	for p, f := range e.fresh {
		h, held := e.st.Held[p]
		if held && h.Reason != ReasonUnsaved {
			continue
		}
		w := e.H.Writer(p)
		switch {
		case w == Editor:
			delete(e.fresh, p)
		case w == Other || e.H.AgentWrote(p):
			disk, err := e.R.EntryAt("HEAD", p)
			if err != nil {
				return err
			}
			delete(e.fresh, p)
			if held {
				disk = gitx.Entry(h.Base) // what is in the folder, not what waits
			}
			if g := e.land(p, f.old, side(disk)); g > 0 {
				if l := e.st.Behind[p]; l[0].At > f.at.UnixMilli() {
					l[0].Base = f.old // what came from others meanwhile is on top of this
				}
				e.H.Wrote(p, g)
				did = true
			}
		case !unsaved[p] && time.Since(f.at) > 3*time.Second, time.Since(f.at) > time.Minute:
			delete(e.fresh, p)
			e.H.Wrote(p, 0) // it looks whether it has that already
		}
	}
	if did {
		return e.save()
	}
	return nil
}

const loading = 10 * time.Minute

// recent returns the steps that still matter. Without an editor that reports,
// one may be starting right now: Godot reads files long before its plugin runs.
func (e *Engine) recent(p string) []Step {
	if e.H.EditorOpen() {
		return e.caught(p)
	}
	l := e.st.Behind[p]
	for len(l) > 0 && time.Since(time.UnixMilli(l[0].At)) > loading {
		l = l[1:]
	}
	return l
}

// doubtful lists the files that asking has to look at.
func (e *Engine) doubtful() map[string]bool {
	m := map[string]bool{}
	for p := range e.st.Behind {
		m[p] = true
	}
	e.notedMu.Lock()
	defer e.notedMu.Unlock()
	for p := range e.noted {
		m[p] = true
	}
	return m
}

// asking says whether a file was changed under an editor that may have an old
// version, and it is not clear yet who did it. An editor tells within two seconds.
func (e *Engine) asking(p string) bool {
	e.notedMu.Lock()
	n, noted := e.noted[p] // what an agent wrote last
	e.notedMu.Unlock()
	known := n.side
	if !noted {
		l := e.caught(p)
		if len(l) == 0 {
			return false
		}
		known = l[len(l)-1].Disk
	}
	at, err := e.see(p)
	if err != nil || at == (stamp{}) {
		return false
	}
	if now, err := e.readDisk(p); err != nil || now == known || e.isOwn(p) {
		return false
	}
	w := e.H.Writer(p)
	if noted && w == Editor {
		return true // known only since a moment ago: keepAgents has to see it first
	}
	return w == Unknown && time.Since(time.Unix(0, at.mtime)) < 5*time.Second && !e.foreign(p)
}

// caught returns the steps that some editor has not taken yet.
func (e *Engine) caught(p string) []Step {
	var keep []Step
	for _, s := range e.st.Behind[p] {
		if e.H.EditorHolds(p, s.Gen, s.At) {
			keep = append(keep, s)
		}
	}
	return keep
}

// stale finds changed files that were saved from an older version, and holds
// them back so that release combines both.
func (e *Engine) stale(ch []gitx.Change) (bool, error) {
	hit := false
	old := map[string]side{}
	for _, c := range ch {
		l := e.st.Behind[c.Path]
		if len(l) == 0 {
			continue
		}
		if l = e.caught(c.Path); len(l) == 0 {
			if e.H.EditorOpen() {
				delete(e.st.Behind, c.Path)
			}
			continue
		}
		e.st.Behind[c.Path] = l
		if n := (side{c.New[0], c.New[1]}); n == l[len(l)-1].Disk || n.ID == "" {
			continue // jam's own work, or deleted on purpose
		}
		if e.foreign(c.Path) {
			continue // written by somebody who has read what is there
		}
		now := side{c.Old[0], c.Old[1]}
		e.st.Held[c.Path] = Held{Reason: ReasonUnsaved, Base: l[0].Base, Shared: &now}
		old[c.Path] = side{c.Old[0], c.Old[1]}
		hit = true
	}
	if !hit {
		return false, nil
	}
	// The index already has the new content; a held file must not be in there.
	if _, err := e.idxIn(e.indexInfo(old), "update-index", "-z", "--index-info"); err != nil {
		_ = os.Remove(e.index())
	}
	return true, e.save()
}

var usesRe = regexp.MustCompile(`path="res://([^"]+)"`)

// needed lists the files that unsaved scenes use, directly or through others,
// each with such a scene. Godot refuses to save a scene when a file it uses is
// gone, so these must not disappear before it is saved.
func (e *Engine) needed(unsaved map[string]bool) map[string]string {
	m := map[string]string{}
	for scene := range unsaved {
		todo, seen := []string{scene}, map[string]bool{scene: true}
		for len(todo) > 0 {
			p := todo[0]
			todo = todo[1:]
			if x := path.Ext(p); x != ".tscn" && x != ".tres" {
				continue
			}
			at, err := e.see(p)
			if err != nil || !at.mode.IsRegular() || at.size > 50<<20 {
				continue
			}
			b, err := os.ReadFile(e.disk(p))
			if err != nil {
				continue
			}
			root := path.Dir(p) // the Godot project may be a folder in the repository
			for root != "." && !exists(e.disk(path.Join(root, "project.godot"))) {
				root = path.Dir(root)
			}
			for _, u := range usesRe.FindAllSubmatch(b, -1) {
				q := path.Join(root, string(u[1]))
				if seen[q] {
					continue
				}
				seen[q] = true
				todo = append(todo, q)
				for _, x := range []string{"", ".uid", ".import"} {
					m[q+x] = scene
				}
			}
		}
	}
	return m
}
