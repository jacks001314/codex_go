package appserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/model"
	"codex_go/protocol"
	"codex_go/session"
)

// TestAgentMessageDeltaEncodedStaysInProcessLikeRust mirrors Rust #69534:
// AgentMessageDeltaNotification gained a process-internal encoded extension
// that is skipped on the wire, so the notification shape is unchanged.
func TestAgentMessageDeltaEncodedStaysInProcessLikeRust(t *testing.T) {
	plain, err := json.Marshal(AgentMessageDeltaNotification{
		ThreadID: "thread-1",
		TurnID:   "turn-1",
		ItemID:   "item-1",
		Delta:    "hello",
	})
	if err != nil {
		t.Fatalf("Marshal(plain) error = %v", err)
	}
	extended, err := json.Marshal(AgentMessageDeltaNotification{
		ThreadID:     "thread-1",
		TurnID:       "turn-1",
		ItemID:       "item-1",
		Delta:        "hello",
		deltaEncoded: &protocol.AgentMessageDeltaExtension{},
	})
	if err != nil {
		t.Fatalf("Marshal(extended) error = %v", err)
	}
	if string(extended) != string(plain) {
		t.Fatalf("encoded delta wire shape = %s, want %s", extended, plain)
	}
	if strings.Contains(string(extended), "deltaEncoded") || strings.Contains(string(extended), "delta_encoded") {
		t.Fatalf("wire notification leaked the encoded extension: %s", extended)
	}
	want := `{"threadId":"thread-1","turnId":"turn-1","itemId":"item-1","delta":"hello"}`
	if string(plain) != want {
		t.Fatalf("notification shape = %s, want %s", plain, want)
	}

	// The marker and extension decode from an empty object like Rust's unit
	// structs do.
	var extension protocol.AgentMessageDeltaExtension
	if err := json.Unmarshal([]byte(`{}`), &extension); err != nil {
		t.Fatalf("Unmarshal(extension) error = %v", err)
	}
	var marker protocol.IntelligentUI
	if err := json.Unmarshal([]byte(`{}`), &marker); err != nil {
		t.Fatalf("Unmarshal(IntelligentUI) error = %v", err)
	}
}

// TestAgentMessageIntelligentUIStaysInProcessLikeRust mirrors Rust #69534: the
// ThreadItemPayload::AgentMessage intelligent_ui field is skipped by the v2
// wire payload while still being carried on the in-process item.
func TestAgentMessageIntelligentUIStaysInProcessLikeRust(t *testing.T) {
	agentItem := model.AgentItem{
		ID:   "msg-1",
		Type: "agent_message",
		Text: "<ui>hi</ui>",
	}
	threadItem := threadItemFromStreamAgentItem(&agentItem, "turn-1", "resp-1", time.Now().UTC())
	threadItem.intelligentUI = &protocol.IntelligentUI{}

	payload, err := json.Marshal(threadItemPayload(threadItem))
	if err != nil {
		t.Fatalf("Marshal(payload) error = %v", err)
	}
	for _, forbidden := range []string{"intelligentUi", "intelligent_ui"} {
		if strings.Contains(string(payload), forbidden) {
			t.Fatalf("v2 payload leaked %q: %s", forbidden, payload)
		}
	}
	if threadItem.Text != "<ui>hi</ui>" {
		t.Fatalf("source text = %q, want the original text", threadItem.Text)
	}

	// A round trip through the session item keeps the in-process value unset
	// and the source text intact, matching Rust's source_text() conversion.
	built := BuildThreadItem(session.Item{
		ID:   "msg-1",
		Type: "agent_message",
		Role: "assistant",
		Text: "<ui>hi</ui>",
	})
	if built.Text != "<ui>hi</ui>" {
		t.Fatalf("built text = %q, want the original text", built.Text)
	}
	if built.intelligentUI != nil {
		t.Fatalf("built intelligentUI = %#v, want nil", built.intelligentUI)
	}
}

// TestAgentMessageIntelligentUIPropagatesInProcessLikeRust verifies the full
// in-process propagation chain for ThreadItemPayload::AgentMessage.intelligent_ui.
// Rust carries the marker through AgentMessage conversion, session cloning and
// merge, and live projection; it is never serialized on the wire.
func TestAgentMessageIntelligentUIPropagatesInProcessLikeRust(t *testing.T) {
	ui := &protocol.IntelligentUI{}
	agentItem := model.AgentItem{ID: "msg-ui", Type: "agent_message", Text: "<ui>hi</ui>", IntelligentUI: ui}
	threadItem := threadItemFromStreamAgentItem(&agentItem, "turn-1", "resp-1", time.Now().UTC())
	if threadItem.intelligentUI == nil {
		t.Fatal("stream conversion dropped IntelligentUI")
	}
	built := BuildThreadItem(session.Item{ID: "msg-ui", Type: "agent_message", Role: "assistant", Text: "<ui>hi</ui>", IntelligentUI: ui})
	if built.intelligentUI == nil {
		t.Fatal("BuildThreadItem dropped IntelligentUI")
	}
	merged := session.MergeLiveItemForTest(session.Item{ID: "msg-ui", Type: "agent_message"}, session.Item{ID: "msg-ui", Type: "agent_message", IntelligentUI: ui})
	if merged.IntelligentUI == nil {
		t.Fatal("session live merge dropped IntelligentUI")
	}
	note := itemStartedWithStructured(built, "thread-1", "turn-1", 100)
	projection := liveStartedState()
	projection.observe(NotificationItemStarted, note)
	items := projection.inProgressItems()
	if len(items) != 1 {
		t.Fatalf("projection items = %#v", items)
	}
	if payload := threadItemPayload(built); payload["intelligentUi"] != nil || payload["intelligent_ui"] != nil {
		t.Fatalf("wire payload leaked IntelligentUI: %#v", payload)
	}
}
