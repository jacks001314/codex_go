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

// TestAppServerClearsFormattedAgentMessageStartLikeRust mirrors Rust #69546:
// a formatted agent message's item/started carries no source content or
// renderer format, while an unformatted message keeps its text.
func TestAppServerClearsFormattedAgentMessageStartLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name         string
		format       *protocol.AgentMessageFormat
		wantText     string
		wantNoFormat bool
	}{
		{name: "formatted", format: formatPtr(protocol.AgentMessageFormatIntelligentUI), wantText: ""},
		{name: "unformatted", format: nil, wantText: "<ui>raw</ui>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRuntimeRouter(RuntimeServices{})
			sink := NewNotificationBuffer()
			router.SetNotificationSink(sink)
			state := newResponsesStreamNotificationState(false, "turn-1")
			item := &model.AgentItem{ID: "msg-1", Type: "agent_message", Text: "<ui>raw</ui>", ContentFormat: tc.format}
			router.notifyResponsesStreamEvent("thread-1", "turn-1", &model.ResponsesStreamEvent{
				Kind: model.ResponsesStreamEventOutputAdded, Item: item, ItemID: "msg-1",
			}, state)
			notifications := sink.List()
			if len(notifications) != 1 || notifications[0].Method != NotificationItemStarted {
				t.Fatalf("notifications = %#v", notifications)
			}
			started, ok := notifications[0].Params.(*ItemStartedNotification)
			if !ok || started == nil {
				t.Fatalf("params = %#v", notifications[0].Params)
			}
			gotText, _ := started.Item["text"].(string)
			if gotText != tc.wantText {
				t.Fatalf("start text = %q, want %q", gotText, tc.wantText)
			}
			for _, key := range []string{"content", "contentFormat", "content_format", "rendering", "intelligentUi"} {
				if _, present := started.Item[key]; present {
					t.Fatalf("start payload leaked %q: %#v", key, started.Item)
				}
			}
			// The original event item remains the source-bearing item.
			if item.Text != "<ui>raw</ui>" {
				t.Fatalf("source event text = %q", item.Text)
			}
		})
	}
}

// TestAppServerStartedHelperClearsFormattedAgentMessageLikeRust covers the
// plan-mode start helper, which builds the item from remembered format data.
func TestAppServerStartedHelperClearsFormattedAgentMessageLikeRust(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)
	state := newResponsesStreamNotificationState(false, "turn-1")
	state.rememberAgentContentFormat("msg-plan", formatPtr(protocol.AgentMessageFormatIntelligentUI))
	router.notifyAgentMessageStarted("thread-1", "turn-1", "msg-plan", state)
	notifications := sink.List()
	if len(notifications) != 1 || notifications[0].Method != NotificationItemStarted {
		t.Fatalf("notifications = %#v", notifications)
	}
	started := notifications[0].Params.(*ItemStartedNotification)
	if text, _ := started.Item["text"].(string); text != "" {
		t.Fatalf("started text = %q, want empty for formatted message", text)
	}
	for _, key := range []string{"content", "contentFormat", "content_format", "rendering", "intelligentUi"} {
		if _, present := started.Item[key]; present {
			t.Fatalf("start payload leaked %q: %#v", key, started.Item)
		}
	}
}

func formatPtr(format protocol.AgentMessageFormat) *protocol.AgentMessageFormat {
	return &format
}
