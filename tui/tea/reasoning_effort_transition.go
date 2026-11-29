package tea

import (
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	codextui "codex_go/tui"
	bottompane "codex_go/tui/bottom_pane"
	chatwidget "codex_go/tui/chatwidget"
)

// reasoningEffortTransitionDuration is Rust's complete status-line sequence:
// 620ms scroll, 700ms assembly, 360ms hold, 340ms fade, 480ms status restore.
const reasoningEffortTransitionDuration = 2500 * time.Millisecond

const reasoningEffortOutgoingDuration = 620 * time.Millisecond

type reasoningEffortTier uint8

const (
	reasoningEffortNone reasoningEffortTier = iota
	reasoningEffortMax
	reasoningEffortUltra
)

func reasoningEffortTierFor(effort string) reasoningEffortTier {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "max":
		return reasoningEffortMax
	case "ultra":
		return reasoningEffortUltra
	default:
		return reasoningEffortNone
	}
}

func (tier reasoningEffortTier) label() string {
	if tier == reasoningEffortUltra {
		return "U L T R A"
	}
	return "M A X"
}

type reasoningEffortStatusTransition struct {
	tier     reasoningEffortTier
	outgoing bottompane.StatusLine
	started  time.Time
}

// setReasoningEffortBaseline records a restored tier without starting or
// retaining animation state (Rust set_active_reasoning_effort_baseline).
func (m *Model) setReasoningEffortBaseline(effort string) {
	if m == nil {
		return
	}
	m.reasoningEffortTier = reasoningEffortTierFor(effort)
	m.reasoningEffortObserved = true
	m.reasoningEffortTransition = nil
	m.refreshComposerPrompt()
}

// applyActiveReasoningEffort runs before State receives the new effort, so a
// live tier change can capture the outgoing native status line. Historical
// replay establishes the new baseline immediately and cancels stale effects.
func (m *Model) applyActiveReasoningEffort(effort string, replay chatwidget.ReplayKind) {
	if m == nil {
		return
	}
	if replay != chatwidget.ReplayNone {
		m.setReasoningEffortBaseline(effort)
		return
	}
	tier := reasoningEffortTierFor(effort)
	baseline := !m.reasoningEffortObserved
	m.reasoningEffortObserved = true
	if tier == m.reasoningEffortTier {
		return
	}
	m.reasoningEffortTier = tier
	m.reasoningEffortTransition = nil
	if !baseline && tier != reasoningEffortNone && m.animationsEnabled && m.effects.Effort && m.statusLineExtension == nil {
		outgoing, ok := m.cachedNativeReasoningEffortStatusLine()
		if !ok {
			result := m.refreshStatusControls()
			outgoing, ok = result.StatusLine.AsNative()
			ok = ok && result.StatusLineRendered
		}
		if ok {
			m.reasoningEffortTransition = &reasoningEffortStatusTransition{tier: tier, outgoing: outgoing}
		}
	}
	m.refreshComposerPrompt()
}

func (m *Model) cachedNativeReasoningEffortStatusLine() (bottompane.StatusLine, bool) {
	if m == nil || m.statusControls == nil || !m.statusControls.LastStatusLineRendered {
		return bottompane.StatusLine{}, false
	}
	return m.statusControls.LastStatusLine.AsNative()
}

// syncReasoningEffortFromState catches local picker/command updates that write
// session state directly. Server settings call applyActiveReasoningEffort before
// the write so they can always capture the outgoing footer; local updates have
// the last rendered native line cached in statusControls.
func (m *Model) syncReasoningEffortFromState() {
	if m == nil || m.State == nil {
		return
	}
	if reasoningEffortTierFor(m.State.EffectiveReasoningEffort()) == m.reasoningEffortTier {
		return
	}
	m.applyActiveReasoningEffort(m.State.EffectiveReasoningEffort(), chatwidget.ReplayNone)
}

// renderReasoningEffortStatusTransition projects the bounded Go equivalent of
// Rust's native footer animation: the first frame retains the outgoing line,
// the middle phase shows the tier label, and the last phase restores the live
// status. Its clock starts only once the ordinary composer footer is visible.
func (m *Model) renderReasoningEffortStatusTransition(current string) string {
	if m == nil || m.reasoningEffortTransition == nil || !m.reasoningEffortTransitionVisible() {
		return current
	}
	transition := m.reasoningEffortTransition
	now := m.currentTime()
	if transition.started.IsZero() {
		return transition.outgoing.RenderStyled(statusThreadColorSGR(m), func(value bottompane.StatusLineAccent) string {
			return statusLineAccentSGR(m.tuiTheme, value)
		}, false)
	}
	elapsed := now.Sub(transition.started)
	if elapsed >= reasoningEffortTransitionDuration {
		m.reasoningEffortTransition = nil
		return current
	}
	if elapsed < reasoningEffortOutgoingDuration {
		accent := func(value bottompane.StatusLineAccent) string {
			return statusLineAccentSGR(m.tuiTheme, value)
		}
		return transition.outgoing.RenderStyled(statusThreadColorSGR(m), accent, false)
	}
	// Preserve the observable assembly/hold phase without importing the large
	// Wave/Aurora/Pulse canvas implementation. It stays single-row and centered.
	if elapsed < reasoningEffortTransitionDuration-480*time.Millisecond {
		width := max(m.width-2, 1)
		label := transition.tier.label()
		return lipgloss.NewStyle().Bold(true).Width(width).Align(lipgloss.Center).Render(label)
	}
	return current
}

func (m *Model) startReasoningEffortStatusTransition() {
	if m == nil || m.reasoningEffortTransition == nil || !m.reasoningEffortTransitionVisible() || !m.reasoningEffortTransition.started.IsZero() {
		return
	}
	m.reasoningEffortTransition.started = m.currentTime()
}

func statusThreadColorSGR(m *Model) string {
	if m == nil || m.State == nil || strings.TrimSpace(m.State.ThreadID) == "" {
		return ""
	}
	return codextui.ThreadColorSGR(codextui.ThreadColorForTheme(m.State.ThreadID, m.tuiTheme))
}

func (m *Model) reasoningEffortTransitionVisible() bool {
	return m != nil && m.modal == nil && !m.editorActive && !m.windowsSandboxSetupActive &&
		m.warningsView == nil && m.providerError == nil && !m.readOnlyThread && !m.threadUnavailable
}
