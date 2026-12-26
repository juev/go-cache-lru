//go:build linux || darwin

package client

import (
	"fmt"
	"net"
	"os"
	"syscall"
)

// checkPeer refuses a daemon run by another user: the socket may be in a
// shared temp directory, where anyone can create it first and answer with
// files of their choice. Asking the kernel for the peer, unlike looking at
// the owner of the socket file, leaves no moment to swap the socket.
func checkPeer(conn net.Conn, dir string) error {
	uid, err := peerUID(conn)
	if err != nil {
		// Not errUntrusted: the lookup also fails when a daemon that is
		// shutting down has closed the connection, and a retry helps.
		return fmt.Errorf("identify the daemon: %w", err)
	}
	if !trustedUID(uid, dir) {
		return fmt.Errorf("%w: it runs as uid %d", errUntrusted, uid)
	}
	return nil
}

// trustedUID accepts the current user and the owner of the cache directory,
// who controls its contents anyway. The latter keeps "sudo go" working with
// the daemon of the user who called sudo.
func trustedUID(uid int, dir string) bool {
	if uid == os.Geteuid() {
		return true
	}
	info, err := os.Stat(dir)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// peerUID returns the user that listens on the other end of conn. Tests
// replace it.
var peerUID = func(conn net.Conn) (int, error) {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return 0, fmt.Errorf("no peer credentials for %T", conn)
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid int
	var uerr error
	if err := raw.Control(func(fd uintptr) { uid, uerr = sockPeerUID(int(fd)) }); err != nil {
		return 0, err
	}
	return uid, uerr
}
