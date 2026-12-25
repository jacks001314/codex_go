package model

import (
	"context"
	"sync"
	"testing"
	"time"
)

// scriptedListEndpoint serves a fixed sequence of catalog responses and counts
// requests, so the model list update signals can be observed in isolation.
type scriptedListEndpoint struct {
	mu        sync.Mutex
	responses []*ModelsEndpointResponse
	calls     int
}

func (e *scriptedListEndpoint) ListModels(_ context.Context, _ string) (*ModelsEndpointResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	if len(e.responses) == 0 {
		return &ModelsEndpointResponse{}, nil
	}
	response := e.responses[0]
	e.responses = e.responses[1:]
	return response, nil
}

func (e *scriptedListEndpoint) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func drainModelListUpdates(manager *RemoteModelsManager) bool {
	channel := manager.ModelListUpdates()
	if channel == nil {
		return false
	}
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

// Mirrors Rust #70606: a successful provider response signals the model list
// watcher, and `model_list_updates` flips from false to true and stays true.
func TestRemoteModelsManagerSignalsModelListUpdatesOnProviderResponseLikeRust(t *testing.T) {
	endpoint := &scriptedListEndpoint{responses: []*ModelsEndpointResponse{
		{Models: []ModelInfo{{Slug: "remote", DisplayName: "Remote", Visibility: VisibilityList, SupportedInAPI: true}}, ETag: "etag-1"},
	}}
	manager := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		Endpoint: endpoint,
		Identity: "identity-1",
	})
	if manager.ModelListUpdated() {
		t.Fatal("a fresh manager must report no model list update yet")
	}
	if !manager.NeedsInitialization() {
		t.Fatal("an unfetched remote catalog must need initialization")
	}

	manager.RawModelCatalog(RefreshOnline)
	if !drainModelListUpdates(manager) {
		t.Fatal("a successful provider response must signal model_list_updates")
	}
	if !manager.ModelListUpdated() {
		t.Fatal("the watch value must stay true after the first update")
	}
	if manager.NeedsInitialization() {
		t.Fatal("a fetched catalog must not need initialization")
	}
}

// Mirrors Rust #70606: loading a shared cache written by another process
// signals the model list even though no provider request happened.
func TestRemoteModelsManagerSignalsModelListUpdatesOnCacheLoadLikeRust(t *testing.T) {
	home := t.TempDir()
	endpoint := &scriptedListEndpoint{}
	manager := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		Endpoint: endpoint,
		Identity: "identity-1",
	})
	manager.ConfigureCache(home)
	cache := &modelsCache{
		FetchedAt:     time.Now().UTC(),
		ETag:          "etag-shared",
		ClientVersion: modelsEndpointClientVersion,
		Identity:      "identity-1",
		Models:        []ModelInfo{{Slug: "shared", DisplayName: "Shared", Visibility: VisibilityList, SupportedInAPI: true}},
	}
	if err := writeModelsCache(manager.cachePath, cache); err != nil {
		t.Fatalf("writeModelsCache() error = %v", err)
	}

	models := manager.RawModelCatalog(RefreshOnlineIfUncached).Models
	foundShared := false
	for _, info := range models {
		if info.Slug == "shared" {
			foundShared = true
		}
	}
	if !foundShared {
		t.Fatalf("catalog has %d models, want the shared cache row included", len(models))
	}
	if endpoint.callCount() != 0 {
		t.Fatalf("endpoint calls = %d, want 0 for a fresh shared cache", endpoint.callCount())
	}
	if !drainModelListUpdates(manager) {
		t.Fatal("loading a fresh cache must signal model_list_updates")
	}
	if !manager.ModelListUpdated() {
		t.Fatal("a cache load must mark the watch value true")
	}
}

// Mirrors Rust #70606: turning API-key discovery off hides previously listed
// models without a fetch, so it must signal the model list too.
func TestRemoteModelsManagerSignalsModelListUpdatesOnDiscoveryOptOutLikeRust(t *testing.T) {
	endpoint := &scriptedListEndpoint{responses: []*ModelsEndpointResponse{
		{Models: []ModelInfo{{Slug: "remote", DisplayName: "Remote", Visibility: VisibilityList, SupportedInAPI: true}}},
	}}
	manager := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		Endpoint:             endpoint,
		Identity:             "identity-1",
		SupportsAPIKeyModels: true,
		APIKeyAuth:           true,
	})
	SetAPIKeyModelDiscoveryEnabled(manager, true)
	if drainModelListUpdates(manager) {
		t.Fatal("enabling discovery before the first fetch must not signal")
	}
	manager.RawModelCatalog(RefreshOnline)
	if !drainModelListUpdates(manager) {
		t.Fatal("provider response did not signal")
	}

	// Opting out flips the policy and signals the watcher.
	SetAPIKeyModelDiscoveryEnabled(manager, false)
	if !drainModelListUpdates(manager) {
		t.Fatal("disabling API-key discovery must signal model_list_updates")
	}
	// Setting the same value again is a no-op.
	SetAPIKeyModelDiscoveryEnabled(manager, false)
	if drainModelListUpdates(manager) {
		t.Fatal("repeating the current discovery policy must not signal")
	}
}
