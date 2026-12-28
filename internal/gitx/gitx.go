// Package gitx runs git without ever touching the user's shell environment,
// prompting, or leaving processes behind.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Repo struct {
	Root   string // working folder
	GitDir string // absolute .git directory
	JamDir string // GitDir/jam: everything private to this computer
	sshCmd string
}

type Err struct {
	Args   []string
	Code   int
	Stderr string
	Stdout string
}

// program is the git that runs. It is set once, before anything else happens.
var program = "git"

// Direct skips the stand-in at /usr/bin/git on a Mac. It only looks up Apple's
// real git, every single time, which doubles the time of each call.
func Direct() {
	if runtime.GOOS != "darwin" {
		return
	}
	if p, err := exec.LookPath("git"); err != nil || p != "/usr/bin/git" {
		return
	}
	out, err := exec.Command("/usr/bin/xcrun", "-f", "git").Output()
	p := strings.TrimSpace(string(out))
	if err != nil || !filepath.IsAbs(p) || exec.Command(p, "version").Run() != nil {
		return
	}
	program = p
}

func (e *Err) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = strings.TrimSpace(e.Stdout)
	}
	if msg == "" {
		msg = fmt.Sprintf("exit code %d", e.Code)
	}
	verb := ""
	for i := 0; i < len(e.Args); i++ {
		if e.Args[i] == "-c" {
			i++
			continue
		}
		if verb = e.Args[i]; !strings.HasPrefix(verb, "-") {
			break
		}
	}
	return "git " + verb + ": " + msg
}

func Code(err error) int {
	var e *Err
	if errors.As(err, &e) {
		return e.Code
	}
	if err != nil {
		return -1
	}
	return 0
}

type Opt struct {
	Env     []string
	Stdin   []byte
	Timeout time.Duration
	Dir     string
	Network bool
}

var fixed = []string{
	"-c", "core.quotepath=false",
	"-c", "merge.directoryRenames=false",
	"-c", "gc.auto=0",
	"-c", "core.fsmonitor=false",
	"-c", "core.safecrlf=false",
	"-c", "color.ui=false",
	"-c", "log.showSignature=false",
	"-c", "advice.addEmbeddedRepo=false",
}

func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
			"GIT_COMMON_DIR", "GIT_PREFIX", "GIT_NAMESPACE", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS",
			"GIT_EDITOR", "GIT_EXTERNAL_DIFF", "GIT_TRACE", "LC_ALL", "LANGUAGE":
			continue
		}
		out = append(out, kv)
	}
	return append(out, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_EDITOR=true", "GIT_PAGER=cat")
}

// Exec runs git in dir without needing a Repo.
func Exec(dir string, o Opt, args ...string) (string, error) {
	if o.Timeout == 0 {
		o.Timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), o.Timeout)
	defer cancel()
	full := append(append([]string{}, fixed...), args...)
	cmd := exec.Command(program, full...)
	cmd.Dir = dir
	cmd.Env = append(cleanEnv(), o.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if o.Stdin != nil {
		cmd.Stdin = bytes.NewReader(o.Stdin)
	}
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("could not run git: %w", err)
	}
	done := make(chan struct{})
	timedOut := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			close(timedOut)
			// Politely first, so that git removes its locks.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	select {
	case <-timedOut:
		return so.String(), &Err{Args: args, Code: -1, Stderr: fmt.Sprintf("timed out after %s", o.Timeout)}
	default:
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // git finished; only a background helper (ssh sharing) kept the pipe
	}
	if err != nil {
		code := -1
		var xe *exec.ExitError
		if errors.As(err, &xe) {
			code = xe.ExitCode()
		}
		return so.String(), &Err{Args: args, Code: code, Stderr: se.String(), Stdout: so.String()}
	}
	return so.String(), nil
}

func Open(dir string) (*Repo, error) {
	out, err := Exec(dir, Opt{}, "rev-parse", "--show-toplevel", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 2 {
		return nil, fmt.Errorf("%s is not a normal git working folder", dir)
	}
	r := &Repo{Root: lines[0], GitDir: lines[1]}
	r.JamDir = filepath.Join(r.GitDir, "jam")
	if err := os.MkdirAll(r.JamDir, 0o755); err != nil {
		return nil, err
	}
	r.sshCmd = r.pickSSH()
	return r, nil
}

// pickSSH shares one SSH connection between syncs, which makes each one much
// faster. It stays out of the way when the user configured their own.
func (r *Repo) pickSSH() string {
	if os.Getenv("GIT_SSH_COMMAND") != "" || os.Getenv("GIT_SSH") != "" || r.Config("core.sshCommand") != "" {
		return ""
	}
	base := "ssh -o BatchMode=yes -o ConnectTimeout=15"
	home, err := os.UserHomeDir()
	if err != nil {
		return base
	}
	dir := filepath.Join(home, ".cache", "jam")
	// A socket path must stay below ~104 bytes; %C is 40 and ssh adds 17.
	if len(dir) > 40 || strings.ContainsAny(dir, " '\"") || os.MkdirAll(dir, 0o700) != nil {
		return base
	}
	return base + " -o ControlMaster=auto -o ControlPersist=120 -o ControlPath=" + dir + "/%C"
}

func (r *Repo) RunOpt(o Opt, args ...string) (string, error) {
	if o.Network && r.sshCmd != "" {
		o.Env = append(o.Env, "GIT_SSH_COMMAND="+r.sshCmd)
	}
	dir := r.Root
	if o.Dir != "" {
		dir = o.Dir
	}
	return Exec(dir, o, args...)
}

func (r *Repo) Run(args ...string) (string, error) { return r.RunOpt(Opt{}, args...) }

func (r *Repo) Line(args ...string) (string, error) {
	s, err := r.Run(args...)
	return strings.TrimSpace(s), err
}

func (r *Repo) Config(key string) string {
	s, err := r.Line("config", "--get", key)
	if err != nil {
		return ""
	}
	return s
}

// Rev resolves a revision, or returns "" when it does not exist.
func (r *Repo) Rev(name string) string {
	s, err := r.Line("rev-parse", "--verify", "--quiet", "--end-of-options", name)
	if err != nil {
		return ""
	}
	return s
}

func (r *Repo) IsAncestor(a, b string) bool {
	_, err := r.Run("merge-base", "--is-ancestor", a, b)
	return err == nil
}

func (r *Repo) Blob(id string) ([]byte, error) {
	s, err := r.Run("cat-file", "blob", id)
	return []byte(s), err
}

func (r *Repo) HashWrite(b []byte) (string, error) {
	s, err := r.RunOpt(Opt{Stdin: b}, "hash-object", "-w", "--stdin")
	return strings.TrimSpace(s), err
}

type Entry struct{ Mode, ID string }

// TreeEntry returns the entry at path in a commit or tree; ok is false when absent.
func (r *Repo) TreeEntry(rev, path string) (Entry, bool) {
	if rev == "" {
		return Entry{}, false
	}
	out, err := r.RunOpt(Opt{Env: []string{"GIT_LITERAL_PATHSPECS=1"}}, "ls-tree", "-z", "--full-tree", rev, "--", path)
	if err != nil {
		return Entry{}, false
	}
	for _, rec := range strings.Split(out, "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok || p != path {
			continue
		}
		f := strings.Fields(meta)
		if len(f) == 3 && (f[1] == "blob" || f[1] == "commit") {
			return Entry{f[0], f[2]}, true
		}
	}
	return Entry{}, false
}

type Change struct {
	Status string // A, M, D or T
	Path   string
	Old    [2]string // mode and id, empty when there was nothing
	New    [2]string
}

func (r *Repo) Diff(a, b string) ([]Change, error) {
	if a == "" || b == "" {
		empty, err := r.RunOpt(Opt{Stdin: []byte{}}, "mktree")
		if err != nil {
			return nil, err
		}
		if empty = strings.TrimSpace(empty); a == "" {
			a = empty
		}
		if b == "" {
			b = empty
		}
	}
	out, err := r.Run("diff-tree", "-r", "-z", "--no-renames", "--raw", "--no-abbrev", a, b)
	if err != nil {
		return nil, err
	}
	f := strings.Split(out, "\x00")
	var cs []Change
	for i := 0; i+1 < len(f); i += 2 {
		w := strings.Fields(strings.TrimPrefix(f[i], ":")) // modes, ids, status
		if len(w) < 5 {
			return nil, fmt.Errorf("git said something unexpected: %q", f[i])
		}
		c := Change{Status: w[4][:1], Path: f[i+1]}
		if c.Status != "A" {
			c.Old = [2]string{w[0], w[2]}
		}
		if c.Status != "D" {
			c.New = [2]string{w[1], w[3]}
		}
		cs = append(cs, c)
	}
	return cs, nil
}

var verRe = regexp.MustCompile(`(\d+)\.(\d+)`)

// CheckVersion makes sure git can merge without touching the working folder.
func CheckVersion() error {
	out, err := Exec("", Opt{}, "version")
	if err != nil {
		return errors.New("git is not installed. Linux: install the 'git' package. macOS: run 'xcode-select --install' or 'brew install git'")
	}
	m := verRe.FindStringSubmatch(out)
	if m == nil {
		return nil
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	if maj < 2 || (maj == 2 && min < 38) {
		return fmt.Errorf("git %s.%s is too old: jam needs 2.38 or newer. macOS: 'brew install git'. Linux: update the 'git' package", m[1], m[2])
	}
	return nil
}

// CommonDir is where branches live; in a git worktree that is another folder.
func (r *Repo) CommonDir() string {
	if out, err := r.Line("rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil && out != "" {
		return out
	}
	return r.GitDir
}
