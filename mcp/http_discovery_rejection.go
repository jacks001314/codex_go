package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

type mcpHTTPRejectionKind uint8

const (
	mcpHTTPRejectionPlain mcpHTTPRejectionKind = iota
	mcpHTTPRejectionRPCError
	mcpHTTPRejectionUnexpectedRPC
)

type mcpHTTPRPCRejection struct {
	Error     *stdioRPCError
	rawID     json.RawMessage
	id        int64
	idPresent bool
	idNumeric bool
}

func (r *mcpHTTPRPCRejection) matchesID(id int64) bool {
	return r != nil && r.idPresent && r.idNumeric && r.id == id
}

func (r *mcpHTTPRPCRejection) hasNullID() bool {
	if r == nil {
		return false
	}
	raw := bytes.TrimSpace(r.rawID)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

func (r *mcpHTTPRPCRejection) hasServerErrorID() bool {
	if r == nil {
		return false
	}
	var value string
	return json.Unmarshal(r.rawID, &value) == nil && value == "server-error"
}

// classifyMCPHTTPRejection mirrors Rust's HTTP rejection classifier. A valid
// JSON-RPC error is kept distinct from ordinary gateway JSON, while malformed
// or non-error RPC payloads can never authorize a protocol downgrade.
func classifyMCPHTTPRejection(status int, body []byte) (mcpHTTPRejectionKind, *mcpHTTPRPCRejection) {
	var envelope struct {
		JSONRPC json.RawMessage `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Method  json.RawMessage `json:"method"`
		Error   *stdioRPCError  `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Error != nil && validMCPJSONRPCErrorBody(body) {
		id, present, numeric, err := decodeMCPResponseID(envelope.ID)
		if err == nil {
			return mcpHTTPRejectionRPCError, &mcpHTTPRPCRejection{
				Error:     envelope.Error,
				rawID:     envelope.ID,
				id:        id,
				idPresent: present,
				idNumeric: numeric,
			}
		}
		return mcpHTTPRejectionUnexpectedRPC, nil
	}

	var value any
	if err := json.Unmarshal(body, &value); err == nil {
		if mcpJSONLooksLikeRPC(value, status) {
			return mcpHTTPRejectionUnexpectedRPC, nil
		}
		return mcpHTTPRejectionPlain, nil
	}
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if bytes.HasPrefix(trimmed, []byte("{")) ||
		(bytes.HasPrefix(trimmed, []byte("[")) && bytes.Contains(trimmed, []byte("{"))) {
		return mcpHTTPRejectionUnexpectedRPC, nil
	}
	return mcpHTTPRejectionPlain, nil
}

func validMCPJSONRPCErrorBody(body []byte) bool {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) != nil {
		return false
	}
	rawError, ok := envelope["error"]
	if !ok {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(rawError, &fields) != nil {
		return false
	}
	var code int64
	if json.Unmarshal(fields["code"], &code) != nil {
		return false
	}
	var message string
	return json.Unmarshal(fields["message"], &message) == nil
}

func mcpJSONLooksLikeRPC(value any, status int) bool {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			if mcpJSONLooksLikeRPC(item, status) {
				return true
			}
		}
		return false
	case map[string]any:
		if _, ok := value["jsonrpc"]; ok {
			return true
		}
		if _, ok := value["result"]; ok {
			return true
		}
		if _, ok := value["method"]; ok {
			return true
		}
		errorValue, ok := value["error"].(map[string]any)
		if !ok {
			return false
		}
		code, ok := errorValue["code"].(float64)
		if !ok {
			return false
		}
		_, hasID := value["id"]
		return hasID || int(code) != status
	default:
		return false
	}
}

func mcpHTTPBodyPreview(body []byte) string {
	const limit = 8192
	body = bytes.TrimSpace(body)
	if len(body) <= limit {
		return string(body)
	}
	boundary := limit
	for boundary > 0 && !utf8.RuneStart(body[boundary]) {
		boundary--
	}
	return fmt.Sprintf("%s... (truncated %d bytes)", body[:boundary], len(body)-boundary)
}
