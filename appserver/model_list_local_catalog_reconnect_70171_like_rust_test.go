package appserver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
)

// Mirrors Rust #70171 "Refresh the local model catalog when app-server clients
// reconnect": a long-running daemon must not keep serving a stale model/list
// after the file named by model_catalog_json changes. Connection initialize
// invalidates the cached catalog when a local catalog is configured, so the
// next model/list reloads the edited file without a daemon restart.
func TestModelListReloadsLocalCatalogOnReconnectLikeRust(t *testing.T) {
	home := t.TempDir()
	catalogPath := filepath.Join(home, "catalog.json")
	writeCatalog := func(slugs ...string) {
		t.Helper()
		entries := make([]string, 0, len(slugs))
		for i, slug := range slugs {
			entries = append(entries, fmt.Sprintf(`{"slug":%q,"display_name":%q,"priority":%d,"visibility":"list","supported_in_api":true}`, slug, slug, i))
		}
		body := `{"models":[` + strings.Join(entries, ",") + `]}`
		if err := os.WriteFile(catalogPath, []byte(body), 0o600); err != nil {
			t.Fatalf("write catalog: %v", err)
		}
	}
	writeCatalog("first", "second")
	configBody := "model_provider = \"custom\"\n" +
		"model_catalog_json = \"" + strings.ReplaceAll(catalogPath, `\`, `\\`) + "\"\n" +
		"[model_providers.custom]\nname = \"Custom\"\nbase_url = \"https://example.com/v1\"\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-test"}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}

	store := session.NewStore(home)
	router := NewDefaultRuntimeRouterWithOptions(store, home, &RuntimeRouterOptions{})
	t.Cleanup(func() { _ = router.Close() })

	list := func(connection string) []string {
		t.Helper()
		init := requestWithParams(t, IntID(1), MethodInitialize, InitializeParams{ClientInfo: ClientInfo{Name: "catalog-test", Version: "1.0"}})
		init.ConnectionID = connection
		if response := router.Handle(init); response.Error != nil {
			t.Fatalf("initialize(%s) error: %+v", connection, response.Error)
		}
		response := router.Handle(requestWithParams(t, IntID(2), MethodModelList, model.ModelListParams{}))
		if response.Error != nil {
			t.Fatalf("model/list(%s) error: %+v", connection, response.Error)
		}
		listed := response.Result.(*model.ModelListResponse).Data
		out := make([]string, 0, len(listed))
		for _, row := range listed {
			out = append(out, row.Model)
		}
		return out
	}

	got := list("conn-1")
	if strings.Join(got, ",") != "first,second" {
		t.Fatalf("first model/list = %v, want first,second", got)
	}

	// Edit the local catalog; a reconnect must pick it up.
	writeCatalog("first", "second", "third")
	got = list("conn-2")
	if strings.Join(got, ",") != "first,second,third" {
		t.Fatalf("second model/list after reconnect = %v, want first,second,third", got)
	}
}
