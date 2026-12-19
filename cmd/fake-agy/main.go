// Command fake-agy is a deterministic stand-in for `agy acp`, used by the
// proxy's tests. It is not part of the proxy runtime. Behaviour is controlled
// by optional JSON in $HOME/fake-agy.json and by markers in prompt text.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type fakeConfig struct {
	Name              string   `json:"name"`
	QuotaOnPrompt     bool     `json:"quota_on_prompt"`
	QuotaMarkers      bool     `json:"quota_markers"`
	QuotaOnSessionNew bool     `json:"quota_on_session_new"`
	QuotaOnLoad       bool     `json:"quota_on_load"`
	UnsupportedModels []string `json:"unsupported_models"`
	PersistSessions   bool     `json:"persist_sessions"`
	ReplayOnLoad      bool     `json:"replay_on_load"`
	LoadError         bool     `json:"load_error"`
	NoList            bool     `json:"no_list"`
	NoDelete          bool     `json:"no_delete"`
	EchoUserChunk     bool     `json:"echo_user_chunk"`
	HandoffSleepMS    int      `json:"handoff_sleep_ms"`
}

type fakeSession struct {
	ID      string            `json:"id"`
	Cwd     string            `json:"cwd"`
	Title   string            `json:"title"`
	Config  map[string]string `json:"config,omitempty"`
	History []string          `json:"history,omitempty"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type reverseResponse struct {
	Result json.RawMessage
	Error  json.RawMessage
}

type agent struct {
	cfg      fakeConfig
	name     string
	home     string
	sessions map[string]*fakeSession
	mu       sync.Mutex

	outMu  sync.Mutex
	stdout *bufio.Writer

	logMu sync.Mutex

	revMu      sync.Mutex
	revSeq     atomic.Uint64
	revPending map[string]chan reverseResponse

	promptSeq atomic.Uint64

	cancelMu sync.Mutex
	cancels  map[string]chan struct{}
}

func boolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

var _ = boolDefault

func main() {
	if len(os.Args) == 1 {
		if err := fakeLogin(); err != nil {
			fmt.Fprintln(os.Stderr, "fake-agy login:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "usage" {
		name := detectName()
		fmt.Printf(`{"account":%q,"used":0,"limit":100,"available":true}`+"\n", name)
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "acp" {
		os.Exit(runACP())
	}
	fmt.Fprintln(os.Stderr, "fake-agy: expected no arguments (login), `usage --json`, or `acp`")
	os.Exit(2)
}

// fakeLogin simulates the official CLI's interactive browser sign-in by
// creating the metadata file SignedIn checks. It never reads token contents.
// With FAKE_AGY_LOGIN_FLOW=1 it instead mimics the real flow: show a login
// method menu, hand the sign-in URL to $BROWSER, and wait for the pasted
// callback code before storing the token.
func fakeLogin() error {
	home := os.Getenv("HOME")
	if home == "" {
		return errors.New("HOME is not set")
	}
	if os.Getenv("FAKE_AGY_LOGIN_FLOW") == "1" {
		return fakeLoginFlow(home)
	}
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "antigravity-oauth-token-unified"), []byte("fake-login-token"), 0o600); err != nil {
		return err
	}
	fmt.Printf("fake-agy: signed in for HOME=%s\n", home)
	return nil
}

const fakeSigninURL = "https://accounts.google.com/o/oauth2/auth?client=fake&state=fake-state"

func fakeLoginFlow(home string) error {
	fmt.Println("fake-agy: Select login method")
	fmt.Println("> Google (default)")
	reader := bufio.NewReader(os.Stdin)
	if _, err := reader.ReadString('\n'); err != nil {
		return fmt.Errorf("read menu selection: %w", err)
	}
	browser := os.Getenv("BROWSER")
	if browser == "" {
		return errors.New("BROWSER is not set")
	}
	cmd := exec.Command(browser, fakeSigninURL)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run BROWSER: %w", err)
	}
	fmt.Println("fake-agy: paste the callback URL or code:")
	line, err := reader.ReadString('\n')
	if err != nil {
		return fmt.Errorf("read pasted code: %w", err)
	}
	if strings.TrimSpace(line) != "PASTE-CODE" {
		return fmt.Errorf("unexpected pasted value %q", strings.TrimSpace(line))
	}
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "antigravity-oauth-token-unified"), []byte("fake-login-token"), 0o600); err != nil {
		return err
	}
	fmt.Println("fake-agy: signed in")
	return nil
}

func detectName() string {
	home := os.Getenv("HOME")
	name := filepath.Base(home)
	if data, err := os.ReadFile(filepath.Join(home, "fake-agy.json")); err == nil {
		var c fakeConfig
		if json.Unmarshal(data, &c) == nil && c.Name != "" {
			return c.Name
		}
	}
	if name == "" || name == "." || name == "/" {
		return "home"
	}
	// Managed homes are named by account id; use a short suffix for logs.
	return name
}

func runACP() int {
	home := os.Getenv("HOME")
	if home == "" {
		home = os.TempDir()
	}
	cfg := fakeConfig{}
	if data, err := os.ReadFile(filepath.Join(home, "fake-agy.json")); err == nil {
		_ = json.Unmarshal(data, &cfg)
	}
	name := cfg.Name
	if name == "" {
		name = detectName()
	}
	a := &agent{
		cfg:        cfg,
		name:       name,
		home:       home,
		sessions:   map[string]*fakeSession{},
		stdout:     bufio.NewWriterSize(os.Stdout, 64*1024),
		revPending: map[string]chan reverseResponse{},
		cancels:    map[string]chan struct{}{},
	}
	if cfg.PersistSessions {
		a.loadPersistedSessions()
	}
	reader := bufio.NewReaderSize(os.Stdin, 256*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var msg rpcMessage
			if jerr := json.Unmarshal(bytes.TrimSpace(line), &msg); jerr == nil {
				a.dispatch(&msg)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0
			}
			return 0
		}
	}
}

func (a *agent) dispatch(msg *rpcMessage) {
	if msg.Method == "" && len(msg.ID) > 0 {
		// Response to a reverse request.
		key := string(bytes.TrimSpace(msg.ID))
		a.revMu.Lock()
		ch := a.revPending[key]
		delete(a.revPending, key)
		a.revMu.Unlock()
		if ch != nil {
			ch <- reverseResponse{Result: msg.Result, Error: msg.Error}
		}
		return
	}
	if msg.Method == "session/prompt" {
		go a.handlePrompt(msg)
		return
	}
	if !a.hasID(msg) {
		if msg.Method == "session/cancel" {
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			a.cancelMu.Lock()
			if ch, ok := a.cancels[p.SessionID]; ok {
				delete(a.cancels, p.SessionID)
				close(ch)
			}
			a.cancelMu.Unlock()
			a.logEvent(map[string]any{"method": "session/cancel", "account": a.name, "sessionId": p.SessionID})
		}
		return
	}
	a.handleRequest(msg)
}

func (a *agent) hasID(msg *rpcMessage) bool {
	id := bytes.TrimSpace(msg.ID)
	return len(id) > 0 && !bytes.Equal(id, []byte("null"))
}

func (a *agent) handleRequest(msg *rpcMessage) {
	switch msg.Method {
	case "initialize":
		var p struct {
			ProtocolVersion any `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		pv := p.ProtocolVersion
		if pv == nil {
			pv = 1
		}
		a.logEvent(map[string]any{"method": "initialize", "account": a.name})
		a.respond(msg.ID, map[string]any{
			"protocolVersion": pv,
			"agentCapabilities": map[string]any{
				"loadSession": true,
			},
			"authMethods": []any{},
		})
	case "session/new":
		a.handleSessionNew(msg)
	case "session/load", "session/resume":
		a.handleSessionLoad(msg)
	case "session/set_model":
		a.handleSetConfig(msg, "modelId", "model")
	case "session/set_mode":
		a.handleSetConfig(msg, "modeId", "mode")
	case "session/set_config_option", "session/set_config":
		a.handleSetConfig(msg, "configId", "config")
	case "session/close":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		a.logEvent(map[string]any{"method": msg.Method, "account": a.name, "sessionId": p.SessionID})
		a.respond(msg.ID, map[string]any{})
	case "session/delete":
		if a.cfg.NoDelete {
			a.respondErr(msg.ID, -32601, "session/delete not supported", nil)
			return
		}
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		a.logEvent(map[string]any{"method": msg.Method, "account": a.name, "sessionId": p.SessionID})
		a.mu.Lock()
		delete(a.sessions, p.SessionID)
		a.mu.Unlock()
		if a.cfg.PersistSessions {
			_ = os.Remove(a.sessionPath(p.SessionID))
		}
		a.respond(msg.ID, map[string]any{})
	case "session/list":
		a.handleSessionList(msg)
	default:
		a.respondErr(msg.ID, -32601, "method not found: "+msg.Method, nil)
	}
}

func (a *agent) handleSessionNew(msg *rpcMessage) {
	var p struct {
		Cwd        string          `json:"cwd"`
		McpServers json.RawMessage `json:"mcpServers"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	a.logEvent(map[string]any{"method": "session/new", "account": a.name, "cwd": p.Cwd})
	if a.cfg.QuotaOnSessionNew {
		a.quotaError(msg.ID)
		return
	}
	id := "up_" + sanitize(a.name) + "_" + strconv.Itoa(os.Getpid()) + "_" + strconv.FormatUint(a.promptSeq.Add(1), 10) + "_" + randHex(4)
	s := &fakeSession{ID: id, Cwd: p.Cwd, Title: "fake session", Config: map[string]string{}}
	a.mu.Lock()
	a.sessions[id] = s
	a.mu.Unlock()
	a.persist(s)
	a.respond(msg.ID, map[string]any{"sessionId": id})
}

func (a *agent) handleSessionLoad(msg *rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		Cwd       string `json:"cwd"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	a.logEvent(map[string]any{"method": msg.Method, "account": a.name, "sessionId": p.SessionID})
	if a.cfg.QuotaOnLoad {
		a.quotaError(msg.ID)
		return
	}
	if a.cfg.LoadError {
		a.respondErr(msg.ID, -32000, "load failed", nil)
		return
	}
	s := a.getSession(p.SessionID)
	if s == nil {
		a.respondErr(msg.ID, -32000, "session not found: "+p.SessionID, nil)
		return
	}
	a.mu.Lock()
	cwd := s.Cwd
	history := append([]string(nil), s.History...)
	a.mu.Unlock()
	if cwd == "" {
		cwd = p.Cwd
	}
	if a.cfg.ReplayOnLoad {
		for _, h := range history {
			a.emitUpdate(p.SessionID, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "REPLAY:" + h},
			})
		}
	}
	a.respond(msg.ID, map[string]any{"sessionId": p.SessionID, "cwd": cwd})
}

func (a *agent) handleSetConfig(msg *rpcMessage, field, key string) {
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(msg.Params, &raw)
	var sid string
	_ = json.Unmarshal(raw["sessionId"], &sid)
	var val string
	if field == "configId" {
		var cid, valueStr string
		_ = json.Unmarshal(raw["configId"], &cid)
		if v, ok := raw["value"]; ok {
			if json.Unmarshal(v, &valueStr) != nil {
				valueStr = string(bytes.TrimSpace(v))
			}
		}
		val = cid + "=" + valueStr
	} else {
		_ = json.Unmarshal(raw[field], &val)
	}
	a.logEvent(map[string]any{"method": msg.Method, "account": a.name, "sessionId": sid, "value": val})
	if key == "model" && contains(a.cfg.UnsupportedModels, val) {
		a.respondErr(msg.ID, -32602, "unsupported model: "+val, nil)
		return
	}
	a.mu.Lock()
	if s := a.sessions[sid]; s != nil {
		if s.Config == nil {
			s.Config = map[string]string{}
		}
		s.Config[key] = val
		a.mu.Unlock()
		a.persist(s)
	} else {
		a.mu.Unlock()
		a.respondErr(msg.ID, -32000, "session not found: "+sid, nil)
		return
	}
	a.respond(msg.ID, map[string]any{})
}

func (a *agent) handleSessionList(msg *rpcMessage) {
	a.logEvent(map[string]any{"method": "session/list", "account": a.name})
	if a.cfg.NoList {
		a.respondErr(msg.ID, -32601, "session/list not supported", nil)
		return
	}
	a.mu.Lock()
	out := make([]map[string]any, 0, len(a.sessions))
	for _, s := range a.sessions {
		out = append(out, map[string]any{
			"sessionId": s.ID,
			"cwd":       s.Cwd,
			"title":     s.Title,
		})
	}
	a.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		return fmt.Sprint(out[i]["sessionId"]) < fmt.Sprint(out[j]["sessionId"])
	})
	a.respond(msg.ID, map[string]any{"sessions": out})
}

func (a *agent) handlePrompt(msg *rpcMessage) {
	var p struct {
		SessionID string          `json:"sessionId"`
		Prompt    json.RawMessage `json:"prompt"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	text := extractPromptText(p.Prompt)
	a.logEvent(map[string]any{"method": "session/prompt", "account": a.name, "sessionId": p.SessionID, "prompt": text})

	if a.cfg.EchoUserChunk {
		a.emitUpdate(p.SessionID, map[string]any{
			"sessionUpdate": "user_message_chunk",
			"content":       map[string]any{"type": "text", "text": "ECHO-USER-CHUNK:" + text},
		})
	}
	if a.cfg.QuotaOnPrompt {
		a.quotaError(msg.ID)
		return
	}
	if a.getSession(p.SessionID) == nil {
		a.respondErr(msg.ID, -32000, "session not found: "+p.SessionID, nil)
		return
	}

	if a.cfg.HandoffSleepMS > 0 && strings.HasPrefix(text, "You are continuing an interrupted session") {
		a.emitUpdate(p.SessionID, agentChunk("handoff working..."))
		ch := make(chan struct{})
		a.cancelMu.Lock()
		a.cancels[p.SessionID] = ch
		a.cancelMu.Unlock()
		timer := time.NewTimer(time.Duration(a.cfg.HandoffSleepMS) * time.Millisecond)
		select {
		case <-ch:
			timer.Stop()
			a.respond(msg.ID, map[string]any{"stopReason": "cancelled"})
			return
		case <-timer.C:
		}
		a.cancelMu.Lock()
		if cur, ok := a.cancels[p.SessionID]; ok && cur == ch {
			delete(a.cancels, p.SessionID)
		}
		a.cancelMu.Unlock()
	}

	switch {
	case a.cfg.QuotaMarkers && strings.Contains(text, "[quota]"):
		a.quotaError(msg.ID)
		return
	case a.cfg.QuotaMarkers && strings.Contains(text, "[quota-partial]"):
		partial := "partial output from " + a.name
		a.emitUpdate(p.SessionID, agentChunk(partial))
		a.recordHistory(p.SessionID, partial)
		a.quotaError(msg.ID)
		return
	case a.cfg.QuotaMarkers && strings.Contains(text, "[quota-tool]"):
		a.emitUpdate(p.SessionID, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "tool-1",
			"title":         "Edit file",
			"kind":          "edit",
			"status":        "in_progress",
		})
		a.quotaError(msg.ID)
		return
	case a.cfg.QuotaMarkers && strings.Contains(text, "[quota-tool-done]"):
		a.emitUpdate(p.SessionID, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "tool-1",
			"title":         "Run tests",
			"kind":          "execute",
			"status":        "in_progress",
		})
		a.emitUpdate(p.SessionID, map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "tool-1",
			"status":        "completed",
			"content": []any{map[string]any{
				"type": "content",
				"content": map[string]any{
					"type": "text",
					"text": strings.Repeat("LARGE-TOOL-OUTPUT ", 500),
				},
			}},
		})
		a.emitUpdate(p.SessionID, agentChunk("tool work finished on "+a.name))
		a.recordHistory(p.SessionID, "tool work finished on "+a.name)
		a.quotaError(msg.ID)
		return
	case strings.Contains(text, "[tool-ok]"):
		a.emitUpdate(p.SessionID, map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "tool-ok-1",
			"title":         "Read file",
			"kind":          "read",
			"status":        "pending",
		})
		a.emitUpdate(p.SessionID, map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "tool-ok-1",
			"status":        "completed",
			"content": []any{map[string]any{
				"type": "content",
				"content": map[string]any{
					"type": "text",
					"text": strings.Repeat("BIG-RESULT ", 1000),
				},
			}},
		})
	case strings.Contains(text, "[plan]"):
		a.emitUpdate(p.SessionID, map[string]any{
			"sessionUpdate": "plan",
			"entries": []any{
				map[string]any{"content": "First step", "status": "pending", "priority": "high"},
				map[string]any{"content": "Finished step", "status": "completed", "priority": "low"},
			},
		})
	case strings.Contains(text, "[perm]"):
		allowed := a.requestPermission(p.SessionID, msg.ID)
		reply := "permission-denied"
		if allowed {
			reply = "permission-allowed"
		}
		a.emitUpdate(p.SessionID, agentChunk(reply))
		a.recordHistory(p.SessionID, reply)
		a.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
		return
	case strings.Contains(text, "[sleep:"):
		ms := parseSleepMS(text)
		if strings.Contains(text, "[stream]") {
			a.emitUpdate(p.SessionID, agentChunk("working..."))
		}
		ch := make(chan struct{})
		a.cancelMu.Lock()
		a.cancels[p.SessionID] = ch
		a.cancelMu.Unlock()
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		select {
		case <-ch:
			timer.Stop()
			a.respond(msg.ID, map[string]any{"stopReason": "cancelled"})
			return
		case <-timer.C:
		}
		a.cancelMu.Lock()
		if cur, ok := a.cancels[p.SessionID]; ok && cur == ch {
			delete(a.cancels, p.SessionID)
		}
		a.cancelMu.Unlock()
		reply := "slept[" + a.name + "]"
		a.emitUpdate(p.SessionID, agentChunk(reply))
		a.recordHistory(p.SessionID, reply)
		a.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
		return
	}

	var response string
	if strings.HasPrefix(text, "You are continuing an interrupted session") {
		response = "continued from " + a.name
	} else {
		response = "reply from " + a.name + ": " + shorten(text, 120)
	}
	// Stream the response in two chunks.
	mid := len(response) / 2
	if mid > 0 {
		a.emitUpdate(p.SessionID, agentChunk(response[:mid]))
		a.emitUpdate(p.SessionID, agentChunk(response[mid:]))
	} else {
		a.emitUpdate(p.SessionID, agentChunk(response))
	}
	a.recordHistory(p.SessionID, response)
	a.respond(msg.ID, map[string]any{"stopReason": "end_turn"})
}

func (a *agent) requestPermission(sessionID string, promptID json.RawMessage) bool {
	id := "fake-rev-" + strconv.FormatUint(a.revSeq.Add(1), 10)
	key := strconv.Quote(id)
	ch := make(chan reverseResponse, 1)
	a.revMu.Lock()
	a.revPending[key] = ch
	a.revMu.Unlock()
	params := map[string]any{
		"sessionId": sessionID,
		"toolCall": map[string]any{
			"toolCallId": "perm-tool-1",
			"title":      "Run risky command",
			"kind":       "execute",
			"status":     "pending",
		},
		"options": []any{
			map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
			map[string]any{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
		},
	}
	a.writeRaw(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "session/request_permission",
		"params":  params,
	})
	select {
	case resp := <-ch:
		if len(resp.Error) > 0 && !bytes.Equal(bytes.TrimSpace(resp.Error), []byte("null")) {
			return false
		}
		var out struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		if json.Unmarshal(resp.Result, &out) == nil {
			return out.Outcome.OptionID == "allow"
		}
		return false
	case <-time.After(10 * time.Second):
		return false
	}
}

func parseSleepMS(text string) int {
	i := strings.Index(text, "[sleep:")
	if i < 0 {
		return 100
	}
	rest := text[i+len("[sleep:"):]
	j := strings.Index(rest, "]")
	if j < 0 {
		return 100
	}
	n, err := strconv.Atoi(strings.TrimSpace(rest[:j]))
	if err != nil || n < 0 {
		return 100
	}
	return n
}

func (a *agent) quotaError(id json.RawMessage) {
	a.writeRaw(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"error": map[string]any{
			"code":    -32000,
			"message": "RESOURCE_EXHAUSTED: quota exceeded for account " + a.name,
			"data":    map[string]any{"status": 429, "reason": "RESOURCE_EXHAUSTED"},
		},
	})
}

func agentChunk(text string) map[string]any {
	return map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": text},
	}
}

func (a *agent) emitUpdate(sessionID string, update map[string]any) {
	a.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func (a *agent) notify(method string, params any) {
	a.writeRaw(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (a *agent) respond(id json.RawMessage, result any) {
	a.writeRaw(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"result":  result,
	})
}

func (a *agent) respondErr(id json.RawMessage, code int, message string, data any) {
	errObj := map[string]any{"code": code, "message": message}
	if data != nil {
		errObj["data"] = data
	}
	a.writeRaw(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"error":   errObj,
	})
}

func (a *agent) writeRaw(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	b = append(b, '\n')
	a.outMu.Lock()
	_, _ = a.stdout.Write(b)
	_ = a.stdout.Flush()
	a.outMu.Unlock()
}

func (a *agent) logEvent(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	b = append(b, '\n')
	a.logMu.Lock()
	f, err := os.OpenFile(filepath.Join(a.home, "fake-agy.log.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.Write(b)
		_ = f.Close()
	}
	a.logMu.Unlock()
}

func (a *agent) recordHistory(sessionID, text string) {
	a.mu.Lock()
	if s := a.sessions[sessionID]; s != nil {
		s.History = append(s.History, text)
	} else {
		a.mu.Unlock()
		return
	}
	s := a.sessions[sessionID]
	a.mu.Unlock()
	a.persist(s)
}

func (a *agent) getSession(id string) *fakeSession {
	a.mu.Lock()
	s := a.sessions[id]
	a.mu.Unlock()
	if s != nil {
		return s
	}
	if a.cfg.PersistSessions {
		data, err := os.ReadFile(a.sessionPath(id))
		if err == nil {
			var loaded fakeSession
			if json.Unmarshal(data, &loaded) == nil && loaded.ID != "" {
				a.mu.Lock()
				a.sessions[loaded.ID] = &loaded
				a.mu.Unlock()
				return &loaded
			}
		}
	}
	return nil
}

func (a *agent) persist(s *fakeSession) {
	if !a.cfg.PersistSessions || s == nil {
		return
	}
	dir := filepath.Join(a.home, ".fake-agy-sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	data, err := json.Marshal(s)
	if err != nil {
		return
	}
	_ = os.WriteFile(a.sessionPath(s.ID), data, 0o600)
}

func (a *agent) sessionPath(id string) string {
	return filepath.Join(a.home, ".fake-agy-sessions", sanitize(id)+".json")
}

func (a *agent) loadPersistedSessions() {
	dir := filepath.Join(a.home, ".fake-agy-sessions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var s fakeSession
		if json.Unmarshal(data, &s) == nil && s.ID != "" {
			a.sessions[s.ID] = &s
		}
	}
}

func extractPromptText(raw json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" || b.Type == "" {
			parts = append(parts, b.Text)
		} else {
			parts = append(parts, "["+b.Type+"]")
		}
	}
	return strings.Join(parts, "\n")
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func shorten(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "x"
	}
	return b.String()
}

func randHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "0000"
	}
	return hex.EncodeToString(buf)
}
