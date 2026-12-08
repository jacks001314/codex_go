package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
)

// writeCloudDeviceRequirements writes the device-level requirements.toml the
// Cloud preflight reloads independently of the selected workspace.
func writeCloudDeviceRequirements(t *testing.T, home string, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(contents), 0o600); err != nil {
		t.Fatalf("write requirements.toml: %v", err)
	}
}

// TestValidateCloudExecConfigAllowsLocalExecutionLikeRust covers Rust #66328's
// bug: managed sandbox and web search settings no longer block a Cloud
// connection, because Cloud selects its own task policy.
func TestValidateCloudExecConfigAllowsLocalExecutionLikeRust(t *testing.T) {
	home := t.TempDir()
	writeCloudDeviceRequirements(t, home, "allowed_sandbox_modes = [\"read-only\"]\nallowed_web_search_modes = [\"live\"]\n")
	loaded := &config.Config{Requirements: &config.ConfigRequirements{
		AllowedSandboxModes:   nil,
		AllowedWebSearchModes: nil,
	}}
	if err := validateCloudExecConfig(loaded, home); err != nil {
		t.Fatalf("validateCloudExecConfig() error = %v, want nil", err)
	}
}

// TestValidateCloudExecConfigRejectsDeviceRequirementMaskedByWorkspaceLikeRust
// covers the independence rule: dropping workspace-scoped policy must not hide a
// device requirement Cloud still cannot enforce.
func TestValidateCloudExecConfigRejectsDeviceRequirementMaskedByWorkspaceLikeRust(t *testing.T) {
	home := t.TempDir()
	writeCloudDeviceRequirements(t, home, "allowed_approval_policies = [\"never\"]\n")
	loaded := &config.Config{Requirements: &config.ConfigRequirements{}}
	err := validateCloudExecConfig(loaded, home)
	if err == nil || !strings.Contains(err.Error(), "Cloud cannot enforce managed execution requirements") {
		t.Fatalf("validateCloudExecConfig() error = %v, want the Cloud rejection", err)
	}
}

// TestValidateCloudExecConfigRejectsUnsupportedClientRequirementLikeRust keeps
// the pre-existing rejection for managed requirements Cloud cannot enforce.
func TestValidateCloudExecConfigRejectsUnsupportedClientRequirementLikeRust(t *testing.T) {
	home := t.TempDir()
	loaded := &config.Config{Requirements: &config.ConfigRequirements{LogDir: stringPtrAppTest("/tmp/logs")}}
	err := validateCloudExecConfig(loaded, home)
	if err == nil || !strings.Contains(err.Error(), "Cloud cannot enforce managed execution requirements") {
		t.Fatalf("validateCloudExecConfig() error = %v, want the Cloud rejection", err)
	}
}

func stringPtrAppTest(value string) *string { return &value }
