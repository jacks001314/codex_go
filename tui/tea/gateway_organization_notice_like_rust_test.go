package tea

import (
	"errors"
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

func organizationNoticeModel(t *testing.T, response *codextui.GetWorkspaceMessagesResponse, err error) (*Model, *[]string) {
	t.Helper()
	dismissed := []string{}
	model := NewModel(codextui.NewState(nil), Options{
		Width: 80, Height: 24,
		OnReadGatewayOrganizationNotice: func() (*codextui.GetWorkspaceMessagesResponse, error) {
			return response, err
		},
		OnDismissGatewayOrganizationNotice: func(scopeID string, messageID string) error {
			dismissed = append(dismissed, scopeID+":"+messageID)
			return nil
		},
	})
	if response != nil {
		model.applyGatewayOrganizationNoticeResult(GatewayOrganizationNoticeResultMsg{
			Response: response, RequestID: model.gatewayOrganization.requestID, IsGateway: true,
		})
	}
	return model, &dismissed
}

func containsAll(text string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(text, part) {
			return false
		}
	}
	return true
}

func TestGatewayOrganizationNoticeShowsOnlyUnarchivedUndismissedAnnouncement(t *testing.T) {
	archived := int64(10)
	dismissed := "old"
	response := &codextui.GetWorkspaceMessagesResponse{
		Gateway: &codextui.GatewayOrganizationMessageState{ScopeID: "scope", DismissedMessageID: &dismissed},
		Messages: []codextui.WorkspaceMessage{
			{MessageID: "archived", MessageBody: "old", ArchivedAt: &archived},
			{MessageID: "old", MessageBody: "already dismissed"},
			{MessageID: "new", MessageBody: "First\x00 line\nsecond"},
		},
	}
	model, _ := organizationNoticeModel(t, response, nil)
	notice := model.GatewayOrganizationNotice()
	if notice == nil || notice.MessageID != "new" || notice.ScopeID != "scope" || notice.Body != "First line\nsecond" {
		t.Fatalf("notice = %#v", notice)
	}
	rendered := model.renderGatewayOrganizationBanner()
	if rendered == "" || !containsAll(rendered, "Organization announcement", "First line", "Read full announcement", "esc to dismiss") {
		t.Fatalf("rendered banner = %q", rendered)
	}
}

func TestGatewayOrganizationNoticeExplicitDismissAndExpandedView(t *testing.T) {
	response := &codextui.GetWorkspaceMessagesResponse{
		Gateway:  &codextui.GatewayOrganizationMessageState{ScopeID: "scope"},
		Messages: []codextui.WorkspaceMessage{{MessageID: "message", MessageBody: "First line\nSecond line"}},
	}
	model, dismissed := organizationNoticeModel(t, response, nil)
	model.renderGatewayOrganizationBanner()
	model.terminalFocused = true
	if !model.gatewayOrganizationBannerVisible() || !model.gatewayOrganizationNoticeAcceptsKeys() {
		t.Fatalf("notice key gate: visible=%v accepts=%v composer=%v backend=%v modal=%v overlay=%v running=%v", model.gatewayOrganizationBannerVisible(), model.gatewayOrganizationNoticeAcceptsKeys(), model.composerIsEmpty(), model.backendBannerApplicable(), model.modal != nil, model.overlay != nil, model.isTaskRunning())
	}
	// Opening the full text does not dismiss the announcement.
	_, _ = model.handleGatewayOrganizationNoticeKey(keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'1'}})
	if model.overlay == nil || !containsAll(model.overlay.Content(), "First line", "Second line") || len(*dismissed) != 0 {
		t.Fatalf("overlay=%#v dismissed=%v", model.overlay, *dismissed)
	}
	model.overlay = nil
	cmd, handled := model.handleGatewayOrganizationNoticeKey(keymsg.KeyMsg{Type: keymsg.KeyEsc})
	if !handled || cmd == nil {
		t.Fatalf("esc handled=%v cmd=%v", handled, cmd)
	}
	msg := cmd()
	if msg != nil {
		t.Fatalf("dismiss command message = %#v", msg)
	}
	if len(*dismissed) != 1 || (*dismissed)[0] != "scope:message" || model.GatewayOrganizationNotice() != nil {
		t.Fatalf("dismissed=%v notice=%#v", *dismissed, model.GatewayOrganizationNotice())
	}
}

func TestGatewayOrganizationNoticeFailureKeepsPollingOnlyForGateway(t *testing.T) {
	model, _ := organizationNoticeModel(t, nil, nil)
	model.gatewayOrganization.gatewayResponse = true
	model.terminalFocused = true
	_, cmd := model.Update(GatewayOrganizationNoticeResultMsg{
		Err: errors.New("organizationMessageLoadFailed"), RequestID: model.gatewayOrganization.requestID, IsGateway: true,
	})
	if cmd == nil {
		t.Fatal("gateway failure did not schedule another poll")
	}
	model.gatewayOrganization.gatewayResponse = false
	_, cmd = model.Update(GatewayOrganizationNoticeResultMsg{
		Err: errors.New("ordinary failure"), RequestID: model.gatewayOrganization.requestID,
	})
	if cmd != nil {
		t.Fatal("ordinary workspace-message failure enabled gateway polling")
	}
	_, _ = bubbletea.Batch, errors.New
}
