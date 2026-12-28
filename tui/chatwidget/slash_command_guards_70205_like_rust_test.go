package chatwidget

import (
	"testing"

	codextui "codex_go/tui"
)

// Rust #70205: queued commands count as dispatch-validated while a turn runs;
// session switches can leave a started turn; unavailable commands remain
// rejected until the turn finishes.
func TestSlashCommandGuardsQueueReviewPlanAndSessionLeavesLikeRust(t *testing.T) {
	sideBlocked := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:                codextui.CommandReview,
		CommandName:            "review",
		ActiveSideConversation: true,
	})
	if sideBlocked.Allowed || sideBlocked.ErrorMessage != "'/review' is unavailable in side conversations. "+SideSlashCommandUnavailableHint || sideBlocked.DrainPendingSubmission || sideBlocked.RequestRedraw {
		t.Fatalf("side blocked = %#v", sideBlocked)
	}

	reviewSide := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:     codextui.CommandSide,
		CommandName: "side",
		ReviewMode:  true,
	})
	if reviewSide.Allowed || reviewSide.ErrorMessage != "'/side' is unavailable while code review is running." || !reviewSide.DrainPendingSubmission {
		t.Fatalf("review side = %#v", reviewSide)
	}

	runningPlan := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:     codextui.CommandPlan,
		CommandName: "plan",
		TaskRunning: true,
	})
	if !runningPlan.Allowed || runningPlan.ErrorMessage != "" {
		t.Fatalf("running plan = %#v, want allowed and queued", runningPlan)
	}
	runningReviewWithImage := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:             codextui.CommandReview,
		CommandName:         "review",
		TaskRunning:         true,
		AgentTurnRunning:    true,
		HasImageAttachments: true,
	})
	if runningReviewWithImage.Allowed || runningReviewWithImage.ErrorMessage != "'/review' is disabled while a task is in progress." {
		t.Fatalf("running review with image = %#v", runningReviewWithImage)
	}
	runningReviewWithQueued := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:            codextui.CommandReview,
		CommandName:        "review",
		TaskRunning:        true,
		HasQueuedFollowUps: true,
	})
	if runningReviewWithQueued.Allowed || runningReviewWithQueued.ErrorMessage != "'/review' is disabled while a task is in progress." {
		t.Fatalf("idle review with queued follow-ups = %#v", runningReviewWithQueued)
	}
	runningRaw := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:     codextui.CommandRaw,
		CommandName: "raw",
		TaskRunning: true,
	})
	if !runningRaw.Allowed {
		t.Fatalf("running raw = %#v, want allowed", runningRaw)
	}
	runningResume := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:          codextui.CommandResume,
		CommandName:      "resume",
		TaskRunning:      true,
		AgentTurnRunning: true,
	})
	if !runningResume.Allowed {
		t.Fatalf("running resume = %#v, want allowed while a turn runs", runningResume)
	}
	pendingResume := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:           codextui.CommandResume,
		CommandName:       "resume",
		PendingSubmission: true,
	})
	if pendingResume.Allowed || !pendingResume.RequestRedraw {
		t.Fatalf("pending resume = %#v", pendingResume)
	}
	runningDelete := GuardSlashCommandDispatch(SlashCommandGuardContext{
		Command:     codextui.CommandDelete,
		CommandName: "delete",
		TaskRunning: true,
	})
	if !runningDelete.Allowed {
		t.Fatalf("running delete = %#v, want allowed with confirmation", runningDelete)
	}
}
