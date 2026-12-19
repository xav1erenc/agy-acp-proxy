// Package accountenv isolates official agy processes by HOME and detects
// sign-in state without reading OAuth token contents.
package accountenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// StateDir is where agy keeps account state under a HOME.
func StateDir(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

// TokenPaths returns the known official token file locations, preferred first.
func TokenPaths(home string) []string {
	dir := StateDir(home)
	return []string{
		filepath.Join(dir, "antigravity-oauth-token-unified"),
		filepath.Join(dir, "antigravity-oauth-token"),
	}
}

// SignedIn reports whether agy has a non-empty credential file under home.
// It checks metadata only and never reads token contents.
func SignedIn(home string) bool {
	if strings.TrimSpace(home) == "" {
		return false
	}
	for _, p := range TokenPaths(home) {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return true
		}
	}
	return false
}

// PreparedHome creates an isolated account home with private permissions.
func PrepareHome(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return fmt.Errorf("create account home: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("account home is not a directory: %s", path)
	}
	return nil
}

// OverlayEnv returns an environment for an agy process bound to home.
// It replaces inherited identity/home variables so a worker cannot fall back
// to the operator's shared login or secret-service keyring.
func OverlayEnv(base []string, home string) []string {
	out := make([]string, 0, len(base)+8)
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "HOME", "USERPROFILE", "DBUS_SESSION_BUS_ADDRESS", "SSH_CONNECTION":
			continue
		case "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS":
			// Ambient API-key credentials are shared operator identity, not
			// per-account; drop them so a worker always uses its own home's
			// OAuth login instead of silently switching auth mode.
			continue
		}
		out = append(out, kv)
	}
	if home != "" {
		out = append(out, "HOME="+home, "USERPROFILE="+home)
		if runtime.GOOS == "linux" {
			// Keep agy away from the desktop keyring and its existing tokens.
			out = append(out, "DBUS_SESSION_BUS_ADDRESS=/dev/null", "SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22")
		}
	}
	return out
}

// LoginOptions configures an interactive official CLI sign-in.
type LoginOptions struct {
	Binary string
	Home   string
	Stdin  *os.File
	Stdout *os.File
	Stderr *os.File
	Env    []string
}

// Login runs the official agy CLI in the account's HOME. When stdin is a
// terminal the caller's terminal is attached directly so agy can drive its own
// authentication flow. When stdin is piped (a GUI wrapper, ACP client, or
// script) the CLI instead runs on a private pseudo-terminal with the sign-in
// URL captured from $BROWSER; see login_pty_unix.go.
func Login(ctx context.Context, opt LoginOptions) error {
	bin := strings.TrimSpace(opt.Binary)
	if bin == "" {
		bin = "agy"
	}
	if err := PrepareHome(opt.Home); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir = opt.Home
	base := opt.Env
	if base == nil {
		base = os.Environ()
	}
	cmd.Env = OverlayEnv(base, opt.Home)
	configureLoginProcess(cmd)
	if ptySupported() && opt.Stdin != nil && !isTerminal(opt.Stdin) {
		return loginWithPTY(cmd, opt)
	}
	return runDirect(cmd, opt)
}

// runDirect attaches the caller's stdio to the official CLI so agy drives its
// authentication flow on the operator's own terminal.
func runDirect(cmd *exec.Cmd, opt LoginOptions) error {
	cmd.Stdin = opt.Stdin
	cmd.Stdout = opt.Stdout
	cmd.Stderr = opt.Stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("agy sign-in exited with status %d: %w", exitErr.ExitCode(), err)
		}
		return fmt.Errorf("start official agy sign-in: %w", err)
	}
	return nil
}

// LoginHint returns the shell command an operator can run manually when
// interactive login is unavailable.
func LoginHint(binary, home string) string {
	if binary == "" {
		binary = "agy"
	}
	return fmt.Sprintf("HOME=%q USERPROFILE=%q %s", home, home, binary)
}
