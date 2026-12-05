package appserver

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/agent"
	"codex_go/agentboard"
	"codex_go/session"
	"codex_go/state"
)

// Rust #65797: reports that include logs attach the live Guardian board with
// full parsed evidence. Reports without log consent omit it.
func TestFeedbackSaveAttachesLiveGuardianBoardWithLogsLikeRust(t *testing.T) {
	home := t.TempDir()
	const root = "guardian-feedback-root"
	const child = "guardian-feedback-child"
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	router := newFeedbackSaveRuntime(t, home, &session.Record{
		ID: root, SessionID: root, CreatedAt: now, UpdatedAt: now,
		Metadata: session.Metadata{CWD: home, AgentPath: "/root"},
	})
	if err := router.services.ThreadRouter.store.Save(&session.Record{
		ID: child, SessionID: root, ParentThreadID: root, CreatedAt: now, UpdatedAt: now,
		Metadata: session.Metadata{CWD: home, AgentPath: "/root/worker", AgentDepth: 1},
	}); err != nil {
		t.Fatalf("save child: %v", err)
	}
	sqlite, err := state.NewSqliteConfig(filepath.Join(home, "board"))
	if err != nil {
		t.Fatal(err)
	}
	board, err := agentboard.NewGuardianLocalBoard(sqlite, root).ReadWrite().Open(
		context.Background(),
		stubMessageBoardHost{members: map[string]agent.AgentPath{root: agent.AgentPathRoot}},
	)
	if err != nil {
		t.Fatalf("open Guardian board: %v", err)
	}
	defer board.Close()
	if err := board.UpsertChannel(context.Background(), root, agentboard.UpsertChannelRequest{
		ChannelName: "release", Description: "Release evidence",
	}); err != nil {
		t.Fatalf("upsert channel: %v", err)
	}
	post, err := board.Append(context.Background(), root, agentboard.AppendRequest{
		RequestID:   "evidence-1",
		Destination: agentboard.PostDestination{Kind: "channel", Name: "release"},
		Text:        `{"decision":"ship","risk":"reviewed"}`,
	})
	if err != nil {
		t.Fatalf("append evidence: %v", err)
	}
	router.guardianV3Host.mu.Lock()
	router.guardianV3Host.roots[root] = &guardianV3Root{root: root, board: board}
	router.guardianV3Host.mu.Unlock()
	defer func() {
		router.guardianV3Host.mu.Lock()
		delete(router.guardianV3Host.roots, root)
		router.guardianV3Host.mu.Unlock()
	}()

	withLogs := filepath.Join(t.TempDir(), "with-logs.zip")
	response := feedbackSaveRequest(t, router, 1, FeedbackSaveParams{
		FeedbackUploadParams: FeedbackUploadParams{
			Classification: "bug", ThreadID: stringPointerAppserver(child), IncludeLogs: true,
		},
		SavePath: withLogs,
	})
	if response.Error != nil {
		t.Fatalf("feedback/save with logs error = %+v", response.Error)
	}
	entries := readFeedbackArchive(t, withLogs)
	var encoded []byte
	for name, contents := range entries {
		if strings.HasSuffix(name, "/"+FeedbackGuardianMessageBoardAttachmentFilename) {
			encoded = contents
			break
		}
	}
	if encoded == nil {
		t.Fatalf("Guardian board missing from %#v", entries)
	}
	var exported struct {
		Type         string `json:"type"`
		RootThreadID string `json:"root_thread_id"`
		Shadow       bool   `json:"shadow"`
		Channels     []struct {
			Name        string  `json:"name"`
			Description *string `json:"description"`
			Posts       []struct {
				MessageID string         `json:"message_id"`
				Evidence  map[string]any `json:"evidence"`
			} `json:"posts"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(encoded, &exported); err != nil {
		t.Fatalf("decode Guardian board: %v\n%s", err, encoded)
	}
	if exported.Type != "board" || exported.RootThreadID != root || exported.Shadow ||
		len(exported.Channels) != 1 || exported.Channels[0].Name != "release" ||
		exported.Channels[0].Description == nil || *exported.Channels[0].Description != "Release evidence" ||
		len(exported.Channels[0].Posts) != 1 || exported.Channels[0].Posts[0].MessageID != post.MessageID ||
		exported.Channels[0].Posts[0].Evidence["decision"] != "ship" {
		t.Fatalf("Guardian board = %#v", exported)
	}

	withoutLogs := filepath.Join(t.TempDir(), "without-logs.zip")
	response = feedbackSaveRequest(t, router, 2, FeedbackSaveParams{
		FeedbackUploadParams: FeedbackUploadParams{
			Classification: "bug", ThreadID: stringPointerAppserver(child), IncludeLogs: false,
		},
		SavePath: withoutLogs,
	})
	if response.Error != nil {
		t.Fatalf("feedback/save without logs error = %+v", response.Error)
	}
	for name := range readFeedbackArchive(t, withoutLogs) {
		if strings.HasSuffix(name, "/"+FeedbackGuardianMessageBoardAttachmentFilename) {
			t.Fatal("Guardian board attached without log consent")
		}
	}
}
