package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"jam/internal/engine"
	"jam/internal/gitx"
	"jam/internal/hub"
	"jam/internal/widget"
)

type Daemon struct {
	repo *gitx.Repo
	cfg  Config
	eng  *engine.Engine
	hub  *hub.Hub
	run  Running
	lock *os.File
	stop chan struct{}
	once sync.Once

	syncNow chan chan engine.Result
	streams atomic.Int64 // open dashboards

	mu      sync.Mutex
	state   engine.State
	last    engine.Result
	lastOK  time.Time
	ahead   int
	behind  int
	files   int
	widgets []widget.Widget
	set     widget.Settings
	wsig    string
	wat     time.Time
	checkOK *bool
	checkMu sync.Mutex
	packing sync.Mutex
	history []engine.Entry
	histAt  string // the HEAD it was read from
	addrMu  sync.Mutex
	addr    string
	addrAt  time.Time
	godot   string               // folder of the Godot project, relative; "-" when none
	waits   map[string]time.Time // files that wait for an unsaved editor, only used by the loop
	running inEditor             // scripts that run inside of Godot
}

// lockRepo makes sure there is one background process per project.
func lockRepo(r *gitx.Repo) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(r.JamDir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errAlreadyRunning
	}
	return f, nil
}

var errAlreadyRunning = errors.New("jam is already running for this project")

// lockDaemon is a little patient: somebody may only be looking whether the
// lock is free.
func lockDaemon(r *gitx.Repo) (*os.File, error) {
	for i := 0; ; i++ {
		f, err := lockRepo(r)
		if err == nil || i >= 20 {
			return f, err
		}
		if _, ok := client(r); ok {
			return nil, err // it really runs
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func newDaemon(r *gitx.Repo) (*Daemon, error) {
	cfg, err := loadConfig(r)
	if err != nil {
		return nil, err
	}
	d := &Daemon{repo: r, cfg: cfg, stop: make(chan struct{}), waits: map[string]time.Time{}, syncNow: make(chan chan engine.Result, 16)}
	if d.lock, err = lockDaemon(r); err != nil {
		return nil, err
	}
	if now, err := loadConfig(r); err == nil && !now.Auto {
		d.lock.Close()
		return nil, errors.New("jam was stopped meanwhile")
	}
	_ = os.Remove(runningFile(r)) // left over after a crash
	if old, _ := filepath.Glob(filepath.Join(r.JamDir, ".*.jam-*")); len(old) > 0 {
		for _, f := range old {
			_ = os.Remove(f)
		}
	}
	if d.hub, err = hub.New(filepath.Join(r.JamDir, "hub.json"), r.Root, cfg.PeerID, cfg.Human); err != nil {
		return nil, err
	}
	if b, err := r.Run("cat-file", "blob", "refs/jam/self:state.json"); err == nil {
		d.hub.Recover([]byte(b))
	}
	d.hub.SetBranch(cfg.Branch)
	if d.eng, err = engine.New(r, engine.Config{Branch: cfg.Branch, Remote: cfg.Remote, Human: cfg.Human, PeerID: cfg.PeerID, AllowSecrets: cfg.AllowSecrets, Quiet: quiet}, host{d.hub, d}); err != nil {
		return nil, err
	}
	d.state = d.eng.Snapshot()
	return d, nil
}

func (d *Daemon) quit() { d.once.Do(func() { close(d.stop) }) }

func runDaemon(r *gitx.Repo) error {
	gitx.Direct()
	log.SetFlags(log.LstdFlags)
	d, err := newDaemon(r)
	if err != nil {
		return err
	}
	defer d.lock.Close()
	ln, err := listen(d.cfg.Port)
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if d.cfg.Port != port {
		d.cfg.Port = port
		_ = d.cfg.save(r)
	}
	d.run = Running{PID: os.Getpid(), Port: port, Token: randomID(16), Version: Version, Root: r.Root, Proof: true}
	srv := &http.Server{Handler: d.routes(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	go func() { _ = srv.Serve(fewConns{ln, new(atomic.Int64)}) }()
	if err := d.writeRun(); err != nil {
		return err
	}
	defer d.removeRun()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	signal.Ignore(syscall.SIGHUP)
	go func() { <-sig; d.quit() }()
	log.Printf("jam %s started for %s on port %d", Version, r.Root, port)
	for !d.tryLoop() {
		select {
		case <-d.stop:
		case <-time.After(5 * time.Second):
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	_ = srv.Close()
	log.Print("jam stopped")
	return nil
}

func (d *Daemon) writeRun() error {
	b, _ := json.Marshal(d.run)
	return engine.WriteAtomic(runningFile(d.repo), b, 0o600)
}

func (d *Daemon) removeRun() {
	if x, ok := loadRunning(d.repo); ok && x.PID == d.run.PID {
		_ = os.Remove(runningFile(d.repo))
	}
}

// tidy looks after jam's own files now and then.
func (d *Daemon) tidy() {
	if x, ok := loadRunning(d.repo); !ok || x.PID != d.run.PID { // without it nobody finds us
		if err := d.writeRun(); err != nil {
			log.Print(err)
		}
	}
	f := logFile(d.repo)
	if fi, err := os.Stat(f); err == nil && fi.Size() > 2<<20 {
		if b, err := os.ReadFile(f); err == nil && os.WriteFile(f+".old", b, 0o600) == nil {
			_ = os.Truncate(f, 0) // everybody appends to it, so it can stay open
		}
	}
}

func (d *Daemon) pack() {
	if !d.packing.TryLock() {
		return
	}
	defer d.packing.Unlock()
	if err := d.eng.Tidy(); err != nil {
		log.Printf("could not tidy up: %v", err)
	}
}

// tryLoop reports false if something went wrong inside jam. Sync is too
// important to be off until somebody notices.
func (d *Daemon) tryLoop() (done bool) {
	defer func() {
		if x := recover(); x != nil {
			log.Printf("internal error: %v\n%s", x, debug.Stack())
			done = false
		}
	}()
	d.loop()
	return true
}

func listen(want int) (net.Listener, error) {
	if want == 0 {
		want = 4747
	}
	for p := want; p < want+40; p++ {
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			return l, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

const (
	tick      = 250 * time.Millisecond
	settle    = 700 * time.Millisecond
	quiet     = 500 * time.Millisecond // a file rests this long before it is shared
	maxSettle = 8 * time.Second
)

func (d *Daemon) pollEvery() time.Duration {
	if d.cfg.Poll > 0 {
		return time.Duration(d.cfg.Poll * float64(time.Second))
	}
	u := d.repo.Config("remote." + d.cfg.Remote + ".url")
	if strings.HasPrefix(u, "/") || strings.HasPrefix(u, "file:") || strings.HasPrefix(u, ".") {
		return time.Second
	}
	return 3 * time.Second
}

// awaitEditor gives a Godot that is already open the time to say what is
// unsaved there, before the first changes from others are written.
func (d *Daemon) awaitEditor() {
	d.mu.Lock()
	d.godot = findGodot(d.repo.Root)
	d.mu.Unlock()
	open := false
	for _, g := range findGodots(d.repo.Root) {
		dir := filepath.Join(d.repo.Root, g)
		_, cache := os.Stat(filepath.Join(dir, ".godot", "editor")) // Godot was used here
		_, plugin := os.Stat(filepath.Join(dir, "addons", "jam", "plugin.cfg"))
		open = open || cache == nil && plugin == nil
	}
	if !open || !d.cfg.Godot {
		return
	}
	end := time.After(editorCalls)
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for !d.hub.EditorCalled() {
		select {
		case <-end:
			return
		case <-d.stop:
			return
		case <-t.C:
		}
	}
}

const editorCalls = 2500 * time.Millisecond // the plugin calls every second

func (d *Daemon) loop() {
	poll := d.pollEvery()
	var sig uint64
	var since, changed, nextNet, lastWork, nextGodot, nextLook, nextGrow, nextTidy, nextPack, saidAt time.Time
	said := ""
	d.awaitEditor()
	lastWork = time.Now()
	fails := 0
	first, begun := true, time.Now()
	home, _ := os.Stat(d.repo.GitDir)
	here := func() bool {
		at, err := os.Stat(d.repo.GitDir)
		return err == nil && os.SameFile(home, at)
	}
	var gone time.Time
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		var waiters []chan engine.Result
		select {
		case <-d.stop:
			if here() {
				d.goodbye()
			}
			return
		case c := <-d.syncNow:
			waiters = append(waiters, c)
		case <-t.C:
		}
	drain:
		for {
			select {
			case c := <-d.syncNow:
				waiters = append(waiters, c)
			default:
				break drain
			}
		}
		now := time.Now()
		// The project was moved, its disk is gone, or another one is in its
		// place. This process must not touch what it does not know.
		if !here() {
			if gone.IsZero() {
				gone = now
			}
			for _, w := range waiters {
				w <- engine.Result{State: "error", Text: "the project folder is not there any more. If it was moved, run jam in its new place"}
			}
			if now.Sub(gone) > 10*time.Second {
				log.Printf("%s is gone", d.repo.Root)
				d.quit()
			}
			continue
		}
		gone = time.Time{}
		if now.After(nextTidy) {
			nextTidy = now.Add(2 * time.Second)
			d.tidy()
			if now.After(nextPack) {
				nextPack = now.Add(20 * time.Minute)
				go d.pack()
			}
		}
		if d.cfg.Godot && now.After(nextGodot) {
			nextGodot = now.Add(20 * time.Second)
			if msg := ensureGodot(d.repo.Root); msg != "" {
				log.Print(msg)
			}
			d.mu.Lock()
			d.godot = findGodot(d.repo.Root)
			sub := d.godot
			d.mu.Unlock()
			if now.Sub(begun) > 40*time.Second && sub != "-" && !d.hub.EditorOpen() && noPlugin(d.repo.Root, sub, false) == "" {
				go d.deafEditor(sub)
			}
		}
		if now.Before(nextLook) && len(waiters) == 0 {
			continue
		}
		sc := d.eng.Scan()
		// Looking through a big project costs time: do it less often then, and
		// less often when nothing has happened for a while.
		took := time.Since(now)
		pause := 15 * took
		if now.Sub(lastWork) > 2*time.Minute {
			pause = max(30*took, time.Second)
		}
		nextLook = now.Add(min(pause, 4*time.Second))
		if sc.Sig != sig {
			sig, changed = sc.Sig, now
			if since.IsZero() {
				since = now
			}
			lastWork = now
			d.mu.Lock()
			d.files = sc.Files
			d.mu.Unlock()
			d.hub.Poke()
		} else {
			d.watchLocalWidgets()
		}
		localDue := !since.IsZero() && (now.Sub(changed) >= settle || now.Sub(since) >= maxSettle)
		if d.hub.WorkingAgents() > 0 {
			lastWork = now
		}
		for _, z := range d.hub.Sleepers() {
			go d.wakeCodex(z)
		}
		if n, bad := d.hub.Clash(); bad {
			d.cfg.Human = n
			if err := d.cfg.save(d.repo); err != nil {
				log.Print(err)
			}
			d.hub.Rename(n)
			d.eng.SetHuman(n)
		}
		body, send := d.hub.Publish(false)
		if send {
			d.eng.SetPeerState(body)
		}
		unheld := d.unheld() || d.eng.Growing() && now.After(nextGrow)
		if !first && !localDue && !send && !unheld && len(waiters) == 0 && now.Before(nextNet) {
			_ = d.hub.SaveSoon()
			continue
		}
		net := true
		if fails > 0 && now.Before(nextNet) && len(waiters) == 0 {
			net = false // offline: keep recording locally, but do not hammer the network
		}
		if len(waiters) > 0 {
			d.eng.Settle(2 * time.Second)
		}
		res := d.eng.Sync(net)
		first, nextGrow = false, time.Now().Add(2*time.Second)
		if localDue || len(waiters) > 0 {
			// Anything written while this ran shows up as a new signature on
			// the next tick, including the files the sync itself wrote.
			since = time.Time{}
		}
		wait := poll
		switch {
		case res.State == "offline":
			if net {
				fails++
			}
			wait = min(poll*time.Duration(1<<min(fails, 5)), time.Minute)
		case res.State == "error":
			fails = 0
			wait = max(poll, 3*time.Second)
			if res.Text != said || now.Sub(saidAt) > 10*time.Minute {
				said, saidAt = res.Text, now
				log.Printf("sync: %s", res.Text)
			}
		default:
			fails = 0
			if now.Sub(lastWork) > 10*time.Minute {
				wait = max(poll, 10*time.Second)
			}
		}
		if net || res.State != "offline" {
			nextNet = time.Now().Add(wait)
		}
		d.after(res)
		for _, w := range waiters {
			w <- res
		}
	}
}

// wakeCodex starts a turn in an idle Codex session. Codex shows the text as if
// its human had typed it, so the text only says that news are there; the news
// themselves follow through the hook.
func (d *Daemon) wakeCodex(z hub.Sleeper) {
	_, thread, _ := strings.Cut(z.Key, ":")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, z.Waker.Bin, "queue", "--thread", thread, "--message", wakeText)
	c.Dir = d.repo.Root
	for _, e := range os.Environ() {
		if k, _, _ := strings.Cut(e, "="); k != "PATH" && k != "CODEX_HOME" {
			c.Env = append(c.Env, e)
		}
	}
	c.Env = append(c.Env, "PATH="+z.Waker.Path)
	if z.Waker.Home != "" {
		c.Env = append(c.Env, "CODEX_HOME="+z.Waker.Home)
	}
	c.WaitDelay = 2 * time.Second // it may leave something behind that keeps the pipe
	if out, err := c.CombinedOutput(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		log.Printf("could not wake %s: %v: %s", z.Name, err, strings.TrimSpace(string(out)))
		return
	}
	log.Printf("woke %s", z.Name)
}

// unheld reports whether a file that waited for its editor can go on.
func (d *Daemon) unheld() bool {
	d.mu.Lock()
	held := d.state.Held
	d.mu.Unlock()
	if len(held) == 0 {
		return false
	}
	un := host{d.hub, d}.Unsaved()
	for p, h := range held {
		if h.For != "" {
			p = h.For
		}
		if h.Reason == engine.ReasonUnsaved && !un[p] {
			return true
		}
	}
	return false
}

const waitLong = 10 * time.Minute

// overdue lists files whose new version has waited for long because somebody
// here has unsaved changes in them. since remembers when each wait began.
func overdue(held map[string]engine.Held, since map[string]time.Time, now time.Time) []string {
	for p := range since {
		if held[p].Reason != engine.ReasonUnsaved {
			delete(since, p)
		}
	}
	var out []string
	for p, h := range held {
		if h.Reason != engine.ReasonUnsaved || h.For != "" {
			continue // what waits For a scene is said together with that scene
		}
		if since[p].IsZero() {
			since[p] = now
		}
		if now.Sub(since[p]) >= waitLong {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func (d *Daemon) after(res engine.Result) {
	refs, news := d.eng.PeerStates(d.hub.KnownRefs())
	d.hub.Receive(refs, news)
	st := d.eng.Snapshot()
	d.hub.SyncConflicts(st.Conflicts)
	for _, p := range overdue(st.Held, d.waits, time.Now()) {
		if d.hub.Once("waits:"+p, time.Hour) {
			d.hub.Warn("waits", fmt.Sprintf("Others changed %s, but it is open in Godot with unsaved changes here, so their version has been waiting for %d minutes. Please ask your human to save it (Ctrl+S / Cmd+S); jam then combines both.", p, int(waitLong.Minutes())))
		}
	}
	if at := d.repo.Rev("HEAD"); at != "" && at != d.histAt {
		es := d.eng.Recent(120)
		d.mu.Lock()
		d.history = es
		d.mu.Unlock()
		d.histAt = at
		d.hub.Poke()
	}
	s := res.State
	if s == "paused" || s == "error" {
		s += ": " + res.Text
	}
	d.mu.Lock()
	moved := d.last.State != res.State || d.last.Text != res.Text
	d.state, d.last = st, res
	if res.State == "ok" {
		d.lastOK = time.Now()
	}
	d.ahead, d.behind = d.eng.Ahead, d.eng.Behind
	d.mu.Unlock()
	d.hub.SetSync(s)
	if moved || res.Pulled > 0 || res.Pushed {
		d.hub.Poke()
	}
	if err := d.hub.SaveSoon(); err != nil {
		log.Printf("could not save: %v", err)
	}
	if res.Pulled > 0 && d.cfg.Check != "" {
		go d.runCheck()
	}
}

func (d *Daemon) goodbye() {
	d.hub.Leave()
	if b, ok := d.hub.Publish(true); ok {
		d.eng.SetPeerState(b)
	}
	done := make(chan bool)
	go func() { d.eng.Settle(2 * time.Second); d.eng.Sync(true); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
	}
	_ = d.hub.Save()
}

func (d *Daemon) syncAndWait() engine.Result {
	c := make(chan engine.Result, 1)
	select {
	case d.syncNow <- c:
	case <-d.stop:
		return engine.Result{State: "error", Text: "jam is stopping"}
	}
	select {
	case r := <-c:
		return r
	case <-d.stop:
		return engine.Result{State: "error", Text: "jam is stopping"}
	case <-time.After(5 * time.Minute):
		return engine.Result{State: "error", Text: "sync takes unusually long; see jam status"}
	}
}

// runCheck finds conflicts git cannot see: both sides merge fine, but the
// project does not work any more.
func (d *Daemon) runCheck() {
	if !d.checkMu.TryLock() {
		return
	}
	defer d.checkMu.Unlock()
	time.Sleep(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c := exec.Command("sh", "-c", d.cfg.Check)
	c.Dir = d.repo.Root
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out strings.Builder
	c.Stdout, c.Stderr = &out, &out
	c.WaitDelay = 2 * time.Second // the same for a program it left running
	if err := c.Start(); err != nil {
		return
	}
	defer func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }()
	fin := make(chan error, 1)
	go func() { fin <- c.Wait() }()
	var err error
	select {
	case err = <-fin:
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
	case <-ctx.Done():
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		<-fin
		err = errors.New("it did not finish within 5 minutes")
	}
	ok := err == nil
	d.mu.Lock()
	was := d.checkOK
	d.checkOK = &ok
	d.mu.Unlock()
	if !ok && (was == nil || *was) {
		o := strings.TrimSpace(out.String())
		if len(o) > 1500 {
			o = "…" + o[len(o)-1500:]
		}
		d.hub.Warn("check", fmt.Sprintf("CHECK FAILED after changes from others arrived (%s: %v). The files merged without a conflict, but the project no longer passes. Look at the last changes with jam log and fix it together with whoever made them.\n%s", d.cfg.Check, err, o))
	} else if ok && was != nil && !*was {
		d.hub.Warn("check-ok", "The check passes again.")
	}
	d.hub.Poke()
}

func (d *Daemon) watchLocalWidgets() {
	d.mu.Lock()
	if time.Since(d.wat) < time.Second {
		d.mu.Unlock()
		return
	}
	d.wat = time.Now()
	old := d.wsig
	d.mu.Unlock()
	if s := d.widgetSig(); s != old {
		d.mu.Lock()
		d.wsig = s
		d.mu.Unlock()
		if old != "" {
			d.hub.Poke()
		}
	}
}

func (d *Daemon) widgetSig() string {
	var b strings.Builder
	for _, dir := range []string{widget.LocalDir, ".jam/local", ".jam", widget.SharedDir} {
		es, _ := os.ReadDir(filepath.Join(d.repo.Root, dir))
		for _, e := range es {
			if fi, err := e.Info(); err == nil && !e.IsDir() {
				fmt.Fprintf(&b, "%s%d%d|", e.Name(), fi.ModTime().UnixNano(), fi.Size())
			}
		}
	}
	return b.String()
}
