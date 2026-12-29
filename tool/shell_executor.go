package tool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"codex_go/envutil"
	"codex_go/execpolicy"
	"codex_go/execserver"
	"codex_go/network"
	"codex_go/plugin"
	"codex_go/safety"
	"codex_go/sandbox"
	"codex_go/utils"
)

const (
	DefaultExecCommandToolName        = "exec_command"
	DefaultShellCommandToolName       = "shell_command"
	DefaultExecCommandMaxOutputTokens = 10000
	// execCommandRejectionMaxBytes bounds a model-facing exec_command failure
	// message (Rust #42113). The truncation marker sits outside the retained
	// bytes, so the marker itself remains legible.
	execCommandRejectionMaxBytes = 900
	// sandboxDenialRetryReason is Rust's build_denial_reason_from_output: a
	// short, stable sentence the approval overlay shows above the command.
	sandboxDenialRetryReason = "command failed; retry without sandbox?"
)

// ToolDecisionSink reports the approval decisions a tool call received without
// asking anyone: Rust's orchestrator reports `tool_decision(Approved, Config)`
// for a tool whose approval requirement is skipped.
type ToolDecisionSink interface {
	// AutoApproved reports a call the configured policy approved without a prompt.
	AutoApproved(toolName ToolName, callID string)
}

type ShellExecutorOptions struct {
	Runner     ShellRunner
	Shell      *Shell
	Validation ShellValidationOptions
	ToolName   ToolName
	Approval   ShellApprovalFunc
	// DecisionSink receives the config-approved decisions for commands that need
	// no approval (Rust's skipped approval requirement).
	DecisionSink      ToolDecisionSink
	MaxOutputTokens   *int
	UnifiedExec       *UnifiedExecManager
	UnifiedExecEvents UnifiedExecEventSink
	// UnifiedExecSpans opens this executor's unified-exec spans (Rust #45505).
	// It takes precedence over the manager's sink, so a command that runs outside
	// the manager is traced too.
	UnifiedExecSpans    UnifiedExecSpanSink
	UnifiedExecThreadID string
	UnifiedExecTurnID   string
	// ShellEnvironmentPolicy is the thread-level shell_environment_policy
	// table used as the inferred policy for the primary (local) environment
	// and any environment that does not provide its own resolved policy
	// (mirroring Rust inferred_environment_config, #38902). A selected
	// environment's resolved policy wins over this value.
	ShellEnvironmentPolicy map[string]any
	// SessionID mirrors Rust 97729885d4: the shared root-session ID is exposed
	// to model-reachable shell commands as CODEX_SESSION_ID.
	SessionID string
	// CodexVersion is exposed to model-reachable shell commands as
	// CODEX_VERSION (Rust #42395). The runtime-provided value overrides stale
	// inherited or client-provided values.
	CodexVersion            string
	UnifiedExecEnvironments []UnifiedExecEnvironment
	// HasPowerShell reports whether any ready turn environment runs PowerShell,
	// which selects the PowerShell-specific `login` guidance (Rust #61744). Nil
	// derives the answer from UnifiedExecEnvironments and falls back to the
	// session shell when the turn selects no explicit environment.
	HasPowerShell *bool
	// EnvironmentCheck carries the turn's environment readiness so the executor
	// reports the same unusable-environment error as Rust's
	// `resolve_tool_environment` (Rust #50741/#50962). Nil keeps the
	// pre-#50962 behavior (an unknown/unselected environment is "unknown turn
	// environment id", and no configured environment means the implicit local
	// one).
	EnvironmentCheck *UnifiedExecEnvironmentCheck
	// IncludeShellParameter / IncludeLoginParameter are Rust #50962's
	// ExecCommandHandlerOptions decisions, which its spec plan computes from the
	// selected environments. Nil keeps Go's pre-#50962 derivation.
	IncludeShellParameter *bool
	IncludeLoginParameter *bool
	// EnvironmentIDDescription is Rust #65434's
	// `ExecCommandHandlerOptions::environment_id_description`: the exact
	// description the `environment_id` selector carries. Nil keeps Go's
	// derivation (the legacy text while several environments are resolved), and
	// an empty description omits the selector.
	EnvironmentIDDescription *string
	ManagedNetworkResolver   ManagedNetworkResolver
	// PluginMetricsResolver resolves a trusted plugin analytics operation for
	// one shell command (Rust #38252).
	PluginMetricsResolver func(command []string, cwd string) *plugin.ResolvedPluginMetricsOperation
	// SnapshotProvider supplies the session's shell-snapshot path for a launch,
	// or "" when the session has none (Rust's turn-environment
	// `shell_snapshot`, which the launch replays before the model's script). Its
	// result also carries the Rust #51347 command-level observation hook.
	SnapshotProvider func(ctx context.Context, request SnapshotProviderRequest) SnapshotProviderResult
	// ShellSnapshotMode is the configured shell snapshot mode reported as the
	// `shell_snapshot_mode` telemetry tag (Rust #57235): "disabled", "v1", or
	// "v2". It records configuration, not whether a launch used a snapshot.
	ShellSnapshotMode string
	// PluginMeasurementTracker publishes a validated plugin measurement batch.
	PluginMeasurementTracker func(context.Context, plugin.PluginMeasurementBatch)
	// ModelContext reports the resolved model and reasoning effort that invoked a
	// command (Rust #45445). It is read once per command, before execution, so a
	// model switch while a background process runs cannot retarget the command's
	// analytics attribution. Nil leaves the attribution absent.
	ModelContext func() (modelSlug string, reasoningEffort string)
	// GrantedPermissions resolves permissions already approved for this turn and
	// executor environment, so later commands inherit them without repeating the
	// profile (Rust #41928).
	GrantedPermissions func(turnID, environmentID string) *sandbox.AdditionalPermissionProfile
	// WarningSink receives best-effort user-visible launch warnings.
	WarningSink func(string)
	// OnLaunch runs immediately before each process launch attempt. App-server
	// uses it to hand an approved proposal from review to command execution,
	// including a sandbox retry (Rust #64349).
	OnLaunch func(*Invocation)
	// OneShot marks an executor as completion-only (Rust #41393): used when
	// resumable unified execution is disabled, it runs an `exec_command` to
	// completion (no PTY/session, no write_stdin), exposes a `timeout_ms`
	// argument, and reports a timed-out command with exit code 124.
	OneShot bool
	// AllowTTY controls whether the resumable exec_command exposes and accepts
	// a `tty` argument (Rust Feature::UnifiedExecTty, #42718). A nil value
	// defaults to true; when false the `tty` parameter is omitted from the
	// tool schema and an explicit `tty: true` call is rejected.
	AllowTTY *bool
	// ApplyPatch carries the turn's apply_patch dependencies so an exec command
	// that submits an apply_patch heredoc applies the patch directly (Rust
	// `intercept_apply_patch`, #57573/#65077). Nil leaves every command on the
	// shell path.
	ApplyPatch *ApplyPatchExecutorOptions
}

type ShellExecutor struct {
	runner                           ShellRunner
	shell                            *Shell
	validation                       ShellValidationOptions
	toolName                         ToolName
	approval                         ShellApprovalFunc
	decisionSink                     ToolDecisionSink
	maxOutputTokens                  *int
	unifiedExec                      *UnifiedExecManager
	unifiedExecEvents                UnifiedExecEventSink
	unifiedExecSpans                 UnifiedExecSpanSink
	unifiedExecThreadID              string
	unifiedExecTurnID                string
	shellEnvironmentPolicy           map[string]any
	sessionID                        string
	codexVersion                     string
	unifiedExecEnvironments          []UnifiedExecEnvironment
	hasPowerShell                    *bool
	environmentCheck                 *UnifiedExecEnvironmentCheck
	shellParameterOverride           *bool
	loginParameterOverride           *bool
	environmentIDDescriptionOverride *string
	managedNetworkResolver           ManagedNetworkResolver
	pluginMetricsResolver            func(command []string, cwd string) *plugin.ResolvedPluginMetricsOperation
	snapshotProvider                 func(ctx context.Context, request SnapshotProviderRequest) SnapshotProviderResult
	shellSnapshotMode                string
	pluginMeasurementTracker         func(context.Context, plugin.PluginMeasurementBatch)
	modelContext                     func() (modelSlug string, reasoningEffort string)
	grantedPermissions               func(turnID, environmentID string) *sandbox.AdditionalPermissionProfile
	warningSink                      func(string)
	onLaunch                         func(*Invocation)
	oneShot                          bool
	allowTTY                         bool
	applyPatch                       *ApplyPatchExecutorOptions
}

type ShellApprovalDecision struct {
	Approved     bool
	AllowSession bool
	// DenyReason carries the rejection message when the approval was denied by
	// a policy layer rather than the user, e.g. Rust's PermissionRequest hook
	// denial (Session::request_approval -> ToolError::Rejected(message)).
	DenyReason string
}

// ErrApprovalTurnTransition marks an approval the app-server canceled because
// the thread moved to another turn. Rust drops the request entirely; the TUI
// layer has already closed the command item, so this must not surface as a
// tool failure.
var ErrApprovalTurnTransition = errors.New("approval request canceled because the turn state changed")

type ShellApprovalRequest struct {
	Request    *ShellRequest
	Invocation *Invocation
}

type ShellApprovalFunc func(context.Context, *ShellApprovalRequest) (ShellApprovalDecision, error)

type ManagedNetworkResolution struct {
	Env                          map[string]string
	ManagedNetwork               *network.ProxyManagedNetworkSandboxContext
	RemoteNetworkProxy           *execserver.RemoteNetworkProxyLaunchConfig
	NetworkPolicyDecider         network.ProxyPolicyDecider
	NetworkPolicyDecisionTimeout time.Duration
	// RestoreUnbrokeredEnvironment restores the executor's pre-virtualization
	// values into a child environment and removes broker activation. Rust uses
	// it for shells that cannot replay a protected snapshot (#43909).
	RestoreUnbrokeredEnvironment func(env map[string]string)
}

type ManagedNetworkResolver func(environmentID string, remote bool) (*ManagedNetworkResolution, error)

// managedNetworkEnforcement mirrors Rust #62050's SandboxNetwork: an executor
// proxy that is explicitly disabled suppresses both its launch config and
// managed-network enforcement. A missing launch config is different — a
// controller-only proxy still requires the sandboxed attempt to enforce
// managed networking.
func managedNetworkEnforcement(resolution *ManagedNetworkResolution) (bool, *execserver.RemoteNetworkProxyLaunchConfig) {
	if resolution == nil {
		return false, nil
	}
	remoteNetworkProxy := resolution.RemoteNetworkProxy
	if remoteNetworkProxy != nil && !remoteNetworkProxy.Proxy.Enabled {
		remoteNetworkProxy = nil
	}
	return resolution.ManagedNetwork != nil || remoteNetworkProxy != nil, remoteNetworkProxy
}

func NewShellExecutor(options *ShellExecutorOptions) *ShellExecutor {
	executor := &ShellExecutor{
		runner:     NewLocalShellRunner(),
		shell:      NewDefaultShell(),
		validation: ShellValidationOptions{ApprovalPolicy: sandbox.ApprovalOnRequest},
		toolName:   PlainName(DefaultExecCommandToolName),
		allowTTY:   true,
	}
	if options == nil {
		return executor
	}
	if options.Runner != nil {
		executor.runner = options.Runner
	}
	if options.Shell != nil {
		executor.shell = options.Shell
	}
	executor.validation = options.Validation
	if executor.validation.ApprovalPolicy == "" {
		executor.validation.ApprovalPolicy = sandbox.ApprovalOnRequest
	}
	if options.ToolName.Key() != "" {
		executor.toolName = options.ToolName
	}
	executor.approval = options.Approval
	executor.decisionSink = options.DecisionSink
	executor.maxOutputTokens = cloneNonNegativeInt(options.MaxOutputTokens)
	executor.unifiedExec = options.UnifiedExec
	executor.unifiedExecEvents = options.UnifiedExecEvents
	executor.unifiedExecSpans = options.UnifiedExecSpans
	executor.unifiedExecThreadID = options.UnifiedExecThreadID
	executor.unifiedExecTurnID = options.UnifiedExecTurnID
	executor.shellEnvironmentPolicy = cloneShellEnvironmentPolicy(options.ShellEnvironmentPolicy)
	executor.sessionID = options.SessionID
	executor.codexVersion = strings.TrimSpace(options.CodexVersion)
	executor.unifiedExecEnvironments = cloneUnifiedExecEnvironments(options.UnifiedExecEnvironments)
	executor.hasPowerShell = cloneBoolPtr(options.HasPowerShell)
	executor.environmentCheck = cloneUnifiedExecEnvironmentCheck(options.EnvironmentCheck)
	executor.shellParameterOverride = cloneBoolPtr(options.IncludeShellParameter)
	executor.loginParameterOverride = cloneBoolPtr(options.IncludeLoginParameter)
	executor.environmentIDDescriptionOverride = cloneStringValuePtr(options.EnvironmentIDDescription)
	executor.managedNetworkResolver = options.ManagedNetworkResolver
	executor.pluginMetricsResolver = options.PluginMetricsResolver
	executor.snapshotProvider = options.SnapshotProvider
	executor.shellSnapshotMode = strings.TrimSpace(options.ShellSnapshotMode)
	executor.pluginMeasurementTracker = options.PluginMeasurementTracker
	executor.modelContext = options.ModelContext
	executor.grantedPermissions = options.GrantedPermissions
	executor.warningSink = options.WarningSink
	executor.onLaunch = options.OnLaunch
	executor.oneShot = options.OneShot
	executor.applyPatch = cloneApplyPatchExecutorOptions(options.ApplyPatch)
	if options.AllowTTY != nil {
		executor.allowTTY = *options.AllowTTY
	}
	return executor
}

func RegisterShellHandler(registry *Registry, options *ShellExecutorOptions) error {
	if registry == nil {
		return fmt.Errorf("%w: registry is nil", ErrToolInvalidCall)
	}
	return registry.Register(NewShellExecutor(options))
}

func (e *ShellExecutor) Spec() Spec {
	if e == nil || e.toolName.Key() == "" {
		return Spec{Name: PlainName(DefaultExecCommandToolName)}
	}
	if e.toolName.Key() == DefaultShellCommandToolName {
		return e.shellCommandSpec()
	}
	if e.unifiedExec != nil {
		return e.unifiedExecSpec()
	}
	if e.oneShot {
		return e.oneShotExecSpec()
	}
	spec := Spec{
		Name:        e.toolName,
		Description: "Runs a shell command in the current workspace.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"cmd"},
			"properties": map[string]any{
				"cmd": map[string]any{
					"type":        "string",
					"description": "The shell command to execute.",
				},
				"cwd": map[string]any{
					"type":        "string",
					"description": "Working directory for the command. Relative paths are resolved from the session cwd.",
				},
				"workdir": map[string]any{
					"type":        "string",
					"description": "Alias for cwd.",
				},
				"env": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
				},
				"timeout_ms":    map[string]any{"type": "integer", "minimum": 0},
				"yield_time_ms": map[string]any{"type": "integer", "minimum": 0},
				"max_output_tokens": map[string]any{
					"type":    "integer",
					"minimum": 0,
				},
				"shell":               map[string]any{"type": "string"},
				"login":               map[string]any{"type": "boolean", "description": e.loginDescription()},
				"tty":                 map[string]any{"type": "boolean"},
				"sandbox_permissions": map[string]any{"type": "string"},
				"additional_permissions": map[string]any{
					"type": "object",
				},
				"justification": map[string]any{"type": "string"},
				"prefix_rule":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
		Parallel: true,
	}
	e.applyExecCommandParameterGates(inputSchemaProperties(spec), true)
	return spec
}

// oneShotExecSpec is the completion-only `exec_command` surface (Rust #41393):
// a command runs to completion and cannot be resumed or written to, so the
// resumable/session arguments (`tty`, `yield_time_ms`) are removed and a
// `timeout_ms` argument is the mode's runtime bound. The process is terminated
// on timeout or turn cancellation.
func (e *ShellExecutor) oneShotExecSpec() Spec {
	spec := Spec{
		Name:        e.toolName,
		Description: "Runs a command to completion and returns its output. The process is terminated on timeout or cancellation and cannot be resumed.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"cmd"},
			"properties": map[string]any{
				"cmd":                    map[string]any{"type": "string", "description": "The shell command to execute."},
				"cwd":                    map[string]any{"type": "string", "description": "Working directory for the command. Relative paths are resolved from the session cwd."},
				"workdir":                map[string]any{"type": "string", "description": "Alias for cwd."},
				"env":                    map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"timeout_ms":             map[string]any{"type": "integer", "minimum": 0, "description": "Maximum command runtime. Defaults to 10000 ms."},
				"max_output_tokens":      map[string]any{"type": "integer", "minimum": 0, "description": "Output token budget."},
				"shell":                  map[string]any{"type": "string"},
				"login":                  map[string]any{"type": "boolean", "description": e.loginDescription()},
				"sandbox_permissions":    map[string]any{"type": "string"},
				"additional_permissions": map[string]any{"type": "object"},
				"justification":          map[string]any{"type": "string"},
				"prefix_rule":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
		Parallel: true,
	}
	e.applyExecCommandParameterGates(inputSchemaProperties(spec), true)
	return spec
}

func (e *ShellExecutor) shellCommandSpec() Spec {
	properties := map[string]any{
		"command": map[string]any{
			"type":        "string",
			"description": "Shell script to run in the user's default shell.",
		},
		"workdir": map[string]any{
			"type":        "string",
			"description": "Working directory for the command. Defaults to the turn cwd.",
		},
		"timeout_ms": map[string]any{
			"type":        "number",
			"description": "Maximum command runtime. Defaults to 10000 ms.",
		},
	}
	if e.validation.AllowLoginShell {
		properties["login"] = map[string]any{
			"type":        "boolean",
			"description": e.loginDescription(),
		}
	}
	for key, schema := range unifiedExecApprovalProperties(e.validation.AdditionalPermissionsAllowed) {
		properties[key] = schema
	}
	description := "Runs a shell command and returns its output."
	if runtime.GOOS == "windows" {
		description = `Runs a Powershell command (Windows) and returns its output.

Examples of valid command strings:

- ls -a (show hidden): "Get-ChildItem -Force"
- recursive find by name: "Get-ChildItem -Recurse -Filter *.py"
- recursive grep: "Get-ChildItem -Path C:\\myrepo -Recurse | Select-String -Pattern 'TODO' -CaseSensitive"
- ps aux | grep python: "Get-Process | Where-Object { $_.ProcessName -like '*python*' }"
- setting an env var: "$env:FOO='bar'; echo $env:FOO"
- running an inline Python script: "@'\nprint('Hello, world!')\n'@ | python -"

` + unifiedExecWindowsShellGuidance
	} else {
		description += "\n- Always set the `workdir` param when using the shell_command function. Do not use `cd` unless absolutely necessary."
	}
	return Spec{
		Name:        e.toolName,
		Description: description,
		InputSchema: map[string]any{
			"type":                 "object",
			"required":             []string{"command"},
			"additionalProperties": false,
			"properties":           properties,
		},
		Parallel: true,
	}
}

func IsShellCommandToolName(name ToolName) bool {
	if name.Namespace != "" {
		return false
	}
	return name.Name == DefaultExecCommandToolName || name.Name == DefaultShellCommandToolName
}

func (e *ShellExecutor) unifiedExecSpec() Spec {
	yieldTimeDescription := "Wait before yielding output. Defaults to 10000 ms; effective range is 250-30000 ms."
	if runtime.GOOS == "windows" {
		yieldTimeDescription = "Maximum time to wait before returning a session ID for a still-running command. Commands that finish sooner return immediately. For ordinary commands, omit this parameter to use the 10000 ms default. Effective range on Windows is 10000-30000 ms."
	}
	properties := map[string]any{
		"cmd": map[string]any{
			"type":        "string",
			"description": "Shell command to execute.",
		},
		"workdir": map[string]any{
			"type":        "string",
			"description": "Working directory for the command. Defaults to the turn cwd.",
		},
		"yield_time_ms": map[string]any{
			"type":        "number",
			"description": yieldTimeDescription,
		},
		"max_output_tokens": map[string]any{
			"type":        "number",
			"description": shellOutputBudgetDescription,
		},
	}
	// Rust #50962 `include_shell_parameter`: the zsh-fork shell mode pins the
	// launch shell, so the argument only stays when a usable environment is
	// remote (or the stable-environment-tools feature keeps it).
	if e.includeShellParameter() {
		properties["shell"] = map[string]any{
			"type":        "string",
			"description": "Shell binary to launch. Defaults to the user's default shell.",
		}
	}
	if e.allowTTY {
		properties["tty"] = map[string]any{
			"type":        "boolean",
			"description": "True allocates a PTY for the command; false or omitted uses plain pipes.",
		}
	}
	if e.includeLoginParameter(e.validation.AllowLoginShell) {
		properties["login"] = map[string]any{
			"type":        "boolean",
			"description": e.loginDescription(),
		}
	}
	if description := e.environmentIDDescription(); description != "" {
		properties["environment_id"] = map[string]any{
			"type":        "string",
			"description": description,
		}
	}
	for key, schema := range unifiedExecApprovalProperties(e.validation.AdditionalPermissionsAllowed) {
		properties[key] = schema
	}
	description := "Runs a command in a PTY, returning output or a session ID for ongoing interaction."
	if shell := e.modelVisibleShell(); shell != nil && shell.Type == ShellPowerShell {
		description += "\n\nThe selected execution environment uses PowerShell. Write PowerShell-compatible commands. POSIX heredocs such as `python - <<'PY'` are not supported; use `python -c`, a PowerShell here-string piped to Python, or a temporary `.py` file instead."
	} else if shell != nil && shell.Type == ShellCmd {
		description += "\n\nThe selected execution environment uses Windows cmd.exe. Write cmd-compatible commands; POSIX heredocs are not supported."
	}
	// Rust #41368: Windows safety guidance follows the selected executor's
	// reported platform when known; an unknown or multi-environment selection
	// preserves the host-derived guidance.
	platformOS := e.modelVisiblePlatformOS()
	includeWindowsGuidance := runtime.GOOS == "windows"
	if platformOS != "" {
		includeWindowsGuidance = platformOS == "windows"
	}
	if includeWindowsGuidance {
		description += "\n\n" + unifiedExecWindowsShellGuidance
	}
	schema := map[string]any{
		"type":                 "object",
		"required":             []string{"cmd"},
		"additionalProperties": false,
		"properties":           properties,
	}
	return Spec{
		Name:                e.toolName,
		Description:         description,
		InputSchema:         schema,
		CodeModeInputSchema: codeModeShellInputSchema(schema),
		OutputSchema:        unifiedExecOutputSchema(),
		Parallel:            true,
	}
}

// Direct (Responses API) shell budget documentation.
const shellOutputBudgetDescription = "Output token budget. Defaults to 10000 tokens; larger requests may be capped by policy."

// Code Mode returns every captured byte up to policy limits when the budget is
// omitted, so its declaration cannot advertise the direct 10,000-token default
// (Rust #67010).
const codeModeShellOutputBudgetDescription = "Output token budget. If omitted, return all captured output up to policy limits."

// codeModeShellInputSchema builds the Code Mode variant of a shell tool input
// schema. Rust #67010 gives `exec_command` and `write_stdin` Code Mode-specific
// `max_output_tokens` documentation while their direct specs keep the
// 10,000-token default; every other rule of the schema is unchanged.
func codeModeShellInputSchema(schema map[string]any) map[string]any {
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil
	}
	budget, ok := properties["max_output_tokens"].(map[string]any)
	if !ok {
		return nil
	}
	clonedProperties := make(map[string]any, len(properties))
	for name, property := range properties {
		clonedProperties[name] = property
	}
	clonedBudget := make(map[string]any, len(budget))
	for field, value := range budget {
		clonedBudget[field] = value
	}
	clonedBudget["description"] = codeModeShellOutputBudgetDescription
	clonedProperties["max_output_tokens"] = clonedBudget
	clonedSchema := make(map[string]any, len(schema))
	for field, value := range schema {
		clonedSchema[field] = value
	}
	clonedSchema["properties"] = clonedProperties
	return clonedSchema
}

// modelVisibleShell returns the shell that an exec_command without an explicit
// environment_id will actually use. Keep this aligned with Execute: the
// primary selected environment overrides the session shell.
func (e *ShellExecutor) modelVisibleShell() *Shell {
	if e == nil {
		return nil
	}
	if len(e.unifiedExecEnvironments) > 0 && e.unifiedExecEnvironments[0].Shell != nil {
		return e.unifiedExecEnvironments[0].Shell
	}
	return e.sessionShell()
}

// loginDescription mirrors Rust #61744: PowerShell turns explain that
// `login: false` skips profiles, while every other shell inherits the setting.
func (e *ShellExecutor) loginDescription() string {
	if e.hasPowerShellEnvironment() {
		return "Login-shell startup. In PowerShell, false skips profiles. Keep them enabled for profile-defined commands, even unattended. Omit to inherit."
	}
	return "Request login-shell startup. Omit to inherit."
}

// hasPowerShellEnvironment reports whether any ready turn environment runs
// PowerShell (Rust spec_plan's `has_powershell`). A turn that selects no
// explicit environment runs under the session shell, which stands in for the
// implicit local environment Rust always reports.
func (e *ShellExecutor) hasPowerShellEnvironment() bool {
	if e == nil {
		return false
	}
	if e.hasPowerShell != nil {
		return *e.hasPowerShell
	}
	if len(e.unifiedExecEnvironments) > 0 {
		for _, environment := range e.unifiedExecEnvironments {
			if environment.Shell != nil && environment.Shell.Type == ShellPowerShell {
				return true
			}
		}
		return false
	}
	shell := e.sessionShell()
	return shell != nil && shell.Type == ShellPowerShell
}

// modelVisiblePlatformOS returns the executor OS reported by the selected
// environment when exactly one environment is selected (Rust #41207/#41368).
// A multi-environment or unknown/absent platform falls back to the empty string,
// letting callers preserve host-derived guidance.
func (e *ShellExecutor) modelVisiblePlatformOS() string {
	if e == nil {
		return ""
	}
	if len(e.unifiedExecEnvironments) == 1 {
		return strings.TrimSpace(e.unifiedExecEnvironments[0].PlatformOS)
	}
	return ""
}

func unifiedExecApprovalProperties(additionalPermissions bool) map[string]any {
	values := []any{string(sandbox.SandboxPermissionsUseDefault)}
	description := "Per-command sandbox override. Defaults to `use_default`; use `require_escalated` for unsandboxed execution."
	if additionalPermissions {
		values = append(values, string(sandbox.SandboxPermissionsWithAdditionalPermissions))
		description = "Per-command sandbox override. Defaults to `use_default`; use `with_additional_permissions` with `additional_permissions`, or `require_escalated` for unsandboxed execution."
	}
	values = append(values, string(sandbox.SandboxPermissionsRequireEscalated))
	properties := map[string]any{
		"sandbox_permissions": map[string]any{
			"type":        "string",
			"enum":        values,
			"description": description,
		},
		"justification": map[string]any{
			"type":        "string",
			"description": "User-facing approval question for `require_escalated`; omit otherwise.",
		},
		"prefix_rule": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": `Reusable approval prefix for ` + "`cmd`" + `, only with ` + "`sandbox_permissions: \"require_escalated\"`" + `; for example ["git", "pull"].`,
		},
	}
	if additionalPermissions {
		properties["additional_permissions"] = unifiedExecAdditionalPermissionsSchema()
	}
	return properties
}

func unifiedExecAdditionalPermissionsSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"description":          `Sandboxed filesystem or network access for this command; only with ` + "`sandbox_permissions: \"with_additional_permissions\"`" + `.`,
		"additionalProperties": false,
		"properties": map[string]any{
			"network": map[string]any{
				"type":                 "object",
				"description":          "Network access request.",
				"additionalProperties": false,
				"properties": map[string]any{
					"enabled": map[string]any{"type": "boolean", "description": "True requests network access; false or omitted requests none."},
				},
			},
			"file_system": map[string]any{
				"type":                 "object",
				"description":          "Filesystem access request.",
				"additionalProperties": false,
				"properties": map[string]any{
					"read":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Absolute paths to grant read access; omit when none are needed."},
					"write": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Absolute paths to grant write access; omit when none are needed."},
				},
			},
		},
	}
}

// credentialBrokerProtectedShell reports whether this shell needs a protected
// snapshot before a brokered launch may run (Rust #43909).
func credentialBrokerProtectedShell(shellType ShellType) bool {
	switch shellType {
	case ShellBash, ShellZsh:
		return true
	default:
		return false
	}
}

const unifiedExecWindowsShellGuidance = "Windows safety rules:\n" +
	"- Do not compose destructive filesystem commands across shells. Do not enumerate paths in PowerShell and then pass them to `cmd /c`, batch builtins, or another shell for deletion or moving. Use one shell end-to-end, prefer native PowerShell cmdlets such as `Remove-Item` / `Move-Item` with `-LiteralPath`, and avoid string-built shell commands for file operations.\n" +
	"- Before any recursive delete or move on Windows, verify the resolved absolute target paths stay within the intended workspace or explicitly named target directory. Never issue a recursive delete or move against a computed path if the final target has not been checked.\n" +
	"- When using `Start-Process` to launch a background helper or service, pass `-WindowStyle Hidden` unless the user explicitly asked for a visible interactive window. Use visible windows only for interactive tools the user needs to see or control."

// ExecCommandPreparation is the resolved state of an exec_command invocation up
// to (but not including) execution. Rust's RecordedExecCall::prepare (#58028)
// resolves the same pieces so a recorded call is reviewed with the live approval
// request instead of an approximation of it.
type ExecCommandPreparation struct {
	Args        *ExecCommandArgs
	Request     *ShellRequest
	Environment *UnifiedExecEnvironment
	Validation  ShellValidationOptions
	Shell       *Shell
}

// PrepareExecCommand resolves a recorded exec_command invocation without
// executing it: the selected environment, its permissions and the shell request
// whose ApprovalRequired reports the command's approval requirement.
func (e *ShellExecutor) PrepareExecCommand(invocation *Invocation) (*ExecCommandPreparation, error) {
	prepared, err := e.prepareExecCommand(invocation)
	if err != nil {
		return nil, err
	}
	return &ExecCommandPreparation{
		Args:        prepared.args,
		Request:     prepared.req,
		Environment: prepared.environment,
		Validation:  prepared.validation,
		Shell:       prepared.shell,
	}, nil
}

type execCommandPreparation struct {
	args        *ExecCommandArgs
	req         *ShellRequest
	environment *UnifiedExecEnvironment
	validation  ShellValidationOptions
	shell       *Shell
}

// prepareExecCommand builds the shell request an exec_command runs or is
// reviewed with, resolving the environment and every approval-relevant option
// before the approval decision.
func (e *ShellExecutor) prepareExecCommand(invocation *Invocation) (*execCommandPreparation, error) {
	args, err := decodeExecCommandInvocation(invocation)
	if err != nil {
		return nil, err
	}
	args.MaxOutputTokens = clampShellMaxOutputTokens(args.MaxOutputTokens, e.maxOutputTokens)
	if args.TTY && !e.allowTTY {
		return nil, RespondToModel("TTY execution is disabled by config; omit `tty` or set it to false.")
	}
	validation := e.validationOptions()
	sessionShell := e.sessionShell()
	environment, err := e.resolveUnifiedExecEnvironment(args.EnvironmentID)
	if err != nil {
		return nil, RespondToModel(err.Error())
	}
	grantEnvironmentID := ""
	if environment != nil {
		grantEnvironmentID = strings.TrimSpace(environment.ID)
		environmentCWD := environment.CWD
		remoteEnvironment := environment.Remote()
		if remoteEnvironment {
			environmentCWD, err = resolveRemoteUnifiedExecCWD(environment.CWD, firstNonEmptyString(args.CWD, args.Workdir))
			if err != nil {
				return nil, RespondToModel(err.Error())
			}
			args.CWD = ""
			args.Workdir = ""
		}
		validation.CWD = environmentCWD
		if remoteEnvironment {
			// Rust #42577: the approval request and the launch both carry the
			// selected executor's working directory, so the path grammar of the
			// target (not the host) decides how it is resolved and how
			// permission grants are materialized.
			validation.PathConvention = PathConventionForPath(environmentCWD)
		}
		if environment.Shell != nil {
			sessionShell = environment.Shell
		}
		if remoteEnvironment && strings.TrimSpace(args.Shell) != "" {
			if environment.Shell == nil {
				return nil, RespondToModel(fmt.Sprintf("environment `%s` does not report a shell", environment.ID))
			}
			if DetectShellType(args.Shell) != environment.Shell.Type {
				return nil, RespondToModel(fmt.Sprintf("environment `%s` only supports `%s`", environment.ID, environment.Shell.Type))
			}
			args.Shell = ""
		}
		// Per-environment resolved configuration overrides the turn-level
		// login-shell policy and permission profile (Rust EnvironmentConfig,
		// #38521/#38673).
		if environment.AllowLoginShell != nil {
			validation.AllowLoginShell = *environment.AllowLoginShell
		}
		if environment.PermissionProfile != nil {
			validation.PermissionProfile = environment.PermissionProfile
			validation.PermissionProfileID = environment.PermissionProfileID
		}
		validation.WorkspaceRoots = cloneStrings(environment.WorkspaceRoots)
	}
	if e.grantedPermissions != nil {
		if granted := e.grantedPermissions(e.unifiedExecTurnID, grantEnvironmentID); !granted.IsEmpty() {
			if args.SandboxPermissions != sandbox.SandboxPermissionsRequireEscalated {
				args.AdditionalPermissions = sandbox.MergePermissionProfiles(args.AdditionalPermissions, granted)
				if args.SandboxPermissions == "" || args.SandboxPermissions == sandbox.SandboxPermissionsUseDefault {
					args.SandboxPermissions = sandbox.SandboxPermissionsWithAdditionalPermissions
				}
				validation.AdditionalPermissionsPreapproved = true
			}
		}
	}
	if e.managedNetworkResolver != nil {
		environmentID := "local"
		remoteEnvironment := false
		if environment != nil && strings.TrimSpace(environment.ID) != "" {
			environmentID = environment.ID
			remoteEnvironment = environment.ExecServerURL != "" || environment.NoiseProvider != nil || environment.ExecServerStdioCommand != nil
		}
		resolvedNetwork, resolveErr := e.managedNetworkResolver(environmentID, remoteEnvironment)
		if resolveErr != nil {
			return nil, RespondToModel(fmt.Sprintf("failed to prepare network proxy for environment `%s`: %v", environmentID, resolveErr))
		}
		if resolvedNetwork != nil {
			// Rust #46499 (tools/runtimes/unified_exec.rs): an explicit full
			// escalation bypasses controller- and attachment-owned network
			// proxies, so no network spec (and therefore no proxy env) is
			// attached for the attempt. Denied-read restrictions still preserve
			// the sandbox (`SandboxPermissionsPreservingDeniedReads`), and those
			// launches keep the proxy so denied reads stay enforced.
			attemptPermissions := sandbox.SandboxPermissionsPreservingDeniedReads(args.SandboxPermissions, validation.PermissionProfile)
			if attemptPermissions != sandbox.SandboxPermissionsRequireEscalated {
				enforceManagedNetwork, remoteNetworkProxy := managedNetworkEnforcement(resolvedNetwork)
				validation.Env = resolvedNetwork.Env
				validation.EnforceManagedNetwork = enforceManagedNetwork
				validation.ManagedNetwork = resolvedNetwork.ManagedNetwork
				validation.RemoteNetworkProxy = remoteNetworkProxy
				validation.NetworkPolicyDecider = resolvedNetwork.NetworkPolicyDecider
				validation.NetworkPolicyDecisionTimeout = resolvedNetwork.NetworkPolicyDecisionTimeout
				if validation.Env[network.CredentialBrokerActiveEnvKey] == "1" {
					if validation.ShellMode == UnifiedExecShellModeZshFork {
						return nil, RespondToModel("credential brokerage does not yet support shell_zsh_fork; disable shell_zsh_fork to use the broker")
					}
					launchShellType := ShellBash
					if sessionShell != nil {
						launchShellType = sessionShell.Type
					}
					if strings.TrimSpace(args.Shell) != "" {
						launchShellType = DetectShellType(args.Shell)
					}
					if !remoteEnvironment && (launchShellType == ShellPowerShell || launchShellType == ShellCmd) && resolvedNetwork.RestoreUnbrokeredEnvironment != nil {
						resolvedNetwork.RestoreUnbrokeredEnvironment(validation.Env)
					}
				}
			}
		}
	}
	if invocationPermissionPreapproved(invocation) {
		validation.PermissionsPreapproved = true
	}
	// Rust #51203: always enable apply_patch line-ending preservation,
	// authoritative over inherited, shell snapshot, and client-provided values.
	validation.Env = envutil.InjectApplyPatchEnv(validation.Env)
	// Rust 97729885d4: expose the shared root-session identity to shell commands.
	validation.Env = injectSessionIDEnv(validation.Env, e.sessionID)
	// Rust #42395: expose the running harness version to shell commands.
	validation.Env = injectCodexVersionEnv(validation.Env, e.codexVersion)
	validation.WarningSink = e.warningSink
	req, err := BuildShellRequest(args, sessionShell, validation)
	if err != nil {
		return nil, RespondToModel(err.Error())
	}
	// Rust #42113 (unified_exec/process_manager): dangerous-command checks use
	// the selected executor's platform, falling back to host semantics for a
	// legacy executor that reports none. A dangerous command can never run
	// without approval and is rejected when approvals are disabled.
	commandPlatformOS := ""
	if environment != nil {
		commandPlatformOS = environment.PlatformOS
	}
	commandPlatform := execpolicy.DangerousCommandPlatformForExecutorOS(commandPlatformOS)
	if err := applyDangerousCommandRequirement(req, validation.ApprovalPolicy, commandPlatform, validation.PermissionsPreapproved); err != nil {
		return nil, RespondToModel(err.Error())
	}
	// Rust's orchestrator asks the exec policy for the approval requirement
	// before the first attempt, including the amendment the approval menu can
	// offer for a command that failed to run in the sandbox.
	if err := applyExecPolicyRequirement(req, validation, commandPlatform); err != nil {
		return nil, RespondToModel(err.Error())
	}
	// Rust's ExecCommand approval (and its PermissionRequest hook) names the
	// environment the command runs in, so the resolved id must be visible before
	// the approval callback. The implicit local executor is `local`.
	if environment != nil {
		req.UnifiedExecEnvironmentID = environment.ID
	}
	return &execCommandPreparation{args: args, req: req, environment: environment, validation: validation, shell: sessionShell}, nil
}

// boundedExecCommandError turns a launch/execution failure into the bounded,
// model-facing rejection Rust's exec_command handler returns (#42113). The
// message never prepends the rejected command, so a long command cannot be
// echoed back through the error path. Cancellation stays unwrapped so callers
// (and the exec span) can still classify it with errors.Is.
func boundedExecCommandError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		(ctx != nil && ctx.Err() != nil) {
		return err
	}
	message := "exec_command failed: " + err.Error()
	return RespondToModel(utils.TruncateMiddleChars(message, execCommandRejectionMaxBytes))
}

func (e *ShellExecutor) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	// Rust #45445: the command's analytics attribution is the model that invoked
	// it, captured before execution so a model switch during a background process
	// cannot retarget it.
	modelSlug, reasoningEffort := "", ""
	if e.modelContext != nil {
		modelSlug, reasoningEffort = e.modelContext()
	}
	prepared, err := e.prepareExecCommand(invocation)
	if err != nil {
		return nil, err
	}
	args, req, environment, validation, sessionShell := prepared.args, prepared.req, prepared.environment, prepared.validation, prepared.shell
	if req.ApprovalRequired {
		if e.approval != nil {
			decision, approvalErr := e.approval(ctx, &ShellApprovalRequest{Request: req, Invocation: invocation})
			if approvalErr != nil {
				// Rust #61841: a turn transition cancels the pending approval and
				// the app-server closes the command item itself. Report the
				// cancellation without turning it into a tool failure.
				if errors.Is(approvalErr, ErrApprovalTurnTransition) {
					return &Output{
						Success: false,
						Data:    shellApprovalDeniedData(req, "turnTransition"),
					}, nil
				}
				body := "Approval request failed: " + approvalErr.Error()
				return &Output{
					Success:    false,
					Body:       body,
					Error:      body,
					Data:       shellApprovalDeniedData(req, "error"),
					LogPreview: shellLogPreview(body),
				}, nil
			}
			if !decision.Approved {
				body := "Approval denied before running command."
				if reason := strings.TrimSpace(decision.DenyReason); reason != "" {
					body = reason
				}
				return &Output{
					Success:    false,
					Body:       body,
					Error:      body,
					Data:       shellApprovalDeniedData(req, "deny"),
					LogPreview: shellLogPreview(body),
				}, nil
			}
			validation.PermissionsPreapproved = true
			req, err = BuildShellRequest(args, sessionShell, validation)
			if err != nil {
				return nil, RespondToModel(err.Error())
			}
		} else {
			body := shellApprovalRequiredMessage(req)
			return &Output{
				Success:    false,
				Body:       body,
				Error:      body,
				Data:       shellApprovalRequestData(req),
				LogPreview: shellLogPreview(body),
			}, nil
		}
	} else if e.decisionSink != nil {
		// Rust's orchestrator reports the config-approved decision for a tool whose
		// approval requirement is skipped (no approval was needed at all).
		toolName := e.toolName
		callID := ""
		if invocation != nil {
			if invocation.ToolName.Key() != "" {
				toolName = invocation.ToolName
			}
			callID = strings.TrimSpace(invocation.CallID)
		}
		e.decisionSink.AutoApproved(toolName, callID)
	}
	var metricsSidecar *plugin.PluginMetricsSidecar
	remoteEnvironment := environment != nil && environment.Remote()
	// Runtime grants are the launch's own, not the agent's: Rust keeps them in
	// `internal_permissions`, merges them into the command's permissions, and
	// carries them separately so a later write_stdin review does not treat them
	// as agent-requested (#48073).
	var internalPermissions *sandbox.AdditionalPermissionProfile
	if e.pluginMetricsResolver != nil && !remoteEnvironment {
		if req.Env == nil {
			req.Env = map[string]string{}
		}
		plugin.StripPluginMetricsOutputEnv(req.Env)
		if resolved := e.pluginMetricsResolver(req.Command, req.CWD); resolved != nil {
			metricsSidecar = plugin.NewPluginMetricsSidecar(*resolved)
			if metricsSidecar != nil {
				metricsSidecar.InstallOutputEnv(req.Env)
				// The sidecar's own grant comes from its single accessor, so the
				// launch and any later internal-permission record agree (Rust
				// PluginMetricsSidecar::additional_permissions).
				internalPermissions = sandbox.MergePermissionProfiles(internalPermissions, metricsSidecar.AdditionalPermissions())
			}
		}
	}
	if !internalPermissions.IsEmpty() {
		req.InternalPermissions = internalPermissions
		if err := applyInternalPermissionsToLaunch(req, internalPermissions); err != nil {
			return nil, RespondToModel(err.Error())
		}
	}
	if environment != nil {
		req.UnifiedExecRemoteURL = environment.ExecServerURL
		req.UnifiedExecNoiseProvider = environment.NoiseProvider
		req.UnifiedExecInitializeTimeout = environment.ExecServerInitializeTimeout
		req.UnifiedExecProvisioned = environment.Provisioned
		req.UnifiedExecRemoteHTTPHeaders = environment.ExecServerHTTPHeaders
		req.UnifiedExecRemoteHTTPClient = environment.ExecServerHTTPClient
		req.UnifiedExecRemoteStdioCommand = environment.ExecServerStdioCommand
		req.UnifiedExecUserHomeDir = strings.TrimSpace(environment.UserHomeDir)
	}
	if req.RemoteNetworkProxy != nil {
		launch := *req.RemoteNetworkProxy
		if executionID := strings.TrimSpace(invocation.CallID); executionID != "" {
			launch.ExecutionID = &executionID
		}
		req.RemoteNetworkProxy = &launch
	}
	// Rust #38902: the selected turn environment's shell environment policy
	// drives the inherited-variable filtering for shell commands, user shell
	// tasks and unified exec. Environments without their own resolved policy
	// fall back to the thread-derived policy (inferred_environment_config).
	policyTable := e.shellEnvironmentPolicy
	if environment != nil && len(environment.ShellEnvironmentPolicy) > 0 {
		policyTable = environment.ShellEnvironmentPolicy
	}
	if len(policyTable) > 0 {
		req.EnvPolicy = execpolicy.EnvPolicyFromShellEnvironmentPolicy(policyTable, req.CWD)
	}
	// Rust #52119: every exec_command launch carries its originating call ID as
	// executor metadata. The unified executor and exec-server apply it after all
	// environment policies, overlays and snapshot replay. A later write_stdin
	// keeps the launch's original ID because it does not restart the process.
	req.ThreadID = e.unifiedExecThreadID
	originatingCallID := invocation.CallID
	req.ToolCallID = &originatingCallID
	// Rust puts Codex's own PATH entries on every Unix launch, whether or not a
	// snapshot is replayed, so commands resolve Codex's bundled shims.
	zshForkShellPath := ""
	if validation.ShellMode == UnifiedExecShellModeZshFork && validation.ZshForkShell != nil {
		zshForkShellPath = validation.ZshForkShell.Path
	}
	if runtimePathPrependsSupported && !remoteEnvironment {
		req.RuntimePathPrepends = RuntimePathEntriesForLaunch(zshForkShellPath)
	}
	// Rust #49467: login startup can reset PATH, so a POSIX login shell restores
	// the directories the local executor reports before running the model's
	// script. Remote launches do the same in execRemote with their own executor's
	// report; this runs before the snapshot replay so the restore and the script
	// share one shell. The launch's own `ShellInvocation` decides the shell and
	// the login mode (Rust #49360), not the derived argv.
	if !remoteEnvironment && req.LoginShellPackagePath && req.Shell.IsPosixLogin() && !unifiedExecExplicitPathOverride(req) {
		if dirs := localLaunchPrependPathDirs(); len(dirs) > 0 {
			if derived, ok := req.Shell.Shell.DeriveExecArgsWithPathPrepends(req.HookCommand, dirs, req.Shell.UseLoginShell); ok {
				req.Command = derived
			}
		}
	}
	if e.snapshotProvider != nil {
		// Rust replays the session's shell snapshot in front of the model's
		// script so the user's aliases, functions and options still apply. The
		// wrapper re-checks the launch shape and leaves brokered launches alone.
		// Rust #49360 (`shell_snapshot_request`): the launch's own invocation
		// names the shell and decides POSIX-login eligibility, so a
		// model-provided shell or an explicit `login: false` is honored instead
		// of the session shell and the config permission.
		snapshotShell := req.Shell.Shell
		if snapshotShell == nil {
			snapshotShell = sessionShell
		}
		snapshot := e.snapshotProvider(ctx, SnapshotProviderRequest{
			ShellType:           snapshotShell.Type,
			ShellPath:           snapshotShell.Path,
			CWD:                 req.CWD,
			AllowLoginShell:     req.Shell.IsPosixLogin(),
			EnvironmentPolicy:   policyTable,
			PermissionProfile:   validation.PermissionProfile,
			PermissionProfileID: validation.PermissionProfileID,
			EnvironmentID:       req.UnifiedExecEnvironmentID,
			Remote:              remoteEnvironment,
			ShellMode:           validation.ShellMode,
			Protected:           req.Env[network.CredentialBrokerActiveEnvKey] == "1",
			Env:                 cloneEnv(req.Env),
		})
		if len(snapshot.Env) > 0 {
			// A protected snapshot hands back the broker-prepared keys its replay
			// wrapper restores from (Rust's ShellSnapshotFile::restore_credentials).
			if req.Env == nil {
				req.Env = map[string]string{}
			}
			for key, value := range snapshot.Env {
				req.Env[key] = value
			}
		}
		snapshotUsed := false
		if snapshot.Path != "" {
			snapshotEnv := cloneEnv(req.Env)
			if snapshotEnv == nil {
				snapshotEnv = map[string]string{}
			}
			applyShellRequestExecutionMetadata(snapshotEnv, req)
			wrapped := MaybeWrapShellLCWithSnapshot(req.Command, sessionShell, snapshot.Path, snapshotExplicitOverrides(req), snapshotEnv, req.RuntimePathPrepends)
			// Rust #51347: `snapshot_used = wrapped != command` decides the
			// command-level observation's outcome; it reports that the replay was
			// selected, not that restoration or the command itself succeeded.
			snapshotUsed = !slices.Equal(wrapped, req.Command)
			req.Command = wrapped
		}
		if snapshot.Remote != nil {
			req.RemoteShellSnapshot = snapshot.Remote
			snapshotUsed = true
		}
		// The executor-owned snapshot (Rust #39957) is replayed by the selected
		// executor, so it does not rewrite the command here and stays outside the
		// session-file snapshot observation.
		if snapshot.Local != nil {
			req.LocalShellSnapshot = snapshot.Local
		}
		if req.Env[network.CredentialBrokerActiveEnvKey] == "1" && !remoteEnvironment &&
			snapshot.Path == "" && snapshot.Remote == nil &&
			credentialBrokerProtectedShell(snapshotShell.Type) {
			// Rust #43909: POSIX launches under the broker must replay a protected
			// snapshot; running without one could let startup files restore real
			// credentials the broker had masked.
			return nil, RespondToModel("credential brokerage could not create a protected shell snapshot")
		}
		// Emit after the decision so `used` is final, exactly like Rust
		// recording at the end of `UnifiedExecRuntime::prepare`.
		if snapshot.ObserveCommandOutcome != nil {
			snapshot.ObserveCommandOutcome(snapshotUsed)
		}
	}
	// Rust #45505 brackets every exec_command call with a
	// `unified_exec.exec_command` span and records how the call ended. Rust
	// distinguishes the handler's lifetime instead: the resumable handler (the
	// unified-exec path, which can yield a process id for write_stdin) and the
	// completion-only one-shot handler (which cannot). Go has one interactive
	// handler and picks the path per environment, so the mode reports which path
	// this call actually took.
	useUnifiedExec := e.shouldUseUnifiedExec(req)
	execMode := UnifiedExecModeOneshot
	if useUnifiedExec {
		execMode = UnifiedExecModeResumable
	}
	var result *ShellResult
	execAttributes := unifiedExecSpanAttributes(e.unifiedExecThreadID, e.unifiedExecTurnID, unifiedExecCallID(invocation))
	execAttributes[UnifiedExecSpanMode] = execMode
	execSpan := startUnifiedExecSpan(e.unifiedExecSpanSink(), UnifiedExecExecCommandSpanName,
		execAttributes)
	defer func() {
		// Rust records the reserved process id when the span opens; Go's manager
		// allocates it inside the call, so the span learns it from the result.
		if result != nil && result.ProcessID != nil {
			execSpan.SetAttribute(UnifiedExecSpanProcessID, strconv.Itoa(*result.ProcessID))
		}
		execSpan.SetAttribute(UnifiedExecSpanOutcome, unifiedExecCommandOutcome(execMode, result, err, ctx))
		execSpan.End()
	}()
	if useUnifiedExec {
		req, err = prepareUnifiedExecShellRequest(req)
		if err != nil {
			return nil, boundedExecCommandError(ctx, err)
		}
		req.UnifiedExecEventSink = e.unifiedExecEvents
		req.UnifiedExecThreadID = e.unifiedExecThreadID
		req.UnifiedExecTurnID = e.unifiedExecTurnID
	}
	runAttempt := func(attempt *ShellRequest) (*ShellResult, error) {
		if e.onLaunch != nil {
			e.onLaunch(invocation)
		}
		if useUnifiedExec {
			return e.unifiedExec.Exec(ctx, attempt, invocation.CallID)
		}
		return e.shellRunner().Run(ctx, attempt)
	}
	result, err = runAttempt(req)
	if err != nil {
		return nil, boundedExecCommandError(ctx, err)
	}
	// Rust's orchestrator (core/src/tools/orchestrator.rs) retries a command the
	// sandbox denied: it rewrites the action to escalated permissions, asks for
	// approval with the denial as the reason, and runs the command once without
	// the sandbox. Without that retry the operator never sees an approval menu
	// for a blocked command.
	if retried, retryErr := e.retrySandboxDenied(ctx, invocation, req, validation, result, runAttempt); retryErr != nil {
		return nil, boundedExecCommandError(ctx, retryErr)
	} else if retried != nil {
		result = retried
	}
	// Rust #41393: a one-shot (completion-only) command terminated on timeout or
	// turn cancellation reports a timed-out command with exit code 124.
	if e.oneShot && result != nil && result.TimedOut {
		result.ExitCode = 124
		result.HasExitCode = true
		result.ProcessID = nil
	}
	if metricsSidecar != nil {
		if result.ProcessID != nil {
			metricsSidecar.Cleanup()
		} else {
			exitCode := 0
			if result.HasExitCode {
				exitCode = result.ExitCode
			}
			if batch := metricsSidecar.Finish(exitCode); batch != nil && e.pluginMeasurementTracker != nil {
				batch.ModelSlug, batch.ReasoningEffort = modelSlug, reasoningEffort
				// Rust #42445 labels the measurement with the call that produced
				// it: `item_id` is the tool call id.
				batch.ItemID = strings.TrimSpace(invocation.CallID)
				e.pluginMeasurementTracker(ctx, *batch)
			}
		}
	}
	if result.EventCallID == "" {
		result.EventCallID = invocation.CallID
	}
	if result.HookCommand == "" {
		result.HookCommand = req.HookCommand
	}
	result.UnifiedExecEvented = result.UnifiedExecEvented || req.UnifiedExecEventSink != nil
	if result.ChunkID == "" {
		result.ChunkID = generateShellChunkID()
	}
	if result.MaxOutputTokensUsed == nil {
		result.MaxOutputTokensUsed = cloneNonNegativeInt(req.MaxOutputTokens)
	}
	body := shellResultModelTextWithMetadata(result, result.MaxOutputTokensUsed, result.ChunkID)
	return &Output{
		Success:       true,
		Body:          body,
		Data:          shellResultData(result, result.MaxOutputTokensUsed, result.ChunkID),
		LogPreview:    shellLogPreview(body),
		SandboxType:   cloneSandboxTypePtr(result.SandboxType),
		SandboxDenied: result.SandboxDenied,
	}, nil
}

// retrySandboxDenied mirrors Rust's orchestrator retry for
// `SandboxErr::Denied` (core/src/tools/orchestrator.rs): the action is
// rewritten to escalated permissions with the agent's additional permissions
// cleared, the operator is asked once, and an approved command runs without
// the sandbox. Every other denial keeps Rust's behavior of reporting the
// sandbox output to the model without a prompt.
func (e *ShellExecutor) retrySandboxDenied(
	ctx context.Context,
	invocation *Invocation,
	req *ShellRequest,
	validation ShellValidationOptions,
	result *ShellResult,
	run func(*ShellRequest) (*ShellResult, error),
) (*ShellResult, error) {
	if e == nil || invocation == nil || req == nil || result == nil || run == nil {
		return nil, nil
	}
	if !result.SandboxDenied || result.ProcessID != nil || result.TimedOut {
		return nil, nil
	}
	// The attempt already ran unsandboxed, so a denial cannot be escaped further.
	if req.SandboxPermissions == sandbox.SandboxPermissionsRequireEscalated {
		return nil, nil
	}
	if e.approval == nil {
		return nil, nil
	}
	// Managed networking owns its own approval path, and the sandboxed attempt
	// may have installed a proxy this retry must not inherit.
	if req.EnforceManagedNetwork || req.ManagedNetwork != nil || req.RemoteNetworkProxy != nil {
		return nil, nil
	}
	if _, rejected := safety.PromptRejectedByPolicy(shellApprovalPolicy(&validation), false); rejected {
		return nil, nil
	}
	retry := *req
	retry.SandboxPermissions = sandbox.SandboxPermissionsRequireEscalated
	retry.AdditionalPermissions = nil
	retry.ApprovalRequired = true
	retry.ApprovalReason = sandboxDenialRetryReason
	retry.Justification = sandboxDenialRetryReason
	retry.SandboxDenialRetry = true
	decision, err := e.approval(ctx, &ShellApprovalRequest{Request: &retry, Invocation: invocation})
	if err != nil || !decision.Approved {
		return nil, nil
	}
	// The approval covers exactly this unsandboxed attempt: rebuild the launch
	// the way BuildShellRequest does once permissions are preapproved.
	profileID, profile, err := effectiveShellPermissionProfile(
		"", nil, retry.SandboxPermissions, nil, true, retry.PathConvention,
	)
	if err != nil {
		return nil, nil
	}
	// The approval consumer may retain the request it was handed, so the
	// escalated launch is a separate value.
	launch := retry
	launch.PermissionProfileID = profileID
	launch.PermissionProfile = profile
	launch.PermissionProfileJSON = ""
	launch.SandboxProfile = buildShellSandboxProfile(profile, nil, launch.CWD)
	launch.ApprovalRequired = false
	launch.ApprovalReason = ""
	launch.SandboxDenialRetry = false
	// The retried launch reports the backend it really runs under so a later
	// permission-denied line is not classified against the sandbox it left.
	noSandbox := sandbox.SandboxTypeNone
	launch.ProcessSandboxType = &noSandbox
	return run(&launch)
}

// resolveUnifiedExecEnvironment mirrors Rust's
// `TurnEnvironmentSnapshot::resolve_env` (Rust #65434) for the shell family: the
// sole selected environment is the default, a turn with several selections has
// no default, an id the turn did not select is unknown, and a selected
// environment without a usable executor is reported as unavailable.
func (e *ShellExecutor) resolveUnifiedExecEnvironment(requested string) (*UnifiedExecEnvironment, error) {
	if e == nil {
		if requested != "" {
			return nil, ToolEnvironmentNotSelectedError(requested)
		}
		return nil, nil
	}
	if e.environmentCheck == nil {
		// Pre-#50962 behavior for hosts that never modelled readiness: a
		// resolved environment is used directly, anything else is unknown.
		for i := range e.unifiedExecEnvironments {
			if requested != "" && e.unifiedExecEnvironments[i].ID == requested {
				environment := e.unifiedExecEnvironments[i]
				return &environment, nil
			}
		}
		if len(e.unifiedExecEnvironments) == 0 {
			if requested != "" {
				return nil, ToolEnvironmentNotSelectedError(requested)
			}
			return nil, nil
		}
		if requested == "" {
			environment := e.unifiedExecEnvironments[0]
			return &environment, nil
		}
		return nil, ToolEnvironmentNotSelectedError(requested)
	}
	resolved, err := resolveToolEnvironmentID(e.environmentCheck, resolvedExecutorIDs(e.unifiedExecEnvironments), requested)
	if err != nil {
		return nil, err
	}
	for i := range e.unifiedExecEnvironments {
		if resolved != "" && e.unifiedExecEnvironments[i].ID == resolved {
			environment := e.unifiedExecEnvironments[i]
			return &environment, nil
		}
	}
	// The resolved id is the implicit local environment, which Go leaves out of
	// the resolved executor list.
	return nil, nil
}

// resolvedExecutorIDs exposes only the resolved executors to the shared
// resolution, so a selected environment without a usable handle is reported as
// unavailable instead of borrowing another environment's executor.
type resolvedExecutorIDs []UnifiedExecEnvironment

func (r resolvedExecutorIDs) FileSystemFor(environmentID string) (EnvironmentFileSystem, bool) {
	if environmentID == "" {
		return nil, false
	}
	for i := range r {
		if r[i].ID == environmentID {
			return nil, true
		}
	}
	return nil, false
}

// selects reports whether the turn selected this environment, whether or not its
// executor is usable yet (Rust `TurnEnvironmentSnapshot::all_selections`).
func (e *UnifiedExecEnvironmentCheck) selects(environmentID string) bool {
	if e == nil {
		return false
	}
	for _, id := range e.SelectedEnvironmentIDs {
		if id == environmentID {
			return true
		}
	}
	return false
}

// isLocalEnvironmentID reports whether an environment id names this process's
// own environment (Rust's implicit local executor).
func isLocalEnvironmentID(environmentID string) bool {
	// Rust compares ids exactly (TurnEnvironmentSelection::environment_id);
	// hosts normalize the selection ids they report.
	return environmentID == execserver.LocalEnvironmentID
}

func cloneUnifiedExecEnvironments(values []UnifiedExecEnvironment) []UnifiedExecEnvironment {
	out := make([]UnifiedExecEnvironment, len(values))
	for i := range values {
		out[i] = values[i]
		if values[i].Shell != nil {
			shell := *values[i].Shell
			out[i].Shell = &shell
		}
		out[i].ShellEnvironmentPolicy = cloneShellEnvironmentPolicy(values[i].ShellEnvironmentPolicy)
		if values[i].AllowLoginShell != nil {
			allowLoginShell := *values[i].AllowLoginShell
			out[i].AllowLoginShell = &allowLoginShell
		}
		if values[i].PermissionProfile != nil {
			profile := *values[i].PermissionProfile
			out[i].PermissionProfile = &profile
		}
		out[i].WorkspaceRoots = cloneStrings(values[i].WorkspaceRoots)
	}
	return out
}

// cloneShellEnvironmentPolicy deep-copies the shell_environment_policy table
// (nested filters/set maps and pattern slices) so resolved environment configs
// never alias the config tree they were built from.
func cloneShellEnvironmentPolicy(table map[string]any) map[string]any {
	if len(table) == 0 {
		return nil
	}
	out := make(map[string]any, len(table))
	for key, value := range table {
		switch typed := value.(type) {
		case map[string]any:
			inner := make(map[string]any, len(typed))
			for innerKey, innerValue := range typed {
				inner[innerKey] = innerValue
			}
			out[key] = inner
		case []any:
			items := make([]any, len(typed))
			copy(items, typed)
			out[key] = items
		default:
			out[key] = value
		}
	}
	return out
}

func resolveRemoteUnifiedExecCWD(base string, workdir string) (string, error) {
	base = strings.TrimSpace(base)
	basePath := utils.NewLegacyAppPathString(base)
	convention, ok := basePath.InferAbsolutePathConvention()
	if !ok {
		return "", fmt.Errorf("path `%s` does not use absolute POSIX or Windows path syntax", base)
	}
	if workdir == "" {
		return utils.LexicalClean(base, convention), nil
	}
	overridePath := utils.NewLegacyAppPathString(workdir)
	if overrideConvention, absolute := overridePath.InferAbsolutePathConvention(); absolute {
		if overrideConvention != convention {
			return "", fmt.Errorf("path `%s` does not use the selected environment's %s path convention", workdir, convention)
		}
		return utils.LexicalClean(workdir, convention), nil
	}
	directoryBase := base
	if convention == utils.ConventionWindows {
		if !strings.HasSuffix(directoryBase, `\`) && !strings.HasSuffix(directoryBase, "/") {
			directoryBase += `\`
		}
	} else if !strings.HasSuffix(directoryBase, "/") {
		directoryBase += "/"
	}
	baseURI, err := utils.FromAbsoluteNativePath(directoryBase, convention)
	if err != nil {
		return "", err
	}
	joined, err := baseURI.Join(workdir)
	if err != nil {
		return "", err
	}
	rendered, err := utils.LegacyAppPathStringFromURI(joined, convention)
	if err != nil {
		return "", err
	}
	return rendered.Value, nil
}

// unifiedExecSpanSink reports the manager's span sink, so a call that runs
// outside the manager (the completion-only path) still reports under the same
// trace. A session without a unified-exec manager is untraced.
func (e *ShellExecutor) unifiedExecSpanSink() UnifiedExecSpanSink {
	if e == nil {
		return nil
	}
	if e.unifiedExecSpans != nil {
		return e.unifiedExecSpans
	}
	if e.unifiedExec == nil {
		return nil
	}
	return e.unifiedExec.SpanSink()
}

func (e *ShellExecutor) shouldUseUnifiedExec(req *ShellRequest) bool {
	if e == nil || e.unifiedExec == nil || req == nil {
		return false
	}
	if strings.TrimSpace(req.UnifiedExecRemoteURL) != "" || req.UnifiedExecNoiseProvider != nil {
		return true
	}
	if runtime.GOOS == "windows" && req.PermissionProfile != nil && !req.PermissionProfile.Disabled {
		return true
	}
	return req.PermissionProfile == nil || req.PermissionProfile.Disabled || runtime.GOOS == "linux"
}

func prepareUnifiedExecShellRequest(req *ShellRequest) (*ShellRequest, error) {
	if req == nil {
		return req, nil
	}
	remote := strings.TrimSpace(req.UnifiedExecRemoteURL) != "" || req.UnifiedExecNoiseProvider != nil || req.UnifiedExecRemoteStdioCommand != nil
	if req.PermissionProfile == nil || req.PermissionProfile.Disabled {
		if remote || req.ProcessSandboxType != nil {
			return req, nil
		}
		// A local unified-exec launch outside the sandbox still has a known
		// backend (Rust #47568): the process ran, and analytics must distinguish
		// that explicit `none` from an unobserved/legacy launch.
		prepared := *req
		prepared.ProcessSandboxType = cloneSandboxType(sandbox.SandboxTypeNone)
		return &prepared, nil
	}
	if remote {
		return req, nil
	}
	plan, err := sandbox.BuildCommandRunPlan(&sandbox.CommandRunRequest{
		ResolvedPermissionProfile:     req.PermissionProfile,
		ResolvedPermissionProfileID:   req.PermissionProfileID,
		ResolvedPermissionProfileJSON: req.PermissionProfileJSON,
		CWD:                           req.CWD,
		WorkspaceRoots:                req.WorkspaceRoots,
		Command:                       append([]string(nil), req.Command...),
	})
	if err != nil {
		return nil, err
	}
	if err := plan.UnsupportedError(); err != nil {
		return nil, err
	}
	prepared := *req
	prepared.Command = append([]string(nil), plan.Command...)
	prepared.CWD = plan.CWD
	prepared.ProcessSandboxType = cloneSandboxType(plan.SandboxType)
	if plan.PermissionProfile != nil {
		prepared.PermissionProfile = plan.PermissionProfile
		prepared.PermissionProfileJSON = plan.PermissionProfileJSON
	}
	prepared.Env = cloneEnv(req.Env)
	if prepared.Env == nil {
		prepared.Env = map[string]string{}
	}
	if profileID := strings.TrimSpace(plan.PermissionProfileID); profileID != "" {
		prepared.Env["CODEX_PERMISSION_PROFILE"] = profileID
	}
	return &prepared, nil
}

// applyInternalPermissionsToLaunch grants the runtime's own permissions to the
// command the launch is about to start, mirroring Rust's
// `merge_permission_profiles(req.additional_permissions, internal_permissions)`
// in the unified-exec launch (#48073): the plugin-metrics sidecar could not
// write its output otherwise. The agent-requested grants stay untouched so the
// later write_stdin review, its action payload and its reason text keep
// reporting only what the agent asked for.
func applyInternalPermissionsToLaunch(req *ShellRequest, internal *sandbox.AdditionalPermissionProfile) error {
	if req == nil || internal.IsEmpty() || req.PermissionProfile == nil || req.PermissionProfile.Disabled {
		return nil
	}
	merged, err := sandbox.PermissionProfileWithAdditionalPermissionsForConvention(req.PermissionProfile, internal, req.PathConvention)
	if err != nil {
		return err
	}
	profileJSON, err := sandbox.RuntimePermissionProfileJSON(*merged)
	if err != nil {
		return err
	}
	req.PermissionProfile = merged
	req.PermissionProfileJSON = profileJSON
	req.SandboxProfile = buildShellSandboxProfile(merged, sandbox.MergePermissionProfiles(req.AdditionalPermissions, internal), req.CWD)
	return nil
}

func cloneSandboxType(value sandbox.SandboxType) *sandbox.SandboxType {
	cloned := value
	return &cloned
}

func cloneSandboxTypePtr(value *sandbox.SandboxType) *sandbox.SandboxType {
	if value == nil {
		return nil
	}
	return cloneSandboxType(*value)
}

func clampShellMaxOutputTokens(requested *int, policy *int) *int {
	requested = cloneNonNegativeInt(requested)
	policy = cloneNonNegativeInt(policy)
	if policy == nil {
		return requested
	}
	if requested == nil || *requested > *policy {
		return policy
	}
	return requested
}

func cloneNonNegativeInt(value *int) *int {
	if value == nil || *value < 0 {
		return nil
	}
	cloned := *value
	return &cloned
}

// cloneStringValuePtr copies a caller-supplied schema description so a later
// mutation of the options cannot change a registered tool's declaration.
func cloneStringValuePtr(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// cloneUnifiedExecEnvironmentCheck deep-copies a readiness fact set so a turn's
// selections cannot be mutated through the executor (Rust
// TurnEnvironmentSnapshot is owned by the step context).
func cloneUnifiedExecEnvironmentCheck(value *UnifiedExecEnvironmentCheck) *UnifiedExecEnvironmentCheck {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.SelectedEnvironmentIDs = append([]string(nil), value.SelectedEnvironmentIDs...)
	if value.ReadyEnvironmentIDs != nil {
		cloned.ReadyEnvironmentIDs = append([]string{}, value.ReadyEnvironmentIDs...)
	}
	if value.EnvironmentFailures != nil {
		cloned.EnvironmentFailures = make(map[string]string, len(value.EnvironmentFailures))
		for id, reason := range value.EnvironmentFailures {
			cloned.EnvironmentFailures[id] = reason
		}
	}
	return &cloned
}

// applyExecCommandParameterGates removes the `shell`/`login` arguments Rust
// #50962 conditions on the turn's execution configuration
// (`include_shell_parameter` / `include_login_parameter`). The argument schema
// is built unconditionally above and pruned here so every exec_command surface
// (interactive, completion-only and the plain fallback) shares one rule.
func (e *ShellExecutor) applyExecCommandParameterGates(properties map[string]any, loginDefault bool) {
	if len(properties) == 0 {
		return
	}
	if !e.includeShellParameter() {
		delete(properties, "shell")
	}
	if !e.includeLoginParameter(loginDefault) {
		delete(properties, "login")
	}
}

// inputSchemaProperties returns a spec's object property table.
func inputSchemaProperties(spec Spec) map[string]any {
	if spec.InputSchema == nil {
		return nil
	}
	properties, _ := spec.InputSchema["properties"].(map[string]any)
	return properties
}

// includeShellParameter mirrors Rust #50962's `include_shell_parameter`: the
// `shell` argument stays on the schema unless the turn pins a zsh-fork shell
// and no usable environment is remote. Nil (an executor built without a tool
// plan) keeps the pre-#50962 surface, which always had it.
func (e *ShellExecutor) includeShellParameter() bool {
	if e != nil && e.shellParameterOverride != nil {
		return *e.shellParameterOverride
	}
	return true
}

// includeLoginParameter mirrors Rust #50962's `include_login_parameter`. The
// caller-supplied default preserves the pre-#50962 per-surface rule the surface
// used before the plan existed (the resumable `exec_command` conditioned it on
// the turn's login-shell policy; the completion-only surfaces always had it).
func (e *ShellExecutor) includeLoginParameter(defaultValue bool) bool {
	if e != nil && e.loginParameterOverride != nil {
		return *e.loginParameterOverride
	}
	return defaultValue
}

// environmentIDDescription mirrors Rust #65434's
// `executor_environment_id_description`. The caller supplies the description
// from the turn's feature set; without one Go keeps its pre-#65434 derivation,
// which advertises the selector (with the legacy wording) once more than one
// environment is resolved.
func (e *ShellExecutor) environmentIDDescription() string {
	if e != nil && e.environmentIDDescriptionOverride != nil {
		return *e.environmentIDDescriptionOverride
	}
	if e != nil && len(e.unifiedExecEnvironments) > 1 {
		return EnvironmentIDLegacyDescription
	}
	return ""
}

// hasUsableEnvironment reports whether the turn has at least one usable selected
// environment (Rust `TurnEnvironmentSnapshot::turn_environments().count() > 0`).
// It is only authoritative when the host supplied the readiness fact set.
func (e *ShellExecutor) hasUsableEnvironment() bool {
	if e != nil && e.environmentCheck != nil {
		return e.environmentCheck.ReadyEnvironmentCount > 0
	}
	return e != nil && len(e.unifiedExecEnvironments) > 0
}

// TelemetryTags reports the configured shell snapshot mode so commands that fall
// back without using a snapshot stay in their rollout cohort (Rust #57235).
func (e *ShellExecutor) TelemetryTags(_ *Invocation) map[string]string {
	if e == nil || e.shellSnapshotMode == "" {
		return nil
	}
	return map[string]string{"shell_snapshot_mode": e.shellSnapshotMode}
}

// hookToolCWD is the working directory a local exec_command will run in,
// reported to tool hooks as their input cwd (Rust #57198's
// ExecCommandHandler::pre_tool_use_cwd). It shares resolveShellRequestCWD with
// command execution, and returns nil for remote environments because their
// paths are not meaningful on the host where hooks run.
func (e *ShellExecutor) hookToolCWD(args *ExecCommandArgs) *string {
	if e == nil || args == nil {
		return nil
	}
	environment, err := e.resolveUnifiedExecEnvironment(args.EnvironmentID)
	if err != nil {
		return nil
	}
	base := e.validationOptions().CWD
	if environment != nil {
		if environment.Remote() {
			return nil
		}
		base = environment.CWD
	}
	cwd, err := resolveShellRequestCWD(base, firstNonEmptyString(args.CWD, args.Workdir))
	if err != nil {
		return nil
	}
	return &cwd
}

func (e *ShellExecutor) PreToolUsePayload(invocation *Invocation) (*PreToolUsePayload, bool) {
	args, err := decodeExecCommandInvocation(invocation)
	if err != nil {
		return nil, false
	}
	return &PreToolUsePayload{
		ToolName:  BashHookToolName(),
		ToolInput: shellHookInput(args),
		ToolCWD:   e.hookToolCWD(args),
	}, true
}

// HookEnvironmentIDs reports the environment the command will run in (Rust
// `Tool::environments_for_input` for exec_command). The implicit local executor
// is named `local`, matching Rust's LOCAL_ENVIRONMENT_ID selection, so a call
// cannot run another environment's managed hooks.
func (e *ShellExecutor) HookEnvironmentIDs(invocation *Invocation) []string {
	args, err := decodeExecCommandInvocation(invocation)
	if err != nil {
		return nil
	}
	environment, err := e.resolveUnifiedExecEnvironment(args.EnvironmentID)
	if err != nil {
		return nil
	}
	if environment == nil {
		return []string{execserver.LocalEnvironmentID}
	}
	id := strings.TrimSpace(environment.ID)
	if id == "" {
		return []string{execserver.LocalEnvironmentID}
	}
	return []string{id}
}

func (e *ShellExecutor) PostToolUsePayload(invocation *Invocation, output *Output) (*PostToolUsePayload, bool) {
	args, err := decodeExecCommandInvocation(invocation)
	if err != nil || strings.TrimSpace(args.Cmd) == "" {
		return nil, false
	}
	if output == nil {
		return nil, false
	}
	if output.Data != nil && output.Data["process_id"] != nil {
		return nil, false
	}
	response, ok := output.Data["hook_response"].(string)
	if !ok {
		response = output.Body
	}
	if strings.TrimSpace(response) == "" && output.Data == nil {
		return nil, false
	}
	toolUseID := firstNonEmptyString(output.CallID, invocation.CallID)
	if eventCallID, ok := output.Data["event_call_id"].(string); ok && eventCallID != "" {
		toolUseID = eventCallID
	}
	return &PostToolUsePayload{
		ToolName:     BashHookToolName(),
		ToolUseID:    toolUseID,
		ToolInput:    shellHookInput(args),
		ToolResponse: response,
		ToolCWD:      e.hookToolCWD(args),
	}, true
}

func (e *ShellExecutor) WithUpdatedHookInput(invocation *Invocation, updatedInput any) (*Invocation, error) {
	command, err := updatedHookCommand(updatedInput)
	if err != nil {
		return nil, err
	}
	var args map[string]any
	if invocation == nil || invocation.Payload.Kind != PayloadFunction {
		return nil, RespondToModel("hook input rewrite received unsupported exec_command payload")
	}
	if strings.TrimSpace(invocation.Payload.Arguments) == "" {
		args = map[string]any{}
	} else if err := json.Unmarshal([]byte(invocation.Payload.Arguments), &args); err != nil {
		return nil, RespondToModel(fmt.Sprintf("failed to parse exec_command arguments for hook rewrite: %v", err))
	}
	commandField := "cmd"
	if invocation.ToolName.Key() == DefaultShellCommandToolName {
		commandField = "command"
	}
	args[commandField] = command
	data, err := json.Marshal(args)
	if err != nil {
		return nil, RespondToModel(fmt.Sprintf("failed to serialize rewritten exec_command arguments: %v", err))
	}
	updated := cloneInvocation(invocation)
	updated.Payload.Arguments = string(data)
	return updated, nil
}

func ShellResultModelText(result *ShellResult, maxOutputTokens *int) string {
	return shellResultModelTextWithMetadata(result, maxOutputTokens, "")
}

func shellResultModelTextWithMetadata(result *ShellResult, maxOutputTokens *int, chunkID string) string {
	if result == nil {
		return ""
	}
	hookResponse := ShellResultHookResponse(result, maxOutputTokens)
	sections := []string{}
	if chunkID != "" {
		sections = append(sections, "Chunk ID: "+chunkID)
	}
	sections = append(sections, fmt.Sprintf("Wall time: %.4f seconds", result.Duration.Seconds()))
	if result.TimedOut {
		sections = append(sections, "Process timed out")
	} else if result.ProcessID == nil || result.HasExitCode {
		sections = append(sections, fmt.Sprintf("Process exited with code %d", result.ExitCode))
	}
	if result.ProcessID != nil {
		sections = append(sections, fmt.Sprintf("Process running with session ID %d", *result.ProcessID))
	}
	sections = append(sections, fmt.Sprintf("Original token count: %d", utils.ApproxTokenCount(shellOutputText(result))))
	sections = append(sections, "Output:", hookResponse)
	return strings.Join(sections, "\n")
}

func ShellResultHookResponse(result *ShellResult, maxOutputTokens *int) string {
	response := shellResultHookResponse(result, maxOutputTokens)
	return response.Text
}

type shellTruncatedText struct {
	Text               string
	Truncated          bool
	OriginalTokenCount int
	TotalLines         int
}

func shellResultHookResponse(result *ShellResult, maxOutputTokens *int) *shellTruncatedText {
	if result == nil {
		return &shellTruncatedText{}
	}
	output := shellOutputText(result)
	maxTokens := DefaultExecCommandMaxOutputTokens
	if maxOutputTokens != nil {
		maxTokens = *maxOutputTokens
	}
	return truncateShellText(output, maxTokens, result.OmittedBytes)
}

func decodeExecCommandInvocation(invocation *Invocation) (*ExecCommandArgs, error) {
	if invocation == nil {
		return nil, fmt.Errorf("%w: invocation is nil", ErrToolInvalidCall)
	}
	var args ExecCommandArgs
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Cmd) == "" && invocation.ToolName.Key() == DefaultShellCommandToolName {
		var legacy struct {
			Command string `json:"command"`
		}
		if err := invocation.DecodeArguments(&legacy); err != nil {
			return nil, err
		}
		args.Cmd = legacy.Command
	}
	return &args, nil
}

func (e *ShellExecutor) sessionShell() *Shell {
	if e == nil || e.shell == nil {
		return NewDefaultShell()
	}
	return e.shell
}

func (e *ShellExecutor) shellRunner() ShellRunner {
	if e == nil || e.runner == nil {
		return NewLocalShellRunner()
	}
	return e.runner
}

func (e *ShellExecutor) validationOptions() ShellValidationOptions {
	if e == nil {
		return ShellValidationOptions{ApprovalPolicy: sandbox.ApprovalOnRequest}
	}
	opts := e.validation
	if opts.ApprovalPolicy == "" {
		opts.ApprovalPolicy = sandbox.ApprovalOnRequest
	}
	return opts
}

// BashHookName is the hook-facing name of shell-like tools (Rust
// `HookToolName::bash`), which hook matchers and hook stdin both see.
const BashHookName = "Bash"

// BashHookToolName returns the hook identity for shell-like tools, which
// serializes as `Bash` for hook matchers and hook stdin (Rust
// `HookToolName::bash`).
func BashHookToolName() *HookToolName {
	return &HookToolName{Name: BashHookName}
}

// injectSessionIDEnv exposes the shared root-session identity to shell child
// processes as CODEX_SESSION_ID (Rust 97729885d4). The runtime-selected value is
// authoritative over inherited and client-provided values.
func injectSessionIDEnv(env map[string]string, sessionID string) map[string]string {
	if env == nil {
		env = map[string]string{}
	}
	for key := range env {
		if strings.EqualFold(key, "CODEX_SESSION_ID") {
			delete(env, key)
		}
	}
	if strings.TrimSpace(sessionID) != "" {
		env["CODEX_SESSION_ID"] = strings.TrimSpace(sessionID)
	}
	return env
}

func injectCodexVersionEnv(env map[string]string, codexVersion string) map[string]string {
	if env == nil {
		env = map[string]string{}
	}
	for key := range env {
		if strings.EqualFold(key, "CODEX_VERSION") {
			delete(env, key)
		}
	}
	if strings.TrimSpace(codexVersion) != "" {
		env["CODEX_VERSION"] = strings.TrimSpace(codexVersion)
	}
	return env
}

func shellHookInput(args *ExecCommandArgs) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	input := map[string]any{"command": args.Cmd}
	if strings.TrimSpace(args.CWD) != "" {
		input["cwd"] = args.CWD
	}
	if strings.TrimSpace(args.Workdir) != "" {
		input["workdir"] = args.Workdir
	}
	if len(args.Env) > 0 {
		input["env"] = cloneEnv(args.Env)
	}
	if args.TimeoutMS != 0 {
		input["timeout_ms"] = args.TimeoutMS
	}
	return input
}

func shellResultData(result *ShellResult, maxOutputTokens *int, chunkID string) map[string]any {
	if result == nil {
		return map[string]any{}
	}
	maxTokens := DefaultExecCommandMaxOutputTokens
	if maxOutputTokens != nil {
		maxTokens = *maxOutputTokens
	}
	stdout := truncateShellText(result.Stdout, maxTokens, result.OmittedBytes)
	stderr := truncateShellText(result.Stderr, maxTokens, 0)
	hookResponse := shellResultHookResponse(result, maxOutputTokens)
	data := map[string]any{
		"chunk_id":                chunkID,
		"wall_time_seconds":       result.Duration.Seconds(),
		"original_token_count":    utils.ApproxTokenCount(shellOutputText(result)),
		"output":                  hookResponse.Text,
		"stdout":                  result.Stdout,
		"stderr":                  result.Stderr,
		"stdout_truncated":        stdout.Truncated,
		"stderr_truncated":        stderr.Truncated,
		"duration_ms":             result.Duration.Milliseconds(),
		"timed_out":               result.TimedOut,
		"hook_response":           hookResponse.Text,
		"hook_response_truncated": hookResponse.Truncated,
	}
	if result.ProcessID != nil {
		data["process_id"] = *result.ProcessID
		data["session_id"] = *result.ProcessID
	} else {
		data["exit_code"] = result.ExitCode
	}
	if result.EventCallID != "" {
		data["event_call_id"] = result.EventCallID
	}
	if result.HookCommand != "" {
		data["hook_command"] = result.HookCommand
	}
	if result.UnifiedExecEvented {
		data["unified_exec_evented"] = true
		data["source"] = "unifiedExecStartup"
		if result.ProcessID != nil {
			data["status"] = "inProgress"
		} else if result.ExitCode == 0 {
			data["status"] = "completed"
		} else {
			data["status"] = "failed"
		}
	}
	return data
}

var shellChunkIDFallback atomic.Uint32

func generateShellChunkID() string {
	buffer := make([]byte, 3)
	if _, err := rand.Read(buffer); err == nil {
		return hex.EncodeToString(buffer)
	}
	return fmt.Sprintf("%06x", shellChunkIDFallback.Add(1)&0x00ff_ffff)
}

func shellApprovalRequiredMessage(req *ShellRequest) string {
	if req == nil {
		return "Approval required before running command."
	}
	reason := strings.TrimSpace(req.ApprovalReason)
	if reason == "" {
		reason = "command requested sandbox permissions"
	}
	return fmt.Sprintf("Approval required before running command: %s", reason)
}

func shellApprovalRequestData(req *ShellRequest) map[string]any {
	data := map[string]any{
		"approval_required": true,
		"retry_context":     map[string]any{"permissions_preapproved": true},
	}
	if req == nil {
		return data
	}
	data["command"] = cloneStrings(req.Command)
	data["hook_command"] = req.HookCommand
	data["cwd"] = req.CWD
	data["sandbox_permissions"] = req.SandboxPermissions
	data["reason"] = req.ApprovalReason
	data["justification"] = req.Justification
	if len(req.PrefixRule) > 0 {
		data["prefix_rule"] = cloneStrings(req.PrefixRule)
	}
	if req.AdditionalPermissions != nil {
		data["additional_permissions"] = req.AdditionalPermissions
	}
	if req.SandboxProfile != nil {
		data["sandbox_profile"] = req.SandboxProfile
	}
	return data
}

func shellApprovalDeniedData(req *ShellRequest, decision string) map[string]any {
	data := shellApprovalRequestData(req)
	data["approval_required"] = false
	data["approval_decision"] = decision
	return data
}

func invocationPermissionPreapproved(invocation *Invocation) bool {
	if invocation == nil || invocation.Context == nil {
		return false
	}
	if value, ok := invocation.Context["permissions_preapproved"].(bool); ok && value {
		return true
	}
	if value, ok := invocation.Context["approval_preapproved"].(bool); ok && value {
		return true
	}
	retryContext, ok := invocation.Context["retry_context"].(map[string]any)
	if !ok {
		return false
	}
	value, _ := retryContext["permissions_preapproved"].(bool)
	return value
}

func shellOutputText(result *ShellResult) string {
	if result == nil {
		return ""
	}
	if result.Stderr == "" {
		return result.Stdout
	}
	if result.Stdout == "" {
		return result.Stderr
	}
	return strings.TrimRight(result.Stdout, "\r\n") + "\n\nstderr:\n" + result.Stderr
}

func truncateShellText(content string, maxTokens int, omittedBytes int) *shellTruncatedText {
	if content == "" {
		return &shellTruncatedText{}
	}
	policy := utils.TokensPolicy(maxTokens)
	totalLines := shellOutputLineCount(content)
	if len(content) <= (&policy).ByteBudget() {
		return &shellTruncatedText{Text: content, TotalLines: totalLines}
	}
	originalTokenCount := utils.ApproxTokenCount(content)
	if omittedBytes > 0 {
		// Rust's CapturedStream::render keeps the collection omission notice
		// above the middle truncation when truncation removed it.
		truncated := utils.TruncateText(content, policy)
		marker := unifiedExecOmissionMarker(omittedBytes)
		notice := marker + "\n"
		if strings.Contains(truncated, marker) {
			notice = ""
		}
		return &shellTruncatedText{
			Text:               fmt.Sprintf("Warning: truncated output (original token count: %d)\n%s\n%s", originalTokenCount, notice, truncated),
			Truncated:          true,
			OriginalTokenCount: originalTokenCount,
			TotalLines:         totalLines,
		}
	}
	return &shellTruncatedText{
		Text:               utils.FormattedTruncateText(content, policy),
		Truncated:          true,
		OriginalTokenCount: originalTokenCount,
		TotalLines:         totalLines,
	}
}

func shellOutputLineCount(content string) int {
	if content == "" {
		return 0
	}
	return strings.Count(content, "\n") + 1
}

func shellLogPreview(body string) string {
	body = strings.TrimSpace(body)
	if len(body) <= 200 {
		return body
	}
	return body[:200]
}

func updatedHookCommand(updatedInput any) (string, error) {
	value, ok := updatedInput.(map[string]any)
	if !ok {
		return "", RespondToModel("hook returned updatedInput without string field `command`")
	}
	command, ok := value["command"].(string)
	if !ok {
		return "", RespondToModel("hook returned updatedInput without string field `command`")
	}
	return command, nil
}

var _ Executor = (*ShellExecutor)(nil)
var _ PreToolUsePayloadProvider = (*ShellExecutor)(nil)
var _ PostToolUsePayloadProvider = (*ShellExecutor)(nil)
var _ HookEnvironmentSelector = (*ShellExecutor)(nil)
var _ HookInputUpdater = (*ShellExecutor)(nil)
