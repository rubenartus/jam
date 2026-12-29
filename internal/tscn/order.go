package tscn

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

func secKeys(d *doc) []string {
	var l []string
	for _, s := range d.secs {
		l = append(l, s.key)
	}
	return l
}

func propKeys(s *section) []string {
	var l []string
	for _, p := range s.props {
		l = append(l, p.key)
	}
	return l
}

// frame puts what only mine has into theirs, each after the one it follows in
// mine, and further while skip says so.
func frame(theirs, mine []string, skip func(k, next string) bool) []string {
	const edge = "\x00edge" // stands before the first and after the last
	next := map[string]string{}
	last := edge
	for _, k := range theirs {
		next[last] = k
		last = k
	}
	next[last] = edge
	prev := edge
	for _, k := range mine {
		if _, ok := next[k]; ok {
			prev = k
			continue
		}
		at := prev
		if skip != nil {
			for n := next[at]; n != edge && skip(k, n); n = next[at] {
				at = n
			}
		}
		next[k] = next[at]
		next[at] = k
		prev = k
	}
	var out []string
	for k := next[edge]; k != edge; k = next[k] {
		out = append(out, k)
	}
	return out
}

// arrange orders the ones that were there before as both sides want them:
// for each two, the side that changed their order wins. What is new comes
// behind the one it follows on its side. False: the wishes contradict each other.
func arrange(list, b, o, t []string) ([]string, bool) {
	pos := func(l []string) map[string]int {
		m := map[string]int{}
		for i, k := range l {
			m[k] = i
		}
		return m
	}
	pb, po, pt := pos(b), pos(o), pos(t)
	var old []string
	for _, k := range list {
		_, x := pb[k]
		_, y := po[k]
		_, z := pt[k]
		if x && y && z {
			old = append(old, k)
		}
	}
	by := func(m map[string]int) []string {
		l := slices.Clone(old)
		sort.Slice(l, func(i, j int) bool { return m[l[i]] < m[l[j]] })
		return l
	}
	lb, lo, lt := by(pb), by(po), by(pt)
	want := lo
	switch {
	case slices.Equal(lb, lo) || slices.Equal(lo, lt):
		want = lt
	case slices.Equal(lb, lt):
	case len(old) > 5000:
		return list, false
	default:
		before := map[string]int{}
		for i, x := range lb {
			for _, y := range lb[i+1:] { // in the base, x comes before y
				if po[x] > po[y] || pt[x] > pt[y] {
					before[x]++
				} else {
					before[y]++
				}
			}
		}
		want = by(before)
		for i, k := range want {
			if before[k] != i {
				return list, false
			}
		}
	}
	in, all, inOld := pos(list), slices.Clone(want), pos(old)
	for _, side := range [][]string{t, o} {
		var l []string
		for _, k := range side {
			if _, ok := in[k]; ok {
				l = append(l, k)
			}
		}
		all = frame(all, l, func(_, next string) bool {
			_, x := inOld[next]
			_, y := po[next]
			return !x && !y
		})
	}
	return all, true
}

// siblings puts the children of each node in order. It decides what is drawn
// on top and where things are in a container.
func (d *doc) siblings(b, o, t *doc, c *Conflict) {
	group := func(x *doc) map[string][]string {
		m := map[string][]string{}
		for _, s := range x.secs {
			if p, ok := s.attrs["parent"]; ok && s.kind == "node" {
				m[p] = append(m[p], s.key)
			}
		}
		return m
	}
	gd, gb, gof, gt := group(d), group(b), group(o), group(t)
	secs := d.index()
	var parents []string
	for p := range gd {
		parents = append(parents, p)
	}
	sort.Strings(parents)
	moved := false
	for _, p := range parents {
		l, ok := arrange(gd[p], gb[p], gof[p], gt[p])
		if !ok {
			c.Reasons = append(c.Reasons, "both sides changed the order of the nodes under "+strings.TrimSuffix(unq(p), "@"))
		}
		moved = moved || !slices.Equal(l, gd[p])
		gd[p] = l
	}
	if !moved {
		return
	}
	// Each group goes into the slots it had. Parents before children is up to show.
	for i, s := range d.secs {
		if p, ok := s.attrs["parent"]; ok && s.kind == "node" {
			d.secs[i] = secs[gd[p][0]]
			gd[p] = gd[p][1:]
		}
	}
}

func rank(s *section) int {
	switch s.kind {
	case "ext_resource":
		return 1
	case "sub_resource":
		return 2
	case "connection":
		return 4
	case "editable":
		return 5
	}
	if s.header == "" || s.kind == "gd_scene" || s.kind == "gd_resource" {
		return 0
	}
	return 3
}

// sortKinds: Godot reads files first, then sub-resources, then nodes, and
// gives up when one comes too late.
func (d *doc) sortKinds(o, t *doc) {
	less := func(a, b *section) int { return rank(a) - rank(b) }
	if slices.IsSortedFunc(o.secs, less) && slices.IsSortedFunc(t.secs, less) {
		slices.SortStableFunc(d.secs, less)
	}
}

// sortUses puts each sub-resource before the ones that use it.
func (d *doc) sortUses(c *Conflict) {
	secs := map[string]*section{}
	var slots []int
	for i, s := range d.secs {
		if s.kind == "sub_resource" {
			secs[s.key] = s
			slots = append(slots, i)
		}
	}
	state := map[string]int{}
	var out []*section
	var visit func(s *section)
	visit = func(s *section) {
		state[s.key] = 1
		for _, p := range s.props {
			calls(p.raw, func(fn, id string) (string, bool) {
				if x := secs["sub_resource:"+id]; fn == "SubResource" && x != nil {
					switch state[x.key] {
					case 0:
						visit(x)
					case 1:
						c.Reasons = append(c.Reasons, fmt.Sprintf("%s and %s now use each other", label(s), label(x)))
					}
				}
				return "", false
			})
		}
		state[s.key] = 2
		out = append(out, s)
	}
	for _, i := range slots {
		if s := d.secs[i]; state[s.key] == 0 {
			visit(s)
		}
	}
	for n, i := range slots {
		d.secs[i] = out[n]
	}
}

func (d *doc) uniqueNames() string {
	seen := map[string]bool{}
	for _, s := range d.secs {
		if v, _ := s.get("unique_name_in_owner"); s.kind != "node" || strings.TrimSpace(v) != "true" || s.attrs["type"] == "" && s.attrs["instance"] == "" {
			continue
		}
		n := unq(s.attrs["name"])
		if seen[n] {
			return n
		}
		seen[n] = true
	}
	return ""
}

func sameType(a, b *doc) bool {
	x, y := a.index()["gd_resource"], b.index()["gd_resource"]
	return x == nil || y == nil || x.attrs["type"] == y.attrs["type"]
}

func sameBody(a, b *doc) bool {
	x, y := a.index()["resource"], b.index()["resource"]
	return x == nil || y == nil || x.same(y)
}

// ---- Properties that only make sense together

type delta struct {
	key  string
	o, t bool // who changed it
}

// changes lists what is not the same on both sides.
func changes(b, o, t *section) []delta {
	var l []delta
	seen := map[string]bool{}
	for _, s := range []*section{o, t, b} {
		for _, p := range s.props {
			if seen[p.key] {
				continue
			}
			seen[p.key] = true
			bv, hb := b.get(p.key)
			ov, ho := o.get(p.key)
			tv, ht := t.get(p.key)
			if ho != ht || ov != tv {
				l = append(l, delta{p.key, hb != ho || bv != ov, hb != ht || bv != tv})
			}
		}
	}
	return l
}

// numRe finds the numbers in names like item_3/text and tracks/0/keys.
var numRe = regexp.MustCompile(`[A-Za-z][_/](\d+)/`)

// entangled finds changes of different properties that still do not fit
// together.
func entangled(b, o, t *section) []string {
	if b.kind != "node" && b.kind != "sub_resource" && b.kind != "resource" {
		return nil
	}
	var why []string
	ch := changes(b, o, t)
	var byO, byT, frameO, frameT, boxO, boxT bool
	for _, x := range ch {
		byO, byT = byO || x.o, byT || x.t
		anchor := strings.HasPrefix(x.key, "anchor") || x.key == "layout_mode"
		if anchor || strings.HasPrefix(x.key, "offset_") {
			boxO, boxT = boxO || x.o, boxT || x.t
			if anchor {
				frameO, frameT = frameO || x.o, frameT || x.t
			}
		}
	}
	if !byO || !byT {
		// Only one side changed properties, but the other may have changed the type.
		for _, k := range []string{"type", "instance", "instance_placeholder"} {
			bv, ov, tv := b.attrs[k], o.attrs[k], t.attrs[k]
			if bv != ov && bv == tv && byT || bv != tv && bv == ov && byO {
				why = append(why, fmt.Sprintf("%s: %s changed on one side, properties on the other", label(o), k))
				break
			}
		}
		return why
	}
	for _, k := range []string{"type", "instance", "instance_placeholder"} {
		if o.attrs[k] != t.attrs[k] {
			return append(why, fmt.Sprintf("%s: %s changed on one side, properties on the other", label(o), k))
		}
	}
	if b.kind == "node" && (frameO && boxT || frameT && boxO) {
		why = append(why, label(o)+": both sides changed its anchors or offsets")
	}
	return append(why, lists(b, o, t, ch)...)
}

// lists looks at numbered properties. Removing item 0 makes item 1 the new
// item 0, so the same number can mean two things.
func lists(b, o, t *section, ch []delta) []string {
	type side struct{ old, now, changed, leaf map[int]bool }
	mk := func() *side { return &side{map[int]bool{}, map[int]bool{}, map[int]bool{}, map[int]bool{}} }
	groups := map[string][2]*side{}
	var names []string
	walk := func(key string, f func(l [2]*side, n int, leaf bool)) {
		if strings.HasPrefix(key, "metadata/") || strings.HasPrefix(key, "shader_parameter/") || strings.HasPrefix(key, "sources/") {
			return // names and ids, not positions
		}
		m := numRe.FindAllStringSubmatchIndex(key, -1)
		for i, x := range m {
			n, err := strconv.Atoi(key[x[2]:x[3]])
			if err != nil {
				return
			}
			g := key[:x[2]]
			if _, ok := groups[g]; !ok {
				groups[g] = [2]*side{mk(), mk()}
				names = append(names, g)
			}
			f(groups[g], n, i == len(m)-1)
		}
	}
	for _, x := range ch {
		walk(x.key, func(l [2]*side, n int, leaf bool) {
			for i, by := range []bool{x.o, x.t} {
				if by {
					l[i].changed[n] = true
					l[i].leaf[n] = l[i].leaf[n] || leaf
				}
			}
		})
	}
	if len(groups) == 0 {
		return nil
	}
	for i, s := range []*section{b, o, t} {
		for _, p := range s.props {
			walk(p.key, func(l [2]*side, n int, _ bool) {
				if i == 0 {
					l[0].old[n], l[1].old[n] = true, true
				} else {
					l[i-1].now[n] = true
				}
			})
		}
	}
	same := func(k string) bool {
		bv, _ := b.get(k)
		ov, _ := o.get(k)
		tv, _ := t.get(k)
		return bv == ov && ov == tv
	}
	var why []string
	for _, g := range names {
		l := groups[g]
		var removed, added [2]bool
		for i := range l {
			for n := range l[i].old {
				removed[i] = removed[i] || !l[i].now[n]
			}
			for n := range l[i].now {
				added[i] = added[i] || !l[i].old[n]
			}
		}
		bad := -1
		for n := range l[0].changed {
			if !l[1].changed[n] {
				continue
			}
			track := strings.HasSuffix(g, "tracks/") && same(fmt.Sprintf("%s%d/path", g, n)) && same(fmt.Sprintf("%s%d/type", g, n))
			if removed[0] || removed[1] || l[0].leaf[n] && l[1].leaf[n] && !track {
				if bad < 0 || n < bad {
					bad = n
				}
			}
		}
		if bad >= 0 {
			why = append(why, fmt.Sprintf("%s: both sides changed %s%d", label(o), g, bad))
			continue
		}
		if removed[0] && added[1] || removed[1] && added[0] {
			why = append(why, fmt.Sprintf("%s: one side removed from the list %s0, %s1 ..., the other added to it", label(o), g, g))
			continue
		}
		for _, k := range []string{strings.TrimRight(g, "_/") + "_count", g[strings.LastIndexByte(strings.TrimRight(g, "/"), '/')+1:] + "count"} {
			bv, _ := b.get(k)
			ov, ho := o.get(k)
			tv, ht := t.get(k)
			if ho && ht && ov == tv && bv != ov && len(l[0].changed)+len(l[1].changed) > 0 {
				why = append(why, fmt.Sprintf("%s: both sides added to or removed from the list %s0, %s1 ...", label(o), g, g))
				break
			}
		}
	}
	return why
}

// ---- Node ids

func idOf(s *section) string {
	if id := s.attrs["unique_id"]; id != "0" {
		return id
	}
	return ""
}

// shareIDs: a scene written by hand has no ids. When two editors save it, each
// makes its own. They still mean the same nodes, and theirs are already shared.
func shareIDs(b, o, t *doc) {
	byPath := func(d *doc) (map[string]*section, map[string]bool) {
		m, ids := map[string]*section{}, map[string]bool{}
		for _, s := range d.secs {
			if s.kind == "node" {
				m[nodePath(s)] = s
				if id := idOf(s); id != "" {
					ids[id] = true
				}
			}
		}
		return m, ids
	}
	bm, bids := byPath(b)
	om, oids := byPath(o)
	tm, tids := byPath(t)
	to := map[string]string{}
	for p, s := range bm {
		x, y := om[p], tm[p]
		if idOf(s) != "" || x == nil || y == nil {
			continue
		}
		i, j := idOf(x), idOf(y)
		if i != "" && j != "" && i != j && !bids[i] && !tids[i] && !bids[j] && !oids[j] {
			to[i] = j
		}
	}
	if len(to) == 0 {
		return
	}
	for _, s := range o.secs {
		for k, v := range s.attrs {
			neu := v
			if k == "unique_id" && to[v] != "" {
				neu = to[v]
			} else if strings.HasSuffix(k, "id_path") {
				neu = wordRe.ReplaceAllStringFunc(v, func(n string) string {
					if to[n] != "" {
						return to[n]
					}
					return n
				})
			}
			if neu != v {
				s.set(k, neu)
			}
		}
		if s.kind == "node" && strings.HasPrefix(s.key, "node#") {
			s.key = keyOf(s)
		}
	}
}

var wordRe = regexp.MustCompile(`\b\d+\b`)
