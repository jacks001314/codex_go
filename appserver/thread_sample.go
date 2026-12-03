package appserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"codex_go/codexapi"
	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/features"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

const (
	threadSampleTimeout      = 30 * time.Second
	threadSampleMaxOutput    = 64 * 1024
	threadSampleOriginator   = "thread_sample"
	threadSampleThreadSource = "thread_sample"
	threadSnapshotNote       = "\nThis snapshot is a copy of the source thread’s history taken while its turn was still running. " +
		"Making the copy did not stop the source turn. " +
		"A tool call that was pending at capture may appear as \"aborted\" in this copy.\n"
)

// handleThreadSampleRuntime captures one model response with the source
// thread's configuration and history. The request is a plain model sample: no
// tools are executed and the source thread's history is never written.
func (r *RuntimeRouter) handleThreadSampleRuntime(request *Request) (*ThreadSampleResponse, error) {
	if r == nil {
		return nil, invalidParams("thread/sample is unavailable")
	}
	var params ThreadSampleParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	threadID := strings.TrimSpace(params.ThreadID)
	expectedTurnID := strings.TrimSpace(params.ExpectedTurnID)
	prompt := params.Prompt
	if expectedTurnID == "" || strings.TrimSpace(prompt) == "" {
		return nil, invalidParams("thread/sample requires a nonblank expectedTurnId and prompt")
	}
	sampleBase, unregisterSample := r.registerThreadSampleCancel(request)
	defer unregisterSample()
	if r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil || r.threads == nil {
		return nil, invalidParams("thread/sample requires a loaded thread store")
	}
	if !r.threads.HasLiveThread(session.ThreadID(threadID)) {
		return nil, invalidParams("sample source is not loaded")
	}
	activeTurn := r.threads.ActiveTurn(threadID)
	if activeTurn != nil && !params.AllowInProgressTurn {
		return nil, invalidParams("sample source must be idle")
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return nil, invalidParams("sample source is not loaded")
	}
	if boolFromMap(record.Metadata.Extra, "ephemeral") || runtimeRecordIsSubagent(record) || strings.TrimSpace(string(record.ParentThreadID)) != "" {
		return nil, invalidParams("sample source must be a persistent root thread")
	}
	sourceInProgress, latestTurnMatches := threadSampleLatestTurnState(record, expectedTurnID, params.AllowInProgressTurn)
	if !latestTurnMatches {
		if params.AllowInProgressTurn {
			return nil, invalidParams("sample source turn must be the latest turn")
		}
		return nil, invalidParams("sample source turn must be the latest finished turn")
	}
	if activeTurn != nil && activeTurn.TurnID == expectedTurnID {
		sourceInProgress = true
	}
	historyVersion, err := threadSampleHistoryVersion(record)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	sampleTurnID := newMemoryTurnID()
	settings := r.threadSettingsForTurn(threadID)
	paramsForTurn := &turn.TurnStartParams{
		ThreadID: threadID,
		CWD:      firstNonEmpty(threadSettingsCWD(settings), strings.TrimSpace(record.Metadata.CWD)),
		Model:    firstNonEmpty(threadSettingsModel(settings), strings.TrimSpace(record.Metadata.Model)),
		Config:   threadRecordConfigOverrides(record),
	}
	applyThreadSettingsToTurnStartParams(paramsForTurn, settings)
	cfg, err := r.effectiveConfigForTurn(paramsForTurn)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	providerConfig, err := r.appTurnModelProviderConfig(cfg, paramsForTurn)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	// Rust #62419: an explicit per-sample model replaces the source thread's
	// model for this request only; the thread settings are never written back.
	requestedModel := ""
	if params.Model != nil {
		requestedModel = strings.TrimSpace(*params.Model)
	}
	sampleModel := firstNonEmpty(requestedModel, providerConfig.Model)
	modelInfo := r.modelInfoForRuntimeWithConfig(sampleModel, cfg)
	instructions, err := appBaseInstructionsForConfig(cfg)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	instructions = firstNonEmpty(turnBaseInstructions(paramsForTurn), instructions)
	if instructions == "" && modelInfo != nil {
		instructions = modelInfo.ModelInstructions(appPersonalityForTurn(cfg, paramsForTurn))
	}
	historyItems, _ := r.historyInputItemsForTurn(threadID)
	// Rust #57287: MCP is disabled for a sample only when the inherited window
	// carries an incremental catalog on a Responses Lite model. The sample reads
	// the source record without history, so the catalog is detected on the
	// request history that the sample inherits.
	disableMCP := params.DisableMCP && modelInfo != nil && modelInfo.UseResponsesLite && historyInputItemsHaveAdditionalTools(historyItems)
	preserveParentTools := disableMCP && features.Enabled(cfg.FeatureSettings(), "prediction_preserve_parent_tools")
	inputItems := append([]any(nil), historyItems...)
	if worldStateItems, stateErr := r.modelWorldStateInputItems(threadID, cfg, modelInfo, instructions, providerConfig.ProviderID, historyItems); stateErr == nil {
		inputItems = append(inputItems, worldStateItems...)
	}
	if item, itemErr := r.managedDeveloperInstructionsInputItem(cfg); itemErr == nil && item != nil {
		inputItems = append(inputItems, item)
	}
	if preserveParentTools {
		inputItems = append(inputItems, predictionMCPUnavailableNoticeInputItem())
	}
	if sourceInProgress {
		// Rust #60620 replaces the copy's default interruption marker with this
		// application context note. Go samples the source directly rather than
		// materializing an interrupted fork, so there is no default marker to
		// suppress; the note is still part of the model input.
		if rendered := contextfrag.Render(contextfrag.NewAdditionalContextFragment(
			contextfrag.RoleDeveloper,
			"thread_snapshot",
			threadSnapshotNote,
		)); rendered != nil {
			inputItems = append(inputItems, map[string]any{
				"type": "message",
				"role": "developer",
				"content": []map[string]any{{
					"type": "input_text",
					"text": rendered.Content,
				}},
			})
		}
	}
	runContext, _ := r.buildTurnRuntimeContext(context.Background(), paramsForTurn, sampleTurnID)
	var tools []any
	if runContext != nil {
		if preserveParentTools {
			// The inherited `additional_tools` item already declares the parent
			// catalog, so no new declarations are sent (Rust #57287).
			tools = nil
		} else if disableMCP {
			tools = runContext.ModelVisibleToolDefinitionsWithoutThirdParty("", cfg != nil && cfg.DisableCodeModeInProcessFallback())
		} else {
			tools = runContext.ModelVisibleToolDefinitions("", cfg != nil && cfg.DisableCodeModeInProcessFallback())
		}
	}
	effort := appReasoningEffortForTurn(cfg, paramsForTurn)
	if params.Effort != nil {
		requested := strings.TrimSpace(*params.Effort)
		if requested != "" && modelInfo != nil && modelInfo.SupportsReasoningEffortUpdates && strings.EqualFold(providerConfig.ProviderID, model.OpenAIProviderID) {
			effort = requested
		}
	}
	requestTrace := r.requestSpanTrace(request)
	// Rust #56364: callers may override the ephemeral fork's thread source;
	// thread_sample remains the default. The thread source and turn trigger are
	// carried inside the turn-metadata document, which is also what the request
	// body's client_metadata copy uses.
	threadSource := threadSampleThreadSource
	if params.ThreadSource != nil {
		if override := strings.TrimSpace(*params.ThreadSource); override != "" {
			threadSource = override
		}
	}
	turnTrigger := ""
	if params.TurnTrigger != nil {
		turnTrigger = strings.TrimSpace(*params.TurnTrigger)
	}
	clientMetadata := turn.BuildResponsesClientMetadata(&turn.ResponsesClientMetadataOptions{
		SessionID:            threadID,
		ThreadID:             threadID,
		TurnID:               sampleTurnID,
		RequestKind:          codexapi.ClientRequestTurn,
		ThreadSource:         threadSource,
		TurnTrigger:          turnTrigger,
		CodexVersion:         appServerVersion(),
		Model:                sampleModel,
		ReasoningEffort:      effort,
		ResponsesAPIMetadata: params.ResponsesAPIClientMetadata,
	})
	interruptOnCancel := threadSampleInterruptOnCancel(cfg, &params)
	agentRequest := &model.AgentRequest{
		Prompt:            prompt,
		InterruptOnCancel: interruptOnCancel,
		Instructions:      instructions,
		InputItems:        inputItems,
		Tools:             tools,
		Model:             sampleModel,
		ProviderID:        providerConfig.ProviderID,
		ThreadID:          threadID,
		TurnID:            sampleTurnID,
		Originator:        threadSampleOriginator,
		ReasoningEffort:   effort,
		Trace:             requestTrace,
		Ephemeral:         true,
		ClientMetadata:    clientMetadata,
	}
	// Rust #65167: an opted-in sample streams provisional assistant text to the
	// requesting connection while the request is still running. The final RPC
	// response stays authoritative, so the stream only observes events.
	deltas := newThreadSampleDeltaStream(r, request, params.Stream)
	agent := r.requireAgentForTurn(paramsForTurn)
	sampleContext, cancel := context.WithTimeout(sampleBase, threadSampleTimeout)
	defer cancel()
	if deltas.streaming {
		deltas.cancel = cancel
		agentRequest.StreamHandler = deltas.handle
	}
	response, err := agent.Run(sampleContext, agentRequest)
	if streamErr := deltas.err(); streamErr != nil {
		return nil, streamErr
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(sampleContext.Err(), context.Canceled) {
			return nil, fmt.Errorf("sample canceled")
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(sampleContext.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("sample timed out")
		}
		return nil, err
	}
	if response == nil || strings.TrimSpace(response.ResponseID) == "" {
		return nil, fmt.Errorf("sample completed without a response")
	}
	if !params.AllowInProgressTurn {
		current, err := r.threadRecord(session.ThreadID(threadID), true, false)
		if err != nil || current == nil {
			return nil, invalidParams("sample source changed")
		}
		currentVersion, err := threadSampleHistoryVersion(current)
		if err != nil || currentVersion != historyVersion {
			return nil, invalidParams("sample source changed")
		}
	}
	text, err := threadSampleResponseText(response)
	if err != nil {
		return nil, err
	}
	result := &ThreadSampleResponse{
		SourceTurnID: expectedTurnID,
		ResponseID:   strings.TrimSpace(response.ResponseID),
		Text:         text,
	}
	if response.Usage.InputTokens != 0 || response.Usage.CachedInputTokens != 0 || response.Usage.OutputTokens != 0 {
		inputTokens := response.Usage.InputTokens
		cachedTokens := response.Usage.CachedInputTokens
		outputTokens := response.Usage.OutputTokens
		result.InputTokens = &inputTokens
		result.CachedInputTokens = &cachedTokens
		result.OutputTokens = &outputTokens
	}
	return result, nil
}

// threadSampleInterruptOnCancel resolves Rust #57864's per-sample override:
// `interrupt_on_cancel` follows the parent configuration unless the request
// sets it explicitly.
func threadSampleInterruptOnCancel(cfg *config.Config, params *ThreadSampleParams) bool {
	enabled := cfg != nil && features.Enabled(cfg.FeatureSettings(), "interrupt_on_cancel")
	if params != nil && params.InterruptOnCancel != nil {
		return *params.InterruptOnCancel
	}
	return enabled
}

func (r *RuntimeRouter) registerThreadSampleCancel(request *Request) (context.Context, func()) {
	if r == nil || request == nil {
		// Nothing is registered, so no cancel is needed; creating a cancelable
		// context here would leak it (go vet context leak check).
		return context.Background(), func() {}
	}
	base, cancel := context.WithCancel(context.Background())
	key := threadSampleCancelKey(request.ConnectionID, request.ID)
	r.threadSampleMu.Lock()
	if r.threadSampleCancels == nil {
		r.threadSampleCancels = map[string]context.CancelFunc{}
	}
	r.threadSampleCancels[key] = cancel
	r.threadSampleMu.Unlock()
	return base, func() {
		cancel()
		r.threadSampleMu.Lock()
		delete(r.threadSampleCancels, key)
		r.threadSampleMu.Unlock()
	}
}

func threadSampleCancelKey(connectionID string, requestID RequestID) string {
	encoded, _ := json.Marshal(requestID)
	return normalizeConnectionID(connectionID) + "\x00" + string(encoded)
}

func (r *RuntimeRouter) handleThreadSampleCancelRuntime(request *Request) (*ThreadSampleCancelResponse, error) {
	var params ThreadSampleCancelParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	key := threadSampleCancelKey(request.ConnectionID, params.RequestID)
	r.threadSampleMu.Lock()
	cancel := r.threadSampleCancels[key]
	r.threadSampleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Unknown or repeated cancellations are harmless no-ops.
	return &ThreadSampleCancelResponse{}, nil
}

func (r *RuntimeRouter) cancelThreadSamplesForConnection(connectionID string) {
	if r == nil {
		return
	}
	prefix := normalizeConnectionID(connectionID) + "\x00"
	r.threadSampleMu.Lock()
	var cancels []context.CancelFunc
	for key, cancel := range r.threadSampleCancels {
		if strings.HasPrefix(key, prefix) {
			cancels = append(cancels, cancel)
			delete(r.threadSampleCancels, key)
		}
	}
	r.threadSampleMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func threadSampleLatestTurnMatches(record *session.Record, expectedTurnID string) bool {
	_, ok := threadSampleLatestTurnState(record, expectedTurnID, false)
	return ok
}

// threadSampleLatestTurnState validates the requested source turn and reports
// whether it was still running. Without allowInProgressTurn only completed,
// failed, and interrupted turns are eligible; with it, an in-progress latest
// turn is accepted too (Rust #60620).
func threadSampleLatestTurnState(record *session.Record, expectedTurnID string, allowInProgressTurn bool) (bool, bool) {
	if record == nil {
		return false, false
	}
	turns := record.Metadata.RolloutTurns
	if len(turns) == 0 {
		return false, false
	}
	latest := turns[len(turns)-1]
	if strings.TrimSpace(latest.ID) != expectedTurnID {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(latest.Status)) {
	case "inprogress", "in_progress", "in-progress":
		return true, allowInProgressTurn
	// Rust #56020: completed, failed, and interrupted are all finished turns.
	case "completed", "failed", "interrupted":
		return false, true
	default:
		return false, false
	}
}

func threadSampleHistoryVersion(record *session.Record) (string, error) {
	if record == nil {
		return "", errors.New("sample source is unavailable")
	}
	data, err := json.Marshal(record.Items)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// threadSampleResponseText accepts only assistant text. Reasoning is ignored;
// any tool call or other output item makes the sample text null, matching the
// Rust interceptor's text-only contract.
func threadSampleResponseText(response *model.AgentResponse) (*string, error) {
	if response == nil {
		return nil, nil
	}
	var builder strings.Builder
	for _, item := range response.Items {
		switch item.Type {
		case "reasoning":
			continue
		case "agent_message":
			if threadSampleItemIsCommentary(&item) {
				continue
			}
			if builder.Len()+len(item.Text) > threadSampleMaxOutput {
				return nil, fmt.Errorf("sample output exceeds limit")
			}
			builder.WriteString(item.Text)
		default:
			return nil, nil
		}
	}
	text := builder.String()
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	return &text, nil
}

// threadSampleItemIsCommentary reports Rust's MessagePhase::Commentary, which a
// sample never reports as text.
func threadSampleItemIsCommentary(item *model.AgentItem) bool {
	if item == nil || item.Data == nil {
		return false
	}
	phase, _ := item.Data["phase"].(string)
	return strings.EqualFold(strings.TrimSpace(phase), "commentary")
}

// threadSampleDeltaStream forwards provisional assistant text to the connection
// that requested the sample (Rust #65167). Its traversal mirrors the Rust
// interceptor: commentary and reasoning never stream, and a tool call or other
// output item closes the text-only window the sample text depends on.
type threadSampleDeltaStream struct {
	router       *RuntimeRouter
	connectionID string
	requestID    RequestID
	// cancel stops the sample when the provisional stream overshoots the output
	// limit, the way Rust's interceptor error drops the upstream stream.
	cancel context.CancelFunc

	mu             sync.Mutex
	streaming      bool
	textOnly       bool
	inStreamedItem bool
	streamedItem   string
	streamedBytes  int
	failure        error
}

func newThreadSampleDeltaStream(router *RuntimeRouter, request *Request, streaming bool) *threadSampleDeltaStream {
	stream := &threadSampleDeltaStream{streaming: streaming && request != nil, textOnly: true}
	if stream.streaming {
		stream.router = router
		stream.connectionID = request.ConnectionID
		stream.requestID = request.ID
	}
	return stream
}

func (s *threadSampleDeltaStream) handle(event *model.ResponsesStreamEvent) {
	if s == nil || !s.streaming || event == nil {
		return
	}
	s.mu.Lock()
	delta := s.observe(event)
	failed := s.failure != nil
	s.mu.Unlock()
	if failed {
		if s.cancel != nil {
			s.cancel()
		}
		return
	}
	if delta == "" || s.router == nil {
		return
	}
	s.router.notifyToConnection(s.connectionID, NotificationThreadSampleTextDelta, &ThreadSampleTextDeltaNotification{
		RequestID: s.requestID,
		Delta:     delta,
	})
}

func (s *threadSampleDeltaStream) err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failure
}

// observe applies one stream event and returns the provisional text it
// releases, which is empty when the event carries no assistant text.
func (s *threadSampleDeltaStream) observe(event *model.ResponsesStreamEvent) string {
	prefix, streamed := s.streamedItem, s.inStreamedItem
	switch event.Kind {
	case model.ResponsesStreamEventOutputAdded, model.ResponsesStreamEventOutputDone:
		s.streamedItem, s.inStreamedItem = "", false
	}
	delta := ""
	switch event.Kind {
	case model.ResponsesStreamEventOutputAdded:
		if text, ok := threadSampleStreamedMessage(event.Item); ok && s.textOnly {
			s.inStreamedItem = true
			delta = text
		} else if threadSampleStreamedToolCall(event.Item) {
			s.textOnly = false
		}
	case model.ResponsesStreamEventOutputText:
		if streamed {
			delta = event.Delta
		}
	case model.ResponsesStreamEventOutputDone:
		switch item := event.Item; {
		case item == nil:
			s.textOnly = false
		case item.Type == "reasoning" || threadSampleItemIsCommentary(item):
			// Neither reasoning nor commentary reaches the sample text.
		case item.Type == "agent_message":
			// A provider can supply the whole message only when its item
			// finishes, so stream whatever the deltas did not already cover.
			if s.textOnly && strings.HasPrefix(item.Text, prefix) {
				delta = item.Text[len(prefix):]
			}
		default:
			s.textOnly = false
		}
	}
	if delta == "" {
		return ""
	}
	s.streamedBytes += len(delta)
	if s.streamedBytes > threadSampleMaxOutput {
		if s.failure == nil {
			s.failure = fmt.Errorf("sample output exceeds limit")
		}
		return ""
	}
	if s.inStreamedItem {
		s.streamedItem += delta
	}
	return delta
}

// threadSampleStreamedMessage reports the assistant text an output item added
// event already carries. Commentary never starts a provisional stream.
func threadSampleStreamedMessage(item *model.AgentItem) (string, bool) {
	if item == nil || item.Type != "agent_message" || threadSampleItemIsCommentary(item) {
		return "", false
	}
	return item.Text, true
}

func threadSampleStreamedToolCall(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	switch item.Type {
	case "function_call", "custom_tool_call", "local_shell_call", "tool_search_call":
		return true
	default:
		return false
	}
}
