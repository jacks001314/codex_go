package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
)

// mcpMethodNotFoundCode is JSON-RPC's MethodNotFound error code.
const mcpMethodNotFoundCode = -32601

// mcpUnadvertisedListingNotFound mirrors Rust #67359's rmcp 3.12 compatibility
// rule: a server may implement a listing without advertising the matching
// capability, so the client still asks. Only the first page of such an
// unadvertised listing treats MethodNotFound as an empty result, because a
// missing continuation cursor cannot come from a server that never listed.
func mcpUnadvertisedListingNotFound(err error, cursor *string, capabilities json.RawMessage, capability string) bool {
	if err == nil || cursor != nil {
		return false
	}
	var remoteErr *MCPRemoteError
	if !errors.As(err, &remoteErr) || remoteErr.Code != mcpMethodNotFoundCode {
		return false
	}
	return !mcpServerAdvertisesCapability(capabilities, capability)
}

// mcpServerAdvertisesCapability reports whether the initialize result declared
// the given capability. An absent or null entry means the server did not
// advertise it.
func mcpServerAdvertisesCapability(capabilities json.RawMessage, capability string) bool {
	if len(capabilities) == 0 {
		return false
	}
	var declared map[string]json.RawMessage
	if err := json.Unmarshal(capabilities, &declared); err != nil {
		return false
	}
	value, ok := declared[capability]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) > 0 && string(trimmed) != "null"
}
