package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigBatchWriteManagedFeatureValidationUsesOnlyWrittenValuesLikeRust
// mirrors Rust #65740 (app-server config_manager_service::persist_user_edits and
// core managed_features): a stale user feature value that managed requirements
// normalize at runtime must not block an unrelated batch, while an explicitly
// written conflict for the same feature must reject the whole batch.
func TestConfigBatchWriteManagedFeatureValidationUsesOnlyWrittenValuesLikeRust(t *testing.T) {
	home := t.TempDir()
	configPath := ConfigPath(home)
	initial := strings.Join([]string{
		`experimental_use_unified_exec_tool = false`,
		`[features]`,
		`in_app_updates = false`,
		``,
	}, "\n")
	if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	requirements := strings.Join([]string{
		`[features]`,
		`in_app_updates = true`,
		`unified_exec = true`,
		``,
	}, "\n")
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(requirements), 0o600); err != nil {
		t.Fatalf("write requirements.toml: %v", err)
	}
	service := NewConfigService(home)

	response, err := service.BatchWrite(&ConfigBatchWriteParams{Edits: []ConfigEdit{
		{KeyPath: "model", Value: "test-model", MergeStrategy: MergeUpsert},
		{KeyPath: "model_reasoning_effort", Value: "high", MergeStrategy: MergeUpsert},
		{KeyPath: "hide_agent_reasoning", Value: true, MergeStrategy: MergeUpsert},
		{KeyPath: "desktop.appearanceTheme", Value: "dark", MergeStrategy: MergeUpsert},
		{KeyPath: "desktop.selected-avatar-id", Value: "codex", MergeStrategy: MergeUpsert},
		{KeyPath: "plugins.sample@catalog.enabled", Value: true, MergeStrategy: MergeUpsert},
		{KeyPath: `projects."/tmp/sample".trust_level`, Value: "trusted", MergeStrategy: MergeUpsert},
		{KeyPath: "features", Value: map[string]any{"view_image": true}, MergeStrategy: MergeUpsert},
	}})
	if err != nil {
		t.Fatalf("unrelated BatchWrite() error = %v", err)
	}
	if response == nil || response.Status != WriteOK {
		t.Fatalf("unrelated BatchWrite() response = %+v, want ok", response)
	}

	persisted, err := loadConfigFile(configPath)
	if err != nil {
		t.Fatalf("load persisted config: %v", err)
	}
	features, ok := persisted["features"].(map[string]any)
	if !ok {
		t.Fatalf("persisted features = %#v, want table", persisted["features"])
	}
	if features["in_app_updates"] != false || features["view_image"] != true {
		t.Fatalf("persisted features = %#v, want stale in_app_updates=false preserved and view_image=true written", features)
	}
	if persisted["model"] != "test-model" || persisted["model_reasoning_effort"] != "high" {
		t.Fatalf("persisted model settings = %#v", persisted)
	}

	effective, err := LoadEffectiveWithOptions(home, nil)
	if err != nil {
		t.Fatalf("LoadEffectiveWithOptions() error = %v", err)
	}
	if !effective.FeatureSettings()["in_app_updates"] {
		t.Fatal("effective in_app_updates = false, want managed requirement true")
	}

	saved, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	for name, forbidden := range map[string]ConfigEdit{
		"no-op canonical feature write": {
			KeyPath: "features.in_app_updates", Value: false, MergeStrategy: MergeReplace,
		},
		"no-op legacy unified-exec field write": {
			KeyPath: "experimental_use_unified_exec_tool", Value: false, MergeStrategy: MergeUpsert,
		},
		"canonical unified-exec write": {
			KeyPath: "features.unified_exec", Value: false, MergeStrategy: MergeReplace,
		},
		"replacement feature table": {
			KeyPath: "features", Value: map[string]any{"in_app_updates": false}, MergeStrategy: MergeReplace,
		},
		"upserted feature table": {
			KeyPath: "features", Value: map[string]any{"in_app_updates": false}, MergeStrategy: MergeUpsert,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := service.BatchWrite(&ConfigBatchWriteParams{Edits: []ConfigEdit{
				{KeyPath: "model", Value: "rejected", MergeStrategy: MergeUpsert},
				forbidden,
			}})
			var writeErr *ConfigWriteError
			if !errors.As(err, &writeErr) || writeErr.Code != ConfigWriteValidation {
				t.Fatalf("BatchWrite() error = %v, want configValidationError", err)
			}
			if !strings.Contains(err.Error(), "Invalid configuration: invalid value for `features`") {
				t.Fatalf("BatchWrite() error = %q, want Rust constraint text", err)
			}
			current, readErr := os.ReadFile(configPath)
			if readErr != nil {
				t.Fatalf("read config after rejected batch: %v", readErr)
			}
			if string(current) != string(saved) {
				t.Fatalf("config changed after rejected batch:\n%s", current)
			}
		})
	}
}

// TestConfigBatchWriteRuntimeAuthModeConflictLikeRust covers the separate
// resolve_runtime_auth_mode call Rust #65740 performs against the complete
// candidate before validating written feature values.
func TestConfigBatchWriteRuntimeAuthModeConflictLikeRust(t *testing.T) {
	home := t.TempDir()
	configPath := ConfigPath(home)
	initial := "[features.runtime_agent_instances]\nmode = \"dual_header\"\n"
	if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	requirements := "[features.runtime_agent_instances]\nenabled = true\nmode = \"assertion_only\"\n"
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(requirements), 0o600); err != nil {
		t.Fatalf("write requirements.toml: %v", err)
	}
	service := NewConfigService(home)

	_, err := service.BatchWrite(&ConfigBatchWriteParams{Edits: []ConfigEdit{{
		KeyPath: "model", Value: "gpt-new", MergeStrategy: MergeUpsert,
	}}})
	want := "Invalid configuration: invalid value for `features.runtime_agent_instances.mode`: " +
		"`DualHeader` is not in the allowed set AssertionOnly (set by managed requirements)"
	if err == nil || err.Error() != want {
		t.Fatalf("BatchWrite() error = %v, want %q", err, want)
	}
	var writeErr *ConfigWriteError
	if !errors.As(err, &writeErr) || writeErr.Code != ConfigWriteValidation {
		t.Fatalf("BatchWrite() error code = %v, want configValidationError", err)
	}
	current, readErr := os.ReadFile(configPath)
	if readErr != nil {
		t.Fatalf("read config after rejected batch: %v", readErr)
	}
	if string(current) != initial {
		t.Fatalf("config changed after rejected batch: %q", current)
	}
}

// TestConfigBatchWriteGuardianV3ShadowManagedFeatureLikeRust covers the
// structured feature projection performed by Rust FeaturesToml::entries.
// shadow_enabled is independent of guardianv3.enabled and must be checked for
// direct nested writes and whole-table edits alike.
func TestConfigBatchWriteGuardianV3ShadowManagedFeatureLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit ConfigEdit
	}{
		{
			name: "direct nested write",
			edit: ConfigEdit{KeyPath: "features.guardianv3.shadow_enabled", Value: false, MergeStrategy: MergeReplace},
		},
		{
			name: "root table upsert",
			edit: ConfigEdit{KeyPath: "features", Value: map[string]any{"guardianv3": map[string]any{"shadow_enabled": false}}, MergeStrategy: MergeUpsert},
		},
		{
			name: "root table replace",
			edit: ConfigEdit{KeyPath: "features", Value: map[string]any{"guardianv3": map[string]any{"shadow_enabled": false}}, MergeStrategy: MergeReplace},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			configPath := ConfigPath(home)
			initial := "[features.guardianv3]\nshadow_enabled = false\n"
			if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
				t.Fatalf("write config.toml: %v", err)
			}
			if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte("[features]\n\"guardianv3.shadow_enabled\" = true\n"), 0o600); err != nil {
				t.Fatalf("write requirements.toml: %v", err)
			}

			_, err := NewConfigService(home).BatchWrite(&ConfigBatchWriteParams{Edits: []ConfigEdit{tc.edit}})
			var writeErr *ConfigWriteError
			if !errors.As(err, &writeErr) || writeErr.Code != ConfigWriteValidation {
				t.Fatalf("BatchWrite() error = %v, want configValidationError", err)
			}
			if !strings.Contains(err.Error(), "features.guardianv3.shadow_enabled=false") {
				t.Fatalf("BatchWrite() error = %q, want derived shadow feature path", err)
			}
			current, readErr := os.ReadFile(configPath)
			if readErr != nil {
				t.Fatalf("read config after rejected batch: %v", readErr)
			}
			if string(current) != initial {
				t.Fatalf("config changed after rejected batch: %q", current)
			}
		})
	}

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte("[features]\n\"guardianv3.shadow_enabled\" = true\n"), 0o600); err != nil {
		t.Fatalf("write requirements.toml: %v", err)
	}
	_, err := NewConfigService(home).BatchWrite(&ConfigBatchWriteParams{Edits: []ConfigEdit{{
		KeyPath: "features.guardianv3.shadow_enabled", Value: true, MergeStrategy: MergeUpsert,
	}}})
	if err != nil {
		t.Fatalf("matching BatchWrite() error = %v", err)
	}
	effective, err := LoadEffectiveWithOptions(home, nil)
	if err != nil {
		t.Fatalf("LoadEffectiveWithOptions() error = %v", err)
	}
	if !effective.FeatureSettings()["guardianv3.shadow_enabled"] {
		t.Fatal("effective guardianv3.shadow_enabled = false, want true")
	}
}
