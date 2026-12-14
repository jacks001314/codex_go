package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestTmp404RetryProbe(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusBadRequest, http.StatusInternalServerError} {
		var attempts atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n <= 2 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"type":"x","message":"transient"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(responsesSSE(
				`{"type":"response.output_item.done","item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}}`,
				`{"type":"response.completed","response":{"id":"resp-ok"}}`,
			)))
		}))
		runner := NewResponsesAgentRunner(&ResponsesAgentOptions{
			Provider: &APIProvider{BaseURL: server.URL + "/v1", RequestMaxRetries: 4, StreamMaxRetries: 5},
			Stream:   true,
		})
		_, err := runner.Run(context.Background(), &AgentRequest{Prompt: "hi", Model: "gpt-test"})
		t.Logf("status=%d attempts=%d err=%v", status, attempts.Load(), err)
		server.Close()
	}
}
