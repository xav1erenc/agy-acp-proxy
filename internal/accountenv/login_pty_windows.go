//go:build windows

package accountenv

import (
	"errors"
	"os/exec"
)

// ptySupported reports whether agy can be given a pseudo-terminal. Windows
// login attaches the console directly instead.
func ptySupported() bool { return false }

// errNoPTY is returned if the pseudo-terminal path is ever reached on
// Windows; Login guards against that with ptySupported.
var errNoPTY = errors.New("PTY login is not supported on Windows")

func loginWithPTY(cmd *exec.Cmd, opt LoginOptions) error {
	return errNoPTY
}
