package tea

import (
	"errors"
	"testing"

	"codex_go/appserver"
	codextui "codex_go/tui"
)

func skillsCatalogForTest(name string) appserver.SkillsListResponse {
	return appserver.SkillsListResponse{Skills: []appserver.SkillsListEntry{{
		Name:    name,
		Path:    "/work/" + name + "/SKILL.md",
		Enabled: true,
	}}}
}

func skillsCatalogModel(t *testing.T, reader SkillsListReaderFunc) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	state.SetThreadID("thread-skills")
	state.SetStatus("idle")
	model := NewModel(state, Options{Width: 100, Height: 30, OnReadSkills: reader})
	model.sessionCWD = "/work"
	return model
}

// Rust #68763: opening the picker shows the cached catalog immediately and asks
// for one background refresh, so typing does not wait on a new lookup.
func TestSkillPickerShowsCachedCatalogAndRefreshesOnceLikeRust(t *testing.T) {
	calls := 0
	force := []bool{}
	model := skillsCatalogModel(t, func(cwd string, forceReload bool) (appserver.SkillsListResponse, error) {
		calls++
		force = append(force, forceReload)
		name := "alpha"
		if forceReload {
			name = "beta"
		}
		return skillsCatalogForTest(name), nil
	})
	model.composer.SetValue("$")
	runTeaCmd(t, model, model.refreshSkillPopup())
	if model.skillsInventory == nil || len(model.skillPopup.Items) != 1 || model.skillPopup.Items[0].Name != "alpha" {
		t.Fatalf("initial popup = %#v inventory=%#v", model.skillPopup, model.skillsInventory)
	}
	if calls != 1 || force[0] {
		t.Fatalf("initial lookup = %d calls, force=%v", calls, force)
	}

	// Close and reopen: the cached row appears before the refresh finishes.
	model.skillPopup = skillPopupState{}
	model.skillPopupRefreshKey = ""
	cmd := model.refreshSkillPopup()
	if len(model.skillPopup.Items) != 1 || model.skillPopup.Items[0].Name != "alpha" || model.skillPopup.Loading {
		t.Fatalf("cached popup before refresh = %#v", model.skillPopup)
	}
	if cmd == nil {
		t.Fatal("opening the cached picker did not request a background refresh")
	}
	if again := model.refreshSkillPopup(); again != nil {
		t.Fatal("typing in the open picker started a second refresh")
	}
	runTeaCmd(t, model, cmd)
	if calls != 2 || !force[1] {
		t.Fatalf("background lookup = %d calls, force=%v", calls, force)
	}
	if model.skillsInventory == nil || len(model.skillsInventory.Skills) != 1 || model.skillsInventory.Skills[0].Name != "beta" {
		t.Fatalf("refreshed inventory = %#v", model.skillsInventory)
	}
}

// A failed refresh keeps the previous entries instead of dropping the catalog.
func TestSkillPickerRefreshFailureKeepsPreviousEntriesLikeRust(t *testing.T) {
	model := skillsCatalogModel(t, func(string, bool) (appserver.SkillsListResponse, error) {
		return skillsCatalogForTest("alpha"), nil
	})
	scope := model.skillsCatalogScope()
	model.installSkillsCatalog(scope, "/work", skillsCatalogForTest("alpha"))
	model.applySkillsInventoryResult(SkillsInventoryResultMsg{
		CWD: "/work", Scope: scope, Response: appserver.SkillsListResponse{}, Err: errors.New("temporarily unavailable"),
	})
	if model.skillsInventory == nil || len(model.skillsInventory.Skills) != 1 || model.skillsInventory.Skills[0].Name != "alpha" {
		t.Fatalf("inventory after failed refresh = %#v", model.skillsInventory)
	}
	if model.skillsInventoryErr != "" {
		t.Fatalf("failed refresh surfaced %q over cached entries", model.skillsInventoryErr)
	}
}

// An empty successful list clears the source that returned it.
func TestSkillPickerEmptyRefreshClearsCatalogLikeRust(t *testing.T) {
	model := skillsCatalogModel(t, nil)
	scope := model.skillsCatalogScope()
	model.installSkillsCatalog(scope, "/work", skillsCatalogForTest("alpha"))
	model.applySkillsInventoryResult(SkillsInventoryResultMsg{CWD: "/work", Scope: scope, Response: appserver.SkillsListResponse{}})
	if model.skillsInventory == nil || len(model.skillsInventory.Skills) != 0 {
		t.Fatalf("inventory after empty refresh = %#v", model.skillsInventory)
	}
}

// Changing the signed-in account discards the catalog and ignores a lookup that
// started under the previous account.
func TestSkillPickerAccountChangeDropsCatalogAndStaleLookupLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-skills")
	state.SetStatus("idle")
	state.AccountDisplay = "first@example.com"
	model := NewModel(state, Options{Width: 100, Height: 30})
	model.sessionCWD = "/work"
	oldScope := model.skillsCatalogScope()
	oldGeneration := model.skillsInventoryGeneration
	model.installSkillsCatalog(oldScope, "/work", skillsCatalogForTest("cloud-alpha"))

	_ = model.applyAccountStatusUpdated(AccountStatusUpdatedMsg{Display: "second@example.com"})
	if model.skillsInventory != nil || model.skillsInventoryCache != nil {
		t.Fatalf("catalog survived the account change: inventory=%#v cache=%#v", model.skillsInventory, model.skillsInventoryCache)
	}
	if model.skillsInventoryGeneration == oldGeneration {
		t.Fatal("account change did not advance the lookup generation")
	}
	model.applySkillsInventoryResult(SkillsInventoryResultMsg{
		CWD: "/work", Scope: oldScope, Generation: oldGeneration, Response: skillsCatalogForTest("stale-cloud"),
	})
	if model.skillsInventory != nil {
		t.Fatalf("lookup from the previous account was installed: %#v", model.skillsInventory)
	}
}

// Catalogs are stored per backend, so switching back restores that backend's
// own list instead of showing the destination's skills.
func TestSkillCatalogsStayPerBackendLikeRust(t *testing.T) {
	model := skillsCatalogModel(t, nil)
	backendA := codextui.NewBackendID()
	backendB := codextui.NewBackendID()
	model.backendID = backendA
	scopeA := model.skillsCatalogScope()
	model.installSkillsCatalog(scopeA, "/work", skillsCatalogForTest("alpha"))
	model.backendID = backendB
	scopeB := model.skillsCatalogScope()
	model.installSkillsCatalog(scopeB, "/work", skillsCatalogForTest("beta"))
	if scopeA == scopeB {
		t.Fatal("backend identities shared a skill scope")
	}
	model.backendID = backendA
	model.restoreSkillsCatalogForCurrentConnection()
	if model.skillsInventory == nil || len(model.skillsInventory.Skills) != 1 || model.skillsInventory.Skills[0].Name != "alpha" {
		t.Fatalf("restored backend A catalog = %#v", model.skillsInventory)
	}
}
