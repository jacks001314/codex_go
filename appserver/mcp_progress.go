package appserver

import (
	"context"
	"strings"

	"codex_go/mcp"
)

type appserverMCPProgressHandler struct {
	notify func(NotificationMethod, any)
}

func (h *appserverMCPProgressHandler) HandleMCPProgress(ctx context.Context, notification *mcp.MCPProgressNotification) {
	_ = ctx
	if h == nil || h.notify == nil || notification == nil || !notification.TaskProgress {
		return
	}
	threadID := strings.TrimSpace(notification.ThreadID)
	turnID := strings.TrimSpace(notification.TurnID)
	itemID := strings.TrimSpace(notification.ItemID)
	if threadID == "" || turnID == "" || itemID == "" {
		return
	}
	h.notify(NotificationMCPToolCallProgress, &MCPToolCallProgressNotification{
		ThreadID: threadID,
		TurnID:   turnID,
		ItemID:   itemID,
		Message:  notification.Message,
	})
}
