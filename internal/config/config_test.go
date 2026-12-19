package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadDefaultsWhenMissing(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(filepath.Join(dir, "missing.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Daemon.AgyBinary != DefaultAgyBinary {
		t.Fatalf("agy_binary = %q", cfg.Daemon.AgyBinary)
	}
	if cfg.Daemon.IdleWorkerTTL.Std() != 30*time.Minute {
		t.Fatalf("idle_worker_ttl = %s", cfg.Daemon.IdleWorkerTTL)
	}
	if !cfg.Daemon.TranscriptsEnabled() {
		t.Fatalf("transcripts should default to enabled")
	}
	if !cfg.Migration.Enabled || cfg.Migration.AfterToolCalls != MigrationContinue {
		t.Fatalf("unexpected migration defaults: %+v", cfg.Migration)
	}
	if cfg.Migration.CapsuleBudget != DefaultCapsuleTok {
		t.Fatalf("capsule budget = %d", cfg.Migration.CapsuleBudget)
	}
	if !cfg.Migration.WriteColdStore {
		t.Fatalf("write_cold_store should default to true")
	}
}

func TestLoadPartialConfigPreservesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := `
daemon:
  agy_binary: /opt/agy
migration:
  capsule_budget_tokens: 900
accounts:
  - id: acct_a
    name: alpha
    home: /tmp/alpha
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Daemon.AgyBinary != "/opt/agy" {
		t.Fatalf("agy_binary = %q", cfg.Daemon.AgyBinary)
	}
	if cfg.Daemon.MaxMessageBytes != 64<<20 || cfg.Daemon.ShutdownGrace.Std() != 3*time.Second {
		t.Fatalf("daemon defaults not applied: %+v", cfg.Daemon)
	}
	if cfg.Migration.CapsuleBudget != 900 {
		t.Fatalf("budget = %d", cfg.Migration.CapsuleBudget)
	}
	if !cfg.Migration.Enabled || cfg.Migration.AfterToolCalls != MigrationContinue {
		t.Fatalf("migration defaults not preserved: %+v", cfg.Migration)
	}
	if !cfg.Migration.WriteColdStore {
		t.Fatalf("write_cold_store default not preserved")
	}
	if len(cfg.Accounts) != 1 || cfg.Accounts[0].Weight != 1 || !cfg.Accounts[0].IsEnabled() {
		t.Fatalf("account normalization failed: %+v", cfg.Accounts)
	}
}

func TestExplicitFalseValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := `
daemon:
  persist_transcripts: false
migration:
  enabled: false
  write_cold_store: false
  after_tool_calls: fail
accounts:
  - id: acct_a
    name: alpha
    home: /tmp/alpha
    enabled: false
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Daemon.TranscriptsEnabled() {
		t.Fatalf("persist_transcripts:false ignored")
	}
	if cfg.Migration.Enabled || cfg.Migration.WriteColdStore {
		t.Fatalf("explicit false migration flags ignored: %+v", cfg.Migration)
	}
	if cfg.Migration.AfterToolCalls != MigrationFail {
		t.Fatalf("after_tool_calls = %q", cfg.Migration.AfterToolCalls)
	}
	if cfg.Accounts[0].IsEnabled() {
		t.Fatalf("account enabled:false ignored")
	}
}

func TestValidationRejectsBadConfig(t *testing.T) {
	cases := map[string]string{
		"bad after_tool_calls": `
migration:
  after_tool_calls: sometimes
`,
		"llm summary unsupported": `
migration:
  llm_summary: true
`,
		"duplicate names": `
accounts:
  - id: a
    name: One
    home: /tmp/a
  - id: b
    name: one
    home: /tmp/b
`,
		"duplicate homes": `
accounts:
  - id: a
    name: a
    home: /tmp/same
  - id: b
    name: b
    home: /tmp/same
`,
		"relative home": `
accounts:
  - id: a
    name: a
    home: relative/path
`,
		"negative weight": `
accounts:
  - id: a
    name: a
    home: /tmp/a
    weight: -1
`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("expected validation error")
			}
		})
	}
}

func TestSaveRoundTripAndPrivatePermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "config.yaml")
	cfg := Defaults()
	cfg.Daemon.AgyBinary = "/custom/agy"
	cfg.Migration.CapsuleBudget = 1200
	cfg.Accounts = []AccountConfig{{ID: "acct_1", Name: "one", Home: "/tmp/home-one", Weight: 3}}
	if err := Save(path, &cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Daemon.AgyBinary != "/custom/agy" || loaded.Migration.CapsuleBudget != 1200 {
		t.Fatalf("round trip lost values: %+v", loaded)
	}
	if len(loaded.Accounts) != 1 || loaded.Accounts[0].Weight != 3 || loaded.Accounts[0].ID != "acct_1" {
		t.Fatalf("round trip lost account: %+v", loaded.Accounts)
	}
}

func TestDurationValidation(t *testing.T) {
	dir := t.TempDir()
	for _, raw := range []string{"bad: -5m", "bad: nonsense"} {
		path := filepath.Join(dir, strings.ReplaceAll(raw, ":", "_")+".yaml")
		if err := os.WriteFile(path, []byte("daemon:\n  idle_worker_ttl: "+strings.TrimPrefix(raw, "bad: ")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Fatalf("expected error for %q", raw)
		}
	}
}
