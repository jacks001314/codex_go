package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// MCPTasksExtensionID is the SEP-2663 Tasks extension identifier.
	MCPTasksExtensionID = "io.modelcontextprotocol/tasks"
	// MCPToolCallEventMaxBytes mirrors Rust DEFAULT_OUTPUT_BYTES_CAP for
	// task progress messages. Overlong messages use middle truncation.
	MCPToolCallEventMaxBytes     = 1 << 20
	mcpTaskPollFallbackMin       = time.Second
	mcpTaskPollFallbackMax       = 30 * time.Second
	mcpTaskPollRetryDelayCount   = 2
	mcpTaskDefaultRequestTimeout = 300 * time.Second
)

var mcpTaskPollRetryDelays = [mcpTaskPollRetryDelayCount]time.Duration{250 * time.Millisecond, time.Second}

type mcpTaskStatus string

const (
	mcpTaskStatusWorking       mcpTaskStatus = "working"
	mcpTaskStatusInputRequired mcpTaskStatus = "input_required"
	mcpTaskStatusCompleted     mcpTaskStatus = "completed"
	mcpTaskStatusFailed        mcpTaskStatus = "failed"
	mcpTaskStatusCancelled     mcpTaskStatus = "cancelled"
)

type mcpTask struct {
	TaskID         string
	Status         mcpTaskStatus
	StatusMessage  string
	CreatedAt      string
	LastUpdatedAt  string
	TTLMs          *uint64
	PollIntervalMS *uint64
}

type mcpTaskInputRequest struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type mcpDetailedTask struct {
	Task          mcpTask
	InputRequests map[string]mcpTaskInputRequest
	Result        json.RawMessage
	Error         json.RawMessage
}

type mcpTaskPayload struct {
	ResultType     string                         `json:"resultType"`
	TaskID         *string                        `json:"taskId"`
	Status         mcpTaskStatus                  `json:"status"`
	StatusMessage  string                         `json:"statusMessage"`
	CreatedAt      *string                        `json:"createdAt"`
	LastUpdatedAt  *string                        `json:"lastUpdatedAt"`
	TTLMs          *uint64                        `json:"ttlMs"`
	PollIntervalMS *uint64                        `json:"pollIntervalMs"`
	InputRequests  map[string]mcpTaskInputRequest `json:"inputRequests"`
	Result         json.RawMessage                `json:"result"`
	Error          json.RawMessage                `json:"error"`
}

func (p mcpTaskPayload) task() (mcpTask, error) {
	if p.TaskID == nil || strings.TrimSpace(*p.TaskID) == "" {
		return mcpTask{}, errors.New("MCP task response is missing taskId")
	}
	if p.CreatedAt == nil || p.LastUpdatedAt == nil {
		return mcpTask{}, errors.New("MCP task response is missing timestamps")
	}
	if p.Status == "" {
		return mcpTask{}, errors.New("MCP task response is missing status")
	}
	return mcpTask{
		TaskID:         *p.TaskID,
		Status:         p.Status,
		StatusMessage:  p.StatusMessage,
		CreatedAt:      *p.CreatedAt,
		LastUpdatedAt:  *p.LastUpdatedAt,
		TTLMs:          p.TTLMs,
		PollIntervalMS: p.PollIntervalMS,
	}, nil
}

func decodeMCPCreateTaskResult(raw json.RawMessage) (mcpTask, error) {
	var p mcpTaskPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return mcpTask{}, err
	}
	if p.ResultType != "task" {
		return mcpTask{}, errors.New("invalid MCP create task result")
	}
	t, err := p.task()
	if err != nil {
		return mcpTask{}, errors.New("invalid MCP create task result")
	}
	return t, nil
}

func (p mcpTaskPayload) detailed() (mcpDetailedTask, error) {
	// GetTaskResult.result_type is an open ResultType in Rust: absent defaults
	// to "complete", known values are retained, and unknown strings are accepted.
	// Only CreateTaskResult rejects a non-"task" discriminator.
	t, err := p.task()
	if err != nil {
		return mcpDetailedTask{}, err
	}
	d := mcpDetailedTask{Task: t}
	switch t.Status {
	case mcpTaskStatusWorking, mcpTaskStatusCancelled:
		return d, nil
	case mcpTaskStatusInputRequired:
		if len(p.InputRequests) == 0 {
			return mcpDetailedTask{}, errors.New("task with status \"input_required\" is missing `inputRequests`")
		}
		d.InputRequests = p.InputRequests
		return d, nil
	case mcpTaskStatusCompleted:
		trimmed := bytes.TrimSpace(p.Result)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return mcpDetailedTask{}, errors.New("task with status \"completed\" is missing `result`")
		}
		if trimmed[0] != '{' {
			return mcpDetailedTask{}, errors.New("MCP task result must be a JSON object")
		}
		d.Result = append(json.RawMessage(nil), trimmed...)
		return d, nil
	case mcpTaskStatusFailed:
		trimmed := bytes.TrimSpace(p.Error)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return mcpDetailedTask{}, errors.New("task with status \"failed\" is missing `error`")
		}
		if trimmed[0] != '{' {
			return mcpDetailedTask{}, errors.New("MCP task error must be a JSON object")
		}
		d.Error = append(json.RawMessage(nil), trimmed...)
		return d, nil
	default:
		return mcpDetailedTask{}, errors.New("unsupported MCP task status")
	}
}

func mcpServerSupportsTasks(capabilities json.RawMessage) bool {
	if len(bytes.TrimSpace(capabilities)) == 0 {
		return false
	}
	var parsed struct {
		Extensions map[string]json.RawMessage `json:"extensions"`
	}
	if json.Unmarshal(capabilities, &parsed) != nil {
		return false
	}
	_, ok := parsed.Extensions[MCPTasksExtensionID]
	return ok
}

type mcpPollSchedule struct {
	serverMS *uint64
	fallback time.Duration
}

func (s *mcpPollSchedule) nextDelay(task *mcpTask, elapsed time.Duration) time.Duration {
	if task != nil && task.PollIntervalMS != nil {
		v := *task.PollIntervalMS
		s.serverMS = &v
	}
	if s.serverMS != nil {
		ms := *s.serverMS
		if ms == 0 {
			ms = 100
		}
		return time.Duration(ms) * time.Millisecond
	}
	s.fallback *= 2
	if s.fallback < mcpTaskPollFallbackMin {
		s.fallback = mcpTaskPollFallbackMin
	}
	if s.fallback > mcpTaskPollFallbackMax {
		s.fallback = mcpTaskPollFallbackMax
	}
	if task != nil && task.TTLMs != nil {
		ttl := time.Duration(*task.TTLMs) * time.Millisecond
		remaining := ttl - elapsed
		if remaining > 0 && remaining <= s.fallback {
			return remaining / 2
		}
	}
	return s.fallback
}

type mcpTaskProgressKey struct {
	status  mcpTaskStatus
	message string
}

type mcpTaskProgressTracker struct {
	handler  MCPProgressHandler
	previous *mcpTaskProgressKey
}

func (p *mcpTaskProgressTracker) report(ctx context.Context, notification *MCPProgressNotification, task *mcpTask) {
	if p == nil || p.handler == nil || task == nil {
		return
	}
	var fallback string
	switch task.Status {
	case mcpTaskStatusWorking:
		fallback = "Working"
	case mcpTaskStatusInputRequired:
		fallback = "Waiting for input"
	default:
		return
	}
	message := task.StatusMessage
	if strings.TrimSpace(message) == "" {
		if p.previous != nil && p.previous.status == task.Status {
			return
		}
		message = fallback
	} else if p.previous != nil && p.previous.status == task.Status && p.previous.message == message {
		return
	}
	p.previous = &mcpTaskProgressKey{status: task.Status, message: message}
	clone := &MCPProgressNotification{}
	if notification != nil {
		*clone = *notification
	}
	clone.Message = truncateMCPTaskProgressMessage(message)
	clone.TaskProgress = true
	p.handler.HandleMCPProgress(ctx, clone)
}

func truncateMCPTaskProgressMessage(message string) string {
	const marker = "…truncated…"
	if len(message) <= MCPToolCallEventMaxBytes {
		return message
	}
	contentBudget := MCPToolCallEventMaxBytes - len(marker)
	if contentBudget < 0 {
		return message[:utf8PrefixBoundary(message, MCPToolCallEventMaxBytes)]
	}
	left := contentBudget / 2
	right := contentBudget - left
	prefixEnd := utf8PrefixBoundary(message, left)
	suffixStart := utf8SuffixBoundary(message, len(message)-right)
	if suffixStart < prefixEnd {
		suffixStart = prefixEnd
	}
	return message[:prefixEnd] + marker + message[suffixStart:]
}

func utf8PrefixBoundary(s string, max int) int {
	if max >= len(s) {
		return len(s)
	}
	if max <= 0 {
		return 0
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return max
}

func utf8SuffixBoundary(s string, start int) int {
	if start <= 0 {
		return 0
	}
	if start >= len(s) {
		return len(s)
	}
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return start
}

// mcpClientFeaturesWithTasks returns a copy that advertises SEP-2663 Tasks.
func mcpClientFeaturesWithTasks(features mcpClientFeatures, tasks bool) mcpClientFeatures {
	features.Tasks = tasks
	return features
}

// mcpParamsWithTasksClientCapabilities adds the per-call client capabilities
// metadata used by task-capable requests while preserving caller metadata.
func mcpParamsWithTasksClientCapabilities(params any, features mcpClientFeatures) any {
	object, err := mcpParamsObject(params)
	if err != nil {
		return params
	}
	clone := cloneAnyMap(object)
	if clone == nil {
		clone = map[string]any{}
	}
	meta, _ := clone["_meta"].(map[string]any)
	meta = cloneAnyMap(meta)
	if meta == nil {
		meta = map[string]any{}
	}
	meta[mcpClientCapabilitiesMetadataKey] = mcpClientCapabilitiesForFeatures(mcpClientFeaturesWithTasks(features, true))
	clone["_meta"] = meta
	return clone
}

func mcpRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		d := time.Until(when)
		if d > 0 {
			return d
		}
	}
	return 0
}

func decodeRegularMCPToolResult(method string, raw json.RawMessage, out any) error {
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
