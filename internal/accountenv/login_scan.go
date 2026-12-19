package accountenv

import (
	"regexp"
	"runtime"
	"strings"
)

// Terminal-output parsing for the pseudo-terminal sign-in flow. agy prints its
// Google sign-in link wrapped to the terminal width and often embeds it in an
// OSC 8 hyperlink whose target is the only complete copy of the URL.
var (
	ansiPattern       = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][A-Za-z0-9]|\x1b[=>]`)
	signinURLPattern  = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/[^\s"'<>]+`)
	signinLinkPattern = regexp.MustCompile(`\x1b\]8;[^;\x07\x1b]*;(https://accounts\.google\.com/o/oauth2/[^\s\x07\x1b"'<>]+)`)
)

// menuPrompt is agy's login-method selector. The proxy confirms the default
// choice with an Enter keypress when the operator cannot answer through a
// piped stdin.
const menuPrompt = "Select login method"

func stripANSI(s string) string {
	return ansiPattern.ReplaceAllString(s, "")
}

// findSigninURLs returns every sign-in URL in raw terminal output, preferring
// OSC 8 link targets, which stay complete even when the visible text wraps.
func findSigninURLs(raw []byte) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range signinLinkPattern.FindAllSubmatch(raw, -1) {
		u := string(m[1])
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	for _, u := range signinURLPattern.FindAllString(stripANSI(string(raw)), -1) {
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// screenTail returns the last meaningful lines of terminal output for error
// messages, with ANSI styling and spinner glyphs removed.
func screenTail(raw []byte) string {
	text := strings.ReplaceAll(stripANSI(string(raw)), "\r", "\n")
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.ContainsAny(line, "▀▄") {
			lines = append(lines, line)
		}
	}
	if len(lines) > 4 {
		lines = lines[len(lines)-4:]
	}
	return strings.Join(lines, " / ")
}

// browserOpener is the platform command used to open a URL when the operator
// has no $BROWSER configured.
func browserOpener() string {
	switch runtime.GOOS {
	case "darwin":
		return "open"
	case "linux":
		return "xdg-open"
	default:
		return ""
	}
}

// envValue returns the value for key in a KEY=value environment list.
func envValue(env []string, key string) string {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return strings.TrimPrefix(kv, prefix)
		}
	}
	return ""
}
