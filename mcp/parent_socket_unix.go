//go:build unix

package mcp

import (
	"errors"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// parentSocketHost carries no launcher handle on Unix; the peer's PID and UID
// are checked per connection instead.
type parentSocketHost struct{}

// prepareHost is a no-op without a launcher process handle.
func (*parentSocket) prepareHost() {}

// parentSocketKeepsMalformedEndpoints drops bindings whose path did not decode,
// as Rust's PathBuf field does outside Windows (Rust #66317).
func parentSocketKeepsMalformedEndpoints() bool {
	return false
}

// parentSocketIsLauncher reports whether pid is this process's parent.
func parentSocketIsLauncher(pid int) bool {
	return pid > 0 && pid == os.Getppid()
}

// connect checks the containing directory and the host's identity before the
// client sends any MCP traffic (Rust #64828 parent_socket.rs).
func (s *parentSocket) connect() (net.Conn, error) {
	if s == nil || !filepath.IsAbs(s.Path) || s.PID <= 0 {
		return nil, errors.New("MCP socket requires an absolute path and positive host PID")
	}
	uid := uint32(unix.Geteuid())
	parent := filepath.Dir(s.Path)
	var dir unix.Stat_t
	if err := unix.Lstat(parent, &dir); err != nil {
		return nil, err
	}
	if dir.Mode&unix.S_IFMT != unix.S_IFDIR || dir.Uid != uid || dir.Mode&0o777 != 0o700 {
		return nil, errors.New("MCP socket requires a user-owned directory with mode 0700")
	}
	conn, err := net.Dial("unix", s.Path)
	if err != nil {
		return nil, err
	}
	if err := checkParentSocketPeer(conn, s.PID, uid); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
