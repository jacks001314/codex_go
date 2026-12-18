package app

import (
	"context"
	"errors"
	"strings"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/session"
	codextea "codex_go/tui/tea"
)

const (
	transcriptExportNoConversation = "No active conversation to export."
	transcriptExportNoContent      = "No conversation content to export."
	transcriptExportIncomplete     = "some messages may be missing. Try /export again."
)

// IncompleteTranscriptExportError means paginated history contained a gap and a
// legacy full read could not prove every turn complete. Export must not replace
// or copy a partial transcript in this case (Rust #68976).
type IncompleteTranscriptExportError struct{}

func (IncompleteTranscriptExportError) Error() string { return transcriptExportIncomplete }

// interactiveRemoteTranscriptExportHandler renders the active conversation as
// Markdown for /export against the app server (Rust transcript_export.rs).
func interactiveRemoteTranscriptExportHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, showRawReasoning bool) codextea.TranscriptExportFunc {
	return func(threadID string) (string, error) {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return "", errors.New(transcriptExportNoConversation)
		}
		client, err := openRemoteSessionClient(ctx, endpoint)
		if err != nil {
			return "", err
		}
		defer client.close()
		return loadExportTranscriptRemote(ctx, client, threadID, showRawReasoning)
	}
}

// loadExportTranscriptRemote mirrors Rust AppServerSession's Export hydration.
// Paginated history is read as complete turn pages and must finish without a
// gap. A legacy full read is only a compatibility fallback for servers that do
// not support pagination, or a complete snapshot after a partial paginated
// read. The metadata-only read is never exported as conversation content.
func loadExportTranscriptRemote(ctx context.Context, client *remoteAppServerTUIClient, threadID string, showRawReasoning bool) (string, error) {
	metadata, err := remoteTUIReadThread(ctx, client, threadID, false)
	if err != nil {
		return "", err
	}
	if metadata.HistoryMode == appserver.ThreadHistoryPaginated {
		markdown, pageErr := exportPaginatedHistoryRemote(ctx, client, metadata.ID, showRawReasoning)
		if pageErr == nil {
			return markdown, nil
		}
		if !isHistoryPaginationUnsupported(pageErr) {
			return "", pageErr
		}
		legacy, legacyErr := remoteTUIReadThread(ctx, client, threadID, true)
		if legacyErr != nil || len(legacy.Turns) == 0 || !turnsHaveFullItems(legacy.Turns) {
			return "", IncompleteTranscriptExportError{}
		}
		markdown = transcriptExportMarkdown(legacy.Turns, showRawReasoning)
		if markdown == "" {
			return "", errors.New(transcriptExportNoContent)
		}
		return markdown, nil
	}
	thread, err := remoteTUIReadThread(ctx, client, threadID, true)
	if err != nil {
		return "", err
	}
	markdown := transcriptExportMarkdown(thread.Turns, showRawReasoning)
	if markdown == "" {
		return "", errors.New(transcriptExportNoContent)
	}
	return markdown, nil
}

func exportPaginatedHistoryRemote(ctx context.Context, client *remoteAppServerTUIClient, threadID string, showRawReasoning bool) (string, error) {
	seenTurns := map[string]bool{}
	seenCursors := map[string]bool{}
	var turns []appserver.Turn
	var cursor *string
	finished := false
	for pageCount := 0; pageCount < 10000; pageCount++ {
		var page appserver.TurnsPage
		params := appserver.ThreadTurnsListParams{
			ThreadID: threadID, Cursor: cursor,
			SortDirection: appserver.SortDesc, ItemsView: appserver.TurnItemsFull,
		}
		if err := remoteSessionRequest(ctx, client, appserver.MethodThreadTurnsList, params, &page); err != nil {
			return "", err
		}
		for _, turn := range page.Data {
			id := strings.TrimSpace(turn.ID)
			if id == "" || turn.ItemsView != appserver.TurnItemsFull {
				return "", IncompleteTranscriptExportError{}
			}
			if seenTurns[id] {
				continue
			}
			seenTurns[id] = true
			turns = append(turns, turn)
		}
		if page.NextCursor == nil || strings.TrimSpace(*page.NextCursor) == "" {
			finished = true
			break
		}
		next := strings.TrimSpace(*page.NextCursor)
		if seenCursors[next] {
			return "", IncompleteTranscriptExportError{}
		}
		seenCursors[next] = true
		cursor = &next
	}
	if !finished {
		return "", IncompleteTranscriptExportError{}
	}
	for left, right := 0, len(turns)-1; left < right; left, right = left+1, right-1 {
		turns[left], turns[right] = turns[right], turns[left]
	}
	markdown := transcriptExportMarkdown(turns, showRawReasoning)
	if markdown == "" {
		return "", errors.New(transcriptExportNoContent)
	}
	return markdown, nil
}

func turnsHaveFullItems(turns []appserver.Turn) bool {
	for _, turn := range turns {
		if turn.ItemsView != appserver.TurnItemsFull {
			return false
		}
	}
	return true
}

func isHistoryPaginationUnsupported(err error) bool {
	if err == nil {
		return false
	}
	var rpc *remoteRPCError
	if !errors.As(err, &rpc) {
		return false
	}
	if rpc.Code == appserver.JSONRPCMethodNotFoundErrorCode {
		return true
	}
	if rpc.Code != appserver.JSONRPCInvalidRequestErrorCode && rpc.Code != appserver.JSONRPCInvalidParamsErrorCode {
		return false
	}
	message := strings.ToLower(rpc.Message)
	for _, field := range []string{
		"historymode", "history mode", "excludeturns", "exclude turns",
		"thread/turns/list", "thread/items/list",
	} {
		if strings.Contains(message, field) {
			return true
		}
	}
	if !strings.Contains(message, "paginated") {
		return false
	}
	for _, variant := range []string{"unknown variant", "unsupported variant", "invalid enum"} {
		if strings.Contains(message, variant) {
			return true
		}
	}
	return false
}

func interactiveTranscriptExportHandler(showRawReasoning bool) codextea.TranscriptExportFunc {
	return func(threadID string) (string, error) {
		threadID = strings.TrimSpace(threadID)
		if threadID == "" {
			return "", errors.New(transcriptExportNoConversation)
		}
		store := newSessionStore()
		record, err := store.Read(session.ThreadID(threadID), true, false)
		if err != nil {
			return "", err
		}
		if record == nil {
			return "", errors.New("thread/read returned no thread")
		}
		paginated := strings.EqualFold(strings.TrimSpace(record.Metadata.HistoryMode), string(appserver.ThreadHistoryPaginated))
		thread, err := localThreadReadTurns(store, threadID)
		if err != nil {
			if paginated && strings.Contains(strings.ToLower(err.Error()), "repeated cursor") {
				return "", IncompleteTranscriptExportError{}
			}
			return "", err
		}
		if paginated && len(thread.Turns) > 0 && !turnsHaveFullItems(thread.Turns) {
			return "", IncompleteTranscriptExportError{}
		}
		markdown := transcriptExportMarkdown(thread.Turns, showRawReasoning)
		if markdown == "" {
			return "", errors.New(transcriptExportNoContent)
		}
		return markdown, nil
	}
}

// transcriptExportMarkdown renders the persisted turns as the complete Markdown
// transcript Rust produces: a header plus User/Assistant/Plan/Reasoning sections
// and indented Activity lines, skipping hidden review prompts and the review
// markers themselves (transcript_export.rs render_markdown_transcript /
// visible_export_items). It returns "" when there is nothing to export.
func transcriptExportMarkdown(turns []appserver.Turn, showRawReasoning bool) string {
	var builder strings.Builder
	builder.WriteString("# Codex conversation\n")
	reviewMode := false
	for _, turn := range turns {
		for _, item := range turn.Items {
			switch remoteTUINormalizedThreadItemType(item.Type) {
			case "enteredreviewmode":
				reviewMode = true
				continue
			case "exitedreviewmode":
				reviewMode = false
				continue
			}
			if reviewMode || remoteTUIThreadItemIsReviewUserMessage(item) {
				continue
			}
			heading, text, indent, ok := transcriptExportSection(item, showRawReasoning)
			if !ok || strings.TrimSpace(text) == "" {
				continue
			}
			builder.WriteString("\n## ")
			builder.WriteString(heading)
			builder.WriteString("\n\n")
			for _, line := range strings.Split(strings.TrimRight(text, "\r\n"), "\n") {
				if indent {
					builder.WriteString("    ")
				}
				builder.WriteString(line)
				builder.WriteByte('\n')
			}
		}
	}
	if builder.String() == "# Codex conversation\n" {
		return ""
	}
	return builder.String()
}

// transcriptExportSection maps one persisted item to its Markdown heading and
// body, mirroring Rust's per-cell heading choice. A reasoning item follows
// thread_transcript.rs: the summary projection is retained and the enabled raw
// reasoning is appended when show_raw_agent_reasoning is visible and the item
// carries raw content (#46711).
func transcriptExportSection(item appserver.ThreadItem, showRawReasoning bool) (heading string, text string, indent bool, ok bool) {
	switch remoteTUINormalizedThreadItemType(item.Type) {
	case "usermessage":
		return "User", remoteTUIThreadItemUserText(item), false, true
	case "agentmessage", "assistantmessage":
		return "Assistant", strings.TrimSpace(item.Text), false, true
	case "plan":
		return "Plan", strings.TrimSpace(item.Text), false, true
	case "reasoning":
		return "Reasoning", transcriptExportReasoningText(item, showRawReasoning), false, true
	default:
		text := strings.TrimSpace(item.Text)
		if text == "" {
			text = remoteTUIThreadItemToolText(item)
		}
		return "Activity", text, true, true
	}
}

// transcriptExportReasoningText mirrors thread_transcript.rs's reasoning item
// arm: the enabled raw content is appended to the split summary (separated by a
// blank line) when raw reasoning is visible and the item has content, otherwise
// the summary's renderable body is used. Rust's export renders the same cell
// markdown source (ReasoningSummaryCell::markdown_source, #46711).
func transcriptExportReasoningText(item appserver.ThreadItem, showRawReasoning bool) string {
	summary, _ := reasoningBlockVariants(
		remoteTUIThreadItemReasoningSummaryParts(item),
		nil,
		remoteTUIThreadItemReasoningText(item),
	)
	contentParts := remoteTUIThreadItemReasoningContentParts(item)
	if showRawReasoning && len(contentParts) > 0 {
		rawContent := strings.Join(contentParts, "\n\n")
		if summary != "" {
			return summary + "\n\n" + rawContent
		}
		return rawContent
	}
	return summary
}
