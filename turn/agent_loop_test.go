package turn

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"codex_go/model"
	"codex_go/tool"
	"codex_go/utils"
)

// Rust #48812 tags only the sampling request that consumes the prepared warmup
// response; later tool-follow-up requests in the same turn are not tagged.
func TestAgentLoopTagsOnlyFirstRequestAfterPrewarmLikeRust(t *testing.T) {
	agent := &fakeLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})
	if _, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:                      "run echo",
		Model:                       "gpt-test",
		PreviousResponseID:          "prewarm-response",
		PreviousResponseFromPrewarm: true,
	}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(agent.requests))
	}
	if !agent.requests[0].PreviousResponseFromPrewarm {
		t.Fatalf("first request did not carry after_prewarm")
	}
	if agent.requests[1].PreviousResponseFromPrewarm {
		t.Fatalf("tool follow-up request carried after_prewarm")
	}
}

func TestAgentLoopCapturesSamplingCheckpointBeforeRequest(t *testing.T) {
	sequence := uint64(3)
	agent := &checkpointLoopAgent{sequence: &sequence}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent})
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "finish",
		Model:  "gpt-test",
		SamplingCheckpoint: func() (uint64, bool) {
			return *agent.sequence, true
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if *agent.sequence != 7 {
		t.Fatalf("sequence after request = %d, want 7", *agent.sequence)
	}
	if result.SampledThroughSequence == nil || *result.SampledThroughSequence != 3 {
		t.Fatalf("result checkpoint = %#v, want 3", result.SampledThroughSequence)
	}
	if result.Response == nil || result.Response.SampledThroughSequence == nil || *result.Response.SampledThroughSequence != 3 {
		t.Fatalf("response checkpoint = %#v, want 3", result.Response)
	}
}

func TestAgentLoopRunsToolsAndContinuesSampling(t *testing.T) {
	agent := &fakeLoopAgent{}
	executedToolCalls := NewExecutedToolCallRecorder()
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:             agent,
		Dispatcher:        NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry), ExecutedToolCalls: executedToolCalls}),
		ExecutedToolCalls: executedToolCalls,
		MaxTurns:          3,
	})

	var commentary []string
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:             "run echo",
		Instructions:       "custom base instructions",
		Model:              "gpt-test",
		Originator:         "codex_app_server",
		Store:              true,
		PreviousResponseID: "resp-prev",
		ServiceTier:        "priority",
		PromptCacheKey:     "cache-key",
		PromptCacheTTL:     "12h",
		ClientMetadata:     map[string]string{"thread_id": "thread-1"},
		OutputSchema:       map[string]any{"type": "object"},
		OnAssistantMessage: func(response *model.AgentResponse, iteration int, hasToolCalls bool) {
			messages := ResponseAssistantMessages(response)
			text := ""
			if len(messages) > 0 {
				text = messages[0].Text
			}
			commentary = append(commentary, text+":"+strconv.Itoa(iteration)+":"+strconv.FormatBool(hasToolCalls))
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Response.Message != "done" || result.Iterations != 2 || len(result.ToolExecutions) != 1 {
		t.Fatalf("result = %#v", result)
	}
	if len(commentary) != 2 || commentary[0] != "I will run the echo command.:0:true" || commentary[1] != "done:1:false" {
		t.Fatalf("assistant callbacks = %#v", commentary)
	}
	if result.Usage.InputTokens != 11 || result.Usage.CachedInputTokens != 1 || result.Usage.OutputTokens != 7 || result.Usage.ReasoningOutputTokens != 2 || result.Usage.TotalTokens != 18 {
		t.Fatalf("usage = %#v", result.Usage)
	}
	if result.TimingProfile == nil || result.TimingProfile.SamplingRequestCount != 2 {
		t.Fatalf("timing profile = %#v", result.TimingProfile)
	}
	if len(agent.requests) != 2 || len(agent.requests[1].InputItems) != 4 {
		t.Fatalf("agent requests = %#v", agent.requests)
	}
	if !agent.requests[0].Store || agent.requests[0].Originator != "codex_app_server" || agent.requests[0].PreviousResponseID != "resp-prev" || agent.requests[0].ServiceTier != "priority" || agent.requests[0].PromptCacheKey != "cache-key" || agent.requests[0].PromptCacheTTL != "12h" || agent.requests[0].ClientMetadata["thread_id"] != "thread-1" {
		t.Fatalf("request controls = %#v", agent.requests[0])
	}
	if agent.requests[1].PreviousResponseID != "resp-tool" {
		t.Fatalf("second request previous response id = %q", agent.requests[1].PreviousResponseID)
	}
	if agent.requests[0].Instructions != "custom base instructions" || agent.requests[1].Instructions != "custom base instructions" {
		t.Fatalf("instructions = %q/%q", agent.requests[0].Instructions, agent.requests[1].Instructions)
	}
	if schema, ok := agent.requests[0].OutputSchema.(map[string]any); !ok || schema["type"] != "object" {
		t.Fatalf("output schema = %#v", agent.requests[0].OutputSchema)
	}
	commentaryItem, ok := agent.requests[1].InputItems[1].(*model.AgentItem)
	if !ok || commentaryItem.Type != "agent_message" || commentaryItem.Text != "I will run the echo command." {
		t.Fatalf("commentary input = %#v", agent.requests[1].InputItems[1])
	}
	call, ok := agent.requests[1].InputItems[2].(*model.AgentItem)
	if !ok || call.Type != "function_call" || call.CallID != "call-1" {
		t.Fatalf("tool call input = %#v", agent.requests[1].InputItems[1])
	}
	if calls := call.ExecutedToolCalls(); len(calls) != 0 {
		t.Fatalf("tool call input carried executed metadata = %#v", calls)
	}
	item, ok := agent.requests[1].InputItems[3].(*ToolResponseItem)
	if !ok || item.Type != "function_call_output" || item.Output.Text() != "tool result" {
		t.Fatalf("tool output input = %#v", agent.requests[1].InputItems[2])
	}
	if calls := item.ExecutedToolCalls(); len(calls) != 1 {
		t.Fatalf("tool output executed metadata = %#v", calls)
	}
}

func TestAgentLoopReturnsPartialResultWhenToolIsCancelled(t *testing.T) {
	agent := &fakeLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return nil, context.Canceled
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})

	result, err := loop.Run(context.Background(), &AgentLoopRequest{Prompt: "run echo"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if result == nil || result.Response == nil || result.Response.ResponseID != "resp-tool" {
		t.Fatalf("partial result = %#v, want completed model response", result)
	}
	if result.Usage.InputTokens != 5 || result.Usage.OutputTokens != 3 {
		t.Fatalf("partial usage = %#v, want first response usage", result.Usage)
	}
	if len(result.ToolExecutions) != 1 || result.ToolExecutions[0].Response == nil {
		t.Fatalf("partial tool executions = %#v, want aborted output", result.ToolExecutions)
	}
	if output := result.ToolExecutions[0].Response.Output.Text(); output != "aborted by user" {
		t.Fatalf("aborted output = %q, want aborted by user", output)
	}
}

type completedItemLoopAgent struct{}

func (completedItemLoopAgent) Run(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
	return &model.AgentResponse{Items: []model.AgentItem{
		{ID: "final-item", Type: "agent_message", Text: "done", Data: map[string]any{"phase": "final_answer"}},
		{ID: "reasoning-item", Type: "reasoning", Text: "thinking"},
	}}, nil
}

func TestAgentLoopReportsCompletedResponseItemsLikeRust(t *testing.T) {
	loop := NewAgentLoop(&AgentLoopOptions{Agent: completedItemLoopAgent{}, MaxTurns: 1})
	var completed []string
	if _, err := loop.Run(context.Background(), &AgentLoopRequest{
		Model: "gpt-test",
		OnCompletedResponseItem: func(item model.AgentItem) {
			completed = append(completed, item.ID)
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(completed, ","); got != "final-item,reasoning-item" {
		t.Fatalf("completed items = %q", got)
	}
}

func TestAgentLoopRebuildsToolsForLaterModelStepsLikeRust(t *testing.T) {
	agent := &fakeLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "ok"}, nil
	})); err != nil {
		t.Fatal(err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})
	var rebuiltFor []string
	if _, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run echo",
		Model:  "first-model",
		Tools:  []any{"initial-tools"},
		StepSettings: func() *AgentStepSettings {
			return &AgentStepSettings{Model: "second-model"}
		},
		ToolsForStep: func(modelID string) []any {
			rebuiltFor = append(rebuiltFor, modelID)
			return []any{"rebuilt-" + modelID}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if len(rebuiltFor) == 0 || rebuiltFor[0] != "second-model" {
		t.Fatalf("ToolsForStep models = %#v", rebuiltFor)
	}
	if len(agent.requests) < 2 || len(agent.requests[1].Tools) != 1 || agent.requests[1].Tools[0] != "rebuilt-second-model" {
		t.Fatalf("second-step tools = %#v", agent.requests[len(agent.requests)-1].Tools)
	}
}

// Rust #47458 keeps instruction refresh and tool preparation independent and
// delivers refresh warnings before tools are assembled, so a failed tool
// preparation cannot swallow them. Go's step tool rebuild is an in-memory list
// assembly that cannot fail, and the loop calls the instructions provider first
// on every step; this pins that ordering.
func TestAgentLoopRefreshesInstructionsBeforeStepToolsLikeRust(t *testing.T) {
	agent := &fakeLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "ok"}, nil
	})); err != nil {
		t.Fatal(err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})
	var order []string
	if _, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:       "run echo",
		Model:        "first-model",
		Tools:        []any{"initial-tools"},
		Instructions: "base",
		InstructionsProvider: func() string {
			order = append(order, "instructions")
			return "refreshed"
		},
		ToolsForStep: func(modelID string) []any {
			order = append(order, "tools")
			return []any{"rebuilt"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(order, ","); got != "instructions,instructions,tools" {
		t.Fatalf("preparation order = %q", got)
	}
	if len(agent.requests) < 2 {
		t.Fatalf("agent requests = %d", len(agent.requests))
	}
	if agent.requests[1].Instructions != "refreshed" {
		t.Fatalf("second-step instructions = %q", agent.requests[1].Instructions)
	}
	if len(agent.requests[1].Tools) != 1 || agent.requests[1].Tools[0] != "rebuilt" {
		t.Fatalf("second-step tools = %#v", agent.requests[1].Tools)
	}
}

// TestRuntimeRefreshesMultiAgentCatalogOverridesForStepModelLikeRust mirrors
// Rust #46505 step settings: the Multi-Agent V2 catalog overrides are resolved
// again for every later sampling step's model, so a mid-turn model change
// publishes that model's tool schemas.
func TestRuntimeRefreshesMultiAgentCatalogOverridesForStepModelLikeRust(t *testing.T) {
	agent := &fakeLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "ok"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	var refreshed []string
	runtime := NewRuntime(&RuntimeOptions{
		Agent:    agent,
		Router:   tool.NewRouter(registry),
		MaxTurns: 3,
		MultiAgentOverridesForModel: func(modelID string) {
			refreshed = append(refreshed, modelID)
		},
	})
	if _, err := runtime.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run echo",
		Model:  "first-model",
		StepSettings: func() *AgentStepSettings {
			return &AgentStepSettings{Model: "second-model"}
		},
	}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(refreshed) == 0 || refreshed[0] != "second-model" {
		t.Fatalf("override refresh models = %#v", refreshed)
	}
}

func TestAgentLoopMidTurnCompactionRollsOverLikeRust(t *testing.T) {
	agent := &rollOverLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, MaxTurns: 3})
	compactionCalls := 0
	replacement := []any{map[string]any{
		"type": "message", "role": "user",
		"content": []map[string]any{{"type": "input_text", "text": "compacted context"}},
	}}
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run",
		Model:  "gpt-test",
		SamplingCompaction: func(ctx *SamplingCompactionContext) (*SamplingCompactionResult, error) {
			compactionCalls++
			if ctx == nil || ctx.Response == nil || ctx.Result == nil || !ctx.HasToolCalls {
				t.Fatalf("compaction context = %#v", ctx)
			}
			if got := model.AgentUsageTotalTokens(ctx.Response.Usage); got != 428000 {
				t.Fatalf("active context tokens = %d, want 428000", got)
			}
			return &SamplingCompactionResult{
				Compacted:          true,
				InputItems:         replacement,
				PreviousResponseID: "",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if compactionCalls != 1 {
		t.Fatalf("compaction calls = %d, want 1", compactionCalls)
	}
	if result.Compactions != 1 {
		t.Fatalf("compactions = %d, want 1", result.Compactions)
	}
	if len(result.ToolExecutions) != 0 {
		t.Fatalf("pending tool calls executed after roll-over: %#v", result.ToolExecutions)
	}
	// The pre-compaction response is absorbed by the compaction summary, so
	// the result only carries responses sampled after the roll-over.
	if len(result.Responses) != 1 || result.Response == nil || result.Response.Message != "done" {
		t.Fatalf("responses = %#v", result.ModelResponses())
	}
	if len(agent.requests) != 2 {
		t.Fatalf("agent requests = %d, want 2", len(agent.requests))
	}
	if agent.requests[1].PreviousResponseID != "" {
		t.Fatalf("previous response id after compaction = %q, want empty", agent.requests[1].PreviousResponseID)
	}
	if len(agent.requests[1].InputItems) != 1 {
		t.Fatalf("compacted input items = %#v", agent.requests[1].InputItems)
	}
}

func TestAgentLoopMidTurnCompactionRequiresToolProgressBeforeRepeating(t *testing.T) {
	agent := &toolPerStepLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "ok"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})
	compactionCalls := 0
	replacement := []any{map[string]any{
		"type": "message", "role": "user",
		"content": []map[string]any{{"type": "input_text", "text": "compacted context"}},
	}}
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run",
		Model:  "gpt-test",
		SamplingCompaction: func(*SamplingCompactionContext) (*SamplingCompactionResult, error) {
			compactionCalls++
			return &SamplingCompactionResult{Compacted: true, InputItems: replacement}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if compactionCalls != 1 {
		t.Fatalf("compaction calls = %d, want 1 before post-compaction tool progress", compactionCalls)
	}
	if result.Compactions != 1 || len(result.ToolExecutions) != 1 {
		t.Fatalf("result compactions/tools = %d/%d, want 1/1", result.Compactions, len(result.ToolExecutions))
	}
	if result.Response == nil || result.Response.Message != "done" {
		t.Fatalf("final response = %#v, want done", result.Response)
	}
	if len(agent.requests) != 3 {
		t.Fatalf("agent requests = %d, want compacted retry, tool follow-up, and final", len(agent.requests))
	}
}

func TestAgentLoopMidTurnCompactionSkipsWhenNotNeeded(t *testing.T) {
	agent := &fakeLoopAgent{}
	executedToolCalls := NewExecutedToolCallRecorder()
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:             agent,
		Dispatcher:        NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry), ExecutedToolCalls: executedToolCalls}),
		ExecutedToolCalls: executedToolCalls,
		MaxTurns:          3,
	})
	compactionCalls := 0
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run",
		Model:  "gpt-test",
		SamplingCompaction: func(*SamplingCompactionContext) (*SamplingCompactionResult, error) {
			compactionCalls++
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if compactionCalls != 1 {
		t.Fatalf("compaction calls = %d, want 1", compactionCalls)
	}
	if result.Compactions != 0 || len(result.ToolExecutions) != 1 {
		t.Fatalf("result = %#v", result)
	}
}

func TestAgentLoopMidTurnCompactionErrorSurfaces(t *testing.T) {
	agent := &rollOverLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, MaxTurns: 3})
	_, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run",
		Model:  "gpt-test",
		SamplingCompaction: func(*SamplingCompactionContext) (*SamplingCompactionResult, error) {
			return nil, errors.New("compaction failed")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "compaction failed") {
		t.Fatalf("Run() error = %v, want compaction failure", err)
	}
}

func TestRuntimeGatesExecutedToolCallMetadataLikeRust(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			agent := &fakeLoopAgent{}
			registry := tool.NewRegistry()
			if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
				return &tool.Output{Success: true, Body: "ok"}, nil
			})); err != nil {
				t.Fatalf("register echo: %v", err)
			}
			runtime := NewRuntime(&RuntimeOptions{Agent: agent, Router: tool.NewRouter(registry)})
			if _, err := runtime.Run(context.Background(), &AgentLoopRequest{Prompt: "run", ExecutedToolCallMetadataEnabled: enabled}); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if len(agent.requests) != 2 {
				t.Fatalf("requests = %d", len(agent.requests))
			}
			var output *ToolResponseItem
			for _, input := range agent.requests[1].InputItems {
				if item, ok := input.(*ToolResponseItem); ok {
					output = item
				}
			}
			if output == nil {
				t.Fatalf("tool output missing: %#v", agent.requests[1].InputItems)
			}
			if got := len(output.ExecutedToolCalls()); (got == 1) != enabled {
				t.Fatalf("executed metadata count = %d, enabled = %v", got, enabled)
			}
		})
	}
}

func TestRuntimeAttachesDirectMetadataBeforeFailedSamplingLikeRust(t *testing.T) {
	agent := &failAfterToolLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "ok"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	runtime := NewRuntime(&RuntimeOptions{Agent: agent, Router: tool.NewRouter(registry)})
	_, err := runtime.Run(context.Background(), &AgentLoopRequest{Prompt: "run", ExecutedToolCallMetadataEnabled: true})
	if err == nil || err.Error() != "sampling failed" {
		t.Fatalf("first Run() error = %v", err)
	}

	// Rust #45185 attaches the direct record to the invocation's output before
	// it enters history, so the failed sampling request already carried it.
	if len(agent.requests) != 2 {
		t.Fatalf("requests = %d", len(agent.requests))
	}
	var output any
	for _, item := range model.BoundExecutedToolCallsForPrompt(agent.requests[1].InputItems) {
		if _, _, _, _, isInput := executedToolCallInputInfo(item); isInput {
			continue
		}
		if typeName, _, isOutput := executedToolCallOutputIdentity(item); isOutput && strings.TrimSpace(typeName) != "" {
			output = item
		}
	}
	if output == nil {
		t.Fatalf("tool output missing from the failed sampling request: %#v", agent.requests[1].InputItems)
	}
	object := marshalExecutedToolCallItem(t, output)
	calls := executedToolCallsFromObject(t, object)
	if len(calls) != 1 || calls[0]["name"] != "echo" {
		t.Fatalf("direct metadata = %#v", calls)
	}
}

func TestAgentLoopForwardsStreamEventsBeforeToolStarted(t *testing.T) {
	agent := &streamBeforeToolLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	runtime := NewRuntime(&RuntimeOptions{
		Agent:    agent,
		Router:   tool.NewRouter(registry),
		MaxTurns: 2,
	})

	var events []string
	_, err := runtime.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run echo",
		StreamHandler: func(event *model.ResponsesStreamEvent) {
			if event != nil && event.Kind == model.ResponsesStreamEventOutputText {
				events = append(events, "commentary:"+event.Delta)
			}
		},
		OnToolStarted: func(context.Context, *tool.Invocation, time.Time) {
			events = append(events, "tool-started")
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got, want := strings.Join(events, ","), "commentary:I will run echo.,tool-started"; got != want {
		t.Fatalf("event order = %q, want %q", got, want)
	}
}

func TestAgentLoopRecordsTTFTFromStreamingEvent(t *testing.T) {
	start := time.Unix(1800000000, 0)
	now := start
	agent := &streamTimingLoopAgent{advance: func(delta time.Duration) {
		now = start.Add(delta)
	}}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent: agent,
		Now: func() time.Time {
			return now
		},
	})
	timing := NewTimingState()

	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "stream hello",
		Timing: timing,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.TimingProfile == nil || result.TimingProfile.SamplingRequestCount != 1 {
		t.Fatalf("timing profile = %#v", result.TimingProfile)
	}
	ttft, ok := timing.TimeToFirstToken()
	if !ok || ttft != 120*time.Millisecond {
		t.Fatalf("TTFT = %s/%v, want 120ms/true", ttft, ok)
	}
}

func TestAgentLoopAllowsEmptyInput(t *testing.T) {
	agent := &emptyInputLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent})

	result, err := loop.Run(context.Background(), &AgentLoopRequest{})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Response.Message != "done" || len(agent.requests) != 1 {
		t.Fatalf("result = %#v requests = %#v", result, agent.requests)
	}
	if agent.requests[0].Prompt != "" || len(agent.requests[0].InputItems) != 0 {
		t.Fatalf("agent request = %#v", agent.requests[0])
	}
}

func TestAgentLoopSamplingFollowUpContinuesWithDeveloperInput(t *testing.T) {
	agent := &followUpLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, MaxTurns: 3})
	called := 0
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "do work",
		SamplingFollowUp: func(ctx *SamplingFollowUpContext) []any {
			called++
			if called == 1 && ctx != nil && !ctx.HasToolCalls && model.AgentUsageTotalTokens(ctx.Usage) == 100 {
				return []any{model.DeveloperMessageInputItem("Save important state.")}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Iterations != 2 || result.Usage.TotalTokens != 120 || result.SamplingFollowUps != 1 || len(agent.requests) != 2 {
		t.Fatalf("result = %+v requests=%d", result, len(agent.requests))
	}
	found := false
	for _, raw := range agent.requests[1].InputItems {
		item, ok := raw.(map[string]any)
		if ok && item["role"] == "developer" && contentHasInputText(item["content"], "Save important state.") {
			found = true
		}
	}
	if !found {
		t.Fatalf("second request input = %#v", agent.requests[1].InputItems)
	}
}

func TestAgentLoopSamplingFollowUpAfterToolKeepsToolOutput(t *testing.T) {
	agent := &fakeLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatal(err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}), MaxTurns: 3})
	delivered := false
	_, err := loop.Run(context.Background(), &AgentLoopRequest{Prompt: "run", Tools: []any{"same-tools"}, SamplingFollowUp: func(ctx *SamplingFollowUpContext) []any {
		if !delivered && ctx != nil && ctx.HasToolCalls {
			delivered = true
			return []any{model.DeveloperMessageInputItem("Save state.")}
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(agent.requests) != 2 || len(agent.requests[0].Tools) != 1 || len(agent.requests[1].Tools) != 1 {
		t.Fatalf("requests = %#v", agent.requests)
	}
	if !resultInputItemsHaveText(agent.requests[1].InputItems, "Save state.") {
		t.Fatalf("second input = %#v", agent.requests[1].InputItems)
	}
	foundOutput := false
	for _, item := range agent.requests[1].InputItems {
		if output, ok := item.(*ToolResponseItem); ok && output.Output.Text() == "tool result" {
			foundOutput = true
		}
	}
	if !foundOutput {
		t.Fatalf("tool output missing: %#v", agent.requests[1].InputItems)
	}
}

func TestAgentLoopCompletionHookContinuesAtTerminalBoundary(t *testing.T) {
	agent := &followUpLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, MaxTurns: 3})
	var active []bool
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "do work",
		CompletionHook: func(_ context.Context, hookCtx *CompletionHookContext) (*CompletionHookResult, error) {
			active = append(active, hookCtx.StopHookActive)
			if len(active) == 1 {
				return &CompletionHookResult{Continue: []any{map[string]any{
					"type": "message",
					"role": "user",
					"content": []map[string]any{{
						"type": "input_text",
						"text": `<hook_prompt hook_run_id="stop:1:test">do more</hook_prompt>`,
					}},
				}}}, nil
			}
			return &CompletionHookResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Iterations != 2 || result.Response == nil || result.Response.Message != "done" {
		t.Fatalf("result = %#v", result)
	}
	if len(active) != 2 || active[0] || !active[1] {
		t.Fatalf("stop hook active values = %#v, want [false true]", active)
	}
	if len(agent.requests) != 2 || !resultInputItemsHaveText(agent.requests[1].InputItems, `<hook_prompt hook_run_id="stop:1:test">do more</hook_prompt>`) {
		t.Fatalf("agent requests = %#v", agent.requests)
	}
}

func TestAgentLoopDefaultAllowsLongToolChains(t *testing.T) {
	agent := &countingToolLoopAgent{toolRounds: 12}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "again"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
	})

	result, err := loop.Run(context.Background(), &AgentLoopRequest{Prompt: "loop a while"})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Iterations != 13 || len(result.ToolExecutions) != 12 || result.Response.Message != "done" {
		t.Fatalf("result = %#v", result)
	}
}

func TestAgentLoopDrainsSteerMailboxBeforeNextSampling(t *testing.T) {
	mailbox := NewSteerMailbox()
	agent := &fakeLoopAgent{enqueueSteerAfterFirstCall: true, steerMailbox: mailbox}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:        agent,
		Dispatcher:   NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		SteerMailbox: mailbox,
		MaxTurns:     3,
	})

	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:       "run echo",
		ThreadID:     "thread-1",
		TurnID:       "turn-1",
		SteerMailbox: mailbox,
		ClientMetadata: map[string]string{
			"fiber_run_id": "fiber-start-123",
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Response.Message != "done" {
		t.Fatalf("result = %#v", result)
	}
	if len(agent.requests) != 2 {
		t.Fatalf("requests = %#v", agent.requests)
	}
	found := false
	for _, raw := range agent.requests[1].InputItems {
		item, ok := raw.(map[string]any)
		if !ok || item["role"] != "user" {
			continue
		}
		if contentHasInputText(item["content"], "steered while tools run") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("second request input items = %#v", agent.requests[1].InputItems)
	}
	if agent.requests[0].ClientMetadata["fiber_run_id"] != "fiber-start-123" {
		t.Fatalf("first request client metadata = %#v", agent.requests[0].ClientMetadata)
	}
	if agent.requests[1].ClientMetadata["fiber_run_id"] != "fiber-steer-456" || agent.requests[1].ClientMetadata["origin"] != "gaas" {
		t.Fatalf("second request client metadata = %#v", agent.requests[1].ClientMetadata)
	}
}

func TestAgentLoopKeepsPromptWhenSteerExistsBeforeFirstSampling(t *testing.T) {
	mailbox := NewSteerMailbox()
	if err := mailbox.Enqueue(&SteerEnqueueParams{
		ThreadID: "thread-1",
		TurnID:   "turn-1",
		InputItems: []any{map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]any{{
				"type": "input_text",
				"text": "early steer",
			}},
		}},
	}); err != nil {
		t.Fatalf("Enqueue() error = %v", err)
	}
	agent := &fakeLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:        agent,
		Dispatcher:   NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		SteerMailbox: mailbox,
		MaxTurns:     3,
	})

	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:       "original prompt",
		ThreadID:     "thread-1",
		TurnID:       "turn-1",
		SteerMailbox: mailbox,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !resultInputItemsHaveText(result.InputItems, "original prompt") || !resultInputItemsHaveText(result.InputItems, "early steer") {
		t.Fatalf("result input items = %#v", result.InputItems)
	}
}

func TestAgentLoopConsumesSteerArrivingDuringFinalSampling(t *testing.T) {
	mailbox := NewSteerMailbox()
	agent := &finalSamplingSteerAgent{mailbox: mailbox}
	committed := 0
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, SteerMailbox: mailbox})
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:           "original",
		ThreadID:         "thread-final-steer",
		TurnID:           "turn-final-steer",
		SteerMailbox:     mailbox,
		OnSteerCommitted: func(count int) { committed += count },
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) != 2 || !resultInputItemsHaveText(agent.requests[1].InputItems, "late steer") {
		t.Fatalf("agent requests = %#v", agent.requests)
	}
	if result.Iterations != 2 || committed != 1 || !resultInputItemsHaveText(result.SteerInputItems, "late steer") {
		t.Fatalf("result = %#v, committed = %d", result, committed)
	}
}

type fakeLoopAgent struct {
	requests                   []model.AgentRequest
	alwaysTool                 bool
	enqueueSteerAfterFirstCall bool
	steerMailbox               *SteerMailbox
}

type checkpointLoopAgent struct {
	sequence *uint64
}

func (a *checkpointLoopAgent) Run(_ context.Context, _ *model.AgentRequest) (*model.AgentResponse, error) {
	*a.sequence += 4
	return &model.AgentResponse{
		ResponseID: "resp-checkpoint",
		Message:    "done",
		Items:      []model.AgentItem{{Type: "agent_message", Text: "done"}},
	}, nil
}

type countingToolLoopAgent struct {
	requests   []model.AgentRequest
	toolRounds int
}

type streamTimingLoopAgent struct {
	advance func(time.Duration)
}

type streamBeforeToolLoopAgent struct {
	requests int
}

type emptyInputLoopAgent struct {
	requests []model.AgentRequest
}

type followUpLoopAgent struct{ requests []model.AgentRequest }

type rollOverLoopAgent struct {
	requests []model.AgentRequest
}

type finalSamplingSteerAgent struct {
	mailbox  *SteerMailbox
	requests []model.AgentRequest
}

type failAfterToolLoopAgent struct {
	requests []model.AgentRequest
	recover  bool
}

func (a *failAfterToolLoopAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	if len(a.requests) == 1 {
		return &model.AgentResponse{ResponseID: "resp-tool", Items: []model.AgentItem{{
			Type: "function_call", CallID: "call-retry", Name: "echo", Arguments: `{}`,
		}}}, nil
	}
	if !a.recover {
		return nil, errors.New("sampling failed")
	}
	return &model.AgentResponse{ResponseID: "resp-done", Message: "done", Items: []model.AgentItem{{Type: "agent_message", Text: "done"}}}, nil
}

type toolPerStepLoopAgent struct {
	requests []model.AgentRequest
}

func (a *toolPerStepLoopAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	if len(a.requests) <= 2 {
		callID := fmt.Sprintf("call-%d", len(a.requests))
		return &model.AgentResponse{
			ResponseID: "resp-" + callID,
			Items:      []model.AgentItem{{Type: "function_call", CallID: callID, Name: "echo", Arguments: `{}`}},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-final",
		Message:    "done",
		Items:      []model.AgentItem{{Type: "agent_message", Text: "done"}},
	}, nil
}

func (a *followUpLoopAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	usage := model.AgentUsage{TotalTokens: 100}
	message := "initial"
	if len(a.requests) > 1 {
		usage = model.AgentUsage{TotalTokens: 20}
		message = "done"
	}
	return &model.AgentResponse{ResponseID: "resp-" + strconv.Itoa(len(a.requests)), Message: message, Usage: usage, Items: []model.AgentItem{{Type: "agent_message", Text: message}}}, nil
}

func (a *rollOverLoopAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	if len(a.requests) == 1 {
		return &model.AgentResponse{
			ResponseID: "resp-tool",
			Usage:      model.AgentUsage{InputTokens: 300000, OutputTokens: 128000, TotalTokens: 428000},
			Items: []model.AgentItem{{
				ID: "call-1", Type: "function_call", Name: "echo", CallID: "call-1", Arguments: `{}`,
			}},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-final",
		Message:    "done",
		Usage:      model.AgentUsage{InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050},
		Items:      []model.AgentItem{{ID: "final-1", Type: "agent_message", Text: "done"}},
	}, nil
}

func (a *finalSamplingSteerAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	if len(a.requests) == 1 {
		_ = a.mailbox.Enqueue(&SteerEnqueueParams{
			ThreadID: request.ThreadID,
			TurnID:   request.TurnID,
			InputItems: []any{map[string]any{
				"type": "message", "role": "user",
				"content": []map[string]any{{"type": "input_text", "text": "late steer"}},
			}},
		})
	}
	message := "first final"
	if len(a.requests) > 1 {
		message = "updated final"
	}
	return &model.AgentResponse{ResponseID: fmt.Sprintf("resp-%d", len(a.requests)), Message: message, Items: []model.AgentItem{{Type: "agent_message", Text: message}}}, nil
}

func (a *emptyInputLoopAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	return &model.AgentResponse{
		ResponseID: "resp-empty",
		Message:    "done",
		Items: []model.AgentItem{{
			ID:   "msg-empty",
			Type: "agent_message",
			Text: "done",
		}},
	}, nil
}

func (a *streamTimingLoopAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if a.advance != nil {
		a.advance(120 * time.Millisecond)
	}
	if request.StreamHandler != nil {
		request.StreamHandler(&model.ResponsesStreamEvent{
			Kind:  model.ResponsesStreamEventOutputText,
			Delta: "hello",
		})
	}
	if a.advance != nil {
		a.advance(300 * time.Millisecond)
	}
	return &model.AgentResponse{
		ResponseID: "resp-stream",
		Message:    "hello",
		Usage:      model.AgentUsage{InputTokens: 1, OutputTokens: 1},
		Items: []model.AgentItem{{
			ID:   "msg-stream",
			Type: "agent_message",
			Text: "hello",
		}},
	}, nil
}

func (a *streamBeforeToolLoopAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests++
	if a.requests == 1 {
		if request.StreamHandler != nil {
			request.StreamHandler(&model.ResponsesStreamEvent{
				Kind:   model.ResponsesStreamEventOutputAdded,
				ItemID: "commentary-1",
				Item: &model.AgentItem{
					ID:   "commentary-1",
					Type: "agent_message",
					Data: map[string]any{"phase": "commentary"},
				},
			})
			request.StreamHandler(&model.ResponsesStreamEvent{
				Kind:   model.ResponsesStreamEventOutputText,
				ItemID: "commentary-1",
				Delta:  "I will run echo.",
			})
		}
		return &model.AgentResponse{
			ResponseID: "resp-tool",
			Items: []model.AgentItem{
				{ID: "commentary-1", Type: "agent_message", Text: "I will run echo.", Data: map[string]any{"phase": "commentary"}},
				{ID: "call-1", Type: "function_call", Name: "echo", CallID: "call-1", Arguments: `{}`},
			},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-final",
		Message:    "done",
		Items:      []model.AgentItem{{ID: "final-1", Type: "agent_message", Text: "done", Data: map[string]any{"phase": "final_answer"}}},
	}, nil
}

func (a *fakeLoopAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	if a.enqueueSteerAfterFirstCall && a.steerMailbox != nil && len(a.requests) == 1 {
		_ = a.steerMailbox.Enqueue(&SteerEnqueueParams{
			ThreadID: request.ThreadID,
			TurnID:   request.TurnID,
			InputItems: []any{map[string]any{
				"type": "message",
				"role": "user",
				"content": []map[string]any{{
					"type": "input_text",
					"text": "steered while tools run",
				}},
			}},
			ClientMetadata: map[string]string{
				"fiber_run_id": "fiber-steer-456",
				"origin":       "gaas",
			},
		})
	}
	if a.alwaysTool || len(a.requests) == 1 {
		return &model.AgentResponse{
			ResponseID: "resp-tool",
			Usage:      model.AgentUsage{InputTokens: 5, CachedInputTokens: 1, OutputTokens: 3, ReasoningOutputTokens: 1},
			Items: []model.AgentItem{{ID: "commentary-1", Type: "agent_message", Text: "I will run the echo command."}, {
				ID:        "call-1",
				Type:      "function_call",
				Name:      "echo",
				CallID:    "call-1",
				Arguments: `{"text":"hello"}`,
			}},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-final",
		Message:    "done",
		Usage:      model.AgentUsage{InputTokens: 6, OutputTokens: 4, ReasoningOutputTokens: 1},
		Items: []model.AgentItem{{
			ID:   "msg-1",
			Type: "agent_message",
			Text: "done",
		}},
	}, nil
}

func (a *countingToolLoopAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	round := len(a.requests)
	if round <= a.toolRounds {
		callID := "call-" + strconv.Itoa(round)
		return &model.AgentResponse{
			ResponseID: "resp-tool-" + strconv.Itoa(round),
			Items: []model.AgentItem{{
				ID:        callID,
				Type:      "function_call",
				Name:      "echo",
				CallID:    callID,
				Arguments: `{"text":"hello"}`,
			}},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-final",
		Message:    "done",
		Items: []model.AgentItem{{
			ID:   "msg-1",
			Type: "agent_message",
			Text: "done",
		}},
	}, nil
}

func contentHasInputText(raw any, want string) bool {
	content, ok := raw.([]map[string]any)
	if !ok {
		return false
	}
	for i := range content {
		if content[i]["type"] == "input_text" && content[i]["text"] == want {
			return true
		}
	}
	return false
}

func TestAgentLoopRefreshesInstructionsPerStep(t *testing.T) {
	agent := &fakeLoopAgent{}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})
	step := 0
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:       "run echo",
		Instructions: "startup instructions",
		InstructionsProvider: func() string {
			step++
			return "refreshed-" + strconv.Itoa(step)
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.Iterations != 2 || len(agent.requests) != 2 {
		t.Fatalf("iterations = %d, requests = %d", result.Iterations, len(agent.requests))
	}
	for index, request := range agent.requests {
		want := "refreshed-" + strconv.Itoa(index+1)
		if request.Instructions != want {
			t.Fatalf("request %d instructions = %q, want %q", index, request.Instructions, want)
		}
	}
}

func resultInputItemsHaveText(items []any, want string) bool {
	for _, raw := range items {
		switch item := raw.(type) {
		case map[string]any:
			if contentHasInputText(item["content"], want) {
				return true
			}
		}
	}
	return false
}

// Rust Session::update_step_settings: a settings update during a turn applies to
// the following sampling step, so its request carries the new model, reasoning
// effort, and request metadata instead of the turn's initial ones.
func TestAgentLoopRefreshesStepSettingsLikeRust(t *testing.T) {
	agent := &failAfterToolLoopAgent{recover: true}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})

	stepCalls := 0
	_, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:           "run echo",
		Model:            "gpt-initial",
		ReasoningEffort:  "low",
		ReasoningSummary: "concise",
		ServiceTier:      "flex",
		ClientMetadata: map[string]string{
			"x-codex-turn-metadata": `{"thread_id":"thread-1","model":"gpt-initial","reasoning_effort":"low"}`,
		},
		StepSettings: func() *AgentStepSettings {
			stepCalls++
			return &AgentStepSettings{
				Model:            "gpt-updated",
				ReasoningEffort:  "high",
				ReasoningSummary: "detailed",
				ServiceTier:      "priority",
				ClientMetadata: map[string]string{
					"x-codex-turn-metadata": `{"thread_id":"thread-1","model":"gpt-updated","reasoning_effort":"high"}`,
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) != 2 {
		t.Fatalf("sampling requests = %d, want 2", len(agent.requests))
	}
	if first := agent.requests[0]; first.Model != "gpt-initial" || first.ReasoningEffort != "low" ||
		first.ReasoningSummary != "concise" || first.ServiceTier != "flex" {
		t.Fatalf("first step settings = %q/%q/%q/%q, want the turn's initial ones", first.Model, first.ReasoningEffort, first.ReasoningSummary, first.ServiceTier)
	}
	second := agent.requests[1]
	if second.Model != "gpt-updated" || second.ReasoningEffort != "high" ||
		second.ReasoningSummary != "detailed" || second.ServiceTier != "priority" {
		t.Fatalf("second step settings = %q/%q/%q/%q, want the updated ones", second.Model, second.ReasoningEffort, second.ReasoningSummary, second.ServiceTier)
	}
	if metadata := second.ClientMetadata["x-codex-turn-metadata"]; !strings.Contains(metadata, "gpt-updated") {
		t.Fatalf("second step metadata = %q, want the updated model", metadata)
	}
	if stepCalls != 1 {
		t.Fatalf("step settings callbacks = %d, want 1 (only after the first step)", stepCalls)
	}
}

// Rust #44243: a mid-turn model switch must use the producing step's
// output-truncation policy when recording tool results.
func TestAgentLoopUsesStepModelForToolTruncationLikeRust(t *testing.T) {
	agent := &toolPerStepLoopAgent{}
	registry := tool.NewRegistry()
	var limits []int
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(_ context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		if invocation.Truncation == nil {
			return nil, errors.New("missing step truncation policy")
		}
		limits = append(limits, invocation.Truncation.Limit)
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	dispatcher := NewToolDispatcher(&ToolDispatcherOptions{
		Router: tool.NewRouter(registry),
		TruncationForModel: func(modelID string) *utils.TruncationPolicy {
			switch strings.TrimSpace(modelID) {
			case "gpt-initial":
				return &utils.TruncationPolicy{Limit: 11}
			case "gpt-updated":
				return &utils.TruncationPolicy{Limit: 22}
			default:
				return nil
			}
		},
	})
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, Dispatcher: dispatcher, MaxTurns: 4})

	_, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run echo twice",
		Model:  "gpt-initial",
		StepSettings: func() *AgentStepSettings {
			return &AgentStepSettings{Model: "gpt-updated"}
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(limits) != 2 || limits[0] != 11 || limits[1] != 22 {
		t.Fatalf("tool truncation limits = %#v, want [11 22]", limits)
	}
}

// Rust #45248: pre/post tool hooks use the captured settings of the step that
// issued the call, so a mid-turn model or approval-policy update changes the
// attribution seen by the next step's tools.
func TestAgentLoopUsesCapturedStepSettingsForToolHooksLikeRust(t *testing.T) {
	agent := &toolPerStepLoopAgent{}
	registry := tool.NewRegistry()
	type seenAttribution struct{ model, effort, permission string }
	var seen []seenAttribution
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(_ context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		attribution := invocation.StepAttribution
		if attribution == nil {
			return nil, errors.New("missing step attribution")
		}
		seen = append(seen, seenAttribution{attribution.Model, attribution.ReasoningEffort, attribution.PermissionMode})
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   4,
	})
	_, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt:          "run echo twice",
		Model:           "gpt-initial",
		ReasoningEffort: "low",
		StepSettings: func() *AgentStepSettings {
			return &AgentStepSettings{
				Model:              "gpt-updated",
				ReasoningEffort:    "high",
				HookPermissionMode: "bypassPermissions",
			}
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	want := []seenAttribution{
		{model: "gpt-initial", effort: "low"},
		{model: "gpt-updated", effort: "high", permission: "bypassPermissions"},
	}
	if len(seen) != len(want) {
		t.Fatalf("attributions = %#v, want %#v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("attribution %d = %#v, want %#v", i, seen[i], want[i])
		}
	}
}

// Rust builds request-scoped world state from the StepContext captured for each
// sampling request. The Go loop must therefore resolve step input after the
// step settings refresh and retain the resulting context for later requests.
func TestAgentLoopBuildsStepInputItemsFromCapturedStepLikeRust(t *testing.T) {
	agent := &failAfterToolLoopAgent{recover: true}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	loop := NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})

	var stepModels []string
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "run echo",
		Model:  "gpt-initial",
		StepSettings: func() *AgentStepSettings {
			return &AgentStepSettings{Model: "gpt-updated"}
		},
		StepInputItems: func(_ context.Context, iteration int, modelID string, _ string) ([]any, error) {
			stepModels = append(stepModels, modelID)
			if iteration == 0 {
				return nil, nil
			}
			return []any{model.DeveloperMessageInputItem("guidance for " + modelID)}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(stepModels) != 2 || stepModels[0] != "gpt-initial" || stepModels[1] != "gpt-updated" {
		t.Fatalf("step models = %#v, want [gpt-initial gpt-updated]", stepModels)
	}
	if len(agent.requests) != 2 || !inputItemsContainText(agent.requests[1].InputItems, "guidance for gpt-updated") {
		t.Fatalf("second request input = %#v", agent.requests[1].InputItems)
	}
	if !inputItemsContainText(result.InputItems, "guidance for gpt-updated") {
		t.Fatalf("step input was not retained in the turn: %#v", result.InputItems)
	}
}

func TestAgentLoopPromptCacheTTLOmittedWhenUnsetLikeRust(t *testing.T) {
	agent := &singleTurnAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent, MaxTurns: 1})
	if _, err := loop.Run(context.Background(), &AgentLoopRequest{Prompt: "hello", Model: "gpt-test"}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) != 1 || agent.requests[0].PromptCacheTTL != "" {
		t.Fatalf("requests = %#v, want omitted prompt cache TTL", agent.requests)
	}
}

// workerStopLoopAgent answers the first request with a self-targeted
// interrupt_agent call plus an optional send_message call, then finishes.
type workerStopLoopAgent struct {
	requests  []model.AgentRequest
	sendFails bool
}

func (a *workerStopLoopAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	if len(a.requests) > 1 {
		return &model.AgentResponse{
			ResponseID: "resp-done",
			Message:    "done",
			Items:      []model.AgentItem{{Type: "agent_message", Text: "done"}},
		}, nil
	}
	items := []model.AgentItem{{
		Type:      "function_call",
		Name:      "interrupt_agent",
		CallID:    "call-stop",
		Arguments: `{"target":"self"}`,
	}}
	if a.sendFails {
		items = append(items, model.AgentItem{
			Type:      "function_call",
			Name:      "send_message",
			CallID:    "call-send",
			Arguments: `{"target":"/root","message":"status"}`,
		})
	}
	return &model.AgentResponse{ResponseID: "resp-tools", Items: items}, nil
}

// workerStopExecutor implements only the trusted-send observation the router
// uses (Rust #65025's trusted `send_message` check).
type workerStopExecutor struct {
	name        string
	trustedSend bool
	failSend    bool
}

func (e *workerStopExecutor) Spec() tool.Spec { return tool.Spec{Name: tool.PlainName(e.name)} }

func (e *workerStopExecutor) ObservesSendFailure() bool { return e.trustedSend }

func (e *workerStopExecutor) Execute(ctx context.Context, _ *tool.Invocation) (*tool.Output, error) {
	if e.trustedSend && e.failSend {
		return nil, tool.RespondToModel("send failed")
	}
	return &tool.Output{Success: true, Body: "ok"}, nil
}

func newWorkerStopTestLoop(t *testing.T, agent *workerStopLoopAgent) *AgentLoop {
	t.Helper()
	registry := tool.NewRegistry()
	stop := &workerStopExecutor{name: "interrupt_agent"}
	send := &workerStopExecutor{name: "send_message", trustedSend: true, failSend: agent.sendFails}
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("interrupt_agent")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		if signal := tool.WorkerSelfStopFromContext(ctx); signal != nil {
			signal.RequestStop()
		} else {
			return nil, tool.RespondToModel("an agent cannot interrupt itself")
		}
		return stop.Execute(ctx, invocation)
	})); err != nil {
		t.Fatalf("register interrupt_agent: %v", err)
	}
	if err := registry.Register(send); err != nil {
		t.Fatalf("register send_message: %v", err)
	}
	return NewAgentLoop(&AgentLoopOptions{
		Agent:      agent,
		Dispatcher: NewToolDispatcher(&ToolDispatcherOptions{Router: tool.NewRouter(registry)}),
		MaxTurns:   3,
	})
}

// TestAgentLoopV3WorkerSelfStopSkipsFollowUpLikeRust mirrors Rust #65025: a V3
// worker that interrupts itself finishes its tool batch and goes idle without
// another sampling request.
func TestAgentLoopV3WorkerSelfStopSkipsFollowUpLikeRust(t *testing.T) {
	agent := &workerStopLoopAgent{}
	result, err := newWorkerStopTestLoop(t, agent).Run(context.Background(), &AgentLoopRequest{
		Prompt:         "send and stop",
		Model:          "gpt-test",
		ThreadID:       "worker",
		TurnID:         "worker-turn",
		WorkerSelfStop: true,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) != 1 || result.Iterations != 1 {
		t.Fatalf("requests = %d iterations = %d, want one sampling request", len(agent.requests), result.Iterations)
	}
	if len(result.ToolExecutions) != 1 {
		t.Fatalf("tool executions = %#v, want the completed stop call", result.ToolExecutions)
	}
}

// A failed trusted send in the same batch must keep the worker awake so the
// model sees the error instead of going idle.
func TestAgentLoopV3WorkerSelfStopSeesFailedSendLikeRust(t *testing.T) {
	agent := &workerStopLoopAgent{sendFails: true}
	result, err := newWorkerStopTestLoop(t, agent).Run(context.Background(), &AgentLoopRequest{
		Prompt:         "send and stop",
		Model:          "gpt-test",
		ThreadID:       "worker",
		TurnID:         "worker-turn",
		WorkerSelfStop: true,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) != 2 {
		t.Fatalf("requests = %d, want the automatic follow-up", len(agent.requests))
	}
	if result.Response == nil || result.Response.Message != "done" {
		t.Fatalf("result = %#v, want the follow-up answer", result)
	}
}

// Without the per-attempt V3 signal, a self-targeted interrupt_agent call is an
// ordinary tool failure and the loop keeps going.
func TestAgentLoopWorkerSelfStopIsScopedToV3AttemptLikeRust(t *testing.T) {
	agent := &workerStopLoopAgent{}
	result, err := newWorkerStopTestLoop(t, agent).Run(context.Background(), &AgentLoopRequest{
		Prompt:   "send and stop",
		Model:    "gpt-test",
		ThreadID: "worker",
		TurnID:   "worker-turn",
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) != 2 || result.Response == nil || result.Response.Message != "done" {
		t.Fatalf("requests = %d result = %#v, want the follow-up", len(agent.requests), result)
	}
}
