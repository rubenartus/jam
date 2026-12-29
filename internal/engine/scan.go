package engine

import (
	"encoding/binary"
	"hash/fnv"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"jam/internal/gitx"
)

// Scan is a cheap look at the working folder: did anything change, and is
// there anything that must not be shared automatically?
type Scan struct {
	Sig     uint64
	Files   int
	Large   []string
	Secrets []string
	Growing []string // big files that are being written right now
	Nested  []string // folders that are git repositories of their own
	Young   []string // changed so recently that a program may still be writing
	Odd     []string // pipes, sockets and devices
	Cloud   []string // only in iCloud at the moment; a placeholder is here
}

// IsSecret reports whether a file by its name holds passwords or keys.
func IsSecret(rel string) bool { return isSecret(rel) }

func isSecret(rel string) bool {
	rel = strings.ToLower(rel)
	n := path.Base(rel)
	ext := path.Ext(n)
	switch ext {
	case ".pub", ".import", ".uid", ".gd", ".tscn", ".png":
		return false
	case ".pem", ".p12", ".pfx", ".p8", ".key", ".ppk", ".kdbx", ".keystore", ".jks", ".mobileprovision":
		return true
	}
	switch n {
	case ".env.example", ".env.sample", ".env.template":
		return false
	case ".envrc", ".netrc", ".npmrc", ".pypirc", ".pgpass", ".htpasswd", ".git-credentials", "export_credentials.cfg",
		"auth.json", "credentials.json", "secrets.json", "secrets.yml", "secrets.yaml", "secrets.toml":
		return true
	}
	if strings.HasSuffix(rel, ".aws/credentials") || strings.HasSuffix(rel, ".docker/config.json") {
		return true
	}
	if ext == ".json" && (strings.HasPrefix(n, "client_secret") || strings.HasPrefix(n, "service-account") || strings.HasPrefix(n, "service_account")) {
		return true
	}
	return ext == ".env" || strings.HasPrefix(n, ".env.") ||
		strings.HasPrefix(n, "id_rsa") || strings.HasPrefix(n, "id_dsa") || strings.HasPrefix(n, "id_ed25519") || strings.HasPrefix(n, "id_ecdsa")
}

// scanDir asks young about each file: may it still be in the making?
func scanDir(root string, ignored map[string]bool, maxFile int64, young func(string, stamp) bool) Scan {
	var s Scan
	h := fnv.New64a()
	var buf [40]byte
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if p == root {
			return nil
		}
		rel := filepath.ToSlash(p[len(root)+1:])
		if d.IsDir() {
			n := d.Name()
			if n == ".git" || n == ".godot" || rel == ".jam/local" || ignored[rel] {
				return filepath.SkipDir
			}
			if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil {
				s.Nested = append(s.Nested, rel)
				return filepath.SkipDir
			}
			return nil
		}
		if ignored[rel] || d.Name() == ".DS_Store" {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if !fileOrLink(fi.Mode()) {
			s.Odd = append(s.Odd, rel)
			return nil
		}
		if n := d.Name(); strings.HasPrefix(n, ".") && strings.HasSuffix(n, ".icloud") {
			s.Cloud = append(s.Cloud, rel)
		}
		s.Files++
		ct, ino := statExtra(fi)
		h.Write([]byte(rel))
		binary.LittleEndian.PutUint64(buf[0:], uint64(fi.ModTime().UnixNano()))
		binary.LittleEndian.PutUint64(buf[8:], uint64(fi.Size()))
		binary.LittleEndian.PutUint64(buf[16:], uint64(fi.Mode()))
		binary.LittleEndian.PutUint64(buf[24:], uint64(ct))
		binary.LittleEndian.PutUint64(buf[32:], ino)
		h.Write(buf[:])
		if fi.Mode().IsRegular() && fi.Size() > 5<<20 && time.Since(fi.ModTime()) < 3*time.Second && time.Since(fi.ModTime()) > -time.Minute {
			s.Growing = append(s.Growing, rel)
		}
		if young(rel, stampFrom(fi)) {
			s.Young = append(s.Young, rel)
		}
		if fi.Mode().IsRegular() && fi.Size() > maxFile {
			s.Large = append(s.Large, rel)
		}
		if isSecret(rel) {
			s.Secrets = append(s.Secrets, rel)
		}
		return nil
	})
	s.Sig = h.Sum64()
	return s
}

// seen is what is known about how a file changes over time.
type seen struct {
	s     stamp
	at    time.Time // when it was first seen like this; zero: long ago
	since time.Time // since when it has not come to rest
	busy  bool      // it never rests, so it is shared while it changes
	pass  int
}

const patience = 30 * time.Second

// young keeps book. A file is left alone until nothing has happened to it for
// a moment, and no program has it open for writing. It goes by what jam sees,
// not by the times on the file: programs set those to whatever they like.
func (e *Engine) young(rel string, s stamp) bool {
	now := time.Now()
	o, known := e.seen[rel]
	if !known || o.s != s {
		if known && sameToGit(o.s, s) {
			e.sly[rel] = true
		}
		n := seen{s: s, at: now, since: now}
		if known && now.Sub(o.at) < e.C.Quiet {
			n.since = o.since
		}
		if age := now.UnixNano() - s.ctime; !known && age > int64(e.C.Quiet) {
			n.at = time.Time{}
		}
		o = n
	}
	o.pass = e.pass
	if e.C.Quiet == 0 {
		e.seen[rel] = o
		return false
	}
	calm := now.Sub(o.at)
	y := calm < e.C.Quiet
	if !y && calm < patience && s.mode.IsRegular() && beingWritten(e.disk(rel)) {
		y = true
	}
	o.busy = y && now.Sub(o.since) > patience
	e.seen[rel] = o
	return y && !o.busy
}

// sameToGit: git compares size, inode and whole seconds. A program that puts
// the old time back can change a file in a way that git does not notice.
func sameToGit(a, b stamp) bool {
	return a.size == b.size && a.ino == b.ino && a.mtime/1e9 == b.mtime/1e9 && a.ctime/1e9 == b.ctime/1e9
}

// recheck makes git read such files again.
func (e *Engine) recheck() error {
	e.scanMu.Lock()
	sly := e.sly
	e.sly = map[string]bool{}
	e.scanMu.Unlock()
	if len(sly) == 0 {
		return nil
	}
	out, err := e.idx("ls-files", "-s", "-z")
	if err != nil {
		return err
	}
	info := map[string]side{}
	for _, l := range strings.Split(out, "\x00") {
		meta, p, _ := strings.Cut(l, "\t")
		if f := strings.Fields(meta); sly[p] && len(f) == 3 && f[2] == "0" {
			info[p] = side{f[0], f[1]}
		}
	}
	_, err = e.idxIn(e.indexInfo(info), "update-index", "-z", "--index-info")
	return err
}

// vanished lists files that disappeared just now. Some programs delete a file
// and write it again; nobody else needs to see that.
func (e *Engine) vanished() (ps []string) {
	for p, o := range e.seen {
		if o.pass == e.pass {
			continue
		}
		if o.s != (stamp{}) {
			o = seen{at: time.Now(), pass: o.pass}
			e.seen[p] = o
		}
		if time.Since(o.at) < e.C.Quiet {
			ps = append(ps, p)
		} else {
			delete(e.seen, p)
		}
	}
	return ps
}

// written tells that jam itself has just put this file here, complete.
func (e *Engine) written(p string, s stamp) {
	e.scanMu.Lock()
	defer e.scanMu.Unlock()
	e.seen[p] = seen{s: s, pass: e.pass}
	if e.own == nil {
		e.own = map[string]stamp{}
	}
	e.own[p] = s
}

// isOwn says whether jam wrote what is there, and nobody has touched it since.
func (e *Engine) isOwn(p string) bool {
	at, err := e.see(p)
	e.scanMu.Lock()
	defer e.scanMu.Unlock()
	o, ok := e.own[p]
	return err == nil && ok && o == at
}

// unchanged says whether the file is still as the last scan saw it.
func (e *Engine) unchanged(p string, s stamp) bool {
	e.scanMu.Lock()
	defer e.scanMu.Unlock()
	o, ok := e.seen[p]
	return !ok || o.s == s
}

// unripe picks those changes that must not be shared yet: files that were
// young when looked at, or were touched since, while git was reading them.
func (e *Engine) unripe(ch []gitx.Change, young []string) (ps []string) {
	if e.C.Quiet == 0 {
		return nil
	}
	y := map[string]bool{}
	for _, p := range young {
		y[p] = true
	}
	e.scanMu.Lock()
	defer e.scanMu.Unlock()
	for _, c := range ch {
		if c.New[0] == "160000" || c.Old[0] == "160000" {
			continue
		}
		now, err := e.see(c.Path)
		// A folder with nothing but ignored files counts as ignored, until
		// something else comes into it: look again.
		for d := c.Path; err == nil && d != "."; d = path.Dir(d) {
			if e.ignored[d] {
				e.ignored = nil
			}
		}
		if o := e.seen[c.Path]; y[c.Path] || err != nil || now != o.s && !o.busy {
			ps = append(ps, c.Path)
		}
	}
	return ps
}

// Settle waits until every file has come to rest, but not for ever. It is for
// people and agents who ask for a sync right after they have written something.
func (e *Engine) Settle(limit time.Duration) {
	for end := time.Now().Add(limit); len(e.Scan().Young) > 0 && time.Now().Before(end); {
		time.Sleep(100 * time.Millisecond)
	}
}
