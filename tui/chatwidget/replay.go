package chatwidget

import (
	"encoding/json"
	"strings"

	"codex_go/appserver"
	"codex_go/context"
	"codex_go/promptdelivery"
	historycell "codex_go/tui/history_cell"
)

type ReplayState struct {
	Kind ReplayKind
}

type ReplayThreadItemKind string

const (
	ReplayThreadItemUserMessage        ReplayThreadItemKind = "user_message"
	ReplayThreadItemAgentMessage       ReplayThreadItemKind = "agent_message"
	ReplayThreadItemPlan               ReplayThreadItemKind = "plan"
	ReplayThreadItemReasoning          ReplayThreadItemKind = "reasoning"
	ReplayThreadItemCommandExecution   ReplayThreadItemKind = "command_execution"
	ReplayThreadItemFileChange         ReplayThreadItemKind = "file_change"
	ReplayThreadItemMcpToolCall        ReplayThreadItemKind = "mcp_tool_call"
	ReplayThreadItemWebSearch          ReplayThreadItemKind = "web_search"
	ReplayThreadItemImageView          ReplayThreadItemKind = "image_view"
	ReplayThreadItemImageGeneration    ReplayThreadItemKind = "image_generation"
	ReplayThreadItemEnteredReviewMode  ReplayThreadItemKind = "entered_review_mode"
	ReplayThreadItemExitedReviewMode   ReplayThreadItemKind = "exited_review_mode"
	ReplayThreadItemContextCompaction  ReplayThreadItemKind = "context_compaction"
	ReplayThreadItemHookPrompt         ReplayThreadItemKind = "hook_prompt"
	ReplayThreadItemCollabAgent        ReplayThreadItemKind = "collab_agent_tool_call"
	ReplayThreadItemSubAgentActivity   ReplayThreadItemKind = "sub_agent_activity"
	ReplayThreadItemDynamicToolCall    ReplayThreadItemKind = "dynamic_tool_call"
	ReplayThreadItemSleep              ReplayThreadItemKind = "sleep"
	ReplayThreadItemFunctionCallOutput ReplayThreadItemKind = "function_call_output"
)

type ReplayItemRoute string

const (
	ReplayItemRouteCommittedUserMessage   ReplayItemRoute = "committed_user_message"
	ReplayItemRouteAgentMessageCompleted  ReplayItemRoute = "agent_message_completed"
	ReplayItemRoutePlanCompleted          ReplayItemRoute = "plan_completed"
	ReplayItemRouteReasoningFinalizeOnly  ReplayItemRoute = "reasoning_finalize_only"
	ReplayItemRouteReasoningReplaySummary ReplayItemRoute = "reasoning_replay_summary"
	ReplayItemRouteReasoningReplayRaw     ReplayItemRoute = "reasoning_replay_raw"
	ReplayItemRouteCommandStarted         ReplayItemRoute = "command_started"
	ReplayItemRouteCommandCompleted       ReplayItemRoute = "command_completed"
	ReplayItemRouteIgnoreInProgressPatch  ReplayItemRoute = "ignore_in_progress_patch"
	ReplayItemRouteFileChangeCompleted    ReplayItemRoute = "file_change_completed"
	ReplayItemRouteMcpToolStarted         ReplayItemRoute = "mcp_tool_started"
	ReplayItemRouteMcpToolCompleted       ReplayItemRoute = "mcp_tool_completed"
	ReplayItemRouteWebSearchBeginEnd      ReplayItemRoute = "web_search_begin_end"
	ReplayItemRouteViewImage              ReplayItemRoute = "view_image"
	ReplayItemRouteImageGenerationEnd     ReplayItemRoute = "image_generation_end"
	ReplayItemRouteEnterReviewMode        ReplayItemRoute = "enter_review_mode"
	ReplayItemRouteExitReviewMode         ReplayItemRoute = "exit_review_mode"
	ReplayItemRouteContextCompactedInfo   ReplayItemRoute = "context_compacted_info"
	ReplayItemRouteIgnoreHookPrompt       ReplayItemRoute = "ignore_hook_prompt"
	ReplayItemRouteCollabAgentToolCall    ReplayItemRoute = "collab_agent_tool_call"
	ReplayItemRouteSubAgentActivity       ReplayItemRoute = "sub_agent_activity"
	ReplayItemRouteIgnoreDynamicToolCall  ReplayItemRoute = "ignore_dynamic_tool_call"
	ReplayItemRouteIgnoreSleep            ReplayItemRoute = "ignore_sleep"
	ReplayItemRouteFunctionCallOutput     ReplayItemRoute = "function_call_output"
	ReplayItemRouteUnknown                ReplayItemRoute = "unknown"
)

type ReplayItemDecision struct {
	Route                ReplayItemRoute
	FromReplay           bool
	ReplayKind           ReplayKind
	RequestRedraw        bool
	ReplayReasoningDelta bool
}

func (s ReplayState) FromReplay() bool {
	return s.Kind != ReplayNone
}

func (s ReplayState) IsResumeInitialMessages() bool {
	return s.Kind == ReplayResumeInitialMessages
}

func ShouldSuppressDuringReplay(replay ReplayKind, notification ServerNotificationKind) bool {
	return replay == ReplayResumeInitialMessages && (notification == NotificationTurnStarted || notification == NotificationError)
}

func ClassifyReplayThreadItem(kind ReplayThreadItemKind, status string, replay ReplayKind, turnID string, showRawReasoning bool) ReplayItemDecision {
	decision := ReplayItemDecision{
		FromReplay:    replay != ReplayNone,
		ReplayKind:    replay,
		RequestRedraw: replay == ReplayThreadSnapshot && turnID == "",
	}
	switch kind {
	case ReplayThreadItemUserMessage:
		decision.Route = ReplayItemRouteCommittedUserMessage
	case ReplayThreadItemAgentMessage:
		decision.Route = ReplayItemRouteAgentMessageCompleted
	case ReplayThreadItemPlan:
		decision.Route = ReplayItemRoutePlanCompleted
	case ReplayThreadItemReasoning:
		if replay == ReplayNone {
			decision.Route = ReplayItemRouteReasoningFinalizeOnly
		} else if showRawReasoning {
			decision.Route = ReplayItemRouteReasoningReplayRaw
			decision.ReplayReasoningDelta = true
		} else {
			decision.Route = ReplayItemRouteReasoningReplaySummary
			decision.ReplayReasoningDelta = true
		}
	case ReplayThreadItemCommandExecution:
		if isReplayInProgressStatus(status) {
			decision.Route = ReplayItemRouteCommandStarted
		} else {
			decision.Route = ReplayItemRouteCommandCompleted
		}
	case ReplayThreadItemFileChange:
		if isReplayInProgressStatus(status) {
			decision.Route = ReplayItemRouteIgnoreInProgressPatch
		} else {
			decision.Route = ReplayItemRouteFileChangeCompleted
		}
	case ReplayThreadItemMcpToolCall:
		if isReplayInProgressStatus(status) {
			decision.Route = ReplayItemRouteMcpToolStarted
		} else {
			decision.Route = ReplayItemRouteMcpToolCompleted
		}
	case ReplayThreadItemWebSearch:
		decision.Route = ReplayItemRouteWebSearchBeginEnd
	case ReplayThreadItemImageView:
		decision.Route = ReplayItemRouteViewImage
	case ReplayThreadItemImageGeneration:
		decision.Route = ReplayItemRouteImageGenerationEnd
	case ReplayThreadItemEnteredReviewMode:
		if replay == ReplayNone {
			decision.Route = ReplayItemRouteUnknown
		} else {
			decision.Route = ReplayItemRouteEnterReviewMode
		}
	case ReplayThreadItemExitedReviewMode:
		decision.Route = ReplayItemRouteExitReviewMode
	case ReplayThreadItemContextCompaction:
		decision.Route = ReplayItemRouteContextCompactedInfo
	case ReplayThreadItemHookPrompt:
		decision.Route = ReplayItemRouteIgnoreHookPrompt
	case ReplayThreadItemCollabAgent:
		decision.Route = ReplayItemRouteCollabAgentToolCall
	case ReplayThreadItemSubAgentActivity:
		decision.Route = ReplayItemRouteSubAgentActivity
	case ReplayThreadItemDynamicToolCall:
		decision.Route = ReplayItemRouteIgnoreDynamicToolCall
	case ReplayThreadItemSleep:
		decision.Route = ReplayItemRouteIgnoreSleep
	case ReplayThreadItemFunctionCallOutput:
		// Rust #41046: delegated create_thread / send_message_to_thread outputs
		// render a source-attributed notice; other function outputs are ignored.
		decision.Route = ReplayItemRouteFunctionCallOutput
	default:
		decision.Route = ReplayItemRouteUnknown
	}
	return decision
}

// ReplayDelegatedToolOutput parses a replayed function-call output item that
// carries a delegated prompt from a trusted Codex namespace (Rust #41046
// parse_delegated_tool_output). Explicit automation and tool-result kinds never
// qualify, and structured output only participates in the legacy unkinded path.
func ReplayDelegatedToolOutput(item appserver.ThreadItem) (string, string, bool) {
	if !replayIsFunctionCallOutput(item) {
		return "", "", false
	}
	kind := replayFunctionCallOutputKind(item)
	if kind != "" && kind != "delegation" {
		return "", "", false
	}
	text, isText := replayFunctionCallOutputText(item)
	if kind == "delegation" && !isText {
		return "", "", false
	}
	if kind == "" && !isText {
		text = replayFunctionCallOutputLossyText(item)
	}
	if kind == "" && strings.TrimSpace(text) == "" {
		return "", "", false
	}
	if !((item.Namespace == "codex_tui" || item.Namespace == "codex_app") &&
		(item.Name == "create_thread" || item.Name == "send_message_to_thread")) {
		return "", "", false
	}
	return context.ParseDelegatedPrompt(text)
}

// ReplayDelegatedToolOutputCell returns the history cell Rust renders for a
// replayed delivered tool output, reporting whether the item produced one.
func ReplayDelegatedToolOutputCell(item appserver.ThreadItem) (historycell.HistoryCell, bool) {
	if !replayIsFunctionCallOutput(item) {
		return nil, false
	}
	kind := replayFunctionCallOutputKind(item)
	text, isText := replayFunctionCallOutputText(item)
	if isText {
		if instructions, ok := promptdelivery.AutomationInstructions(
			kind, item.Namespace, item.Name, text,
		); ok {
			return historycell.NewDeliveredPromptCell("Sent by scheduled task", instructions), true
		}
	}
	sourceThreadID, prompt, ok := ReplayDelegatedToolOutput(item)
	if ok {
		return historycell.NewDelegatedPromptCell(sourceThreadID, prompt), true
	}
	if prompt, ok := replayMarkedDelegationText(item); ok {
		return historycell.NewDeliveredPromptCell("Prompt", prompt), true
	}
	return nil, false
}

// replayMarkedDelegationText mirrors Rust marked_delegation_text: an explicit
// delegation label without an attributable sender still renders its prompt,
// with a compact delegation envelope unwrapped when possible.
func replayMarkedDelegationText(item appserver.ThreadItem) (string, bool) {
	if !replayIsFunctionCallOutput(item) || replayFunctionCallOutputKind(item) != "delegation" {
		return "", false
	}
	text, isText := replayFunctionCallOutputText(item)
	if !isText {
		return "", false
	}
	prompt := text
	if input, ok := promptdelivery.DelegationInput(text); ok {
		prompt = input
	}
	if strings.TrimSpace(prompt) == "" {
		return "", false
	}
	return prompt, true
}

func replayIsFunctionCallOutput(item appserver.ThreadItem) bool {
	normalized := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(item.Type), "_", ""), "-", "")
	return strings.EqualFold(normalized, "functioncalloutput")
}

func replayFunctionCallOutputText(item appserver.ThreadItem) (string, bool) {
	if item.Data != nil {
		if value, present := item.Data["output"]; present {
			return replayOutputValueText(value)
		}
	}
	if len(item.Output) > 0 {
		var value any
		if json.Unmarshal(item.Output, &value) == nil {
			return replayOutputValueText(value)
		}
	}
	return item.Text, true
}

func replayFunctionCallOutputLossyText(item appserver.ThreadItem) string {
	text, _ := replayFunctionCallOutputText(item)
	if strings.TrimSpace(text) != "" {
		return text
	}
	if item.Data != nil && item.Data["output"] != nil {
		if joined := replayJoinedInputText(item.Data["output"]); joined != "" {
			return joined
		}
	}
	if len(item.Output) > 0 {
		var value any
		if json.Unmarshal(item.Output, &value) == nil {
			return replayJoinedInputText(value)
		}
	}
	return text
}

func replayOutputValueText(value any) (string, bool) {
	switch typed := value.(type) {
	case nil:
		return "", true
	case string:
		return typed, true
	case []any, []map[string]any:
		return "", false
	default:
		return jsonStringOrEmpty(value), false
	}
}

func replayJoinedInputText(value any) string {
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
	case map[string]any:
		entries = []map[string]any{typed}
	}
	parts := []string{}
	for _, block := range entries {
		kind, _ := block["type"].(string)
		if kind != "" && kind != "input_text" && kind != "text" {
			continue
		}
		text, _ := block["text"].(string)
		if strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func jsonStringOrEmpty(value any) string {
	text, _ := value.(string)
	return text
}

func replayFunctionCallOutputKind(item appserver.ThreadItem) string {
	if value, ok := item.Data["kind"].(string); ok {
		return value
	}
	return ""
}

func isReplayInProgressStatus(status string) bool {
	return status == "in_progress" || status == "InProgress" || status == "running"
}
