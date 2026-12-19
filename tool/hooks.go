package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

type HookToolName struct {
	Name           string
	MatcherAliases []string
}

type PreToolUsePayload struct {
	ToolName  *HookToolName
	ToolInput any
	// ParentToolUseID links a nested tool hook to the outer call that caused
	// it, such as the exec_command that carried an intercepted apply_patch
	// (Rust #65077 `parent_tool_use_id`).
	ParentToolUseID string
	// ReviewOnly marks a recorded Guardian review, where hooks may block or
	// rewrite but hook-provided context is never published or executed
	// (Rust #65077 `review_only`).
	ReviewOnly bool
	// ToolTargetIsRemote reports whether the target filesystem is not the
	// hook process's own. False confirms a command hook shares the target
	// filesystem; nil leaves ownership unknown (Rust #65077).
	ToolTargetIsRemote *bool
	// TargetEnvironments is the internal hook-dispatch scope for one call: the
	// execution environments the call resolves to before it runs (Rust
	// `ToolInvocation::environments.hook_ids()`). It is not part of the hook
	// input JSON. An empty list keeps every environment hook eligible, which is
	// Rust's `ToolEnvironments::All`.
	TargetEnvironments []string
	// ToolCWD is the local command's resolved execution directory, reported as
	// the hook input's cwd (Rust #57198). Remote commands leave it nil so the
	// hook keeps the host working directory; hook processes always run in the
	// host cwd either way.
	ToolCWD *string
	// McpTool, when set, carries read-only metadata and provenance captured
	// from the MCP call that will execute (Rust ToolStartInput.mcp_tool,
	// #40976). It exposes the model-visible MCP tool details and source
	// classification without exposing the executable client.
	McpTool *McpToolContext
}

// McpToolSource classifies the origin of an MCP tool call for tool lifecycle
// extensions (Rust extension_api::McpToolSource, #40976).
type McpToolSource string

const (
	McpToolSourceConnector      McpToolSource = "connector"
	McpToolSourceConfig         McpToolSource = "config"
	McpToolSourceSelectedPlugin McpToolSource = "selected_plugin"
	McpToolSourcePlugin         McpToolSource = "plugin"
	McpToolSourceOther          McpToolSource = "other"
)

// McpToolContext is the model-visible MCP tool details plus its source
// classification, captured from the MCP call that will execute (Rust
// extension_api::McpToolContext, #40976).
type McpToolContext struct {
	ServerName string        `json:"serverName,omitempty"`
	ToolName   string        `json:"toolName,omitempty"`
	Connector  string        `json:"connector,omitempty"`
	PluginID   string        `json:"pluginId,omitempty"`
	Source     McpToolSource `json:"source,omitempty"`
	// InvocationID and NativeRealtimeOrigin carry the invocation that issued the
	// call plus the input origin its sampling step froze (Rust #65370). Both stay
	// in memory: they never reach hook input, the model, or connector requests.
	InvocationID         string                `json:"-"`
	NativeRealtimeOrigin *NativeRealtimeOrigin `json:"-"`
}

type PostToolUsePayload struct {
	ToolName     *HookToolName
	ToolUseID    string
	ToolInput    any
	ToolResponse any
	// ParentToolUseID mirrors PreToolUsePayload.ParentToolUseID.
	ParentToolUseID string
	// ToolTargetIsRemote mirrors PreToolUsePayload.ToolTargetIsRemote.
	ToolTargetIsRemote *bool
	// TargetEnvironments mirrors PreToolUsePayload.TargetEnvironments. Rust
	// captures the call's environments before PreToolUse and reuses them after
	// the tool runs, so an input rewrite cannot retarget the hooks.
	TargetEnvironments []string
	// ToolCWD is the local command's execution directory retained for hook
	// input (Rust #57203). Remote commands leave it nil.
	ToolCWD *string
}

type PreToolUseHookOutcome struct {
	Blocked            bool
	BlockReason        string
	Fatal              bool
	FatalReason        string
	UpdatedInput       any
	AdditionalContexts []string
}

type PostToolUseHookOutcome struct {
	Blocked            bool
	FeedbackMessage    string
	Fatal              bool
	FatalReason        string
	AdditionalContexts []string
}

type HookRunner interface {
	RunPreToolUse(ctx context.Context, invocation *Invocation, payload *PreToolUsePayload) (*PreToolUseHookOutcome, error)
	RunPostToolUse(ctx context.Context, invocation *Invocation, payload *PostToolUsePayload) (*PostToolUseHookOutcome, error)
}

// hookRunnerContextKey carries the turn's hook runner to executors that run a
// nested tool on the invocation's behalf, such as an intercepted apply_patch
// inside exec_command (Rust #65077 gives the interception the session's hook
// runtime for the same purpose).
type hookRunnerContextKey struct{}

// WithHookRunner attaches the hook runner that dispatch is using for this
// call so a nested tool can run its own pre/post hooks.
func WithHookRunner(ctx context.Context, runner HookRunner) context.Context {
	if ctx == nil || runner == nil {
		return ctx
	}
	return context.WithValue(ctx, hookRunnerContextKey{}, runner)
}

// HookRunnerFromContext returns the hook runner dispatch attached to ctx, or
// nil when hooks are not configured for this call.
func HookRunnerFromContext(ctx context.Context) HookRunner {
	if ctx == nil {
		return nil
	}
	runner, _ := ctx.Value(hookRunnerContextKey{}).(HookRunner)
	return runner
}

// runCancellableStep waits for one dispatch step while keeping cancellation
// authoritative. Rust #51556 wraps readiness and hook awaits with
// OrCancelToolExt so a blocked hook cannot keep an interrupted call alive; Go
// hooks receive ctx but may not observe it, so the dispatcher must stop waiting
// even when the hook implementation ignores cancellation.
func runCancellableStep[T any](ctx context.Context, run func() (T, error)) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return zero, ErrToolCancelled
	}
	type stepResult struct {
		value T
		err   error
	}
	results := make(chan stepResult, 1)
	go func() {
		value, err := run()
		results <- stepResult{value: value, err: err}
	}()
	select {
	case <-ctx.Done():
		return zero, ErrToolCancelled
	case result := <-results:
		if ctx.Err() != nil {
			return zero, ErrToolCancelled
		}
		return result.value, result.err
	}
}

type PreToolUsePayloadProvider interface {
	PreToolUsePayload(invocation *Invocation) (*PreToolUsePayload, bool)
}

type PostToolUsePayloadProvider interface {
	PostToolUsePayload(invocation *Invocation, output *Output) (*PostToolUsePayload, bool)
}

// PostToolUseMatcher is implemented by hook runners that can report whether any
// enabled PostToolUse hook matches a call before its payload is built. Dispatch
// skips the payload for an unmatched call so a large output is never converted
// into hook input (Rust #65714 `has_post_tool_use_match`).
type PostToolUseMatcher interface {
	MatchesPostToolUse(invocation *Invocation, toolName *HookToolName, targetEnvironments []string) bool
}

// BlockingPreToolUseMatcher is implemented by hook runners that can report
// whether any enabled PreToolUse hook matching these hook tool names can still
// block or rewrite the call (Rust #66517 `Hooks::has_blocking_pre_tool_use`).
// Names are hook identities, so they include the matcher aliases a
// configuration may select instead of the canonical name. Code Mode records
// nested calls while a synchronous hook may be deciding, so the recorder
// withholds their arguments from model metadata whenever such a hook matches.
type BlockingPreToolUseMatcher interface {
	MatchesBlockingPreToolUse(toolNames []string, targetEnvironments []string) bool
}

// HookEnvironmentSelector is implemented by tool executors that can name the
// execution environments a call targets before it runs (Rust
// `Tool::environments_for_input` and `Tool::live_environment_resolver`). The
// router copies the ids onto the hook payloads so environment-owned hooks only
// run for the environment that owns the call. Executors that cannot name an
// environment keep the unscoped inventory, matching Rust's
// `ToolEnvironments::All`.
type HookEnvironmentSelector interface {
	HookEnvironmentIDs(invocation *Invocation) []string
}

type HookInputUpdater interface {
	WithUpdatedHookInput(invocation *Invocation, updatedInput any) (*Invocation, error)
}

func (r *Router) DispatchWithHooks(ctx context.Context, invocation *Invocation, hooks HookRunner) (*Output, error) {
	return r.DispatchWithHooksAfterPreHooks(ctx, invocation, hooks, nil)
}

// DispatchWithHooksAfterPreHooks runs the tool through pre-tool hooks and then
// executes it, invoking onStarted (when non-nil) after pre-tool hooks complete
// and before the executor runs (Rust #38568). The callback receives the
// possibly hook-rewritten invocation, mirroring Rust's tool lifecycle ordering.
func (r *Router) DispatchWithHooksAfterPreHooks(ctx context.Context, invocation *Invocation, hooks HookRunner, onStarted func(*Invocation)) (output *Output, err error) {
	if hooks == nil {
		if onStarted != nil {
			onStarted(invocation)
		}
		return r.Dispatch(ctx, invocation)
	}
	if invocation == nil {
		return nil, fmt.Errorf("%w: invocation is nil", ErrToolInvalidCall)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	executor, ok := r.registry.Lookup(invocation.ToolName)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrToolNotFound, invocation.ToolName.Key())
	}
	defer func() { ObserveSendFailure(ctx, executor, err) }()
	select {
	case <-ctx.Done():
		return nil, ErrToolCancelled
	default:
	}

	current := cloneInvocation(invocation)
	ctx = WithHookRunner(ctx, hooks)
	// Rust resolves the invocation's environments before PreToolUse and keeps
	// them for PostToolUse, so hook scoping is stable across input rewrites.
	targetEnvironments := hookTargetEnvironments(executor, current)
	if payload, ok := preToolUsePayload(executor, current); ok {
		payload.TargetEnvironments = targetEnvironments
		outcome, err := runCancellableStep(ctx, func() (*PreToolUseHookOutcome, error) {
			return hooks.RunPreToolUse(ctx, current, payload)
		})
		if err != nil {
			if errors.Is(err, ErrToolCancelled) {
				return nil, err
			}
			return nil, hookRunnerError(err)
		}
		if outcome != nil && outcome.Fatal {
			return nil, Fatal(hookFatalMessage("PreToolUse", outcome.FatalReason))
		}
		if outcome != nil && outcome.Blocked {
			return nil, RespondToModel(preToolUseBlockMessage(payload.ToolName, outcome.BlockReason))
		}
		if outcome != nil && len(outcome.AdditionalContexts) > 0 {
			appendInvocationHookContexts(current, outcome.AdditionalContexts)
		}
		if outcome != nil && outcome.UpdatedInput != nil {
			updated, err := updatedHookInvocation(executor, current, outcome.UpdatedInput)
			if err != nil {
				return nil, err
			}
			// Rust #64810: an identical rewrite preserves normal review behavior,
			// while a changed payload marks the call so a risk score for its id no
			// longer describes the action being reviewed.
			if !sameToolPayload(updated.Payload, current.Payload) {
				updated.HookRewroteInput = true
				ctx = WithHookRewroteInput(ctx)
			}
			current = updated
		}
	}

	// Rust #57433: an opted-in invocation is reviewed synchronously here, after
	// pre-tool hooks produced the final arguments and before the handler runs.
	if err := r.reviewBeforeDispatch(ctx, current); err != nil {
		return nil, err
	}
	if onStarted != nil {
		onStarted(current)
	}
	output, err = executor.Execute(ctx, current)
	if err != nil {
		return nil, err
	}
	output = normalizeOutput(current, output, r.now)

	if output.Success {
		if payload, ok := postToolUsePayload(executor, current, output, hooks); ok {
			// Capture confirmed messaging text from the post-hook input. The
			// pre-tool rewrite is already reflected in current's arguments, and
			// the result must not be recorded before the tool succeeds.
			captureDeliveredAssistantMessage(output, payload)
			payload.TargetEnvironments = targetEnvironments
			outcome, err := runCancellableStep(ctx, func() (*PostToolUseHookOutcome, error) {
				return hooks.RunPostToolUse(ctx, current, payload)
			})
			if err != nil {
				if errors.Is(err, ErrToolCancelled) {
					return nil, err
				}
				return nil, hookRunnerError(err)
			}
			if outcome != nil && outcome.Fatal {
				return nil, Fatal(hookFatalMessage("PostToolUse", outcome.FatalReason))
			}
			if outcome != nil && outcome.Blocked {
				message := strings.TrimSpace(outcome.FeedbackMessage)
				if message == "" {
					message = "PostToolUse hook blocked the tool result"
				}
				return nil, RespondToModel(message)
			}
			if outcome != nil && strings.TrimSpace(outcome.FeedbackMessage) != "" {
				output.Body = strings.TrimSpace(outcome.FeedbackMessage)
			}
			if outcome != nil && len(outcome.AdditionalContexts) > 0 {
				appendOutputHookContexts(output, outcome.AdditionalContexts)
			}
		}
	}
	return output, nil
}

// hookTargetEnvironments resolves the environment scope of one call. An
// executor without a selector, or one that names no concrete environment,
// leaves the inventory unscoped (Rust `ToolEnvironments::All` -> empty
// `hook_ids`).
func hookTargetEnvironments(executor Executor, invocation *Invocation) []string {
	selector, ok := executor.(HookEnvironmentSelector)
	if !ok {
		return nil
	}
	ids := selector.HookEnvironmentIDs(invocation)
	if len(ids) == 0 {
		return nil
	}
	targets := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		targets = append(targets, id)
	}
	if len(targets) == 0 {
		return nil
	}
	return targets
}

// HookTargetEnvironments names the hook scope of one call before it is
// dispatched (Rust `ToolInvocation::environments.hook_ids()`). The executed
// tool-call recorder uses it so a nested Code Mode call consults exactly the
// hooks dispatch would consult for the same call.
func (r *Router) HookTargetEnvironments(invocation *Invocation) []string {
	if r == nil || invocation == nil {
		return nil
	}
	executor, ok := r.registry.Lookup(invocation.ToolName)
	if !ok {
		return nil
	}
	return hookTargetEnvironments(executor, invocation)
}

func preToolUsePayload(executor Executor, invocation *Invocation) (*PreToolUsePayload, bool) {
	if provider, ok := executor.(PreToolUsePayloadProvider); ok {
		return provider.PreToolUsePayload(invocation)
	}
	if invocation == nil || invocation.Payload.Kind != PayloadFunction {
		return nil, false
	}
	return &PreToolUsePayload{
		ToolName:  hookToolName(invocation.ToolName),
		ToolInput: functionHookInput(invocation.Payload.Arguments),
	}, true
}

func postToolUsePayload(executor Executor, invocation *Invocation, output *Output, hooks HookRunner) (*PostToolUsePayload, bool) {
	if provider, ok := executor.(PostToolUsePayloadProvider); ok {
		return provider.PostToolUsePayload(invocation, output)
	}
	// Rust #65714: the default implementation only builds a payload for a
	// successful function call whose tool has a matching PostToolUse hook.
	if invocation == nil || output == nil || !output.Success || invocation.Payload.Kind != PayloadFunction {
		return nil, false
	}
	toolName := hookToolName(invocation.ToolName)
	if matcher, ok := hooks.(PostToolUseMatcher); ok &&
		!matcher.MatchesPostToolUse(invocation, toolName, hookTargetEnvironments(executor, invocation)) {
		return nil, false
	}
	return &PostToolUsePayload{
		ToolName:     toolName,
		ToolUseID:    firstNonEmptyString(output.CallID, invocation.CallID),
		ToolInput:    functionHookInput(invocation.Payload.Arguments),
		ToolResponse: outputHookResponse(output),
	}, true
}

func updatedHookInvocation(executor Executor, invocation *Invocation, updatedInput any) (*Invocation, error) {
	if updater, ok := executor.(HookInputUpdater); ok {
		return updater.WithUpdatedHookInput(invocation, updatedInput)
	}
	if invocation == nil || invocation.Payload.Kind != PayloadFunction {
		return nil, fmt.Errorf("%w: hook input rewrite received unsupported payload", ErrToolInvalidCall)
	}
	data, err := json.Marshal(updatedInput)
	if err != nil {
		return nil, RespondToModel(fmt.Sprintf("failed to serialize rewritten %s arguments: %v", invocation.ToolName.Key(), err))
	}
	updated := cloneInvocation(invocation)
	updated.Payload.Arguments = string(data)
	return updated, nil
}

func sameToolPayload(left, right Payload) bool {
	return left.Kind == right.Kind &&
		left.Arguments == right.Arguments &&
		left.Input == right.Input &&
		reflect.DeepEqual(left.Search, right.Search)
}

func normalizeOutput(invocation *Invocation, output *Output, now func() time.Time) *Output {
	if output == nil {
		output = &Output{Success: true}
	}
	if invocation != nil {
		output.CallID = invocation.CallID
		output.ToolName = invocation.ToolName
	}
	if output.CompletedAt.IsZero() {
		if now == nil {
			now = time.Now
		}
		output.CompletedAt = now().UTC()
	}
	return output
}

func hookToolName(name ToolName) *HookToolName {
	// Rust #67955 keeps a built-in's hook identity when it moves out of the default
	// namespace: a resource helper grouped under `mcp_utils` still matches hooks
	// written for `list_mcp_resources`.
	if IsNamespacedMCPResourceTool(name) {
		return &HookToolName{Name: name.Name}
	}
	return &HookToolName{Name: name.Key()}
}

func functionHookInput(arguments string) any {
	if strings.TrimSpace(arguments) == "" {
		return map[string]any{}
	}
	var value any
	if err := json.Unmarshal([]byte(arguments), &value); err != nil {
		return arguments
	}
	return value
}

func outputHookResponse(output *Output) any {
	if output == nil {
		return nil
	}
	if output.LogResult != nil {
		// Rust #69032: PostToolUse hooks receive the log result, never the
		// model-facing plaintext of a hosted history or notes result.
		return output.LogResult.Value
	}
	if output.Data != nil {
		return output.Data
	}
	if strings.TrimSpace(output.Body) != "" {
		return output.Body
	}
	if strings.TrimSpace(output.Error) != "" {
		return map[string]any{"error": output.Error}
	}
	return map[string]any{"success": output.Success}
}

func hookRunnerError(err error) error {
	if err == nil {
		return nil
	}
	callErr := FromError(err)
	if callErr == nil {
		return nil
	}
	return callErr
}

func hookFatalMessage(event string, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return event + " hook stopped execution"
	}
	return event + " hook stopped execution: " + reason
}

func appendInvocationHookContexts(invocation *Invocation, contexts []string) {
	trimmed := trimHookContexts(contexts)
	if invocation == nil || len(trimmed) == 0 {
		return
	}
	if invocation.Context == nil {
		invocation.Context = map[string]any{}
	}
	invocation.Context["additional_contexts"] = appendStringContextValue(invocation.Context["additional_contexts"], trimmed)
}

func appendOutputHookContexts(output *Output, contexts []string) {
	trimmed := trimHookContexts(contexts)
	if output == nil || len(trimmed) == 0 {
		return
	}
	if output.Data == nil {
		output.Data = map[string]any{}
	}
	output.Data["additional_contexts"] = appendStringContextValue(output.Data["additional_contexts"], trimmed)
	contextText := strings.Join(trimmed, "\n\n")
	if strings.TrimSpace(output.Body) == "" {
		output.Body = contextText
		return
	}
	output.Body = strings.TrimRight(output.Body, "\r\n") + "\n\nAdditional context from PostToolUse hook:\n" + contextText
}

func trimHookContexts(contexts []string) []string {
	out := make([]string, 0, len(contexts))
	for _, context := range contexts {
		context = strings.TrimSpace(context)
		if context != "" {
			out = append(out, context)
		}
	}
	return out
}

func appendStringContextValue(existing any, values []string) []string {
	out := make([]string, 0, len(values))
	switch typed := existing.(type) {
	case []string:
		out = append(out, typed...)
	case []any:
		for _, value := range typed {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				out = append(out, strings.TrimSpace(text))
			}
		}
	case string:
		if strings.TrimSpace(typed) != "" {
			out = append(out, strings.TrimSpace(typed))
		}
	}
	out = append(out, values...)
	return out
}

func preToolUseBlockMessage(toolName *HookToolName, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "blocked by hook"
	}
	name := ""
	if toolName != nil {
		name = toolName.Name
	}
	// Rust #66517: a denied shell or patch hook no longer echoes the blocked
	// input, which already travels with the call the model issued.
	if name == BashHookName || name == DefaultApplyPatchToolName {
		return fmt.Sprintf("Command blocked by PreToolUse hook: %s", reason)
	}
	return fmt.Sprintf("Tool call blocked by PreToolUse hook: %s. Tool: %s", reason, name)
}

// PreToolUseBlockMessage exposes the model-facing rejection a blocked
// pre-tool-use hook produces. Shared by the live dispatch path and direct
// Guardian review, which applies the same hooks before checking approval
// policy (Rust #58357/#58368 `apply_pre_tool_use`). Callers pass the call's hook
// identity, which differs from its Responses API name for shell and patch
// tools.
func PreToolUseBlockMessage(toolName *HookToolName, reason string) string {
	return preToolUseBlockMessage(toolName, reason)
}

// PreToolUseStoppedMessage exposes the fatal pre-tool-use hook message.
func PreToolUseStoppedMessage(reason string) string {
	return hookFatalMessage("PreToolUse", reason)
}

func cloneInvocation(invocation *Invocation) *Invocation {
	if invocation == nil {
		return nil
	}
	clone := *invocation
	if invocation.Context != nil {
		clone.Context = make(map[string]any, len(invocation.Context))
		for key, value := range invocation.Context {
			clone.Context[key] = value
		}
	}
	return &clone
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
