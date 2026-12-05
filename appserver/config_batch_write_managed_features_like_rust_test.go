package appserver

import (
	"os"
	"path/filepath"
	"testing"

	"codex_go/config"

	toml "github.com/pelletier/go-toml/v2"
)

// TestRuntimeRouterConfigBatchWriteManagedFeaturePolicyLikeRust mirrors Rust
// #65740 at the app-server RPC boundary. The batch only validates feature
// values it actually writes, so a stale local value overridden by managed
// requirements does not block a model settings update. Writing the conflicting
// value itself still returns configValidationError and leaves the file intact.
func TestRuntimeRouterConfigBatchWriteManagedFeaturePolicyLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name     string
		local    bool
		required bool
	}{
		{name: "stale local false", local: false, required: true},
		{name: "matching required true", local: true, required: true},
		{name: "matching required false", local: false, required: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			configPath := config.ConfigPath(home)
			body := "[features]\nin_app_updates = " + managedFeatureBoolLiteral(tc.local) + "\n"
			if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
				t.Fatalf("write config.toml: %v", err)
			}
			if err := os.WriteFile(
				filepath.Join(home, "requirements.toml"),
				[]byte("[features]\nin_app_updates = "+managedFeatureBoolLiteral(tc.required)+"\n"),
				0o600,
			); err != nil {
				t.Fatalf("write requirements.toml: %v", err)
			}
			router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})

			written := router.Handle(requestWithParams(t, IntID(1), MethodConfigBatchWrite, config.ConfigBatchWriteParams{
				Edits: []config.ConfigEdit{
					{KeyPath: "model", Value: "gpt-new", MergeStrategy: config.MergeUpsert},
					{KeyPath: "model_reasoning_effort", Value: "medium", MergeStrategy: config.MergeUpsert},
				},
				ReloadUserConfig: true,
			}))
			if written.Error != nil {
				t.Fatalf("config/batchWrite error: %+v", written.Error)
			}
			if response := written.Result.(*config.ConfigWriteResponse); response.Status != config.WriteOK {
				t.Fatalf("config/batchWrite result = %+v, want ok", response)
			}

			persistedBeforeControl, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("read config after batch: %v", err)
			}
			var persisted map[string]any
			if err := toml.Unmarshal(persistedBeforeControl, &persisted); err != nil {
				t.Fatalf("decode persisted config: %v", err)
			}
			if persisted["model"] != "gpt-new" || persisted["model_reasoning_effort"] != "medium" {
				t.Fatalf("persisted config = %#v", persisted)
			}

			denied := router.Handle(requestWithParams(t, IntID(2), MethodConfigValueWrite, config.ConfigValueWriteParams{
				KeyPath:       "features.in_app_updates",
				Value:         !tc.required,
				MergeStrategy: config.MergeReplace,
			}))
			if denied.Error == nil || denied.Error.Code != JSONRPCInvalidParamsErrorCode {
				t.Fatalf("conflicting config/value/write error = %+v", denied.Error)
			}
			if got := denied.Error.Data["config_write_error_code"]; got != string(config.ConfigWriteValidation) {
				t.Fatalf("conflicting write data = %#v, want %s", denied.Error.Data, config.ConfigWriteValidation)
			}
			wantMessage := "Invalid configuration: invalid value for `features`: " +
				"`features.in_app_updates=" + managedFeatureBoolLiteral(!tc.required) +
				"` is not in the allowed set [in_app_updates=" + managedFeatureBoolLiteral(tc.required) + "] " +
				"(set by managed requirements)"
			if denied.Error.Message != wantMessage {
				t.Fatalf("conflicting write message = %q, want %q", denied.Error.Message, wantMessage)
			}
			persistedAfterControl, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("read config after rejected write: %v", err)
			}
			if string(persistedAfterControl) != string(persistedBeforeControl) {
				t.Fatalf("config changed after rejected write:\n%s", persistedAfterControl)
			}

			policy := router.Handle(requestWithParams(t, IntID(3), MethodConfigRequirementsRead, map[string]any{}))
			if policy.Error != nil {
				t.Fatalf("configRequirements/read error: %+v", policy.Error)
			}
			requirements := policy.Result.(*config.ConfigRequirementsReadResponse).Requirements
			if requirements == nil || requirements.FeatureRequirements["in_app_updates"] != tc.required {
				t.Fatalf("featureRequirements = %#v, want in_app_updates=%v", requirements, tc.required)
			}
		})
	}
}

func managedFeatureBoolLiteral(value bool) string {
	if value {
		return "true"
	}
	return "false"
}
