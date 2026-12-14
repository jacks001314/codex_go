package realtime

import (
	"errors"
	"strings"
	"testing"
)

// Rust #67963 keeps the local-history check in front of the existing-call
// validation: an existing call carries no session configuration, so a start
// with initial items must be rejected even though realtime v3 accepts them on a
// fresh call.
func TestExistingCallRejectsLocalHistoryLikeRust(t *testing.T) {
	version := VersionV3
	transport := &StartTransport{Type: "existingCall", CallID: "rtc_123"}
	disabled := false
	base := StartParams{
		ThreadID:              "thread-existing",
		OutputModality:        OutputAudio,
		Version:               &version,
		IncludeStartupContext: &disabled,
	}
	if err := base.validateVersion(version, transport); err != nil {
		t.Fatalf("existing call without session configuration = %v, want accepted", err)
	}

	withHistory := base
	withHistory.InitialItems = []InitialTextItem{{Role: RoleDeveloper, Text: "Remember this."}}
	err := withHistory.validateVersion(version, transport)
	if !errors.Is(err, ErrInvalidRealtimeRequest) || !strings.Contains(err.Error(), "existing realtime calls do not support session configuration options") {
		t.Fatalf("existing call with initial items = %v, want the session-configuration rejection", err)
	}

	// The same items are valid for a fresh realtime v3 call, so the rejection is
	// specific to the existing-call transport rather than the v3 rules.
	if err := withHistory.validateVersion(version, &StartTransport{Type: "webrtc", CallID: "rtc_456"}); err != nil {
		t.Fatalf("webrtc call with initial items = %v, want accepted", err)
	}
}
