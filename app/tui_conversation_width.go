package app

import (
	"encoding/json"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
)

// interactiveMaxConversationWidth resolves `tui.max_conversation_width` (Rust
// #65216): the widest the transcript and prompt box may paint. Zero means unset,
// so the conversation uses the available terminal width.
func interactiveMaxConversationWidth(root *cli.RootOptions) int {
	values := map[string]any{}
	if loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root)); err == nil && loaded != nil {
		values = loaded.Values
	}
	return maxConversationWidthFromValues(values)
}

// maxConversationWidthFromValues reads the cap out of the effective config.
// Rust's deserializer rejects anything below 20 columns, so a value outside
// that documented range is treated as unset instead of narrowing the
// conversation below the minimum it would have accepted.
func maxConversationWidthFromValues(values map[string]any) int {
	tuiTable, _ := values["tui"].(map[string]any)
	if tuiTable == nil {
		return 0
	}
	width := 0
	switch value := tuiTable["max_conversation_width"].(type) {
	case int:
		width = value
	case int64:
		width = int(value)
	case float64:
		width = int(value)
	case json.Number:
		parsed, err := value.Int64()
		if err != nil {
			return 0
		}
		width = int(parsed)
	default:
		return 0
	}
	if width < 20 || width > 65535 {
		return 0
	}
	return width
}
