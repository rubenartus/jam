package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"

	"jam/internal/engine"
	"jam/internal/gitx"
	"jam/internal/hub"
)

var errCancelled = errors.New("cancelled")

// formTheme is how questions look; with a margin when they stand alone.
func formTheme(margin bool) huh.Theme {
	return huh.ThemeFunc(func(dark bool) *huh.Styles {
		t := huh.ThemeBase(dark)
		f := &t.Focused
		f.Base = f.Base.BorderForeground(cViolet)
		f.Card = f.Base
		f.Title = sBold
		f.NoteTitle = sBold.Foreground(cPink)
		f.Description = sDim
		f.ErrorIndicator, f.ErrorMessage = sRed, sRed
		f.SelectSelector = f.SelectSelector.Foreground(cPink).SetString("› ")
		f.SelectedOption = lipgloss.NewStyle().Foreground(cPink).Bold(true)
		f.FocusedButton = f.FocusedButton.Foreground(lipgloss.Color("#FFFFFF")).Background(cViolet).Bold(true)
		f.BlurredButton = f.BlurredButton.Foreground(cDim).Background(lipgloss.NoColor{})
		f.Next = f.FocusedButton
		f.TextInput.Cursor = f.TextInput.Cursor.Foreground(cPink)
		f.TextInput.Prompt = f.TextInput.Prompt.Foreground(cPink)
		f.TextInput.Placeholder = sDim
		t.Blurred = t.Focused
		t.Blurred.Base = t.Focused.Base.BorderStyle(lipgloss.HiddenBorder())
		t.Blurred.Card = t.Blurred.Base
		t.Blurred.Title = sDim
		t.Blurred.SelectSelector = lipgloss.NewStyle().SetString("  ")
		t.Blurred.SelectedOption = lipgloss.NewStyle()
		if margin {
			t.Form.Base = t.Form.Base.MarginLeft(2)
			t.Group.Base = t.Group.Base.MarginLeft(0)
		}
		t.Group.Title = sHead
		t.Group.Description = sDim
		t.Help.ShortKey, t.Help.ShortDesc, t.Help.ShortSeparator = sDim.Bold(true), sDim, sDim
		return t
	})
}

// fill asks one or more pages of questions.
func fill(gs ...*huh.Group) error {
	return runForm(huh.NewForm(gs...))
}

// filling ends the form that is on the screen.
var filling atomic.Pointer[context.CancelFunc]

func runForm(f *huh.Form) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	filling.Store(&cancel)
	defer filling.Store(nil)
	w, _ := termSize()
	err := f.WithTheme(formTheme(true)).WithWidth(min(w-2, 78)).RunWithContext(ctx)
	// A form that was ended from outside reports no error, but nobody said yes.
	if errors.Is(err, huh.ErrUserAborted) || ctx.Err() != nil || err == nil && f.State != huh.StateCompleted {
		return errCancelled
	}
	return err
}

func required(s string) error {
	if strings.TrimSpace(s) == "" {
		return errors.New("please write something")
	}
	return nil
}

// first answers of a new jam.
type answers struct {
	branch, name, url string
	claude            *bool
}

// welcome asks everything a new jam needs to know, in one go.
func welcome(r *gitx.Repo, dir string) (answers, error) {
	var a answers
	remote, url, used, by, main := "", "", "", "", "main"
	_ = glance("Looking around", func() error {
		if r == nil {
			return nil
		}
		if url = r.Config("remote.origin.url"); url != "" {
			remote = "origin"
		}
		used, by = branchInUse(r, remote)
		main = mainBranch(r, remote)
		return nil
	})
	put("", "  "+title("new jam in "+plain(filepath.Base(dir)), ""), "")
	if url != "" {
		put("  " + sDim.Render("Shared through ") + sBlue.Render(plain(redact(url))))
		put("")
	}
	if r != nil {
		a.name = hub.Slug(firstWord(r.Config("user.name")))
	} else if n, err := gitx.Exec("", gitx.Opt{}, "config", "--global", "user.name"); err == nil {
		a.name = hub.Slug(firstWord(n))
	}
	if a.name == "" {
		if a.name = hub.Slug(os.Getenv("USER")); a.name == "root" {
			a.name = ""
		}
	}
	var gs []*huh.Group
	gs = append(gs, huh.NewGroup(huh.NewInput().Title("What do the others call you?").Value(&a.name).Validate(func(s string) error {
		switch n := hub.Slug(s); n {
		case "":
			return errors.New("letters and numbers, please")
		case "all", "lead", "terminal":
			return fmt.Errorf("%q cannot be used as a name", n)
		}
		return nil
	})))

	where, repo := "later", hub.Slug(filepath.Base(dir))
	if url == "" {
		var os []huh.Option[string]
		if ghReady() {
			os, where = append(os, huh.NewOption("Create a private GitHub repository", "gh")), "gh"
		}
		os = append(os, huh.NewOption("I have a git address", "url"), huh.NewOption("Not yet, only on this computer", "later"))
		gs = append(gs,
			huh.NewGroup(huh.NewSelect[string]().Title("Where do you meet?").Description("jam shares everything through a git repository.").Options(os...).Value(&where)),
			huh.NewGroup(huh.NewInput().Title("Name of the repository").Description("It will be private.").Value(&repo).Validate(func(s string) error {
				if s == "" || hub.Slug(s) == "" || strings.ContainsAny(s, " \t:@") {
					return errors.New("letters, numbers and dashes, please")
				}
				return nil
			})).WithHideFunc(func() bool { return where != "gh" }),
			huh.NewGroup(huh.NewInput().Title("Git address").Placeholder("https://github.com/you/game.git").Value(&a.url).Validate(func(s string) error {
				if s = strings.TrimSpace(s); !isURL(s) || gitx.CheckAddress(s) != nil {
					return errors.New("that does not look like a git address")
				}
				return nil
			})).WithHideFunc(func() bool { return where != "url" }))
	}

	pick, other := orStr(used, "jam"), ""
	os := []huh.Option[string]{}
	if used != "" {
		os = append(os, huh.NewOption(used+"  "+by+" works there", used))
	} else {
		os = append(os, huh.NewOption("jam  (recommended)", "jam"))
	}
	if main != pick {
		os = append(os, huh.NewOption(main+"  every automatic commit lands there", main))
	}
	os = append(os, huh.NewOption("Another name…", ""))
	gs = append(gs,
		huh.NewGroup(huh.NewSelect[string]().Title("Which branch for the jam?").
			Description("It gets many small automatic commits. For a clean one on "+main+", say so to your agent, or: jam milestone \"Jumping works\"").Options(os...).Value(&pick)),
		huh.NewGroup(huh.NewInput().Title("Name of the branch").Value(&other).Validate(func(s string) error {
			if !validBranch(strings.TrimSpace(s)) {
				return errors.New("that cannot be the name of a branch")
			}
			return nil
		})).WithHideFunc(func() bool { return pick != "" }))

	yes := true
	ask := present("claude") && (r == nil || !claudeAllowed(r))
	if ask {
		gs = append(gs, huh.NewGroup(claudeQuestion(&yes)))
	}
	if err := fill(gs...); err != nil {
		return a, err
	}
	if a.branch = pick; pick == "" {
		a.branch = strings.TrimSpace(other)
	}
	if ask {
		a.claude = &yes
	}
	a.name, a.url = hub.Slug(a.name), strings.TrimSpace(a.url)
	switch where {
	case "gh":
		err := step("Creating the private repository "+repo, func() error {
			u, err := ghCreate(repo)
			a.url = u
			return err
		})
		return a, err
	case "later":
		a.url = ""
	}
	return a, nil
}

func claudeQuestion(yes *bool) *huh.Confirm {
	return huh.NewConfirm().Title("May Claude Code use jam here without asking each time?").
		Description("Messages, claims, conflicts and history. Not starting programs, not changing settings.").
		Affirmative("Yes").Negative("No").WithButtonAlignment(lipgloss.Left).Value(yes)
}

func ghReady() bool {
	if _, err := exec.LookPath("gh"); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com").Run() == nil
}

// ghCreate makes an empty private repository and returns its address.
func ghCreate(name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "repo", "create", name, "--private").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("GitHub did not create it: %s", first(string(out)))
	}
	for _, f := range strings.Fields(string(out)) {
		if strings.HasPrefix(f, "https://") {
			return strings.TrimSuffix(f, "/") + ".git", nil
		}
	}
	return "", errors.New("GitHub gave no address for the new repository")
}

// names lists everybody a message can go to.
func names(v FullView) []huh.Option[string] {
	os := []huh.Option[string]{huh.NewOption("Everyone", "all")}
	for _, p := range v.Peers {
		if !p.Me {
			os = append(os, huh.NewOption(p.Human, p.Human))
		}
		for _, a := range p.Agents {
			os = append(os, huh.NewOption(a.Name+"  "+orStr(kinds[a.Kind], "agent"), a.Name))
		}
	}
	return os
}

func sayForm(v FullView) (*huh.Form, func() Req) {
	to, text := "all", ""
	f := huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().Title("To").Options(names(v)...).Value(&to).Height(min(len(names(v))+1, 9)),
		huh.NewInput().Title("Message").Value(&text).Validate(required)))
	return f, func() Req {
		q := Req{Cmd: "say", Args: []string{text}, Flags: map[string]string{}}
		if to != "all" {
			q.Flags["to"] = to
		}
		return q
	}
}

func milestoneForm() (*huh.Form, func() string) {
	text := ""
	f := huh.NewForm(huh.NewGroup(huh.NewInput().Title("What works now?").Description("Saves this state as one clean commit. The jam goes on.").Placeholder("Jumping works").Value(&text).Validate(required)))
	return f, func() string { return text }
}

// open lists the decisions that still need an answer from this person.
func open(v FullView) []hub.DecisionView {
	var ds []hub.DecisionView
	for _, d := range v.Decisions {
		if _, done := d.Answers[v.Me]; d.Outcome == "" && !done && containsStr(d.Humans, v.Me) {
			ds = append(ds, d)
		}
	}
	return ds
}

func answerForm(d hub.DecisionView) (*huh.Form, func() Req) {
	pick, own := "", ""
	var os []huh.Option[string]
	for _, o := range d.Options {
		os = append(os, huh.NewOption(plain(o), o))
	}
	var gs []*huh.Group
	if len(os) > 0 {
		pick = d.Options[0]
		os = append(os, huh.NewOption("Something else…", ""))
		gs = append(gs, huh.NewGroup(huh.NewSelect[string]().Title(plain(d.Question)).Description(plain(d.Context)).Options(os...).Value(&pick)))
	}
	gs = append(gs, huh.NewGroup(huh.NewInput().Title(plain(d.Question)).Description("Your answer").Value(&own).Validate(required)).WithHideFunc(func() bool { return pick != "" }))
	return huh.NewForm(gs...), func() Req {
		return Req{Cmd: "answer", Args: []string{d.ID, orStr(pick, own)}}
	}
}

// ask fills in what a person left out, such as "jam say" without a text. The
// second result is false if there is nothing to ask.
func ask(c *Client, cmd string, args []string) (Req, bool, error) {
	if len(args) > 0 {
		return Req{}, false, nil
	}
	res, err := c.call(Req{Cmd: "status"})
	if err != nil {
		return Req{}, false, err
	}
	v, ok := as[FullView](res.Data)
	if !ok {
		return Req{}, false, nil
	}
	run := runForm
	switch cmd {
	case "say":
		f, q := sayForm(v)
		if err := run(f); err != nil {
			return Req{}, false, err
		}
		return q(), true, nil
	case "answer":
		ds := open(v)
		if len(ds) == 0 {
			return Req{}, false, errors.New("no question waits for your answer")
		}
		f, q := answerForm(ds[0])
		if err := run(f); err != nil {
			return Req{}, false, err
		}
		return q(), true, nil
	case "resolve":
		res, err := c.call(Req{Cmd: "conflicts"})
		if err != nil {
			return Req{}, false, err
		}
		cs, _ := as[[]engine.Conflict](res.Data)
		if len(cs) == 0 {
			return Req{}, false, errors.New("there is no open conflict on this computer")
		}
		id, how := cs[0].ID, "ours"
		names := map[string]string{}
		var os []huh.Option[string]
		for _, x := range cs {
			names[x.ID] = plain(x.Path)
			os = append(os, huh.NewOption(plain(x.Path)+"  "+byName(x.OursBy)+" and "+byName(x.TheirsBy), x.ID))
		}
		if err := run(huh.NewForm(
			huh.NewGroup(huh.NewSelect[string]().Title("Which conflict?").Options(os...).Value(&id)).WithHide(len(cs) == 1),
			huh.NewGroup(huh.NewSelect[string]().TitleFunc(func() string { return "How should " + names[id] + " end up?" }, &id).Description("All versions are in .jam/local/conflicts.").Options(
				huh.NewOption("Keep the version in this folder", "ours"),
				huh.NewOption("Take the shared version", "theirs"),
				huh.NewOption("I have combined both in the file", "both")).Value(&how)))); err != nil {
			return Req{}, false, err
		}
		q := Req{Cmd: "resolve", Args: []string{id}, Flags: map[string]string{}}
		if how != "both" {
			q.Flags["take"] = how
		}
		return q, true, nil
	}
	return Req{}, false, nil
}

// settings shows what is set on this computer and lets a person change it.
func settings(r *gitx.Repo, cfg Config) (int, error) {
	poll, check, secrets, godot := fmt.Sprint(cfg.Poll), cfg.Check, cfg.AllowSecrets, cfg.Godot
	ps := huh.NewOptions[string]()
	has := false
	for _, p := range [][2]string{{"Automatic", "0"}, {"Every second", "1"}, {"Every 2 seconds", "2"}, {"Every 5 seconds", "5"}, {"Every 15 seconds", "15"}} {
		ps = append(ps, huh.NewOption(p[0], p[1]))
		has = has || p[1] == poll
	}
	if !has {
		ps = append(ps, huh.NewOption("Every "+poll+" seconds", poll))
	}
	put("", "  "+title("Settings", "only this computer · you are "+cfg.Human), "")
	err := fill(huh.NewGroup(
		huh.NewSelect[string]().Title("How often to look for news").Options(ps...).Value(&poll),
		huh.NewInput().Title("Project check").Description("A command that runs after changes from others arrive. Empty: none.").Placeholder("godot --headless --path . --quit").Value(&check),
		huh.NewConfirm().Title("Share files that look like secrets, such as .env?").Affirmative("Yes").Negative("No").WithButtonAlignment(lipgloss.Left).Value(&secrets),
		huh.NewConfirm().Title("Keep the Godot plugin installed?").Affirmative("Yes").Negative("No").WithButtonAlignment(lipgloss.Left).Value(&godot)))
	if err != nil {
		return 1, err
	}
	n := cfg
	_, _ = fmt.Sscan(poll, &n.Poll)
	n.Check, n.AllowSecrets, n.Godot = strings.TrimSpace(check), secrets, godot
	if n == cfg {
		put("  "+sDim.Render("Nothing was changed."), "")
		return 0, nil
	}
	if err := n.save(r); err != nil {
		return 1, err
	}
	if _, ok := client(r); ok {
		if err := step("Restarting with the new settings", func() error {
			if err := stopDaemon(r); err != nil {
				return err
			}
			return spawnDaemon(r)
		}); err != nil {
			return 1, err
		}
	}
	put("  "+yep("Saved"), "")
	return 0, nil
}

// started is the last thing a person sees after the first start.
func started(r *gitx.Repo, cfg Config, port int, sync string, hooked []string, fresh bool) {
	w, _ := termSize()
	w = min(w, 96)
	tint(cfg.Human + "-0")
	line := func(k, v string) string {
		return "  " + sDim.Render(k) + strings.Repeat(" ", max(12-len(k), 1)) + v
	}
	out := []string{"", "  " + title("is running in "+plain(filepath.Base(r.Root)), ""), "", line("You are", who(cfg.Human)), line("Branch", plain(cfg.Branch)), line("Sync", plain(sync)), line("Dashboard", sBlue.Render(fmt.Sprintf("http://localhost:%d", port)))}
	if len(hooked) > 0 {
		out = append(out, line("Agents", strings.Join(hooked, ", ")))
	}
	out = append(out, "", "  "+section("Next", 0), "")
	n := 0
	next := func(t string) {
		n++
		ls := fold(t, w-4, 5)
		ls[0] = "  " + sHead.Render(fmt.Sprint(n)) + "  " + strings.TrimLeft(ls[0], " ")
		out = append(out, ls...)
	}
	if cfg.Remote == "" {
		next("Nobody can join yet: this project has no shared address. Create an empty repository, then run " + sCmd.Render("jam ADDRESS"))
	} else if fresh {
		next("The others join with " + sCmd.Render("jam "+plain(redact(r.Config("remote."+cfg.Remote+".url")))))
	}
	if len(hooked) > 0 {
		next("Restart agents that were already open, so that they notice jam.")
	} else {
		next("No agent program was found here. For any that supports MCP: " + sCmd.Render("jam setup mcp"))
	}
	if containsStr(hooked, "Codex") {
		next("Codex asks once whether to trust the jam hooks: open " + sCmd.Render("/hooks") + " there.")
	}
	if cfg.Godot && findGodot(r.Root) != "-" {
		next("Is Godot open? Restart it once.")
	}
	next("See everything live: " + sCmd.Render("jam"))
	put(append(out, "")...)
}

func fancyUpgrade(only bool) error {
	put("", "  "+title("Upgrade", "you have "+Version), "")
	var t string
	label := "Looking for a newer version"
	upgradeProgress = func(have, all int64) {
		if all > 0 {
			n := int(24 * have / all)
			spinner.set(fmt.Sprintf("Downloading  %s%s  %d%%", gradient(strings.Repeat("━", n), false), sDim.Render(strings.Repeat("━", 24-n)), 100*have/all))
		}
	}
	err := step(label, func() (err error) { t, err = upgrade(only); return })
	if err != nil {
		return err
	}
	put("  "+lit(t), "")
	return nil
}
