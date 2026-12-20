package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/model"
	"codex_go/protocol"
	"codex_go/session"
	"codex_go/turn"
)

// TestAgentMessageRendererSelectionReachesSamplingStepLikeRust mirrors Rust
// #69525: an extension selects the renderer in the step extension data before
// sampling, and every retry of the sampling request keeps it.
func TestAgentMessageRendererSelectionReachesSamplingStepLikeRust(t *testing.T) {
	const threadID, turnID = "renderer-thread", "renderer-turn"
	router := NewRuntimeRouter(RuntimeServices{})
	if err := router.threads.RegisterTurn(threadID, turnID, nil, 0, &turn.TurnStartParams{ThreadID: threadID}); err != nil {
		t.Fatal(err)
	}
	capture := router.runtimeSamplingStepContext(threadID, turnID)
	if got := turn.AgentMessageRendererFormat(capture(context.Background(), "test-model", "")); got != nil {
		t.Fatalf("unselected format = %#v, want nil", got)
	}

	router.internalHost.turnStore(turnID).SetAgentMessageRenderer(&turn.AgentMessageRenderer{
		Format: protocol.AgentMessageFormatIntelligentUI,
	})
	for attempt := 0; attempt < 2; attempt++ {
		step := capture(context.Background(), "test-model", "")
		format := turn.AgentMessageRendererFormat(step)
		if format == nil || *format != protocol.AgentMessageFormatIntelligentUI {
			t.Fatalf("attempt %d format = %#v", attempt, format)
		}
	}
}

// TestAppServerRemembersRendererFormatFromDeltaLikeRust mirrors Rust #69525:
// the delta carries the format so the app server recognizes it even when it
// missed the message start event.
func TestAppServerRemembersRendererFormatFromDeltaLikeRust(t *testing.T) {
	state := newResponsesStreamNotificationState(false, "turn-1")
	format := protocol.AgentMessageFormatIntelligentUI
	state.rememberAgentContentFormat("msg-1", &format)
	got := state.agentContentFormat("msg-1")
	if got == nil || *got != protocol.AgentMessageFormatIntelligentUI {
		t.Fatalf("remembered format = %#v", got)
	}
	state.rememberAgentContentFormat("msg-1", nil)
	if got := state.agentContentFormat("msg-1"); got == nil || *got != protocol.AgentMessageFormatIntelligentUI {
		t.Fatalf("format after nil delta = %#v", got)
	}
}

// TestAgentMessageThreadItemCarriesRendererFormatInProcessLikeRust mirrors
// Rust #69525: the format and rendering stay in-process and never reach the
// v2 wire item, and the source text is unchanged.
func TestAgentMessageThreadItemCarriesRendererFormatInProcessLikeRust(t *testing.T) {
	format := protocol.AgentMessageFormatIntelligentUI
	markdown := "**hi**"
	agentItem := model.AgentItem{
		ID:            "msg-1",
		Type:          "agent_message",
		Text:          "<ui>hi</ui>",
		ContentFormat: &format,
		Rendering:     &protocol.RenderedAgentMessage{Markdown: &markdown},
	}
	threadItem := threadItemFromStreamAgentItem(&agentItem, "turn-1", "resp-1", time.Now().UTC())
	if threadItem.Text != "<ui>hi</ui>" {
		t.Fatalf("source text = %q, want original text", threadItem.Text)
	}
	if threadItem.contentFormat == nil || *threadItem.contentFormat != protocol.AgentMessageFormatIntelligentUI {
		t.Fatalf("stream item format = %#v", threadItem.contentFormat)
	}
	if threadItem.rendering == nil || threadItem.rendering.Markdown == nil || *threadItem.rendering.Markdown != markdown {
		t.Fatalf("stream item rendering = %#v", threadItem.rendering)
	}
	payload, err := json.Marshal(threadItemPayload(threadItem))
	if err != nil {
		t.Fatalf("Marshal(payload) error = %v", err)
	}
	for _, forbidden := range []string{"content_format", "contentFormat", "rendering", "markdown"} {
		if strings.Contains(string(payload), forbidden) {
			t.Fatalf("v2 payload leaked %q: %s", forbidden, payload)
		}
	}

	built := BuildThreadItem(session.Item{
		ID:            "msg-1",
		Type:          "agent_message",
		Role:          "assistant",
		Text:          "<ui>hi</ui>",
		ContentFormat: &format,
		Rendering:     &protocol.RenderedAgentMessage{Markdown: &markdown},
	})
	if built.Text != "<ui>hi</ui>" {
		t.Fatalf("built text = %q, want original text", built.Text)
	}
	if built.contentFormat == nil || *built.contentFormat != protocol.AgentMessageFormatIntelligentUI {
		t.Fatalf("built item format = %#v", built.contentFormat)
	}
	if built.rendering == nil || built.rendering.Markdown == nil || *built.rendering.Markdown != markdown {
		t.Fatalf("built item rendering = %#v", built.rendering)
	}
}
