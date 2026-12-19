package historynotes

import (
	"strings"
	"testing"

	"codex_go/codemode"
	"codex_go/tool"
)

// TestHistoryNotesCodeModeTypedResultsLikeRust covers Rust #69132: every
// history and notes tool exposed only through Code Mode under the harness
// contract advertises a promise that resolves to a typed object.
func TestHistoryNotesCodeModeTypedResultsLikeRust(t *testing.T) {
	harnessCodeMode := &Backend{HarnessModel: "step-model", CodeModeOnly: true}
	specs := historyNotesSpecsByKey(t, harnessCodeMode, nil, nil)
	if len(specs) != 9 {
		t.Fatalf("harness Code Mode specs = %d, want 9", len(specs))
	}
	for key, spec := range specs {
		if len(spec.OutputSchema) == 0 {
			t.Fatalf("%s has no Code Mode output schema: %#v", key, spec)
		}
		signature := codemode.RenderSignatureForSpec(spec)
		if !strings.Contains(signature, "Promise<{") {
			t.Fatalf("%s signature = %q, want a typed promise", key, signature)
		}
	}

	// The default contract and direct exposure keep the untyped shape.
	for _, tc := range []struct {
		name    string
		backend *Backend
	}{
		{name: "default contract in Code Mode", backend: &Backend{CodeModeOnly: true}},
		{name: "harness contract direct", backend: &Backend{HarnessModel: "step-model"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for key, spec := range historyNotesSpecsByKey(t, tc.backend, nil, nil) {
				if len(spec.OutputSchema) != 0 {
					t.Fatalf("%s unexpectedly advertises an output schema: %#v", key, spec.OutputSchema)
				}
			}
		})
	}

	// Each tool's schema describes the fields the hosted backend returns.
	paged := []struct {
		key      string
		itemKeys []string
	}{
		{key: "history.list_windows", itemKeys: nil},
		{key: "history.list_items", itemKeys: []string{"agent_name", "window_id", "item_id", "timestamp", "role", "tool_namespace", "tool_name", "truncated_content", "content_incomplete"}},
		{key: "history.search_contents", itemKeys: []string{"agent_name", "window_id", "item_id", "timestamp", "role", "tool_namespace", "tool_name", "matched_snippet", "content_incomplete"}},
		{key: "notes.list_files_by_prefix", itemKeys: []string{"path", "n_lines", "size_in_bytes"}},
		{key: "notes.search_contents", itemKeys: []string{"path", "matches", "line_truncated", "match_count", "next_cursor"}},
	}
	for _, tc := range paged {
		properties := historyNotesOutputProperties(t, specs[tc.key])
		for _, name := range []string{"results", "n_returned", "rows_omitted", "next_cursor"} {
			if _, ok := properties[name]; !ok {
				t.Fatalf("%s output schema misses %q: %#v", tc.key, name, properties)
			}
		}
		results, _ := properties["results"].(map[string]any)
		itemSchema, _ := results["items"].(map[string]any)
		itemProperties, _ := itemSchema["properties"].(map[string]any)
		for _, name := range tc.itemKeys {
			if _, ok := itemProperties[name]; !ok {
				t.Fatalf("%s result schema misses %q: %#v", tc.key, name, itemProperties)
			}
		}
	}

	readItem := historyNotesOutputProperties(t, specs["history.read_item"])
	for _, name := range []string{"timestamp", "role", "tool_namespace", "tool_name", "content", "n_chars", "next_offset_chars", "attachments"} {
		if _, ok := readItem[name]; !ok {
			t.Fatalf("history.read_item output schema misses %q: %#v", name, readItem)
		}
	}
	readFile := historyNotesOutputProperties(t, specs["notes.read_file"])
	for _, name := range []string{"text", "returned_lines", "next_offset_chars"} {
		if _, ok := readFile[name]; !ok {
			t.Fatalf("notes.read_file output schema misses %q: %#v", name, readFile)
		}
	}
	for _, key := range []string{"notes.append_to_file", "notes.write_file"} {
		properties := historyNotesOutputProperties(t, specs[key])
		for _, name := range []string{"path", "old_line_count", "new_line_count", "line_delta", "size_in_bytes"} {
			if _, ok := properties[name]; !ok {
				t.Fatalf("%s output schema misses %q: %#v", key, name, properties)
			}
		}
	}

	// list_windows results are (window ID, item count) pairs.
	results, _ := historyNotesOutputProperties(t, specs["history.list_windows"])["results"].(map[string]any)
	itemSchema, _ := results["items"].(map[string]any)
	if prefixes, _ := itemSchema["prefixItems"].([]any); len(prefixes) != 2 {
		t.Fatalf("history.list_windows result item = %#v, want a two-element tuple", itemSchema)
	}
}

func historyNotesOutputProperties(t *testing.T, spec tool.Spec) map[string]any {
	t.Helper()
	properties, ok := spec.OutputSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s output schema has no properties: %#v", spec.Name.Key(), spec.OutputSchema)
	}
	return properties
}
