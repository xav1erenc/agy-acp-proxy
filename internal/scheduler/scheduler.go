// Package scheduler implements smooth weighted round-robin account selection
// with shared health and cooldown state.
package scheduler

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/accountenv"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
)

type accountState struct {
	account    config.AccountConfig
	current    int
	signedIn   bool
	cooldown   time.Time
	lastError  string
	lastFailed time.Time
	lastUsed   time.Time
}

// Scheduler is safe for concurrent use. Selection state is global across all
// ACP connections, while session stickiness is enforced by the daemon.
type Scheduler struct {
	mu            sync.Mutex
	order         []string
	accounts      map[string]*accountState
	lastEligible  string
	lastStructure string
	now           func() time.Time
}

func New() *Scheduler {
	return &Scheduler{accounts: map[string]*accountState{}, now: time.Now}
}

// SetClock is intended for tests.
func (s *Scheduler) SetClock(fn func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = fn
}

// Reload applies configuration changes. Weight/list changes reset smooth WRR
// accumulators so the new ratios apply to future placements immediately.
func (s *Scheduler) Reload(cfg *config.Config) {
	if cfg == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	next := make(map[string]*accountState, len(cfg.Accounts))
	order := make([]string, 0, len(cfg.Accounts))
	var sig strings.Builder
	for _, a := range cfg.Accounts {
		cp := a
		enabled := cp.IsEnabled()
		fmt.Fprintf(&sig, "%s:%d:%t:%s;", cp.ID, cp.Weight, enabled, cp.Home)
		st := s.accounts[cp.ID]
		if st == nil {
			st = &accountState{}
		}
		st.account = cp
		st.signedIn = enabled && accountenv.SignedIn(cp.Home)
		if st.cooldown.After(now) == false {
			st.cooldown = time.Time{}
		}
		next[cp.ID] = st
		order = append(order, cp.ID)
	}
	structSig := sig.String()
	if structSig != s.lastStructure {
		for _, st := range next {
			st.current = 0
		}
		s.lastStructure = structSig
		s.lastEligible = ""
	}
	s.accounts = next
	s.order = order
}

// Pick returns the next eligible account using smooth weighted round-robin.
// Excluded accounts (for example, the account that just hit a quota) are
// skipped without receiving weight.
func (s *Scheduler) Pick(exclude map[string]bool) (config.AccountConfig, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	type cand struct {
		id string
		st *accountState
	}
	var eligible []cand
	var eligSig strings.Builder
	for _, id := range s.order {
		st := s.accounts[id]
		if st == nil {
			continue
		}
		if !st.account.IsEnabled() || !st.signedIn {
			continue
		}
		if st.cooldown.After(now) {
			continue
		}
		if exclude != nil && exclude[id] {
			continue
		}
		eligible = append(eligible, cand{id: id, st: st})
		eligSig.WriteString(id)
		eligSig.WriteByte(';')
	}
	if len(eligible) == 0 {
		s.lastEligible = ""
		return config.AccountConfig{}, false
	}
	sig := eligSig.String()
	if sig != s.lastEligible {
		// A health/eligibility change starts a fresh smooth cycle. Without
		// this, an account returning from cooldown could inherit a large
		// stale accumulator and receive a burst.
		for _, st := range s.accounts {
			st.current = 0
		}
		s.lastEligible = sig
	}
	total := 0
	best := 0
	for i, c := range eligible {
		c.st.current += c.st.account.Weight
		total += c.st.account.Weight
		if i == 0 || c.st.current > eligible[best].st.current {
			best = i
		}
	}
	chosen := eligible[best]
	chosen.st.current -= total
	chosen.st.lastUsed = now
	return chosen.st.account, true
}

// AnyAccount chooses an account for the ACP initialize handshake. Handshakes
// consume no model quota, so healthy signed-in accounts are preferred but a
// cooling account is acceptable rather than making the agent impossible to
// initialize while every account is temporarily limited.
func (s *Scheduler) AnyAccount() (config.AccountConfig, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var fallback *accountState
	for _, id := range s.order {
		st := s.accounts[id]
		if st == nil || !st.account.IsEnabled() {
			continue
		}
		if fallback == nil {
			fallback = st
		}
		if st.signedIn && !st.cooldown.After(now) {
			return st.account, true
		}
	}
	if fallback != nil {
		return fallback.account, true
	}
	return config.AccountConfig{}, false
}

// MarkFailure puts an account into cooldown after an observed failure.
func (s *Scheduler) MarkFailure(id, kind string, err error, cooldown time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.accounts[id]
	if st == nil {
		return
	}
	now := s.now()
	if cooldown <= 0 {
		cooldown = time.Minute
	}
	st.cooldown = now.Add(cooldown)
	st.lastFailed = now
	if err != nil {
		st.lastError = kind + ": " + err.Error()
	} else {
		st.lastError = kind
	}
	st.current = 0
	s.lastEligible = ""
}

// MarkSuccess clears the last error after a successful call. It never removes
// an active cooldown.
func (s *Scheduler) MarkSuccess(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.accounts[id]; st != nil {
		st.lastError = ""
	}
}

// CooldownFor returns the remaining cooldown for an account, for diagnostics.
func (s *Scheduler) CooldownFor(id string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.accounts[id]
	if st == nil {
		return 0
	}
	if d := st.cooldown.Sub(s.now()); d > 0 {
		return d
	}
	return 0
}

// Health returns a diagnostic snapshot for an account.
func (s *Scheduler) Health(id string) (cooldown time.Duration, lastError string, signedIn bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.accounts[id]
	if st == nil {
		return 0, "", false
	}
	if d := st.cooldown.Sub(s.now()); d > 0 {
		cooldown = d
	}
	return cooldown, st.lastError, st.signedIn
}

// ResetHealth is used by tests.
func (s *Scheduler) ResetHealth() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.accounts {
		st.cooldown = time.Time{}
		st.lastError = ""
		st.current = 0
	}
	s.lastEligible = ""
}
