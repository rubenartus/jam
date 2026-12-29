package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"jam/internal/engine"
	"jam/internal/gitx"
)

// Files that belong to a person, not to jam: settings of agent programs,
// AGENTS.md, .gitignore, project.godot. They keep their mode, links stay
// links, and what jam does not understand is left alone.

// behind finds the real file for rel. A link inside the project may have come
// from a teammate, so it must not lead out of the project. own says for which
// links this does not matter, because only this person can have made them.
func behind(root, rel string, own func(link string) bool) (string, error) {
	top, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	real, link, out := top, "", false
	for _, part := range strings.Split(rel, "/") {
		link, real = filepath.Join(link, part), filepath.Join(real, part)
		fi, err := os.Lstat(real)
		if errors.Is(err, os.ErrNotExist) || err == nil && fi.Mode()&os.ModeSymlink == 0 {
			continue
		} else if err != nil {
			return "", err
		}
		if real, err = filepath.EvalSymlinks(real); err != nil {
			return "", fmt.Errorf("%s is a link that leads nowhere, so it was left alone", link)
		}
		if strings.Contains(strings.TrimPrefix(real, top)+"/", "/.git/") {
			return "", fmt.Errorf("%s is a link into git's own folder, so it was left alone", link)
		}
		if out = out || real != top && !strings.HasPrefix(real, top+"/"); out && (own == nil || !own(link)) {
			return "", fmt.Errorf("%s is a shared link that leads out of this project, so it was left alone", link)
		}
	}
	return real, nil
}

// writeKept replaces what is in a person's file and nothing else about it.
func writeKept(f string, b []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(f); err == nil {
		if mode = fi.Mode().Perm(); mode&0o200 == 0 {
			return fmt.Errorf("%s is write-protected, so it was left alone", f)
		}
	} else if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return engine.WriteAtomic(f, b, mode)
}

// userFile is such a file while jam changes it.
type userFile struct {
	r        *gitx.Repo
	rel      string
	path     string // the real one, if rel is a link
	old      []byte
	existed  bool
	keepFile string
}

// kept remembers a file as it was before jam came, for as long as nobody else
// has changed it since.
type kept struct {
	Existed bool   `json:"existed"`
	Text    []byte `json:"text"`
	Wrote   string `json:"wrote"` // hash of what jam made of it
}

func openUser(r *gitx.Repo, rel string) (*userFile, error) {
	p, err := behind(r.Root, rel, func(link string) bool {
		out, err := r.RunOpt(gitx.Opt{Env: []string{"GIT_LITERAL_PATHSPECS=1"}}, "ls-files", "--", link)
		return err == nil && strings.TrimSpace(out) == ""
	})
	if err != nil {
		return nil, err
	}
	u := &userFile{r: r, rel: rel, path: p, keepFile: filepath.Join(r.JamDir, "before", strings.ReplaceAll(rel, "/", "_")+".json")}
	if u.old, err = os.ReadFile(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	u.existed = err == nil
	return u, nil
}

func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func (u *userFile) kept() (kept, bool) {
	var k kept
	b, err := os.ReadFile(u.keepFile)
	return k, err == nil && json.Unmarshal(b, &k) == nil && u.existed && k.Wrote == hash(u.old)
}

// write saves the new text. had says that jam was in there already, so that
// the old text is not what the person once had.
func (u *userFile) write(b []byte, had bool) error {
	if u.existed && bytes.Equal(b, u.old) {
		return nil
	}
	k, ok := u.kept()
	if !ok {
		k = kept{Existed: u.existed, Text: u.old}
	}
	if err := writeKept(u.path, b); err != nil {
		return err
	}
	if !ok && had {
		_ = os.Remove(u.keepFile)
	} else {
		k.Wrote = hash(b)
		j, _ := json.Marshal(k)
		if err := os.MkdirAll(filepath.Dir(u.keepFile), 0o700); err != nil {
			return err
		}
		if err := engine.WriteAtomic(u.keepFile, j, 0o600); err != nil {
			return err
		}
	}
	u.old, u.existed = b, true
	return nil
}

// restore brings the file back to what it was before jam, byte for byte. It
// reports false if somebody has changed it since; then only jam's part may go.
func (u *userFile) restore() (bool, error) {
	k, ok := u.kept()
	if !ok {
		return false, nil
	}
	var err error
	if k.Existed {
		err = writeKept(u.path, k.Text)
	} else {
		err = u.drop()
	}
	if err == nil {
		_ = os.Remove(u.keepFile)
	}
	return true, err
}

// drop deletes a file that holds nothing but what jam wrote, and its folder if
// that is empty then.
func (u *userFile) drop() error {
	if err := os.Remove(u.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if d := filepath.Dir(u.rel); d != "." {
		_ = os.Remove(filepath.Join(u.r.Root, d))
	}
	return nil
}

// object reads the file as JSON. Numbers stay as they were written.
func (u *userFile) object() (map[string]any, error) {
	root := map[string]any{}
	if len(bytes.TrimSpace(u.old)) == 0 {
		return root, nil
	}
	d := json.NewDecoder(bytes.NewReader(u.old))
	d.UseNumber()
	err := d.Decode(&root)
	if err == nil {
		if _, e := d.Token(); e != io.EOF {
			err = errors.New("there is something after the end")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%s is not a valid JSON object, so it was left alone: %v", u.rel, err)
	}
	if root == nil { // "null"
		root = map[string]any{}
	}
	return root, nil
}

func (u *userFile) strange(what string) error {
	return fmt.Errorf("%q in %s is not what jam expects there, so the file was left alone", what, u.rel)
}

// part returns the object or list under a key. Something else there belongs
// to the person and must not be replaced.
func part[T any](u *userFile, m map[string]any, key string) (T, error) {
	v, there := m[key]
	x, ok := v.(T)
	if there && v != nil && !ok {
		return x, u.strange(key)
	}
	return x, nil
}

func toJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	err := e.Encode(v)
	return b.Bytes(), err
}
