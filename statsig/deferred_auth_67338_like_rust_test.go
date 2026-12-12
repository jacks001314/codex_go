package statsig

// Gate for Rust #67338: when the current account credential has a recorded
// refresh failure, Statsig setup waits instead of bootstrapping with a stale
// token, and the next update after the credential recovers publishes normally.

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
	globalmetrics "codex_go/metrics"
)

func TestBootstrapDefersWhileCredentialRefreshFailedLikeRust(t *testing.T) {
	resetProcessRuntimeForTest(t)
	previous := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previous })

	recorder := &statsigUpdateMetricRecorder{}
	globalmetrics.InstallGlobal(recorder)
	t.Cleanup(func() { globalmetrics.InstallGlobal(nil) })

	var mu sync.Mutex
	bootstrapRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bootstrapRequests++
		mu.Unlock()
		values := evaluationPayload(true, 1)
		if r.URL.Path == "/backend-api/wham/statsig/bootstrap" {
			encoded, _ := json.Marshal(values)
			_ = json.NewEncoder(w).Encode(map[string]any{"statsigPayload": string(encoded)})
			return
		}
		_ = json.NewEncoder(w).Encode(values)
	}))
	defer server.Close()

	codexHome := t.TempDir()
	current := auth.FromChatGPTAuthTokens("access-stale", "account-stale", nil)
	resolve := func() (*auth.ResolvedAuth, error) {
		mu.Lock()
		defer mu.Unlock()
		snapshot := current
		return &auth.ResolvedAuth{Auth: snapshot, Source: "test"}, nil
	}
	// The credential's refresh just failed, so Rust filters it out and the
	// evaluations client reports WAITING_AUTH instead of bootstrapping.
	auth.RecordPermanentRefreshFailureIfUnchanged(codexHome, &current, &auth.RefreshTokenFailedError{
		Reason:  auth.RefreshTokenFailedExpired,
		Message: "refresh token expired",
	})

	runtime := StartProcess(context.Background(), StartOptions{
		Config:          &config.Config{Values: statsigFeatureValues(true)},
		CodexHome:       codexHome,
		Surface:         SurfaceTUI,
		Identity:        IdentityAccount,
		ResolveAuth:     resolve,
		HTTPClient:      server.Client(),
		ChatGPTBaseURL:  server.URL + "/backend-api/",
		InitializeURL:   server.URL + "/v1/initialize",
		Version:         "1.2.3",
		RetryInterval:   time.Hour,
		RefreshInterval: time.Hour,
	})
	if runtime == nil {
		t.Fatal("enabled runtime did not start")
	}
	t.Cleanup(func() { Finish(context.Background(), runtime) })

	if err := runtime.Refresh(context.Background()); err == nil {
		t.Fatal("deferred setup reported no error")
	}
	if category, status := classifyStatsigUpdateFailure(errStatsigWaitingForAuth); category != "waiting_auth" || status != 0 {
		t.Fatalf("deferred failure category = %q/%d, want waiting_auth", category, status)
	}
	// Rust #67338 excludes waiting_auth from the update telemetry, so a
	// credential that merely needs a refresh is not reported as a failure.
	recorder.mu.Lock()
	deferredCounters, deferredDurations := len(recorder.counters), len(recorder.durations)
	recorder.mu.Unlock()
	if deferredCounters != 0 || deferredDurations != 0 {
		t.Fatalf("deferred setup recorded telemetry: %d counters, %d durations", deferredCounters, deferredDurations)
	}
	mu.Lock()
	if bootstrapRequests != 0 {
		t.Fatalf("bootstrap requests while the refresh failure stands = %d, want none", bootstrapRequests)
	}
	mu.Unlock()
	if NewGate("probe").IsEnabled() {
		t.Fatal("deferred setup published a gate")
	}

	// Once the credential recovers the next update bootstraps as usual.
	auth.ClearPermanentRefreshFailure(codexHome)
	if err := runtime.Refresh(context.Background()); err != nil {
		t.Fatalf("bootstrap after the credential recovered: %v", err)
	}
	waitForGate(t, true)
	mu.Lock()
	got := bootstrapRequests
	mu.Unlock()
	if got != 1 {
		t.Fatalf("bootstrap requests after recovery = %d, want 1", got)
	}
	// The recovered update publishes its normal bootstrap outcome.
	recorder.mu.Lock()
	recorded := len(recorder.counters)
	recorder.mu.Unlock()
	if recorded == 0 {
		t.Fatal("recovered setup recorded no update telemetry")
	}
}
