package agentboard

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Rust #65792: export retains empty channel descriptions and complete bodies,
// sorts channel names, and pages posts newest-first with seq breaking timestamp
// ties. A read-only handle is sufficient.
func TestLocalBoardExportGroupsCompletePostsAcrossPagesLikeRust(t *testing.T) {
	host, root, _, _ := testTree(t)
	sqlite := openBoardSqliteConfig(t)
	board := openLocalBoard(t, sqlite, root, host)
	defer board.Close()
	for i := 20; i >= 0; i-- {
		name := fmt.Sprintf("release-%02d", i)
		if err := board.UpsertChannel(context.Background(), root, UpsertChannelRequest{
			ChannelName: name,
			Description: "Policy for " + name,
		}); err != nil {
			t.Fatalf("UpsertChannel(%q): %v", name, err)
		}
	}
	long := strings.Repeat("x", 20_001)
	for i := 0; i < 21; i++ {
		name := fmt.Sprintf("release-%02d", i)
		for phase := 0; phase < 2; phase++ {
			text := fmt.Sprintf("phase-%d for %s", phase, name)
			if i == 0 && phase == 0 {
				text = long
			}
			if _, err := board.Append(context.Background(), root, AppendRequest{
				RequestID:   fmt.Sprintf("%s:%d", name, phase),
				Destination: PostDestination{Kind: "channel", Name: name},
				Text:        text,
			}); err != nil {
				t.Fatalf("Append(%q, %d): %v", name, phase, err)
			}
		}
	}
	// Force every post onto the same timestamp so sequence order spans more
	// than two export pages and is the only ordering discriminator.
	if _, err := board.db.ExecContext(context.Background(), "UPDATE posts SET timestamp=1 WHERE board=?", root); err != nil {
		t.Fatalf("tie post timestamps: %v", err)
	}
	readOnly, err := NewLocalBoard(sqlite, root).ReadOnly().Open(context.Background(), host)
	if err != nil {
		t.Fatalf("open read-only board: %v", err)
	}
	t.Cleanup(readOnly.Close)
	exported, err := readOnly.Export(context.Background(), root)
	if err != nil {
		t.Fatalf("Export(): %v", err)
	}
	if len(exported) != 21 {
		t.Fatalf("channels = %d, want 21", len(exported))
	}
	for i, channel := range exported {
		wantName := fmt.Sprintf("release-%02d", i)
		if channel.Name != wantName || channel.Description == nil || *channel.Description != "Policy for "+wantName {
			t.Fatalf("channel[%d] = %#v", i, channel)
		}
		if len(channel.Posts) != 2 || channel.Posts[0].Text != fmt.Sprintf("phase-1 for %s", wantName) {
			t.Fatalf("posts for %s = %#v", wantName, channel.Posts)
		}
	}
	if exported[0].Posts[1].Text != long {
		t.Fatalf("full post bytes = %d, want %d", len(exported[0].Posts[1].Text), len(long))
	}
}
