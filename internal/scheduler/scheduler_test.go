package scheduler

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/config"
)

func makeAccount(t *testing.T, dir, id, name string, weight int, signedIn bool) config.AccountConfig {
	t.Helper()
	home := filepath.Join(dir, id)
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	if signedIn {
		if err := os.WriteFile(filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return config.AccountConfig{ID: id, Name: name, Home: home, Weight: weight}
}

func TestSmoothWeightedRoundRobin(t *testing.T) {
	dir := t.TempDir()
	a := makeAccount(t, dir, "a", "a", 1, true)
	b := makeAccount(t, dir, "b", "b", 3, true)
	s := New()
	s.Reload(&config.Config{Accounts: []config.AccountConfig{a, b}})

	counts := map[string]int{}
	var seq []string
	for i := 0; i < 8; i++ {
		got, ok := s.Pick(nil)
		if !ok {
			t.Fatal("Pick failed")
		}
		counts[got.ID]++
		seq = append(seq, got.ID)
	}
	if counts["a"] != 2 || counts["b"] != 6 {
		t.Fatalf("counts = %v, seq = %v; want a=2 b=6", counts, seq)
	}
	// Within each block of four, the heavier account must win three times.
	for block := 0; block < 2; block++ {
		sub := seq[block*4 : block*4+4]
		nb := 0
		for _, id := range sub {
			if id == "b" {
				nb++
			}
		}
		if nb != 3 {
			t.Fatalf("block %d = %v, want three b picks", block, sub)
		}
	}
}

func TestPickSkipsDisabledUnsignedAndCooling(t *testing.T) {
	dir := t.TempDir()
	a := makeAccount(t, dir, "a", "a", 5, true)
	b := makeAccount(t, dir, "b", "b", 5, true)
	c := makeAccount(t, dir, "c", "c", 5, false)
	disabled := false
	d := makeAccount(t, dir, "d", "d", 5, true)
	d.Enabled = &disabled

	clock := time.Unix(1000, 0)
	s := New()
	s.SetClock(func() time.Time { return clock })
	s.Reload(&config.Config{Accounts: []config.AccountConfig{a, b, c, d}})

	s.MarkFailure("a", "quota", nil, time.Minute)
	for i := 0; i < 4; i++ {
		got, ok := s.Pick(nil)
		if !ok || got.ID != "b" {
			t.Fatalf("Pick = %v %v, want only b", got.ID, ok)
		}
	}
	// Excluding b leaves nobody eligible.
	if got, ok := s.Pick(map[string]bool{"b": true}); ok {
		t.Fatalf("Pick unexpectedly returned %v", got.ID)
	}
	// After cooldown expires a is eligible again.
	clock = clock.Add(2 * time.Minute)
	if _, ok := s.Pick(map[string]bool{"b": true}); !ok {
		t.Fatal("expected a after cooldown")
	}
	cooldown, lastErr, signed := s.Health("a")
	if cooldown != 0 || lastErr == "" || !signed {
		t.Fatalf("Health(a) = %v, %q, %v", cooldown, lastErr, signed)
	}
	s.MarkSuccess("a")
	if _, lastErr, _ := s.Health("a"); lastErr != "" {
		t.Fatalf("MarkSuccess did not clear error: %q", lastErr)
	}
}

func TestAnyAccountFallsBackToCoolingOrUnsigned(t *testing.T) {
	dir := t.TempDir()
	a := makeAccount(t, dir, "a", "a", 1, true)
	s := New()
	s.Reload(&config.Config{Accounts: []config.AccountConfig{a}})
	s.MarkFailure("a", "quota", nil, time.Minute)
	got, ok := s.AnyAccount()
	if !ok || got.ID != "a" {
		t.Fatalf("AnyAccount = %v %v, want cooling account fallback", got.ID, ok)
	}
	disabled := false
	a.Enabled = &disabled
	s.Reload(&config.Config{Accounts: []config.AccountConfig{a}})
	if _, ok := s.AnyAccount(); ok {
		t.Fatal("AnyAccount should not return disabled account")
	}
}

func TestReloadPreservesHealthAndResetsOnWeightChange(t *testing.T) {
	dir := t.TempDir()
	a := makeAccount(t, dir, "a", "a", 1, true)
	b := makeAccount(t, dir, "b", "b", 1, true)
	clock := time.Unix(5000, 0)
	s := New()
	s.SetClock(func() time.Time { return clock })
	s.Reload(&config.Config{Accounts: []config.AccountConfig{a, b}})
	s.MarkFailure("a", "quota", nil, time.Minute)
	s.Reload(&config.Config{Accounts: []config.AccountConfig{a, b}})
	if cd, _, _ := s.Health("a"); cd <= 0 {
		t.Fatalf("reload dropped cooldown")
	}
	// Weight change resets smooth accumulators.
	a.Weight = 3
	s.Reload(&config.Config{Accounts: []config.AccountConfig{a, b}})
	if cd, _, _ := s.Health("a"); cd <= 0 {
		t.Fatalf("reload with weight change dropped cooldown")
	}
}
