package accountenv

import (
	"runtime"
	"strings"
	"testing"
)

func TestOverlayEnvIsolatesHomeAndSharedCredentials(t *testing.T) {
	base := []string{
		"HOME=/operator/home",
		"USERPROFILE=/operator/home",
		"PATH=/usr/bin",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1/bus",
		"SSH_CONNECTION=10.0.0.1 1 10.0.0.2 22",
		"GEMINI_API_KEY=stray",
		"GOOGLE_API_KEY=stray2",
		"GOOGLE_APPLICATION_CREDENTIALS=/operator/adc.json",
		"LANG=C.UTF-8",
	}
	env := OverlayEnv(base, "/accounts/a")
	joined := strings.Join(env, "\n")

	for _, keep := range []string{"PATH=/usr/bin", "LANG=C.UTF-8", "HOME=/accounts/a", "USERPROFILE=/accounts/a"} {
		if !strings.Contains(joined, keep) {
			t.Errorf("OverlayEnv missing %q in:\n%s", keep, joined)
		}
	}
	for _, drop := range []string{
		"/operator/home", "unix:path=/run/user/1/bus", "10.0.0.1 1 10.0.0.2 22",
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS",
	} {
		if strings.Contains(joined, drop) {
			t.Errorf("OverlayEnv leaked %q in:\n%s", drop, joined)
		}
	}
	if runtime.GOOS == "linux" {
		if !strings.Contains(joined, "DBUS_SESSION_BUS_ADDRESS=/dev/null") || !strings.Contains(joined, "SSH_CONNECTION=") {
			t.Errorf("Windows-style isolation vars not set on linux:\n%s", joined)
		}
	}
}
