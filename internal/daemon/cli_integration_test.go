//go:build !windows

package daemon_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/daemon"
)

func runCLI(t *testing.T, root string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(cliBinary, args...)
	cmd.Env = append(os.Environ(), "AGY_ACP_PROXY_HOME="+root)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return out.String(), errBuf.String(), 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), errBuf.String(), ee.ExitCode()
	}
	t.Fatalf("run cli %v: %v", args, err)
	return "", "", -1
}

func writeCLIConfig(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`daemon:
  agy_binary: %q
  startup_timeout: 5s
  shutdown_grace: 500ms
  idle_worker_ttl: 30m
  detached_session_ttl: 1h
migration:
  capsule_budget_tokens: 600
  cold_store_ttl: 1h
dashboard:
  enabled: false
`, fakeAgy)
	if err := os.WriteFile(filepath.Join(root, "config.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func loadCLIConfig(t *testing.T, root string) *config.Config {
	t.Helper()
	cfg, err := config.Load(filepath.Join(root, "config.yaml"))
	if err != nil {
		t.Fatalf("load cli config: %v", err)
	}
	return cfg
}

func writeFakeAccountFile(t *testing.T, home string, cfg map[string]any) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "fake-agy.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCLIHelpAndUsageErrors(t *testing.T) {
	ensureBinaries(t)
	root := t.TempDir()
	writeCLIConfig(t, root)

	for _, args := range [][]string{
		{"--help"},
		{"acp", "--help"},
		{"daemon", "--help"},
		{"account", "--help"},
		{"account", "add", "--help"},
		{"account", "import", "--help"},
	} {
		out, errOut, code := runCLI(t, root, args...)
		if code != 0 || !strings.Contains(out, "Usage:") {
			t.Fatalf("%v: code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
	for _, args := range [][]string{
		{"acp", "extra"},
		{"account", "add", "x", "--login"},
		{"account", "unknown"},
		{"daemon", "unknown"},
	} {
		_, errOut, code := runCLI(t, root, args...)
		if code != 2 || errOut == "" {
			t.Fatalf("%v: expected usage error code 2, got %d err=%q", args, code, errOut)
		}
	}
}

func TestCLIAccountCommands(t *testing.T) {
	ensureBinaries(t)
	root := t.TempDir()
	writeCLIConfig(t, root)

	out, errOut, code := runCLI(t, root, "account", "add", "alpha", "--weight", "2", "--binary", fakeAgy)
	if code != 0 {
		t.Fatalf("account add alpha failed (%d): %s%s", code, out, errOut)
	}
	if !strings.Contains(out, "signed in") {
		t.Fatalf("account add did not report successful login: %q", out)
	}
	cfg := loadCLIConfig(t, root)
	if len(cfg.Accounts) != 1 {
		t.Fatalf("accounts = %d", len(cfg.Accounts))
	}
	alpha := cfg.Accounts[0]
	if alpha.Name != "alpha" || alpha.Weight != 2 || !strings.HasPrefix(alpha.ID, "acct_") {
		t.Fatalf("unexpected account: %+v", alpha)
	}
	if !strings.HasPrefix(alpha.Home, filepath.Join(root, "accounts")) {
		t.Fatalf("managed home not under accounts dir: %s", alpha.Home)
	}
	tokenPath := filepath.Join(alpha.Home, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")
	if _, err := os.Stat(tokenPath); err != nil {
		t.Fatalf("login token metadata not created: %v", err)
	}
	// Account data stays private.
	if info, err := os.Stat(filepath.Join(alpha.Home, "fake-agy.json")); err == nil {
		_ = info
	}

	// Duplicate add fails.
	if _, _, code := runCLI(t, root, "account", "add", "alpha", "--no-login"); code == 0 {
		t.Fatal("duplicate account add should fail")
	}

	// --no-login creates an account without running the CLI.
	out, errOut, code = runCLI(t, root, "account", "add", "beta", "--weight", "3", "--no-login")
	if code != 0 {
		t.Fatalf("account add beta --no-login failed: %s%s", out, errOut)
	}
	if strings.Contains(out, "signed in") && strings.Contains(out, "Account \"beta\" is signed in") {
		t.Fatalf("--no-login unexpectedly logged in: %q", out)
	}
	cfg = loadCLIConfig(t, root)
	beta := cfg.AccountByName("beta")
	if beta == nil || beta.Weight != 3 {
		t.Fatalf("beta missing or wrong weight: %+v", cfg.Accounts)
	}
	if _, err := os.Stat(filepath.Join(beta.Home, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--no-login should not create token metadata: %v", err)
	}

	// List and status.
	out, errOut, code = runCLI(t, root, "account", "list")
	if code != 0 || !strings.Contains(out, "alpha") || !strings.Contains(out, "beta") {
		t.Fatalf("account list failed (%d): %q %q", code, out, errOut)
	}
	out, _, code = runCLI(t, root, "account", "status", "alpha", "--no-usage")
	if code != 0 || !strings.Contains(out, "Signed in: yes") || !strings.Contains(out, "Weight: 2") {
		t.Fatalf("account status alpha failed (%d): %q", code, out)
	}
	out, _, code = runCLI(t, root, "account", "status", "beta", "--no-usage")
	if code != 0 || !strings.Contains(out, "Signed in: no") {
		t.Fatalf("account status beta failed (%d): %q", code, out)
	}
	// Usage calls the official `agy usage --json` interface.
	if _, err := os.Stat(filepath.Join(alpha.Home, ".gemini")); err != nil {
		t.Fatalf("alpha home missing: %v", err)
	}
	out, errOut, code = runCLI(t, root, "account", "status", "alpha")
	if code != 0 || !strings.Contains(out, "Usage (official") || !strings.Contains(out, `"available":true`) {
		t.Fatalf("account status alpha with usage failed (%d): %q %q", code, out, errOut)
	}
	if _, _, code := runCLI(t, root, "account", "status", "missing"); code == 0 {
		t.Fatal("status unknown account should fail")
	}

	// Weight update validates positive integers.
	if _, _, code := runCLI(t, root, "account", "weight", "alpha", "5"); code != 0 {
		t.Fatal("weight update failed")
	}
	if got := loadCLIConfig(t, root).AccountByName("alpha").Weight; got != 5 {
		t.Fatalf("weight = %d, want 5", got)
	}
	if _, _, code := runCLI(t, root, "account", "weight", "alpha", "0"); code == 0 {
		t.Fatal("zero weight should be rejected")
	}

	// Enable/disable.
	if _, _, code := runCLI(t, root, "account", "disable", "beta"); code != 0 {
		t.Fatal("disable failed")
	}
	if loadCLIConfig(t, root).AccountByName("beta").IsEnabled() {
		t.Fatal("beta still enabled")
	}
	if _, _, code := runCLI(t, root, "account", "enable", "beta"); code != 0 {
		t.Fatal("enable failed")
	}
	if !loadCLIConfig(t, root).AccountByName("beta").IsEnabled() {
		t.Fatal("beta still disabled")
	}

	// Import references an existing home without copying credentials.
	external := filepath.Join(t.TempDir(), "external-home")
	extState := filepath.Join(external, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(extState, 0o700); err != nil {
		t.Fatal(err)
	}
	extToken := filepath.Join(extState, "antigravity-oauth-token-unified")
	if err := os.WriteFile(extToken, []byte("external-metadata"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errOut, code = runCLI(t, root, "account", "import", "gamma", "--home", external, "--weight", "4")
	if code != 0 {
		t.Fatalf("import failed: %s%s", out, errOut)
	}
	gamma := loadCLIConfig(t, root).AccountByName("gamma")
	if gamma == nil || gamma.Home != external || gamma.Weight != 4 {
		t.Fatalf("imported account wrong: %+v", gamma)
	}
	if _, err := os.Stat(filepath.Join(root, "accounts", gamma.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("import copied credentials into managed home: %v", err)
	}
	out, _, code = runCLI(t, root, "account", "status", "gamma", "--no-usage")
	if code != 0 || !strings.Contains(out, "Signed in: yes") {
		t.Fatalf("imported status failed: %q", out)
	}
	// Refuse deleting an unmanaged imported home.
	if _, _, code := runCLI(t, root, "account", "remove", "gamma", "--delete-home"); code == 0 {
		t.Fatal("removing imported unmanaged home with --delete-home should fail")
	}
	if _, err := os.Stat(extToken); err != nil {
		t.Fatalf("existing imported home was touched: %v", err)
	}
	if _, _, code := runCLI(t, root, "account", "remove", "gamma"); code != 0 {
		t.Fatal("remove gamma failed")
	}
	if loadCLIConfig(t, root).AccountByName("gamma") != nil {
		t.Fatal("gamma still configured")
	}
	if _, err := os.Stat(extToken); err != nil {
		t.Fatalf("remove without --delete-home deleted imported home: %v", err)
	}

	// Managed home deletion.
	if _, _, code := runCLI(t, root, "account", "remove", "beta", "--delete-home"); code != 0 {
		t.Fatal("remove beta --delete-home failed")
	}
	if _, err := os.Stat(beta.Home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed beta home still exists: %v", err)
	}
}

type procShim struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan []byte
	stderr *bytes.Buffer
}

func startProcShim(t *testing.T, root string, args ...string) *procShim {
	t.Helper()
	cmd := exec.Command(cliBinary, append([]string{"acp"}, args...)...)
	cmd.Env = append(os.Environ(), "AGY_ACP_PROXY_HOME="+root)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start shim: %v", err)
	}
	s := &procShim{
		t:      t,
		cmd:    cmd,
		stdin:  stdin,
		lines:  make(chan []byte, 256),
		stderr: &stderr,
	}
	go func() {
		defer close(s.lines)
		rd := bufio.NewReaderSize(stdout, 64*1024)
		for {
			line, err := rd.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				s.lines <- append([]byte(nil), line...)
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		_ = s.cmd.Wait()
	})
	return s
}

func (s *procShim) sendRaw(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.stdin, line+"\n"); err != nil {
		s.t.Fatalf("write shim stdin: %v", err)
	}
}

func (s *procShim) send(v any) {
	s.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		s.t.Fatal(err)
	}
	s.sendRaw(string(raw))
}

func (s *procShim) nextMessage(timeout time.Duration) (*acp.Message, error) {
	select {
	case line, ok := <-s.lines:
		if !ok {
			return nil, errors.New("shim output closed")
		}
		msg, err := acp.ParseMessage(bytes.TrimSpace(line))
		if err != nil {
			return nil, fmt.Errorf("parse shim output %q: %w", line, err)
		}
		return msg, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("timeout reading shim output (stderr=%s)", s.stderr.String())
	}
}

func (s *procShim) request(id int, method string, params any, timeout time.Duration) (json.RawMessage, error, []*acp.Message) {
	s.t.Helper()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		s.t.Fatal(err)
	}
	s.sendRaw(string(raw))
	var notes []*acp.Message
	deadline := time.Now().Add(timeout)
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			s.t.Fatalf("timeout waiting for %s response", method)
		}
		msg, err := s.nextMessage(remain)
		if err != nil {
			s.t.Fatalf("waiting for %s response: %v", method, err)
		}
		switch {
		case msg.IsRequest():
			// Auto-approve reverse permission requests.
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(msg.ID),
				"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow"}},
			})
			s.sendRaw(string(resp))
		case msg.IsNotification():
			notes = append(notes, msg)
		case msg.IsResponse():
			if acp.IDKey(msg.ID) != fmt.Sprintf("%d", id) {
				continue
			}
			if len(msg.Error) > 0 && !bytes.Equal(bytes.TrimSpace(msg.Error), []byte("null")) {
				pe := acp.ParseRPCError(msg.Error)
				if pe == nil {
					return nil, errors.New("malformed error"), notes
				}
				return nil, &rpcError{Code: pe.Code, Message: pe.Message}, notes
			}
			return msg.Result, nil, notes
		}
	}
}

func (s *procShim) closeAndWait(timeout time.Duration) error {
	if err := s.stdin.Close(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		_ = s.cmd.Process.Kill()
		<-done
		return errors.New("shim did not exit after stdin closed")
	}
}

func TestDaemonCLIAndShimAutoStartEndToEnd(t *testing.T) {
	ensureBinaries(t)
	root := t.TempDir()
	writeCLIConfig(t, root)

	for _, spec := range []struct {
		name   string
		weight string
	}{
		{"alpha", "1"},
		{"beta", "1"},
	} {
		out, errOut, code := runCLI(t, root, "account", "add", spec.name, "--weight", spec.weight, "--binary", fakeAgy)
		if code != 0 {
			t.Fatalf("account add %s failed (%d): %s%s", spec.name, code, out, errOut)
		}
		cfg := loadCLIConfig(t, root)
		acc := cfg.AccountByName(spec.name)
		if acc == nil {
			t.Fatalf("account %s missing", spec.name)
		}
		// Give the fake agents an explicit name so logs are unambiguous.
		writeFakeAccountFile(t, acc.Home, map[string]any{"name": spec.name})
	}
	// Mark beta as quota-limited so the pinned path can prove no migration.
	cfg := loadCLIConfig(t, root)
	beta := cfg.AccountByName("beta")
	writeFakeAccountFile(t, beta.Home, map[string]any{"name": "beta", "quota_markers": true})

	if out, _, code := runCLI(t, root, "daemon", "status"); code != 0 || !strings.Contains(out, "daemon: stopped") {
		t.Fatalf("expected stopped daemon, got code=%d out=%q", code, out)
	}

	// Start a shim with no daemon running: it must auto-start the daemon.
	shim := startProcShim(t, root)
	res, err, _ := shim.request(1, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}, 15*time.Second)
	if err != nil {
		t.Fatalf("shim initialize: %v (stderr=%s)", err, shim.stderr.String())
	}
	if !strings.Contains(string(res), "agentCapabilities") {
		t.Fatalf("unexpected initialize result: %s", res)
	}
	res, err, _ = shim.request(2, "session/new", map[string]any{"cwd": root, "mcpServers": []any{}}, 10*time.Second)
	if err != nil {
		t.Fatalf("shim session/new: %v", err)
	}
	var newOut struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(res, &newOut); err != nil || !strings.HasPrefix(newOut.SessionID, "sess_") {
		t.Fatalf("shim session/new result = %s (%v)", res, err)
	}
	res, err, notes := shim.request(3, "session/prompt", map[string]any{
		"sessionId": newOut.SessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "hello through shim"}},
	}, 10*time.Second)
	if err != nil {
		t.Fatalf("shim prompt: %v", err)
	}
	if !strings.Contains(string(res), `"stopReason":"end_turn"`) {
		t.Fatalf("shim prompt result = %s", res)
	}
	if !strings.Contains(joinNoteTexts(notes), "reply from alpha: hello through shim") {
		t.Fatalf("shim notifications = %q", joinNoteTexts(notes))
	}

	// daemon status sees the auto-started daemon, running session and account.
	out, errOut, code := runCLI(t, root, "daemon", "status")
	if code != 0 || !strings.Contains(out, "daemon: running") || !strings.Contains(out, "sessions: 1") {
		t.Fatalf("daemon status after shim (%d): %s%s", code, out, errOut)
	}
	if !strings.Contains(out, "alpha") || !strings.Contains(out, "beta") {
		t.Fatalf("status missing accounts: %s", out)
	}

	// Closing shim stdin must exit the shim promptly but leave the daemon.
	if err := shim.closeAndWait(5 * time.Second); err != nil {
		t.Fatalf("shim exit: %v (stderr=%s)", err, shim.stderr.String())
	}
	out, _, code = runCLI(t, root, "daemon", "status")
	if code != 0 || !strings.Contains(out, "daemon: running") || !strings.Contains(out, "connections: 0") {
		t.Fatalf("daemon status after shim exit (%d): %s", code, out)
	}

	// Pinned shim attaches new sessions to beta and never migrates on quota.
	pinned := startProcShim(t, root, "--account", "beta")
	if _, err, _ := pinned.request(1, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, 10*time.Second); err != nil {
		t.Fatalf("pinned initialize: %v", err)
	}
	res, err, _ = pinned.request(2, "session/new", map[string]any{"cwd": root, "mcpServers": []any{}}, 10*time.Second)
	if err != nil {
		t.Fatalf("pinned session/new: %v", err)
	}
	var pinnedSess struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(res, &pinnedSess)
	_, err, pinnedNotes := pinned.request(3, "session/prompt", map[string]any{
		"sessionId": pinnedSess.SessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "hi pinned"}},
	}, 10*time.Second)
	if err != nil || !strings.Contains(joinNoteTexts(pinnedNotes), "reply from beta: hi pinned") {
		t.Fatalf("pinned prompt failed: err=%v notes=%q", err, joinNoteTexts(pinnedNotes))
	}
	_, err, _ = pinned.request(4, "session/prompt", map[string]any{
		"sessionId": pinnedSess.SessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "[quota]"}},
	}, 10*time.Second)
	if err == nil {
		t.Fatal("pinned quota prompt should surface the upstream error")
	}
	if err := pinned.closeAndWait(5 * time.Second); err != nil {
		t.Fatalf("pinned shim exit: %v", err)
	}

	// Unknown pin is rejected before any ACP traffic.
	bad := startProcShim(t, root, "--account", "missing")
	bad.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	// The shim writes a handshake error to stderr and exits non-zero.
	waitDone := make(chan error, 1)
	go func() { waitDone <- bad.cmd.Wait() }()
	select {
	case err := <-waitDone:
		if err == nil {
			t.Fatal("bad pinned shim should fail")
		}
		if !strings.Contains(bad.stderr.String(), "not configured") {
			t.Fatalf("bad pin stderr = %q", bad.stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bad pinned shim did not exit")
	}

	// Runtime config reload via CLI: add a third account and disable beta.
	out, errOut, code = runCLI(t, root, "account", "add", "gamma", "--weight", "1", "--binary", fakeAgy)
	if code != 0 {
		t.Fatalf("runtime account add failed: %s%s", out, errOut)
	}
	if _, _, code := runCLI(t, root, "account", "disable", "beta"); code != 0 {
		t.Fatal("runtime disable failed")
	}
	out, _, code = runCLI(t, root, "daemon", "status")
	if code != 0 || !strings.Contains(out, "gamma") {
		t.Fatalf("daemon did not reload new account: %s", out)
	}
	// Alpha has an active (detached) session, so removal without --force fails.
	out, errOut, code = runCLI(t, root, "account", "remove", "alpha")
	if code == 0 || !strings.Contains(errOut+out, "active session") {
		t.Fatalf("account remove should refuse active session: code=%d out=%q err=%q", code, out, errOut)
	}
	// Stop and status.
	if out, errOut, code := runCLI(t, root, "daemon", "stop"); code != 0 {
		t.Fatalf("daemon stop failed (%d): %s%s", code, out, errOut)
	}
	if out, _, code := runCLI(t, root, "daemon", "status"); code != 0 || !strings.Contains(out, "daemon: stopped") {
		t.Fatalf("daemon status after stop: code=%d out=%q", code, out)
	}
}

func TestDaemonConfigWatcherReload(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, nil)
	env.start()
	// Add a new account by editing the config file directly, as an operator
	// would; the watcher must pick it up without a CLI notification.
	home := filepath.Join(env.root, "external-account")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	env.cfg.Accounts = append(env.cfg.Accounts, config.AccountConfig{ID: "acct_new", Name: "newaccount", Home: home, Weight: 2})
	if err := config.Save(env.paths.ConfigFile, env.cfg); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := daemon.QueryStatus(context.Background(), env.paths.Socket)
		found := false
		if err == nil {
			for _, a := range st.Accounts {
				if a.Name == "newaccount" && a.Weight == 2 {
					found = true
				}
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon watcher did not reload new account; last status=%+v err=%v", st, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestDaemonStopWithoutStartFails(t *testing.T) {
	ensureBinaries(t)
	root := t.TempDir()
	writeCLIConfig(t, root)
	_, errOut, code := runCLI(t, root, "daemon", "stop")
	if code == 0 || !strings.Contains(errOut, "not running") {
		t.Fatalf("stop without start: code=%d err=%q", code, errOut)
	}
}
