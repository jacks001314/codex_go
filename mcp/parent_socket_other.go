//go:build !unix

package mcp

import (
	"errors"
	"net"
)

func (s *parentSocket) connect() (net.Conn, error) {
	return nil, errors.New("launcher-provided MCP sockets are unsupported on this platform")
}
