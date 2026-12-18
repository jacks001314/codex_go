package recap

import "os"

// stdoutIsTerminal uses the character-device test rather than initiating a
// terminal query while the TUI is already running.
func stdoutIsTerminal() bool {
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
