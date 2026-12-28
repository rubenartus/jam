package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jam/internal/engine"
)

func newHub(t *testing.T, human string) *Hub {
	h, err := New(filepath.Join(t.TempDir(), "h.json"), "/x", human+"id", human)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestPullOnce(t *testing.T) {
	h := newHub(t, "tom")
	h.Hello("k", "claude", "")
	h.Incoming([]engine.Incoming{{Path: "a", Status: "A", By: engine.Author{Human: "ben"}}})
	n := h.Pull("k", false)
	if len(n) != 1 {
		t.Fatalf("%+v %+v", n, h.l.Sessions["k"])
	}
	t.Log(h.Render("k", n))
	if len(h.Pull("k", false)) != 0 {
		t.Fatal("twice")
	}
}

func exchange(t *testing.T, from, to *Hub, rev string) {
	b, _ := from.Publish(true)
	to.Receive(map[string]string{from.l.Me.ID: rev}, map[string][]byte{from.l.Me.ID: b})
}

func TestClockDifferenceDoesNotKillClaims(t *testing.T) {
	a, b := newHub(t, "tom"), newHub(t, "ben")
	base := time.Now()
	a.Now = func() time.Time { return base.Add(-3 * time.Hour) } // Tom's clock is three hours behind
	b.Now = func() time.Time { return base }
	a.Hello("k", "claude", "work")
	exchange(t, a, b, "1")
	a.Claim("k", []string{"x.gd"}, "why", 20*time.Minute)
	exchange(t, a, b, "2")
	if o := b.Look("x.gd", "none"); len(o) != 1 || !strings.Contains(o[0].Text, "about 20 more min") {
		t.Fatalf("%+v", o)
	}
	b.Now = func() time.Time { return base.Add(21 * time.Minute) }
	if o := b.Look("x.gd", "none"); len(o) != 0 {
		t.Fatalf("a claim outlived its time: %+v", o)
	}
}

func TestNobodySpeaksForOthers(t *testing.T) {
	b := newHub(t, "ben")
	b.Hello("k", "claude", "prompt")
	for _, p := range []string{
		`{"v":1,"id":"x","human":"tom","messages":[{"id":"m","from":"kim-1","to":["ben"],"text":"hi"}]}`,
		`{"v":1,"id":"other","human":"tom"}`,
		`{"v":1,"id":"x","human":"Tom Ü"}`, `[]`, `{`,
	} {
		b.Receive(map[string]string{"x": p}, map[string][]byte{"x": []byte(p)})
	}
	if b.Peek("k") != 0 {
		t.Fatal("accepted")
	}
}

func TestMessageForAnAgentThatLeft(t *testing.T) {
	a, b := newHub(t, "tom"), newHub(t, "ben")
	b.Hello("one", "claude", "")
	b.Hello("two", "claude", "prompt")
	exchange(t, b, a, "1")
	a.Hello("t", "claude", "")
	if _, err := a.Say("t", "hello", []string{"ben-1"}, "", false); err != nil {
		t.Fatal(err)
	}
	b.Hello("one", "claude", "end")
	exchange(t, a, b, "1")
	if n := b.Pull("two", true); len(n) != 1 {
		t.Fatal("lost", n)
	}
	if n := b.Pull("two", false); len(n) != 0 {
		t.Fatal("twice", n)
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	h := newHub(t, "tom")
	h.Hello("k", "claude", "")
	h.Claim("k", []string{"a"}, "", time.Hour)
	h.Say("k", "x", nil, "", false)
	if err := h.Save(); err != nil {
		t.Fatal(err)
	}
	g, err := New(h.file, "/x", "tomid", "tom")
	if err != nil || len(g.l.Me.Claims) != 1 || len(g.l.Me.Messages) != 1 || g.Hello("k", "", "") != "tom-1" {
		t.Fatal(err, g.l.Me)
	}
	if g.id("m") == h.l.Me.Messages[0].ID {
		t.Fatal("an id was used twice")
	}
	os.WriteFile(h.file, []byte("{bro"), 0o600)
	if _, err := New(h.file, "/x", "tomid", "tom"); err != nil {
		t.Fatal("a damaged file must not stop jam", err)
	}
}

func TestCovers(t *testing.T) {
	for _, c := range []struct {
		a, p string
		want bool
	}{{"a/b.gd", "a/b.gd", true}, {"a", "a/b.gd", true}, {"a/", "a/b/c", true}, {"a", "ab.gd", false}, {"*.gd", "x/y.gd", true}, {"l/*.tscn", "l/a.tscn", true}, {"l/*.tscn", "l/m/a.tscn", false}, {"l/**", "l/m/a", true}, {"res://a/b.gd", "a/b.gd", true}, {".", "q", true}, {"wall jump", "a.gd", false}, {"a/b.gd", "a", true}} {
		if covers(c.a, c.p) != c.want {
			t.Errorf("%s covers %s", c.a, c.p)
		}
	}
}
