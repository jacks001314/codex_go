package parity

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// codeModeProtoExtensions are the only additions Go may carry on top of the
// upstream code-mode proto snapshot: the go_package option it needs to generate
// bindings, and the framed JSON transport that lets a Go host serve the same
// protocol over gRPC. Everything else must match upstream byte for byte, so a
// stale snapshot fails here instead of hiding a missing message or field.
var codeModeProtoExtensions = []string{
	"option go_package = \"codex_go/codemode/grpc/codemodev1\";\n\n",
	"  // Generic framing transport: carries the code-mode IPC JSON framing over a\n" +
		"  // single bidirectional gRPC stream. Used when a host exposes the same\n" +
		"  // protocol over gRPC instead of WebSocket or stdio.\n" +
		"  rpc Transport(stream FramedMessage) returns (stream FramedMessage);\n\n",
	"// FramedMessage carries one code-mode IPC framing payload (JSON) over the\n" +
		"// generic Transport stream.\n" +
		"message FramedMessage {\n" +
		"  bytes payload = 1;\n" +
		"}\n\n",
}

// TestRustCodeModeProtoSnapshotMatchesGo pins the vendored code-mode proto to
// the upstream snapshot it was synced from. The audit that produced this gate
// found the snapshot missing ToolCallSucceeded.result_format and the
// ToolResultFormat enum from Rust #63540, which silently disabled the per-call
// MCP result tag on the typed protocol.
func TestRustCodeModeProtoSnapshotMatchesGo(t *testing.T) {
	rustRoot := rustSnapshotRoot(t)
	rustPath := filepath.Join(rustRoot, "code-mode-protocol", "src", "grpc", "codex.code_mode.v1.proto")
	goPath := filepath.Join("..", "codemode", "grpc", "codex.code_mode.v1.proto")
	rustData, err := os.ReadFile(rustPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", rustPath, err)
	}
	goData, err := os.ReadFile(goPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", goPath, err)
	}
	want := string(bytes.ReplaceAll(rustData, []byte("\r\n"), []byte("\n")))
	got := string(bytes.ReplaceAll(goData, []byte("\r\n"), []byte("\n")))
	for _, extension := range codeModeProtoExtensions {
		if !strings.Contains(got, extension) {
			t.Fatalf("vendored proto lost the documented Go-only extension:\n%s", extension)
		}
		got = strings.Replace(got, extension, "", 1)
	}
	if got != want {
		t.Fatalf("vendored code-mode proto differs from the upstream snapshot:\n%s", firstProtoDifference(want, got))
	}
}

// firstProtoDifference reports the first differing line so a drift failure
// points at the message or field that went stale.
func firstProtoDifference(want, got string) string {
	wantLines := strings.Split(want, "\n")
	gotLines := strings.Split(got, "\n")
	for index := 0; index < len(wantLines) && index < len(gotLines); index++ {
		if wantLines[index] != gotLines[index] {
			return "line " + strconv.Itoa(index+1) + ":\n- rust: " + wantLines[index] + "\n+ go:   " + gotLines[index]
		}
	}
	if len(wantLines) != len(gotLines) {
		return "line counts differ: rust " + strconv.Itoa(len(wantLines)) + ", go " + strconv.Itoa(len(gotLines))
	}
	return "no line difference found"
}
