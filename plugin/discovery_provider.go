package plugin

import (
	"context"
	"sort"
	"strings"
)

// MarketplaceQuery carries the effective request settings that decide whether
// account-backed remote plugin discovery participates in a request.
type MarketplaceQuery struct {
	RemotePluginEnabled bool
	AuthMode            string
}

// MarketplaceSources is the selected discovery source set for one request.
// A zero value deliberately selects neither source: the provider stack made the
// choice and disabled discovery for this request.
type MarketplaceSources struct {
	Local  bool
	Remote bool
}

func (s MarketplaceSources) RemoteSource() string {
	if !s.Remote {
		return ""
	}
	return RemoteCatalogScopeGlobal
}

func (s MarketplaceSources) RemoteMarketplace() string {
	if !s.Remote {
		return ""
	}
	return RemoteGlobalMarketplaceName
}

// ShadowsInstalled reports whether installed entries from this marketplace
// are superseded by the selected curated/remote source.
func (s MarketplaceSources) ShadowsInstalled(name string) bool {
	name = strings.TrimSpace(name)
	if s.Remote {
		return isOpenAICuratedMarketplaceName(name)
	}
	return name == RemoteGlobalMarketplaceName
}

// CuratedSync reports whether the local curated marketplace should sync.
func (s MarketplaceSources) CuratedSync() bool {
	return s.Local && !s.Remote
}

// MarketplaceDiscoveryOutcome carries marketplaces plus non-fatal load errors.
// Both layers are combined in provider registration order.
type MarketplaceDiscoveryOutcome struct {
	Marketplaces []Marketplace
	Errors       []MarketplaceLoadErrorInfo
}

// PluginDiscoveryInput mirrors the inputs that decide which uninstalled plugins
// are eligible for tool suggestions.
type PluginDiscoveryInput struct {
	ConfiguredPluginIDs          []string
	DisabledPluginIDs            []string
	LoadedAppConnectorIDs        []string
	RequireConfiguredOrAllowlist bool
}

// PluginDiscoveryProvider is the host pluggable plugin catalog source. It is
// distinct from PluginProvider, which resolves executor capability roots.
type PluginDiscoveryProvider interface {
	MarketplaceSources(query MarketplaceQuery) MarketplaceSources
	LocalMarketplaces() bool
	ListMarketplaces(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome
	ListInstalledPlugins(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome
	SearchPlugins(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome
	ListSuggestions(service *PluginService, ctx context.Context, input *PluginDiscoveryInput, sources MarketplaceSources) ([]DiscoverableInfo, error)
}

// PluginDiscoveryProviderFunc lets hosts inject a discovery layer without
// declaring a dedicated type. Unset callbacks behave like an empty provider.
type PluginDiscoveryProviderFunc struct {
	Sources      func(MarketplaceQuery) MarketplaceSources
	HasLocal     func() bool
	Marketplaces func(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome
	Installed    func(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome
	Search       func(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome
	Suggestions  func(*PluginService, context.Context, *PluginDiscoveryInput, MarketplaceSources) ([]DiscoverableInfo, error)
}

func (p PluginDiscoveryProviderFunc) MarketplaceSources(query MarketplaceQuery) MarketplaceSources {
	if p.Sources != nil {
		return p.Sources(query)
	}
	return MarketplaceSources{Local: p.LocalMarketplaces()}
}

func (p PluginDiscoveryProviderFunc) LocalMarketplaces() bool {
	return p.HasLocal != nil && p.HasLocal()
}

func (p PluginDiscoveryProviderFunc) ListMarketplaces(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome {
	if p.Marketplaces != nil {
		return p.Marketplaces(service, sources)
	}
	return MarketplaceDiscoveryOutcome{}
}

func (p PluginDiscoveryProviderFunc) ListInstalledPlugins(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome {
	if p.Installed != nil {
		return p.Installed(service, sources)
	}
	return MarketplaceDiscoveryOutcome{}
}

func (p PluginDiscoveryProviderFunc) SearchPlugins(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome {
	if p.Search != nil {
		return p.Search(service, sources)
	}
	return MarketplaceDiscoveryOutcome{}
}

func (p PluginDiscoveryProviderFunc) ListSuggestions(service *PluginService, ctx context.Context, input *PluginDiscoveryInput, sources MarketplaceSources) ([]DiscoverableInfo, error) {
	if p.Suggestions != nil {
		return p.Suggestions(service, ctx, input, sources)
	}
	return nil, nil
}

// LocalMarketplaceProvider discovers configured, repository, and curated
// marketplaces from the local filesystem.
type LocalMarketplaceProvider struct{}

func (LocalMarketplaceProvider) LocalMarketplaces() bool { return true }

func (LocalMarketplaceProvider) MarketplaceSources(MarketplaceQuery) MarketplaceSources {
	return MarketplaceSources{Local: true}
}

func (LocalMarketplaceProvider) ListMarketplaces(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome {
	return service.localDiscoveryMarketplaces(!sources.Remote)
}

func (LocalMarketplaceProvider) ListInstalledPlugins(service *PluginService, _ MarketplaceSources) MarketplaceDiscoveryOutcome {
	return service.localDiscoveryInstalledPlugins(true)
}

func (LocalMarketplaceProvider) SearchPlugins(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome {
	return service.localDiscoverySearch(sources.Local)
}

func (LocalMarketplaceProvider) ListSuggestions(service *PluginService, ctx context.Context, input *PluginDiscoveryInput, _ MarketplaceSources) ([]DiscoverableInfo, error) {
	return service.localDiscoverySuggestions(ctx, input)
}

// RemoteMarketplaceProvider exposes account-backed plugin directory metadata.
type RemoteMarketplaceProvider struct{}

func (RemoteMarketplaceProvider) IsActive(query MarketplaceQuery) bool {
	return query.RemotePluginEnabled && authModeUsesCodexBackend(query.AuthMode)
}

func (RemoteMarketplaceProvider) LocalMarketplaces() bool { return false }

func (p RemoteMarketplaceProvider) MarketplaceSources(query MarketplaceQuery) MarketplaceSources {
	if p.IsActive(query) {
		return MarketplaceSources{Remote: true}
	}
	return MarketplaceSources{}
}

func (RemoteMarketplaceProvider) ListMarketplaces(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome {
	return MarketplaceDiscoveryOutcome{}
}

func (RemoteMarketplaceProvider) ListInstalledPlugins(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome {
	return MarketplaceDiscoveryOutcome{}
}

func (RemoteMarketplaceProvider) SearchPlugins(*PluginService, MarketplaceSources) MarketplaceDiscoveryOutcome {
	return MarketplaceDiscoveryOutcome{}
}

func (RemoteMarketplaceProvider) ListSuggestions(service *PluginService, ctx context.Context, input *PluginDiscoveryInput, sources MarketplaceSources) ([]DiscoverableInfo, error) {
	return service.remoteDiscoverySuggestions(ctx, input, sources)
}

// CompositePluginProvider combines discovery layers in registration order.
// An empty stack performs no discovery.
type CompositePluginProvider struct {
	layers []PluginDiscoveryProvider
}

func NewCompositePluginProvider(layers ...PluginDiscoveryProvider) *CompositePluginProvider {
	provider := &CompositePluginProvider{}
	for _, layer := range layers {
		if layer != nil {
			provider.layers = append(provider.layers, layer)
		}
	}
	return provider
}

func (p *CompositePluginProvider) LocalMarketplaces() bool {
	if p == nil {
		return false
	}
	for _, layer := range p.layers {
		if layer.LocalMarketplaces() {
			return true
		}
	}
	return false
}

func (p *CompositePluginProvider) MarketplaceSources(query MarketplaceQuery) MarketplaceSources {
	if p == nil {
		return MarketplaceSources{}
	}
	var sources MarketplaceSources
	for _, layer := range p.layers {
		next := layer.MarketplaceSources(query)
		sources.Local = sources.Local || next.Local
		sources.Remote = sources.Remote || next.Remote
	}
	return sources
}

func (p *CompositePluginProvider) ListMarketplaces(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome {
	if p == nil {
		return MarketplaceDiscoveryOutcome{}
	}
	var combined MarketplaceDiscoveryOutcome
	for _, layer := range p.layers {
		outcome := layer.ListMarketplaces(service, sources)
		combined.Marketplaces = append(combined.Marketplaces, outcome.Marketplaces...)
		combined.Errors = append(combined.Errors, outcome.Errors...)
	}
	return combined
}

func (p *CompositePluginProvider) ListInstalledPlugins(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome {
	if p == nil {
		return MarketplaceDiscoveryOutcome{}
	}
	var combined MarketplaceDiscoveryOutcome
	for _, layer := range p.layers {
		outcome := layer.ListInstalledPlugins(service, sources)
		combined.Marketplaces = append(combined.Marketplaces, outcome.Marketplaces...)
		combined.Errors = append(combined.Errors, outcome.Errors...)
	}
	return combined
}

func (p *CompositePluginProvider) SearchPlugins(service *PluginService, sources MarketplaceSources) MarketplaceDiscoveryOutcome {
	if p == nil {
		return MarketplaceDiscoveryOutcome{}
	}
	var combined MarketplaceDiscoveryOutcome
	for _, layer := range p.layers {
		outcome := layer.SearchPlugins(service, sources)
		combined.Marketplaces = append(combined.Marketplaces, outcome.Marketplaces...)
		combined.Errors = append(combined.Errors, outcome.Errors...)
	}
	return combined
}

func (p *CompositePluginProvider) ListSuggestions(service *PluginService, ctx context.Context, input *PluginDiscoveryInput, sources MarketplaceSources) ([]DiscoverableInfo, error) {
	if p == nil {
		return nil, nil
	}
	var suggestions []DiscoverableInfo
	seen := map[string]bool{}
	for _, layer := range p.layers {
		next, err := layer.ListSuggestions(service, ctx, input, sources)
		if err != nil {
			return nil, err
		}
		for i := range next {
			candidate := next[i]
			id := strings.TrimSpace(candidate.ID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			suggestions = append(suggestions, cloneDiscoverable(&candidate))
		}
	}
	sort.SliceStable(suggestions, func(i, j int) bool {
		if suggestions[i].Name == suggestions[j].Name {
			return suggestions[i].ID < suggestions[j].ID
		}
		return suggestions[i].Name < suggestions[j].Name
	})
	return suggestions, nil
}
