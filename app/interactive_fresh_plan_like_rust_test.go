package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/cli"
	"codex_go/session"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

func TestInteractiveLocalFreshPlanPreparesClearThreadAndAttachmentLikeRust(t *testing.T) {
	codexHome := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	store := session.NewStore(filepath.Join(codexHome, "sessions"))
	state := &codextui.State{
		CWD:      workspace,
		Model:    "gpt-5.6-sol",
		Provider: "hlp",
	}
	const plan = "# Approved plan\n\n- PLAN_FRESH_64\n"

	msg := interactiveLocalFreshPlanCommand(&cli.RootOptions{}, state, store, codexHome, plan)()
	prepared, ok := msg.(codextea.FreshPlanPreparedMsg)
	if !ok {
		t.Fatalf("fresh-plan command returned %T, want tea.FreshPlanPreparedMsg", msg)
	}
	if prepared.Err != nil {
		t.Fatalf("fresh-plan command returned error: %v", prepared.Err)
	}
	if strings.TrimSpace(prepared.ThreadID) == "" {
		t.Fatal("fresh-plan command returned an empty thread id")
	}
	if got := prepared.Request.HistoryInitialization; got != string(session.HistoryInitializationCleared) {
		t.Fatalf("history initialization = %q, want %q", got, session.HistoryInitializationCleared)
	}
	if len(prepared.Request.InternalInputItems) != 0 {
		t.Fatalf("attachment-backed request has %d fallback items, want none", len(prepared.Request.InternalInputItems))
	}

	const prefix = "Read the approved plan at "
	const suffix = " and implement it."
	if !strings.HasPrefix(prepared.Request.Prompt, prefix) || !strings.HasSuffix(prepared.Request.Prompt, suffix) {
		t.Fatalf("fresh-plan prompt = %q, want an approved-plan file reference", prepared.Request.Prompt)
	}
	attachmentPath := strings.TrimSuffix(strings.TrimPrefix(prepared.Request.Prompt, prefix), suffix)
	if filepath.Base(attachmentPath) != "approved-plan.md" {
		t.Fatalf("fresh-plan attachment = %q, want approved-plan.md", attachmentPath)
	}
	if got, err := os.ReadFile(attachmentPath); err != nil {
		t.Fatalf("read approved-plan attachment: %v", err)
	} else if string(got) != plan {
		t.Fatalf("approved-plan attachment = %q, want %q", got, plan)
	}

	record, err := store.Read(session.ThreadID(prepared.ThreadID), true, false)
	if err != nil {
		t.Fatalf("read fresh-plan thread: %v", err)
	}
	if got := strings.TrimSpace(stringValue(record.Metadata.Extra["pending_session_start_source"])); got != "clear" {
		t.Fatalf("pending session start source = %q, want clear", got)
	}
}
