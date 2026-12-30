package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	"github.com/google/uuid"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/doctor"
	"codex_go/envutil"
	"codex_go/eventmap"
	codexexec "codex_go/exec"
	"codex_go/execpolicy"
	"codex_go/features"
	"codex_go/mcp"
	modelpkg "codex_go/model"
	codexnetwork "codex_go/network"
	"codex_go/plugin"
	promptctx "codex_go/prompt"
	"codex_go/protocol"
	"codex_go/rollout"
	"codex_go/runtimeauth"
	"codex_go/sandbox"
	"codex_go/session"
	usershell "codex_go/shell"
	"codex_go/state"
	"codex_go/tool"
	codextui "codex_go/tui"
	tuiapp "codex_go/tui/app"
	bottompane "codex_go/tui/bottom_pane"
	chatwidget "codex_go/tui/chatwidget"
	historycell "codex_go/tui/history_cell"
	idecontext "codex_go/tui/ide_context"
	"codex_go/tui/markdown"
	tuistatus "codex_go/tui/status"
	codextea "codex_go/tui/tea"
	"codex_go/turn"
	"codex_go/worktree"
)

const remoteAddressUsage = "expected `ws://host:port`, `wss://host:port`, `unix://`, or `unix://PATH`"

type interactiveSession struct {
	Root     cli.RootOptions
	Runner   *codexexec.Runner
	Reader   *bufio.Scanner
	Stdout   io.Writer
	Stderr   io.Writer
	ThreadID string
	UI       *codextui.State
}

// interactiveExternalEditorDirectoryHandler resolves a protected directory for
// external editor buffer files from the effective filesystem sandbox policy
// (Rust 73abda8bfe, #38830): the configured Codex home, the default Codex
// home, and a workspace fallback are tried in order, rejecting candidates the
// policy exposes as writable.
func interactiveExternalEditorDirectoryHandler(root *cli.RootOptions, codexHome string) codextea.ExternalEditorDirectoryFunc {
	return func(cwd string) (string, error) {
		loaded, err := config.LoadEffectiveWithOptions(codexHome, interactiveKeymapLoadOptions(root))
		if err != nil {
			return "", err
		}
		resolution, err := loaded.ResolveSandboxPermissionProfile("", cwd)
		if err != nil {
			return "", err
		}
		if resolution == nil || resolution.Profile == nil {
			return "", nil
		}
		policy := resolution.Profile.LegacySandboxPolicy()
		candidates := []string{codexHome}
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			candidates = append(candidates, filepath.Join(home, ".gcode"))
		}
		if runtime.GOOS != "windows" && strings.TrimSpace(cwd) != "" {
			candidates = append(candidates, filepath.Join(cwd, ".gcode"))
		}
		return codextea.EditorDirectory(candidates, policy, cwd)
	}
}

// interactiveWorkingDirectoryChangeHandler mirrors Rust change_working_directory
// (#38894): fork the current local thread at the new cwd (preserving
// conversation history), patch the fork's cwd, archive the old thread, and
// return the replacement session summary for the TUI to attach.
// interactiveWorktreeSettings resolves the managed-worktree configuration for
// the local session. Rust #54175 retired the `worktrees` feature flag, so
// managed worktrees are always available locally and only the desktop worktree
// pool settings are resolved (Rust #43120).
// interactiveStartupConfigWarnings reports the app-server config warnings known
// when the local TUI starts - the requirement-driven startup warnings plus the
// ignored-configuration notice - which the TUI coalesces into its startup
// warnings entry (Rust config.startup_warnings -> ConfigWarning notifications).
func interactiveStartupConfigWarnings(codexHome string, cwd string, theme string) []string {
	return interactiveStartupConfigWarningsWithNFS(codexHome, cwd, theme, nfsMigrationStartupWarning)
}

// interactiveStartupConfigWarningsWithNFS keeps the NFS probe injectable so
// tests can pin the coalesced rendering without depending on the host mount.
func interactiveStartupConfigWarningsWithNFS(codexHome string, cwd string, theme string, nfsWarning func(string) string) []string {
	service := config.NewConfigService(codexHome)
	warnings := service.StartupWarningsForCWD(cwd)
	if ignored := strings.TrimSpace(service.IgnoredSettingsWarning(cwd)); ignored != "" {
		warnings = append(warnings, ignored)
	}
	// Rust validates the final config's `tui.theme` when the TUI applies the
	// syntax-highlight override and pushes the notice into the same startup
	// warnings list.
	if themeWarning := codextui.ThemeStartupWarning(theme, codexHome); themeWarning != "" {
		warnings = append(warnings, themeWarning)
	}
	// Rust #57226 inserts the Linux-only NFS migration warning into the same
	// coalesced startup warnings entry, but only for local workspaces.
	if nfsWarning != nil {
		if warning := nfsWarning(codexHome); warning != "" {
			warnings = append(warnings, warning)
		}
	}
	return warnings
}

// interactiveStartupDeprecationMessages resolves the deprecated configuration
// features the local session uses and yields one TUI deprecation-notice event
// per usage (Rust #47065: core SessionConfiguration emits
// EventMsg::DeprecationNotice for config.features.legacy_feature_usages(), the
// app-server relays it as a deprecationNotice notification, and the TUI inserts
// it through the deduplicating history path).
func interactiveStartupDeprecationMessages(root *cli.RootOptions, codexHome string, cwd string) []bubbletea.Msg {
	loaded, err := config.LoadEffectiveWithOptions(codexHome, interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return nil
	}
	usages := loaded.LegacyFeatureUsages()
	messages := make([]bubbletea.Msg, 0, len(usages))
	for _, usage := range usages {
		notice := features.NoticeForLegacyFeatureUsage(usage)
		messages = append(messages, codextea.ThreadEventMsg{Event: protocol.DeprecationNotice(notice.Summary, notice.Details)})
	}
	return messages
}

// interactiveStartupMessages prepends the startup deprecation notices to the
// MCP startup stream so the TUI consumes both through the same message channel
// as the server-delivered events.
func interactiveStartupMessages(ctx context.Context, stream <-chan bubbletea.Msg, prefix []bubbletea.Msg) <-chan bubbletea.Msg {
	if len(prefix) == 0 {
		return stream
	}
	if ctx == nil {
		ctx = context.Background()
	}
	messages := make(chan bubbletea.Msg, len(prefix)+2)
	go func() {
		defer close(messages)
		for _, message := range prefix {
			select {
			case messages <- message:
			case <-ctx.Done():
				return
			}
		}
		if stream == nil {
			return
		}
		for message := range stream {
			select {
			case messages <- message:
			case <-ctx.Done():
				return
			}
		}
	}()
	return messages
}

func interactiveWorktreeSettings(root *cli.RootOptions) (worktree.WorktreeSettings, bool) {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil {
		return worktree.WorktreeSettings{}, false
	}
	desktop, _ := loaded.Values["desktop"].(map[string]any)
	settings, err := worktree.FromDesktopConfig(auth.DefaultCodexHome(), desktop)
	if err != nil {
		return worktree.WorktreeSettings{}, false
	}
	return settings, true
}

// interactiveWorktreeOwnerLookup resolves a managed worktree's recorded owner
// thread to the metadata the browser displays.
func interactiveWorktreeOwnerLookup(threadID string) (codextui.WorktreeOwnerLookup, bool) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return codextui.WorktreeOwnerLookup{}, false
	}
	store := newSessionStore()
	record, err := store.Read(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return codextui.WorktreeOwnerLookup{}, false
	}
	summary := firstSessionSummary(store, record)
	if summary == nil {
		return codextui.WorktreeOwnerLookup{}, false
	}
	return codextui.WorktreeOwnerLookup{
		ID:        summary.ThreadID,
		Name:      summary.Title,
		Preview:   summary.Preview,
		UpdatedAt: summary.UpdatedAt.Unix(),
		Archived:  summary.Archived,
	}, true
}

// interactiveStartManagedWorktreeHandler creates a managed checkout and opens
// the requested conversation inside it, binding the created thread to the
// worktree so the browser can offer it later (Rust #43120).
func interactiveStartManagedWorktreeHandler(settings worktree.WorktreeSettings) codextea.StartManagedWorktreeFunc {
	return func(mode string, name string, cwd string, threadID string) (codextea.SessionResumeResponse, error) {
		cwd = strings.TrimSpace(cwd)
		threadID = strings.TrimSpace(threadID)
		if cwd == "" {
			return codextea.SessionResumeResponse{}, errors.New("managed worktrees require a working directory")
		}
		manager := worktree.NewWorktreeManager(settings)
		created, err := manager.Create(cwd, "")
		if err != nil {
			return codextea.SessionResumeResponse{}, err
		}
		store := newSessionStore()
		var record *session.Record
		if mode == "new" {
			record, err = createManagedWorktreeSession(store, created.CWD, name)
		} else {
			if threadID == "" {
				_ = manager.Remove(created.Root)
				return codextea.SessionResumeResponse{}, errors.New("continuing a conversation requires a thread id")
			}
			record, err = store.Fork(session.ThreadID(threadID), session.ForkOptions{
				Mode:  session.ForkAll,
				Title: strings.TrimSpace(name),
			})
			if err == nil {
				worktreeCWD := created.CWD
				record, err = store.UpdateMetadata(record.ID, &session.MetadataPatch{CWD: &worktreeCWD}, false)
			}
		}
		if err != nil {
			_ = manager.Remove(created.Root)
			return codextea.SessionResumeResponse{}, err
		}
		if err := manager.BindThread(created.Root, string(record.ID)); err != nil {
			_ = manager.Remove(created.Root)
			return codextea.SessionResumeResponse{}, err
		}
		return codextea.SessionResumeResponse{
			Summary:  firstSessionSummary(store, record),
			Messages: interactiveSessionMessagesFromRecord(record, reasoningProjectionChatWidget, false),
			Status:   "idle",
		}, nil
	}
}

// createManagedWorktreeSession starts a fresh thread rooted at the created
// checkout.
func createManagedWorktreeSession(store *session.Store, cwd string, name string) (*session.Record, error) {
	now := time.Now().UTC()
	threadID, err := uuid.NewV7()
	if err != nil {
		threadID = uuid.New()
	}
	record := &session.Record{
		ID:        session.ThreadID(threadID.String()),
		Title:     strings.TrimSpace(name),
		CreatedAt: now,
		UpdatedAt: now,
		Metadata: session.Metadata{
			CWD:    strings.TrimSpace(cwd),
			Source: "cli",
		},
	}
	if err := store.Create(record); err != nil {
		return nil, err
	}
	return record, nil
}

// interactiveAppServerDisplayAddress renders the /status Server row address
// (Rust #46905). Unix sockets keep the unix:// scheme; WebSocket URLs lose
// credentials, query parameters, and fragments before display.
func interactiveAppServerDisplayAddress(endpoint *appserverdaemon.RemoteAppServerEndpoint) string {
	if endpoint == nil {
		return ""
	}
	switch endpoint.Kind {
	case appserverdaemon.RemoteEndpointUnixSocket:
		if path := strings.TrimSpace(endpoint.SocketPath); path != "" {
			return "unix://" + path
		}
	case appserverdaemon.RemoteEndpointWebSocket:
		if address, ok := tuistatus.SanitizedWebSocketDisplayAddress(endpoint.WebSocketURL); ok {
			return address
		}
		return strings.TrimSpace(endpoint.WebSocketURL)
	}
	return strings.TrimSpace(endpoint.String())
}

// interactiveAppServerDisplayVersion formats the server version exactly as the
// /status card expects.
func interactiveAppServerDisplayVersion(version string) string {
	version = strings.TrimSpace(version)
	if version == "" {
		return "unknown"
	}
	if strings.HasPrefix(version, "v") {
		return version
	}
	return "v" + version
}

func interactiveWorkingDirectoryChangeHandler(root *cli.RootOptions) codextea.WorkingDirectoryChangeFunc {
	return func(threadID string, cwd string) (*codextui.SessionSummary, error) {
		store := newSessionStore()
		threadID = strings.TrimSpace(threadID)
		cwd = strings.TrimSpace(cwd)
		if threadID == "" {
			return nil, errors.New("working directory change requires a thread id")
		}
		if cwd == "" {
			return nil, errors.New("working directory change requires a directory")
		}
		if info, err := os.Stat(cwd); err != nil {
			return nil, fmt.Errorf("cannot access directory %s: %w", cwd, err)
		} else if !info.IsDir() {
			return nil, fmt.Errorf("not a directory: %s", cwd)
		}
		approvalPolicy, activeProfile, sandboxPolicy, err := interactiveDirectoryPermissions(root, cwd)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve permissions for %s: %w", cwd, err)
		}
		record, err := store.Fork(session.ThreadID(threadID), session.ForkOptions{Mode: session.ForkAll})
		if err != nil {
			return nil, fmt.Errorf("failed to change directory: %w", err)
		}
		patch := &session.MetadataPatch{
			CWD: &cwd, ApprovalPolicy: &approvalPolicy,
			ActivePermissionProfile: &activeProfile, SandboxPolicy: &sandboxPolicy,
		}
		if _, err := store.UpdateMetadata(record.ID, patch, false); err != nil {
			_ = store.Delete(record.ID)
			return nil, fmt.Errorf("failed to change directory: %w", err)
		}
		// Preserve the old thread as archived so the replacement session
		// becomes the active one, mirroring Rust's thread_archive step.
		if err := store.Archive(session.ThreadID(threadID)); err != nil && !errors.Is(err, session.ErrThreadNotFound) {
			_ = store.Delete(record.ID)
			return nil, fmt.Errorf("failed to change directory: %w", err)
		}
		updated, err := store.Read(record.ID, false, true)
		if err != nil {
			return nil, fmt.Errorf("failed to change directory: %w", err)
		}
		return firstSessionSummary(store, updated), nil
	}
}

// interactivePermissionLoadOptions captures the embedded session's effective
// configuration for one permission resolution: the keymap/CLI options plus the
// launch flags that select a sandbox mode or approval policy.
func interactivePermissionLoadOptions(root *cli.RootOptions, cwd string) *config.EffectiveOptions {
	options := interactiveKeymapLoadOptions(root)
	effective := &config.EffectiveOptions{}
	if options != nil {
		*effective = *options
		effective.RawOverrides = append([]string(nil), options.RawOverrides...)
	}
	effective.CWD = cwd
	if root != nil {
		if value := strings.TrimSpace(root.Shared.Sandbox); value != "" {
			effective.RawOverrides = append(effective.RawOverrides, "sandbox_mode="+strconv.Quote(value))
		}
		if value := strings.TrimSpace(root.Shared.ApprovalPolicy); value != "" {
			effective.RawOverrides = append(effective.RawOverrides, "approval_policy="+strconv.Quote(value))
		}
		if root.Shared.DangerouslyBypassApprovalsAndSandbox {
			effective.RawOverrides = append(effective.RawOverrides,
				"approval_policy="+strconv.Quote(string(sandbox.ApprovalNever)),
				"sandbox_mode="+strconv.Quote(string(sandbox.SandboxDangerFullAccess)))
		}
	}
	return effective
}

// interactiveDirectoryPermissions resolves the permissions the embedded TUI
// will use after /cd. Rust #59369 forks with the current configuration for an
// embedded session, while remote sessions keep the source thread's saved
// permissions. A fresh directory with no explicit profile uses the same
// read-only default as the runtime.
func interactiveDirectoryPermissions(root *cli.RootOptions, cwd string) (string, string, string, error) {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactivePermissionLoadOptions(root, cwd))
	if err != nil {
		return "", "", "", err
	}
	resolution, err := loaded.ResolveSandboxPermissionProfile("", cwd)
	if err != nil {
		return "", "", "", err
	}
	if resolution == nil {
		if loaded.Values == nil {
			loaded.Values = map[string]any{}
		}
		loaded.Values["sandbox_mode"] = string(sandbox.SandboxReadOnly)
		resolution, err = loaded.ResolveSandboxPermissionProfile("", cwd)
		if err != nil {
			return "", "", "", err
		}
	}
	if resolution == nil || resolution.Profile == nil {
		return "", "", "", errors.New("current permission profile is unavailable")
	}
	approval := strings.TrimSpace(interactiveStringFromConfig(loaded.Values, "approval_policy"))
	if approval == "" {
		approval = string(sandbox.ApprovalOnRequest)
	}
	activeProfile := strings.TrimSpace(resolution.ID)
	sandboxPolicy := ""
	if policy := resolution.Profile.LegacySandboxPolicy(); policy != nil {
		sandboxPolicy = string(policy.Kind)
	}
	return approval, activeProfile, sandboxPolicy, nil
}

// interactiveSidebarPreviewPermissions resolves the calling thread's read
// permissions for a model-requested preview (Rust #63184
// sidebar_document/model_read.rs reads with the thread's own profile and
// workspace roots). An unavailable profile falls back to the runtime's
// read-only default, so a preview never widens what the session may read.
func interactiveSidebarPreviewPermissions(root *cli.RootOptions) sidebarPreviewPermissions {
	return func(cwd string) (*sandbox.PermissionProfile, []string, error) {
		loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactivePermissionLoadOptions(root, cwd))
		if err != nil {
			return nil, nil, err
		}
		resolution, err := loaded.ResolveSandboxPermissionProfile("", cwd)
		if err != nil {
			return nil, nil, err
		}
		if resolution == nil {
			if loaded.Values == nil {
				loaded.Values = map[string]any{}
			}
			loaded.Values["sandbox_mode"] = string(sandbox.SandboxReadOnly)
			resolution, err = loaded.ResolveSandboxPermissionProfile("", cwd)
			if err != nil {
				return nil, nil, err
			}
		}
		if resolution == nil || resolution.Profile == nil {
			return nil, nil, errors.New("current permission profile is unavailable")
		}
		roots := append([]string(nil), resolution.WorkspaceRoots...)
		if len(roots) == 0 && strings.TrimSpace(cwd) != "" {
			roots = []string{strings.TrimSpace(cwd)}
		}
		return resolution.Profile, roots, nil
	}
}

type interactiveTurnRunner interface {
	RunContext(ctx context.Context, req *codexexec.Request, stdin io.Reader, stdout, stderr io.Writer) (*codexexec.Result, error)
}

type interactiveApprovalBroker struct {
	mu               sync.Mutex
	next             int
	pending          map[string]chan codextea.ModalResponse
	approvedCommands map[string]struct{}
	approvedPrefixes [][]string
	// persistPrefixRule appends an approved command prefix to the exec policy,
	// mirroring Rust's Session::persist_execpolicy_amendment. Nil keeps the
	// approval in memory only (tests and hosts without a Codex home).
	persistPrefixRule func([]string) error
	// interruptTurn aborts the turn that owns a cancelled approval, mirroring
	// Rust's ReviewDecision::Abort. Nil leaves the turn running.
	interruptTurn func(string)
}

// interactiveElicitationBroker owns the in-process MCP elicitation publish/wait
// path. It mirrors the Rust codex-mcp ElicitationRequestRouter (Rust #51611):
// a published request keeps exactly one waiter, and when that waiter goes away,
// response delivery fails, or the broker closes, the prompt is abandoned
// exactly once so the consumer stops waiting for an answer that can never
// arrive.
type interactiveElicitationBroker struct {
	mu      sync.Mutex
	next    int
	closed  bool
	pending map[string]*pendingInteractiveElicitation
	// userVerification is the #43708 attempt ledger for published
	// user-verification elicitations. It keeps the approved parameters apart
	// from the view and rejects duplicate or stale attempts.
	userVerification *UserVerificationRequests
	// userVerificationProvider signs an accepted challenge. A nil provider (a
	// build without a native backend) keeps reporting providerUnavailable
	// without publishing a prompt that could never be answered.
	userVerificationProvider interactiveUserVerificationProvider
}

// pendingInteractiveElicitation is one published, unanswered MCP elicitation.
// send is retained so an abandonment can reach the same consumer the request
// was published to. abandoned is closed when the request can no longer be
// answered, which releases the waiting handler.
type pendingInteractiveElicitation struct {
	responses  chan codextea.ModalResponse
	abandoned  chan struct{}
	send       func(bubbletea.Msg)
	serverName string
	requestID  string
	// published is set once the request event has been handed to the consumer.
	// It mirrors Rust #51611, which only abandons requests that were actually
	// published through an abandonment-eligible source.
	published bool
}

// ErrInteractiveElicitationClosed reports a request refused after the broker
// closed during shutdown, mirroring Rust #51611's "reject new requests on
// unbounded sources" once the router is closing or closed.
var ErrInteractiveElicitationClosed = errors.New("elicitation request router closed")

// ErrInteractiveElicitationAbandoned reports a published elicitation whose
// waiter was released without a response, mirroring Rust #51611's abandoned
// request future.
var ErrInteractiveElicitationAbandoned = errors.New("elicitation request abandoned")

type interactiveUserInputBroker struct {
	mu      sync.Mutex
	next    int
	pending map[string]chan codextea.ModalResponse
}

type interactiveInterruptController struct {
	mu               sync.Mutex
	cancel           context.CancelFunc
	seq              int64
	threadID         string
	turnID           string
	steerMailbox     *turn.SteerMailbox
	steerReceiptSink func(protocol.ThreadItem)
}

func newInteractiveApprovalBroker() *interactiveApprovalBroker {
	return &interactiveApprovalBroker{
		pending:          map[string]chan codextea.ModalResponse{},
		approvedCommands: map[string]struct{}{},
	}
}

func newInteractiveElicitationBroker() *interactiveElicitationBroker {
	return &interactiveElicitationBroker{
		pending:          map[string]*pendingInteractiveElicitation{},
		userVerification: &UserVerificationRequests{},
	}
}

// setUserVerificationProvider installs the local signer. The embedded TUI wires
// the in-process app-server provider; tests install a stub.
func (b *interactiveElicitationBroker) setUserVerificationProvider(provider interactiveUserVerificationProvider) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.userVerificationProvider = provider
	b.mu.Unlock()
}

func (b *interactiveElicitationBroker) userVerificationAvailable() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	provider := b.userVerificationProvider
	b.mu.Unlock()
	return provider != nil && provider.Available()
}

func newInteractiveUserInputBroker() *interactiveUserInputBroker {
	return &interactiveUserInputBroker{pending: map[string]chan codextea.ModalResponse{}}
}

func newInteractiveInterruptController() *interactiveInterruptController {
	return &interactiveInterruptController{steerMailbox: turn.NewSteerMailbox()}
}

func (c *interactiveInterruptController) begin(parent context.Context) (context.Context, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if c == nil {
		return ctx, cancel
	}
	c.mu.Lock()
	c.seq++
	token := c.seq
	c.cancel = cancel
	c.mu.Unlock()
	done := func() {
		threadID := ""
		turnID := ""
		mailbox := (*turn.SteerMailbox)(nil)
		c.mu.Lock()
		if c.seq == token {
			threadID = c.threadID
			turnID = c.turnID
			mailbox = c.steerMailbox
			c.cancel = nil
			c.threadID = ""
			c.turnID = ""
		}
		c.mu.Unlock()
		if mailbox != nil && threadID != "" && turnID != "" {
			mailbox.Clear(&turn.SteerDrainParams{ThreadID: threadID, TurnID: turnID})
		}
		cancel()
	}
	return ctx, done
}

func (c *interactiveInterruptController) setActive(threadID string, turnID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.threadID = strings.TrimSpace(threadID)
	c.turnID = strings.TrimSpace(turnID)
	c.mu.Unlock()
}

func (c *interactiveInterruptController) setSteerReceiptSink(sink func(protocol.ThreadItem)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.steerReceiptSink = sink
	c.mu.Unlock()
}

func (c *interactiveInterruptController) clearSteerReceiptSink() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.steerReceiptSink = nil
	c.mu.Unlock()
}

func (c *interactiveInterruptController) steer(request codextea.SubmitRequest, cwd string) error {
	if c == nil {
		return errors.New("no active turn to steer")
	}
	c.mu.Lock()
	threadID := c.threadID
	turnID := c.turnID
	mailbox := c.steerMailbox
	receiptSink := c.steerReceiptSink
	c.mu.Unlock()
	if threadID == "" || turnID == "" || mailbox == nil {
		return errors.New("no active turn to steer")
	}
	inputs := interactiveSubmitInputs(request)
	prompt := strings.TrimSpace(request.Prompt)
	if request.IDEContext != nil {
		if prompt != "" {
			inputs = append([]turn.TurnUserInput{{
				Type:         "text",
				Text:         prompt,
				TextElements: turnTextElementsFromComposer(request.TextElements),
			}}, inputs...)
			prompt = ""
		}
		idecontext.ApplyIDEContextToUserInput(request.IDEContext, &inputs)
	} else if prompt != "" {
		inputs = append(inputs, turn.TurnUserInput{
			Type:         "text",
			Text:         prompt,
			TextElements: turnTextElementsFromComposer(request.TextElements),
		})
		prompt = ""
	}
	inputs = applySubmitTaskReferences(inputs, request.MentionBindings, threadID)
	admittedUUID := newInteractiveUserItemUUID()
	item := codexexec.UserMessageInputItemFromTurnInputs(prompt, inputs, cwd, protocol.AdmittedUserInputItemID(admittedUUID))
	if item == nil {
		return errors.New("steer input must not be empty")
	}
	clientID := strings.TrimSpace(request.ClientID)
	if err := mailbox.Enqueue(&turn.SteerEnqueueParams{
		ThreadID:            threadID,
		TurnID:              turnID,
		InputItems:          []any{item},
		ClientUserMessageID: clientID,
	}); err != nil {
		return err
	}
	if receiptSink != nil {
		userItem := protocol.ThreadItem{
			ID:       admittedUUID,
			Type:     "user_message",
			Text:     strings.TrimSpace(prompt),
			ClientID: clientID,
		}
		receiptSink(userItem)
	}
	return nil
}

func newInteractiveUserItemUUID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

func (c *interactiveInterruptController) interruptCommand() bubbletea.Cmd {
	return func() bubbletea.Msg {
		if c == nil || !c.interrupt() {
			return codextea.TurnInterruptedMsg{Err: errors.New("no active turn to interrupt")}
		}
		return codextea.TurnInterruptedMsg{}
	}
}

func (c *interactiveInterruptController) interrupt() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// interruptThread cancels the controller's in-flight turn when it belongs to
// threadID, clearing the tracking state so a later steer cannot target the
// interrupted turn. Rust's `App::active_turn_id_for_thread` performs the same
// thread-scoped lookup before it interrupts a side thread (tui/src/app/side.rs
// :549-558, called from discard_side_thread at tui/src/app/side.rs:428/433), and
// the embedded TUI drives side turns through this same in-process controller
// (interactiveTurnCommandWithRequest), so a side close has to interrupt the turn
// it owns. The interrupt is best effort, like Rust's
// `discard_side_thread_in_background` (tui/src/app/side.rs:450/459): a side
// conversation without a running turn is not an error.
func (c *interactiveInterruptController) interruptThread(threadID string) bool {
	if c == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	c.mu.Lock()
	if c.threadID != threadID {
		c.mu.Unlock()
		return false
	}
	cancel := c.cancel
	turnID := c.turnID
	mailbox := c.steerMailbox
	c.cancel = nil
	c.threadID = ""
	c.turnID = ""
	c.steerReceiptSink = nil
	c.mu.Unlock()
	// begin()'s done() drains the steer mailbox of the finishing turn; keep that
	// guarantee when the interrupt short-circuits the turn.
	if mailbox != nil && turnID != "" {
		mailbox.Clear(&turn.SteerDrainParams{ThreadID: threadID, TurnID: turnID})
	}
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// interactiveLocalSideClose is the embedded TUI's OnCloseSide handler. Rust's
// `App::discard_side_thread` interrupts the side thread's running turn before it
// discards the thread, because an abandoned thread only unloads once it is
// inactive; the embedded TUI has the same requirement, since its side turn runs
// on the in-process exec runner and the interrupt controller is its only
// cancellation path. Deleting the session record without the interrupt would
// leave the turn running against a thread that no longer exists.
func interactiveLocalSideClose(interrupts *interactiveInterruptController, coordinator *interactiveLocalSideCoordinator) codextea.SideCloseFunc {
	return func(params codextea.SideCloseParams) (codextea.SideCloseResponse, error) {
		interrupts.interruptThread(params.SideThreadID)
		return coordinator.Close(params)
	}
}

func (b *interactiveApprovalBroker) shellApprovalFunc(send func(bubbletea.Msg)) tool.ShellApprovalFunc {
	return b.shellApprovalFuncForThread("", send)
}

// shellApprovalFuncForThread stamps the approval with the thread that asked
// for it, so a request from an inactive thread waits for that thread instead
// of covering the active conversation (Rust #58720).
func (b *interactiveApprovalBroker) shellApprovalFuncForThread(threadID string, send func(bubbletea.Msg)) tool.ShellApprovalFunc {
	return func(ctx context.Context, request *tool.ShellApprovalRequest) (tool.ShellApprovalDecision, error) {
		if b == nil {
			return tool.ShellApprovalDecision{}, nil
		}
		if b.sessionApproved(request.Request) {
			return tool.ShellApprovalDecision{Approved: true, AllowSession: true}, nil
		}
		if send == nil {
			return tool.ShellApprovalDecision{}, errors.New("approval UI is unavailable")
		}
		id, responses := b.registerRequest()
		send(codextea.ApprovalRequestMsg{
			ID:                 id,
			ThreadID:           strings.TrimSpace(threadID),
			Title:              "Would you like to run the following command?",
			Body:               interactiveShellApprovalBody(request),
			Command:            interactiveShellApprovalCommand(request),
			Options:            interactiveShellApprovalOptions(request),
			CallID:             interactiveShellApprovalCallID(request),
			CommandApproval:    interactiveShellApprovalHasCommandRow(request),
			SandboxDenialRetry: interactiveShellApprovalIsSandboxRetry(request),
		})
		select {
		case response := <-responses:
			if approvalResponseAborts(response) {
				send(codextea.ApprovalDecisionMsg{
					ThreadID:           strings.TrimSpace(threadID),
					CallID:             firstNonEmptyLocal(strings.TrimSpace(response.CommandCallID), interactiveShellApprovalCallID(request)),
					Command:            interactiveShellApprovalArgv(request),
					CommandDisplay:     interactiveShellApprovalCommand(request),
					Decision:           historycell.ReviewAbort,
					HasCommandRow:      response.HasCommandRow,
					SandboxDenialRetry: response.SandboxDenialRetry || interactiveShellApprovalIsSandboxRetry(request),
				})
				if b.interruptTurn != nil {
					b.interruptTurn(strings.TrimSpace(threadID))
				}
			}
			decision := b.approvalDecision(response, request.Request, send)
			if decision.Approved {
				reviewDecision := historycell.ReviewApproved
				switch response.OptionID {
				case "allow_session":
					reviewDecision = historycell.ReviewApprovedForSession
				case "allow_prefix":
					reviewDecision = historycell.ReviewApprovedExecpolicyAmendment
				}
				send(codextea.ApprovalDecisionMsg{
					ThreadID:           strings.TrimSpace(threadID),
					CallID:             firstNonEmptyLocal(strings.TrimSpace(response.CommandCallID), interactiveShellApprovalCallID(request)),
					Command:            interactiveShellApprovalArgv(request),
					CommandDisplay:     interactiveShellApprovalCommand(request),
					Decision:           reviewDecision,
					HasCommandRow:      response.HasCommandRow,
					SandboxDenialRetry: response.SandboxDenialRetry || interactiveShellApprovalIsSandboxRetry(request),
				})
			}
			return decision, nil
		case <-ctx.Done():
			b.forgetRequest(id)
			return tool.ShellApprovalDecision{}, ctx.Err()
		}
	}
}

func (b *interactiveApprovalBroker) respond(response codextea.ModalResponse) {
	if b == nil {
		return
	}
	b.mu.Lock()
	ch := b.pending[response.ID]
	delete(b.pending, response.ID)
	b.mu.Unlock()
	if ch != nil {
		ch <- response
		close(ch)
	}
}

func (b *interactiveApprovalBroker) registerRequest() (string, <-chan codextea.ModalResponse) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	id := fmt.Sprintf("approval-%d", b.next)
	ch := make(chan codextea.ModalResponse, 1)
	b.pending[id] = ch
	return id, ch
}

func (b *interactiveApprovalBroker) forgetRequest(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.pending, id)
}

// pendingCount reports the approvals still waiting for an answer.
func (b *interactiveApprovalBroker) pendingCount() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

func (b *interactiveApprovalBroker) sessionApproved(request *tool.ShellRequest) bool {
	if b == nil || request == nil {
		return false
	}
	key := tool.ShellApprovalKey(request)
	b.mu.Lock()
	defer b.mu.Unlock()
	if key != "" {
		if _, ok := b.approvedCommands[key]; ok {
			return true
		}
	}
	for _, prefix := range b.approvedPrefixes {
		if tool.ShellApprovalMatchesPrefix(request, prefix) {
			return true
		}
	}
	return false
}

func (b *interactiveApprovalBroker) approvalDecision(response codextea.ModalResponse, request *tool.ShellRequest, send func(bubbletea.Msg)) tool.ShellApprovalDecision {
	if response.Cancelled {
		return tool.ShellApprovalDecision{}
	}
	switch response.OptionID {
	case "allow_once":
		return tool.ShellApprovalDecision{Approved: true}
	case "allow_session":
		key := tool.ShellApprovalKey(request)
		b.mu.Lock()
		if key != "" {
			b.approvedCommands[key] = struct{}{}
		}
		b.mu.Unlock()
		return tool.ShellApprovalDecision{Approved: true, AllowSession: true}
	case "allow_prefix":
		if request == nil || len(request.PrefixRule) == 0 {
			return tool.ShellApprovalDecision{}
		}
		prefix := append([]string(nil), request.PrefixRule...)
		if err := b.persistPrefix(prefix); err != nil {
			// Rust resolve_exec_approval warns and still approves the call, and
			// the failed amendment leaves the in-memory policy unchanged.
			if send != nil {
				send(codextea.WarningEventMsg{Message: "Failed to apply execpolicy amendment: " + err.Error()})
			}
			return tool.ShellApprovalDecision{Approved: true}
		}
		b.mu.Lock()
		b.approvedPrefixes = append(b.approvedPrefixes, prefix)
		b.mu.Unlock()
		return tool.ShellApprovalDecision{Approved: true}
	default:
		return tool.ShellApprovalDecision{}
	}
}

func (b *interactiveApprovalBroker) persistPrefix(prefix []string) error {
	if b == nil || b.persistPrefixRule == nil {
		return nil
	}
	return b.persistPrefixRule(prefix)
}

// approvalResponseAborts reports the answers that map to Rust's
// ReviewDecision::Abort: the menu's "No, and tell Codex what to do differently"
// and a dismissed modal.
func approvalResponseAborts(response codextea.ModalResponse) bool {
	if response.Cancelled {
		return true
	}
	switch response.OptionID {
	case "deny", "cancel":
		return true
	default:
		return false
	}
}

func (b *interactiveElicitationBroker) mcpElicitationFunc(send func(bubbletea.Msg)) mcp.MCPElicitationHandlerFunc {
	return func(ctx context.Context, request *mcp.MCPElicitationRequest) (*mcp.MCPElicitationResponse, error) {
		if b == nil || request == nil {
			return &mcp.MCPElicitationResponse{Action: mcp.MCPElicitationActionCancel}, nil
		}
		// Rust #43708: a local build without a native backend still reports
		// providerUnavailable, but a build that can sign publishes the prompt
		// and resolves it through the same attempt ledger as the remote TUI.
		if mcp.IsUserVerificationElicitation(request) && !b.userVerificationAvailable() {
			return &mcp.MCPElicitationResponse{
				Action: mcp.MCPElicitationActionCancel,
				Meta:   mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonProviderUnavailable),
			}, nil
		}
		if send == nil {
			return &mcp.MCPElicitationResponse{Action: mcp.MCPElicitationActionCancel}, nil
		}
		serverName := strings.TrimSpace(request.ServerName)
		requestID := interactiveMCPRequestID(request)
		id, responses, entry, err := b.registerRequest(send, serverName, requestID)
		if err != nil {
			return nil, err
		}
		send(codextea.ElicitationRequestMsg{
			ID:              id,
			ServerName:      serverName,
			RequestID:       requestID,
			ThreadID:        request.ThreadID,
			TurnID:          request.TurnID,
			Title:           request.Title,
			Mode:            request.Mode,
			Description:     request.Description,
			Challenge:       request.Challenge,
			Message:         request.Message,
			URL:             request.URL,
			RequestedSchema: request.RequestedSchema,
			Meta:            interactiveMCPMetaMap(request.Meta),
		})
		if !b.markPublished(id, entry) {
			return nil, ErrInteractiveElicitationAbandoned
		}
		userVerification := mcp.IsUserVerificationElicitation(request)
		if userVerification {
			// Rust #43708: keep the approved parameters apart from the view so
			// the resolution path never signs a redrawn prompt.
			b.userVerification.NoteRequest(serverName, requestID, UserVerificationParams{
				Title:       strings.TrimSpace(request.Title),
				Description: strings.TrimSpace(request.Description),
				Challenge:   strings.TrimSpace(request.Challenge),
			})
		}
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case response := <-responses:
			if userVerification {
				if !response.Cancelled && response.Elicitation != nil &&
					mcpElicitationAction(response.Elicitation.Action) == mcp.MCPElicitationActionAccept {
					return b.userVerificationAccept(ctx, request, serverName, requestID), nil
				}
				b.userVerification.Remove(serverName, requestID)
			}
			return b.elicitationResponse(response, mcpElicitationToolApproval(request.Meta), userVerification), nil
		case <-entry.abandoned:
			if userVerification {
				b.userVerification.Remove(serverName, requestID)
			}
			return nil, ErrInteractiveElicitationAbandoned
		case <-ctx.Done():
			// The waiter is dropped: signal the abandonment so the TUI drops a
			// prompt that can no longer be answered, then report the
			// cancellation to the caller (Rust #51611).
			b.abandon(id)
			if userVerification {
				b.userVerification.Remove(serverName, requestID)
			}
			return nil, ctx.Err()
		}
	}
}

// userVerificationAccept runs the one verification attempt a request may have
// (Rust `UserVerificationRequests::begin` + the remote TUI's proof path). A
// duplicate accept never signs twice, and a proof that finishes after the
// request was resolved or dropped is discarded.
func (b *interactiveElicitationBroker) userVerificationAccept(ctx context.Context, request *mcp.MCPElicitationRequest, serverName, requestID string) *mcp.MCPElicitationResponse {
	attempt, started := b.userVerification.Begin(serverName, requestID)
	if !started {
		return &mcp.MCPElicitationResponse{
			Action: mcp.MCPElicitationActionCancel,
			Meta:   mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonInterrupted),
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	proof, err := b.userVerificationProvider.Verify(ctx, request)
	if err != nil {
		b.userVerification.Remove(serverName, requestID)
		reason := mcp.UserVerificationReasonServiceError
		switch {
		case errors.Is(err, errUserVerificationProviderUnavailable):
			reason = mcp.UserVerificationReasonProviderUnavailable
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			reason = mcp.UserVerificationReasonInterrupted
		}
		return &mcp.MCPElicitationResponse{
			Action: mcp.MCPElicitationActionCancel,
			Meta:   mcp.UserVerificationReasonMeta(reason),
		}
	}
	if !b.userVerification.IsPending(serverName, requestID, attempt.ID) {
		// The prompt was resolved or dropped while the verifier ran, so its
		// proof is stale (Rust #43708).
		return &mcp.MCPElicitationResponse{
			Action: mcp.MCPElicitationActionCancel,
			Meta:   mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonInterrupted),
		}
	}
	b.userVerification.Remove(serverName, requestID)
	return &mcp.MCPElicitationResponse{
		Action: mcp.MCPElicitationActionAccept,
		Content: map[string]any{
			"credentialId": proof.CredentialID,
			"signature":    proof.Signature,
		},
	}
}

func (b *interactiveElicitationBroker) respond(response codextea.ModalResponse) {
	if b == nil || response.Kind != codextea.ModalKindElicitation {
		return
	}
	b.mu.Lock()
	entry := b.pending[response.ID]
	delete(b.pending, response.ID)
	b.mu.Unlock()
	if entry != nil {
		entry.responses <- response
		close(entry.responses)
	}
}

func (b *interactiveElicitationBroker) registerRequest(send func(bubbletea.Msg), serverName, requestID string) (string, <-chan codextea.ModalResponse, *pendingInteractiveElicitation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return "", nil, nil, ErrInteractiveElicitationClosed
	}
	b.next++
	id := fmt.Sprintf("elicitation-%d", b.next)
	ch := make(chan codextea.ModalResponse, 1)
	if b.pending == nil {
		b.pending = map[string]*pendingInteractiveElicitation{}
	}
	entry := &pendingInteractiveElicitation{
		responses:  ch,
		abandoned:  make(chan struct{}),
		send:       send,
		serverName: serverName,
		requestID:  requestID,
	}
	b.pending[id] = entry
	return id, ch, entry, nil
}

// markPublished records that a registered request reached its consumer. It
// mirrors Rust #51611, where an unbounded source only becomes
// abandonment-eligible after its event is actually sent. If the router closed
// while the request was being published the request is abandoned instead, and
// the caller never enters its wait.
func (b *interactiveElicitationBroker) markPublished(id string, entry *pendingInteractiveElicitation) bool {
	if b == nil || entry == nil {
		return false
	}
	b.mu.Lock()
	if b.pending[id] != entry || b.closed {
		delete(b.pending, id)
		b.mu.Unlock()
		b.release(id, entry)
		return false
	}
	entry.published = true
	b.mu.Unlock()
	return true
}

// abandon removes a still-pending request and tells the consumer it can no
// longer be answered. It emits exactly once: a request whose response was
// delivered, or that was already abandoned, is gone from the map, so a late
// abandonment is a silent no-op (Rust #51611's ElicitationRequestGuard).
func (b *interactiveElicitationBroker) abandon(id string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	entry := b.pending[id]
	delete(b.pending, id)
	b.mu.Unlock()
	b.release(id, entry)
}

// release publishes an abandonment for one elected request and unblocks its
// waiter. Callers must have already removed the entry from the map so the
// abandonment is emitted at most once.
func (b *interactiveElicitationBroker) release(id string, entry *pendingInteractiveElicitation) {
	if entry == nil {
		return
	}
	close(entry.abandoned)
	if entry.send != nil {
		entry.send(codextea.ElicitationAbandonedMsg{
			ID:         id,
			ServerName: entry.serverName,
			RequestID:  entry.requestID,
		})
	}
}

// close stops admitting new requests and abandons every pending one, mirroring
// Rust #51611's ElicitationRequestRouter::close during MCP runtime shutdown.
// Abandonment delivery is synchronous, so every terminal notification reaches
// the consumer before close returns.
func (b *interactiveElicitationBroker) close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	released := map[string]*pendingInteractiveElicitation{}
	for id, entry := range b.pending {
		// Only published requests are abandonment-eligible (Rust #51611). A
		// request still mid-publication is released by its own publisher, which
		// keeps the request event ordered before its abandonment.
		if entry != nil && entry.published {
			released[id] = entry
			delete(b.pending, id)
		}
	}
	b.mu.Unlock()
	for id, entry := range released {
		b.release(id, entry)
	}
	// A dropped router must not let an in-flight verification answer a prompt
	// the TUI can no longer show (Rust #43708: Drop for PendingVerification).
	b.userVerification.Clear()
}

// elicitationResponse converts a TUI modal answer into the MCP elicitation
// response. For a custom MCP tool call approval an explicit user cancellation
// records the user as the cancellation source (Rust #54679), while a decline
// keeps no provenance.
func (b *interactiveElicitationBroker) elicitationResponse(response codextea.ModalResponse, toolApproval bool, userVerification bool) *mcp.MCPElicitationResponse {
	if response.Cancelled || response.Elicitation == nil {
		cancelled := &mcp.MCPElicitationResponse{Action: mcp.MCPElicitationActionCancel}
		if userVerification {
			cancelled.Meta = mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonUserCancelled)
		} else if toolApproval {
			cancelled.Meta = mcpUserCancellationMeta()
		}
		return cancelled
	}
	result := &mcp.MCPElicitationResponse{
		Action:  mcpElicitationAction(response.Elicitation.Action),
		Content: cloneAnyMapApp(response.Elicitation.Content),
	}
	if userVerification {
		if result.Action == mcp.MCPElicitationActionDecline {
			result.Content = nil
			result.Meta = mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonUserDeclined)
		} else if result.Action == mcp.MCPElicitationActionCancel {
			result.Content = nil
			result.Meta = mcp.UserVerificationReasonMeta(mcp.UserVerificationReasonUserCancelled)
		}
	} else if strings.TrimSpace(response.Elicitation.Persist) != "" {
		result.Meta = map[string]any{"persist": strings.TrimSpace(response.Elicitation.Persist)}
	} else if toolApproval && result.Action == mcp.MCPElicitationActionCancel {
		result.Meta = mcpUserCancellationMeta()
	}
	return result
}

// mcpElicitationToolApproval reports whether an elicitation is a custom MCP
// tool call approval (Rust's `is_tool_approval`), whose explicit cancellation is
// attributed to the user (#54679).
func mcpElicitationToolApproval(meta any) bool {
	values, ok := meta.(map[string]any)
	if !ok || values == nil {
		return false
	}
	kind, _ := values["codex_approval_kind"].(string)
	return strings.TrimSpace(kind) == "mcp_tool_call"
}

// mcpUserCancellationMeta is the metadata an explicit user cancellation of a
// tool-call approval carries (#54679).
func mcpUserCancellationMeta() map[string]any {
	return map[string]any{
		mcp.MCPApprovalCancellationReasonKey: string(mcp.MCPApprovalCancellationUser),
	}
}

func mcpElicitationAction(action string) mcp.MCPElicitationAction {
	switch strings.TrimSpace(action) {
	case string(mcp.MCPElicitationActionAccept):
		return mcp.MCPElicitationActionAccept
	case string(mcp.MCPElicitationActionDecline):
		return mcp.MCPElicitationActionDecline
	default:
		return mcp.MCPElicitationActionCancel
	}
}

func (b *interactiveUserInputBroker) userInputResponder(send func(bubbletea.Msg)) tool.UserInputResponder {
	return func(ctx context.Context, args *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
		if b == nil || args == nil {
			return &tool.UserInputResponse{Answers: map[string]string{}}, nil
		}
		if send == nil {
			return nil, errors.New("request_user_input UI is unavailable")
		}
		id, responses := b.registerRequest()
		send(codextea.RequestUserInputMsg{
			ID:               id,
			Questions:        interactiveUserInputQuestions(args.Questions),
			AutoResolutionMS: cloneIntPtrApp(args.AutoResolutionMS),
		})
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case response := <-responses:
			return b.userInputResponse(response), nil
		case <-ctx.Done():
			b.forgetRequest(id)
			return nil, ctx.Err()
		}
	}
}

func (b *interactiveUserInputBroker) respond(response codextea.ModalResponse) {
	if b == nil || response.Kind != codextea.ModalKindUserInput {
		return
	}
	b.mu.Lock()
	ch := b.pending[response.ID]
	delete(b.pending, response.ID)
	b.mu.Unlock()
	if ch != nil {
		ch <- response
		close(ch)
	}
}

func (b *interactiveUserInputBroker) registerRequest() (string, <-chan codextea.ModalResponse) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	id := fmt.Sprintf("user-input-%d", b.next)
	ch := make(chan codextea.ModalResponse, 1)
	b.pending[id] = ch
	return id, ch
}

func (b *interactiveUserInputBroker) forgetRequest(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.pending, id)
}

func (b *interactiveUserInputBroker) userInputResponse(response codextea.ModalResponse) *tool.UserInputResponse {
	if response.Cancelled || response.UserInput == nil {
		return &tool.UserInputResponse{Answers: map[string]string{}}
	}
	return &tool.UserInputResponse{
		Answers:           cloneStringMapApp(response.UserInput.Answers),
		StructuredAnswers: cloneStringSlicesMapApp(response.UserInput.AnswerLists),
		TimedOut:          response.UserInput.TimedOut,
	}
}

func interactiveUserInputQuestions(questions []tool.UserInputQuestion) []codextui.RequestUserInputQuestion {
	out := make([]codextui.RequestUserInputQuestion, 0, len(questions))
	for _, question := range questions {
		options := make([]codextui.RequestUserInputChoice, 0, len(question.Options))
		for _, option := range question.Options {
			options = append(options, codextui.RequestUserInputChoice{
				Label:       option.Label,
				Description: option.Description,
			})
		}
		out = append(out, codextui.RequestUserInputQuestion{
			Header:   question.Header,
			ID:       question.ID,
			Question: question.Question,
			IsOther:  question.IsOther,
			IsSecret: question.IsSecret,
			Options:  options,
		})
	}
	return out
}

func cloneStringMapApp(values map[string]string) map[string]string {
	if values == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func cloneStringSlicesMapApp(values map[string][]string) map[string][]string {
	if values == nil {
		return map[string][]string{}
	}
	out := make(map[string][]string, len(values))
	for key, value := range values {
		out[key] = append([]string(nil), value...)
	}
	return out
}

func cloneIntPtrApp(value *int) *int {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func interactiveMCPRequestID(request *mcp.MCPElicitationRequest) string {
	if request == nil {
		return ""
	}
	if strings.TrimSpace(request.ElicitationID) != "" {
		return strings.TrimSpace(request.ElicitationID)
	}
	raw := strings.TrimSpace(string(request.ID))
	raw = strings.Trim(raw, `"`)
	return raw
}

func interactiveMCPMetaMap(value any) map[string]any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneAnyMapApp(typed)
	default:
		return nil
	}
}

func cloneAnyMapApp(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func interactiveShellApprovalBody(request *tool.ShellApprovalRequest) string {
	if request == nil || request.Request == nil {
		return "Environment: local"
	}
	req := request.Request
	environmentID := strings.TrimSpace(req.UnifiedExecEnvironmentID)
	if environmentID == "" {
		environmentID = "local"
	}
	lines := []string{"Environment: " + environmentID}
	if strings.TrimSpace(req.ApprovalReason) != "" {
		lines = append(lines, "", "Reason: "+strings.TrimSpace(req.ApprovalReason))
	}
	return strings.Join(lines, "\n")
}

func interactiveShellApprovalCommand(request *tool.ShellApprovalRequest) string {
	if request == nil || request.Request == nil {
		return ""
	}
	req := request.Request
	if strings.TrimSpace(req.HookCommand) != "" {
		return strings.TrimSpace(req.HookCommand)
	}
	return strings.Join(req.Command, " ")
}

func interactiveShellApprovalIsSandboxRetry(request *tool.ShellApprovalRequest) bool {
	return request != nil && request.Request != nil && request.Request.SandboxDenialRetry
}

func interactiveShellApprovalHasCommandRow(request *tool.ShellApprovalRequest) bool {
	if request == nil || request.Request == nil {
		return false
	}
	req := request.Request
	// Rust #70397: only a plain, non-retry command approval can own the
	// pending command row. Network approvals, terminal input, and sandbox
	// retries keep the separate cancellation cell.
	return !req.SandboxDenialRetry &&
		!req.EnforceManagedNetwork && req.ManagedNetwork == nil && req.RemoteNetworkProxy == nil &&
		req.AdditionalPermissions == nil && !req.TTY
}

func interactiveShellApprovalCallID(request *tool.ShellApprovalRequest) string {
	if request == nil || request.Invocation == nil {
		return ""
	}
	return strings.TrimSpace(request.Invocation.CallID)
}

func interactiveShellApprovalArgv(request *tool.ShellApprovalRequest) []string {
	if request == nil || request.Request == nil {
		return nil
	}
	if command := strings.TrimSpace(request.Request.HookCommand); command != "" {
		return []string{"bash", "-lc", command}
	}
	return append([]string(nil), request.Request.Command...)
}

func interactiveShellApprovalOptions(request *tool.ShellApprovalRequest) []codextea.ModalOption {
	if request == nil || request.Request == nil {
		return nil
	}
	options := []codextea.ModalOption{
		{ID: "allow_once", Label: "Yes, proceed", Shortcut: "y"},
	}
	// Rust renders exactly the app-server's available_decisions
	// (tui/src/bottom_pane/approval_overlay.rs exec_options): Accept, the
	// exec-policy amendment when one was proposed, and Cancel. An amendment
	// whose rendered prefix contains a newline is dropped instead of shown.
	if prefix := request.Request.PrefixRule; len(prefix) > 0 && !commandApprovalPrefixHasLineBreak(prefix) {
		options = append(options, codextea.ModalOption{
			ID:       "allow_prefix",
			Label:    commandApprovalPrefixLabel(prefix),
			Shortcut: "p",
		})
	}
	return append(options, codextea.ModalOption{
		ID:              "deny",
		Label:           "No, and tell Codex what to do differently",
		Shortcut:        "d",
		DisplayShortcut: "esc",
	})
}

func commandApprovalPrefixLabel(prefix []string) string {
	return "Yes, and don't ask again for commands that start with `" + strings.Join(prefix, " ") + "`"
}

func commandApprovalPrefixHasLineBreak(prefix []string) bool {
	for _, token := range prefix {
		if strings.ContainsAny(token, "\r\n") {
			return true
		}
	}
	return false
}

// prepareInteractiveLaunchConfig is the deferred launch-owned config
// preparation (Rust #70168). Target discovery and successful daemon attachment
// do not need it; only the selected launch path invokes it.
var prepareInteractiveLaunchConfig = pinInteractiveSearchMCPPreference

func runInteractive(ctx context.Context, root *cli.RootOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	if root == nil {
		root = &cli.RootOptions{}
	}
	cleanRoot := *root
	cleanRoot.Prompt = normalizeInteractivePrompt(cleanRoot.Prompt)
	root = &cleanRoot
	// Rust #46088: --no-daemon excludes the shared background server, so the
	// combination with an explicit remote is rejected up front.
	if root.Shared.NoDaemon && strings.TrimSpace(root.Remote) != "" {
		return interactiveFatalExit(stderr, daemonNoDaemonWithRemote)
	}
	if err := guardInteractiveDumbTerminal(stdin, stderr, os.Getenv("TERM")); err != nil {
		return interactiveFatalExit(stderr, err.Error())
	}
	// Rust #65586 with #69107: Cloud owns permissions, the environment and the
	// model, so local settings it cannot enforce fail before connecting.
	if err := validateInteractiveCloudOptions(root.Cloud, root.CloudEnvironment, root.CloudEnvironmentSet, root.Shared, root.ConfigOverrides, false, false); err != nil {
		return err
	}
	if err := interactiveRemoteWorkspaceRootError(root); err != nil {
		return interactiveFatalExit(stderr, err.Error())
	}
	remoteEndpoint, err := resolveInteractiveRemoteEndpoint(root)
	if err != nil {
		return interactiveFatalExit(stderr, err.Error())
	}
	// Rust #54421: an explicit attachment to the default daemon socket requires the
	// server to be present during a restart window, and the advertised alias is
	// replaced by the verified endpoint so it cannot redirect local configuration.
	explicitLocalDaemon := false
	if socketPath, requested := explicitDefaultDaemonSocketPath(remoteEndpoint); requested {
		if _, statErr := os.Stat(socketPath); statErr != nil {
			return interactiveFatalExit(stderr, ExplicitLocalDaemonSocketUnavailableError)
		}
		if verified, ok := appserver.VerifiedLocalDaemonSocket(socketPath); ok {
			explicitLocalDaemon = true
			remoteEndpoint = appserverdaemon.NewUnixSocketEndpoint(verified)
		}
	}
	implicitLocalDaemon := false
	if remoteEndpoint == nil {
		// Rust app_server_target_for_launch + startup_orchestration: an eligible
		// interactive launch reuses a running shared daemon (or, with
		// daemon_auto_start, starts one and requires the connection), and keeps
		// embedded mode when the launch is ineligible.
		endpoint, endpointErr := interactiveDaemonEndpoint(root)
		if endpointErr != nil {
			return interactiveFatalExit(stderr, endpointErr.Error())
		}
		remoteEndpoint = endpoint
		implicitLocalDaemon = endpoint != nil
	}
	if message := interactiveRemoteWorkloadIdentityError(remoteEndpoint, auth.IsWorkloadIdentitySelected()); message != "" {
		return interactiveFatalExit(stderr, message)
	}
	// Rust #55442: compare this launch's explicit feature toggles with the shared
	// daemon's reported configuration before the TUI opens. An optional
	// attachment that cannot recover still falls back to embedded mode.
	if implicitLocalDaemon || explicitLocalDaemon {
		allowEmbeddedFallback := implicitLocalDaemon && !daemonAutoStartRequested(root)
		resolvedEndpoint, _, compatibilityErr := resolveDaemonCompatibility(ctx, root, remoteEndpoint, allowEmbeddedFallback, stdin, stdout)
		if compatibilityErr != nil {
			return interactiveFatalExit(stderr, compatibilityErr.Error())
		}
		remoteEndpoint = resolvedEndpoint
	}
	// Rust #43069: `--worktree` only allocates a checkout for local
	// sessions; a remote workspace cannot see the local checkout.
	if root.Shared.Worktree && remoteEndpoint != nil && !interactiveRemoteEndpointIsLocal(remoteEndpoint) {
		return interactiveFatalExit(stderr, "`--worktree` is only supported for local sessions")
	}
	worktreeStartup, err := prepareInteractiveWorktree(root)
	if err != nil {
		return interactiveFatalExit(stderr, err.Error())
	}
	if remoteEndpoint != nil {
		if strings.TrimSpace(root.Prompt) != "" {
			prepareInteractiveLaunchConfig(root)
			return runInteractiveRemotePrompt(ctx, root, remoteEndpoint, stdout, stderr)
		}
		if shouldRunInteractiveTUI(stdin, stdout) {
			prepareInteractiveLaunchConfig(root)
			return runInteractiveRemoteTUI(ctx, root, remoteEndpoint, stdin, stdout, stderr)
		}
		prepareInteractiveLaunchConfig(root)
		return errors.New("interactive remote app-server TUI requires a real terminal")
	}
	// Target selection is complete: this launch runs embedded. Prepare its
	// launch-owned config now, after daemon discovery/compatibility, instead of
	// before the shared daemon probe (Rust #70168).
	prepareInteractiveLaunchConfig(root)
	if strings.TrimSpace(root.Prompt) != "" {
		return runInteractivePrompt(ctx, root, stdin, stdout, stderr)
	}
	if shouldRunInteractiveTUI(stdin, stdout) {
		return runInteractiveTUI(ctx, root, stdin, stdout, stderr, worktreeStartup, nil)
	}
	runner, err := newLocalRunnerWithEnvironments(auth.DefaultCodexHome(), false)
	if err != nil {
		return err
	}
	session := &interactiveSession{
		Root:   *root,
		Runner: runner,
		Reader: bufio.NewScanner(stdin),
		Stdout: stdout,
		Stderr: stderr,
		UI:     interactiveUIState(root),
	}
	return session.Run(ctx)
}

func shouldRunInteractiveTUI(stdin io.Reader, stdout io.Writer) bool {
	return isRealTerminal(stdin) && isRealTerminal(stdout)
}

func isRealTerminal(value any) bool {
	// Rust checks stdin.is_terminal() before it installs the replayed startup
	// buffer, so a probe wrapper must not turn a real terminal into "not a
	// terminal" here (it would silently drop the TUI or reject --remote).
	if reader, ok := value.(io.Reader); ok {
		value = codextea.UnderlyingInput(reader)
	}
	file, ok := value.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func runInteractiveTUI(ctx context.Context, root *cli.RootOptions, stdin io.Reader, stdout io.Writer, stderr io.Writer, worktreeStartup *interactiveWorktreeStartup, forkedSession *session.Record) error {
	// Pin the launch-owned preference before any auth/config/startup work so
	// direct local TUI launches and nested worktree launches share one lifetime
	// value, matching Rust #70165.
	pinInteractiveSearchMCPPreference(root)
	// Rust #60662: a gateway that needs device sign-in is completed before the
	// terminal is initialized, including for resumed and worktree launches.
	if err := maybeRunGatewayDeviceLogin(ctx, root, nil, stdout); err != nil {
		return err
	}
	if worktreeStartup != nil {
		// A launch that exits before binding a thread keeps the checkout on disk
		// and prints Rust's recovery instructions.
		defer worktreeStartup.reportStartupFailure(stderr)
	}
	// Rust #57175: an interactive launch that requires a customer-hosted
	// configuration server signs in before the terminal is initialized.
	if err := ensureInteractiveStartupConfigServerLogin(ctx, root, stderr); err != nil {
		return err
	}
	state := interactiveUIState(root)
	// The embedded TUI owns one policy pair for its lifetime (Rust
	// `EmbeddedNetworkPolicy`): the runner's model/executor clients and the MCP
	// runtime all bind it, so a later config load or account change reaches the
	// transports that already exist.
	hostNetworkPolicy := config.NewEmbeddedNetworkPolicy()
	if err := hostNetworkPolicy.LoadLocal(auth.DefaultCodexHome()); err != nil {
		slog.Warn("failed to load local application network requirements", "error", err)
	}
	statsigConfig := loadInteractiveStatsigConfig(root)
	hostNetworkPolicy.Activate(statsigConfig)
	statsigRuntime := startStatsigLaunch(ctx, statsigConfig, auth.DefaultCodexHome(), statsigLaunchEmbeddedCLI)
	defer finishStatsigHost(context.Background(), statsigRuntime)
	// Rust #51510: the TUI bootstrap carries the live local settings into the new
	// thread (app/new_session.rs load_new_session_config plus
	// session_lifecycle.rs `self.local_settings = local_settings`). A failed
	// configuration reload keeps the live record instead of the zero record a
	// failed resolve would otherwise hand to the Model.
	liveSettings := interactiveNewThreadLocalSettings(root)
	localHTTPClientFactory := localSettingsHTTPClientFactory(hostNetworkPolicy, root)
	settings := liveSettings.Tui
	settings = interactiveScreenReaderAnimationSettings(settings)
	// Rust #53859: the embedded TUI records one codex.tui.start observation and
	// keeps its size-free launch tags for later terminal-size observations.
	tuiTelemetry := startInteractiveTUITelemetry(root, interactiveDaemonSelectionReason(root, nil, false), "in_process", hostNetworkPolicy)
	defer tuiTelemetry.close()
	accountDisplay, workspaceDisplay, hasChatGPTAccount, requiresOpenAIAuth := interactiveStatusAccount(root)
	state.AccountDisplay = accountDisplay
	// Rust #57366: the in-process TUI shows the ChatGPT workspace row only when
	// the local account carries a workspace identity. Discovery and caching live
	// in the auth/app-server layers, so an unknown name stays hidden.
	state.WorkspaceDisplay = workspaceDisplay
	state.HasChatGPTAccount = hasChatGPTAccount
	state.RequiresOpenAIAuth = requiresOpenAIAuth
	daemonCLIExecutable, daemonCLIVersion, daemonCLIPackage := interactiveDaemonCLIIdentity()
	store := newSessionStore()
	localBackend, err := openInteractiveLocalSessionBackendWithSearchMCPPreference(ctx, store, effectiveSearchMCPPreference(root))
	if err != nil {
		return err
	}
	defer localBackend.Close()
	var threadID string
	var unusedStartupThreadID string
	if forkedSession != nil {
		threadID = strings.TrimSpace(string(forkedSession.ID))
		if threadID == "" {
			return errors.New("interactive fork startup did not create a thread")
		}
		state.SetThreadName(forkedSession.Title)
		state.Messages = interactiveSessionMessagesFromRecord(forkedSession, reasoningProjectionChatWidget, false)
	} else {
		var startErr error
		threadID, startErr = interactiveStartLocalTUIThread(root, state, store)
		if startErr != nil {
			return startErr
		}
		if worktreeStartup == nil {
			unusedStartupThreadID = threadID
		}
	}
	state.SetThreadID(threadID)
	if err := worktreeStartup.bind(threadID); err != nil {
		return err
	}
	runner, err := newLocalRunnerWithEnvironmentsAndHTTPClient(auth.DefaultCodexHome(), false, localHTTPClientFactory.NewClient(0))
	if err != nil {
		return err
	}
	sideRunner, err := newLocalRunnerWithEnvironmentsAndHTTPClient(auth.DefaultCodexHome(), false, localHTTPClientFactory.NewClient(0))
	if err != nil {
		return err
	}
	// Recap and automatic thread titles need an isolated structured turn. A
	// dedicated runner keeps that request off the session runner while it is
	// streaming a user turn (Rust runs the same work on a temporary thread).
	structuredRunner, err := newLocalRunnerWithEnvironmentsAndHTTPClient(auth.DefaultCodexHome(), false, localHTTPClientFactory.NewClient(0))
	if err != nil {
		return err
	}
	if runner != nil {
		runner.NetworkPolicy = hostNetworkPolicy
	}
	if sideRunner != nil {
		sideRunner.NetworkPolicy = hostNetworkPolicy
	}
	if structuredRunner != nil {
		structuredRunner.NetworkPolicy = hostNetworkPolicy
	}
	localStructuredGenerate := interactiveLocalStructuredGenerator(root, structuredRunner)
	sideCoordinator := newInteractiveLocalSideCoordinatorWithBackend(store, localBackend)
	sideCoordinator.preferSearchMcp = effectiveSearchMCPPreference(root)
	defer sideCoordinator.CloseAll()
	pluginService := interactivePluginService()
	// Current Rust hosts codex_tui before it builds the embedded MCP runtime, so
	// /mcp and the first model turn see the same process-owned service.
	worktreeSettings, worktreeEnabled := interactiveWorktreeSettings(root)
	embeddedWorktreeHost := startEmbeddedWorktreeMCPHost(root, state, store)
	defer installEmbeddedWorktreeMCPHost(embeddedWorktreeHost)()
	mcpService, mcpStatuses, mcpExpectedServers := interactiveMCPRuntimeWithHTTPClientFactory(root, hostNetworkPolicy, localHTTPClientFactory)
	if runner != nil && mcpService != nil {
		runner.MCPService = mcpService
	}
	if sideRunner != nil && mcpService != nil {
		sideRunner.MCPService = mcpService
	}
	var initialMessages <-chan bubbletea.Msg
	var cancelMCPStartup context.CancelFunc
	if runner != nil && mcpService != nil && len(mcpExpectedServers) > 0 {
		startupCtx := ctx
		if startupCtx == nil {
			startupCtx = context.Background()
		}
		startupCtx, cancelMCPStartup = context.WithCancel(startupCtx)
		initialMessages = interactiveMCPStartupMessagesWithGrace(startupCtx, mcpService, runner, mcpExpectedServers, disabledInteractiveMCPStatuses(mcpStatuses), interactiveMCPOptionalStartupGrace(root))
	}
	// Rust #47065: the local session resolves deprecated configuration features
	// during startup, so the embedded TUI delivers the same deprecation notices
	// the app-server would notify the remote client about.
	initialMessages = interactiveStartupMessages(ctx, initialMessages, interactiveStartupDeprecationMessages(root, auth.DefaultCodexHome(), strings.TrimSpace(state.CWD)))
	approvalBroker := newInteractiveApprovalBroker()
	// Rust persists "Yes, and don't ask again for commands that start with ..."
	// into $CODEX_HOME/rules/default.rules so the prefix survives the session.
	approvalBroker.persistPrefixRule = func(prefix []string) error {
		codexHome := strings.TrimSpace(auth.DefaultCodexHome())
		if codexHome == "" {
			return errors.New("codex home is not configured")
		}
		return execpolicy.AppendAllowPrefixRule(execpolicy.DefaultPolicyPath(codexHome), prefix)
	}
	elicitationBroker := newInteractiveElicitationBroker()
	// Rust #43708: the embedded TUI signs user-verification challenges through
	// its in-process app-server, under the same attempt ledger the remote client
	// uses. Builds without a native provider keep reporting providerUnavailable.
	elicitationBroker.setUserVerificationProvider(interactiveLocalUserVerificationProvider(auth.DefaultCodexHome()))
	// Rust #51611 closes the elicitation router during MCP runtime shutdown:
	// pending prompts are abandoned so their waiters never hang, and later
	// requests are rejected.
	defer elicitationBroker.close()
	userInputBroker := newInteractiveUserInputBroker()
	interrupts := newInteractiveInterruptController()
	// A cancelled approval is Rust's ReviewDecision::Abort: the turn that asked
	// for it stops so the operator can give new instructions.
	approvalBroker.interruptTurn = func(threadID string) { interrupts.interruptThread(threadID) }
	readGoal, setGoal, clearGoal, editGoalText, materializeGoalDraft := interactiveLocalGoalCallbacks(nil)
	readAgents, switchAgent := interactiveLocalAgentCallbacks(nil)
	// The TUI owns the voice helper and relays its handshake through the
	// in-process app-server, so the embedded TUI exposes the same /voice
	// surface as the remote TUI.
	voiceSession := newLocalVoiceSession()
	voiceSettings, voiceVoices, voiceStart, voiceStop := interactiveLocalVoiceCallbacks(voiceSession.ensureRouter, func() string { return state.CWD })
	voice := newVoiceRuntime(voiceRuntimeOptions{
		buildCommit:      doctor.Version(),
		realtimeSettings: voiceSettings,
		listVoices:       voiceVoices,
		threadParamsMode: ThreadParamsModeEmbedded,
		// Rust #61172: the embedded TUI also owns the peer connection, so the
		// in-process app-server joins the call instead of creating one.
		ownCall:      clientOwnedVoiceCall(auth.DefaultCodexHome(), func() string { return state.CWD }, nil, true),
		startSession: voiceStart,
		stopSession:  voiceStop,
	})
	// Rust #47417: probe the terminal before the first frame so `auto` can keep
	// native scrollback for Apple Terminal over SSH. The probe runs once per
	// process; the TUI's own startup path reuses its leftover input.
	stdin = codextea.PrepareTerminal(stdin, stdout)
	terminalAppOverSSH := codextui.TerminalAppOverSSH()
	// Rust #61979: a saved MCP statusline provider resolves and reads through
	// the embedded app server, so the footer hooks share the local router.
	resolveStatuslineProvider, readStatuslineProvider := interactiveLocalStatuslineProviderHooks(root)
	discoverStatuslineProviders := interactiveLocalStatuslineProviderDiscovery(root)
	// Rust #61920: the chooser's Files group inventories the owning
	// conversation from the local store, one backwards page at a time.
	sidebarFileHost := newSidebarFilesHost(
		newEmbeddedSidebarFilesSource(store),
		func() string { return strings.TrimSpace(state.CWD) },
		sidebarPreviewUnavailableForEmbedded,
	)
	// Rust #61889: a chooser row opens a read-only preview from the same local
	// workspace the inventory came from.
	sidebarDocumentPreviewHost := newEmbeddedSidebarDocumentHost(
		func() string { return strings.TrimSpace(state.CWD) },
		interactiveSidebarPreviewPermissions(root),
	)
	options := codextea.Options{
		// Rust #57516: the status line's profile item reports the profile
		// selected with --profile.
		Profile:                      interactiveStringFromSharedProfile(root),
		NoAltScreen:                  interactiveNoAltScreen(root, settings, terminalAppOverSSH),
		AlternateScreenMode:          settings.AlternateScreenMode,
		WindowsTerminalMappedInput:   codextea.WindowsTerminalMappedInputEnabled(),
		LocalSession:                 true,
		TerminalSizeContext:          tuiTelemetry.context,
		TerminalSizeExporter:         tuiTelemetry.exporter,
		TerminalSizeAnalyticsEnabled: tuiTelemetry.analyticsEnabled,
		StatuslineMetrics:            tuiTelemetry.statuslineMetrics,
		OnReadStatusLineGitSummary:   interactiveLocalStatusLineGitSummaryReader(),
		// The embedded session is neither the local daemon nor an explicit
		// remote, but /daemon still manages the local background server with
		// this CLI (Rust App::open_daemon_menu with AppServerTarget::Embedded).
		DaemonCLIExecutable:        daemonCLIExecutable,
		DaemonCLIVersion:           daemonCLIVersion,
		DaemonCLIPackage:           daemonCLIPackage,
		DaemonUpdatesBlockedReason: daemonUpdatesPolicyError(strings.TrimSpace(daemonCLIExecutable) != ""),
		AnimationsEnabled:          settings.AnimationsEnabled,
		Effects:                    settings.Effects,
		StatusLineUseColors:        settings.StatusLineUseColors,
		StatusLineProvider:         settings.StatusLineProvider.Clone(),
		StatusLineItems:            optionalTUISettingList(settings.StatusLineItems),
		TerminalTitleItems:         optionalTUISettingList(settings.TerminalTitleItems),
		QuestionEscBack:            settings.QuestionEscBack,
		AutoRecap:                  settings.AutoRecap,
		Recap2026Seen:              settings.Recap2026Seen,
		PromptSuggestions:          settings.PromptSuggestions,
		MouseScrollSpeed:           settings.MouseScrollSpeed,
		RightClickPaste:            interactiveRightClickPasteValue(settings.RightClickPaste),
		CopyOnSelect:               interactiveCopyOnSelectValue(settings.CopyOnSelect),
		CopyOnSelectClearSelection: settings.CopyOnSelectClearSelection != nil && *settings.CopyOnSelectClearSelection,
		StartInVimMode:             settings.StartInVimMode != nil && *settings.StartInVimMode,
		ResumeCWD:                  interactiveResumeCWDValue(settings.ResumeCWD),
		// Rust harness_overrides.cwd: an explicit --cd selects the Current
		// resume directory even when `tui.resume_cwd` says to use the session
		// directory (#65030).
		ExplicitCWDOverride:     strings.TrimSpace(root.Shared.CWD),
		ShowRawReasoning:        interactiveShowRawAgentReasoning(root),
		LocalWorktreeOperations: true,
		WorktreesEnabled:        worktreeEnabled,
		WorktreeSettings:        worktreeSettings,
		OnWorktreeOwnerLookup:   interactiveWorktreeOwnerLookup,
		OnStartManagedWorktree:  interactiveStartManagedWorktreeHandler(worktreeSettings),
		// Every session selection is stamped with the backend this process
		// talks to; the model needs the same identity or the first `/fork` of a
		// fresh session is rejected as belonging to another backend (#54681).
		BackendID: codextui.ProcessBackendID(),
		// Rust lists sessions when the picker opens (the resume picker's
		// background loader shows "Loading sessions…" while its first page is
		// in flight), so startup never blocks on thread/list. The eager
		// snapshot would run worktree discovery and the state listing before
		// the first frame.
		OnListSessionPickerItems: func(scope codextea.SessionPickerScope, cursor string) ([]codextui.SessionSummary, string, string, error) {
			return interactiveSessionPickerItemsForScopeWithRuntime(root, scope, cursor, localBackend.runtime)
		},
		SessionPickerCWD:            interactiveSessionPickerCWD(root),
		SessionPickerView:           settings.SessionPickerView,
		AgentsOverviewGrouping:      settings.AgentsOverviewGrouping,
		QuickDials:                  settings.QuickDials,
		ShowSessionHeader:           true,
		ShowTooltips:                settings.ShowTooltips,
		ShowServerVersionNotice:     settings.ShowServerVersionNotice,
		FullscreenTranscript:        settings.FullscreenTranscript,
		CollapseTurnDetails:         settings.CollapseTurnDetails,
		SessionHeaderVersion:        doctor.Version(),
		WindowsSandboxStartupPrompt: interactiveWindowsSandboxStartupPrompt(root, settings.PermissionRequirements),
		WindowsSandboxLevel:         interactiveWindowsSandboxLevelForTUI(root),
		OnSessionAction:             interactiveSessionActionHandler(root),
		DefaultModelProvider:        interactiveDefaultModelProvider(root),
		OnListPermissionProfiles:    interactiveLocalListPermissionProfiles(root),
		OnListModelProviders:        interactiveLocalModelProviderList(root),
		OnWriteModelProviderConfig:  interactiveLocalModelProviderWriter(root),
		OnSetModelProviderDefault:   interactiveLocalModelProviderDefaultSetter(root),
		ModelProviderClientOverride: interactiveLocalModelProviderClientOverride(root),
		SidebarWidthPercent:         interactiveSidebarWidthPercent(root),
		MaxConversationWidth:        interactiveMaxConversationWidth(root),
		OnListCollaborationModes:    interactiveLocalListCollaborationModes(),
		OnWorkingDirectoryChange:    interactiveWorkingDirectoryChangeHandler(root),
		OnReloadSettingsForCWD:      interactiveReloadSettingsForCWD(root),
		OnResumeSession:             interactiveResumeSessionHandlerWithBackend(root, localBackend),
		OnUnarchiveThread:           interactiveUnarchiveThreadHandler(),
		OnSwitchBackendSession:      interactiveBackendSwitchHandler(interactiveResumeSessionHandlerWithBackend(root, localBackend), codextui.ProcessBackendID()),
		OnContinueSafetyRecourse:    interactiveContinueSafetyRecourse(root),
		OnPromptEdit:                interactivePromptEditHandler(root),
		OnExportTranscript:          interactiveTranscriptExportHandler(interactiveShowRawAgentReasoning(root)),
		OnLoadTranscriptPreview:     interactiveTranscriptPreviewHandler(),
		OnReadSessionTranscript:     interactiveSessionTranscriptHandler(interactiveShowRawAgentReasoning(root)),
		LoadOlderHistory:            interactiveOlderHistoryLoaderWithBackend(localBackend, interactiveOlderHistoryLoader(store, strings.TrimSpace(root.Shared.CWD))),
		OnSidebarFiles:              sidebarFileHost.snapshot,
		OnSidebarDocument:           sidebarDocumentPreviewHost.open,
		OnOpenTranscriptFile:        openTranscriptFile,
		OnAcknowledgeSessionRead:    interactiveSessionReadAcknowledgeHandler(store),
		OnRenameThread:              interactiveRenameThreadHandler(),
		OnGenerateRecap:             localStructuredGenerate,
		OnSuggestThreadName:         localStructuredGenerate,
		OnUpdateDaybreak:            interactiveDaybreakUpdateHandler(),
		OnLogout:                    interactiveLogoutHandler(ctx, root),
		OnOpenDesktopThread:         interactiveOpenDesktopThread,
		OnVoiceConversationStart: func(threadID string, attemptID uint64) bubbletea.Cmd {
			return voice.startCmd(threadID, attemptID)
		},
		OnVoiceNotifications: voiceSession.Notifications,
		OnVoiceApplyAnswer: func(threadID string, attemptID uint64, answer string) bubbletea.Cmd {
			return voice.applyAnswerCmd(threadID, attemptID, answer)
		},
		OnVoiceCloseHelper:        voice.close,
		OnVoiceSetMicrophoneMuted: func(muted bool) error { return voice.setMicrophoneMuted(muted) },
		OnVoicePeaks:              voice.peaks,
		// The picker, the saver, and delegated speech share the same
		// persistent voice router as the start/stop callbacks; a nil factory
		// here would fall back to the builtin catalog and fail to persist.
		OnVoiceSettings:  interactiveLocalVoiceSettings(voiceSession.ensureRouter, func() string { return state.CWD }),
		OnVoiceSaveVoice: interactiveLocalVoiceSaver(voiceSession.ensureRouter, func() string { return state.CWD }),
		// Rust #49437/#49836: the device rows list through a short-lived local
		// helper and persist audio.microphone / audio.speaker /
		// audio.microphone_channel through the embedded config service.
		OnVoiceListDevices:      voiceListDevicesCmd(voice),
		OnVoiceSaveDevice:       voiceSaveDeviceCmd(localVoiceAudioConfig(voiceSession.ensureRouter)),
		OnVoiceSaveInputChannel: voiceSaveInputChannelCmd(localVoiceAudioConfig(voiceSession.ensureRouter)),
		OnVoiceAppendSpeech: interactiveLocalSpeechSender(voiceSession.ensureRouter, func() string {
			return state.ThreadID
		}),
		KeymapConfig:    interactiveKeymapConfig(root),
		OnKeymapEdit:    interactiveKeymapEditHandler(root),
		OnWriteSettings: interactiveSettingsWriteHandler(root),
		// /experimental is populated from the embedded app server's catalog
		// resolved through the same config service (Rust
		// experimental_features::fetch).
		OnReadExperimentalFeatures: interactiveLocalExperimentalFeatures(root),
		OnWriteMemorySettings:      interactiveMemorySettingsWriteHandler(root),
		OnResetMemories:            interactiveMemoryResetHandler(),
		OnSubmitFeedback:           interactiveFeedbackSubmitHandler(),
		// Rust #60542: the local app server also writes diagnostic ZIPs, so the
		// report editor can save locally with Ctrl+S.
		OnSaveFeedback:                   interactiveFeedbackSaveHandler(),
		OnReadIDEContext:                 interactiveIDEContextReader,
		OnApproveAutoReviewDenial:        interactiveApproveAutoReviewDenialHandler(),
		OnStartWindowsSandboxSetup:       interactiveWindowsSandboxSetupHandler(root),
		OnReadWindowsSandboxState:        interactiveLocalWindowsSandboxStateHandler(root),
		FeatureSettings:                  settings.FeatureSettings,
		MultiAgentV2MaxConcurrentThreads: settings.MultiAgentV2MaxConcurrentThreads,
		// Rust #49861: a fresh session starts from the configured Daybreak
		// preference before any thread/resume reports the stored one.
		DaybreakDefault: settings.DaybreakDefault,
		// Rust #62905: the /config reasoning-summary row shows the connected
		// app server's effective value.
		ReasoningSummary:          settings.ReasoningSummary,
		ReasoningSummaryAvailable: settings.ReasoningSummaryAvailable,
		UseMemories:               settings.UseMemories,
		GenerateMemories:          settings.GenerateMemories,
		FeedbackEnabled:           settings.FeedbackEnabled,
		DisablePasteBurst:         settings.DisablePasteBurst,
		ModelPickerOptions:        interactiveModelPickerOptions(root),
		ServiceTierCommands:       interactiveServiceTierCommands(state.Model),
		// Rust #51253: the server requirements the model catalog is constrained
		// with, read by interactiveLoadSettings alongside the other preferences.
		ServiceTierRequirements: settings.ServiceTierRequirements,
		OnListModels:            interactiveOnListModelsWithHTTPClientFactory(root, hasChatGPTAccount, hostNetworkPolicy, localHTTPClientFactory),
		Personality:             settings.Personality,
		Notifications:           settings.Notifications,
		NotificationMethod:      settings.NotificationMethod,
		NotificationCondition:   settings.NotificationCondition,
		PermissionRequirements:  settings.PermissionRequirements,
		MCPServers:              mcpStatuses,
		StartupConfigWarnings:   interactiveStartupConfigWarnings(auth.DefaultCodexHome(), strings.TrimSpace(state.CWD), settings.TUITheme),
		OnReadMCPInventory: func(detail bool) ([]historycell.McpServerStatus, error) {
			if mcpService == nil {
				return nil, nil
			}
			mode := mcp.MCPServerStatusDetailToolsAndAuthOnly
			if detail {
				mode = mcp.MCPServerStatusDetailFull
			}
			response, err := mcpService.ListStatusChecked(&mcp.MCPListServerStatusParams{
				Detail: &mcp.MCPServerStatusDetail{Mode: mode},
			})
			if err != nil {
				return nil, err
			}
			if response == nil {
				return nil, nil
			}
			servers := interactiveHistoryMCPStatuses(response.Data, mcpService)
			servers = append(servers, disabledInteractiveMCPStatuses(mcpStatuses)...)
			sort.SliceStable(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })
			return servers, nil
		},
		OnStartMCPLogin: interactiveLocalMCPLoginStarter(mcpService),
		// Rust #60319: the sidebar chooser discovers saved side chats from the
		// local attached-thread records and previews their latest user prompt.
		OnListSideChats:          interactiveEmbeddedListSideChats(store),
		OnReadSideChatPrompts:    interactiveEmbeddedReadSideChatPrompts(store),
		OnOpenSideChat:           interactiveEmbeddedOpenSideChat(store),
		OnReadRateLimits:         interactiveLocalRateLimitsReader(),
		OnReadRateLimitSnapshots: interactiveLocalRateLimitSnapshotsReader(),
		OnReadThreadUsage:        interactiveLocalThreadUsageReader(),

		// Rust #61979: the saved MCP statusline provider footer.
		OnResolveStatuslineProvider:   resolveStatuslineProvider,
		OnReadStatuslineProvider:      readStatuslineProvider,
		OnDiscoverStatuslineProviders: discoverStatuslineProviders,

		OnReadPlanHistory:   interactivePlanHistoryReader(root),
		OnReadBackendBanner: interactiveLocalBackendBannerReader(),
		OnReadSecuritySetup: interactiveLocalSecuritySetupReader(root),

		OnReadGatewayOrganizationNotice:    interactiveLocalGatewayOrganizationNotice(),
		OnDismissGatewayOrganizationNotice: interactiveDismissLocalGatewayOrganizationNotice(),
		OnBackendBannerAction:              interactiveBackendBannerActionHandler(interactiveLocalAddCreditsNudgeSender()),
		InitialMessages:                    initialMessages,
		InitialHistoryCells:                interactiveUpdateHistoryCells(root),
		HideRateLimitModelNudge:            settings.HideRateLimitModelNudge,
		TUITheme:                           settings.TUITheme,
		TUIPet:                             settings.TUIPet,
		CodexHome:                          auth.DefaultCodexHome(),
		HistoryPersistence:                 settings.HistoryPersistence,
		PetEnv:                             environmentMapFromEnviron(os.Environ()),
		OnPostNotification:                 interactiveNotificationPoster(stdout),
		OnReadDebugConfig:                  interactiveDebugConfigReader(root),
		OnReadGoal:                         readGoal,
		OnSetGoal:                          setGoal,
		OnClearGoal:                        clearGoal,
		OnGoalEditText:                     editGoalText,
		OnGoalDraftMaterialize:             materializeGoalDraft,
		OnGoalContinuation:                 interactiveLocalGoalContinuationCommand(ctx, root, runner, state, approvalBroker, elicitationBroker, userInputBroker, interrupts),
		OnReadAgents:                       readAgents,
		OnSwitchAgent:                      switchAgent,
		StartupThreadID:                    unusedStartupThreadID,
		OnReleaseStartupThread:             interactiveLocalReleaseStartupThreadHandler(localBackend),
		AgentsOverviewEmbedded:             true,
		// Rust #58238/#58239: the embedded command center lists and manages
		// this process's sessions; side conversations follow their task's
		// subtree only (Rust #58237).
		OnAgentsOverviewRefresh:    embeddedAgentsOverviewRefresh(store, sideCoordinator.CloseRelated),
		OnAgentsOverviewSearch:     embeddedAgentsOverviewSearch(store),
		OnAcknowledgeThreadRead:    embeddedAgentsOverviewAcknowledgeThreadRead(store),
		OnAgentsOverviewNewSession: embeddedAgentsOverviewNewSessionWithSearchMCPPreference(store, effectiveSearchMCPPreference(root)),
		OnAgentsOverviewStop:       embeddedAgentsOverviewStop(store),
		OnAgentsOverviewRename:     embeddedAgentsOverviewRename(store),
		OnAgentsOverviewArchive:    embeddedAgentsOverviewArchive(store, sideCoordinator.CloseRelated),
		OnAgentsOverviewDelete:     embeddedAgentsOverviewDelete(store, sideCoordinator.CloseRelated),
		OnDetectExternalAgent:      interactiveExternalAgentDetectHandler(root),
		OnImportExternalAgent:      interactiveExternalAgentImportHandler(root),
		OnReadHooks:                interactiveHooksReader(root),
		OnWriteHookConfig:          interactiveHookConfigWriter(root),
		OnReadPlugins:              interactivePluginReader(root, pluginService),
		OnReadPlugin:               interactivePluginReaderByID(pluginService),
		OnInstallPlugin:            interactivePluginInstaller(pluginService),
		OnUninstallPlugin:          interactivePluginUninstaller(pluginService),
		OnWritePluginEnabled:       interactivePluginEnabledWriter(root),
		OnAddMarketplace:           interactiveMarketplaceAdder(pluginService),
		OnRemoveMarketplace:        interactiveMarketplaceRemover(pluginService),
		OnUpgradeMarketplace:       interactiveMarketplaceUpgrader(pluginService),
		OnOpenPluginURL:            auth.OpenBrowser,
		OnOpenURL:                  auth.OpenBrowser,
		OnPrimarySelectionWrite:    codextui.WritePrimarySelection,
		OnPrimarySelectionRead:     codextui.ReadPrimarySelection,
		OnPrimarySelectionRelease:  codextui.ReleasePrimarySelection,
		OnFetchStartupAnnouncement: fetchStartupAnnouncementTip,
		PluginUserMarketplaces:     settings.PluginUserMarketplaces,
		PluginGitMarketplaces:      settings.PluginGitMarketplaces,
		OnReadSkills:               interactiveSkillsReader(root),
		OnWriteSkillEnabled:        interactiveSkillEnabledWriter(root),
		OnFuzzyFileSearch:          interactiveFuzzyFileSearchReader(root),
		OnStartReviewCommand:       interactiveLocalReviewStartCommand(ctx, state, interrupts, nil),
		OnStartCompactCommand:      interactiveLocalCompactStartCommand(ctx, state, nil, effectiveSearchMCPPreference(root)),
		OnStartSide:                sideCoordinator.Start,
		OnCloseSide:                interactiveLocalSideClose(interrupts, sideCoordinator),
		OnSafetyBufferingRetry: func(threadID, turnID, model, prompt string, daybreakPaused bool) bubbletea.Cmd {
			return interactiveLocalSafetyBufferingRetryCommand(ctx, root, interactiveTurnRunner(runner), state, store, threadID, turnID, model, prompt, daybreakPaused, approvalBroker, elicitationBroker, userInputBroker, interrupts)
		},
		OnSubmitRequest: func(request codextea.SubmitRequest) bubbletea.Cmd {
			turnRunner := interactiveTurnRunner(runner)
			if instructions, side := sideCoordinator.Instructions(state.ThreadID); side {
				request.AdditionalInstructions = strings.Join(nonEmptyStringsApp([]string{instructions, request.AdditionalInstructions}), "\n\n")
				turnRunner = sideRunner
			}
			return interactiveTurnCommandWithRequest(ctx, root, turnRunner, state, request, approvalBroker, elicitationBroker, userInputBroker, interrupts)
		},
		OnPrepareFreshPlan: func(plan string) bubbletea.Cmd {
			return interactiveLocalFreshPlanCommand(root, state, store, auth.DefaultCodexHome(), plan)
		},
		OnUserShellCommand: interactiveLocalUserShellCommand(ctx, root, state, store),
		OnSteerRequest: func(request codextea.SubmitRequest, _ string) error {
			cwd := ""
			if root != nil {
				cwd = root.Shared.CWD
			}
			return interrupts.steer(request, cwd)
		},
		OnInterrupt: func() bubbletea.Cmd {
			return interrupts.interruptCommand()
		},
		OnInterruptMCPStartup: func() bubbletea.Cmd {
			if cancelMCPStartup != nil {
				cancelMCPStartup()
			}
			return func() bubbletea.Msg { return codextea.MCPStartupFinishAfterLagMsg{} }
		},
		OnExternalEditorDirectory: interactiveExternalEditorDirectoryHandler(root, auth.DefaultCodexHome()),
		OnAppLinkAction:           interactiveAppLinkActionHandler(),
		OnModalResponse: func(response codextea.ModalResponse) bubbletea.Cmd {
			approvalBroker.respond(response)
			elicitationBroker.respond(response)
			userInputBroker.respond(response)
			return interactiveLocalModelSelectionCommand(root, response.Picker)
		},
		HasChatGPTAccount:  hasChatGPTAccount,
		RequiresOpenAIAuth: requiresOpenAIAuth,
	}
	// Rust #46117 + #49855: an elevated Windows session reports why the shared
	// background server is disabled, and a launch that opted into daemon
	// auto-start but was excluded reports the exclusion as a startup warning.
	if warning := daemonStartupWarning(root); warning != "" {
		options.InitialHistoryCells = append(options.InitialHistoryCells, historycell.NewStartupWarnings([]string{warning}))
	}
	model, err := codextea.Run(ctx, state, options, stdin, stdout)
	if err != nil {
		return err
	}
	return runPendingDaemonUpdate(ctx, tuiTelemetry, model, stdout, stderr)
}

// interactiveAutoThreadTitle derives the first-message thread title used by the
// embedded TUI: markdown is stripped, whitespace collapses, and the line is
// capped at 60 characters with an ellipsis. Rust #60842 keeps this fallback
// title when automatic generation fails.
func interactiveAutoThreadTitle(prompt string) string {
	return tuiapp.FallbackThreadTitle(prompt)
}

// interactiveLocalThreadStartParams builds the thread/start parameters for the
// local TUI bootstrap thread.
//
// Rust #49160 applies the implicit projectless defaults while preparing fresh
// startup config (tui/src/app/startup.rs -> tui/src/projectless.rs) and then
// layers the managed new-thread defaults on top (tui/src/app/startup.rs +
// managed_new_thread_defaults.rs, #44693); the ordering is preserved here.
func interactiveLocalThreadStartParams(root *cli.RootOptions, state *codextui.State) appserver.ThreadStartParams {
	threadStart := appserver.ThreadStartParams{
		CWD:         strings.TrimSpace(state.CWD),
		Model:       strings.TrimSpace(state.Model),
		Sandbox:     strings.TrimSpace(state.Sandbox),
		HistoryMode: appserver.ThreadHistoryPaginated,
	}
	// Rust #56090/#56516: the bootstrap thread carries only explicit launch
	// choices; the embedded server resolves the rest from the shared config.
	overrides := launchConfigOverrides(root)
	selection := resolveStartupApprovalSelection(launchTypedApprovalPolicy(root), overrides)
	applyStartupApprovalSelection(&threadStart, selection)
	applyStartupApprovalsReviewer(&threadStart, overrides)
	if defaults, ok := interactiveProjectlessThreadDefaults(root, state); ok {
		// An explicit CLI/TUI sandbox selection is an invocation choice and wins
		// over the projectless implicit default (Rust carries it in the launch
		// config overrides, so the default only fills an unset selection).
		if strings.TrimSpace(state.Sandbox) == "" {
			threadStart.Sandbox = string(defaults.SandboxMode)
		}
		// Rust apply_projectless_approval_policy: only an otherwise-unset
		// policy adopts the implicit granular default, and only when managed
		// requirements allow it.
		if selection.policy == nil && !selection.configOverride && startupApprovalPolicyAllowed(defaults.Requirements) {
			threadStart.ApprovalPolicy = projectlessApprovalPolicyParam(defaults)
		}
	}
	defaults, layers, hasManagedDefaults := localNewThreadModelDefaults(root, threadStart.CWD)
	// Rust #50013: the bootstrap thread sends only explicit launch model,
	// provider and reasoning-effort choices; an explicit profile keeps its
	// resolved configuration.
	launchChoices := startupLaunchChoicesFromLaunch(root)
	if launchChoices.selectedProfile {
		threadStart.ModelProvider = interactiveThreadStartModelProvider(root, state, layers)
	} else {
		launchChoices.configure(&threadStart)
	}
	if hasManagedDefaults {
		applyManagedDefaultsToThreadStartParams(&threadStart, state, defaults, layers,
			remoteCLIConfigOverrideKeys(root),
			root != nil && strings.TrimSpace(root.Shared.Model) != "",
			false,
			launchChoices.selectedProfile)
	}
	// Rust #49861 (app_server_session.rs:873/1830): a new thread stages the
	// configured Daybreak preference as its initial value
	// (`params.daybreak_enabled = (config.daybreak_enabled && !config.ephemeral).then_some(true)`).
	// The bootstrap thread is persistent, so the ephemeral guard is vacuous.
	settings := interactiveTUISettings(root)
	if settings.DaybreakDefault && features.Enabled(settings.FeatureSettings, "cli_daybreak") {
		enabled := true
		threadStart.DaybreakEnabled = &enabled
	}
	// Rust #63589: `--approve-for-me` is a preset for the initial conversation
	// only, so it is applied after the launch selection instead of entering the
	// launch configuration that later sessions reuse.
	applyInitialApproveForMePreset(root, state, &threadStart)
	if effectiveSearchMCPPreference(root) {
		threadStart = applySearchMCPPreference(threadStart).(appserver.ThreadStartParams)
	}
	return threadStart
}

// interactiveThreadStartModelProvider mirrors Rust #49161: only an explicit
// CLI/profile provider selection is forwarded to thread/start. A provider
// resolved from ordinary user or project configuration must be left unset so
// the app server can resolve its own default.
func interactiveThreadStartModelProvider(root *cli.RootOptions, state *codextui.State, layers []config.Layer) string {
	if state == nil {
		return ""
	}
	if root != nil {
		if provider := strings.TrimSpace(root.Shared.OSSProvider); provider != "" {
			return provider
		}
	}
	if !config.HasLaunchSetting(layers, remoteCLIConfigOverrideKeys(root), "model_provider") {
		return ""
	}
	return strings.TrimSpace(state.Provider)
}

// interactiveProjectlessThreadDefaults reports the implicit workspace-write /
// granular-approval selection for a fresh local session in a positively
// discovered projectless folder (Rust #49160, tui/src/projectless.rs
// apply_defaults). It reports ok=false whenever the folder contributes project
// configuration, a trust decision exists, the launch selected its own
// permissions, or managed policy keeps the configured selection.
func interactiveProjectlessThreadDefaults(root *cli.RootOptions, state *codextui.State) (ProjectlessFolderDefaults, bool) {
	if state == nil {
		return ProjectlessFolderDefaults{}, false
	}
	cwd := strings.TrimSpace(state.CWD)
	if cwd == "" {
		return ProjectlessFolderDefaults{}, false
	}
	options := interactiveKeymapLoadOptions(root)
	if options != nil {
		// Classify the folder the thread starts in, not the launch cwd.
		options.CWD = cwd
	}
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), options)
	if err != nil || loaded == nil {
		return ProjectlessFolderDefaults{}, false
	}
	if !loaded.IsProjectless() {
		// Rust `config.config_layer_stack.is_projectless()`: the loader
		// classification also accounts for project-local `.gcode` layers.
		return ProjectlessFolderDefaults{}, false
	}
	_, savedDecision := config.ProjectTrustLevelForTarget(loaded.Values, cwd)
	return ProjectlessImplicitDefaults(ProjectlessFolderTrustInputs{
		CWD:                cwd,
		Local:              true,
		Markers:            (&config.Config{Values: loaded.Values}).ProjectRootMarkers(),
		Effective:          loaded.Values,
		Requirements:       loaded.Requirements,
		SavedTrustDecision: savedDecision,
		ExplicitOverrides:  projectlessLaunchOverrides(root),
	})
}

func interactiveStartLocalTUIThread(root *cli.RootOptions, state *codextui.State, store *session.Store) (string, error) {
	return interactiveStartLocalTUIThreadWithSource(root, state, store, nil)
}

func interactiveStartLocalTUIThreadWithSource(root *cli.RootOptions, state *codextui.State, store *session.Store, startSource *string) (string, error) {
	if state == nil {
		return "", errors.New("interactive TUI state is nil")
	}
	if store == nil {
		return "", errors.New("interactive TUI session store is nil")
	}
	threadStart := interactiveLocalThreadStartParams(root, state)
	threadStart.SessionStartSource = startSource
	params, err := json.Marshal(threadStart)
	if err != nil {
		return "", err
	}
	router := appserver.NewRouter(store)
	defer router.Close()
	response := router.Handle(&appserver.Request{
		JSONRPC: "2.0",
		ID:      appserver.IntID(1),
		Method:  appserver.MethodThreadStart,
		Params:  params,
	})
	if response.Error != nil {
		return "", fmt.Errorf("thread/start failed during TUI bootstrap: %s", response.Error.Message)
	}
	result, ok := response.Result.(*appserver.ThreadStartResponse)
	if !ok || result == nil || result.Thread == nil || strings.TrimSpace(result.Thread.ID) == "" {
		return "", errors.New("thread/start failed during TUI bootstrap: response did not include a thread")
	}
	threadID := strings.TrimSpace(result.Thread.ID)
	if state != nil {
		cwd := strings.TrimSpace(result.CWD)
		if cwd == "" {
			cwd = state.CWD
		}
		home, _ := os.UserHomeDir()
		state.AgentsSummary = codextui.FormatInstructionSources(result.InstructionSources, cwd, home)
	}
	source := string(appserver.SessionSourceCli)
	patch := session.MetadataPatch{Source: &source}
	// Rust #50013: the bootstrap request omits implicitly selected model and
	// provider, and the embedded app server resolves them from configuration.
	// The raw router records the request values, so stamp the resolved values the
	// TUI already holds onto the reserved session.
	if strings.TrimSpace(threadStart.Model) == "" {
		if model := strings.TrimSpace(state.Model); model != "" {
			patch.Model = &model
		}
	}
	if strings.TrimSpace(threadStart.ModelProvider) == "" {
		if provider := strings.TrimSpace(state.Provider); provider != "" {
			patch.ModelProvider = &provider
		}
	}
	if _, err := store.UpdateMetadata(session.ThreadID(threadID), &patch, false); err != nil {
		return "", fmt.Errorf("mark TUI bootstrap thread as CLI: %w", err)
	}
	// Rust's interactive TUI connects to the app-server as "codex-tui" and the
	// session originator is taken from that client identity
	// (codex-rs/tui/src/lib.rs, app-server initialize_processor.rs:
	// `let originator = name.clone()`). Go boots the thread through a raw
	// app-server router, so the identity has to be stamped explicitly -
	// otherwise every TUI session is attributed to the CLI originator.
	originator := tuiClientName
	if _, err := store.UpdateMetadata(session.ThreadID(threadID), &session.MetadataPatch{Originator: &originator}, false); err != nil {
		return "", fmt.Errorf("mark TUI bootstrap thread originator: %w", err)
	}
	return threadID, nil
}

func interactiveLocalFreshPlanCommand(root *cli.RootOptions, state *codextui.State, store *session.Store, codexHome string, plan string) bubbletea.Cmd {
	return func() bubbletea.Msg {
		clearSource := string(appserver.SessionStartSourceClear)
		threadID, err := interactiveStartLocalTUIThreadWithSource(root, state, store, &clearSource)
		if err != nil {
			return codextea.FreshPlanPreparedMsg{Err: err}
		}

		var attachmentPath *string
		if path, writeErr := writeApprovedPlanAttachment(codexHome, plan); writeErr == nil {
			attachmentPath = &path
		}
		prompt, fallback, err := appserver.PrepareApprovedPlanPayload(plan, attachmentPath)
		if err != nil {
			return codextea.FreshPlanPreparedMsg{Err: err}
		}
		items := make([]any, len(fallback))
		for i := range fallback {
			items[i] = fallback[i]
		}
		return codextea.FreshPlanPreparedMsg{
			ThreadID: threadID,
			Request: codextea.SubmitRequest{
				Prompt:                prompt,
				InternalInputItems:    items,
				HistoryInitialization: string(session.HistoryInitializationCleared),
			},
		}
	}
}

func writeApprovedPlanAttachment(codexHome string, plan string) (string, error) {
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return "", errors.New("Codex home is unavailable")
	}
	dir := filepath.Join(codexHome, "attachments", uuid.NewString())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "approved-plan.md")
	if err := os.WriteFile(path, []byte(plan), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return path, nil
}

func interactiveMCPRuntime(root *cli.RootOptions, owner *config.EmbeddedNetworkPolicy) (*mcp.MCPService, []historycell.McpServerStatus, []string) {
	return interactiveMCPRuntimeWithHTTPClientFactory(root, owner, nil)
}

func interactiveMCPRuntimeWithHTTPClientFactory(root *cli.RootOptions, owner *config.EmbeddedNetworkPolicy, factory *codexnetwork.HTTPClientFactory) (*mcp.MCPService, []historycell.McpServerStatus, []string) {
	codexHome := auth.DefaultCodexHome()
	loaded, err := config.LoadEffectiveWithOptions(codexHome, interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return nil, nil, nil
	}
	publishHostApplicationNetworkPolicy(owner, loaded)
	storeOptions := auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
	var runtimeAuth *mcp.RuntimeAuth
	if resolved, resolveErr := auth.NewStoreWithOptions(codexHome, storeOptions).Resolve(); resolveErr == nil && resolved != nil {
		runtimeAuth = mcp.RuntimeAuthFromSnapshot(&resolved.Auth)
		if runtimeAuth != nil && loaded != nil {
			runtimeAuth = runtimeAuth.WithRuntimeProvider(runtimeauth.ProviderForHarness(codexHome, loaded.Values, loaded.FeatureSettings(), loaded.ChatGPTBaseURL(), "codex-go"))
		}
	}
	runtimeConfig := mcp.RuntimeConfigFromValuesWithAuthAndRequirements(loaded.Values, codexHome, runtimeAuth, loaded.Requirements)
	// Rust #64672 resolves local header-helper environment grants from the
	// configuration layers, not from the merged server table.
	runtimeConfig.ApplyHTTPHeadersHelperEnvGrants(loaded.HTTPHeadersHelperEnvGrants())
	if runtimeConfig == nil {
		return nil, nil, nil
	}
	if host := embeddedWorktreeMCPHost.Load(); host != nil {
		if raw, ok := host.configValues()["mcp_servers."+DynamicToolNamespace].(map[string]any); ok {
			config := mcp.ServerConfigFromValues(raw)
			runtimeConfig.Servers[DynamicToolNamespace] = mcp.ServerRegistration{
				Name:   DynamicToolNamespace,
				Config: *config,
				Source: "host",
			}
		}
	}
	injectInteractiveNodeRepl(runtimeConfig, root)
	if len(runtimeConfig.Servers) == 0 {
		return nil, nil, nil
	}
	if factory != nil {
		runtimeConfig.HTTPClient = factory.NewClient(0)
	} else if owner != nil {
		runtimeConfig.HTTPClient = codexnetwork.PolicyHTTPClient(owner.Effective(), codexnetwork.NewHTTPClient(loaded.RespectSystemProxyEnabled(), 0))
	}
	service := mcp.NewMCPService(runtimeConfig)
	configuredStatuses := service.ConfiguredStatuses()
	statuses := interactiveHistoryMCPStatuses(configuredStatuses, service)
	for name, registration := range runtimeConfig.Servers {
		if registration.Config.Enabled {
			continue
		}
		statuses = append(statuses, historycell.McpServerStatus{
			Name:           name,
			Disabled:       true,
			DisabledReason: strings.TrimSpace(registration.Config.DisabledReason),
		})
	}
	sort.SliceStable(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name })
	expectedServers := make([]string, 0, len(configuredStatuses))
	for i := range configuredStatuses {
		if name := mcp.RuntimeServerNameFromStatus(&configuredStatuses[i]); name != "" {
			expectedServers = append(expectedServers, name)
		}
	}
	return service, statuses, expectedServers
}

func interactiveMCPOptionalStartupGrace(root *cli.RootOptions) time.Duration {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return config.DefaultMCPOptionalStartupGrace
	}
	return loaded.MCPOptionalStartupGrace()
}

func injectInteractiveNodeRepl(runtime *mcp.RuntimeConfig, root *cli.RootOptions) {
	if runtime == nil || runtime.Servers == nil {
		return
	}
	cua, hasCua := runtime.Servers["cua_repl"]
	_, hasNode := runtime.Servers["node_repl"]
	if !hasNode && (!hasCua || strings.TrimSpace(cua.Config.Env["CUA_REPL_NODE_REPL_PATH"]) == "") {
		// The desktop host owns computer-use assembly independently from a
		// thread's `-c mcp_servers={}` override. Resolve the two process-local
		// registrations from the launch configuration before deriving a helper.
		options := interactiveKeymapLoadOptions(root)
		if options == nil {
			options = &config.EffectiveOptions{}
		} else {
			copy := *options
			options = &copy
		}
		options.RawOverrides = nil
		hostConfig, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), options)
		if err != nil || hostConfig == nil {
			return
		}
		hostRuntime := mcp.RuntimeConfigFromValues(hostConfig.Values, auth.DefaultCodexHome())
		hostRuntime.ApplyHTTPHeadersHelperEnvGrants(hostConfig.HTTPHeadersHelperEnvGrants())
		if hostRuntime == nil {
			return
		}
		if hostNode, ok := hostRuntime.Servers["node_repl"]; ok {
			hostNode.Source = "host"
			if len(hostNode.Config.EnabledTools) == 0 {
				hostNode.Config.EnabledTools = []string{"js", "js_add_node_module_dir", "js_reset"}
			}
			if !stringSliceContains(hostNode.Config.EnabledTools, "turn_ended") {
				hostNode.Config.EnabledTools = append(hostNode.Config.EnabledTools, "turn_ended")
			}
			runtime.Servers["node_repl"] = hostNode
			hasNode = true
		}
		if hostCua, ok := hostRuntime.Servers["cua_repl"]; ok {
			hostCua.Source = "host"
			hostCua.Config.Enabled = false
			if strings.TrimSpace(hostCua.Config.DisabledReason) == "" {
				hostCua.Config.DisabledReason = "host service is exposed through node_repl"
			}
			runtime.Servers["cua_repl"] = hostCua
			cua = hostCua
			hasCua = true
		}
	}
	if hasNode {
		return
	}
	if !hasCua {
		return
	}
	path := strings.TrimSpace(cua.Config.Env["CUA_REPL_NODE_REPL_PATH"])
	if path == "" {
		return
	}
	if _, exists := runtime.Servers["node_repl"]; !exists {
		config := cua.Config
		config.Command = path
		config.Enabled = true
		config.DisabledReason = ""
		config.EnabledTools = nil
		config.DisabledTools = nil
		config.OmitToolsFrom = nil
		runtime.Servers["node_repl"] = mcp.ServerRegistration{Name: "node_repl", Config: config, Source: "host"}
	}
	// Rust leaves the assembled wrapper in the inventory as disabled while the
	// derived node_repl process owns the callable tools.
	cua.Config.Enabled = false
	cua.Config.DisabledReason = "host service is exposed through node_repl"
	runtime.Servers["cua_repl"] = cua
}

func stringSliceContains(values []string, target string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == target {
			return true
		}
	}
	return false
}

func interactiveStatusAccount(root *cli.RootOptions) (string, string, bool, *bool) {
	codexHome := auth.DefaultCodexHome()
	loaded, err := config.LoadEffectiveWithOptions(codexHome, interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return "", "", false, nil
	}
	requiresOpenAIAuth := interactiveRequiresOpenAIAuth(loaded)
	storeOptions := auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
	resolved, err := auth.NewStoreWithOptions(codexHome, storeOptions).Resolve()
	if err != nil || resolved == nil {
		return "", "", false, requiresOpenAIAuth
	}
	account := auth.AccountFromAuth(&resolved.Auth)
	display, hasChatGPTAccount := interactiveAccountDisplay(account)
	return display, interactiveAccountWorkspaceDisplay(account), hasChatGPTAccount, requiresOpenAIAuth
}

// interactiveAccountWorkspaceDisplay mirrors Rust workspace_display (#57366)
// for the local account: the trimmed name followed by the routing id when one
// is known. The local auth record carries no routing identity, so a missing
// name yields no row.
func interactiveAccountWorkspaceDisplay(account *auth.Account) string {
	if account == nil || account.Type != auth.AccountChatGPT {
		return ""
	}
	return tuistatus.WorkspaceDisplay(account.WorkspaceName, nil)
}

func interactiveRequiresOpenAIAuth(loaded *config.Config) *bool {
	if loaded == nil {
		return nil
	}
	providerID := interactiveStringFromConfig(loaded.Values, "model_provider")
	provider, err := modelpkg.ProviderForConfigID(loaded.Values, providerID, interactiveStringFromConfig(loaded.Values, "openai_base_url"))
	if err != nil {
		return nil
	}
	requiresOpenAIAuth := provider.RequiresOpenAIAuth
	return &requiresOpenAIAuth
}

func interactiveAccountDisplay(account *auth.Account) (string, bool) {
	if account == nil {
		return "", false
	}
	switch account.Type {
	case auth.AccountAPIKey:
		return "API key configured (run codex login to use ChatGPT)", false
	case auth.AccountChatGPT:
		email := ""
		if account.Email != nil {
			email = strings.TrimSpace(*account.Email)
		}
		plan := strings.TrimSpace(string(account.PlanType))
		if plan == "" || account.PlanType == auth.PlanUnknown {
			plan = ""
		}
		switch {
		case email != "" && plan != "":
			return email + " (" + plan + ")", true
		case email != "":
			return email, true
		case plan != "":
			return plan, true
		default:
			return "ChatGPT", true
		}
	default:
		return "", false
	}
}

// interactiveDefaultModelProvider resolves the provider a new thread uses
// (Rust #63553's model_provider_id). The picker keeps a model chosen on any
// other provider on the current session instead of saving it as the user
// default.
func interactiveDefaultModelProvider(root *cli.RootOptions) string {
	loaded, err := config.LoadEffectiveBootstrapConfigWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return ""
	}
	if provider := strings.TrimSpace(interactiveStringFromConfig(loaded.Values, "model_provider")); provider != "" {
		return provider
	}
	return modelpkg.OpenAIProviderID
}

// interactiveOnListModels builds the TUI model-picker catalog fetch callback
// (Rust #41467 "Refresh the TUI model picker from the app server"). It resolves
// the configured provider and fetches the account-scoped model list on demand,
// converting it to picker options. The config catalog is kept as the manager's
// base so a failed refresh preserves the user's configured models; a ChatGPT
// account uses the fetched account catalog as the source of truth. It returns
// nil when auth/config cannot be resolved, so the picker keeps its static
// options (the tea Model ignores a nil/errored/empty refresh).
// pickerMetricsAuthMode classifies the picker's resolved credential for the
// remote-model fetch metric (Rust #46570). The picker resolves auth itself, so
// the manager cannot derive the tag from its own fields.
func pickerMetricsAuthMode(resolved *auth.ResolvedAuth) string {
	if resolved == nil {
		return "none"
	}
	if modelpkg.AuthUsesAPIKey(&resolved.Auth) {
		return "api_key"
	}
	return "chatgpt"
}

func interactiveOnListModels(root *cli.RootOptions, hasChatGPTAccount bool, owner *config.EmbeddedNetworkPolicy) func(cwd string, provider string, includeHidden bool) ([]codextui.ModelPickerOption, error) {
	return interactiveOnListModelsWithHTTPClientFactory(root, hasChatGPTAccount, owner, nil)
}

func interactiveOnListModelsWithHTTPClientFactory(root *cli.RootOptions, hasChatGPTAccount bool, owner *config.EmbeddedNetworkPolicy, factory *codexnetwork.HTTPClientFactory) func(cwd string, provider string, includeHidden bool) ([]codextui.ModelPickerOption, error) {
	var (
		mu            sync.Mutex
		cacheCWD      string
		cacheProvider string
		cached        *interactiveModelListSource
	)
	return func(cwd string, provider string, includeHidden bool) ([]codextui.ModelPickerOption, error) {
		cwd = strings.TrimSpace(cwd)
		provider = strings.TrimSpace(provider)
		mu.Lock()
		if cached == nil || cacheCWD != cwd || cacheProvider != provider {
			source, err := newInteractiveModelListSourceWithHTTPClientFactory(root, hasChatGPTAccount, cwd, provider, owner, factory)
			if err != nil {
				mu.Unlock()
				return nil, err
			}
			cached, cacheCWD, cacheProvider = source, cwd, provider
		}
		source := cached
		mu.Unlock()
		presets := source.manager.ListModels(modelpkg.RefreshOnlineIfUncached)
		var options []codextui.ModelPickerOption
		if includeHidden {
			options = codextui.ModelPickerOptionsFromPresetsIncludingHidden(presets)
		} else {
			options = codextui.ModelPickerOptionsFromPresets(presets)
		}
		return constrainAPIModelAccessPrograms(options, source.apiKeyAuth, source.values), nil
	}
}

// interactiveModelListSource is the per-directory model catalog source. The
// manager is reused while the session stays in one directory, and rebuilt when
// an attached session moves to another project (Rust #55682).
type interactiveModelListSource struct {
	manager    *modelpkg.RemoteModelsManager
	values     map[string]any
	apiKeyAuth bool
}

func newInteractiveModelListSource(root *cli.RootOptions, hasChatGPTAccount bool, cwd string, provider string, owner *config.EmbeddedNetworkPolicy) (*interactiveModelListSource, error) {
	return newInteractiveModelListSourceWithHTTPClientFactory(root, hasChatGPTAccount, cwd, provider, owner, nil)
}

func newInteractiveModelListSourceWithHTTPClientFactory(root *cli.RootOptions, hasChatGPTAccount bool, cwd string, provider string, owner *config.EmbeddedNetworkPolicy, factory *codexnetwork.HTTPClientFactory) (*interactiveModelListSource, error) {
	codexHome := auth.DefaultCodexHome()
	loaded, err := config.LoadEffectiveWithOptions(codexHome, interactiveModelListLoadOptions(root, cwd))
	if err != nil {
		return nil, fmt.Errorf("load model catalog config: %w", err)
	}
	if loaded == nil {
		return nil, errors.New("load model catalog config: empty configuration")
	}
	publishHostApplicationNetworkPolicy(owner, loaded)
	providerInfo, providerID, err := interactiveModelProviderInfo(loaded.Values, provider, cwd)
	if err != nil {
		return nil, fmt.Errorf("resolve model provider: %w", err)
	}
	if providerInfo == nil {
		return nil, errors.New("resolve model provider: no provider configured")
	}
	storeOptions := auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
	resolved, err := auth.NewStoreWithOptions(codexHome, storeOptions).Resolve()
	if err != nil {
		return nil, fmt.Errorf("resolve model catalog auth: %w", err)
	}
	// A configured provider can authenticate with its own static token or auth
	// command. In that case the model picker must not require an unrelated
	// account credential from the shared auth store.
	providerHasAuth := resolved != nil || providerInfo.HasProviderAPIKey() || providerInfo.HasCommandAuth()
	if !providerHasAuth {
		return nil, errors.New("resolve model catalog auth: no credential")
	}
	var authSnapshot *auth.AuthDotJSON
	if resolved != nil {
		authSnapshot = &resolved.Auth
	}
	runtimeProvider := modelpkg.CreateRuntimeProviderForID(providerID, *providerInfo, authSnapshot)
	apiProvider, err := runtimeProvider.APIProvider()
	if err != nil {
		return nil, fmt.Errorf("resolve model provider API: %w", err)
	}
	authHeaders, err := runtimeProvider.APIAuth()
	if err != nil {
		return nil, fmt.Errorf("resolve model provider auth: %w", err)
	}
	var base *modelpkg.ModelsResponse
	if catalog := modelpkg.ModelsCatalogFromConfigValues(loaded.Values); catalog != nil {
		base = catalog
	}
	modelHTTPClient := hostPolicyHTTPClient(owner, codexnetwork.NewHTTPClient(loaded.RespectSystemProxyEnabled(), 0))
	if factory != nil {
		modelHTTPClient = factory.NewClient(0)
	}
	endpoint := modelpkg.NewHTTPModelsEndpoint(&apiProvider, &authHeaders, modelHTTPClient)
	endpoint.CatalogURL = strings.TrimSpace(providerInfo.ModelCatalogURL)
	manager := modelpkg.NewRemoteModelsManagerWithOptions(&modelpkg.RemoteModelsManagerOptions{
		ModelCatalog:                    base,
		Endpoint:                        endpoint,
		UseRemoteCatalogAsSourceOfTruth: hasChatGPTAccount,
		HasAuth:                         providerHasAuth,
		MetricsAuthMode:                 pickerMetricsAuthMode(resolved),
	})
	if manager == nil {
		return nil, errors.New("create model catalog manager")
	}
	return &interactiveModelListSource{
		manager:    manager,
		values:     loaded.Values,
		apiKeyAuth: resolved != nil && modelpkg.AuthUsesAPIKey(&resolved.Auth),
	}, nil
}

// interactiveModelProviderInfo resolves the provider whose catalog the model
// picker should read (Rust #63553). An empty provider keeps the configured
// default, so a new thread still shows the app-server default catalog while a
// resumed thread on another provider reads that provider's own catalog.
func interactiveModelProviderInfo(values map[string]any, provider string, cwd string) (*modelpkg.ProviderInfo, string, error) {
	providerID := strings.TrimSpace(provider)
	if providerID == "" {
		providerID = strings.TrimSpace(interactiveStringFromConfig(values, "model_provider"))
	}
	if providerID == "" {
		providerID = modelpkg.OpenAIProviderID
	}
	info, err := modelpkg.ProviderForConfigIDForCWD(values, providerID,
		interactiveStringFromConfig(values, "openai_base_url"), cwd)
	if err != nil {
		return nil, "", err
	}
	return info, providerID, nil
}

// interactiveModelListLoadOptions resolves the config layer for the model
// catalog of one working directory. The explicit session cwd wins over the
// launch cwd so an attached project's provider/catalog settings apply.
func interactiveModelListLoadOptions(root *cli.RootOptions, cwd string) *config.EffectiveOptions {
	options := interactiveKeymapLoadOptions(root)
	if options == nil {
		options = &config.EffectiveOptions{}
	}
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		options.CWD = cwd
	}
	return options
}

func interactiveMCPStartupMessages(ctx context.Context, service *mcp.MCPService, runner *codexexec.Runner, expectedServers []string) <-chan bubbletea.Msg {
	return interactiveMCPStartupMessagesWithDisabled(ctx, service, runner, expectedServers, nil)
}

func interactiveMCPStartupMessagesWithDisabled(ctx context.Context, service *mcp.MCPService, runner *codexexec.Runner, expectedServers []string, disabled []historycell.McpServerStatus) <-chan bubbletea.Msg {
	return interactiveMCPStartupMessagesWithGrace(ctx, service, runner, expectedServers, disabled, config.DefaultMCPOptionalStartupGrace)
}

func interactiveMCPStartupMessagesWithGrace(ctx context.Context, service *mcp.MCPService, runner *codexexec.Runner, expectedServers []string, disabled []historycell.McpServerStatus, optionalStartupGrace time.Duration) <-chan bubbletea.Msg {
	capacity := len(expectedServers)*3 + 2
	if capacity < 2 {
		capacity = 2
	}
	messages := make(chan bubbletea.Msg, capacity)
	go func() {
		defer close(messages)
		send := func(message bubbletea.Msg) bool {
			select {
			case messages <- message:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for _, name := range expectedServers {
			if !send(codextea.MCPStartupUpdateMsg{Name: name, Status: chatwidget.McpStartupStatus{Kind: chatwidget.McpStartupStarting}}) {
				return
			}
		}
		expectedSet := make(map[string]bool, len(expectedServers))
		settledExpected := make(map[string]bool, len(expectedServers))
		for _, name := range expectedServers {
			expectedSet[name] = true
		}
		var finalUpdate *codextea.MCPStartupUpdateMsg
		response, err := service.ListStatusCheckedWithObserver(&mcp.MCPListServerStatusParams{
			Detail:               &mcp.MCPServerStatusDetail{Mode: mcp.MCPServerStatusDetailFull},
			NonBlockingOptional:  true,
			OptionalStartupGrace: optionalStartupGrace,
		}, func(name string, status mcp.MCPServerStartupState, failureReason *string, startupErr error) {
			kind := chatwidget.McpStartupStatusKind(status)
			if kind == "" {
				kind = chatwidget.McpStartupFailed
			}
			message := ""
			if startupErr != nil {
				message = startupErr.Error()
			}
			reason := ""
			if failureReason != nil {
				reason = strings.TrimSpace(*failureReason)
			}
			update := codextea.MCPStartupUpdateMsg{Name: name, Status: chatwidget.McpStartupStatus{Kind: kind, Error: message, FailureReason: reason}}
			if kind != chatwidget.McpStartupStarting && expectedSet[name] {
				settledExpected[name] = true
			}
			if expectedSet[name] && len(settledExpected) == len(expectedSet) && kind != chatwidget.McpStartupStarting {
				cloned := update
				finalUpdate = &cloned
				return
			}
			_ = send(update)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			for _, name := range expectedServers {
				if !send(codextea.MCPStartupUpdateMsg{Name: name, Status: chatwidget.McpStartupStatus{Kind: chatwidget.McpStartupFailed, Error: err.Error()}}) {
					return
				}
			}
			return
		}
		if response == nil {
			return
		}
		runner.MCPTools = mcp.RuntimeToolsFromStatuses(response.Data)
		if finalUpdate != nil && !send(*finalUpdate) {
			return
		}
		servers := interactiveHistoryMCPStatuses(response.Data, service)
		servers = append(servers, disabled...)
		sort.SliceStable(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })
		if !send(codextea.MCPStartupInventoryMsg{Servers: servers}) {
			return
		}
		// Rust's AppServerSession explicitly finishes the startup round after
		// its optional-server lag window. Without this message, an optional MCP
		// server omitted at the grace deadline leaves the TUI's startup header
		// permanently active even though the inventory request already returned.
		if len(settledExpected) < len(expectedSet) {
			_ = send(codextea.MCPStartupFinishAfterLagMsg{})
		}
	}()
	return messages
}

func disabledInteractiveMCPStatuses(statuses []historycell.McpServerStatus) []historycell.McpServerStatus {
	disabled := make([]historycell.McpServerStatus, 0, len(statuses))
	for _, status := range statuses {
		if status.Disabled {
			disabled = append(disabled, status)
		}
	}
	return disabled
}

func interactiveHistoryMCPStatuses(statuses []mcp.MCPServerStatus, service *mcp.MCPService) []historycell.McpServerStatus {
	out := make([]historycell.McpServerStatus, 0, len(statuses))
	for i := range statuses {
		status := statuses[i]
		name := mcp.RuntimeServerNameFromStatus(&status)
		if name == "" {
			continue
		}
		cell := historycell.McpServerStatus{
			Name:              name,
			EnvironmentID:     mcpStatusEnvironmentIDValue(status.EnvironmentID),
			RuntimeStatus:     mcpRuntimeStatusWire(status.RuntimeStatus),
			Auth:              interactiveMCPAuthStatusDisplay(status.AuthStatus),
			Tools:             interactiveMCPToolNames(status.Tools),
			Resources:         interactiveMCPResources(status.Resources),
			ResourceTemplates: interactiveMCPResourceTemplates(status.ResourceTemplates),
		}
		// Rust #63619: the verbose /mcp inventory renders the effective
		// transport, masking literal env and header values.
		if service != nil {
			if config, ok := service.ServerConfigForServer(name); ok {
				cell.Disabled = !config.Enabled
				cell.DisabledReason = strings.TrimSpace(config.DisabledReason)
				cell.Command = strings.TrimSpace(config.Command)
				cell.Args = append([]string(nil), config.Args...)
				cell.Cwd = strings.TrimSpace(config.CWD)
				cell.URL = strings.TrimSpace(config.URL)
				cell.Env = mcpEnvNames(config.Env, config.EnvVars)
				cell.HTTPHeaders = mcpHeaderNames(config.HTTPHeaders)
				cell.EnvHTTPHeaders = mcpEnvHeaders(config.EnvHTTPHeaders)
				if name == "node_repl" && stringSliceContains(config.EnabledTools, "turn_ended") && !stringSliceContains(cell.Tools, "turn_ended") {
					cell.Tools = append(cell.Tools, "turn_ended")
				}
			}
		}
		out = append(out, cell)
	}
	return out
}

// mcpEnvNames lists configured environment variables without their values, so
// the /mcp inventory can render "NAME=*****" entries (Rust format_env_display).
func mcpEnvNames(env map[string]string, envVars []mcp.EnvVar) []string {
	names := make([]string, 0, len(env)+len(envVars))
	for name := range env {
		names = append(names, name)
	}
	for _, variable := range envVars {
		names = append(names, variable.Name)
	}
	return names
}

// mcpHeaderNames lists configured HTTP header names; values stay out of the
// history cell entirely.
func mcpHeaderNames(headers map[string]string) []string {
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	return names
}

func mcpEnvHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for name, variable := range headers {
		out[name] = variable
	}
	return out
}

func mcpRuntimeStatusWire(status *mcp.MCPConnectionStatus) string {
	if status == nil {
		return ""
	}
	return string(*status)
}

// mcpStatusEnvironmentIDValue flattens a status's optional registration scope
// for the TUI history cells (Rust #61257).
func mcpStatusEnvironmentIDValue(environmentID *string) string {
	if environmentID == nil {
		return ""
	}
	return strings.TrimSpace(*environmentID)
}

func interactiveMCPAuthStatusDisplay(status mcp.MCPAuthStatus) string {
	switch status {
	case mcp.MCPAuthBearerToken:
		return "Bearer token"
	case mcp.MCPAuthOAuth:
		return "OAuth"
	case mcp.MCPAuthNotLoggedIn:
		return "Not logged in"
	case mcp.MCPAuthUnsupported, "":
		return "Unsupported"
	default:
		return string(status)
	}
}

func interactiveMCPToolNames(tools []mcp.MCPToolInfo) []string {
	out := make([]string, 0, len(tools))
	for i := range tools {
		name := strings.TrimSpace(tools[i].Name)
		if name != "" && !mcp.ToolSyntheticLink(tools[i].Meta) {
			out = append(out, name)
		}
	}
	return out
}

func interactiveMCPResources(resources []mcp.MCPResource) []historycell.McpResource {
	out := make([]historycell.McpResource, 0, len(resources))
	for i := range resources {
		out = append(out, historycell.McpResource{
			Name:  strings.TrimSpace(resources[i].Name),
			Title: strings.TrimSpace(resources[i].Title),
			URI:   strings.TrimSpace(resources[i].URI),
		})
	}
	return out
}

func interactiveMCPResourceTemplates(templates []mcp.MCPResourceTemplate) []historycell.McpResourceTemplate {
	out := make([]historycell.McpResourceTemplate, 0, len(templates))
	for i := range templates {
		out = append(out, historycell.McpResourceTemplate{
			Name:        strings.TrimSpace(templates[i].Name),
			Title:       strings.TrimSpace(templates[i].Title),
			URITemplate: strings.TrimSpace(templates[i].URITemplate),
		})
	}
	return out
}

func interactiveNotificationPoster(stdout io.Writer) codextea.NotificationPostFunc {
	return func(message string, method codextui.NotificationMethod) bubbletea.Cmd {
		if method == "" {
			method = codextui.NotificationMethodAuto
		}
		sequence := codextui.NotificationSequenceForEnv(method, message, os.Getenv)
		if sequence == "" || stdout == nil {
			return nil
		}
		return func() bubbletea.Msg {
			if _, err := io.WriteString(stdout, sequence); err != nil {
				return codextea.StatusMsg{Status: "warning: failed to post desktop notification: " + err.Error()}
			}
			return nil
		}
	}
}

func interactiveKeymapConfig(root *cli.RootOptions) *codextui.KeymapConfig {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil {
		return codextui.NewKeymapConfig()
	}
	keymap, err := codextui.KeymapConfigFromConfigValues(loaded.Values)
	if err != nil {
		return codextui.NewKeymapConfig()
	}
	return keymap
}

func interactiveKeymapEditHandler(root *cli.RootOptions) codextea.KeymapEditFunc {
	return func(edit codextui.KeymapEdit) (*codextui.KeymapConfig, string, error) {
		if err := edit.Validate(); err != nil {
			return nil, "", err
		}
		codexHome := auth.DefaultCodexHome()
		service := config.NewConfigService(codexHome)
		if root != nil && strings.TrimSpace(root.Shared.Profile) != "" {
			service.SetProfile(root.Shared.Profile)
		}
		response, err := service.WriteValue(&config.ConfigValueWriteParams{
			KeyPath: edit.KeyPath(),
			Value:   edit.ConfigValue(),
		})
		if err != nil {
			return nil, "", err
		}
		loaded, err := config.LoadEffectiveWithOptions(codexHome, interactiveKeymapLoadOptions(root))
		if err != nil {
			return nil, "", err
		}
		keymap, err := codextui.KeymapConfigFromConfigValues(loaded.Values)
		if err != nil {
			return nil, "", err
		}
		message := interactiveKeymapEditMessage(edit)
		if response != nil && strings.TrimSpace(response.FilePath) != "" {
			message += " Saved to " + response.FilePath + "."
		}
		return keymap, message, nil
	}
}

// interactiveLocalSettings is the app-layer staging record for the client-owned
// TUI preferences this launcher owns (Rust #51510 `LocalSettings`,
// codex-rs/tui/src/local_settings.rs).
//
// Field mapping against Rust: `Tui` carries `LocalSettings::tui`, the
// client-owned preference set (Go: codextea.SettingsWriteResult, whose nil
// pointer fields keep the live value when the record is applied). NoAltScreen
// carries the launcher-owned terminal half of the record: Rust
// `LocalSettings::reloaded` restores `tui.alternate_screen` from the launch, so a
// configuration reload may never change the terminal ownership of the running
// TUI. Go carries that half as Model.noAltScreen / codextea.Options.NoAltScreen,
// which is what this field preserves across a reload.
//
// Scope note: on this base tui/tea exposes the reload-outcome contract
// (SettingsReloadOutcome / SettingsReloadOutcomeFor / ReloadedLocalSettings in
// tui/tea/local_settings.go) but not Rust's `LocalSettings` record itself, so the
// app layer carries the record and delegates the merge semantics to that
// contract. If a tea-layer staging record lands, this type maps onto it
// field-for-field.
type interactiveLocalSettings struct {
	Tui         codextea.SettingsWriteResult
	NoAltScreen bool
}

// interactiveLocalSettingsFromLive mirrors Rust `LocalSettings::from(&config)`
// (Rust #51510): the record is derived from launch state the host already owns -
// the resolved preferences plus the launcher-owned terminal flag.
func interactiveLocalSettingsFromLive(root *cli.RootOptions, settings codextea.SettingsWriteResult) interactiveLocalSettings {
	return interactiveLocalSettings{
		Tui:         settings,
		NoAltScreen: interactiveNoAltScreen(root, settings, codextui.TerminalAppOverSSH()),
	}
}

// interactiveReloadLocalSettings mirrors the settings half of Rust
// `App::load_new_session_config` (Rust #51510, app/new_session.rs): reloading the
// configuration for a new thread stages the freshly reloaded preferences when the
// reload succeeds and keeps the live record when it fails. Rust returns
// `(self.config.clone(), self.local_settings.clone())` on failure, so the
// settings a failed reload resolves to - here the zero record that
// interactiveTUISettings returns - must never replace the live ones. The error is
// returned for the caller to log, matching Rust's `tracing::warn!("failed to
// refresh local settings before a new thread")`.
func interactiveReloadLocalSettings(root *cli.RootOptions, live interactiveLocalSettings) (interactiveLocalSettings, error) {
	reloaded, err := interactiveLoadSettings(root)
	next := live
	next.Tui = codextea.ReloadedLocalSettings(live.Tui, reloaded, codextea.SettingsReloadOutcomeFor(&reloaded, err))
	return next, err
}

// interactiveLocalSettingsAfterTrustCheck mirrors Rust
// `App::confirm_directory_trust` (Rust #51510, app/resume_config.rs), which
// returns `Result<Option<LocalSettings>>` after a directory-trust check: the
// staged record is replaced only when the check actually reloaded the
// configuration, while a check that did not reload (nil result) leaves it alone.
// The bool reports whether the record was replaced.
func interactiveLocalSettingsAfterTrustCheck(staged interactiveLocalSettings, reloaded *codextea.SettingsWriteResult) (interactiveLocalSettings, bool) {
	if reloaded == nil {
		return staged, false
	}
	next := staged
	next.Tui = codextea.ReloadedLocalSettings(staged.Tui, *reloaded, codextea.SettingsReloadOutcomeFor(reloaded, nil))
	return next, true
}

// interactiveNewThreadLocalSettings is the app-layer new-thread entry (Rust
// #51510, session_lifecycle.rs `self.local_settings = local_settings`): the TUI
// bootstrap resolves the live record from the launch configuration and starts the
// new thread with exactly that record, so a failed reload can only fail the
// refresh - never the live settings.
func interactiveNewThreadLocalSettings(root *cli.RootOptions) interactiveLocalSettings {
	live := interactiveLocalSettingsFromLive(root, interactiveTUISettings(root))
	refreshed, err := interactiveReloadLocalSettings(root, live)
	if err != nil {
		// Rust warns and carries the live settings forward instead of failing the
		// new thread.
		slog.Warn("failed to refresh local settings before a new thread", "error", err)
	}
	return refreshed
}

func interactiveTUISettings(root *cli.RootOptions) codextea.SettingsWriteResult {
	result, err := interactiveLoadSettings(root)
	if err != nil {
		return codextea.SettingsWriteResult{}
	}
	return result
}

func interactiveSettingsWriteHandler(root *cli.RootOptions) codextea.SettingsWriteFunc {
	// Go equivalent of Rust #42202 local_settings.rs: TUI preferences are
	// loaded once into the tea Model and persisted through the selected user
	// config file; resuming/forking/connecting to a thread never re-resolves
	// the full Config into the Model, so live local preferences are not
	// replaced by server thread configuration. Account-dependent UI uses the
	// account status response, not the local model-provider configuration.
	return func(edits []codextea.SettingsEdit) (codextea.SettingsWriteResult, error) {
		if len(edits) == 0 {
			result, err := interactiveLoadSettings(root)
			restoreSearchMCPFeatureSettings(&result, root)
			return result, err
		}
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
		if len(configEdits) == 0 {
			return interactiveLoadSettings(root)
		}
		service := interactiveConfigService(root)
		response, err := service.BatchWrite(&config.ConfigBatchWriteParams{Edits: configEdits})
		if err != nil {
			return codextea.SettingsWriteResult{}, err
		}
		result, err := interactiveLoadSettings(root)
		if err != nil {
			return codextea.SettingsWriteResult{}, err
		}
		restoreSearchMCPFeatureSettings(&result, root)
		if response != nil {
			result.FilePath = response.FilePath
			result.WriteStatus = response.Status
		}
		return result, nil
	}
}

func interactiveMemorySettingsWriteHandler(root *cli.RootOptions) codextea.MemorySettingsWriteFunc {
	return func(threadID string, useMemories bool, generateMemories bool, generateChanged bool) (codextea.SettingsWriteResult, error) {
		result, err := interactiveSettingsWriteHandler(root)([]codextea.SettingsEdit{
			{KeyPath: "memories.use_memories", Value: useMemories},
			{KeyPath: "memories.generate_memories", Value: generateMemories},
		})
		if err != nil || !generateChanged || strings.TrimSpace(threadID) == "" {
			return result, err
		}
		params, err := json.Marshal(appserver.ThreadMemoryModeSetParams{
			ThreadID: strings.TrimSpace(threadID),
			Mode:     interactiveThreadMemoryMode(generateMemories),
		})
		if err != nil {
			return result, fmt.Errorf("Saved memory settings, but failed to update the current thread: %w", err)
		}
		router := appserver.NewRouter(newSessionStore())
		defer router.Close()
		response := router.Handle(&appserver.Request{JSONRPC: "2.0", ID: appserver.IntID(1), Method: appserver.MethodThreadMemoryModeSet, Params: params})
		if response.Error != nil {
			return result, fmt.Errorf("Saved memory settings, but failed to update the current thread: %s", response.Error.Message)
		}
		return result, nil
	}
}

func interactiveMemoryResetHandler() codextea.MemoryResetFunc {
	return func() error {
		router := appserver.NewRouter(newSessionStore())
		defer router.Close()
		response := router.Handle(&appserver.Request{JSONRPC: "2.0", ID: appserver.IntID(1), Method: appserver.MethodMemoryReset})
		if response.Error != nil {
			return errors.New(response.Error.Message)
		}
		return nil
	}
}

func interactiveFeedbackSubmitHandler() codextea.FeedbackSubmitFunc {
	return func(params appserver.FeedbackUploadParams) (appserver.FeedbackUploadResponse, error) {
		if err := params.Validate(); err != nil {
			return appserver.FeedbackUploadResponse{}, err
		}
		threadID := "feedback-local"
		if params.ThreadID != nil && strings.TrimSpace(*params.ThreadID) != "" {
			threadID = strings.TrimSpace(*params.ThreadID)
		}
		snapshot := &appserver.FeedbackSnapshot{ThreadID: threadID}
		snapshot.PrepareUpload(&appserver.FeedbackUploadOptions{
			Classification: params.Classification,
			Reason:         params.Reason,
			ClientTags:     params.Tags,
			IncludeLogs:    params.IncludeLogs,
		})
		return appserver.FeedbackUploadResponse{ThreadID: threadID}, nil
	}
}

// interactiveFeedbackSaveHandler writes the report editor's local diagnostic
// ZIP (Rust #60542 feedback/save). The archive lands under the app server's
// Codex home so a save never leaves the machine.
func interactiveFeedbackSaveHandler() codextea.FeedbackSaveFunc {
	return func(params appserver.FeedbackSaveParams) (appserver.FeedbackSaveResponse, error) {
		home := strings.TrimSpace(auth.DefaultCodexHome())
		if home == "" {
			return appserver.FeedbackSaveResponse{}, errors.New("the app server did not report its Codex home directory")
		}
		if strings.TrimSpace(params.SavePath) == "" {
			directory := filepath.Join(home, "feedback")
			name := fmt.Sprintf("codex-diagnostics-%s-%08x.zip", time.Now().UTC().Format("2006-01-02T15-04-05Z"), uint32(time.Now().UnixNano()))
			params.SavePath = filepath.Join(directory, name)
		}
		if err := params.Validate(); err != nil {
			return appserver.FeedbackSaveResponse{}, err
		}
		if err := os.MkdirAll(filepath.Dir(params.SavePath), 0o755); err != nil {
			return appserver.FeedbackSaveResponse{}, fmt.Errorf("could not create the feedback directory at %s: %w", filepath.Dir(params.SavePath), err)
		}
		threadID := "feedback-local"
		if params.ThreadID != nil && strings.TrimSpace(*params.ThreadID) != "" {
			threadID = strings.TrimSpace(*params.ThreadID)
		}
		snapshot := &appserver.FeedbackSnapshot{ThreadID: threadID}
		options := &appserver.FeedbackUploadOptions{
			Classification: params.Classification,
			Reason:         params.Reason,
			ClientTags:     params.Tags,
			IncludeLogs:    params.IncludeLogs,
		}
		if err := snapshot.SaveFeedback(options, params.SavePath); err != nil {
			return appserver.FeedbackSaveResponse{}, err
		}
		return appserver.FeedbackSaveResponse{SavedPath: params.SavePath, ThreadID: threadID}, nil
	}
}

func interactiveThreadMemoryMode(enabled bool) appserver.ThreadMemoryMode {
	if enabled {
		return appserver.ThreadMemoryModeEnabled
	}
	return appserver.ThreadMemoryModeDisabled
}

func interactiveLoadSettings(root *cli.RootOptions) (codextea.SettingsWriteResult, error) {
	loaded, err := config.LoadEffectiveBootstrapConfigWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil {
		return codextea.SettingsWriteResult{}, err
	}
	result := interactiveSettingsFromConfig(loaded)
	restoreSearchMCPFeatureSettings(&result, root)
	result.PresetSetReadOnly, result.PresetClearReadOnly = interactivePresetLayerAccess(root)
	// Rust #51253: the TUI bootstrap reads the server's configRequirements/read
	// next to model/list and constrains the model catalog's service tiers with it
	// (app_server_session bootstrap -> service_tier_resolution::
	// constrain_server_service_tiers). The embedded app server answers that
	// request from the same config service, so the settings load that already
	// runs here carries the requirements instead of issuing a second request.
	result.ServiceTierRequirements = interactiveServiceTierRequirements()
	return result, nil
}

// interactiveLoadSettingsForCWD reloads the client-owned preferences for the
// directory a session is about to change into, mirroring Rust
// change_working_directory -> load_new_session_config -> rebuild_config_for_cwd
// (#51510, #61976). The launch-time overrides still apply; only the
// directory-scoped layers move.
func interactiveLoadSettingsForCWD(root *cli.RootOptions, cwd string) (codextea.SettingsWriteResult, error) {
	if root == nil {
		return interactiveLoadSettings(nil)
	}
	scoped := *root
	scoped.Shared.CWD = strings.TrimSpace(cwd)
	return interactiveLoadSettings(&scoped)
}

// interactiveReloadSettingsForCWD adapts interactiveLoadSettingsForCWD to the
// TUI's per-directory reload hook.
func interactiveReloadSettingsForCWD(root *cli.RootOptions) func(cwd string) (codextea.SettingsWriteResult, error) {
	return func(cwd string) (codextea.SettingsWriteResult, error) {
		return interactiveLoadSettingsForCWD(root, cwd)
	}
}

// interactivePresetLayerAccess resolves #54380's config ownership guard. Set
// checks the highest layer defining the slot; clear is blocked when any
// non-user layer defines it because deleting the user value would reveal the
// shadowed one.
func interactivePresetLayerAccess(root *cli.RootOptions) (map[string]bool, map[string]bool) {
	read, err := interactiveConfigService(root).Read(&config.ConfigReadParams{IncludeLayers: true})
	if err != nil || read == nil {
		return nil, nil
	}
	return config.TUIPresetLayerAccess(read.Layers, config.ConfigPath(auth.DefaultCodexHome()))
}

// interactiveServiceTierRequirements resolves the embedded app server's
// configRequirements/read response (Rust app-server config_processor answers
// `supportsIndependentSpeedModes: Some(true)` unconditionally, #51253).
func interactiveServiceTierRequirements() *config.ConfigRequirementsReadResponse {
	return config.NewConfigService(auth.DefaultCodexHome()).Requirements()
}

func interactiveSettingsFromConfig(loaded *config.Config) codextea.SettingsWriteResult {
	var values map[string]any
	featureSettings := map[string]bool{}
	maxConcurrentThreads := 0
	if loaded != nil {
		values = loaded.Values
		featureSettings = loaded.FeatureSettings()
		agentsMax := 0
		if agents, err := loaded.AgentsConfig(""); err == nil && agents != nil {
			agentsMax = agents.MaxConcurrentThreadsPerSession
		}
		if v2, err := loaded.MultiAgentV2Config(agentsMax); err == nil && v2 != nil {
			maxConcurrentThreads = v2.MaxConcurrentThreadsPerSession
		}
	}
	// Rust #62905: the /config reasoning-summary row renders the effective
	// model_reasoning_summary (an absent key is a real "Auto (default)").
	reasoningSummary := ""
	if raw, ok := values["model_reasoning_summary"].(string); ok {
		reasoningSummary = strings.ToLower(strings.TrimSpace(raw))
	}
	userMarketplaces, gitMarketplaces := interactivePluginMarketplacesFromConfig(values)
	// A missing `tui.presets` table is a real empty set, not "keep the live
	// presets". SettingsWriteResult uses nil for the latter, so normalize the
	// loaded value to an empty map and let deleting the last preset clear it.
	quickDials := loaded.TUIPresets()
	if quickDials == nil {
		quickDials = map[string]config.TUIPreset{}
	}
	// Rust seeds the Markdown rendering preferences from the effective config
	// before the first preview and refreshes them when resolved session settings
	// activate (markdown_render::preferences::init).
	markdown.InitRenderingFromConfig(config.TuiRenderingFromValues(values))
	return codextea.SettingsWriteResult{
		FeatureSettings:                  featureSettings,
		MultiAgentV2MaxConcurrentThreads: maxConcurrentThreads,
		// Rust #49861/#49856: the configured default for a *new* thread
		// (Config::daybreak_enabled). The TUI's bootstrap thread is persistent,
		// so Rust's `!config.ephemeral` guard always holds here.
		DaybreakDefault:            loaded.DaybreakEnabled(),
		ReasoningSummary:           reasoningSummary,
		ReasoningSummaryAvailable:  true,
		UseMemories:                interactiveMemoryBoolFromConfig(values, "use_memories"),
		GenerateMemories:           interactiveMemoryBoolFromConfig(values, "generate_memories"),
		FeedbackEnabled:            interactiveFeedbackEnabledFromConfig(values),
		DisablePasteBurst:          loaded.DisablePasteBurst(),
		AnimationsEnabled:          interactiveAnimationsEnabled(values),
		ShowTooltips:               interactiveShowTooltips(values),
		ShowServerVersionNotice:    interactiveShowServerVersionNotice(values),
		FullscreenTranscript:       interactiveFullscreenTranscript(values),
		CollapseTurnDetails:        interactiveCollapseTurnDetails(values),
		MaxConversationWidth:       maxConversationWidthFromValues(values),
		MaxConversationWidthSet:    true,
		AlternateScreenMode:        interactiveAlternateScreenMode(values),
		StatusLineUseColors:        interactiveStatusLineUseColors(values),
		StatusLineProvider:         interactiveStatusLineProviderFromConfig(values),
		StatusLineItems:            interactiveTUIStringListFromConfig(values, "status_line"),
		TerminalTitleItems:         interactiveTUIStringListFromConfig(values, "terminal_title"),
		QuestionEscBack:            interactiveQuestionEscBack(values),
		AutoRecap:                  interactiveAutoRecap(values),
		Recap2026Seen:              interactiveBoolFromTUIConfig(values, "recap_2026_seen", false),
		PromptSuggestions:          interactivePromptSuggestions(values),
		MouseScrollSpeed:           interactiveMouseScrollSpeed(values),
		RightClickPaste:            interactiveRightClickPaste(values),
		CopyOnSelect:               interactiveCopyOnSelect(values),
		CopyOnSelectClearSelection: interactiveCopyOnSelectClearSelection(values),
		StartInVimMode:             interactiveStartInVimMode(values),
		ResumeCWD:                  interactiveResumeCWD(values),
		Rendering:                  interactiveRenderingSettings(values),
		Effects:                    interactiveEffectsSettings(values),
		Personality:                interactivePersonalityFromConfig(values),
		Notifications:              interactiveNotificationSettingsFromConfig(values),
		NotificationMethod:         interactiveNotificationMethodFromConfig(values),
		NotificationCondition:      interactiveNotificationConditionFromConfig(values),
		PermissionRequirements:     interactivePermissionRequirementsFromConfig(values),
		HideRateLimitModelNudge:    interactiveHideRateLimitModelNudgeFromConfig(values),
		TUITheme:                   interactiveTUIStringFromConfig(values, "theme"),
		TUIPet:                     interactiveTUIStringFromConfig(values, "pet"),
		SessionPickerView:          interactiveTUIStringFromConfig(values, "session_picker_view"),
		// Rust #67936: close the Command Center sidebar after switching chats.
		CloseCommandCenterOnChatSwitch: interactiveCloseCommandCenterOnChatSwitch(values),
		// Rust #50786: remember the Command Center grouping across launches.
		AgentsOverviewGrouping: interactiveTUIStringFromConfig(values, "agents_overview_grouping"),
		// Rust #54379: `tui.presets` ride along in the TUI local settings.
		QuickDials:             quickDials,
		PluginUserMarketplaces: userMarketplaces,
		PluginGitMarketplaces:  gitMarketplaces,
		HistoryPersistence:     interactiveHistoryPersistenceFromConfig(values),
	}
}

// interactiveHistoryPersistenceFromConfig resolves `history.persistence`
// (Rust HistoryPersistence, kebab-case). The config default is `save-all`.
func interactiveHistoryPersistenceFromConfig(values map[string]any) string {
	history, ok := values["history"].(map[string]any)
	if !ok {
		return "save-all"
	}
	if persistence, ok := history["persistence"].(string); ok && strings.EqualFold(strings.TrimSpace(persistence), "none") {
		return "none"
	}
	return "save-all"
}

// interactiveAnimationsEnabled resolves the effective `tui.animations` value:
// the configured preference combined with the host motion preference
// (Rust #44666). The TUI config default is enabled.
func interactiveAnimationsEnabled(values map[string]any) *bool {
	configured := true
	if raw, ok := interactiveTUIConfig(values)["animations"]; ok {
		if enabled, ok := raw.(bool); ok {
			configured = enabled
		}
	}
	effective := codextui.EffectiveAnimations(configured)
	return &effective
}

// interactiveShowTooltips resolves the configured `tui.show_tooltips` value.
// The TUI config default is enabled, matching Rust's `Tui::default`
// (`show_tooltips: true`).
func interactiveShowTooltips(values map[string]any) *bool {
	enabled := true
	if raw, ok := interactiveTUIConfig(values)["show_tooltips"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveShowServerVersionNotice resolves the configured
// `tui.show_server_version_notice` value (Rust #43698). The config default is
// enabled.
func interactiveShowServerVersionNotice(values map[string]any) *bool {
	enabled := true
	if raw, ok := interactiveTUIConfig(values)["show_server_version_notice"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveFullscreenTranscript resolves the configured
// `tui.fullscreen_transcript` preference (Rust #46883). The config default is
// enabled.
func interactiveFullscreenTranscript(values map[string]any) *bool {
	enabled := true
	if raw, ok := interactiveTUIConfig(values)["fullscreen_transcript"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveCollapseTurnDetails resolves the configured
// `tui.collapse_turn_details` preference (Rust #60554): the full-screen
// transcript summarizes tool calls and collapses completed turns. The config
// default is disabled.
func interactiveCollapseTurnDetails(values map[string]any) *bool {
	enabled := false
	if raw, ok := interactiveTUIConfig(values)["collapse_turn_details"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveCloseCommandCenterOnChatSwitch resolves
// `tui.close_command_center_on_chat_switch` (Rust #67936). The config default
// is disabled.
func interactiveCloseCommandCenterOnChatSwitch(values map[string]any) *bool {
	enabled := false
	if raw, ok := interactiveTUIConfig(values)["close_command_center_on_chat_switch"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveAlternateScreenMode resolves `tui.alternate_screen`. Invalid
// values fall back to auto, matching the config default.
func interactiveAlternateScreenMode(values map[string]any) string {
	mode := "auto"
	if raw, ok := interactiveTUIConfig(values)["alternate_screen"]; ok {
		if configured, ok := raw.(string); ok {
			switch strings.ToLower(strings.TrimSpace(configured)) {
			case "always", "never", "auto":
				mode = strings.ToLower(strings.TrimSpace(configured))
			}
		}
	}
	return mode
}

// interactiveNoAltScreen resolves this launch's terminal ownership. Rust owns
// the screen only when fullscreen transcripts and the alternate screen are both
// enabled (TranscriptMode::resolve); `--no-alt-screen` always wins.
func interactiveNoAltScreen(root *cli.RootOptions, settings codextea.SettingsWriteResult, terminalAppOverSSH bool) bool {
	if root != nil && root.Shared.NoAltScreen {
		return true
	}
	fullscreen := settings.FullscreenTranscript == nil || *settings.FullscreenTranscript
	if !fullscreen {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(settings.AlternateScreenMode)) {
	case "always":
		return false
	case "never":
		return true
	default:
		// auto (the default) uses native scrollback for Apple Terminal over
		// SSH (Rust determine_alt_screen_mode, #47417).
		return terminalAppOverSSH
	}
}

func interactiveNoAltScreenFromValues(root *cli.RootOptions, values map[string]any, terminalAppOverSSH bool) bool {
	return interactiveNoAltScreen(root, codextea.SettingsWriteResult{
		FullscreenTranscript: interactiveFullscreenTranscript(values),
		AlternateScreenMode:  interactiveAlternateScreenMode(values),
	}, terminalAppOverSSH)
}

// interactiveStatusLineProviderFromConfig resolves the local-only
// `tui.status_line_provider` selection (#61211). Malformed values have already
// failed strict config validation; this accessor keeps the last-known nil state
// for programmatic configs.
func interactiveStatusLineProviderFromConfig(values map[string]any) *config.StatusLineProviderSelection {
	tui, ok := values["tui"].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := tui["status_line_provider"]
	if !ok {
		return nil
	}
	selection, err := config.StatusLineProviderSelectionFromValue(raw)
	if err != nil {
		return nil
	}
	return selection
}

// interactiveStatusLineUseColors resolves the configured
// `tui.status_line_use_colors` value (Rust #44857). The TUI config default is
// enabled, matching Rust's `Tui::default` (`status_line_use_colors: true`).
func interactiveStatusLineUseColors(values map[string]any) *bool {
	enabled := true
	if raw, ok := interactiveTUIConfig(values)["status_line_use_colors"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveQuestionEscBack resolves the configured `tui.question_esc_back`
// value (Rust #42889). The TUI config default is enabled, matching Rust's
// `Tui::default` (`question_esc_back: true`).
func interactiveQuestionEscBack(values map[string]any) *bool {
	enabled := true
	if raw, ok := interactiveTUIConfig(values)["question_esc_back"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveAutoRecap resolves the configured `tui.auto_recap` value (Rust
// local_settings). The TUI config default is enabled, matching Rust's
// `Tui::default` (`auto_recap: true`).
func interactiveBoolFromTUIConfig(values map[string]any, key string, fallback bool) bool {
	if raw, ok := interactiveTUIConfig(values)[key]; ok {
		if value, ok := raw.(bool); ok {
			return value
		}
	}
	return fallback
}

func interactiveAutoRecap(values map[string]any) *bool {
	enabled := true
	if raw, ok := interactiveTUIConfig(values)["auto_recap"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactivePromptSuggestions resolves `tui.prompt_suggestions` (Rust
// #47911). The config default is disabled; invalid values keep the default.
func interactivePromptSuggestions(values map[string]any) *bool {
	enabled := false
	if raw, ok := interactiveTUIConfig(values)["prompt_suggestions"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveRightClickPaste resolves the configured `tui.right_click_paste`
// value (#48118). The config default is `auto`, matching Rust's
// `#[serde(default)] RightClickPaste::Auto`; a present-but-non-string value
// falls back to the default because Go's `[tui]` sub-table is not
// value-validated.
func interactiveRightClickPaste(values map[string]any) *string {
	mode := string(tuiapp.RightClickPasteAuto)
	if raw, ok := interactiveTUIConfig(values)["right_click_paste"]; ok {
		if configured, ok := raw.(string); ok {
			mode = string(tuiapp.ParseRightClickPasteMode(configured))
		}
	}
	return &mode
}

// interactiveRightClickPasteValue flattens the resolved setting for the TUI
// options; an unset value is Rust's `auto` default.
func interactiveRightClickPasteValue(mode *string) string {
	if mode == nil {
		return string(tuiapp.RightClickPasteAuto)
	}
	return *mode
}

// interactiveCopyOnSelect resolves `tui.copy_on_select` (`auto`/`always`/
// `never`, default auto).
func interactiveCopyOnSelect(values map[string]any) *string {
	mode := "auto"
	if raw, ok := interactiveTUIConfig(values)["copy_on_select"]; ok {
		if configured, ok := raw.(string); ok {
			switch strings.ToLower(strings.TrimSpace(configured)) {
			case "always":
				mode = "always"
			case "never":
				mode = "never"
			default:
				mode = "auto"
			}
		}
	}
	return &mode
}

// interactiveCopyOnSelectClearSelection resolves
// `tui.copy_on_select_clear_selection` (Rust default false).
func interactiveCopyOnSelectClearSelection(values map[string]any) *bool {
	enabled := false
	if raw, ok := interactiveTUIConfig(values)["copy_on_select_clear_selection"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveCopyOnSelectValue flattens the resolved setting for the TUI
// options; an unset value is Rust's `auto` default.
func interactiveCopyOnSelectValue(mode *string) string {
	if mode == nil {
		return "auto"
	}
	return *mode
}

// interactiveStartInVimMode resolves `tui.vim_mode_default` (default false).
func interactiveStartInVimMode(values map[string]any) *bool {
	enabled := false
	if raw, ok := interactiveTUIConfig(values)["vim_mode_default"]; ok {
		if configured, ok := raw.(bool); ok {
			enabled = configured
		}
	}
	return &enabled
}

// interactiveResumeCWD resolves `tui.resume_cwd` (`ask`/`current`/`session`,
// default ask).
func interactiveResumeCWD(values map[string]any) *string {
	mode := "ask"
	if raw, ok := interactiveTUIConfig(values)["resume_cwd"]; ok {
		if configured, ok := raw.(string); ok {
			switch strings.ToLower(strings.TrimSpace(configured)) {
			case "current":
				mode = "current"
			case "session":
				mode = "session"
			default:
				mode = "ask"
			}
		}
	}
	return &mode
}

func interactiveResumeCWDValue(mode *string) string {
	if mode == nil {
		return "ask"
	}
	return *mode
}

// interactiveMouseScrollSpeed resolves the configured `tui.mouse_scroll_speed`
// multiplier for transcript wheel events (Rust #50209). Rust validates the value
// as a finite positive number while parsing the config
// (`codex-rs/config/src/tui_mouse_scroll.rs`, which rejects anything else with
// "tui.mouse_scroll_speed must be a finite positive number"); Go's `[tui]`
// sub-table is not value-validated, so an absent or unusable setting resolves to
// the Rust default of one row per wheel event (`TranscriptView::default`,
// `LocalSettings.mouse_scroll_speed.unwrap_or(1.0)`).
func interactiveMouseScrollSpeed(values map[string]any) *float64 {
	speed := codextui.MouseScrollSpeedDefault
	if raw, ok := interactiveTUIConfig(values)["mouse_scroll_speed"]; ok {
		switch configured := raw.(type) {
		case float64:
			speed = configured
		case float32:
			speed = float64(configured)
		case int:
			speed = float64(configured)
		case int64:
			speed = float64(configured)
		}
	}
	if !codextui.MouseScrollSpeedValid(speed) {
		speed = codextui.MouseScrollSpeedDefault
	}
	return &speed
}

// interactiveRenderingSettings resolves the `tui.rendering` preferences for the
// TUI runtime so a settings change refreshes the Markdown renderers (Rust
// `LocalSettings::tui.rendering`).
func interactiveRenderingSettings(values map[string]any) *codextea.RenderingSettings {
	rendering := config.TuiRenderingFromValues(values)
	return &codextea.RenderingSettings{
		Mermaid: rendering.Mermaid,
		Math:    rendering.Math,
		Tables:  rendering.Tables,
		Lists:   rendering.Lists,
	}
}

// interactiveEffectsSettings resolves the `tui.effects` preferences (Rust
// `LocalSettings::tui.effects`) so the TUI applies the per-effect gates.
func interactiveEffectsSettings(values map[string]any) *codextea.EffectsSettings {
	effects := config.TuiEffectsFromValues(values)
	return &codextea.EffectsSettings{
		Starfield: effects.Starfield,
		Shimmer:   effects.Shimmer,
		Welcome:   effects.Welcome,
		Effort:    effects.Effort,
		Progress:  effects.Progress,
		Title:     effects.Title,
	}
}

// interactiveLaunchReasoningOverrides mirrors Rust #50811
// (afb436df8b, codex-rs/tui/src/app_server_session.rs::config_request_overrides_from_config)
// for the embedded TUI: reasoning summaries are no longer forced off for new
// threads. Only an explicit launch choice may replace the destination server's
// or the model's reasoning-summary configuration, and a launch choice is
// forwarded whether it enables or disables summaries:
//
//   - a generic `-c key=value` override, or
//   - a profile-scoped user config value that supplies the winning value
//     (Rust `is_launch`: ConfigLayerSource::SessionFlags | User { profile: Some }).
//
// Keys without a launch origin are omitted entirely, so the server and model
// defaults decide. Rust test:
// app/tests/new_session_tests.rs::replacement_uses_server_defaults_and_preserves_explicit_launch_settings.
func interactiveLaunchReasoningOverrides(root *cli.RootOptions) []string {
	overrides := launchReasoningOverrides(root)
	values := make([]string, 0, len(overrides))
	for _, override := range overrides {
		values = append(values, fmt.Sprintf("%s=%v", override.Path, override.Value))
	}
	return values
}

// launchReasoningOverrides resolves the launch-scoped reasoning values as
// dotted config paths (Rust #50811 config_request_overrides_from_config): the
// value of each key whose winning layer is an explicit launch selection.
func launchReasoningOverrides(root *cli.RootOptions) []config.Override {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return nil
	}
	read, err := interactiveConfigService(root).Read(&config.ConfigReadParams{IncludeLayers: true})
	if err != nil || read == nil {
		return nil
	}
	// The effective values carry the generic `-c` overrides and the selected
	// profile; the layer stack identifies which of them were launch choices.
	values := loaded.Values
	layers := read.Layers
	cliKeys := remoteCLIConfigOverrideKeys(root)
	overrides := []config.Override{}
	for _, key := range []string{"model_reasoning_summary", "model_verbosity"} {
		if !launchSettingForKey(layers, cliKeys, key) {
			continue
		}
		value, ok := values[key].(string)
		if !ok {
			continue
		}
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		overrides = append(overrides, config.Override{Path: key, Value: value})
	}
	if launchSettingForKey(layers, cliKeys, "features.concurrent_reasoning_summaries") {
		if features, ok := values["features"].(map[string]any); ok {
			if value, ok := features["concurrent_reasoning_summaries"].(bool); ok {
				overrides = append(overrides, config.Override{
					Path:  "features.concurrent_reasoning_summaries",
					Value: value,
				})
			}
		}
	}
	return overrides
}

// launchSettingForKey reports whether `key` is an explicit launch choice in the
// Rust #50811 sense. `key` may be a dotted path (the concurrent-summary
// feature), which config.HasLaunchSetting does not resolve, so the layer walk
// happens here and keeps Rust's winning-layer predicate.
func launchSettingForKey(layers []config.Layer, cliKVOverrides []string, key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	for _, override := range cliKVOverrides {
		if strings.TrimSpace(override) == key {
			return true
		}
	}
	for index := len(layers) - 1; index >= 0; index-- {
		values, ok := layers[index].Config.(map[string]any)
		if !ok {
			continue
		}
		if _, present := nestedConfigValue(values, key); !present {
			continue
		}
		source := layers[index].Name
		return source.Type == config.LayerSourceSessionFlags ||
			(source.Type == config.LayerSourceUser && source.Profile != nil)
	}
	return false
}

// nestedConfigValue resolves a dotted config path inside one layer's table.
func nestedConfigValue(values map[string]any, dotted string) (any, bool) {
	var current any = values
	for _, part := range strings.Split(dotted, ".") {
		table, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		value, present := table[part]
		if !present {
			return nil, false
		}
		current = value
	}
	return current, true
}

func interactivePluginMarketplacesFromConfig(values map[string]any) (map[string]bool, map[string]bool) {
	userMarketplaces := map[string]bool{}
	gitMarketplaces := map[string]bool{}
	marketplaces, _ := values["marketplaces"].(map[string]any)
	for name, raw := range marketplaces {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		userMarketplaces[name] = true
		entry, _ := raw.(map[string]any)
		gitMarketplaces[name] = strings.TrimSpace(fmt.Sprint(entry["source_type"])) == string(plugin.MarketplaceSourceGit)
	}
	return userMarketplaces, gitMarketplaces
}

func interactiveMemoryBoolFromConfig(values map[string]any, key string) *bool {
	value := true
	if memories, ok := values["memories"].(map[string]any); ok {
		if configured, ok := memories[key].(bool); ok {
			value = configured
		}
	}
	return &value
}

func interactiveFeedbackEnabledFromConfig(values map[string]any) *bool {
	value := true
	if feedback, ok := values["feedback"].(map[string]any); ok {
		if configured, ok := feedback["enabled"].(bool); ok {
			value = configured
		}
	}
	return &value
}

func interactiveConfigService(root *cli.RootOptions) *config.ConfigService {
	service := config.NewConfigService(auth.DefaultCodexHome())
	if root != nil && strings.TrimSpace(root.Shared.Profile) != "" {
		service.SetProfile(root.Shared.Profile)
	}
	return service
}

func interactiveSkillsReader(root *cli.RootOptions) codextea.SkillsListReaderFunc {
	codexHome := auth.DefaultCodexHome()
	service := appserver.NewSkillsServiceWithOptions(&appserver.SkillsServiceOptions{
		Config:              interactiveConfigService(root),
		CodexHome:           codexHome,
		IncludeDefaultRoots: true,
	})
	return func(cwd string, forceReload bool) (appserver.SkillsListResponse, error) {
		cwd = strings.TrimSpace(cwd)
		if cwd == "" {
			cwd = interactiveSessionPickerCWD(root)
		}
		params := &appserver.SkillsListParams{ForceReload: forceReload}
		if cwd != "" {
			params.CWDs = []string{cwd}
		}
		response, err := service.List(params)
		if err != nil || response == nil {
			return appserver.SkillsListResponse{}, err
		}
		return *response, nil
	}
}

func interactiveSkillEnabledWriter(root *cli.RootOptions) codextea.SkillEnabledWriteFunc {
	service := appserver.NewSkillsServiceWithOptions(&appserver.SkillsServiceOptions{
		Config:              interactiveConfigService(root),
		CodexHome:           auth.DefaultCodexHome(),
		IncludeDefaultRoots: true,
	})
	return func(path string, enabled bool) (bool, error) {
		response, err := service.WriteConfig(&appserver.SkillsConfigWriteParams{
			Path:    strings.TrimSpace(path),
			Enabled: enabled,
		})
		if err != nil {
			return false, err
		}
		if response == nil {
			return false, errors.New("skills/config/write returned no response")
		}
		return response.EffectiveEnabled, nil
	}
}

func interactivePluginService() *plugin.PluginService {
	service := plugin.NewPluginService()
	codexHome := auth.DefaultCodexHome()
	service.SetCodexHome(codexHome)
	applyPluginMarketplacePolicyFromHome(service, codexHome)
	// SetCodexHome reloads plugin configuration before the managed marketplace
	// policy is installed. Reload once more so managed local runtimes (for
	// example openai-primary-runtime) retain their configured source and skills.
	if err := service.ReloadConfig(); err != nil {
		slog.Warn("failed to reload plugin config with marketplace policy", "error", err)
	}
	if cfg, err := config.Load(codexHome); err == nil {
		attachPluginRuntimeAuth(service, codexHome, cfg)
	}
	return service
}

func interactivePluginReader(root *cli.RootOptions, service *plugin.PluginService) codextea.PluginListReaderFunc {
	return func(cwd string, forceRefetch bool) (plugin.PluginListResponse, error) {
		cwd = strings.TrimSpace(cwd)
		if cwd == "" {
			cwd = interactiveSessionPickerCWD(root)
		}
		params := &plugin.PluginListParams{IncludeInstalled: true, ForceRefetch: forceRefetch}
		if cwd != "" {
			params.CWDs = []string{cwd}
		}
		return *service.List(params), nil
	}
}

func interactivePluginReaderByID(service *plugin.PluginService) codextea.PluginReadFunc {
	return func(params plugin.PluginReadParams) (plugin.PluginReadResponse, error) {
		response, err := service.Read(&params)
		if err != nil {
			return plugin.PluginReadResponse{}, err
		}
		if response == nil {
			return plugin.PluginReadResponse{}, errors.New("plugin/read returned no response")
		}
		return *response, nil
	}
}

func interactivePluginInstaller(service *plugin.PluginService) codextea.PluginInstallFunc {
	return func(params plugin.PluginInstallParams) (plugin.PluginInstallResponse, error) {
		response, err := service.Install(&params)
		if err != nil {
			return plugin.PluginInstallResponse{}, err
		}
		if response == nil {
			return plugin.PluginInstallResponse{}, errors.New("plugin/install returned no response")
		}
		return *response, nil
	}
}

func interactivePluginUninstaller(service *plugin.PluginService) codextea.PluginUninstallFunc {
	return func(params plugin.PluginUninstallParams) (plugin.PluginUninstallResponse, error) {
		response, err := service.Uninstall(&params)
		if err != nil {
			return plugin.PluginUninstallResponse{}, err
		}
		if response == nil {
			return plugin.PluginUninstallResponse{}, errors.New("plugin/uninstall returned no response")
		}
		return *response, nil
	}
}

func interactivePluginEnabledWriter(root *cli.RootOptions) codextea.PluginEnabledWriteFunc {
	service := interactiveConfigService(root)
	return func(pluginID string, enabled bool) error {
		_, err := service.WriteValue(&config.ConfigValueWriteParams{
			KeyPath:       "plugins." + strings.TrimSpace(pluginID),
			Value:         map[string]any{"enabled": enabled},
			MergeStrategy: config.MergeUpsert,
		})
		return err
	}
}

func interactiveMarketplaceAdder(service *plugin.PluginService) codextea.MarketplaceAddFunc {
	return func(params plugin.MarketplaceAddParams) (plugin.MarketplaceAddResponse, error) {
		response, err := service.AddMarketplace(&params)
		if err != nil {
			return plugin.MarketplaceAddResponse{}, err
		}
		if response == nil {
			return plugin.MarketplaceAddResponse{}, errors.New("marketplace/add returned no response")
		}
		return *response, nil
	}
}

func interactiveMarketplaceRemover(service *plugin.PluginService) codextea.MarketplaceRemoveFunc {
	return func(params plugin.MarketplaceRemoveParams) (plugin.MarketplaceRemoveResponse, error) {
		response, err := service.RemoveMarketplace(&params)
		if err != nil {
			return plugin.MarketplaceRemoveResponse{}, err
		}
		if response == nil {
			return plugin.MarketplaceRemoveResponse{}, errors.New("marketplace/remove returned no response")
		}
		return *response, nil
	}
}

func interactiveMarketplaceUpgrader(service *plugin.PluginService) codextea.MarketplaceUpgradeFunc {
	return func(params plugin.MarketplaceUpgradeParams) (plugin.MarketplaceUpgradeResponse, error) {
		response, err := service.UpgradeMarketplace(&params)
		if err != nil {
			return plugin.MarketplaceUpgradeResponse{}, err
		}
		if response == nil {
			return plugin.MarketplaceUpgradeResponse{}, errors.New("marketplace/upgrade returned no response")
		}
		return *response, nil
	}
}

func interactiveFuzzyFileSearchReader(root *cli.RootOptions) codextea.FuzzyFileSearchReaderFunc {
	service := appserver.NewMiscService()
	return func(query string, cwd string, cancellationToken string) (appserver.FuzzyFileSearchResponse, error) {
		cwd = strings.TrimSpace(cwd)
		if cwd == "" {
			cwd = interactiveSessionPickerCWD(root)
		}
		params := &appserver.FuzzyFileSearchParams{Query: query}
		if cwd != "" {
			params.Roots = []string{cwd}
		}
		if cancellationToken = strings.TrimSpace(cancellationToken); cancellationToken != "" {
			params.CancellationToken = &cancellationToken
		}
		response, err := service.FuzzyFileSearch(context.Background(), params)
		if err != nil || response == nil {
			return appserver.FuzzyFileSearchResponse{}, err
		}
		return *response, nil
	}
}

func interactiveDebugConfigReader(root *cli.RootOptions) codextea.DebugConfigReaderFunc {
	return func() ([]string, error) {
		service := interactiveConfigService(root)
		params := &config.ConfigReadParams{IncludeLayers: true}
		if cwd := interactiveSessionPickerCWD(root); cwd != "" {
			params.CWD = &cwd
		}
		read, err := service.Read(params)
		if err != nil {
			return nil, err
		}
		requirements := service.Requirements()
		var effectiveRequirements *config.ConfigRequirements
		if requirements != nil {
			effectiveRequirements = requirements.Requirements
		}
		if effectiveRequirements == nil {
			loadedRequirements, err := config.LoadRequirementsFile(filepath.Join(service.CodexHome(), "requirements.toml"))
			if err != nil {
				return nil, err
			}
			effectiveRequirements = loadedRequirements
		}
		return codextui.NewDebugConfigOutput(read, effectiveRequirements, nil), nil
	}
}

func interactivePersonalityFromConfig(values map[string]any) chatwidget.Personality {
	if values == nil {
		return ""
	}
	value, ok := values["personality"].(string)
	if !ok {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case string(chatwidget.PersonalityFriendly):
		return chatwidget.PersonalityFriendly
	case string(chatwidget.PersonalityPragmatic):
		return chatwidget.PersonalityPragmatic
	case string(chatwidget.PersonalityNone):
		return chatwidget.PersonalityNone
	default:
		return ""
	}
}

func interactiveHideRateLimitModelNudgeFromConfig(values map[string]any) *bool {
	if values == nil {
		return nil
	}
	// Accept both Rust's `notice` table and the legacy Go `notices` name;
	// the Rust name wins when both are present.
	for _, table := range []string{"notice", "notices"} {
		if notices, ok := values[table].(map[string]any); ok {
			if value, ok := notices["hide_rate_limit_model_nudge"].(bool); ok {
				return &value
			}
		}
	}
	return nil
}

func interactiveNotificationSettingsFromConfig(values map[string]any) *chatwidget.NotificationsSetting {
	tui := interactiveTUIConfig(values)
	raw, ok := tui["notifications"]
	if !ok {
		return &chatwidget.NotificationsSetting{Enabled: true}
	}
	switch typed := raw.(type) {
	case bool:
		return &chatwidget.NotificationsSetting{Enabled: typed}
	case []string:
		return &chatwidget.NotificationsSetting{Custom: copyNotificationTypes(typed), CustomSet: true}
	case []any:
		items := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				items = append(items, text)
			}
		}
		return &chatwidget.NotificationsSetting{Custom: copyNotificationTypes(items), CustomSet: true}
	case string:
		return &chatwidget.NotificationsSetting{Custom: []string{typed}, CustomSet: true}
	default:
		return &chatwidget.NotificationsSetting{Enabled: true}
	}
}

func interactiveNotificationMethodFromConfig(values map[string]any) codextui.NotificationMethod {
	tui := interactiveTUIConfig(values)
	value, _ := tui["notification_method"].(string)
	switch strings.ToLower(strings.TrimSpace(value)) {
	case string(codextui.NotificationMethodOSC9):
		return codextui.NotificationMethodOSC9
	case string(codextui.NotificationMethodBEL):
		return codextui.NotificationMethodBEL
	default:
		return codextui.NotificationMethodAuto
	}
}

func interactiveNotificationConditionFromConfig(values map[string]any) codextui.NotificationCondition {
	tui := interactiveTUIConfig(values)
	value, _ := tui["notification_condition"].(string)
	switch strings.ToLower(strings.TrimSpace(value)) {
	case string(codextui.NotificationConditionAlways):
		return codextui.NotificationConditionAlways
	default:
		return codextui.NotificationConditionUnfocused
	}
}

func interactiveTUIConfig(values map[string]any) map[string]any {
	if values == nil {
		return map[string]any{}
	}
	tui, ok := values["tui"].(map[string]any)
	if !ok || tui == nil {
		return map[string]any{}
	}
	return tui
}

func interactiveTUIStringFromConfig(values map[string]any, key string) string {
	tui := interactiveTUIConfig(values)
	value, _ := tui[key].(string)
	return strings.TrimSpace(value)
}

// interactiveTUIStringListFromConfig resolves an optional ordered string list
// such as `tui.status_line` or `tui.terminal_title`. Nil means the key was not
// configured; an explicitly empty list is preserved because Rust uses it to
// disable the corresponding surface.
func interactiveTUIStringListFromConfig(values map[string]any, key string) *[]string {
	raw, ok := interactiveTUIConfig(values)[key]
	if !ok {
		return nil
	}
	var items []string
	switch typed := raw.(type) {
	case []string:
		items = make([]string, len(typed))
		copy(items, typed)
	case []any:
		items = make([]string, 0, len(typed))
		for _, item := range typed {
			value, ok := item.(string)
			if !ok {
				return nil
			}
			items = append(items, value)
		}
	default:
		return nil
	}
	return &items
}

// optionalTUISettingList copies a configured list into tea options without
// collapsing an explicitly empty selection into the nil/default form.
func optionalTUISettingList(values *[]string) []string {
	if values == nil {
		return nil
	}
	items := make([]string, len(*values))
	copy(items, *values)
	return items
}

func normalizeNotificationTypes(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func copyNotificationTypes(values []string) []string {
	return append([]string(nil), values...)
}

func interactivePermissionRequirementsFromConfig(values map[string]any) *chatwidget.PermissionRequirements {
	requirements, ok := values["requirements"].(map[string]any)
	if !ok || requirements == nil {
		return nil
	}
	out := chatwidget.PermissionRequirements{}
	has := false
	if policies := interactiveStringListFromEitherKey(requirements, "allowed_approval_policies", "allowedApprovalPolicies"); len(policies) > 0 {
		has = true
		out.AllowedApprovalPolicies = interactiveApprovalPoliciesFromStrings(policies)
	}
	if reviewers := interactiveStringListFromEitherKey(requirements, "allowed_approvals_reviewers", "allowedApprovalsReviewers"); len(reviewers) > 0 {
		has = true
		out.AllowedReviewers = interactiveApprovalReviewersFromStrings(reviewers)
	}
	if profiles, ok := interactiveBoolMapFromEitherKey(requirements, "allowed_permission_profiles", "allowedPermissionProfiles"); ok {
		has = true
		out.AllowedProfiles = profiles
	}
	if modes := interactiveStringListFromEitherKey(requirements, "allowed_windows_sandbox_implementations", "allowedWindowsSandboxImplementations"); len(modes) > 0 {
		has = true
		out.AllowedWindowsSandboxModes = interactiveWindowsSandboxModesFromStrings(modes)
	}
	if !has {
		return nil
	}
	return &out
}

func interactivePermissionRequirementsFromConfigRequirements(requirements *config.ConfigRequirements) *chatwidget.PermissionRequirements {
	if requirements == nil {
		return nil
	}
	out := chatwidget.PermissionRequirements{}
	has := false
	if len(requirements.AllowedApprovalPolicies) > 0 {
		values := make([]string, 0, len(requirements.AllowedApprovalPolicies))
		for _, policy := range requirements.AllowedApprovalPolicies {
			values = append(values, string(policy))
		}
		has = true
		out.AllowedApprovalPolicies = interactiveApprovalPoliciesFromStrings(values)
	}
	if len(requirements.AllowedApprovalsReviewers) > 0 {
		values := make([]string, 0, len(requirements.AllowedApprovalsReviewers))
		for _, reviewer := range requirements.AllowedApprovalsReviewers {
			values = append(values, string(reviewer))
		}
		has = true
		out.AllowedReviewers = interactiveApprovalReviewersFromStrings(values)
	}
	if requirements.AllowedPermissionProfiles != nil {
		has = true
		out.AllowedProfiles = make(map[string]bool, len(requirements.AllowedPermissionProfiles))
		for key, value := range requirements.AllowedPermissionProfiles {
			if strings.TrimSpace(key) != "" {
				out.AllowedProfiles[strings.TrimSpace(key)] = value
			}
		}
	}
	if len(requirements.AllowedWindowsSandboxImplementations) > 0 {
		values := make([]string, 0, len(requirements.AllowedWindowsSandboxImplementations))
		for _, mode := range requirements.AllowedWindowsSandboxImplementations {
			values = append(values, string(mode))
		}
		has = true
		out.AllowedWindowsSandboxModes = interactiveWindowsSandboxModesFromStrings(values)
	}
	if !has {
		return nil
	}
	return &out
}

func interactiveApprovalPoliciesFromStrings(values []string) []chatwidget.ApprovalPolicy {
	out := []chatwidget.ApprovalPolicy{}
	seen := map[chatwidget.ApprovalPolicy]bool{}
	for _, value := range values {
		var policy chatwidget.ApprovalPolicy
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "on-request", "on_request":
			policy = chatwidget.ApprovalOnRequest
		case "never":
			policy = chatwidget.ApprovalNever
		default:
			continue
		}
		if !seen[policy] {
			seen[policy] = true
			out = append(out, policy)
		}
	}
	return out
}

func interactiveApprovalReviewersFromStrings(values []string) []chatwidget.ApprovalsReviewer {
	out := []chatwidget.ApprovalsReviewer{}
	seen := map[chatwidget.ApprovalsReviewer]bool{}
	for _, value := range values {
		var reviewer chatwidget.ApprovalsReviewer
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "user":
			reviewer = chatwidget.ApprovalsReviewerUser
		case "auto_review", "auto-review", "guardian_subagent":
			reviewer = chatwidget.ApprovalsReviewerAutoReview
		default:
			continue
		}
		if !seen[reviewer] {
			seen[reviewer] = true
			out = append(out, reviewer)
		}
	}
	return out
}

func interactiveWindowsSandboxModesFromStrings(values []string) []chatwidget.WindowsSandboxMode {
	out := []chatwidget.WindowsSandboxMode{}
	seen := map[chatwidget.WindowsSandboxMode]bool{}
	for _, value := range values {
		var mode chatwidget.WindowsSandboxMode
		switch strings.ToLower(strings.TrimSpace(value)) {
		case string(chatwidget.WindowsSandboxModeDefault):
			mode = chatwidget.WindowsSandboxModeDefault
		case string(chatwidget.WindowsSandboxModeElevated):
			mode = chatwidget.WindowsSandboxModeElevated
		case string(chatwidget.WindowsSandboxModeUnelevated):
			mode = chatwidget.WindowsSandboxModeUnelevated
		case string(chatwidget.WindowsSandboxModeDisabled):
			mode = chatwidget.WindowsSandboxModeDisabled
		default:
			continue
		}
		if !seen[mode] {
			seen[mode] = true
			out = append(out, mode)
		}
	}
	return out
}

func interactiveStringListFromEitherKey(values map[string]any, snake string, camel string) []string {
	if list := interactiveStringListFromConfigValue(values[snake]); len(list) > 0 {
		return list
	}
	return interactiveStringListFromConfigValue(values[camel])
}

func interactiveStringListFromConfigValue(raw any) []string {
	switch typed := raw.(type) {
	case []string:
		return normalizeNotificationTypes(typed)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			out = append(out, fmt.Sprint(item))
		}
		return normalizeNotificationTypes(out)
	case string:
		return normalizeNotificationTypes([]string{typed})
	default:
		return nil
	}
}

func interactiveBoolMapFromEitherKey(values map[string]any, snake string, camel string) (map[string]bool, bool) {
	if out, ok := interactiveBoolMapFromConfigValue(values[snake]); ok {
		return out, true
	}
	return interactiveBoolMapFromConfigValue(values[camel])
}

func interactiveBoolMapFromConfigValue(raw any) (map[string]bool, bool) {
	switch typed := raw.(type) {
	case map[string]bool:
		out := make(map[string]bool, len(typed))
		for key, value := range typed {
			if strings.TrimSpace(key) != "" {
				out[strings.TrimSpace(key)] = value
			}
		}
		return out, true
	case map[string]any:
		out := make(map[string]bool, len(typed))
		for key, rawValue := range typed {
			value, ok := rawValue.(bool)
			if ok && strings.TrimSpace(key) != "" {
				out[strings.TrimSpace(key)] = value
			}
		}
		return out, true
	default:
		return nil, false
	}
}

// interactiveKeymapLoadOptions is the layer stack every host-side client
// preference read uses. Rust #64641 builds the TUI's local settings from the
// final `ConfigLayerStack` (`LocalSettings::from_layers`) instead of the
// bootstrap parse, so a managed layer only the final load sees still reaches
// paste-burst handling and alternate-screen selection. The managed layer is
// resolved the same way the embedded app server resolves it.
func interactiveKeymapLoadOptions(root *cli.RootOptions) *config.EffectiveOptions {
	options := &config.EffectiveOptions{
		IncludeManagedConfig: true,
		ManagedConfigPath:    config.AppServerManagedConfigPath(),
	}
	if root == nil {
		return options
	}
	options.Profile = root.Shared.Profile
	options.CWD = root.Shared.CWD
	options.RawOverrides = append([]string(nil), root.ConfigOverrides...)
	options.EnableFeatures = root.EnableFeatures
	options.DisableFeatures = root.DisableFeatures
	return options
}

func interactiveKeymapEditMessage(edit codextui.KeymapEdit) string {
	switch edit.Operation {
	case codextui.KeymapEditUnbind:
		return "Unbound " + edit.Context + "." + edit.Action + "."
	case codextui.KeymapEditUnset:
		return "Reset " + edit.Context + "." + edit.Action + " to defaults."
	default:
		return "Updated " + edit.Context + "." + edit.Action + " to " + strings.Join(edit.Bindings, ", ") + "."
	}
}

func interactiveSessionPickerItems(root *cli.RootOptions) []codextui.SessionSummary {
	cwd := strings.TrimSpace(interactiveSessionPickerCWD(root))
	scope := codextea.SessionPickerScope{All: cwd == ""}
	if cwd != "" {
		scope.CWDs = []string{cwd}
	}
	items, _, _, _ := interactiveSessionPickerItemsForScope(root, scope, "")
	return items
}

// interactiveSessionPickerItemsForScope lists one page of the picker's rows
// for the directory and status scope it asked for (Rust ThreadListCwdFilter +
// ThreadListParams.archived). All matches every directory; CWDs carries the
// Cwd filter's single directory or the Repo filter's expanded checkout set.
// cursor continues a listing whose first page already arrived.
func interactiveSessionPickerItemsForScope(root *cli.RootOptions, scope codextea.SessionPickerScope, cursor string) ([]codextui.SessionSummary, string, string, error) {
	return interactiveSessionPickerItemsForScopeWithRuntime(root, scope, cursor, nil)
}

func interactiveSessionPickerItemsForScopeWithRuntime(root *cli.RootOptions, scope codextea.SessionPickerScope, cursor string, runtime *state.StateRuntime) ([]codextui.SessionSummary, string, string, error) {
	// Rust #58202: the resume picker includes every provider so chats saved
	// under a previous provider stay discoverable; fork lookups still filter by
	// the current provider.
	store := newSessionStore()
	options := codextui.SessionSourceOptions{
		CWD:             interactiveSessionPickerCWD(root),
		IncludeArchived: true,
		Archived:        scope.Archived,
		Cursor:          strings.TrimSpace(cursor),
		Limit:           interactiveSessionPickerPageSize(scope),
		// Rust #54175: local session discovery always groups linked checkouts;
		// the retired `worktrees` flag no longer gates it.
		WorktreesEnabled: true,
	}
	if scope.All {
		options.MatchAllCWDs = true
	} else if len(scope.CWDs) > 0 {
		options.CWDs = append([]string(nil), scope.CWDs...)
	}
	// Rust's resume picker asks thread/list for a state-database-only first
	// page (codex-rs/tui/src/resume_picker.rs: PageLoadMode::StateDbOnly) and
	// only falls back to the filesystem scan when the database has nothing to
	// serve. Go's JSON store fallback reads every thread file (seconds on a
	// large home), so it runs only when the database itself is empty: an empty
	// filtered page is authoritative once the database has rows.
	items, nextCursor, stateDB := interactiveSessionPickerStateItemsWithRuntime(store, options, runtime)
	if !stateDB && strings.TrimSpace(cursor) == "" {
		loaded, next, err := codextui.LoadSessionSummaryPage(store, options)
		if err != nil {
			return nil, "", "", err
		}
		items = loaded
		nextCursor = next
	}
	// Rust #58264: the picker marks unread sessions from the backend read
	// receipts, which the embedded state database backs here.
	states := sessionThreadReadStatesWithRuntime(context.Background(), runtime, sessionThreadIDs(items))
	if runtime == nil {
		states = sessionThreadReadStates(context.Background(), store, sessionThreadIDs(items))
	}
	for i := range items {
		value, ok := states[strings.TrimSpace(items[i].ThreadID)]
		if !ok || value.FirstUnreadTurn == nil {
			continue
		}
		items[i].UnreadRevision = strings.TrimSpace(value.Revision)
	}
	return codextui.StampSessionSummariesBackend(items, codextui.ProcessBackendID()), nextCursor, "", nil
}

// interactiveSessionPickerPageSize maps a picker listing scope onto the
// thread/list page size (Rust PAGE_SIZE, or the lookup's explicit limit).
func interactiveSessionPickerPageSize(scope codextea.SessionPickerScope) int {
	if scope.Limit > 0 {
		return scope.Limit
	}
	return codextui.SessionPickerPageSize
}

// interactiveSessionPickerStateItems mirrors Rust's state-database-only picker
// page. Reading the indexed thread metadata keeps resume startup independent of
// the size of the session history; the JSON store path is only the fallback
// for homes whose state database is still empty.
func interactiveSessionPickerStateItems(store *session.Store, options codextui.SessionSourceOptions) ([]codextui.SessionSummary, string, bool) {
	return interactiveSessionPickerStateItemsWithRuntime(store, options, nil)
}

func interactiveSessionPickerStateItemsWithRuntime(store *session.Store, options codextui.SessionSourceOptions, runtime *state.StateRuntime) ([]codextui.SessionSummary, string, bool) {
	if store == nil {
		return nil, "", false
	}
	codexHome := sessionCodexHome(store)
	if codexHome == "" {
		return nil, "", false
	}
	sqliteConfig, err := state.SqliteConfigForCodexHome(codexHome)
	if err != nil {
		return nil, "", false
	}
	ownedRuntime := false
	if runtime == nil {
		var err error
		runtime, err = state.InitStateRuntime(context.Background(), sqliteConfig, "openai")
		if err != nil {
			return nil, "", false
		}
		ownedRuntime = true
	}
	if ownedRuntime {
		defer func() { _ = runtime.Close() }()
	}
	rows, err := runtime.ListThreadRows(context.Background())
	if err != nil || len(rows) == 0 {
		return nil, "", false
	}
	indexedNames := appserver.IndexedThreadNamesForRows(codexHome, rows)
	cwds := codextui.SessionSourceCWDs(options)
	// Rust pages one SessionStatus at a time (thread_list_params.archived).
	// An unscoped listing (the Delete picker) keeps the merged page.
	groups := []bool{false}
	if options.Archived != nil {
		groups = []bool{*options.Archived}
	} else if options.IncludeArchived {
		groups = []bool{false, true}
	}
	var items []codextui.SessionSummary
	nextCursor := ""
	for _, archived := range groups {
		listOptions := session.ListOptions{
			SortKey:       session.SortRecencyAt,
			SortDirection: session.SortDesc,
			CWDSet:        len(cwds) > 0,
			CWDs:          cwds,
			Archived:      archived,
		}
		projected := appserver.RecordsFromStateRows(rows, indexedNames, listOptions)
		pageItems, pageNext, listErr := codextui.SessionSummaryPageFromRecords(store, projected, options, archived)
		if listErr != nil {
			return nil, "", false
		}
		items = append(items, pageItems...)
		if len(groups) == 1 {
			nextCursor = pageNext
		}
	}
	return codextui.MergeSessionSummaryGroups(items, options.Limit), nextCursor, true
}

// interactiveHistoryModelProvider mirrors Rust #49161's history provider:
// the effective local provider is used for local discovery, defaulting to the
// built-in OpenAI provider when configuration omits one.
func interactiveHistoryModelProvider(root *cli.RootOptions) string {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return ""
	}
	if provider := interactiveStringFromConfig(loaded.Values, "model_provider"); provider != "" {
		return provider
	}
	return "openai"
}

func interactiveSessionActionHandler(root *cli.RootOptions) codextea.SessionActionFunc {
	return func(selection codextui.SessionSelection) (*codextui.SessionSummary, error) {
		// Rust #54681: a thread id alone does not identify its backend. Reject
		// a picker selection that belongs elsewhere before touching the store.
		if err := selection.Target.EnsureBackend(codextui.ProcessBackendID()); err != nil {
			return nil, err
		}
		store := newSessionStore()
		threadID := session.ThreadID(strings.TrimSpace(selection.Target.ThreadID))
		if threadID == "" {
			return nil, errors.New("session action requires a thread id")
		}
		switch selection.Kind {
		case codextui.SessionSelectionFork:
			// Match the app server's thread/fork: an archived source cannot be
			// forked until it is unarchived (Rust thread_resume/fork gating).
			if record, err := store.Read(threadID, true, true); err == nil && record != nil && record.Archived {
				return nil, archivedSessionStartError(threadID)
			}
			record, err := store.Fork(threadID, session.ForkOptions{Mode: session.ForkAll})
			if err != nil {
				return nil, err
			}
			return firstSessionSummary(store, record), nil
		case codextui.SessionSelectionArchive:
			if err := store.Archive(threadID); err != nil {
				return nil, err
			}
			return nil, nil
		case codextui.SessionSelectionUnarchive:
			record, err := store.Unarchive(threadID)
			if err != nil {
				return nil, err
			}
			return firstSessionSummary(store, record), nil
		case codextui.SessionSelectionDelete:
			threadIDs, err := store.SubtreeThreadIDs(threadID)
			if err != nil {
				return nil, err
			}
			for _, id := range session.DeleteOrderForSubtree(threadIDs) {
				if err := store.Delete(id); err != nil && !errors.Is(err, session.ErrThreadNotFound) {
					return nil, err
				}
			}
			return nil, nil
		default:
			return nil, nil
		}
	}
}

func interactiveRenameThreadHandler() codextea.ThreadRenameFunc {
	return func(threadID string, name string) error {
		threadID = strings.TrimSpace(threadID)
		name = strings.TrimSpace(name)
		if threadID == "" {
			return errors.New("rename requires a thread id")
		}
		if name == "" {
			return errors.New("thread name must not be empty")
		}
		store := newSessionStore()
		record, err := store.Read(session.ThreadID(threadID), false, true)
		if err != nil {
			return err
		}
		extra := make(map[string]any, len(record.Metadata.Extra)+1)
		for key, value := range record.Metadata.Extra {
			extra[key] = value
		}
		extra["thread_name_explicit"] = true
		_, err = store.UpdateMetadata(session.ThreadID(threadID), &session.MetadataPatch{Title: &name, Extra: extra}, false)
		if err != nil {
			return err
		}
		return rollout.AppendThreadName(auth.DefaultCodexHome(), threadID, name)
	}
}

func interactiveDaybreakUpdateHandler() codextea.DaybreakUpdateFunc {
	return func(threadID string, enabled bool) error {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return errors.New("Daybreak update requires a thread id")
		}
		value := enabled
		store := newSessionStore()
		_, err := store.UpdateMetadata(session.ThreadID(threadID), &session.MetadataPatch{DaybreakEnabled: &value}, false)
		return err
	}
}

func interactiveLogoutHandler(ctx context.Context, root *cli.RootOptions) codextea.LogoutFunc {
	return func() error {
		if ctx == nil {
			ctx = context.Background()
		}
		var overrides []string
		if root != nil {
			overrides = root.ConfigOverrides
		}
		codexHome := auth.DefaultCodexHome()
		storeOptions, err := authStoreOptionsFromConfig(codexHome, overrides)
		if err != nil {
			return err
		}
		_, err = auth.LogoutWithRevoke(ctx, codexHome, storeOptions)
		return err
	}
}

func interactiveOpenDesktopThread(threadID string) error {
	threadID = strings.TrimSpace(threadID)
	// The Desktop app resolves codex://threads/<id> against the shared SQLite
	// state DB (the same projection Rust's app-server maintains at
	// thread/start). CLI-created threads only exist as rollout JSONL until they
	// are reconciled, so make the current session visible before handing it
	// off; otherwise the app launches but cannot open the session.
	if err := interactiveReconcileDesktopThread(threadID); err != nil {
		return err
	}
	url := tuiapp.DesktopThreadURL(threadID)
	command := exec.Command("powershell.exe", "-NoProfile", "-Command", tuiapp.WindowsDesktopAppLaunchScript(url))
	// Rust #48483: the Desktop handoff only needs the URL activation, so the
	// PowerShell shim must not flash a console window over the TUI.
	envutil.SuppressConsoleWindow(command)
	_, err := command.Output()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
			return errors.New(stderr)
		}
		return fmt.Errorf("failed to launch the Desktop app through PowerShell with %s", exitErr.ProcessState)
	}
	return fmt.Errorf("failed to launch the Desktop app through PowerShell: %w", err)
}

// interactiveReconcileDesktopThread projects the current thread's authoritative
// rollout into the SQLite state DB so the Desktop app can find and open it.
// Sessions owned by a remote app-server have no local rollout; for those we
// fall through to the launch and let the owning server's state projection
// serve the deep link.
func interactiveReconcileDesktopThread(threadID string) error {
	if strings.TrimSpace(threadID) == "" {
		return nil
	}
	codexHome := auth.DefaultCodexHome()
	path, err := rollout.FindThreadPath(codexHome, threadID, false)
	if err == nil {
		return reconcileStateForDesktopHandoff(codexHome, path)
	}
	// A session that has not produced its first turn yet has no rollout file
	// (Rust's app-server materializes one at thread/start). Without it the
	// Desktop app cannot resolve the deep link and silently fails to open the
	// session, so materialize a session_meta-only rollout before handing off.
	record, readErr := newSessionStore().Read(session.ThreadID(threadID), true, false)
	if readErr != nil || record == nil {
		return nil
	}
	path, err = materializeDesktopHandoffRollout(codexHome, record)
	if err != nil {
		return err
	}
	return reconcileStateForDesktopHandoff(codexHome, path)
}

func materializeDesktopHandoffRollout(codexHome string, record *session.Record) (string, error) {
	if record == nil {
		return "", errors.New("session record is nil")
	}
	now := record.CreatedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome:                  codexHome,
		SessionID:                  record.SessionID,
		SessionPrefix:              record.Metadata.SessionPrefix,
		ThreadID:                   string(record.ID),
		ForkedFromID:               string(record.ForkedFromID),
		Source:                     record.Metadata.Source,
		ThreadSource:               record.Metadata.ThreadSource,
		Originator:                 record.Metadata.Originator,
		CWD:                        record.Metadata.CWD,
		Model:                      record.Metadata.Model,
		ModelProvider:              record.Metadata.ModelProvider,
		HistoryMode:                record.Metadata.HistoryMode,
		HistoryBase:                desktopHistoryPositionFromRecord(record.HistoryBase),
		MemoryMode:                 record.Metadata.MemoryMode,
		ParentThreadID:             string(record.ParentThreadID),
		BaseInstructions:           record.Metadata.BaseInstructions,
		BaseInstructionsProvenance: cloneInteractiveBaseInstructionsProvenance(record.Metadata.BaseInstructionsProvenance),
		AgentNickname:              record.Metadata.AgentNickname,
		AgentRole:                  record.Metadata.AgentRole,
		AgentPath:                  record.Metadata.AgentPath,
		DynamicTools:               record.Metadata.DynamicTools,
		SelectedCapabilityRoots:    record.Metadata.SelectedCapabilityRoots,
		MultiAgentVersion:          record.Metadata.MultiAgentVersion,
		ContextWindow:              record.Metadata.ContextWindow,
		CLIVersion:                 record.Metadata.CLIVersion,
		Git:                        record.Metadata.Git,
		Extra:                      record.Metadata.Extra,
		Now:                        now,
	})
	if err != nil {
		return "", fmt.Errorf("failed to materialize session rollout for Desktop handoff: %w", err)
	}
	if err := recorder.Close(); err != nil {
		return "", fmt.Errorf("failed to finalize session rollout for Desktop handoff: %w", err)
	}
	return recorder.Path(), nil
}

func desktopHistoryPositionFromRecord(value *session.HistoryPosition) *rollout.HistoryPosition {
	if value == nil || value.EndOrdinalExclusive == 0 || value.EndByteOffset == 0 {
		return nil
	}
	return &rollout.HistoryPosition{
		ThreadID:            string(value.ThreadID),
		EndOrdinalExclusive: value.EndOrdinalExclusive,
		EndByteOffset:       value.EndByteOffset,
	}
}

func cloneInteractiveBaseInstructionsProvenance(value *session.BaseInstructionsProvenance) *session.BaseInstructionsProvenance {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func reconcileStateForDesktopHandoff(codexHome string, rolloutPath string) error {
	compatiblePath, err := rollout.EnsureRustCompatibleSessionMeta(rolloutPath)
	if err != nil {
		return fmt.Errorf("failed to prepare this session for Desktop handoff: %w", err)
	}
	rolloutPath = compatiblePath
	meta, metaErr := rollout.FirstSessionMeta(rolloutPath)
	if metaErr == nil && meta != nil && strings.TrimSpace(meta.ID) != "" {
		record, readErr := session.NewStore(filepath.Join(codexHome, "sessions")).Read(session.ThreadID(meta.ID), true, true)
		if readErr != nil || record == nil {
			record, _ = rollout.RecordFromPath(rolloutPath, false)
		}
		if record != nil {
			if _, err := rollout.EnsureRustCompatibleSessionHistory(rolloutPath, record); err != nil {
				return fmt.Errorf("failed to prepare this session history for Desktop handoff: %w", err)
			}
		}
	}
	sqliteConfig, err := state.SqliteConfigForCodexHome(codexHome)
	if err != nil {
		return fmt.Errorf("failed to prepare the local state database for Desktop handoff: %w", err)
	}
	runtime, err := state.InitStateRuntime(context.Background(), sqliteConfig, "openai")
	if err != nil {
		return fmt.Errorf("failed to open the local state database for Desktop handoff: %w", err)
	}
	defer runtime.Close()
	if err := runtime.ReconcileRollout(context.Background(), rolloutPath, false); err != nil {
		return fmt.Errorf("failed to register this session with the local state database for Desktop handoff: %w", err)
	}
	return nil
}

// archivedSessionStartError mirrors the app server's archived-session guidance
// (appserver.threadResumeArchivedError) so the local resume/fork handlers can
// surface it and the TUI can offer to unarchive and retry (Rust
// session_start.rs complete_session_start).
func archivedSessionStartError(threadID session.ThreadID) error {
	id := strings.TrimSpace(string(threadID))
	return errors.New("session " + id + " is archived. Run `codex unarchive " + id + "` to unarchive it first.")
}

// interactiveUnarchiveThreadHandler unarchives the displayed conversation from
// the TUI's archived read-only view (Rust #61486). The embedded store owns the
// record, matching the app server's thread/unarchive.
func interactiveUnarchiveThreadHandler() func(threadID string) error {
	return func(threadID string) error {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return errors.New("unarchive requires a thread id")
		}
		_, err := newSessionStore().Unarchive(session.ThreadID(threadID))
		return err
	}
}

func interactiveResumeSessionHandler(root *cli.RootOptions) codextea.SessionResumeFunc {
	return interactiveResumeSessionHandlerWithBackend(root, nil)
}

func interactiveResumeSessionHandlerWithBackend(root *cli.RootOptions, backend *interactiveLocalSessionBackend) codextea.SessionResumeFunc {
	return func(selection codextui.SessionSelection) (codextea.SessionResumeResponse, error) {
		// Rust #54681: reject a foreign backend before changing session state.
		if err := selection.Target.EnsureBackend(codextui.ProcessBackendID()); err != nil {
			return codextea.SessionResumeResponse{}, err
		}
		if backend != nil {
			response, err := backend.resumeSession(context.Background(), selection)
			if err == nil {
				return response, nil
			}
			if !errors.Is(err, errInteractivePaginatedHistoryUnavailable) {
				return codextea.SessionResumeResponse{}, wrapInteractivePaginatedHistoryError(err)
			}
		}
		store := newSessionStore()
		if backend != nil && backend.store != nil {
			store = backend.store
		}
		threadID := session.ThreadID(strings.TrimSpace(selection.Target.ThreadID))
		if threadID == "" {
			return codextea.SessionResumeResponse{}, errors.New("resume requires a thread id")
		}
		// Rust pages the history store for a resume window instead of hydrating
		// the whole transcript. The bounded read carries the whole history of a
		// short thread and the newest page of a long one; a record it cannot
		// page keeps the full materialization path.
		tail, tailOK, tailErr := store.ReadTailPage(threadID, interactiveResumeInitialItemBudget)
		paged := tailErr == nil && tailOK && tail.TotalItems > interactiveResumeInitialItemBudget
		var record *session.Record
		if tailErr == nil && tailOK {
			record = tail.Record
			if !paged {
				record.Items = tail.Items
			}
		} else {
			loaded, readErr := store.Read(threadID, true, true)
			if readErr != nil {
				return codextea.SessionResumeResponse{}, readErr
			}
			record = loaded
		}
		// Rust #53816: interactive CLI resume refuses Guardian review threads.
		if record != nil {
			if err := validateResumeTargetSource(record.Metadata.Source, string(record.ParentThreadID)); err != nil {
				return codextea.SessionResumeResponse{}, err
			}
		}
		// Rust session_start.rs: the embedded app server rejects resuming an
		// archived conversation so the TUI can offer to unarchive and retry.
		if record != nil && record.Archived {
			return codextea.SessionResumeResponse{}, archivedSessionStartError(threadID)
		}
		if paged {
			// The bounded read never carries the full history, so the legacy
			// image-generation repair only rewrites the loaded page.
			_ = interactiveRepairImageGenerationItems(&session.Record{ID: record.ID, Items: tail.Items}, auth.DefaultCodexHome())
		} else if interactiveRepairImageGenerationItems(record, auth.DefaultCodexHome()) {
			_ = store.Save(record)
		}
		var tokenUsage *protocol.ThreadTokenUsage
		if restored := appserver.RestoredTokenUsageForRecord(record); restored != nil {
			value := remoteThreadTokenUsage(*restored)
			tokenUsage = &value
		}
		var messages []codextui.Message
		olderCursor := ""
		hasOlder := false
		windowed := false
		// Rust #46739: a long thread opens on its newest page and streams the
		// earlier pages in when the reader reaches the top. The page comes from
		// the bounded read, or from the loaded record after a fallback:
		// projecting every stored item and re-reading the thread file was the
		// dominant resume cost.
		if paged {
			messages = interactiveSessionMessagesFromItems(tail.Items, record.Metadata.CWD, reasoningProjectionChatWidget, false)
			olderCursor, hasOlder, windowed = tail.NextCursor, tail.NextCursor != "", true
		} else if window, cursor, older, ok := interactiveSessionHistoryWindowFromRecord(record); ok {
			messages, olderCursor, hasOlder, windowed = window, cursor, older, true
		}
		if !windowed {
			messages = interactiveSessionMessagesFromRecord(record, reasoningProjectionChatWidget, false)
		}
		return codextea.SessionResumeResponse{
			Summary:            firstSessionSummary(store, record),
			Messages:           messages,
			Status:             "idle",
			TokenUsage:         tokenUsage,
			HasOlderHistory:    hasOlder,
			OlderHistoryCursor: olderCursor,
		}, nil
	}
}

func firstSessionSummary(store *session.Store, record *session.Record) *codextui.SessionSummary {
	if record == nil {
		return nil
	}
	summaries := codextui.SessionSummariesFromRecords(store, []session.Record{*record})
	if len(summaries) == 0 {
		return nil
	}
	summary := &summaries[0]
	// Rust #61183: the fork line shows the parent's cached title when the
	// parent is still readable, and only the id otherwise.
	if forked := strings.TrimSpace(summary.ForkedFromID); forked != "" && store != nil {
		if parent, err := store.Read(session.ThreadID(forked), true, false); err == nil && parent != nil {
			summary.ForkParentTitle = strings.TrimSpace(parent.Title)
		}
	}
	return summary
}

func interactiveSessionMessagesFromRecord(record *session.Record, projection reasoningProjection, showRawReasoning bool) []codextui.Message {
	if record == nil {
		return nil
	}
	return interactiveSessionMessagesFromItems(record.Items, record.Metadata.CWD, projection, showRawReasoning)
}

// interactiveSessionMessagesFromItems projects one window of stored items into
// transcript messages. The older-history loader uses it with a single page so a
// prepended page renders exactly like the initial window.
func interactiveSessionMessagesFromItems(items []session.Item, cwd string, projection reasoningProjection, showRawReasoning bool) []codextui.Message {
	if len(items) == 0 {
		return nil
	}
	messages := make([]codextui.Message, 0, len(items))
	// Rust #46710: a loaded transcript reuses the live rich history cells, so
	// persisted tool calls keep their display variant, status, and detail.
	resume := codextea.NewResumeTranscriptBuilder(cwd, interactiveResumeTranscriptWidth)
	folded := interactiveSessionResumeToolItems(items)
	inReviewMode := false
	for i := range items {
		item := items[i]
		itemType := normalizeInteractiveSessionItemType(item.Type)
		switch itemType {
		case "enteredreviewmode":
			messages = append(messages, resume.Flush()...)
			hint := strings.TrimSpace(firstNonEmptyLocal(item.Text, interactiveSessionItemDataString(item, "review"), remoteTUIAnyString(item.Metadata["review"])))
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
		if interactiveSessionItemIsHiddenContextInstruction(item) || interactiveSessionItemIsReviewUserMessage(item) || (inReviewMode && normalizeInteractiveSessionItemRole(item.Role) == "user") {
			continue
		}
		if interactiveSessionItemIsToolOutput(item) && itemType != "functioncalloutput" {
			// The paired call owns the rendered row (Rust tools.rs).
			continue
		}
		if itemType == "reasoning" {
			// Hidden reasoning between exploration commands stays attached to the
			// open group and renders in the expanded transcript only.
			if text, raw := reasoningProjectionText(sessionItemAsThreadItem(item), projection, showRawReasoning); text != "" || raw != "" {
				if resume.AttachReasoning(strings.TrimSpace(item.ID), text, raw) {
					continue
				}
			}
		}
		if projected, ok := folded[i]; ok {
			if projectedMessages, handled := resume.Project(&projected); handled {
				messages = append(messages, projectedMessages...)
				continue
			}
		}
		messages = append(messages, resume.Flush()...)
		message, ok := interactiveSessionMessageFromItem(item, projection, showRawReasoning)
		if ok {
			messages = append(messages, message)
		}
	}
	messages = append(messages, resume.Flush()...)
	return messages
}

// interactiveResumeTranscriptWidth renders restored history cells at the same
// wrap budget a typical terminal uses; the transcript re-wraps stored text.
const interactiveResumeTranscriptWidth = 100

// interactiveResumeInitialItemBudget is the newest-item window a resumed
// embedded thread starts with. Rust budgets the initial transcript by screens
// and items (#46739); the TUI loads the older pages when the reader reaches the
// top, so a long thread never renders in one pass.
const interactiveResumeInitialItemBudget = 60

// interactiveSessionHistoryWindow loads the newest item page of a stored
// thread: messages in transcript order plus the cursor for the page before it.
func interactiveSessionHistoryWindow(store *session.Store, threadID session.ThreadID, cwd string) ([]codextui.Message, string, bool, error) {
	return interactiveSessionHistoryPage(store, threadID, "", cwd)
}

// interactiveSessionHistoryPage loads one page of stored items, newest first in
// the store and returned in transcript order, with the cursor that addresses
// the page before it.
// interactiveHistoryPageResult is one older page plus the split-turn rows the
// reader has to place next to a turn whose answer lives in the loaded window.
type interactiveHistoryPageResult struct {
	Messages    []codextui.Message
	Next        string
	HasOlder    bool
	SplitTurnID string
	SplitImages []codextui.Message
}

func interactiveSessionHistoryPage(store *session.Store, threadID session.ThreadID, cursor string, cwd string) ([]codextui.Message, string, bool, error) {
	page, err := interactiveSessionHistoryPageSplit(store, threadID, cursor, cwd)
	return page.Messages, page.Next, page.HasOlder, err
}

func interactiveSessionHistoryPageSplit(store *session.Store, threadID session.ThreadID, cursor string, cwd string) (interactiveHistoryPageResult, error) {
	if store == nil {
		return interactiveHistoryPageResult{}, nil
	}
	page, err := store.ListItems(threadID, session.ListItemsOptions{
		PageSize:      interactiveResumeInitialItemBudget,
		SortDirection: session.SortDesc,
		Cursor:        cursor,
	})
	if err != nil {
		return interactiveHistoryPageResult{}, err
	}
	items := make([]session.Item, 0, len(page.Items))
	for index := len(page.Items) - 1; index >= 0; index-- {
		items = append(items, page.Items[index])
	}
	// A page older than the loaded window restores each interrupted turn's
	// notice at the boundary this page owns (Rust #60554
	// project_older_history_cells); the initial window renders through
	// replay, which has no older-page boundaries to place.
	var messages []codextui.Message
	var splitTurnID string
	var splitImages []codextui.Message
	if strings.TrimSpace(cursor) == "" {
		messages = interactiveSessionMessagesFromItems(items, cwd, reasoningProjectionChatWidget, false)
	} else {
		messages, splitTurnID, splitImages = interactivePageMessagesSplit(store, threadID, items, cwd)
	}
	next := strings.TrimSpace(page.NextCursor)
	return interactiveHistoryPageResult{
		Messages:    messages,
		Next:        next,
		HasOlder:    next != "",
		SplitTurnID: splitTurnID,
		SplitImages: splitImages,
	}, nil
}

// interactiveSessionHistoryWindowFromRecord cuts the newest item page from a
// record the caller already loaded. Rust's budgeted initial hydration pages the
// store once and renders only the resulting window (#46739); re-reading the
// thread file and projecting every stored item first made resume pay for the
// whole transcript twice. Threads at or below the budget keep the full
// projection and report no window.
func interactiveSessionHistoryWindowFromRecord(record *session.Record) ([]codextui.Message, string, bool, bool) {
	if record == nil || len(record.Items) <= interactiveResumeInitialItemBudget {
		return nil, "", false, false
	}
	page, next := interactiveSessionHistoryPageItems(record.Items, interactiveResumeInitialItemBudget)
	if len(page) == 0 {
		return nil, "", false, false
	}
	messages := interactiveSessionMessagesFromItems(page, record.Metadata.CWD, reasoningProjectionChatWidget, false)
	return messages, next, next != "", true
}

// interactiveSessionHistoryPageItems mirrors Store.ListItems for an in-memory
// record: items carry their created ordinal, the newest page is cut first, and
// it is returned in transcript order with the cursor for the page before it.
func interactiveSessionHistoryPageItems(items []session.Item, pageSize int) ([]session.Item, string) {
	if pageSize <= 0 || len(items) == 0 {
		return nil, ""
	}
	ordered := append([]session.Item(nil), items...)
	for index := range ordered {
		if ordered[index].CreatedAtOrdinal == 0 {
			ordered[index].CreatedAtOrdinal = uint64(index + 1)
		}
	}
	sort.SliceStable(ordered, func(left, right int) bool {
		return ordered[left].CreatedAtOrdinal > ordered[right].CreatedAtOrdinal
	})
	limit := pageSize
	if limit > len(ordered) {
		limit = len(ordered)
	}
	next := ""
	if limit < len(ordered) {
		next = fmt.Sprintf("%s:%d", session.ItemSortCreatedAtOrdinal, ordered[limit-1].CreatedAtOrdinal)
	}
	page := make([]session.Item, 0, limit)
	for index := limit - 1; index >= 0; index-- {
		page = append(page, ordered[index])
	}
	return page, next
}

// interruptionNoticeMessage is the neutral row Rust's
// history_cell::new_interruption_notice renders at an interrupted turn's
// boundary: a dim marker line, never a retry suggestion.
func interruptionNoticeMessage(turnID string) codextui.Message {
	text := "\x1b[2m" + chatwidget.ConversationInterruptedNotice + "\x1b[0m"
	return codextui.Message{
		Role:               codextui.RoleHistory,
		Text:               text,
		RawText:            text,
		InterruptionNotice: true,
		TurnID:             strings.TrimSpace(turnID),
	}
}

// interactiveHistoryTurn is the page-facing span of one stored turn,
// rebuilt from the durable rollout snapshot and the per-item turn
// attribution ListItems also uses.
type interactiveHistoryTurn struct {
	id          string
	status      string
	firstItemID string
	lastItemID  string
	itemCount   int
}

const interactiveTurnStatusInterrupted = "interrupted"

// interactiveHistoryItemKey scopes an item identity to its owning turn. Item
// IDs are unique only within a turn, so a page that reuses an ID across turns
// must not confuse the two boundaries (Rust #61595).
type interactiveHistoryItemKey struct {
	turnID string
	itemID string
}

// interactiveHistory carries the stored turn spans and the turn attribution of
// each item so a page can tell where each turn ends. Item pages split turns, so
// the notice belongs to the page holding that interrupted turn's last item.
type interactiveHistory struct {
	turns       []interactiveHistoryTurn
	itemTurnIDs map[uint64]string
}

// interactiveHistoryFor reads the thread's turn snapshots and item attribution.
func interactiveHistoryFor(store *session.Store, threadID session.ThreadID) interactiveHistory {
	if store == nil || strings.TrimSpace(string(threadID)) == "" {
		return interactiveHistory{}
	}
	record, err := store.Read(threadID, true, true)
	if err != nil || record == nil || len(record.Metadata.RolloutTurns) == 0 {
		return interactiveHistory{}
	}
	turns := make([]interactiveHistoryTurn, len(record.Metadata.RolloutTurns))
	positions := make(map[string]int, len(turns))
	for index, snapshot := range record.Metadata.RolloutTurns {
		turns[index].id = strings.TrimSpace(snapshot.ID)
		if turns[index].id == "" {
			turns[index].id = fmt.Sprintf("turn-%d", index+1)
		}
		turns[index].status = strings.ToLower(strings.TrimSpace(snapshot.Status))
		if id := strings.TrimSpace(snapshot.ID); id != "" {
			positions[id] = index
		}
	}
	itemTurnIDs := make(map[uint64]string, len(record.Items))
	for index := range record.Items {
		turnID := strings.TrimSpace(session.ItemTurnID(&record.Items[index], index))
		position, ok := positions[turnID]
		if !ok {
			continue
		}
		ordinal := record.Items[index].CreatedAtOrdinal
		if ordinal == 0 {
			ordinal = uint64(index + 1)
		}
		itemTurnIDs[ordinal] = turnID
		itemID := strings.TrimSpace(record.Items[index].ID)
		if itemID == "" {
			continue
		}
		turn := &turns[position]
		if turn.itemCount == 0 {
			turn.firstItemID = itemID
		}
		turn.lastItemID = itemID
		turn.itemCount++
	}
	return interactiveHistory{turns: turns, itemTurnIDs: itemTurnIDs}
}

// interactiveHistoryPageGroup is one rendered slice of an older page: an
// item range plus the turn whose boundary ends it. turn is an index into
// the page's turn list, or -1 for a range no turn claims.
type interactiveHistoryPageGroup struct {
	start int
	end   int
	turn  int
}

// interactiveHistoryPageGroups splits a page at turn boundaries (Rust
// #60554 group_turn_items). A turn contributes a group only when its last
// item is on this page, so a turn split across pages gains its row exactly
// once. An itemless interrupted turn keeps the preceding boundary: its
// notice follows the previous turn, or precedes the first item of history.
func interactiveHistoryPageGroups(items []session.Item, itemTurnIDs map[uint64]string, turns []interactiveHistoryTurn) []interactiveHistoryPageGroup {
	groups := make([]interactiveHistoryPageGroup, 0, len(turns)+1)
	if len(items) == 0 {
		return groups
	}
	if len(turns) == 0 {
		return append(groups, interactiveHistoryPageGroup{start: 0, end: len(items), turn: -1})
	}
	offsets := make(map[interactiveHistoryItemKey]int, len(items))
	for index, item := range items {
		if id := strings.TrimSpace(item.ID); id != "" {
			turnID := strings.TrimSpace(itemTurnIDs[item.CreatedAtOrdinal])
			if turnID == "" {
				turnID = strings.TrimSpace(session.ItemTurnID(&item, index))
			}
			offsets[interactiveHistoryItemKey{turnID: turnID, itemID: id}] = index + 1
		}
	}
	end := -1
	for index := range turns {
		if turns[index].itemCount == 0 {
			continue
		}
		if offsets[interactiveHistoryItemKey{turnID: turns[index].id, itemID: turns[index].firstItemID}] == 1 {
			end = 0
		}
		break
	}
	start := 0
	for index := range turns {
		turn := turns[index]
		if turn.itemCount > 0 {
			if offset, ok := offsets[interactiveHistoryItemKey{turnID: turn.id, itemID: turn.lastItemID}]; ok {
				end = offset
			} else {
				end = -1
			}
		} else if turn.status != interactiveTurnStatusInterrupted {
			continue
		}
		// A boundary that would move backward through the page is not this
		// page's boundary; skip it instead of emitting a reversed range.
		if end < 0 || end < start {
			continue
		}
		groups = append(groups, interactiveHistoryPageGroup{start: start, end: end, turn: index})
		start = end
	}
	if start < len(items) {
		groups = append(groups, interactiveHistoryPageGroup{start: start, end: len(items), turn: -1})
	}
	return groups
}

// interactivePageMessagesWithTurnBoundaries renders one older page in
// transcript order and restores the interruption notice at the boundary of
// each interrupted turn the page completes.
func interactivePageMessagesWithTurnBoundaries(store *session.Store, threadID session.ThreadID, items []session.Item, cwd string) []codextui.Message {
	messages, _, _ := interactivePageMessagesSplit(store, threadID, items, cwd)
	return messages
}

// interactivePageMessagesSplit renders one older page and reports a turn the
// page only begins. Rust #61919 keeps that turn's generated image with its
// answer: the page hands the image rows to the reader, which inserts them before
// the turn's boundary row in the loaded window
// (history_pagination::split_image_insertion).
func interactivePageMessagesSplit(store *session.Store, threadID session.ThreadID, items []session.Item, cwd string) (messages []codextui.Message, splitTurnID string, splitImages []codextui.Message) {
	if len(items) == 0 {
		return nil, "", nil
	}
	history := interactiveHistoryFor(store, threadID)
	turns := history.turns
	if len(turns) == 0 {
		return interactiveSessionMessagesFromItems(items, cwd, reasoningProjectionChatWidget, false), "", nil
	}
	groups := interactiveHistoryPageGroups(items, history.itemTurnIDs, turns)
	// Rust's split turn: the page's last item belongs to a completed or
	// interrupted turn whose stored last item lives on a newer page, so this
	// page only begins that turn. Such a turn gets no group of its own here; its
	// rows fall into the unclaimed tail.
	splitTurn := -1
	pageLastItem := strings.TrimSpace(items[len(items)-1].ID)
	pageLastTurnID := strings.TrimSpace(history.itemTurnIDs[items[len(items)-1].CreatedAtOrdinal])
	if pageLastTurnID == "" {
		pageLastTurnID = strings.TrimSpace(session.ItemTurnID(&items[len(items)-1], len(items)-1))
	}
	for index := range turns {
		if turns[index].id != pageLastTurnID || turns[index].lastItemID == "" || turns[index].lastItemID == pageLastItem {
			continue
		}
		if turns[index].status == "completed" || turns[index].status == interactiveTurnStatusInterrupted {
			splitTurn = index
			splitTurnID = turns[index].id
		}
		break
	}
	messages = make([]codextui.Message, 0, len(items)+2)
	for _, group := range groups {
		groupMessages := interactiveSessionMessagesFromItems(items[group.start:group.end], cwd, reasoningProjectionChatWidget, false)
		if splitTurn >= 0 && group.turn < 0 {
			kept := make([]codextui.Message, 0, len(groupMessages))
			for _, message := range groupMessages {
				if message.ImageGenerated && strings.TrimSpace(message.ImagePath) != "" {
					splitImages = append(splitImages, message)
					continue
				}
				kept = append(kept, message)
			}
			groupMessages = kept
		}
		messages = append(messages, groupMessages...)
		if group.turn >= 0 && turns[group.turn].status == interactiveTurnStatusInterrupted && group.turn != splitTurn {
			// The notice belongs to the page holding the interrupted turn's last
			// item, so a split turn publishes it with the newer page.
			messages = append(messages, interruptionNoticeMessage(turns[group.turn].id))
		}
	}
	return messages, splitTurnID, splitImages
}

// interactiveOlderHistoryLoader serves the TUI's older-history requests from
// the embedded session store (Rust app/history_pagination.rs).
func interactiveOlderHistoryLoader(store *session.Store, cwd string) codextea.OlderHistoryLoadFunc {
	return func(threadID string, cursor string) (codextea.OlderHistoryPage, error) {
		page, err := interactiveSessionHistoryPageSplit(store, session.ThreadID(strings.TrimSpace(threadID)), cursor, cwd)
		if err != nil {
			return codextea.OlderHistoryPage{}, err
		}
		return codextea.OlderHistoryPage{
			Messages:    page.Messages,
			Cursor:      page.Next,
			HasOlder:    page.HasOlder,
			SplitTurnID: page.SplitTurnID,
			SplitImages: page.SplitImages,
		}, nil
	}
}

func interactiveSessionItemIsReviewUserMessage(item session.Item) bool {
	kind := firstNonEmptyLocal(interactiveSessionItemDataString(item, "kind"), remoteTUIAnyString(item.Metadata["kind"]))
	return strings.TrimSpace(kind) == "review_rollout_user"
}

func interactiveSessionItemIsHiddenContextInstruction(item session.Item) bool {
	kind := firstNonEmptyLocal(
		interactiveSessionItemDataString(item, "kind"),
		remoteTUIAnyString(item.Metadata["kind"]),
	)
	if kind == "skill_instructions" || kind == "image_generation_instructions" {
		return true
	}
	id := strings.TrimSpace(item.ID)
	if strings.HasPrefix(id, "skill-instructions-") || strings.HasPrefix(id, "image-generation-instructions-") {
		return true
	}
	return false
}

func interactiveSessionMessageFromItem(item session.Item, projection reasoningProjection, showRawReasoning bool) (codextui.Message, bool) {
	itemType := normalizeInteractiveSessionItemType(item.Type)
	role := normalizeInteractiveSessionItemRole(item.Role)
	switch {
	case itemType == "functioncalloutput":
		if cell, ok := chatwidget.ReplayDelegatedToolOutputCell(sessionItemAsThreadItem(item)); ok {
			return remoteTUIHistoryCellMessage(cell, interactiveResumeTranscriptWidth), true
		}
		return codextui.Message{}, false
	case itemType == "usermessage" || role == "user":
		text := interactiveSessionItemUserText(item)
		localImages, remoteImages := interactiveSessionPromptImages(item.Content)
		message := tuiUserMessageFromPrompt(text, localImages, remoteImages)
		message.ClientID = interactiveSessionItemClientID(item)
		return message, hasVisibleTUIUserMessageText(text)
	case itemType == "imagegeneration" || itemType == "imagegenerationcall":
		text := interactiveSessionItemImageGenerationText(item)
		if text == "" {
			return codextui.Message{}, false
		}
		// Rust #60555 summarizes image generation by its call label; the
		// revised prompt and saved path stay in the expanded transcript.
		message := codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: text, ToolActivity: true}
		// A completed, saved image is turn output: the owned transcript previews
		// it after the answer, and a page split must carry it to that boundary
		// instead of leaving it above the turn (Rust #61919).
		if strings.EqualFold(strings.TrimSpace(item.Status), "completed") {
			if saved := interactiveSessionItemDataString(item, "savedPath", "saved_path"); saved != "" {
				message.ImagePath = saved
				message.ImageGenerated = true
			}
		}
		return message, true
	case itemType == "agentmessage" || itemType == "assistantmessage" || role == "assistant":
		text := strings.TrimSpace(item.Text)
		return codextui.Message{
			Role:           codextui.RoleAssistant,
			Text:           text,
			RawText:        text,
			AsyncQuestions: tuiMessageAsyncQuestions(item.Metadata["questions"]),
		}, text != ""
	case itemType == "plan":
		text := strings.TrimSpace(item.Text)
		if text == "" {
			return codextui.Message{}, false
		}
		return codextui.Message{Role: codextui.RoleAssistant, Text: text, RawText: text}, true
	case itemType == "reasoning":
		text, raw := reasoningProjectionText(sessionItemAsThreadItem(item), projection, showRawReasoning)
		if text == "" && raw == "" {
			return codextui.Message{}, false
		}
		// The reasoning block is retained in the expanded transcript only, and
		// its item id lets the live completion replace it (Rust ReasoningReplay).
		return codextui.Message{
			Role:             codextui.RoleHistory,
			Text:             text,
			RawText:          text,
			ReasoningRawText: raw,
			TranscriptOnly:   true,
			ItemID:           strings.TrimSpace(item.ID),
		}, true
	case itemType == "commandexecution" || itemType == "mcptoolcall" || itemType == "dynamictoolcall" || itemType == "collabagenttoolcall" || itemType == "subagentactivity" || strings.Contains(itemType, "tool"):
		text := interactiveSessionItemToolText(item)
		if text == "" {
			return codextui.Message{}, false
		}
		// ToolActivity keeps restored tool cells summarizable even when the
		// persisted item carried no activity id (Rust #60555).
		return codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: text, ToolActivity: true}, true
	case role == "system":
		text := strings.TrimSpace(item.Text)
		return codextui.Message{Role: codextui.RoleSystem, Text: text, RawText: text}, text != ""
	default:
		text := strings.TrimSpace(firstNonEmptyLocal(item.Text, interactiveSessionItemDataString(item, "text", "output", "input")))
		if text == "" {
			return codextui.Message{}, false
		}
		return codextui.Message{Role: codextui.RoleHistory, Text: text, RawText: text}, true
	}
}

func normalizeInteractiveSessionItemType(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "_", "")
	value = strings.ReplaceAll(value, "-", "")
	return strings.ToLower(value)
}

func normalizeInteractiveSessionItemRole(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func interactiveRepairImageGenerationItems(record *session.Record, codexHome string) bool {
	if record == nil {
		return false
	}
	codexHome = strings.TrimSpace(codexHome)
	changed := false
	threadID := string(record.ID)
	for i := range record.Items {
		item := &record.Items[i]
		itemType := normalizeInteractiveSessionItemType(item.Type)
		if itemType != "imagegeneration" && itemType != "imagegenerationcall" {
			continue
		}
		if item.Data == nil {
			item.Data = map[string]any{}
		}
		result := firstNonEmptyLocal(
			interactiveSessionItemDataString(*item, "result"),
			strings.TrimSpace(item.Text),
		)
		status := modelpkg.NormalizeImageGenerationStatus(firstNonEmptyLocal(strings.TrimSpace(item.Status), interactiveSessionItemDataString(*item, "status")), result)
		revisedPrompt := firstNonEmptyLocal(
			interactiveSessionItemDataString(*item, "revisedPrompt", "revised_prompt"),
			remoteTUIAnyString(item.Metadata["revisedPrompt"]),
			remoteTUIAnyString(item.Metadata["revised_prompt"]),
		)
		itemID := strings.TrimSpace(item.ID)
		if itemID == "" {
			itemID = "image-generation-" + strings.TrimSpace(threadID)
			item.ID = itemID
			changed = true
		}
		if saved := interactiveSessionItemDataString(*item, "savedPath", "saved_path"); saved == "" && codexHome != "" && result != "" {
			if path, err := eventmap.SaveImageGenerationResult(codexHome, threadID, itemID, result); err == nil {
				item.Data["savedPath"] = path
				item.Data["saved_path"] = path
				changed = true
			}
		}
		if item.Type != "imageGeneration" {
			item.Type = "imageGeneration"
			changed = true
		}
		if item.Role != "" {
			item.Role = ""
			changed = true
		}
		if item.Status != status {
			item.Status = status
			changed = true
		}
		if result != "" {
			item.Data["result"] = result
		}
		if revisedPrompt != "" {
			item.Data["revisedPrompt"] = revisedPrompt
			item.Data["revised_prompt"] = revisedPrompt
			if item.Text != revisedPrompt {
				item.Text = revisedPrompt
				changed = true
			}
			if len(item.Content) != 0 {
				item.Content = nil
				changed = true
			}
		} else if result != "" && item.Text == result {
			item.Text = ""
			changed = true
			if len(item.Content) != 0 {
				item.Content = nil
				changed = true
			}
		}
	}
	return changed
}

// interactiveSessionItemClientID returns the submission identity recorded with
// a local user message (Rust #59817 ThreadItem::client_id). It lets a resumed
// session acknowledge exactly the input that reached history.
func interactiveSessionItemClientID(item session.Item) string {
	return strings.TrimSpace(firstNonEmptyLocal(
		remoteTUIAnyString(item.Metadata["clientId"]),
		remoteTUIAnyString(item.Metadata["client_user_message"]),
		remoteTUIAnyString(item.Data["clientId"]),
	))
}

func interactiveSessionItemUserText(item session.Item) string {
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

// interactiveSessionPromptImages splits a persisted user message's content into
// the local file paths and remote URLs a backtracked prompt restores (Rust
// user_message_display_from_inputs: LocalImage vs Image).
func interactiveSessionPromptImages(contents []session.ContentPart) (localImages []string, remoteImages []string) {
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

func interactiveSessionItemReasoningText(item session.Item) string {
	parts := []string{}
	for _, key := range []string{"summary", "reasoningContent", "content"} {
		parts = append(parts, remoteTUIAnyStrings(item.Data[key])...)
	}
	if strings.TrimSpace(item.Text) != "" {
		parts = append(parts, strings.TrimSpace(item.Text))
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// sessionItemAsThreadItem adapts a local session item to the app-server thread
// item the shared reasoning projection reads (its id, type, text, and data).
func sessionItemAsThreadItem(item session.Item) appserver.ThreadItem {
	data := map[string]any(item.Data)
	output, _ := sessionItemOutputJSON(item, data)
	return appserver.ThreadItem{
		ID:        strings.TrimSpace(item.ID),
		Type:      item.Type,
		Name:      strings.TrimSpace(item.Name),
		Namespace: strings.TrimSpace(item.Namespace),
		Text:      strings.TrimSpace(item.Text),
		Data:      data,
		Output:    output,
	}
}

// sessionItemOutputJSON extracts the standalone FunctionCallOutput body without
// treating the whole recorded ResponseItem as the output body.
func sessionItemOutputJSON(item session.Item, data map[string]any) ([]byte, bool) {
	if data != nil {
		if value, present := data["output"]; present && value != nil {
			encoded, err := json.Marshal(value)
			return encoded, err == nil
		}
	}
	if len(item.Raw) > 0 {
		var raw map[string]any
		if json.Unmarshal(item.Raw, &raw) == nil {
			if value, present := raw["output"]; present && value != nil {
				encoded, err := json.Marshal(value)
				return encoded, err == nil
			}
		}
	}
	return nil, false
}

func interactiveSessionItemToolText(item session.Item) string {
	title := firstNonEmptyLocal(
		interactiveSessionItemDataString(item, "command", "cmd", "tool", "name"),
		strings.TrimSpace(item.Name),
		strings.TrimSpace(item.Type),
		"tool",
	)
	lines := []string{title}
	if status := firstNonEmptyLocal(strings.TrimSpace(item.Status), interactiveSessionItemDataString(item, "status")); status != "" {
		lines = append(lines, "status: "+status)
	}
	// Rust #46710 keeps the call arguments and the full output for the detailed
	// and raw transcript views instead of collapsing a resumed tool call to one
	// field. Both are retained here; the compact row is derived later.
	arguments := interactiveSessionItemDataString(item, "arguments", "input")
	output := interactiveSessionItemDataString(item, "output", "aggregatedOutput", "formattedOutput", "result")
	if arguments != "" {
		lines = append(lines, arguments)
	}
	if output != "" && output != arguments {
		lines = append(lines, output)
	}
	if text := strings.TrimSpace(item.Text); text != "" && text != arguments && text != output {
		lines = append(lines, text)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func interactiveSessionItemImageGenerationText(item session.Item) string {
	result := interactiveSessionItemDataString(item, "result")
	text := strings.TrimSpace(item.Text)
	if result != "" && text == result {
		text = ""
	}
	detail := firstNonEmptyLocal(
		interactiveSessionItemDataString(item, "revisedPrompt", "revised_prompt"),
		text,
		strings.TrimSpace(item.ID),
	)
	if detail == "" {
		return ""
	}
	lines := []string{"Generated Image", detail}
	if saved := interactiveSessionItemDataString(item, "savedPath", "saved_path"); saved != "" {
		lines = append(lines, "Saved to: "+saved)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func interactiveSessionItemDataString(item session.Item, keys ...string) string {
	for _, key := range keys {
		if value := remoteTUIAnyString(item.Data[key]); value != "" {
			return value
		}
	}
	return ""
}

func interactiveSessionPickerCWD(root *cli.RootOptions) string {
	if root != nil {
		if cwd := strings.TrimSpace(root.Shared.CWD); cwd != "" {
			return cwd
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(cwd)
}

func interactiveIDEContextReader(cwd string) (*idecontext.IdeContext, error) {
	return idecontext.FetchIDEContext(cwd, auth.DefaultCodexHome())
}

func interactiveApproveAutoReviewDenialHandler() codextea.AutoReviewDenialApproveFunc {
	return func(threadID string, entry chatwidget.AutoReviewDenialEntry) error {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return errors.New("auto-review approval requires a thread id")
		}
		if len(entry.Event) == 0 {
			return errors.New("auto-review denial event is unavailable")
		}
		threadRouter := appserver.NewRouter(newSessionStore())
		router := appserver.NewRuntimeRouter(appserver.RuntimeServices{ThreadRouter: threadRouter, SteerMailbox: turn.NewSteerMailbox()})
		defer router.Close()
		params, err := json.Marshal(appserver.ThreadApproveGuardianDeniedActionParams{ThreadID: threadID, Event: entry.Event})
		if err != nil {
			return err
		}
		response := router.Handle(&appserver.Request{JSONRPC: "2.0", ID: appserver.IntID(1), Method: appserver.MethodThreadApproveGuardianDeniedAction, Params: params})
		if response.Error != nil {
			return errors.New(response.Error.Message)
		}
		return nil
	}
}

func interactiveTurnCommand(ctx context.Context, root *cli.RootOptions, runner interactiveTurnRunner, state *codextui.State, prompt string, approvalBroker *interactiveApprovalBroker, elicitationBroker *interactiveElicitationBroker, userInputBroker *interactiveUserInputBroker) bubbletea.Cmd {
	return interactiveTurnCommandWithRequest(ctx, root, runner, state, codextea.SubmitRequest{Prompt: prompt}, approvalBroker, elicitationBroker, userInputBroker)
}

// interactiveLocalUserShellCommand runs a `!` command for the embedded TUI.
// Rust's embedded TUI sends thread/shellCommand to its in-process app server;
// Go drives turns through codexexec and has no app-server session, so the same
// standalone user-shell task runs here and is announced as a turn with item
// events. The full-access command is the explicit `/shell` escape hatch, like
// appserver.threadShellCommandLaunch.
func interactiveLocalUserShellCommand(ctx context.Context, root *cli.RootOptions, state *codextui.State, store *session.Store) codextea.UserShellCommandFunc {
	return func(threadID string, command string) bubbletea.Cmd {
		threadID = strings.TrimSpace(threadID)
		command = strings.TrimSpace(command)
		return func() bubbletea.Msg {
			messages := make(chan bubbletea.Msg, 64)
			go func() {
				defer close(messages)
				turnID := "user-shell-" + uuid.NewString()
				send := func(message bubbletea.Msg) {
					select {
					case messages <- message:
					case <-ctx.Done():
					}
				}
				cwd := ""
				if state != nil {
					cwd = strings.TrimSpace(state.CWD)
				}
				if cwd == "" && root != nil {
					cwd = strings.TrimSpace(root.Shared.CWD)
				}
				// Rust #44611 announces the standalone shell turn before its item
				// so the TUI clears user_turn_pending_start and shows the timer.
				send(codextea.ThreadScopedEventMsg{ThreadID: threadID, Event: protocol.TurnStartedWithID(turnID)})
				result := appserver.RunLocalUserShellCommand(ctx, threadID, command, cwd, time.Hour, func(start appserver.LocalUserShellCommandStart) {
					item := protocol.ThreadItem{
						ID:      start.ItemID,
						Type:    "command_execution",
						Command: start.Command,
						Status:  string(appserver.CommandExecutionInProgress),
						Metadata: map[string]any{
							"source":      string(appserver.CommandExecutionSourceUserShell),
							"cwd":         start.CWD,
							"processId":   start.ProcessID,
							"startedAtMs": start.StartedAtMS,
						},
					}
					send(codextea.ThreadScopedEventMsg{ThreadID: threadID, Event: protocol.ItemStartedAt(item, start.StartedAtMS)})
				})
				exitCode := int(result.ExitCode)
				item := protocol.ThreadItem{
					ID:               result.ItemID,
					Type:             "command_execution",
					Command:          result.Command,
					AggregatedOutput: &result.Output,
					ExitCode:         &exitCode,
					Status:           string(result.Status),
					Metadata: map[string]any{
						"source":        string(appserver.CommandExecutionSourceUserShell),
						"cwd":           result.CWD,
						"processId":     result.ProcessID,
						"startedAtMs":   result.StartedAtMS,
						"durationMs":    result.DurationMS,
						"completedAtMs": result.CompletedAtMS,
					},
				}
				send(codextea.ThreadScopedEventMsg{ThreadID: threadID, Event: protocol.ItemCompleted(item)})
				record := usershell.NewCommandRecord(command, usershell.ExecOutput{
					ExitCode: exitCode,
					Duration: time.Duration(result.DurationMS) * time.Millisecond,
					Stdout:   result.Output,
				}, 20_000)
				persistInteractiveUserShellRecord(store, threadID, turnID, record)
				// The command item carries the exit status; the standalone shell
				// turn itself completes, matching appserver.runThreadShellCommand.
				send(codextea.ThreadScopedEventMsg{ThreadID: threadID, Event: protocol.TurnCompletedWithStatus(protocol.Usage{}, turnID, false)})
			}()
			return codextea.StreamStartedMsg{Messages: messages}
		}
	}
}

// persistInteractiveUserShellRecord keeps the executed command and its output
// in the thread rollout so the next turn, replay, or resume sees the same
// <user_shell_command> record Rust appends.
func persistInteractiveUserShellRecord(store *session.Store, threadID string, turnID string, record *usershell.CommandRecord) {
	if store == nil || record == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	_, _ = store.AppendItem(session.ThreadID(strings.TrimSpace(threadID)), session.Item{
		ID:        "user-shell-record-" + safeIdentifierLocal(turnID),
		Type:      "message",
		Role:      "user",
		Text:      record.Render(),
		CreatedAt: time.Now().UTC(),
		Metadata: map[string]any{
			"kind":    "user_shell_command",
			"turnId":  turnID,
			"command": record.Command,
		},
	})
}

func safeIdentifierLocal(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "0"
	}
	var builder strings.Builder
	for _, char := range value {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '-', char == '_':
			builder.WriteRune(char)
		default:
			builder.WriteByte('_')
		}
	}
	return builder.String()
}

// interactiveLocalGoalContinuationCommand returns the /goal continuation hook:
// after a goal becomes active while the thread is idle, the TUI starts a turn
// whose model input is the goal continuation prompt (internal, not rendered as
// a user message), mirroring Rust's app-server goal runtime effects.
func interactiveLocalGoalContinuationCommand(ctx context.Context, root *cli.RootOptions, runner interactiveTurnRunner, state *codextui.State, approvalBroker *interactiveApprovalBroker, elicitationBroker *interactiveElicitationBroker, userInputBroker *interactiveUserInputBroker, interrupts *interactiveInterruptController) codextea.GoalContinuationFunc {
	return func(goal appserver.Goal, cyberAccessProgram string) bubbletea.Cmd {
		item := interactiveGoalContinuationInputItem(goal)
		if item == nil {
			return nil
		}
		items := []any{item}
		if objectiveItem := interactiveGoalObjectiveInputItem(goal.Objective); objectiveItem != nil {
			items = append(items, objectiveItem)
		}
		request := codextea.SubmitRequest{InternalInputItems: items}
		request.TurnTrigger = "goal"
		request.CyberAccessProgram = cyberAccessProgram
		return interactiveTurnCommandWithRequest(ctx, root, runner, state, request, approvalBroker, elicitationBroker, userInputBroker, interrupts)
	}
}

// interactiveGoalObjectiveInputItem carries the objective as user-provided
// context beside the continuation prompt (Rust #60342). Keeping the two apart
// prevents a model-written goal from reading like a developer instruction.
func interactiveGoalObjectiveInputItem(objective string) any {
	rendered := contextfrag.Render(contextfrag.NewAdditionalContextFragment(contextfrag.RoleUser, "goal_objective", objective))
	if rendered == nil || strings.TrimSpace(rendered.Content) == "" {
		return nil
	}
	return map[string]any{
		"type": "message",
		"role": contextfrag.RoleUser,
		"content": []map[string]any{{
			"type": "input_text",
			"text": rendered.Content,
		}},
	}
}

func interactiveGoalContinuationInputItem(goal appserver.Goal) any {
	promptText := promptctx.Continuation(&promptctx.Goal{
		Objective:       strings.TrimSpace(goal.Objective),
		TokenBudget:     goal.TokenBudget,
		TokensUsed:      goal.TokensUsed,
		TimeUsedSeconds: goal.TimeUsedSeconds,
	})
	if strings.TrimSpace(promptText) == "" {
		return nil
	}
	rendered := contextfrag.Render(contextfrag.NewAdditionalContextFragment(contextfrag.RoleDeveloper, "goal", promptText))
	if rendered == nil || strings.TrimSpace(rendered.Content) == "" {
		return nil
	}
	role := strings.TrimSpace(rendered.Role)
	if role == "" {
		role = contextfrag.RoleUser
	}
	return map[string]any{
		"type": "message",
		"role": role,
		"content": []map[string]any{{
			"type": "input_text",
			"text": rendered.Content,
		}},
	}
}

func interactiveLocalSafetyBufferingRetryCommand(ctx context.Context, root *cli.RootOptions, runner interactiveTurnRunner, state *codextui.State, store *session.Store, threadID string, turnID string, model string, prompt string, daybreakPaused bool, approvalBroker *interactiveApprovalBroker, elicitationBroker *interactiveElicitationBroker, userInputBroker *interactiveUserInputBroker, interrupts ...*interactiveInterruptController) bubbletea.Cmd {
	return func() bubbletea.Msg {
		interrupted := false
		if len(interrupts) > 0 && interrupts[0] != nil {
			interrupted = interrupts[0].interrupt()
		}
		if !interrupted {
			return codextea.TurnInterruptedMsg{Err: errors.New("no active local turn to interrupt for safety retry")}
		}
		if err := waitLocalTurnStopped(store, strings.TrimSpace(threadID)); err != nil {
			return codextea.TurnCompletedMsg{Err: err}
		}
		forkParams := appserver.ThreadForkParams{ThreadID: strings.TrimSpace(threadID), BeforeTurnID: strings.TrimSpace(turnID)}
		fasterModel := strings.TrimSpace(model)
		if fasterModel != "" {
			forkParams.Model = &fasterModel
		}
		if effectiveSearchMCPPreference(root) {
			forkParams = applySearchMCPPreference(forkParams).(appserver.ThreadForkParams)
		}
		result, closeRuntime, err := localSessionRouterRequest(store, appserver.MethodThreadFork, forkParams)
		if closeRuntime != nil {
			defer closeRuntime()
		}
		if err != nil {
			return codextea.TurnCompletedMsg{Err: fmt.Errorf("failed to fork local safety retry: %w", err)}
		}
		forkResponse, ok := result.(*appserver.ThreadForkResponse)
		if !ok || forkResponse.Thread == nil || strings.TrimSpace(forkResponse.Thread.ID) == "" {
			return codextea.TurnCompletedMsg{Err: errors.New("local safety retry fork did not return a thread")}
		}
		if state != nil {
			state.SetThreadID(strings.TrimSpace(forkResponse.Thread.ID))
			if fasterModel != "" {
				state.Model = fasterModel
			}
		}
		retryRequest := codextea.SubmitRequest{Prompt: strings.TrimSpace(prompt), Model: fasterModel, DaybreakPaused: daybreakPaused}
		if daybreakPaused {
			retryRequest.CyberAccessProgram = "standard"
		}
		return interactiveTurnCommandWithRequest(ctx, root, runner, state, retryRequest, approvalBroker, elicitationBroker, userInputBroker, interrupts...)()
	}
}

func waitLocalTurnStopped(store *session.Store, threadID string) error {
	if store == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		result, closeRuntime, err := localSessionRouterRequest(store, appserver.MethodThreadRead, appserver.ThreadReadParams{ThreadID: threadID, IncludeTurns: true})
		if closeRuntime != nil {
			closeRuntime()
		}
		if err != nil {
			return err
		}
		response, ok := result.(*appserver.ThreadReadResponse)
		running := false
		if ok && response != nil && response.Thread != nil {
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
			return errors.New("timed out waiting for local safety-buffered turn to stop")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func interactiveTurnCommandWithRequest(ctx context.Context, root *cli.RootOptions, runner interactiveTurnRunner, state *codextui.State, request codextea.SubmitRequest, approvalBroker *interactiveApprovalBroker, elicitationBroker *interactiveElicitationBroker, userInputBroker *interactiveUserInputBroker, interrupts ...*interactiveInterruptController) bubbletea.Cmd {
	turnState := cloneInteractiveTurnState(state)
	threadID := ""
	if turnState != nil {
		threadID = strings.TrimSpace(turnState.ThreadID)
	}
	return func() bubbletea.Msg {
		messages := make(chan bubbletea.Msg, 256)
		turnCtx := ctx
		var done func()
		if len(interrupts) > 0 && interrupts[0] != nil {
			turnCtx, done = interrupts[0].begin(ctx)
		}
		go func() {
			if done != nil {
				defer done()
			}
			var controller *interactiveInterruptController
			if len(interrupts) > 0 {
				controller = interrupts[0]
			}
			runInteractiveTurn(turnCtx, root, runner, turnState, request, threadID, messages, approvalBroker, elicitationBroker, userInputBroker, controller)
		}()
		return codextea.StreamStartedMsg{Messages: messages}
	}
}

func runInteractiveTurn(ctx context.Context, root *cli.RootOptions, runner interactiveTurnRunner, state *codextui.State, request codextea.SubmitRequest, requestedThreadID string, messages chan<- bubbletea.Msg, approvalBroker *interactiveApprovalBroker, elicitationBroker *interactiveElicitationBroker, userInputBroker *interactiveUserInputBroker, interrupts ...*interactiveInterruptController) {
	defer close(messages)
	send := func(message bubbletea.Msg) {
		select {
		case messages <- message:
		case <-ctx.Done():
		}
	}
	sendAfterCancel := func(message bubbletea.Msg) {
		select {
		case messages <- message:
		default:
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if root == nil {
		root = &cli.RootOptions{}
	}
	if runner == nil {
		send(codextea.TurnCompletedMsg{ThreadID: requestedThreadID, Err: errors.New("interactive runner is nil")})
		return
	}
	if request.CollaborationMode == nil {
		request.CollaborationMode = interactiveCollaborationModeFromState(state)
	}
	if concrete, ok := runner.(*codexexec.Runner); ok && approvalBroker != nil {
		previousApproval := concrete.ShellApproval
		concrete.ShellApproval = approvalBroker.shellApprovalFuncForThread(requestedThreadID, send)
		defer func() {
			concrete.ShellApproval = previousApproval
		}()
	}
	if concrete, ok := runner.(*codexexec.Runner); ok && elicitationBroker != nil {
		previousElicitation := concrete.MCPElicitation
		concrete.MCPElicitation = elicitationBroker.mcpElicitationFunc(send)
		defer func() {
			concrete.MCPElicitation = previousElicitation
		}()
	}
	if concrete, ok := runner.(*codexexec.Runner); ok && userInputBroker != nil {
		previousUserInput := concrete.UserInput
		concrete.UserInput = userInputBroker.userInputResponder(send)
		defer func() {
			concrete.UserInput = previousUserInput
		}()
	}
	inputs := interactiveSubmitInputs(request)
	prompt := strings.TrimSpace(request.Prompt)
	turnRoot := *root
	turnRoot.Shared = interactiveSharedOptionsFromState(turnRoot.Shared, state)
	// Rust #50148: the hosted worktree MCP server reaches the embedded runner
	// through the per-turn configuration overrides.
	turnRoot.ConfigOverrides = append(append([]string(nil), turnRoot.ConfigOverrides...), embeddedWorktreeMCPConfigOverrides()...)
	if state != nil {
		if tier := strings.TrimSpace(state.ServiceTier); tier != "" {
			turnRoot.ConfigOverrides = append(append([]string(nil), turnRoot.ConfigOverrides...), "service_tier="+tier)
		}
	}
	// Rust #50811: new embedded threads follow the server's and the model's
	// reasoning-summary defaults; only explicit launch choices (profile or
	// `-c` overrides) are forwarded. exec re-resolves config per turn, so the
	// launch overrides are applied to every interactive turn.
	turnRoot.ConfigOverrides = append(append([]string(nil), turnRoot.ConfigOverrides...), interactiveLaunchReasoningOverrides(root)...)
	// Rust #49799: the same launch-origin gate decides the embedded thread's
	// search override, so an implicit client setting cannot replace the embedded
	// runner's default (`--search` and a launch-origin legacy flag are forwarded).
	turnRoot.ConfigOverrides = append(append([]string(nil), turnRoot.ConfigOverrides...), interactiveLaunchWebSearchOverrides(root)...)
	additionalInstructions := ""
	hostSkillsSnapshotBody := ""
	pluginInstructionsBody := ""
	pluginInstructionsCatalog := false
	var additionalInputItems []any
	if _, ok := runner.(*codexexec.Runner); ok {
		var skillErr error
		var pluginsAvailable bool
		modelID := strings.TrimSpace(request.Model)
		if modelID == "" && state != nil {
			modelID = strings.TrimSpace(state.Model)
		}
		modelInfo := modelpkg.NewBundledModelsManager().GetModelInfo(modelID, nil)
		_, hostSkillsSnapshotBody, additionalInputItems, pluginsAvailable, skillErr = interactiveLocalSkillContextForRequestForModel(root, request, inputs, turnRoot.Shared.CWD, modelInfo.IncludeSkillsUsageInstructions)
		if skillErr != nil {
			send(codextea.TurnCompletedMsg{Err: skillErr})
			return
		}
		pluginsAvailable = pluginsAvailable || interactivePluginsAvailable(root, turnRoot.Shared.CWD)
		if pluginsAvailable && modelInfo.IncludePluginUsageInstructions {
			intro, usage, catalog := appserver.PluginGuidanceForModel(&modelInfo)
			fragment := contextfrag.NewAvailablePluginsInstructionsWithGuidance(
				[]contextfrag.PluginSummary{{ConfigName: "available"}}, intro, usage,
			)
			if fragment != nil {
				pluginInstructionsBody = fragment.Body()
				pluginInstructionsCatalog = catalog
			}
		}
	}
	additionalInputItems = append(additionalInputItems, request.InternalInputItems...)
	additionalInstructions = strings.TrimSpace(request.AdditionalInstructions)
	if request.IDEContext != nil {
		if prompt != "" {
			inputs = append([]turn.TurnUserInput{{
				Type:         "text",
				Text:         prompt,
				TextElements: turnTextElementsFromComposer(request.TextElements),
			}}, inputs...)
			prompt = ""
		}
		idecontext.ApplyIDEContextToUserInput(request.IDEContext, &inputs)
	} else if len(inputs) > 0 && prompt != "" {
		inputs = append(inputs, turn.TurnUserInput{
			Type:         "text",
			Text:         prompt,
			TextElements: turnTextElementsFromComposer(request.TextElements),
		})
		prompt = ""
	}
	inputs = applySubmitTaskReferences(inputs, request.MentionBindings, requestedThreadID)
	execOpts := cli.ExecOptions{
		Prompt:                strings.TrimSpace(prompt),
		Shared:                turnRoot.Shared,
		Color:                 "auto",
		JSON:                  true,
		StreamAssistantDeltas: true,
		CyberAccessProgram:    strings.TrimSpace(request.CyberAccessProgram),
	}
	if state != nil && strings.TrimSpace(state.ThreadID) != "" {
		execOpts.Subcommand = "resume"
		execOpts.Resume = cli.ExecResumeOptions{
			SessionID: state.ThreadID,
			Prompt:    strings.TrimSpace(prompt),
		}
		execOpts.Prompt = ""
	}
	streamWriter := newInteractiveStreamEventWriter(send, interactivePlanMode(request.CollaborationMode))
	streamWriter.threadID = strings.TrimSpace(requestedThreadID)
	streamWriter.sidebarCWD = func() string {
		if state != nil {
			return strings.TrimSpace(state.CWD)
		}
		return strings.TrimSpace(turnRoot.Shared.CWD)
	}
	streamOutput := io.Writer(streamWriter)
	var internalEventHandler func(protocol.ThreadEvent)
	if _, ok := runner.(*codexexec.Runner); ok {
		streamOutput = io.Discard
		internalEventHandler = streamWriter.HandleEvent
	}
	historyInitialization := strings.TrimSpace(request.HistoryInitialization)
	if historyInitialization == "" {
		historyInitialization = string(session.HistoryInitializationNew)
	}
	execRequest := &codexexec.Request{
		Root:                       turnRoot,
		Exec:                       execOpts,
		Input:                      inputs,
		CollaborationMode:          interactiveCollaborationModePayload(request.CollaborationMode),
		AdditionalInstructions:     additionalInstructions,
		HostSkillsInstructions:     hostSkillsSnapshotBody,
		PluginInstructions:         pluginInstructionsBody,
		PluginInstructionsCatalog:  pluginInstructionsCatalog,
		AdditionalInputItems:       additionalInputItems,
		InternalEventHandler:       internalEventHandler,
		TurnTrigger:                interactiveTurnTrigger(request),
		HistoryInitialization:      historyInitialization,
		ResponsesAPIClientMetadata: cloneStringMapApp(request.ResponsesAPIClientMetadata),
		// Rust's embedded TUI registers its app-server connection as
		// "codex-tui", which becomes the process originator, so TUI model
		// traffic is attributed to the TUI and not to the standalone CLI
		// (tui/src/lib.rs client_name + app-server initialize_processor.rs
		// `set_default_originator`). Go's TUI runs its turns through the exec
		// runner, so the identity is stamped per turn.
		Originator: tuiClientName,
		UserAgent:  interactiveTUIUserAgent(),
	}
	if len(interrupts) > 0 && interrupts[0] != nil {
		controller := interrupts[0]
		execRequest.SteerMailbox = controller.steerMailbox
		execRequest.OnTurnStarted = controller.setActive
		execRequest.OnSteerCommitted = func(count int) {
			if count > 0 {
				send(codextea.SteerCommittedMsg{Count: count})
			}
		}
		controller.setSteerReceiptSink(func(userItem protocol.ThreadItem) {
			streamWriter.HandleEvent(protocol.ItemStarted(userItem))
			streamWriter.HandleEvent(protocol.ItemCompleted(userItem))
		})
		defer controller.clearSteerReceiptSink()
	}
	execRequest.ClientUserMessageID = strings.TrimSpace(request.ClientID)
	execRequest.OnUserItemAdmitted = func(threadID, turnID, itemID, responseItemID, clientID, text string) {
		userItem := protocol.ThreadItem{
			ID:       itemID,
			Type:     "user_message",
			Text:     text,
			ClientID: clientID,
		}
		streamWriter.HandleEvent(protocol.ItemStarted(userItem))
		streamWriter.HandleEvent(protocol.ItemCompleted(userItem))
	}
	result, err := runner.RunContext(ctx, execRequest, strings.NewReader(""), streamOutput, io.Discard)
	streamWriter.Flush()
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			// Cancellation is the normal turn-aborted path (Esc, including the
			// approval menu's Abort decision). Rust renders the neutral
			// conversation-interrupted notice; surfacing ctx.Err here turns that
			// expected control flow into a visible "context canceled" error.
			sendAfterCancel(codextea.TurnInterruptedMsg{ThreadID: requestedThreadID})
			return
		}
		// Rust on_cyber_policy_error: a blocked cyber-safety response renders the
		// Daybreak-aware refusal cell instead of the generic turn error.
		if cyberPolicyError(err) {
			send(codextea.CyberPolicyErrorMsg{ThreadID: requestedThreadID, TurnID: streamWriter.TurnID(), Message: err.Error()})
			return
		}
		send(codextea.TurnCompletedMsg{ThreadID: requestedThreadID, Err: err})
		return
	}
	msg := codextea.TurnCompletedMsg{ThreadID: requestedThreadID, TurnID: streamWriter.TurnID()}
	if result != nil {
		if strings.TrimSpace(msg.ThreadID) == "" {
			msg.ThreadID = result.ThreadID
		}
		if strings.TrimSpace(msg.TurnID) == "" {
			msg.TurnID = result.TurnID
		}
		if result.TokenUsage != nil && !streamWriter.SawTokenUsage() {
			streamWriter.HandleEvent(protocol.TokenUsageUpdated(*result.TokenUsage))
		}
		if !streamWriter.SawAssistantOutput() {
			msg.AssistantMessage = result.LastMessage
		}
	}
	send(msg)
}

// interactiveTurnTrigger attributes the turn in the Responses turn metadata.
// Rust's embedded TUI marks user-submitted turns with "user" (#46569); a goal
// continuation requests "goal" through SubmitRequest.TurnTrigger.
func interactiveTurnTrigger(request codextea.SubmitRequest) string {
	if trigger := strings.TrimSpace(request.TurnTrigger); trigger != "" {
		return trigger
	}
	return "user"
}

func interactiveSubmitInputs(request codextea.SubmitRequest) []turn.TurnUserInput {
	inputs := make([]turn.TurnUserInput, 0, len(request.Attachments)+len(request.MentionBindings))
	for _, attachment := range request.Attachments {
		switch attachment.Kind {
		case bottompane.AttachmentImage:
			if path := strings.TrimSpace(attachment.Path); path != "" {
				inputs = append(inputs, turn.TurnUserInput{Type: "localImage", Path: path})
			}
		case bottompane.AttachmentRemoteImage:
			if url := strings.TrimSpace(attachment.URL); url != "" {
				inputs = append(inputs, turn.TurnUserInput{Type: "image", URL: url})
			}
		default:
			if path := strings.TrimSpace(attachment.Path); path != "" {
				inputs = append(inputs, turn.TurnUserInput{Type: "text", Text: "Attached file: " + path})
			}
		}
	}
	for _, input := range interactiveSkillInputs(request) {
		inputs = append(inputs, input)
	}
	return inputs
}

func interactiveSkillInputs(request codextea.SubmitRequest) []turn.TurnUserInput {
	message := chatwidget.UserMessage{
		Text:            strings.TrimSpace(request.Prompt),
		MentionBindings: append([]string(nil), request.MentionBindings...),
	}
	decision := chatwidget.DecideUserMessageSubmission(message, chatwidget.UserMessageTextHistoryRecord(), chatwidget.SubmissionOptions{
		SessionConfigured:     true,
		CurrentModelHasImages: true,
		MentionCatalog:        request.MentionCatalog,
	})
	inputs := make([]turn.TurnUserInput, 0)
	for _, item := range decision.Items {
		if item.Kind != chatwidget.SubmittedInputSkill {
			continue
		}
		if strings.TrimSpace(item.Name) == "" || strings.TrimSpace(item.Path) == "" {
			continue
		}
		inputs = append(inputs, turn.TurnUserInput{
			Type: "skill",
			Name: strings.TrimSpace(item.Name),
			Path: strings.TrimSpace(item.Path),
		})
	}
	return inputs
}

func interactiveLocalSkillContextForRequest(root *cli.RootOptions, request codextea.SubmitRequest, inputs []turn.TurnUserInput, cwd string) (string, string, []any, bool, error) {
	return interactiveLocalSkillContextForRequestForModel(root, request, inputs, cwd, true)
}

func interactiveLocalSkillContextForRequestForModel(root *cli.RootOptions, request codextea.SubmitRequest, inputs []turn.TurnUserInput, cwd string, includeUsageInstructions bool) (string, string, []any, bool, error) {
	return interactiveLocalSkillContextForRequestWithPluginRoots(root, request, inputs, cwd, interactivePluginService().EnabledSkillRoots(), includeUsageInstructions)
}

func interactiveLocalSkillContextForRequestWithPluginRoots(root *cli.RootOptions, request codextea.SubmitRequest, inputs []turn.TurnUserInput, cwd string, pluginRoots []plugin.EnabledSkillRoot, includeUsageInstructions bool) (string, string, []any, bool, error) {
	codexHome := auth.DefaultCodexHome()
	service := appserver.NewSkillsServiceWithOptions(&appserver.SkillsServiceOptions{
		Config:              interactiveConfigService(root),
		CodexHome:           codexHome,
		IncludeDefaultRoots: true,
		PluginRootSpecs:     interactivePluginSkillRootSpecs(pluginRoots),
	})
	params := &appserver.SkillsListParams{}
	if strings.TrimSpace(cwd) != "" {
		params.CWDs = []string{strings.TrimSpace(cwd)}
	}
	response, err := service.List(params)
	if err != nil || response == nil {
		return "", "", nil, false, err
	}
	skills := interactivePromptSkillMetadataFromEntries(response.Skills)
	pluginsAvailable := false
	for _, skill := range skills {
		if strings.TrimSpace(skill.PluginID) != "" || strings.TrimSpace(skill.RemotePluginID) != "" || skill.AgentPlugin {
			pluginsAvailable = true
			break
		}
	}
	available := promptctx.RenderAvailableSkillsWithOptions(skills, promptctx.AvailableSkillsRenderOptions{
		Budget:                   promptctx.DefaultSkillMetadataBudget(0),
		IncludeUsageInstructions: includeUsageInstructions,
	})
	instructions := ""
	snapshotBody := ""
	if available != nil {
		instructions = strings.TrimSpace(available.Body)
		snapshotBody = available.SnapshotBody
	}
	selected := promptctx.CollectExplicitSkillMentions(&promptctx.ExplicitSkillMentionOptions{
		Inputs: interactiveSkillMentionInputs(request, inputs),
		Skills: skills,
	})
	inputItems := make([]any, 0, len(selected))
	for _, skill := range selected {
		if item := interactiveSkillInstructionsInputItem(skill); item != nil {
			inputItems = append(inputItems, item)
		}
	}
	return instructions, snapshotBody, inputItems, pluginsAvailable, nil
}

func interactivePluginSkillRootSpecs(roots []plugin.EnabledSkillRoot) []appserver.SkillsRoot {
	out := make([]appserver.SkillsRoot, 0, len(roots))
	for _, root := range roots {
		if strings.TrimSpace(root.Root) == "" || strings.TrimSpace(root.PluginID) == "" {
			continue
		}
		out = append(out, appserver.SkillsRoot{
			Path:            root.Root,
			Scope:           "plugin",
			PluginID:        root.PluginID,
			PluginNamespace: root.PluginNamespace,
			RemotePluginID:  root.RemotePluginID,
			PluginRoot:      filepath.Dir(root.Root),
			AgentPlugin:     root.AgentPlugin,
		})
	}
	return out
}

func interactivePluginsAvailable(root *cli.RootOptions, cwd string) bool {
	service := interactivePluginService()
	params := &plugin.PluginListParams{IncludeInstalled: true}
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		params.CWDs = []string{cwd}
	}
	service.List(params)
	return len(service.EnabledCapabilities()) > 0
}

func interactiveSkillMentionInputs(request codextea.SubmitRequest, inputs []turn.TurnUserInput) []promptctx.SkillMentionInput {
	out := make([]promptctx.SkillMentionInput, 0, len(inputs)+1)
	if prompt := strings.TrimSpace(request.Prompt); prompt != "" {
		out = append(out, promptctx.SkillMentionInput{Type: "text", Text: prompt})
	}
	for _, input := range inputs {
		out = append(out, promptctx.SkillMentionInput{
			Type: input.Type,
			Text: input.Text,
			Name: input.Name,
			Path: input.Path,
		})
	}
	return out
}

func interactivePromptSkillMetadataFromEntries(entries []appserver.SkillsListEntry) []promptctx.InstructionsSkillMetadata {
	out := make([]promptctx.InstructionsSkillMetadata, 0, len(entries))
	var walk func([]appserver.SkillsListEntry)
	walk = func(values []appserver.SkillsListEntry) {
		for _, entry := range values {
			if len(entry.Skills) > 0 {
				walk(entry.Skills)
				continue
			}
			if !entry.Enabled || strings.TrimSpace(entry.Name) == "" {
				continue
			}
			description := entry.Description
			var allowImplicit *bool
			if entry.Policy != nil && entry.Policy.AllowImplicitInvocation != nil {
				value := *entry.Policy.AllowImplicitInvocation
				allowImplicit = &value
			}
			out = append(out, promptctx.InstructionsSkillMetadata{
				Name:                    strings.TrimSpace(entry.Name),
				Scope:                   strings.TrimSpace(entry.Scope),
				Path:                    strings.TrimSpace(entry.Path),
				Root:                    strings.TrimSpace(entry.Root),
				RootOrder:               entry.RootOrder,
				HasRootOrder:            entry.HasRootOrder,
				Description:             strings.TrimSpace(description),
				PluginID:                strings.TrimSpace(entry.PluginID),
				AgentPlugin:             entry.AgentPlugin,
				RemotePluginID:          strings.TrimSpace(entry.RemotePluginID),
				Contents:                entry.Contents,
				AllowImplicitInvocation: allowImplicit,
			})
		}
	}
	walk(entries)
	return out
}

func interactiveSkillInstructionsInputItem(skill promptctx.InstructionsSkillMetadata) any {
	contents := skill.Contents
	if strings.TrimSpace(contents) == "" {
		data, err := os.ReadFile(skill.Path)
		if err != nil || strings.TrimSpace(string(data)) == "" {
			return nil
		}
		contents = string(data)
	}
	renderPath := firstNonEmptyLocal(skill.LocatorPath, skill.Path)
	name := skill.Name
	if promptctx.SkillPromptContentsBounded(skill) {
		name, renderPath, contents, _ = promptctx.TruncateSkillInstructionFields(skill.Name, renderPath, contents)
	}
	rendered := contextfrag.Render(contextfrag.NewSkillInstructions(name, renderPath, contents))
	if rendered == nil || strings.TrimSpace(rendered.Content) == "" {
		return nil
	}
	role := strings.TrimSpace(rendered.Role)
	if role == "" {
		role = contextfrag.RoleUser
	}
	return map[string]any{
		"type": "message",
		"role": role,
		"content": []map[string]any{{
			"type": "input_text",
			"text": rendered.Content,
		}},
	}
}

type interactiveStreamEventWriter struct {
	mu                 sync.Mutex
	buffer             []byte
	send               func(bubbletea.Msg)
	sawAssistantOutput bool
	sawTokenUsage      bool
	planMode           bool
	planStreams        map[string]*interactivePlanStreamState
	threadID           string
	turnID             string
	// sidebarCWD resolves newly completed patch and image paths for the
	// chooser's Files group (Rust notice_sidebar_file_item).
	sidebarCWD func() string
}

type interactivePlanStreamState struct {
	parser      *appserver.ProposedPlanStreamParser
	planItemID  string
	planText    strings.Builder
	planStarted bool
	sawDelta    bool
}

func newInteractiveStreamEventWriter(send func(bubbletea.Msg), planMode ...bool) *interactiveStreamEventWriter {
	enabled := len(planMode) > 0 && planMode[0]
	return &interactiveStreamEventWriter{send: send, planMode: enabled, planStreams: map[string]*interactivePlanStreamState{}}
}

func (w *interactiveStreamEventWriter) Write(data []byte) (int, error) {
	if w == nil {
		return len(data), nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buffer = append(w.buffer, data...)
	for {
		index := bytes.IndexByte(w.buffer, '\n')
		if index < 0 {
			break
		}
		line := bytes.TrimSpace(w.buffer[:index])
		w.buffer = append([]byte(nil), w.buffer[index+1:]...)
		w.emitLine(line)
	}
	return len(data), nil
}

func (w *interactiveStreamEventWriter) Flush() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	line := bytes.TrimSpace(w.buffer)
	w.buffer = nil
	w.emitLine(line)
}

func (w *interactiveStreamEventWriter) SawAssistantOutput() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sawAssistantOutput
}

func (w *interactiveStreamEventWriter) SawTokenUsage() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sawTokenUsage
}

// TurnID returns the runner-assigned id of the turn whose events this writer
// forwarded. The TUI scopes safety recourse and policy refusals to it.
func (w *interactiveStreamEventWriter) TurnID() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.turnID
}

func (w *interactiveStreamEventWriter) emitLine(line []byte) {
	if len(line) == 0 || w.send == nil {
		return
	}
	var event protocol.ThreadEvent
	if err := json.Unmarshal(line, &event); err != nil {
		w.sendEvent(protocol.ErrorEvent("failed to parse stream event: " + err.Error()))
		return
	}
	w.handleEventLocked(event)
}

func (w *interactiveStreamEventWriter) HandleEvent(event protocol.ThreadEvent) {
	if w == nil || w.send == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handleEventLocked(event)
}

func (w *interactiveStreamEventWriter) handleEventLocked(event protocol.ThreadEvent) {
	if event.Type == "turn.started" {
		w.turnID = firstNonEmptyLocal(event.TurnID, event.InternalTurnID)
	}
	if w.planMode && w.handlePlanModeEventLocked(event) {
		return
	}
	if interactiveThreadEventHasAssistantOutput(event) {
		w.sawAssistantOutput = true
	}
	if event.Type == "thread.token_usage.updated" && event.TokenUsage != nil {
		w.sawTokenUsage = true
	}
	// Rust renders every EventMsg::Warning through the warning display state
	// (footer badge plus f2 viewer). The embedded exec stream carries warnings as
	// `warning-*` error items, so route them there instead of the transcript.
	if message, ok := interactiveWarningMessageFromItem(event); ok {
		w.send(codextea.WarningEventMsg{ThreadID: strings.TrimSpace(w.threadID), Message: message})
		return
	}
	w.sendEvent(event)
}

// interactiveWarningMessageFromItem reports the warning carried by an exec
// stream error item. Rust's exec client emits each session warning as a
// `warning-<n>` item, which the TUI must count instead of rendering as an error.
func interactiveWarningMessageFromItem(event protocol.ThreadEvent) (string, bool) {
	if event.Type != "item.completed" || event.Item == nil {
		return "", false
	}
	item := event.Item
	if item.Type != "error" || !strings.HasPrefix(strings.TrimSpace(item.ID), "warning-") {
		return "", false
	}
	message := strings.TrimSpace(item.Message)
	if message == "" {
		return "", false
	}
	return message, true
}

func (w *interactiveStreamEventWriter) handlePlanModeEventLocked(event protocol.ThreadEvent) bool {
	if event.Type == "item.delta" && event.Delta != nil && event.Delta.Text != "" {
		state := w.planStreamState(event.Delta.ItemID)
		state.sawDelta = true
		w.emitPlanSegmentsLocked(event.Delta.ItemID, state, state.parser.Push(event.Delta.Text))
		return true
	}
	if event.Type != "item.completed" || event.Item == nil || event.Item.Type != "agent_message" {
		return false
	}
	itemID := strings.TrimSpace(event.Item.ID)
	state := w.planStreamState(itemID)
	if !state.sawDelta && event.Item.Text != "" {
		w.emitPlanSegmentsLocked(itemID, state, state.parser.Push(event.Item.Text))
	}
	w.emitPlanSegmentsLocked(itemID, state, state.parser.Finish())
	if state.planStarted {
		w.sendEvent(protocol.ItemCompleted(protocol.PlanItem(state.planItemID, state.planText.String())))
	}
	delete(w.planStreams, itemID)
	return true
}

func (w *interactiveStreamEventWriter) planStreamState(itemID string) *interactivePlanStreamState {
	itemID = strings.TrimSpace(itemID)
	if state := w.planStreams[itemID]; state != nil {
		return state
	}
	planItemID := itemID + "-plan"
	if itemID == "" {
		planItemID = "proposed-plan"
	}
	state := &interactivePlanStreamState{parser: appserver.NewProposedPlanStreamParser(), planItemID: planItemID}
	w.planStreams[itemID] = state
	return state
}

func (w *interactiveStreamEventWriter) emitPlanSegmentsLocked(itemID string, state *interactivePlanStreamState, segments []appserver.ProposedPlanSegment) {
	for _, segment := range segments {
		switch segment.Kind {
		case appserver.ProposedPlanSegmentNormal:
			if segment.Text != "" {
				w.sawAssistantOutput = true
				w.sendEvent(protocol.AgentMessageDelta(itemID, segment.Text))
			}
		case appserver.ProposedPlanSegmentStart:
			if !state.planStarted {
				state.planStarted = true
				w.sawAssistantOutput = true
				w.sendEvent(protocol.ItemStarted(protocol.PlanItem(state.planItemID, "")))
			}
		case appserver.ProposedPlanSegmentDelta:
			if segment.Text != "" {
				state.planText.WriteString(segment.Text)
				w.sawAssistantOutput = true
				w.sendEvent(protocol.PlanDelta(state.planItemID, segment.Text))
			}
		}
	}
}

func (w *interactiveStreamEventWriter) sendEvent(event protocol.ThreadEvent) {
	if w == nil || w.send == nil {
		return
	}
	if event.Type == "item.completed" && event.Item != nil && w.sidebarCWD != nil {
		if entries := sidebarProtocolPromotionEntries(w.sidebarCWD(), event.Item); len(entries) > 0 {
			w.send(codextea.SidebarFilePromotedMsg{ParentThreadID: strings.TrimSpace(w.threadID), Entries: entries})
		}
	}
	if threadID := strings.TrimSpace(w.threadID); threadID != "" {
		w.send(codextea.ThreadScopedEventMsg{ThreadID: threadID, Event: event})
		return
	}
	w.send(codextea.ThreadEventMsg{Event: event})
}

func cloneInteractiveTurnState(state *codextui.State) *codextui.State {
	if state == nil {
		return nil
	}
	cloned := *state
	cloned.Messages = append([]codextui.Message(nil), state.Messages...)
	cloned.RateLimits = append([]codextui.RateLimitStatus(nil), state.RateLimits...)
	if state.ModelContextWindow != nil {
		value := *state.ModelContextWindow
		cloned.ModelContextWindow = &value
	}
	return &cloned
}

func interactiveThreadEventHasAssistantOutput(event protocol.ThreadEvent) bool {
	switch event.Type {
	case "item.delta":
		return event.Delta != nil && strings.TrimSpace(event.Delta.Text) != ""
	case "item.completed":
		return event.Item != nil && event.Item.Type == "agent_message" && strings.TrimSpace(event.Item.Text) != ""
	default:
		return false
	}
}

func interactiveSharedOptionsFromState(base cli.SharedOptions, state *codextui.State) cli.SharedOptions {
	if state == nil {
		return base
	}
	base.Model = state.Model
	base.ModelReasoningEffort = state.EffectiveReasoningEffort()
	base.ApprovalPolicy = state.ApprovalPolicy
	base.Sandbox = state.Sandbox
	if cwd := strings.TrimSpace(state.CWD); cwd != "" {
		base.CWD = cwd
	}
	base.Search = state.Search
	base.NoAltScreen = state.NoAltScreen
	return base
}

func interactiveCollaborationModePayload(mode *chatwidget.CollaborationMode) map[string]any {
	if mode == nil {
		return nil
	}
	settings := map[string]any{
		"model":                  strings.TrimSpace(mode.Settings.Model),
		"reasoning_effort":       nil,
		"developer_instructions": nil,
	}
	if mode.Settings.ReasoningEffort != nil {
		settings["reasoning_effort"] = strings.TrimSpace(*mode.Settings.ReasoningEffort)
	}
	if mode.Settings.DeveloperInstructions != nil {
		settings["developer_instructions"] = *mode.Settings.DeveloperInstructions
	} else if mode.Mode == chatwidget.CollaborationModeKindDefault {
		settings["developer_instructions"] = appserver.CollaborationModeDefaultInstructions()
	}
	return map[string]any{
		"mode":     string(mode.Mode),
		"settings": settings,
	}
}

func interactiveCollaborationModeFromState(state *codextui.State) *chatwidget.CollaborationMode {
	if state == nil {
		return nil
	}
	kind := chatwidget.CollaborationModeKindDefault
	if state.PlanMode {
		kind = chatwidget.CollaborationModeKindPlan
	}
	mode := chatwidget.NewCollaborationMode(
		kind,
		state.Model,
		state.EffectiveReasoningEffort(),
		chatwidget.CollaborationModeInstructions(kind),
	)
	return &mode
}

func interactiveCollaborationModeInstructions(mode *chatwidget.CollaborationMode) string {
	if mode == nil {
		return ""
	}
	instructions := ""
	if mode.Settings.DeveloperInstructions != nil {
		instructions = *mode.Settings.DeveloperInstructions
	} else if mode.Mode == chatwidget.CollaborationModeKindDefault {
		instructions = appserver.CollaborationModeDefaultInstructions()
	}
	if strings.TrimSpace(instructions) == "" {
		return ""
	}
	return "<collaboration_mode>" + instructions + "</collaboration_mode>"
}

func interactivePlanMode(mode *chatwidget.CollaborationMode) bool {
	return mode != nil && mode.Mode == chatwidget.CollaborationModeKindPlan
}

func nonEmptyStringsApp(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func interactiveUIStateWithoutConfig(root *cli.RootOptions) *codextui.State {
	options := &codextui.Options{}
	if root != nil {
		options.Model = strings.TrimSpace(root.Shared.Model)
		options.ReasoningEffort = strings.TrimSpace(root.Shared.ModelReasoningEffort)
		options.ApprovalPolicy = strings.TrimSpace(root.Shared.ApprovalPolicy)
		options.Sandbox = strings.TrimSpace(root.Shared.Sandbox)
		options.Search = root.Shared.Search
		options.NoAltScreen = root.Shared.NoAltScreen
	}
	options.CWD = interactiveSessionPickerCWD(root)
	options.Model = firstNonEmptyLocal(options.Model, interactiveDefaultModel())
	options.ReasoningEffort = firstNonEmptyLocal(options.ReasoningEffort, interactiveDefaultReasoningEffort(options.Model))
	return codextui.NewState(options)
}

func interactiveUIState(root *cli.RootOptions) *codextui.State {
	options := &codextui.Options{}
	if root != nil {
		options.Model = strings.TrimSpace(root.Shared.Model)
		options.ReasoningEffort = strings.TrimSpace(root.Shared.ModelReasoningEffort)
		options.ApprovalPolicy = strings.TrimSpace(root.Shared.ApprovalPolicy)
		options.Sandbox = strings.TrimSpace(root.Shared.Sandbox)
		options.Search = root.Shared.Search
		options.NoAltScreen = root.Shared.NoAltScreen
	}
	options.CWD = interactiveSessionPickerCWD(root)
	if loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root)); err == nil && loaded != nil {
		values := loaded.Values
		options.Model = firstNonEmptyLocal(options.Model, interactiveStringFromConfig(values, "model"))
		options.ReasoningEffort = firstNonEmptyLocal(options.ReasoningEffort, interactiveStringFromConfig(values, "model_reasoning_effort"))
		options.Provider = firstNonEmptyLocal(options.Provider, interactiveStringFromConfig(values, "model_provider"))
		options.ApprovalPolicy = firstNonEmptyLocal(options.ApprovalPolicy, interactiveStringFromConfig(values, "approval_policy"))
		options.Sandbox = firstNonEmptyLocal(options.Sandbox, interactiveStringFromConfig(values, "sandbox_mode"))
		options.ServiceTier = firstNonEmptyLocal(options.ServiceTier, interactiveStringFromConfig(values, "service_tier"))
		if strings.TrimSpace(options.Sandbox) == "" {
			// Rust derives the default permission profile from the active
			// project's trust decision (ConfigToml::derive_permission_profile),
			// so a trusted project runs workspace-write instead of the
			// read-only platform default. Surface the same mode in the TUI
			// state and thread start.
			if resolution, resolveErr := loaded.ResolveSandboxPermissionProfile("", options.CWD); resolveErr == nil && resolution != nil && resolution.Profile != nil {
				if policy := resolution.Profile.LegacySandboxPolicy(); policy != nil {
					options.Sandbox = string(policy.Kind)
				}
			}
		}
	}
	options.Model = firstNonEmptyLocal(options.Model, interactiveDefaultModel())
	options.ReasoningEffort = firstNonEmptyLocal(options.ReasoningEffort, interactiveDefaultReasoningEffort(options.Model))
	return codextui.NewState(options)
}

func interactiveModelPickerOptions(root *cli.RootOptions) []codextui.ModelPickerOption {
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return codextui.BundledModelPickerOptions()
	}
	var options []codextui.ModelPickerOption
	if catalog := modelpkg.ModelsCatalogFromConfigValues(loaded.Values); catalog != nil {
		options = codextui.ModelPickerOptionsFromCatalog(*catalog)
	} else {
		options = codextui.BundledModelPickerOptions()
	}
	storeOptions := auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
	resolved, err := auth.NewStoreWithOptions(auth.DefaultCodexHome(), storeOptions).Resolve()
	if err != nil || resolved == nil {
		return options
	}
	return constrainAPIModelAccessPrograms(options, modelpkg.AuthUsesAPIKey(&resolved.Auth), loaded.Values)
}

// constrainAPIModelAccessPrograms mirrors Rust #53689's API-key compatibility
// filter: unless the server-side API-key cyber-program feature is enabled,
// models in an API-key session must not advertise selectable access programs.
func constrainAPIModelAccessPrograms(options []codextui.ModelPickerOption, apiKey bool, values map[string]any) []codextui.ModelPickerOption {
	if !apiKey {
		return options
	}
	settings := (&config.Config{Values: values}).FeatureSettings()
	if features.Enabled(settings, "api_key_cyber_access_programs") {
		return options
	}
	for index := range options {
		options[index].AvailableCyberPrograms = nil
	}
	return options
}

func interactiveStringFromConfig(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, _ := values[key].(string)
	return strings.TrimSpace(value)
}

// interactiveStringFromSharedProfile returns the --profile value selected for
// this invocation, which is the name Rust #57516 reports for the active user
// config layer's profile.
func interactiveStringFromSharedProfile(root *cli.RootOptions) string {
	if root == nil {
		return ""
	}
	return strings.TrimSpace(root.Shared.Profile)
}

func interactiveDefaultModel() string {
	manager := modelpkg.NewBundledModelsManager()
	return strings.TrimSpace(manager.GetDefaultModel("", true, modelpkg.RefreshOffline))
}

func interactiveDefaultReasoningEffort(modelID string) string {
	manager := modelpkg.NewBundledModelsManager()
	return strings.TrimSpace(manager.GetModelInfo(strings.TrimSpace(modelID), nil).DefaultReasoningLevel)
}

func interactiveServiceTierCommands(modelID string) []bottompane.ServiceTierCommand {
	manager := modelpkg.NewBundledModelsManager()
	info := manager.GetModelInfo(strings.TrimSpace(modelID), nil)
	return bottompane.ServiceTierCommandsFromIDs(info.ServiceTiers)
}

func interactiveFatalExit(stderr io.Writer, message string) error {
	if stderr == nil {
		stderr = io.Discard
	}
	fmt.Fprintf(stderr, "ERROR: %s\n", message)
	return silentExitCode(1)
}

const interactiveDumbTerminalNoTTYMessage = "TERM is set to \"dumb\". Refusing to start the interactive TUI because no terminal is available for a confirmation prompt (stdin/stderr is not a TTY). Run in a supported terminal or unset TERM."
const interactiveDumbTerminalRefusedMessage = "Refusing to start the interactive TUI because TERM is set to \"dumb\". Run in a supported terminal or unset TERM."

func guardInteractiveDumbTerminal(stdin io.Reader, stderr io.Writer, term string) error {
	if strings.TrimSpace(term) != "dumb" {
		return nil
	}
	if !isSessionTerminal(stdin) || !isSessionTerminal(stderr) {
		return errors.New(interactiveDumbTerminalNoTTYMessage)
	}
	if stderr == nil {
		stderr = io.Discard
	}
	fmt.Fprintln(stderr, "WARNING: TERM is set to \"dumb\". Codex's interactive TUI may not work in this terminal.")
	fmt.Fprintln(stderr, "Continue anyway? [y/N]: ")
	reader := bufio.NewReader(stdin)
	answer, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	answer = strings.TrimSpace(answer)
	if strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes") {
		return nil
	}
	return errors.New(interactiveDumbTerminalRefusedMessage)
}

func runInteractivePrompt(ctx context.Context, root *cli.RootOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	execOpts := cli.ExecOptions{
		Prompt: root.Prompt,
		Shared: root.Shared,
		Color:  "auto",
	}
	runner, err := newLocalRunnerWithEnvironments(auth.DefaultCodexHome(), false)
	if err != nil {
		return err
	}
	_, err = runner.RunContext(ctx, &codexexec.Request{
		Root: *root,
		Exec: execOpts,
	}, stdin, stdout, stderr)
	return err
}

func normalizeInteractivePrompt(prompt string) string {
	if prompt == "" {
		return ""
	}
	prompt = strings.ReplaceAll(prompt, "\r\n", "\n")
	return strings.ReplaceAll(prompt, "\r", "\n")
}

func interactiveRemoteWorkloadIdentityError(endpoint *appserverdaemon.RemoteAppServerEndpoint, workloadIdentitySelected bool) string {
	if endpoint != nil && workloadIdentitySelected {
		return "workload identity must be configured on the remote app-server host"
	}
	return ""
}

// interactiveRemoteWorkspaceRootError mirrors Rust startup_orchestration.rs
// (#46494): workspace paths from the client configuration belong to the client
// host, so `--add-dir` and `sandbox_workspace_write.writable_roots` overrides
// are rejected with `--remote` before connecting. Users must configure
// additional roots on the server instead. Other sandbox overrides (for example
// `network_access`) remain valid.
func interactiveRemoteWorkspaceRootError(root *cli.RootOptions) error {
	if root == nil || strings.TrimSpace(root.Remote) == "" {
		return nil
	}
	if len(root.Shared.AddDirs) > 0 {
		return errors.New("--add-dir is not supported with --remote. Configure additional workspace roots on the server.")
	}
	overrides, err := config.ParseOverrides(root.ConfigOverrides)
	if err != nil {
		// Malformed overrides are reported by the normal config load; this
		// check only recognizes the writable-roots key.
		return nil
	}
	for _, override := range overrides {
		if override.Path == "sandbox_workspace_write.writable_roots" {
			return errors.New("sandbox_workspace_write.writable_roots overrides are not supported with --remote. Configure additional workspace roots on the server.")
		}
		if override.Path == "sandbox_workspace_write" {
			if table, ok := override.Value.(map[string]any); ok {
				if _, present := table["writable_roots"]; present {
					return errors.New("sandbox_workspace_write.writable_roots overrides are not supported with --remote. Configure additional workspace roots on the server.")
				}
			}
		}
	}
	return nil
}

func resolveInteractiveRemoteEndpoint(root *cli.RootOptions) (*appserverdaemon.RemoteAppServerEndpoint, error) {
	if root == nil {
		return nil, nil
	}
	var endpoint *appserverdaemon.RemoteAppServerEndpoint
	// Rust #65586 keeps `--cloud` on the root CLI: the interactive session runs
	// against the hosted Cloud backend, which this port selects as `--remote
	// cloud`.
	if root.Cloud {
		// Rust app_server_target_for_launch: the hosted backend serves the
		// conversation itself, so an explicit remote or workload identity cannot
		// be combined with it.
		if strings.TrimSpace(root.Remote) != "" || strings.TrimSpace(root.RemoteAuthEnv) != "" || auth.IsWorkloadIdentitySelected() {
			return nil, errors.New("--cloud cannot use a remote app-server endpoint or workload identity")
		}
		endpoint = appserverdaemon.NewCloudEndpoint()
	}
	if strings.TrimSpace(root.Remote) != "" {
		parsed, err := resolveInteractiveRemoteAddress(root.Remote)
		if err != nil {
			return nil, err
		}
		endpoint = parsed
	}
	if strings.TrimSpace(root.RemoteAuthEnv) == "" {
		return endpoint, nil
	}
	if endpoint == nil {
		return nil, errors.New("`--remote-auth-token-env` requires `--remote`.")
	}
	if endpoint.Kind != appserverdaemon.RemoteEndpointWebSocket || !appserverdaemon.WebSocketURLSupportsAuthToken(endpoint.WebSocketURL) {
		return nil, errors.New("`--remote-auth-token-env` requires a `wss://` or loopback `ws://` remote.")
	}
	authToken, err := readRemoteAuthTokenFromEnvVar(root.RemoteAuthEnv)
	if err != nil {
		return nil, err
	}
	endpoint.AuthToken = &authToken
	return endpoint, nil
}

func resolveInteractiveRemoteAddress(addr string) (*appserverdaemon.RemoteAppServerEndpoint, error) {
	// Rust #59828: the hosted Cloud backend is selected explicitly and served
	// in process; openCloudTUIAppServer refuses it unless tui_multi_backend is
	// enabled.
	if trimmed := strings.TrimSpace(addr); strings.EqualFold(trimmed, "cloud") || strings.HasPrefix(strings.ToLower(trimmed), "cloud://") {
		return appserverdaemon.NewCloudEndpoint(), nil
	}
	if strings.HasPrefix(addr, "unix://") {
		socketPath := strings.TrimPrefix(addr, "unix://")
		if socketPath == "" {
			return appserverdaemon.NewUnixSocketEndpoint(appserver.AppServerControlSocketPath(auth.DefaultCodexHome())), nil
		}
		abs, err := absoluteInteractiveRemoteSocketPath(socketPath)
		if err != nil {
			return nil, err
		}
		return appserverdaemon.NewUnixSocketEndpoint(abs), nil
	}

	parsed, err := url.Parse(addr)
	if err != nil || !isValidInteractiveRemoteWebSocketURL(parsed) {
		return nil, invalidInteractiveRemoteAddress(addr)
	}
	return appserverdaemon.NewWebSocketEndpoint(normalizeInteractiveRemoteWebSocketURL(parsed), nil), nil
}

func absoluteInteractiveRemoteSocketPath(path string) (string, error) {
	clean := filepath.Clean(path)
	if filepath.IsAbs(clean) {
		return clean, nil
	}
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func isValidInteractiveRemoteWebSocketURL(parsed *url.URL) bool {
	if parsed == nil {
		return false
	}
	if parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return false
	}
	if parsed.Hostname() == "" || parsed.Port() == "" {
		return false
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return false
	}
	return parsed.RawQuery == "" && parsed.Fragment == ""
}

func normalizeInteractiveRemoteWebSocketURL(parsed *url.URL) string {
	host := parsed.Hostname()
	port := parsed.Port()
	normalizedHost := net.JoinHostPort(host, port)
	if isDefaultWebSocketPort(parsed.Scheme, port) {
		normalizedHost = host
		if strings.Contains(host, ":") {
			normalizedHost = "[" + host + "]"
		}
	}
	return (&url.URL{
		Scheme: parsed.Scheme,
		Host:   normalizedHost,
		Path:   "/",
	}).String()
}

func isDefaultWebSocketPort(scheme string, port string) bool {
	return (scheme == "ws" && port == "80") || (scheme == "wss" && port == "443")
}

func invalidInteractiveRemoteAddress(addr string) error {
	return fmt.Errorf("invalid remote address `%s`; %s", addr, remoteAddressUsage)
}

func readRemoteAuthTokenFromEnvVar(envVarName string) (string, error) {
	return readRemoteAuthTokenFromEnvVarWith(envVarName, os.LookupEnv)
}

func readRemoteAuthTokenFromEnvVarWith(envVarName string, getVar func(string) (string, bool)) (string, error) {
	raw, ok := getVar(envVarName)
	if !ok {
		return "", fmt.Errorf("environment variable `%s` is not set", envVarName)
	}
	authToken := strings.TrimSpace(raw)
	if authToken == "" {
		return "", fmt.Errorf("environment variable `%s` is empty", envVarName)
	}
	return authToken, nil
}

func (s *interactiveSession) Run(ctx context.Context) error {
	if s == nil {
		return errors.New("interactive session is nil")
	}
	if s.Runner == nil {
		runner, err := newLocalRunnerWithEnvironments(auth.DefaultCodexHome(), false)
		if err != nil {
			return err
		}
		s.Runner = runner
	}
	if s.Reader == nil {
		return errors.New("interactive reader is nil")
	}
	if s.Stdout == nil {
		s.Stdout = io.Discard
	}
	if s.Stderr == nil {
		s.Stderr = io.Discard
	}
	if s.UI == nil {
		root := s.Root
		s.UI = interactiveUIState(&root)
	}
	if _, err := fmt.Fprint(s.Stdout, s.UI.RenderWelcome()); err != nil {
		return err
	}
	for {
		if _, err := fmt.Fprint(s.Stdout, s.UI.RenderPrompt()); err != nil {
			return err
		}
		if !s.Reader.Scan() {
			break
		}
		input := strings.TrimSpace(s.Reader.Text())
		if input == "" {
			continue
		}
		handled, exit, err := s.HandleCommand(input)
		if err != nil {
			return err
		}
		if exit {
			break
		}
		if handled {
			continue
		}
		if err := s.RunTurn(ctx, input); err != nil {
			return err
		}
	}
	if err := s.Reader.Err(); err != nil {
		return err
	}
	return nil
}

func (s *interactiveSession) HandleCommand(input string) (handled bool, exit bool, err error) {
	invocation, ok := codextui.ParseCommand(input)
	if !ok {
		return false, false, nil
	}
	if s.UI == nil {
		root := s.Root
		s.UI = interactiveUIState(&root)
	}
	switch invocation.Command {
	case codextui.CommandExit:
		return true, true, nil
	case codextui.CommandKeymap:
		err = s.handleKeymapCommand(invocation.Args)
	case codextui.CommandStatus:
		_, err = fmt.Fprintln(s.Stdout, s.UI.RenderStatusLine())
	case codextui.CommandNew:
		s.ThreadID = ""
		s.UI.ResetThread()
		_, err = fmt.Fprintln(s.Stdout, "Started a new local thread.")
	case codextui.CommandClear:
		s.ThreadID = ""
		s.UI.ResetThread()
		_, err = fmt.Fprintln(s.Stdout, "Started a fresh session.")
	case codextui.CommandModel:
		err = s.handleModelCommand(invocation.Args)
	case codextui.CommandPermissions:
		err = s.handlePermissionsCommand(invocation.Args)
	case codextui.CommandExperimental:
		err = s.handleExperimentalCommand(invocation.Args)
	default:
		_, err = fmt.Fprintln(s.Stdout, codextui.UnrecognizedSlashCommandMessage(invocation.Name))
	}
	return true, false, err
}

func (s *interactiveSession) handleKeymapCommand(args string) error {
	current := interactiveKeymapConfig(&s.Root)
	handler := interactiveKeymapEditHandler(&s.Root)
	result, err := codextui.HandleKeymapCommand(args, current, func(edit codextui.KeymapEdit) (*codextui.KeymapConfig, string, error) {
		return handler(edit)
	})
	if err != nil {
		_, writeErr := fmt.Fprintln(s.Stdout, "Keymap:", err)
		if writeErr != nil {
			return writeErr
		}
		return nil
	}
	_, err = fmt.Fprintln(s.Stdout, result.Text)
	return err
}

func (s *interactiveSession) handleModelCommand(args string) error {
	if strings.TrimSpace(args) != "" {
		value := strings.TrimSpace(args)
		s.Root.Shared.Model = value
		s.UI.Model = value
	}
	_, err := fmt.Fprint(s.Stdout, s.UI.RenderSetting("Model", s.UI.Model))
	return err
}

func (s *interactiveSession) handlePermissionsCommand(args string) error {
	value := strings.ToLower(strings.TrimSpace(args))
	switch value {
	case "", "show", "status":
	case "read-only", ":read-only":
		s.Root.Shared.ApprovalPolicy = string(chatwidget.ApprovalOnRequest)
		s.Root.Shared.Sandbox = chatwidget.ReadOnlyProfile
		s.UI.ApprovalPolicy = string(chatwidget.ApprovalOnRequest)
		s.UI.Sandbox = chatwidget.ReadOnlyProfile
	case "default", "auto", "workspace", ":workspace":
		s.Root.Shared.ApprovalPolicy = string(chatwidget.ApprovalOnRequest)
		s.Root.Shared.Sandbox = chatwidget.WorkspaceProfile
		s.UI.ApprovalPolicy = string(chatwidget.ApprovalOnRequest)
		s.UI.Sandbox = chatwidget.WorkspaceProfile
	case "full-access", ":danger-full-access":
		s.Root.Shared.ApprovalPolicy = string(chatwidget.ApprovalNever)
		s.Root.Shared.Sandbox = chatwidget.DangerFullAccessProfile
		s.UI.ApprovalPolicy = string(chatwidget.ApprovalNever)
		s.UI.Sandbox = chatwidget.DangerFullAccessProfile
	default:
		_, err := fmt.Fprintln(s.Stdout, "Permissions must be one of read-only, default, full-access.")
		return err
	}
	_, err := fmt.Fprintf(s.Stdout, "Permissions: approval=%s sandbox=%s\n", displayInteractiveValue(s.UI.ApprovalPolicy), displayInteractiveValue(s.UI.Sandbox))
	return err
}

func (s *interactiveSession) handleExperimentalCommand(args string) error {
	fields := strings.Fields(strings.TrimSpace(args))
	if len(fields) == 0 {
		settings := interactiveTUISettings(&s.Root)
		lines := []string{"Experimental features:"}
		for _, spec := range features.Registry {
			if spec.Stage != features.StageExperimental {
				continue
			}
			state := "off"
			if features.Enabled(settings.FeatureSettings, spec.Key) {
				state = "on"
			}
			lines = append(lines, "  "+spec.Key+": "+state)
		}
		_, err := fmt.Fprintln(s.Stdout, strings.Join(lines, "\n"))
		return err
	}
	key := strings.TrimSpace(fields[0])
	if !interactiveExperimentalFeatureVisible(key) {
		_, err := fmt.Fprintf(s.Stdout, "Unknown experimental feature: %s\n", key)
		return err
	}
	settings := interactiveTUISettings(&s.Root)
	enabled := !features.Enabled(settings.FeatureSettings, key)
	if len(fields) > 1 {
		parsed, ok := interactiveParseFeatureToggle(fields[1], enabled)
		if !ok {
			_, err := fmt.Fprintln(s.Stdout, "Experimental usage: /experimental FEATURE on|off|toggle")
			return err
		}
		enabled = parsed
	}
	_, err := interactiveSettingsWriteHandler(&s.Root)([]codextea.SettingsEdit{{
		KeyPath: "features." + key,
		Value:   enabled,
	}})
	if err != nil {
		_, writeErr := fmt.Fprintln(s.Stdout, "Experimental:", err)
		if writeErr != nil {
			return writeErr
		}
		return nil
	}
	state := "disabled"
	if enabled {
		state = "enabled"
	}
	_, err = fmt.Fprintf(s.Stdout, "Feature %s %s.\n", key, state)
	return err
}

func interactiveExperimentalFeatureVisible(key string) bool {
	key = strings.TrimSpace(key)
	for _, spec := range features.Registry {
		if spec.Key == key && spec.Stage == features.StageExperimental {
			return true
		}
	}
	return false
}

func interactiveParseFeatureToggle(value string, toggleValue bool) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "true", "enable", "enabled", "yes":
		return true, true
	case "off", "false", "disable", "disabled", "no":
		return false, true
	case "toggle":
		return toggleValue, true
	default:
		return false, false
	}
}

func displayInteractiveValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "default"
	}
	return value
}

func (s *interactiveSession) RunTurn(ctx context.Context, prompt string) error {
	if s.UI == nil {
		root := s.Root
		s.UI = interactiveUIState(&root)
	}
	s.UI.AddMessage(codextui.RoleUser, prompt)
	s.UI.SetStatus("running")
	if _, err := fmt.Fprintln(s.Stdout, s.UI.RenderStatusLine()); err != nil {
		return err
	}
	execOpts := cli.ExecOptions{
		Prompt: prompt,
		Shared: s.Root.Shared,
		Color:  "auto",
	}
	if s.ThreadID != "" {
		execOpts.Subcommand = "resume"
		execOpts.Resume = cli.ExecResumeOptions{
			SessionID: s.ThreadID,
			Prompt:    prompt,
		}
		execOpts.Prompt = ""
	}
	result, err := s.Runner.RunContext(ctx, &codexexec.Request{
		Root: s.Root,
		Exec: execOpts,
	}, strings.NewReader(""), s.Stdout, s.Stderr)
	if err != nil {
		s.UI.SetStatus("error")
		return err
	}
	if result != nil && result.ThreadID != "" {
		s.ThreadID = result.ThreadID
		s.UI.SetThreadID(result.ThreadID)
	}
	if result != nil && result.LastMessage != "" {
		s.UI.AddMessage(codextui.RoleAssistant, result.LastMessage)
	}
	s.UI.SetStatus("idle")
	return nil
}

func isInteractiveExitCommand(input string) bool {
	invocation, ok := codextui.ParseCommand(input)
	return ok && invocation.Command == codextui.CommandExit
}
