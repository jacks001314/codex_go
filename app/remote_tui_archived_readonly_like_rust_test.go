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

	"codex_go/appserver"
	appserverdaemon "codex_go/appserverdaemon"
	"codex_go/cli"

	"github.com/coder/websocket"
)

// Rust #66360: only the server's archived-session guidance for the requested
// thread counts as the archived restriction.
func TestRemoteTUIArchivedSessionErrorDetection(t *testing.T) {
	guidance := errors.New("invalid request: session thread-1 is archived. Run `codex unarchive thread-1` to unarchive it first.")
	if !remoteTUIArchivedSessionError(guidance, "thread-1") {
		t.Fatal("the archived guidance must be recognized")
	}
	if remoteTUIArchivedSessionError(guidance, "thread-2") {
		t.Fatal("guidance for another thread must not open this one read-only")
	}
	if remoteTUIArchivedSessionError(errors.New("thread not found"), "thread-1") {
		t.Fatal("unrelated errors must propagate")
	}
	if remoteTUIArchivedSessionError(nil, "thread-1") {
		t.Fatal("a successful resume is not an archived restriction")
	}
}

// Rust #66360: a navigation the server rejects as archived opens the frozen
// history through the archived read-only view, where U restores and resumes it.
func TestInteractiveRemoteSwitchAgentThreadOpensArchivedReadOnlyLikeRust(t *testing.T) {
	ctx := context.Background()
	serverErrs := make(chan error, 4)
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
				if websocket.CloseStatus(err) == websocket.StatusNormalClosure || errors.Is(err, context.Canceled) {
					return
				}
				remoteTUITestSendErr(serverErrs, err)
				return
			}
			switch req.Method {
			case string(appserver.MethodInitialize):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			case string(appserver.MethodThreadRead):
				var params appserver.ThreadReadParams
				if err := json.Unmarshal(req.Params, &params); err != nil {
					remoteTUITestSendErr(serverErrs, err)
					return
				}
				thread := remoteAgentTestThread(params.ThreadID, "", "", "", "notLoaded", nil, []any{})
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"thread": thread}})
			case string(appserver.MethodThreadResume):
				remoteTUITestWrite(ctx, conn, map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error": map[string]any{
						"code":    -32600,
						"message": "session thread-archived is archived. Run `codex unarchive thread-archived` to unarchive it first.",
					},
				})
			default:
				remoteTUITestSendErr(serverErrs, fmt.Errorf("unexpected method %s", req.Method))
				return
			}
		}
	}))
	defer server.Close()

	endpoint := appserverdaemon.NewWebSocketEndpoint("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	response, err := interactiveRemoteSwitchAgentThread(ctx, endpoint, &cli.RootOptions{Shared: cli.SharedOptions{CWD: remoteResumeTestCWD}}, "thread-archived")
	if err != nil {
		t.Fatalf("switch error = %v", err)
	}
	if !response.ReadOnly || !response.Entry.Archived {
		t.Fatalf("switch response = %#v, want the archived read-only view", response)
	}
	select {
	case serverErr := <-serverErrs:
		t.Fatalf("server error = %v", serverErr)
	default:
	}
}
