package tool

import (
	"context"
	"encoding/json"
	"testing"
)

// TestCodeModeCatalogFormatsShapeAllToolsLikeRust pins Rust #64939/#65564's
// ALL_TOOLS shapes end to end: the legacy format embeds the exec declaration in
// the description and exposes no signature, while the structured format leaves
// the description intact and carries the signature as its own field.
func TestCodeModeCatalogFormatsShapeAllToolsLikeRust(t *testing.T) {
	const declaration = "exec tool declaration:\n```ts\ndeclare const tools: { signup(args: { name: string; }): Promise<unknown>; };\n```"
	const signature = "signup(args: { name: string; }): Promise<unknown>;"

	for _, structured := range []bool{false, true} {
		registry := NewRegistry()
		if err := registry.Register(NewExecutorFunc(Spec{
			Name:        PlainName("signup"),
			Description: "Sign up.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
			},
		}, noopExecutor)); err != nil {
			t.Fatal(err)
		}
		runtime := NewCodeModeRuntime(nil, false)
		format := CodeModeToolCatalogLegacy
		if structured {
			format = CodeModeToolCatalogStructured
		}
		runtime.SetCodeModeToolCatalogFormat(format)
		runtime.SetCodeModeSignatureRenderer(func(Spec) string { return signature })
		runtime.SetCodeModeDescriptionAugmenter(func(spec Spec) string {
			return spec.Description + "\n\n" + declaration
		})
		executor, _ := runtime.Executors(registry)
		output, err := executor.Execute(context.Background(), &Invocation{
			CallID: "catalog-format",
			Payload: Payload{Kind: PayloadCustom, Input: `const entry = ALL_TOOLS.find(tool => tool.name === "signup");
text(JSON.stringify({description: entry.description, signature: String(entry.signature)}));`},
		})
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		var entry struct {
			Description string `json:"description"`
			Signature   string `json:"signature"`
		}
		if err := json.Unmarshal([]byte(codeModeBodyAfterHeader(t, output.Body, "Script completed")), &entry); err != nil {
			t.Fatalf("ALL_TOOLS entry = %v", err)
		}
		if structured {
			if entry.Description != "Sign up." {
				t.Fatalf("structured description = %q, want the untouched description", entry.Description)
			}
			if entry.Signature != signature {
				t.Fatalf("structured signature = %q, want %q", entry.Signature, signature)
			}
			continue
		}
		if want := "Sign up.\n\n" + declaration; entry.Description != want {
			t.Fatalf("legacy description = %q, want %q", entry.Description, want)
		}
		if entry.Signature != "undefined" {
			t.Fatalf("legacy signature = %q, want no signature", entry.Signature)
		}
	}
}
