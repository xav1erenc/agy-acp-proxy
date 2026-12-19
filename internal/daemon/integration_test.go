//go:build !windows

package daemon_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/daemon"
)

var (
	buildOnce sync.Once
	buildDir  string
	fakeAgy   string
	cliBinary string
	buildErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

func ensureBinaries(t *testing.T) {
	t.Helper()
	buildOnce.Do(func() {
		_, file, _, ok := runtime.Caller(0)
		if !ok {
			buildErr = errors.New("cannot locate test source")
			return
		}
		root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
		buildDir, buildErr = os.MkdirTemp("", "agy-acp-proxy-test-bin-")
		if buildErr != nil {
			return
		}
		goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
		if _, err := os.Stat(goBin); err != nil {
			goBin = "go"
		}
		fakeAgy = filepath.Join(buildDir, "fake-agy")
		cliBinary = filepath.Join(buildDir, "agy-acp-proxy")
		for _, b := range []struct{ out, pkg string }{
			{fakeAgy, "./cmd/fake-agy"},
			{cliBinary, "./cmd/agy-acp-proxy"},
		} {
			cmd := exec.Command(goBin, "build", "-o", b.out, b.pkg)
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("build %s: %v\n%s", b.pkg, err, out)
				return
			}
		}
	})
	if buildErr != nil {
		t.Fatalf("build test binaries: %v", buildErr)
	}
}

type testEnv struct {
	t     *testing.T
	root  string
	paths config.Paths
	cfg   *config.Config
	homes map[string]string

	cancel context.CancelFunc
	done   chan error
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ensureBinaries(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	runDir := filepath.Join(root, "run")
	paths := config.Paths{
		Root:       root,
		ConfigFile: filepath.Join(root, "config.yaml"),
		DataDir:    dataDir,
		StateDB:    filepath.Join(dataDir, "state.db"),
		Socket:     filepath.Join(runDir, "daemon.sock"),
		LockFile:   filepath.Join(runDir, "daemon.lock"),
		PIDFile:    filepath.Join(runDir, "daemon.pid"),
		LogFile:    filepath.Join(dataDir, "daemon.log"),
		Accounts:   filepath.Join(dataDir, "accounts"),
		ColdDir:    filepath.Join(dataDir, "cold"),
	}
	cfg := config.Defaults()
	cfg.Daemon.AgyBinary = fakeAgy
	cfg.Daemon.StartupTimeout = config.Duration(5 * time.Second)
	cfg.Daemon.ShutdownGrace = config.Duration(500 * time.Millisecond)
	cfg.Daemon.IdleWorkerTTL = config.Duration(30 * time.Minute)
	cfg.Daemon.DetachedSessionTTL = config.Duration(time.Hour)
	cfg.Migration.CapsuleBudget = 600
	cfg.Migration.ColdStoreTTL = config.Duration(time.Hour)
	// Tests share a machine: bind the dashboard to an ephemeral loopback
	// port only where a test asks for it.
	cfg.Dashboard.Enabled = config.BoolPtr(false)
	return &testEnv{
		t:     t,
		root:  root,
		paths: paths,
		cfg:   &cfg,
		homes: map[string]string{},
	}
}

func (e *testEnv) addAccount(id, name string, weight int, fakeCfg map[string]any) config.AccountConfig {
	e.t.Helper()
	home := filepath.Join(e.paths.Accounts, id)
	stateDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "antigravity-oauth-token-unified"), []byte("test-metadata"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	if fakeCfg == nil {
		fakeCfg = map[string]any{}
	}
	if _, ok := fakeCfg["name"]; !ok {
		fakeCfg["name"] = name
	}
	data, err := json.Marshal(fakeCfg)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "fake-agy.json"), data, 0o600); err != nil {
		e.t.Fatal(err)
	}
	acc := config.AccountConfig{ID: id, Name: name, Home: home, Weight: weight}
	e.cfg.Accounts = append(e.cfg.Accounts, acc)
	e.homes[name] = home
	// Persist when the config file already exists (daemon running) so a
	// reload picks the account up.
	if _, err := os.Stat(e.paths.ConfigFile); err == nil {
		if err := config.Save(e.paths.ConfigFile, e.cfg); err != nil {
			e.t.Fatalf("save config after addAccount: %v", err)
		}
	}
	return acc
}

func (e *testEnv) start() {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(e.paths.ConfigFile), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := config.Save(e.paths.ConfigFile, e.cfg); err != nil {
		e.t.Fatalf("save config: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.done = make(chan error, 1)
	go func() {
		e.done <- daemon.Run(ctx, e.paths)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if daemon.DaemonReachable(context.Background(), e.paths.Socket) {
			break
		}
		select {
		case err := <-e.done:
			e.t.Fatalf("daemon exited during startup: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("daemon did not open socket %s", e.paths.Socket)
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Cleanup(func() {
		cancel()
		select {
		case <-e.done:
		case <-time.After(10 * time.Second):
			e.t.Errorf("daemon did not shut down in time")
		}
	})
}

func (e *testEnv) events(account string) []map[string]any {
	e.t.Helper()
	home := e.homes[account]
	data, err := os.ReadFile(filepath.Join(home, "fake-agy.log.jsonl"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		e.t.Fatalf("read fake log for %s: %v", account, err)
	}
	var out []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(line, &ev); err != nil {
			e.t.Fatalf("decode fake log line %q: %v", line, err)
		}
		out = append(out, ev)
	}
	return out
}

func (e *testEnv) eventsOfMethod(account, method string) []map[string]any {
	var out []map[string]any
	for _, ev := range e.events(account) {
		if ev["method"] == method {
			out = append(out, ev)
		}
	}
	return out
}

type testClient struct {
	t    *testing.T
	conn net.Conn
	wmu  sync.Mutex

	nextID atomic.Uint64

	mu      sync.Mutex
	pending map[string]chan *acp.Message
	notes   []*acp.Message
	revReqs []*acp.Message
	newNote chan struct{}
	closed  bool
	readErr error

	allowMu sync.Mutex
	allow   bool
}

type rpcError struct {
	Code    int
	Message string
}

func (e *rpcError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

func dialTestClient(t *testing.T, socket, pin, cwd string) *testClient {
	t.Helper()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial daemon: %v", err)
	}
	hs, _ := json.Marshal(map[string]any{"agy_acp_proxy_shim": 1, "pin": pin, "cwd": cwd})
	if err := acp.WriteLine(conn, hs); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read handshake ack: %v", err)
	}
	var ack struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &ack); err != nil {
		t.Fatalf("decode handshake ack %q: %v", line, err)
	}
	if !ack.OK {
		t.Fatalf("handshake rejected: %s", ack.Error)
	}
	c := &testClient{
		t:       t,
		conn:    conn,
		pending: map[string]chan *acp.Message{},
		newNote: make(chan struct{}),
		allow:   true,
	}
	go c.readLoop(acp.NewReader(br, 16<<20))
	t.Cleanup(func() { c.Close() })
	return c
}

func (c *testClient) SetAllowPermission(allow bool) {
	c.allowMu.Lock()
	c.allow = allow
	c.allowMu.Unlock()
}

func (c *testClient) Close() {
	_ = c.conn.Close()
}

func (c *testClient) readLoop(rd *acp.Reader) {
	defer func() {
		c.mu.Lock()
		c.closed = true
		close(c.newNote)
		for _, ch := range c.pending {
			close(ch)
		}
		c.pending = map[string]chan *acp.Message{}
		c.mu.Unlock()
	}()
	for {
		line, err := rd.Read()
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			c.mu.Unlock()
			return
		}
		msg, err := acp.ParseMessage(line)
		if err != nil {
			c.t.Logf("client parse error: %v (%s)", err, line)
			continue
		}
		switch {
		case msg.IsResponse():
			key := acp.IDKey(msg.ID)
			c.mu.Lock()
			ch := c.pending[key]
			delete(c.pending, key)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		case msg.IsRequest():
			c.mu.Lock()
			c.revReqs = append(c.revReqs, msg)
			notify := c.newNote
			c.newNote = make(chan struct{})
			close(notify)
			c.mu.Unlock()
			if msg.Method == "session/request_permission" {
				c.allowMu.Lock()
				allow := c.allow
				c.allowMu.Unlock()
				outcome := "deny"
				if allow {
					outcome = "allow"
				}
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      json.RawMessage(msg.ID),
					"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": outcome}},
				})
				c.wmu.Lock()
				_ = acp.WriteLine(c.conn, resp)
				c.wmu.Unlock()
			} else {
				// Unknown reverse request: answer method-not-found so tests do not hang.
				resp := acp.NewErrorResponse(msg.ID, acp.CodeMethodNotFound, "test client does not implement "+msg.Method, nil)
				raw, _ := resp.Bytes()
				c.wmu.Lock()
				_ = acp.WriteLine(c.conn, raw)
				c.wmu.Unlock()
			}
		case msg.IsNotification():
			c.mu.Lock()
			c.notes = append(c.notes, msg)
			notify := c.newNote
			c.newNote = make(chan struct{})
			close(notify)
			c.mu.Unlock()
		}
	}
}

func (c *testClient) write(msg any) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return acp.WriteLine(c.conn, raw)
}

func (c *testClient) call(method string, params any, timeout time.Duration) (json.RawMessage, error, *acp.Message) {
	id := c.nextID.Add(1)
	rawID := json.RawMessage(fmt.Sprintf("%d", id))
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			c.t.Fatalf("marshal params: %v", err)
		}
		rawParams = b
	}
	key := string(rawID)
	ch := make(chan *acp.Message, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("client connection closed"), nil
	}
	c.pending[key] = ch
	c.mu.Unlock()
	req := map[string]any{"jsonrpc": "2.0", "id": rawID, "method": method}
	if rawParams != nil {
		req["params"] = rawParams
	}
	if err := c.write(req); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, err, nil
	}
	select {
	case msg := <-ch:
		if msg == nil {
			return nil, errors.New("connection closed while waiting for response"), nil
		}
		if len(msg.Error) > 0 && !bytes.Equal(bytes.TrimSpace(msg.Error), []byte("null")) {
			pe := acp.ParseRPCError(msg.Error)
			if pe == nil {
				return nil, errors.New("malformed error"), msg
			}
			return nil, &rpcError{Code: pe.Code, Message: pe.Message}, msg
		}
		return msg.Result, nil, msg
	case <-time.After(timeout):
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return nil, fmt.Errorf("timeout waiting for %s response", method), nil
	}
}

func (c *testClient) notify(method string, params any) {
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		c.t.Fatalf("marshal notification: %v", err)
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := acp.WriteLine(c.conn, raw); err != nil {
		c.t.Fatalf("write notification: %v", err)
	}
}

func (c *testClient) Init() {
	c.t.Helper()
	res, err, _ := c.call("initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
	}, 10*time.Second)
	if err != nil {
		c.t.Fatalf("initialize: %v", err)
	}
	if !strings.Contains(string(res), "agentCapabilities") {
		c.t.Fatalf("unexpected initialize result: %s", res)
	}
}

func (c *testClient) NewSession(cwd string) string {
	c.t.Helper()
	res, err, _ := c.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, 10*time.Second)
	if err != nil {
		c.t.Fatalf("session/new: %v", err)
	}
	var out struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		c.t.Fatalf("decode session/new result %s: %v", res, err)
	}
	if out.SessionID == "" {
		c.t.Fatalf("session/new returned empty sessionId: %s", res)
	}
	return out.SessionID
}

func (c *testClient) NoteCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.notes)
}

func (c *testClient) NotesSince(idx int) []*acp.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx > len(c.notes) {
		idx = len(c.notes)
	}
	out := make([]*acp.Message, len(c.notes)-idx)
	copy(out, c.notes[idx:])
	return out
}

func (c *testClient) ReverseRequests() []*acp.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*acp.Message, len(c.revReqs))
	copy(out, c.revReqs)
	return out
}

func (c *testClient) WaitForNote(timeout time.Duration, pred func(*acp.Message) bool) []*acp.Message {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		c.mu.Lock()
		for _, n := range c.notes {
			if pred(n) {
				out := make([]*acp.Message, len(c.notes))
				copy(out, c.notes)
				c.mu.Unlock()
				return out
			}
		}
		ch := c.newNote
		closed := c.closed
		c.mu.Unlock()
		if closed {
			c.t.Fatalf("connection closed while waiting for notification")
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			c.t.Fatalf("timeout waiting for notification")
		}
		select {
		case <-ch:
		case <-time.After(remain):
		}
	}
}

func (c *testClient) PromptRaw(sid string, blocks any, timeout time.Duration) (json.RawMessage, error, []*acp.Message, []*acp.Message) {
	before := c.NoteCount()
	c.mu.Lock()
	revBefore := len(c.revReqs)
	c.mu.Unlock()
	res, err, _ := c.call("session/prompt", map[string]any{
		"sessionId": sid,
		"prompt":    blocks,
	}, timeout)
	notes := c.NotesSince(before)
	c.mu.Lock()
	revs := append([]*acp.Message(nil), c.revReqs[revBefore:]...)
	c.mu.Unlock()
	return res, err, notes, revs
}

func (c *testClient) Prompt(sid, text string) (json.RawMessage, error, []*acp.Message, []*acp.Message) {
	return c.PromptRaw(sid, []map[string]any{{"type": "text", "text": text}}, 15*time.Second)
}

func promptTextOfNote(n *acp.Message) string {
	var p struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	_ = json.Unmarshal(n.Params, &p)
	return p.Update.Content.Text
}

func joinNoteTexts(notes []*acp.Message) string {
	var b strings.Builder
	for _, n := range notes {
		if n.Method != "session/update" {
			continue
		}
		var p struct {
			Update struct {
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		if json.Unmarshal(n.Params, &p) == nil {
			b.WriteString(p.Update.Content.Text)
		}
	}
	return b.String()
}

func noteSessionIDs(notes []*acp.Message) []string {
	var ids []string
	for _, n := range notes {
		if n.Method != "session/update" {
			continue
		}
		if sid, ok := acp.SessionID(n.Params); ok {
			ids = append(ids, sid)
		}
	}
	return ids
}

func stopReason(t *testing.T, result json.RawMessage) string {
	t.Helper()
	var r struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(result, &r); err != nil {
		t.Fatalf("decode prompt result %s: %v", result, err)
	}
	return r.StopReason
}

func expectRPCError(t *testing.T, err error) *rpcError {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var re *rpcError
	if !errors.As(err, &re) {
		t.Fatalf("expected rpc error, got %T: %v", err, err)
	}
	return re
}

func TestWeightedRoundRobinAndPinning(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{"quota_markers": true})
	env.addAccount("acct_beta", "beta", 3, nil)
	env.start()

	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()

	counts := map[string]int{}
	sessions := map[string]string{} // publicID -> expected account
	for i := 0; i < 8; i++ {
		sid := client.NewSession(env.root)
		// Discover which account handled session/new by creating the session and
		// then prompting once to see who answers.
		res, err, notes, _ := client.Prompt(sid, "ping")
		if err != nil {
			t.Fatalf("prompt ping: %v", err)
		}
		if stopReason(t, res) != "end_turn" {
			t.Fatalf("unexpected stop reason: %s", res)
		}
		text := joinNoteTexts(notes)
		var acct string
		switch {
		case strings.Contains(text, "reply from alpha"):
			acct = "alpha"
		case strings.Contains(text, "reply from beta"):
			acct = "beta"
		default:
			t.Fatalf("unexpected reply text %q", text)
		}
		counts[acct]++
		sessions[sid] = acct
		for _, id := range noteSessionIDs(notes) {
			if id != sid {
				t.Fatalf("notification exposed non-public session id %q (want %q)", id, sid)
			}
		}
	}
	if counts["alpha"] != 2 || counts["beta"] != 6 {
		t.Fatalf("weighted distribution = %v, want alpha=2 beta=6", counts)
	}

	// Every session stays pinned to its original account on later prompts.
	for sid, acct := range sessions {
		res, err, notes, _ := client.Prompt(sid, "again")
		if err != nil {
			t.Fatalf("second prompt: %v", err)
		}
		if stopReason(t, res) != "end_turn" {
			t.Fatalf("unexpected second stop reason")
		}
		if !strings.Contains(joinNoteTexts(notes), "reply from "+acct) {
			t.Fatalf("session %s (pinned to %s) answered by %q", sid, acct, joinNoteTexts(notes))
		}
	}

	// Session IDs returned by session/list are public IDs, and duplicate calls
	// adopt rather than duplicate.
	listRes, err, _ := client.call("session/list", map[string]any{}, 10*time.Second)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	var listOut struct {
		Sessions []struct {
			SessionID string `json:"sessionId"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(listRes, &listOut); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, s := range listOut.Sessions {
		if !strings.HasPrefix(s.SessionID, "sess_") {
			t.Fatalf("session/list returned non-public id %q", s.SessionID)
		}
		if seen[s.SessionID] {
			t.Fatalf("duplicate session id %q in list", s.SessionID)
		}
		seen[s.SessionID] = true
	}
}

func TestMigrationNoProgressResendsOriginalPrompt(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{
		"quota_markers":    true,
		"persist_sessions": true,
	})
	env.addAccount("acct_beta", "beta", 1, map[string]any{
		"persist_sessions": true,
	})
	env.start()

	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()
	// First Pick with fresh equal weights chooses alpha. No prior turn exists,
	// so an immediate quota failure has no progress to carry over.
	sid := client.NewSession(env.root)

	res, err, notes, _ := client.Prompt(sid, "[quota]")
	if err != nil {
		t.Fatalf("migrated prompt returned error: %v", err)
	}
	if stopReason(t, res) != "end_turn" {
		t.Fatalf("unexpected stop reason: %s", res)
	}
	text := joinNoteTexts(notes)
	if !strings.Contains(text, "reply from beta: [quota]") {
		t.Fatalf("expected transparent re-prompt on beta, got %q", text)
	}
	for _, n := range notes {
		if sid2, ok := acp.SessionID(n.Params); ok && sid2 != sid {
			t.Fatalf("note exposed non-public id %q", sid2)
		}
	}

	// Beta should have received the original prompt verbatim, not a handoff
	// capsule, after a fresh session/new.
	betaPrompts := env.eventsOfMethod("beta", "session/prompt")
	if len(betaPrompts) != 1 {
		t.Fatalf("beta prompt events = %d, want 1", len(betaPrompts))
	}
	if betaPrompts[0]["prompt"] != "[quota]" {
		t.Fatalf("beta prompt = %q, want original [quota]", betaPrompts[0]["prompt"])
	}
	if len(env.eventsOfMethod("beta", "session/new")) != 1 { // replacement session for this prompt
		t.Fatalf("beta session/new events = %d, want 1", len(env.eventsOfMethod("beta", "session/new")))
	}

	// Subsequent prompts stay pinned to the migrated destination (beta).
	for i := 0; i < 2; i++ {
		res, err, notes, _ = client.Prompt(sid, "after migration")
		if err != nil {
			t.Fatalf("prompt after migration: %v", err)
		}
		if stopReason(t, res) != "end_turn" || !strings.Contains(joinNoteTexts(notes), "reply from beta") {
			t.Fatalf("session not routed to beta: %q", joinNoteTexts(notes))
		}
	}

	// Source account is in cooldown: new sessions go to beta.
	for i := 0; i < 2; i++ {
		s2 := client.NewSession(env.root)
		_, err, notes, _ := client.Prompt(s2, "new session")
		if err != nil {
			t.Fatalf("new session prompt: %v", err)
		}
		if !strings.Contains(joinNoteTexts(notes), "reply from beta") {
			t.Fatalf("new session not routed away from cooling alpha: %q", joinNoteTexts(notes))
		}
	}

	// Transcript should include the client prompt once per real user prompt and
	// the beta reply, without any proxy-internal prompt text.
	transcript, err := os.ReadFile(filepath.Join(env.paths.DataDir, "transcripts", sid+".jsonl"))
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	ts := string(transcript)
	if !strings.Contains(ts, `"sessionUpdate":"user_message_chunk"`) || !strings.Contains(ts, `"[quota]"`) {
		t.Fatalf("transcript missing user message chunk:\n%s", ts)
	}
	var agentText strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(ts), "\n") {
		if line == "" {
			continue
		}
		var rec struct {
			Params struct {
				Update struct {
					SessionUpdate string `json:"sessionUpdate"`
					Content       struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode transcript line %q: %v", line, err)
		}
		if rec.Params.Update.SessionUpdate == "agent_message_chunk" {
			agentText.WriteString(rec.Params.Update.Content.Text)
		}
	}
	if !strings.Contains(agentText.String(), "reply from beta: [quota]") {
		t.Fatalf("transcript missing migrated reply (got %q):\n%s", agentText.String(), ts)
	}
	if strings.Contains(ts, "You are continuing an interrupted session") {
		t.Fatalf("transcript leaked internal handoff prompt:\n%s", ts)
	}
}

func TestMigrationAfterProgressCapsuleAndTranscriptLoad(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{
		"quota_markers":    true,
		"persist_sessions": true,
		"replay_on_load":   true,
	})
	env.addAccount("acct_beta", "beta", 1, map[string]any{
		"persist_sessions": true,
		"replay_on_load":   true,
	})
	env.start()

	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()
	sid := client.NewSession(env.root)
	if _, err, notes, _ := client.Prompt(sid, "initial"); err != nil || !strings.Contains(joinNoteTexts(notes), "reply from alpha") {
		t.Fatalf("initial prompt failed: err=%v notes=%q", err, joinNoteTexts(notes))
	}

	// Partial assistant output is forwarded before the quota error, then
	// migration sends a bounded continuation capsule.
	longPrompt := strings.Repeat("details ", 300) + "final instruction"
	res, err, notes, _ := client.Prompt(sid, "[quota-partial] "+longPrompt)
	if err != nil {
		t.Fatalf("prompt with partial progress returned error: %v", err)
	}
	if stopReason(t, res) != "end_turn" {
		t.Fatalf("stop reason = %s", res)
	}
	text := joinNoteTexts(notes)
	if !strings.Contains(text, "partial output from alpha") {
		t.Fatalf("partial output from source missing: %q", text)
	}
	if !strings.Contains(text, "continued from beta") {
		t.Fatalf("continuation reply missing: %q", text)
	}
	if strings.Contains(text, "You are continuing an interrupted session") {
		t.Fatalf("client saw internal handoff prompt: %q", text)
	}

	betaPrompts := env.eventsOfMethod("beta", "session/prompt")
	if len(betaPrompts) != 1 {
		t.Fatalf("beta prompt events = %d, want 1", len(betaPrompts))
	}
	handoff, _ := betaPrompts[0]["prompt"].(string)
	if !strings.HasPrefix(handoff, "You are continuing an interrupted session") {
		t.Fatalf("beta did not receive handoff prompt: %q", handoff[:min(len(handoff), 120)])
	}
	if len(handoff) > env.cfg.Migration.CapsuleBudget*4 {
		t.Fatalf("handoff is %d bytes, budget is %d bytes", len(handoff), env.cfg.Migration.CapsuleBudget*4)
	}
	if !strings.Contains(handoff, "Current request") || !strings.Contains(handoff, "Interrupted turn progress") {
		t.Errorf("handoff missing required sections:\n%s", handoff)
	}
	// Cold snapshot written and reference present.
	coldEntries, err := os.ReadDir(filepath.Join(env.paths.ColdDir, sid))
	if err != nil || len(coldEntries) == 0 {
		t.Fatalf("cold snapshot not written: %v %v", coldEntries, err)
	}
	if !strings.Contains(handoff, filepath.Join(env.paths.ColdDir, sid)) {
		t.Errorf("handoff missing cold transcript reference:\n%s", handoff)
	}

	// Disconnect: the daemon must keep the public session and canonical
	// transcript, then session/load on a new connection must suppress the
	// upstream REPLAY notifications and replay the canonical transcript once.
	client.Close()
	// Give the daemon a moment to notice the disconnect and retire workers.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, qerr := daemon.QueryStatus(context.Background(), env.paths.Socket)
		if qerr == nil && st.Connections == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon did not observe disconnect")
		}
		time.Sleep(20 * time.Millisecond)
	}

	client2 := dialTestClient(t, env.paths.Socket, "", env.root)
	client2.Init()
	before := client2.NoteCount()
	loadRes, loadErr, _ := client2.call("session/load", map[string]any{
		"sessionId":  sid,
		"cwd":        env.root,
		"mcpServers": []any{},
	}, 10*time.Second)
	if loadErr != nil {
		t.Fatalf("session/load: %v", loadErr)
	}
	if got := acp.ResultSessionID(loadRes); got != sid {
		t.Fatalf("session/load result sessionId = %q, want public %q (result %s)", got, sid, loadRes)
	}
	loadNotes := client2.NotesSince(before)
	loadText := joinNoteTexts(loadNotes)
	for _, want := range []string{
		"initial",
		"partial output from alpha",
		"continued from beta",
	} {
		if !strings.Contains(loadText, want) {
			t.Errorf("canonical replay missing %q:\n%s", want, loadText)
		}
	}
	if strings.Contains(loadText, "REPLAY:") {
		t.Fatalf("upstream REPLAY leaked into session/load:\n%s", loadText)
	}
	if strings.Contains(loadText, "You are continuing an interrupted session") {
		t.Fatalf("handoff prompt leaked into replay:\n%s", loadText)
	}
	// User prompt should appear once per real prompt in the canonical replay,
	// not duplicated by upstream session/load replay.
	userChunks := 0
	for _, n := range loadNotes {
		var p struct {
			Update struct {
				SessionUpdate string `json:"sessionUpdate"`
				Content       struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		if json.Unmarshal(n.Params, &p) == nil && p.Update.SessionUpdate == "user_message_chunk" && p.Update.Content.Text == "initial" {
			userChunks++
		}
	}
	if userChunks != 1 {
		t.Errorf("initial user chunk appeared %d times in replay:\n%s", userChunks, loadText)
	}
	if strings.Count(loadText, "partial output from alpha") != 1 {
		t.Errorf("partial output appeared %d times in replay:\n%s", strings.Count(loadText, "partial output from alpha"), loadText)
	}
	if strings.Count(loadText, "continued from beta") != 1 {
		t.Errorf("continued reply appeared %d times in replay:\n%s", strings.Count(loadText, "continued from beta"), loadText)
	}
	for _, id := range noteSessionIDs(loadNotes) {
		if id != sid {
			t.Fatalf("replay note exposed non-public id %q", id)
		}
	}

	// Prompt after load keeps working on the migrated account.
	res, err, notes, _ = client2.Prompt(sid, "post load")
	if err != nil {
		t.Fatalf("post-load prompt: %v", err)
	}
	if stopReason(t, res) != "end_turn" || !strings.Contains(joinNoteTexts(notes), "reply from beta") {
		t.Fatalf("post-load prompt wrong: %s / %q", res, joinNoteTexts(notes))
	}
	// Alpha upstream session should have been closed after migration (the
	// close is best-effort/async).
	closeDeadline := time.Now().Add(2 * time.Second)
	for len(env.eventsOfMethod("alpha", "session/close")) == 0 && time.Now().Before(closeDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(env.eventsOfMethod("alpha", "session/close")) == 0 {
		t.Fatalf("source upstream session was not closed on migration")
	}
}

func TestMigrationAfterToolCallsContinueAndFailModes(t *testing.T) {
	t.Run("continue", func(t *testing.T) {
		env := newTestEnv(t)
		env.addAccount("acct_alpha", "alpha", 1, map[string]any{"quota_markers": true})
		env.addAccount("acct_beta", "beta", 1, nil)
		env.start()
		client := dialTestClient(t, env.paths.Socket, "", env.root)
		client.Init()
		sid := client.NewSession(env.root)
		if _, err, _, _ := client.Prompt(sid, "warm"); err != nil {
			t.Fatal(err)
		}
		res, err, notes, _ := client.Prompt(sid, "[quota-tool-done]")
		if err != nil {
			t.Fatalf("continue mode prompt failed: %v", err)
		}
		if stopReason(t, res) != "end_turn" || !strings.Contains(joinNoteTexts(notes), "continued from beta") {
			t.Fatalf("continue mode result=%s notes=%q", res, joinNoteTexts(notes))
		}
		betaPrompts := env.eventsOfMethod("beta", "session/prompt")
		if len(betaPrompts) != 1 {
			t.Fatalf("beta prompt events = %d", len(betaPrompts))
		}
		handoff, _ := betaPrompts[0]["prompt"].(string)
		if !strings.Contains(handoff, "Run tests") || !strings.Contains(handoff, "tool work finished on alpha") {
			t.Fatalf("handoff missing tool/assistant state:\n%s", handoff)
		}
	})

	t.Run("fail", func(t *testing.T) {
		env := newTestEnv(t)
		env.cfg.Migration.AfterToolCalls = config.MigrationFail
		env.addAccount("acct_alpha", "alpha", 1, map[string]any{"quota_markers": true})
		env.addAccount("acct_beta", "beta", 1, nil)
		env.start()
		client := dialTestClient(t, env.paths.Socket, "", env.root)
		client.Init()
		sid := client.NewSession(env.root)
		if _, err, _, _ := client.Prompt(sid, "warm"); err != nil {
			t.Fatal(err)
		}
		_, err, _, _ := client.Prompt(sid, "[quota-tool]")
		re := expectRPCError(t, err)
		if re.Code != -32000 || !strings.Contains(re.Message, "RESOURCE_EXHAUSTED") {
			t.Fatalf("unexpected error: %+v", re)
		}
		if len(env.eventsOfMethod("beta", "session/prompt")) != 0 {
			t.Fatal("strict fail mode must not send the tool turn to another account")
		}
	})
}

func TestStrictModeFailWithoutToolActivityStillMigrates(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.Migration.AfterToolCalls = config.MigrationFail
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{"quota_markers": true})
	env.addAccount("acct_beta", "beta", 1, nil)
	env.start()
	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()
	// First Pick with fresh equal weights chooses alpha; with no prior turn and
	// no tool activity strict mode still migrates transparently.
	sid := client.NewSession(env.root)
	res, err, notes, _ := client.Prompt(sid, "[quota]")
	if err != nil {
		t.Fatalf("strict mode should migrate when no tool activity: %v", err)
	}
	if stopReason(t, res) != "end_turn" || !strings.Contains(joinNoteTexts(notes), "reply from beta") {
		t.Fatalf("unexpected migrated response: %s %q", res, joinNoteTexts(notes))
	}
}

func TestConfigOpsReplayAndPermissionReverseCalls(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{"quota_markers": true})
	env.addAccount("acct_beta", "beta", 1, map[string]any{
		"unsupported_models": []string{"bad-model"},
	})
	env.start()
	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()
	sid := client.NewSession(env.root)
	if _, err, _, _ := client.Prompt(sid, "warm"); err != nil {
		t.Fatal(err)
	}

	// Set a model/mode through session-scoped requests; an unsupported model on
	// the source is rejected without being recorded for replay.
	if _, err, _ := client.call("session/set_model", map[string]any{"sessionId": sid, "modelId": "good-model"}, 5*time.Second); err != nil {
		t.Fatalf("set_model: %v", err)
	}
	if _, err, _ := client.call("session/set_mode", map[string]any{"sessionId": sid, "modeId": "architect"}, 5*time.Second); err != nil {
		t.Fatalf("set_mode: %v", err)
	}

	// Reverse permission request: allow => permission-allowed.
	res, err, notes, revs := client.Prompt(sid, "[perm]")
	if err != nil {
		t.Fatalf("perm prompt: %v", err)
	}
	if stopReason(t, res) != "end_turn" || !strings.Contains(joinNoteTexts(notes), "permission-allowed") {
		t.Fatalf("perm result=%s notes=%q", res, joinNoteTexts(notes))
	}
	if len(revs) != 1 || revs[0].Method != "session/request_permission" {
		t.Fatalf("reverse requests = %d", len(revs))
	}
	if got, _ := acp.SessionID(revs[0].Params); got != sid {
		t.Fatalf("reverse request sessionId = %q, want public %q", got, sid)
	}
	// Deny path.
	client.SetAllowPermission(false)
	res, err, notes, _ = client.Prompt(sid, "[perm]")
	if err != nil || !strings.Contains(joinNoteTexts(notes), "permission-denied") {
		t.Fatalf("deny path failed: err=%v notes=%q", err, joinNoteTexts(notes))
	}
	client.SetAllowPermission(true)

	// Migrate after progress so replay is covered as well; here tool activity
	// creates progress.
	_, err, _, _ = client.Prompt(sid, "[quota-partial]")
	if err != nil {
		t.Fatalf("migrate prompt: %v", err)
	}
	var betaMethods []string
	for _, ev := range env.events("beta") {
		if m, _ := ev["method"].(string); m != "" {
			betaMethods = append(betaMethods, m)
		}
	}
	idxModel, idxMode, idxPrompt := -1, -1, -1
	for i, m := range betaMethods {
		switch m {
		case "session/set_model":
			if idxModel < 0 {
				idxModel = i
			}
		case "session/set_mode":
			if idxMode < 0 {
				idxMode = i
			}
		case "session/prompt":
			if idxPrompt < 0 {
				idxPrompt = i
			}
		}
	}
	if idxModel < 0 || idxMode < 0 || idxPrompt < 0 {
		t.Fatalf("beta missing replay calls: %v", betaMethods)
	}
	if !(idxModel < idxPrompt && idxMode < idxPrompt) {
		t.Fatalf("config ops must replay before prompt: %v", betaMethods)
	}
	// Replayed ops must target beta's own upstream session ID, not the public ID.
	setModelEv := env.eventsOfMethod("beta", "session/set_model")[0]
	if sidVal, _ := setModelEv["sessionId"].(string); !strings.HasPrefix(sidVal, "up_beta_") {
		t.Fatalf("replayed set_model sessionId = %q, want beta upstream id", sidVal)
	}
	if val, _ := setModelEv["value"].(string); val != "good-model" {
		t.Fatalf("replayed model value = %q", val)
	}
}

func TestCancellationNormalAndPinnedQuotaNoMigration(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{"quota_markers": true})
	env.addAccount("acct_beta", "beta", 1, map[string]any{"quota_markers": true})
	env.start()

	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()
	sid := client.NewSession(env.root)
	if _, err, _, _ := client.Prompt(sid, "warm"); err != nil {
		t.Fatal(err)
	}

	// Cancellation while a streaming prompt is sleeping.
	done := make(chan struct{})
	var promptRes json.RawMessage
	var promptErr error
	go func() {
		defer close(done)
		promptRes, promptErr, _, _ = client.Prompt(sid, "[sleep:5000][stream]")
	}()
	client.WaitForNote(5*time.Second, func(n *acp.Message) bool {
		return promptTextOfNote(n) == "working..."
	})
	start := time.Now()
	client.notify("session/cancel", map[string]any{"sessionId": sid})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("prompt did not return after cancellation")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("cancellation took too long: %s", time.Since(start))
	}
	if promptErr != nil {
		t.Fatalf("cancelled prompt returned error: %v", promptErr)
	}
	if stopReason(t, promptRes) != "cancelled" {
		t.Fatalf("stop reason after cancel = %s", promptRes)
	}
	if len(env.eventsOfMethod("alpha", "session/cancel")) == 0 {
		t.Fatalf("upstream session/cancel was not forwarded")
	}

	// Pinned shim: even if quota-marked, it must stay on the pinned account and
	// must not migrate.
	pinned := dialTestClient(t, env.paths.Socket, "beta", env.root)
	pinned.Init()
	psid := pinned.NewSession(env.root)
	_, err, notes, _ := pinned.Prompt(psid, "warm pinned")
	if err != nil || !strings.Contains(joinNoteTexts(notes), "reply from beta") {
		t.Fatalf("pinned warm prompt failed: err=%v notes=%q", err, joinNoteTexts(notes))
	}
	alphaPromptsBefore := len(env.eventsOfMethod("alpha", "session/prompt"))
	_, err, _, _ = pinned.Prompt(psid, "[quota]")
	expectRPCError(t, err)
	if got := len(env.eventsOfMethod("alpha", "session/prompt")); got != alphaPromptsBefore {
		t.Fatalf("pinned migration leaked onto alpha: %d -> %d prompts", alphaPromptsBefore, got)
	}
}

func TestSessionDeleteAndInvalidRequests(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, nil)
	env.start()
	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()

	// Request before initialize? This client is initialized; test unknown session.
	_, err, _ := client.call("session/prompt", map[string]any{"sessionId": "sess_missing", "prompt": []map[string]any{{"type": "text", "text": "x"}}}, 5*time.Second)
	re := expectRPCError(t, err)
	if re.Code != acp.CodeSessionUnknown {
		t.Fatalf("missing session error code = %d: %v", re.Code, err)
	}
	_, err, _ = client.call("session/list", map[string]any{}, 5*time.Second)
	if err != nil {
		t.Fatalf("session/list with no sessions: %v", err)
	}

	sid := client.NewSession(env.root)
	if res, err, _, _ := client.Prompt(sid, "hello"); err != nil || stopReason(t, res) != "end_turn" {
		t.Fatalf("prompt failed: %v %s", err, res)
	}
	transcript := filepath.Join(env.paths.DataDir, "transcripts", sid+".jsonl")
	if _, err := os.Stat(transcript); err != nil {
		t.Fatalf("transcript missing: %v", err)
	}
	if _, err, _ := client.call("session/delete", map[string]any{"sessionId": sid}, 5*time.Second); err != nil {
		t.Fatalf("session/delete: %v", err)
	}
	if _, err := os.Stat(transcript); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transcript not removed: %v", err)
	}
	_, err, _ = client.call("session/prompt", map[string]any{"sessionId": sid, "prompt": []map[string]any{{"type": "text", "text": "x"}}}, 5*time.Second)
	expectRPCError(t, err)

	// Uninitialized connection rejected.
	rawConn, err := net.Dial("unix", env.paths.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	hs, _ := json.Marshal(map[string]any{"agy_acp_proxy_shim": 1, "cwd": env.root})
	if err := acp.WriteLine(rawConn, hs); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(rawConn)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, `"ok":true`) {
		t.Fatalf("handshake ack: %q %v", line, err)
	}
	req := `{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/tmp","mcpServers":[]}}` + "\n"
	if _, err := rawConn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	respLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(respLine, `"error"`) || !strings.Contains(respLine, "not initialized") {
		t.Fatalf("uninitialized request response: %s", respLine)
	}
}

func TestMigrationCancellationDuringHandoff(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{"quota_markers": true})
	env.addAccount("acct_beta", "beta", 1, map[string]any{
		"handoff_sleep_ms": 5000,
		"echo_user_chunk":  true,
	})
	env.start()
	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()
	sid := client.NewSession(env.root)

	done := make(chan struct{})
	var res json.RawMessage
	var promptErr error
	var notes []*acp.Message
	go func() {
		defer close(done)
		res, promptErr, notes, _ = client.Prompt(sid, "[quota-partial] original request")
	}()
	client.WaitForNote(5*time.Second, func(n *acp.Message) bool {
		return promptTextOfNote(n) == "handoff working..."
	})
	client.notify("session/cancel", map[string]any{"sessionId": sid})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("migrating prompt did not return after cancellation")
	}
	if promptErr != nil {
		t.Fatalf("cancelled migrating prompt returned error: %v", promptErr)
	}
	if got := stopReason(t, res); got != "cancelled" {
		t.Fatalf("stopReason = %q, want cancelled (result %s)", got, res)
	}
	text := joinNoteTexts(notes)
	if strings.Contains(text, "continued from beta") {
		t.Fatalf("cancelled handoff still produced continuation reply: %q", text)
	}
	for _, n := range notes {
		if sid2, ok := acp.SessionID(n.Params); ok && sid2 != sid {
			t.Fatalf("notification exposed non-public id %q", sid2)
		}
	}
	if strings.Contains(text, "ECHO-USER-CHUNK") || strings.Contains(text, "You are continuing") {
		t.Fatalf("internal migration prompt leaked to client: %q", text)
	}

	// The route must not have switched to beta.
	res, err, notes, _ := client.Prompt(sid, "after cancel")
	if err != nil {
		t.Fatalf("prompt after cancelled migration: %v", err)
	}
	if got := stopReason(t, res); got != "end_turn" {
		t.Fatalf("stopReason = %q", got)
	}
	if !strings.Contains(joinNoteTexts(notes), "reply from alpha: after cancel") {
		t.Fatalf("route changed despite cancelled migration: %q", joinNoteTexts(notes))
	}
	// Destination upstream session should have been closed best-effort.
	deadline := time.Now().Add(3 * time.Second)
	for len(env.eventsOfMethod("beta", "session/close")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(env.eventsOfMethod("beta", "session/close")) == 0 {
		t.Fatal("cancelled destination session was not closed")
	}

	transcript, err := os.ReadFile(filepath.Join(env.paths.DataDir, "transcripts", sid+".jsonl"))
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if strings.Contains(string(transcript), "You are continuing an interrupted session") || strings.Contains(string(transcript), "ECHO-USER-CHUNK") {
		t.Fatalf("internal prompt or upstream user chunk leaked into transcript:\\n%s", transcript)
	}
}

func TestUpstreamUserMessageChunkIsFiltered(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{
		"quota_markers":   true,
		"echo_user_chunk": true,
	})
	env.addAccount("acct_beta", "beta", 1, map[string]any{"echo_user_chunk": true})
	env.start()
	client := dialTestClient(t, env.paths.Socket, "", env.root)
	client.Init()
	sid := client.NewSession(env.root)

	_, err, notes, _ := client.Prompt(sid, "plain hello")
	if err != nil {
		t.Fatalf("plain prompt: %v", err)
	}
	if strings.Contains(joinNoteTexts(notes), "ECHO-USER-CHUNK") {
		t.Fatalf("upstream user_message_chunk was forwarded: %q", joinNoteTexts(notes))
	}
	transcriptPath := filepath.Join(env.paths.DataDir, "transcripts", sid+".jsonl")
	countUserChunks := func(text string) int {
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
			var rec struct {
				Params struct {
					Update struct {
						SessionUpdate string `json:"sessionUpdate"`
					} `json:"update"`
				} `json:"params"`
			}
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Params.Update.SessionUpdate == "user_message_chunk" {
				n++
			}
		}
		return n
	}
	ts, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := countUserChunks(string(ts)); got != 1 {
		t.Fatalf("user_message_chunk count in transcript = %d, want 1:\\n%s", got, ts)
	}
	if strings.Contains(string(ts), "ECHO-USER-CHUNK") {
		t.Fatalf("upstream user chunk copied to transcript:\\n%s", ts)
	}

	_, err, notes, _ = client.Prompt(sid, "[quota-partial] migrate me")
	if err != nil {
		t.Fatalf("migration prompt: %v", err)
	}
	text := joinNoteTexts(notes)
	if strings.Contains(text, "ECHO-USER-CHUNK") || strings.Contains(text, "You are continuing") {
		t.Fatalf("handoff user chunk leaked to client: %q", text)
	}
	ts, err = os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := countUserChunks(string(ts)); got != 2 {
		t.Fatalf("user_message_chunk count after migration = %d, want 2:\\n%s", got, ts)
	}
	if strings.Contains(string(ts), "ECHO-USER-CHUNK") || strings.Contains(string(ts), "You are continuing an interrupted session") {
		t.Fatalf("handoff leaked into transcript:\\n%s", ts)
	}
	// Upstream did echo the prompt; the proxy filtered it.
	if len(env.eventsOfMethod("beta", "session/prompt")) != 1 {
		t.Fatalf("beta handoff prompt missing")
	}
}

func TestSessionLoadFailureReleasesOwnership(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{
		"load_error":       true,
		"persist_sessions": true,
	})
	env.start()

	c1 := dialTestClient(t, env.paths.Socket, "", env.root)
	c1.Init()
	sid := c1.NewSession(env.root)
	if _, err, _, _ := c1.Prompt(sid, "hello"); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	c1.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := daemon.QueryStatus(context.Background(), env.paths.Socket)
		if err == nil && st.Connections == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not observe c1 disconnect")
		}
		time.Sleep(20 * time.Millisecond)
	}

	c2 := dialTestClient(t, env.paths.Socket, "", env.root)
	c2.Init()
	_, err, _ := c2.call("session/load", map[string]any{
		"sessionId":  sid,
		"cwd":        env.root,
		"mcpServers": []any{},
	}, 10*time.Second)
	re := expectRPCError(t, err)
	if !strings.Contains(re.Message, "load failed") {
		t.Fatalf("first load error = %v, want upstream load failure", err)
	}

	// If the failed load had left ownership claimed, this would report
	// "session is attached to another connection" instead of trying upstream.
	c3 := dialTestClient(t, env.paths.Socket, "", env.root)
	c3.Init()
	_, err, _ = c3.call("session/load", map[string]any{
		"sessionId":  sid,
		"cwd":        env.root,
		"mcpServers": []any{},
	}, 10*time.Second)
	re = expectRPCError(t, err)
	if !strings.Contains(re.Message, "load failed") {
		t.Fatalf("retry after failed load error = %v, want upstream load failure", err)
	}
}

func TestConcurrentClientsHaveIsolatedWorkers(t *testing.T) {
	env := newTestEnv(t)
	env.addAccount("acct_alpha", "alpha", 1, map[string]any{"quota_markers": true})
	env.addAccount("acct_beta", "beta", 1, nil)
	env.start()

	c1 := dialTestClient(t, env.paths.Socket, "", env.root)
	c1.Init()
	c2 := dialTestClient(t, env.paths.Socket, "", env.root)
	c2.Init()

	s1 := c1.NewSession(env.root)
	s2 := c2.NewSession(env.root)
	if _, err, notes, _ := c1.Prompt(s1, "hello one"); err != nil || len(notes) == 0 {
		t.Fatalf("c1 prompt failed: %v %q", err, joinNoteTexts(notes))
	}
	if _, err, notes, _ := c2.Prompt(s2, "hello two"); err != nil || len(notes) == 0 {
		t.Fatalf("c2 prompt failed: %v %q", err, joinNoteTexts(notes))
	}
	// Each client has its own worker process per account; fake logs identify
	// account but not connection, so verify both sessions can be loaded by
	// only their owning connections and that a second prompt on c1 stays
	// independent of c2.
	if _, err, _ := c2.call("session/load", map[string]any{"sessionId": s1, "cwd": env.root, "mcpServers": []any{}}, 3*time.Second); err == nil {
		t.Fatalf("c2 loaded a session owned by c1")
	}
	if _, err, _, _ := c1.Prompt(s1, "again one"); err != nil {
		t.Fatalf("c1 second prompt failed: %v", err)
	}
	if _, err, _, _ := c2.Prompt(s2, "again two"); err != nil {
		t.Fatalf("c2 second prompt failed: %v", err)
	}
}
