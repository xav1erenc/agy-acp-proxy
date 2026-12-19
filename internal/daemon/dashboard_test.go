//go:build !windows

package daemon_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/daemon"
)

// dashboardTestHeader mirrors the daemon's required mutation header.
const dashboardTestHeader = "X-Agy-Dashboard"

// dashboardEnv starts a daemon with the dashboard bound to an ephemeral
// loopback port and returns its base URL (no trailing slash).
func dashboardEnv(t *testing.T) (*testEnv, string) {
	t.Helper()
	e := newTestEnv(t)
	e.cfg.Dashboard.Enabled = config.BoolPtr(true)
	e.cfg.Dashboard.Addr = "127.0.0.1:0"
	e.start()
	st, err := daemon.QueryStatus(t.Context(), e.paths.Socket)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.DashboardURL == "" {
		t.Fatal("daemon reported no dashboard URL")
	}
	return e, strings.TrimSuffix(st.DashboardURL, "/")
}

// apiDo performs a dashboard request, attaching the anti-CSRF header for
// mutations.
func apiDo(t *testing.T, method, url string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(dashboardTestHeader, "1")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestDashboardStatusAndAccounts(t *testing.T) {
	e, base := dashboardEnv(t)
	e.addAccount("acct_one", "alpha", 2, nil)
	// The account was added after the daemon started; reload so the
	// dashboard picks it up.
	if code, body := apiDo(t, "POST", base+"/api/reload", map[string]bool{}); code != 200 {
		t.Fatalf("reload: %d %s", code, body)
	}

	code, body := apiDo(t, "GET", base+"/api/status", nil)
	if code != 200 {
		t.Fatalf("status: %d %s", code, body)
	}
	var st daemon.Status
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatalf("status decode: %v", err)
	}
	if !st.OK || st.Version == "" {
		t.Fatalf("bad status: %+v", st)
	}

	code, body = apiDo(t, "GET", base+"/api/accounts", nil)
	if code != 200 {
		t.Fatalf("accounts: %d %s", code, body)
	}
	var accounts []struct {
		Name     string `json:"name"`
		Weight   int    `json:"weight"`
		Enabled  bool   `json:"enabled"`
		SignedIn bool   `json:"signed_in"`
	}
	if err := json.Unmarshal(body, &accounts); err != nil {
		t.Fatalf("accounts decode: %v", err)
	}
	if len(accounts) != 1 || accounts[0].Name != "alpha" || accounts[0].Weight != 2 {
		t.Fatalf("accounts = %+v", accounts)
	}
	if !accounts[0].SignedIn || !accounts[0].Enabled {
		t.Fatalf("account state = %+v", accounts[0])
	}
}

func TestDashboardAccountLifecycle(t *testing.T) {
	e, base := dashboardEnv(t)

	// Add.
	code, body := apiDo(t, "POST", base+"/api/accounts", map[string]any{
		"name": "beta", "weight": 3,
	})
	if code != 201 {
		t.Fatalf("add: %d %s", code, body)
	}
	var added struct {
		ID   string `json:"id"`
		Home string `json:"home"`
	}
	if err := json.Unmarshal(body, &added); err != nil {
		t.Fatal(err)
	}
	if added.ID == "" || added.Home == "" {
		t.Fatalf("add response missing fields: %s", body)
	}

	// Duplicate add is a conflict.
	code, body = apiDo(t, "POST", base+"/api/accounts", map[string]any{"name": "beta"})
	if code != 409 {
		t.Fatalf("duplicate add: %d %s", code, body)
	}

	// Patch weight, then disable.
	if code, body := apiDo(t, "PATCH", base+"/api/accounts/beta", map[string]any{"weight": 7}); code != 200 {
		t.Fatalf("patch weight: %d %s", code, body)
	}
	if code, body := apiDo(t, "PATCH", base+"/api/accounts/beta", map[string]any{"enabled": false}); code != 200 {
		t.Fatalf("patch enabled: %d %s", code, body)
	}

	// The config file on disk reflects both edits.
	cfg, err := config.Load(e.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	acc := cfg.AccountByName("beta")
	if acc == nil || acc.Weight != 7 || acc.IsEnabled() {
		t.Fatalf("config after patch: %+v", acc)
	}

	// Unknown account is a 404; empty patch is a 400.
	if code, body := apiDo(t, "PATCH", base+"/api/accounts/nope", map[string]any{"weight": 1}); code != 404 {
		t.Fatalf("patch missing: %d %s", code, body)
	}
	if code, body := apiDo(t, "PATCH", base+"/api/accounts/beta", map[string]any{}); code != 400 {
		t.Fatalf("empty patch: %d %s", code, body)
	}

	// Remove without deleting the home.
	if code, body := apiDo(t, "DELETE", base+"/api/accounts/beta", map[string]bool{}); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	cfg, err = config.Load(e.paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountByName("beta") != nil {
		t.Fatal("account still present after delete")
	}
	if _, err := os.Stat(added.Home); err != nil {
		t.Fatalf("home should have been kept: %v", err)
	}
}

func TestDashboardMutationsRequireHeader(t *testing.T) {
	_, base := dashboardEnv(t)
	req, err := http.NewRequest("POST", base+"/api/accounts", strings.NewReader(`{"name":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing header status = %d, want 403", resp.StatusCode)
	}
}

func TestDashboardRejectsNonLoopbackHost(t *testing.T) {
	_, base := dashboardEnv(t)
	req, err := http.NewRequest("GET", base+"/api/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a DNS-rebinding attempt: a Host header pointing elsewhere.
	req.Host = "evil.example.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rebound host status = %d, want 403", resp.StatusCode)
	}
}

func TestDashboardServesAppShell(t *testing.T) {
	_, base := dashboardEnv(t)
	// Client-side routes fall back to index.html.
	for _, path := range []string{"/", "/accounts", "/assets/missing.js"} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d", path, resp.StatusCode)
		}
		if !strings.Contains(string(body), "<!doctype html>") && !strings.Contains(string(body), "<!DOCTYPE html>") {
			t.Fatalf("GET %s did not serve HTML: %.200s", path, body)
		}
	}
}

func TestDashboardUsageEndpoint(t *testing.T) {
	e, base := dashboardEnv(t)
	e.addAccount("acct_usage", "usage1", 1, nil)
	if code, body := apiDo(t, "POST", base+"/api/reload", map[string]bool{}); code != 200 {
		t.Fatalf("reload: %d %s", code, body)
	}
	code, body := apiDo(t, "GET", base+"/api/accounts/usage1/usage", nil)
	if code != 200 {
		t.Fatalf("usage: %d %s", code, body)
	}
	if !json.Valid(body) {
		t.Fatalf("usage is not JSON: %s", body)
	}
}

func TestDashboardSessionsList(t *testing.T) {
	_, base := dashboardEnv(t)
	code, body := apiDo(t, "GET", base+"/api/sessions", nil)
	if code != 200 {
		t.Fatalf("sessions: %d %s", code, body)
	}
	var sessions []map[string]any
	if err := json.Unmarshal(body, &sessions); err != nil {
		t.Fatalf("sessions decode: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected no sessions, got %d", len(sessions))
	}
}

// TestDashboardCommandPrintsURL exercises `agy-acp-proxy dashboard`: it should
// auto-start the daemon on an ephemeral port and print a reachable URL.
func TestDashboardCommandPrintsURL(t *testing.T) {
	ensureBinaries(t)
	root := t.TempDir()
	writeCLIConfig(t, root)
	// The auto-started daemon must not outlive the test: the temp dir holding
	// its config and socket is removed on cleanup.
	t.Cleanup(func() {
		cmd := exec.Command(cliBinary, "daemon", "stop")
		cmd.Env = append(os.Environ(), "AGY_ACP_PROXY_HOME="+root)
		_, _ = cmd.CombinedOutput()
	})
	cfgPath := filepath.Join(root, "config.yaml")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// Flip the dashboard on with an ephemeral port so parallel runs never
	// collide on the default address.
	patched := strings.Replace(string(data),
		"dashboard:\n  enabled: false",
		"dashboard:\n  enabled: true\n  addr: 127.0.0.1:0", 1)
	if patched == string(data) {
		t.Fatalf("config template changed:\n%s", data)
	}
	if err := os.WriteFile(cfgPath, []byte(patched), 0o600); err != nil {
		t.Fatal(err)
	}

	out, errOut, code := runCLI(t, root, "dashboard")
	if code != 0 {
		t.Fatalf("dashboard failed (%d): %s%s", code, out, errOut)
	}
	if !strings.Contains(out, "http://127.0.0.1:") {
		t.Fatalf("dashboard output = %q", out)
	}

	// The auto-started daemon must be reporting the same URL and serving it.
	var st *daemon.Status
	deadline := time.Now().Add(5 * time.Second)
	for {
		cfg := loadCLIConfig(t, root)
		var qerr error
		st, qerr = daemon.QueryStatus(t.Context(), daemon.EffectiveSocket(config.Paths{
			ConfigFile: cfgPath,
			Socket:     filepath.Join(root, "run", "daemon.sock"),
		}, cfg))
		if qerr == nil && st.DashboardURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon never reported a dashboard URL: %v", qerr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(out, strings.TrimSuffix(st.DashboardURL, "/")) {
		t.Fatalf("printed %q but daemon reports %q", out, st.DashboardURL)
	}
	for {
		resp, err := http.Get(st.DashboardURL + "api/status")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("dashboard never became reachable: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
