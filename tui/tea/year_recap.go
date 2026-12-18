package tea

import (
	"context"
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/auth"
	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
	"codex_go/tui/recap"
	"codex_go/tui/transcript_image"
)

const recapYear = 2026

func recapInSeason(day time.Time) bool {
	return day.Year() == recapYear && day.Month() == time.December || day.Year() == recapYear+1 && day.Month() == time.January
}

func (m *Model) recapProbeTime() time.Time {
	if m != nil && m.now != nil {
		return m.now()
	}
	return m.recapShownAt
}

func (m *Model) yearRecapAvailable() bool {
	if m == nil || !recapInSeason(m.recapProbeTime()) || !m.hasChatGPTAccount || m.noAltScreen || m.readOnlyThread ||
		m.providerError != nil || m.activeSide != nil || m.userTurnPendingStart || len(m.pendingSteers) > 0 || !m.localWorktreeOperations {
		return false
	}
	provider := ""
	if m.State != nil {
		provider = strings.TrimSpace(m.State.Provider)
	}
	if provider == "" {
		provider = strings.TrimSpace(m.defaultModelProvider)
	}
	return (!m.remoteAppServer || m.localDaemonSession) && (provider == "" || strings.EqualFold(provider, "openai"))
}

func loadRecapAccount(home string) recap.Account {
	var account recap.Account
	authStore := auth.NewStore(home)
	if snapshot, err := authStore.Load(); err == nil && snapshot != nil {
		account.UserID = auth.ChatGPTAccountUserIDFromAuth(snapshot)
		account.AccountID = auth.AccountIDFromAuthForRestrictions(snapshot)
	}
	return account
}

// prepareYearRecapOffer performs the cheap filename-only invitation check. It
// returns false when the user already watched or dismissed the recap, when the
// seasonal/account gate is closed, or when another surface owns the composer.
func (m *Model) prepareYearRecapOffer() bubbletea.Cmd {
	if m == nil || m.recapOffered || m.recapChecking || m.recapPreferenceSeen || !m.yearRecapAvailable() ||
		m.modal != nil || m.overlay != nil || m.agentsOverview != nil || m.isTaskRunning() ||
		m.userTurnPendingStart || len(m.pendingSteers) > 0 || len(m.queued) > 0 || len(m.attachments) > 0 ||
		m.editorActive || m.windowsSandboxSetupActive || m.securitySetupBannerVisible() || m.warningsView != nil ||
		!m.composerIsEmpty() || m.backendBannerApplicable() || m.slashPopupVisible() || m.skillPopupVisible() {
		return nil
	}
	if m.State != nil && strings.TrimSpace(m.State.ThreadID) == "" {
		return nil
	}
	home := strings.TrimSpace(m.codexHome)
	if home == "" {
		home = auth.DefaultCodexHome()
	}
	if m.recapAccount.UserID == "" || m.recapAccount.AccountID == "" {
		m.recapAccount = loadRecapAccount(home)
	}
	if m.recapAccount.UserID == "" || m.recapAccount.AccountID == "" {
		return nil
	}
	m.recapCheckGeneration++
	generation := m.recapCheckGeneration
	m.recapChecking = true
	cancel := make(chan struct{})
	m.recapCheckCancel = cancel
	return func() bubbletea.Msg {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-cancel:
			return yearRecapOfferMsg{generation: generation}
		}
		done := make(chan bool, 1)
		go func() { done <- recap.ShouldInviteCancel(home, recapYear, cancel) }()
		select {
		case offer := <-done:
			return yearRecapOfferMsg{offer: offer, generation: generation}
		case <-time.After(3 * time.Second):
			return yearRecapOfferMsg{generation: generation}
		case <-cancel:
			return yearRecapOfferMsg{generation: generation}
		}
	}
}

func (m *Model) renderYearRecapBanner() string {
	if !m.recapOffered || m.recapPreferenceSeen || m.yearRecapBannerBlocked() {
		return ""
	}
	return m.renderRecapChoiceBanner(
		"Your 2026 Codex Recap",
		[]string{"Watch now", "Don’t ask again for 2026"},
		m.recapBannerSelection,
	)
}

// renderRecapChoiceBanner mirrors ActionableBanner with arrow_navigation: the
// first action starts selected, ↑/↓ wrap, and the footer advertises Enter.
func (m *Model) renderRecapChoiceBanner(title string, actions []string, selected int) string {
	width := m.width
	if width <= 0 {
		width = 80
	}
	innerWidth := max(width-4, 8)
	var lines []string
	for _, line := range codextui.WrapLines(strings.Split(title, "\n"), codextui.WrapOptions{Width: innerWidth}) {
		lines = append(lines, "  "+line)
	}
	if len(actions) > 0 {
		lines = append(lines, "")
		for index, action := range actions {
			prefix := "  "
			if index == selected {
				prefix = "› "
			}
			lines = append(lines, prefix+action)
		}
	}
	lines = append(lines, "", "  ↑↓ choose · enter select · esc dismiss · type to continue")
	if len(lines) > 8 {
		lines = append(lines[:7], "  …")
	}
	for index, line := range lines {
		lines[index] = codextui.AnnotateCompleteWebURLsInLine(fitTerminalLine(line, width))
	}
	return strings.Join(lines, "\n")
}

func (m *Model) handleYearRecapBannerKey(message keymsg.KeyMsg) (bubbletea.Cmd, bool) {
	if !m.recapOffered || m.recapPreferenceSeen || m.yearRecapBannerBlocked() {
		return nil, false
	}
	switch message.Type {
	case keymsg.KeyEsc:
		m.recapOffered = false
		m.recapBannerSelection = 0
		return nil, true
	case keymsg.KeyDown:
		if m.recapBannerSelection == 0 {
			m.recapBannerSelection = 1
		} else {
			m.recapBannerSelection = 0
		}
		return nil, true
	case keymsg.KeyUp:
		if m.recapBannerSelection == 1 {
			m.recapBannerSelection = 0
		} else {
			m.recapBannerSelection = 1
		}
		return nil, true
	case keymsg.KeyEnter:
		selected := m.recapBannerSelection
		m.recapOffered = false
		m.recapBannerSelection = 0
		if selected == 1 {
			return m.recordYearRecapSeen(), true
		}
		if !m.yearRecapAvailable() {
			m.notice = "Recap unavailable right now. Try again from /usage."
			m.addInfoHistoryMessage(m.notice)
			m.refreshTranscript()
			return nil, true
		}
		return m.openYearRecap(), true
	default:
		return nil, false
	}
}

func (m *Model) retireYearRecap() {
	if m != nil && m.recapOffered {
		m.recapOffered = false
		m.recapBannerSelection = 0
	}
}

func (m *Model) yearRecapIdle() bool {
	return m != nil && m.yearRecapAvailable() && !m.recapPreferenceSeen && !m.securitySetupBannerVisible() &&
		!m.backendBannerApplicable() && !m.gatewayOrganizationBannerVisible() && m.modal == nil && m.overlay == nil && m.agentsOverview == nil &&
		!m.windowsSandboxSetupActive && m.warningsView == nil && !m.editorActive &&
		!m.isUserTurnPendingOrRunning() && !m.isTaskRunning() && !m.mcpStartupActive && len(m.pendingSteers) == 0 &&
		len(m.rejectedSteers) == 0 && len(m.queued) == 0 && len(m.attachments) == 0 && !m.userTurnPendingStart &&
		m.composerIsEmpty() && !m.slashPopupVisible() && !m.skillPopupVisible() && m.pendingApprovalDecisions == nil && m.asyncQuestions.UnansweredCount() == 0
}

func (m *Model) yearRecapBannerBlocked() bool {
	return m == nil || m.modal != nil || m.overlay != nil || m.agentsOverview != nil || m.isUserTurnPendingOrRunning() || m.isTaskRunning() || m.mcpStartupActive || m.readOnlyThread ||
		m.windowsSandboxSetupActive || m.warningsView != nil || m.editorActive || m.securitySetupBannerVisible() || m.gatewayOrganizationBannerVisible() ||
		len(m.attachments) > 0 || !m.composerIsEmpty() || m.slashPopupVisible() || m.skillPopupVisible() || m.backendBannerApplicable()
}

type yearRecapLoadMsg struct {
	stats recap.Stats
	err   error
}

type yearRecapOfferMsg struct {
	offer      bool
	generation uint64
}

type yearRecapExitMsg struct {
	completed bool
	message   string
	isError   bool
}

type yearRecapPlayer interface {
	Init() bubbletea.Cmd
	Update(bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd)
	View() bubbletea.View
}

// openYearRecap enters the player immediately. The player owns the initial
// four-second title window while local history and music are prepared off the
// event loop, matching Rust player::run.
func (m *Model) openYearRecap() bubbletea.Cmd {
	if m == nil || !m.yearRecapAvailable() || m.recapPlayer != nil {
		return nil
	}
	if m.recapTestLoader != nil {
		return m.recapTestLoader()
	}
	home := strings.TrimSpace(m.codexHome)
	if home == "" {
		home = auth.DefaultCodexHome()
	}
	now := m.currentTime()
	if now.IsZero() {
		now = time.Now()
	}
	identity := m.recapAccount
	if identity.UserID == "" || identity.AccountID == "" {
		identity = loadRecapAccount(home)
		m.recapAccount = identity
	}
	if identity.UserID == "" || identity.AccountID == "" {
		return nil
	}
	player := m.newYearRecapPlayer(recap.Stats{}, home, identity, now, nil)
	m.recapPlayer = player
	return player.Init()
}

func (m *Model) newYearRecapPlayer(initial recap.Stats, home string, identity recap.Account, now time.Time, progress chan recap.ProgressMsg) *recap.Player {
	display := recap.CurrentGraphics()
	var player *recap.Player
	player = recap.NewPlayer(recap.NewFilm(initial), recap.Options{
		Width: m.width, Height: m.height, Animations: m.animationsEnabled, NoAltScreen: m.noAltScreen, Clock: m.currentTime,
		Display: display, CellRatio: recapCellRatio(m.transcriptImageCell),
		Progress: progress,
		Prepare: func() recap.PrepMsg {
			if progress != nil {
				defer close(progress)
			}
			stats := initial
			cancelled := func() bool {
				select {
				case <-player.Cancelled():
					return true
				default:
					return false
				}
			}
			if stats.Prompts == 0 {
				var err error
				stats, err = recap.CollectWithProgress(home, identity, now, func(completed, total int) {
					if progress != nil {
						select {
						case progress <- recap.ProgressMsg{Completed: completed, Total: total}:
						default:
						}
					}
				})
				if err != nil {
					return recap.PrepMsg{Err: err}
				}
				if !stats.Eligible() {
					return recap.PrepMsg{Unavailable: "Your recap needs 5 prompts in 3 conversations on 2 days on this device."}
				}
			}
			if cancelled() {
				return recap.PrepMsg{Err: context.Canceled}
			}
			film := recap.NewFilm(stats)
			timerDone := make(chan struct{})
			musicTimer := time.AfterFunc(350*time.Millisecond, func() {
				defer close(timerDone)
				if progress == nil {
					return
				}
				select {
				case progress <- recap.ProgressMsg{Music: true}:
				default:
				}
			})
			defer func() {
				if !musicTimer.Stop() {
					<-timerDone
				}
			}()
			samples := recap.ComposeScore(film.Cues)
			if cancelled() {
				return recap.PrepMsg{Err: context.Canceled}
			}
			audio, _ := recap.OpenAudio(samples, true)
			reopen := func() recap.Audio {
				next, _ := recap.OpenAudio(samples, !player.Muted())
				return next
			}
			return recap.PrepMsg{Film: film, Stats: stats, Audio: audio, Reopen: reopen}
		},
		Exit: func() bubbletea.Msg {
			message := player.Unavailable()
			isError := player.PreparationFailed()
			if isError && message == "" {
				message = "Couldn’t play your recap. Try again from /usage."
			}
			return yearRecapExitMsg{completed: player.Finished() && player.Visible(), message: message, isError: isError}
		},
	})
	return player
}

func (m *Model) applyYearRecapLoaded(message yearRecapLoadMsg) bubbletea.Cmd {
	if !m.yearRecapAvailable() || m.recapPlayer != nil {
		return nil
	}
	if message.err != nil {
		m.notice = "Couldn’t load your local recap history. Try again from /usage."
		m.addErrorHistoryMessage(m.notice)
		m.refreshTranscript()
		return nil
	}
	if !message.stats.Eligible() {
		m.notice = "Not enough local activity in 2026 to make a recap. Try again after using Codex a little more."
		m.addInfoHistoryMessage(m.notice)
		m.refreshTranscript()
		return nil
	}
	home := strings.TrimSpace(m.codexHome)
	if home == "" {
		home = auth.DefaultCodexHome()
	}
	now := m.currentTime()
	if now.IsZero() {
		now = time.Now()
	}
	progress := make(chan recap.ProgressMsg, 32)
	m.recapPlayer = m.newYearRecapPlayer(message.stats, home, m.recapAccount, now, progress)
	return m.recapPlayer.(*recap.Player).Init()
}

func (m *Model) recordYearRecapSeen() bubbletea.Cmd {
	if m == nil || m.recapPreferenceSeen || m.onWriteSettings == nil {
		return nil
	}
	return m.saveConfigPanelPreference("tui.recap_2026_seen", true)
}

func (m *Model) closeYearRecap() {
	if m.recapPlayer == nil {
		return
	}
	if closer, ok := m.recapPlayer.(interface{ CloseAudio() }); ok {
		closer.CloseAudio()
	}
	if canceler, ok := m.recapPlayer.(interface{ Cancel() }); ok {
		canceler.Cancel()
	}
	if cleanup, ok := m.recapPlayer.(interface{ GraphicsCleanup() string }); ok && m.petRuntime != nil {
		_ = m.petRuntime.writeTerminalSequence(cleanup.GraphicsCleanup())
	}
	m.recapGraphics = ""
	m.recapPlayer = nil
	m.recapLoadGeneration++
	m.cancelYearRecapCheck()
}

func (m *Model) cancelYearRecapCheck() {
	if m.recapCheckCancel != nil {
		close(m.recapCheckCancel)
		m.recapCheckCancel = nil
	}
	m.recapChecking = false
}

func (m *Model) updateYearRecap(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd, bool) {
	if m.recapPlayer == nil {
		return m, nil, false
	}
	if exit, ok := message.(yearRecapExitMsg); ok {
		cmd := bubbletea.Cmd(nil)
		if exit.completed {
			cmd = m.recordYearRecapSeen()
		}
		m.closeYearRecap()
		if exit.message != "" {
			m.notice = exit.message
			if exit.isError {
				m.addErrorHistoryMessage(exit.message)
			} else {
				m.addInfoHistoryMessage(exit.message)
			}
			m.refreshTranscript()
		}
		return m, cmd, true
	}
	if _, ok := message.(bubbletea.WindowSizeMsg); ok {
		m.ensureSize()
	}
	next, cmd := m.recapPlayer.Update(message)
	player, ok := next.(yearRecapPlayer)
	if !ok || player == nil {
		m.closeYearRecap()
		return m, cmd, true
	}
	m.recapPlayer = player
	if _, quitting := message.(bubbletea.QuitMsg); quitting {
		m.closeYearRecap()
	}
	return m, cmd, true
}

func recapCellRatio(cell transcript_image.CellSize) float64 {
	if cell.Width > 0 && cell.Height > 0 {
		ratio := float64(cell.Width) / float64(cell.Height)
		if ratio >= 0.25 && ratio <= 1 {
			return ratio
		}
	}
	return 0
}
