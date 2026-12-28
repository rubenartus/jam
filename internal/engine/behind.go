package engine

import (
	"os"
	"path"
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
	case ".tscn", ".tres", ".gd", ".gdshader", ".gdshaderinc", ".godot", ".cs", ".json", ".txt", ".md", ".cfg", ".csv", ".ini":
		return true
	}
	return false
}

func (e *Engine) land(p string, base, disk side) int64 {
	if base.ID == "" || !editable(p) || !e.H.EditorOpen() {
		return 0
	}
	if e.st.Behind == nil {
		e.st.Behind = map[string][]Step{}
	}
	e.st.Gen++
	e.st.Behind[p] = append(e.caught(p), Step{Gen: e.st.Gen, At: time.Now().UnixMilli(), Base: base, Disk: disk})
	return e.st.Gen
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
			delete(e.st.Behind, c.Path)
			continue
		}
		e.st.Behind[c.Path] = l
		if n := (side{c.New[0], c.New[1]}); n == l[len(l)-1].Disk || n.ID == "" {
			continue // jam's own work, or deleted on purpose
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
