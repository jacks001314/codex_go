package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

func decodeMCPTaskToolResult(raw json.RawMessage) (*MCPToolCallResponse, error) {
	return decodeMCPTaskToolResultFields(raw)
}

func validateMCPTaskAck(raw json.RawMessage) error {
	fields, ok := decodeMCPJSONObject(raw)
	if !ok {
		return fmt.Errorf("unexpected MCP task acknowledgement")
	}
	if len(fields) == 0 {
		return nil
	}
	for key := range fields {
		if key != "resultType" && key != "_meta" {
			return fmt.Errorf("unexpected MCP task acknowledgement")
		}
	}
	resultType, hasResultType := fields["resultType"]
	if !hasResultType {
		return fmt.Errorf("unexpected MCP task acknowledgement")
	}
	resultTypeText, ok := resultType.(string)
	if !ok || resultTypeText != "complete" {
		return fmt.Errorf("unexpected MCP task acknowledgement")
	}
	if meta, hasMeta := fields["_meta"]; hasMeta && meta != nil {
		if _, ok := meta.(map[string]any); !ok {
			return fmt.Errorf("unexpected MCP task acknowledgement")
		}
	}
	return nil
}

func validateMCPTaskResponse(raw json.RawMessage) error {
	fields, ok := decodeMCPJSONObject(raw)
	if !ok {
		return fmt.Errorf("unexpected MCP task response")
	}
	if resultType, ok := fields["resultType"]; ok {
		value, isString := resultType.(string)
		if !isString || value == "" {
			return fmt.Errorf("unexpected MCP task response")
		}
	}
	if meta, ok := fields["_meta"]; ok && meta != nil {
		if _, isObject := meta.(map[string]any); !isObject {
			return fmt.Errorf("unexpected MCP task response")
		}
	}
	return nil
}

func decodeMCPJSONObject(raw json.RawMessage) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return nil, false
	}
	return fields, true
}

type mcpTaskProtocolError struct {
	Code       int64
	Message    string
	Data       json.RawMessage
	JSONMethod string
}

// JSONRPCErrorMessage preserves the server-provided protocol message for
// app-server callers without exposing it through Error/GoString debug output.
func (e *mcpTaskProtocolError) JSONRPCErrorMessage() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func newMCPTaskProtocolError(code int64, message string, data ...json.RawMessage) error {
	out := &mcpTaskProtocolError{Code: code, Message: message}
	if len(data) > 0 {
		out.Data = append(json.RawMessage(nil), data[0]...)
	}
	return out
}

func (e *mcpTaskProtocolError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("MCP task request failed with code %d", e.Code)
}

func (e *mcpTaskProtocolError) RequestErrorCode() string { return "protocol_error" }

func (e *mcpTaskProtocolError) RPCErrorCode() (int64, bool) {
	if e == nil {
		return 0, false
	}
	return e.Code, true
}

// JSONRPCErrorData exposes the complete structured protocol error to
// app-server callers without putting message/data into debug/GoString output.
func (e *mcpTaskProtocolError) JSONRPCErrorData() map[string]any {
	if e == nil {
		return nil
	}
	data := map[string]any{
		"type": "mcp_remote_error",
		"code": e.Code,
	}
	if method := strings.TrimSpace(e.JSONMethod); method != "" {
		data["method"] = method
	}
	if message := strings.TrimSpace(e.Message); message != "" {
		data["message"] = message
	}
	if raw := bytes.TrimSpace(e.Data); len(raw) > 0 {
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			data["data"] = decoded
		} else {
			data["data"] = string(raw)
		}
	}
	return data
}

func (e *mcpTaskProtocolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrMCPRemote
}

func (e *mcpTaskProtocolError) GoString() string {
	if e == nil {
		return "MCP task protocol error"
	}
	return fmt.Sprintf("MCP task protocol error code %d", e.Code)
}

func (e *mcpTaskProtocolError) Format(state fmt.State, verb rune) {
	if state != nil && (verb == 'v' && state.Flag('#') || verb == 's' || verb == 'q') {
		_, _ = io.WriteString(state, e.GoString())
		return
	}
	if state != nil && (verb == 'v' || verb == 'x' || verb == 'X') {
		_, _ = io.WriteString(state, e.GoString())
		return
	}
	if state != nil {
		_, _ = io.WriteString(state, e.GoString())
	}
}

// mcpHTTPResponseTooLargeError is a terminal transport error. Rust's message
// is intentionally stable and safe to retain in debug output, while the body
// itself is never exposed.
type mcpHTTPResponseTooLargeError struct {
	Limit int64
	// TaskPoll keeps the historical task polling classification while the
	// ordinary request path maps to Rust's response_too_large category.
	TaskPoll bool
}

func (e *mcpHTTPResponseTooLargeError) Error() string {
	limit := int64(maxModernMCPMessageBytes)
	if e != nil && e.Limit > 0 {
		limit = e.Limit
	}
	return fmt.Sprintf("MCP response body exceeds %d bytes", limit)
}

func (e *mcpHTTPResponseTooLargeError) RequestErrorCode() string {
	if e != nil && e.TaskPoll {
		return "transport_error"
	}
	return "response_too_large"
}

func (e *mcpHTTPResponseTooLargeError) GoString() string {
	return e.Error()
}

func redactMCPTaskError(err error) error {
	if err == nil {
		return nil
	}
	var protocolErr *mcpTaskProtocolError
	if errors.As(err, &protocolErr) {
		return protocolErr
	}
	var remoteErr *MCPRemoteError
	if errors.As(err, &remoteErr) {
		protocolErr := &mcpTaskProtocolError{
			Code:       remoteErr.Code,
			Message:    remoteErr.Message,
			Data:       append(json.RawMessage(nil), remoteErr.Data...),
			JSONMethod: strings.TrimSpace(remoteErr.Method),
		}
		return protocolErr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &mcpRedactedTaskError{category: "request_timeout", message: "MCP task request timed out"}
	}
	if errors.Is(err, errMCPConnectionLeaseReleased) {
		return &mcpRedactedTaskError{category: "transport_closed", message: "MCP task connection closed"}
	}
	if errors.Is(err, context.Canceled) {
		return &mcpRedactedTaskError{category: "cancelled", message: "MCP task request cancelled"}
	}
	if errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		isMCPClosedTransportError(err) || errors.Is(err, errHTTPMCPClientShutDown) {
		return &mcpRedactedTaskError{category: "transport_closed", message: "MCP task connection closed"}
	}
	var tooLarge *mcpHTTPResponseTooLargeError
	if errors.As(err, &tooLarge) {
		return &mcpRedactedTaskError{category: "transport_error", message: tooLarge.Error(), safeMessage: tooLarge.Error()}
	}
	var statusErr *mcpHTTPStatusError
	if errors.As(err, &statusErr) {
		if statusErr.StatusCode == 403 {
			for _, challenge := range statusErr.WWWAuthenticate {
				if strings.Contains(strings.ToLower(challenge), "insufficient_scope") {
					return &mcpRedactedTaskError{category: "transport_error", err: err, message: "Insufficient scope", safeMessage: "Insufficient scope"}
				}
			}
		}
		return &mcpRedactedTaskError{category: "transport_error", err: err}
	}
	return &mcpRedactedTaskError{category: "transport_error", err: err}
}

type mcpRedactedTaskError struct {
	category    string
	err         error
	message     string
	safeMessage string
}

func (e *mcpRedactedTaskError) Error() string {
	if e == nil {
		return ""
	}
	if e.message != "" {
		return e.message
	}
	return "MCP task request failed"
}

func (e *mcpRedactedTaskError) RequestErrorCode() string {
	if e == nil {
		return ""
	}
	return e.category
}

func (e *mcpRedactedTaskError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func (e *mcpRedactedTaskError) GoString() string {
	if e == nil {
		return "MCP task request error"
	}
	if e.safeMessage != "" {
		return fmt.Sprintf("MCP task request error: %s", e.safeMessage)
	}
	return fmt.Sprintf("MCP task request error: %s", e.category)
}

func (e *mcpRedactedTaskError) Format(state fmt.State, verb rune) {
	if state != nil {
		_, _ = io.WriteString(state, e.GoString())
	}
}

// completeMCPToolResult mirrors Rust request_input::complete_tool_result for
// a final tools/call response: an empty result becomes a default contentless
// CallToolResult, a TaskAckResult keeps resultType and optional _meta, and a
// custom object with object _meta gets content=[] before CallToolResult
// validation. Other shapes are unexpected responses.
func completeMCPToolResult(raw json.RawMessage) (*MCPToolCallResponse, error) {
	if out, err := decodeMCPCallToolResult(raw, false); err == nil {
		return out, nil
	}
	fields, ok := decodeMCPJSONObject(raw)
	if !ok {
		return nil, fmt.Errorf("unexpected MCP tool result")
	}
	if len(fields) == 0 {
		return defaultMCPToolCallResult(), nil
	}
	if resultType, ok := fields["resultType"].(string); ok && resultType == "complete" {
		if _, hasContent := fields["content"]; !hasContent {
			if _, hasStructured := fields["structuredContent"]; !hasStructured {
				if _, hasIsError := fields["isError"]; !hasIsError {
					if err := validateMCPTaskAck(raw); err == nil {
						response := defaultMCPToolCallResult()
						response.ResultType = "complete"
						if meta, ok := fields["_meta"]; ok && meta != nil {
							response.Meta = meta
						}
						return response, nil
					}
				}
			}
		}
	}
	if meta, ok := fields["_meta"].(map[string]any); ok {
		_ = meta
		if content, exists := fields["content"]; !exists || content == nil {
			fields["content"] = []any{}
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			return nil, fmt.Errorf("unexpected MCP tool result")
		}
		response, err := decodeMCPCallToolResult(encoded, true)
		if err != nil {
			return nil, fmt.Errorf("unexpected MCP tool result")
		}
		return response, nil
	}
	return nil, fmt.Errorf("unexpected MCP tool result")
}

func defaultMCPToolCallResult() *MCPToolCallResponse {
	return &MCPToolCallResponse{Content: []MCPToolCallContent{}}
}

// decodeMCPCallToolResult decodes a CallToolResult-shaped object. The
// taskShape flag permits the TaskPayload completion normalization already
// applied by the caller; rejectTaskShape gates task responses received on an
// unnegotiated connection.
func decodeMCPCallToolResult(raw json.RawMessage, allowTaskCompletionShape bool) (*MCPToolCallResponse, error) {
	fields, ok := decodeMCPJSONObject(raw)
	if !ok {
		return nil, fmt.Errorf("unexpected MCP tool result")
	}
	rtRaw, hasRT := fields["resultType"]
	resultType := ""
	if hasRT {
		value, isString := rtRaw.(string)
		if !isString {
			return nil, fmt.Errorf("unexpected MCP tool result")
		}
		resultType = value
		if resultType != "complete" {
			return nil, fmt.Errorf("unexpected MCP tool result")
		}
	}
	_, hasContent := fields["content"]
	_, hasStructured := fields["structuredContent"]
	_, hasIsError := fields["isError"]
	_, hasMeta := fields["_meta"]
	if !hasContent && !hasStructured && !hasIsError && !hasMeta {
		if len(fields) == 0 {
			return defaultMCPToolCallResult(), nil
		}
		return nil, fmt.Errorf("unexpected MCP tool result")
	}
	if hasContent {
		content, isArray := fields["content"].([]any)
		if !isArray {
			return nil, fmt.Errorf("unexpected MCP tool result")
		}
		_ = content
	}
	if hasIsError {
		if value, ok := fields["isError"]; ok && value != nil {
			if _, isBool := value.(bool); !isBool {
				return nil, fmt.Errorf("unexpected MCP tool result")
			}
		}
	}
	if hasMeta {
		if value, ok := fields["_meta"]; ok && value != nil {
			if _, isObject := value.(map[string]any); !isObject {
				return nil, fmt.Errorf("unexpected MCP tool result")
			}
		}
	}
	allowed := map[string]bool{"resultType": true, "content": true, "structuredContent": true, "isError": true, "_meta": true}
	filtered := map[string]any{}
	for key, value := range fields {
		if allowed[key] {
			filtered[key] = value
		}
	}
	if _, hasContent := filtered["content"]; !hasContent {
		filtered["content"] = []any{}
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return nil, fmt.Errorf("unexpected MCP tool result")
	}
	var response MCPToolCallResponse
	if err := json.Unmarshal(encoded, &response); err != nil {
		return nil, fmt.Errorf("unexpected MCP tool result")
	}
	if response.Content == nil {
		response.Content = []MCPToolCallContent{}
	}
	response.ResultType = resultType
	_ = allowTaskCompletionShape
	return &response, nil
}

func decodeMCPToolCallResultBytes(raw json.RawMessage, out any) error {
	if out == nil {
		return nil
	}
	if _, ok := out.(*MCPToolCallResponse); !ok {
		return json.Unmarshal(raw, out)
	}
	response, err := completeMCPToolResult(raw)
	if err != nil {
		return err
	}
	data, err := json.Marshal(response)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func decodeMCPTaskToolResultFields(raw json.RawMessage) (*MCPToolCallResponse, error) {
	fields, ok := decodeMCPJSONObject(raw)
	if !ok {
		return nil, fmt.Errorf("invalid MCP task tool result")
	}
	content, hasContent := fields["content"]
	contentNull := !hasContent || content == nil
	_, metaObject := fields["_meta"].(map[string]any)
	resultType, _ := fields["resultType"].(string)
	if contentNull && (len(fields) == 0 || metaObject ||
		(len(fields) == 1 && resultType == "complete")) {
		fields["content"] = []any{}
	}
	allowed := map[string]bool{"resultType": true, "content": true, "structuredContent": true, "isError": true, "_meta": true}
	for key := range fields {
		if !allowed[key] {
			delete(fields, key)
		}
	}
	if _, ok := fields["content"]; !ok {
		return nil, fmt.Errorf("invalid MCP task tool result")
	}
	if _, ok := fields["content"].([]any); !ok {
		return nil, fmt.Errorf("invalid MCP task tool result")
	}
	if value, ok := fields["isError"]; ok && value != nil {
		if _, isBool := value.(bool); !isBool {
			return nil, fmt.Errorf("invalid MCP task tool result")
		}
	}
	if value, ok := fields["_meta"]; ok && value != nil {
		if _, isObject := value.(map[string]any); !isObject {
			return nil, fmt.Errorf("invalid MCP task tool result")
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("invalid MCP task tool result")
	}
	var response MCPToolCallResponse
	if err := json.Unmarshal(encoded, &response); err != nil {
		return nil, fmt.Errorf("invalid MCP task tool result")
	}
	if response.Content == nil {
		response.Content = []MCPToolCallContent{}
	}
	response.ResultType = resultType
	return &response, nil
}
