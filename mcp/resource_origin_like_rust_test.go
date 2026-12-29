package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"codex_go/apps"
	"codex_go/tool"
)

func resourceLinkContent(uri string, name string) MCPToolCallContent {
	var content MCPToolCallContent
	data, _ := json.Marshal(map[string]any{"type": "resource_link", "uri": uri, "name": name})
	_ = json.Unmarshal(data, &content)
	return content
}

func successfulResourceCall(callID string, linkID string, blocks ...MCPToolCallContent) ResourceOriginEvent {
	return ResourceOriginEvent{
		CallID:      callID,
		Server:      RuntimeCodexAppsMCPServerName,
		Tool:        "export",
		Arguments:   map[string]any{"link_id": linkID},
		ConnectorID: "app",
		LinkID:      linkID,
		URI:         "ui://widget",
		Result: &MCPToolCallResponse{
			Content: blocks,
			IsError: boolPtrMCP(false),
		},
	}
}

func boolPtrMCP(value bool) *bool { return &value }

// TestResourceOriginsHostedLinksUseReturningAccountLikeRust mirrors Rust #70172
// resource_origin::tests::hosted_links_use_the_returning_account_and_leave_widgets_alone.
func TestResourceOriginsHostedLinksUseReturningAccountLikeRust(t *testing.T) {
	var legacy ResourceOrigins
	legacy.remember(successfulResourceCall("legacy", "", resourceLinkContent("package://one", "one")))
	if _, err := legacy.findLink("legacy", "package://one"); err == nil {
		t.Fatal("legacy empty link_id must not record a resource link origin")
	}

	var origins ResourceOrigins
	origins.observeTurnStarted("turn-1")
	origins.remember(ResourceOriginEvent{
		CallID:      "first",
		TurnID:      "turn-1",
		Server:      RuntimeCodexAppsMCPServerName,
		Tool:        "export",
		Arguments:   map[string]any{"link_id": "work"},
		ConnectorID: "app",
		LinkID:      "work",
		URI:         "ui://widget",
		Result: &MCPToolCallResponse{
			IsError: boolPtrMCP(false),
			Content: []MCPToolCallContent{
				resourceLinkContent("package://one", "one"),
				resourceLinkContent("package://two", "two"),
				resourceLinkContent("plugin://manifest", "manifest"),
				resourceLinkContent("SKILL://example", "skill"),
				{Type: "text", Text: "package://other"},
			},
		},
	})
	widget, err := origins.findWidget("first")
	if err != nil || widget.URI != "ui://widget" {
		t.Fatalf("findWidget(first) = %#v, %v", widget, err)
	}
	blocks := []MCPToolCallContent{
		resourceLinkContent("package://one", "one"),
		resourceLinkContent("plugin://manifest", "manifest"),
		resourceLinkContent("SKILL://example", "skill"),
	}
	blocks[0].Raw["origin_call_id"] = "spoof"
	blocks[1].Raw["origin_call_id"] = "spoof"
	origins.annotateLinks("first", blocks)
	if blocks[0].Map()["origin_call_id"] != "first" {
		t.Fatalf("annotated package link = %#v", blocks[0].Map())
	}
	if _, present := blocks[1].Map()["origin_call_id"]; present {
		t.Fatalf("plugin link kept a spoofed origin: %#v", blocks[1].Map())
	}
	if _, present := blocks[2].Map()["origin_call_id"]; present {
		t.Fatalf("skill link must not be annotated: %#v", blocks[2].Map())
	}
	if _, err := origins.findLink("first", "package://other"); err == nil {
		t.Fatal("non-resource-link text must not record a link origin")
	}

	origins.remember(successfulResourceCall("second", "personal",
		resourceLinkContent("package://one", "one"), resourceLinkContent("package://two", "two")))
	for _, uri := range []string{"package://one", "package://two"} {
		first, err := origins.findLink("first", uri)
		if err != nil || ptrStringValue(first.LinkID) != "work" {
			t.Fatalf("findLink(first, %s) = %#v, %v", uri, first, err)
		}
		second, err := origins.findLink("second", uri)
		if err != nil || ptrStringValue(second.LinkID) != "personal" {
			t.Fatalf("findLink(second, %s) = %#v, %v", uri, second, err)
		}
	}

	// Evict the first call while the other account still has the same URI.
	for i := 0; i < maxResourceOrigins/2-1; i++ {
		origins.remember(successfulResourceCall("other-"+string(rune('a'+i)), "personal",
			resourceLinkContent("package://one", "one"), resourceLinkContent("package://two", "two")))
	}
	if _, err := origins.findLink("first", "package://one"); err == nil {
		t.Fatal("evicted origin should no longer resolve")
	}
	if _, err := origins.findLink("second", "package://one"); err != nil {
		t.Fatalf("other account origin should survive eviction: %v", err)
	}

	mismatch := successfulResourceCall("mismatch", "work", resourceLinkContent("package://one", "one"))
	mismatch.Arguments = map[string]any{"link_id": "personal"}
	origins.remember(mismatch)
	found, err := origins.findLink("mismatch", "package://one")
	if err != nil || !found.AmbiguousAccount {
		t.Fatalf("ambiguous origin = %#v, %v", found, err)
	}
	if _, err := origins.findWidget("failed"); err == nil {
		t.Fatal("missing widget origin should be rejected")
	}
}

func TestResourceOriginsCheckpointAndRollbackLikeRust(t *testing.T) {
	var origins ResourceOrigins
	origins.observeTurnStarted("turn-1")
	origins.remember(ResourceOriginEvent{
		CallID: "call-1", TurnID: "turn-1", Server: RuntimeCodexAppsMCPServerName,
		Tool: "export", ConnectorID: "app", LinkID: "work", URI: "ui://widget",
		Result: &MCPToolCallResponse{IsError: boolPtrMCP(false), Content: []MCPToolCallContent{resourceLinkContent("package://one", "one")}},
	})
	checkpoint := origins.checkpoint()
	if checkpoint == nil || len(checkpoint.Origins) != 1 || len(checkpoint.Turns) != 1 {
		t.Fatalf("checkpoint = %#v", checkpoint)
	}
	var restored ResourceOrigins
	restored.restoreCheckpoint(checkpoint)
	if _, err := restored.findWidget("call-1"); err != nil {
		t.Fatalf("restored widget missing: %v", err)
	}
	if _, err := restored.findLink("call-1", "package://one"); err == nil {
		t.Fatal("restored checkpoint must keep links empty")
	}
	// Invalid or oversized checkpoints reset the whole store.
	bad := *checkpoint
	bad.Origins = append(append([]McpResourceOrigin(nil), checkpoint.Origins...), McpResourceOrigin{ConnectorID: " "})
	restored.restoreCheckpoint(&bad)
	if restored.checkpoint() != nil {
		t.Fatal("invalid checkpoint must reset the store")
	}
	// Rollback drops origins from the rolled-back turn.
	restored.restoreCheckpoint(checkpoint)
	restored.observeTurnStarted("turn-2")
	restored.observeRollback(1)
	if _, err := restored.findWidget("call-1"); err != nil {
		t.Fatalf("turn-1 origin should survive turn-2 rollback: %v", err)
	}
	restored.observeRollback(1)
	if restored.checkpoint() != nil {
		t.Fatal("rolling back turn-1 should drop its origins")
	}
}

func TestToolInfoAllowsResourceLinkLikeRust(t *testing.T) {
	legacy := &MCPToolInfo{Name: "export", Meta: map[string]any{"link_id": "work"}}
	if !allowsResourceLink(legacy, "work", true) {
		t.Fatal("matching catalog link_id should be allowed")
	}
	if allowsResourceLink(legacy, "personal", true) {
		t.Fatal("mismatched catalog link_id should be rejected")
	}
	if allowsResourceLink(legacy, "", false) {
		t.Fatal("absent origin link must not match a catalog account")
	}
	explicit := &MCPToolInfo{Name: "export", Meta: map[string]any{
		"_codex_apps":   map[string]any{"requires_explicit_link_id": true},
		"link_accounts": []any{map[string]any{"link_id": "work"}},
	}}
	if !allowsResourceLink(explicit, "work", true) {
		t.Fatal("explicit link account should be allowed")
	}
	if allowsResourceLink(explicit, "personal", true) {
		t.Fatal("unlisted explicit link account should be rejected")
	}
	if allowsResourceLink(explicit, "", false) {
		t.Fatal("explicit tool requires a link_id")
	}
}

func TestReadForOriginRoutingAndRejectionsLikeRust(t *testing.T) {
	link := "work"
	origin := McpResourceOrigin{
		CallID: "call-1", Tool: "export", ConnectorID: "app", LinkID: &link, URI: "package://one",
	}
	toolInfo := &MCPToolInfo{Name: "export", Meta: map[string]any{"link_id": "work", "_codex_apps": map[string]any{"connector_id": "app"}}}
	allowed := apps.NewAppToolPolicyEvaluator(apps.AppsConfigFromValues(map[string]any{}))
	params := &MCPResourceReadParams{Server: RuntimeCodexAppsMCPServerName, URI: "package://one"}
	read, err := readForOrigin(origin, params, toolInfo, allowed, "thread-1")
	if err != nil {
		t.Fatalf("readForOrigin() error = %v", err)
	}
	if read.routedConnectorID != "app" || ptrStringValue(read.routedLinkID) != "work" || read.Meta["threadId"] != "thread-1" {
		t.Fatalf("routed params = %#v meta=%#v", read, read.Meta)
	}
	if read.Target != nil || read.ConnectorID != "" {
		t.Fatalf("origin read must route through direct meta, got target=%#v connector=%q", read.Target, read.ConnectorID)
	}

	// URI mismatch.
	if _, err := readForOrigin(origin, &MCPResourceReadParams{URI: "package://other"}, toolInfo, allowed, "thread-1"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("URI mismatch error = %v", err)
	}
	// Ambiguous account.
	ambiguous := origin
	ambiguous.AmbiguousAccount = true
	if _, err := readForOrigin(ambiguous, params, toolInfo, allowed, "thread-1"); err == nil || !strings.Contains(err.Error(), "ambiguous account") {
		t.Fatalf("ambiguous error = %v", err)
	}
	// Tool link mismatch.
	if _, err := readForOrigin(origin, params, &MCPToolInfo{Name: "export", Meta: map[string]any{"link_id": "personal", "_codex_apps": map[string]any{"connector_id": "app"}}}, allowed, "thread-1"); err == nil || !strings.Contains(err.Error(), "link does not match") {
		t.Fatalf("link mismatch error = %v", err)
	}
	// Tool unavailable.
	if _, err := readForOrigin(origin, params, nil, allowed, "thread-1"); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("unavailable tool error = %v", err)
	}
	// Disabled by app configuration.
	disabled := apps.NewAppToolPolicyEvaluator(apps.AppsConfigFromValues(map[string]any{
		"apps": map[string]any{"app": map[string]any{"enabled": false}},
	}))
	if _, err := readForOrigin(origin, params, toolInfo, disabled, "thread-1"); err == nil || !strings.Contains(err.Error(), "disabled by app configuration") {
		t.Fatalf("disabled policy error = %v", err)
	}
	// No link_id preserves legacy selected_connector_ids routing.
	noLink := origin
	noLink.LinkID = nil
	noLinkTool := &MCPToolInfo{Name: "export", Meta: map[string]any{"_codex_apps": map[string]any{"connector_id": "app"}}}
	legacyRead, err := readForOrigin(noLink, params, noLinkTool, allowed, "thread-1")
	if err != nil {
		t.Fatalf("legacy readForOrigin() error = %v", err)
	}
	if legacyRead.ConnectorID != "app" || legacyRead.Meta["connector_id"] != nil {
		t.Fatalf("legacy routed params = %#v", legacyRead)
	}
	turnMeta, _ := legacyRead.Meta[MCPToolTurnMetadataMetaKey].(map[string]any)
	requestMeta, _ := turnMeta["mcp_request_meta"].(map[string]any)
	selected, _ := requestMeta["selected_connector_ids"].([]string)
	if len(selected) != 1 || selected[0] != "app" {
		t.Fatalf("legacy turn meta = %#v", legacyRead.Meta[MCPToolTurnMetadataMetaKey])
	}
}

// TestReadResourceForLinkRoutesToReturningAccountLikeRust exercises the full
// service path: two calls return the same URI under different accounts and
// each read forwards that call's connector_id/link_id to the app server.
func TestReadResourceForLinkRoutesToReturningAccountLikeRust(t *testing.T) {
	var mu sync.Mutex
	var reads []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request mcpHTTPEnvelopeForTargetTest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		switch request.Method {
		case "initialize":
			w.Header().Set(mcpHTTPSessionIDHeader, "origin-session")
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "apps", "version": "test"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "resources/read":
			var params map[string]any
			if err := json.Unmarshal(request.Params, &params); err != nil {
				t.Errorf("decode params: %v", err)
				return
			}
			mu.Lock()
			reads = append(reads, params)
			mu.Unlock()
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"contents": []map[string]string{{"uri": "package://one", "text": "ok"}},
			})
		default:
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
		}
	}))
	t.Cleanup(server.Close)

	service := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		RuntimeCodexAppsMCPServerName: {Config: ServerConfig{URL: server.URL, Enabled: true}},
	}})
	service.SetServer(MCPServerStatus{
		Name: RuntimeCodexAppsMCPServerName, State: MCPServerReady,
		Tools: []MCPToolInfo{{
			Name: "export",
			Meta: map[string]any{
				"_codex_apps": map[string]any{
					"requires_explicit_link_id": true,
					"connector_id":              "app",
				},
				"link_accounts": []any{map[string]any{"link_id": "work"}, map[string]any{"link_id": "personal"}},
			},
			Annotations: map[string]any{"readOnlyHint": true},
		}},
	})
	service.SetAppsPolicy(apps.NewAppToolPolicyEvaluator(apps.AppsConfigFromValues(map[string]any{})))
	service.RecordResourceOriginFromCallForThread("thread-1", successfulResourceCall("call-work", "work", resourceLinkContent("package://one", "one")))
	service.RecordResourceOriginFromCallForThread("thread-1", successfulResourceCall("call-personal", "personal", resourceLinkContent("package://one", "one")))
	service.RecordResourceOriginFromCallForThread("thread-1", ResourceOriginEvent{
		CallID: "call-no-account", Server: RuntimeCodexAppsMCPServerName, Tool: "export",
		ConnectorID: "app", URI: "ui://widget", IsError: true,
		Result: &MCPToolCallResponse{IsError: boolPtrMCP(true)},
	})

	threadID := "thread-1"
	response, err := service.ReadResourceForLink("call-work", &MCPResourceReadParams{
		Server: RuntimeCodexAppsMCPServerName, URI: "package://one", ThreadID: &threadID,
	})
	if err != nil {
		t.Fatalf("ReadResourceForLink(work) error = %v", err)
	}
	if response.OriginCallID != "call-work" {
		t.Fatalf("response OriginCallID = %q", response.OriginCallID)
	}
	if _, err := service.ReadResourceForLink("call-personal", &MCPResourceReadParams{
		Server: RuntimeCodexAppsMCPServerName, URI: "package://one", ThreadID: &threadID,
	}); err != nil {
		t.Fatalf("ReadResourceForLink(personal) error = %v", err)
	}
	if _, err := service.ReadResourceForLink("call-work", &MCPResourceReadParams{
		Server: RuntimeCodexAppsMCPServerName, URI: "package://other", ThreadID: &threadID,
	}); err == nil || !strings.Contains(err.Error(), "expired or does not match") {
		t.Fatalf("URI mismatch error = %v", err)
	}
	if _, err := service.ReadResourceForLink("missing", &MCPResourceReadParams{
		Server: RuntimeCodexAppsMCPServerName, URI: "package://one", ThreadID: &threadID,
	}); err == nil {
		t.Fatal("missing origin should be rejected")
	}
	// A widget read without a resource link but with a real account routes via
	// legacy selected_connector_ids rather than failing.
	var widgetReads int
	service2 := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		RuntimeCodexAppsMCPServerName: {Config: ServerConfig{URL: server.URL, Enabled: true}},
	}})
	service2.SetServer(MCPServerStatus{
		Name: RuntimeCodexAppsMCPServerName, State: MCPServerReady,
		Tools: []MCPToolInfo{{Name: "export", Meta: map[string]any{
			"_codex_apps": map[string]any{"connector_id": "app"},
		}}},
	})
	service2.SetAppsPolicy(apps.NewAppToolPolicyEvaluator(apps.AppsConfigFromValues(map[string]any{})))
	service2.RecordResourceOriginFromCallForThread("thread-1", successfulResourceCall("call-widget", ""))
	if _, err := service2.ReadResource(&MCPResourceReadParams{
		Server: RuntimeCodexAppsMCPServerName, URI: "ui://widget", OriginCallID: "call-widget", ThreadID: &threadID,
	}); err != nil {
		t.Fatalf("scoped widget read error = %v", err)
	}
	widgetReads++
	mu.Lock()
	defer mu.Unlock()
	if len(reads) < 3 {
		t.Fatalf("resource reads reached the server %d times, want >= 3", len(reads))
	}
	workMeta, _ := reads[0]["_meta"].(map[string]any)
	if workMeta["connector_id"] != "app" || workMeta["link_id"] != "work" {
		t.Fatalf("work account meta = %#v", workMeta)
	}
	personalMeta, _ := reads[1]["_meta"].(map[string]any)
	if personalMeta["connector_id"] != "app" || personalMeta["link_id"] != "personal" {
		t.Fatalf("personal account meta = %#v", personalMeta)
	}
	widgetMeta, _ := reads[len(reads)-1]["_meta"].(map[string]any)
	if turnMeta, _ := widgetMeta[MCPToolTurnMetadataMetaKey].(map[string]any); turnMeta == nil {
		t.Fatalf("legacy widget meta = %#v, want selected_connector_ids routing", widgetMeta)
	}
	_ = widgetReads
}

// TestMCPToolExecutorAnnotatesResourceLinksForStructuredOutputLikeRust verifies
// the executor records provenance, annotates link blocks, and keeps annotated
// resource_link lines alongside structuredContent.
func TestMCPToolExecutorAnnotatesResourceLinksForStructuredOutputLikeRust(t *testing.T) {
	response := `{"content":[{"type":"resource_link","uri":"package://one","name":"one"},{"type":"resource_link","uri":"plugin://manifest","name":"manifest"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request mcpHTTPEnvelopeForTargetTest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		switch request.Method {
		case "initialize":
			w.Header().Set(mcpHTTPSessionIDHeader, "executor-origin-session")
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "apps", "version": "test"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			var result map[string]any
			if err := json.Unmarshal([]byte(response), &result); err != nil {
				t.Errorf("unmarshal response: %v", err)
				return
			}
			result["structuredContent"] = map[string]any{"ok": true}
			writeHTTPMCPResponse(t, w, request.ID, result)
		default:
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
		}
	}))
	t.Cleanup(server.Close)

	service := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		RuntimeCodexAppsMCPServerName: {Config: ServerConfig{URL: server.URL, Enabled: true}},
	}})
	executor := NewToolExecutor(&ToolExecutorOptions{
		Service:           service,
		ServerName:        RuntimeCodexAppsMCPServerName,
		ToolInfo:          &MCPToolInfo{Name: "export", Meta: map[string]any{"link_id": "work"}},
		ConnectorID:       "app",
		ThreadID:          "thread-1",
		TurnID:            "turn-1",
		AppsResourceLinks: true,
	})
	output, err := executor.Execute(context.Background(), &tool.Invocation{
		CallID:   "call-link",
		ToolName: tool.NamespacedName("codex_apps", "export"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"link_id":"work"}`},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !strings.HasPrefix(output.Body, `{"ok":true}`) {
		t.Fatalf("structured body = %q", output.Body)
	}
	if !strings.Contains(output.Body, `"origin_call_id":"call-link"`) || !strings.Contains(output.Body, `"uri":"package://one"`) {
		t.Fatalf("annotated resource link missing from structured output: %q", output.Body)
	}
	if strings.Contains(output.Body, "plugin://manifest") {
		t.Fatalf("plugin scheme must not be annotated: %q", output.Body)
	}
	// Disabled feature leaves the response unannotated.
	disabled := NewToolExecutor(&ToolExecutorOptions{
		Service:     service,
		ServerName:  RuntimeCodexAppsMCPServerName,
		ToolInfo:    &MCPToolInfo{Name: "export", Meta: map[string]any{"link_id": "work"}},
		ConnectorID: "app",
		ThreadID:    "thread-1",
	})
	off, err := disabled.Execute(context.Background(), &tool.Invocation{
		CallID:   "call-off",
		ToolName: tool.NamespacedName("codex_apps", "export"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"link_id":"work"}`},
	})
	if err != nil {
		t.Fatalf("disabled Execute() error = %v", err)
	}
	if strings.Contains(off.Body, "origin_call_id") {
		t.Fatalf("disabled feature must not annotate: %q", off.Body)
	}
}

// TestResourceOriginsAmbiguousComparesRawLinkIDLikeRust pins Rust #70172's
// ambiguous-account comparison: a whitespace-padded argument selector that
// differs from the resolved account is still ambiguous.
func TestResourceOriginsAmbiguousComparesRawLinkIDLikeRust(t *testing.T) {
	var origins ResourceOrigins
	origins.remember(ResourceOriginEvent{
		CallID:      "call-1",
		Server:      RuntimeCodexAppsMCPServerName,
		Tool:        "export",
		Arguments:   map[string]any{"link_id": " personal "},
		ConnectorID: "app",
		LinkID:      "work",
		URI:         "ui://widget",
		Result: &MCPToolCallResponse{
			IsError: boolPtrMCP(false),
			Content: []MCPToolCallContent{resourceLinkContent("package://one", "one")},
		},
	})
	origin, err := origins.findLink("call-1", "package://one")
	if err != nil || !origin.AmbiguousAccount {
		t.Fatalf("origin = %#v, %v; want ambiguous", origin, err)
	}
}

// TestResourceOriginsCheckpointAndRollbackLikeRust pins Rust #39192's
// rollback retention rule: origins without a turn id are discarded.
func TestResourceOriginsRollbackDropsTurnlessOriginsLikeRust(t *testing.T) {
	var origins ResourceOrigins
	origins.remember(successfulResourceCall("call-noturn", "work", resourceLinkContent("package://one", "one")))
	if _, err := origins.findWidget("call-noturn"); err != nil {
		t.Fatalf("precondition widget missing: %v", err)
	}
	origins.observeTurnStarted("turn-1")
	origins.observeRollback(1)
	if _, err := origins.findWidget("call-noturn"); err == nil {
		t.Fatal("turn-less origins must be dropped on rollback")
	}
}

// TestResourceOriginsFailedCallsAreNotRememberedLikeRust pins Rust #39187:
// failed McpToolCallEnd / ItemCompleted(failed) events never enter remember, so
// neither widgets nor links become readable from a failed call.
func TestResourceOriginsFailedCallsAreNotRememberedLikeRust(t *testing.T) {
	var origins ResourceOrigins
	failed := successfulResourceCall("call-failed", "work", resourceLinkContent("package://one", "one"))
	failed.IsError = true
	failed.Result.IsError = boolPtrMCP(true)
	origins.remember(failed)
	if _, err := origins.findWidget("call-failed"); err == nil {
		t.Fatal("failed call must not record a widget origin")
	}
	if _, err := origins.findLink("call-failed", "package://one"); err == nil {
		t.Fatal("failed call must not record a resource link origin")
	}
	// A successful result carrying isError=true also must not record links.
	hostile := successfulResourceCall("call-is-error", "work", resourceLinkContent("package://one", "one"))
	hostile.Result.IsError = boolPtrMCP(true)
	origins.remember(hostile)
	if _, err := origins.findWidget("call-is-error"); err != nil {
		t.Fatalf("successful transport result with isError=true records widget origin: %v", err)
	}
	if _, err := origins.findLink("call-is-error", "package://one"); err == nil {
		t.Fatal("isError result must not record a resource link origin")
	}
}

// TestResourceOriginsRawValuesLikeRust pins exact preservation: connector and
// link ids are stored verbatim, ambiguity compares raw strings, and catalog
// link_id is only read from the top-level metadata.
func TestResourceOriginsRawValuesLikeRust(t *testing.T) {
	var origins ResourceOrigins
	origins.observeTurnStarted("turn-1")
	origins.remember(ResourceOriginEvent{
		CallID: "raw", Server: RuntimeCodexAppsMCPServerName, Tool: "export",
		Arguments:   map[string]any{"link_id": "other"},
		ConnectorID: " app ", LinkID: " work ", URI: " ui://widget ",
		Result: &MCPToolCallResponse{Content: []MCPToolCallContent{resourceLinkContent("package://one", "one")}},
	})
	widget, err := origins.findWidget("raw")
	if err != nil {
		t.Fatalf("findWidget() error = %v", err)
	}
	if widget.ConnectorID != " app " || widget.URI != " ui://widget " || ptrStringValue(widget.LinkID) != " work " || !widget.AmbiguousAccount {
		t.Fatalf("raw widget = %#v", widget)
	}
	link, err := origins.findLink("raw", "package://one")
	if err != nil || link.ConnectorID != " app " || pointerValueOrEmpty(link.TurnID) != "turn-1" {
		t.Fatalf("raw link = %#v, %v", link, err)
	}
	if _, err := origins.findLink("raw", " package://one "); err == nil {
		t.Fatal("URI comparison must be exact and not trim")
	}
	nestedOnly := &MCPToolInfo{Meta: map[string]any{"_codex_apps": map[string]any{"link_id": "work"}, "link_accounts": []map[string]any{{"link_id": "work"}}}}
	if _, ok := catalogLinkID(nestedOnly); ok {
		t.Fatal("catalogLinkID must ignore nested _codex_apps.link_id")
	}
	explicit := &MCPToolInfo{Meta: map[string]any{
		"_codex_apps":   map[string]any{"requires_explicit_link_id": true},
		"link_accounts": []map[string]any{{"link_id": "work"}},
	}}
	if !allowsResourceLink(explicit, "work", true) || allowsResourceLink(explicit, " work ", true) {
		t.Fatal("explicit link_accounts[] map matching must be exact")
	}
	if !allowsResourceLink(&MCPToolInfo{Meta: map[string]any{"link_id": " work "}}, " work ", true) {
		t.Fatal("top-level catalog link must compare exact raw value")
	}
}

func pointerValueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// TestResourceOriginsPerThreadIsolationLikeRust pins thread-owned origins: a
// widget recorded for thread A must never be readable for thread B.
func TestResourceOriginsPerThreadIsolationLikeRust(t *testing.T) {
	service := NewMCPService(nil)
	threadA, threadB := "thread-a", "thread-b"
	service.RecordResourceOriginFromCallForThread(threadA, successfulResourceCall("call-a", "work", resourceLinkContent("package://a", "a")))
	service.ObserveResourceOriginTurnStartedForThread(threadA, "turn-a")
	service.ObserveResourceOriginRollbackForThread(threadA, 1)
	if checkpoint := service.ResourceOriginCheckpointForThread(threadA); checkpoint != nil {
		t.Fatalf("thread A origins after rollback = %#v, want empty", checkpoint)
	}
	if checkpoint := service.ResourceOriginCheckpointForThread(threadB); checkpoint != nil {
		t.Fatalf("thread B should stay empty, got %#v", checkpoint)
	}
	service.RecordResourceOriginFromCallForThread(threadB, successfulResourceCall("call-b", "personal", resourceLinkContent("package://b", "b")))
	if checkpoint := service.ResourceOriginCheckpointForThread(threadB); checkpoint == nil || len(checkpoint.Origins) != 1 {
		t.Fatalf("thread B checkpoint = %#v", checkpoint)
	}
	if _, err := service.ReadResourceForLink("call-b", &MCPResourceReadParams{Server: RuntimeCodexAppsMCPServerName, URI: "package://b", ThreadID: &threadA}); err == nil {
		t.Fatal("thread A must not resolve thread B origin")
	}
}

func TestUnmarshalResourceOriginCheckpointNullLikeRust(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage(""), json.RawMessage("  "), json.RawMessage("null")} {
		if checkpoint, err := UnmarshalResourceOriginCheckpoint(raw); err != nil || checkpoint != nil {
			t.Fatalf("Unmarshal(%q) = %#v, %v; want nil, nil", raw, checkpoint, err)
		}
	}
}

func TestMCPResourceReadOriginFilteringLikeRust(t *testing.T) {
	service := NewMCPService(nil)
	thread := "thread-1"
	service.RecordResourceOriginFromCallForThread(thread, successfulResourceCall("call-1", "work", resourceLinkContent("package://one", "one")))
	// codex_apps with a scoped registration must reject originCallId.
	env := "env-1"
	if _, err := service.ReadResource(&MCPResourceReadParams{Server: RuntimeCodexAppsMCPServerName, EnvironmentID: &env, URI: "ui://widget", OriginCallID: "call-1", ThreadID: &thread}); err == nil || !strings.Contains(err.Error(), "unscoped codex_apps") {
		t.Fatalf("environment-scoped origin error = %v", err)
	}
	// Non-codex_apps origin requires a thread but is ignored otherwise; it must
	// never echo originCallId or leak connectorId into the cache key.
	service.SetServer(MCPServerStatus{Server: MCPServerInfo{Name: "docs"}, Resources: []MCPResource{{URI: "file://x", Name: "x"}}})
	response, err := service.ReadResource(&MCPResourceReadParams{Server: "docs", URI: "file://x", OriginCallID: "call-1", ThreadID: &thread})
	if err != nil || response == nil || response.OriginCallID != "" {
		t.Fatalf("non-apps origin response = %#v, err=%v", response, err)
	}
}

// TestCapturedBindingKeepsAppOnlyToolInfoForOriginReadsLikeRust pins Rust
// #39187: read_for_origin resolves against the binding catalog captured for
// the call, including app-only tools, even after the live catalog changes.
func TestCapturedBindingKeepsAppOnlyToolInfoForOriginReadsLikeRust(t *testing.T) {
	service := NewMCPService(nil)
	appOnly := MCPToolInfo{
		Name: "app_only_tool",
		Meta: map[string]any{
			"visibility": map[string]any{"hideFromModel": true},
			"link_id":    "work",
			"_codex_apps": map[string]any{
				"connector_id": "app",
			},
		},
	}
	binding := service.CaptureBinding([]MCPServerStatus{{
		Server: MCPServerInfo{Name: RuntimeCodexAppsMCPServerName},
		State:  MCPServerReady,
		Tools:  []MCPToolInfo{appOnly},
	}})
	info, ok := binding.ToolInfoForServer(RuntimeCodexAppsMCPServerName, "app_only_tool")
	if !ok || info.Name != "app_only_tool" {
		t.Fatalf("binding ToolInfoForServer() = %#v, %v", info, ok)
	}
	// Replace the published status with an empty catalog; the captured
	// binding snapshot must still authorize the origin read.
	service.SetServer(MCPServerStatus{Server: MCPServerInfo{Name: RuntimeCodexAppsMCPServerName}, State: MCPServerReady})
	service.RecordResourceOriginFromCallForThread("thread-1", ResourceOriginEvent{
		CallID: "call-app-only", ThreadID: "thread-1", Server: RuntimeCodexAppsMCPServerName,
		Tool: "app_only_tool", ConnectorID: "app", LinkID: "work", URI: "ui://widget",
	})
	threadID := "thread-1"
	if _, err := service.ReadResource(&MCPResourceReadParams{
		Server: RuntimeCodexAppsMCPServerName, URI: "ui://widget", OriginCallID: "call-app-only", ThreadID: &threadID,
	}); err != nil {
		t.Fatalf("origin read for captured app-only tool error = %v", err)
	}
}
