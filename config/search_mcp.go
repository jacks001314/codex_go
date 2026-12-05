package config

import (
	"strconv"
	"strings"
)

// UseSearchMcpConfigKey stores the app-server thread's explicit search backend
// selection in its runtime config overrides.
const UseSearchMcpConfigKey = "use_search_mcp"

// UseSearchMcp reports the explicit per-thread search backend selection. The
// second result is false when the client omitted the setting.
func (c *Config) UseSearchMcp() (bool, bool) {
	if c == nil || c.Values == nil {
		return false, false
	}
	switch value := c.Values[UseSearchMcpConfigKey].(type) {
	case bool:
		return value, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		return parsed, err == nil
	default:
		return false, false
	}
}
