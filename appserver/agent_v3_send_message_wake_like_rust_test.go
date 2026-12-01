package appserver

import (
	"context"
	"strings"
	"testing"

	"codex_go/agent"
)

// Rust #64750: a V3 `send_message` to an idle worker starts a turn in the
// worker's existing conversation. The model sees ordinary MESSAGE mail rather
// than NEW_TASK, so the delivery is marked as the trigger while the rendered
// envelope stays a message.
func TestRuntimeAgentV3SendMessageWakesIdleWorkerLikeRust(t *testing.T) {
	router, cwd := newAgentSendRequestTestRouter(t)
	controller := newRuntimeAgentControllerForTurn(router, "root", "root-turn", "root-turn", "delegated", "", cwd, 8, agent.VersionV3, nil)
	v2, ok := controller.(agent.V2ToolController)
	if !ok {
		t.Fatal("runtime controller does not implement V2ToolController")
	}

	args := &agent.SendMessageArgs{Target: "worker", Message: "keep going", Plaintext: true, WakeWorker: true}
	if err := v2.SendMessage(context.Background(), args); err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}
	active := router.threads.ActiveTurn("worker")
	if active == nil || active.Params == nil {
		t.Fatal("V3 send_message did not wake the idle worker")
	}
	defer router.cancelActiveRuntimeTurn("worker", active.TurnID)
	if len(active.Params.AdditionalInputItems) != 1 {
		t.Fatalf("wake input items = %#v, want the single delivery", active.Params.AdditionalInputItems)
	}
	item := active.Params.AdditionalInputItems[0]
	assertAgentMessageRoute(t, item, "/root", "/root/worker")
	envelope := agentMessageEnvelopeText(t, item)
	if !strings.Contains(envelope, "Message Type: MESSAGE") {
		t.Fatalf("delivery envelope = %q, want MESSAGE", envelope)
	}
	if strings.Contains(envelope, "NEW_TASK") {
		t.Fatalf("delivery envelope = %q, want no NEW_TASK", envelope)
	}
	// The delivery boundary is the triggering one even though it renders as
	// mail, and a waking delivery keeps the sender's turn as its parent.
	triggers := active.Params.AgentCommunicationTriggerTurns
	if len(triggers) != 1 || !triggers[0] {
		t.Fatalf("communication triggers = %#v, want the waking delivery marked", triggers)
	}
	if active.Params.ParentTurnID != "root-turn" {
		t.Fatalf("parent turn = %q, want the sender's turn", active.Params.ParentTurnID)
	}
	if queued := router.drainRuntimeAgentMessages("worker"); len(queued) != 0 {
		t.Fatalf("wake left mail queued: %#v", queued)
	}
}

// A V3 send_message to `/root` keeps the root's own wake policy: the delivery
// is recorded for the root without starting a turn from this path.
func TestRuntimeAgentV3SendMessageToRootKeepsWakePolicyLikeRust(t *testing.T) {
	router, cwd := newAgentSendRequestTestRouter(t)
	controller := newRuntimeAgentControllerForTurn(router, "worker", "worker-turn", "root-turn", "delegated", "", cwd, 8, agent.VersionV3, nil)
	v2, ok := controller.(agent.V2ToolController)
	if !ok {
		t.Fatal("runtime controller does not implement V2ToolController")
	}

	args := &agent.SendMessageArgs{Target: "root", Message: "status", Plaintext: true, WakeWorker: true}
	if err := v2.SendMessage(context.Background(), args); err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}
	if args.ResolvedThreadID != "root" || args.ResolvedPath != "/root" {
		t.Fatalf("resolved receipt = %s at %s, want root at /root", args.ResolvedThreadID, args.ResolvedPath)
	}
	if active := router.threads.ActiveTurn("root"); active != nil {
		router.cancelActiveRuntimeTurn("root", active.TurnID)
		t.Fatalf("message to /root started a turn: %#v", active)
	}
	queued := router.drainRuntimeAgentMessages("root")
	if len(queued) != 1 {
		t.Fatalf("root mail = %#v, want the single delivery left to the root's wake policy", queued)
	}
	assertAgentMessageRoute(t, queued[0], "/root/worker", "/root")
}

// agentMessageEnvelopeText returns the rendered envelope of a recorded agent
// message, which is the first input_text block of its content.
func agentMessageEnvelopeText(t *testing.T, item any) string {
	t.Helper()
	message, ok := item.(map[string]any)
	if !ok {
		t.Fatalf("input item = %#v, want agent_message", item)
	}
	content, ok := message["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("agent message content = %#v", message["content"])
	}
	block, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("agent message block = %#v", content[0])
	}
	text, _ := block["text"].(string)
	return text
}
