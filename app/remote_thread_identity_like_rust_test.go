package app

// Rust #65190: a read or resume promises one specific thread. Two backends can
// hand out the same thread ID, so a payload naming another thread must be
// refused before its history is hydrated or this conversation's settings are
// applied to it.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"
	"codex_go/cloudbackend"
	"codex_go/cloudclient"
	codextui "codex_go/tui"
)

// TestRemoteThreadReadRejectsMismatchedThreadIDLikeRust pins the read half: the
// payload has to name the requested thread, and a matching payload still reads.
func TestRemoteThreadReadRejectsMismatchedThreadIDLikeRust(t *testing.T) {
	const requested = "requested-thread"
	cases := []struct {
		name    string
		returns string
		wantErr bool
	}{
		{name: "another backend's thread", returns: "other-backend-thread", wantErr: true},
		{name: "same thread", returns: requested},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			transport := newScriptedAppServerTransport(func(request scriptedAppServerRequest, reply func(map[string]any)) {
				if request.Method != string(appserver.MethodThreadRead) {
					reply(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32601, "message": "unexpected method " + request.Method}})
					return
				}
				reply(map[string]any{
					"jsonrpc": "2.0",
					"id":      request.ID,
					"result":  map[string]any{"thread": map[string]any{"id": testCase.returns}},
				})
			})
			client := &remoteAppServerTUIClient{transport: transport}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			thread, err := remoteTUIReadThread(ctx, client, requested, true)
			if testCase.wantErr {
				if err == nil || !strings.Contains(err.Error(), "different thread") {
					t.Fatalf("thread/read error = %v, want a different-thread rejection", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("thread/read error = %v", err)
			}
			if thread == nil || thread.ID != requested {
				t.Fatalf("thread = %#v, want the requested thread", thread)
			}
		})
	}
}

// TestRemoteResumeRejectsMismatchedThreadBeforeHydratingHistoryLikeRust drives
// the TUI resume handler: the rejected payload never reaches history hydration,
// so the displayed conversation, draft, and approval override stay untouched.
func TestRemoteResumeRejectsMismatchedThreadBeforeHydratingHistoryLikeRust(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const requested = "requested-thread"
	requests := make(chan remoteTUITestRequest, 16)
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
				return
			}
			requests <- req
			switch req.Method {
			case string(appserver.MethodInitialize):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			case string(appserver.MethodThreadRead):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
					"thread": map[string]any{"id": requested},
				}})
			case string(appserver.MethodThreadResume):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
					"thread": map[string]any{
						"id":    "other-backend-thread",
						"turns": []any{map[string]any{"id": "intruder-turn", "status": "completed", "items": []any{}}},
					},
				}})
			default:
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer server.Close()

	endpoint := appserverdaemon.NewWebSocketEndpoint("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	backendID := codextui.NewBackendID()
	handler := interactiveRemoteResumeSessionHandlerWithHistory(ctx, endpoint, &cli.RootOptions{Shared: cli.SharedOptions{CWD: remoteResumeTestCWD}}, backendID, &interactiveHistoryRegistry{threads: map[string]*interactiveHistoryState{}})
	_, err := handler(codextui.SessionSelection{
		Kind:   codextui.SessionSelectionResume,
		Target: codextui.SessionTarget{BackendID: backendID, ThreadID: requested},
	})
	if err == nil || !strings.Contains(err.Error(), "different thread") {
		t.Fatalf("resume error = %v, want a different-thread rejection", err)
	}
	remoteTUITestAssertMethods(t, requests, []appserver.Method{
		appserver.MethodInitialize,
		appserver.MethodThreadRead,
		appserver.MethodThreadResume,
	})
	select {
	case serverErr := <-serverErrs:
		t.Fatalf("test server error: %v", serverErr)
	default:
	}
}

// TestCloudResumeDiscardsMismatchedThreadLikeRust pins the Cloud branch: the
// prepared attachment is already subscribed on the server, so a mismatched
// payload is released instead of having that thread's history loaded.
func TestCloudResumeDiscardsMismatchedThreadLikeRust(t *testing.T) {
	source := &mismatchedCloudSource{}
	backend := cloudbackend.Connect(context.Background(), source, nil)
	t.Cleanup(backend.Close)
	transport := newCloudAppServerTransport(context.Background(), backend)
	t.Cleanup(transport.close)
	client := &remoteAppServerTUIClient{
		transport:        transport,
		threadParamsMode: ThreadParamsModeCloud,
		root:             &cli.RootOptions{Remote: "cloud"},
	}

	_, err := remoteTUIResumeThreadForNavigation(context.Background(), client, appserver.ThreadResumeParams{ThreadID: "requested-thread"})
	if err == nil || !strings.Contains(err.Error(), "different thread") {
		t.Fatalf("Cloud resume error = %v, want a different-thread rejection", err)
	}
	if source.turnReads != 0 {
		t.Fatalf("Cloud history reads = %d, want none before the payload is validated", source.turnReads)
	}
}

// TestRemoteThreadStartAcceptsServerAssignedThreadIDLikeRust pins the asymmetry
// Rust's own regression test names: only read and resume promise an ID, so a
// start keeps the thread the server created.
func TestRemoteThreadStartAcceptsServerAssignedThreadIDLikeRust(t *testing.T) {
	const assigned = "server-assigned-thread"
	transport := newScriptedAppServerTransport(func(request scriptedAppServerRequest, reply func(map[string]any)) {
		if request.Method != string(appserver.MethodThreadStart) {
			reply(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{}})
			return
		}
		reply(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"thread": map[string]any{"id": assigned}}})
	})
	state := codextui.NewState(nil)
	client := &remoteAppServerTUIClient{transport: transport, state: state}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	threadID, err := client.startThread(ctx, &cli.RootOptions{}, state)
	if err != nil {
		t.Fatalf("startThread: %v", err)
	}
	if threadID != assigned {
		t.Fatalf("threadID = %q, want the server-assigned id %q", threadID, assigned)
	}
}

// mismatchedCloudSource prepares a Cloud attachment for a different thread than
// the one the TUI asked for and counts any history read.
type mismatchedCloudSource struct {
	preparedCloudSource
	turnReads int
}

func (f *mismatchedCloudSource) Activate(context.Context, string) (*cloudclient.ThreadActivation, error) {
	return &cloudclient.ThreadActivation{
		Thread:         cloudclient.ThreadSnapshot{ID: "other-backend-thread", Status: map[string]any{"type": "idle"}},
		Model:          "gpt-5",
		ModelProvider:  "openai",
		CWD:            "/repo",
		ApprovalPolicy: "on-request",
	}, nil
}

func (f *mismatchedCloudSource) ListTurns(_ context.Context, request cloudclient.ListTurnsRequest) (cloudclient.HistoryPage[cloudclient.HistoryTurn], error) {
	f.turnReads++
	return cloudclient.HistoryPage[cloudclient.HistoryTurn]{ThreadID: request.ThreadID}, nil
}

// remoteTUITestAssertMethods drains the requests a scripted server saw and
// requires exactly the expected method order.
func remoteTUITestAssertMethods(t *testing.T, requests <-chan remoteTUITestRequest, want []appserver.Method) {
	t.Helper()
	got := make([]string, 0, len(want)+1)
	for index := 0; index <= len(want); index++ {
		select {
		case request := <-requests:
			got = append(got, request.Method)
			continue
		case <-time.After(200 * time.Millisecond):
		}
		break
	}
	if len(got) != len(want) {
		t.Fatalf("requests = %#v, want exactly %#v", got, want)
	}
	for index, method := range want {
		if got[index] != string(method) {
			t.Fatalf("request %d = %q, want %q (all %#v)", index, got[index], method, got)
		}
	}
}
