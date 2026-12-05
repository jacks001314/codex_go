package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMCPHTTPDiscoveryEligibleRejectionsFallBackLikeRust(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        func(int64) string
	}{
		{name: "406 plain", status: http.StatusNotAcceptable, contentType: "text/plain", body: func(int64) string { return "not acceptable" }},
		{name: "415 plain", status: http.StatusUnsupportedMediaType, contentType: "text/plain", body: func(int64) string { return "unsupported media type" }},
		{name: "422 plain", status: http.StatusUnprocessableEntity, contentType: "text/plain", body: func(int64) string { return "unprocessable" }},
		{name: "422 gateway json", status: http.StatusUnprocessableEntity, contentType: "application/json", body: func(int64) string { return `{"detail":"unprocessable"}` }},
		{name: "422 correlated rpc", status: http.StatusUnprocessableEntity, contentType: "application/json", body: func(id int64) string {
			return fmt.Sprintf(`{"jsonrpc":"2.0","id":"%d","error":{"code":-32000,"message":"rejected"}}`, id)
		}},
		{name: "422 null id rpc", status: http.StatusUnprocessableEntity, contentType: "application/json", body: func(int64) string {
			return `{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"rejected"}}`
		}},
		{name: "400 server error id", status: http.StatusBadRequest, contentType: "application/json", body: func(int64) string {
			return `{"jsonrpc":"2.0","id":"server-error","error":{"code":-32000,"message":"rejected"}}`
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var methods []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatalf("Decode() error = %v", err)
				}
				methods = append(methods, request.Method)
				switch request.Method {
				case "server/discover":
					w.Header().Set("Content-Type", test.contentType)
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte(test.body(request.ID)))
				case "initialize":
					writeHTTPMCPResponse(t, w, request.ID, map[string]any{"protocolVersion": defaultMCPProtocol, "capabilities": map[string]any{}})
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case "tools/list":
					writeHTTPMCPResponse(t, w, request.ID, map[string]any{"tools": []any{}})
				default:
					t.Fatalf("unexpected method %q", request.Method)
				}
			}))
			defer server.Close()

			client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocol20260728})
			var result struct {
				Tools []any `json:"tools"`
			}
			if err := client.Call("tools/list", map[string]any{}, &result); err != nil {
				t.Fatalf("Call() error = %v", err)
			}
			if got := strings.Join(methods, ","); got != "server/discover,initialize,notifications/initialized,tools/list" {
				t.Fatalf("methods = %q", got)
			}
		})
	}
}

func TestMCPHTTPDiscoveryMalformedRPCDoesNotFallBackLikeRust(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "result", body: `{"jsonrpc":"2.0","id":1,"result":{}}`},
		{name: "request", body: `{"jsonrpc":"2.0","id":1,"method":"initialize"}`},
		{name: "truncated object", body: `{"jsonrpc":"2.0"`},
		{name: "rpc shaped gateway", body: `{"error":{"code":-32000}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocol20260728})
			if err := client.Call("tools/list", map[string]any{}, &struct{}{}); err == nil {
				t.Fatal("Call() error = nil, want rejection")
			}
			if requests != 1 {
				t.Fatalf("requests = %d, want discovery only", requests)
			}
		})
	}
}

func TestMCPHTTPDiscoveryFinalServerErrorFallsBackLikeRust(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		mu.Lock()
		methods = append(methods, request.Method)
		mu.Unlock()
		switch request.Method {
		case "server/discover":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case "initialize":
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"protocolVersion": defaultMCPProtocol, "capabilities": map[string]any{}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"tools": []any{}})
		}
	}))
	defer server.Close()
	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocol20260728})
	client.retrySleep = func(_ time.Duration) {}
	if err := client.Call("tools/list", map[string]any{}, &struct{}{}); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	mu.Lock()
	got := strings.Join(methods, ",")
	mu.Unlock()
	if got != "server/discover,server/discover,server/discover,initialize,notifications/initialized,tools/list" {
		t.Fatalf("methods = %q", got)
	}
}

func TestMCPHTTPDiscoveryTransientStatusesNeverFallBackLikeRust(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				http.Error(w, "retry", status)
			}))
			defer server.Close()
			client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocol20260728})
			client.retrySleep = func(_ time.Duration) {}
			if err := client.Call("tools/list", map[string]any{}, &struct{}{}); err == nil {
				t.Fatal("Call() error = nil")
			}
			if requests != len(mcpStreamableHTTPRetryDelays)+1 {
				t.Fatalf("requests = %d, want %d", requests, len(mcpStreamableHTTPRetryDelays)+1)
			}
		})
	}
}
