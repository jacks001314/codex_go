package appserver

import (
	"testing"
	"time"

	"codex_go/agent"
	"codex_go/tool"
	"codex_go/turn"
)

func collabWaitExecution(targets string, statuses map[string]agent.AgentMessageStatus, at time.Time) *turn.ToolExecutionResult {
	return &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "wait-call",
			ToolName: tool.NamespacedName(agent.MultiAgentV1Namespace, "wait_agent"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: targets},
		},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"result": &agent.WaitAgentResult{Status: statuses},
		}},
		FinishedAt: at,
	}
}

// Rust #65287 keeps a rejected target out of a completed wait item: it is neither
// a receiver nor a completed agent, and a target the wait could not observe fails
// the call instead of letting it look like a clean completion.
func TestCollabWaitItemDropsRejectedTargetLikeRust(t *testing.T) {
	execution := collabWaitExecution(`{"targets":["child-thread","foreign-thread"]}`, map[string]agent.AgentMessageStatus{
		"child-thread":   {Kind: agent.AgentMessageStatusCompleted, Message: "done"},
		"foreign-thread": {Kind: agent.AgentMessageStatusNotFound},
	}, time.Now().UTC())

	item, ok := collaborationCompletedThreadItem(execution, "root-thread", "turn-1")
	if !ok {
		t.Fatal("wait must produce a collaboration item")
	}
	if got := item.Data["status"]; got != string(CollabAgentToolCallFailed) {
		t.Fatalf("wait item status = %#v, want failed", got)
	}
	receivers, ok := item.Data["receiverThreadIds"].([]string)
	if !ok || len(receivers) != 1 || receivers[0] != "child-thread" {
		t.Fatalf("wait receivers = %#v, want only the observed target", item.Data["receiverThreadIds"])
	}
	states, ok := item.Data["agentsStates"].(map[string]any)
	if !ok {
		t.Fatalf("wait states = %#v", item.Data["agentsStates"])
	}
	if _, listed := states["foreign-thread"]; listed {
		t.Fatalf("wait states listed the rejected target: %#v", states)
	}
	if _, listed := states["child-thread"]; !listed {
		t.Fatalf("wait states dropped the observed target: %#v", states)
	}
}

// A wait that observed nothing keeps Rust's empty item shape, which renders as the
// status title instead of a list of agents that never completed.
func TestCollabWaitItemWithoutObservedTargetsLikeRust(t *testing.T) {
	execution := collabWaitExecution(`{"targets":["foreign-thread"]}`, map[string]agent.AgentMessageStatus{
		"foreign-thread": {Kind: agent.AgentMessageStatusNotFound},
	}, time.Now().UTC())

	item, ok := collaborationCompletedThreadItem(execution, "root-thread", "turn-1")
	if !ok {
		t.Fatal("wait must produce a collaboration item")
	}
	if got := item.Data["status"]; got != string(CollabAgentToolCallFailed) {
		t.Fatalf("wait item status = %#v, want failed", got)
	}
	if receivers, ok := item.Data["receiverThreadIds"].([]string); !ok || len(receivers) != 0 {
		t.Fatalf("wait receivers = %#v, want none", item.Data["receiverThreadIds"])
	}
	if states, ok := item.Data["agentsStates"].(map[string]any); !ok || len(states) != 0 {
		t.Fatalf("wait states = %#v, want none", item.Data["agentsStates"])
	}
}

// The started row counts only the targets the turn may observe, so a rejected
// target does not inflate the "waiting for N agents" title.
func TestCollabWaitStartedReceiversSkipUnownedTargetsLikeRust(t *testing.T) {
	invocation := &tool.Invocation{
		CallID:   "wait-started",
		ToolName: tool.NamespacedName(agent.MultiAgentV1Namespace, "wait_agent"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"targets":["child-thread","foreign-thread"]}`},
	}
	item, ok := collaborationStartedThreadItem(invocation, "root-thread", "turn-1", time.Now().UTC(), func(target string) bool {
		return target == "child-thread"
	})
	if !ok {
		t.Fatal("wait must produce a started item")
	}
	receivers, ok := item.Data["receiverThreadIds"].([]string)
	if !ok || len(receivers) != 1 || receivers[0] != "child-thread" {
		t.Fatalf("started wait receivers = %#v, want only the owned target", item.Data["receiverThreadIds"])
	}
}
