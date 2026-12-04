package features

import "testing"

// TestCodeModeSchemaCompositionRegisteredLikeRust pins Rust #65597: preserving
// sibling constraints when Code Mode renders composed JSON Schemas is an
// under-development flag that keeps the legacy rendering by default.
func TestCodeModeSchemaCompositionRegisteredLikeRust(t *testing.T) {
	const key = "code_mode_schema_composition"
	if !Known(key) {
		t.Fatalf("%s should be known", key)
	}
	if got := StageFor(key); got != StageUnderDevelopment {
		t.Fatalf("StageFor(%s) = %q, want %q", key, got, StageUnderDevelopment)
	}
	if Defaults()[key] {
		t.Fatalf("%s default = true, want false", key)
	}
}
