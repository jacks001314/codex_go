package apps

import "strings"

// AvailableForGuidance returns callable connector metadata without fetching the
// remote app directory. Guidance is based on tools already available to the
// thread, not on the marketplace's discoverable inventory.
func (s *AppService) AvailableForGuidance(threadID string, values map[string]any) ([]AppEntry, error) {
	snapshot := s.snapshot()
	accessible, _, err := s.accessibleAppsForList(snapshot.accessibleProvider, &AppAccessibleListParams{ThreadID: threadID}, snapshot.staticApps)
	if err != nil {
		return nil, err
	}
	return WithAppEnabledState(accessible, AppsConfigFromValues(values), nil), nil
}

// AppAccessibleConnector summarizes one accessible connector for callers that
// only need its enablement.
type AppAccessibleConnector struct {
	ID      string
	Enabled bool
}

// AppAccessibleConnectorProvider is an optional capability for accessible
// providers that can enumerate connectors without building the display catalog.
type AppAccessibleConnectorProvider interface {
	ListAccessibleConnectors(params *AppAccessibleListParams) ([]AppAccessibleConnector, error)
}

// HasEnabledAccessibleConnector reports whether any accessible connector is
// enabled. App usage guidance only needs one enabled app, so callers check the
// model and configuration first and this scan stops at the first match
// (Rust #68023). Providers that can enumerate connectors use the pathless
// scan; other providers fall back to the materialized accessible catalog.
func (s *AppService) HasEnabledAccessibleConnector(threadID string, values map[string]any) (bool, error) {
	if s == nil {
		return false, nil
	}
	evaluator := NewAppToolPolicyEvaluator(AppsConfigFromValues(values))
	snapshot := s.snapshot()
	for i := range snapshot.staticApps {
		app := snapshot.staticApps[i]
		if app.IsAccessible && evaluator.enabledAfterPolicy(app) {
			return true, nil
		}
	}
	if snapshot.accessibleProvider == nil {
		return false, nil
	}
	params := &AppAccessibleListParams{ThreadID: threadID}
	if provider, ok := snapshot.accessibleProvider.(AppAccessibleConnectorProvider); ok {
		connectors, cached := s.cachedAccessibleConnectors(threadID)
		if !cached {
			var err error
			connectors, err = provider.ListAccessibleConnectors(params)
			if err != nil {
				return false, err
			}
			s.storeAccessibleConnectors(threadID, connectors)
		}
		for i := range connectors {
			entry := AppEntry{ID: connectors[i].ID, IsEnabled: connectors[i].Enabled, Enabled: connectors[i].Enabled}
			if evaluator.enabledAfterPolicy(entry) {
				return true, nil
			}
		}
		return false, nil
	}
	accessible, _, err := s.accessibleAppsForList(snapshot.accessibleProvider, params, snapshot.staticApps)
	if err != nil {
		return false, err
	}
	for i := range accessible {
		if accessible[i].IsAccessible && evaluator.enabledAfterPolicy(accessible[i]) {
			return true, nil
		}
	}
	return false, nil
}

func (s *AppService) cachedAccessibleConnectors(threadID string) ([]AppAccessibleConnector, bool) {
	key := strings.TrimSpace(threadID)
	s.mu.Lock()
	defer s.mu.Unlock()
	connectors, ok := s.accessibleConnectorCaches[key]
	return append([]AppAccessibleConnector(nil), connectors...), ok
}

func (s *AppService) storeAccessibleConnectors(threadID string, connectors []AppAccessibleConnector) {
	key := strings.TrimSpace(threadID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accessibleConnectorCaches == nil {
		s.accessibleConnectorCaches = map[string][]AppAccessibleConnector{}
	}
	s.accessibleConnectorCaches[key] = append([]AppAccessibleConnector(nil), connectors...)
}
