package turn

import (
	"context"
	"sync"
	"testing"

	"codex_go/model"
	"codex_go/tool"
)

// lateSteerLoopAgent drives the #70124 case: the first request issues a tool
// call, and a steer is queued while the continuation's step is prepared (after
// the queue was drained for that iteration).
type lateSteerLoopAgent struct {
	mailbox  *SteerMailbox
	requests []model.AgentRequest
}

func (a *lateSteerLoopAgent) Run(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.requests = append(a.requests, *request)
	if len(a.requests) == 1 {
		return &model.AgentResponse{
			ResponseID: "resp-tool",
			Items: []model.AgentItem{{
				ID:        "call-1",
				Type:      "function_call",
				Name:      "echo",
				CallID:    "call-1",
				Arguments: `{"text":"hello"}`,
			}},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-done",
		Message:    "done",
		Items:      []model.AgentItem{{ID: "msg-1", Type: "agent_message", Text: "done"}},
	}, nil
}

func newLateSteerRuntime(t *testing.T, agent model.AgentRunner, mailbox *SteerMailbox, instantInterrupt bool) *Runtime {
	t.Helper()
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(context.Context, *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool result"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	return NewRuntime(&RuntimeOptions{
		Agent:            agent,
		Router:           tool.NewRouter(registry),
		SteerMailbox:     mailbox,
		InstantInterrupt: instantInterrupt,
	})
}

// Rust #70124: a steer that arrives while the continuation's step is being
// prepared is picked up before the model request is opened, so the request is
// never interrupted immediately and the steer reaches it.
func TestAgentLoopRechecksLateSteerBeforeContinuationLikeRust(t *testing.T) {
	mailbox := NewSteerMailbox()
	agent := &lateSteerLoopAgent{mailbox: mailbox}
	runtime := newLateSteerRuntime(t, agent, mailbox, true)
	steered := false

	result, err := runtime.Run(context.Background(), &AgentLoopRequest{
		Prompt:       "do some work",
		ThreadID:     "t1",
		TurnID:       "turn-1",
		SteerMailbox: mailbox,
		// The second iteration's preparation is where the steer lands, after
		// that iteration already drained an empty queue. The retry re-runs the
		// same iteration, so the steer is queued exactly once.
		PreSamplingValidation: func(_ context.Context, iteration int) error {
			if iteration != 1 || steered {
				return nil
			}
			steered = true
			return mailbox.Enqueue(&SteerEnqueueParams{
				ThreadID:   "t1",
				TurnID:     "turn-1",
				InputItems: []any{queuedUserMessage("change course")},
			})
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) != 2 {
		t.Fatalf("requests = %d, want the opening request and one continuation", len(agent.requests))
	}
	if result.Iterations != 2 {
		t.Fatalf("iterations = %d, want the abandoned attempt not to consume one", result.Iterations)
	}
	if inputItemsContainText(agent.requests[0].InputItems, "change course") {
		t.Fatalf("opening request carried the late steer: %#v", agent.requests[0].InputItems)
	}
	if !inputItemsContainText(agent.requests[1].InputItems, "change course") {
		t.Fatalf("continuation did not carry the late steer: %#v", agent.requests[1].InputItems)
	}
	if !inputItemsContainText(result.SteerInputItems, "change course") {
		t.Fatalf("result steer items = %#v", result.SteerInputItems)
	}
}

// Rust #70124: without instant interrupt the late steer still reaches the next
// request, but it arrives through the ordinary preemption path.
func TestAgentLoopLateSteerWithoutInstantInterruptStillReachesRequestLikeRust(t *testing.T) {
	mailbox := NewSteerMailbox()
	agent := &lateSteerLoopAgent{mailbox: mailbox}
	runtime := newLateSteerRuntime(t, agent, mailbox, false)
	var once sync.Once

	result, err := runtime.Run(context.Background(), &AgentLoopRequest{
		Prompt:       "do some work",
		ThreadID:     "t1",
		TurnID:       "turn-1",
		SteerMailbox: mailbox,
		PreSamplingValidation: func(_ context.Context, iteration int) error {
			if iteration != 1 {
				return nil
			}
			var enqueueErr error
			once.Do(func() {
				enqueueErr = mailbox.Enqueue(&SteerEnqueueParams{
					ThreadID:   "t1",
					TurnID:     "turn-1",
					InputItems: []any{queuedUserMessage("change course")},
				})
			})
			return enqueueErr
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.requests) < 2 {
		t.Fatalf("requests = %d, want the late steer delivered", len(agent.requests))
	}
	last := agent.requests[len(agent.requests)-1]
	if !inputItemsContainText(last.InputItems, "change course") {
		t.Fatalf("final request did not carry the late steer: %#v", last.InputItems)
	}
	if !inputItemsContainText(result.SteerInputItems, "change course") {
		t.Fatalf("result steer items = %#v", result.SteerInputItems)
	}
}
