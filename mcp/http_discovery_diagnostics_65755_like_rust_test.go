package mcp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMCPHTTPDiscoveryModernOfferPreventsDowngradeLikeRust(t *testing.T) {
	discoveries := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		if request.Method != "server/discover" {
			t.Fatalf("unexpected downgrade request %q", request.Method)
		}
		discoveries++
		w.Header().Set("Content-Type", "application/json")
		if discoveries == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request.ID,
				"error": map[string]any{
					"code":    mcpJSONRPCUnsupportedProtocolVersionCode,
					"message": "modern version offered",
					"data":    map[string]any{"supported": []string{modernMCPProtocol}},
				},
			})
			return
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      request.ID,
			"error":   map[string]any{"code": -32000, "message": "second probe failed"},
		})
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocol20260728})
	if err := client.Call("tools/list", map[string]any{}, &struct{}{}); err == nil || !strings.Contains(err.Error(), "after offering a modern protocol") {
		t.Fatalf("Call() error = %v, want modern-offer rejection", err)
	}
	if discoveries != 2 {
		t.Fatalf("discoveries = %d, want 2", discoveries)
	}
}

func TestMCPHTTPDiscoveryOfferSurvivesTransportRetriesLikeRust(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var request struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		if requests == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      request.ID,
				"error": map[string]any{
					"code":    mcpJSONRPCUnsupportedProtocolVersionCode,
					"message": "modern version offered",
					"data":    map[string]any{"supported": []string{modernMCPProtocol}},
				},
			})
			return
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocol20260728})
	client.retrySleep = func(_ time.Duration) {}
	err := client.Call("tools/list", map[string]any{}, &struct{}{})
	var status *mcpHTTPStatusError
	if !errors.As(err, &status) || status.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Call() error = %v, want HTTP 503", err)
	}
	if requests != len(mcpStreamableHTTPRetryDelays)+2 {
		t.Fatalf("requests = %d, want one offer plus %d failed probes", requests, len(mcpStreamableHTTPRetryDelays)+1)
	}
}

func TestMCPHTTPStartupStatusPrefersFallbackInitializeLikeRust(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		switch request.Method {
		case "server/discover":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case "initialize":
			http.Error(w, "missing", http.StatusNotFound)
		default:
			t.Fatalf("unexpected method %q", request.Method)
		}
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocol20260728})
	client.retrySleep = func(_ time.Duration) {}
	err := client.Call("tools/list", map[string]any{}, &struct{}{})
	var fallback *mcpLegacyFallbackError
	if !errors.As(err, &fallback) {
		t.Fatalf("Call() error = %v, want legacy fallback error", err)
	}
	if got := mcpStartupUnavailableReason(err, false); got != "HTTP 404 Not Found" {
		t.Fatalf("startup reason = %q, want HTTP 404 Not Found", got)
	}
}

func TestMCPHTTPStatusDetailIsBoundedAndUTF8LikeRust(t *testing.T) {
	body := strings.Repeat("界", 4000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocol20260728})
	err := client.Call("tools/list", map[string]any{}, &struct{}{})
	var status *mcpHTTPStatusError
	if !errors.As(err, &status) {
		t.Fatalf("Call() error = %v, want HTTP status", err)
	}
	if !strings.Contains(status.Detail, "truncated") || !utf8.ValidString(status.Detail) {
		t.Fatalf("detail is not a bounded valid UTF-8 preview: len=%d detail tail=%q", len(status.Detail), status.Detail[max(0, len(status.Detail)-80):])
	}
	if len(status.Detail) > 8300 {
		t.Fatalf("detail len = %d, want bounded preview", len(status.Detail))
	}
}
