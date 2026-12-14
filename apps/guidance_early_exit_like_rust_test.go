package apps

import "testing"

type guidanceConnectorProvider struct {
	listCalls      int
	connectorCalls int
	connectors     []AppAccessibleConnector
	apps           []AppEntry
}

func (p *guidanceConnectorProvider) ListAccessibleApps(params *AppAccessibleListParams) (*AppAccessibleListResponse, error) {
	p.listCalls++
	return &AppAccessibleListResponse{Apps: p.apps, CodexAppsReady: true}, nil
}

func (p *guidanceConnectorProvider) ListAccessibleConnectors(params *AppAccessibleListParams) ([]AppAccessibleConnector, error) {
	p.connectorCalls++
	return append([]AppAccessibleConnector(nil), p.connectors...), nil
}

type guidanceListOnlyProvider struct{ listCalls int }

func (p *guidanceListOnlyProvider) ListAccessibleApps(params *AppAccessibleListParams) (*AppAccessibleListResponse, error) {
	p.listCalls++
	return &AppAccessibleListResponse{Apps: []AppEntry{{ID: "drive", IsAccessible: true, IsEnabled: true, EnabledExplicit: true}}, CodexAppsReady: true}, nil
}

// Rust #68023: app usage guidance only needs one enabled app, so the scan stops
// at the first enabled connector and never materializes the display catalog.
func TestHasEnabledAccessibleConnectorShortCircuitsLikeRust(t *testing.T) {
	provider := &guidanceConnectorProvider{connectors: []AppAccessibleConnector{{ID: "first", Enabled: false}, {ID: "second", Enabled: true}}}
	service := NewAppService(nil)
	service.SetAccessibleProviderWithKey(provider, "test")
	if enabled, err := service.HasEnabledAccessibleConnector("thread", nil); err != nil || !enabled {
		t.Fatalf("enabled = %t, err = %v", enabled, err)
	}
	if provider.listCalls != 0 || provider.connectorCalls != 1 {
		t.Fatalf("listCalls = %d connectorCalls = %d", provider.listCalls, provider.connectorCalls)
	}

	defaultOff := map[string]any{"apps": map[string]any{"_default": map[string]any{"enabled": false}}}
	if enabled, err := service.HasEnabledAccessibleConnector("thread", defaultOff); err != nil || enabled {
		t.Fatalf("default-off enabled = %t, err = %v", enabled, err)
	}

	reEnabled := map[string]any{"apps": map[string]any{
		"_default": map[string]any{"enabled": false},
		"first":    map[string]any{"enabled": true},
	}}
	if enabled, err := service.HasEnabledAccessibleConnector("thread", reEnabled); err != nil || !enabled {
		t.Fatalf("re-enabled = %t, err = %v", enabled, err)
	}
	if provider.connectorCalls != 1 {
		t.Fatalf("connectorCalls = %d, want one cached scan per thread", provider.connectorCalls)
	}
}

// Unconfigured connectors keep the enablement reported by their source, matching
// AppToolPolicyEvaluator::apply_app_enabled_state.
func TestHasEnabledAccessibleConnectorPreservesSourceStateLikeRust(t *testing.T) {
	provider := &guidanceConnectorProvider{connectors: []AppAccessibleConnector{{ID: "second", Enabled: false}}}
	service := NewAppService(nil)
	service.SetAccessibleProviderWithKey(provider, "test")
	if enabled, err := service.HasEnabledAccessibleConnector("thread", nil); err != nil || enabled {
		t.Fatalf("source-disabled enabled = %t, err = %v", enabled, err)
	}
}

func TestHasEnabledAccessibleConnectorFallsBackWithoutConnectorScan(t *testing.T) {
	provider := &guidanceListOnlyProvider{}
	service := NewAppService(nil)
	service.SetAccessibleProviderWithKey(provider, "test")
	if enabled, err := service.HasEnabledAccessibleConnector("thread", nil); err != nil || !enabled {
		t.Fatalf("fallback enabled = %t, err = %v", enabled, err)
	}
	if provider.listCalls != 1 {
		t.Fatalf("listCalls = %d", provider.listCalls)
	}
}

func TestHasEnabledAccessibleConnectorStaticAppsLikeRust(t *testing.T) {
	service := NewAppService([]AppEntry{{ID: "drive", IsAccessible: true, IsEnabled: true, EnabledExplicit: true}})
	if enabled, err := service.HasEnabledAccessibleConnector("thread", nil); err != nil || !enabled {
		t.Fatalf("static enabled = %t, err = %v", enabled, err)
	}
	inaccessible := NewAppService([]AppEntry{{ID: "drive", IsAccessible: false, IsEnabled: true, EnabledExplicit: true}})
	if enabled, err := inaccessible.HasEnabledAccessibleConnector("thread", nil); err != nil || enabled {
		t.Fatalf("inaccessible enabled = %t, err = %v", enabled, err)
	}
}
