package app

import (
	"context"
	"testing"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/appserver"
	historycell "codex_go/tui/history_cell"
	codextea "codex_go/tui/tea"
)

func TestRemoteCommandExecutionApprovalCarriesPlainCommandMetadataLikeRust(t *testing.T) {
	command := "printf demo"
	params := &appserver.CommandExecutionRequestApprovalParams{
		Kind:     appserver.ExecApprovalKindCommand,
		ThreadID: "thread-1",
		TurnID:   "turn-1",
		ItemID:   "call-remote",
		Command:  &command,
	}
	messages := make(chan bubbletea.Msg, 8)
	brokers := newRemoteTUIBrokers()
	client := &remoteAppServerTUIClient{brokers: brokers, messages: messages}
	result := make(chan *appserver.CommandExecutionRequestApprovalResponse, 1)
	go func() {
		response, _ := client.commandExecutionApproval(context.Background(), params, "request-1")
		result <- response
	}()

	var request codextea.ApprovalRequestMsg
	for {
		message := <-messages
		if typed, ok := message.(codextea.ApprovalRequestMsg); ok {
			request = typed
			break
		}
	}
	if request.CallID != "call-remote" || !request.CommandApproval || request.SandboxDenialRetry {
		t.Fatalf("remote plain command request = %#v", request)
	}
	brokers.respond(codextea.ModalResponse{
		ID:                 request.ID,
		Kind:               codextea.ModalKindApproval,
		OptionID:           "cancel",
		CommandCallID:      "call-remote",
		HasCommandRow:      true,
		SandboxDenialRetry: false,
	})
	select {
	case response := <-result:
		if response == nil || response.Decision != appserver.CommandExecutionApprovalCancel {
			t.Fatalf("remote plain command response = %#v", response)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("plain command approval did not return")
	}
	var decision codextea.ApprovalDecisionMsg
	for {
		message := <-messages
		if typed, ok := message.(codextea.ApprovalDecisionMsg); ok {
			decision = typed
			break
		}
	}
	if decision.CallID != "call-remote" || !decision.HasCommandRow || decision.SandboxDenialRetry || decision.Decision != historycell.ReviewAbort {
		t.Fatalf("remote plain command decision = %#v", decision)
	}
}

func TestRemoteCommandExecutionApprovalExcludesNonCommandRowsLikeRust(t *testing.T) {
	command := "printf demo"
	cases := []struct {
		name   string
		params *appserver.CommandExecutionRequestApprovalParams
		want   bool
	}{
		{name: "plain command", params: &appserver.CommandExecutionRequestApprovalParams{Kind: appserver.ExecApprovalKindCommand, Command: &command}, want: true},
		{name: "missing kind defaults to command", params: &appserver.CommandExecutionRequestApprovalParams{Command: &command}, want: true},
		{name: "network approval", params: &appserver.CommandExecutionRequestApprovalParams{Kind: appserver.ExecApprovalKindCommand, Command: &command, NetworkApprovalContext: map[string]any{"host": "api.example.com"}}, want: false},
		{name: "approval id", params: &appserver.CommandExecutionRequestApprovalParams{Kind: appserver.ExecApprovalKindCommand, Command: &command, ApprovalID: stringPtr("approval-1")}, want: false},
		{name: "write stdin", params: &appserver.CommandExecutionRequestApprovalParams{Kind: appserver.ExecApprovalKindWriteStdin, Command: &command}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := remoteCommandExecutionApprovalIsPlainCommand(tc.params); got != tc.want {
				t.Fatalf("remoteCommandExecutionApprovalIsPlainCommand() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRemoteSandboxRetryApprovalKeepsAttemptMetadataLikeRust(t *testing.T) {
	command := "printf demo"
	approvalID := "sandbox-retry:1"
	params := &appserver.CommandExecutionRequestApprovalParams{
		Kind:       appserver.ExecApprovalKindCommand,
		ThreadID:   "thread-1",
		TurnID:     "turn-1",
		ItemID:     "call-retry",
		Command:    &command,
		ApprovalID: &approvalID,
	}
	messages := make(chan bubbletea.Msg, 8)
	brokers := newRemoteTUIBrokers()
	client := &remoteAppServerTUIClient{brokers: brokers, messages: messages}
	result := make(chan *appserver.CommandExecutionRequestApprovalResponse, 1)
	go func() {
		response, _ := client.commandExecutionApproval(context.Background(), params, "request-retry")
		result <- response
	}()

	var request codextea.ApprovalRequestMsg
	for {
		message := <-messages
		if typed, ok := message.(codextea.ApprovalRequestMsg); ok {
			request = typed
			break
		}
	}
	if request.CallID != "call-retry" || request.CommandApproval || !request.SandboxDenialRetry {
		t.Fatalf("remote sandbox retry request = %#v", request)
	}
	brokers.respond(codextea.ModalResponse{
		ID:                 request.ID,
		Kind:               codextea.ModalKindApproval,
		OptionID:           "cancel",
		CommandCallID:      "call-retry",
		HasCommandRow:      true,
		SandboxDenialRetry: true,
	})
	select {
	case response := <-result:
		if response == nil || response.Decision != appserver.CommandExecutionApprovalCancel {
			t.Fatalf("remote sandbox retry response = %#v", response)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sandbox retry approval did not return")
	}
	var decision codextea.ApprovalDecisionMsg
	for {
		message := <-messages
		if typed, ok := message.(codextea.ApprovalDecisionMsg); ok {
			decision = typed
			break
		}
	}
	if decision.CallID != "call-retry" || !decision.SandboxDenialRetry || decision.Decision != historycell.ReviewAbort {
		t.Fatalf("remote sandbox retry decision = %#v", decision)
	}
}
