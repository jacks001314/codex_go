package appserver

import (
	"strings"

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
	if r == nil || budget == nil || info == nil {
		return nil
	}
	if info.ContextWindow <= 0 && info.MaxContextWindow <= 0 {
		return nil
	}
	agentName := "/root"
	if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(threadID)), true, false); err == nil && record != nil {
		if path := strings.TrimSpace(record.Metadata.AgentPath); path != "" {
			agentName = path
		}
	}
	ids := r.autoCompactWindowIDsForThread(threadID)
	description := contextWindowDescription(agentName, ids)
	hints := make([]string, 0, 1)
	selection := r.historyNotesSelectionForTurn(cfg, params)
	// Rust #70036: History and Notes need the current window identity even when
	// token budgeting is off; window metadata is emitted when any history/notes
	// surface is active, without exposing new_context solely for those tools.
	if !budget.Enabled && !selection.Enabled() {
		return nil
	}
	// Rust #70026: recent-note preloading is selected independently from Notes
	// tools, and context-window information is agent.thread_hint tool output
	// whenever any history/notes surface or recent-note preload is active.
	if selection.RecentNotes != config.RecentNotesNone {
		if hint, ok := r.historyNotesThreadHintText(cfg, params, threadID, info); ok {
			hints = append(hints, hint)
		}
	}
	if budget.ContextWindowAsToolOutput || selection.Enabled() {
		text := description
		for _, hint := range hints {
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
	if len(hints) > 0 {
		body += "\n" + strings.Join(hints, "\n")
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
