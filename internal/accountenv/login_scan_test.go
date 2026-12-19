package accountenv

import (
	"strings"
	"testing"
)

func TestStripANSI(t *testing.T) {
	in := "\x1b[32mgreen\x1b[0m text \x1b[2K\x1b[1;1Hcursor\x1b]8;;https://example.com\x07link\x1b]8;;\x07"
	got := stripANSI(in)
	if strings.Contains(got, "\x1b") {
		t.Fatalf("ANSI escapes remain: %q", got)
	}
	if !strings.Contains(got, "green text") || !strings.Contains(got, "link") {
		t.Fatalf("visible text lost: %q", got)
	}
}

func TestFindSigninURLs(t *testing.T) {
	const url = "https://accounts.google.com/o/oauth2/auth?client=fake&state=abc123"

	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "plain",
			raw:  "Open this link: " + url + "\n",
			want: []string{url},
		},
		{
			name: "osc8 hyperlink target",
			// The visible text may be wrapped or abbreviated; the OSC 8
			// target is the only complete copy.
			raw:  "\x1b]8;;" + url + "\x07click here to sign in\x1b]8;;\x07",
			want: []string{url},
		},
		{
			name: "colored and quoted",
			raw:  "\x1b[36m" + url + "\x1b[0m\n",
			want: []string{url},
		},
		{
			name: "duplicate reported once",
			raw:  url + " " + url + "\n",
			want: []string{url},
		},
		{
			name: "no url",
			raw:  "nothing to see here",
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := findSigninURLs([]byte(tc.raw))
			if len(got) != len(tc.want) {
				t.Fatalf("findSigninURLs() = %q, want %q", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("findSigninURLs()[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestScreenTail(t *testing.T) {
	raw := "\x1b[32mfirst\x1b[0m\r\n" +
		"   \r\n" +
		"\x1b[1msecond line\x1b[0m\r\n" +
		"third\r\n" +
		"fourth\r\n" +
		"fifth\r\n" +
		"sixth\r\n"
	got := screenTail([]byte(raw))
	if strings.Contains(got, "\x1b") {
		t.Fatalf("ANSI escapes remain: %q", got)
	}
	for _, want := range []string{"fourth", "sixth"} {
		if !strings.Contains(got, want) {
			t.Fatalf("tail %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "first") {
		t.Fatalf("tail kept too many lines: %q", got)
	}
	// Spinner glyphs are noise, not content.
	got = screenTail([]byte("working ▄▀▄\r\nreal error\r\n"))
	if strings.Contains(got, "▀") || !strings.Contains(got, "real error") {
		t.Fatalf("spinner handling wrong: %q", got)
	}
}

func TestBrowserOpenerAndEnvValue(t *testing.T) {
	if op := browserOpener(); op != "" && strings.ContainsAny(op, "/\\") {
		t.Fatalf("unexpected opener %q", op)
	}
	env := []string{"PATH=/bin", "BROWSER=firefox --new-window", "HOME=/tmp"}
	if got := envValue(env, "BROWSER"); got != "firefox --new-window" {
		t.Fatalf("envValue = %q", got)
	}
	if got := envValue(env, "MISSING"); got != "" {
		t.Fatalf("envValue missing = %q", got)
	}
}
