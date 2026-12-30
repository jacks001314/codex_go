package appserver

import (
	"codex_go/audiofiles"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"codex_go/codexapi"
	"codex_go/compact"
	contextfrag "codex_go/context"
	"codex_go/install"
	"codex_go/model"
	"codex_go/protocol"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

const defaultRemoteCompactModel = "gpt-5.4-mini"

type compactionResponseWindow struct {
	WindowID        string
	WindowNumber    uint64
	ContextWindowID string
}

func (r *RuntimeRouter) compactionWindowForThread(threadID string) compactionResponseWindow {
	return compactionResponseWindow{
		WindowID:        r.windowIDForThread(threadID),
		WindowNumber:    r.windowNumberForThread(threadID),
		ContextWindowID: r.contextWindowIDForThread(threadID),
	}
}

// compactionImplementationResponses and
// compactionImplementationResponsesV2 are Rust's
// CompactionImplementation wire values. Go supports both the legacy
// Responses prompt/summary mode and the Responses compaction V2
// compaction_trigger/checkpoint mode.
const (
	compactionImplementationResponses   = "responses"
	compactionImplementationResponsesV2 = "responses_compaction_v2"
	remoteCompactionProtocolV2          = "v2"
)

// Compact implements both Responses compaction modes. The legacy mode sends
// the configured summarization prompt and consumes the assistant summary. The
// Rust-compatible V2 mode appends a request-only compaction_trigger and
// installs the single returned compaction checkpoint. Both reject empty
// completions instead of silently treating them as success.

// compactResponsesClientMetadata builds the client metadata a remote compaction
// request carries. Rust builds it from the compaction turn's captured
// TurnMetadataState (`Session::compaction_responses_metadata` ->
// `to_responses_metadata(.., CodexResponsesRequestKind::Compaction)` plus
// `with_window_and_fork_metadata`), so the document keeps the turn's identity,
// lineage, sandbox, analytics and window/fork fields while the request kind
// reports the compaction operation. The captured step settings
// (`model`/`reasoning_effort`) are *not* applied: Rust applies
// `ExecutionMetadata` only on the sampling and MCP paths, so a compaction
// document carries those keys only when the client configured them.
func (r *RuntimeRouter) compactResponsesClientMetadata(record *session.Record, request *compact.Request, compactModel string) map[string]string {
	threadID := ""
	if record != nil {
		threadID = strings.TrimSpace(string(record.ID))
	}
	if request != nil {
		threadID = firstNonEmpty(strings.TrimSpace(request.ThreadID), threadID)
	}
	return r.compactResponsesClientMetadataForWindow(record, request, compactModel, r.compactionWindowForThread(threadID))
}

// compactResponsesClientMetadataForWindow builds compaction metadata from the
// window captured with the request rather than the thread's current window.
func (r *RuntimeRouter) compactResponsesClientMetadataForWindow(record *session.Record, request *compact.Request, compactModel string, window compactionResponseWindow) map[string]string {
	if r == nil {
		return nil
	}
	threadID := ""
	cwd := ""
	if record != nil {
		threadID = strings.TrimSpace(string(record.ID))
		cwd = strings.TrimSpace(record.Metadata.CWD)
	}
	turnID := ""
	if request != nil {
		threadID = firstNonEmpty(strings.TrimSpace(request.ThreadID), threadID)
		turnID = strings.TrimSpace(request.TurnID)
	}
	if threadID == "" {
		return nil
	}
	active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
	var params *turn.TurnStartParams
	startedAtMS := int64(0)
	if active != nil {
		params = active.Params
		startedAtMS = active.StartedAtMS
	}
	if params == nil {
		params = &turn.TurnStartParams{ThreadID: threadID, CWD: cwd}
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		cfg = nil
	}
	installationID := ""
	if r.services.Config != nil {
		if codexHome := strings.TrimSpace(r.services.Config.CodexHome()); codexHome != "" {
			if id, idErr := install.ResolveInstallationID(codexHome); idErr == nil {
				installationID = id
			}
		}
	}
	lineage := r.responsesMetadataLineage(threadID)
	turnModel := ""
	var autoReviewEnabled *bool
	nodeReplAutoReviewRequired := false
	nodeReplDisabled := false
	sandboxMode := ""
	var extraMetadata map[string]string
	var responsesAPIMetadata map[string]string
	if cfg != nil {
		turnModel = stringConfigValue(cfg, "model")
		autoReviewEnabled = autoReviewEnabledForTurn(cfg, params)
		if turnModel != "" {
			if info := r.modelInfoForRuntimeWithConfig(turnModel, cfg); info != nil {
				nodeReplAutoReviewRequired = info.ComputerUseReviewRequired()
				nodeReplDisabled = info.NodeReplDisabled
			}
		}
		sandboxCWD := firstNonEmpty(turnCWD(params), cwd, r.services.DefaultCWD)
		if profile, profileErr := turnSandboxPermissionProfile(cfg, sandboxCWD, params); profileErr == nil {
			sandboxMode = permissionProfilePolicyTag(profile, sandboxCWD)
		}
		extraMetadata = cfg.ResponsesAPIClientMetadata()
		responsesAPIMetadata = cfg.ResponsesAPIMetadata()
	}
	extraMetadata = turn.MergeClientMetadata(extraMetadata, params.ResponsesAPIMetadata)
	parentTurnID := strings.TrimSpace(params.ParentTurnID)
	rootTurnID := strings.TrimSpace(params.RootTurnID)
	rootTurnID = effectiveRootTurnID(rootTurnID, turnID, parentTurnID, lineage.SubagentHeader)
	var compaction *codexapi.ClientCompactionMetadata
	if request != nil {
		compaction = &codexapi.ClientCompactionMetadata{
			Trigger:        string(request.Trigger),
			Reason:         string(request.Reason),
			Implementation: compactionImplementationResponses,
			Phase:          string(request.Phase),
		}
	}
	if request != nil && request.RemoteProtocol == compact.RemoteCompactionV2 {
		compaction.Implementation = compactionImplementationResponsesV2
	}
	clientMetadata := turn.BuildResponsesClientMetadata(&turn.ResponsesClientMetadataOptions{
		InstallationID:             installationID,
		SessionID:                  firstNonEmpty(lineage.SessionID, threadID),
		ThreadID:                   threadID,
		TurnID:                     turnID,
		WindowID:                   window.WindowID,
		ContextWindowID:            window.ContextWindowID,
		WindowNumber:               uint64PtrAppserver(window.WindowNumber),
		RequestKind:                codexapi.ClientRequestCompaction,
		Compaction:                 compaction,
		ForkedFromThreadID:         lineage.ForkedFromThreadID,
		ForkedFromOrdinalExclusive: lineage.ForkedFromOrdinalExclusive,
		ParentThreadID:             lineage.ParentThreadID,
		ParentTurnID:               parentTurnID,
		RootTurnID:                 rootTurnID,
		SubagentHeader:             lineage.SubagentHeader,
		SubagentKind:               lineage.SubagentKind,
		ThreadSource:               lineage.ThreadSource,
		TurnTrigger:                params.TurnTrigger,
		SandboxMode:                sandboxMode,
		AgentName:                  r.agentNameForThread(threadID),
		AutoReviewEnabled:          autoReviewEnabled,
		NodeReplAutoReviewRequired: &nodeReplAutoReviewRequired,
		NodeReplDisabled:           &nodeReplDisabled,
		AnalyticsEnabled:           r.analyticsEnabledOptionForThread(threadID),
		Extra:                      extraMetadata,
		ResponsesAPIMetadata:       responsesAPIMetadata,
		HistoryIngestRequested:     r.historyIngestRequestedForTurn(cfg, params),
		StartedAtMS:                startedAtMS,
		UseResponsesLite:           r.modelUsesResponsesLite(compactModel),
	})
	// Rust #45248 attaches the finalized tool inventory of the issuing step's
	// router to the compaction request's turn-metadata document.
	if active != nil && active.Runtime != nil {
		clientMetadata = attachToolInventoryToCompactionMetadata(clientMetadata, active.Runtime.ToolNamespacesInfo())
	}
	return clientMetadata
}

// attachToolInventoryToCompactionMetadata writes the issuing step's finalized
// tool inventory into the Responses turn-metadata document (Rust
// `responses_metadata.tool_namespaces_info`). A document without a turn
// metadata payload or an empty inventory is left untouched.
func attachToolInventoryToCompactionMetadata(clientMetadata map[string]string, inventory tool.ToolNamespacesInfo) map[string]string {
	if len(clientMetadata) == 0 || len(inventory) == 0 {
		return clientMetadata
	}
	raw := strings.TrimSpace(clientMetadata[codexapi.ClientCodexTurnMetadataHeader])
	if raw == "" {
		return clientMetadata
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(raw), &document); err != nil || document == nil {
		return clientMetadata
	}
	document[codexapi.ToolNamespacesInfoKey] = inventory
	encoded, err := json.Marshal(document)
	if err != nil {
		return clientMetadata
	}
	clientMetadata[codexapi.ClientCodexTurnMetadataHeader] = string(encoded)
	return clientMetadata
}

// remoteCompactServiceTierForRecord resolves the service tier for a remote
// compaction request. A subagent thread follows its root thread's tier; for any
// thread the model-support check is applied so an unsupported tier is dropped
// (mirrors Rust step_context.settings.service_tier under #41308).
func (r *RuntimeRouter) remoteCompactServiceTierForRecord(record *session.Record) string {
	if record == nil {
		return ""
	}
	serviceTier := strings.TrimSpace(record.Metadata.ServiceTier)
	if record.ParentThreadID != "" {
		if rootTier := r.subagentRootServiceTier(string(record.ID)); rootTier != "" {
			serviceTier = rootTier
		}
	}
	if serviceTier == "" {
		return ""
	}
	compactModel := firstNonEmpty(record.Metadata.Model, defaultRemoteCompactModel)
	if info := r.modelInfoForRuntime(compactModel); info != nil {
		return model.ServiceTierForRequest(info, serviceTier)
	}
	return ""
}

type agentCompactRunner struct {
	agent       model.AgentRunner
	model       string
	providerID  string
	serviceTier string
	modelHash   string
	// effort is the pinned request effort for the compaction model when
	// reasoning-effort overrides apply (Rust #43796).
	effort string
	// cyberAccessProgram is the model/program pair the attempt must keep
	// (Rust `Prompt.cyber_access_program`, #48224): the previous turn's program
	// for a previous-model compaction, otherwise the current turn's selection.
	cyberAccessProgram string
	// promptCacheTTL is the compaction turn's minimum prompt-cache lifetime
	// (Rust turn_context.prompt_cache_ttl, #59480).
	promptCacheTTL string
	// requestCountry is the trusted host country captured by the step that
	// issued the compaction (Rust #61535 compaction_responses_metadata). The
	// zero value omits the field.
	requestCountry protocol.RequestCountry
	// samplingKind labels the compaction's Pre/PostModelRequest hook pairs
	// (Rust #61562): foreground or background compaction.
	samplingKind model.SamplingKind
	// onModelRequest observes the compaction request's hook lifecycle. Rust
	// pairs the hooks per compaction attempt with the compaction kind.
	onModelRequest model.ModelRequestHook
	// clientMetadata is the compaction turn's Responses client metadata
	// (Rust `Session::compaction_responses_metadata`): the turn-metadata
	// document reports the compaction request kind and the turn's identity.
	clientMetadata map[string]string
	// sessionID is the thread's Responses session identity, which differs from
	// the thread id for host-owned internal sessions (Rust #39994).
	sessionID string
	// executedToolCalls is the thread's executed-tool-call recorder; Rust
	// #46044 attaches the recorded Code Mode inventory to compaction prompts.
	executedToolCalls *turn.ExecutedToolCallRecorder
	// executedToolCallMetadataEnabled mirrors the session's
	// `executed_tool_call_metadata` feature: disabled capture strips direct
	// records from the compaction prompt instead of attaching.
	executedToolCallMetadataEnabled bool
	// incrementalTools reports that this route lays out tool declarations in
	// history (Rust #59832). Compaction then keeps the recorded declarations as
	// the prompt's tool source instead of re-declaring the catalog.
	incrementalTools bool
	// hostedTools keeps hosted declarations that must stay top-level while the
	// catalog lives in history; Rust #59832 only needs hosted web search here.
	hostedTools []any
	// outputSchema preserves the turn's final-answer schema in the compaction
	// request's text.format so the cached output-format prefix stays stable
	// (Rust #63320). outputSchemaStrict is false for basic session sources,
	// whose guardian verdict format is non-strict. Legacy models that summarize
	// on the final channel drop the schema (Rust #63381).
	outputSchema       any
	outputSchemaStrict *bool
	// remoteProtocol selects the Responses compaction protocol. Empty/default is
	// the legacy assistant-summary Responses path (local model compaction);
	// "v2" sends a compaction_trigger and expects one encrypted compaction item.
	remoteProtocol string
	// betaFeaturesHeader mirrors Rust build_model_client_beta_features_header.
	betaFeaturesHeader string
	// instructions is the session/model base instructions carried on the
	// compaction prompt (Rust Prompt.base_instructions).
	instructions string
	// featureSettings is the turn's resolved Features map for V2 retention.
	featureSettings map[string]bool
	// audioBudgetEnabled mirrors Rust compact_audio::applies: OpenAI provider
	// plus an audio-capable selected model.
	audioBudgetEnabled bool
	// proactiveAudioTrimmingEnabled mirrors Rust #70200: proactive trimming of
	// private compaction input is separate from retrying a provider combined
	// limit rejection.
	proactiveAudioTrimmingEnabled bool
	// fileAudioDurations respects measured uploaded-audio durations while
	// retaining V2 history.
	fileAudioDurations compact.FileAudioDurations
	// unavailableAudioLookup returns uploaded audio IDs that can no longer be
	// resolved. It is set by compactRunnerForRecord from the attachment store.
	unavailableAudioLookup func([]string) []string
	// activeContextIDs lists live additional-context response-item IDs. Rust
	// ActiveInputContext keeps these items whole outside the shared budget.
	activeContextIDs []string
	// onRateLimits mirrors Rust compaction drain_to_completed: each
	// codex.rate_limits/header snapshot updates the session and emits
	// token_count immediately.
	onRateLimits func(*model.ResponsesRateLimitSnapshot)
}

// legacyCompactionModel reports whether a model family emits its compaction
// summary on the final channel, where the turn's final-answer schema would
// constrain the summary (Rust #63381). Bedrock serves the same models with an
// `openai.` prefix. Other models, including future names, are assumed to have a
// separate summary channel and keep the schema for a stable cached prefix.
func legacyCompactionModel(slug string) bool {
	slug = strings.TrimSpace(slug)
	slug = strings.TrimPrefix(slug, "openai.")
	switch {
	case slug == "gpt-5" || strings.HasPrefix(slug, "gpt-5-"):
		return true
	case slug == "gpt-5.1" || strings.HasPrefix(slug, "gpt-5.1-"):
		return true
	case slug == "gpt-5.2" || strings.HasPrefix(slug, "gpt-5.2-"):
		// GPT-5.2-Codex uses a separate summary channel.
		return !strings.HasPrefix(slug, "gpt-5.2-codex")
	case slug == "gpt-5.4-nano" || strings.HasPrefix(slug, "gpt-5.4-nano-"):
		return true
	}
	return false
}

// compactionOutputSchemaForModel drops the final-answer schema for legacy
// compaction models and keeps it for every other model.
func compactionOutputSchemaForModel(modelSlug string, schema any) any {
	if legacyCompactionModel(modelSlug) {
		return nil
	}
	return schema
}

// baseInstructionsFromCompactHistory mirrors Rust
// BaseInstructionsFragment::text_from_item: the recorded incremental-window
// base instructions fragment, when present, is the authoritative prompt text.
// found distinguishes an absent fragment from one whose text is explicitly
// empty.
func baseInstructionsFromCompactHistory(items []compact.Item) (string, bool) {
	for i := range items {
		text, ok := baseInstructionsTextFromCompactItem(&items[i])
		if ok {
			return text, true
		}
	}
	return "", false
}

// baseInstructionsTextFromCompactItem enforces the Rust wire shape: a message
// whose developer content is exactly one InputText and whose passthrough
// metadata content_item_kinds is exactly ["model.base_instructions"]. An
// explicitly empty text still counts as present.
func baseInstructionsTextFromCompactItem(item *compact.Item) (string, bool) {
	if item == nil || !strings.EqualFold(strings.TrimSpace(item.Type), "message") ||
		!strings.EqualFold(strings.TrimSpace(item.Role), "developer") {
		return "", false
	}
	parts := compactItemContentParts(item)
	if len(parts) != 1 || !strings.EqualFold(strings.TrimSpace(parts[0].Type), "input_text") {
		return "", false
	}
	kinds := compactContentItemKindsFromData(item.Data, item.Raw)
	if len(kinds) != 1 || kinds[0] != session.BaseInstructionsContentKind {
		return "", false
	}
	return parts[0].Text, true
}

// compactItemContentParts preserves the single content part when an item has
// an explicit content slice, falling back to its raw JSON content array.
func compactItemContentParts(item *compact.Item) []compact.ContentPart {
	if item == nil {
		return nil
	}
	if len(item.Content) > 0 {
		return append([]compact.ContentPart(nil), item.Content...)
	}
	if len(item.Raw) == 0 {
		if strings.TrimSpace(item.Text) == "" {
			return nil
		}
		return []compact.ContentPart{{Type: "input_text", Text: item.Text}}
	}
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
	return nil
}

func compactContentItemKindsFromData(data map[string]any, raw json.RawMessage) []string {
	if len(data) > 0 {
		if kinds := compactContentItemKindsFromMap(data); kinds != nil {
			return kinds
		}
	}
	if len(raw) > 0 {
		var object map[string]any
		if json.Unmarshal(raw, &object) == nil {
			return compactContentItemKindsFromMap(object)
		}
	}
	return nil
}

func compactContentItemKindsFromMap(object map[string]any) []string {
	for _, nested := range []string{"internal_chat_message_metadata_passthrough", "metadata"} {
		if mapValue, ok := object[nested].(map[string]any); ok {
			if values, present := compactStringSliceFromMap(mapValue); present {
				return values
			}
		}
	}
	if object == nil {
		return nil
	}
	if values, present := compactStringSliceFromMap(object); present {
		return values
	}
	return nil
}

func compactStringSliceFromMap(object map[string]any) ([]string, bool) {
	for _, key := range []string{"content_item_kinds", "contentItemKinds"} {
		value, ok := object[key]
		if !ok {
			continue
		}
		switch typed := value.(type) {
		case []string:
			return append([]string(nil), typed...), true
		case []any:
			out := make([]string, 0, len(typed))
			for _, entry := range typed {
				text, _ := entry.(string)
				out = append(out, strings.TrimSpace(text))
			}
			return out, true
		}
	}
	return nil, false
}

// filterCompactionTriggerItems removes request-only compaction_trigger items
// from a replayed history before the current attempt appends its own trigger.
// Rust compact_remote_v2_attempt.rs pops the trigger after each attempt so it
// never reaches checkpoint history; a stored or retried input must follow the
// same rule.
func filterCompactionTriggerItems(items []any) []any {
	if len(items) == 0 {
		return items
	}
	filtered := make([]any, 0, len(items))
	for _, item := range items {
		if compactionTriggerInputItem(item) {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func compactionTriggerInputItem(item any) bool {
	switch typed := item.(type) {
	case map[string]any:
		return strings.EqualFold(strings.TrimSpace(stringFromAny(typed["type"])), "compaction_trigger")
	case *model.AgentItem:
		return typed != nil && strings.EqualFold(strings.TrimSpace(typed.Type), "compaction_trigger")
	case model.AgentItem:
		return strings.EqualFold(strings.TrimSpace(typed.Type), "compaction_trigger")
	case json.RawMessage:
		var object map[string]any
		if json.Unmarshal(typed, &object) == nil {
			return strings.EqualFold(strings.TrimSpace(stringFromAny(object["type"])), "compaction_trigger")
		}
	}
	return false
}

func (r *agentCompactRunner) Compact(ctx context.Context, request *compact.Request) (*compact.Result, error) {
	if r == nil || r.agent == nil {
		return nil, errors.New("compaction agent runner is unavailable")
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	return r.compactWithAudioRetry(ctx, request)
}

func (r *agentCompactRunner) compactWithAudioRetry(ctx context.Context, request *compact.Request) (*compact.Result, error) {
	requestCopy := *request
	history := compactItemsForRemoteRequest(&requestCopy)
	// Rust compact_remote_v2_attempt order: preflight expired uploads, decide
	// whether the original request exceeded the audio budget, keep that original
	// pair for a later file retry, and only then apply unavailable projection and
	// proactive trimming to the private compaction input.
	unavailable := map[string]struct{}{}
	if ids := compactItemAudioFileIDs(history); len(ids) > 0 && r.unavailableAudioLookup != nil {
		for _, id := range r.unavailableAudioLookup(ids) {
			if id = strings.TrimSpace(id); id != "" {
				unavailable[id] = struct{}{}
			}
		}
	}
	budgetAudio := r.audioBudgetAppliesForCompaction()
	var durations compact.FileAudioDurations
	if budgetAudio && r.proactiveAudioTrimmingEnabled {
		durations = r.fileAudioDurations
	}
	var overBudget bool
	if durations != nil {
		overBudget = compact.RequestExceedsAudioBudget(history, durations)
	}
	var untrimmed []compact.Item
	var untrimmedReady bool
	if overBudget && historyHasFileAudio(history) {
		untrimmed = compact.CloneItems(history)
		untrimmedReady = true
	}
	history = projectCompactionAudio(history, unavailable, durations, overBudget)
	retries := 0
	fileRetries := 0
	for {
		result, err := r.compactAttempt(ctx, &requestCopy, history, retries > 0)
		if err == nil {
			return result, nil
		}
		if !budgetAudio {
			return nil, err
		}
		if audiofiles.IsCombinedAudioTooLarge(err) {
			if !untrimmedReady && fileRetries == 0 && countAudioParts(history) > 0 {
				untrimmed = compact.CloneItems(history)
				untrimmedReady = true
			}
			if retries >= 3 || countAudioParts(history) < 2 {
				return nil, err
			}
			updated, ok := trimOldestAudioForCompaction(history, &requestCopy)
			if !ok {
				return nil, err
			}
			history = updated
			retries++
			continue
		}
		if fileRetries == 0 {
			if rejectedID, ok := compactionRejectedAudioID(history, err); ok {
				fileRetries++
				unavailable[strings.TrimSpace(rejectedID)] = struct{}{}
				if untrimmedReady {
					history = compact.CloneItems(untrimmed)
					untrimmedReady = false
				}
				history = projectCompactionAudio(history, unavailable, durations, true)
				continue
			}
		}
		return nil, err
	}
}

func historyHasFileAudio(history []compact.Item) bool {
	for _, item := range history {
		for _, part := range compact.ContentPartsForItem(item) {
			kind := strings.ToLower(strings.TrimSpace(part.Type))
			if (kind == "input_audio" || kind == "audio") && strings.TrimSpace(part.FileID) != "" && strings.TrimSpace(part.AudioURL) == "" {
				return true
			}
		}
	}
	return false
}

// projectCompactionAudio mirrors Rust project_compaction_audio: unavailable
// file projection applies first, then proactive audio trimming over the
// resulting compaction input.
func projectCompactionAudio(history []compact.Item, unavailable map[string]struct{}, durations compact.FileAudioDurations, trim bool) []compact.Item {
	out := history
	if len(unavailable) > 0 {
		rejected := audiofiles.RejectedSet{}
		for id := range unavailable {
			if id = strings.TrimSpace(id); id != "" {
				rejected[id] = struct{}{}
			}
		}
		out = compactHistoryWithoutFileAudio(out, rejected)
	}
	if durations != nil && len(durations) > 0 {
		edits := compact.ExcessAudio(out, durations, func(int) bool { return false })
		if len(edits) > 0 {
			out = compact.ApplyAudioEdits(out, edits)
		}
	}
	return out
}

func (r *agentCompactRunner) audioBudgetAppliesForCompaction() bool {
	return r != nil && r.audioBudgetEnabled
}

func (r *agentCompactRunner) preTrimCompactionHistory(history []compact.Item, request *compact.Request) []compact.Item {
	if len(history) == 0 {
		return history
	}
	if request != nil && request.MaxHistoryTokens > 0 {
		history = compact.TrimHistoryToTokenBudget(history, request.MaxHistoryTokens)
	}
	if !r.audioBudgetAppliesForCompaction() || !r.proactiveAudioTrimmingEnabled {
		return history
	}
	edits := compact.ExcessAudio(history, r.fileAudioDurations, func(int) bool { return false })
	if len(edits) == 0 {
		return history
	}
	return compact.ApplyAudioEdits(history, edits)
}

func countAudioParts(items []compact.Item) int {
	count := 0
	for i := range items {
		count += len(compact.AudioPartsForItem(items[i]))
	}
	return count
}

// trimOldestAudioForCompaction mirrors Rust compact_audio::retry::retry_compaction:
// find the first submitted item that is not required for the current turn and
// evict its first audio occurrence.
func trimOldestAudioForCompaction(items []compact.Item, request *compact.Request) ([]compact.Item, bool) {
	sampled := compact.MaxSampledThrough(items)
	turnStart := uint64(0)
	if request != nil {
		turnStart = request.HistoryStartSequence
	}
	for i := range items {
		if compact.IsRequiredForTurn(items[i], turnStart, sampled) {
			continue
		}
		parts := compact.AudioPartsForItem(items[i])
		if len(parts) == 0 {
			continue
		}
		return compact.ApplyAudioEdits(items, compact.AudioEdits{i: []int{parts[0]}}), true
	}
	return nil, false
}

func (r *agentCompactRunner) compactAttempt(ctx context.Context, request *compact.Request, history []compact.Item, discardContinuation bool) (*compact.Result, error) {
	if len(history) == 0 {
		history = compactItemsForRemoteRequest(request)
	}
	clientMetadata := cloneStringMap(r.clientMetadata)
	if clientMetadata == nil {
		clientMetadata = map[string]string{}
	}
	if strings.TrimSpace(clientMetadata[codexapi.ClientCodexTurnMetadataHeader]) == "" {
		clientMetadata[codexapi.RequestKindKey] = string(codexapi.ClientRequestCompaction)
		clientMetadata[codexapi.ThreadIDKey] = strings.TrimSpace(request.ThreadID)
		clientMetadata[codexapi.TurnIDKey] = strings.TrimSpace(request.TurnID)
	}
	inputItems := inputItemsFromCompactItems(history)
	if r.executedToolCalls != nil {
		inputItems = r.executedToolCalls.AttachToCompactionPrompt(inputItems, r.executedToolCallMetadataEnabled)
	}
	requestModel := firstNonEmpty(r.model, defaultRemoteCompactModel)
	v2 := strings.EqualFold(strings.TrimSpace(r.remoteProtocol), remoteCompactionProtocolV2)
	prompt := strings.TrimSpace(request.Prompt)
	instructions := r.instructions
	instructionsSpecified := true
	if v2 {
		inputItems = filterCompactionTriggerItems(inputItems)
		inputItems = append(inputItems, map[string]any{"type": "compaction_trigger"})
		prompt = ""
		if r.incrementalTools && model.WindowHasToolDeclarations(inputItems) {
			instructions = ""
		}
	} else if _, fragmentFound := baseInstructionsFromCompactHistory(history); fragmentFound || model.WindowHasToolDeclarations(inputItems) {
		instructions = ""
	}
	streamHandler := func(event *model.ResponsesStreamEvent) {
		if event != nil && event.Kind == model.ResponsesStreamEventRateLimits && event.RateLimit != nil && r.onRateLimits != nil {
			r.onRateLimits(event.RateLimit)
		}
	}
	response, err := r.agent.Run(ctx, &model.AgentRequest{
		StreamHandler: streamHandler, Prompt: prompt, Instructions: instructions,
		InstructionsSpecified: instructionsSpecified, InputItems: inputItems,
		Tools: append([]any(nil), r.hostedTools...), Model: requestModel,
		ProviderID: strings.TrimSpace(r.providerID), BetaFeaturesHeader: strings.TrimSpace(r.betaFeaturesHeader),
		IncrementalTools: r.incrementalTools && model.WindowHasToolDeclarations(inputItems),
		TaskKind:         model.AgentTaskRegular, ThreadID: request.ThreadID, SessionID: r.sessionID,
		TurnID: request.TurnID, Store: false, ClientMetadata: clientMetadata,
		ServiceTier: r.serviceTier, ReasoningEffort: strings.TrimSpace(r.effort),
		CyberAccessProgram: strings.TrimSpace(r.cyberAccessProgram), PromptCacheTTL: strings.TrimSpace(r.promptCacheTTL),
		RequestCountry: r.requestCountry, SamplingKind: r.samplingKind,
		DiscardWebsocketContinuation: discardContinuation,
		OnModelRequest:               r.onModelRequest,
		OutputSchema:                 compactionOutputSchemaForModel(requestModel, r.outputSchema), OutputSchemaStrict: r.outputSchemaStrict,
	})
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, errors.New("compaction agent returned no response")
	}
	usage := compactUsageFromAgentUsage(&response.Usage)
	if v2 {
		checkpoint, err := singleRemoteV2CompactionCheckpoint(response)
		if err != nil {
			return nil, err
		}
		checkpoint.TurnID = firstNonEmpty(checkpoint.TurnID, request.TurnID)
		responseSummary := compactSummaryFromAgentResponse(response)
		if strings.TrimSpace(responseSummary) == "" {
			responseSummary = compactSummaryFromResponseItems(compactResponseItemsFromModel(response.Items))
		}
		newHistory := compact.BuildRemoteV2CompactedHistoryWithOptions(history, checkpoint, compact.RemoteV2HistoryOptions{
			FeatureSettings: r.featureSettings, FileAudioDurations: r.fileAudioDurations, ActiveContextIDs: r.activeContextIDs,
		})
		if len(newHistory) == 0 {
			return nil, errors.New("remote compaction v2 returned an empty replacement history")
		}
		return &compact.Result{Status: compact.StatusCompleted, Request: *request, Summary: responseSummary, NewHistory: newHistory,
			CompletedAt: time.Now().UTC(), Source: compact.SourceRemote, ResponseID: response.ResponseID, Model: response.Model,
			ProviderID: response.ProviderID, CompactionModelHash: r.modelHash, Usage: usage,
			RateLimits: compactRateLimitsFromModel(response.RateLimits), ResponseItems: compactResponseItemsFromModel(response.Items)}, nil
	}
	summary := compactSummaryFromAgentResponse(response)
	if summary == "" {
		return nil, errors.New("compaction completed without an assistant summary")
	}
	newHistory := compact.BuildCompactedHistory(nil, lastUserCompactItems(history, 1), summary)
	stampCompactSummaryTurnID(newHistory, request.TurnID)
	return &compact.Result{Status: compact.StatusCompleted, Request: *request, Summary: summary, NewHistory: newHistory,
		CompletedAt: time.Now().UTC(), Source: compact.SourceRemote, ResponseID: response.ResponseID, Model: response.Model,
		ProviderID: response.ProviderID, CompactionModelHash: r.modelHash, Usage: usage,
		RateLimits: compactRateLimitsFromModel(response.RateLimits), ResponseItems: compactResponseItemsFromModel(response.Items)}, nil
}

// localModelCompactRunner ensures an unsupported-provider compaction still
// sends the configured local summarization prompt through the model, matching
// Rust run_compact_task_inner_impl. It deliberately advertises SourceLocalModel
// so callers can distinguish generated summaries from the string helper.
type localModelCompactRunner struct {
	runner *agentCompactRunner
}

func (r *localModelCompactRunner) Compact(ctx context.Context, request *compact.Request) (*compact.Result, error) {
	if r == nil || r.runner == nil {
		return nil, errors.New("local model compaction runner is unavailable")
	}
	clone := *r.runner
	clone.remoteProtocol = ""
	requestCopy := *request
	// Local model compaction needs the full pre-compaction history to build
	// Rust's retained replacement. Keep the model request trim inside the runner
	// and rebuild NewHistory from the original history.
	result, err := clone.Compact(ctx, &requestCopy)
	if err != nil || result == nil {
		return result, err
	}
	sourceHistory := append([]compact.Item(nil), request.History...)
	result.NewHistory = compact.BuildLocalCompactedHistoryWithOptions(sourceHistory, result.Summary, compact.RemoteV2HistoryOptions{
		FileAudioDurations: clone.fileAudioDurations,
		ActiveContextIDs:   clone.activeContextIDs,
	})
	stampCompactSummaryTurnID(result.NewHistory, request.TurnID)
	result.Source = compact.SourceLocalModel
	return result, nil
}

// stampCompactSummaryTurnID mirrors Rust compact.rs: only the appended summary
// belongs to the compaction turn; retained items keep their own turn IDs.
func stampCompactSummaryTurnID(items []compact.Item, turnID string) {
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

// singleRemoteV2CompactionCheckpoint mirrors Rust collect_compaction_output:
// remote compaction V2 must return exactly one ResponseItem::Compaction. Other
// output items are ignored, and a missing or duplicated checkpoint is a fatal
// error instead of a silent no-op.
func singleRemoteV2CompactionCheckpoint(response *model.AgentResponse) (compact.Item, error) {
	if response == nil {
		return compact.Item{}, errors.New("remote compaction v2 returned no response")
	}
	outputItems := 0
	compactionCount := 0
	var checkpoint compact.Item
	for i := range response.Items {
		item := &response.Items[i]
		outputItems++
		// Rust collect_compaction_output matches ResponseItem::Compaction only.
		if strings.ToLower(strings.TrimSpace(item.Type)) != "compaction" {
			continue
		}
		compactionCount++
		encrypted := firstNonEmpty(
			agentItemString(item.Data, "encrypted_content"),
			agentItemString(item.Data, "encryptedContent"),
		)
		if strings.TrimSpace(encrypted) == "" {
			return compact.Item{}, errors.New("remote compaction v2 returned a compaction item without encrypted_content")
		}
		if compactionCount == 1 {
			checkpoint = compact.NewRemoteV2CompactionCheckpoint(item.ID, encrypted)
		}
	}
	if compactionCount != 1 {
		return compact.Item{}, fmt.Errorf("remote compaction v2 expected exactly one compaction output item, got %d from %d output items", compactionCount, outputItems)
	}
	return checkpoint, nil
}

func agentItemString(data map[string]any, key string) string {
	value, _ := data[key].(string)
	return value
}

// compactSummaryFromAgentResponse extracts the assistant message text a
// remote compaction request returns. Empty assistant messages are ignored, and
// reasoning items never become summaries: their Text can contain raw reasoning
// content even when the public summary is absent. The last non-empty assistant
// message wins, matching Rust's get_last_assistant_message_from_turn.
func compactSummaryFromResponseItems(items []compact.ResponseItem) string {
	for i := len(items) - 1; i >= 0; i-- {
		item := &items[i]
		if !strings.EqualFold(strings.TrimSpace(item.Type), "message") && !strings.EqualFold(strings.TrimSpace(item.Type), "agent_message") {
			continue
		}
		if strings.TrimSpace(item.Role) != "" && !strings.EqualFold(strings.TrimSpace(item.Role), "assistant") {
			continue
		}
		if text := strings.TrimSpace(item.Text); text != "" {
			return text
		}
	}
	return ""
}

func compactSummaryFromAgentResponse(response *model.AgentResponse) string {
	if response == nil {
		return ""
	}
	for i := len(response.Items) - 1; i >= 0; i-- {
		item := &response.Items[i]
		if !compactSummaryAgentItem(item) {
			continue
		}
		if text := strings.TrimSpace(item.Text); text != "" {
			return text
		}
	}
	return strings.TrimSpace(response.Message)
}

func compactSummaryAgentItem(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "", "message", "agent_message":
		return true
	default:
		return false
	}
}

func compactUsageFromAgentUsage(usage *model.AgentUsage) *compact.Usage {
	if usage == nil {
		return nil
	}
	return &compact.Usage{
		InputTokens:           usage.InputTokens,
		CachedInputTokens:     usage.CachedInputTokens,
		CacheWriteInputTokens: usage.CacheWriteInputTokens,
		OutputTokens:          usage.OutputTokens,
		ReasoningOutputTokens: usage.ReasoningOutputTokens,
		TotalTokens:           model.AgentUsageTotalTokens(*usage),
	}
}

func compactItemsForRemoteRequest(request *compact.Request) []compact.Item {
	if request == nil {
		return nil
	}
	history := append([]compact.Item(nil), request.History...)
	if request.MaxHistoryTokens > 0 {
		history = compact.TrimHistoryToTokenBudget(history, request.MaxHistoryTokens)
	}
	return history
}

func inputItemsFromCompactItems(items []compact.Item) []any {
	sessionItems := sessionItemsFromCompactItems(items, time.Now().UTC())
	return session.InputItemsFromItems(sessionItems, &session.HistoryBuildOptions{IncludeToolOutputs: true})
}

func lastUserCompactItems(items []compact.Item, count int) []compact.Item {
	if count <= 0 {
		return nil
	}
	out := make([]compact.Item, 0, count)
	for i := len(items) - 1; i >= 0 && len(out) < count; i-- {
		item := items[i]
		if item.Type == "message" && item.Role == "user" && item.Kind != "compaction_summary" {
			out = append(out, item)
		}
	}
	for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
		out[left], out[right] = out[right], out[left]
	}
	return out
}

// userGoalInstructionText mirrors Rust `UserGoalUpdate::message_text`
// (`codex-rs/core/src/context/user_goal.rs`, #49598). Only a host-annotated goal
// instruction counts: a user message whose single content item is input text
// and whose `internal_chat_message_metadata_passthrough.content_item_kinds`
// names exactly one of the goal kinds. A matching text wrapper alone is not
// enough, and neither is an item with several content kinds.
func userGoalInstructionText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var message struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Metadata struct {
			ContentItemKinds []string `json:"content_item_kinds"`
		} `json:"internal_chat_message_metadata_passthrough"`
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return "", false
	}
	if message.Type != "message" || message.Role != "user" {
		return "", false
	}
	if len(message.Content) != 1 || message.Content[0].Type != "input_text" {
		return "", false
	}
	if len(message.Metadata.ContentItemKinds) != 1 {
		return "", false
	}
	kind := message.Metadata.ContentItemKinds[0]
	if kind != contextfrag.UserGoalContentKind && kind != contextfrag.UserGoalOmittedObjectiveKind {
		return "", false
	}
	return message.Content[0].Text, true
}

// userGoalInstructionIDs mirrors Rust `UserGoalUpdate::message_ids`: the ids of
// the goal instructions a compaction input carries, used as the
// `input_goal_ids` snapshot.
func userGoalInstructionIDs(items []compact.Item) map[string]bool {
	ids := map[string]bool{}
	for i := range items {
		if _, ok := userGoalInstructionText(items[i].Raw); !ok {
			continue
		}
		if id := strings.TrimSpace(items[i].ID); id != "" {
			ids[id] = true
		}
	}
	return ids
}

// retainGoalInstructionsAcrossCompaction mirrors the goal half of Rust
// `Session::replace_compacted_history` (`codex-rs/core/src/session/mod.rs`,
// #49598 `de02016798`): "Goal edits are published outside the running task.
// Keep edits accepted after the compaction input snapshot, in their original
// order, after its replacement."
//
// An edit published while the compaction ran is therefore neither summarized
// nor part of the replacement, so it is appended, in its original order, to the
// replacement unless the compaction input (`inputGoalIDs`) or the replacement
// itself already covers it.
func retainGoalInstructionsAcrossCompaction(replacement []session.Item, live []session.Item, inputGoalIDs map[string]bool) []session.Item {
	if len(live) == 0 {
		return replacement
	}
	replacementIDs := map[string]bool{}
	for i := range replacement {
		if _, ok := userGoalInstructionText(replacement[i].Raw); !ok {
			continue
		}
		if id := strings.TrimSpace(replacement[i].ID); id != "" {
			replacementIDs[id] = true
		}
	}
	var carried []session.Item
	for i := range live {
		item := live[i]
		if _, ok := userGoalInstructionText(item.Raw); !ok {
			continue
		}
		id := strings.TrimSpace(item.ID)
		if id == "" || inputGoalIDs[id] || replacementIDs[id] {
			continue
		}
		carried = append(carried, item)
	}
	if len(carried) == 0 {
		return replacement
	}
	out := make([]session.Item, 0, len(replacement)+len(carried))
	out = append(out, replacement...)
	out = append(out, carried...)
	return out
}

func compactRateLimitsFromModel(values []model.ResponsesRateLimitSnapshot) []compact.RateLimitSnapshot {
	out := make([]compact.RateLimitSnapshot, 0, len(values))
	for i := range values {
		v := values[i]
		snapshot := compact.RateLimitSnapshot{
			LimitID: v.LimitID, LimitName: v.LimitName, NormalModelSlug: v.NormalModelSlug,
			PlanType: v.PlanType, RateLimitReachedType: v.RateLimitReachedType,
		}
		if v.Primary != nil {
			snapshot.Primary = &compact.RateLimitWindow{UsedPercent: v.Primary.UsedPercent, WindowDurationMins: v.Primary.WindowDurationMins, ResetsAt: v.Primary.ResetsAt}
		}
		if v.Secondary != nil {
			snapshot.Secondary = &compact.RateLimitWindow{UsedPercent: v.Secondary.UsedPercent, WindowDurationMins: v.Secondary.WindowDurationMins, ResetsAt: v.Secondary.ResetsAt}
		}
		if v.Credits != nil {
			snapshot.HasCreditsSnapshot = true
			snapshot.HasCredits = v.Credits.HasCredits
			snapshot.CreditsUnlimited = v.Credits.Unlimited
			snapshot.CreditsBalance = v.Credits.Balance
		}
		if v.IndividualLimit != nil {
			snapshot.IndividualLimit = &compact.SpendControlSnapshot{Unit: v.IndividualLimit.Unit, Limit: v.IndividualLimit.Limit, Used: v.IndividualLimit.Used, RemainingPercent: v.IndividualLimit.RemainingPercent, ResetsAt: v.IndividualLimit.ResetsAt}
		}
		snapshot.SpendControlReached = v.SpendControlReached
		out = append(out, snapshot)
	}
	return out
}

func compactResponseItemsFromModel(values []model.AgentItem) []compact.ResponseItem {
	out := make([]compact.ResponseItem, 0, len(values))
	for i := range values {
		v := values[i]
		raw := json.RawMessage(nil)
		if encoded, err := json.Marshal(&v); err == nil {
			raw = encoded
		}
		out = append(out, compact.ResponseItem{ID: v.ID, Type: v.Type, Text: v.Text, Role: v.Role, CallID: v.CallID, Name: v.Name, Arguments: v.Arguments, Input: v.Input, Data: cloneAnyMap(v.Data), Raw: raw})
	}
	return out
}
