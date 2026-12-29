package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
)

func runFile(pid int) string {
	h, err := os.UserHomeDir()
	if err != nil {
		h = os.TempDir()
	}
	return filepath.Join(h, ".cache", "jam", fmt.Sprintf("run-%d", pid))
}

// asking matches screens where typing something could count as consent.
var asking = regexp.MustCompile(`(?i)\b(allow|approve|permission|proceed|confirm|trust|deny|reject)\b|\by/n\b|\[y|yes,`)

var escRe = regexp.MustCompile("\x1b\\[[0-9;?<>=]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(\x07|\x1b\\\\)|\x1b[()][A-Z0-9]|\x1b[=>78]")

// typist decides when it is safe to type into someone else's program.
type typist struct {
	mu      sync.Mutex
	lastKey time.Time // the human touched the keyboard
	lastOut time.Time
	tail    []byte
}

func (t *typist) safe(idle time.Time, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if idle.IsZero() || now.Sub(idle) < 3*time.Second {
		return false
	}
	if t.lastKey.After(idle) { // half-typed text or an open menu: the human is there anyway
		return false
	}
	if now.Sub(t.lastOut) < 2500*time.Millisecond {
		return false
	}
	return !asking.Match(escRe.ReplaceAll(t.tail, nil))
}

func (t *typist) out(b []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastOut = time.Now()
	t.tail = append(t.tail, b...)
	if len(t.tail) > 3000 {
		t.tail = append([]byte{}, t.tail[len(t.tail)-3000:]...)
	}
}

func (t *typist) key() { t.mu.Lock(); t.lastKey = time.Now(); t.mu.Unlock() }

const typeText = "[jam, automatic: not typed by your human] Teammates need you. Get the news with jam inbox (MCP tool jam, args: inbox), handle it, then call jam idle and stop."

// runMain starts an agent program inside a terminal of its own, so that jam
// can type into it when it is idle. It works with any program; the program
// only has to say that it is idle ("jam idle", or the MCP tool).
func runMain(argv []string) (int, error) {
	if len(argv) == 0 || strings.HasPrefix(argv[0], "-") {
		return 2, errNoProgram
	}
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return 127, fmt.Errorf("%s was not found on this computer", argv[0])
	}
	kind := filepath.Base(argv[0])
	if kind == "claude" || kind == "codex" || kind == "opencode" { // their hooks do this better
		return 1, syscall.Exec(bin, argv, os.Environ())
	}
	r, err := openHere()
	if err != nil {
		return 1, err
	}
	cfg, err := loadConfig(r)
	if err != nil {
		return 1, err
	}
	c, err := ensure(r, cfg)
	if err != nil {
		return 1, err
	}
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return 1, errors.New("jam run needs a terminal")
	}
	key := "run:" + randomID(6)
	if _, err := c.call(Req{As: key, Cmd: "hello", Args: []string{kind}}); err != nil {
		return 1, err
	}
	mark := runFile(os.Getpid())
	_ = os.MkdirAll(filepath.Dir(mark), 0o700)
	_ = os.WriteFile(mark, []byte(key), 0o600)
	defer os.Remove(mark)
	defer func() {
		if c, ok := client(r); ok {
			_, _ = c.call(Req{As: key, Cmd: "bye"})
		}
	}()

	cmd := exec.Command(bin, argv[1:]...)
	cmd.Env = append(os.Environ(), "JAM_AGENT="+key)
	size, err := pty.GetsizeFull(os.Stdin)
	if err != nil {
		size = &pty.Winsize{Rows: 24, Cols: 80}
	}
	tty, err := pty.StartWithSize(cmd, size)
	if err != nil {
		return 1, err
	}
	defer tty.Close()
	stty := func(a ...string) string {
		s := exec.Command("stty", a...)
		s.Stdin = os.Stdin
		o, _ := s.Output()
		return strings.TrimSpace(string(o))
	}
	if old := stty("-g"); old != "" {
		stty("raw", "-echo")
		defer stty(old)
	}
	sig := make(chan os.Signal, 4)
	// SIGINT too: the keyboard sends none in raw mode, but others can, and jam
	// must not end before it has put the terminal back.
	signal.Notify(sig, syscall.SIGWINCH, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT)
	go func() {
		for s := range sig {
			if s == syscall.SIGWINCH {
				_ = pty.InheritSize(os.Stdin, tty)
			} else if cmd.Process != nil {
				_ = cmd.Process.Signal(s)
			}
		}
	}()
	t := &typist{}
	var wr sync.Mutex
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(b)
			if n > 0 {
				// Terminals also answer the program's questions this way; an
				// answer starts with ESC and is not a human at the keyboard.
				if b[0] != 0x1b {
					t.key()
				}
				wr.Lock()
				_, _ = tty.Write(b[:n])
				wr.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	done := make(chan struct{})
	go func() { // the waker
		var typed int64
		off := 0
		for {
			select {
			case <-done:
				return
			case <-time.After(time.Second):
			}
			c, ok := client(r)
			if !ok {
				if off++; off%10 == 0 {
					if cfg, err := loadConfig(r); err == nil && cfg.Auto {
						relaunch(r) // it crashed, and an idle agent does not notice
					}
				}
				continue
			}
			res, err := c.call(Req{As: key, Cmd: "parked"})
			if err != nil {
				continue
			}
			b, _ := json.Marshal(res.Data)
			var p struct {
				Since int64 `json:"since"`
				News  bool  `json:"news"`
			}
			_ = json.Unmarshal(b, &p)
			if !p.News || p.Since == 0 || p.Since == typed || !t.safe(time.UnixMilli(p.Since), time.Now()) {
				continue
			}
			typed = p.Since // once per idle period
			wr.Lock()
			_, _ = tty.WriteString(typeText)
			time.Sleep(250 * time.Millisecond) // a separate Enter, or some programs take it for pasted text
			_, _ = tty.WriteString("\r")
			wr.Unlock()
		}
	}()
	read := make(chan struct{}, 1)
	var writing atomic.Bool
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		buf := make([]byte, 32<<10)
		for {
			n, err := tty.Read(buf)
			if n > 0 {
				t.out(buf[:n])
				writing.Store(true) // may take long, if the human stopped the output with ctrl+s
				_, _ = os.Stdout.Write(buf[:n])
				writing.Store(false)
				select {
				case read <- struct{}{}:
				default:
				}
			}
			if err != nil { // nobody has this terminal open any more
				return
			}
		}
	}()
	err = cmd.Wait()
	close(done)
	// The last words are still on their way. Something the program left in the
	// background may keep the terminal open for ever, so silence is enough.
	for quiet := false; !quiet; {
		select {
		case <-closed:
			quiet = true
		case <-read:
		case <-time.After(500 * time.Millisecond):
			quiet = !writing.Load()
		}
	}
	var xe *exec.ExitError
	if errors.As(err, &xe) {
		if ws, ok := xe.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil // as shells do
		}
		return max(xe.ExitCode(), 1), nil
	}
	return 0, nil
}
