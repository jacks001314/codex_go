package appserver

import (
	"context"
	"encoding/json"
	"strings"

	"codex_go/model"
)

// modelListSnapshot is the comparable state a watcher last published: the
// default provider id and the complete model list (all pages, hidden models
// included). Rust #70618 `ModelListSnapshot`.
type modelListSnapshot struct {
	providerID string
	modelsJSON string
}

// modelListWatchHandle owns the single watcher Rust's ModelCatalog::list_watcher
// starts after the first successful model/list for the default provider.
type modelListWatchHandle struct {
	cancel        context.CancelFunc
	done          chan struct{}
	sourceChanged chan struct{}

	previous       modelListSnapshot
	updates        <-chan bool
	updatesVersion uint64
}

// ensureModelListWatch starts the default-provider model list watcher. Later
// model/list calls leave the running watcher alone, matching Rust #70618
// `watch_model_list` (a watcher outlives the reply that started it).
func (r *RuntimeRouter) ensureModelListWatch(service *model.ModelService) {
	if r == nil || service == nil {
		return
	}
	r.modelListWatchMu.Lock()
	defer r.modelListWatchMu.Unlock()
	if r.modelListWatch != nil {
		return
	}
	snapshot, _, ok := r.modelListSnapshotForService(service)
	if !ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	handle := &modelListWatchHandle{
		cancel:         cancel,
		done:           make(chan struct{}),
		sourceChanged:  make(chan struct{}, 1),
		previous:       snapshot,
		updates:        service.Manager().ModelListUpdates(),
		updatesVersion: modelsManagerListUpdatesVersion(service.Manager()),
	}
	r.modelListWatch = handle
	go handle.run(r, ctx)
}

// stopModelListWatch aborts the watcher at router shutdown. Rust drops the
// AbortOnDropHandle alongside the catalog state.
func (r *RuntimeRouter) stopModelListWatch() {
	if r == nil {
		return
	}
	r.modelListWatchMu.Lock()
	handle := r.modelListWatch
	r.modelListWatch = nil
	r.modelListWatchMu.Unlock()
	if handle == nil {
		return
	}
	handle.cancel()
	<-handle.done
}

// signalModelListWatchSourceChange wakes the watcher after the default
// provider, configuration or backing manager changed. Rust replaces the watch
// source when ModelCatalog reloads its config after an invalidation.
func (r *RuntimeRouter) signalModelListWatchSourceChange() {
	if r == nil {
		return
	}
	r.modelListWatchMu.Lock()
	handle := r.modelListWatch
	r.modelListWatchMu.Unlock()
	if handle == nil {
		return
	}
	select {
	case handle.sourceChanged <- struct{}{}:
	default:
	}
}

// modelListSnapshotForService reads the complete list used by model/list's
// default-provider response path: hidden models included, no pagination, and
// the same first-party catalog ordering as the picker (Rust #70618).
func (r *RuntimeRouter) modelListSnapshotForService(service *model.ModelService) (modelListSnapshot, string, bool) {
	providerID := r.defaultModelProviderID()
	if service == nil {
		service = r.requireModels()
	}
	includeHidden := true
	params := model.ModelListParams{
		IncludeHidden:   &includeHidden,
		RefreshStrategy: string(model.RefreshInMemory),
	}
	params.DisplayOrder = r.modelListCatalogDisplayOrder(service, "", &params)
	response, err := service.List(&params)
	if err != nil || response == nil {
		return modelListSnapshot{}, providerID, false
	}
	raw, err := json.Marshal(response.Data)
	if err != nil {
		return modelListSnapshot{}, providerID, false
	}
	return modelListSnapshot{providerID: providerID, modelsJSON: string(raw)}, providerID, true
}

// defaultModelProviderID mirrors Rust's `config.model_provider_id`: the
// configured provider used for unscoped model/list requests.
func (r *RuntimeRouter) defaultModelProviderID() string {
	providerID := strings.TrimSpace(r.runtimeThreadListDefaultModelProvider())
	if providerID == "" {
		return model.OpenAIProviderID
	}
	return providerID
}

func (h *modelListWatchHandle) run(r *RuntimeRouter, ctx context.Context) {
	defer close(h.done)
	for {
		// Check once before waiting in case the catalog changed while the
		// first model/list reply was being produced (Rust #70618).
		h.notifyIfChanged(r)
		updates := h.updates
		// Rust's watch channel wakes a waiter that missed a send while it was
		// busy; the monotonic counter closes that window explicitly.
		if version := modelsManagerListUpdatesVersion(r.requireModels().Manager()); version != h.updatesVersion {
			h.updatesVersion = version
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-h.sourceChanged:
			// Rust sends a replacement source from ModelCatalog::current when
			// the default provider or backing manager changed; the next
			// iteration reconciles any pending invalidation before reading state.
		case <-updates:
			// A provider response, cache load, denial or discovery opt-out
			// changed the list; recompute on the next iteration.
		}
	}
}

// notifyIfChanged mirrors Rust #70618 ModelListSource::notify_if_changed.
func (h *modelListWatchHandle) notifyIfChanged(r *RuntimeRouter) {
	service := r.requireModels()
	manager := service.Manager()
	// Rust #70618 ModelCatalog::current reloads the effective provider before
	// the snapshot when a config or account invalidation is still pending, so
	// a provider switch is reported by the same watcher.
	if r.modelCatalogRefreshPending() {
		r.refreshModelCatalogAfterAuthChange()
		service = r.requireModels()
		manager = service.Manager()
	}
	h.updates = manager.ModelListUpdates()
	h.updatesVersion = modelsManagerListUpdatesVersion(manager)
	current, providerID, ok := r.modelListSnapshotForService(service)
	if !ok {
		return
	}
	// A replacement manager can start with temporary bundled models. Wait for
	// its first result unless clients need to switch providers now.
	if providerID == h.previous.providerID && h.updates != nil && !modelsManagerListUpdated(manager) && manager.NeedsInitialization() {
		return
	}
	if current == h.previous {
		return
	}
	h.previous = current
	r.notify(NotificationModelListChanged, &ModelListChangedNotification{ModelProvider: providerID})
}

// modelsManagerListUpdated reports Rust `watch::Receiver::borrow()`: whether
// this manager has signalled any model list update since it was built.
func modelsManagerListUpdated(manager model.ModelsManager) bool {
	if reporter, ok := manager.(interface{ ModelListUpdated() bool }); ok {
		return reporter.ModelListUpdated()
	}
	return false
}

// modelsManagerListUpdatesVersion returns the manager's monotonic update
// counter so a watcher never misses a signal that arrived while it was busy.
func modelsManagerListUpdatesVersion(manager model.ModelsManager) uint64 {
	if reporter, ok := manager.(interface{ ModelListUpdatesVersion() uint64 }); ok {
		return reporter.ModelListUpdatesVersion()
	}
	return 0
}
