package appserver

import (
	"encoding/json"
	"strings"
	"time"

	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/eventmap"
	"codex_go/features"
	"codex_go/memories"
	"codex_go/session"
)

// memoryInstructionsKind classifies the memory read-path developer fragments
// (Rust MemoryContextFragment::READ_INSTRUCTIONS_KIND).
const memoryInstructionsKind = contextfrag.MemoryReadInstructionsKind

// memoryToolDeveloperFragments mirrors Rust
// MemoriesExtension::contribute_thread_context (ext/memories/src/extension.rs
// #70557): when the memories feature is enabled and memories.use_memories is
// true, the complete memory read-path instructions are contributed as
// developer-policy fragments. V1 yields one fragment with no byte cap; V2
// yields UTF-8-safe fragments of at most 8,900 bytes. A disabled gate or a
// missing or blank summary yields no fragments.
func (r *RuntimeRouter) memoryToolDeveloperFragments(cfg *config.Config) []contextfrag.Fragment {
	if r == nil || !memoryToolContextActive(cfg) {
		return nil
	}
	codexHome := strings.TrimSpace(r.services.Config.CodexHome())
	if codexHome == "" {
		return nil
	}
	return memories.BuildMemoryToolDeveloperInstructionsFragmentsForVersion(codexHome, cfg.Memories().MemoryVersion())
}

// memoryToolContextActive is the Rust MemoriesExtensionConfig enabled gate:
// the memories feature and memories.use_memories must both be on.
func memoryToolContextActive(cfg *config.Config) bool {
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "memories") || !cfg.Memories().UseMemories {
		return false
	}
	return true
}

// memoryToolDeveloperInputItem renders the memory fragments as one developer
// message whose content items keep the memories.instructions classification,
// mirroring Rust's build_rendered_message(developer_sections) merge.
func (r *RuntimeRouter) memoryToolDeveloperInputItem(cfg *config.Config) any {
	fragments := r.memoryToolDeveloperFragments(cfg)
	if len(fragments) == 0 {
		return nil
	}
	return buildRenderedDeveloperMessage(fragments)
}

// buildRenderedDeveloperMessage merges rendered fragments of one role into a
// single developer message while keeping every content item and its positional
// kind (Rust context_manager::updates::build_rendered_message). Unlike
// session.MergeWorldStateUpdates, it never trims fragment text, so V2 memory
// chunks join back into the exact rendered instructions.
func buildRenderedDeveloperMessage(fragments []contextfrag.Fragment) any {
	content := make([]map[string]any, 0, len(fragments))
	kinds := make([]string, 0, len(fragments))
	role := contextfrag.RoleDeveloper
	for _, fragment := range fragments {
		rendered := contextfrag.Render(fragment)
		if rendered == nil {
			continue
		}
		if trimmed := strings.TrimSpace(rendered.Role); trimmed != "" {
			role = trimmed
		}
		items := rendered.ContentItems
		if len(items) == 0 && strings.TrimSpace(rendered.Content) != "" {
			items = []eventmap.ContentItem{{Kind: eventmap.ContentInputText, Text: rendered.Content}}
		}
		kind := strings.TrimSpace(rendered.ContentKind)
		if kind == "" {
			kind = contextfrag.UnknownContentKind
		}
		for _, item := range items {
			content = append(content, item.Wire())
			kinds = append(kinds, kind)
		}
	}
	if len(content) == 0 {
		return nil
	}
	message := map[string]any{
		"type":    "message",
		"role":    role,
		"content": content,
	}
	if len(kinds) > 0 {
		message["internal_chat_message_metadata_passthrough"] = map[string]any{
			"content_item_kinds": kinds,
		}
	}
	return message
}

// memoryToolDeveloperSessionItem records the rendered memory developer message
// as hidden thread context so later turns replay it from history exactly once
// per context window instead of contributing it again (Rust records initial
// context items into the window history).
func memoryToolDeveloperSessionItem(turnID string, input any, createdAt time.Time) (session.Item, bool) {
	raw, ok := input.(map[string]any)
	if !ok || strings.TrimSpace(stringFromAny(raw["type"])) != "message" {
		return session.Item{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return session.Item{}, false
	}
	text := textFromInputItemContent(raw["content"])
	return session.Item{
		ID:        "memory-instructions-" + safeIdentifier(turnID),
		Type:      "message",
		Role:      strings.TrimSpace(stringFromAny(raw["role"])),
		Text:      text,
		Content:   []session.ContentPart{{Type: "input_text", Text: text}},
		CreatedAt: createdAt,
		Data:      map[string]any{"kind": memoryInstructionsKind, "hiddenFromThread": true},
		Metadata:  appTurnMetadata(turnID, map[string]any{"kind": memoryInstructionsKind, "hiddenFromThread": true}),
		Raw:       encoded,
	}, true
}

// inputItemsContainMemoryInstructions reports whether request or history items
// already carry a memory read-instructions content item.
func inputItemsContainMemoryInstructions(items []any) bool {
	for _, item := range items {
		if inputItemHasContentKind(item, memoryInstructionsKind) {
			return true
		}
	}
	return false
}

// withoutMemoryInstructionItems drops memory read-instructions items from a
// carried context prefix; the caller already installed the replacement window's
// freshly rendered memory context.
func withoutMemoryInstructionItems(items []any) []any {
	if len(items) == 0 {
		return items
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		if inputItemHasContentKind(item, memoryInstructionsKind) {
			continue
		}
		out = append(out, item)
	}
	return out
}

// inputItemHasContentKind reports whether a recorded response item carries a
// positional content_item_kinds entry equal to want. Inputs to this check are
// already rebuilt model-visible wire messages (not persisted wrappers), so the
// classification lives directly on the message's metadata passthrough.
func inputItemHasContentKind(item any, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" || item == nil {
		return false
	}
	object, ok := item.(map[string]any)
	if !ok || object == nil {
		return false
	}
	metadata, _ := object["internal_chat_message_metadata_passthrough"].(map[string]any)
	for _, kind := range stringSliceFromAny(metadata["content_item_kinds"]) {
		if strings.TrimSpace(kind) == want {
			return true
		}
	}
	return false
}
