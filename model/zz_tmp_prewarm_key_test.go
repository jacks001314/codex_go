package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestTmpPrewarmSocketReuseWithTurnID(t *testing.T) {
	var mu sync.Mutex
	handshakes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("Accept() error = %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		mu.Lock()
		handshakes++
		n := handshakes
		mu.Unlock()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var payload map[string]any
			_ = json.Unmarshal(data, &payload)
			generate := true
			if v, ok := payload["generate"].(bool); ok && !v {
				generate = false
			}
			if generate {
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(`{"type":"response.created","response":{"id":"resp-%d"}}`, n)))
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.output_item.done","item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}}`))
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-%d"}}`, n)))
			} else {
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"warm-%d"}}`, n)))
			}
		}
	}))
	defer srv.Close()

	runner := NewResponsesAgentRunner(&ResponsesAgentOptions{
		Provider:                &APIProvider{BaseURL: srv.URL},
		SupportsWebsockets:      true,
		WebsocketConnectTimeout: time.Second,
	})
	if _, err := runner.Prewarm(context.Background(), &AgentRequest{
		Model:    "gpt-test",
		ThreadID: "thread-x",
	}); err != nil {
		t.Fatalf("Prewarm() error = %v", err)
	}
	if _, err := runner.RunWebSocket(context.Background(), &AgentRequest{
		Model:    "gpt-test",
		ThreadID: "thread-x",
		TurnID:   "turn-1",
		Prompt:   "hello",
	}); err != nil {
		t.Fatalf("RunWebSocket() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("handshakes = %d", handshakes)
	if handshakes != 1 {
		t.Fatalf("handshakes = %d, want 1 (turn should reuse prewarmed socket)", handshakes)
	}
}
