//go:build !windows

// Package sysutil isolates the small set of OS-specific operations used for
// worker process groups, daemon locking, and detached startup.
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

// SetProcessGroup puts a child in its own process group so termination also
// reaches any helper processes it spawns.
func SetProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func SignalGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, sig)
}

func KillGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// Terminate asks the process group to stop, waits up to grace for done, then
// kills the group. A nil done channel waits the grace period before killing.
func Terminate(cmd *exec.Cmd, done <-chan struct{}, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = SignalGroup(cmd, syscall.SIGTERM)
	if grace <= 0 {
		KillGroup(cmd)
		return
	}
	if done == nil {
		time.Sleep(grace)
		KillGroup(cmd)
		return
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
		KillGroup(cmd)
	}
}

// Detach starts the command in a new session with no controlling terminal.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

type fileLock struct{ f *os.File }

func (l *fileLock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	return l.f.Close()
}

// TerminatePID asks a process to stop gracefully.
func TerminatePID(pid int) error {
	if pid <= 0 {
		return errors.New("invalid pid")
	}
	return syscall.Kill(pid, syscall.SIGTERM)
}

// AcquireLock takes a non-blocking exclusive advisory lock.
func AcquireLock(path string) (io.Closer, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return &fileLock{f: f}, nil
}
