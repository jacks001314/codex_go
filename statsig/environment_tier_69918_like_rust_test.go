package statsig

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"codex_go/auth"
	"codex_go/config"
)

// TestBootstrapEnvironmentTierIsPreservedAcrossRefreshesLikeRust mirrors Rust
// #69918: the tier in the ChatGPT bootstrap response's
// `user.statsigEnvironment.tier` is applied to every later direct request so a
// refresh cannot drop production-only gates that matched at bootstrap.
func TestBootstrapEnvironmentTierIsPreservedAcrossRefreshesLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	var mu sync.Mutex
	initializeUsers := []map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if r.URL.Path == "/v1/initialize" {
			user, _ := body["user"].(map[string]any)
			mu.Lock()
			initializeUsers = append(initializeUsers, user)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(evaluationPayload(true, 1))
			return
		}
		payload := evaluationPayload(true, 1)
		payload["user"] = map[string]any{
			"userID":             "server-user",
			"customIDs":          map[string]any{"stableID": "test-install"},
			"statsigEnvironment": map[string]any{"tier": "staging"},
		}
		encoded, _ := json.Marshal(payload)
		_ = json.NewEncoder(w).Encode(map[string]any{"statsigPayload": string(encoded)})
	}))
	defer server.Close()

	resolve := func() (*auth.ResolvedAuth, error) {
		return &auth.ResolvedAuth{Auth: auth.FromChatGPTAuthTokens("access-one", "account-one", nil), Source: "test"}, nil
	}
	runtime := StartProcess(context.Background(), StartOptions{
		Config:          &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:       t.TempDir(),
		Surface:         SurfaceTUI,
		Identity:        IdentityAccount,
		ResolveAuth:     resolve,
		HTTPClient:      server.Client(),
		ChatGPTBaseURL:  server.URL,
		InitializeURL:   server.URL + "/v1/initialize",
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	})
	if runtime == nil {
		t.Fatal("enabled runtime did not start")
	}
	t.Cleanup(func() { Finish(context.Background(), runtime) })
	waitForGate(t, true)

	if err := runtime.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(initializeUsers) != 1 {
		t.Fatalf("initialize requests = %d, want 1", len(initializeUsers))
	}
	environment, _ := initializeUsers[0]["statsigEnvironment"].(map[string]any)
	if environment["tier"] != "staging" {
		t.Fatalf("refresh user statsigEnvironment = %#v, want tier staging", initializeUsers[0]["statsigEnvironment"])
	}
}

// TestInstallationInitializeDefaultsEnvironmentTierProductionLikeRust mirrors
// Rust #69918: without a bootstrap response the SDK still sends the production
// tier on every direct request.
func TestInstallationInitializeDefaultsEnvironmentTierProductionLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	request := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		select {
		case request <- body:
		default:
		}
		_ = json.NewEncoder(w).Encode(evaluationPayload(true, 1))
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
	if runtime == nil {
		t.Fatal("installation runtime did not start")
	}
	defer Finish(context.Background(), runtime)
	select {
	case body := <-request:
		user, _ := body["user"].(map[string]any)
		environment, _ := user["statsigEnvironment"].(map[string]any)
		if environment["tier"] != "production" {
			t.Fatalf("initialize user statsigEnvironment = %#v, want tier production", user["statsigEnvironment"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("installation initialize did not start")
	}
}

// TestExposureEventsCarryBootstrapEnvironmentTierLikeRust mirrors Rust #69918:
// the SDK options carry the tier into logged exposures as well.
func TestExposureEventsCarryBootstrapEnvironmentTierLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	flushed := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if r.URL.Path == "/v1/rgstr" {
			flushed <- body
			w.WriteHeader(http.StatusOK)
			return
		}
		payload := evaluationPayload(true, 1)
		payload["user"] = map[string]any{
			"userID":             "server-user",
			"customIDs":          map[string]any{"stableID": "test-install"},
			"statsigEnvironment": map[string]any{"tier": "staging"},
		}
		encoded, _ := json.Marshal(payload)
		_ = json.NewEncoder(w).Encode(map[string]any{"statsigPayload": string(encoded)})
	}))
	defer server.Close()

	runtime := StartProcess(context.Background(), StartOptions{
		Config:    &config.Config{Values: statsigFeatureValues(true)},
		CodexHome: t.TempDir(),
		Identity:  IdentityAccount,
		ResolveAuth: func() (*auth.ResolvedAuth, error) {
			return &auth.ResolvedAuth{Auth: auth.FromChatGPTAuthTokens("access-one", "account-one", nil), Source: "test"}, nil
		},
		HTTPClient:             server.Client(),
		ChatGPTBaseURL:         server.URL,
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
	_ = NewGate("probe").IsEnabled()
	Finish(context.Background(), runtime)
	select {
	case body := <-flushed:
		events, _ := body["events"].([]any)
		if len(events) != 1 {
			t.Fatalf("events = %#v, want 1", events)
		}
		event, _ := events[0].(map[string]any)
		user, _ := event["user"].(map[string]any)
		environment, _ := user["statsigEnvironment"].(map[string]any)
		if environment["tier"] != "staging" {
			t.Fatalf("exposure user statsigEnvironment = %#v, want tier staging", user["statsigEnvironment"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("exposures were not flushed on shutdown")
	}
}
