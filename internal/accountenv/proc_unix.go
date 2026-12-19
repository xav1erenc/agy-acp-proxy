//go:build !windows

package accountenv

import (
	"os/exec"
	"syscall"
)

func configureLoginProcess(cmd *exec.Cmd) {
	// The CLI owns the terminal for interactive login; keep it in the
	// foreground process group so terminal signals reach it normally.
	cmd.SysProcAttr = &syscall.SysProcAttr{}
}
