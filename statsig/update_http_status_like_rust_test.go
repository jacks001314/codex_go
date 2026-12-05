package statsig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex_go/auth"
	globalmetrics "codex_go/metrics"
	"codex_go/network"
	"codex_go/runtimeauth"
)

type recordedStatsigUpdateMetric struct {
	name string
	tags map[string]string
}

type rejectingStatsigRuntimeAuth struct{ err error }

func (p rejectingStatsigRuntimeAuth) HeadersForDestination(context.Context, string) (http.Header, error) {
	return nil, p.err
}

type fixedStatsigRuntimeAuth struct{ headers http.Header }

func (p fixedStatsigRuntimeAuth) HeadersForDestination(context.Context, string) (http.Header, error) {
	return p.headers.Clone(), nil
}

type statsigUpdateMetricRecorder struct {
	mu        sync.Mutex
	counters  []recordedStatsigUpdateMetric
	durations []recordedStatsigUpdateMetric
}

func (r *statsigUpdateMetricRecorder) Counter(name string, _ int, tags map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counters = append(r.counters, recordedStatsigUpdateMetric{name: name, tags: cloneStatsigMetricTags(tags)})
}

func (r *statsigUpdateMetricRecorder) RecordDuration(name string, _ time.Duration, tags map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.durations = append(r.durations, recordedStatsigUpdateMetric{name: name, tags: cloneStatsigMetricTags(tags)})
}

func (*statsigUpdateMetricRecorder) Histogram(string, int, map[string]string) {}

func cloneStatsigMetricTags(tags map[string]string) map[string]string {
	cloned := make(map[string]string, len(tags))
	for key, value := range tags {
		cloned[key] = value
	}
	return cloned
}

func (r *statsigUpdateMetricRecorder) has(name, operation, category, status string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	var records []recordedStatsigUpdateMetric
	if name == statsigUpdateCountMetric {
		records = r.counters
	} else {
		records = r.durations
	}
	for _, record := range records {
		if record.name == name && record.tags["operation"] == operation &&
			record.tags["result"] == "error" && record.tags["failure_category"] == category &&
			record.tags["http_status"] == status {
			return true
		}
	}
	return false
}

// TestStatsigUpdateFailureMetricsIncludeHTTPStatusLikeRust mirrors Rust
// #65760: both bootstrap and refresh failures label their count and duration
// metrics with the response status when one is available.
func TestStatsigUpdateFailureMetricsIncludeHTTPStatusLikeRust(t *testing.T) {
	previousKey := BundledClientKey
	BundledClientKey = "client-test"
	t.Cleanup(func() { BundledClientKey = previousKey })

	for _, tc := range []struct {
		name      string
		status    int
		operation string
		current   *evaluations
	}{
		{name: "bootstrap 429", status: http.StatusTooManyRequests, operation: "bootstrap"},
		{name: "refresh 503", status: http.StatusServiceUnavailable, operation: "refresh", current: &evaluations{user: map[string]any{"userID": "u"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &statsigUpdateMetricRecorder{}
			globalmetrics.InstallGlobal(recorder)
			t.Cleanup(func() { globalmetrics.InstallGlobal(nil) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer server.Close()

			state := &runtimeState{
				opts: StartOptions{
					Identity:      IdentityInstallation,
					HTTPClient:    server.Client(),
					InitializeURL: server.URL,
				},
				installationID: "installation-test",
				sessionID:      "session-test",
				values:         tc.current,
			}
			err := state.update(context.Background())
			var statusErr *statsigHTTPError
			if !errors.As(err, &statusErr) || statusErr.status != tc.status {
				t.Fatalf("update error = %v, want HTTP status %d", err, tc.status)
			}
			status := fmt.Sprint(tc.status)
			for _, name := range []string{statsigUpdateCountMetric, statsigUpdateDurationMetric} {
				if !recorder.has(name, tc.operation, "http", status) {
					t.Fatalf("%s missing %s error tags with http_status=%s", name, tc.operation, status)
				}
			}
		})
	}
}

// TestStatsigFailureClassificationKeepsWrappedAuthAndPolicyLikeRust protects
// the fixed-cardinality categories while adding the status label.
func TestStatsigFailureClassificationKeepsWrappedAuthAndPolicyLikeRust(t *testing.T) {
	policy := fmt.Errorf("wrapped: %w", &network.PolicyError{Err: network.ErrNetworkPolicyDestination})
	if category, status := classifyStatsigUpdateFailure(policy); category != "policy" || status != 0 {
		t.Fatalf("policy classification = (%q, %d)", category, status)
	}
	rejected := fmt.Errorf("wrapped: %w", &runtimeauth.RegistrationError{Status: http.StatusTooManyRequests})
	if category, status := classifyStatsigUpdateFailure(rejected); category != "auth" || status != http.StatusTooManyRequests {
		t.Fatalf("registration classification = (%q, %d)", category, status)
	}
	if category, status := classifyStatsigUpdateFailure(fmt.Errorf("wrapped: %w", runtimeauth.ErrUnavailable)); category != "auth" || status != 0 {
		t.Fatalf("unavailable classification = (%q, %d)", category, status)
	}
	if category, _ := classifyStatsigUpdateFailure(&json.UnmarshalTypeError{Value: "string", Type: nil}); category != "invalid_response" {
		t.Fatalf("JSON type classification = %q", category)
	}
	if category, _ := classifyStatsigUpdateFailure(&statsigInvalidResponseError{message: "missing user"}); category != "invalid_response" {
		t.Fatalf("semantic response classification = %q", category)
	}
}

// TestStatsigRuntimeRegistrationRejectionStatusIsReachableLikeRust proves the
// runtime-auth rejection is on the production account-bootstrap path, rather
// than only being a synthetic classifier input.
func TestStatsigRuntimeRegistrationRejectionStatusIsReachableLikeRust(t *testing.T) {
	recorder := &statsigUpdateMetricRecorder{}
	globalmetrics.InstallGlobal(recorder)
	t.Cleanup(func() { globalmetrics.InstallGlobal(nil) })
	rejected := &runtimeauth.RegistrationError{Status: http.StatusTooManyRequests}
	state := &runtimeState{
		opts: StartOptions{
			Identity:       IdentityAccount,
			HTTPClient:     &http.Client{},
			ChatGPTBaseURL: "https://chatgpt.com/backend-api",
			ResolveAuth: func() (*auth.ResolvedAuth, error) {
				return &auth.ResolvedAuth{Auth: auth.AuthDotJSON{
					AuthMode: "chatgpt",
					Tokens:   map[string]any{"access_token": "secret", "account_id": "account"},
				}}, nil
			},
			RuntimeAuth: rejectingStatsigRuntimeAuth{err: rejected},
		},
		installationID: "installation-test",
		sessionID:      "session-test",
	}
	err := state.update(context.Background())
	var got *runtimeauth.RegistrationError
	if !errors.As(err, &got) || got.Status != http.StatusTooManyRequests {
		t.Fatalf("update error = %v, want runtime registration 429", err)
	}
	for _, name := range []string{statsigUpdateCountMetric, statsigUpdateDurationMetric} {
		if !recorder.has(name, "bootstrap", "auth", "429") {
			t.Fatalf("%s missing reachable runtime-auth rejection tags", name)
		}
	}
}

// TestStatsigRuntimeAuthDoesNotFollowRedirectsLikeRust protects registered
// runtime assertions from cross-origin redirects. The 302 itself remains the
// structured failure status reported by #65760 metrics.
func TestStatsigRuntimeAuthDoesNotFollowRedirectsLikeRust(t *testing.T) {
	recorder := &statsigUpdateMetricRecorder{}
	globalmetrics.InstallGlobal(recorder)
	t.Cleanup(func() { globalmetrics.InstallGlobal(nil) })
	var redirectedRequests atomic.Int32
	var firstHopAuthorization atomic.Bool
	var firstHopAssertion atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectedRequests.Add(1)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		firstHopAuthorization.Store(request.Header.Get("Authorization") == "Bearer runtime-actor")
		firstHopAssertion.Store(request.Header.Get("X-OpenAI-Agent-Assertion") == "assertion-secret")
		w.Header().Set("Location", target.URL+"/stolen")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	state := &runtimeState{
		opts: StartOptions{
			Identity:       IdentityAccount,
			HTTPClient:     statsigHTTPClientWithoutRedirects(redirect.Client()),
			ChatGPTBaseURL: redirect.URL,
			ResolveAuth: func() (*auth.ResolvedAuth, error) {
				return &auth.ResolvedAuth{Auth: auth.AuthDotJSON{
					AuthMode: "chatgpt",
					Tokens:   map[string]any{"access_token": "secret", "account_id": "account"},
				}}, nil
			},
			RuntimeAuth: fixedStatsigRuntimeAuth{headers: http.Header{
				"Authorization":            []string{"Bearer runtime-actor"},
				"X-OpenAI-Agent-Assertion": []string{"assertion-secret"},
			}},
		},
		installationID: "installation-test",
		sessionID:      "session-test",
	}
	err := state.update(context.Background())
	var statusErr *statsigHTTPError
	if !errors.As(err, &statusErr) || statusErr.status != http.StatusFound {
		t.Fatalf("update error = %v, want HTTP 302", err)
	}
	if got := redirectedRequests.Load(); got != 0 {
		t.Fatalf("cross-origin redirect received %d request(s), want 0", got)
	}
	if !firstHopAuthorization.Load() || !firstHopAssertion.Load() {
		t.Fatalf("first hop missed runtime credentials: authorization=%v assertion=%v", firstHopAuthorization.Load(), firstHopAssertion.Load())
	}
	for _, name := range []string{statsigUpdateCountMetric, statsigUpdateDurationMetric} {
		if !recorder.has(name, "bootstrap", "http", "302") {
			t.Fatalf("%s missing blocked redirect status", name)
		}
	}
}
