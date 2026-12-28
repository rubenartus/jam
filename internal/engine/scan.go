package engine

import (
	"encoding/binary"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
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
}

func isSecret(rel string) bool {
	n := strings.ToLower(filepath.Base(rel))
	switch {
	case n == ".env.example", n == ".env.sample", n == ".env.template":
		return false
	case n == ".env", strings.HasPrefix(n, ".env."), n == ".netrc", n == ".npmrc", n == ".pypirc",
		strings.HasPrefix(n, "id_rsa"), strings.HasPrefix(n, "id_ed25519"), strings.HasPrefix(n, "id_ecdsa"):
		return !strings.HasSuffix(n, ".pub")
	case strings.HasSuffix(n, ".pem"), strings.HasSuffix(n, ".p12"), strings.HasSuffix(n, ".pfx"),
		strings.HasSuffix(n, ".keystore"), strings.HasSuffix(n, ".jks"), strings.HasSuffix(n, ".mobileprovision"),
		n == "export_credentials.cfg":
		return true
	}
	return false
}

func scanDir(root string, ignored map[string]bool, maxFile int64) Scan {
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
		if !fi.Mode().IsRegular() && fi.Mode()&fs.ModeSymlink == 0 {
			return nil // sockets, pipes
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
