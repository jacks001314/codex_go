package historynotes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex_go/tool"
)

// TestHistoryNotesCodeModeOutputLikeRust covers Rust #69018: a Code Mode cell
// reads the structured backend result and its image attachments, the
// model-facing output and the logged result keep no history content, backend
// errors reach the cell, and encrypted results are rejected.
func TestHistoryNotesCodeModeOutputLikeRust(t *testing.T) {
	codeMode := &Backend{CodeModeOnly: true}

	t.Run("structured results and attachments reach the cell only", func(t *testing.T) {
		output, err := codeMode.ToolOutput(json.RawMessage(`{"content":"snippet","images":[{"data":"cG5n","mime_type":"image/png","detail":"original"}]}`))
		if err != nil {
			t.Fatalf("ToolOutput() error = %v", err)
		}
		if !output.Success {
			t.Fatalf("output.Success = false, want true")
		}
		if output.Body != "[history result]" {
			t.Fatalf("model-facing body = %q, want %q", output.Body, "[history result]")
		}
		if output.LogResult == nil || output.LogResult.String() != "null" {
			t.Fatalf("logged result = %v, want %q", output.LogResult, "null")
		}
		if strings.Contains(output.Body, "snippet") || strings.Contains(output.LogResult.String(), "cG5n") {
			t.Fatalf("history content leaked into the model output or log: %#v", output)
		}
		if output.Data["content"] != "snippet" {
			t.Fatalf("structured result = %#v, want the cell's content field", output.Data)
		}
		if _, ok := output.Data["images"]; ok {
			t.Fatalf("structured result kept the raw images key: %#v", output.Data)
		}
		attachments, ok := output.Data["attachments"].([]map[string]any)
		if !ok || len(attachments) != 1 {
			t.Fatalf("attachments = %#v, want one converted image", output.Data["attachments"])
		}
		if attachments[0]["type"] != "input_image" || attachments[0]["image_url"] != "data:image/png;base64,cG5n" || attachments[0]["detail"] != "original" {
			t.Fatalf("attachment = %#v, want the inline data URL and detail", attachments[0])
		}
	})

	t.Run("empty attachments are omitted", func(t *testing.T) {
		output, err := codeMode.ToolOutput(json.RawMessage(`{"content":"snippet","images":[]}`))
		if err != nil {
			t.Fatalf("ToolOutput() error = %v", err)
		}
		if _, ok := output.Data["attachments"]; ok {
			t.Fatalf("attachments = %#v, want the key omitted for empty images", output.Data["attachments"])
		}
	})

	t.Run("encrypted results are rejected", func(t *testing.T) {
		if _, err := codeMode.ToolOutput(json.RawMessage(`{"encrypted_output":"opaque"}`)); err == nil {
			t.Fatal("encrypted result reached the cell")
		}
	})

	t.Run("backend errors reach the cell", func(t *testing.T) {
		_, err := codeMode.ToolOutput(json.RawMessage(`{"error":"Invalid path. Remove duplicate or trailing slashes."}`))
		if err == nil || !strings.Contains(err.Error(), "Invalid path") {
			t.Fatalf("error = %v, want the backend's message", err)
		}
	})

	t.Run("non-object results are rejected", func(t *testing.T) {
		for _, raw := range []json.RawMessage{json.RawMessage(`null`), json.RawMessage(`"text"`), json.RawMessage(`[]`)} {
			if _, err := codeMode.ToolOutput(raw); err == nil {
				t.Fatalf("result %s reached the cell", string(raw))
			}
		}
	})

	t.Run("direct results stay unchanged", func(t *testing.T) {
		output, err := (&Backend{}).ToolOutput(json.RawMessage(`{"content":"snippet"}`))
		if err != nil {
			t.Fatalf("ToolOutput() error = %v", err)
		}
		if output.Body != `{"content":"snippet"}` {
			t.Fatalf("model-facing body = %q, want the direct result", output.Body)
		}
		if _, ok := output.Data["attachments"]; ok {
			t.Fatalf("direct output = %#v, want no Code Mode attachments", output.Data)
		}
		if output.LogResult == nil || output.LogResult.String() != "null" {
			t.Fatalf("plaintext direct result logged = %v, want null", output.LogResult)
		}
	})
}

// TestHistoryNotesExposureFollowsModelOptInLikeRust covers Rust #69018: the
// tools stay on the direct surface by default and move to Code Mode only when
// the step model opts in.
func TestHistoryNotesExposureFollowsModelOptInLikeRust(t *testing.T) {
	if got := (&Backend{}).Exposure(); got != tool.ExposureDirectModelOnly {
		t.Fatalf("default exposure = %q, want %q", got, tool.ExposureDirectModelOnly)
	}
	if got := (&Backend{CodeModeOnly: true}).Exposure(); got != tool.ExposureCodeModeOnly {
		t.Fatalf("opt-in exposure = %q, want %q", got, tool.ExposureCodeModeOnly)
	}
	for _, executor := range Tools(&Backend{}, "session-1", "root") {
		spec := executor.Spec()
		if spec.Exposure != tool.ExposureDirectModelOnly {
			t.Fatalf("tool %s exposure = %q, want %q", spec.Name.Key(), spec.Exposure, tool.ExposureDirectModelOnly)
		}
	}
	for _, executor := range Tools(&Backend{CodeModeOnly: true}, "session-1", "root") {
		spec := executor.Spec()
		if spec.Exposure != tool.ExposureCodeModeOnly {
			t.Fatalf("tool %s exposure = %q, want %q", spec.Name.Key(), spec.Exposure, tool.ExposureCodeModeOnly)
		}
	}
}

// TestHistoryNotesPerCallModeCheckLikeRust covers Rust #69018: a Code Mode cell
// can outlive the step that advertised the tools, so the current call source
// decides whether the call is available.
func TestHistoryNotesPerCallModeCheckLikeRust(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"windows":[]}`))
	}))
	defer server.Close()
	call := func(t *testing.T, backend *Backend, source string) error {
		t.Helper()
		executor := NewToolExecutor(HistoryListWindows, backend, "session-1", "root")
		_, err := executor.Execute(context.Background(), &tool.Invocation{
			CallID:   "call-1",
			ToolName: tool.NamespacedName("history", "list_windows"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
			Source:   source,
		})
		return err
	}
	direct := &Backend{BaseURL: server.URL, HTTPDoer: server.Client().Do}
	codeMode := &Backend{BaseURL: server.URL, HTTPDoer: server.Client().Do, CodeModeOnly: true}

	if err := call(t, direct, ""); err != nil {
		t.Fatalf("direct call error = %v, want success", err)
	}
	if err := call(t, direct, tool.InvocationSourceCodeMode); err == nil || !strings.Contains(err.Error(), "unavailable in the current tool mode") {
		t.Fatalf("nested Code Mode call on a direct backend = %v, want the mode error", err)
	}
	if err := call(t, codeMode, tool.InvocationSourceCodeMode); err != nil {
		t.Fatalf("nested Code Mode call error = %v, want success", err)
	}
	if err := call(t, codeMode, ""); err == nil || !strings.Contains(err.Error(), "unavailable in the current tool mode") {
		t.Fatalf("direct call on a Code Mode backend = %v, want the mode error", err)
	}
}

// TestHistoryNotesEncryptedArgumentsPlainInCodeModeLikeRust covers Rust #69018:
// Responses encrypts these arguments only on direct calls.
func TestHistoryNotesEncryptedArgumentsPlainInCodeModeLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name     string
		codeMode bool
		want     bool
	}{
		{name: "direct", codeMode: false, want: true},
		{name: "code mode", codeMode: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get(encryptedToolArgumentsHeader) == "true"; got != tc.want {
					t.Fatalf("encrypted-arguments header present = %v, want %v", got, tc.want)
				}
				_, _ = w.Write([]byte(`{"results":[]}`))
			}))
			defer server.Close()
			backend := &Backend{BaseURL: server.URL, HTTPDoer: server.Client().Do, CodeModeOnly: tc.codeMode}
			if _, err := backend.Call(context.Background(), "alpha/history/v2/search_contents", "session-1", "root", map[string]any{"query": "fixture"}); err != nil {
				t.Fatalf("Call() error = %v", err)
			}
		})
	}
}
