package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/failure"
	"github.com/xav1erenc/agy-acp-proxy/internal/journal"
)

var errMigrateCancelled = errors.New("prompt cancelled during migration")

const handoffHeader = `You are continuing an interrupted session on a replacement account because the previous account hit a quota or rate limit.
Continue from the state below and respond to the current user request.
Rules:
- Do not repeat assistant messages that were already shown to the user.
- Do not re-execute tool actions marked completed. Tool calls marked uncertain were interrupted: verify their effects before relying on them or retrying.
- If a tool needs permission again, request it normally.
- Use the cold transcript reference only if the state below is insufficient.

`

func stopReasonFromResult(result json.RawMessage) string {
	var r struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(result, &r)
	if strings.TrimSpace(r.StopReason) == "" {
		return "end_turn"
	}
	return r.StopReason
}

func cancelledResult(clientID json.RawMessage) *acp.Message {
	return acp.ForwardResponse(clientID, json.RawMessage(`{"stopReason":"cancelled"}`), nil)
}

func (ls *liveSession) finishPrompt(ap *activePrompt, prompted bool) {
	ls.mu.Lock()
	if ls.activePrompt == ap {
		ls.activePrompt = nil
	}
	if prompted {
		ls.record.HasPrompted = true
	}
	ls.record.UpdatedAt = time.Now()
	ls.lastActivity = ls.record.UpdatedAt
	ls.saveLocked()
	ls.mu.Unlock()
}

func (ls *liveSession) sessionNewParams() json.RawMessage {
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
	delete(obj, "sessionId")
	if _, ok := obj["cwd"]; !ok && cwd != "" {
		obj["cwd"] = mustMarshal(cwd)
	}
	if _, ok := obj["mcpServers"]; !ok {
		obj["mcpServers"] = json.RawMessage(`[]`)
	}
	out, _ := json.Marshal(obj)
	return out
}

func (c *conn) handlePrompt(msg *acp.Message) {
	publicID, ok := acp.SessionID(msg.Params)
	if !ok {
		c.sendError(msg.ID, acp.CodeInvalidParams, "session/prompt requires params.sessionId")
		return
	}
	var pp struct {
		Prompt json.RawMessage `json:"prompt"`
	}
	if err := json.Unmarshal(msg.Params, &pp); err != nil || len(pp.Prompt) == 0 {
		c.sendError(msg.ID, acp.CodeInvalidParams, "session/prompt requires params.prompt")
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
	ap, err := ls.beginPrompt(c)
	if err != nil {
		c.sendError(msg.ID, acp.CodeServerError, err.Error())
		return
	}
	// From here on the active prompt must always be released.
	ls.journal.BeginTurn(pp.Prompt)
	ls.appendUserPromptToTranscript(pp.Prompt)

	rec := ls.recordCopy()
	sourceAccount := c.srv.currentConfig().AccountByID(rec.AccountID)
	if sourceAccount == nil {
		ls.journal.FinishTurn("", true)
		ls.finishPrompt(ap, false)
		c.sendError(msg.ID, acp.CodeServerError, "account for session is no longer configured")
		return
	}
	w, account, err := ls.ensureWorker(c.ctx)
	if err != nil {
		c.classifyAndMark(account, err)
		failureErr := c.failOrMigrate(ls, ap, msg, pp.Prompt, rec.UpstreamID, account, err)
		c.respondPromptFailure(msg, ls, ap, failureErr, err)
		return
	}
	ap.setWorker(w, rec.UpstreamID)
	if ap.isCancelled() {
		ls.journal.FinishTurn("cancelled", true)
		ls.finishPrompt(ap, true)
		_ = c.writeMessage(cancelledResult(msg.ID))
		return
	}
	params, err := acp.WithSessionID(msg.Params, rec.UpstreamID)
	if err != nil {
		ls.journal.FinishTurn("", true)
		ls.finishPrompt(ap, false)
		c.sendError(msg.ID, acp.CodeInvalidParams, err.Error())
		return
	}
	resp, callErr := w.call(c.ctx, "session/prompt", params)
	if callErr == nil {
		if ue := errorFromResponse(resp); ue != nil {
			callErr = ue
		}
	}
	if callErr == nil {
		stop := stopReasonFromResult(resp.Result)
		ls.journal.FinishTurn(stop, false)
		ls.finishPrompt(ap, true)
		_ = c.writeMessage(acp.ForwardResponse(msg.ID, resp.Result, nil))
		return
	}

	c.classifyAndMark(*sourceAccount, callErr)
	finalErr := c.failOrMigrate(ls, ap, msg, pp.Prompt, rec.UpstreamID, *sourceAccount, callErr)
	c.respondPromptFailure(msg, ls, ap, finalErr, callErr)
}

// failOrMigrate attempts quota-triggered migration and returns the error to
// report when migration is not applicable or does not succeed.
func (c *conn) failOrMigrate(ls *liveSession, ap *activePrompt, msg *acp.Message, promptRaw json.RawMessage, sourceUpstream string, source config.AccountConfig, callErr error) error {
	if ap.isCancelled() {
		return errMigrateCancelled
	}
	if failure.ClassifyError(callErr) != failure.Quota {
		return callErr
	}
	cfg := c.srv.currentConfig()
	if !cfg.Migration.Enabled || c.pin != "" {
		return callErr
	}
	if cfg.Migration.AfterToolCalls == config.MigrationFail && ls.journal.HasCurrentToolActivity() {
		return callErr
	}
	result, err := c.migratePrompt(ls, ap, msg, promptRaw, sourceUpstream, source, callErr)
	if errors.Is(err, errMigrateCancelled) {
		return errMigrateCancelled
	}
	if err == nil {
		// Store the successful destination prompt response for the caller via a
		// side channel on the active prompt.
		ap.mu.Lock()
		ap.pendingResult = append(json.RawMessage(nil), result...)
		ap.mu.Unlock()
		return nil
	}
	return callErr
}

func (c *conn) respondPromptFailure(msg *acp.Message, ls *liveSession, ap *activePrompt, finalErr, originalErr error) {
	if errors.Is(finalErr, errMigrateCancelled) {
		ls.journal.FinishTurn("cancelled", true)
		ls.finishPrompt(ap, true)
		_ = c.writeMessage(cancelledResult(msg.ID))
		return
	}
	if finalErr == nil {
		// Migration succeeded.
		ap.mu.Lock()
		result := append(json.RawMessage(nil), ap.pendingResult...)
		ap.mu.Unlock()
		stop := stopReasonFromResult(result)
		ls.journal.FinishTurn(stop, false)
		ls.finishPrompt(ap, true)
		_ = c.writeMessage(acp.ForwardResponse(msg.ID, result, nil))
		return
	}
	if originalErr == nil {
		originalErr = finalErr
	}
	ls.journal.FinishTurn("", true)
	ls.finishPrompt(ap, true)
	c.sendErrorFor(msg.ID, originalErr)
}

func (c *conn) getWorkerForAccountIfLive(accountID string) *worker {
	c.workersMu.Lock()
	w := c.workers[accountID]
	c.workersMu.Unlock()
	if w == nil || w.isDead() {
		return nil
	}
	return w
}

func (c *conn) bestEffortCloseSession(w *worker, upstreamID string) {
	if w == nil || upstreamID == "" || w.isDead() {
		return
	}
	params := mustMarshal(map[string]any{"sessionId": upstreamID})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = w.call(ctx, "session/close", params)
	}()
}

// migratePrompt creates a replacement upstream session on another eligible
// account, replays configuration, sends a bounded continuation prompt, and
// atomically switches the stable session's routing record on success.
func (c *conn) migratePrompt(ls *liveSession, ap *activePrompt, clientMsg *acp.Message, promptRaw json.RawMessage, sourceUpstream string, source config.AccountConfig, origErr error) (json.RawMessage, error) {
	cfg := c.srv.currentConfig()
	attemptsLimit := cfg.Migration.MaxAttempts
	if attemptsLimit <= 0 {
		attemptsLimit = 3
	}
	tried := map[string]bool{source.ID: true}
	sourceWorker := c.getWorkerForAccountIfLive(source.ID)
	attempts := 0

	for attempts < attemptsLimit {
		if ap.isCancelled() {
			return nil, errMigrateCancelled
		}
		if c.ctx.Err() != nil {
			return nil, origErr
		}
		dest, ok := c.srv.sched.Pick(tried)
		if !ok {
			break
		}
		tried[dest.ID] = true
		attempts++

		destWorker, err := c.getWorker(c.ctx, dest)
		if err != nil {
			c.recordMigrationFailure(dest, err)
			continue
		}
		newSessionResp, err := destWorker.call(c.ctx, "session/new", ls.sessionNewParams())
		if err == nil {
			err = errorFromResponse(newSessionResp)
		}
		if err != nil {
			c.recordMigrationFailure(dest, err)
			continue
		}
		newUpstream := acp.ResultSessionID(newSessionResp.Result)
		if newUpstream == "" {
			c.srv.sched.MarkFailure(dest.ID, "migration-session-new", errors.New("session/new returned no sessionId"), 30*time.Second)
			continue
		}
		// Route updates for the replacement session to the live session while
		// the migration is in flight. Undo this on failure.
		destWorker.addSession(newUpstream, ls)

		// Reapply session model/mode/config choices.
		configFailed := false
		rec := ls.recordCopy()
		for _, op := range rec.ConfigOps {
			opParams, convErr := acp.WithSessionID(op.Params, newUpstream)
			if convErr != nil {
				configFailed = true
				break
			}
			opResp, opErr := destWorker.call(c.ctx, op.Method, opParams)
			if opErr == nil {
				opErr = errorFromResponse(opResp)
			}
			if opErr != nil {
				c.recordMigrationFailure(dest, opErr)
				configFailed = true
				break
			}
		}
		if configFailed {
			destWorker.removeSession(newUpstream)
			c.bestEffortCloseSession(destWorker, newUpstream)
			continue
		}
		if ap.isCancelled() {
			destWorker.removeSession(newUpstream)
			c.bestEffortCloseSession(destWorker, newUpstream)
			return nil, errMigrateCancelled
		}

		var destPromptParams json.RawMessage
		if !ls.journal.HasProgress() {
			// No side effects and no visible progress: transparently resend the
			// original prompt (zero extra handoff tokens).
			destPromptParams, err = acp.WithSessionID(clientMsg.Params, newUpstream)
			if err != nil {
				destWorker.removeSession(newUpstream)
				return nil, origErr
			}
		} else {
			gen := rec.Generation + 1
			coldPath := ls.writeColdSnapshot(gen)
			budget := cfg.Migration.CapsuleBudget
			avail := budget - journal.EstimateTokens(handoffHeader) - 8
			if avail < 30 {
				avail = 30
			}
			capsule := ls.journal.BuildCapsule(journal.CapsuleOptions{
				BudgetTokens: avail,
				HotTailTurns: cfg.Migration.HotTailTurns,
				ColdPath:     coldPath,
			})
			text := handoffHeader + capsule.Text
			maxBytes := budget * 4
			if maxBytes > 0 && len(text) > maxBytes {
				text = truncateTextBytes(text, maxBytes)
			}
			destPromptParams, _ = json.Marshal(map[string]any{
				"sessionId": newUpstream,
				"prompt": []map[string]any{
					{"type": "text", "text": text},
				},
			})
		}

		if ap.isCancelled() {
			destWorker.removeSession(newUpstream)
			c.bestEffortCloseSession(destWorker, newUpstream)
			return nil, errMigrateCancelled
		}
		ap.setWorker(destWorker, newUpstream)
		promptResp, promptErr := destWorker.call(c.ctx, "session/prompt", destPromptParams)
		if promptErr == nil {
			if ue := errorFromResponse(promptResp); ue != nil {
				promptErr = ue
			}
		}
		if promptErr != nil {
			ap.setWorker(sourceWorker, sourceUpstream)
			destWorker.removeSession(newUpstream)
			c.bestEffortCloseSession(destWorker, newUpstream)
			if ap.isCancelled() {
				return nil, errMigrateCancelled
			}
			kind := failure.ClassifyError(promptErr)
			if kind == failure.Quota || kind == failure.Auth {
				c.recordMigrationFailure(dest, promptErr)
				continue
			}
			// A non-quota failure after sending the continuation could have
			// caused side effects; stop rather than duplicating work elsewhere.
			return nil, origErr
		}
		if ap.isCancelled() {
			// The destination may have observed cancellation and returned; keep
			// the result if it reported a cancelled stop reason, otherwise
			// treat as cancelled. The destination session is retired either way
			// because the stable route was never switched.
			stop := stopReasonFromResult(promptResp.Result)
			ap.setWorker(sourceWorker, sourceUpstream)
			destWorker.removeSession(newUpstream)
			c.bestEffortCloseSession(destWorker, newUpstream)
			if stop == "cancelled" {
				return promptResp.Result, nil
			}
			return nil, errMigrateCancelled
		}

		// Atomically switch the stable public session to the replacement.
		var oldUpstream, oldAccount string
		ls.mu.Lock()
		oldUpstream = ls.record.UpstreamID
		oldAccount = ls.record.AccountID
		ls.record.AccountID = dest.ID
		ls.record.UpstreamID = newUpstream
		ls.record.Generation++
		ls.record.UpdatedAt = time.Now()
		ls.lastActivity = ls.record.UpdatedAt
		ls.saveLocked()
		ls.mu.Unlock()

		if sourceWorker != nil && oldUpstream != "" && oldAccount != dest.ID {
			sourceWorker.removeSession(oldUpstream)
			c.bestEffortCloseSession(sourceWorker, oldUpstream)
		}
		return promptResp.Result, nil
	}
	return nil, origErr
}

func (c *conn) recordMigrationFailure(account config.AccountConfig, err error) {
	kind := failure.ClassifyError(err)
	switch kind {
	case failure.Quota:
		c.srv.sched.MarkFailure(account.ID, "quota", err, c.quotaCooldown())
	case failure.Auth:
		c.srv.sched.MarkFailure(account.ID, "auth", err, c.authCooldown())
	default:
		c.srv.sched.MarkFailure(account.ID, "migration", err, 30*time.Second)
	}
}

func truncateTextBytes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	cut := max - 3
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}
