package turn

// environment_info exposes one selected environment's facts when the active
// model defers environment context (Rust #68048).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"codex_go/tool"
)

const environmentInfoToolName = "environment_info"

func registerEnvironmentInfoTool(registry *tool.Registry, options *ToolRegistryOptions) error {
	if registry == nil || options == nil || !options.DeferEnvironmentContext || options.EnvironmentInfo == nil {
		return nil
	}
	spec := tool.Spec{
		Name:         tool.PlainName(environmentInfoToolName),
		Description:  "Returns the environment's status, cwd, shell and permissions.",
		InputSchema:  environmentInfoInputSchema(),
		OutputSchema: environmentInfoOutputSchema(),
		Parallel:     true,
	}
	return registry.Register(tool.NewExecutorFunc(spec, func(_ context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		if invocation == nil {
			return nil, fmt.Errorf("%w: environment_info invocation is nil", tool.ErrToolInvalidCall)
		}
		if invocation.Payload.Kind != tool.PayloadFunction {
			return nil, tool.Fatal("environment_info requires function arguments")
		}
		var args struct {
			EnvironmentID string `json:"environment_id"`
		}
		if err := json.Unmarshal([]byte(invocation.Payload.Arguments), &args); err != nil {
			return nil, tool.RespondToModel("environment_id is required")
		}
		environmentID := strings.TrimSpace(args.EnvironmentID)
		if environmentID == "" {
			return nil, tool.RespondToModel("environment_id is required")
		}
		info, ok := options.EnvironmentInfo(environmentID)
		if !ok {
			return nil, tool.RespondToModel(fmt.Sprintf("unknown turn environment id `%s`", environmentID))
		}
		encoded, err := json.Marshal(info)
		if err != nil {
			return nil, tool.Fatal(fmt.Sprintf("failed to serialize environment info: %v", err))
		}
		return &tool.Output{Success: true, Body: string(encoded), Data: info}, nil
	}))
}

func environmentInfoInputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"environment_id": map[string]any{"type": "string"},
		},
		"required": []string{"environment_id"},
	}
}

func environmentInfoOutputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"id":     map[string]any{"type": "string"},
			"status": map[string]any{"type": "string"},
			"cwd":    map[string]any{"type": "string"},
			"shell":  map[string]any{"type": "string"},
			"error":  map[string]any{"type": "string"},
			"network": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"access": map[string]any{"type": "string"},
				},
			},
		},
		"required": []string{"id", "status", "cwd"},
	}
}
