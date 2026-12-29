package app

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// published plays the download page. change may answer a request itself.
func published(t *testing.T, tag, body string, change func(w http.ResponseWriter, r *http.Request) bool) *httptest.Server {
	name := "jam-" + runtime.GOOS + "-" + runtime.GOARCH
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case change != nil && change(w, r):
		case r.URL.Path == "/latest":
			http.Redirect(w, r, "/tag/"+tag, http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS"):
			fmt.Fprintf(w, "%x  %s\n", sha256.Sum256([]byte(body)), name)
		case strings.HasSuffix(r.URL.Path, "/"+name):
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// These run one after the other: they change what the tests' own program is.
func TestUpgradeTrustsNothing(t *testing.T) {
	old, v, self := site, Version, program
	defer func() { site, Version, program = old, v, self }()
	Version = "0.9.9"
	dir := t.TempDir()
	me := filepath.Join(dir, "jam")
	program = func() (string, error) { return me, nil }
	good := "#!/bin/sh\necho jam 0.10.0\n"
	evil := published(t, "v0.10.0", good, nil)
	is := func(r *http.Request, end string) bool { return strings.HasSuffix(r.URL.Path, end) }
	exe := "-" + runtime.GOARCH
	for name, c := range map[string]struct {
		tag, body string
		change    func(w http.ResponseWriter, r *http.Request) bool
	}{
		"another version inside": {"v0.10.0", "#!/bin/sh\necho jam 0.10.01\n", nil},
		"an older one inside":    {"v0.10.0", "#!/bin/sh\necho jam 0.8.0 '(not 0.10.0)'\n", nil},
		"a page instead":         {"v0.10.0", "<html>0.10.0</html>", nil},
		"cut off": {"v0.10.0", good, func(w http.ResponseWriter, r *http.Request) bool {
			if is(r, exe) {
				w.Header().Set("Content-Length", "9999")
				_, _ = w.Write([]byte(good))
			}
			return is(r, exe)
		}},
		"login page of a hotel": {"v0.10.0", good, func(w http.ResponseWriter, r *http.Request) bool {
			if is(r, "/latest") {
				http.Redirect(w, r, "http://hotel.example/login/v9", http.StatusFound)
			}
			return is(r, "/latest")
		}},
		"another host": {"v0.10.0", good, func(w http.ResponseWriter, r *http.Request) bool {
			if is(r, exe) {
				http.Redirect(w, r, strings.Replace(evil.URL, "127.0.0.1", "localhost", 1)+r.URL.Path, http.StatusFound)
			}
			return is(r, exe)
		}},
		"round and round": {"v0.10.0", good, func(w http.ResponseWriter, r *http.Request) bool {
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
			return true
		}},
		"strange tag": {"v0.10.0%0aX", good, nil},
	} {
		if err := os.WriteFile(me, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
		site = published(t, c.tag, c.body, c.change).URL
		if s, err := upgrade(false); err == nil {
			t.Errorf("%s: %s", name, s)
		}
		if b, _ := os.ReadFile(me); string(b) != "old" {
			t.Errorf("%s: the program was replaced", name)
		}
		if l, _ := os.ReadDir(dir); len(l) != 1 {
			t.Errorf("%s: left behind %v", name, l)
		}
	}

	// An older version is never offered, and two at once do not disturb each other.
	site = published(t, "v0.9.8", good, nil).URL
	if s, err := upgrade(false); err != nil || !strings.Contains(s, "newest") {
		t.Error(s, err)
	}
	site = published(t, "v0.10.0", good, nil).URL
	stale := filepath.Join(dir, ".jam.new.123") // from an upgrade that was killed
	_ = os.WriteFile(stale, nil, 0o600)
	_ = os.Chtimes(stale, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour))
	link := filepath.Join(t.TempDir(), "jam")
	_ = os.Symlink(me, link)
	program = func() (string, error) { return link, nil }
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := upgrade(false); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if b, _ := os.ReadFile(me); string(b) != good {
		t.Errorf("%q", b)
	}
	if fi, err := os.Stat(me); err != nil || fi.Mode().Perm() != 0o755 {
		t.Error(fi.Mode(), err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced")
	}
	if l, _ := os.ReadDir(dir); len(l) != 1 {
		t.Errorf("left behind %v", l)
	}
}

func TestUpgradeHosts(t *testing.T) {
	from, _ := http.NewRequest("GET", "https://github.com/a/jam/releases/download/v1/x", nil)
	for u, ok := range map[string]bool{
		"https://github.com/b/jam/x":                       true,
		"https://release-assets.githubusercontent.com/x?y": true,
		"https://objects.githubusercontent.com/x":          true,
		"http://github.com/a/jam":                          false,
		"https://github.com.evil.example/x":                false,
		"https://evilgithubusercontent.com/x":              false,
		"https://evil.example/githubusercontent.com":       false,
		"https://github.com@evil.example/x":                false,
	} {
		to, _ := http.NewRequest("GET", u, nil)
		if err := sameSource(to, []*http.Request{from}); (err == nil) != ok {
			t.Error(u, err)
		}
	}
}

func TestUpgradeWithoutPermission(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may write everywhere")
	}
	old, v, self := site, Version, program
	defer func() { site, Version, program = old, v, self }()
	Version = "0.9.9"
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "jam"), []byte("old"), 0o755)
	_ = os.Chmod(dir, 0o555)
	defer os.Chmod(dir, 0o755)
	program = func() (string, error) { return filepath.Join(dir, "jam"), nil }
	site = published(t, "v0.10.0", "#!/bin/sh\necho jam 0.10.0\n", nil).URL
	if _, err := upgrade(false); err == nil || !strings.Contains(err.Error(), "cannot be changed by you") {
		t.Fatal(err)
	}
}

// Two versions on one computer: the older one must not put the background
// process back to its own version.
func TestOldProgramDoesNotTurnBack(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.git("init", "-q")
	d := t.TempDir()
	for _, v := range []string{"0.8.0", "0.9.0"} {
		if b, err := exec.Command("go", "build", "-ldflags", "-X jam/internal/app.Version="+v, "-o", filepath.Join(d, v), "../../cmd/jam").CombinedOutput(); err != nil {
			t.Fatal(string(b))
		}
	}
	for _, x := range []struct{ prog, want string }{{"0.8.0", "0.8.0"}, {"0.9.0", "0.9.0"}, {"0.8.0", "0.9.0"}} {
		c := exec.Command(filepath.Join(d, x.prog), "start")
		c.Dir, c.Env = a.dir, a.env()
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatal(string(b))
		}
		if r, _ := loadRunningAt(a.dir); r.Version != x.want {
			t.Fatalf("jam %s start: now %s runs, not %s", x.prog, r.Version, x.want)
		}
	}
}
