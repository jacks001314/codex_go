package statsig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex_go/auth"
	"codex_go/config"
)

func TestRuntimeDefaultsUntilEnabledLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	if NewGate("probe").IsEnabled() {
		t.Fatal("gate enabled before Statsig setup")
	}
	if got := NewDynamicConfig("probe").Value(); len(got) != 0 {
		t.Fatalf("config before Statsig setup = %#v, want empty object", got)
	}

	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("disabled runtime made a network request")
	}))
	defer server.Close()
	if runtime := StartProcess(context.Background(), StartOptions{
		Config:     &config.Config{Values: map[string]any{}},
		HTTPClient: server.Client(),
	}); runtime != nil {
		t.Fatal("runtime started without features.statsig_gates")
	}
	BundledClientKey = ""
	if runtime := StartProcess(context.Background(), StartOptions{
		Config: &config.Config{Values: statsigFeatureValues(true)},
	}); runtime != nil {
		t.Fatal("runtime started without a bundled client key")
	}
}

func TestAccountBootstrapRefreshAndIdentityInvalidationLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	var mu sync.Mutex
	requests := make([]recordedRequest, 0, 3)
	initializeCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		requests = append(requests, recordedRequest{
			Path:           r.URL.Path,
			Query:          r.URL.Query(),
			Authorization:  r.Header.Get("Authorization"),
			AccountID:      r.Header.Get("ChatGPT-Account-ID"),
			StatsigKey:     r.Header.Get("STATSIG-API-KEY"),
			AcceptEncoding: r.Header.Get("Accept-Encoding"),
			Body:           body,
		})
		if r.URL.Path == "/v1/initialize" {
			initializeCount++
			if initializeCount == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				mu.Unlock()
				return
			}
		}
		mu.Unlock()

		values := evaluationPayload(r.URL.Path != "/v1/initialize", initializeCount+1)
		if r.URL.Path == "/backend-api/wham/statsig/bootstrap" {
			encoded, _ := json.Marshal(values)
			_ = json.NewEncoder(w).Encode(map[string]any{"statsigPayload": string(encoded)})
			return
		}
		_ = json.NewEncoder(w).Encode(values)
	}))
	defer server.Close()

	current := auth.FromChatGPTAuthTokens("access-one", "account-one", nil)
	resolve := func() (*auth.ResolvedAuth, error) {
		mu.Lock()
		defer mu.Unlock()
		copy := current
		return &auth.ResolvedAuth{Auth: copy, Source: "test"}, nil
	}
	runtime := StartProcess(context.Background(), StartOptions{
		Config:          &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:       t.TempDir(),
		Surface:         SurfaceTUI,
		Identity:        IdentityAccount,
		ResolveAuth:     resolve,
		HTTPClient:      server.Client(),
		ChatGPTBaseURL:  server.URL + "/backend-api/",
		InitializeURL:   server.URL + "/v1/initialize",
		Version:         "1.2.3",
		Locale:          "en-US",
		SystemName:      "test-os",
		SystemVersion:   "test-version",
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	})
	if runtime == nil {
		t.Fatal("enabled runtime did not start")
	}
	t.Cleanup(func() { Finish(context.Background(), runtime) })
	waitForGate(t, true)
	if got := NewDynamicConfig("probe").Value(); !reflect.DeepEqual(got, map[string]any{"limit": float64(1)}) {
		t.Fatalf("bootstrap config = %#v, want limit 1", got)
	}

	if err := runtime.Refresh(context.Background()); err == nil {
		t.Fatal("failed refresh returned nil error")
	}
	if !NewGate("probe").IsEnabled() {
		t.Fatal("failed refresh discarded the last successful gate")
	}
	if err := runtime.Refresh(context.Background()); err != nil {
		t.Fatalf("successful refresh: %v", err)
	}
	if NewGate("probe").IsEnabled() {
		t.Fatal("successful refresh did not replace the gate")
	}

	mu.Lock()
	current = auth.FromChatGPTAuthTokens("access-two", "account-two", nil)
	mu.Unlock()
	if NewGate("probe").IsEnabled() {
		t.Fatal("gate survived an auth owner change")
	}
	if got := NewDynamicConfig("probe").Value(); len(got) != 0 {
		t.Fatalf("config survived an auth owner change: %#v", got)
	}

	mu.Lock()
	gotRequests := append([]recordedRequest(nil), requests...)
	mu.Unlock()
	if len(gotRequests) != 3 {
		t.Fatalf("requests = %d, want bootstrap and two refreshes", len(gotRequests))
	}
	first := gotRequests[0]
	if first.Path != "/backend-api/wham/statsig/bootstrap" || first.Authorization != "Bearer access-one" || first.AccountID != "account-one" {
		t.Fatalf("account bootstrap = %#v", first)
	}
	if first.Body["target_app"] != targetApp || first.Body["stable_id"] == "" || first.Body["window_type"] != string(SurfaceTUI) {
		t.Fatalf("bootstrap targeting = %#v", first.Body)
	}
	for _, request := range gotRequests[1:] {
		if request.Path != "/v1/initialize" || request.Query.Get("k") != "client-test" || request.StatsigKey != "" || request.Query.Get("st") != "rust-client" || request.Query.Get("sv") != statsigSDKVersion || request.Query.Get("sid") == "" || request.Query.Get("t") == "" || request.AcceptEncoding != "identity" {
			t.Fatalf("refresh request = %#v", request)
		}
		if request.Body["hash"] != "none" {
			t.Fatalf("refresh body = %#v", request.Body)
		}
		metadata, _ := request.Body["statsigMetadata"].(map[string]any)
		if metadata["sdkType"] != "rust-client" || metadata["sdkVersion"] != statsigSDKVersion || metadata["sessionID"] == "" || metadata["stableID"] == "" {
			t.Fatalf("refresh metadata = %#v", metadata)
		}
		user, _ := request.Body["user"].(map[string]any)
		if user["userID"] != "server-user" {
			t.Fatalf("refresh user = %#v, want bootstrap user", user)
		}
	}
}

func TestInstallationRuntimeIsProcessSharedLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	requestStarted := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestStarted <- struct{}{}
		_ = json.NewEncoder(w).Encode(evaluationPayload(true, 7))
	}))
	defer server.Close()
	opts := StartOptions{
		Config:          &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:       t.TempDir(),
		Surface:         SurfaceRemoteExecutor,
		Identity:        IdentityInstallation,
		HTTPClient:      server.Client(),
		InitializeURL:   server.URL + "/v1/initialize",
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	}
	first := StartProcess(context.Background(), opts)
	second := StartProcess(context.Background(), opts)
	if first == nil || second == nil || first.state != second.state {
		t.Fatalf("process runtime was not shared: first=%p second=%p", first, second)
	}
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("installation bootstrap did not start")
	}
	waitForGate(t, true)
	Finish(context.Background(), first)
	if !NewGate("probe").IsEnabled() {
		t.Fatal("first host stopped a runtime still retained by another host")
	}
	Finish(context.Background(), second)
	if NewGate("probe").IsEnabled() {
		t.Fatal("last host release left process evaluations active")
	}
}

func TestSharedRuntimeOutlivesFirstHostContextLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(evaluationPayload(true, 1))
	}))
	defer server.Close()
	firstContext, cancelFirst := context.WithCancel(context.Background())
	opts := StartOptions{
		Config:          &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:       t.TempDir(),
		Identity:        IdentityInstallation,
		HTTPClient:      server.Client(),
		InitializeURL:   server.URL,
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	}
	first := StartProcess(firstContext, opts)
	second := StartProcess(context.Background(), opts)
	waitForGate(t, true)
	cancelFirst()
	Finish(context.Background(), first)
	if !NewGate("probe").IsEnabled() {
		t.Fatal("first host context stopped the shared runtime")
	}
	current := Current()
	if current == nil || current.state != second.state {
		t.Fatal("Current did not retain the process runtime")
	}
	Finish(context.Background(), current)
	if !NewGate("probe").IsEnabled() {
		t.Fatal("releasing Current stopped the original second host")
	}
	Finish(context.Background(), second)
	if NewGate("probe").IsEnabled() {
		t.Fatal("last release left the runtime active")
	}
}

func TestAPIKeyUsesAnonymousInitializeLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	request := make(chan recordedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		request <- recordedRequest{Path: r.URL.Path, Query: r.URL.Query(), Authorization: r.Header.Get("Authorization"), StatsigKey: r.Header.Get("STATSIG-API-KEY"), AcceptEncoding: r.Header.Get("Accept-Encoding"), Body: body}
		_ = json.NewEncoder(w).Encode(evaluationPayload(true, 3))
	}))
	defer server.Close()
	runtime := StartProcess(context.Background(), StartOptions{
		Config:    &config.Config{Values: statsigFeatureValues(true)},
		CodexHome: t.TempDir(),
		Surface:   SurfaceExec,
		Identity:  IdentityAccount,
		ResolveAuth: func() (*auth.ResolvedAuth, error) {
			value := auth.FromAPIKey("sk-test-secret")
			return &auth.ResolvedAuth{Auth: value, Source: "test"}, nil
		},
		HTTPClient:      server.Client(),
		InitializeURL:   server.URL + "/v1/initialize",
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	})
	if runtime == nil {
		t.Fatal("API-key runtime did not start")
	}
	defer Finish(context.Background(), runtime)
	select {
	case got := <-request:
		if got.Path != "/v1/initialize" || got.Authorization != "" || got.StatsigKey != "" || got.Query.Get("k") != "client-test" || got.AcceptEncoding != "identity" {
			t.Fatalf("API-key initialize = %#v", got)
		}
		user, _ := got.Body["user"].(map[string]any)
		custom, _ := user["custom"].(map[string]any)
		if custom["auth_method"] != "apikey" || custom["auth_status"] != "logged_out" || user["userID"] == "" {
			t.Fatalf("API-key anonymous user = %#v", user)
		}
		encoded, _ := json.Marshal(got.Body)
		if bytes.Contains(encoded, []byte("sk-test-secret")) {
			t.Fatal("API key leaked into Statsig initialize body")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("API-key initialize did not start")
	}
}

func TestSignedOutLocalAccountFallsBackToInstallationLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	request := make(chan recordedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		request <- recordedRequest{Path: r.URL.Path, Authorization: r.Header.Get("Authorization"), Body: body}
		_ = json.NewEncoder(w).Encode(evaluationPayload(true, 1))
	}))
	defer server.Close()
	runtime := StartProcess(context.Background(), StartOptions{
		Config:          &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:       t.TempDir(),
		Identity:        IdentityLocalAccount,
		ResolveAuth:     func() (*auth.ResolvedAuth, error) { return nil, nil },
		HTTPClient:      server.Client(),
		InitializeURL:   server.URL + "/v1/initialize",
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	})
	if runtime == nil {
		t.Fatal("signed-out local runtime did not start")
	}
	defer Finish(context.Background(), runtime)
	select {
	case got := <-request:
		if got.Path != "/v1/initialize" || got.Authorization != "" {
			t.Fatalf("signed-out initialize = %#v", got)
		}
		user, _ := got.Body["user"].(map[string]any)
		custom, _ := user["custom"].(map[string]any)
		if custom["auth_method"] != "anonymous" {
			t.Fatalf("signed-out user = %#v", user)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("signed-out local initialize did not start")
	}
	waitForGate(t, true)
}

func TestBootstrapDoesNotPublishChangedOwnerLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	var mu sync.Mutex
	current := auth.FromChatGPTAuthTokens("access-one", "account-one", nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		current = auth.FromChatGPTAuthTokens("access-two", "account-two", nil)
		mu.Unlock()
		encoded, _ := json.Marshal(evaluationPayload(true, 1))
		_ = json.NewEncoder(w).Encode(map[string]any{"statsigPayload": string(encoded)})
	}))
	defer server.Close()
	runtime := StartProcess(context.Background(), StartOptions{
		Config:    &config.Config{Values: statsigFeatureValues(true)},
		CodexHome: t.TempDir(),
		Identity:  IdentityAccount,
		ResolveAuth: func() (*auth.ResolvedAuth, error) {
			mu.Lock()
			defer mu.Unlock()
			value := current
			return &auth.ResolvedAuth{Auth: value, Source: "test"}, nil
		},
		HTTPClient:      server.Client(),
		ChatGPTBaseURL:  server.URL,
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	})
	if runtime == nil {
		t.Fatal("runtime did not start")
	}
	defer Finish(context.Background(), runtime)
	time.Sleep(25 * time.Millisecond)
	if NewGate("probe").IsEnabled() {
		t.Fatal("bootstrap published evaluations for a changed auth owner")
	}
}

func TestExposureLoggingFlushesOnLastReleaseLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	flushed := make(chan recordedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if r.URL.Path == "/v1/rgstr" {
			flushed <- recordedRequest{Path: r.URL.Path, Query: r.URL.Query(), Body: body}
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"has_updates": true,
			"time":        123,
			"user":        map[string]any{"userID": "server-user", "customIDs": map[string]any{"stableID": "test-install"}},
			"feature_gates": map[string]any{"probe": map[string]any{
				"value": true, "rule_id": "gate-rule", "secondary_exposures": []any{map[string]any{"gate": "secondary"}},
			}},
			"dynamic_configs": map[string]any{"probe": map[string]any{
				"value": map[string]any{"limit": 1}, "rule_id": "config-rule", "passed": true,
			}},
		})
	}))
	defer server.Close()
	runtime := StartProcess(context.Background(), StartOptions{
		Config:                 &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:              t.TempDir(),
		Identity:               IdentityInstallation,
		HTTPClient:             server.Client(),
		InitializeURL:          server.URL + "/v1/initialize",
		LogEventURL:            server.URL + "/v1/rgstr",
		ExposureLoggingEnabled: true,
		RetryInterval:          time.Hour,
		RefreshInterval:        time.Hour,
	})
	if runtime == nil {
		t.Fatal("runtime did not start")
	}
	waitForGate(t, true)
	if !NewGate("probe").IsEnabled() {
		t.Fatal("gate read failed")
	}
	_ = NewDynamicConfig("probe").Value()
	Finish(context.Background(), runtime)
	select {
	case request := <-flushed:
		if request.Query.Get("k") != "client-test" || request.Query.Get("ec") != "2" || request.Query.Get("sid") == "" {
			t.Fatalf("flush query = %#v", request.Query)
		}
		events, _ := request.Body["events"].([]any)
		if len(events) != 2 {
			t.Fatalf("events = %#v, want 2", events)
		}
		gate, _ := events[0].(map[string]any)
		gateMetadata, _ := gate["metadata"].(map[string]any)
		if gate["eventName"] != "statsig::gate_exposure" || gateMetadata["gate"] != "probe" || gateMetadata["gateValue"] != "true" || gateMetadata["ruleID"] != "gate-rule" || gateMetadata["reason"] != "Network:Recognized" {
			t.Fatalf("gate exposure = %#v", gate)
		}
		configEvent, _ := events[1].(map[string]any)
		configMetadata, _ := configEvent["metadata"].(map[string]any)
		if configEvent["eventName"] != "statsig::config_exposure" || configMetadata["config"] != "probe" || configMetadata["ruleID"] != "config-rule" || configMetadata["rulePassed"] != "true" {
			t.Fatalf("config exposure = %#v", configEvent)
		}
		metadata, _ := request.Body["statsigMetadata"].(map[string]any)
		if metadata["flushType"] != "shutdown" || metadata["sdkType"] != "rust-client" || metadata["stableID"] == "" {
			t.Fatalf("flush metadata = %#v", metadata)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("exposures were not flushed on shutdown")
	}
}

func TestExposureLoggingRespectsAnalyticsOptOutLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	var mu sync.Mutex
	paths := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(evaluationPayload(true, 1))
	}))
	defer server.Close()
	runtime := StartProcess(context.Background(), StartOptions{
		Config:                 &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:              t.TempDir(),
		Identity:               IdentityInstallation,
		HTTPClient:             server.Client(),
		InitializeURL:          server.URL + "/v1/initialize",
		LogEventURL:            server.URL + "/v1/rgstr",
		ExposureLoggingEnabled: false,
		RetryInterval:          time.Hour,
		RefreshInterval:        time.Hour,
	})
	waitForGate(t, true)
	_ = NewGate("probe").IsEnabled()
	_ = NewDynamicConfig("probe").Value()
	Finish(context.Background(), runtime)
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(paths, []string{"/v1/initialize"}) {
		t.Fatalf("analytics opt-out paths = %#v", paths)
	}
}

func TestSignedOutLocalAccountNeverLogsExposuresLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	var mu sync.Mutex
	paths := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(evaluationPayload(true, 1))
	}))
	defer server.Close()
	runtime := StartProcess(context.Background(), StartOptions{
		Config:                 &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:              t.TempDir(),
		Identity:               IdentityLocalAccount,
		ResolveAuth:            func() (*auth.ResolvedAuth, error) { return nil, nil },
		HTTPClient:             server.Client(),
		InitializeURL:          server.URL + "/v1/initialize",
		LogEventURL:            server.URL + "/v1/rgstr",
		ExposureLoggingEnabled: true,
		RetryInterval:          time.Hour,
		RefreshInterval:        time.Hour,
	})
	waitForGate(t, true)
	if err := runtime.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh signed-out installation identity: %v", err)
	}
	_ = NewGate("probe").IsEnabled()
	_ = NewDynamicConfig("probe").Value()
	Finish(context.Background(), runtime)
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(paths, []string{"/v1/initialize", "/v1/initialize"}) {
		t.Fatalf("signed-out local paths = %#v", paths)
	}
}

func TestHTTPAdapterRejectsEncodedAndOversizedResponsesLikeRust(t *testing.T) {
	tests := []struct {
		name    string
		headers http.Header
		body    []byte
		want    string
	}{
		{name: "encoded", headers: http.Header{"Content-Encoding": []string{"gzip"}}, body: []byte(`{}`), want: "unexpected Statsig response encoding"},
		{name: "oversized", body: bytes.Repeat([]byte{'x'}, maxBodyBytes+1), want: "response exceeds"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := &runtimeState{opts: StartOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.Header.Get("Accept-Encoding") != "identity" {
					t.Fatalf("Accept-Encoding = %q", request.Header.Get("Accept-Encoding"))
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     test.headers,
					Body:       io.NopCloser(bytes.NewReader(test.body)),
					Request:    request,
				}, nil
			})}}}
			var output map[string]any
			err := state.postJSON(context.Background(), "https://example.invalid/v1/initialize?k=secret", nil, map[string]any{"user": map[string]any{}}, &output)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("postJSON error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestHTTPAdapterRejectsOversizedRequestAndRedactsURLLikeRust(t *testing.T) {
	state := &runtimeState{opts: StartOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: errors.New("network denied")}
	})}}}
	err := state.postJSON(context.Background(), "https://example.invalid/v1/initialize?k=client-secret", nil, map[string]any{"payload": strings.Repeat("x", maxBodyBytes)}, nil)
	if err == nil || !strings.Contains(err.Error(), "request exceeds") {
		t.Fatalf("oversized request error = %v", err)
	}
	err = state.postJSON(context.Background(), "https://example.invalid/v1/initialize?k=client-secret", nil, map[string]any{"payload": "small"}, nil)
	if err == nil || !strings.Contains(err.Error(), "network denied") || strings.Contains(err.Error(), "client-secret") || strings.Contains(err.Error(), "example.invalid") {
		t.Fatalf("network error was not sanitized: %v", err)
	}
}

func TestRefreshNoUpdatesRetainsSnapshotLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(evaluationPayload(true, 7))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"has_updates": false})
	}))
	defer server.Close()
	runtime := StartProcess(context.Background(), StartOptions{
		Config:          &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:       t.TempDir(),
		Identity:        IdentityInstallation,
		HTTPClient:      server.Client(),
		InitializeURL:   server.URL + "/v1/initialize",
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	})
	defer Finish(context.Background(), runtime)
	waitForGate(t, true)
	if err := runtime.Refresh(context.Background()); err != nil {
		t.Fatalf("no-updates refresh: %v", err)
	}
	if !NewGate("probe").IsEnabled() {
		t.Fatal("no-updates refresh cleared gate")
	}
	if got := NewDynamicConfig("probe").Value()["limit"]; got != float64(7) {
		t.Fatalf("no-updates refresh config = %#v", got)
	}
}

func TestRefreshNoContentRetainsSnapshotLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(evaluationPayload(true, 9))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	runtime := StartProcess(context.Background(), StartOptions{
		Config:          &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:       t.TempDir(),
		Identity:        IdentityInstallation,
		HTTPClient:      server.Client(),
		InitializeURL:   server.URL + "/v1/initialize",
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	})
	defer Finish(context.Background(), runtime)
	waitForGate(t, true)
	if err := runtime.Refresh(context.Background()); err != nil {
		t.Fatalf("no-content refresh: %v", err)
	}
	if !NewGate("probe").IsEnabled() || NewDynamicConfig("probe").Value()["limit"] != float64(9) {
		t.Fatal("no-content refresh did not retain evaluations")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type recordedRequest struct {
	Path           string
	Query          url.Values
	Authorization  string
	AccountID      string
	StatsigKey     string
	AcceptEncoding string
	Body           map[string]any
}

func statsigFeatureValues(enabled bool) map[string]any {
	return map[string]any{"features": map[string]any{"statsig_gates": enabled}}
}

func evaluationPayload(enabled bool, limit int) map[string]any {
	return map[string]any{
		"has_updates": true,
		"user": map[string]any{
			"userID":    "server-user",
			"customIDs": map[string]any{"stableID": "test-install"},
		},
		"feature_gates":   map[string]any{"probe": map[string]any{"value": enabled}},
		"dynamic_configs": map[string]any{"probe": map[string]any{"value": map[string]any{"limit": limit}}},
	}
}

func waitForGate(t *testing.T, want bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if NewGate("probe").IsEnabled() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("gate never became %v", want)
}

func resetProcessRuntimeForTest(t *testing.T) {
	t.Helper()
	processMu.Lock()
	state := processState
	processState = nil
	processRefs = 0
	processMu.Unlock()
	if state != nil {
		state.cancel()
		<-state.done
	}
	t.Cleanup(func() {
		processMu.Lock()
		state := processState
		processState = nil
		processRefs = 0
		processMu.Unlock()
		if state != nil {
			state.cancel()
			<-state.done
		}
	})
}
