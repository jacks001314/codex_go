package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"
	codextui "codex_go/tui"
)

// TestInteractiveRemoteResumePagesPaginatedHistoryLikeRust freezes Rust's
// bounded app-server resume contract. The daemon returns metadata only from
// thread/resume, then the client hydrates five turn shells and at most one
// hundred recent items instead of materializing the complete rollout.
func TestInteractiveRemoteResumePagesPaginatedHistoryLikeRust(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const threadID = "thread-paginated"
	requests := make(chan remoteTUITestRequest, 12)
	serverErrs := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			remoteTUITestSendErr(serverErrs, err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			req, err := remoteTUITestReadRequest(ctx, conn)
			if err != nil {
				if websocket.CloseStatus(err) == websocket.StatusNormalClosure || websocket.CloseStatus(err) == websocket.StatusGoingAway || errors.Is(err, context.Canceled) {
					return
				}
				remoteTUITestSendErr(serverErrs, err)
				return
			}
			requests <- req
			switch req.Method {
			case string(appserver.MethodInitialize):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			case string(appserver.MethodThreadRead):
				thread := remoteSessionTestThread(threadID, "paginated", false, 0)
				thread["historyMode"] = string(appserver.ThreadHistoryPaginated)
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"thread": thread}})
			case string(appserver.MethodThreadResume):
				var params appserver.ThreadResumeParams
				if err := json.Unmarshal(req.Params, &params); err != nil || params.ThreadID != threadID || !params.ExcludeTurns {
					remoteTUITestSendErr(serverErrs, fmt.Errorf("thread/resume params = %#v, error = %v", params, err))
					return
				}
				thread := remoteSessionTestThread(threadID, "paginated", false, 0)
				thread["historyMode"] = string(appserver.ThreadHistoryPaginated)
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"thread": thread}})
			case string(appserver.MethodThreadTurnsList):
				var params appserver.ThreadTurnsListParams
				if err := json.Unmarshal(req.Params, &params); err != nil || params.ThreadID != threadID || params.Limit == nil || *params.Limit != interactiveInitialHistoryTurnLimit || params.SortDirection != appserver.SortDesc || params.ItemsView != appserver.TurnItemsNotLoaded {
					remoteTUITestSendErr(serverErrs, fmt.Errorf("thread/turns/list params = %#v, error = %v", params, err))
					return
				}
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
					"data":       []any{map[string]any{"id": "turn-1", "status": "completed", "items": []any{}, "itemsView": "notLoaded"}},
					"nextCursor": nil,
				}})
			case string(appserver.MethodThreadItemsList):
				var params appserver.ThreadItemsListParams
				if err := json.Unmarshal(req.Params, &params); err != nil || params.ThreadID != threadID || params.Cursor != nil || params.Limit == nil || *params.Limit != interactiveHistoryItemPageLimit || params.SortDirection != appserver.SortDesc {
					remoteTUITestSendErr(serverErrs, fmt.Errorf("thread/items/list params = %#v, error = %v", params, err))
					return
				}
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
					"data": []any{
						map[string]any{"turnId": "turn-1", "item": map[string]any{"id": "agent-1", "type": "agentMessage", "text": "answer"}},
						map[string]any{"turnId": "turn-1", "item": map[string]any{"id": "user-1", "type": "userMessage", "text": "prompt"}},
					},
					"nextCursor": "items-page-2",
				}})
				return
			default:
				remoteTUITestSendErr(serverErrs, fmt.Errorf("unexpected method %s", req.Method))
				return
			}
		}
	}))
	defer server.Close()

	endpoint := appserverdaemon.NewWebSocketEndpoint("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	backendID := codextui.NewBackendID()
	registry := &interactiveHistoryRegistry{threads: map[string]*interactiveHistoryState{}}
	handler := interactiveRemoteResumeSessionHandlerWithHistory(ctx, endpoint, &cli.RootOptions{Shared: cli.SharedOptions{CWD: remoteResumeTestCWD}}, backendID, registry)
	response, err := handler(codextui.SessionSelection{
		Kind:   codextui.SessionSelectionResume,
		Target: codextui.SessionTarget{BackendID: backendID, ThreadID: threadID},
	})
	if err != nil {
		t.Fatalf("resume session error = %v", err)
	}
	if !response.HasOlderHistory || response.OlderHistoryCursor != "items-page-2" {
		t.Fatalf("resume cursor = %q older = %v", response.OlderHistoryCursor, response.HasOlderHistory)
	}
	if len(response.Messages) != 2 {
		t.Fatalf("resume messages = %d, want the bounded prompt and answer", len(response.Messages))
	}
	for index, want := range []appserver.Method{
		appserver.MethodInitialize,
		appserver.MethodThreadRead,
		appserver.MethodThreadResume,
		appserver.MethodThreadTurnsList,
		appserver.MethodThreadItemsList,
	} {
		if got := remoteTUITestReadCapturedRequest(t, requests); got.Method != string(want) {
			t.Fatalf("request %d = %q, want %q", index, got.Method, want)
		}
	}
	select {
	case err := <-serverErrs:
		t.Fatalf("server error: %v", err)
	default:
	}
}
