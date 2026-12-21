package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/appserver"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

// deltaScriptTransport delivers scripted notification bytes and reports a
// disconnect only once the script ends.
type deltaScriptTransport struct {
	messages chan []byte
	closed   chan struct{}
}

func (t *deltaScriptTransport) read(ctx context.Context) ([]byte, error) {
	select {
	case data := <-t.messages:
		return data, nil
	case <-t.closed:
		return nil, errors.New("transport closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *deltaScriptTransport) write(context.Context, []byte) error { return nil }
func (t *deltaScriptTransport) close()                              { close(t.closed) }

func agentDeltaNotificationBytes(t *testing.T, threadID, text string) []byte {
	t.Helper()
	payload, err := json.Marshal(appserver.AgentMessageDeltaNotification{
		ThreadID: threadID, TurnID: "turn-1", ItemID: "answer", Delta: text,
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  string(appserver.NotificationAgentMessageDelta),
		"params":  json.RawMessage(payload),
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// TestAgentMessageDeltaDiscardsEncodedPatchAndSkipsEmptyTextLikeRust mirrors
// Rust #69562: the TUI replay buffer counts only text bytes, so encoded UI
// patches are discarded before buffering and a delta with no text keeps the
// stream reading instead of ending it as a disconnect.
func TestAgentMessageDeltaDiscardsEncodedPatchAndSkipsEmptyTextLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-delta")
	messages := make(chan bubbletea.Msg, 8)
	transport := &deltaScriptTransport{messages: make(chan []byte, 8), closed: make(chan struct{})}
	client := &remoteAppServerTUIClient{state: state, messages: messages, transport: transport}

	transport.messages <- agentDeltaNotificationBytes(t, "thread-delta", "")
	if err := client.readOne(context.Background()); err != nil {
		t.Fatalf("readOne(empty delta) error = %v", err)
	}
	select {
	case message := <-messages:
		t.Fatalf("empty delta delivered %#v, want nothing", message)
	default:
	}

	transport.messages <- agentDeltaNotificationBytes(t, "thread-delta", "Hello")
	if err := client.readOne(context.Background()); err != nil {
		t.Fatalf("readOne(text delta) error = %v", err)
	}
	clear, ok := (<-messages).(codextea.ModelRetryStatusMsg)
	if !ok || clear.Active {
		t.Fatalf("first message = %#v, want retry clear", clear)
	}
	delta, ok := (<-messages).(codextea.ThreadEventMsg)
	if !ok || delta.Event.Type != "item.delta" || delta.Event.Delta == nil || delta.Event.Delta.Text != "Hello" {
		t.Fatalf("second message = %#v, want the text delta", delta)
	}

	transport.messages <- agentDeltaNotificationBytes(t, "thread-delta", "")
	if err := client.readOne(context.Background()); err != nil {
		t.Fatalf("readOne(trailing empty delta) error = %v", err)
	}
	select {
	case message := <-messages:
		t.Fatalf("trailing empty delta delivered %#v, want nothing", message)
	default:
	}
	if client.turnCompleted {
		t.Fatal("empty delta ended the turn")
	}

	transport.close()
	if err := client.readUntilTurnCompleted(context.Background()); err == nil {
		t.Fatal("readUntilTurnCompleted() error = nil, want the transport disconnect")
	}
}
