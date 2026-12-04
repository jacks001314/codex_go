package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"

	"github.com/coder/websocket"
)

// Mirrors Rust #65563: with `codex agents`, `--approve-for-me` applies
// throughout the overview session, so every session the command center starts
// carries the auto-review preset instead of the destination's permissions.
func TestAgentsOverviewApproveForMePresetLikeRust(t *testing.T) {
	if !agentsOverviewApproveForMe(&cli.RootOptions{Shared: cli.SharedOptions{ApproveForMe: true}}, nil) {
		t.Fatal("root --approve-for-me did not reach the overview")
	}
	if !agentsOverviewApproveForMe(nil, &cli.AgentsOptions{Shared: cli.SharedOptions{ApproveForMe: true}}) {
		t.Fatal("agents --approve-for-me did not reach the overview")
	}
	if agentsOverviewApproveForMe(&cli.RootOptions{}, &cli.AgentsOptions{}) {
		t.Fatal("an overview launch without the preset selected approve-for-me")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	paramsCh := make(chan map[string]any, 1)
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
			switch req.Method {
			case string(appserver.MethodInitialize):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			case string(appserver.MethodConfigRead):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
					"config": map[string]any{}, "origins": map[string]any{},
				}})
			case string(appserver.MethodConfigRequirementsRead):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"requirements": map[string]any{}}})
			case string(appserver.MethodModelList):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"data": []any{}}})
			case string(appserver.MethodThreadStart):
				var params map[string]any
				if err := json.Unmarshal(req.Params, &params); err != nil {
					remoteTUITestSendErr(serverErrs, err)
					return
				}
				paramsCh <- params
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"thread": map[string]any{"id": "thread-overview"}}})
			default:
				remoteTUITestSendErr(serverErrs, fmt.Errorf("unexpected method %s", req.Method))
				return
			}
		}
	}))
	defer server.Close()

	endpoint := appserverdaemon.NewWebSocketEndpoint("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	client, err := openRemoteSessionClient(ctx, endpoint)
	if err != nil {
		t.Fatalf("openRemoteSessionClient: %v", err)
	}
	defer client.close()
	source := newRemoteAgentsDashboardSource(client, "")
	source.approveForMe = true
	if _, err := source.NewSession(ctx, "/work/dest"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	select {
	case serverErr := <-serverErrs:
		t.Fatalf("server error: %v", serverErr)
	default:
	}
	params := <-paramsCh
	if got := stringOrEmpty(params["approvalPolicy"]); got != "on-request" {
		t.Fatalf("approval policy = %q, want on-request (params %#v)", got, params)
	}
	if got := stringOrEmpty(params["approvalsReviewer"]); got != "auto_review" {
		t.Fatalf("approvals reviewer = %q, want auto_review (params %#v)", got, params)
	}
	if got := stringOrEmpty(params["sandbox"]); got != "workspace-write" {
		t.Fatalf("sandbox = %q, want workspace-write (params %#v)", got, params)
	}
}

// The embedded overview owns its app server, so the same preset reaches the
// thread/start it issues.
func TestAgentsOverviewEmbeddedApproveForMePresetLikeRust(t *testing.T) {
	source := newEmbeddedAgentsDashboardSource(newAgentsDashboardStore(), nil)
	source.approveForMe = true
	params := source.startParams(t.TempDir())
	if params.ApprovalsReviewer == nil || *params.ApprovalsReviewer != "auto_review" {
		t.Fatalf("approvals reviewer = %v, want auto_review", params.ApprovalsReviewer)
	}
	if params.Sandbox != "workspace-write" {
		t.Fatalf("sandbox = %#v, want workspace-write", params.Sandbox)
	}
	if params.ApprovalPolicy != "on-request" {
		t.Fatalf("approval policy = %#v, want on-request", params.ApprovalPolicy)
	}
	plain := newEmbeddedAgentsDashboardSource(newAgentsDashboardStore(), nil).startParams(t.TempDir())
	if plain.ApprovalsReviewer != nil || plain.Sandbox != nil || plain.ApprovalPolicy != nil {
		t.Fatalf("launch without the preset sent permissions: %#v", plain)
	}
}
