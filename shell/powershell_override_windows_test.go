//go:build windows

package shell

import (
	"os"
	"path/filepath"
	"testing"
)

// Mirrors Rust #66491: only absolute drive paths ending in a PowerShell image
// are honored, and removal falls back to normal discovery.
func TestConfiguredPowerShellPathValidatesImageLikeRust(t *testing.T) {
	for _, path := range []string{
		`\\server\share\pwsh.exe`,
		`\\?\UNC\server\share\pwsh.exe`,
		`\\.\pipe\pwsh.exe`,
		`C:pwsh.exe`,
		`C:\tools\bash.exe`,
	} {
		if isDesktopPowerShellPath(path) {
			t.Fatalf("isDesktopPowerShellPath(%q) = true, want false", path)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "PwSh.EXE")
	t.Setenv("CODEX_POWERSHELL_PATH", path)
	if got := configuredPowerShellOverride(); got != nil {
		t.Fatalf("missing image selected %#v", got)
	}
	if err := os.WriteFile(path, []byte("MZ"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := configuredPowerShellOverride(); got != nil {
		t.Fatalf("invalid image selected %#v", got)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o700); err != nil {
		t.Fatal(err)
	}
	got := configuredPowerShellOverride()
	if got == nil || got.ShellType != ShellPowerShell || got.ShellPath != path {
		t.Fatalf("configured override = %#v, want %q", got, path)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := configuredPowerShellOverride(); got != nil {
		t.Fatalf("removed image selected %#v", got)
	}
}
