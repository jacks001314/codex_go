package session

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"codex_go/model"
	"codex_go/utils"
)

type HistoryBuildOptions struct {
	IncludeToolOutputs bool
	CWD                string
	// TruncationPolicy is the replaying model's tool-output policy. A saved
	// history budget always wins; this policy only bounds outputs recorded
	// before #44248 or authored outside the harness.
	TruncationPolicy *utils.TruncationPolicy
}

const historyTruncationTokenLimitKey = "fallback_token_limit_override"

// ApplyHistoryTruncationBudget records the originating history budget on a
// function or custom tool output and bounds its persisted body with it (Rust
// #44248 `record_annotated_conversation_items` +
// `ContextManager::record_annotated_items`). The token budget includes the 20%
// serialization allowance exactly once; a budget already carried by the output
// is a tool-specific override and is preserved unchanged.
func ApplyHistoryTruncationBudget(item *Item, policy *utils.TruncationPolicy, functionOrCustom bool) {
	if item == nil || !functionOrCustom {
		return
	}
	if toolAudioBudgetAppliedForItem(item) {
		return
	}
	limit, ok := historyTruncationTokenLimit(item)
	if !ok {
		if policy == nil {
			return
		}
		allowance := policy.WithSerializationAllowance()
		limit = (&allowance).TokenBudget()
		mergeHistoryHarnessMetadata(item, map[string]any{historyTruncationTokenLimitKey: limit})
	}
	ApplyHistoryTruncationLimit(item, limit)
}

// ApplyHistoryTruncationLimit bounds a recorded tool output with an already
// resolved history token limit. Rust `ContextManager::record` uses the same
// limit for the body whether it came from the model policy or a tool override.
func ApplyHistoryTruncationLimit(item *Item, limit int) {
	if item == nil || limit < 0 {
		return
	}
	truncation := utils.TokensPolicy(limit)
	if item.Data != nil {
		if output, present := item.Data["content_items"]; present {
			if truncated, ok := truncateHistoryOutputValue(output, truncation); ok {
				item.Data["content_items"] = truncated
				return
			}
		}
		if output, present := item.Data["output"]; present {
			if truncated, ok := truncateHistoryOutputValue(output, truncation); ok {
				item.Data["output"] = truncated
				if text, ok := truncated.(string); ok {
					item.Text = text
				}
				return
			}
		}
	}
	item.Text = utils.TruncateText(item.Text, truncation)
}

func historyTruncationTokenLimit(item *Item) (int, bool) {
	if item == nil {
		return 0, false
	}
	metadata := harnessMetadata(item.Data)
	value, ok := metadata[historyTruncationTokenLimitKey]
	if !ok {
		return 0, false
	}
	switch typed := value.(type) {
	case int:
		return typed, typed >= 0
	case int64:
		return int(typed), typed >= 0
	case float64:
		return int(typed), typed >= 0 && typed <= float64(^uint(0)>>1)
	case json.Number:
		parsed, err := typed.Int64()
		return int(parsed), err == nil && parsed >= 0
	default:
		return 0, false
	}
}

func toolAudioBudgetAppliedForItem(item *Item) bool {
	if item == nil {
		return false
	}
	applied, _ := harnessMetadata(item.Data)[toolAudioBudgetApplied].(bool)
	return applied
}

func mergeHistoryHarnessMetadata(item *Item, fields map[string]any) {
	if item == nil || len(fields) == 0 {
		return
	}
	metadata := map[string]any{}
	if existing := harnessMetadata(item.Data); existing != nil {
		for key, value := range existing {
			metadata[key] = value
		}
	}
	for key, value := range fields {
		metadata[key] = value
	}
	writeHistoryHarnessMetadata(item, metadata)
}

// writeHistoryHarnessMetadata replaces the whole harness sidecar so a caller can
// drop keys whose positional alignment no longer holds.
func writeHistoryHarnessMetadata(item *Item, metadata map[string]any) {
	if item == nil {
		return
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	item.Data["harness_metadata"] = json.RawMessage(encoded)
}

// truncateHistoryOutputValue applies Rust's
// `truncate_function_output_payload` to a plain-text body or a content-item
// list. It returns false when the value is not a recognized tool-output body.
func truncateHistoryOutputValue(value any, policy utils.TruncationPolicy) (any, bool) {
	if text, ok := value.(string); ok {
		if historyOutputCarriesTruncationMarker(text) {
			return text, true
		}
		return utils.TruncateText(text, policy), true
	}
	items, ok := historyContentItemsFromValue(value)
	if !ok {
		return nil, false
	}
	for _, item := range items {
		if item.Kind == utils.ContentInputText && historyOutputCarriesTruncationMarker(item.Text) {
			return value, true
		}
	}
	return historyContentItemsValue(utils.TruncateFunctionOutputItemsWithPolicy(items, policy)), true
}

func historyOutputCarriesTruncationMarker(text string) bool {
	return strings.Contains(text, "tokens truncated") || strings.Contains(text, "chars truncated")
}

func historyContentItemsFromValue(value any) ([]utils.FunctionCallOutputContentItem, bool) {
	if value == nil {
		return nil, false
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var raw []map[string]any
	if err := json.Unmarshal(encoded, &raw); err != nil {
		return nil, false
	}
	items := make([]utils.FunctionCallOutputContentItem, 0, len(raw))
	for _, entry := range raw {
		kind := historyString(entry["type"])
		item := utils.FunctionCallOutputContentItem{
			Text:             stringValue(entry, "text"),
			ImageURL:         stringValue(entry, "image_url"),
			FileID:           stringValue(entry, "file_id"),
			AudioURL:         stringValue(entry, "audio_url"),
			EncryptedContent: stringValue(entry, "encrypted_content"),
		}
		if detail, ok := entry["detail"].(string); ok {
			item.Detail = &detail
		}
		switch kind {
		case "input_text", "text":
			item.Kind = utils.ContentInputText
		case "input_image", "image":
			item.Kind = utils.ContentInputImage
		case "input_audio", "audio":
			item.Kind = utils.ContentInputAudio
		case "encrypted_content":
			item.Kind = utils.ContentEncryptedContent
		default:
			return nil, false
		}
		items = append(items, item)
	}
	return items, true
}

func historyContentItemsValue(items []utils.FunctionCallOutputContentItem) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		entry := map[string]any{"type": string(item.Kind)}
		switch item.Kind {
		case utils.ContentInputText:
			entry["text"] = item.Text
		case utils.ContentInputImage:
			if item.ImageURL != "" {
				entry["image_url"] = item.ImageURL
			}
			if item.FileID != "" {
				entry["file_id"] = item.FileID
			}
			if item.Detail != nil {
				entry["detail"] = *item.Detail
			}
		case utils.ContentInputAudio:
			if item.FileID != "" {
				entry["file_id"] = item.FileID
			} else {
				entry["audio_url"] = item.AudioURL
			}
		case utils.ContentEncryptedContent:
			entry["encrypted_content"] = item.EncryptedContent
		}
		out = append(out, entry)
	}
	return out
}

func InputItemsFromRecord(record *Record, options *HistoryBuildOptions) []any {
	if record == nil {
		return nil
	}
	return InputItemsFromItems(record.Items, options)
}

// HistoryItemsFromActiveCompaction returns the model-visible items starting at
// the newest imported compaction summary. Native compaction checkpoints are
// represented by rollout replay rather than a persisted marker, so only the
// explicit external import marker activates this truncation.
func HistoryItemsFromActiveCompaction(items []Item) []Item {
	for i := len(items) - 1; i >= 0; i-- {
		if importedCompactionMarker(&items[i]) {
			return items[i:]
		}
	}
	return items
}

// ImportedCompactionMarker reports whether an item is the hidden model-visible
// response half of an external imported compaction summary.
func ImportedCompactionMarker(item *Item) bool {
	return importedCompactionMarker(item)
}

func importedCompactionMarker(item *Item) bool {
	if item == nil {
		return false
	}
	for _, fields := range []map[string]any{item.Metadata, item.Data} {
		if flag, ok := fields["externalImportCompaction"].(bool); ok && flag {
			return true
		}
	}
	return false
}

func InputItemsFromItems(items []Item, options *HistoryBuildOptions) []any {
	items = HistoryItemsFromActiveCompaction(items)
	out := make([]any, 0, len(items))
	for i := range items {
		if input := InputItemFromItem(&items[i], options); input != nil {
			out = append(out, input)
		}
	}
	return normalizeHistoryToolPairs(out)
}

// normalizeHistoryToolPairs mirrors Rust ConversationHistory normalization:
// orphan client tool outputs are removed, while calls interrupted before an
// output was persisted receive a synthetic "aborted" output immediately after
// the call. User and assistant messages are never removed by this pass.
// toolPairKind mirrors Rust's `PairKey`: call IDs are scoped to their output
// kind, and local shell calls share the function kind because upstream
// represents them with a `function_call_output` (Rust #66636).
type toolPairKind int

const (
	toolPairFunction toolPairKind = iota
	toolPairCustom
	toolPairSearch
)

type toolPairKey struct {
	kind toolPairKind
	id   string
}

func historyCallPairKey(item map[string]any) (toolPairKey, bool) {
	callID := historyString(item["call_id"])
	if callID == "" {
		return toolPairKey{}, false
	}
	switch historyString(item["type"]) {
	case "function_call", "local_shell_call":
		return toolPairKey{kind: toolPairFunction, id: callID}, true
	case "custom_tool_call":
		return toolPairKey{kind: toolPairCustom, id: callID}, true
	case "tool_search_call":
		return toolPairKey{kind: toolPairSearch, id: callID}, true
	default:
		return toolPairKey{}, false
	}
}

func historyOutputPairKey(item map[string]any) (toolPairKey, bool) {
	callID := historyString(item["call_id"])
	if callID == "" {
		return toolPairKey{}, false
	}
	switch historyString(item["type"]) {
	case "function_call_output":
		return toolPairKey{kind: toolPairFunction, id: callID}, true
	case "custom_tool_call_output":
		return toolPairKey{kind: toolPairCustom, id: callID}, true
	case "tool_search_output":
		return toolPairKey{kind: toolPairSearch, id: callID}, true
	default:
		return toolPairKey{}, false
	}
}

// toolPairIndex mirrors Rust's `PairIndex`: one membership set per kind.
type toolPairIndex struct {
	functions map[string]bool
	custom    map[string]bool
	searches  map[string]bool
}

func (index *toolPairIndex) add(key toolPairKey) {
	switch key.kind {
	case toolPairCustom:
		if index.custom == nil {
			index.custom = map[string]bool{}
		}
		index.custom[key.id] = true
	case toolPairSearch:
		if index.searches == nil {
			index.searches = map[string]bool{}
		}
		index.searches[key.id] = true
	default:
		if index.functions == nil {
			index.functions = map[string]bool{}
		}
		index.functions[key.id] = true
	}
}

func (index *toolPairIndex) contains(key toolPairKey) bool {
	switch key.kind {
	case toolPairCustom:
		return index.custom[key.id]
	case toolPairSearch:
		return index.searches[key.id]
	default:
		return index.functions[key.id]
	}
}

// syntheticToolPairOutput rebuilds the output an interrupted call never
// persisted, so the call is not left unpaired.
func syntheticToolPairOutput(key toolPairKey) map[string]any {
	switch key.kind {
	case toolPairCustom:
		return map[string]any{"type": "custom_tool_call_output", "call_id": key.id, "output": "aborted"}
	case toolPairSearch:
		return map[string]any{"type": "tool_search_output", "call_id": key.id, "status": "completed", "execution": "client", "tools": []any{}}
	default:
		return map[string]any{"type": "function_call_output", "call_id": key.id, "output": "aborted"}
	}
}

func normalizeHistoryToolPairs(items []any) []any {
	calls := &toolPairIndex{}
	outputs := &toolPairIndex{}
	for _, value := range items {
		item, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if key, ok := historyCallPairKey(item); ok {
			calls.add(key)
		}
		if key, ok := historyOutputPairKey(item); ok {
			outputs.add(key)
		}
	}

	cleaned := make([]any, 0, len(items))
	for _, value := range items {
		item, ok := value.(map[string]any)
		if !ok {
			cleaned = append(cleaned, value)
			continue
		}
		// Rust #39782: standalone named outputs (no call id) are external context
		// and are preserved; only paired outputs without a matching call are
		// orphans. A server-executed tool search output has no client call.
		if key, ok := historyOutputPairKey(item); ok && !calls.contains(key) &&
			!(key.kind == toolPairSearch && historyString(item["execution"]) == "server") {
			continue
		}
		cleaned = append(cleaned, value)
	}

	out := make([]any, 0, len(cleaned)+4)
	for _, value := range cleaned {
		out = append(out, value)
		item, ok := value.(map[string]any)
		if !ok {
			continue
		}
		key, ok := historyCallPairKey(item)
		if !ok || outputs.contains(key) {
			continue
		}
		out = append(out, syntheticToolPairOutput(key))
	}
	return out
}

func historyString(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func InputItemFromItem(item *Item, options *HistoryBuildOptions) any {
	if item == nil {
		return nil
	}
	if sessionItemIsDisplayOnly(item) {
		return nil
	}
	// Trusted configuration updates are reconstructed from their metadata even
	// when the persisted rollout line carries a raw payload: the Raw fast-path
	// below would otherwise treat them as untrusted and drop them (Rust #43110).
	if item.Type == "configuration_update" {
		if !harnessAuthoredConfigurationUpdate(item) {
			return nil
		}
		return configurationUpdateInputItem(item)
	}
	if len(item.Raw) > 0 {
		var raw any
		if err := json.Unmarshal(item.Raw, &raw); err == nil {
			if object, ok := raw.(map[string]any); ok && messageTurnItemPayload(object) {
				return turnItemMessageInputItem(item, object, options)
			}
			if object, ok := raw.(map[string]any); !ok || !legacyRolloutItemWrapper(object) {
				if object, ok := raw.(map[string]any); ok {
					if limit, ok := historyToolOutputTruncationLimit(item, options); ok && historyToolOutputType(historyString(object["type"])) {
						if output, present := object["output"]; present {
							if truncated, ok := truncateHistoryOutputValue(output, utils.TokensPolicy(limit)); ok {
								object["output"] = truncated
							}
						}
					}
				}
				return sanitizeHistoryInputItem(raw)
			}
		}
	}
	if !ModelVisibleHistoryItem(item) {
		return nil
	}
	switch item.Type {
	case "message", "user_message", "agent_message", "assistant_message":
		return messageInputItem(item, options)
	case "imageGeneration", "image_generation", "image_generation_call":
		return imageGenerationInputItem(item)
	case "additional_tools":
		return additionalToolsInputItem(item)
	case "function_call", "custom_tool_call", "tool_search_call":
		return toolCallInputItem(item)
	case "local_shell_call":
		// The shell action only survives in the recorded payload; the display
		// fields cannot rebuild a LocalShellCall response item.
		return nil
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_output":
		if options != nil && !options.IncludeToolOutputs {
			return nil
		}
		return toolOutputInputItem(item, options)
	case "reasoning":
		// Rust replays a Reasoning response item, but the record only keeps the
		// sent payload in Raw. Without it there is no encrypted content to send,
		// and the summary text must never be replayed as a user message.
		return nil
	default:
		if strings.TrimSpace(item.Text) == "" {
			return nil
		}
		return messageInputItem(item, options)
	}
}

// messageTurnItemPayload reports whether a recorded payload is a TurnItem
// message projection (`UserMessage`/`AgentMessage`) whose Responses form must be
// rebuilt from the recorded session fields. The match is exact: `agent_message`
// (snake_case) is a model-visible Responses item used for subagent
// communication, not a TurnItem projection, and must keep its payload.
func messageTurnItemPayload(object map[string]any) bool {
	switch historyString(object["type"]) {
	case "UserMessage", "userMessage", "user_message",
		"AgentMessage", "agentMessage", "assistantMessage", "assistant_message":
		return true
	default:
		return false
	}
}

// turnItemMessageInputItem rebuilds a Responses message from a persisted TurnItem
// message. The TurnItem payload stores content as `text`/`Text` blocks with
// `text_elements`, which the Responses API rejects, so only the text survives.
func turnItemMessageInputItem(item *Item, raw map[string]any, options *HistoryBuildOptions) map[string]any {
	role := firstNonEmpty(item.Role, roleForSessionItemType(item.Type), stringValue(raw, "role"), "user")
	content := contentBlocksFromSessionItem(item, role, options)
	if len(content) == 0 {
		content = contentBlocksFromTurnItemMessage(raw["content"], role, options)
	}
	if len(content) == 0 {
		return nil
	}
	input := map[string]any{
		"type":    "message",
		"role":    role,
		"content": content,
	}
	if id := strings.TrimSpace(item.ResponseItemID); id != "" {
		input["id"] = id
	}
	return input
}

// contentBlocksFromTurnItemMessage converts a TurnItem message `content` array
// into Responses content blocks. The projection keeps images, audio and file
// references beside the text (`text_elements` is display-only), so replaying
// only the text would drop the user's attachments from the model context.
func contentBlocksFromTurnItemMessage(value any, role string, options *HistoryBuildOptions) []map[string]any {
	entries, _ := value.([]any)
	parts := make([]ContentPart, 0, len(entries))
	for _, entry := range entries {
		block, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		part := ContentPart{
			Type:     strings.TrimSpace(stringValue(block, "type")),
			Text:     stringValue(block, "text"),
			ImageURL: firstNonEmpty(stringValue(block, "image_url"), stringValue(block, "path")),
			FileID:   stringValue(block, "file_id"),
			AudioURL: stringValue(block, "audio_url"),
		}
		if detail, ok := block["detail"].(string); ok && strings.TrimSpace(detail) != "" {
			part.Detail = &detail
		}
		if part.Type == "" {
			continue
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return nil
	}
	return contentBlocksFromSessionItem(&Item{Content: parts}, role, options)
}

// additionalToolsInputItem rebuilds a model-authored additional_tools response
// item from a recorded session item (Rust keeps `ResponseItem::AdditionalTools`
// in history; the protocol has no TurnItem variant for it, #50435).
func additionalToolsInputItem(item *Item) map[string]any {
	if item == nil {
		return nil
	}
	tools, ok := item.Data["tools"]
	if !ok || tools == nil {
		return nil
	}
	out := map[string]any{
		"type":  "additional_tools",
		"role":  firstNonEmpty(item.Role, "developer"),
		"tools": tools,
	}
	if id := strings.TrimSpace(item.ID); id != "" {
		out["id"] = id
	}
	return out
}

// configurationUpdateInputItem reconstructs a trusted, harness-authored
// configuration_update response item for model-history replay.
func configurationUpdateInputItem(item *Item) map[string]any {
	if item == nil {
		return nil
	}
	reasoning := mapValue(item.Data, "reasoning")
	effort := strings.TrimSpace(stringValue(reasoning, "effort"))
	if effort == "" {
		return nil
	}
	return map[string]any{
		"type":      "configuration_update",
		"reasoning": map[string]any{"effort": effort},
	}
}

// harnessAuthoredConfigurationUpdate reports whether a persisted
// configuration_update item carries trusted harness provenance.
func harnessAuthoredConfigurationUpdate(item *Item) bool {
	if item == nil || item.Type != "configuration_update" {
		return false
	}
	metadata := harnessMetadata(item.Data)
	value, _ := metadata["harness_authored_configuration"].(bool)
	return value
}

func harnessMetadata(data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	switch value := data["harness_metadata"].(type) {
	case map[string]any:
		return value
	case json.RawMessage:
		var decoded map[string]any
		if json.Unmarshal(value, &decoded) == nil {
			return decoded
		}
	case string:
		var decoded map[string]any
		if json.Unmarshal([]byte(value), &decoded) == nil {
			return decoded
		}
	}
	return nil
}

func legacyRolloutItemWrapper(object map[string]any) bool {
	if object == nil {
		return false
	}
	for _, key := range []string{"metadata", "data", "raw", "response_id"} {
		if _, ok := object[key]; ok {
			return true
		}
	}
	itemType := historyString(object["type"])
	_, hasText := object["text"]
	if hasText && (itemType == "message" || itemType == "user_message" || itemType == "agent_message" || itemType == "assistant_message") {
		return true
	}
	// Persisted TurnItem message payloads (`UserMessage`, `AgentMessage`) are
	// display projections. Rebuild the Responses message from the recorded
	// session fields instead of forwarding their wire shape. The match is
	// case-sensitive: snake_case `agent_message` is a model-visible Responses
	// item used for subagent communication, not a TurnItem projection.
	switch itemType {
	case "UserMessage", "userMessage", "user_message",
		"AgentMessage", "agentMessage", "AssistantMessage", "assistantMessage", "assistant_message":
		return true
	default:
		return false
	}
}

func imageGenerationInputItem(item *Item) map[string]any {
	result := firstNonEmpty(stringValue(item.Data, "result"), item.Text)
	status := model.NormalizeImageGenerationStatus(firstNonEmpty(item.Status, stringValue(item.Data, "status")), result)
	out := map[string]any{
		"id":     item.ID,
		"type":   "image_generation_call",
		"status": status,
		"result": result,
	}
	if revised := firstNonEmpty(stringValue(item.Data, "revised_prompt"), stringValue(item.Data, "revisedPrompt")); revised != "" {
		out["revised_prompt"] = revised
	}
	return out
}

func messageInputItem(item *Item, options *HistoryBuildOptions) map[string]any {
	role := firstNonEmpty(item.Role, roleForSessionItemType(item.Type), "user")
	content := contentBlocksFromSessionItem(item, role, options)
	if len(content) == 0 {
		return nil
	}
	input := map[string]any{
		"type":    "message",
		"role":    role,
		"content": content,
	}
	// Rust #57538: host-assigned user input ids (`msg_input_<uuid>`) and the
	// generated `msg_<uuid>` ids survive history replay.
	if id := strings.TrimSpace(item.ResponseItemID); id != "" {
		input["id"] = id
	}
	return input
}

func toolCallInputItem(item *Item) map[string]any {
	callID := firstNonEmpty(item.CallID, stringValue(item.Data, "call_id"), item.ID)
	switch item.Type {
	case "custom_tool_call":
		out := map[string]any{
			"id":      item.ID,
			"type":    "custom_tool_call",
			"call_id": callID,
			"name":    firstNonEmpty(item.Name, stringValue(item.Data, "name"), stringValue(item.Metadata, "toolName")),
			"input":   firstNonEmpty(item.Text, stringValue(item.Data, "input")),
		}
		if namespace := firstNonEmpty(item.Namespace, stringValue(item.Data, "namespace")); namespace != "" {
			out["namespace"] = namespace
		}
		return out
	case "tool_search_call":
		out := map[string]any{
			"id":        item.ID,
			"type":      "tool_search_call",
			"call_id":   callID,
			"execution": firstNonEmpty(item.Status, stringValue(item.Data, "execution"), "client"),
		}
		if search := mapValue(item.Data, "arguments"); search != nil {
			out["arguments"] = search
		} else if search := mapValue(item.Data, "search"); search != nil {
			out["arguments"] = search
		} else if strings.TrimSpace(item.Text) != "" {
			var decoded map[string]any
			if err := json.Unmarshal([]byte(item.Text), &decoded); err == nil {
				out["arguments"] = decoded
			}
		}
		if _, ok := out["arguments"]; !ok {
			out["arguments"] = nil
		}
		return out
	default:
		out := map[string]any{
			"id":        item.ID,
			"type":      "function_call",
			"call_id":   callID,
			"name":      firstNonEmpty(item.Name, stringValue(item.Data, "name"), stringValue(item.Metadata, "toolName")),
			"arguments": firstNonEmpty(item.Text, stringValue(item.Data, "arguments")),
		}
		if namespace := firstNonEmpty(item.Namespace, stringValue(item.Data, "namespace")); namespace != "" {
			out["namespace"] = namespace
		}
		return out
	}
}

func sanitizeHistoryInputItem(input any) any {
	switch typed := input.(type) {
	case map[string]any:
		itemType, _ := typed["type"].(string)
		if !modelVisibleResponseItem(typed) {
			return nil
		}
		// Harness metadata records provenance for storage and compaction; it is
		// not part of the model-visible item (Rust #52671 keeps retention
		// annotations out of model requests). Sanitizer replay sources are the
		// exception: request preparation needs them to reproduce saved images.
		replaySources := harnessImageReplaySources(typed["harness_metadata"])
		delete(typed, "harness_metadata")
		// Preserve harness-owned content classifications through history
		// sanitization: content_item_kinds are model-visible and must survive
		// (Rust #40264 preserves message/passthrough metadata on truncation).
		passthrough, _ := typed["internal_chat_message_metadata_passthrough"].(map[string]any)
		delete(typed, "internal_chat_message_metadata_passthrough")
		if passthrough != nil {
			preserved := map[string]any{}
			if kinds, ok := passthrough["content_item_kinds"]; ok {
				preserved["content_item_kinds"] = kinds
			}
			if metadata, ok := passthrough["content_item_metadata"]; ok {
				preserved["content_item_metadata"] = metadata
			}
			if replaySources != nil {
				preserved["image_replay_sources"] = replaySources
			}
			if len(preserved) > 0 {
				typed["internal_chat_message_metadata_passthrough"] = preserved
			}
		} else if replaySources != nil {
			typed["internal_chat_message_metadata_passthrough"] = map[string]any{"image_replay_sources": replaySources}
		}
		if itemType == "message" {
			// Rust's ResponseItem::Message always carries a role, so a legacy
			// record without one (an older TurnItem projection) still replays as
			// a user message instead of failing provider validation.
			if role, _ := typed["role"].(string); strings.TrimSpace(role) == "" {
				typed["role"] = "user"
			}
			normalizeHistoryMessageContentTypes(typed)
		}
		if itemType == "image_generation_call" {
			result, _ := typed["result"].(string)
			status, _ := typed["status"].(string)
			typed["status"] = model.NormalizeImageGenerationStatus(status, result)
		}
		if namespace, ok := typed["namespace"]; ok {
			switch value := namespace.(type) {
			case string:
				if strings.TrimSpace(value) == "" {
					delete(typed, "namespace")
				}
			case nil:
				delete(typed, "namespace")
			}
		}
		return typed
	default:
		return input
	}
}

// harnessImageReplaySources reads the sanitizer replay records out of an item's
// harness metadata so request preparation can consult them on later turns.
func harnessImageReplaySources(value any) any {
	var metadata map[string]any
	switch typed := value.(type) {
	case map[string]any:
		metadata = typed
	case json.RawMessage:
		_ = json.Unmarshal(typed, &metadata)
	case string:
		if strings.TrimSpace(typed) != "" {
			_ = json.Unmarshal([]byte(typed), &metadata)
		}
	}
	if metadata == nil {
		return nil
	}
	return metadata["image_replay_sources"]
}

// normalizeHistoryMessageContentTypes rewrites message content block types to
// the Responses API vocabulary in place. Session and rollout items store user
// text as "text" (matching the app-server protocol), but the API only accepts
// input_text/output_text/input_image/input_file.
func normalizeHistoryMessageContentTypes(message map[string]any) {
	role, _ := message["role"].(string)
	switch content := message["content"].(type) {
	case []any:
		for _, entry := range content {
			if block, ok := entry.(map[string]any); ok {
				normalizeHistoryContentBlock(block, role)
			}
		}
	case []map[string]any:
		for _, block := range content {
			normalizeHistoryContentBlock(block, role)
		}
	}
}

func normalizeHistoryContentBlock(block map[string]any, role string) {
	value, _ := block["type"].(string)
	if normalized, ok := normalizedHistoryContentType(value, role); ok {
		block["type"] = normalized
	}
	// text_elements is an app-server protocol field, not part of the
	// Responses API message content.
	delete(block, "text_elements")
	delete(block, "textElements")
}

// normalizedHistoryItemType folds the two naming styles Go's record uses for
// the same vocabulary: response items are snake_case (`function_call`) while
// public TurnItem names are camelCase (`commandExecution`).
func normalizedHistoryItemType(itemType string) string {
	return strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(strings.TrimSpace(itemType)))
}

// modelVisibleResponseItem mirrors Rust `is_api_message`
// (core/src/context_manager/history.rs): the response-item types that make up
// the model-visible conversation. TUI TurnItems, internal system messages,
// compaction triggers, configuration updates without harness provenance, and
// unknown provider items are not part of the request. The caller supplies
// provenance for configuration updates before they reach this predicate.
func modelVisibleResponseItem(item map[string]any) bool {
	// Response items use the lowercase snake_case wire vocabulary while Go's
	// TurnItem projections are PascalCase or camelCase (`Reasoning`,
	// `contextCompaction`, `UserMessage`), so the comparison stays exact: a
	// display payload must never pass for a response item that shares its name.
	switch strings.TrimSpace(historyString(item["type"])) {
	case "message":
		return !strings.EqualFold(historyString(item["role"]), "system")
	case "additional_tools", "agent_message", "function_call_output", "function_call",
		"tool_search_call", "tool_search_output", "custom_tool_call",
		"custom_tool_call_output", "local_shell_call", "reasoning", "web_search_call",
		"image_generation_call", "compaction", "context_compaction":
		return true
	default:
		return false
	}
}

// sessionItemIsDisplayOnly marks transcript-only projections that mirror a
// Rust TurnItem without a backing model-visible ResponseItem.
func sessionItemIsDisplayOnly(item *Item) bool {
	if item == nil {
		return false
	}
	if value, _ := item.Metadata["displayOnly"].(bool); value {
		return true
	}
	if value, _ := item.Data["displayOnly"].(bool); value {
		return true
	}
	return false
}

// ModelVisibleHistoryItem reports whether a persisted session item belongs to
// the model-visible conversation (Rust `is_api_message`).
//
// Rust keeps the two vocabularies apart in the rollout: only `response_item`
// lines enter `ContextManager`, while TurnItems are one-way display events
// (`RolloutItem::EventMsg`, ignored on replay). Go's record stores both in
// `Record.Items`, so replay recognizes response items by shape. A recorded
// payload is authoritative when present: the record keeps the model JSON in
// Raw even when the thread-item type is the public name (`webSearch` for a
// `web_search_call`, `imageGeneration` for an `image_generation_call`).
func ModelVisibleHistoryItem(item *Item) bool {
	if item == nil {
		return false
	}
	if sessionItemIsDisplayOnly(item) {
		return false
	}
	// Rust's `is_api_message` admits a configuration update only when the
	// harness authored it (trusted provenance). Go's replay path makes the
	// same decision from the recorded metadata, so the compacted-history
	// estimate must too; otherwise the model receives items the budget never
	// charged.
	if item.Type == "configuration_update" {
		return harnessAuthoredConfigurationUpdate(item)
	}
	if object := historyRawResponseItem(item); object != nil {
		return modelVisibleResponseItem(object)
	}
	if strings.TrimSpace(item.Type) == "" {
		// Older Go records stored messages with only a role and text. Rust's
		// typed rollout has no such shape, but replaying the text keeps real
		// conversation history instead of silently dropping it.
		role := strings.TrimSpace(item.Role)
		return role != "" && !strings.EqualFold(role, "system")
	}
	switch normalizedHistoryItemType(item.Type) {
	case "message", "usermessage", "assistantmessage", "agentmessage":
		return !strings.EqualFold(strings.TrimSpace(item.Role), "system")
	case "functioncall", "customtoolcall", "toolsearchcall", "localshellcall",
		"functioncalloutput", "customtoolcalloutput", "toolsearchoutput",
		"tooloutput", "reasoning", "additionaltools", "compaction",
		"imagegeneration", "imagegenerationcall":
		return true
	default:
		// TurnItem display projections (commandExecution, fileChange,
		// mcpToolCall, plan, todoList, webSearch tool results, sleep, error,
		// hookPrompt, contextCompaction checkpoints, …) carry transcript text
		// the model never saw. Replaying them would duplicate the real
		// call/output pair and inflate the request past the context window.
		return false
	}
}

// historyRawResponseItem returns the recorded model payload of an item, or nil
// when the record carries no response item (display-only projections and
// legacy rollout wrappers).
func historyRawResponseItem(item *Item) map[string]any {
	if item == nil || len(item.Raw) == 0 {
		return nil
	}
	var raw any
	if err := json.Unmarshal(item.Raw, &raw); err != nil {
		return nil
	}
	object, ok := raw.(map[string]any)
	if !ok || legacyRolloutItemWrapper(object) {
		return nil
	}
	return object
}

// HasResponseItemPayload reports whether the item carries a recorded
// model-visible Responses payload, i.e. the `response_item` half of Rust's
// rollout. TurnItem display projections (UserMessage/AgentMessage/Reasoning,
// commandExecution, …) return false even though some of them can be rebuilt
// into a request item for legacy records that never stored a response item.
func HasResponseItemPayload(item *Item) bool {
	object := historyRawResponseItem(item)
	if object == nil {
		return false
	}
	return modelVisibleResponseItem(object)
}

func toolOutputInputItem(item *Item, options *HistoryBuildOptions) map[string]any {
	// Rust #39782: call_id is optional for standalone named outputs; the item
	// id is never used as a call id.
	callID := firstNonEmpty(item.CallID, stringValue(item.Data, "call_id"), stringValue(item.Metadata, "callId"))
	output := any(item.Text)
	if value, ok := item.Data["output"]; ok && value != nil {
		output = value
	}
	if value, ok := item.Data["content_items"]; ok && value != nil {
		output = value
	}
	outputType := item.Type
	if outputType == "tool_output" {
		outputType = "function_call_output"
		if kind := stringValue(item.Metadata, "payloadKind"); kind == "custom" {
			outputType = "custom_tool_call_output"
		}
		if kind := stringValue(item.Metadata, "payloadKind"); kind == "tool_search" {
			outputType = "tool_search_output"
		}
	}
	out := map[string]any{
		"id":   item.ID,
		"type": outputType,
	}
	if callID != "" {
		out["call_id"] = callID
	}
	if name := firstNonEmpty(item.Name, stringValue(item.Data, "name")); name != "" {
		out["name"] = name
	}
	if namespace := firstNonEmpty(item.Namespace, stringValue(item.Data, "namespace")); namespace != "" {
		out["namespace"] = namespace
	}
	if outputType == "tool_search_output" {
		out["status"] = firstNonEmpty(item.Status, "completed")
		out["execution"] = firstNonEmpty(stringValue(item.Data, "execution"), "client")
		if tools, ok := model.ResponsesLoadableToolsFromValue(item.Data["tools"]); ok {
			out["tools"] = tools
		} else if tools, ok := item.Data["tools"]; ok {
			out["tools"] = tools
		} else {
			out["tools"] = []any{}
		}
		return out
	}
	if limit, ok := historyToolOutputTruncationLimit(item, options); ok && outputType != "tool_search_output" {
		if truncated, ok := truncateHistoryOutputValue(output, utils.TokensPolicy(limit)); ok {
			output = truncated
		}
	}
	out["output"] = output
	return out
}

func historyToolOutputType(itemType string) bool {
	return itemType == "function_call_output" || itemType == "custom_tool_call_output"
}

func historyToolOutputTruncationLimit(item *Item, options *HistoryBuildOptions) (int, bool) {
	if toolAudioBudgetAppliedForItem(item) {
		return 0, false
	}
	if limit, ok := historyTruncationTokenLimit(item); ok {
		return limit, true
	}
	if options == nil || options.TruncationPolicy == nil {
		return 0, false
	}
	allowance := options.TruncationPolicy.WithSerializationAllowance()
	return (&allowance).TokenBudget(), true
}

func contentBlocksFromSessionItem(item *Item, role string, options *HistoryBuildOptions) []map[string]any {
	if len(item.Content) > 0 {
		blocks := make([]map[string]any, 0, len(item.Content))
		for i := range item.Content {
			if isLocalImageContentType(item.Content[i].Type) {
				blocks = append(blocks, localImageHistoryBlocks(item.Content[i], options)...)
				continue
			}
			if isLocalAudioContentType(item.Content[i].Type) {
				blocks = append(blocks, localAudioHistoryBlocks(item.Content[i], options)...)
				continue
			}
			contentType := historyContentType(item.Content[i].Type, role, item.Content[i].ImageURL)
			block := map[string]any{"type": contentType}
			if item.Content[i].Text != "" {
				block["text"] = item.Content[i].Text
			}
			if item.Content[i].FileID != "" {
				block["file_id"] = item.Content[i].FileID
			} else if item.Content[i].ImageURL != "" {
				block["image_url"] = item.Content[i].ImageURL
			}
			if item.Content[i].AudioURL != "" && item.Content[i].FileID == "" {
				block["audio_url"] = item.Content[i].AudioURL
			}
			if item.Content[i].Detail != nil {
				block["detail"] = *item.Content[i].Detail
			}
			// Rust's ResponseInputImage requires a detail, and an input_file
			// without a file reference carries no content at all. A recorded
			// TurnItem may omit both, so fill the default and drop the empty
			// block instead of replaying an item the provider rejects.
			if contentType == "input_image" || contentType == "input_file" {
				if _, present := block["detail"]; !present {
					block["detail"] = "high"
				}
			}
			if len(block) == 1 && (contentType == "input_file" || contentType == "input_audio") {
				continue
			}
			blocks = append(blocks, block)
		}
		return blocks
	}
	text := firstNonEmpty(item.Text, stringValue(item.Data, "text"))
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return []map[string]any{{
		"type": defaultContentTypeForRole(role),
		"text": text,
	}}
}

func isLocalImageContentType(value string) bool {
	return value == "localImage" || value == "local_image"
}

func isLocalAudioContentType(value string) bool {
	return value == "localAudio" || value == "local_audio"
}

func localAudioHistoryBlocks(part ContentPart, options *HistoryBuildOptions) []map[string]any {
	// Legacy fallback: user messages recorded before Rust #61962 (captured
	// local attachments) still carry a path instead of an inline payload.
	path := strings.TrimSpace(part.AudioURL)
	resolved := path
	if !filepath.IsAbs(resolved) && options != nil && strings.TrimSpace(options.CWD) != "" {
		resolved = filepath.Join(options.CWD, resolved)
	}
	data, err := os.ReadFile(filepath.Clean(resolved))
	if err != nil {
		return []map[string]any{{"type": "input_text", "text": fmt.Sprintf("[Local audio unavailable: %s]", path)}}
	}
	mime := http.DetectContentType(data)
	return []map[string]any{{"type": "input_audio", "audio_url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)}}
}

func localImageHistoryBlocks(part ContentPart, options *HistoryBuildOptions) []map[string]any {
	// Legacy fallback: user messages recorded before Rust #61962 (captured
	// local attachments) still carry a path instead of an inline payload.
	path := strings.TrimSpace(part.ImageURL)
	resolved := path
	if !filepath.IsAbs(resolved) && options != nil && strings.TrimSpace(options.CWD) != "" {
		resolved = filepath.Join(options.CWD, resolved)
	}
	data, err := os.ReadFile(filepath.Clean(resolved))
	if err != nil {
		return []map[string]any{{"type": "input_text", "text": fmt.Sprintf("[Local image unavailable: %s]", path)}}
	}
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return []map[string]any{{"type": "input_text", "text": fmt.Sprintf("[Local image could not be decoded: %s]", path)}}
	}
	mime := historyImageMIME(format)
	if mime == "" {
		return []map[string]any{{"type": "input_text", "text": fmt.Sprintf("[Unsupported local image: %s]", path)}}
	}
	block := map[string]any{
		"type":      "input_image",
		"image_url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data),
	}
	if part.Detail != nil {
		block["detail"] = *part.Detail
	}
	return []map[string]any{block}
}

func historyImageMIME(format string) string {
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

func roleForSessionItemType(itemType string) string {
	switch itemType {
	case "agent_message", "assistant_message":
		return "assistant"
	case "user_message", "message":
		return "user"
	default:
		return ""
	}
}

func historyContentType(value string, role string, imageURL string) string {
	value = strings.TrimSpace(value)
	if normalized, ok := normalizedHistoryContentType(value, role); ok {
		return normalized
	}
	if value == "" {
		if strings.TrimSpace(imageURL) != "" {
			return "input_image"
		}
		return defaultContentTypeForRole(role)
	}
	return value
}

// normalizedHistoryContentType maps a session content part type to the
// Responses API content type for the given message role. The second return
// value is false when the value should pass through unchanged.
func normalizedHistoryContentType(value string, role string) (string, bool) {
	value = strings.TrimSpace(value)
	// Rust serializes typed ResponseItems, so conversation history normally
	// already uses the Responses vocabulary. Go's rollout additionally stores
	// the TUI TurnItem projection, whose blocks are spelled `Text`/`text`,
	// `image` and `localImage`; folding case keeps that replay valid.
	switch strings.ToLower(value) {
	case "image", "inputimage", "input_image", "localimage", "local_image":
		return "input_image", true
	case "audio", "inputaudio", "input_audio", "localaudio", "local_audio":
		return "input_audio", true
	case "text", "inputtext", "outputtext":
		return defaultContentTypeForRole(role), true
	case "file":
		return "input_file", true
	default:
		return value, false
	}
}

func defaultContentTypeForRole(role string) string {
	if role == "assistant" {
		return "output_text"
	}
	return "input_text"
}

func stringValue(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, _ := values[key].(string)
	return value
}

func mapValue(values map[string]any, key string) map[string]any {
	if values == nil {
		return nil
	}
	value, _ := values[key].(map[string]any)
	return value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
