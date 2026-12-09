//go:build !windows

package shell

// configuredPowerShellOverride only applies to Windows shell selection.
func configuredPowerShellOverride() *DetectedShell {
	return nil
}
