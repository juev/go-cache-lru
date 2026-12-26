//go:build !linux && !darwin

package client

import "net"

// checkPeer accepts every daemon.
// shortcut: relies on the temp directory being private, as on Windows; add
// peer credentials before releasing for a system where it is shared.
func checkPeer(net.Conn, string) error { return nil }
