package turn

import (
	"context"
	"errors"
	"testing"
	"time"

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

// TestAgentMessageRendererRunsOnCompletionLikeRust mirrors Rust #69546: the
// selected renderer runs when an agent message completes, its display output
// reaches the completed stream item and final response, and the source text
// and renderer format remain unchanged.
func TestAgentMessageRendererRunsOnCompletionLikeRust(t *testing.T) {
	markdown := "**hello**"
	var calls int
	renderer := &AgentMessageRenderer{
		Format: protocol.AgentMessageFormatIntelligentUI,
		Render: func(_ context.Context, item *model.AgentItem) (*protocol.RenderedAgentMessage, error) {
			calls++
			if item.Text != "hello" || item.ContentFormat == nil {
				t.Errorf("renderer input = %#v", item)
				return nil, errors.New("renderer input mismatch")
			}
			return &protocol.RenderedAgentMessage{Markdown: &markdown}, nil
		},
	}
	agent := &rendererLoopAgent{}
	loop := NewAgentLoop(&AgentLoopOptions{Agent: agent})
	var done *model.ResponsesStreamEvent
	result, err := loop.Run(context.Background(), &AgentLoopRequest{
		Prompt: "say hello",
		Model:  "gpt-test",
		SamplingStepContext: func(ctx context.Context, _, _ string) context.Context {
			return WithAgentMessageRenderer(ctx, renderer)
		},
		StreamHandler: func(event *model.ResponsesStreamEvent) {
			if event.Kind == model.ResponsesStreamEventOutputDone {
				done = event
			}
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if calls != 1 {
		t.Fatalf("renderer calls = %d, want 1", calls)
	}
	if done == nil || done.Item == nil || done.Item.Rendering == nil || done.Item.Rendering.Markdown == nil || *done.Item.Rendering.Markdown != markdown {
		t.Fatalf("completed stream item = %#v", done)
	}
	if done.Item.Text != "hello" || done.Item.ContentFormat == nil || *done.Item.ContentFormat != protocol.AgentMessageFormatIntelligentUI {
		t.Fatalf("completed stream source/format = %#v", done.Item)
	}
	if result.Response == nil || len(result.Response.Items) != 1 {
		t.Fatalf("response = %#v", result.Response)
	}
	item := result.Response.Items[0]
	if item.Text != "hello" || item.ContentFormat == nil || *item.ContentFormat != protocol.AgentMessageFormatIntelligentUI {
		t.Fatalf("final source/format = %#v", item)
	}
	if item.Rendering == nil || item.Rendering.Markdown == nil || *item.Rendering.Markdown != markdown {
		t.Fatalf("final rendering = %#v", item.Rendering)
	}
}

// TestAgentMessageRendererFailureAndNilLeaveRenderingUnsetLikeRust mirrors
// Rust #69546: errors are ignored and leave Rendering unset while preserving
// the original source and format.
func TestAgentMessageRendererFailureAndNilLeaveRenderingUnsetLikeRust(t *testing.T) {
	for name, render := range map[string]func(context.Context, *model.AgentItem) (*protocol.RenderedAgentMessage, error){
		"error": func(context.Context, *model.AgentItem) (*protocol.RenderedAgentMessage, error) {
			return nil, errors.New("render failed")
		},
		"nil": func(context.Context, *model.AgentItem) (*protocol.RenderedAgentMessage, error) {
			return nil, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			renderer := &AgentMessageRenderer{Format: protocol.AgentMessageFormatIntelligentUI, Render: render}
			agent := &rendererLoopAgent{}
			result, err := NewAgentLoop(&AgentLoopOptions{Agent: agent}).Run(context.Background(), &AgentLoopRequest{
				Model: "gpt-test",
				SamplingStepContext: func(ctx context.Context, _, _ string) context.Context {
					return WithAgentMessageRenderer(ctx, renderer)
				},
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			item := result.Response.Items[0]
			if item.Rendering != nil {
				t.Fatalf("rendering = %#v, want nil", item.Rendering)
			}
			if item.Text != "hello" || item.ContentFormat == nil || *item.ContentFormat != protocol.AgentMessageFormatIntelligentUI {
				t.Fatalf("source/format = %#v", item)
			}
		})
	}
}

// TestAgentMessageRendererInterruptPreservesCompletedSourceLikeRust mirrors
// Rust #69546: interrupting during a pending render stops waiting promptly and
// still emits the original source and format without a rendering.
func TestAgentMessageRendererInterruptPreservesCompletedSourceLikeRust(t *testing.T) {
	stop := NewSamplingInterrupt("turn")
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	renderer := &AgentMessageRenderer{
		Format: protocol.AgentMessageFormatIntelligentUI,
		Render: func(context.Context, *model.AgentItem) (*protocol.RenderedAgentMessage, error) {
			stop.Request()
			<-release
			return &protocol.RenderedAgentMessage{}, nil
		},
	}
	runner := boundaryTestRunner(func(_ context.Context, req *model.AgentRequest) (*model.AgentResponse, error) {
		item := &model.AgentItem{ID: "answer", Type: "agent_message", Text: "original"}
		req.StreamHandler(&model.ResponsesStreamEvent{Kind: model.ResponsesStreamEventOutputAdded, ItemID: "answer", Item: item})
		req.StreamHandler(&model.ResponsesStreamEvent{Kind: model.ResponsesStreamEventOutputDone, ItemID: "answer", Item: item})
		return &model.AgentResponse{Items: []model.AgentItem{*item}}, nil
	})
	done := make(chan *AgentLoopResult, 1)
	go func() {
		result, err := NewAgentLoop(&AgentLoopOptions{Agent: runner}).Run(context.Background(), &AgentLoopRequest{
			TurnID:            "turn",
			SamplingInterrupt: stop,
			SamplingStepContext: func(ctx context.Context, _, _ string) context.Context {
				return WithAgentMessageRenderer(ctx, renderer)
			},
		})
		if err != nil {
			t.Errorf("Run() error = %v", err)
			done <- nil
			return
		}
		done <- result
	}()
	select {
	case result := <-done:
		if result == nil || !result.SamplingInterrupted || result.Response == nil || len(result.Response.Items) != 1 {
			t.Fatalf("result = %#v", result)
		}
		item := result.Response.Items[0]
		if item.Text != "original" || item.ContentFormat == nil || *item.ContentFormat != protocol.AgentMessageFormatIntelligentUI || item.Rendering != nil {
			t.Fatalf("interrupted completion = %#v", item)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("interrupt did not stop the pending render")
	}
}
