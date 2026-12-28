package config

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestValidateClientConfigOrderAndRemovedSettingsLikeRust(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]any
		want   string
	}{
		{
			name: "endpoint before legacy profile",
			values: map[string]any{
				"experimental_thread_store_endpoint": "https://example.test",
				"profile":                            "work",
			},
			want: "experimental_thread_store_endpoint",
		},
		{
			name: "legacy profile before untrusted",
			values: map[string]any{
				"profile":         "work",
				"approval_policy": "untrusted",
			},
			want: "legacy `profile = \"work\"`",
		},
		{
			name: "untrusted before tui presets",
			values: map[string]any{
				"approval_policy": "untrusted",
				"tui":             map[string]any{"presets": map[string]any{"x": map[string]any{"input": "hello"}}},
			},
			want: "approval_policy = \"untrusted\"",
		},
		{
			name:   "non-string profile typed error",
			values: map[string]any{"profile": 42},
			want:   "invalid type: integer `42`, expected a string\nin `profile`",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateClientConfig(tc.values)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateClientConfig() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadEffectiveClientConfigAllowsUnresolvedLocalProviderLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(ConfigPath(home), []byte("model_provider = \"server-only\"\n[features]\ncode_mode = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadEffectiveClientConfigWithOptions(home, &EffectiveOptions{})
	if err != nil {
		t.Fatalf("LoadEffectiveClientConfigWithOptions() error = %v", err)
	}
	if cfg.Values["model_provider"] != "server-only" {
		t.Fatalf("model_provider = %#v", cfg.Values["model_provider"])
	}
	if _, err := LoadEffectiveWithOptions(home, &EffectiveOptions{}); err == nil || !strings.Contains(err.Error(), "Model provider `server-only` not found") {
		t.Fatalf("full loader error = %v, want provider selection failure", err)
	}
}

func TestLoadEffectiveClientConfigStrictAndProfileV2LikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(ConfigPath(home), []byte("model = \"base\"\n[profiles.team]\nmodel = \"legacy\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ProfileConfigPath(home, "team"), []byte("model = \"team\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadEffectiveClientConfigWithOptions(home, &EffectiveOptions{Profile: "team"})
	if err == nil || !strings.Contains(err.Error(), "cannot be used while") {
		t.Fatalf("profile conflict error = %v", err)
	}

	clean := t.TempDir()
	if err := os.WriteFile(ConfigPath(clean), []byte("model = \"base\"\n[features]\ncode_mode = true\n[tui]\ncopy_on_select_clear_selection = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEffectiveClientConfigWithOptions(clean, &EffectiveOptions{StrictConfig: true}); err != nil {
		t.Fatalf("valid strict client config error = %v", err)
	}

	unknown := t.TempDir()
	if err := os.WriteFile(ConfigPath(unknown), []byte("bogus_key = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEffectiveClientConfigWithOptions(unknown, &EffectiveOptions{StrictConfig: true}); err == nil || !strings.Contains(err.Error(), "unknown configuration field `bogus_key`") {
		t.Fatalf("strict unknown field error = %v", err)
	}

	preset := t.TempDir()
	if err := os.WriteFile(ConfigPath(preset), []byte("[tui.presets.work]\ninput = \"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEffectiveClientConfigWithOptions(preset, &EffectiveOptions{}); err == nil || !strings.Contains(err.Error(), "tui.presets.work") {
		t.Fatalf("invalid preset error = %v", err)
	}
}

func TestLoadEffectiveClientConfigTypedErrorBeforeClientErrorLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(ConfigPath(home), []byte("model = 42\napproval_policy = \"untrusted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadEffectiveClientConfigWithOptions(home, &EffectiveOptions{})
	var valueErr *ConfigValueError
	if !errors.As(err, &valueErr) || !strings.Contains(err.Error(), "in `model`") {
		t.Fatalf("error = %v, want typed model error before client error", err)
	}
}
