package model

import (
	"encoding/json"
	"testing"
)

// TestRemoteModelsManagerRefreshedModelCatalogLikeRust mirrors Rust #70352:
// only a successful provider response under the current credentials is a live
// catalog. Cache-only snapshots, identity mismatches, access denials, and a
// disabled API-key discovery policy are not.
func TestRemoteModelsManagerRefreshedModelCatalogLikeRust(t *testing.T) {
	models := []ModelInfo{{
		Slug: "gpt-live", DisplayName: "Live", Visibility: VisibilityList, SupportedInAPI: true,
	}}
	endpoint := &scriptedModelsEndpoint{results: []scriptedModelsEndpointResult{
		{response: &ModelsEndpointResponse{Models: models, ETag: "etag-1"}},
		{err: &modelsEndpointHTTPError{StatusCode: 403}},
	}}
	manager := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		Endpoint:                endpoint,
		Identity:                "identity-a",
		ExplicitProviderCatalog: true,
	})
	if _, ok := RefreshedModelCatalog(manager); ok {
		t.Fatal("an uninitialized manager must not report a refreshed catalog")
	}

	// Cache-only restore never qualifies, even for the same identity.
	home := t.TempDir()
	cached := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		Endpoint:                &scriptedModelsEndpoint{},
		Identity:                "identity-a",
		ExplicitProviderCatalog: true,
	})
	cached.ConfigureCache(home)
	if err := writeModelsCache(cached.cachePath, &modelsCache{
		FetchedAt:     cached.now().UTC(),
		ClientVersion: modelsEndpointClientVersion,
		Identity:      "identity-a",
		Models:        models,
	}); err != nil {
		t.Fatalf("writeModelsCache() error = %v", err)
	}
	if got := cached.RawModelCatalog(RefreshOnlineIfUncached); len(got.Models) != 1 || got.Models[0].Slug != "gpt-live" {
		t.Fatalf("cache-only catalog = %#v", got.Models)
	}
	if got, ok := RefreshedModelCatalog(cached); ok || got != nil {
		t.Fatalf("cache-only refreshed catalog = %#v, %v; want none", got, ok)
	}

	// A successful response is live and returns a defensive copy.
	if got := manager.RawModelCatalog(RefreshOnline); len(got.Models) != 1 {
		t.Fatalf("online catalog = %#v", got.Models)
	}
	live, ok := RefreshedModelCatalog(manager)
	if !ok || len(live) != 1 || live[0].Slug != "gpt-live" {
		t.Fatalf("refreshed catalog = %#v, %v", live, ok)
	}
	live[0].Slug = "mutated"
	again, ok := RefreshedModelCatalog(manager)
	if !ok || again[0].Slug != "gpt-live" {
		t.Fatalf("refreshed catalog was mutated through its copy: %#v", again)
	}
	lazy := NewLazyModelsManager(func() (ModelsManager, error) { return manager, nil })
	if got, ok := RefreshedModelCatalog(lazy); !ok || len(got) != 1 || got[0].Slug != "gpt-live" {
		t.Fatalf("lazy catalog = %#v, %v; want the delegated live catalog", got, ok)
	}

	// Access denial clears the live catalog.
	manager.RefreshIfNewETag(CatalogETagHint("etag-2"))
	if got, ok := RefreshedModelCatalog(manager); ok || got != nil {
		t.Fatalf("refreshed catalog after access denial = %#v, %v; want none", got, ok)
	}

	// Identity mismatch invalidates the live snapshot.
	manager2 := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		Endpoint: &scriptedModelsEndpoint{results: []scriptedModelsEndpointResult{
			{response: &ModelsEndpointResponse{Models: models}},
		}},
		Identity: "identity-b",
	})
	manager2.RawModelCatalog(RefreshOnline)
	if _, ok := RefreshedModelCatalog(manager2); !ok {
		t.Fatal("expected a live catalog for identity-b")
	}
	manager2.mu.Lock()
	manager2.identity = "identity-c"
	manager2.mu.Unlock()
	if _, ok := RefreshedModelCatalog(manager2); ok {
		t.Fatal("a catalog for another identity must not be live")
	}

	// Disabled API-key discovery hides the live catalog (Rust current_provider_catalog).
	apiKey := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{
		Endpoint: &scriptedModelsEndpoint{results: []scriptedModelsEndpointResult{
			{response: &ModelsEndpointResponse{Models: models}},
		}},
		Identity:             "identity-key",
		SupportsAPIKeyModels: true,
		APIKeyAuth:           true,
	})
	SetAPIKeyModelDiscoveryEnabled(apiKey, true)
	apiKey.RawModelCatalog(RefreshOnline)
	if _, ok := RefreshedModelCatalog(apiKey); !ok {
		t.Fatal("expected a live API-key catalog while discovery is enabled")
	}
	SetAPIKeyModelDiscoveryEnabled(apiKey, false)
	if _, ok := RefreshedModelCatalog(apiKey); ok {
		t.Fatal("disabled API-key discovery must hide the live catalog")
	}
	// A statically configured manager never qualifies.
	if _, ok := RefreshedModelCatalog(NewStaticModelsManager(ModelsResponse{Models: models})); ok {
		t.Fatal("a static catalog must not report a refreshed catalog")
	}
}

// TestTrustedGuardianCatalogCapabilityIsHostOnlyLikeRust mirrors Rust #70352:
// trusted_guardian_catalog is a host-only serde-skip capability. Config cannot
// enable it, serialization omits it, and unrelated config keys stay strict.
func TestTrustedGuardianCatalogCapabilityIsHostOnlyLikeRust(t *testing.T) {
	parsed, err := ProviderInfoFromConfig(map[string]any{
		"name":         "Example",
		"base_url":     "https://example.com/v1",
		"capabilities": map[string]any{"trusted_guardian_catalog": true},
	})
	if err != nil {
		t.Fatalf("ProviderInfoFromConfig() error = %v", err)
	}
	if parsed.Capabilities == nil || parsed.HostTrustsGuardianCatalog() {
		t.Fatalf("config enabled trusted_guardian_catalog: %#v", parsed.Capabilities)
	}
	var decoded ProviderCapabilitiesOverride
	if err := json.Unmarshal([]byte(`{"trusted_guardian_catalog":true,"tool_search_fallback":true}`), &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if decoded.TrustedGuardianCatalog || decoded.ToolSearchFallback {
		t.Fatalf("JSON enabled a host-only capability: %#v", decoded)
	}
	encoded, err := json.Marshal(ProviderCapabilitiesOverride{TrustedGuardianCatalog: true})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if string(encoded) != "{}" {
		t.Fatalf("encoded capabilities = %s, want {}", encoded)
	}
	if _, err := ProviderInfoFromConfig(map[string]any{
		"name":         "Example",
		"base_url":     "https://example.com/v1",
		"capabilities": map[string]any{"unknown": true},
	}); err == nil {
		t.Fatal("unknown capability must still be rejected")
	}
	host := ProviderInfo{Capabilities: &ProviderCapabilitiesOverride{TrustedGuardianCatalog: true}}
	if !host.HostTrustsGuardianCatalog() {
		t.Fatal("host-injected trust was not reported")
	}
}
