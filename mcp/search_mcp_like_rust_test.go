package mcp

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestSearchMCPAdmissionContributesTrustedContextLikeRust(t *testing.T) {
	selected := true
	executor := NewToolExecutor(&ToolExecutorOptions{
		ServerName:    RuntimeCodexAppsMCPServerName,
		ServerOrigin:  "https://chatgpt.com",
		ConnectorID:   SearchMCPConnectorID,
		HostOwnedApps: true,
		ToolInfo: &MCPToolInfo{
			Name: "search_service.web_run",
			Meta: map[string]any{MCPToolCodexAppsMetaKey: map[string]any{
				"resource_uri": "/connector_openai_search_service/link_search/web_run",
			}},
		},
		SearchMCP: &SearchMCPOptions{
			UseSearchMCP:   &selected,
			WebSearchMode:  "cached",
			AllowedDomains: []string{"configured.example"},
			Ephemeral:      true,
		},
	})
	incoming, _ := json.Marshal(map[string]any{
		"allowed_domains":     []string{},
		"blocked_domains":     []string{"blocked.example"},
		"session_persistent":  true,
		"session_ttl_seconds": 600,
	})
	request, _ := json.Marshal(map[string]any{SearchMCPContextKey: string(incoming), "unrelated": "kept"})
	meta := map[string]any{MCPToolTurnMetadataMetaKey: map[string]any{"mcp_request_meta": string(request)}}

	updated, err := executor.applySearchMCPAdmission(meta)
	if err != nil {
		t.Fatalf("applySearchMCPAdmission() error = %v", err)
	}
	outer := updated.(map[string]any)
	turnMetadata := outer[MCPToolTurnMetadataMetaKey].(map[string]any)
	var decodedRequest map[string]any
	if err := json.Unmarshal([]byte(turnMetadata["mcp_request_meta"].(string)), &decodedRequest); err != nil {
		t.Fatalf("decode request metadata: %v", err)
	}
	if decodedRequest["unrelated"] != "kept" {
		t.Fatalf("unrelated metadata = %#v", decodedRequest["unrelated"])
	}
	var policy map[string]any
	if err := json.Unmarshal([]byte(decodedRequest[SearchMCPContextKey].(string)), &policy); err != nil {
		t.Fatalf("decode Search policy: %v", err)
	}
	if policy["mode"] != "cached" || policy["is_web_access_restricted"] != true || policy["session_persistent"] != false {
		t.Fatalf("Search policy = %#v", policy)
	}
	if _, present := policy["require_durable_session"]; present {
		t.Fatalf("Search policy retained removed require_durable_session: %#v", policy)
	}
	if !reflect.DeepEqual(policy["allowed_domains"], []any{}) {
		t.Fatalf("explicit empty allowlist = %#v, want []", policy["allowed_domains"])
	}
	if !reflect.DeepEqual(policy["blocked_domains"], []any{"blocked.example"}) || policy["session_ttl_seconds"] != float64(600) {
		t.Fatalf("inherited Search policy = %#v", policy)
	}
}

func TestSearchMCPAdmissionAllowsHostOwnedLocalGatewayAndValidatesRegistrationLikeRust(t *testing.T) {
	baseMeta := map[string]any{MCPToolTurnMetadataMetaKey: map[string]any{"mcp_request_meta": "{}"}}
	selected := true
	executor := NewToolExecutor(&ToolExecutorOptions{
		ServerName:    RuntimeCodexAppsMCPServerName,
		ServerOrigin:  "http://127.0.0.1:4321",
		ConnectorID:   SearchMCPConnectorID,
		HostOwnedApps: true,
		ToolInfo:      &MCPToolInfo{Name: "web_run"},
		SearchMCP:     &SearchMCPOptions{UseSearchMCP: &selected, WebSearchMode: "live"},
	})
	if _, err := executor.applySearchMCPAdmission(baseMeta); err != nil {
		t.Fatalf("host-owned local gateway admission error = %v", err)
	}

	for _, tc := range []struct {
		name string
		mut  func(*ToolExecutor)
		want string
	}{
		{name: "not host owned", mut: func(e *ToolExecutor) { e.hostOwnedApps = false }, want: "host-owned Apps connector"},
		{name: "wrong connector", mut: func(e *ToolExecutor) { e.connectorID = "other" }, want: "host-owned Apps connector"},
		{name: "wrong tool suffix", mut: func(e *ToolExecutor) {
			e.toolInfo.Name = "search_service.legal_search"
			e.toolInfo.Meta = map[string]any{MCPToolCodexAppsMetaKey: map[string]any{"resource_uri": "/connector_openai_search_service/link_search/web_run"}}
		}, want: "host-owned Apps connector"},
		{name: "wrong resource action", mut: func(e *ToolExecutor) {
			e.toolInfo.Meta = map[string]any{MCPToolCodexAppsMetaKey: map[string]any{"resource_uri": "/connector_openai_search_service/link_search/legal_search"}}
		}, want: "does not match registered action"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewToolExecutor(&ToolExecutorOptions{
				ServerName: RuntimeCodexAppsMCPServerName, ConnectorID: SearchMCPConnectorID, HostOwnedApps: true,
				ToolInfo:  &MCPToolInfo{Name: "search_service.web_run"},
				SearchMCP: &SearchMCPOptions{UseSearchMCP: &selected, WebSearchMode: "live"},
			})
			tc.mut(e)
			if _, err := e.applySearchMCPAdmission(baseMeta); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("admission error = %v, want %q", err, tc.want)
			}
		})
	}

	selected = false
	executor.searchMCP = &SearchMCPOptions{UseSearchMCP: &selected, WebSearchMode: "live"}
	if _, err := executor.applySearchMCPAdmission(baseMeta); err == nil || !strings.Contains(err.Error(), "selected native") {
		t.Fatalf("native selection error = %v", err)
	}
}

func TestSearchMCPAdmissionChecksAppsDisabledAfterPolicyLikeRust(t *testing.T) {
	selected := true
	executor := NewToolExecutor(&ToolExecutorOptions{
		ServerName: RuntimeCodexAppsMCPServerName, ConnectorID: SearchMCPConnectorID, HostOwnedApps: true,
		ToolInfo:  &MCPToolInfo{Name: "search_service.web_run"},
		SearchMCP: &SearchMCPOptions{UseSearchMCP: &selected, WebSearchMode: "live", AppsDisabled: true},
	})
	meta := map[string]any{MCPToolTurnMetadataMetaKey: map[string]any{}}
	if _, err := executor.applySearchMCPAdmission(meta); err == nil || err.Error() != "Apps MCP is disabled" {
		t.Fatalf("disabled Apps admission error = %v", err)
	}
	executor.searchMCP.PolicyError = "Web search is disabled"
	if _, err := executor.applySearchMCPAdmission(meta); err == nil || err.Error() != "Web search is disabled" {
		t.Fatalf("policy error order = %v", err)
	}
}

func TestSearchMCPAdmissionPrefersConfiguredDomainsUnlessIncomingDeniesAllLikeRust(t *testing.T) {
	options := &SearchMCPOptions{WebSearchMode: "live", AllowedDomains: []string{"configured.example"}}
	policy, err := searchMCPPolicy(options, map[string]any{"allowed_domains": []any{"incoming.example"}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(policy["allowed_domains"], []string{"configured.example"}) {
		t.Fatalf("configured allowlist = %#v", policy["allowed_domains"])
	}
	policy, err = searchMCPPolicy(options, map[string]any{"allowed_domains": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(policy["allowed_domains"], []string{}) {
		t.Fatalf("explicit deny-all allowlist = %#v", policy["allowed_domains"])
	}
}
