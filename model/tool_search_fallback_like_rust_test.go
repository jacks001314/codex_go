package model

import (
	"encoding/json"
	"testing"

	"codex_go/auth"
)

// TestToolSearchFallbackRequiresDefaultCodexInferenceRoute mirrors Rust #68087
// `tool_search_fallback_requires_the_default_codex_inference_route`.
func TestToolSearchFallbackRequiresDefaultCodexInferenceRoute(t *testing.T) {
	info := CreateOpenAIProvider("")
	got := func(mutate func(*ProviderInfo)) bool {
		candidate := CreateOpenAIProvider("")
		if mutate != nil {
			mutate(&candidate)
		}
		return candidate.SupportsToolSearchFallback(OpenAIProviderID, true)
	}
	if !got(nil) {
		t.Fatal("default OpenAI provider lost the Codex tool-search fallback")
	}
	if !got(func(p *ProviderInfo) { p.ModelCatalogURL = "https://catalog.test/models" }) {
		t.Fatal("an explicit catalog URL must not disable the fallback")
	}
	for _, baseURL := range []string{
		ChatGPTCodexBaseURL + "/",
		ChatGPTCodexBaseURL + "/.",
		"https://chatgpt.com:443/backend-api/codex",
	} {
		if !got(func(p *ProviderInfo) { p.BaseURL = baseURL }) {
			t.Fatalf("base URL %q must name the default Codex route", baseURL)
		}
	}
	for _, baseURL := range []string{
		"https://chatgpt.com:8443/backend-api/codex",
		"https://proxy.test/backend-api/codex",
	} {
		if got(func(p *ProviderInfo) { p.BaseURL = baseURL }) {
			t.Fatalf("base URL %q must not qualify for the fallback", baseURL)
		}
	}
	if got(func(p *ProviderInfo) { p.EnvKey = "CUSTOM_API_KEY" }) {
		t.Fatal("a provider key provider must not use the first-party fallback")
	}
	if info.SupportsToolSearchFallback(OpenAIProviderID, false) {
		t.Fatal("API-key auth must not qualify for the fallback")
	}
	if info.SupportsToolSearchFallback("custom", true) {
		t.Fatal("a non-OpenAI provider without a capability opt-in must not qualify")
	}
}

// TestHostCanOptCodexEndpointIntoToolSearchFallback mirrors Rust #68087
// `host_can_opt_in_a_codex_endpoint_without_enabling_api_keys`.
func TestHostCanOptCodexEndpointIntoToolSearchFallback(t *testing.T) {
	info := CreateOpenAIProvider("https://host.test/api/codex")
	info.Name = "Company Codex"
	info.Capabilities = &ProviderCapabilitiesOverride{ToolSearchFallback: true}
	if !info.SupportsToolSearchFallback(OpenAIProviderID, true) {
		t.Fatal("capabilities.tool_search_fallback must opt a Codex endpoint in")
	}
	withoutCapability := CreateOpenAIProvider("https://host.test/api/codex")
	if withoutCapability.SupportsToolSearchFallback("company_codex", true) {
		t.Fatal("a custom provider without the capability must not qualify")
	}
	if info.SupportsToolSearchFallback(OpenAIProviderID, false) {
		t.Fatal("the capability opt-in still requires Codex backend auth")
	}
}

// TestToolSearchFallbackCapabilityIsNotConfigurable mirrors Rust #68087: the
// capability is host-only, so provider configuration cannot set it.
func TestToolSearchFallbackCapabilityIsNotConfigurable(t *testing.T) {
	var capabilities ProviderCapabilitiesOverride
	if err := json.Unmarshal([]byte(`{"tool_search_fallback":true}`), &capabilities); err != nil {
		t.Fatalf("provider capabilities decode error = %v", err)
	}
	if capabilities.ToolSearchFallback {
		t.Fatal("tool_search_fallback was set from configuration")
	}
	encoded, err := json.Marshal(ProviderCapabilitiesOverride{ToolSearchFallback: true})
	if err != nil {
		t.Fatalf("provider capabilities encode error = %v", err)
	}
	if string(encoded) != "{}" {
		t.Fatalf("encoded capabilities = %s, want {}", encoded)
	}
}

// TestSyntheticCatalogMissKeepsToolSearch mirrors Rust #68087's models-manager
// rule: a synthetic entry keeps tool search on a fallback route, while an
// explicitly configured catalog and catalog hits are left alone.
func TestSyntheticCatalogMissKeepsToolSearch(t *testing.T) {
	manager := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{ToolSearchFallback: true})
	miss := manager.GetModelInfo("future-model", nil)
	if !miss.UsedFallbackModelMetadata || !miss.SupportsSearchTool {
		t.Fatalf("synthetic catalog miss = %+v, want fallback metadata with tool search", miss)
	}

	withCatalog := manager.GetModelInfo("future-model", &ModelsManagerConfig{ModelCatalog: &ModelsResponse{}})
	if withCatalog.SupportsSearchTool {
		t.Fatal("an explicitly configured catalog must keep tool search off")
	}

	disabled := NewRemoteModelsManagerWithOptions(&RemoteModelsManagerOptions{})
	if disabled.GetModelInfo("future-model", nil).SupportsSearchTool {
		t.Fatal("without the fallback the synthetic entry must not enable tool search")
	}

	hitSlug := ""
	for _, bundled := range BundledModelsResponse().Models {
		if !bundled.SupportsSearchTool {
			continue
		}
		hitSlug = bundled.Slug
		break
	}
	if hitSlug == "" {
		t.Fatal("bundled catalog has no entry with tool search")
	}
	hit := manager.GetModelInfo(hitSlug, nil)
	if hit.UsedFallbackModelMetadata || !hit.SupportsSearchTool {
		t.Fatalf("catalog hit %q = %+v, want catalog metadata unchanged", hitSlug, hit)
	}
}

// TestConfiguredProviderWiresToolSearchFallbackFromCodexBackendAuth checks the
// provider wiring: only a ChatGPT Codex login marks catalog misses searchable.
func TestConfiguredProviderWiresToolSearchFallbackFromCodexBackendAuth(t *testing.T) {
	chatGPT := auth.FromChatGPTPlaceholder("browser")
	provider := &ConfiguredProvider{providerID: OpenAIProviderID, info: CreateOpenAIProvider(""), auth: &chatGPT}
	miss := provider.ModelsManager(nil).GetModelInfo("future-model", nil)
	if !miss.SupportsSearchTool {
		t.Fatalf("ChatGPT Codex catalog miss = %+v, want tool search enabled", miss)
	}

	apiKey := auth.FromAPIKey("sk-test")
	keyProvider := &ConfiguredProvider{providerID: OpenAIProviderID, info: CreateOpenAIProvider(""), auth: &apiKey}
	if keyProvider.ModelsManager(nil).GetModelInfo("future-model", nil).SupportsSearchTool {
		t.Fatal("API-key catalog miss must not enable tool search")
	}
}
