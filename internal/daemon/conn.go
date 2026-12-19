package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/failure"
)

type reversePending struct {
	worker     *worker
	originalID json.RawMessage
}

type workerStart struct {
	done chan struct{}
	w    *worker
	err  error
}

type conn struct {
	id     string
	srv    *Server
	rwc    net.Conn
	reader *acp.Reader

	writeMu sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	closed  atomic.Bool

	pin string
	cwd string

	initMu      sync.Mutex
	initParams  json.RawMessage
	initialized bool

	workersMu sync.Mutex
	workers   map[string]*worker
	starts    map[string]*workerStart

	revMu          sync.Mutex
	reversePending map[string]*reversePending
	revSeq         atomic.Uint64

	suppressMu sync.Mutex
	suppress   map[string]int

	connectedAt time.Time
}

func newConn(s *Server, rwc net.Conn, reader *acp.Reader, pin, cwd string) *conn {
	ctx, cancel := context.WithCancel(context.Background())
	return &conn{
		id:             "conn_" + config.NewID()[:12],
		srv:            s,
		rwc:            rwc,
		reader:         reader,
		ctx:            ctx,
		cancel:         cancel,
		pin:            pin,
		cwd:            cwd,
		workers:        map[string]*worker{},
		starts:         map[string]*workerStart{},
		reversePending: map[string]*reversePending{},
		suppress:       map[string]int{},
		connectedAt:    time.Now(),
	}
}

func (c *conn) writeMessage(m *acp.Message) error {
	raw, err := m.Bytes()
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return errors.New("connection closed")
	}
	return acp.WriteLine(c.rwc, raw)
}

func (c *conn) sendError(id json.RawMessage, code int, message string) {
	_ = c.writeMessage(acp.NewErrorResponse(id, code, message, nil))
}

func (c *conn) sendErrorFor(id json.RawMessage, err error) {
	if err == nil {
		err = errors.New("unknown error")
	}
	var ue *upstreamError
	if errors.As(err, &ue) && len(ue.Raw) > 0 {
		_ = c.writeMessage(acp.NewErrorRaw(id, ue.Raw))
		return
	}
	_ = c.writeMessage(acp.NewErrorResponse(id, acp.CodeServerError, err.Error(), nil))
}

func (c *conn) serve() {
	defer c.cleanup()
	for {
		line, err := c.reader.Read()
		if err != nil {
			return
		}
		msg, err := acp.ParseMessage(line)
		if err != nil {
			_ = c.writeMessage(acp.NewErrorResponse(nil, acp.CodeParseError, "invalid JSON-RPC message: "+err.Error(), nil))
			continue
		}
		switch {
		case msg.IsResponse():
			c.handleClientResponse(msg)
		case msg.IsRequest():
			c.wg.Add(1)
			go func(m *acp.Message) {
				defer c.wg.Done()
				c.handleRequest(m)
			}(msg)
		case msg.IsNotification():
			c.handleClientNotification(msg)
		}
	}
}

func (c *conn) retireWorkers(grace time.Duration) {
	ws := c.workersSnapshot()
	c.workersMu.Lock()
	c.workers = map[string]*worker{}
	c.workersMu.Unlock()
	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			w.retire(grace)
		}(w)
	}
	wg.Wait()
}

func (c *conn) cleanup() {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}
	c.cancel()
	_ = c.rwc.Close()
	c.srv.unregisterConn(c)

	// Detach any sessions owned by this connection.
	for _, ls := range c.srv.sessionsForConn(c) {
		ls.detach(c)
	}

	grace := c.srv.currentConfig().Daemon.ShutdownGrace.Std()
	if grace <= 0 {
		grace = 3 * time.Second
	}

	// Retire this connection's workers in parallel.
	c.retireWorkers(grace)

	// Let request goroutines observe cancellation before the connection is
	// fully finished. Any worker spawned in a race with cancellation is
	// caught by the second sweep.
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace + 2*time.Second):
	}
	c.retireWorkers(grace)

	c.revMu.Lock()
	c.reversePending = map[string]*reversePending{}
	c.revMu.Unlock()
}

func (c *conn) handleClientResponse(msg *acp.Message) {
	key := acp.IDKey(msg.ID)
	c.revMu.Lock()
	rp := c.reversePending[key]
	if rp != nil {
		delete(c.reversePending, key)
	}
	c.revMu.Unlock()
	if rp == nil || rp.worker == nil || rp.worker.isDead() {
		return
	}
	rp.worker.respond(rp.originalID, msg.Result, msg.Error)
}

func (c *conn) getInitParams() json.RawMessage {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	if len(c.initParams) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), c.initParams...)
}

func (c *conn) setInitParams(raw json.RawMessage) {
	c.initMu.Lock()
	c.initParams = append(json.RawMessage(nil), raw...)
	c.initMu.Unlock()
}

func (c *conn) isInitialized() bool {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	return c.initialized
}

func (c *conn) markInitialized() {
	c.initMu.Lock()
	c.initialized = true
	c.initMu.Unlock()
}

func (c *conn) clearInitParams() {
	c.initMu.Lock()
	c.initParams = nil
	c.initMu.Unlock()
}

func (c *conn) handleRequest(msg *acp.Message) {
	if msg.Method == "initialize" {
		c.handleInitialize(msg)
		return
	}
	if !c.isInitialized() {
		c.sendError(msg.ID, acp.CodeServerError, "agent is not initialized")
		return
	}
	switch msg.Method {
	case "session/new":
		c.handleSessionNew(msg)
	case "session/prompt":
		c.handlePrompt(msg)
	case "session/load", "session/resume":
		c.handleSessionLoad(msg)
	case "session/list":
		c.handleSessionList(msg)
	case "session/delete":
		c.handleSessionDelete(msg)
	case "session/close":
		c.handleSessionClose(msg)
	case "authenticate", "logout":
		c.sendError(msg.ID, acp.CodeMethodNotFound, "authentication is managed by the agy-acp-proxy account commands, not through ACP")
	default:
		if sid, ok := acp.SessionID(msg.Params); ok {
			c.handleSessionRequest(msg, sid)
			return
		}
		c.sendError(msg.ID, acp.CodeMethodNotFound, "method not supported by proxy: "+msg.Method)
	}
}

func (c *conn) handleInitialize(msg *acp.Message) {
	c.initMu.Lock()
	if c.initialized || len(c.initParams) > 0 {
		c.initMu.Unlock()
		c.sendError(msg.ID, acp.CodeInvalidRequest, "agent already initialized")
		return
	}
	c.initParams = append(json.RawMessage(nil), msg.Params...)
	c.initMu.Unlock()

	account, err := c.pickInitAccount()
	if err != nil {
		c.clearInitParams()
		c.sendErrorFor(msg.ID, err)
		return
	}
	w, err := c.getWorker(c.ctx, account)
	if err != nil {
		c.clearInitParams()
		if failure.ClassifyError(err) == failure.Quota {
			c.srv.sched.MarkFailure(account.ID, "quota", err, c.quotaCooldown())
		} else if failure.ClassifyError(err) == failure.Auth {
			c.srv.sched.MarkFailure(account.ID, "auth", err, c.authCooldown())
		}
		c.sendErrorFor(msg.ID, err)
		return
	}
	c.markInitialized()
	result := w.initResult
	if len(result) == 0 {
		result = json.RawMessage(`{}`)
	}
	_ = c.writeMessage(acp.ForwardResponse(msg.ID, result, nil))
}

func (c *conn) pickInitAccount() (config.AccountConfig, error) {
	cfg := c.srv.currentConfig()
	if c.pin != "" {
		a := cfg.AccountByName(c.pin)
		if a == nil {
			return config.AccountConfig{}, fmt.Errorf("account %q is not configured", c.pin)
		}
		return *a, nil
	}
	a, ok := c.srv.sched.AnyAccount()
	if !ok {
		return config.AccountConfig{}, errors.New("no enabled accounts are configured; add one with `agy-acp-proxy account add NAME`")
	}
	return a, nil
}

func (c *conn) quotaCooldown() time.Duration {
	d := c.srv.currentConfig().Migration.QuotaCooldown.Std()
	if d <= 0 {
		d = 5 * time.Minute
	}
	return d
}

func (c *conn) authCooldown() time.Duration { return 10 * time.Minute }

func (c *conn) getWorker(ctx context.Context, account config.AccountConfig) (*worker, error) {
	if c.closed.Load() {
		return nil, errors.New("connection closed")
	}
	c.workersMu.Lock()
	if w := c.workers[account.ID]; w != nil && !w.isDead() {
		c.workersMu.Unlock()
		w.touch()
		return w, nil
	}
	if st := c.starts[account.ID]; st != nil {
		done := st.done
		c.workersMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.ctx.Done():
			return nil, errors.New("connection closed")
		}
		if st.err != nil {
			return nil, st.err
		}
		if st.w == nil || st.w.isDead() {
			return nil, errors.New("worker exited during startup")
		}
		return st.w, nil
	}
	st := &workerStart{done: make(chan struct{})}
	c.starts[account.ID] = st
	c.workersMu.Unlock()

	w, err := c.spawnWorker(ctx, account)
	if err == nil && c.closed.Load() {
		grace := c.srv.currentConfig().Daemon.ShutdownGrace.Std()
		if grace <= 0 {
			grace = 3 * time.Second
		}
		w.retire(grace)
		w, err = nil, errors.New("connection closed")
	}

	c.workersMu.Lock()
	delete(c.starts, account.ID)
	st.w, st.err = w, err
	if err == nil {
		c.workers[account.ID] = w
	}
	close(st.done)
	c.workersMu.Unlock()
	return w, err
}

func (c *conn) spawnWorker(ctx context.Context, account config.AccountConfig) (*worker, error) {
	if len(c.getInitParams()) == 0 {
		return nil, errors.New("connection has not been initialized")
	}
	cfg := c.srv.currentConfig()
	if max := cfg.Daemon.MaxWorkers; max > 0 {
		if !c.srv.evictOneIdleWorker(max) {
			return nil, fmt.Errorf("max_workers limit (%d) reached and no idle worker can be evicted", max)
		}
	}
	w := newWorker(c, account)
	if err := w.start(ctx); err != nil {
		return nil, err
	}
	if c.closed.Load() {
		grace := cfg.Daemon.ShutdownGrace.Std()
		if grace <= 0 {
			grace = 3 * time.Second
		}
		w.retire(grace)
		return nil, errors.New("connection closed")
	}
	w.touch()
	return w, nil
}

// onWorkerDead removes a dead worker from the connection and clears reverse
// calls that can no longer be answered.
func (c *conn) onWorkerDead(w *worker) {
	c.workersMu.Lock()
	if c.workers[w.account.ID] == w {
		delete(c.workers, w.account.ID)
	}
	c.workersMu.Unlock()

	c.revMu.Lock()
	for k, rp := range c.reversePending {
		if rp.worker == w {
			delete(c.reversePending, k)
		}
	}
	c.revMu.Unlock()

	if !w.retiring.Load() && !c.closed.Load() {
		c.srv.sched.MarkFailure(w.account.ID, "worker-exited", w.exitError(), 5*time.Second)
	}
}

func (c *conn) nextReverseID() string {
	n := c.revSeq.Add(1)
	return fmt.Sprintf("proxy-rev-%d", n)
}

func (c *conn) handleWorkerRequest(w *worker, msg *acp.Message) {
	w.touch()
	cid := c.nextReverseID()
	out := msg
	if sid, ok := acp.SessionID(msg.Params); ok {
		if ls := w.sessionFor(sid); ls != nil {
			if rewritten, err := out.ForwardWithSessionID(ls.publicID); err == nil {
				out = rewritten
			}
		}
	}
	out = out.ForwardWithID(cid)
	key := strconv.Quote(cid)
	c.revMu.Lock()
	c.reversePending[key] = &reversePending{worker: w, originalID: append(json.RawMessage(nil), msg.ID...)}
	c.revMu.Unlock()
	if err := c.writeMessage(out); err != nil {
		c.revMu.Lock()
		delete(c.reversePending, key)
		c.revMu.Unlock()
	}
}

func (c *conn) suppressUpdates(w *worker, upstreamID string) func() {
	key := w.id + "|" + upstreamID
	c.suppressMu.Lock()
	c.suppress[key]++
	c.suppressMu.Unlock()
	return func() {
		c.suppressMu.Lock()
		if c.suppress[key] <= 1 {
			delete(c.suppress, key)
		} else {
			c.suppress[key]--
		}
		c.suppressMu.Unlock()
	}
}

func (c *conn) isSuppressed(w *worker, upstreamID string) bool {
	key := w.id + "|" + upstreamID
	c.suppressMu.Lock()
	defer c.suppressMu.Unlock()
	return c.suppress[key] > 0
}

func (c *conn) handleWorkerNotification(w *worker, msg *acp.Message) {
	w.touch()
	if msg.Method == "session/update" {
		sid, ok := acp.SessionID(msg.Params)
		if !ok {
			return
		}
		ls := w.sessionFor(sid)
		if ls == nil {
			return
		}
		if c.isSuppressed(w, sid) {
			return
		}
		// The proxy owns canonical user messages (synthesized once per real
		// client prompt), so upstream user_message_chunk updates are dropped
		// instead of being forwarded or stored twice. This also prevents an
		// internal migration handoff prompt from leaking to the client.
		var kind struct {
			Update struct {
				SessionUpdate string `json:"sessionUpdate"`
			} `json:"update"`
		}
		if json.Unmarshal(msg.Params, &kind) == nil && kind.Update.SessionUpdate == "user_message_chunk" {
			return
		}
		out, err := msg.ForwardWithSessionID(ls.publicID)
		if err != nil {
			c.srv.logf("rewrite session/update for %s: %v", ls.publicID, err)
			return
		}
		raw, err := out.Bytes()
		if err == nil {
			ls.observeUpdate(msg.Params, raw)
		}
		if err := c.writeMessage(out); err != nil {
			return
		}
		return
	}
	_ = c.writeMessage(msg)
}

func (c *conn) handleClientNotification(msg *acp.Message) {
	if msg.Method == "session/cancel" {
		sid, ok := acp.SessionID(msg.Params)
		if !ok {
			return
		}
		ls := c.srv.lookupSession(sid)
		if ls == nil || ls.ownerConn() != c {
			return
		}
		w, upstreamID := ls.cancelActivePrompt()
		if w != nil && upstreamID != "" {
			if out, err := msg.ForwardWithSessionID(upstreamID); err == nil {
				raw, err := out.Bytes()
				if err == nil {
					w.writeMu.Lock()
					_ = acp.WriteLine(w.stdin, raw)
					w.writeMu.Unlock()
				}
			}
		}
		return
	}
	// Forward session-scoped notifications to the session's current worker.
	if sid, ok := acp.SessionID(msg.Params); ok {
		ls := c.srv.lookupSession(sid)
		if ls == nil || ls.ownerConn() != c {
			return
		}
		w, upstreamID := ls.currentWorker()
		if w == nil || upstreamID == "" {
			return
		}
		if out, err := msg.ForwardWithSessionID(upstreamID); err == nil {
			raw, err := out.Bytes()
			if err == nil {
				w.writeMu.Lock()
				_ = acp.WriteLine(w.stdin, raw)
				w.writeMu.Unlock()
			}
		}
	}
}

// handleSessionRequest forwards a session-scoped request to the current
// backing worker.
func (c *conn) handleSessionRequest(msg *acp.Message, publicID string) {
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
	upstreamID := ls.currentUpstreamID()
	params, err := acp.WithSessionID(msg.Params, upstreamID)
	if err != nil {
		c.sendError(msg.ID, acp.CodeInvalidParams, err.Error())
		return
	}
	resp, err := w.call(c.ctx, msg.Method, params)
	if err != nil {
		c.sendErrorFor(msg.ID, err)
		return
	}
	if ue := errorFromResponse(resp); ue != nil {
		c.classifyAndMark(account, ue)
		c.sendErrorFor(msg.ID, ue)
		return
	}
	if isConfigOpMethod(msg.Method) {
		if clean, err := acp.WithoutSessionID(msg.Params); err == nil {
			ls.appendConfigOp(msg.Method, clean)
		}
	}
	_ = c.writeMessage(acp.ForwardResponse(msg.ID, resp.Result, nil))
}

func isConfigOpMethod(method string) bool {
	switch method {
	case "session/set_model", "session/set_mode", "session/set_config_option", "session/set_config":
		return true
	}
	return false
}

func (c *conn) classifyAndMark(account config.AccountConfig, err error) {
	if err == nil || account.ID == "" {
		return
	}
	switch failure.ClassifyError(err) {
	case failure.Quota:
		c.srv.sched.MarkFailure(account.ID, "quota", err, c.quotaCooldown())
	case failure.Auth:
		c.srv.sched.MarkFailure(account.ID, "auth", err, c.authCooldown())
	}
}
