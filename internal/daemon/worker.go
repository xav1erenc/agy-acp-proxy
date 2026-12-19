package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
	"github.com/xav1erenc/agy-acp-proxy/internal/accountenv"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/sysutil"
)

// upstreamError preserves an upstream JSON-RPC error object for forwarding.
type upstreamError struct {
	Raw json.RawMessage
	Err *acp.RPCError
}

func (e *upstreamError) Error() string {
	if e == nil || e.Err == nil {
		return "upstream error"
	}
	return e.Err.Error()
}

// RawRPCError exposes the raw error object for failure classification.
func (e *upstreamError) RawRPCError() json.RawMessage {
	if e == nil {
		return nil
	}
	return e.Raw
}

// errorFromResponse returns an *upstreamError when the response is an error.
func errorFromResponse(msg *acp.Message) error {
	if msg == nil {
		return nil
	}
	pe := acp.ParseRPCError(msg.Error)
	if pe == nil {
		return nil
	}
	return &upstreamError{Raw: append(json.RawMessage(nil), msg.Error...), Err: pe}
}

func isMethodNotFound(err error) bool {
	var ue *upstreamError
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Code == acp.CodeMethodNotFound
	}
	return false
}

type stderrRing struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newStderrRing(max int) *stderrRing {
	if max <= 0 {
		max = 4096
	}
	return &stderrRing{max: max}
}

func (r *stderrRing) Add(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-r.max:]...)
	}
}

func (r *stderrRing) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(string(r.buf))
}

// worker is one lazy `agy acp` process belonging to a connection and account.
type worker struct {
	id      string
	conn    *conn
	account config.AccountConfig
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	reader  *acp.Reader
	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[string]chan *acp.Message
	nextID    uint64

	sessionsMu sync.Mutex
	sessions   map[string]*liveSession

	waited  chan struct{}
	waitMu  sync.Mutex
	waitErr error

	deadOnce sync.Once
	dead     chan struct{}
	deadMu   sync.Mutex
	deadErr  error

	initResult json.RawMessage

	activeCalls   atomic.Int32
	lastUsedNanos atomic.Int64
	retiring      atomic.Bool

	stderr *stderrRing
}

func newWorker(c *conn, account config.AccountConfig) *worker {
	w := &worker{
		id:       "wrk_" + config.NewID()[:12],
		conn:     c,
		account:  account,
		pending:  map[string]chan *acp.Message{},
		sessions: map[string]*liveSession{},
		dead:     make(chan struct{}),
		waited:   make(chan struct{}),
		stderr:   newStderrRing(4096),
	}
	w.touch()
	return w
}

func (w *worker) touch() { w.lastUsedNanos.Store(time.Now().UnixNano()) }

func (w *worker) lastUsed() time.Time {
	return time.Unix(0, w.lastUsedNanos.Load())
}

func (w *worker) start(ctx context.Context) error {
	cfg := w.conn.srv.currentConfig()
	bin := strings.TrimSpace(cfg.Daemon.AgyBinary)
	if bin == "" {
		bin = config.DefaultAgyBinary
	}
	if err := accountenv.PrepareHome(w.account.Home); err != nil {
		return err
	}
	cmd := exec.Command(bin, "acp")
	cmd.Env = accountenv.OverlayEnv(os.Environ(), w.account.Home)
	dir := w.conn.cwd
	if dir == "" {
		dir = w.account.Home
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		dir = w.account.Home
	}
	cmd.Dir = dir
	sysutil.SetProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("create worker stdin: %w", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		stdin.Close()
		return fmt.Errorf("create worker stdout: %w", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		stdin.Close()
		outR.Close()
		outW.Close()
		return fmt.Errorf("create worker stderr: %w", err)
	}
	cmd.Stdout = outW
	cmd.Stderr = errW
	if err := cmd.Start(); err != nil {
		stdin.Close()
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return fmt.Errorf("start %s acp for account %s: %w", bin, w.account.Name, err)
	}
	outW.Close()
	errW.Close()
	w.cmd = cmd
	w.stdin = stdin
	w.reader = acp.NewReader(outR, cfg.Daemon.MaxMessageBytes)

	go w.stdoutLoop(outR)
	go w.stderrLoop(errR)
	go w.waitLoop()

	timeout := cfg.Daemon.StartupTimeout.Std()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	initCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	initParams := w.conn.getInitParams()
	if len(initParams) == 0 {
		initParams = json.RawMessage(`{}`)
	}
	resp, err := w.call(initCtx, "initialize", initParams)
	if err != nil {
		w.retire(500 * time.Millisecond)
		return err
	}
	if ue := errorFromResponse(resp); ue != nil {
		w.retire(500 * time.Millisecond)
		return ue
	}
	w.initResult = append(json.RawMessage(nil), resp.Result...)
	return nil
}

func (w *worker) stdoutLoop(outR *os.File) {
	defer outR.Close()
	for {
		line, err := w.reader.Read()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				w.conn.srv.logf("worker %s (%s): read error: %v", w.id, w.account.Name, err)
			}
			w.markDead(err)
			return
		}
		msg, err := acp.ParseMessage(line)
		if err != nil {
			w.conn.srv.logf("worker %s (%s): invalid message: %v", w.id, w.account.Name, err)
			continue
		}
		if msg.IsResponse() {
			key := acp.IDKey(msg.ID)
			w.pendingMu.Lock()
			ch := w.pending[key]
			delete(w.pending, key)
			w.pendingMu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}
		if msg.IsRequest() {
			w.conn.handleWorkerRequest(w, msg)
			continue
		}
		if msg.IsNotification() {
			w.conn.handleWorkerNotification(w, msg)
			continue
		}
	}
}

func (w *worker) stderrLoop(errR *os.File) {
	defer errR.Close()
	rd := bufio.NewReaderSize(errR, 16*1024)
	for {
		line, err := rd.ReadString('\n')
		if len(line) > 0 {
			w.stderr.Add([]byte(line))
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				w.conn.srv.logf("[%s stderr] %s", w.account.Name, trimmed)
			}
		}
		if err != nil {
			return
		}
	}
}

func (w *worker) waitLoop() {
	var err error
	if w.cmd != nil {
		err = w.cmd.Wait()
	} else {
		err = errors.New("worker was not started")
	}
	w.waitMu.Lock()
	w.waitErr = err
	w.waitMu.Unlock()
	close(w.waited)
	w.markDead(err)
}

func (w *worker) markDead(err error) {
	w.deadOnce.Do(func() {
		w.deadMu.Lock()
		if err == nil || errors.Is(err, io.EOF) {
			w.waitMu.Lock()
			we := w.waitErr
			w.waitMu.Unlock()
			if we != nil {
				err = we
			} else if err == nil {
				err = errors.New("worker output closed")
			} else {
				err = errors.New("worker exited")
			}
		}
		msg := fmt.Sprintf("worker for account %s exited: %v", w.account.Name, err)
		if tail := w.stderr.String(); tail != "" && !w.retiring.Load() {
			msg += " (stderr: " + tailTail(tail, 600) + ")"
		}
		w.deadErr = errors.New(msg)
		w.deadMu.Unlock()
		close(w.dead)
		w.conn.onWorkerDead(w)
	})
}

func tailTail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return "..." + s[len(s)-max:]
}

func (w *worker) isDead() bool {
	select {
	case <-w.dead:
		return true
	default:
		return false
	}
}

func (w *worker) exitError() error {
	w.deadMu.Lock()
	defer w.deadMu.Unlock()
	if w.deadErr != nil {
		return w.deadErr
	}
	return errors.New("worker exited")
}

func (w *worker) writeMessage(m *acp.Message) error {
	raw, err := m.Bytes()
	if err != nil {
		return err
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.stdin == nil {
		return errors.New("worker stdin unavailable")
	}
	return acp.WriteLine(w.stdin, raw)
}

// call performs an internal request to the worker and awaits its response or
// context cancellation. It never applies a default prompt timeout.
func (w *worker) call(ctx context.Context, method string, params json.RawMessage) (*acp.Message, error) {
	if w.isDead() {
		return nil, w.exitError()
	}
	w.activeCalls.Add(1)
	defer w.activeCalls.Add(-1)
	w.touch()

	id := atomic.AddUint64(&w.nextID, 1)
	key := strconv.FormatUint(id, 10)
	ch := make(chan *acp.Message, 1)
	w.pendingMu.Lock()
	w.pending[key] = ch
	w.pendingMu.Unlock()

	req := acp.NewRequest(id, method, params)
	if err := w.writeMessage(req); err != nil {
		w.removePending(key)
		return nil, err
	}
	select {
	case <-ctx.Done():
		w.removePending(key)
		return nil, ctx.Err()
	case <-w.dead:
		w.removePending(key)
		return nil, w.exitError()
	case msg := <-ch:
		return msg, nil
	}
}

func (w *worker) removePending(key string) {
	w.pendingMu.Lock()
	delete(w.pending, key)
	w.pendingMu.Unlock()
}

func (w *worker) respond(id json.RawMessage, result, rawErr json.RawMessage) {
	out := acp.ForwardResponse(id, result, rawErr)
	if err := w.writeMessage(out); err != nil {
		w.touch()
	}
}

func (w *worker) retire(grace time.Duration) {
	if w == nil || w.cmd == nil {
		return
	}
	if w.retiring.Swap(true) {
		return
	}
	if w.isDead() {
		return
	}
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	sysutil.Terminate(w.cmd, w.waited, grace)
	select {
	case <-w.waited:
	case <-time.After(grace + 500*time.Millisecond):
		sysutil.KillGroup(w.cmd)
	}
	w.markDead(errors.New("worker retired"))
}

func (w *worker) addSession(upstreamID string, ls *liveSession) {
	w.sessionsMu.Lock()
	w.sessions[upstreamID] = ls
	w.sessionsMu.Unlock()
}

func (w *worker) removeSession(upstreamID string) {
	w.sessionsMu.Lock()
	delete(w.sessions, upstreamID)
	w.sessionsMu.Unlock()
}

func (w *worker) sessionFor(upstreamID string) *liveSession {
	w.sessionsMu.Lock()
	ls := w.sessions[upstreamID]
	w.sessionsMu.Unlock()
	return ls
}

// workersForAccount returns a snapshot of live workers attached to an account.
func (c *conn) workersSnapshot() []*worker {
	c.workersMu.Lock()
	defer c.workersMu.Unlock()
	out := make([]*worker, 0, len(c.workers))
	for _, w := range c.workers {
		if w != nil && !w.isDead() {
			out = append(out, w)
		}
	}
	return out
}
