package appserver

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"codex_go/session"
	"codex_go/state"
)

func guardianHandoffUser(t *testing.T, id string, order uint64, text string) session.Item {
	t.Helper()
	return inheritedMetadataItem(t, sessionItemMessage(id, "user", text), fmt.Sprintf(`{"user_input_order":%d}`, order))
}

func guardianHandoffCall(t *testing.T, name string, target string) session.Item {
	t.Helper()
	return session.Item{
		ID:   "call-" + target,
		Type: "function_call",
		Name: name,
		Data: map[string]any{"arguments": fmt.Sprintf(`{"task_name":%q}`, target)},
	}
}

func TestGuardianRootHandoffSelectionUsesWorkerWindowsLikeRust(t *testing.T) {
	items := []session.Item{
		guardianHandoffUser(t, "user-1", 1, "initial"),
		guardianHandoffCall(t, "collaboration.spawn_agent", "worker"),
		guardianHandoffUser(t, "user-2", 2, "other branch"),
		guardianHandoffCall(t, "collaboration.send_message", "other"),
	}
	candidates := []guardianRootCandidate{
		{message: guardianRootUserMessage("initial"), order: 1, hasOrder: true},
		{message: guardianRootAssistantMessage("first answer"), order: 1, hasOrder: true},
		{message: guardianRootUserMessage("other branch"), order: 2, hasOrder: true},
		{message: guardianRootAssistantMessage("second answer"), order: 2, hasOrder: true},
		{message: guardianRootAssistantMessage("third answer"), order: 2, hasOrder: true},
		{message: guardianRootAssistantMessage("latest answer"), order: 3, hasOrder: true},
		{message: guardianRootUserMessage("unordered legacy")},
	}
	selected := guardianRootHandoffSelection(items, candidates, "/root/worker/sub", "collaboration")
	var got []string
	for _, candidate := range selected {
		got = append(got, candidate.message.Text)
	}
	// Rust keeps every user restriction (including another branch) and places
	// unordered legacy evidence first, per #50026 and prepare_root_context.
	want := []string{"unordered legacy", "initial", "first answer", "other branch", "second answer", "third answer", "latest answer"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selected messages = %#v, want %#v", got, want)
	}
}

func TestGuardianRootHandoffSelectionAppliesDuringHeartbeatLikeRust(t *testing.T) {
	heartbeat := guardianHandoffUser(t, "heartbeat", 2, "<heartbeat>\n<instructions>run</instructions>\n</heartbeat>")
	items := []session.Item{
		guardianHandoffUser(t, "user-1", 1, "initial"),
		heartbeat,
		guardianHandoffCall(t, "collaboration.spawn_agent", "worker"),
	}
	selected := guardianRootHandoffSelection(items, []guardianRootCandidate{
		{message: guardianRootUserMessage("initial"), order: 1, hasOrder: true},
		{message: guardianRootUserMessage("<heartbeat>\n<instructions>run</instructions>\n</heartbeat>"), order: 2, hasOrder: true},
	}, "/root/worker", "collaboration")
	var got []string
	for _, candidate := range selected {
		got = append(got, candidate.message.Text)
	}
	if want := []string{"initial", "<heartbeat>\n<instructions>run</instructions>\n</heartbeat>"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("heartbeat selection = %#v, want %#v", got, want)
	}
}

func TestGuardianRootHandoffSelectionFallsBackWithoutUsableWindowLikeRust(t *testing.T) {
	items := []session.Item{guardianHandoffUser(t, "user-1", 1, "initial")}
	if selected := guardianRootHandoffSelection(items, []guardianRootCandidate{
		{message: guardianRootUserMessage("initial"), order: 1, hasOrder: true},
	}, "/root/worker", "collaboration"); selected != nil {
		t.Fatalf("context without a handoff call selected messages: %#v", selected)
	}
}

func TestGuardianRootHandoffSelectionReadsRecordedNestedCallsLikeRust(t *testing.T) {
	items := []session.Item{
		guardianHandoffUser(t, "user-1", 1, "initial"),
		{
			ID:   "code-mode",
			Type: "message",
			Role: "assistant",
			Data: map[string]any{"executed_tool_calls": []any{map[string]any{
				"name":      "followup_task",
				"arguments": `{"target":"worker"}`,
			}}},
		},
	}
	selected := guardianRootHandoffSelection(items, []guardianRootCandidate{
		{message: guardianRootUserMessage("initial"), order: 1, hasOrder: true},
	}, "/root/worker", "collaboration")
	if len(selected) != 1 || selected[0].message.Text != "initial" {
		t.Fatalf("nested handoff selection = %#v", selected)
	}
}

func guardianRootUserMessage(text string) state.RootMessage {
	return state.RootMessage{Kind: state.RootMessageUser, Text: text}
}

func guardianRootAssistantMessage(text string) state.RootMessage {
	return state.RootMessage{Kind: state.RootMessageAssistant, Text: text}
}

func sessionItemMessage(id string, role string, text string) session.Item {
	return session.Item{ID: id, Type: "message", Role: role, Text: text, CreatedAt: time.Unix(1, 0).UTC()}
}

// Rust's handoff scan only reads calls in the collaboration namespace, the
// configured tool namespace, the default function namespace, or with no
// recorded namespace. A same-named tool from another namespace is not host
// handoff evidence (#65325).
func TestGuardianRootHandoffRespectsRecordedNamespacesLikeRust(t *testing.T) {
	newCall := func(name, namespace string) session.Item {
		item := guardianHandoffCall(t, name, "worker")
		item.Namespace = namespace
		return item
	}
	tests := []struct {
		name      string
		namespace string
		allowed   bool
	}{
		{name: "unrecorded namespace", namespace: "", allowed: true},
		{name: "collaboration", namespace: "collaboration", allowed: true},
		{name: "default function namespace", namespace: "functions", allowed: true},
		{name: "configured tool namespace", namespace: "agents", allowed: true},
		{name: "unrelated MCP server", namespace: "mcp__slack", allowed: false},
		{name: "other namespace", namespace: "other", allowed: false},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			items := []session.Item{
				guardianHandoffUser(t, "user-1", 1, "delegate this"),
				newCall("spawn_agent", testCase.namespace),
			}
			boundaries := guardianRootHandoffBoundaries(items, "/root/worker", "agents")
			if testCase.allowed && len(boundaries) != 1 {
				t.Fatalf("boundaries = %#v, want the recorded handoff", boundaries)
			}
			if !testCase.allowed && len(boundaries) != 0 {
				t.Fatalf("boundaries = %#v, want no handoff for namespace %q", boundaries, testCase.namespace)
			}
		})
	}
	// The namespace field can also arrive in the raw item payload.
	raw := guardianHandoffCall(t, "spawn_agent", "worker")
	raw.Data = map[string]any{"namespace": "mcp__slack", "arguments": `{"task_name":"worker"}`}
	if boundaries := guardianRootHandoffBoundaries([]session.Item{
		guardianHandoffUser(t, "user-1", 1, "delegate this"), raw,
	}, "/root/worker", "agents"); len(boundaries) != 0 {
		t.Fatalf("raw payload namespace boundaries = %#v, want none", boundaries)
	}
}
