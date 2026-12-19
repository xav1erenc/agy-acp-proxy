package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
	"github.com/xav1erenc/agy-acp-proxy/internal/accountenv"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/scheduler"
	"github.com/xav1erenc/agy-acp-proxy/internal/state"
	"github.com/xav1erenc/agy-acp-proxy/internal/sysutil"
)

const Version = "0.1.0-dev"

// EffectiveSocket resolves daemon.socket from config or the default path.
func EffectiveSocket(paths config.Paths, cfg *config.Config) string {
	if cfg != nil && strings.TrimSpace(cfg.Daemon.Socket) != "" {
		p := strings.TrimSpace(cfg.Daemon.Socket)
		if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(paths.ConfigFile), p)
		}
		return filepath.Clean(p)
	}
	return paths.Socket
}

// AccountStatus is diagnostic info for one configured account.
type AccountStatus struct {
	Name           string  `json:"name"`
	ID             string  `json:"id"`
	Home           string  `json:"home"`
	Weight         int     `json:"weight"`
	Enabled        bool    `json:"enabled"`
	SignedIn       bool    `json:"signed_in"`
	CooldownMS     int64   `json:"cooldown_ms"`
	LastError      string  `json:"last_error,omitempty"`
	ActiveSessions int     `json:"active_sessions"`
	Pinned         bool    `json:"pinned,omitempty"`
	Usage          any     `json:"usage,omitempty"`
}

// Status is returned by the daemon control endpoint.
type Status struct {
	OK            bool            `json:"ok"`
	Version       string          `json:"version"`
	PID           int             `json:"pid"`
	Socket        string          `json:"socket"`
	UptimeSeconds float64         `json:"uptime_seconds"`
	Connections   int             `json:"connections"`
	Sessions      int             `json:"sessions"`
	Accounts      []AccountStatus `json:"accounts"`
	DashboardURL  string          `json:"dashboard_url,omitempty"`
	Error         string          `json:"error,omitempty"`
}

// Server is the resident proxy daemon state.
type Server struct {
	paths      config.Paths
	socketPath string

	cfgMu sync.RWMutex
	cfg   *config.Config

	reloadMu sync.Mutex
	sched    *scheduler.Scheduler
	store    *state.Store
	logger   *log.Logger

	listener net.Listener
	started  time.Time

	dash *dashboardServer

	connsMu sync.Mutex
	conns   map[*conn]struct{}

	sessionsMu sync.Mutex
	sessions   map[string]*liveSession

	closing    atomic.Bool
	shutdownCh chan struct{}
	shutdownOnce sync.Once
	wg         sync.WaitGroup
}

func newServer(paths config.Paths, cfg *config.Config, store *state.Store, socketPath string, ln net.Listener, logger *log.Logger) *Server {
	s := &Server{
		paths:      paths,
		socketPath: socketPath,
		cfg:        cfg,
		sched:      scheduler.New(),
		store:      store,
		logger:     logger,
		listener:   ln,
		started:    time.Now(),
		conns:      map[*conn]struct{}{},
		sessions:   map[string]*liveSession{},
		shutdownCh: make(chan struct{}),
	}
	s.sched.Reload(cfg)
	return s
}

func (s *Server) logf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Printf(format, args...)
	}
}

func (s *Server) currentConfig() *config.Config {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	if cfg == nil {
		d := config.Defaults()
		return &d
	}
	return cfg
}

func (s *Server) reloadConfig() error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	cfg, err := config.Load(s.paths.ConfigFile)
	if err != nil {
		s.logf("config reload failed: %v", err)
		return err
	}
	s.cfgMu.Lock()
	s.cfg = cfg
	s.cfgMu.Unlock()
	s.sched.Reload(cfg)
	s.logf("configuration loaded: %d account(s)", len(cfg.Accounts))
	return nil
}

func (s *Server) requestShutdown() {
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
}

// Run starts the daemon and blocks until ctx is cancelled, a stop signal is
// received, or a control shutdown request arrives.
func Run(ctx context.Context, paths config.Paths) error {
	cfg, err := config.Load(paths.ConfigFile)
	if err != nil {
		return err
	}
	for _, dir := range []string{
		paths.DataDir,
		paths.Accounts,
		paths.ColdDir,
		filepath.Join(paths.DataDir, "transcripts"),
		filepath.Dir(paths.Socket),
		filepath.Dir(paths.ConfigFile),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
	}
	socketPath := EffectiveSocket(paths, cfg)
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return fmt.Errorf("create socket directory: %w", err)
	}

	lock, err := acquireDaemonLock(paths, socketPath)
	if err != nil {
		return err
	}
	defer lock.Close()

	store, err := state.Open(paths.StateDB)
	if err != nil {
		return err
	}
	defer store.Close()

	ln, cleanupEndpoint, err := listenTransport(socketPath)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", socketPath, err)
	}
	defer cleanupEndpoint()

	logger := log.New(os.Stderr, "agy-acp-proxy: ", log.LstdFlags)
	s := newServer(paths, cfg, store, socketPath, ln, logger)

	// The dashboard is optional: a failure to bind (port in use) must not
	// take down the proxy itself. It starts before the accept loop so that
	// Status never observes a half-published listener.
	if cfg.Dashboard.IsEnabled() {
		if err := s.startDashboard(); err != nil {
			s.logf("dashboard disabled: %v", err)
		}
	}

	pidData := []byte(fmt.Sprintf("%d\n", os.Getpid()))
	if err := os.WriteFile(paths.PIDFile, pidData, 0o600); err != nil {
		logger.Printf("write pid file: %v", err)
	} else {
		defer os.Remove(paths.PIDFile)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sigCtx, stopSignals := signal.NotifyContext(runCtx, stopSignals()...)
	defer stopSignals()

	// Shutdown triggers: OS signals, caller context, or control request.
	go func() {
		select {
		case <-sigCtx.Done():
		case <-s.shutdownCh:
		}
		cancel()
		_ = s.listener.Close()
	}()

	// Accept loop.
	acceptErr := make(chan error, 1)
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				if s.closing.Load() || runCtx.Err() != nil {
					acceptErr <- nil
				} else {
					acceptErr <- err
				}
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.handleRawConn(nc)
			}()
		}
	}()

	go s.watchConfigLoop(runCtx)
	go s.cleanupLoop(runCtx)

	s.logf("daemon started pid=%d socket=%s accounts=%d", os.Getpid(), socketPath, len(cfg.Accounts))

	var runErr error
	select {
	case <-runCtx.Done():
	case err := <-acceptErr:
		if err != nil {
			runErr = err
			s.logf("accept loop failed: %v", err)
		}
	}

	s.closing.Store(true)
	cancel()
	_ = ln.Close()
	if s.dash != nil {
		s.dash.shutdown()
	}

	// Close active connections; their cleanup retires workers and detaches
	// sessions.
	s.connsMu.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.connsMu.Unlock()
	for _, c := range conns {
		c.cancel()
		_ = c.rwc.Close()
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	grace := cfg.Daemon.ShutdownGrace.Std()
	if grace <= 0 {
		grace = 3 * time.Second
	}
	select {
	case <-done:
	case <-time.After(grace + 5*time.Second):
		s.logf("timed out waiting for connections to close")
	}
	// Best-effort kill any worker still registered (normally none).
	s.retireAllWorkers(grace)

	s.logf("daemon stopped")
	return runErr
}

func acquireDaemonLock(paths config.Paths, socketPath string) (interface{ Close() error }, error) {
	lock, err := sysutil.AcquireLock(paths.LockFile)
	if err == nil {
		return lock, nil
	}
	if !errors.Is(err, sysutil.ErrLocked) {
		return nil, fmt.Errorf("acquire daemon lock: %w", err)
	}
	if runtime.GOOS == "windows" {
		// A Windows lock is an exclusive file that can remain after a crash.
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		conn, derr := dialTransport(ctx, socketPath)
		cancel()
		if derr != nil {
			_ = os.Remove(paths.LockFile)
			lock, err = sysutil.AcquireLock(paths.LockFile)
			if err == nil {
				return lock, nil
			}
		} else {
			_ = conn.Close()
		}
	}
	return nil, errors.New("another daemon is already running for this proxy home")
}

func (s *Server) watchConfigLoop(ctx context.Context) {
	var lastMod time.Time
	var lastSize int64
	if info, err := os.Stat(s.paths.ConfigFile); err == nil {
		lastMod, lastSize = info.ModTime(), info.Size()
	}
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			info, err := os.Stat(s.paths.ConfigFile)
			if err != nil {
				continue
			}
			if info.ModTime() != lastMod || info.Size() != lastSize {
				lastMod, lastSize = info.ModTime(), info.Size()
				if err := s.reloadConfig(); err != nil {
					s.logf("configuration reload failed: %v", err)
				}
			}
		}
	}
}

func (s *Server) cleanupInterval() time.Duration {
	cfg := s.currentConfig()
	candidates := []time.Duration{}
	if d := cfg.Daemon.IdleWorkerTTL.Std(); d > 0 {
		candidates = append(candidates, d/2)
	}
	if d := cfg.Daemon.DetachedSessionTTL.Std(); d > 0 {
		candidates = append(candidates, d/2)
	}
	if d := cfg.Migration.ColdStoreTTL.Std(); d > 0 {
		candidates = append(candidates, d/2)
	}
	if len(candidates) == 0 {
		return 30 * time.Second
	}
	min := candidates[0]
	for _, d := range candidates[1:] {
		if d < min {
			min = d
		}
	}
	if min < 100*time.Millisecond {
		min = 100 * time.Millisecond
	}
	if min > 30*time.Second {
		min = 30 * time.Second
	}
	return min
}

func (s *Server) cleanupLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cleanupInterval()):
			s.cleanupOnce()
		}
	}
}

func (s *Server) cleanupOnce() {
	cfg := s.currentConfig()
	now := time.Now()
	grace := cfg.Daemon.ShutdownGrace.Std()
	if grace <= 0 {
		grace = 3 * time.Second
	}
	if idle := cfg.Daemon.IdleWorkerTTL.Std(); idle > 0 {
		s.connsMu.Lock()
		conns := make([]*conn, 0, len(s.conns))
		for c := range s.conns {
			conns = append(conns, c)
		}
		s.connsMu.Unlock()
		for _, c := range conns {
			for _, w := range c.workersSnapshot() {
				if w.retiring.Load() || w.isDead() || w.activeCalls.Load() != 0 {
					continue
				}
				if now.Sub(w.lastUsed()) >= idle {
					go w.retire(grace)
				}
			}
		}
	}
	if detachedTTL := cfg.Daemon.DetachedSessionTTL.Std(); detachedTTL > 0 {
		type victim struct{ ls *liveSession }
		var victims []victim
		s.sessionsMu.Lock()
		for _, ls := range s.sessions {
			ls.mu.Lock()
			if ls.owner == nil && ls.activePrompt == nil && now.Sub(ls.lastActivity) >= detachedTTL {
				victims = append(victims, victim{ls: ls})
			}
			ls.mu.Unlock()
		}
		s.sessionsMu.Unlock()
		for _, v := range victims {
			s.deleteLiveSession(v.ls)
		}
	}
	if coldTTL := cfg.Migration.ColdStoreTTL.Std(); coldTTL > 0 {
		s.cleanupColdFiles(now.Add(-coldTTL))
	}
}

func (s *Server) cleanupColdFiles(cutoff time.Time) {
	entries, err := os.ReadDir(s.paths.ColdDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		path := filepath.Join(s.paths.ColdDir, e.Name())
		if e.IsDir() {
			sub, err := os.ReadDir(path)
			if err != nil {
				continue
			}
			for _, se := range sub {
				if se.IsDir() {
					continue
				}
				sp := filepath.Join(path, se.Name())
				if info, err := se.Info(); err == nil && info.ModTime().Before(cutoff) {
					_ = os.Remove(sp)
				}
			}
			if remaining, err := os.ReadDir(path); err == nil && len(remaining) == 0 {
				_ = os.Remove(path)
			}
		} else if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
	}
}

func (s *Server) retireAllWorkers(grace time.Duration) {
	s.connsMu.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.connsMu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		for _, w := range c.workersSnapshot() {
			wg.Add(1)
			go func(w *worker) {
				defer wg.Done()
				w.retire(grace)
			}(w)
		}
	}
	wg.Wait()
}

type shimHandshake struct {
	Shim    int    `json:"agy_acp_proxy_shim"`
	Pin     string `json:"pin,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Control string `json:"control,omitempty"`
}

type controlAck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func (s *Server) handleRawConn(nc net.Conn) {
	defer func() {
		if r := recover(); r != nil {
			s.logf("connection panic: %v", r)
			_ = nc.Close()
		}
	}()
	cfg := s.currentConfig()
	rd := acp.NewReader(nc, cfg.Daemon.MaxMessageBytes)
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := rd.Read()
	if err != nil {
		_ = nc.Close()
		return
	}
	_ = nc.SetReadDeadline(time.Time{})
	var hs shimHandshake
	if err := json.Unmarshal(line, &hs); err != nil {
		_ = writeControlLine(nc, controlAck{Error: "invalid handshake"})
		_ = nc.Close()
		return
	}
	if hs.Control != "" {
		s.handleControl(nc, hs)
		_ = nc.Close()
		return
	}
	if hs.Shim != 1 {
		_ = writeControlLine(nc, controlAck{Error: "unsupported handshake"})
		_ = nc.Close()
		return
	}
	if s.closing.Load() {
		_ = writeControlLine(nc, controlAck{Error: "daemon is shutting down"})
		_ = nc.Close()
		return
	}
	if hs.Pin != "" {
		if a := s.currentConfig().AccountByName(hs.Pin); a == nil {
			_ = writeControlLine(nc, controlAck{Error: fmt.Sprintf("account %q is not configured", hs.Pin)})
			_ = nc.Close()
			return
		}
	}
	c := newConn(s, nc, rd, hs.Pin, hs.Cwd)
	s.registerConn(c)
	if err := writeControlLine(nc, controlAck{OK: true}); err != nil {
		s.unregisterConn(c)
		_ = nc.Close()
		return
	}
	c.serve()
}

func (s *Server) handleControl(nc net.Conn, hs shimHandshake) {
	switch hs.Control {
	case "status":
		b, err := json.Marshal(s.Status())
		if err != nil {
			_ = writeControlLine(nc, controlAck{Error: err.Error()})
			return
		}
		_ = acp.WriteLine(nc, b)
	case "reload":
		if err := s.reloadConfig(); err != nil {
			_ = writeControlLine(nc, controlAck{Error: err.Error()})
			return
		}
		_ = writeControlLine(nc, controlAck{OK: true})
	case "shutdown":
		_ = writeControlLine(nc, controlAck{OK: true})
		s.requestShutdown()
	default:
		_ = writeControlLine(nc, controlAck{Error: "unknown control request"})
	}
}

func writeControlLine(w net.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return acp.WriteLine(w, b)
}

// Status builds a diagnostic snapshot that is also used by the CLI.
func (s *Server) Status() Status {
	cfg := s.currentConfig()
	st := Status{
		OK:            true,
		Version:       Version,
		PID:           os.Getpid(),
		Socket:        s.socketPath,
		UptimeSeconds: time.Since(s.started).Seconds(),
	}
	s.connsMu.Lock()
	st.Connections = len(s.conns)
	s.connsMu.Unlock()
	active := map[string]int{}
	s.sessionsMu.Lock()
	st.Sessions = len(s.sessions)
	for _, ls := range s.sessions {
		rec := ls.recordCopy()
		active[rec.AccountID]++
	}
	s.sessionsMu.Unlock()
	st.Accounts = make([]AccountStatus, 0, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		cooldown, lastErr, _ := s.sched.Health(a.ID)
		st.Accounts = append(st.Accounts, AccountStatus{
			Name:           a.Name,
			ID:             a.ID,
			Home:           a.Home,
			Weight:         a.Weight,
			Enabled:        a.IsEnabled(),
			SignedIn:       accountenv.SignedIn(a.Home),
			CooldownMS:     cooldown.Milliseconds(),
			LastError:      lastErr,
			ActiveSessions: active[a.ID],
		})
	}
	if s.dash != nil && s.dash.ln != nil {
		st.DashboardURL = "http://" + s.dash.ln.Addr().String() + "/"
	}
	return st
}

func (s *Server) registerConn(c *conn) {
	s.connsMu.Lock()
	s.conns[c] = struct{}{}
	s.connsMu.Unlock()
}

func (s *Server) unregisterConn(c *conn) {
	s.connsMu.Lock()
	delete(s.conns, c)
	s.connsMu.Unlock()
}

func (s *Server) sessionsForConn(c *conn) []*liveSession {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	var out []*liveSession
	for _, ls := range s.sessions {
		ls.mu.Lock()
		owner := ls.owner
		ls.mu.Unlock()
		if owner == c {
			out = append(out, ls)
		}
	}
	return out
}

func (s *Server) lookupSession(id string) *liveSession {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	return s.sessions[id]
}

func (s *Server) registerSession(ls *liveSession) {
	s.sessionsMu.Lock()
	s.sessions[ls.publicID] = ls
	s.sessionsMu.Unlock()
}

func (s *Server) getOrCreateLiveSession(id string, rec *state.SessionRecord) *liveSession {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	if ls := s.sessions[id]; ls != nil {
		return ls
	}
	ls := newLiveSession(s, rec, nil, nil)
	s.sessions[id] = ls
	return ls
}

func (s *Server) deleteLiveSession(ls *liveSession) {
	if ls == nil {
		return
	}
	s.sessionsMu.Lock()
	if s.sessions[ls.publicID] == ls {
		delete(s.sessions, ls.publicID)
	}
	s.sessionsMu.Unlock()
	owner := ls.ownerConn()
	if owner != nil {
		for _, w := range owner.workersSnapshot() {
			w.removeLiveSessions(ls)
		}
	}
	_ = s.store.DeleteSession(ls.publicID)
	s.removeSessionFiles(ls.publicID)
}

func (s *Server) removeSessionFiles(publicID string) {
	transcript := filepath.Join(s.paths.DataDir, "transcripts", publicID+".jsonl")
	_ = os.Remove(transcript)
	_ = os.RemoveAll(filepath.Join(s.paths.ColdDir, publicID))
}

func (w *worker) removeLiveSessions(ls *liveSession) {
	w.sessionsMu.Lock()
	for id, v := range w.sessions {
		if v == ls {
			delete(w.sessions, id)
		}
	}
	w.sessionsMu.Unlock()
}

func (s *Server) adoptUpstreamSession(w *worker, item map[string]json.RawMessage, upstreamID string) *liveSession {
	var cwd, title string
	if raw, ok := item["cwd"]; ok {
		_ = json.Unmarshal(raw, &cwd)
	}
	for _, key := range []string{"title", "name"} {
		if raw, ok := item[key]; ok {
			var str string
			if json.Unmarshal(raw, &str) == nil && str != "" {
				title = str
				break
			}
		}
	}
	rec := &state.SessionRecord{
		ID:         config.NewSessionID(),
		AccountID:  w.account.ID,
		UpstreamID: upstreamID,
		Generation: 1,
		Cwd:        cwd,
		Title:      title,
	}
	ls := newLiveSession(s, rec, nil, nil)
	if err := s.store.SaveSession(&ls.record); err != nil {
		s.logf("save listed session: %v", err)
	}
	s.registerSession(ls)
	w.addSession(upstreamID, ls)
	return ls
}

func (s *Server) evictOneIdleWorker(max int) bool {
	if max <= 0 {
		return true
	}
	s.connsMu.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.connsMu.Unlock()
	total := 0
	var victim *worker
	var oldest time.Time
	for _, c := range conns {
		for _, w := range c.workersSnapshot() {
			if w.retiring.Load() || w.isDead() {
				continue
			}
			total++
			if w.activeCalls.Load() == 0 {
				lu := w.lastUsed()
				if victim == nil || lu.Before(oldest) {
					victim = w
					oldest = lu
				}
			}
		}
	}
	if total < max {
		return true
	}
	if victim == nil {
		return false
	}
	grace := s.currentConfig().Daemon.ShutdownGrace.Std()
	if grace <= 0 {
		grace = 3 * time.Second
	}
	go victim.retire(grace)
	return true
}
