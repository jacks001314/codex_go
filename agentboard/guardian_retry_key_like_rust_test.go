package agentboard

import (
	"context"
	"strings"
	"testing"
)

// guardianLongChannel is a 512-byte destination whose JSON encoding used to
// exceed the board's retry-key limit (Rust #65722's host test).
func guardianLongChannel() string {
	return strings.Repeat("release\\", 64)
}

// TestGuardianEvidenceRequestIDIsBoundedLikeRust mirrors Rust #65722: the retry
// key is built from the evidence ordinal and the channel digest, so it stays
// deterministic, separates destinations and fits any channel name.
func TestGuardianEvidenceRequestIDIsBoundedLikeRust(t *testing.T) {
	channel := guardianLongChannel()
	if len(channel) != 512 {
		t.Fatalf("long channel = %d bytes, want 512", len(channel))
	}
	requestID := GuardianEvidenceRequestID(7, channel)
	if len(requestID) > guardianEvidenceRequestIDMaxBytes {
		t.Fatalf("request ID = %d bytes, want at most %d", len(requestID), guardianEvidenceRequestIDMaxBytes)
	}
	if len(requestID) > 512 {
		t.Fatalf("request ID = %d bytes, want the board's 512-byte limit respected", len(requestID))
	}
	if again := GuardianEvidenceRequestID(7, channel); again != requestID {
		t.Fatalf("request ID is not deterministic: %q then %q", requestID, again)
	}
	if GuardianEvidenceRequestID(8, channel) == requestID {
		t.Fatalf("ordinal did not separate request IDs: %q", requestID)
	}
	if GuardianEvidenceRequestID(7, "audit") == requestID {
		t.Fatalf("channel did not separate request IDs: %q", requestID)
	}

	parsed, err := ParseGuardianEvidenceRequestID(requestID, channel)
	if err != nil {
		t.Fatalf("ParseGuardianEvidenceRequestID() error = %v", err)
	}
	if parsed.Ordinal != 7 {
		t.Fatalf("parsed ordinal = %d, want 7", parsed.Ordinal)
	}
	if _, err := ParseGuardianEvidenceRequestID(requestID, "audit"); err == nil {
		t.Fatal("ParseGuardianEvidenceRequestID() accepted a key minted for another channel")
	}
	for _, invalid := range []string{
		"",
		`[7,"release"]`,
		"gv3:7",
		"gv3:seven:" + strings.Repeat("0", 64),
		"gv3:7:not-a-digest",
	} {
		if _, err := ParseGuardianEvidenceRequestID(invalid, channel); err == nil {
			t.Fatalf("ParseGuardianEvidenceRequestID(%q) error = nil, want a rejection", invalid)
		}
	}
}

// TestGuardianHousekeeperDeliversEscapedChannelEvidenceOnceAcrossRetriesLikeRust
// mirrors Rust #65722's retry coverage: a retry over a destination whose name
// needs escaping reuses the same key, so the committed post reaches its current
// subscribers exactly once. The destination is Rust's own 512-byte fixture,
// which #65721 made legal for the board.
func TestGuardianHousekeeperDeliversEscapedChannelEvidenceOnceAcrossRetriesLikeRust(t *testing.T) {
	ctx, board, delivery, root, _ := guardianHousekeeperFixture(t)
	channel := guardianLongChannel()
	if len(channel) != maxChannelNameBytes {
		t.Fatalf("escaped channel = %d bytes, want the %d-byte channel limit", len(channel), maxChannelNameBytes)
	}
	if err := board.UpsertChannel(ctx, root, UpsertChannelRequest{ChannelName: channel, Description: "release talk"}); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	if _, err := delivery.Inbox(root).SetSubscription(channel, true); err != nil {
		t.Fatalf("subscribe live inbox: %v", err)
	}
	decider := func(_ context.Context, batch GuardianRoutingBatch) (GuardianRoutingDecision, error) {
		return GuardianRoutingDecision{Routes: guardianRoutesFor(t, batch.Sources, []string{channel})}, nil
	}
	housekeeper, err := NewGuardianHousekeeper(board, root, delivery, decider)
	if err != nil {
		t.Fatalf("NewGuardianHousekeeper() error = %v", err)
	}
	sources := []GuardianRoutingSource{
		{ID: GuardianEvidenceID{Ordinal: 1}, Text: guardianEvidenceText(1, "before subscription")},
	}
	for attempt := 1; attempt <= 2; attempt++ {
		consumed, routeErr := housekeeper.RouteNext(ctx, sources)
		if routeErr != nil {
			t.Fatalf("RouteNext() attempt %d error = %v", attempt, routeErr)
		}
		if consumed != 1 {
			t.Fatalf("attempt %d consumed = %d, want 1", attempt, consumed)
		}
	}
	if queued := delivery.Inbox(root).Len(); queued != 1 {
		t.Fatalf("queued posts = %d, want the retried original once", queued)
	}
	found, err := board.SearchPosts(ctx, root, PostQuery{Query: guardianHousekeeperText("before subscription"), Page: PageRequest{Limit: 10}})
	if err != nil {
		t.Fatalf("SearchPosts() error = %v", err)
	}
	if len(found.Results) != 1 {
		t.Fatalf("stored posts = %d, want the retried original once", len(found.Results))
	}
}
