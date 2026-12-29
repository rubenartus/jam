package app

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"charm.land/huh/v2"

	"jam/internal/gitx"
	"jam/internal/hub"
)

func isURL(s string) bool {
	return strings.Contains(s, "://") || strings.HasSuffix(s, ".git") || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") ||
		strings.Contains(s, ":") && strings.Contains(s, "@")
}

func emptyDir(p string) bool {
	es, err := os.ReadDir(p)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	for _, e := range es {
		if e.Name() != ".DS_Store" {
			return false
		}
	}
	return true
}

func netErr(err error, u string) error {
	s := err.Error()
	low := strings.ToLower(s)
	hint := ""
	switch {
	case strings.Contains(low, "permission denied (publickey") || strings.Contains(low, "host key verification"):
		hint = "This computer has no SSH access to that server yet. For GitHub the easiest way is: gh auth login, then gh auth setup-git, and use the https:// address."
	case strings.Contains(low, "could not read username") || strings.Contains(low, "authentication failed") || strings.Contains(low, "terminal prompts disabled"):
		hint = "Git is not signed in to that server. For GitHub: gh auth login, then gh auth setup-git."
	case strings.Contains(low, "not found") || strings.Contains(low, "does not appear to be a git repository"):
		hint = "The address may be wrong, or this account has no access to it."
	case strings.Contains(low, "could not resolve") || strings.Contains(low, "timed out") || strings.Contains(low, "unable to access"):
		hint = "The server could not be reached. Is this computer online?"
	}
	return fmt.Errorf("could not reach %s: %s\n%s", redact(u), first(strings.TrimPrefix(s, "git ls-remote: ")), hint)
}

type startOpts struct {
	url, dir, name, branch string
	noHooks, noGodot       bool
	poll                   float64
	foreground             bool
	claude                 *bool // asked before: may Claude Code use jam?
}

func start(o startOpts) error {
	if err := gitx.CheckVersion(); err != nil {
		return err
	}
	if err := gitx.CheckAddress(o.url); err != nil {
		return err
	}
	quiet := interruptible()
	defer func() {
		if ending.Load() {
			select {} // the last words are being said
		}
		quiet()
	}()
	dir := o.dir
	if dir == "" {
		dir = "."
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(o.url); o.url != "" && err == nil && fi.IsDir() {
		if o.url, err = filepath.Abs(o.url); err != nil {
			return err
		}
	}
	r, err := gitx.Open(dir)
	if err != nil {
		if o.url != "" {
			if _, err := gitx.Exec("", gitx.Opt{Timeout: time.Minute}, "ls-remote", "--heads", "--", o.url); err != nil {
				return netErr(err, o.url)
			}
		}
		if o.url != "" && emptyDir(dir) {
			if !looks {
				say("Copying the project into %s ...", dir)
			}
			_ = os.Remove(filepath.Join(dir, ".DS_Store"))
			if err := step("Copying the project into "+plain(dir), func() error {
				// Without --no-local git copies the files of a shared folder one by
				// one, and stops when somebody pushes in that moment.
				_, err := gitx.Exec("", gitx.Opt{Timeout: 30 * time.Minute}, "clone", "--quiet", "--no-local", "--", o.url, dir)
				return err
			}); err != nil {
				return err
			}
		} else {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			if home, _ := os.UserHomeDir(); dir == home || dir == "/" {
				return errors.New("this is not a project folder. Go into the folder of your game first")
			}
			if _, err := gitx.Exec(dir, gitx.Opt{}, "init", "--quiet", "-b", "main"); err != nil {
				return err
			}
			if o.url != "" {
				if _, err := gitx.Exec(dir, gitx.Opt{}, "remote", "add", "--", "origin", o.url); err != nil {
					return err
				}
			}
		}
		if r, err = gitx.Open(dir); err != nil {
			return err
		}
	}
	cfg, err := loadConfig(r)
	fresh := errors.Is(err, errNotSetUp)
	if err != nil && !fresh {
		return err
	}
	if fresh {
		cfg = Config{PeerID: randomID(6), Branch: o.branch, Godot: true}
	} else if o.branch != "" && o.branch != cfg.Branch {
		return fmt.Errorf("this folder already uses the branch %q", cfg.Branch)
	}
	if x, ok := client(r); ok { // already running: settings may still change
		_, gone := os.Stat(x.run.Root)
		if o.url == "" && o.name == "" && !older(x.run.Version, Version) && gone == nil { // an old program must not turn back the clock
			if !looks {
				say("jam is already running here.")
			}
			_, _ = x.print(Req{Cmd: "status"})
			return nil
		}
		if err := stopDaemon(r); err != nil {
			return err
		}
	}
	// The shared address.
	remote := cfg.Remote
	if remote == "" {
		remote = "origin"
	}
	have := r.Config("remote." + remote + ".url")
	switch {
	case o.url != "" && have == "":
		if _, err := r.Run("remote", "add", "--", remote, o.url); err != nil {
			return err
		}
	case o.url != "" && have != o.url && strings.TrimSuffix(strings.TrimSuffix(have, "/"), ".git") != strings.TrimSuffix(strings.TrimSuffix(o.url, "/"), ".git"):
		return fmt.Errorf("this project already uses %s. To change it: git remote set-url %s %s, then jam", redact(have), remote, redact(o.url))
	}
	if r.Config("remote."+remote+".url") == "" {
		remote = ""
	}
	if fresh {
		used, who := "", ""
		_ = glance("Looking who is here", func() error { used, who = branchInUse(r, remote); return nil })
		if o.branch == "" && used != "" {
			o.branch = used
			if used != "jam" {
				say("Using the branch %s, like %s.", used, who)
			}
		} else if o.branch == "" && terminal(os.Stdin) && terminal(os.Stdout) {
			if o.branch = askBranch(os.Stdin, os.Stdout, "", "", mainBranch(r, remote)); o.branch == "" {
				say("Nothing was started.")
				return nil
			}
		}
		if o.branch == "" {
			o.branch = "jam"
		}
		if !validBranch(o.branch) {
			return fmt.Errorf("%q cannot be the name of a branch", o.branch)
		}
		if used != "" && used != o.branch {
			say("Careful: %s uses the branch %s. Files are only shared between people on the same branch.", who, used)
		}
		cfg.Branch = o.branch
	}
	if u := r.Config("remote." + remote + ".url"); remote != "" && u != "" {
		cfg.Remote = remote
		if err := step("Connecting to "+plain(redact(u)), func() error { return joinBranch(r, &cfg, u, fresh) }); err != nil {
			return err
		}
	} else {
		cfg.Remote = ""
		if err := localBranch(r, cfg.Branch); err != nil {
			return err
		}
	}
	// Who is this?
	if o.name != "" {
		cfg.Human = hub.Slug(o.name)
	}
	if cfg.Human == "" {
		for _, n := range []string{firstWord(r.Config("user.name")), os.Getenv("USER"), "player"} {
			if cfg.Human = hub.Slug(n); cfg.Human != "" && cfg.Human != "root" {
				break
			}
		}
	}
	if cfg.Human == "all" || cfg.Human == "lead" || cfg.Human == "terminal" {
		return fmt.Errorf("%q cannot be used as a name", cfg.Human)
	}
	if taken := humansOnRemote(r, cfg); fresh || o.name != "" {
		base := cfg.Human
		if taken[base] {
			cfg.Human = hub.FreeName(base, taken)
		}
		if cfg.Human != base {
			say("Someone here is already called %s, so you are %s. Choose another name with: jam --name NAME", base, cfg.Human)
		}
	}
	if o.noGodot {
		cfg.Godot = false
	}
	if o.poll > 0 {
		cfg.Poll = o.poll
	}
	cfg.Auto = true
	if err := cfg.save(r); err != nil {
		return err
	}
	if err := ignoreLocally(r, "/.jam/local/", ".DS_Store", ".*.jam-*", ".godot/"); err != nil {
		return err
	}
	if d, err := behind(r.Root, ".jam/widgets", nil); err != nil {
		return err
	} else if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	var hooked []string
	if !o.noHooks {
		for _, k := range []string{"claude", "codex"} {
			if !present(k) {
				continue
			}
			if err := setupAgent(r, k); err != nil {
				say("Hooks for %s were not installed: %v", k, err)
				continue
			}
			hooked = append(hooked, map[string]string{"claude": "Claude Code", "codex": "Codex"}[k])
			if k == "claude" && fresh && !claudeAllowed(r) && (o.claude != nil || looks && terminal(os.Stdin)) {
				yes := true
				if o.claude != nil {
					yes = *o.claude
				} else if err := fill(huh.NewGroup(claudeQuestion(&yes))); err != nil {
					yes = false
				}
				if !yes {
					say("Later: jam setup claude --allow")
				} else if err := allowClaude(r); err != nil {
					say("That did not work: %v", err)
				}
			} else if k == "claude" && fresh && !claudeAllowed(r) && terminal(os.Stdin) && terminal(os.Stdout) {
				fmt.Print("May Claude Code use jam here without asking you each time? It covers messages, claims,\nconflicts, history and the like, not starting programs or changing settings. [Y/n] ")
				l, err := bufio.NewReader(os.Stdin).ReadString('\n')
				if l = strings.ToLower(strings.TrimSpace(l)); err == nil && (l == "" || l == "y" || l == "yes" || l == "j" || l == "ja") {
					if err := allowClaude(r); err != nil {
						say("That did not work: %v", err)
					}
				} else {
					say("Later: jam setup claude --allow")
				}
			}
		}
		if present("opencode") {
			if err := setupOpenCode(r, false); err != nil {
				say("OpenCode was not connected: %v", err)
			} else {
				hooked = append(hooked, "OpenCode")
			}
		}
		for _, k := range []string{"gemini", "cursor"} {
			if !present(k) {
				continue
			}
			if err := setupMCP(r, k, false); err != nil {
				say("%s was not connected: %v", k, err)
				continue
			}
			hooked = append(hooked, map[string]string{"gemini": "Gemini CLI", "cursor": "Cursor"}[k])
		}
	}
	if cfg.Godot {
		if m := ensureGodot(r.Root); m != "" {
			say("%s", strings.ToUpper(m[:1])+m[1:]+".")
		}
	}
	if o.foreground {
		quiet() // the background process has its own way to stop
		return runDaemon(r)
	}
	if err := step("Starting in the background", func() error { return spawnDaemon(r) }); err != nil {
		return err
	}
	x, ok := client(r)
	if !ok {
		return errors.New("jam started but does not answer. See: jam logs")
	}
	// The first sync may be large; wait for it so that "started" means started.
	var res Res
	if err := step("Syncing for the first time", func() (err error) {
		res, err = x.call(Req{Cmd: "sync"})
		return err
	}); err != nil {
		return err
	}
	if looks {
		started(r, cfg, x.run.Port, res.Text, hooked, fresh)
		return nil
	}
	say("")
	say("jam is running. You are %s.", cfg.Human)
	say("Sync:      %s", res.Text)
	say("Dashboard: http://localhost:%d", x.run.Port)
	if cfg.Remote == "" {
		say("\nNobody can join yet, because this project has no shared git address. Create an empty repository (for example: gh repo create NAME --private), then run: jam ADDRESS")
	} else if fresh {
		say("\nOthers join with: jam %s", redact(r.Config("remote."+cfg.Remote+".url")))
	}
	if len(hooked) > 0 {
		say("Connected to %s. Sessions that were already open need a restart to notice.", strings.Join(hooked, " and "))
		if containsStr(hooked, "Codex") {
			say("Codex asks once whether to trust these hooks: open /hooks there.")
		}
	} else if !o.noHooks {
		say("No known agent program found. For any program that supports MCP: jam setup mcp")
	}
	return nil
}

var ending atomic.Bool

// interruptible makes Ctrl-C end the first start at any point: with the gits
// it started, and so that the same command works again. It returns how to
// stop listening.
func interruptible() func() {
	stop := make(chan struct{})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for {
			select {
			case s := <-sig:
				if end := filling.Load(); end != nil { // the form tidies the screen first
					(*end)()
					continue
				}
				ending.Store(true)
				gitx.Abort()
				if looks {
					fmt.Print("\r\x1b[K")
				}
				fmt.Fprintln(os.Stderr, "jam: interrupted. To go on, run the same command again.")
				os.Exit(128 + int(s.(syscall.Signal)))
			case <-stop:
				return
			}
		}
	}()
	return sync.OnceFunc(func() { signal.Stop(sig); close(stop) })
}

func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

func validBranch(b string) bool {
	_, err := gitx.Exec("", gitx.Opt{}, "check-ref-format", "--branch", b)
	return err == nil && !strings.HasPrefix(b, "@")
}

// mainBranch is where milestones and the result go.
func mainBranch(r *gitx.Repo, remote string) string {
	if remote != "" {
		if h, err := r.Line("symbolic-ref", "-q", "--short", "refs/remotes/"+remote+"/HEAD"); err == nil {
			// The server may have made the jam its main branch, if that came first.
			h = strings.TrimPrefix(h, remote+"/")
			if c, err := loadConfig(r); h != "" && h != "jam" && (err != nil || h != c.Branch) {
				return h
			}
		}
	}
	for _, b := range []string{"main", "master"} {
		if r.Rev("refs/heads/"+b) != "" || remote != "" && r.Rev("refs/remotes/"+remote+"/"+b) != "" {
			return b
		}
	}
	return "main"
}

// branchInUse finds the branch the others already share, and one of them.
func branchInUse(r *gitx.Repo, remote string) (string, string) {
	if remote == "" {
		return "", ""
	}
	if _, err := r.RunOpt(gitx.Opt{Network: true, Timeout: time.Minute}, "fetch", "--quiet", "--prune", "--no-tags", "--no-write-fetch-head", remote, "+refs/jam/peers/*:refs/jam/peers/*"); err != nil {
		return "", ""
	}
	out, _ := r.Run("for-each-ref", "--format=%(objectname)", "refs/jam/peers/")
	branch, who, last := "", "", int64(-1)
	for _, id := range strings.Fields(out) {
		b, err := r.PeerState(id)
		if err != nil {
			continue
		}
		var p hub.Peer
		if json.Unmarshal([]byte(b), &p) != nil || p.Sent <= last {
			continue
		}
		branch, who, last = orStr(p.Branch, "jam"), p.Human, p.Sent
	}
	if !validBranch(orStr(branch, "jam")) { // it came from outside
		return "", ""
	}
	return branch, hub.Slug(who) // it came from outside, too
}

// askBranch explains what is going to happen and asks where. No answer means
// that the human does not want to start.
func askBranch(in, out *os.File, used, who, main string) string {
	def := orStr(used, "jam")
	fmt.Fprintf(out, `
While you work, jam saves everything on one branch by itself. That branch gets
many small automatic commits. Your other branches stay as they are.
For a clean commit on %s, use:  jam milestone "Jumping works"

`, main)
	if used != "" {
		fmt.Fprintf(out, "%s already uses the branch %s. Take the same one to work together.\n", who, used)
	}
	rd := bufio.NewReader(in)
	sure := ""
	for {
		fmt.Fprintf(out, "Branch for the jam (Enter = %s, n = cancel): ", def)
		l, err := rd.ReadString('\n')
		l = strings.TrimSpace(l)
		switch {
		case err != nil || strings.EqualFold(l, "n") || strings.EqualFold(l, "no"):
			return ""
		case l == "" || strings.EqualFold(l, "y") || strings.EqualFold(l, "yes"):
			return def
		case !validBranch(l):
			fmt.Fprintf(out, "%q cannot be the name of a branch.\n", l)
		case l == main && l != sure && l != used:
			sure = l
			fmt.Fprintf(out, "Then all the automatic commits land on %s, and milestones need another branch (--onto). Type %s again if you want that.\n", l, l)
		default:
			return l
		}
	}
}

func localBranch(r *gitx.Repo, branch string) error {
	head, _ := r.Line("symbolic-ref", "-q", "HEAD")
	ref := "refs/heads/" + branch
	if at := usedElsewhere(r, ref); at != "" {
		return fmt.Errorf("the branch %s is already used by another working folder of this repository: %s. Two folders on one branch would undo each other's work. Make a clone instead: git clone ADDRESS another-folder, then run jam there", branch, at)
	}
	if head == ref {
		return nil
	}
	cur := r.Rev("HEAD")
	mine := r.Rev(ref)
	if mine != "" && mine != cur {
		if out, err := r.Run("status", "--porcelain", "--untracked-files=no"); err != nil || strings.TrimSpace(out) != "" {
			return fmt.Errorf("you have uncommitted changes on %s, and the branch %q already exists with other content. Commit them first, then run jam again", strings.TrimPrefix(head, "refs/heads/"), branch)
		}
		if p := inTheWay(r, cur, mine); p != "" {
			return fmt.Errorf("the branch %q has %s, and in this folder there is something else with that name, which git does not know. Move it away first, then run jam again", branch, p)
		}
		_, err := r.Run("checkout", "--quiet", branch, "--")
		return err
	}
	if cur != "" && mine == "" {
		if _, err := r.Run("update-ref", ref, cur); err != nil {
			return err
		}
	}
	// Same commit, so only the name changes; uncommitted work stays as it is.
	_, err := r.Run("symbolic-ref", "-m", "jam: start", "HEAD", ref)
	return err
}

// inTheWay finds something in this folder that git would destroy without a word
// to make room for a shared file, because it is ignored. The background
// process keeps such things.
func inTheWay(r *gitx.Repo, from, to string) string {
	ch, err := r.Diff(from, to)
	if err != nil {
		return "a file"
	}
	for _, c := range ch {
		if c.Status != "A" {
			continue
		}
		for i := 0; i <= len(c.Path); i++ {
			if i < len(c.Path) && c.Path[i] != '/' {
				continue
			}
			p := c.Path[:i]
			fi, err := os.Lstat(filepath.Join(r.Root, p))
			if err != nil {
				break
			}
			if i == len(c.Path) || !fi.IsDir() {
				if out, err := r.Run("--literal-pathspecs", "ls-files", "--others", "-z", "--", p); err != nil || out != "" {
					return p
				}
				break
			}
		}
		if p := strings.ToLower(c.Path); p == ".jam" || p == ".jam/local" {
			return c.Path
		}
	}
	return ""
}

// usedElsewhere finds another git worktree that is on the same branch.
func usedElsewhere(r *gitx.Repo, ref string) string {
	out, err := r.Run("worktree", "list", "--porcelain")
	if err != nil {
		return ""
	}
	here, _ := filepath.EvalSymlinks(r.Root)
	for _, b := range strings.Split(out, "\n\n") {
		dir := ""
		for _, l := range strings.Split(b, "\n") {
			if p, ok := strings.CutPrefix(l, "worktree "); ok {
				dir, _ = filepath.EvalSymlinks(p)
			}
			if l == "branch "+ref && dir != "" && dir != here {
				return dir
			}
		}
	}
	return ""
}

func joinBranch(r *gitx.Repo, cfg *Config, u string, fresh bool) error {
	out, err := r.RunOpt(gitx.Opt{Network: true, Timeout: time.Minute}, "ls-remote", "--heads", cfg.Remote)
	if err != nil {
		if fresh {
			return netErr(err, u)
		}
		say("The shared address cannot be reached right now; starting offline.")
		return localBranch(r, cfg.Branch)
	}
	shared := strings.Contains(out, "\trefs/heads/"+cfg.Branch+"\n")
	if !shared {
		return localBranch(r, cfg.Branch)
	}
	track := "refs/jam/remote/" + cfg.Branch
	if _, err := r.RunOpt(gitx.Opt{Network: true, Timeout: 30 * time.Minute}, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", cfg.Remote, "+refs/heads/"+cfg.Branch+":"+track); err != nil {
		return err
	}
	theirs := r.Rev(track)
	head := r.Rev("HEAD")
	if head == "" {
		files, _ := r.Run("ls-files", "--others", "--exclude-standard")
		if strings.TrimSpace(files) != "" && fresh {
			return fmt.Errorf("this folder has files of its own, and %s already holds a project. Join in an empty folder instead:\n  mkdir my-game && cd my-game && jam %s", redact(u), redact(u))
		}
		return localBranch(r, cfg.Branch)
	}
	if _, err := r.Run("merge-base", head, theirs); err != nil {
		return fmt.Errorf("the project in this folder and the one at %s have nothing in common. Join in an empty folder instead:\n  mkdir my-game && cd my-game && jam %s", redact(u), redact(u))
	}
	mine := r.Rev("refs/heads/" + cfg.Branch)
	on, _ := r.Line("symbolic-ref", "-q", "HEAD")
	if mine == "" && on != "refs/heads/"+cfg.Branch {
		if s, _ := r.Run("status", "--porcelain", "--untracked-files=no"); strings.TrimSpace(s) == "" && r.IsAncestor(head, theirs) && inTheWay(r, head, theirs) == "" {
			// Nothing of our own here: take the shared state right away.
			_, err := r.Run("checkout", "--quiet", "-b", cfg.Branch, theirs, "--")
			if err == nil {
				return nil
			}
		}
	}
	return localBranch(r, cfg.Branch)
}

func humansOnRemote(r *gitx.Repo, cfg Config) map[string]bool {
	m := map[string]bool{}
	if cfg.Remote == "" {
		return m
	}
	if _, err := r.RunOpt(gitx.Opt{Network: true, Timeout: time.Minute}, "fetch", "--quiet", "--prune", "--no-tags", "--no-write-fetch-head", cfg.Remote, "+refs/jam/peers/*:refs/jam/peers/*"); err != nil {
		return m
	}
	out, _ := r.Run("for-each-ref", "--format=%(refname) %(objectname)", "refs/jam/peers/")
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		ref, id, ok := strings.Cut(l, " ")
		if !ok || strings.HasSuffix(ref, "/"+cfg.PeerID) {
			continue
		}
		if b, err := r.PeerState(id); err == nil {
			m[jsonField(b, "human")] = true
		}
	}
	return m
}

func logFile(r *gitx.Repo) string { return filepath.Join(r.JamDir, "log.txt") }

// alive reports whether the background process exists, even if it is too busy
// to answer. Only it holds the lock.
func alive(r *gitx.Repo) bool {
	f, err := lockRepo(r)
	if err != nil {
		return errors.Is(err, errAlreadyRunning)
	}
	f.Close()
	return false
}

// launch starts the background process and does not wait for it.
func launch(r *gitx.Repo) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(logFile(r)); err == nil && fi.Size() > 2<<20 {
		_ = os.Rename(logFile(r), logFile(r)+".old")
	}
	lf, err := os.OpenFile(logFile(r), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer lf.Close()
	c := exec.Command(exe, "daemon")
	c.Dir = r.Root
	c.Stdout, c.Stderr = lf, lf
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var env []string
	for _, e := range os.Environ() { // the background process outlives this session
		if !strings.HasPrefix(e, "CLAUDE") && !strings.HasPrefix(e, "JAM_AGENT") {
			env = append(env, e)
		}
	}
	c.Env = env
	return c, c.Start()
}

// relaunch brings jam back after a crash, for a program that cannot wait for
// it. Not more than twice a minute, in case it cannot run.
func relaunch(r *gitx.Repo) {
	mark := filepath.Join(r.JamDir, "relaunch")
	if fi, err := os.Stat(mark); err == nil && time.Since(fi.ModTime()).Abs() < 30*time.Second {
		return
	}
	if os.WriteFile(mark, nil, 0o600) != nil {
		return
	}
	if c, err := launch(r); err == nil {
		_ = c.Process.Release()
	}
}

func spawnDaemon(r *gitx.Repo) error {
	for late := time.Now().Add(8 * time.Second); alive(r); { // just starting, or very busy
		if _, ok := client(r); ok {
			return nil
		}
		if time.Now().After(late) {
			return errors.New("jam runs in the background, but does not answer right now. Try again in a moment. If that does not help: jam stop, then jam start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	c, err := launch(r)
	if err != nil {
		return err
	}
	died := make(chan error, 1)
	go func() { died <- c.Wait() }()
	for i := 0; i < 200; i++ {
		select {
		case <-died:
			if _, ok := client(r); ok {
				return nil // someone else started it at the same moment
			}
			if f, err := lockRepo(r); errors.Is(err, errAlreadyRunning) {
				died = nil // theirs is not ready yet
				continue
			} else if err == nil {
				f.Close()
			}
			b, _ := os.ReadFile(logFile(r))
			ls := strings.Split(strings.TrimSpace(string(b)), "\n")
			return fmt.Errorf("jam could not start: %s", ls[len(ls)-1])
		case <-time.After(50 * time.Millisecond):
		}
		if _, ok := client(r); ok {
			return nil
		}
	}
	return errors.New("jam did not start within 10 seconds. See: jam logs")
}

func stopDaemon(r *gitx.Repo) error {
	x, ok := client(r)
	if !ok {
		y, known := loadRunning(r)
		if !known || !alive(r) {
			return nil
		}
		// It hangs. The lock shows that this number is still its own.
		_ = syscall.Kill(y.PID, syscall.SIGTERM)
		for i := 0; i < 250 && alive(r); i++ { // it may be in the middle of a sync
			time.Sleep(100 * time.Millisecond)
		}
		if alive(r) {
			_ = syscall.Kill(y.PID, syscall.SIGKILL)
		}
		for i := 0; i < 20 && alive(r); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		return nil
	}
	_, _ = x.call(Req{Cmd: "shutdown"})
	for i := 0; i < 250; i++ {
		if f, err := lockRepo(r); err == nil {
			f.Close()
			return nil
		}
		if y, ok := loadRunning(r); ok && y.PID != x.run.PID {
			return nil // somebody has started a new one already
		}
		time.Sleep(100 * time.Millisecond)
	}
	if p, err := os.FindProcess(x.run.PID); err == nil {
		_ = p.Kill()
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}

func openBrowser(u string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", u).Run()
	}
	return exec.Command("xdg-open", u).Run()
}
