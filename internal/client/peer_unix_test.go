//go:build linux || darwin

package client

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/juev/go-cache-lru/internal/config"
)

// fakeDaemon listens on a socket and answers every connection with a hit.
func fakeDaemon(t *testing.T) config.Config {
	t.Helper()
	// t.TempDir may exceed the length limit of socket paths.
	sockDir, err := os.MkdirTemp("", "gcl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	cfg := config.Config{Dir: filepath.Join(t.TempDir(), "cache"), Socket: filepath.Join(sockDir, "s")}
	ln, err := net.Listen("unix", cfg.Socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, `{"ID":1,"DiskPath":"/planted"}`+"\n")
			// macOS forgets the peer once it hangs up, so let the client
			// close first.
			go func() {
				_, _ = io.Copy(io.Discard, conn)
				_ = conn.Close()
			}()
		}
	}()
	return cfg
}

func TestBridgeRefusesDaemonOfAnotherUser(t *testing.T) {
	cfg := fakeDaemon(t)
	orig := peerUID
	t.Cleanup(func() { peerUID = orig })
	peerUID = func(net.Conn) (int, error) { return os.Geteuid() + 1, nil }
	var out bytes.Buffer
	if err := Bridge(cfg, strings.NewReader(""), &out); !errors.Is(err, errUntrusted) {
		t.Errorf("Bridge = %v, want %v", err, errUntrusted)
	}
	if out.Len() > 0 {
		t.Errorf("relayed %q", out.String())
	}
	if _, err := os.Stat(cfg.StateDir()); err == nil {
		t.Error("tried to start a daemon")
	}
}

func TestDialRefusesUnidentifiedDaemon(t *testing.T) {
	cfg := fakeDaemon(t)
	orig := peerUID
	t.Cleanup(func() { peerUID = orig })
	peerUID = func(net.Conn) (int, error) { return 0, errors.New("unavailable") }
	conn, err := Dial(cfg)
	if err == nil {
		_ = conn.Close()
		t.Fatal("Dial accepted a daemon it could not identify")
	}
	// Connect retries unless the daemon is known to be another user's.
	if errors.Is(err, errUntrusted) {
		t.Fatalf("Dial = %v, want a retryable error", err)
	}
}

func TestDialAcceptsOwnDaemon(t *testing.T) {
	cfg := fakeDaemon(t)
	conn, err := Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if uid, err := peerUID(conn); err != nil || uid != os.Geteuid() {
		t.Fatalf("peerUID = %d, %v; want %d", uid, err, os.Geteuid())
	}
}

func TestTrustedUID(t *testing.T) {
	dir := t.TempDir()
	if !trustedUID(os.Geteuid(), filepath.Join(dir, "missing")) {
		t.Error("current user refused")
	}
	if trustedUID(os.Geteuid()+1, dir) || trustedUID(os.Geteuid()+1, filepath.Join(dir, "missing")) {
		t.Error("another user accepted")
	}
	// "/" belongs to root, which stands for the owner of the cache directory.
	if !trustedUID(0, "/") {
		t.Error("owner of the cache directory refused")
	}
}
