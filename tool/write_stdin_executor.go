package tool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const DefaultWriteStdinToolName = "write_stdin"

type WriteStdinExecutor struct {
	manager          *UnifiedExecManager
	maxOutputTokens  *int
	environmentCheck *UnifiedExecEnvironmentCheck
}

// WriteStdinOptions configures the write_stdin executor.
type WriteStdinOptions struct {
	Manager         *UnifiedExecManager
	MaxOutputTokens *int
	// EnvironmentCheck mirrors the turn's environment readiness. Rust #65434
	// resolves the terminal session's own environment, and a turn with at most
	// one selection must have a usable default before the session is written.
	EnvironmentCheck *UnifiedExecEnvironmentCheck
}

func NewWriteStdinExecutor(manager *UnifiedExecManager, maxOutputTokens *int) *WriteStdinExecutor {
	return NewWriteStdinExecutorWithOptions(&WriteStdinOptions{Manager: manager, MaxOutputTokens: maxOutputTokens})
}

// NewWriteStdinExecutorWithOptions builds the write_stdin executor with the
// turn's environment readiness facts.
func NewWriteStdinExecutorWithOptions(options *WriteStdinOptions) *WriteStdinExecutor {
	if options == nil {
		options = &WriteStdinOptions{}
	}
	return &WriteStdinExecutor{
		manager:          options.Manager,
		maxOutputTokens:  cloneNonNegativeInt(options.MaxOutputTokens),
		environmentCheck: cloneUnifiedExecEnvironmentCheck(options.EnvironmentCheck),
	}
}

func RegisterWriteStdinHandler(registry *Registry, manager *UnifiedExecManager, maxOutputTokens *int) error {
	return RegisterWriteStdinHandlerWithOptions(registry, &WriteStdinOptions{Manager: manager, MaxOutputTokens: maxOutputTokens})
}

// RegisterWriteStdinHandlerWithOptions registers write_stdin with the turn's
// environment readiness facts (Rust #50962's flag-on environment check).
func RegisterWriteStdinHandlerWithOptions(registry *Registry, options *WriteStdinOptions) error {
	if registry == nil {
		return fmt.Errorf("%w: registry is nil", ErrToolInvalidCall)
	}
	if options == nil || options.Manager == nil {
		return nil
	}
	return registry.Register(NewWriteStdinExecutorWithOptions(options))
}

func (e *WriteStdinExecutor) Spec() Spec {
	schema := map[string]any{
		"type":                 "object",
		"required":             []string{"session_id"},
		"additionalProperties": false,
		"properties": map[string]any{
			"session_id":        map[string]any{"type": "number", "description": "Identifier of the running unified exec session."},
			"chars":             map[string]any{"type": "string", "description": "Bytes to write to stdin. Defaults to empty, which polls without writing."},
			"yield_time_ms":     map[string]any{"type": "number", "description": "Wait before yielding output. Non-empty writes default to 250 ms and cap at 30000 ms; empty polls wait 5000-300000 ms by default."},
			"max_output_tokens": map[string]any{"type": "number", "description": shellOutputBudgetDescription},
		},
	}
	return Spec{
		Name:                PlainName(DefaultWriteStdinToolName),
		Description:         "Writes characters to an existing unified exec session and returns recent output.",
		InputSchema:         schema,
		CodeModeInputSchema: codeModeShellInputSchema(schema),
		OutputSchema:        unifiedExecOutputSchema(),
		Parallel:            true,
	}
}

func (e *WriteStdinExecutor) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	if e == nil || e.manager == nil {
		return nil, RespondToModel("write_stdin failed: " + UnifiedExecUnavailableMessage)
	}
	var args WriteStdinArgs
	if invocation == nil {
		return nil, fmt.Errorf("%w: invocation is nil", ErrToolInvalidCall)
	}
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, err
	}
	// Rust #65434: a turn with at most one selection must have a usable
	// default, and the session's own environment has to be a selected one.
	if err := e.validateTerminalEnvironment(args.SessionID); err != nil {
		return nil, RespondToModel(err.Error())
	}
	if args.YieldTimeMS == 0 {
		args.YieldTimeMS = DefaultWriteYieldTimeMS
	}
	args.CallID = strings.TrimSpace(invocation.CallID)
	started := time.Now()
	result, err := e.manager.WriteStdin(ctx, &args, e.maxOutputTokens)
	if err != nil {
		// Rust #65036: a cancelled interaction is an aborted call, not a failed
		// write, so the model sees how long it waited before the turn stopped.
		if errors.Is(err, ErrUnifiedExecCancelled) {
			secs := time.Since(started).Seconds()
			if secs < 0.1 {
				secs = 0.1
			}
			body := fmt.Sprintf("aborted by user after %.1fs", secs)
			return &Output{
				CallID:   invocation.CallID,
				ToolName: invocation.ToolName,
				Success:  false,
				Aborted:  true,
				Body:     body,
				Error:    body,
			}, nil
		}
		var approvalErr *UnifiedExecStdinApprovalError
		if errors.As(err, &approvalErr) {
			return nil, RespondToModel("write_stdin rejected: " + approvalErr.Message)
		}
		return nil, RespondToModel("write_stdin failed: " + err.Error())
	}
	maxOutputTokens := result.MaxOutputTokensUsed
	body := shellResultModelTextWithMetadata(result, maxOutputTokens, result.ChunkID)
	return &Output{
		Success:    true,
		Body:       body,
		Data:       shellResultData(result, maxOutputTokens, result.ChunkID),
		LogPreview: shellLogPreview(body),
	}, nil
}

func (e *WriteStdinExecutor) PreToolUsePayload(_ *Invocation) (*PreToolUsePayload, bool) {
	return nil, false
}

func (e *WriteStdinExecutor) PostToolUsePayload(_ *Invocation, output *Output) (*PostToolUsePayload, bool) {
	if output == nil || output.Data == nil || output.Data["process_id"] != nil {
		return nil, false
	}
	hookCommand, _ := output.Data["hook_command"].(string)
	originalCallID, _ := output.Data["event_call_id"].(string)
	response, _ := output.Data["hook_response"].(string)
	if hookCommand == "" || originalCallID == "" {
		return nil, false
	}
	return &PostToolUsePayload{
		ToolName:     BashHookToolName(),
		ToolUseID:    originalCallID,
		ToolInput:    map[string]any{"command": hookCommand},
		ToolResponse: response,
	}, true
}

// HookEnvironmentIDs reports the environment that owns the terminal session
// (Rust `Tool::live_environment_resolver` -> `terminal_session_for_input`). The
// router captures it before the tool runs, while the session is still live.
func (e *WriteStdinExecutor) HookEnvironmentIDs(invocation *Invocation) []string {
	if e == nil || e.manager == nil || invocation == nil {
		return nil
	}
	var args WriteStdinArgs
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil
	}
	process, err := e.manager.process(args.SessionID)
	if err != nil || process == nil {
		return nil
	}
	id := strings.TrimSpace(process.environmentID)
	if id == "" {
		return nil
	}
	return []string{id}
}

// validateTerminalEnvironment mirrors Rust's `terminal_session_for_input`
// environment validation (Rust #65434): with at most one selection the tool
// resolves the turn default, and the running session's environment then has to
// resolve against the turn's selections. An unknown session id is left to the
// manager so the tool keeps its own failure text.
func (e *WriteStdinExecutor) validateTerminalEnvironment(sessionID int) error {
	if e == nil || e.environmentCheck == nil {
		return nil
	}
	process, err := e.manager.process(sessionID)
	if err != nil || process == nil {
		return nil
	}
	return e.environmentCheck.validateTerminalEnvironment(process.environmentID)
}

var _ Executor = (*WriteStdinExecutor)(nil)
var _ PreToolUsePayloadProvider = (*WriteStdinExecutor)(nil)
var _ PostToolUsePayloadProvider = (*WriteStdinExecutor)(nil)
var _ HookEnvironmentSelector = (*WriteStdinExecutor)(nil)
