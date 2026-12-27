package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
)

func TestOversizedReplyRecoversLateNumericIDLikeRust(t *testing.T) {
	payload := []byte(`{"jsonrpc":"2.0","id":1,"result":{"text":"` + strings.Repeat("a", 4096) + `"}}` + "\n")
	const limit = 1024
	reader := bufio.NewReader(bytes.NewReader(payload))
	data, oversized, err := readMCPStdioFrame(reader, limit)
	if err != nil {
		t.Fatalf("readMCPStdioFrame() error = %v", err)
	}
	if data != nil || oversized == nil {
		t.Fatalf("data=%q oversized=%v, want drained oversized reply", string(data), oversized)
	}
	if len(oversized.envelope) > maxOversizedMCPEnvelopeBytes {
		t.Fatalf("envelope retained %d bytes, want bounded", len(oversized.envelope))
	}
	line, err := oversized.intoErrorLine(limit)
	if err != nil {
		t.Fatalf("intoErrorLine() error = %v", err)
	}
	var response stdioRPCResponse
	if err := json.Unmarshal(line, &response); err != nil {
		t.Fatalf("error line unmarshal: %v (%s)", err, line)
	}
	if !response.idPresent || !response.idNumeric || response.ID != 1 {
		t.Fatalf("id = %d present=%t numeric=%t, want 1", response.ID, response.idPresent, response.idNumeric)
	}
	if response.Error == nil || response.Error.Code != mcpJSONRPCInternalErrorCode {
		t.Fatalf("error = %#v, want internal error", response.Error)
	}
	if !strings.Contains(response.Error.Message, "was discarded") || !strings.Contains(response.Error.Message, "may already have completed its action") {
		t.Fatalf("message = %q", response.Error.Message)
	}
}

func TestOversizedReplyRecoversLateStringIDAfterNestedPayloadLikeRust(t *testing.T) {
	line := `{"jsonrpc":"2.0","error":{"code":-32603,"data":{"id":1},"message":"` +
		strings.Repeat("a", 4096) + `"},"x-vendor-extension":{"method":"ping","id":3},"id":"late"}`
	reply, err := newOversizedReply([]byte(line))
	if err != nil {
		t.Fatalf("newOversizedReply() error = %v", err)
	}
	output, err := reply.intoErrorLine(8 * 1024 * 1024)
	if err != nil {
		t.Fatalf("intoErrorLine() error = %v", err)
	}
	var body struct {
		ID    json.RawMessage `json:"id"`
		Error struct {
			Code    int64  `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(output, &body); err != nil {
		t.Fatalf("unmarshal error line: %v (%s)", err, output)
	}
	if string(body.ID) != `"late"` {
		t.Fatalf("id = %q, want %q", string(body.ID), `"late"`)
	}
	if !strings.Contains(body.Error.Message, "8 MiB") {
		t.Fatalf("message = %q, want MiB limit", body.Error.Message)
	}
}

func TestOversizedReplyChunkedDrainKeepsSurroundingRepliesLikeRust(t *testing.T) {
	first := `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"
	big := `{"jsonrpc":"2.0","id":2,"result":{"text":"` + strings.Repeat("a", 8192) + `"}}` + "\n"
	last := `{"jsonrpc":"2.0","id":3,"result":{}}` + "\n"
	// Feed the bytes in tiny fragments through a reader that returns partial
	// buffers, like a pipe delivering one oversized response across chunks.
	reader := bufio.NewReader(&chunkedReader{data: []byte(first + big + last), chunk: 97})
	collect := func() ([]string, bool) {
		var lines []string
		for i := 0; i < 3; i++ {
			data, oversized, err := readMCPStdioFrame(reader, 1024)
			if err != nil {
				t.Fatalf("readMCPStdioFrame() error = %v", err)
			}
			if oversized != nil {
				line, recoverErr := oversized.intoErrorLine(1024)
				if recoverErr != nil {
					t.Fatalf("intoErrorLine() error = %v", recoverErr)
				}
				data = line
			}
			lines = append(lines, strings.TrimSpace(string(data)))
		}
		return lines, true
	}
	lines, ok := collect()
	if !ok || len(lines) != 3 {
		t.Fatalf("lines = %#v", lines)
	}
	if !strings.Contains(lines[0], `"id":1`) || !strings.Contains(lines[0], `"result":{}`) {
		t.Fatalf("first = %s", lines[0])
	}
	if !strings.Contains(lines[1], `"id":2`) || !strings.Contains(lines[1], `"code":-32603`) {
		t.Fatalf("second = %s, want per-call error", lines[1])
	}
	if !strings.Contains(lines[2], `"id":3`) || !strings.Contains(lines[2], `"result":{}`) {
		t.Fatalf("third = %s", lines[2])
	}
}

// chunkedReader returns at most chunk bytes per Read call.
type chunkedReader struct {
	data  []byte
	chunk int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > c.chunk {
		n = c.chunk
	}
	if n > len(c.data) {
		n = len(c.data)
	}
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func TestOversizedReplyAmbiguousResponsesAreRejectedLikeRust(t *testing.T) {
	cases := []string{
		`{"jsonrpc":"2.0","id":1,"result":{"text":"discard"},"id":2}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","result":{}}`,
		`{"jsonrpc":"2.0","id":1,"error":{},"\u006dethod":null}`,
		`["2.0",1,{"text":"this is not a response"}]`,
		`{"jsonrpc":"2.0","id":1,"error":{},"result":{}}`,
		`{"jsonrpc":"1.0","id":1,"error":{}}`,
		`{"jsonrpc":"2.0","id":null,"error":{}}`,
		`{"jsonrpc":"2.0","id":1,"result":null}`,
		`{"jsonrpc":"2.0","id":1}`,
	}
	for _, line := range cases {
		reply, err := newOversizedReply([]byte(line))
		if err != nil {
			// A malformed envelope like the positional array may already be
			// rejected while scanning.
			continue
		}
		if _, err := reply.intoErrorLine(1024); err == nil {
			t.Fatalf("intoErrorLine(%s) = nil error, want rejection", line)
		}
	}
}

func TestOversizedReplyDrainBudgetAndDepthAreBoundedLikeRust(t *testing.T) {
	reply := &oversizedReply{remaining: 4}
	if err := reply.push([]byte("12345")); err == nil {
		t.Fatal("drain budget was not enforced")
	}
	deep := strings.Repeat("[", maxOversizedMCPDepth+1) + strings.Repeat("]", maxOversizedMCPDepth+1)
	if _, err := newOversizedReply([]byte(deep)); err == nil {
		t.Fatal("nesting depth was not bounded")
	}
	hugeEnvelope := `{"jsonrpc":"2.0","` + strings.Repeat("k", maxOversizedMCPEnvelopeBytes) + `":1,"id":1,"result":{}}`
	if _, err := newOversizedReply([]byte(hugeEnvelope)); err == nil {
		t.Fatal("retained envelope was not bounded")
	}
}

func TestOversizedReplyContentLengthBodyIsRecoveredLikeRust(t *testing.T) {
	body := `{"jsonrpc":"2.0","id":7,"result":{"text":"` + strings.Repeat("a", 2048) + `"}}`
	input := "Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body + `{"jsonrpc":"2.0","id":8,"result":{}}` + "\n"
	reader := bufio.NewReader(strings.NewReader(input))
	data, oversized, err := readMCPStdioFrame(reader, 512)
	if err != nil {
		t.Fatalf("readMCPStdioFrame() error = %v", err)
	}
	if data != nil || oversized == nil {
		t.Fatalf("want drained Content-Length body, got data=%q oversized=%v", string(data), oversized)
	}
	line, err := oversized.intoErrorLine(512)
	if err != nil {
		t.Fatalf("intoErrorLine() error = %v", err)
	}
	var response stdioRPCResponse
	if err := json.Unmarshal(line, &response); err != nil || response.ID != 7 {
		t.Fatalf("response = %#v err=%v", response, err)
	}
	// A following normal reply must still be readable and in order.
	nextData, nextOversized, err := readMCPStdioFrame(reader, 512)
	if err != nil || nextOversized != nil {
		t.Fatalf("following frame err=%v oversized=%v, want normal reply", err, nextOversized)
	}
	var next stdioRPCResponse
	if err := json.Unmarshal(nextData, &next); err != nil || next.ID != 8 {
		t.Fatalf("following response = %#v err=%v", next, err)
	}
}
