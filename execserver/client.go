package execserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"codex_go/metrics"
	"codex_go/network"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

type Client struct {
	conn           clientConnection
	url            string
	clientName     string
	sessionID      string
	open           clientConnectionOpener
	cleanup        func()
	writeMu        sync.Mutex
	recoverMu      sync.Mutex
	acceptedMu     sync.Mutex
	mu             sync.Mutex
	nextID         int64
	nextHTTPID     uint64
	pending        map[int64]chan RpcCompletion
	sessions       map[string]*clientProcessSession
	httpStreams    map[string]*HTTPBodyStream
	inboundIDs     map[int64]struct{}
	inboundSlots   chan struct{}
	done           chan struct{}
	closeOnce      sync.Once
	closed         bool
	metadataMu     sync.Mutex
	metadata       map[string]*inFlightMetadataRequest
	cacheMu        sync.Mutex
	discoveryCache *CapabilityDiscoveryCache
	// environmentInfoMu guards environmentInfoCache, which caches the executor
	// metadata from the initialize handshake (or the first successful
	// environment/info probe) for this client's lifetime, exactly like Rust's
	// `ExecServerClient::environment_info` OnceCell (#49805).
	environmentInfoMu    sync.Mutex
	environmentInfoCache *EnvironmentInfo
	// environmentInfoRequestMu guards environmentInfoInFlight, the shared probe
	// concurrent discovery metadata lookups wait on (Rust #69297
	// OnceCell::get_or_try_init).
	environmentInfoRequestMu sync.Mutex
	environmentInfoInFlight  *inFlightEnvironmentInfoRequest
	accepted                 bool
	// reconnectDisabled mirrors Rust's stdio transport, which registers no
	// reconnect strategy: a dropped stdio connection cannot resume its session.
	reconnectDisabled bool
	// executorRegistrationID is the registration of the installed Noise
	// session. Recovery may renew it while retaining the same executor key
	// (Rust #46555).
	executorRegistrationID string
	// executorPublicKey pins session recovery to the executor that created the
	// session. A registry lookup that returns a different executor must not
	// resume this session against it.
	executorPublicKey *RemotePublicKey
	// missingWatches receives `fs/missingChanged` invalidation for the newest
	// observation registered through WatchMissing (Rust #57598).
	missingWatches map[uint64]chan struct{}
	// fileOpenSlots bounds pending fs/open requests so a stalled open cannot
	// consume the RPC capacity other work needs (Rust #66615 file_open_slots).
	fileOpenSlots     chan struct{}
	fileOpenSlotsOnce sync.Once
	// checkedBinaryFileRead is the initialize capability of the current
	// physical connection (Rust #71239). It is never read from cached
	// EnvironmentInfo or carried across reconnects.
	checkedBinaryFileRead bool
	binaryPending         map[int64]*binaryResponseReceiver
}

type inFlightMetadataRequest struct {
	done      chan struct{}
	response  *FSGetMetadataResponse
	err       error
	abandoned bool
}

type inFlightEnvironmentInfoRequest struct {
	done      chan struct{}
	info      *EnvironmentInfo
	err       error
	abandoned bool
}

type clientConnection interface {
	Read(context.Context) ([]byte, error)
	Write(context.Context, []byte) error
	Close() error
	CloseNow() error
}

// clientConnectMetadata describes the executor that answered a connection
// attempt. It is empty for transports without a Noise rendezvous.
type clientConnectMetadata struct {
	executorRegistrationID string
	executorPublicKey      *RemotePublicKey
}

type clientConnectionOpener func(
	context.Context,
	string,
	func(string, json.RawMessage) error,
	*int,
) (clientConnection, *InitializeResponse, clientConnectMetadata, error)

type websocketClientConnection struct {
	conn            *websocket.Conn
	keepaliveCancel context.CancelFunc
	closeOnce       sync.Once
	closeErr        error
}

func newWebSocketClientConnection(conn *websocket.Conn) *websocketClientConnection {
	return &websocketClientConnection{conn: conn, keepaliveCancel: startClientWebSocketKeepalive(conn)}
}

func (c *websocketClientConnection) Read(ctx context.Context) ([]byte, error) {
	_, data, err := c.conn.Read(ctx)
	return data, err
}

func (c *websocketClientConnection) Write(ctx context.Context, data []byte) error {
	return c.conn.Write(ctx, websocket.MessageText, data)
}

func (c *websocketClientConnection) Close() error {
	c.closeOnce.Do(func() {
		c.keepaliveCancel()
		c.closeErr = c.conn.Close(websocket.StatusNormalClosure, "")
	})
	return c.closeErr
}

func (c *websocketClientConnection) CloseNow() error {
	c.closeOnce.Do(func() {
		c.keepaliveCancel()
		c.closeErr = c.conn.CloseNow()
	})
	return c.closeErr
}

func startClientWebSocketKeepalive(conn *websocket.Conn) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		ticker := time.NewTicker(remoteRelayKeepaliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(ctx, 5*time.Second)
				err := conn.Ping(pingCtx)
				pingCancel()
				if err != nil {
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()
	return cancel
}

var (
	// sessionRecoveryTimeout is the whole recovery window. The attach phase stops
	// five seconds earlier so process replay can still use the retained session
	// (Rust #58983).
	clientRecoveryTimeout       = 50 * time.Second
	clientRecoveryReplayReserve = 5 * time.Second
	clientRecoveryRetry         = 100 * time.Millisecond
	// startupTransportRetryTimeout bounds admission of new startup, reconnect
	// and refresh transport attempts after a retryable failure (Rust #62601).
	// An attempt that is already underway may finish after the window.
	startupTransportRetryTimeout = 5 * time.Second
	// environmentInfoTimeout bounds the live metadata probe and covers sending
	// as well as waiting: Rust #49407 notes a stuck transport can fill the
	// outbound queue, so bounding only the response wait is not enough. It is a
	// variable so tests can shorten the probe.
	environmentInfoTimeout = 30 * time.Second
)

// DiscoveryMetadataTimeout bounds one remote metadata lookup during executor
// discovery V2 and HTTP MCP discovery: connection setup, waiting for a shared
// probe, and the environment/info RPC share this deadline (Rust #69297
// DISCOVERY_TIMEOUT). It is a variable so tests can shorten the lookup.
var DiscoveryMetadataTimeout = 10 * time.Second

type DialClientOptions struct {
	ClientName      string
	ResumeSessionID string
	HTTPClient      *http.Client
	// InitializeTimeout bounds the authenticated Noise handshake and the
	// subsequent initialize request as one budget (Rust #42623
	// ExecServerClientConnectOptions::initialize_timeout). Zero uses
	// DefaultRemoteExecServerInitializeTimeout. Timeout diagnostics report this
	// configured duration even when the handshake consumed part of it.
	InitializeTimeout time.Duration
	// HTTPHeaders are sent on the direct WebSocket upgrade request and on every
	// reconnect (Rust RemoteEnvironmentOptions::http_headers, #47648). They are
	// validated: connection-controlled headers are rejected, and a non-empty set
	// requires wss:// or a loopback destination.
	HTTPHeaders http.Header
	// StdioCommand selects the stdio transport: the program is spawned and
	// spoken to over line-delimited JSON-RPC instead of dialing a URL (Rust
	// ExecServerTransportParams::StdioCommand). Each reconnect respawns it.
	StdioCommand *StdioExecServerCommand
	// Provisioned marks a connection to a provisioned (deferred) environment
	// whose readiness has already been reported (Rust #48575 `985cf47a4e`). The
	// executor may still be resuming, so only this initial connection retries
	// `environment_offline` registry responses up to the fixed five-minute
	// provisioning deadline; ordinary and reconnected transports keep the
	// four-attempt / fourteen-second window.
	Provisioned bool
}

type ProcessEventKind string

const (
	ProcessEventOutput ProcessEventKind = "output"
	ProcessEventExited ProcessEventKind = "exited"
	ProcessEventClosed ProcessEventKind = "closed"
	ProcessEventLagged ProcessEventKind = "lagged"
)

type ProcessEvent struct {
	Kind          ProcessEventKind
	ProcessID     string
	Seq           uint64
	Stream        string
	Chunk         string
	ExitCode      int
	SandboxDenied *bool
}

type ProcessEventSubscription struct {
	client    *Client
	processID string
	session   *clientProcessSession
	mu        sync.Mutex
	queue     []ProcessEvent
	lagged    bool
	closed    bool
	err       error
	notify    chan struct{}
}

type clientProcessSession struct {
	mu            sync.Mutex
	lastPublished uint64
	pending       map[uint64]ProcessEvent
	subscription  *ProcessEventSubscription
	closed        bool
	policyMu      sync.Mutex
	policy        *networkPolicyDecisionController
	policyDone    chan struct{}
	policyOnce    sync.Once
	auditMu       sync.Mutex
	audit         *networkPolicyAuditContext
}

type networkPolicyDecisionController struct {
	decider network.ProxyPolicyDecider
	timeout time.Duration
}

// networkPolicyAuditContext mirrors Rust's controller-side audit context. It
// is captured from the launch request and never replaced by later process
// operations.
type networkPolicyAuditContext struct {
	metadata    RemoteNetworkProxyAuditMetadata
	executionID string
}

type HTTPBodyStream struct {
	client     *Client
	requestID  string
	mu         sync.Mutex
	queue      []HTTPRequestBodyDeltaNotification
	nextSeq    uint64
	pendingEOF bool
	closed     bool
	err        error
	notify     chan struct{}
}

type FileReadStream struct {
	client     *Client
	handleID   string
	mu         sync.Mutex
	offset     uint64
	pendingEOF bool
	closed     bool
}

// RpcCompletion carries the reader completion timestamp back to the awaiting
// caller so receipt telemetry retains the caller's tracing context.
type RpcCompletion struct {
	response    clientResponse
	err         error
	completedAt time.Time
}

func (c RpcCompletion) recordReceipt(ctx context.Context, method string) {
	if c.err != nil || c.completedAt.IsZero() {
		return
	}
	outcome := "success"
	if c.response.Error != nil {
		outcome = "error"
	}
	delay := time.Since(c.completedAt).Nanoseconds()
	if delay < 0 {
		delay = 0
	}
	fields := map[string]string{
		"rpc.method":          method,
		"outcome":             outcome,
		"reader_to_caller_ns": strconv.FormatInt(delay, 10),
	}
	if method == MethodProcessStart && c.response.Error != nil {
		// Rust #61358: record the failed process/start error code and the
		// structured error kind attached to the response.
		fields["process.start_error_code"] = strconv.Itoa(c.response.Error.Code)
		if kind, ok := processStartErrorKindFromData(c.response.Error.Data); ok {
			fields["process.start_error_kind"] = string(kind)
		}
	}
	emitExecServerTraceEvent(ctx, execServerResponseReceivedEvent, fields)
}

type clientTransportError struct {
	err error
}

// RPCTimedOutError reports that an established exec-server call exceeded its
// RPC deadline (Rust #52679 ExecServerError::RpcTimedOut).
type RPCTimedOutError struct {
	Method  string
	Timeout time.Duration
}

// InitializeTimedOutError reports that the Noise handshake or initialize RPC
// exceeded the configured initialization budget (Rust #42623
// ExecServerError::InitializeTimedOut).
type InitializeTimedOutError struct {
	Timeout time.Duration
}

func (e *InitializeTimedOutError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("timed out waiting for exec-server initialize handshake after %s", e.Timeout)
}

func (e *RPCTimedOutError) Error() string {
	if e == nil {
		return "exec-server RPC timed out"
	}
	return fmt.Sprintf("exec-server protocol error: timed out waiting for exec-server `%s` response after %s", e.Method, e.Timeout)
}

// EnvironmentInfoTimedOutError reports that a bounded discovery metadata lookup
// expired before the environment/info RPC was sent, so no connection is retired
// (Rust #69297 ExecServerError::EnvironmentInfoTimedOut).
type EnvironmentInfoTimedOutError struct {
	Timeout time.Duration
}

func (e *EnvironmentInfoTimedOutError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("exec-server metadata lookup timed out after %s before sending environment/info", e.Timeout)
}

// IsRetryableRecoveryError reports whether an exec-server error should be
// retried after a transport disconnect and recovery (Rust #38420).
func IsRetryableRecoveryError(err error) bool {
	if err == nil {
		return false
	}
	var transportErr *clientTransportError
	var timeoutErr *RPCTimedOutError
	var initializeTimeoutErr *InitializeTimedOutError
	return errors.As(err, &transportErr) || errors.As(err, &timeoutErr) || errors.As(err, &initializeTimeoutErr)
}

// IsRetryablePreparationError classifies transient registry, connection,
// handshake, timeout, and session-attachment failures using their typed
// carriers. Authentication, TLS, and malformed protocol errors remain terminal;
// error text alone never makes an error retryable.
func IsRetryablePreparationError(err error) bool {
	if err == nil {
		return false
	}
	if IsRetryableRecoveryError(err) {
		return true
	}
	var initializeTimeoutErr *InitializeTimedOutError
	if errors.As(err, &initializeTimeoutErr) {
		return true
	}
	var statusErr *remoteRegistryHTTPError
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case http.StatusRequestTimeout, http.StatusTooManyRequests:
			return true
		case http.StatusConflict:
			return isEnvironmentOfflineError(err)
		default:
			return statusErr.StatusCode >= 500
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe)
}

// environmentRegistryRequestError marks a failure inside the environment
// registry request. Registry failures keep their own bounded retry policy and
// must not trigger the startup transport retry (Rust #62601).
type environmentRegistryRequestError struct{ err error }

func (e *environmentRegistryRequestError) Error() string {
	if e == nil || e.err == nil {
		return "environment registry request failed"
	}
	return e.err.Error()
}

func (e *environmentRegistryRequestError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// shouldRetryStartupTransport reports whether a setup failure admits another
// physical connection attempt. Registry failures are excluded because they
// use their own bounded retry policy; transient transport, handshake and
// initialization failures are retried.
func shouldRetryStartupTransport(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *remoteRegistryHTTPError
	if errors.As(err, &statusErr) {
		return false
	}
	var requestErr *environmentRegistryRequestError
	if errors.As(err, &requestErr) {
		return false
	}
	return IsRetryablePreparationError(err)
}

// waitStartupTransportRetry sleeps the next backoff delay inside the shared
// startup window. It reports false when no further attempt may start.
func waitStartupTransportRetry(ctx context.Context, deadline time.Time, retry int) (time.Time, bool) {
	if deadline.IsZero() {
		deadline = time.Now().Add(startupTransportRetryTimeout)
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return deadline, false
	}
	delay := registryRecoveryRetryDelay(retry)
	if delay > remaining {
		delay = remaining
	}
	select {
	case <-ctx.Done():
		return deadline, false
	case <-time.After(delay):
	}
	return deadline, time.Now().Before(deadline)
}

func preparationReadError(err error) error {
	if err == nil || !IsRetryablePreparationError(err) {
		return err
	}
	return errors.Join(err, io.ErrClosedPipe)
}

// effectiveInitializeTimeout mirrors Rust's defaulting of
// ExecServerClientConnectOptions::initialize_timeout.
func effectiveInitializeTimeout(timeout time.Duration) time.Duration {
	if timeout > 0 {
		return timeout
	}
	return DefaultRemoteExecServerInitializeTimeout
}

// withInitializeTimeout runs one connection-preparation operation within the
// configured initialization budget. The typed timeout preserves the configured
// duration in diagnostics after an earlier phase consumed part of it.
func withInitializeTimeout(
	ctx context.Context,
	timeout time.Duration,
	run func(context.Context) error,
) error {
	timeout = effectiveInitializeTimeout(timeout)
	if ctx == nil {
		ctx = context.Background()
	}
	initializeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := run(initializeCtx)
	if err != nil && errors.Is(initializeCtx.Err(), context.DeadlineExceeded) {
		return &InitializeTimedOutError{Timeout: timeout}
	}
	return err
}

func (e *clientTransportError) Error() string {
	if e == nil || e.err == nil {
		return "exec-server transport disconnected"
	}
	return e.err.Error()
}

func (e *clientTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

type clientResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func DialClient(ctx context.Context, url string, clientName string) (*Client, error) {
	return DialClientWithOptions(ctx, url, DialClientOptions{ClientName: clientName})
}

func DialClientWithOptions(ctx context.Context, url string, options DialClientOptions) (*Client, error) {
	url = strings.TrimSpace(url)
	if ctx == nil {
		ctx = context.Background()
	}
	clientName := strings.TrimSpace(options.ClientName)
	if clientName == "" {
		clientName = "codex-go-unified-exec"
	}
	if options.StdioCommand != nil {
		if strings.TrimSpace(url) != "" {
			return nil, errors.New("exec-server stdio command conflicts with an exec-server url")
		}
		return dialStdioCommandClient(ctx, clientName, options)
	}
	if url == "" {
		return nil, errors.New("exec-server URL is required")
	}
	headers, err := normalizeExecServerHeaders(url, options.HTTPHeaders)
	if err != nil {
		return nil, err
	}
	httpClient := options.HTTPClient
	if len(headers) > 0 && isPlainWebSocketURL(url) {
		httpClient, err = loopbackDirectWebSocketClient(ctx, url, options.HTTPClient)
		if err != nil {
			return nil, err
		}
	}
	client := &Client{
		url:           url,
		clientName:    clientName,
		nextID:        1,
		nextHTTPID:    1,
		pending:       map[int64]chan RpcCompletion{},
		binaryPending: map[int64]*binaryResponseReceiver{},
		sessions:      map[string]*clientProcessSession{},
		httpStreams:   map[string]*HTTPBodyStream{},
		inboundIDs:    map[int64]struct{}{},
		inboundSlots:  make(chan struct{}, MaxInFlightServerRequests),
		// A stalled open must not hold the RPC capacity other work needs.
		fileOpenSlots: make(chan struct{}, maxOpenFiles),
		done:          make(chan struct{}),
	}
	client.open = func(ctx context.Context, resumeSessionID string, handleNotification func(string, json.RawMessage) error, registryRetryAttempt *int) (clientConnection, *InitializeResponse, clientConnectMetadata, error) {
		conn, initialized, err := dialInitializedClientConnection(ctx, url, clientName, resumeSessionID, handleNotification, httpClient, headers, options.InitializeTimeout, registryRetryAttempt)
		return conn, initialized, clientConnectMetadata{}, err
	}
	conn, initialized, _, err := client.open(ctx, options.ResumeSessionID, client.handleNotification, nil)
	var retryDeadline time.Time
	for retry := 0; err != nil && shouldRetryStartupTransport(err); retry++ {
		var retryAllowed bool
		if retryDeadline, retryAllowed = waitStartupTransportRetry(ctx, retryDeadline, retry); !retryAllowed {
			break
		}
		conn, initialized, _, err = client.open(ctx, options.ResumeSessionID, client.handleNotification, nil)
	}
	if err != nil {
		return nil, err
	}
	client.conn = conn
	client.sessionID = initialized.SessionID
	client.setInitializeBinaryCapability(conn, initialized)
	client.rememberEnvironmentInfo(initialized.EnvironmentInfo)
	go client.readLoop(conn)
	return client, nil
}

func dialInitializedClientConnection(
	ctx context.Context,
	serverURL string,
	clientName string,
	resumeSessionID string,
	handleNotification func(string, json.RawMessage) error,
	httpClient *http.Client,
	headers http.Header,
	initializeTimeout time.Duration,
	registryRetryAttempt *int,
) (clientConnection, *InitializeResponse, error) {
	dialOptions := &websocket.DialOptions{HTTPClient: httpClient}
	if len(headers) > 0 {
		dialOptions.HTTPHeader = headers
	}
	conn, _, err := websocket.Dial(ctx, serverURL, dialOptions)
	if err != nil {
		return nil, nil, err
	}
	conn.SetReadLimit(16 * 1024 * 1024)
	var wire clientConnection
	if isRendezvousHarnessURL(serverURL) {
		wire, err = newRelayHarnessClientConnection(ctx, conn)
		if err != nil {
			_ = conn.CloseNow()
			return nil, nil, err
		}
	} else {
		wire = newWebSocketClientConnection(conn)
	}
	var initialized *InitializeResponse
	busyRetryAttempt := registryRetryAttempt
	if !isRendezvousHarnessURL(serverURL) {
		busyRetryAttempt = nil
	}
	err = withInitializeTimeout(ctx, initializeTimeout, func(initializeCtx context.Context) error {
		var initializeErr error
		initialized, initializeErr = initializeClientConnectionWithBusyRetry(initializeCtx, wire, clientName, resumeSessionID, handleNotification, busyRetryAttempt)
		return initializeErr
	})
	if err != nil {
		_ = wire.CloseNow()
		return nil, nil, err
	}
	return wire, initialized, nil
}

// sessionAlreadyAttachedErrorCode mirrors Rust rpc::SESSION_ALREADY_ATTACHED_ERROR_CODE:
// the server refuses to resume a session another connection still holds.
// Retiring a transport is asynchronous on the server, so a resume that follows
// a close can still observe this code; Rust's recovery classifies it as
// retryable (client_recovery::is_retryable_recovery_error).
const sessionAlreadyAttachedErrorCode = -32010

// rpcServerError is a JSON-RPC error response from the exec server. Its message
// keeps the previous formatting, and the code lets callers apply Rust's
// retryable-error classification.
type rpcServerError struct {
	Method  string
	Code    int
	Message string
}

func (e *rpcServerError) Error() string {
	return fmt.Sprintf("exec-server %s failed (%d): %s", e.Method, e.Code, e.Message)
}

// fsNotExistErrorCode mirrors Rust fs::ErrorKind::NotFound on the exec-server
// wire: fsOperationFailure classifies os.IsNotExist as -32004.
const fsNotExistErrorCode = -32004

// fsPermissionErrorCode is the code fsOperationFailure classifies a permission
// denial or an invalid input parameter as.
const fsPermissionErrorCode = -32600

const (
	// FSNotExistErrorCode is the exported spelling of the exec-server not-found
	// code Rust reports as `io::ErrorKind::NotFound`.
	FSNotExistErrorCode = fsNotExistErrorCode
	// FSPermissionErrorCode is the exported spelling of the exec-server
	// permission / invalid-input code.
	FSPermissionErrorCode = fsPermissionErrorCode
)

// FSErrorCode reports the exec-server JSON-RPC error code carried by err, when
// err is an exec-server error response: fsOperationFailure classifies a
// filesystem failure as not-found (-32004), permission / invalid input (-32600)
// or other (-32603). A caller rebuilding Rust's `io::ErrorKind` needs the code,
// because the wire message is an OS string rather than a kind.
func FSErrorCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var serverError *rpcServerError
	if !errors.As(err, &serverError) {
		return 0, false
	}
	return serverError.Code, true
}

// IsFSNotExistError reports whether err means the filesystem entry does not
// exist. Rust distinguishes NotFound from a real metadata failure (a failed
// probe must not be read as "absent"), so callers need this classification.
func IsFSNotExistError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	var serverError *rpcServerError
	return errors.As(err, &serverError) && serverError.Code == fsNotExistErrorCode
}

// isSessionAlreadyAttachedError reports the server's "session ... is already
// attached to another connection" rejection.
func isSessionAlreadyAttachedError(err error) bool {
	var serverError *rpcServerError
	return errors.As(err, &serverError) && serverError.Code == sessionAlreadyAttachedErrorCode
}

func initializeClientConnection(
	ctx context.Context,
	conn clientConnection,
	clientName string,
	resumeSessionID string,
	handleNotification func(string, json.RawMessage) error,
) (*InitializeResponse, error) {
	return initializeClientConnectionAttempt(ctx, conn, clientName, resumeSessionID, handleNotification, 1, false)
}

// initializeClientConnectionWithBusyRetry reuses an authenticated recovery
// connection while the old transport is still detaching. Explicit resumes pass
// a nil retry counter and retain the one-shot behavior.
func initializeClientConnectionWithBusyRetry(
	ctx context.Context,
	conn clientConnection,
	clientName string,
	resumeSessionID string,
	handleNotification func(string, json.RawMessage) error,
	registryRetryAttempt *int,
) (*InitializeResponse, error) {
	requestID := int64(1)
	waited := false
	for {
		initialized, err := initializeClientConnectionAttempt(ctx, conn, clientName, resumeSessionID, handleNotification, requestID, registryRetryAttempt != nil)
		if err == nil {
			return initialized, nil
		}
		if registryRetryAttempt == nil || strings.TrimSpace(resumeSessionID) == "" || !isSessionAlreadyAttachedError(err) {
			if waited {
				return nil, &busyResumeWaitedError{err: err}
			}
			return nil, err
		}
		delay := registryRecoveryRetryDelay(*registryRetryAttempt)
		if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
			return nil, err
		}
		(*registryRetryAttempt)++
		if !sleepWithContext(ctx, delay) {
			return nil, ctx.Err()
		}
		waited = true
		requestID++
	}
}

// busyResumeWaitedError marks a connection failure that followed the busy
// resume backoff. Recovery must not add a second delay before reconnecting.
type busyResumeWaitedError struct{ err error }

func (e *busyResumeWaitedError) Error() string { return e.err.Error() }
func (e *busyResumeWaitedError) Unwrap() error { return e.err }

// initializeClientConnectionAttempt runs the initialize/resume handshake. When
// keepOpenOnAlreadyAttached is set, a resume the server rejects because the
// session is still attached leaves the connection open, so the caller can retry
// the handshake on the same host-supplied socket instead of losing it.
func initializeClientConnectionAttempt(
	ctx context.Context,
	conn clientConnection,
	clientName string,
	resumeSessionID string,
	handleNotification func(string, json.RawMessage) error,
	requestID int64,
	keepOpenOnAlreadyAttached bool,
) (*InitializeResponse, error) {
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = conn.CloseNow()
		}
	}()
	params := InitializeParams{ClientName: clientName}
	if resumeSessionID != "" {
		params.ResumeSessionID = &resumeSessionID
	}
	requestData, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      requestID,
		"method":  MethodInitialize,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, requestData); err != nil {
		return nil, err
	}
	var initialized InitializeResponse
	for {
		data, err := conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return nil, err
		}
		if envelope.Method != "" {
			if handleNotification != nil {
				if err := handleNotification(envelope.Method, envelope.Params); err != nil {
					return nil, err
				}
			}
			continue
		}
		id, ok := clientResponseID(envelope.ID)
		if !ok || id != requestID {
			continue
		}
		var response clientResponse
		if err := json.Unmarshal(data, &response); err != nil {
			return nil, err
		}
		if response.Error != nil {
			serverError := &rpcServerError{
				Method:  MethodInitialize,
				Code:    response.Error.Code,
				Message: response.Error.Message,
			}
			if keepOpenOnAlreadyAttached && serverError.Code == sessionAlreadyAttachedErrorCode {
				closeOnError = false
			}
			return nil, serverError
		}
		if err := json.Unmarshal(response.Result, &initialized); err != nil {
			return nil, err
		}
		break
	}
	initializedData, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  MethodInitialized,
		"params":  map[string]any{},
	})
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, initializedData); err != nil {
		return nil, err
	}
	closeOnError = false
	return &initialized, nil
}

func (c *Client) SessionID() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

// CachedExecutorRegistrationID returns the registration of the installed Noise
// session without connecting or refreshing it (Rust #46555). It reports false
// before a session is installed and for transports without a Noise rendezvous.
// Recovery may renew this registration while retaining the same executor key.
func (c *Client) CachedExecutorRegistrationID() (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	registrationID := strings.TrimSpace(c.executorRegistrationID)
	if registrationID == "" {
		return "", false
	}
	return registrationID, true
}

func (c *Client) HTTPRequest(ctx context.Context, params *HTTPRequestParams) (*HTTPRequestResponse, *HTTPBodyStream, error) {
	if params == nil {
		return nil, nil, errors.New("http/request params are required")
	}
	request := *params
	request.Headers = append([]HTTPHeader(nil), params.Headers...)
	if request.Headers == nil {
		request.Headers = []HTTPHeader{}
	}
	if request.RedirectPolicy == "" {
		request.RedirectPolicy = "follow"
	}
	var stream *HTTPBodyStream
	if request.StreamResponse {
		c.mu.Lock()
		select {
		case <-c.done:
			c.mu.Unlock()
			return nil, nil, errors.New("exec-server client is closed")
		default:
		}
		request.RequestID = fmt.Sprintf("http-%d", c.nextHTTPID)
		c.nextHTTPID++
		stream = &HTTPBodyStream{client: c, requestID: request.RequestID, nextSeq: 1, notify: make(chan struct{}, 1)}
		c.httpStreams[request.RequestID] = stream
		c.mu.Unlock()
	}
	var response HTTPRequestResponse
	if err := c.call(ctx, MethodHTTPRequest, &request, &response); err != nil {
		if stream != nil {
			stream.Close()
		}
		return nil, nil, err
	}
	return &response, stream, nil
}

func (s *HTTPBodyStream) Next(ctx context.Context) ([]byte, bool, error) {
	if s == nil {
		return nil, true, errors.New("http response stream is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		s.mu.Lock()
		if s.pendingEOF {
			s.pendingEOF = false
			s.closed = true
			s.mu.Unlock()
			s.removeRoute()
			return nil, true, nil
		}
		if len(s.queue) > 0 {
			delta := s.queue[0]
			s.queue = s.queue[1:]
			if delta.Seq != s.nextSeq {
				expected := s.nextSeq
				s.closed = true
				s.mu.Unlock()
				s.removeRoute()
				return nil, true, fmt.Errorf("http response stream %q received seq %d, expected %d", s.requestID, delta.Seq, expected)
			}
			s.nextSeq++
			data, err := base64.StdEncoding.DecodeString(delta.DeltaBase64)
			if err != nil {
				s.closed = true
				s.mu.Unlock()
				s.removeRoute()
				return nil, true, err
			}
			if delta.Error != nil {
				s.closed = true
				s.mu.Unlock()
				s.removeRoute()
				return nil, true, fmt.Errorf("http response stream %q failed: %s", s.requestID, *delta.Error)
			}
			if delta.Done {
				s.closed = true
				if len(data) > 0 {
					s.pendingEOF = true
				}
			}
			done := delta.Done && len(data) == 0
			s.mu.Unlock()
			if delta.Done {
				s.removeRoute()
			}
			return data, done, nil
		}
		if s.closed {
			err := s.err
			s.mu.Unlock()
			if err != nil {
				return nil, true, err
			}
			return nil, true, nil
		}
		s.mu.Unlock()
		select {
		case <-s.notify:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

func (s *HTTPBodyStream) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.removeRoute()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *HTTPBodyStream) publish(delta HTTPRequestBodyDeltaNotification) {
	const bodyDeltaCapacity = 256
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if len(s.queue) >= bodyDeltaCapacity {
		s.closed = true
		s.err = fmt.Errorf("http response stream %q failed: body delta channel filled before delivery", s.requestID)
		s.mu.Unlock()
		s.removeRoute()
		select {
		case s.notify <- struct{}{}:
		default:
		}
		return
	}
	s.queue = append(s.queue, delta)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *HTTPBodyStream) fail(err error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.err = err
	}
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *HTTPBodyStream) removeRoute() {
	if s == nil || s.client == nil {
		return
	}
	s.client.mu.Lock()
	if s.client.httpStreams[s.requestID] == s {
		delete(s.client.httpStreams, s.requestID)
	}
	s.client.mu.Unlock()
}

func (c *Client) SubscribeProcessEvents(processID string) (*ProcessEventSubscription, error) {
	if c == nil {
		return nil, errors.New("exec-server client is closed")
	}
	processID = strings.TrimSpace(processID)
	if processID == "" {
		return nil, errors.New("process id is required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return nil, errors.New("exec-server client is closed")
	}
	select {
	case <-c.done:
		return nil, errors.New("exec-server client is closed")
	default:
	}
	if _, exists := c.sessions[processID]; exists {
		return nil, fmt.Errorf("process event subscription already exists for %s", processID)
	}
	session := &clientProcessSession{pending: map[uint64]ProcessEvent{}, policyDone: make(chan struct{})}
	subscription := &ProcessEventSubscription{
		client:    c,
		processID: processID,
		session:   session,
		notify:    make(chan struct{}, 1),
	}
	session.subscription = subscription
	c.sessions[processID] = session
	return subscription, nil
}

func (s *ProcessEventSubscription) Next(ctx context.Context) (ProcessEvent, error) {
	if s == nil {
		return ProcessEvent{}, errors.New("process event subscription is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		s.mu.Lock()
		if s.lagged {
			s.lagged = false
			s.mu.Unlock()
			return ProcessEvent{Kind: ProcessEventLagged, ProcessID: s.processID}, nil
		}
		if len(s.queue) > 0 {
			event := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			return event, nil
		}
		if s.closed {
			err := s.err
			s.mu.Unlock()
			if err == nil {
				err = errors.New("process event subscription is closed")
			}
			return ProcessEvent{}, err
		}
		s.mu.Unlock()
		select {
		case <-s.notify:
		case <-ctx.Done():
			return ProcessEvent{}, ctx.Err()
		}
	}
}

func (s *ProcessEventSubscription) Close() {
	if s == nil {
		return
	}
	if s.client != nil {
		s.client.mu.Lock()
		if s.client.sessions[s.processID] == s.session {
			delete(s.client.sessions, s.processID)
		}
		s.client.mu.Unlock()
	}
	s.session.cancelNetworkPolicy()
	s.close(errors.New("process event subscription is closed"))
}

func (c *Client) RegisterNetworkPolicyController(processID string, timeout time.Duration, decider network.ProxyPolicyDecider) error {
	if c == nil {
		return errors.New("exec-server client is closed")
	}
	processID = strings.TrimSpace(processID)
	if processID == "" || len(processID) > MaxNetworkPolicyProcessIDBytes {
		return fmt.Errorf("process id must be 1..%d bytes", MaxNetworkPolicyProcessIDBytes)
	}
	if timeout <= 0 {
		return errors.New("network policy decision timeout must be positive")
	}
	if decider == nil {
		return errors.New("network policy decider is required")
	}
	c.mu.Lock()
	session := c.sessions[processID]
	c.mu.Unlock()
	if session == nil {
		return fmt.Errorf("unknown process id %s", processID)
	}
	session.policyMu.Lock()
	defer session.policyMu.Unlock()
	select {
	case <-session.policyDone:
		return fmt.Errorf("process id %s is closed", processID)
	default:
	}
	session.policy = &networkPolicyDecisionController{decider: decider, timeout: timeout}
	return nil
}

func (s *clientProcessSession) networkPolicySnapshot() (*networkPolicyDecisionController, <-chan struct{}) {
	if s == nil {
		return nil, nil
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	return s.policy, s.policyDone
}

func (s *clientProcessSession) cancelNetworkPolicy() {
	if s == nil {
		return
	}
	s.policyOnce.Do(func() {
		s.policyMu.Lock()
		s.policy = nil
		close(s.policyDone)
		s.policyMu.Unlock()
	})
}

func (s *clientProcessSession) setNetworkPolicyAudit(audit *networkPolicyAuditContext) {
	if s == nil {
		return
	}
	s.auditMu.Lock()
	s.audit = audit
	s.auditMu.Unlock()
}

func (s *clientProcessSession) networkPolicyAuditSnapshot() *networkPolicyAuditContext {
	if s == nil {
		return nil
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	return s.audit
}

func (c *Client) setProcessNetworkPolicyAudit(processID string, audit *networkPolicyAuditContext) {
	if c == nil {
		return
	}
	c.mu.Lock()
	session := c.sessions[processID]
	c.mu.Unlock()
	if session != nil {
		session.setNetworkPolicyAudit(audit)
	}
}

func (s *ProcessEventSubscription) publish(event ProcessEvent) {
	const eventCapacity = 256
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if len(s.queue) == eventCapacity {
		copy(s.queue, s.queue[1:])
		s.queue = s.queue[:eventCapacity-1]
		s.lagged = true
	}
	s.queue = append(s.queue, event)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *ProcessEventSubscription) close(err error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.err = err
	}
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (c *Client) Start(ctx context.Context, params *ExecParams) (*ExecResponse, error) {
	if params == nil {
		return nil, errors.New("process/start params are required")
	}
	request := *params
	cwd, err := normalizeExecCWDForWire(params.CWD)
	if err != nil {
		return nil, err
	}
	request.CWD = cwd
	if err := c.ensureNetworkProxyCapabilities(ctx, &request); err != nil {
		return nil, err
	}
	audit := networkPolicyAuditContextFromParams(&request)
	c.setProcessNetworkPolicyAudit(request.ProcessID, audit)
	var response ExecResponse
	if err := c.call(ctx, MethodProcessStart, &request, &response); err != nil {
		c.setProcessNetworkPolicyAudit(request.ProcessID, nil)
		return nil, err
	}
	return &response, nil
}

func networkPolicyAuditContextFromParams(params *ExecParams) *networkPolicyAuditContext {
	if params == nil || params.NetworkProxy == nil {
		return nil
	}
	launch := params.NetworkProxy
	return &networkPolicyAuditContext{
		metadata:    launch.AuditMetadata,
		executionID: stringValue(launch.ExecutionID),
	}
}

// ensureNetworkProxyCapabilities rejects a launch the executor cannot honor:
// managed review domains (#56154) or transparent TCP capture (#61851).
func (c *Client) ensureNetworkProxyCapabilities(ctx context.Context, params *ExecParams) error {
	needsReview := params != nil && params.NetworkProxy != nil && len(params.NetworkProxy.Proxy.ReviewDomains) > 0
	needsCapture := params.requestsTransparentTCP()
	if !needsReview && !needsCapture {
		return nil
	}
	info, err := c.cachedEnvironmentInfo(ctx)
	if err != nil {
		return err
	}
	if needsReview && (info == nil || !info.Capabilities.NetworkProxyReviewDomains) {
		return errors.New("selected exec-server does not support managed network review domains")
	}
	if needsCapture && (info == nil || !info.Capabilities.NetworkProxyTransparentTCP) {
		return errors.New("selected exec-server does not support transparent TCP")
	}
	return nil
}

func (c *Client) Read(ctx context.Context, params *ReadParams) (*ReadResponse, error) {
	var response ReadResponse
	if err := c.call(ctx, MethodProcessRead, params, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) Write(ctx context.Context, params *WriteParams) (*WriteResponse, error) {
	var response WriteResponse
	if err := c.call(ctx, MethodProcessWrite, params, &response); err != nil {
		var transportErr *clientTransportError
		if !errors.As(err, &transportErr) {
			return nil, err
		}
		if err := c.ensureConnected(ctx); err != nil {
			return nil, err
		}
		if err := c.call(ctx, MethodProcessWrite, params, &response); err != nil {
			return nil, err
		}
	}
	return &response, nil
}

func (c *Client) Signal(ctx context.Context, params *SignalParams) (*SignalResponse, error) {
	var response SignalResponse
	if err := c.call(ctx, MethodProcessSignal, params, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) Terminate(ctx context.Context, params *TerminateParams) (*TerminateResponse, error) {
	var response TerminateResponse
	if err := c.call(ctx, MethodProcessTerminate, params, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// EnvironmentInfo reports the executor metadata at initialization.
//
// Rust #49407: the live metadata RPC is bounded by a fixed timeout that covers
// sending and waiting. An expired probe retires only the connection it probed
// and requests session recovery without retrying the failed request, so a
// caller waiting on a stuck transport learns the probe timed out instead of
// blocking forever.
func (c *Client) EnvironmentInfo(ctx context.Context) (*EnvironmentInfo, error) {
	var response EnvironmentInfo
	if err := c.callWithTimeoutRecovery(ctx, MethodEnvironmentInfo, map[string]any{}, &response, environmentInfoTimeout); err != nil {
		return nil, err
	}
	return &response, nil
}

// EnvironmentCapabilities returns the initialized session's capability bits,
// reusing the handshake metadata instead of probing on every caller.
func (c *Client) EnvironmentCapabilities(ctx context.Context) (*EnvironmentCapabilities, error) {
	info, err := c.cachedEnvironmentInfo(ctx)
	if err != nil {
		return nil, err
	}
	capabilities := info.Capabilities
	return &capabilities, nil
}

// SupportsCapabilityDiscoveryV2 reports whether the initialized executor both
// advertises V2 discovery and reports a compatible release version. The
// compatibility check is shared with Environment::discover_capabilities_v2
// (Rust #57192).
func (c *Client) SupportsCapabilityDiscoveryV2(ctx context.Context) (bool, error) {
	info, err := c.cachedEnvironmentInfo(ctx)
	if err != nil {
		return false, err
	}
	return SupportsCapabilityDiscoveryV2(info), nil
}

// rememberEnvironmentInfo caches the executor metadata returned by the
// initialize handshake. Rust sets its `environment_info` OnceCell from
// `InitializeResponse::environment_info` and only probes when the handshake
// omitted it (codex-rs/exec-server/src/client.rs), so capability gates do not
// add a round trip per call.
func (c *Client) rememberEnvironmentInfo(info *EnvironmentInfo) {
	if c == nil || info == nil {
		return
	}
	c.environmentInfoMu.Lock()
	if c.environmentInfoCache == nil {
		c.environmentInfoCache = info
	}
	c.environmentInfoMu.Unlock()
}

// cachedEnvironmentInfo returns the executor metadata for this connection:
// the initialize handshake's value when present, otherwise one successful
// environment/info probe (Rust `environment_info` -> `get_or_try_init`).
func (c *Client) cachedEnvironmentInfo(ctx context.Context) (*EnvironmentInfo, error) {
	if c == nil {
		return nil, errors.New("exec-server client is nil")
	}
	c.environmentInfoMu.Lock()
	cached := c.environmentInfoCache
	c.environmentInfoMu.Unlock()
	if cached != nil {
		return cached, nil
	}
	info, err := c.EnvironmentInfo(ctx)
	if err != nil {
		return nil, err
	}
	c.environmentInfoMu.Lock()
	if c.environmentInfoCache == nil {
		c.environmentInfoCache = info
	}
	cached = c.environmentInfoCache
	c.environmentInfoMu.Unlock()
	return cached, nil
}

// EnvironmentInfoForDiscovery bounds one remote metadata lookup used during
// executor discovery V2 and HTTP MCP discovery (Rust #69297
// LazyRemoteExecServerClient::environment_info_with_timeout). Connection setup,
// waiting for a shared in-flight probe, and the environment/info RPC share one
// deadline. Only the caller that sent a stalled RPC retires the connection; a
// waiter that expires first reports EnvironmentInfoTimedOutError and leaves the
// transport alone.
func (c *Client) EnvironmentInfoForDiscovery(ctx context.Context, timeout time.Duration) (*EnvironmentInfo, error) {
	if timeout <= 0 {
		timeout = DiscoveryMetadataTimeout
	}
	return c.EnvironmentInfoForDiscoveryUntil(ctx, time.Now().Add(timeout), timeout)
}

// EnvironmentInfoForDiscoveryUntil is EnvironmentInfoForDiscovery with a
// deadline that may already cover connection setup performed by the caller
// (Rust #69297 lookup_timeout covering LazyRemoteExecServerClient::get) while
// timeout stays the full discovery budget reported by typed errors.
func (c *Client) EnvironmentInfoForDiscoveryUntil(ctx context.Context, deadline time.Time, timeout time.Duration) (*EnvironmentInfo, error) {
	if c == nil {
		return nil, errors.New("exec-server client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = DiscoveryMetadataTimeout
	}
	if deadline.IsZero() {
		deadline = time.Now().Add(timeout)
	}
	for {
		c.environmentInfoMu.Lock()
		cached := c.environmentInfoCache
		c.environmentInfoMu.Unlock()
		if cached != nil {
			return cached, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, &EnvironmentInfoTimedOutError{Timeout: timeout}
		}

		c.environmentInfoRequestMu.Lock()
		request := c.environmentInfoInFlight
		owner := request == nil
		if owner {
			request = &inFlightEnvironmentInfoRequest{done: make(chan struct{})}
			c.environmentInfoInFlight = request
		}
		c.environmentInfoRequestMu.Unlock()

		if owner {
			info, err := c.environmentInfoForDiscoveryUncoalesced(ctx, deadline, timeout)
			c.environmentInfoRequestMu.Lock()
			if c.environmentInfoInFlight == request {
				c.environmentInfoInFlight = nil
			}
			if err != nil && ctx.Err() != nil {
				request.abandoned = true
			} else {
				request.info = info
				request.err = err
			}
			close(request.done)
			c.environmentInfoRequestMu.Unlock()
			return info, err
		}

		timer := time.NewTimer(remaining)
		select {
		case <-request.done:
			timer.Stop()
			if request.abandoned {
				continue
			}
			return request.info, request.err
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
			return nil, &EnvironmentInfoTimedOutError{Timeout: timeout}
		}
	}
}

// environmentInfoForDiscoveryUncoalesced runs the bounded probe for the caller
// that owns the shared request.
func (c *Client) environmentInfoForDiscoveryUncoalesced(ctx context.Context, deadline time.Time, timeout time.Duration) (*EnvironmentInfo, error) {
	lookupCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	// Connection setup shares the lookup deadline. A timeout before the probe
	// is sent must not retire the transport.
	if err := c.ensureConnected(lookupCtx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lookupCtx.Err() != nil {
			return nil, &EnvironmentInfoTimedOutError{Timeout: timeout}
		}
		return nil, err
	}

	var response EnvironmentInfo
	if err := c.call(lookupCtx, MethodEnvironmentInfo, map[string]any{}, &response); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lookupCtx.Err() != nil {
			timeoutErr := &RPCTimedOutError{Method: MethodEnvironmentInfo, Timeout: timeout}
			if !c.reconnectDisabled {
				c.retireProbedConnection(timeoutErr)
			}
			return nil, timeoutErr
		}
		return nil, err
	}
	c.rememberEnvironmentInfo(&response)
	c.environmentInfoMu.Lock()
	cached := c.environmentInfoCache
	c.environmentInfoMu.Unlock()
	return cached, nil
}

// EnvironmentCapabilitiesForDiscovery reports the initialized session's
// capability bits using the bounded discovery metadata lookup (Rust #69297
// Environment::info_for_discovery).
func (c *Client) EnvironmentCapabilitiesForDiscovery(ctx context.Context, timeout time.Duration) (*EnvironmentCapabilities, error) {
	if timeout <= 0 {
		timeout = DiscoveryMetadataTimeout
	}
	return c.EnvironmentCapabilitiesForDiscoveryUntil(ctx, time.Now().Add(timeout), timeout)
}

// EnvironmentCapabilitiesForDiscoveryUntil is
// EnvironmentCapabilitiesForDiscovery with a caller-owned shared deadline.
func (c *Client) EnvironmentCapabilitiesForDiscoveryUntil(ctx context.Context, deadline time.Time, timeout time.Duration) (*EnvironmentCapabilities, error) {
	info, err := c.EnvironmentInfoForDiscoveryUntil(ctx, deadline, timeout)
	if err != nil {
		return nil, err
	}
	capabilities := info.Capabilities
	return &capabilities, nil
}

// SupportsCapabilityDiscoveryV2ForDiscovery reports whether the executor
// advertises a compatible V2 discovery contract using the bounded discovery
// metadata lookup (Rust #69297 Environment::info_for_discovery).
func (c *Client) SupportsCapabilityDiscoveryV2ForDiscovery(ctx context.Context, timeout time.Duration) (bool, error) {
	if timeout <= 0 {
		timeout = DiscoveryMetadataTimeout
	}
	return c.SupportsCapabilityDiscoveryV2ForDiscoveryUntil(ctx, time.Now().Add(timeout), timeout)
}

// SupportsCapabilityDiscoveryV2ForDiscoveryUntil is
// SupportsCapabilityDiscoveryV2ForDiscovery with a caller-owned shared
// deadline.
func (c *Client) SupportsCapabilityDiscoveryV2ForDiscoveryUntil(ctx context.Context, deadline time.Time, timeout time.Duration) (bool, error) {
	info, err := c.EnvironmentInfoForDiscoveryUntil(ctx, deadline, timeout)
	if err != nil {
		return false, err
	}
	return SupportsCapabilityDiscoveryV2(info), nil
}

// errWritableFileStreamsUnsupported is returned before a writable file request
// is sent to an executor that did not advertise `file_write_streaming`. It
// mirrors Rust's
// `ExecServerError::Protocol("exec-server does not support writable file streams")`
// (Rust #49805 `e7798c9944`).
var errWritableFileStreamsUnsupported = errors.New("exec-server does not support writable file streams")

// SupportsFileWriteStreaming reports whether the executor advertised the
// `file_write_streaming` capability. Rust #54505 (`a45b8ccb01`) extracted this
// probe from the open/write gates so a caller can pick the legacy whole-file
// write before opening anything (codex-rs/exec-server/src/client.rs:971).
func (c *Client) SupportsFileWriteStreaming(ctx context.Context) (bool, error) {
	info, err := c.cachedEnvironmentInfo(ctx)
	if err != nil {
		return false, err
	}
	return info != nil && info.Capabilities.FileWriteStreaming, nil
}

// requireFileWriteStreaming reports whether the executor supports positional
// writes over an open handle. Older executors ignore the fs/open mode and could
// silently return a read-only handle for a writable open, so both
// `FsOpenMode::Replace` opens and block writes are rejected locally.
func (c *Client) requireFileWriteStreaming(ctx context.Context) error {
	supported, err := c.SupportsFileWriteStreaming(ctx)
	if err != nil {
		return err
	}
	if !supported {
		return errWritableFileStreamsUnsupported
	}
	return nil
}

// retireProbedConnection closes the connection the probe ran on and requests
// recovery. failTransport ignores a connection that is no longer current, which
// matches Rust retiring only the connection it probed.
func (c *Client) retireProbedConnection(err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return
	}
	_ = c.failTransport(conn, err)
}

func (c *Client) EnvironmentStatus(ctx context.Context) (*EnvironmentStatus, error) {
	var response EnvironmentStatus
	if err := c.call(ctx, MethodEnvironmentStatus, map[string]any{}, &response); err != nil {
		return nil, err
	}
	if response.Status == "" {
		response.Status = EnvironmentStatusReady
	}
	return &response, nil
}

func (c *Client) DiscoverCapabilityRoots(ctx context.Context, params *CapabilityRootsDiscoverParams) (*CapabilityRootsDiscoverResponse, error) {
	if cached, ok := c.cachedDiscovery(params); ok {
		return cached.response, cached.err
	}
	response, err := c.discoverCapabilityRoots(ctx, params)
	if err != nil && IsRetryableRecoveryError(err) {
		response, err = c.discoverCapabilityRoots(ctx, params)
	}
	c.cacheDiscovery(params, response, err, err != nil && IsRetryableRecoveryError(err))
	return response, err
}

func (c *Client) cachedDiscovery(params *CapabilityRootsDiscoverParams) (cachedDiscoveryEntry, bool) {
	if c == nil {
		return cachedDiscoveryEntry{}, false
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.discoveryCache == nil {
		return cachedDiscoveryEntry{}, false
	}
	return c.discoveryCache.Get(params)
}

func (c *Client) cacheDiscovery(params *CapabilityRootsDiscoverParams, response *CapabilityRootsDiscoverResponse, err error, retryable bool) {
	if c == nil {
		return
	}
	c.cacheMu.Lock()
	if c.discoveryCache == nil {
		c.discoveryCache = NewCapabilityDiscoveryCache()
	}
	c.discoveryCache.Put(params, response, err, retryable)
	c.cacheMu.Unlock()
}

func (c *Client) discoverCapabilityRoots(ctx context.Context, params *CapabilityRootsDiscoverParams) (*CapabilityRootsDiscoverResponse, error) {
	response := CapabilityRootsDiscoverResponse{Roots: []CapabilityRootDiscovery{}}
	if params == nil || len(params.Roots) == 0 {
		return &response, nil
	}
	sandboxes := make([]*FileSystemSandboxContext, 0, len(params.Roots))
	for i := range params.Roots {
		sandboxes = append(sandboxes, params.Roots[i].Sandbox)
	}
	if err := c.validateDiscoveryMXC(ctx, sandboxes); err != nil {
		return nil, err
	}
	normalizedRoots := make([]CapabilityRootDiscoverRequest, len(params.Roots))
	for i := range params.Roots {
		normalizedRoots[i] = params.Roots[i]
		var err error
		normalizedRoots[i].Path, err = normalizeFSPathForWire(params.Roots[i].Path)
		if err != nil {
			return nil, fmt.Errorf("capability root %q path: %w", params.Roots[i].ID, err)
		}
		normalizedRoots[i].Sandbox, err = normalizeFSSandboxForWire(params.Roots[i].Sandbox)
		if err != nil {
			return nil, fmt.Errorf("capability root %q sandbox: %w", params.Roots[i].ID, err)
		}
	}
	for start := 0; start < len(normalizedRoots); start += maxCapabilityDiscoveryRoots {
		end := start + maxCapabilityDiscoveryRoots
		if end > len(normalizedRoots) {
			end = len(normalizedRoots)
		}
		batchParams := CapabilityRootsDiscoverParams{Roots: append([]CapabilityRootDiscoverRequest(nil), normalizedRoots[start:end]...)}
		var batch CapabilityRootsDiscoverResponse
		if err := c.call(ctx, MethodCapabilityRootsDiscover, &batchParams, &batch); err != nil {
			return nil, err
		}
		response.Roots = append(response.Roots, batch.Roots...)
	}
	return &response, nil
}

func (c *Client) DiscoverCapabilities(ctx context.Context, params *CapabilityDiscoveryParams) (*CapabilityDiscoveryResponse, error) {
	return c.DiscoverCapabilityRoots(ctx, params)
}

// DiscoverCapabilitiesV2 queries the executor-owned capability inventory for a
// cwd. Callers should check environment capabilities before invoking it.
func (c *Client) DiscoverCapabilitiesV2(ctx context.Context, params *DiscoverV2CapabilitiesParams) (*DiscoverV2CapabilitiesResponse, error) {
	if c == nil {
		return nil, errors.New("exec-server client is nil")
	}
	if params == nil || strings.TrimSpace(params.CWD) == "" {
		return nil, errors.New("capabilities/discoverV2 cwd is required")
	}
	supported, err := c.SupportsCapabilityDiscoveryV2(ctx)
	if err != nil {
		return nil, err
	}
	if !supported {
		return nil, errors.New("capabilities/discoverV2 is unavailable in this environment session")
	}
	if err := c.validateDiscoveryMXC(ctx, []*FileSystemSandboxContext{params.Sandbox}); err != nil {
		return nil, err
	}
	response, err := c.discoverCapabilitiesV2Once(ctx, params)
	if err != nil && IsRetryableRecoveryError(err) {
		// Preserve the original request while replaying once after a recoverable
		// executor disconnect.
		response, err = c.discoverCapabilitiesV2Once(ctx, params)
	}
	return response, err
}

func (c *Client) discoverCapabilitiesV2Once(ctx context.Context, params *DiscoverV2CapabilitiesParams) (*DiscoverV2CapabilitiesResponse, error) {
	var response DiscoverV2CapabilitiesResponse
	if err := c.call(ctx, MethodCapabilitiesDiscoverV2, params, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) FSReadFile(ctx context.Context, params *FSReadFileParams) (*FSReadFileResponse, error) {
	normalized, err := normalizeFSReadFileParams(params)
	if err != nil {
		return nil, err
	}
	var response FSReadFileResponse
	if err := c.call(ctx, MethodFSReadFile, normalized, &response); err != nil {
		return nil, preparationReadError(err)
	}
	return &response, nil
}

func (c *Client) FSOpen(ctx context.Context, params *FSOpenParams) (*FSOpenResponse, error) {
	if params == nil {
		return nil, errors.New("fs/open params are required")
	}
	// Rust #49805 `e7798c9944`: older executors ignore the mode field and could
	// silently return a read-only handle, so a replacement open requires the
	// file_write_streaming capability; read-only opens still reach the executor.
	if params.Mode == fsOpenModeReplace {
		if err := c.requireFileWriteStreaming(ctx); err != nil {
			return nil, err
		}
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/open path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/open: %w", err)
	}
	var response FSOpenResponse
	if err := c.call(ctx, MethodFSOpen, &normalized, &response); err != nil {
		return nil, preparationReadError(err)
	}
	return &response, nil
}

func (c *Client) FSReadFileStream(ctx context.Context, params *FSReadFileParams) (*FileReadStream, error) {
	if params == nil {
		return nil, errors.New("fs/readFile params are required")
	}
	handleID := strings.ReplaceAll(uuid.NewString(), "-", "")
	opened, err := c.openFileHandle(ctx, &FSOpenParams{HandleID: handleID, Path: params.Path, Sandbox: params.Sandbox})
	if err != nil {
		return nil, err
	}
	return &FileReadStream{client: c, handleID: opened}, nil
}

func (s *FileReadStream) Next(ctx context.Context) ([]byte, bool, error) {
	if s == nil || s.client == nil {
		return nil, true, errors.New("file read stream is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingEOF {
		s.pendingEOF = false
		s.closed = true
		return nil, true, nil
	}
	if s.closed {
		return nil, true, nil
	}
	response, err := s.client.FSReadBlock(ctx, &FSReadBlockParams{
		HandleID: s.handleID,
		Offset:   s.offset,
		Len:      fileReadChunkSize,
	})
	if err != nil {
		s.closed = true
		return nil, true, err
	}
	chunk, err := base64.StdEncoding.DecodeString(response.Chunk)
	if err != nil {
		s.closeLocked(ctx)
		return nil, true, fmt.Errorf("fs/readBlock returned invalid base64 chunk: %w", err)
	}
	if len(chunk) > fileReadChunkSize {
		s.closeLocked(ctx)
		return nil, true, fmt.Errorf("fs/readBlock returned %d bytes, maximum is %d", len(chunk), fileReadChunkSize)
	}
	if response.EOF {
		s.closeLocked(ctx)
		if len(chunk) == 0 {
			return nil, true, nil
		}
		s.pendingEOF = true
		s.closed = false
		return chunk, false, nil
	}
	if len(chunk) == 0 {
		s.closeLocked(ctx)
		return nil, true, errors.New("fs/readBlock returned an empty non-terminal block")
	}
	if uint64(len(chunk)) > ^uint64(0)-s.offset {
		s.closeLocked(ctx)
		return nil, true, fmt.Errorf("fs/readBlock offset overflowed after %d bytes", s.offset)
	}
	s.offset += uint64(len(chunk))
	return chunk, false, nil
}

func (s *FileReadStream) Close(ctx context.Context) error {
	if s == nil || s.client == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed && !s.pendingEOF {
		return nil
	}
	return s.closeLocked(ctx)
}

func (s *FileReadStream) closeLocked(ctx context.Context) error {
	if s.closed && !s.pendingEOF {
		return nil
	}
	s.closed = true
	s.pendingEOF = false
	_, err := s.client.FSClose(ctx, &FSCloseParams{HandleID: s.handleID})
	return err
}

func (c *Client) FSReadBlock(ctx context.Context, params *FSReadBlockParams) (*FSReadBlockResponse, error) {
	var response FSReadBlockResponse
	if err := c.call(ctx, MethodFSReadBlock, params, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// FSWriteBlock writes a positional chunk to a handle opened with
// `mode: "replace"` (Rust #50177).
func (c *Client) FSWriteBlock(ctx context.Context, params *FSWriteBlockParams) (*FSWriteBlockResponse, error) {
	if params == nil {
		return nil, errors.New("fs/writeBlock params are required")
	}
	// Rust #49805 `e7798c9944`: block writes require the executor's
	// file_write_streaming capability, checked before the request is sent.
	if err := c.requireFileWriteStreaming(ctx); err != nil {
		return nil, err
	}
	var response FSWriteBlockResponse
	if err := c.call(ctx, MethodFSWriteBlock, params, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) FSClose(ctx context.Context, params *FSCloseParams) (*FSCloseResponse, error) {
	var response FSCloseResponse
	if err := c.call(ctx, MethodFSClose, params, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// FileWriteChunkSource yields the next block of a streaming replacement. It
// reports ok=false at the end of the stream; every yielded block must be
// nonempty and at most FileWriteChunkSize bytes, exactly like Rust's bounded
// `BoxStream` of `Bytes` (Rust `ExecutorFileSystem::write_file_stream`,
// codex-rs/file-system/src/lib.rs:664, upstream #54505 `a45b8ccb01`).
type FileWriteChunkSource func(ctx context.Context) (block []byte, ok bool, err error)

// errFileStreamOffsetOverflow mirrors the `InvalidData` guard Rust applies
// before every block write (codex-rs/exec-server/src/remote_file_system.rs:473,
// local_file_system.rs:348, upstream #54505 `a45b8ccb01`).
var errFileStreamOffsetOverflow = errors.New("file stream offset overflow")

// ValidateFileWriteBlock reports whether block satisfies the bounded block
// contract a replacement open accepts (`fs/writeBlock`).
func ValidateFileWriteBlock(block []byte) error {
	if len(block) < 1 || len(block) > FileWriteChunkSize {
		return fmt.Errorf("invalid file stream block length %d, want 1..%d", len(block), FileWriteChunkSize)
	}
	return nil
}

// WriteFileStream replaces path from a stream of bounded blocks and returns the
// number of bytes written once the target is closed. Rust's
// `RemoteFileSystem::write_file_stream` (codex-rs/exec-server/src/
// remote_file_system.rs:333, upstream #54505 `a45b8ccb01`):
//
//   - an executor without `file_write_streaming` buffers the whole input and
//     sends one `fs/writeFile`, so an open or block failure can never replay a
//     replacement that already modified the file;
//   - the capability is chosen before anything is opened;
//   - `fs/open` + `fs/writeBlock` + `fs/close` drive a streaming executor, and a
//     failed or cancelled transfer still attempts the close;
//   - in-flight metadata requests are dropped for this path, so a later lookup
//     cannot join a request that predates the replacement.
//
// A failure or a cancellation may leave a truncated or partial target.
func (c *Client) WriteFileStream(ctx context.Context, path string, sandbox *FileSystemSandboxContext, contents FileWriteChunkSource) (int64, error) {
	if c == nil {
		return 0, errors.New("exec server client is nil")
	}
	if contents == nil {
		return 0, errors.New("file write stream source is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	normalized, err := normalizeFSPathForWire(path)
	if err != nil {
		return 0, fmt.Errorf("fs/writeFileStream path: %w", err)
	}
	// Rust's MetadataInvalidation guard clears the in-flight metadata map when
	// the replacement starts and again when it ends, in both the streaming and
	// the legacy path.
	c.clearInFlightMetadataRequests()
	defer c.clearInFlightMetadataRequests()

	streaming, err := c.SupportsFileWriteStreaming(ctx)
	if err != nil {
		return 0, err
	}
	if !streaming {
		return c.bufferAndWriteFile(ctx, normalized, sandbox, contents)
	}

	handleID, err := c.openFileHandle(ctx, &FSOpenParams{
		HandleID: strings.ReplaceAll(uuid.NewString(), "-", ""),
		Path:     normalized,
		Mode:     FSOpenModeReplace,
		Sandbox:  sandbox,
	})
	if err != nil {
		return 0, err
	}
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			c.closeFileHandleAfterFailure(ctx, handleID)
			return 0, err
		}
		block, ok, err := contents(ctx)
		if err != nil {
			c.closeFileHandleAfterFailure(ctx, handleID)
			return 0, err
		}
		if !ok {
			break
		}
		if err := ValidateFileWriteBlock(block); err != nil {
			c.closeFileHandleAfterFailure(ctx, handleID)
			return 0, err
		}
		next := written + int64(len(block))
		if next < written {
			c.closeFileHandleAfterFailure(ctx, handleID)
			return 0, errFileStreamOffsetOverflow
		}
		if _, err := c.FSWriteBlock(ctx, &FSWriteBlockParams{
			HandleID: handleID,
			Offset:   uint64(written),
			Chunk:    base64.StdEncoding.EncodeToString(block),
		}); err != nil {
			c.closeFileHandleAfterFailure(ctx, handleID)
			return 0, err
		}
		written = next
	}
	if _, err := c.FSClose(ctx, &FSCloseParams{HandleID: handleID}); err != nil {
		// A failed close leaves the handle to the connection teardown, exactly
		// like Rust's abandoned FileWriteRegistration.
		return 0, err
	}
	return written, nil
}

// bufferAndWriteFile sends one legacy whole-file write for an executor without
// writable file streams. Every block is validated first, so an invalid stream
// never reaches the executor.
func (c *Client) bufferAndWriteFile(ctx context.Context, path string, sandbox *FileSystemSandboxContext, contents FileWriteChunkSource) (int64, error) {
	var data []byte
	for {
		block, ok, err := contents(ctx)
		if err != nil {
			return 0, err
		}
		if !ok {
			break
		}
		if err := ValidateFileWriteBlock(block); err != nil {
			return 0, err
		}
		if int64(len(data))+int64(len(block)) < int64(len(data)) {
			return 0, errFileStreamOffsetOverflow
		}
		data = append(data, block...)
	}
	if _, err := c.FSWriteFile(ctx, &FSWriteFileParams{
		Path:       path,
		DataBase64: base64.StdEncoding.EncodeToString(data),
		Sandbox:    sandbox,
	}); err != nil {
		return 0, err
	}
	return int64(len(data)), nil
}

// pendingFileOpenSlots reports this client's pending-open budget, mirroring
// Rust #66615's per-client `file_open_slots`: remote reads and replacements
// share one limit so a stalled open leaves RPC capacity for other work.
func (c *Client) pendingFileOpenSlots() chan struct{} {
	c.fileOpenSlotsOnce.Do(func() {
		if c.fileOpenSlots == nil {
			c.fileOpenSlots = make(chan struct{}, maxOpenFiles)
		}
	})
	return c.fileOpenSlots
}

// acquireFileOpenSlot waits for one pending-open slot. Waiting is cancellable,
// so an open the caller abandons here is never dispatched later, which matters
// most for a replacement that would still truncate the file.
func (c *Client) acquireFileOpenSlot(ctx context.Context) error {
	select {
	case c.pendingFileOpenSlots() <- struct{}{}:
		return nil
	case <-c.done:
		return errors.New("exec server client is closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// releaseFileOpenSlot returns one pending-open slot.
func (c *Client) releaseFileOpenSlot() {
	<-c.pendingFileOpenSlots()
}

type fileOpenResult struct {
	response *FSOpenResponse
	err      error
}

// openFileHandle dispatches one `fs/open` through the bounded, cancellable path
// and returns the handle the executor created. Rust #66615 keeps the open alive
// after the caller stops waiting, so the slot stays held until that open
// resolves and any handle it produced is closed first.
func (c *Client) openFileHandle(ctx context.Context, params *FSOpenParams) (string, error) {
	if c == nil {
		return "", errors.New("exec server client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.acquireFileOpenSlot(ctx); err != nil {
		return "", err
	}
	completed := make(chan fileOpenResult, 1)
	// The request context outlives the caller: an open that already reached the
	// executor must produce a handle this client can close.
	openCtx := context.WithoutCancel(ctx)
	go func() {
		response, err := c.FSOpen(openCtx, params)
		completed <- fileOpenResult{response: response, err: err}
	}()
	select {
	case <-ctx.Done():
		go func() {
			result := <-completed
			if result.err == nil && result.response != nil && result.response.HandleID != "" {
				c.closeFileHandleAfterFailure(ctx, result.response.HandleID)
			}
			c.releaseFileOpenSlot()
		}()
		return "", ctx.Err()
	case result := <-completed:
		c.releaseFileOpenSlot()
		if result.err != nil {
			return "", result.err
		}
		if result.response == nil {
			return "", errors.New("fs/open returned no handle")
		}
		return result.response.HandleID, nil
	}
}

// closeFileHandleAfterFailure gives a failed transfer one best-effort close on a
// context that outlives the caller's, mirroring Rust's FileWriteRegistration
// drop, which spawns the close after the transfer is gone.
func (c *Client) closeFileHandleAfterFailure(ctx context.Context, handleID string) {
	if handleID == "" {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, _ = c.FSClose(closeCtx, &FSCloseParams{HandleID: handleID})
}

func (c *Client) FSWriteFile(ctx context.Context, params *FSWriteFileParams) (*FSWriteFileResponse, error) {
	if params == nil {
		return nil, errors.New("fs/writeFile params are required")
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/writeFile path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/writeFile: %w", err)
	}
	var response FSWriteFileResponse
	err = c.call(ctx, MethodFSWriteFile, &normalized, &response)
	c.clearInFlightMetadataRequests()
	if err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) FSCreateDirectory(ctx context.Context, params *FSCreateDirectoryParams) (*FSCreateDirectoryResponse, error) {
	if params == nil {
		return nil, errors.New("fs/createDirectory params are required")
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/createDirectory path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/createDirectory: %w", err)
	}
	var response FSCreateDirectoryResponse
	err = c.call(ctx, MethodFSCreateDirectory, &normalized, &response)
	c.clearInFlightMetadataRequests()
	if err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) FSGetMetadata(ctx context.Context, params *FSGetMetadataParams) (*FSGetMetadataResponse, error) {
	if params == nil {
		return nil, errors.New("fs/getMetadata params are required")
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/getMetadata path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/getMetadata: %w", err)
	}
	if normalized.Sandbox != nil {
		return c.fsGetMetadataUncoalesced(ctx, &normalized)
	}
	return c.fsGetMetadataCoalesced(ctx, &normalized)
}

// SupportsMetadataBatch reports whether the executor advertised ordered
// per-path metadata results in one request (Rust #63266
// ExecServerClient::supports_metadata_batch).
func (c *Client) SupportsMetadataBatch(ctx context.Context) (bool, error) {
	info, err := c.cachedEnvironmentInfo(ctx)
	if err != nil {
		return false, err
	}
	return info != nil && info.Capabilities.FSMetadataBatch, nil
}

// FSGetMetadataBatch resolves one metadata result per path in a single
// request. Results keep the request order and each entry carries its own
// error (Rust ExecServerClient::fs_get_metadata_batch).
func (c *Client) FSGetMetadataBatch(ctx context.Context, params *FSGetMetadataBatchParams) (*FSGetMetadataBatchResponse, error) {
	if params == nil {
		return nil, errors.New("fs/getMetadataBatch params are required")
	}
	normalized := FSGetMetadataBatchParams{FollowSymlinks: params.FollowSymlinks}
	normalized.Paths = make([]string, 0, len(params.Paths))
	for _, raw := range params.Paths {
		path, err := normalizeFSPathForWire(raw)
		if err != nil {
			return nil, fmt.Errorf("fs/getMetadataBatch path: %w", err)
		}
		normalized.Paths = append(normalized.Paths, path)
	}
	sandbox, err := normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/getMetadataBatch: %w", err)
	}
	normalized.Sandbox = sandbox
	if len(normalized.Paths) == 0 {
		return &FSGetMetadataBatchResponse{}, nil
	}
	var response FSGetMetadataBatchResponse
	if err := c.call(ctx, MethodFSGetMetadataBatch, &normalized, &response); err != nil {
		return nil, err
	}
	if len(response.Results) != len(normalized.Paths) {
		return nil, errors.New("fs/getMetadataBatch returned a mismatched result count")
	}
	return &response, nil
}

// WatchMissing registers an unsandboxed observation over the executor's own
// filesystem (Rust #57598). When the executor acknowledges coverage, the
// returned channel closes on the first relevant change, connection loss or
// supersession. An unsupported executor returns a nil channel.
func (c *Client) WatchMissing(ctx context.Context, params *FSWatchMissingParams) (*FSWatchMissingResponse, <-chan struct{}, error) {
	if params == nil {
		return nil, nil, errors.New("fs/watchMissing params are required")
	}
	normalized := FSWatchMissingParams{WatchID: params.WatchID, Missing: make([]string, 0, len(params.Missing))}
	for _, raw := range params.Missing {
		path, err := normalizeFSPathForWire(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("fs/watchMissing missing path: %w", err)
		}
		normalized.Missing = append(normalized.Missing, path)
	}
	if params.Present != nil {
		path, err := normalizeFSPathForWire(*params.Present)
		if err != nil {
			return nil, nil, fmt.Errorf("fs/watchMissing present path: %w", err)
		}
		normalized.Present = &path
	}
	changed := make(chan struct{})
	c.mu.Lock()
	if c.missingWatches == nil {
		c.missingWatches = map[uint64]chan struct{}{}
	}
	previous := c.missingWatches[normalized.WatchID]
	c.missingWatches[normalized.WatchID] = changed
	c.mu.Unlock()
	if previous != nil {
		close(previous)
	}
	var response FSWatchMissingResponse
	if err := c.call(ctx, MethodFSWatchMissing, &normalized, &response); err != nil {
		c.forgetMissingWatch(normalized.WatchID, changed)
		return nil, nil, fmt.Errorf("fs/watchMissing: %w", err)
	}
	if !response.Watching {
		c.forgetMissingWatch(normalized.WatchID, changed)
		return &response, nil, nil
	}
	return &response, changed, nil
}

func (c *Client) forgetMissingWatch(watchID uint64, changed chan struct{}) {
	c.mu.Lock()
	registered := c.missingWatches[watchID]
	if registered == changed {
		delete(c.missingWatches, watchID)
	}
	c.mu.Unlock()
	if registered == changed {
		close(changed)
	}
}

// invalidateMissingWatches completes every registered observation. Connection
// loss invalidates coverage because the executor connection that verified it is
// gone (Rust #57598).
func (c *Client) invalidateMissingWatches() {
	c.mu.Lock()
	watches := c.missingWatches
	c.missingWatches = nil
	c.mu.Unlock()
	for _, changed := range watches {
		close(changed)
	}
}

func (c *Client) fsGetMetadataCoalesced(ctx context.Context, params *FSGetMetadataParams) (*FSGetMetadataResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		c.metadataMu.Lock()
		if c.metadata == nil {
			c.metadata = make(map[string]*inFlightMetadataRequest)
		}
		request := c.metadata[params.Path]
		owner := request == nil
		if owner {
			request = &inFlightMetadataRequest{done: make(chan struct{})}
			c.metadata[params.Path] = request
		}
		c.metadataMu.Unlock()

		if owner {
			response, err := c.fsGetMetadataUncoalesced(ctx, params)
			c.metadataMu.Lock()
			if c.metadata[params.Path] == request {
				delete(c.metadata, params.Path)
			}
			if err != nil && ctx.Err() != nil {
				request.abandoned = true
			} else {
				request.response = response
				request.err = err
			}
			close(request.done)
			c.metadataMu.Unlock()
			return response, err
		}

		select {
		case <-request.done:
			if request.abandoned {
				continue
			}
			if request.response == nil {
				return nil, request.err
			}
			response := *request.response
			return &response, request.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *Client) fsGetMetadataUncoalesced(ctx context.Context, params *FSGetMetadataParams) (*FSGetMetadataResponse, error) {
	var response FSGetMetadataResponse
	if err := c.call(ctx, MethodFSGetMetadata, params, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) clearInFlightMetadataRequests() {
	if c == nil {
		return
	}
	c.metadataMu.Lock()
	clear(c.metadata)
	c.metadataMu.Unlock()
}

func (c *Client) FSCanonicalize(ctx context.Context, params *FSCanonicalizeParams) (*FSCanonicalizeResponse, error) {
	if params == nil {
		return nil, errors.New("fs/canonicalize params are required")
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/canonicalize path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/canonicalize: %w", err)
	}
	var response FSCanonicalizeResponse
	if err := c.call(ctx, MethodFSCanonicalize, &normalized, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) FSReadDirectory(ctx context.Context, params *FSReadDirectoryParams) (*FSReadDirectoryResponse, error) {
	if params == nil {
		return nil, errors.New("fs/readDirectory params are required")
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/readDirectory path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/readDirectory: %w", err)
	}
	var response FSReadDirectoryResponse
	if err := c.call(ctx, MethodFSReadDirectory, &normalized, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) FSWalk(ctx context.Context, params *FSWalkParams) (*FSWalkResponse, error) {
	if params == nil {
		return nil, errors.New("fs/walk params are required")
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/walk path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/walk: %w", err)
	}
	var response FSWalkResponse
	if err := c.call(ctx, MethodFSWalk, &normalized, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) FSRemove(ctx context.Context, params *FSRemoveParams) (*FSRemoveResponse, error) {
	if params == nil {
		return nil, errors.New("fs/remove params are required")
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/remove path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/remove: %w", err)
	}
	var response FSRemoveResponse
	err = c.call(ctx, MethodFSRemove, &normalized, &response)
	c.clearInFlightMetadataRequests()
	if err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *Client) FSCopy(ctx context.Context, params *FSCopyParams) (*FSCopyResponse, error) {
	if params == nil {
		return nil, errors.New("fs/copy params are required")
	}
	normalized := *params
	sourcePath, err := normalizeFSPathForWire(params.SourcePath)
	if err != nil {
		return nil, fmt.Errorf("fs/copy sourcePath: %w", err)
	}
	destinationPath, err := normalizeFSPathForWire(params.DestinationPath)
	if err != nil {
		return nil, fmt.Errorf("fs/copy destinationPath: %w", err)
	}
	normalized.SourcePath = sourcePath
	normalized.DestinationPath = destinationPath
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/copy: %w", err)
	}
	var response FSCopyResponse
	err = c.call(ctx, MethodFSCopy, &normalized, &response)
	c.clearInFlightMetadataRequests()
	if err != nil {
		return nil, err
	}
	return &response, nil
}

func normalizeFSReadFileParams(params *FSReadFileParams) (*FSReadFileParams, error) {
	if params == nil {
		return nil, errors.New("fs/readFile params are required")
	}
	normalized := *params
	path, err := normalizeFSPathForWire(params.Path)
	if err != nil {
		return nil, fmt.Errorf("fs/readFile path: %w", err)
	}
	normalized.Path = path
	normalized.Sandbox, err = normalizeFSSandboxForWire(params.Sandbox)
	if err != nil {
		return nil, fmt.Errorf("fs/readFile: %w", err)
	}
	return &normalized, nil
}

func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	var err error
	if conn != nil {
		err = conn.Close()
	}
	if c.cleanup != nil {
		c.recoverMu.Lock()
		c.cleanup()
		c.recoverMu.Unlock()
	}
	c.invalidateMissingWatches()
	c.failTerminal(errors.New("exec-server client is closed"))
	return err
}

// RetireConnection permanently retires this client's environment connection.
// Go exposes the connected client directly rather than Rust's lazy Environment
// wrapper, so terminal retirement is the same operation as closing the client:
// no later call may reconnect or publish a replacement transport.
func (c *Client) RetireConnection() error {
	return c.Close()
}

func (c *Client) call(ctx context.Context, method string, params any, target any) error {
	// Record before local admission so rejected, cancelled, timed-out, and
	// transport-failed RPCs still count as attempts (Rust #42883).
	recordClientRequest(method)
	if c == nil {
		return errors.New("exec-server client is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureConnected(ctx); err != nil {
		return err
	}
	id, responseCh, err := c.reserveCall()
	if err != nil {
		return err
	}
	request := clientRequestEnvelope(id, method, params, traceContextFromContext(ctx))
	data, err := json.Marshal(request)
	if err != nil {
		c.cancelCall(id)
		return err
	}
	if err := c.write(ctx, data); err != nil {
		c.cancelCall(id)
		return err
	}
	emitExecServerTraceEvent(ctx, execServerRequestEnqueuedEvent, map[string]string{
		"rpc.method": method,
	})
	var result RpcCompletion
	select {
	case result = <-responseCh:
	case <-ctx.Done():
		c.cancelCall(id)
		return ctx.Err()
	case <-c.done:
		select {
		case result = <-responseCh:
		default:
			return errors.New("exec-server client is closed")
		}
	}
	result.recordReceipt(ctx, method)
	if result.err != nil {
		return result.err
	}
	response := result.response
	if response.Error != nil {
		// The typed error keeps the previous message formatting while exposing the
		// server's code, so callers can classify filesystem outcomes (Rust maps
		// io::ErrorKind::NotFound through the same way).
		return &rpcServerError{Method: method, Code: response.Error.Code, Message: response.Error.Message}
	}
	if target == nil || len(response.Result) == 0 || string(response.Result) == "null" {
		return nil
	}
	return json.Unmarshal(response.Result, target)
}

// recordClientRequest mirrors Rust's exec-server client_telemetry
// record_client_request. Notifications and responses never enter this path.
func recordClientRequest(method string) {
	metrics.Counter(metrics.ExecServerClientRequestCountMetric, 1, map[string]string{"method": method})
}

func (c *Client) callWithTimeoutRecovery(ctx context.Context, method string, params any, target any, timeout time.Duration) error {
	if c == nil {
		return errors.New("exec-server client is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	err := c.call(callCtx, method, params, target)
	cancel()
	if err == nil || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	timeoutErr := &RPCTimedOutError{Method: method, Timeout: timeout}
	if !c.reconnectDisabled {
		c.retireProbedConnection(timeoutErr)
	}
	return timeoutErr
}

// callWithDeferredTimeoutRecovery issues the call right away and only starts
// counting timeout once start is closed, so work that overlaps a slow host setup
// keeps its full budget (Rust #65343 `mcp_discovery_with_timeout`).
func (c *Client) callWithDeferredTimeoutRecovery(ctx context.Context, method string, params any, target any, start <-chan struct{}, timeout time.Duration) error {
	if c == nil {
		return errors.New("exec-server client is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	fired := make(chan struct{})
	go func() {
		if start != nil {
			select {
			case <-start:
			case <-callCtx.Done():
				return
			}
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-callCtx.Done():
		case <-timer.C:
			close(fired)
			cancel()
		}
	}()
	err := c.call(callCtx, method, params, target)
	select {
	case <-fired:
		if ctx.Err() != nil {
			return err
		}
		timeoutErr := &RPCTimedOutError{Method: method, Timeout: timeout}
		if !c.reconnectDisabled {
			c.retireProbedConnection(timeoutErr)
		}
		return timeoutErr
	default:
		return err
	}
}

// clientRequestEnvelope builds the JSON-RPC envelope for an outbound
// exec-server request, carrying the active trace context so the server can
// continue the client's trace (Rust #39098 trace-parent propagation).
func clientRequestEnvelope(id int64, method string, params any, trace TraceContext) map[string]any {
	envelope := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	if !trace.IsZero() {
		envelope["traceContext"] = trace
	}
	return envelope
}

func (c *Client) notify(ctx context.Context, method string, params any) error {
	if c == nil {
		return errors.New("exec-server client is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureConnected(ctx); err != nil {
		return err
	}
	request := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	return c.write(ctx, data)
}

func (c *Client) ensureConnected(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("exec-server client is closed")
	}
	connected := c.conn != nil
	c.mu.Unlock()
	if connected {
		return nil
	}
	return c.recoverConnection(ctx)
}

func (c *Client) recoverConnection(ctx context.Context) error {
	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()
	if c.reconnectDisabled {
		// Rust's ExecServerClient::recover fails the connection when no
		// reconnect strategy is registered (stdio transports have none).
		return errors.New("exec-server transport disconnected")
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("exec-server client is closed")
	}
	if c.conn != nil {
		c.mu.Unlock()
		return nil
	}
	sessionID := c.sessionID
	opener := c.open
	pinnedExecutorKey := c.executorPublicKey
	c.mu.Unlock()
	if opener == nil {
		return errors.New("exec-server client has no reconnect strategy")
	}

	recoveryCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > clientRecoveryTimeout {
		recoveryCtx, cancel = context.WithTimeout(ctx, clientRecoveryTimeout)
		defer cancel()
	}
	var lastErr error
	registryRetryAttempt := 0
	for {
		conn, initialized, metadata, err := opener(recoveryCtx, sessionID, c.handleNotification, &registryRetryAttempt)
		if err == nil && initialized.SessionID != sessionID {
			_ = conn.CloseNow()
			err = fmt.Errorf("exec-server initialized an unexpected session %s", initialized.SessionID)
		}
		if err == nil && pinnedExecutorKey != nil {
			// Registration renewal is allowed, but the session belongs to the
			// executor's original Noise identity (Rust #46555). A stale
			// registry lookup must not move running processes to another
			// executor.
			if metadata.executorPublicKey == nil || *metadata.executorPublicKey != *pinnedExecutorKey {
				_ = conn.CloseNow()
				return errors.New("exec-server session recovery failed: executor key changed during session recovery")
			}
		}
		if err == nil {
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				_ = conn.CloseNow()
				return errors.New("exec-server client is closed")
			}
			if c.conn != nil {
				c.mu.Unlock()
				_ = conn.CloseNow()
				return nil
			}
			c.conn = conn
			c.executorRegistrationID = strings.TrimSpace(metadata.executorRegistrationID)
			c.mu.Unlock()
			c.setInitializeBinaryCapability(conn, initialized)
			// Observations verified on the lost connection are no longer covered
			// until the client re-registers them (Rust #57598).
			c.invalidateMissingWatches()
			go c.readLoop(conn)
			return nil
		}
		lastErr = err
		var waited *busyResumeWaitedError
		if errors.As(err, &waited) {
			continue
		}
		timer := time.NewTimer(clientRecoveryRetry)
		select {
		case <-recoveryCtx.Done():
			timer.Stop()
			if lastErr != nil {
				return fmt.Errorf("exec-server session recovery failed: %w", lastErr)
			}
			return recoveryCtx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) reserveCall() (int64, chan RpcCompletion, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.done:
		return 0, nil, errors.New("exec-server client is closed")
	default:
	}
	id := c.nextID
	c.nextID++
	responseCh := make(chan RpcCompletion, 1)
	c.pending[id] = responseCh
	return id, responseCh, nil
}

func (c *Client) cancelCall(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Client) write(ctx context.Context, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	conn := c.conn
	closed := c.closed
	c.mu.Unlock()
	if closed || conn == nil {
		return errors.New("exec-server client is disconnected")
	}
	if err := conn.Write(ctx, data); err != nil {
		return c.failTransport(conn, err)
	}
	return nil
}

func (c *Client) readLoop(conn clientConnection) {
	connectionDone := make(chan struct{})
	defer close(connectionDone)
	for {
		var data []byte
		if binaryConn, ok := conn.(clientBinaryFrameConnection); ok {
			frame, frameErr := binaryConn.readClientInboundFrame(context.Background())
			if frameErr != nil {
				_ = c.failTransport(conn, frameErr)
				return
			}
			if frame.binary != nil {
				c.deliverBinaryFrame(frame.binary)
				continue
			}
			data = frame.message
		} else {
			var err error
			data, err = conn.Read(context.Background())
			if err != nil {
				_ = c.failTransport(conn, err)
				return
			}
		}
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			_ = c.failTransport(conn, err)
			return
		}
		if envelope.Method != "" {
			if len(envelope.ID) == 0 {
				if err := c.handleNotification(envelope.Method, envelope.Params); err != nil {
					_ = c.failTransport(conn, err)
					return
				}
				continue
			}
			id, ok := clientResponseID(envelope.ID)
			if !ok || id < 0 {
				_ = c.failTransport(conn, errors.New("exec-server sent an invalid request ID"))
				return
			}
			if !c.admitInboundRequest(id) {
				_ = c.failTransport(conn, errors.New("exec-server reused an in-flight request ID"))
				return
			}
			select {
			case c.inboundSlots <- struct{}{}:
				go c.handleInboundRequest(conn, connectionDone, id, envelope.Method, envelope.Params)
			default:
				c.releaseInboundRequest(id, false)
				go c.respondInboundResult(conn, id, &NetworkPolicyRequestResponse{Decision: DenyNetworkPolicyDecision(NetworkPolicyDenialReason)})
			}
			continue
		}
		id, ok := clientResponseID(envelope.ID)
		if !ok {
			continue
		}
		var response clientResponse
		if err := json.Unmarshal(data, &response); err != nil {
			_ = c.failTransport(conn, err)
			return
		}
		c.mu.Lock()
		responseCh := c.pending[id]
		delete(c.pending, id)
		receiver := c.binaryPending[id]
		if receiver != nil {
			delete(c.binaryPending, id)
		}
		c.mu.Unlock()
		if receiver != nil {
			receiver.complete(RpcCompletion{response: response, completedAt: time.Now()})
		} else if responseCh != nil {
			responseCh <- RpcCompletion{response: response, completedAt: time.Now()}
		}
	}
}

func (c *Client) admitInboundRequest(id int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.inboundIDs[id]; exists {
		return false
	}
	c.inboundIDs[id] = struct{}{}
	return true
}

func (c *Client) releaseInboundRequest(id int64, releaseSlot bool) {
	c.mu.Lock()
	delete(c.inboundIDs, id)
	c.mu.Unlock()
	if releaseSlot {
		<-c.inboundSlots
	}
}

func (c *Client) handleInboundRequest(conn clientConnection, connectionDone <-chan struct{}, id int64, method string, raw json.RawMessage) {
	defer c.releaseInboundRequest(id, true)
	if method != MethodNetworkPolicyRequest {
		c.respondInboundError(conn, id, -32601, fmt.Sprintf("exec-server client does not implement `%s` yet", method))
		return
	}
	var params NetworkPolicyRequestParams
	if err := json.Unmarshal(raw, &params); err != nil || !validExecServerNetworkProtocol(params.Request.Protocol) {
		c.respondInboundError(conn, id, -32602, "invalid network policy request params")
		return
	}
	validProcess := params.ProcessID != "" && len(params.ProcessID) <= MaxNetworkPolicyProcessIDBytes
	validHost := params.Request.Host != "" && len(params.Request.Host) <= MaxNetworkPolicyHostBytes && !containsControlOrWhitespace(params.Request.Host) && params.Request.Port != 0
	c.mu.Lock()
	session := c.sessions[params.ProcessID]
	c.mu.Unlock()
	var controller *networkPolicyDecisionController
	var processDone <-chan struct{}
	if validProcess && validHost && session != nil {
		controller, processDone = session.networkPolicySnapshot()
	}
	decision := network.DenyProxyDecision(NetworkPolicyDenialReason)
	if controller != nil && controller.decider != nil && processDone != nil {
		decisionCh := make(chan network.ProxyDecision, 1)
		requestCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { decisionCh <- controller.decider.Decide(requestCtx, params.Request.ProxyRequest("")) }()
		timer := time.NewTimer(controller.timeout)
		defer timer.Stop()
		select {
		case <-connectionDone:
			return
		case <-processDone:
		case <-timer.C:
		case decision = <-decisionCh:
		}
	}
	if session != nil {
		c.mu.Lock()
		current := c.sessions[params.ProcessID]
		c.mu.Unlock()
		if current != session {
			return
		}
	}
	c.respondInboundResult(conn, id, &NetworkPolicyRequestResponse{Decision: execServerDecisionFromProxy(decision)})
}

func validExecServerNetworkProtocol(protocol ExecServerNetworkProtocol) bool {
	switch protocol {
	case NetworkProtocolHTTP, NetworkProtocolHTTPSConnect, NetworkProtocolSOCKS5TCP, NetworkProtocolSOCKS5UDP:
		return true
	default:
		return false
	}
}

func execServerDecisionFromProxy(decision network.ProxyDecision) ExecServerNetworkPolicyDecision {
	if decision.Allow {
		return AllowNetworkPolicyDecision()
	}
	reason := decision.Reason
	if reason == "" || len(reason) > MaxNetworkPolicyReasonBytes || containsControl(reason) {
		reason = NetworkPolicyDenialReason
	}
	if decision.Decision == network.ProxyPolicyDecisionAsk {
		return AskNetworkPolicyDecision(reason)
	}
	return DenyNetworkPolicyDecision(reason)
}

func (c *Client) respondInboundResult(conn clientConnection, id int64, result any) {
	c.respondInbound(conn, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (c *Client) respondInboundError(conn clientConnection, id int64, code int, message string) {
	c.respondInbound(conn, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

func (c *Client) respondInbound(conn clientConnection, response any) {
	data, err := json.Marshal(response)
	if err != nil {
		return
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	current := c.conn
	closed := c.closed
	c.mu.Unlock()
	if closed || current != conn {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := conn.Write(ctx, data); err != nil {
		_ = c.failTransport(conn, err)
	}
}

func (c *Client) handleNotification(method string, raw json.RawMessage) error {
	var event ProcessEvent
	switch method {
	case MethodProcessOutput:
		if err := requireNotificationFields(raw, "processId", "seq", "stream", "chunk"); err != nil {
			return err
		}
		var params ProcessOutputNotification
		if err := json.Unmarshal(raw, &params); err != nil {
			return err
		}
		if params.Stream != "stdout" && params.Stream != "stderr" && params.Stream != "pty" {
			return fmt.Errorf("invalid process output stream %q", params.Stream)
		}
		if _, err := base64.StdEncoding.DecodeString(params.Chunk); err != nil {
			return fmt.Errorf("invalid process output chunk: %w", err)
		}
		event = ProcessEvent{Kind: ProcessEventOutput, ProcessID: params.ProcessID, Seq: params.Seq, Stream: params.Stream, Chunk: params.Chunk}
	case MethodProcessExited:
		if err := requireNotificationFields(raw, "processId", "seq", "exitCode"); err != nil {
			return err
		}
		var params ProcessExitedNotification
		if err := json.Unmarshal(raw, &params); err != nil {
			return err
		}
		event = ProcessEvent{Kind: ProcessEventExited, ProcessID: params.ProcessID, Seq: params.Seq, ExitCode: params.ExitCode, SandboxDenied: params.SandboxDenied}
	case MethodProcessClosed:
		if err := requireNotificationFields(raw, "processId", "seq"); err != nil {
			return err
		}
		var params ProcessClosedNotification
		if err := json.Unmarshal(raw, &params); err != nil {
			return err
		}
		event = ProcessEvent{Kind: ProcessEventClosed, ProcessID: params.ProcessID, Seq: params.Seq}
	case MethodHTTPRequestBodyDelta:
		if err := requireNotificationFields(raw, "requestId", "seq", "deltaBase64"); err != nil {
			return err
		}
		var params HTTPRequestBodyDeltaNotification
		if err := json.Unmarshal(raw, &params); err != nil {
			return err
		}
		if _, err := base64.StdEncoding.DecodeString(params.DeltaBase64); err != nil {
			return fmt.Errorf("invalid http response body delta: %w", err)
		}
		c.mu.Lock()
		stream := c.httpStreams[params.RequestID]
		c.mu.Unlock()
		if stream != nil {
			stream.publish(params)
			if params.Done || params.Error != nil {
				stream.removeRoute()
			}
		}
		return nil
	case MethodNetworkPolicyDecision:
		var params NetworkPolicyDecisionNotification
		if err := json.Unmarshal(raw, &params); err != nil {
			return err
		}
		if !params.Validate() {
			return fmt.Errorf("invalid network policy decision notification")
		}
		c.mu.Lock()
		session := c.sessions[params.ProcessID]
		c.mu.Unlock()
		if session == nil {
			return nil
		}
		audit := session.networkPolicyAuditSnapshot()
		if audit == nil {
			return nil
		}
		emitNetworkPolicyDecisionAudit(params, audit)
		return nil
	case MethodFSMissingChanged:
		if err := requireNotificationFields(raw, "watchId"); err != nil {
			return err
		}
		var params FSMissingChangedNotification
		if err := json.Unmarshal(raw, &params); err != nil {
			return err
		}
		c.mu.Lock()
		changed := c.missingWatches[params.WatchID]
		if changed != nil {
			delete(c.missingWatches, params.WatchID)
		}
		c.mu.Unlock()
		if changed != nil {
			close(changed)
		}
		return nil
	default:
		return nil
	}
	c.mu.Lock()
	session := c.sessions[event.ProcessID]
	c.mu.Unlock()
	if session != nil {
		session.publishOrdered(event)
	}
	return nil
}

func emitNetworkPolicyDecisionAudit(decision NetworkPolicyDecisionNotification, audit *networkPolicyAuditContext) {
	if audit == nil {
		return
	}
	method := "none"
	if decision.Method != nil {
		method = *decision.Method
	}
	client := "unknown"
	if decision.Client != nil {
		client = *decision.Client
	}
	metadata := audit.metadata
	// Rust 899d1715c8 (#38800): forwarded network policy decisions are audit
	// telemetry. The codex_otel.log_only target keeps them available to OTEL
	// log export while the state log DB handler excludes them from persistent
	// logs (state/persistSlogRecord).
	slog.Info("codex.network_proxy.policy_decision",
		"target", "codex_otel.log_only",
		"event.name", "codex.network_proxy.policy_decision",
		"event.timestamp", decision.Timestamp,
		"conversation.id", metadata.ConversationID,
		"app.version", metadata.AppVersion,
		"auth_mode", metadata.AuthMode,
		"originator", metadata.Originator,
		"user.account_id", metadata.UserAccountID,
		"user.email", metadata.UserEmail,
		"terminal.type", metadata.TerminalType,
		"model", metadata.Model,
		"slug", metadata.Slug,
		"execution.id", audit.executionID,
		"network.policy.scope", decision.Scope,
		"network.policy.decision", decision.Decision,
		"network.policy.source", decision.Source,
		"network.policy.reason", decision.Reason,
		"network.policy.override", decision.PolicyOverride,
		"network.transport.protocol", string(decision.Protocol),
		"server.address", decision.Host,
		"server.port", decision.Port,
		"http.request.method", method,
		"client.address", client,
	)
}

func requireNotificationFields(raw json.RawMessage, fields ...string) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return err
	}
	for _, field := range fields {
		value, ok := object[field]
		if !ok || len(value) == 0 || string(value) == "null" {
			return fmt.Errorf("process notification is missing required field %s", field)
		}
	}
	return nil
}

func (s *clientProcessSession) publishOrdered(event ProcessEvent) {
	s.mu.Lock()
	if s.closed || event.Seq <= s.lastPublished {
		s.mu.Unlock()
		return
	}
	s.pending[event.Seq] = event
	ready := make([]ProcessEvent, 0, 1)
	for {
		next := s.lastPublished + 1
		event, ok := s.pending[next]
		if !ok {
			break
		}
		delete(s.pending, next)
		s.lastPublished = next
		ready = append(ready, event)
		if event.Kind == ProcessEventClosed {
			s.closed = true
			break
		}
	}
	subscription := s.subscription
	s.mu.Unlock()
	for _, event := range ready {
		subscription.publish(event)
	}
}

func (c *Client) failTransport(conn clientConnection, err error) error {
	if err == nil {
		err = errors.New("exec-server transport disconnected")
	}
	transportErr := &clientTransportError{err: err}
	c.mu.Lock()
	if c.conn != conn {
		c.mu.Unlock()
		return transportErr
	}
	c.conn = nil
	c.checkedBinaryFileRead = false
	pending := c.pending
	c.pending = map[int64]chan RpcCompletion{}
	httpStreams := c.httpStreams
	c.httpStreams = map[string]*HTTPBodyStream{}
	binaryPending := c.binaryPending
	c.binaryPending = map[int64]*binaryResponseReceiver{}
	c.mu.Unlock()
	_ = conn.CloseNow()
	failClientInFlight(pending, nil, httpStreams, transportErr)
	for _, receiver := range binaryPending {
		receiver.fail(transportErr)
	}
	go func() {
		startedAt := time.Now()
		attachCtx, cancelAttach := context.WithDeadline(
			context.Background(),
			startedAt.Add(clientRecoveryTimeout-clientRecoveryReplayReserve),
		)
		recoveryErr := c.recoverConnection(attachCtx)
		cancelAttach()
		if recoveryErr != nil {
			c.failProcessSessions(recoveryErr)
			return
		}
		replayCtx, cancelReplay := context.WithDeadline(
			context.Background(),
			startedAt.Add(clientRecoveryTimeout),
		)
		defer cancelReplay()
		c.recoverProcessSessions(replayCtx)
	}()
	return transportErr
}

func (c *Client) failTerminal(err error) {
	if err == nil {
		err = errors.New("exec-server client is closed")
	}
	c.closeOnce.Do(func() {
		c.mu.Lock()
		pending, sessions, httpStreams := c.takeInFlightLocked()
		binaryPending := c.binaryPending
		c.binaryPending = map[int64]*binaryResponseReceiver{}
		c.checkedBinaryFileRead = false
		close(c.done)
		c.mu.Unlock()
		failClientInFlight(pending, sessions, httpStreams, err)
		for _, receiver := range binaryPending {
			receiver.fail(err)
		}
	})
}

func (c *Client) takeInFlightLocked() (map[int64]chan RpcCompletion, map[string]*clientProcessSession, map[string]*HTTPBodyStream) {
	pending := c.pending
	c.pending = map[int64]chan RpcCompletion{}
	sessions := c.sessions
	c.sessions = map[string]*clientProcessSession{}
	httpStreams := c.httpStreams
	c.httpStreams = map[string]*HTTPBodyStream{}
	return pending, sessions, httpStreams
}

func failClientInFlight(
	pending map[int64]chan RpcCompletion,
	sessions map[string]*clientProcessSession,
	httpStreams map[string]*HTTPBodyStream,
	err error,
) {
	for _, responseCh := range pending {
		responseCh <- RpcCompletion{err: err}
	}
	for _, session := range sessions {
		if session != nil && session.subscription != nil {
			session.cancelNetworkPolicy()
			session.subscription.close(err)
		}
	}
	for _, stream := range httpStreams {
		if stream != nil {
			stream.fail(err)
		}
	}
}

func (c *Client) recoverProcessSessions(ctx context.Context) {
	c.mu.Lock()
	sessions := make(map[string]*clientProcessSession, len(c.sessions))
	for processID, session := range c.sessions {
		sessions[processID] = session
	}
	c.mu.Unlock()
	for processID, session := range sessions {
		session.mu.Lock()
		after := session.lastPublished
		closed := session.closed
		session.mu.Unlock()
		if closed {
			continue
		}
		response, err := c.Read(ctx, &ReadParams{ProcessID: processID, AfterSeq: &after})
		if err != nil {
			c.failProcessSession(processID, session, err)
			continue
		}
		if !publishRecoveredProcessResponse(processID, session, after, response) {
			c.failProcessSession(processID, session, fmt.Errorf("exec-server process %s recovery output has a sequence gap after %d", processID, after))
		}
	}
}

func publishRecoveredProcessResponse(processID string, session *clientProcessSession, after uint64, response *ReadResponse) bool {
	if response == nil {
		return false
	}
	expected := after + 1
	for _, chunk := range response.Chunks {
		if chunk.Seq < expected {
			continue
		}
		if chunk.Seq != expected {
			return false
		}
		session.publishOrdered(ProcessEvent{
			Kind:      ProcessEventOutput,
			ProcessID: processID,
			Seq:       chunk.Seq,
			Stream:    chunk.Stream,
			Chunk:     base64.StdEncoding.EncodeToString(chunk.Chunk),
		})
		expected++
	}
	if response.Failure != nil {
		return false
	}
	if response.Exited {
		exitSeq := response.NextSeq - 1
		if response.Closed {
			exitSeq--
		}
		if exitSeq >= expected {
			if exitSeq != expected || response.ExitCode == nil {
				return false
			}
			denied := response.SandboxDenied
			session.publishOrdered(ProcessEvent{Kind: ProcessEventExited, ProcessID: processID, Seq: exitSeq, ExitCode: *response.ExitCode, SandboxDenied: &denied})
			expected++
		}
	}
	if response.Closed {
		closedSeq := response.NextSeq - 1
		if closedSeq >= expected {
			if closedSeq != expected {
				return false
			}
			session.publishOrdered(ProcessEvent{Kind: ProcessEventClosed, ProcessID: processID, Seq: closedSeq})
			expected++
		}
	}
	return expected == response.NextSeq
}

func (c *Client) failProcessSessions(err error) {
	c.mu.Lock()
	sessions := c.sessions
	c.sessions = map[string]*clientProcessSession{}
	c.mu.Unlock()
	for _, session := range sessions {
		if session != nil && session.subscription != nil {
			session.cancelNetworkPolicy()
			session.subscription.close(err)
		}
	}
}

func (c *Client) failProcessSession(processID string, session *clientProcessSession, err error) {
	c.mu.Lock()
	if c.sessions[processID] == session {
		delete(c.sessions, processID)
	}
	c.mu.Unlock()
	if session != nil && session.subscription != nil {
		session.cancelNetworkPolicy()
		session.subscription.close(err)
	}
}

func clientResponseID(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var id int64
	if err := json.Unmarshal(raw, &id); err != nil {
		return 0, false
	}
	return id, true
}
