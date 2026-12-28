package rollout

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"codex_go/session"
)

const (
	// ExternalSessionImportedMarker is the transcript placeholder appended after
	// an imported external session (Rust export.rs
	// EXTERNAL_SESSION_IMPORTED_MARKER).
	ExternalSessionImportedMarker = "<EXTERNAL SESSION IMPORTED>"
	// ExternalSessionImportedMarkerType is the in-memory session item type used
	// for the marker between import fan-out and persistence.
	ExternalSessionImportedMarkerType = "external_session_import_marker"
)

// ExternalAgentSessionRecord imports the stable message subset emitted by
// external-agent connectors. Unknown records are ignored deliberately.
func ExternalAgentSessionRecord(path string, fallback time.Time) (*session.Record, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if fallback.IsZero() {
		fallback = time.Now().UTC()
	}
	var items []session.Item
	var cwd, sourceID string
	var created, updated time.Time
	var pendingBoundary any
	hasPendingBoundary := false
	windowNumber := uint64(0)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for index := 1; scanner.Scan(); index++ {
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		// Consume the boundary before JSON decoding: Rust records_cla.rs clears
		// pending_boundary for every non-empty line, including malformed JSON.
		boundary := pendingBoundary
		hasBoundary := hasPendingBoundary
		pendingBoundary = nil
		hasPendingBoundary = false
		var record map[string]any
		if json.Unmarshal(raw, &record) != nil || record == nil {
			continue
		}
		recordType := strings.TrimSpace(jsonStringValue(record["type"]))
		if recordType == "system" && strings.TrimSpace(jsonStringValue(record["subtype"])) == "compact_boundary" &&
			record["isSidechain"] != true && compactBoundaryIsUnsegmented(record["compactMetadata"]) {
			pendingBoundary = record["uuid"]
			hasPendingBoundary = true
		}
		if cwd == "" {
			cwd = strings.TrimSpace(jsonStringValue(record["cwd"]))
		}
		if sourceID == "" {
			sourceID = strings.TrimSpace(jsonStringValue(record["sessionId"]))
		}
		if recordType != "user" && recordType != "assistant" {
			continue
		}
		if boolValue(record["isMeta"]) || boolValue(record["isSidechain"]) {
			continue
		}
		role := recordType
		message, ok := record["message"].(map[string]any)
		if !ok {
			continue
		}
		isSummary := record["isCompactSummary"] == true &&
			hasBoundary && jsonValuesEqual(boundary, record["parentUuid"]) &&
			externalCompactionSummaryContent(message["content"])
		text, onlyToolResult, ok := externalAgentExtractMessageText(message["content"])
		if !ok {
			continue
		}
		if role == "user" && onlyToolResult {
			role = "assistant"
		}
		if role == "user" {
			text = externalCursorUserQuery(text)
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		timestamp := fallback
		hasTimestamp := false
		if parsed, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(jsonStringValue(record["timestamp"]))); parseErr == nil {
			timestamp = parsed.UTC()
			hasTimestamp = true
		} else if value, ok := int64Value(record["timestamp_ms"]); ok {
			timestamp = time.UnixMilli(value).UTC()
			hasTimestamp = true
		}
		if hasTimestamp {
			if created.IsZero() || timestamp.Before(created) {
				created = timestamp
			}
			if updated.IsZero() || timestamp.After(updated) {
				updated = timestamp
			}
		}
		if isSummary && role == "user" {
			windowNumber++
			items = append(items, externalAgentSummaryItems(index, text, timestamp, windowNumber)...)
			continue
		}
		items = append(items, session.Item{
			ID:        fmt.Sprintf("external-item-%d", index),
			Type:      externalAgentMessageItemType(role),
			Role:      role,
			Text:      text,
			CreatedAt: timestamp,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if created.IsZero() {
		created = fallback.UTC()
	}
	if updated.IsZero() {
		updated = created
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("external agent session contains no messages: %s", path)
	}
	if sourceID == "" {
		sourceID = fmt.Sprintf("external-%d", created.UnixNano())
	}
	return &session.Record{
		ID:        session.ThreadID(sourceID),
		SessionID: sourceID,
		Preview:   items[0].Text,
		CreatedAt: created,
		UpdatedAt: updated,
		RecencyAt: updated,
		Metadata:  session.Metadata{CWD: cwd, Source: "external_agent_import"},
		Items:     items,
	}, nil
}

// externalAgentSummaryItems keeps the visible scrollback message and the
// generated compaction output as separate session items. The visible message
// renders as the original user turn; the hidden response item is the only half
// that enters model history and the replacement checkpoint.
func externalAgentSummaryItems(index int, text string, timestamp time.Time, windowNumber uint64) []session.Item {
	turnMetadata := func(extra map[string]any) map[string]any {
		metadata := map[string]any{"kind": "compaction_summary"}
		for key, value := range extra {
			metadata[key] = value
		}
		return metadata
	}
	display := session.Item{
		ID:        fmt.Sprintf("external-item-%d", index),
		Type:      "user_message",
		Role:      "user",
		Text:      text,
		CreatedAt: timestamp,
		Metadata:  turnMetadata(map[string]any{"displayOnly": true}),
	}
	payload := map[string]any{
		"id":   fmt.Sprintf("external-summary-%d", index),
		"type": "message",
		"role": "user",
		"content": []map[string]any{
			{"type": "input_text", "text": text},
		},
		"internal_chat_message_metadata_passthrough": map[string]any{
			"content_item_kinds":    []string{"compaction.summary"},
			"content_item_metadata": []map[string]any{{"provenance": map[string]any{"type": "harness", "hook": false}}},
		},
	}
	encoded, _ := json.Marshal(payload)
	model := session.Item{
		ID:        fmt.Sprintf("external-summary-model-%d", index),
		Type:      "message",
		Role:      "user",
		Text:      text,
		Content:   []session.ContentPart{{Type: "input_text", Text: text}},
		Raw:       encoded,
		CreatedAt: timestamp,
		Data: map[string]any{
			"harness_metadata": json.RawMessage(`{"compaction_output":true,"client_authored":false}`),
		},
		Metadata: turnMetadata(map[string]any{
			"kind":                       "compaction_summary",
			"compaction_output":          true,
			"hiddenFromThread":           true,
			"responseOnly":               true,
			"externalImportCompaction":   true,
			"externalImportWindowNumber": windowNumber,
		}),
	}
	return []session.Item{display, model}
}

func externalAgentMessageItemType(role string) string {
	if strings.EqualFold(strings.TrimSpace(role), "assistant") {
		return "agent_message"
	}
	return "message"
}

func compactBoundaryIsUnsegmented(raw any) bool {
	if raw == nil {
		return true
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return true
	}
	return object["preservedSegment"] == nil
}

func externalCompactionSummaryContent(raw any) bool {
	switch value := raw.(type) {
	case string:
		return true
	case []any:
		for _, entry := range value {
			block, ok := entry.(map[string]any)
			if !ok || strings.TrimSpace(jsonStringValue(block["type"])) != "text" {
				return false
			}
			if _, ok := block["text"].(string); !ok {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func externalAgentExtractMessageText(raw any) (string, bool, bool) {
	if text, ok := raw.(string); ok {
		if strings.TrimSpace(text) == "" {
			return "", false, false
		}
		return text, false, true
	}
	parts, ok := raw.([]any)
	if !ok {
		// Non-string, non-array content is not a message shape.
		if raw == nil {
			return "", false, false
		}
		return "", false, false
	}
	blocks := make([]map[string]any, 0, len(parts))
	for _, entry := range parts {
		if block, ok := entry.(map[string]any); ok {
			blocks = append(blocks, block)
		}
	}
	var texts []string
	onlyToolResult := len(blocks) > 0
	for _, block := range blocks {
		kind, hasType := block["type"].(string)
		if !hasType {
			continue
		}
		switch kind {
		case "text":
			if text, ok := block["text"].(string); ok && text != "" {
				texts = append(texts, text)
				onlyToolResult = false
			}
		case "tool_use":
			texts = append(texts, externalAgentToolCallNote(block))
			onlyToolResult = false
		case "tool_result":
			texts = append(texts, externalAgentToolResultNote(block))
		case "thinking":
		default:
			texts = append(texts, "[external unsupported block: "+kind+"]")
			onlyToolResult = false
		}
	}
	filtered := texts[:0]
	for _, text := range texts {
		if strings.TrimSpace(text) != "" {
			filtered = append(filtered, text)
		}
	}
	text := strings.Join(filtered, "\n\n")
	if text == "" {
		return "", false, false
	}
	return text, onlyToolResult, true
}

func externalAgentToolCallNote(block map[string]any) string {
	name := "unknown"
	if value, ok := block["name"].(string); ok {
		name = value
	}
	lines := []string{"[external_agent_tool_call: " + name + "]"}
	if input, ok := block["input"].(map[string]any); ok {
		if description, ok := input["description"].(string); ok {
			lines = append(lines, "description: "+description)
		}
		if command, ok := input["command"].(string); ok {
			lines = append(lines, "command: "+command)
		}
		if file, ok := input["file_path"].(string); ok {
			lines = append(lines, "file: "+file)
		} else if file, ok := input["file"].(string); ok {
			lines = append(lines, "file: "+file)
		}
		if len(lines) == 1 {
			if rawInput, err := json.Marshal(input); err == nil {
				lines = append(lines, "input: "+truncateExternalAgentNote(string(rawInput), 2000))
			}
		}
	} else if input, present := block["input"]; present {
		if rawInput, err := json.Marshal(input); err == nil {
			lines = append(lines, "input: "+truncateExternalAgentNote(string(rawInput), 2000))
		}
	}
	lines = append(lines, "[/external_agent_tool_call]")
	return strings.Join(lines, "\n")
}

func externalAgentToolResultNote(block map[string]any) string {
	label := "[external_agent_tool_result]"
	if isError, _ := block["is_error"].(bool); isError {
		label = "[external_agent_tool_result: error]"
	}
	text := externalAgentToolResultText(block["content"])
	if text == "" {
		return label + "\n[/external_agent_tool_result]"
	}
	return label + "\n" + truncateExternalAgentNote(text, 4000) + "\n[/external_agent_tool_result]"
}

func externalAgentToolResultText(raw any) string {
	switch value := raw.(type) {
	case string:
		return value
	case []any:
		var parts []string
		for _, entry := range value {
			if block, ok := entry.(map[string]any); ok {
				if text, ok := block["text"].(string); ok && text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func truncateExternalAgentNote(text string, maxLen int) string {
	if maxLen <= 0 {
		return "..."
	}
	runes := []rune(text)
	if len(runes) <= maxLen {
		return text
	}
	cut := maxLen - 3
	if cut < 0 {
		cut = 0
	}
	return string(runes[:cut]) + "..."
}

func jsonStringValue(value any) string {
	text, _ := value.(string)
	return text
}

func boolValue(value any) bool {
	b, _ := value.(bool)
	return b
}

func int64Value(value any) (int64, bool) {
	switch typed := value.(type) {
	case float64:
		return int64(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

func jsonValuesEqual(left, right any) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	encodedLeft, leftErr := json.Marshal(left)
	encodedRight, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(encodedLeft, encodedRight)
}

// ExternalAgentImportTokenCount recomputes Rust export::token_count_item over
// a completed import rollout. The event is derived from the persisted line
// sequence so appended legacy imports account for their uncompacted prefix.
func ExternalAgentImportTokenCount(lines []Line) map[string]any {
	var visibleBytes int64
	seenAnswer := false
	for i := len(lines) - 1; i >= 0; i-- {
		line := &lines[i]
		switch line.Type {
		case "compacted":
			replacement, ok := compactedPayloadReplacementHistory(line.Payload)
			if ok && len(replacement) == 1 {
				visibleBytes += externalImportMessageBytes(&replacement[0])
			}
			return externalImportTokenCountInfo(visibleBytes)
		case "item":
			item, ok := ItemFromLine(line)
			if !ok {
				continue
			}
			// Rust token_count_item counts only ResponseItem message entries.
			// EventMsg display projections are not in the rollout stream.
			if !externalImportResponseMessageItem(item) {
				continue
			}
			role := strings.TrimSpace(item.Role)
			if role == "" {
				role = strings.TrimSpace(stringFromMap(item.Data, "role"))
			}
			if !seenAnswer && strings.EqualFold(role, "assistant") {
				visibleBytes = 0
				seenAnswer = true
			}
			visibleBytes += externalImportMessageBytes(item)
		}
	}
	return externalImportTokenCountInfo(visibleBytes)
}

func externalImportResponseMessageItem(item *Item) bool {
	if item == nil || len(item.Raw) == 0 {
		return false
	}
	var object map[string]any
	if json.Unmarshal(item.Raw, &object) != nil {
		return false
	}
	return strings.TrimSpace(stringFromMap(object, "type")) == "message"
}

func externalImportMessageBytes(item *Item) int64 {
	if item == nil || !externalImportResponseMessageItem(item) {
		return 0
	}
	var object map[string]any
	if json.Unmarshal(item.Raw, &object) != nil {
		return 0
	}
	content, ok := object["content"].([]any)
	if !ok || len(content) != 1 {
		return 0
	}
	block, ok := content[0].(map[string]any)
	if !ok {
		return 0
	}
	kind := strings.TrimSpace(stringFromMap(block, "type"))
	if kind != "input_text" && kind != "output_text" {
		return 0
	}
	text, _ := block["text"].(string)
	return int64(len(text))
}

func externalImportTokenCountInfo(bytes int64) map[string]any {
	tokens := (bytes + 3) / 4
	if tokens < 0 {
		tokens = 0
	}
	usageCopy := func() map[string]any {
		return map[string]any{
			"input_tokens":             0,
			"cached_input_tokens":      0,
			"cache_write_input_tokens": 0,
			"output_tokens":            0,
			"reasoning_output_tokens":  0,
			"total_tokens":             tokens,
		}
	}
	return map[string]any{
		"total_token_usage": usageCopy(),
		"last_token_usage":  usageCopy(),
	}
}

// ExternalCursorSessionRecord imports Cursor agent-transcript JSONL records.
func ExternalCursorSessionRecord(path string, fallback time.Time) (*session.Record, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if fallback.IsZero() {
		fallback = time.Now().UTC()
	}
	if info, statErr := file.Stat(); statErr == nil {
		fallback = info.ModTime().UTC()
	}
	type sourceMessage struct {
		Role        string          `json:"role"`
		CWD         string          `json:"cwd"`
		Timestamp   string          `json:"timestamp"`
		TimestampMS *int64          `json:"timestamp_ms"`
		IsMeta      bool            `json:"isMeta"`
		IsSidechain bool            `json:"isSidechain"`
		Message     json.RawMessage `json:"message"`
	}
	var items []session.Item
	var cwd string
	created, updated := time.Time{}, time.Time{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for index := 1; scanner.Scan(); index++ {
		var row sourceMessage
		if json.Unmarshal(scanner.Bytes(), &row) != nil || row.IsMeta || row.IsSidechain || (row.Role != "user" && row.Role != "assistant") {
			continue
		}
		text := externalAgentMessageText(row.Message)
		if strings.TrimSpace(text) == "" {
			continue
		}
		if row.Role == "user" {
			text = externalCursorUserQuery(text)
		}
		if cwd == "" {
			cwd = strings.TrimSpace(row.CWD)
		}
		timestamp := fallback
		if parsed, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(row.Timestamp)); parseErr == nil {
			timestamp = parsed.UTC()
		} else if row.TimestampMS != nil {
			timestamp = time.UnixMilli(*row.TimestampMS).UTC()
		}
		if created.IsZero() || timestamp.Before(created) {
			created = timestamp
		}
		if updated.IsZero() || timestamp.After(updated) {
			updated = timestamp
		}
		items = append(items, session.Item{ID: fmt.Sprintf("external-item-%d", index), Type: row.Role + "_message", Role: row.Role, Text: text, CreatedAt: timestamp})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("external agent session contains no messages: %s", path)
	}
	if created.IsZero() {
		created = fallback
	}
	if updated.IsZero() {
		updated = created
	}
	sourceID := fmt.Sprintf("external-%d", created.UnixNano())
	return &session.Record{ID: session.ThreadID(sourceID), SessionID: sourceID, Preview: items[0].Text, CreatedAt: created, UpdatedAt: updated, RecencyAt: updated, Metadata: session.Metadata{CWD: cwd, Source: "external_agent_import"}, Items: items}, nil
}

func externalCursorUserQuery(text string) string {
	trimmed := strings.TrimSpace(text)
	start := strings.Index(trimmed, "<user_query>")
	end := strings.LastIndex(trimmed, "</user_query>")
	if start >= 0 && end > start && strings.TrimSpace(trimmed[end+len("</user_query>"):]) == "" {
		inner := strings.TrimSpace(trimmed[start+len("<user_query>") : end])
		if inner != "" {
			return inner
		}
	}
	return text
}

func externalAgentMessageText(raw json.RawMessage) string {
	var value struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	var text string
	if json.Unmarshal(value.Content, &text) == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(value.Content, &parts) == nil {
		for _, part := range parts {
			if strings.TrimSpace(part.Text) != "" {
				if text != "" {
					text += "\n"
				}
				text += part.Text
			}
		}
	}
	return text
}
