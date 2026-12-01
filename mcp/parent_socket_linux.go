//go:build linux

package mcp

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

// checkParentSocketPeer verifies the listener's PID and UID with SO_PEERCRED.
func checkParentSocketPeer(conn net.Conn, pid int, uid uint32) error {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("MCP socket did not produce a Unix connection")
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return err
	}
	var peer *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		peer, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if peer == nil {
		return errors.New("MCP socket did not report peer credentials")
	}
	if int(peer.Pid) != pid || peer.Uid != uid {
		return errors.New("MCP socket owner differs from launch host")
	}
	return nil
}
