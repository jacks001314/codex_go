package turn

import (
	"strings"
	"testing"

	"codex_go/codemode"
)

// TestDynamicToolNumericBoundsReachCodeModeSignatureLikeRust verifies the
// dynamic-tool normalization path retains bounds as Code Mode hints and the
// rendered input signature exposes them (Rust #68753).
func TestDynamicToolNumericBoundsReachCodeModeSignatureLikeRust(t *testing.T) {
	_, spec, err := newDynamicToolExecutor(&DynamicToolRegistryOptions{}, nil, &DynamicToolFunctionSpec{
		Name:        "search",
		Description: "Search values.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			},
		},
	})
	if err != nil {
		t.Fatalf("newDynamicToolExecutor() error = %v", err)
	}
	if len(spec.CodeModeSchemaHints) != 1 {
		t.Fatalf("CodeModeSchemaHints = %#v", spec.CodeModeSchemaHints)
	}
	signature := codemode.RenderSignatureForSpec(spec)
	if !strings.Contains(signature, "limit?: number /* minimum: 1, maximum: 100 */;") {
		t.Fatalf("dynamic tool signature is missing bounds: %s", signature)
	}
}
