package appserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/memories"
	"codex_go/session"
	"codex_go/turn"
)

// memoryInstructionInputItems returns every request content item classified as
// memories.instructions, with its text.
func memoryInstructionInputItems(t *testing.T, items []any) []string {
	t.Helper()
	out := []string{}
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok || item == nil {
			continue
		}
		if strings.TrimSpace(stringFromAny(item["role"])) != contextfrag.RoleDeveloper {
			continue
		}
		metadata, _ := item["internal_chat_message_metadata_passthrough"].(map[string]any)
		kinds := stringSliceFromAny(metadata["content_item_kinds"])
		if len(kinds) == 0 {
			continue
		}
		memoryPart := false
		for _, kind := range kinds {
			if strings.TrimSpace(kind) == contextfrag.MemoryReadInstructionsKind {
				memoryPart = true
				break
			}
		}
		if !memoryPart {
			continue
		}
		for _, kind := range kinds {
			if strings.TrimSpace(kind) != contextfrag.MemoryReadInstructionsKind {
				t.Fatalf("memory developer item kinds = %#v, want all memories.instructions", kinds)
			}
		}
		parts := inputItemContentParts(item["content"])
		if len(parts) != len(kinds) {
			t.Fatalf("memory developer item content/kinds mismatch: %d content items, %d kinds", len(parts), len(kinds))
		}
		for i, part := range parts {
			if strings.TrimSpace(stringFromAny(part["type"])) != "input_text" {
				t.Fatalf("memory developer content %d type = %q, want input_text", i, stringFromAny(part["type"]))
			}
			out = append(out, stringFromAny(part["text"]))
		}
	}
	return out
}

func inputItemContentParts(content any) []map[string]any {
	switch typed := content.(type) {
	case []map[string]any:
		return typed
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			if part, ok := entry.(map[string]any); ok {
				out = append(out, part)
			}
		}
		return out
	default:
		return nil
	}
}

func memoryTestConfigDir(t *testing.T, configTOML string, summaryVersion config.MemoryVersion, summary string) string {
	t.Helper()
	home := t.TempDir()
	codexHome := filepath.Join(home, "codex")
	root := memories.RootForVersion(codexHome, summaryVersion)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("MkdirAll memories: %v", err)
	}
	if summary != "" {
		if err := os.WriteFile(filepath.Join(root, memories.MemorySummaryFilename), []byte(summary), 0o600); err != nil {
			t.Fatalf("WriteFile summary: %v", err)
		}
	}
	if configTOML != "" {
		if err := os.MkdirAll(codexHome, 0o755); err != nil {
			t.Fatalf("MkdirAll codex home: %v", err)
		}
		if err := os.WriteFile(config.ConfigPath(codexHome), []byte(configTOML), 0o600); err != nil {
			t.Fatalf("WriteFile config: %v", err)
		}
	}
	return codexHome
}

// TestRuntimeRouterTurnStartEmitsMemoryToolDeveloperInstructionsLikeRust is
// the dynamic end-to-end verification for the memory-tool developer policy
// fragment: Rust's MemoriesExtension contributes the read_path.md developer
// section at thread context when the memories feature is enabled and
// memories.use_memories is true (ext/memories/src/extension.rs #70557). Go
// contributes it as typed developer content classified "memories.instructions"
// rather than appending it to the base instructions string.
func TestRuntimeRouterTurnStartEmitsMemoryToolDeveloperInstructionsLikeRust(t *testing.T) {
	codexHome := memoryTestConfigDir(t, "[features]\nmemories = true\n[memories]\nuse_memories = true\n",
		config.MemoryVersionV1, "v1\n\nproject conventions: use tabs\n")
	request := runMemoryToolInstructionsTurn(t, codexHome)

	if strings.Contains(request.instructions, "## Memory") {
		t.Fatalf("memory developer instructions leaked into base instructions:\n%s", request.instructions)
	}
	parts := memoryInstructionInputItems(t, request.inputItems)
	if len(parts) != 1 {
		t.Fatalf("memory instruction content items = %d, want 1:\n%#v", len(parts), request.inputItems)
	}
	joined := strings.Join(parts, "")
	if !strings.Contains(joined, "## Memory") {
		t.Fatalf("memory developer instructions missing from turn input:\n%s", joined)
	}
	if !strings.Contains(joined, "project conventions: use tabs") {
		t.Fatalf("memory_summary excerpt missing from memory instructions:\n%s", joined)
	}
	if !strings.Contains(joined, "========= MEMORY_SUMMARY BEGINS =========") ||
		!strings.Contains(joined, "========= MEMORY_SUMMARY ENDS =========") {
		t.Fatalf("memory summary delimiters missing from memory instructions:\n%s", joined)
	}
}

// TestRuntimeRouterTurnStartOmitsMemoryToolDeveloperInstructionsWhenGated
// pins the negative gates: the fragment must stay absent when the feature is
// disabled, when use_memories is false, or when no summary has been persisted
// (Rust build_memory_tool_developer_instructions returns None in all three
// cases).
func TestRuntimeRouterTurnStartOmitsMemoryToolDeveloperInstructionsWhenGated(t *testing.T) {
	cases := []struct {
		name         string
		configTOML   string
		writeSummary bool
		summary      string
	}{
		{name: "feature-disabled", configTOML: "", writeSummary: true, summary: "v1\nconventions: tabs\n"},
		{name: "use-memories-false", configTOML: "[features]\nmemories = true\n[memories]\nuse_memories = false\n", writeSummary: true, summary: "v1\nconventions: tabs\n"},
		{name: "summary-missing", configTOML: "[features]\nmemories = true\n[memories]\nuse_memories = true\n", writeSummary: false},
		{name: "summary-empty", configTOML: "[features]\nmemories = true\n[memories]\nuse_memories = true\n", writeSummary: true, summary: "   \n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			summary := ""
			if tc.writeSummary {
				summary = tc.summary
			}
			codexHome := memoryTestConfigDir(t, tc.configTOML, config.MemoryVersionV1, summary)
			request := runMemoryToolInstructionsTurn(t, codexHome)
			if strings.Contains(request.instructions, "## Memory") {
				t.Fatalf("memory developer instructions unexpectedly present in instructions when %s", tc.name)
			}
			if parts := memoryInstructionInputItems(t, request.inputItems); len(parts) != 0 {
				t.Fatalf("memory developer instructions unexpectedly present in input when %s: %#v", tc.name, parts)
			}
		})
	}
}

// TestRuntimeRouterTurnStartV2MemoryFragmentsAreChunkedUTF8SafeLikeRust mirrors
// Rust #70557: V2 splits the complete rendered instructions into UTF-8-safe
// fragments of at most 8,900 bytes, each item classified memories.instructions,
// and joining them restores the full summary.
func TestRuntimeRouterTurnStartV2MemoryFragmentsAreChunkedUTF8SafeLikeRust(t *testing.T) {
	summary := strings.Repeat("📚", 2_200)
	codexHome := memoryTestConfigDir(t, "[features]\nmemories = true\n[memories]\nversion = \"v2\"\nuse_memories = true\n",
		config.MemoryVersionV2, summary)
	request := runMemoryToolInstructionsTurn(t, codexHome)

	parts := memoryInstructionInputItems(t, request.inputItems)
	if len(parts) <= 1 {
		t.Fatalf("V2 memory fragments = %d, want > 1", len(parts))
	}
	var rendered strings.Builder
	for i, part := range parts {
		if len(part) > memories.MemoryContextFragmentChunkBytes {
			t.Fatalf("fragment %d size = %d bytes, want <= %d", i, len(part), memories.MemoryContextFragmentChunkBytes)
		}
		rendered.WriteString(part)
	}
	want := memories.BuildMemoryToolDeveloperInstructionsForVersion(codexHome, config.MemoryVersionV2)
	if rendered.String() != want {
		t.Fatalf("joined V2 fragments differ from complete instructions: got %d bytes, want %d", rendered.Len(), len(want))
	}
	if !strings.Contains(rendered.String(), summary) {
		t.Fatal("joined V2 memory fragments lost the complete emoji summary")
	}
}

// TestRuntimeRouterMemoryInstructionsReplayOncePerWindowLikeRust verifies the
// memory developer content is emitted on the first turn and replayed from
// history on later turns without being re-contributed.
func TestRuntimeRouterMemoryInstructionsReplayOncePerWindowLikeRust(t *testing.T) {
	codexHome := memoryTestConfigDir(t, "[features]\nmemories = true\n[memories]\nuse_memories = true\n",
		config.MemoryVersionV1, "v1\n\nreplayed once\n")
	store := session.NewStore(t.TempDir())
	sink := NewNotificationBuffer()
	agent := newRecordingRuntimeAgent("ok")
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(codexHome),
	})
	router.SetNotificationSink(sink)

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID

	startTurn := func(id int64, prompt string) modelAgentRequestSnapshot {
		t.Helper()
		start := router.Handle(requestWithParams(t, IntID(id), MethodTurnStart, turn.TurnStartParams{ThreadID: threadID, Prompt: prompt}))
		if start.Error != nil {
			t.Fatalf("turn start error: %+v", start.Error)
		}
		request := waitForRuntimeAgentRequest(t, agent)
		waitForTurnCompletedStatus(t, sink, start.Result.(*turn.TurnStartResponse).Turn.ID, TurnStatusCompleted)
		return modelAgentRequestSnapshot{instructions: request.Instructions, inputItems: request.InputItems}
	}

	first := startTurn(2, "first")
	if parts := memoryInstructionInputItems(t, first.inputItems); len(parts) != 1 {
		t.Fatalf("first turn memory fragments = %d, want 1", len(parts))
	}
	second := startTurn(3, "second")
	if parts := memoryInstructionInputItems(t, second.inputItems); len(parts) != 1 {
		t.Fatalf("second turn memory fragments = %d, want 1 (no duplicate):\n%#v", len(parts), second.inputItems)
	}
	if strings.Count(inputItemText(second.inputItems), "replayed once") != 1 {
		t.Fatalf("second turn replayed the summary more than once:\n%s", inputItemText(second.inputItems))
	}
}

type modelAgentRequestSnapshot struct {
	instructions string
	inputItems   []any
}

// runMemoryToolInstructionsTurn starts a paginated thread and one turn with a
// recording agent under the given codex home and returns the captured request.
func runMemoryToolInstructionsTurn(t *testing.T, codexHome string) modelAgentRequestSnapshot {
	t.Helper()
	store := session.NewStore(t.TempDir())
	sink := NewNotificationBuffer()
	agent := newRecordingRuntimeAgent("ok")
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		Config:       config.NewConfigService(codexHome),
	})
	router.SetNotificationSink(sink)

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	request := waitForRuntimeAgentRequest(t, agent)
	waitForTurnCompletedStatus(t, sink, turnStart.Result.(*turn.TurnStartResponse).Turn.ID, TurnStatusCompleted)
	return modelAgentRequestSnapshot{instructions: request.Instructions, inputItems: request.InputItems}
}
