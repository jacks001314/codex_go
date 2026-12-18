package tea

import (
	"errors"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	"codex_go/tui/chatwidget"
	"codex_go/tui/keymsg"
)

const (
	GatewayOrganizationNoticePollInterval = time.Minute
	GatewayOrganizationNoticeTimeout      = 15 * time.Second
)

// IsGatewayOrganizationNoticeResponse recognizes a gateway response or the
// app-server's structured failure, including remote RPC errors.
func IsGatewayOrganizationNoticeResponse(response *codextui.GetWorkspaceMessagesResponse, err error) bool {
	if response != nil && response.Gateway != nil {
		return true
	}
	if err == nil {
		return false
	}
	var coded interface{ JSONRPCErrorData() map[string]any }
	if errors.As(err, &coded) && coded.JSONRPCErrorData()["reason"] == "organizationMessageLoadFailed" {
		return true
	}
	return false
}

type GatewayOrganizationNoticeResultMsg struct {
	Response  *codextui.GetWorkspaceMessagesResponse
	Err       error
	IsGateway bool
	RequestID uint64
}

type gatewayOrganizationNoticePollMsg struct{}

type gatewayOrganizationNoticeState struct {
	notice          *codextui.GatewayOrganizationNotice
	presented       bool
	dismissed       bool
	gatewayResponse bool
	pollScheduled   bool
	requestID       uint64
}

// GatewayOrganizationNotice returns the announcement currently presented.
func (m *Model) GatewayOrganizationNotice() *codextui.GatewayOrganizationNotice {
	if m == nil || m.gatewayOrganization.notice == nil || m.gatewayOrganization.dismissed {
		return nil
	}
	return m.gatewayOrganization.notice
}

func (m *Model) gatewayOrganizationNoticeCmd() bubbletea.Cmd {
	if m == nil || m.onReadGatewayOrganizationNotice == nil {
		return nil
	}
	m.gatewayOrganization.requestID++
	requestID := m.gatewayOrganization.requestID
	reader := m.onReadGatewayOrganizationNotice
	read := func() bubbletea.Msg {
		response, err := reader()
		return GatewayOrganizationNoticeResultMsg{Response: response, Err: err, RequestID: requestID, IsGateway: IsGatewayOrganizationNoticeResponse(response, err)}
	}
	return read
}

func (m *Model) applyGatewayOrganizationNoticeResult(msg GatewayOrganizationNoticeResultMsg) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if msg.RequestID != 0 && msg.RequestID != m.gatewayOrganization.requestID {
		return nil
	}
	m.gatewayOrganization.pollScheduled = false
	if msg.Err != nil {
		if !msg.IsGateway && !m.gatewayOrganization.gatewayResponse {
			return nil
		}
		m.gatewayOrganization.gatewayResponse = true
		return m.scheduleGatewayOrganizationNoticePoll()
	}
	if msg.Response == nil {
		return nil
	}
	m.gatewayOrganization.gatewayResponse = msg.Response.Gateway != nil
	m.gatewayOrganization.notice = codextui.PendingGatewayOrganizationNotice(*msg.Response)
	m.gatewayOrganization.presented = false
	m.gatewayOrganization.dismissed = false
	if m.gatewayOrganization.gatewayResponse {
		return m.scheduleGatewayOrganizationNoticePoll()
	}
	return nil
}

func (m *Model) gatewayOrganizationBannerVisible() bool {
	return m != nil && m.gatewayOrganization.notice != nil && !m.gatewayOrganization.dismissed &&
		!m.backendBannerApplicable()
}

func (m *Model) renderGatewayOrganizationBanner() string {
	if !m.gatewayOrganizationBannerVisible() {
		return ""
	}
	m.gatewayOrganization.presented = true
	return m.renderInlineBanner(
		"Organization announcement",
		m.gatewayOrganization.notice.Body,
		[]BackendBannerAction{{Label: "Read full announcement", Kind: BannerActionOpenOrganizationAnnouncement}},
		true,
	)
}

func (m *Model) gatewayOrganizationNoticeAcceptsKeys() bool {
	if !m.gatewayOrganizationBannerVisible() || m.modal != nil || m.overlay != nil || m.agentsOverview != nil ||
		m.readOnlyThread || m.windowsSandboxSetupActive || m.isTaskRunning() {
		return false
	}
	return len(m.attachments) == 0 && m.composerIsEmpty() && !m.slashPopupVisible() && !m.skillPopupVisible()
}

func (m *Model) handleGatewayOrganizationNoticeKey(msg keymsg.KeyMsg) (bubbletea.Cmd, bool) {
	if !m.gatewayOrganizationNoticeAcceptsKeys() {
		return nil, false
	}
	notice := m.gatewayOrganization.notice
	switch msg.Type {
	case keymsg.KeyEsc:
		m.gatewayOrganization.dismissed = true
		m.gatewayOrganization.presented = false
		if m.onDismissGatewayOrganizationNotice == nil {
			return nil, true
		}
		scopeID, messageID := notice.ScopeID, notice.MessageID
		return func() bubbletea.Msg {
			if err := m.onDismissGatewayOrganizationNotice(scopeID, messageID); err != nil {
				return StatusMsg{Status: "Could not save announcement dismissal: " + err.Error()}
			}
			return nil
		}, true
	case keymsg.KeyRunes:
		if msg.Alt || len(msg.Runes) != 1 || msg.Runes[0] != '1' {
			return nil, false
		}
		m.overlay = m.newOrganizationAnnouncementOverlay(notice.Body)
		return nil, true
	}
	return nil, false
}

func (m *Model) scheduleGatewayOrganizationNoticePoll() bubbletea.Cmd {
	if m == nil || !m.gatewayOrganization.gatewayResponse || !m.terminalFocused || m.gatewayOrganization.pollScheduled {
		return nil
	}
	m.gatewayOrganization.pollScheduled = true
	return bubbletea.Tick(GatewayOrganizationNoticePollInterval, func(time.Time) bubbletea.Msg {
		return gatewayOrganizationNoticePollMsg{}
	})
}

func (m *Model) resetGatewayOrganizationNoticePoll() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	m.gatewayOrganization.pollScheduled = false
	return m.scheduleGatewayOrganizationNoticePoll()
}

func (m *Model) newOrganizationAnnouncementOverlay(body string) *chatwidget.TranscriptOverlay {
	return chatwidget.NewStaticPagerOverlay(max(m.width, 20), max(m.height, 5), body, "Organization announcement")
}
