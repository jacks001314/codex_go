//go:build !unix && !windows

package mcp

import (
	"errors"
	"net"
)

// parentSocketHost carries no launcher handle on platforms without a launcher
// transport.
type parentSocketHost struct{}

// prepareHost is a no-op without a launcher process handle.
func (*parentSocket) prepareHost() {}

// parentSocketKeepsMalformedEndpoints drops bindings whose path did not decode.
func parentSocketKeepsMalformedEndpoints() bool {
	return false
}

// parentSocketIsLauncher reports that this platform cannot identify a launcher
// parent, as Rust's None fallback does.
func parentSocketIsLauncher(int) bool {
	return false
}

func (s *parentSocket) connect() (net.Conn, error) {
	return nil, errors.New("launcher-provided MCP sockets are unsupported on this platform")
}
