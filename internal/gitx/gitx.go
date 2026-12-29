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
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

type Repo struct {
	Root   string // working folder
	GitDir string // absolute .git directory
	JamDir string // GitDir/jam: everything private to this computer
	sshCmd string
	ssh    sync.Once // sshCmd is found out when it is first needed
	extra  atomic.Pointer[[]string]
	// Busy names a lock file that every git started from here holds together,
	// except those that talk to a server or work apart. A git goes on when jam is killed, and
	// this is how the next jam knows.
	Busy string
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

var secretRe = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*)://([^\s/'"]*)@`)

// Redact removes passwords and tokens from the git addresses in a text. A user
// name can be a token too, except with ssh, where the address needs it.
func Redact(s string) string {
	return secretRe.ReplaceAllStringFunc(s, func(m string) string {
		scheme, user, _ := strings.Cut(strings.TrimSuffix(m, "@"), "://")
		if user, _, _ = strings.Cut(user, ":"); strings.Contains(scheme, "ssh") && user != "" {
			return scheme + "://" + user + "@"
		}
		return scheme + "://"
	})
}

// CheckAddress refuses what git would not take for the address of a server or
// a folder, but for an option or for a program to start.
func CheckAddress(u string) error {
	i := strings.Index(u, "::")
	if strings.HasPrefix(u, "-") || i > 0 && helperRe.MatchString(u[:i]) || strings.ContainsFunc(u, unicode.IsControl) {
		return fmt.Errorf("%q is not a git address. Use one that starts with https:// or ssh://, or looks like git@github.com:you/game.git", Redact(u))
	}
	return nil
}

var helperRe = regexp.MustCompile(`^[A-Za-z0-9+._-]+$`)

func (e *Err) Error() string { return Redact(e.text()) }

func (e *Err) text() string {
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
	hold    *os.File
	Apart   bool // long work that changes nothing in the project: see Busy
	Hooks   bool // let the git hooks of the human run
	Max     int  // bytes of output; more is an error. 0 means 1 GB
}

// limited keeps output that never ends from filling the memory.
type limited struct {
	b    bytes.Buffer // not embedded: its ReadFrom would go around the limit
	max  int
	full func()
}

func (l *limited) String() string { return l.b.String() }

func (l *limited) Write(p []byte) (int, error) {
	if l.b.Len()+len(p) > l.max {
		l.full()
		return 0, errTooMuch
	}
	return l.b.Write(p)
}

var errTooMuch = errors.New("git had more to say than fits")

// TooMuch reports whether a command was stopped because of its output.
func TooMuch(err error) bool { return errors.Is(err, errTooMuch) }

var fixed = []string{
	"-c", "core.quotepath=false",
	"-c", "merge.directoryRenames=false",
	"-c", "gc.auto=0",
	// Git leaves it to chance when a commit reaches the disk. After a power
	// failure the branch would point to nothing.
	"-c", "core.fsync=objects,derived-metadata,reference",
	"-c", "core.fsyncMethod=batch",
	"-c", "core.fsmonitor=false",
	"-c", "core.splitIndex=false", // jam copies the index, which must be whole
	"-c", "core.safecrlf=false",
	"-c", "push.gpgSign=false",
	"-c", "color.ui=false",
	"-c", "log.showSignature=false",
	"-c", "advice.addEmbeddedRepo=false",
}

// only holds what is meant for one repository or one command. jam may have
// been started from a git hook or alias, and its background process lives on.
var only = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY
		GIT_COMMON_DIR GIT_PREFIX GIT_NAMESPACE GIT_ALTERNATE_OBJECT_DIRECTORIES
		GIT_LITERAL_PATHSPECS GIT_GLOB_PATHSPECS GIT_NOGLOB_PATHSPECS GIT_ICASE_PATHSPECS
		GIT_EDITOR GIT_EXTERNAL_DIFF LC_ALL LANGUAGE
		GIT_CONFIG GIT_CONFIG_PARAMETERS GIT_IMPLICIT_WORK_TREE GIT_GRAFT_FILE GIT_SHALLOW_FILE
		GIT_REPLACE_REF_BASE GIT_NO_REPLACE_OBJECTS GIT_QUARANTINE_PATH GIT_INTERNAL_SUPER_PREFIX
		GIT_ATTR_SOURCE GIT_DIFF_OPTS GIT_AUTHOR_DATE GIT_COMMITTER_DATE GIT_REFLOG_ACTION GIT_CURL_VERBOSE`) {
		only[k] = true
	}
}

func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if only[k] || strings.HasPrefix(k, "GIT_TRACE") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_EDITOR=true", "GIT_PAGER=cat")
}

// running are the gits at work. They do not hear a Ctrl-C by themselves.
var running = struct {
	sync.Mutex
	m   map[int]chan struct{}
	off bool
}{m: map[int]chan struct{}{}}

// Abort ends every git that runs and starts no more. Git gets the time to
// remove its locks and half a copy.
func Abort() {
	running.Lock()
	running.off = true
	m := map[int]chan struct{}{}
	for pid, done := range running.m {
		m[pid] = done
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
	running.Unlock()
	late := time.After(5 * time.Second)
	for pid, done := range m {
		select {
		case <-done:
		case <-late:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			late = time.After(0)
		}
	}
}

// Exec runs git in dir without needing a Repo.
func Exec(dir string, o Opt, args ...string) (string, error) {
	if o.Timeout == 0 {
		o.Timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), o.Timeout)
	defer cancel()
	full := append([]string{}, fixed...)
	if !o.Hooks { // they can be files of the project, and syncing must not run those
		full = append(full, "-c", "core.hooksPath=/dev/null")
	}
	full = append(full, args...)
	cmd := exec.Command(program, full...)
	cmd.Dir = dir
	cmd.Env = append(cleanEnv(), o.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if o.hold != nil {
		cmd.ExtraFiles = []*os.File{o.hold}
	}
	if o.Stdin != nil {
		cmd.Stdin = bytes.NewReader(o.Stdin)
	}
	if o.Max == 0 {
		o.Max = 1 << 30
	}
	var se bytes.Buffer
	tooMuch := false
	so := &limited{max: o.Max, full: func() { tooMuch = true; cancel() }}
	cmd.Stdout, cmd.Stderr = so, &se
	cmd.WaitDelay = 2 * time.Second
	done := make(chan struct{})
	running.Lock()
	if running.off {
		running.Unlock()
		return "", errors.New("interrupted")
	}
	err := cmd.Start()
	if err == nil {
		running.m[cmd.Process.Pid] = done
	}
	running.Unlock()
	if err != nil {
		return "", fmt.Errorf("could not run git: %w", err)
	}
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
	err = cmd.Wait()
	running.Lock()
	delete(running.m, cmd.Process.Pid)
	running.Unlock()
	close(done)
	if tooMuch { // written before Wait returned
		return "", fmt.Errorf("git %s: %w", first(args), errTooMuch)
	}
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

func first(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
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
	return r, nil
}

// pickSSH shares one SSH connection between syncs, which makes each one much
// faster. It stays out of the way when the user configured their own.
func (r *Repo) pickSSH() string {
	if os.Getenv("GIT_SSH_COMMAND") != "" || os.Getenv("GIT_SSH") != "" || r.Config("core.sshCommand") != "" {
		return ""
	}
	// After a laptop slept, its old connection is dead but looks alive. Asking
	// the server for a sign of life ends the wait after half a minute.
	base := "ssh -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=3"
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

// Always adds these arguments to every git command from now on.
func (r *Repo) Always(args ...string) { r.extra.Store(&args) }

func (r *Repo) RunOpt(o Opt, args ...string) (string, error) {
	if o.Network {
		r.ssh.Do(func() { r.sshCmd = r.pickSSH() })
		if r.sshCmd != "" {
			o.Env = append(o.Env, "GIT_SSH_COMMAND="+r.sshCmd)
		}
	}
	dir := r.Root
	if o.Dir != "" {
		dir = o.Dir
	}
	if x := r.extra.Load(); x != nil {
		args = append(append([]string{}, *x...), args...)
	}
	if r.Busy != "" && !o.Network && !o.Hooks && !o.Apart {
		f, err := r.lockBusy(syscall.LOCK_SH)
		if err != nil {
			return "", fmt.Errorf("could not run git: %w", err)
		}
		defer f.Close()
		o.hold = f
	}
	return Exec(dir, o, args...)
}

func (r *Repo) lockBusy(how int) (*os.File, error) {
	f, err := os.OpenFile(r.Busy, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err = syscall.Flock(int(f.Fd()), how); !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Idle says whether no git from an earlier jam is at work any more. One that
// this jam has running at the moment counts too, so ask again.
func (r *Repo) Idle() (bool, error) {
	f, err := r.lockBusy(syscall.LOCK_EX | syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, f.Close()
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

// Find is Rev for places where "there is none" must not be confused with "git
// could not run just now" (no memory, too many processes or open files).
func (r *Repo) Find(name string) (string, error) {
	s, err := r.Line("rev-parse", "--verify", "--quiet", "--end-of-options", name)
	if Code(err) == 1 {
		return "", nil
	}
	return s, err
}

// Has is IsAncestor for the same places.
func (r *Repo) Has(a, b string) (bool, error) {
	_, err := r.Run("merge-base", "--is-ancestor", a, b)
	if Code(err) == 1 {
		return false, nil
	}
	return err == nil, err
}

func (r *Repo) IsAncestor(a, b string) bool {
	_, err := r.Run("merge-base", "--is-ancestor", a, b)
	return err == nil
}

func (r *Repo) Blob(id string) ([]byte, error) {
	s, err := r.Run("cat-file", "blob", id)
	return []byte(s), err
}

// PeerState reads what another computer says about itself.
func (r *Repo) PeerState(commit string) (string, error) {
	return r.RunOpt(Opt{Max: 4 << 20}, "cat-file", "blob", commit+":state.json")
}

func (r *Repo) HashWrite(b []byte) (string, error) {
	s, err := r.RunOpt(Opt{Stdin: b}, "hash-object", "-w", "--stdin")
	return strings.TrimSpace(s), err
}

type Entry struct{ Mode, ID string }

// TreeEntry returns the entry at path in a commit or tree; ok is false when absent.
func (r *Repo) TreeEntry(rev, path string) (Entry, bool) {
	e, err := r.EntryAt(rev, path)
	return e, err == nil && e.ID != ""
}

// EntryAt is TreeEntry for places where "not there" must not be confused with
// "git could not run". The entry is zero when there is none.
func (r *Repo) EntryAt(rev, path string) (Entry, error) {
	if rev == "" {
		return Entry{}, nil
	}
	out, err := r.RunOpt(Opt{Env: []string{"GIT_LITERAL_PATHSPECS=1"}}, "ls-tree", "-z", "--full-tree", rev, "--", path)
	if err != nil {
		return Entry{}, err
	}
	for _, rec := range strings.Split(out, "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok || p != path {
			continue
		}
		f := strings.Fields(meta)
		if len(f) == 3 && (f[1] == "blob" || f[1] == "commit") {
			return Entry{f[0], f[2]}, nil
		}
	}
	return Entry{}, nil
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
