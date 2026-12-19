// Package acp contains the small amount of JSON-RPC/ACP plumbing needed by a
// transparent proxy. Messages keep arbitrary unknown fields intact.
package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// JSON-RPC error codes used by the proxy itself.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
	CodeServerError    = -32000
	CodeSessionUnknown = -32002
)

// Message is a bidirectional ACP JSON-RPC message. Raw preserves every field
// so methods and payload extensions the proxy does not understand pass through.
type Message struct {
	Raw      map[string]json.RawMessage
	ID       json.RawMessage
	Method   string
	Params   json.RawMessage
	Result   json.RawMessage
	Error    json.RawMessage
	Original []byte
}

// ParseMessage parses one JSON-RPC object.
func ParseMessage(line []byte) (*Message, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil, errors.New("empty ACP message")
	}
	raw := map[string]json.RawMessage{}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse ACP JSON: %w", err)
	}
	if raw == nil {
		return nil, errors.New("ACP message is not a JSON object")
	}
	m := &Message{Raw: raw, Original: append([]byte(nil), trimmed...)}
	if v, ok := raw["id"]; ok {
		m.ID = cloneRaw(v)
	}
	if v, ok := raw["method"]; ok {
		if err := json.Unmarshal(v, &m.Method); err != nil {
			return nil, fmt.Errorf("decode method: %w", err)
		}
	}
	m.Params = cloneRaw(raw["params"])
	m.Result = cloneRaw(raw["result"])
	m.Error = cloneRaw(raw["error"])
	return m, nil
}

func cloneRaw(v json.RawMessage) json.RawMessage {
	if len(v) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), v...)
}

func (m *Message) HasID() bool {
	id := bytes.TrimSpace(m.ID)
	return len(id) > 0 && !bytes.Equal(id, []byte("null"))
}

func (m *Message) IsRequest() bool      { return m.Method != "" && m.HasID() }
func (m *Message) IsNotification() bool { return m.Method != "" && !m.HasID() }
func (m *Message) IsResponse() bool     { return m.Method == "" && m.HasID() }

// IDKey returns a map key for a JSON-RPC id without changing its wire form.
func IDKey(id json.RawMessage) string {
	return string(bytes.TrimSpace(id))
}

// Bytes marshals the full Raw object. IDs and params must be applied to Raw
// using the constructors/helpers below (or via Clone).
func (m *Message) Bytes() ([]byte, error) {
	if m.Raw == nil {
		return nil, errors.New("message has no raw object")
	}
	return json.Marshal(m.Raw)
}

func (m *Message) clone() *Message {
	out := &Message{Raw: make(map[string]json.RawMessage, len(m.Raw)+1)}
	for k, v := range m.Raw {
		out.Raw[k] = cloneRaw(v)
	}
	return out
}

// ForwardWithSessionID returns a copy whose top-level params.sessionId is replaced.
func (m *Message) ForwardWithSessionID(publicID string) (*Message, error) {
	if len(m.Params) == 0 || publicID == "" {
		return m, nil
	}
	params, ok, err := rewriteSessionID(m.Params, publicID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return m, nil
	}
	out := m.clone()
	out.Raw["params"] = params
	out.Params = cloneRaw(params)
	out.ID = cloneRaw(out.Raw["id"])
	return out, nil
}

// ForwardWithID returns a copy with a replaced JSON-RPC id.
func (m *Message) ForwardWithID(id any) *Message {
	out := m.clone()
	out.Raw["id"] = marshalValue(id)
	return out
}

// ForwardResponse returns a copy with the original client id and the raw
// result or error from an upstream response.
func ForwardResponse(id json.RawMessage, result, rawErr json.RawMessage) *Message {
	out := &Message{Raw: map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"id":      cloneRaw(id),
	}}
	if len(rawErr) > 0 && !bytes.Equal(bytes.TrimSpace(rawErr), []byte("null")) {
		out.Raw["error"] = cloneRaw(rawErr)
	} else if len(result) > 0 {
		out.Raw["result"] = cloneRaw(result)
	} else {
		out.Raw["result"] = json.RawMessage(`{}`)
	}
	return out
}

// NewRequest builds a request with a proxy-chosen id.
func NewRequest(id uint64, method string, params json.RawMessage) *Message {
	raw := map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"id":      json.RawMessage(strconv.FormatUint(id, 10)),
		"method":  marshalValue(method),
	}
	if len(params) > 0 {
		raw["params"] = cloneRaw(params)
	}
	return &Message{Raw: raw}
}

// NewNotification builds a notification.
func NewNotification(method string, params json.RawMessage) *Message {
	raw := map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"method":  marshalValue(method),
	}
	if len(params) > 0 {
		raw["params"] = cloneRaw(params)
	}
	return &Message{Raw: raw}
}

// NewResultResponse builds a success response.
func NewResultResponse(id json.RawMessage, result json.RawMessage) *Message {
	return ForwardResponse(id, result, nil)
}

// NewErrorResponse builds an error response.
func NewErrorResponse(id json.RawMessage, code int, message string, data any) *Message {
	errObj := map[string]any{"code": code, "message": message}
	if data != nil {
		errObj["data"] = data
	}
	return &Message{Raw: map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"id":      cloneRaw(id),
		"error":   marshalValue(errObj),
	}}
}

// NewErrorRaw builds an error response retaining an upstream error object.
func NewErrorRaw(id json.RawMessage, rawErr json.RawMessage) *Message {
	out := &Message{Raw: map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"id":      cloneRaw(id),
	}}
	if len(rawErr) > 0 {
		out.Raw["error"] = cloneRaw(rawErr)
	} else {
		out.Raw["error"] = marshalValue(map[string]any{"code": CodeInternalError, "message": "unknown upstream error"})
	}
	return out
}

// RPCError is a decoded JSON-RPC error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
	Raw     json.RawMessage `json:"-"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Message == "" {
		return fmt.Sprintf("json-rpc error %d", e.Code)
	}
	return fmt.Sprintf("%s (code %d)", e.Message, e.Code)
}

// ParseRPCError decodes an error object while preserving its raw representation.
func ParseRPCError(raw json.RawMessage) *RPCError {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var tmp struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal(trimmed, &tmp) != nil {
		return &RPCError{Code: CodeServerError, Message: string(trimmed), Raw: cloneRaw(trimmed)}
	}
	code := CodeServerError
	var c int
	if json.Unmarshal(tmp.Code, &c) == nil {
		code = c
	} else {
		var cs string
		if json.Unmarshal(tmp.Code, &cs) == nil {
			if n, err := strconv.Atoi(cs); err == nil {
				code = n
			}
		}
	}
	return &RPCError{Code: code, Message: tmp.Message, Data: cloneRaw(tmp.Data), Raw: cloneRaw(trimmed)}
}

// ErrorObject builds a raw error object.
func ErrorObject(code int, message string, data any) json.RawMessage {
	return marshalValue(NewErrorResponse(nil, code, message, data).Raw["error"])
}

// SessionID returns params.sessionId when it is a string.
func SessionID(params json.RawMessage) (string, bool) {
	if len(params) == 0 {
		return "", false
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) != nil || p.SessionID == "" {
		return "", false
	}
	return p.SessionID, true
}

// WithSessionID replaces params.sessionId while preserving other params.
func WithSessionID(params json.RawMessage, sessionID string) (json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(params)) > 0 && !bytes.Equal(bytes.TrimSpace(params), []byte("null")) {
		if err := json.Unmarshal(params, &obj); err != nil {
			return nil, fmt.Errorf("params is not an object: %w", err)
		}
	}
	obj["sessionId"] = marshalValue(sessionID)
	return json.Marshal(obj)
}

func rewriteSessionID(params json.RawMessage, sessionID string) (json.RawMessage, bool, error) {
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal(params, &obj); err != nil {
		return nil, false, fmt.Errorf("params is not an object: %w", err)
	}
	if _, ok := obj["sessionId"]; !ok {
		return nil, false, nil
	}
	obj["sessionId"] = marshalValue(sessionID)
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// WithoutSessionID returns params with sessionId removed (used for persisted
// session configuration operations).
func WithoutSessionID(params json.RawMessage) (json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(params)) > 0 && !bytes.Equal(bytes.TrimSpace(params), []byte("null")) {
		if err := json.Unmarshal(params, &obj); err != nil {
			return nil, err
		}
	}
	delete(obj, "sessionId")
	return json.Marshal(obj)
}

// ParamsWithSessionID builds params from arbitrary fields plus sessionId.
func ParamsWithSessionID(sessionID string, fields map[string]any) (json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	for k, v := range fields {
		obj[k] = marshalValue(v)
	}
	if sessionID != "" {
		obj["sessionId"] = marshalValue(sessionID)
	}
	return json.Marshal(obj)
}

// ReplaceResultSessionID rewrites result.sessionId to publicID, returning the
// upstream session id extracted from the original result.
func ReplaceResultSessionID(result json.RawMessage, publicID string) (json.RawMessage, string, error) {
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal(result, &obj); err != nil {
		return nil, "", fmt.Errorf("decode session result: %w", err)
	}
	var upstream string
	if raw, ok := obj["sessionId"]; ok {
		if err := json.Unmarshal(raw, &upstream); err != nil || upstream == "" {
			return nil, "", errors.New("upstream result has an invalid sessionId")
		}
	} else {
		return nil, "", errors.New("upstream result has no sessionId")
	}
	obj["sessionId"] = marshalValue(publicID)
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, "", err
	}
	return out, upstream, nil
}

// ResultHasSession reports whether a result carries a string sessionId.
func ResultSessionID(result json.RawMessage) string {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(result, &p)
	return p.SessionID
}

func marshalValue(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// MustRaw marshals v, panicking only on programmer error.
func MustRaw(v any) json.RawMessage {
	if raw, ok := v.(json.RawMessage); ok {
		return cloneRaw(raw)
	}
	return marshalValue(v)
}
