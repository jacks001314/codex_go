package appserver

// Guardian message-board export for user-requested feedback.
//
// Rust parity: codex-rs/ext/guardian-v3/src/feedback.rs and app-server
// feedback_processor.rs (#65797). Collection only happens after the caller has
// opted into logs. A subagent resolves to the live board shared by its root.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"codex_go/agentboard"
)

type guardianFeedbackBoard struct {
	Type         string                         `json:"type"`
	RootThreadID string                         `json:"root_thread_id"`
	Shadow       bool                           `json:"shadow"`
	Channels     []guardianFeedbackBoardChannel `json:"channels"`
}

type guardianFeedbackBoardChannel struct {
	Name        string                      `json:"name"`
	Description *string                     `json:"description"`
	Posts       []guardianFeedbackBoardPost `json:"posts"`
}

type guardianFeedbackBoardPost struct {
	MessageID string          `json:"message_id"`
	CreatedAt string          `json:"created_at"`
	Evidence  json.RawMessage `json:"evidence"`
}

func (r *RuntimeRouter) guardianFeedbackBoardAttachment(threadID string) (*FeedbackAttachment, error) {
	if r == nil || r.guardianV3Host == nil {
		return nil, nil
	}
	root := r.guardianV3RootForThread(threadID)
	if root == "" {
		return nil, nil
	}
	live, ok := r.guardianV3Host.Root(root)
	if !ok || live == nil {
		return nil, nil
	}
	board, ok := live.Board().(*agentboard.LocalAgentMessageBoard)
	if !ok || board == nil {
		return nil, nil
	}
	channels, err := board.Export(context.Background(), root)
	if err != nil {
		return nil, err
	}
	payload := guardianFeedbackBoard{
		Type:         "board",
		RootThreadID: root,
		Shadow:       false,
		Channels:     make([]guardianFeedbackBoardChannel, 0, len(channels)),
	}
	for _, channel := range channels {
		exported := guardianFeedbackBoardChannel{
			Name:        channel.Name,
			Description: cloneStringPtrAppserver(channel.Description),
			Posts:       make([]guardianFeedbackBoardPost, 0, len(channel.Posts)),
		}
		for _, post := range channel.Posts {
			evidence := json.RawMessage(strings.TrimSpace(post.Text))
			if len(evidence) == 0 || !json.Valid(evidence) {
				return nil, fmt.Errorf("Guardian board post %q contains invalid evidence JSON", post.Metadata.MessageID)
			}
			exported.Posts = append(exported.Posts, guardianFeedbackBoardPost{
				MessageID: post.Metadata.MessageID,
				CreatedAt: post.Metadata.CreatedAt.UTC().Format("2006-01-02T15:04:05.999999999-07:00"),
				Evidence:  evidence,
			})
		}
		payload.Channels = append(payload.Channels, exported)
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return nil, errors.New("failed to encode Guardian board for feedback: " + err.Error())
	}
	return &FeedbackAttachment{
		Filename:    FeedbackGuardianMessageBoardAttachmentFilename,
		ContentType: "application/json",
		Buffer:      encoded,
	}, nil
}
