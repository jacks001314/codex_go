package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/agent"
	"codex_go/telemetry"
	"codex_go/turn"
)

// Rust #65061: `stop_agent` replaces `interrupt_agent` for V3 and reports only
// after the stopped turn released its execution slot, while `interrupt_agent`
// keeps returning without waiting.
func TestRuntimeAgentV3StopWaitsForSlotReleaseLikeRust(t *testing.T) {
	router, cwd := newAgentSendRequestTestRouter(t)
	sink := &subagentLifecycleRecordingSink{}
	router.services.TurnMetrics = sink

	controller, ok := newRuntimeAgentControllerForTurn(router, "root", "root-turn", "root-turn", "delegated", "", cwd, 8, agent.VersionV3, nil).(agent.V2ToolController)
	if !ok {
		t.Fatal("runtime controller does not implement V2ToolController")
	}

	registerTurn := func(turnID string) {
		t.Helper()
		if err := router.threads.RegisterTurn("worker", turnID, nil, time.Now().UnixMilli(), nil); err != nil {
			t.Fatalf("RegisterTurn(%s) error = %v", turnID, err)
		}
		interrupt := turn.NewSamplingInterrupt(turnID)
		if _, err := interrupt.Register(context.Background(), turnID, nil); err != nil {
			t.Fatalf("Register(%s) error = %v", turnID, err)
		}
		if !router.threads.UpdateTurn("worker", turnID, func(active *activeRuntimeTurn) {
			active.SamplingInterrupt = interrupt
		}) {
			t.Fatalf("turn %s was not registered", turnID)
		}
	}

	registerTurn("turn-stop")
	stopped := make(chan error, 1)
	go func() {
		_, err := controller.InterruptAgent(context.Background(), &agent.InterruptAgentArgs{Target: "worker", Stop: true})
		stopped <- err
	}()
	select {
	case err := <-stopped:
		t.Fatalf("stop_agent returned before the slot was released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	router.threads.ConsumeTurn("worker", "turn-stop", true)
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("stop_agent error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop_agent did not observe the released slot")
	}
	if got := sink.count(telemetry.MultiAgentStopAcceptedMetric, func(tags map[string]string) bool {
		return tags["action"] == telemetry.SubagentStopActionStop &&
			tags["caller"] == telemetry.SubagentStopCallerRoot &&
			tags["previous_status"] == string(agent.AgentMessageStatusRunning)
	}); got != 1 {
		t.Fatalf("stop counter = %d, want one stop accepted for a running worker", got)
	}

	// A message may resume the worker, so the slot itself is what stop waits
	// for, not an idle worker.
	registerTurn("turn-interrupt")
	interrupted := make(chan error, 1)
	go func() {
		_, err := controller.InterruptAgent(context.Background(), &agent.InterruptAgentArgs{Target: "worker"})
		interrupted <- err
	}()
	select {
	case err := <-interrupted:
		if err != nil {
			t.Fatalf("interrupt_agent error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("interrupt_agent waited for the turn to end")
	}
	router.threads.ConsumeTurn("worker", "turn-interrupt", true)
	if got := sink.count(telemetry.MultiAgentStopAcceptedMetric, func(tags map[string]string) bool {
		return tags["action"] == telemetry.SubagentStopActionInterrupt
	}); got != 1 {
		t.Fatalf("interrupt counter = %d, want one interrupt accepted", got)
	}
}
