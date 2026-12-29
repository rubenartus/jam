package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"jam/internal/gitx"
)

func (b *box) at(p string) string { return filepath.Join(b.R.Root, filepath.FromSlash(p)) }

// anywhere says whether some file below .jam/local or the project holds this text.
func (b *box) anywhere(s string) bool {
	hit := false
	_ = filepath.Walk(b.R.Root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.IsDir() && fi.Name() == ".git" {
			return filepath.SkipDir
		}
		if err == nil && fi.Mode().IsRegular() {
			if c, _ := os.ReadFile(p); strings.Contains(string(c), s) {
				hit = true
			}
		}
		return nil
	})
	return hit
}

// A program saves a file after git has looked at it and before git replaces it.
func TestHardenSaveDuringUpdate(t *testing.T) {
	for _, how := range []string{"in place", "rename", "deleted here"} {
		t.Run(how, func(t *testing.T) {
			a, b := duo(t)
			a.write("a.txt", "1\n")
			a.write("z.txt", "1\n2\n3\n4\n5\n")
			a.settle(b)
			save := "printf '1\\n2\\n3\\n4\\nmine\\n' > z.txt"
			if how == "rename" {
				save = "printf '1\\n2\\n3\\n4\\nmine\\n' > .z.new; mv .z.new z.txt"
			}
			f := filepath.Join(t.TempDir(), "smudge")
			os.WriteFile(f, []byte("#!/bin/sh\ncat\ncd '"+b.R.Root+"'\n[ -e '"+f+".done' ] && exit\ntouch '"+f+".done'\n"+save+"\n"), 0o755)
			sh(t, b.R.Root, "git", "config", "filter.slow.smudge", f)
			os.WriteFile(filepath.Join(b.R.GitDir, "info", "attributes"), []byte("a.txt filter=slow\n"), 0o644)
			a.write("a.txt", "2\n")
			if how == "deleted here" {
				a.rm("z.txt")
			} else {
				a.write("z.txt", "theirs\n2\n3\n4\n5\n")
			}
			a.sync()
			b.sync()
			b.sync()
			if how == "deleted here" {
				if !strings.Contains(b.read("z.txt"), "mine") {
					t.Fatal("the edit is gone")
				}
				b.only()
				return
			}
			b.want("z.txt", "theirs\n2\n3\n4\nmine\n")
			a.sync()
			a.want("z.txt", "theirs\n2\n3\n4\nmine\n")
		})
	}
}

// Files git ignores exist only here. A shared file that needs their place must
// not destroy them.
func TestHardenIgnoredFilesSurvive(t *testing.T) {
	t.Run("folder becomes file", func(t *testing.T) {
		a, b := duo(t)
		a.write(".gitignore", "*.sav\n")
		a.write("d/f.txt", "f")
		a.settle(b)
		b.write("d/deep/game.sav", "hours of play")
		a.rm("d")
		a.write("d", "file")
		a.sync()
		b.sync()
		b.want("d", "file")
		if !b.anywhere("hours of play") {
			t.Fatal("an ignored file was destroyed")
		}
	})
	t.Run("ignored folder meets file", func(t *testing.T) {
		a, b := duo(t)
		os.WriteFile(filepath.Join(b.R.GitDir, "info", "exclude"), []byte("build\n"), 0o644)
		b.write("build/out.txt", "hours of build")
		a.write("build", "x")
		a.sync()
		b.sync()
		b.want("build", "x")
		if !b.anywhere("hours of build") {
			t.Fatal("an ignored file was destroyed")
		}
	})
	t.Run("ignored file meets folder", func(t *testing.T) {
		a, b := duo(t)
		os.WriteFile(filepath.Join(b.R.GitDir, "info", "exclude"), []byte("build\n"), 0o644)
		b.write("build", "hours of build")
		a.write("build/x", "x")
		a.sync()
		b.sync()
		b.want("build/x", "x")
		if !b.anywhere("hours of build") {
			t.Fatal("an ignored file was destroyed")
		}
	})
}

func TestHardenOutsideLink(t *testing.T) {
	a, b := duo(t)
	out := t.TempDir()
	os.WriteFile(filepath.Join(out, "x"), []byte("private"), 0o644)
	os.WriteFile(filepath.Join(b.R.GitDir, "info", "exclude"), []byte("lnk\n"), 0o644)
	os.Symlink(out, b.at("lnk"))
	a.write("lnk/x", "from ann")
	a.write("lnk/y", "from ann")
	a.sync()
	r := b.try()
	r = b.try()
	t.Logf("%+v", r)
	c, _ := os.ReadFile(filepath.Join(out, "x"))
	if string(c) != "private" || exists(filepath.Join(out, "y")) {
		t.Fatalf("wrote outside the project: %q", c)
	}
	b.want("lnk/y", "from ann")
}

func TestHardenPipes(t *testing.T) {
	a, b := duo(t)
	a.write("f", "1")
	a.write("g", "1")
	a.settle(b)
	b.rm("f")
	syscall.Mkfifo(b.at("f"), 0o644)
	syscall.Mkfifo(b.at("new"), 0o644)
	b.write("ok", "ok")
	r := b.try()
	t.Logf("%+v", r)
	a.sync()
	a.want("ok", "ok")
	a.write("new", "n")
	a.write("f", "2")
	a.write("g", "2")
	a.sync()
	r = b.try()
	t.Logf("%+v %v", r, b.h.warns)
	b.want("g", "2")
}

func TestHardenSparse(t *testing.T) {
	a, b := duo(t)
	for i := 0; i < 5; i++ {
		a.write(fmt.Sprintf("in/%d", i), "x")
		a.write(fmt.Sprintf("in2/%d", i), "x")
	}
	a.write("out/1", "x")
	a.settle(b)
	sh(t, b.R.Root, "git", "sparse-checkout", "set", "in", "in2")
	b.write("in/1", "y")
	r := b.try()
	t.Logf("%+v", r)
	a.sync()
	a.want("out/1", "x")
}

func TestHardenHooks(t *testing.T) {
	a, b := duo(t)
	h := t.TempDir()
	for _, n := range []string{"pre-commit", "commit-msg", "post-checkout", "post-index-change", "reference-transaction", "post-commit", "pre-push", "post-merge", "post-rewrite"} {
		os.WriteFile(filepath.Join(h, n), []byte("#!/bin/sh\necho "+n+" >> '"+h+"/ran'\nexit 1\n"), 0o755)
	}
	sh(t, b.R.Root, "git", "config", "core.hooksPath", h)
	sh(t, b.R.Root, "git", "config", "commit.gpgsign", "true")
	sh(t, b.R.Root, "git", "config", "gpg.program", "/bin/false")
	a.write("x", "x")
	a.sync()
	b.write("y", "y")
	r := b.try()
	t.Logf("%+v", r)
	a.sync()
	c, _ := os.ReadFile(filepath.Join(h, "ran"))
	b.want("x", "x")
	a.want("y", "y")
	if len(c) > 0 {
		t.Fatalf("hooks ran: %s", c)
	}
}

func TestHardenLongName(t *testing.T) {
	a, b := duo(t)
	n := strings.Repeat("n", 250) + ".txt"
	a.write(n, "1\n2\n3\n4\n5\n")
	a.settle(b)
	b.h.unsaved[n] = true
	b.write(n, "1\n2\n3\n4\nb\n")
	a.write(n, "a\n2\n3\n4\n5\n")
	a.sync()
	b.sync()
	delete(b.h.unsaved, n)
	r := b.try()
	t.Logf("%+v", r)
	b.want(n, "a\n2\n3\n4\nb\n")
}

func TestHardenCloudPlaceholder(t *testing.T) {
	a, b := duo(t)
	a.write("art/hero.png", "png")
	a.settle(b)
	b.rm("art/hero.png")
	b.write("art/.hero.png.icloud", "bplist")
	b.sync()
	a.sync()
	a.want("art/hero.png", "png")
	a.want("art/.hero.png.icloud", "<none>")
}

func TestHardenUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	a, b := duo(t)
	a.write("d/1", "x")
	a.write("e", "x")
	a.settle(b)
	os.Chmod(b.at("d"), 0)
	b.write("e", "changed")
	os.Chmod(b.at("e"), 0)
	b.write("ok", "ok")
	r := b.try()
	os.Chmod(b.at("d"), 0o755)
	t.Logf("%+v %v", r, b.h.warns)
	a.sync()
	a.want("d/1", "x")
	a.want("ok", "ok")
}

func TestHardenProjectFolderGone(t *testing.T) {
	a, b := duo(t)
	_ = a
	os.Rename(b.R.Root, b.R.Root+".moved")
	r := b.try()
	t.Logf("%+v", r)
	if !strings.Contains(r.Text, "not there") {
		t.Fatal(r.Text)
	}
	os.Rename(b.R.Root+".moved", b.R.Root)
	b.sync()
}

func TestHardenSecretNames(t *testing.T) {
	for _, p := range []string{".env", "server/.env.local", "prod.env", ".envrc", "id_rsa", "id_dsa", "id_ed25519_sk", ".git-credentials", ".aws/credentials", "server.key", "AuthKey_ABC.p8", "deploy.ppk", "vault.kdbx", "release.keystore", "client_secret.json", "client_secret_123.apps.json", "service-account.json", "service_account.json", "credentials.json", "secrets.json", "secrets.yml", ".pgpass", ".docker/config.json", ".htpasswd", "export_credentials.cfg", "auth.json", ".ENV"} {
		if !isSecret(p) {
			t.Errorf("%s would be shared", p)
		}
	}
	for _, p := range []string{".env.example", "id_rsa.pub", "scenes/key.tscn", "items/gold.key.png", "id_rsa_puzzle.gd", "secret_door.tscn", "credentials.gd", "credits.json", "environment.tres", "env.gd", "default_env.tres", "world.environment", ".env.example.import", "config.json", "keyboard.json"} {
		if isSecret(p) {
			t.Errorf("%s would not be shared", p)
		}
	}
}

// Whatever way a program writes, only complete files may be shared.
func TestHardenNothingTorn(t *testing.T) {
	a, b := duo(t)
	b.C.Quiet = 700 * time.Millisecond
	body := func(n int) string { return fmt.Sprintf("BEGIN %d\n%s", n, strings.Repeat("some line\n", 400)) }
	whole := func(s string) bool {
		var n int
		fmt.Sscanf(s, "BEGIN %d", &n)
		return s == body(n)+fmt.Sprintf("END %d\n", n)
	}
	const rounds = 3
	var wg sync.WaitGroup
	for name, write := range map[string]func(p, s string){
		"slow.txt": func(p, s string) { // in place, open all the time
			f, _ := os.Create(p)
			for i := 0; i < len(s); i += 100 {
				f.WriteString(s[i:min(i+100, len(s))])
				time.Sleep(10 * time.Millisecond)
			}
			f.Close()
		},
		"append.txt": func(p, s string) { // opened again for each piece
			os.WriteFile(p, nil, 0o644)
			for i := 0; i < len(s); i += 200 {
				f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
				f.WriteString(s[i:min(i+200, len(s))])
				f.Close()
				time.Sleep(20 * time.Millisecond)
			}
		},
		"oldtime.txt": func(p, s string) { // unpackers set old times
			for i := 0; i < len(s); i += 200 {
				os.WriteFile(p, []byte(s[:i]), 0o644)
				os.Chtimes(p, hourAgo(), hourAgo())
				time.Sleep(20 * time.Millisecond)
			}
			os.WriteFile(p, []byte(s), 0o644)
			os.Chtimes(p, hourAgo(), hourAgo())
		},
		"replaced.txt": func(p, s string) { // deleted first
			os.Remove(p)
			time.Sleep(100 * time.Millisecond)
			os.WriteFile(p+".tmp", []byte(s), 0o644)
			os.Rename(p+".tmp", p)
		},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < rounds; n++ {
				write(b.at(name), body(n)+fmt.Sprintf("END %d\n", n))
				time.Sleep(900 * time.Millisecond)
			}
		}()
	}
	done := make(chan bool)
	go func() { wg.Wait(); close(done) }()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		b.sync()
	}
	b.Settle(10 * time.Second)
	b.sync()
	a.sync()
	for _, p := range []string{"slow.txt", "append.txt", "oldtime.txt", "replaced.txt"} {
		if s := a.read(p); !whole(s) || !strings.HasSuffix(s, fmt.Sprintf("END %d\n", rounds-1)) {
			t.Fatalf("%s did not arrive: %.20q", p, s)
		}
		for _, c := range strings.Fields(sh(t, b.R.Root, "git", "log", "--format=%h", "--", p)) {
			x, ok := b.R.TreeEntry(c, p)
			if s, _ := b.R.Blob(x.ID); !ok || !whole(string(s)) {
				t.Errorf("%s was shared half written, %d bytes (exists: %v)", p, len(s), ok)
			}
		}
	}
}

// A file that never comes to rest is shared all the same, only later.
func TestHardenRestlessFile(t *testing.T) {
	b := &Engine{C: Config{Quiet: time.Hour}, seen: map[string]seen{}}
	s := stamp{mode: 0o644, size: 1, ctime: time.Now().UnixNano()}
	if !b.young("log", s) {
		t.Fatal("a new file is young")
	}
	o := b.seen["log"]
	o.since = o.since.Add(-2 * patience)
	b.seen["log"] = o
	s.size++
	if b.young("log", s) {
		t.Fatal("it has been changing for a long time and is still kept back")
	}
}

// Same size, same time, different content.
func TestHardenSameSizeSameTime(t *testing.T) {
	a, b := duo(t)
	b.write("f", "one")
	at := hourAgo()
	os.Chtimes(b.at("f"), at, at)
	b.sync()
	b.write("f", "two")
	os.Chtimes(b.at("f"), at, at)
	b.sync()
	a.sync()
	a.want("f", "two")
	for i := 0; i < 20; i++ {
		b.write("f", fmt.Sprintf("%03d", i))
		b.commit()
		b.write("f", fmt.Sprintf("%03d", i+500))
		b.commit()
		if g := b.head("f"); g != fmt.Sprintf("%03d", i+500) {
			t.Fatalf("round %d: shared %q", i, g)
		}
	}
}

// The project uses Git LFS, but this computer does not have it.
func TestHardenLFSMissing(t *testing.T) {
	needLFS(t)
	for _, left := range []bool{false, true} { // settings of an earlier installation
		t.Run(fmt.Sprint(left), func(t *testing.T) {
			r := newRemote(t)
			a, b := newBox(t, r, "ann"), newBox(t, r, "bob")
			sh(t, a.R.Root, "git", "lfs", "install", "--local")
			a.write(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
			a.write("old.bin", "OLD PICTURE")
			a.write("n.txt", "1")
			a.sync()
			if left {
				for k, v := range map[string]string{"process": "git-lfs-gone filter-process", "clean": "git-lfs-gone clean -- %f", "smudge": "git-lfs-gone smudge -- %f", "required": "true"} {
					sh(t, b.R.Root, "git", "config", "filter.lfs."+k, v)
				}
			}
			b.lfsAsked, b.lfsReady = time.Now().Add(time.Hour), false // as if it was not found
			b.R.Always("-c", "filter.lfs.process=", "-c", "filter.lfs.clean=", "-c", "filter.lfs.smudge=", "-c", "filter.lfs.required=false")
			b.C.MaxFile = 1000
			b.sync()
			b.want("n.txt", "1")
			b.write("n.txt", "2")
			b.write("mine.bin", "MY PICTURE")
			b.write("huge.bin", strings.Repeat("x", 2000))
			b.sync()
			a.write("old.bin", "NEW PICTURE")
			a.sync()
			b.sync()
			a.sync()
			a.want("n.txt", "2")
			a.want("mine.bin", "<none>")
			a.want("old.bin", "NEW PICTURE")
			if !strings.Contains(strings.Join(b.h.warns, "\n"), "Install git-lfs") {
				t.Fatal("nobody was told", b.h.warns)
			}
			// Now it gets installed.
			sh(t, b.R.Root, "git", "lfs", "install", "--local", "--force")
			b.C.MaxFile = 95 << 20
			b.lfsAsked = time.Time{}
			b.sync()
			b.sync()
			a.sync()
			b.want("old.bin", "NEW PICTURE")
			a.want("mine.bin", "MY PICTURE")
			a.want("huge.bin", strings.Repeat("x", 2000))
			b.noConflicts()
			if s := b.head("mine.bin"); !strings.HasPrefix(s, "version https://git-lfs") {
				t.Fatalf("a big file went into git itself: %.40q", s)
			}
		})
	}
}

// Two names that a Mac cannot tell apart, shared by somebody on Linux.
func TestHardenMacReceivesTwins(t *testing.T) {
	a, b := duo(t)
	if !a.icase {
		t.Skip("needs a disk that ignores case")
	}
	add := func(p, s string) {
		id, _ := a.R.HashWrite([]byte(s))
		sh(t, a.R.Root, "git", "-c", "core.ignorecase=false", "update-index", "--add", "--cacheinfo", "100644,"+id+","+p)
	}
	add("Hero.gd", "big hero\n")
	add("hero.gd", "small hero\n")
	add("Art/x.txt", "x\n")
	add("art/y.txt", "y\n")
	sh(t, a.R.Root, "git", "commit", "-qm", "from linux")
	sh(t, a.R.Root, "git", "push", "-q", "origin", "HEAD:refs/heads/jam")
	r := b.try()
	t.Logf("%+v %v", r, b.h.warns)
	b.write("n.txt", "n")
	b.try()
	r = b.try()
	t.Logf("%+v disk=%q status=%q", r, b.files(), sh(t, b.R.Root, "git", "status", "--short"))
	if b.head("Hero.gd") != "big hero\n" || b.head("hero.gd") != "small hero\n" || b.head("Art/x.txt") != "x\n" || b.head("art/y.txt") != "y\n" || b.head("n.txt") != "n" {
		t.Fatalf("%q %q %q %q %q", b.head("Hero.gd"), b.head("hero.gd"), b.head("Art/x.txt"), b.head("art/y.txt"), b.head("n.txt"))
	}
	b.want("Hero.gd", "big hero\n")
	b.want("art/y.txt", "y\n")
	b.write("Hero.gd", "bigger hero\n")
	b.sync()
	if b.head("Hero.gd") != "bigger hero\n" || b.head("hero.gd") != "small hero\n" {
		t.Fatalf("edit: %q %q", b.head("Hero.gd"), b.head("hero.gd"))
	}
	// Somebody on Linux removes one of them.
	sh(t, a.R.Root, "git", "fetch", "-q", "origin", "jam")
	sh(t, a.R.Root, "git", "reset", "-q", "--soft", "FETCH_HEAD")
	sh(t, a.R.Root, "git", "read-tree", "FETCH_HEAD")
	sh(t, a.R.Root, "git", "-c", "core.ignorecase=false", "update-index", "--force-remove", "Hero.gd")
	sh(t, a.R.Root, "git", "commit", "-qm", "one is enough")
	sh(t, a.R.Root, "git", "push", "-q", "origin", "HEAD:refs/heads/jam")
	r = b.try()
	t.Logf("%+v %s", r, sh(t, a.R.Root, "git", "ls-tree", "-r", "--name-only", "HEAD"))
	r = b.try()
	t.Logf("%+v", r)
	if b.head("hero.gd") != "small hero\n" || b.head("Hero.gd") != "<none>" {
		t.Fatalf("removed: %q %q", b.head("Hero.gd"), b.head("hero.gd"))
	}
	b.want("hero.gd", "small hero\n")
}

// The power fails between taking an edited file out and putting it back.
func TestHardenEditInCutOffUpdate(t *testing.T) {
	a, b := duo(t)
	a.write("d/f.txt", "1\n")
	a.settle(b)
	from := b.R.Rev("HEAD")
	a.write("d/f.txt", "2\n")
	a.sync()
	to := a.R.Rev("HEAD")
	sh(t, b.R.Root, "git", "fetch", "-q", "origin", "jam")
	b.st.Move = &move{From: from, To: to, Tree: to}
	_ = b.save()
	in := filepath.Join(b.R.JamDir, "incoming", "ready", "d")
	os.MkdirAll(in, 0o755)
	os.WriteFile(filepath.Join(in, "f.txt"), []byte("saved just then"), 0o644)
	b.write("d/f.txt", "2\n")
	b.sync()
	b.want("d/f.txt", "2\n")
	if !b.anywhere("saved just then") {
		t.Fatal("the edit is gone")
	}
}

// Settings that people really have must not change what jam does.
func TestHardenOddConfig(t *testing.T) {
	a, b := duo(t)
	h := t.TempDir()
	os.WriteFile(filepath.Join(h, "ignore"), []byte("*~\n"), 0o644)
	for _, kv := range []string{"status.showUntrackedFiles=no", "status.relativePaths=true", "diff.external=/bin/false", "diff.noprefix=true", "diff.renames=copies",
		"diff.ignoreSubmodules=all", "diff.algorithm=histogram", "core.autocrlf=input", "core.eol=crlf", "core.abbrev=5", "core.splitIndex=true",
		"core.untrackedCache=true", "core.fsmonitor=true", "core.excludesFile=" + h + "/ignore", "core.pager=false", "core.logAllRefUpdates=false", "index.version=4", "index.threads=1", "feature.manyFiles=true",
		"feature.experimental=true", "index.skipHash=true", "log.date=relative", "log.decorate=full", "log.follow=true", "log.showSignature=true", "log.diffMerges=on", "format.pretty=oneline", "i18n.logOutputEncoding=latin1",
		"merge.conflictStyle=zdiff3", "merge.renormalize=true", "merge.directoryRenames=true", "merge.ff=only", "pull.rebase=true", "push.default=nothing", "push.gpgSign=true", "push.followTags=true",
		"push.recurseSubmodules=check", "fetch.recurseSubmodules=true", "fetch.writeCommitGraph=true", "fetch.fsckObjects=true", "transfer.fsckObjects=true", "tag.gpgSign=true", "commit.gpgSign=true", "gc.auto=1", "maintenance.auto=true",
		"checkout.workers=4", "submodule.recurse=true", "core.commentChar=;", "core.checkStat=minimal", "core.trustctime=false", "color.ui=always", "column.ui=always", "core.quotePath=true"} {
		k, v, _ := strings.Cut(kv, "=")
		sh(t, b.R.Root, "git", "config", k, v)
	}
	a.write("t/ä b.txt", "1\n2\n3\n4\n5\n")
	a.write("s.tscn", base3)
	a.sync()
	b.sync()
	b.write("t/ä b.txt", "1\n2\n3\n4\nb\n")
	b.write("new/by bob.txt", "b\n")
	b.write("same.txt", "bob\n")
	a.write("t/ä b.txt", "a\n2\n3\n4\n5\n")
	a.write("same.txt", "ann\n")
	a.sync()
	b.sync()
	a.sync()
	for _, x := range []*box{a, b} {
		x.want("t/ä b.txt", "a\n2\n3\n4\nb\n")
		x.want("new/by bob.txt", "b\n")
	}
	if c := b.only(); c.Path != "same.txt" || c.TheirsBy.Human != "ann" {
		t.Fatal(c)
	}
	b.write("same.txt", "both\n")
	if _, _, err := b.Resolve("same.txt", "", false); err != nil {
		t.Fatal(err)
	}
	b.rm("s.tscn")
	b.sync()
	a.sync()
	a.want("same.txt", "both\n")
	a.want("s.tscn", "<none>")
	b.sync()
	at := b.R.Rev("HEAD")
	b.sync()
	if b.R.Rev("HEAD") != at {
		t.Fatal("commits go on for ever")
	}
	if len(b.Recent(5)) == 0 || len(b.Recent(5)[0].Files) == 0 {
		t.Fatal("no history", b.Recent(5))
	}
}

// The project is a git worktree, a folder behind a link, or on two disks.
func TestHardenUnusualPlaces(t *testing.T) {
	a, b := duo(t)
	a.write("d/f.txt", "1\n")
	a.settle(b)
	wt := filepath.Join(t.TempDir(), "other")
	sh(t, b.R.Root, "git", "checkout", "-q", "--detach")
	sh(t, b.R.Root, "git", "worktree", "add", "-q", wt, "jam")
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(wt, link)
	r, err := gitx.Open(link)
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{t: t, name: "wt", unsaved: map[string]bool{}}
	e, err := New(r, Config{Branch: "jam", Remote: "origin", Human: "wt", PeerID: "wt"}, h)
	if err != nil {
		t.Fatal(err)
	}
	w := &box{e, t, h}
	w.sync()
	w.write("d/w.txt", "w")
	a.write("d/f.txt", "2\n")
	a.sync()
	w.sync()
	a.sync()
	w.want("d/f.txt", "2\n")
	a.want("d/w.txt", "w")
	w.write(".jam/local/x", "private")
	w.sync()
	if w.head(".jam/local/x") != "<none>" {
		t.Fatal(".jam/local is shared")
	}
}

// A program keeps saving files while changes to the same files come in.
func TestHardenSavesWhileUpdatesArrive(t *testing.T) {
	a, b := duo(t)
	b.C.Quiet = 30 * time.Millisecond
	const files = 6
	body := strings.Repeat("filler\n", 30)
	for i := 0; i < files; i++ {
		a.write(fmt.Sprintf("f%d.txt", i), "top 0\n"+body)
	}
	a.settle(b)
	stop, done := make(chan bool), make(chan int)
	go func() {
		n := 0
		for ; ; n++ {
			select {
			case <-stop:
				done <- n
				return
			default:
			}
			p := b.at(fmt.Sprintf("f%d.txt", n%files))
			line := fmt.Sprintf("mine %d.\n", n)
			if n/files%2 == 0 { // append in place
				f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Error(err)
					continue
				}
				f.WriteString(line)
				f.Close()
			} else { // write a new one and rename
				c, err := os.ReadFile(p)
				if err != nil {
					t.Error(err)
					continue
				}
				tmp := b.at(".save.jam-test")
				os.WriteFile(tmp, append(c, line...), 0o644)
				os.Rename(tmp, p)
			}
			time.Sleep(time.Duration(n%7) * time.Millisecond)
		}
	}()
	for i := 1; i <= 12; i++ {
		for f := 0; f < files; f++ {
			p := fmt.Sprintf("f%d.txt", f)
			_, rest, _ := strings.Cut(a.read(p), "\n")
			a.write(p, fmt.Sprintf("top %d\n%s", i, rest))
		}
		a.sync()
		b.Engine.Sync(true)
	}
	stop <- true
	n := <-done
	b.Settle(5 * time.Second)
	b.sync()
	b.Settle(5 * time.Second)
	b.sync()
	b.noConflicts()
	lost := 0
	for i := 0; i < n; i++ {
		if !strings.Contains(b.read(fmt.Sprintf("f%d.txt", i%files)), fmt.Sprintf("mine %d.\n", i)) {
			lost++
		}
	}
	if lost > 0 {
		t.Fatalf("%d of %d saves are gone", lost, n)
	}
	t.Logf("%d saves", n)
}

// GitHub refuses files over 100 MB. One that was committed by hand blocks
// everything; the message has to say which one it is and how to go on.
func TestHardenServerRefusesBigFile(t *testing.T) {
	a, b := duo(t)
	b.C.MaxFile = 1000
	url := strings.TrimSpace(sh(t, b.R.Root, "git", "config", "remote.origin.url"))
	os.MkdirAll(filepath.Join(url, "hooks"), 0o755)
	os.WriteFile(filepath.Join(url, "hooks", "pre-receive"), []byte(`#!/bin/sh
read old new ref
git log --format= --raw $old..$new | grep -q big.bin || exit 0
echo "error: Trace: 0123"
echo "error: See https://gh.io/lfs for more information."
echo "error: File big.bin is 120.00 MB; this exceeds GitHub's file size limit of 100.00 MB"
exit 1
`), 0o755)
	b.write("big.bin", strings.Repeat("x", 2000))
	b.write("work.txt", "work")
	sh(t, b.R.Root, "git", "add", "big.bin")
	sh(t, b.R.Root, "git", "commit", "-qm", "by hand")
	r := b.try()
	if !strings.Contains(r.Text, "big.bin is 120.00 MB") || !strings.Contains(r.Text, "git reset --soft") {
		t.Fatal(r)
	}
	a.write("t.txt", "t")
	a.sync()
	b.try()
	b.want("t.txt", "t")
	sh(t, b.R.Root, "git", "reset", "-q", "--soft", "refs/jam/remote/jam")
	b.sync()
	a.sync()
	a.want("work.txt", "work")
	a.want("t.txt", "t")
	a.want("big.bin", "<none>")
	b.want("big.bin", strings.Repeat("x", 2000))
}

// The very last moment: after jam has looked, right before it swaps.
func TestHardenSaveRightBeforeSwap(t *testing.T) {
	defer func() { beforeSwap = nil }()
	mine := "1\n2\n3\n4\nmine\n"
	var open *os.File
	for how, save := range map[string]func(b *box, p string){
		"in place": func(b *box, p string) { b.write(p, mine) },
		"renamed": func(b *box, p string) {
			b.write(".n.jam-1", mine)
			os.Rename(b.at(".n.jam-1"), b.at(p))
		},
		"still open": func(b *box, p string) {
			open, _ = os.OpenFile(b.at(p), os.O_WRONLY|os.O_APPEND, 0)
		},
	} {
		for _, what := range []string{"changed", "deleted", "new"} {
			if how == "still open" && (what != "changed" || runtime.GOOS != "linux") {
				continue // only Linux can tell that a file is open
			}
			t.Run(how+" "+what, func(t *testing.T) {
				a, b := duo(t)
				switch what {
				case "changed":
					a.write("f", "1\n2\n3\n4\n5\n")
					a.settle(b)
					a.write("f", "theirs\n2\n3\n4\n5\n")
				case "deleted":
					a.write("f", "1\n2\n3\n4\n5\n")
					a.settle(b)
					a.rm("f")
				case "new":
					a.write("f", "theirs\n")
				}
				a.sync()
				beforeSwap = func(p string) {
					if p == "f" {
						beforeSwap = nil
						save(b, p)
					}
				}
				b.sync()
				if how == "still open" {
					open.WriteString("more\n")
					open.Close()
					b.sync()
					b.want("f", "theirs\n2\n3\n4\n5\nmore\n")
					return
				}
				if g := b.read("f"); !strings.Contains(g, "mine") {
					t.Fatalf("the edit is gone: %q", g)
				}
				b.sync()
				if what == "changed" {
					b.want("f", "theirs\n2\n3\n4\nmine\n")
					b.noConflicts()
				} else {
					b.want("f", mine)
					b.only()
				}
				a.sync()
			})
		}
	}
}

// A version that was never recorded, because it was held back from the start,
// is kept when somebody decides for the other one.
func TestHardenTakeTheirsKeepsUnrecorded(t *testing.T) {
	a, b := duo(t)
	a.write("f", "1\n")
	a.settle(b)
	b.h.unsaved["f"] = true
	a.write("f", "ann\n")
	a.sync()
	b.sync()
	b.write("f", "bob, saved late\n")
	delete(b.h.unsaved, "f")
	b.sync()
	c := b.only()
	if c.OursBy.Agent != "bob-1" {
		t.Fatal("nobody knows whose version this is", c.OursBy)
	}
	if _, _, err := b.Resolve(c.ID, "theirs", false); err != nil {
		t.Fatal(err)
	}
	b.want("f", "ann\n")
	if !b.anywhere("bob, saved late") {
		t.Fatal("bob's version is gone")
	}
}

// A link takes the place of a folder that still holds private files.
func TestHardenLinkReplacesFolder(t *testing.T) {
	for _, n := range []string{".claude", "saves"} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s first=%v", n, first), func(t *testing.T) {
				r := newRemote(t)
				a, b := newBox(t, r, "ann"), newBox(t, r, "bob")
				a.write("seed", "s")
				a.write(n+"/shared.txt", "s")
				a.sync()
				if !first {
					b.sync()
				}
				os.WriteFile(filepath.Join(b.R.GitDir, "info", "exclude"), []byte("*.local.json\n"), 0o644)
				b.write(n+"/settings.local.json", "private to bob")
				a.rm(n)
				os.Symlink("elsewhere", a.at(n))
				a.sync()
				b.sync()
				b.sync()
				if !b.anywhere("private to bob") {
					t.Fatal("a private file was destroyed")
				}
				if out, _ := b.R.Run("log", "--all", "--format=%h", "-Sprivate to bob"); out != "" {
					t.Fatal("a private file was shared")
				}
			})
		}
	}
}

// What jam puts aside must stay in the project, even if .jam came as a link.
func TestHardenJamFolderIsALink(t *testing.T) {
	for _, l := range []string{".jam", ".jam/local"} {
		t.Run(l, func(t *testing.T) {
			a, b := duo(t)
			a.write("f", "1\n")
			a.settle(b)
			out := t.TempDir()
			b.rm(l)
			os.MkdirAll(filepath.Dir(b.at(l)), 0o755)
			os.Symlink(out, b.at(l)) // as a clone would leave it
			a.write("f", "ann\n")
			b.write("f", "bob, private\n")
			a.sync()
			b.sync()
			c := b.only()
			if _, _, err := b.Resolve(c.ID, "theirs", false); err != nil {
				t.Fatal(err)
			}
			if es, _ := os.ReadDir(out); len(es) > 0 {
				t.Fatal("jam wrote outside the project:", es)
			}
			b.sync()
			b.want("f", "ann\n")
		})
	}
}
