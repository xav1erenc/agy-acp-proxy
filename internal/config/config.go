package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	AppName            = "agy-acp-proxy"
	DefaultCapsuleTok  = 2000
	DefaultAgyBinary   = "agy"
	// DefaultDashboardAddr binds the web dashboard to loopback only.
	DefaultDashboardAddr = "127.0.0.1:7391"
	MigrationContinue    = "continue"
	MigrationFail      = "fail"
	defaultSocketLabel = "daemon.sock"
)

// Paths describes every on-disk location used by the CLI and daemon.
type Paths struct {
	Root       string
	ConfigFile string
	DataDir    string
	StateDB    string
	Socket     string
	LockFile   string
	PIDFile    string
	LogFile    string
	Accounts   string
	ColdDir    string
}

// ResolvePaths computes paths. AGY_ACP_PROXY_HOME overrides all locations,
// which keeps tests and parallel deployments isolated.
func ResolvePaths() (Paths, error) {
	if root := strings.TrimSpace(os.Getenv("AGY_ACP_PROXY_HOME")); root != "" {
		abs, err := filepath.Abs(root)
		if err != nil {
			return Paths{}, err
		}
		return pathsUnder(abs, filepath.Join(abs, "run")), nil
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil || cfgDir == "" {
		return Paths{}, fmt.Errorf("determine user config directory: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return Paths{}, fmt.Errorf("determine user home directory: %w", err)
	}
	dataDir := filepath.Join(home, ".local", "share", AppName)
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		dataDir = filepath.Join(xdg, AppName)
	}
	runDir := dataDir
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		runDir = filepath.Join(xdg, AppName)
	}
	p := pathsUnder(dataDir, runDir)
	p.ConfigFile = filepath.Join(cfgDir, AppName, "config.yaml")
	return p, nil
}

func pathsUnder(dataDir, runDir string) Paths {
	return Paths{
		Root:       dataDir,
		ConfigFile: filepath.Join(dataDir, "config.yaml"),
		DataDir:    dataDir,
		StateDB:    filepath.Join(dataDir, "state.db"),
		Socket:     filepath.Join(runDir, defaultSocketLabel),
		LockFile:   filepath.Join(runDir, "daemon.lock"),
		PIDFile:    filepath.Join(runDir, "daemon.pid"),
		LogFile:    filepath.Join(dataDir, "daemon.log"),
		Accounts:   filepath.Join(dataDir, "accounts"),
		ColdDir:    filepath.Join(dataDir, "cold"),
	}
}

// DaemonConfig controls process lifecycle and limits.
type DaemonConfig struct {
	AgyBinary         string   `yaml:"agy_binary"`
	Socket            string   `yaml:"socket,omitempty"`
	IdleWorkerTTL     Duration `yaml:"idle_worker_ttl"`
	DetachedSessionTTL Duration `yaml:"detached_session_ttl"`
	StartupTimeout    Duration `yaml:"startup_timeout"`
	ShutdownGrace     Duration `yaml:"shutdown_grace"`
	MaxMessageBytes    int      `yaml:"max_message_bytes"`
	MaxWorkers         int      `yaml:"max_workers"`
	LogLevel           string   `yaml:"log_level"`
	PersistTranscripts *bool    `yaml:"persist_transcripts,omitempty"`
}

// TranscriptsEnabled reports whether the daemon keeps its canonical replay
// transcript. It is enabled unless explicitly disabled.
func (d DaemonConfig) TranscriptsEnabled() bool {
	return d.PersistTranscripts == nil || *d.PersistTranscripts
}

// MigrationConfig controls quota-triggered continuation handoff.
type MigrationConfig struct {
	Enabled            bool   `yaml:"enabled"`
	CapsuleBudget      int    `yaml:"capsule_budget_tokens"`
	HotTailTurns       int    `yaml:"hot_tail_turns"`
	ColdStoreTTL       Duration `yaml:"cold_store_ttl"`
	AfterToolCalls     string `yaml:"after_tool_calls"`
	MaxAttempts        int    `yaml:"max_attempts"`
	QuotaCooldown      Duration `yaml:"quota_cooldown"`
	WriteColdStore     bool   `yaml:"write_cold_store"`
	LLMSummary         bool   `yaml:"llm_summary"`
}

// DashboardConfig controls the local web dashboard served by the daemon.
type DashboardConfig struct {
	Enabled *bool  `yaml:"enabled,omitempty"`
	Addr    string `yaml:"addr,omitempty"`
}

// IsEnabled reports whether the dashboard listener starts with the daemon.
// It is enabled unless explicitly disabled.
func (d DashboardConfig) IsEnabled() bool { return d.Enabled == nil || *d.Enabled }

// AccountConfig is an isolated agy login home. ID is immutable across renames.
type AccountConfig struct {
	ID      string `yaml:"id"`
	Name    string `yaml:"name"`
	Home    string `yaml:"home"`
	Weight  int    `yaml:"weight"`
	Enabled *bool  `yaml:"enabled,omitempty"`
}

func (a AccountConfig) IsEnabled() bool { return a.Enabled == nil || *a.Enabled }

// Config is the complete YAML configuration.
type Config struct {
	Daemon    DaemonConfig    `yaml:"daemon"`
	Migration MigrationConfig `yaml:"migration"`
	Dashboard DashboardConfig `yaml:"dashboard"`
	Accounts  []AccountConfig `yaml:"accounts"`
}

func Defaults() Config {
	enabled := true
	_ = enabled
	return Config{
		Daemon: DaemonConfig{
			AgyBinary:          DefaultAgyBinary,
			IdleWorkerTTL:      Duration(30 * time.Minute),
			DetachedSessionTTL: Duration(7 * 24 * time.Hour),
			StartupTimeout:     Duration(30 * time.Second),
			ShutdownGrace:      Duration(3 * time.Second),
			MaxMessageBytes:    64 << 20,
			MaxWorkers:         0,
			LogLevel:           "info",
			PersistTranscripts: BoolPtr(true),
		},
		Migration: MigrationConfig{
			Enabled:        true,
			CapsuleBudget:  DefaultCapsuleTok,
			HotTailTurns:   1,
			ColdStoreTTL:   Duration(24 * time.Hour),
			AfterToolCalls: MigrationContinue,
			MaxAttempts:    3,
			QuotaCooldown:  Duration(5 * time.Minute),
			WriteColdStore: true,
		},
		Dashboard: DashboardConfig{
			Enabled: BoolPtr(true),
			Addr:    DefaultDashboardAddr,
		},
	}
}

// Load reads and validates config, applying defaults for omitted fields.
func Load(path string) (*Config, error) {
	cfg := Defaults()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if err := Validate(&cfg); err != nil {
				return nil, err
			}
			return &cfg, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	normalize(&cfg)
	if err := Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Save writes config atomically with private permissions.
func Save(path string, cfg *Config) error {
	if cfg == nil {
		return errors.New("nil config")
	}
	normalize(cfg)
	if err := Validate(cfg); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.yaml")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func normalize(cfg *Config) {
	d := Defaults()
	if cfg.Daemon.AgyBinary == "" {
		cfg.Daemon.AgyBinary = d.Daemon.AgyBinary
	}
	if cfg.Daemon.IdleWorkerTTL == 0 {
		cfg.Daemon.IdleWorkerTTL = d.Daemon.IdleWorkerTTL
	}
	if cfg.Daemon.DetachedSessionTTL == 0 {
		cfg.Daemon.DetachedSessionTTL = d.Daemon.DetachedSessionTTL
	}
	if cfg.Daemon.StartupTimeout == 0 {
		cfg.Daemon.StartupTimeout = d.Daemon.StartupTimeout
	}
	if cfg.Daemon.ShutdownGrace == 0 {
		cfg.Daemon.ShutdownGrace = d.Daemon.ShutdownGrace
	}
	if cfg.Daemon.MaxMessageBytes <= 0 {
		cfg.Daemon.MaxMessageBytes = d.Daemon.MaxMessageBytes
	}
	if cfg.Daemon.LogLevel == "" {
		cfg.Daemon.LogLevel = d.Daemon.LogLevel
	}
	if cfg.Daemon.PersistTranscripts == nil {
		cfg.Daemon.PersistTranscripts = d.Daemon.PersistTranscripts
	}
	if cfg.Migration.CapsuleBudget <= 0 {
		cfg.Migration.CapsuleBudget = d.Migration.CapsuleBudget
	}
	if cfg.Migration.HotTailTurns < 0 {
		cfg.Migration.HotTailTurns = 0
	}
	if cfg.Migration.MaxAttempts <= 0 {
		cfg.Migration.MaxAttempts = d.Migration.MaxAttempts
	}
	if cfg.Migration.AfterToolCalls == "" {
		cfg.Migration.AfterToolCalls = d.Migration.AfterToolCalls
	}
	if cfg.Migration.QuotaCooldown == 0 {
		cfg.Migration.QuotaCooldown = d.Migration.QuotaCooldown
	}
	if cfg.Migration.ColdStoreTTL == 0 {
		cfg.Migration.ColdStoreTTL = d.Migration.ColdStoreTTL
	}
	if cfg.Dashboard.Addr == "" {
		cfg.Dashboard.Addr = DefaultDashboardAddr
	}
	for i := range cfg.Accounts {
		a := &cfg.Accounts[i]
		if a.Weight == 0 {
			a.Weight = 1
		}
		if a.Name == "" {
			a.Name = a.ID
		}
		if a.ID == "" {
			a.ID = NewID()
		}
		if a.Enabled == nil {
			enabled := true
			a.Enabled = &enabled
		}
	}
}

// ValidateDashboardAddr restricts the dashboard to loopback: it exposes
// account management and can mutate configuration, so it must never be
// reachable from the network.
func ValidateDashboardAddr(addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("dashboard.addr must be host:port: %w", err)
	}
	if port == "" {
		return errors.New("dashboard.addr must include a port")
	}
	switch strings.ToLower(host) {
	case "localhost":
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("dashboard.addr %q must bind to loopback (127.0.0.1 or ::1)", addr)
}

func Validate(cfg *Config) error {
	if strings.TrimSpace(cfg.Daemon.AgyBinary) == "" {
		return errors.New("daemon.agy_binary must not be empty")
	}
	if cfg.Daemon.MaxMessageBytes < 1024 {
		return fmt.Errorf("daemon.max_message_bytes must be at least 1024")
	}
	if cfg.Migration.CapsuleBudget < 200 {
		return fmt.Errorf("migration.capsule_budget_tokens must be at least 200")
	}
	switch cfg.Migration.AfterToolCalls {
	case MigrationContinue, MigrationFail:
	default:
		return fmt.Errorf("migration.after_tool_calls must be %q or %q", MigrationContinue, MigrationFail)
	}
	if cfg.Migration.LLMSummary {
		return errors.New("migration.llm_summary is not implemented in this release")
	}
	if err := ValidateDashboardAddr(cfg.Dashboard.Addr); err != nil {
		return err
	}
	names := map[string]bool{}
	ids := map[string]bool{}
	homes := map[string]bool{}
	for i, a := range cfg.Accounts {
		if strings.TrimSpace(a.ID) == "" {
			return fmt.Errorf("accounts[%d]: id is empty", i)
		}
		if ids[a.ID] {
			return fmt.Errorf("accounts[%d]: duplicate id %q", i, a.ID)
		}
		ids[a.ID] = true
		key := strings.ToLower(strings.TrimSpace(a.Name))
		if key == "" {
			return fmt.Errorf("accounts[%d]: name is empty", i)
		}
		if names[key] {
			return fmt.Errorf("accounts[%d]: duplicate name %q", i, a.Name)
		}
		names[key] = true
		if strings.TrimSpace(a.Home) == "" || !filepath.IsAbs(a.Home) {
			return fmt.Errorf("accounts[%d]: home must be an absolute path", i)
		}
		cleanHome := filepath.Clean(a.Home)
		if homes[cleanHome] {
			return fmt.Errorf("accounts[%d]: home %q is used more than once", i, a.Home)
		}
		homes[cleanHome] = true
		if a.Weight <= 0 {
			return fmt.Errorf("accounts[%d]: weight must be positive", i)
		}
	}
	return nil
}

func (c *Config) AccountByName(name string) *AccountConfig {
	for i := range c.Accounts {
		if strings.EqualFold(c.Accounts[i].Name, name) {
			return &c.Accounts[i]
		}
	}
	return nil
}

func (c *Config) AccountByID(id string) *AccountConfig {
	for i := range c.Accounts {
		if c.Accounts[i].ID == id {
			return &c.Accounts[i]
		}
	}
	return nil
}

// NewID returns a random identifier prefixed for readability.
func NewID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(buf)
}

func NewSessionID() string { return "sess_" + NewID() }

func BoolPtr(v bool) *bool { return &v }
