package failure

import (
	"encoding/json"
	"testing"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
)

func rawErr(code int, message string, data any) json.RawMessage {
	return acp.ErrorObject(code, message, data)
}

func TestClassifyQuota(t *testing.T) {
	cases := []json.RawMessage{
		rawErr(-32000, "RESOURCE_EXHAUSTED: quota exceeded", nil),
		rawErr(-32000, "rate limit reached", map[string]any{"status": 429}),
		rawErr(429, "too many requests", nil),
		rawErr(-32000, "something", map[string]any{"error": map[string]any{"http_status": "TOO_MANY_REQUESTS"}}),
		rawErr(-32000, "usage limit reached", map[string]any{"reason": "RATE_LIMIT"}),
	}
	for i, c := range cases {
		if got := ClassifyRawError(c); got != Quota {
			t.Errorf("case %d: got %s, want quota (%s)", i, got, c)
		}
	}
}

func TestClassifyAuth(t *testing.T) {
	cases := []json.RawMessage{
		rawErr(401, "unauthorized", nil),
		rawErr(-32000, "permission denied", map[string]any{"status": 403}),
		rawErr(-32000, "not signed in", nil),
		rawErr(-32000, "license required", nil),
		rawErr(-32000, "invalid token", map[string]any{"reason": "UNAUTHENTICATED"}),
	}
	for i, c := range cases {
		if got := ClassifyRawError(c); got != Auth {
			t.Errorf("case %d: got %s, want auth (%s)", i, got, c)
		}
	}
}

func TestClassifyGeneric(t *testing.T) {
	cases := []json.RawMessage{
		rawErr(-32602, "invalid params", nil),
		rawErr(-32601, "method not found", nil),
		rawErr(-32000, "internal error", map[string]any{"status": 500}),
		rawErr(-32000, "port 4290 refused", nil),
		rawErr(-32000, "something failed", nil),
	}
	for i, c := range cases {
		if got := ClassifyRawError(c); got != Generic {
			t.Errorf("case %d: got %s, want generic (%s)", i, got, c)
		}
	}
}

func TestHasWord(t *testing.T) {
	if HasWord(`{"status":429}`, "429") != true {
		t.Fatal("expected 429 match")
	}
	if HasWord("err 4290 happened", "429") {
		t.Fatal("must not match longer number")
	}
	if HasWord("429", "429") != true {
		t.Fatal("boundary match failed")
	}
}
