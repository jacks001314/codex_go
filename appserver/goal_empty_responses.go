package appserver

import (
	"fmt"
	"strings"

	"codex_go/compact"
	"codex_go/eventmap"
	"codex_go/model"
	"codex_go/turn"
)

// Goal empty-response accounting (Rust #44320): automatically admitted goal
// continuation turns that finish with an empty final answer and no activity
// are counted, and three consecutive empty continuations block the goal.

const goalEmptyResponseThreshold = 3

// markGoalContinuation records the turn admitted for an automatic goal
// continuation so the turn stop can attribute empty output to it.
func (r *RuntimeRouter) markGoalContinuation(threadID, turnID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return
	}
	r.goalAccountingMu.Lock()
	defer r.goalAccountingMu.Unlock()
	state := r.emptyResponseTurns[threadID]
	state.AutomaticTurnID = turnID
	r.emptyResponseTurns[threadID] = state
}

// markGoalTurnInterrupted defers an interrupted turn's no-activity accounting
// until its snapshot is available. Cancellation can race turn admission, so an
// early interruption is retained by key and consumed when the turn starts.
func (r *RuntimeRouter) markGoalTurnInterrupted(threadID, turnID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return
	}
	key := stateGoalTurnKey(threadID, turnID)
	r.goalAccountingMu.Lock()
	defer r.goalAccountingMu.Unlock()
	if snapshot, ok := r.goalAccountingTurns[key]; ok {
		snapshot.Interrupted = true
		r.goalAccountingTurns[key] = snapshot
		return
	}
	if r.goalInterruptedTurns == nil {
		r.goalInterruptedTurns = map[string]bool{}
	}
	r.goalInterruptedTurns[key] = true
}

// resetGoalEmptyResponses invalidates the automatic turn and clears the streak
// (Rust #44320 reset_empty_responses).
func (r *RuntimeRouter) resetGoalEmptyResponses(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.goalAccountingMu.Lock()
	defer r.goalAccountingMu.Unlock()
	delete(r.emptyResponseTurns, threadID)
	for key := range r.goalInterruptedTurns {
		if strings.HasPrefix(key, threadID+"\x00") {
			delete(r.goalInterruptedTurns, key)
		}
	}
}

// recordGoalResultItems updates the active goal's turn snapshot from the
// finished turn's model result, mirroring Rust's per-item on_item_completed
// accounting: user/reasoning/tool/other items mark activity, and a
// terminal (final-answer or phase-less) agent message with no text marks an
// empty final answer (Rust #51249).
func (r *RuntimeRouter) recordGoalResultItems(threadID, turnID string, params *turn.TurnStartParams, result *turn.AgentLoopResult) {
	if r == nil || result == nil {
		return
	}
	key := stateGoalTurnKey(threadID, turnID)
	r.goalAccountingMu.Lock()
	defer r.goalAccountingMu.Unlock()
	snapshot, ok := r.goalAccountingTurns[key]
	if !ok || strings.TrimSpace(snapshot.GoalID) == "" {
		return
	}
	if goalTurnHasUserInput(params) {
		snapshot.HasActivity = true
	}
	if goalSteerItemsHaveActivity(result.SteerInputItems) {
		snapshot.HasActivity = true
	}
	for _, response := range result.ModelResponses() {
		if response == nil {
			continue
		}
		if strings.TrimSpace(response.Message) != "" {
			snapshot.SawModelOutput = true
			snapshot.HasActivity = true
		}
		for index := range response.Items {
			if goalItemActivity(&snapshot, &response.Items[index]) {
				snapshot.SawModelOutput = true
			}
		}
	}
	r.goalAccountingTurns[key] = snapshot
}

func goalTurnHasUserInput(params *turn.TurnStartParams) bool {
	if params == nil {
		return false
	}
	if strings.TrimSpace(params.Prompt) != "" {
		return true
	}
	for _, input := range params.Input {
		if strings.TrimSpace(input.Text) != "" ||
			strings.TrimSpace(input.URL) != "" ||
			strings.TrimSpace(input.Path) != "" ||
			strings.TrimSpace(input.FileID) != "" {
			return true
		}
	}
	return false
}

// goalSteerItemsHaveActivity reports whether input admitted with a user turn
// carried real user activity. Rust emits TurnItem::UserMessage only for a real
// user prompt; contextual fragments, developer instructions, agent mail, and
// tool outputs do not become user-message TurnItems and do not reset the goal
// breaker.
func goalSteerItemsHaveActivity(items []any) bool {
	for _, item := range items {
		if goalSteerItemIsUserActivity(item) {
			return true
		}
	}
	return false
}

func goalSteerItemIsUserActivity(value any) bool {
	message, ok := value.(map[string]any)
	if !ok || message == nil {
		return false
	}
	itemType := strings.ToLower(strings.TrimSpace(goalInputString(message["type"])))
	if itemType != "" && itemType != "message" && itemType != "user_message" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(goalInputString(message["role"])), "user") {
		return false
	}
	content := goalSteerMessageContent(message["content"])
	if len(content) == 0 {
		return false
	}
	if eventmap.IsContextualUserMessageContent(content) || goalSteerContentHasAdditionalContext(content) {
		return false
	}
	for _, part := range content {
		if part.Kind == eventmap.ContentInputText && strings.HasPrefix(strings.TrimSpace(part.Text), compact.SummaryPrefix+"\n") {
			return false
		}
	}
	return true
}

func goalSteerContentHasAdditionalContext(content []eventmap.ContentItem) bool {
	for _, part := range content {
		if part.Kind != eventmap.ContentInputText {
			continue
		}
		text := strings.TrimSpace(part.Text)
		if strings.HasPrefix(text, "<additional_context>") && strings.HasSuffix(text, "</additional_context>") {
			return true
		}
	}
	return false
}

func goalInputString(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

func goalSteerMessageContent(raw any) []eventmap.ContentItem {
	if text, ok := raw.(string); ok {
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []eventmap.ContentItem{{Kind: eventmap.ContentInputText, Text: text}}
	}
	var blocks []map[string]any
	switch typed := raw.(type) {
	case []map[string]any:
		blocks = typed
	case []any:
		blocks = make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			if block, ok := entry.(map[string]any); ok {
				blocks = append(blocks, block)
			}
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	content := make([]eventmap.ContentItem, 0, len(blocks))
	for _, block := range blocks {
		kind := strings.ToLower(strings.TrimSpace(goalInputString(block["type"])))
		switch kind {
		case "input_image", "image":
			if firstNonEmpty(goalInputString(block["image_url"]), goalInputString(block["url"]), goalInputString(block["file_id"]), goalInputString(block["fileId"])) != "" {
				content = append(content, eventmap.ContentItem{Kind: eventmap.ContentInputImage})
			}
		case "input_audio", "audio":
			if firstNonEmpty(goalInputString(block["audio_url"]), goalInputString(block["url"]), goalInputString(block["file_id"]), goalInputString(block["fileId"])) != "" {
				content = append(content, eventmap.ContentItem{Kind: eventmap.ContentInputAudio})
			}
		case "input_text", "output_text", "text", "":
			text := firstNonEmpty(goalInputString(block["text"]), goalInputString(block["content"]))
			if strings.TrimSpace(text) != "" {
				content = append(content, eventmap.ContentItem{Kind: eventmap.ContentInputText, Text: text})
			}
		}
	}
	return content
}

func goalItemActivity(snapshot *stateGoalTurnSnapshot, item *model.AgentItem) bool {
	if snapshot == nil || item == nil {
		return false
	}
	switch goalAgentItemKind(item) {
	case goalItemReasoning:
		if goalReasoningHasActivity(item) {
			snapshot.HasActivity = true
			return true
		}
		return false
	case goalItemAgentMessage:
		text := strings.TrimSpace(item.Text)
		if text != "" || goalAgentMessageHasQuestions(item) {
			snapshot.HasActivity = true
		} else if goalMessagePhaseIsTerminalAnswer(goalAgentMessagePhase(item)) {
			snapshot.EmptyFinal = true
		}
		// An explicit partial/commentary message is still model output even
		// when its text is empty, so it must not consume the breaker budget.
		return true
	default:
		snapshot.HasActivity = true
		return true
	}
}

// goalMessagePhaseIsTerminalAnswer mirrors Rust #51249
// (989c01a41a5b594a347883e60c4e01aaa59aa10f, ext/goal/src/accounting.rs
// GoalAccountingState::on_item_completed): only a declared final answer
// (Some(MessagePhase::FinalAnswer)) or an absent phase (None) may be recorded
// as an empty final answer. An empty commentary or partial answer is still
// in-progress output and must not consume the goal's empty-continuation budget.
// Go compares the provider-supplied phase case-insensitively, matching this
// file's existing convention (it previously compared only against commentary).
func goalMessagePhaseIsTerminalAnswer(phase string) bool {
	trimmed := strings.TrimSpace(phase)
	return trimmed == "" || strings.EqualFold(trimmed, string(MessagePhaseFinalAnswer))
}

type goalAgentItemKindValue uint8

const (
	goalItemOther goalAgentItemKindValue = iota
	goalItemAgentMessage
	goalItemReasoning
)

func goalAgentItemKind(item *model.AgentItem) goalAgentItemKindValue {
	if item == nil {
		return goalItemOther
	}
	switch strings.ToLower(strings.TrimSpace(item.Type)) {
	case "reasoning":
		return goalItemReasoning
	case "message", "agent_message":
		return goalItemAgentMessage
	default:
		return goalItemOther
	}
}

func goalAgentMessagePhase(item *model.AgentItem) string {
	value := goalAgentItemDataValue(item, "phase", "messagePhase")
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func goalAgentMessageHasQuestions(item *model.AgentItem) bool {
	if item == nil || item.Data == nil {
		return false
	}
	value, ok := item.Data["questions"]
	if !ok || value == nil {
		return false
	}
	if list, ok := value.([]any); ok {
		return len(list) > 0
	}
	return true
}

// goalReasoningHasActivity mirrors Rust GoalAccountingState::record_item for
// reasoning output: only non-empty summary_text counts. Raw reasoning content
// and encrypted reasoning content do not represent user-visible progress.
func goalReasoningHasActivity(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	if item.Data != nil {
		for _, key := range []string{"summary", "content", "reasoningContent", "reasoning_content", "encrypted_content", "encryptedContent"} {
			if _, ok := item.Data[key]; ok {
				return goalReasoningSummaryPresent(item)
			}
		}
	}
	// Legacy and hand-built items may carry summary text only in Text.
	return strings.TrimSpace(item.Text) != ""
}

func goalReasoningSummaryPresent(item *model.AgentItem) bool {
	if item == nil || item.Data == nil {
		return false
	}
	value, ok := item.Data["summary"]
	if !ok || value == nil {
		return false
	}
	return goalReasoningTextsHaveText(value)
}

func goalReasoningTextsHaveText(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case []string:
		for _, entry := range typed {
			if strings.TrimSpace(entry) != "" {
				return true
			}
		}
	case []any:
		for _, entry := range typed {
			if goalReasoningTextsHaveText(entry) {
				return true
			}
		}
	case map[string]any:
		return strings.TrimSpace(stringFromMap(typed, "text")) != ""
	}
	return false
}

func goalAgentItemDataValue(item *model.AgentItem, keys ...string) any {
	if item == nil {
		return nil
	}
	return threadItemAnyFromData(item.Data, keys...)
}

// advanceGoalEmptyResponses evaluates the consecutive-empty-continuation streak
// for the just-finished turn and returns the active goal ID once the threshold
// is reached (Rust #44320 empty_response_goal).
func (r *RuntimeRouter) advanceGoalEmptyResponses(threadID, turnID, goalID string, snapshot stateGoalTurnSnapshot) string {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	goalID = strings.TrimSpace(goalID)
	if r == nil || threadID == "" || turnID == "" || goalID == "" {
		return ""
	}
	r.goalAccountingMu.Lock()
	defer r.goalAccountingMu.Unlock()
	state := r.emptyResponseTurns[threadID]
	if state.GoalID != goalID {
		state.GoalID = goalID
		state.Turns = 0
		// A replacement goal restarts the streak, but keep the marker when this
		// turn is the automatically admitted continuation being evaluated.
		if strings.TrimSpace(state.AutomaticTurnID) != turnID {
			state.AutomaticTurnID = ""
		}
	}
	automatic := strings.TrimSpace(state.AutomaticTurnID) == turnID
	empty := automatic && !snapshot.HasActivity &&
		(snapshot.EmptyFinal || snapshot.Interrupted || !snapshot.SawModelOutput)
	if !empty {
		state.Turns = 0
		state.AutomaticTurnID = ""
		r.emptyResponseTurns[threadID] = state
		return ""
	}
	state.Turns++
	r.emptyResponseTurns[threadID] = state
	if state.Turns >= goalEmptyResponseThreshold {
		return goalID
	}
	return ""
}
