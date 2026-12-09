package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	osexec "os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"codex_go/envutil"
	"codex_go/mcp"
	"codex_go/runtimeutil"
	"codex_go/telemetry"
	"codex_go/turn"
)

type HookRunner struct {
	ShellProgram string
	ShellArgs    []string
	Notify       func(NotificationMethod, any)
	Now          func() time.Time
	// capturedEnv is the session process environment captured when the hook
	// registry is created; command hooks replay it across configuration
	// reloads instead of inheriting the live environment (Rust #39314).
	capturedEnv []string
	// McpToolHookExecutor executes mcp_tool hooks (Rust #38705). When nil,
	// mcp_tool handlers are skipped like Rust's engine without an executor.
	McpToolHookExecutor McpToolHookExecutor
	// Metrics, when set, receives the completed-hook-run metrics (Rust's
	// emit_hook_completed_metrics).
	Metrics telemetry.TurnMetricSink

	mu            sync.Mutex
	asyncRuntimes map[string]*asyncHookRuntime
}

// HookMcpCall mirrors Rust HookMcpCall: one MCP tool call requested by a
// configured mcp_tool hook handler.
type HookMcpCall struct {
	// SkipDormantReplCleanup lets a bundled REPL cleanup return an empty
	// success when the local stdio server was never started (Rust #61437).
	SkipDormantReplCleanup bool
	// ExpectedAppConnectorID is the exact bundled App identity a built-in hook
	// must reach; the executor enforces the live connector and approval policy
	// (Rust #62112).
	ExpectedAppConnectorID string
	ThreadID               string
	Server                 string
	Tool                   string
	EnvironmentID          string
	Metadata               map[string]any
	Input                  map[string]any
	Timeout                time.Duration
}

// HookMcpOutput mirrors Rust HookMcpOutput: the text interpreted using
// ordinary command-hook output semantics plus the structured content a
// successful PostModelRequest hook can price itself with (Rust #61580).
type HookMcpOutput struct {
	Text              string
	StructuredContent any
	// EncryptedContent carries text blocks the MCP result marked
	// `codex/encryptedContent`; they never join Text (Rust #63474).
	EncryptedContent []string
	// SourceToolNamespace is the callable namespace of the MCP tool that
	// produced EncryptedContent, when the runtime still exposes it (Rust
	// #63474 `source_tool_namespace`).
	SourceToolNamespace string
}

// McpToolHookExecutor mirrors Rust HookMcpExecutor.
type McpToolHookExecutor interface {
	Execute(ctx context.Context, call HookMcpCall) (HookMcpOutput, error)
}

// HookCharge is the synchronous post-hook contribution carried by one
// PostModelRequest run (Rust codex_hooks::HookCharge, #61580). Overflow
// reports a total that exceeded f64 range, which is rejected before
// posting (Rust #62559).
type HookCharge struct {
	Units    float64
	Overflow bool
}

type HookRunRequest struct {
	ThreadID      string
	TurnID        *string
	CWD           string
	EventName     HookEventName
	MatcherInputs []string
	RunIDSuffix   string
	InputJSON     string
	Metadata      map[string]any
	Hooks         []HookMetadata
	// BillableModelRequest marks a PostModelRequest that ended a provider
	// attempt whose bill can be settled (Rust #61580). Successful synchronous
	// MCP handlers may then add `extra_codex_rollout_budget_units`.
	BillableModelRequest bool
}

type HookRunResult struct {
	Runs               []HookRunSummary
	Blocked            bool
	BlockReason        string
	Stopped            bool
	StopReason         string
	UpdatedInput       any
	AdditionalContexts []string
	FeedbackMessage    string
	// ModelRequestHookCharge is the synchronous post-hook contribution of a
	// billable PostModelRequest run (Rust #61580).
	ModelRequestHookCharge HookCharge
	// ModelRequestHookInvalidPrice is set when a successful handler reported a
	// price that cannot be billed. Valid sibling prices are still charged.
	ModelRequestHookInvalidPrice string
	// PermissionRequestDecision is the folded verdict of a PermissionRequest
	// run: any deny wins, otherwise the last allow wins, otherwise nil - Rust
	// resolve_permission_request_decision. Matched handlers that cannot apply
	// control effects never contribute a verdict.
	PermissionRequestDecision *HookPermissionRequestDecision
	// EncryptedContexts is ciphertext a synchronous MCP SessionStart hook
	// returned; it reaches the model as encrypted function_call_output items
	// and is never rendered as text (Rust #63474).
	EncryptedContexts []turn.HookEncryptedContext
}

type hookCommandRunResult struct {
	StartedAt   int64
	CompletedAt int64
	DurationMS  int64
	ExitCode    *int32
	Stdout      string
	Stderr      string
	Error       *string
	// StructuredContent is the MCP handler's structuredContent. Command hooks
	// have none (Rust HandlerRunResult, #61580).
	StructuredContent any
	// EncryptedContexts is the ciphertext a synchronous MCP SessionStart hook
	// returned for the model (Rust #63474).
	EncryptedContexts []turn.HookEncryptedContext
}

func NewHookRunner() *HookRunner {
	return &HookRunner{Now: time.Now, capturedEnv: os.Environ(), asyncRuntimes: map[string]*asyncHookRuntime{}}
}

// SetMetrics installs the sink that receives the completed-hook-run metrics.
func (r *HookRunner) SetMetrics(sink telemetry.TurnMetricSink) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Metrics = sink
}

func (r *HookRunner) Run(ctx context.Context, request *HookRunRequest) (*HookRunResult, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: hook runner is nil", ErrInvalidHook)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if request == nil {
		return nil, fmt.Errorf("%w: hook run request is nil", ErrInvalidHook)
	}
	if strings.TrimSpace(request.ThreadID) == "" {
		return nil, fmt.Errorf("%w: threadId is required", ErrInvalidHook)
	}
	if strings.TrimSpace(request.CWD) == "" {
		return nil, fmt.Errorf("%w: cwd is required", ErrInvalidHook)
	}
	selected := selectHookHandlers(request.Hooks, request.EventName, request.MatcherInputs)
	runs := make([]HookRunSummary, 0, len(selected))
	result := &HookRunResult{}
	// Rust #61580: successful synchronous MCP post-hooks may price the
	// response. Prices become visible together, after the whole group ran, and
	// a failed sibling never erases another handler's contribution.
	var hookUnits runtimeutil.BudgetUnitsSum
	hookUnitsRepresentable := true
	for _, metadata := range selected {
		if metadata.ExecutionMode == HookExecutionAsync && request.EventName != HookEventSessionEnd {
			r.scheduleAsyncHook(ctx, request, metadata)
			continue
		}
		started := runningHookSummary(metadata, r.now())
		started = hookSummaryWithRunIDSuffix(started, request.RunIDSuffix)
		r.notify(NotificationHookStarted, &HookRunStartedNotification{
			ThreadID: request.ThreadID,
			TurnID:   cloneString(request.TurnID),
			Run:      started,
		})

		var runResult *hookCommandRunResult
		if metadata.HandlerType == HookHandlerMCPTool {
			runResult = r.runMcpToolHook(ctx, metadata, request, hookMetadataInputJSON(metadata, request.InputJSON))
		} else {
			runResult = r.runHandlerCommand(ctx, metadata, request)
		}
		status := hookRunStatus(request.EventName, runResult)
		entries := hookOutputEntries(request.EventName, runResult)
		failureReason := ""
		if status == HookRunFailed {
			if reason, ok := hookFailureBlockReason(metadata); ok {
				// Rust #62831: keep the failure diagnostics, mark the run blocked,
				// and apply the event's blocking behavior below.
				status = HookRunBlocked
				entries = append(entries, HookOutputEntry{Kind: HookOutputFeedback, Text: reason})
				failureReason = reason
			}
		}
		completed := completedHookSummary(metadata, runResult, status, entries)
		completed = hookSummaryWithRunIDSuffix(completed, request.RunIDSuffix)
		if request.BillableModelRequest && hookRunSucceeded(runResult) {
			if price, priceErr := modelRequestHookPrice(runResult.StructuredContent); priceErr != "" {
				result.ModelRequestHookInvalidPrice = priceErr
			} else if hookUnitsRepresentable {
				next, added := hookUnits.CheckedAdd(price)
				hookUnitsRepresentable = added
				if added {
					hookUnits = next
				}
			}
		}
		effect := hookRunEffect(request.EventName, runResult)
		if failureReason != "" {
			effect = hookFailureBlockingEffect(request.EventName, effect, failureReason)
		}
		if request.EventName == HookEventPermissionRequest {
			switch {
			case !hookTrustAllowsExecution(&metadata):
				// Rust can_apply_control_effects: an untrusted handler's verdict
				// is never applied, even though its run and output are still
				// reported.
				effect.PermissionRequestAllow = false
				effect.PermissionRequestDeny = nil
			case metadata.EnvironmentID != nil:
				// Environment authority may restrict the controller's policy,
				// never grant it (Rust permission_request.rs #56304).
				effect.PermissionRequestAllow = false
			}
		}
		mergeHookRunEffect(result, effect)
		emitHookRunMetrics(r.Metrics, &completed)
		r.notify(NotificationHookCompleted, &HookRunCompletedNotification{
			ThreadID: request.ThreadID,
			TurnID:   cloneString(request.TurnID),
			Run:      completed,
		})
		runs = append(runs, completed)
	}
	result.Runs = runs
	if request.BillableModelRequest {
		// An unrepresentable sum is rejected before posting, so the receipt
		// carries no lower bound and no invalid-price diagnostic (Rust #62559).
		if hookUnitsRepresentable {
			result.ModelRequestHookCharge = HookCharge{Units: hookUnits.Total()}
		} else {
			result.ModelRequestHookCharge = HookCharge{Overflow: true}
		}
	}
	return result, nil
}

func (r *HookRunner) Preview(request *HookRunRequest) []HookRunSummary {
	if request == nil {
		return nil
	}
	selected := selectHookHandlers(request.Hooks, request.EventName, request.MatcherInputs)
	out := make([]HookRunSummary, 0, len(selected))
	for _, metadata := range selected {
		out = append(out, hookSummaryWithRunIDSuffix(runningHookSummary(metadata, r.now()), request.RunIDSuffix))
	}
	return out
}

// runHandlerCommand executes one selected command handler. Handlers owned by
// an execution environment see that environment's cwd, never the controller's
// transcript paths, and run on the environment's executor when it is remote.
func (r *HookRunner) runHandlerCommand(ctx context.Context, metadata HookMetadata, request *HookRunRequest) *hookCommandRunResult {
	if request == nil {
		return nil
	}
	inputJSON := hookMetadataInputJSON(metadata, request.InputJSON)
	if metadata.environmentExecutor != nil {
		return r.runEnvironmentCommand(ctx, metadata, inputJSON)
	}
	cwd := request.CWD
	if environmentCWD := strings.TrimSpace(metadata.environmentCWD); environmentCWD != "" {
		cwd = environmentNativeCWD(environmentCWD)
	}
	return r.runCommand(ctx, metadata, inputJSON, cwd)
}

func hookMetadataInputJSON(metadata HookMetadata, inputJSON string) string {
	if !metadata.withholdTranscript {
		return inputJSON
	}
	return environmentHookInputJSON(inputJSON, metadata.environmentCWD)
}

// runEnvironmentCommand runs a command hook on its owning execution
// environment through the executor seam installed during discovery.
func (r *HookRunner) runEnvironmentCommand(ctx context.Context, metadata HookMetadata, inputJSON string) *hookCommandRunResult {
	started := r.now()
	startedAt := started.UTC().UnixMilli()
	timeoutSec := metadata.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultDiscoveredHookTimeoutSec
	}
	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	if err := verifyPluginHookTrustAtRun(metadata.pluginTrust, time.Until(deadline), fmt.Sprintf("hook timed out after %ds", timeoutSec)); err != nil {
		completed := r.now()
		return &hookCommandRunResult{
			StartedAt:   startedAt,
			CompletedAt: completed.UTC().UnixMilli(),
			DurationMS:  completed.Sub(started).Milliseconds(),
			Error:       stringPointer(err.Error()),
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	execCtx, cancel := context.WithTimeout(ctx, max(time.Until(deadline), 0))
	defer cancel()
	output, err := metadata.environmentExecutor.Execute(
		execCtx,
		ptrStringValue(metadata.EnvironmentID),
		ptrStringValue(metadata.Command),
		metadata.Env,
		inputJSON,
		max(time.Until(deadline), 0),
	)
	completed := r.now()
	result := &hookCommandRunResult{
		StartedAt:   startedAt,
		CompletedAt: completed.UTC().UnixMilli(),
		DurationMS:  completed.Sub(started).Milliseconds(),
	}
	if err != nil {
		result.Error = stringPointer(err.Error())
		return result
	}
	if output == nil {
		result.Error = stringPointer("environment hook executor returned no output")
		return result
	}
	exitCode := output.ExitCode
	result.ExitCode = &exitCode
	result.Stdout = output.Stdout
	result.Stderr = output.Stderr
	return result
}

func (r *HookRunner) runCommand(ctx context.Context, metadata HookMetadata, inputJSON string, cwd string) *hookCommandRunResult {
	started := r.now()
	startedAt := started.UTC().UnixMilli()
	timeoutSec := metadata.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultDiscoveredHookTimeoutSec
	}
	// Rust command_runner.rs (#54619): a plugin hook's approval is bound to the
	// plugin contents, so fresh contents are verified before the command runs
	// and the scan is charged to the handler's own timeout budget.
	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	if err := verifyPluginHookTrustAtRun(metadata.pluginTrust, time.Until(deadline), fmt.Sprintf("hook timed out after %ds", timeoutSec)); err != nil {
		completed := r.now()
		return &hookCommandRunResult{
			StartedAt:   startedAt,
			CompletedAt: completed.UTC().UnixMilli(),
			DurationMS:  completed.Sub(started).Milliseconds(),
			Error:       stringPointer(err.Error()),
		}
	}

	execCtx, cancel := context.WithTimeout(ctx, max(time.Until(deadline), 0))
	defer cancel()

	cmd := r.commandForHook(execCtx, metadata)
	cmd.Dir = cwd
	cmd.Env = hookCommandEnv(r.hookEnvironment(), metadata.Env)
	// Rust #48483: a hook is a piped helper, so it must not allocate a console
	// window when the app server itself has no console.
	envutil.SuppressConsoleWindow(cmd)
	// Rust c4513cb982: hook child processes must not inherit Codex launch
	// context (OPENAI_FEDERATION_RULE_ID / OPENAI_IDENTITY_TOKEN_FILE).
	envutil.ScrubCommandEnv(cmd)
	cmd.Stdin = strings.NewReader(inputJSON)
	var stdoutBuffer lockedOutputBuffer
	var stderrBuffer lockedOutputBuffer
	cmd.Stdout = &stdoutBuffer
	cmd.Stderr = &stderrBuffer

	tree, err := startHookProcessTree(cmd)
	stdout := ""
	stderr := ""
	if err == nil {
		waitErr := make(chan error, 1)
		go func() { waitErr <- tree.wait() }()
		select {
		case err = <-waitErr:
		case <-execCtx.Done():
			// Rust dd916428cd: terminate the whole process tree on timeout.
			tree.terminate()
			err = <-waitErr
		}
		stdout = stdoutBuffer.String()
		stderr = stderrBuffer.String()
	}
	completed := r.now()
	result := &hookCommandRunResult{
		StartedAt:   startedAt,
		CompletedAt: completed.UTC().UnixMilli(),
		DurationMS:  completed.Sub(started).Milliseconds(),
		Stdout:      stdout,
		Stderr:      stderr,
	}
	if err == nil {
		if tree != nil {
			tree.preserveDescendants()
		}
		code := int32(0)
		result.ExitCode = &code
		return result
	}
	if execCtx.Err() == context.DeadlineExceeded {
		if tree != nil {
			tree.terminate()
		}
		result.Error = stringPointer(fmt.Sprintf("hook timed out after %ds", timeoutSec))
		return result
	}
	if exitErr, ok := err.(*osexec.ExitError); ok {
		if tree != nil {
			tree.preserveDescendants()
		}
		code := int32(exitErr.ExitCode())
		result.ExitCode = &code
		return result
	}
	if tree != nil {
		tree.terminate()
	}
	result.Error = stringPointer(err.Error())
	return result
}

// runMcpToolHook executes an mcp_tool hook (Rust #38705): the argument
// template is expanded against the hook event JSON, then the executor's
// returned text is interpreted with ordinary command-hook output semantics.
func (r *HookRunner) runMcpToolHook(ctx context.Context, metadata HookMetadata, request *HookRunRequest, inputJSON string) *hookCommandRunResult {
	started := r.now()
	startedAt := started.UTC().UnixMilli()
	timeoutSec := metadata.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultDiscoveredHookTimeoutSec
	}
	result := &hookCommandRunResult{
		StartedAt: startedAt,
	}
	if r == nil || r.McpToolHookExecutor == nil {
		result.Error = stringPointer("MCP invocation is not available yet")
		return result
	}
	// Rust mcp_runner.rs (#54619): verify the plugin contents first and charge
	// the scan to the handler's timeout budget.
	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	if err := verifyPluginHookTrustAtRun(metadata.pluginTrust, time.Until(deadline), "hook trust verification timed out"); err != nil {
		result.CompletedAt = r.now().UTC().UnixMilli()
		result.DurationMS = result.CompletedAt - startedAt
		result.Error = stringPointer(err.Error())
		return result
	}
	var hookEvent any
	if strings.TrimSpace(inputJSON) != "" {
		if err := json.Unmarshal([]byte(inputJSON), &hookEvent); err != nil {
			result.Error = stringPointer("failed to parse hook event input")
			return result
		}
	}
	input, err := expandMcpArgumentTemplate(metadata.Input, hookEvent)
	if err != nil {
		result.Error = stringPointer(err.Error())
		return result
	}
	remaining := time.Duration(timeoutSec) * time.Second
	if metadata.pluginTrust != nil {
		remaining = max(time.Until(deadline), 0)
	}
	execCtx, cancel := context.WithTimeout(ctx, remaining)
	output, err := r.McpToolHookExecutor.Execute(execCtx, HookMcpCall{
		SkipDormantReplCleanup: metadata.Builtin &&
			mcp.IsNodeReplBackedServer(ptrStringValue(metadata.Server)) &&
			ptrStringValue(metadata.Tool) == "turn_ended",
		ExpectedAppConnectorID: metadata.expectedAppConnectorID,
		ThreadID:               strings.TrimSpace(request.ThreadID),
		Server:                 ptrStringValue(metadata.Server),
		Tool:                   ptrStringValue(metadata.Tool),
		EnvironmentID:          strings.TrimSpace(ptrStringValue(metadata.EnvironmentID)),
		Metadata:               cloneAnyMap(request.Metadata),
		Input:                  input,
		Timeout:                remaining,
	})
	cancel()
	completed := r.now()
	result.CompletedAt = completed.UTC().UnixMilli()
	result.DurationMS = completed.Sub(started).Milliseconds()
	if err != nil {
		result.Error = stringPointer(err.Error())
		return result
	}
	code := int32(0)
	result.ExitCode = &code
	result.Stdout = output.Text
	result.StructuredContent = output.StructuredContent
	if len(output.EncryptedContent) > 0 {
		contexts, err := hookEncryptedSessionStartContexts(request.EventName, metadata, output)
		if err != nil {
			result.Error = stringPointer(err.Error())
			return result
		}
		result.EncryptedContexts = contexts
	}
	return result
}

// maxHookEncryptedContextBytes mirrors Rust's MAX_ENCRYPTED_CONTEXT_BYTES: the
// runner can only bound the ciphertext, so one SessionStart run may carry at
// most 40,000 serialized bytes of encrypted tool output (Rust #63474).
const maxHookEncryptedContextBytes = 40_000

// hookEncryptedSessionStartContexts validates the encrypted blocks an MCP hook
// returned and attributes them to the hook's tool. Only synchronous SessionStart
// hooks may carry them; an empty block or one that pushes the serialized size
// past the cap fails the handler (Rust #63474).
func hookEncryptedSessionStartContexts(event HookEventName, metadata HookMetadata, output HookMcpOutput) ([]turn.HookEncryptedContext, error) {
	if event != HookEventSessionStart {
		return nil, nil
	}
	// Metadata built outside discovery defaults to the synchronous mode, the
	// same way hookFailureBlockReason reads it.
	if metadata.ExecutionMode != "" && metadata.ExecutionMode != HookExecutionSync {
		return nil, fmt.Errorf("encrypted SessionStart context requires a synchronous MCP hook")
	}
	tool := strings.TrimSpace(ptrStringValue(metadata.Tool))
	namespace := strings.TrimSpace(output.SourceToolNamespace)
	contexts := make([]turn.HookEncryptedContext, 0, len(output.EncryptedContent))
	total := 0
	for _, content := range output.EncryptedContent {
		if content == "" || len(content) > maxHookEncryptedContextBytes {
			return nil, fmt.Errorf("invalid encrypted SessionStart context size")
		}
		total += len(content) + len(`{"type":"encrypted_content","encrypted_content":""}`)
		if total > maxHookEncryptedContextBytes {
			return nil, fmt.Errorf("encrypted SessionStart context exceeds 40,000 bytes")
		}
		contexts = append(contexts, turn.HookEncryptedContext{Name: tool, Namespace: namespace, Content: content})
	}
	return contexts, nil
}

// hookRunSucceeded mirrors Rust's parse_completed status check: a handler is
// billable only when it reported no error and exited zero.
func hookRunSucceeded(result *hookCommandRunResult) bool {
	return result != nil && result.Error == nil && result.ExitCode != nil && *result.ExitCode == 0
}

// modelRequestHookPrice parses Rust #61580's
// `structuredContent.extra_codex_rollout_budget_units`. The price is omitted
// for null/absent structured content and must be finite and nonnegative.
func modelRequestHookPrice(structuredContent any) (float64, string) {
	if structuredContent == nil {
		return 0, ""
	}
	object, ok := structuredContent.(map[string]any)
	if !ok {
		return 0, "post-hook structuredContent must be an object or null"
	}
	raw, present := object["extra_codex_rollout_budget_units"]
	if !present || raw == nil {
		return 0, ""
	}
	units, ok := numericHookPrice(raw)
	if !ok {
		return 0, "invalid post-hook structuredContent.extra_codex_rollout_budget_units"
	}
	if math.IsNaN(units) || math.IsInf(units, 0) || units < 0 {
		return 0, "hook extra_codex_rollout_budget_units must be finite and nonnegative"
	}
	return units, ""
}

// numericHookPrice accepts the JSON decoder's float64 plus the integer and
// json.Number forms a typed hook output can carry.
func numericHookPrice(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func isFiniteNumber(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// expandMcpArgumentTemplate recursively substitutes ${field.nested}
// placeholders using values from a hook event (Rust mcp_runner.rs). A complete
// placeholder preserves its JSON type; a placeholder embedded in surrounding
// text is rendered as a string. Missing fields fail the hook.
func expandMcpArgumentTemplate(template map[string]any, hookEvent any) (map[string]any, error) {
	if len(template) == 0 {
		return map[string]any{}, nil
	}
	out := make(map[string]any, len(template))
	for key, value := range template {
		resolved, err := resolveMcpTemplateValue(value, hookEvent)
		if err != nil {
			return nil, err
		}
		out[key] = resolved
	}
	return out, nil
}

func resolveMcpTemplateValue(value any, hookEvent any) (any, error) {
	switch typed := value.(type) {
	case map[string]any:
		return expandMcpArgumentTemplate(typed, hookEvent)
	case []any:
		out := make([]any, len(typed))
		for i := range typed {
			resolved, err := resolveMcpTemplateValue(typed[i], hookEvent)
			if err != nil {
				return nil, err
			}
			out[i] = resolved
		}
		return out, nil
	case string:
		return resolveMcpTemplateString(typed, hookEvent)
	default:
		return value, nil
	}
}

var mcpArgumentPlaceholderPattern = regexp.MustCompile(`\$\{([^{}]+)\}`)

func resolveMcpTemplateString(text string, hookEvent any) (any, error) {
	captures := mcpArgumentPlaceholderPattern.FindAllStringSubmatchIndex(text, -1)
	if len(captures) == 0 {
		return text, nil
	}
	if len(captures) == 1 && captures[0][0] == 0 && captures[0][1] == len(text) {
		path := text[2 : len(text)-1]
		return resolveMcpTemplatePath(hookEvent, path)
	}
	var resolved strings.Builder
	previousEnd := 0
	for _, capture := range captures {
		resolved.WriteString(text[previousEnd:capture[0]])
		path := text[capture[2]:capture[3]]
		value, err := resolveMcpTemplatePath(hookEvent, path)
		if err != nil {
			return nil, err
		}
		switch typed := value.(type) {
		case string:
			resolved.WriteString(typed)
		case nil:
			resolved.WriteString("null")
		case bool:
			resolved.WriteString(strconv.FormatBool(typed))
		case float64:
			resolved.WriteString(strconv.FormatFloat(typed, 'f', -1, 64))
		case json.Number:
			resolved.WriteString(typed.String())
		default:
			data, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			resolved.Write(data)
		}
		previousEnd = capture[1]
	}
	resolved.WriteString(text[previousEnd:])
	return resolved.String(), nil
}

func resolveMcpTemplatePath(hookEvent any, path string) (any, error) {
	var current any = hookEvent
	for _, part := range strings.Split(path, ".") {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("missing field %s in hook event", path)
		}
		next, ok := object[part]
		if !ok {
			return nil, fmt.Errorf("missing field %s in hook event", path)
		}
		current = next
	}
	return current, nil
}

func hookCommandEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	env := make([]string, 0, len(base)+len(overrides))
	seen := map[string]bool{}
	for _, item := range base {
		key, _, ok := strings.Cut(item, "=")
		if ok {
			seen[key] = true
		}
		env = append(env, item)
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		if strings.TrimSpace(key) != "" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := overrides[key]
		if seen[key] {
			for i := range env {
				if strings.HasPrefix(env[i], key+"=") {
					env[i] = key + "=" + value
					break
				}
			}
			continue
		}
		env = append(env, key+"="+value)
	}
	return env
}

func (r *HookRunner) commandForHook(ctx context.Context, metadata HookMetadata) *osexec.Cmd {
	command := ptrStringValue(metadata.Command)
	if strings.TrimSpace(r.ShellProgram) == "" {
		env := r.hookEnvironment()
		if runtime.GOOS == "windows" {
			program := capturedEnvValue(env, "COMSPEC")
			if strings.TrimSpace(program) == "" {
				program = "cmd.exe"
			}
			return osexec.CommandContext(ctx, program, "/C", command)
		}
		program := capturedEnvValue(env, "SHELL")
		if strings.TrimSpace(program) == "" {
			program = "/bin/sh"
		}
		return osexec.CommandContext(ctx, program, "-lc", command)
	}
	args := append([]string(nil), r.ShellArgs...)
	if runtime.GOOS == "windows" && len(args) > 0 && strings.EqualFold(args[len(args)-1], "-Command") &&
		!powershellHookScriptHasNamedBlock(command) {
		// PowerShell -Command collapses native exit code 2 to 1. Check $?
		// first so a successful hook stays successful, then preserve the
		// native status (Rust #64013).
		command += "\nif ($?) { exit 0 }\nif ($LASTEXITCODE) { exit $LASTEXITCODE }\nexit 1"
	}
	args = append(args, command)
	return osexec.CommandContext(ctx, r.ShellProgram, args...)
}

// powershellHookScriptHasNamedBlock reports whether a -Command script starts
// with a PowerShell named block (possibly after param/using declarations).
// PowerShell forbids appending top-level statements after those blocks.
func powershellHookScriptHasNamedBlock(script string) bool {
	script = strings.TrimSpace(script)
	for {
		switch {
		case strings.HasPrefix(script, "#"):
			_, rest, ok := strings.Cut(script, "\n")
			if !ok {
				return false
			}
			script = strings.TrimSpace(rest)
		case strings.HasPrefix(script, "<#"):
			_, rest, ok := strings.Cut(script, "#>")
			if !ok {
				return false
			}
			script = strings.TrimSpace(rest)
		default:
			goto commentsDone
		}
	}
commentsDone:
	if !strings.Contains(script, "{") {
		return false
	}
	words := strings.FieldsFunc(script, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == '{' || r == '(' || r == ')' || r == ';' || r == '<' || r == '>'
	})
	if len(words) == 0 {
		return false
	}
	namedBlock := func(word string) bool {
		switch strings.ToLower(word) {
		case "begin", "process", "end", "clean", "dynamicparam":
			return true
		default:
			return false
		}
	}
	if namedBlock(words[0]) {
		return true
	}
	declaration := strings.EqualFold(words[0], "param") || strings.EqualFold(words[0], "using") || strings.HasPrefix(script, "[")
	if !declaration {
		return false
	}
	for _, word := range words[1:] {
		if namedBlock(word) {
			return true
		}
	}
	return false
}

// hookEnvironment returns the captured session environment, falling back to
// the live process environment for direct-constructed runners.
func (r *HookRunner) hookEnvironment() []string {
	if r != nil && r.capturedEnv != nil {
		return r.capturedEnv
	}
	return os.Environ()
}

func capturedEnvValue(env []string, key string) string {
	prefix := key + "="
	for _, pair := range env {
		if strings.HasPrefix(pair, prefix) {
			return strings.TrimPrefix(pair, prefix)
		}
	}
	return ""
}

func (r *HookRunner) notify(method NotificationMethod, params any) {
	if r != nil && r.Notify != nil {
		r.Notify(method, params)
	}
}

func (r *HookRunner) now() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func selectHookHandlers(hooks []HookMetadata, event HookEventName, matcherInputs []string) []HookMetadata {
	out := make([]HookMetadata, 0, len(hooks))
	for _, metadata := range hooks {
		if !hookMetadataSelectable(metadata, event, matcherInputs) {
			continue
		}
		out = append(out, cloneMetadata(metadata))
	}
	sortHooks(out)
	return out
}

// hookMetadataSelectable reports whether one configured handler would run for
// the event and matcher inputs. Selection rules stay in one place so a preview
// query and a real dispatch cannot disagree.
func hookMetadataSelectable(metadata HookMetadata, event HookEventName, matcherInputs []string) bool {
	if metadata.EventName != event || !metadata.Enabled {
		return false
	}
	switch metadata.HandlerType {
	case HookHandlerCommand:
		if metadata.Command == nil || strings.TrimSpace(*metadata.Command) == "" {
			return false
		}
	case HookHandlerMCPTool:
		if event == HookEventSessionEnd {
			return false
		}
		if strings.TrimSpace(ptrStringValue(metadata.Server)) == "" || strings.TrimSpace(ptrStringValue(metadata.Tool)) == "" {
			return false
		}
	default:
		return false
	}
	if !hookTrustAllowsExecution(&metadata) {
		return false
	}
	return hookMatches(event, metadata.Matcher, metadata.compiledMatcher, matcherInputs)
}

// HasPostToolUseMatch reports whether any enabled PostToolUse hook matches the
// call, stopping at the first match so an unmatched call never builds a hook
// payload (Rust #65714 `has_post_tool_use_match`).
func HasPostToolUseMatch(hooks []HookMetadata, toolName string, matcherAliases []string) bool {
	inputs := toolMatcherInputs(toolName, matcherAliases)
	for _, metadata := range hooks {
		if hookMetadataSelectable(metadata, HookEventPostToolUse, inputs) {
			return true
		}
	}
	return false
}

// HasBlockingPreToolUseMatch reports whether any enabled PreToolUse hook that
// matches one of these hook names can still block or rewrite the call (Rust
// #66517 `Hooks::has_blocking_pre_tool_use`). Only synchronous handlers can
// apply control effects; an asynchronous handler runs detached from the call,
// so it cannot deny or rewrite it. An unset execution mode means the
// synchronous default, matching the rest of the hook runner.
func HasBlockingPreToolUseMatch(hooks []HookMetadata, toolNames []string) bool {
	if len(toolNames) == 0 {
		return false
	}
	inputs := toolMatcherInputs(toolNames[0], toolNames[1:])
	for _, metadata := range hooks {
		if metadata.ExecutionMode != "" && metadata.ExecutionMode != HookExecutionSync {
			continue
		}
		if hookMetadataSelectable(metadata, HookEventPreToolUse, inputs) {
			return true
		}
	}
	return false
}

// verifyPluginHookTrustAtRun mirrors Rust plugin_trust.rs::verify as called by
// command_runner.rs / mcp_runner.rs (#54619): the bundle is re-fingerprinted at
// execution time, a changed bundle raises "plugin contents changed; hook
// approval required", and the scan is bounded by the handler's remaining
// timeout budget so it cannot exceed the hook deadline.
func verifyPluginHookTrustAtRun(trust *pluginHookTrust, remaining time.Duration, timeoutMessage string) error {
	if trust == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- trust.verify()
	}()
	if remaining <= 0 {
		return errors.New(timeoutMessage)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New(timeoutMessage)
	}
}

func hookTrustAllowsExecution(metadata *HookMetadata) bool {
	if metadata == nil {
		return false
	}
	return metadata.BypassTrust || metadata.IsManaged || metadata.TrustStatus == HookTrustManaged || metadata.TrustStatus == HookTrustTrusted
}

// sessionEndHookMatcherInput mirrors Rust's SESSION_END_REASON
// (hooks/src/events/session_end.rs): SessionEnd is dispatched with the fixed reason
// "other" as the matcher input, both for the run path (#33895) and for previews.
const sessionEndHookMatcherInput = "other"

func hookMatches(event HookEventName, matcher *string, compiled *regexp.Regexp, matcherInputs []string) bool {
	switch event {
	case HookEventPreToolUse, HookEventPermissionRequest, HookEventPostToolUse, HookEventPreCompact, HookEventPostCompact, HookEventSessionStart, HookEventSessionEnd, HookEventSubagentStart, HookEventSubagentStop:
		if len(matcherInputs) == 0 && event == HookEventSessionEnd {
			// Rust dispatches SessionEnd against SESSION_END_REASON even when the
			// caller carries no matcher inputs of its own.
			matcherInputs = []string{sessionEndHookMatcherInput}
		}
		if len(matcherInputs) == 0 {
			return matchesHookMatcher(matcher, compiled, nil)
		}
		for _, input := range matcherInputs {
			input := strings.TrimSpace(input)
			if input == "" {
				continue
			}
			if matchesHookMatcher(matcher, compiled, &input) {
				return true
			}
		}
		return false
	case HookEventUserPromptSubmit, HookEventStop, HookEventInterrupt, HookEventPreModelRequest, HookEventPostModelRequest:
		return true
	default:
		return false
	}
}

func matchesHookMatcher(matcher *string, compiled *regexp.Regexp, input *string) bool {
	if matcher == nil {
		return true
	}
	value := strings.TrimSpace(*matcher)
	if value == "" || value == "*" {
		return true
	}
	if isExactHookMatcher(value) {
		if input == nil {
			return false
		}
		for _, candidate := range strings.Split(value, "|") {
			if candidate == *input {
				return true
			}
		}
		return false
	}
	if input == nil {
		return false
	}
	// Rust #49379: reuse the matcher compiled during discovery. Handlers built
	// outside discovery (or with an uncompilable pattern) fall back to an
	// on-demand compile.
	if compiled != nil {
		return compiled.MatchString(*input)
	}
	regex, err := regexp.Compile(value)
	if err != nil {
		return false
	}
	return regex.MatchString(*input)
}

// compiledHookMatcher precompiles a regex matcher during discovery (Rust
// #49379). Match-all and exact-name matchers need no regex, so they return nil.
func compiledHookMatcher(matcher *string) *regexp.Regexp {
	if matcher == nil {
		return nil
	}
	value := strings.TrimSpace(*matcher)
	if value == "" || value == "*" || isExactHookMatcher(value) {
		return nil
	}
	regex, err := regexp.Compile(value)
	if err != nil {
		return nil
	}
	return regex
}

func validateHookMatcherPattern(matcher string) error {
	matcher = strings.TrimSpace(matcher)
	if matcher == "" || matcher == "*" || isExactHookMatcher(matcher) {
		return nil
	}
	_, err := regexp.Compile(matcher)
	return err
}

func isExactHookMatcher(value string) bool {
	for _, ch := range value {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '|' {
			continue
		}
		return false
	}
	return true
}

func runningHookSummary(metadata HookMetadata, now time.Time) HookRunSummary {
	return HookRunSummary{
		ID:            hookRunID(metadata),
		EventName:     metadata.EventName,
		HandlerType:   metadata.HandlerType,
		ExecutionMode: HookExecutionSync,
		Scope:         hookScopeForEvent(metadata.EventName),
		SourcePath:    metadata.SourcePath,
		Source:        metadata.Source,
		DisplayOrder:  metadata.DisplayOrder,
		Status:        HookRunRunning,
		StatusMessage: cloneString(metadata.StatusMessage),
		StartedAt:     now.UTC().UnixMilli(),
		Entries:       []HookOutputEntry{},
	}
}

func completedHookSummary(metadata HookMetadata, runResult *hookCommandRunResult, status HookRunStatus, entries []HookOutputEntry) HookRunSummary {
	completedAt := runResult.CompletedAt
	durationMS := runResult.DurationMS
	return HookRunSummary{
		ID:            hookRunID(metadata),
		EventName:     metadata.EventName,
		HandlerType:   metadata.HandlerType,
		ExecutionMode: HookExecutionSync,
		Scope:         hookScopeForEvent(metadata.EventName),
		SourcePath:    metadata.SourcePath,
		Source:        metadata.Source,
		DisplayOrder:  metadata.DisplayOrder,
		Status:        status,
		StatusMessage: cloneString(metadata.StatusMessage),
		StartedAt:     runResult.StartedAt,
		CompletedAt:   &completedAt,
		DurationMS:    &durationMS,
		Entries:       entries,
	}
}

func hookSummaryWithRunIDSuffix(summary HookRunSummary, suffix string) HookRunSummary {
	if suffix == "" {
		return summary
	}
	summary.ID = summary.ID + ":" + suffix
	return summary
}

func hookRunID(metadata HookMetadata) string {
	return fmt.Sprintf("%s:%d:%s", hookEventRunLabel(metadata.EventName), metadata.DisplayOrder, metadata.SourcePath)
}

func hookEventRunLabel(event HookEventName) string {
	return strings.ReplaceAll(hookEventKeyLabel(event), "_", "-")
}

func hookScopeForEvent(event HookEventName) HookScope {
	switch event {
	case HookEventSessionStart, HookEventSubagentStart:
		return HookScopeThread
	default:
		return HookScopeTurn
	}
}

func hookRunStatus(event HookEventName, runResult *hookCommandRunResult) HookRunStatus {
	if runResult == nil {
		return HookRunFailed
	}
	if runResult.Error != nil {
		return HookRunFailed
	}
	if status, ok := hookExitStatus(event, runResult); ok {
		return status
	}
	if status, ok := parsedHookRunStatus(event, runResult.Stdout); ok {
		return status
	}
	if runResult.ExitCode != nil && *runResult.ExitCode != 0 {
		return HookRunFailed
	}
	return HookRunCompleted
}

func hookExitStatus(event HookEventName, runResult *hookCommandRunResult) (HookRunStatus, bool) {
	if runResult == nil || runResult.ExitCode == nil || *runResult.ExitCode == 0 {
		return "", false
	}
	if *runResult.ExitCode == 2 && hookExitCodeTwoBlocks(event) && strings.TrimSpace(runResult.Stderr) != "" {
		return HookRunBlocked, true
	}
	return HookRunFailed, true
}

func hookExitCodeTwoBlocks(event HookEventName) bool {
	switch event {
	case HookEventPreToolUse, HookEventPermissionRequest, HookEventPostToolUse, HookEventUserPromptSubmit, HookEventStop, HookEventSubagentStop:
		return true
	default:
		return false
	}
}

func parsedHookRunStatus(event HookEventName, stdout string) (HookRunStatus, bool) {
	if strings.TrimSpace(stdout) == "" {
		return "", false
	}
	if !HookOutputLooksLikeJSON(stdout) {
		if event == HookEventStop || event == HookEventSubagentStop {
			return HookRunFailed, true
		}
		return HookRunCompleted, true
	}
	switch event {
	case HookEventSessionStart:
		output := ParseHookSessionStartOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.Universal != nil && !output.Universal.ContinueProcessing {
			return HookRunStopped, true
		}
	case HookEventSubagentStart:
		output := ParseHookSubagentStartOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
	case HookEventPreToolUse:
		output := ParseHookPreToolUseOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.InvalidReason != nil {
			return HookRunFailed, true
		}
		if output.BlockReason != nil {
			return HookRunBlocked, true
		}
	case HookEventPermissionRequest:
		output := ParseHookPermissionRequestOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.InvalidReason != nil {
			return HookRunFailed, true
		}
		if output.Decision != nil && output.Decision.Kind == HookPermissionRequestDeny {
			return HookRunBlocked, true
		}
	case HookEventPostToolUse:
		output := ParseHookPostToolUseOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.Universal != nil && !output.Universal.ContinueProcessing {
			return HookRunStopped, true
		}
		if output.InvalidReason != nil || output.InvalidBlockReason != nil {
			return HookRunFailed, true
		}
		if output.ShouldBlock {
			return HookRunBlocked, true
		}
	case HookEventPreCompact:
		output := ParseHookPreCompactOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.Universal != nil && !output.Universal.ContinueProcessing {
			return HookRunStopped, true
		}
		if output.InvalidReason != nil {
			return HookRunFailed, true
		}
	case HookEventPostCompact:
		output := ParseHookPostCompactOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.Universal != nil && !output.Universal.ContinueProcessing {
			return HookRunStopped, true
		}
		if output.InvalidReason != nil {
			return HookRunFailed, true
		}
	case HookEventUserPromptSubmit:
		output := ParseHookUserPromptSubmitOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.Universal != nil && !output.Universal.ContinueProcessing {
			return HookRunStopped, true
		}
		if output.InvalidBlockReason != nil {
			return HookRunFailed, true
		}
		if output.ShouldBlock {
			return HookRunBlocked, true
		}
	case HookEventStop:
		output := ParseHookStopOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.Universal != nil && !output.Universal.ContinueProcessing {
			return HookRunStopped, true
		}
		if output.InvalidBlockReason != nil {
			return HookRunFailed, true
		}
		if output.ShouldBlock {
			return HookRunBlocked, true
		}
	case HookEventSubagentStop:
		output := ParseHookSubagentStopOutput(stdout)
		if output == nil {
			return HookRunFailed, true
		}
		if output.Universal != nil && !output.Universal.ContinueProcessing {
			return HookRunStopped, true
		}
		if output.InvalidBlockReason != nil {
			return HookRunFailed, true
		}
		if output.ShouldBlock {
			return HookRunBlocked, true
		}
	default:
		return "", false
	}
	return HookRunCompleted, true
}

func hookOutputEntries(event HookEventName, runResult *hookCommandRunResult) []HookOutputEntry {
	if runResult == nil {
		return []HookOutputEntry{{Kind: HookOutputError, Text: "hook execution failed"}}
	}
	entries := []HookOutputEntry{}
	if runResult.Error != nil && strings.TrimSpace(*runResult.Error) != "" {
		entries = append(entries, HookOutputEntry{Kind: HookOutputError, Text: strings.TrimSpace(*runResult.Error)})
	}
	if runResult.ExitCode != nil && *runResult.ExitCode != 0 {
		if *runResult.ExitCode == 2 && hookExitCodeTwoBlocks(event) {
			if text := strings.TrimSpace(runResult.Stderr); text != "" {
				entries = append(entries, HookOutputEntry{Kind: HookOutputFeedback, Text: text})
			} else {
				entries = append(entries, HookOutputEntry{Kind: HookOutputError, Text: hookExitCodeTwoMissingReason(event)})
			}
			return entries
		}
		entries = append(entries, HookOutputEntry{Kind: HookOutputError, Text: fmt.Sprintf("hook exited with code %d", *runResult.ExitCode)})
	}
	if text := strings.TrimSpace(runResult.Stderr); text != "" {
		entries = append(entries, HookOutputEntry{Kind: HookOutputError, Text: text})
	}
	entries = append(entries, parsedHookOutputEntries(event, runResult.Stdout)...)
	return entries
}

type hookRunEffectResult struct {
	Blocked            bool
	BlockReason        string
	Stopped            bool
	StopReason         string
	UpdatedInput       any
	AdditionalContexts []string
	FeedbackMessages   []string
	// PermissionRequestAllow records an explicit allow verdict so the fold can
	// keep the last allow when no handler denies.
	PermissionRequestAllow bool
	// PermissionRequestDeny records a deny verdict with its message.
	PermissionRequestDeny *HookPermissionRequestDecision
	// EncryptedContexts carries the encrypted SessionStart context of one run.
	EncryptedContexts []turn.HookEncryptedContext
}

func hookRunEffect(event HookEventName, runResult *hookCommandRunResult) *hookRunEffectResult {
	if runResult == nil {
		return nil
	}
	effect := &hookRunEffectResult{}
	if runResult.ExitCode != nil && *runResult.ExitCode == 2 && hookExitCodeTwoBlocks(event) {
		if text := strings.TrimSpace(runResult.Stderr); text != "" {
			effect.Blocked = true
			effect.BlockReason = text
			effect.FeedbackMessages = append(effect.FeedbackMessages, text)
			if event == HookEventPermissionRequest {
				// Rust: exit code 2 with a denial reason on stderr is a deny
				// verdict (an empty stderr is a failure with no verdict).
				message := text
				effect.PermissionRequestDeny = &HookPermissionRequestDecision{
					Kind:    HookPermissionRequestDeny,
					Message: &message,
				}
			}
		}
		return effect
	}
	effect.EncryptedContexts = append(effect.EncryptedContexts, runResult.EncryptedContexts...)
	if strings.TrimSpace(runResult.Stdout) == "" {
		return effect
	}
	if !HookOutputLooksLikeJSON(runResult.Stdout) {
		if event == HookEventSessionStart || event == HookEventSubagentStart || event == HookEventUserPromptSubmit {
			effect.AdditionalContexts = append(effect.AdditionalContexts, strings.TrimSpace(runResult.Stdout))
		}
		return effect
	}
	switch event {
	case HookEventSessionStart:
		output := ParseHookSessionStartOutput(runResult.Stdout)
		if output == nil {
			return effect
		}
		applyContextInjectingEffect(effect, output.Universal, output.AdditionalContext, nil, true)
	case HookEventSubagentStart:
		output := ParseHookSubagentStartOutput(runResult.Stdout)
		if output == nil {
			return effect
		}
		applyContextInjectingEffect(effect, output.Universal, output.AdditionalContext, nil, false)
	case HookEventPreToolUse:
		output := ParseHookPreToolUseOutput(runResult.Stdout)
		if output == nil || output.InvalidReason != nil {
			return effect
		}
		if output.AdditionalContext != nil && strings.TrimSpace(*output.AdditionalContext) != "" {
			effect.AdditionalContexts = append(effect.AdditionalContexts, strings.TrimSpace(*output.AdditionalContext))
		}
		if output.BlockReason != nil && strings.TrimSpace(*output.BlockReason) != "" {
			effect.Blocked = true
			effect.BlockReason = strings.TrimSpace(*output.BlockReason)
			effect.FeedbackMessages = append(effect.FeedbackMessages, effect.BlockReason)
		}
		effect.UpdatedInput = output.UpdatedInput
	case HookEventPermissionRequest:
		output := ParseHookPermissionRequestOutput(runResult.Stdout)
		if output == nil || output.InvalidReason != nil {
			return effect
		}
		if output.Decision != nil {
			switch output.Decision.Kind {
			case HookPermissionRequestAllow:
				effect.PermissionRequestAllow = true
			case HookPermissionRequestDeny:
				message := ""
				if output.Decision.Message != nil {
					message = strings.TrimSpace(*output.Decision.Message)
				}
				deny := &HookPermissionRequestDecision{Kind: HookPermissionRequestDeny}
				if message != "" {
					deny.Message = &message
					effect.Blocked = true
					effect.BlockReason = message
					effect.FeedbackMessages = append(effect.FeedbackMessages, message)
				}
				effect.PermissionRequestDeny = deny
			}
		}
	case HookEventPostToolUse:
		output := ParseHookPostToolUseOutput(runResult.Stdout)
		if output == nil || output.InvalidReason != nil || output.InvalidBlockReason != nil {
			return effect
		}
		applyContextInjectingEffect(effect, output.Universal, output.AdditionalContext, output.Reason, true)
		if output.ShouldBlock {
			effect.Blocked = true
			effect.BlockReason = trimmedHookString(output.Reason)
		}
	case HookEventPreCompact:
		output := ParseHookPreCompactOutput(runResult.Stdout)
		if output == nil || output.InvalidReason != nil {
			return effect
		}
		applyContextInjectingEffect(effect, output.Universal, output.AdditionalContext, nil, true)
	case HookEventPostCompact:
		output := ParseHookPostCompactOutput(runResult.Stdout)
		if output == nil || output.InvalidReason != nil {
			return effect
		}
		applyContextInjectingEffect(effect, output.Universal, output.AdditionalContext, nil, true)
	case HookEventUserPromptSubmit:
		output := ParseHookUserPromptSubmitOutput(runResult.Stdout)
		if output == nil || output.InvalidBlockReason != nil {
			return effect
		}
		applyContextInjectingEffect(effect, output.Universal, output.AdditionalContext, output.Reason, true)
		if output.ShouldBlock {
			effect.Blocked = true
			effect.BlockReason = trimmedHookString(output.Reason)
		}
	case HookEventStop:
		output := ParseHookStopOutput(runResult.Stdout)
		if output == nil || output.InvalidBlockReason != nil {
			return effect
		}
		applyContextInjectingEffect(effect, output.Universal, nil, output.Reason, true)
		if output.ShouldBlock {
			effect.Blocked = true
			effect.BlockReason = trimmedHookString(output.Reason)
		}
	case HookEventSubagentStop:
		output := ParseHookSubagentStopOutput(runResult.Stdout)
		if output == nil || output.InvalidBlockReason != nil {
			return effect
		}
		applyContextInjectingEffect(effect, output.Universal, nil, output.Reason, true)
		if output.ShouldBlock {
			effect.Blocked = true
			effect.BlockReason = trimmedHookString(output.Reason)
		}
	}
	return effect
}

func applyContextInjectingEffect(effect *hookRunEffectResult, universal *HookUniversalOutput, context *string, feedback *string, honorStop bool) {
	if effect == nil {
		return
	}
	if context != nil && strings.TrimSpace(*context) != "" {
		effect.AdditionalContexts = append(effect.AdditionalContexts, strings.TrimSpace(*context))
	}
	if honorStop && universal != nil && !universal.ContinueProcessing {
		effect.Stopped = true
		effect.StopReason = trimmedHookString(universal.StopReason)
		message := trimmedHookString(feedback)
		if message == "" {
			message = effect.StopReason
		}
		if message != "" {
			effect.FeedbackMessages = append(effect.FeedbackMessages, message)
		}
	} else if feedback != nil && strings.TrimSpace(*feedback) != "" {
		effect.FeedbackMessages = append(effect.FeedbackMessages, strings.TrimSpace(*feedback))
	}
}

// hookFailureBlockingEffect applies the event's blocking behavior when a
// required synchronous hook failed (Rust #62831): PreToolUse prevents the tool
// from running, PostToolUse withholds the result, Stop blocks completion,
// prompt and session-start events stop the turn, and PermissionRequest denies.
func hookFailureBlockingEffect(event HookEventName, effect *hookRunEffectResult, reason string) *hookRunEffectResult {
	if effect == nil {
		effect = &hookRunEffectResult{}
	}
	switch event {
	case HookEventPreToolUse, HookEventPostToolUse, HookEventStop, HookEventSubagentStop:
		effect.Blocked = true
		if effect.BlockReason == "" {
			effect.BlockReason = reason
		}
		effect.FeedbackMessages = append(effect.FeedbackMessages, reason)
	case HookEventPermissionRequest:
		// Rust #62831 applies the event's blocking behavior: a failed required
		// permission hook denies the request with the failure reason.
		effect.PermissionRequestAllow = false
		message := reason
		effect.PermissionRequestDeny = &HookPermissionRequestDecision{Kind: HookPermissionRequestDeny, Message: &message}
	case HookEventUserPromptSubmit, HookEventSessionStart, HookEventPreCompact, HookEventPostCompact:
		effect.Stopped = true
		if effect.StopReason == "" {
			effect.StopReason = reason
		}
		effect.FeedbackMessages = append(effect.FeedbackMessages, reason)
	case HookEventInterrupt, HookEventSessionEnd, HookEventPreModelRequest, HookEventPostModelRequest:
		// The turn is already interrupted or the event cannot block; the run's
		// blocked status still reports the configured failure.
	}
	return effect
}

func mergeHookRunEffect(result *HookRunResult, effect *hookRunEffectResult) {
	if result == nil || effect == nil {
		return
	}
	if effect.Blocked {
		result.Blocked = true
		if result.BlockReason == "" {
			result.BlockReason = effect.BlockReason
		}
	}
	if effect.Stopped {
		result.Stopped = true
		if result.StopReason == "" {
			result.StopReason = effect.StopReason
		}
	}
	// Rust resolve_permission_request_decision: any deny is final, so it is
	// recorded once and no later allow can overrule it; otherwise the last
	// allow wins.
	denied := result.PermissionRequestDecision != nil && result.PermissionRequestDecision.Kind == HookPermissionRequestDeny
	switch {
	case effect.PermissionRequestDeny != nil && !denied:
		result.PermissionRequestDecision = effect.PermissionRequestDeny
	case effect.PermissionRequestAllow && !denied:
		result.PermissionRequestDecision = &HookPermissionRequestDecision{Kind: HookPermissionRequestAllow}
	}
	if effect.UpdatedInput != nil {
		result.UpdatedInput = effect.UpdatedInput
	}
	result.EncryptedContexts = append(result.EncryptedContexts, effect.EncryptedContexts...)
	result.AdditionalContexts = append(result.AdditionalContexts, effect.AdditionalContexts...)
	result.FeedbackMessage = joinHookMessages(result.FeedbackMessage, effect.FeedbackMessages...)
}

func joinHookMessages(existing string, values ...string) string {
	chunks := []string{}
	if strings.TrimSpace(existing) != "" {
		chunks = append(chunks, strings.TrimSpace(existing))
	}
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			chunks = append(chunks, strings.TrimSpace(value))
		}
	}
	return strings.Join(chunks, "\n\n")
}

func hookExitCodeTwoMissingReason(event HookEventName) string {
	switch event {
	case HookEventPreToolUse:
		return "PreToolUse hook exited with code 2 but did not write a blocking reason to stderr"
	case HookEventPostToolUse:
		return "PostToolUse hook exited with code 2 but did not write feedback to stderr"
	case HookEventUserPromptSubmit:
		return "UserPromptSubmit hook exited with code 2 but did not write a blocking reason to stderr"
	case HookEventPermissionRequest:
		return "PermissionRequest hook exited with code 2 but did not write a denial reason to stderr"
	case HookEventStop:
		return "Stop hook exited with code 2 but did not write a continuation prompt to stderr"
	case HookEventSubagentStop:
		return "SubagentStop hook exited with code 2 but did not write a continuation prompt to stderr"
	default:
		return "hook exited with code 2 but did not write a blocking reason to stderr"
	}
}

func parsedHookOutputEntries(event HookEventName, stdout string) []HookOutputEntry {
	if strings.TrimSpace(stdout) == "" {
		return nil
	}
	if !HookOutputLooksLikeJSON(stdout) {
		if event == HookEventSessionStart || event == HookEventSubagentStart || event == HookEventUserPromptSubmit {
			return []HookOutputEntry{{Kind: HookOutputContext, Text: strings.TrimSpace(stdout)}}
		}
		if event == HookEventStop || event == HookEventSubagentStop {
			return []HookOutputEntry{{Kind: HookOutputError, Text: invalidHookJSONMessage(event)}}
		}
		return nil
	}
	if parseHookOutputEnvelope(stdout) == nil {
		return []HookOutputEntry{{Kind: HookOutputError, Text: invalidHookJSONMessage(event)}}
	}
	switch event {
	case HookEventSessionStart:
		return hookEntriesFromSessionStart(ParseHookSessionStartOutput(stdout))
	case HookEventSubagentStart:
		return hookEntriesFromSubagentStart(ParseHookSubagentStartOutput(stdout))
	case HookEventPreToolUse:
		return hookEntriesFromPreToolUse(ParseHookPreToolUseOutput(stdout))
	case HookEventPermissionRequest:
		return hookEntriesFromPermissionRequest(ParseHookPermissionRequestOutput(stdout))
	case HookEventPostToolUse:
		return hookEntriesFromPostToolUse(ParseHookPostToolUseOutput(stdout))
	case HookEventPreCompact:
		return hookEntriesFromStateless(ParseHookPreCompactOutput(stdout), "PreCompact hook stopped execution")
	case HookEventPostCompact:
		return hookEntriesFromStateless(ParseHookPostCompactOutput(stdout), "PostCompact hook stopped execution")
	case HookEventUserPromptSubmit:
		return hookEntriesFromUserPromptSubmit(ParseHookUserPromptSubmitOutput(stdout))
	case HookEventStop:
		return hookEntriesFromStop(ParseHookStopOutput(stdout))
	case HookEventSubagentStop:
		return hookEntriesFromStop(ParseHookSubagentStopOutput(stdout))
	default:
		return nil
	}
}

func invalidHookJSONMessage(event HookEventName) string {
	switch event {
	case HookEventSessionStart:
		return "hook returned invalid session start JSON output"
	case HookEventSubagentStart:
		return "hook returned invalid subagent start JSON output"
	case HookEventPreToolUse:
		return "hook returned invalid pre-tool-use JSON output"
	case HookEventPermissionRequest:
		return "hook returned invalid permission-request JSON output"
	case HookEventPostToolUse:
		return "hook returned invalid post-tool-use JSON output"
	case HookEventPreCompact:
		return "hook returned invalid PreCompact hook JSON output"
	case HookEventPostCompact:
		return "hook returned invalid PostCompact hook JSON output"
	case HookEventUserPromptSubmit:
		return "hook returned invalid user prompt submit JSON output"
	case HookEventStop:
		return "hook returned invalid stop hook JSON output"
	case HookEventSubagentStop:
		return "hook returned invalid subagent stop hook JSON output"
	default:
		return "hook returned invalid JSON output"
	}
}

func hookEntriesFromSessionStart(output *HookSessionStartOutput) []HookOutputEntry {
	if output == nil {
		return nil
	}
	return hookEntriesFromUniversal(output.Universal, output.AdditionalContext, nil, nil, true, "")
}

func hookEntriesFromSubagentStart(output *HookSessionStartOutput) []HookOutputEntry {
	if output == nil {
		return nil
	}
	return hookEntriesFromUniversal(output.Universal, output.AdditionalContext, nil, nil, false, "")
}

func hookEntriesFromPreToolUse(output *HookPreToolUseOutput) []HookOutputEntry {
	if output == nil {
		return nil
	}
	return hookEntriesFromUniversal(output.Universal, output.AdditionalContext, output.BlockReason, output.InvalidReason, false, "")
}

func hookEntriesFromPermissionRequest(output *HookPermissionRequestOutput) []HookOutputEntry {
	if output == nil {
		return nil
	}
	var blockReason *string
	if output.Decision != nil && output.Decision.Kind == HookPermissionRequestDeny {
		blockReason = output.Decision.Message
	}
	return hookEntriesFromUniversal(output.Universal, nil, blockReason, output.InvalidReason, false, "")
}

func hookEntriesFromPostToolUse(output *HookPostToolUseOutput) []HookOutputEntry {
	if output == nil {
		return nil
	}
	return hookEntriesFromUniversal(output.Universal, output.AdditionalContext, output.Reason, firstStringPointer(output.InvalidReason, output.InvalidBlockReason), true, "PostToolUse hook stopped execution")
}

func hookEntriesFromStateless(output *HookStatelessOutput, stopFallback string) []HookOutputEntry {
	if output == nil {
		return nil
	}
	return hookEntriesFromUniversal(output.Universal, output.AdditionalContext, nil, output.InvalidReason, true, stopFallback)
}

func hookEntriesFromUserPromptSubmit(output *HookUserPromptSubmitOutput) []HookOutputEntry {
	if output == nil {
		return nil
	}
	return hookEntriesFromUniversal(output.Universal, output.AdditionalContext, output.Reason, output.InvalidBlockReason, true, "")
}

func hookEntriesFromStop(output *HookStopOutput) []HookOutputEntry {
	if output == nil {
		return nil
	}
	return hookEntriesFromUniversal(output.Universal, nil, output.Reason, output.InvalidBlockReason, true, "")
}

func hookEntriesFromUniversal(universal *HookUniversalOutput, context *string, feedback *string, invalid *string, honorStop bool, stopFallback string) []HookOutputEntry {
	entries := []HookOutputEntry{}
	if universal != nil && universal.SystemMessage != nil && strings.TrimSpace(*universal.SystemMessage) != "" {
		entries = append(entries, HookOutputEntry{Kind: HookOutputFeedback, Text: strings.TrimSpace(*universal.SystemMessage)})
	}
	if invalid == nil && context != nil && strings.TrimSpace(*context) != "" {
		entries = append(entries, HookOutputEntry{Kind: HookOutputContext, Text: strings.TrimSpace(*context)})
	}
	if invalid == nil && honorStop && universal != nil && !universal.ContinueProcessing {
		text := trimmedHookString(universal.StopReason)
		if text == "" {
			text = stopFallback
		}
		if text != "" {
			entries = append(entries, HookOutputEntry{Kind: HookOutputStop, Text: text})
		}
	} else if invalid == nil && feedback != nil && strings.TrimSpace(*feedback) != "" {
		entries = append(entries, HookOutputEntry{Kind: HookOutputFeedback, Text: strings.TrimSpace(*feedback)})
	}
	if invalid != nil && strings.TrimSpace(*invalid) != "" {
		entries = append(entries, HookOutputEntry{Kind: HookOutputError, Text: strings.TrimSpace(*invalid)})
	}
	return entries
}

func trimmedHookString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func firstStringPointer(values ...*string) *string {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func hookInputJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
