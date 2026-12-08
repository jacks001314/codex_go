package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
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
	Path string
	PID  int
	// CreationTime is the launcher's creation ticks as a decimal string so all
	// 64 bits survive serialization (Rust sends Windows FILETIME as a string).
	CreationTime string
	// pathDecoded records that the advertised path decoded as a string, so a
	// missing or mistyped field still drops the binding off Windows.
	pathDecoded bool
	// host is the verified launcher identity on platforms that can hold one.
	host parentSocketHost
}

// UnmarshalJSON decodes one binding without letting a malformed endpoint field
// drop the whole entry: Rust #66317 keeps the binding and fails the connection
// instead of silently falling back to stdio.
func (b *parentMCPBinding) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	b.PluginID = lenientJSONString(fields["plugin_id"])
	b.ServerName = lenientJSONString(fields["server_name"])
	b.ID = lenientJSONString(fields["id"])
	b.parentSocket = parentSocket{
		Path:         lenientJSONString(fields["path"]),
		PID:          lenientJSONInt(fields["pid"]),
		CreationTime: lenientJSONString(fields["creation_time"]),
	}
	_, pathPresent := fields["path"]
	var pathText string
	b.pathDecoded = pathPresent && json.Unmarshal(fields["path"], &pathText) == nil
	return nil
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
		launcherParentBindingsVal = parseLauncherParentBindings(parentSocketIsLauncher, os.Getenv)
	})
	return launcherParentBindingsVal
}

// parseLauncherParentBindings ignores inherited bindings unless the process
// that advertised them is our immediate parent (Rust #64828). A launcher may
// name a different host PID, which is verified per platform when connecting.
func parseLauncherParentBindings(isLauncher func(int) bool, getenv func(string) string) parentMCPBindings {
	if getenv == nil || isLauncher == nil {
		return parentMCPBindings{}
	}
	pidText := strings.TrimSpace(getenv(parentMCPSocketPIDEnv))
	if pidText == "" {
		return parentMCPBindings{}
	}
	pid, err := parsePositiveInt(pidText)
	if err != nil || !isLauncher(pid) {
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
	entries := decodeBindingEntries(bytes.TrimSpace(raw))
	out := make([]parentMCPBinding, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.PluginID) == "" || strings.TrimSpace(entry.ServerName) == "" || strings.TrimSpace(entry.ID) == "" {
			continue
		}
		if !entry.parentSocket.endpointAdvertised() {
			continue
		}
		entry.parentSocket.prepareHost()
		out = append(out, entry)
	}
	return parentMCPBindings{entries: out}
}

// decodeBindingEntries accepts one binding object or an array of them and drops
// only the entries that do not decode, as Rust filters each element.
func decodeBindingEntries(raw []byte) []parentMCPBinding {
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil
		}
		entries := make([]parentMCPBinding, 0, len(items))
		for _, item := range items {
			var entry parentMCPBinding
			if err := json.Unmarshal(item, &entry); err != nil {
				continue
			}
			entries = append(entries, entry)
		}
		return entries
	}
	var entry parentMCPBinding
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil
	}
	return []parentMCPBinding{entry}
}

// endpointAdvertised reports whether the endpoint part decoded well enough to
// keep the binding. Windows keeps malformed endpoints on purpose (Rust #66317)
// so the connection fails loudly instead of falling back to stdio.
func (s *parentSocket) endpointAdvertised() bool {
	if parentSocketKeepsMalformedEndpoints() {
		return true
	}
	return s.pathDecoded
}

// lenientJSONString returns the string value of a JSON field, or "" when the
// field is missing or has another type.
func lenientJSONString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

// lenientJSONInt returns an int32-sized JSON integer, or 0 when the field is
// missing, mistyped or out of range (Rust deserializes i32 with a default).
func lenientJSONInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return 0
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0
	}
	parsed, err := number.Int64()
	if err != nil || parsed < -1<<31 || parsed > 1<<31-1 {
		return 0
	}
	return int(parsed)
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
