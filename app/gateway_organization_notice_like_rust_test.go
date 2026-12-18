package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

func TestInteractiveGatewayOrganizationNoticeReadKeepsLocalDismissalState(t *testing.T) {
	dismissed := "old"
	response := &auth.GetWorkspaceMessagesResponse{
		FeatureEnabled: true,
		Gateway:        &auth.GatewayOrganizationMessageState{ScopeID: "scope", DismissedMessageID: &dismissed},
		Messages:       []auth.WorkspaceMessage{{MessageID: "new", MessageType: auth.WorkspaceMessageAnnouncement, MessageBody: "body", CreatedAt: func() *int64 { v := int64(1); return &v }()}},
	}
	converted := interactiveGatewayOrganizationNoticeRead(response)
	if converted.Gateway == nil || converted.Gateway.ScopeID != "scope" || converted.Gateway.DismissedMessageID == nil ||
		*converted.Gateway.DismissedMessageID != "old" || len(converted.Messages) != 1 ||
		converted.Messages[0].MessageType != codextui.WorkspaceMessageAnnouncement {
		t.Fatalf("converted response = %#v", converted)
	}
	if converted = interactiveGatewayOrganizationNoticeRead(&auth.GetWorkspaceMessagesResponse{}); converted.Gateway != nil {
		t.Fatalf("ordinary response unexpectedly carried gateway state = %#v", converted)
	}
}

func TestInteractiveGatewayOrganizationNoticeRemotePathAndDismissWireShape(t *testing.T) {
	methods := []string{}
	var dismissParams auth.DismissOrganizationMessageParams
	testCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			req, err := remoteTUITestReadRequest(testCtx, conn)
			if err != nil {
				return
			}
			methods = append(methods, req.Method)
			switch req.Method {
			case string(appserver.MethodInitialize):
				remoteTUITestWrite(testCtx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			case string(appserver.MethodGetWorkspaceMessages):
				remoteTUITestWrite(testCtx, conn, map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"featureEnabled": true,
						"gateway":        map[string]any{"scopeId": "scope", "dismissedMessageId": nil},
						"messages":       []map[string]any{{"messageId": "message", "messageType": "announcement", "messageBody": "body"}},
					},
				})
			case string(appserver.MethodDismissOrganizationMessage):
				if err := json.Unmarshal(req.Params, &dismissParams); err != nil {
					t.Errorf("dismiss params = %s: %v", req.Params, err)
				}
				remoteTUITestWrite(testCtx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer server.Close()
	endpoint := appserverdaemon.NewWebSocketEndpoint("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	read := interactiveRemoteGatewayOrganizationNotice(testCtx, endpoint)
	response, err := read()
	if err != nil || response.Gateway == nil || len(response.Messages) != 1 || response.Messages[0].MessageID != "message" {
		t.Fatalf("remote notice = %#v, %v", response, err)
	}
	dismiss := interactiveDismissRemoteGatewayOrganizationNotice(testCtx, endpoint)
	if err := dismiss("scope", "message"); err != nil {
		t.Fatalf("remote dismiss = %v", err)
	}
	if dismissParams.ScopeID != "scope" || dismissParams.MessageID != "message" {
		t.Fatalf("dismiss params = %#v", dismissParams)
	}
	foundGet, foundDismiss := false, false
	for _, method := range methods {
		foundGet = foundGet || method == string(appserver.MethodGetWorkspaceMessages)
		foundDismiss = foundDismiss || method == string(appserver.MethodDismissOrganizationMessage)
	}
	if !foundGet || !foundDismiss {
		t.Fatalf("remote methods = %v", methods)
	}
	if codextea.GatewayOrganizationNoticeTimeout != 15*time.Second {
		t.Fatalf("notice timeout = %s", codextea.GatewayOrganizationNoticeTimeout)
	}
}
