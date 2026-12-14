package appserver

import (
	"context"
	"sync"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/plugin"
)

// pausedPluginCatalogProvider mirrors Rust's PausedPluginList (#68000): every
// call announces its start and waits for the test to release it or for its
// context to be cancelled.
type pausedPluginCatalogProvider struct {
	mu       sync.Mutex
	calls    int
	started  []chan struct{}
	release  []chan struct{}
	canceled []chan struct{}
}

func newPausedPluginCatalogProvider(lookups int) *pausedPluginCatalogProvider {
	provider := &pausedPluginCatalogProvider{}
	for index := 0; index < lookups; index++ {
		provider.started = append(provider.started, make(chan struct{}, 1))
		provider.release = append(provider.release, make(chan struct{}))
		provider.canceled = append(provider.canceled, make(chan struct{}, 1))
	}
	return provider
}

func (p *pausedPluginCatalogProvider) ListPlugins(ctx context.Context, _ plugin.PluginListQuery) (*plugin.PluginCatalog, error) {
	p.mu.Lock()
	index := p.calls
	p.calls++
	p.mu.Unlock()
	if index >= len(p.started) {
		return &plugin.PluginCatalog{Entries: []plugin.PluginCatalogEntry{{DisplayName: "Cloud Notes"}}}, nil
	}
	p.started[index] <- struct{}{}
	select {
	case <-p.release[index]:
	case <-ctx.Done():
		select {
		case p.canceled[index] <- struct{}{}:
		default:
		}
		return nil, ctx.Err()
	}
	return &plugin.PluginCatalog{Entries: []plugin.PluginCatalogEntry{{DisplayName: "Cloud Notes"}}}, nil
}

func (p *pausedPluginCatalogProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func waitForPluginLookup(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("cloud plugin lookup did not start")
	}
}

func waitForCloudCatalogWork(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cloud catalog work did not finish")
	}
}

// Rust #68000: a prewarm that waits out its deadline behind the catalog lock
// still gets a full lookup budget and publishes the catalog.
func TestCloudCatalogPrewarmKeepsLookupBudgetAfterLockDelayLikeRust(t *testing.T) {
	provider := newPausedPluginCatalogProvider(2)
	router := newCloudCatalogTestRouter(t, provider)
	cfg := &config.Config{}

	lockCtx, cancelLock := context.WithCancel(context.Background())
	lockDone := make(chan struct{})
	go func() {
		defer close(lockDone)
		router.refreshCloudPluginCatalogForStep(lockCtx, cfg, "thread-a", "turn-1")
	}()
	waitForPluginLookup(t, provider.started[0])

	budget := 60 * time.Millisecond
	prewarmDone := make(chan struct{})
	go func() {
		defer close(prewarmDone)
		router.prewarmCloudPluginCatalogWhileIdle(context.Background(), cfg, "thread-a", "turn-2", budget)
	}()

	time.Sleep(budget + 40*time.Millisecond)
	select {
	case <-prewarmDone:
		t.Fatal("prewarm finished while the catalog lock was still held")
	default:
	}

	// The lock holder is cancelled rather than published, so the prewarm is the
	// discovery that lands.
	cancelLock()
	close(provider.release[0])
	waitForCloudCatalogWork(t, lockDone)
	waitForPluginLookup(t, provider.started[1])
	if catalog := router.services.Plugins.CloudPluginCatalog(); catalog != nil {
		t.Fatal("catalog published before the prewarm lookup finished")
	}
	close(provider.release[1])
	waitForCloudCatalogWork(t, prewarmDone)

	catalog := router.services.Plugins.CloudPluginCatalog()
	if catalog == nil || len(catalog.Entries) != 1 || catalog.Entries[0].DisplayName != "Cloud Notes" {
		t.Fatalf("published catalog = %#v, want the prewarmed cloud plugins", catalog)
	}
	if got := provider.count(); got != 2 {
		t.Fatalf("cloud plugin lookups = %d, want 2", got)
	}
}

// Rust #68000: input arriving during the extension cancels the lookup instead of
// publishing its catalog.
func TestCloudCatalogPrewarmStopsWhenIdleEndsLikeRust(t *testing.T) {
	provider := newPausedPluginCatalogProvider(1)
	router := newCloudCatalogTestRouter(t, provider)
	cfg := &config.Config{}

	prewarmDone := make(chan struct{})
	go func() {
		defer close(prewarmDone)
		router.prewarmCloudPluginCatalogWhileIdle(context.Background(), cfg, "thread-a", "turn-1", time.Second)
	}()
	waitForPluginLookup(t, provider.started[0])

	router.endCloudPluginPrewarmIdle("thread-a")
	waitForCloudCatalogWork(t, prewarmDone)

	select {
	case <-provider.canceled[0]:
	case <-time.After(5 * time.Second):
		t.Fatal("ending the idle period did not cancel the running lookup")
	}
	if catalog := router.services.Plugins.CloudPluginCatalog(); catalog != nil {
		t.Fatalf("cancelled prewarm published %#v", catalog)
	}
	if got := provider.count(); got != 1 {
		t.Fatalf("cloud plugin lookups = %d, want 1", got)
	}
}

// Rust #68000: shutdown cancels the lookup in flight and refuses later refreshes.
func TestCloudCatalogShutdownCancelsRefreshLikeRust(t *testing.T) {
	provider := newPausedPluginCatalogProvider(1)
	router := newCloudCatalogTestRouter(t, provider)
	cfg := &config.Config{}

	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		router.refreshCloudPluginCatalogForStep(context.Background(), cfg, "thread-a", "turn-1")
	}()
	waitForPluginLookup(t, provider.started[0])

	router.cancelCloudCatalogRefreshes("thread-a")
	waitForCloudCatalogWork(t, refreshDone)
	select {
	case <-provider.canceled[0]:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not cancel the running lookup")
	}

	router.refreshCloudPluginCatalogForStep(context.Background(), cfg, "thread-a", "turn-2")
	if got := provider.count(); got != 1 {
		t.Fatalf("cloud plugin lookups after shutdown = %d, want 1", got)
	}
	if catalog := router.services.Plugins.CloudPluginCatalog(); catalog != nil {
		t.Fatalf("shut-down thread published %#v", catalog)
	}
}

// A prewarm with no budget stays a caller-deadline refresh.
func TestCloudCatalogPrewarmRequiresBudget(t *testing.T) {
	provider := &countingPluginCatalogProvider{}
	router := newCloudCatalogTestRouter(t, provider)
	router.prewarmCloudPluginCatalogWhileIdle(context.Background(), &config.Config{}, "thread-a", "turn-1", 0)
	if got := provider.count(); got != 0 {
		t.Fatalf("budgetless prewarm ran %d lookups", got)
	}
}
