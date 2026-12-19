// Package cli implements the agy-acp-proxy command line.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/accountenv"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/daemon"
)

const usageText = `agy-acp-proxy - ACP proxy for multiple isolated agy accounts

Usage:
  agy-acp-proxy acp [--account NAME]
  agy-acp-proxy daemon run|start|stop|status
  agy-acp-proxy account add NAME [--weight N] [--no-login] [--binary PATH]
  agy-acp-proxy account login NAME [--binary PATH]
  agy-acp-proxy account import NAME --home PATH [--weight N]
  agy-acp-proxy account list
  agy-acp-proxy account status [NAME] [--no-usage]
  agy-acp-proxy account weight NAME N
  agy-acp-proxy account enable NAME
  agy-acp-proxy account disable NAME
  agy-acp-proxy account remove NAME [--force] [--delete-home]
  agy-acp-proxy dashboard [--open] [--no-start]
  agy-acp-proxy version

Point an ACP client at ` + "`agy-acp-proxy acp`" + ` in place of ` + "`agy acp`" + `.
Accounts keep their own isolated home; authentication always uses the official agy CLI.
`

type argSet struct {
	pos    []string
	values map[string]string
	bools  map[string]bool
}

func parseArgs(args []string, valueFlags, boolFlags []string) (argSet, error) {
	vf := map[string]bool{}
	for _, f := range valueFlags {
		vf[f] = true
	}
	bf := map[string]bool{"help": true, "h": true}
	for _, f := range boolFlags {
		bf[f] = true
	}
	out := argSet{values: map[string]string{}, bools: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out.pos = append(out.pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "--") {
			name, val, hasVal := strings.Cut(a[2:], "=")
			if vf[name] {
				if !hasVal {
					i++
					if i >= len(args) {
						return out, fmt.Errorf("flag --%s requires a value", name)
					}
					val = args[i]
				}
				out.values[name] = val
				continue
			}
			if bf[name] {
				if hasVal {
					b, err := strconv.ParseBool(val)
					if err != nil {
						return out, fmt.Errorf("invalid boolean for --%s: %q", name, val)
					}
					out.bools[name] = b
				} else {
					out.bools[name] = true
				}
				continue
			}
			return out, fmt.Errorf("unknown flag --%s", name)
		}
		if a == "-h" {
			out.bools["h"] = true
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			return out, fmt.Errorf("unknown flag %s", a)
		}
		out.pos = append(out.pos, a)
	}
	if out.bools["help"] || out.bools["h"] {
		out.bools["help"] = true
	}
	return out, nil
}

func (a argSet) value(name, def string) string {
	if v, ok := a.values[name]; ok {
		return v
	}
	return def
}

// Run executes the CLI and returns a process exit code.
func Run(args []string, stdin *os.File, stdout, stderr *os.File) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return 2
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Fprint(stdout, usageText)
		return 0
	}
	var err error
	switch args[0] {
	case "version", "--version":
		fmt.Fprintf(stdout, "agy-acp-proxy %s\n", daemon.Version)
		return 0
	case "acp":
		err = cmdACP(args[1:], stdin, stdout, stderr)
	case "daemon":
		err = cmdDaemon(args[1:], stdout, stderr)
	case "account":
		err = cmdAccount(args[1:], stdin, stdout, stderr)
	case "dashboard":
		err = cmdDashboard(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usageText)
		return 2
	}
	if err != nil {
		var usageErr *usageError
		if errors.As(err, &usageErr) {
			fmt.Fprintf(stderr, "%s\n", usageErr.Error())
			return 2
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }
func usagef(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

func resolve() (config.Paths, *config.Config, error) {
	paths, err := config.ResolvePaths()
	if err != nil {
		return config.Paths{}, nil, err
	}
	cfg, err := config.Load(paths.ConfigFile)
	if err != nil {
		return paths, nil, err
	}
	return paths, cfg, nil
}

func tryNotifyReload(paths config.Paths, cfg *config.Config) {
	if cfg == nil {
		return
	}
	socket := daemon.EffectiveSocket(paths, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_ = daemon.NotifyReload(ctx, socket)
}

// cmdDashboard prints (and optionally opens) the local web dashboard URL,
// starting the daemon first when it is not already running.
func cmdDashboard(args []string, stdout, stderr *os.File) error {
	as, err := parseArgs(args, nil, []string{"open", "no-start"})
	if err != nil {
		return usagef("dashboard: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) > 0 {
		return usagef("dashboard: unexpected argument %q", as.pos[0])
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	ctx := context.Background()
	if !as.bools["no-start"] && !daemon.DaemonReachable(ctx, daemon.EffectiveSocket(paths, cfg)) {
		if err := daemon.StartDaemon(ctx, paths); err != nil {
			return fmt.Errorf("start daemon: %w", err)
		}
	}
	addr := strings.TrimSpace(cfg.Dashboard.Addr)
	if addr == "" {
		addr = config.DefaultDashboardAddr
	}
	if !cfg.Dashboard.IsEnabled() {
		return fmt.Errorf("dashboard is disabled in %s (set dashboard.enabled: true)", paths.ConfigFile)
	}
	// Prefer the address the daemon actually bound: with an ephemeral port
	// (":0") the configured value is not usable in a browser.
	url := "http://" + addr + "/"
	if st, err := daemon.QueryStatus(ctx, daemon.EffectiveSocket(paths, cfg)); err == nil && st.DashboardURL != "" {
		url = st.DashboardURL
	}
	fmt.Fprintf(stdout, "dashboard: %s\n", url)
	if as.bools["open"] {
		if err := openBrowser(url); err != nil {
			fmt.Fprintf(stderr, "could not open a browser automatically: %v\n", err)
		}
	}
	return nil
}

// openBrowser launches the platform's default browser for a local URL.
func openBrowser(url string) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		c = exec.Command("open", url)
	default:
		c = exec.Command("xdg-open", url)
	}
	return c.Start()
}

func findAccountIndex(cfg *config.Config, name string) int {
	for i := range cfg.Accounts {
		if strings.EqualFold(cfg.Accounts[i].Name, name) {
			return i
		}
	}
	return -1
}

// stripAgyACPFlags drops flags that belong to the official `agy acp` process
// model. The daemon manages its own worker processes and sessions, so these
// are no-ops here; tolerating them lets ACP clients invoke the shim exactly as
// they would invoke `agy acp`. Anything unrecognized is still rejected.
func stripAgyACPFlags(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(out, args[i:]...)
		case a == "--stdio", a == "--process-per-session", a == "--dangerously-skip-permissions":
		case a == "--add-dir":
			i++ // consumes the following directory argument
		case strings.HasPrefix(a, "--add-dir="):
		default:
			out = append(out, a)
		}
	}
	return out
}

func cmdACP(args []string, stdin *os.File, stdout, stderr *os.File) error {
	// ACP clients (e.g. opencode-antigravity-acp) treat the agent command as a
	// drop-in `agy acp` replacement and may pass agy's own flags. The proxy
	// owns the worker processes, so process-model flags are accepted and
	// ignored; only --account is meaningful here.
	args = stripAgyACPFlags(args)
	as, err := parseArgs(args, []string{"account"}, nil)
	if err != nil {
		return usagef("acp: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) > 0 {
		return usagef("acp: unexpected argument %q", as.pos[0])
	}
	paths, _, err := resolve()
	if err != nil {
		return err
	}
	shimErr := daemon.RunShim(context.Background(), daemon.ShimOptions{
		Paths:     paths,
		Pin:       as.value("account", ""),
		In:        stdin,
		Out:       stdout,
		AutoStart: true,
	})
	if shimErr != nil {
		return shimErr
	}
	return nil
}

func cmdDaemon(args []string, stdout, stderr *os.File) error {
	if len(args) == 0 {
		return usagef("daemon: expected run, start, stop, or status")
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" || sub == "help" {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch sub {
	case "run":
		if err := daemon.Run(ctx, paths); err != nil {
			return err
		}
		return nil
	case "start":
		already := daemon.DaemonReachable(ctx, daemon.EffectiveSocket(paths, cfg))
		if err := daemon.StartDaemon(ctx, paths); err != nil {
			return err
		}
		if already {
			fmt.Fprintln(stdout, "daemon already running")
		} else {
			fmt.Fprintln(stdout, "daemon started")
		}
		return nil
	case "stop":
		if err := daemon.StopDaemon(ctx, paths); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "daemon stopped")
		return nil
	case "status":
		st, err := daemon.QueryStatus(ctx, daemon.EffectiveSocket(paths, cfg))
		if err != nil {
			fmt.Fprintln(stdout, "daemon: stopped")
			if pid := daemon.ReadPID(paths.PIDFile); pid > 0 {
				fmt.Fprintf(stdout, "stale pid file: %d\n", pid)
			}
			return nil
		}
		fmt.Fprintln(stdout, "daemon: running")
		return printStatus(stdout, st)
	default:
		return usagef("daemon: unknown subcommand %q", sub)
	}
}

func printStatus(w *os.File, st *daemon.Status) error {
	fmt.Fprintf(w, "pid: %d\n", st.PID)
	fmt.Fprintf(w, "version: %s\n", st.Version)
	fmt.Fprintf(w, "socket: %s\n", st.Socket)
	fmt.Fprintf(w, "uptime: %s\n", time.Duration(st.UptimeSeconds*float64(time.Second)).Round(time.Second))
	fmt.Fprintf(w, "connections: %d\n", st.Connections)
	fmt.Fprintf(w, "sessions: %d\n", st.Sessions)
	if len(st.Accounts) == 0 {
		fmt.Fprintln(w, "accounts: (none configured)")
		return nil
	}
	fmt.Fprintln(w, "accounts:")
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "  NAME\tWEIGHT\tENABLED\tSIGNED_IN\tCOOLDOWN\tACTIVE\tLAST_ERROR")
	for _, a := range st.Accounts {
		fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\t%s\t%d\t%s\n",
			a.Name, a.Weight, yesNo(a.Enabled), yesNo(a.SignedIn), formatCooldown(a.CooldownMS), a.ActiveSessions, dashEmpty(a.LastError))
	}
	_ = tw.Flush()
	return nil
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func formatCooldown(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	d := time.Duration(ms) * time.Millisecond
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Second).String()
}

func dashEmpty(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "-"
	}
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 60 {
		s = s[:57] + "..."
	}
	return s
}

func cmdAccount(args []string, stdin *os.File, stdout, stderr *os.File) error {
	if len(args) == 0 {
		return usagef("account: expected a subcommand (add, login, import, list, status, weight, enable, disable, remove)")
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" || sub == "help" {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	switch sub {
	case "add":
		return accountAdd(args[1:], stdin, stdout, stderr)
	case "login":
		return accountLogin(args[1:], stdin, stdout, stderr)
	case "import":
		return accountImport(args[1:], stdout)
	case "list":
		return accountList(args[1:], stdout)
	case "status":
		return accountStatus(args[1:], stdout)
	case "weight":
		return accountWeight(args[1:], stdout)
	case "enable":
		return accountSetEnabled(args[1:], stdout, true)
	case "disable":
		return accountSetEnabled(args[1:], stdout, false)
	case "remove":
		return accountRemove(args[1:], stdout)
	default:
		return usagef("account: unknown subcommand %q", sub)
	}
}

func parseWeight(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("weight must be a positive integer, got %q", s)
	}
	return n, nil
}

func runLogin(paths config.Paths, cfg *config.Config, acc config.AccountConfig, binaryFlag string, stdin *os.File, stdout, stderr *os.File) error {
	binary := strings.TrimSpace(binaryFlag)
	if binary == "" {
		binary = strings.TrimSpace(cfg.Daemon.AgyBinary)
	}
	if binary == "" {
		binary = config.DefaultAgyBinary
	}
	fmt.Fprintf(stdout, "Starting official agy sign-in for account %q in isolated home %s\n", acc.Name, acc.Home)
	err := accountenv.Login(context.Background(), accountenv.LoginOptions{
		Binary: binary,
		Home:   acc.Home,
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
	// Persist config to bump its mtime even when metadata did not change; this
	// lets the daemon's config watcher notice a completed login on every OS.
	_ = config.Save(paths.ConfigFile, cfg)
	tryNotifyReload(paths, cfg)
	if err != nil {
		return fmt.Errorf("login for %s failed: %w (retry with `agy-acp-proxy account login %s`)", acc.Name, err, acc.Name)
	}
	if accountenv.SignedIn(acc.Home) {
		fmt.Fprintf(stdout, "Account %q is signed in.\n", acc.Name)
	} else {
		fmt.Fprintf(stdout, "Sign-in command finished, but no official token file was detected for %q; check `agy-acp-proxy account status %s`.\n", acc.Name, acc.Name)
	}
	return nil
}

func accountAdd(args []string, stdin *os.File, stdout, stderr *os.File) error {
	as, err := parseArgs(args, []string{"weight", "binary"}, []string{"no-login"})
	if err != nil {
		return usagef("account add: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) != 1 {
		return usagef("account add: expected exactly one NAME")
	}
	name := strings.TrimSpace(as.pos[0])
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("account name must be non-empty and contain no whitespace")
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	if findAccountIndex(cfg, name) >= 0 {
		return fmt.Errorf("account %q already exists", name)
	}
	weight := 1
	if w, ok := as.values["weight"]; ok {
		weight, err = parseWeight(w)
		if err != nil {
			return err
		}
	}
	id := "acct_" + config.NewID()
	home := filepath.Join(paths.Accounts, id)
	enabled := true
	acc := config.AccountConfig{ID: id, Name: name, Home: home, Weight: weight, Enabled: &enabled}
	cfg.Accounts = append(cfg.Accounts, acc)
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	tryNotifyReload(paths, cfg)
	fmt.Fprintf(stdout, "Added account %q (id=%s, home=%s, weight=%d)\n", name, id, home, weight)
	noLogin := as.bools["no-login"]
	if noLogin {
		fmt.Fprintf(stdout, "Run `agy-acp-proxy account login %s` to authenticate it.\n", name)
		return nil
	}
	return runLogin(paths, cfg, acc, as.value("binary", ""), stdin, stdout, stderr)
}

func accountLogin(args []string, stdin *os.File, stdout, stderr *os.File) error {
	as, err := parseArgs(args, []string{"binary"}, nil)
	if err != nil {
		return usagef("account login: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) != 1 {
		return usagef("account login: expected exactly one NAME")
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	idx := findAccountIndex(cfg, as.pos[0])
	if idx < 0 {
		return fmt.Errorf("account %q not found", as.pos[0])
	}
	return runLogin(paths, cfg, cfg.Accounts[idx], as.value("binary", ""), stdin, stdout, stderr)
}

func accountImport(args []string, stdout *os.File) error {
	as, err := parseArgs(args, []string{"home", "weight"}, nil)
	if err != nil {
		return usagef("account import: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) != 1 {
		return usagef("account import: expected exactly one NAME")
	}
	name := strings.TrimSpace(as.pos[0])
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return fmt.Errorf("account name must be non-empty and contain no whitespace")
	}
	home := strings.TrimSpace(as.value("home", ""))
	if home == "" {
		return usagef("account import: --home PATH is required")
	}
	absHome, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	info, err := os.Stat(absHome)
	if err != nil {
		return fmt.Errorf("account home %s: %w", absHome, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("account home %s is not a directory", absHome)
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	if findAccountIndex(cfg, name) >= 0 {
		return fmt.Errorf("account %q already exists", name)
	}
	weight := 1
	if w, ok := as.values["weight"]; ok {
		weight, err = parseWeight(w)
		if err != nil {
			return err
		}
	}
	enabled := true
	id := "acct_" + config.NewID()
	acc := config.AccountConfig{ID: id, Name: name, Home: absHome, Weight: weight, Enabled: &enabled}
	cfg.Accounts = append(cfg.Accounts, acc)
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	tryNotifyReload(paths, cfg)
	fmt.Fprintf(stdout, "Imported account %q (id=%s, home=%s, weight=%d) without copying credentials.\n", name, id, absHome, weight)
	if !accountenv.SignedIn(absHome) {
		fmt.Fprintf(stdout, "Warning: no official token file detected under %s; run `agy-acp-proxy account status %s`.\n", absHome, name)
	}
	return nil
}

func accountList(args []string, stdout *os.File) error {
	as, err := parseArgs(args, nil, nil)
	if err != nil {
		return usagef("account list: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) > 0 {
		return usagef("account list: unexpected argument %q", as.pos[0])
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	var live *daemon.Status
	if st, qerr := daemon.QueryStatus(context.Background(), daemon.EffectiveSocket(paths, cfg)); qerr == nil {
		live = st
	}
	liveByID := map[string]daemon.AccountStatus{}
	if live != nil {
		for _, a := range live.Accounts {
			liveByID[a.ID] = a
		}
	}
	if len(cfg.Accounts) == 0 {
		fmt.Fprintln(stdout, "No accounts configured. Add one with `agy-acp-proxy account add NAME`.")
		return nil
	}
	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tWEIGHT\tENABLED\tSIGNED_IN\tCOOLDOWN\tACTIVE\tLAST_ERROR\tHOME")
	for _, a := range cfg.Accounts {
		signed := accountenv.SignedIn(a.Home)
		cooldown := "-"
		active := 0
		lastErr := ""
		if la, ok := liveByID[a.ID]; ok {
			signed = la.SignedIn
			cooldown = formatCooldown(la.CooldownMS)
			active = la.ActiveSessions
			lastErr = la.LastError
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%d\t%s\t%s\n",
			a.Name, a.Weight, yesNo(a.IsEnabled()), yesNo(signed), cooldown, active, dashEmpty(lastErr), a.Home)
	}
	_ = tw.Flush()
	return nil
}

func accountStatus(args []string, stdout *os.File) error {
	as, err := parseArgs(args, nil, []string{"no-usage"})
	if err != nil {
		return usagef("account status: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) > 1 {
		return usagef("account status: expected at most one NAME")
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	var selected []config.AccountConfig
	if len(as.pos) == 1 {
		idx := findAccountIndex(cfg, as.pos[0])
		if idx < 0 {
			return fmt.Errorf("account %q not found", as.pos[0])
		}
		selected = append(selected, cfg.Accounts[idx])
	} else {
		selected = append(selected, cfg.Accounts...)
	}
	if len(selected) == 0 {
		fmt.Fprintln(stdout, "No accounts configured.")
		return nil
	}
	var live *daemon.Status
	if st, qerr := daemon.QueryStatus(context.Background(), daemon.EffectiveSocket(paths, cfg)); qerr == nil {
		live = st
	}
	liveByID := map[string]daemon.AccountStatus{}
	if live != nil {
		for _, a := range live.Accounts {
			liveByID[a.ID] = a
		}
	}
	for i, a := range selected {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprintf(stdout, "Account: %s\n", a.Name)
		fmt.Fprintf(stdout, "  ID: %s\n", a.ID)
		fmt.Fprintf(stdout, "  Home: %s\n", a.Home)
		fmt.Fprintf(stdout, "  Weight: %d\n", a.Weight)
		fmt.Fprintf(stdout, "  Enabled: %s\n", yesNo(a.IsEnabled()))
		signed := accountenv.SignedIn(a.Home)
		cooldown := "-"
		active := 0
		lastErr := ""
		source := "config+token metadata (daemon not running)"
		if la, ok := liveByID[a.ID]; ok {
			signed = la.SignedIn
			cooldown = formatCooldown(la.CooldownMS)
			active = la.ActiveSessions
			lastErr = la.LastError
			source = "daemon"
		}
		fmt.Fprintf(stdout, "  Signed in: %s [%s]\n", yesNo(signed), source)
		fmt.Fprintf(stdout, "  Cooldown: %s\n", cooldown)
		fmt.Fprintf(stdout, "  Active sessions: %d\n", active)
		fmt.Fprintf(stdout, "  Last error: %s\n", dashEmpty(lastErr))
		if as.bools["no-usage"] {
			continue
		}
		usage, uerr := queryUsage(paths, cfg, a)
		if uerr != nil {
			fmt.Fprintf(stdout, "  Usage (official `agy usage --json`): unavailable: %v\n", uerr)
		} else {
			fmt.Fprintf(stdout, "  Usage (official `agy usage --json`):\n%s\n", indentLines(strings.TrimSpace(usage), "    "))
		}
	}
	return nil
}

func queryUsage(paths config.Paths, cfg *config.Config, acc config.AccountConfig) (string, error) {
	bin := strings.TrimSpace(cfg.Daemon.AgyBinary)
	if bin == "" {
		bin = config.DefaultAgyBinary
	}
	return accountenv.QueryUsage(context.Background(), acc.Home, bin)
}

func indentLines(s, prefix string) string {
	if s == "" {
		return prefix
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

func accountWeight(args []string, stdout *os.File) error {
	as, err := parseArgs(args, nil, nil)
	if err != nil {
		return usagef("account weight: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) != 2 {
		return usagef("account weight: expected NAME and N")
	}
	weight, err := parseWeight(as.pos[1])
	if err != nil {
		return err
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	idx := findAccountIndex(cfg, as.pos[0])
	if idx < 0 {
		return fmt.Errorf("account %q not found", as.pos[0])
	}
	cfg.Accounts[idx].Weight = weight
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	tryNotifyReload(paths, cfg)
	fmt.Fprintf(stdout, "Account %q weight set to %d.\n", cfg.Accounts[idx].Name, weight)
	return nil
}

func accountSetEnabled(args []string, stdout *os.File, enabled bool) error {
	as, err := parseArgs(args, nil, nil)
	if err != nil {
		return usagef("account enable/disable: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) != 1 {
		return usagef("account enable/disable: expected exactly one NAME")
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	idx := findAccountIndex(cfg, as.pos[0])
	if idx < 0 {
		return fmt.Errorf("account %q not found", as.pos[0])
	}
	v := enabled
	cfg.Accounts[idx].Enabled = &v
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	tryNotifyReload(paths, cfg)
	state := "disabled (existing sessions continue)"
	if enabled {
		state = "enabled"
	}
	fmt.Fprintf(stdout, "Account %q %s.\n", cfg.Accounts[idx].Name, state)
	return nil
}

func accountRemove(args []string, stdout *os.File) error {
	as, err := parseArgs(args, nil, []string{"force", "delete-home"})
	if err != nil {
		return usagef("account remove: %v", err)
	}
	if as.bools["help"] {
		fmt.Fprint(stdout, usageText)
		return nil
	}
	if len(as.pos) != 1 {
		return usagef("account remove: expected exactly one NAME")
	}
	paths, cfg, err := resolve()
	if err != nil {
		return err
	}
	idx := findAccountIndex(cfg, as.pos[0])
	if idx < 0 {
		return fmt.Errorf("account %q not found", as.pos[0])
	}
	acc := cfg.Accounts[idx]
	var active int
	if st, qerr := daemon.QueryStatus(context.Background(), daemon.EffectiveSocket(paths, cfg)); qerr == nil {
		for _, a := range st.Accounts {
			if a.ID == acc.ID {
				active = a.ActiveSessions
			}
		}
	}
	if active > 0 && !as.bools["force"] {
		return fmt.Errorf("account %q has %d active session(s); close them or pass --force", acc.Name, active)
	}
	deleteHome := as.bools["delete-home"]
	if deleteHome {
		if active > 0 {
			return fmt.Errorf("cannot --delete-home while account %q has %d active session(s)", acc.Name, active)
		}
		if err := validateManagedHome(paths.Accounts, acc.Home); err != nil {
			return err
		}
	}
	cfg.Accounts = append(cfg.Accounts[:idx], cfg.Accounts[idx+1:]...)
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	tryNotifyReload(paths, cfg)
	fmt.Fprintf(stdout, "Removed account %q from configuration.\n", acc.Name)
	if deleteHome {
		if err := os.RemoveAll(acc.Home); err != nil {
			return fmt.Errorf("remove managed home %s: %w", acc.Home, err)
		}
		fmt.Fprintf(stdout, "Deleted managed home %s.\n", acc.Home)
	} else {
		fmt.Fprintf(stdout, "Kept account home %s (pass --delete-home to remove a managed home).\n", acc.Home)
	}
	return nil
}

func validateManagedHome(accountsDir, home string) error {
	accountsAbs, err := filepath.Abs(accountsDir)
	if err != nil {
		return err
	}
	homeAbs, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(accountsAbs, homeAbs)
	if err != nil || rel == "." || rel == "" || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return fmt.Errorf("refusing to delete %s: only homes managed under %s can be deleted with --delete-home", home, accountsDir)
	}
	return nil
}
