package appserver

import (
	"context"
	"strings"
	"testing"

	"codex_go/agent"
	"codex_go/tool"
)

// Rust #65025/#65061: only a V3 worker targeting itself through `stop_agent`
// records a self-stop on the sampling attempt, and a parent, a V2 session, or
// the V2 `interrupt_agent` tool keeps the ordinary refusal.
func TestRuntimeAgentV3WorkerSelfStopLikeRust(t *testing.T) {
	router, cwd := newAgentSendRequestTestRouter(t)

	worker, ok := newRuntimeAgentControllerForTurn(router, "worker", "worker-turn", "root-turn", "delegated", "", cwd, 8, agent.VersionV3, nil).(agent.V2ToolController)
	if !ok {
		t.Fatal("runtime controller does not implement V2ToolController")
	}
	signal := tool.NewWorkerSelfStop()
	ctx := tool.WithWorkerSelfStop(context.Background(), signal)
	if _, err := worker.InterruptAgent(ctx, &agent.InterruptAgentArgs{Target: "worker", Stop: true}); err != nil {
		t.Fatalf("worker self stop error = %v", err)
	}
	if !signal.Requested() || !signal.StopsFollowUp() {
		t.Fatalf("signal = requested:%v stops:%v, want the attempt's self-stop", signal.Requested(), signal.StopsFollowUp())
	}
	// Rust #65061: the V2 interrupt tool never self-stops, so a V3 worker
	// targeting itself without `stop_agent` keeps the refusal.
	interruptSignal := tool.NewWorkerSelfStop()
	if _, err := worker.InterruptAgent(tool.WithWorkerSelfStop(context.Background(), interruptSignal), &agent.InterruptAgentArgs{Target: "worker"}); err == nil || !strings.Contains(err.Error(), "cannot interrupt itself") {
		t.Fatalf("V3 interrupt_agent self target error = %v, want the ordinary refusal", err)
	}
	if interruptSignal.Requested() {
		t.Fatal("V3 interrupt_agent recorded a self-stop")
	}

	root, ok := newRuntimeAgentControllerForTurn(router, "root", "root-turn", "root-turn", "delegated", "", cwd, 8, agent.VersionV3, nil).(agent.V2ToolController)
	if !ok {
		t.Fatal("root runtime controller does not implement V2ToolController")
	}
	rootSignal := tool.NewWorkerSelfStop()
	if _, err := root.InterruptAgent(tool.WithWorkerSelfStop(context.Background(), rootSignal), &agent.InterruptAgentArgs{Target: "root"}); err == nil || !strings.Contains(err.Error(), "root is not a spawned agent") {
		t.Fatalf("root self stop error = %v, want the root refusal", err)
	}
	if rootSignal.Requested() {
		t.Fatal("root recorded a self-stop")
	}

	v2Worker, ok := newRuntimeAgentControllerForTurn(router, "worker", "worker-turn", "root-turn", "delegated", "", cwd, 8, agent.VersionV2, nil).(agent.V2ToolController)
	if !ok {
		t.Fatal("V2 runtime controller does not implement V2ToolController")
	}
	v2Signal := tool.NewWorkerSelfStop()
	if _, err := v2Worker.InterruptAgent(tool.WithWorkerSelfStop(context.Background(), v2Signal), &agent.InterruptAgentArgs{Target: "worker", Stop: true}); err == nil || !strings.Contains(err.Error(), "stop_agent requires a V3 worker") {
		t.Fatalf("V2 self stop error = %v, want the worker-only refusal", err)
	}
	if v2Signal.Requested() {
		t.Fatal("V2 session recorded a self-stop")
	}

	noSignal := tool.NewWorkerSelfStop()
	if _, err := worker.InterruptAgent(context.Background(), &agent.InterruptAgentArgs{Target: "worker"}); err == nil || !strings.Contains(err.Error(), "cannot interrupt itself") {
		t.Fatalf("self stop without a V3 attempt error = %v, want the ordinary refusal", err)
	}
	if noSignal.Requested() {
		t.Fatal("unattached signal recorded a stop")
	}
}
