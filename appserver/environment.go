package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	execserverclient "codex_go/execserver"
	"codex_go/mcp"
	"codex_go/turn"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

var ErrInvalidEnvironmentRequest = errors.New("invalid environment request")

// ErrEnvironmentProvisioningModeConflict reports that an environment is already
// registered with the opposite provisioning mode (ordinary vs. provisioned).
// Mirrors Rust exec-server ProvisioningModeConflict.
var ErrEnvironmentProvisioningModeConflict = errors.New("environment provisioning mode conflict")

const defaultEnvironmentConnectTimeout = 10 * time.Second

// maxSelectedCapabilityRoots bounds the capability roots accepted from
// environment ready information. Mirrors Rust MAX_SELECTED_CAPABILITY_ROOTS.
const maxSelectedCapabilityRoots = 256

// ProvisioningStatusKind tracks a provisioned (deferred) Noise environment's
// provisioning state. Mirrors Rust exec-server provisioning states.
type ProvisioningStatusKind string

const (
	ProvisioningPending ProvisioningStatusKind = "pending"
	ProvisioningReady   ProvisioningStatusKind = "ready"
	ProvisioningFailed  ProvisioningStatusKind = "failed"
)

// EnvironmentReadyInfo is the capability information supplied when a
// provisioned environment becomes ready. Mirrors Rust EnvironmentReadyInfo.
type EnvironmentReadyInfo struct {
	SelectedCapabilityRoots []SelectedCapabilityRoot `json:"selectedCapabilityRoots"`
}

// ProvisioningState tracks a provisioned Noise environment from Pending through
// Ready or Failed. The same instance is preserved across materialization and
// status reports: a valid Ready report recovers a failed provisioning attempt,
// a late failure cannot replace Ready, and repeated failures keep the first
// error. A nil ProvisioningState on a record means the environment is ordinary
// and connects eagerly.
type ProvisioningState struct {
	mu        sync.Mutex
	status    ProvisioningStatusKind
	readyInfo *EnvironmentReadyInfo
	failure   string
}

func newProvisioningState() *ProvisioningState {
	return &ProvisioningState{status: ProvisioningPending}
}

// Current returns the provisioning status, the most recently reported ready
// info (nil unless Ready), and the first failure message (empty unless Failed).
func (s *ProvisioningState) Current() (ProvisioningStatusKind, *EnvironmentReadyInfo, string) {
	if s == nil {
		return ProvisioningPending, nil, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, cloneEnvironmentReadyInfo(s.readyInfo), s.failure
}

// applyReady records a Ready report. Valid ready information moves any state to
// Ready, so a corrected report can recover a failed provisioning attempt while
// preserving the same environment instance, and refreshes ready info on an
// already Ready environment. Invalid ready information fails a Pending
// environment but leaves an already Ready or Failed environment unchanged.
func (s *ProvisioningState) applyReady(environmentID string, readyInfo *EnvironmentReadyInfo) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateEnvironmentReadyInfo(environmentID, readyInfo); err != nil {
		if s.status == ProvisioningPending {
			s.status = ProvisioningFailed
			s.failure = err.Error()
		}
		return err
	}
	s.readyInfo = cloneEnvironmentReadyInfo(readyInfo)
	s.status = ProvisioningReady
	s.failure = ""
	return nil
}

// applyFailure transitions Pending->Failed, keeping the first error until a
// Ready report arrives. Repeating a failure on an already Failed environment is
// idempotent; a late failure cannot replace Ready.
func (s *ProvisioningState) applyFailure(environmentID, failure string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.status {
	case ProvisioningReady:
		return fmt.Errorf("environment `%s` is already ready, but a later provisioning report failed: %s", environmentID, failure)
	case ProvisioningFailed:
		return nil
	default: // Pending
		s.status = ProvisioningFailed
		s.failure = failure
		return nil
	}
}

// validateEnvironmentReadyInfo enforces the ready-info contract shared by
// readiness publication, deferred completion, and provisioning reports.
func validateEnvironmentReadyInfo(environmentID string, readyInfo *EnvironmentReadyInfo) error {
	if readyInfo == nil {
		return fmt.Errorf("environment ready info is nil")
	}
	if len(readyInfo.SelectedCapabilityRoots) > maxSelectedCapabilityRoots {
		return fmt.Errorf("environment ready info contains more than %d selected capability roots", maxSelectedCapabilityRoots)
	}
	seen := make(map[string]struct{}, len(readyInfo.SelectedCapabilityRoots))
	for _, root := range readyInfo.SelectedCapabilityRoots {
		if strings.TrimSpace(root.ID) == "" || root.Location.EnvironmentID != environmentID {
			return fmt.Errorf("selected capability roots must have unique non-empty IDs and belong to environment `%s`", environmentID)
		}
		if _, dup := seen[root.ID]; dup {
			return fmt.Errorf("selected capability roots must have unique non-empty IDs and belong to environment `%s`", environmentID)
		}
		seen[root.ID] = struct{}{}
	}
	return nil
}

type EnvironmentAddParams struct {
	EnvironmentID    string  `json:"environmentId"`
	ExecServerURL    string  `json:"execServerUrl"`
	ConnectTimeoutMS *uint64 `json:"connectTimeoutMs,omitempty"`
	// Skills lists the skills this environment is required to supply, checked
	// before model inference (Rust #51157). Rust serializes the field even when
	// absent (as `null`); Go omits it when nil, matching the surrounding
	// nullable-optional fields on this struct.
	Skills *EnvironmentSkillsParams `json:"skills,omitempty"`
	// AuthBearerToken is the optional raw bearer token for executor
	// authentication, including reconnects (Rust #47648). It requires a secure
	// transport or a loopback destination and is never echoed in diagnostics.
	AuthBearerToken *string `json:"authBearerToken,omitempty"`
	// WebsocketRequestID is sent as X-Request-ID on the executor WebSocket
	// upgrade, including reconnects. It requires a secure transport or a
	// loopback destination (Rust #52234).
	WebsocketRequestID *string `json:"websocketRequestId,omitempty"`
}

// EnvironmentSkillsParams mirrors Rust EnvironmentSkillsParams (Rust #51157):
// the exact skill catalog names an environment must provide.
type EnvironmentSkillsParams struct {
	// Required is the set of exact catalog names that must be available from
	// this environment before a turn's first model request.
	Required []string `json:"required,omitempty"`
}

func (m *EnvironmentManager) SetHTTPClient(httpClient *http.Client) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.httpClient = httpClient
	for id, record := range m.records {
		record.HTTPClient = httpClient
		m.records[id] = record
	}
}

// ApplyProviderSnapshot pre-registers the environments an environment provider
// offers (Rust EnvironmentManager::from_codex_home + insert_environment). The
// local environment stays implicit, so only configured WebSocket, stdio and
// Noise rendezvous environments become records.
func (m *EnvironmentManager) ApplyProviderSnapshot(snapshot execserverclient.EnvironmentProviderSnapshot) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.providerDefault = snapshot.Default
	m.hasProvider = true
	m.includeLocal = snapshot.IncludeLocal
	for _, environment := range snapshot.Environments {
		id := strings.TrimSpace(environment.ID)
		if id == "" || id == execserverclient.LocalEnvironmentID {
			continue
		}
		record := EnvironmentRecord{
			EnvironmentID: id,
			InstanceID:    uuid.NewString(),
			Shell:         m.defaultShell,
			CWD:           cloneString(m.defaultCWD),
			HTTPClient:    m.httpClient,
			// Rust #51157: an `environments.toml` entry declares its own
			// `skills.required`, and Rust carries it through
			// `EnvironmentProviderEntry` into the registered environment so the
			// pre-inference gate sees TOML requirements exactly like ones sent
			// through `environment/add`.
			RequiredSkills: append([]string(nil), environment.Skills.Required...),
		}
		switch environment.Transport.Kind {
		case execserverclient.EnvironmentTransportStdio:
			if environment.Transport.Command == nil {
				return fmt.Errorf("%w: environment `%s` is missing its stdio command", ErrInvalidEnvironmentRequest, id)
			}
			record.StdioCommand = environment.Transport.Command
		case execserverclient.EnvironmentTransportNoise:
			// Rust's from_noise_environment_config registers the registry-backed
			// executor with its NoiseRendezvous transport; the connect provider
			// replaces a WebSocket URL.
			if environment.Transport.NoiseProvider == nil {
				return fmt.Errorf("%w: environment `%s` is missing its registry provider", ErrInvalidEnvironmentRequest, id)
			}
			record.NoiseProvider = environment.Transport.NoiseProvider
		default:
			record.ExecServerURL = strings.TrimSpace(environment.Transport.WebSocketURL)
			record.ExecServerHeaders = environment.Transport.HTTPHeaders.Clone()
			if environment.Transport.ConnectTimeout > 0 {
				milliseconds := uint64(environment.Transport.ConnectTimeout / time.Millisecond)
				record.ConnectTimeoutMS = &milliseconds
			}
		}
		if environment.Transport.InitializeTimeout > 0 {
			milliseconds := uint64(environment.Transport.InitializeTimeout / time.Millisecond)
			record.InitializeTimeoutMS = &milliseconds
		}
		m.cancelConnectionAttempts(id)
		m.records[id] = record
	}
	return nil
}

func (p *EnvironmentAddParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidEnvironmentRequest)
	}
	if strings.TrimSpace(p.EnvironmentID) == "" {
		return fmt.Errorf("%w: environmentId is required", ErrInvalidEnvironmentRequest)
	}
	parsed, err := url.Parse(strings.TrimSpace(p.ExecServerURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("%w: execServerUrl must be absolute", ErrInvalidEnvironmentRequest)
	}
	if parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return fmt.Errorf("%w: execServerUrl must use ws or wss", ErrInvalidEnvironmentRequest)
	}
	// Rust #47648: a supplied bearer token requires wss:// or a loopback
	// destination, so the credential is never sent over a plain remote ws://
	// connection.
	if token := environmentAuthBearerToken(p); token != "" && !execserverclient.HeadersAllowedForURL(strings.TrimSpace(p.ExecServerURL)) {
		return fmt.Errorf("%w: authBearerToken requires a wss:// or loopback execServerUrl", ErrInvalidEnvironmentRequest)
	}
	if requestID := environmentWebsocketRequestID(p); requestID != "" && !execserverclient.HeadersAllowedForURL(strings.TrimSpace(p.ExecServerURL)) {
		return fmt.Errorf("%w: websocketRequestId requires a wss:// or loopback execServerUrl", ErrInvalidEnvironmentRequest)
	}
	return nil
}

// environmentAuthBearerToken returns the registration's bearer token, treating a
// blank or absent value as unauthenticated (Rust preserves unauthenticated
// behavior, including for explicit nulls).
func environmentAuthBearerToken(params *EnvironmentAddParams) string {
	if params == nil || params.AuthBearerToken == nil {
		return ""
	}
	return strings.TrimSpace(*params.AuthBearerToken)
}

// executorHeadersForToken builds the executor's Authorization header.
func executorHeadersForToken(token string) http.Header {
	if strings.TrimSpace(token) == "" {
		return nil
	}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	return headers
}

func environmentWebsocketRequestID(params *EnvironmentAddParams) string {
	if params == nil || params.WebsocketRequestID == nil {
		return ""
	}
	return strings.TrimSpace(*params.WebsocketRequestID)
}

func executorHeadersForEnvironment(params *EnvironmentAddParams) http.Header {
	headers := executorHeadersForToken(environmentAuthBearerToken(params))
	if requestID := environmentWebsocketRequestID(params); requestID != "" {
		if headers == nil {
			headers = http.Header{}
		}
		headers.Set("X-Request-ID", requestID)
	}
	return headers
}

// execServerDialOptions builds the WebSocket upgrade options for one executor
// record, including its configured headers.
func execServerDialOptions(record *EnvironmentRecord) *websocket.DialOptions {
	if record == nil {
		return nil
	}
	options := &websocket.DialOptions{HTTPClient: record.HTTPClient}
	if len(record.ExecServerHeaders) > 0 {
		options.HTTPHeader = record.ExecServerHeaders
	}
	return options
}

// execServerClientOptions builds executor client options for a record: the
// configured stdio command when the record carries one, otherwise the URL plus
// its headers (Rust's ExecServerTransportParams selection).
func execServerClientOptions(record *EnvironmentRecord, clientName string) execserverclient.DialClientOptions {
	options := execserverclient.DialClientOptions{ClientName: clientName}
	if record == nil {
		return options
	}
	options.HTTPClient = record.HTTPClient
	options.InitializeTimeout = environmentInitializeTimeout(record)
	if record.StdioCommand != nil {
		options.StdioCommand = record.StdioCommand
		return options
	}
	options.HTTPHeaders = record.ExecServerHeaders.Clone()
	return options
}

// recordUsesStdioTransport reports whether the record is reached over stdio
// rather than a WebSocket URL.
func recordUsesStdioTransport(record *EnvironmentRecord) bool {
	return record != nil && record.StdioCommand != nil
}

type EnvironmentAddResponse struct{}

type EnvironmentInfoParams struct {
	EnvironmentID string `json:"environmentId"`
}

func (p *EnvironmentInfoParams) Validate() error {
	if p == nil || strings.TrimSpace(p.EnvironmentID) == "" {
		return fmt.Errorf("%w: environmentId is required", ErrInvalidEnvironmentRequest)
	}
	return nil
}

type EnvironmentInfoResponse struct {
	Shell                EnvironmentShellInfo                     `json:"shell"`
	CWD                  *string                                  `json:"cwd"`
	PlatformOS           string                                   `json:"platformOs,omitempty"`
	UserHomeDir          string                                   `json:"userHomeDir,omitempty"`
	TemporaryDirectories []string                                 `json:"temporaryDirectories,omitempty"`
	Capabilities         execserverclient.EnvironmentCapabilities `json:"capabilities"`
}

type EnvironmentStatusParams struct {
	EnvironmentID string `json:"environmentId"`
}

func (p *EnvironmentStatusParams) Validate() error {
	if p == nil || strings.TrimSpace(p.EnvironmentID) == "" {
		return fmt.Errorf("%w: environmentId is required", ErrInvalidEnvironmentRequest)
	}
	return nil
}

type EnvironmentStatusKind string

const (
	EnvironmentStatusReady        EnvironmentStatusKind = "ready"
	EnvironmentStatusPending      EnvironmentStatusKind = "pending"
	EnvironmentStatusDisconnected EnvironmentStatusKind = "disconnected"
	EnvironmentStatusUnknown      EnvironmentStatusKind = "unknown"
)

// EnvironmentAttachedStatus is the model-visible live state of an environment
// that already attached (Rust #65679 EnvironmentStatus::attached). It is
// internal to the runtime: the app-server `environment/status` surface keeps
// Rust's four kinds because that call never starts or recovers an environment.
type EnvironmentAttachedStatus string

const (
	// EnvironmentAttachedReady is an attached environment whose last check
	// reached its exec-server.
	EnvironmentAttachedReady EnvironmentAttachedStatus = "ready"
	// EnvironmentAttachedReconnecting is an attached environment whose
	// connection is being re-established (Rust
	// EnvironmentConnectionState::Recovering).
	EnvironmentAttachedReconnecting EnvironmentAttachedStatus = "reconnecting"
	// EnvironmentAttachedOffline is an attached environment whose connection was
	// lost (Rust EnvironmentConnectionState::Disconnected).
	EnvironmentAttachedOffline EnvironmentAttachedStatus = "offline"
)

type EnvironmentStatusResponse struct {
	Status EnvironmentStatusKind `json:"status"`
	Error  *string               `json:"error,omitempty"`
}

type EnvironmentShellInfo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func (s *EnvironmentShellInfo) Validate() error {
	if s == nil {
		return fmt.Errorf("%w: shell is nil", ErrInvalidEnvironmentRequest)
	}
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("%w: shell name is required", ErrInvalidEnvironmentRequest)
	}
	if strings.TrimSpace(s.Path) == "" {
		return fmt.Errorf("%w: shell path is required", ErrInvalidEnvironmentRequest)
	}
	return nil
}

type EnvironmentRecord struct {
	EnvironmentID string
	// InstanceID changes when an environment registration is replaced, so
	// per-step capability caches do not reuse an old executor generation.
	InstanceID       string
	ExecServerURL    string
	NoiseProvider    execserverclient.NoiseRendezvousConnectProvider
	ConnectTimeoutMS *uint64
	// InitializeTimeoutMS is the environments.toml `initialize_timeout_sec`
	// value for this executor. It bounds the Noise handshake and initialize
	// RPC as one budget (Rust #42623).
	InitializeTimeoutMS *uint64
	// ExecServerHeaders are sent on the executor's WebSocket upgrade and on
	// reconnects; the app-server fills them from the registration's bearer token.
	ExecServerHeaders http.Header
	// StdioCommand selects the stdio transport for an environment configured
	// with a program instead of a URL (environments.toml `program` entries).
	StdioCommand *execserverclient.StdioExecServerCommand
	Shell        EnvironmentShellInfo
	CWD          *string
	InfoOverride bool
	HTTPClient   *http.Client
	// Provisioning is non-nil for provisioned (deferred) Noise environments and
	// nil for ordinary environments, which connect eagerly.
	Provisioning *ProvisioningState
	// RequiredSkills lists the skill catalog names this environment must supply
	// before a turn's first model request (Rust #51157 `skills.required`). The
	// requirements follow the registration, so they still apply when the
	// environment's setup fails and stop applying once it is deselected.
	RequiredSkills []string
}

// ConnectionAttemptOutcome is the result of an initial exec-server connection
// attempt (Rust ConnectionAttemptOutcome, #52724).
type ConnectionAttemptOutcome string

const (
	// ConnectionAttemptOutcomeSuccess reports that the connection and its
	// handshake completed and the client was installed.
	ConnectionAttemptOutcomeSuccess ConnectionAttemptOutcome = "success"
	// ConnectionAttemptOutcomeFailure reports that the attempt failed in a way
	// that leaves the environment eligible for a startup retry.
	ConnectionAttemptOutcomeFailure ConnectionAttemptOutcome = "failure"
	// ConnectionAttemptOutcomeCancelled reports that the caller context ended
	// or the environment was replaced while the attempt was in flight.
	ConnectionAttemptOutcomeCancelled ConnectionAttemptOutcome = "cancelled"
)

// ConnectionObserver observes one initial exec-server connection attempt,
// receiving the time measured from the start of the transport connection
// through client installation (Rust #52724).
type ConnectionObserver func(elapsed time.Duration, outcome ConnectionAttemptOutcome)

// connectionAttemptObserver is the per-environment observer slot used by
// EnvironmentManager.ObserveConnectionAttempts. The first registered observer
// wins. It keeps reporting failed startup attempts so a retry can observe
// Success, then disarms on Success or Cancelled so later reconnections are
// omitted (Rust #52724).
type connectionAttemptObserver struct {
	mu       sync.Mutex
	observer ConnectionObserver
	done     bool
	active   map[*connectionAttempt]context.CancelFunc
}

// set registers observer unless another observer already registered first.
func (o *connectionAttemptObserver) set(observer ConnectionObserver) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.observer == nil {
		o.observer = observer
	}
}

// begin starts an observed attempt for the caller context, or reports false
// when the observer is absent or already disarmed.
func (o *connectionAttemptObserver) begin(ctx context.Context) (*connectionAttempt, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.observer == nil || o.done {
		return nil, false
	}
	attemptCtx, cancel := context.WithCancel(ctx)
	attempt := &connectionAttempt{
		observer: o,
		ctx:      attemptCtx,
		cancel:   cancel,
		started:  time.Now(),
		report:   o.observer,
	}
	if o.active == nil {
		o.active = make(map[*connectionAttempt]context.CancelFunc)
	}
	o.active[attempt] = cancel
	return attempt, true
}

// cancelActive cancels every in-flight observed attempt, which makes the
// attempt report Cancelled once it unwinds.
func (o *connectionAttemptObserver) cancelActive() {
	o.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(o.active))
	for _, cancel := range o.active {
		cancels = append(cancels, cancel)
	}
	o.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// connectionAttempt tracks one initial connection attempt for reporting.
type connectionAttempt struct {
	observer *connectionAttemptObserver
	ctx      context.Context
	cancel   context.CancelFunc
	started  time.Time
	report   ConnectionObserver
	once     sync.Once
}

// succeed reports a completed connection and installation.
func (a *connectionAttempt) succeed() {
	a.finish(ConnectionAttemptOutcomeSuccess)
}

// finishUnsuccessful reports Failure, or Cancelled when the attempt context
// ended. It is meant to be deferred so every early return is covered; a prior
// success wins because outcomes are reported at most once.
func (a *connectionAttempt) finishUnsuccessful() {
	if a == nil {
		return
	}
	if a.ctx.Err() != nil {
		a.finish(ConnectionAttemptOutcomeCancelled)
		return
	}
	a.finish(ConnectionAttemptOutcomeFailure)
}

func (a *connectionAttempt) finish(outcome ConnectionAttemptOutcome) {
	if a == nil {
		return
	}
	a.once.Do(func() {
		a.observer.mu.Lock()
		delete(a.observer.active, a)
		if outcome != ConnectionAttemptOutcomeFailure {
			a.observer.done = true
		}
		a.observer.mu.Unlock()
		if a.report != nil {
			a.report(time.Since(a.started), outcome)
		}
	})
}

// release ends the attempt context once the connection is finished. The
// context must outlive the connection: cancelling it tears down the transport.
func (a *connectionAttempt) release() {
	if a != nil {
		a.cancel()
	}
}

// LastReadyInfo returns a snapshot of the last accepted Ready report.
//
// nil means no Ready report has been accepted, including for ordinary
// environments. An empty report is distinct from nil. The returned snapshot does
// not change when later reports arrive and says nothing about connection health
// (Rust Environment::last_ready_info, #42403).
func (r *EnvironmentRecord) LastReadyInfo() *EnvironmentReadyInfo {
	if r == nil || r.Provisioning == nil {
		return nil
	}
	r.Provisioning.mu.Lock()
	defer r.Provisioning.mu.Unlock()
	return cloneEnvironmentReadyInfo(r.Provisioning.readyInfo)
}

type EnvironmentManager struct {
	mu           sync.Mutex
	defaultShell EnvironmentShellInfo
	defaultCWD   *string
	records      map[string]EnvironmentRecord
	// capturedInstances retains executor records captured by turn selections.
	// A later registration may replace an environment with the same ID, while
	// inherited child threads continue using the original executor instance.
	capturedInstances map[string]EnvironmentRecord
	httpClient        *http.Client
	// providerDefault is the default environment selected by the configured
	// provider (environments.toml `default`), applied to turns that select no
	// environment (Rust EnvironmentManager::default_environment).
	providerDefault execserverclient.EnvironmentDefault
	hasProvider     bool
	// includeLocal mirrors EnvironmentProviderSnapshot::include_local. Rust's
	// EnvironmentManager registers local in its environment map when the
	// provider includes it and exposes it through default_environment_ids().
	// Go keeps local implicit for executor records; this flag supplies the
	// public thread selection semantics without changing tool execution.
	includeLocal bool
	// connectionObservers holds the one-shot initial connection observers,
	// registered through ObserveConnectionAttempts (Rust #52724).
	connectionObservers map[string]*connectionAttemptObserver
	// infoCache keeps the most recent successful environment/info response so
	// prompt rendering can use executor facts without opening a connection.
	infoCache map[string]*EnvironmentInfoResponse
	// connections tracks each attached environment's live connection state so
	// the model context and wait_for_environment can report an outage
	// (Rust #65679 Environment::subscribe_connection_state).
	connections map[string]*environmentConnectionState
}

// environmentConnectionState is one attached environment's live connection
// state (Rust EnvironmentConnectionState). Go dials the exec-server per status
// check instead of holding a background session, so a check in flight for an
// environment that already connected is the analogue of Rust's Recovering
// state, and the last completed check supplies Connected or Disconnected.
type environmentConnectionState struct {
	// attached records that the environment completed a connection at least
	// once, i.e. it is admitted and stays selected through an outage.
	attached bool
	// inFlight counts status checks currently connecting this environment.
	inFlight int
	// connected is the outcome of the last completed check.
	connected bool
}

func NewEnvironmentManager(defaultShell EnvironmentShellInfo, defaultCWD string) *EnvironmentManager {
	return NewEnvironmentManagerWithHTTPClient(defaultShell, defaultCWD, nil)
}

func NewEnvironmentManagerWithHTTPClient(defaultShell EnvironmentShellInfo, defaultCWD string, httpClient *http.Client) *EnvironmentManager {
	return &EnvironmentManager{
		defaultShell:        defaultShell,
		defaultCWD:          pathURI(defaultCWD),
		records:             map[string]EnvironmentRecord{},
		capturedInstances:   map[string]EnvironmentRecord{},
		httpClient:          httpClient,
		connectionObservers: map[string]*connectionAttemptObserver{},
		infoCache:           map[string]*EnvironmentInfoResponse{},
		connections:         map[string]*environmentConnectionState{},
	}
}

func (m *EnvironmentManager) Add(params *EnvironmentAddParams) (*EnvironmentAddResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record := EnvironmentRecord{
		EnvironmentID:     strings.TrimSpace(params.EnvironmentID),
		InstanceID:        uuid.NewString(),
		ExecServerURL:     strings.TrimSpace(params.ExecServerURL),
		ConnectTimeoutMS:  cloneUint64Ptr(params.ConnectTimeoutMS),
		ExecServerHeaders: executorHeadersForEnvironment(params),
		Shell:             m.defaultShell,
		CWD:               cloneString(m.defaultCWD),
		HTTPClient:        m.httpClient,
		// Rust #51157: environment/add carries the same per-environment
		// `skills.required` value that `environments.toml` sets statically.
		RequiredSkills: requiredEnvironmentSkills(params.Skills),
	}
	m.cancelConnectionAttempts(record.EnvironmentID)
	m.records[record.EnvironmentID] = record
	return &EnvironmentAddResponse{}, nil
}

// requiredEnvironmentSkills copies the required skill names of an
// `environment/add` registration (Rust #51157: the request processor turns
// `params.skills.required` into a `ScopedSkillsConfig`). Names are kept
// verbatim, like Rust's `Vec<String>`, so an unmatched name still fails the
// requirement check instead of being silently dropped.
func requiredEnvironmentSkills(skills *EnvironmentSkillsParams) []string {
	if skills == nil || len(skills.Required) == 0 {
		return nil
	}
	return append([]string(nil), skills.Required...)
}

// RequiredSkillsForSelections projects a turn's captured executor selections
// into the ordered per-environment requirement list Rust validates before
// inference (Rust #51157, `TurnEnvironmentSnapshot::required_skills`): every
// selected environment contributes its registered `skills.required` names,
// including a pending or failed selection, and requirements stop applying once
// the environment is no longer selected. A nil snapshot (threadless discovery)
// requires nothing.
func (m *EnvironmentManager) RequiredSkillsForSelections(selected *mcp.SelectedEnvironments) []mcp.EnvironmentSkillRequirements {
	return mcp.RequiredEnvironmentSkills(selected, m.RequiredSkills)
}

// RequiredSkillsForTurn projects the skill requirements a turn must satisfy
// before inference, mirroring Rust #51157: the turn's captured executor
// selections contribute their registered `skills.required` names, and isolated
// Guardian reviewers are exempt because they deliberately have no skill catalog
// (Rust `guardian::is_basic_session_source`, Go `guardianTurnStart`). A nil or
// non-turn parameter set requires nothing.
func (m *EnvironmentManager) RequiredSkillsForTurn(params *turn.TurnStartParams) []mcp.EnvironmentSkillRequirements {
	if params == nil || guardianTurnStart(params) {
		return nil
	}
	return m.RequiredSkillsForSelections(turnEnvironmentSelections(params))
}

// RequiredSkills returns the skill catalog names the environment must supply
// before a turn's first model request (Rust `Environment::required_skills`,
// #51157). An unknown or nil environment has no requirements.
func (m *EnvironmentManager) RequiredSkills(environmentID string) []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[strings.TrimSpace(environmentID)]
	if !ok {
		return nil
	}
	return append([]string(nil), record.RequiredSkills...)
}

// ObserveConnectionAttempts observes the environment's initial exec-server
// connection attempts, reporting elapsed time and the outcome of each attempt
// through client installation (Rust #52724). Register before connecting; the
// first observer wins, and past attempts, later reconnections, and unknown
// environments are ignored. Failed startup attempts keep the observer armed so
// a retry can report Success, while Success or Cancelled disarms it.
func (m *EnvironmentManager) ObserveConnectionAttempts(environmentID string, observer ConnectionObserver) {
	if m == nil || observer == nil {
		return
	}
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.records[environmentID]; !ok {
		return
	}
	slot := m.connectionObservers[environmentID]
	if slot == nil {
		slot = &connectionAttemptObserver{}
		m.connectionObservers[environmentID] = slot
	}
	slot.set(observer)
}

// beginConnectionAttempt arms an observed attempt for the first connection
// path that reaches a transport. Environments without a registered observer
// keep the caller context unchanged.
func (m *EnvironmentManager) beginConnectionAttempt(ctx context.Context, environmentID string) (context.Context, *connectionAttempt) {
	if m == nil {
		return ctx, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	slot := m.connectionObservers[environmentID]
	if slot == nil {
		return ctx, nil
	}
	attempt, ok := slot.begin(ctx)
	if !ok {
		return ctx, nil
	}
	return attempt.ctx, attempt
}

// cancelConnectionAttempts cancels in-flight initial attempts and forgets the
// observer slot when an environment is replaced or removed. A replacement is
// a cancelled startup, so the attempt reports Cancelled once (Rust #52724).
func (m *EnvironmentManager) cancelConnectionAttempts(environmentID string) {
	if m == nil {
		return
	}
	// Replacing or removing an environment also invalidates its cached executor
	// facts; the next successful info read repopulates them.
	delete(m.infoCache, environmentID)
	// A replaced or removed registration is not attached, so its recorded
	// connection state cannot outlive it.
	delete(m.connections, environmentID)
	slot := m.connectionObservers[environmentID]
	if slot == nil {
		return
	}
	delete(m.connectionObservers, environmentID)
	slot.cancelActive()
}

// cacheEnvironmentInfo stores a successful environment/info snapshot for
// prompt rendering. The snapshot never triggers a connection of its own.
func (m *EnvironmentManager) cacheEnvironmentInfo(environmentID string, info *EnvironmentInfoResponse) {
	if m == nil || info == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.infoCache == nil {
		m.infoCache = map[string]*EnvironmentInfoResponse{}
	}
	m.infoCache[strings.TrimSpace(environmentID)] = cloneEnvironmentInfoResponse(info)
}

// CachedInfo returns the most recent successful environment/info snapshot for
// an environment without connecting (Rust Environment::environment_info).
func (m *EnvironmentManager) CachedInfo(environmentID string) (*EnvironmentInfoResponse, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	info, ok := m.infoCache[strings.TrimSpace(environmentID)]
	if !ok || info == nil {
		return nil, false
	}
	return cloneEnvironmentInfoResponse(info), true
}

func cloneEnvironmentInfoResponse(info *EnvironmentInfoResponse) *EnvironmentInfoResponse {
	if info == nil {
		return nil
	}
	clone := *info
	clone.CWD = cloneString(info.CWD)
	clone.TemporaryDirectories = append([]string(nil), info.TemporaryDirectories...)
	return &clone
}

func (m *EnvironmentManager) AddNoise(environmentID string, provider execserverclient.NoiseRendezvousConnectProvider) error {
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return fmt.Errorf("%w: environmentId is required", ErrInvalidEnvironmentRequest)
	}
	if provider == nil {
		return fmt.Errorf("%w: Noise rendezvous provider is required", ErrInvalidEnvironmentRequest)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelConnectionAttempts(environmentID)
	m.records[environmentID] = EnvironmentRecord{
		EnvironmentID: environmentID,
		InstanceID:    uuid.NewString(),
		NoiseProvider: provider,
		Shell:         m.defaultShell,
		CWD:           cloneString(m.defaultCWD),
		HTTPClient:    m.httpClient,
	}
	return nil
}

// DeferredEnvironmentRegistration completes a pending provisioned environment
// registration. Completing is terminal; abandoning records a failure without
// connecting, mirroring Rust's Drop behavior for the registration handle.
type DeferredEnvironmentRegistration struct {
	environmentID string
	state         *ProvisioningState
	completed     bool
}

// EnvironmentID returns the environment this registration completes.
func (r *DeferredEnvironmentRegistration) EnvironmentID() string {
	if r == nil {
		return ""
	}
	return r.environmentID
}

// CompleteReady publishes the ready information and transitions the pending
// environment to Ready. Invalid ready information fails the environment and
// returns an error; completing twice is rejected as inactive.
func (r *DeferredEnvironmentRegistration) CompleteReady(readyInfo EnvironmentReadyInfo) error {
	if r == nil || r.state == nil || r.completed {
		return errors.New("deferred environment registration is inactive")
	}
	r.completed = true
	return r.state.applyReady(r.environmentID, &readyInfo)
}

// CompleteFailed transitions the pending environment to Failed with a terminal
// error message, keeping the first error on repeated reports.
func (r *DeferredEnvironmentRegistration) CompleteFailed(message string) error {
	if r == nil || r.state == nil || r.completed {
		return errors.New("deferred environment registration is inactive")
	}
	r.completed = true
	return r.state.applyFailure(r.environmentID, message)
}

// Abandon records the registration as ended before completion, failing the
// pending environment without ever connecting. Safe to call after completion.
func (r *DeferredEnvironmentRegistration) Abandon() {
	if r == nil || r.state == nil || r.completed {
		return
	}
	r.completed = true
	_ = r.state.applyFailure(r.environmentID, "environment registration ended before completion")
}

// RegisterDeferredNoiseEnvironment adds or replaces a Noise environment that
// becomes ready later. The returned registration completes provisioning:
// Ready publishes capability roots, and failure (or abandonment) marks the
// environment Failed before any connection is attempted.
func (m *EnvironmentManager) RegisterDeferredNoiseEnvironment(environmentID string, provider execserverclient.NoiseRendezvousConnectProvider) (*DeferredEnvironmentRegistration, error) {
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return nil, fmt.Errorf("%w: environmentId is required", ErrInvalidEnvironmentRequest)
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: Noise rendezvous provider is required", ErrInvalidEnvironmentRequest)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelConnectionAttempts(environmentID)
	state := newProvisioningState()
	m.records[environmentID] = EnvironmentRecord{
		EnvironmentID: environmentID,
		InstanceID:    uuid.NewString(),
		NoiseProvider: provider,
		Shell:         m.defaultShell,
		CWD:           cloneString(m.defaultCWD),
		HTTPClient:    m.httpClient,
		Provisioning:  state,
	}
	return &DeferredEnvironmentRegistration{environmentID: environmentID, state: state}, nil
}

// MaterializePendingNoiseEnvironment returns the stable environment for an ID,
// creating it as Pending when absent. A provisioned environment keeps the same
// record from Pending through Ready or Failed, so the passed provider is only
// used when the environment does not exist yet. Conflicts with ordinary
// environments are rejected.
func (m *EnvironmentManager) MaterializePendingNoiseEnvironment(environmentID string, provider execserverclient.NoiseRendezvousConnectProvider) (*EnvironmentRecord, error) {
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return nil, fmt.Errorf("%w: environmentId is required", ErrInvalidEnvironmentRequest)
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: Noise rendezvous provider is required", ErrInvalidEnvironmentRequest)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if record, ok := m.records[environmentID]; ok {
		if record.Provisioning == nil {
			return nil, fmt.Errorf("%w: environment `%s` is already registered with a different provisioning mode", ErrEnvironmentProvisioningModeConflict, environmentID)
		}
		cloned := cloneEnvironmentRecord(record)
		return &cloned, nil
	}
	record := EnvironmentRecord{
		EnvironmentID: environmentID,
		InstanceID:    uuid.NewString(),
		NoiseProvider: provider,
		Shell:         m.defaultShell,
		CWD:           cloneString(m.defaultCWD),
		HTTPClient:    m.httpClient,
		Provisioning:  newProvisioningState(),
	}
	m.records[environmentID] = record
	cloned := cloneEnvironmentRecord(record)
	return &cloned, nil
}

// ReportProvisioningStatus records a Ready or Failed provisioning result for an
// environment. Ordinary environments are ignored. A provisioned environment
// keeps the same record from Pending through Ready or Failed, and is created if
// the report arrives first. Ready updates capability roots and recovers a
// failed provisioning attempt; Failed keeps the first error until a Ready
// report arrives, and a late failure cannot replace Ready. Invalid Ready
// information fails an existing Pending environment but does not create a
// missing environment.
func (m *EnvironmentManager) ReportProvisioningStatus(environmentID string, readyInfo *EnvironmentReadyInfo, failure *string, providerIfMissing execserverclient.NoiseRendezvousConnectProvider) (*EnvironmentRecord, error) {
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return nil, fmt.Errorf("%w: environmentId is required", ErrInvalidEnvironmentRequest)
	}
	if providerIfMissing == nil {
		return nil, fmt.Errorf("%w: Noise rendezvous provider is required", ErrInvalidEnvironmentRequest)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if record, ok := m.records[environmentID]; ok {
		if record.Provisioning == nil {
			// Ordinary environments have no provisioning state and are ignored.
			return nil, nil
		}
		if failure != nil {
			cloned := cloneEnvironmentRecord(record)
			return &cloned, record.Provisioning.applyFailure(environmentID, *failure)
		}
		cloned := cloneEnvironmentRecord(record)
		return &cloned, record.Provisioning.applyReady(environmentID, readyInfo)
	}
	state := newProvisioningState()
	if failure != nil {
		if err := state.applyFailure(environmentID, *failure); err != nil {
			return nil, err
		}
	} else {
		// Invalid ready information must not create a missing environment.
		if err := validateEnvironmentReadyInfo(environmentID, readyInfo); err != nil {
			return nil, err
		}
		if err := state.applyReady(environmentID, readyInfo); err != nil {
			return nil, err
		}
	}
	record := EnvironmentRecord{
		EnvironmentID: environmentID,
		InstanceID:    uuid.NewString(),
		NoiseProvider: providerIfMissing,
		Shell:         m.defaultShell,
		CWD:           cloneString(m.defaultCWD),
		HTTPClient:    m.httpClient,
		Provisioning:  state,
	}
	m.records[environmentID] = record
	cloned := cloneEnvironmentRecord(record)
	return &cloned, nil
}

// SelectedCapabilityRoots returns the capability roots most recently reported
// for a provisioned environment, or nil for ordinary or unknown environments.
func (m *EnvironmentManager) SelectedCapabilityRoots(environmentID string) []SelectedCapabilityRoot {
	if m == nil {
		return nil
	}
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return nil
	}
	m.mu.Lock()
	record, ok := m.records[environmentID]
	m.mu.Unlock()
	if !ok || record.Provisioning == nil {
		return nil
	}
	_, readyInfo, _ := record.Provisioning.Current()
	if readyInfo == nil {
		return nil
	}
	return cloneSelectedCapabilityRoots(readyInfo.SelectedCapabilityRoots)
}

// SelectedCapabilityRootsStatus is a passive view of selected capability roots
// and unavailable environments. Mirrors Rust's
// SelectedCapabilityRootsStatus (codex-rs/exec-server/src/resolved_capability.rs).
type SelectedCapabilityRootsStatus struct {
	// ReadyRoots are selected roots whose environments are ready.
	ReadyRoots []SelectedCapabilityRoot `json:"readyRoots"`
	// Warnings describe missing environments and terminal connection failures.
	Warnings []string `json:"warnings"`
}

// InspectSelectedCapabilityRoots merges the persisted thread roots with the
// ready attachment roots installed by environment readiness reports
// (Rust ThreadEnvironments::inspect_selected_capability_roots, #38067).
// Thread roots stay first; duplicate root IDs are dropped keeping the first
// occurrence. Roots whose environments are not ready are omitted, and missing
// or failed environments produce warnings.
func (m *EnvironmentManager) InspectSelectedCapabilityRoots(threadRoots []SelectedCapabilityRoot) SelectedCapabilityRootsStatus {
	status := SelectedCapabilityRootsStatus{}
	if m == nil {
		status.ReadyRoots = cloneSelectedCapabilityRoots(threadRoots)
		return status
	}
	m.mu.Lock()
	records := make(map[string]EnvironmentRecord, len(m.records))
	for id, record := range m.records {
		records[id] = cloneEnvironmentRecord(record)
	}
	m.mu.Unlock()

	merged := combineSelectedCapabilityRoots(threadRoots, m.readyAttachmentRoots(records))
	seen := make(map[string]struct{}, len(merged))
	for _, root := range merged {
		if _, dup := seen[root.ID]; dup {
			continue
		}
		seen[root.ID] = struct{}{}
		status.ReadyRoots = append(status.ReadyRoots, root)
	}
	status.ReadyRoots = m.filterReadyRoots(status.ReadyRoots, records, &status.Warnings)
	return status
}

// InspectSelectedCapabilityRootsWithCapturedRecords evaluates readiness using
// the executor generations captured for the current step. A missing or nil
// captured record means the selected executor is unavailable, even if another
// generation is registered under the same environment ID (Rust #70539).
func (m *EnvironmentManager) InspectSelectedCapabilityRootsWithCapturedRecords(threadRoots []SelectedCapabilityRoot, captured map[string]*EnvironmentRecord) SelectedCapabilityRootsStatus {
	status := SelectedCapabilityRootsStatus{}
	if m == nil {
		status.ReadyRoots = cloneSelectedCapabilityRoots(threadRoots)
		return status
	}
	if captured == nil {
		return m.InspectSelectedCapabilityRoots(threadRoots)
	}
	records := make(map[string]EnvironmentRecord, len(captured))
	attachmentRecords := make(map[string]EnvironmentRecord, len(captured))
	for id, capturedRecord := range captured {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if capturedRecord == nil {
			records[id] = EnvironmentRecord{EnvironmentID: id}
			continue
		}
		record := cloneEnvironmentRecord(*capturedRecord)
		records[id] = record
		attachmentRecords[id] = record
	}
	merged := combineSelectedCapabilityRoots(threadRoots, m.readyAttachmentRoots(attachmentRecords))
	seen := make(map[string]struct{}, len(merged))
	for _, root := range merged {
		if _, dup := seen[root.ID]; dup {
			continue
		}
		seen[root.ID] = struct{}{}
		status.ReadyRoots = append(status.ReadyRoots, root)
	}
	status.ReadyRoots = m.filterReadyRoots(status.ReadyRoots, records, &status.Warnings)
	return status
}

// combineSelectedCapabilityRoots mirrors Rust combine_selected_capability_roots
// (#39746): a matching live attachment root (same root id and environment id)
// refreshes the persisted thread-owned location, while persisted roots remain
// when the executor reports none. Attachment roots are then appended in
// selection order; duplicates are dropped by the caller.
func combineSelectedCapabilityRoots(threadRoots []SelectedCapabilityRoot, attachmentRoots []SelectedCapabilityRoot) []SelectedCapabilityRoot {
	combined := make([]SelectedCapabilityRoot, 0, len(threadRoots)+len(attachmentRoots))
	for _, threadRoot := range threadRoots {
		replacement := threadRoot
		if threadRoot.Location.Type == CapabilityRootLocationEnvironment {
			for _, attachmentRoot := range attachmentRoots {
				if attachmentRoot.ID != threadRoot.ID ||
					attachmentRoot.Location.Type != CapabilityRootLocationEnvironment ||
					attachmentRoot.Location.EnvironmentID != threadRoot.Location.EnvironmentID {
					continue
				}
				replacement = attachmentRoot
				break
			}
		}
		combined = append(combined, replacement)
	}
	combined = append(combined, attachmentRoots...)
	return combined
}

// readyAttachmentRoots returns the selected capability roots installed by
// ready provisioning reports on all managed environments.
func (m *EnvironmentManager) readyAttachmentRoots(records map[string]EnvironmentRecord) []SelectedCapabilityRoot {
	var roots []SelectedCapabilityRoot
	for _, record := range records {
		if record.Provisioning == nil {
			continue
		}
		_, readyInfo, _ := record.Provisioning.Current()
		if readyInfo == nil {
			continue
		}
		roots = append(roots, cloneSelectedCapabilityRoots(readyInfo.SelectedCapabilityRoots)...)
	}
	return roots
}

// filterReadyRoots keeps roots whose environment is ready, emitting warnings
// for missing or failed environments. Starting or recovering environments are
// silently omitted.
func (m *EnvironmentManager) filterReadyRoots(roots []SelectedCapabilityRoot, records map[string]EnvironmentRecord, warnings *[]string) []SelectedCapabilityRoot {
	readiness := make(map[string]bool, len(roots))
	emitted := make(map[string]bool, len(roots))
	out := make([]SelectedCapabilityRoot, 0, len(roots))
	for _, root := range roots {
		if root.Location.Type != CapabilityRootLocationEnvironment {
			out = append(out, root)
			continue
		}
		environmentID := root.Location.EnvironmentID
		// The primary local environment is always considered ready for
		// capability-root inspection, matching Rust's always-present local
		// environment.
		if environmentID == "" || environmentID == "local" {
			out = append(out, root)
			continue
		}
		ready, known := readiness[environmentID]
		if !known {
			record, exists := records[environmentID]
			switch {
			case !exists:
				ready = false
				*warnings = append(*warnings, fmt.Sprintf("selected capability root `%s` references unavailable environment `%s`", root.ID, environmentID))
				emitted[environmentID] = true
			case record.Provisioning == nil:
				// Ordinary environments connect eagerly; treat them as ready
				// only when info was overridden by a host report.
				ready = record.InfoOverride
			default:
				status, _, failure := record.Provisioning.Current()
				switch status {
				case ProvisioningReady:
					ready = true
				case ProvisioningFailed:
					ready = false
					*warnings = append(*warnings, fmt.Sprintf("selected capability environment `%s` is unavailable: %s", environmentID, failure))
					emitted[environmentID] = true
				default:
					ready = false
				}
			}
			readiness[environmentID] = ready
		}
		if !ready && !emitted[environmentID] {
			// Starting/recovering environments are omitted without a warning.
			continue
		}
		if ready {
			out = append(out, root)
		}
	}
	return out
}

func (m *EnvironmentManager) SetInfo(environmentID string, shell EnvironmentShellInfo, cwd string) error {
	if strings.TrimSpace(environmentID) == "" {
		return fmt.Errorf("%w: environmentId is required", ErrInvalidEnvironmentRequest)
	}
	if err := shell.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record := m.records[environmentID]
	if record.EnvironmentID == "" {
		record.EnvironmentID = environmentID
	}
	if record.InstanceID == "" {
		record.InstanceID = uuid.NewString()
	}
	record.Shell = shell
	record.CWD = pathURI(cwd)
	record.InfoOverride = true
	m.records[environmentID] = record
	// Keep the captured generation in sync with host-reported readiness so a
	// previously captured selection observes an InfoOverride it reported.
	if instanceID := strings.TrimSpace(record.InstanceID); instanceID != "" {
		if m.capturedInstances == nil {
			m.capturedInstances = map[string]EnvironmentRecord{}
		}
		m.capturedInstances[instanceID] = cloneEnvironmentRecord(record)
	}
	return nil
}

func (m *EnvironmentManager) Info(params *EnvironmentInfoParams) (*EnvironmentInfoResponse, error) {
	return m.InfoContext(context.Background(), params)
}

func (m *EnvironmentManager) InfoContext(ctx context.Context, params *EnvironmentInfoParams) (*EnvironmentInfoResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	record, ok := m.records[params.EnvironmentID]
	defaultShell := m.defaultShell
	defaultCWD := cloneString(m.defaultCWD)
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: unknown environment id `%s`", ErrInvalidEnvironmentRequest, params.EnvironmentID)
	}
	if record.Provisioning != nil {
		status, _, failure := record.Provisioning.Current()
		switch status {
		case ProvisioningPending:
			return nil, fmt.Errorf("failed to get info for environment `%s`: environment is still provisioning", params.EnvironmentID)
		case ProvisioningFailed:
			return nil, fmt.Errorf("failed to get info for environment `%s`: environment provisioning failed: %s", params.EnvironmentID, failure)
		case ProvisioningReady:
			// Provisioning succeeded; fall through to the normal connection path.
		}
	}
	if !record.InfoOverride {
		attemptCtx, attempt := m.beginConnectionAttempt(ctx, params.EnvironmentID)
		info, err := fetchRemoteEnvironmentInfo(attemptCtx, &record, attempt)
		if err != nil {
			return nil, fmt.Errorf("failed to get info for environment `%s`: %w", params.EnvironmentID, err)
		}
		m.cacheEnvironmentInfo(params.EnvironmentID, info)
		return info, nil
	}
	shell := record.Shell
	if strings.TrimSpace(shell.Name) == "" {
		shell = defaultShell
	}
	cwd := record.CWD
	if cwd == nil {
		cwd = defaultCWD
	}
	userHomeDir := ""
	if home, err := os.UserHomeDir(); err == nil {
		userHomeDir = home
	}
	info := &EnvironmentInfoResponse{
		Shell:                shell,
		CWD:                  cloneString(cwd),
		PlatformOS:           runtime.GOOS,
		UserHomeDir:          userHomeDir,
		TemporaryDirectories: execserverclient.LocalTemporaryDirectories(stringPtrValue(cwd)),
	}
	m.cacheEnvironmentInfo(params.EnvironmentID, info)
	return info, nil
}

func (m *EnvironmentManager) Status(params *EnvironmentStatusParams) (*EnvironmentStatusResponse, error) {
	return m.StatusContext(context.Background(), params)
}

func (m *EnvironmentManager) StatusContext(ctx context.Context, params *EnvironmentStatusParams) (*EnvironmentStatusResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	record, ok := m.records[params.EnvironmentID]
	m.mu.Unlock()
	if !ok {
		return &EnvironmentStatusResponse{
			Status: EnvironmentStatusUnknown,
			Error:  environmentStringPtr(fmt.Sprintf("unknown environment id `%s`", params.EnvironmentID)),
		}, nil
	}
	if record.Provisioning != nil {
		status, _, failure := record.Provisioning.Current()
		switch status {
		case ProvisioningPending:
			// Delay connection attempts until provisioning completes.
			return &EnvironmentStatusResponse{Status: EnvironmentStatusPending}, nil
		case ProvisioningFailed:
			// Report the provisioning failure without starting a connection.
			// Rust surfaces the same wrapped message via
			// ExecServerError::ProvisioningFailed ("environment unavailable: ...").
			return &EnvironmentStatusResponse{
				Status: EnvironmentStatusDisconnected,
				Error:  environmentStringPtr("environment unavailable: " + failure),
			}, nil
		case ProvisioningReady:
			// Provisioning succeeded; attempt the connection below.
		}
	}
	if record.InfoOverride {
		return &EnvironmentStatusResponse{Status: EnvironmentStatusReady}, nil
	}
	if strings.TrimSpace(record.ExecServerURL) == "" && record.NoiseProvider == nil && !recordUsesStdioTransport(&record) {
		return &EnvironmentStatusResponse{Status: EnvironmentStatusPending}, nil
	}
	attemptCtx, attempt := m.beginConnectionAttempt(ctx, params.EnvironmentID)
	m.beginEnvironmentConnection(params.EnvironmentID)
	status, err := fetchRemoteEnvironmentStatus(attemptCtx, &record, attempt)
	// Rust #65679: a reached exec-server leaves the environment connected even
	// when the server reports its own environment as pending, while a transport
	// failure is the live outage an attached environment reports as offline.
	m.finishEnvironmentConnection(params.EnvironmentID, err == nil)
	if err != nil {
		return &EnvironmentStatusResponse{
			Status: EnvironmentStatusDisconnected,
			Error:  environmentStringPtr(err.Error()),
		}, nil
	}
	if status == nil || status.Status == "" {
		return &EnvironmentStatusResponse{Status: EnvironmentStatusReady}, nil
	}
	return status, nil
}

// beginEnvironmentConnection marks one status check as connecting the
// environment.
func (m *EnvironmentManager) beginEnvironmentConnection(environmentID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.connections[environmentID]
	if state == nil {
		state = &environmentConnectionState{}
		m.connections[environmentID] = state
	}
	state.inFlight++
}

// finishEnvironmentConnection records the outcome of one status check.
func (m *EnvironmentManager) finishEnvironmentConnection(environmentID string, connected bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.connections[environmentID]
	if state == nil {
		return
	}
	if state.inFlight > 0 {
		state.inFlight--
	}
	if connected {
		state.attached = true
	}
	state.connected = connected
}

// AttachedStatus reports the model-visible status of an attached environment:
// ready while its last check reached the exec-server, reconnecting while a
// check is in flight, and offline after a lost connection (Rust #65679
// EnvironmentStatus::attached). The boolean is false when the environment never
// attached, so callers keep their startup status.
func (m *EnvironmentManager) AttachedStatus(environmentID string) (EnvironmentAttachedStatus, bool) {
	if m == nil {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.connections[environmentID]
	if state == nil || !state.attached {
		return "", false
	}
	switch {
	case state.inFlight > 0:
		return EnvironmentAttachedReconnecting, true
	case state.connected:
		return EnvironmentAttachedReady, true
	default:
		return EnvironmentAttachedOffline, true
	}
}

// LocalShell returns the shell of the implicit local environment, which local
// launches run under when no provider default is configured (Rust's detected
// default shell).
func (m *EnvironmentManager) LocalShell() EnvironmentShellInfo {
	if m == nil {
		return EnvironmentShellInfo{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.defaultShell
}

// DefaultEnvironmentID returns the provider-selected default environment, when
// one is configured and is not the implicit local environment.
func (m *EnvironmentManager) DefaultEnvironmentID() (string, bool) {
	if m == nil {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasProvider || m.providerDefault.Kind != execserverclient.EnvironmentDefaultID {
		return "", false
	}
	id := strings.TrimSpace(m.providerDefault.ID)
	if id == "" || id == execserverclient.LocalEnvironmentID {
		return "", false
	}
	return id, true
}

// DefaultEnvironmentIDs returns the ordered environment selection used for
// new thread startup (Rust #60655 EnvironmentManager::default_environment_ids):
// the provider default first, followed by every other registered environment.
// LocalSelectable reports whether the provider snapshot registered the local
// environment and it may be selected explicitly in a thread environment list.
func (m *EnvironmentManager) LocalSelectable() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasProvider && m.includeLocal
}

func (m *EnvironmentManager) DefaultEnvironmentIDs() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasProvider {
		return nil
	}
	if m.providerDefault.Kind != execserverclient.EnvironmentDefaultID {
		return nil
	}
	defaultID := strings.TrimSpace(m.providerDefault.ID)
	if defaultID == "" {
		return nil
	}
	if defaultID == execserverclient.LocalEnvironmentID && !m.includeLocal {
		return nil
	}
	ids := make([]string, 0, len(m.records)+1)
	ids = append(ids, defaultID)
	others := make([]string, 0, len(m.records))
	for id := range m.records {
		id = strings.TrimSpace(id)
		if id == "" || id == defaultID {
			continue
		}
		others = append(others, id)
	}
	sort.Strings(others)
	return append(ids, others...)
}

func (m *EnvironmentManager) Remove(environmentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.records[environmentID]; !ok {
		return false
	}
	m.cancelConnectionAttempts(environmentID)
	delete(m.records, environmentID)
	return true
}

func (m *EnvironmentManager) List() []EnvironmentRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]EnvironmentRecord, 0, len(m.records))
	for _, record := range m.records {
		out = append(out, cloneEnvironmentRecord(record))
	}
	for i := 1; i < len(out); i++ {
		current := out[i]
		j := i - 1
		for j >= 0 && out[j].EnvironmentID > current.EnvironmentID {
			out[j+1] = out[j]
			j--
		}
		out[j+1] = current
	}
	return out
}

// CaptureExecutor records the current executor instance selected by a turn.
// The returned instance ID is internal selection metadata and lets descendants
// keep using this executor even if the registry later replaces the same ID.
func (m *EnvironmentManager) CaptureExecutor(environmentID string) (*EnvironmentRecord, string, bool) {
	if m == nil {
		return nil, "", false
	}
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return nil, "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[environmentID]
	if !ok {
		return nil, "", false
	}
	if strings.TrimSpace(record.InstanceID) == "" {
		record.InstanceID = uuid.NewString()
		m.records[environmentID] = record
	}
	instanceID := strings.TrimSpace(record.InstanceID)
	if m.capturedInstances == nil {
		m.capturedInstances = map[string]EnvironmentRecord{}
	}
	m.capturedInstances[instanceID] = cloneEnvironmentRecord(record)
	cloned := cloneEnvironmentRecord(record)
	return &cloned, instanceID, true
}

// RecordInstance returns a captured executor instance. An empty instance ID
// falls back to the current registration for older selections.
func (m *EnvironmentManager) RecordInstance(environmentID, instanceID string) (*EnvironmentRecord, bool) {
	if m == nil {
		return nil, false
	}
	environmentID = strings.TrimSpace(environmentID)
	instanceID = strings.TrimSpace(instanceID)
	if instanceID == "" {
		return m.Record(environmentID)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.capturedInstances[instanceID]
	if !ok || strings.TrimSpace(record.EnvironmentID) != environmentID {
		return nil, false
	}
	cloned := cloneEnvironmentRecord(record)
	return &cloned, true
}

func (m *EnvironmentManager) Record(environmentID string) (*EnvironmentRecord, bool) {
	if m == nil {
		return nil, false
	}
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if environmentID == execserverclient.LocalEnvironmentID && m.hasProvider && m.includeLocal {
		local := EnvironmentRecord{
			EnvironmentID: execserverclient.LocalEnvironmentID,
			Shell:         m.defaultShell,
			CWD:           cloneString(m.defaultCWD),
			HTTPClient:    m.httpClient,
		}
		return &local, true
	}
	record, ok := m.records[environmentID]
	if !ok {
		return nil, false
	}
	cloned := cloneEnvironmentRecord(record)
	return &cloned, true
}

func pathURI(path string) *string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if strings.HasPrefix(path, "file://") {
		return &path
	}
	cleaned, err := filepath.Abs(path)
	if err != nil {
		cleaned = filepath.Clean(path)
	}
	cleaned = filepath.ToSlash(cleaned)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	value := "file://" + cleaned
	return &value
}

func cloneUint64Ptr(value *uint64) *uint64 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneEnvironmentRecord(record EnvironmentRecord) EnvironmentRecord {
	record.ConnectTimeoutMS = cloneUint64Ptr(record.ConnectTimeoutMS)
	record.CWD = cloneString(record.CWD)
	record.ExecServerHeaders = record.ExecServerHeaders.Clone()
	return record
}

func cloneEnvironmentReadyInfo(info *EnvironmentReadyInfo) *EnvironmentReadyInfo {
	if info == nil {
		return nil
	}
	clone := *info
	clone.SelectedCapabilityRoots = cloneSelectedCapabilityRoots(info.SelectedCapabilityRoots)
	return &clone
}

func cloneSelectedCapabilityRoots(roots []SelectedCapabilityRoot) []SelectedCapabilityRoot {
	if roots == nil {
		return nil
	}
	out := make([]SelectedCapabilityRoot, len(roots))
	copy(out, roots)
	return out
}

func environmentStringPtr(value string) *string {
	return &value
}

type execServerJSONRPCRequest struct {
	JSONRPC string `json:"jsonrpc,omitempty"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type execServerJSONRPCResponse struct {
	ID     RequestID        `json:"id"`
	Result json.RawMessage  `json:"result,omitempty"`
	Error  *ResponseError   `json:"error,omitempty"`
	Method string           `json:"method,omitempty"`
	Params *json.RawMessage `json:"params,omitempty"`
}

func fetchRemoteEnvironmentInfo(ctx context.Context, record *EnvironmentRecord, attempt *connectionAttempt) (*EnvironmentInfoResponse, error) {
	if record == nil {
		return nil, errors.New("environment record is nil")
	}
	defer attempt.release()
	defer attempt.finishUnsuccessful()
	ctx, cancel := context.WithTimeout(ctx, environmentConnectDeadlineForRecord(record))
	defer cancel()
	if record.NoiseProvider != nil {
		client, err := execserverclient.DialNoiseRendezvousClient(ctx, record.NoiseProvider, provisionedNoiseDialOptions(record, "codex-go"))
		if err != nil {
			return nil, err
		}
		attempt.succeed()
		defer client.Close()
		info, err := client.EnvironmentInfo(ctx)
		if err != nil {
			return nil, err
		}
		response := &EnvironmentInfoResponse{
			Shell:                EnvironmentShellInfo{Name: info.Shell.Name, Path: info.Shell.Path},
			CWD:                  cloneString(info.CWD),
			PlatformOS:           info.PlatformOS,
			UserHomeDir:          strings.TrimSpace(info.UserHomeDir),
			TemporaryDirectories: append([]string(nil), info.TemporaryDirectories...),
			Capabilities:         info.Capabilities,
		}
		if err := response.Shell.Validate(); err != nil {
			return nil, err
		}
		return response, nil
	}
	if recordUsesStdioTransport(record) {
		// A record configured with a program (environments.toml `program`
		// entries) is reached through the shared stdio client transport.
		client, err := execserverclient.DialClientWithOptions(ctx, strings.TrimSpace(record.ExecServerURL), execServerClientOptions(record, "codex-go"))
		if err != nil {
			return nil, err
		}
		attempt.succeed()
		defer client.Close()
		info, err := client.EnvironmentInfo(ctx)
		if err != nil {
			return nil, err
		}
		response := &EnvironmentInfoResponse{
			Shell:                EnvironmentShellInfo{Name: info.Shell.Name, Path: info.Shell.Path},
			CWD:                  cloneString(info.CWD),
			PlatformOS:           info.PlatformOS,
			UserHomeDir:          strings.TrimSpace(info.UserHomeDir),
			TemporaryDirectories: append([]string(nil), info.TemporaryDirectories...),
			Capabilities:         info.Capabilities,
		}
		if err := response.Shell.Validate(); err != nil {
			return nil, err
		}
		return response, nil
	}
	conn, _, err := websocket.Dial(ctx, record.ExecServerURL, execServerDialOptions(record))
	if err != nil {
		return nil, err
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params: map[string]any{
			"clientName": "codex-go",
		},
	}); err != nil {
		return nil, err
	}
	if _, err := readExecServerResponse(ctx, conn, 1); err != nil {
		return nil, err
	}
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		Method:  "initialized",
	}); err != nil {
		return nil, err
	}
	attempt.succeed()
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		ID:      2,
		Method:  "environment/info",
	}); err != nil {
		return nil, err
	}
	result, err := readExecServerResponse(ctx, conn, 2)
	if err != nil {
		return nil, err
	}
	var info EnvironmentInfoResponse
	if err := json.Unmarshal(result, &info); err != nil {
		return nil, err
	}
	if err := info.Shell.Validate(); err != nil {
		return nil, err
	}
	return &info, nil
}

func fetchRemoteEnvironmentStatus(ctx context.Context, record *EnvironmentRecord, attempt *connectionAttempt) (*EnvironmentStatusResponse, error) {
	if record == nil {
		return nil, errors.New("environment record is nil")
	}
	defer attempt.release()
	defer attempt.finishUnsuccessful()
	ctx, cancel := context.WithTimeout(ctx, environmentConnectDeadlineForRecord(record))
	defer cancel()
	if record.NoiseProvider != nil {
		client, err := execserverclient.DialNoiseRendezvousClient(ctx, record.NoiseProvider, provisionedNoiseDialOptions(record, "codex-go"))
		if err != nil {
			return nil, err
		}
		attempt.succeed()
		defer client.Close()
		status, err := client.EnvironmentStatus(ctx)
		if err != nil {
			return nil, err
		}
		return &EnvironmentStatusResponse{Status: EnvironmentStatusKind(status.Status)}, nil
	}
	if recordUsesStdioTransport(record) {
		client, err := execserverclient.DialClientWithOptions(ctx, "", execServerClientOptions(record, "codex-go"))
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &EnvironmentStatusResponse{Status: EnvironmentStatusPending}, nil
			}
			return nil, err
		}
		attempt.succeed()
		defer client.Close()
		status, err := client.EnvironmentStatus(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &EnvironmentStatusResponse{Status: EnvironmentStatusPending}, nil
			}
			return nil, err
		}
		return &EnvironmentStatusResponse{Status: EnvironmentStatusKind(status.Status)}, nil
	}
	conn, _, err := websocket.Dial(ctx, record.ExecServerURL, execServerDialOptions(record))
	if err != nil {
		return nil, err
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params: map[string]any{
			"clientName": "codex-go",
		},
	}); err != nil {
		return nil, err
	}
	if _, err := readExecServerResponse(ctx, conn, 1); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &EnvironmentStatusResponse{Status: EnvironmentStatusPending}, nil
		}
		return nil, err
	}
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		Method:  "initialized",
	}); err != nil {
		return nil, err
	}
	attempt.succeed()
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		ID:      2,
		Method:  "environment/status",
	}); err != nil {
		return nil, err
	}
	result, err := readExecServerResponse(ctx, conn, 2)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &EnvironmentStatusResponse{Status: EnvironmentStatusPending}, nil
		}
		return nil, err
	}
	var status EnvironmentStatusResponse
	if err := json.Unmarshal(result, &status); err != nil {
		return nil, err
	}
	if status.Status == "" {
		status.Status = EnvironmentStatusReady
	}
	return &status, nil
}

func environmentConnectTimeout(connectTimeoutMS *uint64) time.Duration {
	if connectTimeoutMS == nil {
		return defaultEnvironmentConnectTimeout
	}
	timeout := time.Duration(*connectTimeoutMS) * time.Millisecond
	if timeout <= 0 {
		return defaultEnvironmentConnectTimeout
	}
	return timeout
}

// provisionedReady reports whether the record is a provisioned (deferred)
// environment whose provisioning has completed successfully, so its executor
// may still be resuming. Rust keeps the same record from Pending through Ready
// (EnvironmentManager::report_environment_provisioning_status) and only then
// dials it over the Deferred Noise transport.
func (record *EnvironmentRecord) provisionedReady() bool {
	if record == nil || record.Provisioning == nil {
		return false
	}
	status, _, _ := record.Provisioning.Current()
	return status == ProvisioningReady
}

// environmentConnectDeadlineForRecord bounds one environment request. Rust
// #48575 lets the initial connection to a provisioned environment wait out a
// resuming executor for a fixed five-minute window, so the whole request gets
// that window instead of the ordinary connect timeout; every other record keeps
// the existing timeout verbatim.
func environmentConnectDeadlineForRecord(record *EnvironmentRecord) time.Duration {
	if record.provisionedReady() {
		return execserverclient.ProvisionedEnvironmentConnectTimeout()
	}
	return environmentConnectTimeout(record.ConnectTimeoutMS)
}

// provisionedNoiseDialOptions builds the Noise dial options for one record. A
// provisioned environment marks its initial connection so the executor has the
// five-minute `environment_offline` window (Rust #48575); ordinary records keep
// the default four-attempt / fourteen-second retry limits.
func provisionedNoiseDialOptions(record *EnvironmentRecord, clientName string) execserverclient.DialClientOptions {
	options := execserverclient.DialClientOptions{ClientName: clientName}
	if record == nil {
		return options
	}
	options.HTTPClient = record.HTTPClient
	options.InitializeTimeout = environmentInitializeTimeout(record)
	if record.provisionedReady() {
		options.Provisioned = true
	}
	return options
}

// environmentInitializeTimeout carries an environments.toml
// `initialize_timeout_sec` value into the exec-server dial options. Zero keeps
// the exec-server client's default.
func environmentInitializeTimeout(record *EnvironmentRecord) time.Duration {
	if record == nil || record.InitializeTimeoutMS == nil {
		return 0
	}
	return time.Duration(*record.InitializeTimeoutMS) * time.Millisecond
}

func writeExecServerJSON(ctx context.Context, conn *websocket.Conn, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, data)
}

// execServerRPCError is an exec-server JSON-RPC error response from the
// websocket transport. It keeps the previous message formatting and carries the
// server's code so callers can classify filesystem outcomes.
type execServerRPCError struct {
	RequestID int
	Code      int
	Message   string
}

func (e *execServerRPCError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Message) != "" {
		return e.Message
	}
	return fmt.Sprintf("exec-server request %d failed with code %d", e.RequestID, e.Code)
}

func readExecServerResponse(ctx context.Context, conn *websocket.Conn, id int) (json.RawMessage, error) {
	for {
		messageType, data, err := conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		if messageType != websocket.MessageText && messageType != websocket.MessageBinary {
			continue
		}
		var response execServerJSONRPCResponse
		if err := json.Unmarshal(data, &response); err != nil {
			return nil, err
		}
		if response.ID.String() != fmt.Sprint(id) {
			continue
		}
		if response.Error != nil {
			// The typed error keeps the previous message while exposing the code, so
			// callers can classify filesystem outcomes (Rust maps
			// io::ErrorKind::NotFound through the same classification).
			return nil, &execServerRPCError{RequestID: id, Code: response.Error.Code, Message: response.Error.Message}
		}
		if len(response.Result) == 0 {
			return []byte("{}"), nil
		}
		return response.Result, nil
	}
}
