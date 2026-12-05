package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// decodeMCPResponseID accepts the numeric JSON-RPC IDs Codex emits and the
// decimal string form used by some gateways (Rust #65753 matches_response_id).
func decodeMCPResponseID(raw json.RawMessage) (int64, bool, bool, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, false, false, nil
	}
	var number int64
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, false, false, err
		}
		parsed, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return 0, true, false, nil
		}
		return parsed, true, true, nil
	}
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, false, false, fmt.Errorf("invalid MCP JSON-RPC response id: %w", err)
	}
	return number, true, true, nil
}

func (r *httpRPCResponse) UnmarshalJSON(data []byte) error {
	var decoded struct {
		JSONRPC string           `json:"jsonrpc"`
		ID      json.RawMessage  `json:"id"`
		Result  *json.RawMessage `json:"result,omitempty"`
		Error   *stdioRPCError   `json:"error,omitempty"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	id, present, numeric, err := decodeMCPResponseID(decoded.ID)
	if err != nil {
		return err
	}
	*r = httpRPCResponse{
		JSONRPC:   decoded.JSONRPC,
		ID:        id,
		Result:    decoded.Result,
		Error:     decoded.Error,
		idPresent: present,
		idNumeric: numeric,
	}
	return nil
}

func (r *httpRPCResponse) matchesID(id int64) bool {
	return r != nil && r.idPresent && r.idNumeric && r.ID == id
}

func (r *stdioRPCResponse) UnmarshalJSON(data []byte) error {
	var decoded struct {
		JSONRPC string           `json:"jsonrpc"`
		ID      json.RawMessage  `json:"id"`
		Result  *json.RawMessage `json:"result,omitempty"`
		Error   *stdioRPCError   `json:"error,omitempty"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	id, present, numeric, err := decodeMCPResponseID(decoded.ID)
	if err != nil {
		return err
	}
	*r = stdioRPCResponse{
		JSONRPC:   decoded.JSONRPC,
		ID:        id,
		Result:    decoded.Result,
		Error:     decoded.Error,
		idPresent: present,
		idNumeric: numeric,
	}
	return nil
}

func (r *stdioRPCResponse) matchesID(id int64) bool {
	return r != nil && r.idPresent && r.idNumeric && r.ID == id
}
