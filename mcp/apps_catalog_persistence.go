package mcp

// Host-provided persistence for the connection-scoped Codex Apps catalog.
//
// Rust parity: codex-rs/connectors/src/connector_runtime/
// catalog_persistence.rs (#65798). The host owns storage and revision policy;
// MCP owns publication ordering and never lets a late persisted read replace a
// newer live tools/list result.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"time"
)

// AppsDiscoveryRevision identifies the host inputs used by one load or store.
type AppsDiscoveryRevision [32]byte

// AppsCatalogIdentity identifies the account/home catalog requested by a
// connection. Key is trusted runtime identity, never a credential.
type AppsCatalogIdentity struct {
	CodexHome string
	Key       string
}

// AppsMCPConfig gives a persistence provider the effective server declaration
// and the normalized discovery scope for this connection.
type AppsMCPConfig struct {
	Server         ServerConfig
	ClientScope    string
	DiscoveryModel string
}

// AppsCatalogSnapshot is a persisted model-visible Apps catalog.
type AppsCatalogSnapshot struct {
	Tools          []MCPToolInfo
	ToolListMeta   any
	DiscoveryScope string
	DiscoveryModel string
	ServerInfo     *MCPServerInfo
	// ModelScoped separates a model-specific Apps schema from the account-wide
	// startup inventory (Rust #66744). The default false keeps existing
	// account-wide persistence providers compatible.
	ModelScoped bool
}

// AppsCatalogPersistence is installed by a host for the lifetime of an MCP
// runtime. Prefetch starts before MCP startup; Load joins that read; Store is
// called in accepted live-publication order with the revision captured before
// tools/list.
type AppsCatalogPersistence interface {
	DiscoveryRevision(identity AppsCatalogIdentity, config *AppsMCPConfig) (AppsDiscoveryRevision, bool)
	Prefetch(identity AppsCatalogIdentity, config *AppsMCPConfig, revision AppsDiscoveryRevision)
	Load(ctx context.Context, identity AppsCatalogIdentity, config *AppsMCPConfig, revision AppsDiscoveryRevision) (*AppsCatalogSnapshot, error)
	Store(identity AppsCatalogIdentity, config *AppsMCPConfig, revision AppsDiscoveryRevision, serverInfo *MCPServerInfo, snapshot *AppsCatalogSnapshot)
}

// AppsCatalogServerInfoLoader is the optional server-metadata half of Rust's
// AppsCatalogPersistence. Keeping it separate gives Go providers the same
// default-noop behavior as the Rust trait's load_server_info method.
type AppsCatalogServerInfoLoader interface {
	LoadServerInfo(identity AppsCatalogIdentity, config *AppsMCPConfig) *MCPServerInfo
}

type appsCatalogLoadState struct {
	done     chan struct{}
	revision AppsDiscoveryRevision
	snapshot *AppsCatalogSnapshot
	err      error
}

func (s *MCPService) appsCatalogContext(name string, config *ServerConfig, discoveryModel ...string) (ToolCatalogIdentity, AppsCatalogIdentity, *AppsMCPConfig, bool) {
	if s == nil || s.appsCatalogPersistence == nil || config == nil || !IsCodexAppsMCPServerName(name) {
		return ToolCatalogIdentity{}, AppsCatalogIdentity{}, nil, false
	}
	owner := strings.TrimSpace(config.appsDiscoveryOwner)
	if owner == "" {
		return ToolCatalogIdentity{}, AppsCatalogIdentity{}, nil, false
	}
	scope := s.appsStartupDiscoveryScope(name, config, nil, discoveryModel...)
	if scope == "" {
		return ToolCatalogIdentity{}, AppsCatalogIdentity{}, nil, false
	}
	model := ""
	if len(discoveryModel) > 0 {
		model = strings.TrimSpace(discoveryModel[0])
	}
	identity := AppsCatalogIdentity{CodexHome: strings.TrimSpace(config.CodexHome), Key: owner}
	appsConfig := &AppsMCPConfig{Server: cloneServerConfig(config), ClientScope: scope, DiscoveryModel: model}
	return ToolCatalogIdentity{Server: strings.TrimSpace(name), Transport: "apps:" + scope}, identity, appsConfig, true
}

func (s *MCPService) toolCatalogIdentity(name string, config *ServerConfig, discoveryModel ...string) (ToolCatalogIdentity, bool) {
	if cacheIdentity, _, _, ok := s.appsCatalogContext(name, config, discoveryModel...); ok {
		return cacheIdentity, true
	}
	return mcpToolCatalogIdentity(name, config)
}

func (s *MCPService) startAppsCatalogPrefetches() {
	if s == nil || s.appsCatalogPersistence == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.appsCatalogCancel = cancel
	for key, config := range s.configs {
		name := s.publishedServerNameLocked(key)
		cacheIdentity, identity, appsConfig, ok := s.appsCatalogContext(name, &config)
		if !ok {
			continue
		}
		if loader, ok := s.appsCatalogPersistence.(AppsCatalogServerInfoLoader); ok {
			if info := cloneMCPServerInfoForApps(loader.LoadServerInfo(identity, appsConfig)); info != nil {
				status := s.servers[key]
				status.Server = *cloneMCPServerInfoForApps(info)
				status.ServerInfo = info
				s.servers[key] = status
			}
		}
		revision, ok := s.appsCatalogPersistence.DiscoveryRevision(identity, appsConfig)
		if !ok {
			continue
		}
		s.appsCatalogPersistence.Prefetch(identity, appsConfig, revision)
		entry := s.toolCatalogCacheStore().Entry(cacheIdentity)
		if entry == nil {
			continue
		}
		generation := entry.BeginFetch(s.mcpNow())
		state := &appsCatalogLoadState{done: make(chan struct{}), revision: revision}
		s.appsCatalogMu.Lock()
		s.appsCatalogLoads[cacheIdentity] = state
		s.appsCatalogMu.Unlock()
		go func(entry *ToolCatalogCacheEntry, identity AppsCatalogIdentity, config *AppsMCPConfig, state *appsCatalogLoadState, generation uint64) {
			defer close(state.done)
			snapshot, err := s.appsCatalogPersistence.Load(ctx, identity, config, state.revision)
			if err == nil && snapshot != nil {
				current, valid := s.appsCatalogPersistence.DiscoveryRevision(identity, config)
				if !valid || current != state.revision || (snapshot.DiscoveryScope != "" && snapshot.DiscoveryScope != config.ClientScope) {
					snapshot = nil
				}
				// Model-scoped snapshots must never satisfy an account-wide or
				// wrong-model reader (Rust #66744).
				if snapshot != nil {
					requestedModel := ""
					if config != nil {
						requestedModel = strings.TrimSpace(config.DiscoveryModel)
					}
					if snapshot.ModelScoped != (requestedModel != "") || (snapshot.ModelScoped && snapshot.DiscoveryScope == "") ||
						(snapshot.ModelScoped && strings.TrimSpace(snapshot.DiscoveryModel) != requestedModel) {
						snapshot = nil
					}
				}
			}
			state.snapshot, state.err = cloneAppsCatalogSnapshot(snapshot), err
			if snapshot != nil {
				entry.PublishIfNewest(generation, snapshot.Tools, snapshot.ToolListMeta, s.mcpNow())
			}
		}(entry, identity, appsConfig, state, generation)
	}
}

func (s *MCPService) discardAppsCatalogFetchRevision(name string, config *ServerConfig, generation uint64, discoveryModel ...string) {
	cacheIdentity, _, _, ok := s.appsCatalogContext(name, config, discoveryModel...)
	if !ok || generation == 0 {
		return
	}
	s.appsCatalogMu.Lock()
	revisions := s.appsCatalogFetchRevisions[cacheIdentity]
	delete(revisions, generation)
	if len(revisions) == 0 {
		delete(s.appsCatalogFetchRevisions, cacheIdentity)
	}
	s.appsCatalogMu.Unlock()
}

func (s *MCPService) waitAppsCatalogPrefetch(identity ToolCatalogIdentity, timeout time.Duration) {
	if s == nil || s.appsCatalogPersistence == nil {
		return
	}
	s.appsCatalogMu.Lock()
	state := s.appsCatalogLoads[identity]
	s.appsCatalogMu.Unlock()
	if state == nil {
		return
	}
	if timeout <= 0 {
		timeout = defaultMCPStartupTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-state.done:
	case <-timer.C:
	}
}

func (s *MCPService) rememberAppsCatalogFetchRevision(name string, config *ServerConfig, generation uint64, discoveryModel ...string) {
	cacheIdentity, identity, appsConfig, ok := s.appsCatalogContext(name, config, discoveryModel...)
	if !ok || generation == 0 {
		return
	}
	revision, ok := s.appsCatalogPersistence.DiscoveryRevision(identity, appsConfig)
	if !ok {
		return
	}
	s.appsCatalogMu.Lock()
	if s.appsCatalogFetchRevisions[cacheIdentity] == nil {
		s.appsCatalogFetchRevisions[cacheIdentity] = map[uint64]AppsDiscoveryRevision{}
	}
	s.appsCatalogFetchRevisions[cacheIdentity][generation] = revision
	s.appsCatalogMu.Unlock()
}

func (s *MCPService) persistAppsCatalog(name string, config *ServerConfig, generation uint64, tools []MCPToolInfo, meta any, discoveryModel ...string) {
	cacheIdentity, identity, appsConfig, ok := s.appsCatalogContext(name, config, discoveryModel...)
	if !ok || generation == 0 {
		return
	}
	s.appsCatalogMu.Lock()
	revision, found := s.appsCatalogFetchRevisions[cacheIdentity][generation]
	delete(s.appsCatalogFetchRevisions[cacheIdentity], generation)
	s.appsCatalogMu.Unlock()
	if !found {
		return
	}
	serverInfo := &MCPServerInfo{Name: strings.TrimSpace(name), Command: firstNonEmptyMCP(config.Command, config.URL), Args: append([]string(nil), config.Args...)}
	modelScoped := false
	if len(discoveryModel) > 0 {
		modelScoped = strings.TrimSpace(discoveryModel[0]) != ""
	}
	model := ""
	if modelScoped {
		model = strings.TrimSpace(discoveryModel[0])
	}
	snapshot := &AppsCatalogSnapshot{
		Tools:          cloneAppsStartupTools(tools),
		ToolListMeta:   cloneJSONValue(meta),
		DiscoveryScope: appsConfig.ClientScope,
		DiscoveryModel: model,
		ServerInfo:     cloneMCPServerInfoForApps(serverInfo),
		ModelScoped:    modelScoped,
	}
	s.appsCatalogPersistence.Store(identity, appsConfig, revision, serverInfo, snapshot)
}

func cloneAppsCatalogSnapshot(snapshot *AppsCatalogSnapshot) *AppsCatalogSnapshot {
	if snapshot == nil {
		return nil
	}
	return &AppsCatalogSnapshot{
		Tools:          cloneAppsStartupTools(snapshot.Tools),
		ToolListMeta:   cloneJSONValue(snapshot.ToolListMeta),
		DiscoveryScope: snapshot.DiscoveryScope,
		DiscoveryModel: snapshot.DiscoveryModel,
		ServerInfo:     cloneMCPServerInfoForApps(snapshot.ServerInfo),
		ModelScoped:    snapshot.ModelScoped,
	}
}

func cloneMCPServerInfoForApps(info *MCPServerInfo) *MCPServerInfo {
	if info == nil {
		return nil
	}
	return &MCPServerInfo{
		Name:        info.Name,
		Title:       cloneStringPtr(info.Title),
		Version:     info.Version,
		Description: cloneStringPtr(info.Description),
		Icons:       append([]any(nil), info.Icons...),
		WebsiteURL:  cloneStringPtr(info.WebsiteURL),
		Command:     info.Command,
		Args:        append([]string(nil), info.Args...),
	}
}

// AppsDiscoveryRevisionForConfig is a convenient deterministic revision for
// providers whose destination follows the effective MCP config.
func AppsDiscoveryRevisionForConfig(identity AppsCatalogIdentity, config *AppsMCPConfig) AppsDiscoveryRevision {
	clientScope := ""
	if config != nil {
		clientScope = config.ClientScope
	}
	encoded, _ := json.Marshal([]any{identity, clientScope})
	return sha256.Sum256(encoded)
}
