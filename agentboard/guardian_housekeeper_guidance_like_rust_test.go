package agentboard

import (
	"strings"
	"testing"
)

// TestGuardianHousekeeperLengthGuidanceLikeRust pins Rust #65725: the prompt
// and the routing schema share one guidance constant aiming at 256 UTF-8 bytes
// for a new channel name and 800 UTF-8 bytes (roughly 130 English words) for a
// cumulative summary, replacing the older 128-byte, 250-byte/40-word limits.
func TestGuardianHousekeeperLengthGuidanceLikeRust(t *testing.T) {
	if !strings.Contains(GuardianNewChannelNameGuidance, "256 UTF-8 bytes") {
		t.Fatalf("new channel guidance = %q, want the 256-byte aim", GuardianNewChannelNameGuidance)
	}
	if !strings.Contains(GuardianSummaryLengthGuidance, "800 UTF-8 bytes") ||
		!strings.Contains(GuardianSummaryLengthGuidance, "130 English words") {
		t.Fatalf("summary guidance = %q, want the 800-byte aim", GuardianSummaryLengthGuidance)
	}
	if !strings.Contains(GuardianHousekeeperInstructions, GuardianNewChannelNameGuidance) {
		t.Fatal("housekeeper instructions do not quote the shared channel-name guidance")
	}
	if !strings.Contains(GuardianHousekeeperInstructions, GuardianSummaryLengthGuidance) {
		t.Fatal("housekeeper instructions do not quote the shared summary guidance")
	}
	for _, stale := range []string{"128 UTF-8 bytes", "250 UTF-8 bytes", "40 words"} {
		if strings.Contains(GuardianHousekeeperInstructions, stale) {
			t.Fatalf("housekeeper instructions still carry the old limit %q", stale)
		}
	}
}
