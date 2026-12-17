package appserver

import (
	"strings"

	"codex_go/compact"
	"codex_go/session"
	"codex_go/turn"
	"codex_go/utils"
)

func pendingUserTextTokens(params *turn.TurnStartParams) int {
	if params == nil {
		return 0
	}
	bytes := len(params.Prompt)
	for _, input := range params.Input {
		if kind := strings.TrimSpace(input.Type); kind == "" || strings.EqualFold(kind, "text") {
			bytes += len(input.Text)
		}
	}
	return int(utils.ApproxTokensFromByteCount(bytes))
}

func pendingInputCanTriggerCompaction(record *session.Record, history []compact.Item) bool {
	if record == nil || len(history) == 0 {
		return false
	}
	boundary := usageBoundaryForHistory(record.Metadata.Extra, history)
	if boundary < 0 {
		boundary = 0
		for i := len(history) - 1; i >= 0; i-- {
			item := history[i]
			if item.Role == "assistant" || item.Type == "function_call" || item.Type == "reasoning" || item.Type == "compaction" {
				boundary = i + 1
				break
			}
		}
	}
	for _, item := range history[boundary:] {
		if item.Role == "developer" || (item.Type == "function_call_output" && item.CallID == "" && item.Name == "proposed_plan") {
			return false
		}
	}
	return true
}

func pendingInputReachesCompactionLimit(status compact.TokenStatus, windowLimit, pendingTokens int, alreadyCompacted bool) bool {
	if pendingTokens <= 0 {
		return false
	}
	if windowLimit > 0 && pendingTokens >= windowLimit-status.ActiveContextTokens {
		return true
	}
	if alreadyCompacted && status.AutoCompactScopeLimit > 0 && pendingTokens >= status.AutoCompactScopeLimit {
		return false
	}
	return status.TokensUntilCompaction != nil && pendingTokens >= *status.TokensUntilCompaction
}

func (r *RuntimeRouter) hasSynchronousUserPromptHook(params *turn.TurnStartParams) bool {
	for _, hook := range r.hooksForTurn(params) {
		if hook.Enabled && hook.EventName == HookEventUserPromptSubmit && hook.ExecutionMode != HookExecutionAsync {
			return true
		}
	}
	return false
}
