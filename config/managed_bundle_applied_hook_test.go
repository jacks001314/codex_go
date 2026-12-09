package config

// Mirrors Rust #66513's pending_gateway trigger: the app server learns that the
// managed policy changed, not that a read happened, so an unchanged bundle must
// not re-announce itself on every read.

import (
	"sync"
	"testing"
)

func TestManagedBundleAppliedHookAnnouncesOnlyChangedBundles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_APP_SERVER_MANAGED_CONFIG_PATH", home+"/missing-managed.toml")
	var mu sync.Mutex
	bundle := &CloudConfigBundle{
		RequirementsTOML: CloudConfigRequirementsTOMLBundle{EnterpriseManaged: []CloudConfigFragment{
			{ID: "policy", Name: "policy", Contents: "additional_developer_instructions = 'Company requirements'"},
		}},
	}
	service := NewConfigService(home)
	service.SetCloudConfigLoader(NewCloudConfigLoader(func() (*CloudConfigBundle, error) {
		mu.Lock()
		defer mu.Unlock()
		return bundle, nil
	}))
	announcements := 0
	service.SetManagedBundleAppliedHook(func() {
		mu.Lock()
		announcements++
		mu.Unlock()
	})

	for read := 0; read < 2; read++ {
		if _, err := service.Read(&ConfigReadParams{}); err != nil {
			t.Fatalf("Read() error = %v", err)
		}
	}
	mu.Lock()
	repeated := announcements
	mu.Unlock()
	if repeated != 1 {
		t.Fatalf("announcements after repeated reads = %d, want 1 for an unchanged bundle", repeated)
	}

	mu.Lock()
	bundle = &CloudConfigBundle{
		RequirementsTOML: CloudConfigRequirementsTOMLBundle{EnterpriseManaged: []CloudConfigFragment{
			{ID: "policy", Name: "policy", Contents: "additional_developer_instructions = 'Updated requirements'"},
		}},
	}
	mu.Unlock()
	if _, err := service.Read(&ConfigReadParams{}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	mu.Lock()
	changed := announcements
	mu.Unlock()
	if changed != 2 {
		t.Fatalf("announcements after a changed bundle = %d, want 2", changed)
	}
}

func TestManagedBundleAppliedHookIgnoresEmptyBundles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_APP_SERVER_MANAGED_CONFIG_PATH", home+"/missing-managed.toml")
	service := NewConfigService(home)
	service.SetCloudConfigLoader(NewCloudConfigLoader(func() (*CloudConfigBundle, error) {
		return &CloudConfigBundle{}, nil
	}))
	announcements := 0
	service.SetManagedBundleAppliedHook(func() { announcements++ })
	if _, err := service.Read(&ConfigReadParams{}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if announcements != 0 {
		t.Fatalf("announcements for an empty bundle = %d, want none", announcements)
	}
}
