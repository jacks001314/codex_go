package tea

import (
	"encoding/json"
	"fmt"
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	bottompane "codex_go/tui/bottom_pane"
	chatwidget "codex_go/tui/chatwidget"
)

type ElicitationRequestMsg struct {
	ID              string
	ServerRequestID string
	Title           string
	Mode            string
	Description     string
	Challenge       string
	ServerName      string
	RequestID       string
	ThreadID        string
	TurnID          string
	Message         string
	URL             string
	RequestedSchema any
	Meta            map[string]any
}

// ElicitationAbandonedMsg tells the TUI that a published MCP elicitation it is
// displaying can no longer be answered. It mirrors Rust #51611's
// EventMsg::ElicitationAbandoned: the request lost its response waiter,
// response delivery failed, or the MCP runtime shut down, so the consumer
// stops offering a prompt whose answer would never be read.
type ElicitationAbandonedMsg struct {
	ID         string
	ServerName string
	RequestID  string
}

// applyElicitationAbandoned dismisses the elicitation modal matching an
// abandoned request. The modal id is the one the publisher chose
// (firstNonEmpty(ID, RequestID)), so either identifier may match. Any other
// modal is left untouched so an abandonment can never close an unrelated
// prompt. No response is produced: the waiter that would consume it is gone
// (Rust #51611 abandons without delivering a response).
func (m *Model) applyElicitationAbandoned(message ElicitationAbandonedMsg) bubbletea.Cmd {
	if m == nil || m.modal == nil || m.modal.kind != ModalKindElicitation {
		return nil
	}
	modalID := strings.TrimSpace(m.modal.id)
	for _, candidate := range []string{message.ID, message.RequestID} {
		if candidate = strings.TrimSpace(candidate); candidate != "" && candidate == modalID {
			m.modal = nil
			// Rust #55682: removing a resolved app-server request can close the
			// last visible modal, which settles a pending permissions hold.
			return m.settlePermissionPopup()
		}
	}
	return nil
}

func (m *Model) openElicitationModal(message ElicitationRequestMsg) bubbletea.Cmd {
	title := strings.TrimSpace(message.Title)
	if title == "" {
		title = "MCP request"
		if strings.TrimSpace(message.ServerName) != "" {
			title = "MCP request from " + strings.TrimSpace(message.ServerName)
		}
	}
	if strings.TrimSpace(message.Mode) == "openai/userVerification" {
		body := strings.TrimSpace(message.Description)
		if body == "" {
			body = strings.TrimSpace(message.Message)
		}
		if body == "" {
			body = "Complete verification on this device."
		}
		m.openModal(ModalRequestMsg{
			ID:              firstNonEmpty(message.ID, message.RequestID),
			ServerRequestID: message.ServerRequestID,
			ThreadID:        message.ThreadID,
			Kind:            ModalKindElicitation,
			Title:           title,
			Body:            body,
			Options: []ModalOption{
				{ID: "accept", Label: "Verify", Shortcut: "y"},
				{ID: "decline", Label: "Decline", Shortcut: "n"},
				{ID: "cancel", Label: "Cancel", Shortcut: "c"},
			},
		})
		if m.modal != nil {
			m.modal.userVerification = true
		}
		return m.queueNotification(chatwidget.ElicitationRequestedNotification(message.ServerName))
	}
	if strings.TrimSpace(message.URL) != "" {
		m.openModal(ModalRequestMsg{
			ID:              firstNonEmpty(message.ID, message.RequestID),
			ServerRequestID: message.ServerRequestID,
			ThreadID:        message.ThreadID,
			Kind:            ModalKindElicitation,
			Title:           title,
			Body:            elicitationURLBody(message),
			Options: []ModalOption{
				{ID: "accept", Label: "Allow", Shortcut: "y"},
				{ID: "decline", Label: "Decline", Shortcut: "n"},
				{ID: "cancel", Label: "Cancel", Shortcut: "c"},
			},
		})
		return m.queueNotification(chatwidget.ElicitationRequestedNotification(message.ServerName))
	}
	form, err := bottompane.NewElicitationFormRequest(message.ServerName, firstNonEmpty(message.RequestID, message.ID), message.Message, message.RequestedSchema, message.Meta)
	if err != nil {
		m.openModal(ModalRequestMsg{
			ID:              firstNonEmpty(message.ID, message.RequestID),
			ServerRequestID: message.ServerRequestID,
			ThreadID:        message.ThreadID,
			Kind:            ModalKindElicitation,
			Title:           title,
			Body:            "Unable to render MCP request: " + err.Error(),
			Options:         []ModalOption{{ID: "cancel", Label: "Cancel", Shortcut: "enter"}},
		})
		return m.queueNotification(chatwidget.ElicitationRequestedNotification(message.ServerName))
	}
	form.ThreadID = message.ThreadID
	form.TurnID = message.TurnID
	// Rust #48015: a form-mode tool suggestion is validated before the app link
	// view is shown; a suggestion whose install URL is not a credential-free
	// HTTPS URL is declined on the requesting thread without showing a popup.
	if suggestion := form.ToolSuggestion(); suggestion != nil {
		params, outcome := bottompane.AppLinkParamsFromToolSuggestion(suggestion, bottompane.AppLinkElicitationTarget{
			ThreadID:   message.ThreadID,
			ServerName: message.ServerName,
			RequestID:  firstNonEmpty(message.RequestID, message.ID),
		})
		if outcome == bottompane.AppLinkToolSuggestionDecline {
			return m.declineElicitationWithoutPopup(firstNonEmpty(message.ID, message.RequestID), message.ServerName)
		}
		if outcome == bottompane.AppLinkToolSuggestionAppLink {
			return m.openAppLinkModal(message, form, params)
		}
	}
	body := strings.Join(form.RenderLines(firstPositive(m.width-4, 76)), "\n")
	if body == "" {
		body = strings.TrimSpace(message.Message)
	}
	options := elicitationOptionsForForm(form)
	m.openModal(ModalRequestMsg{
		ID:              firstNonEmpty(message.ID, message.RequestID),
		ServerRequestID: message.ServerRequestID,
		ThreadID:        message.ThreadID,
		Kind:            ModalKindElicitation,
		Title:           title,
		Body:            body,
		Options:         options,
	})
	if m.modal != nil {
		m.modal.elicitation = form
	}
	return m.queueNotification(chatwidget.ElicitationRequestedNotification(message.ServerName))
}

func elicitationURLBody(message ElicitationRequestMsg) string {
	lines := []string{}
	if strings.TrimSpace(message.Message) != "" {
		lines = append(lines, strings.TrimSpace(message.Message))
	}
	lines = append(lines, "URL: "+strings.TrimSpace(message.URL))
	if len(message.Meta) > 0 {
		if data, err := json.Marshal(message.Meta); err == nil {
			lines = append(lines, "Metadata: "+string(data))
		}
	}
	return strings.Join(lines, "\n")
}

// openAppLinkModal shows the validated tool-suggestion popup: the app link view
// renders in place of the plain form, its actions become the modal options, and
// the elicitation is resolved when the flow completes (Rust #48015).
func (m *Model) openAppLinkModal(message ElicitationRequestMsg, form *bottompane.ElicitationFormRequest, params bottompane.AppLinkViewParams) bubbletea.Cmd {
	view := bottompane.NewAppLinkView(params)
	title := strings.TrimSpace(message.Title)
	if title == "" {
		title = "MCP request"
		if strings.TrimSpace(message.ServerName) != "" {
			title = "MCP request from " + strings.TrimSpace(message.ServerName)
		}
	}
	m.openModal(ModalRequestMsg{
		ID:              firstNonEmpty(message.ID, message.RequestID),
		ServerRequestID: message.ServerRequestID,
		ThreadID:        message.ThreadID,
		Kind:            ModalKindElicitation,
		Title:           title,
		Body:            strings.Join(view.Rows(firstPositive(m.width-4, 76)), "\n"),
		Options:         appLinkModalOptions(view),
	})
	if m.modal != nil {
		m.modal.appLink = view
		m.modal.elicitation = form
	}
	return m.queueNotification(chatwidget.ElicitationRequestedNotification(message.ServerName))
}

// declineElicitationWithoutPopup resolves a request as declined without opening
// a modal, mirroring Rust's `resolve_elicitation(.., Decline, ..)` in the
// #48015 invalid-install-URL path.
func (m *Model) declineElicitationWithoutPopup(id string, serverName string) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	response := ModalResponse{
		ID:   strings.TrimSpace(id),
		Kind: ModalKindElicitation,
		Elicitation: &ElicitationDecision{
			Action: string(bottompane.ElicitationDecline),
		},
	}
	m.notice = ""
	if m.onModalResponse == nil {
		return nil
	}
	return m.onModalResponse(response)
}

func elicitationOptionsForForm(form *bottompane.ElicitationFormRequest) []ModalOption {
	if form == nil {
		return []ModalOption{{ID: "cancel", Label: "Cancel", Shortcut: "enter"}}
	}
	if form.ResponseMode == bottompane.ElicitationApprovalAction && len(form.Fields) > 0 {
		options := make([]ModalOption, 0, len(form.Fields[0].Options))
		for _, option := range form.Fields[0].Options {
			options = append(options, ModalOption{
				ID:       option.Value,
				Label:    approvalOptionLabel(option),
				Shortcut: approvalOptionShortcut(option.Value),
			})
		}
		if len(options) > 0 {
			return options
		}
	}
	return []ModalOption{
		{ID: "accept", Label: "Submit", Shortcut: "y"},
		{ID: "decline", Label: "Decline", Shortcut: "n"},
		{ID: "cancel", Label: "Cancel", Shortcut: "c"},
	}
}

func approvalOptionLabel(option bottompane.ElicitationOption) string {
	label := strings.TrimSpace(option.Label)
	if label != "" {
		return label
	}
	switch option.Value {
	case bottompane.ApprovalAcceptOnceValue:
		return "Allow once"
	case bottompane.ApprovalAcceptSessionValue:
		return "Allow for this session"
	case bottompane.ApprovalAcceptAlwaysValue:
		return "Always allow"
	case bottompane.ApprovalDeclineValue:
		return "Decline"
	case bottompane.ApprovalCancelValue:
		return "Cancel"
	default:
		return fmt.Sprintf("%s", option.Value)
	}
}

func approvalOptionShortcut(value string) string {
	switch value {
	case bottompane.ApprovalAcceptOnceValue:
		return "y"
	case bottompane.ApprovalAcceptSessionValue:
		return "a"
	case bottompane.ApprovalAcceptAlwaysValue:
		return "l"
	case bottompane.ApprovalDeclineValue:
		return "n"
	case bottompane.ApprovalCancelValue:
		return "c"
	default:
		return ""
	}
}
