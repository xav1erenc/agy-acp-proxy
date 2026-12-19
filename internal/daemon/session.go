package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/failure"
	"github.com/xav1erenc/agy-acp-proxy/internal/journal"
	"github.com/xav1erenc/agy-acp-proxy/internal/state"
)

// activePrompt tracks the prompt currently in flight for a session so cancel
// notifications can be routed even while migration switches workers.
type activePrompt struct {
	mu            sync.Mutex
	cancelled     bool
	worker        *worker
	upstreamID    string
	pendingResult json.RawMessage
}

func (a *activePrompt) setWorker(w *worker, upstreamID string) {
	a.mu.Lock()
	a.worker = w
	a.upstreamID = upstreamID
	a.mu.Unlock()
}

func (a *activePrompt) markCancel() {
	a.mu.Lock()
	a.cancelled = true
	a.mu.Unlock()
}

func (a *activePrompt) isCancelled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cancelled
}

func (a *activePrompt) getWorker() (*worker, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.worker, a.upstreamID
}

type liveSession struct {
	srv      *Server
	publicID string

	mu           sync.Mutex
	record       state.SessionRecord
	owner        *conn
	journal      *journal.Journal
	createParams json.RawMessage
	activePrompt *activePrompt
	lastActivity time.Time

	ensureMu sync.Mutex
	txMu     sync.Mutex
}

func newLiveSession(srv *Server, rec *state.SessionRecord, createParams json.RawMessage, owner *conn) *liveSession {
	cp := *rec
	if rec.ConfigOps != nil {
		cp.ConfigOps = append([]state.ConfigOp(nil), rec.ConfigOps...)
	}
	ls := &liveSession{
		srv:          srv,
		publicID:     cp.ID,
		record:       cp,
		owner:        owner,
		journal:      journal.New(),
		createParams: append(json.RawMessage(nil), createParams...),
		lastActivity: time.Now(),
	}
	return ls
}

func (ls *liveSession) touch() {
	ls.mu.Lock()
	ls.lastActivity = time.Now()
	ls.mu.Unlock()
}

func (ls *liveSession) lastActive() time.Time {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.lastActivity
}

func (ls *liveSession) ownerConn() *conn {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.owner
}

func (ls *liveSession) recordCopy() state.SessionRecord {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	cp := ls.record
	if ls.record.ConfigOps != nil {
		cp.ConfigOps = append([]state.ConfigOp(nil), ls.record.ConfigOps...)
	}
	return cp
}

func (ls *liveSession) currentUpstreamID() string {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.record.UpstreamID
}

func (ls *liveSession) saveLocked() {
	if err := ls.srv.store.SaveSession(&ls.record); err != nil {
		ls.srv.logf("save session %s: %v", ls.publicID, err)
	}
}

func (ls *liveSession) claimOwner(c *conn) error {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.closed() {
		return errors.New("session has been deleted")
	}
	if ls.owner != nil && ls.owner != c {
		return errors.New("session is attached to another connection")
	}
	ls.owner = c
	ls.lastActivity = time.Now()
	return nil
}

func (ls *liveSession) closed() bool {
	return ls.srv.lookupSession(ls.publicID) != ls
}

func (ls *liveSession) attachForLoad(c *conn) error {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.owner != nil && ls.owner != c {
		return errors.New("session is attached to another connection")
	}
	if ls.activePrompt != nil {
		return errors.New("session has a prompt in progress")
	}
	ls.owner = c
	ls.lastActivity = time.Now()
	return nil
}

func (ls *liveSession) detach(c *conn) {
	ls.mu.Lock()
	if ls.owner == c {
		ls.owner = nil
		ls.lastActivity = time.Now()
	}
	ap := ls.activePrompt
	ls.mu.Unlock()
	if ap != nil {
		ap.markCancel()
	}
}

func (ls *liveSession) beginPrompt(c *conn) (*activePrompt, error) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.owner != c {
		return nil, errors.New("session is not attached to this connection")
	}
	if ls.activePrompt != nil {
		return nil, errors.New("a prompt is already in progress for this session")
	}
	ap := &activePrompt{}
	ls.activePrompt = ap
	ls.lastActivity = time.Now()
	return ap, nil
}

func (ls *liveSession) endPrompt(ap *activePrompt) {
	ls.mu.Lock()
	if ls.activePrompt == ap {
		ls.activePrompt = nil
	}
	ls.lastActivity = time.Now()
	ls.mu.Unlock()
}

func (ls *liveSession) cancelActivePrompt() (*worker, string) {
	ls.mu.Lock()
	ap := ls.activePrompt
	ls.mu.Unlock()
	if ap == nil {
		return nil, ""
	}
	ap.markCancel()
	return ap.getWorker()
}

func (ls *liveSession) currentWorker() (*worker, string) {
	ls.mu.Lock()
	owner := ls.owner
	rec := ls.record
	ls.mu.Unlock()
	if owner == nil {
		return nil, rec.UpstreamID
	}
	owner.workersMu.Lock()
	w := owner.workers[rec.AccountID]
	owner.workersMu.Unlock()
	if w == nil || w.isDead() {
		return nil, rec.UpstreamID
	}
	return w, rec.UpstreamID
}

func (ls *liveSession) appendConfigOp(method string, cleanParams json.RawMessage) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	op := state.ConfigOp{Method: method, Params: append(json.RawMessage(nil), cleanParams...)}
	// Avoid unbounded growth and duplicate latest entries.
	if n := len(ls.record.ConfigOps); n > 0 {
		last := ls.record.ConfigOps[n-1]
		if last.Method == op.Method && string(last.Params) == string(op.Params) {
			return
		}
	}
	ls.record.ConfigOps = append(ls.record.ConfigOps, op)
	if len(ls.record.ConfigOps) > 64 {
		ls.record.ConfigOps = append([]state.ConfigOp(nil), ls.record.ConfigOps[len(ls.record.ConfigOps)-64:]...)
	}
	ls.record.UpdatedAt = time.Now()
	ls.saveLocked()
}

func (ls *liveSession) observeUpdate(params json.RawMessage, outRaw []byte) {
	ls.journal.ObserveUpdate(params)
	ls.appendTranscript(outRaw)
	ls.touch()
}

func (ls *liveSession) transcriptFile() string {
	return filepath.Join(ls.srv.paths.DataDir, "transcripts", ls.publicID+".jsonl")
}

func (ls *liveSession) appendTranscript(raw []byte) {
	if !ls.srv.currentConfig().Daemon.TranscriptsEnabled() || len(raw) == 0 {
		return
	}
	ls.txMu.Lock()
	defer ls.txMu.Unlock()
	path := ls.transcriptFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		ls.srv.logf("create transcript dir: %v", err)
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		ls.srv.logf("open transcript for %s: %v", ls.publicID, err)
		return
	}
	defer f.Close()
	if err := acp.WriteLine(f, raw); err != nil {
		ls.srv.logf("append transcript for %s: %v", ls.publicID, err)
	}
}

func (ls *liveSession) appendUserPromptToTranscript(promptRaw json.RawMessage) {
	if !ls.srv.currentConfig().Daemon.TranscriptsEnabled() {
		return
	}
	text := journal.ExtractUserPrompt(promptRaw)
	if strings.TrimSpace(text) == "" {
		return
	}
	params, err := json.Marshal(map[string]any{
		"sessionId": ls.publicID,
		"update": map[string]any{
			"sessionUpdate": "user_message_chunk",
			"content":       map[string]any{"type": "text", "text": text},
		},
	})
	if err != nil {
		return
	}
	msg := acp.NewNotification("session/update", params)
	raw, err := msg.Bytes()
	if err != nil {
		return
	}
	ls.appendTranscript(raw)
}

func (ls *liveSession) hasTranscript() bool {
	_, err := os.Stat(ls.transcriptFile())
	return err == nil
}

func (ls *liveSession) replayTranscript(c *conn) {
	if !ls.srv.currentConfig().Daemon.TranscriptsEnabled() {
		return
	}
	f, err := os.Open(ls.transcriptFile())
	if err != nil {
		return
	}
	defer f.Close()
	rd := acp.NewReader(f, ls.srv.currentConfig().Daemon.MaxMessageBytes)
	for {
		line, err := rd.Read()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				ls.srv.logf("read transcript for %s: %v", ls.publicID, err)
			}
			return
		}
		if !json.Valid(line) {
			continue
		}
		if err := c.writeRaw(line); err != nil {
			return
		}
	}
}

func (ls *liveSession) writeColdSnapshot(gen int) string {
	cfg := ls.srv.currentConfig()
	if !cfg.Migration.WriteColdStore {
		return ""
	}
	dir := filepath.Join(ls.srv.paths.ColdDir, ls.publicID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		ls.srv.logf("create cold dir: %v", err)
		return ""
	}
	name := fmt.Sprintf("gen-%d-%d.json", gen, time.Now().UnixNano())
	path := filepath.Join(dir, name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, ls.journal.Snapshot(), 0o600); err != nil {
		ls.srv.logf("write cold snapshot: %v", err)
		return ""
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		ls.srv.logf("commit cold snapshot: %v", err)
		return ""
	}
	return path
}

func sanitizeSessionParams(params json.RawMessage) json.RawMessage {
	if len(params) == 0 {
		return json.RawMessage(`{}`)
	}
	clean, err := acp.WithoutSessionID(params)
	if err != nil {
		return append(json.RawMessage(nil), params...)
	}
	return clean
}

func paramsCwd(params json.RawMessage) string {
	if len(params) == 0 {
		return ""
	}
	var p struct {
		Cwd string `json:"cwd"`
	}
	_ = json.Unmarshal(params, &p)
	return p.Cwd
}

// attachParams constructs session/load or session/resume parameters from the
// session's stored creation parameters plus the current upstream ID.
func (ls *liveSession) attachParams(upstreamID string) json.RawMessage {
	ls.mu.Lock()
	cp := append(json.RawMessage(nil), ls.createParams...)
	cwd := ls.record.Cwd
	ls.mu.Unlock()
	obj := map[string]json.RawMessage{}
	if len(cp) > 0 {
		_ = json.Unmarshal(cp, &obj)
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	if _, ok := obj["cwd"]; !ok && cwd != "" {
		obj["cwd"] = mustMarshal(cwd)
	}
	if _, ok := obj["mcpServers"]; !ok {
		obj["mcpServers"] = json.RawMessage(`[]`)
	}
	obj["sessionId"] = mustMarshal(upstreamID)
	out, _ := json.Marshal(obj)
	return out
}

func mustMarshal(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (ls *liveSession) setCreateParamsFromLoad(params json.RawMessage) {
	clean := sanitizeSessionParams(params)
	ls.mu.Lock()
	ls.createParams = clean
	if cwd := paramsCwd(params); cwd != "" {
		ls.record.Cwd = cwd
	}
	ls.mu.Unlock()
}

// ensureWorker returns a live worker for the session's account and makes sure
// the upstream worker has the session loaded (reattaching after worker death
// or idle retirement). It suppresses upstream replay notifications because
// the proxy keeps its own canonical transcript.
func (ls *liveSession) ensureWorker(ctx context.Context) (*worker, config.AccountConfig, error) {
	ls.ensureMu.Lock()
	defer ls.ensureMu.Unlock()

	ls.mu.Lock()
	owner := ls.owner
	rec := ls.record
	ls.mu.Unlock()
	if owner == nil {
		return nil, config.AccountConfig{}, errors.New("session is not attached to a connection")
	}
	cfg := ls.srv.currentConfig()
	account := cfg.AccountByID(rec.AccountID)
	if account == nil {
		return nil, config.AccountConfig{}, fmt.Errorf("account for session %s is no longer configured", ls.publicID)
	}
	w, err := owner.getWorker(ctx, *account)
	if err != nil {
		return nil, *account, err
	}
	if w.sessionFor(rec.UpstreamID) == ls {
		ls.touch()
		return w, *account, nil
	}
	release := owner.suppressUpdates(w, rec.UpstreamID)
	defer release()
	resp, err := w.call(ctx, "session/load", ls.attachParams(rec.UpstreamID))
	if err != nil {
		return nil, *account, err
	}
	if ue := errorFromResponse(resp); ue != nil {
		return nil, *account, ue
	}
	w.addSession(rec.UpstreamID, ls)
	ls.touch()
	return w, *account, nil
}

func (c *conn) writeRaw(raw []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errors.New("connection closed")
	}
	return acp.WriteLine(c.rwc, raw)
}

// --- session lifecycle handlers ---

func (c *conn) handleSessionNew(msg *acp.Message) {
	cfg := c.srv.currentConfig()
	createParams := sanitizeSessionParams(msg.Params)
	cwd := paramsCwd(msg.Params)

	type candidate struct {
		account config.AccountConfig
		upstream string
		w        *worker
		result   json.RawMessage
	}
	var chosen *candidate
	var lastErr error

	if c.pin != "" {
		account := cfg.AccountByName(c.pin)
		if account == nil {
			c.sendError(msg.ID, acp.CodeServerError, fmt.Sprintf("account %q is not configured", c.pin))
			return
		}
		w, err := c.getWorker(c.ctx, *account)
		var resp *acp.Message
		if err == nil {
			resp, err = w.call(c.ctx, "session/new", msg.Params)
			if err == nil {
				err = errorFromResponse(resp)
			}
			if err == nil && acp.ResultSessionID(resp.Result) == "" {
				err = errors.New("upstream session/new response did not include a sessionId")
			}
		}
		if err != nil {
			c.classifyAndMark(*account, err)
			lastErr = err
		} else {
			chosen = &candidate{account: *account, upstream: acp.ResultSessionID(resp.Result), w: w, result: resp.Result}
		}
	} else {
		tried := map[string]bool{}
		for {
			if c.ctx.Err() != nil {
				return
			}
			account, ok := c.srv.sched.Pick(tried)
			if !ok {
				break
			}
			tried[account.ID] = true
			w, err := c.getWorker(c.ctx, account)
			if err != nil {
				lastErr = err
				if c.ctx.Err() != nil {
					return
				}
				kind := failure.ClassifyError(err)
				if kind == failure.Quota {
					c.srv.sched.MarkFailure(account.ID, "quota", err, c.quotaCooldown())
				} else if kind == failure.Auth {
					c.srv.sched.MarkFailure(account.ID, "auth", err, c.authCooldown())
				} else {
					c.srv.sched.MarkFailure(account.ID, "worker-start", err, 30*time.Second)
				}
				continue
			}
			resp, callErr := w.call(c.ctx, "session/new", msg.Params)
			if callErr != nil {
				lastErr = callErr
				if c.ctx.Err() != nil {
					return
				}
				c.srv.sched.MarkFailure(account.ID, "session-new", callErr, 30*time.Second)
				continue
			}
			if ue := errorFromResponse(resp); ue != nil {
				lastErr = ue
				kind := failure.ClassifyError(ue)
				if kind == failure.Quota {
					c.srv.sched.MarkFailure(account.ID, "quota", ue, c.quotaCooldown())
				} else if kind == failure.Auth {
					c.srv.sched.MarkFailure(account.ID, "auth", ue, c.authCooldown())
				} else {
					c.srv.sched.MarkFailure(account.ID, "session-new", ue, 30*time.Second)
				}
				continue
			}
			upstream := acp.ResultSessionID(resp.Result)
			if upstream == "" {
				lastErr = errors.New("upstream session/new response did not include a sessionId")
				c.srv.sched.MarkFailure(account.ID, "session-new", lastErr, 30*time.Second)
				continue
			}
			chosen = &candidate{account: account, upstream: upstream, w: w, result: resp.Result}
			break
		}
	}

	if chosen == nil {
		if lastErr == nil {
			lastErr = errors.New("no eligible accounts are available for a new session")
		}
		c.sendErrorFor(msg.ID, lastErr)
		return
	}

		publicID := config.NewSessionID()
	out, _, err := acp.ReplaceResultSessionID(chosen.result, publicID)
	if err != nil {
		c.bestEffortCloseSession(chosen.w, chosen.upstream)
		c.sendError(msg.ID, acp.CodeServerError, err.Error())
		return
	}

	rec := &state.SessionRecord{
		ID:          publicID,
		AccountID:   chosen.account.ID,
		UpstreamID:  chosen.upstream,
		Generation:  1,
		Cwd:         cwd,
		HasPrompted: false,
	}
	ls := newLiveSession(c.srv, rec, createParams, c)
	if err := c.srv.store.SaveSession(&ls.record); err != nil {
		c.srv.logf("save new session %s: %v", publicID, err)
	}
	chosen.w.addSession(chosen.upstream, ls)
	c.srv.registerSession(ls)

	_ = c.writeMessage(acp.ForwardResponse(msg.ID, out, nil))
}

func (c *conn) handleSessionLoad(msg *acp.Message) {
	publicID, ok := acp.SessionID(msg.Params)
	if !ok {
		c.sendError(msg.ID, acp.CodeInvalidParams, "session/load requires params.sessionId")
		return
	}
	ls := c.srv.lookupSession(publicID)
	if ls == nil {
		rec, err := c.srv.store.GetSession(publicID)
		if err != nil {
			c.sendError(msg.ID, acp.CodeServerError, "load session: "+err.Error())
			return
		}
		if rec == nil {
			c.sendError(msg.ID, acp.CodeSessionUnknown, "session not found: "+publicID)
			return
		}
		ls = c.srv.getOrCreateLiveSession(publicID, rec)
	}
	hadOwner := ls.ownerConn() == c
	if err := ls.attachForLoad(c); err != nil {
		c.sendError(msg.ID, acp.CodeServerError, err.Error())
		return
	}
	rollbackOwner := func() {
		if !hadOwner {
			ls.detach(c)
		}
	}
	rec := ls.recordCopy()
	cfg := c.srv.currentConfig()
	account := cfg.AccountByID(rec.AccountID)
	if account == nil {
		rollbackOwner()
		c.sendError(msg.ID, acp.CodeServerError, "account for session is no longer configured")
		return
	}

	w, err := c.getWorker(c.ctx, *account)
	if err != nil {
		rollbackOwner()
		c.classifyAndMark(*account, err)
		c.sendErrorFor(msg.ID, err)
		return
	}
	upstreamParams, err := acp.WithSessionID(msg.Params, rec.UpstreamID)
	if err != nil {
		rollbackOwner()
		c.sendError(msg.ID, acp.CodeInvalidParams, err.Error())
		return
	}
	release := c.suppressUpdates(w, rec.UpstreamID)
	resp, err := w.call(c.ctx, msg.Method, upstreamParams)
	if err != nil {
		release()
		rollbackOwner()
		c.sendErrorFor(msg.ID, err)
		return
	}
	if ue := errorFromResponse(resp); ue != nil {
		release()
		rollbackOwner()
		c.classifyAndMark(*account, ue)
		c.sendErrorFor(msg.ID, ue)
		return
	}
	ls.setCreateParamsFromLoad(msg.Params)
	w.addSession(rec.UpstreamID, ls)
	ls.mu.Lock()
	ls.lastActivity = time.Now()
	ls.saveLocked()
	ls.mu.Unlock()

	// Canonical transcript replay: upstream replay was suppressed so the
	// client sees the complete conversation exactly once, including history
	// from before any migration.
	if cfg.Daemon.TranscriptsEnabled() {
		ls.replayTranscript(c)
	}
	release()

	result := resp.Result
	if len(result) == 0 {
		result = json.RawMessage(`{}`)
	}
	var resultObj map[string]json.RawMessage
	if json.Unmarshal(result, &resultObj) == nil && resultObj != nil {
		if rawSID, ok := resultObj["sessionId"]; ok {
			var sid string
			if json.Unmarshal(rawSID, &sid) == nil && sid != "" {
				resultObj["sessionId"] = mustMarshal(publicID)
				result, _ = json.Marshal(resultObj)
			}
		}
	}
	_ = c.writeMessage(acp.ForwardResponse(msg.ID, result, nil))
}

func (c *conn) handleSessionClose(msg *acp.Message) {
	publicID, ok := acp.SessionID(msg.Params)
	if !ok {
		c.sendError(msg.ID, acp.CodeInvalidParams, "session/close requires params.sessionId")
		return
	}
	ls := c.srv.lookupSession(publicID)
	if ls == nil {
		c.sendError(msg.ID, acp.CodeSessionUnknown, "session not found: "+publicID)
		return
	}
	if err := ls.claimOwner(c); err != nil {
		c.sendError(msg.ID, acp.CodeServerError, err.Error())
		return
	}
	w, account, err := ls.ensureWorker(c.ctx)
	if err != nil {
		c.classifyAndMark(account, err)
		c.sendErrorFor(msg.ID, err)
		return
	}
	rec := ls.recordCopy()
	params, err := acp.WithSessionID(msg.Params, rec.UpstreamID)
	if err != nil {
		c.sendError(msg.ID, acp.CodeInvalidParams, err.Error())
		return
	}
	resp, err := w.call(c.ctx, "session/close", params)
	if err != nil {
		c.sendErrorFor(msg.ID, err)
		return
	}
	if ue := errorFromResponse(resp); ue != nil {
		c.classifyAndMark(account, ue)
		c.sendErrorFor(msg.ID, ue)
		return
	}
	w.removeSession(rec.UpstreamID)
	ls.touch()
	_ = c.writeMessage(acp.ForwardResponse(msg.ID, resp.Result, nil))
}

func (c *conn) handleSessionDelete(msg *acp.Message) {
	publicID, ok := acp.SessionID(msg.Params)
	if !ok {
		c.sendError(msg.ID, acp.CodeInvalidParams, "session/delete requires params.sessionId")
		return
	}
	ls := c.srv.lookupSession(publicID)
	if ls == nil {
		rec, err := c.srv.store.GetSession(publicID)
		if err != nil {
			c.sendError(msg.ID, acp.CodeServerError, err.Error())
			return
		}
		if rec == nil {
			c.sendError(msg.ID, acp.CodeSessionUnknown, "session not found: "+publicID)
			return
		}
		_ = c.srv.store.DeleteSession(publicID)
		c.srv.removeSessionFiles(publicID)
		_ = c.writeMessage(acp.ForwardResponse(msg.ID, json.RawMessage(`{}`), nil))
		return
	}
	if err := ls.attachForLoad(c); err != nil {
		c.sendError(msg.ID, acp.CodeServerError, err.Error())
		return
	}
	rec := ls.recordCopy()
	w, account, ensureErr := ls.ensureWorker(c.ctx)
	var deleteResult json.RawMessage = json.RawMessage(`{}`)
	if ensureErr == nil {
		params, err := acp.WithSessionID(msg.Params, rec.UpstreamID)
		if err == nil {
			resp, callErr := w.call(c.ctx, "session/delete", params)
			if callErr != nil {
				if !isMethodNotFound(callErr) {
					c.sendErrorFor(msg.ID, callErr)
					return
				}
			} else if ue := errorFromResponse(resp); ue != nil {
				if !isMethodNotFound(ue) {
					c.classifyAndMark(account, ue)
					c.sendErrorFor(msg.ID, ue)
					return
				}
			} else if len(resp.Result) > 0 {
				deleteResult = resp.Result
			}
		}
		if w != nil {
			w.removeSession(rec.UpstreamID)
		}
	} else if c.srv.currentConfig().AccountByID(account.ID) != nil {
		// A worker that cannot be attached cannot reach the backing session;
		// still allow explicit local deletion.
		c.classifyAndMark(account, ensureErr)
	}
	c.srv.deleteLiveSession(ls)
	_ = c.writeMessage(acp.ForwardResponse(msg.ID, deleteResult, nil))
}

func (c *conn) handleSessionList(msg *acp.Message) {
	c.workersMu.Lock()
	workers := make([]*worker, 0, len(c.workers))
	for _, w := range c.workers {
		if w != nil && !w.isDead() {
			workers = append(workers, w)
		}
	}
	c.workersMu.Unlock()

	listParams := msg.Params
	if len(listParams) == 0 {
		listParams = json.RawMessage(`{}`)
	}
	all := []json.RawMessage{}
	var lastErr error
	anyOK := false
	for _, w := range workers {
		ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
		resp, err := w.call(ctx, "session/list", listParams)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		if ue := errorFromResponse(resp); ue != nil {
			lastErr = ue
			continue
		}
		anyOK = true
		var obj struct {
			Sessions []map[string]json.RawMessage `json:"sessions"`
		}
		if err := json.Unmarshal(resp.Result, &obj); err != nil {
			continue
		}
		for _, item := range obj.Sessions {
			rawSID, ok := item["sessionId"]
			if !ok {
				continue
			}
			var upstreamID string
			if json.Unmarshal(rawSID, &upstreamID) != nil || upstreamID == "" {
				continue
			}
			ls := w.sessionFor(upstreamID)
			if ls == nil {
				ls = c.srv.adoptUpstreamSession(w, item, upstreamID)
			}
			if ls == nil {
				continue
			}
			item["sessionId"] = mustMarshal(ls.publicID)
			b, err := json.Marshal(item)
			if err == nil {
				all = append(all, b)
			}
		}
	}
	if !anyOK && lastErr != nil && len(workers) > 0 {
		c.sendErrorFor(msg.ID, lastErr)
		return
	}
	result, _ := json.Marshal(map[string]any{"sessions": all})
	_ = c.writeMessage(acp.ForwardResponse(msg.ID, result, nil))
}
