// Package tscn merges Godot's text formats (.tscn, .tres, project.godot) by
// meaning instead of by line: two people adding a node at the end of the same
// scene is not a conflict here, although it is one for git.
package tscn

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type prop struct {
	key  string
	lhs  string // the key as written, with "=" and any space around it
	raw  string // the value, possibly over several lines
	note bool   // a comment line
}

func hasProp(s *section, k string) bool { _, ok := s.get(k); return ok }

type section struct {
	header string // "" for the lines before the first section
	kind   string
	attrs  map[string]string
	key    string
	props  []prop
	at     map[string]int // where a property is in props, for parsed sections
	gap    bool           // a blank line follows the header
}

type doc struct {
	comments []string
	secs     []*section
}

func Handles(p string) bool {
	switch path.Ext(p) {
	case ".tscn", ".tres", ".godot":
		return true
	}
	return false
}

// depth tracks strings and brackets, so that a value spanning lines stays whole.
type depth struct {
	n      int
	inStr  bool
	escape bool
}

func (d *depth) feed(s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if d.inStr {
			switch {
			case d.escape:
				d.escape = false
			case c == '\\':
				d.escape = true
			case c == '"':
				d.inStr = false
			}
			continue
		}
		switch c {
		case '"':
			d.inStr = true
		case '(', '[', '{':
			d.n++
		case ')', ']', '}':
			d.n--
		}
	}
	d.escape = false
}

func (d *depth) open() bool { return d.inStr || d.n > 0 }

var attrRe = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)=`)

// isNumber is also true for an attribute that is not there.
func isNumber(s string) bool {
	_, err := strconv.Atoi(unq(s))
	return s == "" || err == nil
}

var idRe = regexp.MustCompile(`^(?:\w+|"[^"\\]+")$`)

func parseHeader(h string) (string, map[string]string, error) {
	body := strings.TrimSpace(h)
	if len(body) < 2 || body[0] != '[' || body[len(body)-1] != ']' {
		return "", nil, fmt.Errorf("bad section header %q", h)
	}
	body = body[1 : len(body)-1]
	kind := body
	if i := strings.IndexAny(body, " \t"); i >= 0 {
		kind = body[:i]
	}
	attrs := map[string]string{}
	rest := strings.TrimSpace(body[len(kind):])
	for rest != "" {
		m := attrRe.FindStringSubmatchIndex(rest)
		if m == nil || m[0] != 0 {
			return kind, attrs, fmt.Errorf("bad header attribute in %q", h)
		}
		name := rest[m[2]:m[3]]
		rest = rest[m[1]:]
		// Godot writes "binds= [1]", with a space.
		gap := rest[:len(rest)-len(strings.TrimLeft(rest, " "))]
		rest = rest[len(gap):]
		var d depth
		end := len(rest)
		for i := 0; i < len(rest); i++ {
			if !d.open() && rest[i] == ' ' {
				end = i
				break
			}
			d.feed(rest[i : i+1])
			if rest[i] == '\\' && d.inStr && i+1 < len(rest) {
				i++ // keep an escaped quote inside the string
			}
		}
		if _, twice := attrs[name]; twice || end == 0 || rest[0] == '"' && strRe.FindString(rest[:end]) != rest[:end] {
			return kind, attrs, fmt.Errorf("bad header attribute %s in %q", name, h)
		}
		attrs[name] = gap + rest[:end]
		rest = strings.TrimSpace(rest[end:])
	}
	return kind, attrs, nil
}

func unq(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// crlf tells a file with Windows line ends from one that only has them inside
// some string, where they are part of the text.
func crlf(s string) bool {
	n := strings.Count(s, "\r\n")
	return n > 0 && n == strings.Count(s, "\n")
}

// keyEnd finds the "=" after a property name. Godot puts names with special
// characters in quotes.
func keyEnd(ln string) int {
	i := len(ln) - len(strings.TrimLeft(ln, " \t"))
	if i < len(ln) && ln[i] == '"' {
		for i++; i < len(ln) && ln[i] != '"'; i++ {
			if ln[i] == '\\' {
				i++
			}
		}
	}
	if i >= len(ln) {
		return -1
	}
	if n := strings.IndexByte(ln[i:], '='); n >= 0 {
		return i + n
	}
	return -1
}

func parse(src string) (*doc, error) {
	if crlf(src) {
		src = strings.ReplaceAll(src, "\r\n", "\n")
	}
	if strings.Contains(src, "\n<<<<<<< ") || strings.HasPrefix(src, "<<<<<<< ") {
		return nil, errors.New("contains git conflict markers")
	}
	if strings.ContainsAny(src, "\x00\x01\x02") {
		return nil, errors.New("contains control characters") // they mark places while merging
	}
	d := &doc{}
	lines := strings.Split(src, "\n")
	cur := &section{key: "@top"}
	d.secs = append(d.secs, cur)
	seen := map[string]bool{"@top": true}
	byID := map[string]*section{}
	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if t[0] == ';' {
			if len(d.secs) == 1 {
				d.comments = append(d.comments, ln)
				continue
			}
			// A comment further down belongs to its section. Its text is its name.
			k := ";" + t
			for n := 2; hasProp(cur, k); n++ {
				k = fmt.Sprintf(";%d%s", n, t)
			}
			cur.add(prop{key: k, lhs: ln, note: true})
			continue
		}
		if t[0] == '[' {
			var dp depth
			dp.feed(ln)
			from := i
			for dp.open() && i+1 < len(lines) {
				i++
				dp.feed("\n" + lines[i])
			}
			ln = strings.Join(lines[from:i+1], "\n")
			if dp.open() {
				return nil, fmt.Errorf("section header never ends: %q", t)
			}
			kind, attrs, err := parseHeader(ln)
			if err != nil {
				return nil, err
			}
			cur = &section{header: strings.TrimSpace(ln), kind: kind, attrs: attrs}
			cur.key = keyOf(cur)
			if (kind == "ext_resource" || kind == "sub_resource") && !idRe.MatchString(attrs["id"]) || kind == "node" && unq(attrs["name"]) == "" {
				return nil, fmt.Errorf("no id or name in %q", ln)
			}
			for _, k := range []string{"name", "parent", "from", "to", "path", "signal", "method"} {
				if v, ok := attrs[k]; ok && (v == "" || v[0] != '"') {
					return nil, fmt.Errorf("%s is no text in %q", k, ln)
				}
			}
			cur.gap = i+1 < len(lines) && strings.TrimSpace(lines[i+1]) == ""
			if cur.kind == "node" && strings.HasPrefix(cur.key, "node#") {
				// Copied by hand, with its id: then only the place tells who is who.
				if x := byID[cur.key]; x == nil {
					byID[cur.key] = cur
				} else {
					cur.key = "node:" + nodePath(cur)
					if k := "node:" + nodePath(x); strings.HasPrefix(x.key, "node#") && !seen[k] {
						x.key = k
						seen[k] = true
					}
				}
			}
			if seen[cur.key] {
				return nil, fmt.Errorf("duplicate section %s", cur.key)
			}
			seen[cur.key] = true
			d.secs = append(d.secs, cur)
			continue
		}
		eq := keyEnd(ln)
		if eq < 0 || strings.TrimSpace(ln[:eq]) == "" {
			return nil, fmt.Errorf("unexpected line %q", t)
		}
		p := prop{key: strings.TrimSpace(ln[:eq]), raw: strings.TrimLeft(ln[eq+1:], " \t")}
		p.lhs = ln[:len(ln)-len(p.raw)]
		var dp depth
		dp.feed(p.raw)
		from := i
		for dp.open() && i+1 < len(lines) {
			i++
			dp.feed("\n" + lines[i])
		}
		if i > from {
			p.raw += "\n" + strings.Join(lines[from+1:i+1], "\n")
		}
		p.raw = strings.TrimRight(p.raw, " \t\r")
		if dp.open() {
			return nil, fmt.Errorf("value of %q never ends", p.key)
		}
		if hasProp(cur, p.key) {
			return nil, fmt.Errorf("%s is set twice in %s", p.key, cur.key)
		}
		cur.add(p)
	}
	return d, nil
}

func keyOf(s *section) string {
	switch s.kind {
	case "gd_scene", "gd_resource", "resource":
		return s.kind
	case "ext_resource", "sub_resource":
		return s.kind + ":" + unq(s.attrs["id"])
	case "node":
		if u := s.attrs["unique_id"]; u != "" && u != "0" {
			return "node#" + u + instanceOf(s)
		}
		return "node:" + nodePath(s)
	case "connection":
		return "connection:" + s.attrs["signal"] + s.attrs["from"] + s.attrs["to"] + s.attrs["method"]
	case "editable":
		return "editable:" + s.attrs["path"]
	}
	return s.header
}

// A node inside an edited instance repeats the unique id of the instance's own
// file, so the place it lives in belongs to its identity.
func instanceOf(s *section) string {
	if p := s.attrs["parent_id_path"]; p != "" {
		return p
	}
	return ""
}

func nodePath(s *section) string {
	name := unq(s.attrs["name"])
	parent, has := s.attrs["parent"]
	switch {
	case !has:
		return "."
	case unq(parent) == ".":
		return name
	}
	return unq(parent) + "/" + name
}

func (s *section) add(p prop) {
	if s.at == nil {
		s.at = map[string]int{}
	}
	s.at[p.key] = len(s.props)
	s.props = append(s.props, p)
}

func (s *section) get(k string) (string, bool) {
	if len(s.at) == len(s.props) {
		if i, ok := s.at[k]; ok {
			return s.props[i].raw, true
		}
		return "", false
	}
	for _, p := range s.props {
		if p.key == k {
			return p.raw, true
		}
	}
	return "", false
}

func (s *section) clone() *section {
	c := *s
	c.props = append([]prop{}, s.props...)
	return &c
}

func (s *section) same(o *section) bool {
	if s.header != o.header || len(s.props) != len(o.props) {
		return false
	}
	for _, p := range s.props {
		if v, ok := o.get(p.key); !ok || v != p.raw {
			return false
		}
	}
	return true
}

func (d *doc) index() map[string]*section {
	m := map[string]*section{}
	for _, s := range d.secs {
		m[s.key] = s
	}
	return m
}

func (d *doc) twice() string {
	seen := map[string]bool{}
	for _, s := range d.secs {
		if seen[s.key] {
			return s.key
		}
		seen[s.key] = true
	}
	return ""
}

// Conflict explains what could not be combined, in words an agent can use.
type Conflict struct{ Reasons []string }

func (c *Conflict) Error() string { return strings.Join(c.Reasons, "; ") }

func pick(b, o, t string, hb, ho, ht bool) (string, bool, bool) {
	switch {
	case ho == ht && o == t:
		return o, ho, true
	case hb == ho && b == o:
		return t, ht, true
	case hb == ht && b == t:
		return o, ho, true
	}
	return "", false, false
}

func label(s *section) string {
	switch s.kind {
	case "node":
		return "node " + nodePath(s)
	case "":
		return "file settings"
	case "ext_resource", "sub_resource":
		return s.kind + " " + unq(s.attrs["id"])
	}
	return s.header
}

func mergeSection(b, o, t *section, c *Conflict) *section {
	out := &section{kind: o.kind, key: o.key, attrs: map[string]string{}, gap: o.gap}
	eb := b
	if eb == nil {
		eb = &section{attrs: map[string]string{}}
	}
	if o.header == t.header {
		out.header, out.attrs = o.header, o.attrs
	} else if b != nil && b.header == o.header {
		out.header, out.attrs = t.header, t.attrs
	} else if b != nil && b.header == t.header {
		out.header, out.attrs = o.header, o.attrs
	} else {
		order := headerOrder(o.header)
		for _, k := range headerOrder(t.header) {
			if !has(order, k) {
				order = append(order, k)
			}
		}
		h := "[" + o.kind
		for _, k := range order {
			bv, hb := eb.attrs[k]
			ov, ho := o.attrs[k]
			tv, ht := t.attrs[k]
			v, keep, ok := pick(bv, ov, tv, hb, ho, ht)
			if !ok && (k == "groups" || k == "node_paths") {
				if v, ok = mergeSet(bv, ov, tv); ok {
					keep = v != "[]" && v != "PackedStringArray()"
				}
			}
			if !ok {
				if (k == "load_steps" || k == "format" || k == "index") && isNumber(ov) && isNumber(tv) {
					v, keep = ov, ho
					if n1, _ := strconv.Atoi(unq(ov)); ht {
						if n2, _ := strconv.Atoi(unq(tv)); n2 > n1 || !ho {
							v, keep = tv, true
						}
					}
				} else {
					c.Reasons = append(c.Reasons, fmt.Sprintf("%s: %s is %s on one side and %s on the other", label(o), k, orNone(ov, ho), orNone(tv, ht)))
					v, keep = tv, ht
				}
			}
			if keep {
				h += " " + k + "=" + v
				out.attrs[k] = v
			}
		}
		out.header = h + "]"
	}
	order := frame(propKeys(t), propKeys(o), nil)
	if o.kind == "autoload" && b != nil { // they start in this order
		var ok bool
		if order, ok = arrange(order, propKeys(b), propKeys(o), propKeys(t)); !ok {
			c.Reasons = append(c.Reasons, "both sides changed the order of the autoloads")
		}
	}
	if b != nil {
		c.Reasons = append(c.Reasons, entangled(b, o, t)...)
	}
	for _, k := range order {
		bv, hb := eb.get(k)
		ov, ho := o.get(k)
		tv, ht := t.get(k)
		v, keep, ok := pick(bv, ov, tv, hb, ho, ht)
		if !ok && k == "enabled" && o.kind == "editor_plugins" {
			v, ok = mergeSet(bv, ov, tv)
			keep = ok
		}
		if !ok && k == "tile_map_data" {
			if m, why, known := mergeTiles(bv, ov, tv); known {
				if v, keep, ok = m, true, true; why != "" {
					c.Reasons = append(c.Reasons, label(o)+": "+why)
				}
			}
		}
		if !ok {
			c.Reasons = append(c.Reasons, fmt.Sprintf("%s: %s is %s on one side and %s on the other", label(o), k, orNone(ov, ho), orNone(tv, ht)))
			v, keep = tv, ht
		}
		if keep {
			out.add(prop{k, lhsOf(k, o, t), v, strings.HasPrefix(k, ";")})
		}
	}
	return out
}

func lhsOf(k string, ss ...*section) string {
	for _, s := range ss {
		if i, ok := s.at[k]; ok {
			return s.props[i].lhs
		}
	}
	return k
}

func orNone(s string, ok bool) string {
	if !ok {
		return "removed"
	}
	s = strings.TrimSpace(s)
	if len(s) > 60 {
		s = s[:57] + "..."
	}
	return s
}

func headerOrder(h string) []string {
	var out []string
	kind, attrs, err := parseHeader(h)
	if err != nil {
		return nil
	}
	type at struct {
		k string
		i int
	}
	var l []at
	for k := range attrs {
		l = append(l, at{k, strings.Index(h[len(kind):], " "+k+"=")})
	}
	sort.Slice(l, func(a, b int) bool { return l[a].i < l[b].i || (l[a].i == l[b].i && l[a].k < l[b].k) })
	for _, x := range l {
		out = append(out, x.k)
	}
	return out
}

// alignIDs handles scenes where only some versions have unique ids: Godot adds
// them when it saves, but a scene written by hand has none. A node without an
// id is taken to be the one with an id at the same place in another version.
func alignIDs(docs ...*doc) {
	byPath := map[string]string{}
	for _, d := range docs {
		for _, s := range d.secs {
			if s.kind != "node" || !strings.HasPrefix(s.key, "node#") {
				continue
			}
			p := nodePath(s)
			if k, ok := byPath[p]; ok && k != s.key {
				byPath[p] = "" // two different nodes had this name: do not guess
			} else if !ok {
				byPath[p] = s.key
			}
		}
	}
	for _, d := range docs {
		used := map[string]bool{}
		for _, s := range d.secs {
			used[s.key] = true
		}
		for _, s := range d.secs {
			if s.kind == "node" && strings.HasPrefix(s.key, "node:") {
				if k := byPath[nodePath(s)]; k != "" && !used[k] {
					s.key = k
					used[k] = true
				}
			}
		}
	}
}

// sameOrder compares the order of the sections both have.
func sameOrder(a, b *doc) bool {
	bi, ai := b.index(), a.index()
	var x, y []string
	for _, s := range a.secs {
		if bi[s.key] != nil {
			x = append(x, s.key)
		}
	}
	for _, s := range b.secs {
		if ai[s.key] != nil {
			y = append(y, s.key)
		}
	}
	return strings.Join(x, "\n") == strings.Join(y, "\n")
}

func has(l []string, s string) bool { return indexOf(l, s) >= 0 }
func indexOf(l []string, s string) int {
	for i, x := range l {
		if x == s {
			return i
		}
	}
	return -1
}

// Merge combines two edits of the same base. A *Conflict error means both
// sides changed the same thing; any other error means the file was not
// understood and the caller should fall back to a plain text merge.
func Merge(base, ours, theirs string) (string, error) {
	b, err := parse(base)
	if err != nil {
		return "", fmt.Errorf("base: %w", err)
	}
	o, err := parse(ours)
	if err != nil {
		return "", fmt.Errorf("ours: %w", err)
	}
	t, err := parse(theirs)
	if err != nil {
		return "", fmt.Errorf("theirs: %w", err)
	}
	switch { // nothing to combine
	case base == ours || ours == theirs:
		return theirs, nil
	case base == theirs:
		return ours, nil
	}
	windows := crlf(ours) && crlf(theirs)
	shareIDs(b, o, t)
	alignIDs(b, o, t)
	settleIDs(b, o, t)
	pl := &places{num: map[string]int{}}
	hideAll(pl, b, o, t)
	for _, d := range []*doc{b, o, t} {
		if k := d.twice(); k != "" { // merging one over the other would lose it
			return "", fmt.Errorf("two sections mean the same: %s", pl.words(k))
		}
	}
	bi, oi, ti := b.index(), o.index(), t.index()
	c := &Conflict{}
	defer func() {
		for i := range c.Reasons {
			c.Reasons[i] = pl.words(c.Reasons[i])
		}
	}()
	res := map[string]*section{}
	resolve := func(k string) {
		bs, os, ts := bi[k], oi[k], ti[k]
		switch {
		case os != nil && ts != nil:
			res[k] = mergeSection(bs, os, ts, c)
		case os == nil && ts == nil:
		case bs == nil && os != nil:
			res[k] = os.clone()
		case bs == nil:
			res[k] = ts.clone()
		case os == nil: // we deleted it
			if !bs.same(ts) {
				c.Reasons = append(c.Reasons, label(ts)+": deleted on one side, changed on the other")
				res[k] = ts.clone()
			}
		default: // they deleted it
			if !bs.same(os) {
				c.Reasons = append(c.Reasons, label(os)+": changed on one side, deleted on the other")
				res[k] = os.clone()
			}
		}
	}
	// The order counts, for example for what is drawn on top. If only we have
	// changed it, ours is the frame.
	if sameOrder(b, t) && !sameOrder(b, o) {
		o, t, oi, ti = t, o, ti, oi
	}
	// Their order is the frame; our own sections go right after the section
	// they followed on our side.
	order := frame(secKeys(t), secKeys(o), func(k, next string) bool {
		return bi[k] == nil && bi[next] == nil && ti[next] != nil && oi[next] == nil && ti[next].kind == oi[k].kind
	})
	for _, k := range order {
		resolve(k)
	}
	out := &doc{comments: t.comments}
	if strings.Join(b.comments, "\n") == strings.Join(t.comments, "\n") {
		out.comments = o.comments
	}
	for _, k := range order {
		if s := res[k]; s != nil {
			out.secs = append(out.secs, s)
		}
	}
	if !sameType(b, o) && !sameBody(b, t) || !sameType(b, t) && !sameBody(b, o) {
		c.Reasons = append(c.Reasons, "one side made it another type of resource, the other changed its content")
	}
	out.siblings(b, o, t, c)
	out.show(pl, b, o, t, c)
	out.closed(pl, b, o, t, c)
	out.sortKinds(o, t)
	out.sortUses(c)
	out.check(c, b, o, t)
	if len(c.Reasons) > 0 {
		return "", c
	}
	out.fixLoadSteps()
	text := out.String()
	if _, err := parse(text); err != nil { // must not happen: better no merge than a bad one
		return "", fmt.Errorf("the merged file would be broken: %w", err)
	}
	if windows {
		text = strings.ReplaceAll(text, "\n", "\r\n")
	}
	return text, nil
}

// check refuses results that Godot could not open or would silently change.
func (d *doc) check(c *Conflict, b, o, t *doc) {
	paths := map[string]bool{}
	ids, known := map[string]bool{}, map[string]bool{}
	for _, x := range []*doc{d, b, o, t} {
		for _, s := range x.secs {
			if s.kind == "ext_resource" || s.kind == "sub_resource" {
				k := s.kind + unq(s.attrs["id"])
				known[k] = true
				if x == d {
					ids[k] = true
				}
			}
		}
	}
	if twice := d.uniqueNames(); twice != "" && o.uniqueNames() == "" && t.uniqueNames() == "" {
		c.Reasons = append(c.Reasons, "both sides have a node with the unique name %"+twice)
	}
	for _, s := range d.secs {
		if s.kind != "node" {
			continue
		}
		p := nodePath(s)
		if paths[p] {
			c.Reasons = append(c.Reasons, "both sides have a node called "+p)
		}
		paths[p] = true
	}
	for _, s := range d.secs {
		texts := []string{s.header}
		for _, p := range s.props {
			texts = append(texts, p.raw)
		}
		for _, t := range texts {
			calls(t, func(fn, id string) (string, bool) {
				k := resourceKind[fn]
				// What nobody has was broken before and is not for this merge.
				if k != "" && !ids[k+id] && known[k+id] {
					c.Reasons = append(c.Reasons, fmt.Sprintf("%s uses %s %s, which the other side removed", label(s), k, id))
				}
				return "", false
			})
		}
	}
}

func (d *doc) fixLoadSteps() {
	n := 1
	for _, s := range d.secs {
		if s.kind == "ext_resource" || s.kind == "sub_resource" {
			n++
		}
	}
	for _, s := range d.secs {
		if (s.kind == "gd_scene" || s.kind == "gd_resource") && s.attrs["load_steps"] != "" {
			s.header = regexp.MustCompile(` load_steps=\d+`).ReplaceAllString(s.header, " load_steps="+strconv.Itoa(n))
		}
	}
}

func (d *doc) String() string {
	var b strings.Builder
	for _, c := range d.comments {
		b.WriteString(c + "\n")
	}
	if len(d.comments) > 0 {
		b.WriteString("\n")
	}
	prev := ""
	for _, s := range d.secs {
		if s.header != "" {
			// Godot writes ext_resource and connection lines without gaps.
			tight := s.kind == prev && (s.kind == "ext_resource" || s.kind == "connection" || s.kind == "editable")
			if b.Len() > 0 && !tight && !strings.HasSuffix(b.String(), "\n\n") {
				b.WriteString("\n")
			}
			b.WriteString(s.header + "\n")
			if s.gap && len(s.props) > 0 {
				b.WriteString("\n") // project.godot leaves a blank line here
			}
			prev = s.kind
		}
		for _, p := range s.props {
			if p.note {
				b.WriteString(p.lhs + "\n")
				continue
			}
			b.WriteString(p.lhs + p.raw + "\n")
		}
	}
	return b.String()
}
