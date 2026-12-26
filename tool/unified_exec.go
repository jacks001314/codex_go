package tool

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	osexec "os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"codex_go/envutil"
	"codex_go/execpolicy"
	"codex_go/execserver"
	"codex_go/network"
	"codex_go/protocol"
	"codex_go/sandbox"
	"codex_go/utils"

	"github.com/google/uuid"
)

const (
	unifiedExecMinYieldMS            uint64 = 250
	unifiedExecWindowsInitialYieldMS uint64 = 10_000
	unifiedExecMinEmptyPollYieldMS   uint64 = 5_000
	unifiedExecMaxYieldMS            uint64 = 30_000
	unifiedExecDefaultMaxEmptyPollMS uint64 = 300_000
	unifiedExecDefaultMaxProcesses          = 64
	unifiedExecInterrupt                    = "\x03"
	unifiedExecTrailingOutputGrace          = 100 * time.Millisecond
	unifiedExecPostExitCloseWait            = 500 * time.Millisecond
	unifiedExecEarlyExitGrace               = 150 * time.Millisecond
	unifiedExecOutputDeltaMaxBytes          = 8192
	unifiedExecMaxOutputDeltas              = 10_000
)

var (
	unifiedExecRemoteRecoveryTimeout = 25 * time.Second
	unifiedExecRemoteRecoveryRetry   = 100 * time.Millisecond
)

var (
	ErrUnifiedExecUnknownProcess = errors.New("unknown process id")
	ErrUnifiedExecProcessLimit   = errors.New("unified exec process limit reached")
	ErrUnifiedExecStdinClosed    = errors.New("stdin is closed for this session; rerun exec_command with tty=true to keep stdin open")
	// ErrUnifiedExecCancelled reports a terminal interaction whose turn was
	// cancelled while its approval was pending (Rust #65036). The executor
	// publishes it as an aborted call instead of a failed write.
	ErrUnifiedExecCancelled        = errors.New("terminal interaction cancelled with its turn")
	startUnifiedExecWindowsSandbox = startUnifiedExecWindowsSandboxCommand
)

// UnifiedExecStdinApprovalError surfaces a rejected fresh approval required
// before writing input to an escalated terminal (Rust #40978 write_stdin
// approval). The executor maps it to a "write_stdin rejected: ..." message.
type UnifiedExecStdinApprovalError struct {
	Message string
}

func (e *UnifiedExecStdinApprovalError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return "write_stdin approval required"
	}
	return e.Message
}

type UnifiedExecManager struct {
	mu                      sync.Mutex
	nextID                  int
	maxProcesses            int
	maxEmptyPollYieldTimeMS atomic.Uint64
	processes               map[int]*unifiedExecProcess
	pausedThreads           map[string]chan struct{}
	// writeStdinApproval, when set, is invoked before non-empty stdin is
	// written to an escalated terminal (Rust #40978/#41328). The callback
	// receives the terminal's launch facts so the app-server layer can resolve
	// the per-turn write_stdin_approval feature flag, compare the launch policy
	// with the current one, and route a fresh approval. Returning an error
	// rejects the write.
	writeStdinApproval WriteStdinApprovalFunc
	// spanSink opens the pipeline's lifecycle spans (Rust #45505); nil leaves
	// the pipeline untraced.
	spanSink UnifiedExecSpanSink
	// launchFailureMu guards admission and draining for process-creation
	// failure events. Close seals admission and waits for every publication
	// that entered first (Rust #64346 launch_failure_writes).
	launchFailureMu     sync.Mutex
	launchFailureCond   *sync.Cond
	launchFailureWrites int
	launchFailureClosed bool
}

// WriteStdinApprovalRequest carries a terminal input review's inputs, mirroring
// Rust's ApprovalAction::WriteStdin (Rust #40978/#41328).
type WriteStdinApprovalRequest struct {
	ProcessID int
	// CallID is the write_stdin call being reviewed; LaunchCallID is the call
	// that opened the terminal (Rust's approval_id and id).
	CallID        string
	LaunchCallID  string
	ThreadID      string
	TurnID        string
	EnvironmentID string
	Chars         string
	CWD           string
	TTY           bool
	// SandboxPermissions / AdditionalPermissions / InternalPermissions /
	// PermissionProfile are the terminal's retained launch facts (Rust
	// TerminalPermissions). InternalPermissions are the runtime's own grants,
	// which Rust's review rule does not treat as agent-requested (#48073).
	SandboxPermissions    sandbox.SandboxPermissions
	AdditionalPermissions *sandbox.AdditionalPermissionProfile
	InternalPermissions   *sandbox.AdditionalPermissionProfile
	PermissionProfile     *sandbox.PermissionProfile
	// OriginalCommand is the command that launched the terminal (Rust #57758);
	// the review names it so the reviewer sees what the input reaches.
	OriginalCommand string
	// Escalated reports that the launch bypassed the sandbox.
	Escalated bool
	// ManagedNetwork reports that the launch enforced an environment-owned
	// network policy (Rust TerminalPolicy::environment_network).
	ManagedNetwork bool
}

// WriteStdinApprovalFunc reviews terminal input before it is written.
type WriteStdinApprovalFunc func(ctx context.Context, request *WriteStdinApprovalRequest) error

// unifiedExecLaunchFacts captures the launch-time permission facts Rust's
// TerminalPermissions keeps for later write_stdin reviews.
type unifiedExecLaunchFacts struct {
	launchSandboxPermissions sandbox.SandboxPermissions
	additionalPermissions    *sandbox.AdditionalPermissionProfile
	internalPermissions      *sandbox.AdditionalPermissionProfile
	permissionProfile        *sandbox.PermissionProfile
	environmentID            string
	managedNetwork           bool
}

func unifiedExecLaunchFactsFromRequest(req *ShellRequest) unifiedExecLaunchFacts {
	if req == nil {
		return unifiedExecLaunchFacts{}
	}
	environmentID := strings.TrimSpace(req.UnifiedExecEnvironmentID)
	if environmentID == "" {
		environmentID = "local"
	}
	return unifiedExecLaunchFacts{
		launchSandboxPermissions: req.SandboxPermissions,
		additionalPermissions:    req.AdditionalPermissions,
		internalPermissions:      req.InternalPermissions,
		permissionProfile:        req.PermissionProfile,
		environmentID:            environmentID,
		managedNetwork:           req.EnforceManagedNetwork,
	}
}

// shellRequestEscalated reports whether a unified exec command escalated
// sandboxing required by its ambient policy (Rust #40978 SandboxAttempt
// is_escalated). A request that explicitly used require_escalated bypasses the
// default sandbox, so subsequent non-empty stdin writes may need a fresh
// approval when the write_stdin_approval feature is enabled.
func shellRequestEscalated(req *ShellRequest) bool {
	return req != nil && req.SandboxPermissions == sandbox.SandboxPermissionsRequireEscalated
}

// SetWriteStdinApproval installs the callback that the app-server layer wires
// to route a fresh `writeStdin` approval for escalated terminals (Rust #40978).
func (m *UnifiedExecManager) SetWriteStdinApproval(fn WriteStdinApprovalFunc) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writeStdinApproval = fn
}

// execEnvPolicyFromShellPolicy converts a codexexec EnvPolicy into the
// exec-server wire form. Pattern lists are carried as their raw pattern
// strings (the server wildcard-matches them); the default-excludes flag
// mirrors CreateEnv's nil-means-true default.
func execEnvPolicyFromShellPolicy(policy *execpolicy.EnvPolicy) *execserver.ExecEnvPolicy {
	out := &execserver.ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true}
	if policy == nil {
		return out
	}
	if strings.TrimSpace(policy.Inherit) != "" {
		out.Inherit = policy.Inherit
	}
	if policy.IgnoreDefaultExcludes != nil {
		out.IgnoreDefaultExcludes = *policy.IgnoreDefaultExcludes
	}
	for i := range policy.Exclude {
		out.Exclude = append(out.Exclude, policy.Exclude[i].Value)
	}
	for i := range policy.IncludeOnly {
		out.IncludeOnly = append(out.IncludeOnly, policy.IncludeOnly[i].Value)
	}
	out.Set = policy.Set
	return out
}

func (m *UnifiedExecManager) SetThreadElicitationPaused(threadID string, paused bool) {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	threadID = strings.TrimSpace(threadID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pausedThreads == nil {
		m.pausedThreads = map[string]chan struct{}{}
	}
	gate := m.pausedThreads[threadID]
	if paused {
		if gate == nil {
			m.pausedThreads[threadID] = make(chan struct{})
		}
		return
	}
	if gate != nil {
		close(gate)
		delete(m.pausedThreads, threadID)
	}
}

func (m *UnifiedExecManager) ThreadElicitationPaused(threadID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pausedThreads[strings.TrimSpace(threadID)] != nil
}

func (m *UnifiedExecManager) waitForThreadElicitation(ctx context.Context, threadID string) error {
	for {
		m.mu.Lock()
		gate := m.pausedThreads[strings.TrimSpace(threadID)]
		m.mu.Unlock()
		if gate == nil {
			return nil
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type UnifiedExecEventKind string

const (
	UnifiedExecEventBegin               UnifiedExecEventKind = "begin"
	UnifiedExecEventOutputDelta         UnifiedExecEventKind = "output_delta"
	UnifiedExecEventTerminalInteraction UnifiedExecEventKind = "terminal_interaction"
	UnifiedExecEventEnd                 UnifiedExecEventKind = "end"
)

type UnifiedExecEvent struct {
	Kind        UnifiedExecEventKind
	CallID      string
	Command     []string
	HookCommand string
	CWD         string
	// TTY reports whether the session was started with tty=true (Rust
	// Feature::UnifiedExecTty); it is set on the begin event.
	TTY       bool
	ProcessID int
	Output    string
	Input     string
	ExitCode  int
	Duration  time.Duration
	StartedAt time.Time
	TimedOut  bool
	// SandboxType is the executor-observed backend for a terminal event
	// (Rust #47568). Start events leave it nil because the backend is only
	// known once the process has launched.
	SandboxType *sandbox.SandboxType
}

type UnifiedExecEventSink func(UnifiedExecEvent)

type UnifiedExecProcessInfo struct {
	ItemID    string
	ProcessID int
	Command   string
	CWD       string
	ThreadID  string
	TurnID    string
}

func unifiedExecOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"chunk_id":             map[string]any{"type": "string", "description": "Chunk identifier included when the response reports one."},
			"wall_time_seconds":    map[string]any{"type": "number", "description": "Elapsed wall time spent waiting for output in seconds."},
			"exit_code":            map[string]any{"type": "number", "description": "Process exit code when the command finished during this call."},
			"session_id":           map[string]any{"type": "number", "description": "Session identifier to pass to write_stdin when the process is still running."},
			"original_token_count": map[string]any{"type": "number", "description": "Approximate token count before output truncation."},
			"output":               map[string]any{"type": "string", "description": "Command output text, possibly truncated."},
		},
		"required":             []string{"wall_time_seconds", "output"},
		"additionalProperties": false,
	}
}

type unifiedExecProcess struct {
	id int
	unifiedExecLaunchFacts
	callID                  string
	hookCommand             string
	tty                     bool
	cmd                     *osexec.Cmd
	stdin                   io.WriteCloser
	remote                  *execserver.Client
	remoteURL               string
	remoteProvider          execserver.NoiseRendezvousConnectProvider
	remoteInitializeTimeout time.Duration
	remoteHeaders           http.Header
	remoteHTTPClient        *http.Client
	remoteStdioCommand      *execserver.StdioExecServerCommand
	remoteSessionID         string
	remoteID                string
	remoteWrite             uint64
	remoteEvents            *execserver.ProcessEventSubscription
	networkPolicyDecider    network.ProxyPolicyDecider
	networkPolicyTimeout    time.Duration
	sandbox                 unifiedExecSandboxProcess
	sandboxType             *sandbox.SandboxType
	escalated               bool
	done                    chan struct{}
	eventDone               chan struct{}
	eventSink               UnifiedExecEventSink
	command                 []string
	cwd                     string
	startedAt               time.Time
	lastUsed                time.Time
	threadID                string
	turnID                  string

	mu            sync.Mutex
	interactionMu sync.Mutex
	interactions  atomic.Int32
	// initialExecActive keeps a session private until its initial exec_command
	// call returns the first result (Rust #59633 initial_exec_command_active).
	initialExecActive atomic.Bool
	eventMu           sync.Mutex
	output            *unifiedExecHeadTailBuffer
	transcript        *unifiedExecHeadTailBuffer
	eventPending      []byte
	emittedDeltas     int
	exited            bool
	// processExited reports that the executor or OS process has exited. It
	// can precede finalization while the output collector still records the
	// exit code (Rust #62557 state.has_exited).
	processExited bool
	// exitCodeKnown makes the exit status and code one state. Rust #63896
	// derives has_exited from the shared exit code, so callers never observe an
	// exited process before its code is available.
	exitCodeKnown bool
	exitCode      int
	waitErr       error
	timedOut      bool
	sandboxDenied bool
	eventsStarted bool
	pendingEvents []UnifiedExecEvent
	endOnce       sync.Once
}

type unifiedExecSandboxProcess interface {
	Wait() (int, error)
	Terminate() error
	Close() error
}

type startedUnifiedExecSandboxCommand struct {
	process unifiedExecSandboxProcess
	stdin   io.WriteCloser
	readers []io.ReadCloser
}

type WriteStdinArgs struct {
	SessionID       int    `json:"session_id"`
	Chars           string `json:"chars,omitempty"`
	YieldTimeMS     uint64 `json:"yield_time_ms,omitempty"`
	MaxOutputTokens *int   `json:"max_output_tokens,omitempty"`
	// CallID is the invoking write_stdin call, carried to the approval review
	// (Rust ApprovalAction::WriteStdin's approval_id). Internal-only.
	CallID string `json:"-"`
}

func NewUnifiedExecManager() *UnifiedExecManager {
	return NewUnifiedExecManagerWithOptions(unifiedExecDefaultMaxProcesses, unifiedExecDefaultMaxEmptyPollMS)
}

func NewUnifiedExecManagerWithOptions(maxProcesses int, maxEmptyPollYieldTimeMS uint64) *UnifiedExecManager {
	if maxProcesses <= 0 {
		maxProcesses = unifiedExecDefaultMaxProcesses
	}
	if maxEmptyPollYieldTimeMS < unifiedExecMinEmptyPollYieldMS {
		maxEmptyPollYieldTimeMS = unifiedExecMinEmptyPollYieldMS
	}
	manager := &UnifiedExecManager{
		nextID:       1,
		maxProcesses: maxProcesses,
		processes:    map[int]*unifiedExecProcess{},
	}
	manager.setMaxEmptyPollYieldTime(maxEmptyPollYieldTimeMS)
	return manager
}

func (m *UnifiedExecManager) setMaxEmptyPollYieldTime(maxEmptyPollYieldTimeMS uint64) {
	if m == nil {
		return
	}
	if maxEmptyPollYieldTimeMS < unifiedExecMinEmptyPollYieldMS {
		maxEmptyPollYieldTimeMS = unifiedExecMinEmptyPollYieldMS
	}
	m.maxEmptyPollYieldTimeMS.Store(maxEmptyPollYieldTimeMS)
}

// SetMaxEmptyPollYieldTime ports Rust
// UnifiedExecProcessManager::new(config.background_terminal_max_timeout): the
// configured background-terminal timeout caps how long a unified-exec call
// yields, clamped to the minimum empty-poll yield time.
func (m *UnifiedExecManager) SetMaxEmptyPollYieldTime(maxEmptyPollYieldTimeMS uint64) {
	if m == nil {
		return
	}
	m.setMaxEmptyPollYieldTime(maxEmptyPollYieldTimeMS)
}

func (m *UnifiedExecManager) Exec(ctx context.Context, req *ShellRequest, callID string) (*ShellResult, error) {
	if m == nil {
		return nil, errors.New("unified exec manager is nil")
	}
	if req == nil || len(req.Command) == 0 {
		return nil, errors.New("command is required")
	}
	if ctx != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
	}
	processID, err := m.allocateProcessID()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.UnifiedExecRemoteURL) != "" || req.UnifiedExecNoiseProvider != nil || req.UnifiedExecRemoteStdioCommand != nil {
		return m.execRemote(ctx, req, callID, processID)
	}
	if runtime.GOOS == "windows" && req.PermissionProfile != nil && !req.PermissionProfile.Disabled {
		return m.execWindowsSandbox(ctx, req, callID, processID)
	}
	command := req.Command
	launchEnv := shellRequestEnv(req)
	var snapshotReader *os.File
	if req.LocalShellSnapshot != nil {
		prepared, reader, prepareErr := prepareLocalShellSnapshot(ctx, &execserver.ExecParams{
			ProcessID:     fmt.Sprintf("unified-exec-%d", processID),
			Argv:          append([]string(nil), req.Command...),
			CWD:           req.CWD,
			Env:           launchEnv,
			ShellSnapshot: req.LocalShellSnapshot,
		}, launchEnv)
		if prepareErr != nil {
			m.releaseProcessID(processID)
			m.emitUnifiedExecLaunchFailure(req, callID, prepareErr)
			return nil, prepareErr
		}
		if prepared != nil {
			command = prepared.Argv
			launchEnv = prepared.Env
		}
		snapshotReader = reader
	}
	// Rust #64753: preparation can be cancelled, so the launch re-checks the
	// caller's cancellation after preparation and before the shell starts. A
	// cancelled launch reserves nothing and reports the ordinary abort result.
	if err := ctx.Err(); err != nil {
		if snapshotReader != nil {
			_ = snapshotReader.Close()
		}
		m.releaseProcessID(processID)
		return nil, err
	}
	cmd := osexec.Command(command[0], command[1:]...)
	cmd.Dir = req.CWD
	cmd.Env = envSlice(launchEnv)
	// Rust #48078: source the snapshot through an inherited descriptor and
	// release this process's copy once the child owns one.
	if snapshotReader != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, snapshotReader)
		defer func() { _ = snapshotReader.Close() }()
	}
	openSession := startUnifiedExecSessionTrace(m, req.UnifiedExecThreadID, req.UnifiedExecTurnID, callID)
	started, err := startUnifiedExecCommand(cmd, req.TTY)
	openSession.finish(err, ctx)
	if err != nil {
		m.releaseProcessID(processID)
		m.emitUnifiedExecLaunchFailure(req, callID, err)
		return nil, err
	}
	process := &unifiedExecProcess{
		id:                     processID,
		callID:                 callID,
		hookCommand:            req.HookCommand,
		tty:                    req.TTY,
		cmd:                    cmd,
		stdin:                  started.stdin,
		done:                   make(chan struct{}),
		eventDone:              make(chan struct{}),
		output:                 newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes),
		transcript:             newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes),
		eventSink:              req.UnifiedExecEventSink,
		command:                append([]string(nil), req.Command...),
		cwd:                    req.CWD,
		startedAt:              time.Now(),
		threadID:               req.UnifiedExecThreadID,
		turnID:                 req.UnifiedExecTurnID,
		unifiedExecLaunchFacts: unifiedExecLaunchFactsFromRequest(req),
		eventsStarted:          true,
		sandboxType:            req.ProcessSandboxType,
		escalated:              shellRequestEscalated(req),
	}
	process.lastUsed = process.startedAt
	m.mu.Lock()
	m.processes[processID] = process
	m.mu.Unlock()
	process.initialExecActive.Store(true)
	process.emitEvent(UnifiedExecEvent{
		Kind:        UnifiedExecEventBegin,
		CallID:      process.callID,
		Command:     append([]string(nil), process.command...),
		HookCommand: process.hookCommand,
		CWD:         process.cwd,
		TTY:         process.tty,
		ProcessID:   process.id,
		StartedAt:   process.startedAt,
	})

	var readers sync.WaitGroup
	for _, reader := range started.readers {
		if reader == nil {
			continue
		}
		readers.Add(1)
		go func(reader io.ReadCloser) {
			defer readers.Done()
			defer reader.Close()
			// Rust #41436: answer blocking terminal queries from TTY subprocesses.
			if process.tty && started.stdin != nil {
				reader = newTerminalQueryReader(reader, started.stdin)
			}
			_, _ = io.Copy(unifiedExecOutputWriter{process: process}, reader)
		}(reader)
	}
	go func() {
		err := cmd.Wait()
		waitForUnifiedExecOutputDrain(&readers, started.readers, localUnifiedExecOutputDrainGrace)
		process.finish(err)
	}()
	if req.TimeoutMS > 0 {
		go process.enforceTimeout(time.Duration(req.TimeoutMS) * time.Millisecond)
	}

	yield := clampUnifiedExecInitialYield(req.YieldTimeMS)
	result, err := m.collect(ctx, process, yield, req.MaxOutputTokens)
	process.initialExecActive.Store(false)
	return result, err
}

func (m *UnifiedExecManager) execWindowsSandbox(ctx context.Context, req *ShellRequest, callID string, processID int) (*ShellResult, error) {
	// Rust #41227: the elevated sandbox account cannot access Microsoft Store
	// PowerShell. Replace Store PowerShell with a compatible pwsh/powershell.exe
	// and ensure -NoProfile for local elevated sandbox commands.
	if len(req.Command) > 0 {
		preparedCommand := preparePowerShellCommandForWindowsSandbox(
			req.Command,
			DetectShellType(req.Command[0]),
			/*sandboxRequested*/ true,
			req.WindowsSandboxLevel,
			/*environmentIsRemote*/ false,
		)
		if !equalStringSlices(preparedCommand, req.Command) {
			copied := *req
			copied.Command = preparedCommand
			req = &copied
		}
	}
	openSession := startUnifiedExecSessionTrace(m, req.UnifiedExecThreadID, req.UnifiedExecTurnID, callID)
	started, err := startUnifiedExecWindowsSandbox(req)
	openSession.finish(err, ctx)
	if err != nil {
		m.releaseProcessID(processID)
		m.emitUnifiedExecLaunchFailure(req, callID, err)
		return nil, err
	}
	process := &unifiedExecProcess{
		id:                     processID,
		callID:                 callID,
		hookCommand:            req.HookCommand,
		tty:                    req.TTY,
		stdin:                  started.stdin,
		sandbox:                started.process,
		done:                   make(chan struct{}),
		eventDone:              make(chan struct{}),
		output:                 newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes),
		transcript:             newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes),
		eventSink:              req.UnifiedExecEventSink,
		command:                append([]string(nil), req.Command...),
		cwd:                    req.CWD,
		startedAt:              time.Now(),
		threadID:               req.UnifiedExecThreadID,
		turnID:                 req.UnifiedExecTurnID,
		unifiedExecLaunchFacts: unifiedExecLaunchFactsFromRequest(req),
		eventsStarted:          true,
		sandboxType:            req.ProcessSandboxType,
		escalated:              shellRequestEscalated(req),
	}
	process.lastUsed = process.startedAt
	m.mu.Lock()
	m.processes[processID] = process
	m.mu.Unlock()
	process.initialExecActive.Store(true)
	process.emitEvent(UnifiedExecEvent{
		Kind:        UnifiedExecEventBegin,
		CallID:      process.callID,
		Command:     append([]string(nil), process.command...),
		HookCommand: process.hookCommand,
		CWD:         process.cwd,
		ProcessID:   process.id,
		StartedAt:   process.startedAt,
	})
	var readers sync.WaitGroup
	for _, reader := range started.readers {
		if reader == nil {
			continue
		}
		readers.Add(1)
		go func(reader io.ReadCloser) {
			defer readers.Done()
			defer reader.Close()
			_, _ = io.Copy(unifiedExecOutputWriter{process: process}, reader)
		}(reader)
	}
	go func() {
		exitCode, waitErr := started.process.Wait()
		waitForUnifiedExecOutputDrain(&readers, started.readers, localUnifiedExecOutputDrainGrace)
		if closeErr := started.process.Close(); waitErr == nil && closeErr != nil {
			waitErr = closeErr
		}
		process.finishWithExit(waitErr, &exitCode)
	}()
	if req.TimeoutMS > 0 {
		go process.enforceTimeout(time.Duration(req.TimeoutMS) * time.Millisecond)
	}
	yield := clampUnifiedExecInitialYield(req.YieldTimeMS)
	result, err := m.collect(ctx, process, yield, req.MaxOutputTokens)
	process.initialExecActive.Store(false)
	return result, err
}

var localUnifiedExecOutputDrainGrace = 5 * time.Second

// waitForUnifiedExecOutputDrain bounds a local process's post-exit reader wait.
// A descendant can inherit stdout/stderr after the foreground process exits;
// remote executors intentionally keep waiting so buffered output is retained
// (Rust #52652).
func waitForUnifiedExecOutputDrain(readers *sync.WaitGroup, closers []io.ReadCloser, grace time.Duration) bool {
	if readers == nil {
		return false
	}
	done := make(chan struct{})
	go func() {
		readers.Wait()
		close(done)
	}()
	if grace <= 0 {
		<-done
		return false
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		return false
	case <-timer.C:
		for _, closer := range closers {
			if closer != nil {
				_ = closer.Close()
			}
		}
		<-done
		return true
	}
}

// localLaunchPrependPathDirs reports the directories the local executor wants
// prepended to PATH. The local launch runs in this process, so the executor's
// report is the in-process one (Rust #49467 uses `Environment::info()` for the
// local environment). It is a variable so tests can substitute the report.
var localLaunchPrependPathDirs = execserver.LocalPrependPathDirs

// prepareLocalShellSnapshot applies the local executor's shell snapshot to a
// launch the tool runs in this process (Rust #39957). It is a variable so a
// test can stand in for the executor's capture.
var prepareLocalShellSnapshot = func(ctx context.Context, params *execserver.ExecParams, captureEnv map[string]string) (*execserver.ExecParams, *os.File, error) {
	return execserver.LocalShellSnapshots().Prepare(ctx, params, captureEnv)
}

// prewarmLocalShellSnapshot captures a speculative local snapshot. It is a
// variable so a test can stand in for the executor's capture.
var prewarmLocalShellSnapshot = func(ctx context.Context, params *execserver.ExecParams, captureEnv map[string]string) error {
	return execserver.LocalShellSnapshots().Prewarm(ctx, params, captureEnv)
}

// PrewarmLocalShellSnapshot warms the local executor's snapshot for one launch
// shape without starting the model's command, mirroring Rust
// `Session::prewarm_shell_snapshots` (#42137). The capture uses the same shell,
// directory and environment policy a later launch uses, so that launch finds a
// cached entry instead of paying for the first capture.
func PrewarmLocalShellSnapshot(ctx context.Context, req *ShellRequest) error {
	if req == nil || req.LocalShellSnapshot == nil || req.Shell.Shell == nil {
		return nil
	}
	// Rust's prewarm runs the shell's login invocation with an empty script.
	argv := req.Shell.Shell.DeriveExecArgs("", true)
	if len(argv) < 3 {
		return nil
	}
	env := shellRequestEnv(req)
	// Rust's prewarm inserts CODEX_THREAD_ID explicitly, so an inherited value
	// from the parent process cannot leak into the captured state.
	if threadID := strings.TrimSpace(req.ThreadID); threadID != "" {
		envutil.SetThreadIDEnv(env, &threadID)
	}
	return prewarmLocalShellSnapshot(ctx, &execserver.ExecParams{
		ProcessID:     "shell-snapshot-warmup-" + uuid.NewString(),
		Argv:          argv,
		CWD:           req.CWD,
		Env:           env,
		ShellSnapshot: req.LocalShellSnapshot,
	}, env)
}

// unifiedExecExplicitPathOverride reports whether the launch's shell environment
// policy sets PATH itself; Rust keeps that value instead of restoring the
// executor's directories (#49467).
func unifiedExecExplicitPathOverride(req *ShellRequest) bool {
	_, overridden := snapshotExplicitOverrides(req)["PATH"]
	return overridden
}

func (m *UnifiedExecManager) execRemote(ctx context.Context, req *ShellRequest, callID string, processID int) (*ShellResult, error) {
	// Rust #48575: a provisioned environment's executor may still be resuming
	// after a ready report, so the initial dial gets the fixed five-minute
	// window instead of the ordinary ten-second budget; every other remote
	// environment keeps the existing budget verbatim.
	connectBudget := 10 * time.Second
	if req.UnifiedExecProvisioned {
		connectBudget = execserver.ProvisionedEnvironmentConnectTimeout()
	}
	// Rust #64753: an interrupt that arrives while the command waits for its
	// executor connection cancels the wait instead of launching afterwards. The
	// connect budget is otherwise unchanged.
	if ctx == nil {
		ctx = context.Background()
	}
	connectCtx, cancel := context.WithTimeout(ctx, connectBudget)
	defer cancel()
	var client *execserver.Client
	var err error
	if req.UnifiedExecNoiseProvider != nil {
		client, err = execserver.DialNoiseRendezvousClient(connectCtx, req.UnifiedExecNoiseProvider, execserver.DialClientOptions{
			ClientName:        "codex-go-unified-exec",
			InitializeTimeout: req.UnifiedExecInitializeTimeout,
			Provisioned:       req.UnifiedExecProvisioned,
			HTTPClient:        req.UnifiedExecRemoteHTTPClient,
		})
	} else {
		client, err = execserver.DialClientWithOptions(connectCtx, req.UnifiedExecRemoteURL, execserver.DialClientOptions{
			ClientName:        "codex-go-unified-exec",
			InitializeTimeout: req.UnifiedExecInitializeTimeout,
			Provisioned:       req.UnifiedExecProvisioned,
			HTTPHeaders:       req.UnifiedExecRemoteHTTPHeaders.Clone(),
			HTTPClient:        req.UnifiedExecRemoteHTTPClient,
			StdioCommand:      req.UnifiedExecRemoteStdioCommand,
		})
	}
	if err != nil {
		m.releaseProcessID(processID)
		return nil, err
	}
	// Rust #64753 (ExecServerError::StartCancelled): the executor connection can
	// recover after the caller was cancelled. The recovered connection is closed
	// instead of dispatching a command the interrupted turn cannot reach.
	if err := ctx.Err(); err != nil {
		_ = client.Close()
		m.releaseProcessID(processID)
		return nil, err
	}
	if req.RemoteNetworkProxy != nil && req.RemoteNetworkProxy.Proxy.Enabled {
		capabilityCtx, capabilityCancel := context.WithTimeout(context.Background(), 10*time.Second)
		environmentInfo, capabilityErr := client.EnvironmentInfo(capabilityCtx)
		capabilityCancel()
		if capabilityErr != nil {
			_ = client.Close()
			m.releaseProcessID(processID)
			return nil, fmt.Errorf("failed to query exec-server capabilities: %w", capabilityErr)
		}
		networkProxy := environmentInfo.Capabilities.NetworkProxy()
		if !networkProxy.Launch {
			_ = client.Close()
			m.releaseProcessID(processID)
			return nil, errors.New("selected exec-server does not support executor-local network proxy launches")
		}
		// Rust #56049: an executor that masks only built-in providers cannot
		// resolve configured provider rules, so fall back to unmasked execution
		// before the process starts.
		requestedMasking := req.RemoteNetworkProxy.Proxy.CredentialMasking
		if len(req.RemoteNetworkProxy.Proxy.CredentialProviders) > 0 &&
			networkProxy.CredentialMasking != execserver.RemoteCredentialMaskingWithConfiguredProviders {
			req.RemoteNetworkProxy.Proxy.CredentialMasking = false
			req.RemoteNetworkProxy.Proxy.CredentialProviders = nil
		}
		warnRemoteCredentialMaskingUnavailable(req, requestedMasking, networkProxy.CredentialMasking)
	}
	// Rust #49467 (`Feature::LoginShellPackagePath`): login startup can reset
	// PATH, so a POSIX login shell re-derives its argv with the directories the
	// executor reports. The launch's own `ShellInvocation` decides the shell and
	// the login mode (Rust #49360). The requested command still identifies the
	// process in events; only the argv handed to the executor carries the PATH
	// setup.
	argv := append([]string(nil), req.Command...)
	if req.LoginShellPackagePath && req.Shell.IsPosixLogin() && !unifiedExecExplicitPathOverride(req) {
		infoCtx, infoCancel := context.WithTimeout(context.Background(), 10*time.Second)
		info, infoErr := client.EnvironmentInfo(infoCtx)
		infoCancel()
		if infoErr == nil && info != nil && len(info.PrependPathDirs) > 0 {
			if derived, ok := req.Shell.Shell.DeriveExecArgsWithPathPrepends(req.HookCommand, info.PrependPathDirs, req.Shell.UseLoginShell); ok {
				argv = derived
			}
		}
	}
	// Threads sharing an executor and sandbox retries can reuse a public handle
	// while the executor still retains its previous process, so every request
	// carries a fresh UUID suffix (Rust #48168).
	remoteID := fmt.Sprintf("%d-%s", processID, uuid.NewString())
	events, err := client.SubscribeProcessEvents(remoteID)
	if err != nil {
		_ = client.Close()
		m.releaseProcessID(processID)
		return nil, err
	}
	if req.NetworkPolicyDecider != nil {
		decider := req.NetworkPolicyDecider
		if executionID := strings.TrimSpace(callID); executionID != "" {
			decider = network.ProxyPolicyDeciderFunc(func(ctx context.Context, request network.ProxyPolicyRequest) network.ProxyDecision {
				request.ExecutionID = executionID
				return req.NetworkPolicyDecider.Decide(ctx, request)
			})
		}
		if err := client.RegisterNetworkPolicyController(remoteID, req.NetworkPolicyDecisionTimeout, decider); err != nil {
			events.Close()
			_ = client.Close()
			m.releaseProcessID(processID)
			return nil, err
		}
	}
	startCtx, startCancel := unifiedExecLaunchContext(ctx)
	remoteCWD, err := unifiedExecPathURI(req.CWD)
	if err != nil {
		startCancel()
		events.Close()
		_ = client.Close()
		m.releaseProcessID(processID)
		return nil, err
	}
	var sandboxContext *execserver.FileSystemSandboxContext
	if req.PermissionProfile != nil && !req.PermissionProfile.Disabled {
		sandboxContext, err = unifiedExecSandboxContext(req)
		if err != nil {
			startCancel()
			events.Close()
			_ = client.Close()
			m.releaseProcessID(processID)
			return nil, err
		}
	}
	var sandboxJSON []byte
	if sandboxContext != nil {
		sandboxJSON, err = json.Marshal(sandboxContext)
		if err != nil {
			startCancel()
			events.Close()
			_ = client.Close()
			m.releaseProcessID(processID)
			return nil, err
		}
	}
	envPolicy := &execserver.ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true}
	if req.EnvPolicy != nil {
		envPolicy = execEnvPolicyFromShellPolicy(req.EnvPolicy)
	}
	openSession := startUnifiedExecSessionTrace(m, req.UnifiedExecThreadID, req.UnifiedExecTurnID, callID)
	// Rust reports the executor's process start as a trace-safe event, because a
	// sandbox retry can reuse the public id for a new executor process.
	openSession.processStartRequested(processID, remoteID)
	// Rust #61851 exec_server_params_for_request: capture only applies to a
	// sandboxed launch, and only a local Linux sandbox can capture TCP itself.
	managedNetwork := unifiedExecManagedNetworkContext(req.ManagedNetwork)
	networkProxy := req.RemoteNetworkProxy
	managedNetwork, networkProxy = trimUnifiedExecTransparentTCP(len(sandboxJSON) > 0, managedNetwork, networkProxy)
	// Rust #64753: once dispatched the response is preserved, so the final
	// cancellation check happens immediately before the start request.
	if err := ctx.Err(); err != nil {
		openSession.finish(err, ctx)
		events.Close()
		_ = client.Close()
		m.releaseProcessID(processID)
		return nil, err
	}
	startResponse, err := client.Start(startCtx, &execserver.ExecParams{
		ProcessID:             remoteID,
		Metadata:              unifiedExecWireMetadata(req, callID),
		Argv:                  argv,
		CWD:                   remoteCWD,
		EnvPolicy:             envPolicy,
		ShellSnapshot:         req.RemoteShellSnapshot,
		Env:                   cloneEnv(req.Env),
		TTY:                   req.TTY,
		PipeStdin:             false,
		Sandbox:               sandboxJSON,
		EnforceManagedNetwork: req.EnforceManagedNetwork,
		ManagedNetwork:        managedNetwork,
		NetworkProxy:          networkProxy,
	})
	startCancel()
	openSession.finish(err, ctx)
	if err != nil {
		events.Close()
		_ = client.Close()
		m.releaseProcessID(processID)
		m.emitUnifiedExecLaunchFailure(req, callID, err)
		return nil, err
	}
	process := &unifiedExecProcess{
		id:                      processID,
		callID:                  callID,
		hookCommand:             req.HookCommand,
		tty:                     req.TTY,
		remote:                  client,
		remoteURL:               req.UnifiedExecRemoteURL,
		remoteProvider:          req.UnifiedExecNoiseProvider,
		remoteInitializeTimeout: req.UnifiedExecInitializeTimeout,
		remoteHeaders:           req.UnifiedExecRemoteHTTPHeaders.Clone(),
		remoteHTTPClient:        req.UnifiedExecRemoteHTTPClient,
		remoteStdioCommand:      req.UnifiedExecRemoteStdioCommand,
		remoteSessionID:         client.SessionID(),
		remoteID:                remoteID,
		remoteEvents:            events,
		networkPolicyDecider:    req.NetworkPolicyDecider,
		networkPolicyTimeout:    req.NetworkPolicyDecisionTimeout,
		done:                    make(chan struct{}),
		eventDone:               make(chan struct{}),
		output:                  newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes),
		transcript:              newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes),
		eventSink:               req.UnifiedExecEventSink,
		command:                 append([]string(nil), req.Command...),
		cwd:                     req.CWD,
		startedAt:               time.Now(),
		threadID:                req.UnifiedExecThreadID,
		turnID:                  req.UnifiedExecTurnID,
		unifiedExecLaunchFacts:  unifiedExecLaunchFactsFromRequest(req),
		sandboxType:             execserver.SandboxTypeFromProtocol(startResponse.SandboxType),
		escalated:               shellRequestEscalated(req),
	}
	process.lastUsed = process.startedAt
	m.mu.Lock()
	m.processes[processID] = process
	m.mu.Unlock()
	process.initialExecActive.Store(true)
	go process.pollRemote()
	startupTimer := time.NewTimer(unifiedExecEarlyExitGrace)
	select {
	case <-process.done:
		if !startupTimer.Stop() {
			<-startupTimer.C
		}
	case <-startupTimer.C:
	}
	process.mu.Lock()
	sandboxDenied := process.sandboxDenied
	process.mu.Unlock()
	if !sandboxDenied {
		process.startEventStream(UnifiedExecEvent{
			Kind:        UnifiedExecEventBegin,
			CallID:      process.callID,
			Command:     append([]string(nil), process.command...),
			HookCommand: process.hookCommand,
			CWD:         process.cwd,
			ProcessID:   process.id,
			StartedAt:   process.startedAt,
		})
	}
	if req.TimeoutMS > 0 {
		go process.enforceTimeout(time.Duration(req.TimeoutMS) * time.Millisecond)
	}
	yield := clampUnifiedExecInitialYield(req.YieldTimeMS)
	result, err := m.collect(ctx, process, yield, req.MaxOutputTokens)
	process.initialExecActive.Store(false)
	return result, err
}

func warnRemoteCredentialMaskingUnavailable(req *ShellRequest, requested bool, executorMasking execserver.RemoteCredentialMasking) {
	if req == nil || req.WarningSink == nil || req.RemoteNetworkProxy == nil || !req.RemoteNetworkProxy.Proxy.Enabled || !requested {
		return
	}
	environmentID := strings.TrimSpace(req.UnifiedExecEnvironmentID)
	if environmentID == "" {
		environmentID = execserver.LocalEnvironmentID
	}
	var message string
	switch {
	case executorMasking == execserver.RemoteCredentialMaskingDisabled:
		message = fmt.Sprintf("Credential masking is unavailable on environment `%s` because its exec-server does not support it. This command will run with unmasked credentials.", environmentID)
	case !req.RemoteNetworkProxy.Proxy.CredentialMasking:
		message = fmt.Sprintf("Credential masking is unavailable for this network proxy configuration on environment `%s`. This command will run with unmasked credentials.", environmentID)
	case req.Shell.Shell == nil:
		shellName := ""
		message = fmt.Sprintf("Credential masking is unavailable for shell `%s` on environment `%s`. This command will run with unmasked credentials.", shellName, environmentID)
	case req.Shell.Shell.Type == ShellBash && (req.Shell.UseLoginShell || req.RemoteShellSnapshot != nil):
		message = fmt.Sprintf("Credential masking is unavailable for this shell startup on environment `%s`. This command will run with unmasked credentials.", environmentID)
	case req.Shell.Shell.Type == ShellZsh && req.Shell.UseLoginShell && req.RemoteShellSnapshot != nil:
		return
	case req.Shell.Shell.Type != ShellBash && req.Shell.Shell.Type != ShellZsh:
		message = fmt.Sprintf("Credential masking is unavailable for shell `%s` on environment `%s`. This command will run with unmasked credentials.", req.Shell.Shell.Type, environmentID)
	case req.Shell.Shell.Type == ShellZsh:
		message = fmt.Sprintf("Credential masking is unavailable for this shell startup on environment `%s`. This command will run with unmasked credentials.", environmentID)
	default:
		return
	}
	req.WarningSink(message)
}

// unifiedExecWireMetadata carries the originating launch labels to a remote
// executor. The call ID pointer is always set so an empty ID stays empty rather
// than becoming an omitted field that would preserve a stale value.
func unifiedExecWireMetadata(req *ShellRequest, callID string) *execserver.ExecMetadata {
	metadata := &execserver.ExecMetadata{ToolCallID: &callID}
	if req != nil && strings.TrimSpace(req.UnifiedExecThreadID) != "" {
		threadID := req.UnifiedExecThreadID
		metadata.ThreadID = &threadID
	}
	return metadata
}

// unifiedExecLaunchContext bounds process creation while carrying the launch
// trace across the exec-server boundary. The timeout intentionally starts from
// Background, matching the existing launch budget when the tool call itself is
// cancelled after the process has been handed off.
func unifiedExecLaunchContext(ctx context.Context) (context.Context, context.CancelFunc) {
	startCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if trace, ok := protocol.TraceContextFromContext(ctx); ok {
		if parsed, ok := execserver.TraceContextFromW3C(trace.Traceparent); ok {
			startCtx = execserver.WithTraceContext(startCtx, parsed)
		}
	}
	return startCtx, cancel
}

// emitUnifiedExecLaunchFailure publishes the attempt and terminal failure when
// process creation fails before a unified-exec session exists. No process id is
// reported; approval rejection paths never reach this helper. An admitted
// publication survives caller cancellation, while Close seals admission and
// drains publications already in progress (Rust #64346).
func (m *UnifiedExecManager) emitUnifiedExecLaunchFailure(req *ShellRequest, callID string, cause error) {
	if m == nil || req == nil || req.UnifiedExecEventSink == nil || cause == nil || !m.beginLaunchFailureWrite() {
		return
	}
	defer m.endLaunchFailureWrite()
	startedAt := time.Now()
	common := UnifiedExecEvent{
		CallID:      callID,
		Command:     append([]string(nil), req.Command...),
		HookCommand: req.HookCommand,
		CWD:         req.CWD,
		TTY:         req.TTY,
		StartedAt:   startedAt,
	}
	begin := common
	begin.Kind = UnifiedExecEventBegin
	req.UnifiedExecEventSink(begin)
	end := common
	end.Kind = UnifiedExecEventEnd
	end.Output = cause.Error()
	end.ExitCode = -1
	req.UnifiedExecEventSink(end)
}

func (m *UnifiedExecManager) beginLaunchFailureWrite() bool {
	if m == nil {
		return false
	}
	m.launchFailureMu.Lock()
	defer m.launchFailureMu.Unlock()
	if m.launchFailureClosed {
		return false
	}
	m.launchFailureWrites++
	return true
}

func (m *UnifiedExecManager) endLaunchFailureWrite() {
	if m == nil {
		return
	}
	m.launchFailureMu.Lock()
	if m.launchFailureWrites > 0 {
		m.launchFailureWrites--
	}
	if m.launchFailureWrites == 0 && m.launchFailureCond != nil {
		m.launchFailureCond.Broadcast()
	}
	m.launchFailureMu.Unlock()
}

func (m *UnifiedExecManager) closeAndDrainLaunchFailureWrites() {
	if m == nil {
		return
	}
	m.launchFailureMu.Lock()
	if m.launchFailureCond == nil {
		m.launchFailureCond = sync.NewCond(&m.launchFailureMu)
	}
	m.launchFailureClosed = true
	for m.launchFailureWrites > 0 {
		m.launchFailureCond.Wait()
	}
	m.launchFailureMu.Unlock()
}

func unifiedExecManagedNetworkContext(value *network.ProxyManagedNetworkSandboxContext) *execserver.ManagedNetworkSandboxContext {
	if value == nil {
		return nil
	}
	return &execserver.ManagedNetworkSandboxContext{
		TransparentTCP:                 value.TransparentTCP,
		LoopbackPorts:                  append([]uint16(nil), value.LoopbackPorts...),
		AllowLocalBinding:              value.AllowLocalBinding,
		AllowUnixSockets:               append([]string(nil), value.AllowUnixSockets...),
		DangerouslyAllowAllUnixSockets: value.DangerouslyAllowAllUnixSockets,
	}
}

// trimUnifiedExecTransparentTCP mirrors Rust #61851
// exec_server_params_for_request: a prepared context uses the local sandbox, so
// capture survives only for a sandboxed Linux launch, while a remote proxy can
// capture on any sandboxed launch because the executor owns the final check.
func trimUnifiedExecTransparentTCP(sandboxed bool, managed *execserver.ManagedNetworkSandboxContext, proxy *execserver.RemoteNetworkProxyLaunchConfig) (*execserver.ManagedNetworkSandboxContext, *execserver.RemoteNetworkProxyLaunchConfig) {
	if managed != nil && !(sandboxed && runtime.GOOS == "linux") {
		managed.TransparentTCP = false
	}
	if proxy != nil && !sandboxed {
		trimmed := *proxy
		trimmed.Proxy.TransparentTCP = false
		proxy = &trimmed
	}
	return managed, proxy
}

func unifiedExecSandboxContext(req *ShellRequest) (*execserver.FileSystemSandboxContext, error) {
	return NewFileSystemSandboxContext(FileSystemSandboxContextOptions{
		PermissionProfile:               req.PermissionProfile,
		PermissionProfileJSON:           req.PermissionProfileJSON,
		CWD:                             req.CWD,
		WorkspaceRoots:                  req.WorkspaceRoots,
		UserHomeDir:                     req.UnifiedExecUserHomeDir,
		WindowsSandboxLevel:             req.WindowsSandboxLevel,
		WindowsSandboxProxySettingsMode: req.WindowsSandboxProxySettingsMode,
		SandboxOverride:                 sandboxOverrideForFirstAttempt(req),
		AllowedSymlinkedCodexHome:       req.AllowedSymlinkedCodexHome,
	})
}

// sandboxOverrideForFirstAttempt mirrors Rust
// `tools::sandboxing::sandbox_override_for_first_attempt` (#51786). The
// selection rides along on the filesystem sandbox context for observation
// only: it never widens permissions and never changes the sandbox command.
//
// Go approves (or rejects) an escalated launch before it builds the shell
// request, so a `require_escalated` request that reaches this point is an
// approved escalation. Denied reads keep the sandbox (Rust
// `unsandboxed_execution_allowed` is false), so an approved escalation reports
// `EscalatedSandboxWithRestrictions`; otherwise an approved escalation bypasses
// the sandbox on its first attempt.
func sandboxOverrideForFirstAttempt(req *ShellRequest) execserver.SandboxOverride {
	if req == nil {
		return execserver.SandboxOverrideNone
	}
	if !sandbox.UnsandboxedExecutionAllowed(req.PermissionProfile) {
		if req.SandboxPermissions == sandbox.SandboxPermissionsRequireEscalated {
			return execserver.SandboxOverrideEscalatedWithRestrictions
		}
		return execserver.SandboxOverrideNone
	}
	if req.SandboxPermissions == sandbox.SandboxPermissionsRequireEscalated {
		return execserver.SandboxOverrideBypassFirstAttempt
	}
	return execserver.SandboxOverrideNone
}

type FileSystemSandboxContextOptions struct {
	PermissionProfile               *sandbox.PermissionProfile
	PermissionProfileJSON           string
	CWD                             string
	WorkspaceRoots                  []string
	TemporaryDirectories            []string
	UserHomeDir                     string
	WindowsSandboxLevel             sandbox.WindowsSandboxLevel
	WindowsSandboxProxySettingsMode execserver.WindowsSandboxProxySettingsMode
	UseLegacyLandlock               bool
	// SandboxOverride is the controller's selection carried for observation
	// (Rust #51786). It never widens permissions or changes the sandbox command.
	SandboxOverride execserver.SandboxOverride
	// AllowedSymlinkedCodexHome is the host-resolved macOS Seatbelt opt-out
	// (Rust #42716).
	AllowedSymlinkedCodexHome string
}

// NewFileSystemSandboxContext keeps canonical permissions separate from the
// environment-specific cwd and workspace roots used to materialize them.
func NewFileSystemSandboxContext(options FileSystemSandboxContextOptions) (*execserver.FileSystemSandboxContext, error) {
	if options.PermissionProfile == nil {
		return nil, errors.New("permission profile is required")
	}
	profile, err := sandbox.CanonicalPermissionProfile(options.PermissionProfile, options.PermissionProfileJSON)
	if err != nil {
		return nil, err
	}
	profileJSON, err := sandbox.RuntimePermissionProfileJSON(*profile)
	if err != nil {
		return nil, err
	}
	portableJSON, err := portablePermissionProfileJSON(profileJSON, options.CWD)
	if err != nil {
		return nil, err
	}
	cwd, err := unifiedExecPathURI(options.CWD)
	if err != nil {
		return nil, err
	}
	workspaceRoots := make([]string, 0, len(options.WorkspaceRoots))
	for _, root := range options.WorkspaceRoots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		uri, uriErr := unifiedExecPathURI(root)
		if uriErr != nil {
			return nil, uriErr
		}
		workspaceRoots = append(workspaceRoots, uri)
	}
	temporaryDirectories := make([]string, 0, len(options.TemporaryDirectories))
	for _, dir := range options.TemporaryDirectories {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		uri, uriErr := unifiedExecPathURI(dir)
		if uriErr != nil {
			return nil, uriErr
		}
		temporaryDirectories = append(temporaryDirectories, uri)
	}
	userHomeDir := ""
	if home := strings.TrimSpace(options.UserHomeDir); home != "" {
		uri, uriErr := unifiedExecPathURI(home)
		if uriErr != nil {
			return nil, uriErr
		}
		userHomeDir = uri
	}
	windowsSandboxLevel := options.WindowsSandboxLevel
	if windowsSandboxLevel == "" {
		windowsSandboxLevel = sandbox.WindowsSandboxDisabled
	}
	// Rust 34db7e5563 (#38043): select the baseline restricted-token
	// (unelevated) sandbox for Windows executor paths when no Windows sandbox
	// level was configured, so executor-managed sandboxing is never silently
	// skipped for Windows-convention paths.
	windowsSandboxLevel = executorWindowsSandboxLevel(windowsSandboxLevel, options.CWD)
	context := &execserver.FileSystemSandboxContext{
		Permissions:                     json.RawMessage(portableJSON),
		CWD:                             cwd,
		WorkspaceRoots:                  workspaceRoots,
		TemporaryDirectories:            temporaryDirectories,
		UserHomeDir:                     userHomeDir,
		WindowsSandboxLevel:             string(windowsSandboxLevel),
		WindowsSandboxProxySettingsMode: options.WindowsSandboxProxySettingsMode,
		UseLegacyLandlock:               options.UseLegacyLandlock,
		SandboxOverride:                 options.SandboxOverride,
	}
	context.SetAllowedSymlinkedCodexHome(options.AllowedSymlinkedCodexHome)
	return context, nil
}

// executorWindowsSandboxLevel mirrors Rust executor_windows_sandbox_level:
// a Disabled Windows sandbox level with a Windows-convention cwd selects the
// restricted-token (unelevated) baseline instead of running unsandboxed.
func executorWindowsSandboxLevel(level sandbox.WindowsSandboxLevel, cwd string) sandbox.WindowsSandboxLevel {
	if level == sandbox.WindowsSandboxDisabled && pathUsesWindowsConvention(cwd) {
		return sandbox.WindowsSandboxUnelevated
	}
	return level
}

// pathUsesWindowsConvention reports whether the path uses the Windows path
// convention (drive letter or UNC), matching Rust PathUri::infer_path_convention.
func pathUsesWindowsConvention(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	if path, err := utils.Parse(value); err == nil {
		convention, ok := path.InferConvention()
		return ok && convention == utils.ConventionWindows
	}
	legacy := utils.NewLegacyAppPathString(value)
	convention, ok := legacy.InferAbsolutePathConvention()
	return ok && convention == utils.ConventionWindows
}

func portablePermissionProfileJSON(raw string, cwd string) (string, error) {
	var profile any
	if err := json.Unmarshal([]byte(raw), &profile); err != nil {
		return "", err
	}
	if err := rewritePortablePermissionProfilePaths(profile, cwd); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(profile)
	return string(encoded), err
}

func rewritePortablePermissionProfilePaths(value any, cwd string) error {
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
		if !isUnifiedExecAbsolutePath(path) {
			path = unifiedExecJoinPath(cwd, path)
		}
		uri, err := unifiedExecPathURI(path)
		if err != nil {
			return err
		}
		pathObject["path"] = uri
	}
	return nil
}

func unifiedExecPathURI(path string) (string, error) {
	legacy := utils.NewLegacyAppPathString(path)
	uri, ok := legacy.ToInferredPathURI()
	if !ok || uri == nil {
		return "", fmt.Errorf("path `%s` does not use absolute POSIX or Windows path syntax", path)
	}
	return uri.String(), nil
}

func isUnifiedExecAbsolutePath(path string) bool {
	legacy := utils.NewLegacyAppPathString(path)
	_, ok := legacy.InferAbsolutePathConvention()
	return ok
}

func unifiedExecJoinPath(base string, relative string) string {
	resolved, err := resolveRemoteUnifiedExecCWD(base, relative)
	if err != nil {
		return relative
	}
	return resolved
}

func (m *UnifiedExecManager) WriteStdin(ctx context.Context, args *WriteStdinArgs, policyMaxOutputTokens *int) (result *ShellResult, err error) {
	if m == nil {
		return nil, errors.New("unified exec manager is nil")
	}
	if args == nil {
		return nil, errors.New("write_stdin arguments are required")
	}
	// Rust #45505 brackets each interaction with `unified_exec.write_stdin`,
	// carrying the call being served, the original exec call and the process.
	interaction := UnifiedExecInteractionPoll
	if args.Chars != "" {
		interaction = UnifiedExecInteractionWrite
	}
	writeAttributes := map[string]string{UnifiedExecSpanInteraction: interaction}
	writeSpan := startUnifiedExecSpan(m.spanSinkSnapshot(), UnifiedExecWriteStdinSpanName, writeAttributes)
	defer func() {
		writeSpan.SetAttribute(UnifiedExecSpanOutcome, unifiedExecStdinOutcome(result, err, ctx))
		writeSpan.End()
	}()
	process, err := m.processForInteraction(args.SessionID)
	if err != nil {
		return nil, err
	}
	// The interaction's span carries the call ids once the process is known:
	// Rust records the original exec call as soon as it captures the entry, even
	// when the interaction is cancelled while queued.
	for key, value := range unifiedExecSpanAttributes(process.threadID, process.turnID, args.CallID) {
		writeSpan.SetAttribute(key, value)
	}
	if originalCallID, ok := UnifiedExecTraceID(process.callID); ok {
		writeSpan.SetAttribute(UnifiedExecSpanOriginalExecCallID, originalCallID)
	}
	writeSpan.SetAttribute(UnifiedExecSpanProcessID, strconv.Itoa(process.id))
	defer process.interactions.Add(-1)
	process.interactionMu.Lock()
	defer process.interactionMu.Unlock()
	hasInput := args.Chars != ""
	if hasInput {
		// Rust ProcessEntry::stdin_approval: every non-empty write is reviewed
		// except a TTY-less interrupt, and the caller's permission comparison
		// decides whether a review is actually required.
		if process.tty || args.Chars != unifiedExecInterrupt {
			m.mu.Lock()
			approval := m.writeStdinApproval
			m.mu.Unlock()
			if approval != nil {
				request := &WriteStdinApprovalRequest{
					ProcessID:             args.SessionID,
					CallID:                strings.TrimSpace(args.CallID),
					LaunchCallID:          strings.TrimSpace(process.callID),
					ThreadID:              process.threadID,
					TurnID:                process.turnID,
					EnvironmentID:         process.environmentID,
					Chars:                 args.Chars,
					OriginalCommand:       process.hookCommand,
					CWD:                   process.cwd,
					TTY:                   process.tty,
					SandboxPermissions:    process.launchSandboxPermissions,
					AdditionalPermissions: process.additionalPermissions,
					InternalPermissions:   process.internalPermissions,
					PermissionProfile:     process.permissionProfile,
					Escalated:             process.escalated,
					ManagedNetwork:        process.managedNetwork,
				}
				if err := approval(ctx, request); err != nil {
					return nil, &UnifiedExecStdinApprovalError{Message: err.Error()}
				}
			}
		}
		// Rust #65036: a Code Mode callback can outlive its turn while approval
		// is pending. Cancel before a write can send stale input or consume the
		// final output of an exited remote process. Empty polls still collect.
		if ctx.Err() != nil || TurnCancellationRequested(ctx) {
			return nil, ErrUnifiedExecCancelled
		}
		if !process.tty {
			if args.Chars != unifiedExecInterrupt {
				return nil, ErrUnifiedExecStdinClosed
			}
			if err := process.interrupt(); err != nil {
				return nil, err
			}
		} else if err := process.writeStdin(args.Chars); err != nil && !process.hasExited() {
			// Rust #65686: an accepted write opens the output collection window
			// immediately. Only a failed write on a live terminal aborts; an
			// exited process still reports its final output and exit below.
			return nil, err
		}
	}
	yield := m.clampWriteYield(args.YieldTimeMS, !hasInput)
	maxOutputTokens := clampShellMaxOutputTokens(args.MaxOutputTokens, policyMaxOutputTokens)
	result, err = m.collect(ctx, process, yield, maxOutputTokens)
	if err != nil {
		return nil, err
	}
	if hasInput || result.ProcessID != nil {
		processID := args.SessionID
		if result.ProcessID != nil {
			processID = *result.ProcessID
		}
		process.emitEvent(UnifiedExecEvent{
			Kind:      UnifiedExecEventTerminalInteraction,
			CallID:    process.callID,
			ProcessID: processID,
			Input:     args.Chars,
		})
	}
	return result, nil
}

func (m *UnifiedExecManager) Close() error {
	if m == nil {
		return nil
	}
	m.closeAndDrainLaunchFailureWrites()
	m.mu.Lock()
	processes := make([]*unifiedExecProcess, 0, len(m.processes))
	for id, process := range m.processes {
		delete(m.processes, id)
		processes = append(processes, process)
	}
	m.mu.Unlock()
	var firstErr error
	for _, process := range processes {
		if process == nil {
			continue
		}
		if !process.hasExited() {
			if err := process.terminate(); firstErr == nil && err != nil {
				firstErr = err
			}
		}
		select {
		case <-process.done:
		case <-time.After(2 * time.Second):
			continue
		}
		select {
		case <-process.eventDone:
		case <-time.After(2 * time.Second):
		}
	}
	return firstErr
}

func (m *UnifiedExecManager) ListProcesses(threadID string) []UnifiedExecProcessInfo {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]UnifiedExecProcessInfo, 0, len(m.processes))
	for _, process := range m.processes {
		if process == nil || process.hasExited() || (threadID != "" && process.threadID != threadID) {
			continue
		}
		out = append(out, UnifiedExecProcessInfo{
			ItemID:    process.callID,
			ProcessID: process.id,
			Command:   process.hookCommand,
			CWD:       process.cwd,
			ThreadID:  process.threadID,
			TurnID:    process.turnID,
		})
	}
	sort.Slice(out, func(i int, j int) bool { return out[i].ProcessID < out[j].ProcessID })
	return out
}

// CommandSessionInfo is one retained unified-exec session visible through the
// command_sessions world-state section (Rust #59633). A handle stays private
// until the initial exec_command call has returned.
type CommandSessionInfo struct {
	SessionID int
	Exited    bool
	InUse     bool
}

// CommandSessions snapshots the retained sessions of one thread. It includes
// exited sessions whose results have not been collected yet and excludes the
// process still serving its initial exec_command call, mirroring Rust's
// initial_exec_command_active filter.
func (m *UnifiedExecManager) CommandSessions(threadID string) []CommandSessionInfo {
	if m == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	m.mu.Lock()
	processes := make([]*unifiedExecProcess, 0, len(m.processes))
	for _, process := range m.processes {
		if process == nil || process.initialExecActive.Load() {
			continue
		}
		if threadID != "" && process.threadID != threadID {
			continue
		}
		processes = append(processes, process)
	}
	m.mu.Unlock()
	out := make([]CommandSessionInfo, 0, len(processes))
	for _, process := range processes {
		out = append(out, CommandSessionInfo{
			SessionID: process.id,
			Exited:    process.hasExited(),
			InUse:     process.interactions.Load() > 0,
		})
	}
	sort.Slice(out, func(i int, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

func (m *UnifiedExecManager) TerminateProcess(threadID string, processID int) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	process := m.processes[processID]
	if process == nil || (threadID != "" && process.threadID != threadID) {
		m.mu.Unlock()
		return false
	}
	m.mu.Unlock()
	if !process.hasExited() {
		if err := process.terminate(); err != nil {
			return false
		}
		select {
		case <-process.done:
		case <-time.After(2 * time.Second):
			return false
		}
	}
	m.mu.Lock()
	if m.processes[processID] == process {
		delete(m.processes, processID)
	}
	m.mu.Unlock()
	return true
}

func (m *UnifiedExecManager) TerminateAll(threadID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	processIDs := make([]int, 0, len(m.processes))
	for id, process := range m.processes {
		if process != nil && (threadID == "" || process.threadID == threadID) {
			processIDs = append(processIDs, id)
		}
	}
	m.mu.Unlock()
	for _, processID := range processIDs {
		_ = m.TerminateProcess(threadID, processID)
	}
}

func (m *UnifiedExecManager) collect(ctx context.Context, process *unifiedExecProcess, yieldMS uint64, maxOutputTokens *int) (*ShellResult, error) {
	started := time.Now()
	timer := time.NewTimer(time.Duration(yieldMS) * time.Millisecond)
	defer timer.Stop()
	if ctx == nil {
		ctx = context.Background()
	}
	// Rust #45505 reports how one output collection ended: the reason the loop
	// stopped and whether the process had signaled its exit by then. Go's
	// collection is a single wait rather than Rust's incremental loop, so the
	// reason is the case that ended the wait, re-labelled to `output_closed` when
	// the process exited before the snapshot (an exited process in Go has already
	// drained its readers, which is Rust's `exit_signaled && output_closed`).
	stopReason := ""
	collectSpan := startUnifiedExecSpan(m.spanSinkSnapshot(), UnifiedExecCollectOutputSpanName,
		unifiedExecSpanAttributes(process.threadID, process.turnID, process.callID))
	defer func() {
		if stopReason != "" {
			collectSpan.SetAttribute(UnifiedExecSpanStopReason, stopReason)
		}
		collectSpan.SetAttribute(UnifiedExecSpanExitSignaled, strconv.FormatBool(process.hasExited() || ctx.Err() != nil))
		collectSpan.SetAttribute(UnifiedExecSpanOutputClosed, strconv.FormatBool(process.hasExited()))
		collectSpan.SetAttribute(UnifiedExecSpanOutcome, UnifiedExecOutcomeCompleted)
		collectSpan.End()
	}()
	select {
	case <-process.done:
		stopReason = UnifiedExecStopReasonOutputClosed
	case <-timer.C:
		stopReason = UnifiedExecStopReasonDeadline
	case <-ctx.Done():
		// Rust #64753 preserves the result of a command that already reported
		// its exit, even when the interrupt arrives in the same window.
		if process.hasExited() {
			break
		}
	}
	if err := m.waitForThreadElicitation(ctx, process.threadID); err != nil {
		return nil, err
	}
	output, omittedBytes, exited, exitCode, waitErr, timedOut := process.snapshotAndDrain()
	if exited {
		stopReason = UnifiedExecStopReasonOutputClosed
	}
	result := &ShellResult{
		Stdout:              output,
		OmittedBytes:        omittedBytes,
		SandboxType:         cloneSandboxTypePtr(process.sandboxType),
		SandboxDenied:       process.wasSandboxDenied(),
		Duration:            time.Since(started),
		TimedOut:            timedOut,
		ChunkID:             generateShellChunkID(),
		EventCallID:         process.callID,
		HookCommand:         process.hookCommand,
		MaxOutputTokensUsed: cloneNonNegativeInt(maxOutputTokens),
		UnifiedExecEvented:  process.eventSink != nil,
	}
	if exited {
		// Rust emits ExecCommandEnd before returning the tool output for a
		// short-lived command. The asynchronous watcher is only allowed to own
		// completion after a command has yielded into the background. Keep the
		// process exit signal prompt, but do not let a foreground collect return
		// while its canonical end event is still pending.
		if process.eventSink != nil {
			<-process.eventDone
		}
		result.ExitCode = exitCode
		result.HasExitCode = true
		m.releaseProcessID(process.id)
		if waitErr != nil {
			var exitErr *osexec.ExitError
			if !errors.As(waitErr, &exitErr) && !timedOut {
				return nil, waitErr
			}
		}
		return result, nil
	}
	processID := process.id
	result.ProcessID = &processID
	return result, nil
}

func (m *UnifiedExecManager) allocateProcessID() (int, error) {
	m.mu.Lock()
	if m.processes == nil {
		m.processes = map[int]*unifiedExecProcess{}
	}
	var pruned *unifiedExecProcess
	if len(m.processes) >= m.maxProcesses {
		meta := make([]unifiedExecProcessMeta, 0, len(m.processes))
		for id, process := range m.processes {
			if process != nil {
				meta = append(meta, unifiedExecProcessMeta{
					ID:          id,
					LastUsed:    process.lastUsed,
					Exited:      process.hasExited(),
					Interacting: process.interactions.Load() > 0,
				})
			}
		}
		candidate, ok := unifiedExecProcessIDToPrune(meta)
		if !ok {
			m.mu.Unlock()
			return 0, fmt.Errorf("%w: max=%d", ErrUnifiedExecProcessLimit, m.maxProcesses)
		}
		pruned = m.processes[candidate]
		delete(m.processes, candidate)
	}
	id := m.nextID
	m.nextID++
	m.processes[id] = nil
	m.mu.Unlock()
	if pruned != nil && !pruned.hasExited() {
		_ = pruned.terminate()
	}
	return id, nil
}

func (m *UnifiedExecManager) process(id int) (*unifiedExecProcess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	process := m.processes[id]
	if process == nil {
		return nil, fmt.Errorf("%w %d", ErrUnifiedExecUnknownProcess, id)
	}
	process.lastUsed = time.Now()
	return process, nil
}

func (m *UnifiedExecManager) processForInteraction(id int) (*unifiedExecProcess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	process := m.processes[id]
	if process == nil {
		return nil, fmt.Errorf("%w %d", ErrUnifiedExecUnknownProcess, id)
	}
	process.interactions.Add(1)
	process.lastUsed = time.Now()
	return process, nil
}

type unifiedExecProcessMeta struct {
	ID          int
	LastUsed    time.Time
	Exited      bool
	Interacting bool
}

func unifiedExecProcessIDToPrune(meta []unifiedExecProcessMeta) (int, bool) {
	if len(meta) == 0 {
		return 0, false
	}
	byRecency := append([]unifiedExecProcessMeta(nil), meta...)
	sort.Slice(byRecency, func(i int, j int) bool { return byRecency[i].LastUsed.After(byRecency[j].LastUsed) })
	protectedCount := min(8, len(byRecency))
	protected := make(map[int]bool, protectedCount)
	for _, entry := range byRecency[:protectedCount] {
		protected[entry.ID] = true
	}
	lru := append([]unifiedExecProcessMeta(nil), meta...)
	sort.Slice(lru, func(i int, j int) bool { return lru[i].LastUsed.Before(lru[j].LastUsed) })
	for _, entry := range lru {
		if !protected[entry.ID] && !entry.Interacting && entry.Exited {
			return entry.ID, true
		}
	}
	for _, entry := range lru {
		if !protected[entry.ID] && !entry.Interacting {
			return entry.ID, true
		}
	}
	return 0, false
}

func (m *UnifiedExecManager) releaseProcessID(id int) {
	m.mu.Lock()
	delete(m.processes, id)
	m.mu.Unlock()
}

func (m *UnifiedExecManager) clampWriteYield(value uint64, empty bool) uint64 {
	if value < unifiedExecMinYieldMS {
		value = unifiedExecMinYieldMS
	}
	if empty {
		if value < unifiedExecMinEmptyPollYieldMS {
			value = unifiedExecMinEmptyPollYieldMS
		}
		if max := m.maxEmptyPollYieldTimeMS.Load(); value > max {
			value = max
		}
		return value
	}
	if value > unifiedExecMaxYieldMS {
		return unifiedExecMaxYieldMS
	}
	return value
}

func clampUnifiedExecInitialYield(value uint64) uint64 {
	if runtime.GOOS == "windows" && value < unifiedExecWindowsInitialYieldMS {
		value = unifiedExecWindowsInitialYieldMS
	}
	if value < unifiedExecMinYieldMS {
		value = unifiedExecMinYieldMS
	}
	if value > unifiedExecMaxYieldMS {
		value = unifiedExecMaxYieldMS
	}
	return value
}

func (p *unifiedExecProcess) finish(err error) {
	p.finishWithExit(err, nil)
}

func (p *unifiedExecProcess) finishWithExit(err error, exitCode *int) {
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return
	}
	p.exited = true
	p.waitErr = err
	if exitCode != nil {
		p.exitCode = *exitCode
	} else if p.cmd != nil && p.cmd.ProcessState != nil {
		p.exitCode = unifiedExecExitCode(p.cmd.ProcessState, err)
	} else if err != nil {
		p.exitCode = -1
	}
	p.exitCodeKnown = true
	var violationOutput *sandbox.SandboxExecOutput
	var violationSandboxType sandbox.SandboxType
	if p.sandboxType != nil {
		transcript, _ := p.transcript.Snapshot()
		output := sandbox.SandboxExecOutput{ExitCode: p.exitCode, AggregatedOutput: string(transcript)}
		if sandbox.IsLikelySandboxDenied(*p.sandboxType, output) {
			p.sandboxDenied = true
			violationOutput = &output
			violationSandboxType = *p.sandboxType
		}
	}
	remote := p.remote
	p.remote = nil
	remoteEvents := p.remoteEvents
	p.remoteEvents = nil
	if p.stdin != nil {
		_ = p.stdin.Close()
		p.stdin = nil
	}
	p.mu.Unlock()
	if violationOutput != nil {
		sandbox.RecordFileSystemSandboxViolation(violationSandboxType, *violationOutput)
	}
	if remoteEvents != nil {
		remoteEvents.Close()
	}
	if remote != nil {
		_ = remote.Close()
	}
	close(p.done)
	p.endOnce.Do(func() {
		go func() {
			defer close(p.eventDone)
			time.Sleep(unifiedExecTrailingOutputGrace)
			p.mu.Lock()
			deltas := p.outputDeltasLocked(nil, true)
			transcript := p.transcript.SnapshotWithOmissionMarker()
			event := UnifiedExecEvent{
				Kind:        UnifiedExecEventEnd,
				CallID:      p.callID,
				Command:     append([]string(nil), p.command...),
				HookCommand: p.hookCommand,
				CWD:         p.cwd,
				ProcessID:   p.id,
				Output:      string(transcript),
				ExitCode:    p.exitCode,
				Duration:    time.Since(p.startedAt),
				StartedAt:   p.startedAt,
				TimedOut:    p.timedOut,
				SandboxType: cloneSandboxTypePtr(p.sandboxType),
			}
			p.mu.Unlock()
			p.emitOutputDeltas(deltas)
			p.emitEvent(event)
		}()
	})
}

func (p *unifiedExecProcess) pollRemote() {
	if p == nil {
		return
	}
	lastSeq := uint64(0)
	var exitCode *int
	var exitObservedAt time.Time
	for {
		if !exitObservedAt.IsZero() && time.Since(exitObservedAt) >= unifiedExecPostExitCloseWait {
			// The process exited but its output stream may remain open. Drain
			// what is already available, then release the exit watcher
			// (Rust #53331).
			if _, err := p.reconcileRemote(&lastSeq, &exitCode); err != nil {
				p.finishWithExit(err, exitCode)
				return
			}
			p.finishWithExit(nil, exitCode)
			return
		}
		p.mu.Lock()
		events := p.remoteEvents
		p.mu.Unlock()
		if events == nil {
			p.finishWithExit(errors.New("exec-server process event stream is unavailable"), exitCode)
			return
		}
		waitTimeout := time.Second
		if !exitObservedAt.IsZero() {
			if remaining := time.Until(exitObservedAt.Add(unifiedExecPostExitCloseWait)); remaining < waitTimeout {
				waitTimeout = remaining
			}
		}
		eventCtx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		event, err := events.Next(eventCtx)
		cancel()
		if err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				finished, recoveryErr := p.recoverRemote(&lastSeq, &exitCode, err)
				if recoveryErr != nil {
					p.finishWithExit(recoveryErr, exitCode)
					return
				}
				if finished {
					return
				}
				continue
			}
			finished, reconcileErr := p.reconcileRemote(&lastSeq, &exitCode)
			if reconcileErr != nil {
				p.finishWithExit(reconcileErr, exitCode)
				return
			}
			if finished {
				return
			}
			continue
		}
		if event.Kind == execserver.ProcessEventLagged {
			// The next retained sequenced event tells us whether the dropped
			// events are newer than the process/read cursor.
			continue
		}
		if event.Seq > lastSeq+1 || (event.Kind == execserver.ProcessEventExited && event.SandboxDenied == nil) {
			finished, reconcileErr := p.reconcileRemote(&lastSeq, &exitCode)
			if reconcileErr != nil {
				p.finishWithExit(reconcileErr, exitCode)
				return
			}
			if finished {
				return
			}
			if event.Seq <= lastSeq {
				continue
			}
		}
		if event.Seq <= lastSeq {
			continue
		}
		switch event.Kind {
		case execserver.ProcessEventOutput:
			data, decodeErr := base64.StdEncoding.DecodeString(event.Chunk)
			if decodeErr != nil {
				p.finishWithExit(decodeErr, exitCode)
				return
			}
			lastSeq = event.Seq
			p.appendOutput(data)
		case execserver.ProcessEventExited:
			lastSeq = event.Seq
			code := event.ExitCode
			exitCode = &code
			exitObservedAt = time.Now()
			if event.SandboxDenied != nil && *event.SandboxDenied {
				p.markSandboxDenied()
				p.finishWithExit(nil, exitCode)
				return
			}
		case execserver.ProcessEventClosed:
			lastSeq = event.Seq
			p.finishWithExit(nil, exitCode)
			return
		}
	}
}

func (p *unifiedExecProcess) reconcileRemote(lastSeq *uint64, exitCode **int) (bool, error) {
	p.mu.Lock()
	remote := p.remote
	p.mu.Unlock()
	if remote == nil {
		return false, errors.New("exec-server client is unavailable")
	}
	waitMS := uint64(0)
	response, err := remote.Read(context.Background(), &execserver.ReadParams{
		ProcessID: p.remoteID,
		AfterSeq:  lastSeq,
		WaitMS:    &waitMS,
	})
	if err != nil {
		return false, err
	}
	return p.applyRemoteReadResponse(response, lastSeq, exitCode)
}

func (p *unifiedExecProcess) applyRemoteReadResponse(response *execserver.ReadResponse, lastSeq *uint64, exitCode **int) (bool, error) {
	if response == nil {
		return false, errors.New("exec-server returned an empty process/read response")
	}
	for _, chunk := range response.Chunks {
		if chunk.Seq <= *lastSeq {
			continue
		}
		p.appendOutput(chunk.Chunk)
	}
	if response.NextSeq > 0 {
		*lastSeq = max(*lastSeq, response.NextSeq-1)
	}
	if response.ExitCode != nil {
		code := *response.ExitCode
		*exitCode = &code
	}
	if response.Failure != nil {
		return false, errors.New(*response.Failure)
	}
	if response.SandboxDenied {
		p.markSandboxDenied()
		p.finishWithExit(nil, *exitCode)
		return true, nil
	}
	if response.Closed {
		p.finishWithExit(nil, *exitCode)
		return true, nil
	}
	return false, nil
}

func (p *unifiedExecProcess) recoverRemote(lastSeq *uint64, exitCode **int, disconnectErr error) (bool, error) {
	p.mu.Lock()
	remoteURL := p.remoteURL
	remoteProvider := p.remoteProvider
	remoteInitializeTimeout := p.remoteInitializeTimeout
	remoteHeaders := p.remoteHeaders.Clone()
	remoteHTTPClient := p.remoteHTTPClient
	remoteStdioCommand := p.remoteStdioCommand
	sessionID := p.remoteSessionID
	processID := p.remoteID
	exited := p.exited
	oldClient := p.remote
	oldEvents := p.remoteEvents
	p.mu.Unlock()
	if exited || (strings.TrimSpace(remoteURL) == "" && remoteProvider == nil) || strings.TrimSpace(sessionID) == "" {
		return false, disconnectErr
	}
	// Stop the disconnected client's own reconnect loop before opening the
	// replacement. Otherwise both the client and this process can attach the
	// same session, consuming an extra exec-server connection.
	if oldEvents != nil {
		oldEvents.Close()
	}
	if oldClient != nil {
		_ = oldClient.Close()
	}
	deadline := time.Now().Add(unifiedExecRemoteRecoveryTimeout)
	lastErr := disconnectErr
	for time.Now().Before(deadline) {
		attemptCtx, cancel := context.WithDeadline(context.Background(), deadline)
		options := execserver.DialClientOptions{
			ClientName:        "codex-go-unified-exec",
			ResumeSessionID:   sessionID,
			InitializeTimeout: remoteInitializeTimeout,
			HTTPHeaders:       remoteHeaders.Clone(),
			HTTPClient:        remoteHTTPClient,
			StdioCommand:      remoteStdioCommand,
		}
		var client *execserver.Client
		var err error
		if remoteProvider != nil {
			client, err = execserver.DialNoiseRendezvousClient(attemptCtx, remoteProvider, options)
		} else {
			client, err = execserver.DialClientWithOptions(attemptCtx, remoteURL, options)
		}
		cancel()
		if err == nil {
			events, subscribeErr := client.SubscribeProcessEvents(processID)
			if subscribeErr != nil {
				_ = client.Close()
				lastErr = subscribeErr
			} else {
				p.mu.Lock()
				policyDecider := p.networkPolicyDecider
				policyTimeout := p.networkPolicyTimeout
				p.mu.Unlock()
				if policyDecider != nil {
					if registerErr := client.RegisterNetworkPolicyController(processID, policyTimeout, policyDecider); registerErr != nil {
						events.Close()
						_ = client.Close()
						lastErr = registerErr
						continue
					}
				}
				waitMS := uint64(0)
				response, readErr := client.Read(context.Background(), &execserver.ReadParams{
					ProcessID: processID,
					AfterSeq:  lastSeq,
					WaitMS:    &waitMS,
				})
				if readErr == nil {
					p.mu.Lock()
					if p.exited {
						p.mu.Unlock()
						events.Close()
						_ = client.Close()
						return true, nil
					}
					p.remote = client
					p.remoteEvents = events
					p.mu.Unlock()
					return p.applyRemoteReadResponse(response, lastSeq, exitCode)
				}
				events.Close()
				_ = client.Close()
				lastErr = readErr
			}
		} else {
			lastErr = err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		delay := unifiedExecRemoteRecoveryRetry
		if delay > remaining {
			delay = remaining
		}
		time.Sleep(delay)
	}
	return false, fmt.Errorf("%v; failed to resume exec-server session: recovery timed out after %s: %w", disconnectErr, unifiedExecRemoteRecoveryTimeout, lastErr)
}

func (p *unifiedExecProcess) writeStdin(input string) error {
	p.mu.Lock()
	stdin := p.stdin
	remote := p.remote
	remoteID := p.remoteID
	p.remoteWrite++
	writeID := p.remoteWrite
	exited := p.exited || p.processExited
	p.mu.Unlock()
	if exited {
		return ErrUnifiedExecStdinClosed
	}
	if remote != nil {
		response, err := remote.Write(context.Background(), &execserver.WriteParams{
			ProcessID: remoteID,
			Chunk:     base64.StdEncoding.EncodeToString([]byte(input)),
			WriteID:   fmt.Sprintf("write-%d", writeID),
		})
		if err != nil {
			return err
		}
		if response.Status != "accepted" {
			// Rust #62557: the executor rejected the write because the process
			// is gone. Mark it exited and keep any exit code it already reported.
			p.markProcessExited()
			return ErrUnifiedExecStdinClosed
		}
		return nil
	}
	if stdin == nil {
		return ErrUnifiedExecStdinClosed
	}
	_, err := io.WriteString(stdin, input)
	return err
}

func (p *unifiedExecProcess) interrupt() error {
	if p == nil {
		return ErrUnifiedExecStdinClosed
	}
	p.mu.Lock()
	remote := p.remote
	remoteID := p.remoteID
	tty := p.tty
	process := (*os.Process)(nil)
	if p.cmd != nil {
		process = p.cmd.Process
	}
	p.mu.Unlock()
	if runtime.GOOS == "windows" && !tty {
		return p.terminate()
	}
	if remote != nil {
		_, err := remote.Signal(context.Background(), &execserver.SignalParams{ProcessID: remoteID, Signal: "interrupt"})
		return err
	}
	return interruptUnifiedExecProcess(process)
}

func (p *unifiedExecProcess) terminate() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	remote := p.remote
	remoteID := p.remoteID
	sandboxProcess := p.sandbox
	process := (*os.Process)(nil)
	if p.cmd != nil {
		process = p.cmd.Process
	}
	p.mu.Unlock()
	if remote != nil {
		_, err := remote.Terminate(context.Background(), &execserver.TerminateParams{ProcessID: remoteID})
		if err == nil {
			// Termination confirms exit without reporting a new exit code; keep
			// any status the output collector published meanwhile.
			p.markProcessExited()
		}
		return err
	}
	if sandboxProcess != nil {
		if err := sandboxProcess.Terminate(); err != nil {
			return err
		}
		p.markProcessExited()
		return nil
	}
	if process == nil {
		p.markProcessExited()
		return nil
	}
	if err := terminateUnifiedExecProcess(process); err != nil {
		return err
	}
	p.markProcessExited()
	return nil
}

func (p *unifiedExecProcess) enforceTimeout(timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.done:
		return
	case <-timer.C:
		p.mu.Lock()
		p.timedOut = true
		p.mu.Unlock()
		_ = p.terminate()
	}
}

func (p *unifiedExecProcess) hasExited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.exitCodeKnown && p.cmd != nil && p.cmd.ProcessState != nil {
		p.exitCode = unifiedExecExitCode(p.cmd.ProcessState, p.waitErr)
		p.exitCodeKnown = true
	}
	return p.exitCodeKnown
}

// markProcessExited records an executor-confirmed exit without clearing the
// exit code, sandbox denial, or failure message another handler may already
// have published (Rust #62557).
func (p *unifiedExecProcess) markProcessExited() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.processExited = true
	p.mu.Unlock()
}

func (p *unifiedExecProcess) appendOutput(data []byte) {
	p.mu.Lock()
	if p.output == nil {
		p.output = newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes)
	}
	_, _ = p.output.Write(data)
	if p.transcript == nil {
		p.transcript = newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes)
	}
	_, _ = p.transcript.Write(data)
	deltas := p.outputDeltasLocked(data, false)
	p.mu.Unlock()
	p.emitOutputDeltas(deltas)
}

func (p *unifiedExecProcess) emitOutputDeltas(deltas []string) {
	for _, delta := range deltas {
		p.emitEvent(UnifiedExecEvent{
			Kind:      UnifiedExecEventOutputDelta,
			CallID:    p.callID,
			ProcessID: p.id,
			Output:    delta,
		})
	}
}

func (p *unifiedExecProcess) flushOutputDeltas() {
	if p == nil {
		return
	}
	p.mu.Lock()
	deltas := p.outputDeltasLocked(nil, true)
	p.mu.Unlock()
	p.emitOutputDeltas(deltas)
}

func (p *unifiedExecProcess) outputDeltasLocked(data []byte, finish bool) []string {
	if p == nil || p.eventSink == nil || (len(data) == 0 && !finish) {
		return nil
	}
	if len(data) > 0 {
		p.eventPending = append(p.eventPending, data...)
	}
	if p.emittedDeltas >= unifiedExecMaxOutputDeltas {
		p.eventPending = nil
		return nil
	}
	remaining := unifiedExecMaxOutputDeltas - p.emittedDeltas
	deltas := make([]string, 0, min(remaining, 4))
	for len(p.eventPending) > 0 && len(deltas) < remaining {
		limit := min(len(p.eventPending), unifiedExecOutputDeltaMaxBytes)
		boundary := unifiedExecUTF8Boundary(p.eventPending[:limit])
		if boundary == 0 {
			if !finish {
				break
			}
			// Malformed or incomplete trailing bytes are still delivered when the
			// producer closes, matching Rust Buffer::finish.
			boundary = limit
		}
		if boundary > limit {
			boundary = limit
		}
		deltas = append(deltas, string(p.eventPending[:boundary]))
		p.eventPending = p.eventPending[boundary:]
		p.emittedDeltas++
	}
	if finish {
		// Quota exhaustion drops any remaining frame candidates; the transcript is
		// already complete independently of delta emission.
		p.eventPending = nil
	}
	return deltas
}

// unifiedExecUTF8Boundary returns the longest prefix that ends on a complete
// UTF-8 scalar. Malformed bytes advance like Rust's from_utf8 error path, while
// an incomplete trailing scalar is retained for the next producer chunk.
func unifiedExecUTF8Boundary(data []byte) int {
	boundary := max(len(data)-utf8.UTFMax+1, 0)
	for boundary < len(data) {
		remaining := data[boundary:]
		if !utf8.FullRune(remaining) {
			break
		}
		_, size := utf8.DecodeRune(remaining)
		if size <= 0 {
			break
		}
		boundary += size
	}
	return boundary
}

func splitUnifiedExecValidUTF8Prefix(buffer []byte, maxBytes int) ([]byte, []byte, bool) {
	if len(buffer) == 0 || maxBytes <= 0 {
		return nil, buffer, false
	}
	maxLen := min(len(buffer), maxBytes)
	split := unifiedExecUTF8Boundary(buffer[:maxLen])
	if split == 0 {
		return nil, buffer, false
	}
	return buffer[:split], buffer[split:], true
}

func (p *unifiedExecProcess) emitEvent(event UnifiedExecEvent) {
	if p == nil {
		return
	}
	p.eventMu.Lock()
	defer p.eventMu.Unlock()
	p.mu.Lock()
	if p.eventSink == nil {
		p.mu.Unlock()
		return
	}
	if !p.eventsStarted {
		p.pendingEvents = append(p.pendingEvents, event)
		p.mu.Unlock()
		return
	}
	sink := p.eventSink
	p.mu.Unlock()
	sink(event)
}

func (p *unifiedExecProcess) startEventStream(begin UnifiedExecEvent) {
	if p == nil {
		return
	}
	p.eventMu.Lock()
	defer p.eventMu.Unlock()
	p.mu.Lock()
	if p.eventsStarted || p.eventSink == nil {
		p.mu.Unlock()
		return
	}
	sink := p.eventSink
	p.eventsStarted = true
	pending := append([]UnifiedExecEvent(nil), p.pendingEvents...)
	p.pendingEvents = nil
	p.mu.Unlock()
	sink(begin)
	for _, event := range pending {
		sink(event)
	}
}

func (p *unifiedExecProcess) markSandboxDenied() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.sandboxDenied = true
	p.mu.Unlock()
}

func (p *unifiedExecProcess) wasSandboxDenied() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sandboxDenied
}

func (p *unifiedExecProcess) snapshotAndDrain() (string, int, bool, int, error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var output []byte
	omittedBytes := 0
	if p.output != nil {
		output, omittedBytes = p.output.DrainWithOmissionMarker()
	}
	return string(output), omittedBytes, p.exitCodeKnown, p.exitCode, p.waitErr, p.timedOut
}

type unifiedExecOutputWriter struct {
	process *unifiedExecProcess
}

func (w unifiedExecOutputWriter) Write(data []byte) (int, error) {
	if w.process != nil {
		w.process.appendOutput(data)
	}
	return len(data), nil
}
