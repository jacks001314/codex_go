package mcp

import (
	"context"
	"sync"
	"testing"
	"time"
)

type appsCatalogStoreCall struct {
	revision AppsDiscoveryRevision
	snapshot *AppsCatalogSnapshot
}

type fakeAppsCatalogPersistence struct {
	mu         sync.Mutex
	revision   AppsDiscoveryRevision
	enabled    bool
	snapshot   *AppsCatalogSnapshot
	serverInfo *MCPServerInfo
	loadGate   <-chan struct{}
	prefetches int
	loads      int
	stores     []appsCatalogStoreCall
}

func (p *fakeAppsCatalogPersistence) DiscoveryRevision(AppsCatalogIdentity, *AppsMCPConfig) (AppsDiscoveryRevision, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.revision, p.enabled
}

func (p *fakeAppsCatalogPersistence) Prefetch(AppsCatalogIdentity, *AppsMCPConfig, AppsDiscoveryRevision) {
	p.mu.Lock()
	p.prefetches++
	p.mu.Unlock()
}

func (p *fakeAppsCatalogPersistence) Load(ctx context.Context, _ AppsCatalogIdentity, _ *AppsMCPConfig, _ AppsDiscoveryRevision) (*AppsCatalogSnapshot, error) {
	p.mu.Lock()
	p.loads++
	gate := p.loadGate
	p.mu.Unlock()
	if gate != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-gate:
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneAppsCatalogSnapshot(p.snapshot), nil
}

func (p *fakeAppsCatalogPersistence) Store(_ AppsCatalogIdentity, _ *AppsMCPConfig, revision AppsDiscoveryRevision, _ *MCPServerInfo, snapshot *AppsCatalogSnapshot) {
	p.mu.Lock()
	p.stores = append(p.stores, appsCatalogStoreCall{revision: revision, snapshot: cloneAppsCatalogSnapshot(snapshot)})
	p.mu.Unlock()
}

func (p *fakeAppsCatalogPersistence) LoadServerInfo(AppsCatalogIdentity, *AppsMCPConfig) *MCPServerInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneMCPServerInfoForApps(p.serverInfo)
}

func (p *fakeAppsCatalogPersistence) setRevision(value byte) {
	p.mu.Lock()
	p.revision = AppsDiscoveryRevision{value}
	p.mu.Unlock()
}

func (p *fakeAppsCatalogPersistence) storeCalls() []appsCatalogStoreCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]appsCatalogStoreCall(nil), p.stores...)
}

func newAppsCatalogPersistenceService(t *testing.T, server *clientCatalogTestServer, persistence AppsCatalogPersistence) (*MCPService, ServerConfig) {
	t.Helper()
	config := ServerConfig{
		URL:                server.url(),
		Enabled:            true,
		StartupTimeout:     100 * time.Millisecond,
		StartupReadiness:   MCPStartupReadinessCatalog,
		appsDiscoveryOwner: t.Name(),
		CodexHome:          t.TempDir(),
	}
	service := NewMCPService(&RuntimeConfig{
		AppsCatalogPersistence: persistence,
		Servers: map[string]ServerRegistration{
			CodexAppsServerName: {Name: CodexAppsServerName, Config: config},
		},
	})
	t.Cleanup(func() { _ = service.Close() })
	return service, config
}

func cachedAppsTool(name string) MCPToolInfo {
	return MCPToolInfo{Name: name, Description: name, InputSchema: map[string]any{"type": "object"}}
}

func TestHostAppsCatalogCacheFirstStartupLikeRust(t *testing.T) {
	server := newClientCatalogTestServer(t, "live")
	persistence := &fakeAppsCatalogPersistence{
		enabled:    true,
		revision:   AppsDiscoveryRevision{1},
		snapshot:   &AppsCatalogSnapshot{Tools: []MCPToolInfo{cachedAppsTool("cached")}},
		serverInfo: &MCPServerInfo{Name: "cached-apps", Version: "saved"},
	}
	service, _ := newAppsCatalogPersistenceService(t, server, persistence)

	response, err := service.ListStatusChecked(&MCPListServerStatusParams{})
	if err != nil {
		t.Fatalf("ListStatusChecked() error = %v", err)
	}
	status := statusForServer(t, response, CodexAppsServerName)
	if got := clientCatalogToolNames(status.Tools); len(got) != 1 || got[0] != "cached" {
		t.Fatalf("cached tools = %#v, want cached", got)
	}
	if server.listCount() != 0 {
		t.Fatalf("tools/list calls = %d, want cache-first startup", server.listCount())
	}
	if status.ServerInfo == nil || status.ServerInfo.Name != "cached-apps" || status.ServerInfo.Version != "saved" {
		t.Fatalf("server info = %#v, want persisted metadata", status.ServerInfo)
	}
	persistence.mu.Lock()
	defer persistence.mu.Unlock()
	if persistence.prefetches != 1 || persistence.loads != 1 {
		t.Fatalf("prefetch/load = %d/%d, want 1/1", persistence.prefetches, persistence.loads)
	}
}

func TestHostAppsCatalogFailedStartupUsesPendingHitAndRejectsStaleRevisionLikeRust(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "hit", true: "stale"}[stale], func(t *testing.T) {
			server := newClientCatalogTestServer(t, "live")
			server.setFail(true)
			release := make(chan struct{})
			persistence := &fakeAppsCatalogPersistence{
				enabled:  true,
				revision: AppsDiscoveryRevision{1},
				snapshot: &AppsCatalogSnapshot{Tools: []MCPToolInfo{cachedAppsTool("cached")}},
				loadGate: release,
			}
			service, config := newAppsCatalogPersistenceService(t, server, persistence)
			config.StartupTimeout = time.Second
			if stale {
				persistence.setRevision(2)
			}
			close(release)
			result := service.inventoryStatusForConfig(0, CodexAppsServerName, &config, MCPServerStatus{}, false, "")
			if result.Err == nil {
				t.Fatal("live startup unexpectedly succeeded")
			}
			if stale {
				if len(result.Status.Tools) != 0 {
					t.Fatalf("stale cached tools = %#v, want none", result.Status.Tools)
				}
			} else if got := clientCatalogToolNames(result.Status.Tools); len(got) != 1 || got[0] != "cached" {
				t.Fatalf("fallback tools = %#v, want cached", got)
			}
			if len(persistence.storeCalls()) != 0 {
				t.Fatal("failed live startup must not be stored")
			}
		})
	}
}

func TestHostAppsCatalogLiveListingStoresCapturedRevisionLikeRust(t *testing.T) {
	server := newClientCatalogTestServer(t, "live")
	releaseList := make(chan struct{})
	server.setBlockLists(releaseList)
	persistence := &fakeAppsCatalogPersistence{enabled: true, revision: AppsDiscoveryRevision{1}}
	service, config := newAppsCatalogPersistenceService(t, server, persistence)

	done := make(chan mcpInventoryStatusResult, 1)
	go func() {
		done <- service.inventoryStatusForConfig(0, CodexAppsServerName, &config, MCPServerStatus{}, false, "")
	}()
	select {
	case <-server.listStarted:
	case <-time.After(time.Second):
		t.Fatal("live tools/list did not start")
	}
	persistence.setRevision(2)
	close(releaseList)
	result := <-done
	if result.Err != nil {
		t.Fatalf("live listing error = %v", result.Err)
	}
	calls := persistence.storeCalls()
	if len(calls) != 1 || calls[0].revision != (AppsDiscoveryRevision{1}) {
		t.Fatalf("store calls = %#v, want revision captured before tools/list", calls)
	}
	if got := clientCatalogToolNames(calls[0].snapshot.Tools); len(got) != 1 || got[0] != "live" {
		t.Fatalf("stored tools = %#v, want live", got)
	}
}

func TestHostAppsCatalogDelayedLoadCannotReplaceLiveListingLikeRust(t *testing.T) {
	server := newClientCatalogTestServer(t, "live")
	releaseLoad := make(chan struct{})
	persistence := &fakeAppsCatalogPersistence{
		enabled:  true,
		revision: AppsDiscoveryRevision{1},
		snapshot: &AppsCatalogSnapshot{Tools: []MCPToolInfo{cachedAppsTool("stale")}},
		loadGate: releaseLoad,
	}
	service, config := newAppsCatalogPersistenceService(t, server, persistence)
	result := service.inventoryStatusForConfig(0, CodexAppsServerName, &config, MCPServerStatus{}, false, "")
	if result.Err != nil {
		t.Fatalf("live listing error = %v", result.Err)
	}
	close(releaseLoad)
	identity, ok := service.toolCatalogIdentity(CodexAppsServerName, &config)
	if !ok {
		t.Fatal("Apps catalog has no cache identity")
	}
	service.waitAppsCatalogPrefetch(identity, time.Second)
	tools, ok := service.toolCatalogCacheStore().Entry(identity).CurrentTools(service.mcpNow())
	if !ok {
		t.Fatal("live catalog missing after delayed load")
	}
	if got := clientCatalogToolNames(tools); len(got) != 1 || got[0] != "live" {
		t.Fatalf("final cached tools = %#v, want live", got)
	}
}

func TestHostAppsCatalogModelScopedPersistenceIsolationLikeRust(t *testing.T) {
	server := newClientCatalogTestServer(t, "first")
	persistence := &fakeAppsCatalogPersistence{
		enabled:  true,
		revision: AppsDiscoveryRevision{1},
		snapshot: &AppsCatalogSnapshot{
			Tools:          []MCPToolInfo{cachedAppsTool("first")},
			ModelScoped:    true,
			DiscoveryModel: "first",
			DiscoveryScope: "first-scope",
		},
	}
	service, config := newAppsCatalogPersistenceService(t, server, persistence)
	if got, ok := service.cachedCatalogStartupTools(CodexAppsServerName, &config, MCPServerStatus{hostOwnedApps: true}, "first"); ok || len(got) != 0 {
		// The persisted snapshot's scope does not match this connection's
		// digest; it is intentionally rejected instead of leaking between
		// models or connections.
		if len(got) != 0 {
			t.Fatalf("mismatched model-scoped snapshot leaked: %#v", got)
		}
	}
	cfg, ok := service.ServerConfigForServer(CodexAppsServerName)
	if !ok {
		t.Fatal("Apps server config missing")
	}
	firstScope := service.appsStartupDiscoveryScope(CodexAppsServerName, &cfg, nil, "first")
	otherScope := service.appsStartupDiscoveryScope(CodexAppsServerName, &cfg, nil, "other")
	if firstScope == "" || otherScope == "" || firstScope == otherScope {
		t.Fatalf("model discovery scopes = %q and %q, want distinct non-empty scopes", firstScope, otherScope)
	}
	firstIdentity, ok := service.toolCatalogIdentity(CodexAppsServerName, &cfg, "first")
	if !ok {
		t.Fatal("first model catalog identity missing")
	}
	otherIdentity, ok := service.toolCatalogIdentity(CodexAppsServerName, &cfg, "other")
	if !ok {
		t.Fatal("other model catalog identity missing")
	}
	if firstIdentity == otherIdentity {
		t.Fatalf("different models shared catalog identity: %#v", firstIdentity)
	}
}
