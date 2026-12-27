package appserver

import (
	"encoding/json"
	"strings"
	"testing"

	"codex_go/rollout"
	"codex_go/session"
	"codex_go/turn"
)

func TestRuntimeRouterStandaloneToolOutputPersistsModelAndDisplayLikeRust(t *testing.T) {
	router, agent, sink, store := newAdditionalContextTestRouter(t, "")
	defer router.Close()
	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:         t.TempDir(),
		HistoryMode: ThreadHistoryPaginated,
		Model:       "mock-model",
	}))
	if threadStart.Error != nil {
		t.Fatalf("thread start = %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID

	toolStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		ToolOutput: &turn.TurnToolOutput{
			Name:      "send_message_to_thread",
			Namespace: "codex_app",
			Output:    turn.ToolOutputText("<codex_delegation>\n  <source_thread_id>parent</source_thread_id>\n  <input>Inspect the build.</input>\n</codex_delegation>"),
			Kind:      "delegation",
			Retain:    true,
		},
	}))
	if toolStart.Error != nil {
		t.Fatalf("turn start = %+v", toolStart.Error)
	}
	turnID := toolStart.Result.(*turn.TurnStartResponse).Turn.ID
	request := waitForRuntimeAgentRequest(t, agent)
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)

	outputs := additionalContextToolOutputs(t, request.InputItems)
	if len(outputs) != 1 {
		t.Fatalf("model tool outputs = %#v, want one standalone output", outputs)
	}
	output := outputs[0]
	id, _ := output["id"].(string)
	if !strings.HasPrefix(id, "fco_") || len(id) != len("fco_")+36 {
		t.Fatalf("model output id = %q, want fco_<uuidv7>", id)
	}
	if uuidText := strings.TrimPrefix(id, "fco_"); uuidText[14] != '7' {
		t.Fatalf("model output id = %q, want UUIDv7", id)
	}
	if output["type"] != "function_call_output" || output["name"] != "send_message_to_thread" || output["namespace"] != "codex_app" {
		t.Fatalf("model output = %#v", output)
	}
	if _, present := output["call_id"]; present {
		t.Fatalf("standalone output kept call_id: %#v", output)
	}
	for _, forbidden := range []string{"kind", "is_steer", "isSteer", "retain", "harness_metadata"} {
		if _, present := output[forbidden]; present {
			t.Fatalf("model output leaked %s: %#v", forbidden, output)
		}
	}

	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		t.Fatalf("read record: %v", err)
	}
	var found *session.Item
	for i := range record.Items {
		if record.Items[i].ID == id {
			found = &record.Items[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("persisted items missing %s: %#v", id, record.Items)
	}
	if found.Type != "function_call_output" || found.Name != "send_message_to_thread" || found.Namespace != "codex_app" {
		t.Fatalf("persisted tool output = %#v", found)
	}
	metadata := session.ItemHarnessMetadata(found)
	if metadata["retain_across_windows"] != true {
		t.Fatalf("persisted harness metadata = %#v, want retain across windows", metadata)
	}
	var raw map[string]any
	if err := json.Unmarshal(found.Raw, &raw); err != nil {
		t.Fatalf("decode persisted raw: %v", err)
	}
	if raw["id"] != id {
		t.Fatalf("persisted raw id = %#v, want %q", raw["id"], id)
	}
	for _, forbidden := range []string{"kind", "is_steer", "isSteer", "retain", "harness_metadata"} {
		if _, present := raw[forbidden]; present {
			t.Fatalf("persisted response item leaked %s: %#v", forbidden, raw)
		}
	}

	started, _, startedID := waitForItemLifecycleTypeID(t, sink, turnID, "functionCallOutput")
	if startedID != id || started["name"] != "send_message_to_thread" || started["namespace"] != "codex_app" {
		t.Fatalf("started item = %#v", started)
	}
	completedItem, _ := waitForItemLifecycleTypeIDWithNotif(t, sink, turnID, "functionCallOutput")
	if completedItem["id"] != id || completedItem["kind"] != "delegation" || completedItem["isSteer"] != nil {
		t.Fatalf("completed item = %#v", completedItem)
	}

	path, err := router.runtimeRolloutPath(threadID)
	if err != nil {
		t.Fatalf("rollout path: %v", err)
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatalf("load rollout: %v", err)
	}
	responseItemCount := 0
	displayCount := 0
	for _, line := range lines {
		if line.Type == "item" && len(line.Item) > 0 {
			var item map[string]any
			if json.Unmarshal(line.Item, &item) == nil && item["id"] == id {
				responseItemCount++
				if _, present := item["kind"]; present {
					t.Fatalf("rollout response_item leaked kind: %#v", item)
				}
				if _, present := item["is_steer"]; present {
					t.Fatalf("rollout response_item leaked is_steer: %#v", item)
				}
				if _, present := item["call_id"]; present {
					t.Fatalf("standalone rollout response_item kept call_id: %#v", item)
				}
			}
		}
		if line.Type == "event_msg" {
			var payload map[string]any
			if json.Unmarshal(line.Payload, &payload) == nil && payload["type"] == "item_completed" {
				if item, _ := payload["item"].(map[string]any); item["id"] == id {
					displayCount++
					if item["type"] != "FunctionCallOutput" || item["kind"] != "delegation" {
						t.Fatalf("rollout display item = %#v", item)
					}
				}
			}
		}
	}
	if responseItemCount != 1 || displayCount != 1 {
		t.Fatalf("rollout counts response=%d display=%d, want 1/1", responseItemCount, displayCount)
	}
}
