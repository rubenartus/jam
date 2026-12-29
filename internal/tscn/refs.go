package tscn

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// While merging, a place in the node tree is written as "@7@rest": the node
// with number 7, and the way on from there inside an instanced scene. That way
// a renamed or moved node keeps its children and signals, whoever added them.
type places struct {
	num map[string]int
	key []string
	was []string // a path it had, for messages
}

var placeRe = regexp.MustCompile(`@(\d+)@`)

func (pl *places) id(key, path string) int {
	if n, ok := pl.num[key]; ok {
		return n
	}
	n := len(pl.key)
	pl.num[key] = n
	pl.key = append(pl.key, key)
	pl.was = append(pl.was, path)
	return n
}

func (s *section) set(k, v string) {
	order := headerOrder(s.header)
	attrs := map[string]string{}
	for a, b := range s.attrs {
		attrs[a] = b
	}
	attrs[k] = v
	h := "[" + s.kind
	for _, a := range order {
		h += " " + a + "=" + attrs[a]
	}
	s.header, s.attrs = h+"]", attrs
}

// hide replaces paths by places, in every section that names a node.
func (d *doc) hide(pl *places) {
	at := d.places(pl)
	ref := func(v string) string {
		p := unq(v)
		if p == "." || p == "" {
			return v
		}
		for q := p; ; {
			if k, ok := at[q]; ok {
				return `"@` + strconv.Itoa(pl.num[k]) + "@" + strings.TrimPrefix(p[len(q):], "/") + `"`
			}
			i := strings.LastIndexByte(q, '/')
			if i < 0 {
				return v // inside an inherited scene: not listed here
			}
			q = q[:i]
		}
	}
	for _, s := range d.secs {
		var names []string
		switch s.kind {
		case "node":
			names = []string{"parent"}
		case "connection":
			names = []string{"from", "to"}
		case "editable":
			names = []string{"path"}
		}
		for _, n := range names {
			if v, ok := s.attrs[n]; ok {
				if r := ref(v); r != v {
					s.set(n, r)
				}
			}
		}
		if s.kind == "connection" || s.kind == "editable" {
			s.key = keyOf(s)
		}
	}
}

// show turns places back into paths and puts parents before their children.
func (d *doc) show(pl *places, b, o, t *doc, c *Conflict) {
	node := map[int]*section{}
	for _, s := range d.secs {
		if n, ok := pl.num[s.key]; ok && s.kind == "node" {
			node[n] = s
		}
	}
	path := map[int]string{}
	var find func(n int, seen map[int]bool) (string, bool)
	put := func(v string, seen map[int]bool) (string, bool) {
		m := placeRe.FindStringSubmatchIndex(v)
		if m == nil {
			return v, true
		}
		n, _ := strconv.Atoi(v[m[2]:m[3]])
		p, ok := find(n, seen)
		if !ok {
			return p, false
		}
		if rest := v[m[1]:]; rest != "" {
			p += "/" + rest
		}
		return p, true
	}
	find = func(n int, seen map[int]bool) (string, bool) {
		if p, ok := path[n]; ok {
			return p, true
		}
		s := node[n]
		if s == nil || seen[n] {
			return pl.was[n], false
		}
		seen[n] = true
		par, ok := put(unq(s.attrs["parent"]), seen)
		if !ok {
			return pl.was[n], false
		}
		p := unq(s.attrs["name"])
		if par != "." {
			p = par + "/" + p
		}
		path[n] = p
		return p, true
	}
	var secs []*section
	late := map[int][]*section{}
	placed := map[int]bool{}
	var emit func(s *section)
	emit = func(s *section) {
		secs = append(secs, s)
		if n, ok := pl.num[s.key]; ok {
			placed[n] = true
			l := late[n]
			delete(late, n)
			for _, x := range l {
				emit(x)
			}
		}
	}
	bad := map[string]bool{}
	old := b.index()
	for _, s := range d.secs {
		if s.kind == "node" {
			if m := placeRe.FindStringSubmatch(s.attrs["parent"]); m != nil {
				n, _ := strconv.Atoi(m[1])
				if _, ok := find(n, map[int]bool{}); !ok {
					why := fmt.Sprintf("node %s lost its parent %s", unq(s.attrs["name"]), pl.was[n])
					if !bad[why] {
						bad[why] = true
						c.Reasons = append(c.Reasons, why)
					}
					continue
				}
				if !placed[n] {
					late[n] = append(late[n], s)
					continue
				}
			}
		}
		if s.kind == "connection" || s.kind == "editable" {
			lost := ""
			for _, k := range []string{"from", "to", "path"} {
				if m := placeRe.FindStringSubmatch(s.attrs[k]); m != nil {
					n, _ := strconv.Atoi(m[1])
					if _, ok := find(n, map[int]bool{}); !ok {
						lost = pl.was[n]
					}
				}
			}
			if lost != "" { // Godot drops it as well when the node is deleted
				if old[s.key] == nil {
					c.Reasons = append(c.Reasons, fmt.Sprintf("%s belongs to node %s, which the other side removed", s.header, lost))
				}
				continue
			}
		}
		emit(s)
	}
	d.secs = secs
	for _, s := range d.secs {
		for _, k := range []string{"parent", "from", "to", "path"} {
			if v, ok := s.attrs[k]; ok && (s.kind == "node" || s.kind == "connection" || s.kind == "editable") && placeRe.MatchString(v) {
				p, _ := put(unq(v), map[int]bool{})
				s.set(k, `"`+p+`"`)
			}
		}
	}
	seen := map[string]string{} // two ways to name one node can end as the same
	secs = nil
	for _, s := range d.secs {
		if s.kind == "connection" || s.kind == "editable" {
			k := keyOf(s)
			h, twice := seen[k]
			if twice && h == s.header {
				continue
			}
			if twice {
				c.Reasons = append(c.Reasons, "both sides have "+s.header)
			}
			seen[k] = s.header
		}
		secs = append(secs, s)
	}
	d.secs = secs
	d.showPaths(pl, o, t, c, func(n int) (string, bool) { return find(n, map[int]bool{}) })
	d.strayPaths(b, o, t, c)
}

// closed: when one side turns off "Editable Children", Godot forgets what the
// other changes on those children.
func (d *doc) closed(pl *places, b, o, t *doc, c *Conflict) {
	now := d.index()
	for _, side := range []*doc{o, t} {
		si := side.index()
		for k, e := range b.index() {
			m := placeRe.FindStringSubmatchIndex(e.attrs["path"])
			if e.kind != "editable" || si[k] != nil || m == nil {
				continue
			}
			n, _ := strconv.Atoi(e.attrs["path"][m[2]:m[3]])
			top := now[pl.key[n]]
			if top == nil {
				continue
			}
			p := nodePath(top)
			if rest := strings.Trim(e.attrs["path"][m[1]:], `"`); rest != "" {
				p += "/" + rest
			}
			for _, s := range d.secs {
				in := unq(s.attrs["parent"])
				if s.kind == "node" && si[s.key] == nil && (strings.HasPrefix(in, p+"/") || in == p && s.attrs["type"] == "" && s.attrs["instance"] == "") {
					c.Reasons = append(c.Reasons, fmt.Sprintf("%s was changed on one side, but the other turned off Editable Children of %s", label(s), p))
				}
			}
		}
	}
}

// words replaces places in a message by the path people know.
func (pl *places) words(s string) string {
	s = pathRe.ReplaceAllStringFunc(s, func(m string) string {
		n, _ := strconv.Atoi(m[1 : len(m)-1])
		if n >= 0 && n < len(pl.was) {
			return pl.was[n]
		}
		return ""
	})
	s = strings.ReplaceAll(s, "\x02", "")
	return placeRe.ReplaceAllStringFunc(s, func(m string) string {
		n, _ := strconv.Atoi(m[1 : len(m)-1])
		if n < len(pl.was) {
			return pl.was[n]
		}
		return m
	})
}

// ---- Resource numbers

// renumber gives resources new ids. The keys of to are kind + ":" + id.
func (d *doc) renumber(to map[string]string) {
	if len(to) == 0 {
		return
	}
	neu := func(fn, id string) (string, bool) {
		x, ok := to[resourceKind[fn]+":"+id]
		return x, ok
	}
	for _, s := range d.secs {
		if id, ok := to[s.key]; ok {
			s.set("id", `"`+id+`"`)
			s.key = keyOf(s)
			continue
		}
		if h := calls(s.header, neu); h != s.header {
			if k, a, err := parseHeader(h); err == nil {
				s.header, s.kind, s.attrs = h, k, a
			}
		}
	}
	for _, s := range d.secs {
		for i := range s.props {
			s.props[i].raw = calls(s.props[i].raw, neu)
		}
	}
}

// users lists, for each sub-resource, the properties that use it and their
// sections.
func (d *doc) users() map[string]map[string]string {
	m := map[string]map[string]string{}
	for _, s := range d.secs {
		for _, p := range s.props {
			calls(p.raw, func(fn, id string) (string, bool) {
				if k := "sub_resource:" + id; fn == "SubResource" {
					if m[k] == nil {
						m[k] = map[string]string{}
					}
					m[k][s.key+"\x00"+p.key] = s.key
				}
				return "", false
			})
		}
	}
	return m
}

// settleIDs makes sure that one number means one resource on both sides. Two
// people, or agents, easily pick the same number for different things, or two
// numbers for the same file.
func settleIDs(b, o, t *doc) {
	bi := b.index()
	used := map[string]bool{}
	for _, d := range []*doc{b, o, t} {
		for _, s := range d.secs {
			if s.kind == "ext_resource" || s.kind == "sub_resource" {
				used[s.key] = true
			}
		}
	}
	byPath := map[string]string{}
	for _, s := range t.secs {
		if s.kind == "ext_resource" && bi[s.key] == nil {
			byPath[s.attrs["type"]+s.attrs["path"]] = unq(s.attrs["id"])
		}
	}
	jobs, taken := map[string]string{}, map[string]bool{}
	ti, mine := t.index(), o.index()
	// Godot derives the ids from the name of the scene, so two people who add
	// equal shapes get equal ids. They only mean one thing if one place uses it.
	uo, ut := o.users(), t.users()
	known := map[string]bool{}
	var shared func(k string) bool
	shared = func(k string) bool {
		if v, ok := known[k]; ok {
			return v
		}
		known[k] = false // also ends a circle
		yes := len(uo[k]) == 0 && len(ut[k]) == 0
		for u, sec := range uo[k] {
			if _, both := ut[k][u]; both && (!strings.HasPrefix(sec, "sub_resource:") || bi[sec] != nil || shared(sec)) {
				yes = true
			}
		}
		known[k] = yes
		return yes
	}
	for _, s := range o.secs {
		if s.kind != "ext_resource" && s.kind != "sub_resource" || bi[s.key] != nil {
			continue
		}
		id := unq(s.attrs["id"])
		if s.kind == "ext_resource" {
			if same, ok := byPath[s.attrs["type"]+s.attrs["path"]]; ok {
				k := s.kind + ":" + same
				if !taken[k] && (same == id || mine[k] == nil || bi[k] == nil) {
					taken[k] = true
					if same != id {
						jobs[s.key] = same
					}
					continue
				}
			}
		}
		x := ti[s.key]
		if x == nil || s.kind == "sub_resource" && x.same(s) && shared(s.key) {
			continue
		}
		neu := ""
		for i := 2; ; i++ {
			neu = fmt.Sprintf("%s_%d", id, i)
			if !used[s.kind+":"+neu] {
				break
			}
		}
		used[s.kind+":"+neu] = true
		jobs[s.key] = neu
	}
	o.renumber(jobs)
}

// ---- Values that are collections

var strRe = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// mergeSet combines lists whose order means nothing: groups of a node, and the
// enabled plugins.
func mergeSet(b, o, t string) (string, bool) {
	open, shut := "[", "]"
	if strings.Contains(o+t, "PackedStringArray(") {
		open, shut = "PackedStringArray(", ")"
	}
	read := func(s string) (map[string]bool, []string, bool) {
		s = strings.TrimSpace(s)
		m := map[string]bool{}
		if s == "" {
			return m, nil, true
		}
		if !strings.HasPrefix(s, open) || !strings.HasSuffix(s, shut) {
			return nil, nil, false
		}
		in := s[len(open) : len(s)-len(shut)]
		l := strRe.FindAllString(in, -1)
		if strings.Trim(strRe.ReplaceAllString(in, ""), ", \t\n") != "" {
			return nil, nil, false
		}
		for _, x := range l {
			m[x] = true
		}
		return m, l, true
	}
	bm, _, ok1 := read(b)
	om, ol, ok2 := read(o)
	tm, tl, ok3 := read(t)
	if !ok1 || !ok2 || !ok3 {
		return "", false
	}
	var out []string
	done := map[string]bool{}
	for _, x := range append(append([]string{}, tl...), ol...) {
		if !done[x] && (om[x] && tm[x] || !bm[x]) {
			out = append(out, x)
		}
		done[x] = true
	}
	return open + strings.Join(out, ", ") + shut, true
}

var bytesRe = regexp.MustCompile(`^\s*PackedByteArray\(\s*(?:"([A-Za-z0-9+/=]*)"|([0-9,\s]*))\)\s*$`)

func readBytes(s string) ([]byte, bool, bool) {
	m := bytesRe.FindStringSubmatch(s)
	if m == nil {
		return nil, false, false
	}
	if strings.Contains(s, `"`) {
		b, err := base64.StdEncoding.DecodeString(m[1])
		return b, true, err == nil
	}
	var b []byte
	for _, x := range strings.Split(m[2], ",") {
		if x = strings.TrimSpace(x); x == "" {
			continue
		}
		n, err := strconv.ParseUint(x, 10, 8)
		if err != nil {
			return nil, false, false
		}
		b = append(b, byte(n))
	}
	return b, false, true
}

// mergeTiles combines two people painting on one TileMapLayer, cell by cell.
// The data is a two-byte version, then twelve bytes per cell: x, y, and what
// is there.
func mergeTiles(b, o, t string) (string, string, bool) {
	const head, size = 2, 12
	type cells struct {
		m     map[string]string
		order []string
		ver   []byte
	}
	text := false
	read := func(s string) (cells, bool) {
		c := cells{m: map[string]string{}}
		if strings.TrimSpace(s) == "" {
			return c, true
		}
		d, tx, ok := readBytes(s)
		text = text || tx
		if !ok || len(d) > 0 && (len(d) < head || (len(d)-head)%size != 0) {
			return c, false
		}
		if len(d) == 0 {
			return c, true
		}
		c.ver = d[:head]
		for i := head; i < len(d); i += size {
			k := string(d[i : i+4])
			if _, twice := c.m[k]; !twice {
				c.order = append(c.order, k)
			}
			c.m[k] = string(d[i+4 : i+size])
		}
		return c, true
	}
	bc, ok1 := read(b)
	oc, ok2 := read(o)
	tc, ok3 := read(t)
	if !ok1 || !ok2 || !ok3 || oc.ver == nil || tc.ver == nil || !bytes.Equal(oc.ver, tc.ver) || bc.ver != nil && !bytes.Equal(bc.ver, oc.ver) {
		return "", "", false
	}
	out := append([]byte{}, oc.ver...)
	done := map[string]bool{}
	clash, first := 0, ""
	for _, k := range append(append([]string{}, tc.order...), oc.order...) {
		if done[k] {
			continue
		}
		done[k] = true
		bv, hb := bc.m[k]
		ov, ho := oc.m[k]
		tv, ht := tc.m[k]
		v, keep, ok := pick(bv, ov, tv, hb, ho, ht)
		if !ok {
			if clash++; first == "" {
				first = fmt.Sprintf("(%d, %d)", int16(binary.LittleEndian.Uint16([]byte(k[:2]))), int16(binary.LittleEndian.Uint16([]byte(k[2:]))))
			}
			continue
		}
		if keep {
			out = append(append(out, k...), v...)
		}
	}
	if clash > 0 {
		return "", fmt.Sprintf("both sides painted different tiles on %d of the same cells, the first at %s", clash, first), true
	}
	if text {
		return `PackedByteArray("` + base64.StdEncoding.EncodeToString(out) + `")`, "", true
	}
	l := make([]string, len(out))
	for i, x := range out {
		l[i] = strconv.Itoa(int(x))
	}
	return "PackedByteArray(" + strings.Join(l, ", ") + ")", "", true
}
