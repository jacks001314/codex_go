package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"codex_go/appserver"
)

// Rust parity: codex-rs/tui/src/app_server_session/fs_preview_tests.rs (#61887).

type previewStubRequest struct {
	Method string
	Params json.RawMessage
}

type previewStubTransport struct {
	mu       sync.Mutex
	queue    [][]byte
	requests []previewStubRequest
	handler  func(method string, params json.RawMessage) (any, string)
	codes    map[string]int
}

func (s *previewStubTransport) read(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil, io.EOF
	}
	frame := s.queue[0]
	s.queue = s.queue[1:]
	return frame, nil
}

func (s *previewStubTransport) write(_ context.Context, data []byte) error {
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(data, &request); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, previewStubRequest{Method: request.Method, Params: request.Params})
	frame := map[string]any{"jsonrpc": "2.0", "id": request.ID}
	result, message := s.handler(request.Method, request.Params)
	if message != "" {
		code := -32000
		if override, ok := s.codes[request.Method]; ok {
			code = override
		}
		frame["error"] = map[string]any{"code": code, "message": message}
	} else {
		frame["result"] = result
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	s.queue = append(s.queue, encoded)
	return nil
}

func (s *previewStubTransport) close() {}

func (s *previewStubTransport) calls(method string) []previewStubRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]previewStubRequest, 0, len(s.requests))
	for _, request := range s.requests {
		if request.Method == method {
			out = append(out, request)
		}
	}
	return out
}

func newPreviewStubClient(handler func(method string, params json.RawMessage) (any, string)) (*remoteAppServerTUIClient, *previewStubTransport) {
	transport := &previewStubTransport{handler: handler}
	return &remoteAppServerTUIClient{transport: transport}, transport
}

func previewThreadResult(cwd string) map[string]any {
	environments := []any{}
	if cwd != "" {
		environments = append(environments, map[string]any{"environmentId": "local", "cwd": cwd})
	}
	return map[string]any{"thread": map[string]any{"id": "thread-source", "environments": environments}}
}

func previewFileResult(data []byte) map[string]any {
	return map[string]any{"dataBase64": base64.StdEncoding.EncodeToString(data)}
}

// previewMetadataResult is the fs/getMetadata answer for stubs whose size is
// irrelevant: it stays under the remote preview budget (Rust #65022).
func previewMetadataResult() map[string]any {
	return map[string]any{"isFile": true, "sizeBytes": 1}
}

func TestRemotePreviewResolvesRelativePathAndReadsDocumentLikeRust(t *testing.T) {
	client, transport := newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
		switch method {
		case string(appserver.MethodThreadRead):
			return previewThreadResult("/workspace/repo"), ""
		case string(appserver.MethodFSGetMetadata):
			return previewMetadataResult(), ""
		case string(appserver.MethodFSReadFile):
			return previewFileResult([]byte("hello\nworld\t!")), ""
		}
		return nil, "unexpected method " + method
	})
	ctx := context.Background()
	resolved, err := resolveRemoteThreadFile(ctx, client, "thread-source", "docs/note.md")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if resolved != "/workspace/repo/docs/note.md" {
		t.Fatalf("resolved = %q", resolved)
	}
	text, err := readRemoteDocumentText(ctx, client, "thread-source", "docs/note.md", resolved)
	if err != nil {
		t.Fatalf("read document: %v", err)
	}
	if text != "hello\nworld\t!" {
		t.Fatalf("text = %q", text)
	}
	reads := transport.calls(string(appserver.MethodThreadRead))
	if len(reads) != 3 {
		t.Fatalf("thread/read calls = %d, want resolve plus two workspace checks", len(reads))
	}
	var params appserver.ThreadReadParams
	if err := json.Unmarshal(reads[0].Params, &params); err != nil {
		t.Fatalf("thread/read params: %v", err)
	}
	if params.ThreadID != "thread-source" || params.IncludeTurns {
		t.Fatalf("thread/read params = %+v, want metadata-only read of the source thread", params)
	}
	files := transport.calls(string(appserver.MethodFSReadFile))
	if len(files) != 1 {
		t.Fatalf("fs/readFile calls = %d", len(files))
	}
	// The app-server host validates the path against its own native absolute
	// rules, so decode the wire params without the client-side host check.
	var read struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(files[0].Params, &read); err != nil {
		t.Fatalf("fs/readFile params: %v", err)
	}
	if read.Path != resolved {
		t.Fatalf("fs/readFile path = %q, want %q", read.Path, resolved)
	}
}

func TestRemotePreviewReadsLargeTextLikeRust(t *testing.T) {
	large := strings.Repeat("preview line\n", 40_000)
	client, _ := newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
		switch method {
		case string(appserver.MethodThreadRead):
			return previewThreadResult("/workspace/repo"), ""
		case string(appserver.MethodFSGetMetadata):
			return previewMetadataResult(), ""
		case string(appserver.MethodFSReadFile):
			return previewFileResult([]byte(large)), ""
		}
		return nil, "unexpected method " + method
	})
	text, err := readRemoteDocumentText(context.Background(), client, "thread-source", "big.txt", "/workspace/repo/big.txt")
	if err != nil {
		t.Fatalf("read large document: %v", err)
	}
	if text != large {
		t.Fatalf("large document truncated: %d bytes", len(text))
	}
}

// TestRemotePreviewRejectsOversizedFilesBeforeReadingLikeRust mirrors Rust
// #65022 (fs_preview_tests.rs): the remote socket accepts 128 MiB messages, so
// a preview is rejected from its metadata before fs/readFile when the base64
// expansion cannot fit.
func TestRemotePreviewRejectsOversizedFilesBeforeReadingLikeRust(t *testing.T) {
	limit := uint64(maxRemotePreviewSocketBytes)
	tests := []struct {
		name      string
		size      uint64
		wantRead  bool
		wantLabel string
	}{
		{name: "image at the limit", size: limit, wantRead: true},
		{name: "oversized image", size: limit + 1, wantLabel: "96.0 MiB"},
		{name: "oversized text", size: 256 << 20, wantLabel: "256.0 MiB"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			client, transport := newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
				switch method {
				case string(appserver.MethodThreadRead):
					return previewThreadResult("/workspace/repo"), ""
				case string(appserver.MethodFSGetMetadata):
					size := testCase.size
					return map[string]any{"isFile": true, "sizeBytes": size}, ""
				case string(appserver.MethodFSReadFile):
					return previewFileResult([]byte("preview")), ""
				}
				return nil, "unexpected method " + method
			})
			_, err := readRemotePreviewFile(context.Background(), client, "thread-source", "docs/note.md", "/workspace/repo/docs/note.md")
			if testCase.wantRead {
				if err != nil {
					t.Fatalf("read at the limit: %v", err)
				}
				if len(transport.calls(string(appserver.MethodFSReadFile))) != 1 {
					t.Fatal("a preview at the limit must still read the file")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "This "+testCase.wantLabel+" file is too large to preview.") {
				t.Fatalf("error = %v, want the %s size rejection", err, testCase.wantLabel)
			}
			if len(transport.calls(string(appserver.MethodFSReadFile))) != 0 {
				t.Fatal("an oversized preview must be rejected before fs/readFile")
			}
			metadata := transport.calls(string(appserver.MethodFSGetMetadata))
			if len(metadata) != 1 {
				t.Fatalf("fs/getMetadata calls = %d", len(metadata))
			}
			// GetMetadataParams validates a host-absolute path on decode, so read
			// the wire field directly like the fs/readFile assertion above.
			var params struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(metadata[0].Params, &params); err != nil {
				t.Fatalf("fs/getMetadata params: %v", err)
			}
			if params.Path != "/workspace/repo/docs/note.md" {
				t.Fatalf("fs/getMetadata path = %q", params.Path)
			}
		})
	}
}

// TestRemotePreviewKeepsReadingWithoutMetadataSizeLikeRust covers the two
// compatibility fallbacks in Rust #65022: a server without fs/getMetadata and
// one that omits sizeBytes both keep the read.
func TestRemotePreviewKeepsReadingWithoutMetadataSizeLikeRust(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		handler func(json.RawMessage) (any, string)
	}{
		{
			name: "method not found",
			code: appserver.JSONRPCMethodNotFoundErrorCode,
			handler: func(json.RawMessage) (any, string) {
				return nil, "method not found"
			},
		},
		{
			name: "size omitted",
			handler: func(json.RawMessage) (any, string) {
				return map[string]any{"isFile": true}, ""
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			client, transport := newPreviewStubClient(func(method string, params json.RawMessage) (any, string) {
				switch method {
				case string(appserver.MethodThreadRead):
					return previewThreadResult("/workspace/repo"), ""
				case string(appserver.MethodFSGetMetadata):
					return testCase.handler(params)
				case string(appserver.MethodFSReadFile):
					return previewFileResult([]byte("preview")), ""
				}
				return nil, "unexpected method " + method
			})
			if testCase.code != 0 {
				transport.codes = map[string]int{string(appserver.MethodFSGetMetadata): testCase.code}
			}
			data, err := readRemotePreviewFile(context.Background(), client, "thread-source", "docs/note.md", "/workspace/repo/docs/note.md")
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if string(data) != "preview" {
				t.Fatalf("data = %q", data)
			}
			if len(transport.calls(string(appserver.MethodFSReadFile))) != 1 {
				t.Fatal("the compatibility fallback must keep reading the file")
			}
		})
	}
}

func TestRemotePreviewRejectsNonUTF8LikeRust(t *testing.T) {
	client, _ := newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
		switch method {
		case string(appserver.MethodThreadRead):
			return previewThreadResult("/workspace/repo"), ""
		case string(appserver.MethodFSGetMetadata):
			return previewMetadataResult(), ""
		case string(appserver.MethodFSReadFile):
			return previewFileResult([]byte{0xff, 0xfe, 0xfd}), ""
		}
		return nil, "unexpected method " + method
	})
	_, err := readRemoteDocumentText(context.Background(), client, "thread-source", "binary.png", "/workspace/repo/binary.png")
	if err == nil || !strings.Contains(err.Error(), "Not a UTF-8 text file") {
		t.Fatalf("error = %v, want the UTF-8 rejection", err)
	}
}

func TestRemotePreviewRejectsControlCharactersLikeRust(t *testing.T) {
	client, _ := newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
		switch method {
		case string(appserver.MethodThreadRead):
			return previewThreadResult("/workspace/repo"), ""
		case string(appserver.MethodFSGetMetadata):
			return previewMetadataResult(), ""
		case string(appserver.MethodFSReadFile):
			return previewFileResult([]byte("a\x00b")), ""
		}
		return nil, "unexpected method " + method
	})
	_, err := readRemoteDocumentText(context.Background(), client, "thread-source", "binary.bin", "/workspace/repo/binary.bin")
	if err == nil || !strings.Contains(err.Error(), "Not a text file") {
		t.Fatalf("error = %v, want the control-character rejection", err)
	}
}

func TestRemotePreviewRejectsWorkspaceChangeLikeRust(t *testing.T) {
	reads := 0
	client, _ := newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
		switch method {
		case string(appserver.MethodThreadRead):
			reads++
			if reads == 1 {
				return previewThreadResult("/workspace/repo"), ""
			}
			return previewThreadResult("/workspace/other"), ""
		case string(appserver.MethodFSGetMetadata):
			return previewMetadataResult(), ""
		case string(appserver.MethodFSReadFile):
			return previewFileResult([]byte("stale")), ""
		}
		return nil, "unexpected method " + method
	})
	_, err := readRemotePreviewFile(context.Background(), client, "thread-source", "docs/note.md", "/workspace/repo/docs/note.md")
	if err == nil || !strings.Contains(err.Error(), "Workspace changed") {
		t.Fatalf("error = %v, want the workspace-change rejection", err)
	}
}

func TestRemotePreviewRejectsWindowsHostLikeRust(t *testing.T) {
	client, transport := newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
		if method == string(appserver.MethodThreadRead) {
			return previewThreadResult(`C:\repo`), ""
		}
		return previewFileResult([]byte("x")), ""
	})
	resolved, err := resolveRemoteThreadFile(context.Background(), client, "thread-source", "docs/note.md")
	if err != nil {
		t.Fatalf("resolve on a Windows host: %v", err)
	}
	if resolved != "C:/repo/docs/note.md" {
		t.Fatalf("resolved = %q", resolved)
	}
	_, err = readRemotePreviewFile(context.Background(), client, "thread-source", "docs/note.md", resolved)
	if err == nil || !strings.Contains(err.Error(), "Windows hosts are unavailable") {
		t.Fatalf("error = %v, want the Windows-host rejection", err)
	}
	if len(transport.calls(string(appserver.MethodFSReadFile))) != 0 {
		t.Fatal("a Windows host must be rejected before any fs/readFile")
	}
}

func TestRemotePreviewRequiresWorkspaceAndHostPathLikeRust(t *testing.T) {
	client, _ := newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
		return previewThreadResult(""), ""
	})
	if _, err := resolveRemoteThreadFile(context.Background(), client, "thread-source", "note.md"); err == nil ||
		!strings.Contains(err.Error(), "require a workspace") {
		t.Fatalf("error = %v, want the missing-workspace rejection", err)
	}
	client, _ = newPreviewStubClient(func(method string, _ json.RawMessage) (any, string) {
		return previewThreadResult("/workspace/repo"), ""
	})
	if _, err := resolveRemoteThreadFile(context.Background(), client, "thread-source", "file://other-host/tmp/note.md"); err == nil ||
		!strings.Contains(err.Error(), "path on the app-server host") {
		t.Fatalf("error = %v, want the foreign-host rejection", err)
	}
}
