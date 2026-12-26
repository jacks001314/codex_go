package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"codex_go/appserver"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/session"
	codextui "codex_go/tui"
)

// Rust parity: codex-rs/tui/src/app_server_session.rs (#50148).
//
// The embedded TUI runs its app server in process, so it hosts the same full
// codex_tui MCP service locally and merges its config into every turn.

// embeddedWorktreeMCPHost is the codex_tui MCP service of the running embedded
// TUI. One process hosts one interactive session, and the turn builder reads
// this host when it assembles the per-turn configuration overrides.
var embeddedWorktreeMCPHost atomic.Pointer[taskToolsMCPHost]

// startEmbeddedWorktreeMCPHost builds and starts the embedded codex_tui server,
// or returns nil when the session must not advertise the tools.
func startEmbeddedWorktreeMCPHost(root *cli.RootOptions, state *codextui.State, store *session.Store) *taskToolsMCPHost {
	tools := interactiveEmbeddedWorktreeTools(root, state, store)
	if tools == nil {
		return nil
	}
	router := appserver.NewDefaultRuntimeRouter(store, auth.DefaultCodexHome())
	template := interactiveLocalThreadStartParams(root, state)
	host := &taskToolsMCPHost{worktrees: tools, closeRuntime: func() { _ = router.Close() }}
	connection := &taskToolsMCPConnection{
		template: template,
		execute: func(ctx context.Context, params appserver.DynamicToolCallParams) appserver.DynamicToolCallResponse {
			preferSearchMcp := effectiveSearchMCPPreference(root)
			return ExecuteDynamicTool(ctx, nil, params, DynamicToolOptions{
				ThreadStartParams: template,
				Request:           embeddedDynamicToolRequestWithSearchMCP(router, preferSearchMcp),
			})
		},
	}
	server, err := startTaskToolsMCPServer(connection, tools)
	if err != nil {
		_ = router.Close()
		return nil
	}
	host.server = server
	return host
}

func embeddedDynamicToolRequest(router *appserver.RuntimeRouter) func(context.Context, appserver.Method, any, any) error {
	return embeddedDynamicToolRequestWithSearchMCP(router, false)
}

func embeddedDynamicToolRequestWithSearchMCP(router *appserver.RuntimeRouter, preferSearchMcp bool) func(context.Context, appserver.Method, any, any) error {
	return func(ctx context.Context, method appserver.Method, params any, target any) error {
		if router == nil {
			return errors.New("embedded task-tools app server is unavailable")
		}
		if preferSearchMcp {
			params = applySearchMCPPreference(params)
		}
		encoded, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("encode %s params: %w", method, err)
		}
		response := router.HandleContext(ctx, &appserver.Request{
			JSONRPC: "2.0",
			ID:      appserver.IntID(1),
			Method:  method,
			Params:  encoded,
		})
		if response.Error != nil {
			return errors.New(response.Error.Message)
		}
		if target == nil || response.Result == nil {
			return nil
		}
		destination := reflect.ValueOf(target)
		if destination.Kind() != reflect.Pointer || destination.IsNil() {
			return errors.New("embedded task-tools response target must be a non-nil pointer")
		}
		result := reflect.ValueOf(response.Result)
		if result.IsValid() && result.Type().AssignableTo(destination.Elem().Type()) {
			destination.Elem().Set(result)
			return nil
		}
		encodedResult, err := json.Marshal(response.Result)
		if err != nil {
			return fmt.Errorf("encode %s result: %w", method, err)
		}
		if err := json.Unmarshal(encodedResult, target); err != nil {
			return fmt.Errorf("decode %s result: %w", method, err)
		}
		return nil
	}
}

// installEmbeddedWorktreeMCPHost publishes the host for the session's turns and
// returns the function that restores the previous registry entry and closes the
// hosted server.
func installEmbeddedWorktreeMCPHost(host *taskToolsMCPHost) func() {
	previous := embeddedWorktreeMCPHost.Swap(host)
	return func() {
		embeddedWorktreeMCPHost.Store(previous)
		host.close()
	}
}

// embeddedWorktreeMCPConfigOverrides renders the hosted server as the "-c"
// overrides the embedded runner applies on every turn.
func embeddedWorktreeMCPConfigOverrides() []string {
	host := embeddedWorktreeMCPHost.Load()
	if host == nil {
		return nil
	}
	values := host.configValues()
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	overrides := []string{}
	for _, key := range keys {
		flattenMCPConfigOverrides(key, values[key], &overrides)
	}
	return overrides
}

func flattenMCPConfigOverrides(prefix string, value any, out *[]string) {
	if nested, ok := value.(map[string]any); ok {
		keys := make([]string, 0, len(nested))
		for key := range nested {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			flattenMCPConfigOverrides(prefix+"."+key, nested[key], out)
		}
		return
	}
	*out = append(*out, prefix+"="+formatMCPConfigOverrideValue(value))
}

func formatMCPConfigOverrideValue(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case nil:
		return ""
	default:
		return ""
	}
}

// interactiveEmbeddedWorktreeTools builds the managed-worktree service for a
// trusted local embedded session, or returns nil when the session must not
// advertise the tools (Rust AppServerSession::start_dynamic_tool_mcp worktree
// eligibility).
func interactiveEmbeddedWorktreeTools(root *cli.RootOptions, state *codextui.State, store *session.Store) *managedWorktreeTools {
	if store == nil {
		return nil
	}
	settings, ok := interactiveWorktreeSettings(root)
	if !ok {
		return nil
	}
	cwd := ""
	if state != nil {
		cwd = strings.TrimSpace(state.CWD)
	}
	if cwd == "" && root != nil {
		cwd = strings.TrimSpace(root.Shared.CWD)
	}
	loaded, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), interactiveKeymapLoadOptions(root))
	if err != nil || loaded == nil {
		return nil
	}
	if cwd != "" {
		if level, ok := config.ProjectTrustLevelForTarget(loaded.Values, cwd); ok && strings.EqualFold(level, "untrusted") {
			return nil
		}
	}
	if remoteTUIToolsNamespaceConflict(loaded.Values, DynamicToolNamespace) {
		return nil
	}
	return newEmbeddedManagedWorktreeTools(store, settings)
}
