//go:build windows

// Package sysutil contains OS-specific process and lock helpers.
package sysutil

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

var ErrLocked = errors.New("daemon lock is already held")

func SetProcessGroup(cmd *exec.Cmd) {}

func SignalGroup(cmd *exec.Cmd, sig int) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func KillGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func Terminate(cmd *exec.Cmd, done <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(grace):
	}
}

// Detach starts the daemon without inheriting the CLI's console.
func Detach(cmd *exec.Cmd) {
	const (
		createNewProcessGroup = 0x00000200
		detachedProcess       = 0x00000008
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup | detachedProcess}
}

// TerminatePID stops a process on Windows; the daemon's control channel is
// the primary graceful shutdown path.
func TerminatePID(pid int) error {
	if pid <= 0 {
		return errors.New("invalid pid")
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// AcquireLock uses an exclusive lock file on Windows; stale files are removed
// by daemon startup after verifying no listener is active.
func AcquireLock(path string) (io.Closer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return &removeOnClose{f: f, path: path}, nil
}

type removeOnClose struct {
	f    *os.File
	path string
}

func (r *removeOnClose) Close() error {
	_ = r.f.Close()
	return os.Remove(r.path)
}
