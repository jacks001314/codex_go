package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRecordProtocolDiscoveryMetricsObserverLikeRust(t *testing.T) {
	var captured ProtocolDiscoveryMetrics
	SetProtocolDiscoveryMetricsObserver(func(metrics ProtocolDiscoveryMetrics) {
		captured = metrics
	})
	defer SetProtocolDiscoveryMetricsObserver(nil)

	recordProtocolDiscoveryMetrics("auto", "modern", 1250*time.Millisecond, nil)
	if captured.Mode != "auto" || captured.Outcome != "modern" || captured.DurationMS != 1250 {
		t.Fatalf("captured = %#v", captured)
	}
}

// Mirrors Rust #68038's discovery_tags test: the session default decides
// protocol_flag_enabled (Legacy and DiscoverLocalStdio are false) while the
// configured transport is the declared http/stdio transport.
func TestMCPDiscoveryTagsFollowSessionDefaultAndTransportLikeRust(t *testing.T) {
	httpConfig := &ServerConfig{URL: "https://example.invalid"}
	stdioConfig := &ServerConfig{Command: "example"}
	cases := []struct {
		mode      MCPProtocolMode
		config    *ServerConfig
		enabled   string
		transport string
	}{
		{MCPProtocolLegacy, stdioConfig, "false", "stdio"},
		{MCPProtocolDiscoverLocalStdio, stdioConfig, "false", "stdio"},
		{MCPProtocol20260728, stdioConfig, "true", "stdio"},
		{MCPProtocolLegacy, httpConfig, "false", "http"},
		{MCPProtocol20260728, httpConfig, "true", "http"},
	}
	for _, testCase := range cases {
		tags := protocolDiscoveryTags(testCase.mode, "example", testCase.config)
		if tags.ProtocolFlagEnabled != testCase.enabled || tags.Transport != testCase.transport || tags.CodexApps {
			t.Fatalf("mode=%v config=%+v tags=%+v", testCase.mode, testCase.config, tags)
		}
	}
	apps := protocolDiscoveryTags(MCPProtocol20260728, CodexAppsServerName, httpConfig)
	if !apps.CodexApps {
		t.Fatalf("codex apps tags = %+v", apps)
	}
}

func TestRecordProtocolDiscoveryMetricsAppliesSessionTagsLikeRust(t *testing.T) {
	var captured []ProtocolDiscoveryMetrics
	SetProtocolDiscoveryMetricsObserver(func(metrics ProtocolDiscoveryMetrics) {
		captured = append(captured, metrics)
	})
	defer SetProtocolDiscoveryMetricsObserver(nil)

	recordProtocolDiscoveryMetrics("auto", "modern", time.Second, &ProtocolDiscoveryTags{ProtocolFlagEnabled: "true", Transport: "http"})
	recordProtocolDiscoveryMetrics("auto", "modern", time.Second, &ProtocolDiscoveryTags{ProtocolFlagEnabled: "false", Transport: "stdio", CodexApps: true})
	if len(captured) != 2 {
		t.Fatalf("captured = %#v", captured)
	}
	if captured[0].ProtocolFlagEnabled != "true" || captured[0].Transport != "http" || captured[0].ServerKind != "" {
		t.Fatalf("regular tags = %+v", captured[0])
	}
	if captured[1].ServerKind != "openai_codex_apps" || captured[1].ProtocolFlagEnabled != "" || captured[1].Transport != "" {
		t.Fatalf("apps tags = %+v", captured[1])
	}
}

func TestHTTPClientInitializeRecordsProtocolDiscoveryMetricsLikeRust(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Method == "initialize" {
			w.Header().Set(mcpHTTPSessionIDHeader, "session-metrics")
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": modernMCPProtocol,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "metrics", "version": "test"},
			})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	var captured ProtocolDiscoveryMetrics
	SetProtocolDiscoveryMetricsObserver(func(metrics ProtocolDiscoveryMetrics) {
		captured = metrics
	})
	defer SetProtocolDiscoveryMetricsObserver(nil)

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, ProtocolMode: MCPProtocolLegacy})
	if _, err := client.initialize(context.Background()); err != nil {
		t.Fatalf("initialize() error = %v", err)
	}
	if captured.Mode != "legacy" || captured.Outcome != "modern" {
		t.Fatalf("captured = %#v, want mode=legacy outcome=modern", captured)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer failing.Close()
	client = newMCPHTTPClient(&ServerConfig{URL: failing.URL, ProtocolMode: MCPProtocol20260728})
	if _, err := client.initialize(context.Background()); err == nil {
		t.Fatal("initialize() error = nil, want remote error")
	}
	if captured.Mode != "auto" || captured.Outcome != "failure" {
		t.Fatalf("captured failure = %#v, want mode=auto outcome=failure", captured)
	}
}
