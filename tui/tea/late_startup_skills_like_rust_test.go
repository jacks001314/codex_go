package tea

import (
	"testing"

	"codex_go/appserver"
	codextui "codex_go/tui"
)

func skillsInventoryNames(response *appserver.SkillsListResponse) map[string]bool {
	names := map[string]bool{}
	if response == nil {
		return names
	}
	for _, entry := range response.Skills {
		names[entry.Name] = true
	}
	return names
}

// TestLateStartupSkillsListKeepsRefreshedInventoryLikeRust mirrors Rust #65599:
// the startup request is the only background one, so a refresh that already
// populated the list wins and the late startup response is dropped.
func TestLateStartupSkillsListKeepsRefreshedInventoryLikeRust(t *testing.T) {
	cwd := "D:/repo"
	model := NewModel(codextui.NewState(nil), Options{
		Width:             100,
		Height:            24,
		ShowSessionHeader: true,
		SessionPickerCWD:  cwd,
	})

	refreshed := appserver.SkillsListResponse{Skills: []appserver.SkillsListEntry{{
		Name: "plugin-skill", Scope: "environment", Path: cwd + "/plugins/plugin-skill/SKILL.md",
	}}}
	model.Update(SkillsListResultMsg{CWD: cwd, Response: refreshed})
	if !model.skillLoadWarningsComplete {
		t.Fatal("a refresh should close the startup skills window")
	}

	stale := appserver.SkillsListResponse{Skills: []appserver.SkillsListEntry{{
		Name: "stale-startup", Scope: "local", Path: cwd + "/.gcode/skills/stale-startup/SKILL.md",
	}}}
	model.Update(StartupSkillsListMsg{CWD: cwd, Response: stale})

	names := skillsInventoryNames(model.skillsInventory)
	if !names["plugin-skill"] {
		t.Fatalf("inventory = %#v, want the refreshed plugin skill", names)
	}
	if names["stale-startup"] {
		t.Fatalf("inventory = %#v, want the late startup response ignored", names)
	}
}
