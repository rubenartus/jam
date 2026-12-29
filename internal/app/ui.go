package app

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"image/color"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"

	"jam/internal/engine"
	"jam/internal/hub"
)

// How jam looks to people in a terminal. Agents, pipes and --json never get
// here: they read the plain text of the commands.
//
// The colours are middle tones that can be read on light and dark
// backgrounds, so nobody has to ask the terminal which one it has. lipgloss
// reduces them for terminals with fewer colours, and to none with NO_COLOR.
var (
	cPink   = lipgloss.Color("#F0568C")
	cViolet = lipgloss.Color("#9B6CF6")
	cBlue   = lipgloss.Color("#3F8CFF")
	cGreen  = lipgloss.Color("#1FA971")
	cAmber  = lipgloss.Color("#D08A1D")
	cRed    = lipgloss.Color("#E5484D")
	cTeal   = lipgloss.Color("#1C9FB0")
	cDim    = lipgloss.Color("#8A8A94")

	sBold  = lipgloss.NewStyle().Bold(true)
	sDim   = lipgloss.NewStyle().Foreground(cDim)
	sGreen = lipgloss.NewStyle().Foreground(cGreen)
	sAmber = lipgloss.NewStyle().Foreground(cAmber)
	sRed   = lipgloss.NewStyle().Foreground(cRed)
	sBlue  = lipgloss.NewStyle().Foreground(cBlue)
	sCmd   = lipgloss.NewStyle().Foreground(cViolet).Bold(true)
	sPath  = lipgloss.NewStyle().Foreground(cTeal)
	sHead  = lipgloss.NewStyle().Foreground(cPink).Bold(true)
)

// agentShell reports whether a program, not a person, is running this shell.
func agentShell() bool {
	for _, k := range []string{"JAM_AGENT", "JAM_PLAIN", "CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "CODEX_THREAD_ID", "OPENCODE", "GEMINI_CLI", "CURSOR_AGENT", "CI"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// rich says whether to draw for a person. Screen readers (ACCESSIBLE) read
// plain lines best, without a view that redraws itself.
func rich(flags map[string]string) bool {
	t := os.Getenv("TERM")
	return flags["json"] == "" && flags["as"] == "" && t != "" && t != "dumb" && os.Getenv("ACCESSIBLE") == "" && terminal(os.Stdout) && !agentShell()
}

// forms says whether questions can be asked with the keyboard.
func forms(flags map[string]string) bool { return rich(flags) && terminal(os.Stdin) }

func termSize() (int, int) {
	w, h, err := term.GetSize(os.Stdout.Fd())
	if err != nil || w < 20 {
		return 80, 24
	}
	return w, h
}

func put(l ...string) { _, _ = lipgloss.Println(strings.Join(l, "\n")) }

// plain removes everything a terminal could take for a command. File names
// and texts come from other computers.
func plain(s string) string { return hub.CleanLine(ansi.Strip(s)) }

// safe keeps the lines of a text and everything one can read, but nothing a
// terminal would obey and nothing that turns the writing around.
func safe(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\u2028' || r == '\u2029':
			return '\n'
		case unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r):
			return -1
		}
		return r
	}, s)
}

// safeJSON is the same for JSON, where nothing may get lost.
func safeJSON(b []byte) string {
	var o strings.Builder
	for _, r := range string(b) {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			fmt.Fprintf(&o, "\\u%04x", r)
			continue
		}
		o.WriteRune(r)
	}
	return o.String()
}

func gradient(s string, bold bool) string {
	r := []rune(s)
	cs := lipgloss.Blend1D(max(len(r), 2), cPink, cViolet, cBlue)
	var b strings.Builder
	for i, x := range r {
		b.WriteString(lipgloss.NewStyle().Bold(bold).Foreground(cs[i]).Render(string(x)))
	}
	return b.String()
}

// logo is a mark that is as wide as two letters, and the name.
func logo() string { return gradient("▞▚ jam", true) }

func title(what, sub string) string {
	s := logo()
	if what != "" {
		s += "  " + sBold.Render(what)
	}
	if sub != "" {
		s += "  " + sDim.Render(sub)
	}
	return s
}

func section(name string, n int) string {
	s := sHead.Render(strings.ToUpper(name))
	if n > 0 {
		s += sDim.Render(fmt.Sprintf(" %d", n))
	}
	return s
}

func pill(text string, c color.Color) string {
	return lipgloss.NewStyle().Foreground(lipgloss.Color("#FFFFFF")).Background(c).Bold(true).Padding(0, 1).Render(text)
}

func yep(s string) string   { return sGreen.Render("✓") + " " + s }
func cross(s string) string { return sRed.Render("✗") + " " + s }

var cmdRe = regexp.MustCompile("`([^`]+)`|\\bjam ([a-z][a-z-]*)((?: (?:--?[a-z][a-z-]*|[A-Z][A-Z-]+|\"[^\"\\n]*\"|<[^>]+>|[a-z]+[0-9]+-[a-z0-9-]+|claude|codex|opencode|gemini|cursor|mcp|godot|agents-md|widgets))*)")

// lit colours the commands inside a text.
func lit(s string) string {
	return cmdRe.ReplaceAllStringFunc(s, func(m string) string {
		if m[0] == '`' {
			return sCmd.Render(strings.Trim(m, "`"))
		}
		if f := strings.Fields(m); spec[f[1]] == nil {
			return m
		}
		return sCmd.Render(m)
	})
}

var palette = []color.Color{cViolet, cTeal, cAmber, cPink, cBlue, cGreen}

var tints = map[string]color.Color{}

func person(name string) string {
	if i := strings.LastIndex(name, "-"); i > 0 {
		return name[:i] // a person and their agents belong together
	}
	return name
}

// tint gives everybody here a colour of their own.
func tint(names ...string) {
	sort.Strings(names)
	for _, n := range names {
		if n = person(n); tints[n] == nil {
			tints[n] = palette[len(tints)%len(palette)]
		}
	}
}

func who(name string) string {
	c := tints[person(name)]
	if c == nil {
		h := fnv.New32a()
		h.Write([]byte(person(name)))
		c = palette[h.Sum32()%uint32(len(palette))]
	}
	return lipgloss.NewStyle().Bold(true).Foreground(c).Render(plain(name))
}

// meet tints everybody in a view.
func meet(v FullView) {
	var ns []string
	for _, p := range v.Peers {
		ns = append(ns, p.Human+"-0")
	}
	tint(ns...)
}

func ago(now, at int64) string {
	switch s := (now - at) / 1000; {
	case s < 8:
		return "now"
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 86400:
		return fmt.Sprintf("%dh", s/3600)
	default:
		return time.UnixMilli(at).Format("Jan 2")
	}
}

// hang wraps a text so that all lines stand to the right of its first sign.
func hang(s string, w int) string {
	ls := fold(s, w, 4)
	ls[0] = "  " + strings.TrimLeft(ls[0], " ")
	return strings.Join(ls, "\n")
}

// row puts two texts on one line, the second one at the right edge.
func row(l, r string, w int) string {
	lw, rw := lipgloss.Width(l), lipgloss.Width(r)
	if lw+rw+1 > w {
		l = ansi.Truncate(l, max(w-rw-1, 4), "…")
		lw = lipgloss.Width(l)
	}
	return l + strings.Repeat(" ", max(w-lw-rw, 1)) + r
}

// fold wraps a text and moves every line in.
func fold(s string, w, in int) []string {
	var out []string
	for _, l := range strings.Split(lipgloss.Wrap(s, max(w-in, 10), ""), "\n") {
		out = append(out, strings.Repeat(" ", in)+l)
	}
	return out
}

func bar(c color.Color, ls []string) []string {
	for i, l := range ls {
		ls[i] = lipgloss.NewStyle().Foreground(c).Render("▌") + " " + l
	}
	return ls
}

func byName(a engine.Author) string { return orStr(a.Agent, orStr(a.Human, "someone")) }

var kinds = map[string]string{"claude": "Claude Code", "codex": "Codex", "opencode": "OpenCode", "gemini": "Gemini CLI", "cursor": "Cursor"}

func syncPill(v FullView, now int64) string {
	s := v.Sync
	switch s.State {
	case "ok":
		if s.Remote == "" {
			return sAmber.Render("●") + " only on this computer"
		}
		return sGreen.Render("●") + " in sync " + sDim.Render(ago(now, s.LastOK))
	case "offline":
		return sAmber.Render("●") + fmt.Sprintf(" offline, %d waiting", s.Ahead)
	case "paused":
		return sAmber.Render("● paused")
	case "error":
		return sRed.Render("● needs attention")
	}
	return sDim.Render("● " + orStr(s.State, "starting"))
}

// needs lists what waits for somebody.
func needs(v FullView, w int) []string {
	var out []string
	add := func(c color.Color, head string, more ...string) {
		ls := fold(head, w-2, 0)
		for _, m := range more {
			ls = append(ls, fold(m, w-2, 0)...)
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, bar(c, ls)...)
	}
	if s := v.Sync; s.State == "error" || s.State == "paused" {
		add(map[bool]color.Color{true: cRed, false: cAmber}[s.State == "error"], lit(plain(orStr(s.Text, s.Line))))
	}
	if v.Sync.Check == "fails" {
		add(cRed, sBold.Render("The project check fails"), sDim.Render("See: ")+lit("jam logs"))
	}
	for _, c := range v.Conflicts {
		t := sDim.Render("nobody is on it yet")
		if c.Solver != "" {
			t = who(c.Solver) + sDim.Render(" combines both sides")
		}
		add(cRed, sBold.Render("Conflict ")+sPath.Render(plain(c.Path)), who(byName(c.Ours))+sDim.Render(" and ")+who(byName(c.Theirs))+sDim.Render(" · ")+t)
	}
	for _, d := range v.Decisions {
		if d.Outcome != "" {
			continue
		}
		var as []string
		for _, h := range d.Humans {
			a := sDim.Render("…")
			if x, ok := d.Answers[h]; ok {
				a = plain(x)
			}
			as = append(as, who(h)+" "+a)
		}
		add(cAmber, sBold.Render(plain(d.Question)), strings.Join(as, sDim.Render(" · ")))
	}
	for _, x := range v.Sync.Waiting {
		add(cBlue, sPath.Render(plain(x.Path))+" "+sDim.Render(plain(x.Why)))
	}
	return out
}

func team(v FullView, now int64, w int) []string {
	var out []string
	for i, p := range v.Peers {
		if i > 0 {
			out = append(out, "")
		}
		dot, state := sDim.Render("○"), "offline "+ago(now, p.Seen)
		if p.Online {
			dot, state = sGreen.Render("●"), ""
		}
		me := ""
		if p.Me {
			me = sDim.Render(" you")
		}
		out = append(out, row(dot+" "+who(p.Human)+me, sDim.Render(state), w))
		if p.Online && p.Branch != "" && v.Sync.Branch != "" && p.Branch != v.Sync.Branch {
			out = append(out, fold(sRed.Render("on another branch ("+plain(p.Branch)+"), files are not shared"), w, 2)...)
		}
		if !p.Online {
			continue
		}
		if e := p.Editor; e != nil && orStr(e.Scene, e.Script) != "" {
			l := "  " + sDim.Render("Godot ") + sPath.Render(plain(orStr(e.Scene, e.Script)))
			if len(e.Unsaved) > 0 {
				l += sAmber.Render(" unsaved")
			}
			out = append(out, ansi.Truncate(l, w, "…"))
		}
		for _, a := range p.Agents {
			s := sDim.Render("idle " + ago(now, a.Active))
			mark := sDim.Render("◦")
			if a.Working {
				s, mark = sBlue.Render("working"), sBlue.Render("◆")
			}
			out = append(out, row("  "+mark+" "+plain(a.Name)+sDim.Render(" "+orStr(kinds[a.Kind], plain(a.Kind))), s, w))
			if t := strings.TrimSpace(strings.TrimPrefix(plain(a.Intent), a.Name+":")); t != "" {
				out = append(out, ansi.Truncate("    "+sDim.Render(t), w, "…"))
			}
		}
		for _, c := range p.Claims {
			out = append(out, ansi.Truncate("  "+sAmber.Render("⚑")+" "+sPath.Render(plain(strings.Join(c.Areas, ", ")))+" "+sDim.Render(plain(c.Why)+" "+fmt.Sprintf("%dm left", max(1, (c.Expires-now)/60000))), w, "…"))
		}
	}
	if len(v.Peers) < 2 {
		out = append(out, "", sDim.Render("Nobody else is here yet."))
		if v.Sync.Remote != "" {
			out = append(out, fold(sDim.Render("They join with ")+sCmd.Render("jam "+plain(v.Sync.Remote)), w, 0)...)
		}
	}
	return out
}

type event struct {
	at    int64
	key   string
	lines []string
}

// timeline mixes changes, messages, warnings and decisions, newest first.
func timeline(v FullView, now int64, w int) []event {
	var evs []event
	add := func(at int64, key, head string, more ...string) {
		ls := []string{row(head, sDim.Render(ago(now, at)), w)}
		for _, m := range more {
			ls = append(ls, fold(m, w, 2)...)
		}
		evs = append(evs, event{at, key, ls})
	}
	type grp struct {
		by       engine.Author
		at, last int64
		id       string
		seen     map[string]bool
		files    []string
		more     int
	}
	var gs []*grp
	for _, h := range v.History {
		var g *grp
		if n := len(gs); n > 0 && byName(gs[n-1].by) == byName(h.By) && gs[n-1].last-h.At < 180000 && len(gs[n-1].files) < 14 {
			g = gs[n-1]
		} else {
			g = &grp{by: h.By, at: h.At, id: h.ID, seen: map[string]bool{}}
			gs = append(gs, g)
		}
		g.last = h.At
		g.more += h.More
		for _, f := range h.Files {
			if len(f) < 3 || g.seen[f[2:]] {
				continue
			}
			g.seen[f[2:]] = true
			c, m := cAmber, "~"
			switch f[0] {
			case 'A':
				c, m = cGreen, "+"
			case 'D':
				c, m = cRed, "-"
			}
			g.files = append(g.files, lipgloss.NewStyle().Foreground(c).Render(m)+sPath.Render(plain(f[2:])))
		}
	}
	for _, g := range gs {
		fs := g.files
		if len(fs) > 5 {
			g.more += len(fs) - 5
			fs = fs[:5]
		}
		t := strings.Join(fs, "  ")
		if g.more > 0 {
			t += sDim.Render(fmt.Sprintf("  and %d more", g.more))
		}
		more := []string{t}
		if g.by.Intent != "" {
			more = append(more, sDim.Render(plain(g.by.Intent)))
		}
		add(g.at, "h"+g.id, who(byName(g.by))+sDim.Render(" changed"), more...)
	}
	ms := append([]hub.Message{}, v.Messages...)
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].At > ms[j].At })
	for i := 0; i < len(ms); {
		m, to := ms[i], strings.Join(ms[i].To, ", ")
		var ts []string
		j := i
		for ; j < len(ms) && ms[j].From == m.From && strings.Join(ms[j].To, ", ") == to && m.At-ms[j].At < 180000; j++ {
			ts = append([]string{plain(ms[j].Text)}, ts...) // read downwards
		}
		i = j
		if n := len(ts); n > 5 {
			ts = append([]string{sDim.Render(fmt.Sprintf("%d earlier ones", n-4))}, ts[n-4:]...)
		}
		if to == "all" {
			to = "everyone"
		}
		add(m.At, "m"+m.From+m.ID, who(m.From)+sDim.Render(" → "+plain(to)), ts...)
	}
	for _, d := range v.Decisions {
		if d.Outcome != "" {
			add(max(d.ClosedAt, d.At), "d"+d.ID, sGreen.Render("Decided ")+sBold.Render(plain(d.Question)), plain(d.Outcome))
		}
	}
	for _, a := range v.Activity {
		if a.Kind == "warning" {
			add(a.At, fmt.Sprint("w", a.Seq), sAmber.Render("Note"), lit(plain(a.Text)))
		}
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].at > evs[j].at })
	return evs
}

func flat(evs []event, n int) []string {
	var out []string
	for i, e := range evs {
		if i == n {
			break
		}
		if i > 0 {
			out = append(out, "")
		}
		out = append(out, e.lines...)
	}
	return out
}

func indent(ls []string) []string {
	for i, l := range ls {
		if l != "" {
			ls[i] = "  " + l
		}
	}
	return ls
}

// snapshot is "jam status" for people.
func snapshot(v FullView, port int) {
	meet(v)
	w, _ := termSize()
	w = min(w, 96)
	now := v.Now
	out := []string{"", "  " + row(title(plain(v.Settings.Title), ""), syncPill(v, now), w-4), ""}
	if n := needs(v, w-4); len(n) > 0 {
		out = append(append(out, "  "+section("Needs someone", 0), ""), append(indent(n), "")...)
	}
	out = append(append(out, "  "+section("Team", 0), ""), append(indent(team(v, now, w-4)), "")...)
	if t := flat(timeline(v, now, w-4), 4); len(t) > 0 {
		out = append(append(out, "  "+section("Latest", 0), ""), append(indent(t), "")...)
	}
	foot := sDim.Render("Live view ") + sCmd.Render("jam") + sDim.Render("   Dashboard ") + sBlue.Render(fmt.Sprintf("http://localhost:%d", port))
	put(append(out, "  "+foot, "")...)
}

// as reads the data of an answer into what it was before it travelled.
func as[T any](d any) (T, bool) {
	var x T
	b, err := json.Marshal(d)
	return x, err == nil && json.Unmarshal(b, &x) == nil
}

// show draws the answer to a command. It reports false for those that have no
// picture of their own.
func show(q Req, res Res, port int) bool {
	w, _ := termSize()
	w = min(w, 96)
	pad := func(ls []string) { put(append(append([]string{""}, indent(ls)...), "")...) }
	if !res.OK {
		_, _ = lipgloss.Fprintln(os.Stderr, "\n"+hang(cross(lit(plainLines(res.Text))), w)+"\n")
		return true
	}
	switch q.Cmd {
	case "status":
		v, ok := as[FullView](res.Data)
		if ok {
			snapshot(v, port)
		}
		return ok
	case "log", "history":
		vs, ok := as[[]engine.Version](res.Data)
		if !ok || len(vs) == 0 {
			return false
		}
		var ns []string
		for _, v := range vs {
			ns = append(ns, v.By.Human+"-0")
		}
		tint(ns...)
		out, day := []string{}, ""
		for _, v := range vs {
			t := time.Unix(v.At, 0)
			if d := t.Format("Monday, January 2"); d != day {
				if day != "" {
					out = append(out, "")
				}
				day = d
				out = append(out, section(d, 0))
			}
			n := orStr(v.By.Agent, v.By.Human)
			out = append(out, ansi.Truncate(sDim.Render(t.Format("15:04")+"  "+v.Commit)+"  "+who(n)+strings.Repeat(" ", max(1, 10-len(n)))+sPath.Render(plain(strings.TrimPrefix(v.Title, "jam: "+v.By.Human+": ")))+sDim.Render("  "+plain(v.By.Intent)), w-2, "…"))
		}
		if len(q.Args) > 0 {
			out = append(out, "", sDim.Render("Bring one back: ")+sCmd.Render("jam restore "+plain(q.Args[0])+" VERSION"))
		}
		pad(out)
		return true
	case "decisions":
		ds, ok := as[[]hub.DecisionView](res.Data)
		if !ok || len(ds) == 0 {
			return false
		}
		v := FullView{}
		v.Decisions = ds
		for _, d := range ds {
			for _, h := range d.Humans {
				tint(h + "-0")
			}
		}
		out := needs(v, w-2)
		if len(out) > 0 {
			out = append(append([]string{section("Open", 0), ""}, out...), "", sDim.Render("Answer: ")+sCmd.Render("jam answer"), "")
		}
		if t := flat(timeline(v, time.Now().UnixMilli(), w-2), 40); len(t) > 0 {
			out = append(append(out, section("Decided", 0), ""), t...)
		}
		pad(out)
		return true
	case "conflicts":
		cs, ok := as[[]engine.Conflict](res.Data)
		if !ok || len(cs) == 0 {
			return false
		}
		out := []string{section("Conflicts", len(cs)), ""}
		for _, c := range cs {
			tint(c.OursBy.Human+"-0", c.TheirsBy.Human+"-0")
		}
		for _, c := range cs {
			out = append(out, bar(cRed, []string{sPath.Render(plain(c.Path)) + sDim.Render("  "+c.ID), sDim.Render("yours: ") + who(byName(c.OursBy)) + sDim.Render("   theirs: ") + who(byName(c.TheirsBy)), sDim.Render(plain(c.Why))})...)
			out = append(out, "")
		}
		out = append(out, fold(sDim.Render("Your agent takes care of these. To do it yourself: ")+sCmd.Render("jam resolve"), w-2, 0)...)
		pad(out)
		return true
	case "dashboard":
		out := []string{section("Dashboard", 0), "", sBlue.Render(first(res.Text))}
		for _, l := range strings.Split(res.Text, "\n")[1:] {
			if strings.Contains(l, "problem:") {
				l = sAmber.Render(plain(l))
			}
			out = append(out, lit(safe(ansi.Strip(l))))
		}
		pad(append(out, "", sDim.Render("Open it: ")+sCmd.Render("jam dashboard --open")))
		return true
	case "say", "claim", "release", "intent", "resolve", "ask", "answer", "decide", "restore", "pause", "resume", "sync":
		ls := strings.SplitN(res.Text, "\n", 2)
		out := fold(yep(lit(safe(ansi.Strip(ls[0])))), w-2, 0)
		if q.Cmd == "say" { // the rest is advice for agents
			out = []string{yep(safe(ansi.Strip(strings.SplitN(ls[0], ". ", 2)[0])))}
		}
		if len(ls) > 1 {
			for _, l := range strings.Split(ls[1], "\n") {
				out = append(out, fold(lit(safe(ansi.Strip(l))), w-2, 2)...)
			}
		}
		pad(out)
		return true
	}
	return false
}

// generic is for everything without a picture: the same words, with colour.
func generic(t string) {
	out := []string{""}
	for _, l := range strings.Split(safe(ansi.Strip(t)), "\n") {
		out = append(out, strings.TrimRight("  "+lit(l), " "))
	}
	put(append(out, "")...)
}

// told prints a finished result that has several lines: the first one counts.
func told(t string) {
	ls := strings.Split(safe(ansi.Strip(t)), "\n")
	out := []string{"", "  " + yep(lit(ls[0]))}
	for _, l := range ls[1:] {
		out = append(out, "    "+sDim.Render(l))
	}
	put(append(out, "")...)
}

func fancyHelp(text string) {
	w, _ := termSize()
	out := []string{""}
	for i, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		switch {
		case i == 0:
			out = append(out, "  "+logo()+"  "+sDim.Render(strings.TrimPrefix(t, "jam: ")))
		case t == "":
			out = append(out, "")
		case !strings.HasPrefix(l, " ") && strings.ToUpper(firstWord(t)) == firstWord(t):
			h, more, _ := strings.Cut(t, " (")
			out = append(out, "  "+section(h, 0)+sDim.Render(strings.TrimSuffix(" "+more, ")")))
		case strings.HasPrefix(l, "  "):
			c, d := t, ""
			if j := strings.Index(t, "  "); j > 0 {
				c, d = t[:j], strings.TrimSpace(t[j:])
			}
			if !strings.HasPrefix(t, "jam") && !strings.HasPrefix(t, "--") {
				out = append(out, strings.Repeat(" ", 38)+sDim.Render(t))
				continue
			}
			words := strings.Split(c, " ")
			for k, x := range words {
				switch {
				case x == "jam" || k == 1 && words[0] == "jam" && strings.ToLower(x) == x && x[0] != '[':
					words[k] = sBold.Render(x)
				case strings.HasPrefix(x, "--") || strings.HasPrefix(x, "[--") || x == "|":
					words[k] = sDim.Render(x)
				default:
					words[k] = lipgloss.NewStyle().Foreground(cViolet).Render(x)
				}
			}
			in := "  "
			if strings.HasPrefix(t, "--") {
				in = "      "
			}
			out = append(out, in+strings.Join(words, " ")+strings.Repeat(" ", max(36-len(in)-len(c)+2, 2))+sDim.Render(d))
		default:
			out = append(out, "  "+sDim.Render(t))
		}
	}
	for i, l := range out {
		out[i] = ansi.Truncate(l, w, "…")
	}
	put(append(out, "")...)
}

// fancyGuide draws the simple Markdown of the guides.
func fancyGuide(md string) {
	w, _ := termSize()
	w = min(w, 100)
	out, code := []string{""}, false
	for _, l := range strings.Split(md, "\n") {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, "```"):
			code = !code
		case code || strings.HasPrefix(l, "    "):
			out = append(out, "    "+lipgloss.NewStyle().Foreground(cViolet).Render(strings.TrimPrefix(l, "    ")))
		case strings.HasPrefix(t, "# "):
			out = append(out, "  "+gradient(t[2:], true))
		case strings.HasPrefix(t, "#"):
			out = append(out, "  "+sHead.Render(strings.TrimLeft(t, "# ")))
		case strings.HasPrefix(t, "|"):
			if strings.Trim(t, "|-: ") == "" {
				continue
			}
			var cs []string
			for i, c := range strings.Split(strings.Trim(t, "|"), "|") {
				if c = lit(strings.TrimSpace(c)); i == 0 {
					c = sBold.Render(c)
				}
				cs = append(cs, c)
			}
			out = append(out, fold(strings.Join(cs, sDim.Render("  ·  ")), w, 2)...)
		case strings.HasPrefix(t, "- "):
			ls := fold(lit(t[2:]), w, 4)
			ls[0] = "  " + sHead.Render("•") + " " + strings.TrimLeft(ls[0], " ")
			out = append(out, ls...)
		case t == "":
			out = append(out, "")
		default:
			out = append(out, fold(lit(t), w, 2)...)
		}
	}
	put(append(out, "")...)
}

// spin shows that something is going on. Without a terminal it stays silent.
type spin struct {
	mu   sync.Mutex
	text string
	on   bool
	stop chan struct{}
	done chan struct{}
}

var spinner spin

// step runs one part of a longer job and ticks it off.
func step(text string, f func() error) error {
	if !looks {
		return f()
	}
	spinner.begin(text)
	err := f()
	spinner.end(err)
	return err
}

// glance is a step that leaves nothing behind.
func glance(text string, f func() error) error {
	if !looks {
		return f()
	}
	spinner.begin(text)
	err := f()
	close(spinner.stop)
	<-spinner.done
	spinner.mu.Lock()
	defer spinner.mu.Unlock()
	spinner.on = false
	_, _ = lipgloss.Print("\r\x1b[K")
	return err
}

func (s *spin) begin(text string) {
	s.mu.Lock()
	s.text, s.on, s.stop, s.done = text, true, make(chan struct{}), make(chan struct{})
	stop, done := s.stop, s.done
	s.mu.Unlock()
	go func() {
		defer close(done)
		fr := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
		cs := lipgloss.Blend1D(len(fr), cPink, cViolet, cBlue)
		for i := 0; ; i++ {
			s.mu.Lock()
			_, _ = lipgloss.Print("\r\x1b[K  " + lipgloss.NewStyle().Foreground(cs[i%len(fr)]).Render(string(fr[i%len(fr)])) + " " + s.text)
			s.mu.Unlock()
			select {
			case <-stop:
				return
			case <-time.After(80 * time.Millisecond):
			}
		}
	}()
}

func (s *spin) end(err error) {
	close(s.stop)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on = false
	if err != nil {
		_, _ = lipgloss.Print("\r\x1b[K  " + cross(s.text) + "\n")
		return
	}
	_, _ = lipgloss.Print("\r\x1b[K  " + yep(s.text) + "\n")
}

// set changes the text while it runs.
func (s *spin) set(t string) { s.mu.Lock(); s.text = t; s.mu.Unlock() }

// say tells the person something on the way, also in the middle of a step.
func say(f string, a ...any) {
	t := fmt.Sprintf(f, a...)
	if !looks {
		fmt.Println(safe(t))
		return
	}
	spinner.mu.Lock()
	defer spinner.mu.Unlock()
	if spinner.on {
		_, _ = lipgloss.Print("\r\x1b[K")
	}
	w, _ := termSize()
	for _, l := range strings.Split(t, "\n") {
		put(strings.Join(fold(lit(l), min(w, 96), 4), "\n"))
	}
}

// looks is set once at the start: draw for a person, or write plain text.
var looks bool
