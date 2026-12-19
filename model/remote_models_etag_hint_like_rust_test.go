package model

import (
	"sync"
	"testing"
	"time"

	"codex_go/metrics"
)

// etagHintRecorder captures counter increments so the ETag hint outcomes can be
// asserted without an exporter.
type etagHintRecorder struct {
	mu       sync.Mutex
	counters map[string]int
}

func (r *etagHintRecorder) RecordDuration(string, time.Duration, map[string]string) {}

func (r *etagHintRecorder) Counter(name string, inc int, tags map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counters == nil {
		r.counters = map[string]int{}
	}
	r.counters[name+"|"+tags["result"]] += inc
}

func (r *etagHintRecorder) Histogram(string, int, map[string]string) {}

// TestRemoteModelsETagHintCountsOutcomesLikeRust mirrors Rust #65110: each hint
// comparison is counted as match, mismatch, or no_baseline, and an ETag cached
// for another endpoint identity is not a comparable baseline.
func TestRemoteModelsETagHintCountsOutcomesLikeRust(t *testing.T) {
	recorder := &etagHintRecorder{}
	previous := metrics.InstallGlobal(recorder)
	t.Cleanup(func() { metrics.InstallGlobal(previous) })

	endpoint := &recordingModelsEndpoint{responses: []*ModelsEndpointResponse{
		{Models: []ModelInfo{{Slug: "remote-1", DisplayName: "Remote 1"}}, ETag: "etag-1"},
		{Models: []ModelInfo{{Slug: "remote-2", DisplayName: "Remote 2"}}, ETag: "etag-2"},
		{Models: []ModelInfo{{Slug: "remote-3", DisplayName: "Remote 3"}}, ETag: "etag-3"},
	}}
	manager := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		ModelCatalog: &ModelsResponse{Models: []ModelInfo{{Slug: "bundled", DisplayName: "Bundled"}}},
		Endpoint:     endpoint,
		Identity:     "identity-1",
	})
	manager.ListModels(RefreshOnline)
	if endpoint.calls != 1 {
		t.Fatalf("calls after initial fetch = %d", endpoint.calls)
	}

	manager.RefreshIfNewETag(CatalogETagHint("etag-1"))
	if endpoint.calls != 1 {
		t.Fatalf("matching hint refetched: calls = %d", endpoint.calls)
	}
	manager.RefreshIfNewETag(CatalogETagHint("etag-2"))
	if endpoint.calls != 2 {
		t.Fatalf("mismatched hint did not refetch: calls = %d", endpoint.calls)
	}

	// The cached ETag belongs to identity-1, so identity-2 has no baseline even
	// when the hint repeats the cached value.
	manager.mu.Lock()
	manager.identity = "identity-2"
	manager.mu.Unlock()
	manager.RefreshIfNewETag(CatalogETagHint("etag-2"))
	if endpoint.calls != 3 {
		t.Fatalf("no-baseline hint did not refetch: calls = %d", endpoint.calls)
	}

	want := map[string]int{
		remoteModelsETagHintMetric + "|match":       1,
		remoteModelsETagHintMetric + "|mismatch":    1,
		remoteModelsETagHintMetric + "|no_baseline": 1,
	}
	for key, count := range want {
		if recorder.counters[key] != count {
			t.Fatalf("%s = %d, want %d (all: %#v)", key, recorder.counters[key], count, recorder.counters)
		}
	}
}
