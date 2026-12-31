package execserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex_go/envutil"
	"codex_go/install"
	"codex_go/network"
	"codex_go/processgroup"
	"codex_go/sandbox"
	"codex_go/shell"
	"codex_go/utils"
	"codex_go/websocketauth"
	"github.com/google/uuid"
)

const (
	MethodInitialize              = "initialize"
	MethodInitialized             = "initialized"
	MethodEnvironmentInfo         = "environment/info"
	MethodEnvironmentStatus       = "environment/status"
	MethodEnvironmentConfigRead   = "environmentConfig/read"
	MethodProcessStart            = "process/start"
	MethodProcessRead             = "process/read"
	MethodProcessWrite            = "process/write"
	MethodProcessTerminate        = "process/terminate"
	MethodProcessSignal           = "process/signal"
	MethodProcessOutput           = "process/output"
	MethodProcessExited           = "process/exited"
	MethodProcessClosed           = "process/closed"
	MethodFSReadFile              = "fs/readFile"
	MethodFSOpen                  = "fs/open"
	MethodFSReadBlock             = "fs/readBlock"
	MethodFSWriteBlock            = "fs/writeBlock"
	MethodFSClose                 = "fs/close"
	MethodFSWriteFile             = "fs/writeFile"
	MethodFSCreateDirectory       = "fs/createDirectory"
	MethodFSGetMetadata           = "fs/getMetadata"
	MethodFSGetMetadataBatch      = "fs/getMetadataBatch"
	MethodFSWatchMissing          = "fs/watchMissing"
	MethodFSMissingChanged        = "fs/missingChanged"
	MethodFSCanonicalize          = "fs/canonicalize"
	MethodFSReadDirectory         = "fs/readDirectory"
	MethodFSWalk                  = "fs/walk"
	MethodFSRemove                = "fs/remove"
	MethodFSCopy                  = "fs/copy"
	MethodHTTPRequest             = "http/request"
	MethodCapabilityRootsDiscover = "capabilityRoots/discoverV1"
	// MethodCapabilitiesDiscover is retained as a source-compatible name for Go callers.
	MethodCapabilitiesDiscover   = MethodCapabilityRootsDiscover
	MethodCapabilitiesDiscoverV2 = "capabilities/discoverV2"
	MethodHTTPRequestBodyDelta   = "http/request/bodyDelta"
	MethodStreamControl          = "rpc/streamControl"
)

func (s *ProcessSandboxType) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch ProcessSandboxType(value) {
	case ProcessSandboxNone, ProcessSandboxMacosSeatbelt, ProcessSandboxLinuxSeccomp,
		ProcessSandboxWindowsRestrictedToken, ProcessSandboxWindowsMxc:
		*s = ProcessSandboxType(value)
		return nil
	default:
		return fmt.Errorf("unsupported process sandbox type %q", value)
	}
}

const (
	maxWalkDepth                  = 64
	maxWalkDirectories            = 10000
	maxWalkEntries                = 50000
	maxWalkResponseBytes          = 4 * 1024 * 1024
	walkResponseItemOverhead      = 64
	retainedOutputBytesPerProcess = 1024 * 1024
	retainedWriteIDsPerProcess    = 4096
	// Rust #49702 renamed the exec-server file-read terminology to file
	// handles: the per-connection open-file bound is MAX_OPEN_FILES and the
	// handle-id byte bound is MAX_FILE_HANDLE_ID_BYTES.
	maxOpenFiles         = 128
	maxFileHandleIDBytes = 32
	fileReadChunkSize    = 1024 * 1024
	fileWriteChunkSize   = 1024 * 1024
	maxReadFileBytes     = 512 * 1024 * 1024
)

// fs/open modes (Rust #50177). Read is the default for legacy callers.
const (
	fsOpenModeRead    = "read"
	fsOpenModeReplace = "replace"
)

// FSOpenModeReplace is the wire value of Rust's `FsOpenMode::Replace`: an open
// that creates or truncates the target for positional writes (Rust #50177).
// A replacement open requires the executor's `file_write_streaming` capability.
const FSOpenModeReplace = fsOpenModeReplace

// FileWriteChunkSize is the largest block a replacement open accepts, and the
// size a streamed writer sends per `fs/writeBlock` (Rust `FILE_WRITE_CHUNK_SIZE`,
// codex-rs/file-system/src/lib.rs:661, upstream #54505 `a45b8ccb01`).
const FileWriteChunkSize = fileWriteChunkSize

// FileReadChunkSize is the largest block a streamed read yields (Rust
// `FILE_READ_CHUNK_SIZE`, codex-rs/file-system/src/lib.rs:658
// `ExecutorFileSystem::read_file_stream`, upstream #54674 `e7de1f4440`).
const FileReadChunkSize = fileReadChunkSize

var execServerExitedProcessRetention = 30 * time.Second

// execServerExitOutputGrace mirrors Rust #65017
// (exec-server/src/local_process.rs): a reported exit waits only briefly for the
// sandbox denial diagnostics that trailing output can carry. A detached child
// keeps its output streams open, so the exit cannot wait for them to close.
const execServerExitOutputGrace = 20 * time.Millisecond

type RequestID struct {
	value any
}

func (id *RequestID) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return errors.New("request id must be a string or integer")
	}
	if data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		id.value = value
		return nil
	}
	var value json.Number
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	integer, err := value.Int64()
	if err != nil {
		return errors.New("request id must be a string or integer")
	}
	id.value = integer
	return nil
}

func (id RequestID) MarshalJSON() ([]byte, error) {
	switch value := id.value.(type) {
	case nil:
		return []byte("null"), nil
	case string:
		return json.Marshal(value)
	case json.Number:
		return []byte(value.String()), nil
	case int:
		return json.Marshal(value)
	case int64:
		return json.Marshal(value)
	default:
		return json.Marshal(fmt.Sprint(value))
	}
}

func (id *RequestID) IsZero() bool {
	return id == nil || id.value == nil
}

type request struct {
	ID           RequestID       `json:"id"`
	Method       string          `json:"method"`
	Params       json.RawMessage `json:"params,omitempty"`
	TraceContext *TraceContext   `json:"traceContext,omitempty"`
}

type notification struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type response struct {
	ID           RequestID     `json:"id"`
	Result       any           `json:"result,omitempty"`
	Error        *rpcError     `json:"error,omitempty"`
	TraceContext *TraceContext `json:"traceContext,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	// Data carries the optional structured error payload. Rust parity:
	// #61358 attaches a tagged ProcessStartErrorData here for process/start.
	Data json.RawMessage `json:"data,omitempty"`
}

type requestFailure struct {
	code    int
	message string
	data    json.RawMessage
}

func (e *requestFailure) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

type Server struct {
	mu        sync.Mutex
	processes map[string]*processState
	handles   map[string]*fileHandleEntry
	// fileSlots bounds both registered handles and in-flight opens, so a burst
	// of concurrent opens cannot exceed the per-connection limit (Rust #50162).
	fileSlots  chan struct{}
	httpClient *http.Client
	requests   *serverRequestSender
	// webSocketAuth gates incoming WebSocket upgrades when configured (Rust
	// #47601). A nil or unconfigured policy keeps the listener unauthenticated.
	webSocketAuth *websocketauth.Policy

	registryMu         sync.Mutex
	sessions           map[string]*serverSessionEntry
	detachedSessionTTL time.Duration

	// dispatchLimit is the maximum number of client requests processed
	// concurrently on one connection (Rust #67263's `--concurrent-requests`, 32 by
	// default; 1 keeps sequential dispatch). Filesystem mutations still follow
	// arrival order through the write-order lanes.
	dispatchLimit atomic.Int32

	// forwardDestination mirrors Rust's exec-server Forwarder destination: when
	// set, every accepted Noise relay stream is bridged to that WebSocket
	// instead of being served by this executor (codex-rs/exec-server/src/forward.rs).
	forwardDestination string

	// preferMXC mirrors Rust ExecServerRuntimeOptions::prefer_mxc: only the
	// sandbox preference from startup `features.prefer_mxc` flags, never other
	// startup configuration or secrets. It is surfaced to
	// `environmentConfig/read` as a session-flags layer.
	preferMXC *bool
	// proxyPrivateIPsViaUpstream mirrors Rust #48568
	// ExecServerRuntimeOptions::proxy_private_ips_via_upstream: a trusted
	// startup routing bit that lets permitted private IP destinations use the
	// configured upstream proxy. It is carried into the executor-local managed
	// network proxy launch; request policy still controls destination access.
	proxyPrivateIPsViaUpstream bool
	// linuxSandboxTransparentTCP mirrors Rust #61372
	// ExecServerRuntimeOptions::linux_sandbox_transparent_tcp: route managed
	// Linux command traffic through the transparent TCP adapter. Request policy
	// is unaffected.
	linuxSandboxTransparentTCP bool
	// tcpUpstreamProxy mirrors Rust #61372
	// ExecServerRuntimeOptions::tcp_upstream_proxy: the trusted mandatory HTTP
	// CONNECT next hop for opaque SOCKS TCP. It is never read from a request.
	tcpUpstreamProxy *network.TcpUpstreamProxy
	// environmentConfigReader implements `environmentConfig/read`
	// (execserver/environment_config_read.go). It is nil on a bare stub, which
	// is why the advertised capability follows this field.
	environmentConfigReader EnvironmentConfigReader
	// allowedSymlinkedCodexHome is the macOS Seatbelt opt-out the execution
	// host resolved from its top-level user config (Rust #42716). It is
	// trusted startup state, never read from a request.
	allowedSymlinkedCodexHome string
	// codexLinuxSandboxExe is the host runtime's Linux sandbox launcher
	// (Rust #61138 ExecServerRuntimeOptions::codex_linux_sandbox_exe). It is
	// trusted executor startup state and only grants the helper executable
	// itself; it never expands the workspace or network policy.
	codexLinuxSandboxExe string
	// linuxSandboxPIDNamespace is the trusted startup-only Linux PID namespace
	// policy (Rust #47989 ExecServerRuntimeOptions). Repository config, command
	// environments and request payloads never select it.
	linuxSandboxPIDNamespace string
	v2Discovery              *v2DiscoveryManager
	shellSnapshots           *shellSnapshotManager
	credentialBrokers        network.RemoteCredentialBrokerCache
	// missingWatch holds the newest missing-path observation for this
	// connection (Rust #57598 missing_watch.rs).
	missingWatch missingWatchState
	// registrationMu guards the registry-issued executor identity used only
	// for telemetry attribution (Rust #42373).
	registrationMu       sync.Mutex
	executorRegistration *executorRegistrationIdentity
}

// SetPreferMXC records the startup CLI sandbox preference
// (`-c features.prefer_mxc=<bool>`), mirroring Rust
// exec_server_command.rs: only this value is retained from startup overrides.
// SetForwardDestination mirrors Rust exec-server forwarding: a non-empty URL
// bridges every Noise relay stream to that exec-server WebSocket instead of
// serving it locally.
func (s *Server) SetForwardDestination(url string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forwardDestination = strings.TrimSpace(url)
}

// forwardDestinationURL reports the configured forwarding destination.
func (s *Server) forwardDestinationURL() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forwardDestination
}

func (s *Server) SetPreferMXC(value *bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if value == nil {
		s.preferMXC = nil
		return
	}
	retained := *value
	s.preferMXC = &retained
}

func (s *Server) preferMXCValue() *bool {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.preferMXC
}

// SetProxyPrivateIPsViaUpstream records the trusted startup routing flag from
// `codex exec-server --proxy-private-ips-via-upstream`
// (Rust #48568, exec-server/src/process_sandbox.rs). Request policy is
// unaffected: destination allowlists and denylists still decide access.
func (s *Server) SetProxyPrivateIPsViaUpstream(enabled bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proxyPrivateIPsViaUpstream = enabled
}

func (s *Server) proxyPrivateIPsViaUpstreamValue() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proxyPrivateIPsViaUpstream
}

// SetLinuxSandboxTransparentTCP records the trusted startup option that routes
// managed Linux sandbox TCP through the transparent adapter (Rust #61372).
func (s *Server) SetLinuxSandboxTransparentTCP(enabled bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.linuxSandboxTransparentTCP = enabled
}

func (s *Server) linuxSandboxTransparentTCPValue() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linuxSandboxTransparentTCP
}

// SetTcpUpstreamProxy records the trusted executor-provisioned HTTP CONNECT
// next hop for opaque SOCKS TCP (Rust #61372). The wire policy cannot set or
// clear it.
func (s *Server) SetTcpUpstreamProxy(proxy *network.TcpUpstreamProxy) {
	if s == nil {
		return
	}
	var cloned *network.TcpUpstreamProxy
	if proxy != nil {
		value := *proxy
		cloned = &value
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tcpUpstreamProxy = cloned
}

func (s *Server) tcpUpstreamProxyValue() *network.TcpUpstreamProxy {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tcpUpstreamProxy == nil {
		return nil
	}
	value := *s.tcpUpstreamProxy
	return &value
}

// SetAllowedSymlinkedCodexHome records the host-resolved macOS Seatbelt
// opt-out (Rust #42716). Other platforms ignore the value in sandbox setup.
func (s *Server) SetAllowedSymlinkedCodexHome(path string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowedSymlinkedCodexHome = strings.TrimSpace(path)
}

func (s *Server) allowedSymlinkedCodexHomeValue() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowedSymlinkedCodexHome
}

// SetCodexLinuxSandboxExe records the Linux sandbox launcher used by process
// and filesystem-helper sandbox plans. Other platforms keep the value empty.
func (s *Server) SetCodexLinuxSandboxExe(path string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codexLinuxSandboxExe = strings.TrimSpace(path)
}

func (s *Server) codexLinuxSandboxExeValue() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codexLinuxSandboxExe
}

// SetLinuxSandboxPIDNamespace records the trusted startup-only Linux PID
// namespace policy (Rust #47989): "isolate" (default) or "inherit".
func (s *Server) SetLinuxSandboxPIDNamespace(mode string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.linuxSandboxPIDNamespace = strings.TrimSpace(mode)
}

func (s *Server) linuxSandboxPIDNamespaceValue() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linuxSandboxPIDNamespace
}

func (s *Server) applyFSSandboxRuntimeOptions(sandboxContext *FileSystemSandboxContext) {
	if sandboxContext == nil {
		return
	}
	sandboxContext.allowedSymlinkedCodexHome = s.allowedSymlinkedCodexHomeValue()
	sandboxContext.codexLinuxSandboxExe = s.codexLinuxSandboxExeValue()
	sandboxContext.linuxSandboxPIDNamespace = s.linuxSandboxPIDNamespaceValue()
}

// SetAllowedSymlinkedCodexHome attaches the trusted host-resolved macOS
// Seatbelt opt-out to an in-process filesystem sandbox context (Rust #42716).
// It is not serialized; remote executors resolve their own value.
func (c *FileSystemSandboxContext) SetAllowedSymlinkedCodexHome(path string) {
	if c == nil {
		return
	}
	c.allowedSymlinkedCodexHome = strings.TrimSpace(path)
}

// SetCodexLinuxSandboxExe attaches the trusted Linux sandbox launcher to an
// in-process filesystem sandbox context. Remote executors resolve their own
// value; the field is never serialized.
func (c *FileSystemSandboxContext) SetCodexLinuxSandboxExe(path string) {
	if c == nil {
		return
	}
	c.codexLinuxSandboxExe = strings.TrimSpace(path)
}

// SetLinuxSandboxPIDNamespace attaches the trusted startup-only Linux PID
// namespace policy to an in-process filesystem sandbox context (Rust #47989).
func (c *FileSystemSandboxContext) SetLinuxSandboxPIDNamespace(mode string) {
	if c == nil {
		return
	}
	c.linuxSandboxPIDNamespace = strings.TrimSpace(mode)
}

type fileHandleEntry struct {
	file *os.File
	// opening marks a reserved ID whose file is still being opened. The opener
	// owns the slot until it installs the file or aborts, so closing the ID
	// early frees the name without returning capacity (Rust #66615).
	opening bool
	// refs counts in-flight reads and writes that still hold the descriptor.
	// Closing a handle releases its slot immediately, but the descriptor stays
	// open until the last operation drops its pin (Rust #50162 Arc<File>).
	refs    int
	retired bool
}

type serverSessionEntry struct {
	id                   string
	server               *Server
	connectionID         string
	detachedConnectionID string
	detachedExpiresAt    time.Time
}

type processState struct {
	id                   string
	cmd                  *exec.Cmd
	stdin                io.WriteCloser
	starting             bool
	terminateFn          func() error
	signalFn             func() error
	pipeStdin            bool
	tty                  bool
	mu                   sync.Mutex
	cond                 *sync.Cond
	chunks               []outputChunk
	retainedBytes        int
	nextSeq              uint64
	exited               bool
	exitSequenced        bool
	exitCode             *int
	sandboxType          sandbox.SandboxType
	sandboxDenied        bool
	failure              string
	closed               bool
	closedSequenced      bool
	openStreams          int
	seenWriteIDs         map[string]bool
	seenWriteOrder       []string
	notifyMu             sync.Mutex
	notify               processNotifier
	onClosed             func()
	retention            time.Duration
	retentionOnce        sync.Once
	networkProxy         *network.PreparedProxyManagedNetwork
	policyCancel         context.CancelFunc
	networkCloseOnce     sync.Once
	telemetry            processTelemetry
	terminationRequested bool
}

type processNotifier func(method string, params any)

type CapabilityRootDiscoverRequest struct {
	ID      string                    `json:"id"`
	Path    string                    `json:"path"`
	Sandbox *FileSystemSandboxContext `json:"sandbox,omitempty"`
}

type CapabilityRootsDiscoverParams struct {
	Roots []CapabilityRootDiscoverRequest `json:"roots"`
}

type CapabilityTextFile struct {
	Path     string `json:"path"`
	Contents string `json:"contents"`
}

type DiscoveredPluginFiles struct {
	Manifest   CapabilityTextFile  `json:"manifest"`
	MCPConfig  *CapabilityTextFile `json:"mcpConfig,omitempty"`
	AppsConfig *CapabilityTextFile `json:"appsConfig,omitempty"`
}

type DiscoveredSkillFiles struct {
	Instructions CapabilityTextFile  `json:"instructions"`
	Metadata     *CapabilityTextFile `json:"metadata,omitempty"`
}

type CapabilityRootDiscovery struct {
	ID                 string                 `json:"id"`
	Path               string                 `json:"path"`
	Plugin             *DiscoveredPluginFiles `json:"plugin,omitempty"`
	Skills             []DiscoveredSkillFiles `json:"skills"`
	NamespaceManifests []CapabilityTextFile   `json:"namespaceManifests"`
	Warnings           []string               `json:"warnings"`
	Error              *string                `json:"error,omitempty"`
}

type CapabilityRootsDiscoverResponse struct {
	Roots []CapabilityRootDiscovery `json:"roots"`
}

type DiscoverV2CapabilitiesParams struct {
	CWD     string                    `json:"cwd"`
	Sandbox *FileSystemSandboxContext `json:"sandbox,omitempty"`
	// ForceReload rescans the executor's files even when its watcher has not
	// reported a change (Rust #62675 capabilities/discoverV2.forceReload).
	ForceReload bool `json:"forceReload,omitempty"`
}

type DiscoverV2CapabilitiesResponse struct {
	Plugins  []ExecutorPlugin `json:"plugins"`
	Skills   []ExecutorSkill  `json:"skills"`
	Warnings []string         `json:"warnings,omitempty"`
}

type ExecutorPlugin struct {
	ID             string                `json:"id"`
	DisplayName    string                `json:"displayName"`
	RemotePluginID *string               `json:"remotePluginId,omitempty"`
	Version        string                `json:"version"`
	Root           string                `json:"root"`
	Files          DiscoveredPluginFiles `json:"files"`
	Skills         []ExecutorSkill       `json:"skills"`
}

type SkillDiscoveryRoot struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type ExecutorSkill struct {
	Name             string              `json:"name"`
	Description      string              `json:"description"`
	ShortDescription *string             `json:"shortDescription,omitempty"`
	Path             string              `json:"path"`
	DiscoveryRoot    *SkillDiscoveryRoot `json:"discoveryRoot,omitempty"`
}

// Compatibility aliases keep the existing Go API while its wire contract follows Rust V1.
type CapabilityDiscoveryRoot = CapabilityRootDiscoverRequest
type CapabilityDiscoveryParams = CapabilityRootsDiscoverParams
type CapabilityDiscoveryResponse = CapabilityRootsDiscoverResponse

type startedExecServerSandboxProcess struct {
	stdin     io.WriteCloser
	readers   []io.ReadCloser
	wait      func() (int, error)
	terminate func() error
	close     func() error
}

type outputChunk struct {
	Seq    uint64 `json:"seq"`
	Stream string `json:"stream"`
	// Chunk holds the raw output bytes; encoding/json serializes []byte as
	// base64, so the wire contract is unchanged while retained output, events
	// and reads share the buffer (Rust #49972).
	Chunk []byte `json:"chunk"`
}

type ProcessOutputNotification struct {
	ProcessID string `json:"processId"`
	Seq       uint64 `json:"seq"`
	Stream    string `json:"stream"`
	Chunk     string `json:"chunk"`
}

type ProcessExitedNotification struct {
	ProcessID     string `json:"processId"`
	Seq           uint64 `json:"seq"`
	ExitCode      int    `json:"exitCode"`
	SandboxDenied *bool  `json:"sandboxDenied,omitempty"`
}

type ProcessClosedNotification struct {
	ProcessID string `json:"processId"`
	Seq       uint64 `json:"seq"`
}

type InitializeParams struct {
	ClientName      string  `json:"clientName"`
	ResumeSessionID *string `json:"resumeSessionId,omitempty"`
}

type InitializeResponse struct {
	SessionID string `json:"sessionId"`
	// CheckedBinaryFileRead advertises negotiated, sandboxed no-follow binary
	// streaming responses on this physical connection (Rust #71239).
	CheckedBinaryFileRead bool `json:"checkedBinaryFileRead,omitempty"`
	// EnvironmentInfo is the executor metadata at initialization, with the same
	// shape as environment/info (Rust #43513).
	EnvironmentInfo *EnvironmentInfo `json:"environmentInfo,omitempty"`
}

type EnvironmentInfo struct {
	Shell ShellInfo `json:"shell"`
	// ExecutorVersion is the executor's release version for version-based
	// compatibility decisions; `0.0.0` when unknown (Rust #43513).
	ExecutorVersion string `json:"executorVersion"`
	// ProviderID is the opaque standard-build identity, absent for legacy or
	// unstamped builds (Rust #43513).
	ProviderID string  `json:"providerId,omitempty"`
	CWD        *string `json:"cwd"`
	PlatformOS string  `json:"platformOs,omitempty"`
	// PrependPathDirs are the executor's own directories to prepend to `PATH`
	// when missing, in priority order. Empty (and omitted from the wire) for
	// legacy exec-servers that do not report them (Rust #49360).
	PrependPathDirs      []string                `json:"prependPathDirs,omitempty"`
	UserHomeDir          string                  `json:"userHomeDir,omitempty"`
	TemporaryDirectories []string                `json:"temporaryDirectories,omitempty"`
	Capabilities         EnvironmentCapabilities `json:"capabilities"`
}

type EnvironmentCapabilities struct {
	NetworkProxyLaunch bool `json:"networkProxyLaunch"`
	// NetworkProxyReviewDomains advertises that executor proxies enforce
	// managed review domains before ordinary allows (Rust #56154).
	NetworkProxyReviewDomains bool `json:"networkProxyReviewDomains,omitempty"`
	// NetworkProxyTransparentTCP advertises that the executor can capture TCP
	// for a managed Linux sandbox launch (Rust #61851).
	NetworkProxyTransparentTCP bool `json:"networkProxyTransparentTCP,omitempty"`
	CredentialMasking          bool `json:"credentialMasking,omitempty"`
	// CredentialMaskingCustomProviders advertises that masking also accepts
	// configured provider rules (Rust #56049).
	CredentialMaskingCustomProviders bool `json:"credentialMaskingCustomProviders,omitempty"`
	CapabilityDiscoverySandbox       bool `json:"capabilityDiscoverySandbox"`
	// FSMetadataBatch advertises ordered per-path metadata results in one
	// request (Rust #63266).
	FSMetadataBatch       bool `json:"fsMetadataBatch,omitempty"`
	CapabilityDiscoveryV2 bool `json:"capabilityDiscoveryV2"`
	// FSWatchMissing advertises `fs/watchMissing` on this physical connection
	// (Rust #57598). Only Linux executors can observe missing paths.
	FSWatchMissing bool `json:"fsWatchMissing,omitempty"`
	// ShellSnapshotV2 advertises process/start.shellSnapshot support.
	ShellSnapshotV2 bool `json:"shellSnapshotV2"`
	// Rust 646f7c0a91: whether this executor supports environmentConfig/read;
	// defaults to false when deserializing legacy executor responses.
	EnvironmentConfigRead bool `json:"environmentConfigRead"`
	// Rust #38356: whether this executor can stream files while enforcing
	// sandboxed filesystem reads.
	SandboxedFileStreaming bool `json:"sandboxedFileStreaming"`
	// Rust #50177: whether `fs/open` supports replacement mode and
	// `fs/writeBlock` is supported.
	FileWriteStreaming bool `json:"fileWriteStreaming"`
	// Rust 60e35765 (#45524): whether requests may explicitly select the MXC
	// Windows sandbox backend. Go never has a native MXC runner, so this stays
	// false; the field is always serialized to match the Rust wire shape.
	WindowsMxc bool `json:"windowsMxc"`
}

type EnvironmentStatus struct {
	Status EnvironmentStatusKind `json:"status"`
}

type EnvironmentStatusKind string

const (
	EnvironmentStatusReady EnvironmentStatusKind = "ready"
)

type ShellInfo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// ExecMetadata is optional tool attribution for executor telemetry and child
// environments. It is not authorization. Older clients omit it and older
// executors ignore it.
type ExecMetadata struct {
	ThreadID   *string `json:"threadId,omitempty"`
	ToolCallID *string `json:"toolCallId,omitempty"`
}

type ExecParams struct {
	ProcessID             string                          `json:"processId"`
	Metadata              *ExecMetadata                   `json:"metadata,omitempty"`
	Argv                  []string                        `json:"argv"`
	CWD                   string                          `json:"cwd"`
	EnvPolicy             *ExecEnvPolicy                  `json:"envPolicy,omitempty"`
	ShellSnapshot         *ShellSnapshotRequest           `json:"shellSnapshot,omitempty"`
	Env                   map[string]string               `json:"env"`
	TTY                   bool                            `json:"tty"`
	PipeStdin             bool                            `json:"pipeStdin"`
	Arg0                  *string                         `json:"arg0"`
	Sandbox               json.RawMessage                 `json:"sandbox,omitempty"`
	EnforceManagedNetwork bool                            `json:"enforceManagedNetwork,omitempty"`
	ManagedNetwork        *ManagedNetworkSandboxContext   `json:"managedNetwork,omitempty"`
	NetworkProxy          *RemoteNetworkProxyLaunchConfig `json:"networkProxy,omitempty"`
}

// ShellSnapshotRequest identifies executor-owned shell state for one
// attachment within an executor session.
type ShellSnapshotRequest struct {
	ScopeID string    `json:"scopeId"`
	Shell   ShellInfo `json:"shell"`
}

type ManagedNetworkSandboxContext struct {
	LoopbackPorts     []uint16 `json:"loopbackPorts"`
	AllowLocalBinding bool     `json:"allowLocalBinding"`
	// TransparentTCP captures outbound TCP into the managed SOCKS5 proxy when
	// the executor is a managed Linux sandbox (Rust #61851).
	TransparentTCP bool `json:"transparentTcp,omitempty"`
	// AllowUnixSockets and DangerouslyAllowAllUnixSockets carry the effective
	// Unix socket policy from the proxy preparation (Rust #45534). The Linux
	// sandbox helper allows standalone `AF_UNIX` sockets only for the explicit
	// allow-all grant. Missing fields deserialize to the restrictive values.
	AllowUnixSockets               []string `json:"allowUnixSockets"`
	DangerouslyAllowAllUnixSockets bool     `json:"dangerouslyAllowAllUnixSockets"`
}

// requestsTransparentTCP reports whether the launch asks the executor to
// capture TCP, either through its own proxy launch or a prepared managed
// network context (Rust #61851 ExecParams::requests_transparent_tcp).
func (p *ExecParams) requestsTransparentTCP() bool {
	if p == nil {
		return false
	}
	if p.NetworkProxy != nil && p.NetworkProxy.Proxy.TransparentTCP {
		return true
	}
	return p.ManagedNetwork != nil && p.ManagedNetwork.TransparentTCP
}

type FileSystemSandboxContext struct {
	Permissions json.RawMessage `json:"permissions"`
	// SandboxOverride carries the controller's selection for observation only
	// (Rust #51786 `sandboxOverride`). It never widens permissions and never
	// changes the sandbox command, is omitted from the wire form when there is
	// no override, and defaults to no override when the field is missing.
	SandboxOverride                 SandboxOverride                 `json:"sandboxOverride,omitempty"`
	CWD                             string                          `json:"cwd,omitempty"`
	WorkspaceRoots                  []string                        `json:"workspaceRoots,omitempty"`
	TemporaryDirectories            []string                        `json:"temporaryDirectories,omitempty"`
	UserHomeDir                     string                          `json:"userHomeDir,omitempty"`
	WindowsSandboxLevel             string                          `json:"windowsSandboxLevel"`
	WindowsSandboxProxySettingsMode WindowsSandboxProxySettingsMode `json:"windowsSandboxProxySettingsMode,omitempty"`
	UseLegacyLandlock               bool                            `json:"useLegacyLandlock,omitempty"`
	// allowedSymlinkedCodexHome is trusted executor startup state, never a
	// request field (Rust #42716).
	allowedSymlinkedCodexHome string
	// codexLinuxSandboxExe is trusted executor startup state, never a request
	// field (Rust #61138 ExecServerRuntimeOptions).
	codexLinuxSandboxExe string
	// linuxSandboxPIDNamespace is trusted executor startup state, never a
	// request field (Rust #47989 ExecServerRuntimeOptions).
	linuxSandboxPIDNamespace string
}

type WindowsSandboxProxySettingsMode string

const (
	WindowsSandboxProxySettingsReconcile WindowsSandboxProxySettingsMode = "reconcile"
	WindowsSandboxProxySettingsPreserve  WindowsSandboxProxySettingsMode = "preserve"
)

func (m WindowsSandboxProxySettingsMode) Validate() error {
	switch m {
	case "", WindowsSandboxProxySettingsReconcile, WindowsSandboxProxySettingsPreserve:
		return nil
	default:
		return fmt.Errorf("unsupported Windows sandbox proxy settings mode %q", m)
	}
}

type ExecEnvPolicy struct {
	Inherit               string            `json:"inherit"`
	IgnoreDefaultExcludes bool              `json:"ignoreDefaultExcludes"`
	Exclude               []string          `json:"exclude"`
	Set                   map[string]string `json:"set"`
	IncludeOnly           []string          `json:"includeOnly"`
}

type ExecResponse struct {
	ProcessID   string              `json:"processId"`
	SandboxType *ProcessSandboxType `json:"sandboxType"`
}

type ProcessSandboxType string

const (
	ProcessSandboxNone                   ProcessSandboxType = "none"
	ProcessSandboxMacosSeatbelt          ProcessSandboxType = "macosSeatbelt"
	ProcessSandboxLinuxSeccomp           ProcessSandboxType = "linuxSeccomp"
	ProcessSandboxWindowsRestrictedToken ProcessSandboxType = "windowsRestrictedToken"
	// ProcessSandboxWindowsMxc is Rust's ProcessSandboxType::WindowsMxc.
	ProcessSandboxWindowsMxc ProcessSandboxType = "windowsMxc"
)

type ReadParams struct {
	ProcessID string  `json:"processId"`
	AfterSeq  *uint64 `json:"afterSeq"`
	MaxBytes  *int    `json:"maxBytes"`
	WaitMS    *uint64 `json:"waitMs"`
}

type ReadResponse struct {
	Chunks        []outputChunk `json:"chunks"`
	NextSeq       uint64        `json:"nextSeq"`
	Exited        bool          `json:"exited"`
	ExitCode      *int          `json:"exitCode"`
	Closed        bool          `json:"closed"`
	Failure       *string       `json:"failure"`
	SandboxDenied bool          `json:"sandboxDenied"`
}

type WriteParams struct {
	ProcessID string `json:"processId"`
	Chunk     string `json:"chunk"`
	WriteID   string `json:"writeId"`
}

type WriteResponse struct {
	Status string `json:"status"`
}

type TerminateParams struct {
	ProcessID string `json:"processId"`
}

type TerminateResponse struct {
	Running bool `json:"running"`
}

type SignalParams struct {
	ProcessID string `json:"processId"`
	Signal    string `json:"signal"`
}

type SignalResponse struct{}

type FSReadFileParams struct {
	Path           string                    `json:"path"`
	Sandbox        *FileSystemSandboxContext `json:"sandbox,omitempty"`
	FollowSymlinks *bool                     `json:"followSymlinks,omitempty"`
	// StreamResponse opts a Noise request into a binary, checked download.
	// Legacy readers ignore the unknown option, so callers must first check
	// InitializeResponse.CheckedBinaryFileRead on the same connection.
	StreamResponse bool `json:"streamResponse,omitempty"`
	// CheckConfig asks the executor to resolve paths and local settings before
	// opening a file. A conditional grant is opened only on the same connection.
	CheckConfig *EnvironmentConfigReadParams `json:"checkConfig,omitempty"`
}

// FileReadContext is the policy input returned by a conditional streaming read
// instead of a file body. The file has not been opened.
type FileReadContext struct {
	Path   string                        `json:"path"`
	Root   string                        `json:"root"`
	Config EnvironmentConfigReadResponse `json:"config"`
}

type FSReadFileResponse struct {
	DataBase64 string `json:"dataBase64"`
}

type FSOpenParams struct {
	HandleID string                    `json:"handleId"`
	Path     string                    `json:"path"`
	Sandbox  *FileSystemSandboxContext `json:"sandbox,omitempty"`
	// Mode selects read (default) or `replace` (create/truncate for positional
	// writes) opens (Rust #50177).
	Mode string `json:"mode,omitempty"`
	// FollowSymlinks controls whether traversal follows links in path
	// components (Rust #39659). Defaults to true; unsandboxed callers can
	// disable it to reject links.
	FollowSymlinks *bool `json:"followSymlinks,omitempty"`
}

type FSOpenResponse struct {
	HandleID string `json:"handleId"`
}

type FSReadBlockParams struct {
	HandleID string `json:"handleId"`
	Offset   uint64 `json:"offset"`
	Len      int    `json:"len"`
}

type FSReadBlockResponse struct {
	Chunk string `json:"chunk"`
	EOF   bool   `json:"eof"`
}

// FSWriteBlockParams writes a nonempty block of at most `fileWriteChunkSize`
// decoded bytes at `offset` (Rust #50177). Chunk is base64-encoded like the
// read response.
type FSWriteBlockParams struct {
	HandleID string `json:"handleId"`
	Offset   uint64 `json:"offset"`
	Chunk    string `json:"chunk"`
}

// FSWriteBlockResponse confirms that every byte in the requested block was
// written.
type FSWriteBlockResponse struct{}

type FSCloseParams struct {
	HandleID string `json:"handleId"`
}

type FSCloseResponse struct{}

type FSWriteFileParams struct {
	Path           string                    `json:"path"`
	DataBase64     string                    `json:"dataBase64"`
	Sandbox        *FileSystemSandboxContext `json:"sandbox,omitempty"`
	FollowSymlinks *bool                     `json:"followSymlinks,omitempty"`
}

type FSWriteFileResponse struct{}

type FSCreateDirectoryParams struct {
	Path      string                    `json:"path"`
	Recursive *bool                     `json:"recursive,omitempty"`
	Sandbox   *FileSystemSandboxContext `json:"sandbox,omitempty"`
}

type FSCreateDirectoryResponse struct{}

type FSGetMetadataParams struct {
	Path    string                    `json:"path"`
	Sandbox *FileSystemSandboxContext `json:"sandbox,omitempty"`
}

type FSGetMetadataResponse struct {
	IsDirectory  bool  `json:"isDirectory"`
	IsFile       bool  `json:"isFile"`
	IsSymlink    bool  `json:"isSymlink"`
	Size         int64 `json:"size"`
	CreatedAtMS  int64 `json:"createdAtMs"`
	ModifiedAtMS int64 `json:"modifiedAtMs"`
}

// FSWatchMissingParams registers one unsandboxed metadata observation per
// connection (Rust #57598 FsWatchMissingParams). A newer watchId supersedes the
// prior watch.
type FSWatchMissingParams struct {
	WatchID uint64   `json:"watchId"`
	Missing []string `json:"missing"`
	Present *string  `json:"present,omitempty"`
}

type FSWatchMissingResponse struct {
	Watching bool `json:"watching"`
}

// FSMissingChangedNotification invalidates the observation identified by
// watchId (Rust #57598 FsMissingChangedNotification).
type FSMissingChangedNotification struct {
	WatchID uint64 `json:"watchId"`
}

type FSCanonicalizeParams struct {
	Path    string                    `json:"path"`
	Sandbox *FileSystemSandboxContext `json:"sandbox,omitempty"`
}

type FSCanonicalizeResponse struct {
	Path string `json:"path"`
}

type FSReadDirectoryParams struct {
	Path    string                    `json:"path"`
	Sandbox *FileSystemSandboxContext `json:"sandbox,omitempty"`
}

type FSReadDirectoryEntry struct {
	FileName    string `json:"fileName"`
	IsDirectory bool   `json:"isDirectory"`
	IsFile      bool   `json:"isFile"`
}

type FSReadDirectoryResponse struct {
	Entries []FSReadDirectoryEntry `json:"entries"`
}

type FSWalkParams struct {
	Path    string                    `json:"path"`
	Options FSWalkOptions             `json:"options"`
	Sandbox *FileSystemSandboxContext `json:"sandbox,omitempty"`
}

type FSWalkOptions struct {
	MaxDepth                int  `json:"maxDepth"`
	MaxDirectories          int  `json:"maxDirectories"`
	MaxEntries              int  `json:"maxEntries"`
	FollowDirectorySymlinks bool `json:"followDirectorySymlinks"`
	// PruneHiddenDirectories returns hidden directories without traversing
	// them (Rust #70157 WalkOptions.prune_hidden_directories).
	PruneHiddenDirectories bool `json:"pruneHiddenDirectories,omitempty"`
}

type FSWalkEntry struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

type FSWalkError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

type FSWalkResponse struct {
	Entries   []FSWalkEntry `json:"entries"`
	Errors    []FSWalkError `json:"errors"`
	Truncated bool          `json:"truncated"`
}

type FSRemoveParams struct {
	Path      string                    `json:"path"`
	Recursive *bool                     `json:"recursive,omitempty"`
	Force     *bool                     `json:"force,omitempty"`
	Sandbox   *FileSystemSandboxContext `json:"sandbox,omitempty"`
}

type FSRemoveResponse struct{}

type FSCopyParams struct {
	SourcePath      string                    `json:"sourcePath"`
	DestinationPath string                    `json:"destinationPath"`
	Recursive       bool                      `json:"recursive"`
	Sandbox         *FileSystemSandboxContext `json:"sandbox,omitempty"`
}

type FSCopyResponse struct{}

type HTTPHeader struct {
	Name        string  `json:"name"`
	Value       string  `json:"value"`
	ValueEnvVar *string `json:"valueEnvVar,omitempty"`
}

type HTTPRequestParams struct {
	Method         string       `json:"method"`
	URL            string       `json:"url"`
	Headers        []HTTPHeader `json:"headers"`
	BodyBase64     *string      `json:"bodyBase64,omitempty"`
	TimeoutMS      *uint64      `json:"timeoutMs,omitempty"`
	RedirectPolicy string       `json:"redirectPolicy,omitempty"`
	RequestID      string       `json:"requestId"`
	StreamResponse bool         `json:"streamResponse"`
}

type HTTPRequestResponse struct {
	Status     int          `json:"status"`
	Headers    []HTTPHeader `json:"headers"`
	BodyBase64 string       `json:"bodyBase64"`
}

type HTTPRequestBodyDeltaNotification struct {
	RequestID   string  `json:"requestId"`
	Seq         uint64  `json:"seq"`
	DeltaBase64 string  `json:"deltaBase64"`
	Done        bool    `json:"done"`
	Error       *string `json:"error"`
}

type afterResponseActions struct {
	mu      sync.Mutex
	actions []func()
}

type afterResponseContextKey struct{}

type httpBodyStreamRegistry struct {
	mu     sync.Mutex
	active map[string]bool
}

type httpBodyStreamRegistryContextKey struct{}

type connectionProtocolState struct {
	mu                  sync.Mutex
	initializeRequested bool
	initialized         bool
	connectionID        string
	session             *serverSessionEntry
	detached            chan struct{}
	detachOnce          sync.Once
}

type connectionProtocolStateContextKey struct{}

func withConnectionProtocolState(ctx context.Context) context.Context {
	return context.WithValue(ctx, connectionProtocolStateContextKey{}, &connectionProtocolState{
		connectionID: uuid.NewString(),
		detached:     make(chan struct{}),
	})
}

func protocolStateFromContext(ctx context.Context) *connectionProtocolState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(connectionProtocolStateContextKey{}).(*connectionProtocolState)
	return state
}

func requireInitializedFor(ctx context.Context, family string) error {
	state := protocolStateFromContext(ctx)
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.initializeRequested {
		return requestError(-32600, fmt.Sprintf("client must call initialize before using %s methods", family))
	}
	if !state.initialized {
		return requestError(-32600, fmt.Sprintf("client must send initialized before using %s methods", family))
	}
	return nil
}

func withHTTPBodyStreamRegistry(ctx context.Context) context.Context {
	return context.WithValue(ctx, httpBodyStreamRegistryContextKey{}, &httpBodyStreamRegistry{active: map[string]bool{}})
}

func reserveHTTPBodyStream(ctx context.Context, requestID string) (func(), error) {
	registry, _ := ctx.Value(httpBodyStreamRegistryContextKey{}).(*httpBodyStreamRegistry)
	if registry == nil {
		return nil, requestError(-32603, "http/request streaming requires a notification transport")
	}
	registry.mu.Lock()
	if registry.active[requestID] {
		registry.mu.Unlock()
		return nil, requestError(-32600, fmt.Sprintf("http response stream already registered for request %s", requestID))
	}
	registry.active[requestID] = true
	registry.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			registry.mu.Lock()
			delete(registry.active, requestID)
			registry.mu.Unlock()
		})
	}, nil
}

func withAfterResponseActions(ctx context.Context) (context.Context, *afterResponseActions) {
	actions := &afterResponseActions{}
	return context.WithValue(ctx, afterResponseContextKey{}, actions), actions
}

func registerAfterResponseAction(ctx context.Context, action func()) bool {
	if ctx == nil || action == nil {
		return false
	}
	actions, _ := ctx.Value(afterResponseContextKey{}).(*afterResponseActions)
	if actions == nil {
		return false
	}
	actions.mu.Lock()
	actions.actions = append(actions.actions, action)
	actions.mu.Unlock()
	return true
}

func (a *afterResponseActions) run() {
	if a == nil {
		return
	}
	a.mu.Lock()
	actions := append([]func(){}, a.actions...)
	a.actions = nil
	a.mu.Unlock()
	for _, action := range actions {
		action()
	}
}

func NewServer() *Server {
	return NewServerWithHTTPClient(nil)
}

func NewServerWithHTTPClient(httpClient *http.Client) *Server {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	server := &Server{
		processes:          map[string]*processState{},
		handles:            map[string]*fileHandleEntry{},
		fileSlots:          make(chan struct{}, maxOpenFiles),
		httpClient:         httpClient,
		sessions:           map[string]*serverSessionEntry{},
		detachedSessionTTL: 30 * time.Second,
		v2Discovery:        newV2DiscoveryManager(),
		shellSnapshots:     newShellSnapshotManager(),
	}
	server.SetConcurrentRequests(DefaultConcurrentRequests)
	server.shellSnapshots.captureCommand = server.prepareShellSnapshotCaptureCommand
	return server
}

func newSessionServer(httpClient *http.Client) *Server {
	return newSessionServerWithRuntimeOptions(httpClient, nil)
}

// newSessionServerWithRuntimeOptions carries the startup runtime options that
// survive a session handoff (Rust keeps runtime paths on the exec-server
// handler, not on the session).
func newSessionServerWithRuntimeOptions(httpClient *http.Client, parent *Server) *Server {
	server := &Server{
		processes:      map[string]*processState{},
		handles:        map[string]*fileHandleEntry{},
		fileSlots:      make(chan struct{}, maxOpenFiles),
		httpClient:     httpClient,
		v2Discovery:    newV2DiscoveryManager(),
		shellSnapshots: newShellSnapshotManager(),
	}
	if parent != nil {
		server.SetPreferMXC(parent.preferMXCValue())
		server.SetProxyPrivateIPsViaUpstream(parent.proxyPrivateIPsViaUpstreamValue())
		server.SetLinuxSandboxTransparentTCP(parent.linuxSandboxTransparentTCPValue())
		server.SetTcpUpstreamProxy(parent.tcpUpstreamProxyValue())
		server.SetEnvironmentConfigReader(parent.environmentConfigReaderForRead())
		server.SetAllowedSymlinkedCodexHome(parent.allowedSymlinkedCodexHomeValue())
		server.SetLinuxSandboxPIDNamespace(parent.linuxSandboxPIDNamespaceValue())
		if identity := parent.executorRegistrationIdentityValue(); identity != nil {
			server.SetExecutorRegistrationIdentity(identity.environmentID, identity.registrationID)
		}
	}
	server.shellSnapshots.captureCommand = server.prepareShellSnapshotCaptureCommand
	return server
}

func (s *Server) prepareShellSnapshotCaptureCommand(params *ExecParams, command []string) ([]string, string, error) {
	if params == nil || !hasJSONValue(params.Sandbox) {
		cwd := ""
		if params != nil {
			cwd = shellSnapshotNativeCWD(params.CWD)
		}
		return append([]string(nil), command...), cwd, nil
	}
	captureParams := *params
	captureParams.Argv = append([]string(nil), command...)
	captureParams.TTY = false
	prepared, cwd, _, err := prepareExecProcessWithRuntimeOptions(&captureParams, s.execProcessRuntimeOptions())
	return prepared, cwd, err
}

// localEnvironmentInfoForConnection reports the local environment with the
// capabilities this server can actually serve, so a bare stub never advertises
// `environmentConfigRead` without a reader.
func (s *Server) localEnvironmentInfoForConnection(ctx context.Context) *EnvironmentInfo {
	info := localEnvironmentInfo()
	if info == nil {
		return nil
	}
	if server := s.serverForConnection(ctx); server != nil {
		info.Capabilities.EnvironmentConfigRead = server.environmentConfigReadSupported()
	}
	return info
}

func (s *Server) serverForConnection(ctx context.Context) *Server {
	state := protocolStateFromContext(ctx)
	if state == nil {
		return s
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.session == nil || state.session.server == nil {
		return s
	}
	return state.session.server
}

func (s *Server) attachSession(ctx context.Context, resumeSessionID *string) (*serverSessionEntry, error) {
	state := protocolStateFromContext(ctx)
	if state == nil {
		return nil, nil
	}
	state.mu.Lock()
	connectionID := state.connectionID
	state.mu.Unlock()
	if connectionID == "" {
		connectionID = uuid.NewString()
	}

	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	now := time.Now()
	if resumeSessionID != nil && *resumeSessionID != "" {
		sessionID := *resumeSessionID
		entry := s.sessions[sessionID]
		if entry == nil || (!entry.detachedExpiresAt.IsZero() && !now.Before(entry.detachedExpiresAt)) {
			if entry != nil {
				delete(s.sessions, sessionID)
				go entry.server.shutdown()
			}
			return nil, requestError(-32600, fmt.Sprintf("unknown session id %s", sessionID))
		}
		if entry.connectionID != "" {
			return nil, requestError(-32010, fmt.Sprintf("session %s is already attached to another connection", sessionID))
		}
		entry.connectionID = connectionID
		entry.detachedConnectionID = ""
		entry.detachedExpiresAt = time.Time{}
		entry.server.setConnectionState(processNotifierFromContext(ctx), serverRequestSenderFromContext(ctx))
		state.mu.Lock()
		state.session = entry
		state.mu.Unlock()
		return entry, nil
	}

	sessionID := uuid.NewString()
	entry := &serverSessionEntry{
		id:           sessionID,
		server:       newSessionServerWithRuntimeOptions(s.httpClient, s),
		connectionID: connectionID,
	}
	s.sessions[sessionID] = entry
	state.mu.Lock()
	state.session = entry
	state.mu.Unlock()
	return entry, nil
}

func (s *Server) detachConnection(ctx context.Context) {
	state := protocolStateFromContext(ctx)
	if state == nil {
		return
	}
	state.detachOnce.Do(func() {
		close(state.detached)
	})
	state.mu.Lock()
	entry := state.session
	connectionID := state.connectionID
	state.session = nil
	state.mu.Unlock()
	if entry == nil {
		return
	}

	s.registryMu.Lock()
	if s.sessions[entry.id] != entry || entry.connectionID != connectionID {
		s.registryMu.Unlock()
		return
	}
	entry.connectionID = ""
	entry.detachedConnectionID = connectionID
	entry.detachedExpiresAt = time.Now().Add(s.detachedSessionTTL)
	entry.server.setConnectionState(nil, nil)
	ttl := s.detachedSessionTTL
	s.registryMu.Unlock()

	go func() {
		timer := time.NewTimer(ttl)
		defer timer.Stop()
		<-timer.C
		s.expireDetachedSession(entry.id, connectionID)
	}()
}

func (s *Server) expireDetachedSession(sessionID string, connectionID string) {
	s.registryMu.Lock()
	entry := s.sessions[sessionID]
	if entry == nil || entry.connectionID != "" || entry.detachedConnectionID != connectionID || time.Now().Before(entry.detachedExpiresAt) {
		s.registryMu.Unlock()
		return
	}
	delete(s.sessions, sessionID)
	s.registryMu.Unlock()
	entry.server.shutdown()
}

func (s *Server) setProcessNotifier(notify processNotifier) {
	s.setConnectionState(notify, s.currentRequestSender())
}

func (s *Server) setConnectionState(notify processNotifier, requests *serverRequestSender) {
	s.mu.Lock()
	previousRequests := s.requests
	s.requests = requests
	processes := make([]*processState, 0, len(s.processes))
	for _, process := range s.processes {
		processes = append(processes, process)
	}
	s.mu.Unlock()
	if previousRequests != nil && previousRequests != requests {
		previousRequests.close()
	}
	// A missing-path observation is scoped to one physical connection, so a
	// new connection or another session attachment invalidates it (Rust #57598).
	s.invalidateMissingWatch()
	for _, process := range processes {
		process.mu.Lock()
		process.notify = notify
		process.mu.Unlock()
	}
}

func (s *Server) currentRequestSender() *serverRequestSender {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func (s *Server) shutdown() {
	s.mu.Lock()
	requests := s.requests
	s.requests = nil
	processes := make([]*processState, 0, len(s.processes))
	for _, process := range s.processes {
		processes = append(processes, process)
	}
	handles := make([]*os.File, 0, len(s.handles))
	for _, handle := range s.handles {
		handle.retired = true
		if handle.file != nil && handle.refs == 0 {
			handles = append(handles, handle.file)
		}
	}
	s.processes = map[string]*processState{}
	s.handles = map[string]*fileHandleEntry{}
	// Drop every reservation so a later connection starts with full capacity.
	for {
		select {
		case <-s.fileSlots:
			continue
		default:
		}
		break
	}
	s.mu.Unlock()
	s.invalidateMissingWatch()
	if s.shellSnapshots != nil {
		s.shellSnapshots.close()
	}
	if requests != nil {
		requests.close()
	}
	for _, process := range processes {
		process.mu.Lock()
		terminate := process.terminateFn
		if terminate == nil && process.cmd != nil && process.cmd.Process != nil {
			terminate = process.cmd.Process.Kill
		}
		process.notify = nil
		process.mu.Unlock()
		if terminate != nil {
			_ = terminate()
		}
		process.closeNetworkResources()
	}
	for _, handle := range handles {
		_ = handle.Close()
	}
}

func (s *Server) shutdownSessions() {
	s.registryMu.Lock()
	sessions := s.sessions
	s.sessions = map[string]*serverSessionEntry{}
	s.registryMu.Unlock()
	for _, entry := range sessions {
		entry.server.shutdown()
	}
}

// DefaultConcurrentRequests is the exec-server CLI's default for
// `--concurrent-requests` (Rust #67263 RequestDispatchMode::DEFAULT_CONCURRENT_REQUESTS).
const DefaultConcurrentRequests = 32

// SetConcurrentRequests configures how many client requests one connection
// processes concurrently. A limit of 1 dispatches them sequentially, which is
// what `--concurrent-requests 1` selects (Rust #67263).
func (s *Server) SetConcurrentRequests(limit int) {
	if limit < 1 {
		limit = 1
	}
	s.dispatchLimit.Store(int32(limit))
}

// concurrentRequestsLimit reports the configured per-connection limit,
// falling back to the CLI default for a zero-value server.
func (s *Server) concurrentRequestsLimit() int {
	if limit := int(s.dispatchLimit.Load()); limit > 0 {
		return limit
	}
	return DefaultConcurrentRequests
}

func (s *Server) Serve(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	return s.serveStream(ctx, stdin, stdout, true, s.concurrentRequestsLimit())
}

func (s *Server) serveConnectionStream(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	return s.serveStream(ctx, stdin, stdout, false, s.concurrentRequestsLimit())
}

func (s *Server) supportsBinaryResponses() bool {
	if s == nil {
		return false
	}
	return s.forwardDestinationURL() == "" && s.concurrentRequestsLimit() > 1
}

func (s *Server) serveStream(ctx context.Context, stdin io.Reader, stdout io.Writer, shutdownSessions bool, dispatchLimit int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if shutdownSessions {
		defer s.shutdownSessions()
	}
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 64*1024*1024+4)
	encoder := json.NewEncoder(stdout)
	var requests sync.WaitGroup
	var writeMu sync.Mutex
	var notifyErr error
	notifyActive := true
	defer func() {
		writeMu.Lock()
		notifyActive = false
		writeMu.Unlock()
	}()
	writeServerMessage := func(value any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if !notifyActive {
			return errors.New("exec-server stdio connection is closed")
		}
		if notifyErr != nil {
			return notifyErr
		}
		return encoder.Encode(value)
	}
	requestsSender := newServerRequestSender(writeServerMessage)
	defer requestsSender.close()
	notifyCtx := withServerRequestSender(withConnectionProtocolState(withHTTPBodyStreamRegistry(context.WithValue(ctx, processNotifierContextKey{}, processNotifier(func(method string, params any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		if notifyActive && notifyErr == nil {
			notifyErr = encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
		}
	})))), requestsSender)
	detached := false
	detach := func() {
		if !detached {
			detached = true
			s.detachConnection(notifyCtx)
		}
	}
	defer detach()
	protocolState := protocolStateFromContext(notifyCtx)
	// Rust #67159: writes to one target are delivered in arrival order even though
	// the rest of the connection dispatches concurrently.
	writeOrder := &execServerWriteOrder{}
	// Rust #67263: the CLI processes up to `--concurrent-requests` requests per
	// connection (32 by default) and only dispatches inline when it is 1 or when
	// the handshake has not finished yet.
	concurrentDispatch := dispatchLimit > 1
	var dispatchSlots chan struct{}
	if concurrentDispatch {
		dispatchSlots = make(chan struct{}, dispatchLimit)
	}
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		requestData := append([]byte(nil), line...)
		if response, accepted := consumeClientResponse(notifyCtx, requestData); response {
			if !accepted {
				break
			}
			continue
		}
		if clientMessageClosesConnection(notifyCtx, requestData) {
			break
		}
		hasID, idErr := lineHasTopLevelID(requestData)
		var envelope struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(requestData, &envelope)
		// Finish the handshake before concurrent requests can observe session state
		// (Rust request_dispatcher `method == INITIALIZE_METHOD || !initialized`).
		if idErr != nil || !hasID || envelope.Method == MethodInitialize || !concurrentDispatch || !connectionHandshakeComplete(protocolState) {
			out, ok, timing := s.dispatchLine(notifyCtx, requestData, "exec-server stdio")
			if !ok {
				continue
			}
			writeMu.Lock()
			err := encoder.Encode(out)
			writeMu.Unlock()
			timing.record(execServerWriteResult(err), time.Now())
			if err != nil {
				detach()
				requests.Wait()
				return err
			}
			continue
		}
		requestDataCopy := requestData
		dispatch := func() {
			requestCtx, afterResponse := withAfterResponseActions(notifyCtx)
			out, ok, timing := s.dispatchLine(requestCtx, requestDataCopy, "exec-server stdio")
			if !ok {
				return
			}
			writeMu.Lock()
			err := encoder.Encode(out)
			writeMu.Unlock()
			timing.record(execServerWriteResult(err), time.Now())
			afterResponse.run()
			if err != nil {
				writeMu.Lock()
				if notifyErr == nil {
					notifyErr = err
				}
				writeMu.Unlock()
			}
		}
		if target, ordered := execServerWriteTargetFor(envelope.Method, envelope.Params); ordered {
			// Chain on the read loop so the lane follows arrival order; only this
			// target waits, so other processes and file writes still run.
			previousWrite, writeDone := writeOrder.enqueue(target)
			releaseSlot := acquireDispatchSlot(dispatchSlots)
			requests.Add(1)
			go func() {
				defer releaseSlot()
				defer requests.Done()
				defer writeOrder.release(target, writeDone)
				if previousWrite != nil {
					<-previousWrite
				}
				dispatch()
			}()
			continue
		}
		releaseSlot := acquireDispatchSlot(dispatchSlots)
		requests.Add(1)
		go func() {
			defer releaseSlot()
			defer requests.Done()
			dispatch()
		}()
	}
	detach()
	requests.Wait()
	if err := scanner.Err(); err != nil {
		return err
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	return notifyErr
}

// acquireDispatchSlot waits for a per-connection dispatch permit and returns
// the release function. A nil channel means unbounded dispatch.
func acquireDispatchSlot(slots chan struct{}) func() {
	if slots == nil {
		return func() {}
	}
	slots <- struct{}{}
	return func() { <-slots }
}

func clientMessageClosesConnection(ctx context.Context, line []byte) bool {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(line, &envelope); err != nil {
		return false
	}
	methodJSON, hasMethod := envelope["method"]
	_, hasID := envelope["id"]
	if hasMethod {
		var method string
		if err := json.Unmarshal(methodJSON, &method); err != nil || hasID {
			return false
		}
		if method == MethodStreamControl {
			return false
		}
		if method != MethodInitialized {
			return true
		}
		state := protocolStateFromContext(ctx)
		if state == nil {
			return true
		}
		state.mu.Lock()
		initializedAllowed := state.initializeRequested && state.session != nil
		state.mu.Unlock()
		return !initializedAllowed
	}
	if !hasID {
		return false
	}
	_, hasResult := envelope["result"]
	_, hasError := envelope["error"]
	return hasResult || hasError
}

func (s *Server) handleLine(ctx context.Context, line []byte) (any, bool) {
	return s.handleLineWithLabel(ctx, line, "exec-server stdio")
}

func (s *Server) handleLineWithLabel(ctx context.Context, line []byte, connectionLabel string) (any, bool) {
	out, ok, _ := s.dispatchLine(ctx, line, connectionLabel)
	return out, ok
}

// dispatchLine handles one decoded line. For JSON-RPC requests it also returns
// the dispatcher timings so the caller can record request metrics after the
// response is enqueued (Rust #44207).
func (s *Server) dispatchLine(ctx context.Context, line []byte, connectionLabel string) (any, bool, *execServerRequestTiming) {
	receivedAt := time.Now()
	hasID, err := lineHasTopLevelID(line)
	if err != nil {
		return malformedRPCResponse(connectionLabel, err), true, nil
	}
	if hasID {
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			return malformedRPCResponse(connectionLabel, err), true, nil
		}
		if req.Method == "" {
			return malformedRPCResponse(connectionLabel, errors.New("JSON-RPC request is missing method")), true, nil
		}
		if req.Method == MethodFSReadFile && binaryResponseFromContext(ctx) != nil {
			return s.dispatchStreamingFileRead(ctx, &req)
		}
		trace := TraceContext{}
		if req.TraceContext != nil {
			trace = *req.TraceContext
		}
		if trace.IsZero() {
			trace = NewTraceContext()
		}
		requestCtx := withTraceContext(ctx, trace)
		setExecServerSpanAttribute(requestCtx, "rpc.dispatch_offset_ns", execServerOffsetNanos(receivedAt))
		startedAt := time.Now()
		result, err := s.handleRequest(requestCtx, &req)
		setExecServerSpanAttribute(requestCtx, "rpc.response_enqueue_offset_ns", execServerOffsetNanos(receivedAt))
		outcome := "success"
		if err != nil {
			outcome = "error"
		}
		timing := &execServerRequestTiming{
			method:     execServerRequestMethodLabel(req.Method),
			result:     outcome,
			receivedAt: receivedAt,
			startedAt:  startedAt,
		}
		emitExecServerTraceEvent(requestCtx, execServerResponseEnqueuedEvent, map[string]string{
			"rpc.method": req.Method,
			"outcome":    outcome,
		})
		if err != nil {
			return errorResponseForRequest(req.ID, err), true, timing
		}
		return response{ID: req.ID, Result: result, TraceContext: &trace}, true, timing
	}
	var note notification
	if err := json.Unmarshal(line, &note); err != nil {
		return malformedRPCResponse(connectionLabel, err), true, nil
	}
	if note.Method == "" {
		return malformedRPCResponse(connectionLabel, errors.New("JSON-RPC notification is missing method")), true, nil
	}
	if note.Method == MethodInitialized {
		state := protocolStateFromContext(ctx)
		if state != nil {
			state.mu.Lock()
			if state.initializeRequested {
				state.initialized = true
			}
			state.mu.Unlock()
		}
		return nil, false, nil
	}
	if note.Method == MethodStreamControl {
		binaryCtx := binaryResponseFromContext(ctx)
		if binaryCtx == nil {
			return nil, false, nil
		}
		control, controlErr := decodeStreamControl(note.Params)
		if controlErr != nil {
			return malformedRPCResponse(connectionLabel, controlErr), true, nil
		}
		binaryCtx.streams.control(control)
		return nil, false, nil
	}
	return nil, false, nil
}

func (s *Server) dispatchStreamingFileRead(ctx context.Context, req *request) (any, bool, *execServerRequestTiming) {
	receivedAt := time.Now()
	binaryCtx := binaryResponseFromContext(ctx)
	if binaryCtx == nil {
		return malformedRPCResponse("exec-server", errors.New("binary response unavailable")), true, nil
	}
	var params FSReadFileParams
	if err := decodeParams(req.Params, &params); err != nil {
		return errorResponseForRequest(req.ID, err), true, &execServerRequestTiming{method: MethodFSReadFile, result: "error", receivedAt: receivedAt, startedAt: receivedAt}
	}
	if !params.StreamResponse {
		if params.CheckConfig != nil {
			err := requestError(-32602, "checkConfig requires a streaming read")
			return errorResponseForRequest(req.ID, err), true, &execServerRequestTiming{method: MethodFSReadFile, result: "error", receivedAt: receivedAt, startedAt: receivedAt}
		}
		trace := TraceContext{}
		if req.TraceContext != nil {
			trace = *req.TraceContext
		}
		if trace.IsZero() {
			trace = NewTraceContext()
		}
		result, err := s.handleRequest(withTraceContext(ctx, trace), req)
		if err != nil {
			return errorResponseForRequest(req.ID, err), true, &execServerRequestTiming{method: MethodFSReadFile, result: "error", receivedAt: receivedAt, startedAt: receivedAt}
		}
		return response{ID: req.ID, Result: result, TraceContext: &trace}, true, &execServerRequestTiming{method: MethodFSReadFile, result: "success", receivedAt: receivedAt, startedAt: receivedAt}
	}
	if err := requireInitializedFor(ctx, "filesystem"); err != nil {
		return errorResponseForRequest(req.ID, err), true, &execServerRequestTiming{method: MethodFSReadFile, result: "error", receivedAt: receivedAt, startedAt: receivedAt}
	}
	var streamID int64
	switch id := req.ID.value.(type) {
	case int64:
		streamID = id
	case int:
		streamID = int64(id)
	default:
		err := requestError(-32602, "binary response requires a numeric request id")
		return errorResponseForRequest(req.ID, err), true, &execServerRequestTiming{method: MethodFSReadFile, result: "error", receivedAt: receivedAt, startedAt: receivedAt}
	}
	stream, err := binaryCtx.streams.reserve(streamID)
	if err != nil {
		return errorResponseForRequest(req.ID, err), true, &execServerRequestTiming{method: MethodFSReadFile, result: "error", receivedAt: receivedAt, startedAt: receivedAt}
	}
	defer binaryCtx.streams.release(stream)
	if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
		return errorResponseForRequest(req.ID, err), true, &execServerRequestTiming{method: MethodFSReadFile, result: "error", receivedAt: receivedAt, startedAt: receivedAt}
	}
	s.applyFSSandboxRuntimeOptions(params.Sandbox)
	result, err := s.streamFile(ctx, &params, stream, binaryCtx.write)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, false, &execServerRequestTiming{method: MethodFSReadFile, result: "canceled", receivedAt: receivedAt, startedAt: time.Now()}
		}
		return errorResponseForRequest(req.ID, err), true, &execServerRequestTiming{method: MethodFSReadFile, result: "error", receivedAt: receivedAt, startedAt: time.Now()}
	}
	return response{ID: req.ID, Result: result}, true, &execServerRequestTiming{method: MethodFSReadFile, result: "success", receivedAt: receivedAt, startedAt: time.Now()}
}

func malformedRPCResponse(connectionLabel string, err error) response {
	messageKind := "JSON-RPC"
	if connectionLabel == "exec-server websocket" {
		messageKind = "websocket JSON-RPC"
	}
	return errorResponse(RequestID{value: -1}, -32600, fmt.Sprintf("failed to parse %s message from %s: %v", messageKind, connectionLabel, err))
}

func lineHasTopLevelID(line []byte) (bool, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(line, &envelope); err != nil {
		return false, err
	}
	_, ok := envelope["id"]
	return ok, nil
}

func (s *Server) handleRequest(ctx context.Context, req *request) (any, error) {
	if family := execServerMethodFamily(req.Method); family != "" {
		if err := requireInitializedFor(ctx, family); err != nil {
			return nil, err
		}
	}
	switch req.Method {
	case MethodInitialize:
		var params InitializeParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if state := protocolStateFromContext(ctx); state != nil {
			state.mu.Lock()
			if state.initializeRequested {
				state.mu.Unlock()
				return nil, requestError(-32600, "initialize may only be sent once per connection")
			}
			state.initializeRequested = true
			state.mu.Unlock()
		}
		entry, err := s.attachSession(ctx, params.ResumeSessionID)
		if err != nil {
			if state := protocolStateFromContext(ctx); state != nil {
				state.mu.Lock()
				state.initializeRequested = false
				state.mu.Unlock()
			}
			return nil, err
		}
		binaryCapable := binaryResponseStreamsFromContext(ctx) != nil
		if entry == nil {
			return InitializeResponse{SessionID: uuid.NewString(), CheckedBinaryFileRead: binaryCapable, EnvironmentInfo: s.localEnvironmentInfoForConnection(ctx)}, nil
		}
		return InitializeResponse{SessionID: entry.id, CheckedBinaryFileRead: binaryCapable, EnvironmentInfo: s.localEnvironmentInfoForConnection(ctx)}, nil
	case MethodEnvironmentInfo:
		logEnvironmentTrace(ctx, MethodEnvironmentInfo)
		return s.localEnvironmentInfoForConnection(ctx), nil
	case MethodEnvironmentStatus:
		logEnvironmentTrace(ctx, MethodEnvironmentStatus)
		return EnvironmentStatus{Status: EnvironmentStatusReady}, nil
	case MethodEnvironmentConfigRead:
		var params EnvironmentConfigReadParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		response, err := s.serverForConnection(ctx).environmentConfigRead(&params)
		return response, environmentConfigReadFailure(err)
	case MethodCapabilityRootsDiscover:
		var params CapabilityRootsDiscoverParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		for index := range params.Roots {
			s.applyFSSandboxRuntimeOptions(params.Roots[index].Sandbox)
		}
		return discoverCapabilityRoots(&params)
	case MethodCapabilitiesDiscoverV2:
		var params DiscoverV2CapabilitiesParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		return s.v2Discovery.Snapshot(&params)
	case MethodProcessStart:
		var params ExecParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateWirePathURI(params.CWD); err != nil {
			return nil, requestError(-32602, "invalid params: cwd must be an absolute file URI: "+err.Error())
		}
		return s.serverForConnection(ctx).startProcess(ctx, &params)
	case MethodProcessRead:
		var params ReadParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		return s.serverForConnection(ctx).readProcessForConnection(ctx, &params)
	case MethodProcessWrite:
		var params WriteParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		return s.serverForConnection(ctx).writeProcess(&params)
	case MethodProcessSignal:
		var params SignalParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		return s.serverForConnection(ctx).signalProcess(&params)
	case MethodProcessTerminate:
		var params TerminateParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		return s.serverForConnection(ctx).terminateProcess(&params)
	case MethodFSReadFile:
		var params FSReadFileParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if params.StreamResponse || params.CheckConfig != nil {
			return nil, requestError(-32600, "binary responses unavailable on this connection")
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := readFile(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSOpen:
		var params FSOpenParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		result, err := s.serverForConnection(ctx).openFile(&params)
		return result, mapFSRequestError(err)
	case MethodFSReadBlock:
		var params FSReadBlockParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		result, err := s.serverForConnection(ctx).readBlock(&params)
		return result, mapFSRequestError(err)
	case MethodFSWriteBlock:
		var params FSWriteBlockParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		result, err := s.serverForConnection(ctx).writeBlock(&params)
		return result, mapFSRequestError(err)
	case MethodFSClose:
		var params FSCloseParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		result, err := s.serverForConnection(ctx).closeFile(&params)
		return result, mapFSRequestError(err)
	case MethodFSWriteFile:
		var params FSWriteFileParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := writeFile(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSCreateDirectory:
		var params FSCreateDirectoryParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := createDirectory(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSGetMetadata:
		var params FSGetMetadataParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := getMetadata(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSGetMetadataBatch:
		var params FSGetMetadataBatchParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		for _, path := range params.Paths {
			if err := validateFSWirePath("paths", path, params.Sandbox); err != nil {
				return nil, err
			}
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := getMetadataBatch(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSWatchMissing:
		var params FSWatchMissingParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		for _, missing := range params.Missing {
			if err := validateWirePathURI(missing); err != nil {
				return nil, requestError(-32602, "invalid params: missing must be an absolute file URI: "+err.Error())
			}
		}
		if params.Present != nil {
			if err := validateWirePathURI(*params.Present); err != nil {
				return nil, requestError(-32602, "invalid params: present must be an absolute file URI: "+err.Error())
			}
		}
		return s.serverForConnection(ctx).watchMissing(&params, processNotifierFromContext(ctx)), nil
	case MethodFSCanonicalize:
		var params FSCanonicalizeParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := canonicalize(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSReadDirectory:
		var params FSReadDirectoryParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := readDirectory(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSWalk:
		var params FSWalkParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := walkPath(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSRemove:
		var params FSRemoveParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("path", params.Path, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		result, err := removePath(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodFSCopy:
		var params FSCopyParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		if err := validateFSWirePath("sourcePath", params.SourcePath, params.Sandbox); err != nil {
			return nil, err
		}
		s.applyFSSandboxRuntimeOptions(params.Sandbox)
		if err := validateWirePathURI(params.DestinationPath); err != nil {
			return nil, requestError(-32602, "invalid params: destinationPath must be an absolute file URI: "+err.Error())
		}
		result, err := copyPath(ctx, &params)
		return result, mapFSRequestError(err)
	case MethodHTTPRequest:
		var params HTTPRequestParams
		if err := decodeParams(req.Params, &params); err != nil {
			return nil, err
		}
		return doHTTPRequest(ctx, &params, s.serverForConnection(ctx).httpClient)
	default:
		return nil, requestError(-32601, fmt.Sprintf("exec-server stub does not implement `%s` yet", req.Method))
	}
}

func execServerMethodFamily(method string) string {
	switch method {
	case MethodEnvironmentInfo:
		return "environment info"
	case MethodEnvironmentStatus:
		return "environment status"
	case MethodEnvironmentConfigRead:
		return "environment config"
	case MethodCapabilityRootsDiscover:
		return "capability discovery"
	case MethodProcessStart, MethodProcessRead, MethodProcessWrite, MethodProcessTerminate, MethodProcessSignal:
		return "exec"
	case MethodHTTPRequest:
		return "http"
	case MethodFSReadFile, MethodFSOpen, MethodFSReadBlock, MethodFSWriteBlock, MethodFSClose, MethodFSWriteFile, MethodFSCreateDirectory,
		MethodFSGetMetadata, MethodFSGetMetadataBatch, MethodFSWatchMissing, MethodFSCanonicalize, MethodFSReadDirectory, MethodFSWalk, MethodFSRemove, MethodFSCopy:
		return "filesystem"
	default:
		return ""
	}
}

func (s *Server) startProcess(ctx context.Context, params *ExecParams) (*ExecResponse, error) {
	if params == nil {
		return nil, errors.New("process/start params are required")
	}
	ctx, processSpan := startExecServerSpan(
		ctx,
		execServerProcessStartSpan,
		execServerProcessSpanAttributes(params.ProcessID, nil),
	)
	if processSpan != nil {
		defer processSpan.End()
	}
	if len(params.Argv) == 0 {
		return nil, requestError(-32602, "argv must not be empty")
	}
	if params.EnvPolicy != nil {
		switch params.EnvPolicy.Inherit {
		case "all", "core", "none":
		default:
			return nil, requestError(-32602, fmt.Sprintf("invalid envPolicy.inherit %q", params.EnvPolicy.Inherit))
		}
	}
	originalEnv := cloneShellSnapshotEnv(params.Env)
	// snapshotReader carries the unnamed shell snapshot file whenever the
	// executor prepared descriptor replay (Rust #48078).
	var snapshotReader *os.File
	preparedParams, preparedProxy, policyCancel, err := s.prepareExecutorNetworkProxy(ctx, params)
	if err != nil {
		return nil, err
	}
	params = preparedParams
	if s.shellSnapshots != nil {
		captureEnv := shellSnapshotEnvironment(nil)
		var credentialPairs []network.CredentialMaskPair
		if preparedProxy != nil {
			if source := preparedProxy.SnapshotSourceEnv(); source != nil {
				captureEnv = source
			}
			for key, value := range originalEnv {
				if generatedChildOnlyCAEnvOverride(key, value) {
					continue
				}
				captureEnv[key] = value
			}
			credentialPairs = preparedProxy.PrepareSnapshotCredentialMask(captureEnv)
		} else {
			for key, value := range originalEnv {
				captureEnv[key] = value
			}
		}
		snapshotCtx, snapshotSpan := startExecServerSpan(
			ctx,
			execServerPrepareSnapshotSpan,
			execServerProcessSpanAttributes(params.ProcessID, map[string]string{
				"snapshot_requested": strconv.FormatBool(params.ShellSnapshot != nil),
			}),
		)
		var credentialTextUnsafe func(string) bool
		if preparedProxy != nil {
			credentialTextUnsafe = preparedProxy.SnapshotTextContainsCredential
		}
		var restoreFallback func(map[string]string)
		if preparedProxy != nil {
			restoreFallback = preparedProxy.RestoreUnbrokeredEnvironment
		}
		rewritten, reader, rewriteErr := s.shellSnapshots.rewrite(snapshotCtx, params, captureEnv, credentialPairs, credentialTextUnsafe, restoreFallback)
		if snapshotSpan != nil {
			snapshotSpan.End()
		}
		if rewriteErr != nil {
			if policyCancel != nil {
				policyCancel()
			}
			if preparedProxy != nil {
				_ = preparedProxy.Close()
			}
			return nil, rewriteErr
		}
		params = rewritten
		snapshotReader = reader
	}
	preparedNetworkOwned := false
	defer func() {
		if preparedNetworkOwned {
			return
		}
		if policyCancel != nil {
			policyCancel()
		}
		if preparedProxy != nil {
			_ = preparedProxy.Close()
		}
	}()
	if hasJSONValue(params.Sandbox) {
		state, err := s.reserveProcessState(ctx, params)
		if err != nil {
			return nil, err
		}
		_, sandboxSpawnSpan := startExecServerSpan(
			ctx,
			execServerProcessSpawnSpan,
			execServerProcessSpanAttributes(params.ProcessID, nil),
		)
		started, supported, startErr := startExecServerSandboxProcess(params)
		if sandboxSpawnSpan != nil {
			sandboxSpawnSpan.End()
		}
		if startErr != nil {
			state.telemetry.spawnFailed(sandbox.SandboxTypeWindowsRestrictedToken)
			s.releaseStartingProcess(params.ProcessID, state)
			return nil, startErr
		}
		if supported {
			state.mu.Lock()
			state.sandboxType = sandbox.SandboxTypeWindowsRestrictedToken
			state.mu.Unlock()
			state.networkProxy = preparedProxy
			state.policyCancel = policyCancel
			preparedNetworkOwned = true
			if ctx.Err() != nil {
				s.releaseStartingProcess(params.ProcessID, state)
			}
			if !s.activateProcessState(params.ProcessID, state, nil, started.stdin, params.PipeStdin || params.TTY, params.TTY, len(started.readers)) {
				if started.terminate != nil {
					_ = started.terminate()
				}
				if started.close != nil {
					_ = started.close()
				}
				return nil, requestError(-32600, fmt.Sprintf("process %s start was cancelled", params.ProcessID))
			}
			state.mu.Lock()
			state.terminateFn = started.terminate
			if params.TTY && started.stdin != nil {
				state.signalFn = func() error {
					_, err := started.stdin.Write([]byte{3})
					return err
				}
			}
			state.mu.Unlock()
			state.telemetry.start(sandbox.SandboxTypeWindowsRestrictedToken)
			var readers sync.WaitGroup
			for index, reader := range started.readers {
				if reader == nil {
					state.finishStream()
					continue
				}
				stream := "pty"
				if !params.TTY {
					stream = "stdout"
					if index > 0 {
						stream = "stderr"
					}
				}
				readers.Add(1)
				go func(stream string, reader io.ReadCloser) {
					defer readers.Done()
					defer reader.Close()
					state.capture(stream, reader)
				}(stream, reader)
			}
			go func() {
				code, waitErr := started.wait()
				readers.Wait()
				if started.close != nil {
					if closeErr := started.close(); waitErr == nil && closeErr != nil {
						waitErr = closeErr
					}
				}
				state.finishWithCode(waitErr, &code)
			}()
			return newExecResponse(params.ProcessID, sandbox.SandboxTypeWindowsRestrictedToken), nil
		}
		s.releaseStartingProcess(params.ProcessID, state)
	}
	_, prepareSpan := startExecServerSpan(
		ctx,
		execServerPrepareSandboxSpan,
		execServerProcessSpanAttributes(params.ProcessID, nil),
	)
	command, cwd, sandboxType, err := prepareExecProcessWithRuntimeOptions(params, s.execProcessRuntimeOptions())
	if prepareSpan != nil {
		prepareSpan.End()
	}
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(command[0], command[1:]...)
	if params.Arg0 != nil {
		cmd.Args[0] = *params.Arg0
	}
	cmd.Dir = cwd
	cmd.Env = envPairs(childEnv(params))
	// Rust #48078: the shell snapshot reader rides along as an inherited
	// descriptor and is closed here once the child owns its own copy.
	if snapshotReader != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, snapshotReader)
		defer func() { _ = snapshotReader.Close() }()
	}
	if params.TTY {
		state, err := s.reserveProcessState(ctx, params)
		if err != nil {
			return nil, err
		}
		_, ttySpawnSpan := startExecServerSpan(
			ctx,
			execServerProcessSpawnSpan,
			execServerProcessSpanAttributes(params.ProcessID, nil),
		)
		var queryReader *terminalQueryReader
		var captureDone chan struct{}
		startCapture := func(master io.ReadWriteCloser) {
			queryReader = newTerminalQueryReader(master, master)
			captureDone = make(chan struct{})
			go func() {
				defer close(captureDone)
				state.capture("pty", queryReader)
				_ = queryReader.Close()
			}()
		}
		startedTTY, supported, startErr := startExecServerTTY(cmd, startCapture)
		if ttySpawnSpan != nil {
			ttySpawnSpan.End()
		}
		if startErr != nil {
			state.telemetry.spawnFailed(sandboxType)
			s.releaseStartingProcess(params.ProcessID, state)
			return nil, processStartSpawnFailure(startErr)
		}
		if supported {
			// Rust #41436: answer blocking terminal queries from the PTY and
			// remove them from the output the client sees. Unix parks the
			// reader on the master before the child can start; platforms that
			// only expose a reader after the spawn attach it here.
			if queryReader == nil {
				queryReader = newTerminalQueryReader(startedTTY.reader, startedTTY.stdin)
				captureDone = make(chan struct{})
				go func() {
					defer close(captureDone)
					state.capture("pty", queryReader)
					_ = queryReader.Close()
				}()
			}
			state.mu.Lock()
			state.sandboxType = sandboxType
			state.mu.Unlock()
			state.networkProxy = preparedProxy
			state.policyCancel = policyCancel
			preparedNetworkOwned = true
			if ctx.Err() != nil {
				s.releaseStartingProcess(params.ProcessID, state)
			}
			if !s.activateProcessState(params.ProcessID, state, cmd, startedTTY.stdin, params.PipeStdin || params.TTY, params.TTY, 1) {
				if startedTTY.kill != nil {
					_ = startedTTY.kill()
				}
				if startedTTY.wait != nil {
					_, _ = startedTTY.wait()
				}
				if startedTTY.closePTY != nil {
					_ = startedTTY.closePTY()
				}
				_ = queryReader.Close()
				if captureDone != nil {
					<-captureDone
				}
				if startedTTY.cleanup != nil {
					_ = startedTTY.cleanup()
				}
				return nil, requestError(-32600, fmt.Sprintf("process %s start was cancelled", params.ProcessID))
			}
			state.mu.Lock()
			state.terminateFn = startedTTY.kill
			state.signalFn = func() error {
				_, err := startedTTY.stdin.Write([]byte{3})
				return err
			}
			state.mu.Unlock()
			state.telemetry.start(sandboxType)
			go func() {
				code, waitErr := startedTTY.wait()
				select {
				case <-captureDone:
				case <-time.After(2 * time.Second):
					if startedTTY.closePTY != nil {
						_ = startedTTY.closePTY()
					}
					_ = queryReader.Close()
					<-captureDone
				}
				if startedTTY.closePTY != nil {
					_ = startedTTY.closePTY()
				}
				if startedTTY.cleanup != nil {
					_ = startedTTY.cleanup()
				}
				state.finishWithCode(waitErr, &code)
			}()
			return newExecResponse(params.ProcessID, sandboxType), nil
		}
		s.releaseStartingProcess(params.ProcessID, state)
	}
	// Rust #48483: the piped spawn must not allocate a console window when the
	// exec server itself has no console. The supported-TTY branch above returned
	// already and owns a pseudoconsole, so it is untouched.
	envutil.SuppressConsoleWindow(cmd)
	// Rust #47605: piped exec-server children use the shared child launcher's
	// NewSession mode (with Linux parent-death termination) rather than
	// inheriting the exec server's session.
	processgroup.PrepareChildSession(cmd)
	// Own the output pipes instead of using cmd.StdoutPipe: os/exec's Wait
	// closes the pipes it created, so a child that writes and exits quickly
	// could lose its buffered output before the capture goroutines drained it
	// (Rust reports every chunk before process/exited). With parent-owned ends,
	// EOF means the child closed them, which is independent of Wait.
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
		return nil, err
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter
	var stdin io.WriteCloser
	if params.PipeStdin || params.TTY {
		stdin, err = cmd.StdinPipe()
		if err != nil {
			_ = stdoutReader.Close()
			_ = stdoutWriter.Close()
			_ = stderrReader.Close()
			_ = stderrWriter.Close()
			return nil, err
		}
	}
	state, err := s.reserveProcessState(ctx, params)
	if err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
		_ = stderrReader.Close()
		_ = stderrWriter.Close()
		return nil, err
	}
	state.networkProxy = preparedProxy
	state.policyCancel = policyCancel
	state.sandboxType = sandboxType
	preparedNetworkOwned = true
	if ctx.Err() != nil {
		s.releaseStartingProcess(params.ProcessID, state)
		if stdin != nil {
			_ = stdin.Close()
		}
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
		_ = stderrReader.Close()
		_ = stderrWriter.Close()
		return nil, requestError(-32600, fmt.Sprintf("process %s start was cancelled", params.ProcessID))
	}
	_, spawnSpan := startExecServerSpan(
		ctx,
		execServerProcessSpawnSpan,
		execServerProcessSpanAttributes(params.ProcessID, nil),
	)
	err = cmd.Start()
	if spawnSpan != nil {
		spawnSpan.End()
	}
	if err != nil {
		state.telemetry.spawnFailed(sandboxType)
		s.releaseStartingProcess(params.ProcessID, state)
		if stdin != nil {
			_ = stdin.Close()
		}
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
		_ = stderrReader.Close()
		_ = stderrWriter.Close()
		return nil, processStartSpawnFailure(err)
	}
	// The child owns its duplicated ends now; the parent's copies must close or
	// the capture goroutines never see EOF.
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	if ctx.Err() != nil {
		s.releaseStartingProcess(params.ProcessID, state)
	}
	if !s.activateProcessState(params.ProcessID, state, cmd, stdin, params.PipeStdin || params.TTY, params.TTY, 2) {
		if stdin != nil {
			_ = stdin.Close()
		}
		_ = stdoutReader.Close()
		_ = stderrReader.Close()
		_ = processgroup.TerminateProcessTree(cmd.Process)
		_ = cmd.Wait()
		return nil, requestError(-32600, fmt.Sprintf("process %s start was cancelled", params.ProcessID))
	}
	state.telemetry.start(sandboxType)
	stdoutStream := "stdout"
	stderrStream := "stderr"
	if params.TTY {
		stdoutStream = "pty"
		stderrStream = "pty"
	}
	var capture sync.WaitGroup
	capture.Add(2)
	go func() {
		defer capture.Done()
		state.capture(stdoutStream, stdoutReader)
		_ = stdoutReader.Close()
	}()
	go func() {
		defer capture.Done()
		state.capture(stderrStream, stderrReader)
		_ = stderrReader.Close()
	}()
	go func() {
		err := cmd.Wait()
		// Rust keeps forwarding the child's final bytes after the wait
		// completes, and only then lets the exit event out. Publishing exit
		// first would let a `process/read` that starts from the previous
		// sequence observe the exit record with the trailing chunks missing
		// (the chunk lands right after it). Drain the captures first, with a
		// bounded fallback for a detached child that keeps a pipe open.
		drained := make(chan struct{})
		go func() {
			capture.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(execServerExitOutputGrace):
			// Streams closed but their capture goroutines have not returned yet:
			// the final chunk is already recorded, so waiting cannot stall. With
			// streams still open, a descendant owns the pipe: publish the exit and
			// let the streams close (and report process/closed) on their own.
			if state.openStreamCount() == 0 {
				<-drained
			}
		}
		state.finish(err)
	}()
	return newExecResponse(params.ProcessID, sandboxType), nil
}

func newExecResponse(processID string, sandboxType sandbox.SandboxType) *ExecResponse {
	wire := processSandboxTypeToProtocol(sandboxType)
	return &ExecResponse{ProcessID: processID, SandboxType: &wire}
}

func processSandboxTypeToProtocol(sandboxType sandbox.SandboxType) ProcessSandboxType {
	switch sandboxType {
	case sandbox.SandboxTypeMacosSeatbelt:
		return ProcessSandboxMacosSeatbelt
	case sandbox.SandboxTypeLinuxSeccomp:
		return ProcessSandboxLinuxSeccomp
	case sandbox.SandboxTypeWindowsRestrictedToken:
		return ProcessSandboxWindowsRestrictedToken
	case sandbox.SandboxTypeWindowsMxc:
		return ProcessSandboxWindowsMxc
	default:
		return ProcessSandboxNone
	}
}

func SandboxTypeFromProtocol(sandboxType *ProcessSandboxType) *sandbox.SandboxType {
	if sandboxType == nil {
		return nil
	}
	value := sandbox.SandboxTypeNone
	switch *sandboxType {
	case ProcessSandboxMacosSeatbelt:
		value = sandbox.SandboxTypeMacosSeatbelt
	case ProcessSandboxLinuxSeccomp:
		value = sandbox.SandboxTypeLinuxSeccomp
	case ProcessSandboxWindowsRestrictedToken:
		value = sandbox.SandboxTypeWindowsRestrictedToken
	case ProcessSandboxWindowsMxc:
		value = sandbox.SandboxTypeWindowsMxc
	}
	return &value
}

func (s *Server) reserveProcessState(ctx context.Context, params *ExecParams) (*processState, error) {
	state := &processState{
		id:           params.ProcessID,
		starting:     true,
		nextSeq:      1,
		seenWriteIDs: map[string]bool{},
		notify:       processNotifierFromContext(ctx),
		retention:    execServerExitedProcessRetention,
		telemetry:    newProcessTelemetry(ctx, params, s.executorRegistrationIdentityValue()),
	}
	state.onClosed = func() {
		timer := time.NewTimer(state.retention)
		defer timer.Stop()
		<-timer.C
		s.mu.Lock()
		if s.processes[params.ProcessID] == state {
			delete(s.processes, params.ProcessID)
		}
		s.mu.Unlock()
	}
	state.cond = sync.NewCond(&state.mu)
	s.mu.Lock()
	if s.processes[params.ProcessID] != nil {
		s.mu.Unlock()
		return nil, requestError(-32600, fmt.Sprintf("process %s already exists", params.ProcessID))
	}
	s.processes[params.ProcessID] = state
	s.mu.Unlock()
	return state, nil
}

func (s *Server) activateProcessState(processID string, state *processState, cmd *exec.Cmd, stdin io.WriteCloser, pipeStdin bool, tty bool, openStreams int) bool {
	s.mu.Lock()
	if s.processes[processID] != state {
		s.mu.Unlock()
		return false
	}
	state.mu.Lock()
	state.cmd = cmd
	state.stdin = stdin
	state.pipeStdin = pipeStdin
	state.tty = tty
	state.openStreams = openStreams
	state.starting = false
	state.cond.Broadcast()
	state.mu.Unlock()
	s.mu.Unlock()
	return true
}

func (s *Server) releaseStartingProcess(processID string, state *processState) {
	s.mu.Lock()
	if s.processes[processID] == state {
		delete(s.processes, processID)
	}
	s.mu.Unlock()
	state.closeNetworkResources()
}

func (s *Server) prepareExecutorNetworkProxy(ctx context.Context, params *ExecParams) (*ExecParams, *network.PreparedProxyManagedNetwork, context.CancelFunc, error) {
	if params == nil {
		return params, nil, nil, nil
	}
	if params.NetworkProxy == nil {
		// Rust #61372: a mandatory TCP upstream requires an executor-local
		// managed proxy; it cannot ride a caller-supplied managed-network
		// context or an enforcement request with no proxy launch.
		if (params.EnforceManagedNetwork || params.ManagedNetwork != nil) && s.tcpUpstreamProxyValue() != nil {
			return nil, nil, nil, requestError(-32602, "a mandatory TCP upstream requires an executor-local managed proxy")
		}
		return params, nil, nil, nil
	}
	launch := params.NetworkProxy
	if launch.PolicyDecisionTimeoutMS != nil && *launch.PolicyDecisionTimeoutMS == 0 {
		return nil, nil, nil, requestError(-32602, "network policy decision callback timeout must be nonzero")
	}
	if launch.PolicyDecisionTimeoutMS != nil && (params.ProcessID == "" || len(params.ProcessID) > MaxNetworkPolicyProcessIDBytes) {
		return nil, nil, nil, requestError(-32602, fmt.Sprintf("callback-enabled process ID must be non-empty and at most %d bytes", MaxNetworkPolicyProcessIDBytes))
	}
	preparedParams := *params
	preparedParams.Env = childEnv(params)
	preparedParams.EnvPolicy = nil
	if runtime.GOOS == "windows" && !hasJSONValue(params.Sandbox) {
		stripManagedProxyEnv(preparedParams.Env)
		preparedParams.NetworkProxy = nil
		preparedParams.ManagedNetwork = nil
		preparedParams.EnforceManagedNetwork = false
		return &preparedParams, nil, nil, nil
	}
	proxyConfig, err := launch.Proxy.ProxyConfig()
	if err != nil {
		return nil, nil, nil, requestError(-32602, "invalid network proxy config: "+err.Error())
	}
	// Rust #48568: the executor's trusted startup routing decides whether
	// permitted private IPs may use the upstream proxy. The wire policy (and a
	// remote controller launch) cannot enable it.
	proxyConfig.PrivateIPsViaUpstream = s.proxyPrivateIPsViaUpstreamValue()
	proxyConfig.TcpUpstreamProxy = s.tcpUpstreamProxyValue()
	proxyConfig.EnvironmentID = stringValue(launch.EnvironmentID)
	proxyConfig.CredentialBroker = s.credentialBrokers.BrokerIfEnabled(
		proxyConfig.EnvironmentID,
		launch.AuditMetadata.ConversationID,
		proxyConfig.Network,
		preparedParams.Env,
	)
	processTelemetry := newProcessTelemetry(ctx, params, s.executorRegistrationIdentityValue())
	proxyConfig.AuditMetadata = network.ProxyAuditMetadata{
		ConversationID: launch.AuditMetadata.ConversationID,
		AppVersion:     launch.AuditMetadata.AppVersion,
		UserAccountID:  launch.AuditMetadata.UserAccountID,
		AuthMode:       launch.AuditMetadata.AuthMode,
		Originator:     launch.AuditMetadata.Originator,
		UserEmail:      launch.AuditMetadata.UserEmail,
		TerminalType:   launch.AuditMetadata.TerminalType,
		Model:          launch.AuditMetadata.Model,
		Slug:           launch.AuditMetadata.Slug,
		ProcessLog:     processTelemetry.networkProcessLogMetadata(),
	}
	policyCtx, policyCancel := context.WithCancel(context.Background())
	if launch.PolicyDecisionTimeoutMS != nil {
		controllerTimeout := time.Duration(*launch.PolicyDecisionTimeoutMS) * time.Millisecond
		processID := params.ProcessID
		proxyConfig.PolicyDecider = network.ProxyPolicyDeciderFunc(func(requestCtx context.Context, request network.ProxyPolicyRequest) network.ProxyDecision {
			if request.Host == "" || len(request.Host) > MaxNetworkPolicyHostBytes || containsControlOrWhitespace(request.Host) || request.Port == 0 {
				return network.DenyProxyDecision(NetworkPolicyDenialReason)
			}
			sender := s.currentRequestSender()
			if sender == nil {
				return network.DenyProxyDecision(NetworkPolicyDenialReason)
			}
			callCtx, cancel := context.WithCancel(requestCtx)
			defer cancel()
			go func() {
				select {
				case <-policyCtx.Done():
					cancel()
				case <-callCtx.Done():
				}
			}()
			var response NetworkPolicyRequestResponse
			err := sender.call(callCtx, MethodNetworkPolicyRequest, NetworkPolicyRequestParams{
				ProcessID: processID,
				Request:   NetworkPolicyRequestFromProxy(request),
			}, controllerTimeout+networkPolicyTransportTimeoutMargin, &response)
			if err != nil {
				return network.DenyProxyDecision(NetworkPolicyDenialReason)
			}
			switch response.Decision.Type {
			case "allow":
				return network.AllowProxyDecision()
			case "ask":
				return network.AskProxyDecision(response.Decision.Reason)
			case "deny":
				return network.DenyProxyDecision(response.Decision.Reason)
			default:
				return network.DenyProxyDecision(NetworkPolicyDenialReason)
			}
		})
	}
	// Rust #38670: forward final executor-local proxy policy decisions to the
	// controller as best-effort network/policyDecision notifications so audit
	// events carry controller-trusted session and execution metadata.
	processID := params.ProcessID
	proxyConfig.AuditSink = func(event network.ProxyPolicyAuditEvent) {
		notify := processNotifierFromContext(ctx)
		if notify == nil || strings.TrimSpace(processID) == "" {
			return
		}
		var method *string
		if strings.TrimSpace(event.Method) != "" {
			value := event.Method
			method = &value
		}
		var client *string
		if strings.TrimSpace(event.Client) != "" {
			value := event.Client
			client = &value
		}
		notify(MethodNetworkPolicyDecision, NetworkPolicyDecisionNotification{
			ProcessID:      processID,
			Timestamp:      event.Timestamp,
			Scope:          event.Scope,
			Decision:       event.Decision,
			Source:         string(event.Source),
			Reason:         event.Reason,
			Protocol:       NetworkPolicyRequestFromProxy(event.Request).Protocol,
			Host:           event.Request.Host,
			Port:           event.Request.Port,
			Method:         method,
			Client:         client,
			PolicyOverride: event.PolicyOverride,
		})
	}
	prepared, err := network.StartProxyManagedNetwork(context.Background(), proxyConfig, preparedParams.Env)
	if err != nil {
		policyCancel()
		return nil, nil, nil, requestError(-32603, "failed to start executor network proxy: "+err.Error())
	}
	preparedParams.Env = prepared.EnvSnapshot()
	if launch.Proxy.CredentialMasking {
		// Rust #62050 ShellStartupCredentials::apply: only a plain `bash -c`
		// startup masks here; a protected zsh snapshot and every unsupported
		// startup keep the child's real credentials.
		switch shellStartupCredentialsForCommand(params, preparedParams.Env) {
		case shellStartupMaskedCommand:
			if err := prepared.HandleUnmaskedCredentials(preparedParams.Env, network.CredentialMaskingFailureWarn); err != nil {
				_ = prepared.Close()
				policyCancel()
				return nil, nil, nil, requestError(-32602, err.Error())
			}
		case shellStartupProtectedSnapshot:
			prepared.RestoreUnbrokeredEnvironment(preparedParams.Env)
		default:
			slog.Warn("credential masking is unavailable for this shell startup; preserving shell profiles and snapshots and running with unmasked credentials")
			prepared.RestoreUnbrokeredEnvironment(preparedParams.Env)
		}
	}
	sandboxContext := prepared.SandboxContextSnapshot()
	preparedParams.ManagedNetwork = &ManagedNetworkSandboxContext{
		LoopbackPorts:                  append([]uint16(nil), sandboxContext.LoopbackPorts...),
		AllowLocalBinding:              sandboxContext.AllowLocalBinding,
		AllowUnixSockets:               append([]string(nil), sandboxContext.AllowUnixSockets...),
		DangerouslyAllowAllUnixSockets: sandboxContext.DangerouslyAllowAllUnixSockets,
	}
	preparedParams.EnforceManagedNetwork = true
	return &preparedParams, prepared, policyCancel, nil
}

// shellStartupCredentials mirrors Rust #62050's ShellStartupCredentials: how the
// proxy handles brokered credentials while an executor shell starts.
type shellStartupCredentials int

const (
	// shellStartupProtectedSnapshot replays a trusted zsh login snapshot whose
	// captured state masks credentials after it is built.
	shellStartupProtectedSnapshot shellStartupCredentials = iota
	// shellStartupMaskedCommand masks the credentials of a plain `bash -c`
	// whose startup files the executor controls.
	shellStartupMaskedCommand
	// shellStartupUnmaskedCommand keeps the child's real credentials.
	shellStartupUnmaskedCommand
)

// shellStartupCredentialsForCommand classifies the original shell environment
// before proxy preparation rewrites it (Rust
// ShellStartupCredentials::for_command).
func shellStartupCredentialsForCommand(params *ExecParams, env map[string]string) shellStartupCredentials {
	if params == nil {
		return shellStartupUnmaskedCommand
	}
	var snapshot *ShellInfo
	if params.ShellSnapshot != nil {
		snapshot = &params.ShellSnapshot.Shell
	}
	return classifyShellStartup(params.Argv, params.Arg0, snapshot, env, shellStartupPlatformSupportsCredentials())
}

// shellStartupPlatformSupportsCredentials matches Rust's
// `cfg!(any(target_os = "linux", target_os = "macos"))` guard.
func shellStartupPlatformSupportsCredentials() bool {
	return runtime.GOOS == "linux" || runtime.GOOS == "darwin"
}

// classifyShellStartup implements Rust's classification with the platform guard
// passed in so the unix semantics stay testable on every host.
func classifyShellStartup(argv []string, arg0 *string, snapshot *ShellInfo, env map[string]string, unix bool) shellStartupCredentials {
	if arg0 != nil || !unix {
		return shellStartupUnmaskedCommand
	}
	if snapshot != nil {
		// Only this exact login invocation can be replayed from a protected
		// snapshot; any other snapshot startup stays unmasked.
		if supportsCredentialSnapshot(argv, snapshot.Name, snapshot.Path) {
			return shellStartupProtectedSnapshot
		}
		return shellStartupUnmaskedCommand
	}
	if supportsMaskedBashCommand(argv, env) {
		return shellStartupMaskedCommand
	}
	return shellStartupUnmaskedCommand
}

// supportsCredentialSnapshot reports whether the launch replays the exact zsh
// login command a protected snapshot was captured for.
func supportsCredentialSnapshot(argv []string, shellName string, shellPath string) bool {
	if shellName != "zsh" || len(argv) != 3 || argv[1] != "-lc" || argv[0] != shellPath {
		return false
	}
	return filepath.Base(strings.TrimSpace(argv[0])) == "zsh"
}

// supportsMaskedBashCommand reports a plain `bash -c` whose startup files come
// from the executor rather than an inherited profile.
func supportsMaskedBashCommand(argv []string, env map[string]string) bool {
	if len(argv) != 3 || argv[1] != "-c" {
		return false
	}
	if filepath.Base(strings.TrimSpace(argv[0])) != "bash" {
		return false
	}
	for _, key := range []string{"BASH_ENV", "ENV", "SSH_CLIENT", "SSH2_CLIENT"} {
		if _, ok := env[key]; ok {
			return false
		}
	}
	return true
}

func stripManagedProxyEnv(env map[string]string) {
	for _, key := range append(append([]string{}, network.ProxyURLEnvKeys...), network.NoProxyEnvKeys...) {
		delete(env, key)
		delete(env, strings.ToLower(key))
	}
	delete(env, network.ProxyActiveEnvKey)
	delete(env, network.ProxyAllowLocalBindingEnvKey)
}

// generatedChildOnlyCAEnvOverride reports whether a caller supplied a managed
// proxy bundle path for a child-only CA variable. Rust #61349 keeps such
// generated defaults out of shell snapshots so a login shell's explicit value
// can take precedence.
func generatedChildOnlyCAEnvOverride(key string, value string) bool {
	if value == "" {
		return false
	}
	for _, childKey := range network.ProxyChildOnlyCAEnvKeys {
		if key == childKey {
			return network.IsManagedMITMCATrustBundlePath(value)
		}
	}
	return false
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func prepareExecProcess(params *ExecParams, allowedSymlinkedCodexHome string) ([]string, string, sandbox.SandboxType, error) {
	return prepareExecProcessWithTransparentTCP(params, allowedSymlinkedCodexHome, false)
}

// execProcessRuntimeOptions carries the trusted executor startup state that
// shapes sandbox launches (Rust exec-server ExecServerRuntimeOptions). None of
// it can be set by repository config, a command environment or a request.
type execProcessRuntimeOptions struct {
	AllowedSymlinkedCodexHome string
	TransparentTCP            bool
	LinuxSandboxPIDNamespace  string
}

func (s *Server) execProcessRuntimeOptions() execProcessRuntimeOptions {
	if s == nil {
		return execProcessRuntimeOptions{}
	}
	return execProcessRuntimeOptions{
		AllowedSymlinkedCodexHome: s.allowedSymlinkedCodexHomeValue(),
		TransparentTCP:            s.linuxSandboxTransparentTCPValue(),
		LinuxSandboxPIDNamespace:  s.linuxSandboxPIDNamespaceValue(),
	}
}

// prepareExecProcessWithTransparentTCP adds the executor's trusted transparent
// TCP switch (Rust #61372 ExecServerRuntimeOptions::linux_sandbox_transparent_tcp).
func prepareExecProcessWithTransparentTCP(params *ExecParams, allowedSymlinkedCodexHome string, transparentTCP bool) ([]string, string, sandbox.SandboxType, error) {
	return prepareExecProcessWithRuntimeOptions(params, execProcessRuntimeOptions{
		AllowedSymlinkedCodexHome: allowedSymlinkedCodexHome,
		TransparentTCP:            transparentTCP,
	})
}

// prepareExecProcessWithRuntimeOptions applies the trusted executor startup
// options, including the startup-only Linux PID namespace policy (Rust #47989).
func prepareExecProcessWithRuntimeOptions(params *ExecParams, opts execProcessRuntimeOptions) ([]string, string, sandbox.SandboxType, error) {
	allowedSymlinkedCodexHome := opts.AllowedSymlinkedCodexHome
	command := append([]string(nil), params.Argv...)
	// Rust #61372/#61851 keep the capture request and the executor's trusted
	// startup switch apart: only the request-derived flag gates the launch and
	// forces managed-network enforcement, while the startup switch rides on the
	// sandbox plan and takes effect only for a managed launch
	// (sandboxing::Linux::prepare). Folding them together here rejected native
	// launches and stamped --transparent-tcp onto unmanaged commands.
	transparentTCP := params.requestsTransparentTCP()
	if transparentTCP && (runtime.GOOS != "linux" || !hasJSONValue(params.Sandbox)) {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, "transparent TCP requires a managed Linux sandbox")
	}
	enforceManagedNetwork := params.EnforceManagedNetwork || transparentTCP
	cwd, err := nativeExecServerPath(params.CWD, "cwd")
	if err != nil {
		return nil, "", sandbox.SandboxTypeNone, err
	}
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return nil, "", sandbox.SandboxTypeNone, err
		}
	}
	if !hasJSONValue(params.Sandbox) {
		return command, cwd, sandbox.SandboxTypeNone, nil
	}
	if params.EnforceManagedNetwork && params.ManagedNetwork == nil {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, "managed network enforcement requires managedNetwork context")
	}
	if runtime.GOOS == "windows" {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, "sandboxed remote process launch is not supported on Windows")
	}
	var sandboxContext FileSystemSandboxContext
	if err := json.Unmarshal(params.Sandbox, &sandboxContext); err != nil {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, fmt.Sprintf("invalid sandbox context: %v", err))
	}
	if err := sandboxContext.SandboxOverride.Validate(); err != nil {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, "invalid sandbox context: "+err.Error())
	}
	// Rust deserializes windows_sandbox_level as a kebab-case enum, so an
	// unrecognized level is an invalid-params error rather than a fallback.
	if _, err := parseWindowsSandboxLevelValue(sandboxContext.WindowsSandboxLevel); err != nil {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, "invalid sandbox context: "+err.Error())
	}
	if !hasJSONValue(sandboxContext.Permissions) {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, "invalid sandbox context: permissions are required")
	}
	if err := sandboxContext.WindowsSandboxProxySettingsMode.Validate(); err != nil {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, "invalid sandbox context: "+err.Error())
	}
	sandboxCWD := cwd
	if strings.TrimSpace(sandboxContext.CWD) != "" {
		sandboxCWD, err = nativeExecServerPath(sandboxContext.CWD, "sandbox cwd")
		if err != nil {
			return nil, "", sandbox.SandboxTypeNone, err
		}
	}
	profileJSON, err := nativePermissionProfileJSON(sandboxContext.Permissions)
	if err != nil {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, fmt.Sprintf("invalid sandbox permission path URI: %v", err))
	}
	profile, err := sandbox.ParseRuntimePermissionProfileJSON(profileJSON)
	if err != nil {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, fmt.Sprintf("invalid sandbox permission profile: %v", err))
	}
	managedNetworkJSON, err := managedNetworkSandboxContextJSON(params)
	if err != nil {
		return nil, "", sandbox.SandboxTypeNone, requestError(-32602, fmt.Sprintf("invalid managed network context: %v", err))
	}
	plan, err := sandbox.BuildCommandRunPlan(&sandbox.CommandRunRequest{
		ResolvedPermissionProfile:     profile,
		ResolvedPermissionProfileID:   "exec-server",
		ResolvedPermissionProfileJSON: profileJSON,
		CWD:                           cwd,
		WorkspaceRoots:                sandboxContext.WorkspaceRoots,
		// Rust #60663: the execution host supplies the helper binaries and the
		// validated managed-network CA bundle the sandboxed child must read.
		SandboxReadableRoots:      execServerRuntimeReadablePaths(params),
		UseLegacyLandlock:         sandboxContext.UseLegacyLandlock,
		AllowNetworkForProxy:      enforceManagedNetwork,
		ManagedNetworkJSON:        managedNetworkJSON,
		TransparentTCP:            opts.TransparentTCP,
		LinuxSandboxPIDNamespace:  sandbox.LinuxSandboxPIDNamespace(opts.LinuxSandboxPIDNamespace),
		AllowedSymlinkedCodexHome: allowedSymlinkedCodexHome,
		Command:                   command,
	})
	if err != nil {
		return nil, "", sandbox.SandboxTypeNone, processSandboxPreparationFailure(err)
	}
	if err := plan.UnsupportedError(); err != nil {
		return nil, "", sandbox.SandboxTypeNone, processSandboxUnavailableFailure("sandbox intent cannot be enforced on this executor")
	}
	if profile.Disabled {
		return nil, "", sandbox.SandboxTypeNone, processSandboxUnavailableFailure("sandbox intent cannot be enforced on this executor")
	}
	runSandboxIntegrityChecks(plan, string(sandboxContext.SandboxOverride), cwd, plan.Command, params.Env)
	plan.CWD = cwd
	_ = sandboxCWD
	if runtime.GOOS == "linux" && sandboxCWD != cwd {
		wrapped, wrapErr := sandbox.CreateLinuxSandboxCommandArgsForLinuxSandboxOptions(sandbox.LinuxSandboxCommandArgsOptions{
			Command:              command,
			CommandCWD:           cwd,
			ProfileJSON:          profileJSON,
			SandboxPolicyCWD:     sandboxCWD,
			UseLegacyLandlock:    sandboxContext.UseLegacyLandlock,
			AllowNetworkForProxy: enforceManagedNetwork,
			ManagedNetworkJSON:   managedNetworkJSON,
			TransparentTCP:       opts.TransparentTCP,
			PIDNamespace:         sandbox.LinuxSandboxPIDNamespace(sandboxContext.linuxSandboxPIDNamespace),
		})
		if wrapErr != nil {
			return nil, "", sandbox.SandboxTypeNone, processSandboxPreparationFailure(wrapErr)
		}
		plan.Command = wrapped
	}
	return plan.Command, plan.CWD, plan.SandboxType, nil
}

// execServerRuntimeReadablePaths lists executor-owned files that restricted
// reads must expose to a sandboxed child (Rust #60663): the helper executable
// that re-enters the sandbox to apply seccomp, and the CA bundle selected by
// the child environment for a managed network. Paths are validated on this
// host and deduplicated; a relative or missing path is ignored.
func execServerRuntimeReadablePaths(params *ExecParams) []string {
	var paths []string
	if runtime.GOOS == "linux" {
		if executable, err := os.Executable(); err == nil {
			if absolute, absErr := filepath.Abs(executable); absErr == nil {
				paths = append(paths, filepath.Clean(absolute))
			}
		}
		if helper, err := exec.LookPath("codex-linux-sandbox"); err == nil {
			if absolute, absErr := filepath.Abs(helper); absErr == nil {
				paths = append(paths, filepath.Clean(absolute))
			}
		}
	}
	if params != nil && params.ManagedNetwork != nil {
		for _, key := range append(append([]string{}, network.ProxyCustomCAEnvKeys...), network.ProxyChildOnlyCAEnvKeys...) {
			path := strings.TrimSpace(params.Env[key])
			if path == "" || !filepath.IsAbs(path) || !network.IsManagedMITMCATrustBundlePath(path) {
				continue
			}
			paths = append(paths, filepath.Clean(path))
		}
	}
	seen := map[string]bool{}
	out := paths[:0]
	for _, path := range paths {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, path)
	}
	return out
}

// managedNetworkSandboxContextJSON serializes the prepared managed-network
// context for the Linux sandbox helper. Rust #45534 hands the context to the
// helper on proxy-routed launches, and the helper treats its presence as the
// proxy-mode switch and reads `dangerouslyAllowAllUnixSockets` from it.
func managedNetworkSandboxContextJSON(params *ExecParams) (string, error) {
	if params == nil || !params.EnforceManagedNetwork || params.ManagedNetwork == nil {
		return "", nil
	}
	encoded, err := json.Marshal(params.ManagedNetwork)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func nativeExecServerPath(raw string, label string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) < len("file:") || !strings.EqualFold(raw[:len("file:")], "file:") {
		return raw, nil
	}
	uri, err := utils.Parse(raw)
	if err != nil {
		return "", requestError(-32602, fmt.Sprintf("%s URI `%s` is not valid on this exec-server host: %v", label, raw, err))
	}
	native, err := uri.HostNativePath()
	if err != nil {
		return "", requestError(-32602, fmt.Sprintf("%s URI `%s` is not valid on this exec-server host: %v", label, raw, err))
	}
	return native, nil
}

func nativePermissionProfileJSON(raw json.RawMessage) (string, error) {
	var profile any
	if err := json.Unmarshal(raw, &profile); err != nil {
		return "", err
	}
	if err := rewritePermissionProfilePaths(profile, func(path string) (string, error) {
		if len(path) < len("file:") || !strings.EqualFold(path[:len("file:")], "file:") {
			return path, nil
		}
		uri, err := utils.Parse(path)
		if err != nil {
			return "", err
		}
		return uri.HostNativePath()
	}); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(profile)
	return string(encoded), err
}

func rewritePermissionProfilePaths(value any, rewrite func(string) (string, error)) error {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	fileSystem, _ := object["file_system"].(map[string]any)
	entries, _ := fileSystem["entries"].([]any)
	for _, entryValue := range entries {
		entry, _ := entryValue.(map[string]any)
		pathObject, _ := entry["path"].(map[string]any)
		if pathObject["type"] != "path" {
			continue
		}
		path, _ := pathObject["path"].(string)
		if path == "" {
			continue
		}
		rewritten, err := rewrite(path)
		if err != nil {
			return err
		}
		pathObject["path"] = rewritten
	}
	return nil
}

func (s *Server) readProcess(params *ReadParams) (*ReadResponse, error) {
	return s.readProcessForConnection(context.Background(), params)
}

func (s *Server) readProcessForConnection(ctx context.Context, params *ReadParams) (*ReadResponse, error) {
	if params.MaxBytes != nil && *params.MaxBytes < 0 {
		return nil, requestError(-32602, "maxBytes must not be negative")
	}
	state := s.lookup(params.ProcessID)
	if state == nil {
		return nil, requestError(-32600, fmt.Sprintf("unknown process id %s", params.ProcessID))
	}
	state.mu.Lock()
	starting := state.starting
	state.mu.Unlock()
	if starting {
		return nil, requestError(-32600, fmt.Sprintf("process id %s is starting", params.ProcessID))
	}
	after := uint64(0)
	if params.AfterSeq != nil {
		after = *params.AfterSeq
	}
	var detached <-chan struct{}
	if protocol := protocolStateFromContext(ctx); protocol != nil {
		detached = protocol.detached
	}
	response, attached := state.read(after, params.MaxBytes, params.WaitMS, detached)
	if !attached {
		return nil, requestError(-32600, "session has been resumed by another connection")
	}
	return response, nil
}

func (s *Server) writeProcess(params *WriteParams) (*WriteResponse, error) {
	if params.WriteID == "" {
		return nil, requestError(-32602, "writeId must not be empty")
	}
	if _, err := base64.StdEncoding.DecodeString(params.Chunk); err != nil {
		return nil, requestError(-32602, "invalid base64 process input: "+err.Error())
	}
	state := s.lookup(params.ProcessID)
	if state == nil {
		return &WriteResponse{Status: "unknownProcess"}, nil
	}
	return state.write(params)
}

func (s *Server) terminateProcess(params *TerminateParams) (*TerminateResponse, error) {
	s.mu.Lock()
	state := s.processes[params.ProcessID]
	if state == nil {
		s.mu.Unlock()
		return &TerminateResponse{Running: false}, nil
	}
	state.mu.Lock()
	starting := state.starting
	state.mu.Unlock()
	if starting {
		delete(s.processes, params.ProcessID)
		s.mu.Unlock()
		state.closeNetworkResources()
		return &TerminateResponse{Running: true}, nil
	}
	s.mu.Unlock()
	return state.terminate(), nil
}

func (s *Server) signalProcess(params *SignalParams) (*SignalResponse, error) {
	if params.Signal != "interrupt" {
		return nil, requestError(-32602, fmt.Sprintf("unsupported process signal %s", params.Signal))
	}
	state := s.lookup(params.ProcessID)
	if state == nil {
		return &SignalResponse{}, nil
	}
	return state.signal(params)
}

func (s *Server) lookup(processID string) *processState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.processes[processID]
}

func readFile(ctx context.Context, params *FSReadFileParams) (*FSReadFileResponse, error) {
	return readFileContext(ctx, params)
}

// readFileContext reads a regular file in bounded chunks and checks the request
// context before each chunk. Rust #49696: a caller that goes away cancels the
// read between chunks instead of waiting for the whole file, while the 512 MiB
// limit, the symlink options, and the regular-file validation stay unchanged.
// In-process callers without a request context pass context.Background().
func readFileContext(ctx context.Context, params *FSReadFileParams) (*FSReadFileResponse, error) {
	var sandboxed FSReadFileResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSReadFile, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	if params != nil && params.FollowSymlinks != nil && !*params.FollowSymlinks {
		if linkPath, err := noFollowSymlinkComponent(path); err != nil {
			return nil, err
		} else if linkPath != "" {
			return nil, requestError(-32600, fmt.Sprintf("fs/open path %s traverses symlink %s", params.Path, linkPath))
		}
	}
	file, err := openRegularFileForRead(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxReadFileBytes {
		return nil, tooLargeFileError()
	}
	data, err := readBoundedFileData(ctx, file)
	if err != nil {
		return nil, err
	}
	return &FSReadFileResponse{DataBase64: base64.StdEncoding.EncodeToString(data)}, nil
}

func tooLargeFileError() error {
	return requestError(-32600, fmt.Sprintf("file is too large to read: limit is %d bytes", maxReadFileBytes))
}

// readBoundedFileData drains a reader in bounded chunks, cancelling between
// chunks when the request context ends. Each chunk is capped at
// fileReadChunkSize, the same bound the streamed read path uses, so a canceled
// read stops within one chunk of the caller going away (Rust #49696).
func readBoundedFileData(ctx context.Context, reader io.Reader) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	chunk := make([]byte, fileReadChunkSize)
	data := make([]byte, 0, fileReadChunkSize)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		count, readErr := reader.Read(chunk)
		if count > 0 {
			if int64(len(data))+int64(count) > maxReadFileBytes {
				return nil, tooLargeFileError()
			}
			data = append(data, chunk[:count]...)
		}
		if readErr == io.EOF {
			return data, nil
		}
		if readErr != nil {
			return nil, readErr
		}
	}
}

func (s *Server) openFile(params *FSOpenParams) (*FSOpenResponse, error) {
	if params == nil {
		return nil, errors.New("fs/open params are required")
	}
	if err := validateFileHandleID(params.HandleID); err != nil {
		return nil, err
	}
	// Rust #66615 reserves the handle ID before dispatch admission, so an
	// fs/close for this ID can cancel an open that has not touched the
	// filesystem yet instead of acknowledging a close it cannot honor.
	registration, err := s.reserveFileHandleOpen(params.HandleID)
	if err != nil {
		return nil, err
	}
	installed := false
	defer func() {
		if !installed {
			registration.abort()
		}
	}()
	// Rust #50177: `replace` creates or truncates the file for positional
	// writes; `read` (the default) preserves the read-only open.
	mode := strings.ToLower(strings.TrimSpace(params.Mode))
	if mode == "" {
		mode = fsOpenModeRead
	}
	if mode != fsOpenModeRead && mode != fsOpenModeReplace {
		return nil, requestError(-32600, fmt.Sprintf("unsupported fs/open mode `%s`", params.Mode))
	}
	openOperation := MethodFSReadFile
	if mode == fsOpenModeReplace {
		openOperation = MethodFSWriteFile
	}
	if required, _, _, _, _, err := prepareFSSandboxForOperation(params.Sandbox, openOperation); err != nil {
		return nil, err
	} else if required {
		if mode == fsOpenModeReplace {
			return nil, requestError(-32600, "streaming file writes do not support platform sandboxing")
		}
		return nil, requestError(-32600, "streaming file reads do not support platform sandboxing")
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	if params != nil && params.FollowSymlinks != nil && !*params.FollowSymlinks {
		if linkPath, err := noFollowSymlinkComponent(path); err != nil {
			return nil, err
		} else if linkPath != "" {
			return nil, requestError(-32600, fmt.Sprintf("fs/open path %s traverses symlink %s", params.Path, linkPath))
		}
	}
	openFile := openRegularFileForRead
	if mode == fsOpenModeReplace {
		openFile = openRegularFileForWrite
	}
	file, err := openFile(path)
	if err != nil {
		return nil, err
	}
	if err := registration.install(file); err != nil {
		_ = file.Close()
		return nil, err
	}
	installed = true
	return &FSOpenResponse{HandleID: params.HandleID}, nil
}

// fileOpenRegistration mirrors Rust #66615's FileOpenRegistration: the handle
// table owns the reserved ID and slot until the open installs its file or
// aborts. A close in between frees the ID immediately, while the opener keeps
// the slot until its I/O finishes.
type fileOpenRegistration struct {
	server   *Server
	handleID string
	entry    *fileHandleEntry
}

// reserveFileHandleOpen claims handleID and one file slot for a pending open.
func (s *Server) reserveFileHandleOpen(handleID string) (*fileOpenRegistration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.handles[handleID]; exists {
		return nil, requestError(-32600, fmt.Sprintf("file handle `%s` already exists", handleID))
	}
	if !s.reserveFileSlot() {
		return nil, requestError(-32600, fmt.Sprintf("at most %d file handles may be open per connection", maxOpenFiles))
	}
	entry := &fileHandleEntry{opening: true}
	s.handles[handleID] = entry
	return &fileOpenRegistration{server: s, handleID: handleID, entry: entry}, nil
}

// install publishes the opened file for the reserved ID. A close that retired
// the reservation first makes this fail, so an open that started before the
// close cannot install a handle afterwards.
func (r *fileOpenRegistration) install(file *os.File) error {
	server := r.server
	server.mu.Lock()
	current := server.handles[r.handleID] == r.entry && r.entry.opening
	if current {
		r.entry.file = file
		r.entry.opening = false
	}
	server.mu.Unlock()
	if current {
		return nil
	}
	// The reservation was closed while the file was opening, so the opener owns
	// the slot and returns it here.
	server.releaseFileSlot()
	return requestError(-32600, fmt.Sprintf("file handle `%s` was closed while opening", r.handleID))
}

// abort returns the reservation after a failed open.
func (r *fileOpenRegistration) abort() {
	server := r.server
	server.mu.Lock()
	if server.handles[r.handleID] == r.entry && r.entry.opening {
		delete(server.handles, r.handleID)
	}
	server.mu.Unlock()
	server.releaseFileSlot()
}

// reserveFileSlot reserves one of the bounded per-connection file slots.
func (s *Server) reserveFileSlot() bool {
	select {
	case s.fileSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

// releaseFileSlot returns a slot; it never blocks and cannot underflow.
func (s *Server) releaseFileSlot() {
	select {
	case <-s.fileSlots:
	default:
	}
}

// acquireFileHandle pins a handle for one read or write. A concurrent close
// retires the entry but leaves the descriptor open until every pin is
// released, matching Rust #50162's Arc<File> lifetime.
func (s *Server) acquireFileHandle(handleID string) (*fileHandleEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.handles[handleID]
	if entry == nil || entry.file == nil {
		return nil, requestError(-32004, fmt.Sprintf("unknown file handle `%s`", handleID))
	}
	entry.refs++
	return entry, nil
}

// releaseFileHandle drops one pin and closes the descriptor once a retired
// handle has no operation left using it.
func (s *Server) releaseFileHandle(entry *fileHandleEntry) {
	var closeFile *os.File
	s.mu.Lock()
	entry.refs--
	if entry.retired && entry.refs == 0 {
		closeFile = entry.file
	}
	s.mu.Unlock()
	if closeFile != nil {
		_ = closeFile.Close()
	}
}

// retireFileHandleLocked removes one entry and reports the descriptor to close
// when no operation still holds it. The caller must hold s.mu.
func (s *Server) retireFileHandleLocked(handleID string, entry *fileHandleEntry) *os.File {
	delete(s.handles, handleID)
	entry.retired = true
	if entry.refs == 0 {
		return entry.file
	}
	return nil
}

// retireFileHandle removes a handle and frees its capacity immediately.
func (s *Server) retireFileHandle(handleID string) bool {
	var closeFile *os.File
	s.mu.Lock()
	entry := s.handles[handleID]
	if entry != nil {
		closeFile = s.retireFileHandleLocked(handleID, entry)
	}
	s.mu.Unlock()
	if entry == nil {
		return false
	}
	// A reservation whose file is still opening keeps its slot with the opener,
	// which returns it once its I/O finishes (Rust #66615).
	if !entry.opening {
		s.releaseFileSlot()
	}
	if closeFile != nil {
		_ = closeFile.Close()
	}
	return true
}

// retireFileHandleIfCurrent retires entry only while it is still the handle's
// current entry, so a stale read error cannot close a newer handle.
func (s *Server) retireFileHandleIfCurrent(handleID string, entry *fileHandleEntry) bool {
	var closeFile *os.File
	s.mu.Lock()
	removed := entry != nil && s.handles[handleID] == entry
	if removed {
		closeFile = s.retireFileHandleLocked(handleID, entry)
	}
	s.mu.Unlock()
	if !removed {
		return false
	}
	if !entry.opening {
		s.releaseFileSlot()
	}
	if closeFile != nil {
		_ = closeFile.Close()
	}
	return true
}

func (s *Server) readBlock(params *FSReadBlockParams) (*FSReadBlockResponse, error) {
	if params == nil {
		return nil, errors.New("fs/readBlock params are required")
	}
	if err := validateFileHandleID(params.HandleID); err != nil {
		return nil, err
	}
	if params.Len < 1 || params.Len > fileReadChunkSize {
		return nil, requestError(-32600, fmt.Sprintf("file read block length must be between 1 and %d", fileReadChunkSize))
	}
	if params.Offset > uint64(^uint64(0)>>1) {
		return nil, requestError(-32600, "file read offset overflowed")
	}
	entry, err := s.acquireFileHandle(params.HandleID)
	if err != nil {
		return nil, err
	}
	defer s.releaseFileHandle(entry)
	file := entry.file
	buffer := make([]byte, params.Len)
	bytesRead := 0
	for bytesRead < params.Len {
		readOffset := params.Offset + uint64(bytesRead)
		if readOffset > uint64(^uint64(0)>>1) {
			s.closeHandleAfterReadError(params.HandleID, entry)
			return nil, requestError(-32600, "file read offset overflowed")
		}
		n, err := file.ReadAt(buffer[bytesRead:], int64(readOffset))
		bytesRead += n
		if errors.Is(err, io.EOF) || n == 0 {
			break
		}
		if err != nil {
			s.closeHandleAfterReadError(params.HandleID, entry)
			return nil, err
		}
	}
	return &FSReadBlockResponse{
		Chunk: base64.StdEncoding.EncodeToString(buffer[:bytesRead]),
		EOF:   bytesRead < params.Len,
	}, nil
}

// writeBlock implements `fs/writeBlock` (Rust #50177): a positional write of a
// nonempty block of at most `fileWriteChunkSize` decoded bytes. Ranges beyond
// the signed 64-bit file offset limit are rejected so Windows cannot interpret
// a negative offset as a sentinel.
func (s *Server) writeBlock(params *FSWriteBlockParams) (*FSWriteBlockResponse, error) {
	if params == nil {
		return nil, errors.New("fs/writeBlock params are required")
	}
	if err := validateFileHandleID(params.HandleID); err != nil {
		return nil, err
	}
	chunk, err := base64.StdEncoding.DecodeString(params.Chunk)
	if err != nil {
		return nil, requestError(-32600, "fs/writeBlock requires valid base64 chunk")
	}
	if len(chunk) < 1 || len(chunk) > fileWriteChunkSize {
		return nil, requestError(-32600, fmt.Sprintf("file write block length must be between 1 and %d", fileWriteChunkSize))
	}
	end := params.Offset + uint64(len(chunk))
	if end < params.Offset || end > uint64(math.MaxInt64) {
		return nil, requestError(-32600, "file write range exceeds the signed 64-bit file offset limit")
	}
	entry, err := s.acquireFileHandle(params.HandleID)
	if err != nil {
		return nil, err
	}
	defer s.releaseFileHandle(entry)
	file := entry.file
	position := 0
	for position < len(chunk) {
		written, writeErr := file.WriteAt(chunk[position:], int64(params.Offset)+int64(position))
		if written > 0 {
			position += written
		}
		if writeErr != nil {
			return nil, writeErr
		}
		if written == 0 {
			return nil, errors.New("failed to write file block")
		}
	}
	return &FSWriteBlockResponse{}, nil
}

func (s *Server) closeFile(params *FSCloseParams) (*FSCloseResponse, error) {
	if params == nil {
		return nil, errors.New("fs/close params are required")
	}
	if err := validateFileHandleID(params.HandleID); err != nil {
		return nil, err
	}
	s.retireFileHandle(params.HandleID)
	return &FSCloseResponse{}, nil
}

func (s *Server) closeHandleAfterReadError(handleID string, entry *fileHandleEntry) {
	s.retireFileHandleIfCurrent(handleID, entry)
}

func validateFileHandleID(handleID string) error {
	if len(handleID) > maxFileHandleIDBytes {
		return requestError(-32600, fmt.Sprintf("file handle ID must not exceed %d bytes", maxFileHandleIDBytes))
	}
	return nil
}

func writeFile(ctx context.Context, params *FSWriteFileParams) (*FSWriteFileResponse, error) {
	var sandboxed FSWriteFileResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSWriteFile, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	followSymlinks := true
	if params != nil && params.FollowSymlinks != nil {
		followSymlinks = *params.FollowSymlinks
	}
	if !followSymlinks {
		if linkPath, err := noFollowSymlinkComponent(path); err != nil {
			return nil, err
		} else if linkPath != "" {
			return nil, requestError(-32600, fmt.Sprintf("fs/writeFile path %s traverses symlink %s", params.Path, linkPath))
		}
	}
	data, err := base64.StdEncoding.DecodeString(params.DataBase64)
	if err != nil {
		return nil, fmt.Errorf("fs/writeFile requires valid base64 dataBase64: %w", err)
	}
	// Rust #66664: both write modes use a nonblocking regular-file open and
	// truncate only after validating it, so a FIFO destination cannot wait for a
	// reader and a rejected replacement cannot destroy the existing file.
	if err := writeRegularFileContents(path, data, followSymlinks); err != nil {
		return nil, err
	}
	return &FSWriteFileResponse{}, nil
}

func createDirectory(ctx context.Context, params *FSCreateDirectoryParams) (*FSCreateDirectoryResponse, error) {
	var sandboxed FSCreateDirectoryResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSCreateDirectory, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	recursive := true
	if params.Recursive != nil {
		recursive = *params.Recursive
	}
	if recursive {
		err = os.MkdirAll(path, 0o777)
	} else {
		err = os.Mkdir(path, 0o777)
	}
	if err != nil {
		return nil, err
	}
	return &FSCreateDirectoryResponse{}, nil
}

func getMetadata(ctx context.Context, params *FSGetMetadataParams) (*FSGetMetadataResponse, error) {
	return getMetadataFollow(ctx, params, true)
}

// getMetadataFollow resolves one path's metadata with Rust's
// GetMetadataOptions.follow_symlinks: when false the link itself is reported
// (Rust #63266 local_file_system::get_metadata).
func getMetadataFollow(ctx context.Context, params *FSGetMetadataParams, followSymlinks bool) (*FSGetMetadataResponse, error) {
	var sandboxed FSGetMetadataResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSGetMetadata, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	linkInfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !followSymlinks {
		return &FSGetMetadataResponse{
			IsDirectory:  linkInfo.IsDir(),
			IsFile:       linkInfo.Mode().IsRegular(),
			IsSymlink:    linkInfo.Mode()&os.ModeSymlink != 0,
			Size:         linkInfo.Size(),
			CreatedAtMS:  createdAtMillisForPath(linkInfo, path),
			ModifiedAtMS: linkInfo.ModTime().UnixMilli(),
		}, nil
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		info = linkInfo
	}
	return &FSGetMetadataResponse{
		IsDirectory:  info.IsDir(),
		IsFile:       info.Mode().IsRegular(),
		IsSymlink:    linkInfo.Mode()&os.ModeSymlink != 0,
		Size:         info.Size(),
		CreatedAtMS:  createdAtMillisForPath(info, path),
		ModifiedAtMS: info.ModTime().UnixMilli(),
	}, nil
}

func canonicalize(ctx context.Context, params *FSCanonicalizeParams) (*FSCanonicalizeResponse, error) {
	var sandboxed FSCanonicalizeResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSCanonicalize, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	uri, err := utils.FromHostNativePath(resolved)
	if err != nil {
		return nil, err
	}
	return &FSCanonicalizeResponse{Path: uri.String()}, nil
}

func readDirectory(ctx context.Context, params *FSReadDirectoryParams) (*FSReadDirectoryResponse, error) {
	var sandboxed FSReadDirectoryResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSReadDirectory, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	out := make([]FSReadDirectoryEntry, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		out = append(out, FSReadDirectoryEntry{
			FileName:    entry.Name(),
			IsDirectory: info.IsDir(),
			IsFile:      info.Mode().IsRegular(),
		})
	}
	return &FSReadDirectoryResponse{Entries: out}, nil
}

func removePath(ctx context.Context, params *FSRemoveParams) (*FSRemoveResponse, error) {
	var sandboxed FSRemoveResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSRemove, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	recursive := true
	if params.Recursive != nil {
		recursive = *params.Recursive
	}
	force := true
	if params.Force != nil {
		force = *params.Force
	}
	if recursive {
		err = os.RemoveAll(path)
	} else {
		err = os.Remove(path)
	}
	if err != nil && !(force && os.IsNotExist(err)) {
		return nil, err
	}
	return &FSRemoveResponse{}, nil
}

func copyPath(ctx context.Context, params *FSCopyParams) (*FSCopyResponse, error) {
	var sandboxed FSCopyResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSCopy, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	source, err := resolvePath(params.SourcePath)
	if err != nil {
		return nil, err
	}
	destination, err := resolvePath(params.DestinationPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(source)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		if !params.Recursive {
			return nil, errors.New("fs/copy requires recursive: true when sourcePath is a directory")
		}
		descendant, err := destinationIsSameOrDescendant(source, destination)
		if err != nil {
			return nil, err
		}
		if descendant {
			return nil, errors.New("fs/copy cannot copy a directory to itself or one of its descendants")
		}
		if err := copyDirectory(source, destination); err != nil {
			return nil, err
		}
		return &FSCopyResponse{}, nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if err := copySymlink(source, destination); err != nil {
			return nil, err
		}
		return &FSCopyResponse{}, nil
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("fs/copy only supports regular files, directories, and symlinks")
	}
	if err := copyFile(source, destination, info.Mode()); err != nil {
		return nil, err
	}
	return &FSCopyResponse{}, nil
}

func walkPath(ctx context.Context, params *FSWalkParams) (*FSWalkResponse, error) {
	var sandboxed FSWalkResponse
	if ran, err := runSandboxedFSOperation(ctx, params.Sandbox, MethodFSWalk, params, &sandboxed); ran {
		if err != nil {
			return nil, err
		}
		return &sandboxed, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, err
	}
	options := params.Options
	if options.MaxDirectories <= 0 || options.MaxEntries <= 0 {
		return nil, errors.New("filesystem walk limits must be greater than zero")
	}
	if options.MaxDepth > maxWalkDepth || options.MaxDirectories > maxWalkDirectories || options.MaxEntries > maxWalkEntries {
		return nil, fmt.Errorf("filesystem walk limits exceed maximums: depth=%d, directories=%d, entries=%d", maxWalkDepth, maxWalkDirectories, maxWalkEntries)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	linkInfo, linkErr := os.Lstat(path)
	if linkErr != nil {
		return nil, linkErr
	}
	if !info.IsDir() || (linkInfo.Mode()&os.ModeSymlink != 0 && !options.FollowDirectorySymlinks) {
		return &FSWalkResponse{Entries: []FSWalkEntry{}, Errors: []FSWalkError{}}, nil
	}
	walker := &walkState{
		options: options,
		seen:    map[string]bool{},
	}
	identity := path
	if options.FollowDirectorySymlinks {
		identity, err = filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
	}
	walker.seen[filepath.Clean(identity)] = true
	walker.directoryCount = 1
	walker.walk(path)
	entries := walker.entries
	if entries == nil {
		entries = []FSWalkEntry{}
	}
	errors := walker.errors
	if errors == nil {
		errors = []FSWalkError{}
	}
	return &FSWalkResponse{
		Entries:   entries,
		Errors:    errors,
		Truncated: walker.truncated,
	}, nil
}

func doHTTPRequest(ctx context.Context, params *HTTPRequestParams, configuredClient ...*http.Client) (*HTTPRequestResponse, error) {
	if params == nil {
		return nil, errors.New("http/request params are required")
	}
	method := params.Method
	if method == "" || !validHTTPHeaderName(method) {
		return nil, requestError(-32602, fmt.Sprintf("http/request method is invalid: %q is not a valid HTTP method", method))
	}
	if params.RedirectPolicy != "" && params.RedirectPolicy != "follow" && params.RedirectPolicy != "stop" {
		return nil, requestError(-32602, fmt.Sprintf("invalid http/request redirectPolicy %q", params.RedirectPolicy))
	}
	var releaseBodyStream func()
	if params.StreamResponse {
		var err error
		releaseBodyStream, err = reserveHTTPBodyStream(ctx, params.RequestID)
		if err != nil {
			return nil, err
		}
	}
	parsedURL, err := url.Parse(params.URL)
	if err != nil {
		return nil, requestError(-32602, "http/request url is invalid: "+err.Error())
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return nil, requestError(-32602, fmt.Sprintf("http/request only supports http and https URLs, got %s", parsedURL.Scheme))
	}
	if parsedURL.Host == "" {
		return nil, requestError(-32602, "http/request url is invalid: missing host")
	}
	releaseOnError := true
	defer func() {
		if releaseOnError && releaseBodyStream != nil {
			releaseBodyStream()
		}
	}()
	var body io.Reader
	if params.BodyBase64 != nil {
		data, err := base64.StdEncoding.DecodeString(*params.BodyBase64)
		if err != nil {
			return nil, requestError(-32602, "invalid params: invalid bodyBase64: "+err.Error())
		}
		body = bytes.NewReader(data)
	}
	requestCtx := ctx
	var cancel context.CancelFunc
	cancelOnReturn := false
	if params.TimeoutMS != nil {
		requestCtx, cancel = context.WithTimeout(ctx, time.Duration(*params.TimeoutMS)*time.Millisecond)
		cancelOnReturn = true
	}
	defer func() {
		if cancelOnReturn && cancel != nil {
			cancel()
		}
	}()
	req, err := http.NewRequestWithContext(requestCtx, method, params.URL, body)
	if err != nil {
		return nil, requestError(-32602, "http/request method or url is invalid: "+err.Error())
	}
	for _, header := range params.Headers {
		if !validHTTPHeaderName(header.Name) {
			return nil, requestError(-32602, "http/request header name is invalid")
		}
		value := header.Value
		if header.ValueEnvVar != nil {
			envVar := *header.ValueEnvVar
			if isProtectedHTTPHeaderEnvVar(envVar) {
				return nil, requestError(-32602, fmt.Sprintf(
					"http/request header %s cannot use executor environment variable %s",
					header.Name,
					envVar,
				))
			}
			envValue, ok := os.LookupEnv(envVar)
			if !ok {
				return nil, requestError(-32602, fmt.Sprintf(
					"http/request header %s requires executor environment variable %s",
					header.Name,
					envVar,
				))
			}
			if envValue == "" {
				return nil, requestError(-32602, fmt.Sprintf(
					"http/request header %s requires a non-empty executor environment variable %s",
					header.Name,
					envVar,
				))
			}
			value += envValue
		}
		if !validHTTPHeaderValue(value) {
			return nil, requestError(-32602, fmt.Sprintf("http/request header value is invalid for %s", header.Name))
		}
		req.Header.Add(header.Name, value)
	}
	var baseClient *http.Client
	if len(configuredClient) > 0 {
		baseClient = configuredClient[0]
	}
	client, err := newExecServerHTTPClient(baseClient)
	if err != nil {
		return nil, err
	}
	if params.RedirectPolicy == "stop" {
		client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		logHTTPSendFailure(requestCtx, method, err)
		return nil, requestError(-32603, "http/request failed: "+err.Error())
	}
	headers := make([]HTTPHeader, 0, len(resp.Header))
	for name, values := range resp.Header {
		for _, value := range values {
			headers = append(headers, HTTPHeader{Name: name, Value: value})
		}
	}
	sort.Slice(headers, func(i, j int) bool {
		leftName := strings.ToLower(headers[i].Name)
		rightName := strings.ToLower(headers[j].Name)
		if leftName != rightName {
			return leftName < rightName
		}
		if headers[i].Name != headers[j].Name {
			return headers[i].Name < headers[j].Name
		}
		return headers[i].Value < headers[j].Value
	})
	response := &HTTPRequestResponse{
		Status:     resp.StatusCode,
		Headers:    headers,
		BodyBase64: "",
	}
	if params.StreamResponse {
		notify := processNotifierFromContext(ctx)
		if notify == nil || !registerAfterResponseAction(ctx, func() {
			go streamHTTPResponseBody(params.RequestID, resp.Body, notify, releaseBodyStream, cancel)
		}) {
			_ = resp.Body.Close()
			return nil, requestError(-32603, "http/request streaming requires a notification transport")
		}
		releaseOnError = false
		cancelOnReturn = false
		return response, nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, requestError(-32603, "failed to read http/request response body: "+err.Error())
	}
	response.BodyBase64 = base64.StdEncoding.EncodeToString(data)
	return response, nil
}

// logHTTPSendFailure mirrors Rust's route-aware client `log_send_error`
// (exec-server/src/client/route_aware_http_client.rs): the RPC result collapses
// every send failure into one message, so the timeout and connect classification
// is only observable in the diagnostic log.
func logHTTPSendFailure(ctx context.Context, method string, err error) {
	slog.Warn("http/request send failed",
		"http_method", method,
		"error_is_timeout", httpSendErrorIsTimeout(ctx, err),
		"error_is_connect", httpSendErrorIsConnect(err),
		"error", httpSendErrorText(err),
	)
}

// httpSendErrorIsTimeout reports whether the deadline elapsed or the transport
// reported the failure itself as a timeout (reqwest's is_timeout).
func httpSendErrorIsTimeout(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// httpSendErrorIsConnect reports whether the request failed while connecting,
// which is where DNS resolution and dial errors surface (reqwest's is_connect).
func httpSendErrorIsConnect(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// httpSendErrorText renders the send failure without the request URL, matching
// Rust's `without_url()` so the diagnostic never carries the full endpoint.
func httpSendErrorText(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err.Error()
	}
	return err.Error()
}
func streamHTTPResponseBody(requestID string, body io.ReadCloser, notify processNotifier, release func(), cancel context.CancelFunc) {
	if cancel != nil {
		defer cancel()
	}
	if release != nil {
		defer release()
	}
	defer body.Close()
	buffer := make([]byte, 32*1024)
	seq := uint64(1)
	for {
		n, err := body.Read(buffer)
		if n > 0 {
			notify(MethodHTTPRequestBodyDelta, HTTPRequestBodyDeltaNotification{
				RequestID:   requestID,
				Seq:         seq,
				DeltaBase64: base64.StdEncoding.EncodeToString(buffer[:n]),
			})
			seq++
		}
		if err != nil {
			var streamErr *string
			if !errors.Is(err, io.EOF) {
				message := err.Error()
				streamErr = &message
			}
			notify(MethodHTTPRequestBodyDelta, HTTPRequestBodyDeltaNotification{
				RequestID:   requestID,
				Seq:         seq,
				DeltaBase64: "",
				Done:        true,
				Error:       streamErr,
			})
			return
		}
	}
}

var protectedHTTPHeaderEnvVars = map[string]struct{}{
	envutil.CodexExecServerNoiseAuthTokenEnvVar: {},
	"OPENAI_FEDERATION_RULE_ID":                 {},
	"OPENAI_IDENTITY_TOKEN_FILE":                {},
	"OPENAI_WORKLOAD_IDENTITY_CONTEXT":          {},
	"OPENAI_API_KEY":                            {},
	"CODEX_API_KEY":                             {},
	"CODEX_ACCESS_TOKEN":                        {},
	"CODEX_CONNECTORS_TOKEN":                    {},
	"AWS_ACCESS_KEY_ID":                         {},
	"AWS_SECRET_ACCESS_KEY":                     {},
	"AWS_SESSION_TOKEN":                         {},
	"AZURE_CLIENT_SECRET":                       {},
	"AZURE_FEDERATED_TOKEN_FILE":                {},
	"GOOGLE_APPLICATION_CREDENTIALS":            {},
}

func isProtectedHTTPHeaderEnvVar(name string) bool {
	_, ok := protectedHTTPHeaderEnvVars[strings.ToUpper(name)]
	return ok
}

func validHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func validHTTPHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '\t' {
			continue
		}
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func (p *processState) capture(stream string, reader io.Reader) {
	buffer := make([]byte, 32*1024)
	for {
		n, err := reader.Read(buffer)
		if n > 0 {
			data := append([]byte(nil), buffer[:n]...)
			p.notifyMu.Lock()
			p.mu.Lock()
			chunk := p.appendLocked(stream, data)
			notify := p.notify
			p.mu.Unlock()
			if notify != nil {
				notify(MethodProcessOutput, ProcessOutputNotification{ProcessID: p.id, Seq: chunk.Seq, Stream: chunk.Stream, Chunk: base64.StdEncoding.EncodeToString(chunk.Chunk)})
			}
			p.notifyMu.Unlock()
		}
		if err != nil {
			p.finishStream()
			return
		}
	}
}

func (p *processState) finish(waitErr error) {
	p.finishWithCode(waitErr, nil)
}

func (p *processState) finishWithCode(waitErr error, explicitCode *int) {
	p.notifyMu.Lock()
	p.mu.Lock()
	alreadyExited := p.exited
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		p.failure = waitErr.Error()
	}
	if explicitCode != nil {
		code := *explicitCode
		p.exitCode = &code
	} else if p.cmd != nil && p.cmd.ProcessState != nil {
		code := p.cmd.ProcessState.ExitCode()
		p.exitCode = &code
	}
	if p.exitCode != nil && *p.exitCode != 0 {
		p.sandboxDenied = sandbox.IsLikelySandboxDenied(p.sandboxType, p.sandboxExecOutputLocked(*p.exitCode))
	}
	p.exited = true
	telemetry := p.telemetry
	sandboxType := p.sandboxType
	sandboxDenied := p.sandboxDenied
	terminationRequested := p.terminationRequested
	exitCodeValue := -1
	if p.exitCode != nil {
		exitCodeValue = *p.exitCode
	}
	var exited *ProcessExitedNotification
	if !p.exitSequenced {
		seq := p.nextSeq
		p.nextSeq++
		p.exitSequenced = true
		code := -1
		if p.exitCode != nil {
			code = *p.exitCode
		}
		denied := p.sandboxDenied
		exited = &ProcessExitedNotification{ProcessID: p.id, Seq: seq, ExitCode: code, SandboxDenied: &denied}
	}
	var closed *ProcessClosedNotification
	if p.openStreams == 0 {
		p.closed = true
		if !p.closedSequenced {
			seq := p.nextSeq
			p.nextSeq++
			p.closedSequenced = true
			closed = &ProcessClosedNotification{ProcessID: p.id, Seq: seq}
		}
	}
	p.cond.Broadcast()
	notify := p.notify
	p.mu.Unlock()
	if notify != nil {
		if exited != nil {
			notify(MethodProcessExited, *exited)
		}
		if closed != nil {
			notify(MethodProcessClosed, *closed)
		}
	}
	p.notifyMu.Unlock()
	if !alreadyExited {
		if sandboxDenied {
			telemetry.sandboxDenied(sandboxType)
		}
		telemetry.exit(sandboxType, exitCodeValue, terminationRequested)
	}
	if closed != nil {
		p.closeNetworkResources()
		p.scheduleRetention()
	}
}

func (p *processState) finishStream() {
	p.notifyMu.Lock()
	p.mu.Lock()
	if p.openStreams > 0 {
		p.openStreams--
	}
	var closed *ProcessClosedNotification
	if p.exited && p.openStreams == 0 {
		p.closed = true
		if !p.closedSequenced {
			seq := p.nextSeq
			p.nextSeq++
			p.closedSequenced = true
			closed = &ProcessClosedNotification{ProcessID: p.id, Seq: seq}
		}
	}
	p.cond.Broadcast()
	notify := p.notify
	p.mu.Unlock()
	if notify != nil && closed != nil {
		notify(MethodProcessClosed, *closed)
	}
	p.notifyMu.Unlock()
	if closed != nil {
		p.closeNetworkResources()
		p.scheduleRetention()
	}
}

// openStreamCount reports how many output streams the process still owns.
func (p *processState) openStreamCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.openStreams
}

func (p *processState) appendLocked(stream string, data []byte) outputChunk {
	seq := p.nextSeq
	p.nextSeq++
	chunk := outputChunk{
		Seq:    seq,
		Stream: stream,
		Chunk:  data,
	}
	p.chunks = append(p.chunks, chunk)
	p.retainedBytes += len(data)
	for p.retainedBytes > retainedOutputBytesPerProcess && len(p.chunks) > 0 {
		p.retainedBytes -= len(p.chunks[0].Chunk)
		p.chunks = p.chunks[1:]
	}
	p.cond.Broadcast()
	return chunk
}

func (p *processState) sandboxExecOutputLocked(exitCode int) sandbox.SandboxExecOutput {
	var stdout strings.Builder
	var stderr strings.Builder
	var aggregated strings.Builder
	for _, chunk := range p.chunks {
		aggregated.Write(chunk.Chunk)
		switch chunk.Stream {
		case "stderr":
			stderr.Write(chunk.Chunk)
		case "stdout":
			stdout.Write(chunk.Chunk)
		}
	}
	return sandbox.SandboxExecOutput{
		ExitCode:         exitCode,
		Stdout:           stdout.String(),
		Stderr:           stderr.String(),
		AggregatedOutput: aggregated.String(),
	}
}

func (p *processState) read(after uint64, maxBytes *int, waitMS *uint64, detached <-chan struct{}) (*ReadResponse, bool) {
	deadline := time.Time{}
	if waitMS != nil && *waitMS > 0 {
		deadline = time.Now().Add(time.Duration(*waitMS) * time.Millisecond)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if channelClosed(detached) {
			return nil, false
		}
		response := p.readLocked(after, maxBytes)
		hasTerminalEvent := response.Exited && after < response.NextSeq-1
		if len(response.Chunks) > 0 || response.Closed || response.Failure != nil || hasTerminalEvent || waitMS == nil || *waitMS == 0 || !time.Now().Before(deadline) {
			return response, true
		}
		remaining := time.Until(deadline)
		timer := time.AfterFunc(remaining, func() {
			p.mu.Lock()
			p.cond.Broadcast()
			p.mu.Unlock()
		})
		waitDone := make(chan struct{})
		if detached != nil {
			go func() {
				select {
				case <-detached:
					p.mu.Lock()
					p.cond.Broadcast()
					p.mu.Unlock()
				case <-waitDone:
				}
			}()
		}
		p.cond.Wait()
		close(waitDone)
		timer.Stop()
	}
}

func channelClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (p *processState) readLocked(after uint64, maxBytes *int) *ReadResponse {
	chunks := []outputChunk{}
	totalBytes := 0
	for _, chunk := range p.chunks {
		if chunk.Seq <= after {
			continue
		}
		if maxBytes != nil {
			if len(chunks) > 0 && totalBytes+len(chunk.Chunk) > *maxBytes {
				break
			}
		}
		chunks = append(chunks, chunk)
		totalBytes += len(chunk.Chunk)
		if maxBytes != nil && totalBytes >= *maxBytes {
			break
		}
	}
	nextSeq := p.nextSeq
	if maxBytes != nil && len(chunks) > 0 {
		nextSeq = chunks[len(chunks)-1].Seq + 1
	}
	var failure *string
	if p.failure != "" {
		value := p.failure
		failure = &value
	}
	return &ReadResponse{
		Chunks:        chunks,
		NextSeq:       nextSeq,
		Exited:        p.exited,
		ExitCode:      p.exitCode,
		Closed:        p.closed,
		Failure:       failure,
		SandboxDenied: p.sandboxDenied,
	}
}

func (p *processState) write(params *WriteParams) (*WriteResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if params.WriteID == "" {
		return nil, errors.New("writeId must not be empty")
	}
	if p.starting {
		return &WriteResponse{Status: "starting"}, nil
	}
	if p.exited {
		return &WriteResponse{Status: "stdinClosed"}, nil
	}
	if !p.pipeStdin || p.stdin == nil {
		return &WriteResponse{Status: "stdinClosed"}, nil
	}
	if p.seenWriteIDs[params.WriteID] {
		return &WriteResponse{Status: "accepted"}, nil
	}
	data, err := base64.StdEncoding.DecodeString(params.Chunk)
	if err != nil {
		return nil, err
	}
	if _, err := p.stdin.Write(data); err != nil {
		return &WriteResponse{Status: "stdinClosed"}, nil
	}
	p.seenWriteIDs[params.WriteID] = true
	p.seenWriteOrder = append(p.seenWriteOrder, params.WriteID)
	for len(p.seenWriteOrder) > retainedWriteIDsPerProcess {
		evicted := p.seenWriteOrder[0]
		p.seenWriteOrder = p.seenWriteOrder[1:]
		delete(p.seenWriteIDs, evicted)
	}
	return &WriteResponse{Status: "accepted"}, nil
}

func (p *processState) scheduleRetention() {
	if p == nil || p.onClosed == nil {
		return
	}
	p.retentionOnce.Do(func() { go p.onClosed() })
}

func (p *processState) terminate() *TerminateResponse {
	if p != nil && p.policyCancel != nil {
		p.policyCancel()
	}
	p.mu.Lock()
	cmd := p.cmd
	terminateFn := p.terminateFn
	running := !p.exited && (terminateFn != nil || (cmd != nil && cmd.Process != nil))
	if running {
		p.terminationRequested = true
	}
	p.mu.Unlock()
	if running {
		if terminateFn != nil {
			_ = terminateFn()
		} else {
			_ = processgroup.TerminateProcessTree(cmd.Process)
		}
	}
	return &TerminateResponse{Running: running}
}

func (p *processState) closeNetworkResources() {
	if p == nil {
		return
	}
	p.networkCloseOnce.Do(func() {
		if p.policyCancel != nil {
			p.policyCancel()
		}
		if p.networkProxy != nil {
			_ = p.networkProxy.Close()
		}
	})
}

func (p *processState) signal(params *SignalParams) (*SignalResponse, error) {
	p.mu.Lock()
	cmd := p.cmd
	signalFn := p.signalFn
	terminateFn := p.terminateFn
	tty := p.tty
	running := !p.exited && (signalFn != nil || terminateFn != nil || (cmd != nil && cmd.Process != nil))
	p.mu.Unlock()
	if !running {
		return &SignalResponse{}, nil
	}
	if params != nil && params.Signal != "" && !strings.EqualFold(params.Signal, "interrupt") {
		return nil, fmt.Errorf("unsupported process signal %s", params.Signal)
	}
	if runtime.GOOS == "windows" && !tty {
		if terminateFn != nil {
			if err := terminateFn(); err != nil {
				return nil, fmt.Errorf("failed to terminate process on interrupt: %w", err)
			}
			return &SignalResponse{}, nil
		}
		if cmd != nil && cmd.Process != nil {
			if err := cmd.Process.Kill(); err != nil {
				return nil, fmt.Errorf("failed to terminate process on interrupt: %w", err)
			}
		}
		return &SignalResponse{}, nil
	}
	if signalFn != nil {
		if err := signalFn(); err != nil {
			return nil, fmt.Errorf("failed to signal process: %w", err)
		}
		return &SignalResponse{}, nil
	}
	if err := processgroup.InterruptProcessTree(cmd.Process); err != nil {
		return nil, fmt.Errorf("failed to signal process: %w", err)
	}
	return &SignalResponse{}, nil
}

func decodeParams(data json.RawMessage, target any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}")
	}
	if err := json.Unmarshal(data, target); err != nil {
		return requestError(-32602, "invalid params: "+err.Error())
	}
	return nil
}

func errorResponse(id RequestID, code int, message string) response {
	return response{ID: id, Error: &rpcError{Code: code, Message: message}}
}

func errorResponseForRequest(id RequestID, err error) response {
	var failure *requestFailure
	if errors.As(err, &failure) {
		return response{ID: id, Error: &rpcError{Code: failure.code, Message: failure.message, Data: failure.data}}
	}
	return errorResponse(id, -32603, err.Error())
}

func requestError(code int, message string) error {
	return &requestFailure{code: code, message: message}
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func localEnvironmentInfo() *EnvironmentInfo {
	detected := shell.UltimateFallbackShell()
	cwd := ""
	var cwdPath string
	if current, err := os.Getwd(); err == nil {
		cwdPath = current
		if uri, err := utils.FromHostNativePath(current); err == nil {
			cwd = uri.String()
		} else {
			cwd = current
		}
	}
	userHomeDir := ""
	if home, err := os.UserHomeDir(); err == nil {
		userHomeDir = home
	}
	// Configured provider rules travel with the launch, so masking support
	// covers custom providers too (Rust #56049).
	credentialMasking := (runtime.GOOS == "linux" || runtime.GOOS == "darwin") && detected.ShellType == shell.ShellBash
	return &EnvironmentInfo{
		Shell:                ShellInfo{Name: detected.Name(), Path: detected.ShellPath},
		ExecutorVersion:      ExecServerExecutorVersion(),
		ProviderID:           ExecServerProviderID(),
		CWD:                  stringPtr(cwd),
		PlatformOS:           runtime.GOOS,
		PrependPathDirs:      localPrependPathDirs(),
		UserHomeDir:          userHomeDir,
		TemporaryDirectories: localTemporaryDirectories(cwdPath),
		Capabilities: EnvironmentCapabilities{
			NetworkProxyLaunch:        true,
			NetworkProxyReviewDomains: true,
			// Rust #61851: only Linux executors can capture managed sandbox TCP.
			NetworkProxyTransparentTCP:       runtime.GOOS == "linux",
			CredentialMasking:                credentialMasking,
			CredentialMaskingCustomProviders: credentialMasking,
			CapabilityDiscoverySandbox:       true,
			CapabilityDiscoveryV2:            true,
			// Rust #63266: the executor serves ordered metadata batches.
			FSMetadataBatch: true,
			FSWatchMissing:  runtime.GOOS == "linux",
			// Rust #40376: the local exec server advertises executor-managed
			// shell snapshots on Unix and keeps reporting them unsupported
			// elsewhere (EnvironmentInfo::local uses cfg!(unix)).
			ShellSnapshotV2: runtime.GOOS != "windows",
			// Rust 646f7c0a91: local executors advertise environmentConfig/read.
			// Go now implements the request (execserver/environment_config_read.go,
			// mirroring exec-server/src/server/registry.rs -> environment_config_read),
			// so the bit is honest again. Frozen by
			// TestEnvironmentConfigReadCapabilityMatchesDispatchLikeRust.
			EnvironmentConfigRead:  true,
			SandboxedFileStreaming: true,
			// Rust #50177: the executor supports replacement opens and
			// positional `fs/writeBlock`.
			FileWriteStreaming: true,
			// Rust #45524 reports native MXC availability on Windows. The bit
			// follows the launcher's own probe (sandbox.WindowsMXCAvailable),
			// which `sandbox/mxc` registers at init from the PSEC capability, so
			// the advertised capability and what launch() can do cannot diverge.
			WindowsMxc: sandbox.WindowsMXCAvailable(),
		},
	}
}

// LocalPrependPathDirs reports the directories this process's local executor
// advertises for PATH, in priority order (EnvironmentInfo.prependPathDirs,
// Rust #49360). A launch running against the local environment restores them
// inside a POSIX login shell (Rust #49467 `Environment::info()` for the local
// environment, `EnvironmentInfo::local()`).
func LocalPrependPathDirs() []string {
	return localEnvironmentInfo().PrependPathDirs
}

// installContextForEnvironmentInfo returns the install context the local
// executor reports its packaged directories from. It is a variable so tests
// can substitute a layout with a packaged `codex-path` directory.
var installContextForEnvironmentInfo = install.Current

// localPrependPathDirs mirrors Rust #49360: the directories the executor wants
// prepended to `PATH` when missing, populated from the install's packaged
// `codex-path` directory (`InstallContext.package_layout.path_dir`). An install
// without a package layout reports none, and the empty list is omitted on the
// wire so older servers round-trip unchanged.
func localPrependPathDirs() []string {
	return prependPathDirsFromInstallContext(installContextForEnvironmentInfo())
}

// prependPathDirsFromInstallContext maps an install context's packaged
// `codex-path` directory to the file-URI list carried by EnvironmentInfo.
func prependPathDirsFromInstallContext(ctx *install.InstallContext) []string {
	pathDir := strings.TrimSpace(ctx.PackagePathDir())
	if pathDir == "" {
		return nil
	}
	uri, err := utils.FromHostNativePath(pathDir)
	if err != nil {
		return nil
	}
	return []string{uri.String()}
}

// LocalTemporaryDirectories returns the executor-local directories used to
// resolve `:tmpdir` in filesystem sandbox policies. cwd is used to resolve
// relative TMPDIR values on Unix.
func LocalTemporaryDirectories(cwd string) []string {
	return localTemporaryDirectories(cwd)
}

// localTemporaryDirectories mirrors Rust 92fb33b758: executor-local default
// directories for resolving `:tmpdir`, populated from TMPDIR on Unix and
// TEMP/TMP on Windows, deduplicated as file URIs.
func localTemporaryDirectories(cwd string) []string {
	names := []string{"TMPDIR"}
	if runtime.GOOS == "windows" {
		names = []string{"TEMP", "TMP"}
	}
	seen := map[string]bool{}
	var out []string
	for _, name := range names {
		value := os.Getenv(name)
		if value == "" {
			continue
		}
		path := value
		if runtime.GOOS != "windows" && !filepath.IsAbs(path) {
			if cwd == "" {
				continue
			}
			path = filepath.Join(cwd, path)
		} else if runtime.GOOS == "windows" && !filepath.IsAbs(path) {
			continue
		}
		uri, err := utils.FromHostNativePath(path)
		if err != nil {
			continue
		}
		encoded := uri.String()
		if seen[encoded] {
			continue
		}
		seen[encoded] = true
		out = append(out, encoded)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func envPairs(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for key, value := range env {
		if strings.TrimSpace(key) == "" {
			continue
		}
		out = append(out, key+"="+value)
	}
	return out
}

func childEnv(params *ExecParams) map[string]string {
	if params == nil {
		return map[string]string{}
	}
	var env map[string]string
	if params.EnvPolicy == nil {
		env = copyEnv(params.Env)
	} else {
		env = populateEnv(params.EnvPolicy, os.Environ())
		for key, value := range params.Env {
			env[key] = value
		}
	}
	deleteEnvKey(env, CodexExecServerExitOnStdinCloseEnvVar)
	if runtime.GOOS == "windows" {
		if !hasEnvKey(env, "PATHEXT") {
			env["PATHEXT"] = ".COM;.EXE;.BAT;.CMD"
		}
	}
	// Rust c4513cb982: model-reachable child processes must not inherit Codex
	// launch context (OPENAI_FEDERATION_RULE_ID / OPENAI_IDENTITY_TOKEN_FILE).
	envutil.ScrubMap(env)
	applyExecMetadata(env, params.Metadata)
	return env
}

func deleteEnvKey(env map[string]string, key string) {
	for existing := range env {
		if strings.EqualFold(existing, key) {
			delete(env, existing)
		}
	}
}

// applyExecMetadata applies executor labels after the environment policy and
// command overlay so runtime-selected values always win. Metadata presence
// clears an omitted thread ID; without metadata the inherited thread context is
// preserved while any stale originating tool call ID is removed.
func applyExecMetadata(env map[string]string, metadata *ExecMetadata) {
	if metadata != nil {
		envutil.SetThreadIDEnv(env, metadata.ThreadID)
	}
	var toolCallID *string
	if metadata != nil {
		toolCallID = metadata.ToolCallID
	}
	envutil.SetToolCallIDEnv(env, toolCallID)
}

func populateEnv(policy *ExecEnvPolicy, environ []string) map[string]string {
	env := map[string]string{}
	inherit := "all"
	if policy != nil {
		inherit = policy.Inherit
	}
	switch inherit {
	case "none":
	case "core":
		for _, pair := range environ {
			key, value, ok := splitEnv(pair)
			if ok && isCoreEnv(key) {
				env[key] = value
			}
		}
	default:
		for _, pair := range environ {
			key, value, ok := splitEnv(pair)
			if ok {
				env[key] = value
			}
		}
	}
	if policy == nil {
		return env
	}
	if !policy.IgnoreDefaultExcludes {
		for key := range env {
			if wildcardMatchAny([]string{"*KEY*", "*SECRET*", "*TOKEN*"}, key) {
				delete(env, key)
			}
		}
	}
	if len(policy.Exclude) > 0 {
		for key := range env {
			if wildcardMatchAny(policy.Exclude, key) {
				delete(env, key)
			}
		}
	}
	for key, value := range policy.Set {
		env[key] = value
	}
	if len(policy.IncludeOnly) > 0 {
		for key := range env {
			if !wildcardMatchAny(policy.IncludeOnly, key) {
				delete(env, key)
			}
		}
	}
	return env
}

func copyEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for key, value := range env {
		out[key] = value
	}
	return out
}

func splitEnv(pair string) (string, string, bool) {
	index := strings.Index(pair, "=")
	if index <= 0 {
		return "", "", false
	}
	return pair[:index], pair[index+1:], true
}

func hasEnvKey(env map[string]string, key string) bool {
	for existing := range env {
		if strings.EqualFold(existing, key) {
			return true
		}
	}
	return false
}

func isCoreEnv(key string) bool {
	var core []string
	if runtime.GOOS == "windows" {
		core = []string{
			"PATH", "PATHEXT", "SHELL", "COMSPEC", "SYSTEMROOT", "WINDIR", "SYSTEMDRIVE",
			"USERNAME", "USERDOMAIN", "USERPROFILE", "HOMEDRIVE", "HOMEPATH",
			"PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432", "PROGRAMDATA",
			"LOCALAPPDATA", "APPDATA", "TEMP", "TMP", "TMPDIR", "POWERSHELL", "PWSH",
		}
	} else {
		core = []string{"PATH", "SHELL", "TMPDIR", "TEMP", "TMP", "HOME", "LANG", "LC_ALL", "LC_CTYPE", "LOGNAME", "USER"}
	}
	for _, allowed := range core {
		if strings.EqualFold(allowed, key) {
			return true
		}
	}
	return false
}

func wildcardMatchAny(patterns []string, key string) bool {
	for _, pattern := range patterns {
		if wildcardMatch(strings.ToLower(pattern), strings.ToLower(key)) {
			return true
		}
	}
	return false
}

func wildcardMatch(pattern string, value string) bool {
	if pattern == "" {
		return value == ""
	}
	ok, err := filepath.Match(pattern, value)
	if err == nil {
		return ok
	}
	return pattern == value
}

func resolvePath(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("path is required")
	}
	if len(raw) >= len("file:") && strings.EqualFold(raw[:len("file:")], "file:") {
		uri, err := utils.Parse(raw)
		if err != nil {
			return "", err
		}
		raw, err = uri.HostNativePath()
		if err != nil {
			return "", err
		}
	}
	if filepath.IsAbs(raw) {
		return raw, nil
	}
	return filepath.Abs(raw)
}

func validateWirePathURI(raw string) error {
	if raw == "" {
		return errors.New("path is required")
	}
	_, err := utils.Parse(raw)
	return err
}

func validateFSWirePath(field string, raw string, sandboxContext *FileSystemSandboxContext) error {
	if err := validateWirePathURI(raw); err != nil {
		return requestError(-32602, "invalid params: "+field+" must be an absolute file URI: "+err.Error())
	}
	if sandboxContext == nil {
		return nil
	}
	if sandboxContext.CWD != "" {
		if err := validateWirePathURI(sandboxContext.CWD); err != nil {
			return requestError(-32602, "invalid params: sandbox.cwd must be an absolute file URI: "+err.Error())
		}
	}
	for index, root := range sandboxContext.WorkspaceRoots {
		if err := validateWirePathURI(root); err != nil {
			return requestError(-32602, fmt.Sprintf("invalid params: sandbox.workspaceRoots[%d] must be an absolute file URI: %v", index, err))
		}
	}
	for index, dir := range sandboxContext.TemporaryDirectories {
		if err := validateWirePathURI(dir); err != nil {
			return requestError(-32602, fmt.Sprintf("invalid params: sandbox.temporaryDirectories[%d] must be an absolute file URI: %v", index, err))
		}
	}
	return nil
}

func normalizeExecCWDForWire(raw string) (string, error) {
	if raw == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		raw = cwd
	}
	if len(raw) >= len("file:") && strings.EqualFold(raw[:len("file:")], "file:") {
		uri, err := utils.Parse(raw)
		if err != nil {
			return "", err
		}
		return uri.String(), nil
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("cwd must be absolute: %s", raw)
	}
	uri, err := utils.FromHostNativePath(raw)
	if err != nil {
		return "", err
	}
	return uri.String(), nil
}

func normalizeFSPathForWire(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("path is required")
	}
	if len(raw) >= len("file:") && strings.EqualFold(raw[:len("file:")], "file:") {
		uri, err := utils.Parse(raw)
		if err != nil {
			return "", err
		}
		return uri.String(), nil
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("path must be absolute: %s", raw)
	}
	uri, err := utils.FromHostNativePath(raw)
	if err != nil {
		return "", err
	}
	return uri.String(), nil
}

func normalizeFSSandboxForWire(sandboxContext *FileSystemSandboxContext) (*FileSystemSandboxContext, error) {
	if sandboxContext == nil {
		return nil, nil
	}
	normalized := *sandboxContext
	normalized.Permissions = append(json.RawMessage(nil), sandboxContext.Permissions...)
	if normalized.CWD != "" {
		cwd, err := normalizeFSPathForWire(normalized.CWD)
		if err != nil {
			return nil, fmt.Errorf("sandbox cwd: %w", err)
		}
		normalized.CWD = cwd
	}
	normalized.WorkspaceRoots = make([]string, len(sandboxContext.WorkspaceRoots))
	for index, root := range sandboxContext.WorkspaceRoots {
		normalizedRoot, err := normalizeFSPathForWire(root)
		if err != nil {
			return nil, fmt.Errorf("sandbox workspace root %d: %w", index, err)
		}
		normalized.WorkspaceRoots[index] = normalizedRoot
	}
	normalized.TemporaryDirectories = make([]string, len(sandboxContext.TemporaryDirectories))
	for index, dir := range sandboxContext.TemporaryDirectories {
		normalizedDir, err := normalizeFSPathForWire(dir)
		if err != nil {
			return nil, fmt.Errorf("sandbox temporary directory %d: %w", index, err)
		}
		normalized.TemporaryDirectories[index] = normalizedDir
	}
	return &normalized, nil
}

func copyFile(source string, destination string, mode os.FileMode) error {
	// Rust #66664: copying into a FIFO waits for a reader, so an existing FIFO
	// destination (including through a symlink) is rejected up front.
	if err := rejectCopyFIFODestination(destination); err != nil {
		return err
	}
	sourceFile, err := os.Open(source)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	if err := os.MkdirAll(filepath.Dir(destination), 0o777); err != nil {
		return err
	}
	destinationFile, err := os.OpenFile(destination, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(destinationFile, sourceFile)
	chmodErr := destinationFile.Chmod(mode.Perm())
	closeErr := destinationFile.Close()
	if copyErr != nil {
		return copyErr
	}
	if chmodErr != nil {
		return chmodErr
	}
	return closeErr
}

func copyDirectory(source string, destination string) error {
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o777)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return copySymlink(path, target)
		}
		if info.Mode().IsRegular() {
			return copyFile(path, target, info.Mode())
		}
		return nil
	})
}

func copySymlink(source string, destination string) error {
	target, err := os.Readlink(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o777); err != nil {
		return err
	}
	return os.Symlink(target, destination)
}

func destinationIsSameOrDescendant(source string, destination string) (bool, error) {
	resolvedSource, err := filepath.Abs(source)
	if err != nil {
		return false, err
	}
	if canonical, err := filepath.EvalSymlinks(resolvedSource); err == nil {
		resolvedSource = canonical
	}
	resolvedDestination, err := resolveExistingPath(destination)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(resolvedSource, resolvedDestination)
	if err != nil {
		return false, err
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))), nil
}

func resolveExistingPath(path string) (string, error) {
	clean := filepath.Clean(path)
	suffix := []string{}
	for {
		if _, err := os.Lstat(clean); err == nil {
			resolved, err := filepath.EvalSymlinks(clean)
			if err != nil {
				resolved, err = filepath.Abs(clean)
			}
			if err != nil {
				return "", err
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(clean)
		if parent == clean {
			return filepath.Abs(path)
		}
		suffix = append(suffix, filepath.Base(clean))
		clean = parent
	}
}

type walkState struct {
	options        FSWalkOptions
	entries        []FSWalkEntry
	errors         []FSWalkError
	truncated      bool
	seen           map[string]bool
	directoryCount int
	entryCount     int
	responseBytes  int
}

func (w *walkState) walk(root string) {
	type queuedDirectory struct {
		path  string
		depth int
	}
	queue := []queuedDirectory{{path: root}}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		entries, err := os.ReadDir(current.path)
		if err != nil {
			if !w.pushError(current.path, err) {
				return
			}
			continue
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name() < entries[j].Name()
		})
		for _, entry := range entries {
			if w.entryCount == w.options.MaxEntries {
				w.truncated = true
				return
			}
			w.entryCount++
			path := filepath.Join(current.path, entry.Name())
			info, statErr := os.Stat(path)
			linkInfo, linkErr := os.Lstat(path)
			if statErr != nil {
				if !w.pushError(path, statErr) {
					return
				}
				continue
			}
			if linkErr != nil {
				if !w.pushError(path, linkErr) {
					return
				}
				continue
			}
			if linkInfo.Mode()&os.ModeSymlink != 0 && (!w.options.FollowDirectorySymlinks || !info.IsDir()) {
				continue
			}
			kind := ""
			if info.IsDir() {
				kind = "directory"
			} else if info.Mode().IsRegular() {
				kind = "file"
			} else {
				continue
			}
			uri := pathToURI(path)
			if !w.reserve(len(uri)) {
				return
			}
			w.entries = append(w.entries, FSWalkEntry{Path: uri, Kind: kind})
			if kind != "directory" || current.depth >= w.options.MaxDepth {
				continue
			}
			if w.options.PruneHiddenDirectories && strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			identity := path
			if w.options.FollowDirectorySymlinks {
				identity, err = filepath.EvalSymlinks(path)
				if err != nil {
					if !w.pushError(path, err) {
						return
					}
					continue
				}
			}
			identity = filepath.Clean(identity)
			if w.seen[identity] {
				continue
			}
			w.seen[identity] = true
			if w.directoryCount == w.options.MaxDirectories {
				w.truncated = true
				continue
			}
			w.directoryCount++
			queue = append(queue, queuedDirectory{path: path, depth: current.depth + 1})
		}
	}
}

func (w *walkState) pushError(path string, err error) bool {
	message := err.Error()
	uri := pathToURI(path)
	if !w.reserve(len(uri) + len(message)) {
		return false
	}
	w.errors = append(w.errors, FSWalkError{Path: uri, Message: message})
	return true
}

func (w *walkState) reserve(contentBytes int) bool {
	total := w.responseBytes + contentBytes + walkResponseItemOverhead
	if total > maxWalkResponseBytes {
		w.truncated = true
		return false
	}
	w.responseBytes = total
	return true
}

func pathToURI(path string) string {
	uri, err := utils.FromHostNativePath(path)
	if err != nil {
		return path
	}
	return uri.String()
}

func stringPtr(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func ListenURL(listen string) string {
	if strings.TrimSpace(listen) == "" || listen == DefaultListenURL {
		return DefaultListenURL
	}
	if listen == "stdio" || listen == "stdio://" {
		return "stdio"
	}
	if runtime.GOOS == "windows" && strings.EqualFold(listen, "unix://") {
		return "stdio"
	}
	return listen
}

func ResolveCWD(cwd string) string {
	if cwd == "" {
		current, _ := os.Getwd()
		return current
	}
	if strings.HasPrefix(cwd, "file://") {
		uri, err := utils.Parse(cwd)
		if err == nil {
			return uri.NativePathString()
		}
	}
	if filepath.IsAbs(cwd) {
		return cwd
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return cwd
	}
	return abs
}
