//go:build !windows

package daemon_test

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

// fakeSigninURL is the URL fake-agy hands to $BROWSER in flow mode.
const fakeSigninURL = "https://accounts.google.com/o/oauth2/auth?client=fake&state=fake-state"

// syncBuffer is an io.Writer with a locked String for concurrent inspection.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// writeBrowserRecorder points $BROWSER at a script that records the URL it is
// asked to open, so tests can observe browser launches without a browser.
func writeBrowserRecorder(t *testing.T) (script, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "opened.log")
	script = filepath.Join(dir, "browser.sh")
	body := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + log + "'\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script, log
}

func waitForFileContains(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never contained %q (last error: %v, contents: %q)", path, want, err, data)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func accountTokenPath(t *testing.T, root, name string) string {
	t.Helper()
	cfg := loadCLIConfig(t, root)
	acc := cfg.AccountByName(name)
	if acc == nil {
		t.Fatalf("account %q missing", name)
	}
	return filepath.Join(acc.Home, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")
}

// failLogin reports a login failure with whatever output was captured. The
// process is killed and reaped first so the buffers are stable.
func failLogin(t *testing.T, cmd *exec.Cmd, out, errOut *syncBuffer, format string, args ...any) {
	t.Helper()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	t.Fatalf(format+"\nstdout=%q\nstderr=%q", append(args, out.String(), errOut.String())...)
}

// TestCLILoginPipedStdinUsesPTY drives `account login` with a piped stdin, as
// a GUI wrapper or script would. The CLI must run fake-agy on a private PTY:
// relay its menu, auto-answer the login-method prompt, capture the sign-in
// URL from $BROWSER, print it, and open the operator's real browser. The
// pasted callback code travels back through the stdin relay.
func TestCLILoginPipedStdinUsesPTY(t *testing.T) {
	ensureBinaries(t)
	t.Setenv("FAKE_AGY_LOGIN_FLOW", "1")
	browser, browserLog := writeBrowserRecorder(t)
	t.Setenv("BROWSER", browser)

	root := t.TempDir()
	writeCLIConfig(t, root)
	if out, errOut, code := runCLI(t, root, "account", "add", "ptylogin", "--no-login"); code != 0 {
		t.Fatalf("account add failed (%d): %s%s", code, out, errOut)
	}

	cmd := exec.Command(cliBinary, "account", "login", "ptylogin")
	cmd.Env = append(os.Environ(), "AGY_ACP_PROXY_HOME="+root)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr syncBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()

	var outBuf syncBuffer
	pasteCh := make(chan struct{})
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		menuSeen := false
		var pasteOnce sync.Once
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			fmt.Fprintln(&outBuf, line)
			if strings.Contains(line, "Select login method") {
				menuSeen = true
			}
			if menuSeen && strings.Contains(line, "paste the callback") {
				pasteOnce.Do(func() { close(pasteCh) })
			}
		}
	}()

	// The paste prompt only appears after the PTY auto-answer satisfied the
	// menu read; reaching it proves the auto-answer relay works.
	select {
	case <-pasteCh:
	case <-outDone:
		failLogin(t, cmd, &outBuf, &stderr, "login exited before the paste prompt")
	case <-time.After(20 * time.Second):
		failLogin(t, cmd, &outBuf, &stderr, "login never reached the paste prompt (PTY auto-answer broken?)")
	}
	if _, err := fmt.Fprintln(stdin, "PASTE-CODE"); err != nil {
		failLogin(t, cmd, &outBuf, &stderr, "write pasted code: %v", err)
	}
	_ = stdin.Close()
	// outDone closes when the CLI exits and the stdout pipe hits EOF; drain
	// fully before Wait, which closes the read end.
	select {
	case <-outDone:
	case <-time.After(20 * time.Second):
		failLogin(t, cmd, &outBuf, &stderr, "login did not exit after the pasted code")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("login failed: %v\nstdout=%q\nstderr=%q", err, outBuf.String(), stderr.String())
	}

	stdoutText := outBuf.String()
	if !strings.Contains(stdoutText, "Select login method") {
		t.Fatalf("menu output was not relayed from the PTY: %q", stdoutText)
	}
	if !strings.Contains(stdoutText, "signed in") {
		t.Fatalf("sign-in result was not relayed from the PTY: %q", stdoutText)
	}
	// The captured URL is announced on stderr even though agy never printed
	// it to the terminal itself.
	if !strings.Contains(stderr.String(), "Sign-in URL") || !strings.Contains(stderr.String(), fakeSigninURL) {
		t.Fatalf("captured sign-in URL not reported: %q", stderr.String())
	}
	// The operator's real browser was launched for the captured URL.
	waitForFileContains(t, browserLog, fakeSigninURL)
	if _, err := os.Stat(accountTokenPath(t, root, "ptylogin")); err != nil {
		t.Fatalf("login token metadata not created: %v", err)
	}
}

// TestCLILoginTTYStdinUsesDirectAttach drives `account login` with a real
// terminal on stdin. The CLI must attach fake-agy directly: no PTY relay, no
// $BROWSER interception — the environment's browser runs as invoked, and the
// operator answers the menu through their own terminal.
func TestCLILoginTTYStdinUsesDirectAttach(t *testing.T) {
	ensureBinaries(t)
	t.Setenv("FAKE_AGY_LOGIN_FLOW", "1")
	browser, browserLog := writeBrowserRecorder(t)
	t.Setenv("BROWSER", browser)

	root := t.TempDir()
	writeCLIConfig(t, root)
	if out, errOut, code := runCLI(t, root, "account", "add", "ttylogin", "--no-login"); code != 0 {
		t.Fatalf("account add failed (%d): %s%s", code, out, errOut)
	}

	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("open pty: %v", err)
	}
	defer ptmx.Close()

	cmd := exec.Command(cliBinary, "account", "login", "ttylogin")
	cmd.Env = append(os.Environ(), "AGY_ACP_PROXY_HOME="+root)
	cmd.Stdin = tty
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr syncBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	_ = tty.Close() // the child holds its own copy

	var outBuf syncBuffer
	outDone := make(chan struct{})
	interactDone := make(chan struct{})
	go func() {
		defer close(outDone)
		menuSeen := false
		menuAnswered := false
		var pasteOnce sync.Once
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			fmt.Fprintln(&outBuf, line)
			if !menuAnswered && strings.Contains(line, "Select login method") {
				menuSeen = true
			}
			if menuSeen && !menuAnswered {
				menuAnswered = true
				if _, err := ptmx.Write([]byte("\n")); err != nil {
					return
				}
				continue
			}
			if menuAnswered && strings.Contains(line, "paste the callback") {
				pasteOnce.Do(func() {
					if _, err := ptmx.Write([]byte("PASTE-CODE\n")); err == nil {
						close(interactDone)
					}
				})
			}
		}
	}()

	select {
	case <-interactDone:
	case <-outDone:
		// outDone can only follow interactDone on success; treat a
		// premature exit as failure.
		select {
		case <-interactDone:
		default:
			failLogin(t, cmd, &outBuf, &stderr, "login exited before the terminal interaction completed")
		}
	case <-time.After(20 * time.Second):
		failLogin(t, cmd, &outBuf, &stderr, "direct login did not progress through the terminal")
	}
	select {
	case <-outDone:
	case <-time.After(20 * time.Second):
		failLogin(t, cmd, &outBuf, &stderr, "login did not exit after the pasted code")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("login failed: %v\nstdout=%q\nstderr=%q", err, outBuf.String(), stderr.String())
	}

	stdoutText := outBuf.String()
	if !strings.Contains(stdoutText, "Select login method") || !strings.Contains(stdoutText, "signed in") {
		t.Fatalf("direct-attach output missing: %q", stdoutText)
	}
	// Direct mode must not intercept $BROWSER: agy itself invoked the
	// environment's browser, and no proxy URL notice may appear.
	waitForFileContains(t, browserLog, fakeSigninURL)
	if strings.Contains(stderr.String(), "Sign-in URL") {
		t.Fatalf("direct login intercepted $BROWSER: %q", stderr.String())
	}
	if _, err := os.Stat(accountTokenPath(t, root, "ttylogin")); err != nil {
		t.Fatalf("login token metadata not created: %v", err)
	}
}
