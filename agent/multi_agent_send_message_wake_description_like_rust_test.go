package agent

import (
	"strings"
	"testing"

	"codex_go/tool"
)

// Rust #67139 gives the V2 send_message description the configured wake
// behavior only when `wake_on_agent_messages` is enabled. The catalog override
// keeps priority, and V3 keeps its own delivery description.
func TestMultiAgentV2SendMessageDescribesWakeBehaviorLikeRust(t *testing.T) {
	const (
		bundledV2 = "Send a message to an existing agent. The message will be delivered promptly. Does not trigger a new turn."
		wakeV2    = "Send a message to an existing agent. The message is delivered promptly and can wake an idle root if configured. Use followup_task to start a turn on an idle worker."
	)
	sendMessageDescription := func(t *testing.T, options *MultiAgentHandlerOptions) string {
		t.Helper()
		if options.Controller == nil {
			options.Controller = &limitV2Controller{MemoryToolController: NewMemoryToolController()}
		}
		if options.Exposure == "" {
			options.Exposure = tool.ExposureModelVisible
		}
		if options.Namespace == "" {
			options.Namespace = MultiAgentV2Namespace
		}
		registry := tool.NewRegistry()
		if err := RegisterMultiAgentHandlersWithOptions(registry, options); err != nil {
			t.Fatalf("RegisterMultiAgentHandlersWithOptions() error = %v", err)
		}
		spec, ok := registry.Lookup(tool.NamespacedName(MultiAgentV2Namespace, "send_message"))
		if !ok {
			t.Fatalf("send_message was not registered")
		}
		return spec.Spec().Description
	}

	if got := sendMessageDescription(t, &MultiAgentHandlerOptions{Version: VersionV2}); got != bundledV2 {
		t.Fatalf("send_message description without wake = %q, want %q", got, bundledV2)
	}
	if got := sendMessageDescription(t, &MultiAgentHandlerOptions{Version: VersionV2, WakeOnAgentMessages: true}); got != wakeV2 {
		t.Fatalf("send_message description with wake = %q, want %q", got, wakeV2)
	}
	// The wake text names the queue-only path, so the disabled default must keep
	// the promise that a message does not start a turn.
	if got := sendMessageDescription(t, &MultiAgentHandlerOptions{Version: VersionV2}); strings.Contains(got, "followup_task") {
		t.Fatalf("send_message description without wake = %q, want no followup_task guidance", got)
	}

	override := "Catalog send_message description."
	got := sendMessageDescription(t, &MultiAgentHandlerOptions{
		Version:             VersionV2,
		WakeOnAgentMessages: true,
		ToolOverrides:       map[string]MultiAgentToolOverride{"send_message": {Description: &override}},
	})
	if got != override {
		t.Fatalf("send_message catalog override = %q, want %q", got, override)
	}

	// V3 selects its own description; enabling the wake feature does not replace
	// the delivery rules it documents.
	if got := sendMessageDescription(t, &MultiAgentHandlerOptions{Version: VersionV3, WakeOnAgentMessages: true}); got != multiAgentV3SendMessageDescription {
		t.Fatalf("V3 send_message description = %q, want %q", got, multiAgentV3SendMessageDescription)
	}

	// The flag belongs to send_message alone.
	registry := tool.NewRegistry()
	if err := RegisterMultiAgentHandlersWithOptions(registry, &MultiAgentHandlerOptions{
		Controller:          &limitV2Controller{MemoryToolController: NewMemoryToolController()},
		Version:             VersionV2,
		Exposure:            tool.ExposureModelVisible,
		Namespace:           MultiAgentV2Namespace,
		WakeOnAgentMessages: true,
	}); err != nil {
		t.Fatalf("RegisterMultiAgentHandlersWithOptions() error = %v", err)
	}
	plain := tool.NewRegistry()
	if err := RegisterMultiAgentHandlersWithOptions(plain, &MultiAgentHandlerOptions{
		Controller: &limitV2Controller{MemoryToolController: NewMemoryToolController()},
		Version:    VersionV2,
		Exposure:   tool.ExposureModelVisible,
		Namespace:  MultiAgentV2Namespace,
	}); err != nil {
		t.Fatalf("RegisterMultiAgentHandlersWithOptions() error = %v", err)
	}
	for _, name := range []string{"spawn_agent", "followup_task", "wait_agent", "interrupt_agent", "list_agents"} {
		toolName := tool.NamespacedName(MultiAgentV2Namespace, name)
		wakeSpec, ok := registry.Lookup(toolName)
		if !ok {
			t.Fatalf("%s was not registered", name)
		}
		plainSpec, ok := plain.Lookup(toolName)
		if !ok {
			t.Fatalf("%s was not registered", name)
		}
		if wakeSpec.Spec().Description != plainSpec.Spec().Description {
			t.Fatalf("%s description changed with the wake feature: %q != %q", name, wakeSpec.Spec().Description, plainSpec.Spec().Description)
		}
	}
}
