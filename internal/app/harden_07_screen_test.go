package app

import (
	"math/rand"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"jam/internal/engine"
	"jam/internal/hub"
)

// steers finds what could control a terminal or turn text around.
func steers(s string) string {
	for _, r := range s {
		if r != '\n' && r != '\t' && unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' {
			return strings.ToValidUTF8(s, "?")
		}
	}
	return ""
}

const nasty = "\x1b]52;c;ZXZpbA==\x07\x1b[2J\u009b31m\r\u202egnp\u2066\b"

func TestNothingControlsTheTerminal(t *testing.T) {
	a, b := two(t)
	b.git("config", "user.name", "Ben "+nasty)
	b.write("pic"+nasty+".gd", "1\n")
	a.eventually("the file", func() bool { return strings.Contains(a.read(".git/jam/hub.json")+a.git("ls-files"), "gnp") })
	b.jam("say", "hello"+nasty+"there")
	b.jam("ask", "Which"+nasty+"?", "--options", "A"+nasty+"|B", "--context", nasty)
	b.jam("claim", "pic"+nasty+".gd", "why"+nasty)
	a.eventually("the question", func() bool { return strings.Contains(a.jam("decisions"), "Which") })
	for _, args := range [][]string{{"status"}, {"log"}, {"history", "pic" + nasty + ".gd"}, {"inbox"}, {"decisions"}, {"look", "pic" + nasty + ".gd"}, {"conflicts"}, {"logs"}, {"milestone"}, {"restore", "--deleted"},
		{"status", "--json"}, {"log", "--json"}, {"decisions", "--json"}, {"restore", "no" + nasty}, {"resolve", nasty}, {"no" + nasty}, {"say", "--no" + nasty}, {"doctor"}} {
		if out, _ := a.try(args...); steers(out) != "" {
			t.Errorf("plain %q: %q", args, out)
		}
		if args[len(args)-1] == "--json" {
			continue
		}
		s := a.screen(args...)
		s.ends()
		s.mu.Lock()
		raw := s.out.String()
		s.mu.Unlock()
		for _, w := range []string{"\x1b]52", "\x1b[2J", "\u009b", "\u202e", "\u2066", "\b"} {
			if strings.Contains(raw, w) {
				t.Errorf("rich %q lets %q through: %q", args, w, raw)
			}
		}
	}
	b.git("rm", "-q", "--cached", "--ignore-unmatch", "nothing")
	if out, _ := b.try("mcp"); out != "" {
		t.Error(out)
	}
}

func TestCleanKeepsRealText(t *testing.T) {
	for _, s := range []string{"a\tb\nc", "日本語　テスト", "👩‍👩‍👧 é e\u0301", "10\u00a0km", "שלום عربي", "naïve"} {
		if x := safe(s); x != s {
			t.Errorf("%q became %q", s, x)
		}
	}
	if s := safe("a\r\nb\x00\xff" + nasty); s != "a\nb\ufffd]52;c;ZXZpbA==[2J31mgnp" {
		t.Errorf("%q", s)
	}
}

func word(r *rand.Rand) string {
	ps := []string{"player", "wall jump", "日本語の名前", "👩‍👩‍👧", "e\u0301\u0301\u0301", nasty, strings.Repeat("x", 300), strings.Repeat("長", 200), "", " ", "a/b/c.gd", "\n\n", "\t", "`jam say`", "jam say \"x\""}
	s := ""
	for i := r.Intn(4); i >= 0; i-- {
		s += ps[r.Intn(len(ps))]
	}
	return s
}

func randomView(r *rand.Rand) FullView {
	n := func() int { return r.Intn(4) }
	now := time.Now().UnixMilli()
	at := func() int64 { return now - int64(r.Intn(1000000)) }
	v := FullView{}
	v.Me, v.Now = "tom", now
	v.Sync = SyncView{State: []string{"ok", "offline", "paused", "error", ""}[r.Intn(5)], Text: word(r), Remote: word(r), Branch: "jam"}
	v.Settings.Title = word(r)
	for i := n(); i >= 0; i-- {
		p := hub.PeerView{Online: r.Intn(2) == 0, Me: i == 0}
		p.Human, p.Branch = []string{"tom", "ben", strings.Repeat("long", 30)}[r.Intn(3)], word(r)
		p.Editor = &hub.Editor{Scene: word(r), Unsaved: []string{word(r)}}
		for j := n(); j > 0; j-- {
			p.Agents = append(p.Agents, hub.Agent{Name: p.Human + "-1", Kind: word(r), Intent: word(r), Active: at()})
			p.Claims = append(p.Claims, hub.Claim{Areas: []string{word(r), word(r)}, Why: word(r), Expires: at()})
		}
		v.Peers = append(v.Peers, p)
	}
	for i := n(); i > 0; i-- {
		v.Messages = append(v.Messages, hub.Message{ID: word(r), From: "ben-1", To: []string{word(r)}, Text: word(r), At: at()})
		v.History = append(v.History, engine.Entry{ID: word(r), At: at(), By: engine.Author{Human: "ben", Agent: word(r), Intent: word(r)}, Files: []string{"M " + word(r), "A", "D x"}})
		v.Conflicts = append(v.Conflicts, hub.OpenConflict{Path: word(r)})
		d := hub.DecisionView{Decision: hub.Decision{ID: "d1", Question: word(r), Context: word(r), Options: []string{word(r), word(r)}, Humans: []string{"tom", "ben"}, At: at()}}
		if r.Intn(3) == 0 {
			d.Outcome = word(r)
		}
		v.Decisions = append(v.Decisions, d)
	}
	return v
}

// Whatever comes in and however big the window is: no crash, no line that is
// too long, no more lines than there is room for.
func TestLiveViewFitsAnyWindow(t *testing.T) {
	seed := int64(7)
	r := rand.New(rand.NewSource(seed))
	for i := 0; i < 150; i++ { // 1500 were fine too
		m := live{seen: map[string]bool{}, fresh: map[string]time.Time{}, tick: i}
		var mod tea.Model = m
		send := func(x tea.Msg) { mod, _ = mod.Update(x) }
		size := func() {
			w, h := r.Intn(140), r.Intn(50)
			if r.Intn(10) == 0 {
				w, h = r.Intn(2000), r.Intn(500)
			}
			send(tea.WindowSizeMsg{Width: w, Height: h})
		}
		size()
		send(viewMsg{v: randomView(r), port: 4747})
		for j := 0; j < 6; j++ {
			switch r.Intn(5) {
			case 0:
				size()
			case 1:
				send(viewMsg{v: randomView(r), port: 4747})
			case 2:
				send(doneMsg{word(r), r.Intn(2) == 0})
			case 3:
				k := []rune("ma?sjkg ")[r.Intn(8)]
				send(tea.KeyPressMsg{Code: k, Text: string(k)})
			case 4:
				send(tea.KeyPressMsg{Code: []rune{tea.KeyEscape, tea.KeyEnter, tea.KeyPgDown, tea.KeyDown}[r.Intn(4)]})
			}
			x := mod.(live)
			ls := strings.Split(x.draw(), "\n")
			if len(ls) > max(x.h, 1) {
				t.Fatalf("round %d: %d lines in a window of %dx%d", i, len(ls), x.w, x.h)
			}
			for _, l := range ls {
				if w := lipgloss.Width(l); w > x.w || !utf8.ValidString(l) {
					t.Fatalf("round %d: a line of %d in a window of %dx%d: %q", i, w, x.w, x.h, l)
				}
			}
			if s := mod.(live).View(); steers(s.WindowTitle) != "" {
				t.Fatalf("%q", s.WindowTitle)
			}
		}
	}
}

// The background process hangs, dies and comes back while somebody watches.
func TestLiveViewOutlivesTheProcess(t *testing.T) {
	a, _ := two(t)
	s := a.screen()
	s.sees("TIMELINE")
	x, ok := loadRunningAt(a.dir)
	if !ok {
		t.Fatal("not running")
	}
	_ = syscall.Kill(x.PID, syscall.SIGSTOP)
	defer func() { _ = syscall.Kill(x.PID, syscall.SIGCONT) }()
	s.sees("does not answer")
	time.Sleep(3 * time.Second) // the time in which questions could pile up
	out, _ := exec.Command("sh", "-c", "ls /proc/"+s.pid()+"/fd 2>/dev/null | wc -l").Output()
	if n := strings.TrimSpace(string(out)); len(n) > 1 && n > "20" {
		t.Error("open connections:", n)
	}
	_ = syscall.Kill(x.PID, syscall.SIGKILL)
	s.sees("jam is not running")
	s.in("m") // nothing to send it to
	a.jam("start")
	a.write("later.gd", "1\n")
	s.sees("later.gd")
	s.signal(syscall.SIGTERM)
	s.ends()
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := s.out.String()
	if i := strings.LastIndex(raw, "\x1b[?1049l"); i < strings.LastIndex(raw, "\x1b[?1049h") || strings.LastIndex(raw, "\x1b[?25h") < strings.LastIndex(raw, "\x1b[?25l") {
		t.Error("the terminal was not put back")
	}
}

// A computer that is very busy, or was asleep: the background process does
// not answer for a while. That must not make it unreachable for ever.
func TestSlowProcessIsNotLost(t *testing.T) {
	a, _ := two(t)
	x, ok := loadRunningAt(a.dir)
	if !ok {
		t.Fatal("not running")
	}
	_ = syscall.Kill(x.PID, syscall.SIGSTOP)
	out, code := a.try("status")
	_ = syscall.Kill(x.PID, syscall.SIGCONT)
	if code == 0 || !strings.Contains(out, "does not answer") {
		t.Errorf("exit %d: %s", code, out)
	}
	if s := a.jam("status"); !strings.Contains(s, "Sync: ") {
		t.Fatal(s)
	}
	if y, _ := loadRunningAt(a.dir); y.PID != x.PID {
		t.Fatal("another one was started")
	}
	_ = syscall.Kill(x.PID, syscall.SIGSTOP)
	defer func() { _ = syscall.Kill(x.PID, syscall.SIGCONT) }()
	if s := a.jam("stop"); !strings.Contains(s, "jam stopped") {
		t.Error(s)
	}
	if s := a.jam("start"); !strings.Contains(s, "jam is running") {
		t.Error(s)
	}
}
