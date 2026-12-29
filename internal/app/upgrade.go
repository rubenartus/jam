package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// site is where finished versions are published.
var site = "https://github.com/rubenartus/jam/releases"

// program is the file that upgrade replaces.
var program = os.Executable

// The checksums come from the same place as the program. They find a damaged
// or cut off download, but do not help against somebody who controls that
// place. Against others on the way there is https, and that no redirect may
// lead away from GitHub.

// upgrade replaces this program by the newest published version.
func upgrade(only bool) (string, error) {
	c := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: sameSource}
	tag, err := newest(c)
	if err != nil {
		return "", err
	}
	v := strings.TrimPrefix(tag, "v")
	if !older(Version, v) {
		return fmt.Sprintf("jam %s is the newest version.", Version), nil
	}
	if only {
		return fmt.Sprintf("jam %s is available, you have %s. Get it with: jam upgrade", v, Version), nil
	}
	self, err := program()
	if err != nil {
		return "", err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return "", err
	}
	name := "jam-" + runtime.GOOS + "-" + runtime.GOARCH
	base := site + "/download/" + tag + "/"
	sums, err := fetch(c, base+"SHA256SUMS", 1<<20)
	if err != nil {
		return "", err
	}
	want := ""
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			want = f[0]
		}
	}
	if want == "" {
		return "", fmt.Errorf("version %s has no program for %s on %s", v, runtime.GOOS, runtime.GOARCH)
	}
	b, err := fetchShow(c, base+name, 200<<20, upgradeProgress)
	if err != nil {
		return "", err
	}
	if h := sha256.Sum256(b); hex.EncodeToString(h[:]) != want {
		return "", errors.New("the downloaded file is damaged: its checksum does not match. Nothing was changed")
	}
	// A new file, never the old one rewritten: it may be running, and macOS
	// refuses signed programs that were changed in place.
	f, err := os.CreateTemp(filepath.Dir(self), ".jam.new.*")
	if err != nil {
		return "", fmt.Errorf("%s cannot be changed by you: %w", filepath.Dir(self), err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	// What an upgrade left that was killed.
	olds, _ := filepath.Glob(filepath.Join(filepath.Dir(self), ".jam.new.*"))
	for _, o := range olds {
		if fi, err := os.Lstat(o); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
			_ = os.Remove(o)
		}
	}
	_, err = f.Write(b)
	if e := f.Chmod(0o755); err == nil {
		err = e
	}
	if e := f.Sync(); err == nil { // or a power cut could leave an empty program
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out []byte
	for i := 0; i < 20; i++ {
		// Linux refuses to start a file for as long as anybody has it open for
		// writing, also a child of ours that is just being started.
		if out, err = exec.CommandContext(ctx, tmp, "version").CombinedOutput(); !errors.Is(err, syscall.ETXTBSY) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil || strings.TrimSpace(string(out)) != "jam "+v {
		return "", fmt.Errorf("the new version does not run here, so nothing was changed: %s", orStr(strings.TrimSpace(string(out)), fmt.Sprint(err)))
	}
	if err := os.Rename(tmp, self); err != nil {
		return "", err
	}
	return fmt.Sprintf("jam %s is now %s. Running projects switch over by themselves at the next jam command. If Godot is open, restart it once.", Version, v), nil
}

var tagRe = regexp.MustCompile(`^v[0-9]+(\.[0-9]+)+([.-][0-9A-Za-z.-]+)?$`)

// newest asks where the "latest" page leads to; that needs no account.
func newest(c *http.Client) (string, error) {
	n := *c
	n.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	u := site + "/latest"
	for i := 0; i < 5; i++ { // more than one if the project was renamed
		r, err := n.Get(u)
		if err != nil {
			return "", fmt.Errorf("the download page cannot be reached: %w", err)
		}
		r.Body.Close()
		to, err := r.Location()
		if err != nil || r.StatusCode/100 != 3 {
			break
		}
		if err := sameSource(&http.Request{URL: to}, []*http.Request{r.Request}); err != nil {
			return "", err
		}
		if dir, tag := path.Split(to.Path); strings.HasSuffix(dir, "/tag/") && tagRe.MatchString(tag) {
			return tag, nil
		}
		u = to.String()
	}
	return "", fmt.Errorf("no published version was found at %s", site)
}

// sameSource lets a download be passed on only within GitHub and never to an
// unprotected address.
func sameSource(to *http.Request, via []*http.Request) error {
	from, h := via[0].URL, to.URL.Hostname()
	if len(via) > 10 {
		return errors.New("the download page leads round in circles")
	}
	if to.URL.Scheme == from.Scheme && (to.URL.Host == from.Host || from.Hostname() == "github.com" && strings.HasSuffix(h, ".githubusercontent.com")) {
		return nil
	}
	return fmt.Errorf("the download was sent on to %s, which is not where jam is published. Nothing was changed. In a hotel or a train: sign in to the network first", to.URL.Host)
}

// upgradeProgress hears how much of the download is there.
var upgradeProgress func(have, all int64)

func fetch(c *http.Client, u string, limit int64) ([]byte, error) {
	return fetchShow(c, u, limit, nil)
}

type counter struct {
	r         io.Reader
	have, all int64
	f         func(int64, int64)
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.have += int64(n)
	c.f(c.have, c.all)
	return n, err
}

func fetchShow(c *http.Client, u string, limit int64, f func(int64, int64)) ([]byte, error) {
	r, err := c.Get(u)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return nil, fmt.Errorf("%s: %s", u, r.Status)
	}
	var body io.Reader = r.Body
	if f != nil {
		body = &counter{r: r.Body, all: r.ContentLength, f: f}
	}
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than expected", u)
	}
	return b, err
}
