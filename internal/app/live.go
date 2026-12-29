package app

import (
	"fmt"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"jam/internal/gitx"
)

// The live view: what "jam" shows to a person while it runs. It looks at the
// background process every second and never changes anything by itself.
type live struct {
	r      *gitx.Repo
	c      *Client
	v      FullView
	port   int
	got    bool
	gone   string // why there is nothing new
	w, h   int
	top    int // first line of the timeline that is shown
	tick   int
	form   *huh.Form
	send   func() tea.Cmd // what to do when the form is filled in
	name   string
	note   string
	bad    bool
	noteAt time.Time
	seen   map[string]bool // events that were there when the view opened, or have been looked at
	fresh  map[string]time.Time
	help   bool
	busy   bool
	asked  bool // an answer from the background process is still to come
}

type (
	viewMsg struct {
		v    FullView
		c    *Client
		err  string
		port int
	}
	beatMsg struct{}
	doneMsg struct {
		text string
		bad  bool
	}
)

func beat() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return beatMsg{} })
}

func (m live) load() tea.Cmd {
	r, c := m.r, m.c
	return func() tea.Msg {
		for try := 0; try < 2; try++ {
			if c == nil {
				x, ok := client(r)
				if !ok {
					if x, ok := loadRunning(r); ok && syscall.Kill(x.PID, 0) == nil {
						break
					}
					return viewMsg{err: "jam is not running. Start it with: jam start"}
				}
				c = x
			}
			if res, err := c.callIn(Req{Cmd: "status"}, 5*time.Second); err == nil && res.OK {
				if v, ok := as[FullView](res.Data); ok {
					return viewMsg{v: v, c: c, port: c.run.Port}
				}
			}
			c = nil // it may have been restarted
		}
		return viewMsg{err: "jam does not answer. See: jam logs"}
	}
}

func (m live) do(q Req) tea.Cmd {
	c := m.c
	return func() tea.Msg {
		if c == nil {
			return doneMsg{"jam is not running", true}
		}
		res, err := c.call(q)
		if err != nil {
			return doneMsg{err.Error(), true}
		}
		t := first(res.Text)
		if q.Cmd == "say" {
			t, _, _ = strings.Cut(t, ". ")
		}
		return doneMsg{t, !res.OK}
	}
}

func (m live) Init() tea.Cmd { return tea.Batch(m.load(), beat()) }

func (m live) openForm(name string, f *huh.Form, send func() tea.Cmd) (live, tea.Cmd) {
	m.form, m.send, m.name = f.WithTheme(formTheme(false)).WithShowHelp(true).WithWidth(m.formWidth()), send, name
	return m, m.form.Init()
}

func (m live) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch x := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = x.Width, x.Height
		if m.form != nil {
			m.form = m.form.WithWidth(m.formWidth())
		}
	case beatMsg:
		m.tick++
		if m.asked { // one question at a time, however slow the answer
			return m, beat()
		}
		m.asked = true
		return m, tea.Batch(m.load(), beat())
	case viewMsg:
		m.asked = false
		m.gone = x.err
		m.c = x.c
		if x.err != "" {
			return m, nil
		}
		m.v, m.port = x.v, x.port
		meet(m.v)
		for _, e := range timeline(m.v, m.v.Now, 80) {
			if !m.seen[e.key] {
				m.seen[e.key] = true
				if m.got {
					m.fresh[e.key] = time.Now()
				}
			}
		}
		m.got = true
		return m, nil
	case doneMsg:
		m.note, m.bad, m.noteAt, m.busy = x.text, x.bad, time.Now(), false
		return m, m.load()
	}
	if m.form != nil {
		if k, ok := msg.(tea.KeyPressMsg); ok && k.String() == "esc" {
			m.form = nil
			return m, nil
		}
		f, cmd := m.form.Update(msg)
		if y, ok := f.(*huh.Form); ok {
			m.form = y
		}
		switch m.form.State {
		case huh.StateCompleted:
			send := m.send
			m.form, m.busy = nil, true
			return m, send()
		case huh.StateAborted:
			m.form = nil
			return m, nil
		}
		return m, cmd
	}
	switch k := msg.(type) {
	case tea.MouseWheelMsg:
		if k.Button == tea.MouseWheelUp {
			m.top = max(0, m.top-3)
		} else {
			m.top += 3
		}
	case tea.KeyPressMsg:
		switch k.String() {
		case "q", "ctrl+c", "esc":
			if m.help && k.String() == "esc" {
				m.help = false
				return m, nil
			}
			return m, tea.Quit
		case "?":
			m.help = !m.help
		case "down", "j":
			m.top++
		case "up", "k":
			m.top = max(0, m.top-1)
		case "pgdown", "space":
			m.top += max(m.h-10, 5)
		case "pgup":
			m.top = max(0, m.top-max(m.h-10, 5))
		case "home", "g":
			m.top = 0
		}
		if !m.got || m.gone != "" {
			return m, nil
		}
		switch k.String() {
		case "m":
			f, q := sayForm(m.v)
			return m.openForm("Message", f, func() tea.Cmd { return m.do(q()) })
		case "a", "enter":
			if ds := open(m.v); len(ds) > 0 {
				f, q := answerForm(ds[0])
				return m.openForm("Answer", f, func() tea.Cmd { return m.do(q()) })
			}
			if k.String() == "a" {
				m.note, m.bad, m.noteAt = "No question waits for your answer.", false, time.Now()
			}
		case "s":
			f, text := milestoneForm()
			return m.openForm("Milestone", f, func() tea.Cmd {
				return func() tea.Msg {
					cfg, err := loadConfig(m.r)
					if err == nil {
						var t string
						if t, err = milestone(m.r, cfg, "", []string{text()}, map[string]string{}); err == nil {
							return doneMsg{first(t), false}
						}
					}
					return doneMsg{first(err.Error()), true}
				}
			})
		case "p":
			m.busy = true
			if m.v.Sync.State == "paused" {
				return m, m.do(Req{Cmd: "resume"})
			}
			return m, m.do(Req{Cmd: "pause"})
		case "d":
			u := fmt.Sprintf("http://localhost:%d", m.port)
			return m, func() tea.Msg {
				if openBrowser(u) != nil {
					return doneMsg{"Open " + u + " in your browser.", false}
				}
				return doneMsg{"Opened " + u, false}
			}
		}
	}
	return m, nil
}

func (m live) keys() string {
	k := func(key, what string) string { return sCmd.Render(key) + " " + sDim.Render(what) }
	ks := []string{k("m", "message")}
	if n := len(open(m.v)); n > 0 {
		ks = append(ks, sAmber.Bold(true).Render("a")+" "+sAmber.Render("answer"))
	}
	p := "pause"
	if m.v.Sync.State == "paused" {
		p = "resume"
	}
	if m.w < 92 {
		return strings.Join(append(ks, k("s", "milestone"), k("?", "more"), k("q", "close")), "   ")
	}
	ks = append(ks, k("s", "milestone"), k("p", p), k("d", "dashboard"), k("↑↓", "scroll"), k("q", "close"))
	return strings.Join(ks, sDim.Render("  ·  "))
}

func (m live) View() tea.View {
	v := tea.NewView(m.draw())
	v.AltScreen = true
	v.WindowTitle = "jam"
	if m.got {
		v.WindowTitle = "jam · " + plain(m.v.Settings.Title)
		if n := len(m.v.Conflicts) + len(open(m.v)); n > 0 {
			v.WindowTitle = fmt.Sprintf("(%d) ", n) + v.WindowTitle
		}
	}
	return v
}

func (m live) draw() string {
	if m.w == 0 {
		return ""
	}
	w := m.w - 4
	if w < 24 || m.h < 8 {
		return ansi.Truncate("This window is too small for the live view.", m.w, "")
	}
	if !m.got {
		t := m.gone
		if t == "" {
			t = "Loading…"
		}
		return "\n  " + logo() + "\n\n  " + lit(t)
	}
	now := m.v.Now
	st := syncPill(m.v, now)
	if m.gone != "" {
		st = sRed.Render("● " + first(m.gone))
	}
	out := []string{"", row(title(plain(m.v.Settings.Title), ""), st, w), ""}
	body := m.h - 6

	var side []string
	need := needs(m.v, m.sideWidth(w))
	if len(need) > 0 {
		side = append(append(side, section("Needs someone", 0), ""), append(need, "", "")...)
	}
	side = append(append(side, section("Team", 0), ""), team(m.v, now, m.sideWidth(w))...)

	wide := w >= 84
	lw := w
	if wide {
		lw = w - m.sideWidth(w) - 5
	}
	main := m.mainPane(lw, body, wide, len(side))
	if m.form == nil && !m.help && !wide { // one above the other
		n := min(len(side), max(body*3/5, 6))
		cut := side[:n]
		if n < len(side) {
			cut = append(append([]string{}, side[:n-1]...), sDim.Render("…"))
		}
		out = append(append(out, cut...), "")
		out = append(out, m.mainPane(w, body-n-1, false, 0)...)
	} else if wide {
		if len(side) > body {
			side = append(append([]string{}, side[:body-1]...), sDim.Render("…"))
		}
		for i := 0; i < body; i++ {
			l, r := "", ""
			if i < len(main) {
				l = main[i]
			}
			if i < len(side) {
				r = side[i]
			}
			l = ansi.Truncate(l, lw, "…")
			out = append(out, l+strings.Repeat(" ", max(lw-lipgloss.Width(l), 0)+5)+r)
		}
	} else {
		out = append(out, main...)
	}
	for len(out) < m.h-3 {
		out = append(out, "")
	}
	out = out[:m.h-3]
	foot := ""
	switch {
	case m.busy:
		foot = sDim.Render("Working…")
	case m.note != "" && time.Since(m.noteAt) < 6*time.Second:
		if foot = yep(lit(plain(m.note))); m.bad {
			foot = cross(lit(plain(m.note)))
		}
	}
	keys := m.keys()
	if m.form != nil {
		keys = sCmd.Render("esc") + " " + sDim.Render("back")
	}
	out = append(out, foot, keys)
	for i, l := range out {
		if l != "" {
			out[i] = "  " + ansi.Truncate(l, m.w-2, "…")
		}
	}
	return strings.Join(out, "\n")
}

func (m live) formWidth() int {
	w := m.w - 4
	if w >= 84 {
		w -= m.sideWidth(w) + 5
	}
	return min(w, 74)
}

func (m live) sideWidth(w int) int {
	if w < 84 {
		return w
	}
	return min(max(w*2/5, 34), 48)
}

func (m live) mainPane(w, h int, wide bool, _ int) []string {
	if m.form != nil {
		return append([]string{section(m.name, 0), ""}, strings.Split(m.form.View(), "\n")...)
	}
	if m.help {
		return []string{section("Keys", 0), "",
			"m      write to people or agents", "a      answer the next open question", "s      save a milestone on the main branch", "p      pause or continue syncing", "d      open the dashboard in the browser", "↑ ↓    scroll the timeline, g goes back to the top", "q      close this view; jam keeps running", "",
			sDim.Render("All commands: ") + sCmd.Render("jam help")}
	}
	var ls []string
	for i, e := range timeline(m.v, m.v.Now, w-2) {
		if i > 0 {
			ls = append(ls, "")
		}
		t, isNew := m.fresh[e.key]
		for _, l := range e.lines {
			mark := "  "
			if isNew && time.Since(t) < 45*time.Second {
				mark = sAmber.Render("▎") + " "
			}
			ls = append(ls, mark+l)
		}
	}
	if len(ls) == 0 {
		return []string{section("Timeline", 0), "", sDim.Render("Changes and messages appear here.")}
	}
	n := max(h-2, 1)
	top := min(m.top, max(len(ls)-n, 0))
	more := ""
	if top > 0 {
		more = sDim.Render("  ↑ newer above")
	}
	return append([]string{section("Timeline", 0) + more, ""}, ls[top:min(top+n, len(ls))]...)
}

// watch opens the live view and stays until it is closed.
func watch(r *gitx.Repo, c *Client) (int, error) {
	m := live{r: r, c: c, port: c.run.Port, seen: map[string]bool{}, fresh: map[string]time.Time{}}
	if _, err := tea.NewProgram(m).Run(); err != nil {
		return 1, err
	}
	put("", "  "+sDim.Render("jam keeps running in the background. Stop it with ")+sCmd.Render("jam stop"), "")
	return 0, nil
}
