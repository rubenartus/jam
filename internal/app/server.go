package app

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"jam/internal/engine"
	"jam/internal/gitx"
	"jam/internal/hub"
	"jam/internal/widget"
)

//go:embed assets
var assets embed.FS

// Req is one command, as the jam command line sends it.
type Req struct {
	As    string            `json:"as"`
	Cwd   string            `json:"cwd"`
	Cmd   string            `json:"cmd"`
	Args  []string          `json:"args"`
	Flags map[string]string `json:"flags"`
}

type Res struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
	Data any    `json:"data,omitempty"`
	News string `json:"news,omitempty"`
	Code int    `json:"code,omitempty"`
}

const (
	maxConns   = 128
	maxStreams = 48
)

var slow = 15 * time.Second

// fewConns turns callers away when too many are connected. Without a limit
// they could use up all file handles, and then nothing syncs any more.
type fewConns struct {
	net.Listener
	n *atomic.Int64
}

type counted struct {
	net.Conn
	once sync.Once
	n    *atomic.Int64
}

func (c *counted) Close() error {
	c.once.Do(func() { c.n.Add(-1) })
	return c.Conn.Close()
}

func (l fewConns) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.n.Add(1) <= maxConns {
			return &counted{Conn: c, n: l.n}, nil
		}
		l.n.Add(-1)
		_ = c.Close()
	}
}

func (d *Daemon) routes() http.Handler {
	mux := http.NewServeMux()
	api := func(p string, f func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc("POST "+p, func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Jam-Token")), []byte(d.run.Token)) != 1 {
				http.Error(w, "wrong token", http.StatusForbidden)
				return
			}
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
			if err != nil {
				http.Error(w, "bad request", 400)
				return
			}
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{}) // the answer may take long: wait
			r.Body = io.NopCloser(bytes.NewReader(b))
			f(w, r)
		})
	}
	// No token here: the caller does not trust us yet.
	mux.HandleFunc("POST /api/proof", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256))
		if err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		writeJSON(w, prove(d.run.Token, string(b)))
	})
	api("/api/run", func(w http.ResponseWriter, r *http.Request) {
		var q Req
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		writeJSON(w, d.command(q, r.Context().Done()))
	})
	api("/api/hook", func(w http.ResponseWriter, r *http.Request) {
		var q HookReq
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		writeJSON(w, d.hook(q))
	})
	api("/api/wait", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Key   string
			Asked bool  // the agent itself wants to wait
			Began int64 // when a hook began to wait, ms
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		stop := make(chan struct{})
		go func() {
			select {
			case <-r.Context().Done():
			case <-d.stop:
			}
			close(stop)
		}()
		if q.Began > 0 && d.hub.SpokenTo(q.Key, q.Began) {
			writeJSON(w, Res{OK: true, Data: "replaced"}) // jam was restarted meanwhile
			return
		}
		wait := d.hub.Wait
		if q.Asked {
			wait = d.hub.WaitFor
		}
		n, why := wait(q.Key, stop)
		if r.Context().Err() != nil {
			d.hub.GiveBack(q.Key, n) // it hung up just now
			d.hub.Gone(q.Key)
		}
		t := ""
		if len(n) > 0 {
			t = newsHead + d.hub.Render(q.Key, n)
		}
		writeJSON(w, Res{OK: true, Text: t, Data: why})
	})
	api("/api/editor", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			hub.Editor
			Root  string           `json:"root"`
			Run   []string         `json:"running"`
			Since int64            `json:"since"`
			Acks  map[string]int64 `json:"acks"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		writeJSON(w, d.editor(q.Editor, q.Root, q.Run, q.Since, q.Acks))
	})
	// Everything below is read-only.
	own := func(f http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "same-origin" && s != "none" {
				http.Error(w, "only for the dashboard", http.StatusForbidden)
				return
			}
			f(w, r)
		}
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := assets.ReadFile("assets/dashboard.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src "+scriptHash(b)+"; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; frame-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /style.css", own(func(w http.ResponseWriter, r *http.Request) {
		css, _ := widget.Style(d.repo.Root)
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = io.WriteString(w, css)
	}))
	mux.HandleFunc("GET /view.json", own(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, d.view()) }))
	mux.HandleFunc("GET /events", own(d.events))
	mux.HandleFunc("GET /w/{scope}/{file}", d.widgetDoc)
	mux.HandleFunc("GET /files/{path...}", d.projectImage)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only this computer, and only under its own name: this keeps web
		// pages elsewhere from reading the dashboard through DNS tricks.
		host := r.Host
		if i := strings.LastIndexByte(host, ':'); i >= 0 {
			host = host[:i]
		}
		if host != "127.0.0.1" && host != "localhost" && host != "[::1]" {
			http.Error(w, "unknown host", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-site")
		// Nobody may keep a connection busy by sending or reading slowly.
		c := http.NewResponseController(w)
		_ = c.SetReadDeadline(time.Now().Add(slow))
		if r.Method == http.MethodPost {
			_ = c.SetWriteDeadline(time.Time{})
		} else {
			_ = c.SetWriteDeadline(time.Now().Add(2 * slow))
			if r.ContentLength != 0 {
				w.Header().Set("Connection", "close")
				http.Error(w, "bad request", 400)
				return
			}
			_ = c.SetReadDeadline(time.Time{})
		}
		mux.ServeHTTP(w, r)
	})
}

// scriptHash allows the page's own script and nothing that might get into it.
func scriptHash(page []byte) string {
	_, s, _ := bytes.Cut(page, []byte("<script>"))
	s, _, _ = bytes.Cut(s, []byte("</script>"))
	h := sha256.Sum256(s)
	return "'sha256-" + base64.StdEncoding.EncodeToString(h[:]) + "'"
}

// prove answers a random question in a way that only a holder of the token
// can. After a crash another program may listen on the old port; without this
// it would get the token and what agents write, and could answer in our name.
func prove(token, question string) string {
	h := hmac.New(sha256.New, []byte(token))
	h.Write([]byte("jam proof\n" + question))
	return hex.EncodeToString(h.Sum(nil))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type SyncView struct {
	State   string `json:"state"`
	Text    string `json:"text,omitempty"`
	Line    string `json:"line"`
	LastOK  int64  `json:"lastOk"`
	Ahead   int    `json:"ahead"`
	Behind  int    `json:"behind"`
	Files   int    `json:"files"`
	Remote  string `json:"remote"`
	Branch  string `json:"branch"`
	Waiting []Wait `json:"waiting,omitempty"`
	Check   string `json:"check,omitempty"`
}

type Wait struct {
	Path string `json:"path"`
	Why  string `json:"why"`
}

type FullView struct {
	hub.View
	Sync     SyncView        `json:"sync"`
	Widgets  []widget.Widget `json:"widgets"`
	Settings widget.Settings `json:"settings"`
	Version  string          `json:"version"`
	History  []engine.Entry  `json:"history"`
}

// address is where the project is shared, as shown to people. Asking git for
// it at every look would cost more than all the rest.
func (d *Daemon) address() string {
	d.addrMu.Lock()
	defer d.addrMu.Unlock()
	if d.cfg.Remote != "" && time.Since(d.addrAt) > 30*time.Second {
		d.addr, d.addrAt = redact(d.repo.Config("remote."+d.cfg.Remote+".url")), time.Now()
	}
	return d.addr
}

func (d *Daemon) syncView() SyncView {
	addr := d.address()
	d.mu.Lock()
	defer d.mu.Unlock()
	s := SyncView{State: d.last.State, Text: d.last.Text, Ahead: d.ahead, Behind: d.behind, Files: d.files, Remote: d.cfg.Remote, Branch: d.cfg.Branch}
	if d.cfg.Remote != "" {
		s.Remote = addr
	}
	if !d.lastOK.IsZero() {
		s.LastOK = d.lastOK.UnixMilli()
	}
	for p, h := range d.state.Held {
		if h.Reason == engine.ReasonUnsaved {
			why := "waits until it is saved or closed in Godot"
			if h.For != "" {
				why = "was removed by others, but stays until " + hub.CleanLine(h.For) + ", which uses it, is saved or closed in Godot"
			}
			s.Waiting = append(s.Waiting, Wait{p, why})
		} else if h.Reason == engine.ReasonOwn {
			s.Waiting = append(s.Waiting, Wait{p, "stays different on this computer, as decided here. To take the shared one: jam restore " + hub.CleanLine(p) + " HEAD"})
		}
	}
	sort.Slice(s.Waiting, func(i, j int) bool { return s.Waiting[i].Path < s.Waiting[j].Path })
	if d.checkOK != nil {
		s.Check = map[bool]string{true: "passes", false: "fails"}[*d.checkOK]
	}
	switch {
	case d.last.State == "":
		s.State, s.Line = "starting", "starting"
	case d.last.State == "ok" && d.cfg.Remote == "":
		s.Line = "recording locally; no shared git address yet"
	case d.last.State == "ok":
		s.Line = "in sync"
	case d.last.State == "offline":
		s.Line = fmt.Sprintf("offline, %d changes waiting to be shared (%s)", d.ahead, first(d.last.Text))
	default:
		s.Line = d.last.State + ": " + d.last.Text
	}
	return s
}

func first(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return s[:i]
	}
	return s
}

// redact removes a password or token someone put into the git address.
func redact(u string) string { return gitx.Redact(u) }

func (d *Daemon) syncLine() string { return d.syncView().Line }

func (d *Daemon) view() FullView {
	v := FullView{View: d.hub.View(), Sync: d.syncView(), Version: Version}
	d.mu.Lock()
	v.History = d.history
	d.mu.Unlock()
	v.Widgets, v.Settings = widget.Load(d.repo.Root, d.hub.Human(), time.Now())
	return v
}

func (d *Daemon) events(w http.ResponseWriter, r *http.Request) {
	f, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", 500)
		return
	}
	if d.streams.Add(1) > maxStreams {
		d.streams.Add(-1)
		http.Error(w, "too many dashboards are open", http.StatusServiceUnavailable)
		return
	}
	defer d.streams.Add(-1)
	c := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	beat := time.NewTicker(20 * time.Second)
	defer beat.Stop()
	for {
		ch, _ := d.hub.Changed()
		b, err := json.Marshal(d.view())
		if err != nil {
			return
		}
		_ = c.SetWriteDeadline(time.Now().Add(2 * slow))
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return
		}
		f.Flush()
		select {
		case <-ch:
		case <-beat.C:
		case <-r.Context().Done():
			return
		case <-d.stop:
			return
		}
		time.Sleep(120 * time.Millisecond) // several changes at once are one update
	}
}

func (d *Daemon) widgetDoc(w http.ResponseWriter, r *http.Request) {
	ws, st := widget.Load(d.repo.Root, d.hub.Human(), time.Now())
	key := r.PathValue("scope") + "/" + r.PathValue("file")
	for _, x := range ws {
		if x.Key != key || x.Type != "html" || x.Broken {
			continue
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// The widget was written by an agent, maybe someone else's. It runs in
		// a sandbox without access to the dashboard, cookies or the network.
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; webrtc 'block'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: http://"+r.Host+"/files/; font-src data: http://"+r.Host+"/files/; media-src data:; frame-ancestors 'self'")
		// That policy has gaps: a frame inside the widget gets WebRTC back, and
		// rel=prerender loads any address. This newer header (Chrome 152) closes
		// them, and also covers DNS lookups ahead of time.
		w.Header().Set("Connection-Allowlist", `("http://`+r.Host+`/files/*")`)
		w.Header().Set("X-DNS-Prefetch-Control", "off")
		pre, _ := assets.ReadFile("assets/widget-head.html")
		theme := st.Theme
		if q := r.URL.Query().Get("theme"); q == "light" || q == "dark" {
			theme = q
		}
		head := strings.ReplaceAll(string(pre), "{{THEME}}", theme)
		if st.Accent != "" {
			head += "<style>:root{--accent:" + st.Accent + "!important}</style>"
		}
		_, _ = io.WriteString(w, head+x.Doc)
		return
	}
	http.NotFound(w, r)
}

var imageTypes = map[string]string{".woff2": "font/woff2", ".woff": "font/woff", ".ttf": "font/ttf", ".otf": "font/otf", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml"}

func (d *Daemon) projectImage(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("path")
	t := imageTypes[strings.ToLower(filepath.Ext(p))]
	if t == "" {
		http.Error(w, "only images and fonts are available here", http.StatusForbidden)
		return
	}
	full, err := widget.Inside(d.repo.Root, p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", t)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	_, _ = w.Write(b)
}

// inside returns the folder of an open Godot project, relative to the repository.
func (d *Daemon) inside(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	p, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	root, err := filepath.EvalSymlinks(d.repo.Root)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// editor receives what the Godot plugin sees.
func (d *Daemon) editor(e hub.Editor, root string, run []string, since int64, acks map[string]int64) any {
	d.mu.Lock()
	sub, behind := d.godot, d.state.Behind
	d.mu.Unlock()
	if s, ok := d.inside(root); ok { // there may be several Godot projects
		sub = s
	}
	fix := func(p string) string {
		p, _, _ = strings.Cut(strings.TrimPrefix(p, "res://"), "::") // a script inside a scene is saved with it
		if p == "" || strings.Contains(p, "://") {
			return ""
		}
		if sub != "" && sub != "-" && sub != "." {
			p = sub + "/" + p
		}
		return p
	}
	e.Scene, e.Script = fix(e.Scene), fix(e.Script)
	var un []string
	for _, p := range e.Unsaved {
		if p = fix(p); p != "" {
			un = append(un, p)
		}
	}
	e.Unsaved = un
	saved := map[string]string{}
	for p, sum := range e.Saved {
		if p = fix(p); p != "" {
			saved[p] = sum
		}
	}
	e.Saved = saved
	var in []string
	for _, p := range run {
		if p = fix(p); p != "" {
			in = append(in, p)
		}
	}
	d.running.set(e.PID, in)
	mine := map[string]int64{}
	for p, g := range acks {
		if p = fix(p); p != "" {
			mine[p] = g
		}
	}
	d.oldPlugin(e)
	ch, gens, next := d.hub.SetEditor(e, since, mine)
	if d.hub.LostTrack(since) {
		// jam or the editor's connection was away. Name again what this editor
		// has not taken in, or it would go on showing the old version.
		for p, l := range behind {
			if s := l[len(l)-1]; !contains(ch, p) && d.hub.EditorHolds(p, s.Gen, s.At) {
				ch, gens[p] = append(ch, p), s.Gen
			}
		}
	}
	out := []string{}
	num := map[string]int64{}
	for _, p := range ch {
		if sub != "" && sub != "-" && sub != "." {
			if !strings.HasPrefix(p, sub+"/") {
				continue
			}
			g := gens[p]
			p = strings.TrimPrefix(p, sub+"/")
			gens[p] = g
		}
		out = append(out, "res://"+p)
		num["res://"+p] = gens[p]
	}
	d.mu.Lock()
	var held []string
	for p, h := range d.state.Held {
		if h.Reason == engine.ReasonUnsaved {
			held = append(held, "res://"+strings.TrimPrefix(p, sub+"/"))
		}
	}
	d.mu.Unlock()
	return map[string]any{"changed": out, "gens": num, "next": next, "waiting": held}
}

// ---- Commands

type exitErr struct {
	code int
	msg  string
}

func (e exitErr) Error() string { return e.msg }

func (d *Daemon) key(q Req) string {
	if q.As != "" {
		return d.hub.Resolve(q.As)
	}
	return hub.Terminal // a human at a terminal, who must not use up an agent's news
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		out = append(out, strings.TrimPrefix(strings.TrimSpace(x), "@"))
	}
	return out
}

func splitOptions(s string) []string {
	sep := "|"
	if !strings.Contains(s, "|") {
		sep = ","
	}
	var out []string
	for _, x := range strings.Split(s, sep) {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func (d *Daemon) command(q Req, gone <-chan struct{}) Res {
	key := d.key(q)
	// An agent that only gives its name counts from its first command on, or
	// messages sent to it before it first looks would be lost.
	named := q.As != "" && !d.hub.Has(key)
	if (named || strings.HasPrefix(key, "run:") || strings.HasPrefix(key, "mcp:")) && !quietCmd[q.Cmd] {
		d.hub.Hello(key, "", "work") // no hooks tell us, so every call is a sign of life
	}
	text, data, err := d.do(q, key, gone)
	if err == nil && !quietCmd[q.Cmd] {
		// What was confirmed must survive a crash.
		if serr := d.hub.Save(); serr != nil {
			log.Printf("could not save: %v", serr)
		}
	}
	r := Res{OK: err == nil, Text: text, Data: data}
	if err != nil {
		r.Code = 1
		var x exitErr
		if errors.As(err, &x) {
			r.Code = x.code
		}
		if r.Text != "" {
			r.Text += "\n"
		}
		r.Text += err.Error()
	}
	// Only a caller that says who it is may use up that agent's news. Without
	// a name it could be a human's terminal, or jam talking to itself.
	if q.As != "" && !quietCmd[q.Cmd] && q.Cmd != "inbox" && q.Cmd != "wait" && q.Flags["json"] == "" && d.hub.Has(key) {
		if n := d.hub.Pull(key, false); len(n) > 0 {
			r.News = newsHead + d.hub.Render(key, n)
		}
	}
	return r
}

// quietCmd are commands programs send, not agents.
var quietCmd = map[string]bool{"ping": true, "hello": true, "bye": true, "parked": true, "shutdown": true, "idle": true}

func (d *Daemon) path(q Req, p string) (string, error) {
	rel, ok := relPath(d.repo.Root, q.Cwd, p)
	if !ok {
		return "", fmt.Errorf("%s is outside this project", p)
	}
	return rel, nil
}

func (d *Daemon) do(q Req, key string, gone <-chan struct{}) (string, any, error) {
	f := q.Flags
	arg := func(i int) string {
		if i < len(q.Args) {
			return q.Args[i]
		}
		return ""
	}
	switch q.Cmd {
	case "ping":
		return "ok", nil, nil
	case "hello": // an agent without hooks introduces itself
		name := d.hub.Hello(key, arg(0), "")
		if f["brief"] != "" {
			return d.briefing(key, name), name, nil
		}
		return name, name, nil
	case "bye":
		return d.hub.Hello(key, "", "end"), nil, nil
	case "idle":
		d.hub.Hello(key, "", "idle")
		return "Noted: you are free. End your turn now; if you can be woken, you will be.", nil, nil
	case "parked":
		since, news := d.hub.Parked(key)
		return "", map[string]any{"since": since, "news": news}, nil
	case "shutdown":
		d.quit()
		return "stopping", nil, nil
	case "status":
		v := d.view()
		return statusText(v, d.run.Port), v, nil
	case "sync":
		r := d.syncAndWait()
		if r.State == "ok" && r.Pulled > 0 {
			r = d.syncAndWait()
		}
		line := d.syncLine()
		if r.State == "error" || r.State == "paused" {
			return "", r, exitErr{1, line}
		}
		if r.State == "offline" {
			return "", r, exitErr{4, line}
		}
		return line, r, nil
	case "say":
		text := strings.Join(q.Args, " ")
		m, err := d.hub.Say(key, text, splitList(f["to"]), f["re"], f["quiet"] != "")
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("Sent to %s as %s. If you need the reply before you go on: jam wait", strings.Join(m.To, ", "), m.ID), m, nil
	case "inbox":
		if key == hub.Terminal {
			n := d.hub.Recent(15)
			if len(n) == 0 {
				return "Nothing yet.", n, nil
			}
			return "The latest news here (your agents get them by themselves):\n\n" + d.hub.Render(key, n), n, nil
		}
		n := d.hub.Pull(key, false)
		if len(n) == 0 {
			return "Nothing new.", []hub.Notice{}, nil
		}
		return newsHead + d.hub.Render(key, n), n, nil
	case "wait":
		dur := 10 * time.Minute
		if f["timeout"] != "" {
			x, err := parseDuration(f["timeout"])
			if err != nil {
				return "", nil, err
			}
			dur = x
		}
		stop := make(chan struct{})
		go func() {
			select {
			case <-time.After(dur):
			case <-gone:
			case <-d.stop:
			}
			close(stop)
		}()
		n, why := d.hub.WaitFor(key, stop)
		select {
		case <-gone:
			d.hub.GiveBack(key, n)
		default:
		}
		if len(n) > 0 {
			return newsHead + d.hub.Render(key, n), n, nil
		}
		if why == "replaced" {
			return "", nil, exitErr{4, "another jam wait for the same agent took over"}
		}
		return "", nil, exitErr{4, fmt.Sprintf("nothing arrived within %s", dur)}
	case "claim":
		args := q.Args
		why := f["why"]
		if why == "" && len(args) > 1 && (strings.Contains(args[len(args)-1], " ") || !looksLikePath(args[len(args)-1])) {
			why, args = args[len(args)-1], args[:len(args)-1]
		}
		var areas []string
		for _, a := range args {
			if strings.ContainsAny(a, "*?[") || !looksLikePath(a) {
				areas = append(areas, a)
				continue
			}
			p, err := d.path(q, a)
			if err != nil {
				return "", nil, err
			}
			areas = append(areas, p)
		}
		var dur time.Duration
		if f["for"] != "" {
			x, err := parseDuration(f["for"])
			if err != nil {
				return "", nil, err
			}
			dur = x
		}
		c, over, err := d.hub.Claim(key, areas, why, dur)
		if err != nil {
			return "", nil, err
		}
		t := fmt.Sprintf("Claimed %s until %s (%s). Release it when done: jam release", strings.Join(c.Areas, ", "), time.UnixMilli(c.Expires).Format("15:04"), c.ID)
		if len(over) > 0 {
			t += "\nNote, there is an overlap:\n- " + strings.Join(over, "\n- ") + "\nAgree with them before you start: jam say --to NAME \"...\""
		}
		return t, c, nil
	case "release":
		var what []string
		for _, a := range q.Args {
			if p, ok := relPath(d.repo.Root, q.Cwd, a); ok && looksLikePath(a) {
				what = append(what, p)
			}
			what = append(what, a)
		}
		n := d.hub.Release(key, what)
		if n == 0 && len(what) > 0 {
			return "", nil, fmt.Errorf("you have no claim on %s", strings.Join(q.Args, ", "))
		}
		return fmt.Sprintf("Released %d claim(s).", n), n, nil
	case "intent":
		d.hub.Hello(key, "", "")
		d.hub.SetIntent(key, strings.Join(q.Args, " "))
		return "Others now see what you are working on.", nil, nil
	case "look":
		if len(q.Args) == 0 {
			return "", nil, errors.New("which file? jam look <path>")
		}
		var out []string
		all := map[string][]hub.Overlap{}
		for _, a := range q.Args {
			p, err := d.path(q, a)
			if err != nil {
				return "", nil, err
			}
			os := d.hub.Look(p, key)
			all[p] = os
			if len(os) == 0 {
				out = append(out, p+": nobody else is on this")
			}
			for _, o := range os {
				out = append(out, o.Text)
			}
		}
		return strings.Join(out, "\n"), all, nil
	case "conflicts":
		return d.conflictsText(d.hub.Name(key))
	case "resolve":
		if arg(0) == "" {
			return "", nil, errors.New("which conflict? jam resolve <id> (see jam conflicts)")
		}
		id := arg(0)
		if looksLikePath(id) && !strings.HasPrefix(id, "c") || strings.Contains(id, "/") {
			if p, err := d.path(q, id); err == nil {
				id = p
			}
		}
		if f["take"] == "" && f["force"] == "" {
			for _, c := range d.eng.Snapshot().Conflicts {
				if (c.Path == id || c.ID == id || strings.HasPrefix(c.ID, id+"-")) && d.hub.SavedOver(c.Path) {
					return "", nil, fmt.Errorf("your human saved %s in Godot after you had written it, so your result is probably gone from the file. Look at it, combine both again (ask them to reload the scene first), then run this again", c.Path)
				}
			}
		}
		c, text, err := d.eng.Resolve(id, f["take"], f["force"] != "")
		if err != nil {
			return "", nil, err
		}
		d.hub.DiskChanged(c.Path)
		st := d.eng.Snapshot() // may take a while, so not while holding a lock
		d.mu.Lock()
		d.state = st
		d.mu.Unlock()
		d.hub.SyncConflicts(st.Conflicts)
		d.hub.Touch(key, c.Path)
		who := c.TheirsBy.Agent
		if who == "" {
			who = c.TheirsBy.Human
		}
		if who != "" && f["quiet"] == "" {
			note := f["note"]
			if note == "" {
				note = map[string]string{"theirs": "kept your version", "ours": "used our version instead of yours", "": "combined both sides"}[f["take"]]
				if f["take"] == "ours" && f["force"] == "" && (c.Runs || strings.Contains(text, "not shared")) {
					note = "this computer keeps a version of its own, yours stays the shared one"
				}
			}
			_, _ = d.hub.Say(key, fmt.Sprintf("Conflict %s in %s is resolved: %s. Please read the file again before you edit it.", c.ID, c.Path, note), []string{strings.TrimSpace(strings.Split(who, ",")[0])}, "", true)
		}
		go d.syncAndWait()
		return fmt.Sprintf("%s: %s, %s. It is being shared now.", c.ID, c.Path, text), c, nil
	case "ask":
		dec, err := d.hub.Ask(key, strings.Join(q.Args, " "), f["context"], splitOptions(f["options"]), splitList(f["to"]))
		if err != nil {
			return "", nil, err
		}
		t := fmt.Sprintf("Asked %s as %s.", strings.Join(dec.Humans, ", "), dec.ID)
		if me := d.hub.Human(); containsStr(dec.Humans, me) {
			t += fmt.Sprintf(" Now ask your own human (%s) too, here in this session, and pass it on: jam answer %s \"...\".", me, dec.ID)
		}
		t += " You will be told as soon as it is decided; until then work on something that does not depend on it, or run: jam wait"
		return t, dec, nil
	case "answer":
		dec, err := d.hub.Answer(key, arg(0), strings.Join(rest(q.Args, 1), " "))
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("Recorded for %s. %s will hear about it.", dec.ID, dec.By), dec, nil
	case "decide":
		dec, err := d.hub.Decide(key, arg(0), strings.Join(rest(q.Args, 1), " "))
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("Decided %s: %s. Everyone is told.", dec.ID, dec.Outcome), dec, nil
	case "decisions":
		v := d.hub.View()
		var b strings.Builder
		for _, x := range v.Decisions {
			if x.Outcome != "" {
				fmt.Fprintf(&b, "%s  decided   %q → %s\n", x.ID, x.Question, x.Outcome)
				continue
			}
			var as []string
			for _, h := range x.Humans {
				if a, ok := x.Answers[h]; ok {
					as = append(as, h+": "+a)
				} else {
					as = append(as, h+": (no answer yet)")
				}
			}
			fmt.Fprintf(&b, "%s  open      %q asked by %s. %s\n", x.ID, x.Question, x.By, strings.Join(as, "; "))
		}
		if b.Len() == 0 {
			return "No decisions yet.", v.Decisions, nil
		}
		return strings.TrimRight(b.String(), "\n"), v.Decisions, nil
	case "log", "history":
		p := ""
		if arg(0) != "" {
			x, err := d.path(q, arg(0))
			if err != nil {
				return "", nil, err
			}
			p = x
		}
		vs, err := d.eng.History(p, 25)
		if err != nil {
			return "", nil, err
		}
		var b strings.Builder
		for _, v := range vs {
			who := v.By.Agent
			if who == "" {
				who = v.By.Human
			}
			fmt.Fprintf(&b, "%s  %s  %-10s %s", v.Commit, time.Unix(v.At, 0).Format("Jan 02 15:04:05"), who, strings.TrimPrefix(v.Title, "jam: "+v.By.Human+": "))
			if v.By.Intent != "" {
				fmt.Fprintf(&b, "  (%s)", v.By.Intent)
			}
			b.WriteString("\n")
		}
		if b.Len() == 0 {
			return "No history yet.", vs, nil
		}
		if p != "" {
			b.WriteString("Bring a version back with: jam restore " + p + " <version>")
		}
		return strings.TrimRight(b.String(), "\n"), vs, nil
	case "restore":
		if f["deleted"] != "" {
			n, err := d.eng.RestoreDeleted()
			if err != nil {
				return "", nil, err
			}
			go d.syncAndWait()
			return fmt.Sprintf("Brought back %d file(s).", n), n, nil
		}
		if len(q.Args) < 2 {
			return "", nil, errors.New("jam restore <file> <version>  (versions: jam history <file>)  or  jam restore --deleted")
		}
		p, err := d.path(q, arg(0))
		if err != nil {
			return "", nil, err
		}
		if err := d.eng.Restore(p, arg(1)); err != nil {
			return "", nil, err
		}
		d.hub.Touch(key, p)
		d.hub.DiskChanged(p)
		return fmt.Sprintf("%s is back at version %s and will be shared like any edit.", p, arg(1)), nil, nil
	case "pause":
		if err := d.eng.Pause(); err != nil {
			return "", nil, err
		}
		go d.syncAndWait()
		return "Sync is paused. Files stay as they are on every side until: jam resume", nil, nil
	case "resume":
		if err := d.eng.Resume(f["allow-deletes"] != "", f["accept-remote"] != ""); err != nil {
			return "", nil, err
		}
		r := d.syncAndWait()
		if r.State != "ok" && r.State != "offline" {
			return "", nil, exitErr{1, d.syncLine()}
		}
		return d.syncLine(), nil, nil
	case "dashboard":
		v := d.view()
		var b strings.Builder
		fmt.Fprintf(&b, "http://localhost:%d\n", d.run.Port)
		for _, w := range v.Widgets {
			st := w.Size + ", " + w.Place + ", order " + fmt.Sprint(w.Order)
			if w.Hidden {
				st = "hidden"
			}
			src := w.File
			if src == "" {
				src = "built in"
			}
			fmt.Fprintf(&b, "- %s (%s): %s\n", w.Title, src, st)
			for _, p := range w.Problems {
				fmt.Fprintf(&b, "    problem: %s\n", p)
			}
		}
		for _, p := range v.Settings.Problems {
			fmt.Fprintf(&b, "problem: %s\n", p)
		}
		b.WriteString("How to change it: jam guide widgets")
		return b.String(), v.Widgets, nil
	}
	return "", nil, exitErr{2, "unknown command " + q.Cmd + ". See: jam help"}
}

func rest(l []string, n int) []string {
	if len(l) <= n {
		return nil
	}
	return l[n:]
}

func looksLikePath(s string) bool {
	return !strings.Contains(s, " ") && (strings.ContainsAny(s, "./\\*") || filepath.Ext(s) != "")
}

func parseDuration(s string) (time.Duration, error) {
	if x, err := time.ParseDuration(s); err == nil && x > 0 {
		return x, nil
	}
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n > 0 && strings.Trim(s, "0123456789") == "" {
		return time.Duration(n) * time.Minute, nil
	}
	return 0, fmt.Errorf("%q is not a duration. Use 90s, 20m or 2h", s)
}

func (d *Daemon) conflictsText(me string) (string, any, error) {
	d.mu.Lock()
	st := d.state
	d.mu.Unlock()
	var mine []*engine.Conflict
	for _, c := range st.Conflicts {
		mine = append(mine, c)
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].At < mine[j].At })
	v := d.hub.View()
	solver := map[string]string{}
	for _, c := range v.Conflicts {
		if solver[c.ID] = c.Solver; c.Solver == me {
			solver[c.ID] = ""
		}
	}
	var b strings.Builder
	for _, c := range mine {
		b.WriteString(hub.ConflictText(c, false, solver[c.ID]) + "\n\n")
	}
	for _, c := range v.Conflicts {
		if st.Conflicts[c.ID] == nil {
			fmt.Fprintf(&b, "%s in %s is being resolved by %s on another computer.\n", c.ID, c.Path, c.Solver)
		}
	}
	if b.Len() == 0 {
		return "No open conflicts.", mine, nil
	}
	return strings.TrimSpace(b.String()), mine, nil
}

func statusText(v FullView, port int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Sync: %s", v.Sync.Line)
	if v.Sync.Remote != "" {
		fmt.Fprintf(&b, " · %s (branch %s)", v.Sync.Remote, v.Sync.Branch)
	}
	b.WriteString("\n")
	for _, w := range v.Sync.Waiting {
		fmt.Fprintf(&b, "Held back: %s %s\n", w.Path, w.Why)
	}
	if v.Sync.Check != "" {
		fmt.Fprintf(&b, "Check: %s\n", v.Sync.Check)
	}
	for _, p := range v.Peers {
		state := "online"
		if !p.Online {
			state = "offline"
		}
		me := ""
		if p.Me {
			me = " (this computer)"
		}
		if p.Branch != "" && v.Sync.Branch != "" && p.Branch != v.Sync.Branch {
			state += fmt.Sprintf(", but on the branch %s: files are NOT shared with you", p.Branch)
		}
		fmt.Fprintf(&b, "%s%s: %s\n", p.Human, me, state)
		for _, a := range p.Agents {
			w := "idle"
			if a.Working {
				w = "working"
			}
			fmt.Fprintf(&b, "  %s: %s", a.Name, w)
			if a.Intent != "" {
				fmt.Fprintf(&b, ", %s", a.Intent)
			}
			b.WriteString("\n")
		}
		for _, c := range p.Claims {
			fmt.Fprintf(&b, "  claim %s by %s: %s %s\n", c.ID, c.Agent, strings.Join(c.Areas, " "), c.Why)
		}
		if e := p.Editor; e != nil && e.Scene != "" {
			fmt.Fprintf(&b, "  in Godot: %s", e.Scene)
			if len(e.Unsaved) > 0 {
				fmt.Fprintf(&b, " (unsaved: %s)", strings.Join(e.Unsaved, ", "))
			}
			b.WriteString("\n")
		}
	}
	for _, c := range v.Conflicts {
		fmt.Fprintf(&b, "Conflict %s in %s: %s is on it\n", c.ID, c.Path, orStr(c.Solver, "nobody yet"))
	}
	n := 0
	for _, x := range v.Decisions {
		if x.Outcome == "" {
			n++
		}
	}
	if n > 0 {
		fmt.Fprintf(&b, "%d open decision(s): jam decisions\n", n)
	}
	fmt.Fprintf(&b, "Dashboard: http://localhost:%d", port)
	return b.String()
}

func orStr(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

// oldPlugin tells the human, through an agent, that the running editor still
// has an earlier version of the plugin loaded. Only a restart changes that:
// replacing a script under a running editor can crash it.
func (d *Daemon) oldPlugin(e hub.Editor) {
	if e.Plugin < addonVersion() && d.hub.Once(fmt.Sprintf("oldplugin:%d:%d", e.PID, addonVersion()), 6*time.Hour) {
		d.hub.Warn("plugin", "Godot still runs an older version of jam's plugin, which protects your unsaved work less well. Please ask your human to save everything and restart Godot once.")
	}
}
