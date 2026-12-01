//go:build unix && !linux

package mcp

import (
	"errors"
	"net"
)

// checkParentSocketPeer reports that peer PID credentials are unavailable, as
// Rust's UnixStream::peer_cred does when the platform cannot provide a PID.
func checkParentSocketPeer(net.Conn, int, uint32) error {
	return errors.New("MCP socket peer credentials are unsupported on this platform")
}
