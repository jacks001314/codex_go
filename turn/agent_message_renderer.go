package turn

import (
	"context"
	"strconv"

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

// renderedAgentMessageResult records the outcome of rendering one completed
// agent message at the stream boundary. attempted is true even when the
// renderer fails or returns nil so the post-loop projection does not invoke
// it a second time.
type renderedAgentMessageResult struct {
	attempted bool
	rendering *protocol.RenderedAgentMessage
}

// renderAgentMessage mirrors Rust #69546's cancellation-aware renderer call:
// an absent renderer or an already-cancelled step returns no rendering, and
// an error or nil result leaves Rendering unset. The renderer receives a
// shallow copy so it cannot mutate the original source item.
func renderAgentMessage(ctx context.Context, item *model.AgentItem) *protocol.RenderedAgentMessage {
	if item == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	item.Rendering = nil
	renderer := AgentMessageRendererFromContext(ctx)
	if renderer == nil || renderer.Render == nil || ctx.Err() != nil {
		return nil
	}
	input := *item
	type renderResult struct {
		rendered *protocol.RenderedAgentMessage
		err      error
	}
	resultCh := make(chan renderResult, 1)
	go func() {
		rendered, err := renderer.Render(ctx, &input)
		resultCh <- renderResult{rendered: rendered, err: err}
	}()
	select {
	case result := <-resultCh:
		if result.err != nil || ctx.Err() != nil {
			return nil
		}
		return result.rendered
	case <-ctx.Done():
		return nil
	}
}

// renderCompletedAgentMessage records an attempt even when the renderer
// returns no output, so the post-loop projection does not render the same
// message a second time.
func renderCompletedAgentMessage(ctx context.Context, item *model.AgentItem, result *renderedAgentMessageResult) {
	if item == nil {
		return
	}
	if result != nil {
		result.attempted = true
	}
	rendered := renderAgentMessage(ctx, item)
	item.Rendering = rendered.Clone()
	if result != nil {
		result.rendering = rendered.Clone()
	}
}

// applyRenderedAgentMessage restores a stream-boundary rendering onto the
// accepted response item without touching its source text or format.
func applyRenderedAgentMessage(item *model.AgentItem, result renderedAgentMessageResult) {
	if item == nil || !result.attempted {
		return
	}
	item.Rendering = result.rendering.Clone()
}

// responseAgentMessageRenderKey identifies a response item for matching the
// stream-boundary rendering outcome back to the accumulated response.
func responseAgentMessageRenderKey(item *model.AgentItem, index int) string {
	if item == nil {
		return ""
	}
	id := item.ID
	if id == "" {
		id = item.CallID
	}
	if id != "" {
		return id
	}
	return "index:" + strconv.Itoa(index)
}

// renderResponseAgentMessages applies stream-boundary outcomes to the accepted
// response and renders messages that arrived only through response.completed.
func renderResponseAgentMessages(ctx context.Context, response *model.AgentResponse, renderedAtStream map[string]renderedAgentMessageResult) {
	if response == nil {
		return
	}
	agentIndex := 0
	for i := range response.Items {
		item := &response.Items[i]
		if !agentMessageAgentItem(item) {
			continue
		}
		key := responseAgentMessageRenderKey(item, agentIndex)
		agentIndex++
		if result, ok := renderedAtStream[key]; ok {
			applyRenderedAgentMessage(item, result)
			continue
		}
		if ctx != nil && ctx.Err() != nil {
			item.Rendering = nil
			continue
		}
		item.Rendering = renderAgentMessage(ctx, item)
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
