package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/codexapi"
)

type routedChatGPTAppsDoer struct {
	target string
	base   http.RoundTripper
}

func (d routedChatGPTAppsDoer) Do(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = "http"
	cloned.URL.Host = strings.TrimPrefix(d.target, "http://")
	cloned.Host = cloned.URL.Host
	return d.base.RoundTrip(cloned)
}

type searchModelSwitchServer struct {
	server *httptest.Server
	mu     sync.Mutex
	steps  []func(id int64, params map[string]any) (any, int)
	seen   []map[string]any
}

func newSearchModelSwitchServer(t *testing.T) *searchModelSwitchServer {
	t.Helper()
	s := &searchModelSwitchServer{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode MCP request: %v", err)
			return
		}
		switch body.Method {
		case "initialize":
			writeHTTPMCPResponse(t, w, body.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "apps", "version": "1"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			s.mu.Lock()
			s.seen = append(s.seen, cloneAnyMap(body.Params))
			step := func(id int64, params map[string]any) (any, int) {
				return map[string]any{"tools": []any{}}, http.StatusOK
			}
			if len(s.steps) > 0 {
				step = s.steps[0]
				s.steps = s.steps[1:]
			}
			s.mu.Unlock()
			reply, status := step(body.ID, body.Params)
			if status != http.StatusOK {
				http.Error(w, "catalog unavailable", status)
				return
			}
			writeHTTPMCPResponse(t, w, body.ID, reply)
		case "resources/list":
			writeHTTPMCPResponse(t, w, body.ID, map[string]any{"resources": []any{}})
		case "resources/templates/list":
			writeHTTPMCPResponse(t, w, body.ID, map[string]any{"resourceTemplates": []any{}})
		default:
			writeHTTPMCPError(t, w, body.ID, -32601, "not found")
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *searchModelSwitchServer) append(steps ...func(int64, map[string]any) (any, int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steps = append(s.steps, steps...)
}

func (s *searchModelSwitchServer) requests() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, len(s.seen))
	for i := range s.seen {
		out[i] = cloneAnyMap(s.seen[i])
	}
	return out
}

func searchModelTool(name string, alternate bool) map[string]any {
	schema := map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}
	connectorID, connectorName := SearchMCPConnectorID, "Search"
	if strings.HasPrefix(name, "calendar.") {
		connectorID, connectorName = "calendar", "Calendar"
	}
	meta := map[string]any{"_codex_apps": map[string]any{
		"connector_id":       connectorID,
		"connector_name":     connectorName,
		"resource_uri":       "/connector_" + connectorID + "/link_search/web_run",
		"invocation_context": map[string]any{"version": 1, "config": map[string]any{"tool_type": "startup"}},
	}}
	if alternate {
		schema["properties"] = map[string]any{"n_results": map[string]any{"type": "integer"}}
		meta["_codex_apps"].(map[string]any)["invocation_context"] = map[string]any{
			"version": 1, "config": map[string]any{"tool_type": "alternate"},
		}
	}
	return map[string]any{
		"name":        name,
		"description": "Search web",
		"inputSchema": schema,
		"_meta":       meta,
	}
}

func newTrueSearchModelService(t *testing.T, server *searchModelSwitchServer, _ string) *MCPService {
	t.Helper()
	config := CodexAppsServerConfig("https://chatgpt.com", "", &RuntimeAuth{UsesCodexBackend: true, AccountID: "a", ChatGPTUserID: "u"})
	config.HTTPClient = routedChatGPTAppsDoer{target: server.server.URL, base: server.server.Client().Transport}
	config.CodexHome = t.TempDir()
	config.Enabled = true
	config.StartupTimeout = 2 * time.Second
	config.ToolTimeout = 2 * time.Second
	service := NewMCPService(&RuntimeConfig{
		ChatGPTBaseURL: "https://chatgpt.com",
		Servers: map[string]ServerRegistration{
			CodexAppsServerName: {
				Name:          CodexAppsServerName,
				Config:        config,
				Source:        string(CatalogSourceCompatibility),
				ContributorID: legacyCodexAppsRegistrationID,
			},
		},
	})
	t.Cleanup(func() { _ = service.Close() })
	return service
}

func TestSearchMCPModelSwitchMatchesRustLikeRust(t *testing.T) {
	server := newSearchModelSwitchServer(t)
	server.append(
		func(_ int64, _ map[string]any) (any, int) {
			return map[string]any{"tools": []any{searchModelTool("search_service.web_run", false), searchModelTool("calendar.list", false)}}, http.StatusOK
		},
		func(_ int64, _ map[string]any) (any, int) { return nil, http.StatusInternalServerError },
		func(_ int64, params map[string]any) (any, int) {
			if params["cursor"] != nil {
				t.Fatalf("first retry page carried cursor %#v", params["cursor"])
			}
			return map[string]any{"tools": []any{}, "nextCursor": "second"}, http.StatusOK
		},
		func(_ int64, params map[string]any) (any, int) {
			if params["cursor"] != "second" {
				t.Fatalf("second retry cursor = %#v, want second", params["cursor"])
			}
			return map[string]any{"tools": []any{searchModelTool("search_service.web_run", true), searchModelTool("search_service.extra", true)}}, http.StatusOK
		},
	)
	service := newTrueSearchModelService(t, server, "gpt-5.5")
	response, err := service.ListStatusChecked(&MCPListServerStatusParams{DiscoveryModel: "gpt-5.5"})
	if err != nil {
		t.Fatalf("ListStatusChecked() error = %v", err)
	}
	status := statusForServer(t, response, CodexAppsServerName)
	if status.catalogModel != "gpt-5.5" {
		t.Fatalf("retained status catalog model = %q, want gpt-5.5", status.catalogModel)
	}
	original := RuntimeToolsFromStatuses([]MCPServerStatus{status})
	if len(original) != 2 {
		t.Fatalf("original tools = %#v", original)
	}
	requests := server.requests()
	if len(requests) != 1 {
		t.Fatalf("initial tools/list requests = %d, want 1", len(requests))
	}
	meta, _ := requests[0]["_meta"].(map[string]any)
	turnMeta, _ := meta[codexapi.TurnMetadataHeader].(map[string]any)
	if turnMeta == nil || turnMeta["model"] != "gpt-5.5" {
		t.Fatalf("initial model metadata = %#v", meta)
	}

	// The first switch fails and keeps the original declaration for that step.
	failed, err := service.SelectSearchToolsForModel(t.Context(), "alternate", original)
	if err == nil {
		t.Fatalf("failed model-switch listing unexpectedly succeeded; requests=%d steps=%d", len(server.requests()), len(server.steps))
	}
	if !reflect.DeepEqual(toolNamesFromRuntime(failed), []string{"search_service.web_run", "calendar.list"}) {
		t.Fatalf("fallback tools = %#v", toolNamesFromRuntime(failed))
	}
	webRun := runtimeToolByName(failed, "search_service.web_run")
	if _, exists := webRun.Tool.InputSchema["properties"].(map[string]any)["n_results"]; exists {
		t.Fatalf("failed switch mutated Search schema: %#v", webRun.Tool.InputSchema)
	}

	// A later step retries and receives both pages with the alternate schema.
	retried, err := service.SelectSearchToolsForModel(t.Context(), "alternate", original)
	if err != nil {
		t.Fatalf("retry SelectSearchToolsForModel() error = %v", err)
	}
	if got := toolNamesFromRuntime(retried); !reflect.DeepEqual(got, []string{"search_service.web_run", "calendar.list"}) {
		t.Fatalf("retried tool routes = %#v", got)
	}
	webRun = runtimeToolByName(retried, "search_service.web_run")
	if _, ok := webRun.Tool.InputSchema["properties"].(map[string]any)["n_results"]; !ok {
		t.Fatalf("alternate n_results schema missing: %#v", webRun.Tool.InputSchema)
	}
	contextValue, ok := AppsInvocationContext(&webRun)
	if !ok || !reflect.DeepEqual(contextValue, map[string]any{"version": float64(1), "config": map[string]any{"tool_type": "alternate"}}) {
		t.Fatalf("alternate invocation context = %#v, ok=%v", contextValue, ok)
	}
	calendar := runtimeToolByName(retried, "calendar.list")
	if !reflect.DeepEqual(calendar.Tool.InputSchema, originalToolByName(original, "calendar.list").Tool.InputSchema) {
		t.Fatalf("non-Search tool changed after switch: %#v", calendar)
	}
	catalog := service.liveClientToolCatalog(CodexAppsServerName)
	if catalog == nil || catalog.currentRevision() != 0 {
		t.Fatalf("shared Apps catalog revision changed: %#v", catalog)
	}
	if got := catalog.listedTools(); len(got) != 0 {
		t.Fatalf("shared Apps inventory mutated: %#v", got)
	}

	// Same model and revision must reuse the cached Search subset.
	reused, err := service.SelectSearchToolsForModel(t.Context(), "alternate", original)
	if err != nil || !reflect.DeepEqual(toolNamesFromRuntime(reused), []string{"search_service.web_run", "calendar.list"}) {
		t.Fatalf("cached SelectSearchToolsForModel() = %#v, %v", toolNamesFromRuntime(reused), err)
	}
	requests = server.requests()
	if got := len(requests); got != 4 {
		t.Fatalf("tools/list requests after cache hit = %d, want 4 total (1 initial + 1 fail + 2 retry pages)", got)
	}
	for i := 2; i < 4; i++ {
		meta, _ := requests[i]["_meta"].(map[string]any)
		turnMeta, _ := meta[codexapi.TurnMetadataHeader].(map[string]any)
		if turnMeta == nil || turnMeta["model"] != "alternate" {
			t.Fatalf("alternate retry page %d model metadata = %#v", i-1, meta)
		}
	}

	// Returning to the turn model restores the original startup schema.
	startupTools := original
	back, err := service.SelectSearchToolsForModel(t.Context(), "gpt-5.5", startupTools)
	if err != nil || !reflect.DeepEqual(toolNamesFromRuntime(back), []string{"search_service.web_run", "calendar.list"}) {
		t.Fatalf("restored model tools = %#v, %v", toolNamesFromRuntime(back), err)
	}
	backWeb := runtimeToolByName(back, "search_service.web_run")
	if _, exists := backWeb.Tool.InputSchema["properties"].(map[string]any)["n_results"]; exists {
		t.Fatalf("turn model did not restore original schema: %#v", backWeb.Tool.InputSchema)
	}
}

func TestSearchMCPModelSwitchPlainMCPServerDoesNotSendModelLikeRust(t *testing.T) {
	server := newSearchModelSwitchServer(t)
	server.append(func(_ int64, _ map[string]any) (any, int) {
		return map[string]any{"tools": []any{searchModelTool("plain.tool", false)}}, http.StatusOK
	})
	config := ServerConfig{URL: server.server.URL, Enabled: true, StartupTimeout: 2 * time.Second}
	service := NewMCPService(&RuntimeConfig{
		Servers: map[string]ServerRegistration{
			"docs": {Name: "docs", Config: config},
		},
	})
	t.Cleanup(func() { _ = service.Close() })
	response, err := service.ListStatusChecked(&MCPListServerStatusParams{DiscoveryModel: "gpt-5.5"})
	if err != nil {
		t.Fatalf("ListStatusChecked() error = %v", err)
	}
	status := statusForServer(t, response, "docs")
	if len(status.Tools) != 1 {
		t.Fatalf("plain MCP tools = %#v", status.Tools)
	}
	requests := server.requests()
	if len(requests) != 1 {
		t.Fatalf("plain MCP tools/list requests = %d, want 1", len(requests))
	}
	if meta, ok := requests[0]["_meta"].(map[string]any); ok {
		if _, exists := meta[codexapi.TurnMetadataHeader]; exists {
			t.Fatalf("plain MCP tools/list carried model metadata: %#v", meta)
		}
	}
}

func TestSearchMCPModelSwitchSkipsWithoutSearchOrInitialModelLikeRust(t *testing.T) {
	server := newSearchModelSwitchServer(t)
	service := newTrueSearchModelService(t, server, "gpt-5.5")
	config, ok := service.ServerConfigForServer(CodexAppsServerName)
	if !ok {
		t.Fatal("Apps server config missing")
	}
	catalog := service.httpClientForServer(CodexAppsServerName, &config).toolCatalog()
	if catalog == nil {
		t.Fatal("live catalog missing")
	}
	nonSearch := []RuntimeToolInfo{{ServerName: RuntimeCodexAppsMCPServerName, ConnectorID: "calendar", Tool: RuntimeTool{Name: "calendar.list"}}}
	if got, err := service.SelectSearchToolsForModel(t.Context(), "alternate", nonSearch); err != nil || !reflect.DeepEqual(toolNamesFromRuntime(got), []string{"calendar.list"}) {
		t.Fatalf("non-Search selection = %#v, %v", got, err)
	}
	if got := len(server.requests()); got != 0 {
		t.Fatalf("non-Search tool triggered tools/list: %d", got)
	}
	search := []RuntimeToolInfo{{ServerName: RuntimeCodexAppsMCPServerName, ConnectorID: SearchMCPConnectorID, HostOwnedApps: true, Tool: RuntimeTool{Name: "search_service.web_run"}}}
	if got, err := service.SelectSearchToolsForModel(t.Context(), "alternate", search); err != nil || len(got) != 1 {
		t.Fatalf("empty initial discovery model selection = %#v, %v", got, err)
	}
	catalog.setDiscoveryModel("gpt-5.5")
	if got, err := service.SelectSearchToolsForModel(t.Context(), "gpt-5.5", search); err != nil || len(got) != 1 {
		t.Fatalf("same initial model selection = %#v, %v", got, err)
	}
	if got := len(server.requests()); got != 0 {
		t.Fatalf("skipped selections triggered tools/list: %d", got)
	}
}

func TestSearchMCPModelSwitchFiltersSearchRoutesOnlyLikeRust(t *testing.T) {
	tools := []RuntimeToolInfo{
		{ServerName: RuntimeCodexAppsMCPServerName, ConnectorID: "calendar", Tool: RuntimeTool{Name: "calendar.list", InputSchema: map[string]any{"keep": true}}},
		{ServerName: RuntimeCodexAppsMCPServerName, ConnectorID: SearchMCPConnectorID, HostOwnedApps: true, CallableNamespace: "old.ns", CallableName: "old", Tool: RuntimeTool{Name: "search_service.web_run", InputSchema: map[string]any{"old": true}}},
		{ServerName: RuntimeCodexAppsMCPServerName, ConnectorID: SearchMCPConnectorID, HostOwnedApps: true, Tool: RuntimeTool{Name: "search_service.gone"}},
	}
	listing := []MCPToolInfo{
		{Name: "search_service.web_run", InputSchema: map[string]any{"new": true}, Meta: map[string]any{"_codex_apps": map[string]any{"connector_id": SearchMCPConnectorID, "invocation_context": map[string]any{"pin": "new"}}}},
		{Name: "search_service.extra", InputSchema: map[string]any{"extra": true}, Meta: map[string]any{"_codex_apps": map[string]any{"connector_id": SearchMCPConnectorID}}},
	}
	got := replaceSearchRoutesFromListing(tools, "alternate", listing)
	if names := toolNamesFromRuntime(got); !reflect.DeepEqual(names, []string{"calendar.list", "search_service.web_run"}) {
		t.Fatalf("route update = %#v", names)
	}
	if got[1].CallableNamespace != "old.ns" || got[1].CallableName != "old" || got[1].Tool.InputSchema["new"] != true {
		t.Fatalf("existing Search route was not updated in place: %#v", got[1])
	}
}

func TestSearchMCPModelSwitchRejectsUntrustedAppsLikeRust(t *testing.T) {
	s := &MCPService{chatGPTBaseURL: "https://chatgpt.com"}
	config := &ServerConfig{URL: "http://127.0.0.1:4321/backend-api/ps/mcp", Enabled: true}
	if got := s.effectiveDiscoveryModelForRegistration(CodexAppsServerName, config, true, "gpt-5.5"); got != "" {
		t.Fatalf("untrusted origin got model %q", got)
	}
	config.URL = "https://chatgpt.com/backend-api/ps/mcp"
	if got := s.effectiveDiscoveryModelForRegistration("docs", config, true, "gpt-5.5"); got != "" {
		t.Fatalf("non-Apps server got model %q", got)
	}
	if got := s.effectiveDiscoveryModelForRegistration(CodexAppsServerName, config, true, "gpt-5.5"); got != "gpt-5.5" {
		t.Fatalf("trusted Apps server model = %q", got)
	}
}

func toolNamesFromRuntime(tools []RuntimeToolInfo) []string {
	out := make([]string, 0, len(tools))
	for i := range tools {
		out = append(out, tools[i].Tool.Name)
	}
	return out
}

func runtimeToolByName(tools []RuntimeToolInfo, name string) RuntimeToolInfo {
	for i := range tools {
		if tools[i].Tool.Name == name {
			return tools[i]
		}
	}
	return RuntimeToolInfo{}
}

func originalToolByName(tools []RuntimeToolInfo, name string) RuntimeToolInfo {
	return runtimeToolByName(tools, name)
}
