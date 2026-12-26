package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/config"
)

// Rust #70545: catalog refreshes and step snapshot capture share one permit.
// A waiting refresh must not enter discovery until the snapshot holder releases
// the gate, and cancellation of the holder must let the next waiter acquire it
// immediately.
func TestCloudCatalogPermitSerializesRefreshAndSnapshotLikeRust(t *testing.T) {
	provider := newPausedPluginCatalogProvider(2)
	router := newCloudCatalogTestRouter(t, provider)
	cfg := &config.Config{}
	threadID := "thread-cloud-permit"
	state := router.cloudCatalogs.forThread(threadID)

	// Hold the permit as a step snapshot would while it captures catalogs.
	release, acquired := state.acquire(context.Background())
	if !acquired {
		t.Fatal("initial catalog permit was not acquired")
	}

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		router.refreshCloudPluginCatalogForStep(firstCtx, cfg, threadID, "turn-1")
	}()

	select {
	case <-provider.started[0]:
		t.Fatal("refresh entered discovery while the snapshot held the catalog permit")
	case <-time.After(50 * time.Millisecond):
	}

	// The first refresh now owns the gate; a second refresh must wait behind it.
	release()
	waitForPluginLookup(t, provider.started[0])
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		router.refreshCloudPluginCatalogForStep(context.Background(), cfg, threadID, "turn-2")
	}()

	select {
	case <-provider.started[1]:
		t.Fatal("second refresh entered discovery while the first still held the catalog permit")
	case <-time.After(50 * time.Millisecond):
	}

	// Cancelling the first discovery must release the gate to the waiting caller.
	cancelFirst()
	waitForCloudCatalogWork(t, firstDone)
	waitForPluginLookup(t, provider.started[1])
	close(provider.release[0])
	close(provider.release[1])
	waitForCloudCatalogWork(t, secondDone)

	if got := provider.count(); got != 2 {
		t.Fatalf("cloud plugin lookups = %d, want 2", got)
	}
	catalog := router.services.Plugins.CloudPluginCatalog()
	if catalog == nil || len(catalog.Entries) != 1 || catalog.Entries[0].DisplayName != "Cloud Notes" {
		t.Fatalf("published catalog = %#v, want the waiter's cloud plugins", catalog)
	}
}

// Rust #70545: cancelling a refresh while it waits for the catalog gate must
// release the waiter promptly without starting discovery.
func TestCloudCatalogRefreshWaitHonorsCancellationLikeRust(t *testing.T) {
	provider := newPausedPluginCatalogProvider(1)
	router := newCloudCatalogTestRouter(t, provider)
	cfg := &config.Config{}
	threadID := "thread-cloud-cancel-wait"
	state := router.cloudCatalogs.forThread(threadID)

	release, acquired := state.acquire(context.Background())
	if !acquired {
		t.Fatal("initial catalog permit was not acquired")
	}

	waitCtx, cancelWait := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		router.refreshCloudPluginCatalogForStep(waitCtx, cfg, threadID, "turn-1")
	}()

	select {
	case <-done:
		t.Fatal("refresh returned while the catalog permit was still held")
	case <-time.After(50 * time.Millisecond):
	}

	cancelWait()
	waitForCloudCatalogWork(t, done)
	if got := provider.count(); got != 0 {
		t.Fatalf("cancelled waiter started %d discovery lookups, want 0", got)
	}
	release()

	// The gate must still be usable after the cancelled wait.
	nextRelease, nextAcquired := state.acquire(context.Background())
	if !nextAcquired {
		t.Fatal("catalog permit became unavailable after a cancelled waiter")
	}
	nextRelease()
}

// Rust #70545: the cancelled discovery leaves the MCP startup retry check for
// the next permit holder.
func TestCloudCatalogWaitingCancellationLeavesStartupRetryForNextHolderLikeRust(t *testing.T) {
	provider := &countingPluginCatalogProvider{}
	router := newCloudCatalogTestRouter(t, provider)
	threadID := "thread-cloud-retry-wait"
	state := router.cloudCatalogs.forThread(threadID)

	release, acquired := state.acquire(context.Background())
	if !acquired {
		t.Fatal("initial catalog permit was not acquired")
	}

	waitCtx, cancelWait := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		router.refreshCloudPluginCatalogForStep(waitCtx, &config.Config{}, threadID, "turn-1")
	}()
	select {
	case <-done:
		t.Fatal("refresh returned while the catalog permit was still held")
	case <-time.After(50 * time.Millisecond):
	}

	cancelWait()
	waitForCloudCatalogWork(t, done)
	if !state.takeMCPStartupRetry() {
		t.Fatal("cancelled waiter consumed the pending MCP startup retry check")
	}
	release()
	if got := provider.count(); got != 0 {
		t.Fatalf("cancelled waiter started %d discovery lookups, want 0", got)
	}
}

// Rust #70545: shutdown stops a refresh waiting for the catalog permit instead
// of blocking until the current holder finishes.
func TestCloudCatalogShutdownStopsWaitingRefreshLikeRust(t *testing.T) {
	provider := &countingPluginCatalogProvider{}
	router := newCloudCatalogTestRouter(t, provider)
	threadID := "thread-cloud-shutdown-wait"
	state := router.cloudCatalogs.forThread(threadID)

	release, acquired := state.acquire(context.Background())
	if !acquired {
		t.Fatal("initial catalog permit was not acquired")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		router.refreshCloudPluginCatalogForStep(context.Background(), &config.Config{}, threadID, "turn-1")
	}()
	select {
	case <-done:
		t.Fatal("refresh returned while the catalog permit was still held")
	case <-time.After(50 * time.Millisecond):
	}

	router.cancelCloudCatalogRefreshes(threadID)
	waitForCloudCatalogWork(t, done)
	if got := provider.count(); got != 0 {
		t.Fatalf("shut-down waiter started %d discovery lookups, want 0", got)
	}
	release()
}
