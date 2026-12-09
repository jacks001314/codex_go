package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/session"
)

// Rust #65815 adds useSearchMcp to thread/start, thread/resume and thread/fork.
// The field is a tri-state: omitted preserves routing, true selects MCP search,
// and false selects native web search.
func TestThreadSearchMcpProtocolParamsLikeRust(t *testing.T) {
	var start ThreadStartParams
	if err := json.Unmarshal([]byte(`{"useSearchMcp":true}`), &start); err != nil {
		t.Fatalf("thread/start decode: %v", err)
	}
	if start.UseSearchMcp == nil || !*start.UseSearchMcp {
		t.Fatalf("thread/start useSearchMcp = %#v", start.UseSearchMcp)
	}
	var resume ThreadResumeParams
	if err := json.Unmarshal([]byte(`{"threadId":"t","useSearchMcp":false}`), &resume); err != nil {
		t.Fatalf("thread/resume decode: %v", err)
	}
	if resume.UseSearchMcp == nil || *resume.UseSearchMcp {
		t.Fatalf("thread/resume useSearchMcp = %#v", resume.UseSearchMcp)
	}
	var fork ThreadForkParams
	if err := json.Unmarshal([]byte(`{"threadId":"t","useSearchMcp":true}`), &fork); err != nil {
		t.Fatalf("thread/fork decode: %v", err)
	}
	if fork.UseSearchMcp == nil || !*fork.UseSearchMcp {
		t.Fatalf("thread/fork useSearchMcp = %#v", fork.UseSearchMcp)
	}

	for _, value := range []any{ThreadStartParams{UseSearchMcp: boolPtr(false)}, ThreadResumeParams{ThreadID: "t", UseSearchMcp: boolPtr(true)}, ThreadForkParams{ThreadID: "t", UseSearchMcp: boolPtr(false)}} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal %T: %v", value, err)
		}
		if !strings.Contains(string(data), `"useSearchMcp"`) {
			t.Fatalf("%T did not serialize useSearchMcp: %s", value, data)
		}
	}
	for _, value := range []any{ThreadStartParams{}, ThreadResumeParams{ThreadID: "t"}, ThreadForkParams{ThreadID: "t"}} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal %T: %v", value, err)
		}
		if strings.Contains(string(data), `"useSearchMcp"`) {
			t.Fatalf("%T serialized an omitted useSearchMcp: %s", value, data)
		}
	}
}

// The typed selection belongs to the thread's config override snapshot, so a
// fork inherits it unless it overrides it and a cold resume can replace it.
func TestThreadUseSearchMcpPersistsAcrossStartForkAndResumeLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRouter(store)
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:          t.TempDir(),
		Prompt:       "search backend",
		UseSearchMcp: boolPtr(true),
	}))
	if start.Error != nil {
		t.Fatalf("thread/start error: %+v", start.Error)
	}
	threadID := start.Result.(*ThreadStartResponse).Thread.ID
	record, err := store.Load(session.ThreadID(threadID))
	if err != nil {
		t.Fatalf("load started thread: %v", err)
	}
	if got := threadRecordConfigOverrides(record)["use_search_mcp"]; got != true {
		t.Fatalf("thread/start persisted use_search_mcp = %#v", got)
	}
	materializeThreadRolloutForTest(t, router, store, threadID)

	fork := router.Handle(requestWithParams(t, IntID(2), MethodThreadFork, ThreadForkParams{ThreadID: threadID}))
	if fork.Error != nil {
		t.Fatalf("thread/fork(inherit) error: %+v", fork.Error)
	}
	forkID := fork.Result.(*ThreadForkResponse).Thread.ID
	forkRecord, err := store.Load(session.ThreadID(forkID))
	if err != nil {
		t.Fatalf("load inherited fork: %v", err)
	}
	if got := threadRecordConfigOverrides(forkRecord)["use_search_mcp"]; got != true {
		t.Fatalf("plain fork inherited use_search_mcp = %#v, want true", got)
	}

	overridden := router.Handle(requestWithParams(t, IntID(3), MethodThreadFork, ThreadForkParams{
		ThreadID:     threadID,
		UseSearchMcp: boolPtr(false),
	}))
	if overridden.Error != nil {
		t.Fatalf("thread/fork(override) error: %+v", overridden.Error)
	}
	overriddenRecord, err := store.Load(session.ThreadID(overridden.Result.(*ThreadForkResponse).Thread.ID))
	if err != nil {
		t.Fatalf("load overridden fork: %v", err)
	}
	if got := threadRecordConfigOverrides(overriddenRecord)["use_search_mcp"]; got != false {
		t.Fatalf("overridden fork use_search_mcp = %#v, want false", got)
	}

	resumeRequest := requestWithParams(t, IntID(4), MethodThreadResume, ThreadResumeParams{
		ThreadID:     threadID,
		UseSearchMcp: boolPtr(false),
	})
	runtime := NewRuntimeRouter(RuntimeServices{ThreadRouter: router})
	if err := runtime.persistThreadResumeConfigSnapshot(threadID, resumeRequest); err != nil {
		t.Fatalf("persistThreadResumeConfigSnapshot error: %v", err)
	}
	record, err = store.Load(session.ThreadID(threadID))
	if err != nil {
		t.Fatalf("reload resumed thread: %v", err)
	}
	if got := threadRecordConfigOverrides(record)["use_search_mcp"]; got != false {
		t.Fatalf("thread/resume persisted use_search_mcp = %#v, want false", got)
	}

	// Keep the config contract explicit: string-form overrides decode too.
	if got := (&config.Config{Values: map[string]any{"use_search_mcp": "true"}}); func() bool {
		selected, ok := got.UseSearchMcp()
		return ok && selected
	}() != true {
		t.Fatal("config.UseSearchMcp did not decode the string form")
	}
}

// Mirrors Rust spec_plan_tests::search_mcp_assignment_skips_native_tools_without_discovery.
func TestSearchMCPSelectionSkipsNativeWebSearchToolsLikeRust(t *testing.T) {
	capabilities := model.ProviderCapabilities{WebSearch: true}
	info := &model.ModelInfo{}
	for _, choice := range []*bool{nil, boolPtr(false), boolPtr(true)} {
		for _, standalone := range []bool{false, true} {
			cfg := &config.Config{Values: map[string]any{}}
			if choice != nil {
				cfg.Values[config.UseSearchMcpConfigKey] = *choice
			}
			got := hostedWebSearchToolAllowed(cfg, standalone, capabilities, info, nil)
			want := !standalone
			if got != want {
				t.Fatalf("choice=%v standalone=%v hosted allowed = %v, want %v", choiceValue(choice), standalone, got, want)
			}
		}
	}
	cfg := &config.Config{Values: map[string]any{
		"use_search_mcp": true,
		"features":       map[string]any{"apps": true},
	}}
	chatGPT := &auth.AuthDotJSON{AuthMode: "chatgpt"}
	if !searchMCPNativeSearchSuppressed(cfg, chatGPT) {
		t.Fatal("Search MCP with Apps and ChatGPT auth must suppress native search")
	}
	if searchMCPNativeSearchSuppressed(cfg, &auth.AuthDotJSON{AuthMode: "api-key"}) {
		t.Fatal("API-key auth must keep native web search")
	}
	if searchMCPNativeSearchSuppressed(cfg, nil) {
		t.Fatal("missing auth must keep native web search")
	}
	if searchMCPNativeSearchSuppressed(&config.Config{Values: map[string]any{
		"use_search_mcp": true,
		"features":       map[string]any{"apps": false},
	}}, chatGPT) {
		t.Fatal("Apps disabled must keep native web search")
	}
	required := &config.Config{Values: cfg.Values, Requirements: &config.ConfigRequirements{
		FeatureRequirements: map[string]bool{"standalone_web_search": true},
	}}
	if searchMCPNativeSearchSuppressed(required, chatGPT) {
		t.Fatal("managed standalone web search must keep native web search")
	}
}

func choiceValue(choice *bool) any {
	if choice == nil {
		return nil
	}
	return *choice
}

// Mirrors Rust search_mcp::check_web_run_policy / check_raw_web_run.
func TestSearchMCPWebRunPolicyLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name    string
		values  map[string]any
		wantErr string
	}{
		{name: "unspecified allows", values: map[string]any{"web_search": "cached"}},
		{name: "managed mcp", values: map[string]any{"use_search_mcp": true, "web_search": "live"}},
		{name: "native selection rejects", values: map[string]any{"use_search_mcp": false, "web_search": "live"}, wantErr: "Client selected native web search"},
		{name: "disabled mode", values: map[string]any{"use_search_mcp": true, "web_search": "disabled"}, wantErr: "Web search is disabled"},
		{name: "standalone feature requires native", values: map[string]any{
			"use_search_mcp": true,
			"web_search":     "live",
			"features":       map[string]any{"standalone_web_search": true},
		}, wantErr: "Search settings require native web search"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSearchWebRunPolicy(&config.Config{Values: tc.values})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkSearchWebRunPolicy error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("checkSearchWebRunPolicy error = %v, want %q", err, tc.wantErr)
			}
		})
	}

	disabled := &config.Config{
		Values:       map[string]any{"web_search": "live"},
		Requirements: &config.ConfigRequirements{AllowedWebSearchModes: []config.WebSearchMode{"disabled"}},
	}
	if err := checkSearchWebRunPolicy(disabled); err == nil || !strings.Contains(err.Error(), "disabled by admin policy") {
		t.Fatalf("disabled admin policy error = %v", err)
	}

	for _, tc := range []struct {
		name   string
		server string
		tool   string
		meta   any
		want   bool
	}{
		{name: "registered web run", server: "codex_apps", tool: "search_service.web_run", want: true},
		{name: "service variant", server: "codex_apps", tool: "search_service__service2.web_run", want: true},
		{name: "other action", server: "codex_apps", tool: "search_service.legal_search"},
		{name: "resource metadata", server: "codex_apps", tool: "search_service.legal_search", meta: map[string]any{
			"codex_apps": map[string]any{"resource_uri": "/connector_openai_search_service/link_search/web_run"},
		}, want: true},
		{name: "other server", server: "other", tool: "search_service.web_run"},
	} {
		if got := isSearchWebRunTool(tc.server, tc.tool, tc.meta); got != tc.want {
			t.Fatalf("%s: isSearchWebRunTool = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRawSearchWebRunUsesThreadSelectionLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	threadRouter := NewRouter(store)
	runtime := NewRuntimeRouter(RuntimeServices{ThreadRouter: threadRouter})
	now := fixedTime()
	for _, tc := range []struct {
		name    string
		config  map[string]any
		wantErr string
	}{
		{name: "unspecified", config: map[string]any{}},
		{name: "managed mcp", config: map[string]any{"use_search_mcp": true}, wantErr: "Search MCP requires an executing model step"},
		{name: "native selection", config: map[string]any{"use_search_mcp": false}, wantErr: "Client selected native web search"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			threadID := session.ThreadID("raw-search-" + strings.ReplaceAll(tc.name, " ", "-"))
			record := &session.Record{
				ID:        threadID,
				SessionID: string(threadID),
				CreatedAt: now,
				UpdatedAt: now,
				RecencyAt: now,
				Metadata:  session.Metadata{CWD: t.TempDir(), Extra: map[string]any{"config": tc.config}},
			}
			if err := store.Create(record); err != nil {
				t.Fatalf("create thread: %v", err)
			}
			err := runtime.checkRawSearchWebRun(string(threadID))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkRawSearchWebRun() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("checkRawSearchWebRun() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestRawSearchWebRunRPCEnforcesThreadSelectionLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	runtime := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	threadID := session.ThreadID("raw-search-rpc")
	now := fixedTime()
	if err := store.Create(&session.Record{
		ID: threadID, SessionID: string(threadID), CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Extra: map[string]any{"config": map[string]any{"use_search_mcp": true}}},
	}); err != nil {
		t.Fatalf("create thread: %v", err)
	}
	response := runtime.Handle(requestWithParams(t, IntID(1), MethodMCPServerToolCall, mcp.MCPToolCallParams{
		ThreadID: string(threadID), Server: mcp.RuntimeCodexAppsMCPServerName, Tool: "search_service.web_run",
	}))
	if response.Error == nil || !strings.Contains(response.Error.Message, "Search MCP requires an executing model step") {
		t.Fatalf("raw Search RPC error = %#v", response.Error)
	}
}

func TestSearchMCPHooksCannotBypassManagedSelectionLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	runtime := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	threadID := session.ThreadID("search-hook-policy")
	now := fixedTime()
	if err := store.Create(&session.Record{
		ID: threadID, SessionID: string(threadID), CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Extra: map[string]any{"config": map[string]any{"use_search_mcp": true}}},
	}); err != nil {
		t.Fatalf("create thread: %v", err)
	}
	_, err := runtime.Execute(context.Background(), HookMcpCall{
		ThreadID: string(threadID), Server: mcp.RuntimeCodexAppsMCPServerName, Tool: "search_service.web_run",
	})
	if err == nil || !strings.Contains(err.Error(), "Search MCP requires an executing model step") {
		t.Fatalf("Search hook policy error = %v", err)
	}
}
