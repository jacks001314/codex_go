package agent

import (
	"context"
	"testing"

	"codex_go/tool"
)

type stopCapturingController struct {
	*MemoryToolController
	stops []bool
}

func (c *stopCapturingController) InterruptAgent(ctx context.Context, args *InterruptAgentArgs) (*InterruptAgentResult, error) {
	c.stops = append(c.stops, args.Stop)
	return c.MemoryToolController.InterruptAgent(ctx, args)
}

// TestMultiAgentV3StopAgentLikeRust pins Rust #65061: V3 exposes stop_agent
// instead of interrupt_agent, the spec carries the stop contract, and a
// successful stop reports empty text because the tool has no structured output.
func TestMultiAgentV3StopAgentLikeRust(t *testing.T) {
	controller := &stopCapturingController{MemoryToolController: NewMemoryToolController()}
	registry := tool.NewRegistry()
	if err := RegisterMultiAgentHandlersWithOptions(registry, &MultiAgentHandlerOptions{
		Controller: controller, Version: VersionV3, Namespace: MultiAgentV2Namespace,
	}); err != nil {
		t.Fatalf("RegisterMultiAgentHandlersWithOptions() error = %v", err)
	}
	executor, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, "stop_agent"))
	if !ok {
		t.Fatal("stop_agent was not registered for V3")
	}
	if _, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, "interrupt_agent")); ok {
		t.Fatal("V3 kept interrupt_agent alongside stop_agent")
	}
	wantDescription := "Stop a worker's current turn and release its slot. A message resumes the worker. " +
		"If one is already queued, the worker can reclaim the slot immediately. Target your own path to " +
		"finish after this batch unless new input is waiting or a send failed."
	spec := executor.Spec()
	if spec.Description != wantDescription {
		t.Fatalf("stop_agent description = %q, want %q", spec.Description, wantDescription)
	}
	properties, _ := spec.InputSchema["properties"].(map[string]any)
	target, _ := properties["target"].(map[string]any)
	if got := target["description"]; got != "Relative or canonical task name of the worker to stop." {
		t.Fatalf("target description = %v", got)
	}
	if spec.OutputSchema != nil {
		t.Fatalf("stop_agent output schema = %#v, want none", spec.OutputSchema)
	}

	output, err := executor.Execute(context.Background(), &tool.Invocation{
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"target":"worker"}`},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !output.Success || output.Body != "" {
		t.Fatalf("stop output success=%v body=%q, want an empty success", output.Success, output.Body)
	}
	if len(controller.stops) != 1 || !controller.stops[0] {
		t.Fatalf("stop flags = %#v, want one stop request", controller.stops)
	}

	if _, err := executor.Execute(context.Background(), &tool.Invocation{
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
	}); err == nil {
		t.Fatal("stop_agent accepted an empty target")
	}
	if len(controller.stops) != 1 {
		t.Fatalf("stop flags = %#v, want the rejected call not to reach the controller", controller.stops)
	}
}
