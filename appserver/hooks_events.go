package appserver

import (
	"context"
	"fmt"
	"strings"

	"codex_go/model"
)

type SessionStartSource string

const (
	SessionStartSourceStartup SessionStartSource = "startup"
	SessionStartSourceResume  SessionStartSource = "resume"
	SessionStartSourceClear   SessionStartSource = "clear"
	SessionStartSourceCompact SessionStartSource = "compact"
	// Rust #44349: histories with a fork parent report `fork` so startup hooks
	// are not re-run with duplicate startup context.
	SessionStartSourceFork SessionStartSource = "fork"
)

type SubagentHookContext struct {
	AgentID   string
	AgentType string
}

type HookSessionStartRequest struct {
	SessionID      string
	ThreadID       string
	CWD            string
	TranscriptPath *string
	Model          string
	PermissionMode string
	Source         SessionStartSource
	Hooks          []HookMetadata
}

type HookSubagentStartRequest struct {
	SessionID      string
	ThreadID       string
	TurnID         string
	CWD            string
	TranscriptPath *string
	Model          string
	PermissionMode string
	AgentID        string
	AgentType      string
	Hooks          []HookMetadata
}

type HookStopRequest struct {
	SessionID            string
	ThreadID             string
	TurnID               string
	CWD                  string
	TranscriptPath       *string
	Model                string
	PermissionMode       string
	RequestMetadata      map[string]any
	StopHookActive       bool
	LastAssistantMessage *string
	Hooks                []HookMetadata
}

type HookInterruptRequest struct {
	ThreadID       string
	TurnID         string
	CWD            string
	TranscriptPath *string
	Model          string
	PermissionMode string
	Hooks          []HookMetadata
}

// HookModelRequestRequest is one observation-only model request lifecycle event
// (Rust #55144). Hook output cannot veto the request or alter model context.
// Kind, RequestID, AttemptNumber and ResponseID carry the per-attempt identity
// added by Rust #61562/#61587; SessionID is the shared session the thread
// belongs to while ThreadID identifies the issuing thread.
type HookModelRequestRequest struct {
	ThreadID       string
	SessionID      string
	TurnID         string
	CWD            string
	TranscriptPath *string
	Model          string
	Phase          string
	Status         string
	Kind           string
	RequestID      string
	AttemptNumber  int
	ResponseID     *string
	Error          *string
	TokenUsage     *model.AgentUsage
	// BillableModelRequest reports whether this post event ended an attempt
	// whose synchronous hook prices are charged (Rust #61580).
	BillableModelRequest bool
	AgentID              string
	AgentType            string
	Hooks                []HookMetadata
}

func (r *HookRunner) RunModelRequest(ctx context.Context, request *HookModelRequestRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: model request hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	eventName := HookEventPreModelRequest
	if request.Phase == "post" {
		eventName = HookEventPostModelRequest
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:             request.ThreadID,
		TurnID:               &turnID,
		CWD:                  request.CWD,
		EventName:            eventName,
		InputJSON:            inputJSON,
		Hooks:                request.Hooks,
		BillableModelRequest: eventName == HookEventPostModelRequest && request.BillableModelRequest,
	})
}

type HookSubagentStopRequest struct {
	SessionID            string
	ThreadID             string
	TurnID               string
	CWD                  string
	TranscriptPath       *string
	AgentTranscriptPath  *string
	Model                string
	PermissionMode       string
	StopHookActive       bool
	AgentID              string
	AgentType            string
	LastAssistantMessage *string
	Hooks                []HookMetadata
}

type HookPreToolUseRequest struct {
	ThreadID       string
	TurnID         string
	Subagent       *SubagentHookContext
	CWD            string
	TranscriptPath *string
	Model          string
	PermissionMode string
	ToolName       string
	MatcherAliases []string
	ToolUseID      string
	// ParentToolUseID links a nested tool hook to the outer call, such as the
	// exec_command that carried an intercepted apply_patch (Rust #65077).
	ParentToolUseID string
	// ReviewOnly marks a recorded Guardian review, which may block or rewrite
	// but never publishes hook-provided context (Rust #65077).
	ReviewOnly bool
	// ToolTargetIsRemote reports whether the hook must skip local reads of the
	// target; nil leaves ownership unknown (Rust #65077).
	ToolTargetIsRemote *bool
	ToolInput          any
	// ToolCWD is the local command's resolved execution directory, used as the
	// hook input cwd (Rust #57198). Nil keeps the host cwd.
	ToolCWD *string
	Hooks   []HookMetadata
}

type HookPermissionRequestRequest struct {
	ThreadID       string
	TurnID         string
	Subagent       *SubagentHookContext
	CWD            string
	TranscriptPath *string
	Model          string
	PermissionMode string
	ToolName       string
	MatcherAliases []string
	RunIDSuffix    string
	ToolInput      any
	// ToolCWD is the local command's execution directory for hook input
	// (Rust #57203). Nil keeps the host cwd.
	ToolCWD *string
	Hooks   []HookMetadata
}

type HookPostToolUseRequest struct {
	ThreadID       string
	TurnID         string
	Subagent       *SubagentHookContext
	CWD            string
	TranscriptPath *string
	Model          string
	PermissionMode string
	ToolName       string
	MatcherAliases []string
	ToolUseID      string
	// ParentToolUseID mirrors HookPreToolUseRequest.ParentToolUseID.
	ParentToolUseID string
	// ToolTargetIsRemote mirrors HookPreToolUseRequest.ToolTargetIsRemote.
	ToolTargetIsRemote *bool
	ToolInput          any
	ToolResponse       any
	// ToolCWD is the local command's execution directory retained for hook
	// input (Rust #57203). Nil keeps the host cwd.
	ToolCWD *string
	Hooks   []HookMetadata
}

type HookPreCompactRequest struct {
	ThreadID       string
	TurnID         string
	Subagent       *SubagentHookContext
	CWD            string
	TranscriptPath *string
	Model          string
	Trigger        string
	Hooks          []HookMetadata
}

type HookPostCompactRequest struct {
	ThreadID       string
	TurnID         string
	Subagent       *SubagentHookContext
	CWD            string
	TranscriptPath *string
	Model          string
	Trigger        string
	Hooks          []HookMetadata
}

type HookUserPromptSubmitRequest struct {
	ThreadID       string
	TurnID         string
	Subagent       *SubagentHookContext
	CWD            string
	TranscriptPath *string
	Model          string
	PermissionMode string
	Prompt         string
	Hooks          []HookMetadata
}

type HookSessionEndRequest struct {
	ThreadID       string
	CWD            string
	TranscriptPath *string
	Model          string
	PermissionMode string
	Reason         string
	Hooks          []HookMetadata
}

func (r *HookRunner) RunSessionStart(ctx context.Context, request *HookSessionStartRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: session start hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	return r.Run(ctx, &HookRunRequest{
		ThreadID:      request.ThreadID,
		CWD:           request.CWD,
		EventName:     HookEventSessionStart,
		MatcherInputs: []string{string(request.Source)},
		InputJSON:     inputJSON,
		Hooks:         request.Hooks,
	})
}

func (r *HookRunner) RunSessionEnd(ctx context.Context, request *HookSessionEndRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: session end hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	return r.Run(ctx, &HookRunRequest{ThreadID: request.ThreadID, CWD: request.CWD, EventName: HookEventSessionEnd, InputJSON: inputJSON, Hooks: request.Hooks})
}

func (r *HookRunner) RunSubagentStart(ctx context.Context, request *HookSubagentStartRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: subagent start hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:      request.ThreadID,
		TurnID:        &turnID,
		CWD:           request.CWD,
		EventName:     HookEventSubagentStart,
		MatcherInputs: []string{request.AgentType},
		InputJSON:     inputJSON,
		Hooks:         request.Hooks,
	})
}

func (r *HookRunner) RunStop(ctx context.Context, request *HookStopRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: stop hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:  request.ThreadID,
		TurnID:    &turnID,
		CWD:       request.CWD,
		EventName: HookEventStop,
		InputJSON: inputJSON,
		Metadata:  cloneAnyMap(request.RequestMetadata),
		Hooks:     request.Hooks,
	})
}

func (r *HookRunner) RunInterrupt(ctx context.Context, request *HookInterruptRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: interrupt hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:  request.ThreadID,
		TurnID:    &turnID,
		CWD:       request.CWD,
		EventName: HookEventInterrupt,
		InputJSON: inputJSON,
		Hooks:     request.Hooks,
	})
}

func (r *HookRunner) RunSubagentStop(ctx context.Context, request *HookSubagentStopRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: subagent stop hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:      request.ThreadID,
		TurnID:        &turnID,
		CWD:           request.CWD,
		EventName:     HookEventSubagentStop,
		MatcherInputs: []string{request.AgentType},
		InputJSON:     inputJSON,
		Hooks:         request.Hooks,
	})
}

func (r *HookRunner) RunPreToolUse(ctx context.Context, request *HookPreToolUseRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: pre tool use hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:      request.ThreadID,
		TurnID:        &turnID,
		CWD:           request.CWD,
		EventName:     HookEventPreToolUse,
		MatcherInputs: toolMatcherInputs(request.ToolName, request.MatcherAliases),
		RunIDSuffix:   request.ToolUseID,
		InputJSON:     inputJSON,
		Hooks:         request.Hooks,
	})
}

func (r *HookRunner) RunPermissionRequest(ctx context.Context, request *HookPermissionRequestRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: permission request hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:      request.ThreadID,
		TurnID:        &turnID,
		CWD:           request.CWD,
		EventName:     HookEventPermissionRequest,
		MatcherInputs: toolMatcherInputs(request.ToolName, request.MatcherAliases),
		RunIDSuffix:   request.RunIDSuffix,
		InputJSON:     inputJSON,
		Hooks:         request.Hooks,
	})
}

func (r *HookRunner) RunPostToolUse(ctx context.Context, request *HookPostToolUseRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: post tool use hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:      request.ThreadID,
		TurnID:        &turnID,
		CWD:           request.CWD,
		EventName:     HookEventPostToolUse,
		MatcherInputs: toolMatcherInputs(request.ToolName, request.MatcherAliases),
		RunIDSuffix:   request.ToolUseID,
		InputJSON:     inputJSON,
		Hooks:         request.Hooks,
	})
}

func (r *HookRunner) RunPreCompact(ctx context.Context, request *HookPreCompactRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: pre compact hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:      request.ThreadID,
		TurnID:        &turnID,
		CWD:           request.CWD,
		EventName:     HookEventPreCompact,
		MatcherInputs: []string{request.Trigger},
		InputJSON:     inputJSON,
		Hooks:         request.Hooks,
	})
}

func (r *HookRunner) RunPostCompact(ctx context.Context, request *HookPostCompactRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: post compact hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:      request.ThreadID,
		TurnID:        &turnID,
		CWD:           request.CWD,
		EventName:     HookEventPostCompact,
		MatcherInputs: []string{request.Trigger},
		InputJSON:     inputJSON,
		Hooks:         request.Hooks,
	})
}

func (r *HookRunner) RunUserPromptSubmit(ctx context.Context, request *HookUserPromptSubmitRequest) (*HookRunResult, error) {
	if request == nil {
		return nil, fmt.Errorf("%w: user prompt submit hook request is nil", ErrInvalidHook)
	}
	inputJSON, err := HookInputJSON(request)
	if err != nil {
		return nil, err
	}
	turnID := request.TurnID
	return r.Run(ctx, &HookRunRequest{
		ThreadID:  request.ThreadID,
		TurnID:    &turnID,
		CWD:       request.CWD,
		EventName: HookEventUserPromptSubmit,
		InputJSON: inputJSON,
		Hooks:     request.Hooks,
	})
}

func nullableStringValue(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func hookSessionIdentifier(sessionID string, threadID string) string {
	if sessionID = strings.TrimSpace(sessionID); sessionID != "" {
		return sessionID
	}
	return strings.TrimSpace(threadID)
}

func addSubagentHookInput(input map[string]any, subagent *SubagentHookContext) {
	if subagent == nil {
		return
	}
	input["agent_id"] = subagent.AgentID
	input["agent_type"] = subagent.AgentType
}

// HookInputJSON builds the JSON input sent to a hook command for the given
// hook event request, mirroring the Rust hook command input serialization
// (hooks/src/schema.rs). It is the single source of truth for the input wire
// surface: the HookRunner.Run* methods use it and the parity shared-fixture
// verifier drives it against the Rust generated command schemas.
func HookInputJSON(request any) (string, error) {
	if request == nil {
		return "", fmt.Errorf("%w: hook request is nil", ErrInvalidHook)
	}
	var input map[string]any
	switch typed := request.(type) {
	case *HookModelRequestRequest:
		sessionID := strings.TrimSpace(typed.SessionID)
		if sessionID == "" {
			sessionID = typed.ThreadID
		}
		kind := strings.TrimSpace(typed.Kind)
		if kind == "" {
			kind = "sampling"
		}
		attemptNumber := typed.AttemptNumber
		if attemptNumber < 1 {
			attemptNumber = 1
		}
		input = map[string]any{
			"session_id":      sessionID,
			"thread_id":       typed.ThreadID,
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             typed.CWD,
			"model":           typed.Model,
			"kind":            kind,
			"request_id":      typed.RequestID,
			"attempt_number":  attemptNumber,
			"agent_id":        typed.AgentID,
			"agent_type":      typed.AgentType,
		}
		if typed.Phase == "post" {
			input["hook_event_name"] = "PostModelRequest"
			input["status"] = typed.Status
			input["error"] = nullableStringValue(typed.Error)
			input["response_id"] = nullableStringValue(typed.ResponseID)
			if typed.TokenUsage != nil {
				input["token_usage"] = map[string]any{
					"input_tokens":  typed.TokenUsage.InputTokens,
					"output_tokens": typed.TokenUsage.OutputTokens,
					"total_tokens":  typed.TokenUsage.TotalTokens,
				}
			}
		} else {
			input["hook_event_name"] = "PreModelRequest"
		}
	case *HookSessionStartRequest:
		input = map[string]any{
			"session_id":      hookSessionIdentifier(typed.SessionID, typed.ThreadID),
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             typed.CWD,
			"hook_event_name": "SessionStart",
			"model":           typed.Model,
			"permission_mode": typed.PermissionMode,
			"source":          string(typed.Source),
		}
	case *HookSessionEndRequest:
		input = map[string]any{
			"session_id":      typed.ThreadID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             typed.CWD,
			"hook_event_name": "SessionEnd",
			"reason":          typed.Reason,
		}
	case *HookSubagentStartRequest:
		input = map[string]any{
			"session_id":      hookSessionIdentifier(typed.SessionID, typed.ThreadID),
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             typed.CWD,
			"hook_event_name": "SubagentStart",
			"model":           typed.Model,
			"permission_mode": typed.PermissionMode,
			"agent_id":        typed.AgentID,
			"agent_type":      typed.AgentType,
		}
	case *HookStopRequest:
		input = map[string]any{
			"session_id":             hookSessionIdentifier(typed.SessionID, typed.ThreadID),
			"turn_id":                typed.TurnID,
			"transcript_path":        nullableStringValue(typed.TranscriptPath),
			"cwd":                    typed.CWD,
			"hook_event_name":        "Stop",
			"model":                  typed.Model,
			"permission_mode":        typed.PermissionMode,
			"stop_hook_active":       typed.StopHookActive,
			"last_assistant_message": nullableStringValue(typed.LastAssistantMessage),
		}
	case *HookInterruptRequest:
		input = map[string]any{
			"session_id":      typed.ThreadID,
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             typed.CWD,
			"hook_event_name": "Interrupt",
			"model":           typed.Model,
			"permission_mode": typed.PermissionMode,
		}
	case *HookSubagentStopRequest:
		input = map[string]any{
			"session_id":             hookSessionIdentifier(typed.SessionID, typed.ThreadID),
			"turn_id":                typed.TurnID,
			"transcript_path":        nullableStringValue(typed.TranscriptPath),
			"agent_transcript_path":  nullableStringValue(typed.AgentTranscriptPath),
			"cwd":                    typed.CWD,
			"hook_event_name":        "SubagentStop",
			"model":                  typed.Model,
			"permission_mode":        typed.PermissionMode,
			"stop_hook_active":       typed.StopHookActive,
			"agent_id":               typed.AgentID,
			"agent_type":             typed.AgentType,
			"last_assistant_message": nullableStringValue(typed.LastAssistantMessage),
		}
	case *HookPreToolUseRequest:
		input = map[string]any{
			"session_id":      typed.ThreadID,
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             hookInputCWD(typed.CWD, typed.ToolCWD),
			"hook_event_name": "PreToolUse",
			"model":           typed.Model,
			"permission_mode": typed.PermissionMode,
			"tool_name":       typed.ToolName,
			"tool_input":      typed.ToolInput,
			"tool_use_id":     typed.ToolUseID,
		}
		if typed.ParentToolUseID != "" {
			input["parent_tool_use_id"] = typed.ParentToolUseID
			input["workspace_cwd"] = typed.CWD
		}
		if typed.ReviewOnly {
			input["review_only"] = true
		}
		if typed.ToolTargetIsRemote != nil {
			input["tool_target_is_remote"] = *typed.ToolTargetIsRemote
		}
		addSubagentHookInput(input, typed.Subagent)
	case *HookPermissionRequestRequest:
		input = map[string]any{
			"session_id":      typed.ThreadID,
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             hookInputCWD(typed.CWD, typed.ToolCWD),
			"hook_event_name": "PermissionRequest",
			"model":           typed.Model,
			"permission_mode": typed.PermissionMode,
			"tool_name":       typed.ToolName,
			"tool_input":      typed.ToolInput,
		}
		addSubagentHookInput(input, typed.Subagent)
	case *HookPostToolUseRequest:
		input = map[string]any{
			"session_id":      typed.ThreadID,
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             hookInputCWD(typed.CWD, typed.ToolCWD),
			"hook_event_name": "PostToolUse",
			"model":           typed.Model,
			"permission_mode": typed.PermissionMode,
			"tool_name":       typed.ToolName,
			"tool_input":      typed.ToolInput,
			"tool_use_id":     typed.ToolUseID,
			"tool_response":   typed.ToolResponse,
		}
		if typed.ParentToolUseID != "" {
			input["parent_tool_use_id"] = typed.ParentToolUseID
			input["workspace_cwd"] = typed.CWD
		}
		if typed.ToolTargetIsRemote != nil {
			input["tool_target_is_remote"] = *typed.ToolTargetIsRemote
		}
		addSubagentHookInput(input, typed.Subagent)
	case *HookPreCompactRequest:
		input = map[string]any{
			"session_id":      typed.ThreadID,
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             typed.CWD,
			"hook_event_name": "PreCompact",
			"model":           typed.Model,
			"trigger":         typed.Trigger,
		}
		addSubagentHookInput(input, typed.Subagent)
	case *HookPostCompactRequest:
		input = map[string]any{
			"session_id":      typed.ThreadID,
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             typed.CWD,
			"hook_event_name": "PostCompact",
			"model":           typed.Model,
			"trigger":         typed.Trigger,
		}
		addSubagentHookInput(input, typed.Subagent)
	case *HookUserPromptSubmitRequest:
		input = map[string]any{
			"session_id":      typed.ThreadID,
			"turn_id":         typed.TurnID,
			"transcript_path": nullableStringValue(typed.TranscriptPath),
			"cwd":             typed.CWD,
			"hook_event_name": "UserPromptSubmit",
			"model":           typed.Model,
			"permission_mode": typed.PermissionMode,
			"prompt":          typed.Prompt,
		}
		addSubagentHookInput(input, typed.Subagent)
	default:
		return "", fmt.Errorf("%w: unsupported hook request type %T", ErrInvalidHook, request)
	}
	return hookInputJSON(input)
}

// hookInputCWD reports a local tool's own execution directory when the tool
// supplied one, and the host working directory otherwise (Rust #57198/#57203).
// Hook processes still run in the host directory.
func hookInputCWD(hostCWD string, toolCWD *string) string {
	if toolCWD != nil && strings.TrimSpace(*toolCWD) != "" {
		return *toolCWD
	}
	return hostCWD
}

func toolMatcherInputs(toolName string, aliases []string) []string {
	out := make([]string, 0, 1+len(aliases))
	out = append(out, toolName)
	out = append(out, aliases...)
	return out
}
