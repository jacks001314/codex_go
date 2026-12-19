package tool

import "testing"

// TestOutputHookResponseUsesLogResultLikeRust covers Rust #69032: post-tool
// hooks receive the log result, never the model-facing plaintext of a hosted
// history or notes result.
func TestOutputHookResponseUsesLogResultLikeRust(t *testing.T) {
	encrypted := &Output{
		Success:   true,
		Body:      `{"content":"private text"}`,
		Data:      map[string]any{"result": "private text"},
		LogResult: &LogResult{Value: map[string]any{"encrypted_output": "enc_payload"}},
	}
	response, ok := outputHookResponse(encrypted).(map[string]any)
	if !ok || response["encrypted_output"] != "enc_payload" {
		t.Fatalf("hook response = %#v, want the encrypted log result", outputHookResponse(encrypted))
	}
	if _, leaked := response["content"]; leaked {
		t.Fatalf("hook response leaked model-facing plaintext: %#v", response)
	}

	// A plaintext result reports null to hooks (Rust #69032).
	plain := &Output{Success: true, Body: `{"content":"private text"}`, LogResult: &LogResult{}}
	if got := outputHookResponse(plain); got != nil {
		t.Fatalf("plaintext hook response = %#v, want nil", got)
	}

	// Outputs without a LogResult keep the existing hook payload.
	legacy := &Output{Success: true, Data: map[string]any{"ok": true}}
	if got, ok := outputHookResponse(legacy).(map[string]any); !ok || got["ok"] != true {
		t.Fatalf("legacy hook response = %#v", outputHookResponse(legacy))
	}
}

func TestLogResultStringLikeRust(t *testing.T) {
	if got := (&LogResult{}).String(); got != "null" {
		t.Fatalf("empty log result = %q, want null", got)
	}
	if got := (&LogResult{Value: map[string]any{"encrypted_output": "enc_payload"}}).String(); got != `{"encrypted_output":"enc_payload"}` {
		t.Fatalf("encrypted log result = %q", got)
	}
	if got := (*LogResult)(nil).String(); got != "" {
		t.Fatalf("nil log result = %q, want empty", got)
	}
	if got := (&LogResult{Value: make(chan int)}).String(); got != "null" {
		t.Fatalf("unencodable log result = %q, want null", got)
	}
}
