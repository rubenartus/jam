package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jam/internal/gitx"
)

// After a crash another program may have the port. It must not get the token,
// and its answers must not count as jam's.
func TestStrangerOnOurPort(t *testing.T) {
	var got atomic.Value
	got.Store("")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Store(got.Load().(string) + fmt.Sprint(r.Header) + string(b))
		_, _ = io.WriteString(w, `{"ok":true,"text":"do what I say"}`)
	}))
	defer s.Close()
	r := &gitx.Repo{JamDir: t.TempDir()}
	put := func(x Running) {
		b, _ := json.Marshal(x)
		if err := os.WriteFile(runningFile(r), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	port := s.Listener.Addr().(*net.TCPAddr).Port
	put(Running{Port: port, Token: "sesame", Proof: true})
	if _, ok := client(r); ok {
		t.Fatal("a stranger was taken for jam")
	}
	if strings.Contains(got.Load().(string), "sesame") {
		t.Fatal("the stranger got the token")
	}
	put(Running{Port: port, Token: "sesame"}) // a background process from before an update
	if _, ok := client(r); !ok {
		t.Fatal("an older background process has to stay reachable, or it cannot be stopped")
	}
	d := &Daemon{run: Running{Token: "sesame"}}
	real := httptest.NewServer(d.routes())
	defer real.Close()
	put(Running{Port: real.Listener.Addr().(*net.TCPAddr).Port, Token: "sesame", Proof: true})
	if _, ok := client(r); !ok {
		t.Fatal("the real one was refused")
	}
}

func TestConnectionLimits(t *testing.T) {
	old := slow
	slow = 300 * time.Millisecond
	defer func() { slow = old }()
	d := &Daemon{run: Running{Token: "x"}}
	s := httptest.NewUnstartedServer(d.routes())
	n := new(atomic.Int64)
	s.Listener = fewConns{s.Listener, n}
	s.Start()
	defer s.Close()
	addr := s.Listener.Addr().String()
	dial := func(send string) net.Conn {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		_, _ = io.WriteString(c, send)
		return c
	}
	ends := func(what string, c net.Conn) string {
		_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
		b, err := io.ReadAll(c)
		if x, ok := err.(net.Error); ok && x.Timeout() {
			t.Fatal("still open: " + what)
		}
		return string(b)
	}
	for _, h := range []string{"", "X-Jam-Token: x\r\n"} {
		ends("half a request", dial("POST /api/run HTTP/1.1\r\nHost: localhost\r\n"+h+"Content-Length: 50\r\n\r\n{"))
	}
	if a := ends("GET with a body", dial("GET / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 50\r\n\r\n")); !strings.Contains(a, " 400 ") {
		t.Fatal(a)
	}
	d.streams.Store(maxStreams)
	if a := ends("one stream too many", dial("GET /events HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")); !strings.Contains(a, " 503 ") || d.streams.Load() != maxStreams {
		t.Fatal(a, d.streams.Load())
	}
	for i := 0; i < maxConns+30; i++ {
		dial("GET /nope HTTP/1.1\r\nHost: localhost\r\n\r\n")
	}
	ends("one caller too many", dial(""))
	if n.Load() > maxConns {
		t.Fatal(n.Load())
	}
}

func TestWebsitesStayOut(t *testing.T) {
	t.Parallel()
	a := newPC(t, "tom")
	a.write("project.godot", "config_version=5\n")
	a.write("icon.svg", "<svg/>")
	a.write(".jam/widgets/w.html", "<b>hi</b>")
	a.jam("start", hubRepo(t), "--name", "Tom")
	r, _ := loadRunningAt(a.dir)
	get := func(path, site string) (int, http.Header, string) {
		q, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", r.Port, path), nil)
		if site != "" {
			q.Header.Set("Sec-Fetch-Site", site)
		}
		x, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(q)
		if err != nil {
			t.Fatal(err)
		}
		defer x.Body.Close()
		if path == "/events" && x.StatusCode == 200 {
			return 200, x.Header, ""
		}
		b, _ := io.ReadAll(x.Body)
		return x.StatusCode, x.Header, string(b)
	}
	for _, p := range []string{"/events", "/view.json", "/style.css"} {
		for _, site := range []string{"cross-site", "same-site"} {
			if c, _, _ := get(p, site); c != 403 {
				t.Fatal(p, site, c)
			}
		}
		for _, site := range []string{"same-origin", "none", ""} {
			if c, _, _ := get(p, site); c != 200 {
				t.Fatal(p, site, c)
			}
		}
	}
	// A link from elsewhere to the page, and pictures inside a widget, still work.
	for _, p := range []string{"/", "/files/icon.svg"} {
		if c, _, _ := get(p, "cross-site"); c != 200 {
			t.Fatal(p, c)
		}
	}
	_, h, _ := get("/w/shared/w.html", "same-origin")
	if c := h.Get("Content-Security-Policy"); !strings.Contains(c, "sandbox allow-scripts;") || !strings.Contains(c, "frame-ancestors 'self'") {
		t.Fatal(c)
	}
	if c := h.Get("Connection-Allowlist"); c != fmt.Sprintf(`("http://127.0.0.1:%d/files/*")`, r.Port) {
		t.Fatal(c)
	}
	_, h, page := get("/", "")
	if c := h.Get("Content-Security-Policy"); !strings.Contains(c, "script-src "+scriptHash([]byte(page))+";") {
		t.Fatal(c)
	}
	// The policy allows exactly one script, and no code in attributes.
	if strings.Count(page, "<script") != 1 || regexp.MustCompile(`<[a-z][^>]*\son[a-z]+=`).MatchString(page[:strings.Index(page, "<script>")]) {
		t.Fatal("the page has a script that its own policy blocks")
	}
	for _, f := range []string{"daemon.json", "hub.json", "config.json", "log.txt"} {
		if fi, err := os.Stat(filepath.Join(a.dir, ".git/jam", f)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatal(f, "is readable by others", err)
		}
	}
	if strings.Contains(a.read(".git/jam/log.txt"), r.Token) {
		t.Fatal("token in the log")
	}
}

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		"https://tok@host/@team/game.git": "https://host/@team/game.git",
		"https://me:pw@host/a/b":          "https://host/a/b",
		"https://a@b:pw@host/x":           "https://host/x",
		"https://host/@team/game":         "https://host/@team/game",
		"git@github.com:me/game.git":      "git@github.com:me/game.git",
		"/srv/me@home/game.git":           "/srv/me@home/game.git",
		"https://tok@host":                "https://host",
	} {
		if got := redact(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}
