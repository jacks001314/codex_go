package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	"codex_go/session"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/tool"
	"codex_go/turn"
)

type goalToolResponse struct {
	Goal                   *Goal   `json:"goal"`
	RemainingTokens        *int64  `json:"remainingTokens"`
	CompletionBudgetReport *string `json:"completionBudgetReport"`
}

func (r *RuntimeRouter) goalToolExecutorsForTurn(cfg *config.Config, threadID, turnID string) []tool.Executor {
	return r.goalToolExecutorsForTurnWithExposure(cfg, threadID, turnID, tool.ExposureModelVisible)
}

// goalToolExecutorsForTurnWithExposure registers the goal namespace with the
// exposure selected by features.defer_goal_tools (Rust #65757).
func (r *RuntimeRouter) goalToolExecutorsForTurnWithExposure(cfg *config.Config, threadID, turnID string, exposure tool.Exposure) []tool.Executor {
	if r == nil || cfg == nil || !features.Enabled(cfg.FeatureSettings(), "goals") {
		return nil
	}
	if r.services.StateRuntime == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return nil
	}
	// Rust #44862: goal tools remain visible on ephemeral threads (unless the
	// thread is a sub-agent review), but executing them requires persistent
	// thread state.
	record, ephemeral := r.ephemeralThreadRecord(session.ThreadID(threadID), false)
	if !ephemeral {
		persisted, err := r.threadRecord(session.ThreadID(threadID), true, false)
		if err != nil || persisted == nil {
			return nil
		}
		record = persisted
	}
	if strings.EqualFold(strings.TrimSpace(record.Metadata.ThreadSource), string(ThreadSourceKindSubAgentReview)) {
		return nil
	}
	executionAllowed := !ephemeral

	var maxGoalTokenBudget *int64
	if goals, goalsErr := cfg.GoalsConfig(); goalsErr == nil && goals != nil {
		maxGoalTokenBudget = cloneInt64PtrAppserver(goals.MaxGoalTokenBudget)
	}
	rejectEphemeral := func() (*tool.Output, error) {
		return nil, tool.RespondToModel("Goal tools require a persistent thread.")
	}
	specs := tool.GoalToolSpecs(exposure)
	return []tool.Executor{
		tool.NewExecutorFunc(specs[0], func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
			if !executionAllowed {
				return rejectEphemeral()
			}
			return r.executeGoalToolGet(ctx, invocation, threadID)
		}),
		tool.NewExecutorFunc(specs[1], func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
			if !executionAllowed {
				return rejectEphemeral()
			}
			return r.executeGoalToolCreate(ctx, invocation, threadID, turnID, maxGoalTokenBudget)
		}),
		tool.NewExecutorFunc(specs[2], func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
			if !executionAllowed {
				return rejectEphemeral()
			}
			return r.executeGoalToolUpdate(ctx, invocation, threadID, turnID)
		}),
	}
}

func (r *RuntimeRouter) executeGoalToolGet(ctx context.Context, invocation *tool.Invocation, threadID string) (*tool.Output, error) {
	goal, err := r.services.StateRuntime.GetThreadGoal(ctx, threadID)
	if err != nil {
		return nil, tool.RespondToModel("failed to read goal: " + err.Error())
	}
	return goalToolOutput(goalToolResponseForState(goal, false)), nil
}

func (r *RuntimeRouter) executeGoalToolCreate(ctx context.Context, invocation *tool.Invocation, threadID, turnID string, maxGoalTokenBudget *int64) (*tool.Output, error) {
	var args struct {
		Objective   string `json:"objective"`
		TokenBudget *int64 `json:"token_budget"`
	}
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, tool.RespondToModel(err.Error())
	}
	objective := strings.TrimSpace(args.Objective)
	if objective == "" {
		return nil, tool.RespondToModel("goal objective must be non-empty")
	}
	if len([]rune(objective)) > 4000 {
		return nil, tool.RespondToModel("goal objective must be at most 4000 characters")
	}
	tokenBudget := args.TokenBudget
	if tokenBudget == nil {
		tokenBudget = cloneInt64PtrAppserver(maxGoalTokenBudget)
	}
	if err := validateGoalBudgetAgainstMax(tokenBudget, maxGoalTokenBudget); err != nil {
		return nil, tool.RespondToModel(err.Error())
	}
	goal, err := r.services.StateRuntime.InsertThreadGoal(ctx, threadID, objective, state.ThreadGoalActive, tokenBudget)
	if err != nil {
		return nil, tool.RespondToModel("failed to create goal: " + err.Error())
	}
	if goal == nil {
		return nil, tool.RespondToModel("cannot create a new goal because this thread has an unfinished goal; complete the existing goal first")
	}
	if _, err := r.services.StateRuntime.SetThreadPreviewIfEmpty(ctx, threadID, goal.Objective); err != nil {
		slog.Warn("failed to set empty thread preview from goal objective", "thread_id", threadID, "error", err)
	}
	r.resetGoalEmptyResponses(threadID)
	r.markStateThreadGoalTurnActiveNow(threadID, turnID, goal.GoalID, goal.Status)
	// Rust #41562: the creating turn owns the continuation lineage until an
	// external edit, clear or injected context makes attribution ambiguous.
	r.setGoalTurnLineage(threadID, r.activeTurnRootTurnID(threadID, turnID), turnID)
	r.emitStateThreadGoalUpdate(goal, turnID, "", telemetry.GoalEventKindCreated)
	effort := ""
	if invocation != nil && invocation.StepAttribution != nil {
		// Rust #63281 reads the invoking step's metadata, which can differ from
		// the thread's current selection.
		effort = strings.TrimSpace(invocation.StepAttribution.ReasoningEffort)
	}
	r.recordGoalCreatedMetric(effort)
	r.recordGoalStatusTransitionForStateGoal(nil, goal)
	return goalToolOutput(goalToolResponseForState(goal, false)), nil
}

func (r *RuntimeRouter) executeGoalToolUpdate(ctx context.Context, invocation *tool.Invocation, threadID, turnID string) (*tool.Output, error) {
	var args struct {
		Status string `json:"status"`
	}
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, tool.RespondToModel(err.Error())
	}
	status := state.ThreadGoalStatus(strings.TrimSpace(args.Status))
	var mode state.GoalAccountingMode
	switch status {
	case state.ThreadGoalComplete:
		mode = state.GoalAccountingActiveOrComplete
	case state.ThreadGoalBlocked, state.ThreadGoalPaused:
		mode = state.GoalAccountingActiveOrStopped
	default:
		return nil, tool.RespondToModel("update_goal can only mark the existing goal complete, blocked, or paused at the user's explicit request; resume, budget-limited, and usage-limited status changes are controlled by the user or system")
	}

	r.accountStateThreadGoalProgress(threadID, turnID, time.Now().UTC(), mode)
	expectedGoalID := r.stateThreadGoalTurnExpectedID(threadID, turnID)
	var previousStatus *state.ThreadGoalStatus
	if current, getErr := r.services.StateRuntime.GetThreadGoal(ctx, threadID); getErr == nil && current != nil {
		previousStatus = goalStatusPointer(current.Status)
	}
	goal, err := r.services.StateRuntime.UpdateThreadGoal(ctx, threadID, state.GoalUpdate{
		Status:         &status,
		ExpectedGoalID: expectedGoalID,
	})
	if err != nil {
		return nil, tool.RespondToModel("failed to update goal: " + err.Error())
	}
	if goal == nil {
		return nil, tool.RespondToModel("cannot update goal because this thread has no goal")
	}
	if status == state.ThreadGoalComplete {
		r.setStateThreadGoalTurnFinishMode(threadID, turnID, state.GoalAccountingActiveOrComplete)
	} else {
		r.clearStateThreadGoalTurnSnapshot(threadID, turnID)
	}
	r.resetGoalEmptyResponses(threadID)
	r.emitStateThreadGoalUpdate(goal, turnID, "", telemetry.GoalEventKindStatusChanged)
	r.recordGoalStatusTransitionForStateGoal(previousStatus, goal)
	return goalToolOutput(goalToolResponseForState(goal, status == state.ThreadGoalComplete)), nil
}

func goalToolResponseForState(goal *state.ThreadGoal, includeCompletionReport bool) goalToolResponse {
	apiGoal := apiGoalFromState(goal)
	response := goalToolResponse{Goal: apiGoal}
	if apiGoal != nil && apiGoal.TokenBudget != nil {
		remaining := *apiGoal.TokenBudget - apiGoal.TokensUsed
		if remaining < 0 {
			remaining = 0
		}
		response.RemainingTokens = &remaining
	}
	if includeCompletionReport && apiGoal != nil && apiGoal.Status == GoalComplete {
		if apiGoal.TokenBudget != nil || apiGoal.TimeUsedSeconds > 0 {
			report := "Goal achieved. Report final usage from this tool result's structured goal fields. If `goal.tokenBudget` is present, include token usage from `goal.tokensUsed` and `goal.tokenBudget`. If `goal.timeUsedSeconds` is greater than 0, summarize elapsed time in a concise, human-friendly form appropriate to the response language."
			response.CompletionBudgetReport = &report
		}
	}
	return response
}

func goalToolOutput(value any) *tool.Output {
	return &tool.Output{
		Success: true,
		// The Responses API requires function_call_output.output to be a
		// string or a list of output content parts. Structured tool results
		// (like the goal snapshot) must therefore be serialized to text for
		// the wire; the structured value stays in Data for internal consumers.
		Body: goalToolOutputBodyText(value),
		Data: map[string]any{"output": value},
	}
}

func goalToolOutputBodyText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(data)
}

func (r *RuntimeRouter) accountGoalToolProgressForCompletion(threadID, turnID string, execution *turn.ToolExecutionResult) {
	if r == nil || execution == nil || execution.Invocation == nil || execution.Output == nil {
		return
	}
	if execution.Invocation.ToolName.Namespace == "" && execution.Invocation.ToolName.Name == tool.GoalUpdateToolName {
		return
	}
	r.recordGoalToolOutcome(threadID, turnID, execution)
	r.accountStateThreadGoalProgress(threadID, turnID, execution.FinishedAt, state.GoalAccountingActiveOnly)
}

// recordGoalToolOutcome mirrors Rust goal-accounting #41454: it marks the active
// goal's turn as having a successful tool (completing any tool with success
// resets the execution-failure streak) or a handler-executed `exec` failure
// (default-namespace `exec` whose handler ran and failed). Everything else
// (blocked, aborted, non-exec failures) is ignored. The per-thread consecutive
// failure counter is only consumed at turn stop (finishStateThreadGoalTurn).
func (r *RuntimeRouter) recordGoalToolOutcome(threadID, turnID string, execution *turn.ToolExecutionResult) {
	if r == nil || execution == nil || execution.Invocation == nil || execution.Output == nil {
		return
	}
	key := stateGoalTurnKey(threadID, turnID)
	r.goalAccountingMu.Lock()
	defer r.goalAccountingMu.Unlock()
	snapshot, ok := r.goalAccountingTurns[key]
	if !ok || strings.TrimSpace(snapshot.GoalID) == "" {
		return
	}
	// Any tool execution is turn activity for empty-continuation accounting
	// (Rust #44320 record_item); it also resets the empty streak.
	snapshot.HasActivity = true
	if execution.Output.Success {
		snapshot.SuccessfulTool = true
	}
	if execution.HandlerExecuted && !execution.Output.Success &&
		execution.Invocation.ToolName.Namespace == "" &&
		execution.Invocation.ToolName.Name == tool.CodeModeExecToolName {
		snapshot.FailedExecution = true
	}
	r.goalAccountingTurns[key] = snapshot
	if state, ok := r.emptyResponseTurns[strings.TrimSpace(threadID)]; ok {
		state.Turns = 0
		r.emptyResponseTurns[strings.TrimSpace(threadID)] = state
	}
}

// goalToolsDeferredForTurn mirrors Rust #65757's extension exposure decision:
// goal tools are deferred only when the feature is on, the model supports
// native tool_search, the tool policy still allows tool_search, and a client
// dynamic tool does not shadow it.
func goalToolsDeferredForTurn(cfg *config.Config, modelInfo *model.ModelInfo, params *turn.TurnStartParams, allowedTools *[]string) bool {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "defer_goal_tools") {
		return false
	}
	if modelInfo == nil || !modelInfo.SupportsSearchTool {
		return false
	}
	if allowedTools != nil && !allowedToolsAllowToolSearch(*allowedTools) {
		return false
	}
	if params != nil {
		for _, dynamic := range params.DynamicTools {
			switch {
			case dynamic.Namespace != nil:
				if strings.TrimSpace(dynamic.Namespace.Name) == tool.ToolSearchName {
					return false
				}
			case dynamic.Function != nil:
				if strings.TrimSpace(dynamic.Function.Name) == tool.ToolSearchName {
					return false
				}
			default:
				if strings.TrimSpace(dynamic.Name) == tool.ToolSearchName {
					return false
				}
			}
		}
	}
	return true
}

// allowedToolsAllowToolSearch reports whether a thread allowlist keeps the
// built-in tool_search tool that makes a deferred goal namespace reachable.
func allowedToolsAllowToolSearch(allowed []string) bool {
	for _, name := range allowed {
		switch strings.TrimSpace(name) {
		case tool.ToolSearchName, "functions." + tool.ToolSearchName:
			return true
		}
	}
	return false
}
