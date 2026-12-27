package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"codex_go/appserver"
	"codex_go/promptdelivery"
	"codex_go/turn"
)

func validateDynamicPrompt(prompt string, maxBytes int) error {
	if strings.TrimSpace(prompt) == "" {
		return errors.New("prompt must not be empty")
	}
	if len(prompt) > maxBytes {
		return errors.New("prompt exceeded the maximum context budget")
	}
	return nil
}

// dynamicDelegatedPrompt wraps a delegated prompt so the child task can see
// which task sent it (Rust delegated_prompt).
func dynamicDelegatedPrompt(sourceThreadID string, prompt string) string {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return "<codex_delegation>\n  <source_thread_id>" + escape.Replace(sourceThreadID) +
		"</source_thread_id>\n  <input>" + escape.Replace(prompt) + "</input>\n</codex_delegation>"
}

// dynamicParseDelegatedPrompt extracts the source thread and input from a
// delegation wrapper (Rust parse_delegated_prompt).
func dynamicParseDelegatedPrompt(prompt string) (string, string, bool) {
	const prefix = "<codex_delegation>\n  <source_thread_id>"
	if !strings.HasPrefix(prompt, prefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(prompt, prefix)
	index := strings.Index(rest, "</source_thread_id>\n  <input>")
	if index < 0 {
		return "", "", false
	}
	source := rest[:index]
	delegated := rest[index+len("</source_thread_id>\n  <input>"):]
	if !strings.HasSuffix(delegated, "</input>\n</codex_delegation>") {
		return "", "", false
	}
	delegated = strings.TrimSuffix(delegated, "</input>\n</codex_delegation>")
	unescape := strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
	return unescape.Replace(source), unescape.Replace(delegated), true
}

// dynamicParseDelegatedToolOutput recognizes a delegation tool output so the
// read tool can surface who delegated the prompt (Rust
// parse_delegated_tool_output). Explicit automation and tool-result kinds are
// never delegations.
func dynamicParseDelegatedToolOutput(name string, namespace string, kind string, output string) (string, string, bool) {
	if kind != "" && kind != "delegation" {
		return "", "", false
	}
	if namespace != DynamicToolNamespace && namespace != "codex_app" {
		return "", "", false
	}
	if name != "create_thread" && name != "send_message_to_thread" {
		return "", "", false
	}
	return dynamicParseDelegatedPrompt(output)
}

func dynamicSameThreadID(first string, second string) bool {
	return dynamicCanonicalThreadID(first) != "" &&
		dynamicCanonicalThreadID(first) == dynamicCanonicalThreadID(second)
}

// dynamicCanonicalThreadID is Rust ThreadId::from_string's canonical form when
// the id parses, else the trimmed input.
func dynamicCanonicalThreadID(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(trimmed)
}

// truncateDynamicText mirrors Rust dynamic_tools::truncate (char bounded, with
// an ellipsis when shortened).
func truncateDynamicText(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	return string(runes[:limit-1]) + "\u2026"
}

// dynamicOutputSummary mirrors Rust output_summary.
func dynamicOutputSummary(text string, limit int) map[string]any {
	total := utf8.RuneCountInString(text)
	if total <= limit {
		return map[string]any{"text": text, "truncated": false}
	}
	runes := []rune(text)
	return map[string]any{
		"text":          string(runes[:limit]),
		"truncated":     true,
		"originalChars": total,
	}
}

func dynamicStringPointerValue(value *string) any {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	return strings.TrimSpace(*value)
}

func dynamicJSONLength(value any) int {
	data, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return len(data)
}

func dynamicThreadStatusLabel(status appserver.ThreadStatus) string {
	switch strings.ToLower(strings.TrimSpace(status.Type)) {
	case "idle":
		return "idle"
	case "active":
		return "active"
	case "systemerror":
		return "systemError"
	default:
		return "notLoaded"
	}
}

func dynamicThreadIsActive(status appserver.ThreadStatus) bool {
	return strings.EqualFold(strings.TrimSpace(status.Type), "active")
}

// dynamicThreadSummary mirrors Rust thread_summary.
func dynamicThreadSummary(thread *appserver.Thread) map[string]any {
	if thread == nil {
		return map[string]any{}
	}
	title := dynamicStringPointerValue(thread.Name)
	if title != nil {
		title = truncateDynamicText(title.(string), dynamicDefaultOutputChars)
	}
	return map[string]any{
		"id":        thread.ID,
		"kind":      "codex",
		"projectId": dynamicStringPointerValue(thread.ProjectID),
		"title":     title,
		"summary":   truncateDynamicText(thread.Preview, 300),
		"status":    dynamicThreadStatusLabel(thread.Status),
		"cwd":       thread.CWD,
		"updatedAt": thread.UpdatedAt,
	}
}

// dynamicTurnSummary mirrors Rust turn_summary.
func dynamicTurnSummary(turnRecord *appserver.Turn, includeOutputs bool, outputChars int) map[string]any {
	if turnRecord == nil {
		return map[string]any{}
	}
	items := make([]any, 0, dynamicReadItemsPerTurn)
	for index := len(turnRecord.Items) - 1; index >= 0 && len(items) < dynamicReadItemsPerTurn; index-- {
		items = append(items, dynamicItemSummary(turnRecord.Items[index], includeOutputs, outputChars))
	}
	// Rust take()s the newest items and then reverses them back into
	// chronological order.
	for left, right := 0, len(items)-1; left < right; left, right = left+1, right-1 {
		items[left], items[right] = items[right], items[left]
	}
	var errorValue any
	if turnRecord.Error != nil {
		errorValue = map[string]any{
			"message":           turnRecord.Error.Message,
			"additionalDetails": dynamicStringPointerValue(turnRecord.Error.AdditionalDetails),
		}
	}
	return map[string]any{
		"id":          turnRecord.ID,
		"status":      string(turnRecord.Status),
		"error":       errorValue,
		"startedAt":   turnRecord.StartedAt,
		"completedAt": turnRecord.CompletedAt,
		"durationMs":  turnRecord.DurationMS,
		"items":       items,
	}
}

func dynamicItemSummary(item appserver.ThreadItem, includeOutputs bool, outputChars int) map[string]any {
	itemType := remoteTUINormalizedThreadItemType(item.Type)
	switch itemType {
	case "usermessage":
		return map[string]any{
			"type":    "userMessage",
			"id":      item.ID,
			"content": dynamicUserContentSummaries(item),
		}
	case "functioncalloutput":
		kind := dynamicItemKind(item)
		text, isText := dynamicItemOutputText(item)
		summary := map[string]any{
			"type":      "functionCallOutput",
			"id":        item.ID,
			"name":      item.Name,
			"namespace": dynamicStringPointerValue(stringPointerOrNil(item.Namespace)),
		}
		if isText || kind == "" {
			if source, delegated, ok := dynamicParseDelegatedToolOutput(item.Name, item.Namespace, kind, text); ok {
				summary["codexDelegation"] = map[string]any{
					"sourceThreadId": source,
					"input":          truncateDynamicText(delegated, dynamicDefaultOutputChars),
				}
				if includeOutputs {
					summary["output"] = dynamicOutputSummary(text, outputChars)
				}
				return summary
			}
			if kind == "" {
				lossy := dynamicItemOutputLossyText(item)
				if source, delegated, ok := dynamicParseDelegatedPrompt(lossy); ok {
					summary["codexDelegation"] = map[string]any{
						"sourceThreadId": source,
						"input":          truncateDynamicText(delegated, dynamicDefaultOutputChars),
					}
					if includeOutputs {
						summary["output"] = dynamicOutputSummary(lossy, outputChars)
					}
					return summary
				}
			}
		}
		if kind == "delegation" && isText {
			prompt := text
			if input, ok := promptdelivery.DelegationInput(text); ok {
				prompt = input
			}
			if strings.TrimSpace(prompt) != "" {
				summary["prompt"] = truncateDynamicText(prompt, dynamicDefaultOutputChars)
			}
		}
		if includeOutputs {
			outputText := "[non-text output]"
			if isText {
				outputText = text
			}
			summary["output"] = dynamicOutputSummary(outputText, outputChars)
		}
		return summary
	case "agentmessage":
		return map[string]any{
			"type":  "agentMessage",
			"id":    item.ID,
			"text":  item.Text,
			"phase": dynamicStringPointerValue(stringPointerOrNil(remoteTUIAnyString(item.Data["phase"]))),
		}
	case "plan":
		return map[string]any{
			"type": "plan",
			"id":   item.ID,
			"text": truncateDynamicText(item.Text, dynamicDefaultOutputChars),
		}
	case "reasoning":
		summary := map[string]any{
			"type":    "reasoning",
			"id":      item.ID,
			"summary": dynamicStringListTruncated(remoteTUIAnyStrings(item.Data["summary"]), dynamicDefaultOutputChars),
		}
		if includeOutputs {
			content := remoteTUIAnyStrings(item.Data["content"])
			rendered := make([]any, 0, len(content))
			for _, text := range content {
				rendered = append(rendered, dynamicOutputSummary(text, outputChars))
			}
			summary["content"] = rendered
		}
		return summary
	case "commandexecution":
		summary := map[string]any{
			"type":       "commandExecution",
			"id":         item.ID,
			"command":    truncateDynamicText(dynamicItemDataString(item, "command"), dynamicDefaultOutputChars),
			"cwd":        dynamicItemDataString(item, "cwd"),
			"exitCode":   dynamicItemDataAny(item, "exitCode"),
			"status":     item.Status,
			"durationMs": dynamicItemDataAny(item, "durationMs"),
		}
		if includeOutputs {
			if output := dynamicItemDataString(item, "aggregatedOutput"); output != "" {
				summary["output"] = dynamicOutputSummary(output, outputChars)
			}
		}
		return summary
	case "filechange":
		return map[string]any{
			"type":    "fileChange",
			"id":      item.ID,
			"status":  item.Status,
			"changes": dynamicItemDataAny(item, "changes"),
		}
	default:
		return map[string]any{
			"type":   item.Type,
			"id":     item.ID,
			"name":   firstNonEmptyLocal(item.Name, item.Type),
			"status": item.Status,
		}
	}
}

func dynamicUserContentSummaries(item appserver.ThreadItem) []any {
	contents := make([]any, 0, len(item.Content))
	for _, content := range item.Content {
		switch strings.ToLower(strings.TrimSpace(content.Type)) {
		case "input_text", "text":
			summary := map[string]any{"type": "text", "text": truncateDynamicText(content.Text, dynamicDefaultOutputChars)}
			if source, delegated, ok := dynamicParseDelegatedPrompt(content.Text); ok {
				summary["codexDelegation"] = map[string]any{
					"sourceThreadId": source,
					"input":          truncateDynamicText(delegated, dynamicDefaultOutputChars),
				}
			}
			contents = append(contents, summary)
		case "input_image", "image":
			contents = append(contents, map[string]any{"type": "image", "url": content.ImageURL})
		case "local_image":
			contents = append(contents, map[string]any{"type": "localImage", "path": content.ImageURL})
		case "input_audio", "audio":
			contents = append(contents, map[string]any{"type": "audio", "url": content.AudioURL})
		}
	}
	if len(contents) == 0 && strings.TrimSpace(item.Text) != "" {
		contents = append(contents, map[string]any{"type": "text", "text": truncateDynamicText(item.Text, dynamicDefaultOutputChars)})
	}
	return contents
}

func dynamicStringListTruncated(values []string, limit int) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, truncateDynamicText(value, limit))
	}
	return out
}

// dynamicItemOutputText returns a plain-text FunctionCallOutputBody. The
// second result is false for a structured content list, matching Rust's
// FunctionCallOutputBody::Text arm.
func dynamicItemOutputText(item appserver.ThreadItem) (string, bool) {
	if item.Data != nil {
		if value, present := item.Data["output"]; present {
			return dynamicOutputValueText(value)
		}
	}
	if len(item.Output) > 0 {
		var value any
		if json.Unmarshal(item.Output, &value) == nil {
			return dynamicOutputValueText(value)
		}
	}
	return item.Text, true
}

func dynamicOutputValueText(value any) (string, bool) {
	switch typed := value.(type) {
	case nil:
		return "", true
	case string:
		return typed, true
	case []any, []map[string]any:
		return "", false
	default:
		return remoteTUIAnyString(value), false
	}
}

func dynamicItemOutputLossyText(item appserver.ThreadItem) string {
	if text, isText := dynamicItemOutputText(item); isText && strings.TrimSpace(text) != "" {
		return text
	}
	if item.Data != nil {
		if joined := dynamicOutputContentItemsText(item.Data["output"]); joined != "" {
			return joined
		}
	}
	if len(item.Output) > 0 {
		var value any
		if json.Unmarshal(item.Output, &value) == nil {
			if joined := dynamicOutputContentItemsText(value); joined != "" {
				return joined
			}
		}
	}
	return remoteTUIThreadItemToolText(item)
}

func dynamicOutputContentItemsText(value any) string {
	var entries []map[string]any
	switch typed := value.(type) {
	case []any:
		for _, entry := range typed {
			if block, ok := entry.(map[string]any); ok {
				entries = append(entries, block)
			}
		}
	case []map[string]any:
		entries = typed
	}
	parts := []string{}
	for _, block := range entries {
		kind, _ := block["type"].(string)
		if kind != "" && kind != "input_text" && kind != "text" {
			continue
		}
		if text, ok := block["text"].(string); ok && strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func dynamicItemKind(item appserver.ThreadItem) string {
	if value, ok := item.Data["kind"].(string); ok {
		return value
	}
	return ""
}

func dynamicItemDataString(item appserver.ThreadItem, key string) string {
	return remoteTUIAnyString(item.Data[key])
}

func dynamicItemDataAny(item appserver.ThreadItem, key string) any {
	return item.Data[key]
}

func stringPointerOrNil(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// ---- response shaping ----

func dynamicToolFailureResponse(message string) appserver.DynamicToolCallResponse {
	return appserver.DynamicToolCallResponse{
		Success: false,
		ContentItems: []appserver.DynamicToolCallOutputContent{{
			Type: "inputText",
			Text: truncateDynamicText(message, dynamicMaxErrorChars),
		}},
	}
}

// dynamicToolSuccessResponse serializes the value without cutting JSON or
// sacrificing answers to supporting history (Rust #47100
// dynamic_tools_response::serialize).
func dynamicToolSuccessResponse(value map[string]any) appserver.DynamicToolCallResponse {
	text, err := dynamicSerializeToolResponse(value)
	if err != nil {
		return dynamicToolFailureResponse(err.Error())
	}
	return appserver.DynamicToolCallResponse{
		Success:      true,
		ContentItems: []appserver.DynamicToolCallOutputContent{{Type: "inputText", Text: text}},
	}
}

func dynamicSerializeToolResponse(value map[string]any) (string, error) {
	var serialized any = value
	text, err := dynamicMarshalResponse(serialized)
	if err != nil {
		return "", err
	}
	if len(text) <= dynamicMaxResponseBytes {
		return text, nil
	}
	value["truncated"] = true
	dynamicCompactResponseMetadata(value)
	if text, err = dynamicMarshalResponse(value); err != nil {
		return "", err
	}
	if len(text) <= dynamicMaxResponseBytes {
		return text, nil
	}
	// Search from the compact result each time: a failed fit must not
	// permanently erase text that fits once a smaller per-field limit is
	// chosen.
	low, high := 0, dynamicMaxResponseBytes
	best := ""
	for low <= high {
		limit := low + (high-low)/2
		candidate := dynamicCloneResponseValue(value)
		dynamicTruncateResponseContent(candidate, limit)
		text, err := dynamicMarshalResponse(candidate)
		if err != nil {
			return "", err
		}
		if len(text) <= dynamicMaxResponseBytes {
			best = text
			low = limit + 1
		} else if limit == 0 {
			break
		} else {
			high = limit - 1
		}
	}
	if best == "" {
		return "", errors.New("Task response metadata exceeds the output budget")
	}
	return best, nil
}

func dynamicMarshalResponse(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// dynamicCompactResponseMetadata keeps every target and answer while dropping
// supporting history that no longer fits (Rust #47100). Lists retain every
// entry so the server's pagination cursor remains valid.
func dynamicCompactResponseMetadata(value map[string]any) {
	if turns, ok := value["turns"].([]any); ok {
		for index, rawTurn := range turns {
			turn, ok := rawTurn.(map[string]any)
			if !ok {
				continue
			}
			var answer any
			if items, ok := turn["items"].([]any); ok {
				for itemIndex := len(items) - 1; itemIndex >= 0; itemIndex-- {
					item, ok := items[itemIndex].(map[string]any)
					if !ok || item["type"] != "agentMessage" {
						continue
					}
					answer = item
					break
				}
			}
			compactedItems := []any{}
			if answer != nil {
				compactedItems = append(compactedItems, answer)
			}
			turns[index] = map[string]any{
				"id":        turn["id"],
				"status":    turn["status"],
				"error":     dynamicCompactTurnError(turn["error"]),
				"items":     compactedItems,
				"truncated": true,
			}
		}
		if thread, ok := value["thread"].(map[string]any); ok {
			value["thread"] = map[string]any{"id": thread["id"], "status": thread["status"]}
		}
		return
	}
	if polls, ok := value["polls"].([]any); ok {
		for index, rawPoll := range polls {
			poll, ok := rawPoll.(map[string]any)
			if !ok {
				continue
			}
			var latestTurn any
			if turn, ok := poll["latestTurn"].(map[string]any); ok {
				latestTurn = map[string]any{
					"id":     turn["id"],
					"status": turn["status"],
					"error":  dynamicCompactTurnError(turn["error"]),
				}
			}
			polls[index] = map[string]any{
				"schemaVersion":          poll["schemaVersion"],
				"thread":                 poll["thread"],
				"cursor":                 poll["cursor"],
				"changed":                poll["changed"],
				"latestTurn":             latestTurn,
				"latestAssistantMessage": poll["latestAssistantMessage"],
				"truncated":              true,
			}
		}
		return
	}
	if threads, ok := value["threads"].([]any); ok {
		for index, rawThread := range threads {
			thread, ok := rawThread.(map[string]any)
			if !ok {
				continue
			}
			threads[index] = map[string]any{
				"id":        thread["id"],
				"kind":      thread["kind"],
				"title":     thread["title"],
				"summary":   thread["summary"],
				"status":    thread["status"],
				"truncated": true,
			}
		}
	}
}

func dynamicCompactTurnError(raw any) any {
	fields, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	return map[string]any{"message": fields["message"]}
}

func dynamicTruncateResponseContent(value any, limit int) {
	switch typed := value.(type) {
	case map[string]any:
		truncated := false
		for name, item := range typed {
			if name == "text" || name == "title" || name == "summary" || name == "message" {
				if text, ok := item.(string); ok {
					runes := []rune(text)
					if len(runes) > limit {
						typed[name] = string(runes[:limit])
						truncated = true
					}
					continue
				}
			}
			dynamicTruncateResponseContent(item, limit)
		}
		if truncated {
			typed["truncated"] = true
		}
	case []any:
		for _, item := range typed {
			dynamicTruncateResponseContent(item, limit)
		}
	}
}

func dynamicCloneResponseValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for name, item := range typed {
			out[name] = dynamicCloneResponseValue(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = dynamicCloneResponseValue(item)
		}
		return out
	default:
		return value
	}
}

// ---- app-server access ----

func (e *dynamicToolExecutor) readThread(threadID string) (*appserver.Thread, error) {
	var response appserver.ThreadReadResponse
	if err := e.request(appserver.MethodThreadRead, appserver.ThreadReadParams{
		ThreadID:     strings.TrimSpace(threadID),
		IncludeTurns: false,
	}, &response); err != nil {
		return nil, err
	}
	if response.Thread == nil || strings.TrimSpace(response.Thread.ID) == "" {
		return nil, errors.New("thread/read returned no thread")
	}
	return response.Thread, nil
}

// resumeThread loads a thread under the calling thread's config, with the
// history-pagination fallback (Rust request_with_history_fallback).
func (e *dynamicToolExecutor) resumeThread(threadID string, excludeTurns bool, config map[string]any) (*appserver.ThreadResumeResponse, error) {
	build := func(exclude bool) appserver.ThreadResumeParams {
		return appserver.ThreadResumeParams{
			ThreadID:     strings.TrimSpace(threadID),
			ExcludeTurns: exclude,
			Config:       config,
		}
	}
	var response appserver.ThreadResumeResponse
	if err := e.request(appserver.MethodThreadResume, build(excludeTurns), &response); err != nil {
		if !excludeTurns || !isHistoryPaginationUnsupportedError(err) {
			return nil, err
		}
		response = appserver.ThreadResumeResponse{}
		if err := e.request(appserver.MethodThreadResume, build(false), &response); err != nil {
			return nil, err
		}
	}
	return &response, nil
}

// startTurn submits a tool-output turn that delegates a prompt (Rust start_turn).
// cyberAccessProgram is the resolved target-thread program, empty when the
// server should apply its automatic treatment.
func (e *dynamicToolExecutor) startTurn(threadID string, tool string, prompt string, model *string, sandboxPolicy any, cyberAccessProgram string) error {
	params := turn.TurnStartParams{
		ThreadID: strings.TrimSpace(threadID),
		ToolOutput: &turn.TurnToolOutput{
			Retain:    true,
			Name:      tool,
			Namespace: DynamicToolNamespace,
			Output:    turn.ToolOutputText(prompt),
		},
		SandboxPolicy:      sandboxPolicy,
		CyberAccessProgram: wireCyberAccessProgram(cyberAccessProgram),
	}
	if model != nil {
		params.Model = strings.TrimSpace(*model)
	}
	var response turn.TurnStartResponse
	return e.request(appserver.MethodTurnStart, params, &response)
}

func (e *dynamicToolExecutor) registerBackgroundThread(thread *appserver.Thread, taskToolsAvailable bool) error {
	if thread == nil {
		return errors.New("background task metadata is missing")
	}
	threadID := strings.TrimSpace(thread.ID)
	if threadID == "" {
		return errors.New("background task requires a thread id")
	}
	if e.options.RegisterBackgroundThreadMetadata != nil {
		if err := e.options.RegisterBackgroundThreadMetadata(thread, taskToolsAvailable); err != nil {
			return fmt.Errorf("Failed to register background task: %v", err)
		}
		return nil
	}
	if e.options.RegisterBackgroundThread == nil {
		return nil
	}
	if err := e.options.RegisterBackgroundThread(threadID, taskToolsAvailable); err != nil {
		return fmt.Errorf("Failed to register background task: %v", err)
	}
	return nil
}

// threadTurnsPage returns up to limit turns newest-first, with the legacy
// thread/read fallback (Rust thread/turns/list handling).
func (e *dynamicToolExecutor) threadTurnsPage(threadID string, cursor *string, limit int) ([]appserver.Turn, *string, error) {
	pageLimit := limit
	params := appserver.ThreadTurnsListParams{
		ThreadID:      strings.TrimSpace(threadID),
		Cursor:        cursor,
		Limit:         &pageLimit,
		SortDirection: appserver.SortDesc,
		ItemsView:     appserver.TurnItemsFull,
	}
	var page appserver.TurnsPage
	if err := e.request(appserver.MethodThreadTurnsList, params, &page); err != nil {
		if !isHistoryPaginationUnsupportedError(err) {
			return nil, nil, err
		}
		return e.threadTurnsPageFromRead(threadID, cursor, limit)
	}
	return page.Data, page.NextCursor, nil
}

// readThreadTurnsPage mirrors Rust's read_thread paging (#61955): a paginated
// thread requests turn metadata without items, then loads the newest
// dynamicReadItemsPerTurn items of each turn through thread/items/list and
// restores chronological order before the summary keeps the newest items.
func (e *dynamicToolExecutor) readThreadTurnsPage(threadID string, cursor *string, limit int, paginated bool) ([]appserver.Turn, *string, error) {
	if !paginated {
		return e.threadTurnsPage(threadID, cursor, limit)
	}
	pageLimit := limit
	params := appserver.ThreadTurnsListParams{
		ThreadID:      strings.TrimSpace(threadID),
		Cursor:        cursor,
		Limit:         &pageLimit,
		SortDirection: appserver.SortDesc,
		ItemsView:     appserver.TurnItemsNotLoaded,
	}
	var page appserver.TurnsPage
	if err := e.request(appserver.MethodThreadTurnsList, params, &page); err != nil {
		if !isHistoryPaginationUnsupportedError(err) {
			return nil, nil, err
		}
		return e.threadTurnsPageFromRead(threadID, cursor, limit)
	}
	turns := page.Data
	for index := range turns {
		items, err := e.newestTurnItems(threadID, turns[index].ID, dynamicReadItemsPerTurn)
		if err != nil {
			return nil, nil, err
		}
		turns[index].Items = items
	}
	return turns, page.NextCursor, nil
}

// newestTurnItems returns the newest items of one turn in chronological order.
func (e *dynamicToolExecutor) newestTurnItems(threadID string, turnID string, limit int) ([]appserver.ThreadItem, error) {
	pageLimit := limit
	params := appserver.ThreadItemsListParams{
		ThreadID:      strings.TrimSpace(threadID),
		TurnID:        &turnID,
		Limit:         &pageLimit,
		SortDirection: appserver.SortDesc,
	}
	var page appserver.ThreadItemsListResponse
	if err := e.request(appserver.MethodThreadItemsList, params, &page); err != nil {
		return nil, err
	}
	items := make([]appserver.ThreadItem, 0, len(page.Data))
	for index := len(page.Data) - 1; index >= 0; index-- {
		items = append(items, page.Data[index].Item)
	}
	return items, nil
}

func (e *dynamicToolExecutor) threadTurnsPageFromRead(threadID string, cursor *string, limit int) ([]appserver.Turn, *string, error) {
	var response appserver.ThreadReadResponse
	if err := e.request(appserver.MethodThreadRead, appserver.ThreadReadParams{
		ThreadID:     strings.TrimSpace(threadID),
		IncludeTurns: true,
	}, &response); err != nil {
		return nil, nil, err
	}
	if response.Thread == nil {
		return nil, nil, errors.New("thread/read returned no thread")
	}
	turns := response.Thread.Turns
	end := len(turns)
	if cursor != nil && strings.TrimSpace(*cursor) != "" {
		found := -1
		for index := range turns {
			if turns[index].ID == strings.TrimSpace(*cursor) {
				found = index
				break
			}
		}
		if found < 0 {
			return nil, nil, fmt.Errorf("Unknown cursor: %s", strings.TrimSpace(*cursor))
		}
		end = found
	}
	selected := make([]appserver.Turn, 0, limit)
	for index := end - 1; index >= 0 && len(selected) < limit; index-- {
		selected = append(selected, turns[index])
	}
	var nextCursor *string
	if end > len(selected) && len(selected) > 0 {
		value := selected[len(selected)-1].ID
		nextCursor = &value
	}
	return selected, nextCursor, nil
}

// latestTurnAndItems returns the newest turn and its newest items for the wait
// snapshot (Rust wait_threads' per-target read).
func (e *dynamicToolExecutor) latestTurnAndItems(threadID string) (*appserver.Turn, []appserver.ThreadItem, error) {
	turns, _, err := e.threadTurnsPage(threadID, nil, 1)
	if err != nil {
		return nil, nil, err
	}
	if len(turns) == 0 {
		return nil, nil, nil
	}
	latest := turns[0]
	limit := dynamicReadItemsPerTurn
	params := appserver.ThreadItemsListParams{
		ThreadID:      strings.TrimSpace(threadID),
		TurnID:        &latest.ID,
		Limit:         &limit,
		SortDirection: appserver.SortDesc,
	}
	var page appserver.ThreadItemsListResponse
	if err := e.request(appserver.MethodThreadItemsList, params, &page); err == nil {
		items := make([]appserver.ThreadItem, 0, len(page.Data))
		for _, entry := range page.Data {
			items = append(items, entry.Item)
		}
		return &latest, items, nil
	}
	items := make([]appserver.ThreadItem, 0, len(latest.Items))
	for index := len(latest.Items) - 1; index >= 0 && len(items) < limit; index-- {
		items = append(items, latest.Items[index])
	}
	return &latest, items, nil
}

func isHistoryPaginationUnsupportedError(err error) bool {
	var rpcErr *remoteRPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	if rpcErr.Code == -32601 {
		return true
	}
	if rpcErr.Code != -32600 && rpcErr.Code != -32602 {
		return false
	}
	message := strings.ToLower(rpcErr.Message)
	for _, needle := range []string{
		"historymode", "history mode", "excludeturns", "exclude turns",
		"thread/turns/list", "thread/items/list",
	} {
		if strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

// dynamicSandboxFromResume maps a resumed sandbox policy to the start mode and
// the turn policy (Rust create_thread's sandbox inheritance).
func dynamicSandboxFromResume(resumed *appserver.ThreadResumeResponse) (any, any, error) {
	if resumed == nil {
		return nil, nil, nil
	}
	policyType := ""
	if fields, ok := resumed.Sandbox.(map[string]any); ok {
		policyType = remoteTUIAnyString(fields["type"])
	} else if text, ok := resumed.Sandbox.(string); ok {
		policyType = text
	}
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(policyType), "_", "")) {
	case "dangerfullaccess":
		return "danger-full-access", resumed.Sandbox, nil
	case "readonly":
		return "read-only", resumed.Sandbox, nil
	case "workspacewrite":
		return "workspace-write", resumed.Sandbox, nil
	case "externalsandbox":
		return nil, nil, errors.New("Cannot inherit an external sandbox without a permission profile")
	default:
		return nil, resumed.Sandbox, nil
	}
}

// ---- wait_threads snapshot shaping ----

func dynamicWaitCursor(thread *appserver.Thread, latestTurn *appserver.Turn, latestItems []appserver.ThreadItem) string {
	payload := map[string]any{
		"updatedAt": thread.UpdatedAt,
		"status":    dynamicThreadStatusLabel(thread.Status),
	}
	if latestTurn != nil {
		payload["turnId"] = latestTurn.ID
		payload["turnStatus"] = string(latestTurn.Status)
	} else {
		payload["turnId"] = nil
		payload["turnStatus"] = nil
	}
	if len(latestItems) > 0 {
		payload["latestItemId"] = latestItems[0].ID
	} else {
		payload["latestItemId"] = nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(data)
}

func dynamicWaitWake(thread *appserver.Thread, latestTurn *appserver.Turn, changed bool) map[string]any {
	status := dynamicThreadStatusLabel(thread.Status)
	switch status {
	case "idle":
		if latestTurn != nil {
			if changed && latestTurn.Status != appserver.TurnStatusInProgress {
				return map[string]any{"threadId": thread.ID, "reason": "turnCompleted", "turnId": latestTurn.ID}
			}
			return nil
		}
		return map[string]any{"threadId": thread.ID, "reason": "inactiveStatus"}
	case "notLoaded", "systemError":
		return map[string]any{"threadId": thread.ID, "reason": "inactiveStatus"}
	case "active":
		if len(thread.Status.ActiveFlags) > 0 {
			return map[string]any{"threadId": thread.ID, "reason": "actionableStatus"}
		}
	}
	return nil
}

func dynamicWaitPoll(thread *appserver.Thread, latestTurn *appserver.Turn, latestItems []appserver.ThreadItem, cursor string, changed bool) map[string]any {
	poll := map[string]any{
		"schemaVersion": 1,
		"thread":        map[string]any{"id": thread.ID, "status": dynamicThreadStatusLabel(thread.Status)},
		"cursor":        cursor,
		"revision":      thread.UpdatedAt,
		"changed":       changed,
		"latestTurn":    nil,
	}
	if latestTurn != nil {
		var errorValue any
		if latestTurn.Error != nil {
			errorValue = map[string]any{"message": latestTurn.Error.Message}
		}
		poll["latestTurn"] = map[string]any{
			"id":          latestTurn.ID,
			"status":      string(latestTurn.Status),
			"error":       errorValue,
			"startedAt":   latestTurn.StartedAt,
			"completedAt": latestTurn.CompletedAt,
			"durationMs":  latestTurn.DurationMS,
		}
	}
	assistantID, assistant := dynamicLatestAssistantMessage(latestTurn)
	poll["latestAssistantMessageId"] = assistantID
	poll["latestAssistantMessage"] = nil
	if changed {
		poll["latestAssistantMessage"] = assistant
	}
	markerID, marker := dynamicLatestToolMarker(latestTurn, latestItems)
	poll["latestToolMarkerId"] = markerID
	poll["latestToolMarker"] = nil
	if changed {
		poll["latestToolMarker"] = marker
	}
	return poll
}

func dynamicLatestAssistantMessage(turnRecord *appserver.Turn) (any, any) {
	if turnRecord == nil {
		return nil, nil
	}
	for index := len(turnRecord.Items) - 1; index >= 0; index-- {
		item := turnRecord.Items[index]
		if remoteTUINormalizedThreadItemType(item.Type) != "agentmessage" {
			continue
		}
		return item.ID, map[string]any{
			"id":     item.ID,
			"turnId": turnRecord.ID,
			"phase":  dynamicStringPointerValue(stringPointerOrNil(remoteTUIAnyString(item.Data["phase"]))),
			"text":   item.Text,
		}
	}
	return nil, nil
}

func dynamicLatestToolMarker(turnRecord *appserver.Turn, items []appserver.ThreadItem) (any, any) {
	if turnRecord == nil {
		return nil, nil
	}
	for _, item := range items {
		itemType := remoteTUINormalizedThreadItemType(item.Type)
		name := item.Name
		status := any(item.Status)
		switch itemType {
		case "commandexecution":
			return item.ID, map[string]any{"id": item.ID, "turnId": turnRecord.ID, "type": "commandExecution", "name": "commandExecution", "status": status}
		case "filechange":
			return item.ID, map[string]any{"id": item.ID, "turnId": turnRecord.ID, "type": "fileChange", "name": "fileChange", "status": status}
		case "mcptoolcall":
			return item.ID, map[string]any{"id": item.ID, "turnId": turnRecord.ID, "type": "mcpToolCall", "name": name, "status": status}
		case "dynamictoolcall":
			return item.ID, map[string]any{"id": item.ID, "turnId": turnRecord.ID, "type": "dynamicToolCall", "name": name, "status": status}
		case "collabagenttoolcall":
			return item.ID, map[string]any{"id": item.ID, "turnId": turnRecord.ID, "type": "collabAgentToolCall", "name": name, "status": status}
		case "websearch":
			return item.ID, map[string]any{"id": item.ID, "turnId": turnRecord.ID, "type": "webSearch", "name": "webSearch", "status": nil}
		case "sleep":
			return item.ID, map[string]any{"id": item.ID, "turnId": turnRecord.ID, "type": "sleep", "name": "sleep", "status": nil}
		}
	}
	return nil, nil
}
