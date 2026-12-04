package realtime

import (
	"testing"
	"time"
)

// Rust #65370 live_media_call_id: only a matching logical session over speech
// that was not restored can inherit the attached media call's attestation.
func TestAttestedMediaCallMediaCallIDForLikeRust(t *testing.T) {
	attested := AttestedMediaCall{LogicalSessionID: "session-1", MediaCallID: "call-1"}
	for _, testCase := range []struct {
		name      string
		call      AttestedMediaCall
		session   string
		sources   []string
		recovered []string
		want      string
	}{
		{"matching session", attested, "session-1", []string{"frame-1"}, []string{"frame-8"}, "call-1"},
		{"other logical session", attested, "session-2", nil, nil, ""},
		{"restored speech", attested, "session-1", []string{"frame-1"}, []string{"frame-1"}, ""},
		{"no attestation", AttestedMediaCall{LogicalSessionID: "session-1"}, "session-1", nil, nil, ""},
		{"no logical session", AttestedMediaCall{MediaCallID: "call-1"}, "", nil, nil, ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := testCase.call.MediaCallIDFor(testCase.session, testCase.sources, testCase.recovered); got != testCase.want {
				t.Fatalf("MediaCallIDFor() = %q, want %q", got, testCase.want)
			}
		})
	}
}

// Rust #65370: a replaced or closed conversation stops reporting an attestation,
// so later input cannot borrow the earlier connection's identity.
func TestManagerAttestedMediaCallScopesToLiveConversationLikeRust(t *testing.T) {
	manager := NewManager()
	live := AttestedMediaCall{LogicalSessionID: "session-1", MediaCallID: "call-1"}
	manager.sessions["live"] = &SessionState{AttestedMediaCall: live}
	closedAt := time.Now()
	manager.sessions["closed"] = &SessionState{AttestedMediaCall: live, ClosedAt: &closedAt}

	if got := manager.AttestedMediaCall("live"); got != live {
		t.Fatalf("AttestedMediaCall(live) = %#v", got)
	}
	if got := manager.AttestedTranscriptMediaCallID("live", "session-1", nil); got != "call-1" {
		t.Fatalf("AttestedTranscriptMediaCallID(live) = %q", got)
	}
	if got := manager.AttestedTranscriptMediaCallID("live", "session-2", nil); got != "" {
		t.Fatalf("attribution crossed logical sessions: %q", got)
	}
	if got := manager.AttestedMediaCall("closed"); got != (AttestedMediaCall{}) {
		t.Fatalf("AttestedMediaCall(closed) = %#v", got)
	}
	if got := manager.AttestedMediaCall("missing"); got != (AttestedMediaCall{}) {
		t.Fatalf("AttestedMediaCall(missing) = %#v", got)
	}
}
