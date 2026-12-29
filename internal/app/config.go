package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"jam/internal/engine"
	"jam/internal/gitx"
)

// Version is set at build time.
var Version = "dev"

// Config is private to this computer and lives inside .git, so it is never
// shared. That matters for Check, which is a command that gets run.
type Config struct {
	Human        string  `json:"human"`
	PeerID       string  `json:"peerId"`
	Branch       string  `json:"branch"`
	Remote       string  `json:"remote"`
	Port         int     `json:"port"`
	Poll         float64 `json:"poll,omitempty"` // seconds between looks at the remote; 0 = automatic
	Check        string  `json:"check,omitempty"`
	Auto         bool    `json:"auto"` // hooks may start the background process
	AllowSecrets bool    `json:"allowSecrets,omitempty"`
	Godot        bool    `json:"godot"`
}

func configFile(r *gitx.Repo) string { return filepath.Join(r.JamDir, "config.json") }

var errNotSetUp = errors.New("jam is not set up in this folder. Run: jam start")

func loadConfig(r *gitx.Repo) (Config, error) {
	var c Config
	b, err := os.ReadFile(configFile(r))
	if errors.Is(err, os.ErrNotExist) {
		return c, errNotSetUp
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, errors.New("the settings in " + configFile(r) + " are damaged. Delete that file and run jam again")
	}
	return c, nil
}

func (c Config) save(r *gitx.Repo) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	return engine.WriteDurable(configFile(r), append(b, '\n'), 0o600)
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Running describes the background process.
type Running struct {
	PID     int    `json:"pid"`
	Port    int    `json:"port"`
	Token   string `json:"token"`
	Version string `json:"version"`
	Root    string `json:"root"`
	Proof   bool   `json:"proof,omitempty"` // it can prove who it is, see prove
}

func runningFile(r *gitx.Repo) string { return filepath.Join(r.JamDir, "daemon.json") }

func loadRunning(r *gitx.Repo) (Running, bool) {
	var x Running
	b, err := os.ReadFile(runningFile(r))
	if err != nil || json.Unmarshal(b, &x) != nil {
		return x, false
	}
	return x, true
}

// relPath turns a path as an agent wrote it into a project path. ok is false
// for files outside the project.
func relPath(root, cwd, p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	if strings.HasPrefix(p, "res://") {
		p = filepath.Join(root, strings.TrimPrefix(p, "res://"))
	}
	if !filepath.IsAbs(p) {
		if cwd == "" {
			cwd = root
		}
		p = filepath.Join(cwd, p)
	}
	try := func(root, p string) (string, bool) {
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return "", false
		}
		return filepath.ToSlash(rel), true
	}
	if rel, ok := try(root, filepath.Clean(p)); ok {
		return rel, true
	}
	// macOS: /tmp and /var are links to /private/...
	rr, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	d, tail := filepath.Clean(p), ""
	for {
		if rd, err := filepath.EvalSymlinks(d); err == nil {
			return try(rr, filepath.Join(rd, tail))
		}
		up := filepath.Dir(d)
		if up == d {
			return "", false
		}
		tail = filepath.Join(filepath.Base(d), tail)
		d = up
	}
}
