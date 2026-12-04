package tool

import (
	"testing"
)

// TestRegistryAppliesDefaultCodeModeSchemaCompositionLikeRust pins Rust #65597:
// the rendering mode is a registry-wide default that every tool registered
// afterwards inherits.
func TestRegistryAppliesDefaultCodeModeSchemaCompositionLikeRust(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(schemaBudgetTestExecutor{spec: Spec{Name: PlainName("test-legacy-composition")}}); err != nil {
		t.Fatalf("Register(legacy) error = %v", err)
	}
	legacySpec, ok := registry.Spec(PlainName("test-legacy-composition"))
	if !ok || legacySpec.CodeModeSchemaComposition {
		t.Fatalf("legacy spec = %#v", legacySpec)
	}

	registry.SetDefaultCodeModeSchemaComposition(true)
	if err := registry.Register(schemaBudgetTestExecutor{spec: Spec{Name: PlainName("test-composed-composition")}}); err != nil {
		t.Fatalf("Register(composed) error = %v", err)
	}
	composedSpec, ok := registry.Spec(PlainName("test-composed-composition"))
	if !ok || !composedSpec.CodeModeSchemaComposition {
		t.Fatalf("composed spec = %#v", composedSpec)
	}
}
