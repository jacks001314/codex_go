package appserver

import (
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/model"
)

// scriptedModelListManager is a mutable ModelsManager that mimics a remote
// catalog: it exposes the model_list_updates stream (Rust #70606) and lets a
// test change the catalog the way a provider refresh or a shared-cache load
// would.
type scriptedModelListManager struct {
	mu             sync.Mutex
	models         []model.ModelInfo
	updates        chan bool
	updatesVersion uint64
	updated        bool
	initialized    bool
}

func newScriptedModelListManager(models []model.ModelInfo) *scriptedModelListManager {
	return &scriptedModelListManager{
		models:      cloneScriptedModels(models),
		updates:     make(chan bool, 1),
		initialized: true,
	}
}

func cloneScriptedModels(models []model.ModelInfo) []model.ModelInfo {
	out := make([]model.ModelInfo, len(models))
	copy(out, models)
	return out
}

func (m *scriptedModelListManager) signal() {
	m.mu.Lock()
	m.updated = true
	m.updatesVersion++
	channel := m.updates
	m.mu.Unlock()
	select {
	case channel <- true:
	default:
	}
}

// applyProviderResponse mirrors a successful provider refresh: new models
// replace the visible catalog and wake the list watchers.
func (m *scriptedModelListManager) applyProviderResponse(models []model.ModelInfo) {
	m.mu.Lock()
	m.models = cloneScriptedModels(models)
	m.mu.Unlock()
	m.signal()
}

// applyETagOnly mirrors an unchanged refresh: the server returned a new ETag
// but the picker choices did not move.
func (m *scriptedModelListManager) applyETagOnly() {
	m.signal()
}

func (m *scriptedModelListManager) NeedsInitialization() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.initialized
}

func (m *scriptedModelListManager) ListModels(model.RefreshStrategy) []model.ModelPreset {
	return model.BuildAvailableModels(m.RawModelCatalog(model.RefreshInMemory).Models)
}

func (m *scriptedModelListManager) RawModelCatalog(model.RefreshStrategy) model.ModelsResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	return model.ModelsResponse{Models: cloneScriptedModels(m.models)}
}

func (m *scriptedModelListManager) ModelCatalogWithOrigins(model.RefreshStrategy) []model.CatalogModel {
	models := m.RawModelCatalog(model.RefreshInMemory).Models
	out := make([]model.CatalogModel, 0, len(models))
	for _, info := range models {
		out = append(out, model.CatalogModel{Model: info, Origin: model.ModelOriginProvider})
	}
	return out
}

func (m *scriptedModelListManager) GetRemoteModels() []model.ModelInfo {
	return m.RawModelCatalog(model.RefreshInMemory).Models
}

func (m *scriptedModelListManager) GetDefaultModel(string, bool, model.RefreshStrategy) string {
	models := m.RawModelCatalog(model.RefreshInMemory).Models
	if len(models) == 0 {
		return ""
	}
	best := models[0]
	for _, info := range models[1:] {
		if info.Priority < best.Priority {
			best = info
		}
	}
	return best.Slug
}

func (m *scriptedModelListManager) GetModelInfo(slug string, config *model.ModelsManagerConfig) model.ModelInfo {
	return m.GetCatalogModel(slug, config).Model
}

func (m *scriptedModelListManager) GetCatalogModel(slug string, config *model.ModelsManagerConfig) model.CatalogModel {
	return model.ConstructCatalogModelFromCandidates(slug, m.RawModelCatalog(model.RefreshInMemory).Models, model.ModelOriginProvider, config)
}

func (m *scriptedModelListManager) RefreshIfNewETag(model.ModelsETagHint) {}
func (m *scriptedModelListManager) RefreshAfterAuthChange()               {}
func (m *scriptedModelListManager) CatalogIdentity() string               { return "identity-1" }
func (m *scriptedModelListManager) ModelListUpdates() <-chan bool         { return m.updates }
func (m *scriptedModelListManager) ModelListUpdatesVersion() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updatesVersion
}
func (m *scriptedModelListManager) ModelListUpdated() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updated
}

func gatewayTestModelInfo(slug string, efforts ...string) model.ModelInfo {
	levels := make([]string, 0, len(efforts))
	levels = append(levels, efforts...)
	return model.ModelInfo{
		Slug:                     slug,
		DisplayName:              slug,
		Description:              slug,
		Visibility:               model.VisibilityList,
		SupportedInAPI:           true,
		Priority:                 0,
		DefaultReasoningLevel:    efforts[0],
		SupportedReasoningLevels: levels,
	}
}

func newModelListWatchTestRouter(t *testing.T, home string, manager model.ModelsManager) (*RuntimeRouter, *NotificationBuffer) {
	t.Helper()
	router := NewRuntimeRouter(RuntimeServices{
		Config: config.NewConfigService(home),
		Models: model.NewModelService(manager),
	})
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)
	t.Cleanup(func() { _ = router.Close() })
	return router, sink
}

func modelListChangedProviders(sink *NotificationBuffer) []string {
	var providers []string
	for _, notification := range sink.List() {
		if notification.Method != NotificationModelListChanged {
			continue
		}
		if changed, ok := notification.Params.(*ModelListChangedNotification); ok && changed != nil {
			providers = append(providers, changed.ModelProvider)
		}
	}
	return providers
}

func waitForModelListChanged(t *testing.T, sink *NotificationBuffer, want int) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if providers := modelListChangedProviders(sink); len(providers) >= want {
			return providers
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d model/list/changed notifications, got %v", want, modelListChangedProviders(sink))
	return nil
}

// assertNoNewModelListChanged waits briefly and checks that no
// model/list/changed arrived since baseline.
func assertNoNewModelListChanged(t *testing.T, sink *NotificationBuffer, baseline int) {
	t.Helper()
	time.Sleep(150 * time.Millisecond)
	if providers := modelListChangedProviders(sink); len(providers) != baseline {
		t.Fatalf("unexpected model/list/changed notifications = %v", providers)
	}
}

func assertNoModelListChanged(t *testing.T, sink *NotificationBuffer) {
	t.Helper()
	time.Sleep(120 * time.Millisecond)
	if providers := modelListChangedProviders(sink); len(providers) != 0 {
		t.Fatalf("unexpected model/list/changed notifications = %v", providers)
	}
}

// Mirrors Rust #70618: the first default-provider model/list only starts the
// watcher; a later provider refresh that changes the picker rows (for example
// a newly revealed reasoning cap) broadcasts model/list/changed with the
// default provider id.
func TestModelListChangedNotifiesWhenModelsChangeLikeRust(t *testing.T) {
	home := t.TempDir()
	initial := gatewayTestModelInfo("gateway-coder", "low", "medium", "high")
	manager := newScriptedModelListManager([]model.ModelInfo{initial})
	router, sink := newModelListWatchTestRouter(t, home, manager)

	response := router.Handle(requestWithParams(t, IntID(1), MethodModelList, model.ModelListParams{}))
	if response.Error != nil {
		t.Fatalf("model/list error = %+v", response.Error)
	}
	assertNoModelListChanged(t, sink)

	// Inference reveals a reasoning cap: the picker choices changed.
	updated := gatewayTestModelInfo("gateway-coder", "low", "medium")
	manager.applyProviderResponse([]model.ModelInfo{updated})
	waitForModelListChanged(t, sink, 1)
	time.Sleep(150 * time.Millisecond)
	providers := modelListChangedProviders(sink)
	if len(providers) != 1 || providers[0] != model.OpenAIProviderID {
		t.Fatalf("model/list/changed providers = %v, want exactly [%s]", providers, model.OpenAIProviderID)
	}

	// Refreshing again with the same list (even a fresh ETag) is silent.
	before := len(modelListChangedProviders(sink))
	manager.applyETagOnly()
	assertNoNewModelListChanged(t, sink, before)
}

// Mirrors Rust #70618: a refresh that only changes non-picker metadata (or the
// ETag) must not wake clients.
func TestModelListChangedSkipsETagOnlyChangesLikeRust(t *testing.T) {
	home := t.TempDir()
	initial := gatewayTestModelInfo("gateway-coder", "low", "medium", "high")
	manager := newScriptedModelListManager([]model.ModelInfo{initial})
	router, sink := newModelListWatchTestRouter(t, home, manager)

	if response := router.Handle(requestWithParams(t, IntID(1), MethodModelList, model.ModelListParams{})); response.Error != nil {
		t.Fatalf("model/list error = %+v", response.Error)
	}
	assertNoModelListChanged(t, sink)

	// Same picker rows, new ETag: no notification.
	manager.applyETagOnly()
	assertNoModelListChanged(t, sink)

	// A visible list change still notifies afterwards.
	manager.applyProviderResponse([]model.ModelInfo{initial, gatewayTestModelInfo("gateway-extra", "medium")})
	providers := waitForModelListChanged(t, sink, 1)
	if len(providers) != 1 {
		t.Fatalf("model/list/changed providers = %v, want one notification", providers)
	}
}

// Mirrors Rust #70618: hidden models are part of the watched list even when the
// client asked for a page that excludes them.
func TestModelListChangedWatchesHiddenModelsAndAllPagesLikeRust(t *testing.T) {
	home := t.TempDir()
	visible := gatewayTestModelInfo("gateway-coder", "medium")
	hidden := gatewayTestModelInfo("gateway-hidden", "medium")
	hidden.Visibility = model.VisibilityHide
	manager := newScriptedModelListManager([]model.ModelInfo{visible, hidden})
	router, sink := newModelListWatchTestRouter(t, home, manager)

	limit := uint32(1)
	includeHidden := false
	response := router.Handle(requestWithParams(t, IntID(1), MethodModelList, model.ModelListParams{
		Limit:         &limit,
		IncludeHidden: &includeHidden,
	}))
	if response.Error != nil {
		t.Fatalf("model/list error = %+v", response.Error)
	}
	if listed := response.Result.(*model.ModelListResponse); len(listed.Data) != 1 || listed.Data[0].ID != "gateway-coder" {
		t.Fatalf("first page = %+v, want only the visible gateway-coder row", listed.Data)
	}
	assertNoModelListChanged(t, sink)

	// The hidden model changed, which is invisible on this page but part of
	// the watched complete list.
	hidden.Description = "gateway-hidden-updated"
	manager.applyProviderResponse([]model.ModelInfo{visible, hidden})
	waitForModelListChanged(t, sink, 1)
}

// Mirrors Rust #70618: a named read for a different provider uses a temporary
// catalog and never starts or feeds the default watcher.
func TestModelListChangedIgnoresOtherProviderReadsLikeRust(t *testing.T) {
	home := t.TempDir()
	configBody := "model_provider = \"gateway\"\n" +
		"[model_providers.gateway]\nname = \"Gateway\"\nbase_url = \"https://example.com/v1\"\n"
	configBody += "[model_providers.other]\nname = \"Other\"\nbase_url = \"https://other.example.com/v1\"\n"
	if err := writeTestConfig(home, configBody); err != nil {
		t.Fatalf("write config: %v", err)
	}
	manager := newScriptedModelListManager([]model.ModelInfo{gatewayTestModelInfo("gateway-coder", "medium")})
	router, sink := newModelListWatchTestRouter(t, home, manager)

	other := "other"
	response := router.Handle(requestWithParams(t, IntID(1), MethodModelList, model.ModelListParams{
		ModelProvider: other,
	}))
	if response.Error != nil {
		t.Fatalf("model/list(other) error = %+v", response.Error)
	}
	// No default-provider read happened, so no watcher is running.
	if router.modelListWatch != nil {
		t.Fatal("a named read for another provider must not start the default watcher")
	}
	manager.applyProviderResponse([]model.ModelInfo{gatewayTestModelInfo("gateway-coder", "low")})
	assertNoModelListChanged(t, sink)
}

// Mirrors Rust #70618: a named read of the active default provider shares the
// default catalog and starts the same watcher.
func TestModelListChangedNamedDefaultProviderStartsWatchLikeRust(t *testing.T) {
	home := t.TempDir()
	configBody := "model_provider = \"gateway\"\n" +
		"[model_providers.gateway]\nname = \"Gateway\"\nbase_url = \"https://example.com/v1\"\n"
	if err := writeTestConfig(home, configBody); err != nil {
		t.Fatalf("write config: %v", err)
	}
	manager := newScriptedModelListManager([]model.ModelInfo{gatewayTestModelInfo("gateway-coder", "medium")})
	router, sink := newModelListWatchTestRouter(t, home, manager)

	response := router.Handle(requestWithParams(t, IntID(1), MethodModelList, model.ModelListParams{
		ModelProvider: "gateway",
	}))
	if response.Error != nil {
		t.Fatalf("model/list(gateway) error = %+v", response.Error)
	}
	assertNoModelListChanged(t, sink)

	manager.applyProviderResponse([]model.ModelInfo{gatewayTestModelInfo("gateway-coder", "low", "high")})
	providers := waitForModelListChanged(t, sink, 1)
	if len(providers) != 1 || providers[0] != "gateway" {
		t.Fatalf("model/list/changed providers = %v, want [gateway]", providers)
	}
}

func writeTestConfig(home string, body string) error {
	return os.WriteFile(config.ConfigPath(home), []byte(body), 0o600)
}

// TestRuntimeRouterModelListChangedProtocolShape pins the wire shape Rust #70606
// defines for the notification payload.
func TestRuntimeRouterModelListChangedProtocolShape(t *testing.T) {
	notification := NewNotification(NotificationModelListChanged, &ModelListChangedNotification{ModelProvider: "openai"})
	if notification.Method != "model/list/changed" {
		t.Fatalf("notification method = %q", notification.Method)
	}
	encoded, err := json.Marshal(notification)
	if err != nil {
		t.Fatalf("marshal notification: %v", err)
	}
	var envelope struct {
		Method      string         `json:"method"`
		Params      map[string]any `json:"params"`
		EmittedAtMs int64          `json:"emittedAtMs"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		t.Fatalf("unmarshal notification: %v", err)
	}
	if envelope.Method != "model/list/changed" || len(envelope.Params) != 1 || envelope.Params["modelProvider"] != "openai" {
		t.Fatalf("notification payload = %s", encoded)
	}
	if envelope.EmittedAtMs <= 0 {
		t.Fatalf("notification envelope emittedAtMs = %d, want a positive timestamp; JSON = %s", envelope.EmittedAtMs, encoded)
	}
}
