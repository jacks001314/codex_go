package rollout

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/session"
)

// Rust #65807 carries the caller-supplied client turn id on every lifecycle
// record while keeping the nested TurnAttribution field unchanged. Older
// records that omit it must remain readable.
func TestTurnLifecycleCarriesClientTurnIDLikeRust(t *testing.T) {
	home := t.TempDir()
	recorder, err := NewRecorder(&CreateParams{CodexHome: home, ThreadID: "thread-client-turn", HistoryMode: "paginated"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	clientTurnID := "caller:history-turn/01"
	attribution := &TurnAttribution{TurnID: "turn-started", ClientTurnID: &clientTurnID}
	if err := recorder.AppendTurnStartedWithAttribution(attribution, "turn-started", "turn-started", now); err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnCompleteWithRootAndClientTurnID("turn-started", "turn-started", clientTurnID, now.Add(time.Second), 1_000); err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendUnfinishedTurnAbortedWithClientTurnID("turn-aborted", "turn-aborted", clientTurnID, now); err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnStartedWithRoot("legacy-turn", "legacy-turn", now); err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnComplete("legacy-turn", now.Add(time.Second), 1_000); err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnAbortedWithRoot("legacy-aborted", "legacy-aborted", "interrupted", now.Add(time.Second), 1_000); err != nil {
		t.Fatal(err)
	}
	path := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	lines, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	payloads := map[string]map[string]any{}
	starts := map[string]map[string]any{}
	for _, line := range lines {
		if line.Type != "event_msg" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(line.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		turnID, _ := payload["turn_id"].(string)
		if turnID != "" {
			payloads[turnID] = payload
			if payload["type"] == "task_started" {
				starts[turnID] = payload
			}
		}
	}
	for _, turnID := range []string{"turn-started", "turn-aborted"} {
		if got := payloads[turnID]["client_turn_id"]; got != clientTurnID {
			t.Fatalf("%s client_turn_id = %#v, want %q", turnID, got, clientTurnID)
		}
	}
	started := starts["turn-started"]
	if started == nil || started["client_turn_id"] != clientTurnID {
		t.Fatalf("turn_started client_turn_id = %#v", started["client_turn_id"])
	}
	attributionJSON, ok := started["turn_attribution"].(map[string]any)
	if !ok || attributionJSON["client_turn_id"] != clientTurnID {
		t.Fatalf("turn_attribution = %#v, want the nested client_turn_id", started["turn_attribution"])
	}
	for _, turnID := range []string{"legacy-turn", "legacy-aborted"} {
		if _, present := payloads[turnID]["client_turn_id"]; present {
			t.Fatalf("%s should omit client_turn_id: %#v", turnID, payloads[turnID])
		}
	}
	record, err := RecordFromPath(path, false)
	if err != nil {
		t.Fatal(err)
	}
	byTurn := map[string]session.TurnSnapshot{}
	for _, snapshot := range record.Metadata.RolloutTurns {
		byTurn[snapshot.ID] = snapshot
	}
	if got := byTurn["turn-started"].ClientTurnID; got != clientTurnID {
		t.Fatalf("reconstructed turn_started client id = %q, want %q", got, clientTurnID)
	}
	if got := byTurn["legacy-turn"].ClientTurnID; got != "" {
		t.Fatalf("reconstructed legacy turn client id = %q, want empty", got)
	}
}

// The replay builder is Go's ThreadHistoryTurnMetadata equivalent. A start,
// terminal event, or abort can carry the ID; a legacy event leaves it absent.
func TestReplayCarriesClientTurnIDLikeRust(t *testing.T) {
	builder := newRolloutReplayBuilder(time.Unix(1700000000, 0).UTC())
	clientTurnID := "caller:history-turn/02"
	builder.handleTurnStarted(rolloutEventPayload{TurnID: "started-turn", ClientTurnID: &clientTurnID}, 0)
	builder.handleTurnComplete(rolloutEventPayload{TurnID: "started-turn"})
	builder.handleTurnStarted(rolloutEventPayload{TurnID: "completed-turn"}, 1)
	builder.handleTurnComplete(rolloutEventPayload{TurnID: "completed-turn", ClientTurnID: &clientTurnID})
	builder.handleTurnStarted(rolloutEventPayload{TurnID: "aborted-turn"}, 2)
	builder.handleTurnAborted(rolloutEventPayload{TurnID: "aborted-turn", ClientTurnID: &clientTurnID}, 3)
	builder.handleTurnStarted(rolloutEventPayload{TurnID: "legacy-turn"}, 4)
	builder.handleTurnComplete(rolloutEventPayload{TurnID: "legacy-turn"})
	_, turns := builder.finish()
	if len(turns) != 4 {
		t.Fatalf("turns = %#v", turns)
	}
	for _, index := range []int{0, 1, 2} {
		if turns[index].ClientTurnID != clientTurnID {
			t.Fatalf("turn %s client turn id = %q, want %q", turns[index].ID, turns[index].ClientTurnID, clientTurnID)
		}
	}
	if turns[3].ClientTurnID != "" {
		t.Fatalf("legacy turn client turn id = %q, want empty", turns[3].ClientTurnID)
	}
}

// Older lifecycle payloads omit the new field and still deserialize.
func TestLegacyLifecyclePayloadWithoutClientTurnIDDecodesLikeRust(t *testing.T) {
	line := &Line{Payload: json.RawMessage(`{"type":"turn_aborted","turn_id":"turn-1","reason":"interrupted"}`)}
	event := TurnAbortedEventFromLine(line)
	if event == nil || event.TurnID != "turn-1" || event.ClientTurnID != "" {
		t.Fatalf("legacy abort = %#v, want turn-1 with no client id", event)
	}
	var payload rolloutEventPayload
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if rolloutEventClientTurnID(payload) != "" {
		t.Fatalf("legacy client turn id = %q", rolloutEventClientTurnID(payload))
	}
}

// Canonicalization rewrites lifecycle payloads field-by-field; the new field
// must survive that pass so migration does not silently drop it.
func TestCanonicalLifecyclePayloadsPreserveClientTurnIDLikeRust(t *testing.T) {
	clientTurnID := "caller:canonical-turn/01"
	started, err := canonicalTaskStartedPayload(json.RawMessage(`{"type":"task_started","turn_id":"turn-1","client_turn_id":"` + clientTurnID + `","root_turn_id":"root-1","started_at":10}`))
	if err != nil {
		t.Fatal(err)
	}
	completed, err := canonicalTaskCompletePayload(json.RawMessage(`{"type":"task_complete","turn_id":"turn-1","client_turn_id":"` + clientTurnID + `","completed_at":20}`))
	if err != nil {
		t.Fatal(err)
	}
	aborted, err := canonicalTurnAbortedPayload(json.RawMessage(`{"type":"turn_aborted","turn_id":"turn-1","client_turn_id":"`+clientTurnID+`","reason":"interrupted"}`), "turn-1")
	if err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string][]byte{"started": started, "completed": completed, "aborted": aborted} {
		if !strings.Contains(string(payload), `"client_turn_id":"`+clientTurnID+`"`) {
			t.Fatalf("%s payload dropped client_turn_id: %s", name, payload)
		}
	}
}
