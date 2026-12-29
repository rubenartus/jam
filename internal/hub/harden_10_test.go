package hub

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"jam/internal/engine"
)

func at10(h *Hub, t *time.Time) { h.Now = func() time.Time { return *t } }

func file10(i int) []engine.Incoming {
	return []engine.Incoming{{Path: fmt.Sprintf("f%d.gd", i), Status: "M", By: engine.Author{Human: "ben"}}}
}

// Nobody has an agent open for hours while the others keep saving files. The
// news about those files must not push out what was written to this human.
func TestUnreadMessagesOutliveFileNews(t *testing.T) {
	a, b := newHub(t, "tom"), newHub(t, "ben")
	exchange(t, b, a, "1")
	exchange(t, a, b, "1")
	b.Hello("k", "claude", "prompt")
	if _, err := b.Say("k", "the boss fight needs you", []string{"tom"}, "", false); err != nil {
		t.Fatal(err)
	}
	exchange(t, b, a, "2")
	for i := 0; i < 2000; i++ {
		a.Incoming(file10(i))
	}
	_ = a.Save()
	a.Hello("s", "claude", "prompt")
	if s := a.Render("s", a.Pull("s", false)); !strings.Contains(s, "boss fight") {
		t.Fatalf("the message is gone: %.300s", s)
	}
	if n := len(a.l.Notices); n > 700 {
		t.Fatalf("%d notices kept", n)
	}
}

// Someone who was offline over night gets what was written to them, however
// much was said to everybody meanwhile.
func TestDirectMessagesOutliveChatter(t *testing.T) {
	a, b := newHub(t, "tom"), newHub(t, "ben")
	exchange(t, b, a, "1")
	exchange(t, a, b, "1")
	b.Hello("k", "claude", "prompt")
	_, _ = b.Say("k", "for tom only", []string{"tom"}, "", false)
	for i := 0; i < 900; i++ {
		_, _ = b.Say("k", fmt.Sprintf("chatter %d", i), nil, "", false)
	}
	_ = b.Save()
	exchange(t, b, a, "2")
	a.Hello("s", "claude", "prompt")
	found := false
	for _, n := range a.l.Notices {
		found = found || strings.Contains(n.Text, "for tom only")
	}
	if !found {
		t.Fatal("the direct message never arrived")
	}
}

// Others ignore documents over 4 MB, so this one must never get that big.
func TestDocumentStaysSmall(t *testing.T) {
	a := newHub(t, "tom")
	a.Hello("k", "claude", "prompt")
	long := strings.Repeat("<😀>", 1333)
	for i := 0; i < 400; i++ {
		if _, err := a.Say("k", long, nil, "", false); err != nil {
			t.Fatal(err)
		}
	}
	_ = a.Save()
	b, _ := a.Publish(true)
	if len(b) > 3<<20 {
		t.Fatalf("%d bytes", len(b))
	}
	if n := len(a.l.Me.Messages); n < 30 {
		t.Fatalf("only %d messages left", n)
	}
}

// The first look at a team skips old messages, no matter in which order the
// others are read.
func TestOldMessagesOfEverybodyAreSkippedAtFirst(t *testing.T) {
	now := time.Now()
	old := now.Add(-30 * time.Hour)
	a := newHub(t, "tom")
	refs, news := map[string]string{}, map[string][]byte{}
	for _, n := range []string{"ben", "eva", "kim"} {
		h := newHub(t, n)
		at10(h, &old)
		h.Hello("k", "claude", "prompt")
		_, _ = h.Say("k", "ancient from "+n, nil, "", false)
		h.Now = time.Now
		b, _ := h.Publish(true)
		refs[n+"id"], news[n+"id"] = "1", b
	}
	a.Receive(refs, news)
	for _, n := range a.l.Notices {
		if strings.Contains(n.Text, "ancient") {
			t.Fatal("told as news:", n.Text)
		}
	}
}

// hub.json was cut off by a power failure: what this computer said, asked and
// was told must not be lost, and no message may be told twice.
func TestDamagedFile(t *testing.T) {
	for _, bad := range []string{"", "{", "null", `{"sessions":{"x":null},"peers":{"p":null},"editors":{"1":null}}`, `[]`} {
		t.Run(fmt.Sprintf("%.8q", bad), func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "hub.json")
			now := time.Now()
			a, _ := New(f, "/x", "tomid", "tom")
			at10(a, &now)
			b := newHub(t, "ben")
			exchange(t, b, a, "1")
			exchange(t, a, b, "1")
			a.Hello("k", "claude", "prompt")
			b.Hello("k", "claude", "prompt")
			_, _ = b.Say("k", "first thing", []string{"tom"}, "", false)
			exchange(t, b, a, "2")
			if len(a.Pull("k", false)) == 0 {
				t.Fatal("not delivered")
			}
			_ = a.Save()
			now = now.Add(2 * time.Minute)
			a.Poke()
			_ = a.Save() // keeps the one before
			d, _ := a.Ask("k", "red or blue?", "", nil, nil)
			m, _ := a.Say("k", "said last", []string{"ben"}, "", false)
			self, _ := a.Publish(true)
			_ = a.Save()

			_ = os.WriteFile(f, []byte(bad), 0o600)
			c, err := New(f, "/x", "tomid", "tom")
			if err != nil {
				t.Fatal(err)
			}
			c.Recover(self)
			c.Hello("k", "claude", "prompt")
			_, _ = c.Say("k", "new one", []string{"ben"}, "", false)
			exchange(t, b, c, "3")
			if s := c.Render("k", c.Pull("k", false)); strings.Contains(s, "first thing") {
				t.Fatal("told twice:", s)
			}
			if _, _, err := c.find(d.ID); err != nil {
				t.Fatal("the open question is lost:", err)
			}
			ids := map[string]int{}
			for _, x := range c.l.Me.Messages {
				ids[x.ID]++
			}
			if ids[m.ID] != 1 || len(ids) != 2 {
				t.Fatal("messages:", ids)
			}
			for id, n := range ids {
				if n > 1 {
					t.Fatal("number used twice:", id)
				}
			}
			_, _ = c.Publish(true)
			_ = c.View()
			_ = c.Unsaved()
			if err := c.Save(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Codex and "jam run" are called from outside and then fetch the news with an
// ordinary look. Two of them must not keep each other busy all night.
func TestNoEndlessPingPongWhenCalledFromOutside(t *testing.T) {
	now := time.Now()
	h := newHub(t, "tom")
	at10(h, &now)
	for _, k := range []string{"codex:a", "codex:b"} {
		h.Hello(k, "codex", "prompt")
		h.SetWaker(k, Waker{Bin: "codex"})
		h.Hello(k, "codex", "idle")
	}
	name := map[string]string{"codex:a": h.Name("codex:b"), "codex:b": h.Name("codex:a")}
	_, _ = h.Say("codex:a", "hi", []string{name["codex:a"]}, "", false)
	turns := 0
	for i := 0; i < 60; i++ {
		now = now.Add(10 * time.Second)
		for _, z := range h.Sleepers() {
			turns++
			h.Hello(z.Key, "codex", "work")
			h.Pull(z.Key, false)
			_, _ = h.Say(z.Key, "and you?", []string{name[z.Key]}, "", false)
			h.Hello(z.Key, "codex", "idle")
		}
	}
	if turns == 0 || turns > 2*maxChain {
		t.Fatalf("%d turns nobody asked for", turns)
	}
	h.Hello("codex:a", "codex", "prompt") // the human is back
	h.Hello("codex:a", "codex", "idle")
	now = now.Add(10 * time.Second)
	_, _ = h.Say("codex:b", "still there?", []string{name["codex:b"]}, "", false)
	if len(h.Sleepers()) != 1 {
		t.Fatal("not woken any more")
	}
}

func TestNoEndlessPingPongInJamRun(t *testing.T) {
	now := time.Now()
	h := newHub(t, "tom")
	at10(h, &now)
	h.Hello("run:a", "gemini", "")
	h.Hello("k", "claude", "prompt")
	turns := 0
	for i := 0; i < 60; i++ {
		h.Hello("run:a", "", "idle")
		_, _ = h.Say("k", "and you?", []string{"tom-1"}, "", false)
		now = now.Add(10 * time.Second)
		for j := 0; j < 3; j++ { // asked every second
			_, _ = h.Parked("run:a")
		}
		if _, news := h.Parked("run:a"); news {
			turns++
		}
		h.Hello("run:a", "", "work")
		h.Pull("run:a", false)
	}
	if turns == 0 || turns > maxChain {
		t.Fatalf("%d turns nobody asked for", turns)
	}
	// Nobody tells jam when a human types into such a program. So it is
	// reachable again after a while.
	h.Hello("run:a", "", "idle")
	for i := 0; i < 62; i++ {
		now = now.Add(time.Minute)
		_, _ = h.Parked("run:a")
	}
	_, _ = h.Say("k", "next morning", []string{"tom-1"}, "", false)
	if _, news := h.Parked("run:a"); !news {
		t.Fatal("never reachable again")
	}
}

// An agent that waits on purpose gets every message, also the seventh.
func TestAskedWaitAlwaysHears(t *testing.T) {
	h := newHub(t, "tom")
	h.Hello("mcp:a", "gemini", "")
	h.Hello("k", "claude", "prompt")
	for i := 0; i < 3*maxChain; i++ {
		_, _ = h.Say("k", fmt.Sprintf("part %d", i), []string{"tom-1"}, "", false)
		stop := make(chan struct{})
		tm := time.AfterFunc(2*time.Second, func() { close(stop) })
		n, why := h.WaitFor("mcp:a", stop)
		tm.Stop()
		if len(n) != 1 {
			t.Fatalf("message %d: %s", i, why)
		}
	}
}

// The program that waited hung up in the very moment the news came.
func TestNewsNobodyTookAreGivenBack(t *testing.T) {
	h := newHub(t, "tom")
	h.Hello("a", "claude", "prompt")
	h.Hello("k", "claude", "prompt")
	h.Hello("a", "claude", "idle")
	_, _ = h.Say("k", "important", []string{"tom-1"}, "", false)
	n := h.Pull("a", true)
	if len(n) != 1 {
		t.Fatal(n)
	}
	h.GiveBack("a", n)
	if n = h.Pull("a", true); len(n) != 1 {
		t.Fatal("lost")
	}
}

// The agent that was resolving a conflict was closed without a goodbye. The
// other one is idle and has to be woken for it.
func TestConflictMovesOnWhenItsSolverVanishes(t *testing.T) {
	now := time.Now()
	h := newHub(t, "tom")
	at10(h, &now)
	h.Hello("claude:a", "claude", "prompt")
	h.Touch("claude:a", "x.gd")
	c := &engine.Conflict{ID: "c1-tom", Path: "x.gd"}
	h.Conflict(c, false)
	h.Pull("claude:a", false)
	h.Hello("claude:a", "claude", "idle")
	h.Hello("claude:b", "claude", "prompt")
	h.Hello("claude:b", "claude", "idle")
	h.Gone("claude:a")
	h.Publish(false)
	if h.View().Conflicts[0].Solver != "tom-1" {
		t.Fatal("given away too early")
	}
	now = now.Add(lostAfter + time.Second)
	h.Publish(false)
	if s := h.View().Conflicts[0].Solver; s != "tom-2" {
		t.Fatalf("still with %q", s)
	}
	if n := h.Pull("claude:b", true); len(n) != 1 || !strings.Contains(n[0].Text, "You resolve it now") {
		t.Fatalf("not woken: %+v", n)
	}
	n := len(h.l.Notices)
	now = now.Add(time.Hour * 2)
	for i := 0; i < 5; i++ {
		h.Publish(false)
	}
	if len(h.l.Notices) != n {
		t.Fatal("says it again and again when nobody is left")
	}
}

// Somebody is renamed while a question to them is open.
func TestRenamedHumanCanStillAnswer(t *testing.T) {
	a, b := newHub(t, "tom"), newHub(t, "ben")
	exchange(t, b, a, "1")
	exchange(t, a, b, "1")
	a.Hello("k", "claude", "prompt")
	b.Hello("k", "claude", "prompt")
	d, err := a.Ask("k", "red or blue?", "", nil, []string{"ben"})
	if err != nil {
		t.Fatal(err)
	}
	exchange(t, a, b, "2")
	b.Rename("ben2")
	exchange(t, b, a, "2")
	exchange(t, a, b, "3")
	if _, err := b.Answer("k", d.ID, "blue"); err != nil {
		t.Fatal(err)
	}
	exchange(t, b, a, "3")
	if o := a.View().Decisions[0].Outcome; o != "blue" {
		t.Fatalf("outcome %q", o)
	}
}

// An agent program waits while its name changes: the old waiter must go, or
// it takes the news and nobody hears them.
func TestRenameKeepsOneWaiter(t *testing.T) {
	h := newHub(t, "tom")
	h.Hello("a", "claude", "idle")
	first := make(chan string, 1)
	go func() { _, why := h.Wait("a", nil); first <- why }()
	for i := 0; i < 500; i++ {
		h.mu.Lock()
		n := len(h.wait)
		h.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.Rename("tom2")
	h.CancelWait("a")
	select {
	case why := <-first:
		if why != "replaced" {
			t.Fatal(why)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
}

// Everything at once, for the race detector.
func TestEverythingAtOnce(t *testing.T) {
	h, b := newHub(t, "tom"), newHub(t, "ben")
	b.Hello("k", "claude", "prompt")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	run := func(f func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					f(i)
				}
			}
		}()
	}
	run(func(i int) {
		_, _ = b.Say("k", "x", []string{"tom"}, "", i%2 == 0)
		doc, _ := b.Publish(true)
		h.Receive(map[string]string{"benid": fmt.Sprint(i)}, map[string][]byte{"benid": doc})
		h.Incoming(file10(i))
	})
	for n := 0; n < 3; n++ {
		k := fmt.Sprintf("claude:%d", n)
		run(func(i int) {
			h.Hello(k, "claude", []string{"prompt", "work", "idle", "end"}[i%4])
			h.Touch(k, "a.gd")
			_, _, _ = h.Claim(k, []string{"a.gd"}, "w", time.Minute)
			_ = h.Render(k, h.Pull(k, i%2 == 0))
			_, _ = h.Say(k, "y", nil, "", false)
			if d, err := h.Ask(k, "q?", "", nil, nil); err == nil {
				_, _ = h.Answer(k, d.ID, "yes")
			}
			h.StopOnce(k, "a.gd", h.Look("a.gd", k))
			h.Release(k, nil)
		})
	}
	run(func(i int) {
		v, err := json.Marshal(h.View())
		if err != nil || len(v) == 0 {
			t.Error(err)
		}
	})
	run(func(i int) {
		h.SetEditor(Editor{PID: 1 + i%2, Unsaved: []string{"a.tscn"}, Edited: int64(i)}, 1, map[string]int64{"a.tscn": int64(i)})
		h.Unsaved()
		h.Wrote("a.tscn", int64(i))
	})
	run(func(i int) { h.Publish(false); h.Sleepers(); _ = h.Save(); h.Rename([]string{"tom", "tom2"}[i%2]) })
	run(func(i int) {
		s := make(chan struct{})
		time.AfterFunc(time.Millisecond, func() { close(s) })
		_, _ = h.Wait("claude:0", s)
		h.Gone("claude:0")
	})
	time.Sleep(2 * time.Second)
	close(stop)
	wg.Wait()
}

// A message to everybody arrives while no agent is open here. The next one
// that starts has to hear it, but not a whole night of chatter.
func TestMessageToAllWaitsForTheFirstAgent(t *testing.T) {
	a, b := newHub(t, "tom"), newHub(t, "ben")
	exchange(t, b, a, "1")
	b.Hello("k", "claude", "prompt")
	for i := 0; i < 100; i++ {
		_, _ = b.Say("k", fmt.Sprintf("note %d.", i), nil, "", false)
	}
	exchange(t, b, a, "2")
	a.Hello("s", "claude", "prompt")
	s := a.Render("s", a.Pull("s", false))
	if !strings.Contains(s, "note 99.") {
		t.Fatalf("nobody heard it: %q", s)
	}
	if strings.Contains(s, "note 5.") {
		t.Fatal("too much:", len(s))
	}
	a.Hello("s2", "claude", "prompt")
	if n := a.Pull("s2", false); len(n) != 0 {
		t.Fatal("told twice")
	}
}

// A busy weekend must not write the whole file several times a second. What
// was confirmed to somebody is written at once all the same.
func TestFileIsNotWrittenAllTheTime(t *testing.T) {
	now := time.Now()
	h := newHub(t, "tom")
	at10(h, &now)
	size := func() string {
		fi, err := os.Stat(h.file)
		if err != nil {
			return ""
		}
		return fmt.Sprint(fi.ModTime().UnixNano(), fi.Size())
	}
	n, last := 0, ""
	for i := 0; i < 40; i++ { // ten seconds
		now = now.Add(250 * time.Millisecond)
		h.Incoming(file10(i))
		_ = h.SaveSoon()
		if s := size(); s != last {
			n, last = n+1, s
		}
	}
	if n < 8 || n > 12 {
		t.Fatalf("written %d times", n)
	}
	h.Incoming(file10(99))
	_ = h.Save()
	if size() == last {
		t.Fatal("not written")
	}
}

// Three computers that see each other's documents late, skip some, restart
// and have clocks hours apart: every message arrives once and in order, every
// question ends.
func TestRandomTeam(t *testing.T) {
	for seed := int64(1); seed <= 25; seed++ {
		r := rand.New(rand.NewSource(seed))
		base := time.Now()
		type comp struct {
			*Hub
			file, id, human string
			off             time.Duration
			seen            map[string]int
			rev             int
		}
		var cs []*comp
		dir := t.TempDir()
		open := func(c *comp) {
			h, err := New(c.file, "/x", c.id, c.human)
			if err != nil {
				t.Fatal(err)
			}
			h.Now = func() time.Time { return base.Add(c.off) }
			c.Hub, c.seen = h, map[string]int{}
		}
		for i, n := range []string{"ann", "bob", "cid"} {
			c := &comp{file: filepath.Join(dir, n), id: fmt.Sprintf("id%d", i), human: n, off: time.Duration(i-1) * 5 * time.Hour}
			open(c)
			c.Hello("k", "claude", "prompt")
			cs = append(cs, c)
		}
		docs := map[string][]byte{}
		share := func(c *comp) { docs[c.id], _ = c.Publish(true); c.rev++ }
		fetch := func(c *comp) {
			refs, news := map[string]string{}, map[string][]byte{}
			for id, b := range docs {
				if id != c.id {
					refs[id], news[id] = "x", b
				}
			}
			c.Receive(refs, news)
		}
		next := map[string]int{} // from>to
		told := map[string]int{}
		read := func(c *comp) {
			for _, n := range c.Pull("k", false) {
				if n.Kind != "message" {
					continue
				}
				var from, to string
				var no int
				if _, err := fmt.Sscanf(n.Text[strings.Index(n.Text, "#"):], "#%s %s %d", &from, &to, &no); err != nil {
					t.Fatal(n.Text)
				}
				if told[from+to]++; told[from+to] != no {
					t.Fatalf("seed %d: %s heard %d from %s, expected %d", seed, to, no, from, told[from+to])
				}
			}
		}
		for i := 0; i < 3; i++ {
			for _, c := range cs {
				share(c)
				fetch(c)
			}
		}
		for i := 0; i < 400; i++ {
			c := cs[r.Intn(3)]
			base = base.Add(time.Duration(r.Intn(20)) * time.Second)
			switch r.Intn(8) {
			case 0, 1:
				o := cs[r.Intn(3)]
				if o == c {
					continue
				}
				next[c.human+o.human]++
				if _, err := c.Say("k", fmt.Sprintf("#%s %s %d", c.human, o.human, next[c.human+o.human]), []string{o.human}, "", false); err != nil {
					t.Fatal(err)
				}
			case 2:
				share(c)
			case 3:
				fetch(c)
			case 4:
				read(c)
			case 5:
				_ = c.Save()
				open(c)
				c.Hello("k", "claude", "prompt")
				fetch(c)
			case 6:
				if r.Intn(4) == 0 {
					_, _ = c.Ask("k", "q", "", nil, nil)
				}
			case 7:
				for _, d := range c.View().Decisions {
					if d.Outcome == "" && d.Answers[c.human] == "" {
						_, _ = c.Answer("k", d.ID, "Blue.")
					}
				}
			}
		}
		for i := 0; i < 4; i++ {
			for _, c := range cs {
				fetch(c)
				read(c)
				for _, d := range c.View().Decisions {
					if d.Outcome == "" && d.Answers[c.human] == "" {
						if _, err := c.Answer("k", d.ID, "blue"); err != nil {
							t.Fatal(err)
						}
					}
				}
				share(c)
			}
		}
		for k, n := range next {
			if told[k] != n {
				t.Fatalf("seed %d: %s: %d of %d arrived", seed, k, told[k], n)
			}
		}
		for _, d := range cs[0].View().Decisions {
			if d.Outcome == "" {
				t.Fatalf("seed %d: %s never ends: %v %v", seed, d.ID, d.Humans, d.Answers)
			}
		}
	}
}

// Somebody in the team has a later version of jam: a higher number, fields
// nobody here knows, and one known field that has another type by then.
func TestLaterVersionInTheTeam(t *testing.T) {
	a, b := newHub(t, "tom"), newHub(t, "ben")
	exchange(t, b, a, "1")
	exchange(t, a, b, "1")
	a.Hello("k", "claude", "prompt")
	b.Hello("k", "claude", "prompt")
	_, _ = b.Say("k", "hello from the future", []string{"tom"}, "", false)
	_, _, _ = b.Claim("k", []string{"x.gd"}, "jumping", time.Hour)
	doc, _ := b.Publish(true)
	var m map[string]any
	_ = json.Unmarshal(doc, &m)
	m["v"] = 7
	m["hologram"] = map[string]any{"a": []int{1}}
	m["sync"] = map[string]any{"state": "ok"}
	m["editor"] = []any{map[string]any{"scene": 3}}
	for _, k := range []string{"messages", "claims", "agents"} {
		for _, x := range m[k].([]any) {
			x.(map[string]any)["mood"] = map[string]any{"deep": true}
		}
	}
	doc, _ = json.Marshal(m)
	for i := 0; i < 3; i++ {
		a.Receive(map[string]string{"benid": fmt.Sprint(i)}, map[string][]byte{"benid": doc})
	}
	s := a.Render("k", a.Pull("k", false))
	if strings.Count(s, "hello from the future") != 1 || strings.Count(s, "newer version of jam") != 1 {
		t.Fatalf("%q", s)
	}
	if o := a.Look("x.gd", "k"); len(o) != 1 || !o[0].Strong {
		t.Fatalf("%+v", o)
	}
	if _, err := json.Marshal(a.View()); err != nil {
		t.Fatal(err)
	}
	// The same for the own file, after going back to an earlier version.
	_ = a.Save()
	raw, _ := os.ReadFile(a.file)
	m = nil
	_ = json.Unmarshal(raw, &m)
	m["future"] = []any{1}
	m["me"].(map[string]any)["future"] = "x"
	raw, _ = json.Marshal(m)
	_ = os.WriteFile(a.file, raw, 0o600)
	c, _ := New(a.file, "/x", "tomid", "tom")
	if c.lost || c.Name("k") != "tom-1" {
		t.Fatal("the file was thrown away")
	}
}

// Warnings about single files are remembered as long as they matter, not all
// weekend: the file would grow with every edit.
func TestOldWarningsAreForgotten(t *testing.T) {
	now := time.Now()
	h := newHub(t, "tom")
	at10(h, &now)
	for i := 0; i < 5000; i++ {
		h.Once(fmt.Sprintf("info:k:f%d", i), time.Minute)
	}
	h.Once("asked:d1-ben", time.Minute)
	now = now.Add(2 * time.Hour)
	h.Poke()
	_ = h.Save()
	if n := len(h.l.Told); n != 1 {
		t.Fatal(n)
	}
}

func TestManyDirectMessagesArrive(t *testing.T) {
	a, b := newHub(t, "tom"), newHub(t, "ben")
	exchange(t, b, a, "1")
	exchange(t, a, b, "1")
	b.Hello("k", "claude", "prompt")
	for i := 0; i < 600; i++ {
		_, _ = b.Say("k", fmt.Sprintf("n%d", i), []string{"tom"}, "", false)
	}
	_ = b.Save()
	exchange(t, b, a, "2")
	if n := len(a.l.Notices); n != 600 {
		t.Fatalf("%d of 600 arrived", n)
	}
}
