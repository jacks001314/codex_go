package context

import "strings"

// MaxIntelligentUIGuidanceBytes mirrors Rust
// prompts/src/model_messages.rs::MAX_GUIDE_BYTES (Rust #69508): a catalog guide
// larger than this many UTF-8 bytes is rejected wholesale instead of truncated,
// because truncation can leave component instructions incomplete.
const MaxIntelligentUIGuidanceBytes = 32 * 1024

// ResolveIntelligentUIInstructions mirrors Rust
// ResolvedModelMessages::intelligent_ui_instructions (Rust #69508): a guide is
// returned only when present, not blank, and at most
// MaxIntelligentUIGuidanceBytes UTF-8 bytes. Missing, null, blank, and oversized
// guides are treated as absent.
func ResolveIntelligentUIInstructions(catalog *string) *string {
	if catalog == nil {
		return nil
	}
	text := *catalog
	if len(text) > MaxIntelligentUIGuidanceBytes || strings.TrimSpace(text) == "" {
		return nil
	}
	return &text
}
