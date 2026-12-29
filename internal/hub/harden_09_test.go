package hub

import (
	"crypto/md5"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"jam/internal/engine"
)

type bench struct {
	*Hub
	t    time.Time
	file string
	born int64
}

func newBench(t *testing.T) *bench {
	d := t.TempDir()
	b := &bench{file: filepath.Join(d, "hub.json"), born: time.Now().UnixMilli()}
	b.open(t)
	return b
}

func (b *bench) open(t *testing.T) {
	h, err := New(b.file, filepath.Dir(b.file), "id", "ann")
	if err != nil {
		t.Fatal(err)
	}
	b.t = time.Now().Add(time.Minute) // past the first seconds after a start
	h.Now = func() time.Time { return b.t }
	b.Hub = h
}

func (b *bench) says(since int64, acks map[string]int64, unsaved ...string) ([]string, map[string]int64, int64) {
	return b.SetEditor(Editor{PID: os.Getpid(), Started: b.born, Edited: 1, Unsaved: unsaved}, since, acks)
}

// A laptop sleeps for hours with unsaved work in Godot. When it wakes, jam may
// look around before Godot has said a word.
func TestEditorSurvivesSleep(t *testing.T) {
	b := newBench(t)
	b.says(0, nil, "l.tscn")
	b.t = b.t.Add(time.Second)
	b.Unsaved()
	b.t = b.t.Add(9 * time.Hour)
	if !b.Unsaved()["l.tscn"] || !b.EditorOpen() {
		t.Fatal("the unsaved work was forgotten")
	}
}

// An editor that hangs does not block others for ever, but what it has in
// memory still counts when it comes back.
func TestFrozenEditorStillHoldsOldVersions(t *testing.T) {
	b := newBench(t)
	b.says(0, nil, "l.tscn")
	for i := 0; i < 40; i++ {
		b.t = b.t.Add(30 * time.Second)
		b.Unsaved()
	}
	if b.Unsaved()["l.tscn"] {
		t.Fatal("still waits after 20 minutes of silence")
	}
	if !b.EditorOpen() || !b.EditorHolds("l.tscn", 1, b.t.UnixMilli()) {
		t.Fatal("forgotten although it runs")
	}
}

func (b *bench) put(t *testing.T, s string) string {
	t.Helper()
	f := filepath.Join(filepath.Dir(b.file), "l.tscn")
	if err := os.WriteFile(f, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, b.t, b.t); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", md5.Sum([]byte(s)))
}

func (b *bench) saved(m map[string]string) {
	b.SetEditor(Editor{PID: os.Getpid(), Started: b.born, Saved: m}, 0, nil)
}

func TestWhoWroteIt(t *testing.T) {
	b := newBench(t)
	want := func(w engine.Writer) {
		t.Helper()
		if g := b.Writer("l.tscn"); g != w {
			t.Fatalf("got %v, want %v", g, w)
		}
	}
	b.saved(map[string]string{})
	b.put(t, "old")
	want(engine.Unknown) // too early to tell
	b.t = b.t.Add(time.Second)
	b.saved(map[string]string{})
	want(engine.Unknown) // this may have been written before the file was
	b.t = b.t.Add(time.Second)
	b.saved(map[string]string{})
	want(engine.Other)
	b.DiskChanged("l.tscn")
	if b.SavedOver("l.tscn") {
		t.Fatal("nobody saved it")
	}
	b.t = b.t.Add(time.Second)
	sum := b.put(t, "new")
	b.saved(map[string]string{"l.tscn": sum})
	want(engine.Editor)
	if !b.SavedOver("l.tscn") {
		t.Fatal("a save over an agent's work was not noticed")
	}
	b.t = b.t.Add(time.Second)
	b.put(t, "old")
	b.t = b.t.Add(time.Second)
	b.saved(map[string]string{"l.tscn": sum})
	b.t = b.t.Add(time.Second)
	b.saved(map[string]string{"l.tscn": sum})
	want(engine.Other)
}

func TestEtime(t *testing.T) {
	for s, want := range map[string]int64{"00:05": 5, "01:02:03": 3723, "2-01:00:00": 176400} {
		if n, ok := etime(s); !ok || n != want {
			t.Fatal(s, n, ok)
		}
	}
	if !startedBefore(os.Getpid(), time.Now().UnixMilli()) {
		t.Fatal("this process is older than now")
	}
	if startedBefore(1, 1000) {
		t.Fatal("nothing here ran in 1970")
	}
}

// Two editors on one folder: what one saves, the other has to take in.
func TestSecondEditorHearsOfASave(t *testing.T) {
	b := newBench(t)
	two := func(since int64) ([]string, int64) {
		l, _, n := b.SetEditor(Editor{PID: 1, Started: b.born}, since, nil)
		return l, n
	}
	_, next := two(0)
	b.saved(map[string]string{})
	b.saved(map[string]string{"l.tscn": "1"})
	if l, _ := two(next); len(l) != 1 || l[0] != "l.tscn" {
		t.Fatal(l)
	}
}

// An agent wrote a file and said so, then Godot saved over it. What is there now
// is not the agent's work.
func TestAgentWroteOnlyWhatIsStillThere(t *testing.T) {
	b := newBench(t)
	b.put(t, "agent")
	b.DiskChanged("l.tscn")
	b.t = b.t.Add(300 * time.Millisecond)
	b.put(t, "godot")
	if b.AgentWrote("l.tscn") {
		t.Fatal("the save of the editor counts as the agent's")
	}
	b.t = b.t.Add(time.Second)
	b.put(t, "agent again")
	b.DiskChanged("l.tscn")
	b.t = b.t.Add(5 * time.Minute)
	if !b.AgentWrote("l.tscn") {
		t.Fatal("forgotten, although nobody has touched it since")
	}
}
