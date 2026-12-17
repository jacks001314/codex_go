package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	managedconfig "codex_go/config"
)

func TestHostHTTPUpstreamScopesRequirementsAndCaches(t *testing.T) {
	const proxy = "https://proxy.example/mcp"
	first := "https://docs.example/mcp"
	second := "https://other.example/mcp"
	requirements := &managedconfig.ConfigRequirements{MCPServers: map[string]managedconfig.MCPServerRequirement{
		"docs": {Identity: &managedconfig.MCPServerIdentity{URL: &first}},
		"off":  {Identity: &managedconfig.MCPServerIdentity{URL: &first}},
	}}
	runtime := RuntimeConfigFromValuesWithAuthAndRequirements(map[string]any{"mcp_servers": map[string]any{
		"docs": map[string]any{"url": proxy, "upstream_url": first},
		"off":  map[string]any{"url": proxy, "enabled": false},
	}}, t.TempDir(), nil, requirements)
	if runtime.Servers["docs"].Config.Enabled {
		t.Fatal("a configuration value supplied its own upstream allowlist identity")
	}
	if err := runtime.BindHTTPUpstream("docs", first); err != nil {
		t.Fatal(err)
	}
	if err := runtime.BindHTTPUpstream("off", first); err != nil {
		t.Fatal(err)
	}
	one := runtime.Servers["docs"].Config
	if !one.Enabled || one.URL != proxy || runtime.Servers["off"].Config.Enabled {
		t.Fatal("binding should allow the managed destination and preserve the explicit disable")
	}
	if err := runtime.BindHTTPUpstream("docs", second); err != nil {
		t.Fatal(err)
	}
	two := runtime.Servers["docs"].Config
	if two.Enabled {
		t.Fatal("another destination behind the same proxy passed the allowlist")
	}
	firstCatalog, _ := mcpToolCatalogIdentity("docs", &one)
	secondCatalog, _ := mcpToolCatalogIdentity("docs", &two)
	if firstCatalog == secondCatalog || mcpConnectionCacheKey(&one, false) == mcpConnectionCacheKey(&two, false) {
		t.Fatal("proxied destinations shared the same catalog or connection identity")
	}
	wire, err := json.Marshal(one)
	if err != nil || strings.Contains(string(wire), first) || strings.Contains(fmt.Sprintf("%+v", one), first) {
		t.Fatalf("runtime upstream identity escaped redaction")
	}
}
