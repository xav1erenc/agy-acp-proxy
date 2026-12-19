//go:build !windows

package accountenv

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const (
	// maxLoginTail bounds the terminal output kept for URL scanning and
	// error context.
	maxLoginTail = 64 << 10
	// urlPollInterval is how often the captured browser URL is checked.
	urlPollInterval = 200 * time.Millisecond
	// outputDrainGrace is how long child output is drained after exit
	// before the pseudo-terminal is closed.
	outputDrainGrace = 500 * time.Millisecond
)

func ptySupported() bool { return true }

// loginWithPTY runs the official CLI on a private pseudo-terminal so agy sees
// a real interactive terminal even when this process was started with piped
// stdio (a GUI wrapper, ACP client, or script). Output is relayed to the
// caller, stdin is relayed into the terminal, and the sign-in URL agy hands to
// $BROWSER is captured so it can be printed and opened with the operator's
// real browser. The child stays in the caller's process group, so terminal
// signals reach it exactly as they do in direct-attach mode.
func loginWithPTY(cmd *exec.Cmd, opt LoginOptions) error {
	stdout := io.Writer(opt.Stdout)
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := io.Writer(opt.Stderr)
	if stderr == nil {
		stderr = io.Discard
	}

	helperDir, err := os.MkdirTemp("", "agy-login-")
	if err != nil {
		return fmt.Errorf("create login helper dir: %w", err)
	}
	defer os.RemoveAll(helperDir)

	// agy opens its sign-in URL with $BROWSER; record it here instead of
	// letting the environment's browser run on the operator's behalf so the
	// URL can be shown explicitly and opened with the real browser.
	urlFile := filepath.Join(helperDir, "url")
	browser := filepath.Join(helperDir, "browser")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + urlFile + "'\n"
	if err := os.WriteFile(browser, []byte(script), 0o700); err != nil {
		return fmt.Errorf("write browser capture helper: %w", err)
	}
	origBrowser := envValue(cmd.Env, "BROWSER")
	// os/exec keeps the last value for duplicate keys, so the overrides win.
	// Keep the pre-override environment for the direct-attach fallback.
	baseEnv := cmd.Env
	cmd.Env = append(cmd.Env, "BROWSER="+browser, "TERM=xterm-256color")

	ptmx, err := pty.StartWithAttrs(cmd, winsizeFor(opt.Stdout), cmd.SysProcAttr)
	if err != nil {
		// No pseudo-terminal available (fd exhaustion, missing device):
		// attach the caller's stdio directly rather than failing outright.
		cmd.Env = baseEnv
		fmt.Fprintf(stderr, "warning: pseudo-terminal login unavailable (%v); attaching the terminal directly\n", err)
		return runDirect(cmd, opt)
	}
	defer ptmx.Close()

	st := &ptyLogin{
		stdout:      stdout,
		stderr:      stderr,
		urlFile:     urlFile,
		origBrowser: origBrowser,
		seen:        map[string]bool{},
		opened:      map[string]bool{},
		done:        make(chan struct{}),
	}
	outputDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		st.relayOutput(ptmx)
	}()
	// stdin is relayed as bytes arrive; at EOF the pseudo-terminal stays
	// open so the browser-based flow can still complete.
	go st.relayInput(ptmx, opt.Stdin)
	go func() {
		defer close(watchDone)
		st.watchURLs()
	}()

	waitErr := cmd.Wait()
	close(st.done)
	<-watchDone
	// Catch a URL captured between the last poll and process exit.
	st.drainURLs()
	// Drain what the child printed; a stray inherited descriptor could
	// otherwise keep the relay blocked forever.
	select {
	case <-outputDone:
	case <-time.After(outputDrainGrace):
	}
	_ = ptmx.Close()
	<-outputDone

	if waitErr != nil {
		msg := "agy sign-in failed"
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			msg = fmt.Sprintf("agy sign-in exited with status %d", exitErr.ExitCode())
		}
		if tail := st.tailText(); tail != "" {
			msg += "; last output: " + tail
		}
		return fmt.Errorf("%s: %w", msg, waitErr)
	}
	return nil
}

// ptyLogin coordinates relaying and output analysis for one pseudo-terminal
// sign-in.
type ptyLogin struct {
	stdout io.Writer
	stderr io.Writer

	urlFile     string
	origBrowser string

	mu        sync.Mutex
	tail      []byte
	seen      map[string]bool
	opened    map[string]bool
	inputSeen bool
	answered  bool
	done      chan struct{}
}

func (p *ptyLogin) relayOutput(ptmx *os.File) {
	buf := make([]byte, 32<<10)
	for {
		n, err := ptmx.Read(buf)
		if n > 0 {
			_, _ = p.stdout.Write(buf[:n])
			p.processChunk(ptmx, buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (p *ptyLogin) processChunk(ptmx *os.File, chunk []byte) {
	p.mu.Lock()
	p.tail = append(p.tail, chunk...)
	if len(p.tail) > maxLoginTail {
		p.tail = append([]byte(nil), p.tail[len(p.tail)-maxLoginTail:]...)
	}
	// The operator cannot answer a prompt through a piped stdin; confirm the
	// default login method once, unless input already arrived for it.
	auto := !p.answered && !p.inputSeen && strings.Contains(stripANSI(string(p.tail)), menuPrompt)
	if auto {
		p.answered = true
	}
	urls := findSigninURLs(p.tail)
	p.mu.Unlock()

	if auto {
		_, _ = ptmx.Write([]byte("\r"))
	}
	for _, u := range urls {
		p.noteURL(u, false)
	}
}

// relayInput forwards operator input into the pseudo-terminal. On EOF the
// terminal is left open: the browser-based flow can still complete, and only
// the child's exit ends the login.
func (p *ptyLogin) relayInput(ptmx *os.File, in *os.File) {
	if in == nil {
		return
	}
	buf := make([]byte, 4<<10)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			p.mu.Lock()
			p.inputSeen = true
			p.mu.Unlock()
			if _, werr := ptmx.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *ptyLogin) watchURLs() {
	ticker := time.NewTicker(urlPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			p.drainURLs()
		}
	}
}

// drainURLs reads every URL the capture helper recorded so far.
func (p *ptyLogin) drainURLs() {
	data, err := os.ReadFile(p.urlFile)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		u := strings.TrimSpace(line)
		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			p.noteURL(u, true)
		}
	}
}

// noteURL reports a sign-in URL once. URLs captured from $BROWSER are
// authoritative — agy asked for them to be opened — so the operator's real
// browser is launched for those. URLs merely seen in output are only printed,
// since agy may have opened them itself.
func (p *ptyLogin) noteURL(u string, fromBrowser bool) {
	p.mu.Lock()
	first := !p.seen[u]
	p.seen[u] = true
	shouldOpen := fromBrowser && !p.opened[u]
	if shouldOpen {
		p.opened[u] = true
	}
	p.mu.Unlock()
	if first {
		fmt.Fprintf(p.stderr, "\nSign-in URL (open this in a browser to continue):\n  %s\n\n", u)
	}
	if shouldOpen && !p.openBrowser(u) {
		fmt.Fprintln(p.stderr, "(could not launch a browser automatically; open the URL manually)")
	}
}

// openBrowser launches the operator's real browser for a captured URL: their
// own $BROWSER when set, otherwise the platform opener. Launches are
// best-effort; the URL is already printed either way.
func (p *ptyLogin) openBrowser(u string) bool {
	if p.origBrowser != "" {
		if parts := strings.Fields(p.origBrowser); len(parts) > 0 {
			c := exec.Command(parts[0], append(parts[1:], u)...)
			if err := c.Start(); err == nil {
				go func() { _ = c.Wait() }()
				return true
			}
		}
	}
	if opener := browserOpener(); opener != "" {
		c := exec.Command(opener, u)
		if err := c.Start(); err == nil {
			go func() { _ = c.Wait() }()
			return true
		}
	}
	return false
}

func (p *ptyLogin) tailText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return screenTail(p.tail)
}

// winsizeFor sizes the pseudo-terminal to the caller's terminal when it has
// one, so wrapped output matches what the operator sees.
func winsizeFor(out *os.File) *pty.Winsize {
	if out != nil {
		if ws, err := unix.IoctlGetWinsize(int(out.Fd()), unix.TIOCGWINSZ); err == nil && ws.Row > 0 && ws.Col > 0 {
			return &pty.Winsize{Rows: ws.Row, Cols: ws.Col}
		}
	}
	return &pty.Winsize{Rows: 24, Cols: 80}
}
