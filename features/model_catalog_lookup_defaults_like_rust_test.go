package features

import "testing"

// TestModelCatalogLookupFeaturesDefaultOnLikeRust pins Rust #66478: the
// on-demand catalog lookup, the in-context catalog, and the catalog hiding flag
// are stable and enabled by default.
func TestModelCatalogLookupFeaturesDefaultOnLikeRust(t *testing.T) {
	for _, key := range []string{"model_catalog_in_context", "model_catalog_lookup", "hide_model_catalog_in_context"} {
		if !Known(key) {
			t.Fatalf("feature %q is not registered", key)
		}
		if stage := StageFor(key); stage != StageStable {
			t.Fatalf("feature %q stage = %q, want %q", key, stage, StageStable)
		}
		if !Enabled(nil, key) {
			t.Fatalf("feature %q must be enabled by default", key)
		}
		if !Enabled(map[string]bool{}, key) {
			t.Fatalf("feature %q must stay enabled when other keys are configured", key)
		}
		if Enabled(map[string]bool{key: false}, key) {
			t.Fatalf("feature %q must still honor an explicit false", key)
		}
	}
}
