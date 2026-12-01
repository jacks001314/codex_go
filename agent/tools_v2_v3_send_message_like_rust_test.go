package agent

import (
	"context"
	"testing"

	"codex_go/tool"
)

type wakeCapturingSendController struct {
	*MemoryToolController
	calls     int
	wakeFlags []bool
}

func (c *wakeCapturingSendController) SendMessage(_ context.Context, args *SendMessageArgs) error {
	c.calls++
	c.wakeFlags = append(c.wakeFlags, args.WakeWorker)
	return nil
}

// Rust #64750/#65061: the V3 child-management set is send_message, stop_agent
// and list_agents, so followup_task disappears and stop_agent replaces
// interrupt_agent while V2 keeps the original set.
func TestMultiAgentV3ToolSetDropsFollowupTaskLikeRust(t *testing.T) {
	for _, test := range []struct {
		version       MultiAgentVersion
		wantFollowup  bool
		wantInterrupt bool
		wantStop      bool
	}{
		{version: VersionV2, wantFollowup: true, wantInterrupt: true},
		{version: VersionV3, wantStop: true},
	} {
		t.Run(string(test.version), func(t *testing.T) {
			registry := tool.NewRegistry()
			if err := RegisterMultiAgentHandlersWithOptions(registry, &MultiAgentHandlerOptions{
				Controller: NewMemoryToolController(), Version: test.version, Namespace: MultiAgentV2Namespace,
			}); err != nil {
				t.Fatalf("RegisterMultiAgentHandlersWithOptions() error = %v", err)
			}
			for _, name := range []string{"spawn_agent", "send_message", "wait_agent", "list_agents"} {
				if _, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, name)); !ok {
					t.Fatalf("%s.%s must be exposed for %s", MultiAgentV2Namespace, name, test.version)
				}
			}
			if _, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, "followup_task")); ok != test.wantFollowup {
				t.Fatalf("followup_task exposed = %v, want %v for %s", ok, test.wantFollowup, test.version)
			}
			if _, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, "interrupt_agent")); ok != test.wantInterrupt {
				t.Fatalf("interrupt_agent exposed = %v, want %v for %s", ok, test.wantInterrupt, test.version)
			}
			if _, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, "stop_agent")); ok != test.wantStop {
				t.Fatalf("stop_agent exposed = %v, want %v for %s", ok, test.wantStop, test.version)
			}
		})
	}
}

// The V3 description states that an idle worker resumes its conversation and
// that /root keeps its own wake policy; V2 keeps the queue-only text.
func TestMultiAgentV3SendMessageDescriptionLikeRust(t *testing.T) {
	describe := func(version MultiAgentVersion) string {
		t.Helper()
		registry := tool.NewRegistry()
		if err := RegisterMultiAgentHandlersWithOptions(registry, &MultiAgentHandlerOptions{
			Controller: NewMemoryToolController(), Version: version, Namespace: MultiAgentV2Namespace,
		}); err != nil {
			t.Fatalf("RegisterMultiAgentHandlersWithOptions() error = %v", err)
		}
		executor, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, "send_message"))
		if !ok {
			t.Fatal("send_message was not registered")
		}
		return executor.Spec().Description
	}
	if got := describe(VersionV3); got != multiAgentV3SendMessageDescription {
		t.Fatalf("V3 send_message description = %q, want %q", got, multiAgentV3SendMessageDescription)
	}
	if got := describe(VersionV2); got != "Send a message to an existing agent. The message will be delivered promptly. Does not trigger a new turn." {
		t.Fatalf("V2 send_message description = %q, want the queue-only text", got)
	}
}

// A V3 send_message asks the controller for the wake-worker delivery, while V2
// keeps queue-only delivery, so an idle worker resumes only under V3.
func TestMultiAgentV3SendMessageRequestsWakeWorkerLikeRust(t *testing.T) {
	for _, test := range []struct {
		version  MultiAgentVersion
		wantWake bool
	}{
		{version: VersionV2, wantWake: false},
		{version: VersionV3, wantWake: true},
	} {
		t.Run(string(test.version), func(t *testing.T) {
			controller := &wakeCapturingSendController{MemoryToolController: NewMemoryToolController()}
			registry := tool.NewRegistry()
			if err := RegisterMultiAgentHandlersWithOptions(registry, &MultiAgentHandlerOptions{
				Controller: controller, Version: test.version, Namespace: MultiAgentV2Namespace,
			}); err != nil {
				t.Fatalf("RegisterMultiAgentHandlersWithOptions() error = %v", err)
			}
			executor, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, "send_message"))
			if !ok {
				t.Fatal("send_message was not registered")
			}
			if _, err := executor.Execute(context.Background(), &tool.Invocation{
				Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"target":"worker","message":"keep going"}`},
			}); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if controller.calls != 1 || len(controller.wakeFlags) != 1 {
				t.Fatalf("SendMessage calls = %d, flags = %v", controller.calls, controller.wakeFlags)
			}
			if controller.wakeFlags[0] != test.wantWake {
				t.Fatalf("WakeWorker = %v, want %v for %s", controller.wakeFlags[0], test.wantWake, test.version)
			}
		})
	}
}
