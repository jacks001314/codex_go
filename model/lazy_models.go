package model

import "sync"

// LazyModelsManager defers building the underlying ModelsManager until its
// first use, caching the successful result. It is used to feed an
// account-scoped model catalog into a long-lived service (for example the
// app-server Models service) whose auth is resolved lazily after construction.
// If the builder fails or returns nil, it falls back to the bundled static
// catalog (Rust #41467 / app-server account-scoped catalog refresh).
type LazyModelsManager struct {
	build func() (ModelsManager, error)

	mu                          sync.Mutex
	cached                      ModelsManager
	done                        bool
	apiKeyModelDiscoverySet     bool
	apiKeyModelDiscoveryEnabled bool
}

func NewLazyModelsManager(build func() (ModelsManager, error)) *LazyModelsManager {
	return &LazyModelsManager{build: build}
}

func (m *LazyModelsManager) resolve() ModelsManager {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done {
		if m.cached != nil {
			return m.cached
		}
		return NewStaticModelsManager(BundledModelsResponse())
	}
	m.done = true
	manager := ModelsManager(nil)
	if m.build != nil {
		built, err := m.build()
		if err == nil {
			manager = built
		}
	}
	if manager == nil {
		manager = NewStaticModelsManager(BundledModelsResponse())
	}
	if m.apiKeyModelDiscoverySet {
		SetAPIKeyModelDiscoveryEnabled(manager, m.apiKeyModelDiscoveryEnabled)
	}
	m.cached = manager
	return manager
}

// SetAPIKeyModelDiscoveryEnabled forwards the startup API-key discovery policy to
// the resolved manager, remembering it until the manager is first built (Rust
// #44392).
func (m *LazyModelsManager) SetAPIKeyModelDiscoveryEnabled(enabled bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.apiKeyModelDiscoverySet = true
	m.apiKeyModelDiscoveryEnabled = enabled
	cached := m.cached
	m.mu.Unlock()
	if cached != nil {
		SetAPIKeyModelDiscoveryEnabled(cached, enabled)
	}
}

// ForOriginator forwards catalog partitioning to the resolved manager
// (Rust #56284). A manager that cannot partition reports false.
func (m *LazyModelsManager) ForOriginator(originator string) (ModelsManager, bool) {
	if m == nil {
		return nil, false
	}
	partitioned, ok := m.resolve().(OriginatorModelsManager)
	if !ok {
		return nil, false
	}
	return partitioned.ForOriginator(originator)
}

func (m *LazyModelsManager) NeedsInitialization() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	cached := m.cached
	done := m.done
	m.mu.Unlock()
	if !done || cached == nil {
		return true
	}
	return cached.NeedsInitialization()
}

func (m *LazyModelsManager) ListModels(strategy RefreshStrategy) []ModelPreset {
	return m.resolve().ListModels(strategy)
}

func (m *LazyModelsManager) RawModelCatalog(strategy RefreshStrategy) ModelsResponse {
	return m.resolve().RawModelCatalog(strategy)
}

func (m *LazyModelsManager) ModelCatalogWithOrigins(strategy RefreshStrategy) []CatalogModel {
	return m.resolve().ModelCatalogWithOrigins(strategy)
}

// RefreshedModelCatalog delegates to the resolved manager (Rust #70352).
func (m *LazyModelsManager) RefreshedModelCatalog() ([]ModelInfo, bool) {
	return RefreshedModelCatalog(m.resolve())
}

func (m *LazyModelsManager) GetRemoteModels() []ModelInfo {
	return m.resolve().GetRemoteModels()
}

func (m *LazyModelsManager) GetDefaultModel(model string, allowProviderModelFallback bool, strategy RefreshStrategy) string {
	return m.resolve().GetDefaultModel(model, allowProviderModelFallback, strategy)
}

func (m *LazyModelsManager) GetModelInfo(model string, config *ModelsManagerConfig) ModelInfo {
	return m.resolve().GetModelInfo(model, config)
}

func (m *LazyModelsManager) GetCatalogModel(model string, config *ModelsManagerConfig) CatalogModel {
	return m.resolve().GetCatalogModel(model, config)
}

func (m *LazyModelsManager) RefreshIfNewETag(hint ModelsETagHint) {
	m.resolve().RefreshIfNewETag(hint)
}

// RefreshAfterAuthChange forwards Rust #46508's best-effort catalog refresh to
// the resolved manager.
func (m *LazyModelsManager) RefreshAfterAuthChange() {
	if m == nil {
		return
	}
	m.resolve().RefreshAfterAuthChange()
}

// ModelListUpdates forwards the resolved catalog's list-change wake channel
// (Rust #70606). An unresolved lazy manager has no channel yet; the first
// resolution happens on the same model/list call that starts the watcher.
func (m *LazyModelsManager) ModelListUpdates() <-chan bool {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	cached := m.cached
	m.mu.Unlock()
	if cached == nil {
		// A caller may subscribe before the first catalog read resolves the
		// manager; resolve now so the channel belongs to the live catalog.
		cached = m.resolve()
	}
	if cached == nil {
		return nil
	}
	return cached.ModelListUpdates()
}

// ModelListUpdated forwards the resolved catalog's list-update value
// (Rust #70606 `watch::Receiver::borrow`).
func (m *LazyModelsManager) ModelListUpdated() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	cached := m.cached
	m.mu.Unlock()
	if cached == nil {
		return false
	}
	if reporter, ok := cached.(interface{ ModelListUpdated() bool }); ok {
		return reporter.ModelListUpdated()
	}
	return false
}

// ModelListUpdatesVersion forwards the resolved catalog's list-update counter.
func (m *LazyModelsManager) ModelListUpdatesVersion() uint64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	cached := m.cached
	m.mu.Unlock()
	if cached == nil {
		return 0
	}
	if reporter, ok := cached.(interface{ ModelListUpdatesVersion() uint64 }); ok {
		return reporter.ModelListUpdatesVersion()
	}
	return 0
}

// CatalogIdentity forwards the running catalog's identity (Rust #46508).
func (m *LazyModelsManager) CatalogIdentity() string {
	if m == nil {
		return ""
	}
	return m.resolve().CatalogIdentity()
}
