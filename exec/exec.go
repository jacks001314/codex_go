package exec

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	multiagent "codex_go/agent"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/codemode"
	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/doctor"
	"codex_go/eventmap"
	"codex_go/execpolicy"
	"codex_go/execserver"
	"codex_go/features"
	"codex_go/install"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/network"
	"codex_go/prompt"
	"codex_go/protocol"
	"codex_go/reasoningoverride"
	"codex_go/review"
	"codex_go/rollout"
	"codex_go/runtimeauth"
	"codex_go/runtimeutil"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/shell"
	"codex_go/telemetry"
	"codex_go/tool"
	"codex_go/turn"
	"codex_go/utils"
	"codex_go/worktree"

	"github.com/google/uuid"
)

type Request struct {
	Root                   cli.RootOptions
	Exec                   cli.ExecOptions
	Input                  []turn.TurnUserInput
	CollaborationMode      map[string]any
	AdditionalInstructions string
	// HostSkillsInstructions is the marker-free available-skills catalog body.
	// Exec renders it at the Rust world-state position before permissions while
	// also retaining the body for the rollout baseline.
	HostSkillsInstructions string
	// PluginInstructions is the marker-free generic plugin guidance. Exec renders
	// it after collaboration mode, matching Rust world-state ordering.
	// PluginInstructionsCatalog reports whether model-catalog wording contributed
	// to that body.
	PluginInstructions        string
	PluginInstructionsCatalog bool
	AdditionalInputItems      []any
	// rolloutBudget is the shared `features.rollout_budget` account for this exec
	// session and every subagent it spawns (Rust RolloutBudget is owned by the
	// rollout tree). RunContext resolves it once so child requests copied from
	// this one keep charging the same account.
	rolloutBudget *runtimeutil.Budget
	// AllowedTools, when non-nil, restricts the model-visible tools. An empty
	// list disables every tool, as used by the hidden structured title turn.
	AllowedTools *[]string
	// InternalEventHandler receives the complete in-process event before its
	// public JSON representation is encoded. Local UI consumers use this to
	// retain non-wire details such as file-change diffs while the SDK JSON shape
	// remains Rust-compatible.
	InternalEventHandler func(protocol.ThreadEvent)
	// TurnTrigger attributes the turn in the Responses turn metadata (Rust
	// `TurnStartParams::turn_trigger`). A standalone `codex exec` turn uses
	// "exec"; the embedded TUI overrides it with "user" and the goal runtime
	// with "goal". Empty keeps the exec default.
	TurnTrigger string
	// OmitTurnTrigger prevents the standalone exec default from being applied.
	// Temporary system threads such as automatic title generation do not carry
	// a turn trigger in Rust.
	OmitTurnTrigger bool
	// OmitSearchMCPPreference keeps temporary structured turns from receiving
	// features.prefer_search_mcp's local CLI default (Rust #66907).
	OmitSearchMCPPreference bool
	// HistoryInitialization overrides the reconstruction provenance inferred
	// from the exec subcommand. Embedded hosts use this when their transport
	// reuses `resume` for a newly created in-memory thread.
	HistoryInitialization string
	// PromptCacheKey selects the Responses prompt_cache_key body field for this
	// run and its child agents (Rust StartThreadOptions.prompt_cache_key,
	// #55587). The zero value keeps the session-derived key,
	// CustomPromptCacheKey sends a caller key, and OmitPromptCacheKey leaves the
	// field out. Session identity headers are unaffected.
	PromptCacheKey model.PromptCacheKey
	// ResponsesAPIClientMetadata adds per-turn Responses client metadata on top
	// of the configured metadata (for example misalignment_override).
	ResponsesAPIClientMetadata map[string]string
	// Originator overrides the process originator for this run. Rust resolves
	// the originator process-wide (codex_login::default_client::originator):
	// the embedded TUI's app-server initialize handshake registers
	// clientInfo.name ("codex-tui", tui/src/lib.rs) before any turn starts, so
	// every model request the TUI issues carries "codex-tui". Go's interactive
	// TUI drives its turns through this runner rather than through the
	// app-server, so the embedded TUI stamps the same identity per request.
	// Empty falls back to CODEX_INTERNAL_ORIGINATOR_OVERRIDE and then the
	// standalone CLI originator.
	Originator       string
	UserAgent        string
	SteerMailbox     *turn.SteerMailbox
	OnTurnStarted    func(threadID string, turnID string)
	OnSteerCommitted func(count int)
	// AdmittedUserItemUUID and ClientUserMessageID are host-only admission
	// metadata (Rust #70194). Hosts never assign an admitted id.
	AdmittedUserItemUUID string
	ClientUserMessageID  string
	OnUserItemAdmitted   func(threadID, turnID, itemID, responseItemID, clientID, text string)
	subagent             *execSubagentContext
	multiAgentVersion    multiagent.MultiAgentVersion
}

type Result struct {
	ThreadID    string
	TurnID      string
	SessionPath string
	LastMessage string
	Prompt      string
	Events      []protocol.ThreadEvent
	TokenUsage  *protocol.ThreadTokenUsage
}

type Runner struct {
	CodexHome        string
	Agent            model.AgentRunner
	ToolRouter       *tool.Router
	UnifiedExec      *tool.UnifiedExecManager
	Hooks            tool.HookRunner
	ShellApproval    tool.ShellApprovalFunc
	UserInput        tool.UserInputResponder
	MCPService       *mcp.MCPService
	MCPTools         []mcp.RuntimeToolInfo
	MCPConnectors    []mcp.RuntimeConnector
	MCPElicitation   mcp.MCPElicitationHandler
	CodeModeProvider tool.CodeModeRemoteProvider
	MaxToolTurns     int
	UseResponsesAPI  bool
	HTTPClient       model.HTTPDoer
	// NetworkPolicy is the host-owned live application policy. A host that runs
	// several turns shares one owner so every config load republishes into the
	// generation its existing clients already hold (Rust
	// `EmbeddedNetworkPolicy`). Nil keeps the per-run policy.
	NetworkPolicy *config.EmbeddedNetworkPolicy
	Now           func() time.Time
	// UnifiedExecEnvironments carries the executors configured in
	// environments.toml (or the CODEX_EXEC_SERVER_URL fallback) for a host that
	// runs turns in-process. Rust builds an EnvironmentManager from CODEX_HOME in
	// `codex exec`, the TUI and the worktree paths, so the configured executors
	// are selected there exactly as they are in the app-server. Empty keeps every
	// tool on the implicit local environment.
	UnifiedExecEnvironments []tool.UnifiedExecEnvironment

	goalMu       *sync.Mutex
	goalThreadID string
	goalTurnID   string

	// otelProvider is the per-run OTEL provider built from the effective config
	// (Rust's exec builds an OtelProvider at startup and installs its metrics
	// client on the model client). A subagent runner is a copy of its parent, so
	// each copy builds and shuts down its own provider.
	otelProvider *telemetry.OtelProvider
	// otelOriginator is the originator the run's session telemetry records
	// report (Rust's SessionTelemetryMetadata.originator).
	otelOriginator string
	// otelToolResultLimits is the `otel.tool_result` log byte budget resolved
	// from the run's config.
	otelToolResultLimits protocol.ToolResultLogConfig
	// otelAuthEnv reports which auth-related environment variables the run sees
	// (Rust's SessionTelemetry::with_auth_env).
	otelAuthEnv telemetry.AuthEnvTelemetryMetadata

	// reasoningEffortMu guards the per-thread reasoning-effort request pin
	// (Rust #43110/#43795); the map is created lazily.
	reasoningEffortMu   sync.Mutex
	reasoningEffortPins map[string]reasoningoverride.Pin

	// execPersistMu serializes the immediate turn-item appends and final
	// session projection so a completed response, dispatchable tool call, and
	// finished tool output all reach the store and rollout in turn order.
	execPersistMu sync.Mutex
}

func NewRunner(codexHome string) *Runner {
	runner := &Runner{
		CodexHome:       codexHome,
		UseResponsesAPI: true,
		Now:             time.Now,
		UnifiedExec:     tool.NewUnifiedExecManager(),
		goalMu:          &sync.Mutex{},
	}
	// Rust #45505 traces the unified-exec lifecycle. The sink resolves the run's
	// tracer per span, so the provider this runner builds when the run starts is
	// still used.
	runner.UnifiedExec.SetSpanSink(runner.unifiedExecSpanSink())
	return runner
}

// cloneForSubagent copies the runner configuration without copying its locks
// or per-turn mutable state.
func (r *Runner) cloneForSubagent() *Runner {
	if r == nil {
		return nil
	}
	return &Runner{
		CodexHome:               r.CodexHome,
		Agent:                   r.Agent,
		ToolRouter:              r.ToolRouter,
		UnifiedExec:             r.UnifiedExec,
		Hooks:                   r.Hooks,
		ShellApproval:           r.ShellApproval,
		UserInput:               r.UserInput,
		MCPService:              r.MCPService,
		MCPTools:                append([]mcp.RuntimeToolInfo(nil), r.MCPTools...),
		MCPConnectors:           append([]mcp.RuntimeConnector(nil), r.MCPConnectors...),
		MCPElicitation:          r.MCPElicitation,
		CodeModeProvider:        r.CodeModeProvider,
		MaxToolTurns:            r.MaxToolTurns,
		UseResponsesAPI:         r.UseResponsesAPI,
		HTTPClient:              r.HTTPClient,
		NetworkPolicy:           r.NetworkPolicy,
		Now:                     r.Now,
		UnifiedExecEnvironments: append([]tool.UnifiedExecEnvironment(nil), r.UnifiedExecEnvironments...),
		goalMu:                  &sync.Mutex{},
		otelProvider:            r.otelProvider,
		otelOriginator:          r.otelOriginator,
		otelToolResultLimits:    r.otelToolResultLimits,
		otelAuthEnv:             r.otelAuthEnv,
	}
}

func NewLocalRunner(codexHome string) *Runner {
	runner := NewRunner(codexHome)
	runner.UseResponsesAPI = false
	return runner
}

func (r *Runner) Run(req Request, stdin io.Reader, stdout, stderr io.Writer) (*Result, error) {
	return r.RunContext(context.Background(), &req, stdin, stdout, stderr)
}

func (r *Runner) RunContext(ctx context.Context, req *Request, stdin io.Reader, stdout, stderr io.Writer) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return nil, errors.New("exec runner is nil")
	}
	if req == nil {
		return nil, errors.New("exec request is nil")
	}
	// Hosts never assign an admitted identity; core allocates it below.
	req.AdmittedUserItemUUID = ""
	// Rust #66219: a full non-blocking stdout/stderr pipe must not truncate a
	// line, so every exec write waits for the descriptor and resumes at the
	// unwritten byte.
	stdout = WrapOutputBackpressure(ctx, stdout)
	stderr = WrapOutputBackpressure(ctx, stderr)
	if req.Exec.Subcommand != "" && req.Exec.Subcommand != "review" && req.Exec.Subcommand != "resume" && req.Exec.Subcommand != "fork" {
		return nil, fmt.Errorf("unknown exec subcommand %s", req.Exec.Subcommand)
	}
	if err := validateExecCyberAccessProgram(req); err != nil {
		return nil, err
	}
	if err := validateExecWorkingDirectory(requestCWD(req)); err != nil {
		return nil, err
	}
	if err := validateExecWorktreeRequest(req); err != nil {
		return nil, err
	}
	if err := r.rejectRemoteWorktreeDefault(req); err != nil {
		return nil, err
	}
	// Bind the last-message destination before the turn starts so sandboxed tools
	// cannot replace the path and redirect the final write (Rust #58974).
	var boundLastMessage *execserver.BoundOutput
	if lastMessagePath := strings.TrimSpace(req.Exec.LastMessageFile); lastMessagePath != "" {
		bound, err := execserver.OpenBoundOutput(lastMessagePath)
		if err != nil {
			return nil, fmt.Errorf("failed to open last message file %q: %w", lastMessagePath, err)
		}
		boundLastMessage = bound
		defer func() { _ = boundLastMessage.Close() }()
	}
	// Rust #42993 re-targeted the strict-config coverage to `codex exec`, which
	// honors --strict-config from either the root or the exec subcommand.
	// `codex review` declares the same flag on ReviewCommand, so a review-level
	// value participates too.
	strictConfig := req.Root.StrictConfig || req.Exec.StrictConfig
	if req.Exec.Subcommand == "review" {
		strictConfig = strictConfig || req.Exec.Review.StrictConfig
	}
	// Rust #62194 restores a resumed conversation's saved working directory
	// before config assembly, so cwd-derived project defaults come from the
	// workspace being resumed instead of the process directory. The record is
	// resolved once and reused by promptForRequest, so a `--last` lookup still
	// searches the working directory the caller invoked from.
	resumeRecord, err := r.execResumeRecordForRun(req)
	if err != nil {
		return nil, err
	}
	r.applyExecResumeWorkingDirectory(req, resumeRecord)
	cfg, err := r.loadExecRunConfig(req, strictConfig)
	if err != nil {
		if r.NetworkPolicy != nil {
			r.NetworkPolicy.Unavailable()
		}
		return nil, err
	}
	if r.NetworkPolicy != nil {
		cfg.ApplicationNetworkPolicyOwner = r.NetworkPolicy
	}
	// The run publishes the application network policy its own transports bind
	// (Rust EmbeddedNetworkPolicy::activate).
	publishApplicationNetworkPolicy(cfg)
	r.configureOtelProvider(cfg, req)
	defer r.shutdownOtelProvider(context.Background())
	// Rust RolloutBudget lives in core, so codex exec enforces the same shared
	// session budget as the app server instead of leaving the feature inert.
	if req.rolloutBudget == nil {
		req.rolloutBudget = execRolloutBudgetFromConfig(cfg)
	}
	var managedWorktreeManager *worktree.WorktreeManager
	managedWorktreeRoot := ""
	managedWorktreeBound := false
	if req.Exec.Shared.Worktree {
		// Rust #54175: `--worktree` no longer requires the retired `worktrees`
		// feature flag; only the local workspace and trust checks remain.
		sourceCWD := requestCWD(req)
		// Rust #43069 resolves a forked session before the checkout exists, so
		// `codex exec fork --worktree` branches from the source conversation's
		// latest turn cwd. An explicit --cd keeps its value.
		forkCWD, err := r.execForkSourceCWD(req)
		if err != nil {
			return nil, err
		}
		if forkCWD != "" && strings.TrimSpace(req.Exec.Shared.CWD) == "" && strings.TrimSpace(req.Root.Shared.CWD) == "" {
			sourceCWD = forkCWD
		}
		// Rust #43069 never upgrades source distrust: the source policy is
		// checked before anything is allocated from it.
		if err := execWorktreeSourceTrusted(cfg, sourceCWD); err != nil {
			return nil, err
		}
		desktop, _ := cfg.Values["desktop"].(map[string]any)
		settings, err := worktree.FromDesktopConfig(r.CodexHome, desktop)
		if err != nil {
			return nil, err
		}
		managedWorktreeManager = worktree.NewWorktreeManager(settings)
		created, err := managedWorktreeManager.Create(sourceCWD, "")
		if err != nil {
			return nil, err
		}
		managedWorktreeRoot = created.Root
		req.Exec.Shared.CWD = created.CWD
		defer func() {
			if !managedWorktreeBound && managedWorktreeManager != nil && managedWorktreeRoot != "" {
				_ = managedWorktreeManager.Remove(managedWorktreeRoot)
			}
		}()
	}
	authStoreOptions := auth.StoreOptionsFromConfig(cfg.CLIAuthCredentialsStoreMode(), cfg.SecretAuthStorageEnabled())
	resolvedAuth, err := auth.NewStoreWithOptions(r.CodexHome, authStoreOptions).Resolve()
	if err != nil {
		return nil, err
	}
	// Rust AuthManager::auth() proactively refreshes managed ChatGPT auth that
	// is inside the expiry window or overdue on its eight-day schedule, and
	// reports the matching reason (#53991). A failed refresh is non-fatal: the
	// run continues with the cached auth, as Rust does.
	if resolvedAuth != nil {
		httpClient := r.policyHTTPClientForConfig(cfg)
		if refreshed, _, attempted, refreshErr := auth.ProactiveRefreshManagedChatGPT(ctx, &auth.RefreshChatGPTTokenOptions{
			CodexHome:    r.CodexHome,
			HTTPClient:   httpClient,
			AuthSnapshot: &resolvedAuth.Auth,
			StoreOptions: authStoreOptions,
		}, time.Now()); attempted && refreshErr == nil && refreshed != nil {
			resolvedAuth = &auth.ResolvedAuth{Auth: *refreshed, Source: resolvedAuth.Source}
		}
	}
	launchCfg := &config.Config{Values: cloneExecAnyMap(cfg.Values), Requirements: cfg.Requirements}
	var authSnapshot *auth.AuthDotJSON
	if resolvedAuth != nil {
		authSnapshot = &resolvedAuth.Auth
	}
	resolveExecSearchMCPPreference(req, cfg, authSnapshot)
	if resumeRecord != nil {
		applyExecResumeSearchMCPPreference(req, cfg, launchCfg, resumeRecord)
	}
	cfg = execSearchMCPConfig(cfg)
	instructions, err := baseInstructionsForRequest(req, cfg)
	if err != nil {
		return nil, err
	}
	prompt, resumeContext, err := r.promptForRequestWithResume(req, cfg, resumeRecord, stdin, stderr)
	if err != nil {
		return nil, reportExecReviewSetupFailure(req, stdout, err)
	}
	var resumePermissions *execResumePermissionState
	if req.Exec.Subcommand == "resume" && resumeContext != nil && resumeContext.Record != nil {
		// Rust #62194: the saved working directory already seeded the config
		// above; keep it pinned to the resumed conversation for the turn.
		if strings.TrimSpace(req.Exec.Shared.CWD) == "" && strings.TrimSpace(req.Root.Shared.CWD) == "" {
			if saved := strings.TrimSpace(resumeContext.Record.Metadata.CWD); filepath.IsAbs(saved) {
				req.Exec.Shared.CWD = saved
			}
		}
		state := r.execResumePermissionState(resumeContext.Record)
		resumePermissions = &state
	}
	var outputSchema any
	if !execForkOnlyRequest(req) {
		outputSchema, err = loadOutputSchema(req.Exec.OutputSchema)
		if err != nil {
			return nil, err
		}
	}
	requestInputs := requestTurnUserInputs(req)
	if strings.TrimSpace(prompt) == "" && len(requestInputs) == 0 && len(req.AdditionalInputItems) == 0 &&
		(resumeContext == nil || !resumeContext.ForkOnly) {
		return nil, errors.New("No prompt provided. Either specify one as an argument or pipe the prompt into stdin.")
	}
	// Rust #70194: the core allocates the user-message identity once when a
	// nonempty TurnInput::UserInput enters the turn. Every projection below
	// uses this same id.
	if strings.TrimSpace(prompt) != "" || len(requestInputs) > 0 {
		req.AdmittedUserItemUUID = newExecUserItemUUID()
	}
	// Rust #65604: a signed-out user running the built-in OpenAI provider against
	// its default endpoint gets an actionable error before the session starts. An
	// overridden endpoint may supply credentials upstream, a promptless fork never
	// calls the model, workload identity is an explicit auth selection, and a
	// subagent inherits the parent session instead of starting a new one.
	if req.subagent == nil && !execForkOnlyRequest(req) {
		providerID, providerErr := effectiveProvider(req, cfg)
		if providerErr != nil {
			return nil, providerErr
		}
		if execNeedsOpenAILogin(cfg, providerID, resolvedAuth) {
			const message = "Not logged in. Run `codex login` or set CODEX_API_KEY."
			if managedWorktreeManager != nil && managedWorktreeRoot != "" {
				if removeErr := managedWorktreeManager.Remove(managedWorktreeRoot); removeErr != nil {
					return nil, fmt.Errorf("%s Could not remove unused checkout at %s: %v. Remove it manually with `git worktree remove` when safe.", message, managedWorktreeRoot, removeErr)
				}
				managedWorktreeBound = true
			}
			return nil, errors.New(message)
		}
	}
	// Rust #65609: managed requirements can forbid initializing a session on
	// this device, so the run stops before the turn starts. The worktree
	// checkout this run created is discarded like the login preflight's.
	if req.subagent == nil {
		if err := validateExecLocalSessionAllowed(cfg); err != nil {
			if managedWorktreeManager != nil && managedWorktreeRoot != "" {
				if removeErr := managedWorktreeManager.Remove(managedWorktreeRoot); removeErr != nil {
					return nil, fmt.Errorf("%s Could not remove unused checkout at %s: %v. Remove it manually with `git worktree remove` when safe.", err.Error(), managedWorktreeRoot, removeErr)
				}
				managedWorktreeBound = true
			}
			return nil, err
		}
	}
	identityPrompt := firstNonEmpty(prompt, turnUserInputsSummary(requestInputs), execAdditionalInputIdentity(req.AdditionalInputItems))

	threadID := newThreadID()
	if req.subagent != nil && strings.TrimSpace(req.subagent.ThreadID) != "" {
		threadID = strings.TrimSpace(req.subagent.ThreadID)
	}
	if resumeContext != nil && resumeContext.Record != nil {
		threadID = string(resumeContext.Record.ID)
	}
	if resumeContext != nil && resumeContext.Record != nil && !req.Exec.Ephemeral {
		// Rust's in-process app-server acquires the thread writer lock during
		// thread/resume (and thread/fork for the child) and keeps it until the
		// thread is unloaded, so a concurrent resume of the same thread fails
		// with "already has an active writer" before it emits any event. Take
		// the same cross-process ownership here for the whole run.
		store := r.sessionStore()
		writer, writerErr := store.AcquireWriter(resumeContext.Record.ID)
		if writerErr != nil {
			return nil, execThreadWriterError(execResumeMethodForRequest(req), writerErr)
		}
		defer func() { _ = writer.Close() }()
		// Rust #49599 re-reads the record after taking ownership so writes a
		// previous writer committed before the handoff are visible.
		if fresh, readErr := store.Read(resumeContext.Record.ID, true, true); readErr == nil && fresh != nil {
			resumeContext.Record = fresh
			state := r.execResumePermissionState(fresh)
			resumePermissions = &state
		}
	}
	if managedWorktreeManager != nil && managedWorktreeRoot != "" {
		if err := managedWorktreeManager.BindThread(managedWorktreeRoot, threadID); err != nil {
			return nil, err
		}
		managedWorktreeBound = true
	}
	turnID := deterministicTurnID(identityPrompt)
	turnStartedAt := time.Now().UTC()
	installationID := ""
	if codexHome := strings.TrimSpace(r.CodexHome); codexHome != "" {
		installationID, _ = install.ResolveInstallationID(codexHome)
	}
	modelID := effectiveModel(req, cfg)
	modelInfo := execModelInfo(modelID, cfg)
	nodeReplAutoReviewRequired := modelInfo.NodeReplAutoReviewRequired
	nodeReplDisabled := modelInfo.NodeReplDisabled
	parallelToolCalls := modelSupportsParallelToolCalls(modelID)
	useResponsesLite := modelUsesResponsesLite(modelID)
	reasoningEffort := effectiveReasoningEffort(req, cfg)
	concurrentReasoningSummaries := features.Enabled(cfg.FeatureSettings(), "concurrent_reasoning_summaries")
	modelVerbosity := effectiveModelVerbosity(cfg)
	includeTimingMetrics := effectiveIncludeTimingMetrics(cfg)
	betaFeaturesHeader := features.ModelClientBetaFeaturesHeader(cfg.FeatureSettings())
	itemIDsEnabled := cfg.FeatureSettings()["item_ids"]
	serviceTier := effectiveServiceTier(cfg, modelID, reqSharedValue(req, func(shared cli.SharedOptions) string { return shared.ServiceTier }))
	providerID, err := effectiveProvider(req, cfg)
	if err != nil {
		return nil, err
	}
	permissionProfile, err := r.resolveExecPermissionProfileForRun(cfg, req, resumePermissions)
	if err != nil {
		return nil, err
	}
	approvalPolicy := effectiveExecApprovalPolicy(cfg, req)
	approvalsReviewer := effectiveExecApprovalsReviewer(cfg)
	// Rust #63515: a resumed thread keeps the approvals it saved unless this
	// run explicitly selected its own.
	approvalPolicy, approvalsReviewer = resumeInheritedApprovals(cfg, req, resumePermissions, approvalPolicy, approvalsReviewer)
	if err := validateExecRequirementConstrainedSandbox(cfg, req, permissionProfile, approvalPolicy); err != nil {
		return nil, err
	}
	// Rust #63515: warn before an interactive approval could be requested;
	// exec rejects it because it runs non-interactively.
	warnIfHumanApproval(stderr, approvalPolicy, approvalsReviewer, true)
	// Rust UnifiedExecProcessManager::new(config.background_terminal_max_timeout).
	if r.UnifiedExec != nil {
		r.UnifiedExec.SetMaxEmptyPollYieldTime(cfg.BackgroundTerminalMaxTimeoutMS())
	}
	taskKind := taskKind(req)
	agent, err := r.agentForRun(cfg, resolvedAuth, providerID, authStoreOptions)
	if err != nil {
		return nil, err
	}
	cyberAccessProgram := execCyberAccessProgramForTurn(req.Exec.CyberAccessProgram, providerID)
	if strings.TrimSpace(req.Exec.CyberAccessProgram) == "" &&
		features.Enabled(cfg.FeatureSettings(), "cli_daybreak") {
		// Rust exec run_exec_session (#49856/#53717): with no explicit
		// selection, the CLI Daybreak feature resolves the turn's program from
		// the model catalog.
		cyberAccessProgram, err = execDaybreakProgramForTurn(cfg, resolvedAuth, agent, providerID, modelID)
		if err != nil {
			return nil, err
		}
	}
	if !req.Exec.JSON && stderr != nil {
		writeHumanConfigSummary(stderr, req, cfg, identityPrompt, threadID, modelID, providerID, approvalPolicy, permissionProfile, reasoningEffort)
	}
	eventSink := newExecEventSink(stdout, req.Exec.JSON)
	eventSink.internalHandler = req.InternalEventHandler
	streamCollector := &execStreamEventCollector{sink: eventSink, workingDirectory: requestCWD(req), allowLoginShell: cfg.AllowLoginShell()}
	streamCollector.streamAssistantDeltas = req.Exec.StreamAssistantDeltas
	if !req.Exec.JSON && stderr != nil {
		eventSink.human = newExecHumanRendererWithReasoning(
			stderr,
			execColorFlagValue(req.Exec),
			// Rust EventProcessorWithHumanOutput::create_with_ansi.
			!cfg.HideAgentReasoning(),
			cfg.ShowRawAgentReasoning(),
		)
	}
	if err := eventSink.Emit(protocol.ThreadStarted(threadID)); err != nil {
		return nil, err
	}
	if resumeContext != nil && resumeContext.ForkOnly {
		sessionPath, pathErr := r.sessionStore().Path(session.ThreadID(threadID))
		if pathErr != nil && !errors.Is(pathErr, session.ErrThreadNotFound) {
			return nil, pathErr
		}
		return &Result{ThreadID: threadID, SessionPath: sessionPath, Events: eventSink.Events()}, nil
	}
	for index, usage := range cfg.LegacyFeatureUsages() {
		notice := features.NoticeForLegacyFeatureUsage(usage)
		if err := eventSink.Emit(protocol.ItemCompleted(protocol.ErrorItem(fmt.Sprintf("item_%d", index), notice.Message()))); err != nil {
			return nil, err
		}
	}
	// Rust emits every session warning before `turn.started`: the config
	// diagnostics, then the synthetic-model warning, then the sandbox notice. The
	// TUI therefore still counts them inside its startup window (source
	// "Startup"), exactly like the Rust client.
	for _, warning := range config.NewConfigService(r.CodexHome).ConfigWarningsForCWD(requestCWD(req)) {
		streamCollector.Warning(warning)
	}
	// Rust Session::maybe_emit_model_warnings_for_turn: a model that resolved to
	// synthesized metadata warns at every turn start, so the TUI footer badge and
	// the f2 viewer both count it (the TUI dedupes repeats for the same slug).
	if warning, ok := fallbackModelMetadataWarning(modelID, modelInfo); ok {
		streamCollector.Warning(warning)
	}
	emitStartupBwrapWarning(req, permissionProfile, streamCollector)
	multiAgentTools, err := r.multiAgentToolsForRun(ctx, req, cfg, threadID, turnID, agent)
	if err != nil {
		kind := execInProcessErrorKind(err)
		_ = eventSink.Emit(protocol.ErrorEventWithKind(err.Error(), kind))
		_ = eventSink.Emit(protocol.TurnFailedWithKind(err.Error(), kind))
		return nil, err
	}
	defer closeExecMultiAgentTools(multiAgentTools)
	if interrupt := execSamplingInterrupt(req); interrupt != nil {
		interrupt.BindTurn(turnID)
		if scoped, ok := req.subagent.Controller.(*execAgentController); ok && scoped != nil {
			scoped.setActiveTurn(turnID)
		}
	}
	if req.OnTurnStarted != nil {
		req.OnTurnStarted(threadID, turnID)
	}
	turnStarted := protocol.TurnStarted()
	turnStarted.InternalTurnID = turnID
	if err := eventSink.Emit(turnStarted); err != nil {
		return nil, err
	}
	var admitUserItemOnce sync.Once
	notifyAdmittedUserItem := func() {
		if req.OnUserItemAdmitted == nil || strings.TrimSpace(req.AdmittedUserItemUUID) == "" {
			return
		}
		admitUserItemOnce.Do(func() {
			text := strings.TrimSpace(prompt)
			if text == "" {
				text = turnUserInputsSummary(requestInputs)
			}
			responseID := protocol.AdmittedUserInputItemID(req.AdmittedUserItemUUID)
			req.OnUserItemAdmitted(threadID, turnID, req.AdmittedUserItemUUID, responseID, strings.TrimSpace(req.ClientUserMessageID), text)
		})
	}
	compactedThisTurn := false
	turnContextOptions := execTurnContextOptions{
		ModelInfo:          modelInfo,
		ReasoningEffort:    reasoningEffort,
		PermissionProfile:  permissionProfile,
		CyberAccessProgram: cyberAccessProgram,
	}
	if err := r.persistSessionTaskStarted(req, threadID, turnID, prompt, requestInputs, resumeContext, cfg, modelID, providerID, serviceTier, reasoningEffort, effectiveReasoningSummary(cfg), stringConfigValue(cfg, "personality"), approvalPolicy, approvalsReviewer, turnContextOptions); err != nil {
		return nil, err
	}
	notifyAdmittedUserItem()
	if resumeContext != nil && resumeContext.Record != nil {
		var err error
		compactedThisTurn, err = r.compactResumeBeforeTurn(ctx, resumeContext, threadID, turnID, modelID, providerID, cyberAccessProgram, cfg, agent, eventSink, execSamplingInterrupt(req))
		if err != nil {
			_ = eventSink.Emit(protocol.ErrorEvent(err.Error()))
			_ = eventSink.Emit(protocol.TurnFailed(err.Error()))
			return nil, err
		}
	}
	if execSamplingInterrupt(req).Requested() {
		_ = r.persistInterruptedSession(threadID, turnID, context.Canceled, cfg.AgentInterruptMessageEnabled())
		return nil, context.Canceled
	}
	liveItems := r.openExecLiveThreadItems(req, threadID, turnID)
	if liveItems != nil {
		streamCollector.live = liveItems
		streamCollector.liveTurnID = turnID
		streamCollector.liveNow = r.now
		defer liveItems.Close()
	}
	if !req.Exec.Ephemeral {
		streamCollector.liveRecorder = newExecTurnItemRecorder(r, threadID, turnID, r.now())
		streamCollector.liveRecorder.setPlanMode(execRequestPlanMode(req))
	}
	runPrompt := prompt
	execPolicy := execPolicyForRun(r.CodexHome, cfg)
	approvedCommandPrefixes := execPolicy.AllowedPrefixes()
	if execModelIgnoresAllowPrefixRules(cfg, modelID) {
		approvedCommandPrefixes = nil
	}
	permissionPromptOptions := sandbox.PermissionPromptProfileOptions{
		ApprovalPolicy:                 approvalPolicy,
		ApprovalsReviewer:              approvalsReviewer,
		ApprovedCommandPrefixes:        approvedCommandPrefixes,
		ExecPermissionApprovalsEnabled: features.Enabled(cfg.FeatureSettings(), "exec_permission_approvals"),
		RequestPermissionsToolEnabled:  features.Enabled(cfg.FeatureSettings(), "request_permissions_tool"),
	}
	execStartupItems, err := execStartupInputItems(req, permissionProfile, permissionPromptOptions, r.now(), cfg.IncludeEnvironmentContextTime(), features.Enabled(cfg.FeatureSettings(), "utc_environment_date"))
	if err != nil {
		_ = eventSink.Emit(protocol.ErrorEvent(err.Error()))
		_ = eventSink.Emit(protocol.TurnFailed(err.Error()))
		return nil, err
	}
	execStartupItems = mergeExecContextInstructions(req, execStartupItems)
	historyInputItems := resumeInputItemsWithPolicy(resumeContext, execModelTruncationPolicy(&modelInfo))
	currentPrefixItems := append(append([]any(nil), execStartupItems...), req.AdditionalInputItems...)
	if modelInfo.UseResponsesLite {
		currentPrefixItems = append(currentPrefixItems, developerMessageInputItem(instructions))
	}
	// Request preparation splits the merged world-state message back into its
	// component developer fragments. Include the raw dynamic fragment identity
	// so a failed turn's split rollout item is recognized on the next turn.
	if item := developerMessageInputItem(execHostSkillsFragment(req)); item != nil {
		currentPrefixItems = append(currentPrefixItems, item)
	}
	if resumeContext != nil {
		// Rust #43795: a resumed session re-establishes the selected effort.
		r.setReasoningEffortPinState(threadID, reasoningoverride.Pin{})
	}
	// Rust #43110/#43795: decide the trusted configuration update before pinning
	// the request baseline so the sampling request keeps its pinned effort.
	overrideItems, requestReasoningEffort, reasoningEffortOverride := r.execReasoningEffortOverride(
		threadID, cfg, modelID, &modelInfo, providerID, reasoningEffort,
		append(append([]any(nil), execStartupItems...), historyInputItems...),
	)
	if len(overrideItems) > 0 {
		req.AdditionalInputItems = append(append([]any(nil), req.AdditionalInputItems...), overrideItems...)
	}
	usageHint := execMultiAgentV2UsageHint(req, multiAgentTools)
	modeHint := execMultiAgentV2ModeHint(requestReasoningEffort, &modelInfo, multiAgentTools)
	if usageHint != "" {
		currentPrefixItems = append(currentPrefixItems, developerMessageInputItem(usageHint))
	}
	if modeHint != "" {
		currentPrefixItems = append(currentPrefixItems, developerMessageInputItem("<multi_agent_mode>"+modeHint+"</multi_agent_mode>"))
	}
	historyInputItems = removeExecStartupDuplicates(currentPrefixItems, historyInputItems)
	if modelInfo.UseResponsesLite {
		historyInputItems = removeExecHistoricalToolDeclarations(historyInputItems)
		historyInputItems = removeExecDeveloperMessageText(historyInputItems, instructions)
	}
	inputItems := make([]any, 0, len(execStartupItems)+len(historyInputItems)+len(req.AdditionalInputItems)+1)
	// Additional tools define the current request prefix. Keep them ahead of
	// startup/history so Responses request preparation inserts the selected
	// model's base developer message at the front, matching Rust on resumed
	// turns as well as fresh turns.
	var postPromptInputItems []any
	for _, item := range req.AdditionalInputItems {
		if isExecConfigurationUpdateItem(item) {
			postPromptInputItems = append(postPromptInputItems, item)
			continue
		}
		inputItems = append(inputItems, item)
	}
	// Additional instructions are developer messages, not the base prompt.
	// Keeping them separate preserves the model's base instructions and matches
	// Rust's order: base, additional developer instructions, permissions,
	// environment context, then the user turn.
	inputItems = append(inputItems, execStartupItems...)
	inputItems = append(inputItems, historyInputItems...)
	// Configuration updates follow the accepted input in the request, matching
	// the app-server ordering.
	if strings.TrimSpace(prompt) != "" || len(requestInputs) > 0 {
		responseItemID := ""
		if req.AdmittedUserItemUUID != "" {
			responseItemID = protocol.AdmittedUserInputItemID(req.AdmittedUserItemUUID)
		}
		if item := userMessageInputItemFromTurnInputs(prompt, requestInputs, requestCWD(req), responseItemID); item != nil {
			inputItems = append(inputItems, item)
		}
		switch {
		case isLocalAgentRunner(agent):
			runPrompt = firstNonEmpty(prompt, turnUserInputsSummary(requestInputs))
		case len(requestInputs) > 0:
			// Structured input carries the admitted user item explicitly.
			runPrompt = ""
		case isResponsesAgentRunner(agent):
			// ResponsesAgentRunner would otherwise append an un-id'd prompt
			// message after the explicit admitted item.
			runPrompt = ""
		default:
			// Prompt-only fake/recording runners keep the legacy Prompt field.
			runPrompt = prompt
		}
	}
	mcpService, mcpTools, mcpConnectors := r.configuredMCPRuntimeForConfig(cfg, resolvedAuth)
	var webSearchOptions *turn.WebSearchOptions
	var imageGenerationOptions *turn.ImageGenerationOptions
	var hostedTools []any
	if req.Exec.Subcommand != "review" {
		webSearchInputItems := append([]any(nil), inputItems...)
		if current := model.UserMessageInputItem(runPrompt); current != nil && !execInputItemsContainAdmittedUserMessage(inputItems, req.AdmittedUserItemUUID) {
			webSearchInputItems = append(webSearchInputItems, current)
		}
		webSearchOptions, err = r.webSearchOptionsForRun(cfg, resolvedAuth, providerID, modelID, threadID, webSearchInputItems, req.Root.Shared.Search, permissionProfile)
		if err != nil {
			_ = eventSink.Emit(protocol.ErrorEvent(err.Error()))
			_ = eventSink.Emit(protocol.TurnFailed(err.Error()))
			return nil, err
		}
		imageGenerationOptions, err = r.imageGenerationOptionsForRun(cfg, resolvedAuth, providerID, modelID, threadID, inputItems)
		if err != nil {
			_ = eventSink.Emit(protocol.ErrorEvent(err.Error()))
			_ = eventSink.Emit(protocol.TurnFailed(err.Error()))
			return nil, err
		}
		hostedTools, err = r.hostedToolsForRun(cfg, resolvedAuth, providerID, modelID, req.Root.Shared.Search, permissionProfile, webSearchOptions, imageGenerationOptions)
		if err != nil {
			_ = eventSink.Emit(protocol.ErrorEvent(err.Error()))
			_ = eventSink.Emit(protocol.TurnFailed(err.Error()))
			return nil, err
		}
	}
	var mcpSearchOptions *mcp.SearchMCPOptions
	if req.Exec.Subcommand != "review" {
		mcpSearchOptions = r.searchMCPOptionsForRun(cfg, resolvedAuth, providerID, modelID, threadID, permissionProfile, req.Root.Shared.Search, req.Exec.Ephemeral)
	}
	subagentHeader, subagentKind := execReviewSubagentMetadata(req)
	if usageHint != "" {
		inputItems = insertExecDeveloperItemsBeforeUser(inputItems, developerMessageInputItem(usageHint))
	}
	if modeHint != "" {
		inputItems = insertExecDeveloperItemsBeforeUser(inputItems, developerMessageInputItem("<multi_agent_mode>"+modeHint+"</multi_agent_mode>"))
	}
	var workspaces map[string]codexapi.ClientWorkspaceMetadata
	if execThreadSource(req) != "thread_title" {
		workspaces = execWorkspaceMetadata(ctx, requestCWD(req))
	}
	agentWaitDefault, agentWaitMin, agentWaitMax, agentHideSpawnMetadata, agentExposeSpawnOverrides := execAgentWaitConfigFromTools(multiAgentTools)
	clientMetadata := turn.BuildResponsesClientMetadata(&turn.ResponsesClientMetadataOptions{
		InstallationID: installationID,
		SessionID:      execSessionID(req, threadID),
		ThreadID:       threadID,
		TurnID:         turnID,
		// Rust's conversation window identity is `{thread_id}:{window_number}`,
		// zero-based, so an exec thread starts in window 0.
		WindowID:                   turn.ConversationWindowID(threadID, 0),
		WindowNumber:               uint64Pointer(0),
		ContextWindowID:            protocol.NewContextWindowID().String(),
		RequestKind:                codexapi.ClientRequestTurn,
		AgentName:                  "/root",
		RootTurnID:                 turnID,
		SubagentHeader:             subagentHeader,
		SubagentKind:               subagentKind,
		ParentThreadID:             execParentThreadID(req),
		ThreadSource:               execThreadSource(req),
		TurnTrigger:                execTurnTrigger(req),
		Sandbox:                    sandbox.PlatformSandboxType().MetricTag(),
		SandboxMode:                sandboxPermissionProfile(permissionProfile).LegacySandboxPolicyLabel(requestCWD(req)),
		Model:                      modelID,
		ReasoningEffort:            reasoningEffort,
		AutoReviewEnabled:          boolPointer(approvalsReviewer == string(config.ApprovalsReviewerAutoReview)),
		NodeReplAutoReviewRequired: &nodeReplAutoReviewRequired,
		NodeReplDisabled:           &nodeReplDisabled,
		AnalyticsEnabled:           boolPointer(cfg.AnalyticsEnabled(true)),
		HistoryInitialization:      execHistoryInitialization(req),
		StartedAtMS:                turnStartedAt.UnixMilli(),
		Workspaces:                 workspaces,
		Extra:                      turn.MergeClientMetadata(cfg.ResponsesAPIClientMetadata(), req.ResponsesAPIClientMetadata),
		UseResponsesLite:           useResponsesLite,
	})
	originator := execAgentOriginator(req)
	if webSearchOptions != nil {
		webSearchOptions.Originator = originator
		webSearchOptions.TurnMetadata = clientMetadata[codexapi.ClientCodexTurnMetadataHeader]
	}
	// Rust's turn task starts its end-to-end timer here and records the turn's
	// session metrics when the task ends.
	runConfig := &agentRunConfig{
		Config:                            cfg,
		Prompt:                            runPrompt,
		InputItems:                        inputItems,
		PostPromptInputItems:              postPromptInputItems,
		Model:                             modelID,
		ToolMode:                          model.ResolveToolMode(modelInfo.ToolMode, cfg.FeatureSettings()),
		CodeModeHostEnabled:               features.Enabled(cfg.FeatureSettings(), "code_mode_host"),
		DisableCodeModeFallback:           cfg.DisableCodeModeInProcessFallback(),
		CodeModeDefaultExecYieldTime:      cfg.CodeModeDefaultExecYieldTime(),
		CodeModeShowCellOverhead:          cfg.CodeModeExperimentalShowCellOverhead(),
		DirectOnlyToolNamespaces:          cfg.CodeModeDirectOnlyToolNamespaces(),
		ExcludedToolNamespaces:            cfg.CodeModeExcludedToolNamespaces(),
		CodeModeOnlyStrictThirdPartyTools: cfg.CodeModeOnlyStrictThirdPartyTools(),
		ProviderID:                        providerID,
		CyberAccessProgram:                cyberAccessProgram,
		TaskKind:                          taskKind,
		ThreadID:                          threadID,
		SessionID:                         execSessionID(req, threadID),
		TurnID:                            turnID,
		Originator:                        originator,
		UserAgent:                         strings.TrimSpace(req.UserAgent),
		PreviousResponseID:                resumePreviousResponseID(resumeContext),
		ParallelToolCalls:                 parallelToolCalls,
		ReasoningEffort:                   requestReasoningEffort,
		ReasoningSummary:                  effectiveReasoningSummary(cfg),
		DropReasoningEffortUpdates:        !reasoningEffortOverride,
		ConcurrentReasoningSummaries:      concurrentReasoningSummaries,
		ModelVerbosity:                    modelVerbosity,
		IncludeTimingMetrics:              includeTimingMetrics,
		BetaFeaturesHeader:                betaFeaturesHeader,
		ItemIDsEnabled:                    itemIDsEnabled,
		PromptCacheKey:                    execPromptCacheKey(req, threadID),
		ServiceTier:                       serviceTier,
		Instructions:                      instructions,
		ClientMetadata:                    clientMetadata,
		OutputSchema:                      outputSchema,
		ApprovalPolicy:                    approvalPolicy,
		ExecPolicy:                        execPolicy,
		StreamEvents:                      streamCollector,
		ModelID:                           modelID,
		PermissionProfileID:               sandboxPermissionProfileID(permissionProfile),
		PermissionProfile:                 sandboxPermissionProfile(permissionProfile),
		MCPService:                        mcpService,
		MCPTools:                          mcpTools,
		MCPConnectors:                     mcpConnectors,
		AppsConfigValues:                  cfg.Values,
		PluginsConfigValues:               cfg.Values,
		WebSearch:                         webSearchOptions,
		MCPSearch:                         mcpSearchOptions,
		ImageGeneration:                   imageGenerationOptions,
		ViewImage:                         execViewImageOptions(requestCWD(req), &modelInfo, cfg.FeatureSettings()),
		HostedTools:                       hostedTools,
		DisableHostedImageGeneration:      req.Exec.Subcommand == "review" || !execAllowlistPermitsHostedTool(req.AllowedTools, turn.HostedImageGenerationToolType),
		ToolOutputTokenLimit:              cfg.ToolOutputTokenLimit(),
		UnifiedExecEnabled:                features.Enabled(cfg.FeatureSettings(), "unified_exec"),
		ExecPermissionApprovals:           features.Enabled(cfg.FeatureSettings(), "exec_permission_approvals"),
		AgentController:                   execAgentControllerFromTools(multiAgentTools),
		AgentExposure:                     execAgentExposureFromTools(multiAgentTools),
		AgentVersion:                      execAgentVersionFromTools(multiAgentTools),
		AgentNamespace:                    execAgentNamespaceFromTools(multiAgentTools),
		AgentUsageHintText:                execAgentUsageHintFromTools(multiAgentTools),
		AgentWaitDefault:                  agentWaitDefault,
		AgentWaitMin:                      agentWaitMin,
		AgentWaitMax:                      agentWaitMax,
		AgentWaitConfigured:               multiAgentTools != nil,
		AgentHideSpawnMetadata:            agentHideSpawnMetadata,
		AgentExposeSpawnModelOverrides:    agentExposeSpawnOverrides,
		AgentExposeSpawnServiceTier:       execAgentExposeServiceTierFromTools(multiAgentTools),
		AgentToolOverrides:                execAgentToolOverridesFromTools(multiAgentTools),
		AgentRoles:                        execAgentRolesFromTools(multiAgentTools),
		AgentDefaults:                     execAgentDefaultsFromTools(multiAgentTools),
		DisableWaitAgent:                  execAgentWaitDisabledFromTools(multiAgentTools),
		SteerMailbox:                      firstSteerMailbox(req.SteerMailbox, execAgentSteerMailboxFromTools(req, multiAgentTools)),
		OnSteerCommitted:                  req.OnSteerCommitted,
		SamplingFollowUp:                  r.execAutoCompactFallbackFollowUp(cfg, modelID),
		SamplingCompaction:                r.execMidTurnSamplingCompaction(cfg, modelID, providerID, cyberAccessProgram, agent, req, threadID, turnID, prompt, requestInputs, resumeContext, eventSink, execStartupItems, req.AdditionalInputItems, liveItems, streamCollector.liveRecorder),
	}
	var persistTurnOnce sync.Once
	var persistTurnErr error
	persistTurnInput := func(input []any) error {
		persistTurnOnce.Do(func() {
			var definitions []any
			var deferred map[string]string
			if runConfig.ToolRouter != nil {
				definitions = model.ResponsesToolsFromSpecs(runConfig.ToolRouter.ModelVisibleSpecs())
				deferred = runConfig.ToolRouter.DeferredToolNamespaces()
			}
			persistTurnErr = r.persistSessionTurnInput(req, threadID, turnID, prompt, requestInputs, resumeContext, modelID, providerID, serviceTier, requestReasoningEffort, effectiveReasoningSummary(cfg), stringConfigValue(cfg, "personality"), approvalPolicy, approvalsReviewer, turnContextOptions, execWorldStateOptions{
				Config:                 cfg,
				EnvironmentTime:        r.now(),
				Instructions:           instructions,
				ModelInfo:              modelInfo,
				PermissionProfile:      permissionProfile,
				PermissionOptions:      permissionPromptOptions,
				CollaborationMode:      req.CollaborationMode,
				MultiAgentUsageHint:    execMultiAgentV2UsageHint(req, multiAgentTools),
				MultiAgentModeHint:     execMultiAgentV2ModeHint(requestReasoningEffort, &modelInfo, multiAgentTools),
				HostSkills:             req.HostSkillsInstructions,
				PluginInstructions:     req.PluginInstructions,
				PluginCatalog:          req.PluginInstructionsCatalog,
				ToolDefinitions:        definitions,
				DeferredToolNamespaces: deferred,
			}, input)
			if persistTurnErr == nil && streamCollector.liveRecorder != nil {
				// The turn-start context, trusted configuration_update and user
				// items are durable before the first model request, so a long
				// turn or mid-turn compaction always sees the full prefix.
				itemMetadata := map[string]any(nil)
				if resumeContext != nil && resumeContext.Record != nil {
					itemMetadata = map[string]any{"resumed": true}
				}
				now := r.now().UTC()
				prefixItems := execLiveTurnPrefixSessionItems(turnID, prompt, requestInputs, resumeContext, req, input, now, itemMetadata)
				streamCollector.liveRecorder.record(prefixItems)
			}
		})
		return persistTurnErr
	}
	if _, ok := agent.(*model.ResponsesAgentRunner); ok {
		runConfig.OnInputPrepared = persistTurnInput
	} else if err := persistTurnInput(nil); err != nil {
		return nil, err
	}
	turnResult, err := r.runAgentTurn(ctx, req, agent, runConfig)
	if persistErr := persistTurnInput(nil); persistErr != nil && err == nil {
		err = persistErr
	}
	if err != nil {
		cancelled := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
		if cancelled {
			if turnResult != nil && turnResult.Response != nil {
				tokenUsage := execTokenUsageForResult(resumeContext, turnResult, modelID, cfg)
				_, _ = r.persistSessionResult(req, threadID, turnID, prompt, requestInputs, turnResult, resumeContext, tokenUsage, streamCollector, false)
			}
			_ = r.persistInterruptedSession(threadID, turnID, err, cfg.AgentInterruptMessageEnabled())
		} else {
			_ = r.persistFailedSession(threadID, turnID, err)
		}
		if execIsContextWindowExceeded(err) && resumeContext != nil && resumeContext.Record != nil {
			_ = r.persistExecContextWindowExceeded(resumeContext.Record)
		}
		r.emitTurnE2EDuration(turnStartedAt)
		if !cancelled {
			// Rust publishes the items of an accepted response before the turn
			// reports a post-accept failure, so a turn refused by an exhausted
			// rollout budget still surfaces its final message.
			if turnResult != nil && turnResult.Response != nil {
				if emitErr := emitCompletedResponseEvents(eventSink, turnResult); emitErr != nil {
					return nil, emitErr
				}
			}
		}
		_ = eventSink.flushRawTools()
		if !cancelled {
			kind := execInProcessErrorKind(err)
			_ = eventSink.Emit(protocol.ErrorEventWithKind(err.Error(), kind))
			_ = eventSink.Emit(protocol.TurnFailedWithKind(err.Error(), kind))
		}
		return nil, err
	}
	if err := eventSink.Err(); err != nil {
		return nil, err
	}
	if turnResult.SamplingInterrupted && turnResult.Response == nil {
		// The checkpoint is already durable; no post-compaction sample ran.
		_ = r.persistInterruptedSession(threadID, turnID, context.Canceled, cfg.AgentInterruptMessageEnabled())
		_ = eventSink.flushRawTools()
		return nil, context.Canceled
	}
	r.emitTurnMetrics(turnResult, threadID, modelID, false, runConfig.ToolRouter)
	r.emitTurnE2EDuration(turnStartedAt)
	lastMessage, hasLastMessage := finalMessageForRequest(req, turnResult)
	tokenUsage := execTokenUsageForResult(resumeContext, turnResult, modelID, cfg)
	sessionPath, err := r.persistSession(req, threadID, turnID, prompt, requestInputs, turnResult, resumeContext, tokenUsage, streamCollector)
	if err != nil {
		return nil, err
	}
	if liveItems != nil {
		liveItems.Close()
	}

	if turnResult.SamplingInterrupted {
		_ = r.persistInterruptedSession(threadID, turnID, context.Canceled, cfg.AgentInterruptMessageEnabled())
		_ = eventSink.flushRawTools()
		return nil, context.Canceled
	}
	if req.Exec.LastMessageFile != "" {
		if boundLastMessage != nil {
			writeBoundLastMessageFile(stderr, boundLastMessage, req.Exec.LastMessageFile, lastMessage, hasLastMessage)
		} else {
			writeLastMessageFile(stderr, req.Exec.LastMessageFile, lastMessage, hasLastMessage)
		}
	}

	if err := emitFinalEventsFromAgentResult(eventSink, turnResult, compactedThisTurn); err != nil {
		return nil, err
	}
	events := eventSink.Events()
	if !req.Exec.JSON {
		if stderr != nil {
			if total := blendedHumanTokenTotal(agentUsageForResult(turnResult)); total > 0 {
				fmt.Fprintf(stderr, "tokens used\n%s\n", formatIntWithSeparators(total))
			}
		}
		if hasLastMessage {
			label := "codex"
			rendered := false
			if human := eventSink.human; human != nil {
				label = human.style(ansiItalic+ansiMagenta, "codex")
				rendered = human.agentMessageRendered && human.lastAgentMessage == lastMessage
			}
			if err := writeHumanFinalMessage(stdout, stderr, lastMessage, rendered, label); err != nil {
				return nil, err
			}
		}
	}

	return &Result{
		ThreadID:    threadID,
		TurnID:      turnID,
		SessionPath: sessionPath,
		LastMessage: lastMessage,
		Prompt:      prompt,
		Events:      events,
		TokenUsage:  tokenUsage,
	}, nil
}

// removeExecStartupDuplicates keeps the current turn's startup context and
// removes byte-equivalent copies replayed from durable history. A failed first
// turn still persists its startup response items, so the next turn must not
// send the same developer/environment prefix twice. Changed context remains in
// history because only exact canonical JSON matches are removed.
func removeExecStartupDuplicates(startupItems []any, historyItems []any) []any {
	if len(startupItems) == 0 || len(historyItems) == 0 {
		return historyItems
	}
	seen := make(map[string]int, len(startupItems))
	for _, item := range startupItems {
		if key := execInputItemIdentity(item); key != "" {
			seen[key]++
		}
	}
	out := make([]any, 0, len(historyItems))
	for _, item := range historyItems {
		key := execInputItemIdentity(item)
		if key != "" && seen[key] > 0 {
			seen[key]--
			continue
		}
		out = append(out, item)
	}
	return out
}

func removeExecHistoricalToolDeclarations(items []any) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		encoded, err := json.Marshal(item)
		if err == nil {
			var object map[string]any
			if json.Unmarshal(encoded, &object) == nil && execStringFromAny(object["type"]) == "additional_tools" {
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

func removeExecDeveloperMessageText(items []any, text string) []any {
	want := strings.TrimSpace(text)
	if want == "" {
		return items
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		encoded, err := json.Marshal(item)
		var object map[string]any
		if err == nil && json.Unmarshal(encoded, &object) == nil {
			if execStringFromAny(object["type"]) == "message" && execStringFromAny(object["role"]) == "developer" && strings.TrimSpace(execTextFromInputItemContent(object["content"])) == want {
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

func execInputItemIdentity(item any) string {
	encoded, err := json.Marshal(item)
	if err != nil || len(encoded) == 0 || string(encoded) == "null" {
		return ""
	}
	var normalized any
	if err := json.Unmarshal(encoded, &normalized); err != nil {
		return ""
	}
	// Response-item IDs are regenerated when the current world-state prefix is
	// rebuilt. They identify the same logical item for protocol bookkeeping, so
	// compare the model-visible payload rather than the transient top-level ID.
	if object, ok := normalized.(map[string]any); ok {
		delete(object, "id")
		normalizeExecStartupIdentity(object)
	}
	encoded, err = json.Marshal(normalized)
	if err != nil || len(encoded) == 0 || string(encoded) == "null" {
		return ""
	}
	return string(encoded)
}

func normalizeExecStartupIdentity(object map[string]any) {
	if object == nil || execStringFromAny(object["type"]) != "message" || execStringFromAny(object["role"]) != "developer" {
		return
	}
	// These fields annotate retention/content classification inside the harness;
	// provider request preparation strips them from the model-visible message.
	delete(object, "metadata")
	delete(object, "internal_chat_message_metadata_passthrough")
	content, ok := object["content"].([]any)
	if !ok || len(content) != 1 {
		return
	}
	part, ok := content[0].(map[string]any)
	if !ok {
		return
	}
	text, _ := part["text"].(string)
	if marker := strings.Index(text, "<tools>\nDeferred tool namespaces:"); marker >= 0 && strings.HasSuffix(strings.TrimSpace(text), "</tools>") {
		part["text"] = strings.TrimSpace(text[:marker])
	}
}

func execHostSkillsFragment(req *Request) string {
	if req == nil {
		return ""
	}
	if body := req.HostSkillsInstructions; strings.TrimSpace(body) != "" {
		return prompt.SkillsInstructionsOpenTag + body + prompt.SkillsInstructionsCloseTag
	}
	return req.AdditionalInstructions
}

func validateExecWorkingDirectory(cwd string) error {
	info, err := os.Stat(cwd)
	if err != nil {
		return fmt.Errorf("working directory %q is invalid: %w", cwd, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("working directory %q is not a directory", cwd)
	}
	return nil
}

func validateExecCyberAccessProgram(req *Request) error {
	if req == nil {
		return nil
	}
	program := strings.TrimSpace(req.Exec.CyberAccessProgram)
	if program == "" {
		return nil
	}
	switch model.CyberAccessProgram(program) {
	case model.CyberAccessProgramStandard, model.CyberAccessProgramDaybreakBlue, model.CyberAccessProgramDaybreakRed:
	default:
		return errors.New("--cyber-access-program must be one of standard, daybreak_blue, daybreak_red")
	}
	if req.Exec.Subcommand == "review" {
		return errors.New("--cyber-access-program is not supported with `codex exec review`")
	}
	if execForkOnlyRequest(req) {
		return errors.New("Forking with --cyber-access-program requires a prompt")
	}
	return nil
}

func execCyberAccessProgramForTurn(program string, providerID string) string {
	program = strings.TrimSpace(program)
	if providerID != model.OpenAIProviderID {
		return ""
	}
	switch model.CyberAccessProgram(program) {
	case model.CyberAccessProgramStandard, model.CyberAccessProgramDaybreakBlue, model.CyberAccessProgramDaybreakRed:
		return program
	default:
		return ""
	}
}

// execDaybreakProgramForTurn mirrors Rust `exec::daybreak::program_for_turn`
// (#49856/#53717): with the CLI Daybreak feature on and no explicit program,
// the turn selects the catalog-advertised Daybreak program when the preference
// is on and the advertised standard program when it is off. A Git-style account
// lookup failure, an empty program list, or a model absent from the catalog
// keeps the server's automatic treatment. An account that cannot use Daybreak
// still fails when the preference is explicitly on.
func execDaybreakProgramForTurn(cfg *config.Config, resolvedAuth *auth.ResolvedAuth, agent model.AgentRunner, providerID string, modelID string) (string, error) {
	daybreakEnabled := cfg != nil && cfg.DaybreakEnabled()
	if providerID != model.OpenAIProviderID {
		if daybreakEnabled {
			return "", errors.New("Daybreak requires the OpenAI model provider")
		}
		return "", nil
	}
	var snapshot *auth.AuthDotJSON
	if resolvedAuth != nil {
		snapshot = &resolvedAuth.Auth
	}
	chatGPT := model.AuthHasChatGPTAccount(snapshot)
	apiKey := model.AuthIsAPIKey(snapshot)
	if daybreakEnabled && !chatGPT && !apiKey {
		return "", errors.New("Daybreak requires a signed-in ChatGPT account or an OpenAI API key")
	}
	programs := execModelCyberPrograms(agent, modelID)
	if len(programs) == 0 {
		// Missing or empty discovery metadata preserves the server's automatic
		// treatment.
		return "", nil
	}
	if daybreakEnabled {
		if program := execDaybreakProgram(programs); program != "" {
			return program, nil
		}
		return "", fmt.Errorf("Daybreak is unavailable for model %s; turn it off or choose a compatible model", modelID)
	}
	eligible := chatGPT || (apiKey && features.Enabled(cfg.FeatureSettings(), "api_key_cyber_access_programs"))
	if !eligible || !execHasStandardProgram(programs) {
		return "", nil
	}
	return string(model.CyberAccessProgramStandard), nil
}

// execModelCyberPrograms returns the catalog-advertised cyber programs for one
// model, using the same manager the run's agent uses so an online catalog is
// consulted when available.
func execModelCyberPrograms(agent model.AgentRunner, modelID string) []string {
	manager := execModelsManagerForAgent(agent)
	if manager == nil {
		return nil
	}
	info := manager.GetModelInfo(strings.TrimSpace(modelID), nil)
	if info.AvailableAccessPrograms == nil || len(info.AvailableAccessPrograms.Cyber) == 0 {
		return nil
	}
	programs := make([]string, 0, len(info.AvailableAccessPrograms.Cyber))
	for _, program := range info.AvailableAccessPrograms.Cyber {
		programs = append(programs, string(program))
	}
	return programs
}

// execDaybreakProgram prefers Daybreak Blue over Daybreak Red, matching Rust
// `ModelAccessPrograms::daybreak`.
func execDaybreakProgram(programs []string) string {
	for _, want := range []model.CyberAccessProgram{model.CyberAccessProgramDaybreakBlue, model.CyberAccessProgramDaybreakRed} {
		for _, program := range programs {
			if model.CyberAccessProgram(strings.TrimSpace(program)) == want {
				return string(want)
			}
		}
	}
	return ""
}

func execHasStandardProgram(programs []string) bool {
	for _, program := range programs {
		if model.CyberAccessProgram(strings.TrimSpace(program)) == model.CyberAccessProgramStandard {
			return true
		}
	}
	return false
}

// rejectRemoteWorktreeDefault mirrors Rust's exec bootstrap: when
// CODEX_HOME/environments.toml (or the CODEX_EXEC_SERVER_URL fallback) selects a
// remote default environment, --worktree fails before any checkout is
// allocated (#42652).
func (r *Runner) rejectRemoteWorktreeDefault(req *Request) error {
	if r == nil || req == nil || !req.Exec.Shared.Worktree {
		return nil
	}
	snapshot, err := execserver.PrepareEnvironmentProviderFromCodexHome(r.CodexHome)
	if err != nil {
		return err
	}
	if snapshot.DefaultEnvironmentIsRemote() {
		return errors.New("--worktree requires local execution")
	}
	return nil
}

// validateExecWorktreeRequest enforces the CLI restrictions for the
// experimental managed-worktree flag before any worktree is allocated
// (Rust #42652).
func validateExecWorktreeRequest(req *Request) error {
	if req == nil || !req.Exec.Shared.Worktree {
		return nil
	}
	if strings.TrimSpace(req.Root.Remote) != "" {
		return errors.New("--worktree requires local execution")
	}
	if req.Exec.IgnoreUserConfig {
		return errors.New("--worktree cannot be combined with --ignore-user-config")
	}
	if req.Exec.Ephemeral {
		return errors.New("--worktree cannot be combined with --ephemeral")
	}
	switch req.Exec.Subcommand {
	case "":
		return nil
	case "fork":
		return nil
	case "resume":
		return errors.New("--worktree cannot resume an existing session; use codex exec fork --worktree")
	case "review":
		return errors.New("--worktree is not supported for code review")
	default:
		return errors.New("--worktree is not supported for this exec subcommand")
	}
}

func execReviewSubagentMetadata(req *Request) (string, string) {
	if req != nil && req.subagent != nil {
		return codexapi.ClientSubagentMetadataFromSource(execSessionSource(req))
	}
	if req != nil && req.Exec.Subcommand == "review" {
		return string(model.AgentTaskReview), string(model.AgentTaskReview)
	}
	return "", ""
}

type agentRunConfig struct {
	Config          *config.Config
	Prompt          string
	Instructions    string
	OnInputPrepared func(input []any) error
	InputItems      []any
	// ToolRouter is the per-run tool router the turn dispatches through. It is
	// filled while the turn runs, so the turn's metrics can read each MCP call's
	// connector metadata after the fact (Router.MCPConnectorInfo).
	ToolRouter *tool.Router
	// PostPromptInputItems are appended after the prompt's user message for the
	// first sampling request (Rust #43110 trusted configuration updates).
	PostPromptInputItems []any
	// DropReasoningEffortUpdates removes saved configuration_update items from
	// the request copy when overrides are unsupported (Rust #46530).
	DropReasoningEffortUpdates        bool
	Model                             string
	ToolMode                          string
	CodeModeHostEnabled               bool
	DisableCodeModeFallback           bool
	CodeModeDefaultExecYieldTime      time.Duration
	CodeModeShowCellOverhead          bool
	DirectOnlyToolNamespaces          []string
	ExcludedToolNamespaces            []string
	CodeModeOnlyStrictThirdPartyTools bool
	CodeModeProvider                  tool.CodeModeRemoteProvider
	CodeModeRuntime                   *tool.CodeModeRuntime
	ProviderID                        string
	CyberAccessProgram                string
	TaskKind                          model.AgentTaskKind
	ThreadID                          string
	SessionID                         string
	TurnID                            string
	Originator                        string
	UserAgent                         string
	PreviousResponseID                string
	ParallelToolCalls                 bool
	ReasoningEffort                   string
	ReasoningSummary                  string
	ConcurrentReasoningSummaries      bool
	ModelVerbosity                    string
	IncludeTimingMetrics              bool
	BetaFeaturesHeader                string
	ItemIDsEnabled                    bool
	PromptCacheKey                    string
	ServiceTier                       string
	ClientMetadata                    map[string]string
	OutputSchema                      any
	ApprovalPolicy                    sandbox.AskForApproval
	ExecPolicy                        *execpolicy.Policy
	StreamEvents                      *execStreamEventCollector
	// ModelID lets the live response recorder emit token_count with the turn's
	// model and effective context window (Config is already on this struct).
	ModelID                        string
	PermissionProfileID            string
	PermissionProfile              *sandbox.PermissionProfile
	MCPService                     *mcp.MCPService
	MCPTools                       []mcp.RuntimeToolInfo
	MCPConnectors                  []mcp.RuntimeConnector
	AppsConfigValues               map[string]any
	PluginsConfigValues            map[string]any
	WebSearch                      *turn.WebSearchOptions
	MCPSearch                      *mcp.SearchMCPOptions
	ImageGeneration                *turn.ImageGenerationOptions
	ViewImage                      *tool.ViewImageOptions
	HostedTools                    []any
	DisableHostedImageGeneration   bool
	ToolOutputTokenLimit           *int
	UnifiedExecEnabled             bool
	ExecPermissionApprovals        bool
	AgentController                multiagent.ToolController
	AgentExposure                  tool.Exposure
	AgentVersion                   multiagent.MultiAgentVersion
	AgentNamespace                 string
	AgentUsageHintText             *string
	AgentWaitDefault               time.Duration
	AgentWaitMin                   time.Duration
	AgentWaitMax                   time.Duration
	AgentWaitConfigured            bool
	AgentHideSpawnMetadata         bool
	AgentExposeSpawnModelOverrides bool
	// AgentExposeSpawnServiceTier exposes the optional `service_tier` spawn
	// argument (Rust #63376).
	AgentExposeSpawnServiceTier bool
	// AgentToolOverrides carries the model catalog's per-tool Multi-Agent V2
	// overrides (Rust #46505).
	AgentToolOverrides map[string]multiagent.MultiAgentToolOverride
	AgentRoles         map[string]multiagent.RoleConfig
	AgentDefaults      multiagent.SpawnDefaults
	DisableWaitAgent   bool
	SteerMailbox       *turn.SteerMailbox
	OnSteerCommitted   func(count int)
	SamplingFollowUp   turn.SamplingFollowUp
	SamplingCompaction turn.SamplingCompaction
}

func firstSteerMailbox(values ...*turn.SteerMailbox) *turn.SteerMailbox {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

// execTurnItemRecorder persists completed exec turn items at the same boundary
// as Rust's Session::record_conversation_items. A model response item, a
// dispatchable tool call, and its completed output reach the durable session
// store and rollout before the turn ends. The final projection then appends
// only missing start/fallback items and the per-response usage records.
type execTurnItemRecorder struct {
	runner  *Runner
	thread  string
	turnID  string
	started time.Time

	// planMode mirrors Rust ModeKind::Plan for completed assistant messages.
	planMode bool

	mu        sync.Mutex
	persisted map[string]int
	// pending holds items accepted by the immediate recorder whose rollout
	// append has not succeeded yet. The store may already contain them.
	pending []session.Item
	// responseByCallID maps a dispatched tool call back to the response that
	// emitted it, so live tool call/output/nested items carry the same response
	// metadata and rollout grouping as the final turn projection.
	responseByCallID map[string]map[string]any

	usageMu sync.Mutex
	// usageInitialized records whether the thread usage baseline was captured
	// from the store. turnUsage accumulates each observed response, and
	// pendingTokenCount is flushed at the next continued-sampling boundary.
	usageInitialized  bool
	threadBaseUsage   protocol.Usage
	turnUsage         protocol.Usage
	modelID           string
	contextWindow     *int64
	reasoningIncluded *bool
	pendingTokenCount bool
	lastRateLimits    map[string]any
	lastResponseUsage protocol.Usage
}

func newExecTurnItemRecorder(runner *Runner, threadID string, turnID string, startedAt time.Time) *execTurnItemRecorder {
	if runner == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil
	}
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	return &execTurnItemRecorder{
		runner:           runner,
		thread:           strings.TrimSpace(threadID),
		turnID:           strings.TrimSpace(turnID),
		started:          startedAt.UTC(),
		persisted:        map[string]int{},
		responseByCallID: map[string]map[string]any{},
	}
}

func (rec *execTurnItemRecorder) setPlanMode(planMode bool) {
	if rec == nil {
		return
	}
	rec.mu.Lock()
	rec.planMode = planMode
	rec.mu.Unlock()
}

func (rec *execTurnItemRecorder) record(items []session.Item) {
	if rec == nil || rec.runner == nil || len(items) == 0 {
		return
	}
	clean := cloneExecSessionItems(items)
	for i := range clean {
		if clean[i].CreatedAt.IsZero() {
			clean[i].CreatedAt = rec.started
		}
		if clean[i].Metadata == nil {
			clean[i].Metadata = map[string]any{}
		}
		if _, ok := clean[i].Metadata["turnId"]; !ok {
			clean[i].Metadata["turnId"] = rec.turnID
		}
	}

	// Keep one lock order with finalization: always acquire the runner's
	// persistence lock before the recorder lock. Finalization holds
	// execPersistMu while calling recorder helpers, so the reverse order would
	// deadlock a concurrent completion callback.
	rec.runner.execPersistMu.Lock()
	defer rec.runner.execPersistMu.Unlock()
	rec.mu.Lock()
	defer rec.mu.Unlock()

	missing := rec.missingLocked(clean)
	if len(missing) == 0 {
		return
	}
	// If a previous rollout write failed, do not commit later items ahead of
	// the pending ones. Retry pending first; if it still fails, keep the new
	// items queued behind it.
	if len(rec.pending) > 0 {
		if err := rec.flushLocked(); err != nil {
			slog.Warn("failed to persist live exec turn items", "thread_id", rec.thread, "turn_id", rec.turnID, "error", err)
			return
		}
		if len(rec.pending) > 0 {
			rec.pending = append(rec.pending, cloneExecSessionItems(missing)...)
			return
		}
	}
	rec.pending = append(rec.pending, cloneExecSessionItems(missing)...)
	if err := rec.flushLocked(); err != nil {
		slog.Warn("failed to persist live exec turn items", "thread_id", rec.thread, "turn_id", rec.turnID, "item_count", len(missing), "error", err)
	}
}

// missingLocked checks both the durable record (which already includes
// turn-start input and any external append) and the recorder's own identities.
// The latter preserves the turn-local boundary across a mid-turn compaction
// replacement.
func (rec *execTurnItemRecorder) missingLocked(candidates []session.Item) []session.Item {
	seen := make(map[string]int, len(rec.persisted))
	if record, err := rec.runner.sessionStore().Read(session.ThreadID(rec.thread), true, true); err == nil && record != nil {
		for i := range record.Items {
			seen[execSessionItemIdentity(&record.Items[i])]++
		}
	}
	for identity, count := range rec.persisted {
		seen[identity] += count
	}
	missing := make([]session.Item, 0, len(candidates))
	for i := range candidates {
		key := execSessionItemIdentity(&candidates[i])
		if seen[key] > 0 {
			seen[key]--
			continue
		}
		missing = append(missing, candidates[i])
	}
	return missing
}

// flushLocked commits pending items to the store and immediate rollout. It
// runs under execPersistMu and is also used by persistSessionResult so the
// final start/fallback items and per-response usage keep their order.
func (rec *execTurnItemRecorder) flushLocked() error {
	if rec == nil || rec.runner == nil || len(rec.pending) == 0 {
		return nil
	}
	items := cloneExecSessionItems(rec.pending)
	store := rec.runner.sessionStore()
	record, err := store.Read(session.ThreadID(rec.thread), true, true)
	if err != nil {
		return err
	}
	delta := execMissingSessionItems(record.Items, items)
	if len(delta) > 0 {
		record.Items = append(record.Items, delta...)
		now := delta[len(delta)-1].CreatedAt
		if now.IsZero() {
			now = rec.started
		}
		record.UpdatedAt = now
		record.RecencyAt = now
		if err := store.Save(record); err != nil {
			return err
		}
		rec.recordPersistedLocked(delta)
	}
	now := items[len(items)-1].CreatedAt
	if now.IsZero() {
		now = rec.started
	}
	if err := rec.runner.withExecRolloutRecorder(record, now, func(recorder *rollout.Recorder) error {
		return rollout.AppendSessionItems(recorder, items, now)
	}); err != nil {
		slog.Warn("failed to persist live exec turn items to rollout", "thread_id", rec.thread, "turn_id", rec.turnID, "item_count", len(items), "error", err)
		return nil
	}
	rec.pending = nil
	return nil
}

func (rec *execTurnItemRecorder) recordPersistedLocked(items []session.Item) {
	if rec.persisted == nil {
		rec.persisted = map[string]int{}
	}
	for i := range items {
		rec.persisted[execSessionItemIdentity(&items[i])]++
	}
}

// flush drains any deferred items under both the recorder and runner locks.
func (rec *execTurnItemRecorder) flush() {
	if rec == nil || rec.runner == nil {
		return
	}
	rec.runner.execPersistMu.Lock()
	defer rec.runner.execPersistMu.Unlock()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if err := rec.flushLocked(); err != nil {
		slog.Warn("failed to persist live exec turn items", "thread_id", rec.thread, "turn_id", rec.turnID, "error", err)
	}
}

// flushUnderRunnerLock drains pending items when the caller already owns
// execPersistMu.
func (rec *execTurnItemRecorder) flushUnderRunnerLock() {
	if rec == nil || rec.runner == nil {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if err := rec.flushLocked(); err != nil {
		slog.Warn("failed to persist live exec turn items", "thread_id", rec.thread, "turn_id", rec.turnID, "error", err)
	}
}

// reset forgets turn-local identities after a compaction replacement so the
// next live item is appended even when its content resembles a pre-compaction
// item. The replacement already incorporates every pre-compaction item, so
// deferred rollout writes from that boundary must not be appended afterward.
// The deferred token_count is intentionally kept: Rust emits it for the
// response that triggered compaction once that response's boundary resolves,
// and clearing it here dropped the pre-compaction progress event.
func (rec *execTurnItemRecorder) reset() {
	if rec == nil {
		return
	}
	rec.mu.Lock()
	rec.persisted = map[string]int{}
	rec.pending = nil
	rec.responseByCallID = map[string]map[string]any{}
	rec.mu.Unlock()
}

// responseMetadataForCallID returns the response metadata captured when the
// completed model response emitted callID. The returned map is cloned so a
// caller cannot mutate the recorder's mapping.
// initUsageLocked captures the record metadata needed for a per-response
// TokenUsageRecord. The thread baseline starts from the usage stored before the
// turn (or, like Rust's state recomputation, from the following response once
// its usage is added).
func (rec *execTurnItemRecorder) initUsageLocked(record *session.Record) {
	if rec.usageInitialized {
		return
	}
	rec.usageInitialized = true
	if record != nil {
		rec.threadBaseUsage = execStoredTokenUsage(record.Metadata.Extra).Total
	}
}

// recordCompletedResponse persists Rust's per-response TokenUsageRecord
// immediately after all completed items of a response have been recorded,
// matching record_observed_response_completed -> record_response_token_usage.
func (rec *execTurnItemRecorder) recordCompletedResponse(response *model.AgentResponse, ctx turn.CompletedResponseItemContext, modelID string, cfg *config.Config) {
	if rec == nil || rec.runner == nil || response == nil {
		return
	}
	usage := protocolUsageFromAgentUsage(response.Usage)
	rec.runner.execPersistMu.Lock()
	defer rec.runner.execPersistMu.Unlock()
	store := rec.runner.sessionStore()
	record, err := store.Read(session.ThreadID(rec.thread), true, true)
	if err != nil || record == nil {
		slog.Warn("failed to read session before recording response usage", "thread_id", rec.thread, "turn_id", rec.turnID, "error", err)
		return
	}
	rec.usageMu.Lock()
	rec.initUsageLocked(record)
	addProtocolUsage(&rec.turnUsage, usage)
	threadAtResponse := rec.threadBaseUsage
	if threadAtResponse.TotalTokens == 0 {
		// A missing baseline starts the thread total at this turn's cumulative
		// responses, so the first response's thread usage equals its own usage.
		threadAtResponse = rec.turnUsage
	} else {
		addProtocolUsage(&threadAtResponse, rec.turnUsage)
	}
	if strings.TrimSpace(modelID) != "" {
		rec.modelID = strings.TrimSpace(modelID)
	}
	if model := strings.TrimSpace(response.Model); model != "" {
		rec.modelID = model
	}
	rec.contextWindow = effectiveExecModelContextWindow(rec.modelID, cfg)
	if response.ReasoningIncluded != nil {
		value := *response.ReasoningIncluded
		rec.reasoningIncluded = &value
	}
	if len(response.RateLimits) > 0 {
		rec.lastRateLimits = execResponseRateLimitSnapshot(response)
	}
	rec.pendingTokenCount = true
	rec.lastResponseUsage = usage
	turnUsage := rec.turnUsage
	rec.usageMu.Unlock()

	now := rec.runner.now().UTC()
	usageRecord := execTokenUsageRecord(record, rec.turnID, strings.TrimSpace(response.ResponseID), response.Model, usage, turnUsage, threadAtResponse)
	if strings.TrimSpace(response.Model) == "" {
		usageRecord.Model = rollout.TokenUsageModel(rec.modelID, record.Metadata.Model)
	}
	if err := rec.runner.withExecRolloutRecorder(record, now, func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenUsageRecord(usageRecord, now)
	}); err != nil {
		slog.Warn("failed to persist live exec token usage record", "thread_id", rec.thread, "turn_id", rec.turnID, "response_id", response.ResponseID, "error", err)
	}
}

// flushTokenCount emits Rust's deferred token_count event after a completed
// response's pending tools resolve and before the next sampling request.
func (rec *execTurnItemRecorder) flushTokenCount() {
	if rec == nil || rec.runner == nil {
		return
	}
	rec.runner.execPersistMu.Lock()
	defer rec.runner.execPersistMu.Unlock()
	rec.flushTokenCountUnderRunnerLock()
}

// flushTokenCountUnderRunnerLock is the variant for a caller that already owns
// execPersistMu (for example persistSessionResult before turn_complete).
func (rec *execTurnItemRecorder) flushTokenCountUnderRunnerLock() {
	if rec == nil || rec.runner == nil {
		return
	}
	rec.usageMu.Lock()
	if !rec.pendingTokenCount {
		rec.usageMu.Unlock()
		return
	}
	rec.pendingTokenCount = false
	modelID := rec.modelID
	window := rec.contextWindow
	reasoningIncluded := rec.reasoningIncluded
	lastUsage := rec.lastResponseUsage
	threadAtResponse := rec.threadBaseUsage
	if threadAtResponse.TotalTokens == 0 {
		threadAtResponse = rec.turnUsage
	} else {
		addProtocolUsage(&threadAtResponse, rec.turnUsage)
	}
	rateLimits := cloneExecAnyMap(rec.lastRateLimits)
	rec.usageMu.Unlock()

	record, err := rec.runner.sessionStore().Read(session.ThreadID(rec.thread), true, true)
	if err != nil || record == nil {
		return
	}
	now := rec.runner.now().UTC()
	info := execTokenCountInfoForModel(record.Metadata.Model, modelID, reasoningIncluded, lastUsage, threadAtResponse, window)
	if err := rec.runner.withExecRolloutRecorder(record, now, func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenCount(info, rateLimits, now)
	}); err != nil {
		slog.Warn("failed to persist live exec token count", "thread_id", rec.thread, "turn_id", rec.turnID, "error", err)
	}
}

func (rec *execTurnItemRecorder) responseMetadataForCallID(callID string) map[string]any {
	if rec == nil || strings.TrimSpace(callID) == "" {
		return nil
	}
	rec.mu.Lock()
	metadata := rec.responseByCallID[strings.TrimSpace(callID)]
	rec.mu.Unlock()
	return cloneExecAnyMap(metadata)
}

func (rec *execTurnItemRecorder) rememberResponseCallIDs(response *model.AgentResponse, metadata map[string]any) {
	if rec == nil || response == nil || len(metadata) == 0 {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.responseByCallID == nil {
		rec.responseByCallID = map[string]map[string]any{}
	}
	for i := range response.Items {
		callID := strings.TrimSpace(response.Items[i].CallID)
		if callID == "" {
			continue
		}
		rec.responseByCallID[callID] = cloneExecAnyMap(metadata)
	}
}

func (rec *execTurnItemRecorder) takeMissing(recordItems []session.Item, candidates []session.Item) []session.Item {
	if rec == nil {
		return execMissingSessionItems(recordItems, candidates)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	seen := make(map[string]int, len(recordItems)+len(rec.persisted))
	for i := range recordItems {
		seen[execSessionItemIdentity(&recordItems[i])]++
	}
	for identity, count := range rec.persisted {
		seen[identity] += count
	}
	missing := make([]session.Item, 0, len(candidates))
	for i := range candidates {
		key := execSessionItemIdentity(&candidates[i])
		if seen[key] > 0 {
			seen[key]--
			continue
		}
		missing = append(missing, candidates[i])
	}
	return missing
}

// recordToolCall persists a dispatchable tool call at the same boundary as
// Rust's session recorder: before pre-tool hooks and handler execution.
func (rec *execTurnItemRecorder) recordToolCall(execution *turn.ToolExecutionResult, createdAt time.Time) {
	if rec == nil || rec.runner == nil || execution == nil || execution.Invocation == nil {
		return
	}
	metadata := rec.responseMetadataForCallID(execution.Invocation.CallID)
	suffix := strings.TrimPrefix(rec.turnID, "turn-")
	item, ok := sessionItemForToolCall(rec.turnID, suffix, execution, createdAt, metadata)
	if !ok {
		return
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = createdAt
	}
	applyExecResponseIdentity(&item, metadata)
	rec.record([]session.Item{item})
}

// recordToolCompleted persists the tool output after the handler returns. The
// call may already have been recorded by recordToolCall, so identity-based
// dedupe keeps both paths from duplicating it.
func (rec *execTurnItemRecorder) recordToolCompleted(execution *turn.ToolExecutionResult) {
	if rec == nil || rec.runner == nil || execution == nil || execution.Invocation == nil {
		return
	}
	createdAt := execution.FinishedAt
	if createdAt.IsZero() {
		createdAt = rec.started
	}
	metadata := rec.responseMetadataForCallID(execution.Invocation.CallID)
	// Code Mode nested tools carry the outer cell's call ID in their context.
	// Their response metadata must follow the outer exchange so the nested
	// commandExecution and outer output stay in the same rollout group.
	if len(metadata) == 0 && execution.Invocation.Context != nil {
		outerCallID := execStringFromAny(execution.Invocation.Context[tool.CodeModeOutputCallIDContextKey])
		metadata = rec.responseMetadataForCallID(outerCallID)
	}
	suffix := strings.TrimPrefix(rec.turnID, "turn-")
	items := sessionItemsForToolExecution(rec.turnID, suffix, execution, createdAt, metadata)
	for i := range items {
		applyExecResponseIdentity(&items[i], metadata)
	}
	rec.record(items)
}

// recordCompletedResponseItem persists every completed model response item at
// the same boundary as Rust's record_completed_response_item. Tool calls are
// persisted here first, so the response item and its TokenUsageRecord keep the
// model's order; dispatch/enrichment later backfills metadata on the same
// call identity rather than appending a second item.
func (rec *execTurnItemRecorder) recordCompletedResponseItem(item model.AgentItem, ctx turn.CompletedResponseItemContext) {
	if rec == nil || rec.runner == nil {
		return
	}
	itemType := firstNonEmpty(strings.TrimSpace(item.Type), "agent_message")
	if itemType == "message" {
		itemType = "agent_message"
	}
	switch itemType {
	case "compaction", "context_compaction", "image_generation_call":
		return
	}
	response := ctx.Response
	responseID := ""
	var extraMetadata map[string]any
	if response != nil {
		responseID = response.ResponseID
		extraMetadata = model.AgentResponseMetadata(response)
		rec.rememberResponseCallIDs(response, extraMetadata)
	}
	// The dispatcher may record a callable tool before the completed model
	// response metadata reaches this callback. Backfill the response identity
	// onto any such durable items so rollout grouping remains per-response.
	rec.backfillResponseMetadata(response, extraMetadata)
	if itemType == "agent_message" || itemType == "reasoning" {
		if strings.TrimSpace(item.Text) == "" && response != nil {
			item.Text = response.Message
		}
	}
	suffix := strings.TrimPrefix(rec.turnID, "turn-")
	fallbackID := fallbackExecAssistantSessionItemID(suffix, ctx.ResponseIndex)
	sess := sessionItemFromAgentItem(rec.turnID, fallbackID, responseID, &item, nil, rec.started, extraMetadata, nil)
	if sess.ID == "" || (strings.TrimSpace(sess.Text) == "" && itemType != "reasoning" && !isToolSessionItemType(itemType)) {
		return
	}
	applyExecResponseIdentity(&sess, extraMetadata)
	rec.mu.Lock()
	planMode := rec.planMode
	rec.mu.Unlock()
	items := execSessionItemsForCollaborationMode(rec.turnID, sess, planMode)
	for i := range items {
		applyExecResponseIdentity(&items[i], extraMetadata)
	}
	rec.record(items)
}

func (rec *execTurnItemRecorder) backfillResponseMetadata(response *model.AgentResponse, metadata map[string]any) {
	if rec == nil || rec.runner == nil || response == nil || len(metadata) == 0 || len(response.Items) == 0 {
		return
	}
	callIDs := map[string]struct{}{}
	for i := range response.Items {
		if callID := strings.TrimSpace(response.Items[i].CallID); callID != "" {
			callIDs[callID] = struct{}{}
		}
	}
	if len(callIDs) == 0 {
		return
	}
	responseID := firstNonEmpty(execStringFromAny(metadata["responseId"]), execStringFromAny(metadata["response_id"]))
	if responseID == "" {
		return
	}
	rec.runner.execPersistMu.Lock()
	defer rec.runner.execPersistMu.Unlock()
	store := rec.runner.sessionStore()
	record, err := store.Read(session.ThreadID(rec.thread), true, true)
	if err != nil || record == nil {
		return
	}
	changed := false
	for i := range record.Items {
		item := &record.Items[i]
		callID := strings.TrimSpace(execStringFromAny(item.CallID))
		if callID == "" {
			callID = firstNonEmpty(execStringFromAny(item.Metadata["callId"]), execStringFromAny(item.Metadata["call_id"]))
		}
		if _, ok := callIDs[callID]; !ok {
			continue
		}
		if item.ResponseID == responseID && execStringFromAny(item.Metadata["response_id"]) == responseID {
			continue
		}
		applyExecResponseIdentity(item, metadata)
		changed = true
	}
	if changed {
		if err := store.Save(record); err != nil {
			slog.Warn("failed to backfill live response metadata", "thread_id", rec.thread, "turn_id", rec.turnID, "response_id", responseID, "error", err)
		}
	}
}

func applyExecResponseIdentity(item *session.Item, metadata map[string]any) {
	if item == nil || len(metadata) == 0 {
		return
	}
	if strings.TrimSpace(item.ResponseID) == "" {
		item.ResponseID = firstNonEmpty(
			execStringFromAny(metadata["responseId"]),
			execStringFromAny(metadata["response_id"]),
		)
	}
	if item.Metadata == nil {
		item.Metadata = map[string]any{}
	}
	for _, key := range []string{"responseId", "response_id", "model", "providerId", "provider_id", "requestId", "request_id", "serverModel", "server_model"} {
		if value, ok := metadata[key]; ok {
			if _, exists := item.Metadata[key]; !exists {
				item.Metadata[key] = value
			}
		}
	}
}
func cloneExecSessionItems(items []session.Item) []session.Item {
	if len(items) == 0 {
		return nil
	}
	out := make([]session.Item, len(items))
	for i := range items {
		out[i] = cloneExecSessionItem(items[i])
	}
	return out
}

func cloneExecSessionItem(item session.Item) session.Item {
	clone := item
	if len(item.Content) > 0 {
		clone.Content = make([]session.ContentPart, len(item.Content))
		for i := range item.Content {
			clone.Content[i] = item.Content[i]
			if item.Content[i].Detail != nil {
				detail := *item.Content[i].Detail
				clone.Content[i].Detail = &detail
			}
		}
	}
	clone.Data = cloneExecAnyMap(item.Data)
	clone.Metadata = cloneExecAnyMap(item.Metadata)
	if len(item.Raw) > 0 {
		clone.Raw = append(json.RawMessage(nil), item.Raw...)
	}
	if item.Rendering != nil {
		clone.Rendering = item.Rendering.Clone()
	}
	if item.ContentFormat != nil {
		format := *item.ContentFormat
		clone.ContentFormat = &format
	}
	return clone
}

type execStreamEventCollector struct {
	sink                  *execEventSink
	workingDirectory      string
	events                []protocol.ThreadEvent
	streamAssistantDeltas bool
	// allowLoginShell is the turn's allow_login_shell setting; Rust uses the
	// login mode when it derives the argv reported in exec JSON.
	allowLoginShell     bool
	streamedAgentText   map[string]string
	completedAgentItems map[string]bool
	retrying            bool
	warningCount        int
	// live records the items this turn has completed for fork readers, matching
	// Rust's live thread store, which exposes a running turn's transcript before
	// the turn commits.
	live         *session.LiveThreadItems
	liveRecorder *execTurnItemRecorder
	liveTurnID   string
	liveNow      func() time.Time
	// nestedCommandItems captures code-mode's inner unified-exec lifecycle for
	// the durable rollout. The live overlay deduplicates model-history items by
	// call id, so these display-only items are kept separately until commit.
	nestedCommandItems        []session.Item
	nestedCommandOuterCallIDs map[string]struct{}
	// codeModeOuterCallIDs tracks code-mode exec cells whose nested command
	// lifecycle already produces the visible item; the outer call/output stay
	// model-visible but responseOnly in the paginated thread projection.
	codeModeOuterCallIDs map[string]struct{}
	nestedCommandArgv    map[string][]string
}

func (c *execStreamEventCollector) Handle(event *model.ResponsesStreamEvent) {
	if c == nil || event == nil {
		return
	}
	switch event.Kind {
	case model.ResponsesStreamEventRetrying:
		// Rust renders the retry counter as the Activity header and the transport
		// failure as transient details. The row is removed when output resumes.
		c.retrying = true
		c.emit(protocol.Reconnecting(event.RetryAttempt, event.RetryMax, event.RetryError))
	case model.ResponsesStreamEventOutputAdded:
		if event.Item == nil || event.Item.Type == "" || event.Item.Type == "agent_message" || event.Item.Type == "reasoning" {
			return
		}
		if event.Item.Name == tool.DefaultApplyPatchToolName {
			// Rust renders apply_patch exclusively through the FileChange lifecycle.
			return
		}
		if event.Item.Type == "tool_search_call" {
			return
		}
		if streamAgentItemLooksLikeWebSearch(event.Item) {
			// Standalone web.run uses the canonical web_search lifecycle emitted
			// by ToolStarted/ToolCompleted, not a generic function-call cell.
			return
		}
		// Rust creates command cells from the execution lifecycle, after the
		// complete command is known. The model's output-added event can carry
		// empty arguments and must not create a generic exec_command cell.
		if tool.IsShellCommandToolName(tool.PlainName(event.Item.Name)) {
			return
		}
		if event.Item.Name == tool.CodeModeExecToolName {
			// Rust renders code-mode's nested commands through the canonical
			// command_execution lifecycle, not as a separate outer tool_call.
			return
		}
		// MCP calls get their canonical lifecycle item from ToolStarted, once
		// routing has resolved the raw server and tool names.
		if streamAgentItemLooksLikeMCP(event.Item) {
			return
		}
		if streamAgentItemLooksLikeCollaboration(event.Item) {
			// Collaboration calls have a dedicated lifecycle. Exposing the raw
			// function call here duplicates that lifecycle and, for encrypted
			// message arguments, can leak ciphertext into SDK/TUI output.
			return
		}
		item := protocolItemFromStreamAgentItem(event.Item)
		if item.ID != "" {
			c.emit(protocol.ItemStarted(item))
		}
	case model.ResponsesStreamEventOutputText:
		if !c.streamAssistantDeltas && c.sink != nil && c.sink.encoder != nil {
			return
		}
		if event.Delta == "" {
			return
		}
		if c.retrying {
			c.retrying = false
			c.emit(protocol.Reconnected())
		}
		if c.streamedAgentText == nil {
			c.streamedAgentText = map[string]string{}
		}
		itemID := firstNonEmpty(event.ItemID, "agent-message")
		c.streamedAgentText[itemID] += event.Delta
		c.emit(protocol.AgentMessageDeltaWithFormat(itemID, event.Delta, event.ContentFormat))
	case model.ResponsesStreamEventOutputDone:
		if event.Item != nil && c.sink != nil {
			_ = c.sink.observeAgentItem(*event.Item)
		}
		if !c.streamAssistantDeltas && c.sink != nil && c.sink.encoder != nil {
			return
		}
		if event.Item == nil || (event.Item.Type != "message" && event.Item.Type != "agent_message") {
			return
		}
		itemID := firstNonEmpty(event.ItemID, event.Item.ID, "agent-message")
		if text := event.Item.Text; strings.TrimSpace(text) != "" {
			streamed := c.streamedAgentText[itemID]
			if streamed == "" {
				if c.streamedAgentText == nil {
					c.streamedAgentText = map[string]string{}
				}
				c.streamedAgentText[itemID] = text
				c.emit(protocol.AgentMessageDeltaWithFormat(itemID, text, event.Item.ContentFormat))
			} else if strings.HasPrefix(text, streamed) && len(text) > len(streamed) {
				c.streamedAgentText[itemID] = text
				c.emit(protocol.AgentMessageDeltaWithFormat(itemID, text[len(streamed):], event.Item.ContentFormat))
			}
		}
		if c.completedAgentItems == nil {
			c.completedAgentItems = map[string]bool{}
		}
		if !c.completedAgentItems[itemID] {
			c.completedAgentItems[itemID] = true
			completed := protocol.AgentMessageItemWithPhase(itemID, event.Item.Text, agentMessagePhase(event.Item))
			completed.ContentFormat = protocol.CloneAgentMessageFormat(event.Item.ContentFormat)
			completed.Rendering = event.Item.Rendering.Clone()
			c.emit(protocol.ItemCompleted(completed))
		}
	case model.ResponsesStreamEventReasoningSummaryTextDelta:
		// Rust #43921: stream the latest reasoning summary line to the status
		// row. Internal only, so the exec JSON event contract is unchanged.
		if event.Delta != "" {
			c.emitInternal(protocol.ReasoningSummaryDelta(firstNonEmpty(event.ItemID, "reasoning"), event.Delta))
		}
	case model.ResponsesStreamEventReasoningSummaryPartAdded:
		// A new summary part starts a fresh line so the latest usable line wins.
		c.emitInternal(protocol.ReasoningSummaryDelta(firstNonEmpty(event.ItemID, "reasoning"), "\n"))
	case model.ResponsesStreamEventModelReroute:
		if message := modelRerouteErrorMessage(event.Reroute); message != "" {
			c.emit(protocol.ItemCompleted(protocol.ErrorItem("model-reroute", message)))
		}
	case model.ResponsesStreamEventModeration:
		// Rust #57363: the embedded app server forwards turn moderation metadata
		// so the TUI can explain a policy block with turn-scoped recourse.
		c.emitInternal(protocol.TurnModerationMetadata("", "", event.ModerationMetadata))
	}
}

// execInProcessErrorKind reports the app-server error classification the
// in-process TUI needs to route a policy refusal. The exec JSON event contract
// carries only the message, so the kind stays internal.
func execInProcessErrorKind(err error) string {
	var apiErr *codexapi.APIError
	if errors.As(err, &apiErr) && apiErr != nil && apiErr.Details().Kind == codexapi.ErrorCyberPolicy {
		return "cyberPolicy"
	}
	return ""
}

func (c *execStreamEventCollector) ToolStarted(_ context.Context, invocation *tool.Invocation, _ time.Time) {
	if c == nil || invocation == nil {
		return
	}
	if invocationLooksLikeMCP(invocation) {
		c.emit(protocol.ItemStarted(mcpToolCallProtocolItem(&turn.ToolExecutionResult{Invocation: invocation}, "in_progress")))
		return
	}
	if isExecWebSearchInvocation(invocation) {
		c.emit(protocol.ItemStarted(protocol.WebSearchItem(
			firstNonEmpty(invocation.CallID, "web-search"),
			"",
			map[string]any{"type": "other"},
		)))
		return
	}
	if isExecImageGenerationInvocation(invocation) {
		if c.sink != nil {
			c.sink.preferTypedTool(invocation.CallID)
			_ = c.sink.EmitJSONOnly(protocol.ItemStarted(protocol.ExecToolCallItem("image-generation-"+invocation.CallID, "image_generation")))
		}
		c.emit(protocol.ItemStarted(protocol.ImageGenerationItem(
			firstNonEmpty(invocation.CallID, "image-generation"),
			"in_progress",
			"",
			"",
		)))
		return
	}
	if invocation.ToolName.Key() == tool.DefaultApplyPatchToolName {
		// Rust begins the public FileChange lifecycle only after validation.
		// Final execution mapping emits started/completed for validated patches.
		return
	}
	if !tool.IsShellCommandToolName(invocation.ToolName) {
		return
	}
	command := commandFromShellInvocation(invocation)
	if command == "" {
		return
	}
	c.recordExecCommandDisplay(invocation)
	item := protocol.CommandExecutionItem(
		firstNonEmpty(invocation.CallID, "command-execution"),
		command,
		"",
		nil,
		"in_progress",
	)
	// Rust emits ExecCommandSource::UnifiedExecStartup for exec_command, so the
	// TUI tracks the live process for the background-terminal footer and skips
	// the duplicate "Running" cell for non-standard commands. The plain `shell`
	// tool stays on the agent source.
	if invocation.ToolName.Key() == tool.DefaultExecCommandToolName {
		item.Metadata = map[string]any{"source": "unifiedExecStartup"}
	}
	c.emit(protocol.ItemStarted(item))
}

func (c *execStreamEventCollector) ToolCompleted(_ context.Context, execution *turn.ToolExecutionResult) {
	if c == nil || execution == nil {
		return
	}
	// A Code Mode nested command's completed lifecycle is recorded before the
	// outer cell's tool output so the durable order is call, nested command,
	// output, matching the paginated rollout projection.
	c.recordNestedCommandExecution(execution)
	c.recordLiveToolExecution(execution)
	if item, ok := subAgentActivityProtocolItem(execution); ok {
		c.emitInternal(protocol.ItemStarted(item))
		c.emitInternal(protocol.ItemCompleted(item))
		if c.sink != nil {
			_ = c.sink.collectSubAgentSpawn(collabSenderThreadIDFromExecution(execution), item)
		}
	}
	c.recordExecCommandDisplay(execution.Invocation)
	for _, event := range eventsFromToolExecution(execution) {
		c.emit(event)
	}
	if c.sink != nil {
		_ = c.sink.emitLocalToolDetails(execution)
	}
}

func (c *execStreamEventCollector) recordNestedCommandExecution(execution *turn.ToolExecutionResult) {
	if c == nil || execution == nil || execution.Invocation == nil || execution.Output == nil ||
		strings.TrimSpace(execution.Invocation.Source) != "code_mode" {
		return
	}
	outerCallID := strings.TrimSpace(execStringFromAny(execution.Invocation.Context[tool.CodeModeOutputCallIDContextKey]))
	if outerCallID == "" {
		return
	}
	var item protocol.ThreadItem
	var command []string
	switch {
	case isWriteStdinExecution(execution):
		if _, running := intFromAny(execution.Output.Data["process_id"]); running {
			c.recordNestedCommandOuterCallID(outerCallID)
			return
		}
		if _, exited := intFromAny(execution.Output.Data["exit_code"]); !exited {
			return
		}
		item = commandExecutionProtocolItemFromOutput(execution.Output, commandExecutionStatusFromOutput(execution.Output))
		command = c.nestedCommandArgvForOutput(execution.Output)
	case isCommandExecution(execution):
		c.recordNestedCommandOuterCallID(outerCallID)
		command = execShellResolvedCommand(execution.Invocation, c.allowLoginShell)
		c.recordNestedCommandArgv(firstNonEmpty(execStringFromAny(execution.Output.Data["event_call_id"]), execution.Invocation.CallID), command)
		if _, running := intFromAny(execution.Output.Data["process_id"]); running {
			return
		}
		item = commandExecutionProtocolItem(execution, commandExecutionStatusFromOutput(execution.Output))
	default:
		return
	}
	c.recordNestedCommandOuterCallID(outerCallID)
	if len(command) == 0 && strings.TrimSpace(item.Command) != "" {
		command = []string{strings.TrimSpace(item.Command)}
	}
	createdAt := execution.FinishedAt
	if createdAt.IsZero() {
		createdAt = c.liveTime()
	}
	status := firstNonEmpty(item.Status, commandExecutionStatusFromOutput(execution.Output))
	aggregated := commandExecutionAggregatedOutput(execution.Output)
	data := map[string]any{
		"command":          command,
		"aggregatedOutput": aggregated,
		"source":           "unifiedExecStartup",
		"status":           status,
	}
	if item.ExitCode != nil && status != "declined" {
		data["exitCode"] = *item.ExitCode
	}
	nested := session.Item{
		ID:        firstNonEmpty(item.ID, "command-execution"),
		Type:      "commandExecution",
		Text:      aggregated,
		Data:      data,
		CreatedAt: createdAt,
		Metadata: addTimingMetadata(map[string]any{
			"turnId":      c.liveTurnID,
			"outerCallId": outerCallID,
		}, execution.StartedAt, execution.FinishedAt),
	}
	if c.liveRecorder != nil {
		metadata := c.liveRecorder.responseMetadataForCallID(outerCallID)
		applyExecResponseIdentity(&nested, metadata)
		c.liveRecorder.record([]session.Item{nested})
	}
	c.nestedCommandItems = append(c.nestedCommandItems, nested)
}

func (c *execStreamEventCollector) recordNestedCommandArgv(callID string, command []string) {
	if c == nil || strings.TrimSpace(callID) == "" || len(command) == 0 {
		return
	}
	if c.nestedCommandArgv == nil {
		c.nestedCommandArgv = map[string][]string{}
	}
	c.nestedCommandArgv[strings.TrimSpace(callID)] = append([]string(nil), command...)
}

func (c *execStreamEventCollector) nestedCommandArgvForOutput(output *tool.Output) []string {
	if c == nil || output == nil {
		return nil
	}
	callID := firstNonEmpty(execStringFromAny(output.Data["event_call_id"]), output.CallID)
	return append([]string(nil), c.nestedCommandArgv[strings.TrimSpace(callID)]...)
}

func (c *execStreamEventCollector) recordNestedCommandOuterCallID(callID string) {
	if c == nil || strings.TrimSpace(callID) == "" {
		return
	}
	if c.nestedCommandOuterCallIDs == nil {
		c.nestedCommandOuterCallIDs = map[string]struct{}{}
	}
	c.nestedCommandOuterCallIDs[strings.TrimSpace(callID)] = struct{}{}
	if c.codeModeOuterCallIDs == nil {
		c.codeModeOuterCallIDs = map[string]struct{}{}
	}
	c.codeModeOuterCallIDs[strings.TrimSpace(callID)] = struct{}{}
}

// CompletedResponseItem keeps the live overlay in step with Rust's
// Session::record_conversation_items: every completed response item that the
// turn will persist is recorded immediately, including reasoning and
// collaboration calls. Tool outputs follow from recordLiveToolExecution; a
// call recorded here is deduped by call id there.
func (c *execStreamEventCollector) CompletedResponseItem(item model.AgentItem) {
	if c == nil {
		return
	}
	if c.sink != nil {
		_ = c.sink.observeAgentItem(item)
	}
	if c.live == nil || strings.TrimSpace(c.liveTurnID) == "" {
		return
	}
	if strings.TrimSpace(item.ID) == "" && strings.TrimSpace(item.CallID) == "" && strings.TrimSpace(item.Text) == "" {
		return
	}
	suffix := strings.TrimPrefix(c.liveTurnID, "turn-")
	sessionItem := sessionItemFromAgentItem(c.liveTurnID, fallbackExecAssistantSessionItemID(suffix, 0), "", &item, nil, c.liveTime(), nil, nil)
	if strings.TrimSpace(sessionItem.ID) == "" {
		return
	}
	c.live.Append(sessionItem)
}

func (c *execStreamEventCollector) recordLiveToolExecution(execution *turn.ToolExecutionResult) {
	if c == nil || execution == nil {
		return
	}
	var metadata map[string]any
	if c.liveRecorder != nil && execution.Invocation != nil {
		metadata = c.liveRecorder.responseMetadataForCallID(execution.Invocation.CallID)
	}
	createdAt := execution.FinishedAt
	if createdAt.IsZero() {
		createdAt = c.liveTime()
	}
	if c.live != nil && strings.TrimSpace(c.liveTurnID) != "" {
		suffix := strings.TrimPrefix(c.liveTurnID, "turn-")
		items := sessionItemsForToolExecution(c.liveTurnID, suffix, execution, createdAt, metadata)
		for i := range items {
			applyExecResponseIdentity(&items[i], metadata)
		}
		c.live.Upsert(items...)
	}
	// Durable persistence is independent of the optional fork overlay. A nil
	// live overlay (for example when fork support is disabled) must not drop
	// the completed tool output.
	if c.liveRecorder != nil {
		c.liveRecorder.recordToolCompleted(execution)
	}
}

func (c *execStreamEventCollector) ToolCallRecorded(_ context.Context, invocation *tool.Invocation, recordedAt time.Time) {
	if c == nil || invocation == nil {
		return
	}
	createdAt := recordedAt
	if createdAt.IsZero() {
		createdAt = invocation.StartedAt
	}
	if createdAt.IsZero() {
		createdAt = c.liveTime()
	}
	execution := &turn.ToolExecutionResult{Invocation: invocation, StartedAt: invocation.StartedAt}
	if c.liveRecorder != nil {
		c.liveRecorder.recordToolCall(execution, createdAt)
	}
}

func (c *execStreamEventCollector) CompletedResponseItemWithContext(item model.AgentItem, ctx turn.CompletedResponseItemContext) {
	if c != nil && c.liveRecorder != nil {
		c.liveRecorder.recordCompletedResponseItem(item, ctx)
	}
}

func (c *execStreamEventCollector) recordToolOutputForLiveRecorder(execution *turn.ToolExecutionResult) {
	if c != nil && c.liveRecorder != nil {
		c.liveRecorder.recordToolCompleted(execution)
	}
}

func (c *execStreamEventCollector) liveTime() time.Time {
	if c != nil && c.liveNow != nil {
		return c.liveNow().UTC()
	}
	return time.Now().UTC()
}

func (c *execStreamEventCollector) emitInternal(event protocol.ThreadEvent) {
	if c == nil || c.sink == nil {
		return
	}
	c.sink.EmitInternal(event)
}

func (c *execStreamEventCollector) CodeModeNotify(_ context.Context, callID string, text string) {
	if c == nil || strings.TrimSpace(text) == "" {
		return
	}
	// Rust injects notify into model history immediately. It does not create a
	// separate SDK thread item, so keep the public event stream free of duplicates.
	_ = callID
}

func (c *execStreamEventCollector) Warning(message string) {
	if c == nil || strings.TrimSpace(message) == "" {
		return
	}
	c.warningCount++
	c.emit(protocol.ItemCompleted(protocol.WarningItem(fmt.Sprintf("warning-%d", c.warningCount), message)))
}

func (c *execStreamEventCollector) AuthRecovery(event model.ProviderAuthRecoveryEvent) {
	if c == nil || c.sink == nil {
		return
	}
	c.sink.emitAuthRecovery(event)
}

func (c *execStreamEventCollector) AssistantMessage(response *model.AgentResponse, _ int, hasToolCalls bool) {
	if c == nil || response == nil || !hasToolCalls {
		return
	}
	for i := range response.Items {
		item := response.Items[i]
		if item.Type != "" && item.Type != "agent_message" && item.Type != "message" {
			continue
		}
		if strings.TrimSpace(item.Text) == "" {
			continue
		}
		c.emit(protocol.ItemCompleted(protocol.AgentMessageItemWithPhase(firstNonEmpty(item.ID, "agent-message"), item.Text, agentMessagePhase(&item))))
	}
}

func isExecWebSearchInvocation(invocation *tool.Invocation) bool {
	if invocation == nil {
		return false
	}
	if invocation.ToolName.Namespace == turn.WebSearchNamespace &&
		invocation.ToolName.Name == turn.WebSearchRunTool {
		return true
	}
	return strings.TrimSpace(invocation.ToolName.Key()) == turn.WebSearchNamespace+"."+turn.WebSearchRunTool
}

func isExecImageGenerationInvocation(invocation *tool.Invocation) bool {
	return invocation != nil &&
		invocation.ToolName.Namespace == turn.ImageGenerationNamespace &&
		invocation.ToolName.Name == turn.ImageGenerationToolName
}

func (c *execStreamEventCollector) emit(event protocol.ThreadEvent) {
	if c == nil {
		return
	}
	if c.sink != nil {
		_ = c.sink.Emit(event)
		return
	}
	c.events = append(c.events, event)
}

func (c *execStreamEventCollector) Events() []protocol.ThreadEvent {
	if c == nil {
		return nil
	}
	if c.sink != nil {
		return c.sink.Events()
	}
	return append([]protocol.ThreadEvent(nil), c.events...)
}

func modelRerouteErrorMessage(reroute *model.ResponsesModelReroute) string {
	if reroute == nil {
		return ""
	}
	fromModel := strings.TrimSpace(reroute.FromModel)
	toModel := strings.TrimSpace(reroute.ToModel)
	reason := rustStyleModelRerouteReason(reroute.Reason)
	if fromModel == "" && toModel == "" {
		return ""
	}
	if reason != "" {
		return fmt.Sprintf("model rerouted: %s -> %s (%s)", fromModel, toModel, reason)
	}
	return fmt.Sprintf("model rerouted: %s -> %s", fromModel, toModel)
}

func rustStyleModelRerouteReason(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	parts := strings.FieldsFunc(reason, func(r rune) bool {
		return r == '_' || r == '-' || r == ' '
	})
	var out strings.Builder
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lower := strings.ToLower(part)
		out.WriteString(strings.ToUpper(lower[:1]))
		if len(lower) > 1 {
			out.WriteString(lower[1:])
		}
	}
	if out.Len() == 0 {
		return reason
	}
	return out.String()
}

type execEventSink struct {
	mu              sync.Mutex
	events          []protocol.ThreadEvent
	encoder         *json.Encoder
	human           *execHumanRenderer
	turnDiff        *execTurnDiffState
	internalHandler func(protocol.ThreadEvent)
	err             error
	rawTools        execRawTools
	// nextItemID / rawToExecItemID mirror Rust's
	// EventProcessorWithJsonOutput: the exec JSON stream numbers every thread
	// item from one counter (`item_N`) and reuses the started id for the
	// matching completion of non-message items.
	nextItemID      atomic.Uint64
	rawToExecItemID map[[2]string]string
	// spawnedAgentThreadIDs mirrors Rust's spawned_thread_ids (#66223): the
	// child threads whose spawn_agent lifecycle this turn already reported.
	spawnedAgentThreadIDs map[string]bool
	// execCommandDisplay carries the shell-formatted argv of a command call by
	// its raw call id. Rust's exec JSON reports
	// CommandExecutionPresentation::from_raw (the resolved shell argv), while
	// the TUI and human renderer keep showing the model's bare script.
	execCommandDisplay map[string]string
}

func newExecEventSink(stdout io.Writer, encodeJSON bool) *execEventSink {
	sink := &execEventSink{
		turnDiff:              newExecTurnDiffState(),
		rawToExecItemID:       map[[2]string]string{},
		spawnedAgentThreadIDs: map[string]bool{},
		execCommandDisplay:    map[string]string{},
	}
	if encodeJSON && stdout != nil {
		sink.encoder = json.NewEncoder(stdout)
		sink.encoder.SetEscapeHTML(false)
	}
	return sink
}

func (s *execEventSink) Emit(event protocol.ThreadEvent) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitLocked(event, true)
}

// emitLocked publishes one event. Callers that synthesize JSON-only events pass
// false for sideEffects to skip the live-item handler and the human renderer:
// Rust's JSONL processor synthesizes the spawn lifecycle (#66223) without
// feeding it back into thread state or the human transcript.
func (s *execEventSink) emitLocked(event protocol.ThreadEvent, sideEffects bool) error {
	if event.Type == "turn.started" {
		// Rust clears spawned_thread_ids on TurnStarted so each turn reports
		// its own spawns.
		s.spawnedAgentThreadIDs = map[string]bool{}
	}
	if (event.Type == "item.started" || event.Type == "item.completed") && event.Item != nil && event.Item.ID != "" {
		for i := range s.events {
			previous := s.events[i]
			if previous.Type == event.Type && previous.Item != nil && previous.Item.ID == event.Item.ID && previous.Item.Type == event.Item.Type {
				return s.err
			}
		}
	}
	s.events = append(s.events, event)
	if sideEffects && s.internalHandler != nil {
		s.internalHandler(event)
	}
	if s.err != nil {
		return s.err
	}
	if s.encoder != nil && execJSONPublishes(event) {
		if event.Item != nil {
			switch event.Item.Type {
			case "command_execution", "mcp_tool_call", "collab_tool_call", "web_search":
				s.preferTypedToolLocked(event.Item.ID)
			}
		}
		encoded := s.assignExecItemID(event)
		var err error
		if payload, ok := execJSONCommandExecutionPayload(encoded); ok {
			err = s.encoder.Encode(payload)
		} else {
			err = s.encoder.Encode(encoded)
		}
		if err != nil {
			s.err = err
			return err
		}
	}
	if sideEffects && s.human != nil {
		s.human.HandleEvent(event)
	}
	return nil
}

func execJSONPublishes(event protocol.ThreadEvent) bool {
	if event.Item == nil {
		return true
	}
	switch event.Item.Type {
	case "tool_call":
		return event.Item.Tool != ""
	case "tool_output", "image_generation", "local_shell_call", "tool_search_call", "tool_search_output", "custom_tool_call_output":
		return false
	default:
		return true
	}
}

// collectSubAgentSpawn mirrors Rust #66223: the v2 app server reports a subagent
// only after the child thread exists, so the JSONL stream emits the spawn_agent
// lifecycle on first sight instead of waiting for a completion that a
// cancellation can suppress. The completed turn's items are replayed too, so one
// pair per child thread per turn is enough.
func (s *execEventSink) collectSubAgentSpawn(parentThreadID string, activity protocol.ThreadItem) error {
	if s == nil || s.encoder == nil || activity.Type != "sub_agent_activity" || activity.ActivityKind != "started" {
		return nil
	}
	childThreadID := strings.TrimSpace(activity.AgentThreadID)
	if childThreadID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spawnedAgentThreadIDs[childThreadID] {
		return s.err
	}
	if s.spawnedAgentThreadIDs == nil {
		s.spawnedAgentThreadIDs = map[string]bool{}
	}
	s.spawnedAgentThreadIDs[childThreadID] = true
	receivers := []string{childThreadID}
	// Rust mints a fresh item id per spawn, so the raw key carries the sequence:
	// the same child spawning again in a later turn must not hit the sink's
	// duplicate guard.
	rawID := fmt.Sprintf("%s-%d", firstNonEmpty(activity.ID, "spawn-agent-"+safeSessionItemID(childThreadID)), s.nextItemID.Load())
	spawn := func(status string) protocol.ThreadItem {
		return protocol.CollabToolCallItem(
			rawID,
			"spawn_agent",
			strings.TrimSpace(parentThreadID),
			receivers,
			nil,
			nil,
			status,
		)
	}
	if err := s.emitLocked(protocol.ItemStarted(spawn("in_progress")), false); err != nil {
		return err
	}
	return s.emitLocked(protocol.ItemCompleted(spawn("completed")), false)
}

// collectSubAgentSpawnFromExecution reports the spawn_agent lifecycle carried by
// a v2 subagent activity execution (#66223).
func (s *execEventSink) collectSubAgentSpawnFromExecution(execution *turn.ToolExecutionResult) error {
	activity, ok := subAgentActivityProtocolItem(execution)
	if !ok {
		return nil
	}
	return s.collectSubAgentSpawn(collabSenderThreadIDFromExecution(execution), activity)
}

// assignExecItemID mirrors event_processor_with_jsonl_output.rs: started and
// updated items take a fresh `item_N` and remember it by raw id; a completion
// reuses that id for tool-like items, while agent messages and reasoning always
// take a fresh id (Rust maps them with next_item_id on completion only).
func (s *execEventSink) assignExecItemID(event protocol.ThreadEvent) protocol.ThreadEvent {
	switch event.Type {
	case "item.started", "item.updated", "item.completed":
	default:
		return event
	}
	if event.Item == nil {
		return event
	}
	item := *event.Item
	rawID := item.ID
	itemKey := [2]string{item.Type, rawID}
	if item.Type == "command_execution" {
		// Rust's exec JSON item type (exec/src/exec_events.rs) has no metadata
		// field, and its command is the shlex-joined argv core resolved for the
		// model's script. Both conversions stay on the JSON path so the TUI keeps
		// the bare script plus its background-terminal metadata.
		item.Metadata = nil
		if display, ok := s.execCommandDisplay[rawID]; ok && rawID != "" {
			item.Command = display
		}
		if event.Type == "item.completed" && rawID != "" {
			delete(s.execCommandDisplay, rawID)
		}
	}
	if event.Type == "item.completed" && (item.Type == "agent_message" || item.Type == "reasoning") {
		item.ID = s.nextExecItemID()
		event.Item = &item
		return event
	}
	if mapped, ok := s.rawToExecItemID[itemKey]; ok && rawID != "" {
		item.ID = mapped
		if event.Type == "item.completed" {
			delete(s.rawToExecItemID, itemKey)
		}
		event.Item = &item
		return event
	}
	item.ID = s.nextExecItemID()
	if rawID != "" && event.Type != "item.completed" {
		s.rawToExecItemID[itemKey] = item.ID
	}
	event.Item = &item
	return event
}

func (s *execEventSink) nextExecItemID() string {
	return fmt.Sprintf("item_%d", s.nextItemID.Add(1)-1)
}

// EmitJSONOnly publishes an event on the JSON stream without the live-item
// handler or the human renderer. Rust's JSONL processor synthesizes subagent
// spawn lifecycles that the human processor never reports (#66223).
func (s *execEventSink) EmitJSONOnly(event protocol.ThreadEvent) error {
	if s == nil || s.encoder == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitLocked(event, false)
}
func (s *execEventSink) EmitInternal(event protocol.ThreadEvent) {
	if s == nil || s.internalHandler == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.internalHandler(event)
}

// EmitTurnDiff hands the accumulated turn diff to the human renderer.
// Rust's exec JSON event model has no turn-diff event
// (codex-rs/exec/src/exec_events.rs), so -- like Rust's JSONL processor
// (event_processor_with_jsonl_output.rs:567) -- the diff never reaches the JSON
// encoder or the recorded event list; only the human output renders it.
func (s *execEventSink) EmitTurnDiff(diff string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.human != nil {
		s.human.HandleTurnDiff(diff)
	}
}

func (s *execEventSink) emitAuthRecovery(event model.ProviderAuthRecoveryEvent) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.human != nil {
		s.human.HandleAuthRecovery(event)
	}
}

// emitTurnDiffForExecution feeds one tool execution to the turn diff tracker and
// renders the accumulated diff when the producer reports an update, mirroring
// Rust's core ToolEmitter::ApplyPatch -> EventMsg::TurnDiff -> TurnDiffUpdated
// chain for the exec driver.
func (s *execEventSink) emitTurnDiffForExecution(execution *turn.ToolExecutionResult) {
	if s == nil || s.turnDiff == nil {
		return
	}
	diff, ok := s.turnDiff.trackExecution(execution)
	if !ok {
		return
	}
	s.EmitTurnDiff(diff)
}

func (s *execEventSink) Events() []protocol.ThreadEvent {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.ThreadEvent(nil), s.events...)
}

func (s *execEventSink) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (r *Runner) runAgentTurn(ctx context.Context, req *Request, agent model.AgentRunner, run *agentRunConfig) (*turn.AgentLoopResult, error) {
	if agent == nil {
		return nil, errors.New("agent runner is nil")
	}
	if run == nil {
		return nil, errors.New("agent run config is nil")
	}
	r.setGoalTurnContext(strings.TrimSpace(run.ThreadID), strings.TrimSpace(run.TurnID))
	runForRouter := *run
	var ownedCodeModeProvider interface{ Close() error }
	if r.ToolRouter == nil {
		provider := r.CodeModeProvider
		if provider == nil {
			if run.CodeModeHostEnabled || run.DisableCodeModeFallback {
				program := install.Current().CodeModeHostProgram()
				// Rust #62476: the legacy framed stdio protocol is gone and the
				// code_mode_host_grpc setting is deprecated and ignored.
				provider = codemode.NewGrpcProcessProvider(program)
				// Rust #58159: the opt-in flag lets the process-owned host
				// truncate output before it crosses the transport.
				if run.Config != nil && features.Enabled(run.Config.FeatureSettings(), "code_mode_host_output_truncation") {
					provider = codemode.NewLocalServerOutputProvider(provider)
				}
			} else {
				provider = codemode.NewDisabledProvider()
			}
			ownedCodeModeProvider, _ = provider.(interface{ Close() error })
		}
		runForRouter.CodeModeProvider = provider
		// Rust #63540: the opt-in flag lets text() omit an MCP text fallback
		// that duplicates structuredContent when it prints the tool result.
		runtimeOptions := tool.CodeModeSessionOptions{}
		if run.Config != nil && features.Enabled(run.Config.FeatureSettings(), "code_mode_mcp_result_dedup") {
			runtimeOptions.MCPResultDedup = true
		}
		if run.Config != nil {
			runtimeOptions.HeartbeatIntervalSeconds = run.Config.CodeModeHeartbeatIntervalSeconds()
		}
		runForRouter.CodeModeRuntime = tool.NewCodeModeRuntimeWithOptions(provider, run.DisableCodeModeFallback, runtimeOptions)
	}
	if runForRouter.CodeModeRuntime != nil {
		defer runForRouter.CodeModeRuntime.Close()
	}
	if ownedCodeModeProvider != nil {
		defer ownedCodeModeProvider.Close()
	}
	router, err := r.toolRouterForRequest(req, &runForRouter)
	if err != nil {
		return nil, err
	}
	run.ToolRouter = router
	if run.Config == nil || features.Enabled(run.Config.FeatureSettings(), "deferred_tool_world_state") {
		run.InputItems = appendExecDeferredToolsContext(run.InputItems, router.DeferredToolNamespaces(), execDeferredToolsFormat(run.Config))
	}
	if run.StreamEvents != nil {
		if responsesAgent, ok := agent.(*model.ResponsesAgentRunner); ok && responsesAgent != nil {
			responsesAgent = responsesAgent.WithStreamHandler(run.StreamEvents.Handle)
			responsesAgent.AuthRecoveryHandler = run.StreamEvents.AuthRecovery
			agent = responsesAgent
		}
	}
	result, err := turn.NewRuntime(&turn.RuntimeOptions{
		Agent:                        agent,
		AllowedTools:                 req.AllowedTools,
		Router:                       router,
		ToolRegistrationMetrics:      r.otelMetricsSink(),
		TurnMetrics:                  r.otelMetricsSink(),
		Hooks:                        r.Hooks,
		SafeImageDecoder:             run.Config != nil && features.Enabled(run.Config.FeatureSettings(), "safe_image_decoder"),
		SteerMailbox:                 run.SteerMailbox,
		Now:                          r.now,
		MaxTurns:                     r.MaxToolTurns,
		TurnMetadataIncludesToolInfo: run.Config != nil && run.Config.ToolRegistryTurnMetadataIncludesToolInfo(),
		// Rust #48135: the instant-interrupt feature opts a sampling request into
		// watching queued user input for code-mode yielding.
		InstantInterrupt: run.Config != nil && features.Enabled(run.Config.FeatureSettings(), "instant_interrupt"),
		// Rust #47913/#49262: the defer-mailbox-preemption feature keeps a
		// response's planned tool calls when inter-agent mail is queued at a
		// commentary/partial-answer boundary instead of cutting the response off.
		DeferMailboxPreemption: run.Config != nil && features.Enabled(run.Config.FeatureSettings(), "defer_mailbox_preemption"),
		// Rust #57864: interrupt upstream when a Responses Lite turn is cancelled.
		InterruptOnCancel: run.Config != nil && features.Enabled(run.Config.FeatureSettings(), "interrupt_on_cancel"),
	}).Run(ctx, &turn.AgentLoopRequest{
		SamplingStepContext:     r.runtimeSamplingStepContext(),
		SamplingInterrupt:       execSamplingInterrupt(req),
		Prompt:                  run.Prompt,
		Instructions:            run.Instructions,
		InputItems:              append([]any(nil), run.InputItems...),
		PostPromptInputItems:    append([]any(nil), run.PostPromptInputItems...),
		HostedTools:             append([]any(nil), run.HostedTools...),
		Model:                   run.Model,
		ToolMode:                run.ToolMode,
		DisableCodeModeFallback: run.DisableCodeModeFallback,
		ProviderID:              run.ProviderID,
		CyberAccessProgram:      run.CyberAccessProgram,
		TaskKind:                run.TaskKind,
		ThreadID:                run.ThreadID,
		TurnID:                  run.TurnID,
		SessionID:               run.SessionID,
		// Rust #51517: an ephemeral exec run intentionally skips durable
		// persistence, so attachment uploads made while preparing its requests
		// carry that intent (Rust's `turn_context.config.ephemeral`).
		Ephemeral:                          req.Exec.Ephemeral,
		Originator:                         run.Originator,
		UserAgent:                          run.UserAgent,
		PreviousResponseID:                 run.PreviousResponseID,
		ParallelToolCalls:                  run.ParallelToolCalls,
		ReasoningEffort:                    run.ReasoningEffort,
		ReasoningSummary:                   run.ReasoningSummary,
		DropReasoningEffortUpdates:         run.DropReasoningEffortUpdates,
		ConcurrentReasoningSummaries:       run.ConcurrentReasoningSummaries,
		ModelVerbosity:                     run.ModelVerbosity,
		IncludeTimingMetrics:               run.IncludeTimingMetrics,
		BetaFeaturesHeader:                 run.BetaFeaturesHeader,
		ItemIDsEnabled:                     run.ItemIDsEnabled,
		PromptCacheKey:                     run.PromptCacheKey,
		ServiceTier:                        run.ServiceTier,
		ClientMetadata:                     cloneStringMap(run.ClientMetadata),
		CWD:                                requestCWD(req),
		Tracer:                             r.sessionTelemetryForRun(),
		OutputSchema:                       run.OutputSchema,
		DisableHostedImageGeneration:       run.DisableHostedImageGeneration,
		OnToolCallRecorded:                 run.StreamEvents.ToolCallRecorded,
		OnToolStarted:                      run.StreamEvents.ToolStarted,
		OnToolCompleted:                    run.StreamEvents.ToolCompleted,
		EmitCodeModeNestedLifecycle:        true,
		OnCodeModeNotify:                   run.StreamEvents.CodeModeNotify,
		OnWarning:                          run.StreamEvents.Warning,
		OnAssistantMessage:                 run.StreamEvents.AssistantMessage,
		OnCompletedResponseItem:            run.StreamEvents.CompletedResponseItem,
		OnCompletedResponseItemWithContext: run.StreamEvents.CompletedResponseItemWithContext,
		OnCompletedResponse: func(response *model.AgentResponse, ctx turn.CompletedResponseItemContext) {
			if run.StreamEvents != nil && run.StreamEvents.liveRecorder != nil {
				run.StreamEvents.liveRecorder.recordCompletedResponse(response, ctx, firstNonEmpty(run.ModelID, run.Model), run.Config)
			}
		},
		OnContinuedSampling: func(_ *model.AgentResponse, _ *turn.ContinuedSamplingContext) {
			if run.StreamEvents != nil && run.StreamEvents.liveRecorder != nil {
				run.StreamEvents.liveRecorder.flushTokenCount()
			}
		},
		OnInputPrepared:    run.OnInputPrepared,
		OnSteerCommitted:   run.OnSteerCommitted,
		SamplingFollowUp:   execComposeSamplingFollowUps(execRolloutBudgetFollowUp(req.rolloutBudget, run.ThreadID), run.SamplingFollowUp),
		SamplingSettlement: execRolloutBudgetSettlement(req.rolloutBudget),
		CheckWorkBudget:    execRolloutBudgetCheck(req.rolloutBudget),
		SamplingCompaction: run.SamplingCompaction,
	})
	if err == nil && result != nil && result.SamplingError != nil {
		// Rust #61958: a completed response whose settlement failed keeps its
		// output and usage while the turn reports the accounting failure - an
		// exhausted shared rollout budget surfaces SessionBudgetExceeded.
		err = result.SamplingError
	}
	return result, err
}

// openExecLiveThreadItems starts the fork-visible overlay for a running exec
// turn. Ephemeral runs never persist history, so there is nothing to overlay.
func (r *Runner) openExecLiveThreadItems(req *Request, threadID string, turnID string) *session.LiveThreadItems {
	if r == nil || req == nil || req.Exec.Ephemeral {
		return nil
	}
	if strings.TrimSpace(r.CodexHome) == "" || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil
	}
	store := r.sessionStore()
	return session.OpenLiveThreadItems(store, session.ThreadID(threadID), turnID)
}

// applyUnifiedExecEnvironments installs the host-resolved environments.toml
// executors on a turn's shell options, mirroring the app-server's
// EnvironmentManager wiring. The shell executor resolves a launch with no
// explicit environment request to the first configured environment, so a
// single provider default replaces the implicit local environment; an empty
// list leaves the options untouched (tools stay local).
func (r *Runner) applyUnifiedExecEnvironments(options *turn.ToolRegistryOptions) {
	if r == nil || options == nil || options.Shell == nil || len(r.UnifiedExecEnvironments) == 0 {
		return
	}
	options.Shell.UnifiedExecEnvironments = append([]tool.UnifiedExecEnvironment(nil), r.UnifiedExecEnvironments...)
	// Rust #20647: apply_patch and request_permissions run on the selected
	// environment's filesystem, so the environments the shell family dials also
	// back those handlers.
	options.EnvironmentFileSystems = tool.NewUnifiedExecEnvironmentFileSystems(options.Shell.UnifiedExecEnvironments, options.Shell.Validation.CWD)
}

// viewImageOptionsWithEnvironments attaches the host-resolved environments to
// the view_image options so the handler reads through the selected environment
// (Rust #20647 `78421face0`). The options are copied so the shared run config is
// not mutated.
func (r *Runner) viewImageOptionsWithEnvironments(options *tool.ViewImageOptions) *tool.ViewImageOptions {
	if options == nil {
		return nil
	}
	if options.EnvironmentFileSystems != nil {
		return options
	}
	clone := *options
	clone.EnvironmentFileSystems = tool.NewUnifiedExecEnvironmentFileSystems(r.UnifiedExecEnvironments, clone.CWD)
	return &clone
}

func (r *Runner) toolRouterForRequest(req *Request, run *agentRunConfig) (*tool.Router, error) {
	if r == nil {
		return nil, errors.New("exec runner is nil")
	}
	goalExecutors := r.goalToolExecutorsForRequest(req, run)
	if r.ToolRouter != nil {
		if run != nil && run.ViewImage != nil {
			if err := r.ToolRouter.RegisterIfAbsent(tool.NewViewImageHandler(*r.viewImageOptionsWithEnvironments(run.ViewImage))); err != nil {
				return nil, err
			}
		}
		return r.ToolRouter, nil
	}
	options := turn.DefaultToolRegistryOptions(requestCWD(req))
	options.CodexVersion = execHumanVersion()
	options.UnifiedExec = r.UnifiedExec
	if run != nil && run.Config != nil {
		options.SafeImageDecoder = features.Enabled(run.Config.FeatureSettings(), "safe_image_decoder")
	}
	if run != nil && run.Config != nil {
		// Rust resolves the model-visible utility surface from the effective
		// config before the registry is built: update_plan only exists when
		// [tools.update_plan].enabled is set (config/mod.rs
		// resolve_update_plan_enabled, default false) and get_context_remaining
		// only with the token_budget feature (core/src/tools/spec_plan.rs).
		// The standalone exec lane and the embedded TUI share this path, so the
		// gates have to be applied here as well as in the app-server router.
		options.DisableUpdatePlan = !run.Config.UpdatePlanEnabled()
		options.DisableGetContextRemaining = !features.Enabled(run.Config.FeatureSettings(), "token_budget")
		// Rust #54741: the standalone exec lane installs the file-copy extension
		// from the same feature flag as the app server.
		options.EnableMultiEnvCopyFile = features.Enabled(run.Config.FeatureSettings(), "multi_env_copy_file")
		// Rust #49467: the executor-reported PATH directories are restored only
		// when `login_shell_package_path` is enabled for this run.
		if options.Shell != nil {
			options.Shell.Validation.LoginShellPackagePath = features.Enabled(run.Config.FeatureSettings(), "login_shell_package_path")
			options.Shell.ShellSnapshotMode = turn.ShellSnapshotTelemetryMode(run.Config.FeatureSettings())
			// Rust #42716: `--ignore-user-config` leaves the host's CODEX_HOME
			// symlink exception disabled even if the file contains it.
			if req == nil || !req.Exec.IgnoreUserConfig {
				options.Shell.Validation.AllowedSymlinkedCodexHome = run.Config.AllowedSymlinkedCodexHome()
			}
		}
		if options.ApplyPatch != nil && (req == nil || !req.Exec.IgnoreUserConfig) {
			options.ApplyPatch.AllowedSymlinkedCodexHome = run.Config.AllowedSymlinkedCodexHome()
		}
	}
	if run != nil && strings.TrimSpace(run.Model) != "" {
		// Rust registers apply_patch only for models whose catalog metadata
		// declares an apply-patch tool type (core/src/tools/spec_plan.rs:
		// `model_info.apply_patch_tool_type.is_some()`); models without the
		// metadata fall back to shell-driven patches.
		options.EnableApplyPatch = strings.TrimSpace(execModelInfo(strings.TrimSpace(run.Model), run.Config).ApplyPatchToolType) != ""
	}
	if run != nil {
		options.EnableUnifiedExec = run.UnifiedExecEnabled
		options.CodeModeProvider = run.CodeModeProvider
		options.CodeModeRuntime = run.CodeModeRuntime
		options.CodeModeDefaultExecYieldTime = run.CodeModeDefaultExecYieldTime
		options.CodeModeShowCellOverhead = run.CodeModeShowCellOverhead
		options.DirectOnlyToolNamespaces = append([]string(nil), run.DirectOnlyToolNamespaces...)
		options.ExcludedToolNamespaces = append([]string(nil), run.ExcludedToolNamespaces...)
		options.CodeModeOnlyStrictThirdPartyTools = run.CodeModeOnlyStrictThirdPartyTools
		options.DisableCodeModeFallback = run.DisableCodeModeFallback
		options.ToolMode = run.ToolMode
		options.MCPSearch = run.MCPSearch
	}
	if options.Shell != nil {
		options.Shell.Approval = r.ShellApproval
		options.Shell.DecisionSink = r.sessionTelemetryForRun()
		options.Shell.Validation.PathConvention = tool.PathConventionForPath(requestCWD(req))
		if run != nil && run.Config != nil {
			// Rust's ExecPolicyManager loads operator rules for every session,
			// including the in-process exec/TUI lanes; the app-server builds the
			// same merge per turn.
			options.Shell.Validation.ExecPolicy = run.ExecPolicy
			if options.Shell.Validation.ExecPolicy == nil {
				options.Shell.Validation.ExecPolicy = execPolicyForRun(r.CodexHome, run.Config)
			}
			// Cyber-specialized models and models listed in
			// auto_review.ignore_rules never reuse allow prefix rules.
			options.Shell.Validation.IgnorePrefixRules = execModelIgnoresAllowPrefixRules(run.Config, run.Model)
		}
		r.applyUnifiedExecEnvironments(options)
		if run != nil {
			options.Shell.MaxOutputTokens = run.ToolOutputTokenLimit
			options.Shell.Validation.AdditionalPermissionsAllowed = run.ExecPermissionApprovals
		}
	}
	if options.ApplyPatch != nil {
		options.ApplyPatch.DecisionSink = r.sessionTelemetryForRun()
	}
	// Rust TurnMetadataState::mark_user_input_requested_during_turn: the MCP
	// metadata reports that the model asked the user for input this turn.
	userInputRequested := &atomic.Bool{}
	if r.UserInput != nil {
		responder := r.UserInput
		options.UserInputResponder = func(ctx context.Context, args *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
			userInputRequested.Store(true)
			return responder(ctx, args)
		}
	}
	if options.Shell != nil && run != nil && run.PermissionProfile != nil {
		options.Shell.Validation.PermissionProfileID = run.PermissionProfileID
		options.Shell.Validation.PermissionProfile = run.PermissionProfile
	}
	if options.Shell != nil && run != nil && run.ApprovalPolicy != "" {
		options.Shell.Validation.ApprovalPolicy = run.ApprovalPolicy
	}
	options.EnableMCP = false
	mcpService := r.MCPService
	mcpTools := append([]mcp.RuntimeToolInfo(nil), r.MCPTools...)
	mcpConnectors := append([]mcp.RuntimeConnector(nil), r.MCPConnectors...)
	if mcpService == nil && len(mcpTools) == 0 && len(mcpConnectors) == 0 && run != nil {
		mcpService = run.MCPService
		mcpTools = append([]mcp.RuntimeToolInfo(nil), run.MCPTools...)
		mcpConnectors = append([]mcp.RuntimeConnector(nil), run.MCPConnectors...)
	}
	if mcpService != nil || len(mcpTools) > 0 || len(mcpConnectors) > 0 {
		options.EnableMCP = true
		options.MCPService = mcpService
		if options.MCPService != nil && r.MCPElicitation != nil {
			options.MCPService.SetElicitationHandler(r.MCPElicitation)
		}
		options.MCPTools = mcpTools
		options.MCPConnectors = mcpConnectors
		if run != nil {
			// Rust #46035: the connector-level exposure omissions come from the
			// effective [apps] config.
			options.AppsConfigValues = run.AppsConfigValues
			options.PluginsConfigValues = run.PluginsConfigValues
		}
	}
	if run != nil {
		options.WebSearch = run.WebSearch
		options.ImageGeneration = run.ImageGeneration
		options.ViewImage = r.viewImageOptionsWithEnvironments(run.ViewImage)
		// Rust build_mcp_tool_call_request_meta: MCP tool calls report the
		// turn's metadata document in `_meta`.
		if run.ClientMetadata != nil {
			clientMetadata := run.ClientMetadata
			options.MCPTurnMetadata = func() map[string]any {
				return turn.MCPTurnMetadataFromResponsesMetadata(
					clientMetadata[codexapi.ClientCodexTurnMetadataHeader],
					userInputRequested.Load(),
					doctor.Version(),
				)
			}
			options.MCPTurnRootTurnID = func() string {
				return turn.RootTurnIDFromResponsesMetadata(clientMetadata[codexapi.ClientCodexTurnMetadataHeader])
			}
		}
		if run.Config != nil {
			// Rust #60697: only REPL-backed MCP calls report the turn's configured
			// product attribution; unrelated servers never see it.
			options.MCPAppsProductSKU = strings.TrimSpace(firstNonEmpty(
				execStringFromAny(run.Config.Values["apps_mcp_product_sku"]),
				execStringFromAny(run.Config.Values["appsMcpProductSku"]),
				execStringFromAny(run.Config.Values["appsMCPProductSKU"]),
			))
		}
	}
	if run != nil && strings.TrimSpace(run.Model) != "" {
		// Forward the issuing model's confirmation-policy documents to actor MCP
		// calls (#41072); resolved from the same catalog as the turn model.
		info := execModelInfo(strings.TrimSpace(run.Model), run.Config)
		if info.ModelMessages != nil {
			options.ModelConfirmationPolicies = info.ModelMessages.ConfirmationPolicies
		}
	}
	// Guardian review sessions omit the confirmation-policies request metadata.
	options.SuppressActorConfirmationPolicies = req != nil && strings.EqualFold(strings.TrimSpace(req.Exec.Subcommand), "review")
	options.EnableAgents = run != nil && run.AgentController != nil
	if options.EnableAgents {
		options.AgentController = run.AgentController
		options.AgentExposure = run.AgentExposure
		options.AgentVersion = run.AgentVersion
		options.AgentNamespace = run.AgentNamespace
		options.AgentUsageHintText = run.AgentUsageHintText
		options.AgentWaitDefault = run.AgentWaitDefault
		options.AgentWaitMin = run.AgentWaitMin
		options.AgentWaitMax = run.AgentWaitMax
		options.AgentWaitConfigured = run.AgentWaitConfigured
		options.AgentHideSpawnMetadata = run.AgentHideSpawnMetadata
		options.AgentExposeSpawnModelOverrides = run.AgentExposeSpawnModelOverrides
		options.AgentExposeSpawnServiceTier = run.AgentExposeSpawnServiceTier
		options.AgentToolOverrides = run.AgentToolOverrides
		options.AgentRoles = run.AgentRoles
		options.AgentDefaults = run.AgentDefaults
		options.DisableWaitAgent = run.DisableWaitAgent
	}
	options.ExtraTools = goalExecutors
	return turn.BuildToolRouter(options)
}

func (r *Runner) configuredMCPRuntimeForConfig(cfg *config.Config, resolvedAuth ...*auth.ResolvedAuth) (*mcp.MCPService, []mcp.RuntimeToolInfo, []mcp.RuntimeConnector) {
	if r == nil || cfg == nil {
		return nil, nil, nil
	}
	if r.MCPService != nil || len(r.MCPTools) > 0 || len(r.MCPConnectors) > 0 {
		return r.MCPService, append([]mcp.RuntimeToolInfo(nil), r.MCPTools...), append([]mcp.RuntimeConnector(nil), r.MCPConnectors...)
	}
	var runtimeAuth *mcp.RuntimeAuth
	if len(resolvedAuth) > 0 && resolvedAuth[0] != nil {
		runtimeAuth = mcp.RuntimeAuthFromSnapshot(&resolvedAuth[0].Auth)
		if runtimeAuth != nil && cfg != nil {
			runtimeAuth = runtimeAuth.WithRuntimeProvider(runtimeauth.ProviderForHarness(r.CodexHome, cfg.Values, cfg.FeatureSettings(), cfg.ChatGPTBaseURL(), "codex-go"))
		}
	}
	runtimeConfig := mcp.RuntimeConfigFromValuesWithAuthRequirementsAndBinding(cfg.Values, r.CodexHome, runtimeAuth, cfg.Requirements, cfg.CloudConfigBinding())
	// Rust #64672 resolves local header-helper environment grants from the
	// configuration layers, not from the merged server table.
	runtimeConfig.ApplyHTTPHeadersHelperEnvGrants(cfg.HTTPHeadersHelperEnvGrants())
	if runtimeConfig == nil || len(runtimeConfig.Servers) == 0 {
		return nil, nil, nil
	}
	service := mcp.NewMCPService(runtimeConfig)
	response, err := service.ListStatusChecked(&mcp.MCPListServerStatusParams{
		Detail: &mcp.MCPServerStatusDetail{Mode: mcp.MCPServerStatusDetailToolsAndAuthOnly},
	})
	if err != nil || response == nil {
		return service, nil, nil
	}
	return service, mcp.RuntimeToolsFromStatuses(response.Data), nil
}

func (r *Runner) imageGenerationOptionsForRun(cfg *config.Config, resolvedAuth *auth.ResolvedAuth, providerID string, modelID string, threadID string, inputItems []any) (*turn.ImageGenerationOptions, error) {
	if r == nil || !r.UseResponsesAPI {
		return nil, nil
	}
	var snapshot *auth.AuthDotJSON
	if resolvedAuth != nil {
		snapshot = &resolvedAuth.Auth
	}
	provider, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil {
		return nil, err
	}
	runtimeProvider := model.CreateRuntimeProviderWithResidency(
		providerID,
		*provider,
		snapshot,
		managedResidencyForConfig(cfg),
	)
	modelInfo := model.NewBundledModelsManager().GetModelInfo(modelID, nil)
	if !imageGenerationStandaloneEnabled(*provider, runtimeProvider.Capabilities(), &modelInfo, snapshot, cfg.FeatureSettings()) {
		return nil, nil
	}
	apiProvider, err := runtimeProvider.APIProvider()
	if err != nil {
		return nil, err
	}
	authHeaders, err := runtimeProvider.APIAuth()
	if err != nil {
		return nil, err
	}
	return &turn.ImageGenerationOptions{
		SessionID:      threadID,
		CodexHome:      r.CodexHome,
		Provider:       apiProvider,
		Auth:           authHeaders,
		HTTPClient:     r.httpClientForConfig(cfg),
		InputItems:     append([]any(nil), inputItems...),
		GIFEnabled:     features.Enabled(cfg.FeatureSettings(), "image_generation_animation"),
		DeferExposure:  imageGenerationDeferExposureExec(cfg),
		PromptGuidance: turn.ImageGenerationPromptGuidanceForFeatures(cfg.FeatureSettings()),
	}, nil
}

// imageGenerationDeferExposureExec mirrors Rust's ImageGenerationSettings: the
// deferred exposure needs features.defer_image_generation and an image_gen
// namespace that Code Mode has not excluded.
func imageGenerationDeferExposureExec(cfg *config.Config) bool {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "defer_image_generation") {
		return false
	}
	for _, namespace := range cfg.CodeModeExcludedToolNamespaces() {
		if namespace == turn.ImageGenerationNamespace {
			return false
		}
	}
	return true
}

// execAllowlistPermitsHostedTool reports whether an explicit tool allowlist keeps
// a hosted tool. A nil allowlist leaves every tool available.
func execAllowlistPermitsHostedTool(allowed *[]string, toolType string) bool {
	if allowed == nil {
		return true
	}
	for _, name := range *allowed {
		if strings.EqualFold(strings.TrimSpace(name), toolType) {
			return true
		}
	}
	return false
}

func (r *Runner) hostedToolsForRun(cfg *config.Config, resolvedAuth *auth.ResolvedAuth, providerID string, modelID string, forceLiveWebSearch bool, permissions *config.SandboxPermissionProfileResolution, standaloneWebSearch *turn.WebSearchOptions, standaloneImageGeneration *turn.ImageGenerationOptions) ([]any, error) {
	if r == nil || !r.UseResponsesAPI {
		return nil, nil
	}
	var snapshot *auth.AuthDotJSON
	if resolvedAuth != nil {
		snapshot = &resolvedAuth.Auth
	}
	provider, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil {
		return nil, err
	}
	runtimeProvider := model.CreateRuntimeProviderForID(providerID, *provider, snapshot)
	modelInfo := model.NewBundledModelsManager().GetModelInfo(modelID, nil)
	capabilities := runtimeProvider.Capabilities()
	tools := []any{}
	if standaloneWebSearch == nil && !modelInfo.UseResponsesLite && capabilities.WebSearch && !execNativeSearchSuppressed(cfg, snapshot) {
		// The run's permission profile and the provider capabilities decide the
		// effective hosted search mode (Rust #62894).
		mode := execWebSearchModeForTurn(cfg, forceLiveWebSearch, permissions, capabilities.ExternalWebAccess)
		if hosted := turn.HostedWebSearchTool(mode, codexapi.SearchSettingsForMode(mode, execWebSearchToolConfig(cfg)), modelInfo.WebSearchToolType); hosted != nil {
			tools = append(tools, hosted)
		}
	}
	if standaloneImageGeneration == nil && imageGenerationHostedEnabledExec(*provider, capabilities, &modelInfo, snapshot, cfg.FeatureSettings()) {
		tools = append(tools, turn.HostedImageGenerationTool("png"))
	}
	return tools, nil
}

func imageGenerationStandaloneEnabled(provider model.ProviderInfo, capabilities model.ProviderCapabilities, info *model.ModelInfo, snapshot *auth.AuthDotJSON, featureSettings map[string]bool) bool {
	if info == nil {
		return false
	}
	if !capabilities.ImageGeneration {
		return false
	}
	if !modelInfoSupportsImageInputExec(info) {
		return false
	}
	if !features.Enabled(featureSettings, "image_generation") {
		return false
	}
	return imageGenerationStandaloneAuthEnabledExec(provider, snapshot)
}

func imageGenerationHostedEnabledExec(provider model.ProviderInfo, capabilities model.ProviderCapabilities, info *model.ModelInfo, snapshot *auth.AuthDotJSON, featureSettings map[string]bool) bool {
	if info == nil || info.UseResponsesLite {
		return false
	}
	if !capabilities.ImageGeneration {
		return false
	}
	if !modelInfoSupportsImageInputExec(info) {
		return false
	}
	if !features.Enabled(featureSettings, "image_generation") {
		return false
	}
	return imageGenerationAuthEnabledExec(provider, snapshot)
}

func imageGenerationStandaloneAuthEnabledExec(provider model.ProviderInfo, snapshot *auth.AuthDotJSON) bool {
	if provider.UsesOpenAIActorAuthorization() {
		return true
	}
	if snapshot == nil {
		return false
	}
	if authSnapshotUsesCodexBackendExec(snapshot) {
		return provider.RequiresOpenAIAuth || provider.IsOpenAI()
	}
	return false
}

func imageGenerationAuthEnabledExec(provider model.ProviderInfo, snapshot *auth.AuthDotJSON) bool {
	if provider.UsesOpenAIActorAuthorization() {
		return true
	}
	if snapshot == nil {
		return false
	}
	if authSnapshotUsesCodexBackendExec(snapshot) {
		return provider.RequiresOpenAIAuth || provider.IsOpenAI()
	}
	return provider.IsOpenAI() && snapshot.Mode() == "api-key"
}

func modelInfoSupportsImageInputExec(info *model.ModelInfo) bool {
	if info == nil {
		return false
	}
	for _, modality := range info.InputModalities {
		if strings.EqualFold(strings.TrimSpace(modality), "image") {
			return true
		}
	}
	return false
}

// execViewImageOptions mirrors Rust's view_image registration: the handler is
// installed whenever `features.view_image` is on (spec_plan.rs
// `if features.enabled(Feature::ViewImage)`), and the model's input modalities
// decide at call time whether the tool can run (view_image.rs rejects a model
// without image input). Hiding the tool for a text-only model would also hide
// it after a #44242 step-model switch to an image-capable model.
func execViewImageOptions(cwd string, info *model.ModelInfo, featureSettings map[string]bool) *tool.ViewImageOptions {
	if !features.Enabled(featureSettings, "view_image") {
		return nil
	}
	supportsImage := modelInfoSupportsImageInputExec(info)
	canRequestOriginalDetail := supportsImage && info.SupportsImageDetailOriginal
	// Rust's image_preparation::unified_image_budget_enabled hides image detail
	// values when the feature is on and the model is Responses Lite or accepts
	// original detail.
	unifiedImageBudget := features.Enabled(featureSettings, "unified_image_budget") &&
		info != nil && (info.UseResponsesLite || info.SupportsImageDetailOriginal)
	return &tool.ViewImageOptions{
		CWD:                      cwd,
		CanRequestOriginalDetail: canRequestOriginalDetail,
		UnifiedImageBudget:       unifiedImageBudget,
		SafeImageDecoder:         features.Enabled(featureSettings, "safe_image_decoder"),
		StepSettings: func() (tool.ViewImageStepSettings, bool) {
			return tool.ViewImageStepSettings{
				SupportsImageInput:       supportsImage,
				CanRequestOriginalDetail: canRequestOriginalDetail,
				UnifiedImageBudget:       unifiedImageBudget,
				SafeImageDecoder:         features.Enabled(featureSettings, "safe_image_decoder"),
			}, true
		},
	}
}

func authSnapshotUsesCodexBackendExec(snapshot *auth.AuthDotJSON) bool {
	if snapshot == nil {
		return false
	}
	switch snapshot.Mode() {
	case "chatgpt", "chatgptAuthTokens", "personal-access-token", "agent-identity":
		return true
	default:
		return false
	}
}

// systemBwrapWarning is injectable so the exec startup wiring can be pinned
// without depending on the host's bubblewrap installation. It takes the policy
// working directory the launcher probe resolves writable roots against (Rust
// #51211 passes the command's effective profile and `config.cwd`), so the
// cwd-less `sandbox.SystemBwrapWarning` stays as the compatibility entry point.
var systemBwrapWarning = sandbox.SystemBwrapWarningForCWD

// warnSink is the part of the exec event stream the startup warning uses.
type warnSink interface {
	Warning(message string)
}

// emitStartupBwrapWarning mirrors Rust exec: outside JSON mode, an exec run
// whose permission profile needs the platform sandbox reports why bubblewrap is
// missing or unusable.
func emitStartupBwrapWarning(req *Request, resolution *config.SandboxPermissionProfileResolution, sink warnSink) {
	if req != nil && req.Exec.JSON {
		return
	}
	if sink == nil || resolution == nil {
		return
	}
	if warning := systemBwrapWarning(resolution.Profile, requestCWD(req)); warning != "" {
		sink.Warning(warning)
	}
}

func resolveExecSandboxPermissionProfile(cfg *config.Config, req *Request) (*config.SandboxPermissionProfileResolution, error) {
	if cfg == nil {
		return nil, nil
	}
	return cfg.ResolveSandboxPermissionProfile(execSandboxProfileID(req), requestCWD(req))
}

func execSandboxProfileID(req *Request) string {
	if req == nil {
		return ""
	}
	if req.Exec.Shared.DangerouslyBypassApprovalsAndSandbox || req.Root.Shared.DangerouslyBypassApprovalsAndSandbox {
		return sandbox.BuiltInPermissionProfileDangerFullAccess
	}
	if value := strings.TrimSpace(req.Exec.Shared.Sandbox); value != "" {
		return value
	}
	return strings.TrimSpace(req.Root.Shared.Sandbox)
}

func sandboxPermissionProfileID(resolution *config.SandboxPermissionProfileResolution) string {
	if resolution == nil {
		return ""
	}
	return strings.TrimSpace(resolution.ID)
}

func sandboxPermissionProfile(resolution *config.SandboxPermissionProfileResolution) *sandbox.PermissionProfile {
	if resolution == nil || resolution.Profile == nil {
		return nil
	}
	return resolution.Profile
}

func effectiveExecApprovalPolicy(cfg *config.Config, req *Request) sandbox.AskForApproval {
	if req != nil && req.Exec.Subcommand == "review" {
		// Rust tasks/review.rs + 95aada11c4 (#38205): review delegates run
		// with approval policy `never`; approval-requiring commands are denied
		// inside the delegate instead of prompting or forwarding to the
		// parent session.
		return sandbox.ApprovalNever
	}
	if req != nil && (req.Exec.Shared.DangerouslyBypassApprovalsAndSandbox ||
		req.Root.Shared.DangerouslyBypassApprovalsAndSandbox) {
		return sandbox.ApprovalNever
	}
	if req != nil {
		for _, value := range []string{req.Exec.Shared.ApprovalPolicy, req.Root.Shared.ApprovalPolicy} {
			switch policy := sandbox.AskForApproval(strings.TrimSpace(value)); policy {
			case sandbox.ApprovalUnlessTrusted, sandbox.ApprovalOnRequest, sandbox.ApprovalGranular, sandbox.ApprovalNever:
				return policy
			}
		}
	}
	// Rust #63515: exec used to force `never` here, overriding configured
	// approvals. The thread now keeps its configured setting and only falls
	// back to the protocol default (`on-request`) when none is configured.
	if policy, ok := approvalPolicyFromConfigValue(stringConfigValue(cfg, "approval_policy")); ok {
		return policy
	}
	return sandbox.ApprovalOnRequest
}

// approvalPolicyFromConfigValue converts one configured approval policy string,
// treating the `on-failure` alias exactly like the protocol parse does.
func approvalPolicyFromConfigValue(value string) (sandbox.AskForApproval, bool) {
	switch policy := sandbox.AskForApproval(strings.TrimSpace(value)); policy {
	case sandbox.ApprovalUnlessTrusted, sandbox.ApprovalOnRequest, sandbox.ApprovalGranular, sandbox.ApprovalNever:
		return policy, true
	case "on-failure":
		return sandbox.ApprovalOnRequest, true
	}
	return "", false
}

// effectiveExecApprovalsReviewer resolves who reviews approval requests for
// this exec run (Rust #63515). `--approve-for-me` already arrives as a config
// override, so the configured value covers both cases, and an unset reviewer
// means the user, like the rest of the CLI.
func effectiveExecApprovalsReviewer(cfg *config.Config) string {
	value := firstNonEmpty(
		stringConfigValue(cfg, "approvals_reviewer"),
		stringConfigValue(cfg, "approvalsReviewer"),
	)
	if strings.TrimSpace(value) == "" {
		return string(config.ApprovalsReviewerUser)
	}
	return strings.TrimSpace(value)
}

// execApprovalPolicyExplicitByCLI reports whether this command line chose an
// approval policy, which a resume must not replace with the saved one.
func execApprovalPolicyExplicitByCLI(req *Request) bool {
	if req == nil {
		return false
	}
	return strings.TrimSpace(req.Exec.Shared.ApprovalPolicy) != "" ||
		strings.TrimSpace(req.Root.Shared.ApprovalPolicy) != ""
}

// execApprovalsReviewerExplicitByCLI reports whether this command line chose a
// reviewer (`--approve-for-me`) instead of inheriting the saved one.
func execApprovalsReviewerExplicitByCLI(req *Request) bool {
	if req == nil {
		return false
	}
	return req.Exec.Shared.ApproveForMe || req.Root.Shared.ApproveForMe
}

// resumeInheritedApprovals keeps a resumed thread's saved approval policy and
// reviewer when neither this run's flags nor its configuration selected one
// (Rust #63515 inherited_thread_permissions).
func resumeInheritedApprovals(cfg *config.Config, req *Request, state *execResumePermissionState, policy sandbox.AskForApproval, reviewer string) (sandbox.AskForApproval, string) {
	if state == nil || !state.Found {
		return policy, reviewer
	}
	explicitPolicy := execApprovalPolicyExplicitByCLI(req) || strings.TrimSpace(stringConfigValue(cfg, "approval_policy")) != ""
	if !explicitPolicy {
		if inherited, ok := approvalPolicyFromConfigValue(state.ApprovalPolicy); ok {
			policy = inherited
		}
	}
	explicitReviewer := execApprovalsReviewerExplicitByCLI(req) ||
		firstNonEmpty(stringConfigValue(cfg, "approvals_reviewer"), stringConfigValue(cfg, "approvalsReviewer")) != ""
	if !explicitReviewer && strings.TrimSpace(state.ApprovalsReviewer) != "" {
		reviewer = strings.TrimSpace(state.ApprovalsReviewer)
	}
	return policy, reviewer
}

func (r *Runner) agentForRun(cfg *config.Config, resolvedAuth *auth.ResolvedAuth, providerID string, storeOptions *auth.StoreOptions) (model.AgentRunner, error) {
	if r != nil && r.Agent != nil {
		return r.Agent, nil
	}
	if r != nil && r.UseResponsesAPI {
		var snapshot *auth.AuthDotJSON
		if resolvedAuth != nil {
			snapshot = &resolvedAuth.Auth
		}
		provider, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
		if err != nil {
			return nil, err
		}
		if snapshot == nil && provider.RequiresOpenAIAuth && !providerHasStandaloneAuth(*provider) {
			return nil, errors.New("OpenAI authentication is required; run `codex login` or set OPENAI_API_KEY")
		}
		runtimeProvider := model.CreateRuntimeProviderWithResidency(
			providerID,
			*provider,
			snapshot,
			managedResidencyForConfig(cfg),
		)
		agent, err := model.NewResponsesAgentRunnerFromRuntimeProviderWithAuth(providerID, runtimeProvider, r.httpClientForConfig(cfg), r.CodexHome, snapshot)
		if err != nil {
			return nil, err
		}
		agent.StoreOptions = storeOptions
		agent.AuthIssuer = cfg.ChatGPTBaseURL()
		agent.AgentIdentity = agentIdentityOptionsForExec(cfg)
		agent.EnableRequestCompression = features.Enabled(cfg.FeatureSettings(), "enable_request_compression")
		// Rust `ApiKeyCyberAccessPrograms::from_config` (#49714): the OpenAI
		// provider plus `api_key_cyber_access_programs`, with no model-discovery
		// conjunct.
		agent.ApiKeyCyberAccessPrograms = model.ApiKeyCyberAccessProgramsFromConfig(
			cfg.FeatureSettings(),
			firstNonEmpty(providerID, stringConfigValue(cfg, "model_provider"), model.OpenAIProviderID),
			runtimeProvider.Info(),
		)
		// Rust sets the process-wide enforce_residency from config; the exec
		// path mirrors it on every model request.
		agent.Residency = managedResidencyForConfig(cfg)
		// Rust installs the OTEL provider's metrics client on the model client,
		// so the model-side metrics (api requests, SSE events, websocket
		// requests) export when a metrics exporter is configured.
		if sink := r.otelMetricsSink(); sink != nil {
			agent.Metrics = sink
		}
		// The same provider feeds the model client's diagnostic records (Rust's
		// SessionTelemetry), so its SSE events reach the log and trace pipelines.
		agent.Telemetry = r.sessionTelemetryForRun()
		return agent, nil
	}
	return model.NewLocalAgentRunner(), nil
}

// execNeedsOpenAILogin mirrors Rust #65604: the built-in OpenAI provider with no
// endpoint override, no workload identity selection, and no resolved credential
// needs a login before the run can start. Any other provider either authenticates
// on its own or supplies credentials upstream.
func execNeedsOpenAILogin(cfg *config.Config, providerID string, resolvedAuth *auth.ResolvedAuth) bool {
	if strings.TrimSpace(providerID) != model.OpenAIProviderID || auth.IsWorkloadIdentitySelected() {
		return false
	}
	provider, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil || provider == nil {
		return false
	}
	if !provider.RequiresOpenAIAuth || strings.TrimSpace(provider.BaseURL) != "" {
		return false
	}
	return resolvedAuth == nil || resolvedAuth.Auth.Mode() == "unknown"
}

func providerHasStandaloneAuth(provider model.ProviderInfo) bool {
	return strings.TrimSpace(provider.EnvKey) != "" ||
		strings.TrimSpace(provider.ExperimentalBearerToken) != "" ||
		provider.Auth != nil
}

func agentIdentityOptionsForExec(cfg *config.Config) *model.AgentIdentityOptions {
	if cfg == nil || !cfg.FeatureSettings()["use_agent_identity"] {
		return nil
	}
	return &model.AgentIdentityOptions{
		Enabled:                   true,
		ChatGPTBaseURL:            cfg.ChatGPTBaseURL(),
		ForcedChatGPTWorkspaceIDs: cfg.ForcedChatGPTWorkspaceIDs(),
		SessionSource:             "cli",
	}
}

func (r *Runner) httpClientForConfig(cfg *config.Config) model.HTTPDoer {
	var base model.HTTPDoer
	if r != nil && r.HTTPClient != nil {
		base = r.HTTPClient
	} else {
		base = network.NewHTTPClient(cfg.RespectSystemProxyEnabled(), 0)
	}
	if cfg == nil {
		return base
	}
	// The run's published application network policy is enforced before the
	// request is issued, so a managed restriction applies to every transport the
	// run builds.
	policy := cfg.NetworkPolicy()
	if !policy.IsScoped() || !cfg.RestrictsApplicationTraffic() {
		return base
	}
	return &network.PolicyHTTPDoer{Policy: policy, Next: base}
}

// policyHTTPClientForConfig returns the exec runner's concrete HTTP client with
// the application network policy enforced by the client's own transport. Callers
// that need an *http.Client (the proactive ChatGPT token refresh, for example)
// use this instead of asserting a type on httpClientForConfig, whose policy-bound
// result is a model.HTTPDoer.
func (r *Runner) policyHTTPClientForConfig(cfg *config.Config) *http.Client {
	var base *http.Client
	if r != nil && r.HTTPClient != nil {
		if client, ok := r.HTTPClient.(*http.Client); ok {
			base = client
		}
	}
	if base == nil {
		respectProxy := false
		if cfg != nil {
			respectProxy = cfg.RespectSystemProxyEnabled()
		}
		base = network.NewHTTPClient(respectProxy, 0)
	}
	if cfg == nil {
		return base
	}
	policy := cfg.NetworkPolicy()
	if !policy.IsScoped() || !cfg.RestrictsApplicationTraffic() {
		return base
	}
	return network.PolicyHTTPClient(policy, base)
}

type execResumeContext struct {
	Record     *session.Record
	UserPrompt string
	ForkOnly   bool
}

func resumeInputItems(ctx *execResumeContext) []any {
	return resumeInputItemsWithPolicy(ctx, nil)
}

func resumeInputItemsWithPolicy(ctx *execResumeContext, policy *utils.TruncationPolicy) []any {
	if ctx == nil || ctx.Record == nil {
		return nil
	}
	return session.InputItemsFromRecord(ctx.Record, &session.HistoryBuildOptions{
		IncludeToolOutputs: true,
		CWD:                strings.TrimSpace(ctx.Record.Metadata.CWD),
		TruncationPolicy:   policy,
	})
}

// sessionStore opens the file-backed thread store with the same rollout-backed
// physical-history resolver the app server installs. A paginated fork keeps only
// its own items in the record and references the parent's rollout prefix, so
// without the resolver every read of such a thread fails and `exec resume` loses
// the inherited conversation (Rust RolloutReference materialization).
func (r *Runner) sessionStore() *session.Store {
	home := ""
	if r != nil {
		home = r.CodexHome
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	if r == nil {
		return store
	}
	store.SetPhysicalHistoryResolver(func(position session.HistoryPosition) (*session.ResolvedPhysicalHistory, error) {
		items, turns, err := rollout.ResolveHistoryPrefix(home, rollout.HistoryPosition{
			ThreadID:            string(position.ThreadID),
			EndOrdinalExclusive: position.EndOrdinalExclusive,
			EndByteOffset:       position.EndByteOffset,
		})
		if err != nil {
			return nil, err
		}
		return &session.ResolvedPhysicalHistory{Items: items, RolloutTurns: turns}, nil
	})
	return store
}

func execModelTruncationPolicy(info *model.ModelInfo) *utils.TruncationPolicy {
	if info == nil || info.TruncationPolicy.Limit <= 0 {
		return nil
	}
	return &utils.TruncationPolicy{
		Mode:  utils.PolicyMode(info.TruncationPolicy.Mode),
		Limit: int(info.TruncationPolicy.Limit),
	}
}

func resumePreviousResponseID(ctx *execResumeContext) string {
	// Rust only uses previous_response_id for an incremental request on the
	// same live WebSocket connection. A fresh-process resume reconstructs the
	// complete normalized rollout history instead of referencing an old server
	// response chain.
	return ""
}

// loadExecRunConfig assembles the run's effective config. A resumed
// conversation's saved working directory has already widened requestCWD, so
// project layers and cwd-derived defaults come from the resumed workspace
// (Rust #62194 applies resume settings ahead of config assembly).
func (r *Runner) loadExecRunConfig(req *Request, strictConfig bool) (*config.Config, error) {
	return config.LoadEffectiveWithOptions(r.CodexHome, &config.EffectiveOptions{
		RawOverrides:    mergedOverrides(req.Root.ConfigOverrides, req.Exec.ConfigOverrides),
		EnableFeatures:  req.Root.EnableFeatures,
		DisableFeatures: req.Root.DisableFeatures,
		CWD:             requestCWD(req),
		StrictConfig:    strictConfig,
		// `--ignore-user-config` has to reach the loader, not just the CLI
		// parser and the worktree conflict check: the user config file is the
		// thing the flag claims this run does not read.
		IgnoreUserConfig: req.Exec.IgnoreUserConfig,
	})
}

// execResumeRecordForRun resolves the conversation a `codex exec resume`
// continues. An unknown name or empty `--last` is None, matching Rust's
// resolve_resume_thread_id, so the run falls back to thread/start.
func (r *Runner) execResumeRecordForRun(req *Request) (*session.Record, error) {
	if req == nil || req.Exec.Subcommand != "resume" {
		return nil, nil
	}
	record, err := r.resolveExecResumeRecordForMethod(req, execThreadResumeMethod)
	if err != nil {
		if errors.Is(err, errExecResumeNoTarget) {
			return nil, nil
		}
		return nil, err
	}
	return record, nil
}

// applyExecResumeWorkingDirectory restores the saved working directory of a
// resumed conversation unless the caller passed an explicit one (Rust #62194).
func (r *Runner) applyExecResumeWorkingDirectory(req *Request, record *session.Record) {
	if record == nil || req == nil || req.Exec.Subcommand != "resume" {
		return
	}
	if strings.TrimSpace(req.Exec.Shared.CWD) != "" || strings.TrimSpace(req.Root.Shared.CWD) != "" {
		return
	}
	if saved := strings.TrimSpace(record.Metadata.CWD); filepath.IsAbs(saved) {
		req.Exec.Shared.CWD = saved
	}
}

// reportExecReviewSetupFailure publishes the terminal events Rust's exec client
// reports when a review target cannot be resolved (#66137). Rust announces the
// turn before Git runs, so a setup failure still ends the stream with an error
// and a failed turn instead of leaving `codex exec review --json` without a
// terminal event; the command keeps exiting with the same error.
func reportExecReviewSetupFailure(req *Request, stdout io.Writer, err error) error {
	if err == nil || req == nil || stdout == nil || !req.Exec.JSON || req.Exec.Subcommand != "review" {
		return err
	}
	kind := execInProcessErrorKind(err)
	sink := newExecEventSink(stdout, true)
	if emitErr := sink.Emit(protocol.ErrorEventWithKind(err.Error(), kind)); emitErr != nil {
		return err
	}
	if emitErr := sink.Emit(protocol.TurnFailedWithKind(err.Error(), kind)); emitErr != nil {
		return err
	}
	return err
}

func (r *Runner) promptForRequest(req *Request, cfg *config.Config, stdin io.Reader, stderr io.Writer) (string, *execResumeContext, error) {
	record, err := r.execResumeRecordForRun(req)
	if err != nil {
		return "", nil, err
	}
	return r.promptForRequestWithResume(req, cfg, record, stdin, stderr)
}

// promptForRequestWithResume builds the first prompt with an already resolved
// resume record, so config assembly and prompt resolution share one lookup.
func (r *Runner) promptForRequestWithResume(req *Request, cfg *config.Config, resumeRecord *session.Record, stdin io.Reader, stderr io.Writer) (string, *execResumeContext, error) {
	if req.Exec.Subcommand == "review" {
		prompt, _, err := review.BuildPromptFromOptionsWithStderr(req.Exec.Review, stdin, stderr, &review.GitDiffProvider{
			Dir: requestCWD(req),
		})
		if err != nil {
			return "", nil, err
		}
		return prompt, nil, nil
	}
	if req.Exec.Subcommand == "resume" {
		record := resumeRecord
		if record != nil && req.Exec.Resume.Prompt == "" && (len(req.Input) > 0 || len(req.AdditionalInputItems) > 0) {
			return "", &execResumeContext{Record: record}, nil
		}
		resumePrompt, err := resolveExecResumePrompt(req.Exec.Resume.Prompt, stdin, stderr)
		if err != nil {
			return "", nil, err
		}
		if record == nil {
			return resumePrompt, nil, nil
		}
		return resumePrompt, &execResumeContext{Record: record, UserPrompt: resumePrompt}, nil
	}
	if req.Exec.Subcommand == "fork" {
		promptArg := strings.TrimSpace(req.Exec.Fork.Prompt)
		forkOnly := execForkOnlyRequest(req)
		if forkOnly && len(requestImagePaths(req)) > 0 {
			return "", nil, errors.New("Forking with images requires a prompt")
		}
		if forkOnly && (strings.TrimSpace(req.Exec.OutputSchema) != "" || strings.TrimSpace(req.Exec.LastMessageFile) != "") {
			return "", nil, errors.New("Forking with output options requires a prompt")
		}
		if forkOnly && req.Exec.Ephemeral {
			return "", nil, errors.New("Ephemeral forks require a prompt")
		}
		promptText := ""
		if !forkOnly && promptArg != "" {
			var err error
			promptText, err = resolveExecResumePrompt(promptArg, stdin, stderr)
			if err != nil {
				return "", nil, err
			}
		} else if !forkOnly && len(req.Input) == 0 && len(req.AdditionalInputItems) == 0 {
			if promptArg == "" {
				promptArg = "-"
			}
			var err error
			promptText, err = resolveExecResumePrompt(promptArg, stdin, stderr)
			if err != nil {
				return "", nil, err
			}
		}
		resumeReq := *req
		resumeReq.Exec.Subcommand = "resume"
		resumeReq.Exec.Resume = cli.ExecResumeOptions{
			SessionID: strings.TrimSpace(req.Exec.Fork.SessionID),
			All:       true,
		}
		source, err := r.resolveExecResumeRecordForMethod(&resumeReq, execThreadForkMethod)
		if err != nil {
			if errors.Is(err, errExecResumeNoTarget) {
				return "", nil, fmt.Errorf("Session not found: %s", strings.TrimSpace(req.Exec.Fork.SessionID))
			}
			return "", nil, err
		}
		if source.Archived {
			return "", nil, fmt.Errorf("session %s is archived", source.ID)
		}
		store := r.sessionStore()
		now := r.now().UTC()
		forked, err := store.ForkRecord(source, session.ForkOptions{
			Mode:      session.ForkAll,
			Ephemeral: req.Exec.Ephemeral,
			Now:       now,
		})
		if err != nil {
			return "", nil, err
		}
		forked.Metadata.CWD = requestCWD(req)
		forked.Metadata.Model = effectiveModel(req, cfg)
		provider, providerErr := effectiveProvider(req, cfg)
		if providerErr != nil {
			_ = store.Delete(forked.ID)
			return "", nil, providerErr
		}
		if provider != "" {
			forked.Metadata.ModelProvider = provider
		}
		forked.Metadata.Source = execSessionSource(req)
		forked.Metadata.ThreadSource = execThreadSource(req)
		forked.Metadata.Originator = execAgentOriginator(req)
		forked.Metadata.CLIVersion = doctor.Version()
		if !req.Exec.Ephemeral {
			if err := store.Save(forked); err != nil {
				return "", nil, err
			}
			if err := r.createExecRollout(forked, now); err != nil {
				_ = store.Delete(forked.ID)
				return "", nil, err
			}
		}
		if forkOnly {
			return "", &execResumeContext{Record: forked, ForkOnly: true}, nil
		}
		return promptText, &execResumeContext{Record: forked, UserPrompt: promptText}, nil
	}
	if req.Exec.Prompt == "" && (len(req.Input) > 0 || len(req.AdditionalInputItems) > 0) {
		return "", nil, nil
	}
	resolved, err := prompt.ResolveRootPrompt(req.Exec.Prompt, stdin, stderr)
	return resolved, nil, err
}

func execForkOnlyRequest(req *Request) bool {
	return req != nil && req.Exec.Subcommand == "fork" && strings.TrimSpace(req.Exec.Fork.Prompt) == "" && len(req.Input) == 0 && len(req.AdditionalInputItems) == 0
}

func resolveExecResumePrompt(promptArg string, stdin io.Reader, stderr io.Writer) (string, error) {
	return prompt.ResolveExecPrompt(promptArg, stdin, stderr)
}

func execAdditionalInputIdentity(items []any) string {
	if len(items) == 0 {
		return ""
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return fmt.Sprintf("additional-input-items:%d", len(items))
	}
	return string(encoded)
}

func requestTurnUserInputs(req *Request) []turn.TurnUserInput {
	inputs := cloneTurnUserInputs(req.Input)
	for _, path := range requestImagePaths(req) {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		inputs = append(inputs, turn.TurnUserInput{Type: "localImage", Path: path})
	}
	return inputs
}

func requestImagePaths(req *Request) []string {
	if req == nil {
		return nil
	}
	images := make([]string, 0, len(req.Root.Shared.Images)+len(req.Exec.Shared.Images)+len(req.Exec.Fork.Images))
	images = append(images, req.Root.Shared.Images...)
	images = append(images, req.Exec.Shared.Images...)
	images = append(images, req.Exec.Fork.Images...)
	return images
}

func cloneTurnUserInputs(values []turn.TurnUserInput) []turn.TurnUserInput {
	if len(values) == 0 {
		return nil
	}
	out := make([]turn.TurnUserInput, len(values))
	for i := range values {
		out[i] = values[i]
		out[i].TextElements = append([]turn.TextElement(nil), values[i].TextElements...)
		if values[i].Detail != nil {
			detail := *values[i].Detail
			out[i].Detail = &detail
		}
	}
	return out
}

func userMessageInputItemFromTurnInputs(prompt string, inputs []turn.TurnUserInput, cwd string, responseItemID ...string) any {
	content := inputContentBlocksFromTurnInputs(prompt, inputs, cwd)
	if len(content) == 0 {
		return nil
	}
	item := map[string]any{
		"type":    "message",
		"role":    "user",
		"content": content,
	}
	if len(responseItemID) > 0 && strings.TrimSpace(responseItemID[0]) != "" {
		item["id"] = strings.TrimSpace(responseItemID[0])
	}
	return item
}

func UserMessageInputItemFromTurnInputs(prompt string, inputs []turn.TurnUserInput, cwd string, responseItemID ...string) any {
	return userMessageInputItemFromTurnInputs(prompt, inputs, cwd, responseItemID...)
}

func isLocalAgentRunner(agent model.AgentRunner) bool {
	_, ok := agent.(*model.LocalAgentRunner)
	return ok
}

func isResponsesAgentRunner(agent model.AgentRunner) bool {
	_, ok := agent.(*model.ResponsesAgentRunner)
	return ok
}

func newExecUserItemUUID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

func execInputItemsContainAdmittedUserMessage(items []any, admittedUUID string) bool {
	want := strings.TrimSpace(admittedUUID)
	if want == "" {
		return false
	}
	for _, item := range items {
		raw, ok := item.(map[string]any)
		if ok && strings.TrimSpace(execStringFromAny(raw["id"])) == protocol.AdmittedUserInputItemID(want) {
			return true
		}
	}
	return false
}

func inputContentBlocksFromTurnInputs(prompt string, inputs []turn.TurnUserInput, cwd string) []map[string]any {
	content := []map[string]any{}
	if text := strings.TrimSpace(prompt); text != "" {
		content = append(content, map[string]any{"type": "input_text", "text": text})
	}
	imageIndex := 0
	audioIndex := 0
	for i := range inputs {
		input := inputs[i]
		inputType := strings.TrimSpace(input.Type)
		if text := strings.TrimSpace(input.Text); text != "" {
			content = append(content, map[string]any{"type": "input_text", "text": text})
			continue
		}
		if fileID := strings.TrimSpace(input.FileID); fileID != "" && strings.EqualFold(inputType, "audio") {
			audioIndex++
			content = append(content, map[string]any{"type": "input_audio", "file_id": fileID})
			continue
		}
		if fileID := strings.TrimSpace(input.FileID); fileID != "" && (inputType == "" || strings.EqualFold(inputType, "image")) {
			imageIndex++
			content = append(content, map[string]any{"type": "input_image", "file_id": fileID, "detail": inputDetail(input)})
			continue
		}
		if imageURL := strings.TrimSpace(input.URL); imageURL != "" && (inputType == "" || strings.EqualFold(inputType, "image")) {
			imageIndex++
			content = append(content, inputImageContentBlock(imageURL, inputDetail(input)))
			continue
		}
		if audioURL := strings.TrimSpace(input.URL); audioURL != "" && strings.EqualFold(inputType, "audio") {
			audioIndex++
			content = append(content, map[string]any{"type": "input_audio", "audio_url": audioURL})
			continue
		}
		if path := strings.TrimSpace(input.Path); path != "" && (inputType == "" || strings.EqualFold(inputType, "localImage")) {
			imageIndex++
			content = append(content, execLocalImageInputContentBlocks(input, cwd, imageIndex)...)
			continue
		}
		if path := strings.TrimSpace(input.Path); path != "" && strings.EqualFold(inputType, "localAudio") {
			audioIndex++
			content = append(content, execLocalAudioInputContentBlocks(input, cwd, audioIndex)...)
		}
	}
	return content
}

func inputImageContentBlock(imageURL string, detail string) map[string]any {
	if strings.TrimSpace(detail) == "" {
		detail = "high"
	}
	return map[string]any{"type": "input_image", "image_url": imageURL, "detail": detail}
}

func inputDetail(input turn.TurnUserInput) string {
	if input.Detail != nil && strings.TrimSpace(*input.Detail) != "" {
		return strings.TrimSpace(*input.Detail)
	}
	return "high"
}

func localImageInputContentBlocks(path string, cwd string, detail string, imageIndex int) []map[string]any {
	resolvedPath := path
	if !filepath.IsAbs(resolvedPath) && strings.TrimSpace(cwd) != "" {
		resolvedPath = filepath.Join(cwd, resolvedPath)
	}
	resolvedPath = filepath.Clean(resolvedPath)
	// Rust #61962 reads every client local image through the bounded reader.
	data, err := turn.ReadLocalImageBytes(resolvedPath)
	if err != nil {
		return []map[string]any{{
			"type": "input_text",
			"text": turn.LocalImageReadErrorText(path, err),
		}}
	}
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return []map[string]any{{
			"type": "input_text",
			"text": fmt.Sprintf("Codex could not decode the local image at `%s`: %v", path, err),
		}}
	}
	mimeType := imageFormatMIME(format)
	if mimeType == "" {
		return []map[string]any{{
			"type": "input_text",
			"text": fmt.Sprintf("Codex does not support the local image format at `%s`: %s", path, format),
		}}
	}
	return []map[string]any{
		{"type": "input_text", "text": fmt.Sprintf("<image name=[Image #%d] path=\"%s\">", imageIndex, path)},
		inputImageContentBlock(dataURLFromBytes(mimeType, data), detail),
		{"type": "input_text", "text": "</image>"},
	}
}

func execLocalImageInputContentBlocks(input turn.TurnUserInput, cwd string, imageIndex int) []map[string]any {
	path := strings.TrimSpace(input.Path)
	detail := inputDetail(input)
	if input.LocalMediaResolved {
		if input.LocalImageError != "" {
			return []map[string]any{{"type": "input_text", "text": input.LocalImageError}}
		}
		return []map[string]any{
			{"type": "input_text", "text": fmt.Sprintf("<image name=[Image #%d] path=\"%s\">", imageIndex, path)},
			inputImageContentBlock(dataURLFromBytes("image/png", input.LocalImageBytes), detail),
			{"type": "input_text", "text": "</image>"},
		}
	}
	return localImageInputContentBlocks(path, cwd, detail, imageIndex)
}

func execLocalAudioInputContentBlocks(input turn.TurnUserInput, cwd string, audioIndex int) []map[string]any {
	path := strings.TrimSpace(input.Path)
	if input.LocalMediaResolved {
		if input.LocalAudioError != "" {
			return []map[string]any{{"type": "input_text", "text": input.LocalAudioError}}
		}
		return []map[string]any{
			{"type": "input_text", "text": fmt.Sprintf("<audio name=[Audio #%d] path=\"%s\">", audioIndex, path)},
			{"type": "input_audio", "audio_url": input.LocalAudioURL},
			{"type": "input_text", "text": "</audio>"},
		}
	}
	return []map[string]any{{"type": "input_audio", "audio_url": path}}
}

func imageFormatMIME(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "png":
		return "image/png"
	case "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	default:
		return ""
	}
}

func dataURLFromBytes(mimeType string, data []byte) string {
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func turnUserInputsSummary(inputs []turn.TurnUserInput) string {
	parts := []string{}
	for i := range inputs {
		input := inputs[i]
		if text := strings.TrimSpace(input.Text); text != "" {
			parts = append(parts, text)
			continue
		}
		if url := strings.TrimSpace(input.URL); url != "" {
			parts = append(parts, "Attached image: "+url)
			continue
		}
		if path := strings.TrimSpace(input.Path); path != "" {
			parts = append(parts, "Attached local image: "+path)
		}
	}
	return strings.Join(parts, "\n")
}

func requestCWD(req *Request) string {
	if req == nil {
		return processWorkingDirectory()
	}
	if req.Exec.Shared.CWD != "" {
		return req.Exec.Shared.CWD
	}
	if req.Root.Shared.CWD != "" {
		return req.Root.Shared.CWD
	}
	return processWorkingDirectory()
}

// processWorkingDirectory returns the absolute default cwd used when the
// request does not set one. Config path facts require an absolute base, and
// Rust's exec defaults to the process current_dir rather than ".".
func processWorkingDirectory() string {
	workingDir, err := os.Getwd()
	if err != nil || strings.TrimSpace(workingDir) == "" {
		return "."
	}
	return workingDir
}

// execStartupInputItems ports Rust's exec startup input items: the developer
// permissions instructions (codex_prompts::PermissionsInstructions) followed by
// the user environment context block. includeEnvironmentContextTime forwards the
// include_environment_context_time switch (#52164) to the environment context
// writer; see execEnvironmentContext.
func execStartupInputItems(
	req *Request,
	permissions *config.SandboxPermissionProfileResolution,
	promptOptions sandbox.PermissionPromptProfileOptions,
	now time.Time,
	includeEnvironmentContextTime bool,
	utcDate bool,
) ([]any, error) {
	items := make([]any, 0, 2)
	if item := developerMessageInputItem(execPermissionsInstructions(req, permissions, promptOptions)); item != nil {
		items = append(items, item)
	}
	environmentContext, err := execEnvironmentContext(req, permissions, now, includeEnvironmentContextTime, utcDate)
	if err != nil {
		return nil, err
	}
	if item := model.UserMessageInputItem(environmentContext); item != nil {
		items = append(items, item)
	}
	return items, nil
}

func developerMessageInputItem(text string) any {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	return map[string]any{
		"type": "message",
		"role": "developer",
		"content": []map[string]any{{
			"type": "input_text",
			"text": text,
		}},
	}
}

func mergeExecContextInstructions(req *Request, startup []any) []any {
	var beforePermissions, afterPermissions []string
	if req != nil {
		beforePermissions = appendExecContextPart(beforePermissions, req.AdditionalInstructions)
		if body := req.HostSkillsInstructions; strings.TrimSpace(body) != "" {
			beforePermissions = append(beforePermissions, prompt.SkillsInstructionsOpenTag+body+prompt.SkillsInstructionsCloseTag)
		}
		if instructions := execCollaborationInstructions(req.CollaborationMode); instructions != "" {
			afterPermissions = append(afterPermissions, "<collaboration_mode>"+instructions+"</collaboration_mode>")
		}
		if body := req.PluginInstructions; strings.TrimSpace(body) != "" {
			afterPermissions = append(afterPermissions, "<plugins_instructions>"+body+"</plugins_instructions>")
		}
	}
	permissions := ""
	rest := startup
	if len(startup) > 0 {
		if text, ok := developerMessageText(startup[0]); ok {
			permissions = text
			rest = startup[1:]
		}
	}
	parts := append(beforePermissions, permissions)
	parts = append(parts, afterPermissions...)
	combined := strings.Join(nonEmptyExecContextParts(parts), "")
	if combined == "" {
		return startup
	}
	out := make([]any, 0, len(rest)+1)
	out = append(out, developerMessageInputItem(combined))
	out = append(out, rest...)
	return out
}

func appendExecContextPart(parts []string, value string) []string {
	if strings.TrimSpace(value) == "" {
		return parts
	}
	return append(parts, strings.TrimSpace(value))
}

func nonEmptyExecContextParts(parts []string) []string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			out = append(out, part)
		}
	}
	return out
}

func execCollaborationInstructions(collaboration map[string]any) string {
	if settings, ok := collaboration["settings"].(map[string]any); ok {
		return strings.TrimSpace(execStringFromAny(settings["developer_instructions"]))
	}
	return ""
}

func appendExecDeferredToolsContext(items []any, namespaces map[string]string, format contextfrag.DeferredNamespaceFormat) []any {
	fragment, _, _ := contextfrag.DeferredToolsStateFragmentWithReport(namespaces, nil, false, format)
	rendered := contextfrag.Render(fragment)
	if rendered == nil || strings.TrimSpace(rendered.Content) == "" {
		return items
	}
	out := append([]any(nil), items...)
	for i, item := range out {
		if text, ok := developerMessageText(item); ok {
			out[i] = developerMessageInputItem(text + rendered.Content)
			return out
		}
	}
	return insertExecDeveloperItemsBeforeUser(out, developerMessageInputItem(rendered.Content))
}

// execDeferredToolsFormat mirrors Rust #65680: the names-only hint applies when
// the omit_tool_namespace_descriptions feature is on.
func execDeferredToolsFormat(cfg *config.Config) contextfrag.DeferredNamespaceFormat {
	if cfg != nil && features.Enabled(cfg.FeatureSettings(), "omit_tool_namespace_descriptions") {
		return contextfrag.DeferredNamespacesNamesOnly
	}
	return contextfrag.DeferredNamespacesWithDescriptions
}

func developerMessageText(item any) (string, bool) {
	message, ok := item.(map[string]any)
	if !ok || message["type"] != "message" || message["role"] != "developer" {
		return "", false
	}
	content, ok := message["content"].([]map[string]any)
	if !ok || len(content) != 1 || content[0]["type"] != "input_text" {
		return "", false
	}
	text, ok := content[0]["text"].(string)
	return text, ok
}

func insertExecDeveloperItemsBeforeUser(items []any, additions ...any) []any {
	insertAt := len(items)
	for i, item := range items {
		message, ok := item.(map[string]any)
		if ok && message["type"] == "message" && message["role"] == "user" {
			insertAt = i
			break
		}
	}
	valid := additions[:0]
	for _, addition := range additions {
		if addition != nil {
			valid = append(valid, addition)
		}
	}
	if len(valid) == 0 {
		return items
	}
	out := make([]any, 0, len(items)+len(valid))
	out = append(out, items[:insertAt]...)
	out = append(out, valid...)
	out = append(out, items[insertAt:]...)
	return out
}

// execPermissionsInstructions ports Rust's permissions instructions fragment
// (codex_prompts::PermissionsInstructions) using the resolved permission
// profile, the approval policy, and the turn's feature flags.
func execPermissionsInstructions(
	req *Request,
	permissions *config.SandboxPermissionProfileResolution,
	promptOptions sandbox.PermissionPromptProfileOptions,
) string {
	var profile *sandbox.PermissionProfile
	if permissions != nil {
		profile = permissions.Profile
	}
	body := sandbox.BuildPermissionPromptForProfile(profile, absoluteRequestCWD(req), promptOptions)
	return sandbox.RenderPermissionInstructions(body)
}

// execEnvironmentContext renders the startup <environment_context> user block.
// The <current_date>/<timezone> pair is gated by include_environment_context_time
// (#52164, upstream 8c818cbed4). Rust has one environment-context constructor
// shared by every surface, codex exec included:
// core/src/context/world_state/environment.rs:43-75 builds it (:64-67 filters the
// timezone) and :261-306 body() emits the flat single-environment <cwd>/<shell>
// shape mirrored here, while core/src/session/world_state.rs:281-292 passes no
// date when the flag is off. push_optional_element (environment.rs:357-368)
// writes nothing for a None value, so with the flag off both elements disappear
// entirely instead of rendering as empty elements. An unset flag is true
// (core/src/config/mod.rs:4161).
func execEnvironmentContext(req *Request, permissions *config.SandboxPermissionProfileResolution, now time.Time, includeEnvironmentContextTime bool, utcDate bool) (string, error) {
	cwd := absoluteRequestCWD(req)
	filesystem, err := execFileSystemContext(req, permissions)
	if err != nil {
		return "", fmt.Errorf("render exec filesystem context: %w", err)
	}
	shell := defaultEnvironmentShellName()
	if now.IsZero() {
		now = time.Now()
	}
	var b strings.Builder
	b.WriteString("<environment_context>\n")
	fmt.Fprintf(&b, "  <cwd>%s</cwd>\n", xmlEscape(cwd))
	fmt.Fprintf(&b, "  <shell>%s</shell>\n", xmlEscape(shell))
	if includeEnvironmentContextTime {
		timezone := execEnvironmentTimezoneName(now)
		if utcDate {
			fmt.Fprintf(&b, "  <current_date_utc>%s</current_date_utc>\n", xmlEscape(now.UTC().Format("2006-01-02")))
		} else {
			fmt.Fprintf(&b, "  <current_date>%s</current_date>\n", xmlEscape(now.Format("2006-01-02")))
		}
		fmt.Fprintf(&b, "  <timezone>%s</timezone>\n", xmlEscape(timezone))
	}
	fmt.Fprintf(&b, "  %s\n", filesystem)
	b.WriteString("</environment_context>")
	return b.String(), nil
}

func absoluteRequestCWD(req *Request) string {
	cwd := requestCWD(req)
	if strings.TrimSpace(cwd) == "" {
		cwd = "."
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return filepath.Clean(cwd)
	}
	return filepath.Clean(abs)
}

func defaultEnvironmentShellName() string {
	if runtime.GOOS == "windows" {
		return "powershell"
	}
	if shell := strings.TrimSpace(os.Getenv("SHELL")); shell != "" {
		return filepath.Base(shell)
	}
	return "bash"
}

func execFileSystemContext(req *Request, permissions *config.SandboxPermissionProfileResolution) (string, error) {
	cwd := absoluteRequestCWD(req)
	profile := sandboxPermissionProfile(permissions)
	roots := []string(nil)
	if permissions != nil {
		roots = append(roots, permissions.WorkspaceRoots...)
	}
	if len(roots) == 0 {
		roots = []string{cwd}
	}
	return sandbox.RenderFileSystemContext(profile, cwd, roots)
}

func xmlEscape(value string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(value)); err != nil {
		return value
	}
	return b.String()
}

func loadOutputSchema(path string) (any, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, &prompt.DirectExitError{Text: fmt.Sprintf("Failed to read output schema file %s: %v", path, ioErrorMessage(err))}
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, &prompt.DirectExitError{Text: fmt.Sprintf("Output schema file %s is not valid JSON: %v", path, err)}
	}
	return value, nil
}

// ioErrorMessage mirrors Rust's io::Error Display, which reports only the
// underlying reason; Go's *os.PathError would otherwise repeat the path that
// the caller already printed.
func ioErrorMessage(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	// Rust prints io::Error, so the platform text carries the " (os error N)"
	// suffix instead of Go's syscall wording.
	if text, ok := rustOSErrorMessage(err); ok {
		return errors.New(text)
	}
	return err
}

func baseInstructionsForConfig(cfg *config.Config, cwd string) (string, error) {
	if path := stringConfigValue(cfg, "model_instructions_file"); path != "" {
		// Rust resolves the path against the effective cwd and prints the
		// absolute path in both of its errors.
		resolved := path
		if !filepath.IsAbs(resolved) && strings.TrimSpace(cwd) != "" {
			resolved = filepath.Clean(filepath.Join(cwd, resolved))
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			return "", fmt.Errorf("failed to read model instructions file %s: %w", resolved, ioErrorMessage(err))
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			return "", fmt.Errorf("model instructions file is empty: %s", resolved)
		}
		return text, nil
	}
	return stringConfigValue(cfg, "instructions"), nil
}

func baseInstructionsForRequest(req *Request, cfg *config.Config) (string, error) {
	if req != nil && req.Exec.Subcommand == "review" {
		return review.ReviewPrompt, nil
	}
	instructions, err := baseInstructionsForConfig(cfg, requestCWD(req))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(instructions) == "" {
		// Rust falls back to the selected ModelInfo's instructions, which may be
		// a model-specific model_messages.instructions_template. ModelInstructions
		// retains the generic embedded prompt as the catalog's final fallback.
		modelInfo := execModelInfo(effectiveModel(req, cfg), cfg)
		return modelInfo.ModelInstructions(""), nil
	}
	return instructions, nil
}

// execPromptCacheKey applies the run's prompt-cache-key policy (#55587). An
// omitted key is the empty string because the Responses payload elides it.
func execPromptCacheKey(req *Request, sessionDerived string) string {
	if req == nil {
		return sessionDerived
	}
	key, ok := req.PromptCacheKey.Resolve(sessionDerived)
	if !ok {
		return ""
	}
	return key
}

func newThreadID() string {
	// Match Rust ThreadId::new(): fresh threads receive a UUIDv7. In
	// particular, the ID must not be derived from the prompt because it is also
	// used as the Responses prompt_cache_key and must not be shared by separate
	// sessions that happen to start with identical text.
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

func deterministicTurnID(prompt string) string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

func uint64Pointer(value uint64) *uint64 { return &value }

func boolPointer(value bool) *bool { return &value }

func execHistoryInitialization(req *Request) string {
	if req != nil {
		if initialization := strings.TrimSpace(req.HistoryInitialization); initialization != "" {
			return initialization
		}
	}
	if req != nil && req.Exec.Subcommand == "resume" {
		return string(session.HistoryInitializationColdResume)
	}
	if req != nil && req.Exec.Subcommand == "fork" {
		return string(session.HistoryInitializationColdFork)
	}
	return string(session.HistoryInitializationNew)
}

func mergedOverrides(root, exec []string) []string {
	out := make([]string, 0, len(root)+len(exec))
	out = append(out, root...)
	out = append(out, exec...)
	return out
}

func emitFinalEventsFromAgentResult(sink *execEventSink, result *turn.AgentLoopResult, compactedThisTurn bool) error {
	if err := emitCompletedResponseEvents(sink, result); err != nil {
		return err
	}
	if err := sink.flushRawTools(); err != nil {
		return err
	}
	usage := agentUsageForResult(result)
	return sink.Emit(protocol.TurnCompleted(protocol.Usage{
		InputTokens:           usage.InputTokens,
		CachedInputTokens:     usage.CachedInputTokens,
		CacheWriteInputTokens: usage.CacheWriteInputTokens,
		OutputTokens:          usage.OutputTokens,
		ReasoningOutputTokens: usage.ReasoningOutputTokens,
	}))
}

// emitCompletedResponseEvents publishes a settled response's items, tool
// lifecycles, and turn diff without a terminal event. Rust records conversation
// items before TurnWork::accept_response fails the turn, so a turn refused after
// its response was accepted still reports that response.
func emitCompletedResponseEvents(sink *execEventSink, result *turn.AgentLoopResult) error {
	if sink == nil {
		return errors.New("event sink is nil")
	}
	if result == nil || result.Response == nil {
		return errors.New("agent response is nil")
	}
	executionIndex := 0
	todoLists := &execTodoListState{}
	for _, response := range result.ModelResponses() {
		if response == nil {
			continue
		}
		toolItemCount := 0
		for i := range response.Items {
			item := response.Items[i]
			if err := sink.observeAgentItem(item); err != nil {
				return err
			}
			if isToolAgentItemForExecEvents(&item) {
				toolItemCount++
				continue
			}
			if sink.encoder != nil && item.Type == "tool_search_call" {
				if item.Execution == "client" {
					toolItemCount++
				}
				continue
			}
			protocolItem := protocolItemFromStreamAgentItem(&item)
			if protocolItem.ID == "" {
				continue
			}
			if err := sink.Emit(protocol.ItemCompleted(protocolItem)); err != nil {
				return err
			}
		}
		toolExecutions := execToolExecutionsForResponse(result.ToolExecutions, executionIndex, toolItemCount)
		// Rust #66223 replays the completed turn's items so a spawn whose live
		// notification was lost still reaches the JSONL stream.
		for i := range toolExecutions {
			if err := sink.collectSubAgentSpawnFromExecution(&toolExecutions[i]); err != nil {
				return err
			}
		}
		for i := range toolExecutions {
			for _, event := range eventsFromToolCallExecution(&toolExecutions[i]) {
				if err := sink.Emit(event); err != nil {
					return err
				}
			}
		}
		for i := range toolExecutions {
			execution := &toolExecutions[i]
			if isPlanUpdateExecution(&toolExecutions[i]) {
				for _, event := range todoLists.eventsForPlanUpdate(&toolExecutions[i]) {
					if err := sink.Emit(event); err != nil {
						return err
					}
				}
				sink.preferTypedTool(execution.Invocation.CallID)
				continue
			}
			if event, ok := eventFromToolOutputExecution(&toolExecutions[i]); ok {
				if err := sink.Emit(event); err != nil {
					return err
				}
			}
			if err := sink.emitLocalToolDetails(execution); err != nil {
				return err
			}
			sink.emitTurnDiffForExecution(&toolExecutions[i])
		}
		executionIndex += len(toolExecutions)
		if len(response.Items) == 0 && strings.TrimSpace(response.Message) != "" {
			item := protocol.AgentMessageItem("agent-message", response.Message)
			if err := sink.Emit(protocol.ItemCompleted(item)); err != nil {
				return err
			}
		}
	}
	for executionIndex < len(result.ToolExecutions) {
		if err := sink.collectSubAgentSpawnFromExecution(&result.ToolExecutions[executionIndex]); err != nil {
			return err
		}
		if isPlanUpdateExecution(&result.ToolExecutions[executionIndex]) {
			for _, event := range todoLists.eventsForPlanUpdate(&result.ToolExecutions[executionIndex]) {
				if err := sink.Emit(event); err != nil {
					return err
				}
			}
			sink.preferTypedTool(result.ToolExecutions[executionIndex].Invocation.CallID)
			executionIndex++
			continue
		}
		for _, event := range eventsFromToolExecution(&result.ToolExecutions[executionIndex]) {
			if err := sink.Emit(event); err != nil {
				return err
			}
		}
		if err := sink.emitLocalToolDetails(&result.ToolExecutions[executionIndex]); err != nil {
			return err
		}
		sink.emitTurnDiffForExecution(&result.ToolExecutions[executionIndex])
		executionIndex++
	}
	if event, ok := todoLists.completionEvent(); ok {
		if err := sink.Emit(event); err != nil {
			return err
		}
	}
	return nil
}

func isToolAgentItemForExecEvents(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	switch item.Type {
	case "function_call", "custom_tool_call":
		return true
	default:
		return false
	}
}

func agentUsageForResult(result *turn.AgentLoopResult) model.AgentUsage {
	if result == nil {
		return model.AgentUsage{}
	}
	usage := result.Usage
	if usage == (model.AgentUsage{}) && result.Response != nil {
		usage = result.Response.Usage
	}
	return usage
}

func blendedHumanTokenTotal(usage model.AgentUsage) int64 {
	cachedInput := usage.CachedInputTokens
	if cachedInput < 0 {
		cachedInput = 0
	}
	nonCachedInput := usage.InputTokens - cachedInput
	if nonCachedInput < 0 {
		nonCachedInput = 0
	}
	output := usage.OutputTokens
	if output < 0 {
		output = 0
	}
	return nonCachedInput + output
}

func formatIntWithSeparators(value int64) string {
	if value < 0 {
		return "-" + formatIntWithSeparators(-value)
	}
	text := fmt.Sprintf("%d", value)
	if len(text) <= 3 {
		return text
	}
	first := len(text) % 3
	if first == 0 {
		first = 3
	}
	var out strings.Builder
	out.Grow(len(text) + (len(text)-1)/3)
	out.WriteString(text[:first])
	for i := first; i < len(text); i += 3 {
		out.WriteByte(',')
		out.WriteString(text[i : i+3])
	}
	return out.String()
}

func writeHumanConfigSummary(stderr io.Writer, req *Request, cfg *config.Config, promptSummary string, threadID string, modelID string, providerID string, approvalPolicy sandbox.AskForApproval, permissions *config.SandboxPermissionProfileResolution, reasoningEffort string) {
	if stderr == nil {
		return
	}
	fmt.Fprintf(stderr, "gcode v%s\n", execHumanVersion())
	fmt.Fprintln(stderr, "--------")
	fmt.Fprintf(stderr, "workdir: %s\n", absoluteRequestCWD(req))
	fmt.Fprintf(stderr, "model: %s\n", displayHumanConfigValue(modelID, "default"))
	fmt.Fprintf(stderr, "provider: %s\n", displayHumanConfigValue(providerID, model.OpenAIProviderID))
	fmt.Fprintf(stderr, "approval: %s\n", approvalPolicy)
	fmt.Fprintf(stderr, "sandbox: %s\n", execHumanSandboxSummary(permissions, requestCWD(req)))
	fmt.Fprintf(stderr, "reasoning effort: %s\n", displayHumanConfigValue(reasoningEffort, "none"))
	fmt.Fprintf(stderr, "reasoning summaries: %s\n", displayHumanConfigValue(effectiveReasoningSummary(cfg), "none"))
	fmt.Fprintf(stderr, "session id: %s\n", threadID)
	fmt.Fprintln(stderr, "--------")
	fmt.Fprintln(stderr, "user")
	fmt.Fprintln(stderr, promptSummary)
}

func execHumanVersion() string {
	return "dev"
}

func displayHumanConfigValue(value string, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}

func execHumanSandboxSummary(resolution *config.SandboxPermissionProfileResolution, cwd string) string {
	profile := sandboxPermissionProfile(resolution)
	if profile == nil {
		return "read-only"
	}
	convention := utils.NativePathConvention()
	cwdURI, err := utils.FromAbsoluteNativePath(cwd, convention)
	if err != nil {
		// Rust #45852 summarizes the profile directly; keep the legacy tag only
		// when the working directory cannot be represented as an executor path.
		return sandbox.SandboxPolicyTag(profile.LegacySandboxPolicy(), cwd)
	}
	var roots []*utils.PathURI
	if resolution != nil {
		for _, root := range resolution.WorkspaceRoots {
			uri, rootErr := utils.FromAbsoluteNativePath(root, convention)
			if rootErr != nil {
				continue
			}
			roots = append(roots, uri)
		}
	}
	if len(roots) == 0 {
		roots = []*utils.PathURI{cwdURI}
	}
	return sandbox.SummarizePermissionProfile(profile, cwdURI, roots)
}

func effectiveReasoningSummary(cfg *config.Config) string {
	return firstNonEmpty(
		stringConfigValue(cfg, "model_reasoning_summary"),
		stringConfigValue(cfg, "modelReasoningSummary"),
		stringConfigValue(cfg, "reasoning_summary"),
		stringConfigValue(cfg, "reasoningSummary"),
	)
}

// writeHumanFinalMessage mirrors Rust's final-output pair
// (event_processor_with_human_output.rs print_final_output): a non-terminal
// stdout always receives the reply, while a fully interactive run only repeats
// the reply when the transcript did not already render it.
func writeHumanFinalMessage(stdout io.Writer, stderr io.Writer, message string, rendered bool, label string) error {
	if message == "" {
		return nil
	}
	if !(isTerminalWriter(stdout) && isTerminalWriter(stderr)) {
		_, err := fmt.Fprintln(stdout, message)
		return err
	}
	if rendered {
		return nil
	}
	_, err := fmt.Fprintf(stderr, "%s\n%s\n", label, message)
	return err
}

// writeLastMessageFile mirrors event_processor.rs handle_last_message: a failed
// write is reported and ignored, and a turn without an agent message still
// writes an empty file and warns.
func writeLastMessageFile(stderr io.Writer, path string, message string, hasMessage bool) {
	if err := os.WriteFile(path, []byte(message), 0o600); err != nil && stderr != nil {
		fmt.Fprintf(stderr, "Failed to write last message file %q: %v\n", path, ioErrorMessage(err))
	}
	if !hasMessage && stderr != nil {
		fmt.Fprintf(stderr, "Warning: no last agent message; wrote empty content to %s\n", path)
	}
}

// writeBoundLastMessageFile writes through the handle opened before the turn.
// A failed or redirected write is reported and ignored, matching the existing
// last-message contract.
func writeBoundLastMessageFile(stderr io.Writer, output *execserver.BoundOutput, path string, message string, hasMessage bool) {
	if err := output.Write([]byte(message)); err != nil && stderr != nil {
		fmt.Fprintf(stderr, "Failed to write last message file %q: %v\n", path, ioErrorMessage(err))
	}
	if !hasMessage && stderr != nil {
		fmt.Fprintf(stderr, "Warning: no last agent message; wrote empty content to %s\n", path)
	}
}

func isTerminalWriter(writer io.Writer) bool {
	if writer == nil {
		return false
	}
	if terminal, ok := writer.(interface{ IsTerminal() bool }); ok {
		return terminal.IsTerminal()
	}
	// Rust checks std::io::stdout().is_terminal(), so the bare process streams
	// must be probed through the console instead of only through wrappers.
	if file, ok := writer.(*os.File); ok {
		return prompt.IsTerminalFile(file)
	}
	return false
}

func finalMessageForAgentResult(result *turn.AgentLoopResult) (string, bool) {
	if result == nil {
		return "", false
	}
	responses := result.ModelResponses()
	for i := len(responses) - 1; i >= 0; i-- {
		if message, ok := finalMessageFromAgentResponse(responses[i]); ok {
			return message, true
		}
	}
	return finalMessageFromAgentResponse(result.Response)
}

// finalMessageForExecTurn mirrors Rust's task_complete projection for Plan
// mode: a pure proposed-plan response remains in model history but is not a
// final agent message. Any visible prose outside the tags remains the final
// message.
func finalMessageForExecTurn(req *Request, result *turn.AgentLoopResult) (string, bool) {
	message, ok := finalMessageForAgentResult(result)
	if !ok || !execRequestPlanMode(req) {
		return message, ok
	}
	visible, _, proposedPlan := splitExecProposedPlanText(message)
	if !proposedPlan {
		return message, true
	}
	visible = strings.TrimSpace(visible)
	return visible, visible != ""
}

func finalMessageForRequest(req *Request, result *turn.AgentLoopResult) (string, bool) {
	message, ok := finalMessageForAgentResult(result)
	if !ok {
		return message, ok
	}
	if req != nil && req.Exec.Subcommand == "review" {
		return review.RenderOutputText(review.ParseOutputEvent(message)), true
	}
	return message, true
}

func finalMessageFromAgentResponse(response *model.AgentResponse) (string, bool) {
	if response == nil {
		return "", false
	}
	if response.Message != "" {
		return response.Message, true
	}
	for i := len(response.Items) - 1; i >= 0; i-- {
		item := response.Items[i]
		if item.Type == "" || item.Type == "agent_message" {
			return item.Text, true
		}
	}
	for i := len(response.Items) - 1; i >= 0; i-- {
		item := response.Items[i]
		if item.Type == "plan" {
			return item.Text, true
		}
	}
	return "", false
}

func eventsFromAgentResponse(threadID string, response *model.AgentResponse, executions []turn.ToolExecutionResult, streamEvents []protocol.ThreadEvent) []protocol.ThreadEvent {
	events := []protocol.ThreadEvent{
		protocol.ThreadStarted(threadID),
		protocol.TurnStarted(),
	}
	events = append(events, streamEvents...)
	todoLists := &execTodoListState{}
	for i := range executions {
		if isPlanUpdateExecution(&executions[i]) {
			events = append(events, todoLists.eventsForPlanUpdate(&executions[i])...)
			continue
		}
		events = append(events, eventsFromToolExecution(&executions[i])...)
	}
	for _, item := range response.Items {
		if item.Type == "" || item.Type == "agent_message" {
			completed := protocol.AgentMessageItemWithPhase(item.ID, item.Text, agentMessagePhase(&item))
			completed.ContentFormat = protocol.CloneAgentMessageFormat(item.ContentFormat)
			completed.Rendering = item.Rendering.Clone()
			events = append(events, protocol.ItemCompleted(completed))
		}
	}
	if event, ok := todoLists.completionEvent(); ok {
		events = append(events, event)
	}
	events = append(events, protocol.TurnCompleted(protocol.Usage{
		InputTokens:           response.Usage.InputTokens,
		CachedInputTokens:     response.Usage.CachedInputTokens,
		CacheWriteInputTokens: response.Usage.CacheWriteInputTokens,
		OutputTokens:          response.Usage.OutputTokens,
		ReasoningOutputTokens: response.Usage.ReasoningOutputTokens,
	}))
	return events
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func cloneMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func protocolItemFromStreamAgentItem(item *model.AgentItem) protocol.ThreadItem {
	if item == nil {
		return protocol.ThreadItem{}
	}
	switch item.Type {
	case "hook_prompt":
		return protocol.ExecHookPromptItem(item.ID)
	case "function_call_output":
		if item.Name == "" || item.CallID != "" {
			return protocol.ThreadItem{}
		}
		return protocol.ExecFunctionCallOutputItem(item.ID, protocol.ExecToolName(item.Namespace, item.Name))
	case "tool_search_call", "web_search_call":
		return protocolWebSearchItemFromAgentItem(item)
	case "function_call", "custom_tool_call":
		return protocol.ToolCallItemWithCallID(
			firstNonEmpty(item.ID, "tool-call-"+safeSessionItemID(item.CallID)),
			item.CallID,
			firstNonEmpty(item.Name, item.Namespace, item.Type),
			firstNonEmpty(item.Arguments, item.Input),
		)
	case "", "agent_message":
		completed := protocol.AgentMessageItemWithPhase(firstNonEmpty(item.ID, "agent-message"), item.Text, agentMessagePhase(item))
		completed.ContentFormat = protocol.CloneAgentMessageFormat(item.ContentFormat)
		completed.Rendering = item.Rendering.Clone()
		return completed
	case "reasoning":
		summary := reasoningSummaryStrings(item.Data)
		content := reasoningContentStrings(item.Data)
		if len(summary) == 0 && len(content) == 0 {
			return protocol.ThreadItem{}
		}
		return protocol.ThreadItem{
			ID:      firstNonEmpty(item.ID, "reasoning"),
			Type:    "reasoning",
			Summary: summary,
			Content: content,
			Text:    reasoningSummaryText(item.Data),
		}
	case "image_generation_call":
		return protocolImageGenerationItemFromAgentItem(item)
	default:
		return protocol.ThreadItem{
			ID:   firstNonEmpty(item.ID, item.CallID),
			Type: item.Type,
			Text: firstNonEmpty(item.Text, item.Arguments, item.Input),
		}
	}
}

func agentMessagePhase(item *model.AgentItem) string {
	if item == nil {
		return ""
	}
	for _, key := range []string{"phase", "messagePhase", "message_phase"} {
		if value, ok := item.Data[key].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func streamAgentItemLooksLikeMCP(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(item.Namespace), mcp.LegacyMCPToolNamePrefix) ||
		strings.HasPrefix(strings.TrimSpace(item.Name), mcp.LegacyMCPToolNamePrefix)
}

func streamAgentItemLooksLikeWebSearch(item *model.AgentItem) bool {
	return item != nil &&
		strings.TrimSpace(item.Namespace) == turn.WebSearchNamespace &&
		strings.TrimSpace(item.Name) == turn.WebSearchRunTool
}

func streamAgentItemLooksLikeCollaboration(item *model.AgentItem) bool {
	if item == nil || (item.Type != "function_call" && item.Type != "custom_tool_call") {
		return false
	}
	namespace := strings.TrimSpace(item.Namespace)
	if namespace == multiagent.MultiAgentV1Namespace || namespace == multiagent.MultiAgentV2Namespace {
		return true
	}
	name := strings.TrimSpace(item.Name)
	return strings.HasPrefix(name, multiagent.MultiAgentV1Namespace+".") ||
		strings.HasPrefix(name, multiagent.MultiAgentV2Namespace+".")
}

func invocationLooksLikeMCP(invocation *tool.Invocation) bool {
	return invocation != nil && strings.HasPrefix(
		strings.TrimSpace(invocation.ToolName.Namespace),
		mcp.LegacyMCPToolNamePrefix,
	)
}

func protocolWebSearchItemFromAgentItem(item *model.AgentItem) protocol.ThreadItem {
	if item == nil {
		return protocol.ThreadItem{}
	}
	query, action := webSearchActionFromAgentItem(item)
	return protocol.WebSearchItemWithResults(
		firstNonEmpty(item.ID, item.CallID, "web-search"),
		query,
		action,
		webSearchResultsFromAgentItem(item),
	)
}

// webSearchResultsFromAgentItem forwards the structured results a search item
// carries, keeping Rust's absent-vs-empty distinction.
func webSearchResultsFromAgentItem(item *model.AgentItem) *[]any {
	if item == nil {
		return nil
	}
	if values, ok := item.Search["results"].([]any); ok {
		if values == nil {
			return nil
		}
		cloned := make([]any, len(values))
		copy(cloned, values)
		return &cloned
	}
	return nil
}

func webSearchActionFromAgentItem(item *model.AgentItem) (string, map[string]any) {
	if item == nil {
		return "", map[string]any{"type": "other"}
	}
	search := cloneMap(item.Search)
	if len(search) == 0 {
		search = responseArgumentsMapForExecEvents(item.Arguments)
	}
	if nested, ok := search["action"].(map[string]any); ok {
		action := cloneMap(nested)
		action = webSearchActionWithDefault(action)
		return firstNonEmpty(webSearchActionDetail(action), execStringFromAny(search["query"])), action
	}
	query := execStringFromAny(search["query"])
	queries := stringListFromAny(search["queries"])
	if query != "" || len(queries) > 0 {
		action := map[string]any{"type": "search"}
		if query != "" {
			action["query"] = query
		}
		if len(queries) > 0 {
			action["queries"] = queries
		}
		return webSearchActionDetail(action), action
	}
	url := execStringFromAny(search["url"])
	pattern := execStringFromAny(search["pattern"])
	if url != "" && pattern != "" {
		action := map[string]any{"type": "find_in_page", "url": url, "pattern": pattern}
		return webSearchActionDetail(action), action
	}
	if url != "" {
		action := map[string]any{"type": "open_page", "url": url}
		return webSearchActionDetail(action), action
	}
	return "", map[string]any{"type": "other"}
}

// webSearchActionDetail mirrors Rust's `codex_core::web_search::
// web_search_action_detail`: the human-readable detail a web search item
// reports as its `query`, which is the URL for a page action and the pattern
// and URL pair for a find-in-page action.
func webSearchActionDetail(action map[string]any) string {
	switch execStringFromAny(action["type"]) {
	case "search":
		if query := execStringFromAny(action["query"]); query != "" {
			return query
		}
		queries := stringListFromAny(action["queries"])
		if len(queries) == 0 {
			return ""
		}
		first := queries[0]
		if len(queries) > 1 && first != "" {
			return first + " ..."
		}
		return first
	case "open_page":
		return execStringFromAny(action["url"])
	case "find_in_page":
		pattern := execStringFromAny(action["pattern"])
		url := execStringFromAny(action["url"])
		switch {
		case pattern != "" && url != "":
			return "'" + pattern + "' in " + url
		case pattern != "":
			return "'" + pattern + "'"
		case url != "":
			return url
		default:
			return ""
		}
	default:
		return ""
	}
}

func responseArgumentsMapForExecEvents(arguments string) map[string]any {
	if strings.TrimSpace(arguments) == "" {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(arguments), &out); err != nil {
		return nil
	}
	return out
}

func webSearchActionWithDefault(action map[string]any) map[string]any {
	if len(action) == 0 {
		return map[string]any{"type": "other"}
	}
	if execStringFromAny(action["type"]) == "" {
		action["type"] = "other"
	}
	return action
}

func stringListFromAny(value any) []string {
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			text := execStringFromAny(item)
			if text != "" {
				out = append(out, text)
			}
		}
		return out
	default:
		return nil
	}
}

func protocolImageGenerationItemFromAgentItem(item *model.AgentItem) protocol.ThreadItem {
	if item == nil {
		return protocol.ThreadItem{}
	}
	data := item.Data
	result := firstNonEmpty(execStringFromAny(data["result"]), strings.TrimSpace(item.Text))
	status := model.NormalizeImageGenerationStatus(firstNonEmpty(strings.TrimSpace(item.Status), execStringFromAny(data["status"])), result)
	revisedPrompt := firstNonEmpty(execStringFromAny(data["revisedPrompt"]), execStringFromAny(data["revised_prompt"]))
	savedPath := firstNonEmpty(execStringFromAny(data["savedPath"]), execStringFromAny(data["saved_path"]))
	transparentBackground := execBoolPtrFromAny(firstExecAny(data, "transparentBackground", "transparent_background"))
	generationID := execStringPtrFromAny(firstExecAny(data, "generationId", "generation_id"))
	imageMetadata := codexapi.StoredImageMetadata(firstExecAny(data, "imageMetadata", "image_metadata"))
	built := protocol.ImageGenerationItemWithMetadata(firstNonEmpty(item.ID, item.CallID, "image-generation"), status, revisedPrompt, savedPath, transparentBackground, generationID, imageMetadata)
	// Rust #38024: usage-limit failures ride on the item as a typed failure.
	if failure := data["failure"]; failure != nil {
		if built.Metadata == nil {
			built.Metadata = map[string]any{}
		}
		built.Metadata["failure"] = failure
	}
	return built
}

func firstExecAny(data map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, ok := data[key]; ok {
			return value
		}
	}
	return nil
}

func reasoningSummaryText(data map[string]any) string {
	values := reasoningSummaryStrings(data)
	if len(values) == 0 {
		return ""
	}
	return strings.Join(values, "\n")
}

func reasoningSummaryStrings(data map[string]any) []string {
	if data == nil {
		return nil
	}
	return reasoningStringsFromKeys(data, "summary")
}

// reasoningContentStrings reads a reasoning item's raw content, mirroring the
// app-server protocol's `reasoningContent`/`content` mapping.
func reasoningContentStrings(data map[string]any) []string {
	if data == nil {
		return nil
	}
	return reasoningStringsFromKeys(data, "reasoningContent", "content")
}

func reasoningStringsFromKeys(data map[string]any, keys ...string) []string {
	var value any
	var ok bool
	for _, key := range keys {
		if value, ok = data[key]; ok {
			break
		}
	}
	if !ok {
		return nil
	}
	switch typed := value.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		return []string{typed}
	case []string:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if strings.TrimSpace(item) != "" {
				out = append(out, item)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			switch value := item.(type) {
			case string:
				if strings.TrimSpace(value) != "" {
					out = append(out, value)
				}
			case map[string]any:
				if text, ok := value["text"].(string); ok && strings.TrimSpace(text) != "" {
					out = append(out, text)
				}
			}
		}
		return out
	default:
		return nil
	}
}

type execTodoListState struct {
	id    string
	items []protocol.TodoItem
}

func (s *execTodoListState) eventsForPlanUpdate(execution *turn.ToolExecutionResult) []protocol.ThreadEvent {
	if s == nil || execution == nil || execution.Output == nil {
		return nil
	}
	items := todoItemsFromPlanUpdateOutput(execution.Output)
	if s.id == "" {
		s.id = todoListIDFromPlanUpdateExecution(execution)
		s.items = append([]protocol.TodoItem(nil), items...)
		return []protocol.ThreadEvent{protocol.ItemStarted(protocol.TodoListItem(s.id, s.items))}
	}
	s.items = append([]protocol.TodoItem(nil), items...)
	return []protocol.ThreadEvent{protocol.ItemUpdated(protocol.TodoListItem(s.id, s.items))}
}

func (s *execTodoListState) completionEvent() (protocol.ThreadEvent, bool) {
	if s == nil || s.id == "" {
		return protocol.ThreadEvent{}, false
	}
	items := append([]protocol.TodoItem(nil), s.items...)
	return protocol.ItemCompleted(protocol.TodoListItem(s.id, items)), true
}

func todoListIDFromPlanUpdateExecution(execution *turn.ToolExecutionResult) string {
	if execution == nil || execution.Invocation == nil {
		return "todo-list"
	}
	if execution.Output != nil {
		if id := firstNonEmpty(
			execStringFromAny(execution.Output.Data["item_id"]),
			execStringFromAny(execution.Output.Data["itemId"]),
		); id != "" {
			return id
		}
	}
	return "todo-list-" + safeSessionItemID(execution.Invocation.CallID)
}

func eventsFromToolExecution(execution *turn.ToolExecutionResult) []protocol.ThreadEvent {
	if isViewImageExecution(execution) {
		return nil
	}
	if isExecWebSearchExecution(execution) {
		query, action, results := webSearchActionFromToolExecution(execution)
		return []protocol.ThreadEvent{protocol.ItemCompleted(protocol.WebSearchItemWithResults(
			firstNonEmpty(execution.Invocation.CallID, "web-search"),
			query,
			action,
			results,
		))}
	}
	if execution != nil && execution.Invocation != nil && execution.Output != nil && execution.Invocation.ToolName.Name == tool.CodeModeExecToolName {
		// Rust keeps nested code-mode tool calls inside the outer exec delegate
		// boundary. They are observable in the exec result and rollout trace, but
		// are not emitted as top-level SDK command/file/MCP items.
		return nil
	}
	if isPlanUpdateExecution(execution) {
		todoLists := &execTodoListState{}
		events := todoLists.eventsForPlanUpdate(execution)
		if event, ok := todoLists.completionEvent(); ok {
			events = append(events, event)
		}
		return events
	}
	events := eventsFromToolCallExecution(execution)
	if event, ok := eventFromToolOutputExecution(execution); ok {
		events = append(events, event)
	}
	return events
}

func isExecWebSearchExecution(execution *turn.ToolExecutionResult) bool {
	return execution != nil && isExecWebSearchInvocation(execution.Invocation)
}

func webSearchActionFromToolExecution(execution *turn.ToolExecutionResult) (string, map[string]any, *[]any) {
	if execution == nil || execution.Output == nil {
		return "", map[string]any{"type": "other"}, nil
	}
	action, _ := execution.Output.Data["web_search_action"].(map[string]any)
	action = cloneMap(action)
	switch execStringFromAny(action["type"]) {
	case "openPage":
		action["type"] = "open_page"
	case "findInPage":
		action["type"] = "find_in_page"
	}
	query := execStringFromAny(action["query"])
	if query == "" {
		if queries := stringListFromAny(action["queries"]); len(queries) != 0 {
			query = queries[0]
		}
	}
	action = webSearchActionWithDefault(action)
	return firstNonEmpty(webSearchActionDetail(action), query), action, webSearchResultsFromToolExecution(execution)
}

// webSearchResultsFromToolExecution mirrors Rust's `results: item.results`
// forwarding (#46319): the structured results attached by the search backend
// reach the exec JSON event, while a search without results omits the field.
func webSearchResultsFromToolExecution(execution *turn.ToolExecutionResult) *[]any {
	if execution == nil || execution.Output == nil {
		return nil
	}
	values, ok := execution.Output.Data["web_search_results"].([]any)
	if !ok || values == nil {
		return nil
	}
	cloned := make([]any, len(values))
	copy(cloned, values)
	return &cloned
}

func eventsFromToolCallExecution(execution *turn.ToolExecutionResult) []protocol.ThreadEvent {
	if execution == nil || execution.Invocation == nil {
		return nil
	}
	if isViewImageExecution(execution) {
		return nil
	}
	if isExecWebSearchExecution(execution) {
		return []protocol.ThreadEvent{protocol.ItemStarted(protocol.WebSearchItem(
			firstNonEmpty(execution.Invocation.CallID, "web-search"),
			"",
			map[string]any{"type": "other"},
		))}
	}
	if isCollabExecution(execution) {
		item := collabToolCallProtocolItem(execution, "in_progress")
		return []protocol.ThreadEvent{protocol.ItemStarted(item)}
	}
	if isCollaborationExecution(execution) {
		// Rust's TypeScript SDK currently exposes v2 wait_agent as a
		// collab_tool_call, but does not surface the other v2 collaboration
		// functions as generic public SDK items.
		return nil
	}
	if isMCPExecution(execution) {
		item := mcpToolCallProtocolItem(execution, "in_progress")
		return []protocol.ThreadEvent{protocol.ItemStarted(item)}
	}
	if execution.Invocation.Payload.Kind == tool.PayloadToolSearch {
		return nil
	}
	if execution.Invocation.ToolName.Name == tool.CodeModeExecToolName {
		return nil
	}
	if execution.Invocation.ToolName.Namespace == "" && execution.Invocation.ToolName.Name == "wait" {
		return nil
	}
	if isWriteStdinExecution(execution) {
		return nil
	}
	if isCommandExecution(execution) {
		item := commandExecutionProtocolItem(execution, "in_progress")
		return []protocol.ThreadEvent{protocol.ItemStarted(item)}
	}
	if isPlanUpdateExecution(execution) {
		return nil
	}
	if isFileChangeExecution(execution) {
		item := protocol.FileChangeItem(
			"file-change-"+safeSessionItemID(execution.Invocation.CallID),
			fileChangesFromToolOutput(execution.Output),
			"in_progress",
		)
		item.EnvironmentCwd = execEnvironmentCWD(execution.Output)
		autoApproved := true
		item.AutoApproved = &autoApproved
		return []protocol.ThreadEvent{protocol.ItemStarted(item)}
	}
	if isApplyPatchExecution(execution) {
		return nil
	}
	callID := execution.Invocation.CallID
	toolName := execution.Invocation.ToolName.Key()
	input := toolInvocationText(execution.Invocation)
	return []protocol.ThreadEvent{
		protocol.ItemStarted(protocol.ToolCallItemWithCallID("tool-call-"+safeSessionItemID(callID), callID, toolName, input)),
		protocol.ItemCompleted(protocol.ToolCallItemWithCallID("tool-call-"+safeSessionItemID(callID), callID, toolName, input)),
	}
}

func eventFromToolOutputExecution(execution *turn.ToolExecutionResult) (protocol.ThreadEvent, bool) {
	if execution == nil || execution.Invocation == nil || execution.Output == nil {
		return protocol.ThreadEvent{}, false
	}
	if isViewImageExecution(execution) {
		return protocol.ThreadEvent{}, false
	}
	if isExecWebSearchExecution(execution) {
		query, action, results := webSearchActionFromToolExecution(execution)
		return protocol.ItemCompleted(protocol.WebSearchItemWithResults(
			firstNonEmpty(execution.Invocation.CallID, "web-search"),
			query,
			action,
			results,
		)), true
	}
	if isPlanUpdateExecution(execution) {
		items := todoItemsFromPlanUpdateOutput(execution.Output)
		return protocol.ItemCompleted(protocol.TodoListItem("todo-list-"+safeSessionItemID(execution.Invocation.CallID), items)), true
	}
	if execution.Invocation.Payload.Kind == tool.PayloadToolSearch {
		return protocol.ThreadEvent{}, false
	}
	if execution.Invocation.ToolName.Name == tool.CodeModeExecToolName {
		return protocol.ThreadEvent{}, false
	}
	if execution.Invocation.ToolName.Namespace == "" && execution.Invocation.ToolName.Name == "wait" {
		return protocol.ThreadEvent{}, false
	}
	if isFileChangeExecution(execution) {
		changes := fileChangesFromToolOutput(execution.Output)
		status := fileChangeStatusFromToolOutput(execution.Output)
		item := protocol.FileChangeItemWithOutput(
			"file-change-"+safeSessionItemID(execution.Invocation.CallID),
			changes,
			status,
			execStringFromAny(execution.Output.Data["stdout"]),
			firstNonEmpty(execStringFromAny(execution.Output.Data["stderr"]), execution.Output.Error),
		)
		item.EnvironmentCwd = execEnvironmentCWD(execution.Output)
		return protocol.ItemCompleted(item), true
	}
	if isApplyPatchExecution(execution) {
		return protocol.ThreadEvent{}, false
	}
	if isCollabExecution(execution) {
		return protocol.ItemCompleted(collabToolCallProtocolItem(execution, collabToolCallStatusFromOutput(execution.Output))), true
	}
	if isCollaborationExecution(execution) {
		return protocol.ThreadEvent{}, false
	}
	if isMCPExecution(execution) {
		return protocol.ItemCompleted(mcpToolCallProtocolItem(execution, mcpToolCallStatusFromOutput(execution.Output))), true
	}
	if isWriteStdinExecution(execution) {
		if _, running := intFromAny(execution.Output.Data["process_id"]); running {
			return protocol.ThreadEvent{}, false
		}
		if _, exited := intFromAny(execution.Output.Data["exit_code"]); exited {
			return protocol.ItemCompleted(commandExecutionProtocolItemFromOutput(execution.Output, "completed")), true
		}
	}
	if isCommandExecution(execution) {
		if _, running := intFromAny(execution.Output.Data["process_id"]); running {
			return protocol.ThreadEvent{}, false
		}
		return protocol.ItemCompleted(commandExecutionProtocolItem(execution, commandExecutionStatusFromOutput(execution.Output))), true
	}
	callID := execution.Invocation.CallID
	toolName := execution.Invocation.ToolName.Key()
	return protocol.ItemCompleted(protocol.ToolOutputItemWithCallID("tool-output-"+safeSessionItemID(callID), callID, toolName, execution.Output.Body, execution.Output.Success, cloneEventMetadata(execution.Output.Data))), true
}

func isViewImageExecution(execution *turn.ToolExecutionResult) bool {
	return execution != nil && execution.Invocation != nil && execution.Invocation.ToolName.Key() == tool.ViewImageToolName
}

func cloneEventMetadata(metadata map[string]any) map[string]any {
	if len(metadata) == 0 {
		return nil
	}
	out := make(map[string]any, len(metadata))
	for key, value := range metadata {
		out[key] = value
	}
	return out
}

func isPlanUpdateExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil || execution.Invocation == nil || execution.Output == nil {
		return false
	}
	if execution.Invocation.ToolName.Key() != "update_plan" && execution.Output.ToolName.Key() != "update_plan" {
		return false
	}
	marker, _ := execution.Output.Data["planUpdate"].(bool)
	return marker
}

func isCommandExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil || execution.Invocation == nil || execution.Output == nil {
		return false
	}
	if !tool.IsShellCommandToolName(execution.Invocation.ToolName) {
		return false
	}
	if _, ok := intFromAny(execution.Output.Data["exit_code"]); ok {
		return true
	}
	if _, ok := intFromAny(execution.Output.Data["process_id"]); ok {
		return true
	}
	if strings.TrimSpace(execStringFromAny(execution.Output.Data["approval_decision"])) != "" {
		return true
	}
	return !execution.Output.Success && strings.Contains(strings.ToLower(outputBodyText(execution.Output)), "approval policy is never")
}

func outputBodyText(output *tool.Output) string {
	if output == nil {
		return ""
	}
	return output.Body
}

func isWriteStdinExecution(execution *turn.ToolExecutionResult) bool {
	return execution != nil && execution.Invocation != nil && execution.Output != nil && execution.Invocation.ToolName.Key() == tool.DefaultWriteStdinToolName
}

func commandExecutionProtocolItem(execution *turn.ToolExecutionResult, status string) protocol.ThreadItem {
	if execution == nil || execution.Invocation == nil {
		return protocol.ThreadItem{}
	}
	command := commandFromShellInvocation(execution.Invocation)
	aggregated := ""
	var exitCode *int
	if execution.Output != nil && status != "in_progress" {
		aggregated = commandExecutionAggregatedOutput(execution.Output)
		if status != "declined" {
			if code, ok := intFromAny(execution.Output.Data["exit_code"]); ok {
				exitCode = &code
			}
		}
	}
	return protocol.CommandExecutionItem(
		firstNonEmpty(execution.Invocation.CallID, "command-execution"),
		command,
		aggregated,
		exitCode,
		status,
	)
}

func commandExecutionAggregatedOutput(output *tool.Output) string {
	if output == nil {
		return ""
	}
	stdout, stdoutPresent := output.Data["stdout"].(string)
	stderr, stderrPresent := output.Data["stderr"].(string)
	if stdoutPresent || stderrPresent {
		return stdout + stderr
	}
	if hookResponse, ok := output.Data["hook_response"].(string); ok {
		return hookResponse
	}
	return output.Body
}

func commandExecutionProtocolItemFromOutput(output *tool.Output, status string) protocol.ThreadItem {
	if output == nil {
		return protocol.ThreadItem{}
	}
	callID, _ := output.Data["event_call_id"].(string)
	command, _ := output.Data["hook_command"].(string)
	aggregated, _ := output.Data["hook_response"].(string)
	var exitCode *int
	if status != "declined" {
		if code, ok := intFromAny(output.Data["exit_code"]); ok {
			exitCode = &code
		}
	}
	return protocol.CommandExecutionItem(firstNonEmpty(callID, output.CallID, "command-execution"), command, aggregated, exitCode, status)
}

func commandFromShellInvocation(invocation *tool.Invocation) string {
	if invocation == nil {
		return ""
	}
	var args struct {
		Cmd     string   `json:"cmd"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if raw := strings.TrimSpace(invocation.Payload.Arguments); raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err == nil {
			if strings.TrimSpace(args.Cmd) != "" {
				return strings.TrimSpace(args.Cmd)
			}
			if strings.TrimSpace(args.Command) != "" {
				return strings.TrimSpace(args.Command)
			}
			if len(args.Args) > 0 {
				return strings.Join(args.Args, " ")
			}
		}
	}
	return strings.TrimSpace(invocation.Payload.Input)
}

// recordExecCommandDisplay remembers the shell-formatted argv Rust's exec JSON
// reports for a command call. ToolStarted runs before the shell executor
// resolves its argv, so the display string is derived from the same
// resolution (core/src/shell.rs::derive_exec_args) the executor applies.
func (c *execStreamEventCollector) recordExecCommandDisplay(invocation *tool.Invocation) {
	if c == nil || c.sink == nil || invocation == nil || !tool.IsShellCommandToolName(invocation.ToolName) {
		return
	}
	display := execShellDisplayCommand(invocation, c.allowLoginShell)
	if display == "" {
		return
	}
	c.sink.mu.Lock()
	defer c.sink.mu.Unlock()
	if c.sink.execCommandDisplay == nil {
		c.sink.execCommandDisplay = map[string]string{}
	}
	c.sink.execCommandDisplay[firstNonEmpty(invocation.CallID, "command-execution")] = display
}

// execShellDisplayCommand mirrors the command Rust puts in CommandExecutionItem:
// CommandExecutionPresentation::from_raw over the command array core resolved
// for the model's script, formatted with shlex_join (app-server-protocol
// item_builders.rs). The array is the session shell plus its flags and the raw
// script; runtime-only rewrites (UTF-8 prefix, sandbox wrapper, snapshot replay)
// stay out of it, exactly like Rust's ExecCommandBegin.
func execShellDisplayCommand(invocation *tool.Invocation, allowLoginShell bool) string {
	return shell.ShlexJoin(execShellResolvedCommand(invocation, allowLoginShell))
}

func execShellResolvedCommand(invocation *tool.Invocation, allowLoginShell bool) []string {
	if invocation == nil {
		return nil
	}
	var payload struct {
		Cmd     string `json:"cmd"`
		Command any    `json:"command"`
		Shell   string `json:"shell"`
		Login   *bool  `json:"login"`
	}
	if raw := strings.TrimSpace(invocation.Payload.Arguments); raw != "" {
		_ = json.Unmarshal([]byte(raw), &payload)
	}
	script := ""
	switch command := payload.Command.(type) {
	case string:
		script = command
	case []any:
		// The `shell` tool hands Codex a ready-made argv.
		tokens := make([]string, 0, len(command))
		for _, token := range command {
			if value, ok := token.(string); ok {
				tokens = append(tokens, value)
			}
		}
		if len(tokens) > 0 {
			return tokens
		}
	}
	if strings.TrimSpace(script) == "" {
		script = payload.Cmd
	}
	if strings.TrimSpace(script) == "" {
		return nil
	}
	resolved, err := tool.ResolveCommand(&tool.ExecCommandArgs{
		Cmd:   script,
		Shell: payload.Shell,
		Login: payload.Login,
	}, tool.NewDefaultShell(), allowLoginShell)
	if err != nil || resolved == nil || len(resolved.Command) == 0 {
		return nil
	}
	return append([]string(nil), resolved.Command...)
}

// execJSONCommandExecutionEvent describes one item event whose payload is a
// command execution. Rust's exec JSON shape (exec/src/exec_events.rs) is
// {id, type, command, aggregated_output, exit_code, status} with exit_code
// present (and null) while the command is still running.
type execJSONCommandExecutionEvent struct {
	Type string                       `json:"type"`
	Item execJSONCommandExecutionItem `json:"item"`
}

type execJSONCommandExecutionItem struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	Command          string `json:"command"`
	AggregatedOutput string `json:"aggregated_output"`
	ExitCode         *int   `json:"exit_code"`
	Status           string `json:"status"`
}

func execJSONCommandExecutionPayload(event protocol.ThreadEvent) (execJSONCommandExecutionEvent, bool) {
	switch event.Type {
	case "item.started", "item.updated", "item.completed":
	default:
		return execJSONCommandExecutionEvent{}, false
	}
	item := event.Item
	if item == nil || item.Type != "command_execution" {
		return execJSONCommandExecutionEvent{}, false
	}
	aggregated := ""
	if item.AggregatedOutput != nil {
		aggregated = *item.AggregatedOutput
	}
	// Rust keeps exit code None until the process exits; the field itself is
	// always serialized, so a running command reports null.
	exitCode := (*int)(nil)
	if item.ExitCode != nil {
		code := *item.ExitCode
		exitCode = &code
	}
	return execJSONCommandExecutionEvent{
		Type: event.Type,
		Item: execJSONCommandExecutionItem{
			ID:               item.ID,
			Type:             item.Type,
			Command:          item.Command,
			AggregatedOutput: aggregated,
			ExitCode:         exitCode,
			Status:           item.Status,
		},
	}, true
}

func commandExecutionStatusFromOutput(output *tool.Output) string {
	if output == nil {
		return "in_progress"
	}
	switch strings.ToLower(strings.TrimSpace(execStringFromAny(output.Data["approval_decision"]))) {
	case "deny", "denied", "decline", "declined", "cancel", "cancelled", "canceled", "turntransition", "turn_transition":
		return "declined"
	case "error", "failed", "failure":
		return "failed"
	}
	if exitCode, ok := intFromAny(output.Data["exit_code"]); ok {
		if exitCode == 0 {
			return "completed"
		}
		return "failed"
	}
	if output.Success {
		return "completed"
	}
	return "failed"
}

func intFromAny(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	case json.Number:
		number, err := typed.Int64()
		if err != nil {
			return 0, false
		}
		return int(number), true
	default:
		return 0, false
	}
}

func isCollabExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil {
		return false
	}
	if execution.Output != nil {
		if marker, _ := execution.Output.Data["collabToolCall"].(bool); marker {
			return true
		}
	}
	if execution.Invocation != nil {
		if _, ok := normalizeCollabToolName(execution.Invocation.ToolName); ok {
			return true
		}
	}
	if execution.Output != nil {
		if _, ok := normalizeCollabToolName(execution.Output.ToolName); ok {
			return true
		}
	}
	return false
}

func isCollaborationExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil {
		return false
	}
	for _, name := range []tool.ToolName{
		func() tool.ToolName {
			if execution.Invocation != nil {
				return execution.Invocation.ToolName
			}
			return tool.ToolName{}
		}(),
		func() tool.ToolName {
			if execution.Output != nil {
				return execution.Output.ToolName
			}
			return tool.ToolName{}
		}(),
	} {
		namespace := strings.TrimSpace(name.Namespace)
		if namespace == multiagent.MultiAgentV1Namespace || namespace == multiagent.MultiAgentV2Namespace {
			return true
		}
		key := strings.TrimSpace(name.Key())
		if strings.HasPrefix(key, multiagent.MultiAgentV1Namespace+".") ||
			strings.HasPrefix(key, multiagent.MultiAgentV2Namespace+".") {
			return true
		}
	}
	return false
}

func collabToolCallProtocolItem(execution *turn.ToolExecutionResult, status string) protocol.ThreadItem {
	if execution == nil || execution.Invocation == nil {
		return protocol.ThreadItem{}
	}
	toolName, _ := collabToolNameFromExecution(execution)
	prompt := collabPromptFromExecution(execution)
	receiverThreadIDs := collabReceiverThreadIDsFromExecution(execution, status)
	agentsStates := collabAgentStatesFromExecution(execution, receiverThreadIDs)
	// Rust #65287: a completed wait reports only the targets it observed and
	// fails when one of them errored or vanished.
	if toolName == "wait" && status != "in_progress" {
		status, receiverThreadIDs = protocol.CollabWaitCallPolicy(status, agentsStates)
		observed := make(map[string]protocol.CollabAgentState, len(receiverThreadIDs))
		for _, threadID := range receiverThreadIDs {
			observed[threadID] = agentsStates[threadID]
		}
		agentsStates = observed
	}
	return protocol.CollabToolCallItem(
		firstNonEmpty(execution.Invocation.CallID, "collab-tool-call"),
		toolName,
		collabSenderThreadIDFromExecution(execution),
		receiverThreadIDs,
		prompt,
		agentsStates,
		status,
	)
}

func collabToolNameFromExecution(execution *turn.ToolExecutionResult) (string, bool) {
	if execution != nil && execution.Output != nil {
		if toolName, ok := normalizeCollabToolString(execStringFromAny(execution.Output.Data["tool"])); ok {
			return toolName, true
		}
	}
	if execution != nil && execution.Invocation != nil {
		if toolName, ok := normalizeCollabToolName(execution.Invocation.ToolName); ok {
			return toolName, true
		}
	}
	if execution != nil && execution.Output != nil {
		if toolName, ok := normalizeCollabToolName(execution.Output.ToolName); ok {
			return toolName, true
		}
	}
	return "", false
}

func normalizeCollabToolName(name tool.ToolName) (string, bool) {
	if strings.TrimSpace(name.Namespace) == multiagent.MultiAgentV2Namespace {
		if strings.TrimSpace(name.Name) == "wait_agent" {
			return "wait", true
		}
		return "", false
	}
	if strings.TrimSpace(name.Namespace) == multiagent.MultiAgentV1Namespace {
		if toolName, ok := normalizeCollabToolString(name.Name); ok {
			return toolName, true
		}
		return "", false
	}
	return normalizeCollabToolString(name.Key())
}

func normalizeCollabToolString(raw string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(raw))
	value = strings.ReplaceAll(value, ".", "_")
	value = strings.ReplaceAll(value, "-", "_")
	switch value {
	case "agent_spawn_agent", "spawn_agent", "spawnagent":
		return "spawn_agent", true
	case "multi_agent_v1_spawn_agent":
		return "spawn_agent", true
	case "agent_send_input", "send_input", "sendinput":
		return "send_input", true
	case "multi_agent_v1_send_input":
		return "send_input", true
	case "agent_wait_agent", "wait_agent", "agent_wait", "waitagent":
		return "wait", true
	case "multi_agent_v1_wait_agent":
		return "wait", true
	case "agent_close_agent", "close_agent", "closeagent":
		return "close_agent", true
	case "multi_agent_v1_close_agent":
		return "close_agent", true
	default:
		return "", false
	}
}

func collabSenderThreadIDFromExecution(execution *turn.ToolExecutionResult) string {
	if execution == nil {
		return ""
	}
	if execution.Output != nil {
		if sender := firstNonEmpty(
			execStringFromAny(execution.Output.Data["sender_thread_id"]),
			execStringFromAny(execution.Output.Data["senderThreadId"]),
		); sender != "" {
			return sender
		}
	}
	if execution.Invocation != nil && execution.Invocation.Context != nil {
		return firstNonEmpty(
			execStringFromAny(execution.Invocation.Context["sender_thread_id"]),
			execStringFromAny(execution.Invocation.Context["senderThreadId"]),
			execStringFromAny(execution.Invocation.Context["thread_id"]),
			execStringFromAny(execution.Invocation.Context["threadId"]),
		)
	}
	return ""
}

func collabPromptFromExecution(execution *turn.ToolExecutionResult) *string {
	if execution == nil {
		return nil
	}
	if execution.Output != nil {
		if prompt := firstNonEmpty(
			execStringFromAny(execution.Output.Data["prompt"]),
			execStringFromAny(execution.Output.Data["message"]),
		); prompt != "" && !looksLikeEncryptedCollaborationText(prompt) {
			return stringPointerIfNotEmpty(prompt)
		}
	}
	if execution.Invocation == nil {
		return nil
	}
	args := toolInvocationArgumentsMap(execution.Invocation)
	if prompt := firstNonEmpty(execStringFromAny(args["prompt"]), execStringFromAny(args["message"])); prompt != "" && !looksLikeEncryptedCollaborationText(prompt) {
		return stringPointerIfNotEmpty(prompt)
	}
	return nil
}

func looksLikeEncryptedCollaborationText(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), "gAAAA")
}

func subAgentActivityProtocolItem(execution *turn.ToolExecutionResult) (protocol.ThreadItem, bool) {
	if execution == nil || execution.Invocation == nil || execution.Output == nil || execution.Output.Data == nil {
		return protocol.ThreadItem{}, false
	}
	raw, ok := execution.Output.Data["subAgentActivity"].(map[string]any)
	if !ok {
		return protocol.ThreadItem{}, false
	}
	kind := strings.TrimSpace(execStringFromAny(raw["kind"]))
	if kind == "" {
		return protocol.ThreadItem{}, false
	}
	// Rust #51463: a started activity reports the child's resolved model and
	// reasoning effort; other kinds and older records leave them unset.
	var resolvedModel, resolvedEffort *string
	if model := strings.TrimSpace(execStringFromAny(raw["model"])); model != "" {
		resolvedModel = &model
	}
	if effort := strings.TrimSpace(execStringFromAny(firstNonNil(raw["reasoning_effort"], raw["reasoningEffort"]))); effort != "" {
		resolvedEffort = &effort
	}
	return protocol.SubAgentActivityItemWithSettings(
		firstNonEmpty(execution.Invocation.CallID, "sub-agent-activity"),
		kind,
		execStringFromAny(firstNonNil(raw["agent_thread_id"], raw["agentThreadId"])),
		execStringFromAny(firstNonNil(raw["agent_path"], raw["agentPath"])),
		resolvedModel,
		resolvedEffort,
	), true
}

func collabReceiverThreadIDsFromExecution(execution *turn.ToolExecutionResult, status string) []string {
	if execution == nil {
		return nil
	}
	if status == "in_progress" {
		return nil
	}
	if execution.Output != nil {
		if values := stringListFromAny(firstNonNil(
			execution.Output.Data["receiver_thread_ids"],
			execution.Output.Data["receiverThreadIds"],
		)); len(values) > 0 {
			return values
		}
		if result, ok := execution.Output.Data["result"]; ok {
			if values := collabReceiverThreadIDsFromResult(result, execution); len(values) > 0 {
				return values
			}
		}
	}
	if execution.Invocation == nil {
		return nil
	}
	args := toolInvocationArgumentsMap(execution.Invocation)
	if values := stringListFromAny(firstNonNil(args["targets"], args["receiver_thread_ids"], args["receiverThreadIds"])); len(values) > 0 {
		return values
	}
	target := firstNonEmpty(execStringFromAny(args["target"]), execStringFromAny(args["id"]))
	if target != "" {
		return []string{target}
	}
	return nil
}

func collabReceiverThreadIDsFromResult(result any, execution *turn.ToolExecutionResult) []string {
	switch typed := result.(type) {
	case map[string]any:
		if id := firstNonEmpty(
			execStringFromAny(typed["agent_id"]),
			execStringFromAny(typed["agentId"]),
			execStringFromAny(typed["target"]),
			execStringFromAny(typed["id"]),
		); id != "" {
			return []string{id}
		}
	case fmt.Stringer:
		value := strings.TrimSpace(typed.String())
		if value != "" {
			return []string{value}
		}
	default:
		data, err := json.Marshal(typed)
		if err == nil {
			var decoded map[string]any
			if err := json.Unmarshal(data, &decoded); err == nil {
				return collabReceiverThreadIDsFromResult(decoded, execution)
			}
		}
	}
	if execution == nil || execution.Invocation == nil {
		return nil
	}
	args := toolInvocationArgumentsMap(execution.Invocation)
	target := firstNonEmpty(execStringFromAny(args["target"]), execStringFromAny(args["id"]))
	if target != "" {
		return []string{target}
	}
	return nil
}

func collabAgentStatesFromExecution(execution *turn.ToolExecutionResult, receiverThreadIDs []string) map[string]protocol.CollabAgentState {
	if execution == nil || execution.Output == nil {
		return nil
	}
	if states := collabAgentStatesFromAny(firstNonNil(
		execution.Output.Data["agents_states"],
		execution.Output.Data["agentsStates"],
	)); len(states) > 0 {
		return states
	}
	if result, ok := execution.Output.Data["result"]; ok {
		if states := collabAgentStatesFromResult(result); len(states) > 0 {
			return states
		}
	}
	if execution.Output.Success {
		if toolName, ok := collabToolNameFromExecution(execution); ok && toolName == "spawn_agent" && len(receiverThreadIDs) > 0 {
			states := map[string]protocol.CollabAgentState{}
			for _, threadID := range receiverThreadIDs {
				states[threadID] = protocol.CollabAgentState{Status: "running"}
			}
			return states
		}
	}
	return nil
}

func collabAgentStatesFromResult(result any) map[string]protocol.CollabAgentState {
	switch typed := result.(type) {
	case map[string]any:
		if status, ok := typed["status"]; ok {
			return collabAgentStatesFromAny(status)
		}
	case map[string]protocol.CollabAgentState:
		return collabAgentStatesFromAny(typed)
	default:
		data, err := json.Marshal(typed)
		if err == nil {
			var decoded map[string]any
			if err := json.Unmarshal(data, &decoded); err == nil {
				return collabAgentStatesFromResult(decoded)
			}
		}
	}
	return nil
}

func collabAgentStatesFromAny(value any) map[string]protocol.CollabAgentState {
	switch typed := value.(type) {
	case nil:
		return nil
	case map[string]protocol.CollabAgentState:
		out := make(map[string]protocol.CollabAgentState, len(typed))
		for key, state := range typed {
			out[key] = protocol.CollabAgentState{
				Status:  normalizeCollabAgentStatus(state.Status),
				Message: cloneExecStringPointer(state.Message),
			}
		}
		return out
	case map[string]any:
		out := make(map[string]protocol.CollabAgentState, len(typed))
		for key, raw := range typed {
			state, ok := collabAgentStateFromAny(raw)
			if ok {
				out[key] = state
			}
		}
		return out
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return nil
		}
		var decoded map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			return nil
		}
		return collabAgentStatesFromAny(decoded)
	}
}

func collabAgentStateFromAny(value any) (protocol.CollabAgentState, bool) {
	switch typed := value.(type) {
	case protocol.CollabAgentState:
		return protocol.CollabAgentState{
			Status:  normalizeCollabAgentStatus(typed.Status),
			Message: cloneExecStringPointer(typed.Message),
		}, true
	case map[string]any:
		return protocol.CollabAgentState{
			Status:  normalizeCollabAgentStatus(execStringFromAny(typed["status"])),
			Message: stringPointerIfNotEmpty(execStringFromAny(typed["message"])),
		}, true
	default:
		status := normalizeCollabAgentStatus(execStringFromAny(typed))
		if status == "" {
			return protocol.CollabAgentState{}, false
		}
		return protocol.CollabAgentState{Status: status}, true
	}
}

func normalizeCollabAgentStatus(status string) string {
	value := strings.ToLower(strings.TrimSpace(status))
	value = strings.ReplaceAll(value, "-", "_")
	switch value {
	case "pendinginit", "pending_init":
		return "pending_init"
	case "running", "interrupted", "completed", "errored", "shutdown":
		return value
	case "notfound", "not_found":
		return "not_found"
	default:
		return value
	}
}

func collabToolCallStatusFromOutput(output *tool.Output) string {
	if output == nil {
		return "in_progress"
	}
	status := normalizeCollabToolCallStatus(execStringFromAny(output.Data["status"]))
	if status != "" {
		return status
	}
	if output.Success {
		return "completed"
	}
	return "failed"
}

func normalizeCollabToolCallStatus(status string) string {
	value := strings.ToLower(strings.TrimSpace(status))
	value = strings.ReplaceAll(value, "-", "_")
	switch value {
	case "inprogress", "in_progress":
		return "in_progress"
	case "completed":
		return "completed"
	case "failed", "declined":
		return "failed"
	default:
		return ""
	}
}

func toolInvocationArgumentsMap(invocation *tool.Invocation) map[string]any {
	if invocation == nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(invocation.Payload.Arguments)), &out); err != nil {
		return nil
	}
	return out
}

func firstNonNil(values ...any) any {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func cloneExecStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func isMCPExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil {
		return false
	}
	if isCollabExecution(execution) {
		return false
	}
	if execution.Invocation != nil && strings.HasPrefix(
		strings.TrimSpace(execution.Invocation.ToolName.Namespace),
		mcp.LegacyMCPToolNamePrefix,
	) {
		return true
	}
	if execution.Output != nil {
		marker, _ := execution.Output.Data["mcpToolCall"].(bool)
		return marker
	}
	return false
}

func mcpToolCallProtocolItem(execution *turn.ToolExecutionResult, status string) protocol.ThreadItem {
	if execution == nil || execution.Invocation == nil {
		return protocol.ThreadItem{}
	}
	invocation := execution.Invocation
	server := ""
	toolName := ""
	if execution.Output != nil {
		server = execStringFromAny(execution.Output.Data["server"])
		toolName = execStringFromAny(execution.Output.Data["tool"])
	}
	if server == "" {
		server = strings.TrimPrefix(strings.TrimSpace(invocation.ToolName.Namespace), mcp.LegacyMCPToolNamePrefix)
	}
	if toolName == "" {
		toolName = strings.TrimSpace(invocation.ToolName.Name)
	}
	var result *protocol.MCPToolResult
	var callErr *protocol.MCPToolError
	if execution.Output != nil && status == "completed" {
		result = mcpToolResultFromOutput(execution.Output)
	}
	if execution.Output != nil && status == "failed" {
		callErr = &protocol.MCPToolError{Message: firstNonEmpty(strings.TrimSpace(execution.Output.Body), "MCP tool call failed")}
	}
	item := protocol.MCPToolCallItem(
		firstNonEmpty(invocation.CallID, "mcp-tool-call"),
		server,
		toolName,
		toolInvocationArgumentsAny(invocation),
		result,
		callErr,
		status,
	)
	// Rust #61257 records the registration scope of an environment-owned MCP
	// server with the tool call so a transcript can tell same-named servers in
	// different environments apart.
	if execution.Output != nil {
		if environmentID := execStringFromAny(execution.Output.Data["environmentId"]); environmentID != "" {
			item.ServerEnvironmentID = &environmentID
		}
	}
	return item
}

func mcpToolCallStatusFromOutput(output *tool.Output) string {
	if output == nil {
		return "in_progress"
	}
	if output.Success {
		return "completed"
	}
	return "failed"
}

func mcpToolResultFromOutput(output *tool.Output) *protocol.MCPToolResult {
	result := &protocol.MCPToolResult{
		Content: anySliceFromAny(output.Data["content"]),
	}
	if result.Content == nil {
		result.Content = []any{}
	}
	if meta, ok := output.Data["_meta"]; ok {
		result.Meta = meta
	}
	if structured, ok := output.Data["structuredContent"]; ok {
		result.StructuredContent = structured
	} else if structured, ok := output.Data["structured_content"]; ok {
		result.StructuredContent = structured
	}
	return result
}

func anySliceFromAny(value any) []any {
	switch typed := value.(type) {
	case []any:
		return append([]any(nil), typed...)
	case []map[string]any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, cloneMap(item))
		}
		return out
	default:
		return nil
	}
}

func toolInvocationArgumentsAny(invocation *tool.Invocation) any {
	if invocation == nil {
		return nil
	}
	if raw := strings.TrimSpace(invocation.Payload.Arguments); raw != "" {
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err == nil {
			return value
		}
		return raw
	}
	return nil
}

func isFileChangeExecution(execution *turn.ToolExecutionResult) bool {
	if execution == nil || execution.Output == nil {
		return false
	}
	marker, _ := execution.Output.Data["fileChange"].(bool)
	return marker
}

func isApplyPatchExecution(execution *turn.ToolExecutionResult) bool {
	return execution != nil && execution.Invocation != nil &&
		execution.Invocation.ToolName.Key() == tool.DefaultApplyPatchToolName
}

func fileChangesFromToolOutput(output *tool.Output) []protocol.FileChange {
	if output == nil {
		return nil
	}
	return fileChangesFromAny(output.Data["changes"])
}

func fileChangesFromAny(value any) []protocol.FileChange {
	switch typed := value.(type) {
	case []map[string]any:
		out := make([]protocol.FileChange, 0, len(typed))
		for _, item := range typed {
			if change, ok := fileChangeFromMap(item); ok {
				out = append(out, change)
			}
		}
		return out
	case []any:
		out := make([]protocol.FileChange, 0, len(typed))
		for _, raw := range typed {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if change, ok := fileChangeFromMap(item); ok {
				out = append(out, change)
			}
		}
		return out
	default:
		return nil
	}
}

func fileChangeFromMap(item map[string]any) (protocol.FileChange, bool) {
	path := execStringFromAny(item["path"])
	kind := fileChangeKindFromAny(item["kind"])
	if path == "" || kind == "" {
		return protocol.FileChange{}, false
	}
	movePath := ""
	var pathURI *utils.EnvironmentPathURI
	var movePathURI *utils.EnvironmentPathURI
	if kindData, ok := item["kind"].(map[string]any); ok {
		movePath = execStringFromAny(kindData["move_path"])
		if movePath == "" {
			movePath = execStringFromAny(kindData["movePath"])
		}
		movePathURI = execEnvironmentPathURIFromAny(firstDefinedExecValue(kindData, "movePathUri", "move_path_uri"))
	}
	pathURI = execEnvironmentPathURIFromAny(firstDefinedExecValue(item, "pathUri", "path_uri"))
	return protocol.FileChange{
		Path:        path,
		PathURI:     pathURI,
		Kind:        kind,
		MovePathURI: movePathURI,
		Diff:        execStringFromAny(item["diff"]),
		MovePath:    movePath,
	}, true
}

func execEnvironmentCWD(output *tool.Output) *utils.RegisteredPath {
	if output == nil || output.Data == nil {
		return nil
	}
	return utils.RegisteredPathFromAny(firstDefinedExecValue(output.Data, "environmentCwd", "environment_cwd"))
}

func firstDefinedExecValue(values map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, ok := values[key]; ok && value != nil {
			return value
		}
	}
	return nil
}

func execEnvironmentPathURIFromAny(value any) *utils.EnvironmentPathURI {
	switch typed := value.(type) {
	case string:
		return utils.EnvironmentPathURIFromWire(typed)
	case *utils.EnvironmentPathURI:
		if typed == nil || typed.Path() == nil {
			return nil
		}
		return typed
	default:
		return nil
	}
}

func fileChangeKindFromAny(value any) string {
	switch typed := value.(type) {
	case string:
		return normalizeFileChangeKind(typed)
	case map[string]any:
		return normalizeFileChangeKind(execStringFromAny(typed["type"]))
	default:
		return ""
	}
}

func normalizeFileChangeKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "add", "delete", "update":
		return strings.ToLower(strings.TrimSpace(kind))
	default:
		return ""
	}
}

func fileChangeStatusFromToolOutput(output *tool.Output) string {
	if output == nil {
		return "failed"
	}
	status := strings.ToLower(strings.TrimSpace(execStringFromAny(output.Data["status"])))
	switch status {
	case "completed", "in_progress":
		return status
	case "failed", "declined":
		return status
	}
	if output.Success {
		return "completed"
	}
	return "failed"
}

func todoItemsFromPlanUpdateOutput(output *tool.Output) []protocol.TodoItem {
	if output == nil {
		return nil
	}
	return todoItemsFromPlanValue(output.Data["plan"])
}

func todoItemsFromPlanValue(value any) []protocol.TodoItem {
	switch typed := value.(type) {
	case []tool.PlanItem:
		out := make([]protocol.TodoItem, 0, len(typed))
		for _, item := range typed {
			if todo, ok := todoItemFromPlanFields(item.Step, string(item.Status)); ok {
				out = append(out, todo)
			}
		}
		return out
	case []any:
		out := make([]protocol.TodoItem, 0, len(typed))
		for _, raw := range typed {
			if item, ok := raw.(tool.PlanItem); ok {
				if todo, ok := todoItemFromPlanFields(item.Step, string(item.Status)); ok {
					out = append(out, todo)
				}
				continue
			}
			if item, ok := raw.(map[string]any); ok {
				step, _ := item["step"].(string)
				status, _ := item["status"].(string)
				if todo, ok := todoItemFromPlanFields(step, status); ok {
					out = append(out, todo)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func todoItemFromPlanFields(step string, status string) (protocol.TodoItem, bool) {
	step = strings.TrimSpace(step)
	if step == "" {
		return protocol.TodoItem{}, false
	}
	return protocol.TodoItem{
		Text:      step,
		Completed: status == string(tool.PlanCompleted) || status == "completed",
	}, true
}

func (r *Runner) persistSession(req *Request, threadID string, turnID string, userPrompt string, userInputs []turn.TurnUserInput, result *turn.AgentLoopResult, resumeContext *execResumeContext, tokenUsage *protocol.ThreadTokenUsage, streamCollector *execStreamEventCollector) (string, error) {
	return r.persistSessionResult(req, threadID, turnID, userPrompt, userInputs, result, resumeContext, tokenUsage, streamCollector, true)
}

// persistSessionResult saves the completed response portion of a turn. A
// cancelled approval uses complete=false so the response items and usage are
// durable before persistInterruptedSession appends the turn_aborted boundary.
func (r *Runner) persistSessionResult(req *Request, threadID string, turnID string, userPrompt string, userInputs []turn.TurnUserInput, result *turn.AgentLoopResult, resumeContext *execResumeContext, tokenUsage *protocol.ThreadTokenUsage, streamCollector *execStreamEventCollector, complete bool) (string, error) {
	if req.Exec.Ephemeral {
		return "", nil
	}
	if result == nil || result.Response == nil {
		return "", errors.New("agent response is nil")
	}
	// Serialize the final projection with immediate item callbacks. Flush any
	// deferred live items first so the final delta is computed against the
	// complete durable record and rollout.
	r.execPersistMu.Lock()
	defer r.execPersistMu.Unlock()
	var liveRecorder *execTurnItemRecorder
	if streamCollector != nil {
		liveRecorder = streamCollector.liveRecorder
	}
	if liveRecorder != nil {
		liveRecorder.flushUnderRunnerLock()
	}
	response := result.Response
	now := r.now().UTC()
	store := r.sessionStore()
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		return "", err
	}
	resumed := resumeContext != nil && resumeContext.Record != nil
	newUserPrompt := userPrompt
	var itemMetadata map[string]any
	if resumed {
		newUserPrompt = firstNonEmpty(resumeContext.UserPrompt, userPrompt)
		itemMetadata = map[string]any{"resumed": true}
	}
	items := execAdditionalInputSessionItems(turnID, req.AdditionalInputItems, now, itemMetadata)
	items = append(items, sessionItemsForTurnAdmitted(turnID, newUserPrompt, userInputs, result, now, itemMetadata, &execImageGenerationContext{
		CodexHome: r.CodexHome,
		ThreadID:  threadID,
	}, execRequestPlanMode(req), req.AdmittedUserItemUUID, req.ClientUserMessageID)...)
	items = mergeCodeModeNestedCommandSessionItems(items, streamCollector)
	items = suppressCodeModeOuterLifecycleWhenNested(items, streamCollector)
	items = execOrderFinalTurnItems(items)
	// Live callbacks persist response and tool items as they complete, before
	// the turn timing profile exists. Backfill completion-only metadata onto
	// those already-durable items before computing the final delta.
	execApplyFinalTimingMetadata(record.Items, items, result.TimingProfile, result.SampledThroughSequence)
	delta := execMissingSessionItems(record.Items, items)
	if liveRecorder != nil {
		delta = liveRecorder.takeMissing(record.Items, items)
	}
	record.Items = execMergeMissingTurnItemsInOrder(record.Items, items)
	if strings.TrimSpace(record.SessionID) == "" {
		record.SessionID = execSessionID(req, threadID)
	}
	if strings.TrimSpace(record.Preview) == "" {
		record.Preview = firstLine(firstNonEmpty(newUserPrompt, turnUserInputsSummary(userInputs)))
	}
	if strings.TrimSpace(response.Model) != "" {
		record.Metadata.Model = response.Model
	}
	if strings.TrimSpace(response.ProviderID) != "" {
		record.Metadata.ModelProvider = response.ProviderID
	}
	if strings.TrimSpace(response.ResponseID) != "" {
		record.Metadata.LastResponseID = response.ResponseID
	}
	if strings.TrimSpace(record.Metadata.SessionPrefix) == "" {
		record.Metadata.SessionPrefix = session.PrefixForSessionID(firstNonEmpty(record.SessionID, threadID))
	}
	// Rust #55991: seed the reasoning-inclusion state from the model's Responses
	// Lite setting and let the server-reported flag override it, so a resumed
	// turn does not re-charge retained reasoning the server already counted.
	// Rust #57839 then stores that decision with the usage it belongs to.
	if record.Metadata.Extra == nil {
		record.Metadata.Extra = map[string]any{}
	}
	record.Metadata.Extra["server_reasoning_included"] = execServerReasoningIncluded(record.Metadata.Model, result.ReasoningIncluded)
	record.Metadata.Extra = execTokenUsageMetadata(record.Metadata.Extra, tokenUsage)
	if complete {
		execCompleteTurnSnapshot(&record.Metadata, turnID, now)
	}
	record.UpdatedAt = now
	record.RecencyAt = now
	if err := store.Save(record); err != nil {
		return "", err
	}
	rolloutResult, rolloutUsage := result, tokenUsage
	if liveRecorder != nil {
		// Items only: liveLease already wrote each response usage record and
		// its deferred token_count at the Rust boundary.
		rolloutResult, rolloutUsage = nil, nil
	}
	if err := r.appendExecRolloutWithTokenUsage(record, turnID, delta, rolloutResult, rolloutUsage, now); err != nil {
		return "", fmt.Errorf("append exec rollout: %w", err)
	}
	// Per-response usage records and deferred token_count events are written
	// live at their Rust boundaries. Only turns without a live recorder (tests
	// or legacy callers) need the compatibility fan-out here.
	if liveRecorder != nil {
		// Flush the response's deferred token_count before task_complete (or
		// before the caller appends turn_aborted for an incomplete turn).
		liveRecorder.flushTokenCountUnderRunnerLock()
	}
	if complete {
		lastMessage, hasLastMessage := finalMessageForExecTurn(req, result)
		if err := r.appendExecTurnComplete(record, turnID, lastMessage, hasLastMessage, now); err != nil {
			return "", fmt.Errorf("complete exec rollout turn: %w", err)
		}
	}
	path, err := store.Path(record.ID)
	if err != nil {
		return "", err
	}
	return path, nil
}

func mergeCodeModeNestedCommandSessionItems(items []session.Item, streamCollector *execStreamEventCollector) []session.Item {
	if streamCollector == nil || len(streamCollector.nestedCommandItems) == 0 {
		return items
	}
	remaining := append([]session.Item(nil), streamCollector.nestedCommandItems...)
	merged := make([]session.Item, 0, len(items)+len(remaining))
	for index := range items {
		if sessionItemIsToolOutput(&items[index]) {
			outerCallID := strings.TrimSpace(items[index].CallID)
			kept := remaining[:0]
			for nestedIndex := range remaining {
				if strings.TrimSpace(execStringFromAny(remaining[nestedIndex].Metadata["outerCallId"])) == outerCallID && outerCallID != "" {
					merged = append(merged, remaining[nestedIndex])
					continue
				}
				kept = append(kept, remaining[nestedIndex])
			}
			remaining = kept
		}
		merged = append(merged, items[index])
	}
	return append(merged, remaining...)
}

func sessionItemIsToolOutput(item *session.Item) bool {
	if item == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_output":
		return true
	default:
		return false
	}
}

func suppressCodeModeOuterLifecycleWhenNested(items []session.Item, streamCollector *execStreamEventCollector) []session.Item {
	if streamCollector == nil || (len(streamCollector.nestedCommandItems) == 0 && len(streamCollector.nestedCommandOuterCallIDs) == 0) {
		return items
	}
	nestedOuterCallIDs := map[string]struct{}{}
	for callID := range streamCollector.nestedCommandOuterCallIDs {
		if callID = strings.TrimSpace(callID); callID != "" {
			nestedOuterCallIDs[callID] = struct{}{}
		}
	}
	for _, item := range streamCollector.nestedCommandItems {
		if callID := strings.TrimSpace(execStringFromAny(item.Metadata["outerCallId"])); callID != "" {
			nestedOuterCallIDs[callID] = struct{}{}
		}
	}
	if len(nestedOuterCallIDs) == 0 {
		return items
	}
	for index := range items {
		if _, ok := nestedOuterCallIDs[strings.TrimSpace(items[index].CallID)]; !ok {
			continue
		}
		if items[index].Name == tool.CodeModeExecToolName || items[index].Type == "tool_output" {
			items[index].Metadata = cloneExecAnyMap(items[index].Metadata)
			if items[index].Metadata == nil {
				items[index].Metadata = map[string]any{}
			}
			items[index].Metadata["responseOnly"] = true
		}
	}
	return items
}

func execCompleteTurnSnapshot(metadata *session.Metadata, turnID string, now time.Time) {
	if metadata == nil || strings.TrimSpace(turnID) == "" {
		return
	}
	completedAt := now.Unix()
	for i := range metadata.RolloutTurns {
		if metadata.RolloutTurns[i].ID == turnID {
			metadata.RolloutTurns[i].Status = "completed"
			metadata.RolloutTurns[i].CompletedAt = &completedAt
			return
		}
	}
	metadata.RolloutTurns = append(metadata.RolloutTurns, session.TurnSnapshot{ID: turnID, Status: "completed", CompletedAt: &completedAt})
}

func execMissingSessionItems(existing []session.Item, candidates []session.Item) []session.Item {
	seen := make(map[string]int, len(existing))
	for i := range existing {
		seen[execSessionItemIdentity(&existing[i])]++
	}
	missing := make([]session.Item, 0, len(candidates))
	for i := range candidates {
		key := execSessionItemIdentity(&candidates[i])
		if seen[key] > 0 {
			seen[key]--
			continue
		}
		missing = append(missing, candidates[i])
	}
	return missing
}

// execApplyFinalTimingMetadata copies completion-only fields that are known
// after the sampling loop onto already-durable items with the same stable
// identity. Live callbacks record response items before the timing profile
// exists, so the final projection must update those records in place instead
// of appending a duplicate.
func execApplyFinalTimingMetadata(recordItems []session.Item, finalItems []session.Item, profile *turn.Profile, sampledThrough *uint64) {
	if len(recordItems) == 0 || len(finalItems) == 0 || (profile == nil && sampledThrough == nil) {
		return
	}
	byID := make(map[string][]int, len(recordItems))
	for i := range recordItems {
		key := execSessionItemIdentity(&recordItems[i])
		byID[key] = append(byID[key], i)
	}
	for i := range finalItems {
		candidate := &finalItems[i]
		indices := byID[execSessionItemIdentity(candidate)]
		if len(indices) == 0 {
			continue
		}
		target := &recordItems[indices[0]]
		if target.Metadata == nil {
			target.Metadata = map[string]any{}
		}
		for _, key := range []string{"timingProfile", "timing_profile"} {
			if value, ok := candidate.Metadata[key]; ok {
				target.Metadata[key] = value
			}
		}
		if sampledThrough != nil {
			target.Metadata["sampled_through_sequence"] = *sampledThrough
		}
	}
}

// execMergeMissingTurnItemsInOrder returns existing with any missing items from
// the final turn projection inserted at their final positions. Live callbacks
// persist response items before the final projection runs, while some final
// items (configuration_update, fallback messages, usage) are only known at the
// turn boundary. Re-appending those would move them after already-durable
// assistant output, so place each missing candidate immediately before the
// first existing item that follows it in the final projection.
// execOrderFinalTurnItems mirrors the accepted Rust conversation order for the
// final projection: the user turn item precedes trusted configuration updates,
// and tool/model output follows them. The projection build collects additional
// input items first for the request prefix, so reorder the durable copy here.
func execOrderFinalTurnItems(items []session.Item) []session.Item {
	if len(items) < 2 {
		return items
	}
	userIndex := -1
	for i := range items {
		if items[i].Type == "message" && strings.EqualFold(strings.TrimSpace(items[i].Role), "user") {
			userIndex = i
			break
		}
	}
	if userIndex <= 0 {
		return items
	}
	ordered := make([]session.Item, 0, len(items))
	ordered = append(ordered, items[userIndex])
	for i := 0; i < userIndex; i++ {
		if items[i].Type != "configuration_update" {
			ordered = append(ordered, items[i])
		}
	}
	for i := 0; i < userIndex; i++ {
		if items[i].Type == "configuration_update" {
			ordered = append(ordered, items[i])
		}
	}
	ordered = append(ordered, items[userIndex+1:]...)
	return ordered
}

func execMergeMissingTurnItemsInOrder(existing []session.Item, finalItems []session.Item) []session.Item {
	out := cloneExecSessionItems(existing)
	if len(finalItems) == 0 {
		return out
	}
	for i := range finalItems {
		candidate := finalItems[i]
		if len(execMissingSessionItems(out, []session.Item{candidate})) == 0 {
			continue
		}
		// Find the first item that follows this candidate in the final
		// projection and is already present in the durable record. Insert the
		// candidate immediately before it so the durable order matches the
		// final projection even when later response items were written live.
		position := len(out)
		for j := i + 1; j < len(finalItems); j++ {
			nextKey := execSessionItemIdentity(&finalItems[j])
			matched := false
			for k := range out {
				if execSessionItemIdentity(&out[k]) != nextKey {
					continue
				}
				position = k
				matched = true
				break
			}
			if matched {
				break
			}
		}
		out = append(out, session.Item{})
		copy(out[position+1:], out[position:])
		out[position] = candidate
	}
	return out
}

func execSessionItemIdentity(item *session.Item) string {
	if item == nil {
		return ""
	}
	turnID := firstNonEmpty(execStringFromAny(item.Metadata["turnId"]), execStringFromAny(item.Metadata["turn_id"]), execStringFromAny(item.Data["turnId"]), execStringFromAny(item.Data["turn_id"]))
	callID := strings.TrimSpace(item.CallID)
	if callID == "" {
		callID = firstNonEmpty(execStringFromAny(item.Data["call_id"]), execStringFromAny(item.Data["callId"]))
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "tool_output", "function_call_output", "custom_tool_call_output", "tool_search_output":
		if callID != "" {
			return strings.Join([]string{"tool_output", callID}, "\x00")
		}
	case "function_call", "custom_tool_call", "tool_search_call", "local_shell_call":
		if callID != "" {
			return strings.Join([]string{strings.TrimSpace(item.Type), "call", callID}, "\x00")
		}
	}
	return strings.Join([]string{strings.TrimSpace(item.ID), strings.TrimSpace(item.Type), strings.TrimSpace(item.Role), turnID, strings.TrimSpace(item.Text)}, "\x00")
}

type execTurnContextOptions struct {
	ModelInfo          model.ModelInfo
	ReasoningEffort    string
	PermissionProfile  *config.SandboxPermissionProfileResolution
	CyberAccessProgram string
}

type execWorldStateOptions struct {
	Config                 *config.Config
	EnvironmentTime        time.Time
	Instructions           string
	ModelInfo              model.ModelInfo
	PermissionProfile      *config.SandboxPermissionProfileResolution
	PermissionOptions      sandbox.PermissionPromptProfileOptions
	CollaborationMode      map[string]any
	MultiAgentUsageHint    string
	MultiAgentModeHint     string
	HostSkills             string
	PluginInstructions     string
	PluginCatalog          bool
	ToolDefinitions        []any
	DeferredToolNamespaces map[string]string
}

func (r *Runner) persistSessionTaskStarted(req *Request, threadID string, turnID string, userPrompt string, userInputs []turn.TurnUserInput, resumeContext *execResumeContext, cfg *config.Config, modelID string, providerID string, serviceTier string, reasoningEffort string, reasoningSummary string, personality string, approvalPolicy sandbox.AskForApproval, approvalsReviewer string, contextOptions execTurnContextOptions) error {
	if r == nil || req == nil || req.Exec.Ephemeral {
		return nil
	}
	now := r.now().UTC()
	store := r.sessionStore()
	record, err := store.Read(session.ThreadID(threadID), true, true)
	fresh := errors.Is(err, session.ErrThreadNotFound)
	if err != nil && !fresh {
		return err
	}
	if record == nil {
		record = &session.Record{ID: session.ThreadID(threadID), CreatedAt: now}
	}
	priorItems := append([]session.Item(nil), record.Items...)
	var itemMetadata map[string]any
	if resumeContext != nil && resumeContext.Record != nil {
		itemMetadata = map[string]any{"resumed": true}
	}
	turnItems := sessionItemsForTurnAdmitted(turnID, userPrompt, userInputs, nil, now, itemMetadata, nil, false, req.AdmittedUserItemUUID, req.ClientUserMessageID)
	record.Items = append(record.Items, execMissingSessionItems(record.Items, turnItems)...)
	if strings.TrimSpace(record.SessionID) == "" {
		record.SessionID = execSessionID(req, threadID)
	}
	if record.ParentThreadID == "" {
		record.ParentThreadID = session.ThreadID(execParentThreadID(req))
	}
	if strings.TrimSpace(record.Preview) == "" {
		record.Preview = firstLine(firstNonEmpty(userPrompt, turnUserInputsSummary(userInputs)))
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = now
	}
	record.UpdatedAt = now
	record.RecencyAt = now
	record.Metadata.CWD = firstNonEmpty(record.Metadata.CWD, requestCWD(req))
	record.Metadata.Model = firstNonEmpty(modelID, record.Metadata.Model)
	record.Metadata.ModelProvider = firstNonEmpty(providerID, record.Metadata.ModelProvider)
	if strings.TrimSpace(record.Metadata.Source) == "" {
		record.Metadata.Source = execSessionSource(req)
	}
	if strings.TrimSpace(record.Metadata.ThreadSource) == "" {
		record.Metadata.ThreadSource = execThreadSource(req)
	}
	if strings.TrimSpace(record.Metadata.Originator) == "" {
		record.Metadata.Originator = execAgentOriginator(req)
	}
	if strings.TrimSpace(record.Metadata.CLIVersion) == "" {
		record.Metadata.CLIVersion = doctor.Version()
	}
	record.Metadata.HistoryMode = execPersistedHistoryMode(record, fresh)
	if strings.TrimSpace(record.Metadata.SessionPrefix) == "" {
		record.Metadata.SessionPrefix = session.PrefixForSessionID(firstNonEmpty(record.SessionID, threadID))
	}
	if strings.TrimSpace(record.Metadata.AgentNickname) == "" {
		record.Metadata.AgentNickname = execAgentNicknameForRequest(req)
	}
	if strings.TrimSpace(record.Metadata.AgentRole) == "" {
		record.Metadata.AgentRole = execAgentRoleForRequest(req)
	}
	if strings.TrimSpace(record.Metadata.AgentPath) == "" {
		record.Metadata.AgentPath = execAgentPathForRequest(req)
	}
	if record.Metadata.MultiAgentVersion == "" {
		record.Metadata.MultiAgentVersion = execMultiAgentVersionForRequest(req)
	}
	if selected, present := cfg.UseSearchMcp(); present {
		record.Metadata.Extra = ensureExecRecordExtra(record.Metadata.Extra)
		configOverrides, _ := record.Metadata.Extra["config"].(map[string]any)
		configOverrides = cloneExecAnyMap(configOverrides)
		if configOverrides == nil {
			configOverrides = map[string]any{}
		}
		configOverrides[config.UseSearchMcpConfigKey] = selected
		record.Metadata.Extra["config"] = configOverrides
	}
	execStartTurnSnapshot(&record.Metadata, turnID, now)
	if err := store.Save(record); err != nil {
		return err
	}
	path, findErr := rollout.FindThreadPath(r.CodexHome, threadID, false)
	var recorder *rollout.Recorder
	created := false
	if findErr == nil {
		recorder, err = rollout.Resume(path)
	} else {
		recorder, err = r.newExecRolloutRecorder(record, now)
		created = true
	}
	if err != nil {
		return err
	}
	defer recorder.Close()
	if created && len(priorItems) > 0 {
		priorRecord := *record
		priorRecord.Items = priorItems
		if err := rollout.AppendSessionItems(recorder, execRolloutItems(&priorRecord), now); err != nil {
			return err
		}
	}
	// Rust commits a resumed thread's settings update before the next task
	// boundary. Fresh threads do not have a resume/update boundary, so their
	// first snapshot remains next to turn_context in persistSessionTurnInput.
	if execResumeHasDurableHistory(resumeContext) {
		settings, settingsErr := execThreadSettingsApplied(req, modelID, providerID, serviceTier, reasoningEffort, reasoningSummary, personality, approvalPolicy, approvalsReviewer, contextOptions)
		if settingsErr != nil {
			return settingsErr
		}
		if err := recorder.AppendThreadSettingsAppliedSnapshot(threadID, settings, now); err != nil {
			return err
		}
	}
	return recorder.AppendTurnStarted(turnID, now)
}

func (r *Runner) persistSessionTurnInput(req *Request, threadID string, turnID string, userPrompt string, userInputs []turn.TurnUserInput, resumeContext *execResumeContext, modelID string, providerID string, serviceTier string, reasoningEffort string, reasoningSummary string, personality string, approvalPolicy sandbox.AskForApproval, approvalsReviewer string, contextOptions execTurnContextOptions, worldOptions execWorldStateOptions, preparedInput []any) error {
	if r == nil || req == nil || req.Exec.Ephemeral {
		return nil
	}
	now := r.now().UTC()
	store := r.sessionStore()
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		return err
	}
	var itemMetadata map[string]any
	if resumeContext != nil && resumeContext.Record != nil {
		itemMetadata = map[string]any{"resumed": true}
	}
	var startupItems []session.Item
	if !execResumeHasDurableHistory(resumeContext) {
		startupItems = execPreparedStartupSessionItems(turnID, preparedInput, now, itemMetadata)
	}
	turnItems := sessionItemsForTurnAdmitted(turnID, userPrompt, userInputs, nil, now, itemMetadata, nil, false, req.AdmittedUserItemUUID, req.ClientUserMessageID)
	if preparedInput != nil {
		turnItems = append(turnItems, execAdditionalInputSessionItems(turnID, req.AdditionalInputItems, now, itemMetadata)...)
	}
	items := append(append([]session.Item(nil), startupItems...), turnItems...)
	delta := execMissingSessionItems(record.Items, items)
	record.Items = append(record.Items, delta...)
	worldState, stateErr := execInitialWorldState(req, modelID, now, worldOptions)
	if stateErr != nil {
		return stateErr
	}
	writeFullWorldState := len(record.Metadata.WorldState) == 0
	var worldStatePatch json.RawMessage
	if !writeFullWorldState {
		worldStatePatch, stateErr = session.WorldStateMergePatch(record.Metadata.WorldState, worldState)
		if stateErr != nil {
			return fmt.Errorf("diff exec world state: %w", stateErr)
		}
	}
	record.Metadata.WorldState = worldState
	record.UpdatedAt = now
	record.RecencyAt = now
	if err := store.Save(record); err != nil {
		return err
	}
	path, err := rollout.FindThreadPath(r.CodexHome, threadID, false)
	if err != nil {
		return err
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	defer recorder.Close()
	if len(startupItems) > 0 {
		if err := rollout.AppendSessionItems(recorder, startupItems, now); err != nil {
			return err
		}
	}
	if writeFullWorldState {
		if err := recorder.AppendWorldState(record.Metadata.WorldState, now); err != nil {
			return err
		}
	} else if len(worldStatePatch) > 0 {
		if err := recorder.AppendWorldStatePatch(worldStatePatch, now); err != nil {
			return err
		}
	}
	turnContext, err := execTurnContextRecord(req, turnID, modelID, approvalPolicy, approvalsReviewer, contextOptions)
	if err != nil {
		return err
	}
	if err := recorder.AppendTurnContext(turnContext, now); err != nil {
		return err
	}
	if !execResumeHasDurableHistory(resumeContext) {
		settings, err := execThreadSettingsApplied(req, modelID, providerID, serviceTier, reasoningEffort, reasoningSummary, personality, approvalPolicy, approvalsReviewer, contextOptions)
		if err != nil {
			return err
		}
		if err := recorder.AppendThreadSettingsAppliedSnapshot(threadID, settings, now); err != nil {
			return err
		}
	}
	return rollout.AppendSessionItems(recorder, turnItems, now)
}

func execResumeHasDurableHistory(resumeContext *execResumeContext) bool {
	if resumeContext == nil || resumeContext.Record == nil {
		return false
	}
	record := resumeContext.Record
	return len(record.Items) > 0 || len(record.Metadata.RolloutTurns) > 0
}

func execThreadSettingsApplied(req *Request, modelID string, providerID string, serviceTier string, reasoningEffort string, reasoningSummary string, personality string, approvalPolicy sandbox.AskForApproval, approvalsReviewer string, options execTurnContextOptions) (rollout.ThreadSettingsApplied, error) {
	profile := sandboxPermissionProfile(options.PermissionProfile)
	if profile == nil {
		fallback := sandbox.ReadOnlyPermissionProfile()
		profile = &fallback
	}
	profileJSON, err := sandbox.RuntimePermissionProfileJSON(*profile)
	if err != nil {
		return rollout.ThreadSettingsApplied{}, fmt.Errorf("encode thread settings permission profile: %w", err)
	}
	cwd := requestCWD(req)
	roots := []string{cwd}
	if options.PermissionProfile != nil && len(options.PermissionProfile.WorkspaceRoots) > 0 {
		roots = append([]string(nil), options.PermissionProfile.WorkspaceRoots...)
	}
	disabledPluginIDs := []string{}
	requestedReviewer := strings.TrimSpace(approvalsReviewer)
	tier := firstNonEmpty(strings.TrimSpace(serviceTier), model.ServiceTierDefaultRequestValue)
	settings := rollout.ThreadSettingsApplied{
		Model:                      strings.TrimSpace(modelID),
		ModelProviderID:            strings.TrimSpace(providerID),
		ServiceTier:                &tier,
		ApprovalPolicy:             string(approvalPolicy),
		ApprovalsReviewer:          requestedReviewer,
		RequestedApprovalsReviewer: &requestedReviewer,
		PermissionProfile:          json.RawMessage(profileJSON),
		CWD:                        cwd,
		RuntimeWorkspaceRoots:      &roots,
		CollaborationMode:          execTurnContextCollaborationMode(req, modelID, reasoningEffort),
		DisabledPluginIDs:          &disabledPluginIDs,
	}
	if value := strings.TrimSpace(reasoningEffort); value != "" {
		settings.ReasoningEffort = &value
	}
	if value := strings.TrimSpace(reasoningSummary); value != "" {
		settings.ReasoningSummary = &value
	}
	if value := strings.TrimSpace(personality); value != "" {
		settings.Personality = &value
	}
	if active := execActivePermissionProfile(options.PermissionProfile); len(active) > 0 {
		settings.ActivePermissionProfile = active
	}
	return settings, nil
}

func execActivePermissionProfile(resolution *config.SandboxPermissionProfileResolution) json.RawMessage {
	if resolution == nil {
		return nil
	}
	id := strings.TrimSpace(resolution.ID)
	switch id {
	case "", string(sandbox.SandboxReadOnly), string(sandbox.SandboxWorkspaceWrite), string(sandbox.SandboxDangerFullAccess):
		return nil
	}
	encoded, err := json.Marshal(&sandbox.ActivePermissionProfile{ID: id})
	if err != nil {
		return nil
	}
	return encoded
}

func execTurnContextRecord(req *Request, turnID string, modelID string, approvalPolicy sandbox.AskForApproval, approvalsReviewer string, options execTurnContextOptions) (rollout.TurnContextRecord, error) {
	profile := sandboxPermissionProfile(options.PermissionProfile)
	if profile == nil {
		fallback := sandbox.ReadOnlyPermissionProfile()
		profile = &fallback
	}
	profileJSON, err := sandbox.RuntimePermissionProfileJSON(*profile)
	if err != nil {
		return rollout.TurnContextRecord{}, fmt.Errorf("encode turn context permission profile: %w", err)
	}
	disabledPluginIDs := []string{}
	realtimeActive := false
	context := rollout.TurnContextRecord{
		TurnID:             strings.TrimSpace(turnID),
		RootTurnID:         strings.TrimSpace(turnID),
		DisabledPluginIDs:  &disabledPluginIDs,
		CWD:                requestCWD(req),
		ApprovalPolicy:     string(approvalPolicy),
		ApprovalsReviewer:  strings.TrimSpace(approvalsReviewer),
		SandboxPolicy:      execTurnContextSandboxPolicy(profile.LegacySandboxPolicy()),
		PermissionProfile:  json.RawMessage(profileJSON),
		Model:              strings.TrimSpace(modelID),
		CompHash:           strings.TrimSpace(options.ModelInfo.CompHash),
		MultiAgentVersion:  execMultiAgentVersionForRequest(req),
		RealtimeActive:     &realtimeActive,
		CyberAccessProgram: strings.TrimSpace(options.CyberAccessProgram),
		Effort:             strings.TrimSpace(options.ReasoningEffort),
		Summary:            rollout.TurnContextSummaryPlaceholder,
	}
	if mode := execTurnContextCollaborationMode(req, modelID, options.ReasoningEffort); len(mode) > 0 {
		context.CollaborationMode = mode
	}
	return context, nil
}

func execTurnContextSandboxPolicy(policy *sandbox.SandboxPolicy) any {
	if policy == nil {
		return map[string]any{"type": "read-only"}
	}
	switch policy.Kind {
	case sandbox.SandboxDangerFullAccess:
		return map[string]any{"type": "danger-full-access"}
	case sandbox.SandboxReadOnly:
		result := map[string]any{"type": "read-only"}
		if policy.NetworkAccess {
			result["network_access"] = true
		}
		return result
	case sandbox.SandboxWorkspaceWrite:
		result := map[string]any{
			"type":                   "workspace-write",
			"network_access":         policy.NetworkAccess,
			"exclude_tmpdir_env_var": policy.ExcludeTmpdirEnvVar,
			"exclude_slash_tmp":      policy.ExcludeSlashTmp,
		}
		if len(policy.WritableRoots) > 0 {
			result["writable_roots"] = append([]string(nil), policy.WritableRoots...)
		}
		return result
	case "external-sandbox":
		networkAccess := policy.ExternalNetwork
		if networkAccess == "" {
			networkAccess = sandbox.NetworkRestricted
		}
		return map[string]any{"type": "external-sandbox", "network_access": networkAccess}
	default:
		return map[string]any{"type": string(policy.Kind)}
	}
}

func execTurnContextCollaborationMode(req *Request, modelID string, reasoningEffort string) json.RawMessage {
	if req == nil || req.CollaborationMode == nil {
		return nil
	}
	mode := cloneAnyMap(req.CollaborationMode)
	settings, _ := mode["settings"].(map[string]any)
	if settings == nil {
		settings = map[string]any{}
		mode["settings"] = settings
	}
	settings["model"] = strings.TrimSpace(modelID)
	if effort := strings.TrimSpace(reasoningEffort); effort != "" {
		settings["reasoning_effort"] = effort
	}
	encoded, err := json.Marshal(mode)
	if err != nil {
		return nil
	}
	return encoded
}

func cloneAnyMap(values map[string]any) map[string]any {
	cloned := make(map[string]any, len(values))
	for key, value := range values {
		if nested, ok := value.(map[string]any); ok {
			cloned[key] = cloneAnyMap(nested)
			continue
		}
		cloned[key] = value
	}
	return cloned
}

func execStartTurnSnapshot(metadata *session.Metadata, turnID string, now time.Time) {
	if metadata == nil || strings.TrimSpace(turnID) == "" {
		return
	}
	startedAt := now.Unix()
	for i := range metadata.RolloutTurns {
		if metadata.RolloutTurns[i].ID != turnID {
			continue
		}
		metadata.RolloutTurns[i].Status = "running"
		if metadata.RolloutTurns[i].StartedAt == nil {
			metadata.RolloutTurns[i].StartedAt = &startedAt
		}
		metadata.RolloutTurns[i].CompletedAt = nil
		metadata.RolloutTurns[i].DurationMS = nil
		metadata.RolloutTurns[i].ErrorMessage = ""
		metadata.RolloutTurns[i].CodexErrorInfo = nil
		return
	}
	metadata.RolloutTurns = append(metadata.RolloutTurns, session.TurnSnapshot{ID: turnID, Status: "running", StartedAt: &startedAt})
}

// execPersistedHistoryMode returns the rollout history mode to persist for an
// exec session. Fresh persistent sessions use Rust's "paginated" default
// (Rust #38774 requests paginated history when codex exec starts a persistent
// thread); an existing session keeps its persisted mode. The previous code
// reused the fork-mode value "all" (session.ForkAll), which is not a valid
// history mode: Rust's app-server only accepts "legacy"/"paginated" and
// rejects the session, which makes Desktop app handoff (/app) silently fail to
// open the thread.
func execPersistedHistoryMode(existing *session.Record, fresh bool) string {
	if fresh {
		return "paginated"
	}
	if existing != nil {
		historyMode := strings.TrimSpace(existing.Metadata.HistoryMode)
		switch historyMode {
		case "legacy", "paginated":
			return existing.Metadata.HistoryMode
		}
		if historyMode != "" {
			return "legacy"
		}
		// The embedded TUI reserves and saves its thread before the first user
		// turn reaches exec. That placeholder is still a new Rust thread and uses
		// paginated history; only a record with durable history and no declared
		// mode is a legacy import.
		if len(existing.Items) == 0 && len(existing.Metadata.RolloutTurns) == 0 {
			return "paginated"
		}
	}
	return "legacy"
}

func (r *Runner) persistInterruptedSession(threadID string, turnID string, cause error, interruptMessage bool) error {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil
	}
	store := r.sessionStore()
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		return err
	}
	now := r.now().UTC()
	completedAt := now.Unix()
	found := false
	for i := range record.Metadata.RolloutTurns {
		if record.Metadata.RolloutTurns[i].ID == turnID {
			record.Metadata.RolloutTurns[i].Status = "interrupted"
			record.Metadata.RolloutTurns[i].CompletedAt = &completedAt
			record.Metadata.RolloutTurns[i].ErrorMessage = cause.Error()
			found = true
			break
		}
	}
	if !found {
		record.Metadata.RolloutTurns = append(record.Metadata.RolloutTurns, session.TurnSnapshot{ID: turnID, Status: "interrupted", CompletedAt: &completedAt, ErrorMessage: cause.Error()})
	}
	record.UpdatedAt = now
	record.RecencyAt = now
	var marker session.Item
	if interruptMessage {
		marker = execInterruptedTurnMarker(turnID, now)
		record.Items = append(record.Items, execMissingSessionItems(record.Items, []session.Item{marker})...)
	}
	if err := store.Save(record); err != nil {
		return err
	}
	path, err := rollout.FindThreadPath(r.CodexHome, threadID, false)
	if err != nil {
		return nil
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	defer recorder.Close()
	// Rust emits a final rate-limit observation even when sampling is stopped
	// before a complete response can report usage.
	if err := recorder.AppendTokenCount(nil, execEmptyRateLimitSnapshot(), now); err != nil {
		return err
	}
	if interruptMessage {
		if err := rollout.AppendSessionItems(recorder, []session.Item{marker}, now); err != nil {
			return err
		}
	}
	return recorder.AppendTurnAborted(turnID, "interrupted", now, 0)
}

func execInterruptedTurnMarker(turnID string, now time.Time) session.Item {
	const guidance = "The previous turn was interrupted on purpose. Any running unified exec processes may still be running in the background. If any tools/commands were aborted, they may have partially executed."
	text := "<turn_aborted>\n" + guidance + "\n</turn_aborted>"
	return session.Item{
		ID:        "turn-aborted-" + safeSessionItemID(turnID),
		Type:      "message",
		Role:      "developer",
		Text:      text,
		Content:   []session.ContentPart{{Type: "input_text", Text: text}},
		CreatedAt: now,
		Metadata:  map[string]any{"kind": "turn_aborted", "turnId": turnID},
	}
}

func execEmptyRateLimitSnapshot() map[string]any {
	return map[string]any{
		"limit_id": "codex", "limit_name": nil, "primary": nil, "secondary": nil,
		"credits": nil, "individual_limit": nil, "spend_control_reached": nil,
		"plan_type": nil, "rate_limit_reached_type": nil,
	}
}

func (r *Runner) persistFailedSession(threadID string, turnID string, cause error) error {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" || cause == nil {
		return nil
	}
	store := r.sessionStore()
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		return err
	}
	now := r.now().UTC()
	completedAt := now.Unix()
	codexErrorInfo := execCodexErrorInfo(cause)
	rootTurnID := turnID
	found := false
	for i := range record.Metadata.RolloutTurns {
		if record.Metadata.RolloutTurns[i].ID != turnID {
			continue
		}
		record.Metadata.RolloutTurns[i].Status = "failed"
		record.Metadata.RolloutTurns[i].CompletedAt = &completedAt
		record.Metadata.RolloutTurns[i].ErrorMessage = cause.Error()
		record.Metadata.RolloutTurns[i].CodexErrorInfo = codexErrorInfo
		if value := strings.TrimSpace(record.Metadata.RolloutTurns[i].RootTurnID); value != "" {
			rootTurnID = value
		}
		found = true
		break
	}
	if !found {
		record.Metadata.RolloutTurns = append(record.Metadata.RolloutTurns, session.TurnSnapshot{ID: turnID, RootTurnID: rootTurnID, Status: "failed", CompletedAt: &completedAt, ErrorMessage: cause.Error(), CodexErrorInfo: codexErrorInfo})
	}
	record.UpdatedAt = now
	record.RecencyAt = now
	if err := store.Save(record); err != nil {
		return err
	}
	path, err := rollout.FindThreadPath(r.CodexHome, threadID, false)
	if err != nil {
		return nil
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	defer recorder.Close()
	return recorder.AppendTurnCompleteWithError(rootTurnID, turnID, rollout.TurnCompleteError{
		Message: cause.Error(), CodexErrorInfo: codexErrorInfo,
	}, now, execTurnDurationMS(record, turnID, now))
}

func execCodexErrorInfo(err error) any {
	var responsesErr *model.ResponsesAPIError
	if errors.As(err, &responsesErr) && responsesErr != nil {
		status := responsesErr.StatusCode
		return map[string]any{"http_connection_failed": map[string]any{"http_status_code": status}}
	}
	return nil
}

func execTokenUsageForResult(resumeContext *execResumeContext, result *turn.AgentLoopResult, modelID string, cfg *config.Config) *protocol.ThreadTokenUsage {
	if result == nil {
		return nil
	}
	last := lastExecAgentResponseUsage(result)
	aggregate := result.Usage
	if aggregate == (model.AgentUsage{}) {
		aggregate = last
	}
	if aggregate == (model.AgentUsage{}) && last == (model.AgentUsage{}) {
		return nil
	}
	total := protocol.Usage{}
	if resumeContext != nil && resumeContext.Record != nil {
		total = execStoredTokenUsage(resumeContext.Record.Metadata.Extra).Total
		if total.TotalTokens == 0 {
			total.TotalTokens = int64(compact.EstimateTokens(execCompactItemsFromSession(resumeContext.Record.Items)))
		}
	}
	addProtocolUsage(&total, protocolUsageFromAgentUsage(aggregate))
	return &protocol.ThreadTokenUsage{
		Total:              total,
		Last:               protocolUsageFromAgentUsage(last),
		ModelContextWindow: effectiveExecModelContextWindow(modelID, cfg),
	}
}

func lastExecAgentResponseUsage(result *turn.AgentLoopResult) model.AgentUsage {
	if result == nil {
		return model.AgentUsage{}
	}
	responses := result.ModelResponses()
	for i := len(responses) - 1; i >= 0; i-- {
		if responses[i] != nil {
			return responses[i].Usage
		}
	}
	return result.Usage
}

func protocolUsageFromAgentUsage(usage model.AgentUsage) protocol.Usage {
	return protocol.Usage{
		InputTokens:           usage.InputTokens,
		CachedInputTokens:     usage.CachedInputTokens,
		CacheWriteInputTokens: usage.CacheWriteInputTokens,
		OutputTokens:          usage.OutputTokens,
		ReasoningOutputTokens: usage.ReasoningOutputTokens,
		TotalTokens:           model.AgentUsageTotalTokens(usage),
	}
}

func addProtocolUsage(total *protocol.Usage, usage protocol.Usage) {
	if total == nil {
		return
	}
	total.InputTokens += usage.InputTokens
	total.CachedInputTokens += usage.CachedInputTokens
	total.CacheWriteInputTokens += usage.CacheWriteInputTokens
	total.OutputTokens += usage.OutputTokens
	total.ReasoningOutputTokens += usage.ReasoningOutputTokens
	total.TotalTokens += usage.TotalTokens
}

func effectiveExecModelContextWindow(modelID string, cfg *config.Config) *int64 {
	info := execModelInfo(modelID, cfg)
	window := info.ContextWindow
	if window <= 0 {
		window = info.MaxContextWindow
	}
	if window <= 0 {
		return nil
	}
	percent := info.EffectiveContextWindowPercent
	if percent <= 0 {
		percent = 95
	}
	window = window * int64(percent) / 100
	if window <= 0 {
		return nil
	}
	return &window
}

func execModelInfo(modelID string, cfg *config.Config) model.ModelInfo {
	modelConfig := &model.ModelsManagerConfig{}
	if cfg != nil {
		if value, ok := intFromAny(cfg.Values["model_context_window"]); ok && value > 0 {
			modelConfig.ModelContextWindow = int64(value)
		}
		if value, ok := intFromAny(cfg.Values["model_auto_compact_token_limit"]); ok && value > 0 {
			modelConfig.ModelAutoCompactTokenLimit = int64(value)
		}
	}
	if catalog := model.ModelsCatalogFromConfigValues(configValues(cfg)); catalog != nil {
		return model.NewStaticModelsManager(*catalog).GetModelInfo(modelID, modelConfig)
	}
	return model.NewBundledModelsManager().GetModelInfo(modelID, modelConfig)
}

// fallbackModelMetadataWarning mirrors Rust's
// `Session::maybe_emit_model_warnings_for_turn` message for a turn whose model
// resolved to synthesized metadata instead of a catalog entry.
func fallbackModelMetadataWarning(modelID string, info model.ModelInfo) (string, bool) {
	slug := strings.TrimSpace(modelID)
	if slug == "" || !info.UsedFallbackModelMetadata {
		return "", false
	}
	return fmt.Sprintf(
		"Model metadata for `%s` not found. Defaulting to fallback metadata; this can degrade performance and cause issues.",
		slug,
	), true
}

func execModelTokenBudgetDefaults(info model.ModelInfo) *config.TokenBudgetDefaults {
	if info.ModelMessages == nil || info.ModelMessages.TokenBudget == nil {
		return nil
	}
	defaults := info.ModelMessages.TokenBudget
	return &config.TokenBudgetDefaults{
		HistoryNotesAPIVersion:          defaults.HistoryNotesAPIVersion,
		ReminderThresholdTokens:         defaults.ReminderThresholdTokens,
		ReminderMessageTemplate:         defaults.ReminderMessageTemplate,
		GuidanceMessage:                 defaults.GuidanceMessage,
		AutoCompactFallbackPrompt:       defaults.AutoCompactFallbackPrompt,
		AutoCompactFallbackBufferTokens: defaults.AutoCompactFallbackBufferTokens,
	}
}

// execAutoCompactFallbackFollowUp mirrors the app-server auto-compact fallback
// follow-up (RuntimeRouter::autoCompactFallbackFollowUp) and Rust
// token_budget::maybe_record: the token-budget reminder fires once per window
// when the base window remaining drops to the reminder threshold, and the
// model-owned fallback prompt fires once per window when the base window is
// exactly exhausted without forcing compaction.
func (r *Runner) execAutoCompactFallbackFollowUp(cfg *config.Config, modelID string) turn.SamplingFollowUp {
	if cfg == nil {
		return nil
	}
	info := execModelInfo(modelID, cfg)
	tokenBudget, err := cfg.TokenBudgetConfigWithDefaults(execModelTokenBudgetDefaults(info))
	if err != nil || tokenBudget == nil || !tokenBudget.Enabled {
		return nil
	}
	prompt := strings.TrimSpace(tokenBudget.AutoCompactFallbackPrompt)
	buffer := 0
	if tokenBudget.AutoCompactFallbackBufferTokens != nil {
		buffer = *tokenBudget.AutoCompactFallbackBufferTokens
	}
	reminderThreshold := 0
	if tokenBudget.ReminderThresholdTokens != nil {
		reminderThreshold = *tokenBudget.ReminderThresholdTokens
	}
	reminderTemplate := strings.TrimSpace(tokenBudget.ReminderMessageTemplate)
	if (prompt == "" || buffer <= 0) && (reminderThreshold <= 0 || reminderTemplate == "") {
		return nil
	}
	resolvedWindow := info.ContextWindow
	if resolvedWindow <= 0 {
		resolvedWindow = info.MaxContextWindow
	}
	limit := resolvedWindow * 9 / 10
	if info.AutoCompactTokenLimit > 0 && (limit == 0 || info.AutoCompactTokenLimit < limit) {
		limit = info.AutoCompactTokenLimit
	}
	if limit <= 0 {
		return nil
	}
	reminderDelivered := false
	fallbackDelivered := false
	return func(ctx *turn.SamplingFollowUpContext) []any {
		if ctx == nil {
			return nil
		}
		status := compact.Evaluate(compact.Policy{Enabled: true, TokenLimit: int(limit), FallbackBufferTokens: buffer}, int(model.AgentUsageTotalTokens(ctx.Usage)))
		if status.BaseWindowTokensRemaining == nil {
			return nil
		}
		remaining := *status.BaseWindowTokensRemaining
		var items []any
		// The reminder fires even when compaction is already due (Rust records
		// it before the roll-over check).
		if !reminderDelivered && reminderThreshold > 0 && reminderTemplate != "" && remaining <= reminderThreshold {
			if item := model.DeveloperMessageInputItem(strings.ReplaceAll(reminderTemplate, "{n_remaining}", strconv.Itoa(remaining))); item != nil {
				items = append(items, item)
				reminderDelivered = true
			}
		}
		if !fallbackDelivered && !status.ShouldCompact && prompt != "" && buffer > 0 && remaining == 0 {
			if item := model.DeveloperMessageInputItem(prompt); item != nil {
				items = append(items, item)
				fallbackDelivered = true
			}
		}
		return items
	}
}

// execMidTurnSamplingCompaction mirrors Rust's mid-turn roll-over for exec
// runs: when a turn still needs follow-up and the auto-compact token limit is
// reached, the in-flight conversation is compacted in place and the sampling
// loop continues against the compacted history instead of executing the
// pending tool calls. The active context is measured from the last sampled
// response (Rust's context_window_token_status), not the accumulated turn
// usage.
func (r *Runner) execMidTurnSamplingCompaction(cfg *config.Config, modelID string, providerID string, cyberAccessProgram string, agent model.AgentRunner, req *Request, threadID string, turnID string, userPrompt string, userInputs []turn.TurnUserInput, resumeContext *execResumeContext, eventSink *execEventSink, startupItems []any, additionalInputItems []any, liveItems *session.LiveThreadItems, liveRecorder *execTurnItemRecorder) turn.SamplingCompaction {
	if r == nil || req == nil || req.Exec.Ephemeral || cfg == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	return func(ctx *turn.SamplingCompactionContext) (*turn.SamplingCompactionResult, error) {
		if ctx == nil || ctx.Result == nil || ctx.Response == nil {
			return nil, nil
		}
		store := r.sessionStore()
		record, err := store.Read(session.ThreadID(threadID), true, true)
		if err != nil || record == nil {
			return nil, err
		}
		status := compact.Evaluate(execCompactPolicy(record, modelID, cfg), int(model.AgentUsageTotalTokens(ctx.Response.Usage)))
		if !status.ShouldCompact {
			return nil, nil
		}
		// The conversation to compact is the persisted thread history plus any
		// completed live items waiting in the fork overlay. Live callbacks
		// normally commit each item before this point, so this also protects
		// against a narrow append race.
		historyItems := append([]session.Item(nil), record.Items...)
		if liveItems != nil {
			historyItems = append(historyItems, session.MissingItems(historyItems, liveItems.Snapshot())...)
		}
		history := execCompactItemsFromSession(historyItems)
		itemMetadata := map[string]any{}
		if resumeContext != nil && resumeContext.Record != nil {
			itemMetadata = map[string]any{"resumed": true}
		}
		turnItems := sessionItemsForTurnAdmitted(turnID, userPrompt, userInputs, ctx.Result, r.now().UTC(), itemMetadata, &execImageGenerationContext{CodexHome: r.CodexHome, ThreadID: threadID}, execRequestPlanMode(req), req.AdmittedUserItemUUID, req.ClientUserMessageID)
		seen := make(map[string]struct{}, len(history))
		for i := range history {
			if history[i].ID != "" {
				seen[history[i].ID] = struct{}{}
			}
		}
		for _, item := range execCompactItemsFromSession(turnItems) {
			if item.ID != "" {
				if _, ok := seen[item.ID]; ok {
					continue
				}
				seen[item.ID] = struct{}{}
			}
			history = append(history, item)
		}
		compactionProtocol := compact.RemoteCompactionUnsupported
		if execProviderSupportsRemoteCompaction(cfg, providerID) {
			compactionProtocol = compact.RemoteCompactionV2
		}
		promptText := compact.SummarizationPrompt
		if cfg != nil {
			if configured, promptErr := compactPromptForExecConfig(cfg); promptErr == nil && strings.TrimSpace(configured) != "" {
				promptText = configured
			}
		}
		request := &compact.Request{
			ThreadID:       threadID,
			TurnID:         turnID,
			Trigger:        compact.TriggerAuto,
			Reason:         status.Reason,
			Phase:          compact.PhaseMidTurn,
			Prompt:         promptText,
			History:        history,
			StartedAt:      r.now().UTC(),
			RemoteProtocol: compactionProtocol,
		}
		if request.Reason == "" {
			request.Reason = compact.ReasonTokenLimit
		}
		remoteRunner := execCompactRunnerForProvider(agent, cfg, modelID, providerID, cyberAccessProgram, execCompactBaseInstructions(cfg, modelID))
		if concrete, ok := remoteRunner.(*execAgentCompactRunner); ok {
			if cfg != nil {
				concrete.featureSettings = cfg.FeatureSettings()
			}
		}
		eventSink.EmitInternal(protocol.Compacting())
		defer func() { eventSink.EmitInternal(protocol.Compacted()) }()
		interrupt := execSamplingInterrupt(req)
		if interrupt != nil {
			if _, err := interrupt.Register(ctx.Context, turnID, nil); err != nil {
				return nil, err
			}
			defer interrupt.Unregister()
		}
		// Only legacy hosts without any agent runner keep the old local helper
		// fallback. A real unsupported-provider model runner takes the Rust
		// local model-summarization path and must surface its own failures.
		remoteOptions := &compact.RemoteOptions{
			Runner:          remoteRunner,
			MaxSummaryChars: 4000,
			FallbackToLocal: remoteRunner == nil && compactionProtocol != compact.RemoteCompactionV2,
		}
		if compactionProtocol != compact.RemoteCompactionV2 {
			remoteOptions.Runner = nil
			remoteOptions.LocalModelRunner = remoteRunner
		}
		compacted, err := compact.CompactRemotely(context.Background(), request, remoteOptions)
		if err != nil {
			return nil, err
		}
		if compacted == nil || !compacted.Succeeded() || len(compacted.NewHistory) == 0 {
			return nil, errors.New("context compaction did not produce a replacement history")
		}
		now := r.now().UTC()
		compactedItems := execSessionItemsFromCompact(compacted.NewHistory, now)
		// Rust #49598 (`Session::replace_compacted_history`): goal edits are
		// published outside the running compaction task, so an edit accepted
		// after the compaction input snapshot is neither summarized nor part of
		// the replacement. Re-read the stored history and keep those edits, in
		// their original order, after it.
		if latest, latestErr := store.Read(session.ThreadID(threadID), true, true); latestErr == nil && latest != nil {
			compactedItems = retainExecGoalInstructionsAcrossCompaction(compactedItems, latest.Items, execUserGoalInstructionIDs(request.History))
		}
		record.Items = compactedItems
		record.UpdatedAt = now
		record.RecencyAt = now
		extra := cloneExecAnyMap(record.Metadata.Extra)
		if extra == nil {
			extra = map[string]any{}
		}
		extra["compacted_at"] = now.Format(time.RFC3339Nano)
		extra["auto_compacted_at"] = now.Format(time.RFC3339Nano)
		extra["compaction_summary"] = compacted.Summary
		extra["compaction_reason"] = string(request.Reason)
		extra["compaction_trigger"] = string(request.Trigger)
		extra["compaction_phase"] = string(request.Phase)
		extra["compaction_status"] = string(compacted.Status)
		extra["compaction_source"] = string(compacted.Source)
		extra["token_status"] = map[string]any{
			"activeContextTokens":      compact.EstimateTokens(compacted.NewHistory),
			"shouldCompact":            false,
			"newContextWindowRequired": false,
		}
		usage := execStoredTokenUsage(extra)
		if usage.Total.TotalTokens == 0 {
			usage.Total.TotalTokens = int64(status.ActiveContextTokens)
		}
		if compacted.Usage != nil {
			last := protocol.Usage{
				InputTokens:           compacted.Usage.InputTokens,
				CachedInputTokens:     compacted.Usage.CachedInputTokens,
				CacheWriteInputTokens: compacted.Usage.CacheWriteInputTokens,
				OutputTokens:          compacted.Usage.OutputTokens,
				ReasoningOutputTokens: compacted.Usage.ReasoningOutputTokens,
				TotalTokens:           compacted.Usage.InputTokens + compacted.Usage.OutputTokens,
			}
			addProtocolUsage(&usage.Total, last)
			usage.Last = last
		} else {
			usage.Last = protocol.Usage{TotalTokens: int64(compact.EstimateTokens(compacted.NewHistory))}
		}
		usage.ModelContextWindow = effectiveExecModelContextWindow(modelID, cfg)
		record.Metadata.Extra = execTokenUsageMetadata(extra, &usage)
		if err := liveItems.Rebase(func() error { return store.Save(record) }); err != nil {
			return nil, err
		}
		if liveRecorder != nil {
			liveRecorder.reset()
		}
		if err := r.appendExecCompacted(threadID, record, compacted.Summary, now); err != nil {
			return nil, err
		}
		// Preserve the run's non-conversation prefix items (permissions,
		// environment context, additional inputs) so the compacted context
		// continues with the same injected state.
		prefix := append(append([]any(nil), startupItems...), additionalInputItems...)
		compactedInputItems := session.InputItemsFromItems(compactedItems, &session.HistoryBuildOptions{
			IncludeToolOutputs: true,
			CWD:                strings.TrimSpace(record.Metadata.CWD),
		})
		return &turn.SamplingCompactionResult{
			Compacted:          true,
			InputItems:         append(prefix, compactedInputItems...),
			PreviousResponseID: "",
		}, nil
	}
}

func execTokenUsageMetadata(extra map[string]any, usage *protocol.ThreadTokenUsage) map[string]any {
	if usage == nil {
		return extra
	}
	out := cloneExecAnyMap(extra)
	if out == nil {
		out = map[string]any{}
	}
	total := execProtocolUsageMetadata(usage.Total)
	last := execProtocolUsageMetadata(usage.Last)
	out["total_token_usage"] = total
	out["last_token_usage"] = last
	if usage.ModelContextWindow != nil && *usage.ModelContextWindow > 0 {
		out["model_context_window"] = *usage.ModelContextWindow
	}
	out["token_usage_info"] = map[string]any{
		"total_token_usage":             total,
		"last_token_usage":              last,
		"model_context_window":          execContextWindowMetadataValue(usage.ModelContextWindow),
		"last_usage_includes_reasoning": execTokenUsageIncludesReasoning(extra),
	}
	return out
}

// execStoredReasoningIncluded reports the reasoning-inclusion decision saved
// with a thread's token usage. Rust #57839 keeps that decision inside
// `token_usage_info.last_usage_includes_reasoning` so resume and fork preserve
// it; Go rollouts written before the move stored the same bit beside the usage
// map as `server_reasoning_included`, so both are honored. The bool result is
// false when the record carries neither form (legacy count).
func execStoredReasoningIncluded(extra map[string]any) (bool, bool) {
	if info, ok := extra["token_usage_info"].(map[string]any); ok {
		if value, ok := info["last_usage_includes_reasoning"]; ok && value != nil {
			if out, ok := value.(bool); ok {
				return out, true
			}
		}
	}
	if value, ok := extra["server_reasoning_included"].(bool); ok {
		return value, true
	}
	return false, false
}

// execTokenUsageIncludesReasoning reports whether the saved usage already
// accounts for retained reasoning. A record with neither saved form falls back
// to Rust's legacy count, which re-estimates retained reasoning.
func execTokenUsageIncludesReasoning(extra map[string]any) bool {
	value, _ := execStoredReasoningIncluded(extra)
	return value
}

func execProtocolUsageMetadata(usage protocol.Usage) map[string]any {
	return map[string]any{
		"input_tokens":             usage.InputTokens,
		"cached_input_tokens":      usage.CachedInputTokens,
		"cache_write_input_tokens": usage.CacheWriteInputTokens,
		"output_tokens":            usage.OutputTokens,
		"reasoning_output_tokens":  usage.ReasoningOutputTokens,
		"total_tokens":             usage.TotalTokens,
	}
}

func execContextWindowMetadataValue(value *int64) any {
	if value == nil || *value <= 0 {
		return nil
	}
	return *value
}

func execStoredTokenUsage(extra map[string]any) protocol.ThreadTokenUsage {
	if extra == nil {
		return protocol.ThreadTokenUsage{}
	}
	info, _ := extra["token_usage_info"].(map[string]any)
	totalRaw := execFirstMapValue(info, "total_token_usage", "totalTokenUsage", "total")
	lastRaw := execFirstMapValue(info, "last_token_usage", "lastTokenUsage", "last")
	windowRaw := execFirstMapValue(info, "model_context_window", "modelContextWindow")
	if totalRaw == nil {
		totalRaw = execFirstMapValue(extra, "total_token_usage", "totalTokenUsage", "total")
	}
	if lastRaw == nil {
		lastRaw = execFirstMapValue(extra, "last_token_usage", "lastTokenUsage", "last")
	}
	if windowRaw == nil {
		windowRaw = execFirstMapValue(extra, "model_context_window", "modelContextWindow")
	}
	usage := protocol.ThreadTokenUsage{Total: execProtocolUsageFromAny(totalRaw), Last: execProtocolUsageFromAny(lastRaw)}
	if window := execInt64FromAny(windowRaw); window > 0 {
		usage.ModelContextWindow = &window
	}
	return usage
}

func execProtocolUsageFromAny(value any) protocol.Usage {
	values, _ := value.(map[string]any)
	usage := protocol.Usage{
		InputTokens:           execInt64FromAny(execFirstMapValue(values, "input_tokens", "inputTokens")),
		CachedInputTokens:     execInt64FromAny(execFirstMapValue(values, "cached_input_tokens", "cachedInputTokens")),
		CacheWriteInputTokens: execInt64FromAny(execFirstMapValue(values, "cache_write_input_tokens", "cacheWriteInputTokens")),
		OutputTokens:          execInt64FromAny(execFirstMapValue(values, "output_tokens", "outputTokens")),
		ReasoningOutputTokens: execInt64FromAny(execFirstMapValue(values, "reasoning_output_tokens", "reasoningOutputTokens")),
		TotalTokens:           execInt64FromAny(execFirstMapValue(values, "total_tokens", "totalTokens")),
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	return usage
}

func execFirstMapValue(values map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, ok := values[key]; ok {
			return value
		}
	}
	return nil
}

func execInt64FromAny(value any) int64 {
	switch typed := value.(type) {
	case int:
		return int64(typed)
	case int32:
		return int64(typed)
	case int64:
		return typed
	case float32:
		return int64(typed)
	case float64:
		return int64(typed)
	case json.Number:
		parsed, _ := typed.Int64()
		return parsed
	default:
		return 0
	}
}

func cloneExecAnyMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func (r *Runner) compactResumeBeforeTurn(ctx context.Context, resumeContext *execResumeContext, threadID string, turnID string, modelID string, providerID string, cyberAccessProgram string, cfg *config.Config, agent model.AgentRunner, sink *execEventSink, interrupts ...*turn.SamplingInterrupt) (bool, error) {
	if resumeContext == nil || resumeContext.Record == nil {
		return false, nil
	}
	record := resumeContext.Record
	status := execCompactStatus(record, modelID, cfg)
	if !status.ShouldCompact {
		return false, nil
	}
	// Rust does not surface compaction lifecycle events in the exec JSON/SDK
	// stream; it emits a single warning error item after the resumed turn. Keep
	// the compacting/compacted status events internal for the TUI only so the
	// public event stream matches Rust.
	sink.EmitInternal(protocol.Compacting())
	defer func() { sink.EmitInternal(protocol.Compacted()) }()
	compactionProtocol := compact.RemoteCompactionUnsupported
	if execProviderSupportsRemoteCompaction(cfg, providerID) {
		compactionProtocol = compact.RemoteCompactionV2
	}
	promptText := compact.SummarizationPrompt
	if cfg != nil {
		if configured, promptErr := compactPromptForExecConfig(cfg); promptErr == nil && strings.TrimSpace(configured) != "" {
			promptText = configured
		}
	}
	request := &compact.Request{
		ThreadID:       threadID,
		TurnID:         turnID,
		Trigger:        compact.TriggerAuto,
		Reason:         status.Reason,
		Phase:          compact.PhasePreTurn,
		Prompt:         promptText,
		History:        execCompactItemsFromSession(record.Items),
		StartedAt:      r.now().UTC(),
		RemoteProtocol: compactionProtocol,
	}
	if request.Reason == "" {
		request.Reason = compact.ReasonTokenLimit
	}
	remoteRunner := execCompactRunnerForProvider(agent, cfg, modelID, providerID, cyberAccessProgram, firstNonEmpty(strings.TrimSpace(record.Metadata.BaseInstructions), execCompactBaseInstructions(cfg, modelID)))
	if concrete, ok := remoteRunner.(*execAgentCompactRunner); ok {
		if cfg != nil {
			concrete.featureSettings = cfg.FeatureSettings()
		}
	}
	if len(interrupts) > 0 && interrupts[0] != nil {
		if _, err := interrupts[0].Register(ctx, turnID, nil); err != nil {
			return false, err
		}
		defer interrupts[0].Unregister()
	}
	remoteOptions := &compact.RemoteOptions{
		Runner:          remoteRunner,
		MaxSummaryChars: 4000,
		FallbackToLocal: remoteRunner == nil && compactionProtocol != compact.RemoteCompactionV2,
	}
	if compactionProtocol != compact.RemoteCompactionV2 {
		remoteOptions.Runner = nil
		remoteOptions.LocalModelRunner = remoteRunner
	}
	compacted, err := compact.CompactRemotely(ctx, request, remoteOptions)
	if err != nil {
		return false, err
	}
	if compacted == nil || !compacted.Succeeded() || len(compacted.NewHistory) == 0 {
		return false, errors.New("context compaction did not produce a replacement history")
	}
	now := r.now().UTC()
	compactedItems := execSessionItemsFromCompact(compacted.NewHistory, now)
	// Rust #49598 (`Session::replace_compacted_history`): goal edits are
	// published outside the running compaction task, so an edit accepted after
	// the compaction input snapshot is neither summarized nor part of the
	// replacement. Re-read the stored history and keep those edits, in their
	// original order, after it.
	if latest, latestErr := r.sessionStore().Read(session.ThreadID(threadID), true, true); latestErr == nil && latest != nil {
		compactedItems = retainExecGoalInstructionsAcrossCompaction(compactedItems, latest.Items, execUserGoalInstructionIDs(request.History))
	}
	record.Items = compactedItems
	record.UpdatedAt = now
	record.RecencyAt = now
	extra := cloneExecAnyMap(record.Metadata.Extra)
	if extra == nil {
		extra = map[string]any{}
	}
	extra["compacted_at"] = now.Format(time.RFC3339Nano)
	extra["auto_compacted_at"] = now.Format(time.RFC3339Nano)
	extra["compaction_summary"] = compacted.Summary
	extra["compaction_reason"] = string(request.Reason)
	extra["compaction_trigger"] = string(request.Trigger)
	extra["compaction_phase"] = string(request.Phase)
	extra["compaction_status"] = string(compacted.Status)
	extra["compaction_source"] = string(compacted.Source)
	extra["token_status"] = map[string]any{
		"activeContextTokens":      compact.EstimateTokens(compacted.NewHistory),
		"shouldCompact":            false,
		"newContextWindowRequired": false,
	}
	usage := execStoredTokenUsage(extra)
	if usage.Total.TotalTokens == 0 {
		usage.Total.TotalTokens = int64(status.ActiveContextTokens)
	}
	if compacted.Usage != nil {
		last := protocol.Usage{
			InputTokens:           compacted.Usage.InputTokens,
			CachedInputTokens:     compacted.Usage.CachedInputTokens,
			CacheWriteInputTokens: compacted.Usage.CacheWriteInputTokens,
			OutputTokens:          compacted.Usage.OutputTokens,
			ReasoningOutputTokens: compacted.Usage.ReasoningOutputTokens,
			TotalTokens:           compacted.Usage.InputTokens + compacted.Usage.OutputTokens,
		}
		addProtocolUsage(&usage.Total, last)
		usage.Last = last
	} else {
		usage.Last = protocol.Usage{TotalTokens: int64(compact.EstimateTokens(compacted.NewHistory))}
	}
	usage.ModelContextWindow = effectiveExecModelContextWindow(modelID, cfg)
	// Local re-estimation after compaction already charges every retained
	// reasoning item (Rust #55991 marks recomputed usage as including reasoning).
	extra["server_reasoning_included"] = true
	record.Metadata.Extra = execTokenUsageMetadata(extra, &usage)
	if err := r.sessionStore().Save(record); err != nil {
		return false, err
	}
	if err := r.appendExecCompacted(threadID, record, compacted.Summary, now); err != nil {
		return false, err
	}
	return true, nil
}

func execProviderSupportsRemoteCompaction(cfg *config.Config, providerID string) bool {
	provider, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	return err == nil && provider != nil && provider.SupportsRemoteCompaction()
}

func execCompactRunnerForProvider(agent model.AgentRunner, cfg *config.Config, modelID string, providerID string, cyberAccessProgram string, baseInstructions string) compact.RemoteRunner {
	if agent == nil {
		return nil
	}
	remote := execProviderSupportsRemoteCompaction(cfg, providerID)
	// A provider that advertises V2 must run on a runner that can return the
	// encrypted checkpoint. Plain host/test fakes remain valid for the local
	// model-summary path, but are never silently promoted to V2.
	if remote {
		capable, ok := agent.(model.RemoteCompactionV2Capable)
		if !ok || !capable.SupportsRemoteCompactionV2() {
			return nil
		}
	}
	// Unsupported providers still run the Rust local compaction path, which is
	// a model-generated summary. Returning nil here would make CompactRemotely
	// fall back to the string helper that caused the endless compaction loop.
	protocol := ""
	if remote {
		protocol = "v2"
	}
	betaHeader := ""
	var featureSettings map[string]bool
	if cfg != nil {
		featureSettings = cfg.FeatureSettings()
		betaHeader = features.ModelClientBetaFeaturesHeader(featureSettings)
	}
	return &execAgentCompactRunner{
		agent: agent, model: modelID, providerID: providerID,
		cyberAccessProgram: cyberAccessProgram, remoteProtocol: protocol, localModel: !remote,
		betaFeaturesHeader: betaHeader,
		instructions:       strings.TrimSpace(baseInstructions),
		featureSettings:    featureSettings,
	}
}

func execCompactBaseInstructions(cfg *config.Config, modelID string) string {
	if cfg != nil {
		if configured, err := baseInstructionsForConfig(cfg, ""); err == nil && strings.TrimSpace(configured) != "" {
			return configured
		}
	}
	info := execModelInfo(modelID, cfg)
	return strings.TrimSpace(info.ModelInstructions(""))
}

func compactPromptForExecConfig(cfg *config.Config) (string, error) {
	if cfg == nil {
		return compact.SummarizationPrompt, nil
	}
	if prompt := strings.TrimSpace(stringConfigValue(cfg, "compact_prompt")); prompt != "" {
		return prompt, nil
	}
	path := strings.TrimSpace(stringConfigValue(cfg, "experimental_compact_prompt_file"))
	if path == "" {
		return compact.SummarizationPrompt, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read experimental compact prompt file %s: %w", path, err)
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "", fmt.Errorf("experimental compact prompt file is empty: %s", path)
	}
	return text, nil
}

// execServerReasoningIncluded reports whether the last sampling request's usage
// already includes retained reasoning (Rust #55991). The server-reported flag
// wins; otherwise the model's Responses Lite setting decides.
func execServerReasoningIncluded(modelID string, reported *bool) bool {
	if reported != nil {
		return *reported
	}
	return execModelInfo(modelID, nil).UseResponsesLite
}

func execCompactStatus(record *session.Record, modelID string, cfg *config.Config) compact.TokenStatus {
	if record == nil {
		return compact.TokenStatus{}
	}
	policy := execCompactPolicy(record, modelID, cfg)
	stored := execStoredTokenUsage(record.Metadata.Extra)
	active := stored.Last.TotalTokens
	if active <= 0 {
		active = int64(compact.EstimateTokens(execCompactItemsFromSession(record.Items)))
	} else {
		// Rust derives the active context from the last server-reported total
		// plus an estimate of any local items recorded after the last
		// model-generated item (for example a persisted prompt from an
		// interrupted turn). Retained reasoning is re-estimated only when the
		// last sampling request did not report that the server includes it
		// (Rust #55991).
		serverReasoningIncluded := execModelInfo(modelID, cfg).UseResponsesLite
		// Rust #57839 reads the saved usage's own accounting decision; a usage
		// record that carries neither form keeps the model-derived default.
		if value, ok := execStoredReasoningIncluded(record.Metadata.Extra); ok {
			serverReasoningIncluded = value
		}
		// Persisted history does not save the live usage boundary (Rust #58404),
		// so pass -1 to use reset_last_usage_boundary: everything after the
		// latest model-generated item is estimated. Failed or usage-less output
		// therefore stays in the estimate instead of silently disappearing.
		active = int64(compact.EstimateActiveContextTokensWithUsageBoundary(
			execCompactItemsFromSession(record.Items), int(active), serverReasoningIncluded, -1))
	}
	status := compact.Evaluate(policy, int(active))
	if execStoredContextWindowRequired(record.Metadata.Extra) {
		status.ShouldCompact = true
		status.Reason = compact.ReasonContextWindowExceeded
		status.NewContextWindowRequired = true
	}
	return status
}

// execCompactPolicy mirrors Rust ModelInfo::auto_compact_token_limit and
// TurnContext::model_context_window for exec runs. The model's resolved
// window supplies the hard cap; the auto-compact limit is the smaller of the
// model's configured limit and 9/10 of the resolved window.
func execCompactPolicy(record *session.Record, modelID string, cfg *config.Config) compact.Policy {
	info := execModelInfo(modelID, cfg)
	resolvedWindow := info.ContextWindow
	if resolvedWindow <= 0 {
		resolvedWindow = info.MaxContextWindow
	}
	window := int64(0)
	if effective := effectiveExecModelContextWindow(modelID, cfg); effective != nil {
		window = *effective
	}
	limit := resolvedWindow * 9 / 10
	if info.AutoCompactTokenLimit > 0 && (limit == 0 || info.AutoCompactTokenLimit < limit) {
		limit = info.AutoCompactTokenLimit
	}
	policy := compact.Policy{Enabled: true, TokenLimit: int(limit), WindowTokens: int(window)}
	if stringConfigValue(cfg, "model_auto_compact_token_limit_scope") == "body_after_prefix" {
		// Mirrors Rust AutoCompactTokenLimitScope::BodyAfterPrefix: charge only
		// tokens grown after the carried window prefix against the limit.
		// Rust apply_rollout_reconstruction re-estimates the carried prefix
		// from the reconstructed history on every resume, so a persisted
		// server-observed baseline from a previous process does not survive.
		policy.Scope = compact.ScopeBodyAfterPrefix
		policy.PrefillTokens = compact.EstimateTokens(execCompactItemsFromSession(record.Items))
	}
	return policy
}

func execStoredContextWindowRequired(extra map[string]any) bool {
	status, _ := extra["token_status"].(map[string]any)
	for _, key := range []string{"newContextWindowRequired", "new_context_window_required"} {
		if value, ok := status[key].(bool); ok && value {
			return true
		}
	}
	return false
}

func execIsContextWindowExceeded(err error) bool {
	var apiErr *codexapi.APIError
	return errors.As(err, &apiErr) && apiErr != nil && apiErr.Kind == codexapi.ErrorContextWindowExceeded
}

func (r *Runner) persistExecContextWindowExceeded(record *session.Record) error {
	if r == nil || record == nil {
		return nil
	}
	extra := cloneExecAnyMap(record.Metadata.Extra)
	if extra == nil {
		extra = map[string]any{}
	}
	status, _ := extra["token_status"].(map[string]any)
	status = cloneExecAnyMap(status)
	if status == nil {
		status = map[string]any{}
	}
	status["shouldCompact"] = true
	status["reason"] = string(compact.ReasonContextWindowExceeded)
	status["newContextWindowRequired"] = true
	extra["token_status"] = status
	record.Metadata.Extra = extra
	return r.sessionStore().Save(record)
}

type execAgentCompactRunner struct {
	agent              model.AgentRunner
	model              string
	providerID         string
	cyberAccessProgram string
	remoteProtocol     string
	localModel         bool
	betaFeaturesHeader string
	instructions       string
	featureSettings    map[string]bool
}

func (r *execAgentCompactRunner) Compact(ctx context.Context, request *compact.Request) (*compact.Result, error) {
	if r == nil || r.agent == nil || request == nil {
		return nil, errors.New("compaction runner is unavailable")
	}
	history := execCompactItemsForRequest(request)
	inputItems := session.InputItemsFromItems(execSessionItemsFromCompact(history, time.Now().UTC()), &session.HistoryBuildOptions{IncludeToolOutputs: true})
	v2 := strings.EqualFold(strings.TrimSpace(r.remoteProtocol), "v2")
	prompt := strings.TrimSpace(request.Prompt)
	instructions := strings.TrimSpace(r.instructions)
	instructionsSpecified := true
	if v2 {
		inputItems = filterExecCompactionTriggerItems(inputItems)
		inputItems = append(inputItems, map[string]any{"type": "compaction_trigger"})
		prompt = ""
		if model.WindowHasToolDeclarations(inputItems) {
			instructions = ""
		}
	} else {
		// Rust compact.rs: a history that already records the base-instructions
		// fragment must not receive a second request-level copy, and an
		// incremental window with recorded tool declarations omits it too.
		if _, found := compactBaseInstructionsFromHistory(history); found || model.WindowHasToolDeclarations(inputItems) {
			instructions = ""
		}
	}
	response, err := r.agent.Run(ctx, &model.AgentRequest{
		Prompt:                prompt,
		Instructions:          instructions,
		InstructionsSpecified: instructionsSpecified,
		InputItems:            inputItems,
		Model:                 r.model,
		ProviderID:            r.providerID,
		CyberAccessProgram:    r.cyberAccessProgram,
		BetaFeaturesHeader:    r.betaFeaturesHeader,
		TaskKind:              model.AgentTaskRegular,
		ThreadID:              request.ThreadID,
		TurnID:                request.TurnID,
		Store:                 false,
	})
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, errors.New("compaction agent returned no response")
	}
	usage := &compact.Usage{
		InputTokens: response.Usage.InputTokens, CachedInputTokens: response.Usage.CachedInputTokens,
		CacheWriteInputTokens: response.Usage.CacheWriteInputTokens, OutputTokens: response.Usage.OutputTokens,
		ReasoningOutputTokens: response.Usage.ReasoningOutputTokens,
	}
	if v2 {
		var checkpoint *compact.Item
		count := 0
		for i := range response.Items {
			item := &response.Items[i]
			// Rust collect_compaction_output matches ResponseItem::Compaction only.
			if !strings.EqualFold(strings.TrimSpace(item.Type), "compaction") {
				continue
			}
			count++
			encrypted := firstNonEmpty(execStringFromAny(item.Data["encrypted_content"]), execStringFromAny(item.Data["encryptedContent"]))
			if strings.TrimSpace(encrypted) == "" {
				return nil, errors.New("remote compaction v2 returned a compaction item without encrypted_content")
			}
			if count == 1 {
				built := compact.NewRemoteV2CompactionCheckpoint(item.ID, encrypted)
				checkpoint = &built
			}
		}
		if count != 1 || checkpoint == nil {
			return nil, fmt.Errorf("remote compaction v2 expected exactly one compaction output item, got %d from %d output items", count, len(response.Items))
		}
		if strings.TrimSpace(checkpoint.TurnID) == "" {
			checkpoint.TurnID = strings.TrimSpace(request.TurnID)
		}
		newHistory := compact.BuildRemoteV2CompactedHistoryWithOptions(history, *checkpoint, compact.RemoteV2HistoryOptions{
			FeatureSettings: r.featureSettings,
		})
		if len(newHistory) == 0 {
			return nil, errors.New("remote compaction v2 returned an empty replacement history")
		}
		return &compact.Result{
			Status:      compact.StatusCompleted,
			NewHistory:  newHistory,
			CompletedAt: time.Now().UTC(),
			Source:      compact.SourceRemote,
			ResponseID:  response.ResponseID,
			Model:       response.Model,
			ProviderID:  response.ProviderID,
			Usage:       usage,
		}, nil
	}
	summary := strings.TrimSpace(response.Message)
	if summary == "" {
		for i := len(response.Items) - 1; i >= 0; i-- {
			item := &response.Items[i]
			if item.Type != "" && !strings.EqualFold(item.Type, "message") && !strings.EqualFold(item.Type, "agent_message") {
				continue
			}
			if text := strings.TrimSpace(item.Text); text != "" {
				summary = text
				break
			}
		}
	}
	if summary == "" {
		return nil, errors.New("compaction completed without an assistant summary")
	}
	source := compact.SourceRemote
	if r.localModel {
		source = compact.SourceLocalModel
	}
	newHistory := compact.BuildCompactedHistory(nil, execLastUserCompactItems(history, 1), summary)
	if r.localModel {
		newHistory = compact.BuildLocalCompactedHistoryWithOptions(history, summary, compact.RemoteV2HistoryOptions{
			FeatureSettings: r.featureSettings,
		})
	}
	stampExecCompactSummaryTurnID(newHistory, request.TurnID)
	return &compact.Result{
		Status:      compact.StatusCompleted,
		Summary:     summary,
		NewHistory:  newHistory,
		CompletedAt: time.Now().UTC(),
		Source:      source,
		ResponseID:  response.ResponseID,
		Model:       response.Model,
		ProviderID:  response.ProviderID,
		Usage:       usage,
	}, nil
}

// stampExecCompactSummaryTurnID mirrors Rust compact.rs: only the appended
// summary belongs to the compaction turn; retained items keep their turn IDs.
func stampExecCompactSummaryTurnID(items []compact.Item, turnID string) {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return
	}
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Kind != "compaction_summary" && !strings.HasPrefix(strings.TrimSpace(items[i].Text), compact.SummaryPrefix) {
			continue
		}
		if strings.TrimSpace(items[i].TurnID) == "" {
			items[i].TurnID = turnID
		}
		return
	}
}

func execCompactItemsForRequest(request *compact.Request) []compact.Item {
	if request == nil {
		return nil
	}
	history := append([]compact.Item(nil), request.History...)
	if request.MaxHistoryTokens > 0 {
		history = compact.TrimHistoryToTokenBudget(history, request.MaxHistoryTokens)
	}
	return history
}

// compactBaseInstructionsFromHistory mirrors Rust
// BaseInstructionsFragment::text_from_item. found distinguishes an absent
// fragment from one whose text is explicitly empty.
func compactBaseInstructionsFromHistory(items []compact.Item) (string, bool) {
	for i := range items {
		text, ok := execBaseInstructionsTextFromCompactItem(&items[i])
		if ok {
			return text, true
		}
	}
	return "", false
}

func execBaseInstructionsTextFromCompactItem(item *compact.Item) (string, bool) {
	if item == nil || !strings.EqualFold(strings.TrimSpace(item.Type), "message") ||
		!strings.EqualFold(strings.TrimSpace(item.Role), "developer") {
		return "", false
	}
	parts := execCompactItemContentParts(item)
	if len(parts) != 1 || !strings.EqualFold(strings.TrimSpace(parts[0].Type), "input_text") {
		return "", false
	}
	kinds := execCompactContentItemKinds(item)
	if len(kinds) != 1 || kinds[0] != session.BaseInstructionsContentKind {
		return "", false
	}
	return parts[0].Text, true
}

func execCompactItemContentParts(item *compact.Item) []compact.ContentPart {
	if item == nil {
		return nil
	}
	if len(item.Content) > 0 {
		return append([]compact.ContentPart(nil), item.Content...)
	}
	if len(item.Raw) > 0 {
		var payload struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(item.Raw, &payload) == nil && len(payload.Content) > 0 {
			out := make([]compact.ContentPart, 0, len(payload.Content))
			for _, block := range payload.Content {
				out = append(out, compact.ContentPart{Type: block.Type, Text: block.Text})
			}
			return out
		}
	}
	if strings.TrimSpace(item.Text) == "" {
		return nil
	}
	return []compact.ContentPart{{Type: "input_text", Text: item.Text}}
}

func execCompactContentItemKinds(item *compact.Item) []string {
	if item == nil {
		return nil
	}
	check := func(object map[string]any) []string {
		for _, nested := range []string{"internal_chat_message_metadata_passthrough", "metadata"} {
			if metadata, ok := object[nested].(map[string]any); ok {
				for _, value := range []any{metadata["content_item_kinds"], metadata["contentItemKinds"]} {
					switch typed := value.(type) {
					case []string:
						return typed
					case []any:
						out := make([]string, 0, len(typed))
						for _, entry := range typed {
							if text, ok := entry.(string); ok {
								out = append(out, strings.TrimSpace(text))
							}
						}
						return out
					}
				}
			}
		}
		return nil
	}
	if kinds := check(item.Data); kinds != nil {
		return kinds
	}
	if len(item.Raw) > 0 {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil {
			return check(object)
		}
	}
	return nil
}

func filterExecCompactionTriggerItems(items []any) []any {
	if len(items) == 0 {
		return items
	}
	filtered := make([]any, 0, len(items))
	for _, item := range items {
		isTrigger := false
		switch typed := item.(type) {
		case map[string]any:
			isTrigger = strings.EqualFold(strings.TrimSpace(execStringFromAny(typed["type"])), "compaction_trigger")
		case *model.AgentItem:
			isTrigger = typed != nil && strings.EqualFold(strings.TrimSpace(typed.Type), "compaction_trigger")
		case model.AgentItem:
			isTrigger = strings.EqualFold(strings.TrimSpace(typed.Type), "compaction_trigger")
		case json.RawMessage:
			var object map[string]any
			if json.Unmarshal(typed, &object) == nil {
				isTrigger = strings.EqualFold(strings.TrimSpace(execStringFromAny(object["type"])), "compaction_trigger")
			}
		}
		if isTrigger {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

// execCompactItemsFromSession converts the record into the history the model
// actually sees. Rust keeps TurnItem display projections out of ContextManager;
// Go stores them in Record.Items, so every estimate and compaction request must
// filter them exactly like session.InputItemsFromRecord does.
func execCompactItemsFromSession(items []session.Item) []compact.Item {
	out := make([]compact.Item, 0, len(items))
	for i := range items {
		item := items[i]
		if !session.ModelVisibleHistoryItem(&item) {
			continue
		}
		kind := item.Type
		if item.Metadata != nil {
			if value, ok := item.Metadata["kind"].(string); ok && strings.TrimSpace(value) != "" {
				kind = strings.TrimSpace(value)
			}
		}
		compactItem := compact.Item{ID: item.ID, Type: item.Type, Role: item.Role, Name: item.Name, Namespace: item.Namespace, CallID: item.CallID, Text: item.Text, Kind: kind, Data: cloneExecAnyMap(item.Data), Raw: append(json.RawMessage(nil), item.Raw...), Created: item.CreatedAt, HistorySequence: session.ItemHistorySequence(&item), SampledThroughSequence: session.ItemSampledThroughSequence(&item)}
		for j := range item.Content {
			compactItem.Content = append(compactItem.Content, compact.ContentPart{Type: item.Content[j].Type, Text: item.Content[j].Text, ImageURL: item.Content[j].ImageURL, FileID: item.Content[j].FileID, AudioURL: item.Content[j].AudioURL, Detail: item.Content[j].Detail})
		}
		out = append(out, compactItem)
	}
	return out
}

func execSessionItemsFromCompact(items []compact.Item, now time.Time) []session.Item {
	out := make([]session.Item, 0, len(items))
	for i := range items {
		item := items[i]
		created := item.Created
		if created.IsZero() {
			created = now
		}
		sessionItem := session.Item{ID: firstNonEmpty(item.ID, fmt.Sprintf("compact-%d", i)), Type: item.Type, Role: item.Role, Text: compact.ItemText(&item), CreatedAt: created, Data: cloneExecAnyMap(item.Data), Raw: append(json.RawMessage(nil), item.Raw...), Metadata: map[string]any{"compact": true, "kind": item.Kind}}
		for j := range item.Content {
			sessionItem.Content = append(sessionItem.Content, session.ContentPart{Type: item.Content[j].Type, Text: item.Content[j].Text, ImageURL: item.Content[j].ImageURL, FileID: item.Content[j].FileID, AudioURL: item.Content[j].AudioURL, Detail: item.Content[j].Detail})
		}
		out = append(out, sessionItem)
	}
	return out
}

func execLastUserCompactItems(items []compact.Item, count int) []compact.Item {
	out := make([]compact.Item, 0, count)
	for i := len(items) - 1; i >= 0 && len(out) < count; i-- {
		if items[i].Role == "user" && items[i].Kind != "compaction_summary" {
			out = append(out, items[i])
		}
	}
	for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
		out[left], out[right] = out[right], out[left]
	}
	return out
}

// execThreadResumeMethod and execThreadForkMethod are the app-server methods
// Rust names in its resume/fork error messages.
const (
	execThreadResumeMethod = "thread/resume"
	execThreadForkMethod   = "thread/fork"
	execInvalidRequestCode = -32600
)

// errExecResumeNoTarget marks Rust's resolve_resume_thread_id None result: an
// unknown session name or an empty --last lookup makes exec start a new thread
// instead of failing, while fork turns it into "Session not found".
var errExecResumeNoTarget = errors.New("exec resume target not found")

// execAppServerThreadError mirrors the in-process app-server layering Rust
// prints when exec asks for a thread whose rollout is gone: the typed request
// layer reports "<method> failed: <message> (code -32600)" and exec adds its own
// "<method>: " context.
func execAppServerThreadError(method string, threadID session.ThreadID) error {
	return fmt.Errorf("%s: %s failed: no rollout found for thread id %s (code %d)",
		method, method, threadID, execInvalidRequestCode)
}

// execResumeMethodForRequest names the app-server method whose writer lock an
// exec run takes: resume continues a thread, fork creates its child.
func execResumeMethodForRequest(req *Request) string {
	if req != nil && req.Exec.Subcommand == "fork" {
		return execThreadForkMethod
	}
	return execThreadResumeMethod
}

// execThreadWriterError renders the writer-lock conflict the way Rust's
// in-process app-server reports it: the typed request layer prefixes the method
// and the invalid-request code, and exec adds its own method context.
func execThreadWriterError(method string, err error) error {
	if err == nil || !errors.Is(err, session.ErrConflict) {
		return err
	}
	message := strings.TrimPrefix(err.Error(), session.ErrConflict.Error()+": ")
	return fmt.Errorf("%s: %s failed: %s (code %d)", method, method, message, execInvalidRequestCode)
}

func (r *Runner) resolveExecResumeRecord(req *Request) (*session.Record, error) {
	method := execThreadResumeMethod
	if req != nil && req.Exec.Subcommand == "fork" {
		method = execThreadForkMethod
	}
	return r.resolveExecResumeRecordForMethod(req, method)
}

func (r *Runner) resolveExecResumeRecordForMethod(req *Request, method string) (*session.Record, error) {
	if r == nil {
		return nil, errors.New("exec runner is nil")
	}
	store := r.sessionStore()
	resume := &req.Exec.Resume
	var threadID session.ThreadID
	if resume.Last {
		record, err := latestExecResumeRecord(store, resume, requestCWD(req))
		if err == nil {
			threadID = record.ID
		} else if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		} else {
			imported, importErr := latestExecResumeRolloutRecord(r.CodexHome, resume, requestCWD(req))
			if importErr != nil {
				if errors.Is(importErr, session.ErrThreadNotFound) {
					return nil, errExecResumeNoTarget
				}
				return nil, importErr
			}
			if saveErr := store.Save(imported); saveErr != nil {
				return nil, saveErr
			}
			return imported, nil
		}
	} else {
		target := strings.TrimSpace(resume.SessionID)
		if target == "" {
			return nil, errors.New("exec resume requires SESSION_ID or --last")
		}
		resolved, err := execResumeThreadIDForTarget(store, resume, target, requestCWD(req))
		if err != nil {
			imported, importErr := namedExecResumeRolloutRecord(r.CodexHome, resume, target, requestCWD(req))
			if importErr != nil {
				if errors.Is(importErr, session.ErrThreadNotFound) {
					return nil, errExecResumeNoTarget
				}
				return nil, importErr
			}
			if saveErr := store.Save(imported); saveErr != nil {
				return nil, saveErr
			}
			return imported, nil
		}
		threadID = resolved
	}
	record, err := store.Read(threadID, true, true)
	if err == nil {
		return record, nil
	}
	if !errors.Is(err, session.ErrThreadNotFound) {
		return nil, err
	}
	// Rust persists canonical session metadata in rollout JSONL. Import it
	// when the Go-specific physical session record is absent, then continue
	// through the normal Go resume path.
	path, pathErr := rollout.FindThreadPath(r.CodexHome, string(threadID), false)
	if pathErr != nil {
		path, pathErr = rollout.FindThreadPath(r.CodexHome, string(threadID), true)
	}
	if pathErr != nil {
		return nil, execAppServerThreadError(method, threadID)
	}
	imported, importErr := rollout.RecordFromPathResolved(r.CodexHome, path, strings.Contains(filepath.ToSlash(path), "/archived_sessions/"))
	if importErr != nil {
		return nil, importErr
	}
	if imported == nil {
		return nil, err
	}
	if saveErr := store.Save(imported); saveErr != nil {
		return nil, saveErr
	}
	return imported, nil
}

func latestExecResumeRolloutRecord(codexHome string, resume *cli.ExecResumeOptions, cwd string) (*session.Record, error) {
	page, err := rollout.ListThreads(codexHome, rollout.ListOptions{
		SortKey:        rollout.SortUpdatedAt,
		SortDirection:  rollout.SortDesc,
		Archived:       false,
		RequirePreview: true,
	})
	if err != nil {
		return nil, err
	}
	for i := range page.Items {
		record, recordErr := rollout.RecordFromPathResolved(codexHome, page.Items[i].Path, false)
		if recordErr != nil || record == nil {
			continue
		}
		if (resume != nil && resume.All) || execResumeCWDMatches(cwd, record.Metadata.CWD) {
			return record, nil
		}
	}
	return nil, session.ErrThreadNotFound
}

func namedExecResumeRolloutRecord(codexHome string, resume *cli.ExecResumeOptions, target string, cwd string) (*session.Record, error) {
	page, err := rollout.ListThreads(codexHome, rollout.ListOptions{
		SortKey:        rollout.SortUpdatedAt,
		SortDirection:  rollout.SortDesc,
		Archived:       false,
		RequirePreview: true,
	})
	if err != nil {
		return nil, err
	}
	threadIDs := make(map[string]struct{}, len(page.Items))
	for i := range page.Items {
		threadIDs[page.Items[i].ThreadID] = struct{}{}
	}
	names, err := rollout.FindThreadNamesByIDs(codexHome, threadIDs)
	if err != nil {
		return nil, err
	}
	for i := range page.Items {
		item := &page.Items[i]
		if names[item.ThreadID] != target && item.ThreadID != target {
			continue
		}
		record, recordErr := rollout.RecordFromPathResolved(codexHome, item.Path, false)
		if recordErr != nil || record == nil {
			continue
		}
		if (resume != nil && resume.All) || execResumeCWDMatches(cwd, record.Metadata.CWD) {
			return record, nil
		}
	}
	return nil, session.ErrThreadNotFound
}

func execResumeCWDMatches(expected string, actual string) bool {
	expected = filepath.Clean(strings.TrimSpace(expected))
	actual = filepath.Clean(strings.TrimSpace(actual))
	if expected == "." || actual == "." {
		return expected == actual
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(expected, actual)
	}
	return expected == actual
}

func (r *Runner) createExecRollout(record *session.Record, now time.Time) error {
	if r == nil || record == nil {
		return nil
	}
	recorder, err := r.newExecRolloutRecorder(record, now)
	if err != nil {
		return err
	}
	defer recorder.Close()
	return rollout.AppendSessionItems(recorder, execRolloutItems(record), now)
}

func (r *Runner) newExecRolloutRecorder(record *session.Record, now time.Time) (*rollout.Recorder, error) {
	if r == nil || record == nil {
		return nil, errors.New("exec rollout record is nil")
	}
	return rollout.NewRecorder(&rollout.CreateParams{
		CodexHome:                  r.CodexHome,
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
		MemoryMode:                 record.Metadata.MemoryMode,
		ParentThreadID:             string(record.ParentThreadID),
		BaseInstructions:           record.Metadata.BaseInstructions,
		BaseInstructionsProvenance: cloneExecBaseInstructionsProvenance(record.Metadata.BaseInstructionsProvenance),
		AgentNickname:              record.Metadata.AgentNickname,
		AgentRole:                  record.Metadata.AgentRole,
		AgentPath:                  record.Metadata.AgentPath,
		MultiAgentVersion:          record.Metadata.MultiAgentVersion,
		CLIVersion:                 record.Metadata.CLIVersion,
		Now:                        now,
	})
}

func cloneExecBaseInstructionsProvenance(value *session.BaseInstructionsProvenance) *session.BaseInstructionsProvenance {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func execRolloutItems(record *session.Record) []session.Item {
	if record == nil {
		return nil
	}
	items := append([]session.Item(nil), record.Items...)
	if strings.TrimSpace(record.Metadata.HistoryMode) != "paginated" {
		return items
	}
	fallbackTurnID := "turn-imported-" + safeSessionItemID(string(record.ID))
	for i := range items {
		items[i].Metadata = cloneExecAnyMap(items[i].Metadata)
		if items[i].Metadata == nil {
			items[i].Metadata = map[string]any{}
		}
		if firstNonEmpty(execStringFromAny(items[i].Metadata["turnId"]), execStringFromAny(items[i].Metadata["turn_id"]), execStringFromAny(items[i].Data["turnId"]), execStringFromAny(items[i].Data["turn_id"])) == "" {
			items[i].Metadata["turnId"] = fallbackTurnID
		}
	}
	return items
}

// withExecRolloutRecorder opens the thread rollout for an immediate append.
func (r *Runner) withExecRolloutRecorder(record *session.Record, now time.Time, apply func(*rollout.Recorder) error) error {
	if r == nil || record == nil {
		return nil
	}
	path, err := rollout.FindThreadPath(r.CodexHome, string(record.ID), false)
	if err != nil {
		path, err = rollout.FindThreadPath(r.CodexHome, string(record.ID), true)
	}
	var recorder *rollout.Recorder
	if err == nil {
		recorder, err = rollout.Resume(path)
	} else {
		recorder, err = r.newExecRolloutRecorder(record, now)
	}
	if err != nil {
		return err
	}
	defer recorder.Close()
	return apply(recorder)
}

func execTokenCountInfoForModel(recordModel string, modelID string, reasoningIncluded *bool, lastUsage protocol.Usage, threadAtResponse protocol.Usage, window *int64) map[string]any {
	effectiveModel := firstNonEmpty(modelID, recordModel)
	return map[string]any{
		"total_token_usage":             execProtocolUsageMetadata(threadAtResponse),
		"last_token_usage":              execProtocolUsageMetadata(lastUsage),
		"last_usage_includes_reasoning": execServerReasoningIncluded(effectiveModel, reasoningIncluded),
		"model_context_window":          execContextWindowMetadataValue(window),
	}
}

func (r *Runner) appendExecRollout(threadID session.ThreadID, items []session.Item, record *session.Record, now time.Time) error {
	if r == nil {
		return nil
	}
	path, err := rollout.FindThreadPath(r.CodexHome, string(threadID), false)
	if err != nil {
		path, err = rollout.FindThreadPath(r.CodexHome, string(threadID), true)
	}
	if err != nil {
		return r.createExecRollout(record, now)
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	defer recorder.Close()
	return rollout.AppendSessionItems(recorder, items, now)
}

// appendExecRolloutWithTokenUsage records each response at the same boundary as
// Rust: sampled response items, the durable usage observation, tool results,
// then the client-facing token count. This matters when a turn samples again
// after a tool call; writing all usage at turn end moves the first observation
// past the final assistant message.
func (r *Runner) appendExecRolloutWithTokenUsage(record *session.Record, turnID string, items []session.Item, result *turn.AgentLoopResult, threadUsage *protocol.ThreadTokenUsage, now time.Time) error {
	if r == nil || record == nil {
		return nil
	}
	// A live turn recorder writes each response's usage record and token_count
	// at the Rust boundary. The final/delta rollout append must not duplicate
	// them; the compatibility fan-out remains for callers without a recorder.
	if result != nil && threadUsage != nil && len(items) == 0 {
		return nil
	}
	path, err := rollout.FindThreadPath(r.CodexHome, string(record.ID), false)
	if err != nil {
		path, err = rollout.FindThreadPath(r.CodexHome, string(record.ID), true)
	}
	var recorder *rollout.Recorder
	if err == nil {
		recorder, err = rollout.Resume(path)
	} else {
		recorder, err = r.newExecRolloutRecorder(record, now)
	}
	if err != nil {
		return err
	}
	defer recorder.Close()

	if result == nil || threadUsage == nil {
		return rollout.AppendSessionItems(recorder, items, now)
	}
	responses := result.ModelResponses()
	if len(responses) == 0 {
		return rollout.AppendSessionItems(recorder, items, now)
	}
	responseByCallID := map[string]string{}
	for i := range items {
		if callID := strings.TrimSpace(items[i].CallID); callID != "" {
			if responseID := execSessionItemResponseID(&items[i]); responseID != "" {
				responseByCallID[callID] = responseID
			}
		}
	}
	groups := make(map[string][]session.Item, len(responses))
	prefix := []session.Item{}
	for i := range items {
		responseID := execSessionItemResponseID(&items[i])
		if responseID == "" {
			responseID = responseByCallID[strings.TrimSpace(execStringFromAny(items[i].Metadata["outerCallId"]))]
		}
		if responseID == "" {
			prefix = append(prefix, items[i])
			continue
		}
		groups[responseID] = append(groups[responseID], items[i])
	}

	baseline := threadUsage.Total
	turnTotal := protocol.Usage{}
	for _, response := range responses {
		if response != nil {
			addProtocolUsage(&turnTotal, protocolUsageFromAgentUsage(response.Usage))
		}
	}
	subtractProtocolUsage(&baseline, turnTotal)
	turnUsage := protocol.Usage{}
	for _, response := range responses {
		if response == nil {
			continue
		}
		responseID := strings.TrimSpace(response.ResponseID)
		responseItems := groups[responseID]
		var sampled, results []session.Item
		for i := range responseItems {
			if sessionItemIsToolOutput(&responseItems[i]) || strings.EqualFold(strings.TrimSpace(responseItems[i].Type), "commandExecution") {
				results = append(results, responseItems[i])
			} else {
				sampled = append(sampled, responseItems[i])
			}
		}
		if len(prefix) > 0 {
			sampled = append(prefix, sampled...)
			prefix = nil
		}
		if err := rollout.AppendSessionItems(recorder, sampled, now); err != nil {
			return err
		}
		usage := protocolUsageFromAgentUsage(response.Usage)
		addProtocolUsage(&turnUsage, usage)
		threadAtResponse := baseline
		addProtocolUsage(&threadAtResponse, turnUsage)
		if err := recorder.AppendTokenUsageRecord(execTokenUsageRecord(record, turnID, responseID, response.Model, usage, turnUsage, threadAtResponse), now); err != nil {
			return err
		}
		if err := rollout.AppendSessionItems(recorder, results, now); err != nil {
			return err
		}
		if err := recorder.AppendTokenCount(execTokenCountInfo(record, response, usage, threadAtResponse, threadUsage), execResponseRateLimitSnapshot(response), now); err != nil {
			return err
		}
	}
	return rollout.AppendSessionItems(recorder, prefix, now)
}

func execSessionItemResponseID(item *session.Item) string {
	if item == nil {
		return ""
	}
	return firstNonEmpty(strings.TrimSpace(item.ResponseID), strings.TrimSpace(execStringFromAny(item.Metadata["responseId"])), strings.TrimSpace(execStringFromAny(item.Metadata["response_id"])))
}

func execTokenUsageRecord(record *session.Record, turnID string, responseID string, responseModel string, usage protocol.Usage, turnUsage protocol.Usage, threadUsage protocol.Usage) rollout.TokenUsageRecord {
	return rollout.TokenUsageRecord{ThreadID: string(record.ID), TurnID: turnID, SessionID: firstNonEmpty(record.SessionID, string(record.ID)), RootTurnID: turnID, ResponseID: responseID, Model: rollout.TokenUsageModel(responseModel, record.Metadata.Model), Usage: execProtocolUsageMetadata(usage), TurnTokenUsage: execProtocolUsageMetadata(turnUsage), ThreadTokenUsage: execProtocolUsageMetadata(threadUsage)}
}

func execTokenCountInfo(record *session.Record, response *model.AgentResponse, usage protocol.Usage, threadAtResponse protocol.Usage, threadUsage *protocol.ThreadTokenUsage) map[string]any {
	return map[string]any{"total_token_usage": execProtocolUsageMetadata(threadAtResponse), "last_token_usage": execProtocolUsageMetadata(usage), "last_usage_includes_reasoning": execServerReasoningIncluded(record.Metadata.Model, response.ReasoningIncluded), "model_context_window": execContextWindowMetadataValue(threadUsage.ModelContextWindow)}
}

func (r *Runner) appendExecTurnComplete(record *session.Record, turnID string, lastMessage string, hasLastMessage bool, now time.Time) error {
	if r == nil || record == nil || strings.TrimSpace(turnID) == "" {
		return nil
	}
	path, err := rollout.FindThreadPath(r.CodexHome, string(record.ID), false)
	if err != nil {
		return err
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	defer recorder.Close()
	if hasLastMessage {
		return recorder.AppendTurnCompleteWithRootAndLastMessage(turnID, turnID, lastMessage, now, execTurnDurationMS(record, turnID, now))
	}
	return recorder.AppendTurnCompleteWithRoot(turnID, turnID, now, execTurnDurationMS(record, turnID, now))
}

// appendExecTokenUsageRecords persists Rust-shaped per-response usage after
// the response items and before the turn-complete marker. Turn usage grows
// across responses, while thread usage starts at the pre-turn total.
func (r *Runner) appendExecTokenUsageRecords(record *session.Record, turnID string, result *turn.AgentLoopResult, threadUsage *protocol.ThreadTokenUsage, now time.Time) error {
	if r == nil || record == nil || result == nil || threadUsage == nil || strings.TrimSpace(turnID) == "" {
		return nil
	}
	responses := result.ModelResponses()
	if len(responses) == 0 {
		return nil
	}
	path, err := rollout.FindThreadPath(r.CodexHome, string(record.ID), false)
	if err != nil {
		return err
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	defer recorder.Close()

	baseline := threadUsage.Total
	turnUsage := protocol.Usage{}
	turnTotal := protocol.Usage{}
	for _, response := range responses {
		if response != nil {
			addProtocolUsage(&turnTotal, protocolUsageFromAgentUsage(response.Usage))
		}
	}
	subtractProtocolUsage(&baseline, turnTotal)
	for _, response := range responses {
		if response == nil {
			continue
		}
		usage := protocolUsageFromAgentUsage(response.Usage)
		addProtocolUsage(&turnUsage, usage)
		threadAtResponse := baseline
		addProtocolUsage(&threadAtResponse, turnUsage)
		usageRecord := rollout.TokenUsageRecord{
			ThreadID:         string(record.ID),
			TurnID:           turnID,
			SessionID:        firstNonEmpty(record.SessionID, string(record.ID)),
			RootTurnID:       turnID,
			ResponseID:       strings.TrimSpace(response.ResponseID),
			Model:            rollout.TokenUsageModel(response.Model, record.Metadata.Model),
			Usage:            execProtocolUsageMetadata(usage),
			TurnTokenUsage:   execProtocolUsageMetadata(turnUsage),
			ThreadTokenUsage: execProtocolUsageMetadata(threadAtResponse),
		}
		if err := recorder.AppendTokenUsageRecord(usageRecord, now); err != nil {
			return err
		}
		info := map[string]any{
			"total_token_usage":             execProtocolUsageMetadata(threadAtResponse),
			"last_token_usage":              execProtocolUsageMetadata(usage),
			"last_usage_includes_reasoning": execServerReasoningIncluded(record.Metadata.Model, response.ReasoningIncluded),
			"model_context_window":          execContextWindowMetadataValue(threadUsage.ModelContextWindow),
		}
		if err := recorder.AppendTokenCount(info, execResponseRateLimitSnapshot(response), now); err != nil {
			return err
		}
	}
	return nil
}

func execResponseRateLimitSnapshot(response *model.AgentResponse) map[string]any {
	if response == nil || len(response.RateLimits) == 0 {
		return nil
	}
	snapshot := response.RateLimits[0]
	for i := range response.RateLimits {
		if response.RateLimits[i].LimitID == "codex" {
			snapshot = response.RateLimits[i]
			break
		}
	}
	return map[string]any{
		"limit_id":                execNilIfEmpty(snapshot.LimitID),
		"limit_name":              execNilIfEmpty(snapshot.LimitName),
		"normal_model_slug":       nil,
		"primary":                 execResponseRateLimitWindow(snapshot.Primary),
		"secondary":               execResponseRateLimitWindow(snapshot.Secondary),
		"credits":                 execResponseCreditsSnapshot(snapshot.Credits),
		"individual_limit":        nil,
		"spend_control_reached":   nil,
		"plan_type":               execNilIfEmpty(snapshot.PlanType),
		"rate_limit_reached_type": execNilIfEmpty(snapshot.RateLimitReachedType),
	}
}

func execResponseRateLimitWindow(window *model.ResponsesRateLimitWindow) any {
	if window == nil {
		return nil
	}
	return map[string]any{
		"used_percent":   window.UsedPercent,
		"window_minutes": window.WindowDurationMins,
		"resets_at":      window.ResetsAt,
	}
}

func execResponseCreditsSnapshot(credits *model.ResponsesCreditsSnapshot) any {
	if credits == nil {
		return nil
	}
	return map[string]any{
		"has_credits": credits.HasCredits,
		"unlimited":   credits.Unlimited,
		"balance":     credits.Balance,
	}
}

func execNilIfEmpty(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func subtractProtocolUsage(total *protocol.Usage, usage protocol.Usage) {
	if total == nil {
		return
	}
	total.InputTokens -= usage.InputTokens
	total.CachedInputTokens -= usage.CachedInputTokens
	total.CacheWriteInputTokens -= usage.CacheWriteInputTokens
	total.OutputTokens -= usage.OutputTokens
	total.ReasoningOutputTokens -= usage.ReasoningOutputTokens
	total.TotalTokens -= usage.TotalTokens
}

func execTurnDurationMS(record *session.Record, turnID string, completedAt time.Time) int64 {
	if record == nil || strings.TrimSpace(turnID) == "" {
		return 0
	}
	for i := range record.Metadata.RolloutTurns {
		turn := &record.Metadata.RolloutTurns[i]
		if turn.ID != turnID || turn.StartedAt == nil {
			continue
		}
		duration := completedAt.UTC().Sub(time.Unix(*turn.StartedAt, 0).UTC()).Milliseconds()
		if duration > 0 {
			return duration
		}
		return 0
	}
	return 0
}

// appendExecCompacted persists the compacted rollout marker with the same shape
// as Rust's RolloutItem::Compacted so resume and cross-implementation replay
// see the compaction boundary. The replacement history is the post-compaction
// session items, and the message mirrors Rust's compaction summary message.
func (r *Runner) appendExecCompacted(threadID string, record *session.Record, summary string, now time.Time) error {
	if r == nil || record == nil {
		return nil
	}
	path, err := rollout.FindThreadPath(r.CodexHome, threadID, false)
	if err != nil {
		path, err = rollout.FindThreadPath(r.CodexHome, threadID, true)
	}
	if err != nil {
		return err
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	defer recorder.Close()
	message := strings.TrimSpace(compact.SummaryPrefix + "\n" + summary)
	replacement := make([]rollout.Item, 0, len(record.Items))
	for i := range record.Items {
		if item := rollout.ItemFromSessionItem(&record.Items[i]); item != nil {
			replacement = append(replacement, *item)
		}
	}
	return recorder.AppendCompacted(message, replacement, now)
}

func latestExecResumeRecord(store *session.Store, resume *cli.ExecResumeOptions, cwd string) (*session.Record, error) {
	if store == nil {
		return nil, errors.New("session store is nil")
	}
	options := session.ListOptions{
		SortKey:        session.SortUpdatedAt,
		SortDirection:  session.SortDesc,
		Archived:       false,
		IncludeHistory: false,
	}
	if resume == nil || !resume.All {
		if strings.TrimSpace(cwd) != "" {
			options.CWDs = []string{cwd}
		}
	}
	activePage, err := store.List(options)
	if err != nil {
		return nil, err
	}
	if len(activePage.Records) == 0 {
		return nil, session.ErrThreadNotFound
	}
	return &activePage.Records[0], nil
}

func execResumeThreadIDForTarget(store *session.Store, resume *cli.ExecResumeOptions, target string, cwd string) (session.ThreadID, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", errors.New("exec resume requires SESSION_ID or --last")
	}
	if execResumeTargetIsUUID(target) {
		return session.ThreadID(target), nil
	}
	if record, err := execResumeRecordByExactName(store, resume, target, cwd); err == nil {
		return record.ID, nil
	} else if !errors.Is(err, session.ErrThreadNotFound) {
		return "", err
	}
	if record, err := store.Read(session.ThreadID(target), true, false); err == nil {
		return record.ID, nil
	} else if !errors.Is(err, session.ErrThreadNotFound) && !errors.Is(err, session.ErrInvalidThreadID) {
		return "", err
	}
	return "", fmt.Errorf("Session not found: %s", target)
}

func execResumeRecordByExactName(store *session.Store, resume *cli.ExecResumeOptions, name string, cwd string) (*session.Record, error) {
	if store == nil {
		return nil, errors.New("session store is nil")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, session.ErrThreadNotFound
	}
	options := session.ListOptions{
		SortKey:        session.SortUpdatedAt,
		SortDirection:  session.SortDesc,
		Archived:       false,
		Search:         name,
		IncludeHistory: false,
	}
	if resume == nil || !resume.All {
		if strings.TrimSpace(cwd) != "" {
			options.CWDs = []string{cwd}
		}
	}
	page, err := store.List(options)
	if err != nil {
		return nil, err
	}
	for i := range page.Records {
		if strings.TrimSpace(page.Records[i].Title) == name {
			return &page.Records[i], nil
		}
	}
	return nil, session.ErrThreadNotFound
}

func execResumeTargetIsUUID(value string) bool {
	_, err := uuid.Parse(strings.TrimSpace(value))
	return err == nil
}

const execSkillInstructionsKind = "skill_instructions"

func execAdditionalInputSessionItems(turnID string, inputItems []any, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	if len(inputItems) == 0 {
		return nil
	}
	items := make([]session.Item, 0, len(inputItems))
	for i, item := range inputItems {
		if update, ok := execConfigurationUpdateSessionItem(turnID, i, item, createdAt, extraMetadata); ok {
			items = append(items, update)
			continue
		}
		if communication, ok := execAgentCommunicationSessionItem(turnID, i, item, createdAt, extraMetadata); ok {
			items = append(items, communication)
			continue
		}
		role, text, ok := execSkillInstructionInputItemText(item)
		if !ok {
			continue
		}
		metadata := sessionMetadata(turnID, extraMetadata)
		metadata["kind"] = execSkillInstructionsKind
		items = append(items, session.Item{
			ID:        fmt.Sprintf("skill-instructions-%s-%d", safeSessionItemID(turnID), i+1),
			Type:      "message",
			Role:      role,
			Text:      text,
			Content:   []session.ContentPart{{Type: "input_text", Text: text}},
			CreatedAt: createdAt,
			Data:      map[string]any{"kind": execSkillInstructionsKind},
			Metadata:  metadata,
		})
	}
	return items
}

// execLiveTurnPrefixSessionItems builds the model-visible turn prefix that must
// be durable before inference starts: startup context on a fresh thread, the
// accepted prompt/additional input, and any trusted configuration_update items.
// Its ordering matches persistSessionTurnInput and Rust's record order.
func execLiveTurnPrefixSessionItems(turnID string, prompt string, userInputs []turn.TurnUserInput, resumeContext *execResumeContext, req *Request, preparedInput []any, now time.Time, itemMetadata map[string]any) []session.Item {
	items := []session.Item{}
	if !execResumeHasDurableHistory(resumeContext) {
		items = append(items, execPreparedStartupSessionItems(turnID, preparedInput, now, itemMetadata)...)
	}
	admittedUUID := ""
	clientID := ""
	if req != nil {
		admittedUUID = req.AdmittedUserItemUUID
		clientID = req.ClientUserMessageID
	}
	items = append(items, sessionItemsForTurnAdmitted(turnID, prompt, userInputs, nil, now, itemMetadata, nil, false, admittedUUID, clientID)...)
	items = append(items, execTurnInputConfigurationSessionItems(turnID, preparedInput, now, itemMetadata)...)
	if req != nil && len(req.AdditionalInputItems) > 0 {
		items = append(items, execAdditionalInputSessionItems(turnID, req.AdditionalInputItems, now, itemMetadata)...)
	}
	return items
}

func execTurnInputConfigurationSessionItems(turnID string, preparedInput []any, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	if len(preparedInput) == 0 {
		return nil
	}
	out := make([]session.Item, 0, 1)
	for index, raw := range preparedInput {
		if item, ok := execConfigurationUpdateSessionItem(turnID, index, raw, createdAt, extraMetadata); ok {
			out = append(out, item)
		}
	}
	return out
}

func execPreparedStartupSessionItems(turnID string, inputItems []any, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	items := make([]session.Item, 0, len(inputItems))
	for index, input := range inputItems {
		raw, ok := input.(map[string]any)
		if !ok {
			encoded, err := json.Marshal(input)
			if err != nil || json.Unmarshal(encoded, &raw) != nil {
				continue
			}
		}
		itemType := strings.TrimSpace(execStringFromAny(raw["type"]))
		role := strings.TrimSpace(execStringFromAny(raw["role"]))
		isDeveloperContext := itemType == "message" && role == "developer"
		isEnvironmentContext := itemType == "message" && role == "user" && strings.HasPrefix(strings.TrimSpace(execTextFromInputItemContent(raw["content"])), "<environment_context>")
		if itemType != "additional_tools" && !isDeveloperContext && !isEnvironmentContext {
			continue
		}
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		metadata := sessionMetadata(turnID, extraMetadata)
		metadata["rawResponseItem"] = raw
		if isEnvironmentContext {
			metadata["responseOnly"] = true
		}
		item := session.Item{
			ID:        firstNonEmpty(execStringFromAny(raw["id"]), fmt.Sprintf("startup-%s-%d", safeSessionItemID(turnID), index+1)),
			Type:      itemType,
			Role:      role,
			Raw:       encoded,
			CreatedAt: createdAt,
			Metadata:  metadata,
		}
		if itemType == "additional_tools" {
			item.Data = map[string]any{"tools": raw["tools"]}
		} else {
			item.Text = execTextFromInputItemContent(raw["content"])
			item.Content = []session.ContentPart{{Type: "input_text", Text: item.Text}}
		}
		items = append(items, item)
	}
	return items
}

// execConfigurationUpdateSessionItem persists a trusted reasoning-effort
// configuration_update (Rust #43110) so it replays as harness-authored history.
func execConfigurationUpdateSessionItem(turnID string, index int, item any, createdAt time.Time, extraMetadata map[string]any) (session.Item, bool) {
	raw, ok := item.(map[string]any)
	if !ok || strings.TrimSpace(execStringFromAny(raw["type"])) != "configuration_update" {
		return session.Item{}, false
	}
	reasoning, _ := raw["reasoning"].(map[string]any)
	effort := strings.TrimSpace(execStringFromAny(reasoning["effort"]))
	if effort == "" {
		return session.Item{}, false
	}
	metadata := sessionMetadata(turnID, extraMetadata)
	metadata["kind"] = "configuration_update"
	return session.Item{
		ID:        fmt.Sprintf("configuration-update-%s-%d", safeSessionItemID(turnID), index+1),
		Type:      "configuration_update",
		CreatedAt: createdAt,
		Data: map[string]any{
			"reasoning":        map[string]any{"effort": effort},
			"harness_metadata": json.RawMessage(`{"harness_authored_configuration":true}`),
		},
		Metadata: metadata,
	}, true
}

func execAgentCommunicationSessionItem(turnID string, index int, item any, createdAt time.Time, extraMetadata map[string]any) (session.Item, bool) {
	raw, ok := item.(map[string]any)
	if !ok || strings.TrimSpace(execStringFromAny(raw["type"])) != "agent_message" {
		return session.Item{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return session.Item{}, false
	}
	metadata := sessionMetadata(turnID, extraMetadata)
	metadata["author"] = strings.TrimSpace(execStringFromAny(raw["author"]))
	metadata["recipient"] = strings.TrimSpace(execStringFromAny(raw["recipient"]))
	return session.Item{
		ID:        fmt.Sprintf("agent-message-%s-%d", safeSessionItemID(turnID), index+1),
		Type:      "agent_message",
		Raw:       encoded,
		CreatedAt: createdAt,
		Metadata:  metadata,
	}, true
}

func execSkillInstructionInputItemText(item any) (string, string, bool) {
	raw, ok := item.(map[string]any)
	if !ok {
		return "", "", false
	}
	if strings.TrimSpace(execStringFromAny(raw["type"])) != "message" {
		return "", "", false
	}
	role := strings.TrimSpace(execStringFromAny(raw["role"]))
	if role == "" {
		role = "user"
	}
	text := strings.TrimSpace(execTextFromInputItemContent(raw["content"]))
	if text == "" || !strings.Contains(text, "<skill>") || !strings.Contains(text, "</skill>") {
		return "", "", false
	}
	return role, text, true
}

func execTextFromInputItemContent(content any) string {
	switch typed := content.(type) {
	case []map[string]any:
		parts := make([]string, 0, len(typed))
		for _, block := range typed {
			if text := strings.TrimSpace(execStringFromAny(block["text"])); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case []any:
		parts := make([]string, 0, len(typed))
		for _, raw := range typed {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if text := strings.TrimSpace(execStringFromAny(block["text"])); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func execStringFromAny(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case fmt.Stringer:
		return typed.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(typed)
	}
}

func execStringPtrFromAny(value any) *string {
	if value == nil {
		return nil
	}
	text, ok := value.(string)
	if !ok {
		if stringer, isStringer := value.(fmt.Stringer); isStringer {
			text = stringer.String()
		} else {
			return nil
		}
	}
	if text == "" {
		return nil
	}
	return &text
}

func execBoolPtrFromAny(value any) *bool {
	switch typed := value.(type) {
	case bool:
		return &typed
	case *bool:
		return typed
	default:
		return nil
	}
}

type execImageGenerationContext struct {
	CodexHome string
	ThreadID  string
}

func sessionItemsForTurn(turnID string, userPrompt string, userInputs []turn.TurnUserInput, result *turn.AgentLoopResult, createdAt time.Time, extraMetadata map[string]any, imageContext *execImageGenerationContext) []session.Item {
	return sessionItemsForTurnWithMode(turnID, userPrompt, userInputs, result, createdAt, extraMetadata, imageContext, false)
}

func sessionItemsForTurnWithMode(turnID string, userPrompt string, userInputs []turn.TurnUserInput, result *turn.AgentLoopResult, createdAt time.Time, extraMetadata map[string]any, imageContext *execImageGenerationContext, planMode bool) []session.Item {
	return sessionItemsForTurnAdmitted(turnID, userPrompt, userInputs, result, createdAt, extraMetadata, imageContext, planMode, "", "")
}

func sessionItemsForTurnAdmitted(turnID string, userPrompt string, userInputs []turn.TurnUserInput, result *turn.AgentLoopResult, createdAt time.Time, extraMetadata map[string]any, imageContext *execImageGenerationContext, planMode bool, admittedUUID string, clientID string) []session.Item {
	suffix := strings.TrimPrefix(turnID, "turn-")
	items := []session.Item{}
	if content := sessionContentForTurnInputs(userPrompt, userInputs); len(content) > 0 {
		itemID := strings.TrimSpace(admittedUUID)
		if itemID == "" {
			itemID = "user-" + suffix
		}
		responseItemID := ""
		if strings.TrimSpace(admittedUUID) != "" {
			responseItemID = protocol.AdmittedUserInputItemID(admittedUUID)
		}
		metadata := sessionMetadata(turnID, extraMetadata)
		if strings.TrimSpace(clientID) != "" {
			metadata["clientId"] = strings.TrimSpace(clientID)
			metadata["client_user_message"] = strings.TrimSpace(clientID)
		}
		items = append(items, session.Item{
			ID:             itemID,
			ResponseItemID: responseItemID,
			Type:           "message",
			Role:           "user",
			Text:           userPrompt,
			Content:        content,
			CreatedAt:      createdAt,
			Metadata:       metadata,
		})
	}
	if result == nil {
		return items
	}
	executionIndex := 0
	for responseIndex, response := range result.ModelResponses() {
		if response == nil {
			continue
		}
		responseExtraMetadata := mergeSessionMetadata(extraMetadata, model.AgentResponseMetadata(response))
		fallbackAssistantID := fallbackExecAssistantSessionItemID(suffix, responseIndex)
		toolItemCount := 0
		if len(response.Items) > 0 {
			for i := range response.Items {
				if isToolAgentItemForSession(&response.Items[i]) {
					toolItemCount++
				}
				item := sessionItemFromAgentItem(turnID, fallbackAssistantID, response.ResponseID, &response.Items[i], result.TimingProfile, createdAt, responseExtraMetadata, imageContext)
				if item.ID != "" {
					items = append(items, execSessionItemsForCollaborationMode(turnID, item, planMode)...)
					if instructions, ok := execImageGenerationInstructionsSessionItem(turnID, &item, createdAt, responseExtraMetadata); ok {
						items = append(items, instructions)
					}
				}
			}
		}
		if len(response.Items) == 0 && strings.TrimSpace(response.Message) != "" {
			item := session.Item{
				ID:         fallbackAssistantID,
				Type:       "agent_message",
				Role:       "assistant",
				Text:       response.Message,
				Content:    []session.ContentPart{{Type: "output_text", Text: response.Message}},
				CreatedAt:  createdAt,
				ResponseID: response.ResponseID,
				Metadata:   addTimingProfileMetadata(sessionMetadata(turnID, responseExtraMetadata), result.TimingProfile),
			}
			items = append(items, execSessionItemsForCollaborationMode(turnID, item, planMode)...)
		}
		toolExecutions := execToolExecutionsForResponse(result.ToolExecutions, executionIndex, toolItemCount)
		for i := range toolExecutions {
			if item, ok := sessionItemForToolOutput(turnID, suffix, &toolExecutions[i], createdAt, responseExtraMetadata); ok {
				items = append(items, item)
			}
		}
		executionIndex += len(toolExecutions)
	}
	for executionIndex < len(result.ToolExecutions) {
		items = append(items, sessionItemsForToolExecution(turnID, suffix, &result.ToolExecutions[executionIndex], createdAt, extraMetadata)...)
		executionIndex++
	}
	items = insertExecSteerSessionItems(items, execSteerSessionItemsAligned(turnID, result.SteerInputItems, result.SteerClientUserMessageIDs, createdAt, extraMetadata))
	items = insertExecContentFilterGuidanceSessionItems(items, execContentFilterGuidanceSessionItems(turnID, currentTurnInputItems(result), createdAt, extraMetadata))
	return insertExecInterAgentCompletionItems(items, execInterAgentCompletionSessionItems(turnID, currentTurnInputItems(result), createdAt, extraMetadata))
}

func execSteerSessionItems(turnID string, inputItems []any, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	return execSteerSessionItemsAligned(turnID, inputItems, nil, createdAt, extraMetadata)
}

func execSteerSessionItemsAligned(turnID string, inputItems []any, clientIDs []string, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	out := make([]session.Item, 0)
	for index, inputItem := range inputItems {
		raw, ok := inputItem.(map[string]any)
		if !ok || !strings.EqualFold(strings.TrimSpace(execStringFromAny(raw["type"])), "message") || !strings.EqualFold(strings.TrimSpace(execStringFromAny(raw["role"])), "user") {
			continue
		}
		text := strings.TrimSpace(execTextFromInputItemContent(raw["content"]))
		content := execSessionContentFromInputItem(raw["content"])
		if text == "" && len(content) == 0 {
			continue
		}
		metadata := sessionMetadata(turnID, extraMetadata)
		metadata["steered"] = true
		if index < len(clientIDs) && strings.TrimSpace(clientIDs[index]) != "" {
			metadata["clientId"] = strings.TrimSpace(clientIDs[index])
			metadata["client_user_message"] = strings.TrimSpace(clientIDs[index])
		}
		rawID := strings.TrimSpace(execStringFromAny(raw["id"]))
		itemID := protocol.UserMessageItemID(rawID)
		if itemID == "" {
			itemID = fmt.Sprintf("steer-%s-%d", safeSessionItemID(turnID), index+1)
		}
		out = append(out, session.Item{
			ID:             itemID,
			ResponseItemID: rawID,
			Type:           "message",
			Role:           "user",
			Text:           text,
			Content:        content,
			CreatedAt:      createdAt,
			Metadata:       metadata,
		})
	}
	return out
}

func execSessionContentFromInputItem(value any) []session.ContentPart {
	blocks := make([]map[string]any, 0)
	switch typed := value.(type) {
	case []map[string]any:
		blocks = append(blocks, typed...)
	case []any:
		for _, value := range typed {
			if block, ok := value.(map[string]any); ok {
				blocks = append(blocks, block)
			}
		}
	}
	content := make([]session.ContentPart, 0, len(blocks))
	for _, block := range blocks {
		switch strings.TrimSpace(execStringFromAny(block["type"])) {
		case "input_text", "text":
			if text := strings.TrimSpace(execStringFromAny(block["text"])); text != "" {
				content = append(content, session.ContentPart{Type: "input_text", Text: text})
			}
		case "input_image", "image":
			if imageURL := strings.TrimSpace(execStringFromAny(block["image_url"])); imageURL != "" {
				content = append(content, session.ContentPart{Type: "image", ImageURL: imageURL})
			}
		case "input_audio", "audio":
			if audioURL := strings.TrimSpace(execStringFromAny(block["audio_url"])); audioURL != "" {
				content = append(content, session.ContentPart{Type: "audio", AudioURL: audioURL})
			}
		}
	}
	return content
}

func insertExecSteerSessionItems(items []session.Item, steers []session.Item) []session.Item {
	if len(steers) == 0 {
		return items
	}
	insertAt := len(items)
	for index := len(items) - 1; index >= 0; index-- {
		if items[index].Type == "agent_message" && items[index].Role == "assistant" {
			insertAt = index
			break
		}
	}
	out := make([]session.Item, 0, len(items)+len(steers))
	out = append(out, items[:insertAt]...)
	out = append(out, steers...)
	out = append(out, items[insertAt:]...)
	return out
}

// execContentFilterGuidanceSessionItems persists the content-filter recovery
// guidance that the sampling retry loop appended to the turn input through
// AgentRequest.OnConversationItem (Rust #49119, upstream 8bd5a136ff,
// core/src/session/turn.rs `sess.record_conversation_items(..)` appended the
// resolved ContentFilterGuidance after every block). The guidance is a
// developer message; recording it keeps the persisted rollout, and therefore
// resume and compaction history, in step with the request that carried it.
// The item is stored Raw so its
// internal_chat_message_metadata_passthrough.content_item_kinds classification
// replays through the history rebuild.
func execContentFilterGuidanceSessionItems(turnID string, inputItems []any, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	out := make([]session.Item, 0)
	for index, inputItem := range inputItems {
		raw, ok := inputItem.(map[string]any)
		if !ok || !execIsContentFilterGuidanceInputItem(raw) {
			continue
		}
		text := strings.TrimSpace(execTextFromInputItemContent(raw["content"]))
		content := execSessionContentFromInputItem(raw["content"])
		if text == "" && len(content) == 0 {
			continue
		}
		metadata := sessionMetadata(turnID, extraMetadata)
		metadata["contentFilterGuidance"] = true
		item := session.Item{
			ID:        fmt.Sprintf("content-filter-guidance-%s-%d", safeSessionItemID(turnID), index+1),
			Type:      "message",
			Role:      strings.TrimSpace(execStringFromAny(raw["role"])),
			Text:      text,
			Content:   content,
			CreatedAt: createdAt,
			Metadata:  metadata,
		}
		if encoded, err := json.Marshal(raw); err == nil {
			item.Raw = encoded
		}
		out = append(out, item)
	}
	return out
}

// execIsContentFilterGuidanceInputItem reports whether an input item is the
// developer guidance recorded after a content-filter block. The
// content_item_kinds annotation identifies it; the rendered marker is the
// fallback for a request whose annotation the content_item_kinds feature gate
// stripped.
func execIsContentFilterGuidanceInputItem(raw map[string]any) bool {
	if raw == nil || !strings.EqualFold(strings.TrimSpace(execStringFromAny(raw["type"])), "message") {
		return false
	}
	if metadata, ok := raw["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
		switch kinds := metadata["content_item_kinds"].(type) {
		case []string:
			for _, kind := range kinds {
				if strings.TrimSpace(kind) == contextfrag.ContentFilterGuidanceKind {
					return true
				}
			}
		case []any:
			for _, kind := range kinds {
				if strings.TrimSpace(execStringFromAny(kind)) == contextfrag.ContentFilterGuidanceKind {
					return true
				}
			}
		}
	}
	return strings.Contains(execTextFromInputItemContent(raw["content"]), contextfrag.ContentFilterGuidanceOpenTag)
}

// insertExecContentFilterGuidanceSessionItems places the recorded guidance
// before the turn's final assistant message, mirroring the steer insertion: the
// guidance was appended ahead of the retried response, so the replayed history
// keeps it before the answer it informed.
func insertExecContentFilterGuidanceSessionItems(items []session.Item, guidance []session.Item) []session.Item {
	if len(guidance) == 0 {
		return items
	}
	insertAt := len(items)
	for index := len(items) - 1; index >= 0; index-- {
		if items[index].Type == "agent_message" && items[index].Role == "assistant" {
			insertAt = index
			break
		}
	}
	out := make([]session.Item, 0, len(items)+len(guidance))
	out = append(out, items[:insertAt]...)
	out = append(out, guidance...)
	out = append(out, items[insertAt:]...)
	return out
}

func currentTurnInputItems(result *turn.AgentLoopResult) []any {
	if result == nil || result.InitialInputCount < 0 || result.InitialInputCount >= len(result.InputItems) {
		return nil
	}
	return result.InputItems[result.InitialInputCount:]
}

func execInterAgentCompletionSessionItems(turnID string, inputItems []any, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	out := make([]session.Item, 0)
	for index, inputItem := range inputItems {
		raw, ok := inputItem.(map[string]any)
		if !ok || strings.TrimSpace(execStringFromAny(raw["type"])) != "agent_message" {
			continue
		}
		text := strings.TrimSpace(execTextFromInputItemContent(raw["content"]))
		if !strings.HasPrefix(text, "Message Type: FINAL_ANSWER\n") {
			continue
		}
		item, ok := execAgentCommunicationSessionItem(turnID, index, inputItem, createdAt, extraMetadata)
		if ok {
			out = append(out, item)
		}
	}
	return out
}

func insertExecInterAgentCompletionItems(items []session.Item, completions []session.Item) []session.Item {
	if len(completions) == 0 {
		return items
	}
	insertAt := len(items)
	for index := len(items) - 1; index >= 0; index-- {
		if items[index].Type == "agent_message" && items[index].Role == "assistant" {
			insertAt = index
			break
		}
	}
	out := make([]session.Item, 0, len(items)+len(completions))
	out = append(out, items[:insertAt]...)
	out = append(out, completions...)
	out = append(out, items[insertAt:]...)
	return out
}

func execRequestPlanMode(req *Request) bool {
	if req == nil || req.CollaborationMode == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(fmt.Sprint(req.CollaborationMode["mode"])), "plan")
}

func execSessionItemsForCollaborationMode(turnID string, item session.Item, planMode bool) []session.Item {
	if !planMode || item.Type != "agent_message" {
		return []session.Item{item}
	}
	visible, plan, ok := splitExecProposedPlanText(item.Text)
	if !ok {
		return []session.Item{item}
	}
	original := item
	out := make([]session.Item, 0, 2)
	if strings.TrimSpace(visible) != "" {
		item.Text = visible
		item.Content = []session.ContentPart{{Type: "output_text", Text: visible}}
		out = append(out, item)
	}
	out = append(out, session.Item{
		ID:         safeSessionItemID(turnID) + "-plan",
		Type:       "plan",
		Text:       plan,
		CreatedAt:  item.CreatedAt,
		ResponseID: item.ResponseID,
		Metadata:   cloneExecAnyMap(item.Metadata),
	})
	if strings.TrimSpace(visible) == "" {
		original.Metadata = cloneExecAnyMap(original.Metadata)
		if original.Metadata == nil {
			original.Metadata = map[string]any{}
		}
		original.Metadata["responseOnly"] = true
		out = append(out, original)
	}
	return out
}

func splitExecProposedPlanText(text string) (string, string, bool) {
	openStart, openEnd, ok := findExecPlanTagLine(text, "<proposed_plan>")
	if !ok {
		return text, "", false
	}
	closeStart, closeEnd, closed := findExecPlanTagLine(text[openEnd:], "</proposed_plan>")
	if !closed {
		return text[:openStart], text[openEnd:], true
	}
	closeStart += openEnd
	closeEnd += openEnd
	return text[:openStart] + text[closeEnd:], text[openEnd:closeStart], true
}

func findExecPlanTagLine(text string, tag string) (int, int, bool) {
	searchFrom := 0
	for {
		index := strings.Index(text[searchFrom:], tag)
		if index < 0 {
			return 0, 0, false
		}
		index += searchFrom
		if index > 0 && text[index-1] != '\n' {
			searchFrom = index + 1
			continue
		}
		after := index + len(tag)
		if after == len(text) {
			return index, after, true
		}
		switch text[after] {
		case '\n':
			return index, after + 1, true
		case '\r':
			if after+1 < len(text) && text[after+1] == '\n' {
				return index, after + 2, true
			}
			return index, after + 1, true
		default:
			searchFrom = index + 1
		}
	}
}

func sessionContentForTurnInputs(userPrompt string, inputs []turn.TurnUserInput) []session.ContentPart {
	content := []session.ContentPart{}
	if text := strings.TrimSpace(userPrompt); text != "" {
		content = append(content, session.ContentPart{Type: "input_text", Text: text})
	}
	imageIndex := 0
	audioIndex := 0
	for i := range inputs {
		input := inputs[i]
		inputType := strings.TrimSpace(input.Type)
		switch {
		case strings.TrimSpace(input.Text) != "":
			content = append(content, session.ContentPart{Type: "input_text", Text: strings.TrimSpace(input.Text)})
		case strings.TrimSpace(input.FileID) != "" && strings.EqualFold(inputType, "audio"):
			audioIndex++
			content = append(content, session.ContentPart{Type: "input_audio", FileID: strings.TrimSpace(input.FileID)})
		case strings.TrimSpace(input.URL) != "" && (inputType == "" || strings.EqualFold(inputType, "image")):
			imageIndex++
			content = append(content, session.ContentPart{Type: "image", ImageURL: strings.TrimSpace(input.URL), Detail: cloneStringPointer(input.Detail)})
		case strings.TrimSpace(input.FileID) != "" && (inputType == "" || strings.EqualFold(inputType, "image")):
			imageIndex++
			content = append(content, session.ContentPart{Type: "input_image", FileID: strings.TrimSpace(input.FileID), Detail: cloneStringPointer(input.Detail)})
		case strings.TrimSpace(input.Path) != "" && (inputType == "" || strings.EqualFold(inputType, "localImage")):
			imageIndex++
			if input.LocalMediaResolved {
				if input.LocalImageError != "" {
					content = append(content, session.ContentPart{Type: "input_text", Text: input.LocalImageError})
					continue
				}
				content = append(content,
					session.ContentPart{Type: "input_text", Text: fmt.Sprintf("<image name=[Image #%d] path=\"%s\">", imageIndex, strings.TrimSpace(input.Path))},
					session.ContentPart{Type: "input_image", ImageURL: dataURLFromBytes("image/png", input.LocalImageBytes), Detail: cloneStringPointer(input.Detail)},
					session.ContentPart{Type: "input_text", Text: "</image>"},
				)
				continue
			}
			content = append(content, session.ContentPart{Type: "localImage", ImageURL: strings.TrimSpace(input.Path), Detail: cloneStringPointer(input.Detail)})
		case strings.TrimSpace(input.URL) != "" && strings.EqualFold(inputType, "audio"):
			audioIndex++
			content = append(content, session.ContentPart{Type: "audio", AudioURL: strings.TrimSpace(input.URL)})
		case strings.TrimSpace(input.Path) != "" && strings.EqualFold(inputType, "localAudio"):
			audioIndex++
			if input.LocalMediaResolved {
				if input.LocalAudioError != "" {
					content = append(content, session.ContentPart{Type: "input_text", Text: input.LocalAudioError})
					continue
				}
				content = append(content,
					session.ContentPart{Type: "input_text", Text: fmt.Sprintf("<audio name=[Audio #%d] path=\"%s\">", audioIndex, strings.TrimSpace(input.Path))},
					session.ContentPart{Type: "audio", AudioURL: input.LocalAudioURL},
					session.ContentPart{Type: "input_text", Text: "</audio>"},
				)
				continue
			}
			content = append(content, session.ContentPart{Type: "localAudio", AudioURL: strings.TrimSpace(input.Path)})
		default:
			if inputType != "" {
				// Skill/mention controls still belong to the admitted user turn
				// item even though they are not passed as model text.
				entry := map[string]any{"type": inputType}
				if input.Name != "" {
					entry["name"] = input.Name
				}
				if input.Path != "" {
					entry["path"] = input.Path
				}
				if raw, err := json.Marshal(entry); err == nil {
					content = append(content, session.ContentPart{Type: "input_text", Text: string(raw)})
				}
			}
		}
	}
	if len(content) == 0 {
		if strings.TrimSpace(userPrompt) == "" && len(inputs) == 0 {
			return nil
		}
		return []session.ContentPart{{Type: "input_text", Text: userPrompt}}
	}
	return content
}

func fallbackExecAssistantSessionItemID(suffix string, responseIndex int) string {
	base := "assistant-" + suffix
	if responseIndex <= 0 {
		return base
	}
	return fmt.Sprintf("%s-%d", base, responseIndex+1)
}

func sessionItemsForToolExecution(turnID string, suffix string, execution *turn.ToolExecutionResult, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	items := []session.Item{}
	if item, ok := sessionItemForToolCall(turnID, suffix, execution, createdAt, extraMetadata); ok {
		items = append(items, item)
	}
	items = append(items, codeModeNestedCommandSessionItems(turnID, suffix, execution, createdAt, extraMetadata)...)
	if item, ok := sessionItemForToolOutput(turnID, suffix, execution, createdAt, extraMetadata); ok {
		items = append(items, item)
	}
	return items
}

func sessionItemForToolCall(turnID string, suffix string, execution *turn.ToolExecutionResult, createdAt time.Time, extraMetadata map[string]any) (session.Item, bool) {
	if execution == nil || execution.Invocation == nil {
		return session.Item{}, false
	}
	callID := execToolExecutionCallID(execution, createdAt)
	metadata := addTimingMetadata(sessionMetadata(turnID, extraMetadata), execution.StartedAt, time.Time{})
	metadata["toolName"] = execution.Invocation.ToolName.Key()
	metadata["payloadKind"] = string(execution.Invocation.Payload.Kind)
	metadata["source"] = execution.Invocation.Source
	metadata["callId"] = callID
	if execution.Invocation.ToolName.Namespace == "" &&
		(execution.Invocation.ToolName.Name == tool.CodeModeExecToolName || execution.Invocation.ToolName.Name == tool.DefaultApplyPatchToolName) {
		// Rust keeps the raw Responses call for model history, but apply_patch's
		// thread projection comes exclusively from the completed FileChange.
		// Projecting the call too creates an empty duplicate FileChange.
		metadata["responseOnly"] = true
	}
	return session.Item{
		ID:        "tool-call-" + suffix + "-" + safeSessionItemID(callID),
		Type:      toolSessionItemType(execution.Invocation.Payload.Kind),
		Name:      execution.Invocation.ToolName.Key(),
		CallID:    callID,
		Text:      toolInvocationText(execution.Invocation),
		Data:      toolInvocationData(execution.Invocation),
		CreatedAt: createdAt,
		Metadata:  metadata,
	}, true
}

func sessionItemForToolOutput(turnID string, suffix string, execution *turn.ToolExecutionResult, createdAt time.Time, extraMetadata map[string]any) (session.Item, bool) {
	if execution == nil || execution.Invocation == nil || execution.Output == nil {
		return session.Item{}, false
	}
	callID := execToolExecutionCallID(execution, createdAt)
	outputMetadata := addTimingMetadata(sessionMetadata(turnID, extraMetadata), execution.StartedAt, execution.FinishedAt)
	outputMetadata["toolName"] = execution.Invocation.ToolName.Key()
	// Rust persists the concrete ResponseItem variant for both sides of a tool
	// exchange. Preserve the payload kind on the output too, otherwise a
	// tool-search output is reconstructed as a function_call_output, discarded
	// as an orphan, and replaced with a synthetic empty search result on resume.
	outputMetadata["payloadKind"] = string(execution.Invocation.Payload.Kind)
	outputMetadata["success"] = execution.Output.Success
	outputMetadata["callId"] = callID
	if execution.Invocation.ToolName.Namespace == "" && execution.Invocation.ToolName.Name == tool.CodeModeExecToolName {
		outputMetadata["responseOnly"] = true
	}
	if strings.TrimSpace(execution.Output.Error) != "" {
		outputMetadata["error"] = execution.Output.Error
	}
	outputCreatedAt := execution.Output.CompletedAt
	if outputCreatedAt.IsZero() {
		outputCreatedAt = createdAt
	}
	item := session.Item{
		ID:        newToolOutputResponseItemID(execution.Invocation.Payload.Kind),
		Type:      "tool_output",
		CallID:    callID,
		Text:      execution.Output.Body,
		Data:      toolOutputData(execution.Output),
		CreatedAt: outputCreatedAt,
		Metadata:  outputMetadata,
	}
	functionOrCustom := execution.Invocation.Payload.Kind == tool.PayloadFunction ||
		execution.Invocation.Payload.Kind == tool.PayloadCustom
	session.ApplyHistoryTruncationBudget(&item, execution.Invocation.Truncation, functionOrCustom)
	return item, true
}

// codeModeNestedCommandSessionItems keeps the outer code-mode exec exchange in
// model history while projecting the commands it ran into the paginated UI
// history. Rust records the outer custom_tool_call/output as ResponseItems and
// the nested unified-exec commands as CommandExecution item_completed events;
// it does not expose the outer exec cell as a DynamicToolCall lifecycle item.
func codeModeNestedCommandSessionItems(turnID string, suffix string, execution *turn.ToolExecutionResult, createdAt time.Time, extraMetadata map[string]any) []session.Item {
	if execution == nil || execution.Invocation == nil || execution.Output == nil ||
		execution.Invocation.ToolName.Namespace != "" || execution.Invocation.ToolName.Name != tool.CodeModeExecToolName {
		return nil
	}
	commands, _ := execution.Output.Data["nested_commands"].([]string)
	outputs, _ := execution.Output.Data["nested_outputs"].([]string)
	exitCodes, _ := execution.Output.Data["nested_exit_codes"].([]int)
	items := make([]session.Item, 0, len(commands))
	for index, command := range commands {
		command = strings.TrimSpace(command)
		if command == "" {
			continue
		}
		output := ""
		if index < len(outputs) {
			output = outputs[index]
		}
		var exitCode any
		status := "completed"
		if index < len(exitCodes) {
			exitCode = exitCodes[index]
			if exitCodes[index] != 0 {
				status = "failed"
			}
		}
		data := map[string]any{
			"command":          shell.SplitCommandLine(command),
			"aggregatedOutput": output,
			"source":           "unifiedExecStartup",
			"status":           status,
		}
		if exitCode != nil {
			data["exitCode"] = exitCode
		}
		items = append(items, session.Item{
			ID:        fmt.Sprintf("nested-command-%s-%s-%d", suffix, safeSessionItemID(execution.Invocation.CallID), index+1),
			Type:      "commandExecution",
			Text:      output,
			Data:      data,
			CreatedAt: createdAt,
			Metadata:  sessionMetadata(turnID, extraMetadata),
		})
	}
	return items
}

func newToolOutputResponseItemID(kind tool.PayloadKind) string {
	prefix := "fco"
	switch kind {
	case tool.PayloadCustom:
		prefix = "ctco"
	case tool.PayloadToolSearch:
		prefix = "tso"
	}
	if id, err := uuid.NewV7(); err == nil {
		return prefix + "_" + id.String()
	}
	return prefix + "_" + uuid.NewString()
}

func execToolExecutionCallID(execution *turn.ToolExecutionResult, createdAt time.Time) string {
	if execution == nil || execution.Invocation == nil {
		return fmt.Sprintf("tool-%d", createdAt.UnixNano())
	}
	return firstNonEmpty(execution.Invocation.CallID, fmt.Sprintf("tool-%d", createdAt.UnixNano()))
}

func execToolExecutionsForResponse(executions []turn.ToolExecutionResult, start int, count int) []turn.ToolExecutionResult {
	if start < 0 || count <= 0 || start >= len(executions) {
		return nil
	}
	end := start + count
	if end > len(executions) {
		end = len(executions)
	}
	return executions[start:end]
}

func sessionMetadata(turnID string, extra map[string]any) map[string]any {
	metadata := map[string]any{"turnId": turnID}
	for key, value := range extra {
		metadata[key] = value
	}
	return metadata
}

func mergeSessionMetadata(left map[string]any, right map[string]any) map[string]any {
	if len(left) == 0 && len(right) == 0 {
		return nil
	}
	merged := map[string]any{}
	for key, value := range left {
		merged[key] = value
	}
	for key, value := range right {
		merged[key] = value
	}
	return merged
}

func addTimingMetadata(metadata map[string]any, started time.Time, completed time.Time) map[string]any {
	if metadata == nil {
		metadata = map[string]any{}
	}
	if !started.IsZero() {
		value := started.UTC().UnixMilli()
		metadata["startedAtMs"] = value
		metadata["started_at_ms"] = value
	}
	if !completed.IsZero() {
		value := completed.UTC().UnixMilli()
		metadata["completedAtMs"] = value
		metadata["completed_at_ms"] = value
	}
	if !started.IsZero() && !completed.IsZero() && !completed.Before(started) {
		value := completed.Sub(started).Milliseconds()
		metadata["durationMs"] = value
		metadata["duration_ms"] = value
	}
	return metadata
}

func sessionItemFromAgentItem(turnID string, fallbackID string, responseID string, item *model.AgentItem, timingProfile *turn.Profile, createdAt time.Time, extraMetadata map[string]any, imageContext *execImageGenerationContext) session.Item {
	if item == nil {
		return session.Item{}
	}
	if item.Type == "image_generation_call" {
		return sessionItemFromImageGenerationAgentItem(turnID, fallbackID, responseID, item, timingProfile, createdAt, extraMetadata, imageContext)
	}
	if item.Type == "web_search_call" {
		query, action := webSearchActionFromAgentItem(item)
		raw, _ := json.Marshal(item)
		return session.Item{
			ID:         firstNonEmpty(item.ID, item.CallID, fallbackID),
			Type:       "webSearch",
			Role:       "assistant",
			Text:       query,
			CreatedAt:  createdAt,
			Data:       map[string]any{"query": query, "action": action},
			Metadata:   addTimingProfileMetadata(sessionMetadata(turnID, extraMetadata), timingProfile),
			Raw:        raw,
			ResponseID: responseID,
		}
	}
	text := firstNonEmpty(item.Text, item.Arguments, item.Input)
	metadata := addTimingProfileMetadata(sessionMetadata(turnID, extraMetadata), timingProfile)
	if item.Name != "" {
		metadata["toolName"] = item.Name
	}
	if item.Name == tool.DefaultApplyPatchToolName && isToolSessionItemType(item.Type) {
		// The raw apply_patch call stays in model history. Its public thread
		// lifecycle is emitted from the validated execution result only.
		metadata["responseOnly"] = true
	}
	for key, value := range item.Data {
		metadata[key] = value
	}
	data := cloneMap(item.Data)
	if isToolSessionItemType(item.Type) {
		if data == nil {
			data = map[string]any{}
		}
		// Mirror appserver addShellCommandData so shell-command tool calls
		// convert to CommandExecution in paginated threads (Rust #38774).
		addExecShellCommandData(data, item.Arguments)
		if item.Arguments != "" {
			data["arguments"] = item.Arguments
		}
		if item.Input != "" {
			data["input"] = item.Input
		}
	}
	raw, _ := json.Marshal(item)
	out := session.Item{
		ID:         firstNonEmpty(item.ID, item.CallID, fallbackID),
		Type:       firstNonEmpty(item.Type, "agent_message"),
		Role:       "assistant",
		Text:       text,
		Name:       item.Name,
		Namespace:  item.Namespace,
		CallID:     item.CallID,
		CreatedAt:  createdAt,
		Data:       data,
		Metadata:   metadata,
		Raw:        raw,
		ResponseID: responseID,
	}
	if out.Type == "message" {
		out.Type = "agent_message"
	}
	if text != "" {
		out.Content = []session.ContentPart{{Type: "output_text", Text: text}}
	}
	return out
}

func sessionItemFromImageGenerationAgentItem(turnID string, fallbackID string, responseID string, item *model.AgentItem, timingProfile *turn.Profile, createdAt time.Time, extraMetadata map[string]any, imageContext *execImageGenerationContext) session.Item {
	itemID := firstNonEmpty(strings.TrimSpace(item.ID), strings.TrimSpace(item.CallID), fallbackID)
	if itemID == "" {
		itemID = "image-generation-" + safeSessionItemID(turnID)
	}
	data := cloneMap(item.Data)
	if data == nil {
		data = map[string]any{}
	}
	result := firstNonEmpty(execStringFromAny(data["result"]), strings.TrimSpace(item.Text))
	status := model.NormalizeImageGenerationStatus(firstNonEmpty(strings.TrimSpace(item.Status), execStringFromAny(data["status"])), result)
	revisedPrompt := firstNonEmpty(execStringFromAny(data["revisedPrompt"]), execStringFromAny(data["revised_prompt"]))
	data["status"] = status
	data["result"] = result
	if revisedPrompt != "" {
		data["revisedPrompt"] = revisedPrompt
		data["revised_prompt"] = revisedPrompt
	}
	if result != "" && firstNonEmpty(execStringFromAny(data["savedPath"]), execStringFromAny(data["saved_path"])) == "" && imageContext != nil {
		if codexHome := strings.TrimSpace(imageContext.CodexHome); codexHome != "" {
			threadID := firstNonEmpty(strings.TrimSpace(imageContext.ThreadID), turnID)
			if savedPath, err := eventmap.SaveImageGenerationResult(codexHome, threadID, itemID, result); err == nil {
				data["savedPath"] = savedPath
				data["saved_path"] = savedPath
			}
		}
	}
	item.Data = cloneMap(data)
	item.Status = status
	raw, _ := json.Marshal(item)
	metadata := addTimingProfileMetadata(sessionMetadata(turnID, extraMetadata), timingProfile)
	for key, value := range data {
		if key == "result" {
			continue
		}
		metadata[key] = value
	}
	return session.Item{
		ID:         itemID,
		Type:       "imageGeneration",
		Status:     status,
		Text:       revisedPrompt,
		CreatedAt:  createdAt,
		Data:       data,
		Metadata:   metadata,
		Raw:        raw,
		ResponseID: responseID,
	}
}

const execImageGenerationInstructionsKind = "image_generation_instructions"

func execImageGenerationInstructionsSessionItem(turnID string, imageItem *session.Item, createdAt time.Time, extraMetadata map[string]any) (session.Item, bool) {
	if imageItem == nil || imageItem.Type != "imageGeneration" {
		return session.Item{}, false
	}
	savedPath := firstNonEmpty(execStringFromAny(imageItem.Data["savedPath"]), execStringFromAny(imageItem.Data["saved_path"]))
	if strings.TrimSpace(savedPath) == "" {
		return session.Item{}, false
	}
	outputDir := filepath.Dir(savedPath)
	outputPath := filepath.Join(outputDir, "<image_id>.png")
	text := fmt.Sprintf("Generated images are saved to %s as %s by default.\nIf you need to use a generated image at another path, copy it and leave the original in place unless the user explicitly asks you to delete it.", outputDir, outputPath)
	if len(text) > 1024 {
		return session.Item{}, false
	}
	metadata := sessionMetadata(turnID, extraMetadata)
	metadata["kind"] = execImageGenerationInstructionsKind
	return session.Item{
		ID:        "image-generation-instructions-" + safeSessionItemID(firstNonEmpty(imageItem.ID, turnID)),
		Type:      "message",
		Role:      "developer",
		Text:      text,
		Content:   []session.ContentPart{{Type: "input_text", Text: text}},
		CreatedAt: createdAt,
		Data: map[string]any{
			"kind":                execImageGenerationInstructionsKind,
			"imageGenerationId":   imageItem.ID,
			"image_generation_id": imageItem.ID,
			"savedPath":           savedPath,
			"saved_path":          savedPath,
		},
		Metadata:   metadata,
		ResponseID: imageItem.ResponseID,
	}, true
}

func addTimingProfileMetadata(metadata map[string]any, profile *turn.Profile) map[string]any {
	if metadata == nil {
		metadata = map[string]any{}
	}
	if profile == nil {
		return metadata
	}
	metadata["timingProfile"] = timingProfileCamelMap(profile)
	metadata["timing_profile"] = timingProfileSnakeMap(profile)
	return metadata
}

func timingProfileCamelMap(profile *turn.Profile) map[string]any {
	if profile == nil {
		return nil
	}
	return map[string]any{
		"beforeFirstSamplingMs":      profile.BeforeFirstSamplingMS,
		"samplingMs":                 profile.SamplingMS,
		"betweenSamplingOverheadMs":  profile.BetweenSamplingOverheadMS,
		"toolBlockingMs":             profile.ToolBlockingMS,
		"pendingIdleAfterSamplingMs": profile.PendingIdleAfterSamplingMS,
		"samplingRequestCount":       profile.SamplingRequestCount,
		"samplingRetryCount":         profile.SamplingRetryCount,
		"toolsChangeCount":           profile.ToolsChangeCount,
		"totalMs":                    profile.TotalMS,
	}
}

func timingProfileSnakeMap(profile *turn.Profile) map[string]any {
	if profile == nil {
		return nil
	}
	return map[string]any{
		"before_first_sampling_ms":       profile.BeforeFirstSamplingMS,
		"sampling_ms":                    profile.SamplingMS,
		"between_sampling_overhead_ms":   profile.BetweenSamplingOverheadMS,
		"tool_blocking_ms":               profile.ToolBlockingMS,
		"pending_idle_after_sampling_ms": profile.PendingIdleAfterSamplingMS,
		"sampling_request_count":         profile.SamplingRequestCount,
		"sampling_retry_count":           profile.SamplingRetryCount,
		"tools_change_count":             profile.ToolsChangeCount,
		"total_ms":                       profile.TotalMS,
	}
}

func isToolAgentItemForSession(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	switch item.Type {
	case "function_call", "custom_tool_call", "tool_search_call":
		return true
	default:
		return false
	}
}

func toolSessionItemType(kind tool.PayloadKind) string {
	switch kind {
	case tool.PayloadCustom:
		return "custom_tool_call"
	case tool.PayloadToolSearch:
		return "tool_search_call"
	default:
		return "function_call"
	}
}

func toolInvocationData(invocation *tool.Invocation) map[string]any {
	if invocation == nil {
		return nil
	}
	data := map[string]any{
		"name":         invocation.ToolName.Key(),
		"call_id":      invocation.CallID,
		"payload_kind": string(invocation.Payload.Kind),
	}
	if invocation.Payload.Arguments != "" {
		data["arguments"] = invocation.Payload.Arguments
		addExecShellCommandData(data, invocation.Payload.Arguments)
	}
	if invocation.Payload.Input != "" {
		data["input"] = invocation.Payload.Input
	}
	if invocation.Payload.Search != nil {
		data["search"] = invocation.Payload.Search
		data["arguments_map"] = invocation.Payload.Search
	}
	return data
}

func isToolSessionItemType(itemType string) bool {
	switch strings.TrimSpace(itemType) {
	case "function_call", "custom_tool_call", "tool_search_call", "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_output":
		return true
	default:
		return false
	}
}

// addExecShellCommandData mirrors appserver addShellCommandData: when tool
// arguments are JSON with a "cmd"/"cwd"/"workdir" key, the parsed shell
// command is recorded on the item data so the paginated converter recognizes
// the tool as a CommandExecution (Rust #38774).
func addExecShellCommandData(data map[string]any, arguments string) {
	if data == nil || strings.TrimSpace(arguments) == "" {
		return
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return
	}
	if command, ok := args["cmd"].(string); ok && strings.TrimSpace(command) != "" {
		data["command"] = command
	}
	if cwd, ok := args["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
		data["cwd"] = cwd
	}
	if workdir, ok := args["workdir"].(string); ok && strings.TrimSpace(workdir) != "" {
		data["cwd"] = workdir
	}
}

func toolOutputData(output *tool.Output) map[string]any {
	if output == nil {
		return nil
	}
	data := map[string]any{
		"call_id": output.CallID,
		"success": output.Success,
	}
	if output.Body != "" {
		data["output"] = output.Body
	}
	if output.Error != "" {
		data["error"] = output.Error
	}
	for key, value := range output.Data {
		data[key] = value
	}
	return data
}

func toolInvocationText(invocation *tool.Invocation) string {
	if invocation == nil {
		return ""
	}
	switch invocation.Payload.Kind {
	case tool.PayloadCustom:
		return invocation.Payload.Input
	case tool.PayloadToolSearch:
		data, err := json.Marshal(invocation.Payload.Search)
		if err != nil {
			return ""
		}
		return string(data)
	default:
		return invocation.Payload.Arguments
	}
}

func safeSessionItemID(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	var builder strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteByte('-')
		}
	}
	out := strings.Trim(builder.String(), "-")
	if out == "" {
		return "unknown"
	}
	return out
}

func stringPointerIfEmpty(existing string, value string) *string {
	if strings.TrimSpace(existing) != "" || strings.TrimSpace(value) == "" {
		return nil
	}
	value = strings.TrimSpace(value)
	return &value
}

func stringPointerIfNotEmpty(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func cloneStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func (r *Runner) now() time.Time {
	if r == nil || r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

func taskKind(req *Request) model.AgentTaskKind {
	if req != nil && req.Exec.Subcommand == "review" {
		return model.AgentTaskReview
	}
	return model.AgentTaskRegular
}

func effectiveModel(req *Request, cfg *config.Config) string {
	if req != nil && req.Exec.Subcommand == "review" {
		if value := stringConfigValue(cfg, "review_model"); value != "" {
			return value
		}
	}
	if req != nil {
		if value := firstNonEmpty(req.Exec.Shared.Model, req.Root.Shared.Model); value != "" {
			return value
		}
	}
	if value := stringConfigValue(cfg, "model"); value != "" {
		return value
	}
	manager := model.NewBundledModelsManager()
	return manager.GetDefaultModel("", true, model.RefreshOffline)
}

func modelSupportsParallelToolCalls(modelID string) bool {
	if strings.TrimSpace(modelID) == "" {
		return false
	}
	manager := model.NewBundledModelsManager()
	info := manager.GetModelInfo(modelID, nil)
	// Rust build_prompt always sets `parallel_tool_calls: true` and the request
	// applies only the responses-lite gate.
	return !info.UseResponsesLite
}

// managedResidencyForConfig resolves the managed `enforce_residency`
// requirement (Rust Config::enforce_residency) for the exec run.
func managedResidencyForConfig(cfg *config.Config) string {
	if cfg != nil && cfg.Requirements != nil && cfg.Requirements.EnforceResidency != nil {
		return string(*cfg.Requirements.EnforceResidency)
	}
	return ""
}

func modelUsesResponsesLite(modelID string) bool {
	if strings.TrimSpace(modelID) == "" {
		return false
	}
	manager := model.NewBundledModelsManager()
	info := manager.GetModelInfo(modelID, nil)
	return info.UseResponsesLite
}

func effectiveReasoningEffort(req *Request, cfg *config.Config) string {
	return firstNonEmpty(
		reqSharedValue(req, func(shared cli.SharedOptions) string { return shared.ModelReasoningEffort }),
		stringConfigValue(cfg, "model_reasoning_effort"),
		stringConfigValue(cfg, "modelReasoningEffort"),
		stringConfigValue(cfg, "reasoning_effort"),
		stringConfigValue(cfg, "reasoningEffort"),
	)
}

func (r *Runner) reasoningEffortPinState(threadID string) reasoningoverride.Pin {
	if r == nil {
		return reasoningoverride.Pin{}
	}
	r.reasoningEffortMu.Lock()
	defer r.reasoningEffortMu.Unlock()
	if r.reasoningEffortPins == nil {
		return reasoningoverride.Pin{}
	}
	return r.reasoningEffortPins[threadID]
}

func (r *Runner) setReasoningEffortPinState(threadID string, pin reasoningoverride.Pin) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	r.reasoningEffortMu.Lock()
	defer r.reasoningEffortMu.Unlock()
	if r.reasoningEffortPins == nil {
		r.reasoningEffortPins = map[string]reasoningoverride.Pin{}
	}
	if pin.Kind == reasoningoverride.PinUnset {
		delete(r.reasoningEffortPins, threadID)
		return
	}
	r.reasoningEffortPins[threadID] = pin
}

// execReasoningEffortOverride mirrors the app-server/Session reasoning-effort
// override for the exec entry point (Rust #43110/#43795): it returns the trusted
// configuration_update items to record and the pinned request effort.
func (r *Runner) execReasoningEffortOverride(threadID string, cfg *config.Config, modelID string, modelInfo *model.ModelInfo, providerID string, selectedEffort string, historyItems []any) ([]any, string, bool) {
	if r == nil || cfg == nil || modelInfo == nil {
		return nil, selectedEffort, false
	}
	featureEnabled := features.Enabled(cfg.FeatureSettings(), "reasoning_effort_override")
	providerOpenAI := false
	if info, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url")); err == nil && info != nil && info.IsOpenAI() {
		providerOpenAI = true
	}
	overrideEnabled := reasoningoverride.OverrideEnabled(featureEnabled, providerOpenAI, modelInfo)
	overrideEffort, available := reasoningoverride.EffortForConfigurationUpdate(overrideEnabled, modelInfo, selectedEffort)
	slug := reasoningoverride.ModelSlug(modelInfo, modelID)
	pin := r.reasoningEffortPinState(threadID)
	items, pin := reasoningoverride.OverrideInputItems(pin, slug, overrideEffort, available, historyItems)
	requestEffort, pin := reasoningoverride.RequestEffort(pin, slug, selectedEffort, overrideEnabled, overrideEffort, available, reasoningoverride.UsageSampling)
	r.setReasoningEffortPinState(threadID, pin)
	return items, requestEffort, overrideEnabled
}

func isExecConfigurationUpdateItem(item any) bool {
	raw, ok := item.(map[string]any)
	if !ok {
		return false
	}
	return strings.TrimSpace(execStringFromAny(raw["type"])) == "configuration_update"
}

func reqSharedValue(req *Request, value func(cli.SharedOptions) string) string {
	if req == nil || value == nil {
		return ""
	}
	return firstNonEmpty(value(req.Exec.Shared), value(req.Root.Shared))
}

func effectiveModelVerbosity(cfg *config.Config) string {
	return firstNonEmpty(
		stringConfigValue(cfg, "model_verbosity"),
		stringConfigValue(cfg, "modelVerbosity"),
	)
}

func effectiveServiceTier(cfg *config.Config, modelID string, requested string) string {
	settings := map[string]bool{}
	if cfg != nil {
		settings = cfg.FeatureSettings()
	}
	value := firstNonEmpty(
		strings.TrimSpace(requested),
		stringConfigValue(cfg, "service_tier"),
		stringConfigValue(cfg, "serviceTier"),
	)
	if value == "" {
		return ""
	}
	// An explicit `default` asks the provider for its default tier (Rust
	// #63376); the configured-tier resolver below drops that sentinel.
	if model.NormalizeServiceTierRequestValue(value) == model.ServiceTierDefaultRequestValue {
		return model.ServiceTierDefaultRequestValue
	}
	manager := model.NewBundledModelsManager()
	info := manager.GetModelInfo(modelID, nil)
	// Rust #46230/#51253: a configured flex tier survives policy changes, while
	// Fast and Ultra Fast each follow their own feature gate.
	return model.ServiceTierForConfiguredRequest(&info, value, settings)
}

func effectiveIncludeTimingMetrics(cfg *config.Config) bool {
	return boolConfigValue(cfg, "include_timing_metrics") ||
		boolConfigValue(cfg, "includeTimingMetrics") ||
		boolConfigValue(cfg, "responsesapi_include_timing_metrics") ||
		boolConfigValue(cfg, "responsesapiIncludeTimingMetrics")
}

func effectiveProvider(req *Request, cfg *config.Config) (string, error) {
	if req != nil {
		if value := firstNonEmpty(req.Exec.Shared.OSSProvider, req.Root.Shared.OSSProvider); value != "" {
			if err := model.ValidateProviderID(value); err != nil {
				return "", err
			}
			return value, nil
		}
		if req.Exec.Shared.OSS || req.Root.Shared.OSS {
			if value := stringConfigValue(cfg, "oss_provider"); value != "" {
				if err := model.ValidateProviderID(value); err != nil {
					return "", err
				}
				return value, nil
			}
			return model.OllamaOSSProviderID, nil
		}
	}
	if value := stringConfigValue(cfg, "model_provider"); value != "" {
		if err := model.ValidateProviderID(value); err != nil {
			return "", err
		}
		return value, nil
	}
	return model.OpenAIProviderID, nil
}

func stringConfigValue(cfg *config.Config, key string) string {
	if cfg == nil || cfg.Values == nil {
		return ""
	}
	value, ok := cfg.Values[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func boolConfigValue(cfg *config.Config, key string) bool {
	if cfg == nil || cfg.Values == nil {
		return false
	}
	switch value := cfg.Values[key].(type) {
	case bool:
		return value
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true", "1", "yes", "on":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func configValues(cfg *config.Config) map[string]any {
	if cfg == nil || cfg.Values == nil {
		return map[string]any{}
	}
	return cfg.Values
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func nonEmptyStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func firstLine(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if index := strings.IndexByte(value, '\n'); index >= 0 {
		return strings.TrimSpace(value[:index])
	}
	return value
}

func execSamplingInterrupt(req *Request) *turn.SamplingInterrupt {
	if req == nil || req.subagent == nil {
		return nil
	}
	return req.subagent.SamplingInterrupt
}
