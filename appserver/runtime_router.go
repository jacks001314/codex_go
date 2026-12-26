package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/uuid"

	"codex_go/agent"
	"codex_go/agentboard"
	"codex_go/apps"
	"codex_go/audiofiles"
	"codex_go/auth"
	"codex_go/chatgptapi"
	"codex_go/codemode"
	"codex_go/compact"
	"codex_go/config"
	codexctx "codex_go/context"
	"codex_go/execpolicy"
	"codex_go/execserver"
	"codex_go/features"
	"codex_go/historynotes"
	"codex_go/install"
	"codex_go/mcp"
	"codex_go/metrics"
	"codex_go/model"
	"codex_go/network"
	"codex_go/otelinit"
	"codex_go/plugin"
	promptctx "codex_go/prompt"
	"codex_go/protocol"
	"codex_go/realtime"
	"codex_go/remotecontrol"
	"codex_go/retainedctx"
	"codex_go/review"
	"codex_go/rollout"
	"codex_go/runtimeauth"
	"codex_go/runtimeutil"
	"codex_go/safety"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/skillprovider"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/tool"
	"codex_go/tooltiming"
	"codex_go/turn"
	"codex_go/utils"
)

type RuntimeServices struct {
	ThreadRouter *Router
	StateRuntime *state.StateRuntime
	// AudioTranscriptProvider is the host-owned transcript cache used for
	// uploaded user audio and file-backed tool audio. It is installed on the
	// connection's ThreadManager before any turn can be admitted (#65739,
	// #65817).
	AudioTranscriptProvider session.AudioTranscriptProvider
	// ModelIDs is the session-scoped alias authority (Rust #61339
	// ThreadStore::model_ids). Nil falls back to StateRuntime when available.
	ModelIDs               state.SessionModelIDStore
	CloseStateRuntime      bool
	LogDBHandler           *state.LogDBHandler
	LogDBInstallation      *state.LogDBInstallation
	CloseLogDBInstallation bool
	// ConfiguredLogDir mirrors RuntimeRouterOptions.ConfiguredLogDir so the
	// feedback collector can decide whether the legacy logs database is still
	// the fallback source (Rust #55978).
	ConfiguredLogDir   string
	ThreadExtras       *ThreadExtraService
	Realtime           *realtime.Manager
	FS                 *FSService
	Remote             *remotecontrol.Manager
	Environment        *EnvironmentManager
	Windows            *sandbox.WindowsManager
	WindowsSetupRunner WindowsSandboxSetupRunner
	Feedback           *FeedbackSnapshot
	// FeedbackUpload is the Sentry transport behind feedback/upload. Nil uses
	// the bundled DSN with the router's policy-aware HTTP client.
	FeedbackUpload *FeedbackTransport
	Config         *config.ConfigService
	// GuardianModelProvider is the inference route the host selected for
	// Guardian (Rust #62588 Config::guardian_model_provider). Nil keeps the
	// actor's provider for reviews and scoring.
	GuardianModelProvider *GuardianInferenceProvider
	// TrustedGuardianCatalogProviders names actor providers whose route to the
	// first-party Guardian catalog the host vouches for (Rust #70352
	// ModelProviderCapabilities::trusted_guardian_catalog). This is host-only:
	// provider configuration can neither set nor clear it.
	TrustedGuardianCatalogProviders map[string]bool
	Account                         *auth.AccountManager
	AccountOAuthOptions             *auth.OAuthOptions
	// UsageAccounting is the embedding host's accounting for completed model
	// responses (Rust AgentRuntimeServices::Host usage_accounting, #61958).
	// Nil keeps the native rollout budget.
	// ChildThreadIDGenerator lets the host allocate a local child agent's thread
	// ID from its parent's ID before the spawn edge is saved (Rust #65359
	// ThreadManager::with_child_thread_id_generator). Nil, an empty parent, or an
	// empty result keeps the regular thread ID generator.
	ChildThreadIDGenerator func(parentThreadID string) string
	// ServiceTier is the host-owned session tier provider; nil uses native controller state.
	ServiceTier AgentServiceTier
	// ServiceTierTimeout bounds each host read or acceptance wait (default 10s).
	ServiceTierTimeout time.Duration
	UsageAccounting    UsageAccounting
	Hooks              *HookRegistry
	HooksDiscovery     *HookDiscoveryService
	HookRunner         *HookRunner
	Skills             *SkillsService
	// SkillInvocationContributors are extension contributors that may require
	// host-owned skills; any one of them disables skip_host_skill_discovery
	// (Rust #40631).
	SkillInvocationContributors []SkillInvocationContributor
	// DisabledExecutorSkillPaths is caller-owned per-environment disablement for
	// executor skill catalogs (Rust ExecutorSkillProvider::with_disabled_skill_paths,
	// #46015). Paths identify SKILL.md documents in their executor's filesystem;
	// other executors are unaffected. Every discovered skill stays enabled by default.
	DisabledExecutorSkillPaths map[string][]string
	Plugins                    *plugin.PluginService
	// PluginCatalogProvider supplies the cloud plugin catalog refreshed at each
	// regular turn (Rust #46572). Nil leaves the existing catalog untouched.
	PluginCatalogProvider any
	Models                *model.ModelService
	Permissions           *sandbox.PermissionProfileService
	Collaboration         *CollaborationModeService
	MCP                   *mcp.MCPService
	Features              *features.FeatureService
	Apps                  *apps.AppService
	Turns                 *turn.TurnService
	SteerMailbox          *turn.SteerMailbox
	ThreadStatus          *ThreadStatusManager
	Agent                 model.AgentRunner
	GuardianReviewer      GuardianReviewer
	CompactRunner         compact.RemoteRunner
	ToolRouter            *tool.Router
	TurnRuntime           *turn.Runtime
	Reviews               *review.Service
	Misc                  *MiscService
	CommandExec           *CommandExecService
	Processes             *ProcessService
	ServerRequests        *ServerRequestBroker
	AccountHTTP           chatgptapi.HTTPDoer
	HTTPClient            model.HTTPDoer
	SpawnGraph            agent.Store
	// AgentSessionReader supplies host-owned V2 agent membership for environment
	// context. Nil keeps controller ownership backed by SpawnGraph.
	AgentSessionReader AgentSessionReader
	// RequiredCyberAccessPrograms mirrors Rust #59754's host-installed thread
	// requirement: every model request for the thread must send one of the
	// returned programs. Nil leaves threads unconstrained.
	RequiredCyberAccessPrograms func(threadID string) []string
	// AgentTurnOutcomeReporter receives every terminal turn result (Rust #59725).
	AgentTurnOutcomeReporter AgentTurnOutcomeReporter
	Analytics                telemetry.TurnEventSink
	SkillsMetrics            SkillsMetricSink
	SkillInjectionMetrics    telemetry.CounterDurationSink
	TurnMetrics              telemetry.TurnMetricSink
	// VoiceMetrics receives the voice session lifecycle counters. The Go port
	// reports product counters from the app-server, which owns the session.
	VoiceMetrics          telemetry.CounterDurationSink
	AnalyticsRPCTransport telemetry.AppServerRPCTransport
	BrowserOpen           func(string) error
	CustomSkills          *skillprovider.Registry
	// CloudSkills replaces MCP resource discovery for cloud (orchestrator)
	// skills when the host started with a frozen snapshot (Rust #55631).
	CloudSkills             skillprovider.Provider
	UnifiedExec             *tool.UnifiedExecManager
	CodeModeProvider        tool.CodeModeRemoteProvider
	DisableCodeModeFallback bool
	// AllowPersistentDynamicToolUpdates is the host opt-in that lets a persistent
	// thread replace its dynamic-tool catalog between model steps while keeping
	// the replacement durable (Rust #57553
	// `Config::allow_persistent_dynamic_tool_updates`). Hosts that cannot restore
	// the catalog on resume must leave it false.
	AllowPersistentDynamicToolUpdates bool
	ManagedNetwork                    *network.PreparedProxyManagedNetwork
	ManagedNetworkRequirements        *config.NetworkRequirements
	DefaultCWD                        string
	// StartupCWD is the app-server's startup working directory (Rust
	// Config.cwd): the process cwd or the `--cd` override. Provider setup
	// resolves credential paths and project config against it.
	StartupCWD string
	// EmbeddedNetworkPolicy is the policy owner supplied by an in-process
	// embedder. When set, the router publishes into the same effective/local
	// controllers and its transports observe the embedder's reloads (Rust
	// `ConfigManager::with_embedded_network_policy`).
	EmbeddedNetworkPolicy        *config.EmbeddedNetworkPolicy
	LocalEnvironmentEnabled      *bool
	WorkspaceCodexPluginsEnabled *bool
	WaitForEnvironmentToolConfig *tool.WaitForEnvironmentToolConfig
	ExternalAgentSessionImporter func(*config.ExternalAgentConfigImportParams) []config.ExternalAgentConfigImportTypeResult

	RemoteControlDisabledByRequirements bool

	// UserVerificationProvider installs the platform backend for the
	// experimental user-verification RPCs. NewDefaultRuntimeRouterWithOptions
	// always installs newUserVerificationPlatformProvider(), which reports
	// providerUnavailable on builds without a native backend (Rust resolves the
	// same seam through platform_provider). A nil field only survives a hand-built
	// RuntimeServices, where the service falls back to the platform provider.
	UserVerificationProvider UserVerificationProvider
}

func accountThreadUsageFromBackend(usage *chatgptapi.ThreadUsage) *auth.ThreadUsage {
	if usage == nil {
		return nil
	}
	groups := make([]auth.ThreadUsageBreakdownGroup, 0, len(usage.Groups))
	for _, group := range usage.Groups {
		groups = append(groups, auth.ThreadUsageBreakdownGroup{
			Model:                       cloneStringPtrAppserver(group.Model),
			ReasoningEffort:             cloneStringPtrAppserver(group.ReasoningEffort),
			Speed:                       cloneStringPtrAppserver(group.Speed),
			EstimatedUsageCreditsMicros: group.EstimatedUsageCreditsMicros,
			NetNewInputTokens:           cloneInt64PtrAppserver(group.NetNewInputTokens),
			CachedInputTokens:           cloneInt64PtrAppserver(group.CachedInputTokens),
			InputTokens:                 cloneInt64PtrAppserver(group.InputTokens),
			OutputTokens:                cloneInt64PtrAppserver(group.OutputTokens),
			TotalTokens:                 cloneInt64PtrAppserver(group.TotalTokens),
		})
	}
	return &auth.ThreadUsage{
		ThreadID:                    usage.ThreadID,
		EstimatedUsageCreditsMicros: usage.EstimatedUsageCreditsMicros,
		EstimatedUsageUSDMicros:     cloneInt64PtrAppserver(usage.EstimatedUsageUSDMicros),
		NativeUsageUSDMicros:        cloneInt64PtrAppserver(usage.NativeUsageUSDMicros),
		Groups:                      groups,
	}
}

func guardianTurnStart(params *turn.TurnStartParams) bool {
	if params == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(params.Originator), "guardian") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(params.ResponsesAPIMetadata["x-openai-subagent"]), "guardian")
}

// guardianReviewTurn mirrors Rust is_basic_session_source for #41072: the turn
// parameters may carry the Guardian marker, and every turn of an established
// Guardian review thread inherits the recorded session source.
func (r *RuntimeRouter) guardianReviewTurn(threadID string, params *turn.TurnStartParams) bool {
	if guardianTurnStart(params) {
		return true
	}
	record := r.runtimeRecordForThread(threadID)
	return record != nil && guardianReviewerSessionSource(record.Metadata.Source)
}

func (r *RuntimeRouter) configureEnvironmentHTTPPolicy() {
	if r == nil || r.services.Environment == nil || r.services.Config == nil {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return
	}
	cfg := config.NewConfigFromRead(read)
	client, _ := r.httpClientForConfig(cfg).(*http.Client)
	r.services.Environment.SetHTTPClient(client)
}

// SkillsMetricSink carries the shared skills catalog and deferred-tool metrics.
// The background shadow ranking experiment that originally introduced this
// sink was removed with Rust #63993.
type SkillsMetricSink interface {
	Counter(name string, inc int, tags map[string]string)
	Histogram(name string, value int, tags map[string]string)
	// HistogramWithBounds records a histogram observation with explicit bucket
	// boundaries (Rust ExtensionMetrics::histogram_with_boundaries).
	HistogramWithBounds(name string, value int, boundaries []float64, tags map[string]string)
	RecordDuration(name string, duration time.Duration, tags map[string]string)
}

type RemoteControlStartupMode string

const (
	RemoteControlStartupResolvePersisted  RemoteControlStartupMode = "resolvePersisted"
	RemoteControlStartupDisabledEphemeral RemoteControlStartupMode = "disabledEphemeral"
	RemoteControlStartupEnabledEphemeral  RemoteControlStartupMode = "enabledEphemeral"
)

type RuntimeRouterOptions struct {
	RemoteControlStartupMode            RemoteControlStartupMode
	Requirements                        *config.ConfigRequirements
	RemoteControlDisabledByRequirements bool
	AnalyticsDefaultEnabled             bool
	RemoteControlURL                    string
	RemoteControlInstallationID         string
	RemoteControlEnrollmentStore        *remotecontrol.EnrollmentStore
	RemoteControlAuthLoader             remotecontrol.RemoteControlAuthLoader
	RemoteControlAuthRecovery           remotecontrol.RemoteControlAuthRecovery
	RemoteControlServerAPIOptions       *remotecontrol.ServerAPIOptions
	RemoteControlAppServerClientName    *string
	RemoteControlBackendEnabled         bool
	CodeModeHostURL                     string
	CodeModeHostHTTPClient              *http.Client
	CodeModeHostEnabled                 bool
	CodeModeHostProgram                 string
	DisableCodeModeInProcessFallback    bool
	FeatureEnablement                   map[string]bool
	// StartupCWD is the app-server's startup working directory (Rust
	// Config.cwd); empty means the process working directory.
	StartupCWD string
	// EmbeddedNetworkPolicy is the in-process embedder's policy owner. The
	// router reuses its controllers instead of creating private ones (Rust
	// `ConfigManager::with_embedded_network_policy`).
	EmbeddedNetworkPolicy *config.EmbeddedNetworkPolicy
	// EnvironmentProviderSnapshot pre-registers the executors configured in
	// environments.toml (or the CODEX_EXEC_SERVER_URL fallback), mirroring Rust
	// EnvironmentManager::from_codex_home.
	EnvironmentProviderSnapshot *execserver.EnvironmentProviderSnapshot
	StateRuntime                *state.StateRuntime
	// ConfiguredLogDir is the explicitly configured `log_dir` that receives
	// logs_2.sqlite. Empty keeps logs beside the other runtime databases
	// (Rust #55978 `Config::configured_log_dir`).
	ConfiguredLogDir                    string
	DBCorruptionMetrics                 *state.TaskMetrics
	EnableLogDB                         bool
	logDBInstallation                   *state.LogDBInstallation
	closeStateRuntimeOnRouterClose      bool
	closeLogDBInstallationOnRouterClose bool
	// StateDBRecoveryNotice is the startup warning for runtime databases that
	// were backed up and rebuilt before the router existed, so it is collected
	// during startup and emitted once with the initialize response (#49701).
	StateDBRecoveryNotice *config.ConfigWarningNotification
	// CloudSkillProvider is the native cloud skill source loaded from
	// --cloud-skills-snapshot (Rust #55631). Nil keeps MCP-backed discovery.
	CloudSkillProvider skillprovider.Provider
	// AgentMCPMetadataRecipient is the host-selected MCP plugin registration
	// that receives private agent attribution in tool-call `_meta`
	// (Rust #58378). Per-thread overrides win; nil disables the injection.
	AgentMCPMetadataRecipient *mcp.AgentMCPMetadataRecipient
	// MCPToolRequestMetaHook is the host-scoped private MCP request metadata
	// hook installed for new threads. Per-thread overrides win.
	MCPToolRequestMetaHook *mcp.MCPToolRequestMetaHook
	// CloudConfigLoader is the managed-configuration loader the startup config
	// was resolved from. The router hands it to its ConfigService so every
	// config/read observes the latest config-server bundle and rewritten
	// managed files instead of the startup snapshot (Rust #57175
	// ConfigManager::current_managed_config_loader).
	CloudConfigLoader *config.CloudConfigLoader
	// TimeProvider is the host clock behind
	// features.current_time_reminder.clock_source = "external" (Rust #61382).
	// The app server no longer asks the client for the time, so an external
	// clock without a provider fails thread startup.
	TimeProvider runtimeutil.TimeProvider
	// MCPLaunchCwds carries process-local launch directories for shared stdio
	// MCP servers supplied on the app-server command line (Rust #61444).
	MCPLaunchCwds *config.MCPLaunchCwds
	// TrustedGuardianCatalogProviders is the host's opt-in list for actor
	// providers that route to the first-party Guardian catalog (Rust #70352).
	TrustedGuardianCatalogProviders map[string]bool
}

type RuntimeRouter struct {
	hostServiceTiers hostServiceTierState
	services         RuntimeServices
	// feedbackMu guards the host-provided feedback snapshot that every request
	// clones, mirroring Rust's per-request FeedbackSnapshot.
	feedbackMu            sync.Mutex
	metrics               *state.TaskMetrics
	config                *config.ConfigService
	stateDBRecoveryNotice *config.ConfigWarningNotification
	threads               *ThreadManager
	// idleLifecycle evicts unsubscribed, idle persistent v2 children after the
	// configured delay while keeping ephemeral children and running threads
	// resident (Rust #52081/#52034).
	idleLifecycle threadIdleLifecycle
	// subagentTurns tracks child turn attempts so each one reports one start and
	// at most one outcome (Rust #62567).
	subagentTurns subagentTurnAttemptTracker
	// agentTreeIDMu guards agentTreeIDs, the per-tree correlation id handed to
	// shutdown reports. The id is generated when a tree is first seen and shared
	// by every controller in it; it is never persisted, so a reload gets a new one
	// and the id never masquerades as a thread id (Rust #60190).
	agentTreeIDMu sync.Mutex
	agentTreeIDs  map[string]string
	// threadUnloadDelays holds runtime-only per-thread retention overrides
	// (Rust #55270). They are not persisted, so a cold resume uses the default.
	threadUnloadDelayMu sync.Mutex
	threadUnloadDelays  map[string]time.Duration
	// currentTimeReminderMu guards currentTimeReminderStates, the per-thread
	// current-time reminder bookkeeping (Rust SessionState::current_time_reminder).
	// The state is runtime-only, so a reload starts with no delivered reminder.
	currentTimeReminderMu     sync.Mutex
	currentTimeReminderStates map[string]*currentTimeReminderTurnState
	// timeProviderMu guards timeProvider, the host-supplied external clock.
	timeProviderMu sync.RWMutex
	timeProvider   runtimeutil.TimeProvider
	// mcpLaunchCwds holds the host's process-local stdio launch directories
	// (Rust #61444). The app server never writes them to shared configuration.
	mcpLaunchCwds *config.MCPLaunchCwds
	// pendingThreadProjectMu guards pendingThreadProjects, the thread/start
	// project assignment recorded before the thread has a state row
	// (Rust #63545 stage_pending_thread_metadata). Runtime-only: a reload
	// relies on the persisted row.
	pendingThreadProjectMu sync.Mutex
	pendingThreadProjects  map[string]string
	// dynamicToolsWritePendingMu guards dynamicToolsWritePending, the
	// per-thread flag that forces the next catalog replacement to write thread
	// history after a failed flush (Rust #69320
	// SessionState::dynamic_tools_write_pending). Runtime-only: a reload starts
	// from the persisted catalog.
	dynamicToolsWritePendingMu sync.Mutex
	dynamicToolsWritePending   map[string]bool
	// audioStateMu guards audioDurations, the runtime-only measured-duration
	// cache for uploaded audio (Rust #59268 SessionState::file_audio_durations).
	audioStateMu   sync.Mutex
	audioDurations map[string]*audiofiles.Durations
	// threadModelsMu guards startupModelsKey and threadModels, the per-provider
	// catalogs thread lookups resolve through (Rust #61421
	// ThreadModelCatalog::for_config). startupModelsKey names the catalog behind
	// services.Models so matching threads reuse it.
	threadModelsMu   sync.Mutex
	startupModelsKey string
	threadModels     map[string]model.ModelsManager
	// guardianV3Host owns the per-root Guardian routing workers (Rust
	// guardian-v3 host.rs). It is nil until the runtime installs the host.
	guardianV3Host *GuardianV3Host
	// guardianV3Sampler, when set, replaces the model-backed routing sampler
	// (tests and embedders).
	guardianV3Sampler GuardianRoutingSampler
	// guardianModels holds the catalog belonging to the host-selected Guardian
	// provider (Rust #62588 shared Guardian catalog). It never reuses the
	// actor's cache, so provider catalogs cannot leak between the routes.
	guardianModelsMu sync.Mutex
	guardianModels   map[string]model.ModelsManager
	// guardianCatalogRetryInFlight keeps the catalog initialization retry
	// single-flight (Rust #62627 retry_catalog_initialization_in_background).
	guardianCatalogRetryMu       sync.Mutex
	guardianCatalogRetryInFlight bool
	// externalImportOriginatorMu guards the originator of the client that
	// requested the in-flight external-agent import. The completion runs on a
	// background goroutine, so the request connection's client info is captured
	// when the RPC is accepted (Rust #61421 imports under the destination
	// provider and originator's catalog).
	externalImportOriginatorMu sync.Mutex
	externalImportOriginator   string
	// agentOutcomeWG tracks host outcome handoffs so Close waits for them
	// before services stop (Rust #59725).
	agentOutcomeWG sync.WaitGroup
	// serverReplayMu guards serverReplays, the background replay a thread resume
	// starts (Rust #62609). One replay may be outstanding per connection and a
	// newer resume replaces it.
	serverReplayMu  sync.Mutex
	serverReplayGen uint64
	serverReplays   map[string]*serverRequestReplay
	servicesMu      sync.Mutex
	// turnFinishHook observes the window between a finished sampling step and
	// closing steer admission (Rust #58877). Tests use it to submit a steer that
	// races turn completion; production leaves it nil.
	turnFinishHook func(threadID string, turnID string)
	// realtimeTranscriptAppendHook fails one transcript append so tests can
	// exercise the uncertain-write retry and its recovery escalation
	// (Rust #62288 retries the same input). Production leaves it nil.
	realtimeTranscriptAppendHook func(threadID string, itemID string) error
	// turnLifecycleMu guards the host lifecycle contributors that observe
	// completed turn items. The embedded app-server registers extensions here;
	// calls run after the lock is released.
	turnLifecycleMu           sync.RWMutex
	turnLifecycleContributors []TurnLifecycleContributor
	turnStartContributors     []TurnStartContributor
	// samplingCOTMu guards samplingCOTRemoved, the reasoning-removal report of
	// the latest completed sampling request per live thread (Rust #62883
	// SessionState::last_sampling_cot_removed). The value is runtime-only, so a
	// resumed thread starts without one.
	samplingCOTMu      sync.Mutex
	samplingCOTRemoved map[string]bool
	// feedbackUploads bounds concurrent feedback uploads to Rust #42096's three
	// permits. A permit stays held until the upload itself finishes, not until the
	// RPC waiter is cancelled.
	feedbackUploads chan struct{}
	// userVerificationWorkMu guards userVerificationWork, Rust #43568's single
	// native worker slot. The worker goroutine releases it, so an operation that
	// timed out keeps the slot busy until the provider actually returns.
	userVerificationWorkMu sync.Mutex
	userVerificationWork   bool
	mu                     sync.RWMutex
	configWarningsMu       sync.Mutex
	logDBWriteWarningOnce  sync.Once
	// registeredCoreRefresh coalesces the readiness-path registered Core
	// refresh so concurrent readiness calls refresh the packaged runtime once
	// (Rust windows_sandbox_processor registration_refresh OnceCell).
	registeredCoreRefresh sync.Once
	// turnClientMetadataMu guards turnClientMetadataDocs, the per-turn Responses
	// client-metadata documents kept so a spawn attributes its child to the turn
	// that requested it even after the parent advanced to a newer turn
	// (Rust #62072 reads the invoking turn's live TurnMetadataState).
	turnClientMetadataMu   sync.Mutex
	turnClientMetadataDocs map[string]map[string]string
	// strictAutoReviewMu guards strictAutoReviewTurns: turns whose permission
	// grants require automatic review. Such a turn cannot fall back to
	// conversation-scoped MCP approvals (Rust #66269 TurnGrants).
	strictAutoReviewMu    sync.Mutex
	strictAutoReviewTurns map[string]bool
	// itemStartedTimesMu guards itemStartedTimes, the start times published on
	// ItemStarted notifications so the matching ItemCompleted can report the
	// same startedAtMs (Rust #57172 turn timing state).
	itemStartedTimesMu sync.Mutex
	itemStartedTimes   map[string]int64
	// commandApprovalOwners keeps a proposal alive from its first approval
	// prompt until execution takes over. Interrupting a pending owner declines
	// it; interrupting an approved owner fails it (Rust #64349).
	commandApprovalOwners map[string]*commandApprovalOwner
	// commandApprovalPublicationMu seals and drains abandoned proposal writes
	// during shutdown. The per-turn history barrier below carries Rust #64368's
	// ordering requirement for ordinary interruption.
	commandApprovalPublicationMu     sync.Mutex
	commandApprovalPublicationCond   *sync.Cond
	commandApprovalPublicationWrites int
	commandApprovalPublicationClosed bool
	// commandApprovalHistoryMu carries the stronger ordering Rust #64368 and
	// #64960 require: a declined command's history write finishes before the
	// interrupted turn publishes TurnAborted. The publication counter above
	// only seals abandoned writes during shutdown.
	commandApprovalHistoryMu      sync.Mutex
	commandApprovalHistoryCond    *sync.Cond
	commandApprovalHistoryPending map[string]int
	// realtimeHistoryRecovery marks threads whose last realtime history write
	// could not be confirmed (Rust #62299); further frame writes fail closed
	// until the thread is reloaded and verified.
	realtimeHistoryRecovery map[string]bool
	// guardianPolicyWake replaces the default pending-work wake after a
	// Guardian policy refresh unblocks a thread (Rust #62585).
	guardianPolicyWake func(threadID string)
	// guardianPolicyParkedMu guards guardianPolicyParked, the idle threads
	// whose automatic wake the published Guardian policy refused. A later
	// permitting refresh retries them (Rust #62585 pending_work_wake).
	guardianPolicyParkedMu sync.Mutex
	guardianPolicyParked   map[string]struct{}
	// completedCommandItems remembers command items that already reported a
	// terminal status. A turn transition can complete an approval-opened item
	// before the tool result arrives, and the later result must not publish a
	// second item/completed (Rust #61841).
	completedCommandItems map[string]bool
	// emaState remembers enterprise MCP account grants a registration rejected,
	// shared by every thread this router serves (Rust McpConfig::ema_state,
	// #55859). It holds revision digests, never credentials.
	emaState *mcp.EMAState
	// agentWakeMu serializes the decision to drain queued agent mail and start
	// its automatic root turn. Without it, concurrent deliveries could both
	// observe an idle thread and race to consume the same queue.
	agentWakeMu       sync.Mutex
	agentWakeShutdown atomic.Bool
	// agentWakeStateMu guards agentWakeStopped, the in-memory "interrupted"
	// status an interrupted wake reservation installs. It is separate from
	// agentWakeMu because turn admission holds agentWakeMu while it starts the
	// turn that clears this state.
	agentWakeStateMu sync.Mutex
	agentWakeStopped map[string]bool
	// agentTurnFinishMu guards agentTurnFinishing, the interrupted turns whose
	// terminal notification has not been published yet (Rust #64680 keeps the
	// ActiveTurn slot occupied through TurnAborted). Agent mail that arrives in
	// that window must not start a wake turn before the client sees the abort.
	agentTurnFinishMu  sync.Mutex
	agentTurnFinishing map[string]string
	// agentWakeRetryMu guards agentWakeRetry, the threads whose automatic wake
	// turn admission refused while a workspace pause was active. Ending the
	// pause retries them (Rust #62537 admission_updates ->
	// maybe_start_turn_for_pending_work).
	agentWakeRetryMu       sync.Mutex
	agentWakeRetry         map[string]struct{}
	agentWakeRetryHookOnce bool
	// turnAdmissionMu makes turn admission observe the same settings snapshot
	// that a concurrent thread/settings/update commits. Automatic starts cannot
	// validate against one mode and then run after another settings write.
	turnAdmissionMu       sync.Mutex
	emittedConfigWarnings map[string]bool
	// guardianCatalogRefreshMu guards guardianCatalogRefreshes, the one shared
	// model-catalog refresh per parent thread (Rust #57789).
	guardianCatalogRefreshMu sync.Mutex
	guardianCatalogRefreshes map[string]*guardianCatalogRefreshAttempt
	// stepToolPlansMu guards stepToolPlans, the tool inputs a turn assembles
	// once and replays when a later sampling step switches models (Rust
	// #44242's built_tools plans every step from that step's captured model).
	// The store keeps the newest turn per thread, so it stays bounded by the
	// live threads without hooking the turn lifecycle.
	stepToolPlansMu     sync.Mutex
	stepToolPlans       map[string]rememberedTurnToolInputs
	sink                NotificationSink
	requests            ServerRequestSink
	turnsMu             *sync.Mutex
	active              map[string]*activeRuntimeTurn
	diffs               map[string]*runtimeutil.DiffTracker
	ephemeralMu         *sync.RWMutex
	ephemeralThreads    map[string]*session.Record
	subscriptionsMu     *sync.Mutex
	threadSubscriptions map[string]map[string]struct{}
	clientInfoMu        sync.RWMutex
	clientInfo          map[string]ClientInfo
	// closedConnections records transports that already reported closure, so a
	// request that outlived its connection cannot re-subscribe it after slow
	// startup (Rust #50380).
	closedConnections map[string]bool
	// deliveryPolicies is the one policy per connection that both the request
	// path and the outbound router consult, so a targeted startup message and a
	// later broadcast cannot disagree about the client's capabilities
	// (Rust #65738 DeliveryPolicy). A connection without a published policy has
	// not initialized yet and keeps the in-process broadcast behavior.
	deliveryPolicies     map[string]*connectionDeliveryPolicy
	diagnosticsGauges    *serverDiagnosticsGaugeRegistry
	requestAttestation   map[string]bool
	mcpOpenAIForm        map[string]bool
	mcpStandardFormInput map[string]bool
	userVerification     map[string]bool
	// mcpToolApprovalsMu guards mcpToolApprovals, the per-thread store of
	// session-remembered custom MCP tool approvals (Rust
	// session.tool_approvals).
	mcpToolApprovalsMu sync.Mutex
	mcpToolApprovals   map[string]map[mcp.MCPToolApprovalKey]bool
	// additionalContextMu guards additionalContext, the per-thread store that
	// deduplicates client additional context across turns (Rust
	// state::additional_context::AdditionalContextStore).
	additionalContextMu sync.Mutex
	additionalContext   map[string]map[string]storedAdditionalContext
	// additionalContextItemSeq numbers the response-item IDs assigned to
	// additional-context entries so compaction can recognize them (Rust #61390).
	additionalContextItemSeq atomic.Uint64
	// gatewayLoginMu guards gatewayLogin, the one in-flight caller-initiated
	// gateway sign-in and the connection that owns it (Rust #47207).
	gatewayLoginMu sync.Mutex
	gatewayLogin   *activeGatewayLogin
	authRevisionMu sync.Mutex
	authRevision   uint64
	// authOwnerRevision is the ownership half of Rust's AuthChangeState
	// (#43428): it advances only when the credential owner (auth mode or the
	// ChatGPT user/workspace pair) changes, unlike authRevision which advances
	// on any refresh-relevant credential change.
	authOwnerRevision uint64
	authChangeTracker *auth.AuthChangeTracker
	authChanged       chan struct{}
	// forcedChatGPTWorkspaces is the last effective workspace policy observed by
	// the runtime. A change fences pending auth reloads that validated
	// credentials against the previous policy (Rust #59491).
	forcedChatGPTWorkspacesMu   sync.Mutex
	forcedChatGPTWorkspacesSeen bool
	forcedChatGPTWorkspaces     []string
	// modelCatalogAuthRevision records the authRevision the model catalog was
	// last reconciled at. Rust #54169: a successful login or logout invalidates
	// the catalog ("Invalidate the catalog after successful login and logout,
	// then reload the effective configuration on the next model list or
	// background refresh"), so the revision marks a reconciliation still owed.
	// Guarded by authRevisionMu.
	modelCatalogAuthRevision uint64
	// modelCatalogInvalidated marks a provider configuration change (for
	// example account/gcp/setup) that requires the next model/list to reload the
	// catalog even though the account itself did not change. Guarded by
	// authRevisionMu.
	modelCatalogInvalidated bool
	// startupModelProviderRoute is the provider route the app server retained
	// when it started. model/list and background catalog refreshes must keep
	// validating it against current managed requirements (Rust #46917).
	startupModelProviderRoute          threadModelProviderRoute
	startupModelProviderRouteSet       bool
	startupModelProviderRouteAttempted bool
	// startupModelCatalogJSON is true when the startup configuration supplied
	// model_catalog_json (Rust #70171: CatalogRequestProcessor holds the
	// startup Config and reloads the local catalog on connection initialize).
	startupModelCatalogJSON bool
	// allowedSymlinkedCodexHome is the startup-only macOS Seatbelt opt-out
	// resolved from the execution host's top-level user config (Rust #42716).
	allowedSymlinkedCodexHome string
	// workspaceRouting caches workspace routing discovery for account/read
	// (Rust AccountRequestProcessor::workspace_routing).
	workspaceRoutingOnce sync.Once
	workspaceRouting     *workspaceRoutingState
	// modelsRefreshWorker refreshes the online catalog in the background
	// (Rust #40498's ModelsRefreshWorker).
	modelsRefreshWorker *modelsRefreshWorker
	// modelListWatch tracks a started model/list/changed watcher (Rust #70618
	// ModelCatalog::list_watcher). Runtime-only: a server restart starts a new
	// watch after the first client model/list.
	modelListWatchMu sync.Mutex
	modelListWatch   *modelListWatchHandle
	// turnContexts holds each thread's most recent turn-context payload. Rust
	// keeps the same value in session state (`PreviousTurnSettings`) and seeds it
	// from rollout reconstruction on resume, so a previous-model compaction can
	// compare the thread's last turn against the current one (#46324).
	turnContextMu sync.Mutex
	turnContexts  map[string]json.RawMessage
	// turnCosts tracks completed response IDs per running turn and emits the
	// settled ChatGPT cost metric through TurnMetrics (Rust #41944).
	turnCostMu    sync.Mutex
	turnCosts     *turnCostTracker
	turnCostQuery func(context.Context, string, []string) ([]chatgptapi.ChatgptThreadTurnCosts, error)
	// otelProvider is the process OTEL provider built from config at startup.
	// It forwards the task metrics, the exported log records, and the request
	// spans, and is shut down with the router.
	otelProviderMu sync.RWMutex
	otelProvider   *telemetry.OtelProvider
	// otelReloadStop ends the account-change provider reloader at close.
	otelReloadMu   sync.Mutex
	otelReloadStop chan struct{}
	// otelReloadWake coalesces auth changes without losing a change that races
	// reloader startup.
	otelReloadWake chan struct{}
	// requestTransport is the transport name the request span reports; the
	// stdio, unix-socket, and websocket servers install their own name and an
	// in-process router keeps the "in-process" default.
	requestTransport string
	// requestSpans holds the open request span per (connection, request) while a
	// request is being dispatched, the way Rust's OutgoingMessageSender keeps a
	// RequestContext per request id. The turn start copies its W3C trace context
	// into the turn so the model request continues the caller's trace.
	requestSpansMu sync.Mutex
	requestSpans   map[requestSpanKey]*telemetry.Span
	// mcpCallSpans holds the `mcp.tools.call` span of every in-flight MCP tool
	// call, keyed by thread, turn, and call id.
	mcpCallSpansMu sync.Mutex
	mcpCallSpans   map[mcpToolCallSpanKey]*telemetry.Span
	// threadSessionSpans holds the thread-lifetime `session_loop` span of every
	// live session, keyed by thread id. Rust opens it around the session's
	// submission loop (session/mod.rs), so every turn's spans nest under it.
	threadSessionSpansMu sync.Mutex
	threadSessionSpans   map[string]*telemetry.Span
	// shellSnapshots holds each live session's shell-snapshot builder (Rust
	// keeps one ShellSnapshot per session and drops it with the session).
	shellSnapshotsMu sync.Mutex
	shellSnapshots   map[string]*tool.SnapshotBuilder
	// shellSnapshotV2Prewarmed records threads whose v2 executor prewarm
	// already started (Rust keeps one prewarm handle per session).
	shellSnapshotV2Prewarmed map[string]struct{}
	mcpEventStreams          *mcpEventStreamManager
	startupPrewarmMu         sync.Mutex
	startupPrewarms          map[string]*startupPrewarmState
	mcpRuntimes              *mcpRuntimeCoordinator
	mcpConfigManaged         atomic.Bool
	// mcpConfigMu guards mcpAppliedRuntimeConfig, the process-wide runtime MCP
	// configuration that was last published. A failed refresh republishes it
	// with enterprise MCP disabled (Rust #49260 fail-closed reload).
	mcpConfigMu             sync.Mutex
	mcpAppliedRuntimeConfig *mcp.RuntimeConfig
	// mcpEnterpriseAdmission records the enterprise (EMA) MCP authority the
	// runtime last admitted, so a refresh can tell whether the current
	// configuration still supplies the same trusted profile and registration
	// (Rust #49260): enterprise authority is never granted to a registration the
	// running sessions were not admitted with.
	mcpEnterpriseAdmission mcpEnterpriseAdmission
	loginRuntimeMu         sync.Mutex
	loginRuntimeCancels    map[string]context.CancelFunc
	loginRuntimePauses     map[string]*TurnAdmissionPause
	approvalSessionsMu     sync.RWMutex
	commandApprovals       map[string]map[string]struct{}
	fileApprovals          map[string]struct{}
	// permissionGrants holds request_permissions responses by thread,
	// environment, and turn/session scope. Later shell and file operations merge
	// these grants without asking the model to repeat the profile (Rust #41928).
	permissionGrantsMu    sync.Mutex
	permissionGrants      map[string]*permissionGrantState
	serverRequestGuardsMu sync.Mutex
	serverRequestGuards   map[string]*ThreadStatusActiveGuard
	executedToolCallsMu   sync.Mutex
	executedToolCalls     map[string]*turn.ExecutedToolCallRecorder
	// helperDaybreak keeps each native helper's spawn-time Daybreak intent, the
	// Go analogue of Rust's thread extension data (Rust #60749).
	helperDaybreakMu sync.Mutex
	helperDaybreak   map[string]helperDaybreakIntent
	// invocationRegistries holds the live V2 tool-call registry of each thread
	// (Rust #57586 HostToolInvocationLookup). Host child creation looks a call up
	// here before preparing or starting a reserved child.
	invocationRegistriesMu   sync.Mutex
	invocationRegistries     map[string]*agent.InvocationRegistry
	newContextWindowMu       sync.Mutex
	newContextWindowReq      map[string]bool
	contextWindowMu          sync.Mutex
	contextWindowIDs         map[string]string
	firstContextWindowIDs    map[string]string
	previousContextWindowIDs map[string]string
	windowNumbers            map[string]uint64
	// threadSampleCancels tracks in-flight thread/sample requests by connection
	// and JSON-RPC request id so thread/sample/cancel can stop only that sample.
	threadSampleMu      sync.Mutex
	threadSampleCancels map[string]context.CancelFunc
	// threadSearchCancels tracks in-flight thread searches by connection,
	// search family and JSON-RPC request id so thread/search/cancel and
	// thread/search/stream/cancel stop only the matching search (Rust #62132).
	threadSearchMu      sync.Mutex
	threadSearchCancels map[string]context.CancelFunc
	// restoredWindows records the threads whose persisted window state was
	// already loaded from their record (Rust restores the compacted item's
	// window_number/window_ids when a thread resumes).
	restoredWindows map[string]bool
	// clockFailures records the last reported nonfatal clock failure per thread
	// (Rust's session-level `last_clock_failure`, #46006).
	clockFailuresMu    sync.Mutex
	clockFailures      map[string]clockFailureKey
	codeModeRuntimesMu sync.Mutex
	codeModeRuntimes   map[string]*tool.CodeModeRuntime
	// agentMCPMetadataMu guards the thread-selected private MCP attribution
	// recipient (Rust #58378 thread extension data). The default from router
	// options applies when a thread installed none.
	agentMCPMetadataMu         sync.Mutex
	agentMCPMetadataDefault    *mcp.AgentMCPMetadataRecipient
	agentMCPMetadataRecipients map[string]*mcp.AgentMCPMetadataRecipient
	mcpToolRequestMetaMu       sync.Mutex
	mcpToolRequestMetaDefault  *mcp.MCPToolRequestMetaHook
	mcpToolRequestMetaHooks    map[string]*mcp.MCPToolRequestMetaHook
	pendingGoalMu              sync.Mutex
	pendingGoalByConn          map[string][]*Notification
	deferredGoalMode           atomic.Bool
	toolItemReviews            map[string]toolItemReviewSummary
	skillMCPPromptMu           sync.Mutex
	skillMCPPrompted           map[string]struct{}
	orchestratorSkillMu        sync.Mutex
	orchestratorSkills         map[string]*runtimeOrchestratorSkillCatalog
	orchestratorWarned         map[string]bool
	// cloudCatalogs tracks per-thread cloud plugin and skill catalog refresh
	// cooldowns plus the successful discovery a turn can reuse across model
	// steps (Rust #55957/#55968). Its zero value is ready to use.
	cloudCatalogs cloudCatalogRefreshStore
	// catalogMetricsSeen remembers the last published skill and plugin catalog
	// signature per thread so reused discovery is not measured twice
	// (Rust #56530).
	catalogMetricsMu   sync.Mutex
	catalogMetricsSeen map[string]string
	skillWarningsMu    sync.Mutex
	skillWarnings      map[string]map[string]struct{}
	selectedSkillMu    sync.Mutex
	selectedSkills     map[string]map[string]*runtimeSelectedSkillCatalog
	// emptyRemoteSkillWatchMu guards the persistent fs/watchMissing
	// observations registered for empty remote selected skill roots
	// (Rust #57598). A watch is tied to one selected catalog generation so a
	// stale notification cannot drop a newer discovery.
	emptyRemoteSkillWatchMu     sync.Mutex
	emptyRemoteSkillWatches     map[string]*runtimeEmptyRemoteSkillWatch
	emptyRemoteSkillWatchCtx    context.Context
	emptyRemoteSkillWatchCancel context.CancelFunc
	skillTurnMetricsMu          sync.Mutex
	skillTurnMetrics            map[string]*skillTurnMetrics
	unifiedExecPersistMu        sync.Mutex
	unifiedExecPendingMu        sync.Mutex
	unifiedExecPending          map[string][]session.Item
	unifiedExecAnalyticsMu      sync.Mutex
	unifiedExecAnalytics        map[string]unifiedExecAnalyticsContext
	// toolItemModelContexts carries the invoking model context of a tool item
	// from its start notification to its completion event (Rust #45445: the
	// analytics reducer stores it with the item's start timestamp and keeps the
	// first context when a repeated start notification arrives).
	toolItemModelContextsMu sync.Mutex
	toolItemModelContexts   map[string]modelInvocationContext
	// sampledToolCalls records, per (thread, turn), the tool calls the model
	// emitted in a sampled response (Rust #45535's `response_ids_by_call_id`,
	// bounded like MAX_TOOL_RESPONSE_ENTRIES). The map is the exact call-ID
	// evidence a tool event is classified with.
	sampledToolCallsMu sync.Mutex
	sampledToolCalls   map[string]map[string]string
	// finalAnswerModeration records, per (thread, turn), the moderation metadata
	// the model stream reported for the turn (#59842). The completed answer item
	// carries it, so clients read the verdict off the answer it judged.
	finalAnswerModerationMu sync.Mutex
	finalAnswerModeration   map[string]any
	// codeModeChildCalls records, per (thread, turn), the child calls a Code Mode
	// cell dispatched with the cell they belong to (Rust #45535's
	// `cell_ids_by_child_call_id`).
	codeModeChildCalls map[string]map[string]string
	// codeModeCells records, per thread, the cells the code mode started with the
	// call that created them and the response it came from (Rust #36729's
	// `code_mode_cells`).
	codeModeCells map[string]map[string]codeModeCellState
	// pendingToolEvents holds correlated tool events per (thread, turn) until a
	// later sampled response is known, so they can name the subsequent response
	// (Rust #36729's `pending_tool_events`).
	pendingToolEvents map[string][]pendingToolEvent
	// retainedAnalyticsTurns orders the (thread, turn) pairs whose analytics
	// evidence the router still retains, mirroring the MAX_PENDING_TURNS
	// ordering of Rust's analytics reducer (#55847).
	retainedAnalyticsTurnsMu sync.Mutex
	retainedAnalyticsTurns   []string
	analyticsTurnKnown       map[string]struct{}
	// analyticsTurnTriggers retains the trigger that started each turn so tool,
	// artifact, skill, app and hook events still report it after the turn ended
	// (Rust keeps the same value on its per-turn analytics metadata).
	analyticsTurnTriggers map[string]*string
	// pendingMCPElicitations queues MCP call classifications (auth_or_link,
	// approval) before the items they belong to complete (Rust #45649).
	mcpElicitationsMu      sync.Mutex
	pendingMCPElicitations []pendingMCPElicitation
	// connectorSelections holds each thread's session state, whose connector
	// selection records the connectors its input named explicitly (Rust
	// `SessionState::merge_connector_selection`).
	connectorSelectionMu sync.Mutex
	connectorSelections  map[string]*state.SessionState
	// appUsedEmittedKeys deduplicates app-use events per turn and connector
	// (Rust's `app_used_emitted_keys`).
	appUsedMu          sync.Mutex
	appUsedEmittedKeys map[string]bool
	// pluginUsedEmittedKeys deduplicates plugin-use events per turn and plugin
	// (Rust's `should_enqueue_plugin_used`).
	pluginUsedMu            sync.Mutex
	pluginUsedEmittedKeys   map[string]bool
	networkApproval         *networkApprovalService
	execPolicySaved         *execPolicySavedState
	managedNetworkReloadMu  sync.Mutex
	startupErr              error
	managedNetworkReload    *managedNetworkReloadWatcher
	managedNetworksMu       sync.Mutex
	managedNetworks         map[string]*network.PreparedProxyManagedNetwork
	managedNetworkInputs    map[string]managedNetworkReloadInput
	goalAccountingMu        sync.Mutex
	goalAccountingTurns     map[string]stateGoalTurnSnapshot
	goalTurnUsage           map[string]model.AgentUsage
	execFailureTurns        map[string]goalExecutionFailureState
	emptyResponseTurns      map[string]goalEmptyResponseState
	goalInterruptedTurns    map[string]bool
	descendantTokenUsage    map[string]int64
	lastAccountedDescendant map[string]int64
	goalProgressMu          sync.Mutex
	goalIdleMu              sync.Mutex
	goalIdleGoalID          string
	goalIdleLastAccounted   time.Time
	goalStateMu             sync.Mutex
	// goalLineage carries the trusted root and previous parent turn across
	// automatic goal continuations (#41562). External input, goal edits or a
	// clear drop it so a later continuation cannot inherit stale attribution.
	goalLineageMu         sync.Mutex
	goalLineage           map[string]goalTurnLineage
	externalSessionSyncMu sync.Mutex
	memoryStartupMu       sync.Mutex
	memoryStartupClosing  bool
	memoryStartupCtx      context.Context
	memoryStartupCancel   context.CancelFunc
	memoryStartupWG       sync.WaitGroup
	// remoteControlOpsCtx bounds network-bound remote-control RPCs. The stdio
	// transport cancels it before draining in-flight requests (Rust #42668).
	remoteControlOpsCtx    context.Context
	remoteControlOpsCancel context.CancelFunc
	realtimeOpsMu          sync.Mutex
	realtimeOpsClosing     bool
	realtimeOpsCtx         context.Context
	realtimeOpsCancel      context.CancelFunc
	realtimeOpsWG          sync.WaitGroup
	realtimeOpsQueues      map[string]chan func(context.Context)
	realtimeEventMu        sync.Mutex
	realtimeEventLocks     map[string]*sync.Mutex
	// voiceDurationRecorded deduplicates the voice session duration metric by
	// session start time, which is recorded once per completed session.
	voiceDurationRecorded map[string]time.Time
	// voiceFailureThreads marks sessions that already recorded their bounded
	// failure metric (Rust #52756), so the terminal duration outcome can carry
	// `failure` and repeated errors do not double-count.
	voiceFailureThreads map[string]bool
	// voiceRetiredHandoffs marks threads whose current voice session had a
	// misalignment policy violation. Handoffs still arriving from that session
	// must not start a turn (Rust #43581); a new session clears the gate so it
	// starts fresh.
	voiceRetiredHandoffs map[string]bool
	// voiceSessionWindows retains the active and recent closed realtime sessions
	// per thread so delayed compaction analytics can resolve their start time.
	voiceSessionWindows map[string][]voiceSessionWindow
	// voiceTurnSessions attributes each active turn to the realtime voice session
	// that started or steered it (Rust #46058). An entry is written at turn start
	// and removed when the turn finishes, so attribution never leaks into later
	// text turns.
	voiceTurnSessions map[string]string
	// voiceHandoffQueue holds voice-session ids captured when a realtime handoff
	// was requested while no turn was active, so the turn the handoff starts is
	// still attributed after the session closed.
	voiceHandoffQueue map[string][]string
	// voiceActiveSessions holds the realtime voice session currently open for a
	// thread, and voiceActiveTurns the turn that thread is running. Both mirror
	// the Rust reducer's thread-level attribution state (Rust #46058).
	voiceActiveSessions map[string]string
	voiceActiveTurns    map[string]string
	// voiceTurnOrder bounds voiceTurnSessions the way Rust bounds its retained
	// turn states, so a long session cannot grow the map without limit.
	voiceTurnOrder        []string
	internalMemoryThreads sync.Map
	// internalHost owns the host-side state for private internal sessions:
	// visibility markers, thread-ready contributors, and the per-session/thread
	// extension stores supplied to them (Rust #39994).
	internalHost    internalSessionHost
	sessionEndMu    sync.Mutex
	sessionEnded    map[string]struct{}
	agentRegistry   *agent.Registry
	agentRegistryMu sync.Mutex
	agentRegistries map[string]*agent.Registry
	// networkPolicy publishes the application network policy the app-server's
	// own transports enforce (Rust ConfigManager's NetworkPolicyController).
	networkPolicy   *network.NetworkPolicyController
	networkPolicyMu sync.Mutex
	// localNetworkPolicy publishes the policy composed from the home's own
	// application requirements, which authorizes the login and cloud-bootstrap
	// traffic that runs before the effective policy exists (Rust's second
	// `EmbeddedNetworkPolicy::local` controller).
	localNetworkPolicy   *network.NetworkPolicyController
	localNetworkPolicyMu sync.Mutex
	// messageBoards shares in-memory discussion-board state across every handle
	// of one agent tree (Rust `InMemoryMessageBoards`); SQLite boards share their
	// pool through agentboard's own per-path registry.
	messageBoards agentboard.InMemoryMessageBoards
	// messageBoardMCP owns one temporary tree-scoped HTTP MCP endpoint per
	// agent tree while the agent_message_board_mcp feature is enabled
	// (Rust #58973).
	messageBoardMCP agentboard.MessageBoardMCPDiscovery
	// messageBoardHandles keeps one live caller-bound handle per thread, so a
	// thread reuses its handle across turns and an unloaded thread releases the
	// tree's board state (Rust opens a handle with the thread runtime and drops
	// it when the runtime unloads).
	messageBoardHandles   map[string]agentboard.Board
	messageBoardHandlesMu sync.Mutex
	// imageGenerationRequestIDs holds nested ImageGen request ids observed for
	// calls until their analytics event is emitted. They are deliberately kept
	// out of item data and rollout records (Rust #47327 `#[serde(skip)]`).
	imageGenerationRequestIDsMu sync.Mutex
	imageGenerationRequestIDs   map[string]string
	// preparedUserContent caches the image-prepared structured user message for
	// a turn so the live event, session item and model request all carry the
	// same uploaded file IDs (#46258).
	preparedUserContentMu sync.Mutex
	preparedUserContent   map[string][]map[string]any
	agentActivityMu       sync.Mutex
	agentActivity         map[string]chan string
	// agentActivitySignals wakes host input-activity waits without consuming the
	// queued notifications (Rust InputQueue activity_tx, #58411). Each entry is
	// closed and replaced when the thread publishes agent activity.
	agentActivitySignals map[string]chan struct{}
	agentMessagesMu      sync.Mutex
	agentMessages        map[string][]any
	// inheritedExecPolicies holds host-transported managed command policies
	// installed for reserved child threads (Rust #58406
	// PreparedChildInheritance.exec_policy -> ExecPolicyManager::from_inherited).
	// Each entry is an independent copy owned by that thread.
	inheritedExecPolicyMu sync.Mutex
	inheritedExecPolicies map[string]*execpolicy.Policy
	nodeReplEvidenceMu    sync.Mutex
	nodeReplEvidence      map[string]*codexctx.NodeReplReviewEvidence
	// retainedContexts is the thread-owned retained evidence the Guardian review
	// prompt renders (Rust's session-owned `RetainedContext`). It is seeded from
	// the thread's newest compaction checkpoint and then kept current from the
	// thread's accepted user messages.
	retainedContextsMu sync.Mutex
	retainedContexts   map[string]*retainedctx.RetainedContext
	// guardianReviewHistory keeps the original conversation evidence in memory
	// after model-facing history is compacted. Rust's ContextManager owns the
	// same independent review transcript (#41879); the persisted checkpoint is
	// a separate concern (#42065).
	guardianReviewHistoryMu sync.Mutex
	guardianReviewHistory   map[string]*guardianReviewHistoryState
	// guardianUserMessageRevisions is the thread's host-owned user-message
	// revision (Rust #41660). Genuine user input and history resets advance it;
	// compaction and internal context injection leave it untouched, so a
	// retained Guardian authorization stays usable across a compaction but not
	// across new user instructions.
	guardianUserMessageRevisionMu sync.Mutex
	guardianUserMessageRevisions  map[string]uint64
	// guardianBlocking is the thread-owned approval-wait tracker the Guardian
	// reviewer enters and the turn lifecycle exports from (Rust's per-thread
	// ReviewBlocking, #55591).
	guardianBlockingOnce sync.Once
	guardianBlocking     *guardianReviewBlocking
	rolloutBudgetOnce    sync.Once
	rolloutBudgetConfig  *config.RolloutBudgetConfig
	// rolloutBudget is an explicit override used by hosts and tests. Production
	// routers resolve one budget per root thread so child agents draw from their
	// tree's account without sharing an unrelated conversation's allowance.
	rolloutBudget          *runtimeutil.Budget
	rolloutBudgetsMu       sync.Mutex
	rolloutBudgets         map[string]*runtimeutil.Budget
	rolloutBudgetRoots     map[string]string
	rolloutBudgetCharged   atomic.Bool
	rolloutBudgetExhausted atomic.Bool
	// hostBudgetExhausted records root threads whose host usage accounting
	// answered UsageAccountingExhausted, and turnBudgetExhausted records the
	// turns whose host answered UsageAccountingExhaustedForTurn (Rust
	// UsageAccountingDecision, #61958). Both are guarded by rolloutBudgetsMu.
	hostBudgetExhausted map[string]struct{}
	turnBudgetExhausted map[string]struct{}
	reasoningEffortMu   sync.Mutex
	reasoningEffortPins map[string]reasoningEffortPin
	closeOnce           sync.Once
	closeErr            error
	codexHomeScanCancel func()
	// daemonRecoverySink is the daemon-scoped slot a managed daemon shares
	// between the per-connection routers; nil for every other server, so an
	// unmanaged app-server never contributes or writes a recovery snapshot.
	daemonRecoverySink *DaemonRecoverySink
}

type unifiedExecAnalyticsContext struct {
	ConnectionID string
	RunConfig    *appTurnRunConfig
}

type runtimeOrchestratorSkillCatalog struct {
	once          sync.Once
	catalog       turn.OrchestratorSkillCatalog
	err           error
	resourceMu    sync.Mutex
	resources     map[string]string
	resourceBytes int
}

type runtimeSelectedSkillCatalog struct {
	once     sync.Once
	entries  []SkillsListEntry
	warnings []string
	// partial marks a catalog whose discovery failed, which Rust #56530
	// reports instead of a plain warning status.
	partial bool
	err     error
}

const runtimeSeedRolloutExtraKey = "runtime_seed_rollout"
const remoteControlExternalAuthRecoveryTimeout = 30 * time.Second

// rolloutBudgetForSession resolves the process-wide budget when no thread is
// known. It keeps the historical test hook: an explicitly assigned
// r.rolloutBudget wins over config-derived budgets.
func (r *RuntimeRouter) rolloutBudgetForSession() *runtimeutil.Budget {
	return r.rolloutBudgetForThread("")
}

// rolloutBudgetForThread returns the budget owned by threadID's rollout tree.
// Rust shares one native account across a root agent and its descendants
// (RolloutBudget::ThreadBudgetAccount::Native, #61582), so nested threads walk
// ParentThreadID up to their root and reuse that root's budget. Nil means the
// feature is disabled, the config is absent, or resolution failed.
func (r *RuntimeRouter) rolloutBudgetForThread(threadID string) *runtimeutil.Budget {
	if r == nil {
		return nil
	}
	r.rolloutBudgetOnce.Do(func() {
		if r.services.Config == nil {
			return
		}
		read, err := r.services.Config.Read(&config.ConfigReadParams{})
		if err != nil {
			return
		}
		resolved, err := config.NewConfigFromRead(read).RolloutBudgetConfig()
		if err != nil || resolved == nil {
			return
		}
		r.rolloutBudgetConfig = resolved
	})
	if r.rolloutBudget != nil {
		return r.rolloutBudget
	}
	if r.rolloutBudgetConfig == nil {
		return nil
	}
	rootID := r.rolloutBudgetRootThread(threadID)
	r.rolloutBudgetsMu.Lock()
	defer r.rolloutBudgetsMu.Unlock()
	if budget := r.rolloutBudgets[rootID]; budget != nil {
		return budget
	}
	if r.rolloutBudgets == nil {
		r.rolloutBudgets = map[string]*runtimeutil.Budget{}
	}
	resolved := r.rolloutBudgetConfig
	budget := runtimeutil.NewBudget()
	budget.Configure(runtimeutil.BudgetConfig{
		LimitBudget:               resolved.LimitBudget,
		Advisory:                  !resolved.EnforceLimit,
		PrefillTokenWeight:        resolved.PrefillTokenWeight,
		SamplingTokenWeight:       resolved.SamplingTokenWeight,
		ReminderAtRemainingTokens: resolved.ReminderAtRemainingTokens,
		ReminderAtContextStart:    &resolved.ReminderAtContextStart,
	})
	r.rolloutBudgets[rootID] = budget
	return budget
}

// rolloutBudgetRootThread walks the persisted parent lineage. A thread without
// a record (an ephemeral worker) is its own root.
func (r *RuntimeRouter) rolloutBudgetRootThread(threadID string) string {
	current := strings.TrimSpace(threadID)
	if current == "" {
		return ""
	}
	r.rolloutBudgetsMu.Lock()
	if root, ok := r.rolloutBudgetRoots[current]; ok {
		r.rolloutBudgetsMu.Unlock()
		return root
	}
	r.rolloutBudgetsMu.Unlock()
	seen := map[string]bool{}
	root := current
	for current != "" && !seen[current] {
		seen[current] = true
		record, err := r.threadRecord(session.ThreadID(current), true, false)
		if err != nil || record == nil {
			root = current
			break
		}
		parent := strings.TrimSpace(string(record.ParentThreadID))
		if parent == "" {
			root = current
			break
		}
		current = parent
	}
	r.rolloutBudgetsMu.Lock()
	if r.rolloutBudgetRoots == nil {
		r.rolloutBudgetRoots = map[string]string{}
	}
	r.rolloutBudgetRoots[strings.TrimSpace(threadID)] = root
	r.rolloutBudgetsMu.Unlock()
	return root
}

// rolloutBudgetCheck is the work gate consulted before generation requests,
// tool handlers, and MCP handoff (Rust RolloutBudget::check_start, #61582).
func (r *RuntimeRouter) rolloutBudgetCheck(threadID string) func() error {
	return func() error {
		if r.hostBudgetExhaustedFor(threadID) {
			return ErrSessionBudgetExceeded
		}
		budget := r.rolloutBudgetForThread(threadID)
		if budget != nil && budget.Exhausted() {
			return ErrSessionBudgetExceeded
		}
		return nil
	}
}

// pluginInstallToolCandidates mirrors Rust #65651's `codex_exec` gate in
// add_core_utility_tools: the install suggestion tools request an elicitation
// that exec always cancels, so an exec turn never sees them.
func (r *RuntimeRouter) pluginInstallToolCandidates(threadID string, turnID string, candidates []plugin.DiscoverableInfo) []plugin.DiscoverableInfo {
	if r == nil || len(candidates) == 0 {
		return nil
	}
	if strings.TrimSpace(r.turnAppServerClientName(threadID, turnID)) == "codex_exec" {
		return nil
	}
	return candidates
}

// mcpDirectAppsToolStartObserver binds Rust #65560's DirectAppsToolStart
// milestone to the issuing turn: the first direct, host-owned Apps call that
// matches the host's watch and passes admission freezes the turn's critical
// path. A turn without a pending watch returns nil, so the MCP executor skips
// the report entirely.
func (r *RuntimeRouter) mcpDirectAppsToolStartObserver(ctx context.Context, threadID string, turnID string) func(callID string, resourceURI string) {
	if r == nil || strings.TrimSpace(threadID) == "" || turnID == "" {
		return nil
	}
	// The turn's timing state is created by runTurnRuntime, after the tool
	// registry exists, so every check resolves the live turn at call time.
	return func(callID string, resourceURI string) {
		active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
		if active == nil || active.Timing == nil || !active.Timing.HasPendingDirectAppsToolStart() {
			return
		}
		active.Timing.ObserveDirectAppsToolStart(ctx, threadID, turnID, callID, resourceURI)
	}
}

// rolloutBudgetReminderMessage builds the developer-context reminder injected
// into the model when a rollout-budget threshold is crossed, mirroring Rust's
// RolloutBudgetContext (core/src/context/rollout_budget.rs) with its
// `<rollout_budget>` markers and exact body wording.
func rolloutBudgetReminderMessage(remainingUnits float64) any {
	return model.DeveloperMessageInputItem(fmt.Sprintf(
		"<rollout_budget>\nYou have %s weighted tokens left in the shared session token budget.\n</rollout_budget>",
		strconv.FormatFloat(remainingUnits, 'f', -1, 64),
	))
}

// rolloutBudgetFollowUp injects the `<rollout_budget>` developer reminder when
// a remaining-tokens threshold is crossed (Rust maybe_record_reminder,
// core/src/session/rollout_budget.rs). Charging lives in
// rolloutBudgetSettlement so the bill is posted once, with the response's own
// usage, before its tools start (Rust #61577/#61958).
func (r *RuntimeRouter) rolloutBudgetFollowUp(threadID string) turn.SamplingFollowUp {
	return func(ctx *turn.SamplingFollowUpContext) []any {
		if ctx == nil {
			return nil
		}
		budget := r.rolloutBudgetForThread(threadID)
		if budget == nil {
			return nil
		}
		windowID := threadID
		reminder := budget.PendingReminder(threadID, windowID)
		if reminder == nil {
			return nil
		}
		budget.MarkReminderDelivered(threadID, windowID, *reminder)
		if item := rolloutBudgetReminderMessage(reminder.RemainingUnits); item != nil {
			return []any{item}
		}
		return nil
	}
}

// SessionModelIDs returns the alias authority this store exposes, mirroring
// Rust #61339 ThreadStore::model_ids. Local SQLite storage is authoritative
// unless a caller installs a different implementation. Rust #63525 requires
// every thread store to provide the alias store and to fail instead of
// returning nothing when its state database is uninitialized, so a session
// alias can never silently lose its assignments across a restart.
func (s RuntimeServices) SessionModelIDs() (state.SessionModelIDStore, error) {
	if s.ModelIDs != nil {
		return s.ModelIDs, nil
	}
	if s.StateRuntime != nil {
		return s.StateRuntime, nil
	}
	return nil, errors.New("session model IDs require an initialized state database")
}

func NewRuntimeRouter(services RuntimeServices) *RuntimeRouter {
	if services.SpawnGraph == nil && services.StateRuntime != nil {
		services.SpawnGraph = &stateSpawnGraph{runtime: services.StateRuntime}
	}
	configService := services.Config
	if configService == nil {
		// Keep the fallback private to the router: a nil RuntimeServices.Config
		// is meaningful to feature-specific services, while config RPC methods
		// still need a stable default service.
		configService = config.NewConfigService("")
	}
	if services.ThreadExtras == nil {
		// Thread settings are read by background MCP prewarm workers, so publish
		// their owner during construction rather than lazily from a request.
		services.ThreadExtras = NewThreadExtraService()
	}
	if services.ThreadRouter != nil && services.ThreadRouter.modelIDs == nil {
		if store, err := services.SessionModelIDs(); err == nil {
			services.ThreadRouter.modelIDs = store
		}
	}
	threads := NewThreadManager(services.ThreadStatus)
	if services.ThreadRouter != nil {
		threads = services.ThreadRouter.threadManager()
		threads.SetStatusManager(services.ThreadStatus)
	}
	if services.AudioTranscriptProvider != nil {
		threads.SetAudioTranscriptProvider(services.AudioTranscriptProvider)
	}
	// ThreadManager is the single owner of thread-status state. Keep the
	// compatibility service pointer as an immutable constructor snapshot.
	services.ThreadStatus = threads.StatusManager()
	memoryStartupCtx, memoryStartupCancel := context.WithCancel(context.Background())
	remoteControlOpsCtx, remoteControlOpsCancel := context.WithCancel(context.Background())
	realtimeOpsCtx, realtimeOpsCancel := context.WithCancel(context.Background())
	router := &RuntimeRouter{
		services:                   services,
		config:                     configService,
		threads:                    threads,
		turnsMu:                    &threads.turnsMu,
		emaState:                   mcp.NewEMAState(),
		feedbackUploads:            make(chan struct{}, 3),
		active:                     threads.active,
		diffs:                      threads.diffs,
		ephemeralMu:                &threads.ephemeralMu,
		ephemeralThreads:           threads.ephemeral,
		subscriptionsMu:            &threads.subscriptionsMu,
		threadSubscriptions:        threads.subscriptions,
		clientInfo:                 map[string]ClientInfo{},
		deliveryPolicies:           map[string]*connectionDeliveryPolicy{},
		diagnosticsGauges:          newServerDiagnosticsGaugeRegistry(),
		requestAttestation:         map[string]bool{},
		mcpOpenAIForm:              map[string]bool{},
		mcpStandardFormInput:       map[string]bool{},
		userVerification:           map[string]bool{},
		mcpRuntimes:                newMCPRuntimeCoordinator(),
		authChanged:                make(chan struct{}),
		authChangeTracker:          auth.NewAuthChangeTracker(nil),
		mcpEventStreams:            newMCPEventStreamManager(),
		commandApprovals:           map[string]map[string]struct{}{},
		fileApprovals:              map[string]struct{}{},
		serverRequestGuards:        map[string]*ThreadStatusActiveGuard{},
		executedToolCalls:          map[string]*turn.ExecutedToolCallRecorder{},
		codeModeRuntimes:           map[string]*tool.CodeModeRuntime{},
		agentMCPMetadataRecipients: map[string]*mcp.AgentMCPMetadataRecipient{},
		mcpToolRequestMetaHooks:    map[string]*mcp.MCPToolRequestMetaHook{},
		toolItemReviews:            map[string]toolItemReviewSummary{},
		skillMCPPrompted:           map[string]struct{}{},
		orchestratorSkills:         map[string]*runtimeOrchestratorSkillCatalog{},
		orchestratorWarned:         map[string]bool{},
		skillWarnings:              map[string]map[string]struct{}{},
		selectedSkills:             map[string]map[string]*runtimeSelectedSkillCatalog{},
		unifiedExecPending:         map[string][]session.Item{},
		unifiedExecAnalytics:       map[string]unifiedExecAnalyticsContext{},
		toolItemModelContexts:      map[string]modelInvocationContext{},
		sampledToolCalls:           map[string]map[string]string{},
		codeModeChildCalls:         map[string]map[string]string{},
		codeModeCells:              map[string]map[string]codeModeCellState{},
		pendingToolEvents:          map[string][]pendingToolEvent{},
		analyticsTurnKnown:         map[string]struct{}{},
		analyticsTurnTriggers:      map[string]*string{},
		connectorSelections:        map[string]*state.SessionState{},
		appUsedEmittedKeys:         map[string]bool{},
		pluginUsedEmittedKeys:      map[string]bool{},
		managedNetworks:            map[string]*network.PreparedProxyManagedNetwork{},
		managedNetworkInputs:       map[string]managedNetworkReloadInput{},
		goalAccountingTurns:        map[string]stateGoalTurnSnapshot{},
		goalTurnUsage:              map[string]model.AgentUsage{},
		execFailureTurns:           map[string]goalExecutionFailureState{},
		emptyResponseTurns:         map[string]goalEmptyResponseState{},
		goalInterruptedTurns:       map[string]bool{},
		descendantTokenUsage:       map[string]int64{},
		lastAccountedDescendant:    map[string]int64{},
		memoryStartupCtx:           memoryStartupCtx,
		memoryStartupCancel:        memoryStartupCancel,
		remoteControlOpsCtx:        remoteControlOpsCtx,
		remoteControlOpsCancel:     remoteControlOpsCancel,
		realtimeOpsCtx:             realtimeOpsCtx,
		realtimeOpsCancel:          realtimeOpsCancel,
		realtimeOpsQueues:          map[string]chan func(context.Context){},
		realtimeEventLocks:         map[string]*sync.Mutex{},
		voiceSessionWindows:        map[string][]voiceSessionWindow{},
		voiceTurnSessions:          map[string]string{},
		voiceHandoffQueue:          map[string][]string{},
		voiceActiveSessions:        map[string]string{},
		voiceActiveTurns:           map[string]string{},
		agentRegistry:              agent.NewRegistry(),
		agentRegistries:            map[string]*agent.Registry{},
		agentActivity:              map[string]chan string{},
		agentActivitySignals:       map[string]chan struct{}{},
		agentMessages:              map[string][]any{},
		inheritedExecPolicies:      map[string]*execpolicy.Policy{},
		networkPolicy:              embeddedEffectiveNetworkPolicy(services.EmbeddedNetworkPolicy),
		localNetworkPolicy:         embeddedLocalNetworkPolicy(services.EmbeddedNetworkPolicy),
		messageBoardHandles:        map[string]agentboard.Board{},
	}
	router.allowedSymlinkedCodexHome = allowedSymlinkedCodexHomeForConfigService(configService)
	if router.services.ThreadRouter != nil {
		router.services.ThreadRouter.SetCreatorIdentity(router.threadCreatorIdentity)
		// Rust #62879: the thread-start path asks the runtime whether a new root
		// thread joins Daybreak propagation.
		router.services.ThreadRouter.daybreakProgramPropagationEnrollment = router.daybreakProgramPropagationEnrollmentForStart
	}
	if router.services.ServerRequests == nil {
		router.services.ServerRequests = NewServerRequestBroker()
	}
	router.networkApproval = newNetworkApprovalService(router)
	router.execPolicySaved = newExecPolicySavedState()
	if router.services.UnifiedExec == nil {
		router.services.UnifiedExec = tool.NewUnifiedExecManager()
	}
	// Rust #45505 traces the unified-exec lifecycle; the sink resolves the
	// session tracer per span, so a provider installed (or reloaded) later is
	// still used.
	router.services.UnifiedExec.SetSpanSink(router.runtimeUnifiedExecSpanSink())
	router.services.UnifiedExec.SetWriteStdinApproval(router.writeStdinApproval)
	router.services.ServerRequests.SetRequestedCallback(router.noteServerRequestPending)
	router.services.ServerRequests.SetResolvedCallback(router.notifyServerRequestResolved)
	router.services.ServerRequests.SetResolvedResponseCallback(router.handleServerRequestResolvedResponse)
	router.services.ServerRequests.SetVerificationAuth(router.verificationAuthRevisionSnapshot)
	// Rust #51974 records the selected Windows sandbox backend at app-server
	// startup so diagnostics can tell MXC/disabled/unelevated/elevated apart.
	// Logging is Windows-only and best effort.
	logWindowsSandboxSelectionForConfig(router.config)
	if router.services.ThreadRouter != nil && router.services.SpawnGraph != nil {
		router.services.ThreadRouter.SetSpawnGraph(router.services.SpawnGraph)
	}
	if router.services.ThreadRouter != nil {
		router.services.ThreadRouter.SetStateRuntime(router.services.StateRuntime)
		router.services.ThreadRouter.SetMessageBoardCleanup(router.messageBoardCleanup)
		router.services.ThreadRouter.backendDeleteAck = router.recordLocalThreadDeleteRequests
	}
	if router.services.ThreadRouter != nil && router.services.Config != nil {
		router.services.ThreadRouter.retainClientDeveloperMessages = func() bool {
			read, err := router.services.Config.Read(&config.ConfigReadParams{})
			if err != nil || read == nil || read.Config == nil {
				return false
			}
			return features.Enabled(config.NewConfigFromRead(read).FeatureSettings(), "retain_client_developer_messages")
		}
		router.services.ThreadRouter.persistFullMCPArguments = router.persistFullMCPArgumentsForThread
	}
	router.configureFSChangedCallback()
	if router.services.Skills != nil {
		router.services.Skills.SetChangedCallback(func() {
			router.notify(NotificationSkillsChanged, &SkillsChangedNotification{})
		})
	}
	if router.services.ThreadRouter != nil {
		router.services.ThreadRouter.resumeModelProviderCheck = router.validateResumeModelProvider
		router.services.ThreadRouter.resumeAccountCheck = router.validateResumeAccount
		// Rust #65609: managed requirements can forbid initializing a session on
		// this device, even when the session would use a remote executor.
		router.services.ThreadRouter.SetLocalSessionGate(router.localSessionGate)
	}
	router.captureStartupModelProviderRoute()
	router.configureOAuthStorageTelemetry()
	threads.SetThreadRetainedHook(router.scheduleThreadIdleUnload)
	router.installGuardianV3Host()
	return router
}

// localSessionGate mirrors Rust #65609 Session::initialize: an
// `allow_local = false` managed requirement refuses to initialize a session on
// this device. Loaded threads are not revoked, and clients can still read saved
// history.
func (r *RuntimeRouter) localSessionGate() error {
	if r == nil || r.services.Config == nil {
		return nil
	}
	read := r.services.Config.Requirements()
	if read == nil || read.Requirements == nil || read.Requirements.LocalAllowed() {
		return nil
	}
	return jsonRPCInvalidRequest("Local sessions are not allowed on this device.")
}

func (r *RuntimeRouter) configureFSChangedCallback() {
	if r == nil || r.services.FS == nil {
		return
	}
	r.services.FS.SetChangedCallback(func(connectionID string, notification *ChangedNotification) {
		r.notifyToConnection(connectionID, NotificationFSChanged, notification)
	})
}

func (r *RuntimeRouter) SetNotificationSink(sink NotificationSink) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.sink = sink
	r.mu.Unlock()
	r.installLogDBWriteWarningReporter()
	r.requireRealtime().SetNotificationSink(func(notification realtime.Notification) {
		r.notifyRealtime([]realtime.Notification{notification})
	})
	r.requireRealtime().SetEventSink(r.handleRealtimeEvent)
	r.requireRealtime().SetHistoryItemSink(r.persistRealtimeHistoryItems)
	r.requireRealtime().SetHistoryEnabled(func(threadID string) bool {
		_, ephemeral := r.ephemeralThreadRecord(session.ThreadID(threadID), false)
		return !ephemeral
	})
	r.requireRealtime().SetFrameEnrollment(r.realtimeFramesEnabled)
	r.requireRealtime().SetObservationClockFloorProvider(r.realtimeObservationClockFloor)
}

func (r *RuntimeRouter) SetServerRequestSink(sink ServerRequestSink) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.requests = sink
	r.mu.Unlock()
	r.requireServerRequests().SetSink(sink)
}

func (r *RuntimeRouter) notify(method NotificationMethod, params any) {
	if r == nil {
		return
	}
	// Rust keeps the first command start and drops the duplicate core item, and
	// a turn transition can close an approval-opened item before the tool result
	// arrives (Rust #61841). Both dedupes live here so every emitter agrees.
	if r.dropDuplicateCommandItemStarted(method, params) || r.dropDuplicateCommandItemCompleted(method, params) {
		return
	}
	r.notifyAfterCommandItemDedupe(method, params)
}

// notifyClaimedCommandItemCompleted publishes the command completion already
// claimed by the approval path. The regular notification entry point would
// correctly identify it as a duplicate, so only this owner bypasses that one
// check; timestamps, analytics, media filtering, opt-outs, and sink delivery
// remain identical.
func (r *RuntimeRouter) notifyClaimedCommandItemCompleted(params *ItemCompletedNotification) {
	if r == nil || params == nil {
		return
	}
	r.notifyAfterCommandItemDedupe(NotificationItemCompleted, params)
}

// notifyClaimedCommandItemStarted publishes a command start already claimed by
// its approval owner. The regular entry point would identify it as a duplicate.
func (r *RuntimeRouter) notifyClaimedCommandItemStarted(params *ItemStartedNotification) {
	if r == nil || params == nil {
		return
	}
	r.notifyAfterCommandItemDedupe(NotificationItemStarted, params)
}

func (r *RuntimeRouter) notifyAfterCommandItemDedupe(method NotificationMethod, params any) {
	params = r.withItemLifecycleTimestamps(method, params)
	if r.isInternalMemoryNotification(params) {
		return
	}
	// Rust #41416: omit inline image/audio content from app-server item
	// notifications when the feature is enabled, keeping it in model input.
	if isOmitMediaNotificationMethod(method) && r.notificationMediaFilterEnabled() {
		params = withoutNotificationMedia(params)
	}
	r.handleNotificationAnalytics(method, params)
	if r.notificationMethodOptedOut(method) {
		return
	}
	r.mu.RLock()
	sink := r.sink
	r.mu.RUnlock()
	if sink == nil {
		return
	}
	if scoped, ok := sink.(broadcastSinkConnectionID); ok {
		if _, selected := r.selectOutboundRecipient(scoped.broadcastConnectionID(), outboundBroadcast, method); !selected {
			return
		}
	}
	sink.Notify(NewNotification(method, params))
}

// broadcastSinkConnectionID reports the connection a per-connection sink writes
// to. Stream transports wrap exactly one connection, so the router can apply
// that connection's broadcast eligibility before writing a broadcast.
type broadcastSinkConnectionID interface {
	broadcastConnectionID() string
}

// notificationMediaFilterEnabled resolves the app-server-wide
// omit_app_server_notification_media feature (Rust #41416).
func (r *RuntimeRouter) notificationMediaFilterEnabled() bool {
	if r == nil || r.services.Config == nil {
		return false
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return false
	}
	cfg := config.NewConfigFromRead(read)
	return features.Enabled(cfg.FeatureSettings(), "omit_app_server_notification_media")
}

func (r *RuntimeRouter) notifyTurnCompletedOnce(notification *TurnCompletedNotification) bool {
	if r == nil || notification == nil || strings.TrimSpace(notification.ThreadID) == "" || strings.TrimSpace(notification.Turn.ID) == "" {
		return false
	}
	if !r.threads.ClaimTerminal(notification.ThreadID, notification.Turn.ID) {
		return false
	}
	// Rust finishes a turn by aborting every server request the thread still has
	// pending, so a late approval from an earlier turn is resolved instead of
	// waiting forever (#61801/#61841). A late terminal event from an older turn
	// must preserve the newer turn's requests.
	if r.requireThreadStatus().IsLatestStartedTurn(notification.ThreadID, notification.Turn.ID) {
		r.abortThreadPendingServerRequests(notification.ThreadID)
	}
	// Rust #61820 emits the turn's aggregate TurnDiff right before TurnComplete,
	// so the final diff survives a steer that restarted sampling without any new
	// patch and cannot be overwritten by the next turn.
	r.emitFinalTurnDiff(notification.ThreadID, notification.Turn.ID)
	r.finishSkillTurnMetrics(notification.ThreadID, notification.Turn.ID, notification.Turn.Status)
	// Rust #62567: each started child attempt reports at most one outcome.
	r.recordSubagentTurnOutcome(context.Background(), notification.ThreadID, notification.Turn.ID, notification.Turn.Status, notification.Turn.Error)
	// Rust #55591: turn stop exports the blocking sample as `completed`, turn
	// abort as `aborted` (ext/guardian-v2/src/sync_reviewer/mod.rs). A failed
	// turn ends through Rust's turn-stop lifecycle too, so only an interrupted
	// turn reports the abort outcome.
	blockingOutcome := "completed"
	if notification.Turn.Status == TurnStatusInterrupted {
		blockingOutcome = "aborted"
	}
	r.endGuardianTurn(notification.ThreadID, notification.Turn.ID, blockingOutcome)
	r.publishThreadReadAttention(notification)
	r.requireRealtime().CompleteHandoff(notification.ThreadID)
	r.notify(NotificationTurnCompleted, notification)
	// Rust #64680: the interrupted turn's slot stays occupied until this
	// terminal event is published, so mail that arrived during the interruption
	// cannot start a wake turn ahead of it.
	r.completeInterruptedTurnFinish(notification.ThreadID, notification.Turn.ID)
	r.observeTurnCostCompletion(notification.ThreadID, notification.Turn.ID, notification.Turn.Status == TurnStatusInterrupted)
	return true
}

func (r *RuntimeRouter) emitFinalTurnDiff(threadID string, turnID string) {
	if r == nil {
		return
	}
	diff := r.activeUnifiedDiffSnapshot(threadID, turnID)
	if strings.TrimSpace(diff) == "" {
		return
	}
	r.notify(NotificationTurnDiffUpdated, &TurnDiffUpdatedNotification{
		ThreadID: strings.TrimSpace(threadID),
		TurnID:   strings.TrimSpace(turnID),
		Diff:     diff,
	})
}

func (r *RuntimeRouter) notifyToConnection(connectionID string, method NotificationMethod, params any) {
	if r == nil {
		return
	}
	if r.isInternalMemoryNotification(params) {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	if strings.TrimSpace(connectionID) == "" {
		r.notify(method, params)
		return
	}
	r.handleNotificationAnalytics(method, params)
	if _, selected := r.selectOutboundRecipient(connectionID, outboundTargeted, method); !selected {
		return
	}
	r.mu.RLock()
	sink := r.sink
	r.mu.RUnlock()
	if sink == nil {
		return
	}
	notification := NewNotification(method, params)
	if targeted, ok := sink.(TargetedNotificationSink); ok {
		targeted.NotifyToConnection(connectionID, notification)
		return
	}
	sink.Notify(notification)
}

func (r *RuntimeRouter) authRevisionSnapshot(context.Context) (uint64, error) {
	if r == nil {
		return 0, nil
	}
	r.authRevisionMu.Lock()
	defer r.authRevisionMu.Unlock()
	return r.authRevision, nil
}

// verificationAuthRevisionSnapshot exposes the credential revision to the
// server-request broker, which pins a native verification request to it.
func (r *RuntimeRouter) verificationAuthRevisionSnapshot() uint64 {
	revision, _ := r.authRevisionSnapshot(context.Background())
	return revision
}

func (r *RuntimeRouter) noteAuthChanged() {
	if r == nil {
		return
	}
	// Track ownership separately from the monotonic revision so consumers can
	// drop cached credentials/connections only when the account identity
	// changes (Rust AuthChangeState, #43428). Reading the snapshot before
	// taking authRevisionMu keeps the two locks independent.
	r.publishAuthSnapshot(r.requireAccount().AuthSnapshot(), nil)
}

// publishAuthSnapshot applies a credential snapshot and advances the revisions.
// When expectedGeneration is set, a login or logout that landed while the
// caller was loading asynchronously rejects the stale snapshot (Rust #55646
// publish_reloaded_auth).
func (r *RuntimeRouter) publishAuthSnapshot(snapshot *auth.AuthDotJSON, expectedGeneration *uint64) bool {
	if r == nil {
		return false
	}
	r.authRevisionMu.Lock()
	if expectedGeneration != nil && r.authChangeTracker.Snapshot().Generation != *expectedGeneration {
		r.authRevisionMu.Unlock()
		return false
	}
	r.requireAccount().ApplyAuthSnapshot(snapshot)
	state := r.authChangeTracker.NoteAuth(snapshot)
	r.authRevision++
	ownerChanged := state.OwnerGeneration != r.authOwnerRevision
	r.authOwnerRevision = state.OwnerGeneration
	close(r.authChanged)
	r.authChanged = make(chan struct{})
	r.authRevisionMu.Unlock()
	r.afterAuthChanged(ownerChanged)
	return true
}

// publishReloadedAuth publishes an asynchronously loaded credential only when
// no credential change landed since generation was captured.
func (r *RuntimeRouter) publishReloadedAuth(generation uint64, snapshot *auth.AuthDotJSON) bool {
	return r.publishAuthSnapshot(snapshot, &generation)
}

// authChangeGeneration returns the credential revision a reload result is
// validated against.
func (r *RuntimeRouter) authChangeGeneration() uint64 {
	if r == nil {
		return 0
	}
	return r.authChangeTracker.Snapshot().Generation
}

// invalidatePendingAuthReads advances only the credential revision so logout
// cannot be undone by an in-flight reload, even when the cache was already
// empty (Rust #55646 invalidate_pending_auth_reads).
func (r *RuntimeRouter) invalidatePendingAuthReads() {
	if r == nil || r.authChangeTracker == nil {
		return
	}
	r.authRevisionMu.Lock()
	state := r.authChangeTracker.InvalidatePendingReads()
	r.authRevision++
	ownerChanged := state.OwnerGeneration != r.authOwnerRevision
	r.authOwnerRevision = state.OwnerGeneration
	close(r.authChanged)
	r.authChanged = make(chan struct{})
	r.authRevisionMu.Unlock()
	r.afterAuthChanged(ownerChanged)
}

func (r *RuntimeRouter) afterAuthChanged(ownerChanged bool) {
	if r == nil {
		return
	}
	if ownerChanged {
		r.advanceRemoteInstalledPluginCacheGeneration()
		r.clearRemoteInstalledPluginMetadataForAuthChange()
		// Credential changes keep the cached model client, but a new account
		// owner must not reuse its websocket connection or routing state
		// (Rust #44489).
		r.resetAuthOwnedModelState()
		// Rust #49432: the account-owned application policy is revoked here, so
		// content clients and permits granted to the previous account stop
		// working, while the separate local bootstrap policy stays usable.
		r.invalidateApplicationNetworkPolicy()
	}
	r.wakeOtelReloader()
	if r.mcpRuntimes != nil {
		r.mcpRuntimes.invalidateAll()
	}
	// Rust watch_user_verification_auth: a credential change cancels every
	// pending device ceremony that began under the previous revision.
	if r.services.ServerRequests != nil {
		r.services.ServerRequests.CancelStaleVerificationPending()
	}
	r.prewarmLoadedMCPThreads()
}

// resetAuthOwnedModelState drops a cached responses agent built by this router
// (so the next turn rebuilds it from the current credential snapshot) and
// clears the current agent's auth-owned websocket/routing caches. Injected or
// custom agent runners are left in place: they own their credential lifecycle
// and are not ours to discard.
func (r *RuntimeRouter) resetAuthOwnedModelState() {
	if r == nil {
		return
	}
	r.servicesMu.Lock()
	agent := r.services.Agent
	if _, builtByRouter := agent.(*model.ResponsesAgentRunner); builtByRouter {
		r.services.Agent = nil
	}
	r.servicesMu.Unlock()
	if resettable, ok := agent.(interface{ ResetAuthOwnedCaches() }); ok && resettable != nil {
		resettable.ResetAuthOwnedCaches()
	}
}

// authOwnerRevisionSnapshot returns the credential-ownership revision, which
// advances only on login, logout, or a change of user, workspace, or auth mode
// (Rust AuthChangeState.owner_generation).
func (r *RuntimeRouter) authOwnerRevisionSnapshot() uint64 {
	if r == nil {
		return 0
	}
	r.authRevisionMu.Lock()
	defer r.authRevisionMu.Unlock()
	return r.authOwnerRevision
}

// remoteControlAuthRevision is the login-lifetime revision the remote-control
// websocket loop watches (Rust #44341). Unlike authRevision it does not advance
// on a same-owner token refresh, so a refresh preserves the live relay
// connection (and its reconnect backoff) instead of churning it; logout, login,
// and identity changes still advance it and wake the loop.
func (r *RuntimeRouter) remoteControlAuthRevision(context.Context) (uint64, error) {
	return r.authOwnerRevisionSnapshot(), nil
}

func (r *RuntimeRouter) authChangedChannel() <-chan struct{} {
	if r == nil {
		return nil
	}
	r.authRevisionMu.Lock()
	defer r.authRevisionMu.Unlock()
	return r.authChanged
}

func (r *RuntimeRouter) notifyRemoteControlStatusChanged(notification *remotecontrol.StatusChangedNotification) {
	if notification == nil {
		return
	}
	r.notify(NotificationRemoteControlStatusChanged, RemoteControlStatusChangedFromManager(notification))
}

func (r *RuntimeRouter) initializeRemoteControlStatusNotification() *Notification {
	if r == nil || r.notificationMethodOptedOut(NotificationRemoteControlStatusChanged) {
		return nil
	}
	return NewRemoteControlStatusChangedNotification(r.requireRemote().StatusChanged())
}

func (r *RuntimeRouter) resolveServerResponse(response *Response) bool {
	return r.resolveServerResponseFromConnection("", response)
}

// resolveServerResponseFromConnection resolves a client response with the
// responding connection's identity, so a managed humanCommand checkpoint can
// only be answered by a connection it was delivered to (Rust #58045).
func (r *RuntimeRouter) resolveServerResponseFromConnection(connectionID string, response *Response) bool {
	if r == nil || response == nil || response.ID.IsZero() {
		return false
	}
	resolved, _ := r.requireServerRequests().ResolveFromConnection(connectionID, response)
	return resolved
}

func (r *RuntimeRouter) notifyServerRequestResolved(request *ServerRequest) {
	if r == nil || request == nil {
		return
	}
	threadID := serverRequestThreadID(request)
	if threadID == "" {
		return
	}
	if guard := r.takeServerRequestGuard(request.ID); guard != nil {
		r.notifyThreadStatus(guard.Release())
	}
	r.notify(NotificationServerRequestResolved, &ServerRequestResolvedNotification{
		ThreadID:  threadID,
		RequestID: request.ID,
	})
}

func (r *RuntimeRouter) noteServerRequestPending(request *ServerRequest) {
	if r == nil || request == nil || request.ID.IsZero() {
		return
	}
	threadID := serverRequestThreadID(request)
	if threadID == "" {
		return
	}
	var guard *ThreadStatusActiveGuard
	var notification *ThreadStatusNotification
	switch request.Method {
	case ServerRequestCommandExecutionApproval, ServerRequestFileChangeApproval, ServerRequestPermissionsApproval,
		ServerRequestApplyPatchApproval, ServerRequestExecCommandApproval:
		guard, notification = r.services.ThreadStatus.NotePermissionRequestedWithNotification(threadID)
	case ServerRequestToolUserInput:
		guard, notification = r.services.ThreadStatus.NoteUserInputRequestedWithNotification(threadID)
	default:
		return
	}
	if guard == nil {
		return
	}
	r.serverRequestGuardsMu.Lock()
	if previous := r.serverRequestGuards[request.ID.String()]; previous != nil {
		previous.Release()
	}
	r.serverRequestGuards[request.ID.String()] = guard
	r.serverRequestGuardsMu.Unlock()
	r.notifyThreadStatus(notification)
}

func (r *RuntimeRouter) takeServerRequestGuard(requestID RequestID) *ThreadStatusActiveGuard {
	if r == nil || requestID.IsZero() {
		return nil
	}
	r.serverRequestGuardsMu.Lock()
	defer r.serverRequestGuardsMu.Unlock()
	guard := r.serverRequestGuards[requestID.String()]
	delete(r.serverRequestGuards, requestID.String())
	return guard
}

func (r *RuntimeRouter) authStore(codexHome string) *auth.Store {
	return auth.NewStoreWithOptions(codexHome, r.authStoreOptions())
}

func (r *RuntimeRouter) authStoreOptions() *auth.StoreOptions {
	if r == nil || r.services.Config == nil {
		return auth.StoreOptionsFromConfig("", false)
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return auth.StoreOptionsFromConfig("", false)
	}
	cfg := config.NewConfigFromRead(read)
	options := auth.StoreOptionsFromConfig(cfg.CLIAuthCredentialsStoreMode(), cfg.SecretAuthStorageEnabled())
	options.WorkloadIdentity = &auth.WorkloadIdentityAuthOptions{
		ChatGPTBaseURL: cfg.ChatGPTBaseURL(),
	}
	return options
}

// accountScopedModelsManager builds a lazily-resolved account-scoped model
// catalog manager for the app-server (Rust #41467 "Refresh the TUI model picker
// from the app server"). The underlying RemoteModelsManager is constructed only
// on first use, once the auth store is resolvable. The config catalog is the
// manager's base so a failed refresh preserves configured models; a ChatGPT
// account treats the fetched account catalog as the source of truth. Any
// auth/config error keeps the bundled static catalog (the LazyModelsManager
// fallback), matching the previous NewModelService(nil) behavior.
func accountScopedModelsManager(codexHome string, configService *config.ConfigService) model.ModelsManager {
	return accountScopedModelsManagerForCWD(codexHome, configService, "")
}

// accountScopedModelsManagerForCWD is accountScopedModelsManager with the
// app-server startup working directory, which the default GCP command auth
// binds to.
func accountScopedModelsManagerForCWD(codexHome string, configService *config.ConfigService, cwd string) model.ModelsManager {
	build := func() (model.ModelsManager, error) {
		read, err := configService.Read(&config.ConfigReadParams{})
		if err != nil || read == nil {
			return nil, err
		}
		return buildAccountScopedModelsManagerForCWD(codexHome, read, configService.Requirements(), cwd)
	}
	return model.NewLazyModelsManager(build)
}

// accountScopedCatalogProvider is the provider/auth state both the catalog
// manager and its identity are derived from.
type accountScopedCatalogProvider struct {
	providerID   string
	providerInfo *model.ProviderInfo
	apiProvider  *model.APIProvider
	authHeaders  *model.AuthHeaders
	authSnapshot *auth.AuthDotJSON
	residency    string
}

// resolveAccountScopedCatalogProvider reads the effective provider and
// credentials the account-scoped catalog uses, resolving lazy command
// credentials the same way Rust does before comparing catalog identities
// (#46508).
func resolveAccountScopedCatalogProvider(codexHome string, read *config.ConfigReadResponse, requirements *config.ConfigRequirementsReadResponse) (*accountScopedCatalogProvider, error) {
	if read == nil {
		return nil, errors.New("config read is required")
	}
	cfg := config.NewConfigFromRead(read)
	providerID := strings.TrimSpace(stringFromMap(read.Config, "model_provider"))
	providerInfo, err := model.ProviderForConfigID(read.Config, providerID, strings.TrimSpace(stringFromMap(read.Config, "openai_base_url")))
	if err != nil || providerInfo == nil {
		return nil, err
	}
	storeOptions := auth.StoreOptionsFromConfig(cfg.CLIAuthCredentialsStoreMode(), cfg.SecretAuthStorageEnabled())
	storeOptions.WorkloadIdentity = &auth.WorkloadIdentityAuthOptions{ChatGPTBaseURL: cfg.ChatGPTBaseURL()}
	resolved, err := auth.NewStoreWithOptions(codexHome, storeOptions).Resolve()
	if err != nil || resolved == nil {
		return nil, err
	}
	// Rust sets the process-wide residency requirement from the resolved
	// managed config and enforces it on the catalog request and identity.
	residency := managedResidencyFromRequirements(requirements)
	provider := model.CreateRuntimeProviderWithResidency(
		providerID,
		*providerInfo,
		&resolved.Auth,
		residency,
	)
	apiProvider, err := provider.APIProvider()
	if err != nil {
		return nil, err
	}
	authHeaders, err := provider.APIAuth()
	if err != nil {
		return nil, err
	}
	return &accountScopedCatalogProvider{
		providerID:   providerID,
		providerInfo: providerInfo,
		apiProvider:  &apiProvider,
		authHeaders:  &authHeaders,
		authSnapshot: &resolved.Auth,
		residency:    residency,
	}, nil
}

// accountScopedCatalogIdentity resolves the identity the account-scoped catalog
// belongs to (Rust #46508 resolves the effective credentials before comparing
// identities).
func accountScopedCatalogIdentity(codexHome string, read *config.ConfigReadResponse, requirements *config.ConfigRequirementsReadResponse) (string, error) {
	_, providerInfo, err := accountScopedProviderInfo(read, "")
	if err != nil || providerInfo == nil {
		return "", err
	}
	// GCP serves a static, credential-independent catalog (Rust
	// GcpModelProvider::models_manager), so its identity intentionally stays
	// empty: the config/account revision and model_catalog.invalidate drive
	// reloads without executing gcloud on every comparison.
	if providerInfo.IsGCP() {
		return "", nil
	}
	inputs, err := resolveAccountScopedCatalogProvider(codexHome, read, requirements)
	if err != nil || inputs == nil {
		return "", err
	}
	return model.ModelsCatalogIdentity(inputs.providerInfo, inputs.authSnapshot, inputs.authHeaders, inputs.residency), nil
}

// accountScopedProviderInfo resolves the effective provider selection without
// resolving credentials.
func accountScopedProviderInfo(read *config.ConfigReadResponse, cwd string) (string, *model.ProviderInfo, error) {
	if read == nil {
		return "", nil, errors.New("config read is required")
	}
	providerID := strings.TrimSpace(stringFromMap(read.Config, "model_provider"))
	providerInfo, err := model.ProviderForConfigIDForCWD(
		read.Config,
		providerID,
		strings.TrimSpace(stringFromMap(read.Config, "openai_base_url")),
		cwd,
	)
	if err != nil || providerInfo == nil {
		return providerID, nil, err
	}
	return providerID, providerInfo, nil
}

// buildAccountScopedModelsManager resolves the account-scoped catalog manager
// from an already-read effective config plus the managed requirements.
func buildAccountScopedModelsManager(codexHome string, read *config.ConfigReadResponse, requirements *config.ConfigRequirementsReadResponse) (model.ModelsManager, error) {
	return buildAccountScopedModelsManagerForCWD(codexHome, read, requirements, "")
}

// buildAccountScopedModelsManagerForCWD is buildAccountScopedModelsManager with
// the app-server startup working directory (Rust binds the default GCP auth
// command to it).
func buildAccountScopedModelsManagerForCWD(codexHome string, read *config.ConfigReadResponse, requirements *config.ConfigRequirementsReadResponse, cwd string) (model.ModelsManager, error) {
	providerID, providerInfo, err := accountScopedProviderInfo(read, cwd)
	if err != nil || providerInfo == nil {
		return nil, err
	}
	cfg := config.NewConfigFromRead(read)
	if providerInfo.IsGCP() {
		// Rust builds the catalog through provider.models_manager(), and GCP
		// returns a static filtered Vertex catalog instead of a remote manager.
		// Building it must not execute the credential command.
		var base *model.ModelsResponse
		if catalog := model.ModelsCatalogFromConfigValues(read.Config); catalog != nil {
			base = catalog
		}
		runtimeProvider := model.CreateRuntimeProviderForID(providerID, *providerInfo, nil)
		manager := runtimeProvider.ModelsManager(base)
		model.SetAPIKeyModelDiscoveryEnabled(manager, features.Enabled(cfg.FeatureSettings(), "api_key_model_discovery"))
		return manager, nil
	}
	inputs, err := resolveAccountScopedCatalogProvider(codexHome, read, requirements)
	if err != nil || inputs == nil {
		return nil, err
	}
	apiProvider := *inputs.apiProvider
	authHeaders := *inputs.authHeaders
	authSnapshot := inputs.authSnapshot
	var base *model.ModelsResponse
	if catalog := model.ModelsCatalogFromConfigValues(read.Config); catalog != nil {
		base = catalog
	}
	account := auth.AccountFromAuth(authSnapshot)
	hasChatGPTAccount := account != nil && account.Type == auth.AccountChatGPT
	supportsAPIKeyModels := providerInfo.SupportsAPIKeyModels()
	// Rust `uses_api_key_auth` (#46561): an explicit provider key joins API-key
	// logins as a discovery opt-in. Rust #60414 keeps an unrelated saved API key
	// from gating a gateway-owned model catalog that shares the provider origin.
	usesAPIKeyAuth := model.UsesAPIKeyAuth(*providerInfo, authSnapshot.Mode() == "api-key")
	if supportsAPIKeyModels && usesAPIKeyAuth && strings.TrimSpace(providerInfo.ModelCatalogURL) == "" && strings.TrimSpace(providerInfo.BaseURL) == "" {
		// Codex model metadata is served by the Codex backend, not the
		// public /v1/models API (Rust #44392). Inference is unaffected, and a
		// FedRAMP credential selects the government host (Rust #57178).
		discoveryURL, err := model.ModelDiscoveryBaseURL(*providerInfo, authSnapshot)
		if err != nil {
			return nil, err
		}
		apiProvider.BaseURL = discoveryURL
	}
	endpoint := model.NewHTTPModelsEndpoint(&apiProvider, &authHeaders, nil)
	endpoint.CatalogURL = strings.TrimSpace(providerInfo.ModelCatalogURL)
	manager := model.NewRemoteModelsManagerWithOptions(&model.RemoteModelsManagerOptions{
		ModelCatalog:                    base,
		Endpoint:                        endpoint,
		UseRemoteCatalogAsSourceOfTruth: hasChatGPTAccount,
		Identity:                        model.ModelsCatalogIdentity(providerInfo, authSnapshot, &authHeaders, inputs.residency),
		SupportsAPIKeyModels:            supportsAPIKeyModels,
		APIKeyAuth:                      usesAPIKeyAuth,
		HasAuth:                         authSnapshot != nil,
		CommandAuth:                     providerInfo.HasCommandAuth(),
		ExplicitProviderCatalog:         strings.TrimSpace(providerInfo.ModelCatalogURL) != "",
	})
	model.SetAPIKeyModelDiscoveryEnabled(manager, features.Enabled(cfg.FeatureSettings(), "api_key_model_discovery"))
	return manager, nil
}

func (r *RuntimeRouter) resolveAuthWithLoginRestrictions(codexHome string) (*auth.ResolvedAuth, error) {
	return r.resolveAuthWithLoginRestrictionsAndOptions(codexHome, r.authStoreOptions())
}

func (r *RuntimeRouter) resolveAuthWithLoginRestrictionsAndOptions(codexHome string, options *auth.StoreOptions) (*auth.ResolvedAuth, error) {
	store := auth.NewStoreWithOptions(codexHome, options)
	resolved, err := store.Resolve()
	if err != nil {
		// Rust #59491: a temporary external auth outage is not a logout. Keep
		// the cached identity while it still satisfies the active restrictions.
		if retained := r.retainCachedAuthAfterTransientExternalFailure(err); retained != nil {
			return retained, nil
		}
		return nil, err
	}
	if resolved == nil {
		return nil, nil
	}
	violation, err := r.loginRestrictionViolation(&resolved.Auth)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(violation) == "" {
		return resolved, nil
	}
	if authSourceIsEnvironment(resolved.Source) {
		return nil, errors.New(violation)
	}
	_, deleteErr := store.Delete()
	if deleteErr != nil {
		return nil, deleteErr
	}
	r.requireAccount().Logout()
	return nil, nil
}

// retainCachedAuthAfterTransientExternalFailure reports the cached credential
// that stays active when an external auth provider is temporarily unavailable
// (Rust #59491 load_auth). A temporary provider outage must not appear as a
// logout, but credentials the current login or workspace policy forbids are
// still dropped.
func (r *RuntimeRouter) retainCachedAuthAfterTransientExternalFailure(err error) *auth.ResolvedAuth {
	if r == nil || !auth.IsWorkloadIdentitySelected() {
		return nil
	}
	retained, ok := auth.RetainAuthAfterTransientExternalFailure(err, r.requireAccount().AuthSnapshot(), func(snapshot *auth.AuthDotJSON) bool {
		violation, violationErr := r.loginRestrictionViolation(snapshot)
		return violationErr == nil && strings.TrimSpace(violation) == ""
	})
	if !ok {
		return nil
	}
	return &auth.ResolvedAuth{Auth: *retained, Source: auth.WorkloadIdentitySource}
}

// fenceAuthReloadsOnForcedWorkspaceChange advances the credential generation
// when the effective ChatGPT workspace policy changed, so a reload that
// validated credentials against the previous policy can no longer publish them
// (Rust #59491 set_forced_chatgpt_workspace_id).
func (r *RuntimeRouter) fenceAuthReloadsOnForcedWorkspaceChange() {
	if r == nil || r.services.Config == nil {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return
	}
	r.noteForcedChatGPTWorkspaces(config.NewConfigFromRead(read).EffectiveChatGPTWorkspaces())
}

// noteForcedChatGPTWorkspaces records the effective workspace policy and fences
// pending auth reloads when it changed (Rust #59491
// set_forced_chatgpt_workspace_id).
func (r *RuntimeRouter) noteForcedChatGPTWorkspaces(workspaces []string) {
	if r == nil {
		return
	}
	r.forcedChatGPTWorkspacesMu.Lock()
	changed := r.forcedChatGPTWorkspacesSeen && !slices.Equal(r.forcedChatGPTWorkspaces, workspaces)
	r.forcedChatGPTWorkspacesSeen = true
	r.forcedChatGPTWorkspaces = append([]string(nil), workspaces...)
	r.forcedChatGPTWorkspacesMu.Unlock()
	if changed {
		r.invalidatePendingAuthReads()
	}
}

// threadCreatorIdentity captures the ChatGPT user/account at thread creation
// (Rust #47113). API-key and unavailable auth leave both values absent.
func (r *RuntimeRouter) threadCreatorIdentity() (string, string) {
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil || resolved == nil {
		return "", ""
	}
	return auth.ChatGPTUserIDFromAuth(&resolved.Auth), auth.AccountIDFromAuthForRestrictions(&resolved.Auth)
}

func (r *RuntimeRouter) loginRestrictionViolation(snapshot *auth.AuthDotJSON) (string, error) {
	if snapshot == nil || r == nil || r.services.Config == nil {
		return "", nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return "", err
	}
	cfg := config.NewConfigFromRead(read)
	switch cfg.ForcedLoginMethod() {
	case config.ForcedLoginMethodAPI:
		switch snapshot.Mode() {
		case "chatgpt", "chatgptAuthTokens", "agent-identity", "personal-access-token":
			return "API key login is required, but ChatGPT is currently being used. Logging out.", nil
		}
	case config.ForcedLoginMethodChatGPT:
		switch snapshot.Mode() {
		case "api-key", "bedrock-api-key":
			return "ChatGPT login is required, but an API key is currently being used. Logging out.", nil
		}
	}
	workspaces := cfg.ForcedChatGPTWorkspaceIDs()
	if len(workspaces) == 0 || snapshot.Mode() == "api-key" || snapshot.Mode() == "bedrock-api-key" {
		return "", nil
	}
	accountID := auth.AccountIDFromAuthForRestrictions(snapshot)
	if accountID == "" && snapshot.Mode() == "personal-access-token" {
		metadata, err := auth.LoadPersonalAccessTokenMetadata(context.Background(), snapshot.PersonalAccessToken)
		if err != nil {
			return "", err
		}
		accountID = strings.TrimSpace(metadata.ChatGPTAccountID)
	}
	if err := auth.EnsureWorkspaceAccountAllowed(workspaces, accountID); err == nil {
		return "", nil
	}
	expected := strings.Join(workspaces, ", ")
	if accountID != "" {
		return fmt.Sprintf("Login is restricted to workspace(s) %s, but current credentials belong to %s. Logging out.", expected, accountID), nil
	}
	return fmt.Sprintf("Login is restricted to workspace(s) %s, but current credentials lack a workspace identifier. Logging out.", expected), nil
}

func authSourceIsEnvironment(source string) bool {
	switch strings.TrimSpace(source) {
	case auth.OpenAIAPIKeyEnv, auth.CodexAPIKeyEnv, auth.CodexAccessTokenEnv, auth.WorkloadIdentitySource:
		return true
	default:
		return false
	}
}

func NewDefaultRuntimeRouter(store *session.Store, codexHome string) *RuntimeRouter {
	return NewDefaultRuntimeRouterWithOptions(store, codexHome, nil)
}

func NewDefaultRuntimeRouterWithOptions(store *session.Store, codexHome string, options *RuntimeRouterOptions) *RuntimeRouter {
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		codexHome = ".gcode"
	}
	var stateRuntime *state.StateRuntime
	closeStateRuntime := false
	var logDBInstallation *state.LogDBInstallation
	closeLogDBInstallation := false
	configuredLogDir := ""
	if options != nil {
		stateRuntime = options.StateRuntime
		closeStateRuntime = options.closeStateRuntimeOnRouterClose
		logDBInstallation = options.logDBInstallation
		closeLogDBInstallation = options.closeLogDBInstallationOnRouterClose
		configuredLogDir = options.ConfiguredLogDir
	}
	account := auth.NewAccountManager()
	configService := config.NewConfigService(codexHome)
	if options != nil && len(options.FeatureEnablement) > 0 {
		// Seed the CLI --enable/--disable feature toggles into the config
		// service so feature gates (for example goals) apply to the protocol
		// layer, mirroring Rust's app-server config with CLI overrides.
		configService.SetFeatureEnablementDefaults(options.FeatureEnablement)
	}
	if options != nil && options.Requirements != nil {
		configService.SetRequirementsIfDifferentFromLoaded(options.Requirements)
	}
	if options != nil && options.CloudConfigLoader != nil {
		// Rust #57175: the app-server keeps the config server's managed-config
		// loader, so later reads see refreshed enterprise policies.
		configService.SetCloudConfigLoader(options.CloudConfigLoader)
	}
	pluginService := plugin.NewPluginService()
	pluginService.SetCodexHome(codexHome)
	runtimeMetrics := state.NewTaskMetrics()
	if options != nil && options.DBCorruptionMetrics != nil {
		// Reuse the sink that was installed before the state runtime was opened
		// so startup corruption telemetry and later SQLite telemetry share one
		// instance (Rust #49701 records corruption inside the pool opener).
		runtimeMetrics = options.DBCorruptionMetrics
	}
	// Rust records the curated-plugin startup-sync counters from the sync
	// itself; the plugin package reports them through this observer.
	pluginService.SetCuratedSyncMetricsObserver(func(sample plugin.CuratedSyncMetrics) {
		metric := telemetry.CuratedPluginsStartupSyncMetric
		if sample.Final {
			metric = telemetry.CuratedPluginsStartupSyncFinalMetric
		}
		runtimeMetrics.Counter(metric, 1, map[string]string{
			"transport": sample.Transport,
			"status":    sample.Status,
		})
	})
	if stateRuntime != nil {
		stateRuntime.SetMetrics(runtimeMetrics)
	}
	// Rust #41360: measure local Codex home storage once at startup (background
	// so it does not delay process initialization); cancel the scan on shutdown.
	// Rust #42043 tags every sample with the startup compression feature gate.
	var codexHomeScanCanceled int32
	scanCancel := func() bool { return atomic.LoadInt32(&codexHomeScanCanceled) == 1 }
	compressionEnabled := codexHomeCompressionEnabled(configService)
	go recordCodexHomeMetrics(runtimeMetrics, codexHome, compressionEnabled, scanCancel)
	threadRouter := NewRouter(store)
	// Rust #47900: LocalThreadStore defaults new threads to paginated history.
	threadRouter.SetDefaultHistoryMode(ThreadHistoryPaginated)
	startupCWD := ""
	if options != nil {
		startupCWD = strings.TrimSpace(options.StartupCWD)
	}
	if startupCWD == "" {
		startupCWD = processCWD()
	}
	services := RuntimeServices{
		ThreadRouter:           threadRouter,
		StateRuntime:           stateRuntime,
		ConfiguredLogDir:       configuredLogDir,
		CloseStateRuntime:      closeStateRuntime,
		LogDBInstallation:      logDBInstallation,
		CloseLogDBInstallation: closeLogDBInstallation,
		ThreadExtras:           NewThreadExtraService(),
		Realtime:               realtime.NewManager(),
		FS:                     NewFSService(),
		Remote:                 newRemoteControlManagerForStartup(codexHome, options),
		Environment:            NewEnvironmentManager(EnvironmentShellInfo{Name: "sh", Path: "sh"}, ""),
		Windows:                sandbox.NewWindowsManager(sandbox.WindowsReadinessNotConfigured),
		Config:                 configService,
		Account:                account,
		Hooks:                  NewHookRegistry(),
		HooksDiscovery:         &HookDiscoveryService{CodexHome: codexHome, Config: configService},
		HookRunner:             NewHookRunner(),
		Skills: NewSkillsServiceWithOptions(&SkillsServiceOptions{
			Config:              configService,
			CodexHome:           codexHome,
			IncludeDefaultRoots: true,
		}),
		Plugins:               pluginService,
		Models:                model.NewModelService(accountScopedModelsManagerForCWD(codexHome, configService, startupCWD)),
		Permissions:           sandbox.NewPermissionProfileService(nil),
		MCP:                   mcp.NewMCPService(nil),
		Features:              features.NewFeatureService(nil),
		Apps:                  apps.NewAppService(nil),
		Turns:                 turn.NewTurnService(),
		ThreadStatus:          NewThreadStatusManager(),
		Reviews:               review.NewService(),
		Misc:                  NewMiscService(),
		CommandExec:           NewCommandExecService(),
		Processes:             NewProcessService(),
		Feedback:              &FeedbackSnapshot{Diagnostics: NewFeedbackDiagnostics(nil)},
		SkillsMetrics:         runtimeMetrics,
		SkillInjectionMetrics: runtimeMetrics,
		TurnMetrics:           runtimeMetrics,
		VoiceMetrics:          runtimeMetrics,
		DefaultCWD:            codexHome,
		StartupCWD:            startupCWD,
		EmbeddedNetworkPolicy: embeddedNetworkPolicyFromOptions(options),

		RemoteControlDisabledByRequirements: remoteControlDisabledByRequirements(options),

		// Rust's Service::new resolves the provider through
		// native::platform_provider; install the same seam here so the platform
		// backend is present without an embedder opt-in.
		UserVerificationProvider: newUserVerificationPlatformProvider(),
	}
	if logDBInstallation != nil {
		services.LogDBHandler = logDBInstallation.Handler
	}
	if options != nil {
		services.DisableCodeModeFallback = options.DisableCodeModeInProcessFallback
		services.CloudSkills = options.CloudSkillProvider
		services.TrustedGuardianCatalogProviders = cloneBoolMap(options.TrustedGuardianCatalogProviders)
	}
	switch {
	case options != nil && strings.TrimSpace(options.CodeModeHostURL) != "":
		hostURL := strings.TrimSpace(options.CodeModeHostURL)
		// Rust #40692: code-mode hosts accept only http/https gRPC endpoints;
		// WebSocket session transport has been removed.
		services.CodeModeProvider = codemode.NewGrpcCodeModeSessionProvider(hostURL, options.CodeModeHostHTTPClient)
	case options != nil && (options.CodeModeHostEnabled || options.DisableCodeModeInProcessFallback):
		program := strings.TrimSpace(options.CodeModeHostProgram)
		if program == "" {
			program = install.Current().CodeModeHostProgram()
		}
		services.CodeModeProvider = newRuntimeCodeModeProcessProvider(options, program)
	default:
		services.CodeModeProvider = codemode.NewDisabledProvider()
	}
	if options != nil && options.Requirements != nil {
		services.ManagedNetworkRequirements = cloneRuntimeNetworkRequirements(options.Requirements.Network)
	}
	// The hook runner reports completed-hook-run metrics through the session
	// metrics sink (Rust's emit_hook_completed_metrics).
	services.HookRunner.SetMetrics(runtimeMetrics)
	// Rust EnvironmentManager::from_codex_home: the configured executors are
	// registered before the router serves, so environments.toml entries are
	// addressable by id. The snapshot is validated when it is loaded, so a
	// failure here only means an entry carried no transport.
	if options != nil && options.EnvironmentProviderSnapshot != nil {
		_ = services.Environment.ApplyProviderSnapshot(*options.EnvironmentProviderSnapshot)
	}
	router := NewRuntimeRouter(services)
	// The metrics sink is created before the state runtime is opened so startup
	// SQLite corruption telemetry and later metrics share one instance
	// (Rust #49701 `codex.sqlite.corruption.count`).
	router.metrics = runtimeMetrics
	if options != nil {
		// Emitted once during initialize (#49701).
		router.stateDBRecoveryNotice = options.StateDBRecoveryNotice
		router.agentMCPMetadataDefault = options.AgentMCPMetadataRecipient
		router.mcpToolRequestMetaDefault = options.MCPToolRequestMetaHook
		router.timeProvider = options.TimeProvider
		router.mcpLaunchCwds = options.MCPLaunchCwds.Clone()
	}
	router.codexHomeScanCancel = func() { atomic.StoreInt32(&codexHomeScanCanceled, 1) }
	router.configureEnvironmentHTTPPolicy()
	router.configureAnalyticsFromConfig(codexHome, options)
	router.configureOtelMetrics(codexHome, options, runtimeMetrics)
	// Rust #60466: report the original diagnostic database failure once
	// tracing is installed, so the warning reaches the configured log sink
	// instead of being lost during startup.
	if rt := router.services.StateRuntime; rt != nil {
		if diagErr := rt.DiagnosticLogsError(); diagErr != nil {
			slog.Warn("diagnostic database unavailable",
				"event.name", "diagnostic_database_unavailable",
				"error", diagErr)
		}
	}
	router.configureRemoteControlBackendForStartup(codexHome, options)
	router.configureManagedNetworkFromConfig()
	if resolved, err := router.resolveAuthWithLoginRestrictions(codexHome); err == nil && resolved != nil {
		account.ApplyAuthSnapshot(&resolved.Auth)
	}
	router.configureMCPFromConfig()
	// Install the marketplace source policy before any plugin startup task can
	// clone or inspect configured marketplaces (#41953).
	router.configurePluginMarketplacePolicy()
	// Rust #42149: app-server startup synchronizes Git marketplaces selected
	// from the effective merged configuration. If the user's configuration is
	// invalid, Rust keeps the same defaults loader for the activation reload.
	router.startPluginStartupTasks()
	if stateRuntime != nil {
		// Mirrors Rust thread_manager.rs: when background_paginated_rollout_
		// migration is enabled, inspect rollouts on startup and migrate legacy
		// ones in the background.
		MaybeMigrateRolloutsOnStartup(codexHome, stateRuntime, configService)
	}
	// Mirrors Rust thread_manager.rs: local thread store compression starts its
	// background pass on startup when the feature is enabled.
	MaybeSpawnRolloutCompressionOnStartup(codexHome, configService)
	router.modelsRefreshWorker = router.spawnModelsRefreshWorker(modelsRefreshInterval)
	return router
}

// sampleCodeModeProcessMetrics mirrors Rust ThreadManager::
// sample_code_mode_process_metrics (#57841): a host observation that creates no
// thread and no session. Providers without the capability report Unsupported.
func (r *RuntimeRouter) sampleCodeModeProcessMetrics(ctx context.Context) (tool.CodeModeProcessMetricsSample, error) {
	if r == nil || r.services.CodeModeProvider == nil {
		return tool.CodeModeProcessMetricsSample{Kind: tool.CodeModeProcessMetricsUnsupported}, nil
	}
	sampler, ok := r.services.CodeModeProvider.(tool.CodeModeProcessMetricsSampler)
	if !ok {
		return tool.CodeModeProcessMetricsSample{Kind: tool.CodeModeProcessMetricsUnsupported}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return sampler.SampleProcessMetrics(ctx)
}

// newRuntimeCodeModeProcessProvider builds the process-owned code-mode host
// provider. Rust #62476 removed the legacy framed stdio protocol and deprecated
// the code_mode_host_grpc setting, so every launch uses gRPC over stdio and both
// values of that setting are ignored.
func newRuntimeCodeModeProcessProvider(options *RuntimeRouterOptions, program string) tool.CodeModeRemoteProvider {
	var provider tool.CodeModeRemoteProvider = codemode.NewGrpcProcessProvider(program)
	// Rust #58159: LocalServerOutputProvider wraps only Core's built-in
	// providers; injected providers retain control of their session settings.
	if options != nil && features.Enabled(options.FeatureEnablement, "code_mode_host_output_truncation") {
		provider = codemode.NewLocalServerOutputProvider(provider)
	}
	return provider
}

// taskMetrics exposes the router's metrics sink. Startup corruption telemetry
// must record into this instance (Rust #49701).
func (r *RuntimeRouter) taskMetrics() *state.TaskMetrics {
	if r == nil {
		return nil
	}
	return r.metrics
}

// stateDatabaseRecoveryDetails is the upstream app-server guidance shown with
// the rebuilt-database warning (Rust #49701
// `SQLITE_RECOVERY_CONFIG_WARNING_DETAILS`).
const stateDatabaseRecoveryDetails = "Damaged local databases were rebuilt. Saved conversations remain in rollout files and can restore the thread list and history. Some database-only metadata may be unavailable. The original database files were preserved at the backup locations below."

// stateDatabaseRecoveryWarningSummary matches Rust
// `SQLITE_RECOVERY_CONFIG_WARNING_SUMMARY`.
const stateDatabaseRecoveryWarningSummary = "Codex rebuilt its local database"

// stateDBRecoveryNotice mirrors Rust `sqlite_recovery_notice`: one entry per
// recovered database (deduplicated by backup folder), or nil when nothing was
// rebuilt.
func stateDBRecoveryNotice(backups []state.DBRecoveryBackup) *config.ConfigWarningNotification {
	entries := make([]string, 0, len(backups))
	seen := map[string]bool{}
	for _, backup := range backups {
		folder := filepath.Dir(backup.BackupPath)
		if seen[folder] {
			continue
		}
		seen[folder] = true
		entries = append(entries, fmt.Sprintf("Database path: %s\nBackup folder: %s", backup.OriginalPath, folder))
	}
	if len(entries) == 0 {
		return nil
	}
	details := stateDatabaseRecoveryDetails + "\n\n" + strings.Join(entries, "\n\n")
	return &config.ConfigWarningNotification{
		Summary: stateDatabaseRecoveryWarningSummary,
		Details: &details,
	}
}

func (r *RuntimeRouter) StartupError() error {
	if r == nil {
		return errors.New("app-server runtime router is not configured")
	}
	return r.startupErr
}

func resolveDefaultStateRuntime(ctx context.Context, codexHome string, options *RuntimeRouterOptions, sqliteHomeOverride string, logsHomeOverride string, enforceNFSDelete bool) (*state.StateRuntime, bool, error) {
	if options != nil && options.StateRuntime != nil {
		return options.StateRuntime, false, nil
	}
	sqliteConfig, err := state.SqliteConfigForCodexHomeWithOverride(codexHome, sqliteHomeOverride)
	if err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(logsHomeOverride) != "" {
		// Rust #55978 routes logs_2.sqlite to an explicitly configured log_dir
		// unless managed requirements pin sqlite_home. The directory is created
		// lazily when the logs database opens.
		sqliteConfig = sqliteConfig.WithLocalLogsHome(logsHomeOverride)
	}
	sqliteConfig = sqliteConfig.WithNFSDeleteEnforcement(enforceNFSDelete)
	if options != nil && options.DBCorruptionMetrics != nil {
		sqliteConfig = sqliteConfig.WithCorruptionMetrics(options.DBCorruptionMetrics)
		// Rust #49069 records reclamation through the same SQLite telemetry sink.
		// Go's explicit option plumbing must inject the one instance the router
		// already holds, so corruption and reclamation samples share it.
		sqliteConfig = sqliteConfig.WithReclamationMetrics(options.DBCorruptionMetrics)
	}
	runtime, backups, err := initStateRuntimeWithFreshStartOnCorruption(ctx, sqliteConfig, "openai")
	if err != nil {
		return nil, false, fmt.Errorf("failed to initialize sqlite state runtime under %s: %w", sqliteConfig.Home(), err)
	}
	if options != nil {
		// Rust #49701: the startup warning lists every preserved backup location,
		// so it is assembled here where the backups are known.
		options.StateDBRecoveryNotice = stateDBRecoveryNotice(backups)
	}
	if err := state.WaitForRolloutBackfill(ctx, runtime, codexHome, state.RolloutBackfillOptions{}); err != nil {
		_ = runtime.Close()
		return nil, false, fmt.Errorf("failed to complete sqlite rollout backfill under %s: %w", sqliteConfig.Home(), err)
	}
	return runtime, true, nil
}

// initStateRuntimeWithFreshStartOnCorruption returns the runtime plus every
// backup taken while recovering damaged databases, mirroring Rust
// `collect_runtime_db_backups` (upstream 3620b2caf8 / #49701).
func initStateRuntimeWithFreshStartOnCorruption(ctx context.Context, sqliteConfig state.SqliteConfig, defaultProvider string) (*state.StateRuntime, []state.DBRecoveryBackup, error) {
	attempted := map[string]bool{}
	// Damaged databases are rebuilt in two places: inside the pool opener (a
	// confirmable corruption finding) and by this fresh-start fallback. Rust
	// collects both through one task-local collector (upstream 3620b2caf8 /
	// #49701 `collect_runtime_db_backups`), so the opener's backups are recorded
	// here through the shared config.
	collector := &state.DBRecoveryCollector{}
	sqliteConfig = sqliteConfig.WithRecoveryCollector(collector)
	var backups []state.DBRecoveryBackup
	for {
		runtime, err := state.InitStateRuntime(ctx, sqliteConfig, defaultProvider)
		backups = append(backups, collector.Take()...)
		if err == nil {
			return runtime, backups, nil
		}
		databasePath, corrupt := state.RuntimeDBPathForCorruptionError(err)
		if databasePath == "" {
			databasePath = sqliteConfig.StateDBPath()
		}
		blockingHome := false
		if info, statErr := os.Stat(sqliteConfig.Home()); statErr == nil {
			blockingHome = !info.IsDir()
		}
		if !corrupt && !blockingHome {
			return nil, nil, err
		}
		if attempted[databasePath] {
			return nil, nil, fmt.Errorf("failed to initialize sqlite state runtime after moving damaged database file into a backup folder: %w", err)
		}
		attempted[databasePath] = true
		slog.Warn("Codex local database appears damaged; moving it into a backup folder so the app server can rebuild it from saved data",
			"database", databasePath)
		recovered, backupErr := state.BackupDBFilesForFreshStart(&state.DBRecoveryStartupError{
			DatabasePath: databasePath,
			Detail:       err.Error(),
			Source:       err,
		}, time.Time{})
		if backupErr != nil {
			return nil, nil, fmt.Errorf("failed to move damaged sqlite state database files into a backup folder: %v; original error: %w", backupErr, err)
		}
		for _, backup := range recovered {
			slog.Warn("moved damaged Codex local database file", "database", backup.OriginalPath, "backup", backup.BackupPath)
		}
		backups = append(backups, recovered...)
	}
}

func (r *RuntimeRouter) configureManagedNetworkFromConfig() {
	if r == nil || r.services.ManagedNetwork != nil || r.services.Config == nil {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return
	}
	if err := validateManagedNetworkRequirements(r.services.ManagedNetworkRequirements); err != nil {
		slog.Warn("failed to validate managed network requirements", "error", err)
		return
	}
	proxyConfig, shouldStart, err := r.buildManagedNetworkProxyConfig(read.Config)
	if err != nil || !shouldStart {
		if err != nil {
			slog.Warn("failed to build managed network proxy", "error", err)
		}
		return
	}
	baseEnv := map[string]string{}
	for _, item := range os.Environ() {
		key, value, ok := strings.Cut(item, "=")
		if ok && key != "" {
			baseEnv[key] = value
		}
	}
	prepared, err := network.StartProxyManagedNetwork(context.Background(), *proxyConfig, baseEnv)
	if err == nil {
		r.services.ManagedNetwork = prepared
		r.startManagedNetworkReloadWatcher()
	}
}

func (r *RuntimeRouter) configureAnalyticsFromConfig(codexHome string, options *RuntimeRouterOptions) {
	if r == nil || r.services.Analytics != nil || r.services.Config == nil {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return
	}
	cfg := config.NewConfigFromRead(read)
	defaultEnabled := false
	if options != nil {
		defaultEnabled = options.AnalyticsDefaultEnabled
	}
	if !cfg.AnalyticsEnabled(defaultEnabled) {
		return
	}
	backendURL := cfg.ChatGPTBackendURL()
	r.services.Analytics = telemetry.NewAnalyticsEventsClient(telemetry.AnalyticsEventsClientOptions{
		BaseURL:          backendURL.Resolve("", ""),
		HTTPClient:       r.httpClientForConfig(cfg),
		AuthorizeRequest: r.analyticsAuthorizeRequest(codexHome, backendURL),
	})
}

// otelAppServerServiceName mirrors app-server's OTEL_SERVICE_NAME.
const otelAppServerServiceName = "codex-app-server"

// configureOtelMetrics mirrors the app-server's otel_init wiring: build the
// OTEL provider from the effective config, forward the task metrics to its
// metrics client (Rust's sqlite telemetry recorder over the metrics client),
// and record the process start once. Exports stay off unless an OTLP metrics
// exporter is configured and analytics is enabled, so the default Statsig route
// is inert in development builds.
func (r *RuntimeRouter) configureOtelMetrics(codexHome string, options *RuntimeRouterOptions, metrics *state.TaskMetrics) {
	if r == nil || r.services.Config == nil || metrics == nil {
		return
	}
	provider, err := r.buildOtelProvider(codexHome, options)
	if err != nil {
		// Rust fails app-server startup on an OTEL provider error; the Go
		// constructor cannot, so the failure is reported and startup continues
		// without export. The reloader still starts: a build that depends on
		// managed discovery fails before the first Gateway bundle arrives, and
		// that bundle has to be able to complete the build (Rust #66513).
		slog.Warn("failed to build the OTEL provider", "error", err)
	} else {
		r.installOtelProvider(provider, metrics)
	}
	// Rust spawns the reloader next to the initial provider; it rebuilds the
	// exporters after an account change even while no exporter is configured.
	r.startOtelReloader(codexHome, options, metrics)
	r.watchManagedGatewayPolicy(options)
}

// watchManagedGatewayPolicy mirrors Rust #66513's `pending_gateway`: an app
// server that started before managed OAuth discovery completed has to rebuild
// its exporters once that policy becomes active, because the first successful
// Gateway bundle can supply both the discovery and the `[otel]` settings.
// Go fetches the managed bundle on each read instead of watching it, so the
// configuration service announces every applied bundle that changed.
func (r *RuntimeRouter) watchManagedGatewayPolicy(options *RuntimeRouterOptions) {
	if r == nil || r.services.Config == nil || r.services.Config.CloudConfigLoader() == nil {
		// Without a managed source no later bundle can enroll the gateway.
		return
	}
	if options == nil || options.Requirements == nil || !options.Requirements.GatewayEnrolled() {
		return
	}
	r.services.Config.SetManagedBundleAppliedHook(func() { r.wakeOtelReloader() })
}

// buildOtelProvider resolves the latest config into an OTEL provider
// (otel_init::build_provider).
func (r *RuntimeRouter) buildOtelProvider(codexHome string, options *RuntimeRouterOptions) (*telemetry.OtelProvider, error) {
	if r == nil || r.services.Config == nil {
		return nil, nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return nil, err
	}
	defaultAnalyticsEnabled := false
	if options != nil {
		defaultAnalyticsEnabled = options.AnalyticsDefaultEnabled
	}
	// Publish the application policy before the export clients are built: an
	// unpublished handle would fail every export closed.
	networkPolicy, _ := r.refreshApplicationNetworkPolicy()
	// NewConfigFromRead carries the effective values only; the managed
	// requirements decide whether a gateway signal may resolve, so attach the
	// service's current requirements (Rust's Config keeps its layer stack).
	cfg := config.NewConfigFromRead(read)
	if requirements := r.services.Config.Requirements(); requirements != nil {
		cfg.Requirements = requirements.Requirements
	}
	return otelinit.BuildProvider(appServerOtelInitOptions(cfg, codexHome, defaultAnalyticsEnabled, networkPolicy))
}

// appServerOtelInitOptions assembles the app-server's otel_init inputs. The
// gateway OAuth store and the OTel headers helper both resolve under the
// server's own CODEX_HOME, so the router's home is forwarded instead of letting
// them fall back to the process environment (Rust #66513).
func appServerOtelInitOptions(cfg *config.Config, codexHome string, defaultAnalyticsEnabled bool, networkPolicy network.NetworkPolicy) otelinit.Options {
	return otelinit.Options{
		Config:                  cfg,
		ServiceName:             otelAppServerServiceName,
		ServiceVersion:          appServerVersion(),
		DefaultAnalyticsEnabled: defaultAnalyticsEnabled,
		NetworkPolicy:           networkPolicy,
		CodexHome:               codexHome,
	}
}

// installOtelProvider publishes a provider's pipelines: the task metrics
// exporter, the exported log records, and the request tracer. A nil provider
// records that tracing is off and removes the previously installed tracer.
func (r *RuntimeRouter) installOtelProvider(provider *telemetry.OtelProvider, metrics *state.TaskMetrics) {
	if r == nil {
		return
	}
	r.otelProviderMu.Lock()
	r.otelProvider = provider
	r.otelProviderMu.Unlock()
	// Rust #57657: a reload that disables tracing must also remove the
	// previous tracer instead of leaving its spans recording forever, so the
	// request tracer is installed (or cleared) before the nil-provider guard.
	if r.services.ThreadRouter != nil {
		var tracer *telemetry.Tracer
		if provider != nil {
			tracer = provider.Tracer()
		}
		r.services.ThreadRouter.SetTracer(tracer)
		// Rust #62320: the MCP catalog spans record through the same tracer.
		mcp.SetCatalogTracer(mcpCatalogTracerFor(tracer))
	}
	if provider == nil {
		return
	}
	if provider.Metrics() != nil {
		if metrics != nil {
			metrics.SetExporter(provider.Metrics())
		}
		telemetry.RecordProcessStartOnce(provider.Metrics(), otelAppServerServiceName)
	}
	// Rust installs the reloadable OTEL log layer on the app-server's tracing
	// subscriber; Go chains an slog handler around the current default handler
	// so the process's log records reach the exporter without dropping the
	// handlers installed before it (the sqlite log handler wraps the same way).
	if logsHandler := provider.LogsHandler(state.SlogTerminalHandler()); logsHandler != nil {
		slog.SetDefault(slog.New(logsHandler))
	}
}

// currentOtelProvider returns the installed provider, or nil when tracing,
// logging, and metrics export are all off.
func (r *RuntimeRouter) currentOtelProvider() *telemetry.OtelProvider {
	if r == nil {
		return nil
	}
	r.otelProviderMu.RLock()
	defer r.otelProviderMu.RUnlock()
	return r.otelProvider
}

// startOtelReloader mirrors app-server/src/otel_reloader.rs::spawn: after an
// account change the exporters are rebuilt from the latest config and the
// previous provider is shut down in the background. Rust waits out the account
// handlers that install the new cloud loader before the config is re-read.
func (r *RuntimeRouter) startOtelReloader(codexHome string, options *RuntimeRouterOptions, metrics *state.TaskMetrics) {
	if r == nil {
		return
	}
	r.otelReloadMu.Lock()
	if r.otelReloadStop != nil {
		r.otelReloadMu.Unlock()
		return
	}
	stop := make(chan struct{})
	r.otelReloadStop = stop
	wake := r.otelReloadWake
	if wake == nil {
		wake = make(chan struct{}, 1)
		r.otelReloadWake = wake
	}
	r.otelReloadMu.Unlock()
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-wake:
			}
			// Account handlers install the new cloud loader after publishing
			// auth changes.
			select {
			case <-stop:
				return
			case <-time.After(otelReloadDelay):
			}
			r.reloadOtelProvider(codexHome, options, metrics)
		}
	}()
}

// otelReloadDelay mirrors otel_reloader's post-auth-change sleep.
const otelReloadDelay = 50 * time.Millisecond

// wakeOtelReloader coalesces a reload request without blocking the caller or
// losing a request that races the reloader goroutine.
func (r *RuntimeRouter) wakeOtelReloader() {
	if r == nil {
		return
	}
	r.otelReloadMu.Lock()
	reloadWake := r.otelReloadWake
	r.otelReloadMu.Unlock()
	if reloadWake == nil {
		return
	}
	select {
	case reloadWake <- struct{}{}:
	default:
	}
}

// reloadOtelProvider rebuilds and installs the provider, then shuts the
// previous one down in the background (Rust's spawn_blocking shutdown).
func (r *RuntimeRouter) reloadOtelProvider(codexHome string, options *RuntimeRouterOptions, metrics *state.TaskMetrics) {
	if r == nil {
		return
	}
	next, err := r.buildOtelProvider(codexHome, options)
	if err != nil {
		slog.Warn("failed to rebuild telemetry exporters after account change", "error", err)
		return
	}
	previous := r.currentOtelProvider()
	r.installOtelProvider(next, metrics)
	if previous != nil {
		go func() {
			if err := previous.Shutdown(context.Background()); err != nil {
				slog.Warn("failed to shut down the previous telemetry exporters", "error", err)
			}
		}()
	}
	slog.Info("reloaded telemetry exporters after account change", "event.name", "codex.app_server.otel_reloaded")
}

// authChangeChannel returns the channel closed on the next auth change, or a
// channel that never fires while the router is closing.
func (r *RuntimeRouter) authChangeChannel() <-chan struct{} {
	r.authRevisionMu.Lock()
	defer r.authRevisionMu.Unlock()
	return r.authChanged
}

// stopOtelReloader ends the reloader goroutine at router close.
func (r *RuntimeRouter) stopOtelReloader() {
	if r == nil {
		return
	}
	r.otelReloadMu.Lock()
	defer r.otelReloadMu.Unlock()
	if r.otelReloadStop != nil {
		close(r.otelReloadStop)
		r.otelReloadStop = nil
	}
}

// SetRequestTransport stamps the transport name the request span reports
// (Rust's `rpc.transport`). Transports call this when they serve a router; an
// in-process router keeps the "in-process" default.
func (r *RuntimeRouter) SetRequestTransport(transport string) {
	if r == nil {
		return
	}
	r.requestTransport = strings.TrimSpace(transport)
	if r.services.ThreadRouter != nil {
		r.services.ThreadRouter.SetRequestTransport(transport)
	}
}

// requestTracer reports the tracer the app-server installed, or nil when the
// tracing pipeline is disabled.
func (r *RuntimeRouter) requestTracer() *telemetry.Tracer {
	provider := r.currentOtelProvider()
	if provider == nil {
		return nil
	}
	return provider.Tracer()
}

// requestSpanKey identifies one in-flight transport request.
type requestSpanKey struct {
	connectionID string
	requestID    string
}

// registerRequestSpan keeps the open request span reachable while its request is
// dispatched (Rust's OutgoingMessageSender::register_request_context).
func (r *RuntimeRouter) registerRequestSpan(request *Request, span *telemetry.Span) {
	if r == nil || request == nil || span == nil {
		return
	}
	r.requestSpansMu.Lock()
	defer r.requestSpansMu.Unlock()
	if r.requestSpans == nil {
		r.requestSpans = map[requestSpanKey]*telemetry.Span{}
	}
	r.requestSpans[requestSpanKey{connectionID: request.normalizedConnectionID(), requestID: request.ID.String()}] = span
}

// unregisterRequestSpan drops the request's span once it has been dispatched.
func (r *RuntimeRouter) unregisterRequestSpan(request *Request) {
	if r == nil || request == nil {
		return
	}
	r.requestSpansMu.Lock()
	defer r.requestSpansMu.Unlock()
	delete(r.requestSpans, requestSpanKey{connectionID: request.normalizedConnectionID(), requestID: request.ID.String()})
}

// openRequestSpan returns the request's in-flight span, or nil when the request
// carries none (tracing off, or a caller that bypassed Handle).
func (r *RuntimeRouter) openRequestSpan(request *Request) *telemetry.Span {
	if r == nil || request == nil {
		return nil
	}
	r.requestSpansMu.Lock()
	defer r.requestSpansMu.Unlock()
	return r.requestSpans[requestSpanKey{connectionID: request.normalizedConnectionID(), requestID: request.ID.String()}]
}

// requestSpanTrace reports the W3C trace context of the request's span
// (Rust's RequestContext::request_trace), or nil when the request was not
// traced.
func (r *RuntimeRouter) requestSpanTrace(request *Request) *protocol.W3CTraceContext {
	if r == nil || request == nil {
		return nil
	}
	r.requestSpansMu.Lock()
	span := r.requestSpans[requestSpanKey{connectionID: request.normalizedConnectionID(), requestID: request.ID.String()}]
	r.requestSpansMu.Unlock()
	if span == nil {
		return nil
	}
	traceparent, tracestate, ok := span.W3CTraceContext()
	if !ok {
		return nil
	}
	return &protocol.W3CTraceContext{Traceparent: traceparent, Tracestate: tracestate}
}

func (r *RuntimeRouter) analyticsAuthorizeRequest(codexHome string, backendURL config.ChatGPTBackendURL) telemetry.AnalyticsAuthorizeRequestFunc {
	return func(ctx context.Context, request *http.Request, body []byte) (bool, error) {
		if r == nil {
			return false, nil
		}
		resolved, err := r.resolveAuthWithLoginRestrictions(codexHome)
		if err != nil || resolved == nil {
			return false, err
		}
		if !authUsesCodexBackend(&resolved.Auth) {
			return false, nil
		}
		// Rust #57178 resolves the analytics destination from the same auth that
		// signs the request, so a credential-dependent host cannot mismatch.
		if request != nil && request.URL != nil {
			target := strings.TrimRight(backendURL.Resolve(resolved.Auth.Mode(), resolved.Auth.OpenAIAPIKey), "/") + "/codex/analytics-events/events"
			if parsed, parseErr := url.Parse(target); parseErr == nil {
				request.URL.Scheme = parsed.Scheme
				request.URL.Host = parsed.Host
				request.URL.Path = parsed.Path
				request.Host = ""
			}
		}
		headers, err := model.AuthHeadersFromAuth(resolved.Auth)
		if err != nil {
			return false, err
		}
		if err := headers.Apply(ctx, request, body); err != nil {
			return false, err
		}
		return true, nil
	}
}

func newRemoteControlManagerForStartup(codexHome string, options *RuntimeRouterOptions) *remotecontrol.Manager {
	installationID := ""
	if options != nil && strings.TrimSpace(options.RemoteControlInstallationID) != "" {
		installationID = strings.TrimSpace(options.RemoteControlInstallationID)
	} else if strings.TrimSpace(codexHome) != "" {
		if id, err := install.ResolveInstallationID(codexHome); err == nil {
			installationID = id
		}
	}
	manager := remotecontrol.NewManager("codex", installationID)
	if options == nil {
		return manager
	}
	switch options.RemoteControlStartupMode {
	case RemoteControlStartupEnabledEphemeral:
		manager.Enable(&remotecontrol.EnableParams{Ephemeral: true})
	case RemoteControlStartupDisabledEphemeral:
		manager.Disable(&remotecontrol.DisableParams{Ephemeral: true})
	}
	return manager
}

func (r *RuntimeRouter) configureRemoteControlBackendForStartup(codexHome string, options *RuntimeRouterOptions) {
	if r == nil {
		return
	}
	if backend := r.remoteControlManagerBackend(codexHome, options); backend != nil {
		r.requireRemote().ConfigureBackend(backend)
	}
}

func (r *RuntimeRouter) remoteControlManagerBackend(codexHome string, options *RuntimeRouterOptions) *remotecontrol.ManagerBackendOptions {
	if options == nil {
		return nil
	}
	explicitBackend := options.RemoteControlBackendEnabled ||
		options.RemoteControlEnrollmentStore != nil ||
		options.RemoteControlAuthLoader != nil ||
		options.RemoteControlAuthRecovery != nil ||
		strings.TrimSpace(options.RemoteControlURL) != "" ||
		options.RemoteControlServerAPIOptions != nil ||
		options.RemoteControlAppServerClientName != nil
	if !explicitBackend {
		return nil
	}
	store := options.RemoteControlEnrollmentStore
	closeStoreOnClose := false
	if store == nil && strings.TrimSpace(codexHome) != "" {
		if opened, err := remotecontrol.OpenEnrollmentStore(remotecontrol.RemoteControlStateDBPath(codexHome)); err == nil {
			store = opened
			closeStoreOnClose = true
			_ = store.EnsureSchema(context.Background())
		}
	}
	authLoader := options.RemoteControlAuthLoader
	if authLoader == nil && strings.TrimSpace(codexHome) != "" {
		authLoader = remotecontrol.NewRemoteControlAuthLoaderForCodexHome(codexHome)
	}
	// Rust #60073: every remote-control request re-reads the runtime slot, so
	// binding the slot to the captured login is what makes rotation take
	// effect without reloading the connection. Nil keeps the actor bearer.
	authLoader = remotecontrol.WithRuntimeAuth(authLoader, r.remoteControlRuntimeAuthSelection())
	authRecovery, authRecoveryReset, authRecoveryChanged := r.remoteControlAuthRecovery(codexHome, options)
	remoteControlURL := strings.TrimSpace(options.RemoteControlURL)
	if remoteControlURL == "" {
		remoteControlURL = config.DefaultChatGPTBaseURL
	}
	// Rust #47410: remote-control enrollment and server requests honor the
	// application network policy, so a managed restriction also covers the
	// remote-control backend. A caller-supplied doer is kept as-is.
	serverAPIOptions := &remotecontrol.ServerAPIOptions{}
	if options.RemoteControlServerAPIOptions != nil {
		cloned := *options.RemoteControlServerAPIOptions
		serverAPIOptions = &cloned
	}
	if serverAPIOptions.HTTPClient == nil {
		serverAPIOptions.HTTPClient = r.remoteControlHTTPDoer()
	}
	websocketHTTPClient := r.remoteControlWebsocketHTTPClient()
	return &remotecontrol.ManagerBackendOptions{
		RemoteControlURL:    remoteControlURL,
		Store:               store,
		CloseStoreOnClose:   closeStoreOnClose,
		AuthLoader:          authLoader,
		AuthRecovery:        authRecovery,
		AuthRecoveryReset:   authRecoveryReset,
		AuthRecoveryChanged: authRecoveryChanged,
		ServerAPIOptions:    serverAPIOptions,
		WebsocketHTTPClient: websocketHTTPClient,
		AppServerClientName: options.RemoteControlAppServerClientName,
	}
}

func (r *RuntimeRouter) remoteControlAuthRecovery(codexHome string, options *RuntimeRouterOptions) (remotecontrol.RemoteControlAuthRecovery, func(), func() bool) {
	if options != nil && options.RemoteControlAuthRecovery != nil {
		return options.RemoteControlAuthRecovery, nil, nil
	}
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return nil, nil, nil
	}
	controller := remotecontrol.NewUnauthorizedRecoveryControllerForCodexHome(codexHome, &remotecontrol.UnauthorizedRecoveryOptions{
		ExternalRefresh: r.remoteControlExternalAuthRecovery,
		Observer:        remoteControlAuthRecoveryLogObserver,
	})
	return controller.Recover, controller.Reset, controller.ConsumeAuthStateChanged
}

func remoteControlAuthRecoveryLogObserver(event remotecontrol.RemoteControlAuthRecoveryEvent) {
	attrs := []any{
		"mode", event.Mode,
		"step", event.Step,
		"unavailable_reason", event.UnavailableReason,
	}
	if event.AuthStateChanged != nil {
		attrs = append(attrs, "auth_state_changed", *event.AuthStateChanged)
	}
	if event.Err != nil {
		attrs = append(attrs, "error", event.Err)
		slog.Warn("remote control unauthorized recovery failed", attrs...)
		return
	}
	slog.Info("remote control unauthorized recovery step", attrs...)
}

func (r *RuntimeRouter) remoteControlExternalAuthRecovery(ctx context.Context, previous *remotecontrol.RemoteControlConnectionAuth) (*remotecontrol.RemoteControlConnectionAuth, bool, error) {
	if r == nil {
		return nil, false, fmt.Errorf("%w: runtime router is nil", ErrInvalidRequest)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, remoteControlExternalAuthRecoveryTimeout)
		defer cancel()
	}
	previousAccountID := ""
	if previous != nil {
		previousAccountID = previous.AccountID
	}
	response, err := r.externalAuthRefresh(ctx, &model.ExternalAuthRefreshRequest{
		Reason:            model.ExternalAuthRefreshUnauthorized,
		PreviousAccountID: previousAccountID,
	})
	if err != nil {
		return nil, false, err
	}
	snapshot := auth.FromChatGPTAuthTokens(response.AccessToken, response.ChatGPTAccountID, response.ChatGPTPlanType)
	recovered, err := remotecontrol.NewRemoteControlConnectionAuthFromSnapshot(&snapshot)
	if err != nil {
		return nil, false, err
	}
	// The recovered connection belongs to the same login lifetime, so it must
	// keep the runtime slot it was captured with; dropping it would silently
	// fall back to the actor bearer after one unauthorized recovery (Rust
	// #60073).
	if previous != nil {
		recovered.RuntimeAuth = previous.RuntimeAuth
	}
	return recovered, true, nil
}

// remoteControlRuntimeAuthSelection binds the remote-control backend to the
// runtime credentials of the current configuration, or returns nil when runtime
// auth is off or the provider supplies its own credential (Rust #60073).
func (r *RuntimeRouter) remoteControlRuntimeAuthSelection() *remotecontrol.RuntimeAuthSelection {
	if r == nil {
		return nil
	}
	cfg := r.effectiveConfigForSessionTelemetry()
	if cfg == nil {
		return nil
	}
	provider := runtimeauth.ProviderForHarness(r.codexHomeForRollout(), cfg.Values, cfg.FeatureSettings(), cfg.ChatGPTBaseURL(), "codex-go")
	if provider == nil || provider.Manager == nil {
		return nil
	}
	slot := &remotecontrol.RuntimeAuthSlot{}
	if err := slot.Set(provider.Manager); err != nil {
		return nil
	}
	return &remotecontrol.RuntimeAuthSelection{Slot: slot, Mode: provider.Mode}
}

func remoteControlDisabledByRequirements(options *RuntimeRouterOptions) bool {
	if options == nil {
		return false
	}
	if options.RemoteControlDisabledByRequirements {
		return true
	}
	return options.Requirements != nil &&
		options.Requirements.AllowRemoteControl != nil &&
		!*options.Requirements.AllowRemoteControl
}

func (r *RuntimeRouter) Handle(request *Request) *Response {
	if err := request.Validate(); err != nil {
		if request == nil {
			return ErrorResponse(RequestID{}, -32600, err.Error(), nil)
		}
		return ErrorResponse(request.ID, requestValidationErrorCode(err), err.Error(), nil)
	}
	// Rust records an `app_server.request` span per transport request
	// (app_server_tracing.rs::request_span), wrapping the dispatch below, and
	// keeps its context reachable for the turn it starts.
	if span := startRequestSpan(r.requestTracer(), request, r.requestTransport); span != nil {
		r.registerRequestSpan(request, span)
		defer func() {
			r.unregisterRequestSpan(request)
			span.End()
		}()
	}
	result, err := r.dispatch(request)
	if err != nil {
		return ErrorResponse(request.ID, runtimeErrorCode(err), err.Error(), jsonRPCErrorData(err))
	}
	return OK(request.ID, result)
}

func (r *RuntimeRouter) ConnectionClosed(connectionID string) {
	connectionID = normalizeConnectionID(connectionID)
	if r == nil {
		return
	}
	// Rust #50380: a request that outlives its connection must not attach a
	// listener for it later; record the closure so the completion path can
	// leave the thread unsubscribed and idle-unloadable.
	r.markConnectionClosed(connectionID)
	r.pendingGoalMu.Lock()
	delete(r.pendingGoalByConn, connectionID)
	r.pendingGoalMu.Unlock()
	if r.networkApproval != nil {
		r.networkApproval.cancelPendingForConnection(connectionID)
	}
	r.clearConnectionSubscriptions(connectionID)
	r.clearConnectionClientInfo(connectionID)
	r.clearConnectionDeliveryPolicy(connectionID)
	r.requireServerRequests().DisableHumanApprovalConnection(connectionID)
	r.clearConnectionRequestAttestation(connectionID)
	r.clearConnectionMCPOpenAIForm(connectionID)
	r.clearConnectionMCPStandardFormInput(connectionID)
	r.releaseUserVerificationConnection(connectionID)
	r.cancelThreadSamplesForConnection(connectionID)
	r.cancelThreadSearchesForConnection(connectionID)
	if r.mcpEventStreams != nil {
		r.mcpEventStreams.stopConnection(connectionID)
	}
	r.syncMCPOpenAIFormElicitationCapability()
	r.syncMCPStandardFormInputCapability()
	if r.services.CommandExec != nil {
		r.services.CommandExec.ConnectionClosed(connectionID)
	}
	if r.services.Processes != nil {
		r.services.Processes.ConnectionClosed(connectionID)
	}
	if r.services.FS != nil {
		r.services.FS.ConnectionClosed(connectionID)
	}
	if r.services.ServerRequests != nil {
		r.services.ServerRequests.RejectPending(connectionID, ErrServerRequestConnectionClosed)
	}
}

func (r *RuntimeRouter) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		// The embedded TUI never reports a transport close, so retiring the
		// router is the closure signal for the default connection.
		r.markConnectionClosed(defaultRequestConnectionID)
		r.closeErr = r.close()
	})
	return r.closeErr
}

// BeginDraining closes turn admission while leaving active turns running, so a
// transport can stop accepting new work before waiting for its in-flight
// requests and only then tear the turns down (Rust #43959).
func (r *RuntimeRouter) BeginDraining() {
	if r == nil || r.threads == nil {
		return
	}
	r.threads.BeginDraining()
}

func (r *RuntimeRouter) close() error {
	r.agentWakeShutdown.Store(true)
	r.BeginDraining()
	r.cancelServerRequestReplays()
	r.closeGuardianV3Host()
	// Rust #59725: graceful shutdown waits for outstanding host outcome handoffs
	// before thread-stop hooks and service teardown run.
	r.waitAgentTurnOutcomes()
	r.stopEmptyRemoteSkillWatches()
	r.stopThreadIdleLifecycle()
	r.modelsRefreshWorker.shutdown()
	r.stopModelListWatch()
	// A managed daemon's recovery snapshot must be taken while its turns are
	// still live: BeginShutdown below cancels them, and the interrupted turns
	// only exist before that (Rust app-server/src/lib.rs takes the snapshot on
	// the shutdown path; request_processors/daemon_snapshot.rs reads the active
	// turn).
	r.contributeDaemonRecoverySnapshot()
	r.closeShellSnapshots()
	{
		messageBoardCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.messageBoardMCP.Close(messageBoardCtx)
		cancel()
	}
	if r.codexHomeScanCancel != nil {
		r.codexHomeScanCancel()
	}
	r.memoryStartupMu.Lock()
	r.memoryStartupClosing = true
	if r.memoryStartupCancel != nil {
		r.memoryStartupCancel()
	}
	r.memoryStartupMu.Unlock()
	if r.remoteControlOpsCancel != nil {
		r.remoteControlOpsCancel()
	}
	r.realtimeOpsMu.Lock()
	r.realtimeOpsClosing = true
	if r.realtimeOpsCancel != nil {
		r.realtimeOpsCancel()
	}
	r.realtimeOpsMu.Unlock()
	activeTurns := r.threads.BeginShutdown()
	for _, active := range activeTurns {
		if active == nil {
			continue
		}
		if active.Cancel != nil {
			active.Cancel()
		}
		if active.TurnID == "" {
			continue
		}
		r.completeAbandonedCommandApprovalsForTurn(active.ThreadID, active.TurnID)
		if r.networkApproval != nil {
			r.networkApproval.cancelPendingForTurn(active.ThreadID, active.TurnID)
			r.networkApproval.clearActiveCallsForTurn(active.ThreadID, active.TurnID)
		}
		r.clearPendingUnifiedExecItems(active.ThreadID, active.TurnID)
		_, _ = r.requireTurns().Interrupt(&turn.TurnInterruptParams{ThreadID: active.ThreadID, TurnID: active.TurnID})
		analytics := analyticsContextFromActiveRuntimeTurn(active)
		// Rust #49475: abort callbacks complete before the terminal event.
		r.runInterruptHook(active)
		if active.Params != nil && turnStartReviewRuntime(active.Params) {
			r.finishReviewRuntimeInterrupted(active.ThreadID, active.TurnID, active.StartedAtMS, analytics)
		} else {
			r.finishTurnInterruptedAnalytics(active.ThreadID, active.TurnID, active.StartedAtMS, analytics, turnAbortReasonInterrupted)
		}
		active.SamplingInterrupt.Finish()
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	waitErr := r.threads.WaitForTurnWorkers(waitCtx)
	cancelWait()
	// Rust #64349 keeps a shutdown token on each abandoned approval write. Seal
	// admission only after turn workers have dropped their remaining owners,
	// then wait before any history writers below are closed.
	r.closeAndDrainCommandApprovalPublications()
	memoryWaitErr := waitForWaitGroup(&r.memoryStartupWG, 5*time.Second)
	if waitErr == nil {
		waitErr = memoryWaitErr
	}
	realtimeWaitErr := waitForWaitGroup(&r.realtimeOpsWG, 5*time.Second)
	if waitErr == nil {
		waitErr = realtimeWaitErr
	}
	r.cancelAllAccountLoginRuntimes()
	r.runLoadedSessionEndHooks()
	if r.services.Account != nil {
		r.services.Account.CancelActiveLogins()
	}
	closeErr := waitErr
	for _, notification := range r.threads.ShutdownStatuses() {
		r.notifyThreadStatus(notification)
	}
	r.threads.ClearSubscriptions()
	r.threads.ClearEphemeralRecords()
	r.discardAllRuntimeAgentMessages()
	// Every live session's `session_loop` span closes with the router (Rust ends
	// them when the sessions' submission loops terminate).
	r.endAllThreadSessionSpans()
	if r.services.ThreadRouter != nil {
		if err := r.services.ThreadRouter.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if r.services.Realtime != nil {
		realtimeCtx, cancelRealtime := context.WithTimeout(context.Background(), 5*time.Second)
		if err := r.services.Realtime.Shutdown(realtimeCtx); err != nil && closeErr == nil {
			closeErr = err
		}
		cancelRealtime()
	}
	if closer, ok := r.services.Analytics.(interface{ Close() error }); ok && closer != nil {
		if err := closer.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if r.services.Remote != nil {
		if err := r.services.Remote.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if r.services.Skills != nil {
		if err := r.services.Skills.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if r.services.Plugins != nil {
		r.services.Plugins.CloseNonCuratedCacheRefresh()
	}
	if r.services.UnifiedExec != nil {
		if err := r.services.UnifiedExec.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if err := r.closeCodeModeRuntimes(); err != nil && closeErr == nil {
		closeErr = err
	}
	if r.services.CodeModeProvider != nil {
		if closer, ok := r.services.CodeModeProvider.(interface{ Close() error }); ok {
			if err := closer.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
	}
	if r.mcpRuntimes != nil {
		if err := r.mcpRuntimes.close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if r.mcpEventStreams != nil {
		r.mcpEventStreams.clear()
	}
	if r.services.MCP != nil {
		if err := r.services.MCP.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if err := r.closeManagedNetworkReloadWatcher(); err != nil && closeErr == nil {
		closeErr = err
	}
	if err := r.closeThreadManagedNetworks(); err != nil && closeErr == nil {
		closeErr = err
	}
	if r.services.ManagedNetwork != nil {
		if err := r.services.ManagedNetwork.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	if r.services.CloseLogDBInstallation && r.services.LogDBInstallation != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := r.services.LogDBInstallation.Close(closeCtx); err != nil && closeErr == nil {
			closeErr = err
		}
		cancel()
	}
	if r.services.CloseStateRuntime && r.services.StateRuntime != nil {
		if err := r.services.StateRuntime.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	r.stopOtelReloader()
	if provider := r.currentOtelProvider(); provider != nil {
		otelCtx, cancelOtel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := provider.Shutdown(otelCtx); err != nil && closeErr == nil {
			closeErr = err
		}
		cancelOtel()
	}
	return closeErr
}

func (r *RuntimeRouter) runLoadedSessionEndHooks() {
	if r == nil {
		return
	}
	for _, threadID := range r.requireThreadStatus().LoadedThreadIDs() {
		record, err := r.threadRecord(session.ThreadID(threadID), true, true)
		if err != nil || record == nil {
			continue
		}
		r.runSessionEndHookOnce(cloneRuntimeSessionRecord(record), "other")
	}
}

func (r *RuntimeRouter) rememberConnectionClientInfo(connectionID string, info ClientInfo) bool {
	if r == nil {
		return false
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	if r.clientInfo == nil {
		r.clientInfo = map[string]ClientInfo{}
	}
	if _, exists := r.clientInfo[connectionID]; exists {
		return false
	}
	// A successful initialize reopens the connection: a transport id reused
	// after cleanup is live again.
	delete(r.closedConnections, connectionID)
	r.clientInfo[connectionID] = info
	return true
}

// rememberConnectionDeliveryPolicy publishes the connection's single delivery
// policy. Rust publishes it after the server attempts to queue the initialize
// reply; Go records it with the initialize bookkeeping and buffers every
// startup notification until the transport flushed that reply.
func (r *RuntimeRouter) rememberConnectionDeliveryPolicy(connectionID string, capabilities *InitializeCapabilities) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	policy := newConnectionDeliveryPolicy(capabilities)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	if r.deliveryPolicies == nil {
		r.deliveryPolicies = map[string]*connectionDeliveryPolicy{}
	}
	r.deliveryPolicies[connectionID] = policy
}

// openConnectionBroadcasts admits a registered connection to broadcast
// delivery (Rust OpenBroadcasts::open).
func (r *RuntimeRouter) openConnectionBroadcasts(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.RLock()
	policy := r.deliveryPolicies[connectionID]
	r.clientInfoMu.RUnlock()
	policy.openBroadcasts()
}

// connectionBroadcastsOpen reports whether a connection may receive broadcasts.
// A connection without a published policy has not initialized yet and keeps the
// in-process broadcast behavior (Rust #65738 broadcasts_open).
func (r *RuntimeRouter) connectionBroadcastsOpen(connectionID string) bool {
	policy := r.connectionDeliveryPolicyFor(connectionID)
	if policy == nil {
		return true
	}
	return policy.broadcastsAreOpen()
}

// connectionDeliveryPolicyFor returns the published policy for a connection.
func (r *RuntimeRouter) connectionDeliveryPolicyFor(connectionID string) *connectionDeliveryPolicy {
	if r == nil {
		return nil
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	return r.deliveryPolicies[connectionID]
}

func (r *RuntimeRouter) rememberConnectionMCPOpenAIForm(connectionID string, capabilities *InitializeCapabilities) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	enabled := capabilities != nil && capabilities.MCPServerOpenAIFormElicitation
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	if r.mcpOpenAIForm == nil {
		r.mcpOpenAIForm = map[string]bool{}
	}
	r.mcpOpenAIForm[connectionID] = enabled
}

func (r *RuntimeRouter) rememberConnectionMCPStandardFormInput(connectionID string, capabilities *InitializeCapabilities) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	enabled := capabilities != nil && capabilities.MCPServerStandardFormInput
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	if r.mcpStandardFormInput == nil {
		r.mcpStandardFormInput = map[string]bool{}
	}
	r.mcpStandardFormInput[connectionID] = enabled
}

// rememberConnectionUserVerification mirrors Rust #44613's initialize projection:
// only the embedded TUI and the local Codex Desktop stdio host may receive the
// native verification extension. Client names never opt another transport in.
func (r *RuntimeRouter) rememberConnectionUserVerification(connectionID string, info ClientInfo, capabilities *InitializeCapabilities) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	enabled := r.userVerificationEligible(info, capabilities)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	if r.userVerification == nil {
		r.userVerification = map[string]bool{}
	}
	r.userVerification[connectionID] = enabled
}

func (r *RuntimeRouter) userVerificationEligible(info ClientInfo, capabilities *InitializeCapabilities) bool {
	if r == nil || capabilities == nil || !capabilities.ExperimentalAPI {
		return false
	}
	name := info.Name
	transport := strings.ToLower(strings.TrimSpace(r.requestTransport))
	if transport == "" {
		transport = "in-process"
	}
	if !((transport == "in-process" && name == "codex-tui") ||
		(transport == "stdio" && name == "Codex Desktop")) {
		return false
	}
	return userVerificationDeviceSupported(r.services.UserVerificationProvider)
}

func (r *RuntimeRouter) rememberConnectionRequestAttestation(connectionID string, capabilities *InitializeCapabilities) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	enabled := capabilities != nil && capabilities.RequestAttestation
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	if r.requestAttestation == nil {
		r.requestAttestation = map[string]bool{}
	}
	r.requestAttestation[connectionID] = enabled
}

// markConnectionClosed records a transport closure so a request that finishes
// after connection cleanup does not subscribe the dead connection (Rust #50380).
func (r *RuntimeRouter) markConnectionClosed(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	if r.closedConnections == nil {
		r.closedConnections = map[string]bool{}
	}
	r.closedConnections[connectionID] = true
}

// connectionClosed reports whether the transport already reported this
// connection closed.
func (r *RuntimeRouter) connectionClosed(connectionID string) bool {
	if r == nil {
		return false
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	return r.closedConnections[connectionID]
}

func (r *RuntimeRouter) clearConnectionClientInfo(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	delete(r.clientInfo, connectionID)
}

func (r *RuntimeRouter) clearConnectionDeliveryPolicy(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	delete(r.deliveryPolicies, connectionID)
}

func (r *RuntimeRouter) clearConnectionMCPOpenAIForm(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	delete(r.mcpOpenAIForm, connectionID)
}

func (r *RuntimeRouter) clearConnectionMCPStandardFormInput(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	delete(r.mcpStandardFormInput, connectionID)
}

func (r *RuntimeRouter) clearConnectionUserVerification(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	delete(r.userVerification, connectionID)
}

// releaseUserVerificationConnection stops routing native verification to a
// connection whose transport closed and cancels the ceremonies it owned.
// Rust releases this ownership when the transport closes, before unrelated RPC
// handlers finish draining, so a live host can own the next request (#43715).
func (r *RuntimeRouter) releaseUserVerificationConnection(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clearConnectionUserVerification(connectionID)
	if r.services.ServerRequests != nil {
		r.services.ServerRequests.CancelVerificationPending(connectionID, context.Canceled)
	}
	r.syncMCPUserVerificationCapability()
}

func (r *RuntimeRouter) clearConnectionRequestAttestation(connectionID string) {
	if r == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.Lock()
	defer r.clientInfoMu.Unlock()
	delete(r.requestAttestation, connectionID)
}

func (r *RuntimeRouter) connectionClientInfo(connectionID string) (ClientInfo, bool) {
	if r == nil {
		return ClientInfo{}, false
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	info, ok := r.clientInfo[connectionID]
	return info, ok
}

func (r *RuntimeRouter) connectionExperimentalAPIDisabled(connectionID string) bool {
	if r == nil {
		return false
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	policy, ok := r.deliveryPolicies[connectionID]
	return ok && !policy.experimentalAPI
}

func (r *RuntimeRouter) connectionExperimentalAPI(connectionID string) *bool {
	if r == nil {
		return nil
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	policy, ok := r.deliveryPolicies[connectionID]
	if !ok {
		return nil
	}
	enabled := policy.experimentalAPI
	return &enabled
}

func (r *RuntimeRouter) anyConnectionMCPOpenAIFormElicitation() bool {
	if r == nil {
		return false
	}
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	for _, enabled := range r.mcpOpenAIForm {
		if enabled {
			return true
		}
	}
	return false
}

func (r *RuntimeRouter) anyConnectionMCPStandardFormInput() bool {
	if r == nil {
		return false
	}
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	for _, enabled := range r.mcpStandardFormInput {
		if enabled {
			return true
		}
	}
	return false
}

func (r *RuntimeRouter) anyConnectionUserVerification() bool {
	if r == nil {
		return false
	}
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	for _, enabled := range r.userVerification {
		if enabled {
			return true
		}
	}
	return false
}

// userVerificationConnection returns the eligible connection that owns native
// verification requests. The stdio and websocket transports create one router
// per peer; a shared router still routes to exactly one trusted connection.
func (r *RuntimeRouter) userVerificationConnection() string {
	if r == nil {
		return ""
	}
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	connectionIDs := make([]string, 0, len(r.userVerification))
	for connectionID, enabled := range r.userVerification {
		if enabled {
			connectionIDs = append(connectionIDs, connectionID)
		}
	}
	sort.Strings(connectionIDs)
	if len(connectionIDs) == 0 {
		return ""
	}
	return connectionIDs[0]
}

func (r *RuntimeRouter) syncMCPOpenAIFormElicitationCapability() {
	if r == nil {
		return
	}
	enabled := r.anyConnectionMCPOpenAIFormElicitation()
	if r.services.MCP != nil {
		r.services.MCP.SetOpenAIFormElicitationEnabled(enabled)
	}
	if r.mcpRuntimes != nil {
		r.mcpRuntimes.setOpenAIFormElicitationEnabled(enabled)
	}
	r.prewarmLoadedMCPThreads()
}

func (r *RuntimeRouter) syncMCPUserVerificationCapability() {
	if r == nil {
		return
	}
	enabled := r.anyConnectionUserVerification()
	if r.services.MCP != nil {
		r.services.MCP.SetUserVerificationEnabled(enabled)
	}
	if r.mcpRuntimes != nil {
		r.mcpRuntimes.setUserVerificationEnabled(enabled)
	}
	r.prewarmLoadedMCPThreads()
}

func (r *RuntimeRouter) syncMCPStandardFormInputCapability() {
	if r == nil {
		return
	}
	if r.services.MCP != nil {
		if handler, ok := r.services.MCP.ElicitationHandler().(*appserverMCPElicitationHandler); ok && r.anyConnectionMCPStandardFormInput() {
			handler.EnableFullAccessFormInput()
		}
	}
}

func (r *RuntimeRouter) notificationMethodOptedOut(method NotificationMethod) bool {
	if r == nil || strings.TrimSpace(string(method)) == "" {
		return false
	}
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	if len(r.deliveryPolicies) == 0 {
		return false
	}
	for _, policy := range r.deliveryPolicies {
		if !policy.optsOut(method) {
			return false
		}
	}
	return true
}

func (r *RuntimeRouter) connectionNotificationMethodOptedOut(connectionID string, method NotificationMethod) bool {
	if r == nil || strings.TrimSpace(string(method)) == "" {
		return false
	}
	connectionID = normalizeConnectionID(connectionID)
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	return r.deliveryPolicies[connectionID].optsOut(method)
}

func (r *RuntimeRouter) rejectUninitializedConnection(request *Request) error {
	if r == nil || request == nil || requestAllowsUninitializedConnection(request.Method) {
		return nil
	}
	if strings.TrimSpace(request.ConnectionID) == "" {
		return nil
	}
	if _, ok := r.connectionClientInfo(request.ConnectionID); !ok {
		return jsonRPCInvalidRequest("Not initialized")
	}
	return nil
}

func requestAllowsUninitializedConnection(method Method) bool {
	switch method {
	case MethodInitialize,
		MethodFSWatch,
		MethodFSUnwatch,
		MethodThreadStart,
		MethodThreadResume,
		MethodThreadFork,
		MethodThreadUnsubscribe:
		return true
	default:
		return false
	}
}

func (r *RuntimeRouter) rejectExperimentalAPIDisabled(request *Request) error {
	if r == nil || request == nil || request.Method == MethodInitialize {
		return nil
	}
	if !r.connectionExperimentalAPIDisabled(request.normalizedConnectionID()) {
		return nil
	}
	reason := experimentalAPIReasonForRequest(request)
	if reason == "" {
		return nil
	}
	return jsonRPCInvalidRequest(fmt.Sprintf("%s requires experimentalApi capability", reason))
}

func experimentalAPIReasonForRequest(request *Request) string {
	if request == nil {
		return ""
	}
	if reason := experimentalAPIFieldReasonForRequest(request); reason != "" {
		return reason
	}
	if experimentalAPIMethod(request.Method) {
		return string(request.Method)
	}
	return ""
}

func experimentalAPIFieldReasonForRequest(request *Request) string {
	if request == nil {
		return ""
	}
	switch request.Method {
	case MethodThreadStart:
		if rawParamPresentNonNull(request, "mockExperimentalField") {
			return "thread/start.mockExperimentalField"
		}
		if rawParamPresentNonNull(request, "daybreakProgramPropagationEnrolled") {
			return "thread/start.daybreakProgramPropagationEnrolled"
		}
		if rawParamArrayNonEmpty(request, "dynamicTools") {
			return "thread/start.dynamicTools"
		}
		if rawParamTrue(request, "isolatedDynamicTools") {
			return "thread/start.isolatedDynamicTools"
		}
		if rawParamTrue(request, "disableImplicitProjectTrust") {
			return "thread/start.disableImplicitProjectTrust"
		}
	case MethodTurnStart:
		if rawParamArrayNonEmpty(request, "dynamicTools") {
			return "turn/start.dynamicTools"
		}
	case MethodThreadItemsList:
		if rawDeferCommandExecution(request) {
			return "thread/items/list.deferOutput.commandExecution"
		}
		if rawDeferMCPToolCall(request) {
			return "thread/items/list.deferOutput.mcpToolCall"
		}
		if rawDeferImages(request) {
			return "thread/items/list.deferImages"
		}
	case MethodThreadTurnsList:
		if rawDeferImages(request) {
			return "thread/turns/list.deferImages"
		}
	}
	switch request.Method {
	case MethodThreadStart, MethodThreadResume, MethodThreadFork, MethodTurnStart, MethodThreadSettingsUpdate:
		if rawApprovalPolicyGranular(request) {
			return "askForApproval.granular"
		}
	}
	return ""
}

func (r *RuntimeRouter) rejectRemoteControlDisabledByRequirements(request *Request) error {
	if r == nil || request == nil || !r.services.RemoteControlDisabledByRequirements {
		return nil
	}
	if !isRemoteControlMethod(request.Method) {
		return nil
	}
	return jsonRPCInvalidRequest("remote control is disabled by managed requirements")
}

func isRemoteControlMethod(method Method) bool {
	switch method {
	case MethodRemoteControlClientsList,
		MethodRemoteControlClientsRevoke,
		MethodRemoteControlDisable,
		MethodRemoteControlEnable,
		MethodRemoteControlPairingStart,
		MethodRemoteControlPairingStatus,
		MethodRemoteControlStatusRead:
		return true
	default:
		return false
	}
}

// goOnlyExperimentalAliases registers the only client request spellings that
// exist in the Go port but not in upstream Rust, so they cannot be derived from
// the Rust source the way every other entry of experimentalAPIMethod is. Each
// entry is an explicit, reviewed deviation rather than an unexplained extra: the
// upstream method it aliases is itself marked #[experimental("...")], so rejecting
// the alias keeps Go observably identical to upstream.
//
//	go alias                     upstream method                Rust attribute
//	thread/decrementElicitation  thread/decrement_elicitation   common.rs:595
//	thread/incrementElicitation  thread/increment_elicitation   common.rs:585
//
// TestRustStableClientSurfaceIsNotGatedAsExperimental re-derives the upstream
// #[experimental] set from the Rust source, so an entry that stops being
// justified (or a gate added for a Rust-stable method) fails the build.
var goOnlyExperimentalAliases = []Method{
	MethodThreadDecrementElicitationLegacy,
	MethodThreadIncrementElicitationLegacy,
}

func experimentalAPIMethod(method Method) bool {
	switch method {
	case MethodAccountVoiceSettingsRead,
		MethodAccountVoiceSettingsWrite,
		MethodAccountSessionAdd,
		MethodAccountSessionList,
		MethodAccountSessionSwitch,
		MethodBedrockCheckGovCloudRequirements,
		MethodBedrockDiscover,
		MethodBedrockSetup,
		MethodGcpSetup,
		MethodCollaborationModeList,
		MethodEnvironmentAdd,
		MethodEnvironmentInfo,
		MethodEnvironmentStatus,
		MethodFSCreateUniqueDirectory,
		MethodFuzzyFileSearchStart,
		MethodFuzzyFileSearchStop,
		MethodFuzzyFileSearchUpdate,
		MethodMemoryReset,
		MethodRolloutCompress,
		MethodMCPServerEventStreamStart,
		MethodMCPServerEventStreamStop,
		MethodMockExperimentalMethod,
		// Rust marks these client requests #[experimental("...")] in
		// app-server-protocol/src/protocol/common.rs (the same attribute that
		// builds EXPERIMENTAL_CLIENT_METHODS), so a connection that did not
		// enable experimentalApi must be rejected. The Go schema marks the same
		// methods experimental in experimentalClientRequestMethods(); this list
		// is the runtime half of that gate.
		MethodPluginSearch,
		MethodProjectCreate,
		MethodProjectDelete,
		MethodProjectImport,
		MethodProjectList,
		MethodProjectMove,
		MethodProjectRead,
		MethodProjectUpdate,
		MethodThreadImagesRead,
		MethodThreadItemsRead,
		MethodThreadPredictionRequest,
		MethodThreadSearchStream,
		MethodThreadSearchCancel,
		MethodThreadSearchStreamCancel,
		MethodThreadSample,
		MethodThreadPrepareApprovedPlan,
		MethodThreadGuardianReview,
		MethodThreadSampleCancel,
		MethodThreadQueueAdd,
		MethodThreadQueueDelete,
		MethodThreadQueueList,
		MethodThreadQueueReorder,
		MethodThreadQueueStart,
		MethodThreadQueueUpdate,
		MethodThreadReadStateUpdate,
		MethodThreadSearchOccurrences,
		MethodThreadTimelineList,
		MethodThreadRealtimeList,
		MethodThreadMetadataList,
		MethodThreadEnvironmentAttach,
		MethodTurnSettingsUpdate,
		MethodProcessKill,
		MethodProcessResizePty,
		MethodProcessSpawn,
		MethodProcessWriteStdin,
		MethodRemoteControlClientsList,
		MethodRemoteControlClientsRevoke,
		MethodRemoteControlDisable,
		MethodRemoteControlEnable,
		MethodRemoteControlPairingStart,
		MethodRemoteControlPairingStatus,
		MethodRemoteControlStatusRead,
		MethodServerDiagnostics,
		MethodThreadBackgroundTerminalsClean,
		MethodThreadBackgroundTerminalsList,
		MethodThreadBackgroundTerminalsTerminate,
		MethodThreadDecrementElicitation,
		// Registered Go-only deviations, see goOnlyExperimentalAliases.
		MethodThreadDecrementElicitationLegacy,
		MethodThreadIncrementElicitation,
		MethodThreadIncrementElicitationLegacy,
		MethodThreadMemoryModeSet,
		MethodThreadMemoryRead,
		MethodMemoryStatus,
		MethodThreadRealtimeAppendAudio,
		MethodThreadRealtimeAppendSpeech,
		MethodThreadRealtimeAppendText,
		MethodThreadRealtimeListVoices,
		MethodThreadRealtimeStart,
		MethodThreadRealtimeStop,
		MethodThreadSearch,
		MethodThreadSettingsUpdate,
		MethodUserVerificationStatus,
		MethodUserVerificationEnroll,
		MethodUserVerificationDelete,
		MethodUserVerificationVerify,
		MethodUserVerificationCancel:
		return true
	default:
		return false
	}
}

func rawDeferCommandExecution(request *Request) bool {
	return rawDeferOutputOption(request, "commandExecution")
}

func rawDeferMCPToolCall(request *Request) bool {
	return rawDeferOutputOption(request, "mcpToolCall")
}

// rawDeferImages reports whether a list request opted into deferred inline
// images (Rust #66785 `deferImages`, an experimental leaf in both list params).
func rawDeferImages(request *Request) bool {
	raw, ok := rawParam(request, "deferImages")
	if !ok {
		return false
	}
	var deferImages bool
	return json.Unmarshal(raw, &deferImages) == nil && deferImages
}

func rawDeferOutputOption(request *Request, key string) bool {
	raw, ok := rawParam(request, "deferOutput")
	if !ok || strings.TrimSpace(string(raw)) == "null" {
		return false
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(raw, &options); err != nil {
		return false
	}
	option, ok := options[key]
	if !ok {
		return false
	}
	var deferOutput bool
	return json.Unmarshal(option, &deferOutput) == nil && deferOutput
}

func rawParamPresentNonNull(request *Request, key string) bool {
	raw, ok := rawParam(request, key)
	if !ok {
		return false
	}
	return strings.TrimSpace(string(raw)) != "null"
}

// rawParamTrue reports whether the raw request carries a JSON true for key,
// which is what opts a client into an experimental boolean field.
func rawParamTrue(request *Request, key string) bool {
	raw, ok := rawParam(request, key)
	return ok && strings.EqualFold(strings.TrimSpace(string(raw)), "true")
}

func rawParamArrayNonEmpty(request *Request, key string) bool {
	raw, ok := rawParam(request, key)
	if !ok || strings.TrimSpace(string(raw)) == "null" {
		return false
	}
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return false
	}
	return len(values) > 0
}

func rawApprovalPolicyGranular(request *Request) bool {
	raw, ok := rawParam(request, "approvalPolicy")
	if !ok || strings.TrimSpace(string(raw)) == "null" {
		return false
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.EqualFold(strings.TrimSpace(text), "granular")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return false
	}
	if _, ok := object["granular"]; ok {
		return true
	}
	if kindRaw, ok := object["type"]; ok {
		var kind string
		if err := json.Unmarshal(kindRaw, &kind); err == nil && strings.EqualFold(strings.TrimSpace(kind), "granular") {
			return true
		}
	}
	return false
}

func rawParam(request *Request, key string) (json.RawMessage, bool) {
	if request == nil || len(request.Params) == 0 || strings.TrimSpace(key) == "" {
		return nil, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(request.Params, &raw); err != nil {
		return nil, false
	}
	value, ok := raw[key]
	return value, ok
}

func (r *RuntimeRouter) dispatch(request *Request) (result any, err error) {
	defer func() {
		if err == nil {
			r.applyThreadUnloadDelayFromRequest(request, result)
		}
	}()
	if r == nil {
		return nil, fmt.Errorf("%w: runtime router is nil", ErrInvalidRequest)
	}
	if err := r.rejectUninitializedConnection(request); err != nil {
		return nil, err
	}
	if err := r.rejectExperimentalAPIDisabled(request); err != nil {
		return nil, err
	}
	if !request.Internal {
		if threadID := threadLifecycleRequestThreadID(request); threadID != "" && r.internalSessionThreadHidden(threadID) {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", threadID))
		}
	}
	if threadLifecycleSensitiveMethod(request.Method) {
		if threadID := threadLifecycleRequestThreadID(request); threadID != "" {
			// Rust #57787: startup and teardown for a thread are serialized. Holding
			// the residency pin for the whole request keeps an idle eviction from
			// racing a cold resume between runtime install and subscription.
			release, err := r.acquireThreadResidencyPin(threadID)
			if err != nil {
				return nil, err
			}
			defer release()
			r.noteThreadActivity(threadID)
		}
	}
	if err := r.rejectRemoteControlDisabledByRequirements(request); err != nil {
		return nil, err
	}
	if isThreadExtraMethod(request.Method) {
		return r.dispatchThreadExtra(request)
	}
	if isRealtimeMethod(request.Method) {
		return r.dispatchRealtime(request)
	}
	if isProjectMethod(request.Method) {
		return r.dispatchProject(request)
	}
	if request.Method == MethodThreadSectionList {
		if r.services.ThreadRouter == nil {
			return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
		}
		return r.services.ThreadRouter.dispatch(request)
	}
	if request.Method == MethodThreadMemoryRead {
		return r.handleThreadMemoryRead(request)
	}
	if isThreadMethod(request.Method) {
		if r.services.ThreadRouter == nil {
			return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
		}
		if request.Method == MethodThreadCompactStart {
			return r.handleThreadCompactStartRuntime(request)
		}
		if request.Method == MethodThreadApproveGuardianDeniedAction {
			if err := r.rejectNotLoadedThreadRuntimeRequest(request); err != nil {
				return nil, err
			}
			return r.handleThreadApproveGuardianDeniedActionRuntime(request)
		}
		if request.Method == MethodThreadSample {
			return r.handleThreadSampleRuntime(request)
		}
		if request.Method == MethodThreadGuardianReview {
			return r.handleThreadGuardianReviewRuntime(request)
		}
		if request.Method == MethodThreadSampleCancel {
			return r.handleThreadSampleCancelRuntime(request)
		}
		if request.Method == MethodThreadInjectItems {
			if err := r.rejectNotLoadedThreadRuntimeRequest(request); err != nil {
				return nil, err
			}
			return r.handleThreadInjectItemsRuntime(request)
		}
		if request.Method == MethodThreadPrepareApprovedPlan {
			return r.handleThreadPrepareApprovedPlanRuntime(request)
		}
		if request.Method == MethodThreadIncrementElicitation || request.Method == MethodThreadIncrementElicitationLegacy || request.Method == MethodThreadDecrementElicitation || request.Method == MethodThreadDecrementElicitationLegacy {
			if err := r.rejectNotLoadedThreadRuntimeRequest(request); err != nil {
				return nil, err
			}
			return r.handleThreadElicitationCountRuntime(request)
		}
		if request.Method == MethodThreadRead {
			return r.handleThreadReadRuntime(request)
		}
		if request.Method == MethodThreadItemsList {
			return r.handleThreadItemsListRuntime(request)
		}
		if request.Method == MethodThreadTimelineList {
			return r.handleThreadTimelineListRuntime(request)
		}
		if request.Method == MethodThreadRealtimeList {
			return r.handleThreadRealtimeListRuntime(request)
		}
		if request.Method == MethodThreadItemsRead {
			return r.handleThreadItemsReadRuntime(request)
		}
		if request.Method == MethodThreadImagesRead {
			return r.handleThreadImagesReadRuntime(request)
		}
		if request.Method == MethodThreadTurnsList {
			return r.handleThreadTurnsListRuntime(request)
		}
		if request.Method == MethodThreadMetadataList {
			return r.handleThreadMetadataListRuntime(request)
		}
		if request.Method == MethodThreadLoadedList {
			return r.handleThreadLoadedListRuntime(request)
		}
		if request.Method == MethodThreadList {
			return r.handleThreadListRuntime(request)
		}
		if request.Method == MethodThreadSearch {
			return r.handleThreadSearchRuntime(request)
		}
		if request.Method == MethodThreadSearchStream {
			return r.handleThreadSearchStreamRuntime(request)
		}
		if request.Method == MethodThreadSearchCancel {
			return r.handleThreadSearchCancelRuntime(request, false)
		}
		if request.Method == MethodThreadSearchStreamCancel {
			return r.handleThreadSearchCancelRuntime(request, true)
		}
		if request.Method == MethodThreadUnsubscribe {
			return r.handleThreadUnsubscribeRuntime(request)
		}
		if request.Method == MethodThreadMetadataUpdate {
			return r.handleThreadMetadataUpdateRuntime(request)
		}
		if isThreadAttachmentMethod(request.Method) {
			return r.handleThreadAttachmentRuntime(request)
		}
		if request.Method == MethodThreadRevert {
			return r.handleThreadRevertRuntime(request)
		}
		if request.Method == MethodThreadQueueStart {
			return r.handleThreadQueueStartRuntime(request)
		}
		if isThreadQueueMethod(request.Method) {
			return r.handleThreadQueueRuntime(request)
		}
		if threadMethodRequiresLoadedRuntime(request.Method) {
			if err := r.rejectNotLoadedThreadRuntimeRequest(request); err != nil {
				return nil, err
			}
		}
		if request.Method == MethodThreadResume {
			var resumeParams ThreadResumeParams
			if err := request.DecodeParams(&resumeParams); err == nil {
				if err := validateRuntimeWorkspaceRootsOnHost(resumeParams.RuntimeWorkspaceRoots); err != nil {
					return nil, err
				}
			}
			updated, resumeErr := r.prepareParentOwnedV2ChildResume(request)
			if resumeErr != nil {
				return nil, resumeErr
			}
			request = updated
			updated, updateErr := r.applyConfiguredResumeCWD(request)
			if updateErr != nil {
				return nil, updateErr
			}
			request = updated
			if err := r.rejectRunningThreadResumeHistory(request); err != nil {
				return nil, err
			}
			if err := r.rejectRunningThreadResumeStalePath(request); err != nil {
				return nil, err
			}
			request, err = r.prepareUnsubscribedIdleResume(request)
			if err != nil {
				return nil, err
			}
			request, err = r.prepareSubscribedIdleResume(request)
			if err != nil {
				return nil, err
			}
			result, err := r.services.ThreadRouter.dispatch(request)
			if err != nil {
				return nil, err
			}
			if response, ok := result.(*ThreadResumeResponse); ok && response.Thread != nil {
				var resumeParams ThreadResumeParams
				if request.DecodeParams(&resumeParams) == nil && !resumeParams.ExcludeTurns && response.Thread.HistoryMode == ThreadHistoryPaginated {
					r.notifyPaginatedHistoryDeprecation(request,
						"Full-history hydration is deprecated for paginated threads; use `excludeTurns: true`, then page with `thread/turns/list` and `thread/items/list`.")
				}
				// Rust #44655: a resumed session re-derives its active plugin
				// selection from the resumed settings until the next task.
				r.clearActiveDisabledPluginIDs(response.Thread.ID)
			}
			// resumeConfig is the resumed session's effective configuration; the
			// restored collaboration mode takes its model and reasoning effort from
			// it (Rust #45519).
			var resumeConfig *config.Config
			threadReadyAfterResume := false
			if response, ok := result.(*ThreadResumeResponse); ok && response.Thread != nil && !r.threadIsLoaded(response.Thread.ID) {
				threadReadyAfterResume = true
				// A cold resume replays the thread history into a fresh runtime,
				// which Rust treats as a destructive history replacement; the
				// Guardian reviewer must start a new trunk (Rust #45413).
				r.resetGuardianAfterParentHistoryReset(response.Thread.ID)
				// Rust #62883: a resumed session starts without a stored
				// reasoning-removal report.
				r.clearSamplingCOTRemoved(response.Thread.ID)
				cfg, configErr := r.effectiveMCPConfigForThreadResume(response, request)
				if configErr != nil {
					r.rollbackThreadResumeInitialization(response.Thread.ID, request)
					return nil, configErr
				}
				resumeConfig = cfg
				if validateErr := r.validateRequiredMCPServers(response.Thread.ID, cfg); validateErr != nil {
					r.rollbackThreadResumeInitialization(response.Thread.ID, request)
					return nil, validateErr
				}
				if snapshotErr := r.persistThreadResumeConfigSnapshot(response.Thread.ID, request); snapshotErr != nil {
					r.rollbackThreadResumeInitialization(response.Thread.ID, request)
					return nil, snapshotErr
				}
			}
			r.applyThreadResumeRuntimeWorkspaceRoots(result, request)
			r.applyThreadResumePersistedModelSettings(result, request)
			r.applyThreadResumeSettingsUpdate(result, request)
			if response, ok := result.(*ThreadResumeResponse); ok && response != nil && response.Thread != nil {
				r.applyLiveThreadModelSettings(response.Thread)
				// A cold resume may not be marked loaded until later in dispatch;
				// its request-scoped settings update still owns the reported values.
				applyThreadModelSettings(response.Thread, r.threadSettingsForTurn(response.Thread.ID))
			}
			r.applyThreadResumePersistedPermissions(result, request)
			r.applyThreadResumeCollaborationMode(result, resumeConfig)
			if err := r.applyRunningThreadResumeSnapshot(result, request); err != nil {
				return nil, err
			}
			if err := r.applySubscribedIdleResumeModelSnapshot(result); err != nil {
				return nil, err
			}
			if threadReadyAfterResume {
				if response, ok := result.(*ThreadResumeResponse); ok && response.Thread != nil {
					// Rust #61959: a session created for a resumed history schedules
					// its startup prewarm right after the restore, so the handshake
					// overlaps the work the first turn still has to do.
					r.scheduleResumePrewarm(response.Thread.ID)
				}
			}
			r.markThreadResumeSessionStartSource(result, request)
			if err := r.installThreadSubscription(result, request.normalizedConnectionID()); err != nil {
				return nil, err
			}
			if response, ok := result.(*ThreadResumeResponse); ok && response.Thread != nil {
				// A resume that loads a cold thread spawns a session in Rust
				// (ThreadManager::spawn_thread), so it opens the same thread_spawn
				// and session_loop spans; resuming a live thread attaches without a
				// second spawn.
				if r.threadSessionSpan(response.Thread.ID) == nil {
					if spawnSpan := r.startThreadSpawnSpan(request); spawnSpan != nil {
						r.startThreadSessionSpan(response.Thread.ID, spawnSpan)
						spawnSpan.End()
					}
				}
				r.captureThreadModelProviderRouteByID(response.Thread.ID)
				if threadReadyAfterResume {
					r.emitThreadReadyLifecycle(response.Thread.ID)
				}
				r.emitThreadResumeAnalytics(context.Background(), request.normalizedConnectionID(), response, request)
				r.emitThreadStartedMetric(context.Background(), response.Thread)
			}
			r.replayPendingServerRequestsForThread(result, request.normalizedConnectionID())
			r.notifyRestoredTokenUsage(result)
			if response, ok := result.(*ThreadResumeResponse); ok && response.Thread != nil {
				// Rust #44285: replay preserves the reasoning-effort pin that startup
				// prewarm established, so the first request keeps that baseline and a
				// later selection travels as a trusted configuration update.
				r.continueThreadGoalIfIdle(response.Thread.ID)
				r.maybeDispatchQueuedSubmissionIfIdle(response.Thread.ID)
			}
			return result, nil
		}
		if isThreadLifecycleNotificationMethod(request.Method) {
			return r.handleThreadLifecycleRuntime(request)
		}
		if request.Method == MethodThreadSectionMove {
			return r.handleThreadSectionMoveRuntime(request)
		}
		return r.services.ThreadRouter.dispatch(request)
	}
	switch request.Method {
	case MethodInitialize:
		return r.handleInitialize(request)
	case MethodMemoryStatus:
		return r.handleMemoryStatus(request)
	case MethodTurnStart:
		return r.handleTurnStart(request)
	case MethodTurnSteer:
		return r.handleTurnSteer(request)
	case MethodTurnSettingsUpdate:
		return r.handleTurnSettingsUpdate(request)
	case MethodTurnInterrupt:
		return r.handleTurnInterrupt(request)
	case MethodReviewStart:
		return r.handleReviewStart(request)
	case MethodExperimentalFeatureList:
		return r.handleExperimentalFeatureList(request)
	case MethodExperimentalFeatureSet:
		return r.handleExperimentalFeatureSet(request)
	case MethodUserVerificationStatus, MethodUserVerificationEnroll,
		MethodUserVerificationDelete, MethodUserVerificationVerify,
		MethodUserVerificationCancel:
		return r.handleUserVerificationRuntime(request)
	case MethodAppList:
		return r.handleAppList(request)
	case MethodAppRead:
		return r.handleAppRead(request)
	case MethodAppInstalled:
		return r.handleAppInstalled(request)
	case MethodGetAuthStatus:
		return r.handleGetAuthStatus(request)
	case MethodGetConversationSummary:
		return r.handleGetConversationSummary(request)
	case MethodGitDiffToRemote:
		return r.handleGitDiffToRemote(request)
	case MethodFuzzyFileSearch:
		return r.handleFuzzyFileSearch(request)
	case MethodFuzzyFileSearchStart:
		return r.handleFuzzyFileSearchSessionStart(request)
	case MethodFuzzyFileSearchUpdate:
		return r.handleFuzzyFileSearchSessionUpdate(request)
	case MethodFuzzyFileSearchStop:
		return r.handleFuzzyFileSearchSessionStop(request)
	case MethodHooksList:
		return r.handleHooksList(request)
	case MethodSkillsList:
		return r.handleSkillsList(request)
	case MethodSkillsExtraRootsSet:
		return r.handleSkillsExtraRootsSet(request)
	case MethodSkillsConfigWrite:
		return r.handleSkillsConfigWrite(request)
	case MethodMarketplaceAdd:
		return r.handleMarketplaceAdd(request)
	case MethodMarketplaceRemove:
		return r.handleMarketplaceRemove(request)
	case MethodMarketplaceUpgrade:
		return r.handleMarketplaceUpgrade(request)
	case MethodPluginList:
		return r.handlePluginList(request)
	case MethodPluginInstalled:
		return r.handlePluginInstalled(request)
	case MethodPluginReconcile:
		return r.handlePluginReconcile(request)
	case MethodPluginRead:
		return r.handlePluginRead(request)
	case MethodPluginSkillRead:
		return r.handlePluginSkillRead(request)
	case MethodPluginShareSave:
		return r.handlePluginShareSave(request)
	case MethodPluginShareUpdateTargets:
		return r.handlePluginShareUpdateTargets(request)
	case MethodPluginShareList:
		return r.handlePluginShareList(request)
	case MethodPluginShareCheckout:
		return r.handlePluginShareCheckout(request)
	case MethodPluginShareDelete:
		return r.handlePluginShareDelete(request)
	case MethodPluginInstall:
		return r.handlePluginInstall(request)
	case MethodPluginUninstall:
		return r.handlePluginUninstall(request)
	case MethodModelList:
		return r.handleModelList(request)
	case MethodModelProviderList:
		return r.handleModelProviderList(request)
	case MethodModelProviderConfigWrite:
		return r.handleModelProviderConfigWrite(request)
	case MethodModelProviderDefaultSet:
		return r.handleModelProviderDefaultSet(request)
	case MethodModelProviderCapabilitiesRead:
		return r.handleModelProviderCapabilitiesRead(request)
	case MethodPermissionProfileList:
		return r.handlePermissionProfileList(request)
	case MethodCollaborationModeList:
		return r.handleCollaborationModeList(request)
	case MethodMockExperimentalMethod:
		return r.handleMockExperimentalMethod(request)
	case MethodMCPServerOauthLogin:
		return r.handleMCPServerOauthLogin(request)
	case MethodMCPServerOauthCancel:
		return r.handleMCPServerOauthCancel(request)
	case MethodMCPServerRefresh, MethodConfigMCPServerReload:
		return r.handleMCPServerRefresh(request)
	case MethodMCPServerStatusList:
		return r.handleMCPServerStatusList(request)
	case MethodMCPServerResourceRead:
		return r.handleMCPServerResourceRead(request)
	case MethodMCPServerToolCall:
		return r.handleMCPServerToolCall(request)
	case MethodMCPServerEventStreamStart:
		return r.handleMCPServerEventStreamStart(request)
	case MethodMCPServerEventStreamStop:
		return r.handleMCPServerEventStreamStop(request)
	case MethodFSReadFile:
		return r.handleFSReadFile(request)
	case MethodFSWriteFile:
		return r.handleFSWriteFile(request)
	case MethodFSCreateDirectory:
		return r.handleFSCreateDirectory(request)
	case MethodFSCreateUniqueDirectory:
		return r.handleFSCreateUniqueDirectory(request)
	case MethodFSGetMetadata:
		return r.handleFSGetMetadata(request)
	case MethodFSReadDirectory:
		return r.handleFSReadDirectory(request)
	case MethodFSRemove:
		return r.handleFSRemove(request)
	case MethodFSCopy:
		return r.handleFSCopy(request)
	case MethodFSWatch:
		return r.handleFSWatch(request)
	case MethodFSUnwatch:
		return r.handleFSUnwatch(request)
	case MethodRemoteControlEnable:
		return r.handleRemoteControlEnable(request)
	case MethodRemoteControlDisable:
		return r.handleRemoteControlDisable(request)
	case MethodRemoteControlStatusRead:
		return r.requireRemote().Status(), nil
	case MethodRemoteControlPairingStart:
		return r.handleRemoteControlPairingStart(request)
	case MethodRemoteControlPairingStatus:
		return r.handleRemoteControlPairingStatus(request)
	case MethodRemoteControlClientsList:
		return r.handleRemoteControlClientsList(request)
	case MethodRemoteControlClientsRevoke:
		return r.handleRemoteControlClientsRevoke(request)
	case MethodEnvironmentAdd:
		return r.handleEnvironmentAdd(request)
	case MethodEnvironmentInfo:
		return r.handleEnvironmentInfo(request)
	case MethodEnvironmentStatus:
		return r.handleEnvironmentStatus(request)
	case MethodWindowsSandboxSetupStart:
		return r.handleWindowsSandboxSetupStart(request)
	case MethodWindowsSandboxReadiness:
		return r.windowsSandboxReadiness()
	case MethodFeedbackSave:
		return r.handleFeedbackSave(request)
	case MethodFeedbackUpload:
		return r.handleFeedbackUpload(request)
	case MethodConfigRead:
		return r.handleConfigRead(request)
	case MethodConfigValueWrite:
		return r.handleConfigValueWrite(request)
	case MethodConfigBatchWrite:
		return r.handleConfigBatchWrite(request)
	case MethodConfigRequirementsRead:
		return r.configRequirementsRead()
	case MethodServerDiagnostics:
		return r.handleServerDiagnostics(request)
	case MethodExternalAgentConfigDetect:
		return r.handleExternalAgentConfigDetect(request)
	case MethodExternalAgentConfigImport:
		return r.handleExternalAgentConfigImport(request)
	case MethodExternalAgentConfigImportHistoryRecord:
		return r.handleExternalAgentConfigImportHistoryRecord(request)
	case MethodExternalAgentConfigImportHistoriesRead:
		return r.requireConfig().ImportHistories(), nil
	case MethodLoginAccount:
		return r.handleLoginAccount(request)
	case MethodBedrockDiscover:
		return r.handleBedrockDiscover(request)
	case MethodBedrockSetup:
		return r.handleBedrockSetup(request)
	case MethodBedrockCheckGovCloudRequirements:
		return r.handleBedrockCheckGovCloudRequirements(request)
	case MethodGcpSetup:
		return r.handleGcpSetup(request)
	case MethodCancelLoginAccount:
		return r.handleCancelLoginAccount(request)
	case MethodAccountSessionsAdd:
		return r.handleAccountSessionsAdd(request)
	case MethodAccountSessionsList:
		return r.handleAccountSessionsList(request)
	case MethodAccountSessionsLogout:
		return r.handleAccountSessionsLogout(request)
	case MethodAccountSessionsSwitch:
		return r.handleAccountSessionsSwitch(request)
	case MethodAccountSessionAdd:
		return r.handleAccountSessionAdd(request)
	case MethodAccountSessionList:
		return r.handleAccountSessionList(request)
	case MethodAccountSessionSwitch:
		return r.handleAccountSessionSwitch(request)
	case MethodLogoutAccount:
		return r.handleLogoutAccount(request)
	case MethodGetAccount:
		return r.handleGetAccount(request)
	case MethodGetAccountRateLimits:
		return r.handleGetAccountRateLimits(request)
	case MethodGetAccountSecuritySetup:
		return r.handleGetAccountSecuritySetup(request)
	case MethodConsumeAccountRateLimitResetCredit:
		return r.handleConsumeResetCredit(request)
	case MethodGetAccountTokenUsage:
		return r.handleGetAccountTokenUsage(request)
	case MethodAccountVoiceSettingsRead:
		return r.handleAccountVoiceSettingsRead(request)
	case MethodAccountVoiceSettingsWrite:
		return r.handleAccountVoiceSettingsWrite(request)
	case MethodGetWorkspaceMessages:
		return r.handleGetWorkspaceMessages(request)
	case MethodDismissOrganizationMessage:
		return r.handleDismissOrganizationMessage(request)
	case MethodSendAddCreditsNudgeEmail:
		return r.handleSendAddCreditsNudgeEmail(request)
	case MethodGatewayOAuthRead:
		return r.handleGatewayOAuthRead(request)
	case MethodGatewayOAuthLogin:
		return r.handleGatewayOAuthLogin(request)
	case MethodGatewayOAuthCancel:
		return r.handleGatewayOAuthCancel(request)
	case MethodProcessSpawn:
		return r.handleProcessSpawn(request)
	case MethodProcessWriteStdin:
		return r.handleProcessWriteStdin(request)
	case MethodProcessKill:
		return r.handleProcessKill(request)
	case MethodProcessResizePty:
		return r.handleProcessResizePty(request)
	case MethodCommandExec:
		return r.handleCommandExec(request)
	case MethodCommandExecWrite:
		return r.handleCommandExecWrite(request)
	case MethodCommandExecTerminate:
		return r.handleCommandExecTerminate(request)
	case MethodCommandExecResize:
		return r.handleCommandExecResize(request)
	case MethodRolloutCompress:
		// Rust's `rollout/compress` request processor is not thread scoped
		// (#46020); it schedules the local background pass and acknowledges.
		if r.services.ThreadRouter == nil {
			return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
		}
		return r.services.ThreadRouter.handleRolloutCompress(request)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknownMethod, request.Method)
	}
}

// prepareParentOwnedV2ChildResume mirrors Rust #40477: a parent-owned
// Multi-Agent V2 child is reloaded through its currently loaded parent and
// ignores public resume configuration overrides. Only history-paging
// preferences are retained from the caller.
func (r *RuntimeRouter) prepareParentOwnedV2ChildResume(request *Request) (*Request, error) {
	if r == nil || request == nil || request.Method != MethodThreadResume {
		return request, nil
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	threadID := strings.TrimSpace(params.ThreadID)
	if threadID == "" {
		return request, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || !runtimeRecordIsThreadSpawn(record) ||
		!knownRuntimeMultiAgentVersion(record.Metadata.MultiAgentVersion).UsesV2Runtime() ||
		strings.TrimSpace(string(record.ParentThreadID)) == "" {
		return request, nil
	}
	parentID := strings.TrimSpace(string(record.ParentThreadID))
	if !r.threadIsLoaded(parentID) {
		return nil, jsonRPCInvalidRequest("cannot resume an unloaded multi-agent v2 sub-agent through its parent; resume the parent first, or use thread/read to inspect it")
	}
	attach := ThreadResumeParams{
		ThreadID:         threadID,
		ClientName:       cloneString(params.ClientName),
		ExcludeTurns:     params.ExcludeTurns,
		InitialTurnsPage: params.InitialTurnsPage,
	}
	encoded, err := json.Marshal(attach)
	if err != nil {
		return nil, err
	}
	updated := *request
	updated.Params = encoded
	updated.InternalParams = nil
	return &updated, nil
}

func (r *RuntimeRouter) applyConfiguredResumeCWD(request *Request) (*Request, error) {
	if r == nil || request == nil || r.services.Config == nil {
		return request, nil
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params.CWD != nil {
		return request, nil
	}
	record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(params.ThreadID)), true, false)
	if err != nil {
		return request, nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{CWD: stringPtrIfNotEmpty(record.Metadata.CWD)})
	if err != nil {
		return nil, err
	}
	mode, err := config.NewConfigFromRead(read).ResumeCWDMode()
	if err != nil {
		return nil, jsonRPCInvalidRequest(err.Error())
	}
	if mode == "" {
		return request, nil
	}
	cwd := config.ResolveResumeCWD(mode, r.services.DefaultCWD, record.Metadata.CWD)
	params.CWD = stringPtrIfNotEmpty(cwd)
	return requestWithRuntimeParams(request, &params)
}

func (r *RuntimeRouter) handleThreadCompactStartRuntime(request *Request) (*ThreadCompactStartResponse, error) {
	var params ThreadCompactStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if err := r.requireLoadedThreadForRuntimeOp(params.ThreadID); err != nil {
		return nil, err
	}
	// Rust `thread_compact_start_inner` enforces the direct-input policy before
	// it submits the compaction op.
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	// Rust #44944: manual compaction is gated on the retained provider route.
	if err := r.checkThreadModelProviderForID(params.ThreadID); err != nil {
		return nil, err
	}
	// Rust #63428: `handlers::compact` validates the session settings before
	// `abort_all_tasks(TurnAbortReason::Replaced)`, so a policy refresh that
	// forbids compaction leaves a running turn intact.
	if err := r.validateManualCompactionSettings(params.ThreadID); err != nil {
		r.rejectManualCompaction(params.ThreadID, err)
		return &ThreadCompactStartResponse{}, nil
	}
	// Rust #46310: `handlers::compact` stops the old turn
	// (`abort_all_tasks(TurnAbortReason::Replaced)`) before the compact task
	// picks up the next turn's environments, so a running turn is replaced
	// rather than left running beside the compaction.
	r.abortRuntimeTurnForManualCompaction(params.ThreadID)
	started, err := r.requireTurns().Start(&turn.TurnStartParams{ThreadID: params.ThreadID, Originator: "compact"})
	if err != nil {
		return nil, err
	}
	turnRecord := &started.Turn
	turnID := strings.TrimSpace(turnRecord.ID)
	startedAt := time.Unix(turnRecord.StartedAt, 0).UTC()
	if turnRecord.StartedAt == 0 {
		startedAt = time.Now().UTC()
	}
	appTurn := appTurnFromTurnRecord(turnRecord, nil, TurnStatusInProgress, nil, nil)
	appTurn.Items = []ThreadItem{}
	appTurn.ItemsView = TurnItemsNotLoaded
	r.notifyThreadStatus(r.requireThreadStatus().NoteTurnStartedForTurn(params.ThreadID, turnID))
	r.notify(NotificationTurnStarted, &TurnStartedNotification{ThreadID: params.ThreadID, Turn: appTurn})
	r.beginGuardianTurn(params.ThreadID, turnID)
	_ = r.appendRuntimeTurnStarted(params.ThreadID, turnID, rootTurnIDForTurn(nil, turnID), startedAt)
	// Rust #49262: the compaction task runs in its own `codex.compaction`
	// phase span (core/src/tasks/compact.rs).
	compactionSpan := r.startCompactionSpan(r.openRequestSpan(request), params.ThreadID, turnID)
	// Capture the pre-compaction window before the replacement rewrites the
	// record: Rust reports the context the compaction started from, and a
	// successful compaction now recomputes token_status immediately.
	activeContextTokensBefore := int64(0)
	if preCompact, readErr := r.threadRecord(session.ThreadID(params.ThreadID), true, true); readErr == nil && preCompact != nil {
		activeContextTokensBefore = compactionAnalyticsActiveContextTokensFromRecord(preCompact)
	}
	_, err = r.compactThread(context.Background(), &runtimeCompactRequest{
		ThreadID:                  params.ThreadID,
		TurnID:                    turnID,
		ConnectionID:              request.normalizedConnectionID(),
		Trigger:                   compact.TriggerManual,
		Reason:                    compact.ReasonUserRequested,
		Phase:                     compact.PhaseStandaloneTurn,
		ActiveContextTokensBefore: activeContextTokensBefore,
	})
	if compactionSpan != nil {
		compactionSpan.End()
	}
	if err != nil {
		r.finishTurnWithError(params.ThreadID, turnID, startedAt.UnixMilli(), err)
		return nil, err
	}
	completedAt := time.Now().UTC()
	completedAtUnix := completedAt.Unix()
	durationMS := completedAt.UnixMilli() - startedAt.UnixMilli()
	_ = r.appendRuntimeTurnComplete(params.ThreadID, turnID, turnID, completedAt, durationMS)
	r.completeTurnRecord(params.ThreadID, turnID, TurnStatusCompleted)
	r.notifyTurnCompletedOnce(&TurnCompletedNotification{
		ThreadID: params.ThreadID,
		Turn: completedTurnNotificationTurn(
			turnID,
			turnID,
			TurnStatusCompleted,
			nil,
			&turnRecord.StartedAt,
			&completedAtUnix,
			&durationMS,
		),
	})
	r.notifyThreadStatus(r.requireThreadStatus().NoteTurnCompletedForTurn(params.ThreadID, turnID))
	return &ThreadCompactStartResponse{}, nil
}

func (r *RuntimeRouter) handleThreadTurnsListRuntime(request *Request) (*TurnsPage, error) {
	var params ThreadTurnsListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest("ephemeral threads do not support thread/turns/list")
	}
	if r.services.ThreadRouter != nil && r.services.StateRuntime != nil {
		mode, found, err := r.services.ThreadRouter.threadHistoryModeWithRepair(session.ThreadID(params.ThreadID))
		if err != nil {
			return nil, err
		}
		if found && strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated)) {
			activeTurn := r.activeRuntimeTurnSnapshot(params.ThreadID)
			return r.services.ThreadRouter.buildPaginatedThreadTurnsResponse(&params, &turnsResponseOptions{
				LoadedStatus:         r.requireThreadStatus().LoadedStatusForThread(params.ThreadID),
				HasLiveRunningThread: activeTurn != nil && activeTurn.Status == TurnStatusInProgress,
				ExperimentalAPI:      !r.connectionExperimentalAPIDisabled(request.normalizedConnectionID()),
			})
		}
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		return nil, threadTurnsListReadError(params.ThreadID, err)
	}
	if unmaterializedThread(record) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s is not materialized yet; thread/turns/list is unavailable before first user message", record.ID))
	}
	activeTurn := r.activeRuntimeTurnSnapshot(params.ThreadID)
	return buildTurnsResponse(record, &params, &turnsResponseOptions{
		ActiveTurn:   activeTurn,
		LoadedStatus: r.requireThreadStatus().LoadedStatusForThread(params.ThreadID),
	})
}

// handleThreadMetadataListRuntime serves Rust's experimental
// thread/metadata/list (#66420) through the thread router that owns local
// paginated history.
func (r *RuntimeRouter) handleThreadMetadataListRuntime(request *Request) (*ThreadMetadataListResponse, error) {
	if r.services.ThreadRouter == nil {
		return nil, methodNotFound("list_metadata is not supported yet")
	}
	return r.services.ThreadRouter.handleThreadMetadataList(request)
}

func (r *RuntimeRouter) handleThreadItemsListRuntime(request *Request) (*ThreadItemsListResponse, error) {
	var params ThreadItemsListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	cursorKind := threadItemsListCursorKind(&params)
	started := time.Now()
	response, err := r.threadItemsListRuntime(request, &params)
	r.logThreadItemsListTiming(request, cursorKind, response, err, started)
	return response, err
}

// threadItemsListRuntime validates and serves one thread/items/list page.
func (r *RuntimeRouter) threadItemsListRuntime(request *Request, params *ThreadItemsListParams) (*ThreadItemsListResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest("ephemeral threads do not support thread/items/list")
	}
	if r.services.ThreadRouter != nil && r.services.StateRuntime != nil {
		return r.services.ThreadRouter.handleThreadItemsList(request)
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		return nil, threadItemsListReadError(params.ThreadID, err)
	}
	if unmaterializedThread(record) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s is not materialized yet; thread/items/list is unavailable before first user message", record.ID))
	}
	return BuildItemsResponse(record, params)
}

// threadItemsListCursorKind names the cursor a page request continues (Rust
// #59497's ThreadItemsListCursor variants).
func threadItemsListCursorKind(params *ThreadItemsListParams) string {
	switch {
	case params == nil || params.Cursor == nil:
		return "none"
	case params.Cursor.Anchor != nil:
		return "item_anchor"
	default:
		return "opaque"
	}
}

// logThreadItemsListTiming reports one page request's cursor, size and latency
// at debug level so slow pagination is diagnosable (Rust #59497).
func (r *RuntimeRouter) logThreadItemsListTiming(request *Request, cursorKind string, response *ThreadItemsListResponse, err error, started time.Time) {
	logger := slog.Default()
	if !logger.Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	itemCount := 0
	hasNextPage := false
	if response != nil {
		itemCount = len(response.Data)
		hasNextPage = response.NextCursor != nil
	}
	requestID := ""
	if request != nil {
		requestID = request.ID.String()
	}
	logger.DebugContext(context.Background(), "thread/items/list finished",
		"request_id", requestID,
		"cursor_kind", cursorKind,
		"item_count", itemCount,
		"has_next_page", hasNextPage,
		"duration_ms", time.Since(started).Milliseconds(),
		"success", err == nil,
	)
}

// handleThreadTimelineListRuntime mirrors handleThreadItemsListRuntime for the
// experimental canonical timeline (#40508): experimental-gated dispatch,
// ephemeral threads rejected, and state-backed history delegated to the thread
// router.
func (r *RuntimeRouter) handleThreadTimelineListRuntime(request *Request) (*ThreadTimelineListResponse, error) {
	var params ThreadTimelineListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest("ephemeral threads do not support thread/timeline/list")
	}
	if r.services.ThreadRouter != nil && r.services.StateRuntime != nil {
		return r.services.ThreadRouter.handleThreadTimelineList(request)
	}
	return nil, methodNotFound("thread/timeline/list is not supported yet")
}

// handleThreadRealtimeListRuntime serves persisted realtime history without
// loading a runtime or requiring turn pagination state to be hydrated.
func (r *RuntimeRouter) handleThreadRealtimeListRuntime(request *Request) (*ThreadRealtimeListResponse, error) {
	var params ThreadRealtimeListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r.services.ThreadRouter != nil && r.services.StateRuntime != nil {
		return r.services.ThreadRouter.handleThreadRealtimeList(request)
	}
	return unsupportedThreadRealtimeResponse(), nil
}

// handleThreadImagesReadRuntime serves thread/images/read (#66785) through the
// thread router that owns local paginated history.
func (r *RuntimeRouter) handleThreadImagesReadRuntime(request *Request) (*ThreadImageReadResponse, error) {
	var params ThreadImageReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest("ephemeral threads do not support thread/images/read")
	}
	if r.services.ThreadRouter != nil && r.services.StateRuntime != nil {
		return r.services.ThreadRouter.handleThreadImagesRead(request)
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		return nil, threadItemsListReadError(params.ThreadID, err)
	}
	if unmaterializedThread(record) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s is not materialized yet; thread/images/read is unavailable before first user message", record.ID))
	}
	items, err := BuildItemsReadResponse(record, &ThreadItemsReadParams{
		ThreadID: params.ThreadID,
		TurnID:   params.TurnID,
		ItemIDs:  []string{params.ItemID},
	})
	if err != nil {
		return nil, err
	}
	return threadImageReadFromEntries(&params, items.Data)
}

// handleThreadItemsReadRuntime mirrors handleThreadItemsListRuntime for the
// experimental by-id lookup (#52637): experimental-gated dispatch, ephemeral
// threads rejected, and state-backed history delegated to the thread router.
func (r *RuntimeRouter) handleThreadItemsReadRuntime(request *Request) (*ThreadItemsReadResponse, error) {
	var params ThreadItemsReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest("ephemeral threads do not support thread/items/read")
	}
	if r.services.ThreadRouter != nil && r.services.StateRuntime != nil {
		return r.services.ThreadRouter.handleThreadItemsRead(request)
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		return nil, threadItemsListReadError(params.ThreadID, err)
	}
	if unmaterializedThread(record) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s is not materialized yet; thread/items/read is unavailable before first user message", record.ID))
	}
	page, err := BuildItemsReadResponse(record, &params)
	if err != nil {
		return nil, err
	}
	// Rust #67260: a read without state-backed deferral still omits the
	// requested saved outputs.
	return applyThreadItemsReadOutputDeferral(page, &params), nil
}

// runInterruptHook discovers and runs the managed Interrupt hooks for a turn
// that is being interrupted, mirroring Rust #40511.
func (r *RuntimeRouter) runInterruptHook(active *activeRuntimeTurn) {
	if r == nil || active == nil {
		return
	}
	params := cloneTurnStartParams(active.Params)
	if params == nil {
		params = &turn.TurnStartParams{ThreadID: active.ThreadID}
	}
	if strings.TrimSpace(params.ThreadID) == "" {
		params.ThreadID = active.ThreadID
	}
	cwd := strings.TrimSpace(params.CWD)
	if cwd == "" {
		if record, err := r.threadRecord(session.ThreadID(active.ThreadID), true, false); err == nil && record != nil {
			cwd = strings.TrimSpace(record.Metadata.CWD)
		}
	}
	if cwd == "" {
		cwd = strings.TrimSpace(r.services.DefaultCWD)
	}
	params.CWD = cwd
	model, permissionMode := r.hookTurnAttribution(params)
	hooks := r.interruptHooksForCWD(cwd, active.ThreadID)
	if len(hooks) > 0 {
		_, err := r.requireHookRunner().RunInterrupt(context.Background(), &HookInterruptRequest{
			ThreadID:       active.ThreadID,
			TurnID:         active.TurnID,
			CWD:            cwd,
			Model:          model,
			PermissionMode: permissionMode,
			Hooks:          hooks,
		})
		if err != nil {
			slog.Warn("interrupt hook failed", "thread_id", active.ThreadID, "turn_id", active.TurnID, "error", err)
		}
	}
	if input, inputErr := executorCleanupInput(&HookInterruptRequest{
		ThreadID:       active.ThreadID,
		TurnID:         active.TurnID,
		CWD:            cwd,
		Model:          model,
		PermissionMode: permissionMode,
	}); inputErr == nil {
		r.scheduleExecutorCleanupHooks(active.ThreadID, active.StepCapabilities, HookEventInterrupt, input)
	}
}

func (r *RuntimeRouter) interruptHooksForCWD(cwd string, threadID string) []HookMetadata {
	if r == nil {
		return nil
	}
	hooks := r.hooksForThreadTurn(threadID, cwd)
	out := make([]HookMetadata, 0, len(hooks))
	for _, hook := range hooks {
		if hook.EventName == HookEventInterrupt {
			out = append(out, hook)
		}
	}
	return out
}

// turnEnvironmentSelections captures the ordered executor selection snapshot for
// a turn, mirroring Rust's captured `TurnEnvironmentSelection` list (#51503):
// priority order and pending or failed entries are preserved. A nil result means
// no selection was captured at all (Rust `None`, threadless discovery); a
// non-nil empty snapshot means the thread explicitly selected no environments
// (Rust `Some(&[])`).
func turnEnvironmentSelections(params *turn.TurnStartParams) *mcp.SelectedEnvironments {
	if params == nil || params.Environments == nil {
		return nil
	}
	selections := make([]mcp.TurnEnvironmentSelection, 0, len(params.Environments))
	for _, selection := range params.Environments {
		environmentID := selectionEnvironmentID(selection)
		if environmentID == "" {
			continue
		}
		state, err := environmentConfigStateFromAnyMap(selection)
		if err != nil {
			// An unparseable owner selection cannot claim owner authority, but it
			// stays in the snapshot as a failed selection so contributors still
			// observe the selection and its position.
			selections = append(selections, mcp.TurnEnvironmentSelection{
				EnvironmentID: environmentID,
				State:         mcp.EnvironmentSelectionFailed,
				Error:         err.Error(),
			})
			continue
		}
		switch state.Kind {
		case EnvironmentConfigPending:
			selections = append(selections, mcp.TurnEnvironmentSelection{
				EnvironmentID: environmentID,
				State:         mcp.EnvironmentSelectionPending,
			})
		case EnvironmentConfigFailed:
			selections = append(selections, mcp.TurnEnvironmentSelection{
				EnvironmentID: environmentID,
				State:         mcp.EnvironmentSelectionFailed,
				Error:         state.Error,
			})
		case EnvironmentConfigReady:
			selection := mcp.TurnEnvironmentSelection{
				EnvironmentID: environmentID,
				State:         mcp.EnvironmentSelectionReady,
			}
			if state.Config != nil {
				selection.McpPolicy = state.Config.McpPolicy
			}
			selections = append(selections, selection)
		default:
			selections = append(selections, mcp.TurnEnvironmentSelection{
				EnvironmentID: environmentID,
				State:         mcp.EnvironmentSelectionReady,
			})
		}
	}
	return mcp.NewSelectedEnvironments(selections)
}

// mcpEnvironmentAuthorityForTurn mirrors Rust's McpEnvironmentScope::Selected
// (#39335/#46335): the captured turn selections decide MCP authority, including
// selections whose owner configuration is still pending or has failed, and any
// owner-supplied mcp_policy. The authority is derived from the same ordered
// snapshot handed to MCP contributors (#51503), so both read one capture. A nil
// result means no selections were captured, so attachment-scoped filtering does
// not apply.
func mcpEnvironmentAuthorityForTurn(params *turn.TurnStartParams) *mcp.EnvironmentAuthority {
	return turnEnvironmentSelections(params).Authority()
}

func (r *RuntimeRouter) handleThreadRevertRuntime(request *Request) (*ThreadRevertResponse, error) {
	if r == nil || r.services.ThreadRouter == nil {
		return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
	}
	var params ThreadRevertParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if err := r.requireLoadedThreadForRuntimeOp(params.ThreadID); err != nil {
		return nil, err
	}
	// Rust `thread_revert_inner` enforces the direct-input policy right after
	// loading the thread.
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	// Rust #47900: reverting durable history is unavailable for in-memory
	// ephemeral threads; reject before touching history or read state.
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest("ephemeral threads do not support thread/revert")
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, false)
	if err != nil {
		return nil, threadReadError(params.ThreadID, err)
	}
	if !threadUsesPaginatedHistory(record) {
		return nil, jsonRPCInvalidRequest("thread/revert only supports paginated threads")
	}
	if active := r.activeRuntimeTurnSnapshot(params.ThreadID); active != nil {
		if _, err := r.handleTurnInterrupt(requestWithInternalParams(MethodTurnInterrupt, turn.TurnInterruptParams{ThreadID: params.ThreadID, TurnID: active.ID})); err != nil {
			return nil, fmt.Errorf("failed to interrupt active turn before revert: %w", err)
		}
	}
	// Rust #55923 carries the runtime model, service tier, and personality into
	// the reconstructed thread so the reverted suffix cannot fall back to global
	// defaults.
	r.applyThreadRevertModelSettings(params.ThreadID)
	// Rust #63390: the saved reviewer request is resolved against the policy the
	// replacement runtime starts with, so a policy change during the revert
	// cannot carry an outdated decision forward.
	r.applyThreadRevertApprovalsReviewer(params.ThreadID)
	receiptRevision := r.threadReadStateRevisionToRetire(params.ThreadID, params.BeforeTurnID)
	result, err := r.services.ThreadRouter.dispatch(request)
	if err != nil {
		return nil, err
	}
	response, ok := result.(*ThreadRevertResponse)
	if !ok {
		return nil, fmt.Errorf("%w: unexpected thread/revert response %T", ErrInvalidRequest, result)
	}
	r.truncateGuardianReviewHistoryBefore(params.ThreadID, params.BeforeTurnID)
	r.clearNodeReplReviewEvidence(params.ThreadID)
	r.notify(NotificationThreadReverted, &ThreadIDNotification{ThreadID: params.ThreadID})
	if receiptRevision != "" && r.services.StateRuntime != nil {
		outcome, readStateErr := r.services.StateRuntime.UpdateThreadReadState(
			context.Background(),
			params.ThreadID,
			receiptRevision,
			state.ReadStateOperationRead,
		)
		switch {
		case readStateErr != nil:
			slog.Warn("reverted history but could not update unread position", "thread_id", params.ThreadID, "error", readStateErr)
		case outcome.Kind == state.ReadStateUpdateApplied:
			r.notifyThreadReadStateChanged(params.ThreadID, apiThreadReadState(outcome.State))
		}
	}
	// Rust #43848 replaces the reverted suffix's settings checkpoint with the
	// settings restored after the reload, so the next resume still sees the
	// effective selection.
	r.checkpointThreadSettings(params.ThreadID)
	return response, nil
}

// applyThreadRevertModelSettings persists the runtime model selections before
// thread/revert rebuilds the thread from stored history (Rust #55923).
func (r *RuntimeRouter) applyThreadRevertModelSettings(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return
	}
	settings := r.threadSettingsForTurn(threadID)
	overrides := threadRecordConfigOverrides(record)
	if overrides == nil {
		overrides = map[string]any{}
	}
	changed := false
	if settings != nil {
		if modelID := collaborationModeModelID(settings.CollaborationMode); modelID != "" && modelID != record.Metadata.Model {
			record.Metadata.Model = modelID
			overrides["model"] = modelID
			changed = true
		}
		if settings.ServiceTier != nil && *settings.ServiceTier != strings.TrimSpace(record.Metadata.ServiceTier) {
			overrides["service_tier"] = *settings.ServiceTier
			record.Metadata.ServiceTier = *settings.ServiceTier
			changed = true
		}
		if settings.Personality != nil {
			current, _ := threadConfigStringValue(overrides, "personality")
			if current != *settings.Personality {
				overrides["personality"] = *settings.Personality
				changed = true
			}
		}
	}
	if !changed {
		return
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra["config"] = overrides
	_ = r.runtimeSaveThreadRecord(record)
}

// applyThreadRevertApprovalsReviewer resolves the reverted thread's reviewer
// request against the current approvals policy (Rust #63390). The previously
// effective reviewer stands in only when no explicit request was saved.
func (r *RuntimeRouter) applyThreadRevertApprovalsReviewer(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return
	}
	overrides := threadRecordConfigOverrides(record)
	requested, effective := "", ""
	if overrides != nil {
		requested, _ = threadConfigStringValue(overrides, "requested_approvals_reviewer")
		effective, _ = threadConfigStringValue(overrides, "approvals_reviewer")
	}
	if settings := r.threadSettingsForTurn(threadID); settings != nil {
		if value := strings.TrimSpace(settings.RequestedApprovalsReviewer); value != "" {
			requested = value
		}
		if value := strings.TrimSpace(settings.ApprovalsReviewer); value != "" {
			effective = value
		}
	}
	requested = strings.TrimSpace(requested)
	if requested == "" {
		requested = strings.TrimSpace(effective)
	}
	if requested == "" {
		return
	}
	resolved := r.constrainApprovalsReviewer(record, requested)
	setThreadRecordConfigOverride(record, "requested_approvals_reviewer", requested)
	setThreadRecordConfigOverride(record, "approvals_reviewer", resolved)
	_ = r.runtimeSaveThreadRecord(record)
	if r.services.ThreadExtras != nil {
		reviewer, request := resolved, requested
		if _, err := r.services.ThreadExtras.UpdateSettings(&SettingsUpdateParams{
			ThreadID:                   threadID,
			ApprovalsReviewer:          &reviewer,
			RequestedApprovalsReviewer: &request,
		}); err != nil {
			slog.Warn("reverted history but could not apply the approvals reviewer", "thread_id", threadID, "error", err)
		}
	}
}

// constrainApprovalsReviewer applies the managed allowed_approvals_reviewers
// list of the thread's current configuration to one reviewer selection.
func (r *RuntimeRouter) constrainApprovalsReviewer(record *session.Record, requested string) string {
	cfg, err := r.configForThreadRecord(record, nil)
	if err != nil || cfg == nil || cfg.Requirements == nil {
		return requested
	}
	resolved, _, err := config.ResolveRequirementConstrainedApprovalsReviewer(requested, cfg.Requirements.AllowedApprovalsReviewers)
	if err != nil || strings.TrimSpace(resolved) == "" {
		return requested
	}
	return strings.TrimSpace(resolved)
}

func collaborationModeModelID(mode map[string]any) string {
	settings := collaborationModeSettings(mode)
	return strings.TrimSpace(stringFromAny(firstMapValue(settings, "model")))
}

func isThreadQueueMethod(method Method) bool {
	switch method {
	case MethodThreadQueueAdd, MethodThreadQueueList, MethodThreadQueueUpdate, MethodThreadQueueDelete, MethodThreadQueueReorder:
		return true
	default:
		return false
	}
}

func (r *RuntimeRouter) handleThreadQueueRuntime(request *Request) (any, error) {
	if r == nil || r.services.ThreadRouter == nil {
		return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
	}
	var threadID string
	directInputGuarded := false
	switch request.Method {
	case MethodThreadQueueAdd:
		var params ThreadQueueAddParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		threadID = strings.TrimSpace(params.ThreadID)
		directInputGuarded = true
	case MethodThreadQueueList:
		var params ThreadQueueListParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		threadID = strings.TrimSpace(params.ThreadID)
	case MethodThreadQueueUpdate:
		var params ThreadQueueUpdateParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		threadID = strings.TrimSpace(params.ThreadID)
		directInputGuarded = true
	case MethodThreadQueueDelete:
		var params ThreadQueueDeleteParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		threadID = strings.TrimSpace(params.ThreadID)
	case MethodThreadQueueReorder:
		var params ThreadQueueReorderParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		threadID = strings.TrimSpace(params.ThreadID)
	}
	if directInputGuarded {
		if err := r.ensureDirectInputAllowed(request, threadID); err != nil {
			return nil, err
		}
	}
	if err := r.requireLoadedThreadForRuntimeOp(threadID); err != nil {
		return nil, err
	}
	result, err := r.services.ThreadRouter.dispatch(request)
	if err != nil {
		return nil, err
	}
	if request.Method != MethodThreadQueueList {
		r.notify(NotificationThreadQueueChanged, &ThreadIDNotification{ThreadID: threadID})
	}
	return result, nil
}

func (r *RuntimeRouter) handleThreadQueueStartRuntime(request *Request) (*ThreadQueueStartResponse, error) {
	if r == nil || r.services.ThreadRouter == nil {
		return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
	}
	var params ThreadQueueStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	threadID := strings.TrimSpace(params.ThreadID)
	if err := r.ensureDirectInputAllowed(request, threadID); err != nil {
		return nil, err
	}
	// Rust #44944: starting a queued message admits a turn, so the retained
	// provider route must still match managed requirements.
	if err := r.checkThreadModelProviderForID(threadID); err != nil {
		return nil, err
	}
	if err := r.requireLoadedThreadForRuntimeOp(threadID); err != nil {
		return nil, err
	}
	submissionID := ""
	if params.QueuedSubmissionID != nil {
		submissionID = strings.TrimSpace(*params.QueuedSubmissionID)
	}
	submission, err := r.services.ThreadRouter.store.DequeueSubmission(session.ThreadID(threadID), submissionID)
	if err != nil {
		return nil, threadQueueError(err)
	}
	if submission == nil {
		return nil, jsonRPCInvalidRequest("queue is empty")
	}
	input, err := turnUserInputsFromQueuedSubmission(submission.Input)
	if err != nil {
		return nil, jsonRPCInvalidRequest("queued submission payload is invalid")
	}
	// Rust #40665: a submission opened from the queue is classified with
	// turn_trigger = "queue" (codex-rs/ext/queue/src/service.rs), so the reserved
	// Responses turn metadata attributes the turn to the queue rather than to
	// the client that submitted it.
	startTurnParams := turn.TurnStartParams{
		ThreadID:            threadID,
		Input:               input,
		TurnTrigger:         "queue",
		ClientUserMessageID: submission.ClientUserMessageID,
		ClientTurnID:        submission.ClientTurnID,
	}
	startParams, err := json.Marshal(startTurnParams)
	if err != nil {
		return nil, err
	}
	startRequest := &Request{
		JSONRPC: "2.0",
		ID:      request.ID,
		Method:  MethodTurnStart,
		Params:  startParams,
		// Rust #65369 keeps the caller's queued turn ID beside the input, so the
		// started turn carries it; it has no app-server wire field, which is why
		// the in-process params object travels beside the JSON form.
		InternalParams: &startTurnParams,
		Internal:       request.Internal,
	}
	response, err := r.handleTurnStart(startRequest)
	if err != nil {
		return nil, err
	}
	r.notify(NotificationThreadQueueChanged, &ThreadIDNotification{ThreadID: threadID})
	return &ThreadQueueStartResponse{Turn: &response.Turn}, nil
}

func turnUserInputsFromQueuedSubmission(input []any) ([]turn.TurnUserInput, error) {
	if len(input) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	var items []turn.TurnUserInput
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// maybeDispatchNextQueuedSubmission dispatches the next queued submission in
// FIFO order after a turn completes or fails (Rust #38456). It does nothing for
// interrupted turns, which leave the queue paused.
func (r *RuntimeRouter) maybeDispatchNextQueuedSubmission(threadID string) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	// Rust #51427: a wakeup can outlive the reservation it was built on. An
	// interrupt or a replacement turn can claim the thread while the completing
	// turn is still finishing, and starting the queued turn would then recreate
	// a turn whose reservation is no longer ours. Recheck immediately before
	// dispatching, and leave the submission queued when the thread is busy; the
	// store still holds the front of the queue because Go has not removed it
	// yet, mirroring Rust re-attaching the pending input before its final check.
	if r.threads.ActiveTurn(threadID) != nil {
		return
	}
	submission, err := r.services.ThreadRouter.store.DequeueFirstSubmission(session.ThreadID(threadID))
	if err != nil || submission == nil {
		return
	}
	input, err := turnUserInputsFromQueuedSubmission(submission.Input)
	if err != nil {
		return
	}
	r.notify(NotificationThreadQueueChanged, &ThreadIDNotification{ThreadID: threadID})
	// Rust #40665: the FIFO wakeup is queue dispatch too, so the started turn
	// carries the same queue trigger as thread/queue/start.
	_, _ = r.handleTurnStart(requestWithInternalParams(MethodTurnStart, turn.TurnStartParams{
		ThreadID:            threadID,
		Input:               input,
		TurnTrigger:         "queue",
		ClientUserMessageID: submission.ClientUserMessageID,
		ClientTurnID:        submission.ClientTurnID,
	}))
}

// maybeDispatchQueuedSubmissionIfIdle discovers pending queued work when a
// thread is loaded or resumed and idle (Rust #39034: wake loaded idle threads
// with pending external messages). The per-queue revision table and
// PRAGMA data_version polling are structural N/A for Go, whose durable queue
// lives in the thread record and is re-read from the store on every check, so
// cross-process writes are observed on load/resume.
// refreshModelCatalogAfterAuthChange mirrors Rust #46508's pre-turn best-effort
// catalog refresh (ModelsManager::refresh_after_auth_change): a credential
// change must not leave the in-memory catalog associated with the previous
// identity, or a turn would sample with the wrong model metadata.
//
// Go's account-scoped manager captures its identity and endpoint auth when it is
// built, while Rust's endpoint client reads the live auth manager, so Go's
// equivalent of Rust's in-place refresh is rebuilding the manager under the
// current credentials. A matching identity, an unresolvable identity, or a
// failed rebuild all keep the running catalog.
func (r *RuntimeRouter) refreshModelCatalogAfterAuthChange() {
	if r == nil {
		return
	}
	// Rust #70618: a reloaded catalog can switch the default provider or back
	// its watcher with a replacement manager, so the model list watcher must
	// re-read its source once this reconciliation settles.
	defer r.signalModelListWatchSourceChange()
	if err := r.checkStartupModelProvider(); err != nil {
		// Rust #46917: log only the blocked reason, never parser/auth text that
		// could contain credentials.
		slog.Warn("model catalog refresh blocked by managed provider requirements")
		return
	}
	// Rust #54169: this reconciliation is what consumes the account-change
	// invalidation, so the revision is recorded before any early return (a
	// missing model or config service is still "nothing left to reload").
	r.authRevisionMu.Lock()
	r.modelCatalogAuthRevision = r.authRevision
	invalidated := r.modelCatalogInvalidated
	r.modelCatalogInvalidated = false
	r.authRevisionMu.Unlock()
	if invalidated {
		r.clearThreadModelCatalogs()
	}
	if r.services.Models == nil || r.services.Config == nil {
		return
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return
	}
	requirements := r.services.Config.Requirements()
	current, currentErr := accountScopedCatalogIdentity(codexHome, read, requirements)
	running := r.services.Models.CatalogIdentity()
	// An empty identity on either side cannot be compared: Go skips the
	// credential check and leaves the manager's own claim check to
	// RefreshAfterAuthChange below. A config invalidation (for example
	// account/gcp/setup changing model_provider) must rebuild regardless, because
	// a static provider catalog like GCP's has no identity to compare.
	if !invalidated && (currentErr != nil || current == "" || running == "" || current == running) {
		r.services.Models.RefreshAfterAuthChange()
		return
	}
	r.clearThreadModelCatalogs()
	manager, err := buildAccountScopedModelsManagerForCWD(codexHome, read, requirements, r.startupCWD())
	if err != nil || manager == nil {
		// Rust keeps the existing cache or bundled fallback when discovery fails.
		r.services.Models.RefreshAfterAuthChange()
		return
	}
	// Claim the rebuilt catalog under the current credentials before the turn
	// samples, mirroring Rust's refresh-before-use.
	service := model.NewModelService(manager)
	service.RefreshAfterAuthChange()
	r.servicesMu.Lock()
	r.services.Models = service
	r.servicesMu.Unlock()
	r.rememberStartupModelsCatalogKey(config.NewConfigFromRead(read))
}

// modelCatalogRefreshPending reports whether an account change happened after the
// catalog was last reconciled (Rust #54169). Callers that answer from the catalog
// reconcile first so a login or logout cannot leave them on the provider
// settings the app server started with.
func (r *RuntimeRouter) modelCatalogRefreshPending() bool {
	if r == nil {
		return false
	}
	r.authRevisionMu.Lock()
	defer r.authRevisionMu.Unlock()
	return r.modelCatalogInvalidated || r.modelCatalogAuthRevision != r.authRevision
}

func (r *RuntimeRouter) maybeDispatchQueuedSubmissionIfIdle(threadID string) {
	if r == nil || r.threads == nil || r.threads.IsClosing() {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return
	}
	if r.threads.ActiveTurn(threadID) != nil {
		return
	}
	if status := r.requireThreadStatus().LoadedStatusForThread(threadID); status.Type != IdleStatus().Type {
		return
	}
	// Rust #46508: refresh before the wakeup starts a queued turn, then make
	// sure the wakeup is still the one that will start it.
	r.refreshModelCatalogAfterAuthChange()
	if r.threads.ActiveTurn(threadID) != nil {
		return
	}
	pending, _, err := r.services.ThreadRouter.store.ListQueueSubmissions(session.ThreadID(threadID), "", 1)
	if err != nil || len(pending) == 0 {
		return
	}
	r.maybeDispatchNextQueuedSubmission(threadID)
}

func (r *RuntimeRouter) handleExternalAgentConfigImportHistoryRecord(request *Request) (*config.ExternalAgentConfigImportHistoryRecordResponse, error) {
	var params config.ExternalAgentConfigImportHistoryRecordParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireConfig().RecordExternalAgentImportHistory(&params), nil
}

func threadMethodRequiresLoadedRuntime(method Method) bool {
	switch method {
	case MethodThreadIncrementElicitation, MethodThreadIncrementElicitationLegacy,
		MethodThreadDecrementElicitation, MethodThreadDecrementElicitationLegacy,
		MethodThreadApproveGuardianDeniedAction,
		MethodThreadInjectItems:
		return true
	default:
		return false
	}
}

func (r *RuntimeRouter) rejectNotLoadedThreadRuntimeRequest(request *Request) error {
	var params struct {
		ThreadID string `json:"threadId"`
	}
	if request == nil {
		return nil
	}
	if err := request.DecodeParams(&params); err != nil {
		return err
	}
	if strings.TrimSpace(params.ThreadID) == "" {
		return nil
	}
	return r.requireLoadedThreadForRuntimeOp(params.ThreadID)
}

func (r *RuntimeRouter) requireLoadedThreadForRuntimeOp(threadID string) error {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	if r.requireThreadStatus().LoadedStatusForThread(threadID).Type == NotLoadedStatus().Type {
		return jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", threadID))
	}
	return nil
}

func (r *RuntimeRouter) handleThreadLoadedListRuntime(request *Request) (*ThreadLoadedListResponse, error) {
	var params ThreadLoadedListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	ids := r.visibleLoadedThreadIDs(r.requireThreadStatus().LoadedThreadIDs())
	if len(ids) == 0 {
		return &ThreadLoadedListResponse{Data: []string{}}, nil
	}
	sort.Strings(ids)
	total := len(ids)
	start := 0
	if params.Cursor != nil && strings.TrimSpace(*params.Cursor) != "" {
		cursor := strings.TrimSpace(*params.Cursor)
		index := sort.SearchStrings(ids, cursor)
		if index < total && ids[index] == cursor {
			start = index + 1
		} else {
			start = index
		}
	}
	if start >= total {
		return &ThreadLoadedListResponse{Data: []string{}}, nil
	}
	limit := total - start
	if params.Limit != nil {
		limit = *params.Limit
		if limit < 1 {
			limit = 1
		}
	}
	end := start + limit
	if end > total {
		end = total
	}
	page := append([]string(nil), ids[start:end]...)
	var next *string
	if end < total && len(page) > 0 {
		value := page[len(page)-1]
		next = &value
	}
	return &ThreadLoadedListResponse{Data: page, NextCursor: next}, nil
}

// visibleLoadedThreadIDs removes host-owned internal sessions from the public
// loaded-thread list. Loaded internal threads are always registered for their
// lifetime, so this stays a registry lookup instead of a per-thread record read.
func (r *RuntimeRouter) visibleLoadedThreadIDs(ids []string) []string {
	if r == nil || len(ids) == 0 {
		return ids
	}
	visible := make([]string, 0, len(ids))
	for _, id := range ids {
		if r.internalSessionThreadRegistered(id) {
			continue
		}
		visible = append(visible, id)
	}
	return visible
}

func (r *RuntimeRouter) handleThreadReadRuntime(request *Request) (*ThreadReadResponse, error) {
	var params ThreadReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if !request.Internal && r.isInternalSessionThread(params.ThreadID) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(params.ThreadID)))
	}
	if record, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		// Rust #65767: a loaded ephemeral thread has no persisted record, so the
		// read view comes straight from the in-memory snapshot. The includeTurns
		// rejection happens before any thread-store lookup.
		if params.IncludeTurns {
			return nil, jsonRPCInvalidRequest("ephemeral threads do not support includeTurns")
		}
		thread := BuildThread(record, "", false)
		if thread != nil {
			thread.Status = r.requireThreadStatus().LoadedStatusForThread(params.ThreadID)
			r.applyLiveThreadModelSettings(thread)
		}
		return &ThreadReadResponse{Thread: thread}, nil
	}
	result, err := r.services.ThreadRouter.dispatch(request)
	if err != nil {
		return nil, err
	}
	response, ok := result.(*ThreadReadResponse)
	if !ok || response == nil || response.Thread == nil {
		return response, nil
	}
	loadedStatus := r.requireThreadStatus().LoadedStatusForThread(params.ThreadID)
	response.Thread.Status = loadedStatus
	r.applyLiveThreadModelSettings(response.Thread)
	if params.IncludeTurns {
		normalizeThreadTurnsStatus(response.Thread.Turns, loadedStatus, r.activeRuntimeTurnSnapshot(params.ThreadID) != nil)
		if response.Thread.HistoryMode == ThreadHistoryPaginated {
			r.notifyPaginatedHistoryDeprecation(request,
				"Full-history hydration is deprecated for paginated threads; omit `includeTurns` or set it to `false`, then page with `thread/turns/list` and `thread/items/list`.")
		}
	}
	attachThreadReadState(r.services.StateRuntime, response)
	return response, nil
}

// notifyPaginatedHistoryDeprecation sends the connection-scoped Rust #40676
// notice. The request remains supported; clients are directed to the paginated
// list APIs instead of reconstructing full history in the response.
func (r *RuntimeRouter) notifyPaginatedHistoryDeprecation(request *Request, summary string) {
	if r == nil || request == nil {
		return
	}
	r.notifyToConnection(request.normalizedConnectionID(), NotificationDeprecationNotice, &DeprecationNoticeNotification{
		Summary: summary,
	})
}

func (r *RuntimeRouter) handleThreadUnsubscribeRuntime(request *Request) (*ThreadUnsubscribeResponse, error) {
	var params ThreadUnsubscribeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Rust #57788: remove this connection before deciding the thread is gone, and
	// only finalize terminal bookkeeping once the last subscriber is gone. A cold
	// resume may have published a replacement that must not be cleared here.
	notLoaded := r.requireThreadStatus().LoadedStatusForThread(params.ThreadID).Type == NotLoadedStatus().Type
	wasSubscribed := r.unsubscribeThreadConnection(params.ThreadID, request.normalizedConnectionID())
	if notLoaded {
		if len(r.threads.Subscribers(params.ThreadID)) == 0 {
			r.clearThreadSubscriptions(params.ThreadID)
		}
		return &ThreadUnsubscribeResponse{Status: ThreadUnsubscribeStatusNotLoaded}, nil
	}
	if wasSubscribed {
		if r.mcpEventStreams != nil {
			r.mcpEventStreams.stopThreadConnection(params.ThreadID, request.normalizedConnectionID())
		}
		return &ThreadUnsubscribeResponse{Status: ThreadUnsubscribeStatusUnsubscribed}, nil
	}
	return &ThreadUnsubscribeResponse{Status: ThreadUnsubscribeStatusNotSubscribed}, nil
}

func (r *RuntimeRouter) handleThreadMetadataUpdateRuntime(request *Request) (*ThreadMetadataUpdateResponse, error) {
	var params ThreadMetadataUpdateParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("ephemeral thread does not support metadata updates: %s", params.ThreadID))
	}
	projectUpdate, projectChanged, projectUpdateErr := MetadataProjectUpdate(&params)
	if projectUpdateErr != nil {
		return nil, projectUpdateErr
	}
	if projectChanged && projectUpdate != nil {
		if r.services.StateRuntime != nil {
			project, projectErr := r.services.StateRuntime.GetProject(context.Background(), *projectUpdate)
			if projectErr != nil {
				return nil, fmt.Errorf("failed to read project: %w", projectErr)
			}
			if project == nil {
				return nil, jsonRPCInvalidRequest(fmt.Sprintf("project not found: %s", *projectUpdate))
			}
		}
	}
	result, err := r.services.ThreadRouter.dispatch(request)
	if err != nil {
		return nil, err
	}
	response, _ := result.(*ThreadMetadataUpdateResponse)
	if projectChanged && r.services.StateRuntime != nil {
		if _, _, projectErr := r.services.StateRuntime.SetThreadProject(context.Background(), params.ThreadID, projectUpdate); projectErr != nil {
			return nil, fmt.Errorf("failed to update thread project: %w", projectErr)
		}
		r.notifyThreadProjectUpdated(request, params.ThreadID, projectUpdate)
	}
	return response, nil
}

func isThreadLifecycleNotificationMethod(method Method) bool {
	switch method {
	case MethodThreadStart, MethodThreadFork, MethodThreadArchive, MethodThreadUnarchive, MethodThreadDelete, MethodThreadSetName, MethodThreadNameSet:
		return true
	default:
		return false
	}
}

func (r *RuntimeRouter) rejectRunningThreadResumeHistory(request *Request) error {
	if r == nil || request == nil {
		return nil
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return err
	}
	threadID := strings.TrimSpace(params.ThreadID)
	if threadID == "" || len(params.History) == 0 {
		return nil
	}
	if r.activeRuntimeTurnSnapshot(threadID) == nil {
		return nil
	}
	return jsonRPCInvalidRequest(fmt.Sprintf("cannot resume thread %s with history while it is already running", threadID))
}

func (r *RuntimeRouter) rejectRunningThreadResumeStalePath(request *Request) error {
	if r == nil || request == nil {
		return nil
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return err
	}
	threadID := strings.TrimSpace(params.ThreadID)
	if threadID == "" || params.Path == nil || strings.TrimSpace(*params.Path) == "" {
		return nil
	}
	if r.activeRuntimeTurnSnapshot(threadID) == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || r.services.ThreadRouter == nil {
		return err
	}
	activePath := canonicalThreadLifecyclePath(r.services.ThreadRouter.threadRolloutPath(record), codexHomeFromSessionStore(r.services.ThreadRouter.store))
	requestPath := canonicalThreadLifecyclePath(*params.Path, codexHomeFromSessionStore(r.services.ThreadRouter.store))
	if activePath == "" || requestPath == "" || sameAppPath(activePath, requestPath) {
		return nil
	}
	return jsonRPCInvalidRequest(fmt.Sprintf("cannot resume running thread %s with stale path: requested `%s`, active `%s`", threadID, strings.TrimSpace(*params.Path), activePath))
}

func canonicalThreadLifecyclePath(path string, codexHome string) string {
	path = normalizeWindowsExtendedPathPrefix(strings.TrimSpace(path))
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) && strings.TrimSpace(codexHome) != "" {
		path = filepath.Join(codexHome, path)
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if canonical, err := filepath.EvalSymlinks(path); err == nil {
		path = canonical
	}
	return filepath.Clean(path)
}

func normalizeWindowsExtendedPathPrefix(path string) string {
	switch {
	case strings.HasPrefix(path, `\\?\UNC\`):
		return `\\` + strings.TrimPrefix(path, `\\?\UNC\`)
	case strings.HasPrefix(path, `\\?\`):
		return strings.TrimPrefix(path, `\\?\`)
	default:
		return path
	}
}

// handleThreadSectionMoveRuntime mirrors Rust #58380: a successful
// thread/section/move responds first and then broadcasts
// thread/section/changed to the connected clients so they can refresh section
// membership and ordering, including moves within one section. A failed move
// emits nothing.
func (r *RuntimeRouter) handleThreadSectionMoveRuntime(request *Request) (any, error) {
	if r == nil || request == nil || r.services.ThreadRouter == nil {
		return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
	}
	var params ThreadSectionMoveParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	result, err := r.services.ThreadRouter.dispatch(request)
	if err != nil {
		return nil, err
	}
	sectionID := params.SectionID.Value
	if sectionID != nil {
		trimmed := strings.TrimSpace(*sectionID)
		sectionID = &trimmed
	}
	r.emitDeferredNotification(deferredNotificationConnection(request), NotificationThreadSectionChanged, &ThreadSectionChangedNotification{
		ThreadID:  strings.TrimSpace(params.ThreadID),
		SectionID: sectionID,
	})
	return result, nil
}

func (r *RuntimeRouter) handleThreadListRuntime(request *Request) (any, error) {
	if r == nil || request == nil || r.services.ThreadRouter == nil {
		return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
	}
	var params ThreadListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params.CurrentAccountOnly {
		params.HistoryAccount = r.localHistoryAccountFilter()
		updated, err := requestWithRuntimeParams(request, params)
		if err != nil {
			return nil, err
		}
		request = updated
	}
	if runtimeThreadListShouldDefaultModelProvider(request, &params) {
		if provider := strings.TrimSpace(r.runtimeThreadListDefaultModelProvider()); provider != "" {
			params.ModelProviders = []string{provider}
			updated, err := requestWithRuntimeParams(request, params)
			if err != nil {
				return nil, err
			}
			request = updated
		}
	}
	result, err := r.services.ThreadRouter.dispatch(request)
	if err != nil {
		return nil, err
	}
	r.applyRuntimeThreadStatuses(result)
	if response, ok := result.(*ThreadListResponse); ok {
		attachThreadListReadStates(r.services.StateRuntime, response)
	}
	return result, nil
}

func (r *RuntimeRouter) handleThreadSearchRuntime(request *Request) (any, error) {
	return r.deliverThreadSearchRuntime(request /*streaming*/, false)
}

// handleThreadSearchStreamRuntime serves the experimental streaming method: the
// authoritative page matches thread/search, and best-effort provisional batches
// reach this connection as `thread/search/partial` (Rust #62132).
func (r *RuntimeRouter) handleThreadSearchStreamRuntime(request *Request) (any, error) {
	return r.deliverThreadSearchRuntime(request /*streaming*/, true)
}

func (r *RuntimeRouter) deliverThreadSearchRuntime(request *Request, streaming bool) (any, error) {
	if r == nil || request == nil || r.services.ThreadRouter == nil {
		return nil, fmt.Errorf("%w: thread router is not configured", ErrInvalidRequest)
	}
	var params ThreadSearchParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params.CurrentAccountOnly {
		params.HistoryAccount = r.localHistoryAccountFilter()
		updated, err := requestWithRuntimeParams(request, params)
		if err != nil {
			return nil, err
		}
		request = updated
	}
	cancelled, release := r.registerThreadSearchCancel(request, streaming)
	defer release()
	progress := &threadSearchProgress{Streaming: streaming, Stopped: cancelled}
	if streaming {
		progress.Emit = func(rows []ThreadSearchResult) bool {
			if len(rows) == 0 {
				return true
			}
			r.notify(NotificationThreadSearchPartial, &ThreadSearchPartialNotification{
				RequestID: request.ID,
				Data:      rows,
			})
			return true
		}
	}
	result, err := r.services.ThreadRouter.handleThreadSearchStream(request, progress)
	if err != nil {
		return nil, err
	}
	if progress.Stopped != nil && progress.Stopped() {
		// Rust reports a cancelled search as an invalid request even when the
		// scan finished before the cancellation was observed.
		return nil, jsonRPCInvalidRequest("thread search cancelled")
	}
	r.applyRuntimeThreadStatuses(result)
	return result, nil
}

// threadSearchCancelKey scopes a cancellation to the connection and to the
// search family it targets. Rust #62132 keeps the two families apart:
// thread/search/cancel only stops thread/search and thread/search/stream/cancel
// only stops thread/search/stream.
func threadSearchCancelKey(connectionID string, streaming bool, requestID RequestID) string {
	encoded, _ := json.Marshal(requestID)
	family := "final"
	if streaming {
		family = "stream"
	}
	return normalizeConnectionID(connectionID) + "\x00" + family + "\x00" + string(encoded)
}

func (r *RuntimeRouter) registerThreadSearchCancel(request *Request, streaming bool) (func() bool, func()) {
	if r == nil || request == nil {
		return nil, func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	key := threadSearchCancelKey(request.ConnectionID, streaming, request.ID)
	r.threadSearchMu.Lock()
	if r.threadSearchCancels == nil {
		r.threadSearchCancels = map[string]context.CancelFunc{}
	}
	r.threadSearchCancels[key] = cancel
	r.threadSearchMu.Unlock()
	stopped := func() bool { return ctx.Err() != nil }
	return stopped, func() {
		cancel()
		r.threadSearchMu.Lock()
		delete(r.threadSearchCancels, key)
		r.threadSearchMu.Unlock()
	}
}

// handleThreadSearchCancelRuntime acknowledges a cancellation request. Unknown,
// repeated and cross-family cancellations are harmless no-ops, and the
// interrupted search reports its own failure once it stops (Rust #62132).
func (r *RuntimeRouter) handleThreadSearchCancelRuntime(request *Request, streaming bool) (*ThreadSearchCancelResponse, error) {
	var params ThreadSearchCancelParams
	if request != nil {
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
	}
	if r != nil && request != nil {
		key := threadSearchCancelKey(request.ConnectionID, streaming, params.RequestID)
		r.threadSearchMu.Lock()
		cancel := r.threadSearchCancels[key]
		r.threadSearchMu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	return &ThreadSearchCancelResponse{}, nil
}

// cancelThreadSearchesForConnection stops every search a closing connection
// owns (Rust #62132: disconnecting stops active searches).
func (r *RuntimeRouter) cancelThreadSearchesForConnection(connectionID string) {
	if r == nil {
		return
	}
	prefix := normalizeConnectionID(connectionID) + "\x00"
	r.threadSearchMu.Lock()
	var cancels []context.CancelFunc
	for key, cancel := range r.threadSearchCancels {
		if strings.HasPrefix(key, prefix) {
			cancels = append(cancels, cancel)
			delete(r.threadSearchCancels, key)
		}
	}
	r.threadSearchMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// localHistoryAccountFilter resolves the ChatGPT identity for
// currentAccountOnly listings. API-key logins see all local history, matching
// Rust #58918.
func (r *RuntimeRouter) localHistoryAccountFilter() *session.HistoryAccount {
	snapshot := r.currentCachedAuthSnapshot()
	if snapshot != nil && snapshot.Mode() == "api-key" {
		return nil
	}
	filter := &session.HistoryAccount{}
	if snapshot != nil {
		filter.UserID = auth.ChatGPTUserIDFromAuth(snapshot)
		filter.AccountID = auth.AccountIDFromAuthForRestrictions(snapshot)
	}
	return filter
}

func (r *RuntimeRouter) applyRuntimeThreadStatuses(result any) {
	if r == nil {
		return
	}
	switch response := result.(type) {
	case *ThreadListResponse:
		if response == nil {
			return
		}
		for i := range response.Data {
			r.applyRuntimeThreadStatus(&response.Data[i])
		}
	case *ThreadSearchResponse:
		if response == nil {
			return
		}
		for i := range response.Data {
			r.applyRuntimeThreadStatus(&response.Data[i].Thread)
		}
	}
}

func (r *RuntimeRouter) applyRuntimeThreadStatus(thread *Thread) {
	if r == nil || thread == nil || thread.ID == "" {
		return
	}
	status := r.requireThreadStatus().LoadedStatusForThread(thread.ID)
	if status.Type == NotLoadedStatus().Type {
		return
	}
	thread.Status = status
	r.applyLiveThreadModelSettings(thread)
	record, err := r.threadRecord(session.ThreadID(thread.ID), true, false)
	if err != nil || record == nil || !runtimeRecordIsThreadSpawn(record) {
		return
	}
	canAccept := !knownRuntimeMultiAgentVersion(record.Metadata.MultiAgentVersion).UsesV2Runtime()
	thread.CanAcceptDirectInput = &canAccept
}

func runtimeRecordIsThreadSpawn(record *session.Record) bool {
	if record == nil {
		return false
	}
	threadSource := strings.ToLower(strings.NewReplacer("_", "", "-", "", "/", "", ":", "", " ", "").Replace(strings.TrimSpace(record.Metadata.ThreadSource)))
	source := strings.ToLower(strings.NewReplacer("_", "", "-", "", "/", "", ":", "", " ", "").Replace(strings.TrimSpace(record.Metadata.Source)))
	return threadSource == "subagentthreadspawn" || source == "subagentthreadspawn"
}

// ensureDirectInputAllowed mirrors Rust's ensure_direct_input_allowed: direct
// app-server input (turn start, steer, queued input, settings updates) is
// rejected for multi-agent V2 thread-spawn subagents unless the request is
// internal. The same policy drives thread CanAcceptDirectInput reporting.
// directInputToMultiAgentV2SubagentError mirrors Rust's
// DIRECT_INPUT_TO_MULTI_AGENT_V2_SUBAGENT_ERROR.
const directInputToMultiAgentV2SubagentError = "direct app-server input is not allowed for multi-agent v2 sub-agents"

func (r *RuntimeRouter) ensureDirectInputAllowed(request *Request, threadID string) error {
	if r == nil || request == nil || request.Internal {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || !runtimeRecordIsThreadSpawn(record) {
		return nil
	}
	if knownRuntimeMultiAgentVersion(record.Metadata.MultiAgentVersion).UsesV2Runtime() {
		return jsonRPCInvalidRequest(directInputToMultiAgentV2SubagentError)
	}
	return nil
}

// runtimeRecordIsSubagent reports whether a thread is a subagent (delegate)
// thread: agent-tool spawns (subAgentThreadSpawn / Originator=subagent), the
// generic subagent source, and the subagent review/compact/other and memory
// consolidation kinds. Rust 95aada11c4 (#38205) requires every delegated
// session to run with the `never` approval policy; this predicate feeds the
// central enforcement in prepareTurnStartParams so approval-requiring commands
// and MCP tool calls are denied within the delegate instead of being forwarded
// to the parent session.
func runtimeRecordIsSubagent(record *session.Record) bool {
	if record == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(record.Metadata.Originator), "subagent") {
		return true
	}
	normalize := func(value string) string {
		return strings.ToLower(strings.NewReplacer("_", "", "-", "", "/", "", ":", "", " ", "").Replace(strings.TrimSpace(value)))
	}
	switch normalize(record.Metadata.ThreadSource) {
	case "subagent", "subagentreview", "subagentcompact", "subagentother", "subagentthreadspawn", "memoryconsolidation":
		return true
	}
	switch normalize(record.Metadata.Source) {
	case "subagent", "subagentreview", "subagentcompact", "subagentother", "subagentthreadspawn":
		return true
	}
	return false
}

// turnThreadIsSubagent reports whether a turn's thread is a delegated subagent,
// mirroring Rust's SessionSource::is_non_root_agent(). A missing store, unknown
// thread, or lookup error fails open (treated as a root agent) so a transient
// store issue never silently strips root-only tools.
func (r *RuntimeRouter) turnThreadIsSubagent(threadID string) bool {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	record, err := r.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil || record == nil {
		return false
	}
	return runtimeRecordIsSubagent(record)
}

// freeformAsyncToolAvailable mirrors Rust #45124 and #63069: the root agent
// opts in through either the model catalog or the send_message_to_user_async
// feature, while a spawned subagent needs its own independent opt-in.
func freeformAsyncToolAvailable(rootAgent bool, catalogTools []string, featureEnabled bool, subagentEnabled bool) bool {
	if !rootAgent {
		return subagentEnabled
	}
	if featureEnabled {
		return true
	}
	for _, name := range catalogTools {
		if name == tool.DefaultSendMessageToUserAsyncToolName {
			return true
		}
	}
	return false
}

// requestUserInputAsyncAvailable mirrors Rust #51908: the structured async
// question tool requires the user-input setting, a root agent, and either the
// current or legacy model capability name.
func requestUserInputAsyncAvailable(rootAgent bool, enabled bool, catalogTools []string) bool {
	if !rootAgent || !enabled {
		return false
	}
	for _, name := range catalogTools {
		if name == tool.DefaultRequestUserInputAsyncToolName || name == tool.DefaultSendUserMessageAsyncToolName {
			return true
		}
	}
	return false
}

func runtimeThreadListShouldDefaultModelProvider(request *Request, params *ThreadListParams) bool {
	if request == nil || params == nil {
		return false
	}
	if params.ParentThreadID != nil || params.AncestorThreadID != nil {
		return false
	}
	if len(params.ModelProviders) > 0 {
		return false
	}
	raw, ok := rawParam(request, "modelProviders")
	if !ok {
		return true
	}
	return strings.TrimSpace(string(raw)) == "null"
}

func (r *RuntimeRouter) runtimeThreadListDefaultModelProvider() string {
	if r == nil {
		return model.OpenAIProviderID
	}
	read, err := r.requireConfig().Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return model.OpenAIProviderID
	}
	return firstNonEmpty(stringFromMap(read.Config, "model_provider"), stringFromMap(read.Config, "modelProvider"), model.OpenAIProviderID)
}

func requestWithRuntimeParams(request *Request, params any) (*Request, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: request is nil", ErrInvalidRequest)
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	updated := *request
	updated.Params = data
	return &updated, nil
}

func (r *RuntimeRouter) handleThreadLifecycleRuntime(request *Request) (any, error) {
	lifecycleIDs := r.lifecycleSubtreeIDs(request)
	// Only archive/delete run session-end hooks from a pre-change snapshot.
	// Every other lifecycle request (thread/read in particular) must not pay for
	// a thread-store read it never consumes (Rust #65767).
	var lifecycleRecords map[string]*session.Record
	if request != nil && (request.Method == MethodThreadArchive || request.Method == MethodThreadDelete) {
		lifecycleRecords = r.lifecycleRecordSnapshots(lifecycleIDsWithFallback(request, lifecycleIDs))
	}
	var result any
	var err error
	// Rust spawns (or resumes) a session inside `thread_spawn`, parented to the
	// spawning request's W3C carrier, and keeps the session's `session_loop` span
	// open for the thread's life (session/mod.rs), so every turn's spans nest
	// under it.
	spawning := r.threadSpawnTarget(request)
	var threadSpawnSpan *telemetry.Span
	if spawning {
		threadSpawnSpan = r.startThreadSpawnSpan(request)
		if threadSpawnSpan != nil {
			defer threadSpawnSpan.End()
		}
	}
	// Rust app-server thread_processor: the thread/start startup phase
	// breakdown ("thread_start_create_thread" and "thread_start_total").
	threadStartStartedAt := time.Now().UTC()
	createThreadStartedAt := threadStartStartedAt
	// startedProjectID carries the project thread/start staged so the first
	// composer turn can report it before the thread row exists (Rust #63545
	// ThreadStore::stage_pending_thread_metadata).
	var startedProjectID *string
	if request.Method == MethodThreadStart {
		var params ThreadStartParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := threadLifecycleSandboxPermissionsError(params.Permissions, params.Sandbox); err != nil {
			return nil, err
		}
		if err := validateRuntimeWorkspaceRootsOnHost(params.RuntimeWorkspaceRoots); err != nil {
			return nil, err
		}
		if err := r.validateThreadStartEnvironments(&params); err != nil {
			return nil, err
		}
		// Rust #61382: an explicit external clock needs a host-provided
		// provider; thread startup fails instead of asking the client.
		if cfg, cfgErr := r.effectiveConfigForThreadStart(&params); cfgErr != nil {
			return nil, cfgErr
		} else if _, timeErr := r.resolveTimeProviderForConfig(cfg); timeErr != nil {
			return nil, timeErr
		}
		startedProjectID = params.ProjectID
		if params.ProjectID != nil {
			if strings.TrimSpace(*params.ProjectID) == "" {
				return nil, jsonRPCInvalidRequest("projectId must not be empty")
			}
			if r.services.StateRuntime != nil {
				project, projectErr := r.services.StateRuntime.GetProject(context.Background(), *params.ProjectID)
				if projectErr != nil {
					return nil, fmt.Errorf("failed to read project: %w", projectErr)
				}
				if project == nil {
					return nil, jsonRPCInvalidRequest(fmt.Sprintf("project not found: %s", *params.ProjectID))
				}
			}
		}
		if errors := r.requireHooksDiscovery().ManagedRequiredHookLoadErrors(r.effectiveThreadStartCWD(&params)); len(errors) > 0 {
			return nil, fmt.Errorf("failed to load required managed hooks: %s", strings.Join(errors, "; "))
		}
		var handled bool
		result, handled, err = r.handleEphemeralThreadStartRuntime(request)
		if err != nil {
			return nil, err
		}
		if !handled {
			result, err = r.services.ThreadRouter.dispatch(request)
		}
		if err == nil {
			r.recordStartupPhase("thread_start_create_thread", time.Since(createThreadStartedAt), "ready")
		}
	} else if request.Method == MethodThreadFork {
		var forkParams ThreadForkParams
		if err := request.DecodeParams(&forkParams); err == nil {
			if err := validateRuntimeWorkspaceRootsOnHost(forkParams.RuntimeWorkspaceRoots); err != nil {
				return nil, err
			}
		}
		var handled bool
		result, handled, err = r.handleActiveThreadForkRuntime(request)
		if err != nil {
			return nil, err
		}
		if !handled {
			result, handled, err = r.handleEphemeralThreadForkRuntime(request)
			if err != nil {
				return nil, err
			}
		}
		if !handled {
			result, err = r.services.ThreadRouter.dispatch(request)
		}
	} else if request.Method == MethodThreadDelete {
		if err := r.rejectEphemeralThreadDelete(request); err != nil {
			return nil, err
		}
		result, err = r.services.ThreadRouter.dispatch(request)
	} else {
		result, err = r.services.ThreadRouter.dispatch(request)
	}
	if err != nil {
		return nil, err
	}
	switch request.Method {
	case MethodThreadStart, MethodThreadFork:
		if response, ok := result.(*ThreadStartResponse); ok && response.Thread != nil {
			// The new thread's session loop starts with the spawn and outlives
			// this request.
			r.startThreadSessionSpan(response.Thread.ID, threadSpawnSpan)
			if request.Method == MethodThreadStart {
				cfg, configErr := r.effectiveMCPConfigForThreadStartRequest(request)
				if configErr != nil {
					r.rollbackThreadStartInitialization(response.Thread.ID)
					return nil, configErr
				}
				if validateErr := r.validateRequiredMCPServers(response.Thread.ID, cfg); validateErr != nil {
					r.rollbackThreadStartInitialization(response.Thread.ID)
					return nil, validateErr
				}
			}
			r.applyThreadStartConfigSnapshot(response, request)
			if request.Method == MethodThreadStart && !response.Thread.Ephemeral {
				r.recordPendingThreadProject(response.Thread.ID, startedProjectID)
			}
			if strings.TrimSpace(response.Model) == "" && r.threadStartUsesExplicitProviderCatalog(request) {
				r.rollbackThreadStartInitialization(response.Thread.ID)
				return nil, jsonRPCInvalidRequest("No models are available. Set `model` explicitly or check your model catalog configuration.")
			}
			if err := r.applyThreadStartInstructionSources(response, request); err != nil {
				r.rollbackThreadStartInitialization(response.Thread.ID)
				return nil, err
			}
			r.applyThreadStartOriginator(response, request)
			r.emitThreadReadyLifecycle(response.Thread.ID)
			r.markRuntimeSeedRollout(response, request)
			if err := r.installThreadSubscription(response, request.normalizedConnectionID()); err != nil {
				return nil, err
			}
			if request.Method == MethodThreadStart {
				// Rust reports the session-start telemetry when the core session is
				// constructed, before the thread-started event.
				var startParams ThreadStartParams
				_ = request.DecodeParams(&startParams)
				r.emitConversationStartsRecords(context.Background(), response.Thread.ID,
					r.effectiveConfigForSessionTelemetry(), &startParams)
			}
			// Rust #44944: retain the provider route this thread was admitted with.
			r.captureThreadModelProviderRouteByID(response.Thread.ID)
			if request.Method == MethodThreadStart && r.services.StateRuntime != nil {
				var startParams ThreadStartParams
				if request.DecodeParams(&startParams) == nil && startParams.ProjectID != nil {
					projectID := strings.TrimSpace(*startParams.ProjectID)
					if _, _, projectErr := r.services.StateRuntime.SetThreadProject(context.Background(), response.Thread.ID, &projectID); projectErr != nil {
						r.rollbackThreadStartInitialization(response.Thread.ID)
						return nil, fmt.Errorf("failed to assign thread project: %w", projectErr)
					}
					r.notifyThreadProjectUpdated(request, response.Thread.ID, &projectID)
				}
			}
			if r.services.Skills != nil && r.localEnvironmentEnabled() {
				r.services.Skills.WatchCWDs([]string{response.Thread.CWD})
			}
			r.emitThreadStartAnalytics(context.Background(), request.normalizedConnectionID(), response, request)
			r.emitThreadStartedMetric(context.Background(), response.Thread)
			r.emitThreadConfigWarnings(response.Thread.CWD)
			if shouldEmitThreadStartedNotification(response.Thread) {
				r.notify(NotificationThreadStarted, &ThreadStartedNotification{Thread: threadStartedNotificationThread(response.Thread)})
			}
			if request.Method == MethodThreadStart {
				r.startMemoriesStartupTask(response, request)
				if err := r.startHostServiceTier(hostRequestContext(request), response); err != nil {
					return nil, err
				}
				r.scheduleStartupPrewarm(response)
				// Rust records the whole thread/start latency once the client has
				// been notified and the post-start work has been scheduled.
				r.recordStartupPhase("thread_start_total", time.Since(threadStartStartedAt), "ready")
			}
		} else if response, ok := result.(*ThreadForkResponse); ok && response.Thread != nil {
			r.startThreadSessionSpan(response.Thread.ID, threadSpawnSpan)
			var forkParams ThreadForkParams
			suppressThreadStarted := false
			if request.DecodeParams(&forkParams) == nil {
				suppressThreadStarted = forkParams.AttachToSource
				if !forkParams.ExcludeTurns && response.Thread.HistoryMode == ThreadHistoryPaginated {
					r.notifyPaginatedHistoryDeprecation(request,
						"Full-history hydration is deprecated for paginated threads; use `excludeTurns: true`, then page with `thread/turns/list` and `thread/items/list`.")
				}
				if r.networkApproval != nil {
					r.networkApproval.syncApprovedHostsForFork(forkParams.ThreadID, response.Thread.ID)
				}
			}
			if err := r.installThreadSubscription(response, request.normalizedConnectionID()); err != nil {
				return nil, err
			}
			// A fork replays the source history into a fresh thread, so the
			// reusable Guardian reviewer must not carry the source's rationale
			// (Rust #45413).
			r.resetGuardianAfterParentHistoryReset(response.Thread.ID)
			// Rust #44944: the fork inherits its own retained provider route.
			r.captureThreadModelProviderRouteByID(response.Thread.ID)
			r.emitThreadReadyLifecycle(response.Thread.ID)
			r.emitThreadForkAnalytics(context.Background(), request.normalizedConnectionID(), response, request)
			r.emitThreadStartedMetric(context.Background(), response.Thread)
			r.notifyRestoredTokenUsage(response)
			if !suppressThreadStarted && shouldEmitThreadStartedNotification(response.Thread) {
				r.notify(NotificationThreadStarted, &ThreadStartedNotification{Thread: threadStartedNotificationThread(response.Thread)})
			}
		}
	case MethodThreadArchive:
		archivedIDs := lifecycleIDsWithFallback(request, lifecycleIDs)
		if response, ok := result.(*ThreadArchiveResponse); ok {
			archivedIDs = response.archivedThreadIDs
		}
		for _, threadID := range session.ArchiveNotificationOrder(archivedIDs) {
			r.runSessionEndHookOnce(lifecycleRecords[string(threadID)], "archive")
			r.markThreadUnloaded(string(threadID))
			r.notify(NotificationThreadArchived, &ThreadIDNotification{ThreadID: string(threadID)})
		}
	case MethodThreadUnarchive:
		if response, ok := result.(*ThreadUnarchiveResponse); ok && response.Thread != nil {
			restored := response.RestoredThreadIDs
			if len(restored) == 0 {
				restored = []session.ThreadID{session.ThreadID(response.Thread.ID)}
			}
			for _, threadID := range restored {
				r.notify(NotificationThreadUnarchived, &ThreadIDNotification{ThreadID: string(threadID)})
			}
		}
	case MethodThreadDelete:
		for _, threadID := range session.DeleteOrderForSubtree(lifecycleIDsWithFallback(request, lifecycleIDs)) {
			r.discardRuntimeAgentMessages(string(threadID))
			r.clearPendingThreadProject(string(threadID))
			r.deleteExecutedToolCallRecorder(string(threadID))
			r.runSessionEndHookOnce(lifecycleRecords[string(threadID)], "delete")
			r.markThreadUnloaded(string(threadID))
			r.notify(NotificationThreadDeleted, &ThreadIDNotification{ThreadID: string(threadID)})
		}
	case MethodThreadSetName, MethodThreadNameSet:
		if params, ok := lifecycleSetNameParams(request); ok {
			r.notify(NotificationThreadNameUpdated, &ThreadNameUpdatedNotification{ThreadID: params.ThreadID, ThreadName: &params.Name})
		}
	case MethodThreadReadStateUpdate:
		if response, ok := result.(*ThreadReadStateUpdateResponse); ok && response != nil {
			var params ThreadReadStateUpdateParams
			if request.DecodeParams(&params) == nil {
				r.notifyThreadReadStateChanged(params.ThreadID, response.ReadState)
			}
		}
	}
	return result, nil
}

func (r *RuntimeRouter) lifecycleRecordSnapshots(ids []session.ThreadID) map[string]*session.Record {
	out := make(map[string]*session.Record, len(ids))
	for _, id := range ids {
		record, err := r.threadRecord(id, true, true)
		if err == nil && record != nil {
			out[string(id)] = cloneRuntimeSessionRecord(record)
		}
	}
	return out
}

func (r *RuntimeRouter) runSessionEndHookOnce(record *session.Record, reason string) {
	if r == nil || record == nil || !recordRunsSessionEndHooks(record) {
		return
	}
	threadID := string(record.ID)
	r.sessionEndMu.Lock()
	if r.sessionEnded == nil {
		r.sessionEnded = map[string]struct{}{}
	}
	if _, ok := r.sessionEnded[threadID]; ok {
		r.sessionEndMu.Unlock()
		return
	}
	r.sessionEnded[threadID] = struct{}{}
	r.sessionEndMu.Unlock()
	hooks := r.hooksForThreadTurn(threadID, record.Metadata.CWD)
	if len(hooks) == 0 {
		return
	}
	path := ""
	if r.services.ThreadRouter != nil {
		path = r.services.ThreadRouter.threadRolloutPath(record)
	}
	var transcriptPath *string
	if strings.TrimSpace(path) != "" {
		transcriptPath = &path
	}
	_, err := r.requireHookRunner().RunSessionEnd(context.Background(), &HookSessionEndRequest{
		ThreadID: threadID, CWD: record.Metadata.CWD, TranscriptPath: transcriptPath,
		Model: record.Metadata.Model, PermissionMode: record.Metadata.ApprovalPolicy,
		Reason: reason, Hooks: hooks,
	})
	if err != nil {
		slog.Warn("session end hook failed", "thread_id", threadID, "reason", reason, "error", err)
	}
	// Rust 6f647caa9b: abort outstanding background hook work during shutdown.
	r.requireHookRunner().ShutdownAsync(threadID)
}

// recordRunsSessionEndHooks mirrors Rust #64000: SessionEnd belongs to the root
// session only. A hosted child can share its root's session id, while spawned
// agents use SubagentStart/SubagentStop.
func recordRunsSessionEndHooks(record *session.Record) bool {
	if record == nil || strings.TrimSpace(string(record.ID)) == "" {
		return false
	}
	threadID := strings.TrimSpace(string(record.ID))
	if sessionID := strings.TrimSpace(record.SessionID); sessionID != "" && sessionID != threadID {
		return false
	}
	if strings.TrimSpace(string(record.ParentThreadID)) != "" || strings.TrimSpace(string(record.AttachedThreadParentID)) != "" {
		return false
	}
	source := strings.ToLower(strings.TrimSpace(record.Metadata.Source))
	source = strings.NewReplacer("-", "_", ":", "_", "/", "_").Replace(source)
	return !strings.HasPrefix(source, "subagent") && !strings.HasPrefix(source, "internal_")
}

func (r *RuntimeRouter) handleEphemeralThreadStartRuntime(request *Request) (*ThreadStartResponse, bool, error) {
	if r == nil || request == nil || request.Method != MethodThreadStart {
		return nil, false, nil
	}
	var params ThreadStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, true, err
	}
	if !params.Ephemeral {
		return nil, false, nil
	}
	if err := params.Validate(); err != nil {
		return nil, true, err
	}
	if err := threadStartHistoryModeError(&params); err != nil {
		return nil, true, err
	}
	if params.DaybreakEnabled != nil {
		// Rust #45513: an ephemeral thread cannot save the initial Daybreak
		// preference.
		return nil, true, jsonRPCInvalidRequest("daybreakEnabled is not supported for ephemeral threads")
	}
	threadID := newThreadID()
	// Rust #65770: starting an ephemeral session must not consult the thread
	// store for a stored title (or any other record). The fresh thread ID only
	// needs the in-memory duplicate check.
	if _, ok := r.ephemeralThreadRecord(threadID, false); ok {
		return nil, true, fmt.Errorf("%w: thread %s already exists", session.ErrConflict, threadID)
	}
	now := runtimeRouterNow(r).UTC()
	historyMode := string(params.HistoryMode)
	if historyMode == "" {
		historyMode = string(ThreadHistoryLegacy)
	}
	threadSource := ""
	if params.ThreadSource != nil {
		threadSource = string(*params.ThreadSource)
	}
	extra := ensureRecordExtra(threadStartExtra(&params))
	extra["ephemeral"] = true
	cwd := r.effectiveThreadStartCWD(&params)
	runtimeWorkspaceRoots := threadRuntimeWorkspaceRoots(cwd, params.RuntimeWorkspaceRoots)
	if len(runtimeWorkspaceRoots) > 0 {
		extra["runtime_workspace_roots"] = append([]string(nil), runtimeWorkspaceRoots...)
	}
	serviceTier := threadLifecycleServiceTier(params.ServiceTierSet, params.ServiceTier)
	record := &session.Record{
		ID:        threadID,
		SessionID: threadStartSessionID(&params, threadID),
		Preview:   params.Prompt,
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:                     cwd,
			Model:                   params.Model,
			ModelProvider:           params.ModelProvider,
			ServiceTier:             serviceTier,
			Source:                  string(SessionSourceAppServer),
			ThreadSource:            threadSource,
			HistoryMode:             historyMode,
			SessionPrefix:           session.PrefixForSessionID(string(threadID)),
			DynamicTools:            cloneRawMessages(params.DynamicTools),
			SelectedCapabilityRoots: rawSelectedCapabilityRoots(params.SelectedCapabilityRoots),
			Extra:                   extra,
		},
	}
	enrolled := r.daybreakProgramPropagationEnrollmentForStart(&params)
	record.DaybreakProgramPropagationEnrolled = &enrolled
	if params.Prompt != "" {
		record.Items = []session.Item{{
			ID:        "item-" + safeIdentifier(request.ID.String()),
			Type:      "message",
			Role:      "user",
			Text:      params.Prompt,
			CreatedAt: now,
			Metadata:  map[string]any{"turnId": "turn-" + safeIdentifier(request.ID.String())},
		}}
	}
	r.saveEphemeralThreadRecord(record)
	thread := BuildThread(record, "", true)
	if thread != nil {
		thread.Status = IdleStatus()
	}
	return &ThreadStartResponse{
		Thread:                  thread,
		CWD:                     cwd,
		RuntimeWorkspaceRoots:   runtimeWorkspaceRoots,
		ActivePermissionProfile: activePermissionProfileFromID(params.Permissions),
		ServiceTier:             stringPtrIfNotEmpty(serviceTier),
		DisabledPluginIDs:       disabledPluginIDsFromRecord(record),
		IsolatedDynamicTools:    threadStartRequestsIsolation(&params),
	}, true, nil
}

// daybreakProgramPropagationEnrollmentForStart mirrors Rust #62879's root
// enrollment decision: a new root joins the experiment only when the feature is
// enabled, unless the client explicitly opts out. Managed requirements take
// precedence over the client's opt-out.
func (r *RuntimeRouter) daybreakProgramPropagationEnrollmentForStart(params *ThreadStartParams) bool {
	if r == nil || params == nil {
		return false
	}
	cfg, err := r.effectiveConfigForThreadStart(params)
	if err != nil || cfg == nil {
		return false
	}
	if !features.Enabled(cfg.FeatureSettings(), "daybreak_program_propagation") {
		return false
	}
	if params.DaybreakProgramPropagationEnrolled != nil && !*params.DaybreakProgramPropagationEnrolled {
		return cfg.Requirements != nil && cfg.Requirements.FeatureRequirements["daybreak_program_propagation"]
	}
	return true
}

// daybreakProgramPropagationEnrolled reports the live enrollment the thread
// recorded at startup. Stored metadata does not carry it, so a cold thread
// reports false.
func (r *RuntimeRouter) daybreakProgramPropagationEnrolled(threadID string) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if r.services.ThreadRouter != nil {
		if enrolled, ok := r.services.ThreadRouter.daybreakProgramPropagationEnrollmentValue(session.ThreadID(threadID)); ok {
			return enrolled
		}
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || record.DaybreakProgramPropagationEnrolled == nil {
		return false
	}
	return *record.DaybreakProgramPropagationEnrolled
}

func (r *RuntimeRouter) markRuntimeSeedRollout(response *ThreadStartResponse, request *Request) {
	if r == nil || response == nil || response.Thread == nil || request == nil {
		return
	}
	var params ThreadStartParams
	if err := request.DecodeParams(&params); err != nil {
		return
	}
	if params.Ephemeral || strings.TrimSpace(params.Prompt) == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(response.Thread.ID), true, true)
	if err != nil || record == nil || runtimeRecordEphemeral(record) {
		return
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra[runtimeSeedRolloutExtraKey] = true
	_ = r.runtimeSaveThreadRecord(record)
}

func (r *RuntimeRouter) handleEphemeralThreadForkRuntime(request *Request) (*ThreadForkResponse, bool, error) {
	if r == nil || request == nil || request.Method != MethodThreadFork || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, false, nil
	}
	var params ThreadForkParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, true, err
	}
	if !params.Ephemeral {
		return nil, false, nil
	}
	if err := params.Validate(); err != nil {
		return nil, true, err
	}
	if err := threadLifecycleSandboxPermissionsError(params.Permissions, params.Sandbox); err != nil {
		return nil, true, err
	}
	mode := params.HistoryMode
	if mode == "" {
		mode = session.ForkAll
	}
	sourceID, err := threadForkSourceID(&params)
	if err != nil {
		return nil, true, err
	}
	sourceLocks, err := r.services.ThreadRouter.acquireForkSourceWriter(sourceID)
	if err != nil {
		return nil, true, err
	}
	defer closeTemporaryWriters(sourceLocks)
	var sourceRecord *session.Record
	if params.Path != nil && strings.TrimSpace(*params.Path) != "" {
		sourceRecord, err = r.services.ThreadRouter.readThreadRecordFromRolloutPath(*params.Path, true, true)
		if err != nil {
			return nil, true, err
		}
	} else {
		sourceRecord, err = r.threadRecordForFork(sourceID, true, true)
		if err != nil {
			return nil, true, err
		}
	}
	if sourceRecord != nil && sourceRecord.Archived {
		return nil, true, threadResumeArchivedError(sourceRecord.ID)
	}
	if params.ExperimentalPredictionMode && (r.threads == nil || !r.threads.HasLiveThread(session.ThreadID(sourceID))) {
		return nil, true, jsonRPCInvalidRequest("`experimentalPredictionMode` requires a loaded parent")
	}
	if unmaterializedThread(sourceRecord) && !threadUsesPaginatedHistory(sourceRecord) {
		return nil, true, jsonRPCInvalidRequest(fmt.Sprintf("no rollout found for thread id %s", sourceRecord.ID))
	}
	if err := validatePaginatedForkParams(sourceRecord, &params); err != nil {
		return nil, true, err
	}
	r.attachRolloutTurnSnapshots(sourceRecord)
	forkOptions := session.ForkOptions{
		Mode:         mode,
		LastN:        params.LastN,
		LastTurnID:   params.LastTurnID,
		BeforeTurnID: params.BeforeTurnID,
		Ephemeral:    true,
		Now:          runtimeRouterNow(r).UTC(),
	}
	if params.InheritedSessionID != nil {
		// Rust #61945: only a host-started fork may name the root session.
		forkOptions.SessionID = strings.TrimSpace(*params.InheritedSessionID)
	}
	if historyBase, prepared, prepareErr := r.services.ThreadRouter.preparePaginatedForkHistoryBase(sourceRecord, &params); prepareErr != nil {
		return nil, true, prepareErr
	} else if prepared {
		forkOptions.HistoryBase, forkOptions.HistoryBaseSet = historyBase, true
	}
	record, err := r.services.ThreadRouter.store.ForkRecord(sourceRecord, forkOptions)
	if err != nil {
		return nil, true, threadForkRecordError(err)
	}
	if err := r.copyForkSessionModelIDs(sourceRecord.SessionID, record.SessionID); err != nil {
		_ = r.services.ThreadRouter.store.Delete(record.ID)
		return nil, true, fmt.Errorf("failed to copy session model IDs for fork: %w", err)
	}
	// Rust #62879: a fork receives no live propagation enrollment.
	ephemeralForkEnrolled := false
	record.DaybreakProgramPropagationEnrolled = &ephemeralForkEnrolled
	if strings.TrimSpace(params.BeforeTurnID) == "" && strings.TrimSpace(params.LastTurnID) == "" {
		r.appendLiveThreadItemsForFork(sourceID, record, mode, params.ExcludeTurns)
	}
	if params.ExperimentalPredictionMode {
		enableThreadConfigFeatureOverride(record, "reasoning_effort_override")
		// Rust thread_processor.rs inserts `compact::AutoCompactionDisabled` into
		// every prediction fork's thread extension data, so the fork never runs
		// automatic compaction (#65473).
		markThreadAutoCompactionDisabled(record)
	}
	r.forkGuardianReviewHistory(sourceRecord, string(record.ID), params.BeforeTurnID, params.LastTurnID, params.LastN)
	if !params.Ephemeral {
		if err := r.services.ThreadRouter.retainLiveThread(record); err != nil {
			_ = r.services.ThreadRouter.store.Delete(record.ID)
			return nil, true, err
		}
	}
	applyThreadForkName(record, sourceRecord)
	if params.ThreadSource != nil {
		value := string(*params.ThreadSource)
		record.Metadata.ThreadSource = value
	}
	applyThreadForkOverrides(record, &params)
	restoredForkSettings := restoredThreadSettings{}
	if sourceRecord != nil && !runtimeRouterThreadIsLive(r, sourceRecord.ID) {
		// Rust #57227: an unloaded source restores the settings it acknowledged
		// instead of the stale TurnContext recorded by a running turn.
		restoredForkSettings = r.services.ThreadRouter.restorePersistedForkSettings(sourceRecord, record, &params)
	}
	// Rust #45579: an ephemeral fork carries no attachments.
	applyThreadForkAttachments(sourceRecord, record, true, runtimeRouterNow(r))
	// Rust #44349: forked threads report `fork`, not `startup`.
	setThreadRecordPendingSessionStartSource(record, SessionStartSourceFork)
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra["ephemeral"] = true
	if params.ExperimentalPredictionMode && params.ExperimentalDisablePredictionMcp &&
		r.predictionForkDisablesMCP(sourceRecord, record) {
		// Rust #57287: the fork's MCP projection is empty; with the feature
		// enabled it keeps the parent's inherited declarations instead of
		// sending a new catalog, and records the MCP-unavailable notice.
		record.Metadata.Extra[predictionMCPServersDisabledKey] = true
		if r.predictionPreserveParentToolsEnabled(record) {
			record.Items = append(record.Items, predictionMCPUnavailableNoticeItem(runtimeRouterNow(r).UTC()))
		}
	}
	// Rust #61535 fork_options_from_parent: a prediction fork copies the live
	// parent's captured request country into its initial thread settings.
	if params.ExperimentalPredictionMode {
		if country := r.capturedRequestCountryForThread(string(sourceID)); !country.IsOmitted() {
			record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
			record.Metadata.Extra[requestCountryExtraKey] = requestCountryExtraValue(country)
		}
	}
	r.saveEphemeralThreadRecord(record)
	responseRecord := record
	if params.ExcludeTurns {
		responseRecord = cloneRuntimeSessionRecord(record)
		responseRecord.Items = nil
	}
	thread := BuildThread(responseRecord, "", !params.ExcludeTurns)
	if thread != nil {
		thread.Status = IdleStatus()
	}
	return &ThreadForkResponse{
		Thread:                  thread,
		ApprovalPolicy:          restoredForkSettings.approvalPolicyResponse(params.ApprovalPolicy),
		ApprovalsReviewer:       restoredForkSettings.approvalsReviewerResponse(params.ApprovalsReviewer),
		CWD:                     record.Metadata.CWD,
		Model:                   record.Metadata.Model,
		ModelProvider:           record.Metadata.ModelProvider,
		Sandbox:                 params.Sandbox,
		ServiceTier:             stringPtrIfNotEmpty(record.Metadata.ServiceTier),
		ReasoningEffort:         stringPtrIfNotEmpty(threadRecordReasoningEffort(record)),
		RuntimeWorkspaceRoots:   threadRecordRuntimeWorkspaceRoots(record, record.Metadata.CWD, nil),
		ActivePermissionProfile: restoredForkSettings.activePermissionProfileResponse(params.Permissions),
		DisabledPluginIDs:       disabledPluginIDsFromRecord(record),
	}, true, nil
}

// enableThreadConfigFeatureOverride records one enabled feature in a thread's
// effective configuration overrides without disturbing the inherited ones.
func enableThreadConfigFeatureOverride(record *session.Record, feature string) {
	feature = strings.TrimSpace(feature)
	if record == nil || feature == "" {
		return
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	// Store overrides in their dotted form so the order in which
	// applyRuntimeConfigOverrides walks the map cannot drop inherited features.
	overrides := map[string]any{}
	flattenThreadConfigOverrides("", threadRecordConfigOverrides(record), overrides)
	overrides["features."+feature] = true
	record.Metadata.Extra["config"] = overrides
}

func flattenThreadConfigOverrides(prefix string, values map[string]any, out map[string]any) {
	for key, value := range values {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		if nested, ok := value.(map[string]any); ok {
			flattenThreadConfigOverrides(path, nested, out)
			continue
		}
		out[path] = value
	}
}

func (r *RuntimeRouter) rejectEphemeralThreadDelete(request *Request) error {
	var params ThreadDeleteParams
	if request == nil || request.DecodeParams(&params) != nil || strings.TrimSpace(params.ThreadID) == "" {
		return nil
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return jsonRPCInvalidRequest(fmt.Sprintf("thread is not persisted and cannot be deleted: %s", params.ThreadID))
	}
	return nil
}

func runtimeRouterNow(r *RuntimeRouter) time.Time {
	if r != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.now != nil {
		if now := r.services.ThreadRouter.now().UTC(); !now.IsZero() {
			return now
		}
	}
	return time.Now().UTC()
}

// runtimeRouterThreadIsLive reports whether a thread is currently loaded; a
// live thread's in-memory settings are authoritative over rollout history.
func runtimeRouterThreadIsLive(r *RuntimeRouter, threadID session.ThreadID) bool {
	if r == nil || r.threads == nil || strings.TrimSpace(string(threadID)) == "" {
		return false
	}
	return r.threads.LiveThread(threadID) != nil
}

func (r *RuntimeRouter) applyThreadStartInstructionSources(response *ThreadStartResponse, request *Request) error {
	if r == nil || response == nil || response.Thread == nil || request == nil {
		return nil
	}
	var params ThreadStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil
	}
	// Rust #67966: an isolated thread takes its instructions from the host only.
	// Local prompts, workspace context and AGENTS.md never enter the thread, so
	// no instruction sources are reported or remembered.
	if threadStartRequestsIsolation(&params) {
		record, err := r.threadRecord(session.ThreadID(response.Thread.ID), true, true)
		if err != nil || record == nil {
			return nil
		}
		response.InstructionSources = nil
		if params.BaseInstructions != nil {
			record.Metadata.BaseInstructions = *params.BaseInstructions
		}
		record.Metadata.BaseInstructionsProvenance = &session.BaseInstructionsProvenance{Type: session.BaseInstructionsProvenanceCustom}
		setThreadRecordInstructionSources(record, nil)
		_ = r.runtimeSaveThreadRecord(record)
		return nil
	}
	var cfg *config.Config
	if loaded, cfgErr := r.effectiveConfigForThreadStart(&params); cfgErr == nil {
		cfg = loaded
	}
	originator := r.threadStartOriginator(&params, request)
	parts, err := r.threadStartInstructionParts(&params)
	if err != nil {
		return err
	}
	instructions := joinInstructionsParts(parts.global, parts.project)
	sources := parts.sources
	response.InstructionSources = sources
	configuredBaseInstructions := ""
	if cfg != nil {
		configuredBaseInstructions, _ = appBaseInstructionsForConfig(cfg)
	}
	baseInstructions := firstNonEmpty(stringPtrValue(params.BaseInstructions), instructions, configuredBaseInstructions)
	record, err := r.threadRecord(session.ThreadID(response.Thread.ID), true, true)
	if err != nil || record == nil {
		return nil
	}
	if strings.TrimSpace(baseInstructions) != "" {
		record.Metadata.BaseInstructions = baseInstructions
		record.Metadata.BaseInstructionsProvenance = &session.BaseInstructionsProvenance{Type: session.BaseInstructionsProvenanceCustom}
		// Rust #44675: remember the AGENTS.md split so a running session can
		// refresh the global part without re-discovering the repository.
		if stringPtrValue(params.BaseInstructions) == "" && strings.TrimSpace(instructions) != "" {
			record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
			record.Metadata.Extra["instructions_global"] = strings.TrimSpace(parts.global)
			record.Metadata.Extra["instructions_project"] = strings.TrimSpace(parts.project)
			record.Metadata.Extra["instructions_project_cwd"] = strings.TrimSpace(parts.projectCWD)
			record.Metadata.Extra["instructions_project_trust"] = strings.TrimSpace(parts.projectTrust)
			record.Metadata.Extra["instructions_project_budget"] = parts.projectBudget
			record.Metadata.Extra["instructions_from_agents_md"] = true
		}
	} else if params.BaseInstructions != nil {
		// An explicit empty value suppresses model instructions and is still a
		// caller-owned choice that must survive a resumed turn.
		record.Metadata.BaseInstructionsProvenance = &session.BaseInstructionsProvenance{Type: session.BaseInstructionsProvenanceCustom}
	} else if len(sources) == 0 {
		modelID := firstNonEmpty(strings.TrimSpace(params.Model), strings.TrimSpace(record.Metadata.Model))
		personality := stringPtrValue(params.Personality)
		if cfg != nil {
			personality = firstNonEmpty(personality, stringConfigValue(cfg, "personality"))
		}
		if info := r.modelInfoForRuntimeWithPersonality(modelID, cfg, personality, originator); info != nil {
			if generated := strings.TrimSpace(info.ModelInstructions(personality)); generated != "" {
				if cfg != nil && !cfg.UpdatePlanEnabled() && modelUsesBundledInstructions(info) {
					generated = promptctx.WithoutUpdatePlanInstructions(generated)
				}
				record.Metadata.BaseInstructions = generated
				record.Metadata.BaseInstructionsProvenance = &session.BaseInstructionsProvenance{Type: session.BaseInstructionsProvenanceModel, Model: info.Slug}
			}
		}
	}
	r.emitInstructionWarnings(response.Thread.ID, parts.warnings)
	setThreadRecordInstructionSources(record, sources)
	_ = r.runtimeSaveThreadRecord(record)
	return nil
}

func (r *RuntimeRouter) threadStartOriginatorInfo(params *ThreadStartParams, request *Request) (string, ClientInfo) {
	if params == nil {
		return "", ClientInfo{}
	}
	originator := strings.TrimSpace(stringPtrValue(params.ServiceName))
	var clientInfo ClientInfo
	if originator == "" && request != nil {
		if info, ok := r.connectionClientInfo(request.normalizedConnectionID()); ok {
			clientInfo = info
			originator = strings.TrimSpace(info.Name)
		}
	}
	return originator, clientInfo
}

func (r *RuntimeRouter) threadStartOriginator(params *ThreadStartParams, request *Request) string {
	originator, _ := r.threadStartOriginatorInfo(params, request)
	return originator
}

func (r *RuntimeRouter) applyThreadStartOriginator(response *ThreadStartResponse, request *Request) {
	if r == nil || response == nil || response.Thread == nil || request == nil {
		return
	}
	var params ThreadStartParams
	if err := request.DecodeParams(&params); err != nil {
		return
	}
	originator, clientInfo := r.threadStartOriginatorInfo(&params, request)
	if strings.TrimSpace(originator) == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(response.Thread.ID), true, true)
	if err != nil || record == nil {
		return
	}
	record.Metadata.Originator = strings.TrimSpace(originator)
	// Rust attributes threads started by the VS Code client to `vscode` and
	// reports the running CLI version on the thread. The extension uses these
	// fields when grouping and diagnosing sessions.
	if strings.EqualFold(strings.TrimSpace(clientInfo.Name), "codex_vscode") || strings.EqualFold(strings.TrimSpace(clientInfo.Name), "vscode") {
		record.Metadata.Source = string(SessionSourceVsCode)
		response.Thread.Source = SessionSourceVsCode
	}
	record.Metadata.CLIVersion = appServerVersion()
	response.Thread.CLIVersion = record.Metadata.CLIVersion
	_ = r.runtimeSaveThreadRecord(record)
}

// effectiveThreadStartApprovalsReviewer resolves the reviewer a starting thread
// will use (Rust #65236): the explicit selection when the request carries one,
// otherwise the eligible auto_review default.
func (r *RuntimeRouter) effectiveThreadStartApprovalsReviewer(cfg *config.Config, params *ThreadStartParams, cwd string, runtimeWorkspaceRoots []string) string {
	if params == nil {
		return turnApprovalsReviewerForTurn(cfg, nil)
	}
	return turnApprovalsReviewerForTurn(cfg, &turn.TurnStartParams{
		CWD:                   cwd,
		Model:                 strings.TrimSpace(params.Model),
		ApprovalPolicy:        params.ApprovalPolicy,
		ApprovalsReviewer:     cloneString(params.ApprovalsReviewer),
		SandboxPolicy:         params.Sandbox,
		Permissions:           cloneString(params.Permissions),
		RuntimeWorkspaceRoots: append([]string(nil), runtimeWorkspaceRoots...),
		Environments:          r.threadStartReviewerEnvironments(params),
	})
}

func (r *RuntimeRouter) threadStartReviewerEnvironments(params *ThreadStartParams) []map[string]any {
	if params.Environments != nil {
		return params.Environments
	}
	if r.services.Environment != nil && len(r.services.Environment.DefaultEnvironmentIDs()) > 1 {
		return []map[string]any{}
	}
	return nil
}

func (r *RuntimeRouter) applyThreadStartConfigSnapshot(response *ThreadStartResponse, request *Request) {
	if r == nil || response == nil || response.Thread == nil || request == nil {
		return
	}
	var params ThreadStartParams
	if err := request.DecodeParams(&params); err != nil {
		return
	}
	cfg, err := r.effectiveConfigForThreadStart(&params)
	if err != nil || cfg == nil {
		return
	}
	modelID := firstNonEmpty(strings.TrimSpace(params.Model), stringConfigValue(cfg, "model"))
	providerID := firstNonEmpty(strings.TrimSpace(params.ModelProvider), stringConfigValue(cfg, "model_provider"), stringConfigValue(cfg, "modelProvider"), model.OpenAIProviderID)
	originator := r.threadStartOriginator(&params, request)
	modelID, catalogModel := r.resolveThreadStartModel(cfg, &params, originator, modelID, providerID)
	reasoningEffort := firstNonEmpty(stringConfigValue(cfg, "model_reasoning_effort"), stringConfigValue(cfg, "modelReasoningEffort"))
	serviceTier := r.threadStartServiceTier(cfg, &params, modelID)
	selectedServiceTier := r.threadStartSelectedServiceTier(cfg, &params)
	response.Sandbox = threadStartResponseSandbox(params.Sandbox)
	cwd := r.effectiveThreadStartCWD(&params)
	runtimeWorkspaceRoots := threadRuntimeWorkspaceRoots(cwd, params.RuntimeWorkspaceRoots)
	response.ApprovalPolicy = params.ApprovalPolicy
	// Rust #65236: thread/start reports the reviewer the session will use rather
	// than echoing an unset request, so an eligible OpenAI session reports the
	// auto_review default.
	resolvedReviewer := r.effectiveThreadStartApprovalsReviewer(cfg, &params, cwd, runtimeWorkspaceRoots)
	response.ApprovalsReviewer = stringPtrIfNotEmpty(resolvedReviewer)
	// Rust #65563: the server enforces the managed reviewer restriction and
	// reports a fallback as a configuration warning.
	requestedReviewer := ""
	if params.ApprovalsReviewer != nil {
		requestedReviewer = *params.ApprovalsReviewer
	}
	r.emitRequirementsApprovalsReviewerWarning(cfg, requestedReviewer)
	if modelID != "" {
		response.Model = modelID
		response.Thread.Model = stringPtrIfNotEmpty(modelID)
		// Rust #59958/#59987: the start response carries the catalog entry behind
		// the model it just resolved, so it matches thread/read instead of
		// exposing the persisted value it was built from.
		response.Thread.SelectedModelInfo = selectedModelInfoFromCatalogModel(modelID, catalogModel)
	}
	if providerID != "" {
		response.ModelProvider = providerID
		response.Thread.ModelProvider = providerID
	}
	if reasoningEffort != "" {
		response.ReasoningEffort = stringPtrIfNotEmpty(reasoningEffort)
		response.Thread.ReasoningEffort = reasoningEffortPtr(reasoningEffort)
	}
	response.ServiceTier = stringPtrIfNotEmpty(serviceTier)
	response.RuntimeWorkspaceRoots = append([]string(nil), runtimeWorkspaceRoots...)
	if cwd != "" {
		response.CWD = cwd
		response.Thread.CWD = cwd
	}
	record, err := r.threadRecord(session.ThreadID(response.Thread.ID), true, true)
	if err != nil || record == nil {
		return
	}
	if modelID != "" {
		record.Metadata.Model = modelID
	}
	if providerID != "" {
		record.Metadata.ModelProvider = providerID
	}
	if modelID != "" && catalogModel != nil {
		// Keep the resolved catalog entry with the thread so thread/read and a
		// cold resume report the same metadata the start response delivered
		// (Rust #59987 resolves it from the thread's catalog on every read).
		record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
		record.Metadata.Extra["selected_model_info"] = selectedModelInfoFromCatalogModel(modelID, catalogModel)
	}
	record.Metadata.ServiceTier = serviceTier
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	sessionDefaults := threadRecordConfigOverrides(record)
	if sessionDefaults == nil {
		sessionDefaults = map[string]any{}
	}
	modelInfo := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, originator)
	applyModelTokenBudgetThreadDefaults(sessionDefaults, cfg, modelInfo)
	for key, value := range map[string]string{
		"model":                      modelID,
		"model_reasoning_effort":     reasoningEffort,
		"plan_mode_reasoning_effort": stringConfigValue(cfg, "plan_mode_reasoning_effort"),
		"service_tier":               selectedServiceTier,
		"model_reasoning_summary":    firstNonEmpty(stringConfigValue(cfg, "model_reasoning_summary"), stringConfigValue(cfg, "modelReasoningSummary")),
		"personality":                firstNonEmpty(stringPtrValue(params.Personality), stringConfigValue(cfg, "personality")),
	} {
		if strings.TrimSpace(value) != "" {
			sessionDefaults[key] = strings.TrimSpace(value)
		}
	}
	if params.ApprovalPolicy != nil {
		sessionDefaults["approval_policy"] = params.ApprovalPolicy
	}
	if params.ApprovalsReviewer != nil {
		sessionDefaults["approvals_reviewer"] = *params.ApprovalsReviewer
	}
	if params.Sandbox != nil {
		sessionDefaults["sandbox_policy"] = params.Sandbox
	}
	if params.Permissions != nil {
		// The selected profile is Rust's `ConfigOverrides::default_permissions`;
		// `permissions` is the named-profile table and must not be clobbered by
		// the selection (#45981).
		sessionDefaults["default_permissions"] = *params.Permissions
		// Keep the admitted selection in live settings and checkpoints, too.
		// Otherwise a later cwd-only update loses the profile label (#61195).
		record.Metadata.ActivePermissionProfile = strings.TrimSpace(*params.Permissions)
		_, _ = r.requireThreadExtras().UpdateSettings(&SettingsUpdateParams{
			ThreadID:    response.Thread.ID,
			Permissions: cloneString(params.Permissions),
		})
	}
	if params.RequestCountry != nil {
		_, _ = r.requireThreadExtras().UpdateSettings(&SettingsUpdateParams{
			ThreadID:       response.Thread.ID,
			RequestCountry: cloneString(params.RequestCountry),
		})
	}
	if len(sessionDefaults) > 0 {
		record.Metadata.Extra["config"] = sessionDefaults
	}
	if tokenBudget, tokenBudgetErr := cfg.TokenBudgetConfigWithDefaults(modelTokenBudgetDefaults(modelInfo)); tokenBudgetErr == nil && tokenBudget != nil {
		record.Metadata.Extra["token_budget_enabled"] = tokenBudget.Enabled
		if tokenBudget.AutoCompactFallbackPrompt != "" {
			record.Metadata.Extra["auto_compact_fallback_prompt"] = tokenBudget.AutoCompactFallbackPrompt
		} else {
			delete(record.Metadata.Extra, "auto_compact_fallback_prompt")
		}
		if tokenBudget.AutoCompactFallbackBufferTokens != nil {
			record.Metadata.Extra["auto_compact_fallback_buffer_tokens"] = *tokenBudget.AutoCompactFallbackBufferTokens
		} else {
			delete(record.Metadata.Extra, "auto_compact_fallback_buffer_tokens")
		}
		if tokenBudget.ReminderThresholdTokens != nil {
			record.Metadata.Extra["token_budget_reminder_threshold_tokens"] = *tokenBudget.ReminderThresholdTokens
		} else {
			delete(record.Metadata.Extra, "token_budget_reminder_threshold_tokens")
		}
		if strings.TrimSpace(tokenBudget.ReminderMessageTemplate) != "" {
			record.Metadata.Extra["token_budget_reminder_message_template"] = strings.TrimSpace(tokenBudget.ReminderMessageTemplate)
		} else {
			delete(record.Metadata.Extra, "token_budget_reminder_message_template")
		}
	}
	if len(runtimeWorkspaceRoots) > 0 {
		record.Metadata.Extra["runtime_workspace_roots"] = append([]string(nil), runtimeWorkspaceRoots...)
	} else {
		delete(record.Metadata.Extra, "runtime_workspace_roots")
	}
	if cwd != "" {
		record.Metadata.CWD = cwd
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return
	}
}

func threadStartResponseSandbox(value any) any {
	if text, ok := value.(string); ok {
		return threadSettingsSandboxPolicy(text)
	}
	return value
}

func (r *RuntimeRouter) effectiveThreadStartCWD(params *ThreadStartParams) string {
	if r == nil {
		return effectiveThreadStartCWD(params, processCWD())
	}
	return effectiveThreadStartCWD(params, r.threadStartDefaultCWD())
}

// startupCWD resolves the app-server's startup working directory. Production
// routers record it from the process cwd or `--cd`; embedded/test routers fall
// back to DefaultCWD and finally the process cwd.
func (r *RuntimeRouter) startupCWD() string {
	if r != nil {
		if cwd := strings.TrimSpace(r.services.StartupCWD); cwd != "" {
			return cwd
		}
		if cwd := strings.TrimSpace(r.services.DefaultCWD); cwd != "" {
			return cwd
		}
	}
	return processCWD()
}

func (r *RuntimeRouter) threadStartDefaultCWD() string {
	if r != nil {
		if cwd := strings.TrimSpace(r.services.DefaultCWD); cwd != "" {
			return cwd
		}
		if r.services.ThreadRouter != nil {
			if cwd := routerDefaultCWD(r.services.ThreadRouter); cwd != "" {
				return cwd
			}
		}
	}
	return processCWD()
}

func (r *RuntimeRouter) effectiveConfigForThreadStart(params *ThreadStartParams) (*config.Config, error) {
	cfg := &config.Config{Values: map[string]any{}}
	if r == nil || r.services.Config == nil {
		applyRuntimeConfigOverrides(cfg, threadStartConfigOverrides(params))
		if err := config.ValidateMCPServerValues(cfg.Values); err != nil {
			return nil, err
		}
		return cfg, nil
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		applyRuntimeConfigOverrides(cfg, threadStartConfigOverrides(params))
		if err := config.ValidateMCPServerValues(cfg.Values); err != nil {
			return nil, err
		}
		return cfg, nil
	}
	cwd := r.effectiveThreadStartCWD(params)
	loaded, err := config.LoadWithOptions(codexHome, &config.LoadOptions{CWD: cwd})
	if err != nil {
		return nil, err
	}
	if loaded != nil {
		cfg = loaded
	}
	applyRuntimeConfigOverrides(cfg, threadStartConfigOverrides(params))
	// Rust converts the request's `config` overrides through the typed config
	// layer, so a transport-mismatched `mcp_servers` entry fails thread/start.
	if err := config.ValidateMCPServerValues(cfg.Values); err != nil {
		return nil, err
	}
	if err := cfg.ValidateWindowsMXCRequirement(); err != nil {
		return nil, err
	}
	if err := cfg.ValidateModelProviderSelection(); err != nil {
		return nil, err
	}
	if cfg.Requirements != nil {
		providerID := firstNonEmpty(strings.TrimSpace(params.ModelProvider), stringConfigValue(cfg, "model_provider"), model.OpenAIProviderID)
		if err := cfg.Requirements.CheckModelProvider(providerID); err != nil {
			return nil, err
		}
	}
	// Rust #46328: a directory where discovery found no project-root marker,
	// Git checkout or project-local config directory is projectless, so
	// thread/start must not persist implicit trust there.
	if threadStartEffectivePermissionsTrustProject(cfg, cwd, params) && !cfg.IsProjectless() {
		// Rust #69726: a client preparing a thread can refuse the implicit
		// trust decision so it happens only when the user submits a prompt.
		if params != nil && params.DisableImplicitProjectTrust &&
			!threadStartRequestsIsolation(params) &&
			threadStartActiveProjectHasNoTrustLevel(cfg, cwd) {
			return nil, jsonRPCInvalidRequest("thread start would implicitly trust the project")
		}
		r.trustThreadStartProject(cwd)
	}
	return cfg, nil
}

// threadStartActiveProjectHasNoTrustLevel mirrors Rust #69726's
// `config.active_project.trust_level.is_none()`: the rejection only fires when
// the effective configuration records no trust level for the active project of
// cwd, so an already-trusted project can still start with the flag set.
func threadStartActiveProjectHasNoTrustLevel(cfg *config.Config, cwd string) bool {
	if cfg == nil {
		return true
	}
	repoRoot, _ := config.GitRootForTrust(cwd)
	_, ok := cfg.ProjectTrustLevelForLookup(config.ProjectTrustLookupForTarget(cwd, repoRoot))
	return !ok
}

// threadStartUsesExplicitProviderCatalog reports whether the effective
// thread-start provider has model_catalog_url configured. An empty resolved
// model is then a startup error instead of falling back to bundled metadata
// (Rust #49135).
func (r *RuntimeRouter) threadStartUsesExplicitProviderCatalog(request *Request) bool {
	if r == nil || request == nil {
		return false
	}
	var params ThreadStartParams
	if err := request.DecodeParams(&params); err != nil {
		return false
	}
	cfg, err := r.effectiveConfigForThreadStart(&params)
	if err != nil || cfg == nil {
		return false
	}
	providerID := firstNonEmpty(
		strings.TrimSpace(params.ModelProvider),
		stringConfigValue(cfg, "model_provider"),
		stringConfigValue(cfg, "modelProvider"),
		model.OpenAIProviderID,
	)
	return threadStartProviderHasExplicitCatalog(cfg, providerID)
}

func threadStartProviderHasExplicitCatalog(cfg *config.Config, providerID string) bool {
	if cfg == nil {
		return false
	}
	provider, err := model.ProviderForConfigID(configValues(cfg), providerID, stringConfigValue(cfg, "openai_base_url"))
	return err == nil && provider != nil && strings.TrimSpace(provider.ModelCatalogURL) != ""
}

func (r *RuntimeRouter) effectiveMCPConfigForThreadStartRequest(request *Request) (*config.Config, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: request is nil", ErrInvalidRequest)
	}
	var params ThreadStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	// The request CWD owns project discovery and trust. Host MCP fallbacks only
	// fill a missing working directory; using the process CWD here would mark an
	// unrelated checkout as trusted (Rust #46328).
	if host := r.hostMCPPathContextForTurn("", &turn.TurnStartParams{CWD: params.CWD, Environments: params.Environments}); host.CWD != "" && strings.TrimSpace(params.CWD) == "" {
		params.CWD = host.CWD
	}
	cfg, err := r.effectiveConfigForThreadStart(&params)
	if err != nil {
		return nil, err
	}
	applyThreadLifecycleMCPConfig(cfg, params.Model, params.ModelProvider, params.ApprovalPolicy, params.ApprovalsReviewer, params.Sandbox, params.Permissions, params.ServiceTierSet, params.ServiceTier, params.Personality)
	return cfg, nil
}

func (r *RuntimeRouter) effectiveMCPConfigForThreadResume(response *ThreadResumeResponse, request *Request) (*config.Config, error) {
	if r == nil || response == nil || response.Thread == nil || request == nil {
		return nil, fmt.Errorf("%w: thread resume response is incomplete", ErrInvalidRequest)
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	record, err := r.threadRecord(session.ThreadID(response.Thread.ID), true, false)
	if err != nil {
		return nil, err
	}
	resumeApprovalPolicy := params.ApprovalPolicy
	if resumeApprovalPolicy == nil {
		resumeApprovalPolicy = response.ApprovalPolicy
	}
	turnParams := &turn.TurnStartParams{
		ThreadID:              response.Thread.ID,
		CWD:                   firstNonEmpty(stringPtrValue(params.CWD), response.CWD, record.Metadata.CWD),
		Model:                 firstNonEmpty(stringPtrValue(params.Model), response.Model, record.Metadata.Model),
		ApprovalPolicy:        resumeApprovalPolicy,
		ApprovalsReviewer:     cloneString(params.ApprovalsReviewer),
		SandboxPolicy:         params.Sandbox,
		Permissions:           cloneString(params.Permissions),
		RuntimeWorkspaceRoots: append([]string(nil), response.RuntimeWorkspaceRoots...),
		ServiceTier:           cloneString(params.ServiceTier),
		ServiceTierSet:        params.ServiceTierSet,
		Personality:           cloneString(params.Personality),
		PersonalitySet:        params.Personality != nil,
		Config:                threadConfigOverridesWithUseSearchMcp(mergeTurnConfigOverrides(threadRecordConfigOverrides(record), params.Config), params.UseSearchMcp),
	}
	applyPersistedPermissionProfileToTurnParams(record, turnParams)
	providerID := firstNonEmpty(stringPtrValue(params.ModelProvider), response.ModelProvider, record.Metadata.ModelProvider)
	if providerID != "" {
		turnParams.Config["model_provider"] = providerID
	}
	if host := r.hostMCPPathContextForTurn(response.Thread.ID, turnParams); host.CWD != "" {
		turnParams.CWD = host.CWD
	}
	cfg, err := r.effectiveConfigForTurn(turnParams)
	if err != nil {
		return nil, err
	}
	applyThreadLifecycleMCPConfig(cfg, turnParams.Model, providerID, resumeApprovalPolicy, params.ApprovalsReviewer, params.Sandbox, params.Permissions, params.ServiceTierSet, params.ServiceTier, params.Personality)
	return cfg, nil
}

func applyThreadLifecycleMCPConfig(
	cfg *config.Config,
	modelID string,
	providerID string,
	approvalPolicy any,
	approvalsReviewer *string,
	sandboxPolicy any,
	permissions *string,
	serviceTierSet bool,
	serviceTier *string,
	personality *string,
) {
	if cfg == nil {
		return
	}
	overrides := map[string]any{}
	if modelID = strings.TrimSpace(modelID); modelID != "" {
		overrides["model"] = modelID
	}
	if providerID = strings.TrimSpace(providerID); providerID != "" {
		overrides["model_provider"] = providerID
	}
	if approvalPolicy != nil {
		overrides["approval_policy"] = approvalPolicy
	}
	if approvalsReviewer != nil {
		overrides["approvals_reviewer"] = *approvalsReviewer
	}
	if sandboxPolicy != nil {
		overrides["sandbox_policy"] = sandboxPolicy
	}
	if permissions != nil {
		// Rust's `ConfigOverrides::default_permissions`, not the `[permissions]`
		// profile table (#45981).
		overrides["default_permissions"] = *permissions
	}
	if serviceTierSet || serviceTier != nil {
		overrides["service_tier"] = stringPtrValue(serviceTier)
	}
	if personality != nil {
		overrides["personality"] = *personality
	}
	applyRuntimeConfigOverrides(cfg, overrides)
}

func (r *RuntimeRouter) validateRequiredMCPServers(threadID string, cfg *config.Config) error {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return fmt.Errorf("%w: thread id is required", ErrInvalidRequest)
	}
	service := r.mcpServiceForThread(threadID, cfg)
	if service == nil {
		return fmt.Errorf("%w: MCP runtime is not available", ErrInvalidRequest)
	}
	return service.ValidateRequiredServers(threadID)
}

func (r *RuntimeRouter) persistThreadResumeConfigSnapshot(threadID string, request *Request) error {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || request == nil {
		return nil
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return err
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		return err
	}
	overrides := mergeTurnConfigOverrides(threadRecordConfigOverrides(record), params.Config)
	overrides = threadConfigOverridesWithUseSearchMcp(overrides, params.UseSearchMcp)
	if modelID := stringPtrValue(params.Model); modelID != "" {
		overrides["model"] = modelID
	}
	if providerID := stringPtrValue(params.ModelProvider); providerID != "" {
		overrides["model_provider"] = providerID
	}
	if params.ApprovalPolicy != nil {
		overrides["approval_policy"] = params.ApprovalPolicy
	}
	if params.ApprovalsReviewer != nil {
		overrides["approvals_reviewer"] = *params.ApprovalsReviewer
	}
	if params.Sandbox != nil {
		overrides["sandbox_policy"] = params.Sandbox
	}
	if params.Permissions != nil {
		// Rust's `ConfigOverrides::default_permissions`, not the `[permissions]`
		// profile table (#45981).
		overrides["default_permissions"] = *params.Permissions
	}
	if params.ServiceTierSet || params.ServiceTier != nil {
		overrides["service_tier"] = stringPtrValue(params.ServiceTier)
	}
	if params.Personality != nil {
		overrides["personality"] = *params.Personality
	}
	if len(overrides) == 0 {
		return nil
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra["config"] = overrides
	return r.runtimeSaveThreadRecord(record)
}

func threadStartConfigOverrides(params *ThreadStartParams) map[string]any {
	if params == nil {
		return nil
	}
	return threadConfigOverridesWithUseSearchMcp(params.Config, params.UseSearchMcp)
}

func (r *RuntimeRouter) trustThreadStartProject(cwd string) {
	if r == nil || r.services.Config == nil {
		return
	}
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		return
	}
	trustTarget := threadStartTrustTarget(cwd)
	if trustTarget == "" || projectTrustLevel(codexHome, trustTarget) != "" {
		return
	}
	_ = appendProjectTrustLevel(codexHome, trustTarget)
}

// threadStartEffectivePermissionsTrustProject mirrors Rust #38390: project
// trust is derived from the effective permission profile after managed
// constraints, not from the requested sandbox mode.
func threadStartEffectivePermissionsTrustProject(cfg *config.Config, cwd string, params *ThreadStartParams) bool {
	if cfg == nil || params == nil || strings.TrimSpace(params.CWD) == "" || strings.TrimSpace(cwd) == "" {
		return false
	}
	var profile *sandbox.PermissionProfile
	if turnStartSandboxPolicyPresent(params.Sandbox) {
		_, resolved, err := turnSandboxPolicyPermissionProfile(params.Sandbox)
		if err != nil || resolved == nil {
			return false
		}
		profile = resolved
	} else {
		profileID := ""
		if params.Permissions != nil {
			profileID = strings.TrimSpace(*params.Permissions)
		}
		resolution, err := cfg.ResolveSandboxPermissionProfile(profileID, cwd)
		if err != nil || resolution == nil {
			return false
		}
		profile = resolution.Profile
	}
	if profile == nil || profile.Disabled {
		return true
	}
	if profile.SandboxPolicy == nil || profile.SandboxPolicy.HasFullDiskWriteAccess() {
		return true
	}
	return len(profile.SandboxPolicy.GetWritableRootsWithCWD(cwd)) > 0
}

// rejectDisallowedPermissionProfileOverride mirrors the Rust app-server checks
// (turn_processor build_thread_settings_overrides and
// command_exec_processor): an explicit permission-profile override that managed
// requirements disallow is rejected with the requirement warning, while the
// startup config path is allowed to fall back to the required default.
func rejectDisallowedPermissionProfileOverride(cfg *config.Config, prefix string, explicit *string) error {
	if cfg == nil || explicit == nil {
		return nil
	}
	selected := strings.TrimSpace(*explicit)
	if selected == "" {
		return nil
	}
	if warning := cfg.PermissionProfileRequirementWarningFor(selected); warning != "" {
		return jsonRPCInvalidRequest(prefix + ": " + warning)
	}
	return nil
}

func threadStartTrustTarget(cwd string) string {
	cwd = cleanRuntimeWorkspaceRoot(cwd)
	if cwd == "" {
		return ""
	}
	for dir := cwd; dir != ""; dir = parentAppPath(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
	}
	return cwd
}

func parentAppPath(path string) string {
	parent := filepath.Dir(path)
	if parent == path || parent == "." {
		return ""
	}
	return parent
}

func projectTrustLevel(codexHome string, trustTarget string) string {
	cfg, err := config.Load(codexHome)
	if err != nil || cfg == nil {
		return ""
	}
	projects, _ := cfg.Values["projects"].(map[string]any)
	for key, value := range projects {
		if !sameAppPath(key, trustTarget) {
			continue
		}
		if project, ok := value.(map[string]any); ok {
			return strings.TrimSpace(stringFromMap(project, "trust_level"))
		}
	}
	return ""
}

func appendProjectTrustLevel(codexHome string, trustTarget string) error {
	path := config.ConfigPath(codexHome)
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	body := strings.TrimRight(string(data), "\r\n")
	if body != "" {
		body += "\n\n"
	}
	body += fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", filepath.Clean(trustTarget))
	return os.WriteFile(path, []byte(body), 0o600)
}

// resolveThreadStartModel mirrors Rust #59987's resolve_startup_model: the
// thread start model and its catalog entry come from the same catalog,
// configuration overrides and provider fallback the started thread will use,
// so the start response, the persisted record and thread/read agree.
func (r *RuntimeRouter) resolveThreadStartModel(cfg *config.Config, params *ThreadStartParams, originator string, modelID string, providerID string) (string, *model.CatalogModel) {
	allowFallback := params != nil && params.AllowProviderModelFallback
	if model.IsBedrockProviderID(strings.TrimSpace(providerID)) {
		// Rust #38470/#59987: the Bedrock provider resolves both the slug and
		// its entry from the provider's own static catalog.
		manager := model.NewStaticModelsManager(model.AmazonBedrockCatalogForProviderID(providerID))
		modelID = manager.GetDefaultModel(modelID, allowFallback, model.RefreshOffline)
		if strings.TrimSpace(modelID) == "" {
			return modelID, nil
		}
		info := manager.GetCatalogModel(modelID, modelConfigForAppTurn(cfg))
		return modelID, &info
	}
	// Only a catalog the host can trust decides the slug: the configured model
	// catalog or a provider that advertises its own catalog. Providers without
	// one keep the requested slug and defer the default to the turn layer, as
	// Go did before Rust #59987.
	configuredCatalog := model.ModelsCatalogFromConfigValues(configValues(cfg))
	explicitProviderCatalog := threadStartProviderHasExplicitCatalog(cfg, providerID)
	if configuredCatalog != nil || explicitProviderCatalog {
		if manager := r.threadStartModelsManager(cfg, originator); manager != nil {
			if resolved := strings.TrimSpace(manager.GetDefaultModel(modelID, allowFallback, model.RefreshOnlineIfUncached)); resolved != "" {
				modelID = resolved
			}
			if strings.TrimSpace(modelID) == "" {
				return modelID, nil
			}
			info := manager.GetCatalogModel(modelID, modelConfigForAppTurn(cfg))
			return modelID, &info
		}
		if strings.TrimSpace(modelID) == "" {
			presets := r.requireModels().PresetsForOriginator(model.RefreshOnline, originator)
			for _, preset := range presets {
				if preset.IsDefault {
					modelID = preset.Model
					break
				}
			}
			if strings.TrimSpace(modelID) == "" && len(presets) > 0 {
				modelID = presets[0].Model
			}
		}
	}
	// The static provider catalog (Bedrock) resolved its own fallback above; a
	// provider without a trusted catalog keeps the requested slug here.
	modelID = threadStartProviderFallbackModel(modelID, providerID, allowFallback)
	return modelID, nil
}

// threadStartModelsManager resolves the catalog a thread uses on start or cold
// resume: a configured model catalog, the provider-scoped manager, or the
// process-wide startup manager (Rust #59987 models_manager_for_startup).
func (r *RuntimeRouter) threadStartModelsManager(cfg *config.Config, originator string) model.ModelsManager {
	if catalog := model.ModelsCatalogFromConfigValues(configValues(cfg)); catalog != nil {
		return model.NewStaticModelsManager(*catalog)
	}
	if manager := r.modelsManagerForConfig(cfg); manager != nil {
		return model.ModelsManagerForOriginator(manager, originator)
	}
	if r == nil {
		return nil
	}
	return model.ModelsManagerForOriginator(r.requireModels().Manager(), originator)
}

func threadStartProviderFallbackModel(modelID string, providerID string, allowFallback bool) string {
	modelID = strings.TrimSpace(modelID)
	if !allowFallback || !model.IsBedrockProviderID(strings.TrimSpace(providerID)) {
		return modelID
	}
	// Rust #38470 (d5e256ceb2): the fallback resolves against the provider's own
	// static catalog, so `amazon-bedrock-runtime` falls back to its global
	// cross-region variants instead of the Mantle slugs.
	manager := model.NewStaticModelsManager(model.AmazonBedrockCatalogForProviderID(providerID))
	return manager.GetDefaultModel(modelID, true, model.RefreshOffline)
}

// threadStartSelectedServiceTier keeps the requested tier rather than the
// model-filtered one (Rust #55923). Turn requests filter this value against the
// model, while the thread settings snapshot persists it untouched.
func (r *RuntimeRouter) threadStartSelectedServiceTier(cfg *config.Config, params *ThreadStartParams) string {
	if params != nil && (params.ServiceTierSet || params.ServiceTier != nil) {
		return threadLifecycleServiceTier(params.ServiceTierSet, params.ServiceTier)
	}
	return model.NormalizeServiceTierRequestValue(firstNonEmpty(
		stringConfigValue(cfg, "service_tier"),
		stringConfigValue(cfg, "serviceTier"),
	))
}

func (r *RuntimeRouter) threadStartServiceTier(cfg *config.Config, params *ThreadStartParams, modelID string) string {
	settings := map[string]bool{}
	if cfg != nil {
		settings = cfg.FeatureSettings()
	}
	if params != nil && (params.ServiceTierSet || params.ServiceTier != nil) {
		return threadLifecycleServiceTierForModel(r.requireModels(), params.ServiceTierSet, params.ServiceTier, modelID)
	}
	requested := firstNonEmpty(
		stringConfigValue(cfg, "service_tier"),
		stringConfigValue(cfg, "serviceTier"),
	)
	// Rust #46230: a configured flex tier survives a disabled fast mode.
	if model.IsFlexServiceTier(requested) {
		return model.ServiceTierFlexRequestValue
	}
	if !features.Enabled(settings, "fast_mode") {
		return ""
	}
	return threadLifecycleServiceTierForRequest(r.requireModels(), requested, modelID)
}

func (r *RuntimeRouter) threadStartInstructions(params *ThreadStartParams) (string, []string, error) {
	parts, err := r.threadStartInstructionParts(params)
	if err != nil {
		return "", nil, err
	}
	return joinInstructionsParts(parts.global, parts.project), parts.sources, nil
}

// threadStartInstructions holds the separately resolved global and repository
// instruction sources so a turn can refresh the global part without re-reading
// the repository snapshot (Rust #44675).
type threadStartInstructions struct {
	global   string
	project  string
	sources  []string
	warnings []string
	// projectCWD and projectTrust record the environment facts the repository
	// snapshot was resolved with, so a turn can re-discover it when either
	// changes (Rust #44675).
	projectCWD    string
	projectTrust  string
	projectBudget int
}

func (r *RuntimeRouter) threadStartInstructionParts(params *ThreadStartParams) (*threadStartInstructions, error) {
	if r == nil || params == nil {
		return &threadStartInstructions{}, nil
	}
	parts := &threadStartInstructions{}
	if codexHome := r.codexHomeForInstructions(); codexHome != "" {
		loaded := r.refreshGlobalInstructions(codexHome)
		if text := instructionsText(loaded); text != "" {
			parts.global = text
			if loaded != nil && loaded.Instructions != nil {
				parts.sources = appendInstructionSource(parts.sources, loaded.Instructions.Source)
			}
		}
		if loaded != nil {
			parts.warnings = append(parts.warnings, loaded.Warnings...)
		}
	}
	if params.Environments == nil {
		cwd := r.effectiveThreadStartCWD(params)
		cfg, _ := r.effectiveConfigForThreadStart(params)
		projectText, projectSources, projectWarnings, err := r.loadProjectInstructionsFor(cwd, cfg)
		if err != nil {
			return nil, err
		}
		parts.project = projectText
		parts.sources = append(parts.sources, projectSources...)
		parts.warnings = append(parts.warnings, projectWarnings...)
		parts.projectCWD = cwd
		parts.projectTrust = projectTrustLabel(cfg, cwd)
		parts.projectBudget = config.DefaultProjectDocMaxBytes
		if cfg != nil {
			parts.projectBudget = cfg.ProjectDocMaxBytes()
		}
		if parts.projectBudget > 0 {
			if combined := joinInstructionsParts(parts.global, parts.project); len(combined) > parts.projectBudget {
				parts.warnings = append(parts.warnings, fmt.Sprintf(
					"Combined user instructions use %d bytes, above the %d-byte `project_doc_max_bytes` setting. The total includes global and thread instructions. The limit applies only to project files.",
					len(combined), parts.projectBudget))
			}
		}
	}
	return parts, nil
}

// loadProjectInstructionsFor resolves repository-scoped instructions for a cwd
// using the supplied configuration. Rust #39837: project discovery is skipped
// for untrusted projects while user-level instructions are preserved.
func (r *RuntimeRouter) loadProjectInstructionsFor(cwd string, cfg *config.Config) (string, []string, []string, error) {
	maxBytes := config.DefaultProjectDocMaxBytes
	var rootMarkers, fallbackNames []string
	if cfg != nil {
		maxBytes = cfg.ProjectDocMaxBytes()
		// Rust core/src/agents_md.rs: project-root markers and the configured
		// fallback filenames participate in project-doc discovery.
		rootMarkers = cfg.ProjectRootMarkers()
		fallbackNames = cfg.ProjectDocFallbackFilenames()
	}
	var denyRead func(string) bool
	if cfg != nil {
		if resolution, resolveErr := turnSandboxPermissionProfile(cfg, cwd, nil); resolveErr == nil && resolution != nil && resolution.Profile != nil {
			profile := resolution.Profile
			denyRead = func(path string) bool { return profile.DeniesReadPath(path) }
		}
	}
	loaded, err := promptctx.LoadProjectInstructions(promptctx.InstructionsLoadConfig{
		CWD:              cwd,
		RootMarkers:      rootMarkers,
		FallbackNames:    fallbackNames,
		MaxBytes:         maxBytes,
		DenyRead:         denyRead,
		UntrustedProject: strings.EqualFold(projectTrustLabel(cfg, cwd), "untrusted"),
	})
	if err != nil {
		return "", nil, nil, err
	}
	if loaded == nil {
		return "", nil, nil, nil
	}
	var sources []string
	for _, entry := range loaded.Entries {
		if entry.Provenance != promptctx.InstructionsProvenanceProject || strings.TrimSpace(entry.Contents) == "" {
			continue
		}
		sources = appendInstructionSource(sources, entry.SourcePath)
	}
	return strings.TrimSpace(loaded.Text()), sources, append([]string(nil), loaded.Warnings...), nil
}

// projectTrustLabel returns the active project's trust level for a cwd, or an
// empty label when no trust decision applies.
func projectTrustLabel(cfg *config.Config, cwd string) string {
	if cfg == nil {
		return ""
	}
	root := config.ActiveProjectRoot(cwd)
	if root == "" {
		return ""
	}
	if level, ok := config.ProjectTrustLevelForTarget(cfg.Values, root); ok {
		return strings.ToLower(strings.TrimSpace(level))
	}
	return ""
}

func (r *RuntimeRouter) codexHomeForInstructions() string {
	if r == nil {
		return ""
	}
	if r.services.Config != nil {
		if codexHome := strings.TrimSpace(r.services.Config.CodexHome()); codexHome != "" {
			return codexHome
		}
	}
	if r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		return codexHomeFromSessionStore(r.services.ThreadRouter.store)
	}
	return ""
}

func appendInstructionSource(sources []string, path string) []string {
	path = canonicalInstructionSource(path)
	if path == "" {
		return sources
	}
	for _, existing := range sources {
		if sameAppPath(existing, path) {
			return sources
		}
	}
	return append(sources, path)
}

func canonicalInstructionSource(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if canonical, err := filepath.EvalSymlinks(path); err == nil {
		path = canonical
	}
	return filepath.Clean(path)
}

func sameAppPath(a string, b string) bool {
	a = filepath.Clean(strings.TrimSpace(a))
	b = filepath.Clean(strings.TrimSpace(b))
	if a == "" || b == "" {
		return a == b
	}
	if strings.EqualFold(a, b) {
		return true
	}
	return a == b
}

func lifecycleIDsWithFallback(request *Request, ids []session.ThreadID) []session.ThreadID {
	if len(ids) > 0 {
		return ids
	}
	threadID := strings.TrimSpace(lifecycleThreadID(request))
	if threadID == "" {
		return nil
	}
	return []session.ThreadID{session.ThreadID(threadID)}
}

func responseThread(result any) *Thread {
	switch response := result.(type) {
	case *ThreadStartResponse:
		return response.Thread
	case *ThreadResumeResponse:
		return response.Thread
	case *ThreadForkResponse:
		return response.Thread
	default:
		return nil
	}
}

// installThreadSubscription attaches the requesting connection to the runtime a
// start/resume/fork just published. Rust #57787 re-checks that the runtime is
// still the registered one after listener startup awaits I/O and rejects with
// the thread-closing error otherwise, so a client never attaches to a runtime
// that was evicted underneath the request.
func (r *RuntimeRouter) installThreadSubscription(result any, connectionID string) error {
	if r == nil {
		return nil
	}
	thread := responseThread(result)
	if thread == nil || strings.TrimSpace(thread.ID) == "" {
		return nil
	}
	if !r.threadRuntimeRegistered(thread.ID) {
		return jsonRPCInvalidRequest(fmt.Sprintf("thread %s is closing; retry thread/resume after the thread is closed", thread.ID))
	}
	r.markResponseThreadLoaded(result, connectionID)
	return nil
}

// threadRuntimeRegistered reports whether an in-memory runtime still backs the
// thread, either as a retained live thread or an ephemeral client root.
func (r *RuntimeRouter) threadRuntimeRegistered(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	if r.threads != nil && r.threads.HasLiveThread(session.ThreadID(threadID)) {
		return true
	}
	_, ok := r.ephemeralThreadRecord(session.ThreadID(threadID), false)
	return ok
}

func (r *RuntimeRouter) markResponseThreadLoaded(result any, connectionID string) {
	if r == nil {
		return
	}
	thread := responseThread(result)
	if thread == nil || strings.TrimSpace(thread.ID) == "" {
		return
	}
	r.requireThreadStatus().UpsertThread(thread.ID, false)
	if r.connectionClosed(connectionID) {
		// Rust #50380: required MCP startup can outlast the requesting
		// connection. Do not re-subscribe the closed transport; the retained
		// thread keeps its idle-unload lifecycle so it is reclaimed instead of
		// staying loaded without a live subscriber.
		r.scheduleThreadIdleUnload(thread.ID)
	} else {
		r.subscribeThreadConnection(thread.ID, connectionID)
	}
	thread.Status = r.requireThreadStatus().LoadedStatusForThread(thread.ID)
	r.prewarmMCPThread(thread.ID)
}

func (r *RuntimeRouter) threadIsLoaded(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	return r != nil && threadID != "" && r.requireThreadStatus().LoadedStatusForThread(threadID).Type != NotLoadedStatus().Type
}

func (r *RuntimeRouter) rollbackThreadStartInitialization(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return
	}
	threadSessionID := session.ThreadID(threadID)
	if !r.threads.DeleteEphemeralRecord(threadSessionID) && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		r.services.ThreadRouter.releaseLiveThreads([]session.ThreadID{threadSessionID})
		if err := r.services.ThreadRouter.store.Delete(threadSessionID); err != nil && !errors.Is(err, session.ErrThreadNotFound) {
			slog.Warn("failed to roll back thread after MCP initialization failure", "thread_id", threadID, "error", err)
		}
	}
	r.clearPendingThreadProject(threadID)
	r.closeThreadMCPRuntime(threadID)
}

func (r *RuntimeRouter) rollbackThreadResumeInitialization(threadID string, request *Request) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return
	}
	threadSessionID := session.ThreadID(threadID)
	if r.services.ThreadRouter != nil {
		r.services.ThreadRouter.releaseLiveThreads([]session.ThreadID{threadSessionID})
		var params ThreadResumeParams
		if request != nil && request.DecodeParams(&params) == nil && params.HistorySet {
			if r.services.ThreadRouter.store != nil {
				if err := r.services.ThreadRouter.store.Delete(threadSessionID); err != nil && !errors.Is(err, session.ErrThreadNotFound) {
					slog.Warn("failed to roll back history-resume record after MCP initialization failure", "thread_id", threadID, "error", err)
				}
			}
			r.services.ThreadRouter.deleteThreadRollouts(threadSessionID)
		}
	}
	r.closeThreadMCPRuntime(threadID)
}

func (r *RuntimeRouter) closeThreadMCPRuntime(threadID string) {
	if r == nil || r.mcpRuntimes == nil {
		return
	}
	if err := r.mcpRuntimes.closeThread(threadID); err != nil {
		slog.Warn("failed to close thread MCP runtime after initialization failure", "thread_id", threadID, "error", err)
	}
}

func (r *RuntimeRouter) markThreadUnloaded(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	// Rust ends a session's `session_loop` span when the submission loop
	// terminates; Go's thread unload is the same lifecycle point.
	r.endThreadSessionSpan(threadID)
	if r.services.ThreadRouter != nil {
		r.services.ThreadRouter.forgetDaybreakProgramPropagationEnrollment(session.ThreadID(threadID))
	}
	r.setThreadUnloadDelayOverride(threadID, 0, false)
	r.requireThreadStatus().RemoveThread(threadID)
	r.clearThreadSubscriptions(threadID)
	r.skillWarningsMu.Lock()
	delete(r.skillWarnings, threadID)
	r.skillWarningsMu.Unlock()
	r.forgetMCPToolApprovals(threadID)
	// Rust drops the session's additional-context store with its runtime.
	r.forgetAdditionalContext(threadID)
	// Rust flushes a closing thread's correlated tool events and drops its
	// code-mode cell evidence (ThreadClosed).
	r.flushThreadPendingToolEvents(threadID)
	r.forgetThreadToolEvidence(threadID)
	r.forgetThreadMCPToolCallElicitations(threadID)
	// Rust's ThreadClosed handling also drops the thread's retained turn and
	// review state, including reviews whose turn never completed (#55847).
	r.discardThreadAnalyticsTurns(threadID)
	// Rust drops the thread's message-board handle with its runtime.
	r.closeMessageBoardHandle(threadID)
	// Rust drops the thread's retained context with its in-memory runtime; the
	// durable checkpoint keeps the evidence a resumed thread needs.
	r.forgetThreadRetainedContext(threadID)
	r.forgetGuardianReviewHistory(threadID)
	r.internalHost.forgetThread(threadID)
	// Rust #45672 ties the reusable reviewer to the thread lifecycle: the
	// thread-stop hook shuts the pool down, so a closed runtime never keeps a
	// response chain, prior-review cursor or completed-review count.
	r.forgetGuardianReviewerSession(threadID)
	r.forgetGuardianBlocking(threadID)
	r.forgetGuardianCatalogRefresh(threadID)
	r.forgetPermissionGrants(threadID)
	r.forgetThreadSessionState(threadID)
	// Cloud catalog cooldowns and per-turn discovery reuse live in thread
	// state (Rust #55957/#55968), so they go away with the runtime.
	r.cloudCatalogs.dropThread(threadID)
	r.forgetCatalogMetrics(threadID)
	r.closeThreadShellSnapshots(threadID)
	if err := r.deleteCodeModeRuntime(threadID); err != nil {
		slog.Warn("failed to close thread code-mode runtime", "thread_id", threadID, "error", err)
	}
	if r.mcpRuntimes != nil {
		if err := r.mcpRuntimes.closeThread(threadID); err != nil {
			slog.Warn("failed to close thread MCP runtime", "thread_id", threadID, "error", err)
		}
	}
	if err := r.closeThreadManagedNetwork(threadID); err != nil {
		slog.Warn("failed to close thread managed network", "thread_id", threadID, "error", err)
	}
	if r.networkApproval != nil {
		r.networkApproval.clearThread(threadID)
	}
	r.clearActiveDisabledPluginIDs(threadID)
}

func (r *RuntimeRouter) clearActiveDisabledPluginIDs(threadID string) {
	if r == nil || r.services.ThreadExtras == nil {
		return
	}
	r.services.ThreadExtras.ClearActiveDisabledPluginIDs(threadID)
}

func (r *RuntimeRouter) subscribeThreadConnection(threadID string, connectionID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.noteThreadActivity(threadID)
	r.threads.Subscribe(threadID, connectionID)
}

func (r *RuntimeRouter) firstAttestationCapableConnectionForThread(threadID string) (string, bool) {
	if r == nil {
		return "", false
	}
	connectionIDs := r.subscribedConnectionIDsForThread(threadID)
	if len(connectionIDs) == 0 {
		return "", false
	}
	r.clientInfoMu.RLock()
	defer r.clientInfoMu.RUnlock()
	for _, connectionID := range connectionIDs {
		if r.requestAttestation[connectionID] {
			return connectionID, true
		}
	}
	return "", false
}

func (r *RuntimeRouter) subscribedConnectionIDsForThread(threadID string) []string {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	return r.threads.Subscribers(threadID)
}

func (r *RuntimeRouter) unsubscribeThreadConnection(threadID string, connectionID string) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	removed := r.threads.Unsubscribe(threadID, connectionID)
	if removed {
		r.scheduleThreadIdleUnload(threadID)
	}
	return removed
}

func (r *RuntimeRouter) clearConnectionSubscriptions(connectionID string) {
	if r == nil {
		return
	}
	threadIDs := r.threads.ThreadsForConnection(connectionID)
	r.threads.ClearConnection(connectionID)
	for _, threadID := range threadIDs {
		r.scheduleThreadIdleUnload(threadID)
	}
}

func (r *RuntimeRouter) clearThreadSubscriptions(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.threads.ClearThread(threadID)
	r.scheduleThreadIdleUnload(threadID)
}

func (r *RuntimeRouter) notifyRestoredTokenUsage(result any) {
	if r == nil || result == nil {
		return
	}
	var thread *Thread
	switch typed := result.(type) {
	case *ThreadResumeResponse:
		thread = typed.Thread
	case *ThreadForkResponse:
		thread = typed.Thread
	default:
		return
	}
	if thread == nil {
		return
	}
	record, err := r.threadRecord(session.ThreadID(thread.ID), true, true)
	if err != nil || record == nil {
		return
	}
	// Rust #57256: a paginated fork resume carries the parent's token usage in
	// its inherited history, so replaying it would report parent activity as the
	// child's own.
	if _, resume := result.(*ThreadResumeResponse); resume && thread.ForkedFromID != nil && strings.TrimSpace(*thread.ForkedFromID) != "" && r.services.ThreadRouter != nil {
		if mode, found, modeErr := r.services.ThreadRouter.threadHistoryModeWithRepair(session.ThreadID(thread.ID)); modeErr == nil && found && strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated)) {
			return
		}
	}
	usage := restoredTokenUsageFromRecord(record)
	if usage == nil {
		return
	}
	turnID := restoredTokenUsageTurnID(record, thread)
	if turnID == "" {
		return
	}
	r.notify(NotificationThreadTokenUsageUpdated, &ThreadTokenUsageUpdatedNotification{
		ThreadID:   thread.ID,
		TurnID:     turnID,
		TokenUsage: *usage,
	})
}

// restoredTokenUsageTurnID names the turn that owns the replayed usage.
//
// Rust #65035: a resume that excludes turns still replays saved usage, so the
// persisted owner is trusted even when the rebuilt thread has no turns. When
// the owner no longer matches a rebuilt turn, the latest finished turn takes
// over, which keeps unusual histories on the previous behavior.
func restoredTokenUsageTurnID(record *session.Record, thread *Thread) string {
	turnID := ""
	if record != nil {
		turnID = strings.TrimSpace(stringFromMap(record.Metadata.Extra, "token_usage_turn_id"))
	}
	if len(thread.Turns) == 0 {
		return turnID
	}
	if turnID != "" && threadHasTurnID(thread, turnID) {
		return turnID
	}
	return latestRestoredTokenUsageTurnID(thread)
}

// serverRequestReplay is one background replay a thread resume started.
type serverRequestReplay struct {
	gen    uint64
	cancel context.CancelFunc
}

// replayPendingServerRequestsForThread starts the replay a thread resume
// performs. Rust #62609 runs it in a background task after the resume response,
// lets one replay be outstanding per connection, and replaces the previous
// replay when a newer resume arrives.
func (r *RuntimeRouter) replayPendingServerRequestsForThread(result any, connectionID string) {
	if r == nil {
		return
	}
	response, ok := result.(*ThreadResumeResponse)
	if !ok || response == nil || response.Thread == nil {
		return
	}
	threadID := strings.TrimSpace(response.Thread.ID)
	if threadID == "" {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	ctx, gen := r.beginServerRequestReplay(connectionID)
	go func() {
		defer r.finishServerRequestReplay(connectionID, gen)
		r.requireServerRequests().ReplayThreadToConnectionContext(ctx, threadID, connectionID)
	}()
}

// beginServerRequestReplay supersedes any replay still running for the
// connection and returns the context that stops the new one.
func (r *RuntimeRouter) beginServerRequestReplay(connectionID string) (context.Context, uint64) {
	r.serverReplayMu.Lock()
	defer r.serverReplayMu.Unlock()
	if r.serverReplays == nil {
		r.serverReplays = map[string]*serverRequestReplay{}
	}
	if previous := r.serverReplays[connectionID]; previous != nil {
		previous.cancel()
	}
	r.serverReplayGen++
	gen := r.serverReplayGen
	ctx, cancel := context.WithCancel(context.Background())
	r.serverReplays[connectionID] = &serverRequestReplay{gen: gen, cancel: cancel}
	return ctx, gen
}

// finishServerRequestReplay retires the entry only when it is still the one
// this goroutine started.
func (r *RuntimeRouter) finishServerRequestReplay(connectionID string, gen uint64) {
	r.serverReplayMu.Lock()
	defer r.serverReplayMu.Unlock()
	entry := r.serverReplays[connectionID]
	if entry == nil || entry.gen != gen {
		return
	}
	delete(r.serverReplays, connectionID)
	entry.cancel()
}

// cancelServerRequestReplays stops every background replay so a closing
// router leaves no goroutine writing to a retired transport.
func (r *RuntimeRouter) cancelServerRequestReplays() {
	r.serverReplayMu.Lock()
	defer r.serverReplayMu.Unlock()
	for connectionID, entry := range r.serverReplays {
		if entry != nil {
			entry.cancel()
		}
		delete(r.serverReplays, connectionID)
	}
}

func restoredTokenUsageFromRecord(record *session.Record) *TokenUsage {
	if record == nil {
		return nil
	}
	extra := record.Metadata.Extra
	var info map[string]any
	if rawInfo, ok := extra["token_usage_info"].(map[string]any); ok {
		info = rawInfo
	}
	var totalRaw any
	var lastRaw any
	var windowRaw any
	if info != nil {
		totalRaw = firstMapValue(info, "total_token_usage", "totalTokenUsage", "total")
		lastRaw = firstMapValue(info, "last_token_usage", "lastTokenUsage", "last")
		windowRaw = firstMapValue(info, "model_context_window", "modelContextWindow")
	}
	if totalRaw == nil {
		totalRaw = firstMapValue(extra, "total_token_usage", "totalTokenUsage", "total")
	}
	if lastRaw == nil {
		lastRaw = firstMapValue(extra, "last_token_usage", "lastTokenUsage", "last")
	}
	if windowRaw == nil {
		windowRaw = firstMapValue(extra, "model_context_window", "modelContextWindow")
	}
	total := tokenUsageBreakdownFromMetadata(totalRaw)
	last := tokenUsageBreakdownFromMetadata(lastRaw)
	if total == nil && last == nil && len(record.Items) > 0 {
		estimated := int64(compact.EstimateTokens(compactItemsFromSessionItems(record.Items)))
		if estimated > 0 {
			last = &TokenUsageBreakdown{TotalTokens: estimated}
			total = &TokenUsageBreakdown{TotalTokens: estimated}
		}
	}
	if total == nil && last == nil {
		return nil
	}
	if total == nil {
		total = cloneTokenUsageBreakdownPtr(last)
	}
	usage := &TokenUsage{Total: total}
	if last != nil {
		usage.Last = last
		usage.InputTokens = last.InputTokens
		usage.CachedInputTokens = last.CachedInputTokens
		usage.CacheWriteInputTokens = last.CacheWriteInputTokens
		usage.OutputTokens = last.OutputTokens
		usage.ReasoningOutputTokens = last.ReasoningOutputTokens
		usage.TotalTokens = last.TotalTokens
	}
	if window := int64FromAnyValue(windowRaw); window > 0 {
		usage.ModelContextWindow = &window
	} else if window := effectiveRestoredModelContextWindow(record.Metadata.Model); window > 0 {
		usage.ModelContextWindow = &window
	}
	return usage
}

func effectiveRestoredModelContextWindow(modelID string) int64 {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return 0
	}
	info := model.NewBundledModelsManager().GetModelInfo(modelID, nil)
	window := info.ContextWindow
	if window <= 0 {
		window = info.MaxContextWindow
	}
	if window <= 0 {
		return 0
	}
	percent := info.EffectiveContextWindowPercent
	if percent <= 0 {
		percent = 95
	}
	return window * int64(percent) / 100
}

// runtimeMultiAgentVersionForThread resolves the multi-agent version for a
// turn in the same precedence order as Rust's
// Config::multi_agent_version_for_model:
//  1. the MultiAgentV2 feature flag (override),
//  2. the thread model's declared multi-agent version,
//  3. the stable `multi_agent` (Collab) feature fallback (V1).
//
// `agents.enabled=false` disables the whole surface regardless of model or
// features, and an empty result means the collaboration tools are withheld.
func (r *RuntimeRouter) runtimeMultiAgentVersionForThread(threadID string, cfg *config.Config, agentsConfig *config.AgentsConfig) agent.MultiAgentVersion {
	if cfg == nil {
		return ""
	}
	settings := cfg.FeatureSettings()
	modelID := ""
	if r != nil {
		if record, recordErr := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, false); recordErr == nil && record != nil {
			modelID = strings.TrimSpace(record.Metadata.Model)
		}
	}
	modelVersion, modelDeclared := runtimeModelMultiAgentVersion(r, modelID)
	// The MultiAgentV2 feature is a hard override in Rust's
	// `multi_agent_version_override`: it wins even when agents.enabled=false, but
	// it keeps a more specific V2-runtime selection, because V3 (Rust #64735) runs
	// on that same runtime with a different tool set.
	if features.Enabled(settings, "multi_agent_v2") {
		if modelDeclared && modelVersion.UsesV2Runtime() {
			return modelVersion
		}
		return agent.VersionV2
	}
	if agentsConfig != nil && agentsConfig.Enabled != nil && !*agentsConfig.Enabled {
		return ""
	}
	if modelDeclared {
		return modelVersion
	}
	if features.Enabled(settings, "multi_agent") {
		return agent.VersionV1
	}
	return ""
}

// runtimeMultiAgentVersionForTurn resolves the multi-agent version for a turn
// like Rust's per-session resolved version: a version persisted on the thread
// record (set when the thread was spawned/resumed) wins over re-resolving from
// features/model each turn. This keeps V2 sub-agent threads on V2 even when the
// model catalog lookup is unavailable, and matches Rust's
// `resolve_multi_agent_version` (history/inherited version takes precedence).
func (r *RuntimeRouter) runtimeMultiAgentVersionForTurn(threadID string, cfg *config.Config, agentsConfig *config.AgentsConfig) agent.MultiAgentVersion {
	if r != nil {
		if record, recordErr := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, false); recordErr == nil && record != nil {
			if strings.EqualFold(strings.TrimSpace(record.Metadata.MultiAgentVersion), internalSessionMultiAgentVersionDisabled) {
				return ""
			}
			if version := knownRuntimeMultiAgentVersion(strings.TrimSpace(record.Metadata.MultiAgentVersion)); version != "" {
				return version
			}
		}
	}
	return r.runtimeMultiAgentVersionForThread(threadID, cfg, agentsConfig)
}

func knownRuntimeMultiAgentVersion(version string) agent.MultiAgentVersion {
	switch strings.ToLower(strings.TrimSpace(version)) {
	case string(agent.VersionV1):
		return agent.VersionV1
	case string(agent.VersionV2):
		return agent.VersionV2
	case string(agent.VersionV3):
		return agent.VersionV3
	default:
		return ""
	}
}

// runtimeSubagentModelVersion reports the sub-agent turn's model-declared
// multi-agent version. The bool is false when the model declares nothing.
func runtimeSubagentModelVersion(r *RuntimeRouter, record *session.Record, cfg *config.Config) (agent.MultiAgentVersion, bool) {
	if record == nil {
		return "", false
	}
	modelID := strings.TrimSpace(record.Metadata.Model)
	if modelID == "" && cfg != nil {
		modelID = stringConfigValue(cfg, "model")
	}
	return runtimeModelMultiAgentVersion(r, modelID)
}

// runtimeV2SubagentToolsEnabled mirrors Rust's collab_tools_enabled V2 branch
// for sub-agent threads: the spawn surface stays visible only when the
// sub-agent's current model declares multi_agent_version v2.
func runtimeV2SubagentToolsEnabled(r *RuntimeRouter, record *session.Record, cfg *config.Config) bool {
	if record == nil {
		return true
	}
	modelVersion, declared := runtimeSubagentModelVersion(r, record, cfg)
	return declared && modelVersion.UsesV2Runtime()
}

// runtimeV3SubagentToolsEnabled mirrors Rust #65076: a V3 worker keeps
// send_message and stop_agent even when its model does not allow delegation,
// because sending is the only way it reports a result. Only a model that
// explicitly disables multi-agent support loses the V3 surface.
func runtimeV3SubagentToolsEnabled(r *RuntimeRouter, record *session.Record, cfg *config.Config) bool {
	if record == nil {
		return true
	}
	modelVersion, declared := runtimeSubagentModelVersion(r, record, cfg)
	return !declared || modelVersion != ""
}

// runtimeCollabToolsEnabled mirrors Rust's `collab_tools_enabled`
// (core/src/tools/spec_plan.rs): the V1 surface disappears past the depth
// limit, V2 ignores max_depth but hides its native tools when
// `features.multi_agent_v2.disable_native_tools` is set (#53617). A V2
// sub-agent additionally needs a model that declares multi_agent_version v2,
// while a V3 sub-agent only needs a model that does not disable it (#65076).
func runtimeCollabToolsEnabled(version agent.MultiAgentVersion, depthLimited, disableNativeTools, v2SubagentToolsEnabled, v3SubagentToolsEnabled bool) bool {
	switch version {
	case agent.VersionV1:
		return !depthLimited
	case agent.VersionV2:
		return !disableNativeTools && v2SubagentToolsEnabled
	case agent.VersionV3:
		return !disableNativeTools && v3SubagentToolsEnabled
	default:
		return false
	}
}

// runtimeModelMultiAgentVersion maps a model's declared multi-agent version to
// the version used for tool exposure, mirroring Rust's model catalog handling:
// unknown values fall back to the feature-derived version. The bool reports
// whether the model declared a version at all; a declared "disabled" stops the
// resolution instead of falling back to V1.
func runtimeModelMultiAgentVersion(r *RuntimeRouter, modelID string) (agent.MultiAgentVersion, bool) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return "", false
	}
	version := ""
	if r != nil && r.services.Models != nil {
		info := r.services.Models.Info(&model.ModelInfoReadParams{Model: modelID})
		if info != nil {
			version = strings.TrimSpace(info.MultiAgentVersion)
		}
	} else {
		info := model.NewBundledModelsManager().GetModelInfo(modelID, nil)
		version = strings.TrimSpace(info.MultiAgentVersion)
	}
	return parseMultiAgentVersion(version)
}

// parseMultiAgentVersion maps a model catalog's multi_agent_version value.
func parseMultiAgentVersion(version string) (agent.MultiAgentVersion, bool) {
	switch strings.ToLower(strings.TrimSpace(version)) {
	case string(agent.VersionV3):
		return agent.VersionV3, true
	case string(agent.VersionV2):
		return agent.VersionV2, true
	case string(agent.VersionV1):
		return agent.VersionV1, true
	case "disabled":
		return "", true
	default:
		return "", false
	}
}

// configureMultiAgentToolOptions installs the multi-agent tool-plan inputs.
// Rust #65076: a V3 worker needs its reporting tools checked after policy
// filtering, omits spawn_agent when the model does not allow delegation, and
// selects V3 descriptions unless the catalog declares V3.
func configureMultiAgentToolOptions(options *turn.ToolRegistryOptions, version agent.MultiAgentVersion, nativeToolsDisabled, nonRootAgent bool, catalogVersion agent.MultiAgentVersion, delegationAllowed bool) {
	if options == nil {
		return
	}
	options.AgentVersion = version
	options.NonRootAgent = nonRootAgent
	options.AgentNativeToolsDisabled = nativeToolsDisabled
	options.AgentCatalogVersion = catalogVersion
	options.AgentDisableDelegation = version == agent.VersionV3 && !delegationAllowed
}

// modelDeclaredMultiAgentVersion reports one resolved model's catalog
// declaration. V3 tool descriptions use it to decide whether the catalog's
// own overrides apply (Rust #65076).
func modelDeclaredMultiAgentVersion(info *model.ModelInfo) (agent.MultiAgentVersion, bool) {
	if info == nil {
		return "", false
	}
	return parseMultiAgentVersion(info.MultiAgentVersion)
}

// RestoredTokenUsageForRecord exposes the Rust-compatible restored token
// snapshot to front-ends that resume through thread/read rather than
// thread/resume.
func RestoredTokenUsageForRecord(record *session.Record) *TokenUsage {
	return restoredTokenUsageFromRecord(record)
}

func tokenUsageBreakdownFromMetadata(value any) *TokenUsageBreakdown {
	values, ok := value.(map[string]any)
	if !ok || len(values) == 0 {
		return nil
	}
	breakdown := &TokenUsageBreakdown{
		InputTokens:           int64FromAnyValue(firstMapValue(values, "input_tokens", "inputTokens")),
		CachedInputTokens:     int64FromAnyValue(firstMapValue(values, "cached_input_tokens", "cachedInputTokens")),
		CacheWriteInputTokens: int64FromAnyValue(firstMapValue(values, "cache_write_input_tokens", "cacheWriteInputTokens")),
		OutputTokens:          int64FromAnyValue(firstMapValue(values, "output_tokens", "outputTokens")),
		ReasoningOutputTokens: int64FromAnyValue(firstMapValue(values, "reasoning_output_tokens", "reasoningOutputTokens")),
		TotalTokens:           int64FromAnyValue(firstMapValue(values, "total_tokens", "totalTokens")),
	}
	if breakdown.TotalTokens == 0 {
		breakdown.TotalTokens = breakdown.InputTokens + breakdown.OutputTokens
	}
	if breakdown.InputTokens == 0 && breakdown.CachedInputTokens == 0 && breakdown.CacheWriteInputTokens == 0 && breakdown.OutputTokens == 0 && breakdown.ReasoningOutputTokens == 0 && breakdown.TotalTokens == 0 {
		return nil
	}
	return breakdown
}

func firstMapValue(values map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, ok := values[key]; ok {
			return value
		}
	}
	return nil
}

func int64FromAnyValue(value any) int64 {
	switch typed := value.(type) {
	case int:
		return int64(typed)
	case int64:
		return typed
	case int32:
		return int64(typed)
	case float64:
		return int64(typed)
	case float32:
		return int64(typed)
	case json.Number:
		parsed, _ := typed.Int64()
		return parsed
	default:
		return 0
	}
}

func threadHasTurnID(thread *Thread, turnID string) bool {
	if thread == nil || strings.TrimSpace(turnID) == "" {
		return false
	}
	for i := range thread.Turns {
		if thread.Turns[i].ID == turnID {
			return true
		}
	}
	return false
}

func latestRestoredTokenUsageTurnID(thread *Thread) string {
	if thread == nil {
		return ""
	}
	for i := len(thread.Turns) - 1; i >= 0; i-- {
		if thread.Turns[i].Status == TurnStatusCompleted || thread.Turns[i].Status == TurnStatusFailed {
			return thread.Turns[i].ID
		}
	}
	if len(thread.Turns) == 0 {
		return ""
	}
	return thread.Turns[len(thread.Turns)-1].ID
}

type activeRuntimeTurnForkSnapshot struct {
	ThreadID    string
	TurnID      string
	StartedAtMS int64
	Params      *turn.TurnStartParams
}

func (r *RuntimeRouter) handleActiveThreadForkRuntime(request *Request) (any, bool, error) {
	if r == nil || request == nil || request.Method != MethodThreadFork || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, false, nil
	}
	var params ThreadForkParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, true, err
	}
	if err := params.Validate(); err != nil {
		return nil, true, err
	}
	if err := threadLifecycleSandboxPermissionsError(params.Permissions, params.Sandbox); err != nil {
		return nil, true, err
	}
	if strings.TrimSpace(params.LastTurnID) != "" || strings.TrimSpace(params.BeforeTurnID) != "" {
		return nil, false, nil
	}
	sourceID, err := threadForkSourceID(&params)
	if err != nil {
		return nil, true, err
	}
	active, ok := r.activeRuntimeTurnForkSnapshot(string(sourceID))
	if !ok {
		return nil, false, nil
	}
	sourceLocks, err := r.services.ThreadRouter.acquireForkSourceWriter(sourceID)
	if err != nil {
		return nil, true, err
	}
	defer closeTemporaryWriters(sourceLocks)
	mode := params.HistoryMode
	if mode == "" {
		mode = session.ForkAll
	}
	now := r.services.ThreadRouter.now().UTC()
	sourceRecord, err := r.threadRecordForFork(sourceID, true, true)
	if err != nil {
		return nil, true, err
	}
	if sourceRecord != nil && sourceRecord.Archived {
		return nil, true, threadResumeArchivedError(sourceRecord.ID)
	}
	if params.AttachToSource {
		if r.services.StateRuntime == nil {
			return nil, true, methodNotFound("attached threads is not supported yet")
		}
		if !threadUsesPaginatedHistory(sourceRecord) {
			return nil, true, jsonRPCInvalidRequest("attachToSource requires a paginated parent")
		}
	}
	if err := validatePaginatedForkParams(sourceRecord, &params); err != nil {
		return nil, true, err
	}
	forkOptions := session.ForkOptions{
		Mode:         mode,
		LastN:        params.LastN,
		LastTurnID:   params.LastTurnID,
		BeforeTurnID: params.BeforeTurnID,
		Ephemeral:    params.Ephemeral,
		Now:          now,
	}
	if params.InheritedSessionID != nil {
		// Rust #61945: only a host-started fork may name the root session.
		forkOptions.SessionID = strings.TrimSpace(*params.InheritedSessionID)
	}
	if historyBase, prepared, prepareErr := r.services.ThreadRouter.preparePaginatedForkHistoryBase(sourceRecord, &params); prepareErr != nil {
		return nil, true, prepareErr
	} else if prepared {
		forkOptions.HistoryBase, forkOptions.HistoryBaseSet = historyBase, true
	}
	record, err := r.services.ThreadRouter.store.ForkRecord(sourceRecord, forkOptions)
	if err != nil {
		return nil, true, threadForkRecordError(err)
	}
	if err := r.copyForkSessionModelIDs(sourceRecord.SessionID, record.SessionID); err != nil {
		_ = r.services.ThreadRouter.store.Delete(record.ID)
		return nil, true, fmt.Errorf("failed to copy session model IDs for fork: %w", err)
	}
	// Rust #62879: a fork receives no live propagation enrollment.
	forkEnrolled := false
	record.DaybreakProgramPropagationEnrolled = &forkEnrolled
	if params.AttachToSource {
		record.AttachedThreadParentID = record.ForkedFromID
	}
	r.forkGuardianReviewHistory(sourceRecord, string(record.ID), params.BeforeTurnID, params.LastTurnID, params.LastN)
	if !params.Ephemeral {
		if err := r.services.ThreadRouter.retainLiveThread(record); err != nil {
			_ = r.services.ThreadRouter.store.Delete(record.ID)
			return nil, true, err
		}
		r.services.ThreadRouter.setDaybreakProgramPropagationEnrollment(record.ID, record.DaybreakProgramPropagationEnrolled)
	}
	var liveItems []session.Item
	if !params.ExcludeTurns && mode != session.ForkNone &&
		strings.TrimSpace(params.BeforeTurnID) == "" && strings.TrimSpace(params.LastTurnID) == "" {
		if live := r.services.ThreadRouter.store.LiveItems(sourceID); live != nil {
			liveItems = live.Snapshot()
		}
	}
	annotateActiveForkSourceSnapshot(record, active, now, liveItems)
	applyThreadForkName(record, sourceRecord)
	record.Metadata.RolloutTurns = activeForkTurnSnapshots(record, active, now)
	if params.ThreadSource != nil {
		value := string(*params.ThreadSource)
		record.Metadata.ThreadSource = value
	}
	applyThreadForkOverrides(record, &params)
	// Rust #45579: fork attachments are copied before the fork is published, and
	// an ephemeral fork inherits none.
	applyThreadForkAttachments(sourceRecord, record, params.Ephemeral, now)
	// Rust #44349: forked threads report `fork`, not `startup`.
	setThreadRecordPendingSessionStartSource(record, SessionStartSourceFork)
	if !params.Ephemeral {
		if err := r.runtimeSaveThreadRecord(record); err != nil {
			r.rollbackRuntimeForkInitialization(record)
			return nil, true, err
		}
	}
	if !params.Ephemeral {
		if err := r.createActiveForkThreadRollout(record, active, now); err != nil {
			r.rollbackRuntimeForkInitialization(record)
			return nil, true, err
		}
	} else {
		r.saveEphemeralThreadRecord(record)
	}
	// Rust thread_fork copies the source name into the persisted fork metadata
	// and session index before the TUI installs a side-chat boundary. Saved side
	// chats use that indexed timestamp to tell an inherited name from a rename.
	if !params.Ephemeral && explicitThreadName(record) {
		if err := rollout.AppendThreadName(codexHomeFromSessionStore(r.services.ThreadRouter.store), string(record.ID), record.Title); err != nil {
			r.rollbackRuntimeForkInitialization(record)
			return nil, true, err
		}
	}
	if params.AttachToSource && r.services.StateRuntime != nil {
		path := r.services.ThreadRouter.threadRolloutPath(record)
		if strings.TrimSpace(path) != "" {
			if err := r.services.StateRuntime.ReconcileRollout(context.Background(), path, false); err != nil {
				r.rollbackRuntimeForkInitialization(record)
				return nil, true, fmt.Errorf("failed to index attached thread: %w", err)
			}
		}
	}
	responseRecord := record
	if params.ExcludeTurns {
		responseRecord = cloneRuntimeSessionRecord(record)
		responseRecord.Items = nil
		responseRecord.Metadata.RolloutTurns = nil
	}
	path := ""
	if !params.Ephemeral {
		path = r.services.ThreadRouter.threadRolloutPath(record)
	}
	thread := BuildThread(responseRecord, path, !params.ExcludeTurns)
	if thread != nil {
		thread.Status = IdleStatus()
	}
	return &ThreadForkResponse{
		Thread:                  thread,
		ApprovalPolicy:          params.ApprovalPolicy,
		ApprovalsReviewer:       cloneString(params.ApprovalsReviewer),
		CWD:                     record.Metadata.CWD,
		Model:                   record.Metadata.Model,
		ModelProvider:           record.Metadata.ModelProvider,
		Sandbox:                 params.Sandbox,
		ServiceTier:             stringPtrIfNotEmpty(record.Metadata.ServiceTier),
		ReasoningEffort:         stringPtrIfNotEmpty(threadRecordReasoningEffort(record)),
		RuntimeWorkspaceRoots:   threadRecordRuntimeWorkspaceRoots(record, record.Metadata.CWD, nil),
		ActivePermissionProfile: activePermissionProfileFromID(params.Permissions),
		DisabledPluginIDs:       disabledPluginIDsFromRecord(record),
	}, true, nil
}

func (r *RuntimeRouter) activeRuntimeTurnForkSnapshot(threadID string) (activeRuntimeTurnForkSnapshot, bool) {
	if r == nil {
		return activeRuntimeTurnForkSnapshot{}, false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return activeRuntimeTurnForkSnapshot{}, false
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || strings.TrimSpace(active.TurnID) == "" {
		return activeRuntimeTurnForkSnapshot{}, false
	}
	return activeRuntimeTurnForkSnapshot{
		ThreadID:    threadID,
		TurnID:      strings.TrimSpace(active.TurnID),
		StartedAtMS: active.StartedAtMS,
		Params:      cloneTurnStartParams(active.Params),
	}, true
}

func (r *RuntimeRouter) rollbackRuntimeForkInitialization(record *session.Record) {
	if r == nil || record == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return
	}
	r.services.ThreadRouter.rollbackThreadForkInitialization(record)
}

func annotateActiveForkSourceSnapshot(record *session.Record, active activeRuntimeTurnForkSnapshot, now time.Time, liveItems []session.Item) {
	if record == nil {
		return
	}
	hasActiveTurn := strings.TrimSpace(active.TurnID) != ""
	if hasActiveTurn {
		startedAt := activeForkStartedAt(active, now)
		if promptItem, ok := runtimeUserPromptSessionItem(active.TurnID, active.Params, startedAt); ok && !sessionRecordHasItemID(record, promptItem.ID) {
			record.Items = append(record.Items, promptItem)
		}
	}
	if len(liveItems) > 0 {
		record.Items = append(record.Items, session.MissingItems(record.Items, liveItems)...)
	}
	if hasActiveTurn {
		marker := interruptedTurnMarkerSessionItem(active.TurnID, now)
		if !sessionRecordHasItemID(record, marker.ID) && !sessionRecordHasTurnAbortedMarker(record, active.TurnID) {
			record.Items = append(record.Items, marker)
		}
	}
}

func sessionRecordHasItemID(record *session.Record, itemID string) bool {
	if record == nil || strings.TrimSpace(itemID) == "" {
		return false
	}
	for i := range record.Items {
		if record.Items[i].ID == itemID {
			return true
		}
	}
	return false
}

func sessionRecordHasTurnAbortedMarker(record *session.Record, turnID string) bool {
	if record == nil || strings.TrimSpace(turnID) == "" {
		return false
	}
	for i := range record.Items {
		item := &record.Items[i]
		if firstNonEmpty(stringFromMap(item.Metadata, "kind"), stringFromMap(item.Data, "kind")) != "turn_aborted" {
			continue
		}
		if firstNonEmpty(stringFromMap(item.Metadata, "turnId"), stringFromMap(item.Metadata, "turn_id"), stringFromMap(item.Data, "turnId"), stringFromMap(item.Data, "turn_id")) == turnID {
			return true
		}
	}
	return false
}

func (r *RuntimeRouter) createActiveForkThreadRollout(record *session.Record, active activeRuntimeTurnForkSnapshot, now time.Time) error {
	if r == nil || r.services.ThreadRouter == nil || record == nil {
		return nil
	}
	recorder, err := r.services.ThreadRouter.newThreadRolloutRecorder(record, record.CreatedAt)
	if err != nil || recorder == nil {
		return err
	}
	defer recorder.Close()
	return appendActiveForkRolloutItems(recorder, record, active, now)
}

type runtimeForkTurnItemGroup struct {
	TurnID      string
	Items       []session.Item
	StartedAt   time.Time
	CompletedAt time.Time
}

func appendActiveForkRolloutItems(recorder *rollout.Recorder, record *session.Record, active activeRuntimeTurnForkSnapshot, now time.Time) error {
	if recorder == nil || record == nil {
		return nil
	}
	roots := forkTurnRoots(record, active)
	clientTurnIDs := forkTurnClientTurnIDs(record, active)
	for _, group := range runtimeForkTurnItemGroups(record.Items, record.CreatedAt) {
		rootTurnID := roots[group.TurnID]
		clientTurnID := clientTurnIDs[group.TurnID]
		startedAt := group.StartedAt
		completedAt := group.CompletedAt
		durationMS := runtimeForkDurationMS(startedAt, completedAt)
		if group.TurnID == active.TurnID {
			startedAt = activeForkStartedAt(active, group.StartedAt)
			completedAt = now.UTC()
			durationMS = runtimeForkDurationMS(startedAt, completedAt)
		}
		if err := recorder.AppendTurnStartedWithRootAndClientTurnID(rootTurnID, group.TurnID, clientTurnID, startedAt); err != nil {
			return err
		}
		if err := rollout.AppendSessionItems(recorder, group.Items, now); err != nil {
			return err
		}
		if group.TurnID == active.TurnID {
			if err := recorder.AppendTurnAbortedWithRootAndClientTurnID(rootTurnID, group.TurnID, clientTurnID, "interrupted", completedAt, durationMS); err != nil {
				return err
			}
			continue
		}
		if err := recorder.AppendTurnCompleteWithRootAndClientTurnID(rootTurnID, group.TurnID, clientTurnID, completedAt, durationMS); err != nil {
			return err
		}
	}
	return nil
}

func activeForkTurnSnapshots(record *session.Record, active activeRuntimeTurnForkSnapshot, now time.Time) []session.TurnSnapshot {
	if record == nil {
		return nil
	}
	groups := runtimeForkTurnItemGroups(record.Items, record.CreatedAt)
	if len(groups) == 0 {
		return nil
	}
	roots := forkTurnRoots(record, active)
	clientTurnIDs := forkTurnClientTurnIDs(record, active)
	snapshots := make([]session.TurnSnapshot, 0, len(groups))
	for _, group := range groups {
		status := string(TurnStatusCompleted)
		startedAt := group.StartedAt
		completedAt := group.CompletedAt
		if group.TurnID == active.TurnID {
			status = string(TurnStatusInterrupted)
			startedAt = activeForkStartedAt(active, group.StartedAt)
			completedAt = now.UTC()
		}
		durationMS := runtimeForkDurationMS(startedAt, completedAt)
		snapshots = append(snapshots, session.TurnSnapshot{
			ID:           group.TurnID,
			Status:       status,
			RootTurnID:   roots[group.TurnID],
			ClientTurnID: clientTurnIDs[group.TurnID],
			StartedAt:    runtimeInt64Ptr(startedAt.UTC().Unix()),
			CompletedAt:  runtimeInt64Ptr(completedAt.UTC().Unix()),
			DurationMS:   runtimeInt64Ptr(durationMS),
		})
	}
	return snapshots
}

// forkTurnRoots maps each copied turn to its causal root. Completed turns keep
// the root recorded on the source snapshots; the active turn that the fork
// freezes as interrupted keeps the root resolved from its start parameters
// (Rust #51415 carries lineage across fork boundaries).
func forkTurnRoots(record *session.Record, active activeRuntimeTurnForkSnapshot) map[string]string {
	roots := map[string]string{}
	if record == nil {
		return roots
	}
	for _, snapshot := range record.Metadata.RolloutTurns {
		turnID := strings.TrimSpace(snapshot.ID)
		if turnID == "" {
			continue
		}
		roots[turnID] = strings.TrimSpace(snapshot.RootTurnID)
	}
	if turnID := strings.TrimSpace(active.TurnID); turnID != "" {
		roots[turnID] = rootTurnIDForTurn(active.Params, turnID)
	}
	return roots
}

// forkTurnClientTurnIDs keeps the caller-supplied lifecycle ID on copied fork
// history. Completed turns use their source snapshot; the active turn's ID is
// captured from the start parameters, just like its causal root.
func forkTurnClientTurnIDs(record *session.Record, active activeRuntimeTurnForkSnapshot) map[string]string {
	ids := map[string]string{}
	if record != nil {
		for _, snapshot := range record.Metadata.RolloutTurns {
			turnID := strings.TrimSpace(snapshot.ID)
			if turnID == "" {
				continue
			}
			ids[turnID] = strings.TrimSpace(snapshot.ClientTurnID)
		}
	}
	if turnID := strings.TrimSpace(active.TurnID); turnID != "" && active.Params != nil {
		ids[turnID] = strings.TrimSpace(active.Params.ClientTurnID)
	}
	return ids
}

func runtimeForkTurnItemGroups(items []session.Item, fallback time.Time) []runtimeForkTurnItemGroup {
	if len(items) == 0 {
		return nil
	}
	groups := []runtimeForkTurnItemGroup{}
	for i := range items {
		item := items[i]
		turnID := runtimeSessionItemTurnID(&item, i)
		createdAt := runtimeItemCreatedAt(item, fallback)
		if len(groups) == 0 || groups[len(groups)-1].TurnID != turnID {
			groups = append(groups, runtimeForkTurnItemGroup{
				TurnID:      turnID,
				Items:       []session.Item{},
				StartedAt:   createdAt,
				CompletedAt: createdAt,
			})
		}
		group := &groups[len(groups)-1]
		group.Items = append(group.Items, item)
		if createdAt.Before(group.StartedAt) {
			group.StartedAt = createdAt
		}
		if createdAt.After(group.CompletedAt) {
			group.CompletedAt = createdAt
		}
	}
	return groups
}

func runtimeSessionItemTurnID(item *session.Item, index int) string {
	if item != nil {
		if turnID := firstNonEmpty(stringFromMap(item.Metadata, "turnId"), stringFromMap(item.Metadata, "turn_id"), stringFromMap(item.Data, "turnId"), stringFromMap(item.Data, "turn_id")); turnID != "" {
			return turnID
		}
	}
	return fmt.Sprintf("turn-%d", index+1)
}

func runtimeItemCreatedAt(item session.Item, fallback time.Time) time.Time {
	if !item.CreatedAt.IsZero() {
		return item.CreatedAt.UTC()
	}
	if !fallback.IsZero() {
		return fallback.UTC()
	}
	return time.Now().UTC()
}

func activeForkStartedAt(active activeRuntimeTurnForkSnapshot, fallback time.Time) time.Time {
	if active.StartedAtMS > 0 {
		return time.UnixMilli(active.StartedAtMS).UTC()
	}
	if !fallback.IsZero() {
		return fallback.UTC()
	}
	return time.Now().UTC()
}

func runtimeForkDurationMS(startedAt time.Time, completedAt time.Time) int64 {
	if startedAt.IsZero() || completedAt.IsZero() {
		return 0
	}
	durationMS := completedAt.UTC().Sub(startedAt.UTC()).Milliseconds()
	if durationMS < 0 {
		return 0
	}
	return durationMS
}

func runtimeInt64Ptr(value int64) *int64 {
	return &value
}

func (r *RuntimeRouter) lifecycleSubtreeIDs(request *Request) []session.ThreadID {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || request == nil {
		return nil
	}
	threadID := lifecycleThreadID(request)
	if threadID == "" {
		return nil
	}
	var (
		ids []session.ThreadID
		err error
	)
	switch request.Method {
	case MethodThreadArchive:
		ids, err = r.services.ThreadRouter.archiveSubtreeThreadIDs(session.ThreadID(threadID))
	case MethodThreadDelete:
		ids, err = r.services.ThreadRouter.deleteSubtreeThreadIDs(session.ThreadID(threadID))
	default:
		return nil
	}
	if err != nil {
		return nil
	}
	return ids
}

// shouldEmitThreadStartedNotification reports whether a thread/started
// notification should be emitted. Ephemeral internal helper threads (for
// example memory consolidation) are hidden from TUI routing so they do not
// enter the agents overview or refresh it (Rust #40494 HiddenSystemThread).
func shouldEmitThreadStartedNotification(thread *Thread) bool {
	if thread == nil {
		return true
	}
	if !thread.Ephemeral {
		return true
	}
	if thread.ThreadSource != nil && *thread.ThreadSource == ThreadSourceMemoryConsolidation {
		return false
	}
	return true
}

func threadStartedNotificationThread(thread *Thread) *Thread {
	if thread == nil {
		return nil
	}
	clone := *thread
	clone.Turns = nil
	return &clone
}

func lifecycleThreadID(request *Request) string {
	if request == nil {
		return ""
	}
	var payload struct {
		ThreadID string `json:"threadId"`
	}
	if err := request.DecodeParams(&payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.ThreadID)
}

func lifecycleSetNameParams(request *Request) (ThreadSetNameParams, bool) {
	var params ThreadSetNameParams
	if request == nil || request.DecodeParams(&params) != nil || strings.TrimSpace(params.ThreadID) == "" {
		return ThreadSetNameParams{}, false
	}
	return params, true
}

func (r *RuntimeRouter) handleInitialize(request *Request) (*InitializeResponse, error) {
	var params InitializeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	connectionID := request.normalizedConnectionID()
	if !r.rememberConnectionClientInfo(connectionID, params.ClientInfo) {
		// Rust #65730: a duplicate handshake is refused, so the filter set the
		// first initialize published keeps applying to this connection.
		return nil, jsonRPCInvalidRequest("Already initialized")
	}
	// Rust #70171: a long-running daemon can outlive edits to the model_catalog_json
	// file it loaded at startup, so a connection initialize invalidates the cached
	// catalog when a local catalog is configured and the next model/list reloads it.
	if r.startupModelCatalogJSON {
		r.invalidateModelCatalog()
	}
	// Rust #65730: publish the notification opt-outs and the experimental API
	// setting before anything can emit a targeted registration notification, so
	// discovery such as the workspace routing update already sees the filters.
	r.rememberConnectionDeliveryPolicy(connectionID, params.Capabilities)
	r.rememberConnectionRequestAttestation(connectionID, params.Capabilities)
	r.rememberConnectionMCPOpenAIForm(connectionID, params.Capabilities)
	r.rememberConnectionMCPStandardFormInput(connectionID, params.Capabilities)
	r.rememberConnectionUserVerification(connectionID, params.ClientInfo, params.Capabilities)
	// Rust #58045: only a connection that enabled both experimentalApi and
	// requiredHumanApproval may receive or answer a managed checkpoint.
	if params.Capabilities != nil && params.Capabilities.ExperimentalAPI && params.Capabilities.RequiredHumanApproval {
		r.requireServerRequests().EnableHumanApprovalConnection(connectionID)
	}
	r.syncMCPOpenAIFormElicitationCapability()
	r.syncMCPStandardFormInputCapability()
	r.syncMCPUserVerificationCapability()
	codexHome := ""
	if r.services.Config != nil {
		codexHome = r.services.Config.CodexHome()
	}
	if codexHome == "" {
		codexHome = r.services.DefaultCWD
	}
	r.registerDesktopUninstallOwnership(params.ClientInfo)
	userAgent := InitializeUserAgent(params.ClientInfo)
	response := NewInitializeResponse(codexHome, userAgent)
	// Rust finish_json_initialize queues the startup config warnings for the
	// joining connection before broadcasts open (#65738), so they stay targeted
	// rather than depending on broadcast eligibility.
	warnings := r.configWarningsForInitialize()
	for i := range warnings {
		warning := warnings[i]
		r.emitDeferredNotification(connectionID, NotificationConfigWarning, &warning)
	}
	return response, nil
}

// systemBwrapWarning is injectable so the startup wiring can be pinned without
// depending on the host's bubblewrap installation. It takes the policy working
// directory the launcher probe resolves writable roots against (Rust #51211
// passes the effective permission profile and `config.cwd`, mirroring
// `codex-rs/app-server/src/lib.rs`), so the cwd-less
// `sandbox.SystemBwrapWarning` stays as the compatibility entry point.
var systemBwrapWarning = sandbox.SystemBwrapWarningForCWD

func (r *RuntimeRouter) configWarningsForInitialize() []config.ConfigWarningNotification {
	if r == nil || r.services.Config == nil {
		return nil
	}
	warnings := r.services.Config.Warnings()
	// Rust #49701: a startup that rebuilt damaged runtime databases reports the
	// preserved backup locations once, with the same warning surface as the
	// configuration warnings.
	if notice := r.stateDBRecoveryNotice; notice != nil {
		warnings = append(warnings, *notice)
	}
	// Rust #44691: surface unrecognized settings from the startup layers
	// (packaged defaults, user, and managed configuration).
	if ignored := r.services.Config.IgnoredSettingsWarning(""); strings.TrimSpace(ignored) != "" {
		warnings = append(warnings, config.ConfigWarningNotification{Summary: ignored})
	}
	// Rust app-server startup: project layers the trust decision disabled are
	// reported once in the condensed form the TUI renders below the session
	// header (codex-rs/app-server/src/lib.rs project_config_warning).
	if projectWarning := r.services.Config.ProjectConfigWarningForCWD(r.services.DefaultCWD); strings.TrimSpace(projectWarning) != "" {
		warnings = append(warnings, config.ConfigWarningNotification{Summary: projectWarning})
	}
	// Rust app-server startup: the bubblewrap warning joins the config warnings,
	// so a session whose sandbox cannot use bubblewrap learns why.
	if profile := r.services.Config.EffectivePermissionProfileForCWD(r.services.DefaultCWD); profile != nil {
		if warning := systemBwrapWarning(profile, r.services.DefaultCWD); warning != "" {
			warnings = append(warnings, config.ConfigWarningNotification{Summary: warning})
		}
	}
	r.rememberEmittedConfigWarnings(warnings)
	return warnings
}

func (r *RuntimeRouter) rememberEmittedConfigWarnings(warnings []config.ConfigWarningNotification) {
	if r == nil || len(warnings) == 0 {
		return
	}
	r.configWarningsMu.Lock()
	defer r.configWarningsMu.Unlock()
	if r.emittedConfigWarnings == nil {
		r.emittedConfigWarnings = map[string]bool{}
	}
	for _, warning := range warnings {
		if summary := strings.TrimSpace(warning.Summary); summary != "" {
			r.emittedConfigWarnings[summary] = true
		}
	}
}

// emitThreadConfigWarnings emits ignored-configuration warnings for the thread's
// project layers that were not already delivered at startup (Rust #44691).
func (r *RuntimeRouter) emitThreadConfigWarnings(cwd string) {
	if r == nil || r.services.Config == nil {
		return
	}
	var summaries []string
	// Rust thread_processor emits the thread config's startup_warnings, which
	// include the loader diagnostics (unrecognized settings, unsupported
	// project-local keys, malformed agent roles) and the requirement-driven
	// warnings for the thread's layers.
	summaries = append(summaries, r.services.Config.ConfigWarningsForCWD(cwd)...)
	if len(summaries) == 0 {
		return
	}
	r.emitConfigWarnings(summaries...)
}

// emitRequirementsApprovalsReviewerWarning reports a requested approvals
// reviewer that managed requirements replaced, mirroring Rust #65563. The
// launcher's `--approve-for-me` preset asks for the automatic reviewer, and a
// server whose requirements disallow it falls back to the constrained value
// while telling the user why.
func (r *RuntimeRouter) emitRequirementsApprovalsReviewerWarning(cfg *config.Config, requested string) {
	if r == nil || cfg == nil || cfg.Requirements == nil {
		return
	}
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return
	}
	_, warning, err := config.ResolveRequirementConstrainedApprovalsReviewer(requested, cfg.Requirements.AllowedApprovalsReviewers)
	if err != nil || strings.TrimSpace(warning) == "" {
		return
	}
	r.emitConfigWarnings(warning)
}

// emitConfigWarnings delivers each configuration warning once per router, the
// way Rust deduplicates a thread's startup warnings.
func (r *RuntimeRouter) emitConfigWarnings(summaries ...string) {
	if r == nil || len(summaries) == 0 {
		return
	}
	r.configWarningsMu.Lock()
	if r.emittedConfigWarnings == nil {
		r.emittedConfigWarnings = map[string]bool{}
	}
	pending := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		summary = strings.TrimSpace(summary)
		if summary == "" || r.emittedConfigWarnings[summary] {
			continue
		}
		r.emittedConfigWarnings[summary] = true
		pending = append(pending, summary)
	}
	r.configWarningsMu.Unlock()
	for _, summary := range pending {
		r.notify(NotificationConfigWarning, &config.ConfigWarningNotification{Summary: summary})
	}
}

// additionalContextNameError mirrors Rust turn_processor's pre-admission
// validation (#57181): an invalid untrusted-context name is an invalid-request
// error carrying the exact core message.
func additionalContextNameError(values map[string]turn.AdditionalContextEntry) error {
	err := turn.ValidateAdditionalContext(values)
	if err == nil {
		return nil
	}
	var invalid *turn.AdditionalContextValidationError
	if errors.As(err, &invalid) {
		return jsonRPCInvalidRequest(invalid.Message)
	}
	return err
}

func (r *RuntimeRouter) handleTurnStart(request *Request) (*turn.TurnStartResponse, error) {
	params, err := decodeTurnStartParams(request)
	if err != nil {
		return nil, err
	}
	if !request.Internal {
		stripEnvironmentExecutorInstances(params.Environments)
	}
	if !request.Internal && r.hostTierChild(params.ThreadID) && (params.ServiceTierForTurn != nil || params.ServiceTierSet || params.ServiceTier != nil) {
		return nil, jsonRPCInvalidRequest(hostSharedServiceTierOverrideRejection)
	}
	// Rust #61962: validate the input shape, then capture client local
	// attachments on the submitting host before the request waits for
	// admission. Queued input can outlive its source files, so reading them
	// only while rendering the model message could drop media.
	if err := validateTurnUserInputImageURLs(params.Input); err != nil {
		return nil, err
	}
	params.Input = turn.ResolveTurnUserInputs(params.Input)
	r.waitSamplingTerminal(params.ThreadID)
	r.turnAdmissionMu.Lock()
	defer r.turnAdmissionMu.Unlock()
	// Rust #49262: the accepted input is traced on `codex.turn_input`, which
	// records the turn id once the submission has one.
	inputSpan := r.startTurnInputSpan(r.openRequestSpan(request), params.ThreadID)
	acceptedTurnID := ""
	defer func() { endTurnInputSpan(inputSpan, acceptedTurnID) }()
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	// Rust #44944: reject input to a thread whose retained provider route no
	// longer matches managed model provider requirements.
	if err := r.checkThreadModelProviderForID(params.ThreadID); err != nil {
		return nil, err
	}
	// Rust #57181: validate additional-context names before the turn changes any
	// live thread policy or admits input.
	if err := additionalContextNameError(params.AdditionalContext); err != nil {
		return nil, err
	}
	r.inheritTurnEnvironmentSelections(params)
	if err := r.validateTurnStartEnvironments(params); err != nil {
		return nil, err
	}
	if params.Permissions != nil && turnStartSandboxPolicyPresent(params.SandboxPolicy) {
		return nil, jsonRPCInvalidRequest("`permissions` cannot be combined with `sandboxPolicy`")
	}
	// Rust #65735: a legacy sandboxPolicy override is checked against the
	// managed allow-list, and its echoed writable roots are validated against
	// the selected environment before they stop counting as grants.
	if turnStartSandboxPolicyPresent(params.SandboxPolicy) {
		cfg, cfgErr := r.effectiveConfigForTurn(params)
		if cfgErr != nil {
			return nil, cfgErr
		}
		policy, policyErr := parseTurnSandboxPolicy(params.SandboxPolicy)
		if policyErr != nil {
			return nil, jsonRPCInvalidRequest("invalid sandboxPolicy: " + policyErr.Error())
		}
		enforced, enforceErr := enforceLegacySandboxPolicy(cfg, policy, params.Environments, firstNonEmpty(params.CWD, r.services.DefaultCWD))
		if enforceErr != nil {
			return nil, enforceErr
		}
		if enforced != nil {
			params.SandboxPolicy = enforced
		}
	}
	// Rust turn_processor build_thread_settings_overrides: an explicit settings
	// update whose permission profile managed requirements disallow is rejected
	// before the turn starts, instead of accepting the requirement-constrained
	// fallback the startup config path allows.
	if params.Permissions != nil {
		cfg, cfgErr := r.effectiveConfigForTurn(params)
		if cfgErr != nil {
			return nil, cfgErr
		}
		if err := rejectDisallowedPermissionProfileOverride(cfg, "invalid thread settings override", params.Permissions); err != nil {
			return nil, err
		}
	}
	settingsUpdate, hasSettingsUpdate := turnStartSettingsUpdateParams(params)
	// Rust #59272: capture the caller's reviewer before validation can replace
	// it with a requirement-imposed effective value.
	requestedReviewerBeforeValidation := cloneString(params.ApprovalsReviewer)
	if err := r.prepareTurnStartParams(params); err != nil {
		return nil, err
	}
	reviewerExplicit := params.ApprovalsReviewer != nil && strings.TrimSpace(*params.ApprovalsReviewer) != ""
	if err := r.validateTurnStepSettings(params, reviewerExplicit); err != nil {
		return nil, err
	}
	if hasSettingsUpdate {
		// Validation may select AutoReview for the proposed protected model.
		settingsUpdate.ApprovalsReviewer = cloneString(params.ApprovalsReviewer)
		if requestedReviewerBeforeValidation != nil {
			settingsUpdate.RequestedApprovalsReviewer = requestedReviewerBeforeValidation
		} else if params.ApprovalsReviewer != nil {
			// Rust #59893: validation replaced an inherited reviewer without the
			// caller asking for one, so the stored explicit request must survive.
			if settings := r.threadSettingsForTurn(params.ThreadID); settings != nil {
				preserved := settings.RequestedApprovalsReviewer
				settingsUpdate.RequestedApprovalsReviewer = &preserved
			}
		}
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Rust #61215: dictation provenance is per accepted input, never part of
	// the Responses request metadata.
	captureTurnStartDictation(params)
	if err := r.runPendingSessionStartHook(context.Background(), params); err != nil {
		return nil, err
	}
	// Rust samples queued agent mail into the next admitted turn. When
	// wake_on_agent_messages is disabled (or a wake was rejected), preserved mail
	// waits here until the user starts a turn explicitly. An automatic wake
	// already owns its mail and must not drain the queue twice.
	var drainedAgentMessages []any
	if !params.AutomaticWake {
		drainedAgentMessages = r.drainRuntimeAgentMessages(params.ThreadID)
		if len(drainedAgentMessages) > 0 {
			params.AdditionalInputItems = append(drainedAgentMessages, params.AdditionalInputItems...)
		}
	}
	reservedRuntime := false
	if r.hasRuntimeThreadStore() {
		if err := r.reserveRuntimeThreadForRequest(request, params.ThreadID); err != nil {
			if len(drainedAgentMessages) > 0 {
				r.requeueRuntimeAgentMessages(params.ThreadID, drainedAgentMessages)
			}
			return nil, err
		}
		reservedRuntime = true
	}
	response, err := r.requireTurns().Start(params)
	if err != nil {
		if reservedRuntime {
			r.clearActiveRuntimeTurn(params.ThreadID, "")
		}
		if len(drainedAgentMessages) > 0 {
			r.requeueRuntimeAgentMessages(params.ThreadID, drainedAgentMessages)
		}
		return nil, err
	}
	acceptedTurnID = response.Turn.ID
	r.emitTurnStartLifecycle(params.ThreadID, response.Turn.ID, params.CollaborationMode, params.OutputSchema != nil)
	// Rust #62567: a child turn attempt reports its start before any outcome.
	r.recordSubagentTurnStarted(context.Background(), params.ThreadID, response.Turn.ID)
	_ = r.persistTurnStartRuntimeWorkspaceRoots(params)
	_ = r.persistTurnEnvironmentSelections(params)
	if hasSettingsUpdate {
		r.applyTurnStartSettingsUpdate(settingsUpdate)
	}
	r.startTurnRuntimeAsync(params, response, request.normalizedConnectionID(), r.requestSpanTrace(request))
	return response, nil
}

// decodeTurnSteerParams decodes turn/steer params, preserving host-only input
// extension data from an in-process request (Rust #59455).
func decodeTurnSteerParams(request *Request) (*turn.TurnSteerParams, error) {
	if request != nil {
		switch params := request.InternalParams.(type) {
		case *turn.TurnSteerParams:
			if params != nil {
				clone := *params
				clone.UserInputExtensionData = cloneAnyMap(params.UserInputExtensionData)
				return &clone, nil
			}
		case turn.TurnSteerParams:
			clone := params
			clone.UserInputExtensionData = cloneAnyMap(params.UserInputExtensionData)
			return &clone, nil
		}
	}
	var params turn.TurnSteerParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return &params, nil
}

// decodeTurnStartParams decodes turn/start params, preferring the in-process
// params object for internal requests so internal-only fields
// (ParentTurnID/RootTurnID/AdditionalInputItems/TurnTrigger/Environments) are
// not lost at the JSON boundary.
func decodeTurnStartParams(request *Request) (*turn.TurnStartParams, error) {
	if request != nil {
		switch params := request.InternalParams.(type) {
		case *turn.TurnStartParams:
			if params != nil {
				clone := *params
				return &clone, nil
			}
		case turn.TurnStartParams:
			clone := params
			return &clone, nil
		}
	}
	var params turn.TurnStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return &params, nil
}

const runtimeEnvironmentSelectionsExtraKey = "runtime_environments"

func (r *RuntimeRouter) inheritTurnEnvironmentSelections(params *turn.TurnStartParams) {
	if r == nil || params == nil || params.Environments != nil || strings.TrimSpace(params.ThreadID) == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, false)
	if err != nil || record == nil {
		return
	}
	params.Environments = environmentSelectionsFromAny(record.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey])
}

func (r *RuntimeRouter) persistTurnEnvironmentSelections(params *turn.TurnStartParams) error {
	if params == nil || params.Environments == nil {
		return nil
	}
	params.Environments = r.adoptTurnEnvironmentBindings(params.ThreadID, params.Environments)
	params.Environments = r.captureEnvironmentExecutorInstances(params.Environments)
	return r.persistThreadEnvironmentSelections(params.ThreadID, params.Environments)
}

// runtimeEnvironmentBindingKey is internal thread metadata. Rust #68802 gives
// every delegated selection a distinct identity even when a reselection uses
// the same workspace, so a pending configuration reply from an earlier owner
// binding cannot follow the new selection. Protocol snapshots project known
// keys, so this value never reaches clients.
const runtimeEnvironmentBindingKey = "_binding"

func environmentSelectionBinding(selection map[string]any) string {
	if selection == nil {
		return ""
	}
	return strings.TrimSpace(threadItemStringFromAnyMap(selection, runtimeEnvironmentBindingKey))
}

// adoptTurnEnvironmentBindings keeps the identity of a workspace that is still
// selected and gives a freshly added workspace its own identity. A turn adopts
// the binding persisted by the latest thread settings reselection even when
// the selection values are unchanged (Rust #68802).
func (r *RuntimeRouter) adoptTurnEnvironmentBindings(threadID string, environments []map[string]any) []map[string]any {
	if r == nil || len(environments) == 0 {
		return environments
	}
	existing := r.threadEnvironmentSelections(threadID)
	out := make([]map[string]any, 0, len(environments))
	for _, selection := range environments {
		next := cloneAnyMap(selection)
		binding := ""
		for _, current := range existing {
			currentBinding := environmentSelectionBinding(current)
			if currentBinding == "" || !sameEnvironmentAttachment(current, next) {
				continue
			}
			// Only the identity of a workspace that is still selected carries
			// forward. Client-supplied values never choose a binding.
			binding = currentBinding
			if instance := environmentSelectionExecutorInstance(current); instance != "" && environmentSelectionExecutorInstance(next) == "" {
				next[runtimeEnvironmentExecutorInstanceKey] = instance
			}
			break
		}
		if binding == "" {
			binding = uuid.NewString()
		}
		next[runtimeEnvironmentBindingKey] = binding
		out = append(out, next)
	}
	return out
}

// reselectedEnvironmentBindings starts a new binding generation for an
// explicit settings reselection, including identical values (Rust #68802).
func reselectedEnvironmentBindings(environments []map[string]any) []map[string]any {
	if len(environments) == 0 {
		return environments
	}
	out := make([]map[string]any, 0, len(environments))
	for _, selection := range environments {
		next := cloneAnyMap(selection)
		next[runtimeEnvironmentBindingKey] = uuid.NewString()
		out = append(out, next)
	}
	return out
}

func (r *RuntimeRouter) persistThreadEnvironmentSelections(threadID string, environments []map[string]any) error {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return err
	}
	extra := cloneAnyMap(record.Metadata.Extra)
	if extra == nil {
		extra = map[string]any{}
	}
	if len(environments) == 0 {
		delete(extra, runtimeEnvironmentSelectionsExtraKey)
	} else {
		extra[runtimeEnvironmentSelectionsExtraKey] = cloneMapSlice(environments)
	}
	if runtimeRecordEphemeral(record) {
		record.Metadata.Extra = extra
		r.saveEphemeralThreadRecord(record)
		// Rust #49075: the owner's first accepted attachment result follows the
		// pending attachments its descendants inherited.
		r.propagateInheritedEnvironmentConfigurations(threadID, environments)
		return nil
	}
	if _, err = r.runtimeUpdateThreadMetadata(session.ThreadID(threadID), &session.MetadataPatch{Extra: extra}, true); err != nil {
		return err
	}
	r.propagateInheritedEnvironmentConfigurations(threadID, environments)
	return nil
}

func environmentSelectionsFromAny(value any) []map[string]any {
	switch values := value.(type) {
	case []map[string]any:
		return cloneMapSlice(values)
	case []any:
		out := make([]map[string]any, 0, len(values))
		for _, value := range values {
			if selected, ok := value.(map[string]any); ok {
				out = append(out, cloneAnyMap(selected))
			}
		}
		return out
	default:
		return nil
	}
}

func (r *RuntimeRouter) persistTurnStartRuntimeWorkspaceRoots(params *turn.TurnStartParams) error {
	if params == nil {
		return nil
	}
	if params.RuntimeWorkspaceRoots != nil {
		if err := r.persistThreadRecordRuntimeWorkspaceRoots(params.ThreadID, threadRuntimeWorkspaceRoots(params.CWD, params.RuntimeWorkspaceRoots)); err != nil {
			return err
		}
		r.checkpointThreadSettings(params.ThreadID)
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, false)
	if err != nil {
		return err
	}
	roots := threadRecordRuntimeWorkspaceRoots(record, firstNonEmpty(strings.TrimSpace(params.CWD), record.Metadata.CWD), nil)
	if err := r.persistThreadRecordRuntimeWorkspaceRoots(params.ThreadID, roots); err != nil {
		return err
	}
	r.checkpointThreadSettings(params.ThreadID)
	return nil
}

func (r *RuntimeRouter) applyThreadResumeRuntimeWorkspaceRoots(result any, request *Request) {
	response, ok := result.(*ThreadResumeResponse)
	if !ok || response == nil || response.Thread == nil || request == nil {
		return
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return
	}
	if params.CWD == nil && params.RuntimeWorkspaceRoots == nil {
		return
	}
	roots := append([]string(nil), response.RuntimeWorkspaceRoots...)
	if params.RuntimeWorkspaceRoots != nil && len(roots) == 0 {
		roots = threadRuntimeWorkspaceRoots(response.CWD, params.RuntimeWorkspaceRoots)
	}
	_ = r.persistThreadRecordRuntimeWorkspaceRoots(response.Thread.ID, roots)
}

// applyThreadResumePersistedModelSettings seeds the live thread settings with
// the model selections a cold resume restored (Rust #55923). Explicit resume
// parameters are applied afterwards through applyThreadResumeSettingsUpdate so
// they still win and emit their settings notification.
func (r *RuntimeRouter) applyThreadResumePersistedModelSettings(result any, request *Request) {
	if r == nil || r.services.ThreadExtras == nil {
		return
	}
	response, ok := result.(*ThreadResumeResponse)
	if !ok || response == nil || response.Thread == nil || request == nil {
		return
	}
	threadID := strings.TrimSpace(response.Thread.ID)
	if threadID == "" || r.threadIsLoaded(threadID) {
		// A live thread's in-memory settings are authoritative.
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return
	}
	update := &SettingsUpdateParams{ThreadID: threadID}
	hasUpdate := false
	if tier := threadRecordSelectedServiceTier(record); tier != nil {
		update.ServiceTier = &ThreadExtraOptionalString{Set: true, Value: tier}
		hasUpdate = true
	}
	if summary := threadRecordReasoningSummary(record); summary != nil {
		update.Summary = summary
		hasUpdate = true
	}
	if personality := threadRecordPersonality(record); personality != nil {
		update.Personality = personality
		update.PersonalitySet = true
		hasUpdate = true
	}
	if !hasUpdate {
		return
	}
	// This mirrors Rust's silent settings restore; it must not emit a
	// thread/settings/updated notification on resume.
	_, _, _ = r.services.ThreadExtras.UpdateSettingsWithCommit(update)
}

func (r *RuntimeRouter) applyThreadResumeSettingsUpdate(result any, request *Request) {
	response, ok := result.(*ThreadResumeResponse)
	if !ok || response == nil || response.Thread == nil || request == nil {
		return
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return
	}
	if threadID := strings.TrimSpace(params.ThreadID); threadID != "" && r.activeRuntimeTurnSnapshot(threadID) != nil {
		return
	}
	settingsUpdate, hasSettingsUpdate := threadResumeSettingsUpdateParams(&params, response.Thread.ID)
	if !hasSettingsUpdate {
		return
	}
	r.applyTurnStartSettingsUpdate(settingsUpdate)
}

// applyThreadResumePersistedPermissions restores the thread-owned permission
// selection in the resume response. Explicit request policies and named
// profiles stay authoritative; an unnamed base profile is used only as the
// fallback after managed requirements have had a chance to reject or narrow it
// (Rust #53150).
func (r *RuntimeRouter) applyThreadResumePersistedPermissions(result any, request *Request) {
	response, ok := result.(*ThreadResumeResponse)
	if !ok || response == nil || response.Thread == nil || request == nil || r == nil {
		return
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil || params.Sandbox != nil {
		return
	}
	threadID := strings.TrimSpace(response.Thread.ID)
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return
	}

	settings := r.threadSettingsForTurn(threadID)
	activeProfileID := ""
	switch {
	case params.Permissions != nil:
		activeProfileID = strings.TrimSpace(*params.Permissions)
	case hasExplicitPermissionConfigOverride(params.Config):
		// A request-scoped policy override wins over the persisted named
		// profile. The effective config below supplies the replacement.
	case strings.TrimSpace(record.Metadata.ActivePermissionProfile) != "":
		activeProfileID = strings.TrimSpace(record.Metadata.ActivePermissionProfile)
	case settings != nil && settings.ActivePermissionProfile != nil:
		activeProfileID = strings.TrimSpace(*settings.ActivePermissionProfile)
	}
	turnParams := &turn.TurnStartParams{
		ThreadID:              threadID,
		CWD:                   firstNonEmpty(stringPtrValue(params.CWD), response.CWD, record.Metadata.CWD),
		Model:                 firstNonEmpty(stringPtrValue(params.Model), response.Model, record.Metadata.Model),
		RuntimeWorkspaceRoots: append([]string(nil), response.RuntimeWorkspaceRoots...),
		Config:                mergeTurnConfigOverrides(threadRecordConfigOverrides(record), params.Config),
	}
	if activeProfileID != "" {
		turnParams.Permissions = &activeProfileID
	} else {
		applyPersistedPermissionProfileToTurnParams(record, turnParams)
	}
	cfg, err := r.effectiveConfigForTurn(turnParams)
	if err != nil || cfg == nil {
		return
	}
	resolution, err := threadDefaultSandboxPermissionProfile(cfg, turnParams.CWD, turnParams)
	if err != nil || resolution == nil || resolution.Profile == nil {
		return
	}
	if resolution.Profile.SandboxPolicy != nil {
		response.Sandbox = resolution.Profile.SandboxPolicy
	}
	if response.ActivePermissionProfile == nil {
		profileID := activeProfileID
		if profileID == "" && hasPermissionProfileConfigOverride(params.Config) {
			profileID = strings.TrimSpace(resolution.ID)
		}
		if profileID != "" {
			response.ActivePermissionProfile = activePermissionProfileFromID(&profileID)
		}
	}
}

func (r *RuntimeRouter) applyRunningThreadResumeSnapshot(result any, request *Request) error {
	response, ok := result.(*ThreadResumeResponse)
	if !ok || response == nil || response.Thread == nil || request == nil {
		return nil
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil
	}
	threadID := strings.TrimSpace(params.ThreadID)
	if threadID == "" {
		return nil
	}
	// Rust #46510: only a resume that includes turns or requests an initial page
	// with items needs the active turn's items; everything else observes turn
	// metadata alone, so the items are never cloned.
	activeTurnMetadata := r.activeRuntimeTurnSnapshotMetadata(threadID)
	if activeTurnMetadata == nil {
		return nil
	}
	r.warnRunningResumeSandboxOverride(&params, activeTurnMetadata.ID)
	activeTurnFull := activeTurnMetadata
	if !params.ExcludeTurns {
		if full := r.activeRuntimeTurnSnapshot(threadID); full != nil {
			activeTurnFull = full
		}
	}
	activeTurnPage := activeTurnMetadata
	if params.InitialTurnsPage != nil {
		view := params.InitialTurnsPage.ItemsView
		if view == "" {
			view = TurnItemsSummary
		}
		if view != TurnItemsNotLoaded {
			if projected := r.activeRuntimeTurnSnapshotWithItemsView(threadID, view); projected != nil {
				activeTurnPage = projected
			}
		}
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, params.InitialTurnsPage != nil)
	if err != nil || record == nil {
		return err
	}
	loadedStatus := r.requireThreadStatus().LoadedStatusForThread(threadID)
	paginatedResume := false
	if r.services.ThreadRouter != nil && r.services.StateRuntime != nil {
		mode, found, modeErr := r.services.ThreadRouter.threadHistoryModeWithRepair(session.ThreadID(threadID))
		if modeErr != nil {
			return modeErr
		}
		paginatedResume = found && strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated))
	}
	activeParams := r.activeTurnParams(threadID)
	response.CWD = ""
	response.Model = ""
	response.ModelProvider = ""
	if activeParams != nil {
		response.CWD = strings.TrimSpace(activeParams.CWD)
		response.Model = strings.TrimSpace(activeParams.Model)
		response.ModelProvider = strings.TrimSpace(providerFromTurnStart(activeParams))
	}
	response.CWD = firstNonEmpty(response.CWD, strings.TrimSpace(record.Metadata.CWD))
	response.Model = firstNonEmpty(response.Model, strings.TrimSpace(record.Metadata.Model))
	response.ModelProvider = firstNonEmpty(response.ModelProvider, strings.TrimSpace(record.Metadata.ModelProvider))
	if !params.ExcludeTurns {
		if paginatedResume {
			turns, loadErr := r.services.ThreadRouter.loadPaginatedThreadFullTurnsWithOptions(threadID, &turnsResponseOptions{
				LoadedStatus: loadedStatus, HasLiveRunningThread: true,
			})
			if loadErr != nil {
				return loadErr
			}
			response.Thread.Turns = turns
		}
		response.Thread.Turns = mergeTurnHistoryWithActiveTurn(response.Thread.Turns, *activeTurnFull)
	}
	if params.InitialTurnsPage != nil {
		if paginatedResume {
			page, pageErr := r.paginatedRunningResumeInitialTurnsPage(threadID, params.InitialTurnsPage, *activeTurnPage, loadedStatus)
			if pageErr != nil {
				return pageErr
			}
			response.InitialTurnsPage = page
		} else {
			page, pageErr := buildTurnsResponse(record, &ThreadTurnsListParams{
				ThreadID:      threadID,
				Limit:         params.InitialTurnsPage.Limit,
				SortDirection: params.InitialTurnsPage.SortDirection,
				ItemsView:     params.InitialTurnsPage.ItemsView,
			}, &turnsResponseOptions{ActiveTurn: activeTurnPage, LoadedStatus: loadedStatus})
			if pageErr != nil {
				return pageErr
			}
			response.InitialTurnsPage = page
		}
	}
	return nil
}

func (r *RuntimeRouter) paginatedRunningResumeInitialTurnsPage(threadID string, params *ThreadInitialPageParams, activeTurn Turn, loadedStatus ThreadStatus) (*TurnsPage, error) {
	options := &turnsResponseOptions{LoadedStatus: loadedStatus, HasLiveRunningThread: true}
	page, err := r.services.ThreadRouter.buildPaginatedResumeInitialTurnsPage(threadID, params, options)
	if err != nil {
		return nil, err
	}
	pageSize := threadTurnsDefaultLimit
	if params.Limit != nil {
		pageSize = *params.Limit
	}
	if pageSize < 1 {
		pageSize = 1
	}
	if pageSize > threadTurnsMaxLimit {
		pageSize = threadTurnsMaxLimit
	}
	sortDirection := params.SortDirection
	if sortDirection == "" {
		sortDirection = SortDesc
	}
	// Rust #58751: only load and merge the active turn when it belongs in the
	// requested initial page. An ascending page that is already full points at
	// older turns, so prepending the live turn would push one out of the page.
	if !resumeActiveTurnBelongsInInitialPage(page, sortDirection, pageSize, activeTurn.ID) {
		normalizeThreadTurnsStatus(page.Data, loadedStatus, true)
		return page, nil
	}
	activeInPage := turnsPageHasTurn(page, activeTurn.ID)
	if sortDirection == SortDesc && !activeInPage {
		if pageSize == 1 {
			page.NextCursor = cloneString(page.BackwardsCursor)
			page.Data = []Turn{}
		} else {
			reservedLimit := pageSize - 1
			page, err = r.services.ThreadRouter.buildPaginatedResumeInitialTurnsPage(threadID, &ThreadInitialPageParams{
				Limit: &reservedLimit, SortDirection: params.SortDirection, ItemsView: params.ItemsView,
			}, options)
			if err != nil {
				return nil, err
			}
		}
	}
	activeItems := []Turn{activeTurn}
	applyTurnItemsView(activeItems, params.ItemsView)
	active := activeItems[0]
	page.Data = removeTurnByID(page.Data, active.ID)
	if sortDirection == SortDesc {
		page.Data = append([]Turn{active}, page.Data...)
	} else {
		page.Data = append(page.Data, active)
	}
	normalizeThreadTurnsStatus(page.Data, loadedStatus, true)
	return page, nil
}

// resumeActiveTurnBelongsInInitialPage mirrors Rust #58751's active-page gate:
// descending pages always lead with the live turn, while an ascending page only
// carries it when the prepared page already contains it or the page is the
// final, underfilled one.
func resumeActiveTurnBelongsInInitialPage(page *TurnsPage, sortDirection SortDirection, pageSize int, activeTurnID string) bool {
	if sortDirection != SortAsc {
		return true
	}
	if page == nil {
		return true
	}
	if page.NextCursor == nil && len(page.Data) < pageSize {
		return true
	}
	return turnsPageHasTurn(page, activeTurnID)
}

func turnsPageHasTurn(page *TurnsPage, turnID string) bool {
	if page == nil {
		return false
	}
	for i := range page.Data {
		if page.Data[i].ID == turnID {
			return true
		}
	}
	return false
}

func removeTurnByID(turns []Turn, turnID string) []Turn {
	result := make([]Turn, 0, len(turns))
	for _, turn := range turns {
		if turn.ID != turnID {
			result = append(result, turn)
		}
	}
	return result
}

func (r *RuntimeRouter) markThreadResumeSessionStartSource(result any, request *Request) {
	if r == nil || request == nil {
		return
	}
	response, ok := result.(*ThreadResumeResponse)
	if !ok || response == nil || response.Thread == nil {
		return
	}
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return
	}
	if threadID := strings.TrimSpace(params.ThreadID); threadID != "" && r.activeRuntimeTurnSnapshot(threadID) != nil {
		return
	}
	_ = r.markThreadPendingSessionStartSource(response.Thread.ID, SessionStartSourceResume)
}

func (r *RuntimeRouter) persistThreadRecordRuntimeWorkspaceRoots(threadID string, roots []string) error {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return err
	}
	extra := cloneAnyMap(record.Metadata.Extra)
	if len(roots) > 0 && extra == nil {
		extra = map[string]any{}
	}
	if len(roots) > 0 {
		extra["runtime_workspace_roots"] = append([]string(nil), roots...)
	} else if len(extra) > 0 {
		delete(extra, "runtime_workspace_roots")
	} else {
		return nil
	}
	if runtimeRecordEphemeral(record) {
		record.Metadata.Extra = extra
		r.saveEphemeralThreadRecord(record)
		return nil
	}
	_, err = r.runtimeUpdateThreadMetadata(session.ThreadID(threadID), &session.MetadataPatch{Extra: extra}, true)
	return err
}

func (r *RuntimeRouter) validateTurnStartEnvironments(params *turn.TurnStartParams) error {
	if params == nil {
		return nil
	}
	return r.validateTurnEnvironmentSelections(params.Environments)
}

func (r *RuntimeRouter) validateThreadStartEnvironments(params *ThreadStartParams) error {
	if params == nil {
		return nil
	}
	return r.validateTurnEnvironmentSelections(params.Environments)
}

func (r *RuntimeRouter) validateTurnEnvironmentSelections(environments []map[string]any) error {
	if len(environments) == 0 {
		return nil
	}
	manager := r.requireEnvironment()
	seen := make(map[string]bool, len(environments))
	for i := range environments {
		environmentID := selectionEnvironmentID(environments[i])
		if environmentID == "" {
			return jsonRPCInvalidRequest("environmentId is required")
		}
		if seen[environmentID] {
			return jsonRPCInvalidRequest(fmt.Sprintf("duplicate turn environment id `%s`", environmentID))
		}
		seen[environmentID] = true
		cwd := firstNonEmpty(
			threadItemStringFromAnyMap(environments[i], "cwd"),
			threadItemStringFromAnyMap(environments[i], "CWD"),
		)
		cwd = strings.TrimSpace(cwd)
		if !isAbsoluteAppPath(cwd) {
			return jsonRPCInvalidRequest(fmt.Sprintf("invalid cwd for environment `%s`: path `%s` does not use absolute POSIX or Windows path syntax", environmentID, cwd))
		}
		if len(cwd) > 8*1024 {
			return jsonRPCInvalidRequest("turn environment working directory exceeds the maximum size")
		}
		if _, ok := manager.Record(environmentID); !ok {
			return jsonRPCInvalidRequest(fmt.Sprintf("unknown turn environment id `%s`", environmentID))
		}
		normalizedConfig, err := validateEnvironmentSelectionConfig(environmentID, environments[i])
		if err != nil {
			return jsonRPCInvalidRequest(fmt.Sprintf("invalid environment configuration for `%s`: %v", environmentID, err))
		}
		if normalizedConfig == nil {
			delete(environments[i], "config")
		} else {
			environments[i]["config"] = normalizedConfig
		}
	}
	return nil
}

func isAbsoluteAppPath(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	if strings.HasPrefix(value, "/") || strings.HasPrefix(value, `\`) {
		return true
	}
	return len(value) >= 3 && asciiLetter(value[0]) && value[1] == ':' && (value[2] == '/' || value[2] == '\\')
}

func asciiLetter(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= 'a' && value <= 'z')
}

func turnStartSandboxPolicyPresent(policy any) bool {
	if policy == nil {
		return false
	}
	value := reflect.ValueOf(policy)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return !value.IsNil()
	default:
		return true
	}
}

func turnStartSettingsUpdateParams(params *turn.TurnStartParams) (*SettingsUpdateParams, bool) {
	if params == nil {
		return nil, false
	}
	update := &SettingsUpdateParams{ThreadID: strings.TrimSpace(params.ThreadID)}
	hasUpdate := false
	if params.Permissions != nil {
		update.Permissions = cloneString(params.Permissions)
		hasUpdate = true
	}
	// Rust #44905: a supplied disabled-plugin list replaces the saved selection;
	// an empty list clears it.
	if params.DisabledPluginIDs != nil {
		update.DisabledPluginIDs = params.DisabledPluginIDs
		hasUpdate = true
	}
	if policy, ok := parseTurnApprovalPolicy(params.ApprovalPolicy); ok {
		value := string(policy)
		update.ApprovalPolicy = &value
		hasUpdate = true
	}
	if params.ApprovalsReviewer != nil && strings.TrimSpace(*params.ApprovalsReviewer) != "" {
		update.ApprovalsReviewer = cloneString(params.ApprovalsReviewer)
		hasUpdate = true
	}
	if sandboxPolicy, err := parseTurnSandboxPolicy(params.SandboxPolicy); err == nil && sandboxPolicy != nil {
		value := string(sandboxPolicy.Kind)
		update.SandboxPolicy = &value
		hasUpdate = true
	}
	if cwd := strings.TrimSpace(params.CWD); cwd != "" {
		update.CWD = &cwd
		hasUpdate = true
	}
	if modelID := strings.TrimSpace(params.Model); modelID != "" {
		update.Model = &modelID
		hasUpdate = true
	}
	if params.ServiceTierSet || params.ServiceTier != nil {
		update.ServiceTier = &ThreadExtraOptionalString{Set: true, Value: cloneString(params.ServiceTier)}
		hasUpdate = true
	}
	if params.Effort != nil {
		update.Effort = cloneString(params.Effort)
		hasUpdate = true
	}
	if params.Summary != nil {
		update.Summary = cloneString(params.Summary)
		hasUpdate = true
	}
	if params.CollaborationMode != nil {
		update.CollaborationMode = cloneAnyMap(params.CollaborationMode)
		hasUpdate = true
	}
	if params.Personality != nil {
		update.Personality = cloneString(params.Personality)
		hasUpdate = true
	}
	return update, hasUpdate
}

func threadResumeSettingsUpdateParams(params *ThreadResumeParams, threadID string) (*SettingsUpdateParams, bool) {
	if params == nil {
		return nil, false
	}
	update := &SettingsUpdateParams{ThreadID: strings.TrimSpace(threadID)}
	if update.ThreadID == "" {
		return nil, false
	}
	hasUpdate := false
	if cwd := stringPtrValue(params.CWD); cwd != "" {
		update.CWD = &cwd
		hasUpdate = true
	}
	if modelID := stringPtrValue(params.Model); modelID != "" {
		update.Model = &modelID
		hasUpdate = true
	}
	if params.ServiceTierSet || params.ServiceTier != nil {
		update.ServiceTier = &ThreadExtraOptionalString{Set: true, Value: cloneString(params.ServiceTier)}
		hasUpdate = true
	}
	if params.Personality != nil {
		update.Personality = cloneString(params.Personality)
		update.PersonalitySet = true
		hasUpdate = true
	}
	if params.RequestCountry != nil {
		update.RequestCountry = cloneString(params.RequestCountry)
		hasUpdate = true
	}
	return update, hasUpdate
}

func (r *RuntimeRouter) applyTurnStartSettingsUpdate(params *SettingsUpdateParams) {
	if r == nil || params == nil {
		return
	}
	// Rust #44905: a turn-start override is a saved thread setting. Rust #40645
	// routes both standalone and turn-start writes through the same committed
	// snapshot path.
	if _, _, err := r.commitThreadSettingsUpdateWithReceipt(params, params.DisabledPluginIDs != nil, "", false, false); err == nil {
		// Rust applies the turn-start settings snapshot to the rollout as well,
		// which carries the runtime workspace roots from #43848.
		r.checkpointThreadSettings(params.ThreadID)
	}
}

// commitThreadSettingsUpdate commits one settings write and publishes the
// snapshot that this write committed, rather than reading a state a concurrent
// update may already have replaced (Rust #40645 SessionSettingsCommit).
func (r *RuntimeRouter) commitThreadSettingsUpdate(params *SettingsUpdateParams, persist bool) (*SettingsUpdateResponse, error) {
	return r.commitThreadSettingsUpdateWithConnection(params, persist, "", false)
}

// commitThreadSettingsUpdateWithConnection optionally defers the applied
// notification until the transport has written the request response.
func (r *RuntimeRouter) commitThreadSettingsUpdateWithConnection(params *SettingsUpdateParams, persist bool, connectionID string, deferNotification bool) (*SettingsUpdateResponse, error) {
	return r.commitThreadSettingsUpdateContext(context.Background(), params, persist, connectionID, deferNotification)
}

func (r *RuntimeRouter) commitThreadSettingsUpdateContext(ctx context.Context, params *SettingsUpdateParams, persist bool, connectionID string, deferNotification bool) (*SettingsUpdateResponse, error) {
	response, receipt, err := r.commitThreadSettingsUpdateWithReceipt(params, persist, connectionID, deferNotification, true)
	if err != nil {
		return nil, err
	}
	if err := r.waitHostServiceTier(ctx, receipt); err != nil {
		return nil, err
	}
	return response, nil
}

func (r *RuntimeRouter) commitThreadSettingsUpdateWithReceipt(params *SettingsUpdateParams, persist bool, connectionID string, deferNotification bool, hostAcceptanceInReply bool) (*SettingsUpdateResponse, *ServiceTierAcceptance, error) {
	if r == nil || params == nil {
		return nil, nil, nil
	}
	// Capture permission normalization before any settings are published. Work
	// on a copy so callers can reuse compatibility input for previews (#61134).
	normalized := *params
	if params.Permissions != nil {
		settings := r.threadSettingsForTurn(params.ThreadID)
		if settings == nil {
			settings = &Settings{}
		}
		currentProfile, currentErr := r.permissionProfileForSettingsPreservation(params.ThreadID, settings)
		if currentErr != nil {
			return nil, nil, currentErr
		}
		settings.ActivePermissionProfile = cloneString(params.Permissions)
		settings.normalizedPermissionProfile = nil
		if params.CWD != nil {
			if params.RuntimeWorkspaceRoots == nil {
				settings.RuntimeWorkspaceRoots = retargetRuntimeWorkspaceRoots(settings.RuntimeWorkspaceRoots, settings.CWD, *params.CWD)
			}
			settings.CWD = *params.CWD
		}
		if params.RuntimeWorkspaceRoots != nil {
			settings.RuntimeWorkspaceRoots = append([]string{}, params.RuntimeWorkspaceRoots...)
		}
		profile, err := r.subscribedIdlePermissionProfile(params.ThreadID, settings)
		if err != nil {
			return nil, nil, err
		}
		raw, err := sandbox.RuntimePermissionProfileJSON(*profile)
		if err != nil {
			return nil, nil, err
		}
		if currentProfile != nil {
			merged, err := sandbox.PreserveDeniedReads(*profile, *currentProfile)
			if err != nil {
				return nil, nil, err
			}
			raw, err = sandbox.RuntimePermissionProfileJSON(*merged)
			if err != nil {
				return nil, nil, err
			}
		}
		normalized.normalizedPermissionProfile = json.RawMessage(raw)
	}
	if params.SandboxPolicy != nil && params.Permissions == nil {
		record, _ := r.threadRecord(session.ThreadID(strings.TrimSpace(params.ThreadID)), false, false)
		profile, err := r.normalizeThreadLegacySettings(params, record)
		if err != nil {
			return nil, nil, err
		}
		normalized.normalizedPermissionProfile = profile
	}
	params = &normalized
	if err := r.resolveThreadSettingsEnvironments(params); err != nil {
		return nil, nil, err
	}
	service := r.requireThreadExtras()
	// Rust #59111: an incoming settings write is normalized against the latest
	// provider catalog before it is committed and persisted.
	r.normalizeChatSettingsUpdate(params)
	response, committed, receipt, err := r.commitSettingsWithHostTier(service, params, hostAcceptanceInReply)
	if err != nil {
		return nil, nil, err
	}
	if persist {
		if err := r.persistThreadSettingsUpdate(params, committed); err != nil {
			return nil, nil, err
		}
	}
	if r.mcpRuntimes != nil {
		r.mcpRuntimes.invalidateThread(params.ThreadID)
	}
	r.prewarmMCPThread(params.ThreadID)
	if committed != nil {
		if environments := r.threadSettingsEnvironmentsForNotification(params); environments != nil {
			committed.Environments = environments
		}
		notification := &SettingsUpdatedNotification{
			ThreadID:       strings.TrimSpace(params.ThreadID),
			ThreadSettings: *committed,
		}
		if deferNotification {
			r.emitDeferredNotification(connectionID, NotificationThreadSettingsUpdated, notification)
		} else {
			r.notify(NotificationThreadSettingsUpdated, notification)
		}
	}
	return response, receipt, nil
}

func (r *RuntimeRouter) prepareTurnStartParams(params *turn.TurnStartParams) error {
	if r == nil || params == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), false, false)
	if err != nil {
		return err
	}
	if runtimeRecordIsSubagent(record) {
		// Rust 95aada11c4 (#38205): delegated sessions always run with the
		// `never` approval policy (the delegate config is pinned with
		// Constrained::allow_only(Never)). Approval-requiring commands, MCP
		// tool calls and escalations are denied within the delegate instead of
		// being forwarded to the parent session.
		params.ApprovalPolicy = sandbox.ApprovalNever
		// Rust #52659 build_agent_shared_config: the opt-in feature clears
		// inherited context-window and auto-compaction overrides so a subagent
		// uses its model's defaults. Applying it at every subagent turn covers
		// fresh spawns, resumes and follow-up input.
		params.Config = r.applySubagentDefaultContextLimits(params)
	}
	settings := r.threadSettingsForTurn(params.ThreadID)
	if strings.TrimSpace(params.CWD) == "" {
		params.CWD = firstNonEmpty(threadSettingsCWD(settings), strings.TrimSpace(record.Metadata.CWD))
	}
	if strings.TrimSpace(params.Model) == "" {
		params.Model = firstNonEmpty(threadSettingsModel(settings), strings.TrimSpace(record.Metadata.Model))
	}
	applyThreadSettingsToTurnStartParams(params, settings)
	applyThreadSettingsEnvironmentConfigToTurnStartParams(params, settings)
	applyCollaborationModeToTurnStartParams(params)
	// Rust #44655: activate this task's plugin selection for the runtime. A
	// pending settings change takes effect on the next task, not this one.
	r.activateThreadDisabledPluginIDs(params, record)
	if strings.TrimSpace(params.Originator) == "" {
		params.Originator = strings.TrimSpace(record.Metadata.Originator)
	}
	if params.Config == nil {
		params.Config = map[string]any{}
	}
	params.Config = mergeTurnConfigOverrides(threadRecordConfigOverrides(record), params.Config)
	// Rust #59111: normalize incoming choices before this turn captures them.
	normalizeTurnStartChatSettings(params.Config, r.modelInfoForRuntime(strings.TrimSpace(params.Model)))
	if len(params.DynamicTools) == 0 {
		params.DynamicTools = dynamicToolsFromRecordMetadata(record.Metadata)
	}
	params.ExperimentalRawEvents = threadRecordExperimentalRawEvents(record)
	// Rust #44675: reload global AGENTS.md instructions at each turn boundary so
	// edits take effect during an active session.
	r.refreshThreadGlobalInstructions(params, record)
	if params.BaseInstructions == nil && strings.TrimSpace(record.Metadata.BaseInstructions) != "" && !r.baseInstructionsAreModelGenerated(record) {
		params.BaseInstructions = cloneString(&record.Metadata.BaseInstructions)
	} else if params.BaseInstructions == nil && boolFromMap(record.Metadata.Extra, "suppress_model_instructions") {
		empty := ""
		params.BaseInstructions = &empty
	}
	if strings.TrimSpace(providerFromTurnStart(params)) == "" && strings.TrimSpace(record.Metadata.ModelProvider) != "" {
		params.Config["model_provider"] = strings.TrimSpace(record.Metadata.ModelProvider)
	}
	// Rust #39153: restore the thread's persisted active permission profile on
	// cold resumes and forks so the thread does not fall back to the current
	// configured default.
	if params.Permissions == nil && strings.TrimSpace(record.Metadata.ActivePermissionProfile) != "" {
		value := strings.TrimSpace(record.Metadata.ActivePermissionProfile)
		params.Permissions = &value
	}
	applyPersistedPermissionProfileToTurnParams(record, params)
	return nil
}

// applySubagentDefaultContextLimits mirrors Rust #52659: when
// features.subagent_default_context_limits is enabled, nil out the shared
// model_context_window and model_auto_compact_token_limit overrides for a
// subagent turn. A nil override reads back as the model default.
func (r *RuntimeRouter) applySubagentDefaultContextLimits(params *turn.TurnStartParams) map[string]any {
	if r == nil || params == nil {
		return nil
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil || !features.Enabled(cfg.FeatureSettings(), "subagent_default_context_limits") {
		return params.Config
	}
	overrides := cloneAnyMap(params.Config)
	if overrides == nil {
		overrides = map[string]any{}
	}
	overrides["model_context_window"] = nil
	overrides["model_auto_compact_token_limit"] = nil
	return overrides
}

// activateThreadDisabledPluginIDs records the plugin selection the admitted task
// runs with, preferring an explicit turn override and otherwise the thread's
// persisted selection (Rust #44655).
func (r *RuntimeRouter) activateThreadDisabledPluginIDs(params *turn.TurnStartParams, record *session.Record) {
	if r == nil || params == nil || r.services.ThreadExtras == nil {
		return
	}
	if strings.TrimSpace(params.ThreadID) == "" {
		return
	}
	var ids []string
	if params.DisabledPluginIDs != nil {
		ids = append([]string{}, (*params.DisabledPluginIDs)...)
	} else if record != nil {
		ids = stringSliceFromAny(record.Metadata.Extra["disabled_plugin_ids"])
	}
	r.services.ThreadExtras.SetActiveDisabledPluginIDs(params.ThreadID, ids)
}

func (r *RuntimeRouter) baseInstructionsAreModelGenerated(record *session.Record) bool {
	if record == nil || strings.TrimSpace(record.Metadata.BaseInstructions) == "" {
		return false
	}
	value := record.Metadata.BaseInstructionsProvenance
	if value != nil {
		return strings.EqualFold(strings.TrimSpace(value.Type), session.BaseInstructionsProvenanceModel)
	}
	info := r.modelInfoForRuntime(strings.TrimSpace(record.Metadata.Model))
	if info == nil {
		return false
	}
	personality := ""
	if overrides := threadRecordConfigOverrides(record); overrides != nil {
		personality = strings.TrimSpace(stringFromAny(firstMapValue(overrides, "personality")))
	}
	return record.Metadata.BaseInstructions == info.ModelInstructions(personality)
}

// applyThreadSettingsEnvironmentConfigToTurnStartParams applies permission-profile and
// workspace-root settings persisted by thread/settings.update to future turns, mirroring
// Rust's permission profile updates flowing into the next turn's environment config.
// Explicit turn-start values always win; the currently active turn keeps its own snapshot.
func applyThreadSettingsEnvironmentConfigToTurnStartParams(params *turn.TurnStartParams, settings *Settings) {
	if params == nil || settings == nil {
		return
	}
	if params.Permissions == nil && !turnStartSandboxPolicyPresent(params.SandboxPolicy) {
		if settings.ActivePermissionProfile != nil {
			params.Permissions = cloneString(settings.ActivePermissionProfile)
			// A live inherited selection has already been admitted. Explicit
			// request selections never enter this branch.
			if params.CWD == settings.CWD && len(params.Environments) == 0 && (params.RuntimeWorkspaceRoots == nil || slices.Equal(params.RuntimeWorkspaceRoots, settings.RuntimeWorkspaceRoots)) {
				params.InheritedPermissionProfileID = *settings.ActivePermissionProfile
				params.InheritedPermissionProfileJSON = string(settings.normalizedPermissionProfile)
				params.InheritedPermissionProfileCWD = params.CWD
				roots := params.RuntimeWorkspaceRoots
				if roots == nil {
					roots = settings.RuntimeWorkspaceRoots
				}
				params.InheritedPermissionProfileRoots = append([]string(nil), roots...)
			}
		} else if len(settings.normalizedPermissionProfile) > 0 {
			// The admitted canonical snapshot includes inherited denials that
			// cannot be represented by the legacy mode string (#61134).
			if profile, err := sandbox.ParseRuntimePermissionProfileJSON(string(settings.normalizedPermissionProfile)); err == nil {
				params.PersistedPermissionProfile = profile
			}
		} else if strings.TrimSpace(settings.SandboxPolicy) != "" {
			params.SandboxPolicy = settings.SandboxPolicy
		}
	}
	if params.RuntimeWorkspaceRoots == nil && len(settings.RuntimeWorkspaceRoots) > 0 {
		params.RuntimeWorkspaceRoots = append([]string(nil), settings.RuntimeWorkspaceRoots...)
	}
}

func (r *RuntimeRouter) threadSettingsForTurn(threadID string) *Settings {
	if r == nil || r.services.ThreadExtras == nil {
		return nil
	}
	return r.services.ThreadExtras.Settings(threadID)
}

// requestCountryForThread returns the saved trusted host country that future
// turns on this thread send on Codex-backend Responses requests (Rust #61535).
func (r *RuntimeRouter) requestCountryForThread(threadID string) protocol.RequestCountry {
	threadID = strings.TrimSpace(threadID)
	if settings := r.threadSettingsForTurn(threadID); settings != nil && !settings.RequestCountry.IsOmitted() {
		return settings.RequestCountry
	}
	// A spawned child or prediction fork inherits the parent step's country
	// before it materializes its own settings, so the record carries the
	// inherited default (Rust #61535 start_thread request_country).
	if r != nil && threadID != "" {
		if record, err := r.threadRecord(session.ThreadID(threadID), false, false); err == nil && record != nil {
			if raw := strings.TrimSpace(stringFromMap(record.Metadata.Extra, requestCountryExtraKey)); raw != "" {
				if country, parseErr := protocol.ParseRequestCountry(raw); parseErr == nil {
					return country
				}
			}
		}
	}
	return protocol.RequestCountry{}
}

// requestCountryExtraKey stores a thread's inherited trusted host country on
// its persisted record so children and forks keep the parent step's value
// without materializing a full settings snapshot (Rust #61535).
const requestCountryExtraKey = "request_country"

// requestCountryExtraValue renders a country for record storage; the explicit
// unknown country is preserved as `XX`.
func requestCountryExtraValue(country protocol.RequestCountry) string {
	if code, ok := country.KnownCountry(); ok {
		return code
	}
	if country.IsOmitted() {
		return ""
	}
	return `XX`
}

// capturedRequestCountryForTurn returns the request country captured by the
// active turn's current sampling step (Rust step_settings.request_country,
// #61535). A live turn/settings update therefore reaches the next step, while
// the thread default stays untouched.
func (r *RuntimeRouter) capturedRequestCountryForTurn(threadID, turnID string) protocol.RequestCountry {
	if r == nil {
		return protocol.RequestCountry{}
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if active := r.activeRuntimeTurnStateSnapshot(threadID, turnID); active != nil &&
		active.RunConfig != nil && !active.RunConfig.RequestCountry.IsOmitted() {
		return active.RunConfig.RequestCountry
	}
	return r.requestCountryForThread(threadID)
}

// capturedRequestCountryForThread snapshots the live parent setting for forks
// and agent spawns that inherit the issuing step's captured settings
// (Rust #61535 fork_options_from_parent / SpawnAgentOptions).
func (r *RuntimeRouter) capturedRequestCountryForThread(threadID string) protocol.RequestCountry {
	if r == nil {
		return protocol.RequestCountry{}
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return protocol.RequestCountry{}
	}
	if r.threads != nil {
		if active := r.threads.ActiveTurn(threadID); active != nil &&
			active.RunConfig != nil && !active.RunConfig.RequestCountry.IsOmitted() {
			return active.RunConfig.RequestCountry
		}
	}
	return r.requestCountryForThread(threadID)
}

// requestCountryForTurn applies an explicit turn-start country to the thread
// default (Rust #61535). An invalid value was already rejected with the
// request, so it falls back to the saved default here.
func requestCountryForTurn(saved protocol.RequestCountry, params *turn.TurnStartParams) protocol.RequestCountry {
	if params == nil || params.RequestCountry == nil {
		return saved
	}
	country, err := protocol.ParseRequestCountry(*params.RequestCountry)
	if err != nil {
		return saved
	}
	return country
}

// threadDisabledPluginIDs returns the thread's saved disabled-plugin selection,
// preferring the live settings and falling back to the persisted record
// snapshot so resume/fork restore it (Rust #44905).
func (r *RuntimeRouter) threadDisabledPluginIDs(threadID string) []string {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	// The active runtime uses the last admitted task's selection, so a pending
	// settings change cannot alter a running turn (Rust #44655).
	if r.services.ThreadExtras != nil {
		if active, ok := r.services.ThreadExtras.ActiveDisabledPluginIDs(threadID); ok {
			return active
		}
	}
	record, err := r.threadRecord(session.ThreadID(threadID), false, false)
	if err == nil && record != nil && record.Metadata.Extra != nil {
		if raw, present := record.Metadata.Extra["disabled_plugin_ids"]; present {
			return stringSliceFromAny(raw)
		}
	}
	if settings := r.threadSettingsForTurn(threadID); settings != nil && settings.DisabledPluginIDs != nil {
		return append([]string{}, settings.DisabledPluginIDs...)
	}
	return nil
}

func applyThreadSettingsToTurnStartParams(params *turn.TurnStartParams, settings *Settings) {
	if params == nil || settings == nil {
		return
	}
	if !params.ServiceTierSet && params.ServiceTier == nil && settings.ServiceTier != nil {
		params.ServiceTier = cloneString(settings.ServiceTier)
	}
	if params.Effort == nil && settings.Effort != nil {
		params.Effort = cloneString(settings.Effort)
	}
	if params.Summary == nil && settings.Summary != nil {
		params.Summary = cloneString(settings.Summary)
	}
	if params.CollaborationMode == nil && settings.CollaborationMode != nil {
		params.CollaborationMode = cloneAnyMap(settings.CollaborationMode)
	}
	if params.Personality == nil && settings.Personality != nil {
		params.Personality = cloneString(settings.Personality)
		params.PersonalitySet = settings.PersonalitySet
	}
	// Rust #44905: a saved disabled-plugin selection is carried into the turn
	// unless the caller supplied its own list.
	if params.DisabledPluginIDs == nil && settings.DisabledPluginIDs != nil {
		values := append([]string{}, settings.DisabledPluginIDs...)
		params.DisabledPluginIDs = &values
	}
}

func applyCollaborationModeToTurnStartParams(params *turn.TurnStartParams) {
	if params == nil || params.CollaborationMode == nil {
		return
	}
	settings := collaborationModeSettings(params.CollaborationMode)
	if len(settings) == 0 {
		return
	}
	if modelID := strings.TrimSpace(stringFromAny(firstMapValue(settings, "model"))); modelID != "" {
		params.Model = modelID
	}
	if effort := strings.TrimSpace(stringFromAny(firstMapValue(settings, "reasoning_effort", "reasoningEffort"))); effort != "" {
		params.Effort = &effort
	}
}

func collaborationModeSettings(mode map[string]any) map[string]any {
	if mode == nil {
		return nil
	}
	raw := firstMapValue(mode, "settings")
	if settings, ok := raw.(map[string]any); ok {
		return settings
	}
	data, err := json.Marshal(raw)
	if err != nil || len(data) == 0 || string(data) == "null" {
		return nil
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil
	}
	return settings
}

func threadRecordConfigOverrides(record *session.Record) map[string]any {
	if record == nil || record.Metadata.Extra == nil {
		return nil
	}
	raw, ok := record.Metadata.Extra["config"]
	if !ok || raw == nil {
		return nil
	}
	if values, ok := raw.(map[string]any); ok {
		return cloneAnyMap(values)
	}
	data, err := json.Marshal(raw)
	if err != nil || len(data) == 0 || string(data) == "null" {
		return nil
	}
	var values map[string]any
	if err := json.Unmarshal(data, &values); err != nil {
		return nil
	}
	return cloneAnyMap(values)
}

func mergeTurnConfigOverrides(threadConfig map[string]any, turnConfig map[string]any) map[string]any {
	if len(threadConfig) == 0 && len(turnConfig) == 0 {
		return map[string]any{}
	}
	merged := map[string]any{}
	for key, value := range threadConfig {
		merged[key] = value
	}
	for key, value := range turnConfig {
		merged[key] = value
	}
	return merged
}

func threadSettingsCWD(settings *Settings) string {
	if settings == nil {
		return ""
	}
	return strings.TrimSpace(settings.CWD)
}

func threadSettingsModel(settings *Settings) string {
	if settings == nil {
		return ""
	}
	return strings.TrimSpace(settings.Model)
}

func dynamicToolsFromRecordMetadata(metadata session.Metadata) []turn.DynamicToolSpec {
	if len(metadata.DynamicTools) > 0 {
		data, err := json.Marshal(metadata.DynamicTools)
		if err == nil {
			var tools []turn.DynamicToolSpec
			if err := json.Unmarshal(data, &tools); err == nil {
				return tools
			}
		}
	}
	return dynamicToolsFromMetadata(metadata.Extra)
}

func dynamicToolsFromMetadata(extra map[string]any) []turn.DynamicToolSpec {
	if extra == nil {
		return nil
	}
	raw, ok := extra["dynamic_tools"]
	if !ok {
		raw = extra["dynamicTools"]
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var tools []turn.DynamicToolSpec
	if err := json.Unmarshal(data, &tools); err != nil {
		return nil
	}
	return tools
}

// effectiveConfigForSessionTelemetry resolves the effective config the
// session-start telemetry reads, or nil when it cannot be read.
func (r *RuntimeRouter) effectiveConfigForSessionTelemetry() *config.Config {
	if r == nil || r.services.Config == nil {
		return nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return nil
	}
	return config.NewConfigFromRead(read)
}

func (r *RuntimeRouter) handleTurnSteer(request *Request) (*turn.TurnSteerResponse, error) {
	params, err := decodeTurnSteerParams(request)
	if err != nil {
		return nil, err
	}
	// Rust #49262: a steer joins the accepted turn's trace on `codex.turn_input`.
	inputSpan := r.startTurnInputSpan(r.openRequestSpan(request), params.ThreadID)
	acceptedTurnID := ""
	defer func() { endTurnInputSpan(inputSpan, acceptedTurnID) }()
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	// Rust #44944: steer shares the retained-provider check with turn/start.
	if err := r.checkThreadModelProviderForID(params.ThreadID); err != nil {
		return nil, err
	}
	connectionID := request.normalizedConnectionID()
	createdAt := runtimeRouterNow(r).UTC()
	if err := validateTurnUserInputImageURLs(params.Input); err != nil {
		return nil, err
	}
	// Rust #61962: capture client local attachments on the submitting host
	// before the steer joins the turn's pending input.
	params.Input = turn.ResolveTurnUserInputs(params.Input)
	captureTurnSteerDictation(params)
	response, err := r.requireTurns().Steer(params)
	if err != nil {
		r.emitCodexTurnSteerAnalyticsEvent(context.Background(), connectionID, params, nil, telemetry.TurnSteerResultRejected, turnSteerAnalyticsRejectionReason(err), createdAt)
		return nil, turnSteerRuntimeError(err)
	}
	acceptedTurnID = response.TurnID
	// Rust #65315: an accepted steer links the request's input span to the span of
	// the turn it updates, so a steer that arrives in its own trace still points at
	// that turn. Go traces a thread's turns under the thread's live `session_loop`
	// span, so it is the link target here; an initial submission and a rejected or
	// stale steer add no link.
	if link, ok := telemetry.CaptureSpanLink(r.threadSessionSpan(params.ThreadID)); ok {
		inputSpan.AddLink(link)
	}
	r.noteAcceptedTurnDictation(params.ThreadID, response.TurnID, params.UsedDictation)
	// Rust reports the steered user input like a turn start
	// (SessionTelemetry::user_prompt).
	r.emitUserPromptRecords(context.Background(), params.ThreadID, params.Prompt, params.Input)
	r.updateActiveTurnApprovalsReviewer(params)
	// Rust #41924: an accepted steer seals the live transcript before its user
	// message is recorded.
	r.sealRealtimeUserInput(params.ThreadID, params.Prompt)
	noticeEnabled := r.imageResizeNoticeEnabledForSteer(params)
	inputItems, additionalContexts := r.inputItemsFromTurnSteer(params, noticeEnabled)
	if r.hasRuntimeThreadStore() {
		recordedParams := params
		if filtered, rejected := turnUserInputsWithoutUploadedAudio(params.Input); rejected && !r.audioInputSupportedForThread(params.ThreadID) {
			// Rust #58430: the rejected attachment never enters history, while the
			// steered text stays recorded before the turn fails.
			recordedParams.Input = filtered
		}
		items := additionalContextSessionItems(params.ExpectedTurnID, additionalContexts, createdAt)
		var userItem session.Item
		if item, ok := sessionItemFromTurnSteer(recordedParams); ok {
			// Rust #65739: a steered prompt whose non-rejected uploaded audio has
			// no host transcript is rejected before it enters history.
			if err := r.captureUserAudioTranscriptsForPrompt(params.ThreadID, &item); err != nil {
				return nil, err
			}
			userItem = item
			items = append(items, item)
		}
		if len(items) > 0 {
			if _, err := r.runtimeAppendItems(session.ThreadID(params.ThreadID), items); err != nil {
				return nil, err
			}
			_ = r.appendRuntimeRollout(params.ThreadID, items, createdAt)
		}
		if userItem.ID != "" {
			threadItem := BuildThreadItem(userItem)
			r.notify(NotificationItemStarted, &ItemStartedNotification{
				Item:        threadItemPayload(threadItem),
				ThreadID:    params.ThreadID,
				TurnID:      params.ExpectedTurnID,
				StartedAtMS: userItem.CreatedAt.UTC().UnixMilli(),
			})
			r.notify(NotificationItemCompleted, &ItemCompletedNotification{
				Item:          threadItemPayload(threadItem),
				ThreadID:      params.ThreadID,
				TurnID:        params.ExpectedTurnID,
				CompletedAtMS: userItem.CreatedAt.UTC().UnixMilli(),
			})
			r.emitTurnItemCompletedLifecycle(params.ThreadID, params.ExpectedTurnID, threadItem, params.UserInputExtensionData)
		}
	}
	steerMetadata := r.steerClientMetadata(params)
	if len(inputItems) > 0 {
		if len(steerMetadata) > 0 {
			// Rust merges a steer's responsesapi_client_metadata into the turn's
			// metadata state, so the turn's later sampling steps keep reporting
			// it instead of falling back to the turn-start entries.
			r.rememberTurnSteerMetadata(params.ThreadID, params.ExpectedTurnID, steerMetadata)
		}
		// Rust #65370: an accepted steer carries its own attribution, so a handoff
		// from an attested media call names it while typed input stays typed.
		origin := turn.AcceptedSteerOrigin(params.RealtimeHandoffProvenance)
		if err := r.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{
			ThreadID:       params.ThreadID,
			TurnID:         params.ExpectedTurnID,
			InputItems:     inputItems,
			ClientMetadata: steerMetadata,
			Origin:         &origin,
		}); err != nil {
			return nil, err
		}
	}
	r.noteAcceptedTurnSteer(params.ThreadID, params.ExpectedTurnID)
	r.emitCodexTurnSteerAnalyticsEvent(context.Background(), connectionID, params, stringPtrIfNotEmpty(response.TurnID), telemetry.TurnSteerResultAccepted, nil, createdAt)
	return response, nil
}

// rememberTurnSteerMetadata records a steer's request metadata on the active
// turn so every later sampling step reports it (Rust's
// TurnMetadataState::set_responsesapi_client_metadata merge).
func (r *RuntimeRouter) rememberTurnSteerMetadata(threadID string, turnID string, metadata map[string]string) {
	if r == nil || len(metadata) == 0 {
		return
	}
	r.threads.UpdateTurn(strings.TrimSpace(threadID), strings.TrimSpace(turnID), func(active *activeRuntimeTurn) {
		if active == nil || active.RunConfig == nil {
			return
		}
		merged := cloneStringMap(active.RunConfig.ClientMetadata)
		if merged == nil {
			merged = map[string]string{}
		}
		for key, value := range metadata {
			merged[key] = value
		}
		active.RunConfig.ClientMetadata = merged
	})
}

func (r *RuntimeRouter) updateActiveTurnApprovalsReviewer(params *turn.TurnSteerParams) {
	if r == nil || params == nil || params.ApprovalsReviewer == nil {
		return
	}
	reviewer := strings.TrimSpace(*params.ApprovalsReviewer)
	if reviewer == "" {
		return
	}
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: params.ThreadID})
	if err != nil || cfg == nil {
		return
	}
	// Reuse the normal turn-start reviewer resolution so managed/model-required
	// restrictions continue to apply to the live update.
	updatedParams := &turn.TurnStartParams{ThreadID: params.ThreadID, ApprovalsReviewer: &reviewer}
	effectiveReviewer := turnApprovalsReviewerForTurn(cfg, updatedParams)
	r.threads.UpdateTurn(params.ThreadID, params.ExpectedTurnID, func(active *activeRuntimeTurn) {
		if active.Params == nil {
			active.Params = &turn.TurnStartParams{ThreadID: params.ThreadID}
		}
		active.Params.ApprovalsReviewer = &effectiveReviewer
		if active.RunConfig != nil {
			active.RunConfig.ApprovalsReviewer = effectiveReviewer
		}
	})
}

func (r *RuntimeRouter) handleTurnSettingsUpdate(request *Request) (*turn.TurnSettingsUpdateResponse, error) {
	var params turn.TurnSettingsUpdateParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if r.hostTierChild(params.ThreadID) && (params.ServiceTierSet || params.ServiceTier != nil) {
		return nil, jsonRPCInvalidRequest(hostSharedServiceTierOverrideRejection)
	}
	if err := params.Validate(); err != nil {
		return nil, jsonRPCInvalidRequest(err.Error())
	}
	if params.Environments != nil {
		if !request.Internal {
			stripEnvironmentExecutorInstances(params.Environments)
		}
		if err := r.validateTurnEnvironmentSelections(params.Environments); err != nil {
			return nil, jsonRPCInvalidRequest(err.Error())
		}
	}
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	if params.Model != nil || params.Effort != nil || params.Summary != nil || params.ServiceTierSet || params.ServiceTier != nil {
		featureParams := &turn.TurnStartParams{ThreadID: params.ThreadID}
		if active := r.activeRuntimeTurnStateSnapshot(params.ThreadID, params.TurnID); active != nil && active.Params != nil {
			featureParams = active.Params
		}
		cfg, cfgErr := r.effectiveConfigForTurn(featureParams)
		if cfgErr != nil {
			return nil, jsonRPCInvalidRequest("failed to resolve turn settings configuration")
		}
		if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "step_model_switching") {
			return nil, jsonRPCInvalidRequest("turn settings updates require the step_model_switching feature")
		}
	}
	if err := r.validateActiveTurnStepSettings(&params); err != nil {
		return nil, err
	}
	if params.ApprovalsReviewer != nil {
		r.updateActiveTurnApprovalsReviewer(&turn.TurnSteerParams{
			ThreadID:          params.ThreadID,
			ExpectedTurnID:    params.TurnID,
			ApprovalsReviewer: params.ApprovalsReviewer,
		})
	}
	applied := r.updateActiveTurnRuntimeSettings(&params)
	status := turn.TurnSettingsUpdateStatusTargetUnavailable
	if applied {
		status = turn.TurnSettingsUpdateStatusApplied
		if params.Environments != nil {
			// Rust #61820 refreshes the tracker's environment display roots when
			// the turn's environments change, before the next diff is published.
			r.refreshTurnDiffDisplayRoots(params.ThreadID, params.TurnID)
		}
	}
	return &turn.TurnSettingsUpdateResponse{Status: status}, nil
}

func (r *RuntimeRouter) updateActiveTurnRuntimeSettings(params *turn.TurnSettingsUpdateParams) bool {
	if r == nil || params == nil {
		return false
	}
	return r.threads.UpdateTurn(params.ThreadID, params.TurnID, func(active *activeRuntimeTurn) {
		if active == nil {
			return
		}
		if active.Params == nil {
			active.Params = &turn.TurnStartParams{ThreadID: params.ThreadID}
		}
		if params.Model != nil {
			active.Params.Model = strings.TrimSpace(*params.Model)
			if active.RunConfig != nil {
				active.RunConfig.Model = active.Params.Model
			}
		}
		if params.Effort != nil {
			active.Params.Effort = cloneString(params.Effort)
			if active.RunConfig != nil {
				active.RunConfig.ReasoningEffort = strings.TrimSpace(*params.Effort)
			}
		}
		if params.Summary != nil {
			active.Params.Summary = cloneString(params.Summary)
			if active.RunConfig != nil {
				active.RunConfig.ReasoningSummary = strings.TrimSpace(*params.Summary)
			}
		}
		if params.ServiceTierSet || params.ServiceTier != nil {
			tier := ""
			if params.ServiceTier != nil {
				tier = strings.TrimSpace(*params.ServiceTier)
			}
			active.Params.ServiceTier = &tier
			active.Params.ServiceTierSet = true
			if active.RunConfig != nil {
				active.RunConfig.ServiceTier = tier
			}
		}
		if params.Environments != nil {
			environments := params.Environments
			if active.Params.ParentTurnID != "" {
				environments = r.carryEnvironmentExecutorInstances(active.Params.Environments, environments)
			}
			active.Params.Environments = cloneMapSlice(r.captureEnvironmentExecutorInstances(environments))
		}
		if params.RequestCountry != nil {
			if country, err := protocol.ParseRequestCountry(*params.RequestCountry); err == nil {
				active.Params.RequestCountry = cloneString(params.RequestCountry)
				if active.RunConfig != nil {
					active.RunConfig.RequestCountry = country
				}
			}
		}
	})
}

func turnSteerRuntimeError(err error) error {
	if err == nil {
		return nil
	}
	var invalidContext *turn.AdditionalContextValidationError
	switch {
	case errors.Is(err, turn.ErrNoActiveTurnToSteer):
		return jsonRPCInvalidRequest("no active turn to steer")
	case errors.Is(err, turn.ErrExpectedTurnMismatch):
		return jsonRPCInvalidRequest(strings.TrimSpace(err.Error()))
	case errors.Is(err, turn.ErrEmptyTurnSteerInput):
		return jsonRPCInvalidRequest("input must not be empty")
	case errors.As(err, &invalidContext):
		// Rust #57181 maps the core validation failure onto an invalid-request
		// error with the core message.
		return jsonRPCInvalidRequest(invalidContext.Message)
	}
	message := strings.TrimSpace(err.Error())
	if strings.Contains(message, "expectedTurnId must not be empty") {
		return jsonRPCInvalidRequest("expectedTurnId must not be empty")
	}
	return err
}

func (r *RuntimeRouter) handleTurnInterrupt(request *Request) (*turn.TurnInterruptResponse, error) {
	var params turn.TurnInterruptParams
	requestedAtMS := uint64(time.Now().UnixMilli())
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.interruptRuntimeTurn(params.ThreadID, params.TurnID, &requestedAtMS, turnAbortReasonInterrupted)
}

// abortRuntimeTurnForManualCompaction replaces a running turn before a manual
// compaction starts. Rust's `session::handlers::compact` awaits
// `abort_all_tasks(TurnAbortReason::Replaced)` for this, so the superseded turn
// is reported as interrupted with a `replaced` abort marker instead of being
// left running beside the compact turn.
// validateManualCompactionSettings rechecks the thread's current step
// settings before `/compact` interrupts anything. Rust keeps them in the
// session's retained `SessionConfiguration` and calls
// `configuration.validate(&environments)`; Go rebuilds the same constraints
// from the live thread settings, config requirements and permission profile.
// The token-budget local reset builds the compact turn with default settings,
// so Rust skips admission there (Rust #63428).
func (r *RuntimeRouter) validateManualCompactionSettings(threadID string) error {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	params := &turn.TurnStartParams{ThreadID: strings.TrimSpace(threadID), Originator: "compact"}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		return err
	}
	if features.Enabled(cfg.FeatureSettings(), "token_budget") {
		return nil
	}
	return r.validateTurnStepSettingsWithConfig(params, false, cfg)
}

// rejectManualCompaction reports a rejected `/compact` without starting the
// compaction. Rust keeps a running turn's status and emits a warning that is
// ordered with turn registration; an idle agent turns errored and reports a
// bad request (Rust #63428).
func (r *RuntimeRouter) rejectManualCompaction(threadID string, cause error) {
	message := "Cannot start /compact. " + cause.Error()
	if r.hasRuntimeThreadStore() {
		if active := r.threads.ActiveTurn(threadID); active != nil && strings.TrimSpace(active.TurnID) != "" {
			r.notify(NotificationWarning, &WarningNotification{
				ThreadID: stringPtrIfNotEmpty(threadID),
				Message:  message,
			})
			return
		}
	}
	r.notify(NotificationError, &ErrorNotification{
		Error: TurnError{
			Message:        message,
			CodexErrorInfo: CodexErrorInfo("badRequest"),
		},
		ThreadID: threadID,
	})
	r.notifyThreadStatus(r.requireThreadStatus().NoteSystemError(threadID))
}

func (r *RuntimeRouter) abortRuntimeTurnForManualCompaction(threadID string) {
	if r == nil || !r.hasRuntimeThreadStore() {
		return
	}
	// Rust #46305: teardown-style lookups read the active turn id without
	// materializing the turn's params.
	turnID := strings.TrimSpace(r.threads.ActiveTurnID(threadID))
	if turnID == "" {
		return
	}
	// Rust's abort is infallible; a compaction must still run when the turn has
	// already reached a terminal state.
	if _, err := r.interruptRuntimeTurn(threadID, turnID, nil, turnAbortReasonReplaced); err != nil {
		slog.Warn(
			"failed to replace the running turn for manual compaction",
			"thread_id", threadID,
			"turn_id", turnID,
			"error", err,
		)
	}
}

// interruptRuntimeTurn stops the active turn for `threadID` and publishes its
// interrupted lifecycle. `reason` is the persisted `turn_aborted` cause: the
// explicit `turn/interrupt` RPC uses `interrupted`, while Rust's manual
// compaction abort (`handlers::compact` -> `abort_all_tasks(Replaced)`) uses
// `replaced`.
func (r *RuntimeRouter) interruptRuntimeTurn(threadID string, turnID string, requestedAtMS *uint64, reason string) (*turn.TurnInterruptResponse, error) {
	if r != nil {
		// Rust reports the TurnAborted reason on the child's interrupted attempt;
		// Go's terminal status carries no reason, so keep the validated one here.
		// The tracker ignores threads that never recorded a child attempt.
		r.subagentTurns.noteAbortReason(threadID, turnID, reason)
	}
	if r.hasRuntimeThreadStore() {
		// Rust #46305: validate the id before cloning the turn. Only a matching
		// id needs the full record's reservation and finishing state.
		if turnID != "" && r.threads.ActiveTurnID(threadID) == turnID {
			active := r.threads.ActiveTurn(threadID)
			// A wake reserves work before it registers a task. Stopping the
			// reservation must preserve its mail without emitting a terminal event
			// for work that never started; only an interrupt stops later automatic
			// turns (Rust marks interrupted for Interrupted/BudgetLimited, while
			// Replaced still drops the reservation).
			if active != nil && automaticWakeReservation(active) {
				stopped := reason == turnAbortReasonInterrupted
				if stopped {
					if _, err := r.requireTurns().Interrupt(&turn.TurnInterruptParams{ThreadID: threadID, TurnID: turnID}); err != nil {
						return nil, turnInterruptRuntimeError(err)
					}
				}
				r.rejectAutomaticWakeReservation(threadID, turnID, stopped)
				return &turn.TurnInterruptResponse{}, nil
			}
			// Rust #56330: a finishing turn has detached its task but has not
			// persisted completion yet. An interrupt must leave it running so
			// capacity eviction cannot close the rollout writer, and its only
			// terminal event is TurnComplete. Replacement still aborts it so manual
			// compaction can take the thread.
			if active != nil && reason == turnAbortReasonInterrupted {
				if mailbox := r.requireSteerMailbox(); mailbox != nil && mailbox.IsTurnFinishing(threadID, turnID) {
					return &turn.TurnInterruptResponse{}, nil
				}
			}
		}
	}
	if r.hasRuntimeThreadStore() && r.activeRuntimeTurnIsReview(threadID, turnID) {
		marked := r.markInterruptedTurnFinishing(threadID, turnID)
		if active, ok := r.cancelActiveRuntimeTurn(threadID, turnID); ok {
			analytics := analyticsContextFromActiveRuntimeTurn(active)
			if analytics != nil && requestedAtMS != nil {
				analytics.ExplicitClientInterruptRequestedAtMS = requestedAtMS
			}
			// Rust #49475: abort callbacks complete before the terminal event.
			r.runInterruptHook(active)
			r.finishReviewRuntimeInterrupted(threadID, turnID, active.StartedAtMS, analytics)
			active.SamplingInterrupt.Finish()
			return &turn.TurnInterruptResponse{}, nil
		} else if marked {
			r.completeInterruptedTurnFinish(threadID, turnID)
		}
	}
	response, err := r.requireTurns().Interrupt(&turn.TurnInterruptParams{ThreadID: threadID, TurnID: turnID})
	if err != nil {
		return nil, turnInterruptRuntimeError(err)
	}
	if r.hasRuntimeThreadStore() {
		marked := r.markInterruptedTurnFinishing(threadID, turnID)
		if active, ok := r.cancelActiveRuntimeTurnTracked(threadID, turnID); ok {
			analytics := analyticsContextFromActiveRuntimeTurn(active)
			if analytics != nil && requestedAtMS != nil {
				analytics.ExplicitClientInterruptRequestedAtMS = requestedAtMS
			}
			// Rust #40511: run the Interrupt hook for an active top-level turn
			// before its interrupted abort event is emitted.
			r.runInterruptHook(active)
			// Match Rust app-server ordering: acknowledge turn/interrupt before
			// publishing the interrupted terminal lifecycle notifications.
			abortReason := firstNonEmpty(strings.TrimSpace(reason), turnAbortReasonInterrupted)
			go func() {
				defer r.threads.TurnWorkerDone()
				defer active.SamplingInterrupt.Finish()
				r.finishTurnInterruptedAnalytics(threadID, turnID, active.StartedAtMS, analytics, abortReason)
			}()
		} else if marked {
			r.completeInterruptedTurnFinish(threadID, turnID)
		}
	}
	return response, nil
}

// markInterruptedTurnFinishing records the finish marker only when the named
// turn is the thread's active turn. A stale or already-consumed turn id leaves
// no marker behind that could block later wakes.
func (r *RuntimeRouter) markInterruptedTurnFinishing(threadID string, turnID string) bool {
	if r == nil || !r.hasRuntimeThreadStore() {
		return false
	}
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return false
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.TurnID != turnID || automaticWakeReservation(active) {
		return false
	}
	r.beginInterruptedTurnFinish(threadID, turnID)
	return true
}

func turnInterruptRuntimeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, turn.ErrNoActiveTurnToInterrupt) {
		return jsonRPCInvalidRequest("no active turn to interrupt")
	}
	if errors.Is(err, turn.ErrInterruptTurnMismatch) {
		message := strings.TrimSpace(err.Error())
		message = strings.TrimSpace(strings.TrimPrefix(message, turn.ErrInterruptTurnMismatch.Error()+":"))
		return jsonRPCInvalidRequest(message)
	}
	message := strings.TrimSpace(err.Error())
	if strings.Contains(message, " is not active") {
		return jsonRPCInvalidRequest(message)
	}
	return err
}

func (r *RuntimeRouter) handleReviewStart(request *Request) (*review.StartResponse, error) {
	var params review.StartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Rust #67973: a delegated review launches another thread, which an
	// isolated session policy does not support.
	if record, recordErr := r.threadRecord(session.ThreadID(strings.TrimSpace(params.ThreadID)), true, false); recordErr == nil && threadRecordIsolatedDynamicTools(record) {
		return nil, jsonRPCInvalidRequest(isolatedDelegatedReviewMessage)
	}
	// Rust #44944: reviews run on the parent thread's retained provider route.
	if err := r.checkThreadModelProviderForID(params.ThreadID); err != nil {
		return nil, err
	}
	response, err := r.requireReviews().Start(&params)
	if err != nil {
		return nil, err
	}
	if err := r.persistEnteredReviewMode(&params, response); err != nil {
		return nil, err
	}
	r.notifyEnteredReviewMode(&params, response)
	r.startReviewRuntimeAsync(&params, response, request.normalizedConnectionID())
	return response, nil
}

func (r *RuntimeRouter) reviewModelOverride() *string {
	if r == nil || r.services.Config == nil {
		return nil
	}
	read, err := r.requireConfig().Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return nil
	}
	modelID := strings.TrimSpace(firstNonEmpty(stringFromMap(read.Config, "review_model"), stringFromMap(read.Config, "reviewModel")))
	return stringPtrIfNotEmpty(modelID)
}

func (r *RuntimeRouter) notifyEnteredReviewMode(params *review.StartParams, response *review.StartResponse) {
	if r == nil || params == nil || response == nil {
		return
	}
	nowMS := time.Now().UTC().UnixMilli()
	threadID := strings.TrimSpace(response.ReviewThreadID)
	if threadID == "" {
		threadID = strings.TrimSpace(params.ThreadID)
	}
	turnID := strings.TrimSpace(response.Turn.ID)
	if turnID == "" {
		turnID = "review-" + strings.TrimSpace(params.ThreadID)
	}
	item := ThreadItem{
		ID:   turnID,
		Type: "enteredReviewMode",
		Text: review.UserFacingHintForTarget(params.Target.ToTarget()),
	}
	payload := threadItemPayload(item)
	r.notify(NotificationItemStarted, &ItemStartedNotification{
		Item:        payload,
		ThreadID:    threadID,
		TurnID:      turnID,
		StartedAtMS: nowMS,
	})
	r.notify(NotificationItemCompleted, &ItemCompletedNotification{
		Item:          payload,
		ThreadID:      threadID,
		TurnID:        turnID,
		CompletedAtMS: nowMS,
	})
}

func (r *RuntimeRouter) persistEnteredReviewMode(params *review.StartParams, response *review.StartResponse) error {
	if r == nil || params == nil || response == nil || !r.hasRuntimeThreadStore() {
		return nil
	}
	threadID := strings.TrimSpace(response.ReviewThreadID)
	if threadID == "" {
		threadID = strings.TrimSpace(params.ThreadID)
	}
	turnID := strings.TrimSpace(response.Turn.ID)
	if turnID == "" {
		turnID = "review-" + strings.TrimSpace(params.ThreadID)
	}
	hint := review.UserFacingHintForTarget(params.Target.ToTarget())
	createdAt := time.Now().UTC()
	item := session.Item{
		ID:        turnID,
		Type:      "enteredReviewMode",
		Text:      hint,
		CreatedAt: createdAt,
		Metadata: appTurnMetadata(turnID, map[string]any{
			"kind":   "review_enter",
			"review": hint,
		}),
	}
	if _, err := r.runtimeAppendItem(session.ThreadID(threadID), item); err != nil {
		return err
	}
	_ = r.appendRuntimeRollout(threadID, []session.Item{item}, createdAt)
	return nil
}

func (r *RuntimeRouter) dispatchThreadExtra(request *Request) (any, error) {
	switch request.Method {
	case MethodThreadGoalSet:
		var params GoalSetParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		return r.setThreadGoal(request, &params)
	case MethodThreadGoalGet:
		var params GoalGetParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		return r.getThreadGoal(&params)
	case MethodThreadGoalClear:
		var params GoalClearParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		return r.clearThreadGoal(request, &params)
	case MethodThreadEnvironmentAttach:
		return r.handleThreadEnvironmentAttach(request)
	case MethodThreadSettingsUpdate:
		r.turnAdmissionMu.Lock()
		admissionLocked := true
		defer func() {
			if admissionLocked {
				r.turnAdmissionMu.Unlock()
			}
		}()
		var params SettingsUpdateParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if strings.TrimSpace(params.ThreadID) == "" {
			return nil, fmt.Errorf("%w: threadId is required", ErrInvalidThreadExtraRequest)
		}
		if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
			return nil, err
		}
		if err := r.requireLoadedThreadForRuntimeOp(params.ThreadID); err != nil {
			return nil, err
		}
		if params.Permissions != nil && params.SandboxPolicy != nil {
			return nil, jsonRPCInvalidRequest("`permissions` cannot be combined with `sandboxPolicy`")
		}
		// Rust turn_processor build_thread_settings_overrides rejects an
		// explicit permission profile that managed requirements disallow.
		if params.Permissions != nil {
			cwd, cwdErr := r.threadShellCommandCWD(params.ThreadID)
			if cwdErr != nil {
				return nil, jsonRPCInvalidRequest("invalid thread settings override: " + cwdErr.Error())
			}
			cfg, cfgErr := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: params.ThreadID, CWD: cwd})
			if cfgErr != nil {
				return nil, jsonRPCInvalidRequest("invalid thread settings override: " + cfgErr.Error())
			}
			if err := rejectDisallowedPermissionProfileOverride(cfg, "invalid thread settings override", params.Permissions); err != nil {
				return nil, err
			}
		}
		// Rust #65735: a legacy settings update may not select a sandbox mode
		// that managed requirements disallow.
		if params.SandboxPolicy != nil {
			cwd, cwdErr := r.threadShellCommandCWD(params.ThreadID)
			if cwdErr != nil {
				return nil, jsonRPCInvalidRequest("invalid thread settings override: " + cwdErr.Error())
			}
			cfg, cfgErr := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: params.ThreadID, CWD: cwd})
			if cfgErr != nil {
				return nil, jsonRPCInvalidRequest("invalid thread settings override: " + cfgErr.Error())
			}
			if err := enforceThreadSettingsLegacySandboxPolicy(cfg, *params.SandboxPolicy); err != nil {
				return nil, err
			}
		}
		requestedReviewerBeforeValidation := cloneString(params.ApprovalsReviewer)
		if err := r.validateThreadSettingsStepSettings(&params); err != nil {
			return nil, err
		}
		if requestedReviewerBeforeValidation == nil && params.ApprovalsReviewer != nil {
			// Rust #59893: validation may replace an inherited reviewer without
			// the caller asking for one; keep the stored explicit request.
			if settings := r.threadSettingsForTurn(params.ThreadID); settings != nil {
				preserved := settings.RequestedApprovalsReviewer
				params.RequestedApprovalsReviewer = &preserved
			}
		}
		response, receipt, err := r.commitThreadSettingsUpdateWithReceipt(&params, true, deferredNotificationConnection(request), true, true)
		admissionLocked = false
		r.turnAdmissionMu.Unlock()
		if err != nil {
			return nil, err
		}
		if err := r.waitHostServiceTier(hostRequestContext(request), receipt); err != nil {
			return nil, err
		}
		return response, nil
	case MethodThreadShellCommand:
		var params ShellCommandParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		return r.handleThreadShellCommand(request, &params)
	case MethodThreadBackgroundTerminalsClean:
		var params BackgroundTerminalsCleanParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		if err := r.requireLoadedThreadForRuntimeOp(params.ThreadID); err != nil {
			return nil, err
		}
		return r.cleanBackgroundTerminals(&params)
	case MethodThreadBackgroundTerminalsList:
		var params BackgroundTerminalsListParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		if err := r.requireLoadedThreadForRuntimeOp(params.ThreadID); err != nil {
			return nil, err
		}
		return r.listBackgroundTerminals(&params)
	case MethodThreadBackgroundTerminalsTerminate:
		var params BackgroundTerminalsTerminateParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		if err := r.requireLoadedThreadForRuntimeOp(params.ThreadID); err != nil {
			return nil, err
		}
		return r.terminateBackgroundTerminal(&params)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknownMethod, request.Method)
	}
}

// applyThreadModelSettings overlays model settings from a live settings
// snapshot. Unloaded threads keep the persisted values from BuildThread.
func applyThreadModelSettings(thread *Thread, settings *Settings) {
	if thread == nil || settings == nil {
		return
	}
	if model := strings.TrimSpace(settings.Model); model != "" {
		thread.Model = stringPtrIfNotEmpty(model)
		// Overlaying a live model must carry its catalog entry too, otherwise a
		// loaded thread keeps the metadata of the model it was persisted with.
		// An unchanged model keeps the entry resolved at start (Rust #59987).
		if thread.SelectedModelInfo == nil || !strings.EqualFold(strings.TrimSpace(thread.SelectedModelInfo.Slug), model) {
			thread.SelectedModelInfo = selectedModelInfoForModel(model)
		}
	}
	if settings.Effort != nil {
		thread.ReasoningEffort = reasoningEffortPtr(*settings.Effort)
	}
}

// applyThreadViewSettings overlays the live settings used to display a thread.
// Rust #63990 reads these settings without materializing an execution
// permission profile, so a thread read or list reports the same model,
// reasoning effort and environment roots the loaded thread uses.
func applyThreadViewSettings(thread *Thread, settings *Settings) {
	if thread == nil || settings == nil {
		return
	}
	applyThreadModelSettings(thread, settings)
	if environments := cloneThreadEnvironments(settings.Environments); environments != nil {
		thread.Environments = *environments
	}
}

// applyLiveThreadModelSettings reports a loaded thread's current model,
// reasoning effort and selected environments (Rust #42151, #63990).
func (r *RuntimeRouter) applyLiveThreadModelSettings(thread *Thread) {
	if r == nil || thread == nil || strings.TrimSpace(thread.ID) == "" || !r.threadIsLoaded(thread.ID) {
		return
	}
	applyThreadViewSettings(thread, r.threadSettingsForTurn(thread.ID))
	// Rust #62879 apply_live_thread_settings: a loaded thread reports whether it
	// joined the Daybreak propagation experiment at startup.
	if r.services.ThreadRouter != nil {
		if enrolled, ok := r.services.ThreadRouter.daybreakProgramPropagationEnrollmentValue(session.ThreadID(strings.TrimSpace(thread.ID))); ok {
			value := enrolled
			thread.DaybreakProgramPropagationEnrolled = &value
		}
	}
}

func (r *RuntimeRouter) persistThreadSettingsUpdate(params *SettingsUpdateParams, committed *Settings) error {
	if r == nil || params == nil || (params.ApprovalPolicy == nil && params.Permissions == nil && params.SandboxPolicy == nil && params.DisabledPluginIDs == nil && params.Environments == nil && params.CollaborationMode == nil && params.Model == nil && params.ServiceTier == nil && params.Effort == nil && params.Summary == nil && params.Personality == nil && params.CWD == nil && params.RuntimeWorkspaceRoots == nil) {
		return nil
	}
	threadID := session.ThreadID(strings.TrimSpace(params.ThreadID))
	record, err := r.threadRecord(threadID, true, true)
	if err != nil || record == nil {
		// The thread may only exist in-memory (e.g. before its first turn);
		// durable persistence is best-effort.
		return nil
	}
	if params.SandboxPolicy != nil {
		encoded := params.normalizedPermissionProfile
		if len(encoded) == 0 {
			var err error
			encoded, err = normalizeLegacySettingsPermissionProfile(*params.SandboxPolicy, record)
			if err != nil {
				return err
			}
		}
		var snapshot map[string]any
		if err := json.Unmarshal([]byte(encoded), &snapshot); err != nil {
			return err
		}
		record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
		record.Metadata.Extra["permission_profile"] = snapshot
		record.Metadata.ActivePermissionProfile = ""
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	if params.Environments != nil {
		// Rust #60655: a thread settings update replaces the selection used by
		// future turns. An empty list clears the persisted selection.
		if len(*params.Environments) == 0 {
			delete(record.Metadata.Extra, runtimeEnvironmentSelectionsExtraKey)
		} else {
			// An explicit settings list is a reselection: give every entry a new
			// binding generation even when the workspace values are unchanged.
			bound := cloneMapSlice(*params.Environments)
			stripEnvironmentExecutorInstances(bound)
			if strings.TrimSpace(string(record.ParentThreadID)) != "" {
				bound = r.carryEnvironmentExecutorInstances(environmentSelectionsFromAny(record.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey]), bound)
			}
			bound = reselectedEnvironmentBindings(bound)
			record.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey] = bound
			*params.Environments = cloneMapSlice(bound)
		}
	}
	configOverrides := threadRecordConfigOverrides(record)
	if configOverrides == nil {
		configOverrides = map[string]any{}
	}
	if params.ApprovalPolicy != nil && strings.TrimSpace(*params.ApprovalPolicy) != "" {
		policy := strings.TrimSpace(*params.ApprovalPolicy)
		record.Metadata.ApprovalPolicy = policy
		configOverrides["approval_policy"] = policy
	}
	if params.Permissions != nil && strings.TrimSpace(*params.Permissions) != "" {
		profile := strings.TrimSpace(*params.Permissions)
		record.Metadata.ActivePermissionProfile = profile
	}
	// Rust #42151: unloaded threads report the latest persisted model settings.
	if params.Model != nil {
		if model := strings.TrimSpace(*params.Model); model != "" {
			record.Metadata.Model = model
		}
	}
	if params.Effort != nil {
		if effort := strings.TrimSpace(*params.Effort); effort != "" {
			configOverrides["model_reasoning_effort"] = effort
		} else {
			delete(configOverrides, "model_reasoning_effort")
		}
	}
	// Rust #55923 keeps the selected model settings on the thread so a resume
	// restores them even when the current model cannot use the tier.
	if params.ServiceTier != nil && params.ServiceTier.Set {
		selected := threadLifecycleServiceTier(true, params.ServiceTier.Value)
		if selected == "" {
			selected = model.ServiceTierDefaultRequestValue
		}
		configOverrides["service_tier"] = selected
		record.Metadata.ServiceTier = effectiveSelectedServiceTier(r.requireModels(), selected, record.Metadata.Model)
	}
	if params.Summary != nil {
		if summary := strings.TrimSpace(*params.Summary); summary != "" {
			configOverrides["model_reasoning_summary"] = summary
		} else {
			delete(configOverrides, "model_reasoning_summary")
		}
	}
	if params.Personality != nil {
		if personality := strings.TrimSpace(*params.Personality); personality != "" {
			configOverrides["personality"] = personality
		} else {
			delete(configOverrides, "personality")
		}
	}
	record.Metadata.Extra["config"] = configOverrides
	if params.DisabledPluginIDs != nil {
		// Rust #44905: persist the per-thread selection so resume and fork
		// restore it instead of falling back to the config default.
		record.Metadata.Extra["disabled_plugin_ids"] = append([]string{}, (*params.DisabledPluginIDs)...)
	}
	// Rust #41567: persist the thread-owned cwd on the settings snapshot so a
	// cold resume restores the thread's own working directory.
	settingsCWD := ""
	if committed != nil {
		settingsCWD = strings.TrimSpace(committed.CWD)
	}
	settingsCWD = firstNonEmpty(settingsCWD, record.Metadata.CWD)
	// Rust #43848 keeps the runtime workspace roots on the thread settings
	// snapshot. A cwd-only update retargets the saved cwd root; an explicit
	// roots value (including an empty list) replaces the selection.
	switch {
	case params.RuntimeWorkspaceRoots != nil:
		setThreadRecordRuntimeWorkspaceRoots(record, threadRuntimeWorkspaceRoots(settingsCWD, params.RuntimeWorkspaceRoots))
	case params.CWD != nil:
		stored := threadRecordRuntimeWorkspaceRoots(record, record.Metadata.CWD, nil)
		setThreadRecordRuntimeWorkspaceRoots(record, retargetRuntimeWorkspaceRoots(stored, record.Metadata.CWD, settingsCWD))
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return err
	}
	if params.Environments != nil {
		r.propagateInheritedEnvironmentConfigurations(string(threadID), *params.Environments)
	}
	appliedPolicy := strings.TrimSpace(record.Metadata.ApprovalPolicy)
	if committed != nil && strings.TrimSpace(committed.ApprovalPolicy) != "" {
		appliedPolicy = strings.TrimSpace(committed.ApprovalPolicy)
	}
	snapshotRoots := threadRecordRuntimeWorkspaceRoots(record, settingsCWD, nil)
	snapshot := rollout.ThreadSettingsApplied{
		GuardianRetention:          r.guardianRetentionForRecord(record),
		ApprovalPolicy:             appliedPolicy,
		ApprovalsReviewer:          strings.TrimSpace(settingsApprovalsReviewer(committed)),
		RequestedApprovalsReviewer: requestedApprovalsReviewerSnapshot(committed, record),
		CWD:                        settingsCWD,
		ServiceTier:                settingsSelectedServiceTier(committed, record),
		ReasoningSummary:           settingsReasoningSummary(committed, record),
		Personality:                settingsPersonality(committed, record),
		CollaborationMode:          collaborationModeSnapshotFromSettings(committed),
		RuntimeWorkspaceRoots:      &snapshotRoots,
	}
	snapshot.ActivePermissionProfile = settingsActivePermissionProfileJSON(committed)
	if len(snapshot.ActivePermissionProfile) == 0 {
		snapshot.PermissionProfile = recordPermissionProfileJSON(record)
	}
	return r.services.ThreadRouter.appendThreadSettingsAppliedSnapshot(threadID, snapshot, runtimeRouterNow(r).UTC())
}

// checkpointThreadSettings writes the live effective thread settings to the
// rollout without changing them (Rust #43848 checkpoint_thread_settings). It is
// best-effort on turn start and post-revert, matching Go's other rollout
// bookkeeping paths.
func (r *RuntimeRouter) checkpointThreadSettings(threadID string) {
	if r == nil || r.services.ThreadRouter == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return
	}
	settings := r.threadSettingsForTurn(threadID)
	cwd := record.Metadata.CWD
	roots := threadRecordRuntimeWorkspaceRoots(record, cwd, nil)
	policy := strings.TrimSpace(record.Metadata.ApprovalPolicy)
	if settings != nil {
		if value := strings.TrimSpace(settings.CWD); value != "" {
			cwd = value
		}
		if settings.RuntimeWorkspaceRoots != nil {
			roots = threadRuntimeWorkspaceRoots(cwd, settings.RuntimeWorkspaceRoots)
		}
		if value := strings.TrimSpace(settings.ApprovalPolicy); value != "" {
			policy = value
		}
	}
	snapshotRoots := append([]string{}, roots...)
	snapshot := rollout.ThreadSettingsApplied{
		GuardianRetention:          r.guardianRetentionForRecord(record),
		ApprovalPolicy:             policy,
		ApprovalsReviewer:          strings.TrimSpace(settingsApprovalsReviewer(settings)),
		RequestedApprovalsReviewer: requestedApprovalsReviewerSnapshot(settings, record),
		CWD:                        cwd,
		ServiceTier:                settingsSelectedServiceTier(settings, record),
		ReasoningSummary:           settingsReasoningSummary(settings, record),
		Personality:                settingsPersonality(settings, record),
		CollaborationMode:          collaborationModeSnapshotFromSettings(settings),
		RuntimeWorkspaceRoots:      &snapshotRoots,
	}
	snapshot.ActivePermissionProfile = settingsActivePermissionProfileJSON(settings)
	if len(snapshot.ActivePermissionProfile) == 0 {
		snapshot.PermissionProfile = recordPermissionProfileJSON(record)
	}
	_ = r.services.ThreadRouter.appendThreadSettingsAppliedSnapshot(session.ThreadID(threadID), snapshot, runtimeRouterNow(r).UTC())
}

// guardianRetentionForRecord resolves the thread's effective Guardian recorder
// policy from its configuration (Rust #62827 stores the startup-resolved policy
// on every owned thread settings snapshot).
func (r *RuntimeRouter) guardianRetentionForRecord(record *session.Record) *retainedctx.GuardianRetentionPolicy {
	if r == nil || r.services.Config == nil || record == nil {
		return nil
	}
	cfg, err := r.configForThreadRecord(record, threadRecordConfigOverrides(record))
	if err != nil || cfg == nil {
		return nil
	}
	return cfg.GuardianRetentionPolicy()
}

// requestedApprovalsReviewerSnapshot keeps the explicit reviewer on the
// persisted settings without turning an inherited effective value into one
// (Rust #59272). Older records fall back to no requested value.
func requestedApprovalsReviewerSnapshot(settings *Settings, record *session.Record) *string {
	if settings != nil {
		if value := strings.TrimSpace(settings.RequestedApprovalsReviewer); value != "" {
			return &value
		}
	}
	if record != nil {
		if overrides := threadRecordConfigOverrides(record); overrides != nil {
			if value, _ := overrides["requested_approvals_reviewer"].(string); strings.TrimSpace(value) != "" {
				trimmed := strings.TrimSpace(value)
				return &trimmed
			}
		}
	}
	return nil
}

func settingsApprovalsReviewer(settings *Settings) string {
	if settings == nil {
		return ""
	}
	return strings.TrimSpace(settings.ApprovalsReviewer)
}

// settingsActivePermissionProfileJSON serializes a named permission selection
// for the thread settings snapshot (Rust #57227).
func settingsActivePermissionProfileJSON(settings *Settings) json.RawMessage {
	if settings == nil || settings.ActivePermissionProfile == nil {
		return nil
	}
	id := strings.TrimSpace(*settings.ActivePermissionProfile)
	if id == "" {
		return nil
	}
	encoded, err := json.Marshal(sandbox.ActivePermissionProfile{ID: id})
	if err != nil {
		return nil
	}
	return encoded
}

// recordPermissionProfileJSON serializes the unnamed base profile recorded on a
// thread so a resume can restore it while no named profile applies.
func recordPermissionProfileJSON(record *session.Record) json.RawMessage {
	if record == nil || record.Metadata.Extra == nil {
		return nil
	}
	raw, ok := record.Metadata.Extra["permission_profile"]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	return encoded
}

// threadCollaborationModeSnapshot serializes the thread's saved collaboration
// mode for the settings snapshot (Rust #45519: resume restores the saved mode
// from the latest matching ThreadSettingsApplied event).
func (r *RuntimeRouter) threadCollaborationModeSnapshot(threadID string) json.RawMessage {
	return collaborationModeSnapshotFromSettings(r.threadSettingsForTurn(threadID))
}

func collaborationModeSnapshotFromSettings(settings *Settings) json.RawMessage {
	if settings == nil || settings.CollaborationMode == nil {
		return nil
	}
	data, err := json.Marshal(settings.CollaborationMode)
	if err != nil || len(data) == 0 || string(data) == "null" {
		return nil
	}
	return data
}

// applyThreadResumeCollaborationMode mirrors Rust #45519: a resume reports the
// effective collaboration mode - the live snapshot when the process still holds
// one, otherwise the mode restored from the rollout overlaid with the resumed
// session's effective model and reasoning effort - and restores it for the
// resumed session so its first turn keeps using it. The overlaying keeps the
// saved mode and its developer instructions (Rust's
// `with_updates(Some(model), Some(config.model_reasoning_effort), None)`), and
// the updated mode is written back to the thread-owned settings snapshot that
// the next resume restores from.
func (r *RuntimeRouter) applyThreadResumeCollaborationMode(result any, resumeConfig *config.Config) {
	response, ok := result.(*ThreadResumeResponse)
	if !ok || response == nil || response.Thread == nil {
		return
	}
	threadID := strings.TrimSpace(response.Thread.ID)
	if threadID == "" {
		return
	}
	var live *CollaborationMode
	if settings := r.threadSettingsForTurn(threadID); settings != nil {
		live = collaborationModeFromAnyMap(settings.CollaborationMode)
	}
	// A live thread reports its own effective mode; nothing is restored.
	if r.threadIsLoaded(threadID) {
		if live != nil {
			response.CollaborationMode = live
		}
		return
	}
	persisted := cloneCollaborationMode(response.CollaborationMode)
	if persisted == nil {
		if live != nil {
			response.CollaborationMode = live
		}
		return
	}
	effective := cloneCollaborationMode(persisted)
	if resumeConfig != nil {
		model, effort := resumeEffectiveModelAndEffort(resumeConfig, response.Model)
		effective = collaborationModeWithUpdates(persisted, model, effort)
		if response.ReasoningEffort == nil && effort != nil {
			response.ReasoningEffort = stringPtrIfNotEmpty(string(*effort))
		}
	}
	if effective == nil {
		return
	}
	response.CollaborationMode = cloneCollaborationMode(effective)
	restored := collaborationModeToAnyMap(effective)
	if restored == nil {
		return
	}
	_, committed, err := r.requireThreadExtras().UpdateSettingsWithCommit(&SettingsUpdateParams{
		ThreadID:          threadID,
		CollaborationMode: restored,
	})
	if err != nil {
		return
	}
	// Rust persists the resumed settings snapshot, so the next resume restores
	// the mode with the effective model and effort.
	_ = r.persistThreadSettingsUpdate(&SettingsUpdateParams{
		ThreadID:          threadID,
		CollaborationMode: restored,
	}, committed)
}

// resumeEffectiveModelAndEffort resolves the model and reasoning effort the
// resumed session will use, mirroring the values Rust applies to the restored
// collaboration mode and reports as `reasoning_effort`.
func resumeEffectiveModelAndEffort(cfg *config.Config, fallbackModel string) (string, *ReasoningEffort) {
	model := firstNonEmpty(stringConfigValue(cfg, "model"), strings.TrimSpace(fallbackModel))
	effortText := firstNonEmpty(
		stringConfigValue(cfg, "model_reasoning_effort"),
		stringConfigValue(cfg, "modelReasoningEffort"),
	)
	if effortText == "" {
		return model, nil
	}
	effort := ReasoningEffort(effortText)
	return model, &effort
}

// configRequirementsRead mirrors Rust's configRequirements/read (#45495): the
// response reports the effective login methods the running policy permits after
// managed requirements, the forced login method, and workspace restrictions. A
// host with no managed requirements still returns a requirements object when
// that policy restricts login methods, while the unrestricted default keeps
// `requirements: null`.
//
// Rust re-reads the managed requirements for the response body on every call
// but takes the allowed methods from the running auth manager, so a requirement
// file written after startup (or an invalid one) is visible on the wire while
// the reported policy stays with the process.
func (r *RuntimeRouter) configRequirementsRead() (*config.ConfigRequirementsReadResponse, error) {
	service := r.requireConfig()
	var values map[string]any
	if cfgRead, err := service.Read(&config.ConfigReadParams{}); err == nil && cfgRead != nil {
		values = cfgRead.Config
	}
	policyConfig := &config.Config{Values: values, Requirements: service.LoginPolicyRequirements()}
	allowed := policyConfig.AllowedLoginMethods()
	if err := service.ReloadRequirementsFromHome(); err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}
	read := service.Requirements()
	if read == nil {
		read = &config.ConfigRequirementsReadResponse{}
	}
	// Rust's app-server answers `supportsIndependentSpeedModes: Some(true)`
	// unconditionally (#51253), so the read keeps it even when the requirements
	// body is null.
	return &config.ConfigRequirementsReadResponse{
		SupportsIndependentSpeedModes: read.SupportsIndependentSpeedModes,
		Requirements:                  config.ProjectRequirementsWithAllowedLoginMethods(read.Requirements, allowed),
	}, nil
}

// collaborationModeFromAnyMap converts a saved collaboration-mode document into
// the protocol type.
func collaborationModeFromAnyMap(mode map[string]any) *CollaborationMode {
	if mode == nil {
		return nil
	}
	data, err := json.Marshal(mode)
	if err != nil || len(data) == 0 {
		return nil
	}
	return collaborationModeFromRaw(data)
}

// collaborationModeToAnyMap converts the protocol type back into the saved
// settings shape.
func collaborationModeToAnyMap(mode *CollaborationMode) map[string]any {
	if mode == nil {
		return nil
	}
	data, err := json.Marshal(mode)
	if err != nil || len(data) == 0 {
		return nil
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil
	}
	return decoded
}

func (r *RuntimeRouter) cleanBackgroundTerminals(params *BackgroundTerminalsCleanParams) (*BackgroundTerminalsCleanResponse, error) {
	response, err := r.requireThreadExtras().CleanBackgroundTerminals(params)
	if err != nil {
		return nil, err
	}
	if r != nil && r.services.UnifiedExec != nil {
		r.services.UnifiedExec.TerminateAll(strings.TrimSpace(params.ThreadID))
	}
	return response, nil
}

func (r *RuntimeRouter) listBackgroundTerminals(params *BackgroundTerminalsListParams) (*BackgroundTerminalsListResponse, error) {
	base, err := r.requireThreadExtras().ListBackgroundTerminals(&BackgroundTerminalsListParams{ThreadID: params.ThreadID})
	if err != nil {
		return nil, err
	}
	terminals := append([]BackgroundTerminal(nil), base.Data...)
	if r != nil && r.services.UnifiedExec != nil {
		for _, process := range r.services.UnifiedExec.ListProcesses(strings.TrimSpace(params.ThreadID)) {
			terminals = append(terminals, BackgroundTerminal{
				ItemID:    process.ItemID,
				ProcessID: strconv.Itoa(process.ProcessID),
				Command:   process.Command,
				CWD:       process.CWD,
			})
		}
	}
	sort.Slice(terminals, func(i int, j int) bool { return terminals[i].ProcessID < terminals[j].ProcessID })
	page, next, err := PaginateBackgroundTerminals(terminals, params.Cursor, params.Limit)
	if err != nil {
		return nil, err
	}
	return &BackgroundTerminalsListResponse{Data: page, NextCursor: next}, nil
}

func (r *RuntimeRouter) terminateBackgroundTerminal(params *BackgroundTerminalsTerminateParams) (*BackgroundTerminalsTerminateResponse, error) {
	response, err := r.requireThreadExtras().TerminateBackgroundTerminal(params)
	if err != nil || response.Terminated || r == nil || r.services.UnifiedExec == nil {
		return response, err
	}
	processID, parseErr := strconv.Atoi(strings.TrimSpace(params.ProcessID))
	if parseErr != nil {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("invalid background terminal process id: %v", parseErr))
	}
	response.Terminated = r.services.UnifiedExec.TerminateProcess(strings.TrimSpace(params.ThreadID), processID)
	return response, nil
}

func (r *RuntimeRouter) setThreadGoal(request *Request, params *GoalSetParams) (*GoalSetResponse, error) {
	if !r.goalsFeatureEnabled() {
		return nil, jsonRPCInvalidRequest("goals feature is disabled")
	}
	r.applyGoalTokenBudgetLimit(params)
	if err := validateGoalSetParamsRust(params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Rust's `state_db_for_materialized_thread(GoalAccess::Mutate)` rejects
	// direct input to parent-owned multi-agent V2 subagent threads before any
	// goal state is touched.
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	connectionID := request.normalizedConnectionID()
	notificationConnection := deferredNotificationConnection(request)
	// Rust #44944: an active goal can immediately inject an objective or start
	// an idle turn, so it is gated on the retained provider route. Pausing,
	// completing, or clearing a goal must stay possible after policy changes.
	resultingGoalStatus := GoalActive
	if params.Status != nil {
		resultingGoalStatus = *params.Status
	} else if status, ok := r.existingGoalStatus(params.ThreadID); ok {
		resultingGoalStatus = status
	}
	if resultingGoalStatus == GoalActive {
		if err := r.checkThreadModelProviderForID(params.ThreadID); err != nil {
			return nil, err
		}
	}
	if r != nil && r.services.StateRuntime != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		response, existing, record, err := r.setStateThreadGoal(params)
		if err != nil {
			return nil, err
		}
		r.emitGoalNotification(notificationConnection, NotificationThreadGoalUpdated, &GoalUpdatedNotification{ThreadID: response.Goal.ThreadID, Goal: response.Goal})
		r.emitGoalAnalyticsEvent(context.Background(), connectionID, record, &response.Goal, goalAnalyticsEventKindForSet(existing, &response.Goal), nil)
		r.recordGoalSetMetrics(existing, &response.Goal, r.threadGoalReasoningEffort(record))
		return response, nil
	}
	if r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		var existingGoal *Goal
		if current, getErr := r.requireThreadExtras().GetGoal(&GoalGetParams{ThreadID: params.ThreadID}); getErr == nil && current != nil {
			existingGoal = current.Goal
		}
		response, err := r.requireThreadExtras().SetGoal(params)
		if err == nil && response != nil {
			r.emitGoalNotification(notificationConnection, NotificationThreadGoalUpdated, &GoalUpdatedNotification{ThreadID: response.Goal.ThreadID, Goal: response.Goal})
			r.recordGoalSetMetrics(existingGoal, &response.Goal, "")
		}
		return response, err
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("ephemeral thread does not support goals: %s", params.ThreadID))
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) || strings.Contains(err.Error(), "thread not found") {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(params.ThreadID)))
		}
		return nil, err
	}
	existing, found, err := goalFromRecord(record)
	if err != nil {
		return nil, err
	}
	if !found {
		existing = nil
	}
	now := time.Now().UTC().Unix()
	if r.services.ThreadRouter.now != nil {
		now = r.services.ThreadRouter.now().UTC().Unix()
	}
	goal, err := buildGoalFromSetParams(params, existing, now)
	if err != nil {
		return nil, err
	}
	if record.Metadata.Extra == nil {
		record.Metadata.Extra = map[string]any{}
	}
	record.Metadata.Extra[threadGoalExtraKey] = goalRecordExtra(goal)
	record.UpdatedAt = time.Unix(now, 0).UTC()
	record.RecencyAt = record.UpdatedAt
	if strings.TrimSpace(record.Preview) == "" {
		record.Preview = goal.Objective
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	r.emitGoalNotification(notificationConnection, NotificationThreadGoalUpdated, &GoalUpdatedNotification{ThreadID: goal.ThreadID, Goal: goal})
	r.emitGoalAnalyticsEvent(context.Background(), connectionID, record, &goal, goalAnalyticsEventKindForSet(existing, &goal), nil)
	r.recordGoalSetMetrics(existing, &goal, r.threadGoalReasoningEffort(record))
	r.applyGoalActiveRuntimeEffects(goal.ThreadID, goal)
	return &GoalSetResponse{Goal: goal}, nil
}

func (r *RuntimeRouter) getThreadGoal(params *GoalGetParams) (*GoalGetResponse, error) {
	if !r.goalsFeatureEnabled() {
		return nil, jsonRPCInvalidRequest("goals feature is disabled")
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r != nil && r.services.StateRuntime != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		return r.getStateThreadGoal(params)
	}
	if r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return r.requireThreadExtras().GetGoal(params)
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("ephemeral thread does not support goals: %s", params.ThreadID))
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) || strings.Contains(err.Error(), "thread not found") {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(params.ThreadID)))
		}
		return nil, err
	}
	goal, found, err := goalFromRecord(record)
	if err != nil {
		return nil, err
	}
	if !found || goal == nil {
		return &GoalGetResponse{}, nil
	}
	cloned := cloneGoal(*goal)
	return &GoalGetResponse{Goal: &cloned}, nil
}

func (r *RuntimeRouter) clearThreadGoal(request *Request, params *GoalClearParams) (*GoalClearResponse, error) {
	if !r.goalsFeatureEnabled() {
		return nil, jsonRPCInvalidRequest("goals feature is disabled")
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Rust's `state_db_for_materialized_thread(GoalAccess::Mutate)` rejects
	// direct input to parent-owned multi-agent V2 subagent threads.
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	connectionID := request.normalizedConnectionID()
	notificationConnection := deferredNotificationConnection(request)
	if r != nil && r.services.StateRuntime != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		response, deleted, record, err := r.clearStateThreadGoal(params)
		if err != nil {
			return nil, err
		}
		if response.Cleared {
			r.emitGoalNotification(notificationConnection, NotificationThreadGoalCleared, &GoalClearedNotification{ThreadID: strings.TrimSpace(params.ThreadID)})
			r.emitGoalAnalyticsEvent(context.Background(), connectionID, record, deleted, telemetry.GoalEventKindCleared, nil)
		}
		return response, nil
	}
	if r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		response, err := r.requireThreadExtras().ClearGoal(params)
		if err == nil && response != nil && response.Cleared {
			r.emitGoalNotification(notificationConnection, NotificationThreadGoalCleared, &GoalClearedNotification{ThreadID: strings.TrimSpace(params.ThreadID)})
		}
		return response, err
	}
	if _, ok := r.ephemeralThreadRecord(session.ThreadID(params.ThreadID), false); ok {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("ephemeral thread does not support goals: %s", params.ThreadID))
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) || strings.Contains(err.Error(), "thread not found") {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(params.ThreadID)))
		}
		return nil, err
	}
	goal, found, err := goalFromRecord(record)
	if err != nil {
		return nil, err
	}
	cleared := false
	if record.Metadata.Extra != nil {
		if _, ok := record.Metadata.Extra[threadGoalExtraKey]; ok {
			delete(record.Metadata.Extra, threadGoalExtraKey)
			cleared = true
		}
	}
	if cleared {
		now := time.Now().UTC()
		if r.services.ThreadRouter.now != nil {
			now = r.services.ThreadRouter.now().UTC()
		}
		record.UpdatedAt = now
		record.RecencyAt = now
		if err := r.runtimeSaveThreadRecord(record); err != nil {
			return nil, err
		}
		r.emitGoalNotification(notificationConnection, NotificationThreadGoalCleared, &GoalClearedNotification{ThreadID: strings.TrimSpace(params.ThreadID)})
		if found && goal != nil {
			r.emitGoalAnalyticsEvent(context.Background(), connectionID, record, goal, telemetry.GoalEventKindCleared, nil)
		}
	}
	return &GoalClearResponse{Cleared: cleared}, nil
}

// goalsFeatureEnabled mirrors Rust's Feature::Goals gate on the thread/goal/*
// protocol methods. The goals feature defaults to enabled, so a missing config
// or an unknown key resolves through the feature registry default.
func (r *RuntimeRouter) goalsFeatureEnabled() bool {
	if r == nil || r.services.Config == nil {
		return features.Enabled(nil, "goals")
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil || read.Config == nil {
		return features.Enabled(nil, "goals")
	}
	return features.Enabled(config.NewConfigFromRead(read).FeatureSettings(), "goals")
}

// SetDeferredGoalNotifications switches the router into the stream-transport
// ordering mode used by the stdio/socket JSON-line servers: request-scoped
// thread/goal/* and thread/settings/updated notifications are buffered per
// connection and flushed by the transport immediately after the response,
// mirroring Rust's send_response-before-emit ordering. Direct Handle consumers
// (in-process TUI, unit tests) keep immediate broadcast delivery.
func (r *RuntimeRouter) SetDeferredGoalNotifications(enabled bool) {
	if r == nil {
		return
	}
	r.deferredGoalMode.Store(enabled)
}

// deferredNotificationConnection scopes a buffered notification to the request
// that produced it. Pipelined transports assign a per-request scope so an
// earlier response cannot flush a later request's notifications ahead of the
// response that produced them.
func deferredNotificationConnection(request *Request) string {
	if request == nil {
		return ""
	}
	if scope := strings.TrimSpace(request.deferredNotificationScope); scope != "" {
		return scope
	}
	return request.normalizedConnectionID()
}

// emitDeferredNotification delivers a request-scoped notification immediately
// (default mode) or buffers it for the stream transport to flush after the
// response (deferred mode). It preserves the same memory/analytics/opt-out
// checks as notify.
func (r *RuntimeRouter) emitDeferredNotification(connectionID string, method NotificationMethod, params any) {
	if r == nil {
		return
	}
	if !r.deferredGoalMode.Load() {
		r.notify(method, params)
		return
	}
	if r.isInternalMemoryNotification(params) {
		return
	}
	r.handleNotificationAnalytics(method, params)
	if r.notificationMethodOptedOut(method) {
		return
	}
	key := normalizeConnectionID(connectionID)
	if key == "" {
		key = "stdio"
	}
	notification := NewNotification(method, params)
	r.pendingGoalMu.Lock()
	defer r.pendingGoalMu.Unlock()
	if r.pendingGoalByConn == nil {
		r.pendingGoalByConn = map[string][]*Notification{}
	}
	r.pendingGoalByConn[key] = append(r.pendingGoalByConn[key], notification)
}

func (r *RuntimeRouter) emitGoalNotification(connectionID string, method NotificationMethod, params any) {
	r.emitDeferredNotification(connectionID, method, params)
}

// FlushDeferredGoalNotifications returns and clears the buffered goal
// notifications for a connection. The stream transport calls it immediately
// after writing a response so notifications follow their response (Rust order).
// FlushDeferredNotificationsForRequest returns the notifications buffered for
// one request, followed by any connection-wide ones, so a transport can write
// them immediately after that request's response.
func (r *RuntimeRouter) FlushDeferredNotificationsForRequest(request *Request) []*Notification {
	if r == nil || request == nil {
		return nil
	}
	notifications := r.FlushDeferredGoalNotifications(deferredNotificationConnection(request))
	if strings.TrimSpace(request.deferredNotificationScope) != "" {
		notifications = append(notifications, r.FlushDeferredGoalNotifications(request.normalizedConnectionID())...)
	}
	return notifications
}

func (r *RuntimeRouter) FlushDeferredGoalNotifications(connectionID string) []*Notification {
	if r == nil {
		return nil
	}
	key := normalizeConnectionID(connectionID)
	if key == "" {
		key = "stdio"
	}
	r.pendingGoalMu.Lock()
	defer r.pendingGoalMu.Unlock()
	pending := r.pendingGoalByConn[key]
	delete(r.pendingGoalByConn, key)
	return pending
}

// validateGoalSetParamsRust mirrors the Rust goal service validation messages
// and error codes (invalid_request / -32600) for objective and budget errors,
// before the shared params.Validate() handles the remaining structural checks.
func validateGoalSetParamsRust(params *GoalSetParams) error {
	if params == nil || strings.TrimSpace(params.ThreadID) == "" {
		return nil
	}
	if params.Objective != nil {
		objective := strings.TrimSpace(*params.Objective)
		if objective == "" {
			return jsonRPCInvalidRequest("goal objective must not be empty")
		}
		if len([]rune(objective)) > 4000 {
			return jsonRPCInvalidRequest("goal objective must be at most 4000 characters")
		}
	}
	if (params.TokenBudgetSet || params.TokenBudget != nil) && params.TokenBudget != nil && *params.TokenBudget <= 0 {
		return jsonRPCInvalidRequest("goal budgets must be positive when provided")
	}
	return nil
}

func (r *RuntimeRouter) dispatchRealtime(request *Request) (any, error) {
	switch request.Method {
	case MethodThreadRealtimeStart:
		var params realtime.StartParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		// Rust #67966: realtime startup can inherit workspace context, which an
		// explicitly isolated session never has.
		if r.threadIsIsolatedByID(params.ThreadID) {
			return nil, jsonRPCInvalidRequest(realtimeUnderIsolationMessage)
		}
		// Rust #59754: realtime requests cannot carry a required access program.
		if len(r.requiredCyberAccessProgramsForThread(params.ThreadID)) > 0 {
			return nil, jsonRPCInvalidRequest("this thread requires an allowed explicit access program")
		}
		if err := r.ensureRealtimeThread(params.ThreadID); err != nil {
			return nil, err
		}
		r.startRealtimeConversationAsync(params)
		return &realtime.StartResponse{}, nil
	case MethodThreadRealtimeAppendAudio:
		var params realtime.AppendAudioParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := r.ensureRealtimeThread(params.ThreadID); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		r.appendRealtimeAudioAsync(params)
		return &realtime.AppendAudioResponse{}, nil
	case MethodThreadRealtimeAppendText:
		var params realtime.AppendTextParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := r.ensureRealtimeThread(params.ThreadID); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		r.appendRealtimeTextAsync(params)
		return &realtime.AppendTextResponse{}, nil
	case MethodThreadRealtimeAppendSpeech:
		var params realtime.AppendSpeechParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := r.ensureRealtimeThread(params.ThreadID); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		r.appendRealtimeSpeechAsync(params)
		return &realtime.AppendSpeechResponse{}, nil
	case MethodThreadRealtimeStop:
		var params realtime.StopParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		if err := r.ensureRealtimeThread(params.ThreadID); err != nil {
			return nil, err
		}
		if err := params.Validate(); err != nil {
			return nil, err
		}
		r.stopRealtimeConversationAsync(params)
		return &realtime.StopResponse{}, nil
	case MethodThreadRealtimeListVoices:
		var params realtime.ListVoicesParams
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
		return r.requireRealtime().ListVoices(&params), nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknownMethod, request.Method)
	}
}

func (r *RuntimeRouter) ensureRealtimeThread(threadID string) error {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	if r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		if _, err := r.threadRecord(session.ThreadID(threadID), false, false); err != nil {
			return err
		}
	}
	return nil
}

func (r *RuntimeRouter) notifyRealtime(notifications []realtime.Notification) {
	for i := range notifications {
		notification := &notifications[i]
		switch notification.Method {
		case realtime.NotificationStarted:
			if params, ok := realtimeStartedNotification(notification); ok {
				startedAt := time.Now().UTC()
				if r.services.Realtime != nil {
					if state, found := r.services.Realtime.State(params.ThreadID); found && state != nil {
						startedAt = state.StartedAt
					}
				}
				r.trackRealtimeSessionStarted(params.ThreadID, stringPtrValue(params.RealtimeSessionID), startedAt)
			}
		case realtime.NotificationSessionUpdated:
			if params, ok := realtimeSessionUpdatedNotification(notification); ok {
				r.trackRealtimeSessionUpdated(params.ThreadID, stringPtrValue(params.RealtimeSessionID))
			}
			continue
		case realtime.NotificationClosed:
			closedAt := time.Now().UTC()
			if params, ok := realtimeClosedNotification(notification); ok {
				if r.services.Realtime != nil {
					if state, found := r.services.Realtime.State(params.ThreadID); found && state != nil && state.ClosedAt != nil {
						closedAt = *state.ClosedAt
					}
				}
				r.trackRealtimeSessionClosed(params.ThreadID, closedAt)
			}
			r.recordVoiceSessionDuration(notification)
		}
		method, params, ok := realtimeNotificationPayload(notification)
		if !ok {
			continue
		}
		r.notify(method, params)
	}
}

func realtimeStartedNotification(notification *realtime.Notification) (realtime.StartedNotification, bool) {
	if notification == nil {
		return realtime.StartedNotification{}, false
	}
	switch params := notification.Params.(type) {
	case realtime.StartedNotification:
		return params, true
	case *realtime.StartedNotification:
		if params != nil {
			return *params, true
		}
	}
	return realtime.StartedNotification{}, false
}

func realtimeSessionUpdatedNotification(notification *realtime.Notification) (realtime.SessionUpdatedNotification, bool) {
	if notification == nil {
		return realtime.SessionUpdatedNotification{}, false
	}
	switch params := notification.Params.(type) {
	case realtime.SessionUpdatedNotification:
		return params, true
	case *realtime.SessionUpdatedNotification:
		if params != nil {
			return *params, true
		}
	}
	return realtime.SessionUpdatedNotification{}, false
}

func realtimeClosedNotification(notification *realtime.Notification) (realtime.ClosedNotification, bool) {
	if notification == nil {
		return realtime.ClosedNotification{}, false
	}
	switch params := notification.Params.(type) {
	case realtime.ClosedNotification:
		return params, true
	case *realtime.ClosedNotification:
		if params != nil {
			return *params, true
		}
	}
	return realtime.ClosedNotification{}, false
}

func realtimeNotificationPayload(notification *realtime.Notification) (NotificationMethod, any, bool) {
	if notification == nil {
		return "", nil, false
	}
	switch notification.Method {
	case realtime.NotificationStarted:
		params, ok := notification.Params.(realtime.StartedNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.StartedNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeStarted, &ThreadRealtimeStartedNotification{
			ThreadID:          params.ThreadID,
			RealtimeSessionID: cloneString(params.RealtimeSessionID),
			Version:           string(params.Version),
		}, true
	case realtime.NotificationItemAdded:
		params, ok := notification.Params.(realtime.ItemAddedNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.ItemAddedNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeItemAdded, &ThreadRealtimeItemAddedNotification{ThreadID: params.ThreadID, Item: cloneAnyMap(params.Item)}, true
	case realtime.NotificationItemStarted:
		params, ok := notification.Params.(realtime.ItemStartedNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.ItemStartedNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeItemStarted, &ThreadRealtimeItemStartedNotification{ThreadID: params.ThreadID, Item: params.Item}, true
	case realtime.NotificationItemCompleted:
		params, ok := notification.Params.(realtime.ItemCompletedNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.ItemCompletedNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeItemCompleted, &ThreadRealtimeItemCompletedNotification{ThreadID: params.ThreadID, Item: params.Item}, true
	case realtime.NotificationItemTranscriptDelta:
		params, ok := notification.Params.(realtime.ItemTranscriptDeltaNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.ItemTranscriptDeltaNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeItemTranscriptDelta, &ThreadRealtimeItemTranscriptDeltaNotification{
			ThreadID: params.ThreadID,
			ItemID:   params.ItemID,
			Delta:    params.Delta,
		}, true
	case realtime.NotificationTranscriptDelta:
		params, ok := notification.Params.(realtime.TranscriptDeltaNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.TranscriptDeltaNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeTranscriptDelta, &ThreadRealtimeTranscriptDeltaNotification{
			ThreadID: params.ThreadID,
			Role:     params.Role,
			Delta:    params.Delta,
		}, true
	case realtime.NotificationTranscriptDone:
		params, ok := notification.Params.(realtime.TranscriptDoneNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.TranscriptDoneNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeTranscriptDone, &ThreadRealtimeTranscriptDoneNotification{
			ThreadID: params.ThreadID,
			Role:     params.Role,
			Text:     params.Text,
		}, true
	case realtime.NotificationOutputAudioDelta:
		params, ok := notification.Params.(realtime.OutputAudioDeltaNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.OutputAudioDeltaNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeOutputAudioDelta, &ThreadRealtimeOutputAudioDeltaNotification{
			ThreadID: params.ThreadID,
			Audio:    appserverRealtimeAudioChunk(&params.Audio),
		}, true
	case realtime.NotificationSDP:
		params, ok := notification.Params.(realtime.SDPNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.SDPNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeSDP, &ThreadRealtimeSDPNotification{ThreadID: params.ThreadID, SDP: params.SDP}, true
	case realtime.NotificationError:
		params, ok := notification.Params.(realtime.ErrorNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.ErrorNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeError, &ThreadRealtimeErrorNotification{ThreadID: params.ThreadID, Message: params.Message}, true
	case realtime.NotificationClosed:
		params, ok := notification.Params.(realtime.ClosedNotification)
		if !ok {
			if ptr, ok := notification.Params.(*realtime.ClosedNotification); ok && ptr != nil {
				params = *ptr
				ok = true
			}
		}
		if !ok {
			return "", nil, false
		}
		return NotificationThreadRealtimeClosed, &ThreadRealtimeClosedNotification{ThreadID: params.ThreadID, Reason: cloneString(params.Reason)}, true
	default:
		return "", nil, false
	}
}

func appserverRealtimeAudioChunk(chunk *realtime.AudioChunk) ThreadRealtimeAudioChunk {
	if chunk == nil {
		return ThreadRealtimeAudioChunk{}
	}
	return ThreadRealtimeAudioChunk{
		Data:              chunk.Data,
		ItemID:            cloneString(chunk.ItemID),
		NumChannels:       chunk.NumChannels,
		SampleRate:        chunk.SampleRate,
		SamplesPerChannel: cloneUint32(chunk.SamplesPerChannel),
	}
}

func cloneUint32(value *uint32) *uint32 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func (r *RuntimeRouter) handleExperimentalFeatureList(request *Request) (*features.FeatureListResponse, error) {
	var params features.FeatureListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	settings, err := r.experimentalFeatureSettingsForList(&params)
	if err != nil {
		return nil, err
	}
	return r.requireFeatures().ListWithSettings(&params, settings)
}

func (r *RuntimeRouter) handleExperimentalFeatureSet(request *Request) (*features.FeatureEnablementSetResponse, error) {
	var params features.FeatureEnablementSetParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	// Rust #40668: most runtime features are read later from config, but the
	// background rollout migration is a one-shot process task, so remember
	// whether this request is the transition that turns it on.
	requestedBackgroundRolloutMigration := params.Enablement["background_paginated_rollout_migration"]
	backgroundRolloutMigrationWasEnabled := r.backgroundRolloutMigrationEnabled()
	// Bind the saved-account policy before loading config so a slow request
	// cannot enable a later login (Rust #67029).
	requestedSavedAccounts, setsSavedAccounts := params.Enablement["chatgpt_account_switching"]
	response, err := r.requireFeatures().SetEnablement(&params)
	if err != nil {
		return nil, err
	}
	if r.services.Config != nil && response != nil {
		r.services.Config.SetFeatureEnablementDefaults(response.Enablement)
	}
	if r.services.Models != nil && r.services.Config != nil {
		// Rust #44392: apply the API-key model discovery policy after feature
		// enablement changes so live discovery requests honor user overrides.
		if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil {
			settings := config.NewConfigFromRead(read).FeatureSettings()
			r.services.Models.SetAPIKeyModelDiscoveryEnabled(features.Enabled(settings, "api_key_model_discovery"))
		}
	}
	// Rust experimental_feature_enablement_set: clear the config-derived caches
	// and, when anything was set, reload the user config for the loaded threads.
	r.clearConfigDerivedCaches()
	if response != nil && len(response.Enablement) > 0 {
		r.reloadUserConfigForLoadedThreads()
	}
	if setsSavedAccounts {
		auth.SetSavedAccountsPolicy(requestedSavedAccounts && r.featureEnabled("chatgpt_account_switching"))
	}
	if shouldStartBackgroundRolloutMigration(requestedBackgroundRolloutMigration, backgroundRolloutMigrationWasEnabled, r.backgroundRolloutMigrationEnabled()) {
		// Start the migration against the reloaded config; the startup path and
		// this path share the same one-shot implementation.
		MaybeMigrateRolloutsOnStartup(r.codexHomeForInstructions(), r.services.StateRuntime, r.services.Config)
	}
	return response, nil
}

// backgroundRolloutMigrationEnabled reports the effective runtime value of the
// feature after feature-enablement overrides are applied.
func (r *RuntimeRouter) backgroundRolloutMigrationEnabled() bool {
	if r == nil || r.services.Config == nil {
		return false
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil || read.Config == nil {
		return false
	}
	return features.Enabled(config.NewConfigFromRead(read).FeatureSettings(), "background_paginated_rollout_migration")
}

// shouldStartBackgroundRolloutMigration ports Rust #40668's transition check:
// start only when this request enables the feature and it was off before.
func shouldStartBackgroundRolloutMigration(requested bool, wasEnabled bool, nowEnabled bool) bool {
	return requested && !wasEnabled && nowEnabled
}

func (r *RuntimeRouter) experimentalFeatureSettingsForList(params *features.FeatureListParams) (map[string]bool, error) {
	if r == nil || r.services.Config == nil {
		return nil, nil
	}
	readParams := &config.ConfigReadParams{}
	if params != nil && params.ThreadID != nil && strings.TrimSpace(*params.ThreadID) != "" {
		record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(*params.ThreadID)), true, false)
		if err != nil {
			return nil, jsonRPCInvalidRequest(err.Error())
		}
		if cwd := strings.TrimSpace(record.Metadata.CWD); cwd != "" {
			readParams.CWD = &cwd
		}
	}
	read, err := r.services.Config.Read(readParams)
	if err != nil {
		return nil, err
	}
	if read == nil {
		return nil, nil
	}
	return config.NewConfigFromRead(read).FeatureSettings(), nil
}

func (r *RuntimeRouter) handleAppList(request *Request) (*apps.AppListResponse, error) {
	var params apps.AppListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	service := r.requireApps()
	configValues, err := r.appListConfigValues(&params)
	if err != nil {
		return nil, err
	}
	service.SetConfigValues(configValues)
	if !features.Enabled((&config.Config{Values: configValues}).FeatureSettings(), "apps") {
		service.SetPluginConnectors(nil)
		service.SetDirectoryProviderWithKey(nil, "")
		service.SetAccessibleProviderWithKey(nil, "")
		return &apps.AppListResponse{Data: []apps.AppEntry{}, Apps: []apps.AppEntry{}, AllApps: []apps.AppEntry{}}, nil
	}
	if r.services.Plugins != nil {
		service.SetPluginConnectors(appPluginConnectorsFromCapabilities(r.services.Plugins.EnabledCapabilities()))
	} else {
		service.SetPluginConnectors(nil)
	}
	r.configureAppDirectoryProvider(service, configValues)
	r.configureAppAccessibleProvider(service)
	var lastNotified []apps.AppEntry
	if params.ForceRefetch {
		lastNotified = service.CachedListForNotification()
		if len(lastNotified) > 0 {
			r.notify(NotificationAppListUpdated, &apps.AppListUpdatedNotification{Data: lastNotified})
		}
	}
	response, err := service.List(&params)
	if err != nil {
		return nil, err
	}
	if response != nil {
		data := appListUpdatedNotificationData(response)
		if !reflect.DeepEqual(lastNotified, data) {
			r.notify(NotificationAppListUpdated, &apps.AppListUpdatedNotification{Data: data})
		}
	}
	return response, nil
}

func (r *RuntimeRouter) handleAppRead(request *Request) (*apps.AppsReadResponse, error) {
	var params apps.AppsReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if len(params.AppIDs) > 100 {
		return nil, &appReadInvalidParamsError{message: "app/read accepts at most 100 appIds"}
	}
	configValues, err := r.appListConfigValues(&apps.AppListParams{ThreadID: params.ThreadID})
	if err != nil {
		return nil, err
	}
	if !features.Enabled((&config.Config{Values: configValues}).FeatureSettings(), "apps") {
		return &apps.AppsReadResponse{Apps: []apps.ConnectorMetadata{}, MissingAppIDs: dedupeAppReadIDs(params.AppIDs)}, nil
	}
	service := r.requireApps()
	r.configureAppMetadataProvider(service, configValues)
	response, err := service.Read(&params)
	if err != nil {
		if errors.Is(err, apps.ErrInvalidAppRequest) {
			return nil, fmt.Errorf("%w: %s", ErrInvalidRequest, strings.TrimPrefix(err.Error(), apps.ErrInvalidAppRequest.Error()+": "))
		}
		return nil, fmt.Errorf("failed to read app metadata: %w", err)
	}
	return response, nil
}

func (r *RuntimeRouter) handleAppInstalled(request *Request) (*apps.AppsInstalledResponse, error) {
	var params apps.AppsInstalledParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	configValues, err := r.appListConfigValues(&apps.AppListParams{ThreadID: params.ThreadID})
	if err != nil {
		return nil, err
	}
	if !features.Enabled((&config.Config{Values: configValues}).FeatureSettings(), "apps") {
		return &apps.AppsInstalledResponse{Apps: []apps.InstalledApp{}}, nil
	}
	service := r.requireApps()
	service.SetConfigValues(configValues)
	r.configureAppAccessibleProvider(service)
	response, err := service.Installed(&params)
	usedFallback := false
	if err != nil && params.ForceRefresh {
		// Rust #43039: a failed forced refresh keeps the last working catalog
		// instead of publishing an empty one.
		fallback := params
		fallback.ForceRefresh = false
		if cached, cacheErr := service.Installed(&fallback); cacheErr == nil {
			response, err, usedFallback = cached, nil, true
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read installed app runtime state: %w", err)
	}
	// Rust #43039: with a thread, callable reflects the refreshed snapshot's
	// model-visible codex_apps tools eligible under the runtime's generic MCP
	// policy, not just effective app enablement. A fallback (failed refresh)
	// keeps the previous snapshot's callable state.
	if !usedFallback && len(response.Apps) > 0 && r.services.MCP != nil {
		threadID := ""
		if params.ThreadID != nil {
			threadID = strings.TrimSpace(*params.ThreadID)
		}
		cfg := &config.Config{Values: configValues}
		tools, connectors := r.mcpRuntimeInputsForServiceWithRequirements(threadID, cfg, r.services.MCP, nil, nil)
		callable := mcp.CodexAppsModelVisibleConnectorIDs(tools, connectors)
		for i := range response.Apps {
			app := &response.Apps[i]
			app.Callable = app.Enabled && callable[app.ID]
		}
	}
	return response, nil
}

func (r *RuntimeRouter) configureAppMetadataProvider(service *apps.AppService, values map[string]any) {
	if r == nil || service == nil || r.services.Config == nil {
		return
	}
	cfg := &config.Config{Values: values}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		service.SetMetadataProvider(nil)
		return
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(codexHome)
	if err != nil || resolved == nil {
		service.SetMetadataProvider(nil)
		return
	}
	token := appDirectoryAuthToken(&resolved.Auth)
	accountID := auth.AccountIDFromAuthForRestrictions(&resolved.Auth)
	if token == "" || accountID == "" {
		service.SetMetadataProvider(nil)
		return
	}
	productSKU := strings.TrimSpace(stringFromMap(values, "apps_mcp_product_sku"))
	provider := apps.NewChatGPTMetadataProvider(&apps.ChatGPTMetadataProviderOptions{
		BaseURL: cfg.ChatGPTBaseURL(),
		Headers: http.Header{
			"Authorization":      []string{"Bearer " + token},
			"ChatGPT-Account-ID": []string{accountID},
		},
		ProductSKU: productSKU,
		HTTPClient: r.httpClientForConfig(cfg),
	})
	service.SetMetadataProvider(provider)
}

type appReadInvalidParamsError struct {
	message string
}

func (e *appReadInvalidParamsError) Error() string {
	return e.message
}

func (e *appReadInvalidParamsError) Unwrap() error {
	return ErrInvalidRequest
}

func dedupeAppReadIDs(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func (r *RuntimeRouter) appListConfigValues(params *apps.AppListParams) (map[string]any, error) {
	if r == nil || r.services.Config == nil {
		return nil, nil
	}
	if params != nil && params.ThreadID != nil && strings.TrimSpace(*params.ThreadID) != "" {
		threadID := strings.TrimSpace(*params.ThreadID)
		if _, err := r.threadRecord(session.ThreadID(threadID), true, false); err != nil {
			return nil, jsonRPCInvalidRequest(err.Error())
		}
		cfg := r.effectiveMCPConfigForThread(threadID)
		if cfg == nil {
			return nil, nil
		}
		return cloneAnyMapForRouter(cfg.Values), nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil {
		return nil, err
	}
	if read == nil {
		return nil, nil
	}
	return read.Config, nil
}

func appListUpdatedNotificationData(response *apps.AppListResponse) []apps.AppEntry {
	if response == nil {
		return nil
	}
	if response.AllApps != nil {
		return response.AllApps
	}
	if response.Apps != nil {
		return response.Apps
	}
	return response.Data
}

func appPluginConnectorsFromCapabilities(capabilities []plugin.CapabilitySummary) []apps.PluginConnector {
	out := make([]apps.PluginConnector, 0)
	seen := map[string]bool{}
	appendConnector := func(connector apps.PluginConnector, displayName string) {
		connector.ID = strings.TrimSpace(connector.ID)
		if connector.ID == "" {
			return
		}
		connector.PluginDisplayName = displayName
		key := connector.ID + "\x00" + displayName
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, connector)
	}
	for i := range capabilities {
		displayName := firstNonEmpty(capabilities[i].DisplayName, capabilities[i].Name, capabilities[i].ConfigName, capabilities[i].RemotePluginID)
		for _, app := range capabilities[i].Apps {
			appendConnector(appPluginConnectorFromSummary(app), displayName)
		}
		for _, template := range capabilities[i].AppTemplates {
			for _, connector := range appPluginConnectorsFromTemplate(template) {
				appendConnector(connector, displayName)
			}
		}
		for _, connectorID := range capabilities[i].AppConnectors {
			appendConnector(apps.PluginConnector{ID: connectorID}, displayName)
		}
	}
	return out
}

func appPluginConnectorFromSummary(app plugin.AppSummary) apps.PluginConnector {
	return apps.PluginConnector{
		ID:          app.ID,
		Name:        firstNonEmpty(app.DisplayName, app.Name, app.ID),
		Description: cloneStringPtrAppserver(app.Description),
		InstallURL:  cloneStringPtrAppserver(app.InstallURL),
	}
}

func appPluginConnectorsFromTemplate(template plugin.AppTemplateSummary) []apps.PluginConnector {
	name := firstNonEmpty(template.DisplayName, template.Name, template.TemplateID, template.ID)
	base := apps.PluginConnector{
		Name:        name,
		Description: cloneStringPtrAppserver(template.Description),
		LogoURL:     cloneStringPtrAppserver(template.LogoURL),
		LogoURLDark: cloneStringPtrAppserver(template.LogoURLDark),
	}
	out := make([]apps.PluginConnector, 0, 1+len(template.MaterializedAppIDs))
	if template.CanonicalConnectorID != nil {
		connector := base
		connector.ID = *template.CanonicalConnectorID
		out = append(out, connector)
	}
	for _, id := range template.MaterializedAppIDs {
		connector := base
		connector.ID = id
		out = append(out, connector)
	}
	return out
}

func (r *RuntimeRouter) configureAppDirectoryProvider(service *apps.AppService, values map[string]any) {
	if r == nil || service == nil || r.services.Config == nil {
		return
	}
	cfg := &config.Config{Values: values}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		service.SetDirectoryProviderWithKey(nil, "")
		return
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(codexHome)
	if err != nil || resolved == nil {
		service.SetDirectoryProviderWithKey(nil, "")
		return
	}
	token := appDirectoryAuthToken(&resolved.Auth)
	if token == "" {
		service.SetDirectoryProviderWithKey(nil, "")
		return
	}
	accountID := auth.AccountIDFromAuthForRestrictions(&resolved.Auth)
	userID := appDirectoryChatGPTUserID(&resolved.Auth)
	baseURL := cfg.ChatGPTBaseURL()
	key := strings.Join([]string{baseURL, accountID, userID, fmt.Sprintf("workspace=%t", accountID != "")}, "|")
	provider := apps.NewChatGPTDirectoryProvider(&apps.ChatGPTDirectoryProviderOptions{
		BaseURL: baseURL,
		Headers: http.Header{
			"Authorization": []string{"Bearer " + token},
		},
		HTTPClient:         r.httpClientForConfig(cfg),
		IsWorkspaceAccount: accountID != "",
	})
	service.SetDirectoryProviderWithKey(provider, key)
}

func (r *RuntimeRouter) configureAppAccessibleProvider(service *apps.AppService) {
	if r == nil || service == nil || r.services.MCP == nil {
		return
	}
	service.SetAccessibleProviderWithKey(&mcpAccessibleAppsProvider{service: r.services.MCP}, "mcp:codex_apps")
}

func appDirectoryAuthToken(snapshot *auth.AuthDotJSON) string {
	if snapshot == nil {
		return ""
	}
	switch snapshot.Mode() {
	case "chatgpt", "chatgptAuthTokens":
		return strings.TrimSpace(stringFromMap(snapshot.Tokens, "access_token"))
	case "personal-access-token":
		return strings.TrimSpace(snapshot.PersonalAccessToken)
	case "agent-identity":
		if token, ok := snapshot.AgentIdentity.(string); ok {
			return strings.TrimSpace(token)
		}
	}
	return ""
}

func appDirectoryChatGPTUserID(snapshot *auth.AuthDotJSON) string {
	if snapshot == nil {
		return ""
	}
	userID := strings.TrimSpace(stringFromMap(snapshot.Tokens, "chatgpt_user_id"))
	if userID != "" {
		return userID
	}
	return ""
}

func (r *RuntimeRouter) handleGetAuthStatus(request *Request) (*AuthStatusResponse, error) {
	var params AuthStatusParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if r.services.Misc != nil && r.services.Misc.HasAuthStatus() {
		return r.services.Misc.AuthStatus(&params), nil
	}
	return r.currentAuthStatus(&params)
}

func (r *RuntimeRouter) handleGetConversationSummary(request *Request) (*ConversationSummaryResponse, error) {
	var params ConversationSummaryParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.RolloutPath) != "" {
		return r.conversationSummaryFromRolloutPath(params.RolloutPath)
	}
	conversationID := params.LookupConversationID()
	if r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil && conversationID != "" {
		record, err := r.threadRecord(session.ThreadID(conversationID), true, true)
		if err != nil {
			return nil, err
		}
		path := r.services.ThreadRouter.threadRolloutPath(record)
		if path == "" {
			path = strings.TrimSpace(params.RolloutPath)
		}
		summary := conversationSummaryFromRecord(record, 4000)
		return &ConversationSummaryResponse{
			Summary:     summary,
			SummaryData: conversationSummaryDataFromRecord(record, path, 4000),
		}, nil
	}
	return r.requireMisc().ConversationSummary(&params)
}

func (r *RuntimeRouter) conversationSummaryFromRolloutPath(rawPath string) (*ConversationSummaryResponse, error) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, fmt.Errorf("%w: rollout path queries are only supported with the local thread store", ErrInvalidMiscRequest)
	}
	path, err := r.resolveConversationSummaryRolloutPath(rawPath)
	if err != nil {
		return nil, err
	}
	record, err := rollout.RecordFromPath(path, false)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid rolloutPath: %w", ErrInvalidMiscRequest, err)
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	summary := conversationSummaryFromRecord(record, 4000)
	return &ConversationSummaryResponse{
		Summary:     summary,
		SummaryData: conversationSummaryDataFromRecord(record, path, 4000),
	}, nil
}

func (r *RuntimeRouter) resolveConversationSummaryRolloutPath(rawPath string) (string, error) {
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return "", fmt.Errorf("%w: rolloutPath is required", ErrInvalidMiscRequest)
	}
	if !filepath.IsAbs(path) {
		codexHome := ""
		if r != nil && r.services.ThreadRouter != nil {
			codexHome = codexHomeFromSessionStore(r.services.ThreadRouter.store)
		}
		if strings.TrimSpace(codexHome) == "" {
			return "", fmt.Errorf("%w: rollout path queries are only supported with the local thread store", ErrInvalidMiscRequest)
		}
		path = filepath.Join(codexHome, path)
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if canonical, err := filepath.EvalSymlinks(path); err == nil {
		path = canonical
	}
	return filepath.Clean(path), nil
}

// threadRecordForFork reads through a live source owned by any connection in
// this app-server process. The normal threadRecord path intentionally keeps
// connection ownership strict for resume and mutation; forks only need a
// consistent source snapshot, matching Rust's process-shared thread store.
func (r *RuntimeRouter) threadRecordForFork(threadID session.ThreadID, includeArchived bool, includeHistory bool) (*session.Record, error) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, fmt.Errorf("%w: %s", session.ErrThreadNotFound, threadID)
	}
	if record, ok := r.ephemeralThreadRecord(threadID, includeHistory); ok {
		return record, nil
	}
	record, err := r.services.ThreadRouter.readThreadRecordForFork(threadID, includeArchived, includeHistory)
	if err == nil {
		if includeHistory {
			r.attachRolloutTurnSnapshots(record)
		}
		return record, nil
	}
	return r.threadRecord(threadID, includeArchived, includeHistory)
}

// appendLiveThreadItemsForFork copies a running turn's completed items into the
// fork as local items after ForkRecord has established the child's history
// reference. Appending earlier would make a paginated fork's HistoryBase point
// past the source's durable items.
func (r *RuntimeRouter) appendLiveThreadItemsForFork(sourceThreadID session.ThreadID, record *session.Record, mode session.ForkMode, excludeTurns bool) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || record == nil || excludeTurns || mode == session.ForkNone {
		return
	}
	live := r.services.ThreadRouter.store.LiveItems(sourceThreadID)
	if live == nil {
		return
	}
	record.Items = append(record.Items, session.MissingItems(record.Items, live.Snapshot())...)
}

func (r *RuntimeRouter) threadRecord(threadID session.ThreadID, includeArchived bool, includeHistory bool) (*session.Record, error) {
	if r == nil || strings.TrimSpace(string(threadID)) == "" {
		return nil, fmt.Errorf("%w: %s", session.ErrThreadNotFound, threadID)
	}
	// A loaded ephemeral thread only exists in memory, so it stays readable even
	// when no thread store is configured (Rust #65767).
	if record, ok := r.ephemeralThreadRecord(threadID, includeHistory); ok {
		return record, nil
	}
	if r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, fmt.Errorf("%w: %s", session.ErrThreadNotFound, threadID)
	}
	var record *session.Record
	var err error
	if liveThread := r.threads.LiveThread(threadID); liveThread != nil {
		record, err = liveThread.Read(includeArchived, includeHistory)
	} else {
		record, err = r.services.ThreadRouter.store.Read(threadID, includeArchived, includeHistory)
	}
	if err == nil {
		if includeHistory {
			r.attachRolloutTurnSnapshots(record)
		}
		return record, nil
	}
	if !errors.Is(err, session.ErrThreadNotFound) {
		return nil, err
	}
	record, repairErr := r.services.ThreadRouter.readThreadRecordFromRollout(threadID, includeArchived, true)
	if repairErr != nil {
		return nil, repairErr
	}
	if err := r.runtimeSaveThreadRecord(record); err != nil {
		return nil, err
	}
	if !includeHistory {
		record.Items = nil
	}
	return record, nil
}

func (r *RuntimeRouter) ephemeralThreadRecord(threadID session.ThreadID, includeHistory bool) (*session.Record, bool) {
	if r == nil {
		return nil, false
	}
	return r.threads.EphemeralRecord(threadID, includeHistory)
}

func (r *RuntimeRouter) saveEphemeralThreadRecord(record *session.Record) bool {
	return r != nil && r.threads.SaveEphemeralRecord(record)
}

func (r *RuntimeRouter) runtimeSaveThreadRecord(record *session.Record) error {
	if record == nil {
		return fmt.Errorf("%w: record is nil", session.ErrInvalidThreadID)
	}
	if r.saveEphemeralThreadRecord(record) {
		return nil
	}
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return fmt.Errorf("%w: %s", session.ErrThreadNotFound, record.ID)
	}
	if liveThread := r.threads.LiveThread(record.ID); liveThread != nil {
		return liveThread.Save(record)
	}
	return r.services.ThreadRouter.store.Save(record)
}

func (r *RuntimeRouter) runtimeUpdateThreadMetadata(threadID session.ThreadID, patch *session.MetadataPatch, includeArchived bool) (*session.Record, error) {
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, fmt.Errorf("%w: %s", session.ErrThreadNotFound, threadID)
	}
	if liveThread := r.threads.LiveThread(threadID); liveThread != nil {
		return liveThread.UpdateMetadata(patch, includeArchived)
	}
	return r.services.ThreadRouter.store.UpdateMetadata(threadID, patch, includeArchived)
}

func (r *RuntimeRouter) runtimeSamplingCheckpoint(threadID session.ThreadID) (uint64, bool) {
	record, err := r.threadRecord(threadID, true, true)
	if err != nil || record == nil {
		return 0, false
	}
	before := session.MaxHistorySequence(record.Items)
	sequence := session.EnsureHistorySequences(record.Items)
	if sequence != before {
		if err := r.runtimeSaveThreadRecord(record); err != nil {
			return 0, false
		}
	}
	return sequence, sequence > 0
}

func (r *RuntimeRouter) runtimeAppendItem(threadID session.ThreadID, item session.Item) (*session.Record, error) {
	// AppendItem stores a value copy, while the caller also writes this item to
	// the rollout after the append. Reserve its history identity here so both
	// representations carry the same harness checkpoint.
	if record, err := r.threadRecord(threadID, true, true); err == nil && record != nil {
		sequenced := append([]session.Item(nil), record.Items...)
		appendedStart := len(sequenced)
		sequenced = append(sequenced, item)
		session.EnsureAppendedHistorySequences(sequenced, appendedStart)
		item = sequenced[len(sequenced)-1]
	}
	return r.runtimeAppendItems(threadID, []session.Item{item})
}

func (r *RuntimeRouter) runtimeAppendItems(threadID session.ThreadID, items []session.Item) (*session.Record, error) {
	return r.runtimeAppendItemsWithRawEvents(threadID, items, true)
}

func (r *RuntimeRouter) runtimeAppendItemsWithRawEvents(threadID session.ThreadID, items []session.Item, emitRawEvents bool) (*session.Record, error) {
	r.markThreadMemoryPollutedOnExternalContext(string(threadID), items)
	// Rust notes the current-time reminder boundary on every recorded batch
	// (record_conversation_items and record_inter_agent_communication), before
	// the rollout write.
	r.noteCurrentTimeReminderRecordedItems(string(threadID), items)
	if record, ok := r.appendEphemeralThreadItems(threadID, items); ok {
		r.recordGuardianReviewHistoryAppend(string(threadID), items)
		if emitRawEvents {
			r.emitRecordedRawResponseItems(threadID, items)
		}
		return record, nil
	}
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil, fmt.Errorf("%w: %s", session.ErrThreadNotFound, threadID)
	}
	// Rust captures a delegation's sender snapshot at turn-input admission
	// (LocalAgentRuntime::capture_sender_user_messages), before the item is
	// recorded; the snapshot then travels with the item's harness metadata.
	r.captureSenderDeliveries(string(threadID), items)
	// Rust records the host-observed retained source and acceptance order with the
	// item (ContextManager::record_annotated_items), so a resumed thread restores
	// the same delivery proof instead of minting a new revision.
	r.annotateRetainedHarnessMetadata(threadID, items)
	if liveThread := r.threads.LiveThread(threadID); liveThread != nil {
		record, err := liveThread.AppendItems(items)
		if err == nil {
			r.recordGuardianReviewHistoryAppend(string(threadID), items)
			if emitRawEvents {
				r.emitRecordedRawResponseItems(threadID, items)
			}
		}
		return record, err
	}
	record, err := r.services.ThreadRouter.store.AppendItems(threadID, items)
	if err == nil {
		r.recordGuardianReviewHistoryAppend(string(threadID), items)
		if emitRawEvents {
			r.emitRecordedRawResponseItems(threadID, items)
		}
	}
	return record, err
}

// markThreadMemoryPollutedOnExternalContext mirrors Rust
// mark_thread_memory_mode_polluted_if_external_context (#39791): standalone
// function_call_output items (no call id) are external context; when
// memories.disable_on_external_context is enabled, the thread memory mode is
// marked polluted.
func (r *RuntimeRouter) markThreadMemoryPollutedOnExternalContext(threadID string, items []session.Item) {
	if r == nil || r.services.StateRuntime == nil || len(items) == 0 {
		return
	}
	standalone := false
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item.Type), "function_call_output") && strings.TrimSpace(item.CallID) == "" {
			standalone = true
			break
		}
	}
	if !standalone {
		return
	}
	r.markThreadMemoryPollutedIfExternalContextDisabled(context.Background(), threadID)
}

func (r *RuntimeRouter) appendEphemeralThreadItems(threadID session.ThreadID, items []session.Item) (*session.Record, bool) {
	if r == nil {
		return nil, false
	}
	return r.threads.AppendEphemeralItems(threadID, items)
}

func runtimeRecordEphemeral(record *session.Record) bool {
	return record != nil && boolFromMap(record.Metadata.Extra, "ephemeral")
}

func cloneRuntimeSessionRecord(record *session.Record) *session.Record {
	if record == nil {
		return nil
	}
	clone := *record
	clone.Metadata = cloneRuntimeSessionMetadata(record.Metadata)
	clone.Items = cloneRuntimeSessionItems(record.Items)
	return &clone
}

func cloneRuntimeSessionMetadata(metadata session.Metadata) session.Metadata {
	clone := metadata
	clone.Git = cloneStringMap(metadata.Git)
	clone.DynamicTools = cloneRawMessages(metadata.DynamicTools)
	clone.SelectedCapabilityRoots = cloneRawMessages(metadata.SelectedCapabilityRoots)
	clone.ContextWindow = cloneRawMessage(metadata.ContextWindow)
	clone.TurnContext = cloneRawMessage(metadata.TurnContext)
	clone.WorldState = cloneRawMessage(metadata.WorldState)
	clone.Extra = cloneAnyMap(metadata.Extra)
	if len(metadata.RolloutTurns) > 0 {
		clone.RolloutTurns = append([]session.TurnSnapshot(nil), metadata.RolloutTurns...)
	}
	return clone
}

func cloneRuntimeSessionItems(items []session.Item) []session.Item {
	if len(items) == 0 {
		return nil
	}
	out := make([]session.Item, len(items))
	for i := range items {
		out[i] = cloneRuntimeSessionItem(items[i])
	}
	return out
}

func cloneRuntimeSessionItem(item session.Item) session.Item {
	clone := item
	if len(item.Content) > 0 {
		clone.Content = make([]session.ContentPart, len(item.Content))
		for i := range item.Content {
			clone.Content[i] = item.Content[i]
			clone.Content[i].Detail = cloneString(item.Content[i].Detail)
		}
	}
	clone.Data = cloneAnyMap(item.Data)
	clone.Raw = cloneRawMessage(item.Raw)
	clone.Metadata = cloneAnyMap(item.Metadata)
	return clone
}

func cloneRawMessage(value json.RawMessage) json.RawMessage {
	if len(value) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), value...)
}

func runtimeSessionItemPreviewText(item *session.Item) string {
	if item == nil {
		return ""
	}
	if text := strings.TrimSpace(item.Text); text != "" {
		return text
	}
	for i := range item.Content {
		if text := strings.TrimSpace(item.Content[i].Text); text != "" {
			return text
		}
	}
	return strings.TrimSpace(item.Name)
}

func (r *RuntimeRouter) attachRolloutTurnSnapshots(record *session.Record) {
	if r == nil || r.services.ThreadRouter == nil {
		return
	}
	r.services.ThreadRouter.attachRolloutTurnSnapshots(record)
}

func (r *RuntimeRouter) handleGitDiffToRemote(request *Request) (*GitDiffToRemoteResponse, error) {
	var params GitDiffToRemoteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireMisc().GitDiffToRemote(&params)
}

func (r *RuntimeRouter) handleFuzzyFileSearch(request *Request) (*FuzzyFileSearchResponse, error) {
	var params FuzzyFileSearchParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireMisc().FuzzyFileSearch(nil, &params)
}

func (r *RuntimeRouter) handleFuzzyFileSearchSessionStart(request *Request) (*FuzzyFileSearchSessionStartResponse, error) {
	var params FuzzyFileSearchSessionStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireMisc().FuzzyFileSearchSessionStart(&params)
}

func (r *RuntimeRouter) handleFuzzyFileSearchSessionUpdate(request *Request) (*FuzzyFileSearchSessionUpdateResponse, error) {
	var params FuzzyFileSearchSessionUpdateParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requireMisc().FuzzyFileSearchSessionUpdate(nil, &params)
	if err != nil {
		return nil, err
	}
	if response.Notify {
		files := make([]any, 0, len(response.Files))
		for i := range response.Files {
			files = append(files, response.Files[i])
		}
		r.notify(NotificationFuzzyFileSearchSessionUpdated, &FuzzyFileSearchSessionUpdatedNotification{
			SessionID: response.SessionID,
			Query:     response.Query,
			Files:     files,
		})
		r.notify(NotificationFuzzyFileSearchSessionCompleted, &FuzzyFileSearchSessionCompletedNotification{
			SessionID: response.SessionID,
		})
	}
	return response, nil
}

func (r *RuntimeRouter) handleFuzzyFileSearchSessionStop(request *Request) (*FuzzyFileSearchSessionStopResponse, error) {
	var params FuzzyFileSearchSessionStopParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireMisc().FuzzyFileSearchSessionStop(&params)
}

func (r *RuntimeRouter) handleHooksList(request *Request) (*HookListResponse, error) {
	var params HookListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params.ThreadID != nil {
		if len(params.CWDs) != 0 {
			return nil, jsonRPCInvalidRequest("specify either threadId or cwds")
		}
		threadID := strings.TrimSpace(*params.ThreadID)
		cwd, err := r.loadedThreadHookCWD(threadID)
		if err != nil {
			return nil, err
		}
		params = HookListParams{CWDs: []string{cwd}}
		registry := r.requireHooks().List(&params)
		discovery := r.configureHookDiscovery()
		discovered := discovery.Discover(&params, r.services.DefaultCWD)
		merged := MergeHookListResponses(registry, discovered)
		// A loaded thread also lists the hooks declared by its ready
		// environments (Rust list_with_environment_hooks, #56304). Rust reads
		// the session's retained environment snapshot, so the listing keeps the
		// thread's last environment selections after a turn finishes.
		if sources, remote := r.environmentHookSourcesForTurn(r.threadEnvironmentHookParams(threadID, cwd)); len(sources) > 0 {
			environment := discoverEnvironmentHooks(sources, nextHookDisplayOrderFromEntries(merged.Data), environmentHookExecutors(remote))
			merged = MergeHookListResponses(merged, &HookListResponse{Data: environment.Entries})
		}
		// Rust catalog_processor.rs hooks_to_info: builtin bundled cleanup
		// hooks stay available to the engine but are omitted from the public
		// hooks list.
		return hideBuiltinHooks(merged), nil
	}
	registry := r.requireHooks().List(&params)
	discovery := r.configureHookDiscovery()
	discovered := discovery.Discover(&params, r.services.DefaultCWD)
	// Rust catalog_processor.rs hooks_to_info: builtin bundled cleanup hooks
	// stay available to the engine but are omitted from the public hooks list.
	return hideBuiltinHooks(MergeHookListResponses(registry, discovered)), nil
}

// loadedThreadHookCWD resolves the working directory of a thread that is
// currently loaded in this process, mirroring Rust hooks/list threadId mode
// (Rust #56553). An unknown or unloaded thread is an invalid request.
func (r *RuntimeRouter) loadedThreadHookCWD(threadID string) (string, error) {
	if threadID == "" {
		return "", jsonRPCInvalidRequest("invalid thread id: thread id is required")
	}
	if r == nil || r.threads == nil || !r.threads.HasLiveThread(session.ThreadID(threadID)) {
		return "", jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", threadID))
	}
	record, err := r.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) || strings.Contains(err.Error(), "thread not found") {
			return "", jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", threadID))
		}
		return "", err
	}
	cwd := strings.TrimSpace(record.Metadata.CWD)
	if cwd == "" {
		cwd = r.threadStartDefaultCWD()
	}
	return cwd, nil
}

func (r *RuntimeRouter) handleSkillsList(request *Request) (*SkillsListResponse, error) {
	var params SkillsListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if len(params.CWDs) == 0 {
		params.CWDs = []string{r.threadStartDefaultCWD()}
	}
	requestedCWDs := append([]string(nil), params.CWDs...)
	loadParams := params
	if !r.localEnvironmentEnabled() {
		loadParams.CWDs = nil
	}
	response, err := r.requireSkills().List(&loadParams)
	if err != nil {
		return nil, err
	}
	// skills/list is threadless, so no per-thread plugin exclusion applies.
	pluginEntries, pluginErrors, err := r.pluginSkillEntriesAndErrorsForRuntime("")
	if err != nil {
		return nil, err
	}
	pluginCWDs := r.pluginEnabledCWDs(requestedCWDs)
	if len(pluginCWDs) == 0 {
		pluginEntries = nil
		pluginErrors = nil
	}
	pluginEntries, err = r.requireSkills().applyConfigEntries(pluginEntries, nil)
	if err != nil {
		return nil, err
	}
	for i := range pluginEntries {
		pluginEntries[i].Scope = "user"
		pluginEntries[i].ApplicableCWDs = append([]string(nil), pluginCWDs...)
	}
	entries := append(cloneSkills(response.Skills), pluginEntries...)
	entries = dedupeSkillsByPath(entries)
	configEntries := cloneConfigEntries(response.effectiveConfig)
	entries = dedupBundledAndHostedSkills(entries, configEntries, response.SystemRoot, response.SystemRootTimedOut)
	sort.SliceStable(entries, func(i int, j int) bool {
		if skillScopeRank(entries[i].Scope) != skillScopeRank(entries[j].Scope) {
			return skillScopeRank(entries[i].Scope) < skillScopeRank(entries[j].Scope)
		}
		if entries[i].Name == entries[j].Name {
			return entries[i].Path < entries[j].Path
		}
		return entries[i].Name < entries[j].Name
	})
	errors := append(cloneSkillErrors(response.Errors), pluginErrors...)
	return skillsListResponse(entries, errors, requestedCWDs, nil), nil
}

func (r *RuntimeRouter) pluginEnabledCWDs(cwds []string) []string {
	if r == nil || r.services.WorkspaceCodexPluginsEnabled != nil && !*r.services.WorkspaceCodexPluginsEnabled {
		return nil
	}
	out := make([]string, 0, len(cwds))
	for _, cwd := range cwds {
		if r.pluginFeatureEnabledForCWD(cwd) {
			out = append(out, cwd)
		}
	}
	return out
}

func (r *RuntimeRouter) pluginFeatureEnabledForCWD(cwd string) bool {
	if r == nil || r.services.Config == nil || strings.TrimSpace(r.services.Config.CodexHome()) == "" {
		return true
	}
	cfg, err := config.LoadWithOptions(r.services.Config.CodexHome(), &config.LoadOptions{CWD: cwd})
	if err != nil || cfg == nil {
		return true
	}
	return features.Enabled(cfg.FeatureSettings(), "plugins")
}

func (r *RuntimeRouter) handleSkillsExtraRootsSet(request *Request) (*SkillsExtraRootsSetResponse, error) {
	var params SkillsExtraRootsSetParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requireSkills().SetExtraRoots(&params)
	if err == nil {
		r.notify(NotificationSkillsChanged, &SkillsChangedNotification{})
	}
	return response, err
}

// applyGoalTokenBudgetLimit resolves the thread's effective
// goals.max_goal_token_budget configuration and attaches it to the goal set
// params so every persistence path defaults and validates budgets identically
// (mirrors the Rust GoalExtensionConfig.max_goal_token_budget plumbing).
func (r *RuntimeRouter) applyGoalTokenBudgetLimit(params *GoalSetParams) {
	if r == nil || params == nil || strings.TrimSpace(params.ThreadID) == "" {
		return
	}
	cfg := &config.Config{Values: map[string]any{}}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), true, false)
	if err == nil && record != nil {
		if loaded, loadErr := r.effectiveConfigForThreadStart(&ThreadStartParams{
			CWD: record.Metadata.CWD,
		}); loadErr == nil && loaded != nil {
			cfg = loaded
		}
	} else if r.services.Config != nil {
		if loaded, loadErr := config.LoadWithOptions(strings.TrimSpace(r.services.Config.CodexHome()), &config.LoadOptions{}); loadErr == nil && loaded != nil {
			cfg = loaded
		}
	}
	if goals, err := cfg.GoalsConfig(); err == nil && goals != nil {
		params.MaxGoalTokenBudget = cloneInt64PtrAppserver(goals.MaxGoalTokenBudget)
	}
}

func (r *RuntimeRouter) handleSkillsConfigWrite(request *Request) (*SkillsConfigWriteResponse, error) {
	var params SkillsConfigWriteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireSkills().WriteConfig(&params)
}

func (r *RuntimeRouter) handleMarketplaceAdd(request *Request) (*plugin.MarketplaceAddResponse, error) {
	var params plugin.MarketplaceAddParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requirePlugins().AddMarketplace(&params)
}

func (r *RuntimeRouter) handleMarketplaceRemove(request *Request) (*plugin.MarketplaceRemoveResponse, error) {
	var params plugin.MarketplaceRemoveParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(firstNonEmpty(params.MarketplaceName, params.Name))
	if name != "" {
		source, err := r.marketplaceRemoveConflictSource(name)
		if err != nil {
			return nil, err
		}
		if source != "" {
			return nil, fmt.Errorf("marketplace `%s` is also defined by the %s layer; update that configuration source instead of removing it", name, source)
		}
	}
	return r.requirePlugins().RemoveMarketplace(&params)
}

// marketplaceRemoveConflictSource returns a non-empty configuration source when
// the marketplace is defined by another enabled layer in the operation's config
// stack, so removing a user override cannot delete a snapshot still referenced
// by a lower-precedence layer (Rust #40683 remove_marketplace_sync).
func (r *RuntimeRouter) marketplaceRemoveConflictSource(marketplaceName string) (string, error) {
	if r == nil || r.services.Config == nil {
		return "", nil
	}
	return MarketplaceRemoveConflictSource(r.services.Config, marketplaceName)
}

// MarketplaceRemoveConflictSource returns a non-empty configuration source when
// the marketplace is defined by another enabled layer in the operation's config
// stack, so removing a user override cannot delete a snapshot still referenced
// by a lower-precedence layer (Rust #40683 remove_marketplace_sync).
func MarketplaceRemoveConflictSource(svc *config.ConfigService, marketplaceName string) (string, error) {
	if svc == nil {
		return "", nil
	}
	read, err := svc.Read(&config.ConfigReadParams{IncludeLayers: true})
	if err != nil || read == nil {
		return "", err
	}
	userConfigPath := config.ConfigPath(svc.CodexHome())
	for _, layer := range read.Layers {
		if layer.Name.Type == config.LayerSourceUser &&
			strings.EqualFold(strings.TrimSpace(layer.Name.File), strings.TrimSpace(userConfigPath)) &&
			layer.Name.Profile == nil {
			// The user override being removed is the layer we may clean up.
			continue
		}
		if layerDisabledReason(layer.DisabledReason) != "" {
			continue
		}
		cfg, ok := layer.Config.(map[string]any)
		if !ok {
			continue
		}
		marketplaces, ok := cfg["marketplaces"].(map[string]any)
		if !ok {
			continue
		}
		if _, defined := marketplaces[marketplaceName]; defined {
			return string(layer.Name.Type), nil
		}
	}
	return "", nil
}

func layerDisabledReason(reason *string) string {
	if reason == nil {
		return ""
	}
	return strings.TrimSpace(*reason)
}

func (r *RuntimeRouter) handleMarketplaceUpgrade(request *Request) (*plugin.MarketplaceUpgradeResponse, error) {
	var params plugin.MarketplaceUpgradeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	// Rust #42149: upgrade the Git marketplaces selected from the effective
	// merged configuration, and reload that same configuration before
	// activating a downloaded snapshot.
	var (
		response *plugin.MarketplaceUpgradeResponse
		err      error
	)
	if r.services.Config == nil {
		response, err = r.requirePlugins().UpgradeMarketplace(&params)
	} else {
		var values map[string]any
		var reload plugin.MarketplaceConfigReload
		values, reload, err = r.marketplaceUpgradeConfig()
		if err == nil {
			marketplaceName := ""
			if params.MarketplaceName != nil {
				marketplaceName = *params.MarketplaceName
			}
			response, err = r.requirePlugins().UpgradeConfiguredMarketplaces(values, marketplaceName, reload)
		}
	}
	if err != nil {
		return nil, err
	}
	// Rust marketplace_upgrade refreshes the plugin consumers only when a root
	// actually changed.
	if response != nil && len(response.UpgradedRoots) > 0 {
		r.effectivePluginsChanged()
	}
	return response, nil
}

// marketplaceUpgradeConfig returns the effective merged configuration used to
// select Git marketplaces plus a reloader bound to the same loader, so the
// activation check observes layers and overrides exactly like the initial
// selection (Rust #42149).
func (r *RuntimeRouter) marketplaceUpgradeConfig() (map[string]any, plugin.MarketplaceConfigReload, error) {
	readParams := &config.ConfigReadParams{}
	if cwd := r.threadStartDefaultCWD(); cwd != "" {
		readParams.CWD = &cwd
	}
	read, err := r.services.Config.Read(readParams)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read config for marketplace upgrade: %w", err)
	}
	if read == nil {
		return nil, nil, errors.New("config read for marketplace upgrade returned no values")
	}
	reload := func() (map[string]any, error) {
		reloaded, err := r.services.Config.Read(readParams)
		if err != nil {
			return nil, err
		}
		if reloaded == nil {
			return nil, errors.New("config reload returned no values")
		}
		return reloaded.Config, nil
	}
	return read.Config, reload, nil
}

func (r *RuntimeRouter) handlePluginList(request *Request) (*plugin.PluginListResponse, error) {
	var params plugin.PluginListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	// Custom embedders may construct a router without the default startup path.
	// Refresh the auth-dependent projection before returning the catalog.
	if r.services.Config != nil {
		r.configureMCPFromConfig()
		if r.services.Config.CodexHome() != "" {
			r.preparePluginsCodexHome(r.services.Config.CodexHome())
		}
	}
	// Rust #40954: the plugin catalog honors the effective config stack. When the
	// plugins feature is disabled it returns an empty catalog; when `cwds` are
	// omitted/empty the catalog config excludes project config.
	includeLocal := len(params.MarketplaceKinds) == 0
	for _, kind := range params.MarketplaceKinds {
		if kind == string(plugin.PluginListMarketplaceLocal) {
			includeLocal = true
		}
	}
	marketplaceContext, loadErrors := r.loadPluginMarketplaceContext(params.CWDs, includeLocal)
	if r.services.Config != nil && !marketplaceContext.Enabled && len(loadErrors) == 0 {
		return &plugin.PluginListResponse{
			Marketplaces:          []plugin.PluginMarketplaceEntry{},
			MarketplaceLoadErrors: []plugin.MarketplaceLoadErrorInfo{},
			FeaturedPluginIDs:     []string{},
		}, nil
	}
	if includeLocal && r.services.Config == nil {
		if params.ForceRefetch {
			if r.requirePlugins().RefreshInstalledNonCuratedPluginCache(true) {
				r.effectivePluginsChangedFor(mcpRefreshReasonNonCuratedPluginCacheRefresh, "")
			}
		} else {
			r.requirePlugins().StartNonCuratedCacheRefreshWithCallback(params.ForceRefetch, r.effectivePluginsChangedWithChange)
		}
	} else if includeLocal && params.ForceRefetch {
		if r.requirePlugins().RefreshNonCuratedPluginCacheForScopes(marketplaceContext.Scopes, marketplaceContext.States) {
			r.effectivePluginsChangedFor(mcpRefreshReasonNonCuratedPluginCacheRefresh, "")
		}
	}

	response := r.requirePlugins().List(&params)
	response.MarketplaceLoadErrors = append(response.MarketplaceLoadErrors, loadErrors...)
	entries, contextLoadErrors := r.requirePlugins().ResolveMarketplaceContext(marketplaceContext.Scopes, marketplaceContext.States)
	if len(entries) > 0 || len(contextLoadErrors) > 0 {
		response.Marketplaces = mergePluginMarketplaceEntries(response.Marketplaces, entries)
		response.MarketplaceLoadErrors = append(response.MarketplaceLoadErrors, contextLoadErrors...)
	}
	if includeLocal && !params.ForceRefetch {
		if r.services.Config == nil {
			r.requirePlugins().StartNonCuratedCacheRefreshWithCallback(false, r.effectivePluginsChangedWithChange)
		} else {
			r.requirePlugins().StartNonCuratedCacheRefreshForScopes(marketplaceContext.Scopes, marketplaceContext.States, r.effectivePluginsChangedWithChange)
		}
	}
	if r.services.Plugins.TargetCuratedMarketplace() == plugin.TargetCuratedOpenAIWithRemote {
		r.startInstalledRemotePluginSync()
	} else if !includeLocal {
		r.maybeStartCuratedRepoSync(true)
	}
	return response, nil
}

type pluginMarketplaceRequestContext struct {
	Enabled bool
	Scopes  []plugin.MarketplaceConfigScope
	States  plugin.ConfiguredPluginStates
}

// loadPluginMarketplaceContext mirrors Rust PluginRequestProcessor::
// load_marketplace_context (#70614). It reads the non-project config when no
// cwd is supplied, loads one config scope per requested cwd, and merges
// configured plugin state across all enabled scopes.
func (r *RuntimeRouter) loadPluginMarketplaceContext(cwds []string, includeLocal bool) (pluginMarketplaceRequestContext, []plugin.MarketplaceLoadErrorInfo) {
	context := pluginMarketplaceRequestContext{States: plugin.MergeConfiguredPluginStates()}
	if r == nil || r.services.Config == nil {
		context.Enabled = !includeLocal
		return context, nil
	}
	cleaned := cleanStringSlice(cwds)
	loadScope := func(cwd string) (map[string]any, bool, error) {
		readParams := &config.ConfigReadParams{}
		if cwd != "" {
			readParams.CWD = &cwd
		}
		read, err := r.services.Config.Read(readParams)
		if err != nil {
			return nil, false, err
		}
		if read == nil {
			return nil, false, errors.New("config read returned no values")
		}
		enabled := !pluginCatalogDisabledFromValues(read.Config)
		return read.Config, enabled, nil
	}
	if len(cleaned) == 0 {
		values, enabled, err := loadScope("")
		if err != nil {
			context.Enabled = false
			return context, nil
		}
		context.Enabled = enabled
		if includeLocal && enabled {
			context.Scopes = append(context.Scopes, plugin.MarketplaceConfigScope{
				Values: values,
				Reload: func() (map[string]any, error) {
					current, _, err := loadScope("")
					return current, err
				},
			})
			context.States = plugin.MergeConfiguredPluginStates(context.States, plugin.ConfiguredPluginStatesFromValues(values))
		}
		return context, nil
	}
	var loadErrors []plugin.MarketplaceLoadErrorInfo
	context.Enabled = false
	for _, cwd := range cleaned {
		values, enabled, err := loadScope(cwd)
		if err != nil {
			loadErrors = append(loadErrors, plugin.MarketplaceLoadErrorInfo{
				MarketplacePath: cwd,
				Message:         "failed to reload config: " + err.Error(),
			})
			continue
		}
		context.Enabled = context.Enabled || enabled
		if !includeLocal || !enabled {
			continue
		}
		scopeCWD := cwd
		context.Scopes = append(context.Scopes, plugin.MarketplaceConfigScope{
			CWD:    scopeCWD,
			Values: values,
			Reload: func() (map[string]any, error) {
				current, currentEnabled, err := loadScope(scopeCWD)
				if err != nil {
					return nil, err
				}
				if !currentEnabled {
					return map[string]any{}, nil
				}
				return current, nil
			},
		})
		context.States = plugin.MergeConfiguredPluginStates(context.States, plugin.ConfiguredPluginStatesFromValues(values))
	}
	return context, loadErrors
}

// mergePluginMarketplaceEntries folds config-declared marketplaces into the
// primary (installed) entries. The installed/cached entry wins for a duplicate
// name, and later project scopes contribute only plugin IDs the first source
// did not claim.
func mergePluginMarketplaceEntries(primary, extra []plugin.PluginMarketplaceEntry) []plugin.PluginMarketplaceEntry {
	if len(extra) == 0 {
		return primary
	}
	merged := append([]plugin.PluginMarketplaceEntry(nil), primary...)
	indexByName := make(map[string]int, len(primary)+len(extra))
	seenIDs := make([]map[string]bool, len(merged))
	for index, entry := range primary {
		if entry.Name != "" {
			indexByName[entry.Name] = index
		}
		seenIDs[index] = pluginIDsForMarketplaceEntry(entry)
	}
	for _, entry := range extra {
		if entry.Name == "" {
			merged = append(merged, entry)
			seenIDs = append(seenIDs, pluginIDsForMarketplaceEntry(entry))
			continue
		}
		if index, ok := indexByName[entry.Name]; ok {
			if marketplaceEntryPathsEqual(merged[index].Path, entry.Path) {
				continue
			}
			for _, summary := range entry.Plugins {
				if summary.ID != "" && seenIDs[index][summary.ID] {
					continue
				}
				merged[index].Plugins = append(merged[index].Plugins, summary)
				if summary.ID != "" {
					seenIDs[index][summary.ID] = true
				}
			}
			continue
		}
		merged = append(merged, entry)
		indexByName[entry.Name] = len(merged) - 1
		seenIDs = append(seenIDs, pluginIDsForMarketplaceEntry(entry))
	}
	return merged
}

func marketplaceEntryPathsEqual(left *string, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return strings.TrimSpace(*left) == strings.TrimSpace(*right)
}

func pluginIDsForMarketplaceEntry(entry plugin.PluginMarketplaceEntry) map[string]bool {
	ids := make(map[string]bool, len(entry.Plugins))
	for _, summary := range entry.Plugins {
		if summary.ID != "" {
			ids[summary.ID] = true
		}
	}
	return ids
}

// pluginCatalogConfigDisabled mirrors Rust PluginRequestProcessor::load_catalog_config
// (#40954): the catalog config is the effective config stack (system/user/runtime)
// without a discovered project when `cwds` are empty/omitted, and project-inclusive
// otherwise. It reports whether the plugins feature is disabled in that stack.
func (r *RuntimeRouter) pluginCatalogConfigDisabled(cwds []string) bool {
	read, err := r.pluginCatalogConfig(cwds)
	if err != nil || read == nil {
		return false
	}
	return pluginCatalogDisabledFromValues(read.Config)
}

// pluginCatalogConfig reads the effective config stack that drives the plugin
// catalog (Rust PluginRequestProcessor::load_catalog_config): non-project config
// when `cwds` are empty/omitted, and the appserver process CWD (with project
// config) when `cwds` are present.
func (r *RuntimeRouter) pluginCatalogConfig(cwds []string) (*config.ConfigReadResponse, error) {
	if r == nil || r.services.Config == nil {
		return nil, nil
	}
	params := &config.ConfigReadParams{}
	if len(cleanStringSlice(cwds)) > 0 {
		if cwd := r.threadStartDefaultCWD(); cwd != "" {
			params.CWD = &cwd
		}
	}
	return r.services.Config.Read(params)
}

// pluginCatalogDisabledFromValues reports whether the plugins feature is disabled
// in a config value map (Rust #40954 Feature::Plugins gate for the plugin catalog).
func pluginCatalogDisabledFromValues(values map[string]any) bool {
	return !features.Enabled((&config.Config{Values: values}).FeatureSettings(), "plugins")
}

func (r *RuntimeRouter) handlePluginInstalled(request *Request) (*plugin.PluginInstalledResponse, error) {
	var params plugin.PluginInstalledParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response := r.requirePlugins().Installed(&params)
	marketplaceContext, loadErrors := r.loadPluginMarketplaceContext(params.CWDs, true)
	response.MarketplaceLoadErrors = append(response.MarketplaceLoadErrors, loadErrors...)
	if len(marketplaceContext.Scopes) == 0 {
		return response, nil
	}
	entries, contextLoadErrors := r.requirePlugins().ResolveMarketplaceContext(marketplaceContext.Scopes, marketplaceContext.States)
	if len(entries) > 0 || len(contextLoadErrors) > 0 {
		response.Marketplaces = mergePluginMarketplaceEntries(response.Marketplaces, entries)
		response.MarketplaceLoadErrors = append(response.MarketplaceLoadErrors, contextLoadErrors...)
	}
	return response, nil
}

// handlePluginReconcile exposes the plugin/reconcile JSON-RPC method. The Go
// port performs installed remote-plugin synchronization through the existing
// startup/background sync path rather than a separate Rust reconciler, so this
// currently acknowledges the request and returns no changed-plugin details.
func (r *RuntimeRouter) handlePluginReconcile(request *Request) (*plugin.PluginReconcileResponse, error) {
	var params plugin.PluginReconcileParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	before := map[string]plugin.PluginDetail{}
	if r != nil && r.services.Plugins != nil {
		for _, detail := range r.services.Plugins.InstalledDetails() {
			before[detail.Summary.ID] = detail
		}
	}
	refreshed := false
	var reconcileErr error
	if r != nil {
		refreshed, reconcileErr = r.reconcileInstalledRemotePlugins(context.Background())
	}
	if reconcileErr != nil {
		return nil, fmt.Errorf("failed to reconcile remote installed plugins: %w", reconcileErr)
	}
	failedRemotePluginIDs, failedMaterializationRemotePluginIDs := takeRemoteInstalledPluginSyncFailures()
	if failedRemotePluginIDs == nil {
		failedRemotePluginIDs = []string{}
	}
	if failedMaterializationRemotePluginIDs == nil {
		failedMaterializationRemotePluginIDs = []string{}
	}
	changed := []plugin.PluginReconcileChangedPlugin{}
	if r != nil && r.services.Plugins != nil {
		after := map[string]plugin.PluginDetail{}
		for _, detail := range r.services.Plugins.InstalledDetails() {
			after[detail.Summary.ID] = detail
		}
		ids := map[string]bool{}
		for id := range before {
			ids[id] = true
		}
		for id := range after {
			ids[id] = true
		}
		for id := range ids {
			previous, hadBefore := before[id]
			current, hasAfter := after[id]
			if hadBefore == hasAfter && pluginReconcileSignature(previous) == pluginReconcileSignature(current) {
				continue
			}
			changed = append(changed, pluginReconcileChangedCapabilities(id, previous, hadBefore, current, hasAfter))
		}
		sort.SliceStable(changed, func(i, j int) bool { return changed[i].ID < changed[j].ID })
	}
	if !refreshed && len(changed) == 0 {
		changed = []plugin.PluginReconcileChangedPlugin{}
	}
	if refreshed {
		for _, change := range changed {
			if change.HasHooks {
				if err := r.refreshPluginHookRuntimes(); err != nil {
					return nil, fmt.Errorf("failed to refresh plugin hook runtimes: %w", err)
				}
				break
			}
		}
	}
	return &plugin.PluginReconcileResponse{
		ChangedPlugins:                       changed,
		FailedRemotePluginIDs:                failedRemotePluginIDs,
		FailedMaterializationRemotePluginIDs: failedMaterializationRemotePluginIDs,
	}, nil
}

// pluginReconcileChangedCapabilities reports every runtime category that either
// the old or the new bundle declared (Rust #41193). A removed plugin keeps the
// declarations of the bundle that was deleted; an update must not hide a
// capability that only existed in the replaced bundle.
func pluginReconcileChangedCapabilities(
	id string,
	previous plugin.PluginDetail,
	hadBefore bool,
	current plugin.PluginDetail,
	hasAfter bool,
) plugin.PluginReconcileChangedPlugin {
	changed := plugin.PluginReconcileChangedPlugin{ID: strings.TrimSpace(id)}
	include := func(detail plugin.PluginDetail) {
		changed.HasMCPS = changed.HasMCPS || len(detail.MCPServers) > 0
		changed.HasApps = changed.HasApps || len(detail.Apps) > 0 || len(detail.AppTemplates) > 0
		changed.HasHooks = changed.HasHooks || len(detail.Hooks) > 0
		changed.HasSkills = changed.HasSkills || detail.Summary.HasSkills
	}
	if hadBefore {
		include(previous)
	}
	if hasAfter {
		include(current)
	}
	return changed
}

// refreshPluginHookRuntimes rebuilds the dynamically discovered plugin hook
// sources. Go hook runtimes are re-derived for every turn and hook/list call,
// so there is no persistent loaded-runtime cache to invalidate; this method
// exists to preserve the Rust refresh gate and to surface future load failures.
func (r *RuntimeRouter) refreshPluginHookRuntimes() error {
	if r == nil {
		return nil
	}
	_ = r.configureHookDiscovery()
	return nil
}

// pluginReconcileSignature captures only the runtime inputs of one plugin
// (Rust #62105): identity, enablement, canonical connector ownership, the
// active bundle, and the capability sets. Catalog release, policy, and display
// metadata stay out so a metadata-only update keeps live MCP sessions and
// cached skills.
func pluginReconcileSignature(detail plugin.PluginDetail) string {
	activeDirectoryVersion := ""
	var activeRemotePluginID *string
	if detail.Summary.Enabled && detail.ActiveBundle != nil {
		activeDirectoryVersion = detail.ActiveBundle.DirectoryVersion
		activeRemotePluginID = detail.ActiveBundle.RemotePluginID
	}
	data, _ := json.Marshal(struct {
		Enabled                bool
		HasSkills              bool
		RemotePluginID         string
		Name                   string
		MarketplaceName        string
		CanonicalAppID         *string
		ActiveDirectoryVersion string
		ActiveRemotePluginID   *string
	}{
		Enabled:                detail.Summary.Enabled,
		HasSkills:              detail.Summary.HasSkills,
		RemotePluginID:         detail.Summary.RemotePluginID,
		Name:                   detail.Summary.Name,
		MarketplaceName:        detail.Summary.MarketplaceName,
		CanonicalAppID:         detail.CanonicalAppID,
		ActiveDirectoryVersion: activeDirectoryVersion,
		ActiveRemotePluginID:   activeRemotePluginID,
	})
	return string(data) + pluginReconcileCapabilitiesSignature(detail)
}

// pluginReconcileCapabilitiesSignature appends the capability sets the MCP,
// app, hook, and skill runtimes are built from.
func pluginReconcileCapabilitiesSignature(detail plugin.PluginDetail) string {
	data, _ := json.Marshal(struct {
		MCPServers []string
		Apps       []plugin.AppSummary
		Templates  []plugin.AppTemplateSummary
		Hooks      []plugin.PluginHookSummary
	}{
		MCPServers: detail.MCPServers,
		Apps:       detail.Apps,
		Templates:  detail.AppTemplates,
		Hooks:      detail.Hooks,
	})
	return string(data)
}

func (r *RuntimeRouter) handlePluginRead(request *Request) (*plugin.PluginReadResponse, error) {
	var params plugin.PluginReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requirePlugins().Read(&params)
	if err != nil {
		return nil, err
	}
	r.applyPluginAppMcpRoutingPolicy(response)
	return response, nil
}

// applyPluginAppMcpRoutingPolicy applies the legacy plugin app/MCP routing policy
// to a plugin read result (Rust #41230): apps are omitted when unavailable, while
// MCP server alternatives are retained, even when no authentication mode is set.
func (r *RuntimeRouter) applyPluginAppMcpRoutingPolicy(response *plugin.PluginReadResponse) {
	if r == nil || response == nil {
		return
	}
	authMode := ""
	if resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout()); err == nil && resolved != nil {
		authMode = strings.TrimSpace(resolved.Auth.AuthMode)
	}
	detail := &response.Plugin
	names, apps := plugin.ApplyAppMcpRoutingPolicy(authMode, detail.MCPServers, detail.Apps, detail.AppTemplates)
	detail.MCPServers = names
	detail.Apps = apps
}

func (r *RuntimeRouter) handlePluginSkillRead(request *Request) (*plugin.PluginSkillReadResponse, error) {
	var params plugin.PluginSkillReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requirePlugins().ReadSkill(&params)
}

func (r *RuntimeRouter) handlePluginShareSave(request *Request) (*plugin.PluginShareSaveResponse, error) {
	var params plugin.PluginShareSaveParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requirePlugins().SaveShare(&params)
	if err != nil {
		return nil, err
	}
	// Rust plugin_share_save clears the plugin-derived caches.
	r.clearConfigDerivedCaches()
	return response, nil
}

func (r *RuntimeRouter) handlePluginShareUpdateTargets(request *Request) (*plugin.PluginShareUpdateTargetsResponse, error) {
	var params plugin.PluginShareUpdateTargetsParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requirePlugins().UpdateShareTargets(&params)
	if err != nil {
		return nil, err
	}
	// Rust plugin_share_update_targets clears the plugin-derived caches.
	r.clearConfigDerivedCaches()
	return response, nil
}

func (r *RuntimeRouter) handlePluginShareList(request *Request) (*plugin.PluginShareListResponse, error) {
	var params plugin.PluginShareListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requirePlugins().ListShares(&params), nil
}

func (r *RuntimeRouter) handlePluginShareCheckout(request *Request) (*plugin.PluginShareCheckoutResponse, error) {
	var params plugin.PluginShareCheckoutParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requirePlugins().CheckoutShare(&params)
	if err != nil {
		return nil, err
	}
	// Rust plugin_share_checkout clears the plugin-derived caches.
	r.clearConfigDerivedCaches()
	return response, nil
}

func (r *RuntimeRouter) handlePluginShareDelete(request *Request) (*plugin.PluginShareDeleteResponse, error) {
	var params plugin.PluginShareDeleteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requirePlugins().DeleteShare(&params)
	if err != nil {
		return nil, err
	}
	// Rust plugin_share_delete clears the plugin-derived caches.
	r.clearConfigDerivedCaches()
	return response, nil
}

func (r *RuntimeRouter) handlePluginInstall(request *Request) (*plugin.PluginInstallResponse, error) {
	var params plugin.PluginInstallParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.RemoteMarketplaceName) != "" {
		if strings.TrimSpace(params.MarketplacePath) != "" {
			return nil, fmt.Errorf("%w: plugin/install requires exactly one of marketplacePath or remoteMarketplaceName", plugin.ErrInvalidPluginRequest)
		}
		outcome, err := r.installRemotePluginForRequest(context.Background(), &params)
		if err != nil {
			r.emitPluginInstallFailedAnalyticsEvent(context.Background(), request.normalizedConnectionID(), &params, err)
			return nil, err
		}
		if outcome.EffectiveChange {
			r.effectivePluginsChanged()
		}
		if outcome.Detail != nil {
			r.emitPluginStateAnalyticsEventWithTelemetry(context.Background(), request.normalizedConnectionID(),
				telemetry.CodexPluginInstalledEventType, outcome.Detail, outcome.Telemetry)
		}
		return outcome.Response, nil
	}
	service := r.requirePlugins()
	outcome, err := service.InstallWithOutcome(&params)
	if err != nil {
		r.emitPluginInstallFailedAnalyticsEvent(context.Background(), request.normalizedConnectionID(), &params, err)
		return nil, err
	}
	if outcome.EffectivePluginsChanged {
		r.effectivePluginsChanged()
	}
	if outcome.Detail != nil {
		r.emitPluginStateAnalyticsEvent(context.Background(), request.normalizedConnectionID(), telemetry.CodexPluginInstalledEventType, outcome.Detail)
	}
	return outcome.Response, nil
}

func (r *RuntimeRouter) handlePluginUninstall(request *Request) (*plugin.PluginUninstallResponse, error) {
	var params plugin.PluginUninstallParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	service := r.requirePlugins()
	outcome, err := service.UninstallWithOutcome(&params)
	if err != nil {
		return nil, err
	}
	// Rust plugin_uninstall reloads the config and refreshes the plugin-derived
	// caches, MCP runtimes, and hook runtimes.
	if outcome.EffectivePluginsChanged {
		r.effectivePluginsChanged()
	}
	if outcome.Detail != nil {
		r.emitPluginStateAnalyticsEvent(context.Background(), request.normalizedConnectionID(), telemetry.CodexPluginUninstalledEventType, outcome.Detail)
	}
	return outcome.Response, nil
}

func (r *RuntimeRouter) handleModelList(request *Request) (*model.ModelListResponse, error) {
	var params model.ModelListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	// Rust #46917: even a warm catalog must validate the retained startup
	// provider against current managed requirements before answering.
	if strings.TrimSpace(params.ModelProvider) == "" {
		if err := r.checkStartupModelProvider(); err != nil {
			return nil, err
		}
	}
	// Rust #54169: the app server must not answer model/list from the provider it
	// started with after a successful login or logout, so a pending account
	// change reloads the effective configuration (provider selection and managed
	// requirements) before the catalog is read.
	if r.modelCatalogRefreshPending() {
		r.refreshModelCatalogAfterAuthChange()
	}
	service, err := r.modelListServiceForProvider(params.ModelProvider)
	if err != nil {
		return nil, err
	}
	// Rust #70618: an explicit provider that differs from the active default
	// serves a temporary catalog and never starts or feeds the default list
	// watcher. A named read of the active provider shares the default catalog.
	requestedProvider := strings.TrimSpace(params.ModelProvider)
	usesDefaultCatalog := requestedProvider == "" || requestedProvider == r.defaultModelProviderID()
	if service == nil {
		service = r.requireModels()
	}
	// Rust #60525: the first-party catalog supplies picker rows in display
	// order, while bundled, configured and third-party catalogs keep the
	// manager's priority order and the same default selection.
	params.DisplayOrder = r.modelListCatalogDisplayOrder(service, params.ModelProvider, &params)
	response, err := service.List(&params)
	if err != nil {
		return nil, err
	}
	if usesDefaultCatalog {
		// Rust #70618: after the first successful model/list for the default
		// provider, watch the complete list across all pages, including hidden
		// models, even when the reply carried only one page.
		r.ensureModelListWatch(service)
	}
	return response, nil
}

// modelListCatalogDisplayOrder returns the catalog slugs in display order when
// model/list is served from a first-party provider catalog, and nil otherwise
// (Rust #60525 `use_catalog_order`): only the OpenAI provider using Codex
// backend routes or an explicit `model_catalog_url`, with every entry coming
// from the provider catalog, keeps catalog order.
func (r *RuntimeRouter) modelListCatalogDisplayOrder(service *model.ModelService, providerID string, params *model.ModelListParams) []string {
	if r == nil || service == nil || params == nil || r.services.Config == nil {
		return nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return nil
	}
	if strings.TrimSpace(providerID) == "" {
		providerID = strings.TrimSpace(stringFromMap(read.Config, "model_provider"))
	}
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		providerID = model.OpenAIProviderID
	}
	if providerID != model.OpenAIProviderID {
		return nil
	}
	info, err := model.ProviderForConfigID(read.Config, providerID, strings.TrimSpace(stringFromMap(read.Config, "openai_base_url")))
	if err != nil || info == nil {
		return nil
	}
	if !info.SupportsCodexBackendRoutes() && strings.TrimSpace(info.ModelCatalogURL) == "" {
		return nil
	}
	catalog := service.ModelCatalogWithOrigins(model.ParseRefreshStrategy(params.RefreshStrategy))
	if len(catalog) == 0 {
		return nil
	}
	order := make([]string, 0, len(catalog))
	for _, entry := range catalog {
		if entry.Origin != model.ModelOriginProvider {
			return nil
		}
		order = append(order, entry.Model.Slug)
	}
	return order
}

// modelListServiceForProvider mirrors Rust #59776 `config_for_provider`: an
// explicit `modelProvider` selection resolves against the providers loaded at
// startup and uses a temporary catalog so the active provider's catalog and its
// disk cache stay untouched. Unknown providers return the structured
// `modelProviderNotConfigured` error, and the selection still has to satisfy
// current managed provider requirements.
func (r *RuntimeRouter) modelListServiceForProvider(providerID string) (*model.ModelService, error) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" || r == nil || r.services.Config == nil {
		return nil, nil
	}
	// Named catalogs validate the requested route independently of a retained
	// startup default. This keeps an approved named provider usable after the
	// saved default is revoked, while rejecting a named provider that policy
	// itself no longer allows (#65776).
	requirements, err := r.managedModelProviderRequirements()
	if err != nil {
		return nil, configLoadInvalidRequest(err)
	}
	if requirements != nil {
		if err := requirements.CheckModelProvider(providerID); err != nil {
			return nil, configLoadInvalidRequest(err)
		}
	}
	if r.startupModelProviderRouteSet && providerID == strings.TrimSpace(r.startupModelProviderRoute.providerID) {
		if err := r.checkModelProviderRoute(r.startupModelProviderRoute); err != nil {
			return nil, err
		}
		return nil, nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil {
		return nil, err
	}
	if active := strings.TrimSpace(stringFromMap(read.Config, "model_provider")); active == providerID {
		return nil, nil
	}
	info, providerErr := model.ProviderForConfigID(read.Config, providerID, strings.TrimSpace(stringFromMap(read.Config, "openai_base_url")))
	if providerErr != nil || info == nil {
		return nil, configLoadInvalidRequest(&ModelProviderError{Kind: ModelProviderNotConfigured, ModelProvider: providerID})
	}
	chatgptBaseURL := strings.TrimSpace(stringFromMap(read.Config, "chatgpt_base_url"))
	if chatgptBaseURL == "" {
		chatgptBaseURL = config.DefaultChatGPTBaseURL
	}
	if err := r.checkModelProviderRoute(threadModelProviderRoute{providerID: providerID, provider: *info, chatgptBaseURL: chatgptBaseURL}); err != nil {
		return nil, err
	}
	manager := model.CreateRuntimeProviderForID(providerID, *info, nil).ModelsManager(nil)
	if manager == nil {
		return nil, nil
	}
	return model.NewModelService(manager), nil
}

func (r *RuntimeRouter) handleModelProviderCapabilitiesRead(request *Request) (*model.ProviderCapabilitiesReadResponse, error) {
	var params model.ProviderCapabilitiesReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	// Rust model_provider_capabilities_read loads the latest config, builds the
	// configured provider, and reports that provider's capabilities (the
	// catalog-derived values are only a fallback when no config is available).
	if r.services.Config != nil {
		if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil {
			providerID := strings.TrimSpace(stringFromMap(read.Config, "model_provider"))
			if providerInfo, err := model.ProviderForConfigID(read.Config, providerID, strings.TrimSpace(stringFromMap(read.Config, "openai_base_url"))); err == nil && providerInfo != nil {
				capabilities := model.CreateRuntimeProviderForID(providerID, *providerInfo, nil).Capabilities()
				return &model.ProviderCapabilitiesReadResponse{
					ImageGeneration: capabilities.ImageGeneration,
					WebSearch:       capabilities.WebSearch,
				}, nil
			}
		}
	}
	return r.requireModels().ProviderCapabilities(&params), nil
}

func (r *RuntimeRouter) handlePermissionProfileList(request *Request) (*sandbox.PermissionProfileListResponse, error) {
	var params sandbox.PermissionProfileListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if service, err := r.permissionProfileServiceForRequest(&params); err != nil {
		return nil, err
	} else if service != nil {
		return service.List(&params)
	}
	return r.requirePermissions().List(&params)
}

func (r *RuntimeRouter) permissionProfileServiceForRequest(params *sandbox.PermissionProfileListParams) (*sandbox.PermissionProfileService, error) {
	if r == nil || r.services.Config == nil {
		return nil, nil
	}
	readParams := &config.ConfigReadParams{}
	if params != nil && params.CWD != nil {
		readParams.CWD = cloneString(params.CWD)
	}
	read, err := r.services.Config.Read(readParams)
	if err != nil {
		return nil, err
	}
	cwd := r.services.DefaultCWD
	if params != nil && params.CWD != nil {
		cwd = *params.CWD
	}
	summaries, err := config.PermissionProfileSummariesFromValuesForCWD(read.Config, cwd)
	if err != nil {
		return nil, err
	}
	return sandbox.NewPermissionProfileService(summaries), nil
}

func (r *RuntimeRouter) handleCollaborationModeList(request *Request) (*CollaborationModeListResponse, error) {
	var params CollaborationModeListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireCollaboration().List(&params), nil
}

func (r *RuntimeRouter) handleMockExperimentalMethod(request *Request) (*MockExperimentalMethodResponse, error) {
	var params MockExperimentalMethodParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return &MockExperimentalMethodResponse{Echoed: params.Value}, nil
}

func (r *RuntimeRouter) handleMCPServerOauthLogin(request *Request) (*mcp.MCPServerOauthLoginResponse, error) {
	var params mcp.MCPServerOauthLoginParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params.ThreadID != nil {
		if err := r.ensureMCPThread(*params.ThreadID); err != nil {
			return nil, err
		}
	}
	return r.mcpServiceForThread(stringPtrValue(params.ThreadID), nil).OauthLogin(&params)
}

func (r *RuntimeRouter) handleMCPServerOauthCancel(request *Request) (*mcp.MCPServerOauthCancelResponse, error) {
	var params mcp.MCPServerOauthCancelParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params.ThreadID != nil {
		if err := r.ensureMCPThread(*params.ThreadID); err != nil {
			return nil, err
		}
	}
	return r.mcpServiceForThread(stringPtrValue(params.ThreadID), nil).OauthCancel(&params)
}

func (r *RuntimeRouter) handleMCPServerRefresh(request *Request) (*mcp.MCPServerRefreshResponse, error) {
	var reloadErr error
	if request != nil && request.Method == MethodConfigMCPServerReload {
		// Rust config/mcpServer/reload runs the strict MCP reload, which reports
		// an unloadable or rejected configuration to its caller (#49260).
		reloadErr = r.reloadMCPConfigStrict()
	}
	response := r.requireMCP().Refresh()
	if r.mcpRuntimes != nil {
		r.mcpRuntimes.refreshAll()
	}
	// Rust finishes publishing every refresh - including the fail-closed
	// configuration - before a strict reload reports the failure, so an error
	// can accompany partially applied changes.
	return response, reloadErr
}

func (r *RuntimeRouter) configureMCPFromConfig() {
	if err := r.configureMCPFromConfigChecked(); err != nil {
		slog.Warn("failed to apply MCP configuration", "error", err)
	}
}

// configureMCPFromConfigChecked re-reads the configuration and publishes the
// process-wide runtime MCP configuration. It returns the load error (Rust
// #49260) so a reload can fail closed and report it instead of silently keeping
// the previous enterprise MCP authority.
func (r *RuntimeRouter) configureMCPFromConfigChecked() error {
	if r == nil || r.services.Config == nil {
		return nil
	}
	if err := r.services.Config.ReloadRequirementsFromHome(); err != nil {
		slog.Warn("failed to reload managed MCP requirements", "error", err)
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil {
		return err
	}
	if read == nil {
		return nil
	}
	var snapshot *auth.AuthDotJSON
	var runtimeAuth *mcp.RuntimeAuth
	if resolved, resolveErr := r.resolveAuthWithLoginRestrictions(r.services.Config.CodexHome()); resolveErr == nil && resolved != nil {
		snapshot = &resolved.Auth
	} else if r.services.Account != nil {
		snapshot = r.services.Account.AuthSnapshot()
	}
	if snapshot != nil {
		runtimeAuth = mcp.RuntimeAuthFromSnapshot(snapshot)
		if runtimeAuth != nil {
			codexHome := ""
			if r.services.Config != nil {
				codexHome = strings.TrimSpace(r.services.Config.CodexHome())
			}
			refreshConfig := config.NewConfigFromRead(read)
			runtimeAuth = runtimeAuth.WithRuntimeProvider(runtimeauth.ProviderForHarness(codexHome, refreshConfig.Values, refreshConfig.FeatureSettings(), refreshConfig.ChatGPTBaseURL(), "codex-go"))
		}
	}
	if r.services.Plugins != nil {
		authMode := ""
		if snapshot != nil {
			authMode = snapshot.Mode()
		}
		providerID := firstNonEmpty(stringFromMap(read.Config, "model_provider"), stringFromMap(read.Config, "modelProvider"), model.OpenAIProviderID)
		if r.services.Plugins.SetRuntimeRoute(authMode, providerID) && r.services.Skills != nil {
			r.services.Skills.ClearCache()
		}
	}
	var requirements *config.ConfigRequirements
	if current := r.services.Config.Requirements(); current != nil {
		requirements = current.Requirements
	}
	featureConfig := config.NewConfigFromRead(read)
	featureConfig.Requirements = requirements
	featureSettings, _ := featureConfig.FeatureSettingsWithLegacyUsages()
	appliedRuntimeConfig := r.runtimeMCPConfig(read.Config, r.services.Config.CodexHome(), runtimeAuth, requirements)
	// Rust #64672 resolves local header-helper environment grants from the
	// configuration layers, so a project layer cannot widen an administrator's
	// grant and a revoked grant reaches open threads on reload.
	appliedRuntimeConfig.ApplyHTTPHeadersHelperEnvGrants(featureConfig.HTTPHeadersHelperEnvGrants())
	appliedRuntimeConfig, enterpriseProfileFingerprint := r.admitEnterpriseMCPAuthority(read.Config, featureSettings, appliedRuntimeConfig)
	r.requireMCP().ApplyRuntimeConfig(appliedRuntimeConfig)
	r.rememberAppliedMCPRuntimeConfig(appliedRuntimeConfig, enterpriseProfileFingerprint)
	if snapshot != nil {
		httpClient := r.httpClientForConfig(config.NewConfigFromRead(read))
		r.requireMCP().SetTrustedAccess(mcp.ServiceTrustedAccessFromSnapshot(snapshot, r.chatGPTBaseURL(), httpClient))
	}
	r.mcpConfigManaged.Store(true)
	if r.mcpRuntimes != nil {
		r.mcpRuntimes.invalidateAll()
	}
	r.prewarmLoadedMCPThreads()
	return nil
}

func (r *RuntimeRouter) runtimeMCPConfig(values map[string]any, codexHome string, runtimeAuth *mcp.RuntimeAuth, requirements *config.ConfigRequirements) *mcp.RuntimeConfig {
	// Threadless discovery carries no captured selection (Rust `None`).
	return r.runtimeMCPConfigForThread(mcp.NewHostMCPServerContributionContext("", "", ""), values, codexHome, runtimeAuth, requirements)
}

// runtimeMCPConfigForThread builds the MCP runtime config for one thread
// projection. An empty contributor thread ID builds the process-wide config;
// otherwise servers contributed by plugins the thread has disabled are excluded
// without changing shared plugin state (Rust #44655). The contribution context
// carries the ordered executor selection captured for this projection, which is
// published on the returned config for MCP contributors (#51503).
func (r *RuntimeRouter) runtimeMCPConfigForThread(contributionContext mcp.MCPServerContributionContext, values map[string]any, codexHome string, runtimeAuth *mcp.RuntimeAuth, requirements *config.ConfigRequirements) (result *mcp.RuntimeConfig) {
	defer func() {
		if result != nil && contributionContext.SelectedEnvironments() != nil {
			authority := contributionContext.SelectedEnvironments().Authority()
			result.EnvironmentAuthority = authority
			for name, registration := range result.Servers {
				if !authority.AllowsRegistration(name, registration) {
					registration.Config.Enabled = false
					if registration.Config.DisabledReason == "" {
						registration.Config.DisabledReason = "environment unavailable or restricted"
					}
					result.Servers[name] = registration
				}
			}
		}
		if result == nil || contributionContext.Originator() == "" {
			return
		}
		registration, ok := result.Servers[mcp.CodexAppsServerName]
		if !ok || registration.Source != "compatibility" {
			return
		}
		headers := make(map[string]string, len(registration.Config.HTTPHeaders)+1)
		for key, value := range registration.Config.HTTPHeaders {
			if !strings.EqualFold(key, "originator") {
				headers[key] = value
			}
		}
		headers["originator"] = contributionContext.Originator()
		registration.Config.HTTPHeaders = headers
		result.Servers[mcp.CodexAppsServerName] = registration
	}()
	threadID := contributionContext.ThreadID()
	base := mcp.RuntimeConfigFromValuesWithAuthAndRequirements(values, codexHome, runtimeAuth, requirements)
	useLaunchCwds := mcpSharedReplCwdsEnabled(values)
	if useLaunchCwds && r != nil {
		applyConfiguredMCPLaunchCwds(base, r.mcpLaunchCwds)
	}
	if selections := contributionContext.SelectedEnvironments(); selections != nil {
		base.SelectedEnvironments = selections
	}
	if r != nil && r.threadMCPServersDisabled(threadID) {
		// Rust core mcp.rs (McpServersDisabled): a prediction fork with MCP
		// disabled projects no servers, apps, or plugin contributions.
		base.HTTPClient = r.httpClientForConfig(&config.Config{Values: values})
		return projectionWithoutMCPServers(base)
	}
	if rawFeatures, ok := values["features"].(map[string]any); ok {
		if settings, _ := features.ResolveSettings(rawFeatures); features.Enabled(settings, "mcp_oauth_refresh_coordination") {
			for name, registration := range base.Servers {
				registration.Config.OAuthRefreshMode = mcp.McpOAuthRefreshCoordinated
				base.Servers[name] = registration
			}
		}
	}
	if r != nil {
		base.HTTPClient = r.httpClientForConfig(&config.Config{Values: values})
	}
	r.attachEnterpriseMCPAuthorization(base, codexHome, runtimeAuth, r.currentCachedAuthSnapshot())
	if r == nil || r.services.Plugins == nil {
		return base
	}
	var contributions []plugin.MCPServerContribution
	v2Supplied := false
	if !contributionContext.HostOnly() {
		if snapshot := r.activeStepCapabilitySnapshot(threadID); snapshot != nil {
			if executorCatalog := snapshot.executorPluginCatalog(); executorCatalog != nil {
				// Rust #55301: a supplied V2 inventory (including a complete empty
				// one) replaces legacy plugin contribution discovery. Merge cloud
				// metadata by canonical identity and preserve executor-local plugins.
				v2Supplied = true
				// Rust #56530 measures the catalog the MCP runtime publishes.
				r.recordExecutorPluginCatalog(threadID, executorCatalog)
				policy := plugin.PluginsConfigTomlFromValues(values)
				merged := plugin.MergePluginCatalogs(executorCatalog, r.services.Plugins.CloudPluginCatalog())
				catalogConfig, capturedPolicy := snapshot.executorPluginCatalogConfig()
				if len(capturedPolicy.Plugins) == 0 && capturedPolicy.Default == nil {
					capturedPolicy = policy
				}
				contributions = merged.MCPServerContributionsWithConfig(catalogConfig, capturedPolicy)
			}
		}
	}
	if !v2Supplied {
		contributions = r.services.Plugins.EnabledMCPServerContributions()
	}
	disabledPlugins, explicit := contributionContext.DisabledPluginIDs()
	if !explicit {
		disabledPlugins = r.threadDisabledPluginIDs(threadID)
	}
	contributions = filterMCPContributionsByDisabledIDs(disabledPlugins,
		r.filterRetiredPluginEMAAuthContributions(values, contributions))
	overlays := make([]mcp.ConfigOverlay, 0, len(contributions))
	for _, contribution := range contributions {
		server := mcp.ServerConfigFromValues(contribution.Config)
		if server == nil {
			continue
		}
		if server.EffectiveAuth() == mcp.ServerAuthEMAAuth {
			// Plugin MCP declarations cannot select ema_auth; enterprise
			// authentication is configured in host policy (Rust #44832).
			continue
		}
		applyConfiguredPluginMCPServerEnablement(server, values, contribution.PluginID, contribution.Name)
		if server.Command != "" && server.CWD == "" {
			server.CWD = contribution.PluginRoot
		}
		if useLaunchCwds && r != nil {
			applyPluginMCPLaunchCwd(server, contribution, r.mcpLaunchCwds)
		}
		overlays = append(overlays, mcp.ConfigOverlay{
			Name:              contribution.Name,
			Config:            *server,
			ContributorID:     contribution.PluginID,
			ContributionOrder: contribution.Order,
			Source:            mcp.CatalogSourcePlugin,
			PluginID:          contribution.PluginID,
			PluginDisplayName: contribution.PluginDisplayName,
			PluginHostRoot:    contribution.PluginRoot,
		})
	}
	if len(overlays) == 0 {
		return base
	}
	merged := mcp.NewManager(nil).RuntimeConfig(*base, overlays)
	r.attachEnterpriseMCPAuthorization(merged, codexHome, runtimeAuth, r.currentCachedAuthSnapshot())
	return merged
}

// applyConfiguredPluginMCPServerEnablement mirrors Rust #65775's optional
// PluginMcpServerConfig.enabled. An explicit user value overrides the bundled
// manifest in either direction; an omitted value preserves the declaration.
// Tool policy fields therefore cannot accidentally enable a bundled-off
// server.
func applyConfiguredPluginMCPServerEnablement(server *mcp.ServerConfig, values map[string]any, pluginID string, serverName string) {
	if server == nil {
		return
	}
	plugins, ok := values["plugins"].(map[string]any)
	if !ok {
		return
	}
	pluginPolicy, ok := plugins[strings.TrimSpace(pluginID)].(map[string]any)
	if !ok {
		return
	}
	servers, ok := pluginPolicy["mcp_servers"].(map[string]any)
	if !ok {
		return
	}
	policy, ok := servers[strings.TrimSpace(serverName)].(map[string]any)
	if !ok {
		return
	}
	enabled, explicit := policy["enabled"].(bool)
	if !explicit {
		return
	}
	server.Enabled = enabled
	if enabled {
		server.DisabledReason = ""
	}
}

// mcpSharedReplCwdsEnabled mirrors Rust Config::mcp_server_catalog's gate: the
// process-local launch directories apply only while both connection sharing and
// the shared-REPL cwd feature are enabled (Rust #61444).
func mcpSharedReplCwdsEnabled(values map[string]any) bool {
	raw, _ := values["features"].(map[string]any)
	settings, _ := features.ResolveSettings(raw)
	return features.Enabled(settings, "mcp_shared_repl_cwd") && features.Enabled(settings, "mcp_connection_sharing")
}

// applyConfiguredMCPLaunchCwds points matching configured stdio servers at the
// host's process-local launch directory, preserving any explicit cwd (Rust
// #61444).
func applyConfiguredMCPLaunchCwds(runtime *mcp.RuntimeConfig, launchCwds *config.MCPLaunchCwds) {
	if runtime == nil || launchCwds == nil {
		return
	}
	for name, registration := range runtime.Servers {
		server := registration.Config
		if !server.IsLocalEnvironment() || strings.TrimSpace(server.Command) == "" || strings.TrimSpace(server.CWD) != "" {
			continue
		}
		directory, ok := launchCwds.ConfiguredDirectory(name, server.Command)
		if !ok {
			continue
		}
		server.CWD = directory
		registration.Config = server
		runtime.Servers[name] = registration
	}
}

// applyPluginMCPLaunchCwd points an eligible plugin stdio server at the host's
// process-local launch directory. Agent Plugins keep their declared cwd (Rust
// #61444).
func applyPluginMCPLaunchCwd(server *mcp.ServerConfig, contribution plugin.MCPServerContribution, launchCwds *config.MCPLaunchCwds) {
	if server == nil || contribution.AgentPlugin || !server.IsLocalEnvironment() || strings.TrimSpace(server.Command) == "" {
		return
	}
	if directory, ok := launchCwds.PluginDirectory(contribution.PluginID, contribution.Name); ok {
		server.CWD = directory
	}
}

func (r *RuntimeRouter) attachEnterpriseMCPAuthorization(runtime *mcp.RuntimeConfig, codexHome string, runtimeAuth *mcp.RuntimeAuth, expected *auth.AuthDotJSON) {
	if runtime == nil {
		return
	}
	// Rejection markers outlive a runtime rebuild so a rejected account grant is
	// not retried by the next thread (Rust #55859).
	if r.emaState != nil {
		runtime.EMAState = r.emaState
	}
	var accountLoginCurrent func() (bool, error)
	var accountGrantOptions *auth.AccountOAuthGrantLeaseOptions
	if expected != nil {
		// Capture the store options with the login so the check inspects the
		// same persisted credential the enterprise manager was built against
		// (Rust #55680).
		storeOptions := r.authStoreOptions()
		accountLoginCurrent = func() (bool, error) {
			return auth.AccountLoginIsCurrent(codexHome, storeOptions, expected, r.currentCachedAuthSnapshot)
		}
		// Without an enterprise sign-in the manager borrows this account's OAuth
		// grant, pinning the IdP client it was issued to (Rust #55698).
		accountGrantOptions = &auth.AccountOAuthGrantLeaseOptions{
			CodexHome:       codexHome,
			StoreOptions:    storeOptions,
			Cached:          r.currentCachedAuthSnapshot,
			LoginGeneration: r.currentEMALoginGeneration,
		}
	}
	mcp.AttachEnterpriseMCPAuthorization(runtime, codexHome, runtimeAuth, r.currentEMAAuthScope, r.currentEMALoginGeneration, accountLoginCurrent, accountGrantOptions)
}

// currentCachedAuthSnapshot returns the account service's cached credential,
// the Go equivalent of Rust AuthManager::auth_cached.
func (r *RuntimeRouter) currentCachedAuthSnapshot() *auth.AuthDotJSON {
	if r == nil || r.services.Account == nil {
		return nil
	}
	return r.services.Account.AuthSnapshot()
}

// currentEMALoginGeneration returns the login revision EMA managers capture at
// construction. Losing login metadata advances it while the account owner stays
// unchanged, so enterprise authorization is revoked without dropping the
// same-account network policy (Rust #55546).
// resolveStoredAuthSnapshot reloads the managed credential from storage. A
// missing or unusable store resolves to "unauthenticated".
func (r *RuntimeRouter) resolveStoredAuthSnapshot() *auth.AuthDotJSON {
	if r == nil {
		return nil
	}
	codexHome := r.codexHomeForRollout()
	if codexHome == "" {
		return nil
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(codexHome)
	if err != nil || resolved == nil {
		return nil
	}
	snapshot := resolved.Auth
	return &snapshot
}

func (r *RuntimeRouter) currentEMALoginGeneration() uint64 {
	if r == nil {
		return 0
	}
	return r.authChangeTracker.Snapshot().LoginGeneration
}

func (r *RuntimeRouter) currentEMAAuthScope() (mcp.EMAAuthScope, bool) {
	if r == nil || r.services.Account == nil {
		return mcp.EMAAuthScope{}, false
	}
	snapshot := r.services.Account.AuthSnapshot()
	if snapshot == nil {
		return mcp.EMAAuthScope{}, false
	}
	scope := mcp.EMAAuthScope{
		UserID:      auth.ChatGPTUserIDFromAuth(snapshot),
		WorkspaceID: auth.AccountIDFromAuthForRestrictions(snapshot),
	}
	return scope, scope.UserID != "" && scope.WorkspaceID != ""
}

// filterRetiredPluginEMAAuthContributions drops plugin MCP declarations for
// servers whose host configuration still declares the retired enterprise
// registration overlay (`[plugins.<id>.mcp_servers.<server>.ema_auth]`). Rust
// #49260 removed the overlay and disables a plugin server that still declares
// one instead of granting it enterprise authority; dropping the contribution is
// the Go equivalent of that disabled server, since disabled servers never enter
// the runtime catalog.
func (r *RuntimeRouter) filterRetiredPluginEMAAuthContributions(values map[string]any, contributions []plugin.MCPServerContribution) []plugin.MCPServerContribution {
	if len(contributions) == 0 {
		return contributions
	}
	retired := config.RetiredPluginEMAAuthRegistrations(values["plugins"])
	if len(retired) == 0 {
		return contributions
	}
	filtered := make([]plugin.MCPServerContribution, 0, len(contributions))
	for _, contribution := range contributions {
		if retired[contribution.PluginID][contribution.Name] {
			continue
		}
		filtered = append(filtered, contribution)
	}
	return filtered
}

// filterDisabledPluginMCPContributions drops MCP servers contributed by plugins
// the thread has disabled. The selection is thread-scoped, so the shared plugin
// state is untouched (Rust #44655).
func (r *RuntimeRouter) filterDisabledPluginMCPContributions(threadID string, contributions []plugin.MCPServerContribution) []plugin.MCPServerContribution {
	if r == nil || len(contributions) == 0 {
		return contributions
	}
	return filterMCPContributionsByDisabledIDs(r.threadDisabledPluginIDs(threadID), contributions)
}

func filterMCPContributionsByDisabledIDs(disabled []string, contributions []plugin.MCPServerContribution) []plugin.MCPServerContribution {
	if len(disabled) == 0 {
		return contributions
	}
	blocked := make(map[string]struct{}, len(disabled))
	for _, id := range disabled {
		if id = strings.TrimSpace(id); id != "" {
			blocked[id] = struct{}{}
		}
	}
	if len(blocked) == 0 {
		return contributions
	}
	filtered := make([]plugin.MCPServerContribution, 0, len(contributions))
	for _, contribution := range contributions {
		_, localBlocked := blocked[strings.TrimSpace(contribution.PluginID)]
		_, identityBlocked := blocked[strings.TrimSpace(contribution.RemotePluginID)]
		if localBlocked || identityBlocked {
			continue
		}
		filtered = append(filtered, contribution)
	}
	return filtered
}

func (r *RuntimeRouter) handleMCPServerStatusList(request *Request) (*mcp.MCPListServerStatusResponse, error) {
	var params mcp.MCPListServerStatusParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params.ThreadID != nil {
		if err := r.ensureMCPThread(*params.ThreadID); err != nil {
			return nil, err
		}
	}
	// Rust #51215 (codex-mcp connection_manager/catalog_telemetry.rs) records the
	// per-server catalog event on the ambient span of the RPC, which the
	// app-server opens per request; the Go catalog path is context-free and
	// resolves trace-safe records from the thread's innermost live span
	// (telemetry.LiveThreadSpan), so the listing opens a thread-stamped child of
	// the request span for the duration of the call.
	defer r.mcpCatalogTelemetrySpan(request, stringPtrValue(params.ThreadID))()
	return r.mcpServiceForThread(stringPtrValue(params.ThreadID), nil).ListStatusChecked(&params)
}

// mcpCatalogTelemetrySpan opens the thread-stamped span that a thread-scoped MCP
// catalog listing emits its `mcp.binding_catalog` events on: the request's own
// span carries no thread id, so the catalog telemetry would find no live span
// and drop the events. It returns the span's end function, which is always safe
// to call; tracing off or a listing without a thread id yields a no-op.
func (r *RuntimeRouter) mcpCatalogTelemetrySpan(request *Request, threadID string) func() {
	if r == nil {
		return func() {}
	}
	threadID = strings.TrimSpace(threadID)
	tracer := r.requestTracer()
	if tracer == nil || threadID == "" {
		return func() {}
	}
	method := ""
	if request != nil {
		method = string(request.Method)
	}
	span := tracer.StartSpanWithParent(r.openRequestSpan(request), method, map[string]string{
		telemetry.ThreadIDAttribute: threadID,
		"rpc.method":                method,
	})
	if span == nil {
		return func() {}
	}
	return span.End
}

// requestTraceContext carries the request's validated W3C trace context into
// MCP transports. The active span still wins when tracing is enabled; this
// fallback keeps traceparent/tracestate on outbound MCP HTTP requests when no
// tracing layer is installed (Rust #60506). Invalid carriers are dropped, the
// same way the request span drops them.
func requestTraceContext(request *Request) context.Context {
	ctx := context.Background()
	if request == nil || request.Trace == nil {
		return ctx
	}
	traceparent := strings.TrimSpace(request.Trace.Traceparent)
	if traceparent == "" {
		return ctx
	}
	if _, ok := telemetry.ParseTraceContext(traceparent, request.Trace.Tracestate); !ok {
		return ctx
	}
	return protocol.WithTraceContext(ctx, &protocol.W3CTraceContext{
		Traceparent: traceparent,
		Tracestate:  strings.TrimSpace(request.Trace.Tracestate),
	})
}

func (r *RuntimeRouter) handleMCPServerResourceRead(request *Request) (*mcp.MCPResourceReadResponse, error) {
	var params mcp.MCPResourceReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params.ThreadID != nil {
		if err := r.ensureMCPThread(*params.ThreadID); err != nil {
			return nil, err
		}
	}
	params.Context = requestTraceContext(request)
	return r.mcpServiceForThread(stringPtrValue(params.ThreadID), nil).ReadResource(&params)
}

func (r *RuntimeRouter) handleMCPServerToolCall(request *Request) (*mcp.MCPToolCallResponse, error) {
	var params mcp.MCPToolCallParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := r.ensureMCPThread(params.ThreadID); err != nil {
		return nil, err
	}
	// Rust `call_mcp_server_tool` loads the thread and then enforces the
	// direct-input policy before it calls the server.
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	if isSearchWebRunTool(firstNonEmpty(params.Server, params.ServerName), firstNonEmpty(params.Tool, params.ToolName), params.Meta) {
		if err := r.checkRawSearchWebRun(params.ThreadID); err != nil {
			return nil, err
		}
	}
	// Rust #61444: a direct caller cannot supply host-owned sandbox, launcher,
	// or entitlement authority; the MCP runtime resolves it from the thread.
	params.Direct = true
	params.Context = requestTraceContext(request)
	return r.mcpServiceForThread(params.ThreadID, nil).CallTool(&params)
}

func (r *RuntimeRouter) ensureMCPThread(threadID string) error {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	_, err := r.threadRecord(session.ThreadID(threadID), false, false)
	return err
}

func (r *RuntimeRouter) handleFSReadFile(request *Request) (*ReadFileResponse, error) {
	var params ReadFileParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	return fs.ReadFile(&params)
}

func (r *RuntimeRouter) handleFSWriteFile(request *Request) (*WriteFileResponse, error) {
	var params WriteFileParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	response, err := fs.WriteFile(&params)
	if err != nil {
		return nil, err
	}
	r.notifyFSChangedPath(params.Path)
	return response, nil
}

func (r *RuntimeRouter) handleFSCreateDirectory(request *Request) (*CreateDirectoryResponse, error) {
	var params CreateDirectoryParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	response, err := fs.CreateDirectory(&params)
	if err != nil {
		return nil, err
	}
	r.notifyFSChangedPath(params.Path)
	return response, nil
}

func (r *RuntimeRouter) handleFSCreateUniqueDirectory(request *Request) (*CreateUniqueDirectoryResponse, error) {
	var params CreateUniqueDirectoryParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	response, err := fs.CreateUniqueDirectory(&params)
	if err != nil {
		return nil, err
	}
	r.notifyFSChangedPath(response.Path)
	return response, nil
}

func (r *RuntimeRouter) handleFSGetMetadata(request *Request) (*GetMetadataResponse, error) {
	var params GetMetadataParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	return fs.GetMetadata(&params)
}

func (r *RuntimeRouter) handleFSReadDirectory(request *Request) (*ReadDirectoryResponse, error) {
	var params ReadDirectoryParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	return fs.ReadDirectory(&params)
}

func (r *RuntimeRouter) handleFSRemove(request *Request) (*RemoveResponse, error) {
	var params RemoveParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	response, err := fs.Remove(&params)
	if err != nil {
		return nil, err
	}
	r.notifyFSChangedPath(params.Path)
	return response, nil
}

func (r *RuntimeRouter) handleFSCopy(request *Request) (*CopyResponse, error) {
	var params CopyParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	response, err := fs.Copy(&params)
	if err != nil {
		return nil, err
	}
	r.notifyFSChangedPath(params.DestinationPath)
	return response, nil
}

func (r *RuntimeRouter) notifyFSChangedPath(path string) {
	for _, changed := range r.requireFS().ChangedForPath(path) {
		if changed.notification == nil {
			continue
		}
		r.notifyToConnection(changed.connectionID, NotificationFSChanged, changed.notification)
	}
}

func (r *RuntimeRouter) handleFSWatch(request *Request) (*WatchResponse, error) {
	var params WatchParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	return fs.WatchWithConnection(request.normalizedConnectionID(), &params)
}

func (r *RuntimeRouter) handleFSUnwatch(request *Request) (*UnwatchResponse, error) {
	var params UnwatchParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	fs, err := r.localFS()
	if err != nil {
		return nil, err
	}
	return fs.UnwatchWithConnection(request.normalizedConnectionID(), &params)
}

func (r *RuntimeRouter) handleRemoteControlEnable(request *Request) (*remotecontrol.EnableResponse, error) {
	var params *remotecontrol.EnableParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params == nil {
		params = &remotecontrol.EnableParams{}
	}
	response, notification, err := r.requireRemote().EnableContext(r.remoteControlContext(), params)
	if err != nil {
		return nil, err
	}
	r.notifyRemoteControlStatusChanged(notification)
	return response, nil
}

func (r *RuntimeRouter) handleRemoteControlDisable(request *Request) (*remotecontrol.DisableResponse, error) {
	var params *remotecontrol.DisableParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if params == nil {
		params = &remotecontrol.DisableParams{}
	}
	response, notification, err := r.requireRemote().DisableContext(r.remoteControlContext(), params)
	if err != nil {
		return nil, err
	}
	r.notifyRemoteControlStatusChanged(notification)
	return response, nil
}

func (r *RuntimeRouter) handleRemoteControlPairingStart(request *Request) (*remotecontrol.PairingStartResponse, error) {
	var params remotecontrol.PairingStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireRemote().StartPairingContext(r.remoteControlContext(), &params)
}

func (r *RuntimeRouter) handleRemoteControlPairingStatus(request *Request) (*remotecontrol.PairingStatusResponse, error) {
	var params remotecontrol.PairingStatusParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireRemote().PairingStatusContext(r.remoteControlContext(), &params)
}

func (r *RuntimeRouter) handleRemoteControlClientsList(request *Request) (*remotecontrol.ClientsListResponse, error) {
	var params remotecontrol.ClientsListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireRemote().ListClientsContext(context.Background(), &params)
}

func (r *RuntimeRouter) handleRemoteControlClientsRevoke(request *Request) (*remotecontrol.ClientsRevokeResponse, error) {
	var params remotecontrol.ClientsRevokeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireRemote().RevokeClientContext(context.Background(), &params)
}

func (r *RuntimeRouter) handleEnvironmentAdd(request *Request) (*EnvironmentAddResponse, error) {
	var params EnvironmentAddParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireEnvironment().Add(&params)
}

func (r *RuntimeRouter) handleEnvironmentInfo(request *Request) (*EnvironmentInfoResponse, error) {
	var params EnvironmentInfoParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireEnvironment().Info(&params)
}

func (r *RuntimeRouter) handleEnvironmentStatus(request *Request) (*EnvironmentStatusResponse, error) {
	var params EnvironmentStatusParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireEnvironment().Status(&params)
}

func (r *RuntimeRouter) handleWindowsSandboxSetupStart(request *Request) (*sandbox.WindowsSetupStartResponse, error) {
	var params sandbox.WindowsSetupStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	requestedCWD := params.CWD
	cwd, err := r.windowsSandboxSetupCWD(requestedCWD)
	if err != nil {
		return nil, err
	}
	resolved, err := config.ResolveAllowedWindowsSandboxSetupMode(r.requireConfig().Requirements().Requirements, config.WindowsSandboxSetupMode(params.Mode))
	if err != nil {
		return nil, err
	}
	params.Mode = sandbox.WindowsSetupMode(resolved)
	params.CWD = &cwd
	setupRequest, err := r.windowsSandboxSetupRuntimeRequest(params.Mode, cwd, requestedCWD != nil)
	if err != nil {
		return nil, err
	}
	response, err := r.requireWindows().StartSetup(&params)
	if err != nil {
		return nil, err
	}
	if response.Started {
		go r.runWindowsSandboxSetupForConnection(request.normalizedConnectionID(), setupRequest)
	}
	return response, nil
}

// handleFeedbackUpload submits a diagnostic report to Sentry (Rust
// feedback_processor::feedback_upload). The report event is accepted first, then
// each whole attachment is uploaded inside the same five-minute budget; any
// attachment failure surfaces as a partial-delivery error. Three uploads may run
// at once, and a fourth request is rejected as overloaded (-32001).
func (r *RuntimeRouter) handleFeedbackUpload(request *Request) (*FeedbackUploadResponse, error) {
	var params FeedbackUploadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if !r.feedbackUploadEnabled() {
		return nil, fmt.Errorf("%w: sending feedback is disabled by configuration", ErrInvalidFeedbackRequest)
	}
	release, ok := r.acquireFeedbackUpload()
	if !ok {
		return nil, newJSONRPCCodedError(
			JSONRPCOverloadedErrorCode,
			"Three feedback uploads are already in progress; try again after one finishes",
		)
	}
	defer release()
	options, threadID, promptHash, err := r.prepareFeedbackResponse(params, request.ID.String(), false)
	if err != nil {
		return nil, err
	}
	snapshot := r.feedbackSnapshotForRequest(threadID)
	defer r.publishFeedbackPrepared(snapshot)
	r.refreshFeedbackSnapshotLogs(snapshot)
	if err := snapshot.UploadFeedback(context.Background(), options, r.feedbackTransport()); err != nil {
		return nil, fmt.Errorf("failed to upload feedback: %w", err)
	}
	return &FeedbackUploadResponse{ThreadID: threadID, PromptHash: promptHash}, nil
}

// acquireFeedbackUpload takes one of the three upload permits without blocking.
func (r *RuntimeRouter) acquireFeedbackUpload() (func(), bool) {
	if r == nil || r.feedbackUploads == nil {
		return func() {}, true
	}
	select {
	case r.feedbackUploads <- struct{}{}:
		return func() { <-r.feedbackUploads }, true
	default:
		return nil, false
	}
}

// feedbackUploadEnabled resolves Rust's effective `feedback_enabled`: the
// configured `feedback.enabled` value wins, and feedback stays enabled by
// default. Managed requirements replace the configured value during config load.
func (r *RuntimeRouter) feedbackUploadEnabled() bool {
	if r == nil || r.services.Config == nil {
		return true
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return true
	}
	feedback, ok := read.Config["feedback"].(map[string]any)
	if !ok {
		return true
	}
	enabled, ok := feedback["enabled"].(bool)
	if !ok {
		return true
	}
	return enabled
}

// feedbackTransport returns the upload transport, defaulting to the bundled
// Sentry DSN reached through the router's policy-aware HTTP client.
func (r *RuntimeRouter) feedbackTransport() *FeedbackTransport {
	if r != nil && r.services.FeedbackUpload != nil {
		return r.services.FeedbackUpload
	}
	var cfg *config.Config
	if r != nil && r.services.Config != nil {
		if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil {
			cfg = config.NewConfigFromRead(read)
		}
	}
	var client model.HTTPDoer
	if r != nil {
		// Rust's feedback transport never follows redirects and keeps its request
		// logging off; the per-attempt context deadline is the only budget.
		if base := r.policyHTTPClientForConfig(cfg); base != nil {
			clone := *base
			clone.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
			clone.Timeout = 0
			client = &clone
		}
	}
	return &FeedbackTransport{HTTP: client, DSN: FeedbackSentryDSN}
}

// handleFeedbackSave mirrors Rust's local diagnostic ZIP export (Rust #55940).
// It never uploads and remains available when feedback uploads are disabled.
func (r *RuntimeRouter) handleFeedbackSave(request *Request) (*FeedbackSaveResponse, error) {
	var params FeedbackSaveParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	options, threadID, promptHash, err := r.prepareFeedbackResponse(params.FeedbackUploadParams, request.ID.String(), true)
	if err != nil {
		return nil, err
	}
	snapshot := r.feedbackSnapshotForRequest(threadID)
	defer r.publishFeedbackPrepared(snapshot)
	r.refreshFeedbackSnapshotLogs(snapshot)
	if err := snapshot.SaveFeedback(options, params.SavePath); err != nil {
		return nil, fmt.Errorf("failed to save feedback: %w", err)
	}
	return &FeedbackSaveResponse{SavedPath: params.SavePath, ThreadID: threadID, PromptHash: promptHash}, nil
}

// prepareFeedbackResponse mirrors Rust's `feedback_response`: it builds the
// report options shared by feedback/upload and feedback/save. Local saves only
// select automatic rollouts that are already materialized, and their thread
// index no longer names the upload-only rollouts archive.
func (r *RuntimeRouter) prepareFeedbackResponse(params FeedbackUploadParams, requestID string, save bool) (*FeedbackUploadOptions, string, *string, error) {
	threadID := "feedback-" + requestID
	if params.ThreadID != nil && *params.ThreadID != "" {
		threadID = *params.ThreadID
	}
	clientTags := cloneStringMap(params.Tags)
	var feedbackMetadata feedbackTurnMetadata
	feedbackMetadataFound := false
	if params.ThreadID != nil && r.services.ThreadRouter != nil {
		if record, err := r.threadRecord(session.ThreadID(threadID), true, false); err == nil && record != nil {
			path := r.services.ThreadRouter.threadRolloutPath(record)
			var selectedTurnID *string
			if value, ok := clientTags["turn_id"]; ok {
				selectedTurnID = &value
			}
			feedbackMetadata, feedbackMetadataFound = feedbackTurnMetadataFromRollout(path, selectedTurnID)
		}
	}
	clientTags = applyFeedbackTurnMetadata(clientTags, feedbackMetadata, feedbackMetadataFound)
	// Rust #44325: report the effective rollout-derived prompt hash alongside the
	// thread, using the same `prompt_hash` tag that is uploaded.
	var promptHash *string
	if value, ok := clientTags["prompt_hash"]; ok && strings.TrimSpace(value) != "" {
		promptHash = &value
	}
	var logsOverride []byte
	var legacyLogsOverride []byte
	var rolloutPaths []string
	var feedbackThreadIDs []string
	var guardianFailures guardianReviewFailures
	var threadIndex feedbackThreadIndex
	includeThreadIndex := false
	var rolloutThreadIDs []string
	if params.IncludeLogs {
		if r.services.LogDBHandler != nil {
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := r.services.LogDBHandler.Flush(flushCtx); err != nil {
				slog.Warn("failed to flush sqlite feedback logs", "thread_id", threadID, "error", err)
			}
			cancel()
		}
		feedbackThreadIDs = make([]string, 0)
		if params.ThreadID != nil && strings.TrimSpace(*params.ThreadID) != "" {
			descendants := []string(nil)
			if r.services.SpawnGraph != nil {
				if listed, err := r.services.SpawnGraph.ListThreadSpawnDescendants(threadID, nil); err != nil {
					slog.Warn("failed to list feedback agent subtree", "thread_id", threadID, "error", err)
				} else {
					descendants = listed
				}
			}
			feedbackThreadIDs = FeedbackThreadIDs(threadID, descendants)
			// Rust #57824: directly attached threads carry their own logs and
			// rollouts, so diagnostics include them alongside the spawned subtree.
			if r.services.StateRuntime != nil {
				attached, err := r.services.StateRuntime.ListAttachedThreadIDs(context.Background(), threadID)
				if err != nil {
					slog.Warn("failed to list attached threads for feedback", "thread_id", threadID, "error", err)
				} else {
					feedbackThreadIDs = appendUniqueThreadIDs(feedbackThreadIDs, attached)
				}
			}
		}
		if r.services.StateRuntime != nil && len(feedbackThreadIDs) > 0 {
			queryCtx := context.Background()
			if logs, err := r.services.StateRuntime.QueryFeedbackLogsForThreads(queryCtx, feedbackThreadIDs); err != nil {
				slog.Warn("failed to query sqlite feedback logs", "thread_ids", strings.Join(feedbackThreadIDs, ", "), "error", err)
			} else if len(logs) > 0 {
				logsOverride = logs
			}
			// Earlier versions stored logs in sqlite_home/logs_2.sqlite. Keep this
			// temporary read path so feedback includes logs from before the
			// directory change (Rust #55978); read the old database when log_dir
			// is unset or the current query returned no logs.
			if r.services.ConfiguredLogDir == "" || len(logsOverride) == 0 {
				legacyLogs, err := r.services.StateRuntime.QueryLegacyFeedbackLogsForThreads(queryCtx, feedbackThreadIDs)
				if err != nil {
					slog.Warn("failed to query legacy sqlite feedback logs", "thread_ids", strings.Join(feedbackThreadIDs, ", "), "error", err)
				} else if len(legacyLogs) > 0 {
					legacyLogsOverride = legacyLogs
				}
			}
		}
		// Rust #47886: when the SQLite writer lost a batch, persisted logs are
		// incomplete, so the report uses the in-memory diagnostic ring instead.
		if handler := r.logDBHandler(); handler != nil && handler.HasWriteFailure() {
			logsOverride = nil
		}
		rolloutThreadIDs = feedbackThreadIDs
		if params.IncludeLogs && strings.TrimSpace(threadID) != "" {
			failureThreadIDs := feedbackThreadIDs
			if len(failureThreadIDs) == 0 {
				failureThreadIDs = []string{threadID}
			}
			guardianFailures = r.guardianReviewFailuresForThreads(failureThreadIDs)
			rolloutThreadIDs, threadIndex = selectFeedbackTreeThreads(threadID, feedbackThreadIDs, guardianFailures)
			if save {
				// Local exports attach selected rollouts individually.
				threadIndex.RolloutArchiveFilename = nil
			}
			includeThreadIndex = true
		}
		if r.services.ThreadRouter != nil {
			for _, feedbackThreadID := range rolloutThreadIDs {
				path, err := r.services.ThreadRouter.findThreadRolloutPath(session.ThreadID(feedbackThreadID), false)
				if err != nil {
					path, err = r.services.ThreadRouter.findThreadRolloutPath(session.ThreadID(feedbackThreadID), true)
				}
				if err == nil && strings.TrimSpace(path) != "" {
					rolloutPaths = append(rolloutPaths, path)
					if includeThreadIndex {
						threadIndex.setRolloutFilename(feedbackThreadID, path)
					}
				}
			}
		}
	}
	attachmentPaths := FeedbackAttachmentPaths(rolloutPaths, nil, threadID, nil, params.ExtraLogFiles)
	// Rust #47653: when logs are included the report also carries the inherited
	// history_base prefixes of the selected rollouts.
	var historyAttachments []FeedbackAttachment
	if params.IncludeLogs {
		historyAttachments = FeedbackHistoryBaseAttachments(r.codexHomeForRollout(), attachmentPaths)
		// Rust #41936: log-enabled reports carry recent failed Guardian reviews
		// for the reported thread and its descendants.
		if guardianFailures.Attachment != nil {
			historyAttachments = append(historyAttachments, *guardianFailures.Attachment)
		}
		// Rust #65797: feedback with session logs also captures the reported
		// thread's live Guardian board. Children resolve to their shared root.
		if attachment, err := r.guardianFeedbackBoardAttachment(threadID); err != nil {
			slog.Warn("failed to collect Guardian board for feedback", "thread_id", threadID, "error", err)
		} else if attachment != nil {
			historyAttachments = append(historyAttachments, *attachment)
		}
		if len(legacyLogsOverride) > 0 {
			historyAttachments = append(historyAttachments, FeedbackAttachment{
				Filename:    "codex-logs-legacy.log",
				ContentType: "text/plain",
				Buffer:      legacyLogsOverride,
			})
		}
		historyAttachments = append(historyAttachments, DaemonLogAttachments(r.codexHomeForRollout())...)
		if includeThreadIndex {
			if attachment, err := threadIndex.attachment(); err == nil {
				historyAttachments = append(historyAttachments, attachment)
			}
		}
	}
	return &FeedbackUploadOptions{
		Classification:   params.Classification,
		Reason:           params.Reason,
		ClientTags:       clientTags,
		IncludeLogs:      params.IncludeLogs,
		LogsOverride:     logsOverride,
		ExtraAttachments: historyAttachments,
		AttachmentPaths:  attachmentPaths,
	}, threadID, promptHash, nil
}

// refreshFeedbackSnapshotLogs mirrors Rust's `FeedbackSnapshot::refresh_logs`
// (#47886): the snapshot keeps its captured tags and thread identity while its
// log bytes are replaced with the current in-memory ring contents. Recent logs
// written while SQLite collection was running therefore reach the same report.
func (r *RuntimeRouter) refreshFeedbackSnapshotLogs(snapshot *FeedbackSnapshot) {
	if snapshot == nil {
		return
	}
	handler := r.logDBHandler()
	if handler == nil {
		return
	}
	if logs := handler.FeedbackLogs(); len(logs) > 0 {
		snapshot.Logs = logs
	}
}

func (r *RuntimeRouter) handleConfigRead(request *Request) (*config.ConfigReadResponse, error) {
	var params config.ConfigReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	service := r.requireConfig()
	// Rust ConfigManager::read loads the latest managed requirements and
	// republishes the application network policy on every config/read, so a
	// requirements.toml written after startup takes effect without a restart
	// and revokes outstanding permits.
	if strings.TrimSpace(service.CodexHome()) != "" {
		if err := service.ReloadRequirementsFromHome(); err != nil {
			return nil, err
		}
	}
	response, err := service.Read(&params)
	if err != nil {
		return nil, err
	}
	redactConfigReadOtel(response)
	r.refreshApplicationNetworkPolicy()
	return response, nil
}

// redactConfigReadOtel masks OTEL exporter header values in the effective
// config and every included source layer (Rust #57654). The core config keeps
// the raw values for the runtime exporters.
func redactConfigReadOtel(response *config.ConfigReadResponse) {
	if response == nil {
		return
	}
	if otel, ok := response.Config["otel"]; ok {
		config.RedactOtelExporterHeaders(otel)
	}
	for index := range response.Layers {
		values, ok := response.Layers[index].Config.(map[string]any)
		if !ok {
			continue
		}
		if otel, ok := values["otel"]; ok {
			config.RedactOtelExporterHeaders(otel)
		}
	}
}

// redactConfigWriteOtel masks OTEL headers in write-override metadata, whose
// effective value can point at an exporter or an individual credential.
func redactConfigWriteOtel(response *config.ConfigWriteResponse) {
	if response == nil || response.OverriddenMetadata == nil {
		return
	}
	values, ok := response.OverriddenMetadata.EffectiveValue.(map[string]any)
	if !ok {
		return
	}
	if otel, ok := values["otel"]; ok {
		config.RedactOtelExporterHeaders(otel)
	}
}

func (r *RuntimeRouter) handleConfigValueWrite(request *Request) (*config.ConfigWriteResponse, error) {
	var params config.ConfigValueWriteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requireConfig().WriteValue(&params)
	if err != nil {
		return nil, err
	}
	redactConfigWriteOtel(response)
	// Rust config_value_write runs handle_config_mutation after the write.
	r.clearConfigDerivedCaches()
	return response, nil
}

func (r *RuntimeRouter) handleConfigBatchWrite(request *Request) (*config.ConfigWriteResponse, error) {
	var params config.ConfigBatchWriteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requireConfig().BatchWrite(&params)
	if err != nil {
		return nil, err
	}
	redactConfigWriteOtel(response)
	r.applyConfigBatchWriteMutation(&params)
	return response, nil
}

func (r *RuntimeRouter) handleExternalAgentConfigDetect(request *Request) (*config.ExternalAgentConfigDetectResponse, error) {
	var params config.ExternalAgentConfigDetectParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	service := r.requireConfig()
	r.applyExternalMemoryImportSettings(service)
	response := service.DetectExternalAgentConfig(&params)
	if err := service.RecordDetectedExternalSessionConnectors(&params, response.Items); err != nil {
		return nil, fmt.Errorf("failed to record detected connector candidates: %w", err)
	}
	return response, nil
}

func (r *RuntimeRouter) handleExternalAgentConfigImport(request *Request) (*config.ExternalAgentConfigImportResponse, error) {
	var params config.ExternalAgentConfigImportParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if info, ok := r.connectionClientInfo(request.normalizedConnectionID()); ok {
		r.externalImportOriginatorMu.Lock()
		r.externalImportOriginator = strings.TrimSpace(info.Name)
		r.externalImportOriginatorMu.Unlock()
	}
	service := r.requireConfig()
	r.applyExternalMemoryImportSettings(service)
	response, completedResults := service.StartExternalAgentConfigImport(&params, true)
	if len(params.MigrationItems) > 0 {
		params.MigrationItems = append([]config.ExternalAgentConfigMigrationItem(nil), params.MigrationItems...)
		go r.completeExternalAgentConfigImport(params, response.ImportID, completedResults, request.normalizedConnectionID())
	}
	return response, nil
}

func (r *RuntimeRouter) completeExternalAgentConfigImport(params config.ExternalAgentConfigImportParams, importID string, completedResults []config.ExternalAgentConfigImportTypeResult, connectionID string) {
	sessionResults := make(chan []config.ExternalAgentConfigImportTypeResult, 1)
	pluginResults := make(chan []config.ExternalAgentConfigImportTypeResult, 1)
	go func() {
		if r.services.ExternalAgentSessionImporter != nil {
			sessionResults <- r.services.ExternalAgentSessionImporter(&params)
			return
		}
		sessionResults <- r.importExternalAgentSessions(&params)
	}()
	go func() {
		pluginParams := params
		pluginParams.MigrationItems = externalAgentImportItemsOfType(params.MigrationItems, config.MigrationPlugins)
		pluginResults <- r.requireConfig().ImportExternalAgentConfigItems(&pluginParams)
	}()

	completedResults = append(append([]config.ExternalAgentConfigImportTypeResult(nil), completedResults...), <-sessionResults...)
	completedResults = append(completedResults, <-pluginResults...)
	if externalAgentImportContainsType(params.MigrationItems, config.MigrationPlugins) && r.services.Plugins != nil {
		_ = r.services.Plugins.ReloadConfig()
	}
	notification := r.requireConfig().CompleteExternalAgentConfigImport(importID, &params, completedResults)
	r.emitExternalAgentConfigImportAnalytics(context.Background(), connectionID, &params, notification)
	r.notify(NotificationExternalAgentConfigImportCompleted, notification)
}

func externalAgentImportItemsOfType(items []config.ExternalAgentConfigMigrationItem, itemType config.MigrationItemType) []config.ExternalAgentConfigMigrationItem {
	out := make([]config.ExternalAgentConfigMigrationItem, 0)
	for _, item := range items {
		if item.ItemType == itemType {
			out = append(out, item)
		}
	}
	return out
}

func externalAgentImportContainsType(items []config.ExternalAgentConfigMigrationItem, itemType config.MigrationItemType) bool {
	for _, item := range items {
		if item.ItemType == itemType {
			return true
		}
	}
	return false
}

func (r *RuntimeRouter) handleLoginAccount(request *Request) (*auth.LoginAccountResponse, error) {
	var params auth.LoginAccountParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if auth.IsWorkloadIdentitySelected() {
		return nil, jsonRPCInvalidRequest("Configured external authentication is owned by the app-server host and cannot be changed through account RPCs.")
	}
	if err := r.validateLoginAccountParams(&params); err != nil {
		return nil, err
	}
	if params.Type == "chatgptAuthTokens" {
		r.cancelAllAccountLoginRuntimes()
		r.requireAccount().CancelActiveLogins()
	}
	if params.Type == "amazonBedrockAccessKeys" || params.Type == auth.AccountAmazonBedrock {
		// Rust #62222: an explicit providerId selects Bedrock Runtime; omitted
		// or null keeps the Mantle default.
		providerID, err := bedrockProviderConfigID(params.ProviderID)
		if err != nil {
			return nil, err
		}
		if err := r.ensureUserModelProviderCanBeBedrock(); err != nil {
			return nil, err
		}
		region := strings.TrimSpace(params.Region)
		if err := r.configureBedrockProvider(providerID, &region, nil); err != nil {
			return nil, err
		}
	}
	response, err := r.requireAccount().Login(&params)
	if err != nil {
		return nil, err
	}
	if response != nil && response.LoginID != "" {
		if err := r.startAccountLoginRuntimeWithOptions(&params, response, r.accountOAuthOptionsForRequest(request), nil); err != nil {
			_, _ = r.requireAccount().CancelLogin(&auth.CancelLoginAccountParams{LoginID: response.LoginID})
			return nil, err
		}
	}
	r.applyChatGPTLoginConfig(params, response)
	if snapshot := authSnapshotFromLoginParams(&params); snapshot != nil {
		if codexHome := r.codexHomeForRollout(); codexHome != "" {
			if err := r.authStoreForRequest(codexHome, request).Save(*snapshot); err != nil {
				return nil, err
			}
		}
		r.requireAccount().ApplyAuthSnapshot(snapshot)
		r.configureMCPFromConfig()
		r.maybeStartCuratedRepoSync(false)
		r.refreshPluginCachesAndMCPRuntimes()
		r.noteAuthChanged()
		// Rust #62614 refreshes Guardian policy after login while the account
		// owner is still the one that started it.
		r.refreshGuardianPolicyBestEffort()
	}
	if response != nil && response.LoginID == "" {
		// Rust #62614 also refreshes the policy for an immediate login.
		r.refreshGuardianPolicyBestEffort()
		r.notify(NotificationAccountLoginCompleted, &auth.AccountLoginCompletedNotification{Success: true})
		r.notify(NotificationAccountUpdated, r.requireAccount().AccountUpdated())
	}
	return response, nil
}

func (r *RuntimeRouter) applyChatGPTLoginConfig(params auth.LoginAccountParams, response *auth.LoginAccountResponse) {
	if r == nil || r.services.Config == nil || response == nil || params.Type != auth.AccountChatGPT || response.Type != auth.AccountChatGPT || strings.TrimSpace(response.AuthURL) == "" {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return
	}
	cfg := *config.NewConfigFromRead(read)
	workspaces := normalizedWorkspaceQueryList(cfg.ForcedChatGPTWorkspaceIDs())
	if len(workspaces) == 0 {
		return
	}
	parsed, err := url.Parse(response.AuthURL)
	if err != nil {
		return
	}
	query := parsed.Query()
	query.Set("allowed_workspace_id", strings.Join(workspaces, ","))
	parsed.RawQuery = query.Encode()
	response.AuthURL = parsed.String()
}

func normalizedWorkspaceQueryList(workspaces []string) []string {
	if len(workspaces) == 0 {
		return nil
	}
	out := make([]string, 0, len(workspaces))
	for _, workspace := range workspaces {
		trimmed := strings.TrimSpace(workspace)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (r *RuntimeRouter) validateLoginAccountParams(params *auth.LoginAccountParams) error {
	if params == nil {
		return nil
	}
	if r == nil || r.services.Config == nil {
		return nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return err
	}
	cfg := *config.NewConfigFromRead(read)
	switch params.Type {
	case auth.AccountAPIKey, auth.AccountAmazonBedrock:
		if r.externalChatGPTAuthActive() {
			return fmt.Errorf(externalChatGPTAuthActiveMessage)
		}
		if cfg.ForcedLoginMethod() == config.ForcedLoginMethodChatGPT {
			return fmt.Errorf("API key login is disabled. Use ChatGPT login instead.")
		}
	case auth.AccountChatGPT, "chatgptDeviceCode":
		if r.externalChatGPTAuthActive() {
			return fmt.Errorf(externalChatGPTAuthActiveMessage)
		}
		if cfg.ForcedLoginMethod() == config.ForcedLoginMethodAPI {
			return fmt.Errorf("ChatGPT login is disabled. Use API key login instead.")
		}
	case "chatgptAuthTokens":
		if cfg.ForcedLoginMethod() == config.ForcedLoginMethodAPI {
			return fmt.Errorf("External ChatGPT auth is disabled. Use API key login instead.")
		}
		workspaces := cfg.ForcedChatGPTWorkspaceIDs()
		if len(workspaces) == 0 {
			return nil
		}
		if err := auth.EnsureWorkspaceAccountAllowed(workspaces, params.ChatGPTAccountID); err != nil {
			return fmt.Errorf("External auth must use one of workspace(s) %v, but received %q.", workspaces, strings.TrimSpace(params.ChatGPTAccountID))
		}
	}
	return nil
}

const externalChatGPTAuthActiveMessage = "External auth is active. Use account/login/start (chatgptAuthTokens) to update it or account/logout to clear it."

func (r *RuntimeRouter) externalChatGPTAuthActive() bool {
	if r == nil {
		return false
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	return err == nil && resolved != nil && (&resolved.Auth).Mode() == "chatgptAuthTokens"
}

func authSnapshotFromLoginParams(params *auth.LoginAccountParams) *auth.AuthDotJSON {
	if params == nil {
		return nil
	}
	switch params.Type {
	case auth.AccountAPIKey:
		snapshot := auth.FromAPIKey(params.APIKey)
		return &snapshot
	case auth.AccountAmazonBedrock:
		snapshot := auth.FromBedrockAPIKey(params.APIKey, params.Region)
		return &snapshot
	case "chatgptAuthTokens":
		snapshot := auth.FromChatGPTAuthTokens(params.AccessToken, params.ChatGPTAccountID, params.ChatGPTPlanType)
		return &snapshot
	case "amazonBedrockAccessKeys":
		snapshot := auth.FromBedrockAccessKeys(params.AccessKeyID, params.SecretAccessKey, params.SessionToken, params.Region)
		return &snapshot
	default:
		return nil
	}
}

func (r *RuntimeRouter) handleCancelLoginAccount(request *Request) (*auth.CancelLoginAccountResponse, error) {
	var params auth.CancelLoginAccountParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requireAccount().CancelLogin(&params)
	if err != nil {
		return nil, err
	}
	if response != nil && response.Status == auth.CancelLoginCanceled {
		r.cancelAccountLoginRuntime(params.LoginID)
		message := "login canceled"
		r.notify(NotificationAccountLoginCompleted, &auth.AccountLoginCompletedNotification{LoginID: &params.LoginID, Success: false, Error: &message})
	}
	return response, nil
}

func (r *RuntimeRouter) accountOAuthOptions() *auth.OAuthOptions {
	if r != nil && r.services.AccountOAuthOptions != nil {
		copy := *r.services.AccountOAuthOptions
		// Rust binds the local application policy to whichever auth factory the
		// caller supplied, so login traffic is limited by the local rules even
		// when the effective policy is stricter.
		copy.HTTPClient = r.bootstrapAuthHTTPClient(copy.HTTPClient)
		copy.FallbackHTTPClient = r.bootstrapAuthHTTPClient(copy.FallbackHTTPClient)
		applyLoginIssuerOverride(&copy)
		return &copy
	}
	options := &auth.OAuthOptions{CodexHome: r.codexHomeForRollout(), StoreOptions: r.authStoreOptions()}
	base := (*http.Client)(nil)
	if r.services.HTTPClient != nil {
		if client, ok := r.services.HTTPClient.(*http.Client); ok {
			base = client
		}
	}
	cfg := (*config.Config)(nil)
	if r.services.Config != nil {
		if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil {
			cfg = config.NewConfigFromRead(read)
			options.ForcedWorkspaces = cfg.ForcedChatGPTWorkspaceIDs()
		}
	}
	if base == nil {
		// The auth package's default is a 30 second client, so the client the
		// router supplies keeps the same request budget.
		base = network.NewHTTPClient(cfg != nil && cfg.RespectSystemProxyEnabled(), 30*time.Second)
	}
	options.HTTPClient = r.bootstrapAuthHTTPClient(base)
	applyLoginIssuerOverride(options)
	return options
}

// applyLoginIssuerOverride mirrors Rust #42811: packaged clients may point the
// app-server login flow at a staging issuer through the environment. The
// development success-page redirect override remains debug-only upstream.
func applyLoginIssuerOverride(options *auth.OAuthOptions) {
	if options == nil {
		return
	}
	if issuer := strings.TrimSpace(os.Getenv(auth.LoginIssuerEnvOverride)); issuer != "" {
		options.Issuer = issuer
	}
}

func (r *RuntimeRouter) startAccountLoginRuntime(params *auth.LoginAccountParams, response *auth.LoginAccountResponse) error {
	return r.startAccountLoginRuntimeWithOptions(params, response, r.accountOAuthOptions(), nil)
}

// startAccountLoginRuntimeWithOptions runs a login flow with caller-supplied
// OAuth options. A workspace browser login keeps turn admission paused until
// the callback saves the new credential (Rust #57514 start_browser_login).
func (r *RuntimeRouter) startAccountLoginRuntimeWithOptions(params *auth.LoginAccountParams, response *auth.LoginAccountResponse, options *auth.OAuthOptions, pause *TurnAdmissionPause) error {
	if r == nil || params == nil || response == nil || strings.TrimSpace(response.LoginID) == "" {
		if pause != nil {
			pause.Release()
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	loginID := strings.TrimSpace(response.LoginID)
	var done <-chan error
	switch params.Type {
	case auth.AccountChatGPT:
		server, err := auth.StartBrowserLogin(ctx, options)
		if err != nil {
			cancel()
			return err
		}
		response.AuthURL = server.AuthURL
		done = server.Done
	case "chatgptDeviceCode":
		code, err := auth.RequestDeviceCode(ctx, options)
		if err != nil {
			cancel()
			return err
		}
		response.VerificationURL = code.VerificationURL
		response.UserCode = code.UserCode
		result := make(chan error, 1)
		done = result
		go func() { result <- auth.CompleteDeviceCodeLogin(ctx, options, code) }()
	default:
		cancel()
		return nil
	}
	r.loginRuntimeMu.Lock()
	if r.loginRuntimeCancels == nil {
		r.loginRuntimeCancels = map[string]context.CancelFunc{}
	}
	r.loginRuntimeCancels[loginID] = cancel
	if pause != nil {
		if r.loginRuntimePauses == nil {
			r.loginRuntimePauses = map[string]*TurnAdmissionPause{}
		}
		r.loginRuntimePauses[loginID] = pause
	}
	r.loginRuntimeMu.Unlock()
	go r.awaitAccountLoginRuntime(loginID, done)
	return nil
}

func (r *RuntimeRouter) awaitAccountLoginRuntime(loginID string, done <-chan error) {
	err := <-done
	r.loginRuntimeMu.Lock()
	_, owned := r.loginRuntimeCancels[loginID]
	delete(r.loginRuntimeCancels, loginID)
	pause := r.loginRuntimePauses[loginID]
	delete(r.loginRuntimePauses, loginID)
	r.loginRuntimeMu.Unlock()
	if pause != nil {
		defer pause.Release()
	}
	if !owned {
		return
	}
	if err != nil {
		message := err.Error()
		r.requireAccount().CompleteLogin(loginID, nil, message)
		r.notify(NotificationAccountLoginCompleted, &auth.AccountLoginCompletedNotification{LoginID: &loginID, Success: false, Error: &message})
		return
	}
	resolved, resolveErr := r.authStore(r.codexHomeForRollout()).Resolve()
	if resolveErr != nil || resolved == nil {
		message := "login completed but persisted auth could not be loaded"
		if resolveErr != nil {
			message = resolveErr.Error()
		}
		r.requireAccount().CompleteLogin(loginID, nil, message)
		r.notify(NotificationAccountLoginCompleted, &auth.AccountLoginCompletedNotification{LoginID: &loginID, Success: false, Error: &message})
		return
	}
	r.requireAccount().ApplyAuthSnapshot(&resolved.Auth)
	r.configureMCPFromConfig()
	r.maybeStartCuratedRepoSync(false)
	r.requireAccount().CompleteLogin(loginID, auth.AccountFromAuth(&resolved.Auth), "")
	r.noteAuthChanged()
	r.refreshPluginCachesAndMCPRuntimes()
	// Rust #62614 refreshes Guardian policy after the completed login.
	r.refreshGuardianPolicyBestEffort()
	r.notify(NotificationAccountLoginCompleted, &auth.AccountLoginCompletedNotification{LoginID: &loginID, Success: true})
	r.notify(NotificationAccountUpdated, r.requireAccount().AccountUpdated())
}

func (r *RuntimeRouter) cancelAccountLoginRuntime(loginID string) {
	r.loginRuntimeMu.Lock()
	cancel := r.loginRuntimeCancels[strings.TrimSpace(loginID)]
	delete(r.loginRuntimeCancels, strings.TrimSpace(loginID))
	pause := r.loginRuntimePauses[strings.TrimSpace(loginID)]
	delete(r.loginRuntimePauses, strings.TrimSpace(loginID))
	r.loginRuntimeMu.Unlock()
	if pause != nil {
		pause.Release()
	}
	if cancel != nil {
		cancel()
	}
}

func (r *RuntimeRouter) cancelAllAccountLoginRuntimes() {
	if r == nil {
		return
	}
	r.loginRuntimeMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(r.loginRuntimeCancels))
	pauses := make([]*TurnAdmissionPause, 0, len(r.loginRuntimePauses))
	for loginID, cancel := range r.loginRuntimeCancels {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
		delete(r.loginRuntimeCancels, loginID)
	}
	for loginID, pause := range r.loginRuntimePauses {
		if pause != nil {
			pauses = append(pauses, pause)
		}
		delete(r.loginRuntimePauses, loginID)
	}
	r.loginRuntimeMu.Unlock()
	for _, pause := range pauses {
		pause.Release()
	}
	for _, cancel := range cancels {
		cancel()
	}
}

func (r *RuntimeRouter) handleAccountSessionsAdd(request *Request) (*auth.AccountSessionsResponse, error) {
	var params auth.AccountSessionsAddParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireAccount().AddSession(&params)
}

func (r *RuntimeRouter) handleAccountSessionsList(request *Request) (*auth.AccountSessionsResponse, error) {
	var params auth.AccountSessionsListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireAccount().ListSessions(&params), nil
}

func (r *RuntimeRouter) handleAccountSessionsLogout(request *Request) (*auth.AccountSessionsResponse, error) {
	var params auth.AccountSessionsLogoutParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requireAccount().LogoutSession(&params)
	if err != nil {
		return nil, err
	}
	r.configureMCPFromConfig()
	r.maybeStartCuratedRepoSync(false)
	r.refreshPluginCachesAndMCPRuntimes()
	r.noteAuthChanged()
	r.retireRemoteControlForAuthChange(context.Background())
	r.notify(NotificationAccountUpdated, r.requireAccount().AccountUpdated())
	return response, nil
}

func (r *RuntimeRouter) handleAccountSessionsSwitch(request *Request) (*auth.AccountSessionsResponse, error) {
	var params auth.AccountSessionsSwitchParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	response, err := r.requireAccount().SwitchSession(&params)
	if err != nil {
		return nil, err
	}
	r.configureMCPFromConfig()
	r.maybeStartCuratedRepoSync(false)
	r.refreshPluginCachesAndMCPRuntimes()
	r.noteAuthChanged()
	r.retireRemoteControlForAuthChange(context.Background())
	r.notify(NotificationAccountUpdated, r.requireAccount().AccountUpdated())
	return response, nil
}

func (r *RuntimeRouter) handleLogoutAccount(request *Request) (*auth.LogoutAccountResponse, error) {
	if auth.IsWorkloadIdentitySelected() {
		return nil, jsonRPCInvalidRequest("Configured external authentication is owned by the app-server host and cannot be changed through account RPCs.")
	}
	if len(request.Params) > 0 {
		var params struct{}
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
	}
	// Rust #59823: logout reloads the persisted credential before revoking it.
	// A failed read keeps the cached identity and reports an internal error
	// rather than deleting a store the server could not interpret.
	if codexHome := r.codexHomeForRollout(); codexHome != "" {
		if _, err := r.authStoreForRequest(codexHome, request).Load(); err != nil {
			return nil, fmt.Errorf("logout failed: %w", err)
		}
	}
	r.cancelAllAccountLoginRuntimes()
	r.requireAccount().CancelActiveLogins()
	if snapshot := r.requireAccount().AuthSnapshot(); snapshot != nil && snapshot.Mode() == "bedrock-access-keys" {
		if err := r.clearManagedBedrockProviderConfig(); err != nil {
			return nil, err
		}
	}
	response := r.requireAccount().Logout()
	if codexHome := r.codexHomeForRollout(); codexHome != "" {
		if _, err := auth.LogoutWithRevoke(context.Background(), codexHome, r.authStoreOptionsForRequest(request)); err != nil {
			return nil, err
		}
	}
	// Always invalidate pending reads, even when the cache was already empty,
	// then republish the (now unauthenticated) stored state so a reload that
	// started before logout cannot restore credentials (Rust #55646).
	r.invalidatePendingAuthReads()
	r.publishReloadedAuth(r.authChangeGeneration(), r.resolveStoredAuthSnapshot())
	r.configureMCPFromConfig()
	r.maybeStartCuratedRepoSync(false)
	r.refreshPluginCachesAndMCPRuntimes()
	r.noteAuthChanged()
	// Rust #62614 refreshes Guardian policy after logout so running threads
	// pick up the unauthenticated managed requirements.
	r.refreshGuardianPolicyBestEffort()
	r.retireRemoteControlForAuthChange(context.Background())
	r.notify(NotificationAccountUpdated, r.requireAccount().AccountUpdated())
	return response, nil
}

func (r *RuntimeRouter) clearRecommendedPluginsCache() {
	if r == nil || r.services.Plugins == nil {
		return
	}
	r.services.Plugins.ClearRecommendedPluginsCache()
}

// preparePluginsCodexHome keeps the plugin store and its background cache
// worker bound to the router's active Codex home without triggering the
// service constructor or marketplace reload side effects.
func (r *RuntimeRouter) preparePluginsCodexHome(codexHome string) {
	if r == nil || r.services.Plugins == nil {
		return
	}
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return
	}
	r.services.Plugins.SetCodexHome(codexHome)
}

func (r *RuntimeRouter) effectivePluginsChanged() {
	r.effectivePluginsChangedFor(mcpRefreshReasonExplicitInvalidation, "")
}

// effectivePluginsChangedFor is effectivePluginsChanged with the refresh reason
// Rust threads through invalidate_mcp_runtimes_for (#60505). An installed
// plugin metadata invalidation passes its change id so the metadata log and the
// MCP refresh below can be correlated.
func (r *RuntimeRouter) effectivePluginsChangedFor(reason mcpRefreshReason, changeID string) {
	if r == nil {
		return
	}
	// Rust on_effective_plugins_changed: clear the plugin/skill caches, then
	// refresh the config-derived MCP and hook runtimes of the loaded threads.
	r.clearConfigDerivedCaches()
	// Rust #65599: plugin roots are outside the file watcher's scope, and
	// installation metadata alone can make cached plugin skills visible, so
	// clients are told to re-read the list instead of waiting for a file event.
	r.notify(NotificationSkillsChanged, &SkillsChangedNotification{})
	r.configureMCPFromConfig()
	r.mcpRuntimes.invalidateAllFor(reason)
	if changeID != "" {
		slog.Info("effective plugins changed", "reason", string(reason), "change_id", changeID)
	}
	if err := r.refreshPluginHookRuntimes(); err != nil {
		slog.Warn("failed to refresh hook runtimes after a plugin change", "error", err)
	}
}

// effectivePluginsChangedWithChange mirrors Rust
// effective_plugins_changed_callback (#70614): background non-curated cache
// refreshes clear caches and send skills/changed, but defer the expensive MCP
// and hook invalidation to an overlapping manual plugin/list request.
func (r *RuntimeRouter) effectivePluginsChangedWithChange(change plugin.EffectivePluginsChange) {
	if r == nil {
		return
	}
	r.clearConfigDerivedCaches()
	r.notify(NotificationSkillsChanged, &SkillsChangedNotification{})
	if change.ManualRefreshPending {
		return
	}
	r.configureMCPFromConfig()
	r.mcpRuntimes.invalidateAllFor(mcpRefreshReasonEffectivePluginsChanged)
	if err := r.refreshPluginHookRuntimes(); err != nil {
		slog.Warn("failed to refresh hook runtimes after a plugin change", "error", err)
	}
}

func (r *RuntimeRouter) maybeStartCuratedRepoSync(force bool) {
	if r == nil || r.services.Plugins == nil || r.services.Config == nil {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return
	}
	applyPluginMarketplacePolicy(r.services.Plugins, r.services.Config, read.Config)
	cfg := config.NewConfigFromRead(read)
	if !features.Enabled(cfg.FeatureSettings(), "plugins") || r.services.Plugins.TargetCuratedMarketplace() == plugin.TargetCuratedOpenAIWithRemote {
		return
	}
	if !force && !r.services.Plugins.HasConfiguredCuratedPlugins() {
		return
	}
	r.services.Plugins.StartCuratedRepoSync(r.effectivePluginsChanged)
}

// startPluginStartupTasks starts the startup-only plugin synchronization
// tasks. Rust selects this loader from the merged configuration and preserves
// it for activation reloads (#42149).
func (r *RuntimeRouter) startPluginStartupTasks() {
	if r == nil || r.services.Plugins == nil || r.services.Config == nil {
		return
	}
	cwd := strings.TrimSpace(r.services.StartupCWD)
	readParams := &config.ConfigReadParams{}
	if cwd != "" {
		readParams.CWD = &cwd
	}
	readCurrent := func() (map[string]any, error) {
		read, err := r.services.Config.Read(readParams)
		if err != nil {
			return nil, err
		}
		if read == nil {
			return nil, errors.New("config read for plugin startup returned no values")
		}
		return read.Config, nil
	}
	readDefaults := func() (map[string]any, error) {
		read, err := r.services.Config.ReadDefaults(cwd)
		if err != nil {
			return nil, err
		}
		if read == nil {
			return nil, errors.New("default config read for plugin startup returned no values")
		}
		return read.Config, nil
	}
	values, err := readCurrent()
	reload := readCurrent
	if err != nil {
		values, err = readDefaults()
		if err != nil {
			slog.Warn("failed to read config for plugin startup tasks", "error", err)
			return
		}
		reload = readDefaults
	}
	applyPluginMarketplacePolicy(r.services.Plugins, r.services.Config, values)
	cfg := &config.Config{Values: values}
	if !features.Enabled(cfg.FeatureSettings(), "plugins") {
		return
	}
	r.services.Plugins.StartConfiguredMarketplaceAutoUpgrade(values, reload, r.effectivePluginsChanged)
}

func (r *RuntimeRouter) handleGetAccount(request *Request) (*auth.GetAccountResponse, error) {
	var params auth.GetAccountParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	codexHome := r.codexHomeForRollout()
	var snapshot *auth.AuthDotJSON
	if resolved, err := r.resolveAuthWithLoginRestrictionsAndOptions(codexHome, r.authStoreOptionsForRequest(request)); err == nil && resolved != nil {
		snapshot = &resolved.Auth
	} else if err != nil {
		return nil, err
	}
	if response, ok := r.providerAccountResponse(snapshot); ok {
		return response, nil
	}
	requiresOpenAIAuth := r.requiresOpenAIAuthForStatus()
	if !requiresOpenAIAuth {
		return &auth.GetAccountResponse{RequiresOpenAIAuth: false}, nil
	}
	if snapshot != nil {
		if params.RefreshToken {
			refreshed, _ := r.refreshManagedAuthForStatusWithOptions(context.Background(), snapshot, r.authStoreOptionsForRequest(request))
			if refreshed != nil {
				snapshot = refreshed
			}
		}
		if auth.RefreshFailureForAuth(codexHome, snapshot) != nil {
			return &auth.GetAccountResponse{RequiresOpenAIAuth: true}, nil
		}
		if err := r.hydratePersonalAccessTokenAccount(context.Background(), snapshot); err != nil {
			return nil, err
		}
		r.requireAccount().ApplyAuthSnapshot(snapshot)
	}
	response := r.requireAccount().GetAccount(&params)
	response.RequiresOpenAIAuth = true
	// Rust get_account: routing discovery failures surface as internal errors,
	// except that a commercial workspace routed to the government backend is
	// an invalid request with a relogin hint.
	routing, err := r.workspaceRoutingForAccountRead(context.Background(), snapshot)
	if err != nil {
		return nil, mapWorkspaceRoutingAccountReadError(err)
	}
	response.WorkspaceRouting = routing
	return response, nil
}

func (r *RuntimeRouter) providerAccountResponse(snapshot *auth.AuthDotJSON) (*auth.GetAccountResponse, bool) {
	if r == nil || r.services.Config == nil {
		return nil, false
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return nil, false
	}
	providerID := strings.TrimSpace(stringFromMap(read.Config, "model_provider"))
	providerInfo, err := model.ProviderForConfigID(read.Config, providerID, strings.TrimSpace(stringFromMap(read.Config, "openai_base_url")))
	if err != nil || providerInfo == nil {
		return nil, false
	}
	provider := model.CreateRuntimeProviderForID(providerID, *providerInfo, snapshot)
	state, err := provider.AccountState()
	if err != nil || state.RequiresOpenAIAuth {
		return nil, false
	}
	return &auth.GetAccountResponse{
		Account:            authAccountFromProviderAccount(state.Account),
		RequiresOpenAIAuth: false,
	}, true
}

func authAccountFromProviderAccount(account *model.ProviderAccount) *auth.Account {
	if account == nil {
		return nil
	}
	switch account.Type {
	case "api-key":
		return &auth.Account{Type: auth.AccountAPIKey}
	case "chatgpt":
		return &auth.Account{
			Type:     auth.AccountChatGPT,
			Email:    stringPtrIfNotEmpty(account.Email),
			PlanType: auth.PlanType(strings.TrimSpace(account.PlanType)),
		}
	case "amazon-bedrock":
		return &auth.Account{
			Type:                        auth.AccountAmazonBedrock,
			UsesCodexManagedCredentials: bedrockUsesCodexManagedCredentials(account.CredentialSource),
		}
	case "gcp":
		return &auth.Account{Type: auth.AccountGcp}
	default:
		return nil
	}
}

func bedrockUsesCodexManagedCredentials(source string) bool {
	switch strings.TrimSpace(source) {
	case "codex-managed", "codexManaged", "apiKey":
		return true
	default:
		return false
	}
}

func (r *RuntimeRouter) hydratePersonalAccessTokenAccount(ctx context.Context, snapshot *auth.AuthDotJSON) error {
	if snapshot == nil || snapshot.Mode() != "personal-access-token" || auth.AccountFromAuth(snapshot) != nil {
		return nil
	}
	metadata, err := auth.LoadPersonalAccessTokenMetadata(ctx, snapshot.PersonalAccessToken)
	if err != nil {
		return err
	}
	snapshot.Tokens = map[string]any{
		"email":                      metadata.Email,
		"chatgpt_user_id":            metadata.ChatGPTUserID,
		"chatgpt_account_id":         metadata.ChatGPTAccountID,
		"chatgpt_plan_type":          metadata.ChatGPTPlanType,
		"chatgpt_account_is_fedramp": metadata.ChatGPTAccountFedRAMP,
	}
	return nil
}

func (r *RuntimeRouter) handleGetAccountRateLimits(request *Request) (*auth.GetAccountRateLimitsResponse, error) {
	var params auth.NullableGetAccountRateLimitsParams
	if len(request.Params) > 0 {
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
	}
	snapshot, err := r.requireCodexBackendAuthForAccountRead("rate limits")
	if err != nil {
		return nil, err
	}
	client, err := r.accountBackendClient(snapshot)
	if err != nil {
		return nil, fmt.Errorf("failed to construct backend client: %w", err)
	}
	var response *chatgptapi.RateLimitsWithResetCredits
	if rateLimitsSupportsLunaReserve(snapshot, params) {
		response, err = client.GetRateLimitsWithLunaReserve(context.Background())
	} else {
		// Go performs no separate reset-credit detail request, so
		// excludeResetCreditDetails already yields Rust's fallback summary from
		// the usage response.
		response, err = client.GetRateLimitsWithResetCredits(context.Background())
	}
	if err != nil {
		return nil, fmt.Errorf("failed to fetch codex rate limits: %w", err)
	}
	if response == nil || len(response.RateLimits) == 0 {
		return nil, errors.New("failed to fetch codex rate limits: no snapshots returned")
	}
	rateLimits, byLimitID := accountRateLimitsFromBackend(response.RateLimits)
	var resetCredits *auth.RateLimitResetCreditsSummary
	if response.RateLimitResetCredits != nil {
		resetCredits = &auth.RateLimitResetCreditsSummary{AvailableCount: response.RateLimitResetCredits.AvailableCount}
	}
	r.requireAccount().SetRateLimits(rateLimits, byLimitID, resetCredits)
	// Login can change while the backend read is in flight, so recheck the
	// active identity before exposing account-bound CTA content (Rust #45762).
	var activeAuth *auth.AuthDotJSON
	if current, resolveErr := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout()); resolveErr == nil && current != nil {
		activeAuth = &current.Auth
	}
	ordinary, accountID, upsell := accountBoundRateLimitExtras(response, activeAuth)
	r.requireAccount().SetRateLimitExtras(ordinary, accountID, upsell)
	return r.requireAccount().RateLimits(), nil
}

// rateLimitsSupportsLunaReserve reports whether the read may opt into Luna
// Reserve exposure. Rust forwards the capability only for eligible ChatGPT
// sessions, never FedRAMP accounts or other auth modes (Rust #42358).
func rateLimitsSupportsLunaReserve(snapshot *auth.AuthDotJSON, params auth.NullableGetAccountRateLimitsParams) bool {
	return params != nil && params.SupportsLunaReserve &&
		snapshot != nil && snapshot.Mode() == "chatgpt" &&
		!auth.IsFedrampAccount(snapshot)
}

// handleGetAccountSecuritySetup mirrors Rust #60082: the app-server reads the
// optional account-security reminder with the managed ChatGPT credentials and
// returns it with the account identity clients verify, so the reminder never
// requires a client-side fetch. An account without a reminder reports no notice.
func (r *RuntimeRouter) handleGetAccountSecuritySetup(request *Request) (*auth.GetAccountSecuritySetupResponse, error) {
	snapshot, err := r.requireCodexBackendAuthForAccountRead("account security setup")
	if err != nil {
		return nil, err
	}
	client, err := r.accountBackendClient(snapshot)
	if err != nil {
		return nil, fmt.Errorf("failed to construct backend client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), accountSecuritySetupReadTimeout)
	defer cancel()
	notice, err := client.GetSecuritySetup(ctx)
	if err != nil {
		return nil, err
	}
	if notice == nil {
		return &auth.GetAccountSecuritySetupResponse{}, nil
	}
	return &auth.GetAccountSecuritySetupResponse{Notice: &auth.AccountSecuritySetupNotice{
		AccountID:   auth.AccountIDFromAuthForRestrictions(snapshot),
		UserID:      auth.ChatGPTUserIDFromAuth(snapshot),
		Title:       notice.Title,
		Description: notice.Description,
		Action: auth.AccountSecuritySetupAction{
			Label: notice.Action.Label,
			URL:   notice.Action.URL,
		},
	}}, nil
}

// accountSecuritySetupReadTimeout bounds the reminder read (Rust #60082).
const accountSecuritySetupReadTimeout = 3 * time.Second

func (r *RuntimeRouter) handleGetAccountTokenUsage(request *Request) (*auth.GetAccountTokenUsageResponse, error) {
	var params auth.GetAccountTokenUsageParams
	if len(request.Params) > 0 {
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
	}
	threadID := ""
	if params.ThreadID != nil {
		threadID = strings.TrimSpace(*params.ThreadID)
	}
	if params.ThreadID != nil && threadID == "" {
		return nil, fmt.Errorf("invalid thread id: thread id is required")
	}
	snapshot, err := r.requireCodexBackendAuthForAccountRead("token usage")
	if err != nil {
		return nil, err
	}
	client, err := r.accountBackendClient(snapshot)
	if err != nil {
		return nil, fmt.Errorf("failed to construct backend client: %w", err)
	}
	timeout := accountTokenUsageFetchTimeout()
	if threadID != "" {
		timeout = threadUsageFetchTimeout()
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if threadID != "" {
		usage, err := client.GetThreadUsage(ctx, threadID)
		if err != nil {
			var statusErr *chatgptapi.HTTPStatusError
			if errors.As(err, &statusErr) && (statusErr.StatusCode == http.StatusForbidden || statusErr.StatusCode == http.StatusNotFound) {
				return &auth.GetAccountTokenUsageResponse{}, nil
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, errors.New("thread usage fetch timed out")
			}
			return nil, fmt.Errorf("failed to fetch thread usage: %w", err)
		}
		return &auth.GetAccountTokenUsageResponse{
			ThreadUsage: accountThreadUsageFromBackend(usage),
		}, nil
	}
	profile, err := client.GetTokenUsageProfile(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, errors.New("token usage profile fetch timed out")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to fetch token usage profile: %w", err)
	}
	usage := accountTokenUsageFromBackend(profile)
	r.requireAccount().SetTokenUsage(usage)
	return r.requireAccount().TokenUsage(), nil
}

func (r *RuntimeRouter) voiceSettingsClient() (*chatgptapi.CloudClient, error) {
	codexHome := r.codexHomeForRollout()
	resolved, err := r.resolveAuthWithLoginRestrictions(codexHome)
	if err != nil {
		return nil, err
	}
	if resolved == nil || (resolved.Auth.Mode() != "chatgpt" && resolved.Auth.Mode() != "chatgptAuthTokens") {
		return nil, invalidAccountRequest("ChatGPT authentication required for voice settings")
	}
	client, err := r.accountBackendClient(&resolved.Auth)
	if err != nil {
		return nil, fmt.Errorf("failed to construct backend client: %w", err)
	}
	return client, nil
}

func (r *RuntimeRouter) handleAccountVoiceSettingsRead(_ *Request) (*auth.AccountVoiceSettingsReadResponse, error) {
	client, err := r.voiceSettingsClient()
	if err != nil {
		return nil, err
	}
	settings, err := client.GetVoiceSettings(context.Background())
	if err != nil {
		return nil, err
	}
	voices := make([]auth.AccountVoiceOption, 0, len(settings.Voices))
	for _, option := range settings.Voices {
		name := option.Voice
		if option.Name != nil {
			name = *option.Name
		}
		voices = append(voices, auth.AccountVoiceOption{Voice: option.Voice, Name: name})
	}
	return &auth.AccountVoiceSettingsReadResponse{Selected: settings.Selected, Voices: voices}, nil
}

func (r *RuntimeRouter) handleAccountVoiceSettingsWrite(request *Request) (*auth.AccountVoiceSettingsWriteResponse, error) {
	var params auth.AccountVoiceSettingsWriteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	client, err := r.voiceSettingsClient()
	if err != nil {
		return nil, err
	}
	if err := client.SetVoiceSettings(context.Background(), params.Voice); err != nil {
		return nil, err
	}
	return &auth.AccountVoiceSettingsWriteResponse{}, nil
}

func (r *RuntimeRouter) handleGetWorkspaceMessages(request *Request) (*auth.GetWorkspaceMessagesResponse, error) {
	if len(request.Params) > 0 {
		var params struct{}
		if err := request.DecodeParams(&params); err != nil {
			return nil, err
		}
	}
	if gateway, handled, err := r.organizationMessagesResponse(context.Background()); handled {
		if err != nil {
			return nil, &organizationMessageLoadError{err: err}
		}
		return gateway, nil
	}
	snapshot, err := r.requireCodexBackendAuthForAccountRead("workspace messages")
	if err != nil {
		return nil, err
	}
	client, err := r.accountBackendClient(snapshot)
	if err != nil {
		return nil, fmt.Errorf("failed to construct backend client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), accountWorkspaceMessagesFetchTimeout())
	defer cancel()
	messages, err := client.ListWorkspaceMessages(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, errors.New("workspace messages fetch timed out")
	}
	if err != nil {
		var statusErr *chatgptapi.HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.IsStatus(http.StatusNotFound) {
			response := auth.GetWorkspaceMessagesResponse{FeatureEnabled: false, Messages: []auth.WorkspaceMessage{}}
			r.requireAccount().SetWorkspaceMessages(response)
			return r.requireAccount().WorkspaceMessages(), nil
		}
		return nil, fmt.Errorf("failed to fetch workspace messages: %w", err)
	}
	response, err := accountWorkspaceMessagesFromBackend(messages, true)
	if err != nil {
		return nil, err
	}
	r.requireAccount().SetWorkspaceMessages(response)
	return r.requireAccount().WorkspaceMessages(), nil
}

func (r *RuntimeRouter) accountBackendClient(snapshot *auth.AuthDotJSON) (*chatgptapi.CloudClient, error) {
	if snapshot == nil {
		return nil, errors.New("account auth is nil")
	}
	if err := r.hydratePersonalAccessTokenAccount(context.Background(), snapshot); err != nil {
		return nil, err
	}
	headers, err := model.AuthHeadersFromAuth(*snapshot)
	if err != nil {
		return nil, err
	}
	baseURL := r.chatGPTBackendURL().Resolve(snapshot.Mode(), snapshot.OpenAIAPIKey)
	return chatgptapi.NewCloudClient(&chatgptapi.CloudClientOptions{
		BaseURL:     baseURL,
		Headers:     headers.Headers,
		HTTPClient:  r.accountHTTPClient(),
		RuntimeAuth: r.accountRuntimeAuth(baseURL),
	}), nil
}

// accountRuntimeAuth resolves runtime credentials for account backend requests
// when the runtime agent instance feature is enabled (Rust #59572). Nil keeps
// the snapshot headers for custom or untrusted destinations.
func (r *RuntimeRouter) accountRuntimeAuth(baseURL string) chatgptapi.CloudRuntimeAuth {
	if r == nil || runtimeauth.ClassifyOpenAIDestination(baseURL) != runtimeauth.DestinationSupported {
		return nil
	}
	cfg := r.effectiveConfigForSessionTelemetry()
	if cfg == nil {
		return nil
	}
	codexHome := r.codexHomeForRollout()
	installationID, err := install.ResolveInstallationID(codexHome)
	if err != nil {
		return nil
	}
	// Rust #60014: a managed `features.runtime_agent_instances.mode`
	// requirement wins over the configured mode.
	resolvedMode, _ := cfg.RuntimeAuthMode()
	mode := runtimeauth.Mode(resolvedMode)
	provider := runtimeauth.ProviderForConfig(runtimeauth.ProviderOptions{
		Values:          cfg.Values,
		FeatureSettings: cfg.FeatureSettings(),
		CodexHome:       codexHome,
		InstallationID:  installationID,
		Harness:         "codex-go",
		Mode:            &mode,
	})
	if provider == nil {
		return nil
	}
	return provider
}

func accountTokenUsageFetchTimeout() time.Duration {
	return 10 * time.Second
}

func threadUsageFetchTimeout() time.Duration {
	return 60 * time.Second
}

func accountWorkspaceMessagesFetchTimeout() time.Duration {
	return time.Second
}

func (r *RuntimeRouter) requireCodexBackendAuthForAccountRead(resource string) (*auth.AuthDotJSON, error) {
	codexHome := r.codexHomeForRollout()
	resolved, err := r.resolveAuthWithLoginRestrictions(codexHome)
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		return nil, invalidAccountRequest("codex account authentication required to read " + resource)
	}
	snapshot := &resolved.Auth
	if !authUsesCodexBackend(snapshot) {
		return nil, invalidAccountRequest("chatgpt authentication required to read " + resource)
	}
	return snapshot, nil
}

func authUsesCodexBackend(snapshot *auth.AuthDotJSON) bool {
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

func accountRateLimitsFromBackend(snapshots []chatgptapi.RateLimitSnapshot) (auth.RateLimitSnapshot, map[string]auth.RateLimitSnapshot) {
	byLimitID := make(map[string]auth.RateLimitSnapshot, len(snapshots))
	var selected auth.RateLimitSnapshot
	for index := range snapshots {
		converted := accountRateLimitFromBackend(&snapshots[index])
		limitID := "codex"
		if converted.LimitID != nil && strings.TrimSpace(*converted.LimitID) != "" {
			limitID = strings.TrimSpace(*converted.LimitID)
		}
		byLimitID[limitID] = converted
		if selected == (auth.RateLimitSnapshot{}) || limitID == "codex" {
			selected = converted
		}
	}
	return selected, byLimitID
}

func accountRateLimitFromBackend(snapshot *chatgptapi.RateLimitSnapshot) auth.RateLimitSnapshot {
	if snapshot == nil {
		return auth.RateLimitSnapshot{}
	}
	return auth.RateLimitSnapshot{
		LimitID:              cloneStringPtrAppserver(snapshot.LimitID),
		LimitName:            cloneStringPtrAppserver(snapshot.LimitName),
		NormalModelSlug:      cloneStringPtrAppserver(snapshot.NormalModelSlug),
		Primary:              accountRateLimitWindowFromBackend(snapshot.Primary),
		Secondary:            accountRateLimitWindowFromBackend(snapshot.Secondary),
		Credits:              accountCreditsFromBackend(snapshot.Credits),
		IndividualLimit:      accountSpendLimitFromBackend(snapshot.IndividualLimit),
		PlanType:             accountPlanTypeFromBackend(snapshot.PlanType),
		RateLimitReachedType: accountRateLimitReachedTypeFromBackend(snapshot.RateLimitReachedType),
	}
}

func accountRateLimitWindowFromBackend(window *chatgptapi.RateLimitWindow) *auth.RateLimitWindow {
	if window == nil {
		return nil
	}
	return &auth.RateLimitWindow{
		UsedPercent:        roundedRateLimitPercent(window.UsedPercent),
		WindowDurationMins: cloneInt64PtrAppserver(window.WindowDurationMins),
		ResetsAt:           cloneInt64PtrAppserver(window.ResetsAt),
	}
}

func roundedRateLimitPercent(value float64) int32 {
	if math.IsNaN(value) {
		return 0
	}
	rounded := math.Round(value)
	if rounded > math.MaxInt32 {
		return math.MaxInt32
	}
	if rounded < math.MinInt32 {
		return math.MinInt32
	}
	return int32(rounded)
}

func accountCreditsFromBackend(credits *chatgptapi.CreditsSnapshot) *auth.CreditsSnapshot {
	if credits == nil {
		return nil
	}
	return &auth.CreditsSnapshot{
		HasCredits: credits.HasCredits,
		Unlimited:  credits.Unlimited,
		Balance:    cloneStringPtrAppserver(credits.Balance),
	}
}

func accountSpendLimitFromBackend(limit *chatgptapi.SpendControlLimitSnapshot) *auth.SpendControlLimitSnapshot {
	if limit == nil {
		return nil
	}
	return &auth.SpendControlLimitSnapshot{
		Limit:            limit.Limit,
		Used:             limit.Used,
		RemainingPercent: limit.RemainingPercent,
		ResetsAt:         limit.ResetsAt,
	}
}

func accountPlanTypeFromBackend(plan chatgptapi.PlanType) *auth.PlanType {
	switch plan {
	case chatgptapi.PlanFree:
		value := auth.PlanFree
		return &value
	case chatgptapi.PlanGo:
		value := auth.PlanGo
		return &value
	case chatgptapi.PlanPlus:
		value := auth.PlanPlus
		return &value
	case chatgptapi.PlanPro:
		value := auth.PlanPro
		return &value
	case chatgptapi.PlanProLite:
		value := auth.PlanProlite
		return &value
	case chatgptapi.PlanProMax:
		value := auth.PlanProMax
		return &value
	case chatgptapi.PlanTeam:
		value := auth.PlanTeam
		return &value
	case chatgptapi.PlanSelfServeBusinessUsageBased:
		value := auth.PlanSelfServeBusinessUsageBased
		return &value
	case chatgptapi.PlanBusiness:
		value := auth.PlanBusiness
		return &value
	case chatgptapi.PlanEnt26:
		value := auth.PlanEnt26
		return &value
	case chatgptapi.PlanHcConsumption:
		value := auth.PlanHcConsumption
		return &value
	case chatgptapi.PlanLaw:
		value := auth.PlanLaw
		return &value
	case chatgptapi.PlanFinServ:
		value := auth.PlanFinServ
		return &value
	case chatgptapi.PlanEnterpriseCbpAutomation:
		value := auth.PlanEnterpriseCBPAutomation
		return &value
	case chatgptapi.PlanEnterpriseCbpUsageBased:
		value := auth.PlanEnterpriseCBPUsageBased
		return &value
	case chatgptapi.PlanEnterprise:
		value := auth.PlanEnterprise
		return &value
	case chatgptapi.PlanEdu, chatgptapi.PlanEducation:
		value := auth.PlanEdu
		return &value
	case chatgptapi.PlanEduPlus:
		value := auth.PlanEduPlus
		return &value
	case chatgptapi.PlanEduPro:
		value := auth.PlanEduPro
		return &value
	default:
		value := auth.PlanUnknown
		return &value
	}
}

func accountRateLimitReachedTypeFromBackend(kind *chatgptapi.RateLimitReachedKind) *auth.RateLimitReachedType {
	if kind == nil {
		return nil
	}
	switch *kind {
	case chatgptapi.RateLimitReached:
		value := auth.RateLimitReached
		return &value
	case chatgptapi.WorkspaceOwnerCreditsDepleted:
		value := auth.WorkspaceOwnerCreditsDepleted
		return &value
	case chatgptapi.WorkspaceMemberCreditsDepleted:
		value := auth.WorkspaceMemberCreditsDepleted
		return &value
	case chatgptapi.WorkspaceOwnerUsageLimitReached:
		value := auth.WorkspaceOwnerUsageLimitReached
		return &value
	case chatgptapi.WorkspaceMemberUsageLimitReached:
		value := auth.WorkspaceMemberUsageLimitReached
		return &value
	default:
		return nil
	}
}

func cloneInt64PtrAppserver(value *int64) *int64 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func accountTokenUsageFromBackend(profile *chatgptapi.TokenUsageProfile) auth.GetAccountTokenUsageResponse {
	if profile == nil {
		return auth.GetAccountTokenUsageResponse{}
	}
	response := auth.GetAccountTokenUsageResponse{
		Summary: auth.AccountTokenUsageSummary{
			LifetimeTokens:        cloneInt64PtrAppserver(profile.Stats.LifetimeTokens),
			PeakDailyTokens:       cloneInt64PtrAppserver(profile.Stats.PeakDailyTokens),
			LongestRunningTurnSec: cloneInt64PtrAppserver(profile.Stats.LongestRunningTurnSec),
			CurrentStreakDays:     cloneInt64PtrAppserver(profile.Stats.CurrentStreakDays),
			LongestStreakDays:     cloneInt64PtrAppserver(profile.Stats.LongestStreakDays),
		},
	}
	if profile.Stats.DailyUsageBuckets != nil {
		response.DailyUsageBuckets = make([]auth.AccountTokenUsageDailyBucket, 0, len(*profile.Stats.DailyUsageBuckets))
		for _, bucket := range *profile.Stats.DailyUsageBuckets {
			response.DailyUsageBuckets = append(response.DailyUsageBuckets, auth.AccountTokenUsageDailyBucket{
				StartDate: bucket.StartDate,
				Tokens:    bucket.Tokens,
			})
		}
	}
	return response
}

func accountWorkspaceMessagesFromBackend(response *chatgptapi.WorkspaceMessagesResponse, featureEnabled bool) (auth.GetWorkspaceMessagesResponse, error) {
	out := auth.GetWorkspaceMessagesResponse{FeatureEnabled: featureEnabled, Messages: []auth.WorkspaceMessage{}}
	if response == nil {
		return out, nil
	}
	for _, message := range response.Messages {
		createdAt, err := workspaceMessageTimestamp(message.CreatedAt)
		if err != nil {
			return auth.GetWorkspaceMessagesResponse{}, err
		}
		archivedAt, err := workspaceMessageTimestamp(message.ArchivedAt)
		if err != nil {
			return auth.GetWorkspaceMessagesResponse{}, err
		}
		out.Messages = append(out.Messages, auth.WorkspaceMessage{
			MessageID:   message.MessageID,
			MessageType: workspaceMessageTypeFromBackend(message.MessageType),
			MessageBody: message.MessageBody,
			CreatedAt:   createdAt,
			ArchivedAt:  archivedAt,
		})
	}
	return out, nil
}

func workspaceMessageTimestamp(value *string) (*int64, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*value))
	if err != nil {
		return nil, fmt.Errorf("failed to parse workspace message timestamp `%s`: %w", strings.TrimSpace(*value), err)
	}
	unix := parsed.Unix()
	return &unix, nil
}

func workspaceMessageTypeFromBackend(value chatgptapi.WorkspaceMessageType) auth.WorkspaceMessageType {
	switch value {
	case chatgptapi.WorkspaceMessageHeadline:
		return auth.WorkspaceMessageHeadline
	case chatgptapi.WorkspaceMessageAnnouncement:
		return auth.WorkspaceMessageAnnouncement
	default:
		return auth.WorkspaceMessageUnknown
	}
}

func cloneStringPtrAppserver(value *string) *string {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func (r *RuntimeRouter) handleConsumeResetCredit(request *Request) (*auth.ConsumeRateLimitResetCreditResponse, error) {
	var params auth.ConsumeRateLimitResetCreditParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.IdempotencyKey) == "" {
		return nil, invalidAccountRequest("idempotencyKey must not be empty")
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		return nil, invalidAccountRequest("codex account authentication required for rate limit reset credits")
	}
	if !authUsesCodexBackend(&resolved.Auth) {
		return nil, invalidAccountRequest("chatgpt authentication required for rate limit reset credits")
	}
	client, err := r.accountBackendClient(&resolved.Auth)
	if err != nil {
		return nil, fmt.Errorf("failed to construct backend client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), rateLimitResetRequestTimeout())
	defer cancel()
	response, err := client.ConsumeRateLimitResetCredit(ctx, params.IdempotencyKey)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, errors.New("rate limit reset consume timed out")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to consume rate limit reset: %w", err)
	}
	outcome, ok := backendResetCreditOutcome(response)
	if !ok {
		return nil, fmt.Errorf("failed to consume rate limit reset: unsupported outcome %q", responseCodeFromResetCredit(response))
	}
	return &auth.ConsumeRateLimitResetCreditResponse{Outcome: outcome}, nil
}

func backendResetCreditOutcome(response *chatgptapi.ConsumeRateLimitResetCreditResponse) (auth.ConsumeRateLimitResetCreditOutcome, bool) {
	if response == nil {
		return "", false
	}
	switch response.Code {
	case chatgptapi.ConsumeReset:
		return auth.ResetCreditOutcomeReset, true
	case chatgptapi.ConsumeNothingToReset:
		return auth.ResetCreditOutcomeNothingToReset, true
	case chatgptapi.ConsumeNoCredit:
		return auth.ResetCreditOutcomeNoCredit, true
	case chatgptapi.ConsumeAlreadyRedeemed:
		return auth.ResetCreditOutcomeAlreadyRedeemed, true
	default:
		return "", false
	}
}

func responseCodeFromResetCredit(response *chatgptapi.ConsumeRateLimitResetCreditResponse) chatgptapi.ConsumeRateLimitResetCreditCode {
	if response == nil {
		return ""
	}
	return response.Code
}

func (r *RuntimeRouter) handleSendAddCreditsNudgeEmail(request *Request) (*auth.SendAddCreditsNudgeEmailResponse, error) {
	var params auth.SendAddCreditsNudgeEmailParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		return nil, invalidAccountRequest("codex account authentication required to notify workspace owner")
	}
	if !authUsesCodexBackend(&resolved.Auth) {
		return nil, invalidAccountRequest("chatgpt authentication required to notify workspace owner")
	}
	client, err := r.accountBackendClient(&resolved.Auth)
	if err != nil {
		return nil, fmt.Errorf("failed to construct backend client: %w", err)
	}
	err = client.SendAddCreditsNudgeEmail(context.Background(), backendCreditType(params.CreditType))
	if err == nil {
		return &auth.SendAddCreditsNudgeEmailResponse{Status: auth.AddCreditsNudgeEmailSent}, nil
	}
	var statusErr *chatgptapi.HTTPStatusError
	if errors.As(err, &statusErr) && statusErr.IsStatus(http.StatusTooManyRequests) {
		return &auth.SendAddCreditsNudgeEmailResponse{Status: auth.AddCreditsNudgeEmailCooldownActive}, nil
	}
	return nil, fmt.Errorf("failed to notify workspace owner: %w", err)
}

func backendCreditType(creditType auth.AddCreditsNudgeCreditType) chatgptapi.AddCreditsNudgeCreditType {
	switch creditType {
	case auth.AddCreditsNudgeUsageLimit:
		return chatgptapi.AddCreditsNudgeUsageLimit
	default:
		return chatgptapi.AddCreditsNudgeCredits
	}
}

func rateLimitResetRequestTimeout() time.Duration {
	const fallback = 10 * time.Second
	value := strings.TrimSpace(os.Getenv("CODEX_TEST_RATE_LIMIT_RESET_REQUEST_TIMEOUT_MS"))
	if value == "" {
		return fallback
	}
	millis, err := strconv.ParseInt(value, 10, 64)
	if err != nil || millis <= 0 {
		return fallback
	}
	return time.Duration(millis) * time.Millisecond
}

func (r *RuntimeRouter) accountHTTPClient() chatgptapi.HTTPDoer {
	var base chatgptapi.HTTPDoer
	if r != nil && r.services.AccountHTTP != nil {
		base = r.services.AccountHTTP
	} else {
		base = http.DefaultClient
	}
	if r == nil {
		return base
	}
	// Rust #47703: ChatGPT backend requests preserve the account's application
	// network policy, so a managed restriction also covers the account, plugin
	// and cloud-config routes.
	policy, composed := r.refreshApplicationNetworkPolicy()
	if !policy.IsManaged() || !composed.IsRestricted() {
		return base
	}
	return &network.PolicyHTTPDoer{Policy: policy, Next: base}
}

func (r *RuntimeRouter) chatGPTBaseURL() string {
	return r.chatGPTBackendURL().Resolve("", "")
}

// chatGPTBackendURL reads the configured backend routing. The returned value
// still needs the request's credential snapshot to resolve a default.
func (r *RuntimeRouter) chatGPTBackendURL() config.ChatGPTBackendURL {
	if r == nil || r.services.Config == nil {
		return config.ChatGPTBackendURL{}
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return config.ChatGPTBackendURL{}
	}
	return config.NewConfigFromRead(read).ChatGPTBackendURL()
}

type accountRequestError struct {
	message string
}

func invalidAccountRequest(message string) error {
	return &accountRequestError{message: message}
}

func (e *accountRequestError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

func (e *accountRequestError) Unwrap() error {
	return ErrJSONRPCInvalidRequest
}

func (r *RuntimeRouter) handleProcessSpawn(request *Request) (*ProcessSpawnResponse, error) {
	var params ProcessSpawnParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := r.ensureLocalEnvironment(); err != nil {
		return nil, err
	}
	processOptions := &ProcessSpawnOptions{ConnectionID: request.normalizedConnectionID()}
	return r.requireProcesses().SpawnWithOptions(nil, &params, r.notify, processOptions)
}

func (r *RuntimeRouter) handleProcessWriteStdin(request *Request) (*ProcessWriteStdinResponse, error) {
	var params ProcessWriteStdinParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireProcesses().WriteStdinWithConnection(request.normalizedConnectionID(), &params)
}

func (r *RuntimeRouter) handleProcessKill(request *Request) (*ProcessKillResponse, error) {
	var params ProcessKillParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireProcesses().KillWithConnection(request.normalizedConnectionID(), &params)
}

func (r *RuntimeRouter) handleProcessResizePty(request *Request) (*ProcessResizePtyResponse, error) {
	var params ProcessResizePtyParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireProcesses().ResizeWithConnection(request.normalizedConnectionID(), &params)
}

func (r *RuntimeRouter) handleCommandExec(request *Request) (*CommandExecResponse, error) {
	var params CommandExecParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := r.ensureLocalEnvironment(); err != nil {
		return nil, err
	}
	options := &CommandExecOptions{
		ConnectionID:              request.normalizedConnectionID(),
		AllowedSymlinkedCodexHome: r.allowedSymlinkedCodexHome,
		WorkspaceRoots:            r.commandExecWorkspaceRoots(params.ThreadID, firstNonEmpty(stringPtrValue(params.CWD), r.services.DefaultCWD)),
	}
	if r != nil && r.services.Config != nil {
		options.PermissionProfileResolver = r.commandExecPermissionProfileResolver()
		if requirements := r.services.Config.Requirements(); requirements != nil {
			options.PermissionRequirements = requirements.Requirements
		}
		managedDenyRead, denyReadErr := r.commandExecManagedDenyReadEntries()
		if denyReadErr != nil {
			// Rust #44669: invalid managed denials fail the request instead of
			// being silently skipped.
			return nil, jsonRPCInvalidRequest(denyReadErr.Error())
		}
		options.ManagedDenyReadEntries = managedDenyRead
	}
	return r.requireCommandExec().ExecuteWithOptions(nil, &params, r.services.DefaultCWD, r.notify, options)
}

// commandExecWorkspaceRoots resolves the workspace roots a managed legacy
// `sandboxPolicy` echo may name: the one local environment selection's roots,
// or the command's own directory when the request names no thread (Rust
// #65735 compares against the config's effective workspace roots).
func (r *RuntimeRouter) commandExecWorkspaceRoots(threadID *string, cwd string) []string {
	if r == nil {
		return nil
	}
	if id := strings.TrimSpace(stringPtrValue(threadID)); id != "" {
		if selections := r.threadEnvironmentSelections(id); len(selections) == 1 {
			if roots := environmentWorkspaceRoots(selections[0], cwd); len(roots) > 0 {
				return roots
			}
		}
	}
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		return []string{cwd}
	}
	return nil
}

// commandExecManagedDenyReadEntries returns the effective config's managed
// requirements `[permissions.filesystem] deny_read` rules so request-specific
// command/exec sandbox policies cannot weaken them (#40004).
func (r *RuntimeRouter) commandExecManagedDenyReadEntries() ([]sandbox.FileSystemSandboxEntry, error) {
	if r == nil || r.services.Config == nil {
		return nil, nil
	}
	response := r.services.Config.Requirements()
	if response == nil || response.Requirements == nil || response.Requirements.Permissions == nil {
		return nil, nil
	}
	return managedDenyReadEntriesFromPerms(response.Requirements.Permissions)
}

func managedDenyReadEntriesFromPerms(perms map[string]any) ([]sandbox.FileSystemSandboxEntry, error) {
	return config.FilesystemDenyReadEntriesFromPermissions(perms, utils.NativePathConvention())
}

func (r *RuntimeRouter) commandExecPermissionProfileResolver() CommandExecPermissionProfileResolver {
	return func(profileID string, cwd string) (*CommandExecPermissionProfileResolution, error) {
		if r == nil || r.services.Config == nil {
			return commandExecBuiltinPermissionProfileResolver(profileID, cwd)
		}
		readParams := &config.ConfigReadParams{}
		if strings.TrimSpace(cwd) != "" {
			readParams.CWD = &cwd
		}
		read, err := r.services.Config.Read(readParams)
		if err != nil {
			return nil, err
		}
		values := map[string]any{}
		if read != nil && read.Config != nil {
			values = read.Config
		}
		resolved, err := (&config.Config{Values: values}).ResolveSandboxPermissionProfile(profileID, cwd)
		if err != nil {
			return nil, jsonRPCInvalidRequest(err.Error())
		}
		if resolved == nil || resolved.Profile == nil {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("permission profile %q not found", strings.TrimSpace(profileID)))
		}
		return &CommandExecPermissionProfileResolution{ID: resolved.ID, Profile: resolved.Profile, ProfileJSON: resolved.ProfileJSON}, nil
	}
}

func (r *RuntimeRouter) handleCommandExecWrite(request *Request) (*CommandExecWriteResponse, error) {
	var params CommandExecWriteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireCommandExec().WriteWithConnection(request.normalizedConnectionID(), &params)
}

func (r *RuntimeRouter) handleCommandExecTerminate(request *Request) (*CommandExecTerminateResponse, error) {
	var params CommandExecTerminateParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireCommandExec().TerminateWithConnection(request.normalizedConnectionID(), &params)
}

func (r *RuntimeRouter) handleCommandExecResize(request *Request) (*CommandExecResizeResponse, error) {
	var params CommandExecResizeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.requireCommandExec().ResizeWithConnection(request.normalizedConnectionID(), &params)
}

// requireServiceSlot publishes the singleton service kept in slot. Several
// request paths lazily create the same runtime service; Rust builds these once
// per session, so the Go fallback has to hand every caller the same instance
// without letting a first-use write race a concurrent read. The slot is read and
// published under servicesMu while construction itself runs unlocked, because
// builders may touch other runtime services.
func requireServiceSlot[T any](r *RuntimeRouter, slot **T, build func() *T) *T {
	r.servicesMu.Lock()
	existing := *slot
	r.servicesMu.Unlock()
	if existing != nil {
		return existing
	}
	built := build()
	r.servicesMu.Lock()
	defer r.servicesMu.Unlock()
	if *slot == nil {
		*slot = built
	}
	return *slot
}

func (r *RuntimeRouter) requireFS() *FSService {
	service := requireServiceSlot(r, &r.services.FS, func() *FSService { return NewFSService() })
	r.configureFSChangedCallback()
	return service
}

func (r *RuntimeRouter) localFS() (*FSService, error) {
	if r == nil {
		return nil, ErrLocalFilesystemNotConfigured
	}
	if !r.localEnvironmentEnabled() {
		return nil, ErrLocalFilesystemNotConfigured
	}
	return r.requireFS(), nil
}

func (r *RuntimeRouter) ensureLocalEnvironment() error {
	if r == nil || !r.localEnvironmentEnabled() {
		return ErrLocalEnvironmentNotConfigured
	}
	return nil
}

func (r *RuntimeRouter) localEnvironmentEnabled() bool {
	if r == nil {
		return false
	}
	if r.services.LocalEnvironmentEnabled != nil {
		return *r.services.LocalEnvironmentEnabled
	}
	return !execServerURLDisablesLocalFS(os.Getenv(CodexExecServerURLEnvVar))
}

// allowedSymlinkedCodexHomeForConfigService resolves the startup-only macOS
// Seatbelt opt-out from the execution host's top-level user config. A missing
// or malformed file leaves the exception disabled; the main config load owns
// reporting that failure.
func allowedSymlinkedCodexHomeForConfigService(service *config.ConfigService) string {
	if service == nil {
		return ""
	}
	allowed, err := config.AllowedSymlinkedCodexHome(service.CodexHome())
	if err != nil {
		return ""
	}
	return allowed
}

func execServerURLDisablesLocalFS(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), "none")
}

func (r *RuntimeRouter) requireThreadExtras() *ThreadExtraService {
	if r == nil || r.services.ThreadExtras == nil {
		return NewThreadExtraService()
	}
	return r.services.ThreadExtras
}

func (r *RuntimeRouter) requireRealtime() *realtime.Manager {
	return requireServiceSlot(r, &r.services.Realtime, func() *realtime.Manager { return realtime.NewManager() })
}

func (r *RuntimeRouter) requireRemote() *remotecontrol.Manager {
	return requireServiceSlot(r, &r.services.Remote, func() *remotecontrol.Manager { return remotecontrol.NewManager("codex", "") })
}

// remoteControlContext returns the operation context shared by remote-control
// RPCs. Stdio shutdown cancels it before RPC drain so a blocked enrollment
// cannot keep the app server alive (Rust #42668).
func (r *RuntimeRouter) remoteControlContext() context.Context {
	if r == nil || r.remoteControlOpsCtx == nil {
		return context.Background()
	}
	return r.remoteControlOpsCtx
}

// CancelRemoteControlOperations interrupts network-bound remote-control work
// without cancelling durable preference writes.
func (r *RuntimeRouter) CancelRemoteControlOperations() {
	if r == nil || r.remoteControlOpsCancel == nil {
		return
	}
	r.remoteControlOpsCancel()
}

func (r *RuntimeRouter) requireEnvironment() *EnvironmentManager {
	return requireServiceSlot(r, &r.services.Environment, func() *EnvironmentManager {
		return NewEnvironmentManager(EnvironmentShellInfo{Name: "sh", Path: "sh"}, "")
	})
}

func (r *RuntimeRouter) requireWindows() *sandbox.WindowsManager {
	return requireServiceSlot(r, &r.services.Windows, func() *sandbox.WindowsManager {
		return sandbox.NewWindowsManager(sandbox.WindowsReadinessNotConfigured)
	})
}

func (r *RuntimeRouter) requireConfig() *config.ConfigService {
	if r == nil || r.config == nil {
		return config.NewConfigService("")
	}
	return r.config
}

func (r *RuntimeRouter) requireAccount() *auth.AccountManager {
	return requireServiceSlot(r, &r.services.Account, func() *auth.AccountManager { return auth.NewAccountManager() })
}

func (r *RuntimeRouter) requireHooks() *HookRegistry {
	return requireServiceSlot(r, &r.services.Hooks, func() *HookRegistry { return NewHookRegistry() })
}

func (r *RuntimeRouter) requireHooksDiscovery() *HookDiscoveryService {
	if r.services.HooksDiscovery == nil {
		codexHome := ""
		if r.services.Config != nil {
			codexHome = r.services.Config.CodexHome()
		}
		r.services.HooksDiscovery = NewHookDiscoveryService(codexHome)
	}
	if r.services.HooksDiscovery.Config == nil {
		r.services.HooksDiscovery.Config = r.services.Config
	}
	return r.services.HooksDiscovery
}

func (r *RuntimeRouter) hookStatesFromConfig() map[string]*HookState {
	if r == nil || r.services.Config == nil {
		return nil
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return nil
	}
	hooksValue, ok := read.Config["hooks"].(map[string]any)
	if !ok {
		return nil
	}
	stateValue, ok := hooksValue["state"].(map[string]any)
	if !ok {
		return nil
	}
	states := make(map[string]*HookState, len(stateValue))
	for key, value := range stateValue {
		stateMap, ok := value.(map[string]any)
		if !ok {
			continue
		}
		state := &HookState{}
		if enabled, ok := stateMap["enabled"].(bool); ok {
			state.Enabled = &enabled
		}
		if hash, ok := stateMap["trusted_hash"].(string); ok {
			state.TrustedHash = &hash
		}
		if hash, ok := stateMap["trustedHash"].(string); ok {
			state.TrustedHash = &hash
		}
		states[key] = state
	}
	return states
}

func (r *RuntimeRouter) bypassHookTrustFromConfig() bool {
	if r == nil || r.services.Config == nil {
		return false
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return false
	}
	value, ok := read.Config["bypass_hook_trust"].(bool)
	return ok && value
}

func (r *RuntimeRouter) configureHookDiscovery() *HookDiscoveryService {
	return r.configureHookDiscoveryForThread("")
}

// configureHookDiscoveryForThread filters plugin hook sources by the thread's
// disabled plugins. An empty thread ID keeps every source (Rust #44655).
// EnabledHookSources is re-derived on every call and the discovery service
// rereads each hooks.json, so plugin updates from another process are visible
// on the next turn without a notification (Rust #42990).
func (r *RuntimeRouter) configureHookDiscoveryForThread(threadID string) *HookDiscoveryService {
	disabled := r.threadDisabledPluginIDs(threadID)
	r.servicesMu.Lock()
	base := r.requireHooksDiscovery()
	codexHome := base.CodexHome
	configService := base.Config
	if configService == nil {
		configService = r.services.Config
	}
	var pluginSources []plugin.HookSource
	if r.services.Plugins != nil {
		pluginSources = filterDisabledPluginHookSources(disabled, r.services.Plugins.EnabledHookSources())
	}
	r.servicesMu.Unlock()

	discovery := NewHookDiscoveryService(codexHome)
	discovery.Config = configService
	discovery.States = r.hookStatesFromConfig()
	discovery.BypassTrust = r.bypassHookTrustFromConfig()
	discovery.PluginHookSources = pluginSources
	return discovery
}

// filterDisabledPluginHookSources drops hook sources contributed by disabled
// plugins without changing shared plugin state (Rust #44655).
func filterDisabledPluginHookSources(disabled []string, sources []plugin.HookSource) []plugin.HookSource {
	if len(sources) == 0 || len(disabled) == 0 {
		return sources
	}
	blocked := make(map[string]struct{}, len(disabled))
	for _, id := range disabled {
		if id = strings.TrimSpace(id); id != "" {
			blocked[id] = struct{}{}
		}
	}
	if len(blocked) == 0 {
		return sources
	}
	filtered := make([]plugin.HookSource, 0, len(sources))
	for _, source := range sources {
		if _, ok := blocked[strings.TrimSpace(source.PluginID)]; ok {
			continue
		}
		filtered = append(filtered, source)
	}
	return filtered
}

func (r *RuntimeRouter) hookRunnerConfigured() bool {
	if r == nil {
		return false
	}
	r.servicesMu.Lock()
	defer r.servicesMu.Unlock()
	return r.services.HookRunner != nil
}

func (r *RuntimeRouter) requireHookRunner() *HookRunner {
	r.servicesMu.Lock()
	defer r.servicesMu.Unlock()
	if r.services.HookRunner == nil {
		r.services.HookRunner = NewHookRunner()
	}
	r.services.HookRunner.Notify = r.notify
	// Rust #39296/#39331: mcp_tool hooks execute through the session's shared
	// MCP runtime against the current connection set, without model-tool
	// approval or recursive hook dispatch. Unavailable servers fail
	// immediately instead of starting or reconnecting them.
	r.services.HookRunner.McpToolHookExecutor = r
	return r.services.HookRunner
}

func (r *RuntimeRouter) requireSkills() *SkillsService {
	return requireServiceSlot(r, &r.services.Skills, func() *SkillsService {
		options := &SkillsServiceOptions{}
		if r.services.Config != nil {
			options.Config = r.services.Config
			options.CodexHome = r.services.Config.CodexHome()
			options.IncludeDefaultRoots = strings.TrimSpace(options.CodexHome) != ""
		}
		return NewSkillsServiceWithOptions(options)
	})
}

func (r *RuntimeRouter) requirePlugins() *plugin.PluginService {
	service := requireServiceSlot(r, &r.services.Plugins, func() *plugin.PluginService {
		service := plugin.NewPluginService()
		if r.services.Config != nil {
			service.SetCodexHome(r.services.Config.CodexHome())
		}
		return service
	})
	r.configurePluginMarketplacePolicy()
	r.configurePluginRuntimeAuth(service)
	return service
}

// configurePluginRuntimeAuth installs the per-request runtime credential
// provider for remote plugin traffic when runtime agent instances are enabled
// (Rust #59564).
func (r *RuntimeRouter) configurePluginRuntimeAuth(service *plugin.PluginService) {
	if service == nil || r == nil {
		return
	}
	cfg := r.effectiveConfigForSessionTelemetry()
	if cfg == nil {
		return
	}
	codexHome := ""
	if r.services.Config != nil {
		codexHome = r.services.Config.CodexHome()
	}
	if provider := runtimeauth.ProviderForHarness(codexHome, cfg.Values, cfg.FeatureSettings(), cfg.ChatGPTBaseURL(), "codex-go"); provider != nil {
		service.SetRuntimeAuthProvider(provider)
	}
}

// applyPluginMarketplacePolicy snapshots managed marketplace requirements and
// the effective plugin configuration the policy evaluates.
func applyPluginMarketplacePolicy(service *plugin.PluginService, configService *config.ConfigService, values map[string]any) {
	if service == nil {
		return
	}
	var requirements *plugin.MarketplaceRequirements
	if configService != nil {
		if read := configService.Requirements(); read != nil && read.Requirements != nil {
			requirements = read.Requirements.Marketplaces
		}
	}
	service.SetMarketplacePolicy(requirements, values)
}

func (r *RuntimeRouter) configurePluginMarketplacePolicy() {
	if r == nil || r.services.Plugins == nil || r.services.Config == nil {
		return
	}
	var values map[string]any
	if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil {
		values = read.Config
	}
	applyPluginMarketplacePolicy(r.services.Plugins, r.services.Config, values)
}

// requiredCyberAccessProgramsForThread resolves the host-installed per-thread
// access-program requirement (Rust #59754).
func (r *RuntimeRouter) requiredCyberAccessProgramsForThread(threadID string) []string {
	if r == nil || r.services.RequiredCyberAccessPrograms == nil {
		return nil
	}
	return r.services.RequiredCyberAccessPrograms(strings.TrimSpace(threadID))
}

func (r *RuntimeRouter) requireModels() *model.ModelService {
	return requireServiceSlot(r, &r.services.Models, func() *model.ModelService { return model.NewModelService(nil) })
}

func (r *RuntimeRouter) requirePermissions() *sandbox.PermissionProfileService {
	return requireServiceSlot(r, &r.services.Permissions, func() *sandbox.PermissionProfileService {
		return sandbox.NewPermissionProfileService(nil)
	})
}

func (r *RuntimeRouter) requireCollaboration() *CollaborationModeService {
	return requireServiceSlot(r, &r.services.Collaboration, func() *CollaborationModeService {
		return NewCollaborationModeService(nil)
	})
}

func (r *RuntimeRouter) requireMCP() *mcp.MCPService {
	service := requireServiceSlot(r, &r.services.MCP, func() *mcp.MCPService { return mcp.NewMCPService(nil) })
	r.configureMCPService(service)
	return service
}

func (r *RuntimeRouter) configureMCPService(service *mcp.MCPService) {
	if r == nil || service == nil {
		return
	}
	reviewer := r.services.GuardianReviewer
	if reviewer == nil && r.services.Agent != nil {
		reviewer = r.ensureGuardianReviewer(r.services.Agent)
	}
	service.SetElicitationHandler(&appserverMCPElicitationHandler{
		broker:    r.requireServerRequests(),
		service:   service,
		reviewer:  reviewer,
		authority: r.currentMCPElicitationAuthority,
		persist:   r.persistMCPToolApprovalAmendment,
		record:    r.recordMCPToolApprovalResolution,
		invalidateTiming: func(threadID, turnID string) {
			r.invalidateTurnCriticalPath(threadID, turnID, turn.CriticalPathReasonUnattributedUserWait)
		},
		userVerificationConnection: r.userVerificationConnection,
		invocationSpan:             r.mcpToolCallSpanLink,
	})
	service.SetProgressHandler(&appserverMCPProgressHandler{notify: r.notify})
	service.SetRootsProvider(mcp.MCPRootsProviderFunc(func(threadID string) []mcp.MCPRoot {
		return r.mcpRootsForThread(threadID)
	}))
	service.SetOAuthLoginCompletionHandler(&appserverMCPOAuthLoginCompletionHandler{
		notify:             r.notify,
		invalidateRuntimes: r.mcpRuntimes.invalidateAll,
	})
	service.SetOpenAIFormElicitationEnabled(r.anyConnectionMCPOpenAIFormElicitation())
	service.SetUserVerificationEnabled(r.anyConnectionUserVerification())
	// Opted-in stdio servers receive auth change notifications (Rust #43428).
	service.SetAuthChangeSource(routerMCPAuthChangeSource{router: r})
	if handler, ok := service.ElicitationHandler().(*appserverMCPElicitationHandler); ok && r.anyConnectionMCPStandardFormInput() {
		// Rust 4b0e2a0bff: enable full-access form input only after the
		// session has started so required MCP servers cannot block startup
		// waiting for form input. The Go service is configured per turn start,
		// which is after session startup.
		handler.EnableFullAccessFormInput()
	}
}

func (r *RuntimeRouter) mcpServiceForThread(threadID string, cfg *config.Config) *mcp.MCPService {
	if service, managed := r.managedMCPServiceForThread(threadID, cfg); managed && service != nil {
		return service
	}
	return r.requireMCP()
}

func (r *RuntimeRouter) managedMCPServiceForThread(threadID string, cfg *config.Config) (*mcp.MCPService, bool) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || r.services.Config == nil || r.mcpRuntimes == nil {
		return nil, false
	}
	if cfg == nil {
		cfg = r.effectiveMCPConfigForThread(threadID)
	}
	authRevision, _ := r.authRevisionSnapshot(context.Background())
	// Rust #46335: the captured turn-environment snapshot decides MCP tool
	// availability, and a change to that snapshot (a selection saved for the
	// next turn) must refresh the published runtime. Capture it once so the
	// refresh decision and the applied runtime config agree.
	turnParams := r.activeTurnParams(threadID)
	if turnParams == nil {
		if persisted := r.threadEnvironmentSelections(threadID); len(persisted) > 0 {
			turnParams = &turn.TurnStartParams{
				ThreadID:     threadID,
				Environments: persisted,
			}
		}
	}
	// Rust #51503: capture the complete executor selection once, including
	// pending and failed entries in priority order, and hand the same snapshot to
	// MCP contributors and to the availability filter.
	environmentSelections := turnEnvironmentSelections(turnParams)
	availableEnvironment := environmentSelections.EnvironmentIDs()
	environmentFingerprint := mcpEnvironmentRuntimeFingerprint(turnParams)
	environmentAuthority := environmentSelections.Authority()
	contributionContext := mcp.NewMCPServerContributionContext(threadID, environmentSelections)
	if turnParams != nil {
		contributionContext = contributionContext.WithOriginator(turnParams.Originator)
	}
	// Rust #57287 (`McpServersDisabled`): a prediction fork with MCP disabled
	// projects no executor-owned servers either, and discovery is skipped.
	mcpServersDisabled := r.threadMCPServersDisabled(threadID)
	skipExecutorMCPServers := guardianTurnStart(turnParams)
	hasExecutorMCPCandidate := false
	if !skipExecutorMCPServers {
		for _, selection := range mcpRuntimeEnvironmentSelections(r, threadID, turnParams) {
			environmentID := selectionEnvironmentID(selection)
			if environmentID != "" && environmentID != execserver.LocalEnvironmentID {
				hasExecutorMCPCandidate = true
				break
			}
		}
	}
	messageBoardMCP := messageBoardMCPEnabled(cfg)
	if !messageBoardMCP && !r.mcpConfigManaged.Load() && !mcpConfigContainsThreadRuntime(cfg) && !hasExecutorMCPCandidate &&
		(r.services.Plugins == nil || len(r.services.Plugins.EnabledMCPServerContributions()) == 0) {
		return nil, false
	}
	discoveryCache := r.threads.capabilityDiscoveryV2Cache(threadID)
	selectedEnvironmentMaps := mcpRuntimeEnvironmentSelections(r, threadID, turnParams)
	runtimeConfig := func(cfg *config.Config) *mcp.RuntimeConfig {
		values := map[string]any{}
		if cfg != nil && cfg.Values != nil {
			values = cfg.Values
		}
		codexHome := strings.TrimSpace(r.services.Config.CodexHome())
		runtimeAuth := mcp.RuntimeAuthFromSnapshot(r.requireAccount().AuthSnapshot())
		if runtimeAuth != nil && cfg != nil {
			runtimeAuth = runtimeAuth.WithRuntimeProvider(runtimeauth.ProviderForHarness(codexHome, cfg.Values, cfg.FeatureSettings(), cfg.ChatGPTBaseURL(), "codex-go"))
		}
		config := r.runtimeMCPConfigForThread(contributionContext, values, codexHome, runtimeAuth, cfg.Requirements)
		config.ApplyHTTPHeadersHelperEnvGrants(cfg.HTTPHeadersHelperEnvGrants())
		// Rust #65119: only a host that retains a local runtime may run a
		// locally configured HTTP headers helper, even when it exposes only
		// remote executors for this thread.
		localRuntimeAvailable := r.localEnvironmentEnabled()
		config.LocalRuntimeAvailable = &localRuntimeAvailable
		if messageBoardMCP {
			// Rust #58973: start the temporary tree-scoped HTTP MCP board on
			// first use and expose it through the ordinary MCP configuration.
			tree, _ := r.runtimeAgentIdentity(threadID)
			if tree != "" {
				endpoint, authorization, err := r.messageBoardMCP.AcquireThread(
					context.Background(), tree, threadID,
					&messageBoardHost{router: r, tree: tree, caller: tree},
				)
				if err != nil {
					slog.Warn("failed to start message-board MCP endpoint", "thread_id", threadID, "error", err)
				} else {
					if config.Servers == nil {
						config.Servers = map[string]mcp.ServerRegistration{}
					}
					approval := apps.AppToolApprovalApprove
					config.Servers[messageBoardMCPServerName] = mcp.ServerRegistration{
						Name: messageBoardMCPServerName,
						Config: mcp.ServerConfig{
							URL:                      endpoint,
							HTTPHeaders:              map[string]string{"Authorization": authorization},
							Enabled:                  true,
							Required:                 true,
							CodexHome:                codexHome,
							DefaultToolsApprovalMode: &approval,
						},
						Source: "agent_message_board_mcp",
					}
				}
			}
		}
		if !skipExecutorMCPServers && !mcpServersDisabled {
			// The host projection above is complete, so arming and joining the executor
			// read neither spends its budget on host work nor publishes a runtime
			// without the discovered servers (Rust #65343).
			r.ensureExecutorMCPDiscovery(context.Background(), threadID, turnParams, discoveryCache)
			discoveryCache.applyExecutorMCPServers(r, config, selectedEnvironmentMaps, cfg.Requirements)
		}
		applyHostMCPRuntimePaths(config, r.hostMCPPathContextForTurn(threadID, turnParams))
		// Rust #39335: attachment-scoped MCP servers are only enabled when
		// their environment is selected and available for the thread.
		config.AvailableEnvironment = append([]string(nil), availableEnvironment...)
		config.EnvironmentAuthority = environmentAuthority.Clone()
		r.applyMCPPermissionAuthority(config, threadID, r.currentMCPElicitationAuthority(threadID, "", "", "", "").PermissionProfile)
		return config
	}
	service := r.mcpRuntimes.serviceForThread(threadID, cfg, authRevision, environmentFingerprint, func(cfg *config.Config) *mcp.MCPService {
		service := mcp.NewMCPService(runtimeConfig(cfg))
		r.configureMCPService(service)
		r.observeMCPStartupStatus(service, threadID)
		return service
	}, func(service *mcp.MCPService, cfg *config.Config) {
		service.ApplyRuntimeConfig(runtimeConfig(cfg))
		r.configureMCPService(service)
	})
	if service == nil {
		return nil, true
	}
	return service, true
}

func (r *RuntimeRouter) prewarmMCPThread(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || r.mcpRuntimes == nil {
		return
	}
	r.mcpRuntimes.schedulePrewarm(threadID, func() {
		service, managed := r.managedMCPServiceForThread(threadID, nil)
		if !managed || service == nil {
			return
		}
		_, err := service.ListStatusChecked(&mcp.MCPListServerStatusParams{
			ThreadID: stringPtrIfNotEmpty(threadID),
			Detail:   &mcp.MCPServerStatusDetail{Mode: mcp.MCPServerStatusDetailToolsAndAuthOnly},
		})
		if err != nil {
			slog.Warn("failed to prewarm thread MCP runtime", "thread_id", threadID, "error", err)
		}
		if !r.mcpRuntimes.isCurrent(threadID, service) {
			_ = service.Close()
		}
	})
}

// requestMCPRuntimeReprojection marks the thread's MCP projection dirty and
// starts a background prewarm. Cloud catalog publication uses this immediate
// path so a slow skill lookup or a cancelled sibling cannot postpone MCP
// startup until the first turn (Rust #62876).
func (r *RuntimeRouter) requestMCPRuntimeReprojection(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || r.mcpRuntimes == nil {
		return
	}
	r.mcpRuntimes.markThreadDirty(threadID)
	r.prewarmMCPThread(threadID)
}

// requestMCPReprojectOnNextTurn is the app-server equivalent of Rust's
// CodexThread::reproject_mcp_on_next_turn (#61356): the next regular turn
// rebuilds the MCP projection after turn start and before tools are bound.
func (r *RuntimeRouter) requestMCPReprojectOnNextTurn(threadID string) {
	if r == nil || r.mcpRuntimes == nil {
		return
	}
	r.mcpRuntimes.requestReprojectOnNextTurn(threadID)
}

// startDeferredMCPReprojection claims a deferred reprojection request and
// invalidates the thread runtime so the tools bound to this turn see the
// rebuilt projection (Rust #61356).
func (r *RuntimeRouter) startDeferredMCPReprojection(threadID string) {
	if r == nil || r.mcpRuntimes == nil {
		return
	}
	if r.mcpRuntimes.claimReprojectOnNextTurn(threadID) {
		r.mcpRuntimes.invalidateThread(threadID)
	}
}

func (r *RuntimeRouter) prewarmLoadedMCPThreads() {
	if r == nil {
		return
	}
	for _, threadID := range r.requireThreadStatus().LoadedThreadIDs() {
		r.prewarmMCPThread(threadID)
	}
}

func mcpConfigContainsThreadRuntime(cfg *config.Config) bool {
	if cfg == nil || cfg.Values == nil {
		return false
	}
	for _, key := range []string{"mcp_servers", "mcpServers"} {
		if servers, ok := cfg.Values[key].(map[string]any); ok && len(servers) > 0 {
			return true
		}
	}
	return cfg.Requirements != nil && (cfg.Requirements.MCPServers != nil || cfg.Requirements.Plugins != nil)
}

// persistFullMCPArgumentsForThread mirrors Rust #70158: paginated history
// truncates oversized MCP tool arguments unless the thread disables the
// truncate_mcp_arguments feature.
func (r *RuntimeRouter) persistFullMCPArgumentsForThread(threadID session.ThreadID) bool {
	cfg := r.effectiveMCPConfigForThread(string(threadID))
	return cfg != nil && !features.Enabled(cfg.FeatureSettings(), "truncate_mcp_arguments")
}

func (r *RuntimeRouter) effectiveMCPConfigForThread(threadID string) *config.Config {
	params := &turn.TurnStartParams{ThreadID: strings.TrimSpace(threadID)}
	if active := r.activeTurnParams(threadID); active != nil {
		params = active
	} else if r != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		if record, err := r.threadRecord(session.ThreadID(threadID), true, false); err == nil && record != nil {
			settings := r.threadSettingsForTurn(threadID)
			params.CWD = firstNonEmpty(threadSettingsCWD(settings), strings.TrimSpace(record.Metadata.CWD))
			params.Model = firstNonEmpty(threadSettingsModel(settings), strings.TrimSpace(record.Metadata.Model))
			params.Config = threadRecordConfigOverrides(record)
			if strings.TrimSpace(providerFromTurnStart(params)) == "" && strings.TrimSpace(record.Metadata.ModelProvider) != "" {
				params.Config = mergeTurnConfigOverrides(params.Config, map[string]any{"model_provider": strings.TrimSpace(record.Metadata.ModelProvider)})
			}
		}
	}
	if host := r.hostMCPPathContextForTurn(strings.TrimSpace(threadID), params); host.CWD != "" {
		cloned := *params
		cloned.CWD = host.CWD
		params = &cloned
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return &config.Config{Values: map[string]any{}}
	}
	return cfg
}

func (r *RuntimeRouter) currentMCPElicitationAuthority(threadID, serverName, connectorID, toolName, toolTitle string) mcpElicitationAuthority {
	cfg := r.effectiveMCPConfigForThread(threadID)
	authority := mcpElicitationAuthority{
		GuardianNestedApprovalContext: cfg != nil && features.Enabled(cfg.FeatureSettings(), "guardian_nested_approval_context"),
		ApprovalPolicy:                turnApprovalPolicyForTurn(cfg, nil),
		ApprovalsReviewer:             turnApprovalsReviewerForTurn(cfg, nil),
		AllowsMCPElicitations:         granularMCPElicitationsAllowed(cfg, nil),
	}
	settings := r.threadSettingsForTurn(threadID)
	cwd := ""
	params := &turn.TurnStartParams{ThreadID: strings.TrimSpace(threadID)}
	if settings != nil {
		cwd = strings.TrimSpace(settings.CWD)
		if model := strings.TrimSpace(threadSettingsModel(settings)); model != "" {
			params.Model = model
		}
		if policy, ok := parseTurnApprovalPolicy(settings.ApprovalPolicy); ok {
			authority.ApprovalPolicy = policy
		}
		if reviewer := strings.TrimSpace(settings.ApprovalsReviewer); reviewer != "" {
			authority.ApprovalsReviewer = reviewer
		}
		if settings.ActivePermissionProfile != nil && strings.TrimSpace(*settings.ActivePermissionProfile) != "" {
			params.Permissions = cloneString(settings.ActivePermissionProfile)
		} else if strings.TrimSpace(settings.SandboxPolicy) != "" {
			params.SandboxPolicy = settings.SandboxPolicy
		}
	}
	if active := r.activeTurnParams(threadID); active != nil {
		if cwd == "" {
			cwd = strings.TrimSpace(active.CWD)
		}
		if strings.TrimSpace(params.Model) == "" {
			params.Model = strings.TrimSpace(active.Model)
		}
		if settings == nil || strings.TrimSpace(settings.ApprovalPolicy) == "" {
			authority.ApprovalPolicy = turnApprovalPolicyForTurn(cfg, active)
		}
		if settings == nil || strings.TrimSpace(settings.ApprovalsReviewer) == "" {
			authority.ApprovalsReviewer = turnApprovalsReviewerForTurn(cfg, active)
		}
		authority.AllowsMCPElicitations = granularMCPElicitationsAllowed(cfg, active)
		if params.Permissions == nil && params.SandboxPolicy == nil {
			params.Permissions = cloneString(active.Permissions)
			params.SandboxPolicy = active.SandboxPolicy
		}
	}
	if resolution, err := turnSandboxPermissionProfile(cfg, cwd, params); err == nil && resolution != nil {
		authority.PermissionProfile = resolution.Profile
	}
	// Rust #40728: an MCP server's elicitation uses the authority published for
	// that server, not the thread-wide authority. A published runtime without an
	// entry for this server has no authority for it, so the elicitation is
	// declined (handled by the caller).
	if serverName = strings.TrimSpace(serverName); serverName != "" {
		if service := r.publishedMCPServiceForThread(threadID); service != nil && service.HasPublishedPermissionAuthority() {
			authority.ServerAuthorityPublished = true
			authority.PermissionProfile = nil
			if profile, ok := service.PermissionProfileForServer(serverName); ok {
				authority.PermissionProfile = profile
			}
		}
	}
	// Rust 2230d64464 (#38108): MCP tool call approvals resolve the reviewer
	// per server/per connector from the apps config layers, validated against
	// the managed approvals_reviewer requirements, before falling back to the
	// thread-level reviewer.
	authority.ApprovalsReviewer = mcpApprovalsReviewerForElicitation(cfg, authority.ApprovalsReviewer, serverName, connectorID, "", params.Model, toolName, toolTitle)
	return authority
}

// threadEnvironmentSelections returns the thread's currently selected turn
// environments, preferring the active turn and falling back to the persisted
// selection (Rust session turn_environments()).
func (r *RuntimeRouter) threadEnvironmentSelections(threadID string) []map[string]any {
	if r == nil {
		return nil
	}
	if params := r.activeTurnParams(threadID); params != nil && len(params.Environments) > 0 {
		return params.Environments
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return nil
	}
	return environmentSelectionsFromAny(record.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey])
}

// applyMCPPermissionAuthority publishes the per-server authority carried by a
// thread's MCP runtime (Rust #40728). Executor-attached servers use the
// authority of their selected environment; the controller-owned Apps server,
// local servers, and selected-plugin servers use the thread authority; a server
// whose authority cannot be resolved gets no entry, so its calls and
// elicitations are rejected rather than inheriting another owner's authority.
func (r *RuntimeRouter) applyMCPPermissionAuthority(runtime *mcp.RuntimeConfig, threadID string, threadProfile *sandbox.PermissionProfile) {
	if r == nil || runtime == nil {
		return
	}
	if threadProfile == nil {
		// Go's effective default sandbox when no profile is configured is
		// workspace-write. Publish it so authority resolution never fails closed
		// for a server that merely inherits the thread authority.
		defaultProfile := sandbox.WorkspaceWritePermissionProfile()
		threadProfile = &defaultProfile
	}
	runtime.PermissionProfile = threadProfile
	selections := r.threadEnvironmentSelections(threadID)
	environmentProfiles := map[string]*sandbox.PermissionProfile{}
	for _, selection := range selections {
		environmentID := selectionEnvironmentID(selection)
		if environmentID == "" {
			continue
		}
		state, err := environmentConfigStateFromAnyMap(selection)
		if err != nil || state.Kind != EnvironmentConfigReady {
			continue
		}
		if profile := environmentConfigPermissionProfile(state.Config); profile != nil {
			environmentProfiles[environmentID] = profile
		}
	}
	// Go keeps attachment-scoped servers usable before any environment is
	// selected (see mcpServerEnvironmentAvailable), so pre-attachment servers
	// inherit the thread authority instead of failing closed. Rust does not
	// offer those servers at all, so there is no Rust behavior to match here.
	if len(selections) == 0 && runtime.PermissionProfile != nil {
		for _, registration := range runtime.Servers {
			if !registration.Config.Enabled {
				continue
			}
			environmentID := registration.Config.EffectiveEnvironmentID()
			if environmentID == "" {
				continue
			}
			if _, ok := environmentProfiles[environmentID]; !ok {
				environmentProfiles[environmentID] = runtime.PermissionProfile
			}
		}
	}
	runtime.SetServerPermissionProfiles(environmentProfiles)
}

// publishedMCPServiceForThread returns the thread's current MCP runtime without
// building or refreshing it.
func (r *RuntimeRouter) publishedMCPServiceForThread(threadID string) *mcp.MCPService {
	if r == nil || r.mcpRuntimes == nil {
		return nil
	}
	return r.mcpRuntimes.publishedService(threadID)
}

// mcpApprovalsReviewerForElicitation mirrors Rust's
// mcp_approvals_reviewer_from_layers (codex-rs/core/src/connectors.rs): a
// model listed in auto_review.required_on_models always uses auto_review; for
// the codex-apps MCP server the tool's own approvals_reviewer, then the account
// link's, then the connector's, then the apps default is used when the managed
// requirements permit it; otherwise the thread-level reviewer applies. toolName
// and toolTitle are set only when the caller can verify the app tool invocation
// (Rust #62360); the raw tool name wins over its title.
func mcpApprovalsReviewerForElicitation(cfg *config.Config, defaultReviewer, serverName, connectorID, linkID, model, toolName, toolTitle string) string {
	defaultReviewer = strings.TrimSpace(defaultReviewer)
	if defaultReviewer == "" {
		defaultReviewer = "user"
	}
	if autoReviewRequiredForModel(cfg, model) {
		return string(config.ApprovalsReviewerAutoReview)
	}
	reviewer := ""
	if mcp.IsCodexAppsMCPServerName(serverName) {
		reviewer = connectorApprovalsReviewerFromConfig(cfg, connectorID, linkID, toolName, toolTitle)
	}
	// Rust #62360 accepts the app reviewer only when the managed requirements
	// allow it, then validates the thread-level reviewer the same way, and only
	// then falls back to the requirement's own value.
	if reviewer != "" && approvalsReviewerAllowedByRequirements(cfg, reviewer) {
		return reviewer
	}
	if approvalsReviewerAllowedByRequirements(cfg, defaultReviewer) {
		return defaultReviewer
	}
	if fallback := approvalsReviewerRequirementFallback(cfg); fallback != "" {
		return fallback
	}
	return defaultReviewer
}

// connectorApprovalsReviewerFromConfig reads the approvals_reviewer from the
// effective apps config: the tool's own entry (Rust #62360), then the account
// link's entry (Rust #42056), then the connector-specific entry, then the
// `_default` entry. Mirrors Rust apps_config_from_layer_stack.
func connectorApprovalsReviewerFromConfig(cfg *config.Config, connectorID, linkID, toolName, toolTitle string) string {
	if cfg == nil || cfg.Values == nil {
		return ""
	}
	appsConfig := apps.AppsConfigFromValues(cfg.Values)
	if appsConfig == nil {
		return ""
	}
	connectorID = strings.TrimSpace(connectorID)
	linkID = strings.TrimSpace(linkID)
	if connectorID != "" {
		if app, ok := appsConfig.Apps[connectorID]; ok {
			if tool, found := app.Tools.ForTool(toolName, toolTitle); found && tool.ApprovalsReviewer != nil {
				if reviewer := strings.TrimSpace(*tool.ApprovalsReviewer); reviewer != "" {
					return reviewer
				}
			}
			if linkID != "" && app.Links != nil {
				if link, found := app.Links.Links[linkID]; found && link.ApprovalsReviewer != nil {
					if reviewer := strings.TrimSpace(*link.ApprovalsReviewer); reviewer != "" {
						return reviewer
					}
				}
			}
			if app.ApprovalsReviewer != nil {
				if reviewer := strings.TrimSpace(*app.ApprovalsReviewer); reviewer != "" {
					return reviewer
				}
			}
		}
	}
	if appsConfig.Default != nil && appsConfig.Default.ApprovalsReviewer != nil {
		return strings.TrimSpace(*appsConfig.Default.ApprovalsReviewer)
	}
	return ""
}

// approvalsReviewerRequirementFallback returns the managed requirement's own
// approvals reviewer: the first allowed entry, mirroring Rust
// requirements.approvals_reviewer.value() used when both the app reviewer and
// the thread-level reviewer are disallowed.
func approvalsReviewerRequirementFallback(cfg *config.Config) string {
	if cfg == nil || cfg.Requirements == nil || len(cfg.Requirements.AllowedApprovalsReviewers) == 0 {
		return ""
	}
	return string(cfg.Requirements.AllowedApprovalsReviewers[0])
}

// approvalsReviewerAllowedByRequirements reports whether the candidate
// approvals_reviewer satisfies the managed allowed_approvals_reviewers
// requirements (Rust requirements.approvals_reviewer.can_set).
func approvalsReviewerAllowedByRequirements(cfg *config.Config, reviewer string) bool {
	reviewer = strings.TrimSpace(reviewer)
	if reviewer == "" {
		return false
	}
	if cfg == nil || cfg.Requirements == nil || len(cfg.Requirements.AllowedApprovalsReviewers) == 0 {
		return true
	}
	for _, allowed := range cfg.Requirements.AllowedApprovalsReviewers {
		if string(allowed) == reviewer {
			return true
		}
	}
	return false
}

// persistMCPToolApprovalAmendment applies the persistent MCP tool approval
// policy amendment chosen through "Allow and don't ask me again"
// (Rust maybe_persist_mcp_tool_approval in mcp_tool_call.rs). For the
// codex-apps server it writes apps.<connector_id>.tools.<tool>.approval_mode;
// for custom MCP servers it writes mcp_servers.<server>.tools.<tool>
// .approval_mode in the user config.
func (r *RuntimeRouter) persistMCPToolApprovalAmendment(request *mcp.MCPElicitationRequest, response *MCPElicitationRequestResponse) error {
	if r == nil || r.services.Config == nil || request == nil {
		return nil
	}
	meta, ok := requestMetaMap(request)
	if !ok {
		return fmt.Errorf("MCP tool approval metadata is missing")
	}
	toolName := strings.TrimSpace(stringFromMap(meta, "tool_name"))
	if toolName == "" {
		return fmt.Errorf("MCP tool approval metadata must include a non-empty tool_name")
	}
	serverName := mcpElicitationServerName(request)
	if serverName == "" {
		serverName = strings.TrimSpace(request.ServerName)
	}
	if serverName == "" {
		return fmt.Errorf("MCP tool approval is missing the server name")
	}
	keyPath := ""
	connectorID := strings.TrimSpace(stringFromMap(meta, "connector_id"))
	keyPath = mcpToolApprovalKeyPath(serverName, connectorID, r.mcpServerPluginID(serverName), toolName)
	if keyPath == "" {
		return fmt.Errorf("codex-apps MCP tool approval is missing connector_id")
	}
	_, err := r.services.Config.BatchWrite(&config.ConfigBatchWriteParams{
		Edits: []config.ConfigEdit{{
			KeyPath: keyPath,
			Value:   "approve",
		}},
	})
	return err
}

// mcpToolApprovalKeyPath mirrors Rust's maybe_persist_mcp_tool_approval target:
// codex-apps approvals are connector-scoped, plugin-contributed servers persist
// under the plugin's own config section (Rust #44655), and every other server
// uses the global mcp_servers section. An empty result means the request is
// missing required metadata.
func mcpToolApprovalKeyPath(serverName string, connectorID string, pluginID string, toolName string) string {
	if mcp.IsCodexAppsMCPServerName(serverName) {
		if strings.TrimSpace(connectorID) == "" {
			return ""
		}
		return "apps." + configKeyPathSegment(connectorID) + ".tools." + configKeyPathSegment(toolName) + ".approval_mode"
	}
	if pluginID = strings.TrimSpace(pluginID); pluginID != "" {
		return "plugins." + configKeyPathSegment(pluginID) + ".mcp_servers." + configKeyPathSegment(serverName) + ".tools." + configKeyPathSegment(toolName) + ".approval_mode"
	}
	return "mcp_servers." + configKeyPathSegment(serverName) + ".tools." + configKeyPathSegment(toolName) + ".approval_mode"
}

// mcpServerPluginID returns the plugin that contributes serverName, if any, so a
// plugin server's approval lands in the plugin's config section.
func (r *RuntimeRouter) mcpServerPluginID(serverName string) string {
	serverName = strings.TrimSpace(serverName)
	if r == nil || r.services.Plugins == nil || serverName == "" {
		return ""
	}
	for _, contribution := range r.services.Plugins.EnabledMCPServerContributions() {
		if strings.TrimSpace(contribution.Name) == serverName {
			return strings.TrimSpace(contribution.PluginID)
		}
	}
	return ""
}

// configKeyPathSegment escapes a config key path segment (quotes and dots) so
// it can be embedded in a dotted ConfigService key path.
func configKeyPathSegment(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, `"`, `\"`)
	if strings.ContainsAny(value, ".\"'") {
		return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
	}
	return value
}

// recordMCPToolApprovalResolution records the unified approval
// resolution-source telemetry for an MCP tool call approval resolved by the
// user through the client (Rust record_resolution in approvals.rs). Guardian
// resolutions are recorded through the guardian review analytics path instead;
// permission-hook resolutions are recorded through hook-run analytics.
func (r *RuntimeRouter) recordMCPToolApprovalResolution(request *mcp.MCPElicitationRequest, response *MCPElicitationRequestResponse) {
	if r == nil || request == nil || response == nil {
		return
	}
	if mcpElicitationApprovalKind(request) != "mcp_tool_call" {
		return
	}
	itemID := appserverMCPElicitationID(request)
	if itemID == "" {
		return
	}
	threadID := strings.TrimSpace(request.ThreadID)
	turnID := strings.TrimSpace(request.TurnID)
	if threadID == "" || turnID == "" {
		return
	}
	outcome := mcpToolApprovalFinalOutcome(response.Action)
	r.recordToolItemReviewSummary(threadID, turnID, itemID, toolItemReviewSummary{
		ReviewCount:          1,
		UserReviewCount:      1,
		FinalApprovalOutcome: outcome,
	})
}

func mcpToolApprovalFinalOutcome(action MCPElicitationAction) string {
	switch action {
	case MCPElicitationActionAccept:
		return telemetry.FinalApprovalOutcomeUserApproved
	case MCPElicitationActionDecline:
		return telemetry.FinalApprovalOutcomeUserDenied
	default:
		return telemetry.FinalApprovalOutcomeUserAborted
	}
}

func granularMCPElicitationsAllowed(cfg *config.Config, params *turn.TurnStartParams) bool {
	raw := any(nil)
	if cfg != nil && cfg.Values != nil {
		raw = cfg.Values["approval_policy"]
	}
	if params != nil && params.ApprovalPolicy != nil {
		raw = params.ApprovalPolicy
	}
	return granularMCPApprovalValue(raw)
}

func granularMCPApprovalValue(raw any) bool {
	values, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	if nested, ok := values["granular"].(map[string]any); ok {
		values = nested
	}
	for _, key := range []string{"mcp_elicitations", "mcpElicitations"} {
		if allowed, ok := values[key].(bool); ok {
			return allowed
		}
	}
	return false
}

func (r *RuntimeRouter) mcpRootsForThread(threadID string) []mcp.MCPRoot {
	paths := r.mcpRootPathsForThread(threadID)
	if len(paths) == 0 {
		return nil
	}
	roots := make([]mcp.MCPRoot, 0, len(paths))
	for _, path := range paths {
		root := mcp.NewMCPFileRoot(path)
		if root != nil {
			roots = append(roots, *root)
		}
	}
	return roots
}

func (r *RuntimeRouter) mcpRootPathsForThread(threadID string) []string {
	selected := r.selectedCapabilityMCPRootPaths(threadID)
	if params := r.activeTurnParams(threadID); params != nil {
		paths := normalizedMCPRootPaths(r, params.RuntimeWorkspaceRoots)
		if len(paths) == 0 {
			paths = normalizedMCPRootPaths(r, []string{params.CWD})
		}
		if len(paths) > 0 {
			return mergeMCPRootPaths(paths, selected)
		}
	}
	threadID = strings.TrimSpace(threadID)
	if threadID != "" && r != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		if record, err := r.threadRecord(session.ThreadID(threadID), true, false); err == nil && record != nil {
			paths := normalizedMCPRootPaths(r, stringSliceFromAny(record.Metadata.Extra["runtime_workspace_roots"]))
			if len(paths) == 0 {
				paths = normalizedMCPRootPaths(r, []string{record.Metadata.CWD})
			}
			if len(paths) > 0 {
				return mergeMCPRootPaths(paths, selected)
			}
		}
	}
	if r != nil {
		return mergeMCPRootPaths(normalizedMCPRootPaths(r, []string{r.services.DefaultCWD}), selected)
	}
	return selected
}

func (r *RuntimeRouter) selectedCapabilityMCPRootPaths(threadID string) []string {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return nil
	}
	// Rust b43de77679 (#38067): merge persisted thread roots with the ready
	// attachment roots installed by environment readiness reports, keeping
	// thread roots first and hiding attachments that are not ready yet.
	status := r.inspectSelectedCapabilityRootsForThread(record)
	paths := make([]string, 0, len(status.ReadyRoots))
	for _, selected := range status.ReadyRoots {
		if selected.Location.Type != CapabilityRootLocationEnvironment {
			continue
		}
		environmentID := strings.TrimSpace(selected.Location.EnvironmentID)
		if environmentID != "" && environmentID != "local" {
			// Remote environment paths are not native paths for the primary MCP client,
			// regardless of whether the environment is currently connected.
			continue
		}
		if path := capabilityRootLocalPath(selected.Location.Path); strings.TrimSpace(path) != "" {
			paths = append(paths, path)
		}
	}
	return normalizedMCPRootPaths(r, paths)
}

// inspectSelectedCapabilityRootsForThread returns the merged selected
// capability roots for a thread: persisted thread roots first, then the ready
// attachment roots carried by Ready environment configurations and installed
// by environment readiness reports, deduplicated by root ID (Rust
// ThreadEnvironments::inspect_selected_capability_roots, #38067, #38521).
func (r *RuntimeRouter) inspectSelectedCapabilityRootsForThread(record *session.Record) SelectedCapabilityRootsStatus {
	threadRoots := r.selectedCapabilityRootsForThread(record)
	attachmentRoots := readyAttachmentRootsFromSelections(record)
	merged := combineSelectedCapabilityRoots(threadRoots, attachmentRoots)
	seen := make(map[string]struct{}, len(merged))
	unique := make([]SelectedCapabilityRoot, 0, len(merged))
	for _, root := range merged {
		if _, dup := seen[root.ID]; dup {
			continue
		}
		seen[root.ID] = struct{}{}
		unique = append(unique, root)
	}
	if r == nil || r.services.Environment == nil {
		return SelectedCapabilityRootsStatus{ReadyRoots: cloneSelectedCapabilityRoots(unique)}
	}
	return r.services.Environment.InspectSelectedCapabilityRoots(unique)
}

// selectedCapabilityRootsForThread restricts the thread's retained capability
// roots to the environments its current selections name, restoring the original
// root order (Rust #51493 TurnEnvironmentSnapshot::selected_capability_roots,
// codex-rs/core/src/environment_selection.rs). Deselecting an environment drops
// its roots from discovery without forgetting them, so reselecting restores
// them.
func (r *RuntimeRouter) selectedCapabilityRootsForThread(record *session.Record) []SelectedCapabilityRoot {
	roots := threadSelectedCapabilityRoots(record)
	if record == nil || len(roots) == 0 {
		return roots
	}
	return restrictCapabilityRootsToSelections(roots, r.threadEnvironmentSelections(string(record.ID)))
}

// threadSelectedCapabilityRoots decodes the persisted thread capability roots
// from a session record.
func threadSelectedCapabilityRoots(record *session.Record) []SelectedCapabilityRoot {
	if record == nil {
		return nil
	}
	roots := make([]SelectedCapabilityRoot, 0, len(record.Metadata.SelectedCapabilityRoots))
	for _, raw := range record.Metadata.SelectedCapabilityRoots {
		var selected SelectedCapabilityRoot
		if json.Unmarshal(raw, &selected) == nil {
			roots = append(roots, selected)
		}
	}
	return roots
}

// readyAttachmentRootsFromSelections collects the capability roots carried by
// Ready environment configurations persisted on the thread's selections.
// Pending and Failed attachments are excluded (#38684).
func readyAttachmentRootsFromSelections(record *session.Record) []SelectedCapabilityRoot {
	if record == nil || record.Metadata.Extra == nil {
		return nil
	}
	selections := environmentSelectionsFromAny(record.Metadata.Extra[runtimeEnvironmentSelectionsExtraKey])
	var roots []SelectedCapabilityRoot
	for _, selection := range selections {
		state, err := environmentConfigStateFromAnyMap(selection)
		if err != nil || state.Kind != EnvironmentConfigReady || state.Config == nil {
			continue
		}
		roots = append(roots, cloneSelectedCapabilityRoots(state.Config.SelectedCapabilityRoots)...)
	}
	return roots
}

func mergeMCPRootPaths(groups ...[]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, group := range groups {
		for _, path := range group {
			key := strings.ToLower(filepath.Clean(strings.TrimSpace(path)))
			if key == "" || key == "." || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, path)
		}
	}
	return out
}

func (r *RuntimeRouter) activeTurnParams(threadID string) *turn.TurnStartParams {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.Params == nil {
		return nil
	}
	return cloneTurnStartParams(active.Params)
}

func (r *RuntimeRouter) activeRuntimeTurnSnapshot(threadID string) *Turn {
	return r.activeRuntimeTurnSnapshotWithItemsView(threadID, TurnItemsFull)
}

// activeRuntimeTurnSnapshotMetadata returns the running turn without
// materializing or cloning its items (Rust #46510
// ThreadHistoryBuilder::active_turn_metadata_snapshot): the turn reports
// TurnItemsNotLoaded, which is what a metadata-only resume needs for its status
// check and its NotLoaded initial page.
func (r *RuntimeRouter) activeRuntimeTurnSnapshotMetadata(threadID string) *Turn {
	return r.activeRuntimeTurnSnapshotWithItemsView(threadID, TurnItemsNotLoaded)
}

func (r *RuntimeRouter) activeRuntimeTurnSnapshotWithItems(threadID string, includeItems bool) *Turn {
	view := TurnItemsNotLoaded
	if includeItems {
		view = TurnItemsFull
	}
	return r.activeRuntimeTurnSnapshotWithItemsView(threadID, view)
}

// activeRuntimeTurnSnapshotWithItemsView projects the active turn while it is
// built, retaining only the items requested by the resume view (Rust #46511).
func (r *RuntimeRouter) activeRuntimeTurnSnapshotWithItemsView(threadID string, view TurnItemsView) *Turn {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || strings.TrimSpace(active.TurnID) == "" {
		return nil
	}
	turnID := strings.TrimSpace(active.TurnID)
	startedAtMS := active.StartedAtMS
	params := cloneTurnStartParams(active.Params)

	startedAt := time.UnixMilli(startedAtMS).UTC().Unix()
	createdAt := time.UnixMilli(startedAtMS).UTC()
	if startedAtMS == 0 {
		now := time.Now().UTC()
		startedAt = now.Unix()
		createdAt = now
	}
	turn := &Turn{
		ID:         turnID,
		RootTurnID: stringPtrIfNotEmpty(rootTurnIDForTurn(params, turnID)),
		ItemsView:  TurnItemsNotLoaded,
		Status:     TurnStatusInProgress,
		StartedAt:  &startedAt,
	}
	if view == "" {
		view = TurnItemsSummary
	}
	if view == TurnItemsNotLoaded {
		return turn
	}
	items := []ThreadItem{}
	var firstUser *ThreadItem
	var finalAgent *ThreadItem
	for _, item := range r.sessionItemsForTurn(turnID, params, nil, createdAt) {
		if sessionItemIsHiddenThreadItem(&item) {
			continue
		}
		threadItem := BuildThreadItem(item)
		if view == TurnItemsFull {
			items = append(items, threadItem)
			continue
		}
		if firstUser == nil && threadItemIsUserMessage(threadItem) {
			firstUser = &threadItem
		}
		if threadItemIsAgentMessage(threadItem) && threadItemMessagePhase(threadItem) == string(MessagePhaseFinalAnswer) {
			finalAgent = &threadItem
		}
	}
	if view == TurnItemsSummary {
		if firstUser != nil {
			items = append(items, *firstUser)
		}
		if finalAgent != nil && (firstUser == nil || finalAgent.ID != firstUser.ID) {
			items = append(items, *finalAgent)
		}
	}
	turn.Items = items
	turn.ItemsView = view
	return turn
}

func normalizedMCPRootPaths(r *RuntimeRouter, values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	base := ""
	if r != nil {
		base = strings.TrimSpace(r.services.DefaultCWD)
	}
	for _, value := range values {
		path := strings.TrimSpace(value)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) && base != "" {
			path = filepath.Join(base, path)
		}
		path = filepath.Clean(path)
		if path == "." || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, path)
	}
	return out
}

func (r *RuntimeRouter) requireFeatures() *features.FeatureService {
	return requireServiceSlot(r, &r.services.Features, func() *features.FeatureService {
		return features.NewFeatureService(nil)
	})
}

func (r *RuntimeRouter) requireApps() *apps.AppService {
	return requireServiceSlot(r, &r.services.Apps, func() *apps.AppService { return apps.NewAppService(nil) })
}

func (r *RuntimeRouter) requireTurns() *turn.TurnService {
	return requireServiceSlot(r, &r.services.Turns, func() *turn.TurnService { return turn.NewTurnService() })
}

func (r *RuntimeRouter) requireSteerMailbox() *turn.SteerMailbox {
	r.servicesMu.Lock()
	defer r.servicesMu.Unlock()
	if r.services.SteerMailbox == nil {
		r.services.SteerMailbox = turn.NewSteerMailbox()
	}
	return r.services.SteerMailbox
}

func (r *RuntimeRouter) agentConfigured() bool {
	if r == nil {
		return false
	}
	r.servicesMu.Lock()
	defer r.servicesMu.Unlock()
	return r.services.Agent != nil
}

func (r *RuntimeRouter) agentSnapshot() model.AgentRunner {
	if r == nil {
		return nil
	}
	r.servicesMu.Lock()
	defer r.servicesMu.Unlock()
	return r.services.Agent
}

func (r *RuntimeRouter) requireAgent() model.AgentRunner {
	r.servicesMu.Lock()
	defer r.servicesMu.Unlock()
	if r.services.Agent == nil {
		r.services.Agent = &model.UnavailableAgentRunner{}
	}
	return r.services.Agent
}

func (r *RuntimeRouter) requireToolRouter(cwd string) (*tool.Router, error) {
	if r.services.ToolRouter != nil {
		return r.services.ToolRouter, nil
	}
	options := turn.DefaultToolRegistryOptions(cwd)
	options.CodexVersion = appServerVersion()
	options.UnifiedExec = r.services.UnifiedExec
	if r.services.CodeModeProvider != nil {
		options.CodeModeProvider = r.services.CodeModeProvider
	}
	options.CodeModeRuntime = r.codeModeRuntimeForThread("__default__")
	options.DisableCodeModeFallback = r.services.DisableCodeModeFallback
	options.EnableMCP = false
	options.EnableAgents = false
	router, err := turn.BuildToolRouter(options)
	if err != nil {
		return nil, err
	}
	r.services.ToolRouter = router
	return router, nil
}

func (r *RuntimeRouter) buildTurnRuntime(params *turn.TurnStartParams, turnID string) (*turn.Runtime, error) {
	return r.buildTurnRuntimeContext(context.Background(), params, turnID)
}

// multiAgentOverrideRefresher returns the per-step refresh that replaces the
// turn's Multi-Agent V2 catalog overrides and message-board descriptions with
// the sampling step's model catalog, so a mid-turn model change publishes that
// model's tool schemas and channel texts on the next step (Rust #46505/#47670
// step settings). It returns nil when the turn has neither store, leaving
// unaffected turns on their turn-start tool list.
func (r *RuntimeRouter) multiAgentOverrideRefresher(params *turn.TurnStartParams, turnID string, cfg *config.Config) func(string) {
	if r == nil || params == nil || cfg == nil {
		return nil
	}
	threadID := strings.TrimSpace(params.ThreadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return nil
	}
	active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
	if active == nil || (active.MultiAgentOverrides == nil && active.MessageBoardOverrides == nil) {
		return nil
	}
	store := active.MultiAgentOverrides
	boardOverrides := active.MessageBoardOverrides
	originator := params.Originator
	lastModel := ""
	return func(modelID string) {
		modelID = strings.TrimSpace(modelID)
		if modelID == "" || modelID == lastModel {
			return
		}
		lastModel = modelID
		info := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, originator)
		applyStepModelToolMessages(store, boardOverrides, info)
	}
}

// stepToolSurfaceRefresher returns the per-step refresh that republishes the
// model-dependent tool schemas for the sampling step's model. Rust builds every
// step's tool plan from the captured model settings (#44242); Go finalizes the
// registry once per turn, so the tools whose schema follows the model are
// refreshed here before that step's tool list is built. view_image is
// feature-gated rather than model-gated (Rust registers the handler whenever
// `features.view_image` is on and rejects a call from a step without image
// input), so only its `detail` argument follows the step's original-detail
// support.
func (r *RuntimeRouter) stepToolSurfaceRefresher(router *tool.Router, params *turn.TurnStartParams, turnID string, cwd string) func(string) {
	if r == nil || router == nil || router.Registry() == nil || params == nil {
		return nil
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || (cfg != nil && !features.Enabled(cfg.FeatureSettings(), "view_image")) {
		return nil
	}
	threadID := strings.TrimSpace(params.ThreadID)
	turnID = strings.TrimSpace(turnID)
	base := r.viewImageOptionsForTurn(cfg, params, cwd, threadID, turnID)
	if base == nil {
		return nil
	}
	lastModel := ""
	return func(modelID string) {
		modelID = strings.TrimSpace(modelID)
		if modelID == "" || modelID == lastModel {
			return
		}
		lastModel = modelID
		info := r.modelInfoForRuntimeWithConfig(modelID, cfg)
		options := *base
		options.CanRequestOriginalDetail = info != nil && info.SupportsImageDetailOriginal
		options.UnifiedImageBudget = unifiedImageBudgetEnabled(cfg, info)
		options.SafeImageDecoder = features.Enabled(cfg.FeatureSettings(), "safe_image_decoder")
		handler := tool.NewViewImageHandler(options)
		registry := router.Registry()
		if _, ok := registry.Lookup(tool.PlainName(tool.ViewImageToolName)); !ok {
			_ = router.RegisterIfAbsent(handler)
			return
		}
		// The registry stores a spec snapshot, so refresh it for the step even
		// though the call-time capabilities already resolve from StepSettings.
		registry.ReplaceSpec(handler.Spec())
	}
}

// applyStepModelToolMessages refreshes the turn's multi-agent overrides and
// channel-tool descriptions for one sampling step. A model that cannot be
// resolved clears both stores so the bundled texts and schemas apply.
func applyStepModelToolMessages(store *agent.MultiAgentToolOverrideStore, board *agentboard.MessageBoardToolOverrides, info *model.ModelInfo) {
	if store != nil {
		if info == nil {
			store.Replace(nil)
		} else {
			store.Replace(turn.MultiAgentToolOverridesFromCatalog(info.ModelMessages))
		}
	}
	if board != nil {
		board.Replace(messageBoardToolOverridesFromCatalog(info))
	}
}

func (r *RuntimeRouter) buildTurnRuntimeContext(ctx context.Context, params *turn.TurnStartParams, turnID string) (*turn.Runtime, error) {
	if r.services.TurnRuntime != nil {
		return r.services.TurnRuntime, nil
	}
	cwd := firstNonEmpty(params.CWD, r.services.DefaultCWD)
	router, err := r.toolRouterForTurnContext(ctx, cwd, params, turnID)
	if err != nil {
		return nil, err
	}
	hooks := r.turnHookAdapter(params, turnID)
	agent := r.agentForAppTurn(params, turnID)
	includeToolInfo := false
	var turnConfig *config.Config
	if cfg, err := r.effectiveConfigForTurn(params); err == nil {
		turnConfig = cfg
		if cfg != nil {
			// Rust features.tool_registry.turn_metadata_includes_tool_info: only
			// a gated turn reports the model-visible tool inventory.
			includeToolInfo = cfg.ToolRegistryTurnMetadataIncludesToolInfo()
		}
	}
	// Rust #57864: the interrupt-on-cancel feature makes a cancelled
	// Responses Lite turn interrupt the upstream response.
	interruptOnCancel := turnConfig != nil && features.Enabled(turnConfig.FeatureSettings(), "interrupt_on_cancel")
	indirectPrefixes, err := resolvedIndirectDescriptionPrefixesForTurn(r, router, params, turnConfig)
	if err != nil {
		return nil, err
	}
	var codeModeMessages *model.CodeModeToolMessages
	codeModeYieldTime := tool.CodeModeDefaultExecYieldTime
	resolveCodeModeMessages := func(string) *model.CodeModeToolMessages { return nil }
	unifiedImageBudgetForTurn := false
	resolveUnifiedImageBudget := func(string) bool { return false }
	codeModeAllToolsSchema := false
	resolveCodeModeAllToolsSchema := func(string) bool { return false }
	safeImageDecoder := false
	if turnConfig != nil {
		modelID := ""
		originator := ""
		if params != nil {
			modelID = strings.TrimSpace(params.Model)
			originator = params.Originator
		}
		modelID = firstNonEmpty(modelID, stringConfigValue(turnConfig, "model"))
		resolveCodeModeMessages = func(requestedModel string) *model.CodeModeToolMessages {
			requestedModel = firstNonEmpty(strings.TrimSpace(requestedModel), modelID)
			info := r.modelInfoForRuntimeWithConfigAndOriginator(requestedModel, turnConfig, originator)
			if info == nil || info.ModelMessages == nil {
				return nil
			}
			return info.ModelMessages.CodeMode()
		}
		codeModeMessages = resolveCodeModeMessages(modelID)
		codeModeYieldTime = turnConfig.CodeModeDefaultExecYieldTime()
		// Rust's unified_image_budget_enabled: the budget hides image detail for
		// lite models and models that can request `original`, for both the Code
		// Mode description and request image preparation.
		unifiedImageBudget := features.Enabled(turnConfig.FeatureSettings(), "unified_image_budget")
		resolveUnifiedImageBudget = func(requestedModel string) bool {
			if !unifiedImageBudget {
				return false
			}
			requestedModel = firstNonEmpty(strings.TrimSpace(requestedModel), modelID)
			info := r.modelInfoForRuntimeWithConfigAndOriginator(requestedModel, turnConfig, originator)
			return info != nil && (info.UseResponsesLite || info.SupportsImageDetailOriginal)
		}
		unifiedImageBudgetForTurn = resolveUnifiedImageBudget(modelID)
		codeModeAllToolsSchema = codeModeAllToolsSchemaEnabled(turnConfig, r.modelInfoForRuntimeWithConfigAndOriginator(modelID, turnConfig, originator))
		resolveCodeModeAllToolsSchema = func(requestedModel string) bool {
			requestedModel = firstNonEmpty(strings.TrimSpace(requestedModel), modelID)
			info := r.modelInfoForRuntimeWithConfigAndOriginator(requestedModel, turnConfig, originator)
			return codeModeAllToolsSchemaEnabled(turnConfig, info)
		}
		safeImageDecoder = features.Enabled(turnConfig.FeatureSettings(), "safe_image_decoder")
	}
	allowedTools := r.threadAllowedToolsForThread(params.ThreadID)
	// Rust #57586 installs HostToolInvocationLookup on V2 threads so a host can
	// resolve a live call before creating a reserved child.
	invocationRegistry := r.turnInvocationRegistry(params.ThreadID, turnConfig)
	// Rust #57433: the turn's tool router reviews opted-in native calls before
	// dispatch, seeing the arguments pre-tool hooks produced.
	router.SetGuardianReview(r.nativeToolGuardianReview(params.ThreadID, turnID))
	dynamicCaller := dynamicToolServerRequestCaller{broker: r.requireServerRequests()}
	var dynamicTools []turn.DynamicToolSpec
	if params != nil {
		dynamicTools = params.CloneDynamicTools()
	}
	turnRuntime := turn.NewRuntime(&turn.RuntimeOptions{
		Agent:                          agent,
		Router:                         router,
		ToolRegistrationMetrics:        r.services.TurnMetrics,
		TurnMetrics:                    r.services.TurnMetrics,
		ToolMetadataMetrics:            r.services.TurnMetrics,
		CodeModeMessages:               codeModeMessages,
		UnifiedImageBudget:             unifiedImageBudgetForTurn,
		SafeImageDecoder:               safeImageDecoder,
		IncludeUsageAttribution:        params != nil && params.ExperimentalRawEvents,
		AllowedTools:                   allowedTools,
		CodeModeMessagesForModel:       resolveCodeModeMessages,
		UnifiedImageBudgetForModel:     resolveUnifiedImageBudget,
		CodeModeAllToolsSchema:         codeModeAllToolsSchema,
		CodeModeAllToolsSchemaForModel: resolveCodeModeAllToolsSchema,
		CodeModeDefaultExecYieldTime:   codeModeYieldTime,
		Hooks:                          hooks,
		SteerMailbox:                   r.requireSteerMailbox(),
		ExecutedToolCalls:              r.executedToolCallRecorder(params.ThreadID),
		TurnMetadataIncludesToolInfo:   includeToolInfo,
		// Rust threads the effective model's truncation policy onto every tool
		// call so a tool can bound its response budget.
		TruncationPolicyForModel: func(modelID string) *utils.TruncationPolicy {
			if turnConfig == nil {
				return nil
			}
			originator := ""
			if params != nil {
				originator = params.Originator
			}
			info := r.modelInfoForRuntimeWithConfigAndOriginator(strings.TrimSpace(modelID), turnConfig, originator)
			if info == nil || info.TruncationPolicy.Limit <= 0 {
				return nil
			}
			return &utils.TruncationPolicy{
				Mode:  utils.PolicyMode(info.TruncationPolicy.Mode),
				Limit: int(info.TruncationPolicy.Limit),
			}
		},
		// Rust's handle_any_tool marks the thread's memory mode polluted when a
		// tool output carries external context and memories are disabled on it.
		OnToolOutputExternalContext: r.markThreadMemoryPollutedOnToolOutput,
		// Rust #48135: the instant-interrupt feature is what opts a sampling
		// request into watching queued user input for code-mode yielding.
		InstantInterrupt: turnConfig != nil && features.Enabled(turnConfig.FeatureSettings(), "instant_interrupt"),
		// Rust #49262/#51249: the defer-mailbox-preemption feature is what keeps a
		// sampling response's remaining tool calls when inter-agent mail is queued
		// at a commentary or partial-answer boundary.
		DeferMailboxPreemption:      turnConfig != nil && features.Enabled(turnConfig.FeatureSettings(), "defer_mailbox_preemption"),
		InterruptOnCancel:           interruptOnCancel,
		IndirectDescriptionPrefixes: indirectPrefixes,
		DynamicToolCaller:           dynamicCaller,
		DynamicToolThreadID:         strings.TrimSpace(params.ThreadID),
		DynamicToolTurnID:           strings.TrimSpace(turnID),
		DynamicTools:                dynamicTools,
		DynamicToolStepRefresh:      r.services.AllowPersistentDynamicToolUpdates,
		MultiAgentOverridesForModel: r.multiAgentOverrideRefresher(params, turnID, turnConfig),
		StepToolSurface:             r.stepToolSurfaceRefresher(router, params, turnID, cwd),
		// Rust #44242: a step that switches models is planned from that
		// step's captured settings instead of the turn-start plan.
		StepToolPlan:       r.stepToolPlanForTurn(params.ThreadID, turnID),
		InvocationRegistry: invocationRegistry,
	})
	// A replacement accepted while this turn is running publishes onto this
	// runtime, which refreshes the tool list before the next sampling step.
	if turnRuntime != nil && strings.TrimSpace(params.ThreadID) != "" && strings.TrimSpace(turnID) != "" {
		r.threads.UpdateTurn(params.ThreadID, turnID, func(active *activeRuntimeTurn) {
			active.Runtime = turnRuntime
		})
	}
	return turnRuntime, nil
}

func indirectDescriptionPrefixesFromModel(in *model.IndirectDescriptionPrefixes) *tool.IndirectDescriptionPrefixes {
	if in == nil {
		return nil
	}
	return &tool.IndirectDescriptionPrefixes{
		Namespaces:            cloneStringMap(in.Namespaces),
		BuiltinToolNamespaces: cloneStringMap(in.BuiltinToolNamespaces),
		MCPServers:            cloneStringMap(in.MCPServers),
	}
}

func resolvedIndirectDescriptionPrefixesForTurn(
	r *RuntimeRouter,
	router *tool.Router,
	params *turn.TurnStartParams,
	cfg *config.Config,
) (*tool.IndirectNamespacePrefixes, error) {
	if r == nil || router == nil || router.Registry() == nil {
		return nil, nil
	}
	modelID := ""
	originator := ""
	if params != nil {
		modelID = strings.TrimSpace(params.Model)
		originator = params.Originator
	}
	if modelID == "" {
		modelID = stringConfigValue(cfg, "model")
	}
	info := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, originator)
	if info == nil || info.ModelMessages == nil || info.ModelMessages.Tools == nil {
		return nil, nil
	}
	prefixes := indirectDescriptionPrefixesFromModel(info.ModelMessages.Tools.IndirectDescriptionPrefixes)
	if prefixes == nil {
		return nil, nil
	}
	return tool.NewIndirectNamespacePrefixes(prefixes, router.Registry().MCPServerNamespaces(), router.Registry().BuiltinToolNamespaces())
}

// markThreadMemoryPollutedOnToolOutput mirrors Rust's `handle_any_tool`
// external-context check: a successful tool output that declares external
// context marks the thread polluted when `memories.disable_on_external_context`
// is enabled.
func (r *RuntimeRouter) markThreadMemoryPollutedOnToolOutput(ctx context.Context, threadID string, invocation *tool.Invocation) {
	_ = invocation
	r.markThreadMemoryPollutedIfExternalContextDisabled(ctx, threadID)
}

// markThreadMemoryPollutedIfExternalContextDisabled applies the
// memories.disable_on_external_context gate and marks the thread's memory mode
// polluted. Both the tool-output marker and the standalone-item rule (#39791)
// funnel through it.
func (r *RuntimeRouter) markThreadMemoryPollutedIfExternalContextDisabled(ctx context.Context, threadID string) {
	if r == nil || r.services.StateRuntime == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	cfg := r.effectiveMCPConfigForThread(threadID)
	if cfg == nil || !cfg.Memories().DisableOnExternalContext {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, _ = r.services.StateRuntime.MarkThreadMemoryModePolluted(ctx, threadID)
}

func (r *RuntimeRouter) executedToolCallRecorder(threadID string) *turn.ExecutedToolCallRecorder {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	r.executedToolCallsMu.Lock()
	if r.executedToolCalls == nil {
		r.executedToolCalls = map[string]*turn.ExecutedToolCallRecorder{}
	}
	recorder := r.executedToolCalls[threadID]
	r.executedToolCallsMu.Unlock()
	if recorder != nil {
		recorder.SetToolMetadataMetrics(r.services.TurnMetrics)
		return recorder
	}
	recorder = turn.NewExecutedToolCallRecorder()
	recorder.SetToolMetadataMetrics(r.services.TurnMetrics)
	r.executedToolCallsMu.Lock()
	if existing := r.executedToolCalls[threadID]; existing != nil {
		recorder = existing
	} else {
		r.executedToolCalls[threadID] = recorder
	}
	r.executedToolCallsMu.Unlock()
	recorder.SetToolMetadataMetrics(r.services.TurnMetrics)
	return recorder
}

func (r *RuntimeRouter) deleteExecutedToolCallRecorder(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	r.executedToolCallsMu.Lock()
	delete(r.executedToolCalls, threadID)
	r.executedToolCallsMu.Unlock()
}

func (r *RuntimeRouter) codeModeRuntimeForThread(threadID string) *tool.CodeModeRuntime {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		threadID = "__default__"
	}
	r.codeModeRuntimesMu.Lock()
	defer r.codeModeRuntimesMu.Unlock()
	if r.codeModeRuntimes == nil {
		r.codeModeRuntimes = map[string]*tool.CodeModeRuntime{}
	}
	runtime := r.codeModeRuntimes[threadID]
	if runtime == nil {
		runtime = tool.NewCodeModeRuntime(r.services.CodeModeProvider, r.services.DisableCodeModeFallback)
		// Rust #45535: the code-mode child calls are the other half of the exact
		// call-ID evidence tool events are classified with.
		runtime.SetCallObserver(func(observation tool.CodeModeCallObservation) {
			r.observeCodeModeCall(threadID, observation)
		})
		r.codeModeRuntimes[threadID] = runtime
	}
	return runtime
}

func (r *RuntimeRouter) deleteCodeModeRuntime(threadID string) error {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	r.codeModeRuntimesMu.Lock()
	runtime := r.codeModeRuntimes[threadID]
	delete(r.codeModeRuntimes, threadID)
	r.codeModeRuntimesMu.Unlock()
	if runtime != nil {
		return runtime.Close()
	}
	return nil
}

func (r *RuntimeRouter) codeModeInterruptEnabledForThread(threadID string) bool {
	if r == nil || r.services.Config == nil {
		return false
	}
	readParams := &config.ConfigReadParams{}
	cwd := ""
	if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), false, false); err == nil && record != nil {
		cwd = record.Metadata.CWD
	}
	if cwd != "" {
		readParams.CWD = &cwd
	}
	read, err := r.services.Config.Read(readParams)
	if err != nil || read == nil {
		return false
	}
	return features.Enabled(config.NewConfigFromRead(read).FeatureSettings(), "code_mode_interrupt")
}

func (r *RuntimeRouter) closeCodeModeRuntimes() error {
	if r == nil {
		return nil
	}
	r.codeModeRuntimesMu.Lock()
	runtimes := r.codeModeRuntimes
	r.codeModeRuntimes = map[string]*tool.CodeModeRuntime{}
	r.codeModeRuntimesMu.Unlock()
	var closeErr error
	for _, runtime := range runtimes {
		if runtime != nil {
			if err := runtime.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
	}
	return closeErr
}

func (r *RuntimeRouter) toolRouterForTurn(cwd string, params *turn.TurnStartParams, turnID string) (*tool.Router, error) {
	return r.toolRouterForTurnContext(context.Background(), cwd, params, turnID)
}

func (r *RuntimeRouter) toolRouterForTurnContext(ctx context.Context, cwd string, params *turn.TurnStartParams, turnID string) (*tool.Router, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	threadID := ""
	if params != nil {
		threadID = strings.TrimSpace(params.ThreadID)
	}
	allowedTools := r.threadAllowedToolsForThread(threadID)
	// Rust #67966: an explicitly isolated session never reads the workspace or
	// starts configured servers; only the host-supplied tools stay visible.
	isolatedSession := r.threadIsIsolatedByID(threadID)
	if isolatedSession {
		allowedTools = isolatedDynamicToolsAllowlist(allowedTools, params)
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		return nil, err
	}
	turnModelInfo := (*model.ModelInfo)(nil)
	originator := ""
	turnModelID := ""
	if params != nil {
		originator = params.Originator
		turnModelID = firstNonEmpty(strings.TrimSpace(params.Model), stringConfigValue(cfg, "model"))
		turnModelInfo = r.modelInfoForRuntimeWithConfigAndOriginator(turnModelID, cfg, originator)
	}
	r.refreshCloudPluginCatalogForTurn(ctx, cfg, threadID, turnID)
	// Rust #65343: start the executor-owned MCP read alongside the host MCP
	// projection so the two remote reads overlap. The projection arms the read's
	// timeout when it finishes, and the runtime build joins the read before
	// projecting the discovered servers.
	if threadID != "" {
		r.startExecutorMCPDiscovery(ctx, threadID, params, r.threads.capabilityDiscoveryV2Cache(threadID))
	}
	stepCapabilities := newRuntimeStepCapabilitySnapshotContext(ctx, r, threadID, params)
	if threadID != "" && strings.TrimSpace(turnID) != "" {
		r.threads.UpdateTurn(threadID, strings.TrimSpace(turnID), func(active *activeRuntimeTurn) {
			active.StepCapabilities = stepCapabilities
		})
	}
	// Rust restores a resumed thread's conversation window from its compacted
	// rollout item before the turn reports any window metadata
	// (`restore_auto_compact_window`).
	r.restoreConversationWindow(threadID)
	enableCurrentTimeTool := false
	enableSleepTool := false
	var clockProvider tool.ClockProvider
	webSearchOptions, err := r.webSearchOptionsForTurn(cfg, params)
	if err != nil {
		return nil, err
	}
	imageGenerationOptions, err := r.imageGenerationOptionsForTurn(cfg, params)
	if err != nil {
		return nil, err
	}
	viewImageOptions := r.viewImageOptionsForTurn(cfg, params, cwd, threadID, strings.TrimSpace(turnID))
	requestUserInputModes := requestUserInputAvailableModesForTurn(cfg)
	requestUserInputDefaultMode := requestUserInputDefaultModeEnabled(cfg)
	waitForEnvironmentEnabled := cfg != nil && features.Enabled(cfg.FeatureSettings(), "deferred_executor")
	disableUpdatePlan := cfg != nil && !cfg.UpdatePlanEnabled()
	disableGetContextRemaining := cfg != nil && !features.Enabled(cfg.FeatureSettings(), "token_budget")
	disableWaitAgent := cfg != nil && !cfg.WaitAgentEnabled()
	mcpService := r.mcpServiceForThread(threadID, cfg)
	requiredMCPServers := r.requiredMCPServersForTurn(threadID, cfg, params)
	requiredPlugins := r.requiredPluginsForTurn(threadID, cfg, params)
	if isolatedSession {
		requiredMCPServers = nil
		requiredPlugins = nil
	}
	candidates, mcpTools, mcpConnectors, _, err := r.prepareTurnToolInputs(ctx, threadID, cfg, mcpService, requiredMCPServers, requiredPlugins)
	if err != nil {
		return nil, err
	}
	if isolatedSession {
		// Rust #67966/#67973: the model sees exactly the dynamic tools the host sent.
		candidates, mcpTools, mcpConnectors = nil, nil, nil
	}
	permissionProfile, err := turnSandboxPermissionProfile(cfg, cwd, params)
	if err != nil {
		return nil, err
	}
	managedNetwork, err := r.managedNetworkForTurnWithPlatform(threadID, cwd, cfg, r.managedNetworkPlatformForTurn(params), turnConfigOverrides(params))
	if err != nil {
		return nil, err
	}
	// Rust #41243: the sleep_tool feature gates clock.sleep registration via a
	// model_driven / always_on mode, and the current-time tool is registered for
	// a model that declares the clock capability even without the feature flag.
	// Rust effective_tool_mode (core/src/tools/mod.rs): the model/feature
	// resolved mode decides the tool surface. Only CodeModeOnly matters for the
	// MCP resource helpers (#50546), and it never falls back to direct.
	turnToolMode := ""
	if turnModelInfo != nil {
		var featureSettings map[string]bool
		if cfg != nil {
			featureSettings = cfg.FeatureSettings()
		}
		turnToolMode = model.ResolveToolMode(turnModelInfo.ToolMode, featureSettings)
	}
	modelHasClock := false
	if turnModelInfo != nil {
		for _, supported := range turnModelInfo.ExperimentalSupportedTools {
			if supported == "clock" {
				modelHasClock = true
				break
			}
		}
	}
	if cfg != nil {
		enableCurrentTimeTool, enableSleepTool = decideClockToolEnablement(cfg, params, modelHasClock)
		if enableCurrentTimeTool {
			if reminder := cfg.CurrentTimeReminder(); reminder != nil && reminder.ClockSource == config.CurrentTimeSourceExternal {
				// Rust #61382: external clocks come from the host provider.
				if provider, providerErr := r.resolveTimeProviderForConfig(cfg); providerErr == nil {
					clockProvider = hostClockProvider{provider: provider}
				} else {
					clockProvider = unavailableClockProvider{err: providerErr}
				}
			}
		}
	}
	var trustedPluginRoots plugin.TrustedPluginRoots
	if r.services.Plugins != nil && r.services.Config != nil {
		installed := r.services.Plugins.Installed(&plugin.PluginInstalledParams{})
		pluginIDs := make([]string, 0, len(installed.Plugins))
		for _, summary := range installed.Plugins {
			if summary.Enabled && summary.Installed && strings.TrimSpace(summary.ID) != "" {
				pluginIDs = append(pluginIDs, summary.ID)
			}
		}
		trustedPluginRoots = plugin.NewTrustedPluginRoots(r.services.Config.CodexHome(), pluginIDs)
	}
	executorSandboxContexts, err := r.executorSkillSandboxContextsForTurn(cfg, cwd, threadID, turnID, params)
	if err != nil {
		return nil, err
	}
	executorSkillProviders := r.executorSkillProviderForThreadSnapshotWithSandbox(threadID, stepCapabilities, executorSandboxContexts)
	if r != nil && r.services.ToolRouter != nil && viewImageOptions != nil {
		if err := r.services.ToolRouter.RegisterIfAbsent(tool.NewViewImageHandler(*viewImageOptions)); err != nil {
			return nil, err
		}
	}
	// Rust resolves an unset model to the catalog default before reading model
	// metadata (core/src/session/mod.rs:638 get_default_model), so the turn
	// always consults a catalog entry instead of assuming a tool surface.
	catalogModelInfo := turnModelInfo
	if catalogModelInfo == nil {
		manager := r.modelsManagerForConfig(cfg)
		if manager == nil {
			manager = model.NewBundledModelsManager()
		}
		if defaultID := strings.TrimSpace(manager.GetDefaultModel("", true, model.RefreshOffline)); defaultID != "" {
			catalogModelInfo = r.modelInfoForRuntimeWithConfigAndOriginator(defaultID, cfg, originator)
		}
	}
	goalToolExposure := tool.ExposureModelVisible
	if goalToolsDeferredForTurn(cfg, catalogModelInfo, params, allowedTools) {
		goalToolExposure = tool.ExposureDeferredModelOnly
	}
	goalToolExecutors := r.goalToolExecutorsForTurnWithExposure(cfg, threadID, strings.TrimSpace(turnID), goalToolExposure)
	catalogEnablesApplyPatch := catalogModelInfo != nil && strings.TrimSpace(catalogModelInfo.ApplyPatchToolType) != ""
	if !isolatedSession && allowedTools == nil && catalogEnablesApplyPatch && r != nil && r.services.ToolRouter != nil && turnToolMode != model.ToolModeCodeModeOnly && turn.SupportsLegacyShellCommand(selectedEnvironmentIDs(params)) && executorSkillProviders == nil && r.services.CloudSkills == nil && !requestUserInputDefaultMode && !waitForEnvironmentEnabled && !enableCurrentTimeTool && !enableSleepTool && !disableUpdatePlan && !disableWaitAgent && webSearchOptions == nil && imageGenerationOptions == nil && len(goalToolExecutors) == 0 && (params == nil || len(params.DynamicTools) == 0) && len(candidates) == 0 && len(mcpTools) == 0 && (params == nil || params.DirectOnlyToolNamespaces == nil) {
		return r.services.ToolRouter, nil
	}
	options := turn.DefaultToolRegistryOptions(cwd)
	options.AllowedTools = allowedTools
	options.CodexVersion = appServerVersion()
	options.ToolMode = turnToolMode
	if turnModelInfo != nil {
		// Rust #68032: skill tool deferral and description length follow the
		// active model catalog, independently of the skill catalog layout.
		options.SupportsSearchTool = turnModelInfo.SupportsSearchTool
		options.DeferSkillTools = turnModelInfo.DeferSkillTools
		options.ShortSkillToolDescriptions = turnModelInfo.ShortSkillToolDescriptions
		// Rust #68048: a model that defers environment context sees environment
		// IDs in the prompt and looks up details through environment_info.
		if turnModelInfo.DeferEnvironmentContext && (cfg == nil || cfg.IncludeEnvironmentContext()) {
			options.DeferEnvironmentContext = true
			var environmentNetworkRequirements *config.NetworkRequirements
			if cfg != nil && cfg.Requirements != nil {
				environmentNetworkRequirements = cfg.Requirements.Network
			}
			options.EnvironmentInfo = func(environmentID string) (map[string]any, bool) {
				section := r.environmentWorldStateSectionForTurn(ctx, params, nil, "", "", false, false, true, sandbox.FileSystemContextFull, environmentNetworkRequirements)
				for registered, environment := range section.Environments {
					displayID := environmentDisplayName(registered, environment)
					if displayID != environmentID && registered != environmentID {
						continue
					}
					info := map[string]any{
						"id":     displayID,
						"status": environmentStatusForModel(environment.Status),
						"cwd":    environment.CWD,
					}
					if environment.Shell != "" {
						info["shell"] = environment.Shell
					}
					if environment.Error != "" {
						info["error"] = environment.Error
					}
					if environment.NetworkAccess != "" {
						info["network"] = map[string]any{"access": environment.NetworkAccess}
					}
					return info, true
				}
				return nil, false
			}
		}
	}
	options.SafeImageDecoder = cfg != nil && features.Enabled(cfg.FeatureSettings(), "safe_image_decoder")
	// The model catalog decides whether apply_patch is advertised (Rust
	// core/src/tools/spec_plan.rs:1483
	// `context.model_info.apply_patch_tool_type.is_some()`). The registry
	// default must not re-enable the tool for a model that does not declare it.
	options.EnableApplyPatch = catalogEnablesApplyPatch
	// Rust #46010: the host-owned apps result metadata is exposed only when the
	// session analytics client is enabled; that state gates the MCP executor's
	// capture, and the dispatcher's recorder decides whether it is kept.
	options.AnalyticsEnabled = r.analyticsEnabledOptionForThread(threadID)
	if table, ok := cfg.Values["shell_environment_policy"].(map[string]any); ok {
		options.Shell.ShellEnvironmentPolicy = cloneShellEnvironmentPolicy(table)
	}
	// Rust keeps one shell snapshot per session and replays it in front of every
	// login-shell launch (Feature::ShellSnapshot).
	if options.Shell != nil {
		options.Shell.SnapshotProvider = r.shellSnapshotProviderForTurn(threadID, cfg)
		if cfg != nil {
			options.Shell.ShellSnapshotMode = turn.ShellSnapshotTelemetryMode(cfg.FeatureSettings())
		}
	}
	// Rust UnifiedExecProcessManager::new(config.background_terminal_max_timeout):
	// the configured background-terminal timeout caps unified-exec yields.
	if r.services.UnifiedExec != nil {
		r.services.UnifiedExec.SetMaxEmptyPollYieldTime(cfg.BackgroundTerminalMaxTimeoutMS())
	}
	options.UnifiedExec = r.services.UnifiedExec
	if r.services.CodeModeProvider != nil {
		options.CodeModeProvider = r.services.CodeModeProvider
	}
	options.CodeModeRuntime = r.codeModeRuntimeForThread(threadID)
	if r.services.Plugins != nil && r.services.Config != nil {
		options.PluginMetricsResolver = func(command []string, commandCWD string) *plugin.ResolvedPluginMetricsOperation {
			return trustedPluginRoots.ResolveMetricsOperation(command, commandCWD)
		}
		options.PluginMeasurementTracker = func(ctx context.Context, batch plugin.PluginMeasurementBatch) {
			r.emitPluginMeasurements(ctx, threadID, strings.TrimSpace(turnID), strings.TrimSpace(originator), batch)
		}
	}
	if cfg != nil {
		options.CodeModeDefaultExecYieldTime = cfg.CodeModeDefaultExecYieldTime()
		options.CodeModeShowCellOverhead = cfg.CodeModeExperimentalShowCellOverhead()
		options.ExcludedToolNamespaces = cfg.CodeModeExcludedToolNamespaces()
		options.CodeModeOnlyStrictThirdPartyTools = cfg.CodeModeOnlyStrictThirdPartyTools()
		options.CodeModeToolInputSchemaMaxBytes = cfg.CodeModeToolInputSchemaMaxBytes()
		options.CodeModeSchemaComposition = features.Enabled(cfg.FeatureSettings(), "code_mode_schema_composition")
		options.CodeModeAllToolsSchema = codeModeAllToolsSchemaEnabled(cfg, turnModelInfo)
	}
	options.DirectOnlyToolNamespaces = directOnlyToolNamespacesForTurn(cfg, params)
	options.DisableCodeModeFallback = r.services.DisableCodeModeFallback
	options.EnableUnifiedExec = cfg != nil && features.Enabled(cfg.FeatureSettings(), "unified_exec")
	options.OmitToolSearchSources = cfg != nil && features.Enabled(cfg.FeatureSettings(), "deferred_tool_world_state")
	requestUserInputEnabled := cfg == nil || cfg.ExperimentalRequestUserInputEnabled()
	options.DisableRequestUserInput = !requestUserInputEnabled
	options.EnableWaitForEnvironment = waitForEnvironmentEnabled
	options.EnvironmentWaiter = appServerEnvironmentWaiter{manager: r.services.Environment}
	options.SelectedEnvironmentIDs = selectedEnvironmentIDs(params)
	options.WaitForEnvironmentToolConfig = r.services.WaitForEnvironmentToolConfig
	// Rust #45124: the free-form async user message tool is available to root
	// agents when the model catalog advertises it or the
	// send_message_to_user_async feature is enabled; subagents never get it.
	freeformAsyncRootAgent := !r.turnThreadIsSubagent(threadID)
	freeformAsyncFeature := cfg != nil && features.Enabled(cfg.FeatureSettings(), "send_message_to_user_async")
	var catalogTools []string
	if turnModelInfo != nil {
		catalogTools = turnModelInfo.ExperimentalSupportedTools
		if turnModelInfo.ModelMessages != nil {
			options.ModelConfirmationPolicies = turnModelInfo.ModelMessages.ConfirmationPolicies
			if tools := turnModelInfo.ModelMessages.Tools; tools != nil {
				if tools.SendMessageToUserAsync != nil {
					options.SendMessageToUserAsyncDescription = tools.SendMessageToUserAsync.Description
					options.SendMessageToUserAsyncParameters = tools.SendMessageToUserAsync.Parameters
				}
				options.FunctionDescriptionPrefixes = tools.FunctionsNamespaceFunctionsDescriptionPrefixes
				options.ModelToolMessages = tools
				options.IndirectDescriptionPrefixes = indirectDescriptionPrefixesFromModel(tools.IndirectDescriptionPrefixes)
			}
			// Rust #47773: request_user_input_async uses the same catalog
			// entry's description and parameters override.
			options.RequestUserInputAsyncDescription = turnModelInfo.ModelMessages.RequestUserInputAsyncDescription()
			options.RequestUserInputAsyncParameters = turnModelInfo.ModelMessages.RequestUserInputAsyncParametersOverride()
			// Rust #47677: the built-in MCP resource helpers take the catalog's
			// `mcp_resources` entries.
			options.MCPResourceMessages = turnModelInfo.ModelMessages.MCPResources()
			options.CodeModeMessages = turnModelInfo.ModelMessages.CodeMode()
			// Rust #56313: the context-window control tools take the catalog
			// context_management entries.
			options.ContextManagementMessages = turnModelInfo.ModelMessages.ContextManagementTools()
		}
	}
	if requestUserInputAsyncAvailable(freeformAsyncRootAgent, requestUserInputEnabled, catalogTools) {
		options.ExperimentalSupportedTools = append(options.ExperimentalSupportedTools, tool.DefaultRequestUserInputAsyncToolName)
	}
	if freeformAsyncToolAvailable(freeformAsyncRootAgent, catalogTools, freeformAsyncFeature, cfg != nil && cfg.SendMessageToUserAsyncSubagents()) {
		options.ExperimentalSupportedTools = append(options.ExperimentalSupportedTools, tool.DefaultSendMessageToUserAsyncToolName)
	}
	// Rust omits the confirmation-policies request metadata for Guardian review
	// sessions (is_basic_session_source), so the actor tools are the main model's.
	options.SuppressActorConfirmationPolicies = r.guardianReviewTurn(threadID, params)
	if options.Shell != nil && cfg != nil {
		options.Shell.Validation.AdditionalPermissionsAllowed = features.Enabled(cfg.FeatureSettings(), "exec_permission_approvals")
		if policy := strings.TrimSpace(stringConfigValue(cfg, "approval_policy")); policy != "" {
			options.Shell.Validation.ApprovalPolicy = sandbox.AskForApproval(policy)
		}
	}
	if options.Shell != nil && permissionProfile != nil && permissionProfile.Profile != nil {
		options.Shell.Validation.PermissionProfileID = strings.TrimSpace(permissionProfile.ID)
		options.Shell.Validation.PermissionProfile = permissionProfile.Profile
		options.Shell.Validation.WorkspaceRoots = turnEnvironmentWorkspaceRoots(params, cwd)
	}
	if options.ApplyPatch != nil && permissionProfile != nil && permissionProfile.Profile != nil {
		options.ApplyPatch.PermissionProfile = permissionProfile.Profile
		options.ApplyPatch.SandboxPolicy = nil
	}
	if options.ApplyPatch != nil {
		options.ApplyPatch.IncludeEnvironmentID = multiEnvironmentTurn(params)
	}
	approvalPolicy := turnApprovalPolicyForTurn(cfg, params)
	if options.Shell != nil {
		if managedNetwork != nil {
			options.Shell.ManagedNetworkResolver = func(environmentID string, remote bool) (*tool.ManagedNetworkResolution, error) {
				if remote {
					proxyConfig := managedNetwork.RemoteConfigSnapshot()
					credentialMasking := cfg != nil && features.Enabled(cfg.FeatureSettings(), "credential_masking")
					remoteConfig, err := execserver.RemoteNetworkProxyConfigFromProxyConfigWithCredentialMasking(proxyConfig, credentialMasking)
					if err != nil {
						return nil, err
					}
					metadata := r.networkProxyAuditMetadataForThread(threadID, network.ProxyPolicyRequest{EnvironmentID: environmentID})
					timeout := 15 * time.Minute
					timeoutMS := uint64(timeout / time.Millisecond)
					launch := &execserver.RemoteNetworkProxyLaunchConfig{
						Proxy: remoteConfig,
						AuditMetadata: execserver.RemoteNetworkProxyAuditMetadata{
							ConversationID: metadata.ConversationID,
							AppVersion:     metadata.AppVersion,
							UserAccountID:  metadata.UserAccountID,
							AuthMode:       metadata.AuthMode,
							Originator:     metadata.Originator,
							UserEmail:      metadata.UserEmail,
							TerminalType:   metadata.TerminalType,
							Model:          metadata.Model,
							Slug:           metadata.Slug,
						},
						EnvironmentID:           stringPtrIfNotEmpty(environmentID),
						PolicyDecisionTimeoutMS: &timeoutMS,
					}
					return &tool.ManagedNetworkResolution{
						RemoteNetworkProxy: launch,
						NetworkPolicyDecider: network.ProxyPolicyDeciderFunc(func(ctx context.Context, request network.ProxyPolicyRequest) network.ProxyDecision {
							return r.networkApproval.decideForThread(ctx, threadID, request)
						}),
						NetworkPolicyDecisionTimeout: timeout,
					}, nil
				}
				env, sandboxContext, err := managedNetwork.PrepareForEnvironment(environmentID)
				if err != nil {
					return nil, err
				}
				return &tool.ManagedNetworkResolution{
					Env:                          env,
					ManagedNetwork:               &sandboxContext,
					RestoreUnbrokeredEnvironment: managedNetwork.RestoreUnbrokeredEnvironment,
				}, nil
			}
		}
		if cfg != nil {
			options.Shell.MaxOutputTokens = cfg.ToolOutputTokenLimit()
			options.Shell.Validation.AllowLoginShell = cfg.AllowLoginShell()
			// Rust #42716: the trusted CODEX_HOME symlink opt-out is resolved
			// from the host's user config and applies to both shell and patch
			// writes in the local environment.
			options.Shell.Validation.AllowedSymlinkedCodexHome = r.allowedSymlinkedCodexHome
			if options.ApplyPatch != nil {
				options.ApplyPatch.AllowedSymlinkedCodexHome = r.allowedSymlinkedCodexHome
			}
			allowTTY := features.Enabled(cfg.FeatureSettings(), "unified_exec_tty")
			options.Shell.AllowTTY = &allowTTY
			options.Shell.Validation.WindowsSandboxLevel = windowsSandboxLevelForConfig(cfg)
		}
		if cfg != nil {
			// Rust #65434: the environment selectors stay on the schema and their
			// wording follows `per_environment_context`, which the effective config
			// has to be read here for.
			options.PerEnvironmentContext = features.Enabled(cfg.FeatureSettings(), "per_environment_context")
			description := r.executorEnvironmentIDDescription(cfg, params)
			options.EnvironmentIDDescription = &description
			// Rust #54741 installs the file-copy extension only when the
			// default-off `multi_env_copy_file` feature is enabled; the effective
			// config has to be read here or the flag stays unreachable from the
			// app server.
			options.EnableMultiEnvCopyFile = features.Enabled(cfg.FeatureSettings(), "multi_env_copy_file")
		}
		if guardianTurnStart(params) {
			options.Shell.Validation.WindowsSandboxProxySettingsMode = execserver.WindowsSandboxProxySettingsPreserve
		}
		options.Shell.UnifiedExecEvents = r.runtimeUnifiedExecEventSink(threadID, strings.TrimSpace(turnID))
		options.Shell.WarningSink = func(message string) {
			if strings.TrimSpace(message) == "" {
				return
			}
			r.notify(NotificationWarning, &WarningNotification{
				ThreadID: stringPtrIfNotEmpty(threadID),
				Message:  message,
			})
		}
		// Rust #45505 traces each exec_command call; the executor opens the
		// `unified_exec.exec_command` span itself so a call that runs outside the
		// manager is traced too.
		options.Shell.UnifiedExecSpans = r.runtimeUnifiedExecSpanSink()
		// Rust #45445: a command's analytics attribution is the resolved model and
		// reasoning effort of the step that invoked it, read when the command
		// starts.
		options.Shell.ModelContext = func() (string, string) {
			context := r.modelInvocationContextForTurn(threadID, strings.TrimSpace(turnID))
			return context.ModelSlug, context.ReasoningEffort
		}
		options.Shell.UnifiedExecEnvironments = r.unifiedExecEnvironmentsForTurn(params)
		hasPowerShell := r.turnEnvironmentHasPowerShell(params)
		options.Shell.HasPowerShell = &hasPowerShell
		// Rust #20647: apply_patch and request_permissions execute on the
		// selected turn environment's filesystem, so the same host-resolved
		// environments the shell family dials back that filesystem for them.
		options.EnvironmentFileSystems = tool.NewUnifiedExecEnvironmentFileSystems(options.Shell.UnifiedExecEnvironments, cwd)
		options.Shell.Validation.ApprovalPolicy = approvalPolicy
		options.Shell.Validation.PathConvention = tool.PathConventionForPath(cwd)
		// Rust #49467: executor-reported PATH directories are restored inside
		// POSIX login shells only when the `login_shell_package_path` feature is
		// enabled for this turn.
		options.Shell.Validation.LoginShellPackagePath = features.Enabled(cfg.FeatureSettings(), "login_shell_package_path")
		options.Shell.GrantedPermissions = func(callTurnID, callEnvironmentID string) *sandbox.AdditionalPermissionProfile {
			return r.grantedPermissionsForEnvironment(threadID, firstNonEmpty(callTurnID, turnID), callEnvironmentID)
		}
		modelID := strings.TrimSpace(params.Model)
		if modelID == "" {
			modelID = stringConfigValue(cfg, "model")
		}
		// Rust evaluates every shell command against the session exec policy
		// (user rules merged with the managed requirements) before the first
		// attempt, so the approval request can carry the reusable amendment.
		ignoreAllowPrefixRules := r.modelIgnoresAllowPrefixRules(cfg, modelID)
		options.Shell.Validation.ExecPolicy = r.execPolicyForThread(threadID)
		options.Shell.Validation.IgnorePrefixRules = ignoreAllowPrefixRules
		if r.serverRequestSinkConfigured() {
			options.Shell.Approval = r.shellApprovalForTurn(threadID, strings.TrimSpace(turnID), ignoreAllowPrefixRules)
			options.Shell.OnLaunch = func(invocation *tool.Invocation) {
				if invocation != nil {
					r.handoffCommandApprovalItem(threadID, strings.TrimSpace(turnID), invocation.CallID)
				}
			}
			// The shell executor reports the decisions it never had to ask for
			// (Rust's tool_decision(Approved, Config) for a skipped requirement).
			options.Shell.DecisionSink = r.sessionTelemetryForThread(threadID)
		}
	}
	if options.ApplyPatch != nil && r.serverRequestSinkConfigured() && applyPatchApprovalRequiredForTurn(approvalPolicy) {
		if !r.fileChangeApprovalForSession(threadID) {
			options.ApplyPatch.Approval = r.applyPatchApprovalForTurn(threadID, strings.TrimSpace(turnID))
		}
	}
	if options.ApplyPatch != nil {
		// Patches the policy approves without a prompt report the same
		// config-approved decision the shell executor reports.
		options.ApplyPatch.DecisionSink = r.sessionTelemetryForThread(threadID)
		options.ApplyPatch.GrantedPermissions = func(callTurnID, callEnvironmentID string) *sandbox.AdditionalPermissionProfile {
			return r.grantedPermissionsForEnvironment(threadID, firstNonEmpty(callTurnID, turnID), callEnvironmentID)
		}
	}
	options.EnableMCP = len(mcpTools) > 0
	options.MCPService = mcpService
	orchestratorSkillsEnabled := cfg == nil || cfg.OrchestratorSkillsEnabled()
	options.OrchestratorSkillsEnabled = &orchestratorSkillsEnabled
	hostSkillsRead, pathlessHostSkills := r.hostSkillReadFlags(cfg, turnModelInfo)
	if !isolatedSession && hostSkillsRead {
		hostSkillEntries, _, hostSkillErr := r.hostSkillEntriesForToolPlan(ctx, threadID, cfg, params)
		if hostSkillErr != nil {
			return nil, hostSkillErr
		}
		if hosted := r.hostSkillProviderForEntries(threadID, hostSkillEntries, cfg, params); hosted != nil {
			if executorSkillProviders == nil {
				executorSkillProviders = skillprovider.NewRegistry(skillprovider.Source{Kind: skillprovider.SourceHost, Label: "host", Provider: hosted})
			} else {
				executorSkillProviders.Add(skillprovider.Source{Kind: skillprovider.SourceHost, Label: "host", Provider: hosted})
			}
		}
	}
	options.SkillProviders = executorSkillProviders
	options.CloudSkillProvider = r.services.CloudSkills
	options.DiscoveryV2Skills = stepCapabilities != nil && stepCapabilities.executorCapabilityDiscoveryV2Enabled()
	options.HostSkillsRead = hostSkillsRead
	options.PathlessHostSkills = pathlessHostSkills
	// Rust #59295: skills tools report outcome counters through the step's
	// session telemetry, so a model switch keeps the current model metadata.
	options.SkillMetrics = r.services.TurnMetrics
	// Rust #70558: bind the step's skill tools to the originating turn's
	// shared SkillTurnMetrics before the step can be retained by Code Mode.
	options.SkillInvocationSink = r.skillInvocationSinkForTurn(
		threadID,
		strings.TrimSpace(turnID),
		turnModelID,
		originator,
		appReasoningEffortForTurn(cfg, params),
	)
	options.MCPTools = mcpTools
	options.MCPConnectors = mcpConnectors
	// Rust #46035: the tool exposure policy combines a Codex Apps connector's
	// omit_tools_from with its server's, using the effective [apps] config.
	if cfg != nil {
		options.AppsConfigValues = cfg.Values
		options.PluginsConfigValues = cfg.Values
	}
	// Rust mcp_tool_call.rs maybe_request_mcp_tool_approval: gate custom MCP
	// tool calls on their configured approval mode.
	options.MCPToolApproval = r.newAppserverMCPToolApprovalOptions(cfg, mcpService, threadID, turnID, approvalPolicy)
	// Rust maybe_request_codex_apps_auth_elicitation: enable the Codex Apps
	// connector URL elicitation flow when the feature is on and the approval
	// policy allows agent-initiated MCP elicitations.
	if options.EnableMCP && cfg != nil && features.Enabled(cfg.FeatureSettings(), "auth_elicitation") &&
		r.mcpElicitationsAllowedForApproval(cfg, approvalPolicy, r.activeTurnParams(threadID)) {
		options.MCPAuthElicitation = r.mcpAuthElicitationOptions(mcpService)
	}
	if params != nil {
		options.Model = strings.TrimSpace(params.Model)
	}
	if runtimeToolsUseOpenAIFileUpload(mcpTools) {
		runtimeAuth := mcp.RuntimeAuthFromSnapshot(r.requireAccount().AuthSnapshot())
		if runtimeAuth != nil && cfg != nil {
			runtimeAuth = runtimeAuth.WithRuntimeProvider(runtimeauth.ProviderForHarness(r.services.Config.CodexHome(), cfg.Values, cfg.FeatureSettings(), cfg.ChatGPTBaseURL(), "codex-go"))
		}
		fileSystem := r.primaryTurnOpenAIFileSystem(params)
		if envFS, ok := fileSystem.(*environmentOpenAIFileSystem); ok &&
			permissionProfile != nil && permissionProfile.Profile != nil && permissionProfile.Profile.HasDenyReadEntries() {
			envFS.requiresSandbox = true
		}
		var grantedReadPaths []string
		if params != nil {
			grantedReadPaths = append(grantedReadPaths, params.RuntimeWorkspaceRoots...)
		}
		options.OpenAIFileRewriter = mcp.NewOpenAIFileRewriterWithOptions(mcp.OpenAIFileRewriterOptions{
			CWD:              primaryTurnEnvironmentCWD(params, cwd),
			Auth:             mcp.OpenAIFileAuthFromRuntimeAuth(runtimeAuth, cfg.ChatGPTBaseURL()),
			FileSystem:       fileSystem,
			HTTPClient:       r.httpClientForConfig(cfg),
			ReadPolicy:       openAIFileReadPolicy(fileSystem, permissionProfile),
			GrantedReadPaths: grantedReadPaths,
		})
	}
	options.EnableAgents = false
	// Hoisted so the #47540 post-tool check after router construction can see
	// the resolved V2 config and the thread source.
	var v2Config *config.MultiAgentV2Config
	var threadRecord *session.Record
	if cfg != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		agentsConfig, agentsErr := cfg.AgentsConfig(r.configBaseDirForAgents())
		if agentsErr != nil {
			return nil, agentsErr
		}
		// Rust load_agent_roles builds the catalog from the config layer stack
		// (declared `[agents.<name>]` roles plus `<config_folder>/agents`
		// discovery). Prefer that layered catalog when the layers define roles,
		// keeping the merged-table catalog as the fallback.
		if r.services.Config != nil {
			if layeredRoles, _ := r.services.Config.AgentRolesForCWD(cwd); len(layeredRoles) > 0 {
				agentsConfig.Roles = layeredRoles
			}
		}
		maxDepth := config.DefaultAgentMaxDepth
		if agentsConfig.MaxDepth != nil {
			maxDepth = *agentsConfig.MaxDepth
		}
		// Rust resolves the per-thread multi-agent version as
		// `multi_agent_version_for_model`: the MultiAgentV2 feature overrides
		// first, then the model's declared multi-agent version, then the stable
		// `multi_agent` (Collab) feature falls back to V1. `agents.enabled=false`
		// disables the whole surface regardless of model/features.
		threadRecord = nil
		if record, recordErr := r.threadRecord(session.ThreadID(threadID), true, false); recordErr == nil && record != nil {
			threadRecord = record
		}
		version := r.runtimeMultiAgentVersionForTurn(threadID, cfg, agentsConfig)
		// Rust resolves MultiAgentV2Config while building the turn context, not
		// only when the native tools are exposed: #53617 gates the tool surface
		// on `disable_native_tools` while the V2 runtime and its instructions
		// stay enabled for host-provided tools.
		if version.UsesV2Runtime() {
			resolved, configErr := cfg.MultiAgentV2Config(agentsConfig.MaxConcurrentThreadsPerSession)
			if configErr != nil {
				return nil, configErr
			}
			v2Config = resolved
		}
		if version != "" {
			// Rust hides the V1 collab tool surface entirely for a thread whose
			// next spawn depth would exceed max_depth ("Agent depth limit
			// reached. Solve the task yourself."). V2 ignores max_depth and
			// relies on concurrency.
			currentDepth := 0
			if threadRecord != nil {
				currentDepth = threadRecord.Metadata.AgentDepth
			}
			depthLimited := agent.ExceedsThreadSpawnDepthLimit(currentDepth+1, maxDepth)
			// Rust only exposes V2 collaboration tools to sub-agents whose
			// current model declares multi_agent_version v2
			// (collab_tools_enabled); root threads are always allowed. A V3
			// worker keeps its reporting tools unless the model disables
			// multi-agent support (#65076).
			subagentToolsEnabled := true
			v3SubagentToolsEnabled := true
			delegationAllowed := true
			if threadRecord != nil && (strings.TrimSpace(threadRecord.Metadata.AgentPath) != "" || threadRecord.Metadata.AgentDepth > 0) {
				subagentToolsEnabled = runtimeV2SubagentToolsEnabled(r, threadRecord, cfg)
				v3SubagentToolsEnabled = runtimeV3SubagentToolsEnabled(r, threadRecord, cfg)
				modelVersion, declared := runtimeSubagentModelVersion(r, threadRecord, cfg)
				delegationAllowed = declared && modelVersion.UsesV2Runtime()
			}
			disableNativeTools := v2Config != nil && v2Config.DisableNativeTools
			if runtimeCollabToolsEnabled(version, depthLimited, disableNativeTools, subagentToolsEnabled, v3SubagentToolsEnabled) {
				options.EnableAgents = true
			}
			// Rust #65076 checks a V3 worker's reporting tools after policy
			// filtering whenever native tools are enabled, even when the model
			// hides delegation. The registry needs the turn version and source
			// either way, so set them here rather than inside EnableAgents.
			nonRootAgent := r.turnThreadIsSubagent(threadID)
			// Rust #65076: V3 selects its own tool descriptions unless the
			// active catalog declares V3 and supplies an override.
			catalogVersion, _ := modelDeclaredMultiAgentVersion(turnModelInfo)
			configureMultiAgentToolOptions(options, version, disableNativeTools, nonRootAgent, catalogVersion, delegationAllowed)
		}
		if options.EnableAgents {
			// Rust #66478: an enabled model-catalog lookup exposes
			// `list_agent_models` so the model can discover spawn choices on
			// demand. V2 additionally requires
			// expose_spawn_agent_model_overrides, which the agent registry
			// applies when it decides to register the tool.
			if features.Enabled(cfg.FeatureSettings(), "model_catalog_lookup") {
				options.AgentModelListing = r.spawnAgentModelsListing(cfg, version)
			}
			// Rust #63376: `expose_spawn_agent_service_tier` gates the optional
			// `service_tier` spawn argument for V1 and V2 alike.
			spawnTierConfig := v2Config
			if spawnTierConfig == nil && cfg != nil {
				if resolved, configErr := cfg.MultiAgentV2Config(agentsConfig.MaxConcurrentThreadsPerSession); configErr == nil {
					spawnTierConfig = resolved
				}
			}
			options.AgentExposeSpawnServiceTier = spawnTierConfig != nil && spawnTierConfig.ExposeSpawnAgentServiceTier
			maxThreads := agentsConfig.MaxConcurrentThreadsPerSession
			defaults := agent.SpawnDefaults{Model: agentsConfig.DefaultSubagentModel, ReasoningEffort: agentsConfig.DefaultSubagentReasoningEffort}
			if version.UsesV2Runtime() {
				if v2Config == nil {
					return nil, fmt.Errorf("multi-agent v2 config is unresolved for turn %s", turnID)
				}
				maxThreads = v2Config.MaxConcurrentThreadsPerSession
				options.AgentNamespace = v2Config.ToolNamespace
				options.AgentUsageHintText = v2Config.UsageHintText
				options.AgentWaitMin = v2Config.MinWaitTimeout
				options.AgentWaitMax = v2Config.MaxWaitTimeout
				options.AgentWaitDefault = v2Config.DefaultWaitTimeout
				options.AgentWaitConfigured = true
				options.AgentHideSpawnMetadata = v2Config.HideSpawnAgentMetadata
				options.AgentExposeSpawnModelOverrides = v2Config.ExposeSpawnAgentModelOverrides
				// Rust #46505: the active model's catalog supplies per-tool
				// Multi-Agent V2 description and parameter overrides.
				if turnModelInfo != nil {
					options.AgentToolOverrides = turn.MultiAgentToolOverridesFromCatalog(turnModelInfo.ModelMessages)
				}
				// The store lets a mid-turn model change replace the overrides
				// before the next sampling step, including a model the turn could
				// not resolve at admission.
				store := agent.NewMultiAgentToolOverrideStore(options.AgentToolOverrides)
				options.AgentToolOverrideStore = store
				if threadID != "" && strings.TrimSpace(turnID) != "" {
					trimmedTurnID := strings.TrimSpace(turnID)
					r.threads.UpdateTurn(threadID, trimmedTurnID, func(active *activeRuntimeTurn) {
						active.MultiAgentOverrides = store
					})
				}
				// Rust #61854: model metadata may override the runtime's
				// non_code_mode_only setting; otherwise V2 collaboration tools are
				// directly visible instead of deferred behind tool search.
				if turn.MultiAgentToolsInCodeMode(turnModelInfo, v2Config.NonCodeModeOnly) {
					options.AgentExposure = tool.ExposureModelVisible
				} else {
					options.AgentExposure = tool.ExposureDirectModelOnly
				}
				options.DisableWaitAgent = options.DisableWaitAgent || !v2Config.WaitAgentEnabled
				options.DisableDirectMessage = options.DisableDirectMessage || v2Config.DisableDirectMessage
				defaults.DeveloperInstructions = v2Config.SubagentDeveloperInstructions
			}
			options.AgentGuardianNativeMultiAgentReview = guardianNativeMultiAgentHistoryEnabled(cfg)
			options.AgentWakeOnAgentMessages = features.Enabled(cfg.FeatureSettings(), "wake_on_agent_messages")
			// Rust's spawn/send-input tools copy the initiating turn's
			// cyber_access_program into the child's start options (#44893), so the
			// delegated turn keeps the same model/program pair.
			parentProgram := appCyberAccessProgramForTurn(params, firstNonEmpty(providerFromTurnStart(params), stringConfigValue(cfg, "model_provider"), model.OpenAIProviderID))
			options.AgentController = newRuntimeAgentControllerForTurn(r, threadID, turnID, effectiveRootTurnID(params.RootTurnID, turnID, params.ParentTurnID, ""), params.TurnTrigger, parentProgram, cwd, maxThreads, version, params.Environments)
			if runtimeController, ok := options.AgentController.(*runtimeAgentController); ok {
				runtimeController.maxDepth = maxDepth
				runtimeController.disabledPluginIDs = r.threadDisabledPluginIDs(threadID)
			}
			options.AgentRoles = agentsConfig.Roles
			options.AgentDefaults = defaults
		}
	}
	// Rust install_agent_message_board: the shared discussion board is
	// independent of the delegation tool surface, so it is gated on the
	// agent_message_board and multi_agent_v2 features rather than on
	// agents.enabled. An ephemeral runtime must not open durable storage unless
	// the board is kept in memory.
	if messageBoardFeatureEnabled(cfg) {
		ephemeral := false
		if record, recordErr := r.threadRecord(session.ThreadID(threadID), true, false); recordErr == nil && record != nil {
			ephemeral = runtimeRecordEphemeral(record)
		}
		agentsMax := 0
		if agentsConfig, agentsErr := cfg.AgentsConfig(r.configBaseDirForAgents()); agentsErr == nil && agentsConfig != nil {
			agentsMax = agentsConfig.MaxConcurrentThreadsPerSession
		}
		v2Config, v2Err := cfg.MultiAgentV2Config(agentsMax)
		if v2Err != nil {
			return nil, v2Err
		}
		if messageBoardEnabledForTurn(cfg, ephemeral, v2Config) {
			boardOptions, boardErr := r.messageBoardOptionsForTurn(ctx, cfg, threadID, v2Config, turnModelInfo)
			if boardErr != nil {
				return nil, boardErr
			}
			options.MessageBoard = boardOptions
			// Rust #47670 resolves channel tool descriptions for every sampling
			// step. Keep the live store reachable so a mid-turn model change
			// replaces the texts before the next step's tool list is built.
			if boardOptions != nil && boardOptions.ToolOverrides != nil && threadID != "" && strings.TrimSpace(turnID) != "" {
				trimmedTurnID := strings.TrimSpace(turnID)
				r.threads.UpdateTurn(threadID, trimmedTurnID, func(active *activeRuntimeTurn) {
					active.MessageBoardOverrides = boardOptions.ToolOverrides
				})
			}
		}
	}
	// The caller stays configured even for an empty catalog so a mid-turn
	// replacement can register new dynamic tools on this turn's router
	// (Rust #57553).
	options.DynamicToolCaller = dynamicToolServerRequestCaller{broker: r.requireServerRequests()}
	if params != nil && len(params.DynamicTools) > 0 {
		options.DynamicTools = params.CloneDynamicTools()
	}
	options.ContextStatus = r.contextStatusForThread(threadID)
	options.NewContextWindow = r.newContextWindowRequesterForTurn(threadID, cfg)
	options.UserInputCallIDResponder = r.userInputCallIDResponderForTurn(threadID, strings.TrimSpace(turnID))
	// Rust request_user_input.rs: with guardian approval enabled, the answers the
	// host accepts become retained evidence the reviewer can render.
	options.VerifiedAnswerRecorder = r.verifiedAnswerRecorderForTurn(threadID, strings.TrimSpace(turnID), cfg.FeatureSettings())
	// Rust build_mcp_tool_call_request_meta: MCP tool calls report the turn's
	// metadata document in `_meta`.
	options.MCPTurnMetadata = r.mcpTurnMetadataProvider(threadID, strings.TrimSpace(turnID))
	// Rust #62392: the turn captures eligible Apps result bodies for its own
	// credential instance only, behind the passthrough feature.
	options.MCPResultBodyCapture = r.mcpResultBodyCaptureForTurn(cfg, threadID, strings.TrimSpace(turnID))
	options.MCPTurnRootTurnID = r.mcpTurnRootTurnIDProvider(threadID, strings.TrimSpace(turnID))
	// Rust #58378: private agent attribution is scoped to the host-selected
	// plugin registration installed on this thread.
	options.MCPAgentMetadataRecipient = r.threadAgentMCPMetadataRecipient(threadID)
	options.MCPToolRequestMetaHook = r.threadMCPToolRequestMetaHook(threadID)
	options.MCPSearch = r.searchMCPOptionsForTurn(cfg, params)
	options.MCPWorkBudgetCheck = r.rolloutBudgetCheck(threadID)
	options.MCPDirectAppsToolStartObserver = r.mcpDirectAppsToolStartObserver(ctx, threadID, strings.TrimSpace(turnID))
	options.MCPCyberAccessProgram = r.mcpCyberAccessProgramProvider(threadID, strings.TrimSpace(turnID))
	options.RequestUserInputAvailableModes = requestUserInputModes
	options.EnableCurrentTimeTool = enableCurrentTimeTool
	options.CurrentTimeToolExposure = currentTimeToolExposure(cfg, turnToolMode)
	options.EnableSleepTool = enableSleepTool
	// Rust #46006: nonfatal clock read errors turn a stalled clock provider into
	// a model-visible notice for the clock and sleep tools.
	options.NonfatalClockReadErrors = features.Enabled(cfg.FeatureSettings(), "nonfatal_clock_read_errors")
	options.DisableUpdatePlan = disableUpdatePlan
	options.DisableGetContextRemaining = disableGetContextRemaining
	options.DisableWaitAgent = disableWaitAgent
	options.ClockProvider = clockProvider
	if features.Enabled(cfg.FeatureSettings(), "request_permissions_tool") {
		options.EnableRequestPermissions = true
		options.RequestPermissionsReviewer = r.requestPermissionsGuardianReviewer(threadID)
	}
	// Rust #65651: exec cancels every elicitation, so it cannot fulfill plugin
	// or connector install requests and the install tools stay out of its set.
	candidates = r.pluginInstallToolCandidates(threadID, strings.TrimSpace(turnID), candidates)
	if len(candidates) > 0 && cfg != nil && features.Enabled(cfg.FeatureSettings(), "tool_suggest") {
		options.PluginInstallCandidates = candidates
		options.PluginInstallRecommendationContext = true
		options.PluginInstallRuntime = &pluginInstallRuntime{
			broker:   r.requireServerRequests(),
			plugins:  r.services.Plugins,
			apps:     r.requireApps(),
			config:   r.requireConfig(),
			threadID: threadID,
			turnID:   strings.TrimSpace(turnID),
			metrics:  r.services.TurnMetrics,
		}
	}
	options.WebSearch = webSearchOptions
	options.ImageGeneration = imageGenerationOptions
	options.ViewImage = viewImageOptions
	options.ThreadID = threadID
	options.TurnID = strings.TrimSpace(turnID)
	historyNotesTools := []tool.Executor(nil)
	// Rust #70013/#70026: the step's captured configuration decides the
	// independent tools.history and tools.notes.enabled selections, not the
	// thread's current configuration.
	historyNotesSelection := r.historyNotesSelectionForTurn(cfg, params)
	if historyNotesSelection.History || historyNotesSelection.Notes {
		historyNotesTools = r.historyNotesToolsForTurn(cfg, params, threadID, turnModelInfo, historyNotesSelection)
	}
	extraTools := append(goalToolExecutors, historyNotesTools...)
	options.ExtraTools = extraTools
	// Rust 97729885d4: expose the shared root-session ID to model-reachable
	// shell commands as CODEX_SESSION_ID. Fall back to the thread ID when the
	// session record is unavailable.
	options.SessionID = threadID
	if record, recordErr := r.threadRecord(session.ThreadID(threadID), true, false); recordErr == nil && record != nil && strings.TrimSpace(record.SessionID) != "" {
		options.SessionID = record.SessionID
	}
	// Rust #45409: MCP requests report the session identity and the originating
	// conversation window, which is the same window id the turn's Responses
	// client metadata carries as `x-codex-window-id`.
	options.WindowID = r.windowIDForThread(threadID)
	// Rust #45716: a host-owned apps call whose raw result is a connector auth
	// failure is classified for analytics, before the elicitation rewrites it.
	options.MCPConnectorAuthFailureObserver = func(callID string) {
		r.rememberMCPToolCallElicitation(threadID, strings.TrimSpace(turnID), callID, telemetry.ElicitationTypeAuthOrLink)
	}
	toolRouter, err := turn.BuildToolRouter(options)
	if err != nil {
		return nil, err
	}
	// Rust #44242: a later sampling step plans its tools from that step's
	// captured settings, so keep the assembled options for the step rebuild.
	r.rememberTurnToolOptions(threadID, strings.TrimSpace(turnID), cwd, params, cfg, options)
	// Rust #53369: an unavailable message board must not reject turn
	// construction. Calls to the missing board tools reach the model as ordinary
	// unsupported-call errors while the rest of the turn continues.
	return toolRouter, nil
}

func (r *RuntimeRouter) threadAllowedToolsForThread(threadID string) *[]string {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil || record == nil {
		return nil
	}
	return threadAllowedToolsFromRecord(record)
}

func (r *RuntimeRouter) refreshCloudPluginCatalogForTurn(ctx context.Context, cfg *config.Config, threadID string, turnID string) {
	if r == nil || r.services.Plugins == nil {
		return
	}
	// Rust #68000: a starting turn ends any idle prewarm extension, so the refresh
	// this turn needs is not queued behind it.
	r.endCloudPluginPrewarmIdle(threadID)
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "plugins") || r.services.PluginCatalogProvider == nil {
		hadCatalog := r.services.Plugins.CloudPluginCatalogKey() != "" || r.services.Plugins.CloudPluginCatalog() != nil
		r.services.Plugins.SetCloudPluginCatalog(nil, "")
		r.cloudCatalogs.forThread(threadID).resetPlugin()
		if hadCatalog {
			r.requestMCPRuntimeReprojection(threadID)
		}
		return
	}
	cacheKey := r.cloudPluginCatalogScope()
	// A catalog discovered under another account (or without Apps access) must
	// not leak into this turn while the refresh is in flight.
	if current := r.services.Plugins.CloudPluginCatalogKey(); current != "" && current != cacheKey {
		r.services.Plugins.SetCloudPluginCatalog(nil, "")
		r.requestMCPRuntimeReprojection(threadID)
	}
	// Failures back off across steps and turns, and a successful discovery is
	// reused for the rest of the turn (Rust #55957/#55968).
	r.refreshCloudPluginCatalogForStep(ctx, cfg, threadID, turnID)
}

// runtimeThreadSourceIsInternal mirrors Rust SessionSource::is_internal(): the
// source is the Internal(_) variant, which Go stores as "internal_<name>".
func runtimeThreadSourceIsInternal(record *session.Record) bool {
	if record == nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(record.Metadata.Source)), "internal")
}

// historyNotesToolsForTurn mirrors Rust HistoryNotesExtension::tools (#39827):
// the nine history/notes tools are exposed for token-budget sessions when the
// extension gate is enabled, the provider is OpenAI, and the auth uses the
// Codex backend. A backend/auth resolution failure disables the surface rather
// than failing the turn.
func (r *RuntimeRouter) historyNotesToolsForTurn(cfg *config.Config, params *turn.TurnStartParams, threadID string, modelInfo *model.ModelInfo, selection config.HistoryNotesConfig) []tool.Executor {
	backend, sessionID, agentName, ok := r.historyNotesBackendForTurn(cfg, params, threadID)
	if !ok {
		return nil
	}
	var messages *model.ModelMessages
	if modelInfo != nil {
		messages = modelInfo.ModelMessages
	}
	// Rust #69018/#69032: the step's model token budget decides whether the
	// tools live in Code Mode and whether the harness_v1 contract applies
	// (HttpBackend::for_step).
	backend = backend.ForStep(modelInfo)
	return historynotes.ToolsWithCatalogSelection(backend, sessionID, agentName, messages.HistoryTools(), messages.NotesTools(), selection.History, selection.Notes)
}

// experimentalContextManagementEligible reports whether the experimental
// context-management config can activate token-budget context, history notes,
// and the new_context tool for this thread. It mirrors Rust's provider/backend
// and ChatGPT subscription restrictions without mutating the config.
func (r *RuntimeRouter) experimentalContextManagementEligible(cfg *config.Config, params *turn.TurnStartParams) bool {
	if r == nil || cfg == nil || !features.Enabled(cfg.FeatureSettings(), "context_management") || !cfg.ContextManagementConfig().ExperimentalMode {
		return false
	}
	// Rust #70026: an explicit token-budget opt-out must not be reactivated by
	// experimental context management.
	if cfg.ExplicitTokenBudgetDisabled() {
		return false
	}
	modelProviderConfig, err := r.appTurnModelProviderConfig(cfg, params)
	if err != nil {
		return false
	}
	providerInfo, err := model.ProviderForConfigID(configValues(cfg), modelProviderConfig.ProviderID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil || providerInfo == nil || !providerInfo.IsOpenAI() {
		return false
	}
	// Rust 6af345407d (#43147): experimental context activation also requires
	// the starting model to advertise supports_experimental_context. Omitted
	// metadata defaults to false, so an unresolved model stays ineligible.
	if info := r.modelInfoForRuntimeWithConfig(strings.TrimSpace(modelProviderConfig.Model), cfg); info == nil || !info.SupportsExperimentalContext {
		return false
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil || resolved == nil || (&resolved.Auth).BackendMode() != "chatgpt" {
		return false
	}
	account := auth.AccountFromAuth(&resolved.Auth)
	if account == nil {
		return false
	}
	return chatGPTPlanEligibleForExperimentalContext(account.PlanType)
}

// chatGPTPlanEligibleForExperimentalContext mirrors the plan half of Rust's
// experimental_context_is_eligible (#47971): Pro Max joins the paid consumer
// tiers that may use token-budget context management.
func chatGPTPlanEligibleForExperimentalContext(plan auth.PlanType) bool {
	switch plan {
	case auth.PlanPlus, auth.PlanPro, auth.PlanProlite, auth.PlanProMax:
		return true
	default:
		return false
	}
}

// historyNotesBackendForTurn resolves the history-notes backend for a thread,
// returning the backend, session id, and agent name. It returns ok=false when
// the extension gate, OpenAI provider, or chatgpt backend auth is unavailable.
func (r *RuntimeRouter) historyNotesBackendForTurn(cfg *config.Config, params *turn.TurnStartParams, threadID string) (*historynotes.Backend, string, string, bool) {
	if r == nil || cfg == nil {
		return nil, "", "", false
	}
	modelProviderConfig, err := r.appTurnModelProviderConfig(cfg, params)
	if err != nil {
		return nil, "", "", false
	}
	providerInfo, err := model.ProviderForConfigID(configValues(cfg), modelProviderConfig.ProviderID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil || providerInfo == nil || !providerInfo.IsOpenAI() {
		return nil, "", "", false
	}
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil || resolved == nil || (&resolved.Auth).BackendMode() != "chatgpt" {
		return nil, "", "", false
	}
	runtimeProvider := model.CreateRuntimeProviderForID(modelProviderConfig.ProviderID, *providerInfo, &resolved.Auth)
	apiProvider, authHeaders, err := runtimeProvider.APIProviderAndAuth()
	if err != nil {
		return nil, "", "", false
	}
	sessionID := strings.TrimSpace(threadID)
	agentName := "root"
	if record, recordErr := r.threadRecord(session.ThreadID(threadID), true, false); recordErr == nil && record != nil {
		if strings.TrimSpace(record.SessionID) != "" {
			sessionID = strings.TrimSpace(record.SessionID)
		}
		if path := strings.TrimSpace(record.Metadata.AgentPath); path != "" {
			agentName = path
		}
	}
	backend := &historynotes.Backend{
		BaseURL: strings.TrimRight(strings.TrimSpace(apiProvider.BaseURL), "/"),
		ApplyAuth: func(request *http.Request, body []byte) error {
			_, err := authHeaders.ApplyRequest(context.Background(), request, body)
			return err
		},
		HTTPDoer: r.httpClientForConfig(cfg).Do,
	}
	return backend, sessionID, agentName, true
}

// requestPermissionsGuardianReviewer routes request_permissions calls through
// the shared Guardian approval path (Rust #38701). Turn cancellation while an
// automatic permission review is pending propagates through ctx.
func (r *RuntimeRouter) requestPermissionsGuardianReviewer(threadID string) tool.RequestPermissionsReviewer {
	return func(ctx context.Context, reviewThreadID string, turnID string, callID string, environmentID string, reason string, permissions map[string]any) (tool.RequestPermissionsDecision, error) {
		if r == nil {
			return tool.RequestPermissionsDecision{}, errors.New("request_permissions review is unavailable")
		}
		if strings.TrimSpace(reviewThreadID) != "" {
			threadID = strings.TrimSpace(reviewThreadID)
		}
		// Rust #57207: retain the invocation identity before request
		// preparation can suspend.
		userWaitOwner := r.userWaitTimingOwner(threadID, turnID, callID)
		requested, err := additionalPermissionProfileFromJSONMap(permissions)
		if err != nil {
			return tool.RequestPermissionsDecision{}, err
		}
		cwd := r.activeTurnEnvironmentCWD(threadID, turnID, environmentID)
		active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
		var approvalPolicy sandbox.AskForApproval
		if active != nil && active.Params != nil {
			cfg, _ := r.effectiveConfigForTurn(active.Params)
			approvalPolicy = turnApprovalPolicyForTurn(cfg, active.Params)
			if approvalPolicy == sandbox.ApprovalNever {
				return emptyRequestPermissionsDecision(), nil
			}
			if approvalPolicy == sandbox.ApprovalGranular {
				granular := granularApprovalConfigForTurn(cfg, active.Params)
				if granular == nil || !granular.AllowsRequestPermissions() {
					return emptyRequestPermissionsDecision(), nil
				}
			}
		}
		// Rust Session::request_approval: PermissionRequest hooks decide before
		// the Guardian review for a request_permissions call too.
		if verdict, ok := r.permissionRequestHookVerdict(ctx, threadID, turnID, callID, "request_permissions", nil, requestPermissionsHookToolInput(reason, permissions), nil, firstNonEmpty(environmentID, execserver.LocalEnvironmentID)); ok && verdict != nil {
			switch verdict.Kind {
			case HookPermissionRequestAllow:
				return r.approvedRequestPermissionsDecision(threadID, turnID, environmentID, requested, cwd, PermissionGrantScopeTurn, false)
			case HookPermissionRequestDeny:
				denyReason := ""
				if verdict.Message != nil {
					denyReason = strings.TrimSpace(*verdict.Message)
				}
				decision := emptyRequestPermissionsDecision()
				decision.Reason = denyReason
				return decision, nil
			}
		}
		approvalReviewer := r.approvalsReviewerForTurn(threadID, turnID)
		if approvalReviewer.RoutesToGuardian() {
			reviewer := r.ensureGuardianReviewer(r.services.Agent)
			action := state.Action{
				Type:          "request_permissions",
				EnvironmentID: strings.TrimSpace(environmentID),
				TurnID:        strings.TrimSpace(turnID),
				Reason:        strings.TrimSpace(reason),
				Permissions:   permissions,
			}
			decision, reviewReason, err := reviewer.Review(ctx, threadID, turnID, callID, action)
			if err != nil {
				return tool.RequestPermissionsDecision{}, err
			}
			if decision == state.DecisionApproved {
				return r.approvedRequestPermissionsDecision(threadID, turnID, environmentID, requested, cwd, PermissionGrantScopeTurn, false)
			}
			result := emptyRequestPermissionsDecision()
			result.Reason = reviewReason
			return result, nil
		}

		request := &PermissionsRequestApprovalParams{
			ThreadID:      strings.TrimSpace(threadID),
			TurnID:        strings.TrimSpace(turnID),
			ItemID:        strings.TrimSpace(callID),
			EnvironmentID: stringPtrIfNotEmpty(strings.TrimSpace(environmentID)),
			StartedAtMS:   uint64(time.Now().UTC().UnixMilli()),
			CWD:           cwd,
			Reason:        stringPtrIfNotEmpty(strings.TrimSpace(reason)),
			Permissions:   permissions,
		}
		userWait := r.startUserWaitTiming(threadID, turnID, userWaitOwner)
		defer userWait.End()
		var response PermissionsRequestApprovalResponse
		if err := r.requireServerRequests().Request(ctx, ServerRequestPermissionsApproval, request, &response); err != nil {
			return tool.RequestPermissionsDecision{}, err
		}
		granted := additionalPermissionProfileFromGranted(response.Permissions)
		subset := intersectRequestedPermissions(requested, granted, cwd)
		scope := response.Scope
		if scope == "" {
			scope = PermissionGrantScopeTurn
		}
		strict := response.StrictAutoReview != nil && *response.StrictAutoReview
		if strict && scope == PermissionGrantScopeSession {
			scope = PermissionGrantScopeTurn
		}
		return r.approvedRequestPermissionsDecision(threadID, turnID, environmentID, subset, cwd, scope, strict)
	}
}

func primaryTurnEnvironmentCWD(params *turn.TurnStartParams, fallback string) string {
	if selection := primaryTurnEnvironmentSelection(params); selection != nil {
		if cwd := strings.TrimSpace(firstNonEmpty(
			threadItemStringFromAnyMap(selection, "cwd"),
			threadItemStringFromAnyMap(selection, "CWD"),
		)); cwd != "" {
			return cwd
		}
	}
	return strings.TrimSpace(fallback)
}

// turnEnvironmentWorkspaceRoots returns the captured primary selection's
// declared workspace roots, even when the attachment is still starting or has
// failed (Rust TurnEnvironmentSnapshot::primary_workspace_root_uris, #46568).
// The selection's cwd is the fallback when the client declared no roots, and the
// supplied cwd when the turn has no selections at all.
func turnEnvironmentWorkspaceRoots(params *turn.TurnStartParams, fallback string) []string {
	if params == nil || len(params.Environments) == 0 {
		return nil
	}
	selection := params.Environments[0]
	roots := stringSliceFromAny(firstNonNil(selection["workspaceRoots"], selection["workspace_roots"]))
	trimmed := make([]string, 0, len(roots)+1)
	for _, root := range roots {
		if root = strings.TrimSpace(root); root != "" {
			trimmed = append(trimmed, root)
		}
	}
	if len(trimmed) > 0 {
		return trimmed
	}
	if cwd := strings.TrimSpace(firstNonEmpty(
		threadItemStringFromAnyMap(selection, "cwd"),
		threadItemStringFromAnyMap(selection, "CWD"),
	)); cwd != "" {
		return []string{cwd}
	}
	if fallback = strings.TrimSpace(fallback); fallback != "" {
		return []string{fallback}
	}
	return nil
}

// turnEnvironmentSelectionPermissionProfileResolution returns the primary
// selected environment's own resolved profile (Rust
// TurnEnvironment::permission_profile_with_workspace_roots, #46568). The
// attachment supplies a fully materialized profile, so it is used as-is; a
// primary attachment without one falls through to the thread defaults.
func turnEnvironmentSelectionPermissionProfileResolution(params *turn.TurnStartParams) *config.SandboxPermissionProfileResolution {
	if params == nil || len(params.Environments) == 0 {
		return nil
	}
	state, err := environmentConfigStateFromAnyMap(params.Environments[0])
	if err != nil || state.Kind != EnvironmentConfigReady || state.Config == nil || state.Config.PermissionProfile == nil {
		return nil
	}
	profile := *state.Config.PermissionProfile
	raw := strings.TrimSpace(state.Config.PermissionProfileJSON)
	if raw == "" {
		encoded, err := sandbox.RuntimePermissionProfileJSON(profile)
		if err != nil {
			return nil
		}
		raw = encoded
	}
	return &config.SandboxPermissionProfileResolution{
		ID:             strings.TrimSpace(state.Config.ActivePermissionProfile),
		Profile:        &profile,
		ProfileJSON:    raw,
		WorkspaceRoots: append([]string(nil), state.Config.WorkspaceRoots...),
	}
}

// primaryTurnEnvironmentSelection returns the first environment selection that
// is usable for the turn. Pending and failed attachments stay out of turn
// environments and the primary environment fallback (#38684).
func primaryTurnEnvironmentSelection(params *turn.TurnStartParams) map[string]any {
	if params == nil {
		return nil
	}
	for _, selection := range params.Environments {
		state, err := environmentConfigStateFromAnyMap(selection)
		if err == nil && (state.Kind == EnvironmentConfigPending || state.Kind == EnvironmentConfigFailed) {
			continue
		}
		return selection
	}
	return nil
}

type turnMCPPreparation struct {
	tools      []mcp.RuntimeToolInfo
	connectors []mcp.RuntimeConnector
	binding    *mcp.Binding
}

func (r *RuntimeRouter) prepareTurnToolInputs(ctx context.Context, threadID string, cfg *config.Config, mcpService *mcp.MCPService, requiredMCPServers []string, requiredPlugins []string) ([]plugin.DiscoverableInfo, []mcp.RuntimeToolInfo, []mcp.RuntimeConnector, *mcp.Binding, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Both preparation branches consult the app catalog. Initialize its shared
	// service before either goroutine can observe the lazy service pointer.
	if r != nil {
		_ = r.requireApps()
	}
	recommendations := make(chan []plugin.DiscoverableInfo, 1)
	mcpPrepared := make(chan turnMCPPreparation, 1)
	// Rust #62326 measures how long initial context setup waits for the plugin
	// recommendation catalog, so a slow recommendations endpoint is visible
	// next to the other initial-context timings.
	recommendationsStartedAt := time.Now()
	go func() {
		var candidates []plugin.DiscoverableInfo
		if r != nil {
			candidates = pluginInstallRecommendationCandidates(r.pluginInstallCandidatesForTurnContext(threadID, ctx, cfg))
		}
		recommendations <- candidates
	}()
	go func() {
		// Apps catalog fetches run outside the runtime gate. Wait for any
		// in-flight refresh before capturing the model catalog so a completed
		// turn never plans from a partial inventory (Rust #60639).
		if mcpService != nil {
			_ = mcpService.WaitForAppsToolRefresh(ctx)
		}
		tools, connectors, binding := r.mcpRuntimeInputsForServiceWithRequirementsAndBinding(threadID, cfg, mcpService, requiredMCPServers, requiredPlugins)
		mcpPrepared <- turnMCPPreparation{tools: tools, connectors: connectors, binding: binding}
	}()

	var candidates []plugin.DiscoverableInfo
	select {
	case <-ctx.Done():
		return nil, nil, nil, nil, ctx.Err()
	case candidates = <-recommendations:
	}
	metrics.RecordDuration(metrics.PluginRecommendationsWaitMetric, time.Since(recommendationsStartedAt), nil)
	var prepared turnMCPPreparation
	select {
	case <-ctx.Done():
		return nil, nil, nil, nil, ctx.Err()
	case prepared = <-mcpPrepared:
	}
	return candidates, prepared.tools, prepared.connectors, prepared.binding, nil
}

func runtimeToolsUseOpenAIFileUpload(tools []mcp.RuntimeToolInfo) bool {
	for i := range tools {
		if len(tools[i].OpenAIFileInputOptionalFields) > 0 {
			return true
		}
	}
	return false
}

// executorEnvironmentIDDescription mirrors Rust's
// `CoreToolPlanContext::executor_environment_id_description` (Rust #65434):
// per_environment_context always documents the selector because every attached
// environment stays addressable, and the legacy wording only appears once a
// second environment is attached. An empty description omits the selector.
func (r *RuntimeRouter) executorEnvironmentIDDescription(cfg *config.Config, params *turn.TurnStartParams) string {
	if cfg != nil && features.Enabled(cfg.FeatureSettings(), "per_environment_context") {
		return tool.EnvironmentIDDescription
	}
	selected := selectedEnvironmentIDs(params)
	if len(selected) == 0 {
		// The implicit local environment is the only selection.
		return ""
	}
	if len(selected) > 1 {
		return tool.EnvironmentIDLegacyDescription
	}
	return ""
}

// multiEnvironmentTurn reports whether the turn selected more than one execution
// environment (Rust `ToolEnvironmentMode::from_count`). apply_patch documents the
// `*** Environment ID:` line exactly then.
func multiEnvironmentTurn(params *turn.TurnStartParams) bool {
	return len(selectedEnvironmentIDs(params)) > 1
}

func (r *RuntimeRouter) viewImageOptionsForTurn(cfg *config.Config, params *turn.TurnStartParams, cwd string, threadID string, turnID string) *tool.ViewImageOptions {
	if cfg != nil && !features.Enabled(cfg.FeatureSettings(), "view_image") {
		return nil
	}
	modelID := ""
	if params != nil {
		modelID = strings.TrimSpace(params.Model)
	}
	modelID = firstNonEmpty(modelID, stringConfigValue(cfg, "model"), defaultModelForAppTurn())
	info := r.modelInfoForRuntimeWithConfig(modelID, cfg)
	// Rust registers view_image under `features.view_image` alone (spec_plan.rs
	// `if features.enabled(Feature::ViewImage)`); the model's input modalities
	// only decide whether a call can run. A model that cannot accept images still
	// sees the tool and gets the call-time rejection, which keeps the surface
	// stable across the mid-turn model switches #44242 covers.
	canRequestOriginalDetail := info != nil && info.SupportsImageDetailOriginal
	return &tool.ViewImageOptions{
		CWD:                      cwd,
		CanRequestOriginalDetail: canRequestOriginalDetail,
		UnifiedImageBudget:       unifiedImageBudgetEnabled(cfg, info),
		SafeImageDecoder:         cfg != nil && features.Enabled(cfg.FeatureSettings(), "safe_image_decoder"),
		EnvironmentIDDescription: r.executorEnvironmentIDDescription(cfg, params),
		// Rust #20647: view_image reads the selected environment's filesystem.
		EnvironmentFileSystems: tool.NewUnifiedExecEnvironmentFileSystems(r.unifiedExecEnvironmentsForTurn(params), cwd),
		// Rust #44242: the call-time image capabilities follow the model captured
		// for the sampling step, so a mid-turn switch to a text-only model is
		// rejected instead of serving the turn's initial model capabilities.
		StepSettings: func() (tool.ViewImageStepSettings, bool) {
			stepModelID := modelID
			if active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID)); active != nil && active.Params != nil {
				if model := strings.TrimSpace(active.Params.Model); model != "" {
					stepModelID = model
				}
			}
			stepInfo := r.modelInfoForRuntimeWithConfig(stepModelID, cfg)
			if stepInfo == nil {
				// Rust plans the step with the catalog's default ModelInfo, whose
				// modalities are empty, so an unresolved step model must not be
				// treated as image-capable.
				return tool.ViewImageStepSettings{}, true
			}
			return tool.ViewImageStepSettings{
				SupportsImageInput:       appModelInfoSupportsImageInput(stepInfo),
				CanRequestOriginalDetail: stepInfo.SupportsImageDetailOriginal,
				UnifiedImageBudget:       unifiedImageBudgetEnabled(cfg, stepInfo),
				SafeImageDecoder:         cfg != nil && features.Enabled(cfg.FeatureSettings(), "safe_image_decoder"),
			}, true
		},
	}
}

// unifiedImageBudgetEnabled mirrors Rust's image_preparation::unified_image_budget_enabled:
// the feature must be on and the model must either use Responses Lite or accept
// original image detail; only then do image tools hide detail values.
func unifiedImageBudgetEnabled(cfg *config.Config, info *model.ModelInfo) bool {
	if cfg == nil || info == nil {
		return false
	}
	return features.Enabled(cfg.FeatureSettings(), "unified_image_budget") &&
		(info.UseResponsesLite || info.SupportsImageDetailOriginal)
}

// codeModeAllToolsSchemaEnabled mirrors Rust #65564's resolution: the model's
// metadata selects the ALL_TOOLS entry shape when it carries the field, and
// omitting it defers to the runtime `code_mode_all_tools_schema` feature.
func codeModeAllToolsSchemaEnabled(cfg *config.Config, info *model.ModelInfo) bool {
	if info != nil && info.CodeModeAllToolsSchema != nil {
		return *info.CodeModeAllToolsSchema
	}
	return cfg != nil && features.Enabled(cfg.FeatureSettings(), "code_mode_all_tools_schema")
}

// compressSkillPathsEnabled resolves Rust #66369's model override before the
// runtime `compress_skill_paths` feature.
func compressSkillPathsEnabled(cfg *config.Config, info *model.ModelInfo) bool {
	if info != nil && info.CompressSkillPaths != nil {
		return *info.CompressSkillPaths
	}
	return cfg != nil && features.Enabled(cfg.FeatureSettings(), "compress_skill_paths")
}

func (r *RuntimeRouter) configBaseDirForAgents() string {
	if r != nil && r.services.Config != nil {
		if home := strings.TrimSpace(r.services.Config.CodexHome()); home != "" {
			return home
		}
	}
	return processCWD()
}

func cloneWorkspaceRootsForEnvironment(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	copy(out, values)
	return out
}

func (r *RuntimeRouter) unifiedExecEnvironmentsForTurn(params *turn.TurnStartParams) []tool.UnifiedExecEnvironment {
	if r == nil || params == nil || r.services.Environment == nil {
		return nil
	}
	selections := params.Environments
	if len(selections) == 0 {
		// Rust EnvironmentManager::default_environment: a turn that selects no
		// environment uses the provider's default (environments.toml `default`),
		// which for a remote or stdio executor replaces the implicit local one.
		defaultID, ok := r.services.Environment.DefaultEnvironmentID()
		if !ok {
			return nil
		}
		selections = []map[string]any{{"environmentId": defaultID}}
	}
	if len(selections) == 0 {
		return nil
	}
	// Resolve FromThread attachments against the thread's environment config
	// once at the attachment boundary (#38521, #38673, #38678). Owner-supplied
	// Ready configurations keep their canonical value; Pending and Failed
	// attachments stay out of turn environments (#38684).
	threadConfig := r.threadEnvironmentConfigForTurn(params)
	out := make([]tool.UnifiedExecEnvironment, 0, len(selections))
	for _, selected := range selections {
		environmentID := selectionEnvironmentID(selected)
		state, _ := resolveEnvironmentConfig(selected, threadConfig)
		if state.Kind == EnvironmentConfigPending || state.Kind == EnvironmentConfigFailed {
			continue
		}
		record, ok := r.environmentRecordForSelection(selected)
		if !ok || record == nil {
			continue
		}
		cwd := strings.TrimSpace(firstNonEmpty(
			threadItemStringFromAnyMap(selected, "cwd"),
			threadItemStringFromAnyMap(selected, "CWD"),
		))
		shellInfo := record.Shell
		platformOS := ""
		userHomeDir := ""
		if info, err := r.services.Environment.InfoContext(context.Background(), &EnvironmentInfoParams{EnvironmentID: environmentID}); err == nil && info != nil {
			shellInfo = info.Shell
			platformOS = strings.TrimSpace(info.PlatformOS)
			userHomeDir = strings.TrimSpace(info.UserHomeDir)
		} else if !record.InfoOverride {
			shellInfo = EnvironmentShellInfo{}
		}
		shellPath := strings.TrimSpace(shellInfo.Path)
		var environmentShell *tool.Shell
		if shellPath != "" {
			environmentShell = &tool.Shell{Type: tool.DetectShellType(shellPath), Path: shellPath}
		}
		environment := tool.UnifiedExecEnvironment{
			ID:                     environmentID,
			CWD:                    cwd,
			Shell:                  environmentShell,
			PlatformOS:             platformOS,
			UserHomeDir:            userHomeDir,
			ExecServerURL:          strings.TrimSpace(record.ExecServerURL),
			ExecServerHTTPHeaders:  record.ExecServerHeaders.Clone(),
			ExecServerStdioCommand: record.StdioCommand,
			NoiseProvider:          record.NoiseProvider,
			// Rust #48575: a provisioned environment's executor may still be
			// resuming, so every initial connection to it keeps the fixed
			// five-minute window (the tools that dial this environment —
			// unified exec, the environment filesystem and skills discovery —
			// all read this flag).
			Provisioned: record.provisionedReady(),
		}
		if state.Config != nil {
			allowLoginShell := state.Config.AllowLoginShell
			environment.AllowLoginShell = &allowLoginShell
			environment.ShellEnvironmentPolicy = cloneShellEnvironmentPolicy(state.Config.ShellEnvironmentPolicy)
			environment.PermissionProfile = state.Config.PermissionProfile
			environment.PermissionProfileID = strings.TrimSpace(state.Config.ActivePermissionProfile)
			environment.PermissionProfileJSON = strings.TrimSpace(state.Config.PermissionProfileJSON)
			environment.WorkspaceRoots = cloneWorkspaceRootsForEnvironment(state.Config.WorkspaceRoots)
		}
		out = append(out, environment)
	}
	return out
}

// turnEnvironmentHasPowerShell mirrors Rust spec_plan's `has_powershell`
// (#61744): the exec_command `login` guidance follows any ready turn
// environment that reports PowerShell. The implicit local environment reports
// the manager's detected shell; an environment without a reported shell (a
// legacy executor) does not count.
func (r *RuntimeRouter) turnEnvironmentHasPowerShell(params *turn.TurnStartParams) bool {
	if r == nil || params == nil || r.services.Environment == nil {
		return false
	}
	selections := params.Environments
	if len(selections) == 0 {
		defaultID, ok := r.services.Environment.DefaultEnvironmentID()
		if !ok {
			return tool.NewDefaultShell().Type == tool.ShellPowerShell
		}
		selections = []map[string]any{{"environmentId": defaultID}}
	}
	threadConfig := r.threadEnvironmentConfigForTurn(params)
	for _, selected := range selections {
		environmentID := selectionEnvironmentID(selected)
		state, _ := resolveEnvironmentConfig(selected, threadConfig)
		if state.Kind == EnvironmentConfigPending || state.Kind == EnvironmentConfigFailed {
			continue
		}
		if environmentID == execserver.LocalEnvironmentID {
			// The local environment launches under the session shell
			// (Rust `default_user_shell`), not the manager's placeholder entry.
			if tool.NewDefaultShell().Type == tool.ShellPowerShell {
				return true
			}
			continue
		}
		record, ok := r.environmentRecordForSelection(selected)
		if !ok || record == nil {
			continue
		}
		shellInfo := record.Shell
		if info, err := r.services.Environment.InfoContext(context.Background(), &EnvironmentInfoParams{EnvironmentID: environmentID}); err == nil && info != nil {
			shellInfo = info.Shell
		} else if !record.InfoOverride {
			continue
		}
		if environmentShellIsPowerShell(shellInfo) {
			return true
		}
	}
	return false
}

func environmentShellIsPowerShell(info EnvironmentShellInfo) bool {
	return tool.DetectShellType(info.Path) == tool.ShellPowerShell
}

// threadEnvironmentConfigForTurn builds the thread-derived EnvironmentConfig
// used to resolve FromThread attachments: the login-shell policy, the turn's
// resolved permission profile, and the thread's persisted capability roots
// (Rust Session::turn_environment_config).
func (r *RuntimeRouter) threadEnvironmentConfigForTurn(params *turn.TurnStartParams) *EnvironmentConfig {
	if r == nil || params == nil {
		return nil
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return nil
	}
	config := &EnvironmentConfig{AllowLoginShell: cfg.AllowLoginShell()}
	if table, ok := cfg.Values["shell_environment_policy"].(map[string]any); ok {
		config.ShellEnvironmentPolicy = cloneShellEnvironmentPolicy(table)
	}
	cwd := firstNonEmpty(primaryTurnEnvironmentCWD(params, params.CWD), params.CWD, r.services.DefaultCWD)
	resolution, resolveErr := turnSandboxPermissionProfile(cfg, cwd, params)
	if resolveErr == nil && resolution != nil && resolution.Profile != nil {
		config.PermissionProfile = resolution.Profile
		config.ActivePermissionProfile = strings.TrimSpace(resolution.ID)
		if raw := strings.TrimSpace(resolution.ProfileJSON); raw != "" {
			config.PermissionProfileJSON = raw
		} else if raw, jsonErr := sandbox.RuntimePermissionProfileJSON(*resolution.Profile); jsonErr == nil {
			config.PermissionProfileJSON = raw
		}
	}
	if record, recordErr := r.threadRecord(session.ThreadID(params.ThreadID), true, false); recordErr == nil && record != nil {
		config.SelectedCapabilityRoots = threadSelectedCapabilityRoots(record)
	}
	config.WorkspaceRoots = append([]string(nil), params.RuntimeWorkspaceRoots...)
	if environmentCWD := firstNonEmpty(primaryTurnEnvironmentCWD(params, params.CWD), params.CWD); strings.TrimSpace(environmentCWD) != "" && len(config.WorkspaceRoots) == 0 {
		config.WorkspaceRoots = []string{environmentCWD}
	}
	return config
}

type appServerEnvironmentWaiter struct {
	manager *EnvironmentManager
}

func (w appServerEnvironmentWaiter) Status(ctx context.Context, environmentID string) (tool.EnvironmentStatus, string, error) {
	if w.manager == nil {
		return tool.EnvironmentStatusUnknown, "environment manager is unavailable", nil
	}
	// Rust #65679: report a recovery that is already underway before starting
	// another connection attempt, so the model sees `reconnecting` while the
	// environment is still selected.
	if attached, ok := w.manager.AttachedStatus(environmentID); ok && attached == EnvironmentAttachedReconnecting {
		return tool.EnvironmentStatusReconnecting, "", nil
	}
	status, err := w.manager.StatusContext(ctx, &EnvironmentStatusParams{EnvironmentID: environmentID})
	if err != nil {
		return tool.EnvironmentStatusUnknown, "", err
	}
	message := ""
	if status != nil && status.Error != nil {
		message = *status.Error
	}
	if status == nil {
		return tool.EnvironmentStatusUnknown, message, nil
	}
	if status.Status == EnvironmentStatusDisconnected {
		// An environment that already attached keeps its selection through a
		// transport outage, so the failure is its live connection state rather
		// than a startup error the model must recover from.
		if attached, ok := w.manager.AttachedStatus(environmentID); ok {
			return tool.EnvironmentStatus(attached), message, nil
		}
	}
	return tool.EnvironmentStatus(status.Status), message, nil
}

func selectedEnvironmentIDs(params *turn.TurnStartParams) []string {
	if params == nil || len(params.Environments) == 0 {
		return nil
	}
	out := make([]string, 0, len(params.Environments))
	seen := map[string]bool{}
	for _, selected := range params.Environments {
		environmentID := strings.TrimSpace(firstNonEmpty(
			threadItemStringFromAnyMap(selected, "environmentId"),
			threadItemStringFromAnyMap(selected, "environment_id"),
		))
		if environmentID != "" && !seen[environmentID] {
			seen[environmentID] = true
			out = append(out, environmentID)
		}
	}
	return out
}

func (r *RuntimeRouter) serverRequestSinkConfigured() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.requests != nil
}

func (r *RuntimeRouter) commandApprovalForSession(threadID string, request *tool.ShellRequest) bool {
	if r == nil || request == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	key := tool.ShellApprovalKey(request)
	if threadID != "" && key != "" {
		r.approvalSessionsMu.RLock()
		_, approved := r.commandApprovals[threadID][key]
		r.approvalSessionsMu.RUnlock()
		if approved {
			return true
		}
	}
	if r.execPolicySaved == nil {
		return false
	}
	for _, prefix := range r.execPolicySaved.approvedPrefixes(threadID) {
		if tool.ShellApprovalMatchesPrefix(request, prefix) {
			return true
		}
	}
	return false
}

// writeStdinApproval mirrors Rust's terminal-input review (Rust #40978/#41328,
// unified_exec/stdin_approval.rs): when the write_stdin_approval feature is on,
// the terminal's retained launch permissions decide whether the write needs
// review, and a required review runs the PermissionRequest hooks, then the
// Guardian review, then the user approval request.
func (r *RuntimeRouter) writeStdinApproval(ctx context.Context, request *tool.WriteStdinApprovalRequest) error {
	if r == nil || request == nil {
		return nil
	}
	// Rust #41354: manual approvals shell-quote the proposed input, which cannot
	// preserve NUL bytes for an accurate review, so reject before any approval
	// request or write reaches the terminal.
	if strings.ContainsRune(request.Chars, '\x00') {
		return fmt.Errorf("terminal input contains a NUL byte and cannot be reviewed safely")
	}
	threadID := strings.TrimSpace(request.ThreadID)
	turnID := strings.TrimSpace(request.TurnID)
	cfg := r.effectiveWriteStdinConfig(threadID)
	settings := (&config.Config{Values: map[string]any{}}).FeatureSettings()
	if cfg != nil {
		settings = cfg.FeatureSettings()
	}
	if !features.Enabled(settings, "write_stdin_approval") {
		return nil
	}
	reviewer := r.approvalsReviewerForTurn(threadID, turnID)
	permissions, err := r.terminalWriteReviewRequirement(request, cfg)
	if err != nil {
		return err
	}
	// Rust #54119: retained authority outside the current grants needs a new
	// sandbox approval. A scoped grant that is still active permits the review
	// itself (never the input), while a stale grant, a changed filesystem
	// grant set, or a lost network grant stays rejected by policy.
	if permissions != sandbox.SandboxPermissionsUseDefault {
		policy := r.terminalWriteSafetyPolicy(threadID, cfg)
		preapproved := r.terminalWriteAdditionalPermissionsPreapproved(request, cfg)
		skipSandboxOverrideRejection := preapproved && permissions == sandbox.SandboxPermissionsWithAdditionalPermissions && policy.Mode != safety.ApprovalNever
		if !skipSandboxOverrideRejection && !(policy.Mode == safety.ApprovalNever && reviewer.RoutesToGuardian()) {
			if reason, rejected := safety.PromptRejectedByPolicy(policy, false); rejected {
				return errors.New(reason)
			}
		}
	}
	// Ordinary input that still matches the retained permissions needs no
	// review unless the turn requires automatic review.
	if permissions == sandbox.SandboxPermissionsUseDefault && !reviewer.RoutesToGuardian() {
		return nil
	}
	action := terminalWriteApprovalAction(request, permissions)
	reason := terminalWriteApprovalReason(request, permissions)
	if err := guardStdinReviewSize(action, reason); err != nil {
		return err
	}
	// Rust Session::request_approval: hooks decide first, before Guardian and
	// the user approval request.
	writeCWD := localHookToolCWD(request.EnvironmentID, request.CWD)
	if verdict, ok := r.permissionRequestHookVerdict(ctx, threadID, turnID, strings.TrimSpace(request.CallID), "write_stdin", nil, terminalWriteHookToolInput(request), writeCWD, request.EnvironmentID); ok && verdict != nil {
		switch verdict.Kind {
		case HookPermissionRequestAllow:
			return nil
		default:
			message := ""
			if verdict.Message != nil {
				message = strings.TrimSpace(*verdict.Message)
			}
			if message == "" {
				message = "A permission-request hook denied this terminal input."
			}
			return fmt.Errorf("%s", message)
		}
	}
	if reviewer.RoutesToGuardian() {
		// Rust #40528: a stdin review is a child approval for the existing
		// command item; the write call id disambiguates the callback.
		targetItemID := firstNonEmpty(strings.TrimSpace(request.LaunchCallID), strings.TrimSpace(request.CallID))
		outcome := r.reviewApprovalWithGuardian(ctx, threadID, turnID, targetItemID, action)
		if outcome.Approved {
			return nil
		}
		if !outcome.AskUser {
			if reason := strings.TrimSpace(outcome.DenyReason); reason != "" {
				return fmt.Errorf("%s", reason)
			}
			return errors.New("writing input to this terminal was denied by automatic review")
		}
	}
	// Rust #57207: a stdin review is a child approval of the existing command
	// item, so the launch call owns the wait when it is known.
	userWaitOwner := r.userWaitTimingOwner(threadID, turnID, firstNonEmpty(strings.TrimSpace(request.LaunchCallID), strings.TrimSpace(request.CallID)))
	params := &CommandExecutionRequestApprovalParams{
		Kind:          ExecApprovalKindWriteStdin,
		ThreadID:      threadID,
		TurnID:        turnID,
		ItemID:        firstNonEmpty(strings.TrimSpace(request.LaunchCallID), strings.TrimSpace(request.CallID)),
		ApprovalID:    stringPtrIfNotEmpty(strings.TrimSpace(request.CallID)),
		StartedAtMS:   uint64(time.Now().UTC().UnixMilli()),
		EnvironmentID: stringPtrIfNotEmpty(strings.TrimSpace(request.EnvironmentID)),
		Reason:        stringPtrIfNotEmpty(reason),
	}
	if params.ItemID == "" {
		params.ItemID = fmt.Sprintf("write-stdin-%d", request.ProcessID)
	}
	// Rust sends the user a command approval request whose command line names
	// the terminal session it writes to.
	command := fmt.Sprintf("write_stdin --session-id %d", request.ProcessID)
	params.Command = &command
	params.CommandActions = []map[string]any{{"type": "unknown", "command": command}}
	if request.AdditionalPermissions != nil {
		params.AdditionalPermissions = cloneAdditionalPermissionProfile(request.AdditionalPermissions)
	}
	params.AvailableDecisions = commandExecutionAvailableDecisions(params)
	userWait := r.startUserWaitTiming(threadID, turnID, userWaitOwner)
	defer userWait.End()
	var response CommandExecutionRequestApprovalResponse
	if err := r.requireServerRequests().Request(ctx, ServerRequestCommandExecutionApproval, params, &response); err != nil {
		return err
	}
	switch approvalDecisionString(response.Decision) {
	case string(CommandExecutionApprovalAccept), string(CommandExecutionApprovalAcceptForSession),
		string(CommandExecutionApprovalAcceptWithExecpolicyAmendment), string(CommandExecutionApprovalApplyNetworkPolicyAmendment):
		return nil
	default:
		return errors.New("Approval denied before writing terminal input.")
	}
}

const (
	// maxStdinApprovalBytes mirrors Rust's MAX_STDIN_APPROVAL_BYTES (#44060):
	// terminal input reviews stay bounded even though the general Guardian
	// action limit is 200,000 bytes.
	maxStdinApprovalBytes = 8_000
	// stdinReviewSizeCheckMetric mirrors Rust's
	// `codex.unified_exec.stdin_review.size_check` counter.
	stdinReviewSizeCheckMetric = "codex.unified_exec.stdin_review.size_check"
)

// guardStdinReviewSize mirrors Rust's unified-exec stdin approval size gate: the
// fully rendered action plus its review reason must fit maxStdinApprovalBytes,
// and an action that cannot be rendered is never reviewed or executed.
func guardStdinReviewSize(action state.Action, reason string) error {
	text, truncated, err := state.FormatGuardianActionPretty(action)
	if err != nil {
		return errors.New("terminal input and permission details are too large to review safely; use a smaller input or start a new terminal with fewer grants")
	}
	result := "within_limit"
	switch {
	case truncated:
		result = "formatter_truncated"
	case len(text)+len(reason) > maxStdinApprovalBytes:
		result = "over_limit"
	}
	inputKind := "control"
	for _, char := range action.Chars {
		if !unicode.IsControl(char) {
			inputKind = "text"
			break
		}
	}
	metrics.Counter(stdinReviewSizeCheckMetric, 1, map[string]string{"result": result, "input_kind": inputKind})
	if result != "within_limit" {
		return errors.New("terminal input and permission details are too large to review safely; use a smaller input or start a new terminal with fewer grants")
	}
	return nil
}

// effectiveWriteStdinConfig resolves the config the terminal's thread runs
// under, so the approval feature flag and permission comparison use the same
// settings the terminal was started with.
func (r *RuntimeRouter) effectiveWriteStdinConfig(threadID string) *config.Config {
	if r == nil {
		return nil
	}
	params := &turn.TurnStartParams{ThreadID: threadID}
	if active := r.activeTurnParams(threadID); active != nil {
		cloned := *active
		params = &cloned
		params.ThreadID = threadID
	}
	if record, err := r.threadRecord(session.ThreadID(threadID), false, false); err == nil && record != nil {
		params.CWD = firstNonEmpty(strings.TrimSpace(params.CWD), strings.TrimSpace(record.Metadata.CWD))
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		return nil
	}
	return cfg
}

// terminalWriteReviewRequirement mirrors Rust
// TerminalPermissions::review_requirement for the subset Go models: a terminal
// whose launch policy still matches the current one needs no review, a bypassed
// or drifted terminal reports escalated permissions, and a terminal that
// retains extra grants reports the additional-permissions kind.
func (r *RuntimeRouter) terminalWriteReviewRequirement(request *tool.WriteStdinApprovalRequest, cfg *config.Config) (sandbox.SandboxPermissions, error) {
	if request == nil {
		return sandbox.SandboxPermissionsUseDefault, nil
	}
	launch := request.PermissionProfile
	if request.SandboxPermissions == sandbox.SandboxPermissionsRequireEscalated {
		if err := r.terminalWriteDriftError(request, nil); err != nil {
			return sandbox.SandboxPermissionsUseDefault, err
		}
		return sandbox.SandboxPermissionsRequireEscalated, nil
	}
	current, err := r.currentWriteStdinPermissionProfile(request, cfg)
	if err != nil {
		return sandbox.SandboxPermissionsUseDefault, err
	}
	if err := r.terminalWriteDriftError(request, current); err != nil {
		return sandbox.SandboxPermissionsUseDefault, err
	}
	// A profile that cannot be compared (no configuration service, or a launch
	// that did not record one) cannot prove drift, so only an explicit
	// escalation asks for review.
	if launch != nil && current != nil && !equalSandboxPermissionProfiles(launch, current) {
		return sandbox.SandboxPermissionsRequireEscalated, nil
	}
	if sandboxAdditionalPermissionsBeyondInternal(request.AdditionalPermissions, request.InternalPermissions) {
		return sandbox.SandboxPermissionsWithAdditionalPermissions, nil
	}
	return sandbox.SandboxPermissionsUseDefault, nil
}

// terminalWriteSafetyPolicy resolves the approval policy the terminal's thread
// currently runs under (Rust review_context.turn.approval_policy()) in the
// shape the shared rejection check expects.
func (r *RuntimeRouter) terminalWriteSafetyPolicy(threadID string, cfg *config.Config) safety.ApprovalPolicy {
	params := r.activeTurnParams(threadID)
	if params == nil {
		params = &turn.TurnStartParams{ThreadID: strings.TrimSpace(threadID)}
	}
	policy := safety.ApprovalPolicy{}
	switch turnApprovalPolicyForTurn(cfg, params) {
	case sandbox.ApprovalNever:
		policy.Mode = safety.ApprovalNever
	case sandbox.ApprovalOnRequest:
		policy.Mode = safety.ApprovalOnRequest
	case sandbox.ApprovalUnlessTrusted:
		policy.Mode = safety.ApprovalUnlessTrusted
	case sandbox.ApprovalGranular:
		policy.Mode = safety.ApprovalGranular
		if granular := granularApprovalConfigForTurn(cfg, params); granular != nil {
			policy.Rules = granular.Rules
			policy.SandboxApproval = granular.SandboxApproval
		}
	}
	return policy
}

// terminalWriteAdditionalPermissionsPreapproved mirrors Rust #54119's
// additional_permissions_preapproved: a scoped request_permissions grant can
// authorize the terminal's retained authority without permitting new sandbox
// escalations. Only grants that are still active for this terminal's
// environment count; filesystem grants must match exactly, including order,
// and retained network access needs an active network grant.
func (r *RuntimeRouter) terminalWriteAdditionalPermissionsPreapproved(request *tool.WriteStdinApprovalRequest, cfg *config.Config) bool {
	if r == nil || request == nil || cfg == nil {
		return false
	}
	if request.SandboxPermissions != sandbox.SandboxPermissionsWithAdditionalPermissions {
		return false
	}
	policy := r.terminalWriteSafetyPolicy(strings.TrimSpace(request.ThreadID), cfg)
	if policy.Mode != safety.ApprovalGranular || policy.SandboxApproval {
		return false
	}
	retained := request.AdditionalPermissions
	if retained == nil || retained.IsEmpty() {
		return false
	}
	// Grants are recorded after normalization; compare the retained launch
	// facts in the same shape.
	retained = sandbox.MergePermissionProfiles(nil, retained)
	// The current turn's grants are what Rust's granted_permissions() returns;
	// the terminal may have launched in an earlier turn.
	currentTurnID := strings.TrimSpace(request.TurnID)
	if active := r.threads.ActiveTurn(strings.TrimSpace(request.ThreadID)); active != nil && strings.TrimSpace(active.TurnID) != "" {
		currentTurnID = strings.TrimSpace(active.TurnID)
	}
	current := r.grantedPermissionsForEnvironment(request.ThreadID, currentTurnID, request.EnvironmentID)
	if current == nil || current.IsEmpty() {
		return false
	}
	if !equalStringsInOrder(retained.FileSystem, current.FileSystem) ||
		!equalStringsInOrder(retained.ReadFileSystem, current.ReadFileSystem) {
		return false
	}
	return !additionalPermissionNetworkEnabled(retained) || additionalPermissionNetworkEnabled(current)
}

func additionalPermissionNetworkEnabled(profile *sandbox.AdditionalPermissionProfile) bool {
	return profile != nil && profile.Network != nil && *profile.Network
}

func equalStringsInOrder(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// sandboxAdditionalPermissionsBeyondInternal mirrors Rust's #48073 rule: the
// launch's runtime-internal grants (the plugin-metrics sidecar's output
// directory, a shell-snapshot read grant) are part of an ordinary launch, so
// only permissions beyond them need a fresh write_stdin review.
func sandboxAdditionalPermissionsBeyondInternal(additional *sandbox.AdditionalPermissionProfile, internal *sandbox.AdditionalPermissionProfile) bool {
	if additional == nil || additional.IsEmpty() {
		return false
	}
	if internal == nil || internal.IsEmpty() {
		return true
	}
	internalWrite := make(map[string]struct{}, len(internal.FileSystem))
	for _, path := range internal.FileSystem {
		internalWrite[path] = struct{}{}
	}
	for _, path := range additional.FileSystem {
		if _, ok := internalWrite[path]; !ok {
			return true
		}
	}
	internalRead := make(map[string]struct{}, len(internal.ReadFileSystem))
	for _, path := range internal.ReadFileSystem {
		internalRead[path] = struct{}{}
	}
	for _, path := range additional.ReadFileSystem {
		if _, ok := internalRead[path]; !ok {
			return true
		}
	}
	if additional.Network != nil && (internal.Network == nil || *additional.Network != *internal.Network) {
		return true
	}
	return false
}

// terminalWriteDriftError mirrors Rust TerminalPermissions::review_requirement's
// remaining fail-closed case (#46499): approval cannot retrofit denied-read
// restrictions onto a terminal whose launch policy no longer matches, so the
// caller must start a new terminal. An environment-owned network policy no
// longer fails closed here: the write is offered for escalation review, because
// the reviewer can weigh the bypass against the current restrictions.
func (r *RuntimeRouter) terminalWriteDriftError(request *tool.WriteStdinApprovalRequest, current *sandbox.PermissionProfile) error {
	if request == nil {
		return nil
	}
	bypassed := request.SandboxPermissions == sandbox.SandboxPermissionsRequireEscalated
	if current != nil && current.HasDenyReadEntries() && (bypassed || !equalSandboxPermissionProfiles(request.PermissionProfile, current)) {
		return errors.New("this terminal cannot enforce the current denied-read restrictions; start a new terminal")
	}
	return nil
}

// currentWriteStdinPermissionProfile resolves the permission profile the
// terminal's environment currently enforces, including the launch's retained
// grants. Rust captures the current terminal policy with
// `merge_permission_profiles(additional_permissions, internal_permissions)`
// (#48073), so a retained runtime or agent grant is a launch fact rather than
// drift; without it a sidecar-granted terminal would report escalation instead
// of the runtime-only case that needs no review.
func (r *RuntimeRouter) currentWriteStdinPermissionProfile(request *tool.WriteStdinApprovalRequest, cfg *config.Config) (*sandbox.PermissionProfile, error) {
	if cfg == nil {
		return nil, nil
	}

	cwd := ""
	if request != nil {
		cwd = strings.TrimSpace(request.CWD)
	}
	params := &turn.TurnStartParams{ThreadID: strings.TrimSpace(request.ThreadID), CWD: cwd}
	if active := r.activeTurnParams(strings.TrimSpace(request.ThreadID)); active != nil {
		// The comparison uses the terminal's own launch directory so the
		// resolved writable roots stay the same source as the launch policy;
		// only the selected profile may differ.
		params.Permissions = cloneString(active.Permissions)
		params.SandboxPolicy = active.SandboxPolicy
	}
	resolution, err := turnSandboxPermissionProfile(cfg, cwd, params)
	if err != nil || resolution == nil {
		return nil, nil
	}
	profile := resolution.Profile
	var additional, internal *sandbox.AdditionalPermissionProfile
	if request != nil {
		additional = request.AdditionalPermissions
		internal = request.InternalPermissions
	}
	granted := sandbox.MergePermissionProfiles(additional, internal)
	if granted.IsEmpty() || profile == nil || profile.Disabled {
		return profile, nil
	}
	merged, mergeErr := sandbox.PermissionProfileWithAdditionalPermissions(profile, granted)
	if mergeErr != nil {
		// An unmergeable grant cannot prove drift either; the caller falls back
		// to the grant comparison alone.
		return profile, nil
	}
	return merged, nil
}

// terminalWriteApprovalAction builds Rust's ApprovalAction::WriteStdin for the
// review.
func terminalWriteApprovalAction(request *tool.WriteStdinApprovalRequest, permissions sandbox.SandboxPermissions) state.Action {
	if request == nil {
		return state.Action{Type: "write_stdin"}
	}
	processID := request.ProcessID
	action := state.Action{
		Type:               "write_stdin",
		EnvironmentID:      strings.TrimSpace(request.EnvironmentID),
		SessionID:          &processID,
		Chars:              request.Chars,
		OriginalCommand:    strings.TrimSpace(request.OriginalCommand),
		ApprovalID:         strings.TrimSpace(request.CallID),
		ProcessID:          strconv.Itoa(processID),
		CWD:                strings.TrimSpace(request.CWD),
		TurnID:             strings.TrimSpace(request.TurnID),
		SandboxPermissions: string(permissions),
	}
	tty := request.TTY
	action.TTY = &tty
	if request.AdditionalPermissions != nil {
		action.AdditionalPermissions = additionalPermissionsJSON(request.AdditionalPermissions)
	}
	return action
}

// terminalWriteApprovalReason mirrors Rust TerminalPermissions::approval_reason.
func terminalWriteApprovalReason(request *tool.WriteStdinApprovalRequest, permissions sandbox.SandboxPermissions) string {
	authority := "This terminal uses the current permissions."
	if request != nil {
		switch {
		case request.SandboxPermissions == sandbox.SandboxPermissionsRequireEscalated:
			authority = "This terminal was launched outside the sandbox, bypassing any managed network proxy."
		case request.PermissionProfile != nil && request.PermissionProfile.Disabled:
			authority = "This terminal runs without a filesystem sandbox."
		case permissions == sandbox.SandboxPermissionsWithAdditionalPermissions:
			authority = "This terminal retains additional permissions."
		case permissions == sandbox.SandboxPermissionsRequireEscalated:
			authority = "This terminal retains sandbox or network settings that differ from the current permissions."
		}
	}
	reason := "Send input to an existing terminal. " + authority
	// Rust #48073: the runtime's own filesystem grants are reported without
	// naming their paths, so a reviewer knows the launch is not an ordinary one
	// even when it needs no fresh approval.
	if request != nil && request.InternalPermissions != nil {
		reason += " It also has an internal filesystem grant."
	}
	reason += " The cwd is its launch directory; the terminal's current directory and state may have changed."
	if request != nil && request.AdditionalPermissions != nil {
		if grants := additionalPermissionsJSON(request.AdditionalPermissions); len(grants) > 0 {
			if encoded, err := json.Marshal(grants); err == nil {
				reason += " Retained grants: " + string(encoded) + "."
			}
		}
	}
	return reason
}

// terminalWriteHookToolInput mirrors Rust's WriteStdin PermissionRequest
// payload.
func terminalWriteHookToolInput(request *tool.WriteStdinApprovalRequest) map[string]any {
	if request == nil {
		return map[string]any{}
	}
	input := map[string]any{
		"session_id":     request.ProcessID,
		"chars":          request.Chars,
		"cwd":            strings.TrimSpace(request.CWD),
		"tty":            request.TTY,
		"environment_id": strings.TrimSpace(request.EnvironmentID),
	}
	if callID := strings.TrimSpace(request.CallID); callID != "" {
		input["approval_id"] = callID
	}
	if launchCallID := strings.TrimSpace(request.LaunchCallID); launchCallID != "" {
		input["parent_call_id"] = launchCallID
	}
	if permissions := strings.TrimSpace(string(request.SandboxPermissions)); permissions != "" {
		input["sandbox_permissions"] = permissions
	}
	return input
}

// equalSandboxPermissionProfiles compares the permission facts a terminal's
// policy is compared by (Rust FileSystemSandboxContext equality).
func equalSandboxPermissionProfiles(left *sandbox.PermissionProfile, right *sandbox.PermissionProfile) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Disabled != right.Disabled || left.NetworkEnabled != right.NetworkEnabled {
		return false
	}
	if !equalSandboxPolicies(left.SandboxPolicy, right.SandboxPolicy) {
		return false
	}
	return equalSandboxDeniedReadEntries(left.DeniedReadEntries, right.DeniedReadEntries)
}

func equalSandboxPolicies(left *sandbox.SandboxPolicy, right *sandbox.SandboxPolicy) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.Kind != right.Kind || left.ExternalNetwork != right.ExternalNetwork ||
		left.NetworkAccess != right.NetworkAccess || left.ExcludeTmpdirEnvVar != right.ExcludeTmpdirEnvVar ||
		left.ExcludeSlashTmp != right.ExcludeSlashTmp || len(left.WritableRoots) != len(right.WritableRoots) {
		return false
	}
	for index := range left.WritableRoots {
		if left.WritableRoots[index] != right.WritableRoots[index] {
			return false
		}
	}
	return true
}

func equalSandboxDeniedReadEntries(left []sandbox.FileSystemSandboxEntry, right []sandbox.FileSystemSandboxEntry) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func (r *RuntimeRouter) fileChangeApprovalForSession(threadID string) bool {
	return r.approvalForSession(r.fileApprovals, threadID)
}

func (r *RuntimeRouter) approvalForSession(cache map[string]struct{}, threadID string) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	r.approvalSessionsMu.RLock()
	defer r.approvalSessionsMu.RUnlock()
	_, ok := cache[threadID]
	return ok
}

func (r *RuntimeRouter) rememberCommandApprovalForSession(threadID string, request *tool.ShellRequest) {
	if r == nil || request == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	key := tool.ShellApprovalKey(request)
	if threadID == "" || key == "" {
		return
	}
	r.approvalSessionsMu.Lock()
	defer r.approvalSessionsMu.Unlock()
	if r.commandApprovals[threadID] == nil {
		r.commandApprovals[threadID] = map[string]struct{}{}
	}
	r.commandApprovals[threadID][key] = struct{}{}
}

func (r *RuntimeRouter) rememberFileChangeApprovalForSession(threadID string) {
	r.rememberApprovalForSession(r.fileApprovals, threadID)
}

func (r *RuntimeRouter) rememberApprovalForSession(cache map[string]struct{}, threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.approvalSessionsMu.Lock()
	defer r.approvalSessionsMu.Unlock()
	cache[threadID] = struct{}{}
}

func turnApprovalPolicyForTurn(cfg *config.Config, params *turn.TurnStartParams) sandbox.AskForApproval {
	if params != nil && params.ApprovalPolicy != nil {
		if policy, ok := parseTurnApprovalPolicy(params.ApprovalPolicy); ok {
			return policy
		}
	}
	if cfg != nil && cfg.Values != nil {
		if policy, ok := parseTurnApprovalPolicy(cfg.Values["approval_policy"]); ok {
			return policy
		}
	}
	return sandbox.ApprovalOnRequest
}

func parseTurnApprovalPolicy(raw any) (sandbox.AskForApproval, bool) {
	switch value := raw.(type) {
	case nil:
		return "", false
	case sandbox.AskForApproval:
		return value, value != ""
	case string:
		return normalizeTurnApprovalPolicy(value)
	case map[string]any:
		if text, ok := value["type"].(string); ok {
			return normalizeTurnApprovalPolicy(text)
		}
		if _, ok := value["granular"]; ok {
			return sandbox.ApprovalGranular, true
		}
	default:
		data, err := json.Marshal(value)
		if err != nil {
			return "", false
		}
		var text string
		if err := json.Unmarshal(data, &text); err == nil {
			return normalizeTurnApprovalPolicy(text)
		}
		var object map[string]any
		if err := json.Unmarshal(data, &object); err == nil {
			return parseTurnApprovalPolicy(object)
		}
	}
	return "", false
}

func normalizeTurnApprovalPolicy(value string) (sandbox.AskForApproval, bool) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.ReplaceAll(normalized, "_", "-")
	switch normalized {
	case string(sandbox.ApprovalNever):
		return sandbox.ApprovalNever, true
	case string(sandbox.ApprovalOnRequest), "onrequest":
		return sandbox.ApprovalOnRequest, true
	case string(sandbox.ApprovalUnlessTrusted), "unless-trusted", "unlesstrusted":
		return sandbox.ApprovalUnlessTrusted, true
	case string(sandbox.ApprovalGranular):
		return sandbox.ApprovalGranular, true
	default:
		return "", false
	}
}

func applyPatchApprovalRequiredForTurn(policy sandbox.AskForApproval) bool {
	return policy != sandbox.ApprovalNever
}

// modelIgnoresAllowPrefixRules mirrors Rust's AllowPrefixRules resolution
// (codex-rs/core/src/exec_policy/model_policy.rs and session/turn_context.rs,
// Rust e734a1a5c1): cyber-specialized models and models listed in
// auto_review.ignore_rules ignore saved allow-prefix rules, so every command
// approval is a one-time decision without a reusable policy amendment.
func (r *RuntimeRouter) modelIgnoresAllowPrefixRules(cfg *config.Config, modelID string) bool {
	modelID = strings.TrimSpace(modelID)
	if modelID != "" && cfg != nil && cfg.Requirements != nil && cfg.Requirements.AutoReview != nil {
		for _, model := range cfg.Requirements.AutoReview.IgnoreRules {
			if strings.TrimSpace(model) == modelID {
				return true
			}
		}
	}
	info := r.requireModels().Info(&model.ModelInfoReadParams{Model: modelID})
	return info != nil && info.ModelSpecialty == model.ModelSpecialtyCyber
}
func (r *RuntimeRouter) shellApprovalForTurn(threadID string, turnID string, ignoreAllowPrefixRules bool) tool.ShellApprovalFunc {
	return func(ctx context.Context, request *tool.ShellApprovalRequest) (tool.ShellApprovalDecision, error) {
		if request == nil || request.Request == nil {
			return tool.ShellApprovalDecision{}, nil
		}
		command := strings.TrimSpace(request.Request.HookCommand)
		invocation := request.Invocation
		itemID := ""
		if invocation != nil {
			itemID = strings.TrimSpace(invocation.CallID)
		}
		if itemID == "" {
			itemID = "command-" + safeIdentifier(turnID)
		}
		// Rust #58045: a managed checkpoint requires a fresh human decision, so it
		// must be detected before session-wide approval or hook allows can short
		// circuit it.
		humanReason, humanOnce := r.managedHumanApprovalCheckpoint(threadID, command)
		// Rust #67933: dropping the sandbox is a different authority than the approved
		// command, so the retry needs its own decision and its own approval id.
		sandboxRetry := request.Request.SandboxDenialRetry
		if humanOnce {
			if reason, rejected := r.humanApprovalRejectionForTurn(threadID, turnID); rejected {
				r.emitToolDecisionRecords(ctx, threadID, shellApprovalToolName(invocation), itemID,
					telemetry.ToolDecisionDenied, telemetry.ToolDecisionSourceUser)
				return tool.ShellApprovalDecision{DenyReason: reason}, nil
			}
		} else if !sandboxRetry && r.commandApprovalForSession(threadID, request.Request) {
			return tool.ShellApprovalDecision{Approved: true, AllowSession: true}, nil
		}
		userWaitOwner := r.userWaitTimingOwner(threadID, turnID, itemID)
		environmentID := firstNonEmpty(strings.TrimSpace(request.Request.UnifiedExecEnvironmentID), execserver.LocalEnvironmentID)
		cwd := strings.TrimSpace(request.Request.CWD)
		reason := strings.TrimSpace(request.Request.ApprovalReason)
		params := &CommandExecutionRequestApprovalParams{
			ThreadID:              strings.TrimSpace(threadID),
			TurnID:                strings.TrimSpace(turnID),
			ItemID:                itemID,
			StartedAtMS:           uint64(time.Now().UTC().UnixMilli()),
			EnvironmentID:         &environmentID,
			AdditionalPermissions: cloneAdditionalPermissionProfile(request.Request.AdditionalPermissions),
		}
		if command != "" {
			params.Command = &command
			params.CommandActions = []map[string]any{{"type": "unknown", "command": command}}
		}
		if cwd != "" {
			params.CWD = &cwd
		}
		if reason != "" {
			params.Reason = &reason
		}
		// Rust Session::request_approval: hooks decide first, before Guardian and
		// the user approval request. An allow approves the command; a deny
		// rejects it with the hook's message.
		if verdict, ok := r.permissionRequestHookVerdict(ctx, threadID, turnID, itemID, "Bash", nil, shellPermissionRequestToolInput(request.Request), localHookToolCWD(environmentID, cwd), environmentID); ok && verdict != nil {
			switch verdict.Kind {
			case HookPermissionRequestAllow:
				// A hook allow never satisfies a managed checkpoint.
				if !humanOnce {
					r.emitToolDecisionRecords(ctx, threadID, shellApprovalToolName(invocation), itemID,
						telemetry.ToolDecisionApproved, telemetry.ToolDecisionSourceConfig)
					return tool.ShellApprovalDecision{Approved: true}, nil
				}
			case HookPermissionRequestDeny:
				reason := ""
				if verdict.Message != nil {
					reason = strings.TrimSpace(*verdict.Message)
				}
				r.emitToolDecisionRecords(ctx, threadID, shellApprovalToolName(invocation), itemID,
					telemetry.ToolDecisionDenied, telemetry.ToolDecisionSourceConfig)
				return tool.ShellApprovalDecision{DenyReason: reason}, nil
			}
		}
		// Rust Session::request_approval: an auto-review turn routes the command
		// through the Guardian review, which replaces the user approval request.
		if reviewer := r.approvalsReviewerForTurn(threadID, turnID); !humanOnce && reviewer.RoutesToGuardian() {
			outcome := r.reviewApprovalWithGuardian(ctx, threadID, turnID, itemID, commandApprovalAction(request.Request))
			if outcome.Abort {
				r.emitToolDecisionRecords(ctx, threadID, shellApprovalToolName(invocation), itemID,
					telemetry.ToolDecisionAbort, telemetry.ToolDecisionSourceAutomatedReviewer)
				return tool.ShellApprovalDecision{}, fmt.Errorf("%s", outcome.DenyReason)
			}
			if outcome.Approved {
				r.emitToolDecisionRecords(ctx, threadID, shellApprovalToolName(invocation), itemID,
					telemetry.ToolDecisionApproved, telemetry.ToolDecisionSourceAutomatedReviewer)
				return tool.ShellApprovalDecision{Approved: true}, nil
			}
			if !outcome.AskUser {
				r.emitToolDecisionRecords(ctx, threadID, shellApprovalToolName(invocation), itemID,
					telemetry.ToolDecisionDenied, telemetry.ToolDecisionSourceAutomatedReviewer)
				return tool.ShellApprovalDecision{DenyReason: outcome.DenyReason}, nil
			}
		}
		// Rust #67933: a retry that removes the sandbox reviews the same command item
		// under its own approval id, so a late answer to the first prompt cannot
		// authorize it.
		if sandboxRetry && !humanOnce {
			approvalID := sandboxRetryApprovalPrefix + uuid.NewString()
			params.ApprovalID = &approvalID
		}
		if humanOnce {
			// Rust #58045: a managed checkpoint uses a unique approval id, keeps
			// its own reason, and never proposes reusable amendments or network
			// policy changes.
			approvalID := uuid.NewString()
			if sandboxRetry {
				approvalID = sandboxRetryApprovalPrefix + approvalID
			}
			params.Kind = ExecApprovalKindHumanCommand
			params.ApprovalID = &approvalID
			params.ProposedExecPolicyAmendment = nil
			params.NetworkApprovalContext = nil
			if humanReason != "" {
				params.Reason = &humanReason
			}
		} else {
			// Rust e734a1a5c1: cyber-specialized models and models listed in
			// auto_review.ignore_rules get one-time decisions without proposing reusable
			// exec-policy amendments.
			if !ignoreAllowPrefixRules {
				if amendment := commandExecutionProposedExecPolicyAmendment(request.Request.PrefixRule); len(amendment) > 0 {
					params.ProposedExecPolicyAmendment = amendment
				}
			}
		}
		params.AvailableDecisions = commandExecutionAvailableDecisions(params)
		// Rust #61841: the approval opens the command item when core has not
		// announced it yet, so a later turn transition can still close it.
		r.openCommandApprovalItem(threadID, turnID, params)
		userWait := r.startUserWaitTiming(threadID, turnID, userWaitOwner)
		defer userWait.End()
		var response CommandExecutionRequestApprovalResponse
		if err := r.requireServerRequests().Request(ctx, ServerRequestCommandExecutionApproval, params, &response); err != nil {
			if approvalTurnTransitioned(err) {
				// The thread moved to another turn, so this late approval no longer
				// has a client to answer it. Close the item the approval opened
				// with `declined` instead of leaving it in progress.
				r.completeCommandApprovalItemDeclined(threadID, turnID, params)
				return tool.ShellApprovalDecision{}, tool.ErrApprovalTurnTransition
			}
			r.completeCommandApprovalItemFailed(threadID, turnID, params)
			return tool.ShellApprovalDecision{}, err
		}
		// The user's answer is the final resolution
		// (ApprovalResolutionSource::User).
		r.emitToolDecisionRecords(ctx, threadID, shellApprovalToolName(invocation), itemID,
			commandExecutionApprovalToolDecision(response.Decision), telemetry.ToolDecisionSourceUser)
		if humanOnce {
			// Only accept, decline, and cancel are valid for a managed checkpoint;
			// anything else is denied (Rust PendingApproval::validate).
			switch approvalDecisionString(response.Decision) {
			case string(CommandExecutionApprovalAccept):
				return tool.ShellApprovalDecision{Approved: true}, nil
			case string(CommandExecutionApprovalDecline):
				return tool.ShellApprovalDecision{DenyReason: "rejected by user"}, nil
			case string(CommandExecutionApprovalCancel):
				if r.hasRuntimeThreadStore() {
					_, _ = r.interruptRuntimeTurn(threadID, turnID, nil, turnAbortReasonInterrupted)
				}
				return tool.ShellApprovalDecision{}, nil
			default:
				return tool.ShellApprovalDecision{DenyReason: "Managed command policy requires a one-time human approval."}, nil
			}
		}
		switch approvalDecisionString(response.Decision) {
		case string(CommandExecutionApprovalAccept):
			return tool.ShellApprovalDecision{Approved: true}, nil
		case string(CommandExecutionApprovalAcceptForSession):
			r.rememberCommandApprovalForSession(threadID, request.Request)
			return tool.ShellApprovalDecision{Approved: true, AllowSession: true}, nil
		case string(CommandExecutionApprovalAcceptWithExecpolicyAmendment):
			// Rust Session::resolve_exec_approval persists the amendment before
			// releasing the tool call; a failed write only warns and the
			// command still runs.
			if amendment := commandExecutionApprovalDecisionExecpolicyAmendment(response.Decision); len(amendment) > 0 {
				if err := r.persistExecPolicyAmendment(amendment); err != nil {
					r.notify(NotificationWarning, &WarningNotification{
						ThreadID: stringPtrIfNotEmpty(strings.TrimSpace(threadID)),
						Message:  "Failed to apply execpolicy amendment: " + err.Error(),
					})
				} else {
					// Rust 1bbfb5cfad: report the newly saved command prefix to
					// the model once after the tool completes instead of
					// re-injecting the full permissions instructions.
					r.rememberExecPolicyAmendmentSaved(threadID, turnID, amendment)
				}
			}
			return tool.ShellApprovalDecision{Approved: true}, nil
		case string(CommandExecutionApprovalApplyNetworkPolicyAmendment):
			// Rust Session::resolve_exec_approval persists the network policy
			// amendment and publishes it, so the decision also covers later
			// requests instead of only this command.
			amendment, ok := networkPolicyAmendmentFromDecision(response.Decision)
			if !ok {
				return tool.ShellApprovalDecision{}, nil
			}
			if r.networkApproval != nil {
				if err := r.networkApproval.applyCommandNetworkPolicyAmendment(threadID, amendment.Host, amendment.Action); err != nil {
					r.notify(NotificationWarning, &WarningNotification{
						ThreadID: stringPtrIfNotEmpty(strings.TrimSpace(threadID)),
						Message:  "Failed to apply network policy amendment: " + err.Error(),
					})
					return tool.ShellApprovalDecision{}, nil
				}
			}
			if amendment.Action == NetworkPolicyRuleAllow {
				return tool.ShellApprovalDecision{Approved: true}, nil
			}
			r.completeCommandApprovalItemDeclined(threadID, turnID, params)
			return tool.ShellApprovalDecision{}, nil
		case string(CommandExecutionApprovalCancel):
			// Rust Session::resolve_exec_approval aborts the turn on
			// ReviewDecision::Abort, which is what the menu's "No, and tell Codex
			// what to do differently" sends.
			r.completeCommandApprovalItemDeclined(threadID, turnID, params)
			if r.hasRuntimeThreadStore() {
				_, _ = r.interruptRuntimeTurn(threadID, turnID, nil, turnAbortReasonInterrupted)
			}
			return tool.ShellApprovalDecision{}, nil
		case string(CommandExecutionApprovalDecline):
			// Rust completes the approval-opened command item with Declined as
			// soon as the user rejects it (#61841).
			r.completeCommandApprovalItemDeclined(threadID, turnID, params)
			return tool.ShellApprovalDecision{}, nil
		default:
			r.completeCommandApprovalItemFailed(threadID, turnID, params)
			return tool.ShellApprovalDecision{}, nil
		}
	}
}

// persistExecPolicyAmendment mirrors Rust's
// Session::persist_execpolicy_amendment: the approved prefix is appended to
// $CODEX_HOME/rules/default.rules so it outlives the turn and the session.
func (r *RuntimeRouter) persistExecPolicyAmendment(prefix []string) error {
	if r == nil || r.services.Config == nil {
		return errors.New("codex home is not configured")
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		return errors.New("codex home is not configured")
	}
	return execpolicy.AppendAllowPrefixRule(execpolicy.DefaultPolicyPath(codexHome), prefix)
}

// shellApprovalToolName reports the tool the approval belongs to: the
// invocation's tool name, which Rust's ApprovalContext carries.
func shellApprovalToolName(invocation *tool.Invocation) tool.ToolName {
	if invocation == nil {
		return tool.ToolName{}
	}
	return invocation.ToolName
}

// commandExecutionApprovalToolDecision maps one command approval answer onto the
// opaque decision string Rust's ReviewDecision reports; an answer Go does not
// recognize reports nothing.
func commandExecutionApprovalToolDecision(raw any) string {
	switch decision := approvalDecisionString(raw); decision {
	case string(CommandExecutionApprovalAccept):
		return telemetry.ToolDecisionApproved
	case string(CommandExecutionApprovalAcceptForSession):
		return telemetry.ToolDecisionApprovedForSession
	case string(CommandExecutionApprovalAcceptWithExecpolicyAmendment):
		return telemetry.ToolDecisionApprovedWithAmendment
	case string(CommandExecutionApprovalDecline):
		return telemetry.ToolDecisionDenied
	case string(CommandExecutionApprovalCancel):
		return telemetry.ToolDecisionAbort
	case string(CommandExecutionApprovalApplyNetworkPolicyAmendment):
		if commandExecutionApprovalDecisionNetworkAction(raw) == string(NetworkPolicyRuleAllow) {
			return telemetry.ToolDecisionApprovedWithNetworkPolicyAllow
		}
		return telemetry.ToolDecisionDeniedWithNetworkPolicyDeny
	default:
		return ""
	}
}

func commandExecutionProposedExecPolicyAmendment(prefixRule []string) []string {
	out := make([]string, 0, len(prefixRule))
	for _, value := range prefixRule {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func (r *RuntimeRouter) applyPatchApprovalForTurn(threadID string, turnID string) tool.ApplyPatchApprovalFunc {
	return func(ctx context.Context, request *tool.ApplyPatchApprovalRequest) (tool.ApplyPatchApprovalDecision, error) {
		if request == nil {
			return tool.ApplyPatchApprovalDecision{}, nil
		}
		if r.fileChangeApprovalForSession(threadID) {
			return tool.ApplyPatchApprovalDecision{Approved: true, AllowSession: true}, nil
		}
		itemID := ""
		if request.Invocation != nil {
			itemID = strings.TrimSpace(request.Invocation.CallID)
		}
		if itemID == "" {
			itemID = "patch-" + safeIdentifier(turnID)
		}
		// Rust Session::request_approval: hooks decide first, before Guardian and
		// the user approval request.
		if verdict, ok := r.permissionRequestHookVerdict(ctx, threadID, turnID, itemID, "apply_patch", []string{"Write", "Edit"}, applyPatchPermissionRequestToolInput(request.Patch), nil, request.EnvironmentID); ok && verdict != nil {
			switch verdict.Kind {
			case HookPermissionRequestAllow:
				r.emitToolDecisionRecords(ctx, threadID, applyPatchApprovalToolName(request.Invocation), itemID,
					telemetry.ToolDecisionApproved, telemetry.ToolDecisionSourceConfig)
				return tool.ApplyPatchApprovalDecision{Approved: true}, nil
			case HookPermissionRequestDeny:
				reason := ""
				if verdict.Message != nil {
					reason = strings.TrimSpace(*verdict.Message)
				}
				r.emitToolDecisionRecords(ctx, threadID, applyPatchApprovalToolName(request.Invocation), itemID,
					telemetry.ToolDecisionDenied, telemetry.ToolDecisionSourceConfig)
				return tool.ApplyPatchApprovalDecision{DenyReason: reason}, nil
			}
		}
		// Rust Session::request_approval: an auto-review turn routes the patch
		// through the Guardian review, which replaces the user approval request.
		if reviewer := r.approvalsReviewerForTurn(threadID, turnID); reviewer.RoutesToGuardian() {
			outcome := r.reviewApprovalWithGuardian(ctx, threadID, turnID, itemID, applyPatchApprovalAction(request))
			if outcome.Abort {
				r.emitToolDecisionRecords(ctx, threadID, applyPatchApprovalToolName(request.Invocation), itemID,
					telemetry.ToolDecisionAbort, telemetry.ToolDecisionSourceAutomatedReviewer)
				return tool.ApplyPatchApprovalDecision{}, fmt.Errorf("%s", outcome.DenyReason)
			}
			if outcome.Approved {
				r.emitToolDecisionRecords(ctx, threadID, applyPatchApprovalToolName(request.Invocation), itemID,
					telemetry.ToolDecisionApproved, telemetry.ToolDecisionSourceAutomatedReviewer)
				return tool.ApplyPatchApprovalDecision{Approved: true}, nil
			}
			if !outcome.AskUser {
				r.emitToolDecisionRecords(ctx, threadID, applyPatchApprovalToolName(request.Invocation), itemID,
					telemetry.ToolDecisionDenied, telemetry.ToolDecisionSourceAutomatedReviewer)
				return tool.ApplyPatchApprovalDecision{DenyReason: outcome.DenyReason}, nil
			}
		}
		userWaitOwner := r.userWaitTimingOwner(threadID, turnID, itemID)
		params := &FileChangeRequestApprovalParams{
			ThreadID:    strings.TrimSpace(threadID),
			TurnID:      strings.TrimSpace(turnID),
			ItemID:      itemID,
			StartedAtMS: uint64(time.Now().UTC().UnixMilli()),
		}
		userWait := r.startUserWaitTiming(threadID, turnID, userWaitOwner)
		defer userWait.End()
		var response FileChangeRequestApprovalResponse
		if err := r.requireServerRequests().Request(ctx, ServerRequestFileChangeApproval, params, &response); err != nil {
			return tool.ApplyPatchApprovalDecision{}, err
		}
		r.emitToolDecisionRecords(ctx, threadID, applyPatchApprovalToolName(request.Invocation), itemID,
			fileChangeApprovalToolDecision(response.Decision), telemetry.ToolDecisionSourceUser)
		switch approvalDecisionString(response.Decision) {
		case string(FileChangeApprovalAccept):
			return tool.ApplyPatchApprovalDecision{Approved: true}, nil
		case string(FileChangeApprovalAcceptForSession):
			r.rememberFileChangeApprovalForSession(threadID)
			return tool.ApplyPatchApprovalDecision{Approved: true, AllowSession: true}, nil
		case string(FileChangeApprovalCancel):
			// Rust #59910: cancelling a file change approval aborts the turn that
			// issued it. The abort carries this approval's own turn id, so a
			// delayed cancellation can never interrupt a later turn.
			if r.hasRuntimeThreadStore() {
				_, _ = r.interruptRuntimeTurn(threadID, turnID, nil, turnAbortReasonInterrupted)
			}
			return tool.ApplyPatchApprovalDecision{}, nil
		default:
			return tool.ApplyPatchApprovalDecision{}, nil
		}
	}
}

// applyPatchApprovalToolName reports the tool a patch approval belongs to.
func applyPatchApprovalToolName(invocation *tool.Invocation) tool.ToolName {
	if invocation == nil {
		return tool.ToolName{}
	}
	return invocation.ToolName
}

// fileChangeApprovalToolDecision maps one file-change approval answer onto the
// opaque decision string Rust's ReviewDecision reports.
func fileChangeApprovalToolDecision(raw any) string {
	switch decision := approvalDecisionString(raw); decision {
	case string(FileChangeApprovalAccept):
		return telemetry.ToolDecisionApproved
	case string(FileChangeApprovalAcceptForSession):
		return telemetry.ToolDecisionApprovedForSession
	case string(FileChangeApprovalDecline):
		return telemetry.ToolDecisionDenied
	case string(FileChangeApprovalCancel):
		return telemetry.ToolDecisionAbort
	default:
		return ""
	}
}

func approvalDecisionString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(typed)
	case CommandExecutionApprovalDecision:
		return string(typed)
	case FileChangeApprovalDecision:
		return string(typed)
	default:
		if kind := commandExecutionApprovalDecisionObjectKind(typed); kind != "" {
			return kind
		}
		data, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		var text string
		if err := json.Unmarshal(data, &text); err == nil {
			return strings.TrimSpace(text)
		}
		var object map[string]any
		if err := json.Unmarshal(data, &object); err == nil {
			return commandExecutionApprovalDecisionMapKind(object)
		}
		return ""
	}
}

func commandExecutionApprovalDecisionObjectKind(value any) string {
	object, ok := commandExecutionApprovalDecisionObject(value)
	if !ok {
		return ""
	}
	return commandExecutionApprovalDecisionMapKind(object)
}

func commandExecutionApprovalDecisionMapKind(object map[string]any) string {
	if object == nil {
		return ""
	}
	if _, ok := object[string(CommandExecutionApprovalAcceptWithExecpolicyAmendment)]; ok {
		return string(CommandExecutionApprovalAcceptWithExecpolicyAmendment)
	}
	if _, ok := object[string(CommandExecutionApprovalApplyNetworkPolicyAmendment)]; ok {
		return string(CommandExecutionApprovalApplyNetworkPolicyAmendment)
	}
	return ""
}

func commandExecutionApprovalDecisionNetworkAction(value any) string {
	object, ok := commandExecutionApprovalDecisionObject(value)
	if !ok {
		return ""
	}
	payload, ok := object[string(CommandExecutionApprovalApplyNetworkPolicyAmendment)]
	if !ok || payload == nil {
		return ""
	}
	payloadMap, ok := commandExecutionApprovalDecisionObject(payload)
	if !ok {
		return ""
	}
	amendment := firstNonNil(payloadMap["network_policy_amendment"], payloadMap["networkPolicyAmendment"])
	amendmentMap, ok := commandExecutionApprovalDecisionObject(amendment)
	if !ok {
		return ""
	}
	return strings.TrimSpace(stringFromAny(amendmentMap["action"]))
}

func commandExecutionApprovalDecisionExecpolicyAmendment(value any) []string {
	object, ok := commandExecutionApprovalDecisionObject(value)
	if !ok {
		return nil
	}
	payload, ok := object[string(CommandExecutionApprovalAcceptWithExecpolicyAmendment)]
	if !ok || payload == nil {
		return nil
	}
	payloadMap, ok := commandExecutionApprovalDecisionObject(payload)
	if !ok {
		return nil
	}
	amendment := firstNonNil(payloadMap["execpolicy_amendment"], payloadMap["execpolicyAmendment"])
	if amendment == nil {
		return nil
	}
	if amendmentMap, ok := commandExecutionApprovalDecisionObject(amendment); ok {
		amendment = firstNonNil(amendmentMap["command"], amendmentMap["prefix_rule"], amendmentMap["prefixRule"])
	}
	if values, ok := amendment.([]string); ok {
		return append([]string(nil), values...)
	}
	if values, ok := amendment.([]any); ok {
		out := make([]string, 0, len(values))
		for _, value := range values {
			if token := strings.TrimSpace(stringFromAny(value)); token != "" {
				out = append(out, token)
			}
		}
		return out
	}
	return nil
}

func commandExecutionApprovalDecisionObject(value any) (map[string]any, bool) {
	switch typed := value.(type) {
	case map[string]any:
		return typed, true
	default:
		return nil, false
	}
}

func requestUserInputAvailableModesForTurn(cfg *config.Config) []string {
	if requestUserInputDefaultModeEnabled(cfg) {
		return []string{"Default", "Plan"}
	}
	return []string{"Plan"}
}

func requestUserInputDefaultModeEnabled(cfg *config.Config) bool {
	return cfg != nil && features.Enabled(cfg.FeatureSettings(), "default_mode_request_user_input")
}

func turnSandboxPermissionProfile(cfg *config.Config, cwd string, params *turn.TurnStartParams) (*config.SandboxPermissionProfileResolution, error) {
	// Rust TurnContext::permission_profile (#46568): the primary selected
	// environment's own profile wins over the thread defaults (including an
	// explicit turn sandbox policy, which lands in the thread config).
	if resolution := turnEnvironmentSelectionPermissionProfileResolution(params); resolution != nil {
		return resolution, nil
	}
	return threadDefaultSandboxPermissionProfile(cfg, cwd, params)
}

// threadDefaultSandboxPermissionProfile resolves the thread-level profile for a
// turn: an explicit turn sandbox policy wins, otherwise the configured profile.
// The profile is materialized with the captured primary selection's workspace
// roots, so a starting or failed attachment still anchors project-root
// restrictions at its workspace (Rust #46568).
func threadDefaultSandboxPermissionProfile(cfg *config.Config, cwd string, params *turn.TurnStartParams) (*config.SandboxPermissionProfileResolution, error) {
	return threadDefaultSandboxPermissionProfileWithRoots(cfg, cwd, params, turnEnvironmentWorkspaceRoots(params, cwd))
}

// threadDefaultSandboxPermissionProfileWithRoots materializes the thread
// defaults with an explicit environment's captured workspace roots. Rust's
// TurnEnvironment::permission_profile_with_workspace_roots uses the same
// fallback for each selected environment (#61494).
func threadDefaultSandboxPermissionProfileWithRoots(cfg *config.Config, cwd string, params *turn.TurnStartParams, workspaceRoots []string) (*config.SandboxPermissionProfileResolution, error) {
	if params != nil && turnStartSandboxPolicyPresent(params.SandboxPolicy) {
		profileID, profile, err := turnSandboxPolicyPermissionProfile(params.SandboxPolicy)
		if err != nil {
			return nil, err
		}
		raw, err := sandbox.RuntimePermissionProfileJSON(*profile)
		if err != nil {
			return nil, err
		}
		return &config.SandboxPermissionProfileResolution{ID: profileID, Profile: profile, ProfileJSON: raw}, nil
	}
	profileID := ""
	if params != nil && params.Permissions != nil {
		profileID = strings.TrimSpace(*params.Permissions)
	}
	if cfg == nil {
		return nil, nil
	}
	// Requirements can constrain the selected name as well as its grants.
	// Re-resolve through the policy-aware path whenever requirements exist.
	if params != nil && params.InheritedPermissionProfileJSON != "" && params.InheritedPermissionProfileID == profileID && cfg.Requirements == nil &&
		params.InheritedPermissionProfileCWD == cwd && len(params.Environments) == 0 &&
		slices.Equal(params.InheritedPermissionProfileRoots, params.RuntimeWorkspaceRoots) {
		profile, err := sandbox.ParseRuntimePermissionProfileJSON(params.InheritedPermissionProfileJSON)
		if err != nil {
			return nil, fmt.Errorf("invalid inherited permission profile: %w", err)
		}
		return &config.SandboxPermissionProfileResolution{ID: profileID, Profile: profile, ProfileJSON: params.InheritedPermissionProfileJSON}, nil
	}
	if params != nil && params.Permissions == nil {
		if restored, ok := restoredPermissionProfileResolution(cfg, cwd, workspaceRoots, params.PersistedPermissionProfile); ok {
			return restored, nil
		}
	}
	// Rust TurnContext::permission_profile_for_environments (#46568): the thread
	// defaults are materialized with the captured primary selection's workspace
	// roots, including while the attachment is starting or after it failed.
	return cfg.ResolveSandboxPermissionProfileWithWorkspaceRoots(profileID, cwd, workspaceRoots)
}

func turnSandboxPolicyPermissionProfile(raw any) (string, *sandbox.PermissionProfile, error) {
	policy, err := parseTurnSandboxPolicy(raw)
	if err != nil {
		return "", nil, err
	}
	if policy == nil {
		return "", nil, nil
	}
	if err := validateHostAbsoluteWritableRoots(policy); err != nil {
		return "", nil, err
	}
	switch policy.Kind {
	case sandbox.SandboxDangerFullAccess:
		profile := sandbox.FullAccessPermissionProfile()
		return sandbox.BuiltInPermissionProfileDangerFullAccess, &profile, nil
	case sandbox.SandboxReadOnly:
		profile := sandbox.PermissionProfile{SandboxPolicy: policy, NetworkEnabled: policy.HasFullNetworkAccess()}
		return sandbox.BuiltInPermissionProfileReadOnly, &profile, nil
	case sandbox.SandboxWorkspaceWrite, "":
		policy.Kind = sandbox.SandboxWorkspaceWrite
		profile := sandbox.PermissionProfile{SandboxPolicy: policy, NetworkEnabled: policy.HasFullNetworkAccess()}
		return sandbox.BuiltInPermissionProfileWorkspace, &profile, nil
	default:
		profile := sandbox.PermissionProfile{SandboxPolicy: policy, NetworkEnabled: policy.HasFullNetworkAccess()}
		return string(policy.Kind), &profile, nil
	}
}

// validateRuntimeWorkspaceRootsOnHost mirrors Rust #62377: thread start,
// resume, and fork keep runtime workspace roots as native path strings on the
// wire, and the server validates every root with its own path rules.
func validateRuntimeWorkspaceRootsOnHost(roots []string) error {
	for _, root := range roots {
		if !filepath.IsAbs(strings.TrimSpace(root)) {
			return jsonRPCInvalidRequest(fmt.Sprintf("invalid runtimeWorkspaceRoots: path is not absolute: %s", root))
		}
	}
	return nil
}

// validateHostAbsoluteWritableRoots mirrors Rust #62376: a policy supplied
// over the wire keeps its writable roots as path strings, and the host checks
// each one with its own path rules before enforcing the policy. A root from
// another platform therefore fails here instead of being resolved relative to
// the wrong working directory.
func validateHostAbsoluteWritableRoots(policy *sandbox.SandboxPolicy) error {
	if policy == nil {
		return nil
	}
	for _, root := range policy.WritableRoots {
		if !filepath.IsAbs(root) {
			return fmt.Errorf("writable root is not absolute: %s", root)
		}
	}
	return nil
}

func parseTurnSandboxPolicy(raw any) (*sandbox.SandboxPolicy, error) {
	switch value := raw.(type) {
	case nil:
		return nil, nil
	case *sandbox.SandboxPolicy:
		if value == nil {
			return nil, nil
		}
		clone := *value
		clone.WritableRoots = append([]string(nil), value.WritableRoots...)
		return &clone, nil
	case sandbox.SandboxPolicy:
		clone := value
		clone.WritableRoots = append([]string(nil), value.WritableRoots...)
		return &clone, nil
	case string:
		mode, err := sandbox.ParseSandboxMode(value)
		if err != nil {
			return nil, err
		}
		return sandbox.SandboxPolicyFromMode(mode)
	case map[string]any:
		if mode := turnSandboxPolicyMode(value); mode != "" {
			normalized := make(map[string]any, len(value)+1)
			for key, entry := range value {
				normalized[key] = entry
			}
			if _, ok := normalized["type"]; !ok {
				normalized["type"] = mode
			}
			raw = normalized
		}
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var policy sandbox.SandboxPolicy
	if err := json.Unmarshal(data, &policy); err != nil {
		return nil, err
	}
	return &policy, nil
}

func turnSandboxPolicyMode(values map[string]any) string {
	for _, key := range []string{"mode", "sandboxMode", "sandbox_mode"} {
		if value, ok := values[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (r *RuntimeRouter) mcpRuntimeInputsForTurn(threadID string, cfg *config.Config) ([]mcp.RuntimeToolInfo, []mcp.RuntimeConnector) {
	return r.mcpRuntimeInputsForService(threadID, cfg, r.mcpServiceForThread(threadID, cfg))
}

func (r *RuntimeRouter) mcpRuntimeInputsForService(threadID string, cfg *config.Config, service *mcp.MCPService) ([]mcp.RuntimeToolInfo, []mcp.RuntimeConnector) {
	return r.mcpRuntimeInputsForServiceWithRequired(threadID, cfg, service, nil)
}

func (r *RuntimeRouter) mcpRuntimeInputsForServiceWithRequired(threadID string, cfg *config.Config, service *mcp.MCPService, requiredServers []string) ([]mcp.RuntimeToolInfo, []mcp.RuntimeConnector) {
	return r.mcpRuntimeInputsForServiceWithRequirements(threadID, cfg, service, requiredServers, nil)
}

func (r *RuntimeRouter) mcpRuntimeInputsForServiceWithRequirements(threadID string, cfg *config.Config, service *mcp.MCPService, requiredServers []string, requiredPlugins []string) ([]mcp.RuntimeToolInfo, []mcp.RuntimeConnector) {
	tools, connectors, _ := r.mcpRuntimeInputsForServiceWithRequirementsAndBinding(threadID, cfg, service, requiredServers, requiredPlugins)
	return tools, connectors
}

func (r *RuntimeRouter) mcpRuntimeInputsForServiceWithRequirementsAndBinding(threadID string, cfg *config.Config, service *mcp.MCPService, requiredServers []string, requiredPlugins []string) ([]mcp.RuntimeToolInfo, []mcp.RuntimeConnector, *mcp.Binding) {
	if r == nil || service == nil {
		return nil, nil, nil
	}
	// Rust #41199: the optional MCP startup grace is configurable; a zero value
	// disables the shared grace (servers wait for their own startup timeout).
	optionalStartupGrace := config.DefaultMCPOptionalStartupGrace
	if cfg != nil {
		optionalStartupGrace = cfg.MCPOptionalStartupGrace()
	}
	response, err := service.ListStatusChecked(&mcp.MCPListServerStatusParams{
		ThreadID:             stringPtrIfNotEmpty(strings.TrimSpace(threadID)),
		Detail:               &mcp.MCPServerStatusDetail{Mode: mcp.MCPServerStatusDetailToolsAndAuthOnly},
		RequiredServers:      append([]string(nil), requiredServers...),
		RequiredPlugins:      append([]string(nil), requiredPlugins...),
		NonBlockingOptional:  true,
		OptionalStartupGrace: optionalStartupGrace,
	})
	if err != nil || response == nil {
		return nil, nil, nil
	}
	binding := service.CaptureBinding(response.Data)
	tools := mcp.RuntimeToolsFromStatuses(response.Data)
	if len(tools) == 0 {
		return nil, nil, binding
	}
	if cfg != nil {
		for i := range tools {
			tools[i].OmitLegacyPrefix = cfg.OmitLegacyMCPToolPrefix(tools[i].ServerName)
		}
	}
	tools = r.annotateRuntimeMCPToolsWithPluginSources(tools)
	tools = filterCodexAppsRuntimeTools(tools, cfg)
	return tools, r.mcpRuntimeConnectorsForTurn(threadID, cfg), binding
}

// filterCodexAppsRuntimeTools ports Rust
// mcp_tool_exposure::filter_codex_apps_mcp_tools: a Codex Apps tool is exposed
// to the model only when it is model-visible, carries a connector id, and
// satisfies the app configuration's enablement policy (destructive/open-world
// hints included). Non-app tools are untouched.
func filterCodexAppsRuntimeTools(tools []mcp.RuntimeToolInfo, cfg *config.Config) []mcp.RuntimeToolInfo {
	if len(tools) == 0 {
		return tools
	}
	var evaluator *apps.AppToolPolicyEvaluator
	if cfg != nil {
		evaluator = apps.NewAppToolPolicyEvaluatorWithRequirements(
			apps.AppsConfigFromValues(cfg.Values),
			appsRequirementsForConfig(cfg),
		)
	}
	filtered := make([]mcp.RuntimeToolInfo, 0, len(tools))
	for _, tool := range tools {
		if !mcp.IsCodexAppsMCPServerName(tool.ServerName) {
			filtered = append(filtered, tool)
			continue
		}
		if !(&tool).IsModelVisible() {
			continue
		}
		connectorID := strings.TrimSpace(tool.ConnectorID)
		if connectorID == "" {
			continue
		}
		if !codexAppsToolPolicyAllows(&tool, evaluator) {
			continue
		}
		if isRegisteredSearchWebRunTool(&tool) {
			if err := checkSearchWebRunPolicy(cfg); err != nil {
				continue
			}
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

func (r *RuntimeRouter) requiredMCPServersForTurn(threadID string, cfg *config.Config, params *turn.TurnStartParams) []string {
	required := map[string]bool{}
	add := func(values ...string) {
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				required[value] = true
			}
		}
	}
	if params != nil {
		add(mcpServerNamesFromTurnText(params.Prompt)...)
		for _, input := range params.Input {
			if strings.EqualFold(strings.TrimSpace(input.Type), "mention") {
				add(mcpServerNameFromMentionPath(input.Path))
			}
			add(mcpServerNamesFromTurnText(input.Text)...)
			if strings.EqualFold(strings.TrimSpace(input.Type), "skill") && strings.HasPrefix(strings.TrimSpace(input.Path), "skill://") {
				add(mcp.RuntimeCodexAppsMCPServerName)
			}
		}
	}

	capabilities := []plugin.CapabilitySummary(nil)
	if r != nil && r.services.Plugins != nil {
		capabilities = r.pluginCapabilitiesForThread(threadID)
		for _, capability := range plugin.CollectExplicitPluginMentions(pluginUserInputFromTurn(params), capabilities) {
			add(capability.MCPServers...)
		}
	}

	metadata := r.skillMetadataForMCPRequirements(threadID, cfg, params)
	selected := promptctx.CollectExplicitSkillMentions(&promptctx.ExplicitSkillMentionOptions{
		Inputs: skillMentionInputsFromTurn(params), Skills: metadata,
	})
	for _, skill := range selected {
		for _, dependency := range skill.Dependencies {
			if strings.EqualFold(strings.TrimSpace(dependency.Type), "mcp") {
				add(dependency.Value)
			}
		}
		if strings.EqualFold(strings.TrimSpace(skill.AuthorityKind), "orchestrator") {
			add(mcp.RuntimeCodexAppsMCPServerName)
		}
		for _, capability := range capabilities {
			if skill.PluginID == capability.ConfigName || skill.RemotePluginID == capability.RemotePluginID {
				add(capability.MCPServers...)
			}
		}
	}

	out := make([]string, 0, len(required))
	for name := range required {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// requiredPluginsForTurn returns the exact plugin IDs explicitly mentioned in
// the turn input. These IDs are resolved against selected-plugin MCP servers
// during catalog capture so a user-mentioned plugin finishes startup even when
// its server names are not yet known from the loaded plugin capabilities.
func (r *RuntimeRouter) requiredPluginsForTurn(threadID string, cfg *config.Config, params *turn.TurnStartParams) []string {
	if r == nil || r.services.Plugins == nil {
		return nil
	}
	if params == nil {
		return nil
	}
	mentioned := plugin.CollectExplicitPluginIDs(pluginUserInputFromTurn(params))
	if len(mentioned) == 0 {
		return nil
	}
	out := make([]string, 0, len(mentioned))
	for id := range mentioned {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func (r *RuntimeRouter) skillMetadataForMCPRequirements(threadID string, cfg *config.Config, params *turn.TurnStartParams) []promptctx.InstructionsSkillMetadata {
	if r == nil || r.services.Skills == nil {
		return nil
	}
	listParams := &SkillsListParams{}
	if params != nil {
		sessionConfig := &config.Config{Values: map[string]any{}}
		applyRuntimeConfigOverrides(sessionConfig, turnConfigOverrides(params))
		listParams.Config = skillConfigEntriesFromValues(sessionConfig.Values)
		if cwd := turnCWD(params); cwd != "" {
			listParams.CWDs = []string{cwd}
		}
		listParams.FileSystem = r.skillFileSystemForTurn(cfg, params)
	}
	// Rust #40631: host and plugin skill discovery is skipped when the feature
	// is enabled and no extension requires host-owned skills.
	skipHostSkillDiscovery := cfg != nil &&
		features.Enabled(cfg.FeatureSettings(), "skip_host_skill_discovery") &&
		!requiresHostSkillDiscovery(r.services.SkillInvocationContributors)
	var entries []SkillsListEntry
	systemRoot := ""
	systemRootTimedOut := false
	var configEntries []ConfigEntry
	if !skipHostSkillDiscovery {
		response, err := r.services.Skills.List(listParams)
		if err != nil || response == nil {
			return nil
		}
		entries = cloneSkills(response.Skills)
		systemRoot = response.SystemRoot
		systemRootTimedOut = response.SystemRootTimedOut
		configEntries = cloneConfigEntries(response.effectiveConfig)
	}
	if !skipHostSkillDiscovery && (r.services.WorkspaceCodexPluginsEnabled == nil || *r.services.WorkspaceCodexPluginsEnabled) {
		if pluginEntries, pluginErr := r.pluginSkillEntriesForRuntime(threadID); pluginErr == nil {
			if pluginEntries, pluginErr = r.services.Skills.applyConfigEntries(pluginEntries, listParams.Config); pluginErr == nil {
				entries = append(entries, pluginEntries...)
			}
		}
	}
	entries = dedupBundledAndHostedSkills(entries, configEntries, systemRoot, systemRootTimedOut)
	if capabilityEntries, _, capabilityErr := r.selectedCapabilitySkillEntriesForRuntime(threadID); capabilityErr == nil {
		if capabilityEntries, capabilityErr = r.services.Skills.applyConfigEntries(capabilityEntries, listParams.Config); capabilityErr == nil {
			entries = append(entries, capabilityEntries...)
		}
	}
	metadata := promptSkillMetadataFromEntries(entries)
	custom, _ := r.customSkillMetadataForRuntime(context.Background(), "")
	return append(metadata, custom...)
}

func mcpServerNamesFromTurnText(text string) []string {
	const prefix = "mcp://"
	out := []string{}
	for remaining := text; ; {
		index := strings.Index(remaining, prefix)
		if index < 0 {
			break
		}
		remaining = remaining[index+len(prefix):]
		end := strings.IndexFunc(remaining, func(character rune) bool {
			return character == '/' || character == '\\' || character == ')' || character == ']' || character == '}' || character == '>' || character == '"' || character == '\'' || character == '`' || character == ',' || character == ';' || character == ':' || character == '?' || character == '#' || character == '&' || character == '=' || character == ' ' || character == '\t' || character == '\r' || character == '\n'
		})
		name := remaining
		if end >= 0 {
			name = remaining[:end]
			remaining = remaining[end:]
		} else {
			remaining = ""
		}
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
		if remaining == "" {
			break
		}
	}
	return out
}

func mcpServerNameFromMentionPath(path string) string {
	path = strings.TrimSpace(path)
	if !strings.HasPrefix(path, "mcp://") {
		return ""
	}
	names := mcpServerNamesFromTurnText(path)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func (r *RuntimeRouter) mcpRuntimeConnectorsForTurn(threadID string, cfg *config.Config) []mcp.RuntimeConnector {
	if r == nil {
		return nil
	}
	appsByID := r.appsForExplicitMentions(threadID, cfg)
	if len(appsByID) == 0 {
		return nil
	}
	ids := make([]string, 0, len(appsByID))
	for id := range appsByID {
		if strings.TrimSpace(id) != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	connectors := make([]mcp.RuntimeConnector, 0, len(ids))
	for _, id := range ids {
		app := appsByID[id]
		connectors = append(connectors, mcp.RuntimeConnector{
			ID:      id,
			Name:    firstNonEmpty(strings.TrimSpace(app.Name), id),
			Enabled: appEnabledForRuntime(&app),
		})
	}
	return connectors
}

func (r *RuntimeRouter) annotateRuntimeMCPToolsWithPluginSources(tools []mcp.RuntimeToolInfo) []mcp.RuntimeToolInfo {
	if len(tools) == 0 {
		return nil
	}
	out := make([]mcp.RuntimeToolInfo, len(tools))
	copy(out, tools)
	var provenance *mcp.ConnectorPluginProvenance
	if r != nil && r.services.Plugins != nil {
		provenance = mcp.NewConnectorPluginProvenance()
		for _, connector := range appPluginConnectorsFromCapabilities(r.services.Plugins.EnabledCapabilities()) {
			provenance.Add(connector.ID, connector.PluginDisplayName)
		}
	}
	for i := range out {
		if out[i].ServerName != mcp.RuntimeCodexAppsMCPServerName || strings.TrimSpace(out[i].ConnectorID) == "" {
			continue
		}
		var provenanceNames []string
		if provenance != nil {
			provenanceNames = provenance.Names(out[i].ConnectorID)
		}
		names := mergeRuntimePluginDisplayNames(out[i].PluginDisplayNames, provenanceNames)
		mcp.AnnotateRuntimeToolWithPluginProvenance(&out[i], names)
	}
	return out
}

func mergeRuntimePluginDisplayNames(left []string, right []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(left)+len(right))
	for _, value := range append(append([]string(nil), left...), right...) {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func (r *RuntimeRouter) contextStatusForThread(threadID string) func() compact.TokenStatus {
	return func() compact.TokenStatus {
		if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || strings.TrimSpace(threadID) == "" {
			return compact.TokenStatus{}
		}
		record, err := r.threadRecord(session.ThreadID(threadID), true, false)
		if err != nil || record == nil {
			return compact.TokenStatus{}
		}
		return compactTokenStatusFromMetadata(record.Metadata.Extra)
	}
}

// newContextWindowRequesterForTurn mirrors Rust's Feature::TokenBudget gate for
// the new_context tool: the model can request a fresh context window only when
// the token-budget feature is enabled for the turn.
func (r *RuntimeRouter) newContextWindowRequesterForTurn(threadID string, cfg *config.Config) func() error {
	if r == nil || cfg == nil || (!features.Enabled(cfg.FeatureSettings(), "token_budget") && !r.experimentalContextManagementEligible(cfg, nil)) {
		return nil
	}
	return func() error {
		// Rust new_context_window.rs consults
		// `Session::allows_auto_compaction()` before requesting a reset, so a
		// thread that disables automatic compaction refuses the tool (#65473).
		if !r.allowsAutoCompactionForThread(threadID) {
			return errors.New(newContextWindowDisabledMessage)
		}
		r.requestNewContextWindow(threadID)
		return nil
	}
}

func (r *RuntimeRouter) requestNewContextWindow(threadID string) {
	if r == nil {
		return
	}
	r.newContextWindowMu.Lock()
	defer r.newContextWindowMu.Unlock()
	if r.newContextWindowReq == nil {
		r.newContextWindowReq = map[string]bool{}
	}
	r.newContextWindowReq[threadID] = true
}

func (r *RuntimeRouter) takeNewContextWindowRequest(threadID string) bool {
	if r == nil {
		return false
	}
	r.newContextWindowMu.Lock()
	defer r.newContextWindowMu.Unlock()
	requested := r.newContextWindowReq[threadID]
	delete(r.newContextWindowReq, threadID)
	return requested
}

// contextWindowIDForThread returns the stable model-visible context window ID
// for a thread, creating it on first use (#39847). It advances after compaction.
func (r *RuntimeRouter) contextWindowIDForThread(threadID string) string {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return ""
	}
	r.contextWindowMu.Lock()
	defer r.contextWindowMu.Unlock()
	if r.contextWindowIDs == nil {
		r.contextWindowIDs = map[string]string{}
	}
	if id := r.contextWindowIDs[threadID]; id != "" {
		return id
	}
	id := newContextWindowID()
	r.contextWindowIDs[threadID] = id
	if r.firstContextWindowIDs == nil {
		r.firstContextWindowIDs = map[string]string{}
	}
	if r.firstContextWindowIDs[threadID] == "" {
		r.firstContextWindowIDs[threadID] = id
	}
	return id
}

// autoCompactWindowIDs is the thread's context-window lineage. Rust keeps the
// first, previous, and current IDs in AutoCompactWindowIds so every context
// window can identify itself and the windows it descended from.
type autoCompactWindowIDs struct {
	First    string
	Previous string
	Current  string
}

// autoCompactWindowIDsForThread returns the thread's context-window lineage,
// initializing the first ID together with the current one on first use.
func (r *RuntimeRouter) autoCompactWindowIDsForThread(threadID string) autoCompactWindowIDs {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return autoCompactWindowIDs{}
	}
	r.contextWindowMu.Lock()
	defer r.contextWindowMu.Unlock()
	if r.contextWindowIDs == nil {
		r.contextWindowIDs = map[string]string{}
	}
	current := r.contextWindowIDs[threadID]
	if current == "" {
		current = newContextWindowID()
		r.contextWindowIDs[threadID] = current
	}
	if r.firstContextWindowIDs == nil {
		r.firstContextWindowIDs = map[string]string{}
	}
	first := r.firstContextWindowIDs[threadID]
	if first == "" {
		first = current
		r.firstContextWindowIDs[threadID] = first
	}
	return autoCompactWindowIDs{
		First:    first,
		Previous: r.previousContextWindowIDs[threadID],
		Current:  current,
	}
}

// windowNumberForThread returns the zero-based context window number for a
// thread, creating it at 0 on first use and advancing on compaction (Rust
// #40987 Track window and fork positions in turn metadata).
func (r *RuntimeRouter) windowNumberForThread(threadID string) uint64 {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return 0
	}
	r.contextWindowMu.Lock()
	defer r.contextWindowMu.Unlock()
	if r.windowNumbers == nil {
		r.windowNumbers = map[string]uint64{}
	}
	return r.windowNumbers[threadID]
}

// windowIDForThread reports the thread's current conversation window identity
// (`{thread_id}:{window_number}`), the value every Responses request reports as
// `x-codex-window-id` and the MCP request metadata repeats as `windowId` (Rust
// Session::current_window_id).
func (r *RuntimeRouter) windowIDForThread(threadID string) string {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return ""
	}
	return turn.ConversationWindowID(threadID, r.windowNumberForThread(threadID))
}

func uint64PtrAppserver(value uint64) *uint64 {
	return &value
}

// advanceWindowNumber increments a thread's context window number after
// compaction, mirroring Rust window advancement (#40987).
func (r *RuntimeRouter) advanceWindowNumber(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	r.contextWindowMu.Lock()
	defer r.contextWindowMu.Unlock()
	if r.windowNumbers == nil {
		r.windowNumbers = map[string]uint64{}
	}
	r.windowNumbers[threadID]++
}

// advanceContextWindowID regenerates a thread's context window ID after
// compaction, mirroring Rust #39847 where the ID advances on compaction.
func (r *RuntimeRouter) advanceContextWindowID(threadID string) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	r.contextWindowMu.Lock()
	defer r.contextWindowMu.Unlock()
	if r.contextWindowIDs == nil {
		r.contextWindowIDs = map[string]string{}
	}
	previous := r.contextWindowIDs[threadID]
	if previous == "" {
		previous = newContextWindowID()
	}
	if r.firstContextWindowIDs == nil {
		r.firstContextWindowIDs = map[string]string{}
	}
	if r.firstContextWindowIDs[threadID] == "" {
		r.firstContextWindowIDs[threadID] = previous
	}
	if r.previousContextWindowIDs == nil {
		r.previousContextWindowIDs = map[string]string{}
	}
	r.previousContextWindowIDs[threadID] = previous
	r.contextWindowIDs[threadID] = newContextWindowID()
}

// newContextWindowID mints a UUIDv7 context window identity (Rust #59328
// ContextWindowId::new_uuid_v7).
func newContextWindowID() string {
	return protocol.NewContextWindowID().String()
}

// restoreConversationWindow loads a thread's persisted conversation window once.
// Rust stamps the new window number and ids on the compacted item and restores
// them when the thread resumes (`restore_auto_compact_window`), so a reopened
// thread keeps reporting the window its last compaction started; Go persisted the
// same pair on the record (see compactThreadWithHistory). A window already known
// to this process is never overwritten.
func (r *RuntimeRouter) restoreConversationWindow(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return
	}
	r.contextWindowMu.Lock()
	if r.restoredWindows == nil {
		r.restoredWindows = map[string]bool{}
	}
	if r.restoredWindows[threadID] {
		r.contextWindowMu.Unlock()
		return
	}
	r.restoredWindows[threadID] = true
	r.contextWindowMu.Unlock()

	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || len(record.Metadata.Extra) == 0 {
		return
	}
	extra := record.Metadata.Extra
	number, hasNumber := extra["auto_compact_window_number"]
	windowID, _ := extra["auto_compact_context_window_id"].(string)
	windowID = strings.TrimSpace(windowID)
	firstWindowID, _ := extra["auto_compact_first_context_window_id"].(string)
	firstWindowID = strings.TrimSpace(firstWindowID)
	previousWindowID, _ := extra["auto_compact_previous_context_window_id"].(string)
	previousWindowID = strings.TrimSpace(previousWindowID)
	if !hasNumber && windowID == "" {
		return
	}
	r.contextWindowMu.Lock()
	defer r.contextWindowMu.Unlock()
	if r.windowNumbers == nil {
		r.windowNumbers = map[string]uint64{}
	}
	if restored, err := strconv.ParseUint(strings.TrimSpace(fmt.Sprint(number)), 10, 64); err == nil {
		if _, known := r.windowNumbers[threadID]; !known {
			r.windowNumbers[threadID] = restored
		}
	}
	// Rust #59328: persisted ids outside the UUIDv7 format are ignored, so a
	// legacy value cannot pin the resumed thread to an unsupported identity.
	if parsed, ok := protocol.ParseContextWindowID(windowID); ok {
		if r.contextWindowIDs == nil {
			r.contextWindowIDs = map[string]string{}
		}
		if r.contextWindowIDs[threadID] == "" {
			r.contextWindowIDs[threadID] = parsed.String()
		}
		if r.firstContextWindowIDs == nil {
			r.firstContextWindowIDs = map[string]string{}
		}
		if r.firstContextWindowIDs[threadID] == "" {
			if parsedFirst, firstOK := protocol.ParseContextWindowID(firstWindowID); firstOK {
				r.firstContextWindowIDs[threadID] = parsedFirst.String()
			} else {
				r.firstContextWindowIDs[threadID] = parsed.String()
			}
		}
		if parsedPrevious, previousOK := protocol.ParseContextWindowID(previousWindowID); previousOK {
			if r.previousContextWindowIDs == nil {
				r.previousContextWindowIDs = map[string]string{}
			}
			if r.previousContextWindowIDs[threadID] == "" {
				r.previousContextWindowIDs[threadID] = parsedPrevious.String()
			}
		}
	}
}

// userInputCallIDResponderForTurn reports the user-facing wait with the calling
// tool's ID so critical-path capture charges it as user_wait (Rust #57207).
func (r *RuntimeRouter) userInputCallIDResponderForTurn(threadID string, turnID string) tool.UserInputCallIDResponder {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	return func(ctx context.Context, callID string, args *tool.RequestUserInputArgs) (*tool.UserInputResponse, error) {
		if r == nil {
			return nil, fmt.Errorf("%w: runtime router is nil", ErrInvalidRequest)
		}
		if threadID == "" {
			return nil, fmt.Errorf("%w: threadId is required", ErrInvalidRequest)
		}
		// Rust #57207: retain the invocation identity before request
		// preparation can suspend.
		userWaitOwner := r.userWaitTimingOwner(threadID, turnID, callID)
		if err := args.Normalize(); err != nil {
			return nil, err
		}
		// Rust TurnMetadataState::mark_user_input_requested_during_turn: the MCP
		// metadata reports that the model asked the user for input this turn.
		r.markTurnUserInputRequested(threadID, turnID)
		guard, notification := r.requireThreadStatus().NoteUserInputRequestedWithNotification(threadID)
		r.notifyThreadStatus(notification)
		defer func() {
			r.notifyThreadStatus(guard.Release())
		}()

		params := toolRequestUserInputParamsFromArgs(threadID, turnID, args)
		userWait := r.startUserWaitTiming(threadID, turnID, userWaitOwner)
		defer userWait.End()
		var response ToolRequestUserInputResponse
		if err := r.requireServerRequests().Request(ctx, ServerRequestToolUserInput, params, &response); err != nil {
			return nil, err
		}
		return toolUserInputResponseToToolResponse(&response), nil
	}
}

// userWaitTimingOwner retains the invoking tool's timing guard before request
// preparation can block, so an interactive wait is charged to the tool that
// triggered it (Rust #57207). It returns nil when critical-path capture is off
// or the call cannot be attributed.
func (r *RuntimeRouter) userWaitTimingOwner(threadID string, turnID string, callID string) *tooltiming.ToolGuard {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil
	}
	active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
	if active == nil || active.Timing == nil || !active.Timing.CriticalPathCaptureEnabled() {
		return nil
	}
	return active.Timing.DirectToolTimings().OwnerForTurn(callID, turnID)
}

// invalidateTurnCriticalPath drops the turn's captured path when a wait cannot
// be attributed to a direct tool invocation (Rust #57207) and records why
// (Rust #62357).
func (r *RuntimeRouter) invalidateTurnCriticalPath(threadID string, turnID string, reason string) {
	active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID))
	if active == nil || active.Timing == nil || !active.Timing.CriticalPathCaptureEnabled() {
		return
	}
	active.Timing.InvalidateCriticalPath(reason)
}

// startUserWaitTiming brackets the user-facing wait. A wait whose owner cannot
// be resolved invalidates the turn's capture instead of charging an unrelated
// call (Rust #57207).
func (r *RuntimeRouter) startUserWaitTiming(threadID string, turnID string, owner *tooltiming.ToolGuard) *tooltiming.BlockingGuard {
	active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID))
	if active == nil || active.Timing == nil || !active.Timing.CriticalPathCaptureEnabled() {
		return nil
	}
	guard := owner.StartUserWait()
	if guard == nil {
		active.Timing.InvalidateCriticalPath(turn.CriticalPathReasonUnattributedUserWait)
	}
	return guard
}

func toolRequestUserInputParamsFromArgs(threadID string, turnID string, args *tool.RequestUserInputArgs) *ToolRequestUserInputParams {
	if args == nil {
		args = &tool.RequestUserInputArgs{}
	}
	params := &ToolRequestUserInputParams{
		ThreadID:  strings.TrimSpace(threadID),
		TurnID:    strings.TrimSpace(turnID),
		ItemID:    "request-user-input-" + safeIdentifier(firstNonEmpty(turnID, threadID)),
		Questions: make([]ToolRequestUserInputQuestion, 0, len(args.Questions)),
	}
	if args.AutoResolutionMS != nil {
		value := uint64(*args.AutoResolutionMS)
		params.AutoResolutionMS = &value
	}
	for i := range args.Questions {
		params.Questions = append(params.Questions, toolRequestUserInputQuestionFromToolQuestion(&args.Questions[i]))
	}
	return params
}

func toolRequestUserInputQuestionFromToolQuestion(question *tool.UserInputQuestion) ToolRequestUserInputQuestion {
	if question == nil {
		return ToolRequestUserInputQuestion{}
	}
	out := ToolRequestUserInputQuestion{
		ID:       strings.TrimSpace(question.ID),
		Header:   strings.TrimSpace(question.Header),
		Question: strings.TrimSpace(question.Question),
		IsOther:  question.IsOther,
		IsSecret: question.IsSecret,
		Options:  make([]ToolRequestUserInputOption, 0, len(question.Options)),
	}
	for i := range question.Options {
		out.Options = append(out.Options, ToolRequestUserInputOption{
			Label:       question.Options[i].Label,
			Description: question.Options[i].Description,
		})
	}
	return out
}

func toolUserInputResponseToToolResponse(response *ToolRequestUserInputResponse) *tool.UserInputResponse {
	out := &tool.UserInputResponse{
		Answers:           map[string]string{},
		StructuredAnswers: map[string][]string{},
	}
	if response == nil {
		return out
	}
	for key, answer := range response.Answers {
		out.StructuredAnswers[key] = append([]string(nil), answer.Answers...)
		for _, value := range answer.Answers {
			value = strings.TrimSpace(value)
			if value != "" {
				out.Answers[key] = value
				break
			}
		}
		if _, ok := out.Answers[key]; !ok {
			out.Answers[key] = ""
		}
	}
	return out
}

type dynamicToolServerRequestCaller struct {
	broker *ServerRequestBroker
}

func (c dynamicToolServerRequestCaller) Request(ctx context.Context, method string, params any, target any) error {
	if c.broker == nil {
		return fmt.Errorf("%w: server request broker is nil", ErrInvalidRequest)
	}
	return c.broker.Request(ctx, ServerRequestMethod(method), params, target)
}

func (r *RuntimeRouter) externalAuthRefresh(ctx context.Context, request *model.ExternalAuthRefreshRequest) (*model.ExternalAuthRefreshResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: external auth refresh request is nil", ErrInvalidRequest)
	}
	params := &auth.ChatGPTAuthTokensRefreshParams{
		Reason: auth.ChatGPTAuthTokensRefreshReason(request.Reason),
	}
	if strings.TrimSpace(request.PreviousAccountID) != "" {
		value := strings.TrimSpace(request.PreviousAccountID)
		params.PreviousAccountID = &value
	}
	var response auth.ChatGPTAuthTokensRefreshResponse
	if err := r.requireServerRequests().Request(ctx, ServerRequestChatGPTAuthTokensRefresh, params, &response); err != nil {
		return nil, err
	}
	if strings.TrimSpace(response.AccessToken) == "" || strings.TrimSpace(response.ChatGPTAccountID) == "" {
		return nil, fmt.Errorf("%w: external auth refresh response omitted accessToken or chatgptAccountId", ErrInvalidRequest)
	}
	// Rust #39322: header credentials must stay bound to a validated ChatGPT
	// workspace. A refresh that returns a missing or disallowed account ID is
	// rejected without replacing the previously cached authentication.
	if r.services.Config != nil {
		if read, err := r.services.Config.Read(&config.ConfigReadParams{}); err == nil && read != nil {
			cfg := config.NewConfigFromRead(read)
			workspaces := cfg.ForcedChatGPTWorkspaceIDs()
			if err := auth.EnsureWorkspaceAccountAllowed(workspaces, response.ChatGPTAccountID); err != nil {
				return nil, fmt.Errorf("external auth refresh was rejected: %w", err)
			}
		}
	}
	snapshot := auth.FromChatGPTAuthTokens(response.AccessToken, response.ChatGPTAccountID, response.ChatGPTPlanType)
	if codexHome := r.codexHomeForRollout(); codexHome != "" {
		if err := r.authStore(codexHome).Save(snapshot); err != nil {
			return nil, err
		}
	}
	r.requireAccount().ApplyAuthSnapshot(&snapshot)
	r.configureMCPFromConfig()
	r.maybeStartCuratedRepoSync(false)
	r.noteAuthChanged()
	r.notify(NotificationAccountUpdated, r.requireAccount().AccountUpdated())
	return &model.ExternalAuthRefreshResponse{
		AccessToken:      response.AccessToken,
		ChatGPTAccountID: response.ChatGPTAccountID,
		ChatGPTPlanType:  response.ChatGPTPlanType,
	}, nil
}

// approvalsReviewerForTurn resolves the turn's approvals reviewer, which routes
// approvals either to the Guardian review or to the user
// (Rust ApprovalsReviewer / routes_approval_policy_to_guardian).
func (r *RuntimeRouter) approvalsReviewerForTurn(threadID string, turnID string) state.Reviewer {
	if r == nil {
		return state.ReviewerUser
	}
	active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID))
	if active == nil {
		return state.ReviewerUser
	}
	return state.ReviewerFromString(turnApprovalsReviewerForTurn(r.approvalsReviewerConfigForTurn(threadID, turnID), active.Params))
}

// approvalsReviewerConfigForTurn resolves reviewer inputs against the issuing
// turn's captured configuration, so a live Guardian policy change cannot waive a
// review the turn already requires (Rust #62276). A turn without a captured
// configuration keeps the live MCP view.
func (r *RuntimeRouter) approvalsReviewerConfigForTurn(threadID string, turnID string) *config.Config {
	if r != nil {
		active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID))
		if active != nil && active.RunConfig != nil && active.RunConfig.Config != nil {
			return active.RunConfig.Config
		}
	}
	if cfg := r.effectiveMCPConfigForThread(threadID); cfg != nil {
		return cfg
	}
	return &config.Config{Values: map[string]any{}}
}

// guardianApprovalOutcome is the Guardian review's verdict for one approval
// (Rust request_reviewer_approval's ReviewDecision handling).
type guardianApprovalOutcome struct {
	Approved bool
	// AskUser defers an optional review that could not be completed locally
	// (Rust #44569): the caller must fall back to the user approval request
	// instead of denying the action.
	AskUser    bool
	DenyReason string
	Abort      bool
}

// reviewApprovalWithGuardian runs the turn's automatic approval review for one
// approval action. An unavailable reviewer or a failed review denies the action
// with its reason; an aborted review (a cancelled turn) is reported so the
// caller can refuse the action without a user prompt.
func (r *RuntimeRouter) reviewApprovalWithGuardian(ctx context.Context, threadID string, turnID string, itemID string, action state.Action) guardianApprovalOutcome {
	if r == nil {
		return guardianApprovalOutcome{DenyReason: "Auto-approval review is unavailable; the request was denied."}
	}
	reviewer := r.services.GuardianReviewer
	if reviewer == nil && r.services.Agent != nil {
		reviewer = r.ensureGuardianReviewer(r.services.Agent)
	}
	if reviewer == nil {
		return guardianApprovalOutcome{DenyReason: "Auto-approval review is unavailable; the request was denied."}
	}
	// Rust #64810: a PreToolUse rewrite keeps the call id, so a retained score
	// for it describes the original action and the review must run fresh.
	if tool.HookRewroteInputFromContext(ctx) {
		r.forgetGuardianServingAssessment(threadID, turnID, itemID)
		ctx = withGuardianRequireSynchronousReview(ctx)
	}
	decision, reason, err := reviewer.Review(ctx, strings.TrimSpace(threadID), strings.TrimSpace(turnID), strings.TrimSpace(itemID), action)
	reason = strings.TrimSpace(reason)
	if err != nil {
		if reason == "" {
			reason = strings.TrimSpace(err.Error())
		}
		if reason == "" {
			reason = "Auto-approval review failed; the request was denied."
		}
		return guardianApprovalOutcome{DenyReason: reason}
	}
	switch decision {
	case state.DecisionApproved:
		return guardianApprovalOutcome{Approved: true}
	case state.DecisionAskUser:
		return guardianApprovalOutcome{AskUser: true, DenyReason: reason}
	case state.DecisionAborted:
		abortReason := reason
		if abortReason == "" {
			abortReason = "automatic approval review was cancelled"
		}
		return guardianApprovalOutcome{Abort: true, DenyReason: abortReason}
	default:
		if reason == "" {
			reason = "Auto-approval review denied the request."
		}
		return guardianApprovalOutcome{DenyReason: reason}
	}
}

// requestPermissionsHookToolInput mirrors Rust's RequestPermissions permission
// payload: the hook input carries the reason and the requested permissions.
func requestPermissionsHookToolInput(reason string, permissions map[string]any) map[string]any {
	input := map[string]any{}
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		input["reason"] = trimmed
	}
	if len(permissions) > 0 {
		input["permissions"] = permissions
	}
	if len(input) == 0 {
		return nil
	}
	return input
}

// commandApprovalAction mirrors Rust's GuardianApprovalRequest::ExecCommand for
// the command-review prompt.
func commandApprovalAction(request *tool.ShellRequest) state.Action {
	action := state.Action{Type: "command", Source: state.CommandSourceShell}
	if request != nil {
		// Rust's ExecCommand approval carries the resolved environment id, which
		// scopes the reviewer's permission evidence (guardian::permissions::for_tool).
		action.EnvironmentID = strings.TrimSpace(request.UnifiedExecEnvironmentID)
		action.Command = strings.TrimSpace(request.HookCommand)
		action.CommandArgv = append([]string(nil), request.Command...)
		action.CWD = strings.TrimSpace(request.CWD)
		// Rust's framing reason is the approval request's reason; the command's
		// own justification travels in the action JSON.
		action.Reason = strings.TrimSpace(request.ApprovalReason)
		action.Justification = strings.TrimSpace(request.Justification)
		action.SandboxPermissions = string(sandbox.SandboxPermissionsUseDefault)
		if permissions := strings.TrimSpace(string(request.SandboxPermissions)); permissions != "" {
			action.SandboxPermissions = permissions
		}
		action.AdditionalPermissions = additionalPermissionsJSON(request.AdditionalPermissions)
		tty := request.TTY
		action.TTY = &tty
		if strings.TrimSpace(action.Command) == "" && len(request.Command) > 0 {
			action.Command = strings.Join(request.Command, " ")
		}
	}
	if request != nil && (request.UnifiedExecEventSink != nil || strings.TrimSpace(request.UnifiedExecTurnID) != "") {
		// The unified-exec runtime raises the same approval with its event sink
		// attached, which is what the guardian metric tag maps to
		// state.CommandSourceUnifiedExec.
		action.Source = state.CommandSourceUnifiedExec
	}
	return action
}

// additionalPermissionsJSON mirrors Rust's AdditionalPermissionProfile
// serialization for the subset Go models: an optional network switch and the
// legacy read/write roots form the canonical entry list degrades to.
func additionalPermissionsJSON(profile *sandbox.AdditionalPermissionProfile) map[string]any {
	if profile == nil {
		return nil
	}
	value := map[string]any{}
	if profile.Network != nil {
		value["network"] = map[string]any{"enabled": *profile.Network}
	}
	if len(profile.FileSystem) > 0 {
		value["file_system"] = map[string]any{"write": append([]string(nil), profile.FileSystem...)}
	}
	if len(profile.ReadFileSystem) > 0 {
		fileSystem, _ := value["file_system"].(map[string]any)
		if fileSystem == nil {
			fileSystem = map[string]any{}
			value["file_system"] = fileSystem
		}
		fileSystem["read"] = append([]string(nil), profile.ReadFileSystem...)
	}
	if len(value) == 0 {
		return nil
	}
	return value
}

// applyPatchApprovalAction mirrors Rust's GuardianApprovalRequest::ApplyPatch.
func applyPatchApprovalAction(request *tool.ApplyPatchApprovalRequest) state.Action {
	action := state.Action{Type: "apply_patch"}
	if request == nil {
		return action
	}
	// Rust ApplyPatchRequest::approval_action names the resolved environment
	// (`turn_environment.selection.environment_id`); direct callers that only
	// parsed a patch fall back to the patch body's own selector.
	action.EnvironmentID = strings.TrimSpace(request.EnvironmentID)
	if action.EnvironmentID == "" && request.Action != nil {
		action.EnvironmentID = strings.TrimSpace(request.Action.EnvironmentID)
	}
	action.CWD = strings.TrimSpace(request.CWD)
	action.Patch = request.Patch
	files := make([]string, 0, len(request.Changes))
	for _, change := range request.Changes {
		if path, ok := change["path"].(string); ok && strings.TrimSpace(path) != "" {
			files = append(files, strings.TrimSpace(path))
			continue
		}
		if path, ok := change["Path"].(string); ok && strings.TrimSpace(path) != "" {
			files = append(files, strings.TrimSpace(path))
		}
	}
	action.Files = files
	return action
}

// permissionRequestHookVerdict runs the turn's PermissionRequest hooks for one
// approval action (Rust Session::request_approval -> run_permission_request_hooks).
// targetEnvironment is the environment that owns the action (Rust
// ApprovalAction::hook_environment_id), so environment-owned hooks declared by
// other environments do not run for this call.
// It reports ok=false when no hook runner, active turn, or adapter is available,
// so the caller falls through to its normal approval flow; a nil verdict means
// the matching hooks declined to decide.
func (r *RuntimeRouter) permissionRequestHookVerdict(ctx context.Context, threadID string, turnID string, runIDSuffix string, toolName string, matcherAliases []string, toolInput any, toolCWD *string, targetEnvironment string) (*HookPermissionRequestDecision, bool) {
	if r == nil || !r.hookRunnerConfigured() {
		return nil, false
	}
	active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID))
	if active == nil || active.Params == nil {
		return nil, false
	}
	adapter, _ := r.turnHookAdapter(active.Params, strings.TrimSpace(turnID)).(*ToolHookAdapter)
	if adapter == nil {
		return nil, false
	}
	// Rust #45248 reports the captured review settings to PermissionRequest
	// hooks; the running turn's step settings carry the model and approval
	// policy that issued the review.
	if settings := r.turnStepSettingsProvider(strings.TrimSpace(threadID), strings.TrimSpace(turnID))(); settings != nil {
		if model := strings.TrimSpace(settings.Model); model != "" {
			adapter.Model = model
		}
		if mode := strings.TrimSpace(settings.HookPermissionMode); mode != "" {
			adapter.PermissionMode = mode
		}
	}
	decision, err := adapter.RunPermissionRequest(ctx, runIDSuffix, toolName, matcherAliases, toolInput, toolCWD, targetEnvironment)
	if err != nil {
		return nil, false
	}
	return decision, true
}

// localHookToolCWD reports a local command's execution directory for hook input
// (Rust #57198/#57203). Remote environments keep the host working directory
// because their paths do not exist on the host where hooks run.
func localHookToolCWD(environmentID string, cwd string) *string {
	environmentID = strings.TrimSpace(environmentID)
	if environmentID != "" && environmentID != execserver.LocalEnvironmentID {
		return nil
	}
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return nil
	}
	return &cwd
}

// applyPatchPermissionRequestToolInput mirrors Rust's ApplyPatch payload: the
// hook input carries the patch body under `command`.
func applyPatchPermissionRequestToolInput(patch string) map[string]any {
	if strings.TrimSpace(patch) == "" {
		return nil
	}
	return map[string]any{"command": patch}
}

// shellPermissionRequestToolInput mirrors Rust's PermissionRequestPayload::bash:
// the hook input carries the command and, when the caller supplied one, the
// justification as `description`.
func shellPermissionRequestToolInput(request *tool.ShellRequest) map[string]any {
	if request == nil {
		return nil
	}
	input := map[string]any{}
	if command := strings.TrimSpace(request.HookCommand); command != "" {
		input["command"] = command
	}
	if description := strings.TrimSpace(request.Justification); description != "" {
		input["description"] = description
	}
	// Rust #67933: a permission hook sees that the review asks to drop the sandbox.
	if request.SandboxPermissions == sandbox.SandboxPermissionsRequireEscalated {
		input["sandbox_permissions"] = string(request.SandboxPermissions)
	}
	if len(input) == 0 {
		return nil
	}
	return input
}

func (r *RuntimeRouter) turnHookAdapter(params *turn.TurnStartParams, turnID string) tool.HookRunner {
	if r == nil || params == nil || !r.hookRunnerConfigured() {
		return nil
	}
	hooks := r.hooksForTurn(params)
	adapter := NewToolHookAdapter(r.requireHookRunner(), hooks, params.ThreadID, turnID, params.CWD)
	// Rust reports the issuing step's model and permission mode to the pre/post
	// tool-use hooks (hook_runtime::run_pre_tool_use_hooks). Go captures the
	// turn's effective settings until the step-settings lane exists.
	adapter.Model, adapter.PermissionMode = r.hookTurnAttribution(params)
	return adapter
}

func (r *RuntimeRouter) startTurnRuntimeAsync(params *turn.TurnStartParams, response *turn.TurnStartResponse, connectionID string, trace *protocol.W3CTraceContext) {
	r.startTurnRuntimeAsyncWithDaybreak(params, response, connectionID, trace, nil)
}

func (r *RuntimeRouter) startTurnRuntimeAsyncWithDaybreak(params *turn.TurnStartParams, response *turn.TurnStartResponse, connectionID string, trace *protocol.W3CTraceContext, daybreak *daybreakTurnResolution) {
	if r == nil || params == nil || response == nil {
		return
	}
	if r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return
	}
	paramsCopy := cloneTurnStartParams(params)
	if trace != nil {
		paramsCopy.Trace = trace
	}
	turnCopy := response.Turn
	ctx, cancel := context.WithCancel(context.Background())
	// The turn runs inside its thread's session loop span, so the step's sampling
	// request nests under it (Rust runs run_turn inside the session_loop span).
	if span := r.threadSessionSpan(params.ThreadID); span != nil {
		ctx = telemetry.WithSpan(ctx, span)
	}
	if err := r.registerTrackedActiveRuntimeTurn(params.ThreadID, response.Turn.ID, cancel, time.Now().UTC().UnixMilli(), paramsCopy); err != nil {
		cancel()
		r.emitTurnRuntimeError(params.ThreadID, response.Turn.ID, err)
		return
	}
	// Rust #70558: SkillTelemetry creates the turn's SkillTurnMetrics in
	// on_turn_start. Create it at real turn admission so temporary/synthetic
	// tool plans never leave entries in the router's turn map.
	r.ensureSkillTurnMetricsForConfig(params.ThreadID, response.Turn.ID, "", nil, paramsCopy)
	if daybreak != nil {
		r.threads.UpdateTurn(params.ThreadID, response.Turn.ID, func(active *activeRuntimeTurn) {
			copy := *daybreak
			active.DaybreakResolution = &copy
		})
	}
	if r.parkRuntimeTurnInitialInput(params.ThreadID, response.Turn.ID, paramsCopy) {
		r.armRuntimeTurnInitialInputPersistence(ctx, params.ThreadID, response.Turn.ID)
	}
	// Rust #62674 starts remote executor discovery while the turn runtime is
	// still being prepared so the first step can reuse its inventory.
	r.startExecutorCapabilityDiscoveryPrewarm(ctx, params.ThreadID, paramsCopy)
	// Rust #62437 collects HEAD and the remote URLs after turn setup; the
	// worktree status scan waits for admission (runTurnRuntime).
	if cwd, ok := turnGitEnrichmentCWD(paramsCopy); ok {
		enrichment := startTurnGitEnrichment(ctx, cwd)
		r.threads.UpdateTurn(params.ThreadID, response.Turn.ID, func(active *activeRuntimeTurn) {
			active.GitEnrichment = enrichment
		})
	}
	if turnStartHasUserInput(paramsCopy) {
		r.noteAcceptedTurnDictation(paramsCopy.ThreadID, response.Turn.ID, paramsCopy.UsedDictation)
	}
	// Rust replaces AgentStatus::Interrupted with Running when a turn starts,
	// so an explicit follow-up re-enables later automatic wakes.
	if !params.AutomaticWake {
		r.clearRuntimeAgentWakeStopped(params.ThreadID)
	}
	r.updateActiveRuntimeTurnAnalytics(params.ThreadID, response.Turn.ID, connectionID, nil)
	go func() {
		defer r.threads.TurnWorkerDone()
		runtime, err := r.buildTurnRuntimeContext(ctx, paramsCopy, response.Turn.ID)
		if err != nil {
			if paramsCopy.AutomaticWake {
				if _, rejected := r.rejectAutomaticWakeReservation(paramsCopy.ThreadID, response.Turn.ID, false); rejected {
					r.finishSkillTurnMetrics(paramsCopy.ThreadID, response.Turn.ID, TurnStatusFailed)
					return
				}
			}
			if ctx.Err() == nil {
				r.clearActiveRuntimeTurn(paramsCopy.ThreadID, response.Turn.ID)
				r.emitTurnRuntimeError(paramsCopy.ThreadID, response.Turn.ID, err)
			}
			r.finishSkillTurnMetrics(paramsCopy.ThreadID, response.Turn.ID, TurnStatusFailed)
			return
		}
		if runtime == nil {
			if paramsCopy.AutomaticWake {
				r.rejectAutomaticWakeReservation(paramsCopy.ThreadID, response.Turn.ID, false)
			}
			r.clearActiveRuntimeTurn(paramsCopy.ThreadID, response.Turn.ID)
			r.finishSkillTurnMetrics(paramsCopy.ThreadID, response.Turn.ID, TurnStatusFailed)
			return
		}
		r.runTurnRuntime(ctx, paramsCopy, &turnCopy, runtime, connectionID)
	}()
}

func (r *RuntimeRouter) requireThreadStatus() *ThreadStatusManager {
	if r == nil || r.threads == nil {
		return NewThreadStatusManager()
	}
	return r.threads.StatusManager()
}

func (r *RuntimeRouter) requireReviews() *review.Service {
	return requireServiceSlot(r, &r.services.Reviews, func() *review.Service { return review.NewService() })
}

func (r *RuntimeRouter) requireMisc() *MiscService {
	return requireServiceSlot(r, &r.services.Misc, func() *MiscService { return NewMiscService() })
}

func (r *RuntimeRouter) requireCommandExec() *CommandExecService {
	return requireServiceSlot(r, &r.services.CommandExec, func() *CommandExecService { return NewCommandExecService() })
}

func (r *RuntimeRouter) requireProcesses() *ProcessService {
	return requireServiceSlot(r, &r.services.Processes, func() *ProcessService { return NewProcessService() })
}

func (r *RuntimeRouter) requireServerRequests() *ServerRequestBroker {
	// The wiring belongs to the broker this router creates: callers may inject
	// their own broker through RuntimeServices, and re-applying the router's
	// sink on every call would silently replace it.
	return requireServiceSlot(r, &r.services.ServerRequests, func() *ServerRequestBroker {
		service := NewServerRequestBroker()
		service.SetSink(r.requests)
		service.SetResolvedCallback(r.notifyServerRequestResolved)
		service.SetResolvedResponseCallback(r.handleServerRequestResolvedResponse)
		service.SetVerificationAuth(r.verificationAuthRevisionSnapshot)
		return service
	})
}

func (r *RuntimeRouter) requireFeedback() *FeedbackSnapshot {
	return requireServiceSlot(r, &r.services.Feedback, func() *FeedbackSnapshot {
		return &FeedbackSnapshot{Diagnostics: NewFeedbackDiagnostics(nil)}
	})
}

// feedbackSnapshotForRequest clones the host snapshot so concurrent uploads and
// saves never mutate shared state, matching Rust's per-request snapshot.
func (r *RuntimeRouter) feedbackSnapshotForRequest(threadID string) *FeedbackSnapshot {
	r.feedbackMu.Lock()
	snapshot := r.requireFeedback().Clone()
	r.feedbackMu.Unlock()
	snapshot.ThreadID = threadID
	if removed, ok := r.lastSamplingCOTRemoved(threadID); ok {
		value := removed
		snapshot.COTRemoved = &value
	}
	return snapshot
}

// publishFeedbackPrepared keeps the latest prepared payload visible on the
// shared snapshot without exposing the rest of the request's copy.
func (r *RuntimeRouter) publishFeedbackPrepared(snapshot *FeedbackSnapshot) {
	if snapshot == nil || snapshot.LastPrepared == nil {
		return
	}
	r.feedbackMu.Lock()
	shared := r.requireFeedback()
	shared.ThreadID = snapshot.ThreadID
	shared.LastPrepared = snapshot.LastPrepared.Clone()
	r.feedbackMu.Unlock()
}
func isThreadMethod(method Method) bool {
	switch method {
	case MethodThreadStart, MethodThreadResume, MethodThreadFork, MethodThreadArchive,
		MethodThreadUnarchive, MethodThreadDelete, MethodThreadSetName, MethodThreadNameSet,
		MethodThreadIncrementElicitation, MethodThreadDecrementElicitation,
		MethodThreadIncrementElicitationLegacy, MethodThreadDecrementElicitationLegacy,
		MethodThreadUnsubscribe, MethodThreadMemoryModeSet, MethodMemoryReset,
		MethodThreadCompactStart, MethodThreadApproveGuardianDeniedAction,
		MethodThreadMetadataUpdate, MethodThreadSectionMove, MethodThreadList, MethodThreadRead,
		MethodThreadAttachmentAdd, MethodThreadAttachmentList, MethodThreadAttachmentRemove,
		MethodThreadAttachmentOwnerList,
		MethodThreadSearch, MethodThreadSearchStream, MethodThreadSearchCancel,
		MethodThreadSearchStreamCancel, MethodThreadLoadedList, MethodThreadItemsList,
		MethodThreadItemsRead, MethodThreadImagesRead, MethodThreadTimelineList, MethodThreadRealtimeList,
		MethodThreadTurnsList, MethodThreadRevert, MethodThreadEnvironmentAttach,
		MethodThreadMetadataList,
		MethodThreadSample,
		MethodThreadGuardianReview,
		MethodThreadSampleCancel,
		MethodThreadQueueAdd, MethodThreadQueueList, MethodThreadQueueUpdate,
		MethodThreadQueueDelete, MethodThreadQueueReorder, MethodThreadQueueStart,
		MethodThreadInjectItems, MethodThreadReadStateUpdate, MethodThreadSearchOccurrences:
		return true
	default:
		return false
	}
}

func isThreadExtraMethod(method Method) bool {
	switch method {
	case MethodThreadGoalSet, MethodThreadGoalGet, MethodThreadGoalClear,
		MethodThreadSettingsUpdate, MethodThreadShellCommand,
		MethodThreadBackgroundTerminalsClean, MethodThreadBackgroundTerminalsList,
		MethodThreadBackgroundTerminalsTerminate:
		return true
	default:
		return false
	}
}

func isRealtimeMethod(method Method) bool {
	switch method {
	case MethodThreadRealtimeStart, MethodThreadRealtimeAppendAudio,
		MethodThreadRealtimeAppendText, MethodThreadRealtimeAppendSpeech,
		MethodThreadRealtimeStop, MethodThreadRealtimeListVoices:
		return true
	default:
		return false
	}
}

func runtimeErrorCode(err error) int {
	var mcpRemoteErr *mcp.MCPRemoteError
	var codedErr *jsonRPCCodedError
	switch {
	case errors.As(err, &codedErr) && codedErr != nil:
		return codedErr.code
	case errors.Is(err, ErrUnknownMethod):
		return JSONRPCMethodNotFoundErrorCode
	case errors.As(err, &mcpRemoteErr) && mcpRemoteErr != nil && mcpRemoteErr.Code != 0:
		return int(mcpRemoteErr.Code)
	case errors.Is(err, model.ErrInvalidModelRequest),
		errors.Is(err, mcp.ErrInvalidMCPRequest),
		errors.Is(err, apps.ErrInvalidAppRequest),
		errors.Is(err, features.ErrInvalidFeatureRequest),
		errors.Is(err, plugin.ErrInvalidPluginRequest),
		errors.Is(err, sandbox.ErrInvalidPermissionProfileRequest),
		errors.Is(err, ErrInvalidEnvironmentRequest),
		errors.Is(err, ErrInvalidFeedbackRequest),
		errors.Is(err, ErrJSONRPCInvalidRequest):
		return JSONRPCInvalidRequestErrorCode
	case errors.Is(err, ErrInvalidRequest),
		errors.Is(err, ErrInvalidParams),
		errors.Is(err, ErrInvalidFSRequest),
		errors.Is(err, remotecontrol.ErrInvalidRequest),
		errors.Is(err, sandbox.ErrInvalidWindowsSandboxRequest),
		errors.Is(err, config.ErrInvalidConfigRequest),
		errors.Is(err, auth.ErrInvalidAccountRequest),
		errors.Is(err, turn.ErrInvalidTurnRequest),
		errors.Is(err, review.ErrInvalidRequest),
		errors.Is(err, ErrInvalidMiscRequest),
		errors.Is(err, ErrInvalidThreadExtraRequest),
		errors.Is(err, realtime.ErrInvalidRealtimeRequest),
		errors.Is(err, ErrInvalidHook),
		errors.Is(err, ErrInvalidSkillsRequest),
		errors.Is(err, session.ErrInvalidThreadID):
		return JSONRPCInvalidParamsErrorCode
	case errors.Is(err, session.ErrThreadNotFound):
		return -32004
	case errors.Is(err, ErrServerDraining):
		return JSONRPCInvalidRequestErrorCode
	case errors.Is(err, session.ErrConflict):
		return -32009
	default:
		return JSONRPCInternalErrorCode
	}
}

// accountBoundRateLimitExtras ports the account-readiness check Rust applies in
// account_processor.rs before exposing account-bound CTA content: the ordinary
// usage decision and the backend banner are only reported when the usage read
// belongs to the active non-FedRAMP account (the account id is reported
// regardless).
func accountBoundRateLimitExtras(response *chatgptapi.RateLimitsWithResetCredits, snapshot *auth.AuthDotJSON) (*bool, *string, json.RawMessage) {
	if response == nil {
		return nil, nil, nil
	}
	authAccountID := auth.AccountIDFromAuthForRestrictions(snapshot)
	authUserID := auth.ChatGPTUserIDFromAuth(snapshot)
	matchesActiveAccount := !auth.IsFedrampAccount(snapshot) &&
		authAccountID != "" && response.AccountID != nil && *response.AccountID == authAccountID &&
		authUserID != "" && response.UserID != nil && *response.UserID == authUserID
	ordinary := response.OrdinaryUsageAllowed
	upsell := response.RateLimitUpsell
	if !matchesActiveAccount {
		ordinary = nil
		upsell = nil
	}
	return ordinary, response.AccountID, upsell
}
