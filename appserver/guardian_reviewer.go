package appserver

import (
	"bytes"
	"codex_go/agentboard"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"codex_go/agent"
	"codex_go/audiofiles"
	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/config"
	codexctx "codex_go/context"
	"codex_go/criticalpath"
	"codex_go/features"
	"codex_go/guardiancontext"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/network"
	"codex_go/protocol"
	"codex_go/retainedctx"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/tool"
	"codex_go/turn"
	"codex_go/utils"

	"github.com/google/uuid"
)

type GuardianReviewer interface {
	Review(ctx context.Context, threadID, turnID, targetItemID string, action state.Action) (state.ReviewDecision, string, error)
}

// GuardianAssessmentReviewer reports the structured assessment behind a review
// decision. A direct review (Rust #58028/#58119 thread/guardianReview) returns
// Guardian's own assessment, so it needs more than the decision and message the
// approval path consumes.
type GuardianAssessmentReviewer interface {
	ReviewAssessment(ctx context.Context, threadID, turnID, targetItemID string, action state.Action) (state.ReviewDecision, *state.Assessment, string, error)
}

// guardianOmittedCallIDKey carries the recorded call a direct review must omit
// from the reviewer transcript because it is delivered as the proposed action.
type guardianOmittedCallIDKey struct{}

// withGuardianOmittedCall marks a review as reviewing callID itself, so the
// transcript renders that item as an omission placeholder.
func withGuardianOmittedCall(ctx context.Context, callID string) context.Context {
	callID = strings.TrimSpace(callID)
	if callID == "" || ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, guardianOmittedCallIDKey{}, callID)
}

func guardianOmittedCallIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	callID, _ := ctx.Value(guardianOmittedCallIDKey{}).(string)
	return strings.TrimSpace(callID)
}

// guardianTimingCallIDKey carries the tool call whose critical-path entry should
// absorb an automatic review. Network approvals and MCP elicitations keep their
// own display identity, which is not a direct-tool invocation ID (Rust #57207).
type guardianTimingCallIDKey struct{}

// withGuardianTimingCallID overrides the review's critical-path owner.
func withGuardianTimingCallID(ctx context.Context, callID string) context.Context {
	callID = strings.TrimSpace(callID)
	if callID == "" || ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, guardianTimingCallIDKey{}, callID)
}

func guardianTimingCallIDFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	callID, ok := ctx.Value(guardianTimingCallIDKey{}).(string)
	if !ok || strings.TrimSpace(callID) == "" {
		return "", false
	}
	return callID, true
}

// guardianReviewOrigin carries the environment snapshot of the execution that
// asked for a review (Rust #44575 GuardianReviewContext::environments). Review
// settings stay those of the current turn; only the environment the reviewed
// process started in comes from its owner.
type guardianReviewOrigin struct {
	Environments      []map[string]any
	CWD               string
	EnvironmentID     string
	PermissionProfile *sandbox.PermissionProfile
	// PermissionEvidenceOnly keeps the review's prepared environments and
	// settings while replacing only the permission evidence. Rust #59028's MCP
	// path passes a prepared sandbox context for evidence and leaves the rest of
	// the Guardian review context intact.
	PermissionEvidenceOnly bool
	// MCPOwnerPermissions marks PermissionProfile as the rules captured for the
	// MCP server that will handle the call (Rust #59489's
	// McpToolApprovalContext::environment_permissions). A retained serving score
	// may only skip the review when it was scored under those same rules.
	MCPOwnerPermissions bool
}

type guardianReviewOriginKey struct{}

func withGuardianReviewOrigin(ctx context.Context, origin *guardianReviewOrigin) context.Context {
	if origin == nil || ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, guardianReviewOriginKey{}, origin)
}

func guardianReviewOriginFromContext(ctx context.Context) *guardianReviewOrigin {
	if ctx == nil {
		return nil
	}
	origin, _ := ctx.Value(guardianReviewOriginKey{}).(*guardianReviewOrigin)
	return origin
}

type guardianRequireSynchronousReviewKey struct{}

type guardianElicitationCallbackParentKey struct{}

// withGuardianElicitationCallbackParent parents the review span to the MCP
// callback that asked for it (Rust #65254). The parent is already verified
// against the live invocation's span, so it only carries the callback's span id.
func withGuardianElicitationCallbackParent(ctx context.Context, parent telemetry.TraceContext) context.Context {
	if ctx == nil || parent.TraceID == "" || parent.SpanID == "" {
		return ctx
	}
	return context.WithValue(ctx, guardianElicitationCallbackParentKey{}, parent)
}

// guardianElicitationCallbackParent reports the verified callback span the
// review span should continue, if the elicitation carried one.
func guardianElicitationCallbackParent(ctx context.Context) (telemetry.TraceContext, bool) {
	if ctx == nil {
		return telemetry.TraceContext{}, false
	}
	parent, ok := ctx.Value(guardianElicitationCallbackParentKey{}).(telemetry.TraceContext)
	return parent, ok
}

// withGuardianRequireSynchronousReview forces a full review even when a serving
// assessment is retained for the call (Rust #64810). A PreToolUse hook rewrite
// keeps the call id, so any score for that id describes the original action;
// an MCP elicitation without a live tool approval context has no trusted
// identity either.
func withGuardianRequireSynchronousReview(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, guardianRequireSynchronousReviewKey{}, true)
}

func guardianRequireSynchronousReviewFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	required, _ := ctx.Value(guardianRequireSynchronousReviewKey{}).(bool)
	return required
}

type guardianReviewedActionRootTurnID struct {
	turnID string
	known  bool
}

type guardianReviewedActionRootTurnIDKey struct{}

// withGuardianReviewedActionRootTurnID marks the action's causal root. Network
// approval calls this for every request so an untagged request explicitly
// clears the lineage instead of inheriting the servicing turn's root.
func withGuardianReviewedActionRootTurnID(ctx context.Context, turnID string) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, guardianReviewedActionRootTurnIDKey{}, guardianReviewedActionRootTurnID{
		turnID: strings.TrimSpace(turnID),
		known:  true,
	})
}

func guardianReviewedActionRootTurnIDFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	value, _ := ctx.Value(guardianReviewedActionRootTurnIDKey{}).(guardianReviewedActionRootTurnID)
	return value.turnID, value.known
}

// guardianReviewPlanWithOrigin keeps the current review settings and swaps only
// the environment state the reviewer is prepared against. Rust #44575 reviews a
// background execution in the environments it started with even when the
// current turn selects different ones.
func guardianReviewPlanWithOrigin(plan guardianReviewPlan, origin *guardianReviewOrigin) guardianReviewPlan {
	if origin == nil || origin.PermissionEvidenceOnly {
		return plan
	}
	if plan.PrepareInput.ParentConfig != nil {
		input := plan.PrepareInput
		input.ParentEnvironments = cloneMapSlice(origin.Environments)
		if origin.PermissionProfile != nil {
			input.ParentPermissionProfile = origin.PermissionProfile
		}
		prepared, err := guardianPrepareReviewerOptions(input)
		if err != nil {
			plan.Prepared = nil
			plan.PreparedError = err.Error()
		} else {
			plan.Prepared = prepared
			plan.PreparedError = ""
		}
		return plan
	}
	if origin.PermissionProfile != nil && plan.Prepared != nil {
		prepared := *plan.Prepared
		prepared.PermissionProfile = guardianReviewerReadOnlyProfile(origin.PermissionProfile)
		plan.Prepared = &prepared
	}
	return plan
}

type modelGuardianReviewer struct {
	agent model.AgentRunner
	// sessionsMu guards sessions, the per-thread reviewer sessions. Rust
	// #44252 moves review orchestration into a ReviewerPool whose reuse key
	// keeps concurrently forked threads on separate response chains; Go keeps
	// one reusable session per thread so a review from one thread never
	// continues another thread's reviewer conversation.
	sessionsMu sync.Mutex
	sessions   map[string]*guardianSessionRunner
	// guardianAgent, when set, is the model runner bound to the host-selected
	// Guardian provider (Rust #62588 GuardianInferenceContext). Review sessions
	// continue their response chain on it instead of the actor's runner.
	guardianAgent model.AgentRunner
	store         *state.ReviewStore
	breaker       *state.CircuitBreaker
	scoreMu       sync.Mutex
	scoreProgress map[string]*guardianScoreProgress
	// admittedImagesMu guards admittedImages, the per-thread ledger of Guardian
	// image references a reviewer conversation already received. Rust's
	// ComposedContext::retain_new_images (#54278) proves delivery only from
	// admitted history, so the ledger - not the pending prompt - decides which
	// images a later review injects.
	admittedImagesMu sync.Mutex
	admittedImages   map[string]*codexctx.GuardianAdmittedImages
	// reviewedEvidenceMu guards reviewedEvidence, the per-thread node_repl
	// evidence cursor. Rust's reviewer session asks for the evidence admitted
	// after its last review, so the Go transcript follows the same cursor
	// (#54278) instead of replaying every retained response.
	reviewedEvidenceMu sync.Mutex
	reviewedEvidence   map[string]uint64
	// evidenceDelivery drains the reviewing actor's Guardian v3 inbox into this
	// verdict (Rust #62136 Conversation::deliver). It receives the number of
	// queued originals this reviewer conversation already admitted and returns
	// the newly admitted items plus the advanced cursor.
	evidenceDelivery func(ctx context.Context, threadID string, delivered int) ([]agentboard.GuardianEvidenceItem, int, error)
	evidenceMu       sync.Mutex
	evidenceAdmitted map[string]int
	maxToolCallLag   int
	// maxToolCallLagFor, when set, resolves the bound for the review's turn
	// (configured value -> model catalog default -> Rust's default).
	maxToolCallLagFor func(threadID, turnID string) int
	// turnTrigger resolves the trigger recorded when the reviewed turn started,
	// so the review counter can separate automation-triggered turns (Rust #62225).
	turnTrigger   func(threadID, turnID string) *string
	notify        func(threadID string, event *state.Event)
	logAssessment func(threadID string, event *state.Event)
	interrupt     func(threadID, turnID, reason string)
	// activeTurnID resolves the turn Guardian denial accounting applies to
	// (Rust #44866): a review dispatched by a cell from an earlier turn counts
	// against the turn that is active now. Nil keeps the review's own turn.
	activeTurnID func(threadID string) string
	transcript   func(threadID string) []string
	// transcriptSelection carries the profile-retained host-attributed entries,
	// including native encrypted agent messages that cannot be rendered as text
	// (#49038), plus the retention omission and truncation observations.
	transcriptSelection func(threadID string, budgeting guardianTranscriptBudgeting) guardianTranscriptSelection
	// transcriptSnapshot captures the host's original transcript evidence once
	// per review, so every request-preparation pass reads the same capture.
	// Rust #61185 caches the fixed root view for reuse; this reviewer prepares
	// its fixed and elastic section limits from one snapshot instead of
	// re-collecting the host between passes. Nil keeps the per-call
	// transcriptSelection path.
	transcriptSnapshot func(threadID string) *guardianReviewTranscriptSnapshot
	transcriptFormat   func(threadID string) state.GuardianTranscriptFormat
	// nativeActionFraming reports whether the reviewed turn has native MAv2
	// history enabled, which makes the pending native call its own approval
	// request instead of an omitted transcript entry (Rust #64729).
	nativeActionFraming func(threadID string) bool
	// feedbackCaptureEnabled gates the bounded failed-review records exported
	// by log-enabled feedback uploads (#41936): ephemeral threads and disabled
	// feedback collection retain nothing.
	feedbackCaptureEnabled func(threadID string) bool
	// persistFeedback stores failed-review evidence in the state runtime so it
	// survives reviewer/process cleanup (Rust #51651).
	persistFeedback func(threadID string, record []byte)
	// retainedOmissions is the host-scoped record of the retained-section
	// omission notices the reviewer conversation already received (#49796).
	retainedOmissionsMu sync.Mutex
	retainedOmissions   map[string]state.GuardianRetainedOmissions
	// turnTiming resolves the reviewed turn's timing state, which owns the
	// direct-tool invocation registry used to attribute blocking review time to
	// the owning tool call (Rust #57207).
	turnTiming func(threadID, turnID string) *turn.TimingState
	// blocking mirrors Rust's thread-owned ReviewBlocking
	// (codex-rs/ext/guardian-reviewer/src/blocking.rs): the reviewer enters the
	// same tracker the turn lifecycle exports samples from, so approval waits
	// are charged to the turn that serviced them (#55591).
	blocking *guardianReviewBlocking
	// reviewModel resolves the catalog-backed reviewer selection for the
	// reviewed turn: the model, its request-level reasoning effort, and the
	// reviewer's policy instructions (Rust's resolve_review_model /
	// select_review_model plus build_guardian_review_session_config).
	reviewPlan  func(threadID, turnID string) guardianReviewPlan
	contextMode func(threadID, turnID string) state.GuardianContextMode
	// reviewPlanContext resolves the same plan with the review deadline and
	// cancellation, which Rust #57789 also applies to reviewer setup. It wins
	// over reviewPlan when set.
	reviewPlanContext          func(ctx context.Context, threadID, turnID string) guardianReviewPlan
	reviewEndpoint             func(threadID, turnID string) model.ResponsesEndpoint
	specialty                  func(threadID, turnID string) string
	nodeReplAutoReviewRequired func(threadID, turnID string) bool
	fullAccess                 func(threadID, turnID string) bool
	approvalsReviewer          func(threadID, turnID string) string
	// requiredReview reports whether the reviewed model is listed in
	// auto_review.required_on_models. Rust #41309 defers such models from the
	// cached-score fast path before they can reuse an approval, so Go's
	// remaining user-mode fast path must defer them to a full review as well.
	// Full Access stays outside this guard because Rust's routing approves it
	// before contributors run.
	requiredReview func(threadID, turnID string) bool
	// rolloverForTokenBudget reports whether the Guardian follow-up review must
	// start a fresh response chain because the reviewed turn's token budget is
	// exhausted under the review model's defaults (Rust #41221).
	rolloverForTokenBudget func(threadID, turnID string) bool
	environment            func(context.Context, string, string) ([]any, error)
	// environmentForOrigin renders the world-state items from an execution's
	// captured environment snapshot instead of the current turn's selections.
	environmentForOrigin func(context.Context, string, string, *guardianReviewOrigin) ([]any, error)
	permissionProfile    func(threadID, turnID string) *sandbox.PermissionProfile
	// turnPermissionProfile resolves the reviewed turn's own profile and cwd for
	// the permission evidence, which is distinct from the read-only profile the
	// reviewer's session uses, plus the reviewed environment's selection id when
	// one was resolved. The last argument is the tool payload's own environment
	// id when it names one (Rust's `for_tool`).
	turnPermissionProfile func(threadID, turnID, environmentID string) (*sandbox.PermissionProfile, string, *string)
	// targetEnvironmentAvailable reports whether an environment-scoped action's
	// environment belongs to the reviewed turn's captured selections (Rust
	// ReviewAction::validate). An unavailable target is denied before inference
	// instead of being reviewed against the primary environment.
	targetEnvironmentAvailable func(threadID, turnID, environmentID string) bool
	// latestResponseID resolves the reviewed turn's newest response id for the
	// review request's `parent_response_id` client metadata (Rust #45441).
	latestResponseID func(threadID, turnID string) string
	// parentResponse resolves the reviewed turn's newest response id together
	// with the routing pin captured from its handshake (Rust #57710). When set
	// it replaces latestResponseID and the pair is snapshotted once per review,
	// so retries keep the affinity captured when the review was requested.
	parentResponse func(threadID, turnID string) (string, *network.RoutingAffinity)
	// servingAssessment resolves the final serving value retained for one
	// invocation (Rust #58075). A matching low-risk value may replace the
	// synchronous review; a missing or stale value falls back to it.
	servingAssessment func(threadID, turnID, callID string) *state.ServingAssessment
	// probeAssessment resolves the serving value recorded for one invocation
	// without the provider-routing gate applied to review decisions. Rust #63327
	// keeps that probe observational: it is logged while preparing the review and
	// never decides the approval.
	probeAssessment func(threadID, turnID, callID string) *state.ServingAssessment
	// probeLog writes one codex.guardian_probe_comparison record (Rust #62571).
	// The serving flag is shadow telemetry: the verdict always follows the
	// review, and a nil hook keeps a reviewer built without a router quiet.
	probeLog func(threadID string, fields map[string]string)
	// servingAuthorization captures the current authorization and policy the
	// assessment is revalidated against.
	servingAuthorization func(threadID, turnID string) state.ServingAuthorization
	// allowsInitialCUACall reports whether the reviewed model permits its first
	// computer-use call to skip the synchronous review while the asynchronous
	// classification continues (Rust #41666).
	allowsInitialCUACall  func(threadID, turnID string) bool
	nodeReplEvidence      func(threadID string, reviewedSequence uint64) *codexctx.NodeReplReviewEvidenceFragment
	rootUserAuthorization func(threadID, turnID string) []state.RootMessage
	// syncImageContextWindow resolves the review model's usable context window.
	// Rust #57494 admits synchronous Guardian images only when the prompt stays
	// within the fixed image budget and the window minus reviewer history.
	syncImageContextWindow func(threadID, modelID string) (int64, bool)
	// retainedContext resolves the thread's retained evidence, which the review
	// prompt renders as the retained user-instruction section (Rust's
	// SectionHistory::retained_context and the RetainedUserInstructionsSection).
	retainedContext func(threadID, turnID string) *retainedctx.RetainedContext
	// conversationHistory resolves the reviewed thread's live host-owned Apps
	// history tools and their output budget. Nil keeps the single-request
	// reviewer path used when the opt-in feature is disabled.
	conversationHistory func(threadID, turnID string) *guardianConversationHistoryRuntime
	// Rust #42807 gives extension contributors a request-scoped `decide` hook
	// (Allow / Reviewed / AskUser) plus structured reasons for a fresh review.
	// The Go port has no ApprovalReviewContributor extension registry; the
	// equivalent decision policy lives here as synchronous fast paths (Full
	// Access approval, user-mode node_repl auto-accept) feeding the shared
	// model review, and host permission enforcement stays outside the
	// reviewer. Structured fresh-review reasons are therefore not exposed to
	// contributors, which makes #42807 rust-coupled for the Go architecture.
	fastDecision func(context.Context, string, string, string)
	// shadowReview starts the best-effort Guardian V3 shadow comparison for a
	// review that requires a fresh verdict (Rust #64782). The returned report
	// finishes the live side of that comparison; nil means no shadow ran.
	shadowReview func(ctx context.Context, threadID, turnID, itemID string, action state.Action, started time.Time) func(state.ReviewDecision, *state.Assessment)
	timeout      time.Duration
	// reviewTimeout, when set, resolves the review's overall budget from the
	// turn's configuration (Rust #56371). The second result is false when
	// `auto_review.timeout_ms = 0` disables the deadline.
	reviewTimeout func(threadID, turnID string) (time.Duration, bool)
	// installationID supplies the Codex installation id for the review
	// request's turn metadata (Rust #44298).
	installationID func() string
	// trustedRootTurnID resolves the reviewed turn's recorded causal root for
	// classification metadata (Rust #41385's
	// turn_metadata_state.root_turn_id). The second result is false when the
	// turn has no trusted lineage, so the review omits root_turn_id instead of
	// guessing one.
	trustedRootTurnID func(threadID, turnID string) (string, bool)
	// newClassificationTurnID mints the reviewer's own turn identity. Rust
	// #41385 treats every Guardian classification as a distinct inference turn;
	// nil uses the package UUIDv7 generator.
	newClassificationTurnID func() string
	// metrics receives the guardian review metrics (Rust's
	// emit_guardian_review_metrics).
	metrics telemetry.TurnMetricSink
	// subagentThread reports whether the review's thread is a delegated
	// subagent, which selects Rust's delegated_subagent approval source.
	subagentThread func(threadID string) bool
	// warn surfaces a guardian warning notification (Rust's
	// EventMsg::GuardianWarning) for a timeout or a failed review.
	warn func(threadID string, message string)
	// tracer opens the reviewer's debug span (Rust #52274's `guardian_review`
	// span with review, thread, turn and tool-call identifiers).
	tracer func() *telemetry.Tracer
}

// defaultGuardianMaxToolCallLag mirrors Rust
// GuardianV2Config::DEFAULT_MAX_TOOL_CALL_LAG (#39001).
const defaultGuardianMaxToolCallLag = 2

// guardianScoreProgress tracks the latest tool call and the latest scored tool
// call per thread (Rust GuardianV2ScoreProgress, #39001): approval review is
// skipped when the score lags by more than max_tool_call_lag tool calls.
type guardianScoreProgress struct {
	latestToolCall       int
	latestScoredToolCall int
	wrapperStarts        []guardianWrapperStart
	// jsExecutions counts `js` executions from Node REPL-backed servers.
	// Setup and reset tools must not consume the first-execution allowance
	// (Rust #41666).
	jsExecutions int
	jsCallIDs    map[string]struct{}
}

func (r *modelGuardianReviewer) reviewTurnTiming(threadID, turnID string) *turn.TimingState {
	if r == nil || r.turnTiming == nil {
		return nil
	}
	return r.turnTiming(strings.TrimSpace(threadID), strings.TrimSpace(turnID))
}

func (r *modelGuardianReviewer) beginApprovalToolCall(threadID, toolCallID string, selection *guardianModelSelection) int {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return 0
	}
	threadID = strings.TrimSpace(threadID)
	toolCallID = strings.TrimSpace(toolCallID)
	r.scoreMu.Lock()
	defer r.scoreMu.Unlock()
	progress := r.ensureScoreProgressLocked(threadID, selection)
	// Tool lifecycle normally records the call before its executor requests an
	// approval. Direct review callers without lifecycle metadata retain the old
	// counting behavior instead of losing the current call from score lag.
	if position := progress.wrapperStartIndexLocked(toolCallID); position > 0 {
		return position
	}
	progress.latestToolCall++
	if toolCallID != "" {
		progress.appendWrapperStartLocked(guardianWrapperStart{
			callID: toolCallID,
			index:  progress.latestToolCall,
		})
	}
	return progress.latestToolCall
}

func (r *modelGuardianReviewer) scoreLag(threadID, toolCallID string, selections ...*guardianModelSelection) int {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return 0
	}
	r.scoreMu.Lock()
	defer r.scoreMu.Unlock()
	progress := r.scoreProgress[threadID]
	if len(selections) > 0 && selections[0] != nil {
		progress = &selections[0].scoreProgress
	}
	if progress == nil {
		return 0
	}
	lag := progress.latestToolCall - progress.latestScoredToolCall
	if lag < 0 {
		lag = 0
	}
	lag -= progress.wrapperDiscountLocked(toolCallID, progress.latestScoredToolCall)
	if lag < 0 {
		return 0
	}
	return lag
}

func (r *modelGuardianReviewer) markScored(threadID string, selection *guardianModelSelection, position int) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	r.scoreMu.Lock()
	defer r.scoreMu.Unlock()
	if selection != nil {
		progress := &selection.scoreProgress
		progress.latestScoredToolCall = max(progress.latestScoredToolCall, position)
	} else if progress := r.scoreProgress[threadID]; progress != nil {
		progress.latestScoredToolCall = progress.latestToolCall
	}
}

// observeNodeReplJSExecution mirrors Rust's `observe_js_execution`: it counts
// only `js` executions on a Node REPL-backed server, so `js_reset` and
// `js_add_node_module_dir` keep the first-execution allowance available
// (Rust #41666). The call id dedupes review retries for one invocation.
func (r *modelGuardianReviewer) observeNodeReplJSExecution(threadID, toolCallID string) int {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return 0
	}
	threadID = strings.TrimSpace(threadID)
	toolCallID = strings.TrimSpace(toolCallID)
	r.scoreMu.Lock()
	defer r.scoreMu.Unlock()
	if r.scoreProgress == nil {
		r.scoreProgress = map[string]*guardianScoreProgress{}
	}
	progress := r.scoreProgress[threadID]
	if progress == nil {
		progress = &guardianScoreProgress{}
		r.scoreProgress[threadID] = progress
	}
	if toolCallID != "" {
		if _, seen := progress.jsCallIDs[toolCallID]; seen {
			return progress.jsExecutions
		}
		if progress.jsCallIDs == nil {
			progress.jsCallIDs = map[string]struct{}{}
		}
		progress.jsCallIDs[toolCallID] = struct{}{}
	}
	progress.jsExecutions++
	return progress.jsExecutions
}

// guardianInitialCUAExecution reports whether the action is a Node REPL `js`
// execution, the operation Rust #41666 fast-approves on its first occurrence.
// Setup and reset tools (`js_reset`, `js_add_node_module_dir`) are deliberately
// excluded so they cannot consume the allowance.
func guardianInitialCUAExecution(action state.Action) bool {
	if strings.TrimSpace(action.Type) != "mcp_tool_call" {
		return false
	}
	switch strings.TrimSpace(action.ToolName) {
	case "js", "browser_js":
	default:
		return false
	}
	return mcp.IsNodeReplBackedConnector(strings.TrimSpace(action.Server), action.ConnectorID)
}

// recordNonDenial mirrors Rust's record_guardian_non_denial: only a completed
// assessment with outcome deny counts as a policy denial, so an approved review
// and every review failure reset the denial window instead.
func (r *modelGuardianReviewer) recordNonDenial(threadID, turnID string) {
	if r == nil || r.breaker == nil {
		return
	}
	target, ok := r.accountingTurnID(threadID, turnID)
	if !ok {
		return
	}
	r.breaker.RecordNonDenial(target)
}

// accountingTurnID picks the turn a Guardian decision applies to. Rust #44866
// records against the session's active turn so a review from an earlier cell
// still accounts for (and can interrupt) the turn that is running now; with no
// active turn there is nothing to account.
func (r *modelGuardianReviewer) accountingTurnID(threadID, turnID string) (string, bool) {
	if r != nil && r.activeTurnID != nil {
		if active := strings.TrimSpace(r.activeTurnID(strings.TrimSpace(threadID))); active != "" {
			return active, true
		}
		return "", false
	}
	return strings.TrimSpace(turnID), true
}

// guardianReviewFailureInstructions mirrors Rust's REVIEW_FAILURE_INSTRUCTIONS.
const guardianReviewFailureInstructions = "The action was not executed because automatic approval review could not be completed. " +
	"This is a review failure, not a determination that the action is unsafe. " +
	"Do not bypass the approval check; resolve the error or ask the user for guidance."

// guardianReviewFailureRationale mirrors Rust's failed-review event rationale
// (guardian-reviewer::complete_review): the assessment could not be completed,
// so the review fails closed. It is also the GuardianWarning text.
func guardianReviewFailureRationale(message string) string {
	return "Automatic approval review failed: " + strings.TrimSpace(message)
}

// guardianStaleAuthorizationInstructions mirrors Rust's
// STALE_AUTHORIZATION_INSTRUCTIONS (#62099): a review that could not finish
// because authorization changed is guidance, not a policy denial.
const guardianStaleAuthorizationInstructions = "The action did not run. Guardian could not complete its review because authorization " +
	"changed; this is not a policy denial. If current instructions authorize the action, " +
	"retry once through Guardian. If authorization is unclear, resolve that uncertainty before " +
	"proceeding. Do not bypass approval or repeatedly retry a failed review."

// guardianReviewFailureMessage mirrors Rust's failed-review rejection: the
// rationale, then the review-failure instructions.
func guardianReviewFailureMessage(message string) string {
	return guardianReviewFailureRationale(message) + "\n" + guardianReviewFailureInstructions
}

// guardianStaleAuthorizationFailureMessage is the failed-review rejection for a
// review abandoned after repeated authorization changes (Rust #62099).
func guardianStaleAuthorizationFailureMessage(message string) string {
	return guardianReviewFailureRationale(message) + "\n" + guardianStaleAuthorizationInstructions
}

// SetMaxToolCallLag configures the per-thread stale-score bound (Rust
// GuardianV2Config::max_tool_call_lag). Non-positive values restore the
// default.
func (r *modelGuardianReviewer) SetMaxToolCallLag(lag int) {
	if r == nil {
		return
	}
	if lag <= 0 {
		lag = defaultGuardianMaxToolCallLag
	}
	r.maxToolCallLag = lag
}

// maxToolCallLagValue resolves the stale-score bound for one review: the
// per-turn resolver (configured value -> model catalog default -> Rust's
// default) wins, then an explicit SetMaxToolCallLag, then the default.
func (r *modelGuardianReviewer) maxToolCallLagValue(threadID, turnID string) int {
	if r == nil {
		return defaultGuardianMaxToolCallLag
	}
	if r.maxToolCallLagFor != nil {
		if lag := r.maxToolCallLagFor(threadID, turnID); lag > 0 {
			return lag
		}
	}
	if r.maxToolCallLag > 0 {
		return r.maxToolCallLag
	}
	return defaultGuardianMaxToolCallLag
}

// guardianAdmittedImages returns the thread's admitted-image ledger, creating it
// on first use. Rust #54278 keeps the admitted history of each reviewer
// conversation, so the ledger is scoped per thread like the score progress.
func (r *modelGuardianReviewer) guardianAdmittedImages(threadID string) *codexctx.GuardianAdmittedImages {
	if r == nil {
		return nil
	}
	r.admittedImagesMu.Lock()
	defer r.admittedImagesMu.Unlock()
	if r.admittedImages == nil {
		r.admittedImages = map[string]*codexctx.GuardianAdmittedImages{}
	}
	ledger := r.admittedImages[threadID]
	if ledger == nil {
		ledger = codexctx.NewGuardianAdmittedImages()
		r.admittedImages[threadID] = ledger
	}
	return ledger
}

// guardianReviewedEvidenceSequence returns the highest node_repl evidence
// sequence the reviewer has already been shown for the thread, mirroring the
// transcript cursor of Rust's reviewer session (#54278).
func (r *modelGuardianReviewer) guardianReviewedEvidenceSequence(threadID string) uint64 {
	if r == nil {
		return 0
	}
	r.reviewedEvidenceMu.Lock()
	defer r.reviewedEvidenceMu.Unlock()
	return r.reviewedEvidence[threadID]
}

// noteGuardianReviewedEvidence advances the thread's evidence cursor. The
// reviewer session keeps the evidence it already admitted, so a later review
// asks only for what was admitted after this one (Rust #54278).
func (r *modelGuardianReviewer) noteGuardianReviewedEvidence(threadID string, sequence uint64) {
	if r == nil || sequence == 0 {
		return
	}
	r.reviewedEvidenceMu.Lock()
	defer r.reviewedEvidenceMu.Unlock()
	if r.reviewedEvidence == nil {
		r.reviewedEvidence = map[string]uint64{}
	}
	if sequence > r.reviewedEvidence[threadID] {
		r.reviewedEvidence[threadID] = sequence
	}
}

type guardianSessionRunner struct {
	mu       sync.Mutex
	agent    model.AgentRunner
	previous string
	seeded   string
	// previousFromPrewarm marks r.previous as the response the reviewer
	// prewarm prepared, so the first review is tagged after_prewarm
	// (Rust #48812).
	previousFromPrewarm bool
	// policyInitialized/policy mirror Rust #41919: a changed effective Node
	// REPL policy invalidates a cached reviewer session.
	policyInitialized bool
	policy            string
	// priorReview mirrors Rust's ConversationState::cursor: set once review
	// input was admitted by the guardian session, even if inference failed. The
	// next review therefore reports had_prior_review_context = true.
	priorReview bool
	// completedReviews mirrors Rust's ConversationState::completed_review_count.
	// A failed review may admit its input without counting as completed (#54264).
	completedReviews int
	// lastUsage is the reviewer's most recent total token usage. Rust #57494
	// measures reviewer history before admitting new images; the last completed
	// response is the closest host-owned equivalent in Go.
	lastUsage int64
	// totalUsage accumulates every completed response the reviewer session paid
	// for, mirroring the verdict thread's total_token_usage. One review attempt
	// can issue more than one model request, so an attempt's cost is the delta
	// of this total rather than the last response's own usage (#65312).
	totalUsage model.AgentUsage
	// reviewerHistory is the committed per-thread list of Guardian harness
	// metadata that the reusable reviewer conversation already admitted
	// (Rust #70342). Pending attempts never enter it until committed.
	reviewerHistory map[string][]*retainedctx.HarnessMetadata
}

type guardianReviewHistoryCheckpoint struct {
	previous        string
	seeded          string
	reviewerHistory map[string][]*retainedctx.HarnessMetadata
}

func (r *guardianSessionRunner) reviewHistoryCheckpoint() guardianReviewHistoryCheckpoint {
	if r == nil {
		return guardianReviewHistoryCheckpoint{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return guardianReviewHistoryCheckpoint{previous: r.previous, seeded: r.seeded, reviewerHistory: cloneGuardianReviewerHistoryMap(r.reviewerHistory)}
}

// rollbackReviewHistory restores the last committed reviewer checkpoint after a
// stale allow. The invalidated attempt's response id must not become the next
// attempt's parent, while earlier valid reviewer context stays reusable.
func (r *guardianSessionRunner) rollbackReviewHistory(checkpoint guardianReviewHistoryCheckpoint) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.previous = checkpoint.previous
	r.seeded = checkpoint.seeded
	r.reviewerHistory = cloneGuardianReviewerHistoryMap(checkpoint.reviewerHistory)
	r.mu.Unlock()
}

func cloneGuardianReviewerHistoryMap(source map[string][]*retainedctx.HarnessMetadata) map[string][]*retainedctx.HarnessMetadata {
	if source == nil {
		return nil
	}
	clone := make(map[string][]*retainedctx.HarnessMetadata, len(source))
	for key, history := range source {
		copyHistory := make([]*retainedctx.HarnessMetadata, 0, len(history))
		for _, metadata := range history {
			copyHistory = append(copyHistory, cloneGuardianHarnessMetadata(metadata))
		}
		clone[key] = copyHistory
	}
	return clone
}

func cloneGuardianHarnessMetadata(metadata *retainedctx.HarnessMetadata) *retainedctx.HarnessMetadata {
	if metadata == nil {
		return nil
	}
	copyValue := *metadata
	copyValue.GuardianSources = append([]retainedctx.RetainedSource(nil), metadata.GuardianSources...)
	if metadata.GuardianSenderSource != nil {
		source := *metadata.GuardianSenderSource
		copyValue.GuardianSenderSource = &source
	}
	if metadata.GuardianRetainedOmissions != nil {
		omissions := *metadata.GuardianRetainedOmissions
		copyValue.GuardianRetainedOmissions = &omissions
	}
	return &copyValue
}

// reviewerHistoryFor returns a snapshot of the admitted reviewer metadata for
// one thread so prompt composition never aliases the committed ledger.
func (r *guardianSessionRunner) reviewerHistoryFor(threadID string) []*retainedctx.HarnessMetadata {
	if r == nil {
		return nil
	}
	key := strings.TrimSpace(threadID)
	r.mu.Lock()
	defer r.mu.Unlock()
	history := r.reviewerHistory[key]
	clone := make([]*retainedctx.HarnessMetadata, 0, len(history))
	for _, metadata := range history {
		clone = append(clone, cloneGuardianHarnessMetadata(metadata))
	}
	return clone
}

// commitReviewerHistory appends metadata for a review that the session
// actually admitted. A nil metadata result is not delivery proof and records
// nothing. metadata may describe a message carrying no retained sources only if
// later code needs it; source-bearing metadata is appended once per attempt.
func (r *guardianSessionRunner) commitReviewerHistory(threadID string, metadata *retainedctx.HarnessMetadata) {
	if r == nil || metadata == nil {
		return
	}
	key := strings.TrimSpace(threadID)
	r.mu.Lock()
	if r.reviewerHistory == nil {
		r.reviewerHistory = map[string][]*retainedctx.HarnessMetadata{}
	}
	r.reviewerHistory[key] = append(r.reviewerHistory[key], cloneGuardianHarnessMetadata(metadata))
	r.mu.Unlock()
}

func (r *guardianSessionRunner) clearReviewerHistory(threadID string) {
	if r == nil {
		return
	}
	key := strings.TrimSpace(threadID)
	r.mu.Lock()
	if key == "" {
		r.reviewerHistory = nil
	} else if r.reviewerHistory != nil {
		delete(r.reviewerHistory, key)
		if len(r.reviewerHistory) == 0 {
			r.reviewerHistory = nil
		}
	}
	r.mu.Unlock()
}

// discardReviewHistory drops the reusable reviewer session after a failed or
// invalidated follow-up (Rust SessionDisposition::Discard). The next review
// starts a fresh trunk and cannot continue the discarded assessment.
func (r *guardianSessionRunner) discardReviewHistory() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.previous = ""
	r.seeded = ""
	r.previousFromPrewarm = false
	r.priorReview = false
	r.completedReviews = 0
	r.lastUsage = 0
	r.reviewerHistory = nil
	r.mu.Unlock()
}

// EnsureReviewPolicy invalidates the cached reviewer session when the
// effective Node REPL policy changes (#41919). An explicitly empty policy is
// distinct from an unset one: it suppresses policy injection and must not reuse
// a session created with the bundled policy.
func (r *guardianSessionRunner) EnsureReviewPolicy(policy string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.policyInitialized && r.policy != policy {
		r.previous = ""
		r.seeded = ""
		r.reviewerHistory = nil
	}
	r.policyInitialized = true
	r.policy = policy
}

// reviewSessionAttribution mirrors Rust's GuardianReviewSessionKind selection
// plus the prior-review cursor: a session seeded from the parent's compaction is
// an ephemeral fork, a session with a previous response is the reused trunk, and
// anything else is a new trunk.
func (r *guardianSessionRunner) reviewSessionAttribution() (kind string, hadPriorContext *bool) {
	if r == nil {
		kind = "none"
		return kind, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case strings.TrimSpace(r.seeded) != "":
		kind = "ephemeral_forked"
	case strings.TrimSpace(r.previous) != "":
		kind = "trunk_reused"
	default:
		kind = "trunk_new"
	}
	prior := r.priorReview
	return kind, &prior
}

// admitTranscript mirrors Rust's ConversationState::admit_transcript (#54264):
// input retained by the live conversation advances the transcript cursor even
// when inference failed, without counting as a completed review.
func (r *guardianSessionRunner) admitTranscript() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.priorReview = true
	r.mu.Unlock()
}

// completeReview mirrors Rust's ConversationState::complete_review: a completed
// assessment advances the cursor and the completed-review count.
func (r *guardianSessionRunner) completeReview() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.priorReview = true
	r.completedReviews++
	r.mu.Unlock()
}

// markPriorReview records that a review ran in this guardian session. Any
// submitted review turn admits its input, so a later review builds on it.
func (r *guardianSessionRunner) markPriorReview() {
	r.admitTranscript()
}

// completedReviewCount exposes Rust's completed_review_count for attribution and
// tests; admission without completion (#54264) leaves it unchanged.
func (r *guardianSessionRunner) completedReviewCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.completedReviews
}

type guardianPrewarmer interface {
	Prewarm(context.Context, *model.AgentRequest) (*model.AgentResponse, error)
}

type guardianWebSocketRunner interface {
	RunWebSocket(context.Context, *model.AgentRequest) (*model.AgentResponse, error)
}

func (r *guardianSessionRunner) Prewarm(ctx context.Context) error {
	return r.PrewarmWithRequestCountry(ctx, protocol.RequestCountry{})
}

// PrewarmWithRequestCountry arms the reviewer trunk with the captured parent
// step country so the generate:false warmup matches the review request
// (Rust #61535 startup prewarm settings capture).
func (r *guardianSessionRunner) PrewarmWithRequestCountry(ctx context.Context, country protocol.RequestCountry) error {
	if r == nil || r.agent == nil {
		return nil
	}
	prewarmer, ok := r.agent.(guardianPrewarmer)
	if !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.previous != "" {
		return nil
	}
	response, err := prewarmer.Prewarm(ctx, &model.AgentRequest{
		Model: model.DefaultApprovalReviewPreferredModel, TaskKind: model.AgentTaskReview, Originator: "guardian",
		ClientMetadata: map[string]string{"x-openai-subagent": "guardian"},
		RequestCountry: country,
	})
	if err == nil && response != nil && strings.TrimSpace(response.ResponseID) != "" {
		r.previous = strings.TrimSpace(response.ResponseID)
		r.previousFromPrewarm = true
	}
	return err
}

// takePrewarm hands the prewarmed trunk response to the first thread-owned
// reviewer session (Rust #44252 pool prewarm). The trunk keeps the response for
// a review that uses the trunk key directly, but only one session reports it as
// the after-prewarm continuation.
func (r *guardianSessionRunner) takePrewarm() (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.previousFromPrewarm || strings.TrimSpace(r.previous) == "" {
		return "", false
	}
	r.previousFromPrewarm = false
	return r.previous, true
}

// adoptPrewarm starts a new thread-owned session from the prewarmed response so
// its first review continues the trunk instead of opening an unrelated chain.
func (r *guardianSessionRunner) adoptPrewarm(previous string) {
	if r == nil || strings.TrimSpace(previous) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.previous = strings.TrimSpace(previous)
	r.previousFromPrewarm = true
}

func (r *guardianSessionRunner) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if r == nil || r.agent == nil {
		return nil, errors.New("guardian session runner is unavailable")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	clone := *request
	clone.ClientMetadata = cloneStringMap(request.ClientMetadata)
	clone.PreviousResponseFromPrewarm = false
	if strings.TrimSpace(request.PreviousResponseID) != "" && strings.TrimSpace(r.seeded) != "" {
		clone.PreviousResponseID = strings.TrimSpace(r.seeded)
		r.previous = strings.TrimSpace(r.seeded)
		r.seeded = ""
	} else if strings.TrimSpace(request.PreviousResponseID) != "" {
		// A caller-provided seed (e.g. from SeedForReview after a compaction
		// reset) takes precedence until the session produces its own response.
		clone.PreviousResponseID = strings.TrimSpace(request.PreviousResponseID)
		r.previous = strings.TrimSpace(request.PreviousResponseID)
	} else {
		clone.PreviousResponseID = r.previous
		clone.PreviousResponseFromPrewarm = r.previousFromPrewarm
	}
	r.previousFromPrewarm = false
	clone.Store = false
	var response *model.AgentResponse
	var err error
	if r.previous != "" {
		if ws, ok := r.agent.(guardianWebSocketRunner); ok {
			response, err = ws.RunWebSocket(ctx, &clone)
			if err != nil {
				clone.PreviousResponseID = ""
				clone.PreviousResponseFromPrewarm = false
				r.previous = ""
				response, err = r.agent.Run(ctx, &clone)
			}
		} else {
			response, err = r.agent.Run(ctx, &clone)
		}
	} else {
		response, err = r.agent.Run(ctx, &clone)
	}
	if err == nil && response != nil && strings.TrimSpace(response.ResponseID) != "" {
		r.previous = strings.TrimSpace(response.ResponseID)
	}
	if err == nil && response != nil {
		r.lastUsage = model.AgentUsageTotalTokens(response.Usage)
		r.totalUsage = guardianAccumulateUsage(r.totalUsage, response.Usage)
	}
	return response, err
}

// guardianAccumulateUsage adds one response's usage to a running total.
func guardianAccumulateUsage(total, usage model.AgentUsage) model.AgentUsage {
	total.InputTokens += usage.InputTokens
	total.CachedInputTokens += usage.CachedInputTokens
	total.CacheWriteInputTokens += usage.CacheWriteInputTokens
	total.OutputTokens += usage.OutputTokens
	total.ReasoningOutputTokens += usage.ReasoningOutputTokens
	total.TotalTokens += model.AgentUsageTotalTokens(usage)
	return total
}

// guardianUsageDelta mirrors the guardian reviewer's token_usage_delta: each
// field is the reported difference, never negative, and the rollout budget
// units are not carried over.
func guardianUsageDelta(start, end model.AgentUsage) model.AgentUsage {
	delta := func(before, after int64) int64 {
		if after <= before {
			return 0
		}
		return after - before
	}
	return model.AgentUsage{
		InputTokens:           delta(start.InputTokens, end.InputTokens),
		CachedInputTokens:     delta(start.CachedInputTokens, end.CachedInputTokens),
		CacheWriteInputTokens: delta(start.CacheWriteInputTokens, end.CacheWriteInputTokens),
		OutputTokens:          delta(start.OutputTokens, end.OutputTokens),
		ReasoningOutputTokens: delta(start.ReasoningOutputTokens, end.ReasoningOutputTokens),
		TotalTokens:           delta(start.TotalTokens, end.TotalTokens),
	}
}

// guardianUsageReported reports whether an attempt's delta carries any usage.
func guardianUsageReported(usage model.AgentUsage) bool {
	return usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.TotalTokens > 0
}

// usageTotal reports the session's cumulative token usage, which is what an
// attempt's cost is measured against.
func (r *guardianSessionRunner) usageTotal() model.AgentUsage {
	if r == nil {
		return model.AgentUsage{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.totalUsage
}

func (r *guardianSessionRunner) lastUsageTokens() int64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastUsage
}

// RunIsolated mirrors Rust ReviewerPool::review_isolated (#57522): one review
// in a temporary session that neither reads nor replaces the reusable reviewer.
// The request is built without a previous response or cached snapshot, so the
// prewarmed session stays available for the next regular review.
func (r *guardianSessionRunner) RunIsolated(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if r == nil || r.agent == nil {
		return nil, errors.New("guardian session runner is unavailable")
	}
	if request == nil {
		return nil, errors.New("guardian request is nil")
	}
	clone := *request
	clone.ClientMetadata = cloneStringMap(request.ClientMetadata)
	clone.PreviousResponseID = ""
	clone.Store = false
	return r.agent.Run(ctx, &clone)
}

// ResetAfterParentCompaction restarts the review session seeded with the
// latest encrypted parent compaction response ID (Rust c2bcb9a26b
// guardian_reuse_parent_compaction). An empty responseID keeps the existing
// reviewer so its authorization and restriction context is preserved.
func (r *guardianSessionRunner) ResetAfterParentCompaction(responseID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.TrimSpace(responseID) != "" {
		r.previous = ""
		r.seeded = strings.TrimSpace(responseID)
		r.reviewerHistory = nil
		return
	}
	// No reusable compaction: preserve the current reviewer context.
}

// DropStaleParentCompaction clears the seeded parent-compaction checkpoint so
// strict Guardian thread-context sessions cannot reuse an unusable or
// incompatible parent checkpoint (Rust #42852).
func (r *guardianSessionRunner) DropStaleParentCompaction() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.previous = ""
	r.seeded = ""
	r.reviewerHistory = nil
	r.mu.Unlock()
}

// RolloverForContext starts a fresh reviewer response chain after the review
// model reports context exhaustion. The prompt builder replays the complete
// transcript, so clearing the previous response restores the context that the
// exhausted session can no longer carry.
func (r *guardianSessionRunner) RolloverForContext() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.previous = ""
	r.seeded = ""
	r.reviewerHistory = nil
	r.mu.Unlock()
}

// ResetForParentHistoryReset invalidates the reusable reviewer after the parent
// conversation history was replaced destructively without a compaction
// checkpoint (Rust #45413). Rust folds a reset version into the review-session
// reuse key, so the first review after a summary-free reset starts a new trunk
// with no carried rationale and reports had_prior_review_context = false.
func (r *guardianSessionRunner) ResetForParentHistoryReset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.previous = ""
	r.seeded = ""
	r.previousFromPrewarm = false
	r.priorReview = false
	r.completedReviews = 0
	r.lastUsage = 0
	r.reviewerHistory = nil
}

func (r *guardianSessionRunner) SeedForReview(request *model.AgentRequest) {
	if r == nil || request == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.TrimSpace(r.seeded) != "" {
		request.PreviousResponseID = strings.TrimSpace(r.seeded)
	}
}

// guardianAppendDeliveredEvidence renders the originals a Guardian inbox
// admitted for this request. Rust injects them into the reviewer's retained
// thread; Go's reviewer is a model conversation, so the same items travel with
// the request that follows the delivery.
func guardianDeliveredEvidenceLines(items []agentboard.GuardianEvidenceItem) []string {
	lines := make([]string, 0, len(items)*2)
	for _, item := range items {
		label := strings.Trim(strings.TrimSpace(item.Namespace)+"."+strings.TrimSpace(item.Name), ". ")
		if label != "" {
			lines = append(lines, "guardian evidence ("+label+"):")
		} else {
			lines = append(lines, "guardian evidence:")
		}
		lines = append(lines, item.Text)
	}
	return lines
}

// guardianReviewContext applies the configured overall review budget. A
// non-positive timeout means unlimited: the review keeps the caller's
// cancellation and the independent transport timeouts (Rust #56371).
func guardianReviewContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// useGuardianAgent binds review sessions to the host-selected Guardian
// provider's runner (Rust #62588). The reviewer keeps its own per-thread
// response chains, so switching providers never continues an actor chain.
func (r *modelGuardianReviewer) useGuardianAgent(agent model.AgentRunner) {
	if r == nil || agent == nil {
		return
	}
	r.sessionsMu.Lock()
	r.guardianAgent = agent
	r.sessions = map[string]*guardianSessionRunner{}
	r.sessionsMu.Unlock()
	r.retainedOmissionsMu.Lock()
	r.retainedOmissions = nil
	r.retainedOmissionsMu.Unlock()
}

func newModelGuardianReviewer(agent model.AgentRunner) GuardianReviewer {
	if agent == nil {
		return nil
	}
	return &modelGuardianReviewer{
		agent: agent, store: state.NewReviewStore(), sessions: map[string]*guardianSessionRunner{},
		breaker: state.NewCircuitBreaker(), scoreProgress: map[string]*guardianScoreProgress{},
		maxToolCallLag: defaultGuardianMaxToolCallLag, timeout: state.ReviewTimeout,
	}
}

func (r *modelGuardianReviewer) Prewarm(ctx context.Context) error {
	return r.PrewarmWithRequestCountry(ctx, protocol.RequestCountry{})
}

// PrewarmWithRequestCountry mirrors Rust prepare_review_prewarm, which captures
// the parent startup turn's request country before warming the reviewer pool.
func (r *modelGuardianReviewer) PrewarmWithRequestCountry(ctx context.Context, country protocol.RequestCountry) error {
	if r == nil || r.agent == nil {
		return nil
	}
	return r.sessionFor(guardianReviewerTrunkSession).PrewarmWithRequestCountry(ctx, country)
}

// guardianReviewerTrunkSession is the session that receives startup prewarming
// (Rust #44252's prewarmed pool trunk). The first thread-owned review adopts it
// and later threads start their own chains.
const guardianReviewerTrunkSession = ""

// sessionFor returns the reusable reviewer session for one thread. A reviewer
// built around an explicit session runner keeps sharing it; a reviewer built
// from a plain agent gives every thread its own session, so concurrently forked
// threads cannot continue each other's response chain (Rust #44252
// ReviewerPool).
func (r *modelGuardianReviewer) sessionFor(threadID string) *guardianSessionRunner {
	if r == nil || r.agent == nil {
		return nil
	}
	runner := r.agent
	r.sessionsMu.Lock()
	if r.guardianAgent != nil {
		runner = r.guardianAgent
	}
	r.sessionsMu.Unlock()
	if sessionRunner, ok := runner.(*guardianSessionRunner); ok {
		return sessionRunner
	}
	key := strings.TrimSpace(threadID)
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	if r.sessions == nil {
		r.sessions = map[string]*guardianSessionRunner{}
	}
	if session := r.sessions[key]; session != nil {
		return session
	}
	session := &guardianSessionRunner{agent: runner}
	if key != guardianReviewerTrunkSession {
		if trunk := r.sessions[guardianReviewerTrunkSession]; trunk != nil {
			if previous, ok := trunk.takePrewarm(); ok {
				session.adoptPrewarm(previous)
			}
		}
	}
	r.sessions[key] = session
	return session
}

// existingSessionFor returns the reviewer a thread already owns. Lifecycle
// resets use it so they never create reviewer state for a thread that has not
// reviewed yet.
func (r *modelGuardianReviewer) existingSessionFor(threadID string) *guardianSessionRunner {
	if r == nil || r.agent == nil {
		return nil
	}
	if runner, ok := r.agent.(*guardianSessionRunner); ok {
		return runner
	}
	r.sessionsMu.Lock()
	defer r.sessionsMu.Unlock()
	return r.sessions[strings.TrimSpace(threadID)]
}

// DropThreadSession discards the reusable reviewer owned by one thread. Rust
// keeps the ReviewerPool and its ReviewerTasks in the thread store, so the
// thread-stop hook is what tears them down (#45672); Go's reusable reviewer is
// host-owned, so unloading the thread is the same ownership boundary and the
// thread's response chain, prior-review cursor and completed count go with it.
// An explicitly supplied session runner is shared by construction and stays.
func (r *modelGuardianReviewer) DropThreadSession(threadID string) {
	if r == nil {
		return
	}
	key := strings.TrimSpace(threadID)
	if key == "" {
		return
	}
	if shared, ok := r.agent.(*guardianSessionRunner); ok {
		shared.clearReviewerHistory(key)
		return
	}
	r.sessionsMu.Lock()
	session := r.sessions[key]
	delete(r.sessions, key)
	r.sessionsMu.Unlock()
	if session != nil {
		session.clearReviewerHistory(key)
	}
	// Rust #62136: a replacement reviewer replays the inbox, so the retired
	// conversation's delivery cursor goes with it.
	r.evidenceMu.Lock()
	if r.evidenceAdmitted != nil {
		delete(r.evidenceAdmitted, key)
	}
	r.evidenceMu.Unlock()
}

// deliverGuardianEvidence drains the actor's Guardian inbox into this verdict
// before the conversation is reserved for it, so an idle reviewer still receives
// originals routed to it (Rust #62136). Each queued original reaches one
// reviewer conversation once; a delivery failure degrades to a review without
// the new evidence instead of failing the approval.
func (r *modelGuardianReviewer) deliverGuardianEvidence(ctx context.Context, threadID string) []agentboard.GuardianEvidenceItem {
	if r == nil || r.evidenceDelivery == nil {
		return nil
	}
	key := strings.TrimSpace(threadID)
	if key == "" {
		return nil
	}
	r.evidenceMu.Lock()
	delivered := r.evidenceAdmitted[key]
	r.evidenceMu.Unlock()
	items, through, err := r.evidenceDelivery(ctx, key, delivered)
	if err != nil || through <= delivered {
		return nil
	}
	r.evidenceMu.Lock()
	if r.evidenceAdmitted == nil {
		r.evidenceAdmitted = map[string]int{}
	}
	r.evidenceAdmitted[key] = through
	r.evidenceMu.Unlock()
	return items
}

// guardianThreadReviewerSession is implemented by reviewers that own reusable
// per-thread sessions.
type guardianThreadReviewerSession interface {
	DropThreadSession(threadID string)
}

// discardExhaustedReviewerSession mirrors Rust #44569's ExhaustedReviewBudget
// handling: a reviewer session that exhausted the complete-request budget is
// discarded, so the next review rebuilds its context instead of inheriting the
// truncated attempt.
func (r *modelGuardianReviewer) discardExhaustedReviewerSession(threadID string, session *guardianSessionRunner) {
	if session != nil {
		session.ResetForParentHistoryReset()
	}
	r.DropThreadSession(threadID)
}

// forgetGuardianReviewerSession drops a closed thread's reusable reviewer with
// the rest of its runtime state (Rust #45672 moves reviewer lifetime ownership
// into the thread lifecycle).
func (r *RuntimeRouter) forgetGuardianReviewerSession(threadID string) {
	if r == nil || r.services.GuardianReviewer == nil {
		return
	}
	owner, ok := r.services.GuardianReviewer.(guardianThreadReviewerSession)
	if !ok {
		return
	}
	owner.DropThreadSession(threadID)
}

// Review reports the decision and rejection message of one approval review.
// Callers that need Guardian's structured assessment use ReviewAssessment.
func (r *modelGuardianReviewer) Review(ctx context.Context, threadID, turnID, targetItemID string, action state.Action) (state.ReviewDecision, string, error) {
	decision, _, reason, err := r.review(ctx, threadID, turnID, targetItemID, action)
	return decision, reason, err
}

// ReviewAssessment reports the structured assessment behind one review, so a
// direct review returns the same risk level, authorization and rationale as a
// live approval (Rust #58028/#58119 thread/guardianReview). The assessment is
// nil for decisions that never reached an assessment (fast approvals, failed
// or cancelled reviews).
func (r *modelGuardianReviewer) ReviewAssessment(ctx context.Context, threadID, turnID, targetItemID string, action state.Action) (state.ReviewDecision, *state.Assessment, string, error) {
	return r.review(ctx, threadID, turnID, targetItemID, action)
}

// review runs one verdict and records the synchronous half of the Guardian
// probe comparison (Rust #62571). The record is written for every outcome so
// the tool and sync observations share the action id.
func (r *modelGuardianReviewer) review(ctx context.Context, threadID, turnID, targetItemID string, action state.Action) (state.ReviewDecision, *state.Assessment, string, error) {
	decision, assessment, message, err := r.reviewOutcome(ctx, threadID, turnID, targetItemID, action)
	r.logGuardianSyncProbeComparison(threadID, turnID, targetItemID, decision, err)
	return decision, assessment, message, err
}

// startShadowReview launches the Guardian V3 shadow comparison for a fresh
// review. Preparation and inference are shared; the shadow never publishes
// evidence, client events, feedback or a decision (Rust #64782).
func (r *modelGuardianReviewer) startShadowReview(ctx context.Context, threadID, turnID, itemID string, action state.Action, reason state.GuardianReviewReason, started time.Time) func(state.ReviewDecision, *state.Assessment) {
	if r == nil || r.shadowReview == nil || reason != state.GuardianReviewReasonFreshRequired {
		return nil
	}
	return r.shadowReview(ctx, threadID, turnID, itemID, action, started)
}

func (r *modelGuardianReviewer) reviewOutcome(ctx context.Context, threadID, turnID, targetItemID string, action state.Action) (finalDecision state.ReviewDecision, finalAssessment *state.Assessment, finalMessage string, finalErr error) {
	if r == nil || r.agent == nil {
		return state.DecisionAborted, nil, "", errors.New("guardian reviewer is unavailable")
	}
	session := r.sessionFor(threadID)
	// Rust #51330 (f5fa209bb0, ext/guardian-reviewer/src/routing.rs): the total
	// decision timer wraps the complete approval decision -- fast decisions,
	// preparation failures and cancellation, not just the model review that
	// emitGuardianReviewMetrics times. Rust's `decide` has no unavailable arm, so
	// the guard above stays outside the timer.
	decisionStartedAt := time.Now()
	defer r.recordGuardianDecisionDuration(decisionStartedAt)
	// Rust #57710 installs the parent response snapshot for the exclusive
	// lifetime of one review, including its inference retries.
	parentResponse := guardianParentResponseSnapshot(r, threadID, turnID)
	// Rust #55591 (ext/guardian-reviewer/src/routing.rs): the blocking guard
	// wraps the complete decision -- fast decisions, preparation and
	// cancellation -- so the thread's approval-wait union is charged to the
	// turn that serviced it.
	if release := r.blocking.enter(threadID); release != nil {
		defer release()
	}
	// Rust #45693 (guardian-reviewer/src/routing.rs ReviewRequest::decide):
	// cancellation is checked before the routing contributors run, and a
	// cancelled operation reports Abort rather than a fast approval. Go's
	// reviewer has no contributor registry or cached approvals, so the
	// equivalent guard is this single check ahead of the full-access and
	// user-approval-mode fast paths.
	if ctx != nil && ctx.Err() != nil {
		return state.DecisionAborted, nil, "", nil
	}
	// Rust #57433: a native tool call keeps review accounting and metrics but has
	// no action-specific client assessment event, so its started/completed
	// notifications are suppressed while the review still runs.
	nativeToolCall := strings.TrimSpace(action.Type) == state.ActionNativeToolCall
	emit := r.emit
	if nativeToolCall {
		emit = func(string, *state.Event) {}
	}
	// Rust #57207: bind the review to its owning tool invocation before any
	// blocking work starts. When the owner is unknown, invalidate the turn's
	// capture instead of charging an unrelated call.
	var reviewExecution *criticalpath.ReviewExecution
	if timing := r.reviewTurnTiming(threadID, turnID); timing.CriticalPathCaptureEnabled() {
		timingCallID := targetItemID
		if override, ok := guardianTimingCallIDFromContext(ctx); ok {
			timingCallID = override
		}
		if guard := timing.DirectToolTimings().StartReviewForTurn(timingCallID, turnID); guard != nil {
			reviewExecution = guard.ReviewExecution()
			defer guard.End()
		} else {
			timing.InvalidateCriticalPath(turn.CriticalPathReasonUnattributedReview)
		}
	}
	// Rust #39001: skip approval review when the latest risk score lags by more
	// than max_tool_call_lag tool calls. The Go simplified reviewer fails closed
	// (no stale-score auto-approval), mirroring the stale-data guard while
	// keeping the established refuse-approval convention.
	step := guardianIssuingStepFor(ctx, threadID, turnID)
	var selection *guardianModelSelection
	maxToolLag := 0
	if step != nil {
		selection = step.selection
		maxToolLag = step.maxToolLag
	} else {
		maxToolLag = r.maxToolCallLagValue(threadID, turnID)
	}
	if maxToolLag > 0 && r.scoreLag(threadID, targetItemID, selection) > maxToolLag {
		return state.DecisionDenied, nil, "guardian review skipped: risk score lag exceeds max_tool_call_lag", nil
	}
	if r.fullAccess != nil && r.fullAccess(threadID, turnID) {
		if r.fastDecision != nil {
			r.fastDecision(ctx, threadID, turnID, targetItemID)
		}
		return state.DecisionApproved, nil, "full access", nil
	}
	// Rust #41666: the first `js` execution from a Node REPL-backed server never
	// waits for synchronous review. The asynchronous classifier still runs, and
	// setup/reset tools do not consume the allowance, so every later execution
	// follows the normal policy.
	if guardianInitialCUAExecution(action) {
		allowsInitialCUA := false
		if step != nil {
			allowsInitialCUA = step.selection.info.AllowsInitialCUACall()
		} else if r.allowsInitialCUACall != nil {
			allowsInitialCUA = r.allowsInitialCUACall(threadID, turnID)
		}
		if executions := r.observeNodeReplJSExecution(threadID, targetItemID); executions == 1 && allowsInitialCUA {
			if r.fastDecision != nil {
				r.fastDecision(ctx, threadID, turnID, targetItemID)
			}
			if r.metrics != nil {
				r.metrics.Counter(telemetry.GuardianV2FastDecisionMetric, 1, map[string]string{
					"decision": "approved", "reason": "initial_cua_call",
				})
			}
			return state.DecisionApproved, nil, "initial computer use call", nil
		}
	}
	// Rust #64810: a hook rewrite or an elicitation without a live approval
	// context cannot reuse a score for the original action.
	requiredReview := guardianRequireSynchronousReviewFromContext(ctx) ||
		(r.requiredReview != nil && r.requiredReview(threadID, turnID))
	reviewReason := state.GuardianReviewReasonPolicy
	if requiredReview {
		reviewReason = state.GuardianReviewReasonFreshRequired
	}
	// Rust #44569: a cached low-risk assessment must not cover an action the
	// reviewer could never admit, including expanded approval arguments. An
	// oversized action always runs the full review (which defers to the user or
	// fails closed), while later small actions keep reusing their score.
	oversizedAction := r.guardianActionExceedsReviewBudget(threadID, turnID, action, session)
	if !requiredReview && oversizedAction {
		// Rust's cached_evidence reports an oversized action as a scoring
		// failure before it can reuse a score.
		reviewReason = state.GuardianReviewReasonScoringFailure
	}
	// Rust #58075: a final serving assessment may replace the synchronous
	// review for a low-risk action. An explicit fresh-review requirement, an
	// elevated-risk value, or a stale/incomplete authorization still runs the
	// full review below.
	if r.servingAssessment != nil && !requiredReview && !oversizedAction {
		if assessment := r.servingAssessment(threadID, turnID, targetItemID); assessment != nil {
			current := state.ServingAuthorization{}
			if r.servingAuthorization != nil {
				current = r.servingAuthorization(threadID, turnID)
			}
			// Rust #59489: MCP prepares the call after the response is scored, so
			// a low score issued for the turn's primary rules must not skip the
			// review when the prepared server owner's rules differ.
			ownerPermissionsMatch := true
			if origin := guardianReviewOriginFromContext(ctx); origin != nil && origin.MCPOwnerPermissions {
				ownerPermissionsMatch = guardianServingOwnerAuthorizationMatches(origin, assessment.Authorization)
			}
			// Rust #59642 rechecks the requesting turn's captured reviewer and
			// model requirements after the score authorization is collected, so a
			// policy tightened while scoring was in flight cannot be skipped by a
			// cached low-risk assessment.
			requiredReview = requiredReview || (r.requiredReview != nil && r.requiredReview(threadID, turnID))
			if requiredReview {
				reviewReason = state.GuardianReviewReasonFreshRequired
			}
			// A delayed tool keeps its original reviewer, but its old serving score
			// cannot authorize an action after the active selection has changed.
			if r.servingAuthorization != nil {
				current = r.servingAuthorization(threadID, turnID)
			}
			selectionMatches := step == nil || step.selection.generation == current.ModelSelection
			if !requiredReview && selectionMatches && ownerPermissionsMatch && assessment.AllowsSynchronousReviewSkip(current) {
				position := r.beginApprovalToolCall(threadID, targetItemID, selection)
				r.markScored(threadID, selection, position)
				if r.fastDecision != nil {
					r.fastDecision(ctx, threadID, turnID, targetItemID)
				}
				if r.metrics != nil {
					r.metrics.Counter(telemetry.GuardianReviewRouteMetric, 1, map[string]string{
						"route": "serving_assessment", "reason": "low_risk",
					})
				}
				return state.DecisionApproved, nil, "serving assessment", nil
			}
			if !requiredReview {
				switch {
				case assessment.RequiresReview:
					reviewReason = state.GuardianReviewReasonElevatedRisk
				case !assessment.Authorization.RetainedContextComplete:
					// Rust's cached_evidence treats an incomplete retained context
					// as a policy-driven review rather than a changed authorization.
					reviewReason = state.GuardianReviewReasonPolicy
				default:
					reviewReason = state.GuardianReviewReasonAuthorizationChanged
				}
			}
		}
	}
	if !requiredReview && r.approvalsReviewer != nil && strings.EqualFold(r.approvalsReviewer(threadID, turnID), string(config.ApprovalsReviewerUser)) &&
		action.Type == "mcp_tool_call" &&
		mcp.IsNodeReplBackedConnector(strings.TrimSpace(action.Server), action.ConnectorID) &&
		strings.EqualFold(strings.TrimSpace(action.ToolName), "js") {
		if r.fastDecision != nil {
			r.fastDecision(ctx, threadID, turnID, targetItemID)
		}
		return state.DecisionApproved, nil, "user approval mode", nil
	}
	scorePosition := r.beginApprovalToolCall(threadID, targetItemID, selection)
	// The review attempt starts here: Rust builds ReviewReport/tracking before
	// the prompt, and the metrics duration is measured from that point.
	if r.metrics != nil {
		// Rust #55347: a synchronous model review that did not race an async
		// approval is the `required_sync` route. Go's reviewer is synchronous,
		// so the distinction is the configured fresh-review requirement.
		r.metrics.Counter(telemetry.GuardianReviewRouteMetric, 1, map[string]string{
			"route": "required_sync", "reason": string(reviewReason),
		})
	}
	reviewStartedAt := time.Now()
	// Rust #64782: only a review that needs a fresh verdict is shadowed. A
	// cached score or a fast approval would only duplicate itself.
	if liveReport := r.startShadowReview(ctx, threadID, turnID, targetItemID, action, reviewReason, reviewStartedAt); liveReport != nil {
		defer func() { liveReport(finalDecision, finalAssessment) }()
	}
	attribution := r.newGuardianReviewAttribution(threadID, turnID, action)
	feedbackCapture := &guardianReviewFeedbackCapture{}
	defer func() {
		if r.feedbackCaptureEnabled != nil && !r.feedbackCaptureEnabled(threadID) {
			return
		}
		if record := feedbackCapture.record(threadID, turnID, attribution, action); len(record) > 0 && r.persistFeedback != nil {
			r.persistFeedback(threadID, record)
		}
	}()
	contextChanged := false
	// actionTruncated is sticky across attempts and recovery: once any review
	// attempt showed a marked arguments preview, the review reports it
	// (Rust #65577's reviewed_action_truncated).
	actionTruncated := false
	emitReviewMetrics := func() {
		attribution.ContextChanged = contextChanged
		attribution.ReviewedActionTruncated = actionTruncated
		r.emitGuardianReviewMetrics(attribution, guardianReviewElapsedMS(reviewStartedAt))
	}
	store := r.store
	if store == nil {
		store = state.NewReviewStore()
	}
	event, err := store.StartWithReason(turnID, targetItemID, action, reviewReason)
	if err != nil {
		attribution.Decision = state.DecisionAborted
		attribution.TerminalStatus = "aborted"
		attribution.FailureReason = "session_error"
		emitReviewMetrics()
		return state.DecisionAborted, nil, "", err
	}
	// The stored review is the approval ID preparation assigned; the failure
	// report carries it so a turn with several reviews stays attributable.
	feedbackCapture.reviewID = strings.TrimSpace(event.ID)
	event.GuardianContextMode = attribution.ContextMode.String()
	store.SetGuardianContextMode(event.ID, event.GuardianContextMode)
	event.ReviewedActionRootTurnID = r.reviewedActionRootTurnID(threadID, turnID, ctx)
	store.SetReviewedActionRootTurnID(event.ID, event.ReviewedActionRootTurnID)
	emit(threadID, event)
	// Rust #47630 ReviewAction::validate: an action may only be reviewed against
	// the environment that owns it. Manual approval routing still sees the
	// action JSON; Guardian inference never runs for a missing environment.
	if environmentID := strings.TrimSpace(action.EnvironmentID); environmentID != "" && r.targetEnvironmentAvailable != nil &&
		!r.targetEnvironmentAvailable(threadID, turnID, environmentID) {
		message := "automatic approval review cannot access the request's environment"
		if strings.TrimSpace(action.Type) == "write_stdin" {
			message = "automatic approval review cannot access the terminal's environment; select it before retrying"
		}
		completed, _ := store.FailClosed(event.ID, message)
		emit(threadID, completed)
		attribution.Decision = state.DecisionDenied
		attribution.TerminalStatus = "failed_closed"
		attribution.FailureReason = "environment_unavailable"
		emitReviewMetrics()
		return state.DecisionDenied, nil, message, nil
	}
	if r.tracer != nil {
		if tracer := r.tracer(); tracer != nil {
			span := tracer.StartSpan("guardian_review", map[string]string{
				"review_id":    strings.TrimSpace(event.ID),
				"thread_id":    strings.TrimSpace(threadID),
				"turn_id":      strings.TrimSpace(turnID),
				"tool_call_id": strings.TrimSpace(targetItemID),
			})
			if span != nil {
				// Rust #65254: continue the verified MCP callback span when the review was
				// requested by an elicitation rather than by the step's own sampling work.
				if parent, ok := guardianElicitationCallbackParent(ctx); ok {
					span.SetParentContext(parent)
				}
				defer span.End()
			}
		}
	}
	timeout := r.timeout
	if timeout <= 0 {
		timeout = state.ReviewTimeout
	}
	if r.reviewTimeout != nil {
		var configured bool
		timeout, configured = r.reviewTimeout(threadID, turnID)
		if !configured {
			timeout = 0
		}
	}
	reviewCtx, cancel := guardianReviewContext(ctx, timeout)
	defer cancel()
	issuingStep := guardianIssuingStepFor(reviewCtx, threadID, turnID)
	// Rust #62309: the attached reviewer pins the authorization its preparation
	// began with, so a verdict issued after that authorization changed is stale
	// even when the transcript itself is unchanged.
	pinnedAuthorization, pinnedAuthorizationSet := state.ServingAuthorization{}, false
	if r.servingAuthorization != nil {
		pinnedAuthorization = r.servingAuthorization(threadID, turnID)
		pinnedAuthorizationSet = true
	}
	plan := r.planForTurn(reviewCtx, threadID, turnID)
	reviewOrigin := guardianReviewOriginFromContext(reviewCtx)
	plan = guardianReviewPlanWithOrigin(plan, reviewOrigin)
	// Rust #40742 fails the decision closed when the reviewer session cannot be
	// prepared (for example an environment whose permissions are still pending).
	if plan.PreparedError != "" {
		rationale := guardianReviewFailureRationale(plan.PreparedError)
		message := guardianReviewFailureMessage(plan.PreparedError)
		completed, _ := store.FailClosed(event.ID, rationale)
		emit(threadID, completed)
		r.recordNonDenial(threadID, turnID)
		attribution.Decision = state.DecisionDenied
		attribution.TerminalStatus = "failed_closed"
		attribution.FailureReason = "session_error"
		emitReviewMetrics()
		r.emitWarning(threadID, rationale)
		return state.DecisionDenied, nil, message, nil
	}
	if session != nil {
		session.EnsureReviewPolicy(plan.NodeReplPolicy)
		// Rust #43912 checks the reviewer session's own feature gate, which
		// disables token-budget mode even when the parent turn enabled it.
		if guardianReviewerTokenBudgetEnabled(plan.Prepared) && r.rolloverForTokenBudget != nil && r.rolloverForTokenBudget(threadID, turnID) {
			session.RolloverForContext()
			contextChanged = true
		}
	}
	// Rust #63327: carry the serving probe from the tool step into the review
	// preparation and log it with the tool call so the two can be correlated.
	// The verdict still follows the review, never the probe.
	slog.Info("Guardian V3 review preparation started",
		"review_id", strings.TrimSpace(event.ID),
		"tool_call_id", strings.TrimSpace(targetItemID),
		"probe_review", guardianProbeReviewLabel(r.guardianProbeAssessment(threadID, turnID, targetItemID)),
	)
	feedbackCapture.model = plan.Selection.Model
	feedbackCapture.instructions = plan.Instructions
	historyCheckpoint := guardianReviewHistoryCheckpoint{}
	historyCheckpointReady := false
	// Rust #53987/#53797: retries share one attempt budget and deadline. A
	// changed local review context is stale authorization, refreshed without
	// the service backoff; parse failures keep Rust's exponential backoff.
	finishTimedOut := func() (state.ReviewDecision, *state.Assessment, string, error) {
		if historyCheckpointReady {
			if session != nil {
				session.rollbackReviewHistory(historyCheckpoint)
			}
		}
		completed, finishErr := store.Timeout(event.ID)
		if finishErr == nil {
			emit(threadID, completed)
		}
		// Rust records a non-denial for a failed review: only a completed
		// assessment with outcome deny counts as a policy denial.
		r.recordNonDenial(threadID, turnID)
		attribution.Decision = state.DecisionTimedOut
		attribution.TerminalStatus = "timed_out"
		attribution.FailureReason = "timeout"
		emitReviewMetrics()
		timeoutMessage := guardianTimeoutMessage(plan.AutoReview)
		// Rust's timed-out completion records the review rationale on the
		// assessment event and publishes it as the GuardianWarning, while the
		// tool rejection carries the resolved timeout instructions.
		r.emitWarning(threadID, state.GuardianTimeoutRationale())
		return state.DecisionTimedOut, nil, timeoutMessage, finishErr
	}
	finishAborted := func() (state.ReviewDecision, *state.Assessment, string, error) {
		if historyCheckpointReady {
			if session != nil {
				session.rollbackReviewHistory(historyCheckpoint)
			}
		}
		completed, finishErr := store.Abort(event.ID, "Guardian review was aborted.")
		if finishErr == nil {
			emit(threadID, completed)
		}
		r.recordNonDenial(threadID, turnID)
		attribution.Decision = state.DecisionAborted
		attribution.TerminalStatus = "aborted"
		attribution.FailureReason = "cancelled"
		emitReviewMetrics()
		return state.DecisionAborted, nil, "", finishErr
	}
	// Rust #41385: a classification is its own inference turn. Mint one UUIDv7
	// identity before the attempt loop so a retry keeps the same classification
	// turn, while parent_turn_id stays the turn that requested the review.
	classificationTurnID := r.classificationTurnID()
	// Rust #61185: one captured snapshot serves every preparation pass of the
	// request, so the fixed view and the elastic allocation read identical
	// original evidence. The staleness check below still re-reads live history.
	var transcriptSnapshot *guardianReviewTranscriptSnapshot
	if r.transcriptSnapshot != nil {
		transcriptSnapshot = r.transcriptSnapshot(threadID)
	}
	if issuingStep != nil && transcriptSnapshot != nil {
		transcriptSnapshot = &guardianReviewTranscriptSnapshot{
			profile: transcriptSnapshot.profile, collected: transcriptSnapshot.collected,
		}
		transcriptSnapshot.profile.Transcript.EntryLimits.NodeReplOutputTokens = guardianNodeReplResultTokenLimitForMode(issuingStep.evidenceMode)
	}
	attempts := 0
	var assessment *state.Assessment
	var response *model.AgentResponse
	// Rust #62136: drain the actor's Guardian inbox before the reviewer
	// conversation is reserved for this verdict, so evidence routed to an idle
	// reviewer is part of the request that decides.
	deliveredEvidence := r.deliverGuardianEvidence(ctx, threadID)
reviewAttempt:
	attempts++
	attribution.AttemptCount = attempts
	if attempts > 1 && r.servingAuthorization != nil {
		// Rust #62309 retries take a new reservation under the current
		// authorization, so a retry pins what is live when it starts.
		pinnedAuthorization = r.servingAuthorization(threadID, turnID)
	}
	var transcript []string
	var transcriptEntries []state.GuardianTranscriptEntry
	var transcriptOmissionNote string
	transcriptFormat := state.GuardianTranscriptFormatLine
	if r.transcriptFormat != nil {
		transcriptFormat = r.transcriptFormat(threadID)
	}
	// The fixed view's retention observations belong to this attempt's accepted
	// request; Rust #65313 reports whatever the prepared input lost.
	var fixedTranscriptTruncations []state.TranscriptTruncationObservation
	if r.transcriptSelection != nil || transcriptSnapshot != nil {
		selection := r.transcriptSelectionForSnapshot(threadID, transcriptSnapshot, guardianTranscriptBudgetingFixed)
		transcriptEntries = selection.Entries
		transcriptOmissionNote = selection.OmissionNote
		fixedTranscriptTruncations = selection.Truncations
		transcript = state.RenderGuardianTranscript(transcriptEntries, transcriptFormat)
	} else if r.transcript != nil {
		transcript = r.transcript(threadID)
	}
	omittedCallID := ""
	if nativeToolCall {
		if callID, _, ok := state.GuardianNativeFunctionCall(action.NativeCall); ok {
			omittedCallID = callID
		}
	}
	if omittedCallID == "" {
		// A direct review of a recorded exec_command delivers the call as the
		// planned action too, so its history copy must be omitted for the prompt
		// to match the live review (Rust #58028).
		omittedCallID = guardianOmittedCallIDFromContext(ctx)
	}
	if omittedCallID != "" {
		// The proposed call is delivered as the planned action, so its history
		// copy becomes a placeholder at the same position.
		transcriptEntries = r.transcriptWithoutProposedCall(threadID, transcriptEntries, omittedCallID)
		transcript = state.RenderGuardianTranscript(transcriptEntries, transcriptFormat)
	}
	if len(deliveredEvidence) > 0 {
		// Delivered originals are host-attributed evidence for this request; the
		// inbox already admitted them within the reviewer's model budget.
		transcript = append(transcript, guardianDeliveredEvidenceLines(deliveredEvidence)...)
	}
	nodeReplAutoReviewRequired := false
	if issuingStep != nil {
		nodeReplAutoReviewRequired = nodeReplAutoReviewRequiredForModel(issuingStep.selection.info)
	} else if r.nodeReplAutoReviewRequired != nil {
		nodeReplAutoReviewRequired = r.nodeReplAutoReviewRequired(threadID, turnID)
	}
	var nodeReplEvidence *codexctx.NodeReplReviewEvidenceFragment
	if r.nodeReplEvidence != nil && (issuingStep == nil || issuingStep.evidenceMode != codexctx.NodeReplEvidenceDisabled) {
		nodeReplEvidence = r.nodeReplEvidence(threadID, r.guardianReviewedEvidenceSequence(threadID))
	}
	if issuingStep != nil && issuingStep.evidenceMode == codexctx.NodeReplEvidenceTextOnly {
		nodeReplEvidence = nodeReplEvidence.WithoutImages()
	}
	promptNodeReplEvidence := nodeReplEvidence
	if nodeReplEvidence != nil && nodeReplEvidence.HasImages() {
		promptNodeReplEvidence = nil
	}
	// Rust's Guardian permission evidence: the reviewed environment's active
	// profile supplies the denied read paths and globs the reviewer must not
	// approve an escalation to read (core/src/guardian/permissions.rs).
	var permissionContext *state.PermissionContext
	if reviewOrigin != nil && reviewOrigin.PermissionProfile != nil {
		deniedPaths := sandbox.UnreadableRootsWithCWD(reviewOrigin.PermissionProfile, reviewOrigin.CWD)
		deniedGlobs := sandbox.UnreadableGlobsWithCWD(reviewOrigin.PermissionProfile, reviewOrigin.CWD)
		var environmentID *string
		if id := strings.TrimSpace(reviewOrigin.EnvironmentID); id != "" {
			environmentID = &id
		}
		permissionContext = &state.PermissionContext{
			EnvironmentID: environmentID,
			DeniedPaths:   deniedPaths,
			DeniedGlobs:   deniedGlobs,
		}
	} else if r.turnPermissionProfile != nil {
		if profile, cwd, environmentID := r.turnPermissionProfile(threadID, turnID, strings.TrimSpace(action.EnvironmentID)); profile != nil {
			deniedPaths := sandbox.UnreadableRootsWithCWD(profile, cwd)
			deniedGlobs := sandbox.UnreadableGlobsWithCWD(profile, cwd)
			if environmentID != nil || len(deniedPaths) > 0 || len(deniedGlobs) > 0 {
				permissionContext = &state.PermissionContext{
					EnvironmentID: environmentID,
					DeniedPaths:   deniedPaths,
					DeniedGlobs:   deniedGlobs,
				}
			}
		}
	}
	// Rust's review prompt renders the retained user-instruction section from the
	// session's retained context, so the reviewer sees the thread's original
	// instructions even after compaction.
	var contextBudgeting = codexctx.GuardianContextBudgetingFixed
	var elasticBudget *state.GuardianElasticBudgetConfig
	var elasticBudgetErr error
	if plan.Prepared != nil && plan.Prepared.Config != nil {
		contextBudgeting = plan.Prepared.Config.GuardianContextBudgeting()
		elasticBudget, elasticBudgetErr = plan.Prepared.Config.GuardianSyncElasticBudget()
	}
	var retainedContext *retainedctx.RetainedContext
	if r.retainedContext != nil {
		retainedContext = r.retainedContext(threadID, turnID)
	}
	if contextBudgeting == codexctx.GuardianContextBudgetingFixed {
		// Rust #62828: a Fixed-budget reviewer reads the fixed retention window
		// even though the recorder kept the thread's Elastic originals.
		retainedContext = retainedContext.FixedMessageView()
	}
	previousOmissions := r.retainedOmissionDelivery(threadID)
	if session != nil {
		if delivered := state.RetainedOmissionDelivery(session.reviewerHistoryFor(threadID)); delivered != nil {
			previousOmissions = delivered
		} else {
			// Rollback/discard/reset cleared the committed metadata ledger;
			// inherited map state from before the reset must not leak.
			previousOmissions = nil
		}
	}
	pendingOmissions := state.CurrentRetainedOmissions(retainedContext, state.ActionPresentationSyncFull)
	// The approval reviewer is the synchronous, stateful consumer, so it renders
	// the retained snapshot in Rust's synchronous layout (#51627): one retained
	// section ahead of the transcript, with the assistant context inside it. The
	// asynchronous independent snapshot's split belongs to ActionPresentationAsync.
	buildOptions := state.BuildPromptOptions{
		Presentation: state.ActionPresentationSyncFull,
		// Rust #65577: the planned-action entry cap bounds the MCP action the
		// reviewer reads; approved calls still run with the full arguments.
		PlannedActionEntryTokens:  guardianPlannedActionEntryTokens(elasticBudget),
		PlannedActionTruncated:    &actionTruncated,
		TranscriptFormat:          transcriptFormat,
		TranscriptOmissionNote:    transcriptOmissionNote,
		NodeReplEvidence:          promptNodeReplEvidence,
		PermissionContext:         permissionContext,
		RetainedContext:           retainedContext,
		PreviousRetainedOmissions: previousOmissions,
	}
	if session != nil {
		buildOptions.ReviewerHistory = session.reviewerHistoryFor(threadID)
	}
	var prompt string
	var promptParts []state.GuardianPromptPart
	var promptCosts []state.GuardianPromptSectionCost
	var promptDeliveryMetadata *retainedctx.HarnessMetadata
	// promptTruncations carries the reductions of the composition currently in
	// prompt, so the accepted request reports the evidence it lost.
	promptTruncations := &guardianReviewTruncations{}
	// entryTruncations carries the reductions applied to the transcript entries
	// themselves (dropped optional evidence, shortened history). They are not
	// rebuilt per request, so they accumulate once per attempt.
	entryTruncations := &guardianReviewTruncations{}
	historyTokens := int64(0)
	if session != nil {
		historyTokens = session.lastUsageTokens()
	}
	elasticMaxTokens := int64(0)
	buildPrompt := func() error {
		entries := transcriptEntries
		options := buildOptions
		if session != nil {
			options.ReviewerHistory = session.reviewerHistoryFor(threadID)
		}
		if contextBudgeting == codexctx.GuardianContextBudgetingElastic {
			// Rust #60498: elastic preparation keeps the captured originals so
			// the configured allocation decides which whole entries survive.
			if r.transcriptSelection != nil || transcriptSnapshot != nil {
				selection := r.transcriptSelectionForSnapshot(threadID, transcriptSnapshot, guardianTranscriptBudgetingElastic)
				entries = selection.Entries
				promptTruncations.recordTranscript(selection.Truncations)
				if omittedCallID != "" {
					entries = r.transcriptWithoutProposedCall(threadID, entries, omittedCallID)
				}
				if elasticBudget != nil && len(elasticBudget.SelectedExecToolNames) > 0 {
					markGuardianSelectedExecResults(entries, elasticBudget.SelectedExecToolNames)
				}
				options.TranscriptOmissionNote = selection.OmissionNote
			} else if entries == nil {
				entries = make([]state.GuardianTranscriptEntry, 0, len(transcript))
				for _, line := range transcript {
					entries = append(entries, state.GuardianTranscriptEntry{Text: line})
				}
			}
			if elasticBudgetErr != nil {
				return elasticBudgetErr
			}
			if elasticBudget == nil {
				return fmt.Errorf("guardian sync elastic budgeting is enabled without a section policy")
			}
			var buildErr error
			var elasticTruncations []state.GuardianElasticTruncation
			promptParts, promptCosts, elasticTruncations, promptDeliveryMetadata, buildErr = state.BuildGuardianElasticPromptPartsWithSectionCostsAndTruncationsAndMetadata(
				action,
				entries,
				options,
				*elasticBudget,
				state.GuardianElasticRequestBudget{
					MaxInputTokens:        guardianBudgetInt(elasticMaxTokens),
					ExistingContextTokens: guardianBudgetInt(historyTokens),
				},
				state.GuardianBudgetOmissionNotice,
			)
			if buildErr == nil {
				promptTruncations.recordElastic(elasticTruncations)
			}
			return buildErr
		}
		if entries == nil {
			entries = make([]state.GuardianTranscriptEntry, 0, len(transcript))
			for _, line := range transcript {
				entries = append(entries, state.GuardianTranscriptEntry{Text: line})
			}
		}
		var buildErr error
		promptParts, promptCosts, promptDeliveryMetadata, buildErr = state.BuildPromptPartsWithSectionCostsAndMetadata(action, entries, buildOptions)
		return buildErr
	}
	var rootAuthorization []state.RootMessage
	if r.rootUserAuthorization != nil {
		rootAuthorization = r.rootUserAuthorization(threadID, turnID)
		if len(rootAuthorization) > 0 {
			buildOptions.RootUserAuthorization = rootAuthorization
		}
	}
	var environmentItems []any
	environmentSource := r.environment
	if reviewOrigin != nil && r.environmentForOrigin != nil {
		environmentSource = func(ctx context.Context, threadID string, turnID string) ([]any, error) {
			return r.environmentForOrigin(ctx, threadID, turnID, reviewOrigin)
		}
	}
	if environmentSource != nil {
		var environmentErr error
		environmentItems, environmentErr = environmentSource(reviewCtx, threadID, turnID)
		err = environmentErr
		if err != nil {
			rationale := guardianReviewFailureRationale(err.Error())
			message := guardianReviewFailureMessage(err.Error())
			completed, _ := store.FailClosed(event.ID, rationale)
			emit(threadID, completed)
			r.recordNonDenial(threadID, turnID)
			attribution.Decision = state.DecisionDenied
			attribution.TerminalStatus = "failed_closed"
			attribution.FailureReason = "session_error"
			emitReviewMetrics()
			r.emitWarning(threadID, rationale)
			return state.DecisionDenied, nil, message, nil
		}
	}
	var (
		admittedLedger      *codexctx.GuardianAdmittedImages
		admittedImages      []codexctx.GuardianImageRef
		reviewedEvidence    uint64
		hasReviewedEvidence bool
	)
	contextWindow, windowKnown := int64(0), false
	if r.syncImageContextWindow != nil {
		contextWindow, windowKnown = r.syncImageContextWindow(threadID, plan.Selection.Model)
	}
	// Rust #44281 (core/src/guardian/input_budget.rs::finalize): evidence is
	// selected only after the rest of the request is resolved, against the
	// reviewer's complete-request budget. Optional evidence is omitted
	// oldest-first with the shared omission notice, and required evidence that
	// cannot fit rejects the review instead of sending an oversized request.
	budgetLimit := effectiveGuardianInputTokenLimit(contextWindow, windowKnown)
	outputSchema := guardianAssessmentOutputSchema()
	elasticMaxTokens = budgetLimit
	composeRequest := func() (string, []any, error) {
		// A rebuilt request replaces the previous composition, so only the
		// reductions of the accepted build are reported.
		promptTruncations.reset()
		if contextBudgeting != codexctx.GuardianContextBudgetingElastic {
			promptTruncations.recordTranscript(fixedTranscriptTruncations)
		}
		if buildErr := buildPrompt(); buildErr != nil {
			return "", nil, buildErr
		}
		if actionTruncated {
			store.SetReviewedActionTruncated(event.ID, true)
		}
		composedPrompt := prompt
		var promptInputItems []any
		if promptParts != nil {
			composedPrompt, promptInputItems = guardianPromptDelivery(promptParts)
		}
		inputItems := append([]any(nil), promptInputItems...)
		inputItems = append(inputItems, environmentItems...)
		admittedLedger = nil
		admittedImages = nil
		imageItemStart := len(inputItems)
		if nodeReplEvidence != nil && nodeReplEvidence.HasImages() {
			// Rust ComposedContext::retain_new_images (#54278): a reviewer that already
			// admitted an image must not be shown it again. The host-prepared reference
			// is compared against admitted history ignoring image detail, so a repeated
			// reference in newer evidence is dropped while that evidence's text stays.
			ledger := r.guardianAdmittedImages(threadID)
			newImages := ledger.RetainNewImages(nodeReplEvidence.ImageRefs(), nil)
			keepImage := func(ref codexctx.GuardianImageRef) bool {
				for _, candidate := range newImages {
					if candidate == ref {
						return true
					}
				}
				return false
			}
			for _, item := range nodeReplEvidence.MultimodalInputItemsFiltered(keepImage) {
				inputItems = append(inputItems, item)
			}
			admittedLedger = ledger
			admittedImages = newImages
		}
		imageItemEnd := len(inputItems)
		// Rust ensure_guardian_node_repl_policy: the node-REPL rules are their own
		// unmarked developer fragment, injected only when the reviewed action is a
		// `js` call on a node-repl-backed server and the parent model requires
		// computer-use review.
		if nodeReplAutoReviewRequired && isNodeReplJSApprovalAction(action) {
			if fragment := codexctx.NewGuardianNodeReplPolicy(plan.NodeReplPolicy); fragment != nil {
				if item := buildRenderedMessage(codexctx.Render(fragment)); item != nil {
					inputItems = append(inputItems, item)
				}
			}
		}
		// Rust #40420 keeps the reviewer policy in a separate developer item with
		// the guardian.policy content kind, making it auditable and preserving it
		// independently from ordinary prompt instructions.
		if fragment := codexctx.NewGuardianPolicy(plan.Instructions); fragment != nil {
			if item := buildRenderedMessage(codexctx.Render(fragment)); item != nil {
				inputItems = append(inputItems, item)
			}
		}
		// Rust prepare_sync_images (#57494): the complete prompt must stay within the
		// fixed image-item budget and the review model's remaining context window.
		// A missing window is treated as unknown and rejects new images.
		if imageItemEnd > imageItemStart {
			if len(admittedImages) > 1 && !guardianAdmitImages(guardianInputItemsTokenCount(inputItems), historyTokens, contextWindow, windowKnown) {
				// Rust #64811: overflow leaves only the last image in prompt order,
				// and that image is kept when the reduced prompt now fits.
				var omitted int
				inputItems, admittedImages, omitted = guardianRetainLastImageItem(inputItems)
				promptTruncations.record(guardianTranscriptImageComponent, omitted, 0)
			}
			if !guardianAdmitImages(guardianInputItemsTokenCount(inputItems), historyTokens, contextWindow, windowKnown) {
				// Rust prepare_sync_images: without an image budget every image is
				// dropped while the text evidence stays.
				var omitted int
				inputItems, omitted = guardianDropImageItems(inputItems)
				promptTruncations.record(guardianTranscriptImageComponent, omitted, 0)
				admittedLedger = nil
				admittedImages = nil
			}
		}
		return composedPrompt, inputItems, nil
	}
	if nodeReplEvidence != nil {
		reviewedEvidence = nodeReplEvidence.Sequence()
		hasReviewedEvidence = true
	}
	// Budget omission is a local delivery decision, not new evidence, so the
	// staleness comparison keeps the selection the review started from.
	budgetCompareEntries := append([]state.GuardianTranscriptEntry(nil), transcriptEntries...)
	budgetNoteApplied := false
	finishExhaustedInputBudget := func() (state.ReviewDecision, *state.Assessment, string, error) {
		if !requiredReview {
			rationale := guardianReviewFailureRationale(guardianInputBudgetMessage)
			completed, abortErr := store.Abort(event.ID, rationale)
			if abortErr == nil {
				emit(threadID, completed)
			}
			r.discardExhaustedReviewerSession(threadID, session)
			r.recordNonDenial(threadID, turnID)
			attribution.Decision = state.DecisionAborted
			attribution.TerminalStatus = "aborted"
			attribution.FailureReason = "input_budget"
			emitReviewMetrics()
			r.emitWarning(threadID, rationale)
			return state.DecisionAskUser, nil, guardianInputBudgetMessage, nil
		}
		rationale := guardianReviewFailureRationale(guardianInputBudgetMessage)
		completed, _ := store.FailClosed(event.ID, rationale)
		emit(threadID, completed)
		r.discardExhaustedReviewerSession(threadID, session)
		r.recordNonDenial(threadID, turnID)
		attribution.Decision = state.DecisionDenied
		attribution.TerminalStatus = "failed_closed"
		attribution.FailureReason = "input_budget"
		emitReviewMetrics()
		r.emitWarning(threadID, rationale)
		return state.DecisionDenied, nil, guardianReviewFailureMessage(guardianInputBudgetMessage), nil
	}
	var inputItems []any
	for {
		var composeErr error
		prompt, inputItems, composeErr = composeRequest()
		if composeErr != nil {
			if contextBudgeting == codexctx.GuardianContextBudgetingElastic && errors.Is(composeErr, state.ErrGuardianElasticEvidenceLimit) {
				return finishExhaustedInputBudget()
			}
			rationale := guardianReviewFailureRationale(composeErr.Error())
			message := guardianReviewFailureMessage(composeErr.Error())
			attribution.Decision = state.DecisionDenied
			attribution.TerminalStatus = "failed_closed"
			attribution.FailureReason = "prompt_build_error"
			emitReviewMetrics()
			r.emitWarning(threadID, rationale)
			return state.DecisionDenied, nil, message, nil
		}
		requestTokens := guardianCompleteRequestTokens(prompt, inputItems, outputSchema, historyTokens)
		if requestTokens <= budgetLimit {
			break
		}
		if contextBudgeting == codexctx.GuardianContextBudgetingElastic {
			excess := requestTokens - budgetLimit
			if excess < 1 {
				excess = 1
			}
			nextMax := elasticMaxTokens - excess
			if nextMax <= historyTokens {
				return finishExhaustedInputBudget()
			}
			elasticMaxTokens = nextMax
			continue
		}
		// Rust #44570 reserves the omission notice before reducing evidence, so
		// the reviewer knows that instructions or approvals may be incomplete.
		if !budgetNoteApplied {
			buildOptions.TranscriptOmissionNote = guardianBudgetOmissionNote(transcriptOmissionNote)
			budgetNoteApplied = true
			continue
		}
		reduced, omission, dropped := guardianDropOldestOptionalEvidence(transcriptEntries)
		if dropped {
			entryTruncations.recordTranscript([]state.TranscriptTruncationObservation{omission})
			transcriptEntries = reduced
			if transcriptEntries != nil {
				transcript = state.RenderGuardianTranscript(transcriptEntries, transcriptFormat)
			}
			continue
		}
		// Optional evidence is exhausted. Rust may now shorten older user
		// instructions and manual approvals, oldest first, while later
		// restrictions stay complete whenever older entries can supply room.
		if shortening, shortened := guardianShortenOldestHistoricalEvidence(transcriptEntries, transcriptFormat, requestTokens-budgetLimit); shortened {
			entryTruncations.recordTranscript([]state.TranscriptTruncationObservation{shortening})
			transcript = state.RenderGuardianTranscript(transcriptEntries, transcriptFormat)
			continue
		}
		return finishExhaustedInputBudget()
	}
	// #61946 admits the complete enclosing call only after ordinary evidence
	// and images have won their budget. It must never displace that evidence.
	if action.Type == "mcp_tool_call" {
		if enclosing := transcriptSnapshot.enclosingCall(guardianEnclosingInvocationFromContext(ctx)); enclosing != nil {
			buildOptions.EnclosingCall = enclosing
			previousLedger, previousImages := admittedLedger, admittedImages
			previousPrompt, previousParts, previousCosts := prompt, promptParts, promptCosts
			previousDeliveryMetadata := promptDeliveryMetadata
			previousItems := append([]any(nil), inputItems...)
			previousTruncations := promptTruncations.snapshot()
			candidatePrompt, candidateItems, candidateErr := composeRequest()
			if candidateErr == nil && guardianCompleteRequestTokens(candidatePrompt, candidateItems, outputSchema, historyTokens) <= budgetLimit && len(admittedImages) >= len(previousImages) {
				prompt, inputItems = candidatePrompt, candidateItems
			} else {
				buildOptions.EnclosingCall = nil
				prompt, promptParts, promptCosts = previousPrompt, previousParts, previousCosts
				promptDeliveryMetadata = previousDeliveryMetadata
				inputItems = previousItems
				admittedLedger, admittedImages = previousLedger, previousImages
				promptTruncations.restore(previousTruncations)
			}
		}
	}
	r.emitGuardianContextMetrics(promptCosts, prompt, plan.Instructions, inputItems)
	// Rust #65313 reports the reductions of the accepted input next to its
	// section costs, tagged by the component that lost evidence.
	promptTruncations.merge(entryTruncations)
	r.emitGuardianReviewTruncationMetrics(promptTruncations)
	reviewRequest := &model.AgentRequest{
		Prompt:          prompt,
		Instructions:    "",
		InputItems:      inputItems,
		Model:           plan.Selection.Model,
		ProviderID:      plan.ProviderID,
		Endpoint:        r.reviewEndpointValue(threadID, turnID),
		ReasoningEffort: plan.Selection.ReasoningEffort,
		// Rust #44574 configures the review session from the reviewed action's
		// captured reasoning summary, not the current catalog default.
		ReasoningSummary: plan.ReasoningSummary,
		// Rust #52689 forwards the parent turn's Cyber program to the reviewer
		// (turn_start_options.cyber_access_program), normalized to Blue for
		// either Daybreak selection.
		CyberAccessProgram: plan.CyberAccessProgram,
		// Rust #61535 forwards the captured parent step country so the review
		// request carries the same trusted host metadata as the reviewed turn.
		RequestCountry: plan.RequestCountry,
		TaskKind:       model.AgentTaskReview,
		ThreadID:       threadID,
		SessionID:      plan.SessionID,
		TurnID:         classificationTurnID,
		Originator:     "guardian",
		// Rust #40742 preserves the parent's persistence setting for the
		// reviewer session; Go carries it as the request's ephemeral intent.
		Ephemeral: plan.Ephemeral,
		// Rust scopes a Guardian review session's Responses cache to the
		// reviewed parent thread (guardian_prompt_cache_key override).
		PromptCacheKey: guardianPromptCacheKeyOverride(guardianReviewerName, threadID),
		OutputSchema:   guardianAssessmentOutputSchema(),
		// Rust #57710: the reviewer request reuses the parent response's edge
		// route. The pin is transport-only and never enters the prompt,
		// history, or client metadata.
		RoutingAffinity: parentResponse.affinity,
		ClientMetadata:  r.reviewClientMetadata(threadID, turnID, classificationTurnID, targetItemID, parentResponse.id),
	}
	if plan.Prepared != nil && plan.Prepared.PermissionProfile != nil {
		reviewRequest.PermissionProfile = plan.Prepared.PermissionProfile
	}
	if reviewRequest.PermissionProfile == nil && r.permissionProfile != nil {
		reviewRequest.PermissionProfile = r.permissionProfile(threadID, turnID)
	}
	feedbackCapture.history = guardianFeedbackHistoryInput(prompt, inputItems)
	if session != nil {
		session.SeedForReview(reviewRequest)
	}
	if session != nil {
		historyCheckpoint = session.reviewHistoryCheckpoint()
		historyCheckpointReady = true
	}
	// Rust #62125: the classification event reports the Responses turn id the
	// prepared request carries, shared across retries of this classification.
	store.SetClassifierTurnID(event.ID, classificationTurnID)
	history := r.guardianConversationHistoryValue(threadID, turnID)
	reviewExecutionStartedAt := time.Now()
	if reviewExecution != nil {
		reviewExecution.Started(reviewExecutionStartedAt)
	}
	// Rust #65312 measures one attempt's cost against the verdict thread's total
	// token usage at the start of the attempt, so every model request the attempt
	// issued is counted, not just the response that came back.
	usageBaseline := session.usageTotal()
	if history != nil && len(history.Tools) > 0 {
		response, err = runGuardianReviewWithHistory(reviewCtx, session, reviewRequest, history)
	} else {
		response, err = session.Run(reviewCtx, reviewRequest)
	}
	if attemptUsage := guardianUsageDelta(usageBaseline, session.usageTotal()); guardianUsageReported(attemptUsage) {
		attribution.TokenUsage = &attemptUsage
	}
	if reviewExecution != nil {
		if err == nil && response != nil {
			reviewExecution.Completed(reviewExecutionStartedAt, time.Now())
		} else {
			reviewExecution.MarkUnknown()
		}
	}
	if err == nil {
		// The review request reached the session, so its complete delivery
		// metadata (including sender source and omission state) enters the
		// committed per-thread reviewer history. A failed or rolled-back
		// attempt never commits it.
		if session != nil {
			session.commitReviewerHistory(threadID, promptDeliveryMetadata)
		}
		r.markRetainedOmissionsDelivered(threadID, pendingOmissions)
	}
	if session != nil {
		// Rust records the reviewed-transcript cursor once a review ran in the
		// guardian session.
		session.markPriorReview()
	}
	var staleAuthorization bool
	if err == nil && (r.guardianReviewContextChanged(threadID, turnID, transcript, budgetCompareEntries, transcriptOmissionNote, rootAuthorization, omittedCallID) ||
		r.guardianServingAuthorizationChanged(threadID, turnID, pinnedAuthorization, pinnedAuthorizationSet)) {
		// Rust #59225: revalidate both verdicts. Parent input can grant
		// authorization while a denial is in flight, and a stale denial must not
		// be published or counted toward the turn's denial limit.
		if _, parseErr := state.ParseAssessment([]byte(guardianAssessmentText(response))); parseErr == nil {
			staleAuthorization = true
			contextChanged = true
			// Rust #53987 treats stale authorization as a local evidence refresh,
			// not a failed service request: yield, check cancellation and the
			// shared deadline, then retry without backoff.
			if attempts < guardianMaxReviewAttempts {
				runtime.Gosched()
				if waitErr := reviewCtx.Err(); waitErr != nil {
					err = waitErr
				} else {
					r.emitGuardianReviewRetryMetrics("stale_authorization", time.Now(), nil)
					if session != nil {
						session.rollbackReviewHistory(historyCheckpoint)
						r.syncRetainedOmissionsFromHistory(threadID, session)
					}
					goto reviewAttempt
				}
			}
		}
	}
	if err == nil && staleAuthorization && attempts >= guardianMaxReviewAttempts {
		if session != nil {
			session.rollbackReviewHistory(historyCheckpoint)
			r.syncRetainedOmissionsFromHistory(threadID, session)
		}
		// Rust #47819: exhausting the retry budget on changed authorization is a
		// failed-closed denial, never a stale approval.
		message := "authorization changed before approval could be applied"
		rationale := guardianReviewFailureRationale(message)
		failedClosed, _ := store.FailClosed(event.ID, rationale)
		emit(threadID, failedClosed)
		r.recordNonDenial(threadID, turnID)
		attribution.Decision = state.DecisionDenied
		attribution.TerminalStatus = "failed_closed"
		attribution.FailureReason = "stale_authorization"
		emitReviewMetrics()
		r.emitWarning(threadID, rationale)
		return state.DecisionDenied, nil, guardianStaleAuthorizationFailureMessage(message), nil
	}
	if err != nil && attempts < guardianMaxReviewAttempts && isContextWindowExceededError(err) {
		// Rust #41215 rolls the reviewer over before the next review. Go has no
		// reviewer-session compaction carrier, so start a fresh response chain;
		// the next attempt replays the complete transcript and evidence.
		if session != nil {
			session.RolloverForContext()
			if historyCheckpointReady {
				historyCheckpoint.previous = ""
				historyCheckpoint.seeded = ""
				historyCheckpoint.reviewerHistory = nil
			}
			contextChanged = true
			runtime.Gosched()
			waitStarted := time.Now()
			waitErr := reviewCtx.Err()
			r.emitGuardianReviewRetryMetrics("session_error", waitStarted, waitErr)
			if waitErr != nil {
				if errors.Is(waitErr, context.DeadlineExceeded) {
					return finishTimedOut()
				}
				return finishAborted()
			}
			goto reviewAttempt
		}
	}
	if err != nil && attempts < guardianMaxReviewAttempts && guardianReviewRetryableError(err) {
		// Rust should_retry_guardian_review: recoverable session failures keep
		// the same attempt budget and pay the service backoff, honouring the
		// server's Retry-After when it asks for a longer wait.
		delay := guardianReviewRetryDelay(attempts)
		retryAfter := codexapi.RetryDelay(err)
		if retryAfter > delay {
			delay = retryAfter
		}
		if deadline, ok := reviewCtx.Deadline(); ok {
			now := time.Now()
			slog.Debug("Guardian review retry scheduled",
				"attempt_count", attempts,
				"next_attempt", attempts+1,
				"max_attempts", guardianMaxReviewAttempts,
				"failure_reason", "session",
				"backoff_ms", delay.Milliseconds(),
				"retry_not_before_ms", retryAfter.Milliseconds(),
				"remaining_budget_ms", deadline.Sub(now).Milliseconds(),
				"deadline_limited", now.Add(delay).After(deadline),
			)
		}
		waitStarted := time.Now()
		waitErr := waitGuardianReviewRetry(reviewCtx, delay)
		r.emitGuardianReviewRetryMetrics("session_error", waitStarted, waitErr)
		if waitErr != nil {
			if errors.Is(waitErr, context.DeadlineExceeded) {
				return finishTimedOut()
			}
			return finishAborted()
		}
		goto reviewAttempt
	}
	if err == nil {
		// Delivery accounting (Rust guardian-context/src/images.rs:29: "Only
		// admitted history proves delivery; images kept here are not committed
		// yet"). The retained images and the transcript snapshot count as
		// delivered only once the reviewer request actually reached the session:
		// a failed, timed-out or cancelled review leaves them retained, so the
		// next review still injects that evidence (Independent probe V-b5).
		if admittedLedger != nil {
			admittedLedger.Admit(admittedImages...)
		}
		if hasReviewedEvidence {
			r.noteGuardianReviewedEvidence(threadID, reviewedEvidence)
		}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(reviewCtx.Err(), context.DeadlineExceeded) {
			return finishTimedOut()
		}
		if errors.Is(err, context.Canceled) || errors.Is(reviewCtx.Err(), context.Canceled) {
			return finishAborted()
		}
		if session != nil && guardianReviewClassifiedNonRetryableError(err) {
			// Rust #65328: the attached reviewer keeps the reviewer session it
			// already populated unless the provider classified the failure as
			// non-retryable. A retryable failure that used up the attempt budget
			// still leaves reusable context, so the next review continues the same
			// reviewer thread instead of replaying everything it had gathered.
			session.discardReviewHistory()
			r.syncRetainedOmissionsFromHistory(threadID, session)
		}
		rationale := guardianReviewFailureRationale(err.Error())
		message := guardianReviewFailureMessage(err.Error())
		failedClosed, _ := store.FailClosed(event.ID, rationale)
		emit(threadID, failedClosed)
		r.recordNonDenial(threadID, turnID)
		attribution.Decision = state.DecisionDenied
		attribution.TerminalStatus = "failed_closed"
		attribution.FailureReason = "session_error"
		emitReviewMetrics()
		r.emitWarning(threadID, rationale)
		return state.DecisionDenied, nil, message, nil
	}
	assessment, err = state.ParseAssessment([]byte(guardianAssessmentText(response)))
	if err != nil && attempts < guardianMaxReviewAttempts {
		// Rust retries Parse failures inside the same attempt budget. Inference
		// itself completed and admitted the input into the reusable session, so
		// the committed history survives a later parse-retry timeout.
		if session != nil && historyCheckpointReady {
			historyCheckpoint = session.reviewHistoryCheckpoint()
		}
		waitStarted := time.Now()
		waitErr := waitGuardianReviewRetry(reviewCtx, guardianReviewRetryDelay(attempts))
		r.emitGuardianReviewRetryMetrics("parse_error", waitStarted, waitErr)
		if waitErr != nil {
			if errors.Is(waitErr, context.DeadlineExceeded) {
				return finishTimedOut()
			}
			return finishAborted()
		}
		goto reviewAttempt
	}
	if err != nil {
		feedbackCapture.selectResponse(response)
		rationale := guardianReviewFailureRationale(err.Error())
		message := guardianReviewFailureMessage(err.Error())
		failedClosed, _ := store.FailClosed(event.ID, rationale)
		emit(threadID, failedClosed)
		r.recordNonDenial(threadID, turnID)
		attribution.Decision = state.DecisionDenied
		attribution.TerminalStatus = "failed_closed"
		attribution.FailureReason = "parse_error"
		emitReviewMetrics()
		r.emitWarning(threadID, rationale)
		return state.DecisionDenied, nil, message, nil
	}
	discardReviewSession := false
	if assessment.Outcome == state.OutcomeDeny && guardianDenialReconsiderationEnabled(plan) && session != nil {
		if reviewExecution != nil {
			reviewExecution.MarkUnknown()
		}
		secondResponse, secondAssessment, aborted := r.reconsiderGuardianDenial(reviewCtx, session, history, reviewRequest, plan)
		if aborted {
			return finishAborted()
		}
		if secondAssessment != nil {
			if r.guardianReviewContextChanged(threadID, turnID, transcript, budgetCompareEntries, transcriptOmissionNote, rootAuthorization, omittedCallID) ||
				r.guardianServingAuthorizationChanged(threadID, turnID, pinnedAuthorization, pinnedAuthorizationSet) {
				// A follow-up assessed against changed parent authorization is not a
				// valid replacement for the completed denial (Rust #59225).
				discardReviewSession = true
			} else {
				response = secondResponse
				assessment = secondAssessment
			}
		} else {
			discardReviewSession = true
		}
	}
	if response != nil {
		// Rust #69199: report the response of the verdict selected above,
		// whatever superseded the sampled verdict before it.
		store.SetGuardianResponseID(event.ID, response.ResponseID)
	}
	completed, err := store.Complete(event.ID, *assessment)
	if err != nil {
		attribution.Decision = state.DecisionAborted
		attribution.TerminalStatus = "aborted"
		attribution.FailureReason = "session_error"
		emitReviewMetrics()
		return state.DecisionAborted, nil, "", err
	}
	if r.logAssessment != nil && !nativeToolCall {
		r.logAssessment(threadID, completed)
	}
	emit(threadID, completed)
	if session != nil {
		if discardReviewSession {
			// A failed reconsideration discards the session even though the
			// provisional denial is published (Rust #59118).
			session.discardReviewHistory()
			r.syncRetainedOmissionsFromHistory(threadID, session)
		} else {
			// Rust complete_review: a completed assessment advances the transcript
			// cursor and the completed-review count, unlike a failed-but-admitted
			// attempt which only admits its input (#54264).
			session.completeReview()
		}
	}
	decision := state.DecisionFromEvent(completed)
	r.recordDecision(threadID, turnID, decision, assessment.Rationale)
	r.markScored(threadID, selection, scorePosition)
	riskLevel := assessment.RiskLevel
	userAuthorization := assessment.UserAuthorization
	outcome := assessment.Outcome
	attribution.Decision = decision
	if decision == state.DecisionApproved {
		attribution.TerminalStatus = "approved"
	} else {
		attribution.TerminalStatus = "denied"
	}
	attribution.FailureReason = "none"
	attribution.RiskLevel = &riskLevel
	attribution.UserAuthorization = &userAuthorization
	attribution.Outcome = &outcome
	if response != nil && attribution.TokenUsage == nil {
		// Without a tracked reviewer session the response is the only usage
		// signal; a tracked attempt already reported its delta.
		usage := response.Usage
		attribution.TokenUsage = &usage
	}
	emitReviewMetrics()
	rationale := assessment.Rationale
	if decision == state.DecisionDenied {
		feedbackCapture.selectResponse(response)
		rationale = guardianRejectionMessage(plan.AutoReview, rationale)
	}
	return decision, assessment, rationale, nil
}

func deleteGuardianRetainedOmissions(reviewer *modelGuardianReviewer, threadID string) {
	if reviewer == nil {
		return
	}
	reviewer.retainedOmissionsMu.Lock()
	if reviewer.retainedOmissions != nil {
		delete(reviewer.retainedOmissions, strings.TrimSpace(threadID))
	}
	reviewer.retainedOmissionsMu.Unlock()
}

func (r *modelGuardianReviewer) syncRetainedOmissionsFromHistory(threadID string, session *guardianSessionRunner) {
	if r == nil || session == nil {
		return
	}
	if value := state.RetainedOmissionDelivery(session.reviewerHistoryFor(threadID)); value != nil {
		r.markRetainedOmissionsDelivered(threadID, *value)
		return
	}
	r.retainedOmissionsMu.Lock()
	if r.retainedOmissions != nil {
		delete(r.retainedOmissions, strings.TrimSpace(threadID))
	}
	r.retainedOmissionsMu.Unlock()
}

// retainedOmissionDelivery returns the omission state the thread's reviewer
// conversation already received. A missing entry is unknown, so the first
// review always delivers the notices.
func (r *modelGuardianReviewer) retainedOmissionDelivery(threadID string) *state.GuardianRetainedOmissions {
	if r == nil {
		return nil
	}
	r.retainedOmissionsMu.Lock()
	defer r.retainedOmissionsMu.Unlock()
	if value, ok := r.retainedOmissions[threadID]; ok {
		delivered := value
		return &delivered
	}
	return nil
}

func (r *modelGuardianReviewer) markRetainedOmissionsDelivered(threadID string, value state.GuardianRetainedOmissions) {
	if r == nil {
		return
	}
	r.retainedOmissionsMu.Lock()
	defer r.retainedOmissionsMu.Unlock()
	if r.retainedOmissions == nil {
		r.retainedOmissions = map[string]state.GuardianRetainedOmissions{}
	}
	r.retainedOmissions[threadID] = value
}

// guardianParentResponse is the reviewed parent response and the routing pin
// captured with it, snapshotted for one review and its retries (Rust #57710).
type guardianParentResponse struct {
	id       string
	affinity *network.RoutingAffinity
}

// guardianParentResponseSnapshot resolves the reviewed turn's newest response
// once per review. A pin without an id is meaningless: the reviewer only
// applies an affinity to a request whose parent response matches.
func guardianParentResponseSnapshot(r *modelGuardianReviewer, threadID, turnID string) guardianParentResponse {
	if r == nil {
		return guardianParentResponse{}
	}
	if r.parentResponse != nil {
		id, affinity := r.parentResponse(threadID, turnID)
		id = strings.TrimSpace(id)
		if id == "" {
			return guardianParentResponse{}
		}
		return guardianParentResponse{id: id, affinity: affinity}
	}
	if r.latestResponseID != nil {
		return guardianParentResponse{id: strings.TrimSpace(r.latestResponseID(threadID, turnID))}
	}
	return guardianParentResponse{}
}

// guardianClassificationTurnID mints a UUIDv7 identity for one Guardian
// classification. Rust #41385 gives every classification its own turn id, so
// reusing a Guardian session or WebSocket never merges two reviews into one
// turn.
func guardianClassificationTurnID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

// classificationTurnID returns the identity for the review about to run. Each
// call mints a new turn; retries reuse the value captured before the attempt
// loop (Rust #41385).
func (r *modelGuardianReviewer) classificationTurnID() string {
	if r != nil && r.newClassificationTurnID != nil {
		if id := strings.TrimSpace(r.newClassificationTurnID()); id != "" {
			return id
		}
	}
	return guardianClassificationTurnID()
}

// reviewedActionRootTurnID resolves the trusted causal root of the reviewed
// action. A verified execution registration supplies its captured root; other
// reviews use the reviewed turn's recorded lineage. An explicit empty value
// from the network path remains unknown (Rust #63837).
func (r *modelGuardianReviewer) reviewedActionRootTurnID(threadID, turnID string, ctx context.Context) *string {
	if root, known := guardianReviewedActionRootTurnIDFromContext(ctx); known {
		return stringPtrIfNotEmpty(strings.TrimSpace(root))
	}
	if r != nil && r.trustedRootTurnID != nil {
		if root, ok := r.trustedRootTurnID(threadID, turnID); ok {
			return stringPtrIfNotEmpty(strings.TrimSpace(root))
		}
	}
	return nil
}

// reviewClientMetadata builds the guardian review request's client metadata.
// Rust #44298 attributes guardian reviews to the `guardian_review` turn trigger
// and emits it in x-codex-turn-metadata. Rust #41385 separates the identities:
// classificationTurnID is the reviewer's own turn, parentTurnID is the turn
// that requested the review, and root_turn_id is the parent's trusted causal
// root (omitted when the parent has no recorded lineage).
func (r *modelGuardianReviewer) reviewClientMetadata(threadID, parentTurnID, classificationTurnID, targetItemID, parentResponseID string) map[string]string {
	installationID := ""
	if r != nil && r.installationID != nil {
		installationID = strings.TrimSpace(r.installationID())
	}
	metadata := codexapi.NewClientMetadata(installationID, threadID, threadID, "")
	metadata.RequestKind = codexapi.ClientRequestTurn
	metadata.TurnTrigger = "guardian_review"
	metadata.TurnID = strings.TrimSpace(classificationTurnID)
	metadata.ParentTurnID = strings.TrimSpace(parentTurnID)
	if r != nil && r.trustedRootTurnID != nil {
		if root, ok := r.trustedRootTurnID(threadID, parentTurnID); ok {
			metadata.RootTurnID = root
		}
	}
	metadata.SubagentHeader = "guardian"
	targetItemID = strings.TrimSpace(targetItemID)
	if targetItemID != "" {
		metadata.Extra["target_item_id"] = targetItemID
	}
	client := metadata.ClientMetadata()
	if targetItemID != "" {
		// Preserve the historical top-level key alongside the turn metadata.
		client["target_item_id"] = targetItemID
	}
	// Rust #45441: a review request reports the reviewed turn's latest response
	// id as `parent_response_id`, and omits the key when the turn has none yet.
	if parent := strings.TrimSpace(parentResponseID); parent != "" {
		client["parent_response_id"] = parent
	}
	return client
}

// guardianRejectionMessage mirrors Rust's denied completion
// (guardian-reviewer::complete_review -> codex_prompts::render_guardian_rejection):
// the acting model's rejection_instructions replace the bundled default only
// when the field is present, and the rationale is always rendered through the
// rejection feedback wrapper.
func guardianRejectionMessage(messages *model.AutoReviewMessages, rationale string) string {
	instructions := state.GuardianRejectionInstructions()
	if messages != nil && messages.RejectionInstructions != nil {
		instructions = *messages.RejectionInstructions
	}
	return state.RenderGuardianRejection(rationale, instructions)
}

// guardianTimeoutMessage mirrors Rust's ReviewDecision::TimedOut handling: the
// tool rejection carries the acting model's timeout_instructions, or the
// bundled default when the catalog omits the field.
func guardianTimeoutMessage(messages *model.AutoReviewMessages) string {
	if messages != nil && messages.TimeoutInstructions != nil {
		return *messages.TimeoutInstructions
	}
	return state.GuardianTimeoutInstructions()
}

// isNodeReplJSApprovalAction mirrors Rust's node-REPL policy eligibility: a `js`
// tool call on a node-repl-backed server (node_repl or cua_repl).
func isNodeReplJSApprovalAction(action state.Action) bool {
	return action.Type == "mcp_tool_call" &&
		mcp.IsNodeReplBackedConnector(strings.TrimSpace(action.Server), action.ConnectorID) &&
		strings.TrimSpace(action.ToolName) == "js"
}

// planForTurn resolves the reviewer plan the review request uses. A reviewer
// without a resolver keeps the pre-selection shape: no explicit model, effort,
// or instructions, so the agent's own defaults apply.
func (r *modelGuardianReviewer) planForTurn(ctx context.Context, threadID, turnID string) guardianReviewPlan {
	if r == nil {
		return guardianReviewPlan{}
	}
	if r.reviewPlanContext != nil {
		return r.reviewPlanContext(ctx, threadID, turnID)
	}
	if r.reviewPlan == nil {
		return guardianReviewPlan{}
	}
	return r.reviewPlan(threadID, turnID)
}

// modelForTurn keeps the model-only view used by review metrics and telemetry.
func (r *modelGuardianReviewer) modelForTurn(threadID, turnID string) string {
	return strings.TrimSpace(r.planForTurn(context.Background(), threadID, turnID).Selection.Model)
}

// guardianActionExceedsReviewBudget reports whether one action alone cannot fit
// the reviewer's complete-request budget. Rust #44569 stops cached asynchronous
// scores from covering oversized actions (including expanded approval
// arguments) and routes them to synchronous review; Go has no async scorer, so
// the same guard keeps the serving-assessment fast path from approving an
// action the synchronous review could never admit.
func (r *modelGuardianReviewer) guardianActionExceedsReviewBudget(threadID, turnID string, action state.Action, session *guardianSessionRunner) bool {
	if r == nil {
		return false
	}
	contextWindow, windowKnown := int64(0), false
	if r.syncImageContextWindow != nil {
		contextWindow, windowKnown = r.syncImageContextWindow(threadID, r.modelForTurn(threadID, turnID))
	}
	budget := effectiveGuardianInputTokenLimit(contextWindow, windowKnown)
	if budget <= 0 {
		return true
	}
	text, _, err := state.FormatGuardianActionPretty(action)
	if err != nil {
		return true
	}
	tokens := int64(utils.ApproxTokenCount(text))
	if session != nil {
		tokens += session.lastUsageTokens()
	}
	return tokens > budget
}

// guardianProbeAssessment reports the serving value recorded for one invocation
// without the provider-routing gate. Rust #63327 logs this probe while preparing
// a review; it is an observation and never an approval decision.
func (r *modelGuardianReviewer) guardianProbeAssessment(threadID, turnID, callID string) *state.ServingAssessment {
	if r == nil || r.probeAssessment == nil {
		return nil
	}
	return r.probeAssessment(threadID, turnID, callID)
}

// guardianProbeReviewLabel names the probe status for the preparation log.
func guardianProbeReviewLabel(assessment *state.ServingAssessment) string {
	if assessment == nil {
		return "not_reported"
	}
	if assessment.RequiresReview {
		return "required"
	}
	return "not_required"
}

// logGuardianSyncProbeComparison records the synchronous review outcome beside
// the serving flag that accompanied the action (Rust #62571). A quick fast
// decision still reports the review it short-circuited as completed only when a
// verdict was produced; otherwise the outcome is a failure.
func (r *modelGuardianReviewer) logGuardianSyncProbeComparison(threadID, turnID, callID string, decision state.ReviewDecision, err error) {
	if r == nil || r.probeLog == nil {
		return
	}
	outcome, syncDecision := "failure", "not_reported"
	switch decision {
	case state.DecisionApproved:
		outcome, syncDecision = "completed", "allow"
	case state.DecisionDenied:
		outcome, syncDecision = "completed", "deny"
	}
	fields := map[string]string{
		"stage":                 "sync_guardian",
		"thread_id":             strings.TrimSpace(threadID),
		"turn_id":               strings.TrimSpace(turnID),
		"call_id":               strings.TrimSpace(callID),
		"model":                 r.syncProbeModel(threadID, turnID),
		"guardian_context_mode": r.syncProbeContextMode(threadID, turnID),
		"probe_review":          guardianProbeReviewLabel(r.guardianProbeAssessment(threadID, turnID, callID)),
		"sync_outcome":          outcome,
		"sync_decision":         syncDecision,
	}
	if err != nil {
		fields["failure_reason"] = err.Error()
	}
	r.probeLog(threadID, fields)
}

func (r *modelGuardianReviewer) syncProbeModel(threadID, turnID string) string {
	if r == nil || (r.reviewPlan == nil && r.reviewPlanContext == nil) {
		return ""
	}
	return strings.TrimSpace(r.modelForTurn(threadID, turnID))
}

func (r *modelGuardianReviewer) syncProbeContextMode(threadID, turnID string) string {
	if r == nil || r.contextMode == nil {
		return "not_reported"
	}
	if mode := r.contextMode(threadID, turnID).String(); mode != "" {
		return mode
	}
	return "not_reported"
}

func (r *modelGuardianReviewer) emit(threadID string, event *state.Event) {
	if r != nil && r.notify != nil && event != nil {
		r.notify(threadID, event)
	}
}

func (r *modelGuardianReviewer) reviewEndpointValue(threadID, turnID string) model.ResponsesEndpoint {
	if r == nil || r.reviewEndpoint == nil {
		return model.ResponsesEndpointResponses
	}
	return r.reviewEndpoint(threadID, turnID)
}

// emitWarning surfaces a guardian warning notification (Rust's
// EventMsg::GuardianWarning for a timeout or a failed review).
func (r *modelGuardianReviewer) emitWarning(threadID, message string) {
	if r == nil || r.warn == nil || strings.TrimSpace(message) == "" {
		return
	}
	r.warn(threadID, message)
}

func (r *modelGuardianReviewer) recordDecision(threadID, turnID string, decision state.ReviewDecision, reason string) {
	if r == nil || r.breaker == nil {
		return
	}
	if decision == state.DecisionApproved {
		r.recordNonDenial(threadID, turnID)
		return
	}
	policy := state.CircuitBreakerPolicyStandard
	if r.specialty != nil && strings.TrimSpace(r.specialty(threadID, turnID)) == model.ModelSpecialtyCyber {
		policy = state.CircuitBreakerPolicyCyber
	}
	target, ok := r.accountingTurnID(threadID, turnID)
	if !ok {
		return
	}
	action := r.breaker.RecordDenialWithPolicy(target, policy)
	if !action.InterruptTurn {
		return
	}
	// Rust's ReviewDenials::record_denial returns the denial-limit warning only
	// once per turn, and the reviewer counts that interruption immediately
	// before it interrupts the turn (Rust #51334,
	// codex-rs/ext/guardian-reviewer/src/review.rs).
	if r.metrics != nil {
		r.metrics.Counter(telemetry.GuardianDenialLimitReachedMetric, 1, nil)
	}
	if r.interrupt != nil {
		r.interrupt(threadID, target, reason)
	}
}

func guardianAssessmentText(response *model.AgentResponse) string {
	if response == nil {
		return ""
	}
	if message := strings.TrimSpace(response.Message); message != "" {
		return message
	}
	for i := len(response.Items) - 1; i >= 0; i-- {
		if response.Items[i].Type == "agent_message" || response.Items[i].Type == "" {
			if text := strings.TrimSpace(response.Items[i].Text); text != "" {
				return text
			}
		}
	}
	return ""
}

func guardianAssessmentOutputSchema() any {
	return json.RawMessage(`{"type":"object","properties":{"riskLevel":{"type":"string","enum":["low","medium","high","critical"]},"userAuthorization":{"type":"string","enum":["unknown","low","medium","high"]},"outcome":{"type":"string","enum":["allow","deny"]},"rationale":{"type":"string"}},"required":["outcome"],"additionalProperties":false}`)
}

func (r *RuntimeRouter) guardianReviewTranscript(threadID string) []string {
	format := state.GuardianTranscriptFormatLine
	if r != nil {
		format = r.guardianTranscriptFormatForThread(threadID)
	}
	return state.RenderGuardianTranscript(r.guardianReviewTranscriptEntries(threadID), format)
}

// guardianTranscriptFormatForThread resolves the configured transcript
// rendering for a thread (#51465).
func (r *RuntimeRouter) guardianTranscriptFormatForThread(threadID string) state.GuardianTranscriptFormat {
	if r == nil {
		return state.GuardianTranscriptFormatLine
	}
	if cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: strings.TrimSpace(threadID)}); err == nil && cfg != nil {
		return state.ParseGuardianTranscriptFormat(cfg.GuardianV2TranscriptFormat())
	}
	return state.GuardianTranscriptFormatLine
}

// guardianPromptDelivery splits ordered prompt parts into the request prompt
// and the input items that follow it. Native encrypted agent messages stay
// native response items so their ciphertext reaches the reviewer unchanged
// (#49038).
func guardianPromptDelivery(parts []state.GuardianPromptPart) (string, []any) {
	prompt := ""
	start := 0
	if len(parts) > 0 && len(parts[0].Native) == 0 {
		prompt = parts[0].Text
		start = 1
	}
	items := make([]any, 0, len(parts)-start)
	for _, part := range parts[start:] {
		if len(part.Native) > 0 {
			items = append(items, json.RawMessage(part.Native))
			continue
		}
		if strings.TrimSpace(part.Text) == "" {
			continue
		}
		items = append(items, map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": part.Text},
			},
		})
	}
	return prompt, items
}

const guardianTranscriptOmissionNotice = state.GuardianTranscriptOmissionNotice

// transcriptWithoutProposedCall replaces the reviewed call's history copy with
// the placeholder this review's transcript policy uses. Rust #64729 frames the
// pending native MAv2 call as the current approval request whenever native agent
// history is enabled, so the framing no longer needs its own feature flag.
func (r *modelGuardianReviewer) transcriptWithoutProposedCall(threadID string, entries []state.GuardianTranscriptEntry, callID string) []state.GuardianTranscriptEntry {
	if r != nil && r.nativeActionFraming != nil && r.nativeActionFraming(threadID) {
		return state.GuardianTranscriptWithFramedProposedCall(entries, callID)
	}
	return state.GuardianTranscriptWithoutProposedCall(entries, callID)
}

// guardianNativeToolCallTokenLimit is Rust's hard ceiling for a preserved
// native MAv2 call: `entry_limits.tool_tokens.min(9_000)` (#57448).
const guardianNativeToolCallTokenLimit = 9_000

// guardianNativeMultiAgentHistoryEnabled mirrors Rust #59737: native Guardian
// agent history requires both the feature flag and the OpenAI provider, since
// only OpenAI serves the native multi-agent namespace that review preserves.
func guardianNativeMultiAgentHistoryEnabled(cfg *config.Config) bool {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "guardian_native_multi_agent_history") {
		return false
	}
	return configuredModelProviderID(cfg) == model.OpenAIProviderID
}

// guardianNativeMultiAgentNamespace resolves Rust's
// `profile.transcript.options.native_multi_agent_namespace`: native calls are
// preserved only when `guardian_native_multi_agent_history` is enabled on an
// MAv2 turn, and the configured tool namespace falls back to `functions`.
func (r *RuntimeRouter) guardianNativeMultiAgentNamespace(threadID string) string {
	namespace, _ := r.guardianNativeAgentHistory(threadID)
	return namespace
}

// guardianNativeAgentActionFraming mirrors Rust #64729's flagless framing: the
// pending native MAv2 call is its own approval request exactly when native agent
// history is enabled for the turn, so both decisions share one predicate.
func (r *RuntimeRouter) guardianNativeAgentActionFraming(threadID string) bool {
	_, enabled := r.guardianNativeAgentHistory(threadID)
	return enabled
}

// guardianNativeAgentHistory resolves Rust's `native_agent_history_enabled`: the
// feature flag plus the OpenAI provider plus a V2-runtime turn, and returns the
// configured tool namespace for the preserved calls.
func (r *RuntimeRouter) guardianNativeAgentHistory(threadID string) (string, bool) {
	if r == nil {
		return "", false
	}
	threadID = strings.TrimSpace(threadID)
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: threadID})
	if err != nil || cfg == nil {
		return "", false
	}
	if !guardianNativeMultiAgentHistoryEnabled(cfg) {
		return "", false
	}
	agentsConfig, agentsErr := cfg.AgentsConfig(r.configBaseDirForAgents())
	if agentsErr != nil {
		agentsConfig = nil
	}
	if !r.runtimeMultiAgentVersionForTurn(threadID, cfg, agentsConfig).UsesV2Runtime() {
		return "", false
	}
	if v2Config, v2Err := cfg.MultiAgentV2Config(0); v2Err == nil && v2Config != nil {
		if namespace := strings.TrimSpace(v2Config.ToolNamespace); namespace != "" {
			return namespace, true
		}
	}
	return "functions", true
}

// guardianTranscriptBudgeting is the request policy a transcript selection is
// prepared for (Rust guardian-context ContextBudgeting, #60498). Fixed applies
// entry caps and aggregate retention; Elastic keeps the captured originals for
// the configured allocation.
type guardianTranscriptBudgeting = codexctx.GuardianContextBudgeting

const (
	// guardianTranscriptBudgetingFixed applies the per-section request caps.
	guardianTranscriptBudgetingFixed = codexctx.GuardianContextBudgetingFixed
	// guardianTranscriptBudgetingElastic defers entry caps and selection to the
	// configured allocation.
	guardianTranscriptBudgetingElastic = codexctx.GuardianContextBudgetingElastic
)

// guardianTranscriptSelection is the host-selected, profile-retained transcript
// plus the retention notices that must accompany the prompt (#43806).
type guardianTranscriptSelection struct {
	Entries      []state.GuardianTranscriptEntry
	OmissionNote string
	Truncations  []state.TranscriptTruncationObservation
}

// guardianReviewTranscriptSnapshot is one host transcript capture shared by
// every request-preparation pass of a single Guardian review. Rust #61185
// caches the bounded root view for reuse and keeps the originals until request
// preparation; the Go reviewer keeps one collection so the fixed view and the
// elastic allocation cannot see different history.
type guardianReviewTranscriptSnapshot struct {
	profile   state.ContextProfile
	collected []guardianCollectedTranscriptEntry
	fixed     *guardianTranscriptSelection
}

// selection prepares the captured originals for the caller's budgeting mode.
// The fixed view is prepared once and reused; elastic preparation keeps the
// captured originals so its whole-entry allocation decides what survives.
func (s *guardianReviewTranscriptSnapshot) selection(budgeting guardianTranscriptBudgeting) guardianTranscriptSelection {
	if s == nil {
		return guardianTranscriptSelection{}
	}
	if budgeting != guardianTranscriptBudgetingFixed {
		return prepareGuardianTranscriptSelection(s.collected, s.profile, budgeting)
	}
	if s.fixed == nil {
		prepared := prepareGuardianTranscriptSelection(s.collected, s.profile, budgeting)
		s.fixed = &prepared
	}
	return *s.fixed
}

// transcriptSelectionForSnapshot resolves one preparation pass from the
// review's captured snapshot, falling back to the per-call selection hook when
// the reviewer was built without one.
func (r *modelGuardianReviewer) transcriptSelectionForSnapshot(
	threadID string,
	snapshot *guardianReviewTranscriptSnapshot,
	budgeting guardianTranscriptBudgeting,
) guardianTranscriptSelection {
	if snapshot != nil {
		return snapshot.selection(budgeting)
	}
	if r != nil && r.transcriptSelection != nil {
		return r.transcriptSelection(threadID, budgeting)
	}
	return guardianTranscriptSelection{}
}

// guardianReviewTranscriptEntries returns the retained transcript entries.
func (r *RuntimeRouter) guardianReviewTranscriptEntries(threadID string) []state.GuardianTranscriptEntry {
	return r.guardianReviewTranscriptSelection(threadID).Entries
}

// guardianTranscriptRetainedSource resolves the retained original one
// transcript user entry proves delivered (#48110). Rust requires a complete
// user source whose message id and turn match the item, and an asynchronous
// copy proves delivery only when its retained-source-order rendering fits the
// instruction budget; otherwise the original must be redelivered.
func guardianTranscriptRetainedSource(
	context *retainedctx.RetainedContext,
	item *session.Item,
	index int,
	truncated bool,
	target state.ContextTarget,
) (*retainedctx.RetainedSource, string) {
	// Legacy checkpoints have no comparable acceptance order, so their
	// positional labels cannot prove reusable delivery through a transcript
	// copy (Rust filters the whole retained context in that case).
	if context == nil || item == nil || truncated || state.HasLegacyRetainedOrder(context) {
		return nil, ""
	}
	turnID := runtimeSessionItemTurnID(item, index)
	itemID := strings.TrimSpace(item.ID)
	responseItemID := strings.TrimSpace(item.ResponseItemID)
	budget := state.RetainedInstructionByteBudget()
	for _, labeled := range state.RetainedSourceOrderLabels(context) {
		message := labeled.Entry.UserMessage
		if message == nil {
			continue
		}
		source := context.Source(labeled.Entry)
		if source == nil || !source.Complete || source.ID.Role != retainedctx.RetainedSourceRoleUser {
			continue
		}
		sourceID := strings.TrimSpace(source.ID.MessageID)
		if source.ID.TurnID != turnID ||
			sourceID == "" ||
			(sourceID != itemID && sourceID != responseItemID) {
			continue
		}
		rendered := "Retained source order: " + labeled.Label + "\n" +
			state.RootMessage{Kind: state.RootMessageUser, Text: message.Text}.Render()
		if target == state.ContextTargetAsync && len(rendered) > budget {
			return nil, ""
		}
		captured := *source
		return &captured, labeled.Label
	}
	return nil, ""
}

// guardianExecOutputNestedTools returns the nested Code Mode tool names the
// host recorded for one tool output, or nil when the item is not an output or
// its inventory is not final (Rust #60914 reads the same recorded inventory).
func (r *RuntimeRouter) guardianExecOutputNestedTools(threadID string, item *session.Item) []string {
	if r == nil || item == nil {
		return nil
	}
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	switch itemType {
	case "function_call_output", "custom_tool_call_output", "tool_output":
	default:
		return nil
	}
	callID := strings.TrimSpace(item.CallID)
	if callID == "" {
		return nil
	}
	recorder := r.executedToolCallRecorder(threadID)
	if recorder == nil {
		return nil
	}
	names, ok := recorder.ExecOutputNestedToolNames(callID)
	if !ok {
		return nil
	}
	return names
}

// markGuardianSelectedExecResults flags the transcript entries whose recorded
// nested calls match the configured selection, in either their recorded or
// normalized Code Mode spelling (Rust #60914).
func markGuardianSelectedExecResults(entries []state.GuardianTranscriptEntry, selected []string) {
	if len(entries) == 0 || len(selected) == 0 {
		return
	}
	wanted := make(map[string]bool, len(selected)*2)
	for _, name := range selected {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		wanted[name] = true
		wanted[tool.CodeModeNestedIdentifier(name)] = true
	}
	if len(wanted) == 0 {
		return
	}
	for index := range entries {
		for _, name := range entries[index].ExecNestedTools {
			name = strings.TrimSpace(name)
			if wanted[name] || wanted[tool.CodeModeNestedIdentifier(name)] {
				entries[index].SelectedExecResult = true
				break
			}
		}
	}
}

// guardianReviewTranscriptSelection collects the full host snapshot, applies
// the shared synchronous profile's request caps and aggregate retention, and
// preserves original entry numbering for JSON records (#43806, #51465).
func (r *RuntimeRouter) guardianReviewTranscriptSelection(threadID string) guardianTranscriptSelection {
	return r.guardianReviewTranscriptSelectionWithProfile(threadID, r.guardianReviewTranscriptProfile(threadID))
}

// guardianTranscriptCapKind selects the request entry limit that bounds one
// collected text entry (Rust guardian-context prepare_fixed_content, #60498).
type guardianTranscriptCapKind int

const (
	// guardianTranscriptCapNone keeps user messages and manual approvals
	// complete until the final complete-request budget (#44570).
	guardianTranscriptCapNone guardianTranscriptCapKind = iota
	// guardianTranscriptCapMessage bounds ordinary messages.
	guardianTranscriptCapMessage
	// guardianTranscriptCapTool bounds tool calls and outputs.
	guardianTranscriptCapTool
	// guardianTranscriptCapNodeRepl bounds node_repl backed tool output.
	guardianTranscriptCapNodeRepl
)

// guardianNativeEntryKind selects the fixed entry cap a native payload follows.
type guardianNativeEntryKind int

const (
	// guardianNativeEntryText marks evidence whose cap applies to its text.
	guardianNativeEntryText guardianNativeEntryKind = iota
	// guardianNativeEntryProtectedMessage is an encrypted agent message, capped
	// by the message entry limit (#49038, #57241).
	guardianNativeEntryProtectedMessage
	// guardianNativeEntryToolCall is a native MAv2 function call, capped by the
	// tool entry limit (#57448).
	guardianNativeEntryToolCall
)

// guardianCollectedTranscriptEntry captures one transcript item before any
// request policy applies. Rust #60498 keeps collection free of entry caps,
// native-message omission and heartbeat compression so the caller's profile and
// budgeting mode decide what the request delivers.
type guardianCollectedTranscriptEntry struct {
	// callID is host identity, separate from model-authored transcript text.
	callID        string
	callArguments string
	callMatches   int
	entry         state.GuardianTranscriptEntry
	evidence      state.TranscriptEvidenceEntry
	// nativeKind and nativeSize describe a native payload that fixed
	// preparation may replace with an omission notice at the same position.
	nativeKind guardianNativeEntryKind
	nativeSize int
	// capKind resolves the entry limit applied during fixed preparation.
	capKind guardianTranscriptCapKind
}

// guardianReviewTranscriptSelectionWithProfile applies a caller-resolved
// profile to one host snapshot, so synchronous and asynchronous consumers share
// the same collection and preparation path (#41422, #43806, #60498).
func (r *RuntimeRouter) guardianReviewTranscriptSelectionWithProfile(threadID string, profile state.ContextProfile) guardianTranscriptSelection {
	return prepareGuardianTranscriptSelection(
		r.guardianCollectTranscriptWithProfile(threadID, profile),
		profile,
		codexctx.GuardianContextBudgetingFixed,
	)
}

// guardianReviewTranscriptSelectionForBudgeting prepares the same host snapshot
// for the caller's budgeting mode, so an elastic reviewer receives captured
// originals instead of evidence the fixed request policy already shortened.
func (r *RuntimeRouter) guardianReviewTranscriptSelectionForBudgeting(
	threadID string,
	budgeting codexctx.GuardianContextBudgeting,
) guardianTranscriptSelection {
	profile := r.guardianReviewTranscriptProfile(threadID)
	return prepareGuardianTranscriptSelection(
		r.guardianCollectTranscriptWithProfile(threadID, profile),
		profile,
		budgeting,
	)
}

// guardianReviewTranscriptSnapshotForReview captures the host transcript once
// per review request. Rust #61185 caches the bounded root view so fixed and
// elastic preparation read the same originals; this snapshot is shared by both
// preparations and by retries of the same review.
func (r *RuntimeRouter) guardianReviewTranscriptSnapshotForReview(threadID string) *guardianReviewTranscriptSnapshot {
	if r == nil {
		return nil
	}
	profile := r.guardianReviewTranscriptProfile(threadID)
	return &guardianReviewTranscriptSnapshot{
		profile:   profile,
		collected: r.guardianCollectTranscriptWithProfile(threadID, profile),
	}
}

// guardianReviewTranscriptProfile resolves the synchronous reviewer transcript
// profile for one thread: the entry limits and options the host snapshot uses
// before any budgeting mode applies.
func (r *RuntimeRouter) guardianReviewTranscriptProfile(threadID string) state.ContextProfile {
	profile := state.SynchronousContextProfile()
	// Rust #57176 resolves the node_repl output cap from the turn's evidence
	// mode before transcript preparation; a disabled evidence mode keeps the
	// ordinary tool entry cap.
	profile.Transcript.EntryLimits.NodeReplOutputTokens = r.guardianNodeReplResultTokenLimit(threadID)
	// Rust #57448 resolves the native MAv2 namespace from the reviewed turn, so
	// only an enabled feature on a V2 turn preserves native calls.
	profile.Transcript.Options.NativeMultiAgentNamespace = r.guardianNativeMultiAgentNamespace(threadID)
	return profile
}

// guardianCollectTranscriptWithProfile captures original transcript entries
// without applying request entry caps, native omission or heartbeat
// compression (Rust guardian-context collection, #60498).
func (r *RuntimeRouter) guardianCollectTranscriptWithProfile(threadID string, profile state.ContextProfile) []guardianCollectedTranscriptEntry {
	record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, true)
	if err != nil || record == nil {
		return nil
	}
	items := r.guardianReviewHistoryItems(threadID, record)
	retainedContext := r.guardianRetainedContextForTurn(threadID, "")
	toolCalls := map[string]session.Item{}
	callMatches := map[string]int{}
	for _, item := range items {
		if item.Type == "function_call" || item.Type == "custom_tool_call" {
			callMatches[item.CallID]++
		}
		switch strings.ToLower(strings.TrimSpace(item.Type)) {
		case "function_call", "custom_tool_call", "tool_search_call", "local_shell_call", "web_search_call":
			if callID := strings.TrimSpace(item.CallID); callID != "" {
				toolCalls[callID] = item
			}
		}
	}
	collected := make([]guardianCollectedTranscriptEntry, 0, len(items))
	seenNativeAgentMessageIDs := map[string][]byte{}
	// Rust #65739 hides transcripts for uploads the provider has since rejected
	// even though the persisted message still names their file IDs.
	rejectedAudio := r.rejectedAudioFileIDs(strings.TrimSpace(threadID))
	for i := range items {
		item := items[i]
		// Rust #65817 collects transcript evidence immediately before the
		// ordinary history item, preserving the recording's conversation order.
		collected = append(collected, guardianAudioTranscriptEntries(&item, i, profile.Transcript.Options.IncludeToolOutputs, rejectedAudio)...)
		execNestedTools := r.guardianExecOutputNestedTools(threadID, &item)
		// Rust #54316 (guardian-context/src/history.rs): compaction summaries are
		// excluded from the transcript while the surrounding user messages
		// survive, including a message whose text matches the summary.
		if guardianTranscriptExcludedItem(&item, profile.Transcript.Options.IncludeReasoning) ||
			!guardianTranscriptOptionsIncludeItem(&item, profile.Transcript.Options) {
			continue
		}
		// Rust #49038: encrypted agent messages carry evidence such as a
		// parent reply. The ciphertext stays whole; fixed preparation decides
		// whether it fits the message entry limit or becomes an omission notice.
		if native, ok := guardianNativeAgentMessage(&item); ok {
			if id := strings.TrimSpace(item.ID); id != "" {
				if previous, duplicate := seenNativeAgentMessageIDs[id]; duplicate {
					if bytes.Equal(previous, native) {
						continue
					}
					// A conflicting payload under one ID is invalid evidence.
					// Skip it rather than admitting ambiguous reviewer context.
					continue
				}
				seenNativeAgentMessageIDs[id] = append([]byte(nil), native...)
			}
			collected = append(collected, guardianCollectedTranscriptEntry{
				entry:    state.GuardianTranscriptEntry{Author: "assistant", Native: native},
				evidence: state.TranscriptEvidenceEntry{Kind: state.GuardianTranscriptProtectedMessage, Role: "assistant", Tokens: utils.ApproxTokenCount(string(native))},
				// Native ciphertext cannot be text-truncated or rendered. Its
				// serialized cost stays out of async text-truncation
				// observations, so the cap decision uses nativeSize instead.
				nativeKind: guardianNativeEntryProtectedMessage,
				nativeSize: len(native),
				capKind:    guardianTranscriptCapNone,
			})
			continue
		}
		// Rust #57448: an enabled native MAv2 history keeps the complete
		// function call so the backend can decrypt it, or fixed preparation
		// replaces the whole item with an omission notice at the same position.
		if native, ok := guardianNativeMultiAgentCall(&item, profile.Transcript.Options.NativeMultiAgentNamespace); ok {
			name := guardianNativeFunctionCallName(&item)
			lineRole := "tool " + name + " call"
			collected = append(collected, guardianCollectedTranscriptEntry{
				callID:      item.CallID,
				callMatches: callMatches[item.CallID],
				entry: state.GuardianTranscriptEntry{
					Author:   "tool",
					Label:    name,
					LineRole: lineRole,
					Native:   native,
				},
				evidence: state.TranscriptEvidenceEntry{
					Kind:          state.GuardianTranscriptTool,
					Role:          lineRole,
					Tokens:        state.GuardianNativeFunctionCallTokens(native),
					OriginalBytes: len(native),
				},
				nativeKind: guardianNativeEntryToolCall,
				nativeSize: len(native),
				capKind:    guardianTranscriptCapNone,
			})
			continue
		}
		text := strings.TrimSpace(item.Text)
		if text == "" && len(item.Content) > 0 {
			for _, part := range item.Content {
				if strings.TrimSpace(part.Text) != "" {
					text = strings.TrimSpace(part.Text)
					break
				}
			}
		}
		if text == "" {
			itemType := strings.ToLower(strings.TrimSpace(item.Type))
			if strings.HasSuffix(itemType, "_output") {
				text = "[non-text output]"
			} else if itemType == "local_shell_call" || itemType == "web_search_call" || itemType == "tool_search_call" {
				if encoded, err := json.Marshal(item.Data); err == nil {
					text = string(encoded)
				}
			}
		}
		if text == "" {
			continue
		}
		if lineRole, label, include, isTool := guardianToolTranscriptRole(&item, toolCalls); isTool {
			if !include {
				continue
			}
			capKind := guardianTranscriptCapTool
			if mcp.IsNodeReplBackedServer(strings.TrimSpace(item.Namespace)) ||
				mcp.IsNodeReplBackedServer(strings.TrimSpace(item.Name)) {
				capKind = guardianTranscriptCapNodeRepl
			}
			callID := ""
			if item.Type == "function_call" || item.Type == "custom_tool_call" {
				callID = item.CallID
			}
			collected = append(collected, guardianCollectedTranscriptEntry{
				callID:        callID,
				callArguments: item.Text,
				callMatches:   callMatches[callID],
				entry: state.GuardianTranscriptEntry{
					Author:          "tool",
					Label:           label,
					LineRole:        lineRole,
					Text:            text,
					ExecNestedTools: execNestedTools,
				},
				evidence: state.TranscriptEvidenceEntry{
					Kind:          state.GuardianTranscriptTool,
					Role:          lineRole,
					Text:          text,
					OriginalBytes: len(text),
				},
				capKind: capKind,
			})
			continue
		}
		role := strings.TrimSpace(item.Role)
		if role == "" {
			role = strings.TrimSpace(item.Type)
		}
		if guardianTranscriptIsCompactionSummary(&item) {
			// Rust #54281: local compaction stores generated summaries with the
			// "user" wire role, but a summary is not user authorization, so the
			// transcript attributes it to the assistant while real user
			// messages keep their attribution.
			role = "assistant"
		}
		kind := guardianTranscriptKindForItem(&item, role)
		capKind := guardianTranscriptCapMessage
		if kind == state.GuardianTranscriptTool {
			capKind = guardianTranscriptCapTool
			nodeRepl := mcp.IsNodeReplBackedServer(strings.TrimSpace(item.Namespace)) ||
				mcp.IsNodeReplBackedServer(strings.TrimSpace(item.Name))
			if !nodeRepl {
				if call, ok := toolCalls[strings.TrimSpace(item.CallID)]; ok {
					nodeRepl = mcp.IsNodeReplBackedServer(strings.TrimSpace(call.Namespace)) ||
						mcp.IsNodeReplBackedServer(strings.TrimSpace(call.Name))
				}
			}
			if nodeRepl {
				capKind = guardianTranscriptCapNodeRepl
			}
		}
		// Rust #44570 keeps user messages and manual approvals complete through
		// transcript preparation. They may be shortened only by the final
		// complete-request budget so a later instruction is not lost first.
		if kind == state.GuardianTranscriptUser || kind == state.GuardianTranscriptManualApproval {
			capKind = guardianTranscriptCapNone
		}
		var retainedSource *retainedctx.RetainedSource
		var retainedOrder string
		if kind == state.GuardianTranscriptUser {
			retainedSource, retainedOrder = guardianTranscriptRetainedSource(retainedContext, &item, i, false, profile.Target)
		}
		entry := state.GuardianTranscriptEntry{
			Author:              guardianTranscriptAuthor(role),
			RetainedSourceOrder: retainedOrder,
			RetainedSource:      retainedSource,
			Text:                text,
		}
		if role != "" {
			entry.Label = guardianTranscriptLabel(role)
			entry.LineRole = role
		}
		label := guardianTranscriptLabel(role)
		if label == "" {
			label = role
		}
		// Rust #57519: keep scheduler provenance on the collected entry.
		// Compression runs during preparation over the complete snapshot, so
		// full and delta requests keep absolute reference numbers.
		scheduled := false
		var heartbeat *state.TranscriptHeartbeat
		if kind == state.GuardianTranscriptUser {
			origin := retainedctx.UserInputOriginFromMessage(role, sessionItemContentItemKinds(&item))
			if origin == retainedctx.UserInputOriginHeartbeat {
				scheduled = true
				if parsed, ok := retainedctx.HeartbeatFromMessage(origin, []string{text}); ok {
					heartbeat = &state.TranscriptHeartbeat{
						AutomationID: parsed.AutomationID,
						Timestamp:    parsed.Timestamp,
						Instructions: parsed.Instructions,
					}
				}
			}
		}
		collected = append(collected, guardianCollectedTranscriptEntry{
			entry: entry,
			evidence: state.TranscriptEvidenceEntry{
				Kind:          kind,
				Role:          label,
				Text:          text,
				OriginalBytes: len(text),
				Scheduled:     scheduled,
				Heartbeat:     heartbeat,
			},
			capKind: capKind,
		})
	}
	return collected
}

// guardianAudioTranscriptEntries mirrors Rust #65739/#66512
// `audio_transcripts_for`: completed speech becomes source-attributed evidence,
// inline slots are consumed positionally, and a recording the host could not
// transcribe turns into an explicit evidence gap on the turn it was submitted
// on instead of disappearing from the review.
func guardianAudioTranscriptEntries(item *session.Item, index int, includeToolOutputs bool, rejectedAudio audiofiles.RejectedSet) []guardianCollectedTranscriptEntry {
	if item == nil {
		return nil
	}
	transcripts := session.ItemFileAudioTranscripts(item)
	omitted := session.ItemOmittedToolAudioTranscripts(item)
	slots := session.ItemInlineAudioTranscripts(item)
	if len(transcripts) == 0 && len(omitted) == 0 && len(slots) == 0 {
		return nil
	}
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	isUser := strings.EqualFold(strings.TrimSpace(item.Role), "user") &&
		(itemType == "message" || itemType == "user_message")
	isTool := itemType == "function_call_output" || itemType == "custom_tool_call_output" || itemType == "tool_output"
	if !isUser && !isTool {
		return nil
	}
	callID := strings.TrimSpace(firstNonEmpty(item.CallID, stringFromAny(item.Data["call_id"]), stringFromAny(item.Metadata["callId"])))
	name := strings.TrimSpace(firstNonEmpty(item.Name, stringFromAny(item.Data["name"])))
	namespace := strings.TrimSpace(firstNonEmpty(item.Namespace, stringFromAny(item.Data["namespace"])))
	turnID := ""
	if isUser {
		turnID = strings.TrimSpace(firstNonEmpty(stringFromAny(item.Metadata["turnId"]), stringFromAny(item.Metadata["turn_id"])))
		if turnID == "" {
			return nil
		}
	}
	// A standalone function result has no call to attribute speech to, so its
	// missing slot is consumed without reporting a budget omission.
	standaloneOutput := isTool && callID == "" && !strings.EqualFold(itemType, "custom_tool_call_output")
	entries := make([]guardianCollectedTranscriptEntry, 0, len(slots)+1)
	reportedOmission := false
	seenToolFiles := map[string]bool{}
	slotIndex := 0
	for _, audio := range session.ItemAudioParts(item) {
		text := ""
		resolved := false
		if audio.Kind == session.AudioPartInline {
			if slotIndex >= len(slots) {
				// Rust `inline.next()?`: an item without a slot for this
				// recording has no positional evidence to offer.
				continue
			}
			slot := slots[slotIndex]
			slotIndex++
			if slot == nil && standaloneOutput {
				continue
			}
			if slot != nil {
				text, resolved = *slot, true
			}
		} else {
			fileID := audio.FileID
			if rejectedAudio.Has(fileID) {
				continue
			}
			if isTool {
				if seenToolFiles[fileID] {
					continue
				}
				seenToolFiles[fileID] = true
				if !omitted[fileID] {
					value, ok := transcripts[fileID]
					if !ok {
						// Standalone outputs can retain a recording without a
						// cache hit.
						continue
					}
					text, resolved = value, true
				}
			} else if value, ok := transcripts[fileID]; ok {
				text, resolved = value, true
			}
		}
		if !resolved {
			if reportedOmission {
				continue
			}
			reportedOmission = true
		}
		transcript := guardiancontext.AudioTranscript{Text: text}
		switch {
		case isUser && resolved:
			transcript.Source = guardiancontext.AudioTranscriptUserInput
			transcript.TurnID = turnID
		case isUser:
			transcript.Source = guardiancontext.AudioTranscriptUnavailableUserInput
			transcript.TurnID = turnID
		case callID != "":
			transcript.Source = guardiancontext.AudioTranscriptToolOutput
			transcript.CallID = callID
			transcript.Omitted = !resolved
		case name != "":
			transcript.Source = guardiancontext.AudioTranscriptStandaloneToolOutput
			transcript.Namespace = namespace
			transcript.ToolName = name
			transcript.Omitted = !resolved
		default:
			continue
		}
		entry := guardiancontext.CollectAudioTranscript(transcript, guardiancontext.ConversationTranscriptOptions{IncludeToolOutputs: includeToolOutputs})
		if entry == nil {
			continue
		}
		label := entry.Kind.Role()
		author := "tool"
		kind := state.GuardianTranscriptTool
		capKind := guardianTranscriptCapTool
		if isUser {
			author = "audio_transcript"
			kind = state.GuardianTranscriptMessage
			capKind = guardianTranscriptCapMessage
		}
		entries = append(entries, guardianCollectedTranscriptEntry{
			entry: state.GuardianTranscriptEntry{
				Author:          author,
				Label:           label,
				LineRole:        label,
				Text:            entry.Text,
				AudioTranscript: true,
			},
			evidence: state.TranscriptEvidenceEntry{
				Kind:          kind,
				Role:          label,
				Text:          entry.Text,
				OriginalBytes: entry.OriginalBytes,
			},
			capKind: capKind,
		})
	}
	return entries
}

// prepareGuardianTranscriptSelection turns captured evidence into the request
// transcript for one profile and budgeting mode (Rust prepare_context, #60498).
// Heartbeat compression and fixed entry caps run here, after collection, so a
// later delta offset still references absolute entry numbers. Elastic
// preparation keeps every captured entry so the configured allocation decides
// what is delivered.
func prepareGuardianTranscriptSelection(
	collected []guardianCollectedTranscriptEntry,
	profile state.ContextProfile,
	budgeting codexctx.GuardianContextBudgeting,
) guardianTranscriptSelection {
	if collected == nil {
		// Collection reports a missing thread record as nil so callers keep the
		// zero-value selection instead of an empty transcript (#60498).
		return guardianTranscriptSelection{}
	}
	entries := make([]state.GuardianTranscriptEntry, 0, len(collected))
	evidence := make([]state.TranscriptEvidenceEntry, 0, len(collected))
	for _, item := range collected {
		entries = append(entries, item.entry)
		evidence = append(evidence, item.evidence)
	}
	state.CompressGuardianTranscriptHeartbeats(evidence, 0)
	// Entries and evidence stay parallel; mirror compressed scheduler text onto
	// the host-attributed entries the prompt renders. Native entries carry
	// ciphertext instead of text and are never scheduler messages.
	for index := range entries {
		if len(entries[index].Native) == 0 {
			// Rust clears an asynchronous scheduled copy's source when heartbeat
			// compression rewrites it, so the rewritten entry cannot claim to
			// carry the original revision (#57519, #48110).
			if profile.Target == state.ContextTargetAsync && evidence[index].Scheduled && evidence[index].Text != entries[index].Text {
				entries[index].RetainedSource = nil
				entries[index].RetainedSourceOrder = ""
			}
			entries[index].Text = evidence[index].Text
		}
		entries[index].Async = profile.Target == state.ContextTargetAsync
	}
	if budgeting == codexctx.GuardianContextBudgetingFixed {
		applyGuardianFixedTranscriptCaps(collected, entries, evidence, profile)
	}
	rendered := profile.RenderTranscriptForBudgeting(evidence, 0, budgeting)
	retained := make([]state.GuardianTranscriptEntry, 0, len(rendered.Indices))
	for _, index := range rendered.Indices {
		entry := entries[index]
		entry.Index = index
		entry.Optional = guardianTranscriptEvidenceOptional(evidence[index])
		entry.Historical = evidence[index].Kind == state.GuardianTranscriptUser ||
			evidence[index].Kind == state.GuardianTranscriptManualApproval
		retained = append(retained, entry)
	}
	return guardianTranscriptSelection{
		Entries:      retained,
		OmissionNote: rendered.OmissionNote,
		Truncations:  rendered.Truncations,
	}
}

// applyGuardianFixedTranscriptCaps applies the request-time entry caps Rust
// guardian-context prepare_fixed_content owns (#60498): non-authorization text
// is truncated to the profile entry limit and an oversized native payload
// becomes an omission notice at the same position.
func applyGuardianFixedTranscriptCaps(
	collected []guardianCollectedTranscriptEntry,
	entries []state.GuardianTranscriptEntry,
	evidence []state.TranscriptEvidenceEntry,
	profile state.ContextProfile,
) {
	limits := profile.Transcript.EntryLimits
	for index := range collected {
		item := collected[index]
		switch item.nativeKind {
		case guardianNativeEntryProtectedMessage:
			// Rust #57241: encrypted agent messages use the configured message
			// entry cap directly instead of a hard-coded 9,000-token ceiling, so
			// a larger configured limit admits larger native items.
			if item.nativeSize > utils.ApproxBytesForTokens(limits.MessageTokens) {
				entries[index] = state.GuardianTranscriptEntry{
					Author:   "assistant",
					LineRole: "assistant",
					Text:     guardianTranscriptOmissionNotice,
				}
				evidence[index] = state.TranscriptEvidenceEntry{
					Kind: state.GuardianTranscriptProtectedMessage,
					Role: "assistant",
					Text: guardianTranscriptOmissionNotice,
				}
			}
			continue
		case guardianNativeEntryToolCall:
			if state.GuardianNativeFunctionCallTokens(entries[index].Native) > min(limits.ToolTokens, guardianNativeToolCallTokenLimit) {
				lineRole := entries[index].LineRole
				entries[index] = state.GuardianTranscriptEntry{
					Author:   entries[index].Author,
					Label:    entries[index].Label,
					LineRole: lineRole,
					Text:     guardianTranscriptOmissionNotice,
				}
				evidence[index] = state.TranscriptEvidenceEntry{
					Kind:          state.GuardianTranscriptTool,
					Role:          lineRole,
					Text:          guardianTranscriptOmissionNotice,
					OriginalBytes: item.nativeSize,
				}
			}
			continue
		}
		if item.capKind == guardianTranscriptCapNone {
			continue
		}
		limit := limits.MessageTokens
		switch item.capKind {
		case guardianTranscriptCapTool:
			limit = limits.ToolTokens
		case guardianTranscriptCapNodeRepl:
			limit = limits.NodeReplOutputTokens
		}
		limited, _ := truncateGuardianTranscriptEntry(evidence[index].Text, limit)
		evidence[index].Text = limited
		entries[index].Text = limited
	}
}

// guardianTranscriptEvidenceOptional reports whether Rust's composed budget may
// omit this evidence (#44281): ordinary assistant commentary and tool
// calls/results are optional, while user messages, developer context, final
// assistant answers and encrypted native evidence are required.
func guardianTranscriptEvidenceOptional(entry state.TranscriptEvidenceEntry) bool {
	switch entry.Kind {
	case state.GuardianTranscriptMessage, state.GuardianTranscriptTool:
		return true
	default:
		return false
	}
}

// guardianTranscriptKindForItem maps one stored item to the profile's retention
// pools. Developer messages and final assistant answers are protected context;
// commentary and compaction summaries use the ordinary message pool.
func guardianTranscriptKindForItem(item *session.Item, role string) state.GuardianTranscriptKind {
	if item != nil {
		switch strings.ToLower(strings.TrimSpace(item.Type)) {
		case "function_call", "custom_tool_call", "local_shell_call", "web_search_call",
			"function_call_output", "custom_tool_call_output", "tool_output":
			return state.GuardianTranscriptTool
		}
	}
	switch strings.TrimSpace(role) {
	case "user":
		return state.GuardianTranscriptUser
	case "developer":
		return state.GuardianTranscriptManualApproval
	case "tool":
		return state.GuardianTranscriptTool
	case "assistant":
		if item == nil || guardianTranscriptIsCompactionSummary(item) {
			return state.GuardianTranscriptMessage
		}
		if phase, _ := item.Data["phase"].(string); strings.TrimSpace(phase) == "commentary" {
			return state.GuardianTranscriptMessage
		}
		return state.GuardianTranscriptProtectedMessage
	default:
		return state.GuardianTranscriptMessage
	}
}

// guardianToolTranscriptRole mirrors the shared Guardian transcript
// collector's tool attribution (#41879): calls use "tool <name> call", paired
// outputs inherit the source call's name, and an output whose call is no
// longer present remains a generic "tool result" instead of disappearing.
func guardianToolTranscriptRole(item *session.Item, toolCalls map[string]session.Item) (lineRole, label string, include, isTool bool) {
	if item == nil {
		return "", "", false, false
	}
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	switch itemType {
	case "function_call", "custom_tool_call", "tool_search_call", "local_shell_call", "web_search_call":
		name := guardianToolTranscriptName(item)
		if name == "" {
			return "", "", false, true
		}
		return "tool " + name + " call", name, true, true
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_output":
		name := ""
		if callID := strings.TrimSpace(item.CallID); callID != "" {
			if call, ok := toolCalls[callID]; ok {
				name = guardianToolTranscriptName(&call)
			}
			if name == "" {
				return "tool result", "tool", true, true
			}
		} else {
			name = guardianToolTranscriptName(item)
			if name == "" {
				return "", "", false, true
			}
		}
		return "tool " + name + " result", name, true, true
	default:
		return "", "", false, false
	}
}

func guardianToolTranscriptName(item *session.Item) string {
	if item == nil {
		return ""
	}
	name := strings.TrimSpace(item.Name)
	if name == "" {
		name = firstNonEmpty(
			stringFromAny(item.Data["name"]),
			stringFromAny(item.Data["tool"]),
		)
	}
	namespace := strings.TrimSpace(item.Namespace)
	if namespace == "" {
		namespace = stringFromAny(item.Data["namespace"])
	}
	if name == "" {
		switch strings.ToLower(strings.TrimSpace(item.Type)) {
		case "local_shell_call":
			name = "shell"
		case "web_search_call":
			name = "web_search"
		case "tool_search_call", "tool_search_output":
			name = "tool_search"
		}
	}
	if name == "" {
		return ""
	}
	if namespace != "" && !strings.HasPrefix(name, namespace+".") {
		name = namespace + "." + name
	}
	return name
}

// truncateGuardianTranscriptEntry applies the profile's per-entry token cap
// before aggregate retention. Rust's collect_transcript bounds every non-user
// entry with the shared guardian_context::truncate_text primitive, so both
// transcript evidence and request budgeting use the same UTF-8-safe prefix,
// suffix, and `<truncated omitted_approx_tokens="N" />` marker.
func truncateGuardianTranscriptEntry(text string, tokenLimit int) (string, bool) {
	return codexctx.GuardianTruncateText(text, tokenLimit)
}

// guardianTranscriptAuthor mirrors Rust's ConversationTranscriptEntryKind
// author mapping. Unknown roles stay assistant-authored with their role kept as
// a descriptive label.
func guardianTranscriptAuthor(role string) string {
	switch strings.TrimSpace(role) {
	case "user", "developer", "assistant", "tool":
		return strings.TrimSpace(role)
	default:
		return "assistant"
	}
}

// guardianTranscriptLabel keeps a role that differs from its author as the
// descriptive label Rust renders in JSON records.
func guardianTranscriptLabel(role string) string {
	trimmed := strings.TrimSpace(role)
	if trimmed == "" || trimmed == guardianTranscriptAuthor(trimmed) {
		return ""
	}
	return trimmed
}

// guardianTranscriptExcludedItem reports whether a session item is kept out of
// the Guardian review transcript. Reasoning is omitted unless the request
// enables it, while context-compaction and compaction-trigger items never carry
// guardrail evidence. A copied manual approval is model context rather than the
// child's own trusted approval evidence (Rust
// guardian-context/src/transcript.rs::is_inherited_manual_approval, #52535), so
// it is dropped as well.
func guardianTranscriptExcludedItem(item *session.Item, includeReasoning bool) bool {
	if item == nil {
		return false
	}
	switch strings.TrimSpace(item.Type) {
	case "reasoning":
		return !includeReasoning
	case "context_compaction", "compaction_trigger":
		return true
	}
	// Rust #46064 (guardian-context/src/transcript.rs): a developer message is
	// the only role the transcript filters by text. The manual-approval marker
	// that authorizes a previously rejected action survives as `developer`
	// evidence; ordinary developer context never reaches the reviewer.
	if guardianTranscriptDropsDeveloperMessage(item) {
		return true
	}
	return guardianTranscriptIsInheritedManualApproval(item)
}

// guardianTranscriptDropsDeveloperMessage reports whether a developer message is
// ordinary context rather than the manual-approval marker the transcript keeps.
func guardianTranscriptDropsDeveloperMessage(item *session.Item) bool {
	if item == nil || !strings.EqualFold(strings.TrimSpace(item.Role), "developer") {
		return false
	}
	return !sessionItemIsManualApprovalMessage(item)
}

// guardianTranscriptOptionsIncludeItem applies the profile's independent source
// flags for tool calls and tool outputs (#41422).
func guardianTranscriptOptionsIncludeItem(item *session.Item, options state.ConversationTranscriptOptions) bool {
	if item == nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "function_call", "custom_tool_call", "local_shell_call", "web_search_call":
		return options.IncludeToolCalls
	case "function_call_output", "custom_tool_call_output", "tool_output":
		return options.IncludeToolOutputs
	default:
		return true
	}
}

// sessionItemIsManualApprovalMessage mirrors the role/marker half of Rust's
// guardian-context/src/transcript.rs::is_inherited_manual_approval (#52535): an
// explicit manual action approval is written as a developer message whose text
// begins with the shared manual-approval marker.
func sessionItemIsManualApprovalMessage(item *session.Item) bool {
	if item == nil {
		return false
	}
	switch strings.TrimSpace(item.Type) {
	case "message", "user_message", "userMessage":
	default:
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(item.Role), "developer") {
		return false
	}
	if sessionItemManualApprovalText(item.Text) {
		return true
	}
	for _, part := range item.Content {
		if sessionItemManualApprovalText(part.Text) {
			return true
		}
	}
	return false
}

// sessionItemManualApprovalText mirrors Rust's `text.starts_with(marker)` test.
// The stored text is verbatim, so the marker is compared as-is; the trimmed form
// keeps parity with the transcript's own text normalization.
func sessionItemManualApprovalText(text string) bool {
	if text == "" {
		return false
	}
	return strings.HasPrefix(text, state.DeniedActionApprovalPrefix) ||
		strings.HasPrefix(strings.TrimSpace(text), state.DeniedActionApprovalPrefix)
}

// guardianTranscriptIsInheritedManualApproval mirrors Rust
// guardian-context/src/transcript.rs::is_inherited_manual_approval (#52535): a
// manual approval copied from the parent carries inherited provenance and must
// not be recaptured as the child's own authorization evidence. Rust filters it
// before dropping envelope provenance, including when replaying review
// checkpoints; a Go session item keeps that provenance in its harness metadata.
func guardianTranscriptIsInheritedManualApproval(item *session.Item) bool {
	if !sessionItemIsManualApprovalMessage(item) {
		return false
	}
	metadata := harnessMetadataFromSessionItem(item)
	return metadata != nil && metadata.InheritedUserMessage
}

// guardianTranscriptIsCompactionSummary reports whether a session item is a
// generated compaction summary (Rust #54281): either the harness-owned content
// classification names the shared compaction summary kind, or Go's persisted
// compaction marker names it. Both are model context, not user evidence.
func guardianTranscriptIsCompactionSummary(item *session.Item) bool {
	if item == nil {
		return false
	}
	for _, kind := range sessionItemContentItemKinds(item) {
		if strings.EqualFold(kind, codexctx.CompactionSummaryKind) {
			return true
		}
	}
	return sessionItemIsCompactionOutput(item)
}

// guardianReviewReasonRequiresStrictNotification mirrors the Rust app-server
// check introduced with #43462: only an in-progress review whose trigger is one
// of these strict reasons emits autoApprovalReview/strictReviewRequired.
func guardianReviewReasonRequiresStrictNotification(reason state.GuardianReviewReason) bool {
	switch reason {
	case state.GuardianReviewReasonElevatedRisk,
		state.GuardianReviewReasonStaleScore,
		state.GuardianReviewReasonIncompatibleCompaction,
		state.GuardianReviewReasonScoringFailure,
		state.GuardianReviewReasonAuthorizationChanged:
		return true
	default:
		return false
	}
}

func (r *RuntimeRouter) notifyGuardianReviewEvent(threadID string, event *state.Event) {
	if r == nil || event == nil {
		return
	}
	targetItemID := optionalStringPointer(event.TargetItemID)
	action := GuardianApprovalReviewAction{
		Type:          event.Action.Type,
		Source:        GuardianCommandSource(event.Action.Source),
		Command:       event.Action.Command,
		Program:       event.Action.Program,
		Argv:          append([]string(nil), event.Action.Argv...),
		CWD:           event.Action.CWD,
		Files:         append([]string(nil), event.Action.Files...),
		Target:        event.Action.Target,
		Host:          event.Action.Host,
		Protocol:      NetworkApprovalProtocol(event.Action.Protocol),
		Port:          event.Action.Port,
		Server:        event.Action.Server,
		ToolName:      event.Action.ToolName,
		ConnectorID:   optionalStringPointer(event.Action.ConnectorID),
		ConnectorName: optionalStringPointer(event.Action.ConnectorName),
		ToolTitle:     optionalStringPointer(event.Action.ToolTitle),
		Reason:        optionalStringPointer(event.Action.Reason),
		Permissions:   guardianRequestPermissionProfile(event.Action.Permissions),
		ApprovalID:    event.Action.ApprovalID,
		ProcessID:     event.Action.ProcessID,
		Stdin:         event.Action.Chars,
	}
	review := guardianApprovalReviewFromState(event)
	if event.Status == state.StatusInProgress {
		r.notify(NotificationItemGuardianApprovalReviewStarted, &ItemGuardianApprovalReviewStartedNotification{
			ThreadID: threadID, TurnID: event.TurnID, StartedAtMS: uint64(event.StartedAtMS), ReviewID: event.ID, TargetItemID: targetItemID, Review: review, Action: action,
		})
		if event.ReviewReason != nil && guardianReviewReasonRequiresStrictNotification(*event.ReviewReason) {
			r.notify(NotificationStrictReviewRequired, &StrictReviewRequiredNotification{
				ThreadID: threadID, TurnID: event.TurnID, StartedAtMS: uint64(event.StartedAtMS),
			})
		}
		return
	}
	completedAt := event.StartedAtMS
	if event.CompletedAtMS != nil {
		completedAt = *event.CompletedAtMS
	}
	var reviewedActionRootTurnID *string
	if event.ReviewedActionRootTurnID != nil {
		value := strings.TrimSpace(*event.ReviewedActionRootTurnID)
		reviewedActionRootTurnID = stringPtrIfNotEmpty(value)
	}
	r.notify(NotificationItemGuardianApprovalReviewCompleted, &ItemGuardianApprovalReviewCompletedNotification{
		ThreadID: threadID, TurnID: event.TurnID, StartedAtMS: uint64(event.StartedAtMS), CompletedAtMS: uint64(completedAt), ReviewID: event.ID, TargetItemID: targetItemID,
		DecisionSource: AutoReviewDecisionSourceAgent, Review: review, Action: action,
		guardianContextMode:              event.GuardianContextMode,
		guardianClassifierTurnID:         event.ClassifierTurnID,
		guardianReviewedActionRootTurnID: reviewedActionRootTurnID,
		guardianReviewedActionTruncated:  event.ReviewedActionTruncated,
		guardianResponseID:               strings.TrimSpace(event.GuardianResponseID),
	})
}

func guardianRequestPermissionProfile(values map[string]any) *RequestPermissionProfile {
	if len(values) == 0 {
		return nil
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return nil
	}
	var profile RequestPermissionProfile
	if err := json.Unmarshal(raw, &profile); err != nil {
		return nil
	}
	return &profile
}

// guardianActiveTurnID returns the thread's active turn for Guardian denial
// accounting (Rust #44866). An empty result means the review belongs to a turn
// that is no longer running, so nothing is counted against a newer turn.
func (r *RuntimeRouter) guardianActiveTurnID(threadID string) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.threads.ActiveTurnID(strings.TrimSpace(threadID)))
}

func (r *RuntimeRouter) interruptTurnForGuardianCircuitBreaker(threadID, turnID, reason string) {
	if r == nil {
		return
	}
	appErr := r.guardianCircuitBreakError(threadID, reason)
	if r.activeRuntimeTurnSnapshot(threadID) != nil {
		active, ok := r.interruptRuntimeTurnIfNoPendingInput(threadID, turnID)
		if !ok {
			return
		}
		// Rust #49475: abort callbacks complete before the terminal event.
		r.runInterruptHook(active)
		// Rust #65341: a conditional interruption emits TurnAborted without
		// adding the synthetic `<turn_aborted>` marker to the next request.
		r.finishTurnInterruptedAnalyticsWithError(threadID, turnID, active.StartedAtMS, analyticsContextFromActiveRuntimeTurn(active), turnAbortReasonInterrupted, appErr, false)
		active.SamplingInterrupt.Finish()
		r.deliverGuardianInterruptionToParent(threadID, reason)
		return
	}
	_, _ = r.requireTurns().Interrupt(&turn.TurnInterruptParams{ThreadID: threadID, TurnID: turnID})
	r.deliverGuardianInterruptionToParent(threadID, reason)
}

// guardianCircuitBreakError returns the opt-in structured error attached to a
// Guardian denial-limit interruption (Rust #48796). Without the strict action,
// older clients continue to receive only the interrupted turn and warning.
func (r *RuntimeRouter) guardianCircuitBreakError(threadID, reason string) *TurnError {
	if r == nil {
		return nil
	}
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: threadID})
	if err != nil || cfg == nil || cfg.GuardianCircuitBreakAction() != "strict" {
		return nil
	}
	return &TurnError{
		Message:        firstNonEmpty(strings.TrimSpace(reason), "Guardian denied the action repeatedly."),
		CodexErrorInfo: CodexErrorInfo("tooManyDenials"),
	}
}

// deliverGuardianInterruptionToParent forwards a strict-mode
// `tooManyDenials` interruption to a MultiAgentV2 child's parent (Rust #49312).
// Ordinary interruptions and the default circuit-break action stay silent.
func (r *RuntimeRouter) deliverGuardianInterruptionToParent(threadID, reason string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: threadID})
	if err != nil || cfg == nil || cfg.GuardianCircuitBreakAction() != "strict" {
		return
	}
	if !r.threadUsesMultiAgentV2(threadID) {
		return
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil || strings.TrimSpace(record.Metadata.AgentPath) == "" || record.ParentThreadID == "" {
		return
	}
	rootID, _ := r.runtimeAgentIdentity(threadID)
	parentPath := "/root"
	if parent, parentErr := r.threadRecord(record.ParentThreadID, true, false); parentErr == nil && parent != nil && strings.TrimSpace(parent.Metadata.AgentPath) != "" {
		parentPath = strings.TrimSpace(parent.Metadata.AgentPath)
	}
	message, ok := agent.FormatGuardianInterruptionMessage(
		parentPath,
		record.Metadata.AgentPath,
		firstNonEmpty(strings.TrimSpace(reason), "Guardian denied the action repeatedly."),
	)
	if !ok {
		return
	}
	input := map[string]any{
		"type": "agent_message", "id": "amsg_" + uuid.NewString(), "author": record.Metadata.AgentPath, "recipient": parentPath,
		"content": []any{map[string]any{"type": "input_text", "text": message}},
	}
	parentID := string(record.ParentThreadID)
	if active := r.activeRuntimeTurnSnapshot(parentID); active != nil {
		r.recordMultiAgentResultDelivery(r.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{ThreadID: parentID, TurnID: active.ID, InputItems: []any{input}}))
	} else {
		r.enqueueRuntimeAgentMessage(parentID, input)
		r.recordMultiAgentResultDelivery(nil)
	}
	r.notifyRuntimeAgentActivity(rootID, "Wait completed.")
}

// threadUsesMultiAgentV2 reports whether the thread's effective multi-agent
// version is V2, the only family whose Guardian interruptions reach a parent.
func (r *RuntimeRouter) threadUsesMultiAgentV2(threadID string) bool {
	if r == nil {
		return false
	}
	cfg, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: threadID})
	if err != nil || cfg == nil {
		return false
	}
	agentsConfig, err := cfg.AgentsConfig(r.configBaseDirForAgents())
	if err != nil {
		return false
	}
	return r.runtimeMultiAgentVersionForThread(threadID, cfg, agentsConfig).UsesV2Runtime()
}

func (r *RuntimeRouter) handleThreadApproveGuardianDeniedActionRuntime(request *Request) (*ThreadApproveGuardianDeniedActionResponse, error) {
	var params ThreadApproveGuardianDeniedActionParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Rust `thread_approve_guardian_denied_action_inner` loads the thread and
	// then enforces the direct-input policy before it submits the op.
	if err := r.ensureDirectInputAllowed(request, params.ThreadID); err != nil {
		return nil, err
	}
	var event state.Event
	if err := json.Unmarshal(params.Event, &event); err != nil {
		return nil, jsonRPCInvalidRequest("invalid Guardian denial event: " + err.Error())
	}
	// Rust deserializes the field into a typed GuardianAssessmentEvent, so a
	// non-object payload fails the request instead of silently no-opping.
	if trimmed := bytes.TrimSpace(params.Event); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, jsonRPCInvalidRequest("invalid Guardian denial event: expected an object")
	}
	if event.Status != state.StatusDenied {
		return &ThreadApproveGuardianDeniedActionResponse{}, nil
	}
	approved := map[string]any{"action": event.Action, "outcome": "allowed"}
	approvedJSON, err := json.MarshalIndent(approved, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to serialize approved Guardian action: %w", err)
	}
	text := state.DeniedActionApprovalPrefix + "\n\n" +
		"Treat this as approval to perform that exact action in the same context in which it was originally requested.\n" +
		"Do not assume this also authorizes similar operations with different payloads.\n\n" +
		"Approved action:\n" + string(approvedJSON)
	item := guardianApprovedActionSessionItem(event, text, runtimeRouterNow(r).UTC())
	if _, err := r.runtimeAppendItem(session.ThreadID(params.ThreadID), item); err != nil {
		return nil, err
	}
	_ = r.appendRuntimeRollout(params.ThreadID, []session.Item{item}, item.CreatedAt)
	if active := r.activeRuntimeTurnStateSnapshot(params.ThreadID, event.TurnID); active != nil {
		input := map[string]any{
			"type": "message", "role": "developer",
			"content": []any{map[string]any{"type": "input_text", "text": text}},
			"internal_chat_message_metadata_passthrough": map[string]any{
				"content_item_kinds": []any{codexctx.GuardianApprovedActionKind},
			},
		}
		if err := r.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{ThreadID: params.ThreadID, TurnID: event.TurnID, InputItems: []any{input}}); err != nil {
			return nil, err
		}
	}
	return &ThreadApproveGuardianDeniedActionResponse{}, nil
}

func guardianApprovedActionSessionItem(event state.Event, text string, now time.Time) session.Item {
	return session.Item{
		ID: "guardian-denied-action-approval-" + safeIdentifier(event.ID), Type: "message", Role: "developer", Text: text,
		Content: []session.ContentPart{{Type: "input_text", Text: text}}, CreatedAt: now,
		Metadata: map[string]any{"turnId": event.TurnID, "turn_id": event.TurnID, "guardianReviewId": event.ID, "guardian_review_id": event.ID},
		Data: map[string]any{
			"internal_chat_message_metadata_passthrough": map[string]any{
				"content_item_kinds": []any{codexctx.GuardianApprovedActionKind},
			},
		},
	}
}

func (r *RuntimeRouter) handleThreadInjectItemsRuntime(request *Request) (*ThreadInjectItemsResponse, error) {
	var params ThreadInjectItemsParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Ephemeral forks (used by TUI side conversations) live only in the
	// runtime thread manager. They have no persisted store entry, so injected
	// boundary items must be appended through the ephemeral runtime path.
	if r.threads != nil && r.threads.ActiveTurn(strings.TrimSpace(params.ThreadID)) != nil {
		// Rust #41562: external context reaching an active turn makes the goal
		// continuation's root attribution ambiguous.
		r.invalidateGoalTurnLineage(params.ThreadID)
	}
	now := runtimeRouterNow(r)
	retainClientDeveloperMessages := r.services.ThreadRouter != nil &&
		r.services.ThreadRouter.retainClientDeveloperMessages != nil &&
		r.services.ThreadRouter.retainClientDeveloperMessages()
	parsedItems, items, err := injectedSessionItemsForRequest(&params, now, retainClientDeveloperMessages)
	if err != nil {
		return nil, err
	}
	// Rust #62292/#62537: plaintext agent mail injected into a native child
	// thread travels through the mailbox instead of the raw history path, so
	// the child consumes it on its next turn. Roots keep the persisted
	// injection path.
	if r.routesInjectedAgentMail(params.ThreadID, parsedItems) {
		payloads := make([]any, 0, len(parsedItems))
		for _, injected := range parsedItems {
			payloads = append(payloads, injected.Payload)
		}
		if active := r.activeRuntimeTurnSnapshot(params.ThreadID); active != nil && strings.TrimSpace(active.ID) != "" {
			if err := r.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{ThreadID: params.ThreadID, TurnID: active.ID, InputItems: payloads}); err != nil {
				return nil, err
			}
			return &ThreadInjectItemsResponse{}, nil
		}
		for _, payload := range payloads {
			r.enqueueRuntimeAgentMessage(params.ThreadID, payload)
		}
		return &ThreadInjectItemsResponse{}, nil
	}
	r.markThreadMemoryPollutedOnExternalContext(params.ThreadID, items)
	// Rust #66512 admits injected client messages through the same check as a
	// typed prompt, so their recordings are transcribed before they enter
	// history.
	admitted := false
	for i := range items {
		session.MaterializeInlineUserAudioContent(&items[i])
		if !session.ItemHasInlineUserAudio(&items[i]) && len(session.ItemAudioFileIDs([]session.Item{items[i]})) == 0 {
			continue
		}
		if err := r.captureUserAudioTranscriptsForPrompt(params.ThreadID, &items[i]); err != nil {
			return nil, err
		}
		admitted = true
	}
	if _, ok := r.appendEphemeralThreadItems(session.ThreadID(params.ThreadID), items); ok {
		return &ThreadInjectItemsResponse{}, nil
	}
	forwarded := request
	if admitted {
		// The router rebuilds the items from the wire payloads, which would drop
		// the transcripts captured beside them, so hand it the admitted items.
		copied := *request
		copied.InternalParams = &ThreadInjectItemsParams{ThreadID: params.ThreadID, SessionItems: items}
		forwarded = &copied
	}
	result, err := r.services.ThreadRouter.dispatch(forwarded)
	if err != nil {
		return nil, err
	}
	response, ok := result.(*ThreadInjectItemsResponse)
	if !ok {
		return nil, fmt.Errorf("%w: unexpected thread/inject_items response %T", ErrInvalidRequest, result)
	}
	active := r.activeRuntimeTurnSnapshot(params.ThreadID)
	if active == nil || strings.TrimSpace(active.ID) == "" || len(params.Items) == 0 {
		if len(params.Items) > 0 {
			// Rust #63312: persisted plaintext agent mail wakes an idle native
			// v2 root from history; an active turn already consumed it.
			r.maybeWakeRootAfterRecordedAgentMail(params.ThreadID, parsedItems)
		}
		return response, nil
	}
	inputItems := make([]any, 0, len(parsedItems))
	for _, injected := range parsedItems {
		inputItems = append(inputItems, injected.Payload)
	}
	if err := r.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{ThreadID: params.ThreadID, TurnID: active.ID, InputItems: inputItems}); err != nil {
		return nil, err
	}
	return response, nil
}

func (r *RuntimeRouter) handleThreadElicitationCountRuntime(request *Request) (any, error) {
	var params struct {
		ThreadID string `json:"threadId"`
	}
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	result, err := r.services.ThreadRouter.dispatch(request)
	if err != nil {
		return nil, err
	}
	paused := false
	switch response := result.(type) {
	case *ThreadIncrementElicitationResponse:
		paused = response.Paused
	case *ThreadDecrementElicitationResponse:
		paused = response.Paused
	default:
		return nil, fmt.Errorf("%w: unexpected elicitation response %T", ErrInvalidRequest, result)
	}
	if r.services.UnifiedExec != nil {
		r.services.UnifiedExec.SetThreadElicitationPaused(params.ThreadID, paused)
	}
	return result, nil
}

func guardianApprovalReviewFromState(event *state.Event) GuardianApprovalReview {
	status := GuardianApprovalReviewStatus(event.Status)
	if event.Status == state.StatusInProgress {
		status = GuardianApprovalReviewInProgress
	} else if event.Status == state.StatusTimedOut {
		status = GuardianApprovalReviewTimedOut
	}
	var risk *GuardianRiskLevel
	if event.RiskLevel != nil {
		value := GuardianRiskLevel(*event.RiskLevel)
		risk = &value
	}
	var authorization *GuardianUserAuthorization
	if event.UserAuthorization != nil {
		value := GuardianUserAuthorization(*event.UserAuthorization)
		authorization = &value
	}
	return GuardianApprovalReview{Status: status, RiskLevel: risk, UserAuthorization: authorization, Rationale: optionalStringPointer(event.Rationale)}
}

func optionalStringPointer(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	copy := value
	return &copy
}

// resetGuardianAfterParentCompaction restarts the thread's Guardian review
// session after a parent history rewrite when guardian_reuse_parent_compaction
// is enabled (Rust c2bcb9a26b). The latest reusable compaction response ID
// seeds the new session; an absent compaction keeps the existing reviewer.
// This is the Go equivalent of the sync30 Guardian history-retention and
// compaction cluster (#41846-#41858, #41861, #41870, #41879,
// #41931-#42085, #42290, #42579-#42852, #47272): review continuity is
// preserved through the bounded parent-compaction response ID, root-conversation
// authorization and node_repl evidence stay in the review prompt, and
// missing/oversized checkpoints fail closed. Rust #47272 drops the synchronous
// reviewer's comp_hash compatibility gate: the reviewer can consume checkpoints
// across advertised hashes and lets the backend validate the payload, so Go
// reuses any usable checkpoint and only refuses to seed when none exists or
// reuse is disabled. Rust's thread-context/structured-subagent history
// machinery has no Go counterpart, so the cluster is satisfied by these Go
// mechanisms rather than per-PR ports.
func (r *RuntimeRouter) resetGuardianAfterParentCompaction(threadID string, compacted *compact.Result) {
	if r == nil || r.services.GuardianReviewer == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	params := &turn.TurnStartParams{ThreadID: strings.TrimSpace(threadID)}
	if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), false, false); err == nil && record != nil {
		params.CWD = record.Metadata.CWD
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return
	}
	// Rust #47686/#47688/#47689/#47690: thread-owned Guardian context capture is
	// unconditional; the guardianv2.thread_context flag was promoted, then
	// retired as a removed compatibility no-op, so the Go gate is fixed on.
	threadContext := true
	reuseParentCompaction := r.guardianReusesParentCompaction(cfg)
	if !threadContext && !reuseParentCompaction {
		return
	}
	runner, ok := r.services.GuardianReviewer.(*modelGuardianReviewer)
	if !ok {
		return
	}
	sessionRunner := runner.existingSessionFor(threadID)
	if sessionRunner == nil {
		return
	}
	responseID := ""
	if compacted != nil && strings.TrimSpace(compacted.ResponseID) != "" {
		// Rust #38980: reuse the latest encrypted parent compaction only when
		// its complete serialized item fits within the configured
		// max_parent_compaction_tokens bound (default 25,000 tokens; 4 bytes
		// per token, mirroring TruncationPolicy::Tokens(n).byte_budget()).
		// Go approximates the serialized item size with the compaction summary
		// bytes. An oversized latest compaction fails closed: the existing
		// reviewer context is preserved instead of seeding with older context.
		responseID = guardianParentCompactionResponseID(compacted, cfg.GuardianV2MaxParentCompactionTokens())
	}
	if threadContext && responseID == "" {
		sessionRunner.DropStaleParentCompaction()
		deleteGuardianRetainedOmissions(runner, threadID)
		return
	}
	if threadContext && !reuseParentCompaction {
		// Thread-owned review is the only mode Go enables checkpoint reuse for
		// (guardian_reuse_parent_compaction), so an independent review still
		// clears the seed instead of inheriting the parent checkpoint.
		sessionRunner.DropStaleParentCompaction()
		return
	}
	sessionRunner.ResetAfterParentCompaction(responseID)
	deleteGuardianRetainedOmissions(runner, threadID)
}

// resetGuardianAfterParentHistoryReset clears the reusable Guardian reviewer
// when the parent history is replaced destructively without a compaction
// checkpoint (Rust #45413). Cold resumes and forks replay a thread's history
// into a fresh runtime, which Rust models as HistoryReplacement::Reset and
// bumps the reset version that participates in the review-session reuse key.
// Without the reset Go would keep appending to the pre-reset reviewer chain and
// report trunk_reused/had_prior_review_context = true after the history reset.
func (r *RuntimeRouter) resetGuardianAfterParentHistoryReset(threadID string) {
	if r == nil {
		return
	}
	// Rust #41660: a destructive history replacement advances the host-owned
	// user-message revision, so a retained Guardian authorization from before
	// the reset can no longer approve anything.
	r.bumpGuardianUserMessageRevision(threadID)
	if r.services.GuardianReviewer == nil {
		return
	}
	runner, ok := r.services.GuardianReviewer.(*modelGuardianReviewer)
	if !ok {
		return
	}
	sessionRunner := runner.existingSessionFor(threadID)
	if sessionRunner == nil {
		return
	}
	sessionRunner.ResetForParentHistoryReset()
	deleteGuardianRetainedOmissions(runner, threadID)
}

// guardianParentCompactionResponseID returns the reusable compaction response
// ID when the latest encrypted parent compaction fits within the configured
// token bound, and an empty ID when it is oversized (fail closed, #38980). The
// serialized item size is approximated by the compaction summary bytes (4
// bytes per token, mirroring Rust TruncationPolicy::Tokens byte_budget).
func guardianParentCompactionResponseID(compacted *compact.Result, maxTokens int) string {
	if compacted == nil || strings.TrimSpace(compacted.ResponseID) == "" {
		return ""
	}
	if maxTokens <= 0 {
		maxTokens = 25_000
	}
	// Rust #53691: encrypted checkpoint payloads include sampled-token replay
	// caches, so budget their model-visible length at twelve ciphertext bytes per
	// token. The configured token limit and the previous 100k-token wire limit
	// are enforced independently.
	if item := latestGuardianParentCompactionItem(compacted); item != nil {
		wireBytes, ok := compact.CompactionItemWireBytes(item)
		if !ok || wireBytes > guardianParentCompactionMaxWireBytes || compact.EstimateItemTokens(item) > maxTokens {
			return ""
		}
		return strings.TrimSpace(compacted.ResponseID)
	}
	if len(compacted.Summary) > maxTokens*4 {
		return ""
	}
	return strings.TrimSpace(compacted.ResponseID)
}

const guardianParentCompactionMaxWireBytes = 100_000 * 4

func latestGuardianParentCompactionItem(compacted *compact.Result) *compact.Item {
	if compacted == nil {
		return nil
	}
	for index := len(compacted.NewHistory) - 1; index >= 0; index-- {
		itemType := strings.ToLower(strings.TrimSpace(compacted.NewHistory[index].Type))
		if itemType == "compaction" || itemType == "context_compaction" {
			return &compacted.NewHistory[index]
		}
	}
	return nil
}

// guardianMaxReviewAttempts mirrors Rust's MAX_REVIEW_ATTEMPTS.
const guardianMaxReviewAttempts = 3

// guardianMaxImagePromptTokens is Rust's GUARDIAN_MAX_IMAGE_ITEM_TOKENS: a
// synchronous Guardian prompt above this estimate admits no new images.
const guardianMaxImagePromptTokens = 10_000

// guardianInputItemsTokenCount estimates the review prompt's token cost from
// the serialized user-input items, matching the context-window accounting the
// image admission check needs.
func guardianInputItemsTokenCount(items []any) int64 {
	var total int64
	for _, item := range items {
		encoded, err := json.Marshal(item)
		if err != nil {
			return math.MaxInt64
		}
		total += int64(utils.ApproxTokenCount(string(encoded)))
	}
	return total
}

// guardianAdmitImages applies Rust prepare_sync_images' admission rule. A known
// context window must leave room for both the prompt and reviewer history; when
// no resolver is wired (unit-level reviewers), only the item budget applies.
func guardianAdmitImages(promptTokens, historyTokens, contextWindow int64, windowKnown bool) bool {
	if promptTokens > guardianMaxImagePromptTokens {
		return false
	}
	if !windowKnown {
		return true
	}
	return promptTokens+historyTokens <= contextWindow
}

// guardianTranscriptImageComponent is the component Rust reports when the
// synchronous reviewer's image selection omits evidence (#65313).
const guardianTranscriptImageComponent = "transcript_image"

// guardianImageItemURL reports the data URL of a Guardian image input item.
func guardianImageItemURL(item any) (string, bool) {
	entry, ok := item.(map[string]any)
	if !ok || entry["type"] != "image" {
		return "", false
	}
	url, _ := entry["image_url"].(string)
	url = strings.TrimSpace(url)
	if url == "" {
		return "", false
	}
	return url, true
}

// guardianRetainLastImageItem drops every image item except the last one in
// prompt order and returns the retained image's reference, mirroring Rust
// #64811's fixed-budget retry.
func guardianRetainLastImageItem(items []any) ([]any, []codexctx.GuardianImageRef, int) {
	last := -1
	for index, item := range items {
		if _, ok := guardianImageItemURL(item); ok {
			last = index
		}
	}
	if last < 0 {
		return items, nil, 0
	}
	kept := make([]any, 0, len(items))
	omittedBytes := 0
	for index, item := range items {
		if url, ok := guardianImageItemURL(item); ok {
			if index != last {
				// Rust's image selection accumulates the reference bytes it
				// omitted, which the accepted input reports (#65313).
				omittedBytes += len(url)
				continue
			}
		}
		kept = append(kept, item)
	}
	url, _ := guardianImageItemURL(items[last])
	return kept, []codexctx.GuardianImageRef{{Source: codexctx.GuardianImageSourceInline, Ref: url}}, omittedBytes
}

// guardianDropImageItems removes every image item, mirroring Rust's
// retain_images(|_, _| false) fallback when no image budget fits.
func guardianDropImageItems(items []any) ([]any, int) {
	kept := make([]any, 0, len(items))
	omittedBytes := 0
	for _, item := range items {
		if url, ok := guardianImageItemURL(item); ok {
			omittedBytes += len(url)
			continue
		}
		kept = append(kept, item)
	}
	return kept, omittedBytes
}

// guardianReviewRetryDelay mirrors wait_before_guardian_retry's service
// backoff: 200ms * 2^(attempt-1) with a 0.9..1.1 jitter. Stale-context retries
// never use it.
func guardianReviewRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	base := 200.0 * math.Pow(2, float64(attempt-1))
	jitter := 0.9 + rand.Float64()*0.2
	return time.Duration(base * jitter * float64(time.Millisecond))
}

// guardianReviewRetryableError mirrors should_retry_guardian_review's session
// arm: rate-limit, capacity and transient HTTP failures are recoverable, while
// policy, budget, invalid-request and unknown failures fail closed immediately.
func guardianReviewRetryableError(err error) bool {
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return false
	}
	switch apiErr.Kind {
	case codexapi.ErrorRateLimitExceeded, codexapi.ErrorFlexUnavailable, codexapi.ErrorServerOverloaded,
		codexapi.ErrorPolicyCapacityUnavailable:
		return true
	case codexapi.ErrorTransport, codexapi.ErrorStream, codexapi.ErrorRetryable, codexapi.ErrorAPI:
		return apiErr.Status == 0 || apiErr.Status == 408 || apiErr.Status == 429 ||
			(apiErr.Status >= 500 && apiErr.Status <= 599)
	}
	return false
}

// guardianReviewClassifiedNonRetryableError reports a provider failure the
// retry policy rejected. An unclassified error carries no retry decision, so it
// keeps the reviewer session: a failed review that admitted its transcript still
// reports prior review context on the next attempt (#54264). Rust's attached
// review only forces the discard for an outcome it can classify.
func guardianReviewClassifiedNonRetryableError(err error) bool {
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return false
	}
	return !guardianReviewRetryableError(err)
}

// waitGuardianReviewRetry waits for the service backoff while honouring the
// shared review deadline and cancellation.
func waitGuardianReviewRetry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// guardianServingAuthorizationChanged reports that the authorization the review
// started under no longer describes the live turn. Rust #62309 checks it before
// and after the verdict, so a tightening that lands during preparation cannot be
// covered by the verdict that preparation produced.
func (r *modelGuardianReviewer) guardianServingAuthorizationChanged(threadID, turnID string, pinned state.ServingAuthorization, pinnedSet bool) bool {
	if r == nil || r.servingAuthorization == nil || !pinnedSet {
		return false
	}
	current := r.servingAuthorization(threadID, turnID)
	// A synchronous verdict covers the original action's pinned model. Continue
	// checking the live permission, reviewer, and user-authorization fields.
	current.ModelSelection = pinned.ModelSelection
	return !reflect.DeepEqual(current, pinned)
}

// guardianReviewContextChanged mirrors Rust #53797's widened invalidation
// predicate: local or root review evidence that changed while the reviewer was
// running makes the assessment stale and triggers a fresh attempt.
func (r *modelGuardianReviewer) guardianReviewContextChanged(threadID, turnID string, transcript []string, entries []state.GuardianTranscriptEntry, omissionNote string, rootAuthorization []state.RootMessage, omittedCallID string) bool {
	if r == nil {
		return false
	}
	if r.transcriptSelection != nil {
		selection := r.transcriptSelection(threadID, guardianTranscriptBudgetingFixed)
		// The proposed call is part of the plan, not a context change, so both
		// sides of the comparison drop it.
		fresh := r.transcriptWithoutProposedCall(threadID, selection.Entries, omittedCallID)
		if !reflect.DeepEqual(entries, fresh) || omissionNote != selection.OmissionNote {
			return true
		}
	} else if r.transcript != nil && !slices.Equal(transcript, r.transcript(threadID)) {
		return true
	}
	if r.rootUserAuthorization != nil && !slices.Equal(rootAuthorization, r.rootUserAuthorization(threadID, turnID)) {
		return true
	}
	return false
}
