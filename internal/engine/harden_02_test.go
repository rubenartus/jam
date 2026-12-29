package engine

// A model of a whole jam: up to six computers and one server. Everything that
// happens is a list of small steps made from a seed, so that a failure can be
// repeated and shortened. Every edit carries a word of its own ("tok00017").
// At the end everybody must have the same files, and a word may only be
// missing if somebody who had it in front of them removed it.
//
//	SIM_SEEDS=1-500 SIM_STEPS=120 go test ./internal/engine -run TestSim

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"jam/internal/gitx"
	"jam/internal/tscn"
)

type simStep struct {
	Box, Kind  int
	X, Y, Z, W int
}

type simBox struct {
	*box
	buf    map[string]string // what the editor holds, by file
	branch bool
}

type sim struct {
	t      *testing.T
	dir    string
	remote string
	bs     []*simBox
	n      int
	may    map[string]string // words that may be missing, and why
	wrote  map[string]string // word -> where
	lg     []string
	bad    []string
}

const simHook = `#!/bin/sh
f=$(cat "$GIT_DIR/fault.%[1]s" 2>/dev/null) || exit 0
rm -f "$GIT_DIR/fault.%[1]s"
case $f in
refuse) echo "no thanks" >&2; exit 1;;
lost) kill -9 $PPID;;
wait) touch "$GIT_DIR/waiting"; i=0; while [ ! -e "$GIT_DIR/go" ] && [ $i -lt 1000 ]; do sleep 0.01; i=$((i+1)); done; rm -f "$GIT_DIR/go" "$GIT_DIR/waiting";;
esac
exit 0
`

func newSim(t *testing.T, dir string, boxes int, editors bool) *sim {
	s := &sim{t: t, dir: dir, remote: filepath.Join(dir, "remote.git"), may: map[string]string{}, wrote: map[string]string{}}
	sh(t, "", "git", "init", "-q", "--bare", "-b", "main", s.remote)
	sh(t, s.remote, "git", "config", "gc.auto", "0")
	for _, h := range []string{"pre-receive", "post-receive"} {
		if err := os.WriteFile(filepath.Join(s.remote, "hooks", h), []byte(fmt.Sprintf(simHook, h)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Cuts a download short, once.
	cut := filepath.Join(dir, "upload-pack")
	os.WriteFile(cut, []byte("#!/bin/sh\nif [ -e \"$1/cut\" ]; then n=$(cat \"$1/cut\"); rm -f \"$1/cut\"; git upload-pack \"$@\" | { dd bs=1 count=$n 2>/dev/null; kill -9 $$; }; else exec git upload-pack \"$@\"; fi\n"), 0o755)
	for i := 0; i < boxes; i++ {
		name := []string{"ann", "bob", "cat", "dan", "eve", "fay"}[i]
		d := filepath.Join(dir, name+" ü")
		sh(t, "", "git", "clone", "-q", s.remote, d)
		sh(t, d, "git", "symbolic-ref", "HEAD", "refs/heads/jam")
		sh(t, d, "git", "config", "remote.origin.uploadpack", "'"+cut+"'")
		r, err := gitx.Open(d)
		if err != nil {
			t.Fatal(err)
		}
		h := &fakeHost{t: t, name: name, unsaved: map[string]bool{}, acked: map[string]int64{}, open: editors && i%2 == 0}
		e, err := New(r, Config{Branch: "jam", Remote: "origin", Human: name, PeerID: name}, h)
		if err != nil {
			t.Fatal(err)
		}
		s.bs = append(s.bs, &simBox{box: &box{e, t, h}, buf: map[string]string{}})
	}
	return s
}

func (s *sim) note(b *simBox, f string, a ...any) {
	who := ""
	if b != nil {
		who = b.h.name + " "
	}
	s.lg = append(s.lg, who+fmt.Sprintf(f, a...))
}
func (s *sim) fail(f string, a ...any) { s.bad = append(s.bad, fmt.Sprintf(f, a...)) }

func (s *sim) tok(b *simBox, p string) string {
	s.n++
	k := fmt.Sprintf("tok%05d", s.n)
	s.wrote[k] = b.h.name + " in " + p
	return k
}

func (s *sim) lose(text, why string) {
	for _, k := range tokRe.FindAllString(text, -1) {
		if s.may[k] == "" {
			s.may[k] = why
		}
	}
}

// gone allows the words to be missing that were in old and are not in now.
func (s *sim) gone(old, now, why string) {
	for _, k := range tokRe.FindAllString(old, -1) {
		if !strings.Contains(now, k) {
			s.lose(k, why)
		}
	}
}

func (b *simBox) put(p, text string) bool {
	if os.MkdirAll(filepath.Dir(b.disk(p)), 0o755) != nil {
		return false
	}
	return os.WriteFile(b.disk(p), []byte(text), 0o644) == nil
}

func (b *simBox) git(args ...string) (string, error) {
	c := exec.Command("git", args...)
	c.Dir = b.R.Root
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_EDITOR=true", "GIT_AUTHOR_NAME="+b.h.name, "GIT_AUTHOR_EMAIL=x@x", "GIT_COMMITTER_NAME="+b.h.name, "GIT_COMMITTER_EMAIL=x@x")
	o, err := c.CombinedOutput()
	return string(o), err
}

var simNames = []string{"s.gd", "t.txt", "a/x.gd", "a/y", "b/z/q.md", "d/e/f.gd", "main.tscn", "lvl/one.tscn", "ui/style.tres", "art/hero.png.import", "pic.bin", "lvl/two.tscn", "ui/font.tres", "a/snd.bin", "with space/ü.txt", "A2", "a", "d/e"}

func fresh(p string, tok func() string) string {
	switch filepath.Ext(p) {
	case ".bin":
		return "\x00\x01bin " + tok() + "\n"
	case ".tscn":
		return "[gd_scene format=3]\n\n[node name=\"Root\" type=\"Node2D\"]\n\n[node name=\"" + tok() + "\" type=\"Node2D\" parent=\".\"]\n"
	}
	switch filepath.Ext(p) {
	case ".tres":
		return "[gd_resource type=\"Resource\" format=3]\n\n[sub_resource type=\"Curve\" id=\"" + tok() + "\"]\nmin_value = -1.0\n\n[resource]\nmetadata/note = \"" + tok() + "\"\n"
	case ".import":
		return "[remap]\n\nimporter=\"texture\"\ntype=\"CompressedTexture2D\"\n\n[deps]\n\nsource_file=\"res://art/hero.png\"\n\n[params]\n\ncompress/mode=\"" + tok() + "\"\nmipmaps/limit=-1\nprocess/size=\"" + tok() + "\"\n"
	}
	t := ""
	for i := 0; i < 6; i++ {
		t += tok() + "\n"
	}
	return t
}

// setIn gives a section of a Godot file (the i-th that begins with head) a
// value for key.
func setIn(text, head string, i int, key, val string) string {
	n := strings.Count(text, "\n"+head)
	if n == 0 {
		return text
	}
	at := 0
	for i %= n; i >= 0; i-- {
		at += strings.Index(text[at:], "\n"+head) + 1
	}
	end := len(text)
	if j := strings.Index(text[at:], "\n["); j >= 0 {
		end = at + j
	}
	var out []string
	for _, l := range strings.Split(strings.TrimRight(text[at:end], "\n"), "\n") {
		if !strings.HasPrefix(l, key+" = ") {
			out = append(out, l)
		}
	}
	return text[:at] + strings.Join(out, "\n") + "\n" + key + " = " + val + "\n" + text[end:]
}

// edited returns text after one edit of the given kind.
func edited(p, text string, x, y int, tok func() string) string {
	switch filepath.Ext(p) {
	case ".bin":
		return "\x00\x01bin " + tok() + "\n"
	case ".tres":
		switch y % 4 {
		case 0:
			return setIn(text, "[resource]", 0, "metadata/note", "\""+tok()+"\"")
		case 1:
			return setIn(text, "[sub_resource", x, "metadata/note", "\""+tok()+"\"")
		}
		return strings.Replace(text, "\n[resource]", "\n[sub_resource type=\"Curve\" id=\""+tok()+"\"]\nmin_value = -2.0\n\n[resource]", 1)
	case ".import":
		ls := strings.Split(text, "\n")
		for i, l := range ls {
			if k, _, ok := strings.Cut(l, "="); ok && k == []string{"compress/mode", "process/size"}[x%2] {
				ls[i] = k + "=\"" + tok() + "\""
			}
		}
		return strings.Join(ls, "\n")
	case ".tscn":
		switch x % 5 {
		case 0: // a property of any node
			return setIn(text, "[node", y, "metadata/note", "\""+tok()+"\"")
		case 1: // the last node gets another parent
			ns := regexp.MustCompile(`name="(tok\d+)" type="Node2D" parent="([^"]*)"`).FindAllStringSubmatchIndex(text, -1)
			if n := len(ns); n > 1 && text[ns[n-1][4]:ns[n-1][5]] == "." && text[ns[y%(n-1)][4]:ns[y%(n-1)][5]] == "." {
				l, to := ns[n-1], ns[y%(n-1)]
				return text[:l[4]] + text[to[2]:to[3]] + text[l[5]:]
			}
		}
		if y%4 == 0 {
			if i := strings.LastIndex(text, "\n[node"); i > 0 && strings.Count(text, "[node") > 2 {
				return text[:i]
			}
		}
		if y%4 == 1 { // the same property of the same node: may clash
			var out []string
			for _, l := range strings.Split(text, "\n") {
				if !strings.HasPrefix(l, "editor_description") {
					out = append(out, l)
				}
				if strings.HasPrefix(l, "[node name=\"Root\"") {
					out = append(out, "editor_description = \""+tok()+"\"")
				}
			}
			return strings.Join(out, "\n")
		}
		return strings.TrimRight(text, "\n") + "\n\n[node name=\"" + tok() + "\" type=\"Node2D\" parent=\".\"]\n"
	}
	ls := strings.SplitAfter(text, "\n")
	i := x % len(ls)
	switch y % 6 {
	case 0: // replace a line
		return strings.Join(ls[:i], "") + tok() + "\n" + strings.Join(ls[min(i+1, len(ls)):], "")
	case 1: // remove a line
		return strings.Join(ls[:i], "") + strings.Join(ls[min(i+1, len(ls)):], "")
	case 2:
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return text + tok() + "\n"
	}
	return strings.Join(ls[:i], "") + tok() + "\n" + strings.Join(ls[i:], "")
}

func godot(p string) bool { return tscn.Handles(p) || filepath.Ext(p) == ".import" }

func pick(l []string, x int) string {
	if len(l) == 0 {
		return ""
	}
	return l[x%len(l)]
}

func (b *simBox) heldAt(p string) bool {
	for h := range b.Snapshot().Held {
		if h == p || strings.HasPrefix(h, p+"/") || strings.HasPrefix(p, h+"/") {
			return true
		}
	}
	return false
}

const simKinds = 40

func (s *sim) step(o simStep) {
	b := s.bs[o.Box%len(s.bs)]
	fl, dl := b.list(false), b.list(true)
	p := pick(fl, o.X)
	tok := func() string { return s.tok(b, p) }
	switch k := o.Kind % simKinds; {
	case k < 9: // edit
		if p == "" || b.h.unsaved[p] {
			return
		}
		old := b.read(p)
		now := edited(p, old, o.Y, o.Z, tok)
		s.gone(old, now, "removed by "+b.h.name)
		if fi, err := os.Lstat(b.disk(p)); err != nil || os.WriteFile(b.disk(p), []byte(now), fi.Mode()) != nil {
			return
		}
		s.note(b, "edit %s, last word tok%05d", p, s.n)
	case k < 11: // create
		p = pick(simNames, o.X)
		if exists(b.disk(p)) || b.heldAt(p) {
			return
		}
		if b.put(p, fresh(p, tok)) {
			s.note(b, "create %s, last word tok%05d", p, s.n)
		}
	case k == 11: // delete
		if p == "" || b.h.unsaved[p] {
			return
		}
		s.lose(b.read(p), "file deleted by "+b.h.name)
		b.rm(p)
		s.note(b, "delete %s", p)
	case k < 14: // rename or move
		q := pick(simNames, o.Y)
		if p == "" || b.heldAt(p) || b.heldAt(q) || b.h.unsaved[p] || exists(b.disk(q)) || filepath.Ext(p) != filepath.Ext(q) && (o.Z%4 != 0 || godot(p) || godot(q)) || os.MkdirAll(filepath.Dir(b.disk(q)), 0o755) != nil {
			return
		}
		if os.Rename(b.disk(p), b.disk(q)) == nil {
			s.note(b, "move %s to %s", p, q)
			if o.Z%3 == 0 { // and change it at once
				old := b.read(q)
				now := edited(q, old, o.Y, o.W, tok)
				s.gone(old, now, "removed by "+b.h.name)
				b.put(q, now)
				s.note(b, " ... and edit it, last word tok%05d", s.n)
			}
		}
	case k == 14: // move a folder
		d, q := pick(dl, o.X), pick([]string{"m1", "m2", "a", "b", "m1/n", "d"}, o.Y)
		if d == "" || b.heldAt(d) || b.heldAt(q) || exists(b.disk(q)) || strings.HasPrefix(q, d+"/") || len(b.h.unsaved) > 0 {
			return
		}
		os.MkdirAll(filepath.Dir(b.disk(q)), 0o755)
		if os.Rename(b.disk(d), b.disk(q)) == nil {
			s.note(b, "move folder %s to %s", d, q)
		}
	case k == 15: // exec bit
		if p != "" {
			os.Chmod(b.disk(p), []os.FileMode{0o644, 0o755}[o.Y%2])
			s.note(b, "mode of %s: %d", p, o.Y%2)
		}
	case k < 18: // an editor: opens, later saves what it has
		if p = ""; len(b.h.unsaved) > 0 {
			for q := range b.h.unsaved {
				if p == "" || q < p {
					p = q
				}
			}
			now := edited(p, b.buf[p], o.Y, 3, func() string { return s.tok(b, p) })
			if o.Z%5 == 0 {
				s.note(b, "editor closes %s without saving", p)
			} else if b.put(p, now) {
				s.gone(b.buf[p], now, "replaced in the editor of "+b.h.name)
				s.note(b, "editor saves %s, last word tok%05d", p, s.n)
			}
			delete(b.h.unsaved, p)
			delete(b.buf, p)
			return
		}
		p = pick(fl, o.X)
		if p == "" || b.heldAt(p) || filepath.Ext(p) == ".bin" {
			return
		}
		b.h.unsaved[p] = true
		b.buf[p] = b.read(p)
		s.note(b, "editor has unsaved %s", p)
	case k == 18: // an editor that has not reloaded saves its old version plus something
		if !b.h.open {
			return
		}
		if o.Y%2 == 0 || b.buf["="+p] == "" {
			if p != "" && editable(p) && !b.h.unsaved[p] {
				b.buf["="+p] = b.read(p)
				b.h.acked[p] = b.h.wrote[p]
				s.note(b, "editor loads %s", p)
			}
			return
		}
		if b.Snapshot().Held[p].Conflict != "" || b.h.unsaved[p] || b.h.acked[p] >= b.h.wrote[p] && b.buf["="+p] != b.read(p) {
			return // changed by something else than jam: not jam's to notice
		}
		if s.touchedSince(b, p) {
			return
		}
		now := edited(p, b.buf["="+p], o.X, 3, tok)
		if b.put(p, now) {
			s.gone(b.buf["="+p], now, "replaced in the editor of "+b.h.name)
			b.buf["="+p] = now
			s.note(b, "editor saves its old %s, last word tok%05d", p, s.n)
		}
	case k == 19:
		if err := b.Pause(); err == nil {
			s.note(b, "pause")
		}
	case k < 22:
		b.Resume(false, false)
		s.note(b, "resume")
	case k == 22: // back to an older version
		if p == "" || b.h.unsaved[p] {
			return
		}
		v, _ := b.History(p, 10)
		if len(v) == 0 {
			return
		}
		old := b.read(p)
		if err := b.Restore(p, v[o.Y%len(v)].Commit); err == nil {
			s.gone(old, b.read(p), "went back to an older version")
			s.note(b, "restore %s to %s", p, v[o.Y%len(v)].Commit)
		}
	case k == 23: // restart
		e, err := New(b.R, b.C, b.h)
		if err != nil {
			s.fail("%s cannot start: %v", b.h.name, err)
			return
		}
		b.Engine = e
		s.note(b, "restart")
	case k == 24 || k == 25:
		s.gitByHand(b, o)
	case k == 26:
		s.server(b, o)
	case k < 30:
		s.resolve(b, o)
	case k == 30: // two at the same moment
		s.race(b, o)
	default:
		s.sync(b)
	}
}

// touchedSince: a program that is neither jam nor the editor changed the file
// after the editor read it. Then the old version wins, as it always did.
func (s *sim) touchedSince(b *simBox, p string) bool {
	l := b.st.Behind[p]
	if len(l) == 0 {
		return b.read(p) != b.buf["="+p]
	}
	te, _ := b.R.TreeEntry("HEAD", p)
	now, _ := b.readDisk(p)
	return now != side(te) || b.readTree(l[0].Base) != b.buf["="+p]
}

func (s *sim) everything(b *simBox) string {
	var t strings.Builder
	for _, p := range b.list(false) {
		t.WriteString(b.read(p))
	}
	return t.String()
}

func (s *sim) onServer() string {
	c := exec.Command("git", "grep", "-a", "-h", "tok", "refs/heads/jam")
	c.Dir = s.remote
	o, _ := c.Output()
	return string(o)
}

// gitByHand is somebody who also uses git. What git itself throws away is
// allowed to be gone, unless the server had it.
func (s *sim) gitByHand(b *simBox, o simStep) {
	if len(b.h.unsaved) > 0 {
		return
	}
	if on, _ := b.git("symbolic-ref", "-q", "HEAD"); strings.TrimSpace(on) != "refs/heads/jam" || b.R.Rev("HEAD") == "" {
		return
	}
	before := s.everything(b)
	what := ""
	run := func(args ...string) bool {
		out, err := b.git(args...)
		what += " git " + strings.Join(args, " ")
		if err != nil {
			what += "(!)"
			_ = out
		}
		return err == nil
	}
	switch o.Y % 9 {
	case 0:
		run("add", "-A")
		run("commit", "-qm", "by hand")
	case 1:
		run("add", "-A")
		run("commit", "-q", "--amend", "-m", "amended")
	case 2:
		run("reset", "-q", "--hard", fmt.Sprintf("HEAD~%d", o.Z%4))
	case 3:
		if run("stash", "-q", "-u") {
			if o.Z%2 == 0 {
				s.note(b, "%s", what)
				s.sync(b)
				what = ""
			}
			if !run("stash", "pop", "-q") {
				s.sync(b) // must not share a half-finished merge
				if m := s.onServer(); strings.Contains(s.markers(), "<<<<<<<") {
					s.fail("conflict markers were shared after git stash pop: %s", m)
				}
				was := s.everything(b)
				run("checkout", "-q", "--theirs", ".")
				s.gone(was, s.everything(b), "gave way to the stash of "+b.h.name)
				run("reset", "-q")
			}
		}
	case 4, 5: // work on another branch, then bring it over
		side := fmt.Sprintf("side%d", s.n)
		if !run("checkout", "-q", "-b", side) {
			break
		}
		f := fmt.Sprintf("side%d.txt", s.n)
		k := s.tok(b, f)
		b.put(f, k+"\n")
		run("add", "-A")
		run("commit", "-qm", "side")
		if r := b.try(); r.State == "ok" {
			s.fail("%s synced while on another branch", b.h.name)
		}
		if !run("checkout", "-q", "jam") {
			s.lose(k, "left on another branch")
		} else {
			if o.Z%2 == 0 {
				s.note(b, "%s", what)
				s.sync(b)
				what = ""
			}
			if !run("merge", "-q", "--no-ff", "-m", "side", side) {
				merging := exists(filepath.Join(b.R.GitDir, "MERGE_HEAD")) // or git did not even begin
				if r := b.try(); r.State == "ok" && merging {
					s.fail("%s synced during a merge", b.h.name)
				}
				run("merge", "--abort")
				s.lose(k, "left on another branch")
			}
		}
	case 6:
		if run("branch", "-f", "older", fmt.Sprintf("HEAD~%d", 1+o.Z%3)) {
			run("add", "-A")
			run("commit", "-qm", "before rebase")
			if !run("rebase", "-q", "older") {
				run("rebase", "--abort")
			}
		}
	case 7: // rewrite the shared branch
		was := s.onServer()
		run("push", "-q", "-f", "origin", fmt.Sprintf("HEAD~%d:refs/heads/jam", o.Z%4))
		s.destroyed(b, was)
	case 8:
		run("checkout", "-q", "--detach")
		if r := b.try(); r.State == "ok" {
			s.fail("%s synced with a detached HEAD", b.h.name)
		}
		run("checkout", "-q", "jam")
	}
	s.note(b, "by hand:%s", what)
	srv := s.onServer()
	now := s.everything(b)
	for _, k := range tokRe.FindAllString(before, -1) {
		if !strings.Contains(now, k) && !strings.Contains(srv, k) {
			s.lose(k, "thrown away with git by "+b.h.name)
		}
	}
	if on, _ := b.git("symbolic-ref", "-q", "HEAD"); strings.TrimSpace(on) != "refs/heads/jam" {
		if o, err := b.git("checkout", "-q", "-f", "jam"); err != nil {
			s.fail("cannot get back to jam: %s", o)
		}
	}
}

// destroyed allows what the server just lost to be gone if no computer has it:
// its author had reset it away before, with git.
func (s *sim) destroyed(b *simBox, was string) {
	left := s.onServer()
	for _, x := range s.bs {
		left += s.everything(x)
	}
	s.gone(was, left, "the last copy was thrown away on the server by "+b.h.name)
}

func (s *sim) markers() string {
	c := exec.Command("git", "grep", "-h", "^<<<<<<<", "refs/heads/jam")
	c.Dir = s.remote
	o, _ := c.Output()
	return string(o)
}

func (s *sim) fault(when, what string) {
	os.WriteFile(filepath.Join(s.remote, "fault."+when), []byte(what), 0o644)
}
func (s *sim) noFault() {
	for _, f := range []string{"fault.pre-receive", "fault.post-receive", "cut", "go", "waiting"} {
		os.Remove(filepath.Join(s.remote, f))
	}
}

func (s *sim) server(b *simBox, o simStep) {
	switch o.Y % 6 {
	case 0:
		s.note(b, "the server refuses once")
		s.fault("pre-receive", "refuse")
	case 1:
		s.note(b, "the server takes it, the answer is lost")
		s.fault("post-receive", "lost")
	case 2:
		n := []int{3, 200, 700, 1500, 4000}[o.Z%5]
		s.note(b, "the download ends after %d bytes", n)
		os.WriteFile(filepath.Join(s.remote, "cut"), []byte(fmt.Sprint(n)), 0o644)
	case 3:
		s.note(b, "the server is away")
		os.Rename(s.remote, s.remote+".away")
		s.sync(b)
		os.Rename(s.remote+".away", s.remote)
		return
	case 4:
		s.note(nil, "the shared branch is deleted")
		was := s.onServer()
		c := exec.Command("git", "update-ref", "-d", "refs/heads/jam")
		c.Dir = s.remote
		c.Run()
		s.destroyed(b, was)
	case 5: // the network is slow, and people go on working
		s.race(b, o)
		return
	}
	s.sync(b)
	s.noFault()
}

// race lets others sync, and b itself go on working, while b's upload hangs.
func (s *sim) race(b *simBox, o simStep) {
	s.note(b, "a slow upload begins {")
	s.fault("pre-receive", "wait")
	done := make(chan Result, 1)
	go func() { done <- b.Engine.Sync(true) }()
	var r Result
	over := false
	for !over && !exists(filepath.Join(s.remote, "waiting")) {
		select {
		case r = <-done:
			over = true
		case <-time.After(3 * time.Millisecond):
		}
	}
	if !over {
		s.step(simStep{Box: o.Box, Kind: []int{0, 0, 11, 12, 27, 19}[o.Z%6], X: o.W, Y: o.X, Z: o.Z})
		c := s.bs[(o.Box+1+o.X%max(1, len(s.bs)-1))%len(s.bs)]
		if c != b {
			s.sync(c)
		}
		os.WriteFile(filepath.Join(s.remote, "go"), nil, 0o644)
		r = <-done
	}
	s.noFault()
	s.note(b, "} %s %s", r.State, r.Text)
	s.after(b, r)
}

func (s *sim) sync(b *simBox) {
	r := b.try()
	s.note(b, "sync: %s %s, pulled %d, conflicts %d, at %.8s", r.State, firstLine(r.Text), r.Pulled, r.Conflicts, b.R.Rev("HEAD"))
	s.after(b, r)
}

func (s *sim) after(b *simBox, r Result) {
	if r.State == "error" {
		s.fail("%s: %s", b.h.name, r.Text)
	}
	if r.State != "paused" {
		return
	}
	switch b.Snapshot().Pause {
	case "deletes": // every deletion in here is one somebody wanted
		b.Resume(true, false)
		s.note(b, "resume --allow-deletes")
	case "rewritten":
		b.Resume(false, true)
		s.note(b, "resume --accept-remote")
	}
}

// resolve is an agent that looks at the versions in the bundle, not at
// anything newer jam did not show.
func (s *sim) resolve(b *simBox, o simStep) {
	var ids []string
	st := b.Snapshot()
	for id := range st.Conflicts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	id := pick(ids, o.X)
	if id == "" {
		return
	}
	c := st.Conflicts[id]
	ext := filepath.Ext(c.Path)
	see := func(n string) string {
		t, _ := os.ReadFile(filepath.Join(b.BundleDir(id), n+ext))
		return string(t)
	}
	ours, theirs, disk := see("ours"), see("theirs"), b.read(c.Path)
	if c.Structural {
		old := ours
		q := fmt.Sprintf("aside%d%s", s.n, ext)
		if old == "" {
			old = b.readTree(c.Ours)
		}
		if old == "" {
			old = theirs // the folder is ours, the file was theirs
		}
		s.tok(b, q)
		if old != "" {
			b.put(q, old)
		}
		_, _, err := b.Resolve(id, "", true)
		s.note(b, "structural %s: kept as %s, %v", c.Path, q, err)
		return
	}
	if b.h.unsaved[c.Path] {
		return
	}
	k := o.Y % 4
	if ext == ".bin" && k > 1 {
		k = o.Z % 2
	}
	switch k {
	case 0:
		_, _, err := b.Resolve(id, "theirs", false)
		if err == nil {
			s.gone(ours+disk, b.read(c.Path), "gave way to the shared version")
		}
		s.note(b, "%s %s: take theirs, %v", id, c.Path, err)
	case 1:
		_, _, err := b.Resolve(id, "ours", false)
		if err == nil {
			s.gone(ours+theirs, disk, "gave way to ours")
		}
		s.note(b, "%s %s: take ours, %v", id, c.Path, err)
	default:
		if fi, err := os.Lstat(b.disk(c.Path)); err == nil && fi.IsDir() {
			return
		}
		var out string
		if ext == ".tscn" && strings.Contains(theirs, "[gd_scene") {
			out = strings.TrimRight(theirs, "\n") + "\n"
			for _, k := range tokRe.FindAllString(disk+ours, -1) {
				if !strings.Contains(out, k) {
					out += "\n[node name=\"" + k + "\" type=\"Node2D\" parent=\".\"]\n"
				}
			}
		} else if ext == ".tres" && strings.Contains(theirs, "\n[resource]") {
			out = theirs
			for _, k := range tokRe.FindAllString(disk+ours, -1) {
				if !strings.Contains(out, k) {
					out = strings.Replace(out, "\n[resource]", "\n[sub_resource type=\"Curve\" id=\""+k+"\"]\n\n[resource]", 1)
				}
			}
		} else if ext == ".import" && theirs != "" {
			out = strings.TrimRight(theirs, "\n") + "\n"
			for _, k := range tokRe.FindAllString(disk+ours, -1) {
				if !strings.Contains(out, k) {
					out += "note/" + k + "=1\n"
				}
			}
		} else if ext == ".tscn" || ext == ".tres" || ext == ".import" { // they deleted it: ours stays
			out = disk
			if disk == "<none>" {
				out = ours
			}
			out = strings.TrimRight(out, "\n") + "\n\n"
		} else {
			out = theirs
			if out != "" && !strings.HasSuffix(out, "\n") {
				out += "\n"
			}
			for _, k := range tokRe.FindAllString(disk+ours, -1) {
				if !strings.Contains(out, k) {
					out += k + "\n"
				}
			}
			out += s.tok(b, c.Path) + "\n"
		}
		if !b.put(c.Path, out) {
			return
		}
		_, _, err := b.Resolve(id, "", false)
		s.note(b, "%s %s: combine, last word tok%05d, %v", id, c.Path, s.n, err)
	}
}

// rest waits until jam finds every file calm.
func (b *simBox) rest() {
	if b.C.Quiet > 0 {
		b.Settle(10 * time.Second)
	}
}

func (s *sim) finish(rnd *rand.Rand) {
	s.note(nil, "--- everybody comes back and finishes")
	s.noFault()
	for round := 0; ; round++ {
		open := false
		for i, b := range s.bs {
			b.h.unsaved = map[string]bool{}
			b.rest()
			if b.Snapshot().Pause == "user" {
				b.Resume(false, false)
			}
			s.sync(b)
			for n := 0; n < 40 && len(b.Snapshot().Conflicts) > 0; n++ {
				s.resolve(b, simStep{Box: i, X: rnd.Intn(100), Y: rnd.Intn(100), Z: rnd.Intn(100)})
			}
			b.rest()
			s.sync(b)
			st := b.Snapshot()
			open = open || len(st.Held) > 0 || len(st.Conflicts) > 0
		}
		same := true
		for _, b := range s.bs {
			same = same && b.R.Rev("HEAD") == s.bs[0].R.Rev("HEAD")
		}
		if same && !open {
			break
		}
		if round == 25 {
			s.fail("they do not come to rest")
			break
		}
	}
	at := s.bs[0].R.Rev("HEAD")
	for i := 0; i < 2; i++ {
		for _, b := range s.bs {
			s.sync(b)
			if g := b.R.Rev("HEAD"); g != at {
				s.fail("%s still makes commits although nobody does anything", b.h.name)
			}
		}
	}
	list := func(b *simBox) string {
		var l []string
		for _, p := range b.list(false) {
			fi, _ := os.Lstat(b.disk(p))
			l = append(l, fmt.Sprintf("%s %v %q", p, fi.Mode()&0o100 != 0, b.read(p)))
		}
		return strings.Join(l, "\n")
	}
	want := list(s.bs[0])
	for _, b := range s.bs {
		if g := list(b); g != want {
			s.fail("%s has other files than %s:\n%s\n--- instead of\n%s", b.h.name, s.bs[0].h.name, g, want)
		}
		if out, _ := b.R.Run("status", "--porcelain"); out != "" {
			s.fail("%s: git status is not clean: %s", b.h.name, out)
		}
	}
	for _, p := range s.bs[0].list(false) {
		if tscn.Handles(p) {
			if err := tscn.Check(s.bs[0].read(p)); err != nil {
				s.fail("%s is broken: %v\n%s", p, err, s.bs[0].read(p))
			}
		}
	}
	if strings.Contains(want, "<<<<<<<") {
		s.fail("conflict markers in the files")
	}
	var lost []string
	for k, by := range s.wrote {
		if s.may[k] == "" && !strings.Contains(want, k) && !s.never(k) {
			lost = append(lost, k+" (by "+by+")")
		}
	}
	sort.Strings(lost)
	if len(lost) > 0 {
		s.fail("vanished although nobody removed it: %s", strings.Join(lost, ", "))
	}
}

// never: the word was handed out but never written to a file.
func (s *sim) never(k string) bool {
	for _, l := range s.lg {
		if strings.Contains(l, "without saving") || strings.Contains(l, "kept as") {
			for _, b := range s.bs {
				if o, _ := b.R.Run("log", "--all", "-1", "--format=%h", "-S"+k); o != "" {
					return false
				}
			}
			return true
		}
	}
	return false
}

func simRun(t *testing.T, seed int64, steps []simStep) *sim {
	dir, err := os.MkdirTemp(os.Getenv("SIM_DIR"), "sim-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	s := newSim(t, dir, 2+int(seed%5), seed%3 == 0)
	if seed%4 == 1 { // as in real life: files have to rest before they are shared
		for _, b := range s.bs {
			b.C.Quiet = 60 * time.Millisecond
		}
	}
	for i := 0; i < 10; i++ {
		p := simNames[i]
		s.bs[0].put(p, fresh(p, func() string { return s.tok(s.bs[0], p) }))
	}
	for _, b := range s.bs {
		b.rest()
		s.sync(b)
	}
	for _, o := range steps {
		if s.step(o); len(s.bad) > 0 {
			return s
		}
	}
	s.finish(rand.New(rand.NewSource(seed)))
	return s
}

func simSteps(seed int64, n int) []simStep {
	rnd := rand.New(rand.NewSource(seed))
	var l []simStep
	for i := 0; i < n; i++ {
		o := simStep{rnd.Intn(60), rnd.Intn(simKinds), rnd.Intn(5040), rnd.Intn(5040), rnd.Intn(5040), rnd.Intn(5040)}
		if rnd.Intn(5) < 2 { // most seeds have more of something
			switch seed % 7 {
			case 0:
				o.Kind = 24 // git by hand
			case 1:
				o.Kind = 26 // a bad server
			case 2: // all on the same line, renamed and deleted now and then
				o.Kind, o.X = []int{0, 0, 0, 0, 11, 12, 13}[rnd.Intn(7)], 0
				o.Y, o.Z = o.Y%2, 0
			case 3:
				o.Kind = 12 + rnd.Intn(3) // everything moves
			case 4:
				o.Kind = 16 + rnd.Intn(3) // editors
			}
		}
		l = append(l, o)
	}
	return l
}

func TestSim(t *testing.T) {
	lo, hi, n := 1, 4, 30
	if testing.Short() {
		hi = 2
	}
	if v := os.Getenv("SIM_SEEDS"); v != "" {
		fmt.Sscanf(v, "%d-%d", &lo, &hi)
	}
	if v := os.Getenv("SIM_STEPS"); v != "" {
		fmt.Sscan(v, &n)
	}
	for seed := int64(lo); seed <= int64(hi); seed++ {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) {
			steps := simSteps(seed, n)
			s := simRun(t, seed, steps)
			if len(s.bad) == 0 {
				return
			}
			if os.Getenv("SIM_SHRINK") != "" {
				for size := len(steps) / 2; size > 0; {
					cut := false
					for i := 0; i+size <= len(steps); {
						less := append(append([]simStep{}, steps[:i]...), steps[i+size:]...)
						if r := simRun(t, seed, less); len(r.bad) > 0 {
							steps, s, cut = less, r, true
						} else {
							i += size
						}
					}
					if size == 1 && !cut {
						break
					}
					size = max(1, size/2)
				}
			}
			t.Errorf("%s\n%s\n%#v", strings.Join(s.bad, "\n"), strings.Join(s.lg, "\n"), steps)
		})
	}
}
