package appserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/session"
	"codex_go/turn"

	"github.com/google/uuid"
)

func isUUIDv7(value string) bool {
	parsed, err := uuid.Parse(strings.TrimSpace(value))
	return err == nil && parsed.Version() == 7
}

func assertUUIDv7(t *testing.T, value string) string {
	t.Helper()
	parsed, err := uuid.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Version() != 7 {
		t.Fatalf("id %q is not UUIDv7: %v", value, err)
	}
	return parsed.String()
}

func TestAdmittedUserInputResponseItemIDsLikeRust(t *testing.T) {
	turns := turn.NewTurnService()
	params := &turn.TurnStartParams{
		ThreadID:            "thread-1",
		Prompt:              "Repeat this input.",
		ClientUserMessageID: "client-input-1",
	}
	response, err := turns.Start(params)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	admitted := assertUUIDv7(t, response.UserItemUUID)
	if params.AdmittedUserItemUUID != admitted {
		t.Fatalf("params admission id = %q, want %q", params.AdmittedUserItemUUID, admitted)
	}

	item, notice := (&RuntimeRouter{}).preparedUserMessageInputItem("turn-1", params)
	if notice != nil {
		t.Fatalf("unexpected notice: %#v", notice)
	}
	message, ok := item.(map[string]any)
	if !ok {
		t.Fatalf("item = %#v", item)
	}
	wantResponseID := "msg_input_" + admitted
	if got := message["id"]; got != wantResponseID {
		t.Fatalf("input item id = %#v, want %q", got, wantResponseID)
	}

	sessionItem, ok := runtimeUserPromptSessionItem(response.Turn.ID, params, time.Now().UTC())
	if !ok {
		t.Fatal("runtimeUserPromptSessionItem() did not build an item")
	}
	if sessionItem.ID != admitted {
		t.Fatalf("UI item id = %q, want bare admission UUID %q", sessionItem.ID, admitted)
	}
	if sessionItem.ResponseItemID != wantResponseID {
		t.Fatalf("session ResponseItemID = %q, want %q", sessionItem.ResponseItemID, wantResponseID)
	}
	if sessionItem.Metadata["clientId"] != "client-input-1" || sessionItem.Metadata["client_user_message"] != "client-input-1" {
		t.Fatalf("client metadata = %#v", sessionItem.Metadata)
	}
	if sessionItem.ID == params.ClientUserMessageID {
		t.Fatalf("client id was used as UI item id: %q", sessionItem.ID)
	}
}

func TestSteerUserInputIDsStayDistinctLikeRust(t *testing.T) {
	turns := turn.NewTurnService()
	start := &turn.TurnStartParams{ThreadID: "thread-1", Prompt: "running"}
	started, err := turns.Start(start)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	startAdmitted := assertUUIDv7(t, started.UserItemUUID)

	makeSteer := func() (*turn.TurnSteerParams, string) {
		params := &turn.TurnSteerParams{
			ThreadID:            "thread-1",
			ExpectedTurnID:      started.Turn.ID,
			Prompt:              "same",
			ClientUserMessageID: "same-client-id",
		}
		response, err := turns.Steer(params)
		if err != nil {
			t.Fatalf("Steer() error = %v", err)
		}
		return params, assertUUIDv7(t, response.UserItemUUID)
	}
	firstParams, firstUUID := makeSteer()
	secondParams, secondUUID := makeSteer()
	if firstUUID == secondUUID || firstUUID == startAdmitted || secondUUID == startAdmitted {
		t.Fatalf("admission UUIDs collided: %q %q %q", startAdmitted, firstUUID, secondUUID)
	}

	firstItem, ok := sessionItemFromTurnSteer(firstParams)
	if !ok {
		t.Fatal("first steer item missing")
	}
	secondItem, ok := sessionItemFromTurnSteer(secondParams)
	if !ok {
		t.Fatal("second steer item missing")
	}
	if firstItem.ID != firstUUID || secondItem.ID != secondUUID {
		t.Fatalf("UI ids = %q/%q, want admission UUIDs %q/%q", firstItem.ID, secondItem.ID, firstUUID, secondUUID)
	}
	if firstItem.ResponseItemID != "msg_input_"+firstUUID || secondItem.ResponseItemID != "msg_input_"+secondUUID {
		t.Fatalf("response ids = %q/%q", firstItem.ResponseItemID, secondItem.ResponseItemID)
	}
	if firstItem.Metadata["client_user_message"] != "same-client-id" || secondItem.Metadata["client_user_message"] != "same-client-id" {
		t.Fatalf("client correlation metadata lost: %#v / %#v", firstItem.Metadata, secondItem.Metadata)
	}
	if firstItem.ID == secondItem.ID || firstItem.ID == "same-client-id" || firstItem.ResponseItemID == secondItem.ResponseItemID {
		t.Fatalf("identical steers collided: %#v / %#v", firstItem, secondItem)
	}

	inputs, _ := (&RuntimeRouter{}).inputItemsFromTurnSteer(firstParams, false)
	if len(inputs) != 1 {
		t.Fatalf("steer model items = %#v", inputs)
	}
	modelItem, _ := inputs[0].(map[string]any)
	if modelItem["id"] != firstItem.ResponseItemID {
		t.Fatalf("model steer id = %#v, want %q", modelItem["id"], firstItem.ResponseItemID)
	}
}

func TestTurnStartAndSteerKeepIndependentAdmissionUUIDsLikeRust(t *testing.T) {
	turns := turn.NewTurnService()
	startParams := &turn.TurnStartParams{ThreadID: "thread-independent", Prompt: "start"}
	started, err := turns.Start(startParams)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	startUUID := assertUUIDv7(t, turns.AdmittedUserItemUUID(startParams))
	if startUUID != started.UserItemUUID {
		t.Fatalf("start admission id = %q, want %q", startUUID, started.UserItemUUID)
	}

	steerParams := &turn.TurnSteerParams{ThreadID: "thread-independent", ExpectedTurnID: started.Turn.ID, Prompt: "steer"}
	steered, err := turns.Steer(steerParams)
	if err != nil {
		t.Fatalf("Steer() error = %v", err)
	}
	steerUUID := assertUUIDv7(t, steered.UserItemUUID)
	if steerUUID == startUUID {
		t.Fatalf("steer reused start admission id %q", steerUUID)
	}
	if got := turns.AdmittedUserItemUUID(startParams); got != startUUID {
		t.Fatalf("old start params admission id after steer = %q, want %q", got, startUUID)
	}
	got, ok := sessionItemFromTurnSteer(steerParams)
	if !ok || got.ID != steerUUID || got.ResponseItemID != "msg_input_"+steerUUID {
		t.Fatalf("steer session identity = %#v, ok=%v, want %q", got, ok, steerUUID)
	}

	if _, err := turns.Interrupt(&turn.TurnInterruptParams{ThreadID: "thread-independent", TurnID: started.Turn.ID}); err != nil {
		t.Fatalf("Interrupt() error = %v", err)
	}
	if got := turns.AdmittedUserItemUUID(startParams); got != "" {
		t.Fatalf("completed start still exposed admission id %q", got)
	}
}

func TestTurnAdmissionSkipsEmptyRawAndToolOutputLikeRust(t *testing.T) {
	turns := turn.NewTurnService()
	for _, params := range []*turn.TurnStartParams{
		{ThreadID: "thread-empty"},
		{ThreadID: "thread-tool", ToolOutput: &turn.TurnToolOutput{Name: "notifications", Output: turn.ToolOutputText("done")}},
		{ThreadID: "thread-empty-array", Input: []turn.TurnUserInput{}},
	} {
		response, err := turns.Start(params)
		if err != nil {
			t.Fatalf("Start(%s) error = %v", params.ThreadID, err)
		}
		if response.UserItemUUID != "" || params.AdmittedUserItemUUID != "" {
			t.Fatalf("empty/tool start %s allocated %q/%q", params.ThreadID, response.UserItemUUID, params.AdmittedUserItemUUID)
		}
	}

	started, err := turns.Start(&turn.TurnStartParams{ThreadID: "thread-steer", Prompt: "running"})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range [][]turn.TurnUserInput{nil, {}} {
		params := &turn.TurnSteerParams{ThreadID: "thread-steer", ExpectedTurnID: started.Turn.ID, Input: input}
		response, err := turns.Steer(params)
		if err != nil {
			t.Fatalf("Steer() error = %v", err)
		}
		if response.UserItemUUID != "" || params.AdmittedUserItemUUID != "" {
			t.Fatalf("empty steer allocated %q/%q", response.UserItemUUID, params.AdmittedUserItemUUID)
		}
	}
}

func TestTurnAdmissionTreatsAnyInputVectorAsNonemptyLikeRust(t *testing.T) {
	turns := turn.NewTurnService()
	cases := []struct {
		name  string
		input turn.TurnUserInput
	}{
		{name: "skill", input: turn.TurnUserInput{Type: "skill", Name: "demo", Path: "/tmp/demo/SKILL.md"}},
		{name: "mention", input: turn.TurnUserInput{Type: "mention", Name: "file", Path: "/tmp/file.go"}},
		{name: "file image", input: turn.TurnUserInput{Type: "image", FileID: "file-img"}},
		{name: "audio url", input: turn.TurnUserInput{Type: "audio", URL: "https://example.test/a.wav"}},
		{name: "local audio", input: turn.TurnUserInput{Type: "localAudio", Path: "/tmp/a.wav"}},
		{name: "empty text vector", input: turn.TurnUserInput{Type: "text", Text: ""}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			params := &turn.TurnStartParams{ThreadID: "thread-" + testCase.name, Input: []turn.TurnUserInput{testCase.input}}
			response, err := turns.Start(params)
			if err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			admitted := assertUUIDv7(t, response.UserItemUUID)
			if params.AdmittedUserItemUUID != admitted {
				t.Fatalf("params admitted = %q, want %q", params.AdmittedUserItemUUID, admitted)
			}
			item, ok := runtimeUserPromptSessionItem(response.Turn.ID, params, time.Now().UTC())
			if !ok {
				t.Fatalf("input vector %#v produced no session item", testCase.input)
			}
			if item.ID != admitted || item.ResponseItemID != "msg_input_"+admitted {
				t.Fatalf("session ids = %q / %q, want %q / msg_input_%s", item.ID, item.ResponseItemID, admitted, admitted)
			}
		})
	}
}

func TestTurnAdmissionRejectsHostInjectionAndKeepsIDOffWire(t *testing.T) {
	turns := turn.NewTurnService()
	params := &turn.TurnStartParams{
		ThreadID:             "thread-1",
		Prompt:               "hello",
		AdmittedUserItemUUID: "11111111-1111-7111-8111-111111111111",
	}
	response, err := turns.Start(params)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if params.AdmittedUserItemUUID == "11111111-1111-7111-8111-111111111111" {
		t.Fatal("host-injected admission UUID survived core admission")
	}
	if got := assertUUIDv7(t, response.UserItemUUID); got != params.AdmittedUserItemUUID {
		t.Fatalf("response id = %q, params id = %q", got, params.AdmittedUserItemUUID)
	}

	for name, value := range map[string]any{"params": params, "response": response} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		if strings.Contains(string(encoded), "AdmittedUserItemUUID") || strings.Contains(string(encoded), "UserItemUUID") {
			t.Fatalf("%s serialized host-only admission id: %s", name, encoded)
		}
	}

	steer := &turn.TurnSteerParams{
		ThreadID:             "thread-1",
		ExpectedTurnID:       response.Turn.ID,
		Prompt:               "again",
		AdmittedUserItemUUID: "22222222-2222-7222-8222-222222222222",
	}
	steerResponse, err := turns.Steer(steer)
	if err != nil {
		t.Fatalf("Steer() error = %v", err)
	}
	if steer.AdmittedUserItemUUID == "22222222-2222-7222-8222-222222222222" {
		t.Fatal("host-injected steer admission UUID survived core admission")
	}
	if got := assertUUIDv7(t, steerResponse.UserItemUUID); got != steer.AdmittedUserItemUUID {
		t.Fatalf("steer response id = %q, params id = %q", got, steer.AdmittedUserItemUUID)
	}
	encoded, err := json.Marshal(steerResponse)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "UserItemUUID") {
		t.Fatalf("steer response serialized host-only admission id: %s", encoded)
	}
}

func TestRealtimeHandoffAdmissionReusesEventUUIDLikeRust(t *testing.T) {
	turns := turn.NewTurnService()
	eventUUID := "33333333-3333-7333-8333-333333333333"
	params := &turn.TurnStartParams{
		ThreadID: "thread-1",
		Prompt:   "delegated",
		RealtimeHandoffProvenance: map[string]any{
			"event_id":   eventUUID,
			"handoff_id": "handoff-network-id",
		},
	}
	response, err := turns.Start(params)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if response.UserItemUUID != eventUUID || params.AdmittedUserItemUUID != eventUUID {
		t.Fatalf("handoff admission = %q/%q, want %q", response.UserItemUUID, params.AdmittedUserItemUUID, eventUUID)
	}
	sessionItem, ok := runtimeUserPromptSessionItem(response.Turn.ID, params, time.Now().UTC())
	if !ok {
		t.Fatal("missing handoff session item")
	}
	if sessionItem.ID != eventUUID || sessionItem.ResponseItemID != "msg_input_"+eventUUID {
		t.Fatalf("handoff ids = %q / %q", sessionItem.ID, sessionItem.ResponseItemID)
	}
}

func TestDaemonRecoveryFindsAdmittedUserItemLikeRust(t *testing.T) {
	turnID := "turn-recovery"
	record := &session.Record{Items: []session.Item{{
		ID:       "44444444-4444-7444-8444-444444444444",
		Type:     "message",
		Role:     "user",
		Text:     "finish the work",
		Metadata: map[string]any{"turnId": turnID},
	}}}
	if !daemonRecoveryInputRecorded(record, turnID) {
		t.Fatal("daemon recovery missed an admission-id user message")
	}
	legacy := &session.Record{Items: []session.Item{{
		ID:   runtimeUserPromptSessionItemID(turnID),
		Type: "message",
		Role: "user",
		Text: "finish the work",
	}}}
	if !daemonRecoveryInputRecorded(legacy, turnID) {
		t.Fatal("daemon recovery broke legacy user-<turn> item matching")
	}
}
