package journal

import (
	"encoding/json"
	"strings"
	"testing"
)

func promptJSON(text string) json.RawMessage {
	b, _ := json.Marshal([]map[string]any{{"type": "text", "text": text}})
	return b
}

func updateJSON(update map[string]any) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"sessionId": "sess_x",
		"update":    update,
	})
	return b
}

func TestExtractUserPrompt(t *testing.T) {
	raw, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": "hello"},
		{"type": "image", "mimeType": "image/png", "data": "AAAA"},
		{"type": "resource_link", "name": "file.txt", "uri": "file:///tmp/file.txt"},
	})
	got := ExtractUserPrompt(raw)
	if !strings.Contains(got, "hello") || !strings.Contains(got, "image attachment: image/png") {
		t.Fatalf("unexpected prompt extraction: %q", got)
	}
	if strings.Contains(got, "AAAA") {
		t.Fatalf("inline data leaked into extraction: %q", got)
	}
	if !strings.Contains(got, "file.txt") {
		t.Fatalf("resource link missing: %q", got)
	}
}

func TestJournalAndCapsule(t *testing.T) {
	j := New()
	j.BeginTurn(promptJSON("fix the failing test"))
	j.ObserveUpdate(updateJSON(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "I found the bug in "},
	}))
	j.ObserveUpdate(updateJSON(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "t1",
		"title":         "Run tests",
		"kind":          "execute",
		"status":        "in_progress",
	}))
	j.ObserveUpdate(updateJSON(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "t1",
		"status":        "completed",
		"content": []map[string]any{{
			"type": "content",
			"content": map[string]any{
				"type": "text",
				"text": strings.Repeat("HUGE-TOOL-PAYLOAD ", 2000),
			},
		}},
	}))
	j.ObserveUpdate(updateJSON(map[string]any{
		"sessionUpdate": "plan",
		"entries": []map[string]any{
			{"content": "Step one", "status": "completed", "priority": "high"},
			{"content": "Step two", "status": "pending", "priority": "high"},
		},
	}))
	j.ObserveUpdate(updateJSON(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "the assertion"},
	}))

	if !j.HasProgress() || !j.HasCurrentToolActivity() {
		t.Fatal("expected progress and tool activity")
	}

	j.FinishTurn("end_turn", false)
	j.BeginTurn(promptJSON("now add a regression test"))
	j.ObserveUpdate(updateJSON(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "writing test"},
	}))

	const budget = 300
	cap := j.BuildCapsule(CapsuleOptions{BudgetTokens: budget, HotTailTurns: 1, ColdPath: "/cold/sess_x/gen-2.json"})
	if len(cap.Text) > budget*4 {
		t.Fatalf("capsule length %d exceeds budget bytes %d", len(cap.Text), budget*4)
	}
	for _, want := range []string{
		"now add a regression test",
		"Step two",
		"Run tests",
		"completed",
		"/cold/sess_x/gen-2.json",
	} {
		if !strings.Contains(cap.Text, want) {
			t.Errorf("capsule missing %q:\n%s", want, cap.Text)
		}
	}
	if strings.Contains(cap.Text, "Step one") {
		t.Errorf("completed plan step should be omitted:\n%s", cap.Text)
	}
	if strings.Contains(cap.Text, "HUGE-TOOL-PAYLOAD") {
		t.Errorf("raw tool payload leaked into capsule:\n%s", cap.Text)
	}
	if !strings.Contains(cap.Text, "writing test") || !strings.Contains(cap.Text, "I found the bug in") {
		t.Errorf("capsule missing progress text:\n%s", cap.Text)
	}
	if cap.EstimatedTokens > budget {
		t.Fatalf("estimated tokens %d > budget %d", cap.EstimatedTokens, budget)
	}

	snap := string(j.Snapshot())
	if !strings.Contains(snap, "fix the failing test") || !strings.Contains(snap, "now add a regression test") {
		t.Fatalf("snapshot missing turns: %s", snap)
	}
}

func TestCapsulePendingToolMarkedUncertain(t *testing.T) {
	j := New()
	j.BeginTurn(promptJSON("edit file"))
	j.ObserveUpdate(updateJSON(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "t1",
		"title":         "Write patch",
		"kind":          "edit",
		"status":        "in_progress",
	}))
	cap := j.BuildCapsule(CapsuleOptions{BudgetTokens: 500, HotTailTurns: 1})
	if !strings.Contains(cap.Text, "uncertain") {
		t.Fatalf("in_progress tool not marked uncertain:\n%s", cap.Text)
	}
}
