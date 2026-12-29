package tscn

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var resourceKind = map[string]string{"ExtResource": "ext_resource", "SubResource": "sub_resource"}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// calls goes through every ExtResource("x"), SubResource("x") and NodePath("x")
// of a value, but not through the text of strings, and puts in what f returns.
func calls(raw string, f func(fn, arg string) (string, bool)) string {
	if !strings.Contains(raw, "Resource(") && !strings.Contains(raw, "NodePath(") {
		return raw
	}
	str := func(i int) int { // the end of the string that starts at i
		for i++; i < len(raw) && raw[i] != '"'; i++ {
			if raw[i] == '\\' {
				i++
			}
		}
		return min(i+1, len(raw))
	}
	var out strings.Builder
	from := 0
	for i := 0; i < len(raw); {
		switch {
		case raw[i] == '"':
			i = str(i)
			continue
		case !isWord(raw[i]):
			i++
			continue
		}
		j := i
		for j < len(raw) && isWord(raw[j]) {
			j++
		}
		fn := raw[i:j]
		i = j
		if j == len(raw) || raw[j] != '(' || resourceKind[fn] == "" && fn != "NodePath" {
			continue
		}
		a := j + 1
		for a < len(raw) && (raw[a] == ' ' || raw[a] == '\n' || raw[a] == '\t') {
			a++
		}
		e, arg := a, ""
		if a < len(raw) && raw[a] == '"' {
			if e = str(a); e < a+2 {
				i = e
				continue
			}
			arg = raw[a+1 : e-1]
		} else {
			for e < len(raw) && raw[e] != ')' && raw[e] != '"' {
				e++
			}
			arg = strings.TrimSpace(raw[a:e])
		}
		i = e
		if rest := strings.TrimLeft(raw[e:min(e+20, len(raw))], " \n\t"); rest == "" || rest[0] != ')' || fn == "NodePath" && raw[a] != '"' {
			i = a // not what Godot writes
			continue
		}
		if neu, ok := f(fn, arg); ok {
			out.WriteString(raw[from:a] + `"` + neu + `"`)
			from = e
		}
	}
	return out.String() + raw[from:]
}

// A NodePath is written from the node that has it, so it changes when either
// end is renamed or moved. While merging, its target is a place: "\x027\x02"
// is the node with number 7, and number -1 is the root.
var pathRe = regexp.MustCompile("\x02(-?\\d+)\x02")

func split(p string) []string {
	if p == "." || p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func relative(from, to []string) string {
	n := 0
	for n < len(from) && n < len(to) && from[n] == to[n] {
		n++
	}
	p := strings.Repeat("../", len(from)-n) + strings.Join(to[n:], "/")
	if p == "" {
		return "."
	}
	return strings.TrimSuffix(p, "/")
}

// follow goes the way p from a node. Only the plain way counts, as Godot
// writes it; everything else stays as it is.
func follow(from []string, p string) ([]string, bool) {
	to := append([]string{}, from...)
	for _, x := range split(p) {
		switch {
		case x == "..":
			if len(to) == 0 {
				return nil, false
			}
			to = to[:len(to)-1]
		case x == "" || x == "." || x[0] == '%':
			return nil, false
		default:
			to = append(to, x)
		}
	}
	return to, p != "" && relative(from, to) == p
}

// places numbers the nodes of d and returns their keys by path.
func (d *doc) places(pl *places) map[string]string {
	at := map[string]string{}
	for _, s := range d.secs {
		if s.kind == "node" {
			if p := nodePath(s); p != "." {
				at[p] = s.key
				pl.id(s.key, p)
			}
		}
	}
	return at
}

// animRoots finds the node from which the tracks of each animation start. An
// animation that two players use from different nodes is not in it.
func (d *doc) animRoots() map[string][]string {
	secs := d.index()
	root := map[string][]string{}
	many := map[string]bool{}
	each := func(raw string, f func(k string)) {
		calls(raw, func(fn, id string) (string, bool) {
			if fn == "SubResource" {
				f("sub_resource:" + id)
			}
			return "", false
		})
	}
	for _, s := range d.secs {
		if s.kind != "node" {
			continue
		}
		for _, p := range s.props {
			if !strings.HasPrefix(p.key, "libraries") {
				continue
			}
			way := ".."
			if v, ok := s.get("root_node"); ok {
				way = ""
				calls(v, func(_, arg string) (string, bool) { way = arg; return "", false })
			}
			from, ok := follow(split(nodePath(s)), way)
			each(p.raw, func(k string) {
				lib := secs[k]
				if lib == nil {
					return
				}
				for _, q := range lib.props {
					each(q.raw, func(a string) {
						if old, seen := root[a]; !ok || seen && strings.Join(old, "/") != strings.Join(from, "/") {
							many[a] = true
						}
						root[a] = from
					})
				}
			})
		}
	}
	for k := range many {
		delete(root, k)
	}
	return root
}

func isTrackPath(k string) bool {
	return strings.HasPrefix(k, "tracks/") && strings.HasSuffix(k, "/path")
}

func hideAll(pl *places, b, o, t *doc) {
	docs := []*doc{b, o, t}
	base := b.places(pl)
	roots := make([]map[string][]string, 3)
	keep := map[string]bool{}
	for i, d := range docs {
		roots[i] = d.animRoots()
	}
	for i, d := range docs {
		for _, s := range d.secs {
			if _, ok := roots[i][s.key]; !ok {
				keep[s.key] = true // not known in every version: leave it alone
			}
		}
	}
	for i, d := range docs {
		at := d.places(pl)
		have := map[string]bool{}
		for _, k := range at {
			have[k] = true
		}
		token := func(from []string, arg string) (string, bool) {
			p, sub, _ := strings.Cut(arg, ":")
			to, ok := follow(from, p)
			if !ok {
				return "", false
			}
			if len(arg) > len(p) {
				sub = ":" + sub
			}
			full := strings.Join(to, "/")
			if k, ok := base[full]; ok && at[full] == "" && !have[k] {
				return fmt.Sprintf("\x02%d\x02%s", pl.num[k], sub), true // points to what this side removed
			}
			for n := len(to); n > 0; n-- {
				if k, ok := at[strings.Join(to[:n], "/")]; ok {
					return fmt.Sprintf("\x02%d\x02%s%s", pl.num[k], strings.Join(to[n:], "/"), sub), true
				}
			}
			return "\x02-1\x02" + full + sub, true
		}
		for _, s := range d.secs {
			from, anim := roots[i][s.key], s.kind == "sub_resource" && !keep[s.key]
			if s.kind == "node" {
				from = split(nodePath(s))
			} else if !anim {
				continue
			}
			for j := range s.props {
				if anim && !isTrackPath(s.props[j].key) {
					continue
				}
				s.props[j].raw = calls(s.props[j].raw, func(fn, arg string) (string, bool) {
					if fn != "NodePath" {
						return "", false
					}
					return token(from, arg)
				})
			}
		}
	}
	for _, d := range docs {
		d.hide(pl)
	}
}

// showPaths writes the paths from where both ends are now.
func (d *doc) showPaths(pl *places, o, t *doc, c *Conflict, find func(int) (string, bool)) {
	oi, ti := o.index(), t.index()
	there := map[string]bool{}
	for _, s := range d.secs {
		if s.kind == "node" {
			there[nodePath(s)] = true
		}
	}
	fix := func(s *section, from []string, known bool) {
		for i := range s.props {
			p := &s.props[i]
			if !strings.Contains(p.raw, "\x02") {
				continue
			}
			hidden := p.raw
			p.raw = calls(hidden, func(fn, arg string) (string, bool) {
				m := pathRe.FindStringSubmatchIndex(arg)
				if fn != "NodePath" || m == nil || m[0] != 0 {
					return "", false
				}
				n, _ := strconv.Atoi(arg[m[2]:m[3]])
				rest, sub, _ := strings.Cut(arg[m[1]:], ":")
				if len(arg) > m[1]+len(rest) {
					sub = ":" + sub
				}
				to := []string{}
				if n >= 0 {
					q, ok := find(n)
					// Another node may have its place now, for example of another type.
					if !ok && !there[pl.was[n]] && !leftBy(oi, ti, pl.key[n], s.key, p.key, hidden) {
						c.Reasons = append(c.Reasons, fmt.Sprintf("%s: %s points to node %s, which the other side removed", label(s), p.key, pl.was[n]))
					}
					to = split(q)
				}
				if !known {
					c.Reasons = append(c.Reasons, fmt.Sprintf("%s: %s cannot be written, because no single AnimationPlayer has it now", label(s), p.key))
				}
				return relative(from, append(to, split(rest)...)) + sub, true
			})
		}
	}
	for _, s := range d.secs {
		if s.kind == "node" {
			fix(s, split(nodePath(s)), true)
		}
	}
	roots := d.animRoots()
	for _, s := range d.secs {
		if s.kind == "sub_resource" {
			from, ok := roots[s.key]
			fix(s, from, ok)
		}
	}
}

// leftBy: the side without the node has the same path, so the person who
// removed the node wanted, or did not mind, the path to nothing.
func leftBy(oi, ti map[string]*section, node, sec, prop, raw string) bool {
	for _, m := range []map[string]*section{oi, ti} {
		if m[node] == nil && m[sec] != nil {
			if v, ok := m[sec].get(prop); ok && v == raw {
				return true
			}
		}
	}
	return false
}

// strayPaths finds paths which could not be followed (in resources, or with
// %Name), are new on one side, and name a node that the other side renamed,
// moved or removed.
func (d *doc) strayPaths(b, o, t *doc, c *Conflict) {
	bi, oi, ti := b.index(), o.index(), t.index()
	lost := func(m map[string]*section) map[string]bool {
		l, has := map[string]bool{}, map[string]bool{}
		for _, s := range m {
			if s.kind == "node" {
				has[s.attrs["parent"]+s.attrs["name"]] = true
			}
		}
		for _, s := range bi {
			if s.kind == "node" && s.attrs["parent"] != "" && !has[s.attrs["parent"]+s.attrs["name"]] {
				l[unq(s.attrs["name"])] = true
			}
		}
		return l
	}
	lo, lt := lost(oi), lost(ti)
	if len(lo)+len(lt) == 0 {
		return
	}
	for _, s := range d.secs {
		for _, p := range s.props {
			if !strings.Contains(p.raw, "NodePath(") {
				continue
			}
			was := func(m map[string]*section) string {
				if m[s.key] == nil {
					return ""
				}
				v, _ := m[s.key].get(p.key)
				return v
			}
			bv, ov, tv := was(bi), was(oi), was(ti)
			if strings.Contains(ov+tv, "\x02") {
				continue
			}
			l := map[string]bool{}
			switch {
			case ov == tv || p.raw == bv:
			case p.raw == ov && tv == bv:
				l = lt
			case p.raw == tv && ov == bv:
				l = lo
			}
			calls(p.raw, func(fn, arg string) (string, bool) {
				way, _, _ := strings.Cut(arg, ":")
				for _, x := range split(way) {
					if fn == "NodePath" && l[strings.TrimPrefix(x, "%")] {
						c.Reasons = append(c.Reasons, fmt.Sprintf("%s: %s points to node %s, which the other side renamed, moved or removed", label(s), p.key, x))
						break
					}
				}
				return "", false
			})
		}
	}
}
