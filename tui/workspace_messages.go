package tui

import (
	"strings"
	"time"
)

// Rust parity: codex-rs/tui/src/workspace_messages.rs.

const WorkspaceHeadlineRefreshInterval = 5 * time.Minute

type WorkspaceMessageType string

const (
	WorkspaceMessageHeadline     WorkspaceMessageType = "headline"
	WorkspaceMessageAnnouncement WorkspaceMessageType = "announcement"
	WorkspaceMessageUnknown      WorkspaceMessageType = "unknown"
)

type WorkspaceMessage struct {
	Level string
	Text  string

	MessageID   string               `json:"messageId,omitempty"`
	MessageType WorkspaceMessageType `json:"messageType,omitempty"`
	MessageBody string               `json:"messageBody,omitempty"`
	CreatedAt   *int64               `json:"createdAt,omitempty"`
	ArchivedAt  *int64               `json:"archivedAt,omitempty"`
}

type GatewayOrganizationMessageState struct {
	ScopeID            string  `json:"scopeId"`
	DismissedMessageID *string `json:"dismissedMessageId"`
}

type GetWorkspaceMessagesResponse struct {
	Gateway        *GatewayOrganizationMessageState `json:"gateway,omitempty"`
	FeatureEnabled bool                             `json:"featureEnabled"`
	Messages       []WorkspaceMessage               `json:"messages"`
}

type WorkspaceHeadlineFetchKind string

const (
	WorkspaceHeadlineFetchAvailable       WorkspaceHeadlineFetchKind = "available"
	WorkspaceHeadlineFetchFeatureDisabled WorkspaceHeadlineFetchKind = "feature_disabled"
)

type WorkspaceHeadlineFetchResult struct {
	Kind     WorkspaceHeadlineFetchKind
	Headline *string
}

func WorkspaceHeadlineFromResponse(response GetWorkspaceMessagesResponse) WorkspaceHeadlineFetchResult {
	if !response.FeatureEnabled {
		return WorkspaceHeadlineFetchResult{Kind: WorkspaceHeadlineFetchFeatureDisabled}
	}
	for _, message := range response.Messages {
		if message.MessageType != WorkspaceMessageHeadline {
			continue
		}
		headline := strings.TrimSpace(message.MessageBody)
		if headline == "" {
			continue
		}
		return WorkspaceHeadlineFetchResult{
			Kind:     WorkspaceHeadlineFetchAvailable,
			Headline: stringPtr(headline),
		}
	}
	return WorkspaceHeadlineFetchResult{Kind: WorkspaceHeadlineFetchAvailable}
}

// GatewayOrganizationNotice is a validated announcement for one management
// gateway, workspace and user.
type GatewayOrganizationNotice struct {
	ScopeID   string
	MessageID string
	Body      string
}

// PendingGatewayOrganizationNotice selects the unarchived announcement that
// the shared CODEX_HOME dismissal file has not acknowledged yet.
func PendingGatewayOrganizationNotice(response GetWorkspaceMessagesResponse) *GatewayOrganizationNotice {
	if response.Gateway == nil {
		return nil
	}
	for _, message := range response.Messages {
		if message.ArchivedAt != nil || (response.Gateway.DismissedMessageID != nil &&
			*response.Gateway.DismissedMessageID == message.MessageID) {
			continue
		}
		body := strings.Map(func(r rune) rune {
			if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
				return -1
			}
			return r
		}, message.MessageBody)
		return &GatewayOrganizationNotice{
			ScopeID: response.Gateway.ScopeID, MessageID: message.MessageID, Body: body,
		}
	}
	return nil
}
