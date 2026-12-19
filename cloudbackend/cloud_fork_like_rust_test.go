package cloudbackend

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"codex_go/appserver"
	"codex_go/cloudclient"
)

// TestCloudForkAllocatesWithoutSelectingLikeRust mirrors Rust #69107: the fork
// operation sends the source thread and inclusive turn and returns the child
// ID without attaching to or replacing the current conversation.
func TestCloudForkAllocatesWithoutSelectingLikeRust(t *testing.T) {
	ctx := context.Background()
	var gotThread string
	var gotTurn *string
	attachCalls := 0
	fake := &fakeCloud{
		fork: func(_ context.Context, threadID string, lastTurnID *string) (string, error) {
			gotThread = threadID
			gotTurn = lastTurnID
			return "child-thread", nil
		},
		attach: func(context.Context, string) (<-chan cloudclient.Event, <-chan error, error) {
			attachCalls++
			return pendingStream()
		},
	}
	client := newTestClient(fake)
	client.active = &attachment{threadID: "thread-1", cancel: func() {}}

	lastTurn := "turn-1"
	child, err := client.ForkThread(ctx, "parent-thread", &lastTurn)
	if err != nil || child != "child-thread" {
		t.Fatalf("ForkThread() = %q, %v", child, err)
	}
	if gotThread != "parent-thread" || gotTurn == nil || *gotTurn != "turn-1" {
		t.Fatalf("fork request = %q, %v", gotThread, gotTurn)
	}
	if attachCalls != 0 {
		t.Fatalf("fork opened %d attachments, want none", attachCalls)
	}
	if client.active == nil || client.active.threadID != "thread-1" {
		t.Fatalf("fork replaced the active attachment: %#v", client.active)
	}
}

// TestCloudArchivedRejectionCarriesThreadDataLikeRust mirrors Rust
// connection_tests::prepared_resume_classifies_only_the_requested_archived_thread:
// only the archived conversation is reported with the structured rejection.
func TestCloudArchivedRejectionCarriesThreadDataLikeRust(t *testing.T) {
	ctx := context.Background()
	fake := &fakeCloud{activate: func(_ context.Context, threadID string) (*cloudclient.ThreadActivation, error) {
		if threadID == "a" {
			return nil, &cloudclient.MutationError{Kind: cloudclient.MutationThreadArchived, ThreadID: "a"}
		}
		return nil, &cloudclient.MutationError{Kind: cloudclient.MutationOutcomeUnknown, Err: cloudclient.ErrInvalidResponse}
	}}
	client := newTestClient(fake)

	params, _ := json.Marshal(appserver.ThreadResumeParams{ThreadID: "a", ExcludeTurns: true})
	_, rpcErr := client.handleRequest(ctx, appserver.MethodThreadResume, params, cloudclient.SubmissionStartIfIdle, false)
	if rpcErr == nil {
		t.Fatal("archived resume succeeded")
	}
	if rpcErr.Code != invalidRequestCode || rpcErr.Message != "Cloud conversation a is archived." {
		t.Fatalf("archived resume error = %#v", rpcErr)
	}
	if rpcErr.Data["errorType"] != "thread_archived" || rpcErr.Data["threadId"] != "a" {
		t.Fatalf("archived resume data = %#v", rpcErr.Data)
	}

	params, _ = json.Marshal(appserver.ThreadResumeParams{ThreadID: "b", ExcludeTurns: true})
	_, rpcErr = client.handleRequest(ctx, appserver.MethodThreadResume, params, cloudclient.SubmissionStartIfIdle, false)
	if rpcErr == nil || rpcErr.Code != internalErrorCode || rpcErr.Data != nil {
		t.Fatalf("other resume error = %#v", rpcErr)
	}
}

// TestCloudForkArchivedSourceReportsThreadDataLikeRust checks the fork path
// surfaces the same structured rejection as activation.
func TestCloudForkArchivedSourceReportsThreadDataLikeRust(t *testing.T) {
	fake := &fakeCloud{fork: func(context.Context, string, *string) (string, error) {
		return "", &cloudclient.MutationError{Kind: cloudclient.MutationThreadArchived, ThreadID: "a"}
	}}
	client := newTestClient(fake)
	child, err := client.ForkThread(context.Background(), "a", nil)
	if child != "" || err == nil {
		t.Fatalf("archived fork = %q, %v", child, err)
	}
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != invalidRequestCode ||
		rpcErr.Data["errorType"] != "thread_archived" || rpcErr.Data["threadId"] != "a" {
		t.Fatalf("archived fork error = %#v", err)
	}
}
