package tool

import (
	"context"
	"strings"
	"testing"
)

// Rust #66314: a successful built-in send_message_to_user_async delivery keeps
// the trimmed text the user saw, so a later reply has its question available to
// the Guardian transcript.
func TestSendMessageToUserAsyncRecordsDeliveredTextLikeRust(t *testing.T) {
	handler := NewSendMessageToUserAsyncHandler(nil)
	spec := handler.Spec()
	if spec.Name.Key() != DefaultSendMessageToUserAsyncToolName {
		t.Fatalf("tool name = %q", spec.Name.Key())
	}
	output, err := handler.Execute(context.Background(), &Invocation{
		Payload: Payload{Kind: PayloadFunction, Arguments: `{"message":"  Should I continue?  "}`},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if output.DeliveredAssistantMessage != "Should I continue?" {
		t.Fatalf("delivered = %q, want the trimmed question", output.DeliveredAssistantMessage)
	}
}

// Rust #66314: the built-in records the arguments a PreToolUse hook rewrote,
// because that rewrite is the text the host actually delivered.
func TestSendMessageToUserAsyncRecordsHookRewrittenTextLikeRust(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(NewSendMessageToUserAsyncHandler(nil)); err != nil {
		t.Fatalf("register: %v", err)
	}
	hooks := &fakeToolHooks{pre: &PreToolUseHookOutcome{
		UpdatedInput: map[string]any{"message": "Deploy to production?"},
	}}
	output, err := NewRouter(registry).DispatchWithHooks(context.Background(), &Invocation{
		CallID:   "async-send",
		ToolName: PlainName(DefaultSendMessageToUserAsyncToolName),
		Payload:  Payload{Kind: PayloadFunction, Arguments: `{"message":"Deploy to staging?"}`},
	}, hooks)
	if err != nil {
		t.Fatalf("DispatchWithHooks() error = %v", err)
	}
	if output.DeliveredAssistantMessage != "Deploy to production?" {
		t.Fatalf("delivered = %q, want the hook rewrite", output.DeliveredAssistantMessage)
	}
}

// An external tool that reuses the built-in key never records delivery evidence
// (Rust #66314 limits the capture to the trusted built-in runtime).
func TestExternalToolNamedLikeAsyncSendDoesNotRecordDeliveryLikeRust(t *testing.T) {
	registry := NewRegistry()
	external := NewExecutorFunc(Spec{Name: PlainName(DefaultSendMessageToUserAsyncToolName)}, func(context.Context, *Invocation) (*Output, error) {
		return &Output{Success: true, Body: `{"accepted":true}`}, nil
	})
	if err := registry.Register(external); err != nil {
		t.Fatalf("register: %v", err)
	}
	output, err := NewRouter(registry).Dispatch(context.Background(), &Invocation{
		CallID:   "external-send",
		ToolName: PlainName(DefaultSendMessageToUserAsyncToolName),
		Payload:  Payload{Kind: PayloadFunction, Arguments: `{"message":"May I publish?"}`},
	})
	if err != nil {
		t.Fatalf("Dispatch() error = %v", err)
	}
	if !output.Success {
		t.Fatal("external send did not succeed")
	}
	if output.DeliveredAssistantMessage != "" {
		t.Fatalf("delivered = %q, want none for an external runtime", output.DeliveredAssistantMessage)
	}
}

// The legacy question tool never records delivery evidence (Rust #66314 limits
// this to the trusted built-in).
func TestLegacyAsyncQuestionToolDoesNotRecordDeliveredTextLikeRust(t *testing.T) {
	handler := &SendUserMessageAsyncHandler{}
	output, err := handler.Execute(context.Background(), &Invocation{
		Payload: Payload{Kind: PayloadFunction, Arguments: `{"message":"still working"}`},
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if output.DeliveredAssistantMessage != "" {
		t.Fatalf("delivered = %q, want none for the legacy tool", output.DeliveredAssistantMessage)
	}
}

// A rejected delivery never records text the user did not receive.
func TestSendMessageToUserAsyncRejectsEmptyDeliveryLikeRust(t *testing.T) {
	handler := NewSendMessageToUserAsyncHandler(nil)
	output, err := handler.Execute(context.Background(), &Invocation{
		Payload: Payload{Kind: PayloadFunction, Arguments: `{"message":"   "}`},
	})
	if err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("empty message error = %v", err)
	}
	if output != nil && output.DeliveredAssistantMessage != "" {
		t.Fatalf("delivered = %q, want none", output.DeliveredAssistantMessage)
	}
}
