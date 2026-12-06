package app

import (
	"encoding/json"
	"testing"
)

// Rust #65216: `tui.max_conversation_width` is an Option<u16> that the TUI
// resolves once per settings load and re-resolves on a reload.
func TestMaxConversationWidthFromValuesLikeRust(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]any
		want   int
	}{
		{name: "absent uses the available width", values: map[string]any{}, want: 0},
		{name: "empty tui table", values: map[string]any{"tui": map[string]any{}}, want: 0},
		{name: "configured columns", values: map[string]any{"tui": map[string]any{"max_conversation_width": int64(80)}}, want: 80},
		{name: "decoded int", values: map[string]any{"tui": map[string]any{"max_conversation_width": 80}}, want: 80},
		{name: "json number", values: map[string]any{"tui": map[string]any{"max_conversation_width": json.Number("120")}}, want: 120},
		{name: "minimum", values: map[string]any{"tui": map[string]any{"max_conversation_width": int64(20)}}, want: 20},
		{name: "u16 maximum", values: map[string]any{"tui": map[string]any{"max_conversation_width": int64(65535)}}, want: 65535},
		// Rust rejects these at load; a record that still carries one must not
		// narrow the conversation below the documented minimum.
		{name: "below minimum", values: map[string]any{"tui": map[string]any{"max_conversation_width": int64(19)}}, want: 0},
		{name: "above u16", values: map[string]any{"tui": map[string]any{"max_conversation_width": int64(70000)}}, want: 0},
		{name: "wrong type", values: map[string]any{"tui": map[string]any{"max_conversation_width": "80"}}, want: 0},
		{name: "tui is not a table", values: map[string]any{"tui": 5}, want: 0},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := maxConversationWidthFromValues(testCase.values); got != testCase.want {
				t.Fatalf("maxConversationWidthFromValues() = %d, want %d", got, testCase.want)
			}
		})
	}
}
