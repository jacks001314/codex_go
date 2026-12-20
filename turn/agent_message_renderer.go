package turn

import (
	"context"

	"codex_go/model"
	"codex_go/protocol"
)

// AgentMessageRenderer mirrors Rust `codex_extension_api::AgentMessageRenderer`
// (Rust #69525). An extension selects a renderer for the step before sampling;
// the step labels streamed assistant text and completed messages with its
// format and stores the rendering alongside the completed message without
// changing the text sent back to the model.
type AgentMessageRenderer struct {
	// Format labels the step's streamed assistant text deltas and completed
	// agent message items.
	Format protocol.AgentMessageFormat
	// Render produces optional display outputs for a completed message.
	// Either output can succeed independently and neither is part of the
	// model input.
	Render func(context.Context, *model.AgentItem) (*protocol.RenderedAgentMessage, error)
}

type agentMessageRendererKey struct{}

// WithAgentMessageRenderer attaches the step's selected renderer to ctx. A nil
// renderer leaves the step untagged.
func WithAgentMessageRenderer(ctx context.Context, renderer *AgentMessageRenderer) context.Context {
	if ctx == nil || renderer == nil {
		return ctx
	}
	return context.WithValue(ctx, agentMessageRendererKey{}, renderer)
}

// AgentMessageRendererFromContext returns the renderer selected for the step.
func AgentMessageRendererFromContext(ctx context.Context) *AgentMessageRenderer {
	if ctx == nil {
		return nil
	}
	renderer, _ := ctx.Value(agentMessageRendererKey{}).(*AgentMessageRenderer)
	return renderer
}

// AgentMessageRendererFormat returns the renderer format selected for the step
// (Rust #69525 StepContext::message_renderer_format).
func AgentMessageRendererFormat(ctx context.Context) *protocol.AgentMessageFormat {
	renderer := AgentMessageRendererFromContext(ctx)
	if renderer == nil {
		return nil
	}
	format := renderer.Format
	return &format
}

// labelAgentMessageFormat tags streamed assistant text and completed agent
// messages with the step renderer's format (Rust #69525). Other items keep
// their format unset.
func labelAgentMessageFormat(event *model.ResponsesStreamEvent, format *protocol.AgentMessageFormat) {
	if event == nil || format == nil {
		return
	}
	switch event.Kind {
	case model.ResponsesStreamEventOutputText:
		value := *format
		event.ContentFormat = &value
	case model.ResponsesStreamEventOutputAdded, model.ResponsesStreamEventOutputDone:
		if !agentMessageAgentItem(event.Item) {
			return
		}
		value := *format
		event.Item.ContentFormat = &value
	}
}

// formatAgentMessageItems tags the completed agent message items a sampling
// response returns with the step renderer's format (Rust #69525
// finalize_turn_item). The source text stays unchanged.
func formatAgentMessageItems(response *model.AgentResponse, format *protocol.AgentMessageFormat) {
	if response == nil || format == nil {
		return
	}
	for i := range response.Items {
		if !agentMessageAgentItem(&response.Items[i]) {
			continue
		}
		value := *format
		response.Items[i].ContentFormat = &value
	}
}

func agentMessageAgentItem(item *model.AgentItem) bool {
	if item == nil {
		return false
	}
	switch item.Type {
	case "", "message", "agent_message":
		return true
	default:
		return false
	}
}
