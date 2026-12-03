package exec

import (
	"testing"

	"codex_go/agent"
	"codex_go/model"
	"codex_go/protocol"
	"codex_go/tool"
	"codex_go/turn"
)

// Rust #65287 fails a wait that reported an errored or missing target and keeps
// that target out of the item, so only the agents the wait observed are listed.
func TestEmitFinalEventsCollabWaitDropsMissingTargetLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "collab-wait",
				ToolName: tool.NamespacedName(agent.MultiAgentV1Namespace, "wait_agent"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"targets":["thread-child","thread-foreign"]}`},
				Context:  map[string]any{"thread_id": "thread-parent"},
			},
			Output: &tool.Output{
				CallID:   "collab-wait",
				ToolName: tool.NamespacedName(agent.MultiAgentV1Namespace, "wait_agent"),
				Success:  true,
				Data: map[string]any{
					"result": map[string]any{
						"status": map[string]any{
							"thread-child":   map[string]any{"status": "completed", "message": "done"},
							"thread-foreign": map[string]any{"status": "notFound"},
						},
						"timed_out": false,
					},
				},
			},
		}},
	}
	sink := newExecEventSink(nil, false)
	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}

	var item *protocol.ThreadItem
	for i := range sink.Events() {
		event := sink.Events()[i]
		if event.Type == "item.completed" && event.Item != nil && event.Item.ID == "collab-wait" {
			item = event.Item
		}
	}
	if item == nil {
		t.Fatalf("collab wait completed event missing: %#v", sink.Events())
	}
	if item.Status != "failed" {
		t.Fatalf("wait status = %q, want failed", item.Status)
	}
	if item.ReceiverThreadIDs == nil || len(*item.ReceiverThreadIDs) != 1 || (*item.ReceiverThreadIDs)[0] != "thread-child" {
		t.Fatalf("wait receivers = %#v, want only the observed target", item.ReceiverThreadIDs)
	}
	if item.AgentsStates == nil {
		t.Fatal("wait states missing")
	}
	if _, listed := (*item.AgentsStates)["thread-foreign"]; listed {
		t.Fatalf("wait states listed the missing target: %#v", *item.AgentsStates)
	}
	if state, listed := (*item.AgentsStates)["thread-child"]; !listed || state.Status != "completed" {
		t.Fatalf("wait states = %#v, want the observed child", *item.AgentsStates)
	}
}
