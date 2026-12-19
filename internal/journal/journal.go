// Package journal extracts compact, migration-oriented state from ACP session
// traffic. It never calls a model and never stores base64 media or raw tool I/O.
package journal

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	maxCompletedTurns = 100
	maxAssistantBytes = 64 * 1024
	maxPlanItems      = 50
)

type PlanStep struct {
	Content  string `json:"content"`
	Status   string `json:"status,omitempty"`
	Priority string `json:"priority,omitempty"`
}

type ToolState struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Status string `json:"status,omitempty"`
	Note   string `json:"note,omitempty"`
}

// Turn is one user prompt and the observable agent progress associated with it.
type Turn struct {
	User       string                `json:"user"`
	Assistant  string                `json:"assistant,omitempty"`
	Tools      map[string]*ToolState `json:"tools,omitempty"`
	ToolOrder  []string              `json:"tool_order,omitempty"`
	Complete   bool                  `json:"complete,omitempty"`
	Failed     bool                  `json:"failed,omitempty"`
	StopReason string                `json:"stop_reason,omitempty"`
}

func (t *Turn) HasToolActivity() bool {
	return t != nil && len(t.ToolOrder) > 0
}

func (t *Turn) hasProgress() bool {
	return t != nil && (strings.TrimSpace(t.Assistant) != "" || len(t.ToolOrder) > 0)
}

// Journal is safe for concurrent updates from a worker reader and a prompt
// goroutine (for example, during migration).
type Journal struct {
	mu        sync.Mutex
	completed []*Turn
	current   *Turn
	plan      []PlanStep
}

func New() *Journal { return &Journal{} }

// BeginTurn records the user request and starts collecting progress.
func (j *Journal) BeginTurn(promptRaw json.RawMessage) {
	user := ExtractUserPrompt(promptRaw)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.current = &Turn{User: user, Tools: map[string]*ToolState{}}
}

// FinishTurn moves the active turn into completed history. It is idempotent.
func (j *Journal) FinishTurn(stopReason string, failed bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.current == nil {
		return
	}
	j.current.Complete = !failed
	j.current.Failed = failed
	j.current.StopReason = stopReason
	j.completed = append(j.completed, j.current)
	j.current = nil
	if len(j.completed) > maxCompletedTurns {
		j.completed = append([]*Turn(nil), j.completed[len(j.completed)-maxCompletedTurns:]...)
	}
}

// CancelTurn drops an empty current turn (used when request validation fails
// before anything was sent upstream).
func (j *Journal) CancelTurn() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.current = nil
}

// ObserveUpdate consumes a session/update params object. Unknown update kinds
// are ignored safely.
func (j *Journal) ObserveUpdate(params json.RawMessage) {
	var p struct {
		Update struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
			ToolCallID    string          `json:"toolCallId"`
			Title         string          `json:"title"`
			Kind          string          `json:"kind"`
			Status        string          `json:"status"`
			Entries       []PlanStep      `json:"entries"`
		} `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	u := p.Update
	j.mu.Lock()
	defer j.mu.Unlock()
	switch u.SessionUpdate {
	case "agent_message_chunk":
		text := contentText(u.Content)
		if j.current != nil && text != "" {
			j.current.Assistant = appendCapped(j.current.Assistant, text, maxAssistantBytes)
		}
	case "tool_call", "tool_call_update":
		if j.current == nil || u.ToolCallID == "" {
			return
		}
		t := j.current.Tools[u.ToolCallID]
		if t == nil {
			t = &ToolState{ID: u.ToolCallID}
			j.current.Tools[u.ToolCallID] = t
			j.current.ToolOrder = append(j.current.ToolOrder, u.ToolCallID)
		}
		if u.Title != "" {
			t.Title = u.Title
		}
		if u.Kind != "" {
			t.Kind = u.Kind
		}
		if u.Status != "" {
			t.Status = u.Status
		}
		if note := toolNote(u.Content); note != "" {
			t.Note = note
		}
	case "plan":
		if len(u.Entries) > 0 {
			j.plan = append([]PlanStep(nil), u.Entries...)
			if len(j.plan) > maxPlanItems {
				j.plan = j.plan[:maxPlanItems]
			}
		}
	}
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &content) == nil && content.Type == "text" {
		return content.Text
	}
	var arr []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		var b strings.Builder
		for _, c := range arr {
			switch c.Type {
			case "content":
				if c.Content.Type == "text" {
					b.WriteString(c.Content.Text)
				}
			case "text":
				b.WriteString(c.Text)
			}
		}
		return b.String()
	}
	return ""
}

func toolNote(raw json.RawMessage) string {
	// Tool content can include full file text or patches. Only keep a tiny
	// error-oriented note when the tool reports one, never the payload.
	text := strings.TrimSpace(contentText(raw))
	if text == "" {
		return ""
	}
	if len(text) > 240 {
		text = truncateBytes(text, 240)
	}
	return text
}

func appendCapped(existing, add string, max int) string {
	if add == "" {
		return existing
	}
	if len(existing)+len(add) <= max {
		return existing + add
	}
	combined := existing + add
	half := max / 2
	head := truncateBytes(combined, half)
	tail := truncateTail(combined, half)
	return head + "\n...\n" + tail
}

// ExtractUserPrompt turns ACP prompt content blocks into text without carrying
// inline binary data. Attachments become short placeholders.
func ExtractUserPrompt(promptRaw json.RawMessage) string {
	var blocks []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Name     string `json:"name"`
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
		Data     string `json:"data"`
		Resource *struct {
			URI      string `json:"uri"`
			MimeType string `json:"mimeType"`
			Text     string `json:"text"`
		} `json:"resource"`
	}
	if json.Unmarshal(promptRaw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case "resource_link":
			label := b.Name
			if label == "" {
				label = b.URI
			}
			parts = append(parts, fmt.Sprintf("[resource: %s (%s)]", label, b.URI))
		case "resource":
			if b.Resource != nil {
				if b.Resource.Text != "" && len(b.Resource.Text) <= 4000 {
					parts = append(parts, b.Resource.Text)
				} else {
					mime := b.Resource.MimeType
					if mime == "" {
						mime = "resource"
					}
					parts = append(parts, fmt.Sprintf("[resource attachment: %s, %s]", mime, b.Resource.URI))
				}
			}
		case "image", "audio":
			mime := b.MimeType
			if mime == "" {
				mime = b.Type
			}
			parts = append(parts, fmt.Sprintf("[%s attachment: %s]", b.Type, mime))
		default:
			if b.Type != "" {
				parts = append(parts, fmt.Sprintf("[%s content]", b.Type))
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// HasCurrentToolActivity reports whether a tool has been observed in the
// active turn. This gates the strict migration mode.
func (j *Journal) HasCurrentToolActivity() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.current.HasToolActivity()
}

// HasProgress reports whether anything beyond the current user request exists.
// A false result with no completed turns means a failed prompt can be retried
// verbatim without a handoff capsule.
func (j *Journal) HasProgress() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.completed) > 0 {
		return true
	}
	return j.current.hasProgress()
}

// Snapshot returns a copy of the observable journal for cold storage.
func (j *Journal) Snapshot() []byte {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := struct {
		Plan      []PlanStep `json:"plan,omitempty"`
		Completed []*Turn    `json:"completed,omitempty"`
		Current   *Turn      `json:"current,omitempty"`
	}{Plan: append([]PlanStep(nil), j.plan...), Completed: cloneTurns(j.completed), Current: cloneTurn(j.current)}
	b, _ := json.MarshalIndent(s, "", "  ")
	return b
}

func cloneTurns(in []*Turn) []*Turn {
	out := make([]*Turn, 0, len(in))
	for _, t := range in {
		out = append(out, cloneTurn(t))
	}
	return out
}

func cloneTurn(t *Turn) *Turn {
	if t == nil {
		return nil
	}
	cp := *t
	cp.Tools = map[string]*ToolState{}
	for k, v := range t.Tools {
		vc := *v
		cp.Tools[k] = &vc
	}
	cp.ToolOrder = append([]string(nil), t.ToolOrder...)
	return &cp
}

// CapsuleOptions controls deterministic continuation-context extraction.
type CapsuleOptions struct {
	BudgetTokens int
	HotTailTurns int
	ColdPath     string
}

// Capsule is the bounded context used for a synthetic recovery prompt.
type Capsule struct {
	Text            string
	EstimatedTokens int
	Truncated       bool
}

// BuildCapsule deterministically packs the highest-value state into a token
// budget. Token counts are approximated as four bytes per token; the capsule
// never exceeds the byte budget derived from that approximation.
func (j *Journal) BuildCapsule(opt CapsuleOptions) Capsule {
	j.mu.Lock()
	defer j.mu.Unlock()
	if opt.BudgetTokens <= 0 {
		opt.BudgetTokens = 2000
	}
	if opt.HotTailTurns < 0 {
		opt.HotTailTurns = 0
	}
	charBudget := opt.BudgetTokens * 4
	if charBudget < 120 {
		charBudget = 120
	}
	w := &capsuleWriter{limit: charBudget}
	w.addRaw("# Continuation state\n")

	// 1. The active user request is the most important piece of context.
	if j.current != nil {
		w.addSection("Current request", clipMiddle(normalizeSpace(j.current.User), clamp(charBudget/3, 600, 4000)))
	}
	// 2. Pending plan entries.
	if pending := filterPlan(j.plan); len(pending) > 0 {
		var b strings.Builder
		for _, p := range pending {
			fmt.Fprintf(&b, "- [%s] %s\n", statusOr(p.Status, "pending"), normalizeSpace(p.Content))
		}
		w.addSection("Current plan (unfinished)", clipMiddle(b.String(), 1400))
	}
	// 3. Progress in the interrupted turn, including completed and uncertain tools.
	if j.current != nil && j.current.hasProgress() {
		var b strings.Builder
		if len(j.current.ToolOrder) > 0 {
			b.WriteString("Tool activity already observed (do not repeat completed actions):\n")
			count := 0
			for _, id := range j.current.ToolOrder {
				t := j.current.Tools[id]
				if t == nil {
					continue
				}
				if count >= 10 {
					b.WriteString("- ... more tools omitted; see cold transcript\n")
					break
				}
				label := t.Title
				if label == "" {
					label = t.Kind
				}
				if label == "" {
					label = t.ID
				}
				status := statusOr(t.Status, "unknown")
				if status == "pending" || status == "in_progress" {
					status = "uncertain (was " + status + " when interrupted)"
				}
				fmt.Fprintf(&b, "- [%s] %s (%s)\n", status, normalizeSpace(label), t.Kind)
				count++
			}
		}
		if a := strings.TrimSpace(j.current.Assistant); a != "" {
			b.WriteString("\nPartial assistant output already shown to the user (continue from its end; do not repeat it):\n")
			b.WriteString(truncateTail(a, clamp(charBudget/4, 400, 1600)))
			b.WriteString("\n")
		}
		w.addSection("Interrupted turn progress", b.String())
	}
	// 4. Recent completed turns, verbatim-but-clipped within a hot tail.
	hot := opt.HotTailTurns
	if hot > len(j.completed) {
		hot = len(j.completed)
	}
	for i := 0; i < hot; i++ {
		t := j.completed[len(j.completed)-1-i]
		w.addSection("Recent completed turn", formatTurn(t, true, clamp(charBudget/3, 500, 2000)))
	}
	// 5. Earlier turns as compact extracts, newest first, only while budget remains.
	olderEnd := len(j.completed) - hot
	for i := olderEnd - 1; i >= 0; i-- {
		if w.remaining() < 180 {
			w.truncated = true
			break
		}
		t := j.completed[i]
		w.addSection("Earlier turn", formatTurn(t, false, clamp(w.remaining()/3, 160, 600)))
	}
	if opt.ColdPath != "" {
		w.addSection("Full cold transcript", opt.ColdPath+" (read only if the summary above is insufficient)")
	}
	text := strings.TrimSpace(w.String())
	if len(text) > charBudget {
		text = truncateBytes(text, charBudget)
	}
	return Capsule{Text: text, EstimatedTokens: EstimateTokens(text), Truncated: w.truncated}
}

// EstimateTokens is the byte/4 approximation used in budget enforcement.
func EstimateTokens(s string) int {
	return (len(s) + 3) / 4
}

type capsuleWriter struct {
	b         strings.Builder
	limit     int
	truncated bool
}

func (w *capsuleWriter) String() string { return w.b.String() }
func (w *capsuleWriter) remaining() int { return w.limit - w.b.Len() }

func (w *capsuleWriter) addRaw(s string) {
	if s == "" || w.remaining() <= 0 {
		return
	}
	if len(s) > w.remaining() {
		s = truncateBytes(s, w.remaining())
		w.truncated = true
	}
	w.b.WriteString(s)
}

func (w *capsuleWriter) addSection(title, body string) {
	body = strings.TrimSpace(body)
	if body == "" || w.remaining() < 40 {
		if body != "" {
			w.truncated = true
		}
		return
	}
	header := "\n## " + title + "\n"
	if w.remaining() <= len(header)+20 {
		w.truncated = true
		return
	}
	w.addRaw(header)
	body = clipMiddle(body, w.remaining())
	if len(body) > w.remaining() {
		body = truncateBytes(body, w.remaining())
	}
	w.addRaw(body + "\n")
}

func filterPlan(plan []PlanStep) []PlanStep {
	var out []PlanStep
	for _, p := range plan {
		s := strings.ToLower(strings.TrimSpace(p.Status))
		if s == "completed" || s == "done" || s == "cancelled" || s == "skipped" {
			continue
		}
		if strings.TrimSpace(p.Content) != "" {
			out = append(out, p)
		}
	}
	return out
}

func formatTurn(t *Turn, hot bool, maxChars int) string {
	if t == nil {
		return ""
	}
	var b strings.Builder
	if t.Failed {
		b.WriteString("(turn ended with an error)\n")
	}
	b.WriteString("User: ")
	b.WriteString(clipMiddle(normalizeSpace(t.User), maxChars/3))
	b.WriteString("\n")
	if len(t.ToolOrder) > 0 {
		b.WriteString("Tools: ")
		n := 0
		for _, id := range t.ToolOrder {
			if ts := t.Tools[id]; ts != nil {
				if n > 0 {
					b.WriteString("; ")
				}
				label := ts.Title
				if label == "" {
					label = ts.ID
				}
				fmt.Fprintf(&b, "%s [%s]", normalizeSpace(label), statusOr(ts.Status, "unknown"))
				n++
				if n >= 5 {
					break
				}
			}
		}
		b.WriteString("\n")
	}
	if a := strings.TrimSpace(t.Assistant); a != "" {
		b.WriteString("Assistant: ")
		if hot {
			b.WriteString(clipMiddle(a, maxChars*2/3))
		} else {
			b.WriteString(firstAndLast(a, maxChars/2))
		}
		b.WriteString("\n")
	}
	if t.StopReason != "" {
		b.WriteString("Stop: " + t.StopReason)
	}
	return strings.TrimSpace(b.String())
}

func statusOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return strings.TrimSpace(s)
}

func normalizeSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func truncateBytes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	cut := max - 1 // make room for an ellipsis rune
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " \n\t") + "…"
}

func truncateTail(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[len(s)-max:]
	}
	start := len(s) - max + 1
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "…" + strings.TrimLeft(s[start:], " \n\t")
}

func clipMiddle(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	if max < 160 {
		return truncateBytes(s, max)
	}
	head := max * 2 / 3
	tail := max - head - 5
	a := truncateBytes(s, head)
	b := truncateTail(s, tail)
	return a + "\n...\n" + b
}

func firstAndLast(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max < 80 {
		return truncateBytes(s, max)
	}
	return truncateBytes(s, max/2) + " ... " + truncateTail(s, max/2)
}
