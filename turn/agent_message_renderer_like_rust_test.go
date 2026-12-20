package turn

import (
	"context"
	"testing"

	"codex_go/model"
	"codex_go/protocol"
)

type rendererLoopAgent struct {
	formats []*protocol.AgentMessageFormat
}

func (a *rendererLoopAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.formats = append(a.formats, AgentMessageRendererFormat(ctx))
	if request.StreamHandler != nil {
		request.StreamHandler(&model.ResponsesStreamEvent{
			Kind:   model.ResponsesStreamEventOutputAdded,
			Item:   &model.AgentItem{ID: "msg-1", Type: "agent_message"},
			ItemID: "msg-1",
		})
		request.StreamHandler(&model.ResponsesStreamEvent{
			Kind:   model.ResponsesStreamEventOutputText,
			ItemID: "msg-1",
			Delta:  "hello",
		})
		request.StreamHandler(&model.ResponsesStreamEvent{
			Kind:   model.ResponsesStreamEventOutputDone,
			Item:   &model.AgentItem{ID: "msg-1", Type: "agent_message", Text: "hello"},
			ItemID: "msg-1",
		})
	}
	return &model.AgentResponse{
		ResponseID: "resp-renderer",
		Message:    "hello",
		Items:      []model.AgentItem{{ID: "msg-1", Type: "agent_message", Text: "hello"}},
	}, nil
}

// TestAgentMessageRendererLabelsDeltasAndItemsLikeRust mirrors Rust #69525:
// the renderer selected for a sampling step labels its streamed assistant text
// deltas and completed agent messages with its format, without changing the
// source text sent back to the model.
func TestAgentMessageRendererLabelsDeltasAndItemsLikeRust(t *testing.T) {
	renderer := &AgentMessageRenderer{Format: protocol.AgentMessageFormatIntelligentUI}
	agent := &rendererLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent})
	var events []*model.ResponsesStreamEvent
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "say hello",
		Model:  "gpt-test",
		SamplingStepContext: func(ctx context.Context, _, _ string) context.Context {
			return WithAgentMessageRenderer(ctx, renderer)
		},
		StreamHandler: func(event *model.ResponsesStreamEvent) {
			events = append(events, event)
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.formats) != 1 || agent.formats[0] == nil || *agent.formats[0] != protocol.AgentMessageFormatIntelligentUI {
		t.Fatalf("step renderer formats = %#v", agent.formats)
	}
	if result.Response == nil || len(result.Response.Items) != 1 {
		t.Fatalf("response = %#v", result.Response)
	}
	item := result.Response.Items[0]
	if item.Text != "hello" {
		t.Fatalf("source text = %q, want hello", item.Text)
	}
	if item.ContentFormat == nil || *item.ContentFormat != protocol.AgentMessageFormatIntelligentUI {
		t.Fatalf("completed item format = %#v", item.ContentFormat)
	}

	var sawText, sawStarted, sawDone bool
	for _, event := range events {
		switch event.Kind {
		case model.ResponsesStreamEventOutputText:
			sawText = true
			if event.ContentFormat == nil || *event.ContentFormat != protocol.AgentMessageFormatIntelligentUI {
				t.Fatalf("delta format = %#v", event.ContentFormat)
			}
		case model.ResponsesStreamEventOutputAdded:
			sawStarted = true
			if event.Item == nil || event.Item.ContentFormat == nil || *event.Item.ContentFormat != protocol.AgentMessageFormatIntelligentUI {
				t.Fatalf("started item format = %#v", event.Item)
			}
		case model.ResponsesStreamEventOutputDone:
			sawDone = true
			if event.Item == nil || event.Item.ContentFormat == nil || *event.Item.ContentFormat != protocol.AgentMessageFormatIntelligentUI {
				t.Fatalf("done item format = %#v", event.Item)
			}
		}
	}
	if !sawText || !sawStarted || !sawDone {
		t.Fatalf("stream events = text:%v started:%v done:%v", sawText, sawStarted, sawDone)
	}
}

// TestAgentMessageRendererAbsentLeavesFormatUnsetLikeRust mirrors Rust #69525:
// without a selected renderer nothing labels assistant text or items.
func TestAgentMessageRendererAbsentLeavesFormatUnsetLikeRust(t *testing.T) {
	agent := &rendererLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent})
	var events []*model.ResponsesStreamEvent
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "say hello",
		Model:  "gpt-test",
		StreamHandler: func(event *model.ResponsesStreamEvent) {
			events = append(events, event)
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(agent.formats) != 1 || agent.formats[0] != nil {
		t.Fatalf("step renderer formats = %#v, want nil", agent.formats)
	}
	if result.Response == nil || len(result.Response.Items) != 1 || result.Response.Items[0].ContentFormat != nil {
		t.Fatalf("response items = %#v", result.Response)
	}
	for _, event := range events {
		if event.ContentFormat != nil {
			t.Fatalf("%s event format = %#v, want nil", event.Kind, event.ContentFormat)
		}
		if event.Item != nil && event.Item.ContentFormat != nil {
			t.Fatalf("%s item format = %#v, want nil", event.Kind, event.Item.ContentFormat)
		}
	}
}
