package appserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/session"
	"codex_go/turn"
)

const litellmUpstreamResetBody = `{"error":{"type":"internal_server_error","message":"litellm.InternalServerError: InternalServerError: Hosted_vllmException - [Errno 104] Connection reset by peer"}}`

func runtimeRouterStreamErrorProviderConfig(serverURL string, requestRetries int, streamRetries int) string {
	return fmt.Sprintf(`
model = "mock-model"
approval_policy = "never"
sandbox_mode = "read-only"
model_provider = "mock_provider"

[model_providers.mock_provider]
name = "Mock provider for test"
base_url = "%s/v1"
wire_api = "responses"
request_max_retries = %d
stream_max_retries = %d
`, serverURL, requestRetries, streamRetries)
}

// latestUserInputText returns the newest user message in the request body. A
// follow-up request replays the whole conversation, so matching any user text
// would also match the failing first prompt; the mock has to look at the tail.
func latestUserInputText(body map[string]any) string {
	texts := messageInputTextsForRole(body, "user")
	if len(texts) == 0 {
		return ""
	}
	return texts[len(texts)-1]
}

func writeMockProviderConfig(t *testing.T, home string, body string) {
	t.Helper()
	if err := os.WriteFile(config.ConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
}

func startStreamErrorRouter(t *testing.T, home string) (*RuntimeRouter, *NotificationBuffer) {
	t.Helper()
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	router.SetNotificationSink(sink)
	return router, sink
}

func startThreadAndTurn(t *testing.T, router *RuntimeRouter, prompt string) (string, string) {
	t.Helper()
	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Input:    []turn.TurnUserInput{{Text: prompt}},
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	return threadID, turnStart.Result.(*turn.TurnStartResponse).Turn.ID
}

// TestRuntimeRouterStreamErrorAllowsNextTurnLikeRust ports Rust's
// core/tests/suite/stream_error_allows_next_turn.rs: a terminal stream error
// must complete the turn and release the thread so the next submission runs.
func TestRuntimeRouterStreamErrorAllowsNextTurnLikeRust(t *testing.T) {
	home := t.TempDir()
	var mu sync.Mutex
	firstRequests, followupRequests := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(latestUserInputText(body), "first message") {
			mu.Lock()
			firstRequests++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(litellmUpstreamResetBody))
			return
		}
		if !strings.Contains(latestUserInputText(body), "follow up") {
			t.Errorf("unexpected request body: %#v", body)
		}
		mu.Lock()
		followupRequests++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(modelResponsesSSE(
			`{"type":"response.created","response":{"id":"resp-followup"}}`,
			`{"type":"response.output_item.done","item":{"id":"msg-followup","type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}}`,
			`{"type":"response.completed","response":{"id":"resp-followup","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		)))
	}))
	defer server.Close()

	writeMockProviderConfig(t, home, runtimeRouterStreamErrorProviderConfig(server.URL, 0, 0))
	router, sink := startStreamErrorRouter(t, home)

	threadID, failedTurnID := startThreadAndTurn(t, router, "first message")
	completed := waitForTurnCompletedStatus(t, sink, failedTurnID, TurnStatusFailed)
	if completed.Turn.Error == nil || !strings.Contains(completed.Turn.Error.Message, "unexpected status 500") {
		t.Fatalf("turn completion error = %#v, want the unexpected-status message", completed.Turn.Error)
	}

	turnStart := router.Handle(requestWithParams(t, IntID(3), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Input:    []turn.TurnUserInput{{Text: "follow up"}},
	}))
	if turnStart.Error != nil {
		t.Fatalf("follow-up turn start error: %+v (the failed turn must release the thread)", turnStart.Error)
	}
	waitForTurnCompletedStatus(t, sink, turnStart.Result.(*turn.TurnStartResponse).Turn.ID, TurnStatusCompleted)

	mu.Lock()
	defer mu.Unlock()
	if firstRequests != 1 {
		t.Fatalf("first turn requests = %d, want 1 with retries disabled", firstRequests)
	}
	if followupRequests != 1 {
		t.Fatalf("follow-up requests = %d, want 1", followupRequests)
	}
}

// TestRuntimeRouterRetriesTransientProvider500LikeRust checks that a transient
// litellm 500 is retried inside the same turn instead of failing the session.
func TestRuntimeRouterRetriesTransientProvider500LikeRust(t *testing.T) {
	home := t.TempDir()
	var mu sync.Mutex
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		attempt := attempts
		mu.Unlock()
		if attempt <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(litellmUpstreamResetBody))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(modelResponsesSSE(
			`{"type":"response.created","response":{"id":"resp-retried"}}`,
			`{"type":"response.output_item.done","item":{"id":"msg-retried","type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}}`,
			`{"type":"response.completed","response":{"id":"resp-retried","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		)))
	}))
	defer server.Close()

	writeMockProviderConfig(t, home, runtimeRouterStreamErrorProviderConfig(server.URL, 0, 2))
	router, sink := startStreamErrorRouter(t, home)

	_, turnID := startThreadAndTurn(t, router, "hello")
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)

	mu.Lock()
	defer mu.Unlock()
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 2 retries plus the successful attempt", attempts)
	}
	deadline := time.Now().Add(time.Second)
	for {
		var sawRetry bool
		for _, notification := range sink.List() {
			if notification.Method != NotificationError {
				continue
			}
			payload, ok := notification.Params.(*ErrorNotification)
			if ok && payload != nil && payload.WillRetry {
				sawRetry = true
			}
		}
		if sawRetry {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no willRetry error notification in %#v", sink.List())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
