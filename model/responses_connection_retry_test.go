package model

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestIsResponsesConnectionFailureClassifiesTransportErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"dial refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true},
		{"dial wrapped", &url.Error{Op: "Post", URL: "https://example.com", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}, true},
		{"no route", &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}, true},
		{"timeout", &net.OpError{Op: "dial", Err: syscall.ETIMEDOUT}, true},
		{"read reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true},
		{"windows proxy readfrom reset", &url.Error{Op: "Post", URL: "http://127.0.0.1:40001/v1/responses", Err: &net.OpError{Op: "readfrom", Net: "tcp", Source: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12441}, Addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40001}, Err: &os.SyscallError{Syscall: "wsasend", Err: syscall.ECONNRESET}}}, true},
		{"serialized windows reset", errors.New(`Post "http://127.0.0.1:40001/v1/responses": readfrom tcp 127.0.0.1:12441->127.0.0.1:40001: wsasend: An existing connection was forcibly closed by the remote host.`), true},
		{"plain refused", syscall.ECONNREFUSED, true},
		{"http status error", errors.New("500"), false},
		{"context canceled", context.Canceled, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isResponsesConnectionFailure(tc.err); got != tc.want {
				t.Fatalf("isResponsesConnectionFailure(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestRunStreamingConnectionFailureKeepsRetryingWithoutBudget(t *testing.T) {
	var attempts int
	var retryEvents []ResponsesStreamEvent
	runner := &ResponsesAgentRunner{
		Provider: &APIProvider{
			Name:              "OpenAI",
			StreamMaxRetries:  2,
			StreamIdleTimeout: 30 * time.Second,
		},
		HTTPClient: connectionRetryHTTPDoer(func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts < 3 {
				return nil, &url.Error{Op: "Post", URL: "https://api.openai.com", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}
			}
			return nil, errors.New("non-connection failure")
		}),
		StreamHandler: func(event *ResponsesStreamEvent) {
			if event.Kind == ResponsesStreamEventRetrying {
				retryEvents = append(retryEvents, *event)
			}
		},
	}
	// Connection failures are retried without consuming the budget; the first
	// non-connection failure then exhausts the bounded budget quickly.
	_, err := runner.runStreaming(context.Background(), &AgentRequest{ThreadID: "t", TurnID: "turn"}, &responsesAgentRequest{Stream: true})
	if err == nil {
		t.Fatal("runStreaming() error = nil, want non-nil after non-connection failure")
	}
	if attempts < 3 {
		t.Fatalf("attempts = %d, want at least 3 (connection retries + bounded retry)", attempts)
	}
	// The reconnecting message must have been emitted for connection failures.
	reconnecting := false
	for _, event := range retryEvents {
		if event.RetryError == "Reconnecting... waiting for network" {
			reconnecting = true
			if event.RetryDelay < initialConnectionRetryDelay {
				t.Fatalf("reconnect delay = %v, want >= %v", event.RetryDelay, initialConnectionRetryDelay)
			}
		}
	}
	if !reconnecting {
		t.Fatalf("retry events = %+v, want a Reconnecting event", retryEvents)
	}
}

// TestRunStreamingWindowsProxyResetReconnectsLikeRust freezes the Windows
// loopback-proxy failure reported by net/http when the proxy resets a POST
// while the request is being written. It must reach the unbounded sampling
// reconnect lane instead of terminating the turn after the request retries.
func TestRunStreamingWindowsProxyResetReconnectsLikeRust(t *testing.T) {
	preempt := make(chan struct{})
	var attempts int
	var reconnects int
	runner := &ResponsesAgentRunner{
		Provider: &APIProvider{
			Name:              "OpenAI",
			RequestMaxRetries: 0,
			StreamMaxRetries:  1,
		},
		HTTPClient: connectionRetryHTTPDoer(func(*http.Request) (*http.Response, error) {
			attempts++
			return nil, windowsProxyResetError()
		}),
		StreamHandler: func(event *ResponsesStreamEvent) {
			if event.Kind != ResponsesStreamEventRetrying || event.RetryStatus != "connection_failed" {
				return
			}
			reconnects++
			close(preempt)
		},
	}

	response, err := runner.runStreaming(context.Background(), &AgentRequest{
		ThreadID: "thread-windows-reset",
		TurnID:   "turn-windows-reset",
		Preempt:  preempt,
	}, &responsesAgentRequest{Stream: true})
	if err != nil {
		t.Fatalf("runStreaming() error = %v, want reconnect recovery", err)
	}
	if response == nil || !response.Preempted {
		t.Fatalf("response = %#v, want the test preemption to stop reconnecting", response)
	}
	if attempts != 1 || reconnects != 1 {
		t.Fatalf("attempts = %d, reconnects = %d, want 1 and 1", attempts, reconnects)
	}
}

func windowsProxyResetError() error {
	return &url.Error{
		Op:  "Post",
		URL: "http://127.0.0.1:40001/v1/responses",
		Err: &net.OpError{
			Op:     "readfrom",
			Net:    "tcp",
			Source: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12441},
			Addr:   &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40001},
			Err:    &os.SyscallError{Syscall: "wsasend", Err: syscall.ECONNRESET},
		},
	}
}

func TestRunStreamingBedrockUsesBoundedBudget(t *testing.T) {
	var attempts int
	runner := &ResponsesAgentRunner{
		Provider: &APIProvider{
			Name:              AmazonBedrockProviderName,
			StreamMaxRetries:  1,
			StreamIdleTimeout: 30 * time.Second,
		},
		HTTPClient: connectionRetryHTTPDoer(func(req *http.Request) (*http.Response, error) {
			attempts++
			return nil, &url.Error{Op: "Post", URL: "https://bedrock.example", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}
		}),
	}
	start := time.Now()
	_, err := runner.runStreaming(context.Background(), &AgentRequest{ThreadID: "t", TurnID: "turn"}, &responsesAgentRequest{Stream: true})
	if err == nil {
		t.Fatal("runStreaming() error = nil, want non-nil")
	}
	// Bedrock must NOT get the unbounded 5-60s reconnect window.
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("elapsed = %v, want bounded budget for Bedrock", elapsed)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (1 + 1 retry)", attempts)
	}
}

func TestRunStreamingUnboundedConnectionRetriesFeatureGateMatchesRust(t *testing.T) {
	var attempts int
	var retryEvents []ResponsesStreamEvent
	disabled := false
	runner := &ResponsesAgentRunner{
		Provider: &APIProvider{
			Name:              "OpenAI",
			StreamMaxRetries:  1,
			StreamIdleTimeout: 30 * time.Second,
		},
		UnboundedConnectionRetries: &disabled,
		HTTPClient: connectionRetryHTTPDoer(func(req *http.Request) (*http.Response, error) {
			attempts++
			return nil, &url.Error{Op: "Post", URL: "https://api.openai.com", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}
		}),
		StreamHandler: func(event *ResponsesStreamEvent) {
			if event.Kind == ResponsesStreamEventRetrying {
				retryEvents = append(retryEvents, *event)
			}
		},
	}
	// With unbounded_connection_retries disabled, connection failures consume
	// the bounded stream retry budget exactly like Rust's fallback path.
	start := time.Now()
	_, err := runner.runStreaming(context.Background(), &AgentRequest{ThreadID: "t", TurnID: "turn"}, &responsesAgentRequest{Stream: true})
	if err == nil {
		t.Fatal("runStreaming() error = nil, want non-nil")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("elapsed = %v, want bounded budget when feature disabled", elapsed)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (1 + 1 bounded retry)", attempts)
	}
	for _, event := range retryEvents {
		if event.RetryError == "Reconnecting... waiting for network" {
			t.Fatalf("unexpected unbounded reconnect event when feature disabled: %+v", event)
		}
	}
}

type connectionRetryHTTPDoer func(*http.Request) (*http.Response, error)

func (f connectionRetryHTTPDoer) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}
