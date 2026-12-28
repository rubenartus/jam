package engine

// Fuzz: 3 clones, random edits/moves/deletes of files and folders, random
// unsaved editors, random resolutions, random restarts of the engine.
// Checks: (1) all clones end equal; (2) every line ever synced is still in
// the history; (3) no line vanishes from the final tree unless somebody
// deleted the file it was in or chose a side against it.
// FUZZ_SEEDS=first-last FUZZ_ROUNDS=n

import (
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var tokRe = regexp.MustCompile(`tok\d+`)

func (b *box) list(dirs bool) []string {
	var l []string
	filepath.WalkDir(b.R.Root, func(p string, d fs.DirEntry, err error) error {
		if p == b.R.Root || err != nil {
			return nil
		}
		rel, _ := filepath.Rel(b.R.Root, p)
		if rel == ".git" || rel == ".jam" {
			return filepath.SkipDir
		}
		if d.IsDir() == dirs {
			l = append(l, rel)
		}
		return nil
	})
	sort.Strings(l)
	return l
}

func TestFuzzTree(t *testing.T) {
	lo, hi, rounds := 1, 6, 25
	if s := os.Getenv("FUZZ_SEEDS"); s != "" {
		fmt.Sscanf(s, "%d-%d", &lo, &hi)
	}
	if s := os.Getenv("FUZZ_ROUNDS"); s != "" {
		fmt.Sscan(s, &rounds)
	}
	for seed := lo; seed <= hi; seed++ {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) { fuzz(t, int64(seed), rounds) })
	}
}

func fuzz(t *testing.T, seed int64, rounds int) {
	rnd := rand.New(rand.NewSource(seed))
	remote := newRemote(t)
	bs := []*box{newBox(t, remote, "ann"), newBox(t, remote, "bob"), newBox(t, remote, "cat")}
	n := 0
	tok := func() string { n++; return fmt.Sprintf("tok%05d", n) }
	may := map[string]string{}
	synced := map[string]bool{}
	var lg []string
	note := func(f string, a ...any) { lg = append(lg, fmt.Sprintf(f, a...)) }
	defer func() {
		if t.Failed() {
			t.Log("\n" + strings.Join(lg, "\n"))
		}
	}()
	lose := func(s, why string) {
		for _, k := range tokRe.FindAllString(s, -1) {
			if may[k] == "" {
				may[k] = why
			}
		}
	}
	body := func() string {
		s := ""
		for i := 0; i < 8; i++ {
			s += tok() + "\n"
		}
		return s
	}
	names := []string{"a", "b", "c", "a/x", "a/y", "b/x", "b/z/q", "c/w", "d/e/f", "d/e/g", "with space/ü.txt", "A", "x.gd"}
	for i := 0; i < 6; i++ {
		p := names[3+i%8]
		if !exists(bs[0].disk(p)) {
			bs[0].write(p, body())
		}
	}
	for _, b := range bs {
		b.sync()
	}
	held := func(b *box, p string) bool {
		for h := range b.st.Held {
			if h == p || strings.HasPrefix(h, p+"/") || strings.HasPrefix(p, h+"/") {
				return true
			}
		}
		return false
	}
	resolveAll := func(b *box, prob int) {
		for id, c := range b.Snapshot().Conflicts {
			if rnd.Intn(100) >= prob {
				continue
			}
			oursT, theirsT := b.readTree(c.Ours), b.headAny(c.Path)
			if c.Structural {
				lose(oursT+b.readTree(c.Theirs), "structural")
				b.Resolve(id, "", true)
				note("%s resolve structural %s", b.h.name, c.Path)
				continue
			}
			switch rnd.Intn(3) {
			case 0:
				lose(oursT+b.read(c.Path), "took theirs")
				_, _, err := b.Resolve(id, "theirs", false)
				note("%s take theirs %s %v", b.h.name, c.Path, err)
			case 1:
				lose(theirsT+b.readTree(c.Theirs)+b.read(c.Path), "took ours")
				_, _, err := b.Resolve(id, "ours", false)
				note("%s take ours %s %v", b.h.name, c.Path, err)
			default:
				seen := map[string]bool{}
				out := ""
				for _, k := range tokRe.FindAllString(b.read(c.Path)+oursT+theirsT, -1) {
					if !seen[k] {
						seen[k] = true
						out += k + "\n"
					}
				}
				out += tok() + "\n"
				if fi, err := os.Lstat(b.disk(c.Path)); err == nil && fi.IsDir() {
					continue
				}
				if os.MkdirAll(filepath.Dir(b.disk(c.Path)), 0o755) != nil {
					continue
				}
				os.WriteFile(b.disk(c.Path), []byte(out), 0o644)
				_, _, err := b.Resolve(id, "", false)
				note("%s combine %s %v", b.h.name, c.Path, err)
			}
		}
	}
	record := func(b *box) {
		for _, p := range b.list(false) {
			if !held(b, p) {
				for _, k := range tokRe.FindAllString(b.read(p), -1) {
					synced[k] = true
				}
			}
		}
	}
	doSync := func(b *box) {
		record(b)
		r := b.try()
		if r.State != "ok" {
			if r.Text != "" && strings.Contains(r.Text, "disappeared at once") {
				b.Resume(true, false)
				r = b.try()
			}
			if r.State != "ok" {
				r = b.try()
			}
			if r.State != "ok" {
				note("STUCK")
				t.Fatalf("%s stuck: %s %s", b.h.name, r.State, r.Text)
			}
		}
		note("%s sync pulled %d conf %d", b.h.name, r.Pulled, r.Conflicts)
	}
	for r := 0; r < rounds; r++ {
		for k := 0; k < 1+rnd.Intn(5); k++ {
			b := bs[rnd.Intn(3)]
			fl, dl := b.list(false), b.list(true)
			switch op := rnd.Intn(12); {
			case op < 5 && len(fl) > 0: // insert a line
				p := fl[rnd.Intn(len(fl))]
				if held(b, p) && !b.h.unsaved[p] {
					continue
				}
				if b.h.unsaved[p] {
					continue
				}
				ls := strings.SplitAfter(b.read(p), "\n")
				i := rnd.Intn(len(ls))
				ls = append(ls[:i], append([]string{tok() + "\n"}, ls[i:]...)...)
				b.write(p, strings.Join(ls, ""))
				note("%s edit %s +tok%05d", b.h.name, p, n)
			case op < 7: // new file
				p := names[rnd.Intn(len(names))]
				if held(b, p) || exists(b.disk(p)) {
					continue
				}
				if os.MkdirAll(filepath.Dir(b.disk(p)), 0o755) != nil {
					continue
				}
				b.write(p, body())
				note("%s new %s tok%05d-8", b.h.name, p, n-7)
			case op == 7 && len(fl) > 0:
				p := fl[rnd.Intn(len(fl))]
				if held(b, p) {
					continue
				}
				lose(b.read(p), "deleted")
				b.rm(p)
				note("%s rm %s", b.h.name, p)
			case op == 8 && len(fl) > 0: // move a file
				p, q := fl[rnd.Intn(len(fl))], names[rnd.Intn(len(names))]
				if held(b, p) || held(b, q) || exists(b.disk(q)) || os.MkdirAll(filepath.Dir(b.disk(q)), 0o755) != nil {
					continue
				}
				if os.Rename(b.disk(p), b.disk(q)) == nil {
					note("%s mv %s %s", b.h.name, p, q)
				}
			case op == 9 && len(dl) > 0: // move a folder
				p, q := dl[rnd.Intn(len(dl))], []string{"m1", "m2", "a", "b", "m1/n"}[rnd.Intn(5)]
				if held(b, p) || held(b, q) || exists(b.disk(q)) || strings.HasPrefix(q, p+"/") {
					continue
				}
				os.MkdirAll(filepath.Dir(b.disk(q)), 0o755)
				if os.Rename(b.disk(p), b.disk(q)) == nil {
					note("%s mvdir %s %s", b.h.name, p, q)
				}
			case op == 10 && len(dl) > 0 && rnd.Intn(3) == 0:
				p := dl[rnd.Intn(len(dl))]
				if held(b, p) {
					continue
				}
				for _, f := range fl {
					if strings.HasPrefix(f, p+"/") {
						lose(b.read(f), "folder deleted")
					}
				}
				b.rm(p)
				note("%s rmdir %s", b.h.name, p)
			case op == 11 && len(fl) > 0: // editor
				if len(b.h.unsaved) > 0 {
					b.h.unsaved = map[string]bool{}
					note("%s saved all", b.h.name)
				} else {
					p := fl[rnd.Intn(len(fl))]
					b.h.unsaved[p] = true
					note("%s unsaved %s", b.h.name, p)
				}
			}
		}
		for _, i := range rnd.Perm(3) {
			b := bs[i]
			if rnd.Intn(4) == 0 {
				continue
			}
			doSync(b)
			resolveAll(b, 40)
			if rnd.Intn(8) == 0 {
				e, err := b.reopen()
				if err != nil {
					t.Fatal(err)
				}
				b.Engine = e
			}
		}
	}
	for i := 0; i < 8; i++ {
		for _, b := range bs {
			b.h.unsaved = map[string]bool{}
			doSync(b)
			resolveAll(b, 100)
			doSync(b)
		}
	}
	for _, b := range bs {
		doSync(b)
	}
	for _, b := range bs {
		doSync(b)
	}
	want := bs[0].files()
	for _, b := range bs[1:] {
		if g := b.files(); g != want {
			t.Errorf("%s differs from ann:\n--- ann\n%s\n--- %s\n%s\nconfl %v", b.h.name, want, b.h.name, g, b.Snapshot().Held)
		}
	}
	for k := range synced {
		if may[k] == "" && !strings.Contains(want, k) {
			out, _ := bs[0].R.Run("log", "--all", "--format=%h %s", "-m", "-S"+k)
			t.Errorf("%s vanished although nobody deleted it. In: %s", k, out)
		}
	}
	all, _ := bs[0].R.Run("log", "--all", "-m", "-p", "--format=")
	for k := range synced {
		if !strings.Contains(all, k) {
			t.Errorf("%s (%s) is not even in the history", k, may[k])
		}
	}
}

func (b *box) readTree(s side) string {
	if s.ID == "" {
		return ""
	}
	x, _ := b.R.Blob(s.ID)
	return string(x)
}
func (b *box) headAny(p string) string {
	s := b.head(p)
	if s == "<none>" {
		return ""
	}
	return s
}
