package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrMCPRemote = errors.New("mcp remote error")

type mcpDiscoveryFallbackError struct {
	Discovery error
}

func (e *mcpDiscoveryFallbackError) Error() string {
	if e == nil || e.Discovery == nil {
		return "MCP discovery requires legacy fallback"
	}
	return e.Discovery.Error()
}

func (e *mcpDiscoveryFallbackError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Discovery
}

type mcpLegacyFallbackError struct {
	Discovery error
	Fallback  error
}

func (e *mcpLegacyFallbackError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("legacy MCP initialize failed after discovery fallback: %v; discovery error: %v", e.Fallback, e.Discovery)
}

func (e *mcpLegacyFallbackError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{e.Fallback, e.Discovery}
}

type mcpModernVersionOfferError struct {
	Cause error
}

func (e *mcpModernVersionOfferError) Error() string {
	if e == nil || e.Cause == nil {
		return "MCP server offered a modern protocol version"
	}
	return e.Cause.Error()
}

func (e *mcpModernVersionOfferError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type MCPRemoteError struct {
	Method  string          `json:"method,omitempty"`
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *MCPRemoteError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Message) != "" {
		return fmt.Sprintf("MCP %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("MCP %d", e.Code)
}

func (e *MCPRemoteError) Unwrap() error {
	return ErrMCPRemote
}

func (e *MCPRemoteError) JSONRPCErrorData() map[string]any {
	if e == nil {
		return nil
	}
	data := map[string]any{
		"type": "mcp_remote_error",
		"code": e.Code,
	}
	if method := strings.TrimSpace(e.Method); method != "" {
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

// RPCErrorCode exposes the numeric JSON-RPC error code for span telemetry
// (Rust #62833 records `rpc.jsonrpc.error_code` and nothing else from the
// remote error).
func (e *MCPRemoteError) RPCErrorCode() (int64, bool) {
	if e == nil {
		return 0, false
	}
	return e.Code, true
}

func newMCPRemoteError(method string, rpcErr *stdioRPCError) error {
	if rpcErr == nil {
		return nil
	}
	return &MCPRemoteError{
		Method:  strings.TrimSpace(method),
		Code:    rpcErr.Code,
		Message: rpcErr.Message,
		Data:    append(json.RawMessage(nil), rpcErr.Data...),
	}
}
