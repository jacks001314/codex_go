package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	bubbletea "charm.land/bubbletea/v2"
	"github.com/coder/websocket"

	appsapi "codex_go/apps"
	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/cloudbackend"
	"codex_go/cloudclient"
	"codex_go/codexuds"
	"codex_go/config"
	"codex_go/doctor"
	"codex_go/features"
	"codex_go/mcp"
	codexnetwork "codex_go/network"
	"codex_go/plugin"
	"codex_go/prompt"
	"codex_go/protocol"
	"codex_go/realtime"
	"codex_go/review"
	"codex_go/sandbox"
	"codex_go/session"
	codextui "codex_go/tui"
	tuiapp "codex_go/tui/app"
	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
	idecontext "codex_go/tui/ide_context"
	codextea "codex_go/tui/tea"
	"codex_go/turn"
	"codex_go/utils"
)

var daemonRestartForTUI = func() error {
	runner := appserverdaemon.NewLifecycleRunnerForCodexHome(auth.DefaultCodexHome(), "")
	_, err := runner.Run(appserverdaemon.LifecycleRestart)
	return err
}

type remoteAppServerDialFunc func(context.Context, string, *websocket.DialOptions) (*websocket.Conn, *http.Response, error)
type remoteAppServerUnixDialFunc func(context.Context, string, bool) (*websocket.Conn, error)

const remoteTUIAccountRequestTimeout = 20 * time.Second

type remoteAppServerTransport interface {
	read(context.Context) ([]byte, error)
	write(context.Context, []byte) error
	close()
}

type remoteAppServerTUIClient struct {
	endpoint *appserverdaemon.RemoteAppServerEndpoint
	// execClient marks the one-shot `codex exec --remote` connection: Rust
	// connects as "codex_exec" with required_human_approval = false.
	execClient     bool
	root           *cli.RootOptions
	state          *codextui.State
	messages       chan<- bubbletea.Msg
	brokers        remoteTUIBrokers
	dial           remoteAppServerDialFunc
	unixDial       remoteAppServerUnixDialFunc
	transport      remoteAppServerTransport
	nextRequestID  int64
	codexHome      string
	platformFamily string
	platformOS     string
	// serverVersion is the connected app server's version from initialize
	// (Rust #63553 startup_catalog_provider gates provider/list on 0.169).
	serverVersion string
	// preferSearchMcp mirrors Rust RemoteAppServerClient::prefer_search_mcp
	// (#66907): the client was constructed for a compatible local daemon and may
	// default eligible thread requests to useSearchMcp=true. The preference is a
	// per-thread request default, never a server feature override.
	preferSearchMcp bool
	// preferSearchMcpCandidate records that this connection targets a local
	// daemon with the local preference enabled; initialize confirms the server
	// version before preferSearchMcp becomes active.
	preferSearchMcpCandidate bool
	turnCompleted            bool
	turnInterrupted          bool
	// turnFailed records the completed turn's failed status so the final
	// TurnCompletedMsg does not report it as a success.
	turnFailed bool
	// turnDurationMS carries the completed turn's protocol duration so the TUI
	// can show "Worked for" completion metadata (Rust #43558).
	turnDurationMS *int64
	// deferredMCPStatus parks MCP startup statuses for a thread this connection
	// does not display yet, for example the side thread requested by a sidebar
	// fork (Rust #59767 defer_side_startup_notification). Entries replay once
	// the thread becomes active instead of being dropped.
	deferredMCPStatusMu sync.Mutex
	deferredMCPStatus   map[string][]appserver.MCPServerStatusUpdatedNotification
	// hostProject retains the last attached local GitHub project so a backend
	// switch that reports a managed cloud cwd can still provision it
	// (Rust #60007 remember_attached_host_project).
	hostProjectMu sync.Mutex
	hostProject   *cloudclient.ProjectEnvironment
	// accountEmailMu guards the single account/update email request so an
	// obsolete identity can never replace a newer one (Rust #50199).
	accountEmailMu        sync.Mutex
	accountEmailRequestID string
	// userVerification tracks the pending user-verification requests so a late
	// or duplicate result cannot answer a prompt that is gone (Rust #43708).
	userVerification UserVerificationRequests
	// reasoningBuffers accumulates streaming reasoning summaries per
	// turn+item so the status row can show the latest usable line
	// (Rust #43921).
	reasoningBuffers map[string]string
	// taskTools, when set, is the session's local task-tools MCP host. The
	// client then points thread/start and thread/fork at the hosted
	// `codex_tui` MCP server instead of the app-server dynamic-tools callback
	// transport (Rust ThreadToolTransport::Mcp vs ::Dynamic).
	taskTools *taskToolsMCPHost
	// writeMu serializes JSON-RPC writes: interactive server requests are
	// answered from their own goroutine so an approval waiting on an inactive
	// thread cannot stall the notification stream (Rust #58720).
	writeMu sync.Mutex
	// connectionDone is closed once this client's transport is gone. A prompt
	// still waiting for the operator is abandoned at that moment: its answer
	// could only travel back over the dead connection, so keeping it registered
	// would leave a stale approval in the broker next to the one the reconnect
	// replays (Rust #58720 drops the reply handle with the connection).
	connectionDoneMu sync.Mutex
	connectionDone   chan struct{}
	// threadParamsMode mirrors Rust AppServerSession::thread_params_mode: the
	// transport, not the CLI flags, decides whether the client or the server
	// owns the conversation's execution settings (Rust #57267). The zero value
	// keeps the client-owned behavior every existing transport uses.
	threadParamsMode ThreadParamsMode
}

type remoteWebSocketTransport struct {
	conn *websocket.Conn
}

type remoteJSONLineTransport struct {
	conn    net.Conn
	reader  *bufio.Reader
	writeMu sync.Mutex
}

type remoteTUIBrokers struct {
	approval    *interactiveApprovalBroker
	elicitation *interactiveElicitationBroker
	userInput   *interactiveUserInputBroker
}

type remoteTUIInterruptController struct {
	ctx      context.Context
	endpoint *appserverdaemon.RemoteAppServerEndpoint
	mu       sync.Mutex
	threadID string
	turnID   string
}

func newRemoteTUIBrokers() remoteTUIBrokers {
	return remoteTUIBrokers{
		approval:    newInteractiveApprovalBroker(),
		elicitation: newInteractiveElicitationBroker(),
		userInput:   newInteractiveUserInputBroker(),
	}
}

func newRemoteTUIInterruptController(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) *remoteTUIInterruptController {
	if ctx == nil {
		ctx = context.Background()
	}
	return &remoteTUIInterruptController{ctx: ctx, endpoint: endpoint}
}

func (c *remoteTUIInterruptController) setActive(threadID string, turnID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.threadID = strings.TrimSpace(threadID)
	c.turnID = strings.TrimSpace(turnID)
	c.mu.Unlock()
}

func (c *remoteTUIInterruptController) clearActive(threadID string, turnID string) {
	if c == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	c.mu.Lock()
	if c.threadID == threadID && c.turnID == turnID {
		c.threadID = ""
		c.turnID = ""
	}
	c.mu.Unlock()
}

// activeTurn reports the controller's tracked active turn when it belongs to
// threadID. Rust's `App::active_turn_id_for_thread` performs the same lookup
// before it interrupts a side thread.
func (c *remoteTUIInterruptController) activeTurn(threadID string) (string, string) {
	if c == nil {
		return "", ""
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return "", ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.threadID != threadID {
		return "", ""
	}
	return c.threadID, c.turnID
}

func (c *remoteTUIInterruptController) interruptCommand() bubbletea.Cmd {
	return func() bubbletea.Msg {
		if err := c.interrupt(); err != nil {
			return codextea.TurnInterruptedMsg{Err: err}
		}
		return nil
	}
}

func (c *remoteTUIInterruptController) interrupt() error {
	if c == nil {
		return errors.New("no active remote turn to interrupt")
	}
	c.mu.Lock()
	threadID := strings.TrimSpace(c.threadID)
	turnID := strings.TrimSpace(c.turnID)
	endpoint := c.endpoint
	ctx := c.ctx
	c.mu.Unlock()
	if threadID == "" || turnID == "" {
		return errors.New("no active remote turn to interrupt")
	}
	client, err := openRemoteSessionClient(ctx, endpoint)
	if err != nil {
		return err
	}
	defer client.close()
	var response turn.TurnInterruptResponse
	return remoteSessionRequest(ctx, client, appserver.MethodTurnInterrupt, turn.TurnInterruptParams{
		ThreadID: threadID,
		TurnID:   turnID,
	}, &response)
}

func (c *remoteTUIInterruptController) steer(request codextea.SubmitRequest, clientID string) error {
	if c == nil {
		return errors.New("no active remote turn to steer")
	}
	c.mu.Lock()
	threadID := strings.TrimSpace(c.threadID)
	turnID := strings.TrimSpace(c.turnID)
	endpoint := c.endpoint
	ctx := c.ctx
	c.mu.Unlock()
	if threadID == "" || turnID == "" {
		return errors.New("no active remote turn to steer")
	}
	params, err := remoteTurnSteerParams(threadID, turnID, clientID, request)
	if err != nil {
		return err
	}
	client, err := openRemoteSessionClient(ctx, endpoint)
	if err != nil {
		return err
	}
	defer client.close()
	// Rust #60462: Cloud question answers steer through the native start-or-steer
	// admission; a Cloud thread has no turn/steer handler.
	if admitter, ok := client.transport.(cloudQuestionAnswerAdmitter); ok && usesCloudQuestionAnswerAdmission(client.threadParamsMode, request) {
		_, admitErr := admitCloudUserMessage(ctx, admitter, turn.TurnStartParams{
			ThreadID:            params.ThreadID,
			ClientUserMessageID: params.ClientUserMessageID,
			Input:               params.Input,
			TurnTrigger:         interactiveTurnTrigger(request),
		})
		return admitErr
	}
	var response turn.TurnSteerResponse
	return remoteSessionRequest(ctx, client, appserver.MethodTurnSteer, params, &response)
}

func (b remoteTUIBrokers) respond(response codextea.ModalResponse) {
	if b.approval != nil {
		b.approval.respond(response)
	}
	if b.elicitation != nil {
		b.elicitation.respond(response)
	}
	if b.userInput != nil {
		b.userInput.respond(response)
	}
}

type remoteAppServerMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

// remoteTransportError marks a connection-level app-server failure, the Go
// analogue of Rust `TypedRequestError::Transport`. Only these failures put the
// TUI offline, so only they retire local voice media (Rust
// App::recover_transport_error -> App::begin_reconnect).
type remoteTransportError struct {
	err error
}

func (e *remoteTransportError) Error() string {
	if e == nil || e.err == nil {
		return "remote app-server transport failed"
	}
	return e.err.Error()
}

func (e *remoteTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// asRemoteTransportError tags a connection-level failure, leaving an already
// tagged error untouched.
func asRemoteTransportError(err error) error {
	if err == nil {
		return nil
	}
	if isRemoteTransportError(err) {
		return err
	}
	return &remoteTransportError{err: err}
}

// isRemoteTransportError reports whether err came from the app-server transport
// rather than from a JSON-RPC response.
func isRemoteTransportError(err error) bool {
	var transportErr *remoteTransportError
	return errors.As(err, &transportErr)
}

func (t *remoteWebSocketTransport) read(ctx context.Context) ([]byte, error) {
	if t == nil || t.conn == nil {
		return nil, asRemoteTransportError(errors.New("remote app-server websocket is not connected"))
	}
	messageType, data, err := t.conn.Read(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if websocket.CloseStatus(err) == websocket.StatusNormalClosure || websocket.CloseStatus(err) == websocket.StatusGoingAway {
			return nil, asRemoteTransportError(io.EOF)
		}
		return nil, asRemoteTransportError(err)
	}
	if messageType != websocket.MessageText {
		return nil, errors.New("remote app-server websocket returned a non-text message")
	}
	return data, nil
}

func (t *remoteWebSocketTransport) write(ctx context.Context, data []byte) error {
	if t == nil || t.conn == nil {
		return asRemoteTransportError(errors.New("remote app-server websocket is not connected"))
	}
	return asRemoteTransportError(t.conn.Write(ctx, websocket.MessageText, data))
}

func (t *remoteWebSocketTransport) close() {
	if t != nil && t.conn != nil {
		_ = t.conn.Close(websocket.StatusNormalClosure, "")
	}
}

func newRemoteJSONLineTransport(conn net.Conn) *remoteJSONLineTransport {
	return &remoteJSONLineTransport{
		conn:   conn,
		reader: bufio.NewReaderSize(conn, 64*1024),
	}
}

func (t *remoteJSONLineTransport) read(ctx context.Context) ([]byte, error) {
	if t == nil || t.conn == nil || t.reader == nil {
		return nil, asRemoteTransportError(errors.New("remote app-server unix socket is not connected"))
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = t.conn.SetReadDeadline(deadline)
	} else {
		_ = t.conn.SetReadDeadline(time.Time{})
	}
	// Rust #63351: stopping the client must release a read the socket would
	// otherwise keep blocked, including a context cancelled without a deadline.
	stopWatch, watchDone := watchContextAbort(ctx, func() { _ = t.conn.SetReadDeadline(time.Now()) })
	defer func() {
		close(stopWatch)
		<-watchDone
	}()
	data, err := t.reader.ReadBytes('\n')
	if len(data) > 0 {
		return data, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, asRemoteTransportError(err)
	}
	return data, nil
}

func (t *remoteJSONLineTransport) write(ctx context.Context, data []byte) error {
	if t == nil || t.conn == nil {
		return asRemoteTransportError(errors.New("remote app-server unix socket is not connected"))
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = t.conn.SetWriteDeadline(deadline)
	} else {
		_ = t.conn.SetWriteDeadline(time.Time{})
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Rust #63351 aborts a transport worker stalled on a socket write. Go's
	// writer is the calling goroutine, so the same guarantee aborts the write:
	// cancelling the request or closing the client releases it instead of
	// leaving it blocked. The watcher stops while writeMu is still held, so it
	// can never expire a later write.
	stopWatch, watchDone := watchContextAbort(ctx, func() { _ = t.conn.SetWriteDeadline(time.Now()) })
	defer func() {
		close(stopWatch)
		<-watchDone
	}()
	if len(data) == 0 || data[len(data)-1] != '\n' {
		data = append(append([]byte(nil), data...), '\n')
	}
	_, err := t.conn.Write(data)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
	return asRemoteTransportError(err)
}

// watchContextAbort runs abort when ctx is cancelled. The returned channels stop
// the watcher and report that it exited; callers stop it before releasing the
// state the abort touches.
func watchContextAbort(ctx context.Context, abort func()) (chan struct{}, chan struct{}) {
	stop := make(chan struct{})
	done := make(chan struct{})
	if ctx == nil || ctx.Done() == nil || abort == nil {
		close(done)
		return stop, done
	}
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			abort()
		case <-stop:
		}
	}()
	return stop, done
}

func (t *remoteJSONLineTransport) close() {
	if t != nil && t.conn != nil {
		_ = t.conn.Close()
	}
}

// remoteTUITaskToolsHostForSession mirrors Rust
// AppServerSession::start_dynamic_tool_mcp (app_server_session.rs:557-565): a
// server-owned conversation never hosts the client's local task-tools MCP
// server or worktree tools. A non-local workspace also keeps the app-server
// dynamic-tools callback transport instead of a hosted MCP server.
func remoteTUITaskToolsHostForSession(mode ThreadParamsMode, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, state *codextui.State, newHost func() *taskToolsMCPHost) *taskToolsMCPHost {
	if mode.SettingsOwner() == ThreadSettingsOwnerServer {
		return nil
	}
	if !interactiveRemoteEndpointIsLocal(endpoint) {
		return nil
	}
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || remoteTUIToolsNamespaceConflict(loaded.Values, DynamicToolNamespace) {
		// Rust #50148: a configured MCP server that owns the TUI tools namespace
		// blocks hosting; the thread then keeps the dynamic-tools callback
		// transport instead.
		return nil
	}
	if newHost == nil {
		return nil
	}
	host := newHost()
	if host == nil {
		return nil
	}
	host.worktrees = interactiveManagedWorktreeToolsForRemoteSession(endpoint, root, state)
	return host
}

func runInteractiveRemoteTUI(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	launchMode := statsigLaunchLocalTUI
	if interactiveRemoteEndpointIsExplicitRemote(root) {
		launchMode = statsigLaunchRemoteTUI
	}
	statsigRuntime := startStatsigLaunch(ctx, loadInteractiveStatsigConfig(root), auth.DefaultCodexHome(), launchMode)
	defer finishStatsigHost(context.Background(), statsigRuntime)
	state := interactiveUIState(root)
	// Pin the launch-owned MCP search preference for this TUI lifetime. The
	// remote server's settings/write replies may update the picker, but they
	// must not change the preference used by this process's connections.
	pinInteractiveSearchMCPPreference(root)
	settings := interactiveTUISettings(root)
	// Rust #53859: a remote TUI records the same launch observation, tagged with
	// the actual connection mode.
	appServerMode := "remote"
	if interactiveRemoteEndpointIsLocal(endpoint) {
		appServerMode = "local_daemon"
	}
	tuiTelemetry := startInteractiveTUITelemetry(root, interactiveDaemonSelectionReason(root, endpoint, interactiveRemoteEndpointIsExplicitRemote(root)), appServerMode, nil)
	defer tuiTelemetry.close()
	// Rust #60662: finish a required gateway device sign-in before this session
	// reads models or opens the alt screen. Explicit remote workspaces own their
	// own credentials, so maybeRunGatewayDeviceLogin skips them.
	if err := maybeRunGatewayDeviceLogin(ctx, root, endpoint, stdout); err != nil {
		return err
	}
	// Rust #47889: keep a bounded tail of this TUI process's diagnostics so a
	// feedback upload can stage it as client-logs.txt on the app-server host.
	defer InstallTUIClientLogCapture()()
	// Rust #39082/#44746: query remote project config layers before starting a
	// thread and persist accepted trust through config/batchWrite on the remote
	// server. Consent runs before server settings are read so a newly saved
	// decision is part of the configuration this session starts with.
	interactiveRemoteTrustCheck(ctx, endpoint, root, shouldRunInteractiveTUI(stdin, stdout))
	// Rust #62387: the custom status line gate belongs to the connected app
	// server's effective configuration. A failed or missing read leaves it off
	// instead of falling back to this client's own configuration file.
	statuslineFeatureEnabled := false
	if remoteSettings, err := interactiveRemoteLoadSettings(ctx, endpoint); err == nil {
		settings = remoteSettings
		restoreSearchMCPFeatureSettings(&settings, root)
		statuslineFeatureEnabled = codextea.StatuslineFeatureEnabledFromConfig(remoteSettings.FeatureSettings)
	}
	settings = interactiveScreenReaderAnimationSettings(settings)
	keymapConfig := interactiveKeymapConfig(root)
	if remoteKeymap, err := interactiveRemoteKeymapConfig(ctx, endpoint); err == nil {
		keymapConfig = remoteKeymap
	}
	accountDisplay, hasChatGPTAccount, requiresOpenAIAuth, workspaceDisplay := interactiveRemoteStatusAccount(ctx, endpoint)
	state.AccountDisplay = accountDisplay
	state.WorkspaceDisplay = workspaceDisplay
	state.HasChatGPTAccount = hasChatGPTAccount
	state.RequiresOpenAIAuth = requiresOpenAIAuth
	daemonCLIExecutable, daemonCLIVersion, daemonCLIPackage := interactiveDaemonCLIIdentity()
	showRawReasoning := interactiveShowRawAgentReasoning(root)
	// Rust #54681: this TUI talks to a distinct backend even when the endpoint
	// is the local daemon; every picker target it produces carries this
	// identity so selections cannot leak into the embedded backend.
	backendID := codextui.NewBackendID()
	historyRegistry := &interactiveHistoryRegistry{threads: map[string]*interactiveHistoryState{}}
	brokers := newRemoteTUIBrokers()
	interrupts := newRemoteTUIInterruptController(ctx, endpoint)
	paramsMode := threadParamsModeForEndpoint(endpoint)
	// Rust #61600: only a Cloud session generates and saves automatic titles
	// through the Cloud account, and only there does a manual rename report an
	// in-flight automatic write instead of waiting for it.
	renameThreadHandler := interactiveRemoteRenameThreadHandler(ctx, endpoint)
	renameAgentsOverviewHandler := interactiveRemoteAgentsOverviewRename(ctx, endpoint, root)
	var cloudTitleGenerator codextea.CloudTitleGenerateFunc
	var cloudThreadNameSaver codextea.CloudThreadNameSaveFunc
	if paramsMode == ThreadParamsModeCloud {
		cloudNameGate := newAutomaticThreadNameGate()
		cloudTitleGenerator = interactiveCloudTitleGenerator(ctx, endpoint)
		cloudThreadNameSaver = interactiveCloudThreadNameSaver(ctx, endpoint, cloudNameGate)
		renameThreadHandler = interactiveCloudRenameThreadHandler(ctx, endpoint, cloudNameGate)
		renameAgentsOverviewHandler = interactiveCloudAgentsOverviewRename(ctx, endpoint, cloudNameGate)
	}
	// Rust #63184: the model's `open_in_codex` tool queues a sidebar preview in
	// this running TUI.
	sidebarOpens := &sidebarOpenDispatcher{}
	taskToolsHost := remoteTUITaskToolsHostForSession(paramsMode, endpoint, root, state, func() *taskToolsMCPHost {
		return &taskToolsMCPHost{openInCodex: sidebarOpens.open}
	})
	defer taskToolsHost.close()
	// The TUI owns the voice helper and relays its handshake through the
	// app-server on a dedicated connection, so a media session never competes
	// with the interactive read loop.
	voice := newVoiceRuntime(voiceRuntimeOptions{
		// The packaged helper is stamped with the same version, so the
		// same-build handshake succeeds in releases and in dev builds.
		buildCommit:         doctor.Version(),
		realtimeSettings:    interactiveRemoteRealtimeSettings(endpoint, func() string { return state.CWD }),
		listVoicesWithError: interactiveRemoteRealtimeVoices(endpoint),
		threadParamsMode:    paramsMode,
		// Rust #61172: the TUI owns the WebRTC peer connection and negotiates
		// the call with this process's provider and credentials; the remote
		// app-server only joins the existing call.
		ownCall: clientOwnedVoiceCall(auth.DefaultCodexHome(), func() string { return state.CWD }, nil, paramsMode != ThreadParamsModeCloud),
		startSession: func(callCtx context.Context, params realtime.StartParams) error {
			client, err := openRemoteSessionClient(callCtx, endpoint)
			if err != nil {
				return err
			}
			defer client.close()
			id, err := client.sendRequest(callCtx, appserver.MethodThreadRealtimeStart, params)
			if err != nil {
				return err
			}
			return client.waitResponse(callCtx, id, nil)
		},
		stopSession: func(callCtx context.Context, threadID string) error {
			client, err := openRemoteSessionClient(callCtx, endpoint)
			if err != nil {
				return err
			}
			defer client.close()
			id, err := client.sendRequest(callCtx, appserver.MethodThreadRealtimeStop, realtime.StopParams{ThreadID: threadID})
			if err != nil {
				return err
			}
			return client.waitResponse(callCtx, id, nil)
		},
	})
	// Rust #51500: shared task pinning. The dashboard learns the pinned section
	// through thread/list + thread/section/move on the same endpoint as the rest
	// of the command center; this is the only place the agents-overview options
	// are built (the standalone `codex agents` dashboard drives the core
	// directly instead of the tea model).
	agentsOverviewPinRequest := interactiveRemoteAgentsOverviewPinRequest(ctx, endpoint, root)
	devicePinsReader, devicePinToggle := agentsOverviewDevicePinOptions(endpoint)
	// Rust #47417: the startup probe runs before the first frame, so `auto`
	// keeps native scrollback for Apple Terminal over SSH.
	stdin = codextea.PrepareTerminal(stdin, stdout)
	terminalAppOverSSH := codextui.TerminalAppOverSSH()
	daemonVersion := interactiveDaemonVersionForEndpoint(endpoint)
	// Rust #61979: a saved MCP statusline provider resolves and reads through
	// the remote app server that owns the displayed thread.
	resolveStatuslineProvider, readStatuslineProvider := interactiveRemoteStatuslineProviderHooks(ctx, endpoint, root)
	discoverStatuslineProviders := interactiveRemoteStatuslineProviderDiscovery(ctx, endpoint, root)
	// Rust #61920: the chooser's Files group inventories the owning thread over
	// the app-server, one backwards page per request.
	// Rust refresh_sidebar_files returns early for a Cloud session, which the
	// client does not page through thread/items/list.
	var onSidebarFiles codextea.SidebarFilesFunc
	var onSidebarDocument codextea.SidebarDocumentFunc
	if paramsMode != ThreadParamsModeCloud {
		sidebarFilesSource := newRemoteSidebarFilesSource(ctx, endpoint)
		sidebarFileHost := newRemoteSidebarFilesHost(
			sidebarFilesSource,
			func() string { return strings.TrimSpace(state.CWD) },
			func() string {
				return sidebarPreviewUnavailableForRemote(sidebarFilesSource.platformFamilyName(), paramsMode.UsesRemoteWorkspace())
			},
		)
		onSidebarFiles = sidebarFileHost.snapshot
		onSidebarDocument = newRemoteSidebarDocumentHost(ctx, endpoint).open
	} else {
		// Rust #70212: Cloud previews stay on the reply's computer and never
		// scan this TUI host's local files.
		onSidebarDocument = newCloudSidebarDocumentHostForEndpoint(ctx, endpoint).open
	}
	options := codextea.Options{
		OnProgramReady:               sidebarOpens.onProgramReady,
		Profile:                      interactiveStringFromSharedProfile(root),
		NoAltScreen:                  interactiveNoAltScreen(root, settings, terminalAppOverSSH),
		AlternateScreenMode:          settings.AlternateScreenMode,
		WindowsTerminalMappedInput:   codextea.WindowsTerminalMappedInputEnabled(),
		TerminalSizeContext:          tuiTelemetry.context,
		TerminalSizeExporter:         tuiTelemetry.exporter,
		TerminalSizeAnalyticsEnabled: tuiTelemetry.analyticsEnabled,
		StatuslineMetrics:            tuiTelemetry.statuslineMetrics,
		LocalDaemonSession:           interactiveRemoteEndpointIsLocal(endpoint),
		OnReadGitDiff:                remoteTUIDiffReader(ctx, endpoint),
		OnReadStatusLineGitSummary:   interactiveRemoteStatusLineGitSummaryReader(ctx, endpoint),
		DiffPermissionProfileAllowed: !hasExplicitRemotePermissionOverride(root),
		LocalSession:                 interactiveRemoteEndpointIsLocal(endpoint),
		DaemonCLIExecutable:          daemonCLIExecutable,
		DaemonCLIVersion:             daemonCLIVersion,
		DaemonCLIPackage:             daemonCLIPackage,
		DaemonVersion:                daemonVersion,
		ServerAddress:                interactiveAppServerDisplayAddress(endpoint),
		ServerVersion:                interactiveAppServerDisplayVersion(daemonVersion),
		DaemonManaged:                interactiveManagedDaemonForEndpoint(endpoint),
		DaemonUpdatesBlockedReason: daemonUpdatesPolicyError(
			strings.TrimSpace(daemonCLIExecutable) != "" &&
				interactiveRemoteEndpointIsLocal(endpoint) &&
				paramsMode != ThreadParamsModeCloud,
		),
		RemoteAppServer: interactiveRemoteEndpointIsExplicitRemote(root),
		// `/rc` manages the verified local background server; any other target
		// leaves it nil so the menu reports that remote control needs that
		// server (Rust remote_control::local_daemon).
		RemoteControlRun:           interactiveRemoteControlRunner(endpoint, daemonVersion),
		AnimationsEnabled:          settings.AnimationsEnabled,
		Effects:                    settings.Effects,
		StatusLineUseColors:        settings.StatusLineUseColors,
		StatusLineProvider:         settings.StatusLineProvider.Clone(),
		StatusLineItems:            optionalTUISettingList(settings.StatusLineItems),
		TerminalTitleItems:         optionalTUISettingList(settings.TerminalTitleItems),
		QuestionEscBack:            settings.QuestionEscBack,
		AutoRecap:                  settings.AutoRecap,
		PromptSuggestions:          settings.PromptSuggestions,
		MouseScrollSpeed:           settings.MouseScrollSpeed,
		RightClickPaste:            interactiveRightClickPasteValue(settings.RightClickPaste),
		CopyOnSelect:               interactiveCopyOnSelectValue(settings.CopyOnSelect),
		CopyOnSelectClearSelection: settings.CopyOnSelectClearSelection != nil && *settings.CopyOnSelectClearSelection,
		StartInVimMode:             settings.StartInVimMode != nil && *settings.StartInVimMode,
		ResumeCWD:                  interactiveResumeCWDValue(settings.ResumeCWD),
		RemoteCWDOverride:          strings.TrimSpace(root.Shared.CWD),
		ExplicitCWDOverride:        strings.TrimSpace(root.Shared.CWD),
		ShowRawReasoning:           showRawReasoning,
		// Managed worktree operations stay local, so a remote session never
		// enables them (Rust #43120/#43286, #54175).
		WorktreesEnabled: false,
		// Rust #43340: the connected server owns named permission profiles.
		OnListModels:                interactiveRemoteListModels(ctx, endpoint),
		OnListModelsScoped:          interactiveRemoteListModelsScoped(ctx, endpoint),
		DefaultModelProvider:        interactiveRemoteDefaultModelProvider(ctx, endpoint),
		OnListPermissionProfiles:    interactiveRemoteListPermissionProfiles(ctx, endpoint),
		OnListModelProviders:        interactiveRemoteModelProviderList(ctx, endpoint),
		OnWriteModelProviderConfig:  interactiveRemoteModelProviderWriter(ctx, endpoint),
		OnSetModelProviderDefault:   interactiveRemoteModelProviderDefaultSetter(ctx, endpoint),
		ModelProviderClientOverride: interactiveRemoteModelProviderClientOverride(root),
		SidebarWidthPercent:         interactiveSidebarWidthPercent(root),
		MaxConversationWidth:        interactiveMaxConversationWidth(root),
		OnUpdateThreadPermissions:   interactiveRemoteUpdateThreadPermissions(ctx, endpoint),
		// The model compares a selection's owner against the backend it displays
		// (Rust #54681). Without this the remote TUI starts with a zero backend
		// id, so the first `/fork` or command-center fork of a fresh session was
		// rejected with "This session belongs to a different backend".
		BackendID:           backendID,
		ServerOwnedSettings: paramsMode.SettingsOwner() == ThreadSettingsOwnerServer,
		// Rust lists the picker's sessions when the picker opens, so the remote
		// TUI does not wait for thread/list (or its linked-worktree discovery)
		// before the first frame; OnListSessionPickerItems runs that request in
		// a background command while the picker shows "Loading sessions…".
		OnListSessionPickerItems: func(scope codextea.SessionPickerScope, cursor string) ([]codextui.SessionSummary, string, string, error) {
			return interactiveRemoteSessionPickerItemPage(ctx, root, endpoint, backendID, scope, cursor)
		},
		SessionPickerCWD:               interactiveSessionPickerCWD(root),
		SessionPickerView:              settings.SessionPickerView,
		CloseCommandCenterOnChatSwitch: settings.CloseCommandCenterOnChatSwitch,
		AgentsOverviewGrouping:         settings.AgentsOverviewGrouping,
		ShowSessionHeader:              true,
		ShowTooltips:                   settings.ShowTooltips,
		ShowServerVersionNotice:        settings.ShowServerVersionNotice,
		FullscreenTranscript:           settings.FullscreenTranscript,
		SessionHeaderVersion:           doctor.Version(),
		InitialHistoryCells:            interactiveUpdateHistoryCells(root),
		WindowsSandboxStartupPrompt:    interactiveRemoteWindowsSandboxStartupPrompt(ctx, root, endpoint, settings.PermissionRequirements),
		OnSessionAction:                interactiveRemoteSessionActionHandler(ctx, endpoint, root, backendID),
		OnListBackgroundTerminals:      interactiveRemoteListBackgroundTerminals(ctx, endpoint),
		OnResumeSession:                interactiveRemoteResumeSessionHandlerWithHistory(ctx, endpoint, root, backendID, historyRegistry),
		OnUnarchiveThread:              interactiveRemoteUnarchiveThreadHandler(ctx, endpoint, root),
		OnSwitchBackendSession:         interactiveBackendSwitchHandler(interactiveRemoteResumeSessionHandlerWithHistory(ctx, endpoint, root, backendID, historyRegistry), backendID),
		OnContinueSafetyRecourse:       interactiveRemoteContinueSafetyRecourse(ctx, endpoint, root, state, backendID),
		OnPromptEdit:                   interactiveRemotePromptEditHandler(ctx, endpoint, root, state, taskToolsHost),
		OnExportTranscript:             interactiveRemoteTranscriptExportHandler(ctx, endpoint, showRawReasoning),
		OnGenerateRecap:                recapGenerateFuncForMode(paramsMode, interactiveRemoteRecapGenerateHandler(ctx, endpoint, root)),
		OnSuggestThreadName:            recapGenerateFuncForMode(paramsMode, interactiveRemoteRecapGenerateHandler(ctx, endpoint, root)),
		OnGenerateCloudThreadTitle:     cloudTitleGenerator,
		OnSaveCloudThreadName:          cloudThreadNameSaver,
		OnLoadTranscriptPreview:        interactiveRemoteTranscriptPreviewHandler(ctx, endpoint),
		OnReadSessionTranscript:        interactiveRemoteSessionTranscriptHandler(ctx, endpoint, showRawReasoning),
		LoadOlderHistory:               interactiveRemoteOlderHistoryLoaderWithRegistryAndRoot(ctx, endpoint, root, historyRegistry),
		OnSidebarFiles:                 onSidebarFiles,
		OnSidebarDocument:              onSidebarDocument,
		OnOpenTranscriptFile: func(request codextea.TranscriptFileOpenRequest) error {
			if interactiveRemoteEndpointIsLocal(endpoint) && !paramsMode.UsesRemoteWorkspace() {
				return openTranscriptFile(request)
			}
			return errors.New("Desktop actions are unavailable for a remote workspace")
		},
		// Rust #63184: a remote backend has no in-process permissions reader,
		// so a model-requested preview asks the user before reading.
		OnSidebarDocumentNeedsConfirmation: func(codextea.SidebarDocumentRequest) bool {
			return paramsMode != ThreadParamsModeCloud && onSidebarDocument != nil
		},
		OnAcknowledgeSessionRead: interactiveRemoteSessionReadAcknowledgeHandler(ctx, endpoint),
		OnRenameThread:           renameThreadHandler,
		OnUpdateDaybreak:         interactiveRemoteDaybreakUpdateHandler(ctx, endpoint),
		OnLogout:                 interactiveRemoteLogoutHandler(ctx, endpoint),
		KeymapConfig:             keymapConfig,
		OnKeymapEdit:             interactiveRemoteKeymapEditHandler(ctx, endpoint),
		OnReadAgents: func(currentThreadID string) ([]codextui.AgentThreadEntry, error) {
			if strings.TrimSpace(currentThreadID) == "" && state != nil {
				currentThreadID = state.ThreadID
			}
			return interactiveRemoteAgentThreadEntries(ctx, endpoint, currentThreadID)
		},
		OnSwitchAgent: func(threadID string) (codextea.AgentThreadSwitchResponse, error) {
			return interactiveRemoteSwitchAgentThreadWithHistory(ctx, endpoint, root, threadID, historyRegistry)
		},
		OnReleaseStartupThread: interactiveRemoteReleaseStartupThreadHandler(ctx, endpoint),
		// Rust #58720: after a transport failure the server replays the
		// approvals it still holds once the waiting threads are resumed, which
		// rebuilds the TUI's background approval queue.
		OnReconnectThreadApprovals: func(threadIDs []string) bubbletea.Cmd {
			return interactiveRemoteReconnectThreadApprovalsCommand(ctx, root, endpoint, brokers, threadIDs)
		},
		AgentsOverviewEmbedded:  false,
		OnAgentsOverviewRefresh: interactiveRemoteAgentsOverviewRefresh(ctx, endpoint, root),
		OnAgentsOverviewSearch:  interactiveRemoteAgentsOverviewSearch(ctx, endpoint, root),
		OnAcknowledgeThreadRead: interactiveRemoteAgentsOverviewAcknowledgeThreadRead(ctx, endpoint, root),
		// Rust #51500: the shared pinned section backs the dashboard's pin
		// group and its `p` shortcut.
		OnAgentsOverviewPinnedThreads:      interactiveRemoteAgentsOverviewPinnedThreads(agentsOverviewPinRequest),
		OnAgentsOverviewTogglePin:          interactiveRemoteAgentsOverviewTogglePin(agentsOverviewPinRequest),
		OnAgentsOverviewDevicePins:         devicePinsReader,
		OnAgentsOverviewToggleDevicePin:    devicePinToggle,
		OnAgentsOverviewDiscoverDevicePins: interactiveRemoteAgentsOverviewDiscoverDevicePins(ctx, endpoint, root),
		OnAgentsOverviewUsage:              interactiveRemoteAgentsOverviewUsage(ctx, endpoint, root),
		OnAgentsOverviewNewSession:         interactiveRemoteAgentsOverviewNewSession(ctx, endpoint, root, state),
		OnAgentsOverviewNewWorktree:        interactiveRemoteAgentsOverviewNewWorktree(ctx, endpoint, root),
		OnAgentsOverviewStop:               interactiveRemoteAgentsOverviewStop(ctx, endpoint, root),
		OnAgentsOverviewArchive:            interactiveRemoteAgentsOverviewArchive(ctx, endpoint, root),
		OnAgentsOverviewDelete:             interactiveRemoteAgentsOverviewDelete(ctx, endpoint, root),
		OnAgentsOverviewRename:             renameAgentsOverviewHandler,
		OnWriteSettings: interactiveRemoteSettingsWriteHandler(ctx, endpoint, root, func() string {
			return remoteSettingsReadCWD(paramsMode, root, state)
		}),
		OnUpdateCollaborationMode:        interactiveRemoteCollaborationModeUpdateHandler(ctx, endpoint, root),
		OnWriteMemorySettings:            interactiveRemoteMemorySettingsWriteHandler(ctx, endpoint, root),
		OnResetMemories:                  interactiveRemoteMemoryResetHandler(ctx, endpoint),
		OnSubmitFeedback:                 interactiveRemoteFeedbackSubmitHandler(ctx, endpoint),
		OnReadIDEContext:                 interactiveIDEContextReader,
		OnApproveAutoReviewDenial:        interactiveRemoteApproveAutoReviewDenialHandler(ctx, endpoint),
		FeatureSettings:                  settings.FeatureSettings,
		StatuslineFeatureEnabled:         &statuslineFeatureEnabled,
		MultiAgentV2MaxConcurrentThreads: settings.MultiAgentV2MaxConcurrentThreads,
		DaybreakDefault:                  settings.DaybreakDefault,
		ReasoningSummary:                 settings.ReasoningSummary,
		ReasoningSummaryAvailable:        settings.ReasoningSummaryAvailable,
		UseMemories:                      settings.UseMemories,
		GenerateMemories:                 settings.GenerateMemories,
		FeedbackEnabled:                  settings.FeedbackEnabled,
		ModelPickerOptions:               interactiveModelPickerOptions(root),
		ServiceTierCommands:              interactiveServiceTierCommands(state.Model),
		// Rust #51253: the server requirements read at startup
		// (interactiveRemoteLoadSettings -> configRequirements/read) constrain the
		// model catalog's service tiers on the TUI's catalog path.
		ServiceTierRequirements: settings.ServiceTierRequirements,
		Personality:             settings.Personality,
		Notifications:           settings.Notifications,
		NotificationMethod:      settings.NotificationMethod,
		NotificationCondition:   settings.NotificationCondition,
		PermissionRequirements:  settings.PermissionRequirements,
		OnStartMCPLogin:         interactiveRemoteMCPLoginStarter(ctx, endpoint),
		// Rust #60319: list the attached side chats and their latest prompts
		// through the shared app server, then open a saved chat in the sidebar.
		OnListSideChats:       interactiveRemoteListSideChats(ctx, endpoint),
		OnReadSideChatPrompts: interactiveRemoteReadSideChatPrompts(ctx, endpoint),
		OnOpenSideChat:        interactiveRemoteOpenSideChat(ctx, endpoint, root),
		// Rust #60280: a shared app server only sends startup updates after
		// subscription and may run a different MCP configuration, so wait only
		// for the servers it reports.
		HideRateLimitModelNudge: settings.HideRateLimitModelNudge,
		TUITheme:                settings.TUITheme,
		StartupConfigWarnings:   remoteTUIStartupConfigWarnings(settings.TUITheme),
		TUIPet:                  settings.TUIPet,
		CodexHome:               auth.DefaultCodexHome(),
		HistoryPersistence:      settings.HistoryPersistence,
		PetEnv:                  environmentMapFromEnviron(os.Environ()),
		OnPostNotification:      interactiveNotificationPoster(stdout),
		OnSubmitRequest: func(request codextea.SubmitRequest) bubbletea.Cmd {
			return interactiveRemoteTurnCommandWithTaskTools(ctx, root, endpoint, state, request, brokers, taskToolsHost, interrupts)
		},
		OnUserShellCommand: interactiveRemoteUserShellCommand(ctx, endpoint, paramsMode),
		OnSteerRequest:     interrupts.steer,
		OnInterrupt: func() bubbletea.Cmd {
			return interrupts.interruptCommand()
		},
		OnSafetyBufferingRetry: func(threadID, turnID, model, prompt string, daybreakPaused bool) bubbletea.Cmd {
			return interactiveRemoteSafetyBufferingRetryCommand(ctx, root, endpoint, state, threadID, turnID, model, prompt, daybreakPaused, brokers, taskToolsHost)
		},
		OnModalResponse: func(response codextea.ModalResponse) bubbletea.Cmd {
			brokers.respond(response)
			return interactiveRemoteModelSelectionCommandForMode(paramsMode, ctx, endpoint, state, response.Picker)
		},
		OnAppLinkAction: interactiveAppLinkActionHandler(),
		OnReadTokenActivity: func(view chatwidget.TokenActivityView) (chatwidget.TokenActivityResponse, error) {
			return interactiveRemoteReadTokenActivity(ctx, endpoint, view)
		},
		OnReadRateLimitResetCredits: func() (int64, error) {
			return interactiveRemoteReadRateLimitResetCredits(ctx, endpoint)
		},
		OnConsumeRateLimitResetCredit: func(idempotencyKey string) (chatwidget.RateLimitResetConsumeOutcome, error) {
			return interactiveRemoteConsumeRateLimitResetCredit(ctx, endpoint, idempotencyKey)
		},
		OnReadRateLimits:         interactiveRemoteRateLimitsReader(ctx, endpoint),
		OnReadRateLimitSnapshots: interactiveRemoteRateLimitSnapshotsReader(ctx, endpoint),
		OnReadThreadUsage:        interactiveRemoteThreadUsageReader(ctx, endpoint),

		// Rust #61979: the saved MCP statusline provider footer.
		OnResolveStatuslineProvider:   resolveStatuslineProvider,
		OnReadStatuslineProvider:      readStatuslineProvider,
		OnDiscoverStatuslineProviders: discoverStatuslineProviders,

		OnReadPlanHistory:                  interactivePlanHistoryReader(root),
		OnReadBackendBanner:                interactiveRemoteBackendBannerReader(ctx, endpoint),
		OnReadGatewayOrganizationNotice:    interactiveRemoteGatewayOrganizationNotice(ctx, endpoint),
		OnDismissGatewayOrganizationNotice: interactiveDismissRemoteGatewayOrganizationNotice(ctx, endpoint),
		OnBackendBannerAction: interactiveBackendBannerActionHandler(
			interactiveRemoteAddCreditsNudgeSender(ctx, endpoint),
		),
		OnReadGoal: func(threadID string) (*appserver.Goal, error) {
			return interactiveRemoteReadGoal(ctx, endpoint, threadID)
		},
		OnEnsureThread: func() bubbletea.Cmd {
			return interactiveRemoteEnsureThreadCommand(ctx, root, endpoint, state, brokers, taskToolsHost)
		},
		OnGoalContinuation: interactiveRemoteGoalContinuationCommand(ctx, root, endpoint, state, brokers, taskToolsHost, interrupts),
		OnSetGoal: func(threadID string, objective *string, tokenBudget *int64, status *appserver.GoalStatus) (appserver.Goal, error) {
			return interactiveRemoteSetGoal(ctx, endpoint, threadID, objective, tokenBudget, status)
		},
		OnClearGoal: func(threadID string) (bool, error) {
			return interactiveRemoteClearGoal(ctx, endpoint, threadID)
		},
		OnGoalEditText: func(threadID string, objective string) (string, error) {
			return interactiveRemoteGoalEditText(ctx, endpoint, threadID, objective)
		},
		OnGoalDraftMaterialize: func(draft codextui.GoalDraft) (string, error) {
			return interactiveRemoteGoalDraftMaterialize(ctx, endpoint, draft)
		},
		OnStartWindowsSandboxSetup: func(mode chatwidget.WindowsSandboxMode, cwd string) (codextea.WindowsSandboxSetupOutcome, error) {
			setupCWD := strings.TrimSpace(cwd)
			if setupCWD == "" {
				setupCWD = interactiveSessionPickerCWD(root)
			}
			return interactiveRemoteStartWindowsSandboxSetup(ctx, endpoint, mode, setupCWD)
		},
		OnReadWindowsSandboxState: interactiveRemoteWindowsSandboxStateHandler(ctx, endpoint),
		OnOpenDesktopThread:       interactiveOpenDesktopThread,
		OnVoiceConversationStart: func(threadID string, attemptID uint64) bubbletea.Cmd {
			return voice.startCmd(threadID, attemptID)
		},
		OnVoiceApplyAnswer: func(threadID string, attemptID uint64, answer string) bubbletea.Cmd {
			return voice.applyAnswerCmd(threadID, attemptID, answer)
		},
		OnVoiceCloseHelper: voice.close,
		OnVoiceSetMicrophoneMuted: func(muted bool) error {
			return voice.setMicrophoneMuted(muted)
		},
		OnVoicePeaks:     voice.peaks,
		OnVoiceSettings:  interactiveRemoteVoiceSettings(endpoint, func() string { return state.CWD }),
		OnVoiceSaveVoice: interactiveRemoteVoiceSaver(endpoint, func() string { return state.CWD }),
		// Rust #49437/#49836: the device rows list through a short-lived local
		// helper (audio runs on the TUI's machine) and persist audio.microphone
		// / audio.speaker / audio.microphone_channel through the endpoint.
		OnVoiceListDevices:      voiceListDevicesCmd(voice),
		OnVoiceSaveDevice:       voiceSaveDeviceCmd(remoteVoiceAudioConfig(endpoint)),
		OnVoiceSaveInputChannel: voiceSaveInputChannelCmd(remoteVoiceAudioConfig(endpoint)),
		OnVoiceAppendSpeech: interactiveRemoteSpeechSender(endpoint, func() string {
			return state.ThreadID
		}),
		OnReadRolloutPath: func(threadID string) (string, error) {
			if strings.TrimSpace(threadID) == "" {
				return "", nil
			}
			client, err := openRemoteSessionClient(ctx, endpoint)
			if err != nil {
				return "", err
			}
			defer client.close()
			thread, err := remoteTUIReadThread(ctx, client, threadID, false)
			if err != nil {
				return "", err
			}
			if thread.Path == nil {
				return "", nil
			}
			return *thread.Path, nil
		},
		OnDetectExternalAgent: interactiveRemoteExternalAgentDetectHandler(endpoint),
		OnImportExternalAgent: interactiveRemoteExternalAgentImportHandler(endpoint),
		OnReadHooks: func(target codextui.HooksListTarget) (appserver.HookListEntry, error) {
			return interactiveRemoteReadHooks(ctx, endpoint, target)
		},
		OnWriteHookConfig: interactiveRemoteHookConfigWriter(ctx, endpoint),
		OnReadPlugins: func(cwd string, forceRefetch bool) (plugin.PluginListResponse, error) {
			pluginCWD := strings.TrimSpace(cwd)
			if pluginCWD == "" {
				pluginCWD = interactiveSessionPickerCWD(root)
			}
			return interactiveRemoteReadPlugins(ctx, endpoint, pluginCWD, forceRefetch)
		},
		OnReadPlugin: func(params plugin.PluginReadParams) (plugin.PluginReadResponse, error) {
			return interactiveRemotePluginCall[plugin.PluginReadResponse](ctx, endpoint, appserver.MethodPluginRead, params)
		},
		OnInstallPlugin: func(params plugin.PluginInstallParams) (plugin.PluginInstallResponse, error) {
			return interactiveRemotePluginCall[plugin.PluginInstallResponse](ctx, endpoint, appserver.MethodPluginInstall, params)
		},
		OnUninstallPlugin: func(params plugin.PluginUninstallParams) (plugin.PluginUninstallResponse, error) {
			return interactiveRemotePluginCall[plugin.PluginUninstallResponse](ctx, endpoint, appserver.MethodPluginUninstall, params)
		},
		OnWritePluginEnabled: func(pluginID string, enabled bool) error {
			_, err := interactiveRemotePluginCall[config.ConfigWriteResponse](ctx, endpoint, appserver.MethodConfigValueWrite, config.ConfigValueWriteParams{
				KeyPath:       "plugins." + strings.TrimSpace(pluginID),
				Value:         map[string]any{"enabled": enabled},
				MergeStrategy: config.MergeUpsert,
			})
			return err
		},
		OnAddMarketplace: func(params plugin.MarketplaceAddParams) (plugin.MarketplaceAddResponse, error) {
			return interactiveRemotePluginCall[plugin.MarketplaceAddResponse](ctx, endpoint, appserver.MethodMarketplaceAdd, params)
		},
		OnRemoveMarketplace: func(params plugin.MarketplaceRemoveParams) (plugin.MarketplaceRemoveResponse, error) {
			return interactiveRemotePluginCall[plugin.MarketplaceRemoveResponse](ctx, endpoint, appserver.MethodMarketplaceRemove, params)
		},
		OnUpgradeMarketplace: func(params plugin.MarketplaceUpgradeParams) (plugin.MarketplaceUpgradeResponse, error) {
			return interactiveRemotePluginCall[plugin.MarketplaceUpgradeResponse](ctx, endpoint, appserver.MethodMarketplaceUpgrade, params)
		},
		OnOpenPluginURL:            auth.OpenBrowser,
		OnOpenURL:                  auth.OpenBrowser,
		OnPrimarySelectionWrite:    codextui.WritePrimarySelection,
		OnPrimarySelectionRead:     codextui.ReadPrimarySelection,
		OnPrimarySelectionRelease:  codextui.ReleasePrimarySelection,
		OnFetchStartupAnnouncement: fetchStartupAnnouncementTip,
		PluginUserMarketplaces:     settings.PluginUserMarketplaces,
		PluginGitMarketplaces:      settings.PluginGitMarketplaces,
		OnReadSkills: func(cwd string, forceReload bool) (appserver.SkillsListResponse, error) {
			skillsCWD := strings.TrimSpace(cwd)
			if skillsCWD == "" {
				skillsCWD = interactiveSessionPickerCWD(root)
			}
			return interactiveRemoteReadSkills(ctx, endpoint, skillsCWD, forceReload)
		},
		OnWriteSkillEnabled: interactiveRemoteSkillEnabledWriter(ctx, endpoint),
		OnFuzzyFileSearch: func(query string, cwd string, cancellationToken string) (appserver.FuzzyFileSearchResponse, error) {
			searchCWD := strings.TrimSpace(cwd)
			if searchCWD == "" {
				searchCWD = interactiveSessionPickerCWD(root)
			}
			return interactiveRemoteFuzzyFileSearch(ctx, endpoint, query, searchCWD, cancellationToken)
		},
		// The remote TUI registers the codex_tui task-management namespace with
		// this app server, so task mentions are enabled for it (Rust
		// chat_widget.set_task_mentions_enabled(task_tools_available)).
		OnSearchTasks: interactiveRemoteTaskMentionSearch(ctx, endpoint),
		// Threads started by an earlier process keep their persisted task-tool
		// capability (Rust AppServerSession::task_tools_available).
		OnTaskToolsAvailable: func(threadID string) bool {
			return remoteTaskToolThreadAvailable(auth.DefaultCodexHome(), threadID)
		},
		// /experimental is populated from this server's feature catalog (Rust
		// experimental_features::fetch) instead of the compiled registry.
		OnReadExperimentalFeatures: interactiveRemoteExperimentalFeatures(ctx, endpoint),
		OnReadApps: func(threadID string, forceRefetch bool) (appsapi.AppListResponse, error) {
			if strings.TrimSpace(threadID) == "" && state != nil {
				threadID = state.ThreadID
			}
			return interactiveRemoteReadApps(ctx, endpoint, threadID, forceRefetch)
		},
		OnStartReviewCommand:  interactiveRemoteReviewStartCommand(ctx, root, endpoint, state, brokers, interrupts),
		OnStartCompactCommand: interactiveRemoteCompactStartCommand(ctx, root, endpoint, state, brokers),
		OnStartSide: func(params codextea.SideStartParams) (codextea.SideStartResponse, error) {
			return interactiveRemoteStartSide(ctx, root, endpoint, state, params, taskToolsHost)
		},
		OnCloseSide: func(params codextea.SideCloseParams) (codextea.SideCloseResponse, error) {
			return interactiveRemoteCloseSide(ctx, endpoint, params, interrupts)
		},
		HasChatGPTAccount:  hasChatGPTAccount,
		RequiresOpenAIAuth: requiresOpenAIAuth,
	}
	model, err := codextea.Run(ctx, state, options, stdin, stdout)
	if err != nil {
		return err
	}
	if model != nil && model.PendingDaemonRestart() {
		if err := daemonRestartForTUI(); err != nil {
			return fmt.Errorf("restart background server: %w", err)
		}
		return runInteractiveRemoteTUI(ctx, root, endpoint, stdin, stdout, stderr)
	}
	return runPendingDaemonUpdate(ctx, tuiTelemetry, model, stdout, stderr)
}

// interactiveRemoteControlRunner builds the `/rc` runner for a verified local
// background server and returns nil for every other target.
func interactiveRemoteControlRunner(endpoint *appserverdaemon.RemoteAppServerEndpoint, daemonVersion string) codextea.RemoteControlRunFunc {
	socketPath, verified := verifiedLocalDaemonEndpoint(endpoint)
	if !verified {
		return nil
	}
	return remoteControlTUIRunner(socketPath, daemonVersion)
}

func interactiveRemoteStatusAccount(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) (string, bool, *bool, string) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	response, err := remoteReadAccount(reqCtx, endpoint)
	if err != nil {
		return "", false, nil, ""
	}
	display, hasChatGPTAccount, requiresOpenAIAuth := remoteStatusAccountValues(response)
	return display, hasChatGPTAccount, requiresOpenAIAuth, remoteStatusWorkspaceValue(response)
}

func remoteStatusAccountValues(response *auth.GetAccountResponse) (string, bool, *bool) {
	if response == nil {
		return "", false, nil
	}
	display, hasChatGPTAccount := interactiveAccountDisplay(response.Account)
	requiresOpenAIAuth := response.RequiresOpenAIAuth
	return display, hasChatGPTAccount, &requiresOpenAIAuth
}

func interactiveRemoteKeymapConfig(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) (*codextui.KeymapConfig, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return nil, err
	}
	defer client.close()
	return interactiveRemoteReadKeymapConfig(reqCtx, client)
}

func interactiveRemoteKeymapEditHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.KeymapEditFunc {
	return func(edit codextui.KeymapEdit) (*codextui.KeymapConfig, string, error) {
		if err := edit.Validate(); err != nil {
			return nil, "", err
		}
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return nil, "", err
		}
		defer client.close()
		var response config.ConfigWriteResponse
		params := config.ConfigValueWriteParams{
			KeyPath:       edit.KeyPath(),
			Value:         edit.ConfigValue(),
			MergeStrategy: config.MergeReplace,
		}
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodConfigValueWrite, params, &response); err != nil {
			return nil, "", err
		}
		keymap, err := interactiveRemoteReadKeymapConfig(reqCtx, client)
		if err != nil {
			return nil, "", err
		}
		message := interactiveKeymapEditMessage(edit)
		if strings.TrimSpace(response.FilePath) != "" {
			message += " Saved to " + response.FilePath + "."
		}
		return keymap, message, nil
	}
}

func interactiveRemoteReadKeymapConfig(ctx context.Context, client *remoteAppServerTUIClient) (*codextui.KeymapConfig, error) {
	var response config.ConfigReadResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodConfigRead, config.ConfigReadParams{}, &response); err != nil {
		return nil, err
	}
	return codextui.KeymapConfigFromConfigValues(response.Config)
}

func interactiveRemoteReadTokenActivity(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, view chatwidget.TokenActivityView) (chatwidget.TokenActivityResponse, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return chatwidget.TokenActivityResponse{}, err
	}
	defer client.close()
	var response auth.GetAccountTokenUsageResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodGetAccountTokenUsage, map[string]any{}, &response); err != nil {
		return chatwidget.TokenActivityResponse{}, err
	}
	return remoteTokenActivityResponseFromAuth(response), nil
}

func interactiveRemoteReadRateLimitResetCredits(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) (int64, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return 0, err
	}
	defer client.close()
	var response auth.GetAccountRateLimitsResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodGetAccountRateLimits, map[string]any{}, &response); err != nil {
		return 0, err
	}
	if response.RateLimitResetCredits == nil || response.RateLimitResetCredits.AvailableCount <= 0 {
		return 0, nil
	}
	return response.RateLimitResetCredits.AvailableCount, nil
}

func interactiveRemoteConsumeRateLimitResetCredit(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, idempotencyKey string) (chatwidget.RateLimitResetConsumeOutcome, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return "", err
	}
	defer client.close()
	params := auth.ConsumeRateLimitResetCreditParams{IdempotencyKey: strings.TrimSpace(idempotencyKey)}
	var response auth.ConsumeRateLimitResetCreditResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodConsumeAccountRateLimitResetCredit, params, &response); err != nil {
		return "", err
	}
	return remoteRateLimitResetOutcomeFromAuth(response.Outcome)
}

func interactiveRemoteLoadSettings(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) (codextea.SettingsWriteResult, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return codextea.SettingsWriteResult{}, err
	}
	defer client.close()
	return interactiveRemoteReadSettings(reqCtx, client)
}

func interactiveRemoteReadGoal(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, threadID string) (*appserver.Goal, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return nil, err
	}
	defer client.close()
	var response appserver.GoalGetResponse
	params := appserver.GoalGetParams{ThreadID: strings.TrimSpace(threadID)}
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodThreadGoalGet, params, &response); err != nil {
		return nil, err
	}
	return response.Goal, nil
}

func interactiveRemoteGoalEditText(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, threadID string, objective string) (string, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return objective, err
	}
	defer client.close()
	return resolveGoalObjectiveText(remoteGoalFS(reqCtx, client), client.codexHome, objective)
}

func interactiveRemoteGoalDraftMaterialize(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, draft codextui.GoalDraft) (string, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return "", err
	}
	defer client.close()
	return materializeGoalDraft(remoteGoalFS(reqCtx, client), client.codexHome, draft)
}

func interactiveRemoteSetGoal(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, threadID string, objective *string, tokenBudget *int64, status *appserver.GoalStatus) (appserver.Goal, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return appserver.Goal{}, err
	}
	defer client.close()
	params := tuiGoalSetParams(threadID, objective, tokenBudget, status)
	if params.Objective != nil {
		materialized, materializeErr := materializeOversizedGoalObjective(
			remoteGoalFS(reqCtx, client),
			client.codexHome,
			*params.Objective,
		)
		if materializeErr != nil {
			return appserver.Goal{}, materializeErr
		}
		params.Objective = &materialized
	}
	var response appserver.GoalSetResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodThreadGoalSet, params, &response); err != nil {
		return appserver.Goal{}, err
	}
	return response.Goal, nil
}

func interactiveRemoteClearGoal(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, threadID string) (bool, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return false, err
	}
	defer client.close()
	var response appserver.GoalClearResponse
	params := tuiGoalClearParams(threadID)
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodThreadGoalClear, params, &response); err != nil {
		return false, err
	}
	return response.Cleared, nil
}

func interactiveRemoteSettingsWriteHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, readCWD ...func() string) codextea.SettingsWriteFunc {
	return func(edits []codextea.SettingsEdit) (codextea.SettingsWriteResult, error) {
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return codextea.SettingsWriteResult{}, err
		}
		defer client.close()
		configEdits := make([]config.ConfigEdit, 0, len(edits))
		for _, edit := range edits {
			keyPath := strings.TrimSpace(edit.KeyPath)
			if keyPath == "" {
				continue
			}
			configEdits = append(configEdits, config.ConfigEdit{
				KeyPath:       keyPath,
				Value:         edit.Value,
				MergeStrategy: config.MergeReplace,
			})
		}
		cwd := ""
		for _, read := range readCWD {
			if read != nil {
				cwd = strings.TrimSpace(read())
			}
		}
		if len(configEdits) == 0 {
			result, err := interactiveRemoteReadSettings(reqCtx, client, cwd)
			restoreSearchMCPFeatureSettings(&result, root)
			return result, err
		}
		var response config.ConfigWriteResponse
		// Rust config_update::write_config_batch always asks the server to reload
		// the user config so the running session picks up the change.
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodConfigBatchWrite, config.ConfigBatchWriteParams{
			Edits:            configEdits,
			ReloadUserConfig: true,
		}, &response); err != nil {
			return codextea.SettingsWriteResult{}, err
		}
		result, err := interactiveRemoteReadSettings(reqCtx, client, cwd)
		if err != nil {
			return codextea.SettingsWriteResult{}, err
		}
		restoreSearchMCPFeatureSettings(&result, root)
		result.FilePath = response.FilePath
		result.WriteStatus = response.Status
		return result, nil
	}
}

func interactiveRemoteCollaborationModeUpdateHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.CollaborationModeUpdateFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string, mode chatwidget.CollaborationMode) error {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return nil
		}
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClientWithRoot(reqCtx, endpoint, launchRoot)
		if err != nil {
			return err
		}
		defer client.close()
		return remoteTUIUpdateThreadSettings(reqCtx, client, appserver.SettingsUpdateParams{
			ThreadID:          threadID,
			CollaborationMode: interactiveCollaborationModePayload(&mode),
		})
	}
}

func interactiveRemoteMemorySettingsWriteHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.MemorySettingsWriteFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string, useMemories bool, generateMemories bool, generateChanged bool) (codextea.SettingsWriteResult, error) {
		result, err := interactiveRemoteSettingsWriteHandler(ctx, endpoint, launchRoot)([]codextea.SettingsEdit{
			{KeyPath: "memories.use_memories", Value: useMemories},
			{KeyPath: "memories.generate_memories", Value: generateMemories},
		})
		if err != nil || !generateChanged || strings.TrimSpace(threadID) == "" {
			return result, err
		}
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return result, fmt.Errorf("Saved memory settings, but failed to update the current thread: %w", err)
		}
		defer client.close()
		params := appserver.ThreadMemoryModeSetParams{ThreadID: strings.TrimSpace(threadID), Mode: interactiveThreadMemoryMode(generateMemories)}
		var response appserver.ThreadMemoryModeSetResponse
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodThreadMemoryModeSet, params, &response); err != nil {
			return result, fmt.Errorf("Saved memory settings, but failed to update the current thread: %w", err)
		}
		return result, nil
	}
}

func interactiveRemoteMemoryResetHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.MemoryResetFunc {
	return func() error {
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return err
		}
		defer client.close()
		var response appserver.MemoryResetResponse
		return remoteSessionRequest(reqCtx, client, appserver.MethodMemoryReset, map[string]any{}, &response)
	}
}

func interactiveRemoteFeedbackSubmitHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.FeedbackSubmitFunc {
	return func(params appserver.FeedbackUploadParams) (appserver.FeedbackUploadResponse, error) {
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return appserver.FeedbackUploadResponse{}, err
		}
		defer client.close()
		// Rust #47889: attach this TUI's own diagnostics by staging them on the
		// app-server host, which is where feedback/upload resolves extraLogFiles.
		cleanup := stageRemoteFeedbackClientLogs(remoteGoalFS(reqCtx, client), client.codexHome, TUIClientLogTail(), &params)
		if cleanup != nil {
			defer cleanup()
		}
		var response appserver.FeedbackUploadResponse
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodFeedbackUpload, params, &response); err != nil {
			return appserver.FeedbackUploadResponse{}, err
		}
		return response, nil
	}
}

func interactiveRemoteApproveAutoReviewDenialHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.AutoReviewDenialApproveFunc {
	return func(threadID string, entry chatwidget.AutoReviewDenialEntry) error {
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return err
		}
		defer client.close()
		params := appserver.ThreadApproveGuardianDeniedActionParams{
			ThreadID: strings.TrimSpace(threadID),
			Event:    append(json.RawMessage(nil), entry.Event...),
		}
		var response appserver.ThreadApproveGuardianDeniedActionResponse
		return remoteSessionRequest(reqCtx, client, appserver.MethodThreadApproveGuardianDeniedAction, params, &response)
	}
}

func interactiveRemoteReadSettings(ctx context.Context, client *remoteAppServerTUIClient, cwd ...string) (codextea.SettingsWriteResult, error) {
	params := config.ConfigReadParams{}
	for _, value := range cwd {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			params.CWD = &trimmed
		}
	}
	var response config.ConfigReadResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodConfigRead, params, &response); err != nil {
		return codextea.SettingsWriteResult{}, err
	}
	result := interactiveSettingsFromConfig(&config.Config{Values: response.Config})
	var requirements config.ConfigRequirementsReadResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodConfigRequirementsRead, map[string]any{}, &requirements); err != nil {
		// Rust #57267: only a cloud transport may omit the conventional
		// requirements catalog (app_server_session.rs:824-833); every other
		// mode and error still fails the bootstrap instead of silently
		// dropping the server's requirements.
		if !cloudConfigRequirementsUnsupported(client.threadParamsMode, err) {
			return codextea.SettingsWriteResult{}, err
		}
	} else {
		result.PermissionRequirements = interactivePermissionRequirementsFromConfigRequirements(requirements.Requirements)
		// Rust #51253: the same configRequirements/read response the settings load
		// already performs also carries the server's speed policies, which the TUI
		// constrains its model catalog's service tiers with
		// (constrain_server_service_tiers at the TUI bootstrap).
		result.ServiceTierRequirements = &requirements
	}
	return result, nil
}

func interactiveRemoteStartWindowsSandboxSetup(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, mode chatwidget.WindowsSandboxMode, cwd string) (codextea.WindowsSandboxSetupOutcome, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return codextea.WindowsSandboxSetupOutcome{}, err
	}
	defer client.close()
	params := sandbox.WindowsSetupStartParams{Mode: remoteWindowsSandboxSetupMode(mode)}
	if strings.TrimSpace(cwd) != "" {
		trimmed := strings.TrimSpace(cwd)
		params.CWD = &trimmed
	}
	var response sandbox.WindowsSetupStartResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodWindowsSandboxSetupStart, params, &response); err != nil {
		return codextea.WindowsSandboxSetupOutcome{}, err
	}
	return codextea.WindowsSandboxSetupOutcome{Started: response.Started}, nil
}

func remoteWindowsSandboxSetupMode(mode chatwidget.WindowsSandboxMode) sandbox.WindowsSetupMode {
	switch mode {
	case chatwidget.WindowsSandboxModeUnelevated, chatwidget.WindowsSandboxModeDefault:
		return sandbox.WindowsSetupUnelevated
	default:
		return sandbox.WindowsSetupElevated
	}
}

func interactiveRemoteReadHooks(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, target codextui.HooksListTarget) (appserver.HookListEntry, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return appserver.HookListEntry{}, fmt.Errorf("hooks/list failed in TUI: %w", err)
	}
	defer client.close()
	params := codextui.BuildHooksListParams(target)
	var response appserver.HookListResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodHooksList, params, &response); err != nil {
		var rpcErr *remoteRPCError
		if errors.As(err, &rpcErr) {
			return appserver.HookListEntry{}, codextui.HooksListRequestError(rpcErr.Message, rpcErr.Code)
		}
		return appserver.HookListEntry{}, fmt.Errorf("hooks/list failed in TUI: %w", err)
	}
	return codextui.HooksListEntryFromResponse(response, target)
}

func interactiveRemoteHookConfigWriter(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.HookConfigWriteFunc {
	return func(params config.ConfigBatchWriteParams) error {
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return err
		}
		defer client.close()
		var response config.ConfigWriteResponse
		return remoteSessionRequest(reqCtx, client, appserver.MethodConfigBatchWrite, params, &response)
	}
}

func interactiveRemoteReadPlugins(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, cwd string, forceRefetch bool) (plugin.PluginListResponse, error) {
	params := plugin.PluginListParams{IncludeInstalled: true, ForceRefetch: forceRefetch}
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		params.CWDs = []string{cwd}
	}
	return interactiveRemotePluginCall[plugin.PluginListResponse](ctx, endpoint, appserver.MethodPluginList, params)
}

func interactiveRemotePluginCall[T any](ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, method appserver.Method, params any) (T, error) {
	var response T
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return response, err
	}
	defer client.close()
	if err := remoteSessionRequest(reqCtx, client, method, params, &response); err != nil {
		return response, err
	}
	return response, nil
}

func interactiveRemoteReadApps(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, threadID string, forceRefetch bool) (appsapi.AppListResponse, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return appsapi.AppListResponse{}, err
	}
	defer client.close()
	params := appsapi.AppListParams{ForceRefetch: forceRefetch}
	if strings.TrimSpace(threadID) != "" {
		threadID = strings.TrimSpace(threadID)
		params.ThreadID = &threadID
	}
	var response appsapi.AppListResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodAppList, params, &response); err != nil {
		return appsapi.AppListResponse{}, err
	}
	return response, nil
}

func interactiveRemoteStartReview(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, params review.StartParams) (review.StartResponse, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return review.StartResponse{}, err
	}
	defer client.close()
	var response review.StartResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodReviewStart, params, &response); err != nil {
		return review.StartResponse{}, err
	}
	return response, nil
}

func interactiveRemoteStartSide(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, state *codextui.State, params codextea.SideStartParams, taskTools ...*taskToolsMCPHost) (codextea.SideStartResponse, error) {
	var taskToolsHost *taskToolsMCPHost
	if len(taskTools) > 0 {
		taskToolsHost = taskTools[0]
	}
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClientWithRoot(reqCtx, endpoint, root)
	if err != nil {
		return codextea.SideStartResponse{}, err
	}
	defer client.close()
	parentThreadID := strings.TrimSpace(params.ParentThreadID)
	if parentThreadID == "" && state != nil {
		parentThreadID = strings.TrimSpace(state.ThreadID)
	}
	if parentThreadID == "" {
		return codextea.SideStartResponse{}, errors.New("remote thread/fork requires a parent thread id")
	}
	storage := params.Storage
	if !storage.Attached() {
		storage = codextea.SideChatStorageTemporary
	}
	forkAndInject := func(storage codextea.SideChatStorage) (*appserver.ThreadForkResponse, error) {
		forkParams, err := remoteSideThreadForkParamsForMode(threadParamsModeForEndpoint(endpoint), root, state, parentThreadID, params.RuntimeWorkspaceRoots, storage)
		if err != nil {
			return nil, err
		}
		// A side conversation forked from a task-tools thread keeps the namespace
		// (Rust ThreadToolTransport::configure_mcp).
		mergeTaskToolsMCPConfig(&forkParams.Config, taskToolsHost)
		var forkResponse appserver.ThreadForkResponse
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodThreadFork, forkParams, &forkResponse); err != nil {
			// A paginated parent rejects an ephemeral fork that copies turns; the
			// child then inherits the source lineage and pages its own history.
			if forkParams.ExcludeTurns || !isHistoryPaginationUnsupportedError(err) {
				return nil, err
			}
			forkParams.ExcludeTurns = true
			forkResponse = appserver.ThreadForkResponse{}
			if retryErr := remoteSessionRequest(reqCtx, client, appserver.MethodThreadFork, forkParams, &forkResponse); retryErr != nil {
				return nil, retryErr
			}
		}
		if forkResponse.Thread == nil || strings.TrimSpace(forkResponse.Thread.ID) == "" {
			return nil, errors.New("thread/fork response did not include a side thread id")
		}
		sideThreadID := strings.TrimSpace(forkResponse.Thread.ID)
		var injectResponse appserver.ThreadInjectItemsResponse
		injectParams := appserver.ThreadInjectItemsParams{
			ThreadID: sideThreadID,
			Items: []json.RawMessage{
				codextea.SideConversationPolicyItem(storage),
				codextea.SideBoundaryPromptItem(),
			},
		}
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodThreadInjectItems, injectParams, &injectResponse); err != nil {
			return nil, fmt.Errorf("prepare side conversation %s: %w", sideThreadID, err)
		}
		return &forkResponse, nil
	}
	forkResponse, err := forkAndInject(storage)
	if err != nil && storage.Attached() && isAttachedSideChatUnsupportedError(err) {
		storage = codextea.SideChatStorageTemporary
		forkResponse, err = forkAndInject(storage)
	}
	if err != nil {
		return codextea.SideStartResponse{}, err
	}
	sideThreadID := strings.TrimSpace(forkResponse.Thread.ID)
	inheritedName := ""
	if forkResponse.Thread.Name != nil {
		inheritedName = strings.TrimSpace(*forkResponse.Thread.Name)
	}
	return codextea.SideStartResponse{
		ParentThreadID: parentThreadID,
		SideThreadID:   sideThreadID,
		Storage:        storage,
		InheritedName:  inheritedName,
	}, nil
}

func interactiveRemoteCloseSide(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, params codextea.SideCloseParams, interrupts ...*remoteTUIInterruptController) (codextea.SideCloseResponse, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	sideThreadID := strings.TrimSpace(params.SideThreadID)
	if sideThreadID == "" {
		return codextea.SideCloseResponse{}, errors.New("remote thread/unsubscribe requires a side thread id")
	}
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return codextea.SideCloseResponse{}, err
	}
	defer client.close()
	// Rust archives an attached side chat instead of deleting it; the archive
	// action removes it from the saved Side chats list but keeps its history.
	if params.Storage.Attached() {
		var archiveResponse appserver.ThreadArchiveResponse
		archiveParams := appserver.ThreadArchiveParams{ThreadID: sideThreadID}
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodThreadArchive, archiveParams, &archiveResponse); err != nil {
			return codextea.SideCloseResponse{}, err
		}
		return codextea.SideCloseResponse{}, nil
	}
	// Rust `App::discard_side_thread` interrupts the side thread's running turn
	// through `AppServerSession::turn_interrupt` before it unsubscribes; a side
	// thread that is only unsubscribed keeps its turn running on the server, since
	// the app-server unloads an abandoned thread only once it is inactive. The
	// interrupt is best effort, like `discard_side_thread_in_background`.
	if active := activeRemoteTUISideTurn(interrupts, sideThreadID); active != nil {
		var interruptResponse turn.TurnInterruptResponse
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodTurnInterrupt, *active, &interruptResponse); err != nil {
			slog.Warn("failed to interrupt side conversation", "side_thread_id", sideThreadID, "error", err)
		}
	}
	var response appserver.ThreadUnsubscribeResponse
	unsubscribeParams := appserver.ThreadUnsubscribeParams{ThreadID: sideThreadID}
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodThreadUnsubscribe, unsubscribeParams, &response); err != nil {
		return codextea.SideCloseResponse{}, err
	}
	return codextea.SideCloseResponse{}, nil
}

// activeRemoteTUISideTurn returns the turn/interrupt params for the side thread's
// in-flight turn when the TUI is currently tracking one, mirroring Rust's
// `App::active_turn_id_for_thread` lookup. It returns nil when no controller is
// wired or the tracked turn belongs to another thread.
func activeRemoteTUISideTurn(interrupts []*remoteTUIInterruptController, sideThreadID string) *turn.TurnInterruptParams {
	for _, controller := range interrupts {
		if controller == nil {
			continue
		}
		threadID, turnID := controller.activeTurn(sideThreadID)
		if threadID == "" || turnID == "" {
			continue
		}
		return &turn.TurnInterruptParams{ThreadID: threadID, TurnID: turnID}
	}
	return nil
}

// remoteTUIStartupConfigWarnings reports the TUI-side startup warnings for the
// remote app. Rust validates the final config's `tui.theme` when it applies the
// syntax-highlight override and pushes the notice into the same startup
// warnings list the app-server config warnings use.
func remoteTUIStartupConfigWarnings(theme string) []string {
	if warning := codextui.ThemeStartupWarning(theme, auth.DefaultCodexHome()); warning != "" {
		return []string{warning}
	}
	return nil
}

func interactiveRemoteReadSkills(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, cwd string, forceReload bool) (appserver.SkillsListResponse, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return appserver.SkillsListResponse{}, err
	}
	defer client.close()
	params := appserver.SkillsListParams{ForceReload: forceReload}
	if strings.TrimSpace(cwd) != "" {
		params.CWDs = []string{strings.TrimSpace(cwd)}
	}
	var response appserver.SkillsListResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodSkillsList, params, &response); err != nil {
		return appserver.SkillsListResponse{}, err
	}
	return response, nil
}

func interactiveRemoteSkillEnabledWriter(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.SkillEnabledWriteFunc {
	return func(path string, enabled bool) (bool, error) {
		reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return false, err
		}
		defer client.close()
		params := appserver.SkillsConfigWriteParams{Path: strings.TrimSpace(path), Enabled: enabled}
		var response appserver.SkillsConfigWriteResponse
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodSkillsConfigWrite, params, &response); err != nil {
			return false, err
		}
		return response.EffectiveEnabled, nil
	}
}

func interactiveRemoteFuzzyFileSearch(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, query string, cwd string, cancellationToken string) (appserver.FuzzyFileSearchResponse, error) {
	reqCtx, cancel := remoteTUIAccountRequestContext(ctx)
	defer cancel()
	client, err := openRemoteSessionClient(reqCtx, endpoint)
	if err != nil {
		return appserver.FuzzyFileSearchResponse{}, err
	}
	defer client.close()
	params := appserver.FuzzyFileSearchParams{Query: query}
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		params.Roots = []string{cwd}
	}
	if cancellationToken = strings.TrimSpace(cancellationToken); cancellationToken != "" {
		params.CancellationToken = &cancellationToken
	}
	var response appserver.FuzzyFileSearchResponse
	if err := remoteSessionRequest(reqCtx, client, appserver.MethodFuzzyFileSearch, params, &response); err != nil {
		return appserver.FuzzyFileSearchResponse{}, err
	}
	return response, nil
}

func remoteTUIAccountRequestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, remoteTUIAccountRequestTimeout)
}

// interactiveRemoteTaskMentionSearch mirrors Rust task_mentions::spawn_search
// against the remote app server: a state-DB thread/list title filter merged with
// the recent thread list for the mention popup's task candidates (#62691).
func interactiveRemoteTaskMentionSearch(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.TaskMentionSearchFunc {
	return func(searchCtx context.Context, query string, currentThreadID string, cwd string) ([]codextui.TaskMention, error) {
		if searchCtx == nil {
			searchCtx = ctx
		}
		reqCtx, cancel := remoteTUIAccountRequestContext(searchCtx)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return nil, err
		}
		cloud := endpointAppServerTransport(endpoint) == appServerTransportCloud
		run := remoteTaskMentionSearchRunner(client, cloud)
		matches := searchTaskMentionsWithRunner(reqCtx, run, query, strings.TrimSpace(currentThreadID), cwd)
		client.close()
		return matches, nil
	}
}

// remoteTaskMentionSearchRunner joins the title-filtered page and the recent
// thread list on one connection. Both requests are sent before either reply is
// read so the single reader can dispatch them by id, mirroring Rust's
// AppServerRequestHandle. The hosted Cloud backend has no title filter, so it
// keeps the recent list (Rust #62691).
func remoteTaskMentionSearchRunner(client *remoteAppServerTUIClient, cloud bool) taskMentionSearchRunner {
	return func(ctx context.Context, recent appserver.ThreadListParams, filtered appserver.ThreadListParams) (
		appserver.ThreadListResponse, error, appserver.ThreadListResponse, error,
	) {
		// Rust #65164: the hosted backend lists only its own originators, so the
		// mention search asks for that allowlist on every page it reads.
		if cloud {
			recent.Originators = hostedDiscoveryOriginators()
			filtered.Originators = hostedDiscoveryOriginators()
		}
		runCtx, cancel := context.WithTimeout(ctx, taskMentionSearchTimeout)
		defer cancel()
		var recentResponse appserver.ThreadListResponse
		var filteredResponse appserver.ThreadListResponse
		specs := []remoteRequestSpec{{method: appserver.MethodThreadList, params: recent, target: &recentResponse}}
		if !cloud {
			specs = append(specs, remoteRequestSpec{method: appserver.MethodThreadList, params: filtered, target: &filteredResponse})
		}
		outcomes := remoteSessionRequestBatch(runCtx, client, specs)
		if cloud {
			return recentResponse, outcomes[0].err, filteredResponse, errTaskMentionCloudTitleFilterUnsupported
		}
		return recentResponse, outcomes[0].err, filteredResponse, outcomes[1].err
	}
}

func trimStringPtrRemote(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	return &trimmed
}

func cloneInt64PtrRemote(value *int64) *int64 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneGoalStatusPtrRemote(value *appserver.GoalStatus) *appserver.GoalStatus {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func remoteTokenActivityResponseFromAuth(response auth.GetAccountTokenUsageResponse) chatwidget.TokenActivityResponse {
	out := chatwidget.TokenActivityResponse{
		Summary: chatwidget.TokenActivitySummary{
			LifetimeTokens:        response.Summary.LifetimeTokens,
			PeakDailyTokens:       response.Summary.PeakDailyTokens,
			LongestRunningTurnSec: response.Summary.LongestRunningTurnSec,
			CurrentStreakDays:     response.Summary.CurrentStreakDays,
			LongestStreakDays:     response.Summary.LongestStreakDays,
		},
	}
	if response.DailyUsageBuckets != nil {
		buckets := make([]chatwidget.TokenActivityDailyBucket, 0, len(response.DailyUsageBuckets))
		for _, bucket := range response.DailyUsageBuckets {
			buckets = append(buckets, chatwidget.TokenActivityDailyBucket{
				StartDate: strings.TrimSpace(bucket.StartDate),
				Tokens:    bucket.Tokens,
			})
		}
		out.DailyUsageBuckets = &buckets
	}
	return out
}

func remoteRateLimitResetOutcomeFromAuth(outcome auth.ConsumeRateLimitResetCreditOutcome) (chatwidget.RateLimitResetConsumeOutcome, error) {
	switch outcome {
	case auth.ResetCreditOutcomeReset:
		return chatwidget.RateLimitResetOutcomeReset, nil
	case auth.ResetCreditOutcomeAlreadyRedeemed:
		return chatwidget.RateLimitResetOutcomeAlreadyRedeemed, nil
	case auth.ResetCreditOutcomeNothingToReset:
		return chatwidget.RateLimitResetOutcomeNothingToReset, nil
	case auth.ResetCreditOutcomeNoCredit:
		return chatwidget.RateLimitResetOutcomeNoCredit, nil
	default:
		return "", fmt.Errorf("unknown rate limit reset outcome %q", outcome)
	}
}

func runInteractiveRemotePrompt(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	state := interactiveUIState(root)
	messages := make(chan bubbletea.Msg, 256)
	runInteractiveRemoteTurn(ctx, root, endpoint, state, codextea.SubmitRequest{Prompt: root.Prompt}, messages, remoteTUIBrokers{}, nil)
	var turnErr error
	for message := range messages {
		switch msg := message.(type) {
		case codextea.ThreadEventMsg:
			if msg.Event.Delta != nil && msg.Event.Delta.Text != "" {
				_, _ = io.WriteString(stdout, msg.Event.Delta.Text)
			}
			if msg.Event.Error != nil && strings.TrimSpace(msg.Event.Error.Message) != "" {
				turnErr = errors.New(strings.TrimSpace(msg.Event.Error.Message))
			}
		case codextea.TurnCompletedMsg:
			if msg.Err != nil {
				turnErr = msg.Err
			}
		}
	}
	if turnErr != nil {
		fmt.Fprintln(stderr, turnErr.Error())
	}
	return turnErr
}

// interactiveRemoteSessionPickerItemPage lists one page of sessions from the
// connected app server. Rust's picker sends thread/list the active cwd filter,
// archive status and cursor (resume_picker.rs thread_list_params), so a remote
// picker pages the same way it does locally.
func interactiveRemoteSessionPickerItemPage(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, backendID codextui.BackendID, scope codextea.SessionPickerScope, cursor string) ([]codextui.SessionSummary, string, string, error) {
	if scope.Archived == nil {
		// The Delete picker lists both statuses; keep its merged snapshot.
		items, notice := interactiveRemoteSessionPickerItems(ctx, root, endpoint, backendID)
		return items, "", notice, nil
	}
	client, err := openRemoteSessionClient(ctx, endpoint)
	if err != nil {
		return nil, "", "", err
	}
	defer client.close()
	return sessionPickerItemPageOnClient(ctx, client, root, backendID, scope, cursor)
}

// sessionPickerItemPageOnClient is Rust's resume_picker::load_app_server_page:
// one picker page read from a session the caller already holds, so the page
// loader is independent of how the connection was opened (and of the #65164
// hosted-discovery scope the session applies).
func sessionPickerItemPageOnClient(ctx context.Context, client *remoteAppServerTUIClient, root *cli.RootOptions, backendID codextui.BackendID, scope codextea.SessionPickerScope, cursor string) ([]codextui.SessionSummary, string, string, error) {
	archived := *scope.Archived
	params := remoteTUIThreadListParams(root, archived)
	if limit := scope.Limit; limit > 0 {
		params.Limit = &limit
	}
	if scope.All {
		params.CWD = nil
	} else if len(scope.CWDs) > 0 {
		params.CWD = &appserver.ThreadListCwdFilter{Values: append([]string(nil), scope.CWDs...)}
	}
	cursor = strings.TrimSpace(cursor)
	if cursor != "" {
		params.Cursor = &cursor
	}
	response, err := client.discoverThreads(ctx, params)
	if err != nil {
		return nil, "", "", err
	}
	items := codextui.SessionSummariesFromAppServerThreadsWithReadStates(response.Data, archived, response.ReadStates)
	next := ""
	if response.NextCursor != nil {
		next = strings.TrimSpace(*response.NextCursor)
	}
	if next == cursor {
		next = ""
	}
	return codextui.StampSessionSummariesBackend(items, backendID), next, "", nil
}

func interactiveRemoteSessionPickerItems(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, backendID codextui.BackendID) ([]codextui.SessionSummary, string) {
	client, err := openRemoteSessionClient(ctx, endpoint)
	if err != nil {
		return nil, ""
	}
	defer client.close()
	// Rust #58202: the resume picker includes every provider so chats saved
	// under a previous provider stay discoverable; fork lookups still filter.
	items := []codextui.SessionSummary{}
	catalog := codextui.NewThreadCatalog()
	for _, archived := range []bool{false, true} {
		catalog.Reset()
		params := remoteTUIThreadListParams(root, archived)
		seenCursors := map[string]bool{}
		for {
			request, ok := catalog.BeginPage(backendID, codextui.SessionPageLoadStoreDefault)
			if !ok {
				break
			}
			params.Cursor = request.Cursor
			response, err := client.discoverThreads(ctx, params)
			if err != nil {
				catalog.FinishPage(request, codextui.SessionPage{}, err)
				if len(items) > 0 {
					return items, "Could not load more sessions"
				}
				return nil, ""
			}
			page := codextui.SessionPage{
				Rows: codextui.SessionSummariesFromAppServerThreadsWithReadStates(
					response.Data,
					archived,
					response.ReadStates,
				),
				NextCursor: response.NextCursor,
			}
			if page.NextCursor != nil {
				next := strings.TrimSpace(*page.NextCursor)
				if next == "" || seenCursors[next] {
					page.NextCursor = nil
				} else {
					seenCursors[next] = true
				}
			}
			finished, finishErr, accepted := catalog.FinishPage(request, page, nil)
			if !accepted {
				break
			}
			if finishErr != nil {
				if len(items) > 0 {
					return items, "Could not load more sessions"
				}
				return nil, ""
			}
			items = append(items, finished.Rows...)
			if finished.NextCursor == nil {
				break
			}
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			return items[i].ThreadID > items[j].ThreadID
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})
	return codextui.StampSessionSummariesBackend(items, backendID), ""
}

// remoteTUIHistoryModelProvider mirrors Rust #49161: an explicit CLI/profile
// provider wins, otherwise the connected server's effective configuration
// supplies the provider for history discovery.
func remoteTUIHistoryModelProvider(ctx context.Context, client *remoteAppServerTUIClient, root *cli.RootOptions) string {
	cwd := interactiveSessionPickerCWD(root)
	service := interactiveConfigService(root)
	localParams := &config.ConfigReadParams{IncludeLayers: true}
	if cwd != "" {
		localParams.CWD = &cwd
	}
	if local, err := service.Read(localParams); err == nil && local != nil {
		provider := interactiveStringFromConfig(local.Config, "model_provider")
		if config.HasLaunchSetting(local.Layers, remoteCLIConfigOverrideKeys(root), "model_provider") {
			if provider == "" {
				provider = "openai"
			}
			return provider
		}
	}
	var read config.ConfigReadResponse
	params := config.ConfigReadParams{}
	if cwd != "" {
		params.CWD = &cwd
	}
	if err := remoteSessionRequest(ctx, client, appserver.MethodConfigRead, params, &read); err != nil {
		return ""
	}
	if provider := interactiveStringFromConfig(read.Config, "model_provider"); provider != "" {
		return provider
	}
	return "openai"
}

func interactiveRemoteSessionActionHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, backendID codextui.BackendID) codextea.SessionActionFunc {
	return func(selection codextui.SessionSelection) (*codextui.SessionSummary, error) {
		// Rust #54681: reject a selection listed by another backend before any
		// request reaches this one.
		if err := selection.Target.EnsureBackend(backendID); err != nil {
			return nil, err
		}
		threadID := strings.TrimSpace(selection.Target.ThreadID)
		if threadID == "" {
			return nil, errors.New("remote session action requires a thread id")
		}
		// Rust #43330: a remote fork inherits the parent task's saved
		// permissions, so explicit launch overrides are refused before the
		// request reaches the app server.
		if selection.Kind == codextui.SessionSelectionFork &&
			interactiveRemoteEndpointIsExplicitRemote(root) && hasExplicitRemotePermissionOverride(root) {
			return nil, errors.New(remoteForkPermissionOverrideMessage)
		}
		// Rust #69107: a native hosted conversation forks through Cloud's own
		// allocation and opens only the child it returns.
		if selection.Kind == codextui.SessionSelectionFork &&
			threadParamsModeForEndpoint(endpoint) == ThreadParamsModeCloud {
			return interactiveRemoteCloudFork(ctx, endpoint, threadID)
		}
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
		if err != nil {
			return nil, err
		}
		defer client.close()
		switch selection.Kind {
		case codextui.SessionSelectionFork:
			var response appserver.ThreadForkResponse
			params := appserver.ThreadForkParams{
				ThreadID:    threadID,
				HistoryMode: session.ForkAll,
			}
			if err := remoteSessionRequest(ctx, client, appserver.MethodThreadFork, params, &response); err != nil {
				return nil, err
			}
			// Rust inherits the parent's task-tool capability for the fork.
			if response.Thread != nil {
				inheritRemoteTaskToolCapability(auth.DefaultCodexHome(), threadID, response.Thread.ID)
			}
			return remoteTUISessionSummaryFromThread(response.Thread, false), nil
		case codextui.SessionSelectionArchive:
			var response appserver.ThreadArchiveResponse
			if err := remoteSessionRequest(ctx, client, appserver.MethodThreadArchive, appserver.ThreadArchiveParams{ThreadID: threadID}, &response); err != nil {
				return nil, err
			}
			return nil, nil
		case codextui.SessionSelectionUnarchive:
			var response appserver.ThreadUnarchiveResponse
			if err := remoteSessionRequest(ctx, client, appserver.MethodThreadUnarchive, appserver.ThreadUnarchiveParams{ThreadID: threadID}, &response); err != nil {
				return nil, err
			}
			return remoteTUISessionSummaryFromThread(response.Thread, false), nil
		case codextui.SessionSelectionDelete:
			var response appserver.ThreadDeleteResponse
			if err := remoteSessionRequest(ctx, client, appserver.MethodThreadDelete, appserver.ThreadDeleteParams{ThreadID: threadID}, &response); err != nil {
				return nil, err
			}
			return nil, nil
		default:
			return nil, nil
		}
	}
}

// interactiveRemoteCloudFork allocates a Cloud child of the current
// conversation and opens only that child (Rust #69107). Cloud inherits the
// source configuration and chooses the child's environment, so no local launch
// settings travel. A child that is created but cannot be opened reports the
// `codex --cloud resume` command that opens it, so a retry never forks twice.
func interactiveRemoteCloudFork(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, parentThreadID string) (*codextui.SessionSummary, error) {
	parentThreadID = strings.TrimSpace(parentThreadID)
	client, err := openRemoteSessionClient(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer client.close()
	thread, err := cloudForkOpenedChild(ctx, client, parentThreadID)
	if err != nil {
		return nil, err
	}
	summary := remoteTUISessionSummaryFromThread(thread, false)
	if summary == nil {
		return nil, fmt.Errorf("Fork created. To open it, run codex --cloud resume %s.\nCloud did not return the forked conversation.", thread.ID)
	}
	// Keep the parent lineage the fork was created from even when the opened
	// snapshot omits it, mirroring Rust fork_cloud_thread.
	summary.ForkedFromID = parentThreadID
	return summary, nil
}

// cloudForkOpenedChild allocates a Cloud child of parentThreadID and opens only
// that child (Rust #69107 fork_cloud_thread). Cloud inherits the source
// configuration and chooses the child's environment, so no local launch
// settings travel.
func cloudForkOpenedChild(ctx context.Context, client *remoteAppServerTUIClient, parentThreadID string) (*appserver.Thread, error) {
	parentThreadID = strings.TrimSpace(parentThreadID)
	child, err := client.cloudForkThread(ctx, parentThreadID, nil)
	if err != nil {
		return nil, fmt.Errorf("Cloud fork failed: %w", err)
	}
	child = strings.TrimSpace(child)
	// Rust #69107 fork_cloud_thread: a child that is not a thread ID, or that
	// names the parent, cannot be opened safely and must not be forked again.
	if !isUUIDLike(child) || child == parentThreadID {
		return nil, errors.New("Cloud returned an invalid fork ID. Check your chats before retrying.")
	}
	// Only a failed allocation can enter archived-source recovery. Repeating the
	// fork after the child exists would allocate another one, so every later
	// failure points at the child that was already created.
	resumeParams := appserver.ThreadResumeParams{ThreadID: child, ExcludeTurns: true}
	resumed, err := remoteTUIResumeThreadForNavigationWithForkParent(ctx, client, resumeParams, parentThreadID)
	if err != nil {
		return nil, fmt.Errorf("Fork created. To open it, run codex --cloud resume %s.\n%w", child, err)
	}
	if resumed == nil || resumed.Thread == nil {
		return nil, fmt.Errorf("Fork created. To open it, run codex --cloud resume %s.\nCloud resume did not return thread settings.", child)
	}
	if resumed.Thread.ForkedFromID == nil || strings.TrimSpace(*resumed.Thread.ForkedFromID) == "" {
		parent := parentThreadID
		resumed.Thread.ForkedFromID = &parent
	}
	return resumed.Thread, nil
}

func interactiveRemoteRenameThreadHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.ThreadRenameFunc {
	return func(threadID string, name string) error {
		threadID = strings.TrimSpace(threadID)
		name = strings.TrimSpace(name)
		if threadID == "" {
			return errors.New("remote rename requires a thread id")
		}
		client, err := openRemoteSessionClient(ctx, endpoint)
		if err != nil {
			return err
		}
		defer client.close()
		var response appserver.ThreadSetNameResponse
		return remoteSessionRequest(ctx, client, appserver.MethodThreadNameSet, appserver.ThreadSetNameParams{ThreadID: threadID, Name: name}, &response)
	}
}

// interactiveRemoteListBackgroundTerminals reads every page of a thread's live
// background terminals from the app server (Rust #59319 list_background_terminals).
func interactiveRemoteListBackgroundTerminals(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.ListBackgroundTerminalsFunc {
	return func(threadID string) ([]codextea.BackgroundTerminal, error) {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return nil, errors.New("remote background terminal list requires a thread id")
		}
		client, err := openRemoteSessionClient(ctx, endpoint)
		if err != nil {
			return nil, err
		}
		defer client.close()
		terminals := make([]codextea.BackgroundTerminal, 0)
		var cursor *string
		for {
			var response appserver.BackgroundTerminalsListResponse
			params := appserver.BackgroundTerminalsListParams{ThreadID: threadID, Cursor: cursor}
			if err := remoteSessionRequest(ctx, client, appserver.MethodThreadBackgroundTerminalsList, params, &response); err != nil {
				return nil, err
			}
			for _, terminal := range response.Data {
				terminals = append(terminals, codextea.BackgroundTerminal{
					ItemID:    terminal.ItemID,
					ProcessID: terminal.ProcessID,
					Command:   terminal.Command,
				})
			}
			if response.NextCursor == nil || strings.TrimSpace(*response.NextCursor) == "" {
				return terminals, nil
			}
			next := strings.TrimSpace(*response.NextCursor)
			cursor = &next
		}
	}
}

func interactiveRemoteDaybreakUpdateHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.DaybreakUpdateFunc {
	return func(threadID string, enabled bool) error {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return errors.New("remote Daybreak update requires a thread id")
		}
		client, err := openRemoteSessionClient(ctx, endpoint)
		if err != nil {
			return err
		}
		defer client.close()
		value := enabled
		var response map[string]any
		return remoteSessionRequest(ctx, client, appserver.MethodThreadMetadataUpdate, appserver.ThreadMetadataUpdateParams{
			ThreadID:        threadID,
			DaybreakEnabled: &value,
		}, &response)
	}
}

func interactiveRemoteLogoutHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.LogoutFunc {
	return func() error {
		client, err := openRemoteSessionClient(ctx, endpoint)
		if err != nil {
			return err
		}
		defer client.close()
		var response auth.LogoutAccountResponse
		return remoteSessionRequest(ctx, client, appserver.MethodLogoutAccount, map[string]any{}, &response)
	}
}

func interactiveRemoteResumeSessionHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, backendID codextui.BackendID) codextea.SessionResumeFunc {
	return interactiveRemoteResumeSessionHandlerWithHistory(ctx, endpoint, root, backendID, &interactiveHistoryRegistry{threads: map[string]*interactiveHistoryState{}})
}

func interactiveRemoteResumeSessionHandlerWithHistory(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, backendID codextui.BackendID, historyRegistry *interactiveHistoryRegistry) codextea.SessionResumeFunc {
	return func(selection codextui.SessionSelection) (codextea.SessionResumeResponse, error) {
		// Rust #54681: a foreign selection is refused before the resume request.
		if err := selection.Target.EnsureBackend(backendID); err != nil {
			return codextea.SessionResumeResponse{}, err
		}
		threadID := strings.TrimSpace(selection.Target.ThreadID)
		if threadID == "" {
			return codextea.SessionResumeResponse{}, errors.New("remote resume requires a thread id")
		}
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
		if err != nil {
			return codextea.SessionResumeResponse{}, err
		}
		defer client.close()
		// Rust #53816: check the selected thread's metadata before resuming and
		// refuse Guardian review threads. A failed metadata read preserves the
		// existing resume behavior.
		resumeCWD := strings.TrimSpace(selection.ResumeCWD)
		var metadataThread *appserver.Thread
		paginatedHistory := false
		if thread, readErr := remoteTUIReadThread(ctx, client, threadID, false); readErr == nil && thread != nil {
			metadataThread = thread
			paginatedHistory = thread.HistoryMode == appserver.ThreadHistoryPaginated
			parentThreadID := ""
			if thread.ParentThreadID != nil {
				parentThreadID = *thread.ParentThreadID
			}
			if guardErr := validateResumeTargetSource(string(thread.Source), parentThreadID); guardErr != nil {
				return codextea.SessionResumeResponse{}, guardErr
			}
			if resumeCWD != "" && remoteTUISameCWD(resumeCWD, selection.Target.CWD) && strings.TrimSpace(thread.CWD) != "" {
				resumeCWD = strings.TrimSpace(thread.CWD)
			}
		}
		// Rust #43253: resume through the app server so the server owns the
		// writer and reports the thread's saved settings. When another app owns
		// the conversation the resume fails with the active-writer conflict and
		// the TUI falls back to a read-only history snapshot.
		resumeParams, err := remoteTUIResumeParams(root, threadID, resumeCWD)
		if err != nil {
			return codextea.SessionResumeResponse{}, err
		}
		resumeParams.ExcludeTurns = paginatedHistory
		resumed, cloudWindow, resumeErr := remoteTUIResumeThreadForNavigationWindow(ctx, client, resumeParams, "")
		if resumeErr == nil && resumed != nil && resumed.Thread != nil {
			olderCursor := cloudWindow.NextItemCursor
			cloudPreload := client.threadParamsMode == ThreadParamsModeCloud
			if paginatedHistory && !cloudPreload {
				olderCursor, err = remoteTUIHydrateInitialPaginatedHistory(ctx, client, resumed.Thread, historyRegistry)
				if err != nil {
					return codextea.SessionResumeResponse{}, err
				}
			}
			if cloudPreload {
				registerCloudInitialHistoryWindow(resumed.Thread, cloudWindow, historyRegistry)
			}
			response := remoteTUIResumeResponseFromThread(resumed.Thread)
			response.ThreadSettings = remoteTUISettingsFromResume(resumed)
			response.HasOlderHistory = olderCursor != ""
			response.OlderHistoryCursor = olderCursor
			response.PreloadedCloud = cloudPreload
			return response, nil
		}
		providerErr := remoteTUIModelProviderError(resumeErr)
		if !remoteTUIResumeConflict(resumeErr) && providerErr == nil {
			return codextea.SessionResumeResponse{}, resumeErr
		}
		thread, notice, olderHistory, olderCursor, err := remoteTUIReadThreadForViewing(ctx, client, threadID, metadataThread)
		if err != nil {
			return codextea.SessionResumeResponse{}, err
		}
		response := remoteTUIResumeResponseFromThread(thread)
		response.ReadOnly = true
		response.HistoryNotice = notice
		response.HasOlderHistory = olderHistory
		response.OlderHistoryCursor = olderCursor
		response.ProviderError = providerErr
		return response, nil
	}
}

// interactiveRemoteUserShellCommand sends thread/shellCommand for a remote TUI
// conversation. Cloud conversations reject `!` commands before the request,
// mirroring Rust's thread_routing.rs RunUserShellCommand arm.
func interactiveRemoteUserShellCommand(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, mode ThreadParamsMode) codextea.UserShellCommandFunc {
	return func(threadID string, command string) bubbletea.Cmd {
		return func() bubbletea.Msg {
			if mode == ThreadParamsModeCloud {
				return codextea.UserShellCommandResultMsg{ThreadID: threadID, Command: command, Err: errors.New(cloudUserShellCommandUnavailableMessage)}
			}
			client, err := openRemoteSessionClient(ctx, endpoint)
			if err != nil {
				return codextea.UserShellCommandResultMsg{ThreadID: threadID, Command: command, Err: err}
			}
			defer client.close()
			var response appserver.ShellCommandResponse
			err = remoteSessionRequest(ctx, client, appserver.MethodThreadShellCommand, appserver.ShellCommandParams{
				ThreadID: strings.TrimSpace(threadID),
				Command:  strings.TrimSpace(command),
			}, &response)
			return codextea.UserShellCommandResultMsg{ThreadID: threadID, Command: command, Err: err}
		}
	}
}

// remoteTUIResumeParams builds the thread/resume request used when the TUI
// attaches to a thread. Rust resolves the resume directory before the request:
// Embedded thread params carry the chosen config cwd, while Remote params carry
// only the explicit --cd override and otherwise leave the server-owned saved
// directory untouched (tui/src/app_server_session.rs:thread_cwd_from_config).
func remoteTUIResumeParams(root *cli.RootOptions, threadID string, resumeCWD string) (appserver.ThreadResumeParams, error) {
	params := appserver.ThreadResumeParams{ThreadID: strings.TrimSpace(threadID)}
	if interactiveRemoteSelectsCloud(root) {
		// Cloud conversations resume by ID with saved settings; their history
		// is loaded separately through the prepared attachment (Rust #61490).
		params.ExcludeTurns = true
		return params, nil
	}
	if interactiveRemoteEndpointIsExplicitRemote(root) {
		// Rust #43330: a remote task resumes with the permissions saved on its
		// server, so an explicit launch override is refused rather than sent.
		if hasExplicitRemotePermissionOverride(root) {
			return params, errors.New(remoteResumePermissionOverrideMessage)
		}
		if cwd := strings.TrimSpace(root.Shared.CWD); cwd != "" {
			params.CWD = &cwd
		} else if strings.TrimSpace(resumeCWD) != "" {
			return params, errors.New("`tui.resume_cwd = \"current\"` requires `--cd` when using a remote workspace")
		}
		return params, nil
	}
	if cwd := strings.TrimSpace(resumeCWD); cwd != "" {
		params.CWD = &cwd
	}
	return params, nil
}

func remoteTUISameCWD(a string, b string) bool {
	a = filepath.Clean(strings.TrimSpace(a))
	b = filepath.Clean(strings.TrimSpace(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// remoteTUIForkParentTitle caches the parent name of a forked thread. Rust
// #61183 keeps the title beside forked_from_id and clears it when the parent
// changes; an unreadable parent leaves the id-only fork line.
func remoteTUIForkParentTitle(ctx context.Context, client *remoteAppServerTUIClient, summary *codextui.SessionSummary) {
	if summary == nil || strings.TrimSpace(summary.ForkedFromID) == "" {
		return
	}
	parent, err := remoteTUIReadThread(ctx, client, strings.TrimSpace(summary.ForkedFromID), false)
	if err != nil || parent == nil || parent.Name == nil {
		return
	}
	summary.ForkParentTitle = strings.TrimSpace(*parent.Name)
}

// remoteTUIResumeResponseFromThread builds the TUI resume response from a
// thread snapshot shared by the resume and read-only fallback paths.
func remoteTUIResumeResponseFromThread(thread *appserver.Thread) codextea.SessionResumeResponse {
	return codextea.SessionResumeResponse{
		Summary:                remoteTUISessionSummaryFromThread(thread, false),
		Messages:               remoteTUIThreadMessagesFromThread(thread, reasoningProjectionChatWidget, false),
		Status:                 remoteTUIStatusFromThread(thread),
		Turns:                  remoteTUIResumeTurns(thread),
		TokenUsage:             remoteThreadTokenUsageFromThread(thread),
		WorkingStatusHeader:    remoteTUIThreadActiveReasoningHeading(thread),
		WorkingTurnStartedAtMS: remoteTUIThreadInProgressTurnStartedAtMS(thread),
		WorkingReasoningTurnID: remoteTUIThreadActiveReasoningTurnID(thread),
		WorkingReasoningItemID: remoteTUIThreadActiveReasoningItemID(thread),
		CompletedTurns:         remoteTUICompletedTurnCount(thread),
	}
}

// remoteTUIResumeTurns carries each restored turn's status so the TUI can
// reconcile queued input after a disconnect (Rust #68767).
func remoteTUIResumeTurns(thread *appserver.Thread) []codextea.SessionResumeTurn {
	if thread == nil || len(thread.Turns) == 0 {
		return nil
	}
	out := make([]codextea.SessionResumeTurn, 0, len(thread.Turns))
	for _, turn := range thread.Turns {
		id := strings.TrimSpace(turn.ID)
		if id == "" {
			continue
		}
		out = append(out, codextea.SessionResumeTurn{ID: id, Status: string(turn.Status)})
	}
	return out
}

// remoteTUIThreadInProgressTurnStartedAtMS returns the wall clock (Unix
// milliseconds) at which the thread's in-progress turn started. The turn snapshot
// carries that start in Unix seconds, so this converts exactly once: input
// seconds, output milliseconds. Rust #54047
// seeds the replay timer from that timestamp
// (tui/src/chatwidget/replay.rs:146-149 -> ChatWidget::on_replayed_task_started),
// so a resumed thread shows the time its in-progress turn has already spent
// instead of restarting the Working row at zero. It returns nil when no turn is
// in progress or the snapshot carries no timestamp, which keeps the TUI's
// local-clock fallback. A later in-progress turn wins, matching Rust's forward
// scan over the replayed turns.
func remoteTUIThreadInProgressTurnStartedAtMS(thread *appserver.Thread) *int64 {
	if thread == nil {
		return nil
	}
	var found *int64
	for index := range thread.Turns {
		turn := thread.Turns[index]
		if turn.Status != appserver.TurnStatusInProgress || turn.StartedAt == nil {
			continue
		}
		// Input is Unix seconds (appserver/runtime_router.go:13660,
		// appserver/protocol.go:863); the response field and tui/tea's consumer are Unix
		// milliseconds (tui/tea/model.go:200-203, :4644). Rust never converts - it keeps
		// seconds and only formats elapsed time (chatwidget/turn_runtime.rs:119-126,
		// chatwidget/protocol.rs:105-109) - so the bridge does: input seconds, output ms.
		startedAtMS := *turn.StartedAt * int64(time.Second/time.Millisecond)
		found = &startedAtMS
	}
	return found
}

// remoteTUICompletedTurnCount counts a thread's completed turns for the
// automatic-recap accounting (Rust RecapProgress::from_turns).
func remoteTUICompletedTurnCount(thread *appserver.Thread) int {
	if thread == nil {
		return 0
	}
	count := 0
	for _, turn := range thread.Turns {
		if strings.EqualFold(strings.TrimSpace(string(turn.Status)), string(appserver.TurnStatusCompleted)) {
			count++
		}
	}
	return count
}

// remoteTUIResumeConflict reports whether a resume failed because another owner
// holds the thread's writer (Rust #43253 external writer detection).
// remoteTUIArchivedSessionError reports the server's archived-session guidance
// for this thread (Rust #66360 read_only_reason Archived), so an unrelated
// failure can never open a thread read-only.
func remoteTUIArchivedSessionError(err error, threadID string) bool {
	if err == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	guidance := "session " + threadID + " is archived. Run `codex unarchive "
	return strings.Contains(err.Error(), guidance)
}

func remoteTUIResumeConflict(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "already has an active writer")
}

// remoteTUIModelProviderError decodes the structured provider admission error
// the server returns from thread/resume (Rust #58202). A nil result keeps the
// caller's ordinary error handling.
func remoteTUIModelProviderError(err error) *appserver.ModelProviderError {
	var rpc *remoteRPCError
	if !errors.As(err, &rpc) || rpc == nil || rpc.Data == nil {
		return nil
	}
	kind := appserver.ModelProviderErrorKind(strings.TrimSpace(remoteDataString(rpc.Data["type"])))
	provider := strings.TrimSpace(remoteDataString(rpc.Data["modelProvider"]))
	switch kind {
	case appserver.ModelProviderMismatch:
		return &appserver.ModelProviderError{
			Kind:                 kind,
			ModelProvider:        provider,
			CurrentModelProvider: strings.TrimSpace(remoteDataString(rpc.Data["currentModelProvider"])),
		}
	case appserver.ModelProviderNotConfigured:
		return &appserver.ModelProviderError{Kind: kind, ModelProvider: provider}
	case appserver.ModelProviderPolicyConflict:
		return &appserver.ModelProviderError{
			Kind:                  kind,
			ModelProvider:         provider,
			RequiredModelProvider: strings.TrimSpace(remoteDataString(rpc.Data["requiredModelProvider"])),
		}
	default:
		return nil
	}
}

// remoteDataString renders one decoded JSON-RPC error-data value as a string.
func remoteDataString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return ""
	default:
		return fmt.Sprint(typed)
	}
}

// remoteTUISettingsFromResume converts a resume response's thread settings into
// the settings shape the TUI applies (Rust #43330/#43340).
func remoteTUISettingsFromResume(resumed *appserver.ThreadResumeResponse) *appserver.Settings {
	if resumed == nil {
		return nil
	}
	settings := appserver.Settings{
		CWD:                   strings.TrimSpace(resumed.CWD),
		Model:                 strings.TrimSpace(resumed.Model),
		ModelProvider:         strings.TrimSpace(resumed.ModelProvider),
		ApprovalPolicy:        remoteSettingsString(resumed.ApprovalPolicy),
		SandboxPolicy:         remoteSettingsString(resumed.Sandbox),
		Effort:                resumed.ReasoningEffort,
		ServiceTier:           resumed.ServiceTier,
		DisabledPluginIDs:     append([]string(nil), resumed.DisabledPluginIDs...),
		InstructionSources:    append([]string(nil), resumed.InstructionSources...),
		InstructionSourcesSet: true,
		RuntimeWorkspaceRoots: append([]string(nil), resumed.RuntimeWorkspaceRoots...),
	}
	if resumed.ApprovalsReviewer != nil {
		settings.ApprovalsReviewer = strings.TrimSpace(*resumed.ApprovalsReviewer)
	}
	if resumed.ActivePermissionProfile != nil {
		if id := strings.TrimSpace(resumed.ActivePermissionProfile.ID); id != "" {
			settings.ActivePermissionProfile = &id
		}
	}
	// Rust #45519: the resume response carries the restored collaboration mode so
	// a reconnecting client keeps the saved Plan mode for the first prompt. An
	// older server omits it and the local selection stands.
	settings.CollaborationMode = remoteTUICollaborationModeSettings(resumed.CollaborationMode)
	return &settings
}

// remoteTUICollaborationModeSettings renders a resume response's collaboration
// mode in the app server settings shape (Rust #45519 keeps the restored mode on
// the thread session).
func remoteTUICollaborationModeSettings(mode *appserver.CollaborationMode) map[string]any {
	if mode == nil {
		return nil
	}
	settings := map[string]any{
		"model":                  strings.TrimSpace(mode.Settings.Model),
		"reasoning_effort":       nil,
		"developer_instructions": nil,
	}
	if mode.Settings.ReasoningEffort != nil {
		settings["reasoning_effort"] = string(*mode.Settings.ReasoningEffort)
	}
	if mode.Settings.DeveloperInstructions != nil {
		settings["developer_instructions"] = *mode.Settings.DeveloperInstructions
	}
	return map[string]any{"mode": string(mode.Mode), "settings": settings}
}

// remoteTUISettingsFromStartedThread maps a freshly started thread's settings
// into the dashboard's switch response (Rust #45255 attaches the destination
// settings for a session started from the command center).
func remoteTUISettingsFromStartedThread(started *appserver.ThreadStartResponse) *appserver.Settings {
	if started == nil {
		return nil
	}
	settings := appserver.Settings{
		CWD:                   strings.TrimSpace(started.CWD),
		Model:                 strings.TrimSpace(started.Model),
		ModelProvider:         strings.TrimSpace(started.ModelProvider),
		ApprovalPolicy:        remoteSettingsString(started.ApprovalPolicy),
		SandboxPolicy:         remoteSettingsString(started.Sandbox),
		Effort:                started.ReasoningEffort,
		ServiceTier:           started.ServiceTier,
		DisabledPluginIDs:     append([]string(nil), started.DisabledPluginIDs...),
		InstructionSources:    append([]string(nil), started.InstructionSources...),
		InstructionSourcesSet: true,
		RuntimeWorkspaceRoots: append([]string(nil), started.RuntimeWorkspaceRoots...),
	}
	if started.ApprovalsReviewer != nil {
		settings.ApprovalsReviewer = strings.TrimSpace(*started.ApprovalsReviewer)
	}
	if started.ActivePermissionProfile != nil {
		if id := strings.TrimSpace(started.ActivePermissionProfile.ID); id != "" {
			settings.ActivePermissionProfile = &id
		}
	}
	return &settings
}

// remoteTUIAgentSwitchResponseForStartedSession builds the dashboard's switch
// response from a thread started without a turn. An untouched thread has no
// rollout, so thread/resume would fail; the start response carries everything
// the attach needs (Rust #45255 blank_sessions).
func remoteTUIAgentSwitchResponseForStartedSession(started *appserver.ThreadStartResponse) codextea.AgentThreadSwitchResponse {
	var thread *appserver.Thread
	if started != nil {
		thread = started.Thread
	}
	response := remoteTUIAgentSwitchResponseFromThread(thread)
	response.ThreadSettings = remoteTUISettingsFromStartedThread(started)
	return response
}

// remoteSettingsString normalizes a settings value that may arrive as a plain
// string or a structured object.
func remoteSettingsString(value any) string {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return ""
}

func remoteTUIThreadListParams(root *cli.RootOptions, archived bool) appserver.ThreadListParams {
	limit := codextui.SessionPickerPageSize
	params := appserver.ThreadListParams{
		Limit:         &limit,
		SortKey:       appserver.SortRecencyAt,
		SortDirection: appserver.SortDesc,
		Archived:      &archived,
		SourceKinds: []appserver.ThreadSourceKind{
			appserver.ThreadSourceKindCli,
			appserver.ThreadSourceKindVsCode,
		},
	}
	if cwd := interactiveSessionPickerCWD(root); cwd != "" {
		// Rust #54175: repository-aware discovery follows the local filesystem,
		// so a remote session filters on the requested directory alone.
		params.CWD = &appserver.ThreadListCwdFilter{
			Values: codextui.SessionPickerWorktreeCWDs(cwd, false),
		}
	}
	return params
}

// remoteThreadListWithCwdFallback lists threads, retrying once with the
// originally requested directory when an older daemon rejects the array-valued
// cwd filter (Rust #43279 app_server_session/thread_list.rs). Discovery orders
// the requested directory first, so the first value is the fallback.
func remoteThreadListWithCwdFallback(ctx context.Context, client *remoteAppServerTUIClient, params appserver.ThreadListParams) (*appserver.ThreadListResponse, error) {
	for {
		var response appserver.ThreadListResponse
		err := remoteSessionRequest(ctx, client, appserver.MethodThreadList, params, &response)
		if err == nil {
			return &response, nil
		}
		var rpc *remoteRPCError
		if !errors.As(err, &rpc) {
			return nil, err
		}
		if rpc.Code != appserver.JSONRPCInvalidRequestErrorCode &&
			rpc.Code != appserver.JSONRPCInvalidParamsErrorCode {
			return nil, err
		}
		if !strings.Contains(rpc.Message, "invalid type: sequence") ||
			!strings.Contains(rpc.Message, "expected a string") {
			return nil, err
		}
		// Only a multi-directory filter is retried; Rust matches
		// ThreadListCwdFilter::Many here, and discovery orders the requested
		// directory first.
		if params.CWD == nil || len(params.CWD.Values) < 2 {
			return nil, err
		}
		params.CWD = &appserver.ThreadListCwdFilter{Values: params.CWD.Values[:1]}
	}
}

func remoteTUISessionSummaryFromThread(thread *appserver.Thread, archived bool) *codextui.SessionSummary {
	if thread == nil || strings.TrimSpace(thread.ID) == "" {
		return nil
	}
	record := sessionRecordFromAppServerThread(thread, archived)
	path := ""
	if thread.Path != nil {
		path = strings.TrimSpace(*thread.Path)
	}
	branch := ""
	if thread.GitInfo != nil && thread.GitInfo.Branch != nil {
		branch = strings.TrimSpace(*thread.GitInfo.Branch)
	}
	return &codextui.SessionSummary{
		ThreadID: string(record.ID),
		Path:     path,
		Title:    record.Title,
		Preview:  record.Preview,
		CWD:      record.Metadata.CWD,
		Branch:   branch,
		Provider: record.Metadata.ModelProvider,
		// Rust #61183: the selected thread's own fork parent.
		ForkedFromID: strings.TrimSpace(string(record.ForkedFromID)),
		CreatedAt:    record.CreatedAt,
		UpdatedAt:    sessionRecordRecency(record),
		Archived:     record.Archived,
	}
}

func interactiveRemoteAgentThreadEntries(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, currentThreadID string) ([]codextui.AgentThreadEntry, error) {
	currentThreadID = strings.TrimSpace(currentThreadID)
	if currentThreadID == "" {
		return nil, nil
	}
	client, err := openRemoteSessionClient(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer client.close()

	primaryThreadID, seedThreads, err := remoteTUIResolveAgentPrimaryThread(ctx, client, currentThreadID)
	if err != nil {
		return nil, err
	}
	threadsByID := map[string]*appserver.Thread{}
	for i := range seedThreads {
		thread := seedThreads[i]
		if thread != nil && strings.TrimSpace(thread.ID) != "" {
			threadsByID[strings.TrimSpace(thread.ID)] = thread
		}
	}
	loadedIDs, err := remoteTUILoadedThreadIDs(ctx, client)
	if err == nil {
		for _, threadID := range loadedIDs {
			threadID = strings.TrimSpace(threadID)
			if threadID == "" || threadsByID[threadID] != nil {
				continue
			}
			thread, readErr := remoteTUIReadThread(ctx, client, threadID, false)
			if readErr != nil || thread == nil {
				continue
			}
			threadsByID[threadID] = thread
		}
	}
	activeDescendants, archivedDescendants, err := remoteTUIAgentDescendantThreads(ctx, client, primaryThreadID)
	if err != nil {
		return nil, err
	}
	for _, thread := range append(append([]*appserver.Thread(nil), activeDescendants...), archivedDescendants...) {
		if thread == nil {
			continue
		}
		threadID := strings.TrimSpace(thread.ID)
		if threadID != "" && threadsByID[threadID] == nil {
			threadsByID[threadID] = thread
		}
	}

	entries := []codextui.AgentThreadEntry{}
	if primary := threadsByID[primaryThreadID]; primary != nil {
		entries = appendAgentEntryUnique(entries, remoteTUIAgentEntryFromThread(primary, primaryThreadID))
	}
	if current := threadsByID[currentThreadID]; current != nil {
		entries = appendAgentEntryUnique(entries, remoteTUIAgentEntryFromThread(current, primaryThreadID))
	}
	for _, threadID := range loadedIDs {
		threadID = strings.TrimSpace(threadID)
		thread := threadsByID[threadID]
		if thread == nil || threadID == primaryThreadID || threadID == currentThreadID {
			continue
		}
		if !remoteTUIAgentThreadDescendsFrom(thread, primaryThreadID, threadsByID) {
			continue
		}
		entries = appendAgentEntryUnique(entries, remoteTUIAgentEntryFromThread(thread, primaryThreadID))
	}
	for _, thread := range activeDescendants {
		if thread == nil {
			continue
		}
		entries = appendAgentEntryUnique(entries, remoteTUIAgentEntryFromThread(thread, primaryThreadID))
	}
	archived := map[string]bool{}
	for _, thread := range archivedDescendants {
		if thread == nil {
			continue
		}
		threadID := strings.TrimSpace(thread.ID)
		if threadID != "" {
			archived[threadID] = true
		}
		entry := remoteTUIAgentEntryFromThread(thread, primaryThreadID)
		entry.Archived = true
		entries = appendAgentEntryUnique(entries, entry)
	}
	for index := range entries {
		if archived[entries[index].ThreadID] {
			entries[index].Archived = true
		}
	}
	return entries, nil
}

const (
	remoteAgentDescendantPageSize = 100
	remoteAgentDescendantMaxPages = 20
)

// remoteTUIAgentDescendantThreads mirrors Rust #50345's picker refresh: list
// active and archived descendants of the root using ancestorThreadId, bounded by
// cursor/pagination guards. Archived rows stay in the cache so unarchive can
// reveal them without another discovery round.
func remoteTUIAgentDescendantThreads(ctx context.Context, client *remoteAppServerTUIClient, primaryThreadID string) ([]*appserver.Thread, []*appserver.Thread, error) {
	primaryThreadID = strings.TrimSpace(primaryThreadID)
	if primaryThreadID == "" {
		return nil, nil, nil
	}
	var active []*appserver.Thread
	var archived []*appserver.Thread
	limit := remoteAgentDescendantPageSize
	for _, wantArchived := range []bool{false, true} {
		var cursor *string
		seenCursors := map[string]bool{}
		for page := 0; page < remoteAgentDescendantMaxPages; page++ {
			params := appserver.ThreadListParams{
				Cursor:           cursor,
				Limit:            &limit,
				Archived:         &wantArchived,
				AncestorThreadID: &primaryThreadID,
				UseStateDBOnly:   true,
				SortDirection:    appserver.SortDesc,
			}
			var response appserver.ThreadListResponse
			if err := remoteSessionRequest(ctx, client, appserver.MethodThreadList, params, &response); err != nil {
				if !wantArchived && page == 0 {
					return nil, nil, err
				}
				break
			}
			for index := range response.Data {
				thread := &response.Data[index]
				if wantArchived {
					archived = append(archived, thread)
				} else {
					active = append(active, thread)
				}
			}
			if response.NextCursor == nil {
				break
			}
			next := strings.TrimSpace(*response.NextCursor)
			if next == "" || seenCursors[next] {
				break
			}
			seenCursors[next] = true
			cursor = response.NextCursor
		}
	}
	sort.SliceStable(active, func(i, j int) bool {
		if active[i].CreatedAt == active[j].CreatedAt {
			return active[i].ID < active[j].ID
		}
		return active[i].CreatedAt < active[j].CreatedAt
	})
	sort.SliceStable(archived, func(i, j int) bool {
		if archived[i].CreatedAt == archived[j].CreatedAt {
			return archived[i].ID < archived[j].ID
		}
		return archived[i].CreatedAt < archived[j].CreatedAt
	})
	return active, archived, nil
}

func interactiveRemoteSwitchAgentThread(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, threadID string) (codextea.AgentThreadSwitchResponse, error) {
	return interactiveRemoteSwitchAgentThreadWithHistory(ctx, endpoint, root, threadID, nil)
}

func interactiveRemoteSwitchAgentThreadWithHistory(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, threadID string, historyRegistry *interactiveHistoryRegistry) (codextea.AgentThreadSwitchResponse, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return codextea.AgentThreadSwitchResponse{}, errors.New("agent switch requires a thread id")
	}
	client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
	if err != nil {
		return codextea.AgentThreadSwitchResponse{}, err
	}
	defer client.close()
	// Rust #44969: attach through thread/resume so the server owns the writer and
	// reports the thread's settings. When another app server already owns the
	// task the resume fails with the active-writer conflict, so fall back to a
	// frozen read-only history snapshot instead of refusing to open it.
	resumeCWD := ""
	var metadataThread *appserver.Thread
	if thread, readErr := remoteTUIReadThread(ctx, client, threadID, false); readErr == nil && thread != nil {
		metadataThread = thread
		if thread.Ephemeral {
			return codextea.AgentThreadSwitchResponse{}, fmt.Errorf("Agent thread %s is not yet available for replay or live attach.", threadID)
		}
		resumeCWD = strings.TrimSpace(thread.CWD)
	}
	resumeParams, err := remoteTUIResumeParams(root, threadID, resumeCWD)
	if err != nil {
		return codextea.AgentThreadSwitchResponse{}, err
	}
	resumed, cloudWindow, resumeErr := remoteTUIResumeThreadForNavigationWindow(ctx, client, resumeParams, "")
	if resumeErr == nil && resumed != nil && resumed.Thread != nil {
		cloudPreload := client.threadParamsMode == ThreadParamsModeCloud
		if cloudPreload {
			registerCloudInitialHistoryWindow(resumed.Thread, cloudWindow, historyRegistry)
		}
		response := remoteTUIAgentSwitchResponseFromThread(resumed.Thread)
		response.ThreadSettings = remoteTUISettingsFromResume(resumed)
		response.HasOlderHistory = cloudWindow.NextItemCursor != ""
		response.OlderHistoryCursor = cloudWindow.NextItemCursor
		response.PreloadedCloud = cloudPreload
		return response, nil
	}
	providerErr := remoteTUIModelProviderError(resumeErr)
	// Rust #66360: a navigation the server rejects because the thread is archived
	// opens its frozen history instead, so the user can read it and decide
	// whether to restore it.
	archivedReadOnly := remoteTUIArchivedSessionError(resumeErr, threadID)
	if !remoteTUIResumeConflict(resumeErr) && providerErr == nil && !archivedReadOnly {
		return codextea.AgentThreadSwitchResponse{}, resumeErr
	}
	thread, notice, olderHistory, olderCursor, err := remoteTUIReadThreadForViewing(ctx, client, threadID, metadataThread)
	if err != nil {
		// Rust agents_overview.rs #45980 reports a concise retry message and
		// keeps the current conversation when both history loads fail.
		return codextea.AgentThreadSwitchResponse{}, errors.New(remoteTUIConversationUnavailableMessage)
	}
	response := remoteTUIAgentSwitchResponseFromThread(thread)
	response.ReadOnly = true
	// Rust read_only_reason: the archived restriction is its own read-only view,
	// where R restores the thread and resumes it.
	response.Entry.Archived = archivedReadOnly
	response.HistoryNotice = notice
	response.HasOlderHistory = olderHistory
	response.OlderHistoryCursor = olderCursor
	response.ProviderError = providerErr
	if thread != nil && thread.Path != nil {
		response.RolloutPath = strings.TrimSpace(*thread.Path)
	}
	return response, nil
}

// remoteTUIAgentSwitchResponseFromThread builds the agent-switch response from
// a thread snapshot shared by the resume and read-only fallback paths.
func remoteTUIAgentSwitchResponseFromThread(thread *appserver.Thread) codextea.AgentThreadSwitchResponse {
	threadID := ""
	if thread != nil {
		threadID = strings.TrimSpace(thread.ID)
	}
	primaryThreadID := threadID
	if thread != nil && thread.ParentThreadID != nil && strings.TrimSpace(*thread.ParentThreadID) != "" {
		primaryThreadID = strings.TrimSpace(*thread.ParentThreadID)
	}
	return codextea.AgentThreadSwitchResponse{
		Entry:                  remoteTUIAgentEntryFromThread(thread, primaryThreadID),
		Messages:               remoteTUIThreadMessagesFromThread(thread, reasoningProjectionChatWidget, false),
		Status:                 remoteTUIStatusFromThread(thread),
		Model:                  remoteTUIThreadModel(thread),
		Provider:               remoteTUIThreadProvider(thread),
		WorkingStatusHeader:    remoteTUIThreadActiveReasoningHeading(thread),
		WorkingReasoningTurnID: remoteTUIThreadActiveReasoningTurnID(thread),
		WorkingReasoningItemID: remoteTUIThreadActiveReasoningItemID(thread),
	}
}

func remoteTUIResolveAgentPrimaryThread(ctx context.Context, client *remoteAppServerTUIClient, currentThreadID string) (string, []*appserver.Thread, error) {
	current, err := remoteTUIReadThread(ctx, client, currentThreadID, false)
	if err != nil {
		return "", nil, err
	}
	threads := []*appserver.Thread{current}
	primaryThreadID := strings.TrimSpace(currentThreadID)
	seen := map[string]bool{primaryThreadID: true}
	for current != nil && current.ParentThreadID != nil {
		parentID := strings.TrimSpace(*current.ParentThreadID)
		if parentID == "" || seen[parentID] {
			break
		}
		seen[parentID] = true
		parent, readErr := remoteTUIReadThread(ctx, client, parentID, false)
		if readErr != nil || parent == nil {
			primaryThreadID = parentID
			break
		}
		threads = append(threads, parent)
		primaryThreadID = parentID
		current = parent
	}
	return primaryThreadID, threads, nil
}

func remoteTUILoadedThreadIDs(ctx context.Context, client *remoteAppServerTUIClient) ([]string, error) {
	ids := []string{}
	var cursor *string
	for {
		params := appserver.ThreadLoadedListParams{Cursor: cursor}
		var response appserver.ThreadLoadedListResponse
		if err := remoteSessionRequest(ctx, client, appserver.MethodThreadLoadedList, params, &response); err != nil {
			return ids, err
		}
		ids = append(ids, response.Data...)
		if response.NextCursor == nil || strings.TrimSpace(*response.NextCursor) == "" {
			return ids, nil
		}
		cursor = response.NextCursor
	}
}

// discoverCloudThread reads saved metadata directly from the Cloud transport
// without replacing the active conversation (Rust #68029 discover_thread).
func (c *remoteAppServerTUIClient) discoverCloudThread(ctx context.Context, threadID string) (appserver.Thread, bool, error) {
	if c == nil || c.transport == nil {
		return appserver.Thread{}, false, errors.New("cloud app-server transport is unavailable")
	}
	discoverer, ok := c.transport.(cloudThreadDiscoverer)
	if !ok {
		return appserver.Thread{}, false, errors.New("cloud thread discovery is unavailable")
	}
	return discoverer.DiscoverThread(ctx, strings.TrimSpace(threadID))
}

func remoteTUIReadThread(ctx context.Context, client *remoteAppServerTUIClient, threadID string, includeTurns bool) (*appserver.Thread, error) {
	response, err := remoteThreadReadResponse(ctx, client, threadID, includeTurns)
	if err != nil {
		return nil, err
	}
	if response.Thread == nil || strings.TrimSpace(response.Thread.ID) == "" {
		return nil, fmt.Errorf("thread/read returned no thread for %s", strings.TrimSpace(threadID))
	}
	return response.Thread, nil
}

func remoteThreadReadResponse(ctx context.Context, client *remoteAppServerTUIClient, threadID string, includeTurns bool) (*appserver.ThreadReadResponse, error) {
	var response appserver.ThreadReadResponse
	params := appserver.ThreadReadParams{ThreadID: strings.TrimSpace(threadID), IncludeTurns: includeTurns}
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadRead, params, &response); err != nil {
		return nil, err
	}
	if err := remoteTUIValidateThreadResponse(response.Thread, params.ThreadID); err != nil {
		return nil, err
	}
	return &response, nil
}

// remoteTUIValidateThreadResponse requires a read or resume payload to name the
// thread the TUI asked for (Rust #65190).
//
// Two backends can hand out the same thread ID, so a response carrying another
// thread's identity would otherwise hydrate foreign history, or apply this
// conversation's settings - including the --approve-for-me permission write -
// to the wrong one. Rust checks the payload inside AppServerSession before
// history hydration and before resume permission settings are confirmed. An
// empty payload keeps the caller's own not-found handling, and thread/start is
// deliberately exempt: a fresh conversation takes whatever ID the server
// assigns, and only read and resume promise a specific thread.
func remoteTUIValidateThreadResponse(thread *appserver.Thread, requested string) error {
	if thread == nil {
		return nil
	}
	returned := strings.TrimSpace(thread.ID)
	requested = strings.TrimSpace(requested)
	if returned == "" || requested == "" || returned == requested {
		return nil
	}
	return fmt.Errorf("server returned a different thread than requested: %s (requested %s)", returned, requested)
}

// remoteTUIReadOnlyHistoryTurnLimit bounds the summary recovery page.
const remoteTUIReadOnlyHistoryTurnLimit = 100

const (
	remoteTUISummaryHistoryNotice = "Showing up to 100 recent prompts and final replies. Intermediate messages and tool activity are unavailable."

	remoteTUIConversationUnavailableMessage = "Couldn't load this conversation. Please try again."
)

func remoteTUIHistoryTurnsPage(ctx context.Context, client *remoteAppServerTUIClient, threadID string, cursor *string, limit int) (*appserver.TurnsPage, error) {
	var page appserver.TurnsPage
	err := remoteSessionRequest(ctx, client, appserver.MethodThreadTurnsList, appserver.ThreadTurnsListParams{
		ThreadID:      strings.TrimSpace(threadID),
		Cursor:        cursor,
		Limit:         &limit,
		SortDirection: appserver.SortDesc,
		ItemsView:     appserver.TurnItemsNotLoaded,
	}, &page)
	return &page, err
}

func remoteTUIHistoryItemsPage(ctx context.Context, client *remoteAppServerTUIClient, threadID string, cursor string) (*appserver.ThreadItemsListResponse, error) {
	var position *appserver.ThreadItemsListCursor
	if cursor = strings.TrimSpace(cursor); cursor != "" {
		position = &appserver.ThreadItemsListCursor{Opaque: cursor}
	}
	limit := interactiveHistoryItemPageLimit
	var page appserver.ThreadItemsListResponse
	err := remoteSessionRequest(ctx, client, appserver.MethodThreadItemsList, appserver.ThreadItemsListParams{
		ThreadID:      strings.TrimSpace(threadID),
		Cursor:        position,
		Limit:         &limit,
		SortDirection: appserver.SortDesc,
	}, &page)
	return &page, err
}

// remoteTUIHydrateInitialPaginatedHistory mirrors Rust's bounded resume
// hydration: five turn shells plus at most one hundred recent items.
func remoteTUIHydrateInitialPaginatedHistory(ctx context.Context, client *remoteAppServerTUIClient, thread *appserver.Thread, registry *interactiveHistoryRegistry) (string, error) {
	if client == nil || thread == nil || strings.TrimSpace(thread.ID) == "" {
		return "", errors.New("paginated resume history is unavailable")
	}
	threadID := strings.TrimSpace(thread.ID)
	turns, err := remoteTUIHistoryTurnsPage(ctx, client, threadID, nil, interactiveInitialHistoryTurnLimit)
	if err != nil {
		return "", err
	}
	thread.Turns = nil
	prependInteractiveTurns(&thread.Turns, turns.Data)
	state := &interactiveHistoryState{thread: thread, nextTurnCursor: turns.NextCursor}
	items, err := remoteTUIHistoryItemsPage(ctx, client, threadID, "")
	if err != nil {
		return "", err
	}
	loadTurns := func(threadID string, cursor *string, limit int) (*appserver.TurnsPage, error) {
		return remoteTUIHistoryTurnsPage(ctx, client, threadID, cursor, limit)
	}
	if _, err := mergeInteractiveHistoryItems(state, threadID, items, loadTurns); err != nil {
		return "", err
	}
	if registry != nil {
		registry.mu.Lock()
		registry.threads[threadID] = state
		registry.mu.Unlock()
	}
	if items.NextCursor == nil {
		return "", nil
	}
	return strings.TrimSpace(*items.NextCursor), nil
}

// interactiveRemoteOlderHistoryLoader pages the summary turns before cursor
// for a daemon-owned thread (Rust app/history_pagination.rs). The read-only
// snapshot keeps turn summaries, so older pages reuse the same projection and
// the "Showing up to N recent prompts" notice stays accurate.
func interactiveRemoteOlderHistoryLoader(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) codextea.OlderHistoryLoadFunc {
	return interactiveRemoteOlderHistoryLoaderWithRegistry(ctx, endpoint, nil)
}

func interactiveRemoteOlderHistoryLoaderWithRegistry(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, registry *interactiveHistoryRegistry) codextea.OlderHistoryLoadFunc {
	return interactiveRemoteOlderHistoryLoaderWithRegistryAndRoot(ctx, endpoint, nil, registry)
}

func interactiveRemoteOlderHistoryLoaderWithRegistryAndRoot(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, registry *interactiveHistoryRegistry) codextea.OlderHistoryLoadFunc {
	return func(threadID string, cursor string) (codextea.OlderHistoryPage, error) {
		threadID = strings.TrimSpace(threadID)
		cursor = strings.TrimSpace(cursor)
		if threadID == "" || cursor == "" {
			return codextea.OlderHistoryPage{}, nil
		}
		if registry != nil {
			registry.mu.Lock()
			state := registry.threads[threadID]
			registry.mu.Unlock()
			if state != nil && state.cloud {
				return remoteTUIFetchOlderHistoryPage(ctx, endpoint, root, registry, threadID, cursor)
			}
		}
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
		if err != nil {
			return codextea.OlderHistoryPage{}, err
		}
		defer client.close()
		if registry != nil {
			registry.mu.Lock()
			defer registry.mu.Unlock()
			if state := registry.threads[threadID]; state != nil {
				page, err := remoteTUIHistoryItemsPage(ctx, client, threadID, cursor)
				if err != nil {
					return codextea.OlderHistoryPage{}, err
				}
				loadTurns := func(threadID string, cursor *string, limit int) (*appserver.TurnsPage, error) {
					return remoteTUIHistoryTurnsPage(ctx, client, threadID, cursor, limit)
				}
				turns, err := mergeInteractiveHistoryItems(state, threadID, page, loadTurns)
				if err != nil {
					return codextea.OlderHistoryPage{}, err
				}
				next := ""
				if page.NextCursor != nil {
					next = strings.TrimSpace(*page.NextCursor)
				}
				return codextea.OlderHistoryPage{
					Messages: remoteTUIThreadMessagesFromOlderTurns(turns, reasoningProjectionChatWidget, false),
					Cursor:   next,
					HasOlder: next != "",
				}, nil
			}
		}
		limit := remoteTUIReadOnlyHistoryTurnLimit
		var page appserver.TurnsPage
		if err := remoteSessionRequest(ctx, client, appserver.MethodThreadTurnsList, appserver.ThreadTurnsListParams{
			ThreadID:      threadID,
			Cursor:        &cursor,
			Limit:         &limit,
			SortDirection: appserver.SortDesc,
			ItemsView:     appserver.TurnItemsSummary,
		}, &page); err != nil {
			return codextea.OlderHistoryPage{}, err
		}
		// The page arrives newest first; replay it in chronological order.
		turns := make([]appserver.Turn, 0, len(page.Data))
		for index := len(page.Data) - 1; index >= 0; index-- {
			turns = append(turns, page.Data[index])
		}
		next := ""
		if page.NextCursor != nil {
			next = strings.TrimSpace(*page.NextCursor)
		}
		messages := remoteTUIThreadMessagesFromOlderTurns(turns, reasoningProjectionChatWidget, false)
		return codextea.OlderHistoryPage{Messages: messages, Cursor: next, HasOlder: next != ""}, nil
	}
}

// registerCloudInitialHistoryWindow records the bounded Cloud transcript so
// later older-page reads can extend the item window and fetch missing turn
// metadata through the same attachment state.
func registerCloudInitialHistoryWindow(thread *appserver.Thread, window cloudInitialHistoryWindow, registry *interactiveHistoryRegistry) {
	if thread == nil || registry == nil {
		return
	}
	threadID := strings.TrimSpace(thread.ID)
	if threadID == "" {
		return
	}
	var nextTurnCursor *string
	if strings.TrimSpace(window.NextTurnCursor) != "" {
		cursor := window.NextTurnCursor
		nextTurnCursor = &cursor
	}
	state := &interactiveHistoryState{thread: thread, cloud: true, nextTurnCursor: nextTurnCursor}
	registry.mu.Lock()
	registry.threads[threadID] = state
	registry.mu.Unlock()
}

// remoteTUIReadThreadForViewing loads a read-only history snapshot of a
// conversation owned by another app. It prefers the full embedded history and,
// when that load fails for a paginated thread, recovers the latest 100 turn
// summaries in chronological order (Rust #45980). The returned notice tells the
// caller that intermediate items are unavailable; it is empty when the full
// history loaded. The boolean reports whether the summary page was truncated,
// which the TUI renders as partial history. metadata is the pre-resume thread
// read when one succeeded.
func remoteTUIReadThreadForViewing(ctx context.Context, client *remoteAppServerTUIClient, threadID string, metadata *appserver.Thread) (*appserver.Thread, string, bool, string, error) {
	thread, historyErr := remoteTUIReadThread(ctx, client, threadID, true)
	if historyErr == nil {
		return thread, "", false, "", nil
	}
	if metadata == nil {
		var err error
		metadata, err = remoteTUIReadThread(ctx, client, threadID, false)
		if err != nil {
			return nil, "", false, "", err
		}
	}
	if metadata.HistoryMode == "" || metadata.HistoryMode == appserver.ThreadHistoryLegacy {
		return nil, "", false, "", historyErr
	}
	limit := remoteTUIReadOnlyHistoryTurnLimit
	var page appserver.TurnsPage
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadTurnsList, appserver.ThreadTurnsListParams{
		ThreadID:      strings.TrimSpace(threadID),
		Limit:         &limit,
		SortDirection: appserver.SortDesc,
		ItemsView:     appserver.TurnItemsSummary,
	}, &page); err != nil {
		return nil, "", false, "", err
	}
	// The summary page arrives newest first; replay it in chronological order.
	turns := make([]appserver.Turn, 0, len(page.Data))
	for index := len(page.Data) - 1; index >= 0; index-- {
		turns = append(turns, page.Data[index])
	}
	metadata.Turns = turns
	cursor := ""
	if page.NextCursor != nil {
		cursor = strings.TrimSpace(*page.NextCursor)
	}
	return metadata, remoteTUISummaryHistoryNotice, cursor != "", cursor, nil
}

// remoteTUIThreadModel / remoteTUIThreadProvider read the server-reported
// thread metadata the TUI applies when switching or resuming (Rust #43360).
func remoteTUIThreadModel(thread *appserver.Thread) string {
	if thread == nil || thread.Model == nil {
		return ""
	}
	return strings.TrimSpace(*thread.Model)
}

func remoteTUIThreadProvider(thread *appserver.Thread) string {
	if thread == nil {
		return ""
	}
	return strings.TrimSpace(thread.ModelProvider)
}

func remoteTUIAgentEntryFromThread(thread *appserver.Thread, primaryThreadID string) codextui.AgentThreadEntry {
	if thread == nil {
		return codextui.AgentThreadEntry{}
	}
	return codextui.AgentThreadEntry{
		ThreadID:       strings.TrimSpace(thread.ID),
		ParentThreadID: strings.TrimSpace(stringPtrValue(thread.ParentThreadID)),
		AgentNickname:  strings.TrimSpace(stringPtrValue(thread.AgentNickname)),
		AgentRole:      strings.TrimSpace(stringPtrValue(thread.AgentRole)),
		IsPrimary:      strings.TrimSpace(thread.ID) == strings.TrimSpace(primaryThreadID),
		IsRunning:      strings.EqualFold(strings.TrimSpace(thread.Status.Type), "active"),
		IsClosed:       strings.EqualFold(strings.TrimSpace(thread.Status.Type), "notLoaded"),
	}
}

func appendAgentEntryUnique(entries []codextui.AgentThreadEntry, entry codextui.AgentThreadEntry) []codextui.AgentThreadEntry {
	threadID := strings.TrimSpace(entry.ThreadID)
	if threadID == "" {
		return entries
	}
	for i := range entries {
		if strings.TrimSpace(entries[i].ThreadID) == threadID {
			if entries[i].ParentThreadID == "" {
				entries[i].ParentThreadID = entry.ParentThreadID
			}
			if entries[i].AgentNickname == "" {
				entries[i].AgentNickname = entry.AgentNickname
			}
			if entries[i].AgentRole == "" {
				entries[i].AgentRole = entry.AgentRole
			}
			entries[i].IsPrimary = entries[i].IsPrimary || entry.IsPrimary
			entries[i].IsRunning = entries[i].IsRunning || entry.IsRunning
			entries[i].IsClosed = entries[i].IsClosed && entry.IsClosed
			return entries
		}
	}
	return append(entries, entry)
}

func remoteTUIAgentThreadDescendsFrom(thread *appserver.Thread, primaryThreadID string, threadsByID map[string]*appserver.Thread) bool {
	primaryThreadID = strings.TrimSpace(primaryThreadID)
	if thread == nil || primaryThreadID == "" {
		return false
	}
	if strings.TrimSpace(thread.ID) == primaryThreadID {
		return true
	}
	parentID := ""
	if thread.ParentThreadID != nil {
		parentID = strings.TrimSpace(*thread.ParentThreadID)
	}
	seen := map[string]bool{}
	for parentID != "" && !seen[parentID] {
		if parentID == primaryThreadID {
			return true
		}
		seen[parentID] = true
		parent := threadsByID[parentID]
		if parent == nil || parent.ParentThreadID == nil {
			return false
		}
		parentID = strings.TrimSpace(*parent.ParentThreadID)
	}
	return false
}

// hasTaskToolsMCP reports whether the session hosts the codex_tui task tools as
// a local MCP server (Rust ThreadToolTransport::Mcp).
func (c *remoteAppServerTUIClient) hasTaskToolsMCP() bool {
	return c != nil && c.taskTools != nil && len(c.taskTools.configValues()) > 0
}

// applyTaskToolTransport selects the thread-tool transport for a thread/start
// request, mirroring Rust ThreadToolTransport::configure: with the hosted MCP
// server the thread drops the dynamic-tools namespace and instead carries the
// `mcp_servers.codex_tui` config override; otherwise the app-server callback
// transport carries the namespace specs.
func (c *remoteAppServerTUIClient) applyTaskToolTransport(params *appserver.ThreadStartParams) {
	if params == nil {
		return
	}
	if overrides := c.taskToolsConfigOverrides(); len(overrides) > 0 {
		params.DynamicTools = nil
		if params.Config == nil {
			params.Config = map[string]any{}
		}
		for key, value := range overrides {
			params.Config[key] = value
		}
		return
	}
	if specs, err := DynamicToolSpecsRaw(); err == nil {
		params.DynamicTools = specs
	}
}

// taskToolsConfigOverrides returns the thread-config overrides that point a
// thread at the hosted MCP server (nil when the session uses the callback
// transport).
func (c *remoteAppServerTUIClient) taskToolsConfigOverrides() map[string]any {
	if c == nil || c.taskTools == nil {
		return nil
	}
	return c.taskTools.configValues()
}

func remoteTUIStatusFromThread(thread *appserver.Thread) string {
	if thread == nil {
		return "idle"
	}
	switch strings.TrimSpace(thread.Status.Type) {
	case "active":
		return "running"
	case "systemError":
		return "error"
	default:
		return "idle"
	}
}

func remoteTUIThreadMessagesFromThread(thread *appserver.Thread, projection reasoningProjection, showRawReasoning bool) []codextui.Message {
	if thread == nil {
		return nil
	}
	messages := []codextui.Message{}
	// Rust #46710: a loaded transcript reuses the live rich history cells for
	// persisted tool calls instead of flattening them to status text.
	resume := codextea.NewResumeTranscriptBuilder(thread.CWD, interactiveResumeTranscriptWidth)
	inReviewMode := false
	for _, turn := range thread.Turns {
		var generated []codextui.Message
		generatedIDs := map[string]int{}
		// Rust ThreadEventStore::snapshot hides a delegated voice turn's private
		// reasoning/commentary before the widget replays it; a resumed thread
		// loads its persisted items through the same path.
		items := tuiapp.HidePrivateRealtimeItemsAfterVoiceHandoff(turn.Items, remoteTUITurnHasRealtimeDelegation(turn))
		for _, item := range items {
			item = projectRealtimeDelegationUserItem(item)
			itemType := remoteTUINormalizedThreadItemType(item.Type)
			switch itemType {
			case "enteredreviewmode":
				messages = append(messages, resume.Flush()...)
				hint := strings.TrimSpace(firstNonEmptyLocal(item.Text, remoteTUIAnyString(item.Data["review"])))
				if hint == "" {
					hint = "current changes"
				}
				text := ">> Code review started: " + hint + " <<"
				messages = append(messages, codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: text})
				inReviewMode = true
				continue
			case "exitedreviewmode":
				messages = append(messages, resume.Flush()...)
				if inReviewMode {
					text := "<< Code review finished >>"
					messages = append(messages, codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: text})
				}
				inReviewMode = false
				continue
			case "contextcompaction":
				messages = append(messages, resume.Flush()...)
				text := "Context compacted"
				messages = append(messages, codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: text})
				continue
			}
			if remoteTUIThreadItemIsReviewUserMessage(item) || (inReviewMode && remoteTUINormalizedThreadItemRole(item.Role) == "user") {
				continue
			}
			if itemType == "reasoning" {
				if text, raw := reasoningProjectionText(item, projection, showRawReasoning); text != "" || raw != "" {
					if resume.AttachReasoning(strings.TrimSpace(item.ID), text, raw) {
						continue
					}
				}
			}
			if remoteResumeToolItemType(itemType) {
				projected := remoteResumeProtocolItem(item)
				if projectedMessages, handled := resume.Project(&projected); handled {
					messages = append(messages, projectedMessages...)
					continue
				}
			}
			messages = append(messages, resume.Flush()...)
			message, ok := remoteTUIMessageFromThreadItemInTurn(item, projection, showRawReasoning, turn.Status)
			if ok {
				if itemType == "imagegeneration" && message.ImagePath != "" {
					if index, ok := generatedIDs[item.ID]; ok {
						generated[index] = message
					} else {
						generatedIDs[item.ID] = len(generated)
						generated = append(generated, message)
					}
				} else {
					messages = append(messages, message)
				}
			}
		}
		messages = append(messages, resume.Flush()...)
		messages = append(messages, generated...)
		// Rust #43558: restore the saved completion metadata after each
		// completed turn's items. Replay never falls back to the local clock.
		if footer, ok := remoteTUICompletionFooterMessage(turn); ok {
			messages = append(messages, footer)
		}
		if turn.Error != nil && strings.TrimSpace(turn.Error.Message) != "" {
			messages = append(messages, codextui.Message{Role: codextui.RoleSystem, Text: "Error: " + strings.TrimSpace(turn.Error.Message)})
		}
	}
	messages = append(messages, resume.Flush()...)
	return messages
}

// remoteTUIThreadMessagesFromOlderTurns renders one older turn page and
// restores the interruption notice at the end of each interrupted turn
// (Rust #60554 project_older_history_cells). The initial window replays
// through remoteTUIThreadMessagesFromThread instead, so a live notice is
// never duplicated by the restored cells.
func remoteTUIThreadMessagesFromOlderTurns(turns []appserver.Turn, projection reasoningProjection, showRawReasoning bool) []codextui.Message {
	if len(turns) == 0 {
		return nil
	}
	messages := make([]codextui.Message, 0, len(turns))
	for index := range turns {
		turn := turns[index]
		messages = append(messages, remoteTUIThreadMessagesFromThread(&appserver.Thread{Turns: []appserver.Turn{turn}}, projection, showRawReasoning)...)
		if turn.Status == appserver.TurnStatusInterrupted {
			messages = append(messages, interruptionNoticeMessage(turn.ID))
		}
	}
	return messages
}

// remoteTUIThreadActiveReasoning returns the live reasoning item of a thread
// whose latest turn is in progress and whose trailing item is a reasoning item
// (Rust #43921). The heading is the item's latest usable summary line.
func remoteTUIThreadActiveReasoning(thread *appserver.Thread) (turnID string, itemID string, heading string, ok bool) {
	if thread == nil || len(thread.Turns) == 0 {
		return "", "", "", false
	}
	turn := thread.Turns[len(thread.Turns)-1]
	if turn.Status != appserver.TurnStatusInProgress || len(turn.Items) == 0 {
		return "", "", "", false
	}
	// A delegated voice turn never restores a live reasoning heading: Rust
	// gates the heading on is_realtime_delegated_reasoning_item.
	if remoteTUITurnHasRealtimeDelegation(turn) {
		return "", "", "", false
	}
	item := turn.Items[len(turn.Items)-1]
	if remoteTUINormalizedThreadItemType(item.Type) != "reasoning" {
		return "", "", "", false
	}
	// The heading follows the summary projection; a session that enables raw
	// reasoning re-derives it from the matching transcript entry, so raw
	// chain-of-thought never leaks into the status row by default
	// (Rust RawReasoningVisibility::Hidden).
	summary, _ := reasoningBlockVariants(
		remoteTUIThreadItemReasoningSummaryParts(item),
		nil,
		remoteTUIThreadItemReasoningText(item),
	)
	if line, found := chatwidget.LatestSummaryLine(summary); found {
		heading = line
	}
	return turn.ID, item.ID, heading, true
}

// remoteTUIThreadActiveReasoningHeading returns just the live reasoning heading
// for a resumed or switched-to thread, or "" when none applies.
func remoteTUIThreadActiveReasoningHeading(thread *appserver.Thread) string {
	if _, _, heading, ok := remoteTUIThreadActiveReasoning(thread); ok {
		return heading
	}
	return ""
}

// remoteTUIThreadActiveReasoningTurnID returns the resumed in-progress turn's
// id when its trailing item is an active reasoning item (Rust #43921).
func remoteTUIThreadActiveReasoningTurnID(thread *appserver.Thread) string {
	turnID, _, _, ok := remoteTUIThreadActiveReasoning(thread)
	if !ok {
		return ""
	}
	return turnID
}

// remoteTUIThreadActiveReasoningItemID returns the active reasoning item's id
// for a resumed or switched-to thread (Rust #43921).
func remoteTUIThreadActiveReasoningItemID(thread *appserver.Thread) string {
	_, itemID, _, ok := remoteTUIThreadActiveReasoning(thread)
	if !ok {
		return ""
	}
	return itemID
}

// remoteTUICompletionFooterMessage restores a completed turn's saved completion
// metadata as a transcript history line (Rust #43558).
func remoteTUICompletionFooterMessage(turn appserver.Turn) (codextui.Message, bool) {
	if turn.Status != appserver.TurnStatusCompleted {
		return codextui.Message{}, false
	}
	var elapsedSeconds *int64
	if turn.DurationMS != nil && *turn.DurationMS >= 0 {
		value := *turn.DurationMS / 1000
		elapsedSeconds = &value
	}
	cell := historycell.NewFinalMessageSeparator(elapsedSeconds, nil)
	if turn.CompletedAt != nil {
		cell = cell.WithCompletedAt(time.Unix(*turn.CompletedAt, 0).Local())
	}
	raw := cell.RawLines()
	if len(raw) == 0 {
		return codextui.Message{}, false
	}
	return codextui.Message{Role: codextui.RoleHistory, Text: raw[0], RawText: raw[0]}, true
}

func remoteTUIThreadItemIsReviewUserMessage(item appserver.ThreadItem) bool {
	return strings.TrimSpace(remoteTUIAnyString(item.Data["kind"])) == "review_rollout_user"
}

// remoteTUIImageLinksOverSSH reports whether this terminal runs over SSH, where
// an OSC-8 file link cannot open a local file (Rust clipboard_copy::is_ssh_session).
func remoteTUIImageLinksOverSSH() bool {
	environment := codextui.ClipboardEnvironmentFromMap(environmentMapFromEnviron(os.Environ()), codextui.IsProbablyWSL())
	return environment.SSHSession
}

// remoteTUIHistoryCellMessage converts a delivered-prompt history cell to the
// flattened message shape the shared transcript renderer consumes.
func remoteTUIHistoryCellMessage(cell historycell.HistoryCell, width int) codextui.Message {
	text := strings.Join(cell.DisplayLines(width), "\n")
	raw := strings.Join(cell.RawLines(), "\n")
	return codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: raw}
}

// remoteTUIMessageFromThreadItem renders one restored item without knowing its
// turn. A reply with no visible text is treated as finished so callers that do
// not carry a turn status keep the historical behavior.
func remoteTUIMessageFromThreadItem(item appserver.ThreadItem, projection reasoningProjection, showRawReasoning bool) (codextui.Message, bool) {
	return remoteTUIMessageFromThreadItemInTurn(item, projection, showRawReasoning, "")
}

// remoteTUIThreadItemFinished mirrors Rust #62403's finished check for a
// restored Cloud item: a recorded completion wins, and an item without a start
// time belongs to its turn, so a completed turn has finished it.
func remoteTUIThreadItemFinished(item appserver.ThreadItem, turnStatus appserver.TurnStatus) bool {
	if item.CompletedAtMS != nil {
		return true
	}
	return item.StartedAtMS == nil && turnStatus != appserver.TurnStatusInProgress
}

// remoteTUIMessageFromThreadItemInTurn renders one restored item in the context
// of its turn. Rust #62403 reserves a transcript position for an unfinished
// Cloud reply that has no visible text yet, so the later completion replaces it
// in place instead of appearing after intervening tool output.
func remoteTUIMessageFromThreadItemInTurn(item appserver.ThreadItem, projection reasoningProjection, showRawReasoning bool, turnStatus appserver.TurnStatus) (codextui.Message, bool) {
	itemType := remoteTUINormalizedThreadItemType(item.Type)
	role := remoteTUINormalizedThreadItemRole(item.Role)
	switch {
	case itemType == "functioncalloutput":
		if cell, ok := chatwidget.ReplayDelegatedToolOutputCell(item); ok {
			return remoteTUIHistoryCellMessage(cell, interactiveResumeTranscriptWidth), true
		}
		return codextui.Message{}, false
	case itemType == "usermessage" || role == "user":
		text := remoteTUIThreadItemUserText(item)
		localImages, remoteImages := remoteTUIThreadItemPromptImages(item.Content)
		message := tuiUserMessageFromPrompt(text, localImages, remoteImages)
		message.ClientID = remoteTUIThreadItemClientID(item)
		return message, hasVisibleTUIUserMessageText(text)
	case itemType == "agentmessage" || itemType == "assistantmessage" || role == "assistant":
		text := strings.TrimSpace(item.Text)
		itemID := strings.TrimSpace(item.ID)
		if text == "" {
			// Rust #62403: an unfinished reply may still be empty. Keep an
			// invisible placeholder at this position so its completion replaces
			// it here rather than at the end of the transcript.
			if itemID != "" && !remoteTUIThreadItemFinished(item, turnStatus) {
				return codextui.Message{Role: codextui.RoleAssistant, ItemID: itemID, FileEnvironment: item.FileEnvironment}, true
			}
			return codextui.Message{}, false
		}
		return codextui.Message{
			Role:            codextui.RoleAssistant,
			Text:            text,
			RawText:         text,
			Phase:           remoteTUIAnyString(item.Data["phase"]),
			AsyncQuestions:  tuiMessageAsyncQuestions(item.Data["questions"]),
			FileEnvironment: item.FileEnvironment,
			// Rust #60335: keep the restored item identity so the live
			// completion replaces this message instead of appending a copy.
			ItemID: itemID,
		}, true
	case itemType == "plan":
		text := strings.TrimSpace(item.Text)
		if text == "" {
			return codextui.Message{}, false
		}
		return codextui.Message{Role: codextui.RoleAssistant, Text: text, RawText: text}, true
	case itemType == "reasoning":
		text, raw := reasoningProjectionText(item, projection, showRawReasoning)
		if text == "" && raw == "" {
			return codextui.Message{}, false
		}
		// A reasoning item is retained in the expanded transcript only (Rust
		// new_reasoning_summary_block is transcript-only), and its id lets the
		// live completion replace the restored snapshot instead of duplicating
		// it (Rust ReasoningReplay).
		return codextui.Message{
			Role:             codextui.RoleHistory,
			Text:             text,
			RawText:          text,
			ReasoningRawText: raw,
			TranscriptOnly:   true,
			ItemID:           strings.TrimSpace(item.ID),
		}, true
	case itemType == "imageview":
		path := firstNonEmptyLocal(
			remoteTUIAnyString(item.Data["path"]),
			strings.TrimSpace(item.Text),
		)
		if path == "" {
			return codextui.Message{}, false
		}
		cell := historycell.NewViewImageToolCallWithID(item.ID, path, "")
		// Rust #58446 link_viewed_image: loaded history keeps the link, but a
		// remote workspace path does not resolve on this host (the destination
		// check refuses it) and an SSH session cannot open a local file.
		if !remoteTUIImageLinksOverSSH() {
			cell = cell.LinkLocalImage()
		}
		text := strings.Join(cell.DisplayLines(0), "\n")
		return codextui.Message{
			Role:         codextui.RoleHistory,
			Text:         text,
			RawText:      text,
			ImagePath:    cell.ImagePath(),
			ActivityIDs:  cell.ActivityIDs(),
			ToolActivity: true,
		}, true
	case itemType == "imagegeneration":
		status := firstNonEmptyLocal(
			remoteTUIAnyString(item.Data["status"]),
			strings.TrimSpace(item.Status),
		)
		revisedPrompt := firstNonEmptyLocal(
			remoteTUIAnyString(item.Data["revisedPrompt"]),
			remoteTUIAnyString(item.Data["revised_prompt"]),
			strings.TrimSpace(item.Text),
		)
		savedPath := firstNonEmptyLocal(
			remoteTUIAnyString(item.Data["savedPath"]),
			remoteTUIAnyString(item.Data["saved_path"]),
		)
		cell := historycell.NewImageGenerationCall(item.ID, status, revisedPrompt, savedPath)
		text := strings.Join(cell.DisplayLines(0), "\n")
		// Rust #60555 summarizes image generation by its call label; the
		// revised prompt and saved path stay in the expanded transcript.
		return codextui.Message{
			Role:         codextui.RoleHistory,
			Text:         text,
			RawText:      text,
			ImagePath:    cell.ImagePath(),
			ToolActivity: true,
		}, true
	case itemType == "commandexecution" || itemType == "mcptoolcall" || itemType == "dynamictoolcall" || itemType == "collabagenttoolcall" || itemType == "subagentactivity":
		text := remoteTUIThreadItemToolText(item)
		if text == "" {
			return codextui.Message{}, false
		}
		// Restored tool cells carry no activity id; ToolActivity lets the
		// full-screen transcript summarize their invocation labels (#60555).
		return codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: text, ToolActivity: true}, true
	default:
		text := strings.TrimSpace(item.Text)
		if text == "" {
			return codextui.Message{}, false
		}
		return codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: text}, true
	}
}

// remoteTUITurnHasRealtimeDelegation reports whether the turn was opened by a
// realtime voice handoff (Rust ThreadEventStore::delegated_turns, recovered
// here from the persisted user item).
func remoteTUITurnHasRealtimeDelegation(turn appserver.Turn) bool {
	for i := range turn.Items {
		if tuiapp.IsRealtimeDelegationUserMessage(&turn.Items[i]) {
			return true
		}
	}
	return false
}

// projectRealtimeDelegationUserItem replaces a replayed delegation envelope with
// the spoken input (Rust realtime_delegation_display_text on from_replay).
func projectRealtimeDelegationUserItem(item appserver.ThreadItem) appserver.ThreadItem {
	if inner, ok := chatwidget.RealtimeDelegationInput(item.Text); ok {
		item.Text = chatwidget.RealtimeDelegationDisplayText(inner)
		return item
	}
	for i := range item.Content {
		if inner, ok := chatwidget.RealtimeDelegationInput(item.Content[i].Text); ok {
			item.Content = append([]appserver.ThreadItemContent(nil), item.Content...)
			item.Content[i].Text = chatwidget.RealtimeDelegationDisplayText(inner)
			return item
		}
	}
	return item
}

func remoteTUINormalizedThreadItemType(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "_", "")
	value = strings.ReplaceAll(value, "-", "")
	return strings.ToLower(value)
}

func remoteTUINormalizedThreadItemRole(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// remoteTUIThreadItemClientID returns the submission identity the app server
// echoes on a user message (Rust #59817 ThreadItem::client_id). Resume
// reconciliation matches by this id so identical prompt text stays distinct.
func remoteTUIThreadItemClientID(item appserver.ThreadItem) string {
	return strings.TrimSpace(firstNonEmptyLocal(
		remoteTUIAnyString(item.Data["clientId"]),
		remoteTUIAnyString(item.Data["client_id"]),
	))
}

func remoteTUIThreadItemUserText(item appserver.ThreadItem) string {
	parts := []string{}
	if strings.TrimSpace(item.Text) != "" {
		parts = append(parts, strings.TrimSpace(item.Text))
	}
	for _, content := range item.Content {
		if strings.TrimSpace(content.Text) != "" {
			parts = append(parts, strings.TrimSpace(content.Text))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// remoteTUIThreadItemPromptImages splits a persisted user message's content into
// the local file paths and remote URLs a backtracked prompt restores (Rust
// user_message_display_from_inputs: LocalImage vs Image).
func remoteTUIThreadItemPromptImages(contents []appserver.ThreadItemContent) (localImages []string, remoteImages []string) {
	for _, content := range contents {
		switch normalizedThreadItemContentType(content.Type) {
		case "localimage":
			if path := strings.TrimSpace(content.ImageURL); path != "" {
				localImages = append(localImages, path)
			}
		case "inputimage", "image":
			if url := strings.TrimSpace(content.ImageURL); url != "" {
				remoteImages = append(remoteImages, url)
			}
		}
	}
	return localImages, remoteImages
}

// normalizedThreadItemContentType lowercases a content type and drops separators
// so local_image/localImage and input_image/inputImage both match.
func normalizedThreadItemContentType(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, "_", "")
	value = strings.ReplaceAll(value, "-", "")
	return value
}

func remoteTUIThreadItemReasoningText(item appserver.ThreadItem) string {
	parts := []string{}
	for _, key := range []string{"summary", "reasoningContent", "content"} {
		parts = append(parts, remoteTUIAnyStrings(item.Data[key])...)
	}
	if strings.TrimSpace(item.Text) != "" {
		parts = append(parts, strings.TrimSpace(item.Text))
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// remoteTUIThreadItemReasoningSummaryParts returns a reasoning item's summary
// parts (Rust ThreadItem::Reasoning { summary }).
func remoteTUIThreadItemReasoningSummaryParts(item appserver.ThreadItem) []string {
	parts := []string{}
	for _, key := range []string{"summary", "summary_text"} {
		parts = append(parts, remoteTUIAnyStrings(item.Data[key])...)
	}
	return parts
}

// remoteTUIThreadItemReasoningContentParts returns a reasoning item's raw
// chain-of-thought parts (Rust ThreadItem::Reasoning { content }).
func remoteTUIThreadItemReasoningContentParts(item appserver.ThreadItem) []string {
	parts := []string{}
	for _, key := range []string{"reasoningContent", "content", "raw_content"} {
		parts = append(parts, remoteTUIAnyStrings(item.Data[key])...)
	}
	return parts
}

// reasoningBlockVariants mirrors Rust's reasoning-item projection: the summary
// parts split into the transcript-only block, and a second variant chains the
// raw content on for RawReasoningVisibility::Visible
// (show_raw_agent_reasoning). fallback is the item's joined text, used only
// when the item carries no structured reasoning parts at all.
func reasoningBlockVariants(summaryParts []string, contentParts []string, fallback string) (summary string, raw string) {
	if len(summaryParts) == 0 && len(contentParts) == 0 {
		return strings.TrimSpace(fallback), ""
	}
	summary = strings.TrimSpace(historycell.NewReasoningSummaryBlock(summaryParts).Content)
	if len(contentParts) > 0 {
		combined := append(append([]string(nil), summaryParts...), contentParts...)
		raw = strings.TrimSpace(historycell.NewReasoningSummaryBlock(combined).Content)
	}
	return summary, raw
}

// reasoningProjection names which Rust reasoning projection an item-to-message
// conversion follows. The in-session chatwidget replays a reasoning item as a
// transcript-only block built from the summary parts (plus the raw parts when
// visible); the session-transcript pager projects the *cell* form, where the
// raw content is appended to the split summary (thread_transcript.rs, #46711).
type reasoningProjection string

const (
	reasoningProjectionChatWidget       reasoningProjection = "chat_widget"
	reasoningProjectionThreadTranscript reasoningProjection = "thread_transcript"
)

// reasoningProjectionText reports the reasoning entry's text and the raw
// chain-of-thought variant the transcript-only renderer selects when raw
// reasoning is visible.
func reasoningProjectionText(item appserver.ThreadItem, projection reasoningProjection, showRawReasoning bool) (text string, raw string) {
	summaryParts := remoteTUIThreadItemReasoningSummaryParts(item)
	contentParts := remoteTUIThreadItemReasoningContentParts(item)
	if projection == reasoningProjectionThreadTranscript {
		// thread_transcript.rs (#46711): the persisted cell retains the split
		// summary and appends the enabled raw reasoning after a blank line; with
		// raw reasoning hidden, or with no raw content, it shows the summary.
		summary, _ := reasoningBlockVariants(summaryParts, nil, remoteTUIThreadItemReasoningText(item))
		if showRawReasoning && len(contentParts) > 0 {
			rawContent := strings.Join(contentParts, "\n\n")
			if summary != "" {
				return summary + "\n\n" + rawContent, ""
			}
			return rawContent, ""
		}
		return summary, ""
	}
	return reasoningBlockVariants(summaryParts, contentParts, remoteTUIThreadItemReasoningText(item))
}

func remoteTUIThreadItemToolText(item appserver.ThreadItem) string {
	title := remoteTUIFirstNonEmptyString(
		remoteTUIThreadItemDataString(item, "command", "cmd", "tool", "name"),
		strings.TrimSpace(item.Name),
		strings.TrimSpace(item.Type),
		"tool",
	)
	lines := []string{title}
	if status := remoteTUIFirstNonEmptyString(strings.TrimSpace(item.Status), remoteTUIThreadItemDataString(item, "status")); status != "" {
		lines = append(lines, "status: "+status)
	}
	for _, key := range []string{"arguments", "input", "output", "aggregatedOutput", "formattedOutput", "result"} {
		if value := remoteTUIThreadItemDataString(item, key); value != "" {
			lines = append(lines, value)
			break
		}
	}
	if strings.TrimSpace(item.Text) != "" {
		lines = append(lines, strings.TrimSpace(item.Text))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func remoteTUIFirstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func remoteTUIThreadItemDataString(item appserver.ThreadItem, keys ...string) string {
	for _, key := range keys {
		if value := remoteTUIAnyString(item.Data[key]); value != "" {
			return value
		}
	}
	return ""
}

// appEnvironmentPathURIFromMap decodes an environment-qualified file link
// (`env://<owner>/<path>`, Rust #69076) from a wire map. Absent or unparsable
// values leave the link unset.
func appEnvironmentPathURIFromMap(values map[string]any, keys ...string) *utils.EnvironmentPathURI {
	if values == nil {
		return nil
	}
	for _, key := range keys {
		if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
			if parsed := utils.EnvironmentPathURIFromWire(value); parsed != nil {
				return parsed
			}
		}
	}
	return nil
}

func remoteTUIAnyString(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case fmt.Stringer:
		return strings.TrimSpace(typed.String())
	case json.Number:
		return strings.TrimSpace(typed.String())
	case nil:
		return ""
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}
}

func remoteTUIAnyStrings(value any) []string {
	switch typed := value.(type) {
	case []string:
		out := make([]string, 0, len(typed))
		for _, entry := range typed {
			if strings.TrimSpace(entry) != "" {
				out = append(out, strings.TrimSpace(entry))
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(typed))
		for _, entry := range typed {
			if value := remoteTUIAnyString(entry); value != "" {
				out = append(out, value)
			}
		}
		return out
	default:
		if value := remoteTUIAnyString(typed); value != "" {
			return []string{value}
		}
		return nil
	}
}

func interactiveRemoteTurnCommand(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, state *codextui.State, request codextea.SubmitRequest, brokers remoteTUIBrokers, interrupts ...*remoteTUIInterruptController) bubbletea.Cmd {
	return interactiveRemoteTurnCommandWithTaskTools(ctx, root, endpoint, state, request, brokers, nil, interrupts...)
}

func interactiveRemoteTurnCommandWithTaskTools(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, state *codextui.State, request codextea.SubmitRequest, brokers remoteTUIBrokers, taskTools *taskToolsMCPHost, interrupts ...*remoteTUIInterruptController) bubbletea.Cmd {
	return func() bubbletea.Msg {
		messages := make(chan bubbletea.Msg, 256)
		var interrupt *remoteTUIInterruptController
		if len(interrupts) > 0 {
			interrupt = interrupts[0]
		}
		go runInteractiveRemoteTurn(ctx, root, endpoint, state, request, messages, brokers, interrupt, taskTools)
		return codextea.StreamStartedMsg{Messages: messages}
	}
}

// interactiveRemoteEnsureThreadCommand starts the session's thread without a
// turn so a command that needs a thread id before the first user message
// (/goal) can still run. A daemon- or remote-backed TUI creates its thread
// lazily with the first submitted turn, while Rust starts one during startup
// (app::startup::spawn_startup_thread_start); this mirrors that startup thread
// for the commands that need it. The thread's events stream into the TUI the
// same way a turn's startup events do.
func interactiveRemoteEnsureThreadCommand(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, state *codextui.State, brokers remoteTUIBrokers, taskTools *taskToolsMCPHost) bubbletea.Cmd {
	return func() bubbletea.Msg {
		messages := make(chan bubbletea.Msg, 64)
		go func() {
			defer close(messages)
			if root != nil && root.PreferSearchMCP == nil {
				pinInteractiveSearchMCPPreference(root)
			}
			client := newRemoteTUIPerTurnClient(root, endpoint, state, messages, brokers)
			if taskTools != nil {
				client.taskTools = taskTools
			}
			if err := client.connect(ctx); err != nil {
				sendRemoteThreadStartError(messages, err)
				return
			}
			defer client.close()
			if err := client.initialize(ctx); err != nil {
				sendRemoteThreadStartError(messages, err)
				return
			}
			// The session's task-tools MCP server hosts the dynamic-tools
			// namespace for every thread of this connection, exactly as the
			// per-turn client does (Rust DynamicToolMcpServer::attach).
			if client.taskTools != nil && client.threadParamsMode.SettingsOwner() == ThreadSettingsOwnerClient {
				if template, err := client.remoteThreadStartParamsTemplate(); err == nil {
					client.taskTools.attach(client, template, client.registerDynamicToolThread)
					defer client.taskTools.suspend()
				}
			}
			if _, err := client.startThread(ctx, root, state); err != nil {
				sendRemoteThreadStartError(messages, err)
			}
		}()
		return codextea.StreamStartedMsg{Messages: messages}
	}
}

// sendRemoteThreadStartError reports a failed session-thread start without
// claiming a turn completed: no turn was requested.
func sendRemoteThreadStartError(messages chan<- bubbletea.Msg, err error) {
	if err == nil {
		return
	}
	text := strings.TrimSpace(err.Error())
	if text == "" {
		text = "remote app-server error"
	}
	messages <- codextea.ThreadEventMsg{Event: protocol.ErrorEvent(text)}
}

// interactiveRemoteGoalContinuationCommand starts an automatic continuation
// turn for an active goal on a daemon- or remote-backed session (Rust's
// ext/goal runtime). The embedded TUI drives its own continuation through the
// exec runner, and the in-process router continues an idle goal by itself; a
// remote host only does that for a thread it still has loaded, and the TUI's
// per-request connections are gone by then, so the continuation prompt travels
// as the turn's goal additional context.
func interactiveRemoteGoalContinuationCommand(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, state *codextui.State, brokers remoteTUIBrokers, taskTools *taskToolsMCPHost, interrupts *remoteTUIInterruptController) codextea.GoalContinuationFunc {
	return func(goal appserver.Goal, cyberAccessProgram string) bubbletea.Cmd {
		continuation := prompt.Continuation(&prompt.Goal{
			Objective:       strings.TrimSpace(goal.Objective),
			TokenBudget:     cloneInt64PtrRemote(goal.TokenBudget),
			TokensUsed:      goal.TokensUsed,
			TimeUsedSeconds: goal.TimeUsedSeconds,
		})
		if strings.TrimSpace(continuation) == "" {
			return nil
		}
		request := codextea.SubmitRequest{
			TurnTrigger:        "goal",
			CyberAccessProgram: cyberAccessProgram,
			AdditionalContext: map[string]any{
				"goal": map[string]any{
					"kind":  string(turn.AdditionalContextApplication),
					"value": continuation,
				},
				"goal_objective": map[string]any{
					"kind":  string(turn.AdditionalContextUntrusted),
					"value": strings.TrimSpace(goal.Objective),
				},
			},
		}
		return interactiveRemoteTurnCommandWithTaskTools(ctx, root, endpoint, state, request, brokers, taskTools, interrupts)
	}
}

// interactiveRemoteSafetyBufferingRetryCommand confirms a safety-buffered
// retry: it interrupts the buffered turn, forks the thread before that turn
// with the server-selected faster model, and starts a retry on the fork (Rust
// #42380).
func interactiveRemoteSafetyBufferingRetryCommand(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, state *codextui.State, threadID string, turnID string, model string, prompt string, daybreakPaused bool, brokers remoteTUIBrokers, taskTools ...*taskToolsMCPHost) bubbletea.Cmd {
	var taskToolsHost *taskToolsMCPHost
	if len(taskTools) > 0 {
		taskToolsHost = taskTools[0]
	}
	return func() bubbletea.Msg {
		messages := make(chan bubbletea.Msg, 256)
		go func() {
			defer close(messages)
			// Rust #69107: a Cloud fork cannot cut history at a turn, so Cloud
			// refuses this fork position before any local setting travels.
			if threadParamsModeForEndpoint(endpoint) == ThreadParamsModeCloud {
				sendRemoteTurnError(messages, errors.New(cloudForkConfigurationUnsupportedMessage))
				return
			}
			client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
			if err != nil {
				sendRemoteTurnError(messages, err)
				return
			}
			var interruptResponse any
			if err := remoteSessionRequest(ctx, client, appserver.MethodTurnInterrupt, turn.TurnInterruptParams{ThreadID: strings.TrimSpace(threadID), TurnID: strings.TrimSpace(turnID)}, &interruptResponse); err != nil {
				client.close()
				sendRemoteTurnError(messages, err)
				return
			}
			if err := waitRemoteTurnStopped(ctx, client, strings.TrimSpace(threadID)); err != nil {
				client.close()
				sendRemoteTurnError(messages, err)
				return
			}
			forkParams := appserver.ThreadForkParams{ThreadID: strings.TrimSpace(threadID), BeforeTurnID: strings.TrimSpace(turnID)}
			mergeTaskToolsMCPConfig(&forkParams.Config, taskToolsHost)
			fasterModel := strings.TrimSpace(model)
			if fasterModel != "" {
				forkParams.Model = &fasterModel
			}
			var forkResponse appserver.ThreadForkResponse
			if err := remoteSessionRequest(ctx, client, appserver.MethodThreadFork, forkParams, &forkResponse); err != nil {
				client.close()
				sendRemoteTurnError(messages, err)
				return
			}
			client.close()
			if forkResponse.Thread == nil || strings.TrimSpace(forkResponse.Thread.ID) == "" {
				sendRemoteTurnError(messages, errors.New("safety retry fork did not return a thread"))
				return
			}
			if state != nil {
				state.SetThreadID(strings.TrimSpace(forkResponse.Thread.ID))
			}
			retryRequest := codextea.SubmitRequest{Prompt: strings.TrimSpace(prompt), Model: fasterModel, DaybreakPaused: daybreakPaused}
			if daybreakPaused {
				retryRequest.CyberAccessProgram = "standard"
			}
			runInteractiveRemoteTurn(ctx, root, endpoint, state, retryRequest, messages, brokers, nil, taskToolsHost)
		}()
		return codextea.StreamStartedMsg{Messages: messages}
	}
}

// mergeTaskToolsMCPConfig adds the hosted task-tools server to a fork/resume
// config override map (Rust ThreadToolTransport::configure_mcp).
func mergeTaskToolsMCPConfig(config *map[string]any, host *taskToolsMCPHost) {
	if config == nil {
		return
	}
	overrides := host.configValues()
	if len(overrides) == 0 {
		return
	}
	merged := *config
	if merged == nil {
		merged = map[string]any{}
	}
	for key, value := range overrides {
		merged[key] = value
	}
	*config = merged
}

// waitRemoteTurnStopped polls thread/read until no turn is still in progress,
// so a safety-buffered retry can safely fork the interrupted thread.
func waitRemoteTurnStopped(ctx context.Context, client *remoteAppServerTUIClient, threadID string) error {
	if strings.TrimSpace(threadID) == "" {
		return nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var response appserver.ThreadReadResponse
		if err := remoteSessionRequest(ctx, client, appserver.MethodThreadRead, appserver.ThreadReadParams{ThreadID: threadID, IncludeTurns: true}, &response); err != nil {
			return err
		}
		running := false
		if response.Thread != nil {
			for i := range response.Thread.Turns {
				if strings.EqualFold(strings.TrimSpace(string(response.Thread.Turns[i].Status)), string(appserver.TurnStatusInProgress)) {
					running = true
					break
				}
			}
		}
		if !running {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for safety-buffered turn to stop")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// newRemoteTUIPerTurnClient builds one connection for a turn or a lazily
// started thread. Rust #57267 decides thread settings ownership from the opened
// transport, so a local daemon keeps Embedded (client-owned) settings even when
// it was reached through an explicit --remote address.
func newRemoteTUIPerTurnClient(root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, state *codextui.State, messages chan<- bubbletea.Msg, brokers remoteTUIBrokers) *remoteAppServerTUIClient {
	return &remoteAppServerTUIClient{
		endpoint:                 endpoint,
		root:                     root,
		state:                    state,
		threadParamsMode:         threadParamsModeForEndpoint(endpoint),
		preferSearchMcpCandidate: isLocalDaemonSearchMCPTarget(root, endpoint),
		messages:                 messages,
		brokers:                  brokers,
		dial:                     websocket.Dial,
	}
}

func runInteractiveRemoteTurn(ctx context.Context, root *cli.RootOptions, endpoint *appserverdaemon.RemoteAppServerEndpoint, state *codextui.State, request codextea.SubmitRequest, messages chan<- bubbletea.Msg, brokers remoteTUIBrokers, interrupts *remoteTUIInterruptController, hosts ...*taskToolsMCPHost) {
	defer close(messages)
	if ctx == nil {
		ctx = context.Background()
	}
	client := newRemoteTUIPerTurnClient(root, endpoint, state, messages, brokers)
	if len(hosts) > 0 {
		client.taskTools = hosts[0]
	}
	if err := client.connect(ctx); err != nil {
		sendRemoteTurnError(messages, err)
		return
	}
	defer client.close()
	if err := client.initialize(ctx); err != nil {
		sendRemoteTurnError(messages, err)
		return
	}
	// The session's task-tools MCP server outlives this per-turn client; the
	// client becomes its live connection for the duration of the turn
	// (Rust DynamicToolMcpServer::reconnect/suspend).
	if client.taskTools != nil && client.threadParamsMode.SettingsOwner() == ThreadSettingsOwnerClient {
		if template, err := client.remoteThreadStartParamsTemplate(); err == nil {
			client.taskTools.attach(client, template, client.registerDynamicToolThread)
			defer client.taskTools.suspend()
		}
	}
	threadID := ""
	if state != nil {
		threadID = strings.TrimSpace(state.ThreadID)
	}
	if threadID == "" {
		startedThreadID, err := client.startThread(ctx, root, state)
		if err != nil {
			// Rust #42671: the replacement thread never started, so the composed
			// message returns to the composer and the active session survives.
			sendRemoteNewSessionStartError(messages, err, request)
			return
		}
		threadID = startedThreadID
		if state != nil {
			state.SetThreadID(threadID)
		}
	}
	if threadID != "" && client.threadParamsMode == ThreadParamsModeCloud {
		// A Cloud session is an in-process backend owned by this connection, so
		// every turn reattaches to the saved task before sending (Rust #61490).
		var resumed appserver.ThreadResumeResponse
		if err := remoteSessionRequest(ctx, client, appserver.MethodThreadResume, appserver.ThreadResumeParams{
			ThreadID:     strings.TrimSpace(threadID),
			ExcludeTurns: true,
		}, &resumed); err != nil {
			sendRemoteTurnError(messages, err)
			return
		}
	}
	turnID, err := client.startTurn(ctx, root, state, threadID, request)
	if err != nil {
		sendRemoteTurnError(messages, err)
		return
	}
	if interrupts != nil {
		interrupts.setActive(threadID, turnID)
		defer interrupts.clearActive(threadID, turnID)
	}
	if err := client.readUntilTurnCompleted(ctx); err != nil {
		sendRemoteTurnError(messages, err)
		return
	}
	if !client.turnInterrupted {
		messages <- codextea.TurnCompletedMsg{ThreadID: threadID, TurnID: turnID, DurationMS: client.turnDurationMS, Failed: client.turnFailed}
	}
}

func (c *remoteAppServerTUIClient) connect(ctx context.Context) error {
	if c == nil || c.endpoint == nil {
		return errors.New("remote app-server endpoint is required")
	}
	switch c.endpoint.Kind {
	case appserverdaemon.RemoteEndpointWebSocket:
		if strings.TrimSpace(c.endpoint.WebSocketURL) == "" {
			return errors.New("remote app-server websocket URL is required")
		}
		dial := c.dial
		if dial == nil {
			dial = websocket.Dial
		}
		options := &websocket.DialOptions{HTTPClient: codexnetwork.NewSystemProxyHTTPClient(0)}
		if c.endpoint.AuthToken != nil && strings.TrimSpace(*c.endpoint.AuthToken) != "" {
			options.HTTPHeader = http.Header{}
			options.HTTPHeader.Set("Authorization", "Bearer "+strings.TrimSpace(*c.endpoint.AuthToken))
		}
		conn, response, err := dial(ctx, c.endpoint.WebSocketURL, options)
		if err != nil {
			return asRemoteTransportError(formatRemoteWebSocketDialError(c.endpoint.WebSocketURL, response, err))
		}
		c.transport = &remoteWebSocketTransport{conn: conn}
		return nil
	case appserverdaemon.RemoteEndpointUnixSocket:
		socketPath := strings.TrimSpace(c.endpoint.SocketPath)
		if socketPath == "" {
			return errors.New("remote app-server unix socket path is required")
		}
		dial := c.unixDial
		if dial == nil {
			dial = remoteDialUnixSocketWebSocket
		}
		// A local unix control socket names a non-elevated same-user peer before
		// the upgrade is sent (Rust SocketPeerPolicy::NonElevatedCurrentUser for
		// the shared local daemon).
		conn, err := dial(ctx, socketPath, true)
		if err != nil {
			return asRemoteTransportError(fmt.Errorf("connect remote app-server unix socket %s: %w", socketPath, err))
		}
		c.transport = &remoteWebSocketTransport{conn: conn}
		return nil
	case appserverdaemon.RemoteEndpointCloud:
		// Rust #59828: the hosted Cloud backend serves the same app-server
		// protocol, so the TUI talks to it through an in-process transport.
		requester, err := openCloudTUIAppServerForSession(ctx, c.root)
		if err != nil {
			return asRemoteTransportError(err)
		}
		c.transport = newCloudAppServerTransport(ctx, requester)
		return nil
	default:
		return fmt.Errorf("unknown remote app-server endpoint kind %q", c.endpoint.Kind)
	}
}

// openCloudTUIAppServerForSession opens the hosted Cloud backend for one TUI
// connection. Tests replace it to drive the real client over an in-process
// fake transport.
var openCloudTUIAppServerForSession = openCloudTUIAppServer

func (c *remoteAppServerTUIClient) close() {
	// Rust #51611 closes the elicitation router on MCP runtime shutdown: any
	// prompt still waiting is abandoned so a dropped connection never leaves
	// the TUI offering a request that can no longer be answered.
	if c != nil {
		c.markConnectionClosed()
		c.brokers.elicitation.close()
		c.setAccountEmailRequestID("")
	}
	if c != nil && c.transport != nil {
		c.transport.close()
	}
}

// done reports the channel closed when the transport goes away.
func (c *remoteAppServerTUIClient) done() <-chan struct{} {
	c.connectionDoneMu.Lock()
	defer c.connectionDoneMu.Unlock()
	if c.connectionDone == nil {
		c.connectionDone = make(chan struct{})
	}
	return c.connectionDone
}

// markConnectionClosed abandons every prompt whose answer could only have been
// written to this connection.
func (c *remoteAppServerTUIClient) markConnectionClosed() {
	if c == nil {
		return
	}
	c.connectionDoneMu.Lock()
	if c.connectionDone == nil {
		c.connectionDone = make(chan struct{})
	}
	done := c.connectionDone
	c.connectionDoneMu.Unlock()
	select {
	case <-done:
	default:
		close(done)
	}
}

func remoteDialUnixSocket(ctx context.Context, socketPath string) (net.Conn, error) {
	// Rust app-server-client connects through codex_uds::UnixStream::connect, so
	// an advertised path that is a long symlink resolves to its socket target.
	return codexuds.ConnectUnixSocket(ctx, socketPath)
}

// remoteDialUnixSocketWebSocket dials the control socket and upgrades it to the
// WebSocket transport (Rust app-server-client::connect_unix_socket_endpoint,
// UDS_WEBSOCKET_HANDSHAKE_URL). When peerCheck is set the raw connection must
// name a non-elevated same-user peer before the upgrade is sent.
func remoteDialUnixSocketWebSocket(ctx context.Context, socketPath string, peerCheck bool) (*websocket.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var peerErr error
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, network string, addr string) (net.Conn, error) {
			conn, err := remoteDialUnixSocket(dialCtx, socketPath)
			if err != nil {
				return nil, err
			}
			if peerCheck {
				if err := codexuds.EnsureNonElevatedPeer(conn); err != nil {
					_ = conn.Close()
					peerErr = err
					return nil, err
				}
			}
			return conn, nil
		},
	}
	conn, _, err := websocket.Dial(ctx, appserverdaemon.UDSWebSocketHandshakeURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		if peerErr != nil {
			return nil, fmt.Errorf("refusing the app-server connection on %s: %w", socketPath, peerErr)
		}
		return nil, err
	}
	conn.SetReadLimit(int64(appserverdaemon.RemoteAppServerMaxWebSocketMessageSize))
	return conn, nil
}

func (c *remoteAppServerTUIClient) initialize(ctx context.Context) error {
	clientName := "codex-tui"
	requiredHumanApproval := true
	mcpElicitation := true
	if c.execClient {
		clientName = "codex_exec"
		requiredHumanApproval = false
		mcpElicitation = false
	}
	params := appserver.InitializeParams{
		ClientInfo: appserver.ClientInfo{
			// Same client identity the local TUI uses (Rust
			// codex-rs/tui/src/app_server_connection.rs connects as
			// "codex-tui").
			Name:    clientName,
			Version: doctor.Version(),
		},
		Capabilities: &appserver.InitializeCapabilities{
			ExperimentalAPI: true,
			// Rust codex-rs/tui/src/app_server_connection.rs connects with
			// required_human_approval = true: managed human-command approvals
			// are only delivered (and replayed after a reconnect) to a
			// connection that advertises it.
			RequiredHumanApproval:          requiredHumanApproval,
			MCPServerOpenAIFormElicitation: mcpElicitation,
		},
	}
	id, err := c.sendRequest(ctx, appserver.MethodInitialize, params)
	if err != nil {
		return err
	}
	var response appserver.InitializeResponse
	if err := c.waitResponse(ctx, id, &response); err != nil {
		return err
	}
	c.codexHome = strings.TrimSpace(response.CodexHome)
	c.platformFamily = strings.TrimSpace(response.PlatformFamily)
	c.platformOS = strings.TrimSpace(response.PlatformOS)
	c.serverVersion = ""
	c.preferSearchMcp = false
	if version, err := appserver.ParseAppServerVersionFromUserAgent(response.UserAgent); err == nil {
		c.serverVersion = strings.TrimSpace(version)
	}
	if c.preferSearchMcpCandidate && daemonSupportsSearchMCP(doctor.Version(), c.serverVersion) {
		c.preferSearchMcp = true
	}
	return nil
}

func (c *remoteAppServerTUIClient) startThread(ctx context.Context, root *cli.RootOptions, state *codextui.State) (string, error) {
	hostCWD := ""
	if state != nil {
		hostCWD = strings.TrimSpace(state.CWD)
	}
	return c.startThreadWithEnvironment(ctx, root, state, cloudThreadStart{projectCWD: hostCWD})
}

// cloudThreadStart is the environment choice for a new Cloud thread
// (Rust #61956 CloudThreadStart). A saved environment never inspects the local
// working directory, so the start keeps the configured Cloud parameters.
type cloudThreadStart struct {
	// projectCWD is the displayed working directory used to resolve a local
	// GitHub project in the default environment.
	projectCWD string
	// savedEnvironment selects a saved environment configuration by id.
	savedEnvironment string
}

func (c *remoteAppServerTUIClient) startThreadWithEnvironment(ctx context.Context, root *cli.RootOptions, state *codextui.State, start cloudThreadStart) (string, error) {
	params, err := c.remoteManagedThreadStartParams(ctx, root, state)
	if err != nil {
		return "", err
	}
	// Rust #60007/#61956: the Cloud environment choice is resolved for each
	// start and kept off the wire protocol. A resumed cloud thread can replace
	// the displayed cwd with the managed executor path, so the last attached
	// local project is retained as a fallback when switching backends.
	if setter, ok := c.transport.(interface {
		SetEnvironmentSelection(*cloudclient.EnvironmentSelection)
	}); ok {
		setter.SetEnvironmentSelection(c.resolveCloudEnvironment(ctx, start))
	}
	// Rust #57267: a cloud thread skips start_dynamic_tool_mcp entirely
	// (app_server_session.rs:563), so a server-owned conversation never
	// advertises the client's dynamic tool namespace or hosted MCP server.
	taskToolsAvailable := false
	if c.threadParamsMode.SettingsOwner() == ThreadSettingsOwnerClient {
		c.applyTaskToolTransport(&params)
		taskToolsAvailable = len(params.DynamicTools) > 0 || c.hasTaskToolsMCP()
	}
	var response appserver.ThreadStartResponse
	for attempt := 0; ; attempt++ {
		id, err := c.sendRequest(ctx, appserver.MethodThreadStart, params)
		if err != nil {
			return "", err
		}
		if err := c.waitResponse(ctx, id, &response); err != nil {
			// Rust request_thread_start_with_history_fallback: a server that does
			// not support the TUI dynamic-tools namespace starts the thread
			// without it instead of failing the bootstrap.
			if attempt == 0 && taskToolsAvailable && remoteDynamicToolsUnsupportedError(err) {
				params.DynamicTools = nil
				taskToolsAvailable = false
				continue
			}
			return "", err
		}
		break
	}
	if response.Thread == nil || strings.TrimSpace(response.Thread.ID) == "" {
		return "", errors.New("thread/start response did not include a thread id")
	}
	threadID := strings.TrimSpace(response.Thread.ID)
	if c.state != nil {
		cwd := strings.TrimSpace(response.CWD)
		if cwd == "" {
			cwd = c.state.CWD
		}
		home, _ := os.UserHomeDir()
		c.state.AgentsSummary = codextui.FormatInstructionSources(response.InstructionSources, cwd, home)
	}
	// The TUI only offers task mentions for threads that host the task-tool
	// namespace (Rust AppServerSession::task_tools_available), and persists the
	// capability so a later process can still offer them.
	if taskToolsAvailable {
		rememberRemoteTaskToolThread(auth.DefaultCodexHome(), threadID)
	}
	c.send(codextea.TaskToolsAvailableMsg{ThreadID: threadID, Available: taskToolsAvailable})
	if c.state == nil || strings.TrimSpace(c.state.ThreadID) != threadID {
		c.send(codextea.ThreadEventMsg{Event: protocol.ThreadStarted(threadID)})
	}
	return threadID, nil
}

// resolveCloudEnvironment mirrors Rust's start_thread_with_environment: a
// saved environment is used as-is and never inspects local Git state, while a
// project checkout resolves the displayed cwd's GitHub project (falling back
// to the retained one) in the default environment.
func (c *remoteAppServerTUIClient) resolveCloudEnvironment(ctx context.Context, start cloudThreadStart) *cloudclient.EnvironmentSelection {
	if saved := strings.TrimSpace(start.savedEnvironment); saved != "" {
		return cloudclient.SavedEnvironmentSelection(saved)
	}
	project := resolveCloudProjectFromCWD(ctx, start.projectCWD)
	if project != nil {
		c.rememberHostProject(project)
	} else {
		project = c.rememberedHostProject()
	}
	return cloudclient.ProjectEnvironmentSelection(project)
}

// remoteDynamicToolsUnsupportedError mirrors Rust's start-thread downgrade
// matcher: an invalid request/params error naming the dynamic-tools surface
// means the server is too old for the namespace.
func remoteDynamicToolsUnsupportedError(err error) bool {
	var rpcErr *remoteRPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	if rpcErr.Code != jsonRPCInvalidRequestCode && rpcErr.Code != appserver.JSONRPCInvalidParamsErrorCode {
		return false
	}
	message := strings.ToLower(rpcErr.Message)
	for _, field := range []string{"dynamictools", "dynamic tool", "namespace", "inputschema"} {
		if strings.Contains(message, field) {
			return true
		}
	}
	return false
}

func (c *remoteAppServerTUIClient) startTurn(ctx context.Context, root *cli.RootOptions, state *codextui.State, threadID string, request codextea.SubmitRequest) (string, error) {
	params, err := remoteTurnStartParamsForMode(c.threadParamsMode, root, state, threadID, request)
	if err != nil {
		return "", err
	}
	// Rust #60462: a Cloud question answer is admitted through the native
	// start-or-steer path so it reaches the running turn instead of waiting.
	if admitter, ok := c.transport.(cloudQuestionAnswerAdmitter); ok && usesCloudQuestionAnswerAdmission(c.threadParamsMode, request) {
		return admitCloudUserMessage(ctx, admitter, params)
	}
	// Marshal through the pointer so TurnStartParams can emit serviceTier:null
	// when a Cloud conversation clears its selected speed.
	id, err := c.sendRequest(ctx, appserver.MethodTurnStart, &params)
	if err != nil {
		return "", err
	}
	var response turn.TurnStartResponse
	if err := c.waitResponse(ctx, id, &response); err != nil {
		return "", err
	}
	turnID := strings.TrimSpace(response.Turn.ID)
	if turnID == "" {
		return "", errors.New("turn/start response did not include a turn id")
	}
	return turnID, nil
}

func (c *remoteAppServerTUIClient) readUntilTurnCompleted(ctx context.Context) error {
	for c != nil && !c.turnCompleted {
		if err := c.readOne(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (c *remoteAppServerTUIClient) sendRequest(ctx context.Context, method appserver.Method, params any) (int64, error) {
	if c == nil || c.transport == nil {
		return 0, errors.New("remote app-server transport is not connected")
	}
	c.nextRequestID++
	id := c.nextRequestID
	rawParams, err := encodeSearchMCPParams(c, params)
	if err != nil {
		return 0, err
	}
	request := appserver.Request{
		JSONRPC: "2.0",
		ID:      appserver.IntID(id),
		Method:  method,
		Params:  rawParams,
	}
	data, err := json.Marshal(&request)
	if err != nil {
		return 0, err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.transport.write(ctx, data); err != nil {
		return 0, err
	}
	return id, nil
}

// remoteRPCError carries the JSON-RPC error code and message returned by a
// remote app-server so callers can react to specific legacy-daemon failures
// (Rust #43279's single-directory cwd fallback).
type remoteRPCError struct {
	Code    int
	Message string
	Data    map[string]any
}

func (e *remoteRPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// JSONRPCErrorData lets callers retain structured app-server failures through
// the remote TUI request path (for example organizationMessageLoadFailed).
func (e *remoteRPCError) JSONRPCErrorData() map[string]any {
	if e == nil {
		return nil
	}
	return e.Data
}

func (c *remoteAppServerTUIClient) waitResponse(ctx context.Context, id int64, target any) error {
	want := fmt.Sprint(id)
	for {
		message, err := c.readRemoteMessage(ctx)
		if err != nil {
			return err
		}
		if len(message.ID) > 0 && strings.TrimSpace(message.Method) == "" {
			got, err := remoteRequestIDString(message.ID)
			if err != nil {
				return err
			}
			if got != want {
				continue
			}
			if message.Error != nil {
				return &remoteRPCError{
					Code:    message.Error.Code,
					Message: strings.TrimSpace(message.Error.Message),
					Data:    cloneAnyMapApp(message.Error.Data),
				}
			}
			if target != nil && len(message.Result) > 0 {
				if err := json.Unmarshal(message.Result, target); err != nil {
					return err
				}
			}
			return nil
		}
		if strings.TrimSpace(message.Method) != "" {
			if len(message.ID) > 0 {
				if remoteServerRequestWaitsForUser(message.Method) {
					go func(message remoteAppServerMessage) {
						_ = c.respondServerRequest(ctx, message)
					}(message)
				} else {
					_ = c.respondServerRequest(ctx, message)
				}
				continue
			}
			if err := c.handleNotification(message); err != nil {
				return err
			}
		}
	}
}

// remoteRequestSpec is one typed request in a batched app-server round trip.
type remoteRequestSpec struct {
	method appserver.Method
	params any
	target any
}

// remoteRequestOutcome records one batched request's reply.
type remoteRequestOutcome struct {
	// id is the JSON-RPC id used for the request; zero when the send failed.
	id int64
	// settled reports that a reply for this request arrived.
	settled bool
	err     error
}

// remoteSessionRequestBatch sends every request before reading any reply and
// then dispatches replies by id through one reader. Rust's app-server request
// handle multiplexes concurrent typed requests the same way; a second
// waitResponse on one connection would otherwise drop, and race on, the other
// request's reply.
func remoteSessionRequestBatch(ctx context.Context, client *remoteAppServerTUIClient, specs []remoteRequestSpec) []remoteRequestOutcome {
	outcomes := make([]remoteRequestOutcome, len(specs))
	if client == nil || client.transport == nil {
		err := errors.New("remote app-server transport is not connected")
		for i := range outcomes {
			outcomes[i].err = err
		}
		return outcomes
	}
	for i, spec := range specs {
		id, err := client.sendRequest(ctx, spec.method, spec.params)
		if err != nil {
			for j := i; j < len(outcomes); j++ {
				outcomes[j].err = err
			}
			return outcomes
		}
		outcomes[i].id = id
	}
	pending := len(specs)
	for pending > 0 {
		message, err := client.readRemoteMessage(ctx)
		if err != nil {
			for i := range outcomes {
				if !outcomes[i].settled {
					outcomes[i].err = err
				}
			}
			return outcomes
		}
		if len(message.ID) > 0 && strings.TrimSpace(message.Method) == "" {
			got, idErr := remoteRequestIDString(message.ID)
			if idErr != nil {
				continue
			}
			index := -1
			for i := range outcomes {
				if !outcomes[i].settled && fmt.Sprint(outcomes[i].id) == got {
					index = i
					break
				}
			}
			if index < 0 {
				continue
			}
			outcomes[index].settled = true
			pending--
			if message.Error != nil {
				outcomes[index].err = &remoteRPCError{
					Code:    message.Error.Code,
					Message: strings.TrimSpace(message.Error.Message),
					Data:    cloneAnyMapApp(message.Error.Data),
				}
				continue
			}
			if specs[index].target != nil && len(message.Result) > 0 {
				outcomes[index].err = json.Unmarshal(message.Result, specs[index].target)
			}
			continue
		}
		if strings.TrimSpace(message.Method) == "" {
			continue
		}
		if len(message.ID) > 0 {
			if remoteServerRequestWaitsForUser(message.Method) {
				go func(message remoteAppServerMessage) {
					_ = client.respondServerRequest(ctx, message)
				}(message)
			} else {
				_ = client.respondServerRequest(ctx, message)
			}
			continue
		}
		if err := client.handleNotification(message); err != nil {
			for i := range outcomes {
				if !outcomes[i].settled {
					outcomes[i].err = err
				}
			}
			return outcomes
		}
	}
	return outcomes
}

func (c *remoteAppServerTUIClient) readOne(ctx context.Context) error {
	message, err := c.readRemoteMessage(ctx)
	if err != nil {
		return err
	}
	if strings.TrimSpace(message.Method) == "" {
		if message.Error != nil {
			return errors.New(strings.TrimSpace(message.Error.Message))
		}
		return nil
	}
	if len(message.ID) > 0 {
		// A request waiting on a human must not stall the notification stream:
		// an approval addressed to an inactive thread stays unanswered until
		// that thread is selected (Rust #58720).
		if remoteServerRequestWaitsForUser(message.Method) {
			go func(message remoteAppServerMessage) {
				_ = c.respondServerRequest(ctx, message)
			}(message)
			return nil
		}
		return c.respondServerRequest(ctx, message)
	}
	return c.handleNotification(message)
}

// remoteServerRequestWaitsForUser reports the app-server requests whose answer
// comes from the operator rather than from the client itself.
func remoteServerRequestWaitsForUser(method string) bool {
	switch appserver.ServerRequestMethod(strings.TrimSpace(method)) {
	case appserver.ServerRequestCommandExecutionApproval,
		appserver.ServerRequestFileChangeApproval,
		appserver.ServerRequestPermissionsApproval,
		appserver.ServerRequestToolUserInput,
		appserver.ServerRequestMCPElicitation,
		appserver.ServerRequestApplyPatchApproval,
		appserver.ServerRequestExecCommandApproval:
		return true
	default:
		return false
	}
}

func (c *remoteAppServerTUIClient) readRemoteMessage(ctx context.Context) (remoteAppServerMessage, error) {
	var message remoteAppServerMessage
	if c == nil || c.transport == nil {
		return message, errors.New("remote app-server transport is not connected")
	}
	data, err := c.transport.read(ctx)
	if err != nil {
		return message, err
	}
	if err := json.Unmarshal(data, &message); err != nil {
		return message, err
	}
	return message, nil
}

func (c *remoteAppServerTUIClient) respondServerRequest(ctx context.Context, message remoteAppServerMessage) error {
	var id appserver.RequestID
	if err := json.Unmarshal(message.ID, &id); err != nil {
		return err
	}
	result, code, err := c.remoteServerRequestResult(ctx, appserver.ServerRequestMethod(strings.TrimSpace(message.Method)), message.Params, id.String())
	if err != nil {
		return c.writeJSON(ctx, appserver.ErrorResponse(id, code, err.Error(), nil))
	}
	return c.writeJSON(ctx, appserver.OK(id, result))
}

func (c *remoteAppServerTUIClient) remoteServerRequestResult(ctx context.Context, method appserver.ServerRequestMethod, params json.RawMessage, requestID string) (any, int, error) {
	switch method {
	case appserver.ServerRequestCommandExecutionApproval:
		var payload appserver.CommandExecutionRequestApprovalParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		c.sendSideParentRequestStatus(payload.ThreadID, codextea.SideParentStatusNeedsApproval)
		result, err := c.commandExecutionApproval(ctx, &payload, requestID)
		return result, -32603, err
	case appserver.ServerRequestFileChangeApproval:
		var payload appserver.FileChangeRequestApprovalParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		c.sendSideParentRequestStatus(payload.ThreadID, codextea.SideParentStatusNeedsApproval)
		result, err := c.fileChangeApproval(ctx, &payload, requestID)
		return result, -32603, err
	case appserver.ServerRequestPermissionsApproval:
		var payload appserver.PermissionsRequestApprovalParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		c.sendSideParentRequestStatus(payload.ThreadID, codextea.SideParentStatusNeedsApproval)
		result, err := c.permissionsApproval(ctx, &payload, requestID)
		return result, -32603, err
	case appserver.ServerRequestToolUserInput:
		var payload appserver.ToolRequestUserInputParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		c.sendSideParentRequestStatus(payload.ThreadID, codextea.SideParentStatusNeedsInput)
		result, err := c.toolUserInput(ctx, &payload, requestID)
		return result, -32603, err
	case appserver.ServerRequestMCPElicitation:
		var payload appserver.MCPElicitationRequestParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		c.sendSideParentRequestStatus(payload.ThreadID, codextea.SideParentStatusNeedsApproval)
		result, err := c.mcpElicitation(ctx, &payload, requestID)
		return result, -32603, err
	case appserver.ServerRequestDynamicToolCall:
		var payload appserver.DynamicToolCallParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		// Rust dynamic_tools::execute: the TUI serves its task-management
		// namespace for the app server that issued the call.
		template, err := c.remoteThreadStartParamsTemplate()
		if err != nil {
			return nil, -32000, err
		}
		result := ExecuteDynamicTool(ctx, c, payload, DynamicToolOptions{
			ThreadStartParams:                template,
			RegisterBackgroundThread:         c.registerDynamicToolThread,
			RegisterBackgroundThreadMetadata: c.registerDynamicToolThreadMetadata,
		})
		return result, 0, nil
	case appserver.ServerRequestChatGPTAuthTokensRefresh:
		var payload auth.ChatGPTAuthTokensRefreshParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		result, err := c.chatGPTAuthTokensRefresh(ctx, &payload)
		return result, -32603, err
	case appserver.ServerRequestAttestationGenerate:
		var payload appserver.AttestationGenerateParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		return nil, -32000, errors.New("Attestation generation is not available in TUI.")
	case appserver.ServerRequestApplyPatchApproval:
		var payload appserver.ApplyPatchApprovalParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		return nil, -32000, errors.New("Legacy patch approval requests are not available in TUI yet.")
	case appserver.ServerRequestExecCommandApproval:
		var payload appserver.ExecCommandApprovalParams
		if err := remoteDecodeServerRequestParams(params, &payload); err != nil {
			return nil, -32602, err
		}
		return nil, -32000, errors.New("Legacy command approval requests are not available in TUI yet.")
	default:
		return nil, -32000, fmt.Errorf("Unsupported app-server request: %s", method)
	}
}

// registerDynamicToolThread tells the TUI about a task a dynamic tool started or
// resumed, so the dashboard can track it (Rust
// AppEvent::DynamicToolThreadStarted).
func (c *remoteAppServerTUIClient) registerDynamicToolThread(threadID string, taskToolsAvailable bool) error {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return errors.New("background task requires a thread id")
	}
	c.send(codextea.DynamicToolThreadStartedMsg{ThreadID: threadID, TaskToolsAvailable: taskToolsAvailable})
	return nil
}

// registerDynamicToolThreadMetadata carries the lifecycle response's thread
// object so the dashboard can register it before a refresh completes.
func (c *remoteAppServerTUIClient) registerDynamicToolThreadMetadata(thread *appserver.Thread, taskToolsAvailable bool) error {
	if thread == nil || strings.TrimSpace(thread.ID) == "" {
		return errors.New("background task requires thread metadata")
	}
	c.send(codextea.DynamicToolThreadStartedMsg{
		ThreadID:           strings.TrimSpace(thread.ID),
		Thread:             thread,
		TaskToolsAvailable: taskToolsAvailable,
	})
	return nil
}

func (c *remoteAppServerTUIClient) chatGPTAuthTokensRefresh(ctx context.Context, params *auth.ChatGPTAuthTokensRefreshParams) (*appserver.ChatGPTAuthTokensRefreshResponse, error) {
	codexHome := auth.DefaultCodexHome()
	storeOptions := c.remoteAuthStoreOptions(codexHome)
	refreshed, err := auth.RefreshChatGPTTokens(ctx, &auth.RefreshChatGPTTokenOptions{
		CodexHome:    codexHome,
		AuthSnapshot: remoteLoadAuthSnapshot(codexHome, storeOptions),
		StoreOptions: storeOptions,
		// Rust #53991: the TUI refreshes on the app server's behalf after an
		// unauthorized response, so the request reports
		// `unauthorized_recovery` rather than the `forced` default.
		Reason: auth.RefreshReasonUnauthorizedRecovery,
	})
	if err != nil {
		return nil, err
	}
	accessToken := remoteAuthTokenString(refreshed, "access_token")
	accountID := auth.AccountIDFromAuthForRestrictions(refreshed)
	if strings.TrimSpace(accessToken) == "" || strings.TrimSpace(accountID) == "" {
		return nil, errors.New("refreshed ChatGPT auth omitted access token or account id")
	}
	return &appserver.ChatGPTAuthTokensRefreshResponse{
		AccessToken:      strings.TrimSpace(accessToken),
		ChatGPTAccountID: strings.TrimSpace(accountID),
		ChatGPTPlanType:  remoteChatGPTPlanType(refreshed),
	}, nil
}

func (c *remoteAppServerTUIClient) remoteAuthStoreOptions(codexHome string) *auth.StoreOptions {
	loaded, err := config.LoadEffectiveWithOptions(codexHome, interactiveKeymapLoadOptions(c.root))
	if err != nil || loaded == nil {
		return auth.StoreOptionsFromConfig("", false)
	}
	return auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
}

func remoteLoadAuthSnapshot(codexHome string, options *auth.StoreOptions) *auth.AuthDotJSON {
	loaded, err := auth.NewStoreWithOptions(codexHome, options).Load()
	if err != nil {
		return nil
	}
	return loaded
}

func remoteAuthTokenString(snapshot *auth.AuthDotJSON, keys ...string) string {
	if snapshot == nil {
		return ""
	}
	for _, key := range keys {
		if value, ok := snapshot.Tokens[key]; ok {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
		}
	}
	return ""
}

func remoteChatGPTPlanType(snapshot *auth.AuthDotJSON) *string {
	if snapshot == nil {
		return nil
	}
	for _, key := range []string{"plan_type", "chatgpt_plan_type", "planType", "chatgptPlanType"} {
		if value := remoteAuthTokenString(snapshot, key); value != "" {
			return &value
		}
	}
	if account := auth.AccountFromAuth(snapshot); account != nil && account.PlanType != "" && account.PlanType != auth.PlanUnknown {
		value := string(account.PlanType)
		return &value
	}
	for _, key := range []string{"access_token", "id_token"} {
		if claims := auth.ChatGPTClaimsFromJWT(remoteAuthTokenString(snapshot, key)); strings.TrimSpace(claims.PlanType) != "" {
			value := strings.TrimSpace(claims.PlanType)
			return &value
		}
	}
	return nil
}

func remoteDecodeServerRequestParams(params json.RawMessage, target any) error {
	if len(strings.TrimSpace(string(params))) == 0 {
		params = []byte("{}")
	}
	if err := json.Unmarshal(params, target); err != nil {
		return fmt.Errorf("invalid server request params: %w", err)
	}
	return nil
}

func (c *remoteAppServerTUIClient) commandExecutionApproval(ctx context.Context, params *appserver.CommandExecutionRequestApprovalParams, requestID string) (*appserver.CommandExecutionRequestApprovalResponse, error) {
	plainCommand := remoteCommandExecutionApprovalIsPlainCommand(params)
	sandboxRetry := remoteCommandExecutionApprovalIsSandboxRetry(params)
	message := codextea.ApprovalRequestMsg{
		Title:               "Run command?",
		Body:                remoteCommandExecutionApprovalBody(params),
		Command:             remoteCommandExecutionApprovalCommand(params),
		NotificationSubject: remoteCommandExecutionApprovalSubject(params),
		Options:             remoteCommandExecutionApprovalOptions(params),
		ThreadID:            strings.TrimSpace(params.ThreadID),
		ServerRequestID:     requestID,
		CallID:              strings.TrimSpace(params.ItemID),
		CommandApproval:     plainCommand && !sandboxRetry,
		SandboxDenialRetry:  sandboxRetry,
	}
	response, err := c.remoteApproval(ctx, message, requestID)
	if err != nil {
		return nil, err
	}
	decision := remoteCommandExecutionDecision(response, params)
	mapped := remoteCommandApprovalReviewDecision(decision)
	c.send(codextea.ApprovalDecisionMsg{
		ThreadID:           strings.TrimSpace(params.ThreadID),
		CallID:             firstNonEmptyLocal(strings.TrimSpace(response.CommandCallID), strings.TrimSpace(params.ItemID)),
		Command:            []string{remoteCommandExecutionApprovalCommand(params)},
		CommandDisplay:     remoteCommandExecutionApprovalCommand(params),
		Decision:           mapped,
		HasCommandRow:      response.HasCommandRow,
		SandboxDenialRetry: response.SandboxDenialRetry || sandboxRetry,
	})
	return &appserver.CommandExecutionRequestApprovalResponse{Decision: decision}, nil
}

func remoteCommandExecutionApprovalIsPlainCommand(params *appserver.CommandExecutionRequestApprovalParams) bool {
	if params == nil {
		return false
	}
	kind := params.Kind
	if strings.TrimSpace(string(kind)) == "" {
		kind = appserver.ExecApprovalKindCommand
	}
	return kind == appserver.ExecApprovalKindCommand &&
		params.NetworkApprovalContext == nil && params.ApprovalID == nil &&
		params.AdditionalPermissions == nil && params.Action == nil
}

func remoteCommandExecutionApprovalIsSandboxRetry(params *appserver.CommandExecutionRequestApprovalParams) bool {
	if params == nil {
		return false
	}
	if params.SandboxDenied {
		return true
	}
	return params.ApprovalID != nil && strings.HasPrefix(strings.TrimSpace(*params.ApprovalID), "sandbox-retry:")
}

func remoteCommandApprovalReviewDecision(decision any) historycell.ReviewDecision {
	name, _ := remoteApprovalDecisionEntry(decision)
	switch name {
	case string(appserver.CommandExecutionApprovalDecline):
		return historycell.ReviewDenied
	case string(appserver.CommandExecutionApprovalCancel):
		return historycell.ReviewAbort
	default:
		return historycell.ReviewApproved
	}
}

func (c *remoteAppServerTUIClient) fileChangeApproval(ctx context.Context, params *appserver.FileChangeRequestApprovalParams, requestID string) (*appserver.FileChangeRequestApprovalResponse, error) {
	response, err := c.remoteApproval(ctx, codextea.ApprovalRequestMsg{
		Title:           "Approve file changes?",
		Body:            remoteFileChangeApprovalBody(params),
		ThreadID:        strings.TrimSpace(params.ThreadID),
		ServerRequestID: requestID,
	}, requestID)
	if err != nil {
		return nil, err
	}
	return &appserver.FileChangeRequestApprovalResponse{Decision: remoteFileChangeDecision(response)}, nil
}

func (c *remoteAppServerTUIClient) applyPatchApproval(ctx context.Context, params *appserver.ApplyPatchApprovalParams, requestID string) (*appserver.ApplyPatchApprovalResponse, error) {
	response, err := c.remoteApproval(ctx, codextea.ApprovalRequestMsg{
		Title:           "Apply patch?",
		Body:            remoteApplyPatchApprovalBody(params),
		ThreadID:        strings.TrimSpace(params.ConversationID),
		ServerRequestID: requestID,
	}, requestID)
	if err != nil {
		return nil, err
	}
	return &appserver.ApplyPatchApprovalResponse{Decision: remoteReviewDecision(response)}, nil
}

func (c *remoteAppServerTUIClient) execCommandApproval(ctx context.Context, params *appserver.ExecCommandApprovalParams, requestID string) (*appserver.ExecCommandApprovalResponse, error) {
	response, err := c.remoteApproval(ctx, codextea.ApprovalRequestMsg{
		Title:           "Run command?",
		Body:            remoteExecCommandApprovalBody(params),
		Command:         strings.Join(params.Command, " "),
		ThreadID:        strings.TrimSpace(params.ConversationID),
		ServerRequestID: requestID,
	}, requestID)
	if err != nil {
		return nil, err
	}
	return &appserver.ExecCommandApprovalResponse{Decision: remoteReviewDecision(response)}, nil
}

func (c *remoteAppServerTUIClient) permissionsApproval(ctx context.Context, params *appserver.PermissionsRequestApprovalParams, requestID string) (*appserver.PermissionsRequestApprovalResponse, error) {
	response, err := c.remoteApproval(ctx, codextea.ApprovalRequestMsg{
		Title:           "Grant permissions?",
		Body:            remotePermissionsApprovalBody(params),
		ThreadID:        strings.TrimSpace(params.ThreadID),
		ServerRequestID: requestID,
	}, requestID)
	if err != nil {
		return nil, err
	}
	scope := appserver.PermissionGrantScopeTurn
	permissions := &appserver.GrantedPermissionProfile{}
	if !response.Cancelled && response.OptionID != "deny" {
		permissions = remoteGrantedPermissionProfile(params.Permissions)
		if response.OptionID == "allow_session" {
			scope = appserver.PermissionGrantScopeSession
		}
	}
	return &appserver.PermissionsRequestApprovalResponse{
		Permissions: permissions,
		Scope:       scope,
	}, nil
}

func (c *remoteAppServerTUIClient) toolUserInput(ctx context.Context, params *appserver.ToolRequestUserInputParams, requestID string) (*appserver.ToolRequestUserInputResponse, error) {
	questions := remoteUserInputQuestions(params)
	if c == nil || c.brokers.userInput == nil || c.messages == nil {
		return remoteEmptyUserInputResponse(questions), nil
	}
	id, responses := c.brokers.userInput.registerRequest()
	c.send(codextea.RequestUserInputMsg{
		ID:               id,
		ServerRequestID:  requestID,
		Questions:        questions,
		AutoResolutionMS: remoteAutoResolutionMS(params),
	})
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case response := <-responses:
		return remoteUserInputResponse(questions, response), nil
	case <-ctx.Done():
		c.brokers.userInput.forgetRequest(id)
		return nil, ctx.Err()
	}
}

func (c *remoteAppServerTUIClient) mcpElicitation(ctx context.Context, params *appserver.MCPElicitationRequestParams, serverRequestID string) (*appserver.MCPElicitationRequestResponse, error) {
	if params == nil {
		params = &appserver.MCPElicitationRequestParams{}
	}
	if c == nil || c.brokers.elicitation == nil || c.messages == nil {
		return &appserver.MCPElicitationRequestResponse{Action: appserver.MCPElicitationActionCancel}, nil
	}
	serverName := remoteMCPServerName(params)
	requestID := remoteMCPElicitationID(params)
	id, responses, entry, err := c.brokers.elicitation.registerRequest(func(message bubbletea.Msg) { c.send(message) }, serverName, requestID)
	if err != nil {
		return nil, err
	}
	turnID := ""
	if params != nil && params.TurnID != nil {
		turnID = strings.TrimSpace(*params.TurnID)
	}
	c.send(codextea.ElicitationRequestMsg{
		ID:              id,
		ServerRequestID: serverRequestID,
		ServerName:      serverName,
		RequestID:       requestID,
		ThreadID:        strings.TrimSpace(params.ThreadID),
		TurnID:          turnID,
		Title:           strings.TrimSpace(params.Title),
		Mode:            strings.TrimSpace(params.Mode),
		Description:     strings.TrimSpace(params.Description),
		Challenge:       strings.TrimSpace(params.Challenge),
		Message:         strings.TrimSpace(params.Message),
		URL:             strings.TrimSpace(params.URL),
		RequestedSchema: remoteMCPSchema(params),
		Meta:            interactiveMCPMetaMap(params.Meta),
	})
	if !c.brokers.elicitation.markPublished(id, entry) {
		return nil, ErrInteractiveElicitationAbandoned
	}
	if remoteMCPElicitationUserVerification(params) {
		// Rust #43708: keep the approved parameters apart from the view so the
		// resolution path never signs a redrawn prompt.
		c.userVerification.NoteRequest(serverName, requestID, UserVerificationParams{
			Title:       strings.TrimSpace(params.Title),
			Description: strings.TrimSpace(params.Description),
			Challenge:   strings.TrimSpace(params.Challenge),
		})
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case response := <-responses:
		if remoteMCPElicitationUserVerification(params) && response.Elicitation != nil &&
			remoteMCPAction(response.Elicitation.Action) == appserver.MCPElicitationActionAccept {
			attempt, started := c.userVerification.Begin(serverName, requestID)
			if !started {
				// A request may only ever run one verification. Rust #43708
				// refuses the duplicate instead of signing twice.
				return &appserver.MCPElicitationRequestResponse{
					Action: appserver.MCPElicitationActionCancel,
					Meta:   mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonInterrupted),
				}, nil
			}
			proof, err := c.verifyUserVerification(ctx, params)
			if err != nil {
				c.userVerification.Remove(serverName, requestID)
				reason := mcp.UserVerificationReasonServiceError
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					reason = mcp.UserVerificationReasonInterrupted
				} else {
					reason = userVerificationFailureReason(verificationFailure(err))
				}
				return &appserver.MCPElicitationRequestResponse{
					Action: appserver.MCPElicitationActionCancel,
					Meta:   mcp.UserVerificationReasonMeta(reason),
				}, nil
			}
			if !c.userVerification.IsPending(serverName, requestID, attempt.ID) {
				// The prompt was resolved, cancelled, or dropped while the
				// verifier ran, so its proof is stale (Rust #43708).
				return &appserver.MCPElicitationRequestResponse{
					Action: appserver.MCPElicitationActionCancel,
					Meta:   mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonInterrupted),
				}, nil
			}
			c.userVerification.Remove(serverName, requestID)
			return &appserver.MCPElicitationRequestResponse{
				Action: appserver.MCPElicitationActionAccept,
				Content: map[string]any{
					"credentialId": proof.CredentialID,
					"signature":    proof.Signature,
				},
			}, nil
		}
		c.userVerification.Remove(serverName, requestID)
		return remoteMCPElicitationResponse(response, mcpElicitationToolApproval(params.Meta), remoteMCPElicitationUserVerification(params)), nil
	case <-entry.abandoned:
		c.userVerification.Remove(serverName, requestID)
		return nil, ErrInteractiveElicitationAbandoned
	case <-ctx.Done():
		// The waiter is dropped: abandon the published prompt exactly once so
		// the TUI stops offering an answer that can no longer be delivered
		// (Rust #51611).
		c.brokers.elicitation.abandon(id)
		c.userVerification.Remove(serverName, requestID)
		return nil, ctx.Err()
	}
}

func (c *remoteAppServerTUIClient) verifyUserVerification(ctx context.Context, params *appserver.MCPElicitationRequestParams) (appserver.UserVerificationProof, error) {
	if params == nil {
		return appserver.UserVerificationProof{}, errors.New("user verification request is unavailable")
	}
	var response appserver.UserVerificationVerifyResponse
	if err := remoteSessionRequest(ctx, c, appserver.MethodUserVerificationVerify, appserver.UserVerificationVerifyParams{
		Challenge:   strings.TrimSpace(params.Challenge),
		Title:       strings.TrimSpace(params.Title),
		Description: strings.TrimSpace(params.Description),
	}, &response); err != nil {
		return appserver.UserVerificationProof{}, err
	}
	return response.Proof, nil
}

func (c *remoteAppServerTUIClient) remoteApproval(ctx context.Context, message codextea.ApprovalRequestMsg, requestID string) (codextea.ModalResponse, error) {
	if c == nil || c.brokers.approval == nil || c.messages == nil {
		return codextea.ModalResponse{Kind: codextea.ModalKindApproval, Cancelled: true}, nil
	}
	id, responses := c.brokers.approval.registerRequest()
	message.ID = id
	message.ServerRequestID = requestID
	c.send(message)
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case response := <-responses:
		return response, nil
	case <-c.done():
		c.brokers.approval.forgetRequest(id)
		return codextea.ModalResponse{}, errors.New("app-server connection closed before the approval was answered")
	case <-ctx.Done():
		c.brokers.approval.forgetRequest(id)
		return codextea.ModalResponse{}, ctx.Err()
	}
}

func (c *remoteAppServerTUIClient) writeJSON(ctx context.Context, value any) error {
	if c == nil || c.transport == nil {
		return errors.New("remote app-server transport is not connected")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.transport.write(ctx, data)
}

func remoteCommandExecutionApprovalBody(params *appserver.CommandExecutionRequestApprovalParams) string {
	if params == nil {
		return "Command requested approval."
	}
	var lines []string
	lines = remoteAppendPtrLine(lines, "Message", params.UserApprovalMessage)
	lines = remoteAppendPtrLine(lines, "Reason", params.Reason)
	lines = remoteAppendPtrLine(lines, "Working directory", params.CWD)
	lines = remoteAppendPtrLine(lines, "Suggested profile", params.SuggestedProfile)
	if params.SandboxDenied {
		lines = append(lines, "Sandbox denied: true")
	}
	lines = remoteAppendJSONLine(lines, "Exec policy amendment", params.ProposedExecPolicyAmendment)
	lines = remoteAppendJSONLine(lines, "Network policy amendments", params.ProposedNetworkPolicyAmendments)
	if len(params.CommandActions) > 0 {
		lines = remoteAppendJSONLine(lines, "Command actions", params.CommandActions)
	}
	lines = remoteAppendJSONLine(lines, "Action", params.Action)
	if len(lines) == 0 {
		return "Command requested approval."
	}
	return strings.Join(lines, "\n")
}

// remoteCommandExecutionApprovalSubject mirrors Rust #59256: terminal input
// and network approvals describe the subject instead of a raw command.
func remoteCommandExecutionApprovalSubject(params *appserver.CommandExecutionRequestApprovalParams) string {
	if params == nil {
		return ""
	}
	if params.Kind == appserver.ExecApprovalKindWriteStdin {
		return "send terminal input"
	}
	if host := networkApprovalHost(params.NetworkApprovalContext); host != "" {
		return "network access to " + host
	}
	return remoteCommandExecutionApprovalCommand(params)
}

func networkApprovalHost(context any) string {
	object, ok := context.(map[string]any)
	if !ok || object == nil {
		return ""
	}
	host, _ := object["host"].(string)
	return strings.TrimSpace(host)
}

func remoteCommandExecutionApprovalCommand(params *appserver.CommandExecutionRequestApprovalParams) string {
	if params == nil {
		return ""
	}
	if params.Command != nil && strings.TrimSpace(*params.Command) != "" {
		return strings.TrimSpace(*params.Command)
	}
	if len(params.CommandActions) > 0 {
		return remoteJSON(params.CommandActions)
	}
	return remoteJSON(params.Action)
}

func remoteCommandExecutionApprovalOptions(params *appserver.CommandExecutionRequestApprovalParams) []codextea.ModalOption {
	if params == nil {
		return nil
	}
	if decisions := params.AvailableDecisions; len(decisions) > 0 {
		options := make([]codextea.ModalOption, 0, len(decisions))
		for _, decision := range decisions {
			if option, ok := remoteCommandExecutionApprovalOption(decision, params); ok {
				options = append(options, option)
			}
		}
		if len(options) > 0 {
			return options
		}
	}
	return remoteDefaultCommandExecutionApprovalOptions(params)
}

// remoteCommandExecutionApprovalOption maps one app-server decision onto the
// bottom-pane row Rust's ApprovalOverlay would build for it.
func remoteCommandExecutionApprovalOption(raw any, params *appserver.CommandExecutionRequestApprovalParams) (codextea.ModalOption, bool) {
	decision, payload := remoteApprovalDecisionEntry(raw)
	network := params != nil && params.NetworkApprovalContext != nil
	switch decision {
	case string(appserver.CommandExecutionApprovalAccept):
		label := "Yes, proceed"
		if network {
			label = "Yes, just this once"
		}
		return codextea.ModalOption{ID: "allow_once", Label: label, Shortcut: "y"}, true
	case string(appserver.CommandExecutionApprovalAcceptForSession):
		label := "Yes, and don't ask again for this command in this session"
		if network {
			label = "Yes, and allow this host for this conversation"
		} else if params != nil && params.AdditionalPermissions != nil {
			label = "Yes, and allow these permissions for this session"
		}
		return codextea.ModalOption{ID: "allow_session", Label: label, Shortcut: "a"}, true
	case string(appserver.CommandExecutionApprovalAcceptWithExecpolicyAmendment):
		prefix := remoteExecPolicyAmendmentCommand(payload)
		if len(prefix) == 0 {
			prefix = remoteCommandExecutionApprovalPrefix(params)
		}
		if len(prefix) == 0 || strings.ContainsAny(strings.Join(prefix, " "), "\r\n") {
			return codextea.ModalOption{}, false
		}
		return codextea.ModalOption{ID: "allow_prefix", Label: commandApprovalPrefixLabel(prefix), Shortcut: "p"}, true
	case string(appserver.CommandExecutionApprovalApplyNetworkPolicyAmendment):
		action := remoteNetworkPolicyAction(payload)
		if action == string(appserver.NetworkPolicyRuleAllow) {
			return codextea.ModalOption{ID: "allow_network", Label: "Yes, and allow this host in the future", Shortcut: "p"}, true
		}
		if action == string(appserver.NetworkPolicyRuleDeny) {
			return codextea.ModalOption{ID: "deny_network", Label: "No, and block this host in the future", Shortcut: "d"}, true
		}
		return codextea.ModalOption{}, false
	case string(appserver.CommandExecutionApprovalDecline):
		return codextea.ModalOption{ID: "deny", Label: "No, continue without running it", Shortcut: "d", DisplayShortcut: "esc"}, true
	case string(appserver.CommandExecutionApprovalCancel):
		return codextea.ModalOption{ID: "cancel", Label: "No, and tell Codex what to do differently", Shortcut: "d", DisplayShortcut: "esc"}, true
	default:
		return codextea.ModalOption{}, false
	}
}

// remoteDefaultCommandExecutionApprovalOptions is the legacy fallback when a
// server omits availableDecisions. It mirrors Rust's
// default_available_decisions: network approvals offer a host rule, additional
// permissions stay one-time, and command approvals offer the prefix rule when
// the server proposed one.
func remoteDefaultCommandExecutionApprovalOptions(params *appserver.CommandExecutionRequestApprovalParams) []codextea.ModalOption {
	network := params != nil && params.NetworkApprovalContext != nil
	acceptLabel := "Yes, proceed"
	if network {
		acceptLabel = "Yes, just this once"
	}
	options := []codextea.ModalOption{{ID: "allow_once", Label: acceptLabel, Shortcut: "y"}}
	if network {
		options = append(options, codextea.ModalOption{
			ID:       "allow_session",
			Label:    "Yes, and allow this host for this conversation",
			Shortcut: "a",
		})
		if action := remoteNetworkPolicyAction(map[string]any{"network_policy_amendment": remoteFirstNetworkAmendment(params, string(appserver.NetworkPolicyRuleAllow))}); action != "" {
			options = append(options, codextea.ModalOption{
				ID:       "allow_network",
				Label:    "Yes, and allow this host in the future",
				Shortcut: "p",
			})
		}
	} else if params != nil && params.AdditionalPermissions == nil {
		if prefix := remoteCommandExecutionApprovalPrefix(params); len(prefix) > 0 && !strings.ContainsAny(strings.Join(prefix, " "), "\r\n") {
			options = append(options, codextea.ModalOption{
				ID:       "allow_prefix",
				Label:    commandApprovalPrefixLabel(prefix),
				Shortcut: "p",
			})
		}
	}
	return append(options, codextea.ModalOption{
		ID:              "cancel",
		Label:           "No, and tell Codex what to do differently",
		Shortcut:        "d",
		DisplayShortcut: "esc",
	})
}

func remoteCommandExecutionApprovalPrefix(params *appserver.CommandExecutionRequestApprovalParams) []string {
	if params == nil {
		return nil
	}
	if prefix := remoteExecPolicyAmendmentCommand(params.ProposedExecPolicyAmendment); len(prefix) > 0 {
		return prefix
	}
	for _, decision := range params.AvailableDecisions {
		name, payload := remoteApprovalDecisionEntry(decision)
		if name == string(appserver.CommandExecutionApprovalAcceptWithExecpolicyAmendment) {
			if prefix := remoteExecPolicyAmendmentCommand(payload); len(prefix) > 0 {
				return prefix
			}
		}
	}
	return nil
}

func remoteExecPolicyAmendmentCommand(value any) []string {
	if value == nil {
		return nil
	}
	if prefix := stringSliceFromAny(value); len(prefix) > 0 {
		return prefix
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{"command", "execpolicy_amendment", "execpolicyAmendment", "prefix_rule", "prefixRule"} {
		if nested, ok := object[key]; ok {
			if prefix := remoteExecPolicyAmendmentCommand(nested); len(prefix) > 0 {
				return prefix
			}
		}
	}
	return nil
}

func remoteApprovalDecisionEntry(value any) (string, any) {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed), nil
	case appserver.CommandExecutionApprovalDecision:
		return strings.TrimSpace(string(typed)), nil
	case appserver.FileChangeApprovalDecision:
		return strings.TrimSpace(string(typed)), nil
	case appserver.ReviewDecision:
		return strings.TrimSpace(string(typed)), nil
	case map[string]any:
		if len(typed) == 1 {
			for name, payload := range typed {
				return strings.TrimSpace(name), payload
			}
		}
		for _, key := range []string{"type", "decision"} {
			if name, ok := typed[key].(string); ok {
				return strings.TrimSpace(name), typed
			}
		}
	}
	return "", nil
}

func remoteNetworkPolicyAction(value any) string {
	object, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	amendment := object["network_policy_amendment"]
	if amendment == nil {
		amendment = object["networkPolicyAmendment"]
	}
	if amendmentMap, ok := amendment.(map[string]any); ok {
		if action := strings.TrimSpace(stringFromAny(amendmentMap["action"])); action != "" {
			return action
		}
	}
	return strings.TrimSpace(stringFromAny(object["action"]))
}

func remoteFirstNetworkAmendment(params *appserver.CommandExecutionRequestApprovalParams, action string) map[string]any {
	if params == nil {
		return nil
	}
	for _, amendment := range params.ProposedNetworkPolicyAmendments {
		if strings.TrimSpace(stringFromAny(amendment["action"])) == action {
			cloned := make(map[string]any, len(amendment))
			for key, value := range amendment {
				cloned[key] = value
			}
			return cloned
		}
	}
	return nil
}

func remoteFileChangeApprovalBody(params *appserver.FileChangeRequestApprovalParams) string {
	if params == nil {
		return "File changes requested approval."
	}
	var lines []string
	lines = remoteAppendPtrLine(lines, "Reason", params.Reason)
	lines = remoteAppendPtrLine(lines, "Grant root", params.GrantRoot)
	if len(lines) == 0 {
		return "File changes requested approval."
	}
	return strings.Join(lines, "\n")
}

func remoteApplyPatchApprovalBody(params *appserver.ApplyPatchApprovalParams) string {
	if params == nil {
		return "Patch requested approval."
	}
	var lines []string
	lines = remoteAppendPtrLine(lines, "Reason", params.Reason)
	lines = remoteAppendPtrLine(lines, "Grant root", params.GrantRoot)
	lines = remoteAppendJSONLine(lines, "File changes", params.FileChanges)
	if len(lines) == 0 {
		return "Patch requested approval."
	}
	return strings.Join(lines, "\n")
}

func remoteExecCommandApprovalBody(params *appserver.ExecCommandApprovalParams) string {
	if params == nil {
		return "Command requested approval."
	}
	var lines []string
	lines = remoteAppendPtrLine(lines, "Reason", params.Reason)
	if strings.TrimSpace(params.CWD) != "" {
		lines = append(lines, "Working directory: "+strings.TrimSpace(params.CWD))
	}
	lines = remoteAppendJSONLine(lines, "Parsed command", params.ParsedCmd)
	if len(lines) == 0 {
		return "Command requested approval."
	}
	return strings.Join(lines, "\n")
}

func remotePermissionsApprovalBody(params *appserver.PermissionsRequestApprovalParams) string {
	if params == nil {
		return "Permissions requested approval."
	}
	var lines []string
	lines = remoteAppendPtrLine(lines, "Reason", params.Reason)
	if strings.TrimSpace(params.CWD) != "" {
		lines = append(lines, "Working directory: "+strings.TrimSpace(params.CWD))
	}
	lines = remoteAppendJSONLine(lines, "Permissions", params.Permissions)
	if len(lines) == 0 {
		return "Permissions requested approval."
	}
	return strings.Join(lines, "\n")
}

func remoteAppendPtrLine(lines []string, label string, value *string) []string {
	if value == nil || strings.TrimSpace(*value) == "" {
		return lines
	}
	return append(lines, label+": "+strings.TrimSpace(*value))
}

func remoteAppendJSONLine(lines []string, label string, value any) []string {
	text := remoteJSON(value)
	if text == "" || text == "null" || text == "{}" || text == "[]" {
		return lines
	}
	return append(lines, label+": "+text)
}

func remoteJSON(value any) string {
	if value == nil {
		return ""
	}
	data, err := json.Marshal(value)
	if err != nil {
		return strings.TrimSpace(fmt.Sprint(value))
	}
	return strings.TrimSpace(string(data))
}

func remoteCommandExecutionDecision(response codextea.ModalResponse, params *appserver.CommandExecutionRequestApprovalParams) any {
	if response.Cancelled {
		return appserver.CommandExecutionApprovalCancel
	}
	switch response.OptionID {
	case "allow_once":
		return appserver.CommandExecutionApprovalAccept
	case "allow_session":
		return appserver.CommandExecutionApprovalAcceptForSession
	case "allow_prefix":
		prefix := remoteCommandExecutionApprovalPrefix(params)
		if len(prefix) == 0 {
			return appserver.CommandExecutionApprovalDecline
		}
		return map[string]any{
			string(appserver.CommandExecutionApprovalAcceptWithExecpolicyAmendment): map[string]any{
				"execpolicy_amendment": prefix,
			},
		}
	case "allow_network":
		if amendment := remoteFirstNetworkAmendment(params, string(appserver.NetworkPolicyRuleAllow)); amendment != nil {
			return map[string]any{
				string(appserver.CommandExecutionApprovalApplyNetworkPolicyAmendment): map[string]any{
					"network_policy_amendment": amendment,
				},
			}
		}
		return appserver.CommandExecutionApprovalDecline
	case "deny_network":
		if amendment := remoteFirstNetworkAmendment(params, string(appserver.NetworkPolicyRuleDeny)); amendment != nil {
			return map[string]any{
				string(appserver.CommandExecutionApprovalApplyNetworkPolicyAmendment): map[string]any{
					"network_policy_amendment": amendment,
				},
			}
		}
		return appserver.CommandExecutionApprovalDecline
	case "deny":
		return appserver.CommandExecutionApprovalDecline
	case "cancel":
		return appserver.CommandExecutionApprovalCancel
	default:
		return appserver.CommandExecutionApprovalDecline
	}
}

func remoteFileChangeDecision(response codextea.ModalResponse) appserver.FileChangeApprovalDecision {
	if response.Cancelled {
		return appserver.FileChangeApprovalCancel
	}
	switch response.OptionID {
	case "allow_once":
		return appserver.FileChangeApprovalAccept
	case "allow_session":
		return appserver.FileChangeApprovalAcceptForSession
	default:
		return appserver.FileChangeApprovalDecline
	}
}

func remoteReviewDecision(response codextea.ModalResponse) appserver.ReviewDecision {
	if response.Cancelled {
		return appserver.ReviewDecisionAbort
	}
	switch response.OptionID {
	case "allow_once":
		return appserver.ReviewDecisionApproved
	case "allow_session":
		return appserver.ReviewDecisionApprovedForSession
	default:
		return appserver.ReviewDecisionDenied
	}
}

func remoteUserInputQuestions(params *appserver.ToolRequestUserInputParams) []codextui.RequestUserInputQuestion {
	if params == nil {
		return nil
	}
	questions := append([]appserver.ToolRequestUserInputQuestion(nil), params.Questions...)
	if len(questions) == 0 && (strings.TrimSpace(params.Question.ID) != "" || strings.TrimSpace(params.Question.Question) != "" || strings.TrimSpace(params.Question.Prompt) != "") {
		questions = []appserver.ToolRequestUserInputQuestion{params.Question}
	}
	out := make([]codextui.RequestUserInputQuestion, 0, len(questions))
	for _, question := range questions {
		choices := make([]codextui.RequestUserInputChoice, 0, len(question.Options))
		for _, option := range question.Options {
			choices = append(choices, codextui.RequestUserInputChoice{
				Label:       option.Label,
				Description: option.Description,
			})
		}
		text := strings.TrimSpace(question.Question)
		if text == "" {
			text = strings.TrimSpace(question.Prompt)
		}
		out = append(out, codextui.RequestUserInputQuestion{
			Header:   question.Header,
			ID:       question.ID,
			Question: text,
			IsOther:  question.IsOther,
			IsSecret: question.IsSecret,
			Options:  choices,
		})
	}
	return out
}

func remoteAutoResolutionMS(params *appserver.ToolRequestUserInputParams) *int {
	if params == nil {
		return nil
	}
	if params.AutoResolutionMS != nil {
		value := int(*params.AutoResolutionMS)
		return &value
	}
	if params.Timeout != nil {
		value := int(*params.Timeout)
		return &value
	}
	return nil
}

func remoteEmptyUserInputResponse(questions []codextui.RequestUserInputQuestion) *appserver.ToolRequestUserInputResponse {
	answers := make(map[string]appserver.ToolRequestUserInputAnswer, len(questions))
	for _, question := range questions {
		if strings.TrimSpace(question.ID) != "" {
			answers[strings.TrimSpace(question.ID)] = appserver.ToolRequestUserInputAnswer{Answers: []string{}}
		}
	}
	return &appserver.ToolRequestUserInputResponse{Answers: answers}
}

func remoteUserInputResponse(questions []codextui.RequestUserInputQuestion, response codextea.ModalResponse) *appserver.ToolRequestUserInputResponse {
	if response.Cancelled || response.UserInput == nil {
		return remoteEmptyUserInputResponse(questions)
	}
	answers := make(map[string]appserver.ToolRequestUserInputAnswer, len(questions))
	for _, question := range questions {
		id := strings.TrimSpace(question.ID)
		if id == "" {
			continue
		}
		values := append([]string(nil), response.UserInput.AnswerLists[id]...)
		if len(values) == 0 {
			if value := strings.TrimSpace(response.UserInput.Answers[id]); value != "" {
				values = append(values, value)
			}
		}
		answers[id] = appserver.ToolRequestUserInputAnswer{Answers: values}
	}
	for id, values := range response.UserInput.AnswerLists {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := answers[id]; !ok {
			answers[id] = appserver.ToolRequestUserInputAnswer{Answers: append([]string(nil), values...)}
		}
	}
	for id, value := range response.UserInput.Answers {
		id = strings.TrimSpace(id)
		value = strings.TrimSpace(value)
		if id == "" || value == "" {
			continue
		}
		if _, ok := answers[id]; !ok {
			answers[id] = appserver.ToolRequestUserInputAnswer{Answers: []string{value}}
		}
	}
	return &appserver.ToolRequestUserInputResponse{Answers: answers}
}

func remoteMCPServerName(params *appserver.MCPElicitationRequestParams) string {
	if params == nil {
		return ""
	}
	if strings.TrimSpace(params.ServerName) != "" {
		return strings.TrimSpace(params.ServerName)
	}
	return strings.TrimSpace(params.Server)
}

func remoteMCPElicitationID(params *appserver.MCPElicitationRequestParams) string {
	if params == nil {
		return ""
	}
	return strings.TrimSpace(params.ElicitationID)
}

func remoteMCPSchema(params *appserver.MCPElicitationRequestParams) any {
	if params == nil {
		return nil
	}
	if params.RequestedSchema != nil {
		return params.RequestedSchema
	}
	return params.Schema
}

func remoteMCPElicitationResponse(response codextea.ModalResponse, toolApproval bool, userVerification bool) *appserver.MCPElicitationRequestResponse {
	if response.Cancelled || response.Elicitation == nil {
		cancelled := &appserver.MCPElicitationRequestResponse{Action: appserver.MCPElicitationActionCancel}
		if userVerification {
			cancelled.Meta = mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonUserCancelled)
		} else if toolApproval {
			cancelled.Meta = mcpUserCancellationMeta()
		}
		return cancelled
	}
	result := &appserver.MCPElicitationRequestResponse{
		Action:  remoteMCPAction(response.Elicitation.Action),
		Content: cloneAnyMapApp(response.Elicitation.Content),
	}
	if userVerification {
		if result.Action == appserver.MCPElicitationActionDecline {
			result.Content = nil
			result.Meta = mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonUserDeclined)
		} else if result.Action == appserver.MCPElicitationActionCancel {
			result.Content = nil
			result.Meta = mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonUserCancelled)
		}
	} else if persist := strings.TrimSpace(response.Elicitation.Persist); persist != "" {
		result.Meta = map[string]any{"persist": persist}
	} else if toolApproval && result.Action == appserver.MCPElicitationActionCancel {
		result.Meta = mcpUserCancellationMeta()
	}
	return result
}

func remoteMCPElicitationUserVerification(params *appserver.MCPElicitationRequestParams) bool {
	return params != nil && strings.TrimSpace(params.Mode) == "openai/userVerification"
}

func remoteMCPAction(action string) appserver.MCPElicitationAction {
	switch strings.TrimSpace(action) {
	case string(appserver.MCPElicitationActionAccept):
		return appserver.MCPElicitationActionAccept
	case string(appserver.MCPElicitationActionDecline):
		return appserver.MCPElicitationActionDecline
	default:
		return appserver.MCPElicitationActionCancel
	}
}

func remoteGrantedPermissionProfile(values map[string]any) *appserver.GrantedPermissionProfile {
	profile := &appserver.GrantedPermissionProfile{}
	if values == nil {
		return profile
	}
	if network := remoteNetworkPermissions(values["network"]); network != nil {
		profile.Network = network
	}
	if fileSystem := remoteFileSystemPermissions(values["fileSystem"]); fileSystem != nil {
		profile.FileSystem = fileSystem
	} else if fileSystem := remoteFileSystemPermissions(values); fileSystem != nil {
		profile.FileSystem = fileSystem
	}
	return profile
}

func remoteNetworkPermissions(value any) *appserver.AdditionalNetworkPermissions {
	switch typed := value.(type) {
	case bool:
		enabled := typed
		return &appserver.AdditionalNetworkPermissions{Enabled: &enabled}
	case map[string]any:
		if enabled, ok := remoteBool(typed["enabled"]); ok {
			return &appserver.AdditionalNetworkPermissions{Enabled: &enabled}
		}
	}
	return nil
}

func remoteFileSystemPermissions(value any) *appserver.AdditionalFileSystemPermissions {
	typed, ok := value.(map[string]any)
	if !ok || typed == nil {
		return nil
	}
	read := remoteStringSlice(typed["read"])
	write := remoteStringSlice(typed["write"])
	entries := remoteAnySlice(typed["entries"])
	depth := remoteUint32Ptr(typed["globScanMaxDepth"])
	if len(read) == 0 && len(write) == 0 && len(entries) == 0 && depth == nil {
		return nil
	}
	return &appserver.AdditionalFileSystemPermissions{
		Read:             read,
		Write:            write,
		Entries:          entries,
		GlobScanMaxDepth: depth,
	}
}

func remoteBool(value any) (bool, bool) {
	switch typed := value.(type) {
	case bool:
		return typed, true
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

func remoteStringSlice(value any) []string {
	switch typed := value.(type) {
	case []string:
		out := make([]string, 0, len(typed))
		for _, value := range typed {
			if value = strings.TrimSpace(value); value != "" {
				out = append(out, value)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(typed))
		for _, value := range typed {
			if text := strings.TrimSpace(fmt.Sprint(value)); text != "" && text != "<nil>" {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

func remoteAnySlice(value any) []any {
	switch typed := value.(type) {
	case []any:
		return append([]any(nil), typed...)
	case []map[string]any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, item)
		}
		return out
	default:
		return nil
	}
}

func remoteUint32Ptr(value any) *uint32 {
	switch typed := value.(type) {
	case nil:
		return nil
	case uint32:
		value := typed
		return &value
	case int:
		if typed < 0 {
			return nil
		}
		value := uint32(typed)
		return &value
	case int64:
		if typed < 0 {
			return nil
		}
		value := uint32(typed)
		return &value
	case float64:
		if typed < 0 {
			return nil
		}
		value := uint32(typed)
		return &value
	case json.Number:
		parsed, err := strconv.ParseUint(typed.String(), 10, 32)
		if err != nil {
			return nil
		}
		value := uint32(parsed)
		return &value
	case string:
		parsed, err := strconv.ParseUint(strings.TrimSpace(typed), 10, 32)
		if err != nil {
			return nil
		}
		value := uint32(parsed)
		return &value
	default:
		return nil
	}
}

func (c *remoteAppServerTUIClient) rememberHostProject(project *cloudclient.ProjectEnvironment) {
	if c == nil || project == nil {
		return
	}
	cloned := *project
	cloned.OriginURLs = append([]string(nil), project.OriginURLs...)
	c.hostProjectMu.Lock()
	c.hostProject = &cloned
	c.hostProjectMu.Unlock()
}

func (c *remoteAppServerTUIClient) rememberedHostProject() *cloudclient.ProjectEnvironment {
	if c == nil {
		return nil
	}
	c.hostProjectMu.Lock()
	defer c.hostProjectMu.Unlock()
	if c.hostProject == nil {
		return nil
	}
	cloned := *c.hostProject
	cloned.OriginURLs = append([]string(nil), c.hostProject.OriginURLs...)
	return &cloned
}

// Side starts emit a handful of MCP startup statuses per thread; a thread this
// connection never opens must not grow the parked queue without bound.
const (
	deferredMCPStatusThreads   = 16
	deferredMCPStatusPerThread = 16
)

// deferMCPStartupStatus parks one MCP startup status for a thread this
// connection does not display yet. The buffer is deliberately small: a side
// start emits a handful of statuses, and a thread this connection never opens
// must not grow the queue without bound.
func (c *remoteAppServerTUIClient) deferMCPStartupStatus(threadID string, payload appserver.MCPServerStatusUpdatedNotification) {
	threadID = strings.TrimSpace(threadID)
	if c == nil || threadID == "" {
		return
	}
	c.deferredMCPStatusMu.Lock()
	defer c.deferredMCPStatusMu.Unlock()
	if c.deferredMCPStatus == nil {
		c.deferredMCPStatus = map[string][]appserver.MCPServerStatusUpdatedNotification{}
	}
	if len(c.deferredMCPStatus) >= deferredMCPStatusThreads && c.deferredMCPStatus[threadID] == nil {
		return
	}
	entries := append(c.deferredMCPStatus[threadID], payload)
	if len(entries) > deferredMCPStatusPerThread {
		entries = entries[len(entries)-deferredMCPStatusPerThread:]
	}
	c.deferredMCPStatus[threadID] = entries
}

// flushDeferredMCPStartupStatuses replays parked statuses for every thread
// this connection now displays.
func (c *remoteAppServerTUIClient) flushDeferredMCPStartupStatuses() {
	if c == nil {
		return
	}
	c.deferredMCPStatusMu.Lock()
	var replay []appserver.MCPServerStatusUpdatedNotification
	for threadID, entries := range c.deferredMCPStatus {
		if !c.notificationThreadIsActive(threadID) {
			continue
		}
		replay = append(replay, entries...)
		delete(c.deferredMCPStatus, threadID)
	}
	c.deferredMCPStatusMu.Unlock()
	for _, payload := range replay {
		c.emitMCPStartupStatus(payload)
	}
}

// emitMCPStartupStatus forwards one MCP startup status to the TUI.
func (c *remoteAppServerTUIClient) emitMCPStartupStatus(payload appserver.MCPServerStatusUpdatedNotification) {
	name := strings.TrimSpace(payload.Name)
	if c == nil || name == "" {
		return
	}
	kind := chatwidget.McpStartupStatusKind(strings.TrimSpace(payload.Status))
	switch kind {
	case chatwidget.McpStartupStarting, chatwidget.McpStartupReady, chatwidget.McpStartupFailed, chatwidget.McpStartupCancelled:
	default:
		kind = chatwidget.McpStartupFailed
	}
	status := chatwidget.McpStartupStatus{Kind: kind}
	if payload.Error != nil {
		status.Error = strings.TrimSpace(*payload.Error)
	}
	if payload.FailureReason != nil {
		status.FailureReason = strings.TrimSpace(string(*payload.FailureReason))
	}
	c.send(codextea.MCPStartupUpdateMsg{Name: name, Status: status})
}

func (c *remoteAppServerTUIClient) notificationThreadIsActive(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || c == nil || c.state == nil {
		return true
	}
	current := strings.TrimSpace(c.state.ThreadID)
	return current == "" || current == threadID
}

// promoteSidebarFiles mirrors Rust App::notice_sidebar_file_item: a completed
// patch or generated image becomes a chooser Files row immediately, with paths
// resolved against the thread workspace the TUI knows.
func (c *remoteAppServerTUIClient) promoteSidebarFiles(threadID string, payload appserver.ThreadItemPayload) {
	if c == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	cwd := ""
	if c.state != nil && strings.TrimSpace(c.state.ThreadID) == threadID {
		cwd = strings.TrimSpace(c.state.CWD)
	}
	item := appserver.ThreadItem{
		ID:     remotePayloadString(payload, "id"),
		Type:   remotePayloadString(payload, "type"),
		Status: remotePayloadString(payload, "status"),
		Text:   remotePayloadString(payload, "text"),
		Data:   map[string]any(payload),
	}
	entries := sidebarNewestItemFileLinks(cwd, item)
	if len(entries) == 0 {
		return
	}
	c.send(codextea.SidebarFilePromotedMsg{ParentThreadID: threadID, Entries: entries})
}

// hiddenThreadStartedNotification reports whether a thread/started event
// belongs to an internal helper that must stay out of visible TUI routing.
// Persisted system threads remain visible; only ephemeral feature workers
// (Rust #40494 and #46531) are suppressed.
func hiddenThreadStartedNotification(thread *appserver.Thread) bool {
	if thread == nil || !thread.Ephemeral || thread.ThreadSource == nil {
		return false
	}
	switch strings.TrimSpace(string(*thread.ThreadSource)) {
	case "system", "thread_title":
		return true
	default:
		return false
	}
}

func (c *remoteAppServerTUIClient) noteNotificationThreadID(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || c == nil || c.state == nil {
		return
	}
	current := strings.TrimSpace(c.state.ThreadID)
	if current == "" || current == threadID {
		c.state.SetThreadID(threadID)
	}
}

func (c *remoteAppServerTUIClient) sendSideParentStatusChange(threadID string, kind codextea.SideParentStatusChangeKind, status codextea.SideParentStatus) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	c.send(codextea.SideParentStatusChangeMsg{
		ParentThreadID: threadID,
		Kind:           kind,
		Status:         status,
	})
}

func (c *remoteAppServerTUIClient) sendSideParentRequestStatus(threadID string, status codextea.SideParentStatus) {
	c.sendSideParentStatusChange(threadID, codextea.SideParentStatusChangeSet, status)
}

func sideParentStatusForTurnStatus(status appserver.TurnStatus) (codextea.SideParentStatus, bool) {
	switch status {
	case appserver.TurnStatusCompleted:
		return codextea.SideParentStatusFinished, true
	case appserver.TurnStatusInterrupted:
		return codextea.SideParentStatusInterrupted, true
	case appserver.TurnStatusFailed:
		return codextea.SideParentStatusFailed, true
	default:
		return "", false
	}
}

func (c *remoteAppServerTUIClient) handleNotification(message remoteAppServerMessage) error {
	method := appserver.NotificationMethod(strings.TrimSpace(message.Method))
	// Rust #59767: replay parked MCP startup statuses as soon as their thread
	// becomes the connection's active one.
	c.flushDeferredMCPStartupStatuses()
	// Rust #60969: the Cloud transport reports a lost reply stream and its
	// quiet reopen as internal events, so the TUI can hold submitted input
	// instead of surfacing an error for a conversation that reconnects itself.
	switch method {
	case cloudbackend.NotificationCloudStreamDisconnected:
		var payload struct {
			ThreadID string `json:"threadId"`
		}
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if c.notificationThreadIsActive(payload.ThreadID) {
			c.send(codextea.CloudStreamDisconnectedMsg{ThreadID: payload.ThreadID})
		}
		return nil
	case cloudbackend.NotificationCloudStreamReconnected:
		var payload struct {
			ThreadID string `json:"threadId"`
		}
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if c.notificationThreadIsActive(payload.ThreadID) {
			c.send(codextea.CloudStreamReconnectedMsg{ThreadID: payload.ThreadID})
		}
		return nil
	}
	switch method {
	case appserver.NotificationAccountUpdated:
		var payload auth.AccountUpdatedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.accountStatusUpdated(payload)
		return nil
	case appserver.NotificationThreadStatusChanged:
		var payload appserver.ThreadStatusChangedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		status := payload.Status
		statusType := strings.TrimSpace(status.Type)
		active := strings.EqualFold(statusType, "active")
		waitingOnApproval := false
		waitingOnUserInput := false
		for _, flag := range status.ActiveFlags {
			switch flag {
			case appserver.ThreadActiveFlagWaitingOnApproval:
				waitingOnApproval = true
			case appserver.ThreadActiveFlagWaitingOnUserInput:
				waitingOnUserInput = true
			}
		}
		// Rust #62858: the Agents overview follows a thread another client
		// changed even when this TUI has no conversation stream attached.
		c.send(codextea.AgentThreadStatusMsg{
			ThreadID:           payload.ThreadID,
			StatusType:         statusType,
			Active:             active,
			WaitingOnApproval:  waitingOnApproval,
			WaitingOnUserInput: waitingOnUserInput,
		})
		return nil
	case appserver.NotificationThreadArchived:
		var payload appserver.ThreadArchivedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.send(codextea.AgentThreadVisibilityMsg{ThreadID: payload.ThreadID, Archived: true})
		return nil
	case appserver.NotificationThreadUnarchived:
		var payload appserver.ThreadUnarchivedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.send(codextea.AgentThreadVisibilityMsg{ThreadID: payload.ThreadID, Archived: false})
		return nil
	case appserver.NotificationThreadReadStateChanged:
		var payload appserver.ThreadReadStateChangedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.send(codextea.AgentThreadReadStateMsg{
			ThreadID: payload.ThreadID,
			Unread:   payload.ReadState.FirstUnread != nil,
			Revision: payload.ReadState.Revision,
		})
		return nil
	case appserver.NotificationMcpServerStatusUpdated:
		var payload appserver.MCPServerStatusUpdatedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if threadID := strings.TrimSpace(stringPtrValue(payload.ThreadID)); !c.notificationThreadIsActive(threadID) {
			c.deferMCPStartupStatus(threadID, payload)
			return nil
		}
		c.emitMCPStartupStatus(payload)
	case appserver.NotificationThreadStarted:
		var payload appserver.ThreadStartedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if hiddenThreadStartedNotification(payload.Thread) {
			return nil
		}
		if payload.Thread != nil && strings.TrimSpace(payload.Thread.ID) != "" {
			threadID := strings.TrimSpace(payload.Thread.ID)
			if !c.notificationThreadIsActive(threadID) {
				return nil
			}
			c.noteNotificationThreadID(threadID)
			event := protocol.ThreadStarted(threadID)
			if payload.Thread.ForkedFromID != nil {
				// Rust #61183: a thread/started notification supplies the
				// target thread's own fork parent.
				event.Metadata = codextea.ThreadLineageMetadata{ForkedFromID: strings.TrimSpace(*payload.Thread.ForkedFromID)}
			}
			c.send(codextea.ThreadEventMsg{Event: event})
		}
	case appserver.NotificationTurnStarted:
		var payload appserver.TurnStartedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.sendSideParentStatusChange(payload.ThreadID, codextea.SideParentStatusChangeClear, "")
		// Rust #54047 (tui/src/chatwidget/protocol.rs:95-113): a replayed
		// turn/started restores the turn's elapsed time from `started_at`, while a
		// live turn/started starts the timer now. The events of a thread the client
		// is not showing are replayed when it becomes active, so only that branch
		// carries the timestamp.
		replayedEvent := protocol.TurnStartedWithID(payload.Turn.ID)
		if payload.Turn.StartedAt != nil {
			// The notification's Turn.StartedAt is Unix *seconds* (appserver.Turn.StartedAt,
			// filled from time.UnixMilli(...).Unix() in appserver/runtime_router.go:13660 and
			// serialised as appserver/protocol.go:863), while protocol.ThreadEvent.StartedAtMS is
			// Unix *milliseconds* (protocol/exec_events.go:24-27) and tui/tea consumes it with
			// time.UnixMilli (tui/tea/model.go:4644). Rust keeps seconds on the wire and only
			// derives elapsed time (chatwidget/turn_runtime.rs:119-126,
			// chatwidget/protocol.rs:105-109), so the bridge converts here.
			startedAtMS := *payload.Turn.StartedAt * int64(time.Second/time.Millisecond)
			replayedEvent.StartedAtMS = &startedAtMS
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: replayedEvent})
			return nil
		}
		c.noteNotificationThreadID(payload.ThreadID)
		c.resetReasoningStatus(payload.ThreadID)
		c.send(codextea.ThreadEventMsg{Event: protocol.TurnStartedWithID(payload.Turn.ID)})
	case appserver.NotificationTurnCompleted:
		var payload appserver.TurnCompletedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if status, ok := sideParentStatusForTurnStatus(payload.Turn.Status); ok {
			c.sendSideParentStatusChange(payload.ThreadID, codextea.SideParentStatusChangeSet, status)
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: protocol.TurnCompletedWithStatus(
				protocol.Usage{}, payload.Turn.ID, payload.Turn.Status == appserver.TurnStatusFailed)})
			return nil
		}
		c.noteNotificationThreadID(payload.ThreadID)
		c.resetReasoningStatus(payload.ThreadID)
		c.turnCompleted = true
		c.turnFailed = payload.Turn.Status == appserver.TurnStatusFailed
		if payload.Turn.DurationMS != nil {
			value := *payload.Turn.DurationMS
			c.turnDurationMS = &value
		} else {
			c.turnDurationMS = nil
		}
		if payload.Turn.Status == appserver.TurnStatusInterrupted {
			c.turnInterrupted = true
			c.send(codextea.TurnInterruptedMsg{ThreadID: payload.ThreadID, TurnID: payload.Turn.ID})
			return nil
		}
		c.send(codextea.ThreadEventMsg{Event: protocol.TurnCompletedWithStatus(
			protocol.Usage{}, payload.Turn.ID, payload.Turn.Status == appserver.TurnStatusFailed)})
	// Rust #47065 (chatwidget/protocol.rs ServerNotification::DeprecationNotice):
	// the app-server's deprecationNotice notification enters the transcript
	// through the deduplicating notice cell. The notification is connection
	// scoped rather than thread scoped, so a background or freshly switched
	// thread still delivers it.
	case appserver.NotificationDeprecationNotice:
		var payload appserver.DeprecationNoticeNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		summary := strings.TrimSpace(firstNonEmptyLocal(payload.Summary, payload.Message))
		if summary == "" {
			return nil
		}
		c.send(codextea.ThreadEventMsg{Event: protocol.DeprecationNotice(summary, strings.TrimSpace(stringPtrValue(payload.Details)))})
	// Rust chatwidget ServerNotification::ConfigWarning: startup config
	// warnings coalesce into the startup warnings entry until the first turn.
	case appserver.NotificationConfigWarning:
		var payload config.ConfigWarningNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		summary := strings.TrimSpace(payload.Summary)
		if details := strings.TrimSpace(stringPtrValue(payload.Details)); details != "" {
			summary += ": " + details
		}
		if summary != "" {
			c.send(codextea.StartupConfigWarningMsg{Message: summary})
		}
	case appserver.NotificationThreadSettingsUpdated:
		var payload appserver.SettingsUpdatedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		// Rust #43330/#43340: the app server owns the thread's saved settings;
		// apply them so resumed or forked tasks stop inheriting the previous
		// task's permissions and model.
		if !c.notificationThreadIsActive(payload.ThreadID) {
			// Rust #44957: the command center patches the listed task's model
			// from a background thread's settings update immediately.
			c.send(codextea.ThreadScopedSettingsUpdatedMsg{ThreadID: payload.ThreadID, Settings: payload.ThreadSettings})
			return nil
		}
		c.noteNotificationThreadID(payload.ThreadID)
		c.send(codextea.ThreadSettingsUpdatedMsg{ThreadID: payload.ThreadID, Settings: payload.ThreadSettings})
	case appserver.NotificationThreadTokenUsageUpdated:
		var payload appserver.ThreadTokenUsageUpdatedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		event := protocol.TokenUsageUpdated(remoteThreadTokenUsage(payload.TokenUsage))
		if !c.notificationThreadIsActive(payload.ThreadID) {
			// Rust #44970: the agents dashboard tracks a task's live token totals
			// for its usage lines even while another thread is active.
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: event})
			return nil
		}
		c.noteNotificationThreadID(payload.ThreadID)
		c.send(codextea.ThreadEventMsg{Event: event})
	case appserver.NotificationTerminalInteraction:
		var payload appserver.TerminalInteractionNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.noteNotificationThreadID(payload.ThreadID)
		// Rust #43921: an empty stdin polls a background terminal, which owns the
		// status row until the process produces output or the user types.
		c.send(codextea.TerminalInteractionMsg{
			ThreadID:  payload.ThreadID,
			ItemID:    payload.ItemID,
			ProcessID: payload.ProcessID,
			Stdin:     payload.Stdin,
		})
	case appserver.NotificationItemGuardianApprovalReviewStarted:
		var payload appserver.ItemGuardianApprovalReviewStartedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.send(remoteGuardianReviewStartedMsg(payload))
	case appserver.NotificationItemGuardianApprovalReviewCompleted:
		var payload appserver.ItemGuardianApprovalReviewCompletedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.send(remoteGuardianReviewCompletedMsg(payload))
	case appserver.NotificationAgentMessageDelta:
		var payload appserver.AgentMessageDeltaNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		// Rust #69562: the TUI replay buffer counts only text bytes, so the
		// in-process encoded UI patch is dropped before buffering and a delta
		// with no text is skipped rather than treated as a disconnect.
		if !payload.DropEncodedDelta() {
			return nil
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: protocol.AgentMessageDelta(payload.ItemID, payload.Delta)})
			return nil
		}
		c.send(codextea.ModelRetryStatusMsg{Active: false})
		event := protocol.AgentMessageDelta(payload.ItemID, payload.Delta)
		event.ThreadID = payload.ThreadID
		c.send(codextea.ThreadEventMsg{Event: event})
	case appserver.NotificationReasoningSummaryTextDelta:
		var payload appserver.ReasoningSummaryTextDeltaNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			// Rust #43921: buffered reasoning deltas let a later switch restore the
			// active reasoning item mid-replay.
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: protocol.ReasoningSummaryDelta(payload.ItemID, payload.Delta)})
			return nil
		}
		c.recordReasoningSummaryDelta(payload.ThreadID, payload.TurnID, payload.ItemID, payload.Delta)
	case appserver.NotificationReasoningSummaryPartAdded:
		var payload appserver.ReasoningSummaryPartAddedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: protocol.ReasoningSummaryDelta(payload.ItemID, "\n")})
			return nil
		}
		c.recordReasoningSummaryDelta(payload.ThreadID, payload.TurnID, payload.ItemID, "\n")
	case appserver.NotificationPlanDelta:
		var payload appserver.PlanDeltaNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: protocol.PlanDelta(payload.ItemID, payload.Delta)})
			return nil
		}
		event := protocol.PlanDelta(payload.ItemID, payload.Delta)
		event.ThreadID = payload.ThreadID
		c.send(codextea.ThreadEventMsg{Event: event})
	case appserver.NotificationItemStarted:
		var payload appserver.ItemStartedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.sendSideParentStatusChange(payload.ThreadID, codextea.SideParentStatusChangeClearActionable, "")
		item := remoteProtocolItemFromPayload(payload.Item, false)
		event := protocol.ItemStarted(item)
		event.ThreadID = payload.ThreadID
		if strings.EqualFold(strings.TrimSpace(item.Type), "contextCompaction") && payload.StartedAtMS > 0 {
			event = protocol.ItemStartedAt(item, payload.StartedAtMS)
			event.ThreadID = payload.ThreadID
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: event})
			return nil
		}
		c.send(codextea.ThreadEventMsg{Event: event})
	case appserver.NotificationItemCompleted:
		var payload appserver.ItemCompletedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		// Rust App::notice_sidebar_file_item: completed patches and generated
		// images reach the chooser before their history page.
		c.promoteSidebarFiles(payload.ThreadID, payload.Item)
		if !c.notificationThreadIsActive(payload.ThreadID) {
			item := remoteProtocolItemFromPayload(payload.Item, true)
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: protocol.ItemCompleted(item)})
			return nil
		}
		item := remoteProtocolItemFromPayload(payload.Item, true)
		event := protocol.ItemCompleted(item)
		event.ThreadID = payload.ThreadID
		c.send(codextea.ThreadEventMsg{Event: event})
	case appserver.NotificationHookStarted:
		var payload appserver.HookRunStartedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.send(remoteHookRunMsg(payload.ThreadID, payload.TurnID, payload.Run, true))
	case appserver.NotificationHookCompleted:
		var payload appserver.HookRunCompletedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.send(remoteHookRunMsg(payload.ThreadID, payload.TurnID, payload.Run, false))
	case appserver.NotificationThreadGoalUpdated:
		var payload appserver.GoalUpdatedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.noteNotificationThreadID(payload.ThreadID)
		c.send(codextea.GoalUpdatedMsg{Goal: payload.Goal})
	case appserver.NotificationThreadGoalCleared:
		var payload appserver.GoalClearedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.send(codextea.GoalClearedMsg{ThreadID: payload.ThreadID})
	case appserver.NotificationServerRequestResolved:
		var payload appserver.ServerRequestResolvedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.sendSideParentStatusChange(payload.ThreadID, codextea.SideParentStatusChangeClearActionable, "")
		c.send(codextea.ServerRequestResolvedMsg{
			ThreadID:  payload.ThreadID,
			RequestID: payload.RequestID.String(),
		})
	case appserver.NotificationThreadClosed:
		var payload appserver.ThreadClosedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.sendSideParentStatusChange(payload.ThreadID, codextea.SideParentStatusChangeSet, codextea.SideParentStatusClosed)
	case appserver.NotificationError:
		var payload appserver.ErrorNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if payload.WillRetry {
			if !c.notificationThreadIsActive(payload.ThreadID) {
				return nil
			}
			text := retryStatusMessage(payload.Error)
			if payload.Error.AdditionalDetails != nil {
				if details := strings.TrimSpace(*payload.Error.AdditionalDetails); details != "" {
					text += "\n鈹?" + details
				}
			}
			c.send(codextea.ModelRetryStatusMsg{Message: text, Active: true})
			return nil
		}
		c.sendSideParentStatusChange(payload.ThreadID, codextea.SideParentStatusChangeSet, codextea.SideParentStatusFailed)
		if !c.notificationThreadIsActive(payload.ThreadID) {
			text := strings.TrimSpace(payload.Error.Message)
			if text == "" {
				text = "remote app-server error"
			}
			c.send(codextea.ThreadScopedEventMsg{ThreadID: payload.ThreadID, Event: protocol.ErrorEvent(text)})
			return nil
		}
		// Rust on_cyber_policy_error: a blocked cyber-safety response renders the
		// Daybreak-aware refusal cell instead of the generic turn error.
		if turnErrorIsCyberPolicy(payload.Error) {
			c.send(codextea.CyberPolicyErrorMsg{ThreadID: payload.ThreadID, TurnID: payload.TurnID, Message: payload.Error.Message})
			return nil
		}
		text := strings.TrimSpace(payload.Error.Message)
		if text == "" {
			text = "remote app-server error"
		}
		c.send(codextea.ThreadEventMsg{Event: protocol.ErrorEvent(text)})
	case appserver.NotificationWarning:
		var payload appserver.WarningNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if payload.ThreadID != nil && !c.notificationThreadIsActive(*payload.ThreadID) {
			return nil
		}
		if strings.TrimSpace(payload.Message) != "" {
			message := strings.TrimSpace(payload.Message)
			if strings.HasPrefix(message, "Reconnecting...") {
				c.send(codextea.ModelRetryStatusMsg{Message: message, Active: true})
			} else if message == "Compacting context..." {
				c.send(codextea.ModelCompactionStatusMsg{Message: message, Active: true})
			} else if message == "Context compaction completed" {
				c.send(codextea.ModelCompactionStatusMsg{Active: false})
			} else {
				c.send(codextea.StatusMsg{Status: "warning: " + message})
			}
		}
	case appserver.NotificationModelSafetyBufferingUpdated:
		var payload appserver.ModelSafetyBufferingUpdatedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.send(codextea.ModelSafetyBufferingMsg{
			ThreadID:        payload.ThreadID,
			TurnID:          payload.TurnID,
			Model:           payload.Model,
			UseCases:        payload.UseCases,
			Reasons:         payload.Reasons,
			ShowBufferingUI: payload.ShowBufferingUI,
			FasterModel:     payload.FasterModel,
		})
	case appserver.NotificationTurnModerationMetadata:
		var payload appserver.TurnModerationMetadataNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.send(codextea.TurnModerationMetadataMsg{
			ThreadID: payload.ThreadID,
			TurnID:   payload.TurnID,
			Metadata: payload.Metadata,
		})
	case appserver.NotificationAuthRecoveryStarted, appserver.NotificationAuthRecoveryCompleted:
		var payload appserver.AuthRecoveryNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		if !c.notificationThreadIsActive(payload.ThreadID) {
			return nil
		}
		c.send(codextea.AuthRecoveryMsg{
			Completed: method == appserver.NotificationAuthRecoveryCompleted,
			Message:   payload.Message,
		})
	case appserver.NotificationWindowsSandboxSetupCompleted:
		var payload sandbox.WindowsSetupCompletedNotification
		if err := json.Unmarshal(message.Params, &payload); err != nil {
			return err
		}
		c.send(codextea.WindowsSandboxSetupCompletedMsg{
			Completion: codextea.WindowsSandboxSetupCompletion{
				Mode:    remoteWindowsSandboxModeFromSandbox(payload.Mode),
				Success: payload.Success,
				Error:   strings.TrimSpace(stringPtrValue(payload.Error)),
			},
		})
	default:
		if voice, ok := DecodeThreadRealtimeNotification(method, message.Params); ok {
			c.send(voice)
		}
	}
	return nil
}

func remoteGuardianReviewStartedMsg(payload appserver.ItemGuardianApprovalReviewStartedNotification) codextea.GuardianReviewMsg {
	status := remoteGuardianAssessmentStatus(payload.Review.Status)
	return codextea.GuardianReviewMsg{
		ThreadID: payload.ThreadID,
		Event: chatwidget.GuardianAssessmentEvent{
			ID:        strings.TrimSpace(payload.ReviewID),
			Status:    status,
			Action:    remoteGuardianAssessmentAction(payload.Action),
			Rationale: strings.TrimSpace(stringPtrValue(payload.Review.Rationale)),
			Raw:       remoteGuardianReviewEventJSON(payload.ThreadID, payload.TurnID, payload.ReviewID, payload.TargetItemID, payload.StartedAtMS, nil, payload.Review, payload.Action, ""),
		},
	}
}

func remoteGuardianReviewCompletedMsg(payload appserver.ItemGuardianApprovalReviewCompletedNotification) codextea.GuardianReviewMsg {
	completedAt := payload.CompletedAtMS
	return codextea.GuardianReviewMsg{
		ThreadID: payload.ThreadID,
		Event: chatwidget.GuardianAssessmentEvent{
			ID:        strings.TrimSpace(payload.ReviewID),
			Status:    remoteGuardianAssessmentStatus(payload.Review.Status),
			Action:    remoteGuardianAssessmentAction(payload.Action),
			Rationale: strings.TrimSpace(stringPtrValue(payload.Review.Rationale)),
			Raw:       remoteGuardianReviewEventJSON(payload.ThreadID, payload.TurnID, payload.ReviewID, payload.TargetItemID, payload.StartedAtMS, &completedAt, payload.Review, payload.Action, string(payload.DecisionSource)),
		},
	}
}

func remoteGuardianAssessmentStatus(status appserver.GuardianApprovalReviewStatus) chatwidget.GuardianAssessmentStatus {
	switch status {
	case appserver.GuardianApprovalReviewInProgress:
		return chatwidget.GuardianAssessmentInProgress
	case appserver.GuardianApprovalReviewApproved:
		return chatwidget.GuardianAssessmentApproved
	case appserver.GuardianApprovalReviewDenied:
		return chatwidget.GuardianAssessmentDenied
	case appserver.GuardianApprovalReviewTimedOut:
		return chatwidget.GuardianAssessmentTimedOut
	default:
		return chatwidget.GuardianAssessmentStatus(status)
	}
}

func remoteGuardianAssessmentAction(action appserver.GuardianApprovalReviewAction) chatwidget.GuardianAssessmentAction {
	kind := chatwidget.GuardianAssessmentActionKind(action.Type)
	switch action.Type {
	case "applyPatch":
		kind = chatwidget.GuardianActionApplyPatch
	case "networkAccess":
		kind = chatwidget.GuardianActionNetworkAccess
	case "mcpToolCall":
		kind = chatwidget.GuardianActionMcpToolCall
	case "requestPermissions":
		kind = chatwidget.GuardianActionRequestPermissions
	case "writeStdin":
		kind = chatwidget.GuardianActionWriteStdin
	}
	target := firstNonEmptyLocal(strings.TrimSpace(action.Target), strings.TrimSpace(action.Host))
	return chatwidget.GuardianAssessmentAction{
		Kind:          kind,
		Command:       strings.TrimSpace(action.Command),
		Program:       strings.TrimSpace(action.Program),
		Argv:          append([]string(nil), action.Argv...),
		Files:         append([]string(nil), action.Files...),
		Target:        target,
		Server:        strings.TrimSpace(action.Server),
		ToolName:      strings.TrimSpace(action.ToolName),
		ConnectorName: strings.TrimSpace(stringPtrValue(action.ConnectorName)),
		Reason:        strings.TrimSpace(stringPtrValue(action.Reason)),
		ProcessID:     strings.TrimSpace(action.ProcessID),
		Stdin:         action.Stdin,
		CWD:           strings.TrimSpace(action.CWD),
	}
}

func remoteGuardianReviewEventJSON(threadID string, turnID string, reviewID string, targetItemID *string, startedAt uint64, completedAt *uint64, review appserver.GuardianApprovalReview, action appserver.GuardianApprovalReviewAction, decisionSource string) json.RawMessage {
	event := map[string]any{
		"id":          strings.TrimSpace(reviewID),
		"turnId":      strings.TrimSpace(turnID),
		"startedAtMs": startedAt,
		"status":      string(remoteGuardianAssessmentStatus(review.Status)),
		"action":      action,
	}
	if targetItemID != nil && strings.TrimSpace(*targetItemID) != "" {
		event["targetItemId"] = strings.TrimSpace(*targetItemID)
	}
	if completedAt != nil {
		event["completedAtMs"] = *completedAt
	}
	if review.RiskLevel != nil {
		event["riskLevel"] = *review.RiskLevel
	}
	if review.UserAuthorization != nil {
		event["userAuthorization"] = *review.UserAuthorization
	}
	if review.Rationale != nil {
		event["rationale"] = *review.Rationale
	}
	if strings.TrimSpace(decisionSource) != "" {
		event["decisionSource"] = strings.TrimSpace(decisionSource)
	}
	raw, _ := json.Marshal(event)
	return raw
}

func remoteThreadTokenUsage(usage appserver.TokenUsage) protocol.ThreadTokenUsage {
	return protocol.ThreadTokenUsage{Total: remoteUsageBreakdown(usage.Total), Last: remoteUsageBreakdown(usage.Last), ModelContextWindow: usage.ModelContextWindow}
}

func remoteThreadTokenUsageFromThread(thread *appserver.Thread) *protocol.ThreadTokenUsage {
	if thread == nil {
		return nil
	}
	record := sessionRecordFromAppServerThread(thread, false)
	usage := appserver.RestoredTokenUsageForRecord(record)
	if usage == nil {
		return nil
	}
	value := remoteThreadTokenUsage(*usage)
	return &value
}

func remoteUsageBreakdown(usage *appserver.TokenUsageBreakdown) protocol.Usage {
	if usage == nil {
		return protocol.Usage{}
	}
	return protocol.Usage{InputTokens: usage.InputTokens, CachedInputTokens: usage.CachedInputTokens, CacheWriteInputTokens: usage.CacheWriteInputTokens, OutputTokens: usage.OutputTokens, ReasoningOutputTokens: usage.ReasoningOutputTokens, TotalTokens: usage.TotalTokens}
}

func remoteWindowsSandboxModeFromSandbox(mode sandbox.WindowsSetupMode) chatwidget.WindowsSandboxMode {
	switch mode {
	case sandbox.WindowsSetupUnelevated, sandbox.WindowsSetupDefault:
		return chatwidget.WindowsSandboxModeUnelevated
	case sandbox.WindowsSetupElevated:
		return chatwidget.WindowsSandboxModeElevated
	default:
		return chatwidget.WindowsSandboxMode("")
	}
}

func remoteHookRunMsg(threadID string, turnID *string, run appserver.HookRunSummary, running bool) codextea.HookRunMsg {
	entries := make([]codextea.HookOutputEntry, 0, len(run.Entries))
	for _, entry := range run.Entries {
		entries = append(entries, codextea.HookOutputEntry{
			Kind: string(entry.Kind),
			Text: entry.Text,
		})
	}
	status := string(run.Status)
	if running {
		status = string(appserver.HookRunRunning)
	}
	return codextea.HookRunMsg{
		ID:            strings.TrimSpace(run.ID),
		ThreadID:      strings.TrimSpace(threadID),
		TurnID:        strings.TrimSpace(stringPtrValue(turnID)),
		EventName:     string(run.EventName),
		Status:        status,
		StatusMessage: strings.TrimSpace(stringPtrValue(run.StatusMessage)),
		Entries:       entries,
		Running:       running,
	}
}

func (c *remoteAppServerTUIClient) send(message bubbletea.Msg) {
	if c == nil || c.messages == nil {
		return
	}
	c.messages <- message
}

// recordReasoningSummaryDelta appends a streaming reasoning summary fragment
// and publishes the latest usable line as the working indicator's header
// (Rust #43921).
func (c *remoteAppServerTUIClient) recordReasoningSummaryDelta(threadID string, turnID string, itemID string, delta string) {
	if c == nil || delta == "" {
		return
	}
	key := strings.TrimSpace(turnID) + "|" + strings.TrimSpace(itemID)
	if c.reasoningBuffers == nil {
		c.reasoningBuffers = map[string]string{}
	}
	c.reasoningBuffers[key] += delta
	header, ok := chatwidget.LatestSummaryLine(c.reasoningBuffers[key])
	if !ok {
		return
	}
	c.send(codextea.WorkingStatusHeaderMsg{ThreadID: strings.TrimSpace(threadID), Text: header})
}

// resetReasoningStatus drops accumulated reasoning summaries and clears the
// live status header at a turn boundary (Rust #43921).
func (c *remoteAppServerTUIClient) resetReasoningStatus(threadID string) {
	if c == nil {
		return
	}
	c.reasoningBuffers = nil
	c.send(codextea.WorkingStatusHeaderMsg{ThreadID: strings.TrimSpace(threadID)})
}

// remoteThreadStartParamsForMode mirrors Rust thread_start_params_with_reviewer
// (app_server_session.rs:2348-2358): a server-owned conversation sends
// ThreadStartParams::default() and lets the server keep its model, effort,
// workspace, sandbox, config and tool transport. Client-owned modes keep the
// existing request shape.
func remoteThreadStartParamsForMode(mode ThreadParamsMode, root *cli.RootOptions, state *codextui.State) (appserver.ThreadStartParams, error) {
	if mode.SettingsOwner() == ThreadSettingsOwnerServer {
		return appserver.ThreadStartParams{}, nil
	}
	params, err := remoteThreadStartParams(root, state)
	if err != nil {
		return params, err
	}
	// Rust #62904: an embedded WebSocket prewarm must use the same summary
	// style as the first turn so the warmup response is reusable.
	applyEmbeddedPrewarmReasoningSummary(&params, mode, root, state)
	return params, nil
}

// remoteThreadStartParamsTemplate returns this client's transport-appropriate
// thread/start template (Rust AppServerSession::thread_start_params).
func (c *remoteAppServerTUIClient) remoteThreadStartParamsTemplate() (appserver.ThreadStartParams, error) {
	if c == nil {
		return remoteThreadStartParams(nil, nil)
	}
	return remoteThreadStartParamsForMode(c.threadParamsMode, c.root, c.state)
}

func remoteThreadStartParams(root *cli.RootOptions, state *codextui.State) (appserver.ThreadStartParams, error) {
	shared := remoteSharedOptions(root, state)
	configValues, err := remoteConfigValues(root, shared)
	if err != nil {
		return appserver.ThreadStartParams{}, err
	}
	params := appserver.ThreadStartParams{
		CWD:                   strings.TrimSpace(shared.CWD),
		Model:                 strings.TrimSpace(shared.Model),
		ApprovalPolicy:        remoteStringAny(shared.ApprovalPolicy),
		ApprovalsReviewer:     remoteStringPtr(remoteApprovalsReviewer(state)),
		Sandbox:               remoteSandboxMode(shared.Sandbox),
		Config:                configValues,
		ExperimentalRawEvents: true,
	}
	if settings, err := interactiveLoadSettings(root); err == nil &&
		settings.DaybreakDefault && features.Enabled(settings.FeatureSettings, "cli_daybreak") {
		// Rust #49858/#51207: a remote new-thread start carries the client's
		// configured Daybreak default, but the preference is inert unless the
		// CLI Daybreak feature is enabled.
		enabled := true
		params.DaybreakEnabled = &enabled
	}
	// The TUI hosts the codex_tui task-management dynamic tools for this app
	// server (Rust dynamic_tools_mcp / ThreadToolTransport).
	if specs, err := DynamicToolSpecsRaw(); err == nil {
		params.DynamicTools = specs
	}
	source := appserver.ThreadSourceUser
	params.ThreadSource = &source
	return params, nil
}

func remoteSideThreadForkParams(root *cli.RootOptions, state *codextui.State, parentThreadID string, runtimeWorkspaceRoots []string) (appserver.ThreadForkParams, error) {
	return remoteSideThreadForkParamsForMode(threadParamsModeForLaunch(root), root, state, parentThreadID, runtimeWorkspaceRoots, codextea.SideChatStorageTemporary)
}

// remoteSideThreadForkParamsForMode mirrors the side-chat guard at the top of
// Rust's AppServerSession::fork_thread: a Cloud conversation can fork, but only
// as a regular conversation (Rust #69107).
func remoteSideThreadForkParamsForMode(mode ThreadParamsMode, root *cli.RootOptions, state *codextui.State, parentThreadID string, runtimeWorkspaceRoots []string, storage codextea.SideChatStorage) (appserver.ThreadForkParams, error) {
	if err := cloudSideChatForkError(mode); err != nil {
		return appserver.ThreadForkParams{}, err
	}
	parentThreadID = strings.TrimSpace(parentThreadID)
	if parentThreadID == "" {
		return appserver.ThreadForkParams{}, errors.New("remote thread/fork requires a parent thread id")
	}
	shared := remoteSharedOptions(root, state)
	configValues, err := remoteConfigValues(root, shared)
	if err != nil {
		return appserver.ThreadForkParams{}, err
	}
	// Rust #60319 side_fork_config: side conversations fork with Daybreak off
	// even when the parent thread saved it enabled.
	if configValues == nil {
		configValues = map[string]any{}
	}
	configValues["daybreak"] = false
	developerInstructions := codextea.SideDeveloperInstructionsFor("", storage)
	params := appserver.ThreadForkParams{
		ThreadID:              parentThreadID,
		HistoryMode:           session.ForkAll,
		ApprovalPolicy:        remoteStringAny(shared.ApprovalPolicy),
		ApprovalsReviewer:     remoteStringPtr(remoteApprovalsReviewer(state)),
		DeveloperInstructions: &developerInstructions,
		Config:                configValues,
		Sandbox:               remoteSandboxMode(shared.Sandbox),
		Ephemeral:             !storage.Attached(),
		AttachToSource:        storage.Attached(),
		ExcludeTurns:          storage.Attached(),
	}
	if state != nil {
		// Rust #59767: the sidebar fork inherits the parent conversation's named
		// permission profile, and thread/fork rejects combining a profile with a
		// sandbox override.
		if profile := strings.TrimSpace(state.ActivePermissionProfile); profile != "" {
			params.Permissions = &profile
			params.Sandbox = nil
		}
	}
	if cwd := strings.TrimSpace(shared.CWD); cwd != "" {
		params.CWD = &cwd
	}
	if model := strings.TrimSpace(shared.Model); model != "" {
		params.Model = &model
	}
	if state != nil {
		if provider := strings.TrimSpace(state.Provider); provider != "" {
			params.ModelProvider = &provider
		}
	}
	// Rust #46494 ForkConfigSource::Session: an active-session fork does not
	// restore saved roots when omitted, and the CWD override above would
	// otherwise drop the server-resolved roots, so forward them explicitly.
	if len(runtimeWorkspaceRoots) > 0 {
		params.RuntimeWorkspaceRoots = append([]string(nil), runtimeWorkspaceRoots...)
	}
	source := appserver.ThreadSourceUser
	if storage.Attached() {
		source = appserver.ThreadSource(codextea.AttachedSideChatThreadSource)
	}
	params.ThreadSource = &source
	return params, nil
}

func remoteTurnStartParams(root *cli.RootOptions, state *codextui.State, threadID string, request codextea.SubmitRequest) (turn.TurnStartParams, error) {
	return remoteTurnStartParamsForMode(ThreadParamsModeEmbedded, root, state, threadID, request)
}

// remoteTurnStartParamsForMode mirrors Rust AppServerSession::turn_start
// (codex-rs/tui/src/app_server_session.rs:1611-1634): the turn identity, inputs,
// trigger, additional context and cyber program always travel, while permission
// settings, model, effort, summary, service tier and collaboration mode are
// client overrides that only travel when the client owns the conversation
// settings. Rust #65816 keeps one server-owned exception: a staged Cloud
// model/effort chosen for the next turn travels with that turn (and a Cloud
// speed travels as #61178 describes). Rust #65084 omits cwd and workspace roots
// even then: sending the TUI's local directory would reset the thread's
// selected environments.
func remoteTurnStartParamsForMode(mode ThreadParamsMode, root *cli.RootOptions, state *codextui.State, threadID string, request codextea.SubmitRequest) (turn.TurnStartParams, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return turn.TurnStartParams{}, errors.New("remote turn/start requires a thread id")
	}
	inputs, err := remoteSubmitInputs(request)
	if err != nil {
		return turn.TurnStartParams{}, err
	}
	prompt := strings.TrimSpace(request.Prompt)
	if prompt != "" {
		textInput := turn.TurnUserInput{Type: "text", Text: prompt}
		if request.IDEContext != nil {
			inputs = append([]turn.TurnUserInput{textInput}, inputs...)
		} else {
			inputs = append(inputs, textInput)
		}
	}
	if request.IDEContext != nil {
		idecontext.ApplyIDEContextToUserInput(request.IDEContext, &inputs)
	}
	inputs = applySubmitTaskReferences(inputs, request.MentionBindings, threadID)
	additionalContext := remoteAdditionalContext(request.AdditionalContext)
	// A goal continuation carries no user input: the continuation prompt
	// travels as additional context, exactly like the host-side continuation
	// (Rust ext/goal runtime.rs builds the same turn/start params).
	if len(inputs) == 0 && len(additionalContext) == 0 {
		return turn.TurnStartParams{}, errors.New("remote turn/start requires user input")
	}
	// Rust #42451 passes the TUI submission id through turn/start so the
	// committed user message echoes it for pending-steer acknowledgement.
	params := turn.TurnStartParams{
		ThreadID:              threadID,
		ClientUserMessageID:   strings.TrimSpace(request.ClientID),
		Input:                 inputs,
		ExperimentalRawEvents: true,
		// Rust's TUI marks user-submitted turns with the "user" trigger (#46569)
		// and attributes an automatic goal continuation with "goal".
		TurnTrigger:       interactiveTurnTrigger(request),
		AdditionalContext: additionalContext,
	}
	if program := strings.TrimSpace(request.CyberAccessProgram); program != "" {
		value := turn.CyberAccessProgram(program)
		params.CyberAccessProgram = &value
	}
	if mode.SettingsOwner() == ThreadSettingsOwnerServer {
		// Rust #57267 (app_server_session.rs:1620-1634): a native hosted
		// conversation keeps cwd, workspace roots, permissions, model, effort,
		// summary and collaboration mode on the server. #61178 adds one
		// conversation-scoped exception: a speed chosen in the TUI travels with
		// the next new turn. An empty value inherits; "default" must be sent as
		// an explicit null so it clears a previously selected tier.
		// Rust #65816: a staged Cloud model/effort is consumed by this turn too.
		if modelID := strings.TrimSpace(request.Model); modelID != "" {
			params.Model = modelID
			if effort := strings.TrimSpace(request.ReasoningEffort); effort != "" {
				params.Effort = &effort
			}
		}
		if mode == ThreadParamsModeCloud && state != nil {
			switch tier := strings.TrimSpace(state.ServiceTier); tier {
			case "":
				// Preserve the server's inherited tier.
			case chatwidget.ServiceTierDefaultRequestValue:
				params.ServiceTierSet = true
			default:
				params.ServiceTier = &tier
			}
		}
		return params, nil
	}
	if request.CollaborationMode == nil {
		request.CollaborationMode = interactiveCollaborationModeFromState(state)
	}
	shared := remoteSharedOptions(root, state)
	configValues, err := remoteConfigValues(root, shared)
	if err != nil {
		return turn.TurnStartParams{}, err
	}
	turnModel := strings.TrimSpace(shared.Model)
	if requestModel := strings.TrimSpace(request.Model); requestModel != "" {
		turnModel = requestModel
	}
	params.Model = turnModel
	params.ApprovalPolicy = remoteStringAny(shared.ApprovalPolicy)
	// Rust #46008: the chosen reviewer is part of the turn snapshot, so a
	// preset such as "Approve for me" survives the next turn/start.
	if reviewer := remoteApprovalsReviewer(state); reviewer != "" {
		params.ApprovalsReviewer = &reviewer
	}
	// Rust app_server_session.rs:1621-1628 via app/thread_routing.rs:938-941: a
	// thread with a named permission profile sends that profile id as
	// `permissions`; `sandboxPolicy` and `permissions` are mutually exclusive, so
	// the legacy policy is only sent when no named profile is active. Sending the
	// profile id as a sandbox policy (the old behaviour) produced an unknown
	// sandbox mode on the server.
	activeProfile := ""
	if state != nil {
		activeProfile = strings.TrimSpace(state.ActivePermissionProfile)
	}
	if profile := activeProfile; profile != "" {
		params.Permissions = &profile
	} else {
		params.SandboxPolicy = remoteSandboxMode(shared.Sandbox)
	}
	params.Config = configValues
	params.CollaborationMode = interactiveCollaborationModePayload(request.CollaborationMode)
	if effort := strings.TrimSpace(shared.ModelReasoningEffort); effort != "" {
		params.Effort = &effort
	}
	// Rust #62904: the TUI sends its reasoning summary instead of leaving it
	// unset, defaulting to "auto" for OpenAI providers.
	if summary := remoteTurnReasoningSummary(root, state); summary != "" {
		params.Summary = &summary
	}
	if state != nil {
		if tier := strings.TrimSpace(state.ServiceTier); tier != "" && tier != "default" {
			params.ServiceTier = &tier
		}
	}
	return params, nil
}

// remoteAdditionalContext converts a submission's additional-context entries
// into the app server's typed form (Rust TurnStartParams::additional_context).
func remoteAdditionalContext(values map[string]any) map[string]turn.AdditionalContextEntry {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]turn.AdditionalContextEntry, len(values))
	for name, raw := range values {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		value, _ := entry["value"].(string)
		if strings.TrimSpace(value) == "" {
			continue
		}
		kind, _ := entry["kind"].(string)
		if strings.TrimSpace(kind) == "" {
			kind = string(turn.AdditionalContextApplication)
		}
		out[strings.TrimSpace(name)] = turn.AdditionalContextEntry{
			Value: value,
			Kind:  turn.AdditionalContextKind(kind),
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func remoteTurnSteerParams(threadID string, turnID string, clientID string, request codextea.SubmitRequest) (turn.TurnSteerParams, error) {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		clientID = strings.TrimSpace(request.ClientID)
	}
	if threadID == "" || turnID == "" {
		return turn.TurnSteerParams{}, errors.New("remote turn/steer requires active thread and turn ids")
	}
	inputs := interactiveSubmitInputs(request)
	prompt := strings.TrimSpace(request.Prompt)
	if prompt != "" {
		textInput := turn.TurnUserInput{Type: "text", Text: prompt}
		if request.IDEContext != nil {
			inputs = append([]turn.TurnUserInput{textInput}, inputs...)
		} else {
			inputs = append(inputs, textInput)
		}
	}
	if request.IDEContext != nil {
		idecontext.ApplyIDEContextToUserInput(request.IDEContext, &inputs)
	}
	inputs = applySubmitTaskReferences(inputs, request.MentionBindings, threadID)
	if len(inputs) == 0 {
		return turn.TurnSteerParams{}, errors.New("remote turn/steer requires user input")
	}
	return turn.TurnSteerParams{
		ThreadID:            threadID,
		ExpectedTurnID:      turnID,
		Input:               inputs,
		ClientUserMessageID: clientID,
	}, nil
}

// interactiveShowRawAgentReasoning reports the configured
// `show_raw_agent_reasoning` value (Rust config default false), which gates the
// raw chain-of-thought variant of TUI reasoning blocks and transcripts
// (RawReasoningVisibility).
func interactiveShowRawAgentReasoning(root *cli.RootOptions) bool {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return false
	}
	return loaded.ShowRawAgentReasoning()
}

func remoteSharedOptions(root *cli.RootOptions, state *codextui.State) cli.SharedOptions {
	if root == nil {
		return interactiveSharedOptionsFromState(cli.SharedOptions{}, state)
	}
	return interactiveSharedOptionsFromState(root.Shared, state)
}

func remoteConfigValues(root *cli.RootOptions, shared cli.SharedOptions) (map[string]any, error) {
	values := map[string]any{}
	if root != nil {
		overrides, err := config.ParseOverrides(rootConfigOverridesWithFeatureToggles(*root))
		if err != nil {
			return nil, err
		}
		config.ApplyOverrides(values, overrides)
	}
	if effort := strings.TrimSpace(shared.ModelReasoningEffort); effort != "" {
		values["model_reasoning_effort"] = effort
	}
	// Rust #50811: the destination server's config decides reasoning summaries,
	// so only the client's explicit launch choices are forwarded. Generic `-c`
	// overrides are already above; a selected profile is the second launch
	// origin, so its reasoning-summary choices travel with the request too.
	config.ApplyOverrides(values, launchReasoningOverrides(root))
	// Rust #49799: only a winning launch search choice may replace the
	// destination server's default or a saved thread's search setting; a losing
	// legacy `[features] web_search*` flag is dropped from the request.
	applyWebSearchLaunchOverride(root, webSearchParamsRemote, values)
	// Rust #49876: personality travels through session configuration only when
	// the launch supplied it explicitly; the TUI state never seeds it.
	if len(values) == 0 {
		return nil, nil
	}
	return values, nil
}

func remoteStringAny(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.TrimSpace(value)
}

// remoteStringPtr keeps an optional string absent when it is empty.
func remoteStringPtr(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// remoteApprovalsReviewer reads the session reviewer the TUI state carries.
func remoteApprovalsReviewer(state *codextui.State) string {
	if state == nil {
		return ""
	}
	return strings.TrimSpace(state.ApprovalsReviewer)
}

// remoteSandboxMode maps a built-in permission profile id onto the plain
// sandbox mode the daemon parses in thread/start, thread/fork and
// turn/start. The TUI keeps the picker profile ids in its session state.
func remoteSandboxMode(value string) any {
	trimmed := strings.TrimSpace(value)
	switch trimmed {
	case chatwidget.ReadOnlyProfile, "read-only":
		return "read-only"
	case chatwidget.WorkspaceProfile, ":workspace-write", "workspace", "workspace-write", "auto":
		return "workspace-write"
	case chatwidget.DangerFullAccessProfile, "danger-full-access", "full-access":
		return "danger-full-access"
	case "":
		return nil
	default:
		return trimmed
	}
}

func remoteProtocolItemFromPayload(payload appserver.ThreadItemPayload, completed bool) protocol.ThreadItem {
	id := remotePayloadString(payload, "id")
	wireType := remotePayloadString(payload, "type")
	switch wireType {
	case "userMessage":
		item := protocol.ThreadItem{ID: id, Type: "user_message", Text: remoteUserMessageText(payload)}
		// Rust #42451: the receipt echoes clientUserMessageId so the TUI can
		// acknowledge the exact pending steer even when contents are identical.
		item.ClientID = remotePayloadString(payload, "clientId")
		if item.ClientID == "" {
			item.ClientID = remotePayloadString(payload, "client_id")
		}
		item.ImageCount = remoteUserMessageImageCount(payload)
		return item
	case "agentMessage":
		item := protocol.AgentMessageItemWithPhase(id, remotePayloadString(payload, "text"), remotePayloadString(payload, "phase"))
		// Rust v2 AgentMessage carries the async delivery marker and the
		// structured async questions (#39312/#42178); the TUI keeps the
		// questions on the item metadata for the pending-question editor.
		item.Delivery = remotePayloadString(payload, "delivery")
		if questions, ok := payload["questions"]; ok && questions != nil {
			if item.Metadata == nil {
				item.Metadata = map[string]any{}
			}
			item.Metadata["questions"] = questions
		}
		return item
	case "commandExecution":
		command := remotePayloadString(payload, "command")
		status := remotePayloadString(payload, "status")
		if !completed || status == string(appserver.CommandExecutionInProgress) {
			status = "in_progress"
		} else if status == "" {
			status = "completed"
		}
		var exitCode *int
		if value, ok := remotePayloadInt(payload, "exitCode", "exit_code"); ok {
			exitCode = &value
		}
		item := protocol.CommandExecutionItem(
			id,
			command,
			remoteFirstPayloadRawString(payload, "aggregatedOutput", "output"),
			exitCode,
			status,
		)
		item.CallID = id
		// Rust's TUI renders the app server's parsed command actions verbatim
		// (command_execution_command_and_parsed); carrying them here keeps a
		// shell alias such as `ls` Unknown under PowerShell, as in Rust.
		if actions, ok := remoteProtocolCommandActions(payload); ok {
			item.CommandActions = &actions
		}
		// Carry the command execution source so the TUI can group consecutive
		// successful Agent / unified-exec startup commands (Rust #38921).
		item.Metadata = map[string]any{"source": firstNonEmptyLocal(remotePayloadString(payload, "source"), string(appserver.CommandExecutionSourceAgent))}
		// Rust #43921: the process id lets the status row track a unified-exec
		// wait streak for the task's background terminals.
		if processID := remotePayloadString(payload, "processId"); processID != "" {
			item.Metadata["processId"] = processID
		}
		return item
	case "mcpToolCall":
		status := remotePayloadString(payload, "status")
		if !completed || status == "inProgress" {
			status = "in_progress"
		} else if status == "" {
			status = "completed"
		}
		item := protocol.MCPToolCallItem(
			id,
			remotePayloadString(payload, "server"),
			remotePayloadString(payload, "tool"),
			payload["arguments"],
			remoteMCPToolResult(payload["result"]),
			remoteMCPToolError(payload["error"]),
			status,
		)
		// Rust #61257 carries the MCP registration scope on the tool-call item
		// so the transcript can distinguish same-named environment servers.
		if environmentID := remotePayloadString(payload, "environmentId"); environmentID != "" {
			item.ServerEnvironmentID = &environmentID
		}
		return item
	case "collabAgentToolCall":
		status := remotePayloadString(payload, "status")
		if !completed || status == "inProgress" {
			status = "in_progress"
		} else if status == "" {
			status = "completed"
		}
		item := protocol.CollabToolCallItem(
			id,
			remotePayloadString(payload, "tool"),
			remoteFirstPayloadString(payload, "senderThreadId", "sender_thread_id"),
			remotePayloadStringSlice(payload, "receiverThreadIds", "receiver_thread_ids"),
			remotePayloadOptionalString(payload, "prompt"),
			remotePayloadCollabAgentStates(payload, "agentsStates", "agents_states"),
			status,
		)
		return item
	case "subAgentActivity":
		return protocol.SubAgentActivityItemWithSettings(
			id,
			remotePayloadString(payload, "kind"),
			remoteFirstPayloadString(payload, "agentThreadId", "agent_thread_id"),
			remoteFirstPayloadString(payload, "agentPath", "agent_path", "path"),
			remotePayloadOptionalString(payload, "model"),
			remotePayloadOptionalString(payload, "reasoningEffort", "reasoning_effort"),
		)
	case "webSearch", "web_search":
		action, _ := payload["action"].(map[string]any)
		return protocol.WebSearchItem(
			id,
			remotePayloadString(payload, "query"),
			action,
		)
	case "imageView", "image_view":
		return protocol.ThreadItem{
			ID:   id,
			Type: "imageView",
			Path: remotePayloadString(payload, "path"),
		}
	case "reasoning":
		// Rust #43921: a completed reasoning item carries the complete summary,
		// which a refreshed snapshot reconciles against partial live deltas.
		parts := []string{}
		for _, key := range []string{"summary", "reasoningContent", "content"} {
			parts = append(parts, remoteTUIAnyStrings(payload[key])...)
		}
		if text := remotePayloadString(payload, "text"); text != "" {
			parts = append(parts, text)
		}
		return protocol.ThreadItem{ID: id, Type: "reasoning", Text: strings.Join(parts, "\n")}
	default:
		itemType := strings.TrimSpace(wireType)
		if itemType == "" {
			itemType = "item"
		}
		return protocol.ThreadItem{
			ID:   id,
			Type: itemType,
			Text: remoteFirstPayloadString(payload, "text", "message", "review"),
		}
	}
}

func remoteUserMessageText(payload appserver.ThreadItemPayload) string {
	content, ok := payload["content"].([]any)
	if !ok {
		return remotePayloadString(payload, "text")
	}
	parts := make([]string, 0, len(content))
	for _, value := range content {
		block, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if text := remotePayloadString(block, "text"); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// remoteUserMessageImageCount counts the image parts of a committed user
// message. Together with its text this is the legacy pending-steer compare key
// used when an older app server does not echo submission IDs (Rust #42451).
func remoteUserMessageImageCount(payload appserver.ThreadItemPayload) int {
	content, ok := payload["content"].([]any)
	if !ok {
		return 0
	}
	count := 0
	for _, value := range content {
		block, ok := value.(map[string]any)
		if !ok {
			continue
		}
		switch strings.TrimSpace(remotePayloadString(block, "type")) {
		case "image", "localImage", "local_image", "input_image", "inputImage":
			count++
		}
	}
	return count
}

// remoteProtocolCommandActions decodes a commandExecution payload's
// `commandActions` array. It reports false when the payload omitted the field
// so the TUI can fall back to parsing the raw command.
func remoteProtocolCommandActions(payload map[string]any) ([]protocol.CommandAction, bool) {
	value, ok := payload["commandActions"]
	if !ok || value == nil {
		return nil, false
	}
	actionFields := func(entry any) map[string]any {
		switch typed := entry.(type) {
		case map[string]any:
			return typed
		default:
			return nil
		}
	}
	build := func(entries []any) []protocol.CommandAction {
		actions := make([]protocol.CommandAction, 0, len(entries))
		for _, entry := range entries {
			fields := actionFields(entry)
			if fields == nil {
				continue
			}
			actions = append(actions, protocol.CommandAction{
				Type:    remotePayloadString(fields, "type"),
				Command: remotePayloadString(fields, "command"),
				Name:    remotePayloadString(fields, "name"),
				Path:    remotePayloadString(fields, "path"),
				Query:   remotePayloadString(fields, "query"),
			})
		}
		return actions
	}
	switch typed := value.(type) {
	case []any:
		return build(typed), true
	case []map[string]any:
		entries := make([]any, 0, len(typed))
		for _, entry := range typed {
			entries = append(entries, entry)
		}
		return build(entries), true
	default:
		return nil, false
	}
}

func remotePayloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	value, ok := payload[key]
	if !ok || value == nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	default:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
}

func remoteFirstPayloadString(payload map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := remotePayloadString(payload, key); value != "" {
			return value
		}
	}
	return ""
}

func remoteFirstPayloadRawString(payload map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := payload[key]
		if !ok || value == nil {
			continue
		}
		if text, ok := value.(string); ok {
			if text != "" {
				return text
			}
			continue
		}
		return fmt.Sprint(value)
	}
	return ""
}

func remotePayloadInt(payload map[string]any, keys ...string) (int, bool) {
	for _, key := range keys {
		value, ok := payload[key]
		if !ok || value == nil {
			continue
		}
		switch typed := value.(type) {
		case int:
			return typed, true
		case int32:
			return int(typed), true
		case int64:
			return int(typed), true
		case float64:
			return int(typed), true
		case json.Number:
			parsed, err := strconv.Atoi(typed.String())
			return parsed, err == nil
		case string:
			parsed, err := strconv.Atoi(strings.TrimSpace(typed))
			return parsed, err == nil
		}
	}
	return 0, false
}

func remotePayloadOptionalString(payload map[string]any, keys ...string) *string {
	for _, key := range keys {
		if payload == nil || payload[key] == nil {
			continue
		}
		value := remotePayloadString(payload, key)
		if strings.HasPrefix(strings.TrimSpace(value), "gAAAA") || value == "" {
			return nil
		}
		return &value
	}
	return nil
}

func remotePayloadStringSlice(payload map[string]any, keys ...string) []string {
	for _, key := range keys {
		value, ok := payload[key]
		if !ok || value == nil {
			continue
		}
		switch typed := value.(type) {
		case []string:
			return append([]string(nil), typed...)
		case []any:
			out := make([]string, 0, len(typed))
			for _, entry := range typed {
				text := strings.TrimSpace(fmt.Sprint(entry))
				if text != "" {
					out = append(out, text)
				}
			}
			return out
		}
	}
	return []string{}
}

func remotePayloadCollabAgentStates(payload map[string]any, keys ...string) map[string]protocol.CollabAgentState {
	result := map[string]protocol.CollabAgentState{}
	for _, key := range keys {
		values, ok := payload[key].(map[string]any)
		if !ok {
			continue
		}
		for id, raw := range values {
			state := protocol.CollabAgentState{}
			if entry, ok := raw.(map[string]any); ok {
				state.Status = remotePayloadString(entry, "status")
				state.Message = remotePayloadOptionalString(entry, "message")
			}
			result[id] = state
		}
		break
	}
	return result
}

func remotePayloadJSON(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(data)
}

func remoteMCPToolResult(value any) *protocol.MCPToolResult {
	values, ok := value.(map[string]any)
	if !ok || values == nil {
		return nil
	}
	result := &protocol.MCPToolResult{
		Content: remoteAnySlice(values["content"]),
	}
	if result.Content == nil {
		result.Content = []any{}
	}
	result.Meta = values["_meta"]
	if result.Meta == nil {
		result.Meta = values["meta"]
	}
	result.StructuredContent = values["structuredContent"]
	if result.StructuredContent == nil {
		result.StructuredContent = values["structured_content"]
	}
	return result
}

func remoteMCPToolError(value any) *protocol.MCPToolError {
	if value == nil {
		return nil
	}
	if text, ok := value.(string); ok {
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return &protocol.MCPToolError{Message: strings.TrimSpace(text)}
	}
	if values, ok := value.(map[string]any); ok {
		message := remoteFirstPayloadString(values, "message", "error", "text")
		if message != "" {
			return &protocol.MCPToolError{Message: message}
		}
	}
	return &protocol.MCPToolError{Message: remotePayloadJSON(value)}
}

func remoteRequestIDString(raw json.RawMessage) (string, error) {
	var id appserver.RequestID
	if err := json.Unmarshal(raw, &id); err != nil {
		return "", err
	}
	return id.String(), nil
}

// sendRemoteNewSessionStartError reports a replacement-thread start that failed
// before any thread existed, handing the submitted message back to the composer
// (Rust #42671). A real config/read failure keeps Rust's distinct message; an
// older server without config/read still starts from the client defaults.
func sendRemoteNewSessionStartError(messages chan<- bubbletea.Msg, err error, request codextea.SubmitRequest) {
	prefix := "Failed to start a fresh session through the app server: "
	var defaultsErr *remoteNewSessionDefaultsError
	if errors.As(err, &defaultsErr) {
		prefix = "Failed to read new session defaults: "
	}
	text := strings.TrimSpace(err.Error())
	if text == "" {
		text = "remote app-server error"
	}
	if isRemoteTransportError(err) {
		messages <- codextea.AppServerDisconnectMsg{}
	}
	messages <- codextea.NewSessionStartFailedMsg{ErrorMessage: prefix + text, Request: request}
}

func sendRemoteTurnError(messages chan<- bubbletea.Msg, err error) {
	if err == nil {
		return
	}
	text := strings.TrimSpace(err.Error())
	if text == "" {
		text = "remote app-server error"
	}
	if isRemoteTransportError(err) {
		// Rust turns a transport failure into App::begin_reconnect, which
		// retires local voice media before the TUI continues offline (#52756).
		messages <- codextea.AppServerDisconnectMsg{}
	}
	messages <- codextea.ThreadEventMsg{Event: protocol.ErrorEvent(text)}
	messages <- codextea.TurnCompletedMsg{Err: errors.New(text)}
}

func formatRemoteWebSocketDialError(rawURL string, response *http.Response, err error) error {
	if response == nil {
		return fmt.Errorf("connect remote app-server websocket %s: %w", rawURL, err)
	}
	return fmt.Errorf("connect remote app-server websocket %s failed with HTTP %s: %w", rawURL, response.Status, err)
}

// retryStatusMessage mirrors Rust #59253: a stream disconnect caused by HTTP
// 429 keeps the retry counter but tells the user the server is busy instead of
// repeating the generic reconnect notice.
func retryStatusMessage(turnErr appserver.TurnError) string {
	text := strings.TrimSpace(turnErr.Message)
	if text == "" {
		text = "Reconnecting..."
	}
	attempt, isReconnect := strings.CutPrefix(text, "Reconnecting... ")
	if isReconnect && codexErrorHTTPStatusCode(turnErr.CodexErrorInfo, "responseStreamDisconnected") == 429 {
		return "Server is busy, reconnecting " + attempt
	}
	return text
}

func codexErrorHTTPStatusCode(info appserver.CodexErrorInfo, kind string) int {
	root, ok := info.(map[string]any)
	if !ok {
		return 0
	}
	payload, ok := root[kind].(map[string]any)
	if !ok {
		return 0
	}
	switch value := payload["httpStatusCode"].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case uint16:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		if parsed, err := value.Int64(); err == nil {
			return int(parsed)
		}
	}
	return 0
}
