package tscn

import (
	"errors"
	"fmt"
	"strings"
)

// Check tells whether Godot could open the text: every resource it uses is
// there, and no two nodes have the same place.
func Check(text string) error {
	d, err := parse(text)
	if err != nil {
		return err
	}
	c := &Conflict{}
	ids, paths := map[string]bool{}, map[string]bool{}
	for _, s := range d.secs {
		ids[s.key] = true
		if s.kind == "node" {
			if p := nodePath(s); paths[p] {
				c.Reasons = append(c.Reasons, "two nodes are called "+p)
			} else {
				paths[p] = true
			}
		}
	}
	look := func(s *section, raw string) {
		calls(raw, func(fn, id string) (string, bool) {
			if k := resourceKind[fn]; k != "" && !ids[k+":"+id] {
				c.Reasons = append(c.Reasons, fmt.Sprintf("%s uses %s %s, which is not there", label(s), k, id))
			}
			return "", false
		})
	}
	for _, s := range d.secs {
		look(s, s.header)
		for _, p := range s.props {
			look(s, p.raw)
		}
	}
	if len(c.Reasons) > 0 {
		return c
	}
	return nil
}

// MergeImport combines the settings in two .import files. Godot writes the
// rest of the file itself, so there theirs wins, which everyone else has.
// base is empty if both made the file.
// An error that is no *Conflict means: take theirs as a whole.
func MergeImport(base, ours, theirs string) (string, error) {
	var d [3]*doc
	for i, x := range []string{base, ours, theirs} {
		var err error
		if d[i], err = parse(x); err != nil {
			return "", err
		}
	}
	b, o, t := d[0], d[1], d[2]
	bi, oi, ti := b.index(), o.index(), t.index()
	get := func(m map[string]*section, sec, k string) string {
		if m[sec] == nil {
			return ""
		}
		v, _ := m[sec].get(k)
		return strings.TrimSpace(v)
	}
	c := &Conflict{}
	const settings = "[params]"
	empty := &section{}
	params := func(m map[string]*section) *section {
		if m[settings] == nil {
			return empty
		}
		return m[settings]
	}
	bp, op, tp := params(bi), params(oi), params(ti)
	if x, y := get(oi, "[remap]", "importer"), get(ti, "[remap]", "importer"); x != y {
		// Another importer has other settings: one file as a whole.
		switch was := get(bi, "[remap]", "importer"); {
		case was == y && tp.same(bp):
			return ours, nil
		case was == x && op.same(bp):
			return theirs, nil
		}
		c.Reasons = append(c.Reasons, fmt.Sprintf("it is imported as %s on one side and as %s on the other", orNone(x, true), orNone(y, true)))
		return "", c
	}
	if oi[settings] == nil || ti[settings] == nil {
		return "", errors.New("no settings")
	}
	for _, s := range t.secs {
		if x := oi[s.key]; x != nil {
			was := &Conflict{}
			m := mergeSection(bi[s.key], x, s, was)
			if s.key == settings {
				for _, k := range propKeys(m) {
					ov, ho := x.get(k)
					tv, ht := s.get(k)
					if bv, hb := bp.get(k); (hb || base == "") && ho && ht && ov != tv && ov != bv && tv != bv {
						c.Reasons = append(c.Reasons, fmt.Sprintf("the import setting %s is %s on one side and %s on the other", k, orNone(ov, true), orNone(tv, true)))
					}
				}
			}
			s.props, s.at = m.props, m.at
		}
	}
	if len(c.Reasons) > 0 {
		return "", c
	}
	return t.String(), nil
}
