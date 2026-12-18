package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

// interactiveGatewayOrganizationNoticeRead translates the app-server workspace
// message read into the TUI's announcement model. A response without a gateway
// is an ordinary workspace-message response and does not enable polling.
func interactiveGatewayOrganizationNoticeRead(response *auth.GetWorkspaceMessagesResponse) *codextui.GetWorkspaceMessagesResponse {
	if response == nil {
		return nil
	}
	out := &codextui.GetWorkspaceMessagesResponse{FeatureEnabled: response.FeatureEnabled}
	if response.Gateway != nil {
		out.Gateway = &codextui.GatewayOrganizationMessageState{
			ScopeID: response.Gateway.ScopeID,
		}
		if response.Gateway.DismissedMessageID != nil {
			dismissed := *response.Gateway.DismissedMessageID
			out.Gateway.DismissedMessageID = &dismissed
		}
	}
	for _, message := range response.Messages {
		createdAt := message.CreatedAt
		archivedAt := message.ArchivedAt
		out.Messages = append(out.Messages, codextui.WorkspaceMessage{
			MessageID: string(message.MessageID), MessageType: codextui.WorkspaceMessageType(message.MessageType),
			MessageBody: message.MessageBody, CreatedAt: createdAt, ArchivedAt: archivedAt,
		})
	}
	return out
}

func interactiveLocalGatewayOrganizationNotice() func() (*codextui.GetWorkspaceMessagesResponse, error) {
	return func() (*codextui.GetWorkspaceMessagesResponse, error) {
		router := appserver.NewDefaultRuntimeRouter(newSessionStore(), auth.DefaultCodexHome())
		defer router.Close()
		if err := initializeLocalTUIConnection(router.Handle, interactiveStatusConnectionID); err != nil {
			return nil, err
		}
		response := router.Handle(&appserver.Request{
			JSONRPC: "2.0", ID: appserver.IntID(3), Method: appserver.MethodGetWorkspaceMessages,
			Params: []byte(`{}`), ConnectionID: interactiveStatusConnectionID,
		})
		if response == nil {
			return nil, errors.New("account/workspaceMessages/read returned no response")
		}
		if response.Error != nil {
			return nil, &interactiveOrganizationRPCError{message: response.Error.Message, data: response.Error.Data}
		}
		result, ok := response.Result.(*auth.GetWorkspaceMessagesResponse)
		if !ok || result == nil {
			return nil, errors.New("account/workspaceMessages/read returned an invalid response")
		}
		return interactiveGatewayOrganizationNoticeRead(result), nil
	}
}

func interactiveDismissLocalGatewayOrganizationNotice() func(string, string) error {
	return func(scopeID string, messageID string) error {
		router := appserver.NewDefaultRuntimeRouter(newSessionStore(), auth.DefaultCodexHome())
		defer router.Close()
		if err := initializeLocalTUIConnection(router.Handle, interactiveStatusConnectionID); err != nil {
			return err
		}
		params, err := json.Marshal(auth.DismissOrganizationMessageParams{ScopeID: scopeID, MessageID: messageID})
		if err != nil {
			return err
		}
		response := router.Handle(&appserver.Request{
			JSONRPC: "2.0", ID: appserver.IntID(4), Method: appserver.MethodDismissOrganizationMessage,
			Params: params, ConnectionID: interactiveStatusConnectionID,
		})
		if response == nil {
			return errors.New("account/organizationMessages/dismiss returned no response")
		}
		if response.Error != nil {
			return errors.New(strings.TrimSpace(response.Error.Message))
		}
		return nil
	}
}

func interactiveRemoteGatewayOrganizationNotice(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) func() (*codextui.GetWorkspaceMessagesResponse, error) {
	return func() (*codextui.GetWorkspaceMessagesResponse, error) {
		reqCtx, cancel := context.WithTimeout(ctx, codextea.GatewayOrganizationNoticeTimeout)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return nil, err
		}
		defer client.close()
		var response auth.GetWorkspaceMessagesResponse
		if err := remoteSessionRequest(reqCtx, client, appserver.MethodGetWorkspaceMessages, map[string]any{}, &response); err != nil {
			return nil, err
		}
		return interactiveGatewayOrganizationNoticeRead(&response), nil
	}
}

func interactiveDismissRemoteGatewayOrganizationNotice(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) func(string, string) error {
	return func(scopeID string, messageID string) error {
		reqCtx, cancel := context.WithTimeout(ctx, codextea.GatewayOrganizationNoticeTimeout)
		defer cancel()
		client, err := openRemoteSessionClient(reqCtx, endpoint)
		if err != nil {
			return err
		}
		defer client.close()
		var response auth.DismissOrganizationMessageResponse
		return remoteSessionRequest(reqCtx, client, appserver.MethodDismissOrganizationMessage,
			auth.DismissOrganizationMessageParams{ScopeID: scopeID, MessageID: messageID}, &response)
	}
}

// interactiveOrganizationRPCError preserves structured app-server error data
// through the local in-process path so the TUI can recognize gateway failures.
type interactiveOrganizationRPCError struct {
	message string
	data    map[string]any
}

func (e *interactiveOrganizationRPCError) Error() string                    { return e.message }
func (e *interactiveOrganizationRPCError) JSONRPCErrorData() map[string]any { return e.data }
