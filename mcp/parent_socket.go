package mcp

import (
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
)

var errInvalidPositiveInt = errors.New("invalid positive integer")

const (
	// parentMCPSocketPIDEnv and parentMCPSocketBindingEnv are set by a launcher
	// that hosts plugin MCP servers itself (Rust #64828).
	parentMCPSocketPIDEnv     = "CODEX_MCP_PARENT_PID"
	parentMCPSocketBindingEnv = "CODEX_MCP_PARENT_BINDING"
	// ParentMCPSocketBindingIDEnv names the binding a plugin's stdio declaration
	// selects.
	ParentMCPSocketBindingIDEnv = "CODEX_MCP_PARENT_BINDING_ID"
)

// parentSocket is a socket address supplied by the host process, never by the
// MCP declaration.
type parentSocket struct {
	Path string `json:"path"`
	PID  int    `json:"pid"`
}

// parentMCPBinding ties one launcher-hosted endpoint to a plugin stdio server.
type parentMCPBinding struct {
	PluginID   string `json:"plugin_id"`
	ServerName string `json:"server_name"`
	ID         string `json:"id"`
	parentSocket
}

type parentMCPBindings struct {
	entries []parentMCPBinding
}

var (
	launcherParentBindingsOnce sync.Once
	launcherParentBindingsVal  parentMCPBindings
)

// launcherParentBindings captures the bindings advertised by the immediate
// parent process once per process.
func launcherParentBindings() parentMCPBindings {
	launcherParentBindingsOnce.Do(func() {
		launcherParentBindingsVal = parseLauncherParentBindings(runtime.GOOS, os.Getppid(), os.Getenv)
	})
	return launcherParentBindingsVal
}

// parseLauncherParentBindings ignores inherited bindings unless the process
// that advertised them is our immediate parent (Rust #64828). Other platforms
// default to none.
func parseLauncherParentBindings(goos string, parentPID int, getenv func(string) string) parentMCPBindings {
	if goos == "windows" || getenv == nil {
		return parentMCPBindings{}
	}
	pidText := strings.TrimSpace(getenv(parentMCPSocketPIDEnv))
	if pidText == "" {
		return parentMCPBindings{}
	}
	pid, err := parsePositiveInt(pidText)
	if err != nil || pid != parentPID {
		return parentMCPBindings{}
	}
	raw := strings.TrimSpace(getenv(parentMCPSocketBindingEnv))
	if raw == "" {
		return parentMCPBindings{}
	}
	return parentMCPBindingsFromJSON([]byte(raw))
}

// parentMCPBindingsFromJSON accepts one binding object or an array of them and
// drops entries that do not decode.
func parentMCPBindingsFromJSON(raw []byte) parentMCPBindings {
	var entries []parentMCPBinding
	var single parentMCPBinding
	if err := json.Unmarshal(raw, &single); err == nil {
		entries = []parentMCPBinding{single}
	} else if err := json.Unmarshal(raw, &entries); err != nil {
		return parentMCPBindings{}
	}
	out := make([]parentMCPBinding, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.PluginID) == "" || strings.TrimSpace(entry.ServerName) == "" || strings.TrimSpace(entry.ID) == "" || strings.TrimSpace(entry.Path) == "" {
			continue
		}
		out = append(out, entry)
	}
	return parentMCPBindings{entries: out}
}

// forRegistration resolves the endpoint for one local plugin stdio server. The
// declaration must name a binding id, and exactly one advertised binding must
// match the plugin, server name, and id (Rust forbid ambiguous matches).
func (b parentMCPBindings) forRegistration(registration *ServerRegistration, name string, config *ServerConfig) *parentSocket {
	if len(b.entries) == 0 || registration == nil || config == nil {
		return nil
	}
	source := SourceFromRegistration(registration)
	if source != CatalogSourcePlugin && source != CatalogSourceSelectedPlugin {
		return nil
	}
	// Only a stdio declaration with a local launch can use a launcher socket.
	if strings.TrimSpace(config.Command) == "" || strings.TrimSpace(config.URL) != "" || !config.IsLocalEnvironment() {
		return nil
	}
	id := strings.TrimSpace(config.Env[ParentMCPSocketBindingIDEnv])
	if id == "" {
		return nil
	}
	pluginID := strings.TrimSpace(registration.PluginID)
	var matched *parentSocket
	matches := 0
	for index := range b.entries {
		entry := &b.entries[index]
		if entry.PluginID != pluginID || entry.ServerName != name || entry.ID != id {
			continue
		}
		matches++
		socket := entry.parentSocket
		matched = &socket
	}
	if matches != 1 {
		return nil
	}
	return matched
}

func parsePositiveInt(value string) (int, error) {
	number := 0
	for _, char := range value {
		if char < '0' || char > '9' {
			return 0, errInvalidPositiveInt
		}
		number = number*10 + int(char-'0')
		if number > 1<<31-1 {
			return 0, errInvalidPositiveInt
		}
	}
	if number <= 0 {
		return 0, errInvalidPositiveInt
	}
	return number, nil
}
