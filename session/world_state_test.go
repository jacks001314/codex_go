package session

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestWorldStateRoundTripTracksRuntimeInstructionDomains(t *testing.T) {
	raw, err := EncodeWorldState(&WorldState{
		Model:                  json.RawMessage(`"gpt-5"`),
		Personality:            json.RawMessage(`{"model":"gpt-5","personality":"pragmatic"}`),
		ContextWindowGuidance:  json.RawMessage(`"keep durable notes"`),
		CollaborationMode:      json.RawMessage(`{"mode":"plan"}`),
		PermissionInstructions: json.RawMessage(`{"profile":"workspace-write"}`),
		RealtimeConversation:   json.RawMessage(`{"active":true}`),
		Tools:                  json.RawMessage(`{"mcp__drive":"Drive tools"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := DecodeWorldState(raw)
	if err != nil {
		t.Fatal(err)
	}
	if string(state.Model) != `"gpt-5"` || string(state.Personality) != `{"model":"gpt-5","personality":"pragmatic"}` || string(state.ContextWindowGuidance) != `"keep durable notes"` || string(state.CollaborationMode) != `{"mode":"plan"}` || string(state.PermissionInstructions) != `{"profile":"workspace-write"}` || string(state.RealtimeConversation) != `{"active":true}` || string(state.Tools) != `{"mcp__drive":"Drive tools"}` {
		t.Fatalf("state = %#v", state)
	}
}

func TestWorldStatePersistedRepresentationIsObjectLikeRust(t *testing.T) {
	raw, err := EncodeWorldState(&WorldState{Model: json.RawMessage(`"gpt-5"`)})
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("encoded world state is not an object: %v", err)
	}
	if len(object) != 1 || object["model"] != "gpt-5" {
		t.Fatalf("object = %#v", object)
	}
	if _, err := DecodeWorldState(json.RawMessage(`[]`)); err == nil {
		t.Fatal("DecodeWorldState accepted a non-object JSON array")
	}
}

func TestWorldStateMergePatchMatchesRustRFC7386Semantics(t *testing.T) {
	patch, err := WorldStateMergePatch(
		json.RawMessage(`{"model":{"slug":"old","nested":{"keep":1,"drop":2}},"removed":true,"same":[]}`),
		json.RawMessage(`{"model":{"slug":"new","nested":{"keep":1,"add":3}},"same":[]}`),
	)
	if err != nil {
		t.Fatalf("WorldStateMergePatch() error = %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(patch, &got); err != nil {
		t.Fatalf("Unmarshal patch error = %v", err)
	}
	want := map[string]any{
		"model": map[string]any{
			"slug": "new",
			"nested": map[string]any{
				"drop": nil,
				"add":  float64(3),
			},
		},
		"removed": nil,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("patch = %#v, want %#v", got, want)
	}

	unchanged, err := WorldStateMergePatch(json.RawMessage(`{"a":{"b":1}}`), json.RawMessage(`{"a":{"b":1}}`))
	if err != nil || unchanged != nil {
		t.Fatalf("unchanged patch = %s, %v; want nil", unchanged, err)
	}
}
