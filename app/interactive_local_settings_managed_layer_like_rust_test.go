package app

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"codex_go/cli"
	"codex_go/config"
)

// Rust #64641 (tui/src/local_settings_tests.rs): the TUI builds its client
// preferences from the final configuration layers, so a managed layer that only
// the final load sees overrides the startup values for paste-burst handling and
// alternate-screen mode. Go resolves those preferences through
// interactiveLoadSettings, whose layer stack must carry the managed layer the
// embedded app server applies.
func TestInteractiveLoadSettingsUsesFinalConfigLayersLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	// The user layer deliberately disagrees with the managed layer.
	localSettingsWriteConfig(t, home, "[tui]\ndisable_paste_burst = false\nalternate_screen = \"never\"\n")
	managedPath := filepath.Join(t.TempDir(), "managed_config.toml")
	if err := os.WriteFile(managedPath, []byte("[tui]\ndisable_paste_burst = true\nalternate_screen = \"always\"\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", managedPath, err)
	}
	t.Setenv("CODEX_APP_SERVER_MANAGED_CONFIG_PATH", managedPath)

	settings, err := interactiveLoadSettings(&cli.RootOptions{})
	if err != nil {
		t.Fatalf("interactiveLoadSettings() error = %v", err)
	}
	if !settings.DisablePasteBurst {
		t.Fatal("managed layer did not override disable_paste_burst")
	}
	if settings.AlternateScreenMode != "always" {
		t.Fatalf("managed layer alternate_screen = %q, want %q", settings.AlternateScreenMode, "always")
	}

	// Parity with the preferences the host resolves from the full configuration.
	loaded, err := config.LoadEffectiveWithOptions(home, &config.EffectiveOptions{
		IncludeManagedConfig: true,
		ManagedConfigPath:    managedPath,
	})
	if err != nil {
		t.Fatalf("LoadEffectiveWithOptions() error = %v", err)
	}
	full := interactiveSettingsFromConfig(loaded)
	if full.DisablePasteBurst != settings.DisablePasteBurst ||
		full.AlternateScreenMode != settings.AlternateScreenMode ||
		!reflect.DeepEqual(full.FullscreenTranscript, settings.FullscreenTranscript) {
		t.Fatalf("startup preferences = %#v, want the full-config preferences %#v", settings, full)
	}
}

// Without a managed layer the user layer keeps deciding the same preferences,
// so the startup record is not simply pinned to managed values.
func TestInteractiveLoadSettingsWithoutManagedLayerKeepsUserPreferencesLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	localSettingsWriteConfig(t, home, "[tui]\ndisable_paste_burst = false\nalternate_screen = \"never\"\n")
	// A path that does not exist keeps the managed layer out of the stack on
	// every platform (Windows also ignores the deprecated default file).
	t.Setenv("CODEX_APP_SERVER_MANAGED_CONFIG_PATH", filepath.Join(home, "missing-managed_config.toml"))

	settings, err := interactiveLoadSettings(&cli.RootOptions{})
	if err != nil {
		t.Fatalf("interactiveLoadSettings() error = %v", err)
	}
	if settings.DisablePasteBurst {
		t.Fatal("disable_paste_burst came from a managed layer that does not exist")
	}
	if settings.AlternateScreenMode != "never" {
		t.Fatalf("alternate_screen = %q, want the user layer value %q", settings.AlternateScreenMode, "never")
	}
}
