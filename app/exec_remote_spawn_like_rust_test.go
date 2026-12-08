package app

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/appserver"
	codexexec "codex_go/exec"
)

func remoteExecSpawnPayload() appserver.ThreadItemPayload {
	return appserver.ThreadItemPayload{
		"id":            "spawn-1",
		"type":          "subAgentActivity",
		"kind":          "started",
		"agentThreadId": "child-thread",
		"agentPath":     "/root/worker",
	}
}

// TestRemoteExecSubAgentSpawnEmitsOneLifecycleLikeRust mirrors Rust #66223 on the
// remote lane: the JSONL stream reports the spawn_agent pair as soon as the v2
// activity is seen, and replaying the completed turn's items never duplicates it.
func TestRemoteExecSubAgentSpawnEmitsOneLifecycleLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	renderer := codexexec.NewRemoteTurnRenderer(&stdout, nil, true, "never", "")
	state := &remoteExecState{}
	payload := remoteExecSpawnPayload()
	if err := emitRemoteExecSpawns(renderer, "thread-parent", payload, state); err != nil {
		t.Fatalf("emitRemoteExecSpawns() error = %v", err)
	}
	if err := emitRemoteExecSpawns(renderer, "thread-parent", payload, state); err != nil {
		t.Fatalf("emitRemoteExecSpawns() replay error = %v", err)
	}
	spawns := remoteExecSpawnEvents(t, stdout.String())
	if len(spawns) != 2 {
		t.Fatalf("spawn events = %#v, want one started/completed pair", spawns)
	}
	started, completed := spawns[0], spawns[1]
	if started["type"] != "item.started" || completed["type"] != "item.completed" {
		t.Fatalf("spawn event types = %v/%v, want item.started/item.completed", started["type"], completed["type"])
	}
	startedItem, _ := started["item"].(map[string]any)
	completedItem, _ := completed["item"].(map[string]any)
	if startedItem["id"] == nil || startedItem["id"] != completedItem["id"] {
		t.Fatalf("spawn item ids = %v/%v, want a shared exec item id", startedItem["id"], completedItem["id"])
	}
	for index, item := range []map[string]any{startedItem, completedItem} {
		receivers, _ := item["receiver_thread_ids"].([]any)
		states, _ := item["agents_states"].(map[string]any)
		if item["type"] != "collab_tool_call" || item["tool"] != "spawn_agent" ||
			item["sender_thread_id"] != "thread-parent" ||
			len(receivers) != 1 || receivers[0] != "child-thread" || len(states) != 0 {
			t.Fatalf("spawn item %d = %#v", index, item)
		}
		if prompt, present := item["prompt"]; !present || prompt != nil {
			t.Fatalf("spawn item %d prompt = %#v (present=%v), want null", index, prompt, present)
		}
	}
	if status, _ := startedItem["status"].(string); status != "in_progress" {
		t.Fatalf("spawn started status = %q, want in_progress", status)
	}
	if status, _ := completedItem["status"].(string); status != "completed" {
		t.Fatalf("spawn completed status = %q, want completed", status)
	}
}

// TestRemoteExecSubAgentSpawnRecoversFromTurnItemsLikeRust covers the
// cancellation case: nothing reached the stream live, so the completed turn's
// items still report the spawn.
func TestRemoteExecSubAgentSpawnRecoversFromTurnItemsLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	renderer := codexexec.NewRemoteTurnRenderer(&stdout, nil, true, "never", "")
	state := &remoteExecState{started: map[string]bool{}}
	items := []appserver.ThreadItem{{
		ID:   "spawn-1",
		Type: "subAgentActivity",
		Data: map[string]any{"kind": "started", "agentThreadId": "child-thread", "agentPath": "/root/worker"},
	}}
	if err := reconcileRemoteExecItems(renderer, "thread-parent", state, items); err != nil {
		t.Fatalf("reconcileRemoteExecItems() error = %v", err)
	}
	spawns := remoteExecSpawnEvents(t, stdout.String())
	if len(spawns) != 2 {
		t.Fatalf("spawn events = %#v, want a recovered pair", spawns)
	}
	item, _ := spawns[0]["item"].(map[string]any)
	if item["tool"] != "spawn_agent" || item["sender_thread_id"] != "thread-parent" {
		t.Fatalf("recovered spawn item = %#v, want the completed turn as parent", item)
	}
}

// TestRemoteExecSubAgentSpawnSkipsHumanOutputLikeRust keeps the synthesized pair
// off the human transcript, matching Rust's human processor, which ignores the
// activity item.
func TestRemoteExecSubAgentSpawnSkipsHumanOutputLikeRust(t *testing.T) {
	var stdout, stderr bytes.Buffer
	renderer := codexexec.NewRemoteTurnRenderer(&stdout, &stderr, false, "never", "")
	state := &remoteExecState{}
	if err := emitRemoteExecSpawns(renderer, "thread-parent", remoteExecSpawnPayload(), state); err != nil {
		t.Fatalf("emitRemoteExecSpawns() error = %v", err)
	}
	if stdout.Len() != 0 || strings.Contains(stderr.String(), "collab:") {
		t.Fatalf("stdout = %q, stderr = %q, want no synthesized spawn output", stdout.String(), stderr.String())
	}
}

func remoteExecSpawnEvents(t *testing.T, output string) []map[string]any {
	t.Helper()
	var spawns []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("decode emitted event %q: %v", line, err)
		}
		item, _ := event["item"].(map[string]any)
		if item["tool"] == "spawn_agent" {
			spawns = append(spawns, event)
		}
	}
	return spawns
}
