//go:build windows

package mcp

import (
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// parentMCPPipePrefix is the only pipe namespace a launcher may advertise
// (Rust #66317 requires a local Codex named pipe).
const parentMCPPipePrefix = `\\.\pipe\codex-mcp-`

// Launcher pipe failures, named so callers and tests can classify them.
var (
	errInvalidParentMCPPipeAddress = errors.New("Invalid local MCP pipe address")
	errUnverifiedMCPLaunchHost     = errors.New("Could not verify MCP launch host")
	errMCPPipeOwnerMismatch        = errors.New("MCP pipe owner differs from launch host")
	errMCPPipeLogonSessionMismatch = errors.New("MCP pipe owner is in a different logon session")
)

// parentSocketOpenRetryWindow bounds how long a burst of connections waits for
// a free pipe instance.
const (
	parentSocketOpenRetryWindow = time.Second
	parentSocketOpenRetryDelay  = 10 * time.Millisecond
)

// tokenStatistics mirrors TOKEN_STATISTICS for the logon session comparison.
type tokenStatistics struct {
	TokenID            windows.LUID
	AuthenticationID   windows.LUID
	ExpirationTime     int64
	TokenType          uint32
	ImpersonationLevel uint32
	DynamicCharged     uint32
	DynamicAvailable   uint32
	GroupCount         uint32
	PrivilegeCount     uint32
	ModifiedID         windows.LUID
}

// processBasicInformation mirrors PROCESS_BASIC_INFORMATION for the inherited
// parent lookup that Windows does not expose through the Win32 API.
type processBasicInformation struct {
	ExitStatus                   uintptr
	PebBaseAddress               uintptr
	AffinityMask                 uintptr
	BasePriority                 uintptr
	UniqueProcessID              uintptr
	InheritedFromUniqueProcessID uintptr
}

// parentSocketHost holds the launcher process handle. A zero handle means the
// advertised host could not be verified.
type parentSocketHost struct {
	handle windows.Handle
}

func (s *parentSocket) prepareHost() {
	if s == nil || s.PID <= 0 {
		return
	}
	expected, parseErr := strconv.ParseUint(strings.TrimSpace(s.CreationTime), 10, 64)
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(s.PID))
	if err != nil {
		return
	}
	if parseErr != nil {
		_ = windows.CloseHandle(process)
		return
	}
	ticks, err := processCreationTicks(process)
	if err != nil || ticks != expected {
		_ = windows.CloseHandle(process)
		return
	}
	s.host.handle = process
}

// processCreationTicks reads the host's creation time so a reused PID cannot
// inherit the previous host's trust.
func processCreationTicks(process windows.Handle) (uint64, error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &creation, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	return uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime), nil
}

// parentSocketKeepsMalformedEndpoints keeps bindings whose endpoint fields did
// not decode; Windows validates them when connecting (Rust #66317).
func parentSocketKeepsMalformedEndpoints() bool {
	return true
}

// parentSocketIsLauncher reports whether pid created this process, which is
// what Windows exposes as the inherited parent process id.
func parentSocketIsLauncher(pid int) bool {
	if pid <= 0 {
		return false
	}
	parent, ok := inheritedParentPID()
	return ok && parent == uint32(pid)
}

func inheritedParentPID() (uint32, bool) {
	process, err := windows.GetCurrentProcess()
	if err != nil {
		return 0, false
	}
	var info processBasicInformation
	status := windows.NtQueryInformationProcess(
		process,
		0,
		unsafe.Pointer(&info),
		uint32(unsafe.Sizeof(info)),
		nil,
	)
	// An NTSTATUS with the high bit set is a failure; informational statuses
	// still leave a usable buffer (Rust compares the status against zero).
	if status != nil {
		nt, ok := status.(windows.NTStatus)
		if !ok || uint32(nt) >= 1<<31 {
			return 0, false
		}
	}
	if info.InheritedFromUniqueProcessID == 0 || info.InheritedFromUniqueProcessID > uintptr(^uint32(0)) {
		return 0, false
	}
	return uint32(info.InheritedFromUniqueProcessID), true
}

// connect authenticates every new pipe instance before the MCP client sends any
// traffic (Rust #66317).
func (s *parentSocket) connect() (net.Conn, error) {
	if s == nil || s.PID <= 0 || !validParentMCPPipePath(s.Path) {
		return nil, errInvalidParentMCPPipeAddress
	}
	if s.host.handle == 0 {
		return nil, errUnverifiedMCPLaunchHost
	}
	pipe, err := openParentMCPPipe(s.Path)
	if err != nil {
		return nil, err
	}
	var serverPID uint32
	if err := windows.GetNamedPipeServerProcessId(pipe, &serverPID); err != nil {
		_ = windows.CloseHandle(pipe)
		return nil, err
	}
	if serverPID != uint32(s.PID) {
		_ = windows.CloseHandle(pipe)
		return nil, errMCPPipeOwnerMismatch
	}
	hostLogon, err := processLogonSession(s.host.handle)
	if err != nil {
		_ = windows.CloseHandle(pipe)
		return nil, err
	}
	process, err := windows.GetCurrentProcess()
	if err != nil {
		_ = windows.CloseHandle(pipe)
		return nil, err
	}
	ownLogon, err := processLogonSession(process)
	if err != nil {
		_ = windows.CloseHandle(pipe)
		return nil, err
	}
	if hostLogon != ownLogon {
		_ = windows.CloseHandle(pipe)
		return nil, errMCPPipeLogonSessionMismatch
	}
	return &parentMCPPipeConn{handle: pipe, path: s.Path}, nil
}

// validParentMCPPipePath accepts only \\.\pipe\codex-mcp-<lowercase UUIDv4>.
func validParentMCPPipePath(path string) bool {
	if !strings.HasPrefix(path, parentMCPPipePrefix) {
		return false
	}
	name := path[len(parentMCPPipePrefix):]
	if len(name) != 36 {
		return false
	}
	for index := 0; index < len(name); index++ {
		char := name[index]
		switch index {
		case 8, 13, 18, 23:
			if char != '-' {
				return false
			}
			continue
		case 14:
			if char != '4' {
				return false
			}
			continue
		case 19:
			if char != '8' && char != '9' && char != 'a' && char != 'b' {
				return false
			}
			continue
		}
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

// openParentMCPPipe opens one pipe instance, retrying only while every instance
// is busy so a connection burst never turns into an identity failure.
func openParentMCPPipe(path string) (windows.Handle, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	deadline := time.Now().Add(parentSocketOpenRetryWindow)
	for {
		handle, err := windows.CreateFile(
			pathPtr,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION,
			0,
		)
		if err == nil {
			return handle, nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			return 0, err
		}
		time.Sleep(parentSocketOpenRetryDelay)
	}
}

func processLogonSession(process windows.Handle) (windows.LUID, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return windows.LUID{}, err
	}
	defer func() { _ = token.Close() }()
	var stats tokenStatistics
	var size uint32
	if err := windows.GetTokenInformation(
		token,
		windows.TokenStatistics,
		(*byte)(unsafe.Pointer(&stats)),
		uint32(unsafe.Sizeof(stats)),
		&size,
	); err != nil {
		return windows.LUID{}, err
	}
	return stats.AuthenticationID, nil
}

// parentMCPPipeConn adapts a connected named pipe to net.Conn. The MCP client
// only reads, writes and closes, so deadlines are accepted and ignored like the
// launcher socket's other transports.
type parentMCPPipeConn struct {
	handle windows.Handle
	path   string
}

func (c *parentMCPPipeConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var read uint32
	err := windows.ReadFile(c.handle, p, &read, nil)
	if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
		return int(read), io.EOF
	}
	if err != nil {
		return int(read), err
	}
	return int(read), nil
}

func (c *parentMCPPipeConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var written uint32
	if err := windows.WriteFile(c.handle, p, &written, nil); err != nil {
		if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
			return int(written), io.ErrClosedPipe
		}
		return int(written), err
	}
	return int(written), nil
}

func (c *parentMCPPipeConn) Close() error {
	if c.handle == 0 {
		return nil
	}
	handle := c.handle
	c.handle = 0
	return windows.CloseHandle(handle)
}

func (c *parentMCPPipeConn) LocalAddr() net.Addr  { return parentMCPPipeAddr(c.path) }
func (c *parentMCPPipeConn) RemoteAddr() net.Addr { return parentMCPPipeAddr(c.path) }

func (c *parentMCPPipeConn) SetDeadline(time.Time) error      { return nil }
func (c *parentMCPPipeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *parentMCPPipeConn) SetWriteDeadline(time.Time) error { return nil }

type parentMCPPipeAddr string

func (a parentMCPPipeAddr) Network() string { return "pipe" }
func (a parentMCPPipeAddr) String() string  { return string(a) }
