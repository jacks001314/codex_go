//go:build windows

package shell

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// configuredPowerShellOverride mirrors Rust #66491: CODEX_POWERSHELL_PATH may
// select a bundled PowerShell only when it is an absolute drive path ending in
// pwsh.exe or powershell.exe and Windows can map it as an image without running
// it. Share, device, and drive-relative paths are rejected before probing.
func configuredPowerShellOverride() *DetectedShell {
	path := strings.TrimSpace(os.Getenv("CODEX_POWERSHELL_PATH"))
	if path == "" || !isDesktopPowerShellPath(path) || targetsStorePowerShell(path) || !isWindowsImage(path) {
		return nil
	}
	return &DetectedShell{ShellType: ShellPowerShell, ShellPath: path}
}

func isDesktopPowerShellPath(path string) bool {
	if !isPowerShellExeName(filepath.Base(path)) || !filepath.IsAbs(path) {
		return false
	}
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' || !isASCIILetter(volume[0]) {
		return false
	}
	return true
}

func isPowerShellExeName(name string) bool {
	return strings.EqualFold(name, "pwsh.exe") || strings.EqualFold(name, "powershell.exe")
}

func isASCIILetter(value byte) bool {
	return (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z')
}

// targetsStorePowerShell mirrors shell_detect::targets_inaccessible_windows_apps_powershell:
// a component after WindowsApps that is a Store PowerShell launcher.
func targetsStorePowerShell(path string) bool {
	parts := strings.FieldsFunc(filepath.Clean(path), func(r rune) bool { return r == '\\' || r == '/' })
	for index, part := range parts {
		if !strings.EqualFold(part, "WindowsApps") || index+1 >= len(parts) {
			continue
		}
		next := parts[index+1]
		lower := strings.ToLower(next)
		return strings.EqualFold(next, "pwsh.exe") ||
			strings.EqualFold(next, "powershell.exe") ||
			strings.HasPrefix(lower, "microsoft.powershell")
	}
	return false
}

func isWindowsImage(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	const (
		pageReadOnly      = 0x02
		secImageNoExecute = 0x11000000
	)
	mapping, err := syscall.CreateFileMapping(syscall.Handle(file.Fd()), nil, pageReadOnly|secImageNoExecute, 0, 0, nil)
	if err != nil || mapping == 0 {
		return false
	}
	_ = syscall.CloseHandle(mapping)
	return true
}
