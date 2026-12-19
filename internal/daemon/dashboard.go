package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/accountenv"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/webui"
)

// dashboardHeader is required on every mutating dashboard request. Browsers
// cannot send a custom header cross-origin without a successful CORS
// preflight, and this server never answers one, which blocks CSRF from other
// origins.
const dashboardHeader = "X-Agy-Dashboard"

// dashboardServer serves the local web dashboard over loopback HTTP.
type dashboardServer struct {
	srv  *Server
	http *http.Server
	ln   net.Listener

	// loginMu serializes account mutations so concurrent edits cannot
	// interleave read-modify-write cycles on the config file.
	mu sync.Mutex
}

// startDashboard binds the configured loopback address and serves the API
// plus the embedded single-page app. It returns an error only when the
// listener cannot be created; handler failures are logged.
func (s *Server) startDashboard() error {
	cfg := s.currentConfig()
	addr := strings.TrimSpace(cfg.Dashboard.Addr)
	if addr == "" {
		addr = config.DefaultDashboardAddr
	}
	// Re-validate even though config validation already does: the daemon may
	// have been started with a config edited after validation was bypassed.
	if err := config.ValidateDashboardAddr(addr); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("dashboard listen on %s: %w", addr, err)
	}
	d := &dashboardServer{srv: s, ln: ln}
	d.http = &http.Server{
		Handler:           d.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.dash = d
	go func() {
		if err := d.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("dashboard stopped: %v", err)
		}
	}()
	s.logf("dashboard listening on http://%s/", ln.Addr().String())
	return nil
}

// shutdown stops the dashboard listener, waiting briefly for in-flight
// requests to finish.
func (d *dashboardServer) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = d.http.Shutdown(ctx)
}

func (d *dashboardServer) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/status", d.handleStatus)
	mux.HandleFunc("GET /api/accounts", d.handleAccounts)
	mux.HandleFunc("POST /api/accounts", d.handleAccountAdd)
	mux.HandleFunc("GET /api/accounts/{name}", d.handleAccountGet)
	mux.HandleFunc("PATCH /api/accounts/{name}", d.handleAccountPatch)
	mux.HandleFunc("DELETE /api/accounts/{name}", d.handleAccountDelete)
	mux.HandleFunc("GET /api/accounts/{name}/usage", d.handleAccountUsage)
	mux.HandleFunc("GET /api/sessions", d.handleSessions)
	mux.HandleFunc("POST /api/reload", d.handleReload)

	// The single-page app: any non-API path serves the embedded bundle.
	mux.HandleFunc("/", d.handleSPA)

	return d.guard(mux)
}

// guard enforces the local-only contract: loopback Host (DNS-rebinding
// protection) and, for mutations, the custom header described above.
func (d *dashboardServer) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostIsLoopback(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get(dashboardHeader) == "" {
				http.Error(w, "missing dashboard header", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

func hostIsLoopback(host string) bool {
	h := strings.TrimSpace(host)
	if i := strings.LastIndex(h, ":"); i > 0 && !strings.Contains(h[i+1:], "]") {
		// Only strip a numeric or named port; bare IPv6 keeps its colons.
		if port := h[i+1:]; port != "" && !isAllDigits(port) {
			h = h[:i]
		} else if isAllDigits(port) {
			h = h[:i]
		}
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decodeJSON(r *http.Request, v any) error {
	body := io.LimitReader(r.Body, 1<<20)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func (d *dashboardServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, d.srv.Status())
}

// accountView is the API representation of one account.
type accountView struct {
	Name           string          `json:"name"`
	ID             string          `json:"id"`
	Home           string          `json:"home"`
	Weight         int             `json:"weight"`
	Enabled        bool            `json:"enabled"`
	SignedIn       bool            `json:"signed_in"`
	CooldownMS     int64           `json:"cooldown_ms"`
	LastError      string          `json:"last_error,omitempty"`
	ActiveSessions int             `json:"active_sessions"`
	Usage          json.RawMessage `json:"usage,omitempty"`
	UsageError     string          `json:"usage_error,omitempty"`
}

func (d *dashboardServer) handleAccounts(w http.ResponseWriter, r *http.Request) {
	st := d.srv.Status()
	views := make([]accountView, 0, len(st.Accounts))
	for _, a := range st.Accounts {
		views = append(views, accountView{
			Name:           a.Name,
			ID:             a.ID,
			Home:           a.Home,
			Weight:         a.Weight,
			Enabled:        a.Enabled,
			SignedIn:       a.SignedIn,
			CooldownMS:     a.CooldownMS,
			LastError:      a.LastError,
			ActiveSessions: a.ActiveSessions,
		})
	}
	writeJSON(w, http.StatusOK, views)
}

func (d *dashboardServer) handleAccountGet(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	st := d.srv.Status()
	for _, a := range st.Accounts {
		if strings.EqualFold(a.Name, name) {
			writeJSON(w, http.StatusOK, accountView{
				Name:           a.Name,
				ID:             a.ID,
				Home:           a.Home,
				Weight:         a.Weight,
				Enabled:        a.Enabled,
				SignedIn:       a.SignedIn,
				CooldownMS:     a.CooldownMS,
				LastError:      a.LastError,
				ActiveSessions: a.ActiveSessions,
			})
			return
		}
	}
	writeAPIError(w, http.StatusNotFound, fmt.Sprintf("account %q not found", name))
}

type addAccountRequest struct {
	Name   string `json:"name"`
	Weight int    `json:"weight,omitempty"`
	Home   string `json:"home,omitempty"`
}

func (d *dashboardServer) handleAccountAdd(w http.ResponseWriter, r *http.Request) {
	var req addAccountRequest
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		writeAPIError(w, http.StatusBadRequest, "name must be non-empty and contain no whitespace")
		return
	}
	if req.Weight < 0 {
		writeAPIError(w, http.StatusBadRequest, "weight must be positive")
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	cfg, err := config.Load(d.srv.paths.ConfigFile)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if indexAccount(cfg, name) >= 0 {
		writeAPIError(w, http.StatusConflict, fmt.Sprintf("account %q already exists", name))
		return
	}
	home := strings.TrimSpace(req.Home)
	if home == "" {
		id := "acct_" + config.NewID()
		home = filepath.Join(d.srv.paths.Accounts, id)
	} else {
		abs, err := filepath.Abs(home)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
		home = abs
	}
	weight := req.Weight
	if weight == 0 {
		weight = 1
	}
	enabled := true
	id := "acct_" + config.NewID()
	if strings.TrimSpace(req.Home) == "" {
		// Managed home: derive the ID from the path we just built and
		// create it so the account is immediately usable.
		id = filepath.Base(home)
		if err := os.MkdirAll(home, 0o700); err != nil {
			writeAPIError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	cfg.Accounts = append(cfg.Accounts, config.AccountConfig{
		ID: id, Name: name, Home: home, Weight: weight, Enabled: &enabled,
	})
	if err := config.Save(d.srv.paths.ConfigFile, cfg); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.srv.reloadConfig()
	writeJSON(w, http.StatusCreated, map[string]any{
		"name": name, "id": id, "home": home, "weight": weight, "enabled": true,
	})
}

type patchAccountRequest struct {
	Weight  *int  `json:"weight,omitempty"`
	Enabled *bool `json:"enabled,omitempty"`
}

func (d *dashboardServer) handleAccountPatch(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req patchAccountRequest
	if err := decodeJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Weight == nil && req.Enabled == nil {
		writeAPIError(w, http.StatusBadRequest, "nothing to update")
		return
	}
	if req.Weight != nil && *req.Weight <= 0 {
		writeAPIError(w, http.StatusBadRequest, "weight must be positive")
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	cfg, err := config.Load(d.srv.paths.ConfigFile)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	idx := indexAccount(cfg, name)
	if idx < 0 {
		writeAPIError(w, http.StatusNotFound, fmt.Sprintf("account %q not found", name))
		return
	}
	if req.Weight != nil {
		cfg.Accounts[idx].Weight = *req.Weight
	}
	if req.Enabled != nil {
		v := *req.Enabled
		cfg.Accounts[idx].Enabled = &v
	}
	if err := config.Save(d.srv.paths.ConfigFile, cfg); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.srv.reloadConfig()
	writeJSON(w, http.StatusOK, map[string]any{
		"name": cfg.Accounts[idx].Name,
		"weight": cfg.Accounts[idx].Weight,
		"enabled": cfg.Accounts[idx].IsEnabled(),
	})
}

type deleteAccountRequest struct {
	Force      bool `json:"force,omitempty"`
	DeleteHome bool `json:"delete_home,omitempty"`
}

func (d *dashboardServer) handleAccountDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req deleteAccountRequest
	// A body is optional for DELETE; an empty one means conservative defaults.
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	cfg, err := config.Load(d.srv.paths.ConfigFile)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	idx := indexAccount(cfg, name)
	if idx < 0 {
		writeAPIError(w, http.StatusNotFound, fmt.Sprintf("account %q not found", name))
		return
	}
	acc := cfg.Accounts[idx]
	active := 0
	for _, a := range d.srv.Status().Accounts {
		if a.ID == acc.ID {
			active = a.ActiveSessions
		}
	}
	if active > 0 && !req.Force {
		writeAPIError(w, http.StatusConflict,
			fmt.Sprintf("account %q has %d active session(s); pass force to remove it", acc.Name, active))
		return
	}
	if req.DeleteHome {
		if active > 0 {
			writeAPIError(w, http.StatusConflict, "cannot delete the home while sessions are active")
			return
		}
		if err := validateManagedHome(d.srv.paths.Accounts, acc.Home); err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	cfg.Accounts = append(cfg.Accounts[:idx], cfg.Accounts[idx+1:]...)
	if err := config.Save(d.srv.paths.ConfigFile, cfg); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.srv.reloadConfig()
	deletedHome := ""
	if req.DeleteHome {
		if err := os.RemoveAll(acc.Home); err != nil {
			writeAPIError(w, http.StatusInternalServerError, fmt.Sprintf("removed from config but home deletion failed: %v", err))
			return
		}
		deletedHome = acc.Home
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": acc.Name, "home_deleted": deletedHome,
	})
}

func (d *dashboardServer) handleAccountUsage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	cfg := d.srv.currentConfig()
	idx := indexAccount(cfg, name)
	if idx < 0 {
		writeAPIError(w, http.StatusNotFound, fmt.Sprintf("account %q not found", name))
		return
	}
	acc := cfg.Accounts[idx]
	bin := strings.TrimSpace(cfg.Daemon.AgyBinary)
	if bin == "" {
		bin = config.DefaultAgyBinary
	}
	out, err := accountenv.QueryUsage(r.Context(), acc.Home, bin)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = io.WriteString(w, out)
}

type sessionView struct {
	ID         string     `json:"id"`
	Account    string     `json:"account"`
	AccountID  string     `json:"account_id"`
	Generation int        `json:"generation"`
	Title      string     `json:"title,omitempty"`
	Cwd        string     `json:"cwd,omitempty"`
	Live       bool       `json:"live"`
	Prompted   bool       `json:"prompted"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
}

func (d *dashboardServer) handleSessions(w http.ResponseWriter, r *http.Request) {
	recs, err := d.srv.store.ListSessions()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	cfg := d.srv.currentConfig()
	nameByID := map[string]string{}
	for _, a := range cfg.Accounts {
		nameByID[a.ID] = a.Name
	}
	live := map[string]bool{}
	d.srv.sessionsMu.Lock()
	for id := range d.srv.sessions {
		live[id] = true
	}
	d.srv.sessionsMu.Unlock()

	views := make([]sessionView, 0, len(recs))
	for _, rec := range recs {
		v := sessionView{
			ID:         rec.ID,
			Account:    nameByID[rec.AccountID],
			AccountID:  rec.AccountID,
			Generation: rec.Generation,
			Title:      rec.Title,
			Cwd:        rec.Cwd,
			Live:       live[rec.ID],
			Prompted:   rec.HasPrompted,
			CreatedAt:  rec.CreatedAt,
			UpdatedAt:  rec.UpdatedAt,
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, views)
}

func (d *dashboardServer) handleReload(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.srv.reloadConfig(); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleSPA serves the embedded single-page app with index.html as the
// fallback for client-side routes.
func (d *dashboardServer) handleSPA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	path := strings.TrimPrefix(filepath.Clean(r.URL.Path), "/")
	if path == "" || path == "." {
		path = "index.html"
	}
	data, err := fs.ReadFile(webui.Dist, path)
	if err != nil {
		// Unknown path: hand the router the app shell.
		data, err = fs.ReadFile(webui.Dist, "index.html")
		if err != nil {
			http.Error(w, "dashboard assets are not built", http.StatusNotFound)
			return
		}
		path = "index.html"
	}
	// Vite fingerprints asset filenames, so they are safe to cache hard;
	// the shell must always revalidate.
	if strings.HasPrefix(path, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if strings.HasSuffix(path, ".js") {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	} else if strings.HasSuffix(path, ".css") {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	} else if strings.HasSuffix(path, ".html") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	} else if ctype := mime.TypeByExtension(filepath.Ext(path)); ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	_, _ = w.Write(data)
}

// indexAccount finds an account by name, case-insensitively.
func indexAccount(cfg *config.Config, name string) int {
	for i := range cfg.Accounts {
		if strings.EqualFold(cfg.Accounts[i].Name, name) {
			return i
		}
	}
	return -1
}

// validateManagedHome ensures a home being deleted lives under the managed
// accounts directory (mirrors the CLI's check).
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
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("refusing to delete %s: not a managed home under %s", home, accountsAbs)
	}
	return nil
}

// ensure the embedded FS is a valid fs.FS (compile-time check).
var _ fs.FS = webui.Dist
