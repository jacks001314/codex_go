package turn

import (
	"context"
	"testing"

	"codex_go/tool"
)

// waitingEnvironmentWaiter reports every selected environment as still
// starting, so `readyEnvironmentCount` sees a turn whose executors are not
// usable yet (Rust `TurnEnvironmentSnapshot::starting`).
type waitingEnvironmentWaiter struct{}

func (waitingEnvironmentWaiter) Status(context.Context, string) (tool.EnvironmentStatus, string, error) {
	return tool.EnvironmentStatusPending, "", nil
}

// readyEnvironmentWaiter reports a usable executor for every environment.
type readyEnvironmentWaiter struct{}

func (readyEnvironmentWaiter) Status(context.Context, string) (tool.EnvironmentStatus, string, error) {
	return tool.EnvironmentStatusReady, "", nil
}

// readyRequestPermissionsReviewer stands in for the host reviewer the
// request_permissions tool needs to be registered.
func readyRequestPermissionsReviewer(context.Context, string, string, string, string, string, map[string]any) (tool.RequestPermissionsDecision, error) {
	return tool.RequestPermissionsDecision{}, nil
}

func environmentBackedToolNames() []string {
	return []string{
		tool.DefaultExecCommandToolName,
		tool.DefaultWriteStdinToolName,
		tool.DefaultApplyPatchToolName,
		tool.ViewImageToolName,
		tool.RequestPermissionsToolName,
	}
}

func registryHasTool(t *testing.T, registry *tool.Registry, name string) bool {
	t.Helper()
	_, ok := registry.Lookup(tool.PlainName(name))
	return ok
}

// TestBuildToolRegistryKeepsEnvironmentBackedToolsWhileStartingLikeRust covers
// Rust #54098: the environment-backed tools stay on the surface while a selected
// executor starts, so the declaration does not change under the model. The call
// itself reports the environment as unavailable.
func TestBuildToolRegistryKeepsEnvironmentBackedToolsWhileStartingLikeRust(t *testing.T) {
	options := DefaultToolRegistryOptions(t.TempDir())
	options.EnableUnifiedExec = true
	options.SelectedEnvironmentIDs = []string{"remote"}
	options.EnvironmentWaiter = waitingEnvironmentWaiter{}
	options.EnableRequestPermissions = true
	options.RequestPermissionsReviewer = readyRequestPermissionsReviewer
	options.ViewImage = &tool.ViewImageOptions{CWD: options.Shell.Validation.CWD}

	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	for _, environmentTool := range environmentBackedToolNames() {
		if !registryHasTool(t, registry, environmentTool) {
			t.Fatalf("%s missing while an executor starts", environmentTool)
		}
	}
	// Non-environment tools stay available too.
	if !registryHasTool(t, registry, "update_plan") {
		t.Fatalf("update_plan missing")
	}
}

// TestBuildToolRegistryKeepsEnvironmentBackedToolsWithUsableEnvironmentLikeRust
// covers Rust `turn_environment_selection_keeps_environment_backed_tools`: a turn
// whose selected environment is usable keeps the tools with the feature off.
func TestBuildToolRegistryKeepsEnvironmentBackedToolsWithUsableEnvironmentLikeRust(t *testing.T) {
	options := DefaultToolRegistryOptions(t.TempDir())
	options.EnableUnifiedExec = true
	options.SelectedEnvironmentIDs = []string{"remote"}
	options.EnvironmentWaiter = readyEnvironmentWaiter{}
	options.Shell.UnifiedExecEnvironments = []tool.UnifiedExecEnvironment{{ID: "remote", ExecServerURL: "ws://127.0.0.1:1"}}
	options.ViewImage = &tool.ViewImageOptions{CWD: options.Shell.Validation.CWD}
	options.EnableRequestPermissions = true
	options.RequestPermissionsReviewer = readyRequestPermissionsReviewer

	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	for _, environmentTool := range environmentBackedToolNames() {
		if !registryHasTool(t, registry, environmentTool) {
			t.Fatalf("%s missing for a usable environment", environmentTool)
		}
	}
}

// TestBuildToolRegistryExposesEnvironmentSelectorsLikeRust covers Rust #54098's
// `ToolEnvironmentMode::from_count`: the selector follows the number of selected
// environments, not how many are ready yet, so the declaration stays stable as
// executors come online.
func TestBuildToolRegistryExposesEnvironmentSelectorsLikeRust(t *testing.T) {
	options := DefaultToolRegistryOptions(t.TempDir())
	options.EnableUnifiedExec = true
	options.SelectedEnvironmentIDs = []string{"primary", "starting"}
	options.EnvironmentWaiter = readyEnvironmentWaiter{}
	options.Shell.UnifiedExecEnvironments = []tool.UnifiedExecEnvironment{{ID: "primary", ExecServerURL: "ws://127.0.0.1:1"}}

	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	spec, ok := registry.Spec(tool.PlainName(tool.DefaultExecCommandToolName))
	if !ok {
		t.Fatalf("exec_command spec missing")
	}
	properties, _ := spec.InputSchema["properties"].(map[string]any)
	selector, ok := properties["environment_id"].(map[string]any)
	if !ok {
		t.Fatalf("two selections must expose environment_id: %#v", properties)
	}
	if description, _ := selector["description"].(string); description != tool.EnvironmentIDLegacyDescription {
		t.Fatalf("environment_id description = %q, want %q", description, tool.EnvironmentIDLegacyDescription)
	}

	// A single selection supplies the default, so the selector disappears.
	options.SelectedEnvironmentIDs = []string{"primary"}
	registry, err = BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	spec, ok = registry.Spec(tool.PlainName(tool.DefaultExecCommandToolName))
	if !ok {
		t.Fatalf("exec_command spec missing")
	}
	properties, _ = spec.InputSchema["properties"].(map[string]any)
	if _, ok := properties["environment_id"]; ok {
		t.Fatalf("one selection still exposes environment_id: %#v", properties)
	}
}

// TestBuildToolRegistryDescribesSelectorPerEnvironmentContextLikeRust covers
// Rust #65434: with `per_environment_context` every attached environment stays
// addressable, so the selector keeps the "required" wording even for a single
// selection.
func TestBuildToolRegistryDescribesSelectorPerEnvironmentContextLikeRust(t *testing.T) {
	options := DefaultToolRegistryOptions(t.TempDir())
	options.EnableUnifiedExec = true
	options.SelectedEnvironmentIDs = []string{"remote"}
	options.EnvironmentWaiter = readyEnvironmentWaiter{}
	options.Shell.UnifiedExecEnvironments = []tool.UnifiedExecEnvironment{{ID: "remote", ExecServerURL: "ws://127.0.0.1:1"}}
	description := tool.EnvironmentIDDescription
	options.EnvironmentIDDescription = &description

	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	spec, ok := registry.Spec(tool.PlainName(tool.DefaultExecCommandToolName))
	if !ok {
		t.Fatalf("exec_command spec missing")
	}
	properties, _ := spec.InputSchema["properties"].(map[string]any)
	selector, ok := properties["environment_id"].(map[string]any)
	if !ok {
		t.Fatalf("per_environment_context must expose environment_id: %#v", properties)
	}
	if got, _ := selector["description"].(string); got != tool.EnvironmentIDDescription {
		t.Fatalf("environment_id description = %q, want %q", got, tool.EnvironmentIDDescription)
	}
}

// TestExecCommandParameterGatesLikeRust covers Rust #54098's
// `include_shell_parameter` / `include_login_parameter` decisions for the
// exec_command surface: both arguments stay declared regardless of the turn's
// read-ready set or login-shell policy, so the schema cannot change mid-turn.
func TestExecCommandParameterGatesLikeRust(t *testing.T) {
	options := DefaultToolRegistryOptions(t.TempDir())
	options.EnableUnifiedExec = true
	options.SelectedEnvironmentIDs = []string{"local-exec"}
	options.EnvironmentWaiter = readyEnvironmentWaiter{}
	options.Shell.UnifiedExecEnvironments = []tool.UnifiedExecEnvironment{{ID: "local-exec"}}
	options.Shell.Validation.ShellMode = tool.UnifiedExecShellModeZshFork
	options.Shell.Validation.AllowLoginShell = false

	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	properties := execCommandProperties(t, registry)
	if _, ok := properties["shell"]; !ok {
		t.Fatalf("zsh-fork turn with a local environment must keep shell: %#v", properties)
	}
	if _, ok := properties["login"]; !ok {
		t.Fatalf("login-shell policy off must keep login declared: %#v", properties)
	}
}

func execCommandProperties(t *testing.T, registry *tool.Registry) map[string]any {
	t.Helper()
	spec, ok := registry.Spec(tool.PlainName(tool.DefaultExecCommandToolName))
	if !ok {
		t.Fatalf("exec_command spec missing")
	}
	properties, _ := spec.InputSchema["properties"].(map[string]any)
	if properties == nil {
		t.Fatalf("exec_command schema has no properties: %#v", spec.InputSchema)
	}
	return properties
}
