package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"codex_go/compact"
	"codex_go/model"
	"codex_go/state"
	"codex_go/tool"
	"codex_go/turn"
)

func emptyGoalFinalResult() *turn.AgentLoopResult {
	return &turn.AgentLoopResult{Response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message"}}}}
}

func goalFinalResult(text string) *turn.AgentLoopResult {
	return &turn.AgentLoopResult{Response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message", Text: text}}}}
}

func startAutomaticGoalTurn(router *RuntimeRouter, threadID, turnID, goalID string) {
	router.markStateThreadGoalTurnActiveNow(threadID, turnID, goalID, state.ThreadGoalActive)
	router.markGoalContinuation(threadID, turnID)
}

// TestGoalEmptyAutomaticContinuationsBlockAfterThree mirrors Rust #44320: three
// consecutive empty automatic continuations block the goal.
func TestGoalEmptyAutomaticContinuationsBlockAfterThree(t *testing.T) {
	router, stateRuntime, threadID := newGoalToolTestRouter(t)
	ctx := context.Background()
	goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "objective", state.ThreadGoalActive, nil)
	if err != nil || goal == nil {
		t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
	}
	for index := 0; index < goalEmptyResponseThreshold; index++ {
		turnID := fmt.Sprintf("empty-%d", index)
		startAutomaticGoalTurn(router, threadID, turnID, goal.GoalID)
		router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, emptyGoalFinalResult())
		router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
	}
	updated, err := stateRuntime.GetThreadGoal(ctx, threadID)
	if err != nil || updated == nil {
		t.Fatalf("goal after empty continuations = %#v, %v", updated, err)
	}
	if updated.Status != state.ThreadGoalBlocked {
		t.Fatalf("goal status = %q, want %q", updated.Status, state.ThreadGoalBlocked)
	}
}

// Rust #52640: interrupted automatic continuations without activity count
// toward the same three-turn breaker, while tool/user activity still resets it.
func TestGoalInterruptedAutomaticContinuationsCountTowardNoActivityLikeRust(t *testing.T) {
	router, stateRuntime, threadID := newGoalToolTestRouter(t)
	ctx := context.Background()
	goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "objective", state.ThreadGoalActive, nil)
	if err != nil || goal == nil {
		t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
	}
	interrupted := func(turnID string) {
		t.Helper()
		startAutomaticGoalTurn(router, threadID, turnID, goal.GoalID)
		router.markGoalTurnInterrupted(threadID, turnID)
		router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
	}
	for index := 0; index < goalEmptyResponseThreshold; index++ {
		interrupted(fmt.Sprintf("interrupted-%d", index))
	}
	updated, err := stateRuntime.GetThreadGoal(ctx, threadID)
	if err != nil || updated == nil || updated.Status != state.ThreadGoalBlocked {
		t.Fatalf("goal after interrupted continuations = %#v, %v", updated, err)
	}

	// Tool activity between interrupted turns breaks the streak.
	second, err := stateRuntime.UpdateThreadGoal(ctx, threadID, state.GoalUpdate{Status: ptrThreadGoalStatus(state.ThreadGoalActive)})
	if err != nil || second == nil {
		t.Fatalf("reactivate goal = %#v, %v", second, err)
	}
	interrupted("interrupted-a")
	interrupted("interrupted-b")
	toolTurn := "tool-activity-after-interrupt"
	startAutomaticGoalTurn(router, threadID, toolTurn, second.GoalID)
	router.recordGoalToolOutcome(threadID, toolTurn, goalExecFailureExecution(tool.DefaultShellCommandToolName, true, true))
	router.recordGoalResultItems(threadID, toolTurn, &turn.TurnStartParams{ThreadID: threadID}, emptyGoalFinalResult())
	router.finishStateThreadGoalTurn(threadID, toolTurn, time.Now().UTC(), 0, nil)
	interrupted("interrupted-c")
	interrupted("interrupted-d")
	if updated, _ := stateRuntime.GetThreadGoal(ctx, threadID); updated == nil || updated.Status != state.ThreadGoalActive {
		t.Fatalf("tool activity did not reset interrupted streak: %#v", updated)
	}
}

// TestGoalEmptyStreakResetsOnActivityAndNonAutomaticTurns verifies the streak
// resets on final-answer text, commentary, or tool activity, and that
// non-automatic turns never advance it.
func TestGoalEmptyStreakResetsOnActivityAndNonAutomaticTurns(t *testing.T) {
	router, stateRuntime, threadID := newGoalToolTestRouter(t)
	ctx := context.Background()
	goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "objective", state.ThreadGoalActive, nil)
	if err != nil || goal == nil {
		t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
	}
	runEmpty := func(prefix string, automatic bool) {
		t.Helper()
		turnID := prefix + fmt.Sprintf("-%d", time.Now().UnixNano())
		router.markStateThreadGoalTurnActiveNow(threadID, turnID, goal.GoalID, goal.Status)
		if automatic {
			router.markGoalContinuation(threadID, turnID)
		}
		router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, emptyGoalFinalResult())
		router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
	}
	runEmpty("user", false)
	runEmpty("user", false)
	runEmpty("user", false)
	if updated, _ := stateRuntime.GetThreadGoal(ctx, threadID); updated == nil || updated.Status != state.ThreadGoalActive {
		t.Fatalf("non-automatic turns blocked the goal: %#v", updated)
	}

	runEmpty("auto", true)
	runEmpty("auto", true)
	// A recovered final answer resets the streak before the third empty turn.
	recoveryTurn := "recovery"
	startAutomaticGoalTurn(router, threadID, recoveryTurn, goal.GoalID)
	router.recordGoalResultItems(threadID, recoveryTurn, &turn.TurnStartParams{ThreadID: threadID}, goalFinalResult("progress"))
	router.finishStateThreadGoalTurn(threadID, recoveryTurn, time.Now().UTC(), 0, nil)
	// Tool activity also resets the streak.
	toolTurn := "tool-activity"
	startAutomaticGoalTurn(router, threadID, toolTurn, goal.GoalID)
	router.recordGoalToolOutcome(threadID, toolTurn, goalExecFailureExecution(tool.DefaultShellCommandToolName, true, true))
	router.recordGoalResultItems(threadID, toolTurn, &turn.TurnStartParams{ThreadID: threadID}, emptyGoalFinalResult())
	router.finishStateThreadGoalTurn(threadID, toolTurn, time.Now().UTC(), 0, nil)
	runEmpty("auto", true)
	runEmpty("auto", true)
	if updated, _ := stateRuntime.GetThreadGoal(ctx, threadID); updated == nil || updated.Status != state.ThreadGoalActive {
		t.Fatalf("activity did not reset the empty streak: %#v", updated)
	}
}

// TestGoalEmptyStreakResetsOnGoalChange verifies a replacement goal starts a
// fresh empty-continuation streak.
func TestGoalEmptyStreakResetsOnGoalChange(t *testing.T) {
	router, stateRuntime, threadID := newGoalToolTestRouter(t)
	ctx := context.Background()
	goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "first", state.ThreadGoalActive, nil)
	if err != nil || goal == nil {
		t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
	}
	for index := 0; index < goalEmptyResponseThreshold-1; index++ {
		turnID := fmt.Sprintf("first-%d", index)
		startAutomaticGoalTurn(router, threadID, turnID, goal.GoalID)
		router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, emptyGoalFinalResult())
		router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
	}
	replacement, err := stateRuntime.UpdateThreadGoal(ctx, threadID, state.GoalUpdate{Status: ptrThreadGoalStatus(state.ThreadGoalComplete)})
	if err != nil || replacement == nil {
		t.Fatalf("complete first goal = %#v, %v", replacement, err)
	}
	second, err := stateRuntime.InsertThreadGoal(ctx, threadID, "second", state.ThreadGoalActive, nil)
	if err != nil || second == nil {
		t.Fatalf("InsertThreadGoal(second) = %#v, %v", second, err)
	}
	for index := 0; index < goalEmptyResponseThreshold-1; index++ {
		turnID := fmt.Sprintf("second-%d", index)
		startAutomaticGoalTurn(router, threadID, turnID, second.GoalID)
		router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, emptyGoalFinalResult())
		router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
	}
	if updated, _ := stateRuntime.GetThreadGoal(ctx, threadID); updated == nil || updated.Status != state.ThreadGoalActive {
		t.Fatalf("goal change did not reset the empty streak: %#v", updated)
	}
}

func ptrThreadGoalStatus(status state.ThreadGoalStatus) *state.ThreadGoalStatus {
	value := status
	return &value
}

// Rust #51249 (989c01a41a5b594a347883e60c4e01aaa59aa10f,
// ext/goal/src/accounting.rs GoalAccountingState::on_item_completed): only a
// declared final answer (Some(FinalAnswer)) or an absent phase (None) may be
// recorded as an empty final answer. An empty partial answer is still
// in-progress output, so it must not consume the goal's empty-continuation
// budget. Mirrors the Rust test empty_partial_answer_is_not_an_empty_final
// (ext/goal/tests/accounting.rs).
func TestGoalEmptyPartialAnswersDoNotCountAsEmptyFinalLikeRust(t *testing.T) {
	router, stateRuntime, threadID := newGoalToolTestRouter(t)
	ctx := context.Background()
	goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "objective", state.ThreadGoalActive, nil)
	if err != nil || goal == nil {
		t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
	}

	// Three consecutive automatic continuations whose only agent message is an
	// empty partial answer must leave the goal active ...
	for index := 0; index < goalEmptyResponseThreshold; index++ {
		turnID := fmt.Sprintf("partial-%d", index)
		startAutomaticGoalTurn(router, threadID, turnID, goal.GoalID)
		router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, &turn.AgentLoopResult{
			Response: &model.AgentResponse{Items: []model.AgentItem{{
				Type: "message",
				Data: map[string]any{"phase": string(MessagePhasePartialAnswer)},
			}}},
		})
		router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
	}
	updated, err := stateRuntime.GetThreadGoal(ctx, threadID)
	if err != nil || updated == nil {
		t.Fatalf("goal after empty partial answers = %#v, %v", updated, err)
	}
	if updated.Status != state.ThreadGoalActive {
		t.Fatalf("goal status after empty partial answers = %q, want %q", updated.Status, state.ThreadGoalActive)
	}

	// ... while the same three turns carrying a terminal (phase-less) agent
	// message still block it, so the gate is the phase and not the loop.
	for index := 0; index < goalEmptyResponseThreshold; index++ {
		turnID := fmt.Sprintf("final-%d", index)
		startAutomaticGoalTurn(router, threadID, turnID, goal.GoalID)
		router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, emptyGoalFinalResult())
		router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
	}
	updated, err = stateRuntime.GetThreadGoal(ctx, threadID)
	if err != nil || updated == nil {
		t.Fatalf("goal after empty final answers = %#v, %v", updated, err)
	}
	if updated.Status != state.ThreadGoalBlocked {
		t.Fatalf("goal status after empty final answers = %q, want %q", updated.Status, state.ThreadGoalBlocked)
	}
}

// Real Responses streams discard empty assistant messages at the parser layer
// while retaining empty or encrypted-only reasoning items. Such a turn has
// Items but no Message and no activity; it must still count toward the
// no-progress breaker instead of silently resetting the streak.
func TestGoalEmptyResponsesWithoutModelOutputBlockLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result *turn.AgentLoopResult
	}{
		{name: "nil response", result: &turn.AgentLoopResult{}},
		{name: "empty reasoning", result: &turn.AgentLoopResult{Response: &model.AgentResponse{Items: []model.AgentItem{{Type: "reasoning"}}}}},
		{name: "encrypted-only reasoning", result: &turn.AgentLoopResult{Response: &model.AgentResponse{Items: []model.AgentItem{{Type: "reasoning", Data: map[string]any{"encryptedContent": "opaque", "encrypted_content": "opaque"}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, stateRuntime, threadID := newGoalToolTestRouter(t)
			ctx := context.Background()
			goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "objective", state.ThreadGoalActive, nil)
			if err != nil || goal == nil {
				t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
			}
			for index := 0; index < goalEmptyResponseThreshold; index++ {
				turnID := fmt.Sprintf("no-output-%s-%d", tc.name, index)
				startAutomaticGoalTurn(router, threadID, turnID, goal.GoalID)
				router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, tc.result)
				router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
			}
			updated, err := stateRuntime.GetThreadGoal(ctx, threadID)
			if err != nil || updated == nil {
				t.Fatalf("goal after no-output continuations = %#v, %v", updated, err)
			}
			if updated.Status != state.ThreadGoalBlocked {
				t.Fatalf("goal status = %q, want %q", updated.Status, state.ThreadGoalBlocked)
			}
		})
	}
}

func TestGoalReasoningActivityUsesOnlyNonEmptySummaryLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name   string
		item   model.AgentItem
		active bool
	}{
		{
			name:   "string summary",
			item:   model.AgentItem{Type: "reasoning", Data: map[string]any{"summary": "checking tests"}},
			active: true,
		},
		{
			name:   "string slice summary from parser",
			item:   model.AgentItem{Type: "reasoning", Data: map[string]any{"summary": []string{"checking tests"}}},
			active: true,
		},
		{
			name:   "summary object",
			item:   model.AgentItem{Type: "reasoning", Data: map[string]any{"summary": []any{map[string]any{"type": "summary_text", "text": "checking tests"}}}},
			active: true,
		},
		{
			name:   "blank summary and raw content",
			item:   model.AgentItem{Type: "reasoning", Text: "raw chain of thought", Data: map[string]any{"summary": []string{" "}, "content": []string{"raw chain of thought"}}},
			active: false,
		},
		{
			name:   "raw content only is not activity",
			item:   model.AgentItem{Type: "reasoning", Text: "raw chain of thought", Data: map[string]any{"reasoningContent": []string{"raw chain of thought"}, "content": []string{"raw chain of thought"}}},
			active: false,
		},
		{
			name:   "encrypted only is not activity",
			item:   model.AgentItem{Type: "reasoning", Data: map[string]any{"encryptedContent": "opaque", "encrypted_content": "opaque"}},
			active: false,
		},
		{
			name:   "legacy text only remains compatible",
			item:   model.AgentItem{Type: "reasoning", Text: "legacy summary"},
			active: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := stateGoalTurnSnapshot{}
			got := goalItemActivity(&snapshot, &tc.item)
			if got != tc.active || snapshot.HasActivity != tc.active {
				t.Fatalf("goalItemActivity() = %v, HasActivity = %v, want active %v", got, snapshot.HasActivity, tc.active)
			}
		})
	}
}

func TestGoalPreemptedDrainedResponsesCountByTheirActualOutput(t *testing.T) {
	for _, tc := range []struct {
		name      string
		response  *model.AgentResponse
		wantBlock bool
	}{
		{
			name:      "empty final message",
			response:  &model.AgentResponse{Preempted: true, Drained: true, Items: []model.AgentItem{{Type: "message", Text: " "}}},
			wantBlock: true,
		},
		{
			name:      "encrypted reasoning only",
			response:  &model.AgentResponse{Preempted: true, Drained: true, Items: []model.AgentItem{{Type: "reasoning", Data: map[string]any{"encrypted_content": "opaque"}}}},
			wantBlock: true,
		},
		{
			name:      "raw reasoning only",
			response:  &model.AgentResponse{Preempted: true, Drained: true, Items: []model.AgentItem{{Type: "reasoning", Text: "raw", Data: map[string]any{"content": []string{"raw"}}}}},
			wantBlock: true,
		},
		{
			name:      "non-empty message resets streak",
			response:  &model.AgentResponse{Preempted: true, Drained: true, Items: []model.AgentItem{{Type: "message", Text: "progress"}}},
			wantBlock: false,
		},
		{
			name:      "non-empty reasoning summary resets streak",
			response:  &model.AgentResponse{Preempted: true, Drained: true, Items: []model.AgentItem{{Type: "reasoning", Data: map[string]any{"summary": []string{"progress"}}}}},
			wantBlock: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, stateRuntime, threadID := newGoalToolTestRouter(t)
			ctx := context.Background()
			goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "objective", state.ThreadGoalActive, nil)
			if err != nil || goal == nil {
				t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
			}
			for index := 0; index < goalEmptyResponseThreshold; index++ {
				turnID := fmt.Sprintf("drained-%s-%d", tc.name, index)
				startAutomaticGoalTurn(router, threadID, turnID, goal.GoalID)
				router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, &turn.AgentLoopResult{Response: tc.response})
				router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
			}
			updated, err := stateRuntime.GetThreadGoal(ctx, threadID)
			if err != nil || updated == nil {
				t.Fatalf("goal after drained responses = %#v, %v", updated, err)
			}
			if tc.wantBlock && updated.Status != state.ThreadGoalBlocked {
				t.Fatalf("goal status = %q, want %q", updated.Status, state.ThreadGoalBlocked)
			}
			if !tc.wantBlock && updated.Status != state.ThreadGoalActive {
				t.Fatalf("goal status = %q, want %q", updated.Status, state.ThreadGoalActive)
			}
		})
	}
}

func TestGoalSteerActivityClassifiesOnlyRealUserMessagesLikeRust(t *testing.T) {
	realText := map[string]any{
		"type": "message", "role": "user",
		"content": []map[string]any{{"type": "input_text", "text": "please inspect the failing test"}},
	}
	realImage := map[string]any{
		"type": "message", "role": "user",
		"content": []map[string]any{{"type": "input_image", "image_url": "data:image/png;base64,AAAA"}},
	}
	realAudio := map[string]any{
		"type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_audio", "audio_url": "data:audio/wav;base64,AAAA"}},
	}
	contextualWithRealText := map[string]any{
		"type": "message", "role": "user",
		"content": []map[string]any{
			{"type": "input_text", "text": "<environment_context>generated</environment_context>"},
			{"type": "input_text", "text": "real text"},
		},
	}
	for _, tc := range []struct {
		name   string
		items  []any
		active bool
	}{
		{name: "real user text", items: []any{realText}, active: true},
		{name: "image-only user message", items: []any{realImage}, active: true},
		{name: "audio-only user message", items: []any{realAudio}, active: true},
		{name: "string content", items: []any{map[string]any{"type": "message", "role": "user", "content": "continue"}}, active: true},
		{name: "developer message", items: []any{map[string]any{"type": "message", "role": "developer", "content": []map[string]any{{"type": "input_text", "text": "rules"}}}}, active: false},
		{name: "agent mail", items: []any{map[string]any{"type": "agent_message", "author": "/root/worker", "content": []any{map[string]any{"type": "input_text", "text": "mail"}}}}, active: false},
		{name: "function call output", items: []any{map[string]any{"type": "function_call_output", "name": "context", "output": "value"}}, active: false},
		{name: "empty user message", items: []any{map[string]any{"type": "message", "role": "user"}}, active: false},
		{name: "empty text block", items: []any{map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": " "}}}}, active: false},
		{name: "user shell command", items: []any{map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<user_shell_command>ls</user_shell_command>"}}}}, active: false},
		{name: "environment context", items: []any{map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<environment_context>cwd</environment_context>"}}}}, active: false},
		{name: "untrusted additional context tag", items: []any{map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<external_ticket>hello</external_ticket>"}}}}, active: false},
		{name: "goal context", items: []any{map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<goal_context>goal</goal_context>"}}}}, active: false},
		{name: "codex internal context", items: []any{map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<codex_internal_context source=\"goal\">goal</codex_internal_context>"}}}}, active: false},
		{name: "additional context wrapper", items: []any{map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<additional_context>ctx:\nvalue</additional_context>"}}}}, active: false},
		{name: "compaction summary", items: []any{map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": compact.SummaryPrefix + "\nsummary"}}}}, active: false},
		{name: "context mixed with real text is ignored", items: []any{contextualWithRealText}, active: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := goalSteerItemsHaveActivity(tc.items); got != tc.active {
				t.Fatalf("goalSteerItemsHaveActivity() = %v, want %v", got, tc.active)
			}
		})
	}
}

func TestGoalEmptyStreakUsesSteerActivityAndIgnoresContextualSteer(t *testing.T) {
	router, stateRuntime, threadID := newGoalToolTestRouter(t)
	ctx := context.Background()
	goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "objective", state.ThreadGoalActive, nil)
	if err != nil || goal == nil {
		t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
	}
	run := func(turnID string, result *turn.AgentLoopResult) {
		t.Helper()
		startAutomaticGoalTurn(router, threadID, turnID, goal.GoalID)
		router.recordGoalResultItems(threadID, turnID, &turn.TurnStartParams{ThreadID: threadID}, result)
		router.finishStateThreadGoalTurn(threadID, turnID, time.Now().UTC(), 0, nil)
	}
	empty := &turn.AgentLoopResult{Response: &model.AgentResponse{Items: []model.AgentItem{{Type: "reasoning", Data: map[string]any{"encrypted_content": "opaque"}}}}}
	run("empty-a", empty)
	run("empty-b", empty)
	realSteer := &turn.AgentLoopResult{
		Response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message"}}},
		SteerInputItems: []any{map[string]any{
			"type": "message", "role": "user",
			"content": []map[string]any{{"type": "input_text", "text": "focus on the breaker"}},
		}},
	}
	run("real-steer", realSteer)
	run("empty-c", empty)
	run("empty-d", empty)
	if updated, _ := stateRuntime.GetThreadGoal(ctx, threadID); updated == nil || updated.Status != state.ThreadGoalActive {
		t.Fatalf("real steer did not reset the empty streak: %#v", updated)
	}

	contextual := &turn.AgentLoopResult{
		Response: &model.AgentResponse{Items: []model.AgentItem{{Type: "message"}}},
		SteerInputItems: []any{map[string]any{
			"type": "message", "role": "user",
			"content": []map[string]any{{"type": "input_text", "text": "<user_shell_command>ls</user_shell_command>"}},
		}},
	}
	for index := 0; index < goalEmptyResponseThreshold; index++ {
		run(fmt.Sprintf("contextual-%d", index), contextual)
	}
	if updated, _ := stateRuntime.GetThreadGoal(ctx, threadID); updated == nil || updated.Status != state.ThreadGoalBlocked {
		t.Fatalf("contextual steer kept the goal active: %#v", updated)
	}
}

// A steer accepted in the finish window is taken as pending input and seeds
// the follow-up sampling attempt rather than being drained by AgentLoop. It
// must still reach the merged result's SteerInputItems so goal accounting sees
// the real user activity.
type emptyFinishSteerAgent struct {
	mu       sync.Mutex
	requests []string
}

func (a *emptyFinishSteerAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	payload := ""
	if request != nil {
		data, err := json.Marshal(request.InputItems)
		if err == nil {
			payload = string(data)
		}
	}
	a.mu.Lock()
	a.requests = append(a.requests, payload)
	a.mu.Unlock()
	return &model.AgentResponse{
		ResponseID: fmt.Sprintf("finish-empty-%d", len(a.requests)),
		Items:      []model.AgentItem{{Type: "message"}},
	}, nil
}

func (a *emptyFinishSteerAgent) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.requests)
}

// A steer accepted in the finish window is taken as pending input and seeds
// the follow-up sampling attempt rather than being drained by AgentLoop. It
// must still be treated as real user activity by the goal breaker even though
// both model responses are empty.
func TestTurnFinishPendingSteerReachesMergedSteerInputItems(t *testing.T) {
	router, stateRuntime, threadID := newGoalToolTestRouter(t)
	ctx := context.Background()
	goal, err := stateRuntime.InsertThreadGoal(ctx, threadID, "objective", state.ThreadGoalActive, nil)
	if err != nil || goal == nil {
		t.Fatalf("InsertThreadGoal() = %#v, %v", goal, err)
	}
	agent := &emptyFinishSteerAgent{}
	router.services.ThreadStatus = NewThreadStatusManager()
	router.services.Turns = turn.NewTurnService()
	router.services.Agent = agent
	router.services.SteerMailbox = turn.NewSteerMailbox()
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)

	var hookOnce sync.Once
	var hookSteered bool
	router.turnFinishHook = func(hookThreadID, hookTurnID string) {
		hookOnce.Do(func() {
			// The started turn is an automatic goal continuation. Marking it in
			// the finish hook happens before runTurnRuntime evaluates the
			// pending input and finalizes goal accounting.
			router.markGoalContinuation(hookThreadID, hookTurnID)
			response := router.Handle(requestWithParams(t, IntID(3), MethodTurnSteer, turn.TurnSteerParams{
				ThreadID:       hookThreadID,
				ExpectedTurnID: hookTurnID,
				Prompt:         "steer-now",
			}))
			if response.Error != nil {
				t.Errorf("turn/steer during finish window failed: %+v", response.Error)
			} else {
				hookSteered = true
			}
		})
	}

	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)
	if !hookSteered {
		t.Fatal("finish hook did not accept the steer")
	}
	if got := agent.count(); got != 2 {
		t.Fatalf("sampling attempts = %d, want 2 after the finish-window steer", got)
	}
	router.goalAccountingMu.Lock()
	emptyState := router.emptyResponseTurns[threadID]
	_, stillAccounting := router.goalAccountingTurns[stateGoalTurnKey(threadID, turnID)]
	router.goalAccountingMu.Unlock()
	if stillAccounting {
		t.Fatal("goal turn snapshot was not finalized after the finish-window steer")
	}
	if emptyState.Turns != 0 {
		t.Fatalf("empty continuation streak = %d, want 0 because the finish-window steer is user activity", emptyState.Turns)
	}
	updated, err := stateRuntime.GetThreadGoal(ctx, threadID)
	if err != nil || updated == nil || updated.Status != state.ThreadGoalActive {
		t.Fatalf("goal after finish-window steer = %#v, %v", updated, err)
	}
}
