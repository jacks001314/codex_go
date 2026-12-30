package compact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"codex_go/audioutil"
	contextfrag "codex_go/context"
	"codex_go/eventmap"
	"codex_go/features"
	"codex_go/protocol"
	"codex_go/retainedctx"
	"codex_go/utils"
)

const (
	// Mirrors Rust codex_prompts::templates::compact::summary_prefix.md so the
	// persisted compaction summary message matches the Rust rollout contract.
	SummaryPrefix = "Another language model started to solve this problem and produced a summary of its thinking process. You also have access to the state of the tools that were used by that language model. Use this to build on the work that has already been done and avoid duplicating work. Here is the summary produced by the other language model, use the information in this summary to assist with your own analysis:"

	// SummarizationPrompt mirrors Rust codex_prompts::SUMMARIZATION_PROMPT
	// (codex-rs/prompts/templates/compact/prompt.md): the built-in compaction
	// prompt used when no `compact_prompt` is configured.
	SummarizationPrompt = `You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.

Include:
- Current progress and key decisions made
- Important context, constraints, or user preferences
- What remains to be done (clear next steps)
- Any critical data, examples, or references needed to continue

Be concise, structured, and focused on helping the next LLM seamlessly continue the work.`

	TriggerAuto   Trigger = "auto"
	TriggerManual Trigger = "manual"

	ReasonContextWindowExceeded Reason = "contextWindowExceeded"
	ReasonTokenLimit            Reason = "tokenLimit"
	ReasonModelSwitch           Reason = "modelSwitch"
	// ReasonCompHashChanged is the pre-turn compaction triggered when the
	// model's compaction compatibility hash changed (Rust
	// CompactionReason::CompHashChanged, #46324).
	ReasonCompHashChanged Reason = "compHashChanged"
	ReasonUserRequested   Reason = "userRequested"

	PhasePreTurn Phase = "preTurn"
	PhaseMidTurn Phase = "midTurn"
	// PhasePostTurn is the opt-in compaction that runs after a turn's final
	// response (#46541).
	PhasePostTurn       Phase = "postTurn"
	PhaseStandaloneTurn Phase = "standaloneTurn"

	StatusSkipped     Status = "skipped"
	StatusNeeded      Status = "needed"
	StatusCompleted   Status = "completed"
	StatusInterrupted Status = "interrupted"
	StatusFailed      Status = "failed"

	SourceLocal  Source = "local"
	SourceRemote Source = "remote"
	// SourceLocalModel marks a local model-generated compaction summary.
	SourceLocalModel Source = "local_model"

	RemoteRetainedMessageTokenBudget = 64_000
	MaxRetainedAgentMessageTokens    = 10_000
	// CompactionUserMessageBudget mirrors Rust's COMPACT_USER_MESSAGE_MAX_TOKENS:
	// the shared budget for the user messages a local compaction keeps.
	CompactionUserMessageBudget = 20_000
)

// RetainClientToolOutputsKey and RetainClientDeveloperMessagesKey are the
// registered feature keys the compaction pipeline resolves through
// features.Enabled, mirroring Rust `Feature::RetainClientToolOutputs` and
// `Feature::RetainClientDeveloperMessages` (codex-rs/features/src/lib.rs).
const (
	RetainClientToolOutputsKey       = "retain_client_tool_outputs"
	RetainClientDeveloperMessagesKey = "retain_client_developer_messages"
	// CompactionImageBudgetKey is the opt-in feature that charges retained
	// images against the remote-compaction message budget (Rust #40280).
	CompactionImageBudgetKey = "compaction_image_budget"
)

var ErrInvalidCompaction = errors.New("invalid compaction")

type Trigger string

type Reason string

type Phase string

type Status string

type Source string

type Scope string

// RemoteCompactionProtocol is the provider-selected compaction protocol.
type RemoteCompactionProtocol string

const (
	RemoteCompactionUnsupported RemoteCompactionProtocol = "unsupported"
	RemoteCompactionV2          RemoteCompactionProtocol = "v2"
)

// RemoteV2HistoryOptions mirrors Rust build_v2_compacted_history inputs. The
// zero value keeps the legacy helper behavior; callers should pass the turn's
// feature settings and measured audio durations so retention policy matches
// Rust.
type RemoteV2HistoryOptions struct {
	InitialContext                []Item
	InjectBeforeLastUser          bool
	FeatureSettings               map[string]bool
	RetainClientDeveloperMessages bool
	RetainClientToolOutputs       bool
	FileAudioDurations            FileAudioDurations
	// ActiveContextIDs lists the live additional-context response-item IDs.
	// Rust ActiveInputContext retains those items whole and outside the shared
	// message budget, so a budgeted compaction cannot drop active client
	// context. Empty keeps the legacy helper behavior.
	ActiveContextIDs []string
}

const (
	ScopeTotal           Scope = "total"
	ScopeBodyAfterPrefix Scope = "bodyAfterPrefix"
)

type Policy struct {
	Enabled              bool
	TokenLimit           int
	WindowTokens         int
	PrefillTokens        int
	Scope                Scope
	MinMessages          int
	FallbackBufferTokens int
}

type TokenStatus struct {
	ActiveContextTokens       int
	AutoCompactScopeTokens    int
	AutoCompactScopeLimit     int
	TokensUntilCompaction     *int
	BaseWindowTokensRemaining *int
	ShouldCompact             bool
	Reason                    Reason
	NewContextWindowRequired  bool
}

func Evaluate(policy Policy, activeContextTokens int) TokenStatus {
	if policy.Scope == "" {
		policy.Scope = ScopeTotal
	}
	status := TokenStatus{ActiveContextTokens: activeContextTokens}
	if !policy.Enabled {
		status.TokensUntilCompaction = nil
		return status
	}
	limit := policy.TokenLimit
	scopeTokens := activeContextTokens
	if policy.Scope == ScopeBodyAfterPrefix {
		scopeTokens = activeContextTokens - policy.PrefillTokens
		if scopeTokens < 0 {
			scopeTokens = 0
		}
		if limit == 0 {
			limit = policy.WindowTokens
		}
	} else if limit == 0 {
		limit = policy.WindowTokens
	}
	status.AutoCompactScopeTokens = scopeTokens
	status.AutoCompactScopeLimit = limit
	if limit <= 0 {
		status.TokensUntilCompaction = nil
		return status
	}
	// Mirrors Rust Session::context_window_token_status: the base window
	// remaining is the minimum of the auto-compact scope remaining and the
	// full context window remaining, whichever is tighter. Callers use it for
	// the token-budget reminder and auto-compact fallback prompt.
	baseRemaining := max(0, limit-scopeTokens)
	if policy.WindowTokens > 0 {
		baseRemaining = min(baseRemaining, max(0, policy.WindowTokens-activeContextTokens))
	}
	status.BaseWindowTokensRemaining = &baseRemaining
	bufferedLimit := limit + max(0, policy.FallbackBufferTokens)
	remaining := bufferedLimit - scopeTokens
	status.TokensUntilCompaction = &remaining
	if scopeTokens >= bufferedLimit {
		status.ShouldCompact = true
		status.Reason = ReasonTokenLimit
	}
	if policy.WindowTokens > 0 && activeContextTokens >= policy.WindowTokens {
		status.ShouldCompact = true
		status.Reason = ReasonContextWindowExceeded
		status.NewContextWindowRequired = true
	}
	return status
}

type Item struct {
	ID        string
	Type      string
	Role      string
	Name      string
	Namespace string
	CallID    string
	Text      string
	Kind      string
	TurnID    string
	Content   []ContentPart
	Data      map[string]any
	Raw       json.RawMessage
	Created   time.Time
	// HistorySequence is the thread-local append identity restored from harness
	// metadata. SampledThroughSequence is the input prefix acknowledged by a
	// completed regular inference request (Rust #59404).
	HistorySequence        uint64
	SampledThroughSequence uint64
}

// CompactionPrefix identifies the history snapshot a speculative compaction
// will replace. Later items survive when the candidate is installed.
type CompactionPrefix struct {
	// Generation is the HistoryVersion captured with the request.
	Generation          uint64
	Len                 int
	AuthOwnerGeneration *uint64
}

type ContentPart struct {
	Type     string
	Text     string
	ImageURL string
	// FileID marks an uploaded-file image reference instead of an inline URL
	// (Rust ImageReference::File, #46072).
	FileID   string
	AudioURL string
	Detail   *string
}

type Request struct {
	ThreadID         string
	TurnID           string
	Trigger          Trigger
	Reason           Reason
	Phase            Phase
	Prompt           string
	History          []Item
	StartedAt        time.Time
	WindowNumber     uint64
	WindowIDs        WindowIDs
	MaxHistoryTokens int
	// HistoryStartSequence is the append identity at the start of the turn
	// that issued this compaction. Audio retry trimming uses it to distinguish
	// current-turn required input from older evictable history (Rust
	// turn_context.history_sequence_at_start).
	HistoryStartSequence uint64
	// RemoteProtocol carries the selected provider protocol when known. It is
	// used for request metadata and runner selection, never persisted in history.
	RemoteProtocol RemoteCompactionProtocol
}

func (r *Request) Validate() error {
	if r == nil {
		return fmt.Errorf("%w: request is nil", ErrInvalidCompaction)
	}
	if strings.TrimSpace(r.ThreadID) == "" {
		return fmt.Errorf("%w: thread id is required", ErrInvalidCompaction)
	}
	if r.Trigger == "" {
		return fmt.Errorf("%w: trigger is required", ErrInvalidCompaction)
	}
	if r.Reason == "" {
		return fmt.Errorf("%w: reason is required", ErrInvalidCompaction)
	}
	if r.Phase == "" {
		return fmt.Errorf("%w: phase is required", ErrInvalidCompaction)
	}
	return nil
}

type RateLimitWindow struct {
	UsedPercent        float64
	WindowDurationMins *int64
	ResetsAt           *int64
}

type RateLimitSnapshot struct {
	LimitID              string
	LimitName            string
	NormalModelSlug      string
	Primary              *RateLimitWindow
	Secondary            *RateLimitWindow
	HasCredits           bool
	CreditsUnlimited     bool
	CreditsBalance       *string
	HasCreditsSnapshot   bool
	IndividualLimit      *SpendControlSnapshot
	SpendControlReached  *bool
	PlanType             string
	RateLimitReachedType string
}

type SpendControlSnapshot struct {
	Unit             string
	Limit            string
	Used             string
	RemainingPercent int32
	ResetsAt         int64
}

type ResponseItem struct {
	ID        string
	Type      string
	Text      string
	Role      string
	CallID    string
	Name      string
	Arguments string
	Input     string
	Data      map[string]any
	Raw       json.RawMessage
}

type Result struct {
	Status      Status
	Request     Request
	Summary     string
	NewHistory  []Item
	CompletedAt time.Time
	Error       string
	Source      Source
	ResponseID  string
	Model       string
	ProviderID  string
	// CompactionModelHash records the producing model's comp_hash for strict
	// Guardian checkpoint compatibility (Rust #42852).
	CompactionModelHash string
	Usage               *Usage
	RateLimits          []RateLimitSnapshot
	ResponseItems       []ResponseItem
}

type Usage struct {
	InputTokens           int64
	CachedInputTokens     int64
	CacheWriteInputTokens int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	TotalTokens           int64
}

func (r *Result) Succeeded() bool {
	return r != nil && r.Status == StatusCompleted
}

func BuildRequest(threadID string, turnID string, trigger Trigger, reason Reason, phase Phase, prompt string, history []Item, window *Window) (*Request, error) {
	if prompt == "" {
		prompt = "Summarize the conversation so far, preserving user intent, decisions, file changes, commands, and unresolved work."
	}
	var windowNumber uint64
	var windowIDs WindowIDs
	if window != nil {
		windowNumber = window.Number()
		windowIDs = window.IDs()
	}
	request := &Request{
		ThreadID:     threadID,
		TurnID:       turnID,
		Trigger:      trigger,
		Reason:       reason,
		Phase:        phase,
		Prompt:       prompt,
		History:      cloneItems(history),
		StartedAt:    time.Now().UTC(),
		WindowNumber: windowNumber,
		WindowIDs:    windowIDs,
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	return request, nil
}

func BuildCompactedHistory(prefix []Item, userMessages []Item, summary string) []Item {
	history := make([]Item, 0, len(prefix)+len(userMessages)+1)
	history = append(history, cloneItems(prefix)...)
	history = append(history, cloneItems(userMessages)...)
	history = append(history, compactionSummaryItem(summary))
	return history
}

// RefreshRetainedHistorySequences makes retained items that still carry a
// stale pre-compaction identity distinguishable from future deliveries. Rust
// records the replacement as new items from the live sampling checkpoint; a
// retained item that keeps its old history_sequence below the checkpoint is
// mistaken for unsampled mail and re-added on the next compaction.
func RefreshRetainedHistorySequences(items []Item) []Item {
	out := cloneItems(items)
	maxSequence := uint64(0)
	for i := range out {
		maxSequence = max(maxSequence, out[i].HistorySequence, out[i].SampledThroughSequence)
	}
	// Current live checkpoints are at or above this retained set; items at the
	// same or later identity must never be treated as pending again.
	if maxSequence == 0 {
		return out
	}
	for i := range out {
		if isStructuredAgentMessage(&out[i]) && out[i].HistorySequence > 0 {
			// Only structured agent mail needs its sequence preserved. Regular
			// assistant responses are normalized to agent_message by Go.
			continue
		}
		out[i].HistorySequence = 0
		out[i].SampledThroughSequence = maxSequence
	}
	return out
}

func compactionSummaryItem(summary string) Item {
	return Item{
		ID:   "compaction-summary",
		Type: "message",
		Role: "user",
		Kind: "compaction_summary",
		Text: strings.TrimSpace(SummaryPrefix + "\n" + summary),
		Data: map[string]any{
			"internal_chat_message_metadata_passthrough": map[string]any{
				"content_item_kinds": []any{contextfrag.CompactionSummaryKind},
			},
		},
	}
}

// pendingMailSequence returns the first agent-message identity newer than the
// highest completed regular-inference checkpoint. Compactor output is not a
// delivery proof (Rust compact_pending_input.rs).
func pendingMailSequence(items []Item) (uint64, bool) {
	sampledThrough := uint64(0)
	for i := range items {
		sampledThrough = max(sampledThrough, items[i].SampledThroughSequence)
	}
	for i := range items {
		if isStructuredAgentMessage(&items[i]) && items[i].HistorySequence > sampledThrough {
			return items[i].HistorySequence, true
		}
	}
	return 0, false
}

func isRetainedPendingMail(item Item, first uint64) bool {
	return isStructuredAgentMessage(&item) && item.HistorySequence >= first &&
		EstimateItemTokens(&item) <= MaxRetainedAgentMessageTokens
}

func pendingAgentMessagesForCompaction(items []Item, first uint64, budget int) []Item {
	if budget <= 0 {
		return nil
	}
	remaining := budget
	selected := []Item{}
	for i := len(items) - 1; i >= 0 && remaining > 0; i-- {
		if !isRetainedPendingMail(items[i], first) {
			continue
		}
		cost := max(1, EstimateItemTokens(&items[i]))
		if cost > remaining {
			continue
		}
		selected = append(selected, items[i])
		remaining -= cost
	}
	for left, right := 0, len(selected)-1; left < right; left, right = left+1, right-1 {
		selected[left], selected[right] = selected[right], selected[left]
	}
	return selected
}

func sortByHistorySequence(items []Item) {
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].HistorySequence < items[j].HistorySequence
	})
}

func insertBeforePending(items []Item, inserted []Item, first uint64, hasPending bool) []Item {
	if len(inserted) == 0 {
		return items
	}
	position := len(items)
	if hasPending {
		for i := range items {
			if items[i].HistorySequence >= first {
				position = i
				break
			}
		}
	}
	out := make([]Item, 0, len(items)+len(inserted))
	out = append(out, items[:position]...)
	out = append(out, cloneItems(inserted)...)
	out = append(out, items[position:]...)
	return out
}

func SummarizeLocally(history []Item, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 4000
	}
	var builder strings.Builder
	for _, item := range history {
		text := ItemText(&item)
		if text == "" {
			continue
		}
		label := item.Role
		if label == "" {
			label = item.Type
		}
		if label == "" {
			label = "item"
		}
		line := label + ": " + strings.TrimSpace(text)
		if builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(line)
		if builder.Len() >= maxChars {
			break
		}
	}
	text := builder.String()
	if len(text) > maxChars {
		text = text[:maxChars]
	}
	return strings.TrimSpace(text)
}

func CompactLocally(request *Request, maxSummaryChars int, initialContext []Item, injectBeforeLastUser bool) (*Result, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	history := requestHistoryForCompaction(request)
	summary := SummarizeLocally(history, maxSummaryChars)
	pendingFirst, hasPending := pendingMailSequence(history)
	pending := []Item(nil)
	budget := CompactionUserMessageBudget
	if hasPending {
		pending = pendingAgentMessagesForCompaction(history, pendingFirst, budget)
		for i := range pending {
			budget -= max(1, EstimateItemTokens(&pending[i]))
		}
		if budget < 0 {
			budget = 0
		}
	}
	selected := selectRetainedItems(history, IsAlwaysRetained, IsAlwaysRetained, RemoteRetainedMessageTokenBudget, false, nil)
	selected = selectLocalUserMessages(history, budget, selected)
	retained := itemsFromPositions(history, selected)
	if hasPending {
		// A client may also have explicitly retained this mail. Use the final
		// compactor input for pending mail so each delivery appears once.
		filtered := retained[:0]
		for _, item := range retained {
			if !isRetainedPendingMail(item, pendingFirst) {
				filtered = append(filtered, item)
			}
		}
		retained = filtered
	}
	retained = append(retained, cloneItems(pending)...)
	if hasPending {
		sortByHistorySequence(retained)
	}
	compacted := append(retained, compactionSummaryItem(summary))
	if hasPending {
		summaryItem := compacted[len(compacted)-1]
		compacted = insertBeforePending(compacted[:len(compacted)-1], []Item{summaryItem}, pendingFirst, true)
	}
	if injectBeforeLastUser {
		compacted = InsertInitialContextBeforeLastUserOrSummary(compacted, initialContext)
	}
	return &Result{
		Status:      StatusCompleted,
		Request:     *request,
		Summary:     summary,
		NewHistory:  compacted,
		CompletedAt: time.Now().UTC(),
		Source:      SourceLocal,
	}, nil
}

type RemoteRunner interface {
	Compact(ctx context.Context, request *Request) (*Result, error)
}

type RemoteOptions struct {
	Runner RemoteRunner
	// LocalModelRunner is the model-backed local compaction path (Rust
	// run_compact_task_inner). It is deliberately separate from Runner so the
	// response-protocol remote V2 request cannot be confused with a local
	// summarization request.
	LocalModelRunner              RemoteRunner
	MaxSummaryChars               int
	InitialContext                []Item
	InjectBeforeLastUser          bool
	FallbackToLocal               bool
	RetainClientDeveloperMessages bool
	// RetainClientToolOutputs honors `retain_client_tool_outputs`, the registered
	// feature that preserves explicitly client-authored, named tool outputs
	// without a matching call across compaction (#52937). FeatureSettings, when
	// set, resolves the flag from the registry instead of this field.
	RetainClientToolOutputs bool
	// FeatureSettings is the turn's resolved feature enablement (Rust `Features`).
	// The compaction pipeline reads `retain_client_tool_outputs` and
	// `retain_client_developer_messages` from it.
	FeatureSettings map[string]bool
	// FileAudioDurations carries measured uploaded-audio durations for the
	// retained-message budget (Rust #59268). A missing entry reserves the full
	// Responses maximum.
	FileAudioDurations FileAudioDurations
}

func CompactRemotely(ctx context.Context, request *Request, options *RemoteOptions) (*Result, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if options == nil {
		options = &RemoteOptions{}
	}
	if options.Runner != nil {
		result, err := options.Runner.Compact(ctx, request)
		if err == nil && result != nil && result.Succeeded() {
			return finalizeCompactionResult(request, result, options, SourceRemote), nil
		}
		// Responses compaction V2 has no local fallback in Rust: a failed or
		// malformed V2 attempt must surface instead of being replaced by the
		// string-concatenation helper, which leaves the context over budget.
		if request.RemoteProtocol == RemoteCompactionV2 {
			if err != nil {
				return nil, err
			}
			status := StatusFailed
			if result != nil && result.Status != "" {
				status = result.Status
			}
			return nil, fmt.Errorf("%w: remote compaction did not complete (status %s)", ErrInvalidCompaction, status)
		}
		if err != nil && !options.FallbackToLocal {
			return nil, err
		}
		if result != nil && !result.Succeeded() && !options.FallbackToLocal {
			return nil, fmt.Errorf("%w: remote compaction did not complete (status %s)", ErrInvalidCompaction, result.Status)
		}
	}
	// An unsupported provider uses Rust's local compaction path: send the
	// configured summarization prompt to the model, then build local history.
	if options.LocalModelRunner != nil {
		result, err := options.LocalModelRunner.Compact(ctx, request)
		if err != nil {
			return nil, err
		}
		if result == nil || !result.Succeeded() {
			return nil, fmt.Errorf("%w: local model compaction did not complete", ErrInvalidCompaction)
		}
		return finalizeCompactionResult(request, result, options, SourceLocalModel), nil
	}
	if !options.FallbackToLocal {
		return nil, fmt.Errorf("%w: compaction runner is required", ErrInvalidCompaction)
	}
	// Pure local helper is retained for callers that explicitly opt into it.
	// Production app-server/exec paths wire LocalModelRunner instead.
	return CompactLocally(request, options.MaxSummaryChars, options.InitialContext, options.InjectBeforeLastUser)
}

func finalizeCompactionResult(request *Request, result *Result, options *RemoteOptions, defaultSource Source) *Result {
	result.Request = *request
	if result.Source == "" {
		result.Source = defaultSource
	}
	attemptHistory := requestHistoryForCompaction(request)
	switch request.RemoteProtocol {
	case RemoteCompactionV2:
		// Remote V2 has already installed the retained V2 items and the single
		// encrypted checkpoint. Re-running the legacy retained-message merge
		// over it can reorder the checkpoint and double-apply retention. Only
		// inject replacement initial context, matching Rust
		// insert_initial_context_before_last_real_user_or_summary.
		if options.InjectBeforeLastUser && len(options.InitialContext) > 0 {
			result.NewHistory = InsertInitialContextBeforeLastUserOrSummary(result.NewHistory, options.InitialContext)
		}
	case RemoteCompactionUnsupported:
		// Local model compaction follows Rust build_compacted_history_with_limit:
		// retain client/user messages under the local 20k user-message budget,
		// append the generated summary, then inject initial context. Runners
		// already produce that shape; only synthesize it for legacy test
		// runners that return a summary without history.
		if len(result.NewHistory) == 0 && strings.TrimSpace(result.Summary) != "" {
			// Legacy summary-only runners (and historical tests) expect only
			// the final user message plus the summary; the configured local
			// model runner builds its own budgeted history and sends summary.
			result.NewHistory = BuildCompactedHistory(nil, lastUserMessages(attemptHistory, 1), result.Summary)
		}
		if options.InjectBeforeLastUser && len(options.InitialContext) > 0 {
			result.NewHistory = InsertInitialContextBeforeLastUserOrSummary(result.NewHistory, options.InitialContext)
		}
	default:
		// Legacy remote-summary callers/tests explicitly omit RemoteProtocol.
		// Preserve the existing remote retained-message merge and context
		// injection semantics for that compatibility path.
		if len(result.NewHistory) == 0 && strings.TrimSpace(result.Summary) != "" {
			result.NewHistory = BuildCompactedHistory(nil, lastUserMessages(attemptHistory, 1), result.Summary)
		}
		result.NewHistory = processRemoteHistoryWithRetainedWithAudio(
			result.NewHistory,
			attemptHistory,
			options.InitialContext,
			options.InjectBeforeLastUser,
			resolveRetentionPolicy(
				options.FeatureSettings,
				options.RetainClientDeveloperMessages,
				options.RetainClientToolOutputs,
			),
			options.FileAudioDurations,
		)
	}
	if result.CompletedAt.IsZero() {
		result.CompletedAt = time.Now().UTC()
	}
	return result
}

// HasCompactionCheckpoint reports whether the replacement contains an opaque
// Responses compaction checkpoint.
func HasCompactionCheckpoint(items []Item) bool {
	for i := range items {
		switch strings.ToLower(strings.TrimSpace(items[i].Type)) {
		case "compaction":
			return true
		}
	}
	return false
}

// activeContextSet normalizes an active-context ID list into a lookup set.
// Rust ActiveInputContext matches by response-item ID, so only non-empty IDs
// participate.
func activeContextSet(ids []string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			out[trimmed] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// retainActiveContext restores active additional-context items into the
// selected position set exactly like Rust ActiveInputContext::retain: a
// selected occurrence keeps its original whole payload, and a dropped one is
// reinstated at its source position outside the soft message budget.
func retainActiveContext(items []Item, selected map[int]Item, active map[string]bool) {
	if len(active) == 0 || len(items) == 0 {
		return
	}
	if selected == nil {
		return
	}
	for index := range items {
		id := strings.TrimSpace(items[index].ID)
		if id == "" || !active[id] {
			continue
		}
		selected[index] = items[index]
	}
}

// BuildLocalCompactedHistory mirrors Rust
// build_compacted_history_with_limit followed by the pending-mail handling in
// run_compact_task_inner_impl:
//
//  1. retain explicitly pinned client items under the shared remote budget;
//  2. retain the newest user messages under the 20k user-message budget;
//  3. append the generated summary;
//  4. re-add pending mail from the final compactor input once, sort by history
//     sequence, truncate the whole replacement under the 20k budget, and insert
//     the summary before the first pending item.
//
// Keeping the pending step after building the summary matches Rust: pending
// mail participates in the local replacement through the same 20k budget as
// ordinary retained user messages.
func BuildLocalCompactedHistory(history []Item, summary string, durations FileAudioDurations) []Item {
	return BuildLocalCompactedHistoryWithOptions(history, summary, RemoteV2HistoryOptions{FileAudioDurations: durations})
}

// BuildLocalCompactedHistoryWithOptions is BuildLocalCompactedHistory with the
// turn's active additional-context IDs. It mirrors Rust
// build_compacted_history_with_limit plus the pending-mail handling in
// run_compact_task_inner_impl, including the final 20k truncation and the
// summary-before-pending-mail placement.
func BuildLocalCompactedHistoryWithOptions(history []Item, summary string, options RemoteV2HistoryOptions) []Item {
	durations := options.FileAudioDurations
	pendingFirst, hasPending := pendingMailSequence(history)
	selected := selectRetainedItems(history, func(item Item) bool {
		if IsAlwaysRetained(item) {
			return true
		}
		return shouldRetainClientItem(item, retentionPolicy{})
	}, IsAlwaysRetained, RemoteRetainedMessageTokenBudget, false, durations)
	selected = selectLocalUserMessages(history, CompactionUserMessageBudget, selected)
	retainActiveContext(history, selected, activeContextSet(options.ActiveContextIDs))
	retained := itemsFromPositions(history, selected)
	pending := []Item(nil)
	if hasPending {
		pending = pendingAgentMessagesForCompaction(history, pendingFirst, CompactionUserMessageBudget)
	}
	out := append(retained, compactionSummaryItem(summary))
	if !hasPending {
		return out
	}
	summaryItem := out[len(out)-1]
	base := out[:len(out)-1]
	filtered := base[:0]
	for _, item := range base {
		if !isRetainedPendingMail(item, pendingFirst) {
			filtered = append(filtered, item)
		}
	}
	base = append(filtered, cloneItems(pending)...)
	sortByHistorySequence(base)
	base = truncateLocalReplacement(base, CompactionUserMessageBudget, options.ActiveContextIDs, durations)
	return insertBeforePending(base, []Item{summaryItem}, pendingFirst, true)
}

// truncateLocalReplacement mirrors Rust
// compact_remote_v2::truncate_retained_messages_for_remote_compaction called
// from the local pending-mail branch: the whole pending replacement (except
// active additional-context items and explicit pins) is re-truncated under the
// same 20k user-message budget.
func truncateLocalReplacement(items []Item, maxTokens int, activeIDs []string, durations FileAudioDurations) []Item {
	active := activeContextSet(activeIDs)
	selected := selectRetainedItems(
		items,
		func(item Item) bool {
			id := strings.TrimSpace(item.ID)
			return id == "" || !active[id]
		},
		IsAlwaysRetained,
		maxTokens,
		false,
		durations,
	)
	retainActiveContext(items, selected, active)
	return itemsFromPositions(items, selected)
}

// NewRemoteV2CompactionCheckpoint builds the single encrypted checkpoint item
// expected from an OpenAI Responses remote compaction V2 response.
func NewRemoteV2CompactionCheckpoint(id string, encrypted string) Item {
	encrypted = strings.TrimSpace(encrypted)
	id = strings.TrimSpace(id)
	raw, _ := json.Marshal(map[string]any{
		"type":              "compaction",
		"id":                id,
		"encrypted_content": encrypted,
	})
	return Item{
		ID:   id,
		Type: "compaction",
		Data: map[string]any{"encrypted_content": encrypted, "encryptedContent": encrypted},
		Raw:  raw,
	}
}

// BuildRemoteV2CompactedHistory mirrors Rust build_v2_compacted_history for a
// remote compaction checkpoint. It keeps the retained V2 items, preserves the
// last user message when present, and replaces the checkpoint as the final
// opaque state item. The checkpoint itself is never converted to assistant text.
func BuildRemoteV2CompactedHistory(history []Item, checkpoint Item, initialContext []Item, injectBeforeLastUser bool, retention ...bool) []Item {
	return BuildRemoteV2CompactedHistoryWithOptions(history, checkpoint, RemoteV2HistoryOptions{
		InitialContext:                initialContext,
		InjectBeforeLastUser:          injectBeforeLastUser,
		RetainClientDeveloperMessages: boolAt(retention, 0),
		RetainClientToolOutputs:       boolAt(retention, 1),
	})
}

func boolAt(values []bool, index int) bool {
	return index >= 0 && index < len(values) && values[index]
}

// BuildRemoteV2CompactedHistoryWithOptions is the Rust-shaped V2 builder: it
// resolves the turn's feature settings (retain_client_developer_messages,
// retain_client_tool_outputs, compaction_image_budget), charges measured file
// audio, keeps pending mail once, and inserts the checkpoint before the first
// pending item. Source order is preserved otherwise.
func BuildRemoteV2CompactedHistoryWithOptions(history []Item, checkpoint Item, options RemoteV2HistoryOptions) []Item {
	policy := resolveRetentionPolicy(
		options.FeatureSettings,
		options.RetainClientDeveloperMessages,
		options.RetainClientToolOutputs,
	)
	pendingFirst, hasPending := pendingMailSequence(history)
	active := activeContextSet(options.ActiveContextIDs)
	selected := selectRetainedItems(
		history,
		func(item Item) bool {
			pending := hasPending && isRetainedPendingMail(item, pendingFirst)
			if shouldRetainClientItem(item, policy) {
				return true
			}
			if isStructuredAgentMessage(&item) {
				cost := EstimateItemTokens(&item)
				return pending || (!isAgentCompletionMessage(&item) && cost <= MaxRetainedAgentMessageTokens)
			}
			keep := (item.Type == "message" || item.Type == "user_message") &&
				item.Role == "user" && ShouldKeepCompactedHistoryItem(item)
			return keep || pending
		},
		IsAlwaysRetained,
		RemoteRetainedMessageTokenBudget,
		policy.imageBudget,
		options.FileAudioDurations,
	)
	// Rust build_v2_compacted_history calls active.retain after the shared
	// budget selection: active additional-context items survive whole at their
	// original positions even when the budget dropped them.
	retainActiveContext(history, selected, active)
	retained := itemsFromPositions(history, selected)
	// Rust retains pending mail as one selected item set and inserts the
	// checkpoint before the first sequence at or after pending_sequence. Do not
	// reorder retained items here: insertBeforePending preserves their original
	// order and finds that boundary.
	out := make([]Item, 0, len(retained)+1)
	out = append(out, cloneItems(retained)...)
	out = insertBeforePending(out, []Item{checkpoint}, pendingFirst, hasPending)
	if options.InjectBeforeLastUser {
		out = InsertInitialContextBeforeLastUserOrSummary(out, options.InitialContext)
	}
	return out
}

func ShouldKeepCompactedHistoryItem(item Item) bool {
	switch item.Type {
	case "agent_message":
		return !isAgentCompletionMessage(&item) && !isDescendantProgressMessage(&item)
	case "compaction", "context_compaction":
		return true
	case "compaction_trigger":
		return false
	}
	if item.Type != "message" && item.Type != "user_message" && item.Type != "assistant_message" {
		return false
	}
	switch item.Role {
	case "developer", "system":
		return false
	case "assistant":
		return true
	case "user":
		return compactedUserMessageKind(&item) != ""
	default:
		return false
	}
}

// compactedUserMessageKind classifies a user-role message the way Rust's
// event_mapping::parse_turn_item does: visible hook prompts and ordinary user
// messages are retained, while hidden contextual fragments such as
// `<environment_context>` are not user turns at all. The stored Kind is only a
// fallback for legacy items that carry no text; content markers remain
// authoritative so an item mislabeled as `user_message` can never survive as a
// real turn.
func compactedUserMessageKind(item *Item) eventmap.TurnItemKind {
	if item == nil || item.Role != "user" && item.Type != "user_message" {
		return ""
	}
	if item.Kind == "compaction_summary" {
		return eventmap.TurnUserMessage
	}
	if item.Kind == "context_update" {
		return ""
	}
	response := compactedResponseItem(item)
	if response != nil {
		if parsed, ok := eventmap.ParseTurnItem(response); ok {
			switch parsed.Kind {
			case eventmap.TurnUserMessage, eventmap.TurnHookPrompt:
				return parsed.Kind
			default:
				return ""
			}
		}
		return ""
	}
	switch item.Kind {
	case "user_message", "hook_prompt":
		return eventmap.TurnUserMessage
	}
	return ""
}

func compactedResponseItem(item *Item) *eventmap.ResponseItem {
	if item == nil || item.Role != "user" {
		return nil
	}
	content := compactedEventmapContent(item)
	return &eventmap.ResponseItem{
		Kind:    eventmap.ResponseMessage,
		ID:      item.ID,
		Role:    item.Role,
		Content: content,
	}
}

func compactedEventmapContent(item *Item) []eventmap.ContentItem {
	if item == nil {
		return nil
	}
	if len(item.Content) > 0 {
		return eventmapContentItems(item.Content)
	}
	text := strings.TrimSpace(item.Text)
	if text == "" && len(item.Raw) > 0 {
		var object struct {
			Content []map[string]any `json:"content"`
		}
		if json.Unmarshal(item.Raw, &object) == nil && len(object.Content) > 0 {
			parts := make([]ContentPart, 0, len(object.Content))
			for _, block := range object.Content {
				part := ContentPart{
					Type:     compactedContentString(block["type"]),
					Text:     compactedContentString(block["text"]),
					ImageURL: compactedContentString(block["image_url"]),
					FileID:   compactedContentString(block["file_id"]),
					AudioURL: compactedContentString(block["audio_url"]),
				}
				if detail, ok := block["detail"].(string); ok {
					value := detail
					part.Detail = &value
				}
				parts = append(parts, part)
			}
			return eventmapContentItems(parts)
		}
	}
	if text == "" {
		text = ItemText(item)
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return []eventmap.ContentItem{{Kind: eventmap.ContentInputText, Text: text}}
}

func compactedContentString(value any) string {
	text, _ := value.(string)
	return text
}

func FilterCompactedHistory(items []Item, retention ...bool) []Item {
	policy := retentionPolicyFromFlags(retention)
	filtered := make([]Item, 0, len(items))
	for _, item := range items {
		if ShouldKeepCompactedHistoryItem(item) || shouldRetainClientItem(item, policy) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func InsertInitialContextBeforeLastUserOrSummary(history []Item, initialContext []Item) []Item {
	if len(initialContext) == 0 {
		return cloneItems(history)
	}
	insertAt := len(history)
	for i := len(history) - 1; i >= 0; i-- {
		item := history[i]
		// Rust compact.rs:657-663 (#52937): a retained standalone output forms the
		// same insertion boundary as the last real user or agent message.
		if IsRetainedToolOutput(item) || IsRealUserOrAgentMessage(item) {
			insertAt = i
			break
		}
		if item.Role == "user" || item.Type == "user_message" {
			// Compaction summaries are encoded as user messages, so retain a
			// fallback insertion point when no real user or agent message exists.
			continue
		}
	}
	if insertAt == len(history) {
		for i := len(history) - 1; i >= 0; i-- {
			t := strings.ToLower(strings.TrimSpace(history[i].Type))
			if history[i].Kind == "compaction_summary" || t == "compaction" || t == "context_compaction" {
				insertAt = i
				break
			}
		}
	}
	result := make([]Item, 0, len(history)+len(initialContext))
	result = append(result, history[:insertAt]...)
	result = append(result, cloneItems(initialContext)...)
	result = append(result, history[insertAt:]...)
	return result
}

// IsRealUserOrAgentMessage reports whether an item is a real user turn or a
// non-final agent message (Rust `compact::is_real_user_or_agent_message`).
func IsRealUserOrAgentMessage(item Item) bool {
	if item.Type == "agent_message" {
		// Go records ordinary assistant replies as Type=agent_message with wire
		// JSON {"type":"message","role":"assistant",...}. Rust's
		// ResponseItem::AgentMessage is the separate inter-agent wire shape; only
		// that shape is a real agent-message boundary (compact.rs:689-702).
		if rawType := agentMessageWireType(&item); rawType != "" && rawType != "agent_message" {
			return false
		}
		return !isAgentCompletionMessage(&item)
	}
	if item.Role != "user" && item.Type != "user_message" {
		return false
	}
	if item.Kind == "compaction_summary" || strings.HasPrefix(strings.TrimSpace(ItemText(&item)), SummaryPrefix+"\n") {
		return false
	}
	return compactedUserMessageKind(&item) == eventmap.TurnUserMessage
}

// InstallCompactedHistoryPrefix replaces only the captured history prefix and
// preserves items appended while speculative compaction was running. Initial
// context follows real later user/agent messages; otherwise it is inserted at
// the compacted history's user/summary boundary.
func InstallCompactedHistoryPrefix(history []Item, replacement []Item, prefix CompactionPrefix, prefixContext []Item, initialContext []Item) []Item {
	prefixLen := prefix.Len
	if prefixLen < 0 {
		prefixLen = 0
	}
	if prefixLen > len(history) {
		prefixLen = len(history)
	}
	suffix := cloneItems(history[prefixLen:])
	installed := cloneItems(replacement)
	if historyContainsRealUserOrAgentMessage(suffix) {
		installed = append(installed, cloneItems(initialContext)...)
	} else {
		installed = InsertInitialContextBeforeLastUserOrSummary(installed, initialContext)
	}
	out := make([]Item, 0, len(prefixContext)+len(installed)+len(suffix))
	out = append(out, cloneItems(prefixContext)...)
	out = append(out, installed...)
	out = append(out, suffix...)
	return out
}

func historyContainsRealUserOrAgentMessage(items []Item) bool {
	for _, item := range items {
		if IsRealUserOrAgentMessage(item) {
			return true
		}
	}
	return false
}

// ContextWindowTruncatedOutputMessage is the placeholder Rust writes into a
// tool output that is rewritten to fit the streaming compaction window.
const ContextWindowTruncatedOutputMessage = "Output exceeded the available model context and was truncated"

// TrimFunctionCallHistoryToFitContextWindow mirrors Rust's
// `trim_function_call_history_to_fit_context_window` (#44255). The streamed
// remote compaction boundary never drops conversation items: while the history
// plus the session base instructions exceed the captured window it rewrites the
// newest tool outputs in place, and it stops at the first item that cannot be
// rewritten so older history stays intact. It returns the history and the number
// of rewritten outputs.
func TrimFunctionCallHistoryToFitContextWindow(items []Item, contextWindow int, baseInstructions string, retainClientToolOutputs bool) ([]Item, int) {
	trimmed := cloneItems(items)
	if contextWindow <= 0 {
		return trimmed, 0
	}
	estimated := EstimateTextTokens(baseInstructions)
	for i := range trimmed {
		estimated += EstimateItemTokens(&trimmed[i])
	}
	if estimated <= contextWindow {
		return trimmed, 0
	}
	rewrittenItems := make([]Item, 0, len(trimmed))
	retainedLen := len(trimmed)
	for _, group := range newestHistoryItemGroups(trimmed, IsAlwaysRetained) {
		if estimated <= contextWindow {
			break
		}
		// Rust #61344 `should_retain_client_item`: retained client items form the
		// same boundary as user/developer messages, so they are never rewritten.
		if shouldRetainClientItem(group.source, retentionPolicy{clientToolOutputs: retainClientToolOutputs}) {
			break
		}
		replacement, ok := rewrittenOutputForContextWindow(&group.source)
		if !ok {
			break
		}
		estimated -= EstimateItemTokens(&group.source)
		estimated += EstimateItemTokens(&replacement)
		retainedLen = group.sourcePosition
		rewrittenItems = append(rewrittenItems, replacement)
	}
	rewritten := len(rewrittenItems)
	if rewritten > 0 {
		out := cloneItems(trimmed[:retainedLen])
		for i := len(rewrittenItems) - 1; i >= 0; i-- {
			out = append(out, rewrittenItems[i])
		}
		trimmed = out
	}
	return trimmed, rewritten
}

// rewrittenOutputForContextWindow rewrites tool outputs only: function and
// custom tool outputs become the truncation placeholder, and a tool-search
// output keeps its identity but reports an empty discovered-tools array.
func rewrittenOutputForContextWindow(item *Item) (Item, bool) {
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "function_call_output", "custom_tool_call_output":
		replacement := *item
		replacement.Content = nil
		replacement.Raw = nil
		replacement.Text = ContextWindowTruncatedOutputMessage
		data := cloneItemData(item.Data)
		if data == nil {
			data = map[string]any{}
		}
		delete(data, "content_items")
		data["output"] = ContextWindowTruncatedOutputMessage
		replacement.Data = data
		return replacement, true
	case "tool_search_output":
		replacement := *item
		replacement.Content = nil
		replacement.Raw = nil
		replacement.Text = ""
		data := cloneItemData(item.Data)
		if data == nil {
			data = map[string]any{}
		}
		data["tools"] = []any{}
		replacement.Data = data
		return replacement, true
	}
	return Item{}, false
}

// HistoryVersion returns a stable fingerprint used to deduplicate speculative
// compaction attempts for the same captured history.
func HistoryVersion(items []Item) uint64 {
	hasher := fnv.New64a()
	for i := range items {
		encoded, err := json.Marshal(items[i])
		if err != nil {
			encoded = []byte(ItemText(&items[i]))
		}
		_, _ = hasher.Write([]byte(fmt.Sprintf("%d:", len(encoded))))
		_, _ = hasher.Write(encoded)
	}
	return hasher.Sum64()
}

func ProcessRemoteHistory(remote []Item, initialContext []Item, injectBeforeLastUser bool) []Item {
	filtered := FilterCompactedHistory(remote)
	if injectBeforeLastUser {
		return InsertInitialContextBeforeLastUserOrSummary(filtered, initialContext)
	}
	return filtered
}

func processRemoteHistoryWithRetained(remote []Item, original []Item, initialContext []Item, injectBeforeLastUser bool, policy retentionPolicy) []Item {
	return processRemoteHistoryWithRetainedWithAudio(remote, original, initialContext, injectBeforeLastUser, policy, nil)
}

func processRemoteHistoryWithRetainedWithAudio(remote []Item, original []Item, initialContext []Item, injectBeforeLastUser bool, policy retentionPolicy, durations FileAudioDurations) []Item {
	retained := retainedMessagesForRemoteCompactionWithAudio(original, RemoteRetainedMessageTokenBudget, policy, durations)
	filtered := FilterCompactedHistory(remote, policy.clientDeveloperMessages, policy.clientToolOutputs)
	history := append([]Item(nil), retained...)
	checkpoints := []Item{}
	for _, item := range filtered {
		if compactHistoryContainsItem(history, item) {
			continue
		}
		if item.Type == "compaction" || item.Type == "context_compaction" {
			checkpoints = append(checkpoints, item)
			continue
		}
		history = append(history, item)
	}
	pendingFirst, hasPending := pendingMailSequence(original)
	if hasPending {
		sortByHistorySequence(history)
	}
	history = insertBeforePending(history, checkpoints, pendingFirst, hasPending)
	if injectBeforeLastUser {
		return InsertInitialContextBeforeLastUserOrSummary(history, initialContext)
	}
	return cloneItems(history)
}

func retainedMessagesForRemoteCompaction(items []Item, maxTokens int, policy retentionPolicy) []Item {
	return retainedMessagesForRemoteCompactionWithAudio(items, maxTokens, policy, nil)
}

// retainedMessagesForRemoteCompactionWithAudio mirrors Rust
// truncate_retained_messages (#59237, #59268, #61344): measured uploaded-audio
// durations replace the conservative maximum when the store knows them, and
// explicitly retained items are selected around their tool-call and
// image-resize-notice groups.
func retainedMessagesForRemoteCompactionWithAudio(items []Item, maxTokens int, policy retentionPolicy, durations FileAudioDurations) []Item {
	pendingFirst, hasPending := pendingMailSequence(items)
	selected := selectRetainedItems(
		items,
		func(item Item) bool {
			pending := hasPending && isRetainedPendingMail(item, pendingFirst)
			// Rust #61344 `should_retain_client_item`: an explicit per-item
			// policy wins over the feature flags for both client developer
			// messages and standalone retained tool outputs.
			if shouldRetainClientItem(item, policy) {
				return true
			}
			if isStructuredAgentMessage(&item) {
				cost := EstimateItemTokens(&item)
				return pending || (!isAgentCompletionMessage(&item) && cost <= MaxRetainedAgentMessageTokens)
			}
			keep := (item.Type == "message" || item.Type == "user_message") &&
				item.Role == "user" && ShouldKeepCompactedHistoryItem(item)
			return keep || pending
		},
		IsAlwaysRetained,
		maxTokens,
		policy.imageBudget,
		durations,
	)
	return itemsFromPositions(items, selected)
}

// retainedHistoryGroup is one newest-first retention unit (Rust
// `HistoryItemGroup`): an optional explicitly retained tool call, its output,
// and an optional image-resize notice attached to that output.
type retainedHistoryGroup struct {
	sourcePosition int
	source         Item
	attachedNotice *Item
	toolCall       *Item
}

// estimatedTokenCount charges every member of the group.
func (g retainedHistoryGroup) estimatedTokenCount(durations FileAudioDurations) int {
	total := 0
	if g.toolCall != nil {
		total += EstimateItemTokensWithAudio(g.toolCall, durations)
	}
	total += EstimateItemTokensWithAudio(&g.source, durations)
	if g.attachedNotice != nil {
		total += EstimateItemTokensWithAudio(g.attachedNotice, durations)
	}
	return total
}

// newestHistoryItemGroups mirrors Rust `newest_history_item_groups`: an
// attached image-resize notice folds into the item it describes, and an
// explicitly retained tool exchange folds its call into the output's group.
func newestHistoryItemGroups(items []Item, isPinned func(Item) bool) []retainedHistoryGroup {
	groups := make([]retainedHistoryGroup, 0, len(items))
	end := len(items)
	for end > 0 {
		last := end - 1
		sourceIndex := last
		var notice *Item
		if last > 0 && isAttachedImageResizeNotice(items[last-1], items[last]) {
			sourceIndex = last - 1
			copied := items[last]
			notice = &copied
		}
		source := items[sourceIndex]
		group := retainedHistoryGroup{sourcePosition: sourceIndex, source: source, attachedNotice: notice}
		next := sourceIndex
		if sourceIndex > 0 {
			call := items[sourceIndex-1]
			if isPinned(source) && isPinned(call) && isMatchingRetainedToolOutput(call, source) {
				copied := call
				group.toolCall = &copied
				next = sourceIndex - 1
			}
		}
		end = next
		groups = append(groups, group)
	}
	return groups
}

// isAttachedImageResizeNotice mirrors Rust `is_attached_notice`: only a
// user message or tool output can carry the notice, and a client that sent the
// same text with its own retention decision keeps it as its own item.
func isAttachedImageResizeNotice(source Item, notice Item) bool {
	switch strings.ToLower(strings.TrimSpace(source.Type)) {
	case "message", "user_message":
		if !strings.EqualFold(strings.TrimSpace(source.Role), "user") {
			return false
		}
	case "function_call_output", "custom_tool_call_output":
	default:
		return false
	}
	if _, explicit := RetentionOverride(notice); explicit || IsClientAuthoredItem(notice) {
		return false
	}
	if strings.ToLower(strings.TrimSpace(notice.Type)) != "message" ||
		!strings.EqualFold(strings.TrimSpace(notice.Role), "developer") {
		return false
	}
	text, ok := singleTextPart(notice)
	if !ok {
		return false
	}
	return markedTextMatches(text, "<image_resize_notice>", "</image_resize_notice>")
}

// singleTextPart returns the text of a single-part input_text message,
// including the legacy flattened shape that carries the text without parts.
func singleTextPart(item Item) (string, bool) {
	if len(item.Content) == 0 {
		text := strings.TrimSpace(item.Text)
		return text, text != ""
	}
	if len(item.Content) != 1 {
		return "", false
	}
	part := item.Content[0]
	if !contentPartIsText(part) {
		return "", false
	}
	return part.Text, true
}

// markedTextMatches mirrors `matches_marked_text`: the markers are compared
// case-insensitively after trimming surrounding whitespace.
func markedTextMatches(text string, startMarker string, endMarker string) bool {
	trimmedStart := strings.TrimLeft(text, " \t\r\n")
	if len(trimmedStart) < len(startMarker) || !strings.EqualFold(trimmedStart[:len(startMarker)], startMarker) {
		return false
	}
	trimmedEnd := strings.TrimRight(trimmedStart, " \t\r\n")
	if len(trimmedEnd) < len(endMarker) {
		return false
	}
	return strings.EqualFold(trimmedEnd[len(trimmedEnd)-len(endMarker):], endMarker)
}

// isMatchingRetainedToolOutput mirrors Rust `is_matching_tool_output`: the
// output answers the call id and both sides belong to the same tool family.
func isMatchingRetainedToolOutput(call Item, output Item) bool {
	callID := retainedInputCallID(call)
	if callID == "" || retainedOutputCallID(output) != callID {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(call.Type)) {
	case "function_call", "local_shell_call":
		return strings.EqualFold(strings.TrimSpace(output.Type), "function_call_output")
	case "custom_tool_call":
		return strings.EqualFold(strings.TrimSpace(output.Type), "custom_tool_call_output")
	case "tool_search_call":
		return strings.EqualFold(strings.TrimSpace(output.Type), "tool_search_output")
	}
	return false
}

func retainedInputCallID(item Item) string {
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "function_call", "custom_tool_call", "tool_search_call", "local_shell_call":
		return strings.TrimSpace(item.CallID)
	}
	return ""
}

func retainedOutputCallID(item Item) string {
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "function_call_output", "custom_tool_call_output", "tool_search_output":
		return toolOutputCallID(item)
	}
	return ""
}

// selectRetainedItems mirrors Rust `select_retained_items`: it walks groups
// newest first under one shared budget and returns the selected items keyed by
// their original history position.
func selectRetainedItems(items []Item, shouldRetain func(Item) bool, isPinned func(Item) bool, maxTokens int, imageBudget bool, durations FileAudioDurations) map[int]Item {
	selected := map[int]Item{}
	groups := newestHistoryItemGroups(items, isPinned)
	// Rust #62677: explicit pins stay whole outside the soft carryover budget,
	// so an exhausted budget cannot drop or truncate them.
	for _, group := range groups {
		if isPinned(group.source) && HasExplicitRetentionPin(group.source) && shouldRetain(group.source) {
			keepRetainedGroup(selected, group, group.source)
		}
	}
	if maxTokens <= 0 {
		return selected
	}
	remaining := maxTokens
groupLoop:
	for _, group := range groups {
		if remaining <= 0 {
			break
		}
		if _, pinned := selected[group.sourcePosition]; pinned {
			continue
		}
		if !shouldRetain(group.source) {
			continue
		}
		chargeWhole := isPinned(group.source) || IsClientAuthoredDeveloperMessage(group.source)
		chargeImages := imageBudget && !chargeWhole
		needsMediaBoundary := requiresMediaBoundaryTruncation(group.source, chargeImages)
		noticeTokens := 0
		if group.attachedNotice != nil {
			// Rust #40280/#59237: charged media is truncated as a message
			// boundary, while each modality keeps its own cost.
			noticeTokens = max(1, retainedMessageTokens(*group.attachedNotice, false, durations))
		}
		contentTokens := retainedMessageTokens(group.source, chargeImages, durations)
		sourceTokens := max(1, contentTokens)
		if chargeWhole {
			sourceTokens = max(1, EstimateItemTokensWithAudio(&group.source, durations))
		}
		tokenCount := sourceTokens + noticeTokens
		if group.toolCall != nil {
			tokenCount = group.estimatedTokenCount(durations)
		}
		var kept Item
		switch {
		case tokenCount <= remaining:
			remaining -= tokenCount
			kept = group.source
		case IsRetainedToolOutput(group.source) || (isPinned(group.source) && !isMessageItemType(group.source.Type)):
			// Structured items such as tool results must stay whole.
			break groupLoop
		case remaining > noticeTokens:
			available := remaining - noticeTokens
			contentBudget := available
			if chargeWhole {
				contentBudget = available - (sourceTokens - contentTokens)
				if contentBudget < 0 {
					contentBudget = 0
				}
			}
			if needsMediaBoundary {
				// Oversized media can leave no boundary content. Do not
				// backfill the remaining budget with older messages.
				remaining = 0
			}
			truncated, ok := truncateRetainedGroupSource(group.source, contentBudget, chargeImages, needsMediaBoundary, durations)
			if !ok {
				continue
			}
			if chargeWhole {
				adjusted, ok := adjustChargeWholeTruncation(truncated, available, contentBudget, chargeImages, needsMediaBoundary, durations)
				if !ok {
					continue
				}
				truncated = adjusted
			}
			remaining = 0
			kept = truncated
		case needsMediaBoundary:
			break groupLoop
		default:
			continue
		}
		keepRetainedGroup(selected, group, kept)
	}
	return selected
}

// truncateRetainedGroupSource shortens a retained source to the available
// content budget (Rust `truncate_message_to_token_budget` /
// `truncate_message_text_to_token_budget`).
func truncateRetainedGroupSource(source Item, contentBudget int, chargeImages bool, mediaBoundary bool, durations FileAudioDurations) (Item, bool) {
	if mediaBoundary {
		return truncateRetainedMessageWithMedia(source, contentBudget, chargeImages, durations)
	}
	item := source
	harnessMetadata, hasHarnessMetadata := retainedHarnessMetadata(item)
	item.Text = truncateTextToTokens(ItemText(&item), contentBudget)
	item.Content = nil
	item.Data = nil
	item.Raw = nil
	if hasHarnessMetadata {
		// Rust truncates the item payload but keeps the envelope metadata, so a
		// retained message stays retained on the next context window.
		item.Data = map[string]any{"harness_metadata": harnessMetadata}
	}
	if strings.TrimSpace(item.Text) == "" {
		return Item{}, false
	}
	return item, true
}

// retainedHarnessMetadata returns a detached copy of the host-only harness
// metadata carried by a compact item.
func retainedHarnessMetadata(item Item) (any, bool) {
	if item.Data == nil {
		return nil, false
	}
	value, ok := item.Data["harness_metadata"]
	if !ok {
		return nil, false
	}
	switch typed := value.(type) {
	case map[string]any:
		return cloneAnyMap(typed), true
	case json.RawMessage:
		return append(json.RawMessage(nil), typed...), true
	case string:
		return typed, true
	default:
		return typed, true
	}
}

// adjustChargeWholeTruncation mirrors the media-inclusive accounting Rust
// applies after truncating an explicitly retained item.
func adjustChargeWholeTruncation(item Item, available int, contentBudget int, chargeImages bool, mediaBoundary bool, durations FileAudioDurations) (Item, bool) {
	itemTokens := max(1, EstimateItemTokensWithAudio(&item, durations))
	if itemTokens <= available {
		return item, true
	}
	adjustedBudget := contentBudget - (itemTokens - available) - 1
	if adjustedBudget < 0 {
		adjustedBudget = 0
	}
	adjusted, ok := truncateRetainedGroupSource(item, adjustedBudget, chargeImages, mediaBoundary, durations)
	if !ok {
		return Item{}, false
	}
	if EstimateItemTokensWithAudio(&adjusted, durations) > available {
		return Item{}, false
	}
	return adjusted, true
}

// keepRetainedGroup writes every member of the group at its history position.
func keepRetainedGroup(selected map[int]Item, group retainedHistoryGroup, kept Item) {
	if group.toolCall != nil {
		selected[group.sourcePosition-1] = *group.toolCall
	}
	selected[group.sourcePosition] = kept
	if group.attachedNotice != nil {
		selected[group.sourcePosition+1] = *group.attachedNotice
	}
}

// itemsFromPositions returns the selected items in their original history
// order (Rust `BTreeMap::into_values`).
func itemsFromPositions(items []Item, selected map[int]Item) []Item {
	if len(selected) == 0 {
		return nil
	}
	positions := make([]int, 0, len(selected))
	for position := range selected {
		if position >= 0 && position < len(items) {
			positions = append(positions, position)
		}
	}
	sort.Ints(positions)
	out := make([]Item, 0, len(positions))
	for _, position := range positions {
		out = append(out, cloneItems([]Item{selected[position]})...)
	}
	return out
}

func isMessageItemType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "message", "user_message", "assistant_message":
		return true
	}
	return false
}

// retainedMessageImageCount counts input images in a retained message.
func retainedMessageImageCount(item Item) int {
	count := 0
	for _, part := range item.Content {
		if strings.EqualFold(strings.TrimSpace(part.Type), "input_image") {
			count++
		}
	}
	return count
}

// requiresMediaBoundaryTruncation mirrors Rust #59237: a charged image or any
// uploaded file audio makes the message boundary media-aware.
func requiresMediaBoundaryTruncation(item Item, chargeImages bool) bool {
	return (chargeImages && retainedMessageImageCount(item) > 0) || retainedMessageFileAudioCount(item) > 0
}

// retainedMessageFileAudioCount counts uploaded-file audio references, which
// always consume budget regardless of the image budget.
func retainedMessageFileAudioCount(item Item) int {
	count := 0
	for _, part := range item.Content {
		if isRetainedFileAudioPart(part) {
			count++
		}
	}
	return count
}

// isRetainedFileAudioPart reports the uploaded-file arm of an audio part
// (Rust AudioReference::File). Inline audio keeps its payload in the request.
func isRetainedFileAudioPart(part ContentPart) bool {
	kind := retainedContentPartKind(part)
	if kind != "input_audio" && kind != "audio" {
		return false
	}
	return strings.TrimSpace(part.AudioURL) == "" && strings.TrimSpace(part.FileID) != ""
}

// retainedMessageTokens mirrors Rust retained_message_token_count.
func retainedMessageTokens(item Item, chargeImages bool, durations FileAudioDurations) int {
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	if itemType != "message" && itemType != "user_message" && itemType != "assistant_message" {
		return EstimateItemTokensWithAudio(&item, durations)
	}
	if len(item.Content) == 0 {
		return EstimateTextTokens(ItemText(&item))
	}
	total := 0
	for _, part := range item.Content {
		total += retainedContentPartTokens(part, chargeImages, durations)
	}
	return total
}

// truncateRetainedMessageWithMedia keeps later content within a token budget,
// treating each image or audio part (and its immediate <image>/<audio> labels)
// as an atomic group. Text follows the normal token truncation policy. File
// audio is charged at its measured or maximum budget (Rust #59237, #59268).
func truncateRetainedMessageWithMedia(item Item, maxTokens int, chargeImages bool, durations FileAudioDurations) (Item, bool) {
	if maxTokens <= 0 || len(item.Content) == 0 {
		return Item{}, false
	}
	parts := cloneContentParts(item.Content)
	remaining := maxTokens
	keptReversed := make([]ContentPart, 0, len(parts))
	for len(parts) > 0 && remaining > 0 {
		last := len(parts) - 1
		mediaIndex := -1
		switch {
		case isRetainedMediaPart(parts[last]):
			mediaIndex = last
		case last > 0 && isRetainedMediaCloseLabel(parts[last], parts[last-1]):
			mediaIndex = last - 1
		}
		if mediaIndex >= 0 {
			start := mediaIndex
			if start > 0 && isRetainedMediaOpenLabel(parts[start-1], parts[start]) {
				start--
			}
			groupTokens := 0
			for _, part := range parts[start:] {
				groupTokens += retainedContentPartTokens(part, chargeImages, durations)
			}
			if groupTokens > remaining {
				break
			}
			remaining -= groupTokens
			for index := len(parts) - 1; index >= start; index-- {
				keptReversed = append(keptReversed, parts[index])
			}
			parts = parts[:start]
			continue
		}
		part := parts[last]
		parts = parts[:last]
		switch retainedContentPartKind(part) {
		case "input_text", "output_text", "text":
			if remaining == 0 {
				continue
			}
			tokens := EstimateTextTokens(part.Text)
			if tokens <= remaining {
				remaining -= tokens
			} else {
				part.Text = truncateTextToTokens(part.Text, remaining)
				remaining = 0
			}
			if part.Text != "" {
				keptReversed = append(keptReversed, part)
			}
		default:
			keptReversed = append(keptReversed, part)
		}
	}
	if len(keptReversed) == 0 {
		return Item{}, false
	}
	retained := make([]ContentPart, 0, len(keptReversed))
	for index := len(keptReversed) - 1; index >= 0; index-- {
		retained = append(retained, keptReversed[index])
	}
	item.Content = retained
	item.Text = retainedMessageText(retained)
	item.Raw = nil
	if item.Data != nil {
		if _, ok := item.Data["content_item_kinds"]; ok {
			item.Data["content_item_kinds"] = retainedContentItemKinds(retained)
		}
	}
	// Rust #65739: media truncation may drop trailing uploaded audio, so the
	// stored transcripts follow the audio that actually survived.
	RetainReferencedAudioTranscripts(&item)
	// Rust #66512: inline slots are positional, so the recordings that left with
	// the discarded prefix take their transcripts with them.
	DropDiscardedInlineAudioTranscripts(&item, parts)
	return item, true
}

func retainedContentPartKind(part ContentPart) string {
	return strings.ToLower(strings.TrimSpace(part.Type))
}

// retainedContentPartTokens mirrors Rust compact_remote_v2_media
// content_item_token_count: inline audio is free, file audio always charges its
// budget, and images charge only when the image budget is enabled.
func retainedContentPartTokens(part ContentPart, chargeImages bool, durations FileAudioDurations) int {
	switch retainedContentPartKind(part) {
	case "input_text", "output_text", "text":
		return EstimateTextTokens(part.Text)
	case "input_image", "image":
		if !chargeImages {
			return 0
		}
		return compactTokensFromBytes(compactImageReferenceBytes(part))
	case "input_audio", "audio":
		if isRetainedFileAudioPart(part) {
			return durations.FileTokens(part.FileID)
		}
		return 0
	default:
		return 0
	}
}

func isRetainedImagePart(part ContentPart) bool {
	kind := retainedContentPartKind(part)
	return kind == "input_image" || kind == "image"
}

// isRetainedMediaPart reports a content part that must move together with its
// adjacent harness labels.
func isRetainedMediaPart(part ContentPart) bool {
	kind := retainedContentPartKind(part)
	return kind == "input_image" || kind == "image" || kind == "input_audio" || kind == "audio"
}

// isRetainedMediaOpenLabel mirrors Rust is_opening_media_label.
func isRetainedMediaOpenLabel(part ContentPart, media ContentPart) bool {
	if retainedContentPartKind(part) != "input_text" {
		return false
	}
	text := part.Text
	if isRetainedImagePart(media) {
		return text == "<image>" || (strings.HasPrefix(text, "<image name=") && strings.HasSuffix(text, ">"))
	}
	return text == "<audio>" || (strings.HasPrefix(text, "<audio name=") && strings.HasSuffix(text, ">"))
}

// isRetainedMediaCloseLabel mirrors Rust is_closing_media_label.
func isRetainedMediaCloseLabel(part ContentPart, previous ContentPart) bool {
	if retainedContentPartKind(part) != "input_text" {
		return false
	}
	if isRetainedImagePart(previous) {
		return part.Text == "</image>"
	}
	return part.Text == "</audio>"
}

func retainedMessageText(parts []ContentPart) string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if retainedContentPartKind(part) == "input_text" && part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func retainedContentItemKinds(parts []ContentPart) []string {
	kinds := make([]string, 0, len(parts))
	for _, part := range parts {
		switch retainedContentPartKind(part) {
		case "input_image":
			kinds = append(kinds, "user.image")
		case "input_audio":
			kinds = append(kinds, "user.audio")
		default:
			kinds = append(kinds, "user.text")
		}
	}
	return kinds
}

// IsClientAuthoredDeveloperMessage reports whether a compact item is a
// client-authored developer message and should be retained across remote
// compaction when the corresponding feature is enabled.
func IsClientAuthoredDeveloperMessage(item Item) bool {
	if !strings.EqualFold(strings.TrimSpace(item.Role), "developer") {
		return false
	}
	return IsClientAuthoredItem(item)
}

// IsClientAuthoredItem reports whether the item carries the harness-metadata
// `client_authored` annotation, without regard to its role.
func IsClientAuthoredItem(item Item) bool {
	metadata := itemHarnessMetadata(item)
	if metadata == nil {
		return false
	}
	authored, _ := metadata["client_authored"].(bool)
	return authored
}

// RetainAcrossWindowsMetadataKey is the harness-metadata field that records an
// explicit per-item retention decision (Rust #61344
// `CodexHarnessMetadata::retain_across_windows`). It is separate from the
// legacy `client_authored` annotation, which is only interpreted for older
// rollouts.
const RetainAcrossWindowsMetadataKey = "retain_across_windows"

// RetentionOverride returns the explicit per-item retention decision and
// whether the item carries one.
func RetentionOverride(item Item) (bool, bool) {
	metadata := itemHarnessMetadata(item)
	if metadata == nil {
		return false, false
	}
	retain, ok := metadata[RetainAcrossWindowsMetadataKey].(bool)
	return retain, ok
}

// IsAlwaysRetained reports whether the client explicitly asked the item to
// survive context-window changes and forks.
func IsAlwaysRetained(item Item) bool {
	retain, ok := RetentionOverride(item)
	return ok && retain
}

// HasExplicitRetentionPin reports whether an item carries an explicit injection
// policy that pins it in at least one destination (Rust #62677
// `has_explicit_retention_pin`). Pinned items stay outside the soft carryover
// budget. Older developer messages and named turn outputs could also have been
// retained by a feature, so they keep their historical pricing.
func HasExplicitRetentionPin(item Item) bool {
	metadata := itemHarnessMetadata(item)
	if metadata == nil {
		return false
	}
	if _, ok := metadata[RetainInChildrenMetadataKey]; ok {
		return true
	}
	if !IsAlwaysRetained(item) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "message":
		return strings.ToLower(strings.TrimSpace(item.Role)) != "developer"
	case "function_call_output":
		return strings.TrimSpace(item.Name) == "" || strings.TrimSpace(item.CallID) != ""
	default:
		return true
	}
}

// RetainInChildrenMetadataKey overrides inheritance by spawned agents, including
// full-history forks (Rust #62654 `CodexHarnessMetadata::retain_in_children`).
const RetainInChildrenMetadataKey = "retain_in_children"

// ChildRetention resolves whether a spawned agent inherits the item, and whether
// the item states that decision at all. An explicit retain_in_children wins;
// otherwise an older rollout that pinned the item across windows inherits it too,
// which is how `always` behaved before #62654 split the two scopes.
func ChildRetention(item Item) (bool, bool) {
	metadata := itemHarnessMetadata(item)
	if metadata == nil {
		return false, false
	}
	if inherit, ok := metadata[RetainInChildrenMetadataKey].(bool); ok {
		return inherit, true
	}
	if retain, ok := metadata[RetainAcrossWindowsMetadataKey].(bool); ok && retain {
		return true, true
	}
	return false, false
}

// IsRetainedInChildren reports whether a spawned agent inherits the item.
func IsRetainedInChildren(item Item) bool {
	inherit, ok := ChildRetention(item)
	return ok && inherit
}

// IsExcludedFromChildren reports whether the client kept the item in this
// thread only, so a spawned agent must not inherit it.
func IsExcludedFromChildren(item Item) bool {
	inherit, ok := ChildRetention(item)
	return ok && !inherit
}

// shouldRetainClientItem mirrors Rust `should_retain_client_item`: an explicit
// per-item policy wins, otherwise the feature flags govern client developer
// messages and standalone retained tool outputs.
func shouldRetainClientItem(item Item, policy retentionPolicy) bool {
	if retain, ok := RetentionOverride(item); ok {
		return retain
	}
	return (policy.clientDeveloperMessages && IsClientAuthoredDeveloperMessage(item)) ||
		(policy.clientToolOutputs && IsRetainedToolOutput(item))
}

func itemHarnessMetadata(item Item) map[string]any {
	raw, ok := item.Data["harness_metadata"]
	if !ok {
		return nil
	}
	var metadata map[string]any
	switch value := raw.(type) {
	case json.RawMessage:
		_ = json.Unmarshal(value, &metadata)
	case string:
		if strings.TrimSpace(value) != "" {
			_ = json.Unmarshal([]byte(value), &metadata)
		}
	case map[string]any:
		metadata = value
	}
	return metadata
}

// IsRetainedToolOutput mirrors Rust
// `compact_retained_tool_outputs::is_retained_tool_output` (#52937, #61344):
// a named `function_call_output` with no matching call whose harness metadata
// explicitly retains it, or - for rollouts written before `retain_across_windows`
// existed - carries the legacy `client_authored` marker. Such an output carries
// instructions of its own instead of being a tool result of this session, so it
// must survive compaction. `custom_tool_call_output` and unnamed outputs are
// excluded, like the Rust pattern
// `ResponseItem::FunctionCallOutput { call_id: None, name: Some(_), .. }`.
func IsRetainedToolOutput(item Item) bool {
	if retained, explicit := RetentionOverride(item); explicit {
		if !retained {
			return false
		}
	} else if !IsClientAuthoredItem(item) {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(item.Type), "function_call_output") {
		return false
	}
	return toolOutputCallID(item) == "" && strings.TrimSpace(item.Name) != ""
}

// toolOutputCallID reports the item's call id, treating an absent value (Rust
// `call_id: None`) as empty whether it is carried by the field or the payload.
func toolOutputCallID(item Item) string {
	if id := strings.TrimSpace(item.CallID); id != "" {
		return id
	}
	if value, ok := item.Data["call_id"].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

// retentionPolicy is the resolved retention state threaded through the
// compaction pipeline. Rust threads `&Features` through
// `build_v2_compacted_history` and reads both flags there
// (core/src/compact_remote_v2.rs:529-578).
type retentionPolicy struct {
	clientDeveloperMessages bool
	clientToolOutputs       bool
	imageBudget             bool
}

// retentionPolicyFromFlags maps the positional `...bool` retention arguments of
// the exported helpers onto a policy: element 0 retains client-authored developer
// messages, element 1 retains client-authored standalone tool outputs.
func retentionPolicyFromFlags(flags []bool) retentionPolicy {
	var policy retentionPolicy
	if len(flags) > 0 {
		policy.clientDeveloperMessages = flags[0]
	}
	if len(flags) > 1 {
		policy.clientToolOutputs = flags[1]
	}
	return policy
}

// resolveRetentionPolicy resolves the retention flags of one compaction run.
// FeatureSettings, when non-nil, is the turn's resolved feature enablement (Rust
// `Features`), so the registered keys are read here; the explicit fields stay as
// an override and compatibility path.
func resolveRetentionPolicy(settings map[string]bool, retainClientDeveloperMessages bool, retainClientToolOutputs bool) retentionPolicy {
	return retentionPolicy{
		clientDeveloperMessages: retainClientDeveloperMessages ||
			features.Enabled(settings, RetainClientDeveloperMessagesKey),
		clientToolOutputs: retainClientToolOutputs ||
			features.Enabled(settings, RetainClientToolOutputsKey),
		imageBudget: features.Enabled(settings, CompactionImageBudgetKey),
	}
}

func EstimateItemTokens(item *Item) int {
	return EstimateItemTokensWithAudio(item, nil)
}

// EstimateItemTokensWithAudio mirrors Rust estimate_item_token_count_with_audio
// (#59268): uploaded file audio is charged from its measured duration when the
// session cache has one.
func EstimateItemTokensWithAudio(item *Item, durations FileAudioDurations) int {
	if item == nil {
		return 0
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "compaction", "context_compaction":
		if tokens, ok := estimateCompactionItemTokens(item); ok {
			return tokens
		}
	case "function_call", "custom_tool_call":
		return compactTokensFromBytes(functionCallModelVisibleBytes(item))
	case "function_call_output", "custom_tool_call_output", "tool_output":
		return compactTokensFromBytes(functionCallOutputModelVisibleBytes(item))
	case "tool_search_call":
		// Rust #44255 charges the JSON arguments, not the transport envelope.
		if arguments, ok := item.Data["arguments"]; ok && arguments != nil {
			if encoded, err := json.Marshal(arguments); err == nil {
				return compactTokensFromBytes(len(encoded))
			}
		}
		return compactTokensFromBytes(len(strings.TrimSpace(ItemText(item))))
	case "tool_search_output":
		if tokens, ok := estimateToolSearchOutputTokens(item); ok {
			return tokens
		}
	case "reasoning":
		// Rust charges an encrypted reasoning item through the length of its
		// opaque payload. The summary text is not model-visible history, so
		// without this branch long reasoning items look almost free and cannot
		// be trimmed when a compaction request is bounded.
		if tokens, ok := estimateEncryptedReasoningTokens(item); ok {
			return tokens
		}
	}
	if isStructuredAgentMessage(item) {
		return (agentMessageModelVisibleBytes(item) + 3) / 4
	}
	if strings.EqualFold(strings.TrimSpace(item.Type), "message") {
		// Rust estimate_response_item_model_visible_bytes counts a message's
		// content blocks, so an image (inline or file-backed) is charged instead
		// of contributing zero (#46072).
		return compactTokensFromBytes(compactItemContentBytes(item, durations))
	}
	if tokens := EstimateTextTokens(ItemText(item)); tokens > 0 {
		return tokens
	}
	// Legacy or provider-shaped items may keep their only payload in Raw.
	// Charging the serialized payload is a conservative upper bound that keeps
	// those items from bypassing the compaction history budget.
	if len(item.Raw) > 0 {
		return compactTokensFromBytes(len(item.Raw))
	}
	return 0
}

// estimateToolSearchOutputTokens mirrors Rust's `json_content_bytes(tools)`:
// a discovered tool catalog is itself JSON, so its syntax is charged.
func estimateToolSearchOutputTokens(item *Item) (int, bool) {
	tools, ok := item.Data["tools"]
	if !ok {
		return 0, false
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		return 0, false
	}
	return compactTokensFromBytes(len(encoded)), true
}

// EstimateCompactionContentLength mirrors Rust #53691's replay-cache-aware
// content estimate: encrypted payloads grow roughly threefold, so twelve
// ciphertext bytes represent about one token.
func EstimateCompactionContentLength(encodedLen int) int {
	if encodedLen <= 0 {
		return 0
	}
	return (encodedLen + 2) / 3
}

// CompactionItemWireBytes returns the serialized bytes of an encrypted
// compaction item and whether the item carries encrypted content.
func CompactionItemWireBytes(item *Item) (int, bool) {
	if item == nil || len(item.Raw) == 0 {
		return 0, false
	}
	var raw map[string]any
	if json.Unmarshal(item.Raw, &raw) != nil {
		return 0, false
	}
	if _, ok := raw["encrypted_content"].(string); !ok {
		return 0, false
	}
	return len(item.Raw), true
}

func estimateCompactionItemTokens(item *Item) (int, bool) {
	if item == nil || len(item.Raw) == 0 {
		return 0, false
	}
	var raw map[string]any
	if json.Unmarshal(item.Raw, &raw) != nil {
		return 0, false
	}
	encrypted, ok := raw["encrypted_content"].(string)
	if !ok {
		return 0, false
	}
	framingBytes := len(item.Raw) - len(encrypted)
	if framingBytes < 0 {
		framingBytes = 0
	}
	framingTokens := compactTokensFromBytes(framingBytes)
	contentTokens := compactTokensFromBytes(EstimateCompactionContentLength(len(encrypted)))
	return framingTokens + contentTokens, true
}

// functionNamespaceDefault mirrors Rust DEFAULT_FUNCTION_NAMESPACE.
const functionNamespaceDefault = "functions"

// compactResizedImageBytes mirrors Rust RESIZED_IMAGE_BYTES_ESTIMATE.
const compactResizedImageBytes = 7373

// compactOriginalImageMaxPatches mirrors Rust ORIGINAL_IMAGE_MAX_PATCHES: a
// file-backed image reference does not expose dimensions, so an `original`
// detail reference is charged the maximum patch count (#46072).
const compactOriginalImageMaxPatches = 10_000

// FileAudioTokensEstimate mirrors Rust FILE_AUDIO_TOKENS_ESTIMATE (#58430):
// an uploaded audio file with no measured duration reserves the Responses
// 20-minute maximum at the existing 10 audio tokens per second.
const FileAudioTokensEstimate = audioutil.MaxFileAudioTokens

// FileAudioDurations maps uploaded file IDs to measured durations in seconds
// (Rust SessionState::file_audio_durations, #59268). A missing entry reserves
// the full budget because admission belongs to Responses.
type FileAudioDurations map[string]float64

// FileTokens returns the budget charged for one uploaded recording.
func (d FileAudioDurations) FileTokens(fileID string) int {
	var duration *float64
	if seconds, ok := d[strings.TrimSpace(fileID)]; ok {
		duration = &seconds
	}
	return audioutil.EstimateFileAudioTokens(duration)
}

// compactImageReferenceBytes mirrors Rust estimate_image_reference_bytes
// (#46072, #54776): an inline image keeps the resized-image estimate unless the
// request asks for `original` detail, which is measured from the payload's
// dimensions; a file reference cannot expose dimensions and is charged the fixed
// resized cost or the maximum patch count for `original` detail. The shared
// estimate lives in context so history accounting and compaction charge the same
// bytes for the same reference.
func compactImageReferenceBytes(part ContentPart) int {
	detail := ""
	if part.Detail != nil {
		detail = *part.Detail
	}
	return int(contextfrag.EstimateImageReferenceBytes(part.ImageURL, part.FileID, detail))
}

// compactAudioReferenceBytes mirrors Rust estimate_audio_reference_bytes
// (#58430): inline audio is charged from the decoded duration, while a
// file-backed reference has no local duration and uses the conservative
// maximum-duration budget.
func compactAudioReferenceBytes(part ContentPart, durations FileAudioDurations) int {
	if strings.TrimSpace(part.AudioURL) == "" && strings.TrimSpace(part.FileID) != "" {
		return durations.FileTokens(part.FileID) * 4
	}
	// Rust #66775: an inline clip already in history is charged by duration, and
	// an unreadable clip is capped at one full-length recording rather than its
	// base64 size.
	return audioutil.EstimateInlineAudioContextTokens(part.AudioURL) * 4
}

// compactTokensFromBytes mirrors Rust approx_tokens_from_byte_count_i64.
func compactTokensFromBytes(bytes int) int {
	if bytes <= 0 {
		return 0
	}
	return (bytes + 3) / 4
}

func functionCallModelVisibleBytes(item *Item) int {
	namespace := strings.TrimSpace(item.Namespace)
	if namespace == "" {
		namespace = functionNamespaceDefault
	}
	return len(item.Name) + len(namespace) + compactItemContentBytes(item, nil)
}

func functionCallOutputModelVisibleBytes(item *Item) int {
	return compactItemContentBytes(item, nil) +
		len(item.CallID) +
		len(item.Name) +
		len(strings.TrimSpace(item.Namespace))
}

// compactItemContentBytes estimates the model-visible payload bytes: the joined
// text, or per-block content when structured blocks are present (Rust
// estimate_function_output_bytes for the shapes Go models).
func compactItemContentBytes(item *Item, durations FileAudioDurations) int {
	if item == nil {
		return 0
	}
	if len(item.Content) == 0 {
		return len(strings.TrimSpace(ItemText(item)))
	}
	bytes := 0
	for _, part := range item.Content {
		switch strings.ToLower(strings.TrimSpace(part.Type)) {
		case "input_text", "output_text", "text":
			bytes += len(part.Text)
		case "input_image", "image":
			bytes += compactImageReferenceBytes(part)
		case "input_audio", "audio":
			bytes += compactAudioReferenceBytes(part, durations)
		}
	}
	if bytes == 0 {
		return len(strings.TrimSpace(ItemText(item)))
	}
	return bytes
}

// agentMessageModelVisibleBytes mirrors Rust's content-based estimate for an
// agent message (core/src/context_manager/history.rs after #45094): the author
// and recipient plus each content block, rather than the serialized JSON
// envelope (which would add keys, quoting, and escaping). Encrypted content is
// charged through its plaintext-length approximation.
func agentMessageModelVisibleBytes(item *Item) int {
	author, recipient := agentMessageAuthorRecipient(item)
	bytes := len(author) + len(recipient)
	for _, content := range rawAgentMessageContent(item) {
		block, ok := content.(map[string]any)
		if !ok {
			continue
		}
		switch strings.TrimSpace(fmt.Sprint(block["type"])) {
		case "input_text":
			if text, ok := block["text"].(string); ok {
				bytes += len(text)
			}
		case "encrypted_content":
			if encrypted, ok := block["encrypted_content"].(string); ok {
				bytes += encryptedFunctionOutputByteEstimate(len(encrypted))
			}
		}
	}
	if bytes < 0 {
		bytes = 0
	}
	return bytes
}

// encryptedFunctionOutputByteEstimate mirrors Rust's
// estimate_encrypted_function_output_length (encoded_len * 9 / 16, rounded up).
func encryptedFunctionOutputByteEstimate(encodedLen int) int {
	return (encodedLen*9 + 15) / 16
}

// estimateEncryptedReasoningTokens mirrors Rust's estimate_reasoning_length:
// the encoded payload expands to roughly three quarters of its length once
// decrypted, with a fixed 650-byte framing allowance.
func estimateEncryptedReasoningTokens(item *Item) (int, bool) {
	encrypted := encryptedReasoningContent(item)
	if encrypted == "" {
		return 0, false
	}
	bytes := len(encrypted)*3/4 - 650
	if bytes < 0 {
		bytes = 0
	}
	return compactTokensFromBytes(bytes), true
}

func encryptedReasoningContent(item *Item) string {
	if item == nil {
		return ""
	}
	if encrypted, ok := item.Data["encrypted_content"].(string); ok && strings.TrimSpace(encrypted) != "" {
		return encrypted
	}
	if len(item.Raw) == 0 {
		return ""
	}
	var raw map[string]any
	if json.Unmarshal(item.Raw, &raw) != nil {
		return ""
	}
	encrypted, _ := raw["encrypted_content"].(string)
	if strings.TrimSpace(encrypted) == "" {
		return ""
	}
	return encrypted
}

func isStructuredAgentMessage(item *Item) bool {
	if item == nil || item.Type != "agent_message" || len(item.Raw) == 0 {
		return false
	}
	var raw map[string]any
	if json.Unmarshal(item.Raw, &raw) != nil || strings.TrimSpace(fmt.Sprint(raw["type"])) != "agent_message" {
		return false
	}
	_, hasAuthor := raw["author"]
	_, hasRecipient := raw["recipient"]
	return hasAuthor || hasRecipient
}

func agentMessageWireType(item *Item) string {
	if item == nil || len(item.Raw) == 0 {
		return ""
	}
	var raw map[string]any
	if json.Unmarshal(item.Raw, &raw) != nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(raw["type"]))
}

func isAgentCompletionMessage(item *Item) bool {
	text, ok := firstAgentMessageInputText(item)
	return ok && strings.HasPrefix(text, "Message Type: FINAL_ANSWER\n")
}

// isDescendantProgressMessage reports whether an agent message is a
// descendant-authored progress update ("Message Type: MESSAGE" or
// "Message Type: CHANNEL_POST") that remote compaction v2 should not retain
// (Rust #39176, #47249). Descendant-authored tasks (encrypted NEW_TASK
// payloads) are still retained.
func isDescendantProgressMessage(item *Item) bool {
	author, recipient := agentMessageAuthorRecipient(item)
	if author == "" || recipient == "" || !strings.HasPrefix(author, recipient+"/") {
		return false
	}
	text, ok := firstAgentMessageInputText(item)
	return ok && (strings.HasPrefix(text, "Message Type: MESSAGE\n") ||
		strings.HasPrefix(text, "Message Type: CHANNEL_POST\n"))
}

func agentMessageAuthorRecipient(item *Item) (string, string) {
	if item == nil || len(item.Raw) == 0 {
		return "", ""
	}
	var raw map[string]any
	if json.Unmarshal(item.Raw, &raw) != nil {
		return "", ""
	}
	author, _ := raw["author"].(string)
	recipient, _ := raw["recipient"].(string)
	return author, recipient
}

func firstAgentMessageInputText(item *Item) (string, bool) {
	for index, content := range rawAgentMessageContent(item) {
		if index > 0 {
			break
		}
		block, ok := content.(map[string]any)
		if !ok || strings.TrimSpace(fmt.Sprint(block["type"])) != "input_text" {
			return "", false
		}
		text, ok := block["text"].(string)
		return text, ok
	}
	return "", false
}

func rawAgentMessageContent(item *Item) []any {
	if item == nil || len(item.Raw) == 0 {
		return nil
	}
	var raw map[string]any
	if json.Unmarshal(item.Raw, &raw) != nil {
		return nil
	}
	content, _ := raw["content"].([]any)
	return content
}

func compactHistoryContainsItem(items []Item, candidate Item) bool {
	for _, item := range items {
		if candidate.ID != "" && candidate.ID == item.ID && candidate.Type == item.Type {
			return true
		}
		if candidate.ID == "" && item.ID == "" && candidate.Type == item.Type && candidate.Role == item.Role && candidate.Kind == item.Kind && ItemText(&candidate) == ItemText(&item) && string(candidate.Raw) == string(item.Raw) {
			return true
		}
	}
	return false
}

func requestHistoryForCompaction(request *Request) []Item {
	if request == nil {
		return nil
	}
	history := cloneItems(request.History)
	if request.MaxHistoryTokens > 0 {
		history = TrimHistoryToTokenBudget(history, request.MaxHistoryTokens)
	}
	return history
}

func ItemText(item *Item) string {
	if item == nil {
		return ""
	}
	if strings.TrimSpace(item.Text) != "" {
		return item.Text
	}
	parts := make([]string, 0, len(item.Content))
	for i := range item.Content {
		if strings.TrimSpace(item.Content[i].Text) != "" {
			parts = append(parts, item.Content[i].Text)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	for _, key := range []string{"text", "output", "input", "arguments", "summary"} {
		if text, ok := item.Data[key].(string); ok && strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

func EstimateTokens(items []Item) int {
	total := 0
	for i := range items {
		total += EstimateItemTokens(&items[i])
	}
	return total
}

// IsModelGeneratedItem mirrors Rust history::is_model_generated_item. It
// reports whether the item was produced by the model rather than injected
// locally (for example a persisted user prompt from an interrupted turn).
func IsModelGeneratedItem(item *Item) bool {
	if item == nil {
		return false
	}
	if item.Role == "assistant" {
		return true
	}
	switch item.Type {
	case "reasoning", "function_call", "tool_search_call", "web_search_call",
		"image_generation_call", "custom_tool_call", "local_shell_call",
		"compaction", "context_compaction":
		return true
	}
	return false
}

// ItemsAfterLastModelGeneratedItem mirrors Rust
// history::items_after_last_model_generated_item: the local items recorded
// after the most recent model-generated item. These are not reflected in the
// last server-reported token usage and must be added back when estimating the
// active context.
func ItemsAfterLastModelGeneratedItem(items []Item) []Item {
	last := -1
	for i := range items {
		if IsModelGeneratedItem(&items[i]) {
			last = i
		}
	}
	if last < 0 || last+1 >= len(items) {
		return nil
	}
	return append([]Item(nil), items[last+1:]...)
}

// EstimateActiveContextTokens mirrors Rust Session::get_total_token_usage with
// the session's default reasoning-inclusion state: the last server-reported
// total plus local trailing items plus encrypted reasoning the server did not
// already account for.
func EstimateActiveContextTokens(items []Item, lastTotalTokens int) int {
	return EstimateActiveContextTokensWithServerReasoning(items, lastTotalTokens, false)
}

// EstimateActiveContextTokensWithServerReasoning mirrors Rust
// Session::get_total_token_usage. When the last sampling request reported that
// the server already accounted for reasoning, its total includes every retained
// reasoning item and re-estimating them would double count (Rust #55991).
func EstimateActiveContextTokensWithServerReasoning(items []Item, lastTotalTokens int, serverReasoningIncluded bool) int {
	return EstimateActiveContextTokensWithUsageBoundary(items, lastTotalTokens, serverReasoningIncluded, -1)
}

// ItemsSinceLastUsage mirrors Rust history::items_since_last_usage: history at
// or after the boundary covered by the last usable usage report. A negative
// boundary means persisted history carried no boundary, so the restored-history
// approximation (Rust reset_last_usage_boundary) is used instead: everything
// after the latest model-generated item, or nothing when the model never
// produced an item.
func ItemsSinceLastUsage(items []Item, boundary int) []Item {
	if boundary < 0 {
		return ItemsAfterLastModelGeneratedItem(items)
	}
	if boundary >= len(items) {
		return nil
	}
	return append([]Item(nil), items[boundary:]...)
}

// EstimateActiveContextTokensWithUsageBoundary mirrors Rust
// Session::get_total_token_usage after #58404: only items recorded after the
// last usable usage report are estimated, and reasoning before that boundary
// was already covered. Failed or usage-less responses keep their retained
// output in the estimate until a later usable report covers it. Pass a
// negative boundary for persisted history that did not save one.
func EstimateActiveContextTokensWithUsageBoundary(items []Item, lastTotalTokens int, serverReasoningIncluded bool, boundary int) int {
	if lastTotalTokens < 0 {
		lastTotalTokens = 0
	}
	total := lastTotalTokens + EstimateTokens(ItemsSinceLastUsage(items, boundary))
	if !serverReasoningIncluded {
		total += EstimateNonLastReasoningTokensSinceUsage(items, boundary)
	}
	return total
}

// EstimateNonLastReasoningTokens mirrors Rust
// History::get_non_last_reasoning_items_tokens: encrypted reasoning items before
// the most recent user-turn boundary are not reflected in the last
// server-reported total unless the server says it includes reasoning.
func EstimateNonLastReasoningTokens(items []Item) int {
	return EstimateNonLastReasoningTokensSinceUsage(items, -1)
}

// EstimateNonLastReasoningTokensSinceUsage mirrors Rust
// History::get_non_last_reasoning_items_tokens after #58404: reasoning at or
// after the usage boundary is charged by the trailing-item estimate, so it is
// excluded here to avoid double counting. A negative boundary falls back to the
// whole pre-turn range (restored-history approximation).
func EstimateNonLastReasoningTokensSinceUsage(items []Item, boundary int) int {
	lastBoundary := -1
	for i := range items {
		if compactItemIsUserTurnBoundary(&items[i]) {
			lastBoundary = i
		}
	}
	if lastBoundary <= 0 {
		return 0
	}
	if boundary >= 0 && boundary < lastBoundary {
		lastBoundary = boundary
	}
	total := 0
	for i := 0; i < lastBoundary; i++ {
		item := &items[i]
		if !strings.EqualFold(strings.TrimSpace(item.Type), "reasoning") {
			continue
		}
		if encryptedReasoningContent(item) == "" {
			continue
		}
		total += EstimateItemTokens(item)
	}
	return total
}

// compactItemIsUserTurnBoundary mirrors Rust is_user_turn_boundary for the
// compact package's item view: an agent message or a non-contextual user
// message closes the previous turn.
func compactItemIsUserTurnBoundary(item *Item) bool {
	if item == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(item.Type), "agent_message") {
		return true
	}
	if (strings.EqualFold(strings.TrimSpace(item.Type), "message") || item.Type == "user_message") && strings.TrimSpace(item.Role) == "user" {
		if item.Kind == "compaction_summary" || strings.HasPrefix(strings.TrimSpace(ItemText(item)), SummaryPrefix+"\n") {
			return false
		}
		return compactedUserMessageKind(item) == eventmap.TurnUserMessage
	}
	return false
}

func EstimateTextTokens(text string) int {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	tokens := 0
	segmentRunes := 0
	flushSegment := func() {
		if segmentRunes == 0 {
			return
		}
		if segmentRunes <= 12 {
			tokens++
		} else {
			// Preserve the historical one-token-per-word estimate for ordinary
			// Latin text, but do not let long unbroken content look artificially
			// cheap (for example minified data or a base64-like payload).
			tokens += (segmentRunes + 3) / 4
		}
		segmentRunes = 0
	}
	for _, value := range text {
		switch {
		case unicode.IsSpace(value):
			flushSegment()
		case unicode.In(value, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul):
			flushSegment()
			tokens++
		case unicode.IsPunct(value) || unicode.IsSymbol(value):
			flushSegment()
			tokens++
		default:
			segmentRunes++
		}
	}
	flushSegment()
	return tokens
}

func TrimHistoryToTokenBudget(items []Item, maxTokens int) []Item {
	if maxTokens <= 0 {
		return nil
	}
	selected := make([]Item, 0, len(items))
	used := 0
	for i := len(items) - 1; i >= 0; i-- {
		cost := EstimateItemTokens(&items[i])
		if cost == 0 {
			cost = 1
		}
		if used+cost > maxTokens && len(selected) > 0 {
			break
		}
		if used+cost > maxTokens {
			if isStructuredAgentMessage(&items[i]) {
				continue
			}
			item, ok := trimItemToTokenBudget(items[i], maxTokens-used)
			if !ok {
				break
			}
			selected = append(selected, item)
			break
		}
		selected = append(selected, items[i])
		used += cost
	}
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	return cloneItems(selected)
}

// trimItemToTokenBudget mirrors Rust's truncate_message_text_to_token_budget:
// content parts and their positional classifications are truncated together,
// non-text parts remain available, and the surrounding passthrough metadata is
// left intact. Legacy messages without classifications are annotated unknown.
func trimItemToTokenBudget(item Item, maxTokens int) (Item, bool) {
	trimmed := item
	trimmed.Raw = nil
	trimmed.Data = cloneItemData(item.Data)
	if trimmed.Data == nil {
		trimmed.Data = map[string]any{}
	}
	if len(item.Content) == 0 {
		trimmed.Text = truncateTextToTokens(ItemText(&item), maxTokens)
		if trimmed.Text == "" {
			return Item{}, false
		}
		trimmed.Data["content_item_kinds"] = []string{unknownContentKind}
		return trimmed, true
	}

	kinds := contentItemKinds(item.Data)
	retained := make([]ContentPart, 0, len(item.Content))
	retainedKinds := make([]string, 0, len(item.Content))
	remaining := maxTokens
	for index, part := range item.Content {
		kind := kindAt(kinds, index)
		if !contentPartIsText(part) && !isRetainedImagePart(part) {
			retained = append(retained, part)
			retainedKinds = append(retainedKinds, kind)
			continue
		}
		if !contentPartIsText(part) || remaining == 0 {
			if !contentPartIsText(part) {
				retained = append(retained, part)
				retainedKinds = append(retainedKinds, kind)
			}
			continue
		}
		tokens := EstimateTextTokens(part.Text)
		if tokens <= remaining {
			retained = append(retained, part)
			retainedKinds = append(retainedKinds, kind)
			remaining -= tokens
			continue
		}
		parts, partKinds := truncateUserTextParts([]ContentPart{part}, []string{kind}, remaining)
		retained = append(retained, parts...)
		retainedKinds = append(retainedKinds, partKinds...)
		remaining = 0
	}
	trimmed.Content = retained
	trimmed.Text = retainedMessageText(retained)
	trimmed.Data["content_item_kinds"] = retainedKinds
	if len(retained) == 0 {
		return Item{}, false
	}
	return trimmed, true
}

type WindowIDs struct {
	FirstWindowID    string
	PreviousWindowID string
	WindowID         string
}

type WindowSnapshot struct {
	PrefillInputTokens *int
}

type Window struct {
	mu                           sync.Mutex
	number                       uint64
	ids                          WindowIDs
	newContextWindowRequested    bool
	prefillInputTokens           *int
	prefillServerObserved        bool
	tokenBudgetReminderDelivered bool
	autoCompactFallbackDelivered bool
	nextID                       func() string
}

func NewWindow(threadID string) *Window {
	// Rust #59354: context window identity uses the shared UUIDv7 allocator.
	// threadID remains an argument for source compatibility with callers that
	// used to derive display-only ids from it.
	_ = threadID
	id := protocol.NewContextWindowID().String()
	return &Window{
		ids: WindowIDs{
			FirstWindowID: id,
			WindowID:      id,
		},
		nextID: func() string { return protocol.NewContextWindowID().String() },
	}
}

func NewWindowWithIDs(ids WindowIDs) *Window {
	if ids.FirstWindowID == "" {
		ids.FirstWindowID = ids.WindowID
	}
	return &Window{ids: ids, nextID: func() string { return protocol.NewContextWindowID().String() }}
}

func (w *Window) SetIDGenerator(next func() string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if next == nil {
		return
	}
	w.nextID = next
}

func (w *Window) Number() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.number
}

func (w *Window) IDs() WindowIDs {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ids
}

func (w *Window) Restore(number uint64, ids WindowIDs) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.number = number
	if ids.FirstWindowID == "" {
		ids.FirstWindowID = ids.WindowID
	}
	w.ids = ids
}

func (w *Window) Advance() (uint64, WindowIDs) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.number++
	w.ids.PreviousWindowID = w.ids.WindowID
	w.ids.WindowID = w.nextID()
	w.newContextWindowRequested = false
	w.tokenBudgetReminderDelivered = false
	w.autoCompactFallbackDelivered = false
	return w.number, w.ids
}

func (w *Window) ClaimAutoCompactFallback() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.autoCompactFallbackDelivered {
		return false
	}
	w.autoCompactFallbackDelivered = true
	return true
}

func (w *Window) ClaimTokenBudgetReminder() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tokenBudgetReminderDelivered {
		return false
	}
	w.tokenBudgetReminderDelivered = true
	return true
}

func (w *Window) RequestNewContextWindow() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.newContextWindowRequested = true
}

func (w *Window) TakeNewContextWindowRequest() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	requested := w.newContextWindowRequested
	w.newContextWindowRequested = false
	return requested
}

func (w *Window) ClearPrefill() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prefillInputTokens = nil
	w.prefillServerObserved = false
}

func (w *Window) SetEstimatedPrefill(tokens int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.prefillServerObserved {
		return
	}
	value := maxInt(tokens, 0)
	w.prefillInputTokens = &value
}

func (w *Window) EnsureServerObservedPrefill(inputTokens int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.prefillServerObserved {
		return
	}
	value := maxInt(inputTokens, 0)
	w.prefillInputTokens = &value
	w.prefillServerObserved = true
}

func (w *Window) Snapshot() WindowSnapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	return WindowSnapshot{PrefillInputTokens: cloneIntPtr(w.prefillInputTokens)}
}

func lastUserMessages(history []Item, count int) []Item {
	if count <= 0 {
		return nil
	}
	var selected []Item
	for i := len(history) - 1; i >= 0 && len(selected) < count; i-- {
		if history[i].Role == "user" && compactedUserMessageKind(&history[i]) == eventmap.TurnUserMessage {
			selected = append(selected, history[i])
		}
	}
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	return selected
}

// retainedUserMessagesForLocalCompaction mirrors Rust's
// `build_compacted_history_with_limit` (#48115): user messages are selected
// newest first under one shared token budget.
//
// A text-only message that fits keeps its exact content parts and annotations, so
// a multipart prompt survives compaction unchanged. A message that does not fit,
// or that carries media, is rebuilt from its text parts - media is never carried
// into the replacement history, and a message whose parts were all media keeps an
// empty text part instead of its wrapper labels - and ends the selection, so older
// messages are dropped rather than truncated.
func retainedUserMessagesForLocalCompaction(items []Item, maxTokens int) []Item {
	selected := selectLocalUserMessages(items, maxTokens, nil)
	return itemsFromPositions(items, selected)
}

// selectLocalUserMessages adds the retained user messages to the already
// selected positions. Rust #61344 `build_compacted_history_with_limit` skips a
// message that an explicit retention decision already selected, charging its
// tokens against the user-message budget instead of inserting it twice.
func selectLocalUserMessages(items []Item, maxTokens int, selected map[int]Item) map[int]Item {
	if selected == nil {
		selected = map[int]Item{}
	}
	if maxTokens <= 0 {
		return selected
	}
	type candidate struct {
		position int
		item     Item
	}
	candidates := make([]candidate, 0, len(items))
	for position, item := range items {
		if item.Role != "user" || item.Kind == "compaction_summary" {
			continue
		}
		if compactedUserMessageKind(&item) != eventmap.TurnUserMessage {
			continue
		}
		if !ShouldKeepCompactedHistoryItem(item) {
			continue
		}
		candidates = append(candidates, candidate{position: position, item: item})
	}

	remaining := maxTokens
	for index := len(candidates) - 1; index >= 0; index-- {
		if remaining <= 0 {
			break
		}
		candidate := candidates[index]
		item := candidate.item
		tokens := max(1, EstimateItemTokens(&item))
		if _, already := selected[candidate.position]; already {
			// Rust #62677: an explicitly pinned message was already selected and
			// does not spend the optional user-message budget.
			continue
		}
		if tokens <= remaining && contentPartsAreText(item.Content) {
			// Rust #65739 clears transcript evidence for every message retained
			// through this budget because media is never carried into the
			// replacement history.
			selected[candidate.position] = ItemWithoutAudioTranscripts(item)
			remaining -= tokens
			continue
		}
		// Rebuild the message from its original text parts so every retained
		// slice keeps its positional classification and the head/tail
		// truncation is applied to the parts together; discarded media is never
		// carried over (Rust #53831 `build_compacted_history_with_limit`).
		fallback := item
		fallback.Raw = nil
		parts, kinds := compactedUserTextParts(item)
		if len(parts) == 0 {
			// Rust pushes an empty-text part with an unknown classification when no
			// text part survives (`compact.rs:779-787`), so a message that carried only
			// media keeps no wrapper label as user text. Only the legacy flattened
			// shape - text with no content parts, produced by an earlier rollout edit -
			// still falls back to the flat item text.
			text := ""
			if len(item.Content) == 0 {
				text = ItemText(&item)
			}
			parts = []ContentPart{{Type: "input_text", Text: text}}
			kinds = []string{unknownContentKind}
		}
		parts, kinds = truncateUserTextParts(parts, kinds, remaining)
		fallback.Content = parts
		fallback.Text = strings.Join(partTexts(parts), "\n")
		fallback.Data = cloneItemData(item.Data)
		if fallback.Data == nil {
			fallback.Data = map[string]any{}
		}
		fallback.Data["content_item_kinds"] = kinds
		// Rust #65739: discarded uploaded audio takes its transcript evidence
		// with it.
		ClearAudioTranscripts(&fallback)
		if tokens > remaining {
			markRetainedSourcesIncomplete(&fallback)
		}
		selected[candidate.position] = fallback
		break
	}
	return selected
}

// unknownContentKind is the classification a retained slice or a generated
// truncation notice carries when no producer annotated it (Rust's
// `ContentItemKind("unknown")`).
const unknownContentKind = "unknown"

// compactedUserTextParts rebuilds a user message from its original text parts,
// keeping each part's positional classification and dropping media, so a
// shortened message stops flattening several producers into one part (Rust
// #53831 `build_compacted_history_with_limit`).
func compactedUserTextParts(item Item) ([]ContentPart, []string) {
	kinds := contentItemKinds(item.Data)
	parts := make([]ContentPart, 0, len(item.Content))
	partKinds := make([]string, 0, len(item.Content))
	for _, index := range eventmap.UserInputPartIndices(eventmapContentItems(item.Content)) {
		part := item.Content[index]
		if !contentPartIsText(part) {
			continue
		}
		parts = append(parts, ContentPart{Type: part.Type, Text: part.Text})
		partKinds = append(partKinds, kindAt(kinds, index))
	}
	return parts, partKinds
}

// truncateUserTextParts applies the planned head/tail truncation to the retained
// text parts together: slices keep the classification of the part they came from
// and the generated notice becomes its own part (Rust
// `codex_context_fragments::truncate_annotated_text`).
func truncateUserTextParts(parts []ContentPart, kinds []string, maxTokens int) ([]ContentPart, []string) {
	combined := ""
	for _, part := range parts {
		combined += part.Text
	}
	truncation := utils.PlanTokenTruncation(combined, maxTokens)
	if truncation == nil {
		return parts, kinds
	}
	truncatedParts := make([]ContentPart, 0, len(parts)+2)
	truncatedKinds := make([]string, 0, len(parts)+2)
	noticePending := true
	offset := 0
	for index, part := range parts {
		length := len(part.Text)
		start := offset
		offset += length
		if offset <= truncation.RemovedStart || start >= truncation.RemovedEnd {
			truncatedParts = append(truncatedParts, part)
			truncatedKinds = append(truncatedKinds, kinds[index])
			continue
		}
		prefixEnd := truncation.RemovedStart - start
		if prefixEnd < 0 {
			prefixEnd = 0
		}
		suffixStart := truncation.RemovedEnd - start
		if suffixStart > length {
			suffixStart = length
		}
		if suffixStart < 0 {
			suffixStart = 0
		}
		if prefixEnd > 0 {
			truncatedParts = append(truncatedParts, ContentPart{Type: part.Type, Text: part.Text[:prefixEnd]})
			truncatedKinds = append(truncatedKinds, kinds[index])
		}
		if noticePending {
			truncatedParts = append(truncatedParts, ContentPart{Type: "input_text", Text: truncation.Marker})
			truncatedKinds = append(truncatedKinds, unknownContentKind)
			noticePending = false
		}
		if suffixStart < length {
			truncatedParts = append(truncatedParts, ContentPart{Type: part.Type, Text: part.Text[suffixStart:]})
			truncatedKinds = append(truncatedKinds, kinds[index])
		}
	}
	return truncatedParts, truncatedKinds
}

// markRetainedSourcesIncomplete mirrors Rust's
// `CodexHarnessMetadata::mark_retained_sources_incomplete` call in
// `build_compacted_history_with_limit`: a shortened message no longer proves
// delivery of a complete original.
func markRetainedSourcesIncomplete(item *Item) {
	if item == nil || item.Data == nil {
		return
	}
	raw, ok := item.Data["harness_metadata"]
	if !ok {
		return
	}
	var metadata retainedctx.HarnessMetadata
	var unknown map[string]json.RawMessage
	switch value := raw.(type) {
	case json.RawMessage:
		if json.Unmarshal(value, &metadata) != nil || json.Unmarshal(value, &unknown) != nil {
			return
		}
	case string:
		if strings.TrimSpace(value) == "" || json.Unmarshal([]byte(value), &metadata) != nil || json.Unmarshal([]byte(value), &unknown) != nil {
			return
		}
	case map[string]any:
		encoded, err := json.Marshal(value)
		if err != nil || json.Unmarshal(encoded, &metadata) != nil || json.Unmarshal(encoded, &unknown) != nil {
			return
		}
	default:
		return
	}
	metadata.MarkRetainedSourcesIncomplete()
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return
	}
	known := map[string]json.RawMessage{}
	if json.Unmarshal(encoded, &known) != nil {
		return
	}
	// Harness metadata is a shared sidecar: audio transcript slots and other
	// newer fields must survive a completeness update even when this Go
	// HarnessMetadata projection does not model them.
	for key, value := range unknown {
		switch key {
		case "retained_source", "guardian_sources", "guardian_sender_source", "guardian_retained_omissions", "guardian_source_order_guidance":
			// These are owned by HarnessMetadata.MarkRetainedSourcesIncomplete;
			// an omitted known field means the marker cleared it.
		default:
			if _, present := known[key]; !present {
				known[key] = value
			}
		}
	}
	merged, err := json.Marshal(known)
	if err != nil {
		return
	}
	item.Data["harness_metadata"] = json.RawMessage(merged)
}

// contentItemKinds returns the positional classifications an item was annotated
// with (Rust's `internal_chat_message_metadata_passthrough.content_item_kinds`).
func contentItemKinds(data map[string]any) []string {
	if data == nil {
		return nil
	}
	switch value := data["content_item_kinds"].(type) {
	case []string:
		return value
	case []any:
		kinds := make([]string, 0, len(value))
		for _, entry := range value {
			if text, ok := entry.(string); ok {
				kinds = append(kinds, text)
			}
		}
		return kinds
	}
	return nil
}

// kindAt returns the classification recorded for a content index, defaulting to
// unknown the way Rust does for a missing historical entry.
func kindAt(kinds []string, index int) string {
	if index >= 0 && index < len(kinds) && strings.TrimSpace(kinds[index]) != "" {
		return kinds[index]
	}
	return unknownContentKind
}

// contentPartIsText reports whether one content part carries text, which is what
// a retained message keeps when it drops media.
func contentPartIsText(part ContentPart) bool {
	switch strings.ToLower(strings.TrimSpace(part.Type)) {
	case "", "text", "input_text", "output_text":
		return part.ImageURL == "" && part.AudioURL == "" && part.FileID == ""
	}
	return false
}

// eventmapContentItems adapts compact content parts to the shared event-mapping
// view so the media wrapper labels are skipped exactly as Rust does.
func eventmapContentItems(parts []ContentPart) []eventmap.ContentItem {
	items := make([]eventmap.ContentItem, len(parts))
	for index := range parts {
		items[index] = eventmap.ContentItem{
			Kind:     eventmap.ContentKind(strings.ToLower(strings.TrimSpace(parts[index].Type))),
			Text:     parts[index].Text,
			ImageURL: parts[index].ImageURL,
		}
	}
	return items
}

// partTexts flattens retained parts for the text view of the message, matching
// ItemText's rule of joining the non-empty parts with newlines.
func partTexts(parts []ContentPart) []string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part.Text) != "" {
			texts = append(texts, part.Text)
		}
	}
	return texts
}

// contentPartsAreText reports whether every content part is text, which is what
// lets a retained message keep its original parts.
func contentPartsAreText(parts []ContentPart) bool {
	for _, part := range parts {
		switch strings.ToLower(strings.TrimSpace(part.Type)) {
		case "", "text", "input_text", "output_text":
		default:
			return false
		}
		if part.ImageURL != "" || part.AudioURL != "" || part.FileID != "" {
			return false
		}
	}
	return true
}

func cloneItemData(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	cloned := make(map[string]any, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

// CloneItems returns a deep copy of the compaction item slice. Callers in
// other packages use it to keep request/retry snapshots independent.
func CloneItems(items []Item) []Item {
	return cloneItems(items)
}

func cloneItems(items []Item) []Item {
	if len(items) == 0 {
		return nil
	}
	cloned := make([]Item, len(items))
	for i := range items {
		cloned[i] = items[i]
		cloned[i].Content = cloneContentParts(items[i].Content)
		cloned[i].Data = cloneAnyMap(items[i].Data)
		cloned[i].Raw = append(json.RawMessage(nil), items[i].Raw...)
	}
	return cloned
}

func cloneContentParts(parts []ContentPart) []ContentPart {
	if parts == nil {
		return nil
	}
	cloned := make([]ContentPart, len(parts))
	for i := range parts {
		cloned[i] = parts[i]
		if parts[i].Detail != nil {
			value := *parts[i].Detail
			cloned[i].Detail = &value
		}
	}
	return cloned
}

func cloneAnyMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	cloned := make(map[string]any, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func truncateTextToTokens(text string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	text = strings.TrimSpace(text)
	if EstimateTextTokens(text) <= maxTokens {
		return text
	}
	runes := []rune(text)
	low, high := 0, len(runes)
	for low < high {
		mid := low + (high-low+1)/2
		if EstimateTextTokens(string(runes[:mid])) <= maxTokens {
			low = mid
		} else {
			high = mid - 1
		}
	}
	return strings.TrimSpace(string(runes[:low]))
}

func cloneIntPtr(value *int) *int {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func maxInt(a int, b int) int {
	if a > b {
		return a
	}
	return b
}

// SelectAlwaysRetainedItems selects explicitly retained items newest-first
// under one shared token budget (Rust #61344 `retained_client_items`). Messages
// may be truncated to the remaining budget; structured items stay whole and
// stop the scan so history order is preserved.
func SelectAlwaysRetainedItems(items []Item, maxTokens int, durations FileAudioDurations) []Item {
	selected := SelectAlwaysRetainedPositions(items, maxTokens, durations)
	return itemsFromPositions(items, selected)
}

// SelectAlwaysRetainedPositions returns the explicitly retained items keyed by
// their original history position (Rust `retained_client_items`).
func SelectAlwaysRetainedPositions(items []Item, maxTokens int, durations FileAudioDurations) map[int]Item {
	return selectRetainedItems(items, IsAlwaysRetained, IsAlwaysRetained, maxTokens, false, durations)
}

// SelectChildRetainedPositions returns the items a spawned agent inherits, keyed
// by their original history position. Both the selection and the tool-exchange
// pairing follow child retention, so an `alwaysInChildren` exchange is admitted
// whole even when the parent keeps it out of later context windows (Rust #62654
// `retained_client_items` with `child_retention` as the pin).
func SelectChildRetainedPositions(items []Item, maxTokens int, durations FileAudioDurations) map[int]Item {
	return selectRetainedItems(items, IsRetainedInChildren, IsRetainedInChildren, maxTokens, false, durations)
}
