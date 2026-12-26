package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"codex_go/appserver"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

type searchMCPCompactRouterStub struct {
	resumeParams json.RawMessage
	methods      []appserver.Method
}

func (r *searchMCPCompactRouterStub) SetNotificationSink(appserver.NotificationSink) {}
func (r *searchMCPCompactRouterStub) Close() error                                   { return nil }
func (r *searchMCPCompactRouterStub) Handle(request *appserver.Request) *appserver.Response {
	r.methods = append(r.methods, request.Method)
	switch request.Method {
	case appserver.MethodInitialize:
		return appserver.OK(request.ID, &appserver.InitializeResponse{})
	case appserver.MethodThreadResume:
		r.resumeParams = append(json.RawMessage(nil), request.Params...)
		return appserver.OK(request.ID, &appserver.ThreadResumeResponse{})
	case appserver.MethodThreadCompactStart:
		return appserver.OK(request.ID, &appserver.ThreadCompactStartResponse{})
	default:
		return appserver.ErrorResponse(request.ID, -32601, "unexpected method", nil)
	}
}

func TestInteractiveLocalCompactCommandPinsSearchMCPPreferenceLikeRust(t *testing.T) {
	router := &searchMCPCompactRouterStub{}
	state := codextui.NewState(nil)
	state.SetThreadID("thread-compact")
	command := interactiveLocalCompactStartCommand(context.Background(), state, func() interactiveCompactRouter { return router }, true)
	started, ok := command("thread-compact")().(codextea.StreamStartedMsg)
	if !ok {
		t.Fatal("local compact command did not start a message stream")
	}
	for range started.Messages {
	}
	if len(router.methods) != 3 || router.methods[1] != appserver.MethodThreadResume {
		t.Fatalf("compact methods = %#v", router.methods)
	}
	var payload struct {
		UseSearchMcp *bool `json:"useSearchMcp"`
	}
	if err := json.Unmarshal(router.resumeParams, &payload); err != nil {
		t.Fatalf("decode resume params: %v", err)
	}
	if payload.UseSearchMcp == nil || !*payload.UseSearchMcp {
		t.Fatalf("compact resume params = %s, want useSearchMcp=true", router.resumeParams)
	}
}

func TestInteractiveLocalCompactCommandPinsLaunchPreferenceLikeRust(t *testing.T) {
	root := &cli.RootOptions{PreferSearchMCP: searchMCPBool(true)}
	router := &searchMCPCompactRouterStub{}
	state := codextui.NewState(nil)
	state.SetThreadID("thread-compact")
	command := interactiveLocalCompactStartCommand(context.Background(), state, func() interactiveCompactRouter { return router }, effectiveSearchMCPPreference(root))
	started, ok := command("thread-compact")().(codextea.StreamStartedMsg)
	if !ok {
		t.Fatal("local compact command did not start a message stream")
	}
	for range started.Messages {
	}
	var payload struct {
		UseSearchMcp *bool `json:"useSearchMcp"`
	}
	if err := json.Unmarshal(router.resumeParams, &payload); err != nil {
		t.Fatalf("decode resume params: %v", err)
	}
	if payload.UseSearchMcp == nil || !*payload.UseSearchMcp {
		t.Fatalf("pinned compact resume params = %s, want useSearchMcp=true", router.resumeParams)
	}
}

func TestInteractiveLocalCompactResumeCarriesSearchMCPPreferenceLikeRust(t *testing.T) {
	router := &searchMCPCompactRouterStub{}
	if err := localCompactEnsureThreadLoaded(router, "thread-compact", true); err != nil {
		t.Fatalf("localCompactEnsureThreadLoaded: %v", err)
	}
	var payload struct {
		UseSearchMcp *bool `json:"useSearchMcp"`
	}
	if err := json.Unmarshal(router.resumeParams, &payload); err != nil {
		t.Fatalf("decode resume params: %v", err)
	}
	if payload.UseSearchMcp == nil || !*payload.UseSearchMcp {
		t.Fatalf("compact resume params = %s, want useSearchMcp=true", router.resumeParams)
	}
}

func TestEmbeddedAgentsOverviewStartParamsCarriesSearchMCPPreferenceLikeRust(t *testing.T) {
	source := &embeddedAgentsDashboardSource{
		store:           session.NewStore(t.TempDir()),
		preferSearchMcp: true,
	}
	params := source.startParams("/tmp/project")
	if params.UseSearchMcp == nil || !*params.UseSearchMcp {
		t.Fatalf("dashboard start params = %#v, want useSearchMcp=true", params.UseSearchMcp)
	}
	source.preferSearchMcp = false
	params = source.startParams("/tmp/project")
	if params.UseSearchMcp != nil {
		t.Fatalf("disabled dashboard start params = %#v, want nil", params.UseSearchMcp)
	}
}

// TestEmbeddedAgentsOverviewStartCarriesPinnedSearchMCPPreferenceLikeRust proves
// the dashboard's real StartSession path forwards the launch-owned preference
// all the way into the persisted thread config rather than only into a helper
// struct.
func TestEmbeddedAgentsOverviewStartCarriesPinnedSearchMCPPreferenceLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	store := newEmbeddedDashboardTestStore(t)
	source := newEmbeddedAgentsDashboardSource(store, nil)
	source.preferSearchMcp = true
	started, err := source.StartSession(t.TempDir())
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	if started == nil || started.Thread == nil || strings.TrimSpace(started.Thread.ID) == "" {
		t.Fatal("StartSession() returned no thread id")
	}
	record, err := store.Read(session.ThreadID(started.Thread.ID), true, false)
	if err != nil {
		t.Fatalf("Read(started) error = %v", err)
	}
	overrides, _ := record.Metadata.Extra["config"].(map[string]any)
	if selected, ok := overrides["use_search_mcp"].(bool); !ok || !selected {
		t.Fatalf("persisted dashboard thread config = %#v, want use_search_mcp=true", overrides)
	}
}

// TestLocalSessionBackendResumeSendsPinnedSearchMCPPreferenceLikeRust verifies
// the actual wire payload built by the embedded TUI resume path. Router-side
// persistence on cold resume is covered by
// TestThreadUseSearchMcpPersistsAcrossStartForkAndResumeLikeRust.
func TestLocalSessionBackendResumeSendsPinnedSearchMCPPreferenceLikeRust(t *testing.T) {
	backend := &interactiveLocalSessionBackend{preferSearchMcp: true}

	cases := []struct {
		name   string
		params any
		want   string
	}{
		{name: "omitted defaults true", params: appserver.ThreadResumeParams{ThreadID: "thread-search-resume"}, want: "true"},
		{name: "explicit false wins", params: appserver.ThreadResumeParams{ThreadID: "thread-search-resume", UseSearchMcp: searchMCPBool(false)}, want: "false"},
	}
	for _, tc := range cases {
		raw, err := backend.searchMCPRequestParams(tc.params)
		if err != nil {
			t.Fatalf("%s: searchMCPRequestParams: %v", tc.name, err)
		}
		var payload struct {
			UseSearchMcp *bool `json:"useSearchMcp"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("%s: decode payload: %v", tc.name, err)
		}
		if payload.UseSearchMcp == nil {
			t.Fatalf("%s: payload = %s, want useSearchMcp=%s", tc.name, raw, tc.want)
		}
		if got := *payload.UseSearchMcp; (tc.want == "true" && !got) || (tc.want == "false" && got) {
			t.Fatalf("%s: useSearchMcp = %v, want %s (payload %s)", tc.name, got, tc.want, raw)
		}
	}

	disabled := &interactiveLocalSessionBackend{}
	raw, err := disabled.searchMCPRequestParams(appserver.ThreadResumeParams{ThreadID: "thread-search-resume"})
	if err != nil {
		t.Fatalf("disabled searchMCPRequestParams: %v", err)
	}
	if strings.Contains(string(raw), "useSearchMcp") {
		t.Fatalf("disabled backend injected useSearchMcp: %s", raw)
	}

	// Exercise the real requestWithSearchMCP path and capture the params it
	// dispatches after applying the pinned preference.
	backend.router = appserver.NewRouter(session.NewStore(t.TempDir()))
	defer backend.router.Close()
	var dispatched any
	backend.dispatch = func(method appserver.Method, params any) (any, error) {
		if method != appserver.MethodThreadResume {
			t.Fatalf("method = %s, want thread/resume", method)
		}
		dispatched = params
		return &appserver.ThreadResumeResponse{}, nil
	}
	if _, err := backend.requestWithSearchMCP(appserver.MethodThreadResume, appserver.ThreadResumeParams{ThreadID: "thread-search-resume"}); err != nil {
		t.Fatalf("requestWithSearchMCP: %v", err)
	}
	resume, ok := dispatched.(appserver.ThreadResumeParams)
	if !ok || resume.UseSearchMcp == nil || !*resume.UseSearchMcp {
		t.Fatalf("dispatched params = %#v, want useSearchMcp=true", dispatched)
	}
}

func TestRemoteAgentsDashboardStartSessionCarriesSearchMCPPreferenceLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	requests := &remoteAgentsDashboardSearchMCPTransport{}
	client := &remoteAppServerTUIClient{
		transport:       requests,
		preferSearchMcp: true,
	}
	source := newRemoteAgentsDashboardSource(client, "")
	started, err := source.StartSession(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("StartSession() error = %v", err)
	}
	if started == nil || started.Thread == nil || started.Thread.ID != "thread-search-dashboard" {
		t.Fatalf("StartSession() = %#v", started)
	}
	requests.mu.Lock()
	defer requests.mu.Unlock()
	var found bool
	for _, payload := range requests.requests {
		var envelope struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(payload, &envelope); err != nil {
			t.Fatalf("decode request %s: %v", payload, err)
		}
		if envelope.Method != string(appserver.MethodThreadStart) {
			continue
		}
		found = true
		var params struct {
			UseSearchMcp *bool `json:"useSearchMcp"`
		}
		if err := json.Unmarshal(envelope.Params, &params); err != nil {
			t.Fatalf("decode thread/start params: %v", err)
		}
		if params.UseSearchMcp == nil || !*params.UseSearchMcp {
			t.Fatalf("thread/start params = %s, want useSearchMcp=true", envelope.Params)
		}
	}
	if !found {
		t.Fatalf("remote dashboard sent no thread/start request: %#v", requests.requests)
	}
}

type remoteAgentsDashboardSearchMCPTransport struct {
	mu        sync.Mutex
	requests  [][]byte
	responses [][]byte
}

func (t *remoteAgentsDashboardSearchMCPTransport) write(_ context.Context, data []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.requests = append(t.requests, append([]byte(nil), data...))
	var request struct {
		ID     int64           `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(data, &request); err != nil {
		return err
	}
	response := &appserver.Response{JSONRPC: "2.0", ID: appserver.IntID(request.ID)}
	switch request.Method {
	case string(appserver.MethodConfigRead):
		response.Result = &config.ConfigReadResponse{Config: map[string]any{}, Origins: map[string]config.LayerMetadata{}}
	case string(appserver.MethodConfigRequirementsRead):
		response.Result = &config.ConfigRequirementsReadResponse{Requirements: nil}
	case string(appserver.MethodModelList):
		response.Result = &model.ModelListResponse{Data: []model.ModelSummary{}}
	case string(appserver.MethodThreadStart):
		response.Result = &appserver.ThreadStartResponse{Thread: &appserver.Thread{ID: "thread-search-dashboard"}}
	default:
		return nil
	}
	data, err := json.Marshal(response)
	if err != nil {
		return err
	}
	t.responses = append(t.responses, data)
	return nil
}

func (t *remoteAgentsDashboardSearchMCPTransport) read(context.Context) ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.responses) == 0 {
		return nil, errors.New("remote dashboard transport closed")
	}
	message := t.responses[0]
	t.responses = t.responses[1:]
	return message, nil
}

func (t *remoteAgentsDashboardSearchMCPTransport) close() {}
