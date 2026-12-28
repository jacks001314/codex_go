package rollout

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"codex_go/compact"
	"codex_go/eventmap"
	"codex_go/protocol"
	"codex_go/realtime"
	"codex_go/session"
)

// reconstructedContextWindow mirrors Rust's RolloutReconstruction window
// fields (`core/src/session/rollout_reconstruction.rs`). Each identity is
// validated independently; a malformed persisted id is ignored without
// invalidating the window number.
type reconstructedContextWindow struct {
	Number     uint64
	FirstID    string
	PreviousID string
	ID         string
	HasWindow  bool
	Source     string
}

// compactionSurvivingCheckpoint is the newest replacement-history checkpoint
// that remains after applying thread rollbacks. It is the boundary of the
// model-visible history reconstructed from a rollout.
type compactionSurvivingCheckpoint struct {
	LineIndex   int
	Line        *Line
	Payload     json.RawMessage
	Replacement []Item
	SuffixStart int
}

// reconstructedRolloutHistory is the single source of truth for cold resume,
// fork, attribution and record conversion.
type reconstructedRolloutHistory struct {
	Items         []session.Item
	Turns         []session.TurnSnapshot
	Window        reconstructedContextWindow
	Checkpoint    *compactionSurvivingCheckpoint
	HistoryBase   []session.Item
	HistorySuffix []session.Item
}

// compactedPayloadFields keeps field presence independent from zero values.
// In Rust `replacement_history: []` is `Some(Vec::new())` while an absent or
// null field is `None`.
type compactedPayloadFields struct {
	Present            bool
	WindowNumber       *uint64
	ReplacementHistory json.RawMessage
	HasReplacement     bool
	ResumeMetadata     json.RawMessage
	HasResumeMetadata  bool
	FirstWindowID      string
	PreviousWindowID   string
	WindowID           string
	Message            string
	GuardianHistory    json.RawMessage
	RetainedContext    *json.RawMessage
}

func decodeCompactedPayloadFields(raw json.RawMessage) compactedPayloadFields {
	fields := compactedPayloadFields{}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fields
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(trimmed, &object) != nil {
		return fields
	}
	fields.Present = true
	if value, ok := object["window_number"]; ok && !rawJSONNull(value) {
		var number uint64
		if json.Unmarshal(value, &number) == nil {
			fields.WindowNumber = &number
		} else {
			// Rust's CompactedItemWire requires window_number to decode as u64.
			// A malformed field invalidates the whole compacted item.
			fields.Present = false
			return fields
		}
	}
	if value, ok := object["window_id"]; ok && !rawJSONNull(value) {
		// Older rollouts stored the numeric window number in `window_id`.
		var legacyNumber uint64
		if json.Unmarshal(value, &legacyNumber) == nil {
			if fields.WindowNumber == nil {
				fields.WindowNumber = &legacyNumber
			}
			fields.WindowID = ""
		} else {
			parsed, valid := rawJSONStrictString(value)
			if !valid {
				fields.Present = false
				return fields
			}
			fields.WindowID = parsed
		}
	}
	if value, ok := object["replacement_history"]; ok {
		if !rawJSONNull(value) {
			var items []json.RawMessage
			if json.Unmarshal(value, &items) != nil {
				fields.Present = false
				return fields
			}
			fields.HasReplacement = true
			fields.ReplacementHistory = append(json.RawMessage(nil), value...)
		}
	}
	if value, hasMetadata := object["replacement_history_metadata"]; hasMetadata {
		if !fields.HasReplacement {
			// Rust's CompactedItemWire TryFrom rejects a metadata sidecar
			// without replacement_history, invalidating the compacted item.
			fields.Present = false
			return fields
		}
		if !rawJSONNull(value) {
			var metadata []json.RawMessage
			if json.Unmarshal(value, &metadata) != nil || len(metadata) != len(mustRawItems(fields.ReplacementHistory)) {
				fields.Present = false
				return fields
			}
		}
	}
	if value, ok := object["resume_metadata"]; ok && !rawJSONNull(value) {
		var resume map[string]json.RawMessage
		if json.Unmarshal(value, &resume) != nil || resume == nil {
			fields.Present = false
			return fields
		}
		fields.HasResumeMetadata = true
		fields.ResumeMetadata = append(json.RawMessage(nil), value...)
	}
	if value, ok := object["first_window_id"]; ok {
		if !rawJSONNull(value) {
			parsed, valid := rawJSONStrictString(value)
			if !valid {
				fields.Present = false
				return fields
			}
			fields.FirstWindowID = parsed
		}
	}
	if value, ok := object["previous_window_id"]; ok {
		if !rawJSONNull(value) {
			parsed, valid := rawJSONStrictString(value)
			if !valid {
				fields.Present = false
				return fields
			}
			fields.PreviousWindowID = parsed
		}
	}
	if value, ok := object["message"]; ok {
		if rawJSONNull(value) {
			fields.Present = false
			return fields
		}
		parsed, valid := rawJSONStrictString(value)
		if !valid {
			fields.Present = false
			return fields
		}
		fields.Message = parsed
	}
	if value, ok := object["guardian_history"]; ok && !rawJSONNull(value) {
		fields.GuardianHistory = append(json.RawMessage(nil), value...)
	}
	if value, ok := object["retained_context"]; ok && !rawJSONNull(value) {
		copied := append(json.RawMessage(nil), value...)
		fields.RetainedContext = &copied
	}
	return fields
}

func mustRawItems(raw json.RawMessage) []json.RawMessage {
	var items []json.RawMessage
	_ = json.Unmarshal(raw, &items)
	return items
}

func rawJSONNull(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func rawJSONStrictString(raw json.RawMessage) (string, bool) {
	if rawJSONNull(raw) {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return strings.TrimSpace(value), true
}

func rawJSONString(raw json.RawMessage) string {
	if rawJSONNull(raw) {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// importedCompactionCheckpoint reports whether a compacted line is the
// synthetic checkpoint emitted by external-agent import. Native compaction has
// a non-empty summary message or resume metadata; imported checkpoints are the
// empty-message, single compaction-output replacement shape.
func importedCompactionCheckpoint(payload json.RawMessage) (uint64, bool) {
	fields := decodeCompactedPayloadFields(payload)
	if !fields.Present || fields.WindowNumber == nil || fields.HasResumeMetadata || strings.TrimSpace(fields.Message) != "" || !fields.HasReplacement {
		return 0, false
	}
	replacement, ok := compactedPayloadReplacementHistory(payload)
	if !ok || len(replacement) != 1 || !externalImportSummaryItem(&replacement[0]) {
		return 0, false
	}
	return *fields.WindowNumber, true
}

func isNativeCompactionCheckpoint(payload json.RawMessage) bool {
	fields := decodeCompactedPayloadFields(payload)
	if !fields.Present || !fields.HasReplacement {
		return false
	}
	_, imported := importedCompactionCheckpoint(payload)
	return !imported
}

func externalImportSummaryItem(item *Item) bool {
	if item == nil {
		return false
	}
	if item.Type != "message" || strings.TrimSpace(item.Role) != "user" {
		return false
	}
	compactionOutput := false
	if value, ok := item.Data["harness_metadata"]; ok {
		encoded, err := json.Marshal(value)
		if err == nil {
			var metadata map[string]any
			if json.Unmarshal(encoded, &metadata) == nil {
				compactionOutput, _ = metadata["compaction_output"].(bool)
			}
		}
	}
	if !compactionOutput {
		return false
	}
	if len(item.Raw) == 0 {
		return false
	}
	var object map[string]any
	if json.Unmarshal(item.Raw, &object) != nil {
		return false
	}
	passthrough, _ := object["internal_chat_message_metadata_passthrough"].(map[string]any)
	kinds, ok := passthrough["content_item_kinds"].([]any)
	if !ok || len(kinds) != 1 || strings.TrimSpace(jsonStringValue(kinds[0])) != "compaction.summary" {
		return false
	}
	content, _ := object["content"].([]any)
	return len(content) == 1
}

func compactedPayloadReplacementHistory(payload json.RawMessage) ([]Item, bool) {
	fields := decodeCompactedPayloadFields(payload)
	if !fields.Present || !fields.HasReplacement {
		return nil, false
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(fields.ReplacementHistory, &rawItems); err != nil {
		return nil, false
	}
	var historyMetadata []json.RawMessage
	if value, ok := jsonObjectField(payload, "replacement_history_metadata"); ok && !rawJSONNull(value) {
		if err := json.Unmarshal(value, &historyMetadata); err != nil {
			return nil, false
		}
		if len(historyMetadata) != len(rawItems) {
			// Rust rejects an unaligned metadata sidecar instead of silently
			// attaching metadata to the wrong replacement item.
			return nil, false
		}
	}
	items := make([]Item, 0, len(rawItems))
	for i := range rawItems {
		line := Line{Type: "item", Item: rawItems[i]}
		item, ok := ItemFromLine(&line)
		if !ok {
			return nil, false
		}
		if len(historyMetadata) > 0 {
			rawMetadata := bytes.TrimSpace(historyMetadata[i])
			if len(rawMetadata) == 0 || rawMetadata[0] != '{' {
				// CodexHarnessMetadata is a map/object. {} and unknown fields
				// decode to the default metadata rather than invalidating the
				// checkpoint, but null, arrays and scalars do not.
				return nil, false
			}
			var object map[string]any
			if json.Unmarshal(rawMetadata, &object) != nil || object == nil {
				return nil, false
			}
			if item.Data == nil {
				item.Data = map[string]any{}
			}
			item.Data["harness_metadata"] = append(json.RawMessage(nil), rawMetadata...)
		}
		items = append(items, *item)
	}
	return items, true
}

func jsonObjectField(raw json.RawMessage, key string) (json.RawMessage, bool) {
	if rawJSONNull(raw) {
		return nil, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil, false
	}
	value, ok := object[key]
	return value, ok
}

func reconstructedWindowFromCompaction(fields compactedPayloadFields) (reconstructedContextWindow, bool) {
	if fields.WindowNumber == nil {
		return reconstructedContextWindow{}, false
	}
	window := reconstructedContextWindow{Number: *fields.WindowNumber, HasWindow: true, Source: "compaction"}
	window.FirstID = validatedContextWindowID(fields.FirstWindowID)
	window.PreviousID = validatedContextWindowID(fields.PreviousWindowID)
	window.ID = validatedContextWindowID(fields.WindowID)
	return window, true
}

func validatedContextWindowID(value string) string {
	parsed, ok := protocol.ParseContextWindowID(strings.TrimSpace(value))
	if !ok {
		return ""
	}
	return parsed.String()
}

func reconstructedWindowFromSessionContextWindow(raw json.RawMessage) (reconstructedContextWindow, bool) {
	if rawJSONNull(raw) {
		return reconstructedContextWindow{}, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return reconstructedContextWindow{}, false
	}
	// Canonical Rust SessionMeta.context_window is { window_id }. Legacy Go
	// metadata also carried { window_number, window_id } with a non-UUID id.
	// Prefer a valid UUIDv7 identity when present, but retain the legacy numeric
	// window as a window lineage fallback when no UUIDv7 is available.
	windowNumber := uint64(0)
	hasNumber := false
	if value, ok := object["window_number"]; ok && !rawJSONNull(value) {
		var number uint64
		if json.Unmarshal(value, &number) != nil {
			return reconstructedContextWindow{}, false
		}
		windowNumber, hasNumber = number, true
	} else if value, ok := object["windowNumber"]; ok && !rawJSONNull(value) {
		var number uint64
		if json.Unmarshal(value, &number) != nil {
			return reconstructedContextWindow{}, false
		}
		windowNumber, hasNumber = number, true
	}
	id := ""
	for _, key := range []string{"window_id", "windowId"} {
		if value, ok := object[key]; ok && !rawJSONNull(value) {
			var text string
			if json.Unmarshal(value, &text) != nil {
				return reconstructedContextWindow{}, false
			}
			if validated := validatedContextWindowID(text); validated != "" {
				id = validated
				break
			}
		}
	}
	if id == "" {
		// Older Go records could carry a non-UUIDv7 window token (for example
		// "window-1") without a numeric window number. Preserve it as the
		// persisted identity rather than dropping the entire record's context
		// window metadata. A canonical Rust record with an invalid UUIDv7 remains
		// rejected by validatedContextWindowID above.
		for _, key := range []string{"window_id", "windowId"} {
			if value, ok := object[key]; ok && !rawJSONNull(value) {
				var text string
				if json.Unmarshal(value, &text) == nil && strings.TrimSpace(text) != "" {
					id = strings.TrimSpace(text)
					break
				}
			}
		}
	}
	if id == "" && !hasNumber {
		return reconstructedContextWindow{}, false
	}
	return reconstructedContextWindow{Number: windowNumber, FirstID: id, ID: id, HasWindow: true, Source: "session_meta"}, true
}

// selectInputCompaction mirrors Rust select_input_compaction. Only the newest
// compaction can bound replay; if it is incomplete, older compactions are not
// considered.
func selectInputCompaction(lines []Line, historyMode string) (*compactedPayloadFields, int, bool) {
	index := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Type == "compacted" {
			index = i
			break
		}
	}
	if index < 0 {
		return nil, -1, false
	}
	fields := decodeCompactedPayloadFields(lines[index].Payload)
	if !fields.Present || !fields.HasReplacement || fields.WindowNumber == nil {
		return nil, index, false
	}
	if _, ok := compactedPayloadReplacementHistory(lines[index].Payload); !ok {
		return nil, index, false
	}
	// Imported summary checkpoints are not native replacement boundaries. The
	// full replay below recognizes them, keeps scrollback, and marks the model
	// history cut. Returning false here also handles an older native checkpoint
	// followed by an imported checkpoint without accidentally choosing the old
	// native boundary.
	if _, imported := importedCompactionCheckpoint(lines[index].Payload); imported {
		return nil, index, false
	}
	if !fields.HasResumeMetadata && !strings.EqualFold(strings.TrimSpace(historyMode), "paginated") {
		return nil, index, false
	}
	return &fields, index, true
}

// rolloutLineCountsAsInstructionBoundary mirrors Rust's
// is_instruction_turn_boundary (`context_manager/history.rs`): a real user
// message, a true ResponseItem::AgentMessage, an assistant inter-agent
// instruction message, or a real UserMessage event. Contextual fragments and
// compaction summaries are excluded, and session-end realtime inputs are saved
// context rather than a user turn.
func rolloutLineCountsAsInstructionBoundary(line *Line) bool {
	if line == nil {
		return false
	}
	if line.ThreadRolledBack != nil {
		return false
	}
	if line.Type == "realtime_item" {
		// Session-end realtime inputs are saved context, not user turns
		// (Rust rollouts record their boundary as a `realtime_item` rather
		// than an instruction-bearing ResponseItem).
		if lineRolloutRealtimeSessionEndInput(line) {
			return false
		}
	}
	if line.Type == "event_msg" {
		payload, ok := rolloutEventPayloadFromLine(line)
		if !ok {
			return false
		}
		return normalizeRolloutEventType(payload.Type) == "user_message"
	}
	if line.Type == "inter_agent_communication" {
		return true
	}
	if line.Type != "item" || len(line.Item) == 0 {
		return false
	}
	if lineRolloutRealtimeSessionEndInput(line) {
		return false
	}
	var raw struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(line.Item, &raw) != nil {
		return false
	}
	itemType := strings.ToLower(strings.TrimSpace(raw.Type))
	if itemType == "agent_message" || itemType == "agentmessage" {
		// Session views normalize ordinary assistant messages to agent_message.
		// The recorded model payload is a ResponseItem::Message and must be
		// judged as an inter-agent instruction message instead of as a tagged
		// AgentMessage variant.
		if role := strings.ToLower(strings.TrimSpace(raw.Role)); role == "assistant" {
			content, ok := rawRolloutContentItems(raw.Content)
			return ok && isInterAgentInstructionContent(content)
		}
		// ResponseItem::AgentMessage is a tagged variant with required author,
		// recipient, and AgentMessageInputContent list. A plain assistant message
		// normalized to agent_message in the session view does not count.
		return isRolloutAgentMessageItem(line.Item)
	}
	if itemType != "message" {
		return false
	}
	role := strings.ToLower(strings.TrimSpace(raw.Role))
	if role != "user" && role != "assistant" {
		return false
	}
	content, ok := rawRolloutContentItems(raw.Content)
	if !ok {
		return false
	}
	if eventmap.IsContextualUserMessageContent(content) {
		return false
	}
	if role == "assistant" {
		return isInterAgentInstructionContent(content)
	}
	for _, part := range content {
		if part.Kind == eventmap.ContentInputText && strings.HasPrefix(part.Text, compact.SummaryPrefix+"\n") {
			return false
		}
	}
	return true
}

func decodeRolloutRealtimeItem(line *Line) (realtime.RealtimeItem, bool) {
	if line == nil || line.Type != "realtime_item" {
		return realtime.RealtimeItem{}, false
	}
	raw := line.RealtimeItem
	if rawJSONNull(raw) {
		raw = line.Payload
	}
	if rawJSONNull(raw) {
		return realtime.RealtimeItem{}, false
	}
	var item realtime.RealtimeItem
	if err := item.UnmarshalRolloutJSON(raw); err != nil {
		return realtime.RealtimeItem{}, false
	}
	return item, true
}

func realtimeSessionEndInput(item realtime.RealtimeItem) (inputItemID, input string, observedAtMS *int64, ok bool) {
	switch item.Content.Kind {
	case realtime.RealtimeItemKindSessionInput:
		if item.Content.InputReason != realtime.RealtimeSessionInputReasonSessionEnd {
			return "", "", nil, false
		}
	case realtime.RealtimeItemKindSessionEndInput:
		// Legacy Go rollout spelling for the same session-end receipt.
	default:
		return "", "", nil, false
	}
	return item.Content.InputItemID, item.Content.Input, item.ObservedAtMS, true
}

func lineRolloutRealtimeSessionEndInput(line *Line) bool {
	if line == nil {
		return false
	}
	if line.Type == "realtime_item" {
		item, ok := decodeRolloutRealtimeItem(line)
		if !ok {
			return false
		}
		_, _, _, ok = realtimeSessionEndInput(item)
		return ok
	}
	if line.Type == "item" || line.Type == "response_item" {
		return lineItemHarnessRealtimeSessionEndInput(line.ItemMetadata)
	}
	return false
}

func lineItemHarnessRealtimeSessionEndInput(raw json.RawMessage) bool {
	if rawJSONNull(raw) {
		return false
	}
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return false
	}
	for _, container := range []map[string]any{
		object,
		mapValue(object, "internal_chat_message_metadata_passthrough"),
		mapValue(object, "metadata"),
		mapValue(object, "harness_metadata"),
	} {
		if container == nil {
			continue
		}
		if value, ok := container["realtime_session_end_input"].(bool); ok && value {
			return true
		}
	}
	return false
}

// realtimeCarryoverItem reconstructs the model-visible user context saved by a
// realtime session-end receipt (Rust Session::realtime_carryover_input). The
// returned item is ordinary user context, not a user turn boundary.
func realtimeCarryoverItem(line *Line) (Item, bool) {
	if line == nil || line.Type != "realtime_item" {
		return Item{}, false
	}
	realtimeItem, ok := decodeRolloutRealtimeItem(line)
	if !ok {
		return Item{}, false
	}
	inputItemID, input, observedAtMS, ok := realtimeSessionEndInput(realtimeItem)
	if !ok || inputItemID == "" {
		return Item{}, false
	}
	passthrough := map[string]any{
		"content_item_kinds":    []string{"user.text"},
		"content_item_metadata": []map[string]any{{"provenance": map[string]any{"type": "user"}}},
	}
	if observedAtMS != nil {
		passthrough["create_time"] = float64(*observedAtMS) / 1000.0
	}
	payload := map[string]any{
		"id":      inputItemID,
		"type":    "message",
		"role":    "user",
		"content": []map[string]any{{"type": "input_text", "text": input}},
		"internal_chat_message_metadata_passthrough": passthrough,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return Item{}, false
	}
	return Item{
		ID:      inputItemID,
		Type:    "message",
		Role:    "user",
		Text:    input,
		Content: []ContentPart{{Type: "input_text", Text: input}},
		Raw:     encoded,
		Data: map[string]any{
			"harness_metadata": json.RawMessage(`{"client_authored":false,"realtime_session_end_input":true}`),
		},
	}, true
}

func rawRolloutContentItems(raw json.RawMessage) ([]eventmap.ContentItem, bool) {
	if rawJSONNull(raw) {
		return nil, false
	}
	var rawParts []json.RawMessage
	if json.Unmarshal(raw, &rawParts) != nil {
		return nil, false
	}
	out := make([]eventmap.ContentItem, 0, len(rawParts))
	for i := range rawParts {
		var part map[string]json.RawMessage
		if json.Unmarshal(rawParts[i], &part) != nil || part == nil {
			return nil, false
		}
		rawType, ok := part["type"]
		if !ok || rawJSONNull(rawType) {
			return nil, false
		}
		var typeText string
		if json.Unmarshal(rawType, &typeText) != nil {
			return nil, false
		}
		kind := eventmap.ContentKind(strings.ToLower(strings.TrimSpace(typeText)))
		if kind == "" {
			return nil, false
		}
		text := ""
		if kind == eventmap.ContentInputText || kind == eventmap.ContentOutputText {
			rawText, exists := part["text"]
			if !exists || rawJSONNull(rawText) {
				return nil, false
			}
			if json.Unmarshal(rawText, &text) != nil {
				return nil, false
			}
		}
		out = append(out, eventmap.ContentItem{Kind: kind, Text: text})
	}
	return out, true
}

func isInterAgentInstructionContent(content []eventmap.ContentItem) bool {
	if len(content) != 1 {
		return false
	}
	kind := strings.ToLower(string(content[0].Kind))
	if kind != "input_text" && kind != "output_text" {
		return false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(content[0].Text), &object) != nil || object == nil {
		return false
	}
	author, hasAuthor := object["author"]
	recipient, hasRecipient := object["recipient"]
	contentValue, hasContent := object["content"]
	trigger, hasTrigger := object["trigger_turn"]
	if !hasAuthor || !hasRecipient || !hasContent || !hasTrigger {
		return false
	}
	if _, ok := rawAgentPath(author); !ok {
		return false
	}
	if _, ok := rawAgentPath(recipient); !ok {
		return false
	}
	var text string
	if json.Unmarshal(contentValue, &text) != nil {
		return false
	}
	var triggerTurn bool
	if json.Unmarshal(trigger, &triggerTurn) != nil {
		return false
	}
	if value, exists := object["other_recipients"]; exists {
		if rawJSONNull(value) {
			// Vec<AgentPath> with serde(default): absent is valid, explicit
			// null is a type error.
			return false
		}
		var recipients []json.RawMessage
		if json.Unmarshal(value, &recipients) != nil {
			return false
		}
		for i := range recipients {
			if path, ok := rawAgentPath(recipients[i]); !ok || path == "" {
				return false
			}
		}
	}
	if value, exists := object["id"]; exists && !rawJSONNull(value) {
		var id string
		if json.Unmarshal(value, &id) != nil {
			return false
		}
	}
	if value, exists := object["encrypted_content"]; exists && !rawJSONNull(value) {
		var encrypted string
		if json.Unmarshal(value, &encrypted) != nil {
			return false
		}
	}
	if value, exists := object["internal_chat_message_metadata_passthrough"]; exists && !rawJSONNull(value) {
		var passthrough map[string]json.RawMessage
		if json.Unmarshal(value, &passthrough) != nil {
			return false
		}
	}
	return true
}

func rawAgentPath(raw json.RawMessage) (string, bool) {
	if rawJSONNull(raw) {
		return "", false
	}
	var path string
	if json.Unmarshal(raw, &path) != nil {
		return "", false
	}
	if path == "/morpheus" {
		return path, true
	}
	if path == "/root" {
		return path, true
	}
	if !strings.HasPrefix(path, "/root/") || strings.HasSuffix(path, "/") {
		return "", false
	}
	for _, segment := range strings.Split(strings.TrimPrefix(path, "/root/"), "/") {
		if segment == "" || segment == "root" || segment == "." || segment == ".." {
			return "", false
		}
		for _, ch := range segment {
			if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' {
				continue
			}
			return "", false
		}
	}
	return path, true
}

func isRolloutAgentMessageItem(raw json.RawMessage) bool {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return false
	}
	author, hasAuthor := object["author"]
	recipient, hasRecipient := object["recipient"]
	content, hasContent := object["content"]
	if !hasAuthor || !hasRecipient || !hasContent {
		return false
	}
	for _, value := range []json.RawMessage{author, recipient} {
		if rawJSONNull(value) {
			return false
		}
		var text string
		if json.Unmarshal(value, &text) != nil {
			return false
		}
	}
	if rawJSONNull(content) {
		return false
	}
	var parts []json.RawMessage
	if json.Unmarshal(content, &parts) != nil {
		return false
	}
	for i := range parts {
		var part map[string]json.RawMessage
		if json.Unmarshal(parts[i], &part) != nil || part == nil {
			return false
		}
		rawType, ok := part["type"]
		if !ok || rawJSONNull(rawType) {
			return false
		}
		var kind string
		if json.Unmarshal(rawType, &kind) != nil {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "input_text":
			value, exists := part["text"]
			if !exists || rawJSONNull(value) {
				return false
			}
			var text string
			if json.Unmarshal(value, &text) != nil {
				return false
			}
		case "encrypted_content":
			value, exists := part["encrypted_content"]
			if !exists || rawJSONNull(value) {
				return false
			}
			var encrypted string
			if json.Unmarshal(value, &encrypted) != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// reconstructRolloutHistory is the Go counterpart of Rust
// `ContextManager::reconstruct_rollout` for the fields Go persists on a thread
// record. It replays rollback segments in reverse, then rebuilds the
// model-visible history from the newest surviving replacement checkpoint.
func reconstructRolloutHistory(lines []Line, fallback time.Time) reconstructedRolloutHistory {
	hasLegacy := false
	fallbackNumber := uint64(0)
	for i := range lines {
		if lines[i].Type != "compacted" {
			continue
		}
		fields := decodeCompactedPayloadFields(lines[i].Payload)
		if !fields.Present {
			// Rust skips undecodable rollout items while counting/selecting
			// compactions, so malformed compacted rows do not poison replay.
			continue
		}
		if fallbackNumber < ^uint64(0) {
			fallbackNumber++
		}
		if fields.WindowNumber == nil {
			hasLegacy = true
		}
	}
	var initial reconstructedContextWindow
	hasInitial := false
	if !hasLegacy {
		for i := range lines {
			if lines[i].Meta == nil {
				continue
			}
			if w, ok := reconstructedWindowFromSessionContextWindow(lines[i].Meta.ContextWindow); ok {
				initial = w
				hasInitial = true
				break
			}
		}
	}
	historyMode := historyModeFromLines(lines)
	selected, selectedIndex, selectedOK := selectInputCompaction(lines, historyMode)
	replayItems := lines
	var input *compactionSurvivingCheckpoint
	if selectedOK && selectedIndex >= 0 {
		replacement, okItems := compactedPayloadReplacementHistory(lines[selectedIndex].Payload)
		if okItems {
			input = &compactionSurvivingCheckpoint{
				LineIndex: selectedIndex, Line: &lines[selectedIndex],
				Payload: lines[selectedIndex].Payload, Replacement: replacement,
				SuffixStart: selectedIndex + 1,
			}
			replayItems = lines[selectedIndex+1:]
		}
	}

	checkpoint := input
	var window reconstructedContextWindow
	windowSet := false
	if input != nil {
		if candidate, ok := reconstructedWindowFromCompaction(*selected); ok {
			window, windowSet = candidate, true
		}
	}
	pendingRollback := 0
	type segmentState struct {
		window       *reconstructedContextWindow
		checkpoint   *compactionSurvivingCheckpoint
		countsAsUser bool
	}
	active := &segmentState{}
	finalize := func(segment *segmentState) {
		if segment == nil {
			return
		}
		if pendingRollback > 0 {
			if segment.countsAsUser {
				pendingRollback--
			}
			return
		}
		if checkpoint == nil && segment.checkpoint != nil {
			checkpoint = segment.checkpoint
		}
		if !windowSet && segment.window != nil {
			window = *segment.window
			windowSet = true
		}
	}
	for i := len(replayItems) - 1; i >= 0; i-- {
		originalIndex := i
		if input != nil {
			originalIndex = selectedIndex + 1 + i
		}
		line := &replayItems[i]
		if line.ThreadRolledBack != nil {
			pendingRollback += int(line.ThreadRolledBack.NumTurns)
			continue
		}
		if line.Type == "event_msg" {
			payload, decoded := rolloutEventPayloadFromLine(line)
			if decoded && normalizeRolloutEventType(payload.Type) == "turn_started" {
				finalize(active)
				active = &segmentState{}
				continue
			}
			if decoded && normalizeRolloutEventType(payload.Type) == "user_message" {
				active.countsAsUser = true
				continue
			}
			continue
		}
		if line.Type == "inter_agent_communication" {
			active.countsAsUser = true
			continue
		}
		if line.Type == "realtime_item" && lineRolloutRealtimeSessionEndInput(line) {
			continue
		}
		if line.Type == "compacted" {
			fields := decodeCompactedPayloadFields(line.Payload)
			if !fields.Present {
				continue
			}
			_, imported := importedCompactionCheckpoint(line.Payload)
			if candidate, has := reconstructedWindowFromCompaction(fields); has && active.window == nil {
				active.window = &candidate
			}
			// Only the newest native replacement checkpoint inside a segment
			// survives. Imported summary checkpoints preserve prior scrollback
			// and only advance the context window; model replay truncates them
			// separately.
			if !imported && isNativeCompactionCheckpoint(line.Payload) && active.checkpoint == nil && fields.HasReplacement {
				replacement, okItems := compactedPayloadReplacementHistory(line.Payload)
				if okItems {
					active.checkpoint = &compactionSurvivingCheckpoint{
						LineIndex: originalIndex, Line: line, Payload: line.Payload, Replacement: replacement, SuffixStart: originalIndex + 1,
					}
				}
			}
			continue
		}
		if rolloutLineCountsAsInstructionBoundary(line) {
			active.countsAsUser = true
		}
	}
	finalize(active)

	if !windowSet {
		if hasInitial {
			window = initial
		} else {
			window = reconstructedContextWindow{Number: fallbackNumber, HasWindow: fallbackNumber > 0, Source: "fallback"}
		}
	}

	replayHistory := replayRolloutHistory(lines, checkpoint, fallback)
	return reconstructedRolloutHistory{
		Items: replayHistory.Items, Turns: replayHistory.Turns, Window: window, Checkpoint: checkpoint,
		HistoryBase: replayHistory.HistoryBase, HistorySuffix: replayHistory.HistorySuffix,
	}
}

func historyModeFromLines(lines []Line) string {
	for i := range lines {
		if lines[i].Meta != nil {
			return lines[i].Meta.HistoryMode
		}
	}
	return ""
}

type rolloutReplayedHistory struct {
	Items         []session.Item
	Turns         []session.TurnSnapshot
	HistoryBase   []session.Item
	HistorySuffix []session.Item
}

// replayRolloutHistory rebuilds model-visible history using the surviving
// checkpoint chosen by reverse segment replay. A surviving replacement seeds
// history and only its suffix is replayed. If no checkpoint survives, the full
// rollout is replayed, while replacement compactions inside rolled-back
// segments are ignored so the original items remain available to the rollback.
func rolloutRealtimeTailIDs(lines []Line) map[string]bool {
	tailIDs := map[string]bool{}
	for i := range lines {
		if lines[i].Type != "realtime_item" {
			continue
		}
		item, ok := decodeRolloutRealtimeItem(&lines[i])
		if !ok {
			continue
		}
		if inputItemID, _, _, ok := realtimeSessionEndInput(item); ok && inputItemID != "" {
			tailIDs[inputItemID] = true
		}
	}
	return tailIDs
}

func replayRolloutHistory(lines []Line, checkpoint *compactionSurvivingCheckpoint, fallback time.Time) rolloutReplayedHistory {
	builder := newRolloutReplayBuilder(fallback)
	appendExisting := func(items []Item, at time.Time, indexOffset int) {
		for j := range items {
			sessionItem := SessionItemFromRolloutItem(&items[j], at, indexOffset+j)
			if sessionItem.ID == "" {
				continue
			}
			builder.appendExistingItem(sessionItem)
		}
	}
	var suffix []Line
	start := 0
	if checkpoint != nil {
		start = checkpoint.SuffixStart
		if start < 0 {
			start = 0
		}
		if start > len(lines) {
			start = len(lines)
		}
	}
	if start < len(lines) {
		suffix = lines[start:]
	}
	tailIDs := rolloutRealtimeTailIDs(suffix)
	savedTails := map[string]bool{}
	if checkpoint != nil {
		if items, ok := compactedPayloadReplacementHistory(checkpoint.Line.Payload); ok {
			builder.rolloutOrdinal = uint64(checkpoint.LineIndex + 1)
			builder.resetForCompactedReplacement()
			appendExisting(items, lineItemCreatedAt(checkpoint.Line, fallback), 0)
			for j := range builder.items {
				if tailIDs[builder.items[j].ID] {
					savedTails[builder.items[j].ID] = true
				}
			}
			builder.HistoryBase = append([]session.Item(nil), builder.items...)
		}
		for i := start; i < len(lines); i++ {
			builder.rolloutOrdinal = uint64(i + 1)
			replayOneRolloutLine(builder, &lines[i], i, fallback, true, savedTails)
		}
	} else {
		for i := 0; i < len(lines); i++ {
			builder.rolloutOrdinal = uint64(i + 1)
			replayOneRolloutLine(builder, &lines[i], i, fallback, false, savedTails)
		}
	}
	items, turns := builder.finish()
	if checkpoint != nil {
		builder.HistorySuffix = append([]session.Item(nil), items...)
	}
	return rolloutReplayedHistory{
		Items: items, Turns: turns,
		HistoryBase: builder.HistoryBase, HistorySuffix: builder.HistorySuffix,
	}
}

func replayOneRolloutLine(builder *rolloutReplayBuilder, line *Line, index int, fallback time.Time, survivedCheckpoint bool, savedTails map[string]bool) {
	if line.ThreadRolledBack != nil {
		builder.rollback(int(line.ThreadRolledBack.NumTurns))
		return
	}
	if line.Type == "realtime_item" {
		item, ok := realtimeCarryoverItem(line)
		if !ok {
			return
		}
		if savedTails[item.ID] {
			return
		}
		savedTails[item.ID] = true
		sessionItem := SessionItemFromRolloutItem(&item, lineItemCreatedAt(line, fallback), index)
		if sessionItem.ID == "" {
			return
		}
		builder.appendExistingItem(sessionItem)
		return
	}
	if line.Type == "compacted" {
		fields := decodeCompactedPayloadFields(line.Payload)
		if !fields.Present {
			return
		}
		if fields.HasReplacement {
			if _, imported := importedCompactionCheckpoint(line.Payload); imported {
				builder.markCompacted(index)
				builder.markImportedCompaction(index)
				return
			}
			if survivedCheckpoint {
				// Any replacement after the surviving checkpoint is newer and still
				// belongs to the suffix; a second replacement cannot appear before
				// it because only the newest was selected.
				return
			}
			// Reverse replay already rejected this replacement because its turn
			// was rolled back. Replaying the original items is required so the
			// rollback can locate the removed user-turn boundary.
			builder.markCompacted(index)
			return
		}
		replayLegacyCompactedHistory(builder, fields)
		return
	}
	if line.Type == "inter_agent_communication" {
		if item, ok := interAgentCommunicationRolloutItem(line); ok {
			sessionItem := SessionItemFromRolloutItem(&item, lineItemCreatedAt(line, fallback), index)
			if sessionItem.ID != "" {
				builder.appendExistingItem(sessionItem)
			}
		}
		return
	}
	if line.Type == "event_msg" && builder.handleEventLine(line, index) {
		return
	}
	item, ok := ItemFromLine(line)
	if !ok {
		return
	}
	sessionItem := SessionItemFromRolloutItem(item, lineItemCreatedAt(line, fallback), index)
	if sessionItem.ID == "" {
		return
	}
	builder.appendExistingItem(sessionItem)
}

// replayLegacyCompactedHistory mirrors Rust's
// compact::build_compacted_history when a compacted item has no
// replacement_history. The legacy checkpoint replaces the currently replayed
// history with retained pinned/user items plus the generated summary.
func replayLegacyCompactedHistory(builder *rolloutReplayBuilder, fields compactedPayloadFields) {
	if builder == nil {
		return
	}
	history := make([]compact.Item, 0, len(builder.items))
	for i := range builder.items {
		compactItem, ok := compactItemFromSessionItem(&builder.items[i])
		if ok {
			history = append(history, compactItem)
		}
	}
	rebuilt := compact.BuildLocalCompactedHistory(history, fields.Message, nil)
	builder.resetForCompactedReplacement()
	for i := range rebuilt {
		item, ok := sessionItemFromLegacyCompactItem(&rebuilt[i])
		if !ok {
			continue
		}
		builder.appendExistingItem(item)
	}
}

func compactItemFromSessionItem(item *session.Item) (compact.Item, bool) {
	if item == nil || !session.ModelVisibleHistoryItem(item) {
		return compact.Item{}, false
	}
	out := compact.Item{
		ID:                     item.ID,
		Type:                   item.Type,
		Role:                   item.Role,
		Name:                   item.Name,
		Namespace:              item.Namespace,
		CallID:                 item.CallID,
		Text:                   item.Text,
		Kind:                   firstNonEmptyString(stringFromMap(item.Metadata, "kind"), stringFromMap(item.Data, "kind")),
		TurnID:                 firstNonEmptyString(stringFromMap(item.Metadata, "turnId"), stringFromMap(item.Metadata, "turn_id"), stringFromMap(item.Data, "turnId"), stringFromMap(item.Data, "turn_id")),
		Created:                item.CreatedAt,
		Data:                   cloneAnyMap(item.Data),
		Raw:                    append(json.RawMessage(nil), item.Raw...),
		HistorySequence:        session.ItemHistorySequence(item),
		SampledThroughSequence: session.ItemSampledThroughSequence(item),
	}
	for i := range item.Content {
		part := item.Content[i]
		out.Content = append(out.Content, compact.ContentPart{
			Type:     part.Type,
			Text:     part.Text,
			ImageURL: part.ImageURL,
			FileID:   part.FileID,
			AudioURL: part.AudioURL,
			Detail:   part.Detail,
		})
	}
	return out, true
}

func sessionItemFromLegacyCompactItem(item *compact.Item) (session.Item, bool) {
	if item == nil {
		return session.Item{}, false
	}
	rolloutItem := Item{
		ID:       item.ID,
		Type:     item.Type,
		Role:     item.Role,
		Text:     item.Text,
		Name:     item.Name,
		CallID:   item.CallID,
		Content:  make([]ContentPart, 0, len(item.Content)),
		Data:     cloneAnyMap(item.Data),
		Raw:      append(json.RawMessage(nil), item.Raw...),
		Metadata: map[string]any{},
	}
	for i := range item.Content {
		part := item.Content[i]
		rolloutItem.Content = append(rolloutItem.Content, ContentPart{
			Type:     part.Type,
			Text:     part.Text,
			ImageURL: part.ImageURL,
			FileID:   part.FileID,
			AudioURL: part.AudioURL,
			Detail:   part.Detail,
		})
	}
	if item.TurnID != "" {
		rolloutItem.Metadata["turnId"] = item.TurnID
	}
	if item.Kind != "" {
		rolloutItem.Metadata["kind"] = item.Kind
	}
	if rolloutItem.Type == "" {
		rolloutItem.Type = "message"
	}
	if rolloutItem.Role == "" && rolloutItem.Type == "message" {
		rolloutItem.Role = "user"
	}
	sessionItem := SessionItemFromRolloutItem(&rolloutItem, item.Created, 0)
	if item.Kind != "" {
		if sessionItem.Metadata == nil {
			sessionItem.Metadata = map[string]any{}
		}
		sessionItem.Metadata["kind"] = item.Kind
	}
	return sessionItem, true
}

func interAgentCommunicationRolloutItem(line *Line) (Item, bool) {
	if line == nil || line.Type != "inter_agent_communication" {
		return Item{}, false
	}
	raw := line.Item
	if len(raw) == 0 {
		raw = line.Payload
	}
	if len(raw) == 0 {
		return Item{}, false
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil || payload == nil {
		return Item{}, false
	}
	author := stringFromAny(payload["author"])
	recipient := stringFromAny(payload["recipient"])
	if _, ok := rawAgentPath(json.RawMessage(strconvQuote(author))); !ok || author == "" {
		return Item{}, false
	}
	if _, ok := rawAgentPath(json.RawMessage(strconvQuote(recipient))); !ok || recipient == "" {
		return Item{}, false
	}
	content := stringFromAny(payload["content"])
	triggerTurn, _ := payload["trigger_turn"].(bool)
	messageType := "MESSAGE"
	if triggerTurn {
		messageType = "NEW_TASK"
	}
	encrypted := stringFromAny(payload["encrypted_content"])
	parts := []any{}
	if encrypted != "" {
		parts = append(parts,
			map[string]any{"type": "input_text", "text": "Message Type: " + messageType + "\nTask name: " + recipient + "\nSender: " + author + "\nPayload:\n"},
			map[string]any{"type": "encrypted_content", "encrypted_content": encrypted},
		)
	} else {
		parts = append(parts, map[string]any{"type": "input_text", "text": content})
	}
	id := stringFromAny(payload["id"])
	modelInput := map[string]any{
		"type":      "agent_message",
		"author":    author,
		"recipient": recipient,
		"content":   parts,
	}
	if id != "" {
		modelInput["id"] = id
	}
	if passthrough, ok := payload["internal_chat_message_metadata_passthrough"]; ok && passthrough != nil {
		modelInput["internal_chat_message_metadata_passthrough"] = passthrough
	}
	encoded, err := json.Marshal(modelInput)
	if err != nil {
		return Item{}, false
	}
	item := Item{ID: id, Type: "agent_message", Raw: encoded}
	return item, true
}

func strconvQuote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
