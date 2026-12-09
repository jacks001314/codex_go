package agent

import (
	"context"

	"codex_go/tool"
)

// ListAgentModelsToolName mirrors Rust LIST_AGENT_MODELS_TOOL_NAME
// (codex-rs/core/src/tools/handlers/list_agent_models.rs).
const ListAgentModelsToolName = "list_agent_models"

// listAgentModelsExecutor exposes the current spawn choices without embedding
// them in the tool schema (Rust #66478). The listing itself comes from the
// caller because the model catalog lives outside this package.
type listAgentModelsExecutor struct {
	exposure tool.Exposure
	listing  func() string
}

func (e *listAgentModelsExecutor) Spec() tool.Spec {
	spec := tool.Spec{
		Name: tool.PlainName(ListAgentModelsToolName),
		Description: "List currently available spawn_agent models, descriptions, " +
			"supported reasoning efforts, defaults, and any selectable service " +
			"tiers. No arguments.",
		Exposure:    e.exposure,
		InputSchema: multiAgentObjectSchema(map[string]any{}, nil),
		// Rust ListAgentModelsHandler supports parallel tool calls.
		Parallel: true,
	}
	if spec.Exposure == "" {
		spec.Exposure = tool.ExposureModelVisible
	}
	return spec
}

func (e *listAgentModelsExecutor) Execute(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	if invocation == nil || invocation.Payload.Kind != tool.PayloadFunction {
		return nil, tool.RespondToModel("list_agent_models received unsupported payload")
	}
	var args struct{}
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, tool.RespondToModel(err.Error())
	}
	body := ""
	if e.listing != nil {
		body = e.listing()
	}
	return &tool.Output{Success: true, Body: body, Data: map[string]any{"result": body}, LogPreview: body}, nil
}
