package tea

import (
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/auth"
	"codex_go/tui/recap"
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
	return m != nil && recapInSeason(m.recapProbeTime()) && m.hasChatGPTAccount &&
		!m.noAltScreen && m.readOnlyThread == false && m.providerError == nil &&
		m.activeSide == nil && !m.userTurnPendingStart && len(m.pendingSteers) == 0
}

type yearRecapLoadMsg struct {
	stats recap.Stats
	err   error
}

type yearRecapExitMsg struct{}

type yearRecapPlayer interface {
	Init() bubbletea.Cmd
	Update(bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd)
	View() bubbletea.View
}

// openYearRecap loads only aggregate local history off the event loop. The
// returned message enters the player after the TUI has closed its popup.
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
	return func() bubbletea.Msg {
		stats, err := recap.Collect(home, identity, now)
		return yearRecapLoadMsg{stats: stats, err: err}
	}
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
	m.recapShownAt = m.currentTime()
	player := recap.NewPlayer(recap.NewFilm(message.stats), recap.Options{
		Width: m.width, Height: m.height, NoAltScreen: m.noAltScreen, Clock: m.currentTime,
		Exit: func() bubbletea.Msg { return yearRecapExitMsg{} },
	})
	m.recapPlayer = player
	return player.Init()
}

func (m *Model) closeYearRecap() {
	m.recapPlayer = nil
	m.recapLoadGeneration++
}

func (m *Model) updateYearRecap(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd, bool) {
	if m.recapPlayer == nil {
		return m, nil, false
	}
	if _, exit := message.(yearRecapExitMsg); exit {
		m.closeYearRecap()
		return m, nil, true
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
