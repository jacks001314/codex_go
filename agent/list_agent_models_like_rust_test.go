package agent

import (
	"context"
	"encoding/json"
	"testing"

	"codex_go/tool"
)

// TestListAgentModelsRegistrationAndOutputLikeRust covers Rust #66478: the
// catalog lookup is a plain `list_agent_models` tool with no arguments. A V1
// tree registers it whenever the caller enables the lookup, while a V2 tree
// also requires the spawn model overrides to be exposed.
func TestListAgentModelsRegistrationAndOutputLikeRust(t *testing.T) {
	listing := "Available model overrides (optional; inherited parent model is preferred):\n- `gpt-5.1-codex`: fast."
	controller := &limitV2Controller{MemoryToolController: NewMemoryToolController()}

	register := func(t *testing.T, options *MultiAgentHandlerOptions) *tool.Registry {
		t.Helper()
		registry := tool.NewRegistry()
		options.Controller = controller
		if err := RegisterMultiAgentHandlersWithOptions(registry, options); err != nil {
			t.Fatalf("RegisterMultiAgentHandlersWithOptions() error = %v", err)
		}
		return registry
	}

	t.Run("v1 lookup registers the plain tool", func(t *testing.T) {
		registry := register(t, &MultiAgentHandlerOptions{ListAgentModels: func() string { return listing }})
		executor, ok := registry.Lookup(tool.PlainName(ListAgentModelsToolName))
		if !ok {
			t.Fatal("list_agent_models was not registered for a V1 tree")
		}
		spec := executor.Spec()
		if spec.Name.Name != ListAgentModelsToolName {
			t.Fatalf("tool name = %q, want %q", spec.Name.Name, ListAgentModelsToolName)
		}
		if !spec.Parallel {
			t.Fatal("list_agent_models must support parallel calls")
		}
		properties, _ := spec.InputSchema["properties"].(map[string]any)
		if len(properties) != 0 {
			t.Fatalf("parameters = %#v, want an argument-free object", spec.InputSchema)
		}
		if required, present := spec.InputSchema["required"]; present {
			t.Fatalf("required = %#v, want no required list", required)
		}
		output, err := executor.Execute(context.Background(), &tool.Invocation{
			Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: "{}"},
		})
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if !output.Success || output.Body != listing {
			t.Fatalf("output = %#v, want the current listing", output)
		}
	})

	t.Run("lookup disabled registers nothing", func(t *testing.T) {
		registry := register(t, &MultiAgentHandlerOptions{})
		if _, ok := registry.Lookup(tool.PlainName(ListAgentModelsToolName)); ok {
			t.Fatal("list_agent_models must stay unavailable without the lookup callback")
		}
	})

	t.Run("v2 requires exposed spawn overrides", func(t *testing.T) {
		hidden := register(t, &MultiAgentHandlerOptions{
			Version:         VersionV2,
			Namespace:       MultiAgentV2Namespace,
			ListAgentModels: func() string { return listing },
		})
		if _, ok := hidden.Lookup(tool.PlainName(ListAgentModelsToolName)); ok {
			t.Fatal("list_agent_models must stay hidden when spawn overrides are hidden")
		}
		exposed := register(t, &MultiAgentHandlerOptions{
			Version:                   VersionV2,
			Namespace:                 MultiAgentV2Namespace,
			ExposeSpawnModelOverrides: true,
			ListAgentModels:           func() string { return listing },
		})
		executor, ok := exposed.Lookup(tool.PlainName(ListAgentModelsToolName))
		if !ok {
			t.Fatal("list_agent_models was not registered for a V2 tree with exposed overrides")
		}
		payload, err := json.Marshal(map[string]any{})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		output, err := executor.Execute(context.Background(), &tool.Invocation{
			Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: string(payload)},
		})
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if output.Body != listing {
			t.Fatalf("Body = %q, want the current listing", output.Body)
		}
	})
}
