package accountenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// QueryUsage runs the official CLI's `usage --json` inside the account's
// isolated home and returns the raw JSON. The daemon dashboard and the CLI
// share this so usage always comes from the official binary.
func QueryUsage(ctx context.Context, home, bin string) (string, error) {
	bin = strings.TrimSpace(bin)
	if bin == "" {
		bin = "agy"
	}
	// The official CLI can take several seconds just to start and refresh its
	// token/account metadata before printing usage, so allow a generous limit.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "usage", "--json")
	cmd.Env = OverlayEnv(os.Environ(), home)
	if info, err := os.Stat(home); err == nil && info.IsDir() {
		cmd.Dir = home
	}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", errors.New("timed out")
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return "", err
		}
		return "", fmt.Errorf("%v: %s", err, msg)
	}
	if strings.TrimSpace(string(out)) == "" {
		return "", errors.New("empty usage output")
	}
	return string(out), nil
}
