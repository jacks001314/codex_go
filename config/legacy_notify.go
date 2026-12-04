package config

import "strings"

// Notify returns the legacy notify hook argv (Rust's `Config::notify`): the
// program and its leading arguments that receive the `agent-turn-complete`
// payload as their final argument. Entries are preserved verbatim, including
// empty arguments, because they become argv slots. A blank program disables the
// hook, matching Rust's `legacy_notify_argv` filter.
func (c *Config) Notify() []string {
	if c == nil || c.Values == nil {
		return nil
	}
	raw, present := c.Values["notify"]
	if !present || raw == nil {
		return nil
	}
	var argv []string
	switch typed := raw.(type) {
	case []any:
		argv = make([]string, 0, len(typed))
		for _, item := range typed {
			value, ok := item.(string)
			if !ok {
				// Rust's typed config rejects a non-string entry at load time, so
				// an unusable program disables the hook instead of half-running it.
				return nil
			}
			argv = append(argv, value)
		}
	case []string:
		argv = append([]string(nil), typed...)
	case string:
		argv = []string{typed}
	default:
		return nil
	}
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil
	}
	return argv
}
