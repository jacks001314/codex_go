package appserver

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"log/slog"
	"strings"

	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

type hookPromptXML struct {
	XMLName   xml.Name `xml:"hook_prompt"`
	HookRunID string   `xml:"hook_run_id,attr"`
	Text      string   `xml:",chardata"`
}

// turnStopHookCallback wires Stop/SubagentStop to the agent loop's actual
// terminal sampling boundary. Hook runner failures are observation failures,
// not turn failures, matching Rust's StopOutcome fallback behavior.
func (r *RuntimeRouter) turnStopHookCallback(params *turn.TurnStartParams, runConfig *appTurnRunConfig) turn.CompletionHook {
	if r == nil || params == nil || runConfig == nil {
		return nil
	}
	// Rust's legacy `notify` hook is registered beside the hook engine, so it
	// still runs when no configured or discovered hook applies to the turn.
	notifyArgv := r.legacyNotifyArgv(params)
	if !r.hookRunnerConfigured() && len(notifyArgv) == 0 {
		return nil
	}
	threadID := strings.TrimSpace(params.ThreadID)
	cwd := firstNonEmpty(params.CWD, r.services.DefaultCWD, ".")
	return func(ctx context.Context, hookCtx *turn.CompletionHookContext) (*turn.CompletionHookResult, error) {
		if hookCtx == nil || hookCtx.Response == nil {
			return nil, nil
		}
		turnID := ""
		if active := r.threads.ActiveTurn(threadID); active != nil {
			turnID = strings.TrimSpace(active.TurnID)
		}
		if turnID == "" {
			turnID = strings.TrimSpace(runConfig.RootTurnID)
		}
		notify := func() {
			if len(notifyArgv) == 0 {
				return
			}
			r.runLegacyNotify(ctx, notifyArgv, legacyNotifyPayload{
				ThreadID:             threadID,
				TurnID:               turnID,
				CWD:                  cwd,
				Client:               stringPtrIfNotEmpty(r.turnAppServerClientName(threadID, turnID)),
				InputMessages:        legacyNotifyInputMessages(hookCtx.PromptInput),
				LastAssistantMessage: responseLastAssistantMessage(hookCtx.Response),
			})
		}
		if !r.hookRunnerConfigured() {
			notify()
			return nil, nil
		}
		record, err := r.threadRecord(session.ThreadID(threadID), true, false)
		if err != nil || record == nil {
			if err != nil {
				slog.Warn("failed to resolve thread for stop hook", "thread_id", threadID, "error", err)
			}
			notify()
			return nil, nil
		}
		hooks := r.hooksForTurn(params)
		if len(hooks) == 0 {
			notify()
			return nil, nil
		}
		lastAssistantMessage := responseLastAssistantMessage(hookCtx.Response)
		modelID := firstNonEmpty(hookCtx.Model, runConfig.Model, record.Metadata.Model)
		permissionMode := firstNonEmpty(hookCtx.PermissionMode, r.hookPermissionModeForTurn(params))
		sessionID := hookSessionIdentifier(record.SessionID, threadID)
		requestMetadata := stopHookRequestMetadata(r.activeTurnClientMetadata(threadID, turnID, runConfig.ClientMetadata))
		subagent := lifecycleSubagentHookContext(record)

		var result *HookRunResult
		if subagent != nil {
			result, err = r.requireHookRunner().RunSubagentStop(ctx, &HookSubagentStopRequest{
				SessionID:            sessionID,
				ThreadID:             threadID,
				TurnID:               turnID,
				CWD:                  cwd,
				TranscriptPath:       r.parentHookTranscriptPath(record),
				AgentTranscriptPath:  r.sessionStartTranscriptPath(record),
				Model:                modelID,
				PermissionMode:       permissionMode,
				StopHookActive:       hookCtx.StopHookActive,
				AgentID:              subagent.AgentID,
				AgentType:            subagent.AgentType,
				LastAssistantMessage: lastAssistantMessage,
				Hooks:                hooks,
			})
		} else if runtimeRecordIsSubagent(record) {
			// Internal/synthetic subagents do not expose user-configured lifecycle
			// hooks, so they run neither ordinary Stop nor SubagentStop.
			notify()
			return nil, nil
		} else {
			result, err = r.requireHookRunner().RunStop(ctx, &HookStopRequest{
				SessionID:            sessionID,
				ThreadID:             threadID,
				TurnID:               turnID,
				CWD:                  cwd,
				TranscriptPath:       r.sessionStartTranscriptPath(record),
				Model:                modelID,
				PermissionMode:       permissionMode,
				RequestMetadata:      requestMetadata,
				StopHookActive:       hookCtx.StopHookActive,
				LastAssistantMessage: lastAssistantMessage,
				Hooks:                hooks,
			})
		}
		if err != nil {
			slog.Warn("stop hook failed", "thread_id", threadID, "turn_id", turnID, "error", err)
			notify()
			return nil, nil
		}
		completion := completionHookResultFromRun(result)
		if !legacyNotifySuppressedByStopHook(completion) {
			notify()
		}
		return completion, nil
	}
}

// legacyNotifySuppressedByStopHook mirrors Rust's TurnCompletionHooks::run_stop:
// a Stop hook that ends the turn drops the captured notify messages, and a hook
// that blocks the turn keeps them for the turn's eventual completion, so the
// notifier only hears about turns that actually finished.
func legacyNotifySuppressedByStopHook(completion *turn.CompletionHookResult) bool {
	if completion == nil {
		return false
	}
	return completion.ShouldStop || len(completion.Continue) > 0
}

func (r *RuntimeRouter) parentHookTranscriptPath(record *session.Record) *string {
	if r == nil || record == nil || record.ParentThreadID == "" {
		return nil
	}
	parent, err := r.threadRecord(record.ParentThreadID, true, false)
	if err != nil || parent == nil {
		if err != nil {
			slog.Warn("failed to resolve parent transcript path for subagent hook", "parent_thread_id", record.ParentThreadID, "error", err)
		}
		return nil
	}
	return r.sessionStartTranscriptPath(parent)
}

func responseLastAssistantMessage(response *model.AgentResponse) *string {
	messages := turn.ResponseAssistantMessages(response)
	for i := len(messages) - 1; i >= 0; i-- {
		if text := strings.TrimSpace(messages[i].Text); text != "" {
			return &text
		}
	}
	return nil
}

func stopHookRequestMetadata(metadata map[string]string) map[string]any {
	if len(metadata) == 0 {
		return nil
	}
	out := make(map[string]any, len(metadata))
	for key, value := range metadata {
		var decoded any
		if strings.TrimSpace(value) != "" && json.Unmarshal([]byte(value), &decoded) == nil {
			out[key] = decoded
			continue
		}
		out[key] = value
	}
	return out
}

func completionHookResultFromRun(result *HookRunResult) *turn.CompletionHookResult {
	if result == nil {
		return nil
	}
	out := &turn.CompletionHookResult{ShouldStop: result.Stopped}
	if !result.Blocked || result.Stopped {
		return out
	}
	content := make([]any, 0, len(result.Runs))
	for _, run := range result.Runs {
		if run.Status != HookRunBlocked {
			continue
		}
		text := blockedHookRunFeedback(run)
		if text == "" {
			text = strings.TrimSpace(result.BlockReason)
		}
		fragment, err := xml.Marshal(hookPromptXML{HookRunID: run.ID, Text: text})
		if err != nil || text == "" || strings.TrimSpace(run.ID) == "" {
			continue
		}
		content = append(content, map[string]any{"type": "input_text", "text": string(fragment)})
	}
	if len(content) > 0 {
		out.Continue = []any{map[string]any{"type": "message", "role": "user", "content": content}}
	}
	return out
}

func blockedHookRunFeedback(run HookRunSummary) string {
	chunks := []string{}
	for _, entry := range run.Entries {
		if entry.Kind == HookOutputFeedback && strings.TrimSpace(entry.Text) != "" {
			chunks = append(chunks, strings.TrimSpace(entry.Text))
		}
	}
	return strings.Join(chunks, "\n\n")
}
