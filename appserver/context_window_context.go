package appserver

import (
	"encoding/json"
	"strings"

	"codex_go/compact"
	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

const (
	contextWindowOpenTag  = "<context_window>"
	contextWindowCloseTag = "</context_window>"
	contextWindowKind     = "token_budget.context_window"
)

// preparedContextWindowHint holds everything that can be collected before the
// window ID is known: the agent identity, whether the hint is rendered as tool
// output, and any note hints. Rendering happens once the caller has the final
// AutoCompactWindowIDs (Rust #70036 PreparedInitialContext/PreparedWindowHint).
type preparedContextWindowHint struct {
	agentName    string
	asToolOutput bool
	hints        []string
}

// prepareContextWindowHintForTurn collects note hints and decides the window
// hint shape without allocating or emitting a window ID yet.
func (r *RuntimeRouter) prepareContextWindowHintForTurn(
	threadID string,
	cfg *config.Config,
	params *turn.TurnStartParams,
	info *model.ModelInfo,
	budget *config.TokenBudgetConfig,
) *preparedContextWindowHint {
	if r == nil || budget == nil || info == nil {
		return nil
	}
	if info.ContextWindow <= 0 && info.MaxContextWindow <= 0 {
		return nil
	}
	selection := r.historyNotesSelectionForTurn(cfg, params)
	// Rust #70036: History and Notes need the current window identity even when
	// token budgeting is off; window metadata is emitted when any history/notes
	// surface is active, without exposing new_context solely for those tools.
	if !budget.Enabled && !selection.Enabled() {
		return nil
	}
	agentName := "/root"
	if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, false); err == nil && record != nil {
		if path := strings.TrimSpace(record.Metadata.AgentPath); path != "" {
			agentName = path
		}
	}
	hints := make([]string, 0, 1)
	// Rust #70026: recent-note preloading is selected independently from Notes
	// tools, and context-window information is agent.thread_hint tool output
	// whenever any history/notes surface or recent-note preload is active.
	if selection.RecentNotes != config.RecentNotesNone {
		if hint, ok := r.historyNotesThreadHintText(cfg, params, threadID, info); ok {
			hints = append(hints, hint)
		}
	}
	return &preparedContextWindowHint{
		agentName:    agentName,
		asToolOutput: budget.ContextWindowAsToolOutput || selection.Enabled(),
		hints:        hints,
	}
}

// render renders the prepared hint with the given window lineage.
func (p *preparedContextWindowHint) withShapeFrom(item any) *preparedContextWindowHint {
	if p == nil {
		return nil
	}
	if object, ok := item.(map[string]any); ok {
		switch strings.TrimSpace(stringFromMap(object, "type")) {
		case "function_call_output":
			clone := *p
			clone.asToolOutput = true
			return &clone
		case "message":
			if strings.TrimSpace(stringFromMap(object, "role")) == "developer" {
				clone := *p
				clone.asToolOutput = false
				return &clone
			}
		}
	}
	return p
}

func (p *preparedContextWindowHint) render(ids autoCompactWindowIDs) any {
	if p == nil {
		return nil
	}
	description := contextWindowDescription(p.agentName, ids)
	if p.asToolOutput {
		text := description
		for _, hint := range p.hints {
			text += "\n" + hint
		}
		return map[string]any{
			"type":      "function_call_output",
			"name":      "thread_hint",
			"namespace": "agent",
			"output":    text,
		}
	}
	body := description
	if len(p.hints) > 0 {
		body += "\n" + strings.Join(p.hints, "\n")
	}
	fragment := contextfrag.NewSimpleFragmentWithKind(
		contextfrag.RoleDeveloper,
		contextWindowOpenTag,
		contextWindowCloseTag,
		"\n"+body+"\n",
		contextWindowKind,
	)
	return buildRenderedMessage(contextfrag.Render(fragment))
}

// contextWindowInputItemForTurn renders the context-window identity and its
// hints (Rust #61452). The default shape is a developer message wrapped in
// <context_window> markers; `context_window_as_tool_output` renders the same
// text as an `agent.thread_hint` function-call output instead.
func (r *RuntimeRouter) contextWindowInputItemForTurn(
	threadID string,
	cfg *config.Config,
	params *turn.TurnStartParams,
	info *model.ModelInfo,
	budget *config.TokenBudgetConfig,
) any {
	prepared := r.prepareContextWindowHintForTurn(threadID, cfg, params, info, budget)
	if prepared == nil {
		return nil
	}
	return prepared.render(r.autoCompactWindowIDsForThread(threadID))
}

func (p *preparedContextWindowHint) withAgentName(agentName string) *preparedContextWindowHint {
	if p == nil {
		return nil
	}
	if strings.TrimSpace(agentName) == "" {
		agentName = "/root"
	}
	clone := *p
	clone.agentName = strings.TrimSpace(agentName)
	return &clone
}

func contextWindowDescription(agentName string, ids autoCompactWindowIDs) string {
	lines := []string{
		"Agent name: " + agentName,
		"First context window id: " + ids.First,
		"Current context window id: " + ids.Current,
	}
	if ids.Previous != "" {
		lines = append(lines, "Previous context window id: "+ids.Previous)
	}
	return strings.Join(lines, "\n")
}

// contextWindowHintKind reports whether a message item is the authoritative
// developer-message window hint emitted when token budgeting renders the
// context window as a normal developer message.
func initialContextWindowHintIndex(items []any) int {
	for i := range items {
		object, ok := items[i].(map[string]any)
		if !ok || object == nil {
			continue
		}
		raw, err := json.Marshal(object)
		if err != nil {
			continue
		}
		if isContextWindowHintCompactItem(compact.Item{
			Type:      stringFromMap(object, "type"),
			Role:      stringFromMap(object, "role"),
			Name:      stringFromMap(object, "name"),
			Namespace: stringFromMap(object, "namespace"),
			CallID:    stringFromMap(object, "call_id"),
			Text:      firstNonEmpty(stringFromMap(object, "text"), textFromInputItemContent(object["content"]), contentText(object["content"])),
			Data:      object,
			Raw:       raw,
		}) {
			return i
		}
	}
	return -1
}

func contextWindowHintKind(data map[string]any, raw json.RawMessage) bool {
	if len(data) > 0 && containsContextWindowKind(compactContentItemKindsFromMap(data), contextWindowKind) {
		return true
	}
	if len(raw) > 0 {
		var object map[string]any
		if json.Unmarshal(raw, &object) == nil && containsContextWindowKind(compactContentItemKindsFromMap(object), contextWindowKind) {
			return true
		}
	}
	return false
}

func containsContextWindowKind(values []string, want string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == want {
			return true
		}
	}
	return false
}

func messageTextMentionsContextWindow(text string) bool {
	return strings.Contains(text, contextWindowOpenTag) &&
		strings.Contains(text, contextWindowCloseTag) &&
		strings.Contains(text, "Current context window id:")
}

func contextWindowHintItemType(itemType, role, text string, data map[string]any, raw json.RawMessage) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "message":
		if strings.TrimSpace(role) != "developer" {
			return false
		}
		return contextWindowHintKind(data, raw) || messageTextMentionsContextWindow(text)
	default:
		return false
	}
}

// isContextWindowHintCompactItem reports whether a compact/session item is an
// authoritative window identity hint. Rust #70036 recognizes the standalone
// `agent.thread_hint` function output; Go also renders the same identity as a
// developer message when context_window_as_tool_output is disabled.
func isContextWindowHintCompactItem(item compact.Item) bool {
	namespace := strings.TrimSpace(item.Namespace)
	name := strings.TrimSpace(item.Name)
	if namespace == "" {
		namespace = strings.TrimSpace(stringFromMap(item.Data, "namespace"))
	}
	if name == "" {
		name = strings.TrimSpace(stringFromMap(item.Data, "name"))
	}
	if strings.TrimSpace(item.Type) == "function_call_output" &&
		namespace == "agent" &&
		name == "thread_hint" {
		if item.CallID != "" {
			return false
		}
		if callID, present := item.Data["call_id"]; present && callID != nil {
			return false
		}
		if len(item.Raw) > 0 {
			var raw map[string]any
			if json.Unmarshal(item.Raw, &raw) == nil {
				if callID, present := raw["call_id"]; present && callID != nil {
					return false
				}
			}
		}
		return true
	}
	return contextWindowHintItemType(item.Type, item.Role, compact.ItemText(&item), item.Data, item.Raw)
}

func isContextWindowHintSessionItem(item session.Item) bool {
	namespace := strings.TrimSpace(item.Namespace)
	name := strings.TrimSpace(item.Name)
	if namespace == "" {
		namespace = strings.TrimSpace(stringFromMap(item.Data, "namespace"))
	}
	if name == "" {
		name = strings.TrimSpace(stringFromMap(item.Data, "name"))
	}
	if strings.TrimSpace(item.Type) == "function_call_output" &&
		namespace == "agent" &&
		name == "thread_hint" {
		if item.CallID != "" {
			return false
		}
		if callID, present := item.Data["call_id"]; present && callID != nil {
			return false
		}
		if len(item.Raw) > 0 {
			var raw map[string]any
			if json.Unmarshal(item.Raw, &raw) == nil {
				if callID, present := raw["call_id"]; present && callID != nil {
					return false
				}
			}
		}
		return true
	}
	return contextWindowHintItemType(item.Type, item.Role, item.Text, item.Data, item.Raw)
}

// refreshRootForkContextWindowItems rewrites inherited authoritative window
// hints for a root fork and reports whether any item semantically changed. It
// returns a new slice and never mutates the source items; unchanged items keep
// their original values (including Raw and Metadata) so repeated cold reads are
// idempotent.
func refreshRootForkContextWindowItems(items []session.Item, windowID string) ([]session.Item, bool) {
	if strings.TrimSpace(windowID) == "" || len(items) == 0 {
		return items, false
	}
	ids := autoCompactWindowIDs{First: windowID, Current: windowID}
	text := contextWindowDescription("/root", ids)
	fragment := contextfrag.NewSimpleFragmentWithKind(
		contextfrag.RoleDeveloper,
		contextWindowOpenTag,
		contextWindowCloseTag,
		"\n"+text+"\n",
		contextWindowKind,
	)
	developerPayload := buildRenderedMessage(contextfrag.Render(fragment))
	developerData, _ := developerPayload.(map[string]any)
	changed := false
	out := make([]session.Item, len(items))
	copy(out, items)
	for i := range out {
		original := out[i]
		if !isContextWindowHintSessionItem(original) {
			continue
		}
		if strings.TrimSpace(original.Type) == "function_call_output" {
			if strings.TrimSpace(original.Text) == text {
				continue
			}
			replacement := original
			replacement.CallID = ""
			replacement.Text = text
			replacement.Content = nil
			// Keep the existing tool identity and passthrough metadata while
			// clearing stale note text from the output.
			replacement.Data = cloneAnyMapForRouter(original.Data)
			if replacement.Data == nil {
				replacement.Data = map[string]any{}
			}
			replacement.Data["type"] = "function_call_output"
			replacement.Data["name"] = "thread_hint"
			replacement.Data["namespace"] = "agent"
			replacement.Data["output"] = text
			delete(replacement.Data, "call_id")
			if encoded, err := json.Marshal(replacement.Data); err == nil {
				replacement.Raw = encoded
			}
			replacement.Metadata = syncRawResponseItemMetadata(original.Metadata, replacement.Raw)
			out[i] = replacement
			changed = true
			continue
		}
		if strings.TrimSpace(original.Text) == text {
			// A hint rewritten on a previous read already carries the desired
			// window description. Treat it as unchanged instead of re-marshaling
			// maps and invalidating the item identity.
			continue
		}
		// Developer-message shape: rebuild through the same renderer used for a
		// fresh turn hint so a forked window carries identical content metadata.
		replacement := original
		replacement.CallID = ""
		replacement.Text = text
		if parts, ok := renderedMessageContentParts(developerData); ok {
			replacement.Content = parts
		}
		replacement.Data = cloneAnyMapForRouter(developerData)
		if passthrough, ok := original.Data["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
			copyPassthrough := cloneAnyMapForRouter(passthrough)
			delete(copyPassthrough, "content_item_kinds")
			if len(copyPassthrough) > 0 {
				merged, _ := replacement.Data["internal_chat_message_metadata_passthrough"].(map[string]any)
				merged = cloneAnyMapForRouter(merged)
				if merged == nil {
					merged = map[string]any{}
				}
				for key, value := range copyPassthrough {
					if _, exists := merged[key]; !exists {
						merged[key] = value
					}
				}
				replacement.Data["internal_chat_message_metadata_passthrough"] = merged
			}
		}
		if encoded, err := json.Marshal(replacement.Data); err == nil {
			replacement.Raw = encoded
		}
		replacement.Metadata = syncRawResponseItemMetadata(original.Metadata, replacement.Raw)
		out[i] = replacement
		changed = true
	}
	return out, changed
}

// syncRawResponseItemMetadata clones an item's metadata map and keeps the
// cached decoded response payload aligned with the rewritten Raw field.
func syncRawResponseItemMetadata(source map[string]any, raw json.RawMessage) map[string]any {
	metadata := cloneAnyMapForRouter(source)
	if len(raw) == 0 {
		if metadata != nil {
			delete(metadata, "rawResponseItem")
		}
		return metadata
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return metadata
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["rawResponseItem"] = decoded
	return metadata
}

func renderedMessageContentParts(message map[string]any) ([]session.ContentPart, bool) {
	content, ok := message["content"].([]map[string]any)
	if !ok {
		return nil, false
	}
	parts := make([]session.ContentPart, 0, len(content))
	for _, block := range content {
		parts = append(parts, session.ContentPart{
			Type:     stringFromAny(block["type"]),
			Text:     stringFromAny(block["text"]),
			ImageURL: stringFromAny(block["image_url"]),
			FileID:   stringFromAny(block["file_id"]),
			AudioURL: stringFromAny(block["audio_url"]),
		})
	}
	return parts, true
}

// stripContextWindowHints removes authoritative window hints from a context
// slice before a replacement history is assembled.
func stripContextWindowHints(items []compact.Item) []compact.Item {
	out := make([]compact.Item, 0, len(items))
	for i := range items {
		if isContextWindowHintCompactItem(items[i]) {
			continue
		}
		out = append(out, items[i])
	}
	return out
}
