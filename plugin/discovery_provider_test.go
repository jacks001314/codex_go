package plugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMarketplaceSourcesMatrixLikeRust(t *testing.T) {
	composite := NewCompositePluginProvider(LocalMarketplaceProvider{}, RemoteMarketplaceProvider{})
	tests := []struct {
		name          string
		remoteEnabled bool
		authMode      string
		wantLocal     bool
		wantRemote    bool
	}{
		{name: "remote disabled", remoteEnabled: false, authMode: "chatgpt", wantLocal: true},
		{name: "api key", remoteEnabled: true, authMode: "api-key", wantLocal: true},
		{name: "chatgpt", remoteEnabled: true, authMode: "chatgpt", wantLocal: true, wantRemote: true},
		{name: "external chatgpt", remoteEnabled: true, authMode: "chatgptAuthTokens", wantLocal: true, wantRemote: true},
		{name: "agent identity", remoteEnabled: true, authMode: "agent-identity", wantLocal: true, wantRemote: true},
		{name: "personal access token", remoteEnabled: true, authMode: "personal-access-token", wantLocal: true, wantRemote: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := composite.MarketplaceSources(MarketplaceQuery{RemotePluginEnabled: tc.remoteEnabled, AuthMode: tc.authMode})
			if got.Local != tc.wantLocal || got.Remote != tc.wantRemote {
				t.Fatalf("sources = %+v, want local=%v remote=%v", got, tc.wantLocal, tc.wantRemote)
			}
			if tc.wantRemote {
				if got.RemoteSource() != RemoteCatalogScopeGlobal || got.RemoteMarketplace() != RemoteGlobalMarketplaceName {
					t.Fatalf("remote source = %q/%q", got.RemoteSource(), got.RemoteMarketplace())
				}
				if !got.ShadowsInstalled(OpenAICuratedMarketplaceName) || !got.ShadowsInstalled(OpenAIAPICuratedMarketplaceName) {
					t.Fatal("remote source must shadow local curated marketplaces")
				}
				if got.ShadowsInstalled(RemoteGlobalMarketplaceName) {
					t.Fatal("remote source must not shadow itself")
				}
			} else {
				if got.RemoteSource() != "" || got.RemoteMarketplace() != "" {
					t.Fatalf("inactive remote source = %q/%q", got.RemoteSource(), got.RemoteMarketplace())
				}
				if !got.ShadowsInstalled(RemoteGlobalMarketplaceName) || got.ShadowsInstalled(OpenAICuratedMarketplaceName) {
					t.Fatal("local-only source must shadow only the remote installed marketplace")
				}
			}
			if got.CuratedSync() != (tc.wantLocal && !tc.wantRemote) {
				t.Fatalf("curated sync = %v for %+v", got.CuratedSync(), got)
			}
		})
	}
	empty := NewCompositePluginProvider()
	if sources := empty.MarketplaceSources(MarketplaceQuery{RemotePluginEnabled: true, AuthMode: "chatgpt"}); sources != (MarketplaceSources{}) {
		t.Fatalf("empty stack sources = %+v", sources)
	}
}

func TestCompositeDiscoveryOrderErrorsAndSuggestionDedupLikeRust(t *testing.T) {
	local := PluginDiscoveryProviderFunc{
		HasLocal: func() bool { return true },
		Marketplaces: func(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome {
			return MarketplaceDiscoveryOutcome{Marketplaces: []Marketplace{{Name: "local-a"}, {Name: "local-b"}}, Errors: []MarketplaceLoadErrorInfo{{MarketplacePath: "local", Message: "local-error"}}}
		},
		Installed: func(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome {
			return MarketplaceDiscoveryOutcome{Marketplaces: []Marketplace{{Name: "local-installed"}}}
		},
		Search: func(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome {
			return MarketplaceDiscoveryOutcome{Marketplaces: []Marketplace{{Name: "local-search"}}}
		},
		Suggestions: func(*PluginService, context.Context, *PluginDiscoveryInput, MarketplaceSources) ([]DiscoverableInfo, error) {
			return []DiscoverableInfo{{ID: "b", Name: "Beta", Description: "from-local"}, {ID: "a", Name: "Zeta", Description: "from-local"}}, nil
		},
	}
	remote := PluginDiscoveryProviderFunc{
		Suggestions: func(*PluginService, context.Context, *PluginDiscoveryInput, MarketplaceSources) ([]DiscoverableInfo, error) {
			return []DiscoverableInfo{{ID: "a", Name: "Zeta", Description: "from-remote"}, {ID: "c", Name: "Alpha"}}, nil
		},
		Marketplaces: func(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome {
			return MarketplaceDiscoveryOutcome{Marketplaces: []Marketplace{{Name: "remote-a"}}, Errors: []MarketplaceLoadErrorInfo{{MarketplacePath: "remote", Message: "remote-error"}}}
		},
	}
	stack := NewCompositePluginProvider(local, remote)
	if !stack.LocalMarketplaces() {
		t.Fatal("composite with local layer must report local")
	}
	if got := stack.MarketplaceSources(MarketplaceQuery{}); got != (MarketplaceSources{Local: true}) {
		t.Fatalf("local default sources = %+v", got)
	}
	sources := MarketplaceSources{Remote: true}
	listed := stack.ListMarketplaces(nil, sources)
	if len(listed.Marketplaces) != 3 || listed.Marketplaces[0].Name != "local-a" || listed.Marketplaces[2].Name != "remote-a" {
		t.Fatalf("marketplace order = %+v", listed.Marketplaces)
	}
	if len(listed.Errors) != 2 || listed.Errors[0].MarketplacePath != "local" || listed.Errors[1].MarketplacePath != "remote" {
		t.Fatalf("marketplace errors = %+v", listed.Errors)
	}
	if got := stack.ListInstalledPlugins(nil, sources); len(got.Marketplaces) != 1 || got.Marketplaces[0].Name != "local-installed" {
		t.Fatalf("installed = %+v", got)
	}
	if got := stack.SearchPlugins(nil, sources); len(got.Marketplaces) != 1 || got.Marketplaces[0].Name != "local-search" {
		t.Fatalf("search = %+v", got)
	}
	suggestions, err := stack.ListSuggestions(nil, context.Background(), nil, sources)
	if err != nil || len(suggestions) != 3 {
		t.Fatalf("suggestions = %+v err=%v", suggestions, err)
	}
	if suggestions[0].ID != "c" || suggestions[1].ID != "b" || suggestions[2].ID != "a" {
		t.Fatalf("suggestion sort = %+v", suggestions)
	}
	if suggestions[2].Description != "from-local" {
		t.Fatalf("same-id local suggestion must win first: %+v", suggestions[2])
	}
	failing := NewCompositePluginProvider(PluginDiscoveryProviderFunc{
		Suggestions: func(*PluginService, context.Context, *PluginDiscoveryInput, MarketplaceSources) ([]DiscoverableInfo, error) {
			return nil, errors.New("provider failed")
		},
	})
	if _, err := failing.ListSuggestions(nil, context.Background(), nil, sources); err == nil {
		t.Fatal("provider error was swallowed")
	}
}

func TestZeroValuePluginServiceKeepsLocalDiscoveryCompatibility(t *testing.T) {
	service := &PluginService{
		codexHome: t.TempDir(),
		plugins:   map[string]PluginDetail{},
	}
	if !service.HasLocalMarketplaceProvider() {
		t.Fatal("zero-value service must retain local discovery compatibility")
	}
	if sources := service.MarketplaceSources(false, ""); sources != (MarketplaceSources{Local: true}) {
		t.Fatalf("zero-value sources = %+v", sources)
	}
}

func TestNoLocalMarketplaceProviderSkipsLocalDiscoveryAndMutationsLikeRust(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	writeTestMarketplacePlugin(t, root, "sample")
	service := NewPluginService()
	service.SetCodexHome(home)
	if _, err := service.AddMarketplace(&MarketplaceAddParams{Name: "debug", Source: root}); err != nil {
		t.Fatalf("AddMarketplace() error = %v", err)
	}
	service.AddPlugin(PluginDetail{Summary: PluginSummary{
		ID: "installed@debug", Name: "installed", DisplayName: "Installed", MarketplaceName: "debug", Installed: true, Enabled: true,
	}})
	service.SetDiscoveryProvider(NewCompositePluginProvider(RemoteMarketplaceProvider{}))
	if service.HasLocalMarketplaceProvider() {
		t.Fatal("remote-only stack reported a local layer")
	}
	if list := service.List(&PluginListParams{IncludeInstalled: true}); len(list.Marketplaces) != 1 || list.Marketplaces[0].Name != "" {
		t.Fatalf("remote-only list exposed local marketplaces: %+v", list.Marketplaces)
	}
	if discovered := service.localDiscoverySearch(true); len(discovered.Marketplaces) != 0 {
		t.Fatalf("local search returned marketplaces without local layer: %+v", discovered.Marketplaces)
	}
	if _, err := service.Read(&PluginReadParams{MarketplacePath: filepath.Join(root, ".agents", "plugins", "marketplace.json"), PluginName: "sample"}); err == nil {
		t.Fatal("local read succeeded without a local layer")
	}
	if _, err := service.Install(&PluginInstallParams{PluginName: "sample", MarketplaceName: "debug"}); err == nil {
		t.Fatal("local install succeeded without a local layer")
	}
	if _, err := service.UpgradeConfiguredMarketplaces(map[string]any{"marketplaces": map[string]any{
		"debug": map[string]any{"source_type": "local", "source": root},
	}}, "", nil); err == nil {
		t.Fatal("local marketplace upgrade succeeded without a local layer")
	}
	if service.StartCuratedRepoSync(nil) {
		t.Fatal("curated sync started without a local layer")
	}
	if entries, _ := service.ResolveConfigMarketplaces(map[string]any{"marketplaces": map[string]any{
		"debug": map[string]any{"source_type": "local", "source": root},
	}}); len(entries) != 0 {
		t.Fatalf("config marketplaces = %+v, want none", entries)
	}
	// Installed packages survive missing local discovery.
	if installed := service.Installed(&PluginInstalledParams{}); len(installed.Plugins) != 1 || installed.Plugins[0].ID != "installed@debug" {
		t.Fatalf("installed packages = %+v", installed.Plugins)
	}
	if details := service.InstalledDetails(); len(details) != 1 || details[0].Summary.ID != "installed@debug" {
		t.Fatalf("installed details = %+v", details)
	}
	if caps := service.EnabledCapabilities(); len(caps) != 1 || caps[0].ConfigName != "installed@debug" {
		t.Fatalf("enabled capabilities = %+v", caps)
	}
	// Explicitly installing an empty stack disables all discovery; a nil pointer
	// does the same without panicking.
	service.SetDiscoveryProvider(nil)
	if service.HasLocalMarketplaceProvider() {
		t.Fatal("explicit nil provider reported local layer")
	}
	if got := service.List(&PluginListParams{IncludeInstalled: true}); len(got.Marketplaces) != 1 || got.Marketplaces[0].Name != "" || len(got.Plugins) != 1 {
		t.Fatalf("nil provider list = %+v", got)
	}
}

func TestRemoteOnlyProviderKeepsInstalledPackagesAndHooks(t *testing.T) {
	service := NewPluginService()
	service.AddPlugin(PluginDetail{
		Summary: PluginSummary{ID: "installed@local", Name: "installed", DisplayName: "Installed", MarketplaceName: "local", Installed: true, Enabled: true},
		Hooks:   []PluginHookSummary{{Key: "hook", Enabled: true}},
	})
	service.SetDiscoveryProvider(NewCompositePluginProvider(RemoteMarketplaceProvider{}))
	if caps := service.EnabledCapabilities(); len(caps) != 1 || caps[0].ConfigName != "installed@local" {
		t.Fatalf("capabilities = %+v", caps)
	}
	if roots := service.EnabledSkillRoots(); len(roots) != 0 {
		t.Fatalf("skill roots without executable root = %+v", roots)
	}
}

func TestRemoteDiscoveryUsesCachedGlobalCatalogAndFiltersInstalledLikeRust(t *testing.T) {
	home := t.TempDir()
	service := NewPluginService()
	service.SetCodexHome(home)
	cacheDir := filepath.Join(home, remoteCatalogCacheDir)
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := `{"fetched_at":"2020-01-01T00:00:00Z","plugins":[
		{"id":"remote_good","name":"github","scope":"GLOBAL","installation_policy":"AVAILABLE","status":"AVAILABLE","release":{"display_name":"Good","description":"Good plugin","app_ids":["connector-good"],"skills":[{"name":"do"},{"name":"review"}]}},
		{"id":"remote_installed","name":"installed","scope":"GLOBAL","installation_policy":"AVAILABLE","status":"AVAILABLE","release":{"display_name":"Installed"}},
		{"id":"remote_blocked","name":"blocked","scope":"GLOBAL","installation_policy":"NOT_AVAILABLE","status":"AVAILABLE","release":{"display_name":"Blocked"}},
		{"id":"remote_disabled","name":"disabled","scope":"GLOBAL","installation_policy":"AVAILABLE","status":"DISABLED_BY_ADMIN","release":{"display_name":"Disabled"}},
		{"id":"remote_other_scope","name":"other","scope":"USER","installation_policy":"AVAILABLE","status":"AVAILABLE","release":{"display_name":"Other"}}
	]}`
	if err := os.WriteFile(filepath.Join(cacheDir, "cache.json"), []byte(cache), 0o600); err != nil {
		t.Fatal(err)
	}
	service.AddPlugin(PluginDetail{Summary: PluginSummary{
		ID: "installed@openai-curated-remote", Name: "installed", MarketplaceName: RemoteGlobalMarketplaceName,
		RemotePluginID: "remote_installed", Installed: true, Enabled: true,
	}})
	sources := MarketplaceSources{Remote: true}
	got, err := service.remoteDiscoverySuggestions(context.Background(), &PluginDiscoveryInput{RequireConfiguredOrAllowlist: true}, sources)
	if err != nil {
		t.Fatalf("remoteDiscoverySuggestions() error = %v", err)
	}
	if len(got) != 1 || got[0].ID != "github@openai-curated-remote" || got[0].Name != "Good" || !got[0].HasSkills || len(got[0].MCPServerNames) != 0 {
		t.Fatalf("filtered remote suggestions = %+v", got)
	}
	// Disabled filter runs before allowlist/configured matching.
	service.SetSuggestedPluginProviderWithKey(nil, "")
	if got, _ := service.remoteDiscoverySuggestions(context.Background(), &PluginDiscoveryInput{
		DisabledPluginIDs:   []string{"github@openai-curated-remote"},
		ConfiguredPluginIDs: []string{"github@openai-curated-remote"},
	}, sources); len(got) != 0 {
		t.Fatalf("disabled remote suggestion survived = %+v", got)
	}
	// Remote source inactive: no suggestions and no endpoint read.
	if got, _ := service.remoteDiscoverySuggestions(context.Background(), &PluginDiscoveryInput{}, MarketplaceSources{}); len(got) != 0 {
		t.Fatalf("inactive remote source suggestions = %+v", got)
	}
}
