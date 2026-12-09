package context

import (
	"strings"
	"testing"

	"codex_go/eventmap"
)

// Rust #66636 `remove_first_item_handles_local_shell_pair`: trimming drops the
// counterpart of the removed item through shared output-kind keys, so the pair
// survives in neither order and a function call wins over a local shell call
// that shares its ID.
func TestRemoveFirstItemPairsEveryToolKindLikeRust(t *testing.T) {
	call := func(action, id string) HistoryItem {
		return HistoryItem{Kind: eventmap.ResponseOther, ID: id, WebSearchAction: action}
	}
	var user = HistoryItem{Kind: eventmap.ResponseMessage, Role: "user", ID: "u1"}
	for _, test := range []struct {
		name  string
		items []HistoryItem
		// want keeps the surviving `action:id` pairs, so a function call and a
		// local shell call sharing an ID cannot stand in for each other.
		want []string
	}{
		{
			name:  "local shell call before its output",
			items: []HistoryItem{call("local_shell_call", "call-1"), call("function_call_output", "call-1"), user},
			want:  []string{"message:u1"},
		},
		{
			name:  "local shell output before its call",
			items: []HistoryItem{call("function_call_output", "call-1"), call("local_shell_call", "call-1"), user},
			want:  []string{"message:u1"},
		},
		{
			name:  "function call outranks a local shell call with the same id",
			items: []HistoryItem{call("function_call_output", "call-3"), call("local_shell_call", "call-3"), call("function_call", "call-3")},
			want:  []string{"local_shell_call:call-3"},
		},
		{
			name:  "custom tool pair",
			items: []HistoryItem{call("custom_tool_call", "patch-1"), call("custom_tool_call_output", "patch-1"), user},
			want:  []string{"message:u1"},
		},
		{
			name:  "custom tool output before its call",
			items: []HistoryItem{call("custom_tool_call_output", "patch-1"), call("custom_tool_call", "patch-1"), user},
			want:  []string{"message:u1"},
		},
		{
			name:  "tool search pair",
			items: []HistoryItem{call("tool_search_call", "lookup-1"), call("tool_search_output", "lookup-1"), user},
			want:  []string{"message:u1"},
		},
		{
			name:  "tool search output before its call",
			items: []HistoryItem{call("tool_search_output", "lookup-1"), call("tool_search_call", "lookup-1"), user},
			want:  []string{"message:u1"},
		},
		{
			name:  "ids are scoped to their output kind",
			items: []HistoryItem{call("function_call_output", "shared"), call("custom_tool_call", "shared"), user},
			want:  []string{"custom_tool_call:shared", "message:u1"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := NewHistoryManager()
			manager.RecordItems(test.items...)
			manager.RemoveFirstItem()
			got := manager.RawItems()
			gotPairs := make([]string, 0, len(got))
			for _, item := range got {
				action := item.WebSearchAction
				if item.Kind == eventmap.ResponseMessage {
					action = "message"
				}
				gotPairs = append(gotPairs, action+":"+item.ID)
			}
			if len(gotPairs) != len(test.want) || strings.Join(gotPairs, ",") != strings.Join(test.want, ",") {
				t.Fatalf("remaining items = %#v, want %#v", gotPairs, test.want)
			}
		})
	}
}
