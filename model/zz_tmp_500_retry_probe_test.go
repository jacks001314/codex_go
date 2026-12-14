package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestTmp500RetryProbe(t *testing.T) {
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 3 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"litellm.InternalServerError: InternalServerError: Hosted_vllmException - [Errno 104] Connection reset by peer"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(responsesSSE(
			`{"type":"response.output_item.done","item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}}`,
			`{"type":"response.completed","response":{"id":"resp-ok"}}`,
		)))
	}))
	defer server.Close()

	runner := NewResponsesAgentRunner(&ResponsesAgentOptions{
		Provider: &APIProvider{BaseURL: server.URL + "/v1", RequestMaxRetries: 4, StreamMaxRetries: 5},
		Stream:   true,
	})
	resp, err := runner.Run(context.Background(), &AgentRequest{Prompt: "hi", Model: "gpt-test"})
	t.Logf("attempts=%d resp=%#v err=%v", attempts.Load(), resp, err)
}
