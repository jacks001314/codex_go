package session

import (
	"encoding/json"
	"testing"
)

// Mirrors Rust #65369: the client turn id is persisted on the turn attribution,
// restored only for the turn it names, and never leaks into the provenance a
// continuation inherits.
func TestClientTurnIDPersistsAndRestoresLikeRust(t *testing.T) {
	clientTurnID := "caller-turn"
	trigger := "user"
	record := &Record{Metadata: Metadata{TurnAttribution: &TurnAttribution{
		TurnID:       "turn-1",
		ClientTurnID: &clientTurnID,
		TurnTrigger:  &trigger,
	}}}

	options := record.RecoveredTurnStartOptions("turn-1")
	if options.ClientTurnID != clientTurnID {
		t.Fatalf("recovered client turn id = %q, want %q", options.ClientTurnID, clientTurnID)
	}
	if options.TurnTrigger != trigger {
		t.Fatalf("recovered trigger = %q, want %q", options.TurnTrigger, trigger)
	}
	if other := record.RecoveredTurnStartOptions("turn-2"); other.ClientTurnID != "" {
		t.Fatalf("recovering another turn restored client turn id %q", other.ClientTurnID)
	}
	if inherited := record.Metadata.TurnAttribution.StartOptions(); inherited.ClientTurnID != "" {
		t.Fatalf("start options carried client turn id %q", inherited.ClientTurnID)
	}

	encoded, err := json.Marshal(record.Metadata.TurnAttribution)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if decoded["client_turn_id"] != clientTurnID {
		t.Fatalf("persisted client_turn_id = %#v, want %q", decoded["client_turn_id"], clientTurnID)
	}

	absent, err := json.Marshal(&TurnAttribution{TurnID: "turn-2"})
	if err != nil {
		t.Fatalf("Marshal(absent) error = %v", err)
	}
	var absentFields map[string]any
	if err := json.Unmarshal(absent, &absentFields); err != nil {
		t.Fatalf("Unmarshal(absent) error = %v", err)
	}
	if _, present := absentFields["client_turn_id"]; present {
		t.Fatalf("absent client turn id was persisted: %s", absent)
	}
}