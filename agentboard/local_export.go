package agentboard

// Full-content export for a live local message board.
//
// Rust parity: codex-rs/message-board/src/local/export.rs (#65792). The
// channel catalog is fixed by the first read, while post pages release their
// SQLite rows between batches so writers can continue. Posts added to one of
// the selected channels may therefore appear in a later page.

import (
	"context"
	"encoding/json"
	"errors"
)

// StoredPost is one complete persisted post, including the original text.
type StoredPost struct {
	Metadata PostMetadata `json:"metadata"`
	Text     string       `json:"text"`
}

// ExportedChannel is a channel and all of its posts in newest-first order.
type ExportedChannel struct {
	Name        string
	Description *string
	Posts       []StoredPost
}

// Export collects the board's selected channels and full post bodies. Empty
// channels are retained and channels are returned in name order.
func (b *LocalAgentMessageBoard) Export(ctx context.Context, caller string) ([]ExportedChannel, error) {
	if b == nil || b.db == nil || b.host == nil {
		return nil, errors.New("message board is unavailable")
	}
	if _, err := b.host.AgentPath(ctx, caller); err != nil {
		return nil, err
	}
	rows, err := b.db.QueryContext(ctx,
		"SELECT name, description FROM channels WHERE board=? ORDER BY name ASC",
		b.identity,
	)
	if err != nil {
		return nil, err
	}
	channels := make([]ExportedChannel, 0)
	index := map[string]int{}
	for rows.Next() {
		var channel ExportedChannel
		if err := rows.Scan(&channel.Name, &channel.Description); err != nil {
			_ = rows.Close()
			return nil, err
		}
		channel.Posts = []StoredPost{}
		index[channel.Name] = len(channels)
		channels = append(channels, channel)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	beforeTimestamp, beforeSeq := int64(^uint64(0)>>1), int64(^uint64(0)>>1)
	for {
		page, err := b.db.QueryContext(ctx,
			"SELECT timestamp, seq, payload FROM posts WHERE board=? AND (timestamp < ? OR (timestamp = ? AND seq < ?)) ORDER BY timestamp DESC, seq DESC LIMIT ?",
			b.identity, beforeTimestamp, beforeTimestamp, beforeSeq, DefaultPageLimit,
		)
		if err != nil {
			return nil, err
		}
		count := 0
		for page.Next() {
			var timestamp, seq int64
			var payload string
			if err := page.Scan(&timestamp, &seq, &payload); err != nil {
				_ = page.Close()
				return nil, err
			}
			beforeTimestamp, beforeSeq = timestamp, seq
			var post storedPost
			if err := json.Unmarshal([]byte(payload), &post); err != nil {
				_ = page.Close()
				return nil, err
			}
			if channel, ok := index[post.Metadata.ChannelName]; ok {
				channels[channel].Posts = append(channels[channel].Posts, StoredPost(post))
			}
			count++
		}
		if err := page.Close(); err != nil {
			return nil, err
		}
		if err := page.Err(); err != nil {
			return nil, err
		}
		if count < DefaultPageLimit {
			break
		}
	}
	return channels, nil
}
