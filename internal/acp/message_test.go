package acp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseMessageIsRequestNotificationResponse(t *testing.T) {
	req, err := ParseMessage([]byte(`{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":"s","prompt":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !req.IsRequest() || req.IsNotification() || req.IsResponse() || req.Method != "session/prompt" {
		t.Fatalf("bad request classification: %+v", req)
	}
	notif, _ := ParseMessage([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{}}`))
	if !notif.IsNotification() || notif.IsRequest() {
		t.Fatalf("bad notification classification")
	}
	resp, _ := ParseMessage([]byte(`{"jsonrpc":"2.0","id":"x","result":{}}`))
	if !resp.IsResponse() || resp.IsRequest() {
		t.Fatalf("bad response classification")
	}
	// Unknown fields and params details are preserved.
	raw, err := req.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"prompt":[]`) || !strings.Contains(string(raw), `"jsonrpc":"2.0"`) {
		t.Fatalf("raw lost fields: %s", raw)
	}
}

func TestSessionIDRewrites(t *testing.T) {
	params := json.RawMessage(`{"sessionId":"up_1","prompt":[{"type":"text","text":"hi"}],"extra":{"a":1}}`)
	with, err := WithSessionID(params, "pub_1")
	if err != nil {
		t.Fatal(err)
	}
	sid, ok := SessionID(with)
	if !ok || sid != "pub_1" {
		t.Fatalf("SessionID after rewrite = %q, %v (%s)", sid, ok, with)
	}
	// WithSessionID replaces existing value.
	if !strings.Contains(string(with), `"extra":{"a":1}`) {
		t.Fatalf("WithSessionID lost fields: %s", with)
	}
	clean, err := WithoutSessionID(with)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(clean), "sessionId") {
		t.Fatalf("WithoutSessionID left sessionId: %s", clean)
	}
	if !strings.Contains(string(clean), `"extra":{"a":1}`) {
		t.Fatalf("WithoutSessionID lost fields: %s", clean)
	}
}

func TestReplaceResultSessionID(t *testing.T) {
	result := json.RawMessage(`{"sessionId":"up_9","modes":{"availableModes":[]}}`)
	out, upstream, err := ReplaceResultSessionID(result, "sess_public")
	if err != nil {
		t.Fatal(err)
	}
	if upstream != "up_9" {
		t.Fatalf("upstream = %q", upstream)
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	if obj["sessionId"] != "sess_public" {
		t.Fatalf("rewritten result = %s", out)
	}
	if _, ok := obj["modes"]; !ok {
		t.Fatalf("rewritten result lost fields: %s", out)
	}
	if _, _, err := ReplaceResultSessionID(json.RawMessage(`{}`), "s"); err == nil {
		t.Fatal("expected error for result without sessionId")
	}
}

func TestForwardResponseErrorPreservation(t *testing.T) {
	rawErr := json.RawMessage(`{"code":-32000,"message":"quota","data":{"status":429}}`)
	out := ForwardResponse(json.RawMessage(`1`), json.RawMessage(`{"ok":true}`), rawErr)
	obj, _ := json.Marshal(out.Raw["error"])
	if !strings.Contains(string(obj), "RESOURCE") && !strings.Contains(string(obj), "429") {
		t.Fatalf("error not preserved: %s", obj)
	}
	if _, ok := out.Raw["result"]; ok {
		t.Fatal("error response must not include result")
	}
}

func TestFrameReaderLimits(t *testing.T) {
	rd := NewReader(strings.NewReader("{\"a\":1}\n\n{\"b\":2}\n"), 16)
	line, err := rd.Read()
	if err != nil || string(line) != `{"a":1}` {
		t.Fatalf("Read = %q, %v", line, err)
	}
	line, err = rd.Read()
	if err != nil || string(line) != `{"b":2}` {
		t.Fatalf("Read = %q, %v", line, err)
	}
	if _, err := rd.Read(); err == nil {
		t.Fatal("expected EOF")
	}

	big := NewReader(strings.NewReader(strings.Repeat("x", 32)+"\n"), 16)
	if _, err := big.Read(); err == nil {
		t.Fatal("expected size limit error")
	}
}
