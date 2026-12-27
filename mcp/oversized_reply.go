package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Oversized MCP replies are drained without retaining their payload so a
// single response over the transport's message limit fails only the call that
// produced it (Rust #70628). The recovery bounds mirror the Rust
// `executor_process_transport::oversized_reply` module.
const (
	maxOversizedMCPReplyBytes    = 128 * 1024 * 1024
	maxOversizedMCPEnvelopeBytes = 8192
	maxOversizedMCPDepth         = 128
)

var errInvalidOversizedMCPReply = errors.New("cannot identify oversized MCP response")

// oversizedReply keeps only the top-level JSON-RPC fields of one rejected
// response. Nested objects and arrays collapse to their delimiters so a reply
// that places its ID after a multi-megabyte result can still be identified.
type oversizedReply struct {
	remaining int64
	envelope  []byte
	closers   []byte
	quoted    bool
	escaped   bool
}

func newOversizedReply(prefix []byte) (*oversizedReply, error) {
	reply := &oversizedReply{remaining: maxOversizedMCPReplyBytes}
	if err := reply.push(prefix); err != nil {
		return nil, err
	}
	return reply, nil
}

// push drains another slice of the oversized line. Bytes outside the top
// level, and inside nested strings, are dropped without being copied.
func (r *oversizedReply) push(data []byte) error {
	if int64(len(data)) > r.remaining {
		return errors.New("oversized MCP reply exceeded drain budget")
	}
	r.remaining -= int64(len(data))
	for len(data) > 0 {
		keep := len(r.closers) <= 1
		if !keep && r.quoted && !r.escaped {
			index := bytes.IndexAny(data, "\"\\")
			if index < 0 {
				return nil
			}
			if index > 0 {
				data = data[index:]
			}
		}
		value := data[0]
		data = data[1:]
		if r.quoted {
			if r.escaped {
				r.escaped = false
			} else if value == '\\' {
				r.escaped = true
			} else if value == '"' {
				r.quoted = false
			}
		} else {
			switch value {
			case '"':
				r.quoted = true
			case '{', '[':
				if len(r.closers) == maxOversizedMCPDepth {
					return errInvalidOversizedMCPReply
				}
				if value == '{' {
					r.closers = append(r.closers, '}')
				} else {
					r.closers = append(r.closers, ']')
				}
			case '}', ']':
				if len(r.closers) == 0 || r.closers[len(r.closers)-1] != value {
					return errInvalidOversizedMCPReply
				}
				r.closers = r.closers[:len(r.closers)-1]
				keep = len(r.closers) <= 1
			}
		}
		if keep {
			if len(r.envelope) == maxOversizedMCPEnvelopeBytes {
				return errInvalidOversizedMCPReply
			}
			r.envelope = append(r.envelope, value)
		}
	}
	return nil
}

type oversizedMCPErrorBody struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

type oversizedMCPErrorLine struct {
	JSONRPC string                `json:"jsonrpc"`
	ID      json.RawMessage       `json:"id"`
	Error   oversizedMCPErrorBody `json:"error"`
}

// intoErrorLine decodes the retained envelope and builds the JSON-RPC error
// line that is returned only to the call whose response was discarded.
func (r *oversizedReply) intoErrorLine(maxLineBytes int64) ([]byte, error) {
	raw := bytes.TrimSpace(r.envelope)
	// A JSON-RPC struct encoded as a positional array is not a response, even
	// if its second element looks like an ID.
	if len(raw) == 0 || raw[0] != '{' {
		return nil, errInvalidOversizedMCPReply
	}
	envelope, err := decodeOversizedMCPEnvelope(raw)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(oversizedMCPErrorLine{
		JSONRPC: "2.0",
		ID:      envelope.id,
		Error: oversizedMCPErrorBody{
			Code:    mcpJSONRPCInternalErrorCode,
			Message: oversizedMCPReplyMessage(maxLineBytes),
		},
	})
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func oversizedMCPReplyMessage(maxLineBytes int64) string {
	const suffix = " and was discarded. The tool may already have completed its action. Request less output."
	if maxLineBytes >= 1024*1024 {
		return fmt.Sprintf("MCP reply exceeded %d MiB%s", maxLineBytes/(1024*1024), suffix)
	}
	return fmt.Sprintf("MCP reply exceeded %d bytes%s", maxLineBytes, suffix)
}

type oversizedMCPEnvelope struct {
	id json.RawMessage
}

// decodeOversizedMCPEnvelope validates the outer JSON-RPC object strictly,
// matching rmcp's deserializer: the version is 2.0, the ID is a number or
// string, exactly one of `result`/`error` is an object, and no top-level
// `method` field is present (even null). Duplicate known fields are rejected
// just as serde rejects duplicate struct fields.
func decodeOversizedMCPEnvelope(raw []byte) (*oversizedMCPEnvelope, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, errInvalidOversizedMCPReply
	}
	seen := map[string]bool{}
	result := &oversizedMCPEnvelope{}
	versionOK := false
	bodyCount := 0
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, errInvalidOversizedMCPReply
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errInvalidOversizedMCPReply
		}
		switch key {
		case "jsonrpc":
			if seen[key] {
				return nil, errInvalidOversizedMCPReply
			}
			seen[key] = true
			var version string
			if err := decoder.Decode(&version); err != nil || version != "2.0" {
				return nil, errInvalidOversizedMCPReply
			}
			versionOK = true
		case "id":
			if seen[key] {
				return nil, errInvalidOversizedMCPReply
			}
			seen[key] = true
			if err := decoder.Decode(&result.id); err != nil || !isValidMCPRequestID(result.id) {
				return nil, errInvalidOversizedMCPReply
			}
		case "method":
			// A server request can reuse one of our pending call IDs.
			return nil, errInvalidOversizedMCPReply
		case "result", "error":
			if seen["result"] || seen["error"] {
				return nil, errInvalidOversizedMCPReply
			}
			seen[key] = true
			var body json.RawMessage
			if err := decoder.Decode(&body); err != nil {
				return nil, errInvalidOversizedMCPReply
			}
			trimmed := bytes.TrimSpace(body)
			if len(trimmed) == 0 || trimmed[0] != '{' {
				return nil, errInvalidOversizedMCPReply
			}
			bodyCount++
		default:
			var discard json.RawMessage
			if err := decoder.Decode(&discard); err != nil {
				return nil, errInvalidOversizedMCPReply
			}
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, errInvalidOversizedMCPReply
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errInvalidOversizedMCPReply
	}
	if !versionOK || len(result.id) == 0 || bodyCount != 1 {
		return nil, errInvalidOversizedMCPReply
	}
	return result, nil
}

func isValidMCPRequestID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if trimmed[0] == '"' {
		var text string
		return json.Unmarshal(trimmed, &text) == nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == 't' || trimmed[0] == 'f' {
		return false
	}
	var number int64
	return json.Unmarshal(trimmed, &number) == nil
}
