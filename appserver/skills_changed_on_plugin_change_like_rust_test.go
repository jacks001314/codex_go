package appserver

import (
	"os"
	"path/filepath"
	"testing"

	"codex_go/config"
	"codex_go/plugin"
	"codex_go/session"
)

func writeSkillsFixture(t *testing.T, root string, name string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", dir, err)
	}
	body := "---\nname: " + name + "\ndescription: " + name + " skill.\n---\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(SKILL.md) error = %v", err)
	}
}

func skillsListNames(t *testing.T, router *RuntimeRouter, cwd string) map[string]bool {
	t.Helper()
	response := router.Handle(requestWithParams(t, IntID(1), MethodSkillsList, SkillsListParams{CWDs: []string{cwd}}))
	if response.Error != nil {
		t.Fatalf("skills/list error = %+v", response.Error)
	}
	listed, ok := response.Result.(*SkillsListResponse)
	if !ok || listed == nil {
		t.Fatalf("skills/list result = %#v", response.Result)
	}
	names := make(map[string]bool, len(listed.Skills))
	for _, entry := range listed.Skills {
		names[entry.Name] = true
	}
	return names
}

// TestEffectivePluginsChangedRefreshesSkillListsLikeRust mirrors Rust #65599:
// plugin roots sit outside the file watcher, so an effective plugin change
// tells clients the skill list moved and drops the cached entries that would
// otherwise keep the new skill invisible.
func TestEffectivePluginsChangedRefreshesSkillListsLikeRust(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "skills")
	writeSkillsFixture(t, root, "alpha")
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(filepath.Join(home, "sessions"))),
		Config:       config.NewConfigService(home),
		Skills:       NewSkillsService([]string{root}),
		Plugins:      plugin.NewPluginService(),
		ThreadStatus: NewThreadStatusManager(),
	})
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)

	if names := skillsListNames(t, router, home); !names["alpha"] {
		t.Fatalf("initial skills = %#v, want alpha", names)
	}

	// Installing plugin metadata makes the cached skill visible without a
	// filesystem event the watcher could observe.
	writeSkillsFixture(t, root, "beta")
	if names := skillsListNames(t, router, home); names["beta"] {
		t.Fatalf("skills = %#v, want the cached view before the plugin change", names)
	}

	router.effectivePluginsChanged()
	waitForNotificationMethod(t, sink, NotificationSkillsChanged)

	if names := skillsListNames(t, router, home); !names["alpha"] || !names["beta"] {
		t.Fatalf("skills after plugin change = %#v, want both skills", names)
	}
}
