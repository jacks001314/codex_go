package exec

import (
	"fmt"

	"codex_go/model"
	"codex_go/protocol"
	"codex_go/tool"
	"codex_go/turn"
)

type execRawResponseItem struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Status    string `json:"status"`
}

type execRawCall struct {
	kind string
	id   string
}

type execRawToolAttempt struct {
	item    protocol.ThreadItem
	started bool
	settled bool
}

// execRawTools is protected by the event sink mutex. Keep insertion order so a
// turn ending before its tools finish can still report each attempt in order.
type execRawTools struct {
	calls map[execRawCall]*execRawToolAttempt
	order []*execRawToolAttempt
	typed map[string]bool
}

func (s *execEventSink) observeAgentItem(item model.AgentItem) error {
	return s.observeRawResponseItem(execRawResponseItem{
		ID: item.ID, Type: item.Type, CallID: item.CallID,
		Namespace: item.Namespace, Name: item.Name, Status: item.Status,
	})
}

func (s *execEventSink) observeRawResponseItem(raw execRawResponseItem) error {
	if s == nil || s.encoder == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kind, name := raw.Type, protocol.ExecToolName(raw.Namespace, raw.Name)
	codeMode := kind == "custom_tool_call" && (raw.Namespace == "" || raw.Namespace == "functions") && name == tool.CodeModeExecToolName
	switch kind {
	case "function_call", "custom_tool_call":
	case "function_call_output", "custom_tool_call_output", "tool_search_output":
		call := execRawCall{id: raw.CallID}
		switch kind {
		case "function_call_output":
			call.kind = "function_call"
		case "custom_tool_call_output":
			call.kind = "custom_tool_call"
		case "tool_search_output":
			call.kind = "tool_search_call"
		}
		if attempt := s.rawTools.calls[call]; attempt != nil && !attempt.settled {
			attempt.settled = true
			// A stored typed item (such as a dynamic call) can share the
			// result's item id while its invocation has a separate call id.
			if !attempt.started && call.kind != "tool_search_call" && s.rawTools.typed[raw.ID] {
				return s.err
			}
			return s.emitLocked(protocol.ItemCompleted(attempt.item), false)
		}
		return s.err
	case "tool_search_call":
		name = "tool_search"
	case "image_generation_call":
		return s.emitLocked(protocol.ItemCompleted(protocol.ExecToolCallItem(raw.ID, "image_generation")), false)
	case "local_shell_call":
		if raw.Status == "completed" {
			return s.emitLocked(protocol.ItemCompleted(protocol.ExecToolCallItem(raw.ID, "local_shell")), false)
		}
		if raw.CallID == "" {
			return s.emitLocked(protocol.ItemStarted(protocol.ExecToolCallItem(raw.ID, "local_shell")), false)
		}
		kind, name = "function_call", "local_shell"
	default:
		return s.err
	}
	if raw.CallID == "" {
		if kind == "tool_search_call" {
			return s.emitLocked(protocol.ItemCompleted(protocol.ExecToolCallItem(raw.ID, name)), false)
		}
		return s.err
	}
	call := execRawCall{kind: kind, id: raw.CallID}
	if s.rawTools.calls[call] != nil {
		return s.err
	}
	if !codeMode && kind != "tool_search_call" && s.rawTools.typed[raw.CallID] {
		return s.err
	}
	if s.rawTools.calls == nil {
		s.rawTools.calls = make(map[execRawCall]*execRawToolAttempt)
	}
	id := fmt.Sprintf("raw-tool-%s-%s", kind, raw.CallID)
	attempt := &execRawToolAttempt{item: protocol.ExecToolCallItem(id, name), started: codeMode}
	s.rawTools.calls[call] = attempt
	s.rawTools.order = append(s.rawTools.order, attempt)
	if codeMode {
		return s.emitLocked(protocol.ItemStarted(attempt.item), false)
	}
	return s.err
}

func (s *execEventSink) preferTypedTool(callID string) {
	if s == nil || s.encoder == nil || callID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.preferTypedToolLocked(callID)
}

func (s *execEventSink) preferTypedToolLocked(callID string) {
	if callID == "" {
		return
	}
	if s.rawTools.typed == nil {
		s.rawTools.typed = make(map[string]bool)
	}
	s.rawTools.typed[callID] = true
	for _, kind := range []string{"function_call", "custom_tool_call"} {
		if attempt := s.rawTools.calls[execRawCall{kind: kind, id: callID}]; attempt != nil && !attempt.started {
			attempt.settled = true
		}
	}
}

func (s *execEventSink) flushRawTools() error {
	if s == nil || s.encoder == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, attempt := range s.rawTools.order {
		if !attempt.started && !attempt.settled {
			if err := s.emitLocked(protocol.ItemStarted(attempt.item), false); err != nil {
				return err
			}
		}
	}
	s.rawTools = execRawTools{}
	return s.err
}

// completeLocalRawTool observes the same result kind the dispatcher publishes
// to model history. Local exec receives typed lifecycles before this result.
func (s *execEventSink) completeLocalRawTool(execution *turn.ToolExecutionResult) error {
	if s == nil || s.encoder == nil || execution.Invocation == nil || execution.Output == nil || execution.Aborted {
		return nil
	}
	result := execution.Response
	if result == nil {
		result = turn.ToolResponseFromOutput(execution.Invocation, execution.Output)
	}
	return s.observeRawResponseItem(execRawResponseItem{Type: result.Type, CallID: result.CallID})
}

func (s *execEventSink) emitLocalToolDetails(execution *turn.ToolExecutionResult) error {
	if s == nil || s.encoder == nil || execution.Invocation == nil {
		return nil
	}
	callID := execution.Invocation.CallID
	if isFileChangeExecution(execution) || isPlanUpdateExecution(execution) {
		s.preferTypedTool(callID)
	}
	if isExecImageGenerationInvocation(execution.Invocation) && execution.Output != nil {
		s.preferTypedTool(callID)
		item := protocol.ExecToolCallItem("image-generation-"+callID, "image_generation")
		if err := s.EmitJSONOnly(protocol.ItemStarted(item)); err != nil {
			return err
		}
		if err := s.EmitJSONOnly(protocol.ItemCompleted(item)); err != nil {
			return err
		}
	}
	if activity, ok := subAgentActivityProtocolItem(execution); ok {
		if activity.ActivityKind == "started" {
			// The dedicated spawn lifecycle already represents this call.
			s.preferTypedTool(callID)
		} else {
			s.preferTypedTool(callID)
			item := protocol.ExecSubAgentActivityItem(activity.ID, activity.ActivityKind)
			if err := s.EmitJSONOnly(protocol.ItemCompleted(item)); err != nil {
				return err
			}
		}
	}
	return s.completeLocalRawTool(execution)
}
