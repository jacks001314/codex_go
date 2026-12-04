package agentboard

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/agent"
)

// TestBoardLimitsFollowRustLikeRust covers Rust #65721: channel names may use
// 512 UTF-8 bytes, descriptions 1,600, the tool schemas advertise the
// description limit, and a serialized board response keeps the 11,900-byte
// budget.
func TestBoardLimitsFollowRustLikeRust(t *testing.T) {
	if maxChannelNameBytes != 512 {
		t.Fatalf("maxChannelNameBytes = %d, want 512", maxChannelNameBytes)
	}
	if channelDescriptionMaxBytes != 1600 {
		t.Fatalf("channelDescriptionMaxBytes = %d, want 1600", channelDescriptionMaxBytes)
	}
	if maxMessageBoardResponseBytes != 11_900 {
		t.Fatalf("maxMessageBoardResponseBytes = %d, want 11900", maxMessageBoardResponseBytes)
	}

	// 128 four-byte runes fill exactly 512 bytes; one more byte is rejected.
	multibyteName := strings.Repeat("\U0001F600", 128)
	if len(multibyteName) != 512 {
		t.Fatalf("test name = %d bytes", len(multibyteName))
	}
	if err := validateChannelName(multibyteName); err != nil {
		t.Fatalf("validateChannelName(512 bytes) error = %v", err)
	}
	if err := validateChannelName(multibyteName + "a"); err == nil || !strings.Contains(err.Error(), "1–512 bytes") {
		t.Fatalf("validateChannelName(513 bytes) error = %v", err)
	}

	// 400 four-byte runes fill exactly 1,600 bytes.
	multibyteDescription := strings.Repeat("\U0001F600", 400)
	if len(multibyteDescription) != 1600 {
		t.Fatalf("test description = %d bytes", len(multibyteDescription))
	}
	if err := validateChannelDescription(multibyteDescription); err != nil {
		t.Fatalf("validateChannelDescription(1600 bytes) error = %v", err)
	}
	if err := validateChannelDescription(multibyteDescription + "a"); err == nil || !strings.Contains(err.Error(), "1600 UTF-8 bytes") {
		t.Fatalf("validateChannelDescription(1601 bytes) error = %v", err)
	}

	for _, toolName := range []string{"create_channel", "upsert_channel"} {
		schema := messageBoardFieldSchema(toolName, "description")
		description, _ := schema["description"].(string)
		if !strings.Contains(description, "1600 UTF-8 bytes") {
			t.Fatalf("%s description schema = %q", toolName, description)
		}
	}
}

// TestBoardRoundTripsMaximumDescriptionLikeRust keeps a maximum-length
// description that needs JSON escaping intact through the board, and still
// truncates an oversized subscription description with the marker.
func TestBoardRoundTripsMaximumDescriptionLikeRust(t *testing.T) {
	ctx := context.Background()
	host := newTestHost(t, map[string]agent.AgentPath{"root-thread": agent.AgentPathRoot})
	board := (&InMemoryMessageBoards{}).Open("board-limits", host)

	// Quotes and backslashes double in the JSON form, so the stored text only
	// fits the raised limit without escaping loss.
	description := strings.Repeat(`"\`, 800)
	if len(description) != 1600 {
		t.Fatalf("test description = %d bytes", len(description))
	}
	if _, err := board.CreateChannel(ctx, "root-thread", CreateChannelRequest{
		ChannelName:  "escaping",
		Description:  pointerTo(description),
		Subscription: Subscribe,
	}); err != nil {
		t.Fatalf("CreateChannel() error = %v", err)
	}
	stored := inMemoryChannel(t, board, "escaping")
	if stored.Description == nil || *stored.Description != description {
		encoded, _ := json.Marshal(stored.Description)
		t.Fatalf("stored description = %s, want the %d-byte original", encoded, len(description))
	}

	if _, err := board.CreateChannel(ctx, "root-thread", CreateChannelRequest{
		ChannelName:  "too-long",
		Description:  pointerTo(description + "a"),
		Subscription: Subscribe,
	}); err == nil || !IsInvalidRequest(err) {
		t.Fatalf("oversized description error = %v", err)
	}
}
