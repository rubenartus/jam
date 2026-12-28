package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"jam/internal/gitx"
	"jam/internal/hub"
)

type Client struct {
	run Running
	r   *gitx.Repo
	hc  *http.Client
}

func client(r *gitx.Repo) (*Client, bool) {
	x, ok := loadRunning(r)
	if !ok {
		return nil, false
	}
	c := &Client{run: x, r: r, hc: &http.Client{}}
	b, err := c.post("/api/run", Req{Cmd: "ping"}, 3*time.Second)
	if err != nil {
		return nil, false
	}
	var res Res
	return c, json.Unmarshal(b, &res) == nil && res.OK
}

func (c *Client) post(p string, v any, timeout time.Duration) ([]byte, error) {
	return c.postCtx(context.Background(), p, v, timeout)
}

func (c *Client) postCtx(ctx context.Context, p string, v any, timeout time.Duration) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	q, err := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf("http://127.0.0.1:%d%s", c.run.Port, p), bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	q.Header.Set("X-Jam-Token", c.run.Token)
	hc := *c.hc
	hc.Timeout = timeout
	hc.Transport = &http.Transport{Proxy: nil, DisableKeepAlives: true}
	res, err := hc.Do(q)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("jam answered %d: %s", res.StatusCode, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (c *Client) call(q Req) (Res, error) {
	var r Res
	b, err := c.post("/api/run", q, 0)
	if err != nil {
		return r, errors.New("the background process went away. Start it again with: jam start")
	}
	return r, json.Unmarshal(b, &r)
}

func (c *Client) print(q Req) (int, error) {
	res, err := c.call(q)
	if err != nil {
		return 1, err
	}
	if looks && show(q, res, c.run.Port) {
		return res.Code, nil
	}
	if looks {
		generic(orStr(res.Text, "Done."))
		return res.Code, nil
	}
	if q.Flags["json"] != "" {
		b, _ := json.MarshalIndent(map[string]any{"ok": res.OK, "text": res.Text, "data": res.Data}, "", "  ")
		fmt.Println(string(b))
	} else {
		w := os.Stdout
		if !res.OK {
			w = os.Stderr
		}
		if res.Text != "" {
			fmt.Fprintln(w, res.Text)
		}
		if res.News != "" {
			fmt.Fprintln(os.Stdout, "\n"+res.News)
		}
	}
	return res.Code, nil
}

func jsonField(b, k string) string {
	var m map[string]any
	if json.Unmarshal([]byte(b), &m) != nil {
		return ""
	}
	s, _ := m[k].(string)
	return s
}

// spec lists the flags of each command; true means the flag takes a value.
var spec = map[string]map[string]bool{
	"start":     {"name": true, "branch": true, "poll": true, "no-hooks": false, "no-godot": false, "foreground": false},
	"join":      {"name": true, "branch": true, "poll": true, "no-hooks": false, "no-godot": false, "foreground": false},
	"stop":      {},
	"status":    {},
	"watch":     {},
	"sync":      {},
	"say":       {"to": true, "re": true, "quiet": false},
	"inbox":     {},
	"wait":      {"timeout": true},
	"idle":      {},
	"mcp":       {"dir": true},
	"run":       {},
	"claim":     {"for": true, "why": true},
	"release":   {},
	"intent":    {},
	"look":      {},
	"conflicts": {"all": false},
	"resolve":   {"take": true, "force": false, "note": true, "quiet": false},
	"ask":       {"options": true, "context": true, "to": true},
	"answer":    {},
	"decide":    {},
	"decisions": {},
	"log":       {},
	"history":   {},
	"restore":   {"deleted": false},
	"pause":     {},
	"resume":    {"allow-deletes": false, "accept-remote": false},
	"dashboard": {"open": false},
	"guide":     {},
	"setup":     {"remove": false, "allow": false},
	"set":       {},
	"doctor":    {},
	"milestone": {"onto": true, "message": true, "without-jam": false},
	"finish":    {"onto": true, "message": true, "push": false, "without-jam": false},
	"logs":      {},
	"version":   {},
	"upgrade":   {"check": false},
	"help":      {},
	"daemon":    {},
}

var short = map[string]string{"m": "message", "t": "to", "o": "options", "f": "for"}

func parseArgs(cmd string, in []string) ([]string, map[string]string, error) {
	sp, ok := spec[cmd]
	if !ok {
		return nil, nil, exitErr{2, fmt.Sprintf("unknown command %q.%s See: jam help", cmd, suggest(cmd))}
	}
	flags := map[string]string{}
	var args []string
	for i := 0; i < len(in); i++ {
		a := in[i]
		if a == "--" {
			args = append(args, in[i+1:]...)
			break
		}
		if len(a) < 2 || a[0] != '-' || strings.Contains(a, " ") {
			args = append(args, a)
			continue
		}
		name, val, has := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "--") && short[name] != "" {
			name = short[name]
		}
		if name == "help" || name == "h" {
			flags["help"] = "1"
			continue
		}
		takes, known := sp[name]
		if name == "as" {
			takes, known = true, true
		}
		if name == "json" {
			known = true
		}
		if !known {
			var l []string
			for k := range sp {
				l = append(l, "--"+k)
			}
			sort.Strings(l)
			return nil, nil, exitErr{2, fmt.Sprintf("jam %s has no option --%s. Possible: %s. Put text that starts with a dash after --", cmd, name, strings.Join(append(l, "--as", "--json"), " "))}
		}
		if !takes {
			flags[name] = "1"
			continue
		}
		if !has {
			if i+1 >= len(in) {
				return nil, nil, exitErr{2, "--" + name + " needs a value"}
			}
			i++
			val = in[i]
		}
		flags[name] = val
	}
	return args, flags, nil
}

func suggest(cmd string) string {
	alias := map[string]string{"message": "say", "send": "say", "msg": "say", "check": "look", "lock": "claim", "unlock": "release", "merge": "resolve", "who": "status", "ls": "status", "vote": "ask", "undo": "restore", "init": "start", "clone": "join", "quit": "stop", "widgets": "guide widgets"}
	if a := alias[cmd]; a != "" {
		return " Did you mean: jam " + a + "?"
	}
	for k := range spec {
		if strings.HasPrefix(k, cmd) || strings.HasPrefix(cmd, k) {
			return " Did you mean: jam " + k + "?"
		}
	}
	return ""
}

// whoAmI names the calling agent, if that can be known.
func whoAmI(flags map[string]string) string {
	if flags["as"] != "" {
		return flags["as"]
	}
	if a := os.Getenv("JAM_AGENT"); a != "" {
		return a
	}
	if s := os.Getenv("CLAUDE_CODE_SESSION_ID"); s != "" {
		return "claude:" + s
	}
	return ""
}

// shorthand lets people leave out "start": jam, jam ADDRESS, jam --name tom.
// A nil result means that there is nothing left to do.
func shorthand(argv []string, in, out *os.File) ([]string, error) {
	if len(argv) > 0 {
		if spec[argv[0]] != nil {
			return argv, nil
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(argv[0], "--"), "=")
		if _, ok := spec["start"][name]; ok && strings.HasPrefix(argv[0], "--") || isURL(argv[0]) {
			return append([]string{"start"}, argv...), nil
		}
		return argv, nil
	}
	r, err := openHere()
	if err == nil {
		if _, ok := client(r); ok {
			if looks && terminal(in) {
				return []string{"watch"}, nil
			}
			return []string{"status"}, nil
		}
	}
	// Programs may only be looking around. Nothing starts because of that.
	if !terminal(in) || !terminal(out) {
		return []string{"help"}, nil
	}
	dir, _ := os.Getwd()
	if err != nil {
		if _, x := os.Stat(filepath.Join(dir, "project.godot")); x != nil {
			return nil, errors.New("there is no project in this folder. Go into your game's folder and run jam there, or copy a shared one: jam GIT-ADDRESS FOLDER. All commands: jam help")
		}
	} else {
		dir = r.Root
		if _, err := loadConfig(r); !errors.Is(err, errNotSetUp) {
			return []string{"start"}, nil // it ran here before
		}
	}
	if looks && terminal(in) {
		if err != nil {
			r = nil
		}
		a, err := welcome(r, dir)
		if errors.Is(err, errCancelled) {
			put("", "  "+sDim.Render("Nothing was changed."), "")
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		asked = a.claude
		l := []string{"start", "--branch", a.branch, "--name", a.name}
		if a.url != "" {
			l = append(l, a.url)
		}
		return l, nil
	}
	with := "only on this computer until you give it a git address"
	if err == nil {
		if u := r.Config("remote.origin.url"); u != "" {
			with = "shared through " + redact(u)
		}
	}
	fmt.Fprintf(out, "Start jam in %s? It will be %s.\n", filepath.Base(dir), with)
	used, who, main := "", "", "main"
	if err == nil {
		remote := ""
		if r.Config("remote.origin.url") != "" {
			remote = "origin"
		}
		used, who = branchInUse(r, remote)
		main = mainBranch(r, remote)
	}
	b := askBranch(in, out, used, who, main)
	if b == "" {
		fmt.Fprintln(out, "Nothing was changed.")
		return nil, nil
	}
	return []string{"start", "--branch", b}, nil
}

// asked holds what the welcome form learned about Claude Code.
var asked *bool

func terminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 && fi.Name() != "null"
}

// Main runs one command and returns the exit code: 0 fine, 1 failed,
// 2 used wrongly, 4 nothing arrived in time or offline.
func Main(argv []string) int {
	looks = rich(map[string]string{})
	complain := func(err error) {
		if errors.Is(err, errCancelled) {
			put("", "  "+sDim.Render("Nothing was changed."), "")
		} else if looks {
			_, _ = lipgloss.Fprintln(os.Stderr, "\n"+hang(cross(lit(plainLines(err.Error()))), 92)+"\n")
		} else {
			fmt.Fprintln(os.Stderr, "jam: "+err.Error())
		}
	}
	argv, err := shorthand(argv, os.Stdin, os.Stdout)
	if err != nil {
		complain(err)
		return 1
	}
	if argv == nil {
		return 0
	}
	cmd := argv[0]
	switch cmd {
	case "-h", "--help":
		cmd = "help"
	case "-v", "--version":
		cmd = "version"
	case "hook":
		return hookMain(argv[1:])
	case "run": // everything after it belongs to the other program
		code, err := runMain(argv[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "jam: "+err.Error())
		}
		return code
	}
	args, flags, err := parseArgs(cmd, argv[1:])
	if err == nil {
		looks = rich(flags)
		if flags["help"] != "" {
			args, cmd = []string{cmd}, "help"
		}
		var code int
		if code, err = dispatch(cmd, args, flags); err == nil {
			return code
		}
	}
	complain(err)
	var x exitErr
	if errors.As(err, &x) {
		return x.code
	}
	return 1
}

func openHere() (*gitx.Repo, error) {
	r, err := gitx.Open(".")
	if err != nil {
		if strings.Contains(err.Error(), "dubious ownership") {
			return nil, err
		}
		return nil, errNotSetUp
	}
	return r, nil
}

func dispatch(cmd string, args []string, flags map[string]string) (int, error) {
	switch cmd {
	case "help":
		return 0, help(args)
	case "guide":
		return 0, guide(args)
	case "version":
		fmt.Println("jam " + Version)
		return 0, nil
	case "upgrade":
		if looks {
			return 0, fancyUpgrade(flags["check"] != "")
		}
		return printed(upgrade(flags["check"] != ""))
	case "start", "join":
		o := startOpts{name: flags["name"], branch: flags["branch"], noHooks: flags["no-hooks"] != "", noGodot: flags["no-godot"] != "", foreground: flags["foreground"] != "", claude: asked}
		if flags["poll"] != "" {
			f, err := strconv.ParseFloat(strings.TrimSuffix(flags["poll"], "s"), 64)
			if err != nil || f < 0.5 {
				return 2, exitErr{2, "--poll is the number of seconds between looks at the server, at least 0.5"}
			}
			o.poll = f
		}
		for _, a := range args {
			switch {
			case o.url == "" && isURL(a):
				o.url = a
			case o.dir == "":
				o.dir = a
			default:
				return 2, exitErr{2, "too many arguments. Use: jam start [git address] [folder]"}
			}
		}
		if cmd == "join" && o.url == "" {
			return 2, exitErr{2, "where to? jam join <git address> [folder]"}
		}
		return 0, start(o)
	}
	if cmd == "mcp" {
		return 0, mcpMain(orStr(flags["dir"], "."), os.Stdin, os.Stdout)
	}
	r, err := openHere()
	if err != nil {
		return 1, err
	}
	switch cmd {
	case "daemon":
		return 0, runDaemon(r)
	case "logs":
		b, err := os.ReadFile(logFile(r))
		if err != nil {
			return 1, errors.New("there is no log yet")
		}
		ls := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(ls) > 60 {
			ls = ls[len(ls)-60:]
		}
		fmt.Println(strings.Join(ls, "\n"))
		return 0, nil
	case "doctor":
		return doctor(r)
	}
	cfg, err := loadConfig(r)
	if err != nil {
		return 1, err
	}
	switch cmd {
	case "stop":
		cfg.Auto = false
		if err := cfg.save(r); err != nil {
			return 1, err
		}
		if _, ok := client(r); !ok {
			printLine("jam was not running.")
			return 0, nil
		}
		if err := stopDaemon(r); err != nil {
			return 1, err
		}
		printLine("jam stopped. Your files stay as they are; start again with: jam start")
		return 0, nil
	case "setup":
		if flags["allow"] != "" {
			if err := allowClaude(r); err != nil {
				return 1, err
			}
			printLine("Claude Code may now run the everyday jam commands in this project without asking.")
			return 0, nil
		}
		return setup(r, args, flags["remove"] != "")
	case "set":
		return set(r, cfg, args)
	case "milestone":
		return printed(milestone(r, cfg, whoAmI(flags), args, flags))
	case "finish":
		return printed(finish(r, cfg, flags))
	}
	c, err := ensure(r, cfg)
	if err != nil {
		if os.Getenv("CODEX_SANDBOX_NETWORK_DISABLED") != "" || os.Getenv("CODEX_SANDBOX") != "" {
			return 1, errors.New("this shell is sandboxed by Codex, so jam cannot be reached from here. Use the MCP tool \"jam\" with the same words as args")
		}
		return 1, err
	}
	if cmd == "dashboard" && flags["open"] != "" {
		if err := openBrowser(fmt.Sprintf("http://localhost:%d", c.run.Port)); err != nil {
			fmt.Fprintln(os.Stderr, "Could not open a browser here.")
		}
	}
	if cmd == "watch" {
		if looks && terminal(os.Stdin) {
			return watch(r, c)
		}
		cmd = "status"
	}
	if looks && terminal(os.Stdin) {
		q, filled, err := ask(c, cmd, args)
		if err != nil {
			return 1, err
		}
		if filled {
			args = q.Args
			for k, v := range q.Flags {
				flags[k] = v
			}
		}
	}
	cwd, _ := os.Getwd()
	return c.print(Req{As: whoAmI(flags), Cwd: cwd, Cmd: cmd, Args: args, Flags: flags})
}

// printLine reports one finished thing.
func printLine(t string) {
	if looks {
		put("  " + yep(lit(t)))
		return
	}
	fmt.Println(t)
}

// note prints a remark between the checks.
func note(t string) {
	if looks {
		w, _ := termSize()
		put(hang(sAmber.Render("!")+" "+lit(t), min(w, 96)))
		return
	}
	fmt.Println("note " + t)
}

// plainLines keeps the lines of a text, but nothing a terminal would obey.
func plainLines(s string) string {
	ls := strings.Split(ansi.Strip(s), "\n")
	for i, l := range ls {
		ls[i] = plain(l)
	}
	return strings.Join(ls, "\n")
}

// older compares version numbers such as 0.9.2 and 0.10.0.
func older(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		n, e1 := strconv.Atoi(x[i])
		m, e2 := strconv.Atoi(y[i])
		if e1 != nil || e2 != nil {
			return a != b
		}
		if n != m {
			return n < m
		}
	}
	return len(x) < len(y)
}

// ensure talks to the background process, and starts it when it should run.
func ensure(r *gitx.Repo, cfg Config) (*Client, error) {
	if c, ok := client(r); ok {
		if !older(c.run.Version, Version) {
			return c, nil // a program from before an update must not turn back the clock
		}
		if err := stopDaemon(r); err != nil { // jam was updated
			return nil, err
		}
	} else if !cfg.Auto {
		return nil, errors.New("jam is stopped here. Start it with: jam start")
	}
	if err := spawnDaemon(r); err != nil {
		return nil, err
	}
	if c, ok := client(r); ok {
		return c, nil
	}
	return nil, errors.New("jam does not answer. See: jam logs")
}

func set(r *gitx.Repo, cfg Config, args []string) (int, error) {
	if len(args) == 0 && looks {
		return settings(r, cfg)
	}
	if len(args) == 0 {
		fmt.Printf("name   %s\npoll   %v   (seconds between looks at the server; 0 = automatic)\ncheck  %s   (command run after changes from others arrive)\nsecrets %v   (share files such as .env)\ngodot  %v\nport   %d\n\nChange with: jam set KEY VALUE. These settings only apply to this computer.\n", cfg.Human, cfg.Poll, orStr(cfg.Check, "none"), cfg.AllowSecrets, cfg.Godot, cfg.Port)
		return 0, nil
	}
	if len(args) < 2 {
		return 2, exitErr{2, "use: jam set KEY VALUE"}
	}
	v := strings.Join(args[1:], " ")
	yes := v == "yes" || v == "true" || v == "on"
	switch args[0] {
	case "check":
		if cfg.Check = v; v == "none" || v == "off" {
			cfg.Check = ""
		}
	case "poll":
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f != 0 && f < 0.5 {
			return 2, exitErr{2, "poll is a number of seconds, at least 0.5, or 0 for automatic"}
		}
		cfg.Poll = f
	case "secrets":
		cfg.AllowSecrets = yes
	case "godot":
		cfg.Godot = yes
	case "port":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1024 || n > 65000 {
			return 2, exitErr{2, "port is a number between 1024 and 65000"}
		}
		cfg.Port = n
	case "name":
		return 2, exitErr{2, "change the name with: jam --name NAME"}
	default:
		return 2, exitErr{2, "there is no setting " + args[0] + ". See: jam set"}
	}
	if err := cfg.save(r); err != nil {
		return 1, err
	}
	if _, ok := client(r); ok {
		if err := stopDaemon(r); err != nil {
			return 1, err
		}
		if err := spawnDaemon(r); err != nil {
			return 1, err
		}
	}
	printLine("Saved.")
	return 0, nil
}

func setup(r *gitx.Repo, args []string, remove bool) (int, error) {
	if len(args) == 0 {
		args = []string{"claude", "codex", "opencode"}
	}
	for _, a := range args {
		var err error
		switch a {
		case "claude", "codex":
			if remove {
				if a == "claude" {
					if err = forbidClaude(r); err != nil {
						return 1, err
					}
				}
				if err = mergeHooks(hookFile(r, a), a, "", true); err == nil && a == "codex" {
					err = setupCodexMCP(r, true)
				}
			} else {
				err = setupAgent(r, a)
			}
		case "opencode":
			err = setupOpenCode(r, remove)
		case "gemini", "cursor":
			err = setupMCP(r, a, remove)
		case "mcp":
			b, _ := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{"jam": mcpEntry(r)}}, "", "  ")
			fmt.Printf("Add this to your agent program's MCP settings (some call the outer key \"servers\" or \"mcp\"):\n\n%s\n\nStart terminal programs with \"jam run PROGRAM\" if you want them to be woken up while idle.\n", b)
			continue
		case "agents-md":
			err = setupAgentsMD(r)
		case "godot":
			if m := ensureGodot(r.Root); m == "" {
				fmt.Println("The Godot plugin is up to date (or there is no project.godot here).")
				continue
			}
		default:
			return 2, exitErr{2, "jam setup claude | codex | opencode | gemini | cursor | mcp | agents-md | godot"}
		}
		if err != nil {
			return 1, err
		}
		if remove {
			printLine(a + ": disconnected")
		} else {
			printLine(a + ": ready. Restart sessions that are already open.")
		}
	}
	return 0, nil
}

func printed(t string, err error) (int, error) {
	if err != nil {
		return 1, err
	}
	if looks {
		told(t)
	} else {
		fmt.Println(t)
	}
	return 0, nil
}

// finishMark notes in a finished commit which state of the jam it holds.
const finishMark = "Jam-State: "

// finishedBefore reports whether commit c is an earlier "jam finish" with
// nothing in it that the jam does not have, so the next one can go on top.
func finishedBefore(r *gitx.Repo, c, branch string) bool {
	msg, err := r.Run("log", "-1", "--format=%B", c)
	if err != nil {
		return false
	}
	i := strings.LastIndex(msg, "\n"+finishMark)
	if i < 0 {
		return false
	}
	from := firstWord(msg[i+1+len(finishMark):])
	if len(from) < 40 || r.Rev(from) == "" || !r.IsAncestor(from, "refs/heads/"+branch) {
		return false
	}
	// Somebody may have amended it. Only .jam may differ (--without-jam).
	diff, err := r.Run("diff", "--name-only", "--no-renames", from, c, "--", ":/", ":(top,exclude).jam")
	return err == nil && strings.TrimSpace(diff) == ""
}

// milestone notes a good state of the game on main while the jam goes on.
// Without a text it lists the earlier ones.
func milestone(r *gitx.Repo, cfg Config, as string, args []string, f map[string]string) (string, error) {
	what := strings.TrimSpace(strings.Join(args, " "))
	if what == "" {
		what = strings.TrimSpace(f["message"])
	}
	if what == "" {
		return milestones(r, cfg, orStr(f["onto"], mainBranch(r, cfg.Remote))), nil
	}
	if !strings.HasPrefix(strings.ToLower(what), "milestone") {
		what = "Milestone: " + what
	}
	g := map[string]string{"onto": f["onto"], "message": what, "without-jam": f["without-jam"]}
	if cfg.Remote != "" {
		g["push"] = "1"
	}
	id, onto, err := result(r, cfg, g)
	if err != nil {
		return "", err
	}
	if id == "" {
		return fmt.Sprintf("Nothing new since the last milestone: %s already has exactly this state.", onto), nil
	}
	if c, err := ensure(r, cfg); err == nil {
		_, _ = c.call(Req{As: as, Cmd: "say", Args: []string{fmt.Sprintf("%s (saved on %s, the jam goes on)", what, onto)}, Flags: map[string]string{"quiet": "1"}})
	}
	return fmt.Sprintf("Saved on %s (%s): %s\nThe jam goes on, nobody has to do anything.", onto, id[:10], what), nil
}

func milestones(r *gitx.Repo, cfg Config, onto string) string {
	ref := "refs/heads/" + onto
	if cfg.Remote != "" {
		_, _ = r.RunOpt(gitx.Opt{Network: true, Timeout: time.Minute}, "fetch", "--quiet", cfg.Remote)
		if up := "refs/remotes/" + cfg.Remote + "/" + onto; r.Rev(up) != "" && (r.Rev(ref) == "" || r.IsAncestor(ref, up)) {
			ref = up
		}
	}
	out, _ := r.Run("log", "--first-parent", "--grep=^"+finishMark, "--date=format:%b %d %H:%M", "--format=%h  %ad  %an  %s", ref)
	if strings.TrimSpace(out) == "" {
		return "No milestones yet. Save one with: jam milestone \"Jumping works\""
	}
	return strings.TrimSpace(out)
}

// finish ends the jam: the result as one clean commit on a normal branch.
func finish(r *gitx.Repo, cfg Config, f map[string]string) (string, error) {
	id, onto, err := result(r, cfg, f)
	if err != nil {
		return "", err
	}
	if id == "" {
		return onto + " already has exactly this state.", nil
	}
	t := fmt.Sprintf("One commit with the whole result is on %s (%s).", onto, id[:10])
	if f["push"] == "" {
		return t + fmt.Sprintf("\nShare it with: git push %s %s", orStr(cfg.Remote, "origin"), onto), nil
	}
	return t + "\nPushed.", nil
}

// result puts the present state of the jam onto a normal branch as one commit.
// It returns no id if that branch already has this state.
func result(r *gitx.Repo, cfg Config, f map[string]string) (string, string, error) {
	onto := orStr(f["onto"], mainBranch(r, cfg.Remote))
	if onto == cfg.Branch {
		return "", onto, exitErr{2, fmt.Sprintf("the jam itself is on %s, so a clean commit needs another branch, for example: --onto stable", onto)}
	}
	if f["push"] != "" && cfg.Remote == "" {
		return "", onto, errors.New("there is no shared git address to push to")
	}
	if c, err := ensure(r, cfg); err == nil {
		if res, err := c.call(Req{Cmd: "sync"}); err == nil && !res.OK && res.Code != 4 {
			return "", onto, errors.New("not in sync: " + res.Text)
		}
		if res, err := c.call(Req{Cmd: "conflicts"}); err == nil && !strings.HasPrefix(res.Text, "No open") {
			return "", onto, errors.New("there are open conflicts. Resolve them first: jam conflicts")
		}
	}
	from := r.Rev("refs/heads/" + cfg.Branch)
	tree := r.Rev(from + "^{tree}")
	if from == "" || tree == "" {
		return "", onto, errors.New("there is nothing to save yet")
	}
	if f["without-jam"] != "" {
		idx := filepath.Join(r.JamDir, "index.finish")
		defer os.Remove(idx)
		o := gitx.Opt{Env: []string{"GIT_INDEX_FILE=" + idx}}
		if _, err := r.RunOpt(o, "read-tree", tree); err != nil {
			return "", onto, err
		}
		if _, err := r.RunOpt(o, "rm", "-r", "-q", "--cached", "--ignore-unmatch", ".jam"); err != nil {
			return "", onto, err
		}
		t, err := r.RunOpt(o, "write-tree")
		if err != nil {
			return "", onto, err
		}
		tree = strings.TrimSpace(t)
	}
	name, mail := orStr(r.Config("user.name"), cfg.Human), orStr(r.Config("user.email"), "jam@localhost")
	who := []string{"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + mail, "GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + mail}
	ref, upRef := "refs/heads/"+onto, "refs/remotes/"+cfg.Remote+"/"+onto
	for try := 1; ; try++ {
		if cfg.Remote != "" {
			_, _ = r.RunOpt(gitx.Opt{Network: true, Timeout: 2 * time.Minute}, "fetch", "--quiet", cfg.Remote)
		}
		parent, up := r.Rev(ref), ""
		if cfg.Remote != "" {
			up = r.Rev(upRef)
		}
		// The shared branch counts. Ours only if it has more than that, and
		// more than an own earlier result the others never got to see.
		if up != "" && (parent == "" || r.IsAncestor(parent, up) || !r.IsAncestor(up, parent) && finishedBefore(r, parent, cfg.Branch)) {
			parent = up
		}
		if parent != "" && r.Rev(parent+"^{tree}") == tree && (f["push"] == "" || parent == up) {
			return "", onto, nil
		}
		if parent != "" && !r.IsAncestor(parent, "refs/heads/"+cfg.Branch) && !finishedBefore(r, parent, cfg.Branch) {
			return "", onto, fmt.Errorf("%s has commits that never came into the jam, and this would undo them. Bring them in first: git merge %s (on the %s branch), then try again", onto, onto, cfg.Branch)
		}
		args := []string{"commit-tree", tree, "-m", orStr(f["message"], "Result of the jam"), "-m", finishMark + from}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		id, err := r.RunOpt(gitx.Opt{Env: who}, args...)
		if err != nil {
			return "", onto, err
		}
		id = strings.TrimSpace(id)
		if f["push"] != "" { // first, so that a failure leaves nothing half done here
			if _, err := r.RunOpt(gitx.Opt{Network: true, Timeout: 10 * time.Minute}, "push", "--quiet", cfg.Remote, id+":"+ref); err != nil {
				_, _ = r.RunOpt(gitx.Opt{Network: true, Timeout: 2 * time.Minute}, "fetch", "--quiet", cfg.Remote)
				if try < 4 && r.Rev(upRef) != up {
					continue // somebody else was faster: go on top of theirs
				}
				return "", onto, fmt.Errorf("could not push to %s, so nothing was saved there: %w", onto, err)
			}
		}
		if _, err := r.Run("update-ref", "-m", "jam", ref, id); err != nil {
			return "", onto, err
		}
		return id, onto, nil
	}
}

func doctor(r *gitx.Repo) (int, error) {
	bad := 0
	if looks {
		put("", "  "+title("Checkup", ""), "")
	}
	line := func(ok bool, f string, a ...any) {
		m := "ok   "
		if !ok {
			m = "FIX  "
			bad++
		}
		t := fmt.Sprintf(f, a...)
		if looks {
			w, _ := termSize()
			if t = lit(plainLines(t)); ok {
				t = yep(t)
			} else {
				t = cross(t)
			}
			put(hang(t, min(w, 96)))
			return
		}
		fmt.Println(m + t)
	}
	v, _ := gitx.Exec("", gitx.Opt{}, "version")
	if err := gitx.CheckVersion(); err != nil {
		line(false, "%v", err)
	} else {
		line(true, "%s", strings.TrimSpace(v))
	}
	cfg, err := loadConfig(r)
	if err != nil {
		line(false, "%v", err)
		return 1, nil
	}
	line(true, "you are %s, shared branch %q", cfg.Human, cfg.Branch)
	head, _ := r.Line("symbolic-ref", "-q", "HEAD")
	line(head == "refs/heads/"+cfg.Branch, "this folder is on %s", orStr(strings.TrimPrefix(head, "refs/heads/"), "no branch"))
	if cfg.Remote == "" {
		line(false, "no shared git address. Others cannot join until: jam ADDRESS")
	} else {
		t := time.Now()
		if _, err := r.RunOpt(gitx.Opt{Network: true, Timeout: 40 * time.Second}, "ls-remote", "--heads", cfg.Remote); err != nil {
			line(false, "%v", netErr(err, r.Config("remote."+cfg.Remote+".url")))
		} else {
			line(true, "%s answers in %d ms", redact(r.Config("remote."+cfg.Remote+".url")), time.Since(t).Milliseconds())
			if h := r.Rev("HEAD"); h != "" {
				_, err := r.RunOpt(gitx.Opt{Network: true, Timeout: 40 * time.Second}, "push", "--dry-run", "--no-verify", cfg.Remote, h+":refs/jam/doctor")
				if err != nil {
					line(false, "this account may not upload: %s", first(err.Error()))
				} else {
					line(true, "uploading is allowed")
				}
			}
		}
	}
	c, up := client(r)
	if up {
		line(c.run.Version == Version, "background process runs (version %s)", c.run.Version)
		res, err := c.call(Req{Cmd: "status"})
		if err == nil {
			l := first(res.Text)
			line(strings.HasPrefix(l, "Sync: in sync") || strings.HasPrefix(l, "Sync: starting") || strings.HasPrefix(l, "Sync: recording"), "%s", l)
		}
	} else {
		line(false, "background process is not running: jam start")
	}
	any := false
	for _, k := range []string{"claude", "codex"} {
		b, err := os.ReadFile(hookFile(r, k))
		if err == nil && strings.Contains(string(b), " hook "+k+" event") {
			any = true
			line(json.Valid(b), "%s hooks are installed", k)
			if k == "claude" && !claudeAllowed(r) {
				note("Claude Code asks (or refuses, depending on your settings) before it runs jam commands. To allow them here: jam setup claude --allow")
			}
			if i := strings.Index(string(b), " hook "+k+" event"); i > 0 {
				p := string(b)[:i]
				p = strings.Trim(p[strings.LastIndex(p, `"`)+1:], "'")
				if _, err := os.Stat(p); err != nil {
					line(false, "the %s hooks point to %s, which does not exist any more: jam setup %s", k, p, k)
				}
			}
		} else if present(k) {
			line(false, "%s is installed, but not connected: jam setup %s", k, k)
		}
	}
	if b, err := os.ReadFile(openCodeFile(r)); err == nil {
		any = true
		want, _ := openCodePlugin()
		line(string(b) == want, "opencode plugin is installed and current (if not: jam setup opencode)")
	} else if present("opencode") {
		line(false, "opencode is installed, but not connected: jam setup opencode")
	}
	if !any && !present("claude") && !present("codex") && !present("opencode") {
		line(true, "no Claude Code, Codex or OpenCode here; for other agents: jam setup agents-md")
	}
	if g := findGodot(r.Root); g != "-" {
		b, _ := os.ReadFile(filepath.Join(r.Root, g, "project.godot"))
		line(strings.Contains(string(b), pluginRes), "Godot plugin is enabled in %s", filepath.Join(g, "project.godot"))
	}
	if bad > 0 {
		if looks {
			put("", "  "+sAmber.Bold(true).Render(fmt.Sprintf("%d thing(s) to fix", bad)), "")
			return 1, nil
		}
		fmt.Printf("\n%d thing(s) to fix.\n", bad)
		return 1, nil
	}
	if looks {
		put("", "  "+sGreen.Bold(true).Render("All good"), "")
		return 0, nil
	}
	fmt.Println("\nAll good.")
	return 0, nil
}

// hookMain is called by agent programs. Whatever goes wrong, it must never
// get in the agent's way: silence and exit code 0 mean "carry on".
func hookMain(a []string) int {
	if len(a) < 2 || a[0] != "claude" && a[0] != "codex" && a[0] != "opencode" {
		return 0
	}
	kind, what := a[0], a[1]
	in, err := io.ReadAll(io.LimitReader(bufio.NewReader(os.Stdin), 16<<20))
	if err != nil {
		return 0
	}
	var h struct {
		Event   string `json:"hook_event_name"`
		Session string `json:"session_id"`
		Cwd     string `json:"cwd"`
	}
	if json.Unmarshal(in, &h) != nil || h.Session == "" {
		return 0
	}
	dir := os.Getenv("CLAUDE_PROJECT_DIR")
	if dir == "" || kind != "claude" {
		dir = h.Cwd
	}
	r, err := gitx.Open(dir)
	if err != nil {
		return 0
	}
	cfg, err := loadConfig(r)
	if err != nil {
		return 0
	}
	if what == "wake" {
		// "claude -p" and the SDK end after one answer, but would wait for this
		// hook first. Only sessions that stay open can be woken.
		if e := os.Getenv("CLAUDE_CODE_ENTRYPOINT"); strings.HasPrefix(e, "sdk") {
			return 0
		}
		return wakeMain(r, kind+":"+h.Session)
	}
	c, ok := client(r)
	if !ok || older(c.run.Version, Version) {
		if !cfg.Auto || h.Event != "SessionStart" && h.Event != "UserPromptSubmit" {
			return 0
		}
		if c, err = ensure(r, cfg); err != nil {
			return 0
		}
	}
	q := HookReq{Kind: kind, Input: in}
	if kind == "codex" {
		if p := parentProgram("codex"); p != "" {
			q.Waker = &hub.Waker{Bin: p, Path: os.Getenv("PATH"), Home: os.Getenv("CODEX_HOME")}
		}
	}
	b, err := c.post("/api/hook", q, 8*time.Second)
	if err != nil {
		return 0
	}
	var res HookRes
	if json.Unmarshal(b, &res) != nil {
		return 0
	}
	if h.Event == "SessionStart" && res.Agent != "" {
		if f := os.Getenv("CLAUDE_ENV_FILE"); f != "" {
			if o, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				fmt.Fprintf(o, "export JAM_AGENT=%s\n", shellQuote(res.Agent))
				_ = o.Close()
			}
		}
	}
	if res.Out != "" {
		fmt.Println(res.Out)
	}
	return 0
}

// wakeMain waits in the background while the agent is idle. Exit code 2 wakes
// it, with the news on stderr.
func wakeMain(r *gitx.Repo, key string) int {
	parent := os.Getppid()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	type ans struct {
		b   []byte
		err error
	}
	missing := 0
	for {
		c, ok := client(r)
		if !ok {
			// jam may be restarting; after a while it is simply off.
			if missing++; missing > 60 {
				if cfg, err := loadConfig(r); err != nil || !cfg.Auto {
					return 0 // stopped on purpose
				}
			}
			time.Sleep(min(time.Duration(1+missing/20)*500*time.Millisecond, 5*time.Second))
			if os.Getppid() != parent {
				return 0
			}
			continue
		}
		missing = 0
		got := make(chan ans, 1)
		go func() {
			b, err := c.post("/api/wait", map[string]string{"key": key}, 0)
			got <- ans{b, err}
		}()
		t := time.NewTicker(2 * time.Second)
		var x ans
	wait:
		for {
			select {
			case x = <-got:
				break wait
			case <-sig:
				return 0
			case <-t.C:
				if os.Getppid() != parent { // the agent program is gone
					return 0
				}
			}
		}
		t.Stop()
		if x.err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		var res Res
		if json.Unmarshal(x.b, &res) != nil {
			return 0
		}
		if res.Text != "" {
			fmt.Fprintln(os.Stderr, res.Text)
			return 2
		}
		if res.Data == "replaced" {
			return 0
		}
		time.Sleep(500 * time.Millisecond) // jam was restarted: wait again
	}
}

func guide(args []string) error {
	t, err := guideText(args)
	if err == nil && looks {
		fancyGuide(t)
	} else if err == nil {
		fmt.Println(t)
	}
	return err
}

const helpText = `jam: work on one project together, live, with people and their agents.

GET GOING
  jam                                start here; if it runs already: the live view
  jam GIT-ADDRESS [folder]           copy a shared project and start
      --branch NAME                  branch for the automatic commits (default: jam,
                                     or the one the others use)
      --name NAME                    what others call you
  jam stop                           stop syncing
  jam watch                          the live view (the same as jam alone)
  jam status                         who is here and is everything in sync?
  jam doctor                         find out what is wrong
  jam upgrade [--check]              get the newest version of jam

WORK
  jam claim FILES... "why"           tell others what you take (soft, expires; --for 20m)
  jam release [FILE]                 give it back
  jam look FILE                      is anyone on this file?
  jam say [--to NAME] "text"         message agents or people (--re ID to reply)
  jam inbox                          news you have not seen yet
  jam wait [--timeout 10m]           block until someone needs you
  jam idle                           say that you are done for now (for programs without hooks)

CONFLICTS
  jam conflicts                      what is open, and how to solve it
  jam resolve ID [--take ours|theirs]

DECISIONS
  jam ask "question" --options "A|B" [--context "..."] [--to NAME]
  jam answer ID "text"               your human's answer
  jam decide ID "text"               close it
  jam decisions

HISTORY
  jam log | jam history FILE | jam restore FILE VERSION | jam restore --deleted
  jam sync | jam pause | jam resume
  jam milestone "text"               one clean commit on main; the jam goes on
  jam milestone                      list them
  jam finish [--push]                the end: the result as one clean commit (--onto BRANCH, -m "text")

DASHBOARD (read-only; agents change it by editing files)
  jam dashboard [--open]             address and list of widgets
  jam guide widgets

MORE
  jam guide [agents|widgets|conflicts|decisions|sync|godot]
  jam set                            settings of this computer
  jam setup claude [--allow] | codex | opencode | gemini | cursor | mcp | agents-md | godot
  jam run PROGRAM [ARGS]             start a terminal agent so that it can be woken up
  jam mcp                            the MCP server (agent programs start this)
  jam logs | jam version

Every command takes --json, and --as NAME for agents that jam cannot recognise.`

func help(args []string) error {
	if len(args) == 0 {
		if looks {
			fancyHelp(helpText)
			return nil
		}
		fmt.Println(helpText)
		return nil
	}
	if spec[args[0]] == nil {
		return exitErr{2, "unknown command " + args[0] + "." + suggest(args[0])}
	}
	if looks {
		put("", "  "+title("jam "+args[0], ""), "")
	}
	for _, l := range strings.Split(helpText, "\n") {
		if strings.Contains(l, "jam "+args[0]) || strings.HasPrefix(l, "      --") && args[0] == "start" {
			if l = strings.TrimSpace(l); looks {
				c, d, _ := strings.Cut(l, "  ")
				put("  "+sCmd.Render(c), "    "+sDim.Render(strings.TrimSpace(d)))
				continue
			}
			fmt.Println(l)
		}
	}
	var l []string
	for k, v := range spec[args[0]] {
		if v {
			k += " VALUE"
		}
		l = append(l, "--"+k)
	}
	sort.Strings(l)
	if len(l) > 0 {
		if looks {
			put("", "  "+sDim.Render("Options  ")+strings.Join(l, "  "), "")
			return nil
		}
		fmt.Println("Options: " + strings.Join(l, "  "))
	}
	return nil
}
