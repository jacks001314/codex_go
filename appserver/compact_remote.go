package appserver

import (
	"context"
	"encoding/json"
	"errors"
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

// compactionImplementationResponses is Rust's
// CompactionImplementation::Responses wire value: Go's remote compaction sends
// the compaction prompt through the Responses path (the v2 implementation,
// ResponsesCompactionV2, is not modelled).
const compactionImplementationResponses = "responses"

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

func (r *agentCompactRunner) Compact(ctx context.Context, request *compact.Request) (*compact.Result, error) {
	if r == nil || r.agent == nil {
		return nil, nil
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	clientMetadata := cloneStringMap(r.clientMetadata)
	if clientMetadata == nil {
		clientMetadata = map[string]string{}
	}
	if strings.TrimSpace(clientMetadata[codexapi.ClientCodexTurnMetadataHeader]) == "" {
		// The runner was built without the turn's metadata document, so report
		// the request kind and identity directly. Rust's compaction request
		// kind serializes as "compaction" (CodexResponsesRequestKind::Compaction).
		clientMetadata[codexapi.RequestKindKey] = string(codexapi.ClientRequestCompaction)
		clientMetadata[codexapi.ThreadIDKey] = strings.TrimSpace(request.ThreadID)
		clientMetadata[codexapi.TurnIDKey] = strings.TrimSpace(request.TurnID)
	}
	history := compactItemsForRemoteRequest(request)
	inputItems := inputItemsFromCompactItems(history)
	if r.executedToolCalls != nil {
		inputItems = r.executedToolCalls.AttachToCompactionPrompt(inputItems, r.executedToolCallMetadataEnabled)
	}
	requestModel := firstNonEmpty(r.model, defaultRemoteCompactModel)
	response, err := r.agent.Run(ctx, &model.AgentRequest{
		Prompt:       strings.TrimSpace(request.Prompt),
		Instructions: remoteCompactInstructions(),
		InputItems:   inputItems,
		Tools:        append([]any(nil), r.hostedTools...),
		Model:        requestModel,
		ProviderID:   strings.TrimSpace(r.providerID),
		// Rust #59832: compaction only takes the history layout when the
		// replacement prompt actually carries recorded declarations.
		IncrementalTools: r.incrementalTools && model.WindowHasToolDeclarations(inputItems),
		TaskKind:         model.AgentTaskRegular,
		ThreadID:         request.ThreadID,
		SessionID:        r.sessionID,
		TurnID:           request.TurnID,
		Store:            false,
		ClientMetadata:   clientMetadata,
		ServiceTier:      r.serviceTier,
		ReasoningEffort:  strings.TrimSpace(r.effort),
		// Rust passes the compaction turn's access program into the local prompt
		// (compact.rs) and therefore into the remote request too; an absent
		// program must not inherit a different turn's selection (#48224).
		CyberAccessProgram: strings.TrimSpace(r.cyberAccessProgram),
		PromptCacheTTL:     strings.TrimSpace(r.promptCacheTTL),
		RequestCountry:     r.requestCountry,
		SamplingKind:       r.samplingKind,
		OnModelRequest:     r.onModelRequest,
		// Rust #63320: Responses generates the summary independently of this
		// schema, but sending it keeps the cached prefix aligned with sampling.
		OutputSchema:       compactionOutputSchemaForModel(requestModel, r.outputSchema),
		OutputSchemaStrict: r.outputSchemaStrict,
	})
	if err != nil {
		return nil, err
	}
	summary := compactSummaryFromAgentResponse(response)
	if summary == "" {
		if request.Phase == compact.PhasePostTurn {
			return nil, errors.New("Post-turn compaction completed without an assistant summary")
		}
		return nil, nil
	}
	return &compact.Result{
		Status:              compact.StatusCompleted,
		Request:             *request,
		Summary:             summary,
		NewHistory:          compact.BuildCompactedHistory(nil, lastUserCompactItems(history, 1), summary),
		CompletedAt:         time.Now().UTC(),
		Source:              compact.SourceRemote,
		ResponseID:          response.ResponseID,
		Model:               response.Model,
		ProviderID:          response.ProviderID,
		CompactionModelHash: r.modelHash,
		Usage:               compactUsageFromAgentUsage(&response.Usage),
	}, nil
}

// compactSummaryFromAgentResponse extracts the assistant message text a
// remote compaction request returns. Empty assistant messages are ignored, and
// reasoning items never become summaries: their Text can contain raw reasoning
// content even when the public summary is absent. The last non-empty assistant
// message wins, matching Rust's get_last_assistant_message_from_turn.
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
	}
}

func remoteCompactInstructions() string {
	return strings.TrimSpace(`You are compacting a Codex conversation for future continuation.
Write a concise but high-fidelity summary that preserves:
- the user's objective and constraints
- important decisions and current plan
- files changed or intended changes
- commands run and notable outputs
- unresolved work and risks

Return only the summary.`)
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
