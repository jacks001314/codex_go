package exec

import (
	"strings"
	"testing"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/mcp"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

func execSearchMCPBool(value bool) *bool { return &value }

func execSearchMCPConfigValues(values map[string]any) *config.Config {
	return &config.Config{Values: values}
}

func TestResolveExecSearchMCPPreferenceLikeRust(t *testing.T) {
	cases := []struct {
		name      string
		values    map[string]any
		req       Request
		wantSet   bool
		wantValue bool
	}{
		{
			name:      "feature default enables",
			values:    map[string]any{"features": map[string]any{"prefer_search_mcp": true}},
			req:       Request{},
			wantSet:   true,
			wantValue: true,
		},
		{
			name:    "feature off leaves unset",
			values:  map[string]any{"features": map[string]any{"prefer_search_mcp": false}},
			req:     Request{},
			wantSet: false,
		},
		{
			name:      "explicit config true wins",
			values:    map[string]any{"use_search_mcp": true, "features": map[string]any{"prefer_search_mcp": false}},
			req:       Request{},
			wantSet:   true,
			wantValue: true,
		},
		{
			name:      "explicit config false wins",
			values:    map[string]any{"use_search_mcp": false, "features": map[string]any{"prefer_search_mcp": true}},
			req:       Request{},
			wantSet:   true,
			wantValue: false,
		},
		{
			name:      "pinned true wins",
			values:    map[string]any{"features": map[string]any{"prefer_search_mcp": false}},
			req:       Request{Root: cli.RootOptions{PreferSearchMCP: execSearchMCPBool(true)}},
			wantSet:   true,
			wantValue: true,
		},
		{
			name:    "pinned false does not force false",
			values:  map[string]any{},
			req:     Request{Root: cli.RootOptions{PreferSearchMCP: execSearchMCPBool(false)}},
			wantSet: false,
		},
		{
			name:    "omit leaves unset",
			values:  map[string]any{"features": map[string]any{"prefer_search_mcp": true}},
			req:     Request{OmitSearchMCPPreference: true},
			wantSet: false,
		},
		{
			name:    "explicit remote leaves unset",
			values:  map[string]any{"features": map[string]any{"prefer_search_mcp": true}},
			req:     Request{Exec: cli.ExecOptions{Remote: "ws://127.0.0.1:1/rpc"}},
			wantSet: false,
		},
	}
	for _, tc := range cases {
		cfg := execSearchMCPConfigValues(tc.values)
		resolveExecSearchMCPPreference(&tc.req, cfg, &auth.AuthDotJSON{AuthMode: "chatgpt"})
		got, present := cfg.UseSearchMcp()
		if present != tc.wantSet {
			t.Fatalf("%s: presence = %v, want %v (values=%#v)", tc.name, present, tc.wantSet, cfg.Values)
		}
		if tc.wantSet && got != tc.wantValue {
			t.Fatalf("%s: value = %v, want %v", tc.name, got, tc.wantValue)
		}
	}
}

func TestExecResumeSearchMCPPriorityLikeRust(t *testing.T) {
	recordWithSaved := func(saved bool) *session.Record {
		return &session.Record{Metadata: session.Metadata{Extra: map[string]any{
			"config": map[string]any{config.UseSearchMcpConfigKey: saved},
		}}}
	}
	cases := []struct {
		name      string
		launch    map[string]any
		req       Request
		record    *session.Record
		wantSet   bool
		wantValue bool
	}{
		{
			name:      "saved false survives with pinned false",
			launch:    map[string]any{},
			req:       Request{Root: cli.RootOptions{PreferSearchMCP: execSearchMCPBool(false)}},
			record:    recordWithSaved(false),
			wantSet:   true,
			wantValue: false,
		},
		{
			name:      "saved true survives with pinned false",
			launch:    map[string]any{},
			req:       Request{Root: cli.RootOptions{PreferSearchMCP: execSearchMCPBool(false)}},
			record:    recordWithSaved(true),
			wantSet:   true,
			wantValue: true,
		},
		{
			name:      "pinned true overrides saved false",
			launch:    map[string]any{},
			req:       Request{Root: cli.RootOptions{PreferSearchMCP: execSearchMCPBool(true)}},
			record:    recordWithSaved(false),
			wantSet:   true,
			wantValue: true,
		},
		{
			name:      "explicit launch false beats pinned true",
			launch:    map[string]any{config.UseSearchMcpConfigKey: false},
			req:       Request{Root: cli.RootOptions{PreferSearchMCP: execSearchMCPBool(true)}},
			record:    recordWithSaved(true),
			wantSet:   true,
			wantValue: false,
		},
		{
			name:      "explicit launch true beats saved false",
			launch:    map[string]any{config.UseSearchMcpConfigKey: true},
			req:       Request{},
			record:    recordWithSaved(false),
			wantSet:   true,
			wantValue: true,
		},
	}
	for _, tc := range cases {
		cfg := execSearchMCPConfigValues(cloneExecAnyMap(tc.launch))
		launchCfg := execSearchMCPConfigValues(cloneExecAnyMap(tc.launch))
		applyExecResumeSearchMCPPreference(&tc.req, cfg, launchCfg, tc.record)
		got, present := cfg.UseSearchMcp()
		if present != tc.wantSet || (tc.wantSet && got != tc.wantValue) {
			t.Fatalf("%s: got (%v,%v), want (%v,%v)", tc.name, got, present, tc.wantValue, tc.wantSet)
		}
	}
}

func TestSearchMCPOptionsAndNativeSuppressionLikeRust(t *testing.T) {
	cfg := &config.Config{Values: map[string]any{
		config.UseSearchMcpConfigKey: true,
		"web_search":                 "live",
		"features":                   map[string]any{"apps": true},
	}}
	snapshot := &auth.AuthDotJSON{AuthMode: "chatgpt"}
	if !execNativeSearchSuppressed(cfg, snapshot) {
		t.Fatal("Search MCP with Apps and ChatGPT auth should suppress native search")
	}
	if execNativeSearchSuppressed(cfg, &auth.AuthDotJSON{AuthMode: "api-key"}) {
		t.Fatal("API-key auth should keep native search")
	}
	if execNativeSearchSuppressed(cfg, nil) {
		t.Fatal("missing auth should keep native search")
	}
	disabledApps := &config.Config{Values: map[string]any{
		config.UseSearchMcpConfigKey: true,
		"features":                   map[string]any{"apps": false},
	}}
	if execNativeSearchSuppressed(disabledApps, snapshot) {
		t.Fatal("Apps disabled should keep native search")
	}
	requiredNative := &config.Config{Values: cfg.Values, Requirements: &config.ConfigRequirements{
		FeatureRequirements: map[string]bool{"standalone_web_search": true},
	}}
	if execNativeSearchSuppressed(requiredNative, snapshot) {
		t.Fatal("managed standalone web search should keep native search")
	}

	runner := &Runner{}
	opts := runner.searchMCPOptionsForRun(&config.Config{Values: map[string]any{
		config.UseSearchMcpConfigKey: true,
		"web_search":                 "live",
		"tools": map[string]any{"web_search": map[string]any{
			"allowed_domains": []any{"example.com", "docs.example.com"},
		}},
	}}, &auth.ResolvedAuth{Auth: auth.AuthDotJSON{AuthMode: "chatgpt"}}, "openai", "gpt-5", "thread-1", nil, false, true)
	if opts == nil || opts.UseSearchMCP == nil || !*opts.UseSearchMCP {
		t.Fatalf("search options = %#v", opts)
	}
	if !opts.Ephemeral || len(opts.AllowedDomains) != 2 || opts.AllowedDomains[0] != "example.com" {
		t.Fatalf("search options metadata = %#v", opts)
	}
	if opts.WebSearchMode != "live" {
		t.Fatalf("search options web mode = %q, want live", opts.WebSearchMode)
	}

	// The search options reach the MCP executor assembled by the turn tool router.
	toolOptions := turn.ToolRegistryOptions{
		MCPService: mcp.NewMCPService(nil),
		EnableMCP:  true,
		MCPConnectors: []mcp.RuntimeConnector{{
			ID:      mcp.SearchMCPConnectorID,
			Enabled: true,
		}},
		MCPTools: []mcp.RuntimeToolInfo{{
			ServerName:    mcp.RuntimeCodexAppsMCPServerName,
			ConnectorID:   mcp.SearchMCPConnectorID,
			HostOwnedApps: true,
			Tool:          mcp.RuntimeTool{Name: "search_service.web_run", InputSchema: map[string]any{"type": "object"}},
		}},
		MCPSearch: opts,
	}
	registry, err := turn.BuildToolRegistry(&toolOptions)
	if err != nil {
		t.Fatalf("turn.BuildToolRegistry: %v", err)
	}
	// The normalized tool name is the legacy MCP prefix plus the server's
	// callable search namespace; prove that a registered spec exists and that
	// an MCP path exists in the router's visible catalog.
	var searchToolName tool.ToolName
	for _, spec := range registry.ModelVisibleSpecs() {
		if strings.Contains(spec.Name.Key(), "search_service") || strings.Contains(spec.Name.Key(), "web_run") {
			searchToolName = spec.Name
			break
		}
	}
	if searchToolName.Key() == "" {
		specs := make([]string, 0, len(registry.ModelVisibleSpecs()))
		for _, spec := range registry.ModelVisibleSpecs() {
			specs = append(specs, spec.Name.Key())
		}
		t.Fatalf("search MCP tool was not registered; visible specs = %v", specs)
	}
	executor, ok := registry.Lookup(searchToolName)
	if !ok {
		t.Fatalf("search MCP tool executor %s not found", searchToolName.Key())
	}
	call := tool.Invocation{CallID: "call-1", ToolName: searchToolName, Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: "{}"}}
	_, _ = executor.Execute(t.Context(), &call)
}
