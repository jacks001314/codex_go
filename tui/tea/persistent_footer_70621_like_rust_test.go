package tea

import (
	"fmt"
	"strings"
	"testing"
	"time"

	bubbletea "charm.land/bubbletea/v2"
	"codex_go/appserver"
	"codex_go/protocol"
	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
	bottompane "codex_go/tui/bottom_pane"
	"codex_go/tui/keymsg"
)

func persistentFooterModel(t *testing.T, width int, effort string) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	state.SetThreadID("thread-persistent")
	state.Model = "gpt-5"
	state.ReasoningEffort = effort
	state.SetStatus("idle")
	model := NewModel(state, Options{Width: width, Height: 24, LocalDaemonSession: true, OnAgentsOverviewRefresh: func(string) ([]agentsoverview.Row, error) { return nil, nil }})
	model.terminalFocused = true
	return model
}

func persistentFooterModelWithMessages(t *testing.T, width int, effort string) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	state.SetThreadID("thread-persistent")
	state.Model = "gpt-5"
	state.ReasoningEffort = effort
	state.SetStatus("idle")
	for i := 0; i < 40; i++ {
		state.AddMessage(codextui.RoleSystem, fmt.Sprintf("event %02d\nmore detail", i))
	}
	model := NewModel(state, Options{Width: width, Height: 12, LocalDaemonSession: true, OnAgentsOverviewRefresh: func(string) ([]agentsoverview.Row, error) { return nil, nil }})
	model.terminalFocused = true
	return model
}

func wideAmbiguousFooterWidth(row string) int {
	return codextui.DisplayWidth(row) + strings.Count(row, "\u221e")
}

// TestPersistentIdleFooterStaysOnOneRowLikeRust covers #70621 at width=177:
// the idle persistent indicator ends both scrolled and latest footer rows and
// still fits when the infinity glyph renders two cells wide.
func TestPersistentIdleFooterStaysOnOneRowLikeRust(t *testing.T) {
	for _, mode := range []string{"scrolled", "latest"} {
		t.Run(mode, func(t *testing.T) {
			model := persistentFooterModelWithMessages(t, 177, "persistent")
			model.viewString()
			model.ideContext.Enabled = false
			if mode == "scrolled" {
				model.activityFollow = false
				model.transcript.SetYOffset(2)
			}
			view := utilsStripANSI(model.viewString())
			rows := strings.Split(view, "\n")
			row := strings.TrimRight(rows[len(rows)-1], " ")
			if !strings.HasSuffix(row, "\u221e Persistent") {
				t.Fatalf("footer row = %q, want suffix %q\n%s", row, "\u221e Persistent", view)
			}
			if got := wideAmbiguousFooterWidth(row); got != 177 {
				t.Fatalf("wide ambiguous footer width = %d, want 177: %q", got, row)
			}
		})
	}
}

// TestPersistentSleepingFooterMatchesRustSnapshots covers #70621 at width=64:
// scrolled and latest rows share persistent | separators, the spare infinity
// column, and the left-for-agents label.
func TestPersistentSleepingFooterMatchesRustSnapshots(t *testing.T) {
	model := persistentFooterModelWithMessages(t, 64, "persistent")
	model.State.SetStatus("running")
	model.Update(ThreadEventMsg{Event: protocol.TurnStarted()})
	if !model.persistentTurn || !model.isAgentTurnRunning() {
		t.Fatalf("turn setup persistentTurn=%v agentRunning=%v status=%q", model.persistentTurn, model.isAgentTurnRunning(), model.State.Status)
	}
	model.ideContext.Enabled = true
	model.Update(ThreadEventMsg{Event: protocol.ItemStarted(protocol.ThreadItem{ID: "sleep-1", Type: "sleep"})})
	if model.sleepItemID != "sleep-1" {
		t.Fatalf("sleep item = %q, want sleep-1", model.sleepItemID)
	}
	if got := bottomIndicatorText(model); got != "\u221e Sleeping | IDE context" {
		t.Fatalf("sleeping indicator = %q", got)
	}

	// Exact Rust 64-column scrolled row. Go's existing transcript-follow footer
	// keeps "Earlier messages available." whenever YOffset > 0, so exercise the
	// shared footer composer directly with Rust's paging line.
	const wantScrolled = "  enter/esc latest | ? shortcuts       \u221e Sleeping | IDE context"
	if got := utilsStripANSI(model.renderFooterHelpSection("enter/esc latest | ? shortcuts", false)); got != wantScrolled {
		t.Fatalf("scrolled footer layout = %q, want %q", got, wantScrolled)
	}

	// The full scrolled frame must still keep the persistent indicator on one
	// row and inside the wide-ambiguous 64-column terminal.
	scrolled := model
	scrolled.viewString()
	scrolled.activityFollow = false
	scrolled.transcript.SetYOffset(1)
	scrolledView := utilsStripANSI(scrolled.viewString())
	scrolledRow := strings.TrimRight(lastNonEmptyRow(scrolledView), " ")
	if !strings.HasSuffix(scrolledRow, "\u221e Sleeping | IDE context") {
		t.Fatalf("scrolled frame footer = %q, want persistent IDE suffix\n%s", scrolledRow, scrolledView)
	}
	if got := wideAmbiguousFooterWidth(scrolledRow); got > 64 {
		t.Fatalf("wide ambiguous scrolled footer width = %d, want <= 64: %q", got, scrolledRow)
	}

	latest := persistentFooterModelWithMessages(t, 64, "persistent")
	latest.State.SetStatus("running")
	latest.Update(ThreadEventMsg{Event: protocol.TurnStarted()})
	latest.ideContext.Enabled = true
	latest.Update(ThreadEventMsg{Event: protocol.ItemStarted(protocol.ThreadItem{ID: "sleep-1", Type: "sleep"})})
	latest.viewString()
	latestView := utilsStripANSI(latest.viewString())
	latestRow := strings.TrimRight(lastNonEmptyRow(latestView), " ")
	const wantLatest = "  left for agents | ? for shortcuts    \u221e Sleeping | IDE context"
	if latestRow != wantLatest {
		t.Fatalf("latest footer row = %q, want %q\n%s", latestRow, wantLatest, latestView)
	}
	if got := wideAmbiguousFooterWidth(latestRow); got > 64 {
		t.Fatalf("wide ambiguous footer width = %d, want <= 64: %q", got, latestRow)
	}
}

func bottomIndicatorText(model *Model) string {
	if model == nil {
		return ""
	}
	return model.footerIndicatorLine()
}

func lastNonEmptyRow(view string) string {
	rows := strings.Split(view, "\n")
	for i := len(rows) - 1; i >= 0; i-- {
		if strings.TrimSpace(rows[i]) != "" {
			return rows[i]
		}
	}
	return ""
}

// TestPersistentRunningFooterShowsCompactElapsedLikeRust covers #68698/#70621:
// a running persistent turn shows the compact elapsed clock with a blank
// prefix (so wide infinity glyph width does not shift the timer digits).
func TestPersistentRunningFooterShowsCompactElapsedLikeRust(t *testing.T) {
	base := time.Unix(1_000, 0)
	now := base
	model := persistentFooterModel(t, 100, "persistent")
	model.now = func() time.Time { return now }
	model.State.SetStatus("running")
	model.Update(ThreadEventMsg{Event: protocol.TurnStarted()})
	model.taskStartedAt = base
	model.statusTimer.ResetAt(135*time.Second, base)
	if got := bottomIndicatorText(model); got != "  Persistent (2m 15s)" {
		t.Fatalf("running persistent = %q, want %q", got, "  Persistent (2m 15s)")
	}
	if got := utilsStripANSI(model.viewString()); !strings.Contains(got, "  Persistent (2m 15s)") {
		t.Fatalf("view missing running persistent indicator:\n%s", got)
	}

	// A zero-second running turn still uses the elapsed variant rather than idle.
	model.statusTimer.ResetAt(0, base)
	if got := bottomIndicatorText(model); got != "  Persistent (0s)" {
		t.Fatalf("zero-second persistent = %q, want %q", got, "  Persistent (0s)")
	}
}

// TestPersistentIndicatorPrecedenceAndLifecycle covers the #67313 priority and
// sleep lifecycle: ordinary goals win, non-persistent turns hide it, plan mode
// suppresses it, and only the matching sleep item clears sleeping.
func TestPersistentIndicatorPrecedenceAndLifecycle(t *testing.T) {
	// A non-persistent running turn never displays persistent indicator.
	normal := persistentFooterModel(t, 100, "medium")
	normal.State.SetStatus("running")
	normal.Update(ThreadEventMsg{Event: protocol.TurnStarted()})
	if got := bottomIndicatorText(normal); got != "" {
		t.Fatalf("normal turn indicator = %q, want empty", got)
	}

	// Idle persistent selection shows infinity Persistent.
	idle := persistentFooterModel(t, 100, "persistent")
	if got := bottomIndicatorText(idle); got != "\u221e Persistent" {
		t.Fatalf("idle persistent indicator = %q", got)
	}

	// Plan mode with collaboration_modes enabled suppresses the persistent footer.
	plan := persistentFooterModel(t, 100, "persistent")
	plan.State.PlanMode = true
	plan.featureSettings = map[string]bool{"collaboration_modes": true}
	if got := bottomIndicatorText(plan); got != "" {
		t.Fatalf("plan mode persistent indicator = %q, want empty", got)
	}
	// Plan mode suppresses persistent while collaboration_modes is enabled.
	// With the feature disabled, Go's existing State.EffectiveReasoningEffort()
	// substitutes Plan mode's default medium, so Rust's persistent selection is
	// no longer visible through the shared selected-effort helper.
	plan.featureSettings = nil
	if got := bottomIndicatorText(plan); got != "" {
		t.Fatalf("collaboration_modes off indicator = %q, want empty", got)
	}

	// Ordinary goal indicator takes precedence over persistent.
	goal := persistentFooterModel(t, 100, "persistent")
	goal.featureSettings = map[string]bool{"goals": true}
	goal.goalObservedAt = time.Unix(1_000, 0)
	goal.currentGoal = &appserver.Goal{
		ThreadID:        "thread-persistent",
		Objective:       "keep moving",
		Status:          appserver.GoalActive,
		TimeUsedSeconds: 5,
	}
	if got := bottomIndicatorText(goal); !strings.HasPrefix(got, "Pursuing goal") {
		t.Fatalf("goal indicator = %q, want ordinary goal", got)
	}
	goal.featureSettings = map[string]bool{"goals": false}
	if got := bottomIndicatorText(goal); got != "\u221e Persistent" {
		t.Fatalf("goals off indicator = %q, want persistent", got)
	}

	// Sleep lifecycle: matching completion clears; non-matching completion does not.
	running := persistentFooterModel(t, 100, "persistent")
	running.State.SetStatus("running")
	running.Update(ThreadEventMsg{Event: protocol.TurnStarted()})
	running.Update(ThreadEventMsg{Event: protocol.ItemStarted(protocol.ThreadItem{ID: "sleep-1", Type: "sleep"})})
	if got := bottomIndicatorText(running); got != "\u221e Sleeping" {
		t.Fatalf("started sleep indicator = %q", got)
	}
	running.Update(ThreadEventMsg{Event: protocol.ItemCompleted(protocol.ThreadItem{ID: "other", Type: "sleep"})})
	if got := bottomIndicatorText(running); got != "\u221e Sleeping" {
		t.Fatalf("non-matching sleep completion cleared sleeping: %q", got)
	}
	running.Update(ThreadEventMsg{Event: protocol.ItemCompleted(protocol.ThreadItem{ID: "sleep-1", Type: "sleep"})})
	if got := bottomIndicatorText(running); got != "  Persistent (0s)" {
		t.Fatalf("completed sleep indicator = %q", got)
	}

	// Terminal completion clears both persistent turn flags even on failure.
	running.Update(TurnCompletedMsg{ThreadID: "thread-persistent", Failed: true})
	if running.persistentTurn || running.sleepItemID != "" {
		t.Fatalf("completed persistent state = %v/%q", running.persistentTurn, running.sleepItemID)
	}
}

// TestPersistentTurnPinsRequestAndAcceptedEffortLikeRust covers #67313: the
// request's selected effort is pinned before turn.started, while a
// replayed/automatic turn derives the pin from accepted settings.
func TestPersistentTurnPinsRequestAndAcceptedEffortLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-cloud")
	state.Model = "gpt-accepted"
	state.ReasoningEffort = "medium"
	state.SetStatus("idle")
	var submitted []SubmitRequest
	model := NewModel(state, Options{
		Width:  100,
		Height: 24,
		OnSubmitRequest: func(request SubmitRequest) bubbletea.Cmd {
			submitted = append(submitted, request)
			return nil
		},
	})
	model.submitRequest(SubmitRequest{Prompt: "continue", ReasoningEffort: "persistent"}, false)
	if len(submitted) != 1 || !model.persistentTurn || !model.userTurnPendingStart {
		t.Fatalf("submission = %#v persistent=%v pending=%v", submitted, model.persistentTurn, model.userTurnPendingStart)
	}
	model.Update(ThreadEventMsg{Event: protocol.TurnStarted()})
	state.ReasoningEffort = "medium"
	if !model.persistentTurn {
		t.Fatal("turn.started did not keep the submission's pinned persistent selection")
	}
	// A replayed turn with no pending submission derives from accepted settings.
	model.State.SetStatus("idle")
	model.persistentTurn = false
	state.ReasoningEffort = "persistent"
	model.Update(ThreadEventMsg{Event: protocol.TurnStarted()})
	if !model.persistentTurn {
		t.Fatal("replayed turn did not derive persistent from accepted settings")
	}
}

// TestPersistentTurnTabSteersOrdinaryPromptLikeRust covers #67313's Tab behavior.
func TestPersistentTurnTabSteersOrdinaryPromptLikeRust(t *testing.T) {
	now := time.Unix(0, 0)
	var submitted, steered []SubmitRequest
	model := persistentFooterModel(t, 100, "persistent")
	model.now = func() time.Time { return now }
	model.onSubmitRequest = func(request SubmitRequest) bubbletea.Cmd {
		submitted = append(submitted, request)
		return nil
	}
	model.onSteerRequest = func(request SubmitRequest, _ string) error {
		steered = append(steered, request)
		return nil
	}
	model.State.SetStatus("running")
	model.Update(ThreadEventMsg{Event: protocol.TurnStarted()})
	model.composer.SetValue("steer me")
	now = now.Add(bottompane.PasteBurstCharInterval + time.Millisecond)
	_, cmd := model.Update(key(keymsg.KeyTab))
	if cmd != nil {
		_ = cmd()
	}
	if len(steered) != 1 || steered[0].Prompt != "steer me" || !steered[0].DuringTurn {
		t.Fatalf("persistent Tab steers = %#v", steered)
	}
	if len(submitted) != 0 {
		t.Fatalf("persistent Tab submitted = %#v", submitted)
	}
}
