// Package client connects go commands and the CLI to the daemon, starting
// the daemon on demand.
package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/juev/go-cache-lru/internal/config"
	"github.com/juev/go-cache-lru/internal/protocol"
	"github.com/juev/go-cache-lru/internal/server"
)

// StartTimeout bounds how long a client waits for an autostarted daemon,
// on top of the shutdown timeout: a previous daemon may still be draining
// its sessions, and opening a large cache scans its index.
const StartTimeout = time.Minute

// errUntrusted means another user listens on the daemon's socket.
var errUntrusted = errors.New("refusing to use a daemon of another user")

// Dial connects to the daemon without starting it.
func Dial(cfg config.Config) (net.Conn, error) {
	conn, err := net.Dial("unix", cfg.Socket)
	if err != nil {
		return nil, err
	}
	if err := checkPeer(conn, cfg.Dir); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socket %s: %w", cfg.Socket, err)
	}
	return conn, nil
}

// Connect connects to the daemon, starting it if it is not running. It
// fails at once if another user holds the socket: a new daemon could not
// take it over.
func Connect(cfg config.Config) (net.Conn, error) {
	if conn, err := Dial(cfg); err == nil || errors.Is(err, errUntrusted) {
		return conn, err
	}
	// Serialize autostart so that a parallel build does not spawn a daemon
	// per go command.
	wait := cfg.DrainTimeout + StartTimeout
	lock, err := server.LockFile(cfg.SpawnLockPath(), wait)
	if err != nil {
		return nil, fmt.Errorf("spawn lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if conn, err := Dial(cfg); err == nil || errors.Is(err, errUntrusted) {
		return conn, err
	}
	if err := spawn(cfg); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		conn, err := Dial(cfg)
		if err == nil || errors.Is(err, errUntrusted) {
			return conn, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("daemon did not start within %v (see %s): %w", wait, cfg.LogPath(), err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func spawn(cfg config.Config) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.StateDir(), 0o700); err != nil {
		return err
	}
	logf, err := openLog(cfg.LogPath())
	if err != nil {
		return err
	}
	defer func() { _ = logf.Close() }()
	cmd := daemonCommand(exe, cfg)
	cmd.Stdout = logf
	cmd.Stderr = logf
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start daemon: %w", err)
	}
	return cmd.Process.Release()
}

// daemonCommand returns the command that runs a daemon with cfg.
func daemonCommand(exe string, cfg config.Config) *exec.Cmd {
	cmd := exec.Command(exe, append(cfg.Args(), "serve")...)
	cmd.Env = append(os.Environ(), config.EnvFilesID+"="+cfg.FilesID)
	cmd.Dir = "/"
	return cmd
}

// maxLog is the size at which the daemon log starts over.
const maxLog = 10 << 20

func openLog(path string) (*os.File, error) {
	if info, err := os.Stat(path); err == nil && info.Size() > maxLog {
		_ = os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
}

// Bridge runs as GOCACHEPROG: it relays the go command's stdin and stdout
// to a daemon session and returns when the daemon ends the session.
func Bridge(cfg config.Config, stdin io.Reader, stdout io.Writer) error {
	conn, err := Connect(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	protocol.SetBuffers(conn)

	// Ctrl-C reaches the whole process group. The go command shuts the
	// cache down itself by closing our stdin, so keep relaying until then
	// instead of dying with requests in flight.
	signal.Ignore(os.Interrupt, syscall.SIGQUIT)

	go func() {
		_, _ = io.Copy(conn, stdin)
		// The go command closed stdin: end the session.
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
	}()
	if _, err := io.Copy(stdout, conn); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

// Call sends one control command and decodes its payload into v.
func Call(conn net.Conn, cmd protocol.Cmd, v any) error {
	r := protocol.NewResponseReader(conn)
	hello, err := r.Next()
	if err != nil {
		return fmt.Errorf("read handshake: %w", err)
	}
	if len(hello.KnownCommands) == 0 {
		return errors.New("unexpected handshake from daemon")
	}
	w := protocol.NewWriter(conn)
	if err := w.WriteRequest(&protocol.Request{ID: 1, Command: cmd}); err != nil {
		return err
	}
	res, err := r.Next()
	if err != nil {
		return err
	}
	if res.Err != "" {
		return errors.New(res.Err)
	}
	if v == nil {
		return nil
	}
	return json.Unmarshal(res.Data, v)
}
