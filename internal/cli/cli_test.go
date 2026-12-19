package cli

import (
	"testing"
)

func TestParseArgsHelpDoesNotConsumeNextArg(t *testing.T) {
	as, err := parseArgs([]string{"--help"}, nil, nil)
	if err != nil {
		t.Fatalf("parseArgs --help: %v", err)
	}
	if !as.bools["help"] {
		t.Fatal("--help did not set help flag")
	}
	if len(as.pos) != 0 {
		t.Fatalf("unexpected positional args: %v", as.pos)
	}

	as, err = parseArgs([]string{"-h"}, nil, nil)
	if err != nil || !as.bools["help"] {
		t.Fatalf("parseArgs -h = %+v, %v", as, err)
	}

	as, err = parseArgs([]string{"add", "--help"}, []string{"weight"}, []string{"no-login"})
	if err != nil {
		t.Fatalf("parseArgs add --help: %v", err)
	}
	if !as.bools["help"] || len(as.pos) != 1 || as.pos[0] != "add" {
		t.Fatalf("parseArgs add --help = %+v", as)
	}
}

func TestParseArgsValuesAndErrors(t *testing.T) {
	as, err := parseArgs([]string{"name", "--weight=3", "--no-login", "--binary", "/opt/agy"}, []string{"weight", "binary"}, []string{"no-login"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if len(as.pos) != 1 || as.pos[0] != "name" {
		t.Fatalf("pos = %v", as.pos)
	}
	if as.value("weight", "") != "3" || as.value("binary", "") != "/opt/agy" || !as.bools["no-login"] {
		t.Fatalf("parsed = %+v", as)
	}

	as, err = parseArgs([]string{"--no-login=false"}, nil, []string{"no-login"})
	if err != nil {
		t.Fatalf("parseArgs bool=false: %v", err)
	}
	if as.bools["no-login"] {
		t.Fatal("--no-login=false parsed as true")
	}

	for _, args := range [][]string{
		{"--unknown"},
		{"-x"},
		{"--weight"},
		{"--no-login=maybe"},
	} {
		if _, err := parseArgs(args, []string{"weight"}, []string{"no-login"}); err == nil {
			t.Fatalf("parseArgs(%v) expected error", args)
		}
	}

	// After --, flags are positional.
	as, err = parseArgs([]string{"--", "--not-a-flag", "x"}, nil, nil)
	if err != nil {
		t.Fatalf("parseArgs --: %v", err)
	}
	if len(as.pos) != 2 || as.pos[0] != "--not-a-flag" || as.pos[1] != "x" {
		t.Fatalf("pos after -- = %v", as.pos)
	}
}

// TestStripAgyACPFlags ensures the shim accepts the flags ACP clients pass to
// `agy acp` (opencode-antigravity-acp always passes --stdio and
// --process-per-session), while still exposing --account and rejecting junk.
func TestStripAgyACPFlags(t *testing.T) {
	got := stripAgyACPFlags([]string{
		"--stdio", "--process-per-session", "--dangerously-skip-permissions",
		"--add-dir", "/tmp/extra", "--add-dir=/tmp/other", "--account", "work",
	})
	want := []string{"--account", "work"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("stripAgyACPFlags = %v, want %v", got, want)
	}
	if as, err := parseArgs(got, []string{"account"}, nil); err != nil || as.value("account", "") != "work" {
		t.Fatalf("parse after strip = %+v, %v", as, err)
	}
	// Junk still fails after stripping so typos are not silently ignored.
	if as, err := parseArgs(stripAgyACPFlags([]string{"--stdio", "--wat"}), []string{"account"}, nil); err == nil {
		t.Fatalf("expected unknown flag error, got %+v", as)
	}
}
