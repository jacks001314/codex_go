package tea

import (
	"errors"
	"testing"

	codextui "codex_go/tui"
)

// commandCenterAutoCloseModel builds a docked workspace model with the
// auto-close preference seeded from `tui.close_command_center_on_chat_switch`.
func commandCenterAutoCloseModel(t *testing.T, enabled bool) *Model {
	t.Helper()
	model := newAgentsOverviewDockModel(t, 120)
	model.closeCommandCenterOnChatSwitch = enabled
	return model
}

// selectCommandCenterThread drives the real selection path and hands back the
// switch result message the resume command would deliver.
func selectCommandCenterThread(t *testing.T, model *Model, threadID string) AgentSwitchResultMsg {
	t.Helper()
	if cmd := model.openAgentsOverviewThread(threadID); cmd == nil && model.agentsOverviewOpening != threadID {
		t.Fatalf("selecting %q did not start a resume", threadID)
	}
	if model.agentsOverviewPendingDockSelection == nil {
		t.Fatalf("selecting %q recorded no docked selection", threadID)
	}
	return AgentSwitchResultMsg{
		ThreadID: threadID,
		Response: AgentThreadSwitchResponse{
			Entry:    codextui.AgentThreadEntry{ThreadID: threadID, ParentThreadID: "parent-a"},
			Messages: []codextui.Message{{Role: codextui.RoleAssistant, Text: "task reply"}},
			Status:   "idle",
		},
	}
}

// Rust #67936: the row only exists when the owned workspace is available, and
// the toggle saves `tui.close_command_center_on_chat_switch` immediately.
func TestCommandCenterAutoCloseSettingLikeRust(t *testing.T) {
	var edits []SettingsEdit
	model := NewModel(codextui.NewState(nil), Options{
		Width:  100,
		Height: 30,
		OnWriteSettings: func(next []SettingsEdit) (SettingsWriteResult, error) {
			edits = append([]SettingsEdit(nil), next...)
			return SettingsWriteResult{FilePath: "/tmp/config.toml"}, nil
		},
	})
	rowLabel := "Auto-close Command Center"
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: false}
	if model.configPanelWorkspaceEnabled() {
		t.Fatal("workspace unexpectedly enabled without the feature")
	}
	for _, row := range model.configPanelAllRows() {
		if row.label == rowLabel {
			t.Fatal("auto-close row listed without the owned workspace")
		}
	}
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: true}
	if !model.configPanelWorkspaceEnabled() {
		t.Fatal("workspace unexpectedly disabled with the feature")
	}
	found := false
	for _, row := range model.configPanelAllRows() {
		if row.label == rowLabel {
			found = true
			if row.description != "Close the sidebar after you switch chats in /agents" {
				t.Fatalf("row description = %q", row.description)
			}
		}
	}
	if !found {
		t.Fatal("auto-close row missing with the owned workspace")
	}
	row := configPanelRowByLabel(t, rowLabel)
	if got := model.configPanelValue(row); got != "[ ] Off" {
		t.Fatalf("initial value = %q, want Off", got)
	}
	model.openConfigPanel()
	runTeaCmd(t, model, model.activateConfigRow(row))
	if len(edits) != 1 || edits[0].KeyPath != "tui.close_command_center_on_chat_switch" || edits[0].Value != true {
		t.Fatalf("toggle edits = %#v", edits)
	}
	if !model.closeCommandCenterOnChatSwitch {
		t.Fatal("toggle did not enable the live preference")
	}
	if got := model.configPanelValue(row); got != "[x] On" {
		t.Fatalf("toggled value = %q, want On", got)
	}
}

// Rust #67936: the setting is off by default, so a successful switch keeps the
// sidebar open.
func TestCommandCenterKeepsSidebarOpenByDefaultLikeRust(t *testing.T) {
	model := commandCenterAutoCloseModel(t, false)
	result := selectCommandCenterThread(t, model, "task-a")
	model.Update(result)
	if model.agentsOverview == nil || !model.agentsOverviewWorkspaceOpen() {
		t.Fatal("default preference closed the Command Center")
	}
	if model.agentsOverviewDockFocus != agentsOverviewDockConversation {
		t.Fatalf("dock focus = %q, want the conversation", model.agentsOverviewDockFocus)
	}
}

// Rust #67936: with the preference on, the sidebar closes once the selected
// chat is on screen.
func TestCommandCenterClosesAfterChatSwitchLikeRust(t *testing.T) {
	model := commandCenterAutoCloseModel(t, true)
	result := selectCommandCenterThread(t, model, "task-a")
	model.Update(result)
	if model.agentsOverview != nil {
		t.Fatal("auto-close left the Command Center open after the switch")
	}
}

// Rust #67936: a pending selection cannot close a sidebar the user reopened in
// the meantime, because the reopened dock has a new identity.
func TestCommandCenterReopenedWhileSelectionPendingStaysOpenLikeRust(t *testing.T) {
	model := commandCenterAutoCloseModel(t, true)
	result := selectCommandCenterThread(t, model, "task-a")
	pendingDockID := model.agentsOverviewDockGeneration
	model.applyAgentsCommand()
	if model.agentsOverviewDockGeneration == pendingDockID {
		t.Fatal("reopening the Command Center did not issue a new dock identity")
	}
	model.Update(result)
	if model.agentsOverview == nil {
		t.Fatal("a pending selection closed the reopened sidebar")
	}
}

// Rust #67936: failed or cancelled switches leave the sidebar open.
func TestCommandCenterFailedSwitchKeepsSidebarOpenLikeRust(t *testing.T) {
	model := commandCenterAutoCloseModel(t, true)
	result := selectCommandCenterThread(t, model, "task-a")
	result.Err = errors.New("resume failed")
	model.Update(result)
	if model.agentsOverview == nil {
		t.Fatal("a failed switch closed the Command Center")
	}
	if model.agentsOverviewPendingDockSelection != nil {
		t.Fatal("a failed switch kept the pending docked selection")
	}
}
