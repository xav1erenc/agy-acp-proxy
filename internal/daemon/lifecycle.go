package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xav1erenc/agy-acp-proxy/internal/acp"
	"github.com/xav1erenc/agy-acp-proxy/internal/config"
	"github.com/xav1erenc/agy-acp-proxy/internal/sysutil"
)

// ShimOptions configures the stdio shim.
type ShimOptions struct {
	Paths     config.Paths
	Pin       string
	In        io.Reader
	Out       io.Writer
	AutoStart bool
}

func dialTimeout(ctx context.Context, path string, timeout time.Duration) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return dialTransport(dctx, path)
}

// RunShim connects stdio to the daemon, auto-starting it if requested, and
// relays raw newline-delimited ACP bytes without interpreting them.
func RunShim(ctx context.Context, opts ShimOptions) error {
	if opts.In == nil {
		opts.In = os.Stdin
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	cfg, err := config.Load(opts.Paths.ConfigFile)
	if err != nil {
		return err
	}
	socket := EffectiveSocket(opts.Paths, cfg)

	conn, err := dialTimeout(ctx, socket, 350*time.Millisecond)
	if err != nil && opts.AutoStart {
		if serr := StartDaemon(ctx, opts.Paths); serr != nil {
			return fmt.Errorf("start daemon: %w", serr)
		}
		conn, err = dialTimeout(ctx, socket, 2*time.Second)
	}
	if err != nil {
		return fmt.Errorf("connect to daemon at %s: %w", socket, err)
	}

	cwd, _ := os.Getwd()
	hs, _ := json.Marshal(shimHandshake{Shim: 1, Pin: opts.Pin, Cwd: cwd})
	if err := acp.WriteLine(conn, hs); err != nil {
		_ = conn.Close()
		return fmt.Errorf("send shim handshake: %w", err)
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	ackLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("read shim handshake: %w", err)
	}
	var ack controlAck
	if err := json.Unmarshal([]byte(strings.TrimSpace(ackLine)), &ack); err != nil {
		_ = conn.Close()
		return fmt.Errorf("decode shim handshake: %w", err)
	}
	if !ack.OK {
		_ = conn.Close()
		if ack.Error == "" {
			ack.Error = "daemon rejected the connection"
		}
		return errors.New(ack.Error)
	}

	inDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(conn, opts.In)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = conn.Close()
		}
		close(inDone)
	}()
	outErr := make(chan error, 1)
	go func() {
		_, err := io.Copy(opts.Out, br)
		outErr <- err
	}()

	select {
	case <-ctx.Done():
		_ = conn.Close()
		return ctx.Err()
	case err := <-outErr:
		_ = conn.Close()
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
			return err
		}
		return nil
	case <-inDone:
		// The ACP client closed stdin. Give the daemon a brief window to flush
		// and close, then exit.
		select {
		case err := <-outErr:
			_ = conn.Close()
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				return err
			}
			return nil
		case <-ctx.Done():
			_ = conn.Close()
			return nil
		case <-time.After(2 * time.Second):
			_ = conn.Close()
			return nil
		}
	}
}

// StartDaemon launches a detached `daemon run` process and waits for its
// socket/named pipe to accept connections.
func StartDaemon(ctx context.Context, paths config.Paths) error {
	cfg, err := config.Load(paths.ConfigFile)
	if err != nil {
		return err
	}
	socket := EffectiveSocket(paths, cfg)
	if _, err := dialTimeout(ctx, socket, 200*time.Millisecond); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(paths.LogFile), 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(paths.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon log: %w", err)
	}
	defer lf.Close()
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	cmd := exec.Command(exe, "daemon", "run")
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = lf
	cmd.Stderr = lf
	sysutil.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch daemon: %w", err)
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if conn, err := dialTimeout(ctx, socket, 250*time.Millisecond); err == nil {
			_ = conn.Close()
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon did not open %s in time (see %s)", socket, paths.LogFile)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// NotifyReload asks a running daemon to reload its configuration.
func NotifyReload(ctx context.Context, socket string) error {
	conn, err := dialTimeout(ctx, socket, 500*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	hs, _ := json.Marshal(shimHandshake{Control: "reload"})
	if err := acp.WriteLine(conn, hs); err != nil {
		return err
	}
	line, err := acp.NewReader(conn, 1<<20).Read()
	if err != nil {
		return err
	}
	var ack controlAck
	if err := json.Unmarshal(line, &ack); err != nil {
		return err
	}
	if !ack.OK {
		return errors.New(ack.Error)
	}
	return nil
}

// QueryStatus retrieves the running daemon's diagnostic status.
func QueryStatus(ctx context.Context, socket string) (*Status, error) {
	conn, err := dialTimeout(ctx, socket, 500*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	hs, _ := json.Marshal(shimHandshake{Control: "status"})
	if err := acp.WriteLine(conn, hs); err != nil {
		return nil, err
	}
	line, err := acp.NewReader(conn, 16<<20).Read()
	if err != nil {
		return nil, err
	}
	var st Status
	if err := json.Unmarshal(line, &st); err != nil {
		return nil, err
	}
	if !st.OK {
		if st.Error == "" {
			st.Error = "daemon returned an error"
		}
		return nil, errors.New(st.Error)
	}
	return &st, nil
}

// RequestShutdown asks a running daemon to shut down through its control
// endpoint.
func RequestShutdown(ctx context.Context, socket string) error {
	conn, err := dialTimeout(ctx, socket, 500*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	hs, _ := json.Marshal(shimHandshake{Control: "shutdown"})
	if err := acp.WriteLine(conn, hs); err != nil {
		return err
	}
	line, err := acp.NewReader(conn, 1<<20).Read()
	if err != nil {
		return err
	}
	var ack controlAck
	if err := json.Unmarshal(line, &ack); err != nil {
		return err
	}
	if !ack.OK {
		return errors.New(ack.Error)
	}
	return nil
}

// DaemonReachable reports whether the control endpoint answers.
func DaemonReachable(ctx context.Context, socket string) bool {
	conn, err := dialTimeout(ctx, socket, 250*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// ReadPID reads the daemon pid file, returning 0 when absent or invalid.
func ReadPID(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// StopDaemon gracefully stops a running daemon, falling back to a process
// signal if the control endpoint does not shut it down in time.
func StopDaemon(ctx context.Context, paths config.Paths) error {
	cfg, err := config.Load(paths.ConfigFile)
	if err != nil {
		return err
	}
	socket := EffectiveSocket(paths, cfg)
	reachable := DaemonReachable(ctx, socket)
	if !reachable {
		if pid := ReadPID(paths.PIDFile); pid == 0 {
			return errors.New("daemon is not running")
		}
		return errors.New("daemon is not reachable (stale pid file?); not signalling an unverified process")
	}
	_ = RequestShutdown(ctx, socket)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if !DaemonReachable(ctx, socket) {
			_ = os.Remove(paths.PIDFile)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if pid := ReadPID(paths.PIDFile); pid > 0 {
		_ = sysutil.TerminatePID(pid)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !DaemonReachable(ctx, socket) {
			_ = os.Remove(paths.PIDFile)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return errors.New("daemon did not stop in time")
}
