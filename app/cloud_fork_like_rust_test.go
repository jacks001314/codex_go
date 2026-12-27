package app

// Rust #69107: a Cloud conversation forks through Cloud's own allocation, opens
// only the child it returns, and reports the resume command when the created
// child cannot be opened.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"codex_go/appserverdaemon"
	"codex_go/cli"
	"codex_go/cloudbackend"
	"codex_go/cloudclient"
	codextea "codex_go/tui/tea"
)

const (
	cloudForkParentID = "019b7d6d-65cc-75b5-bf5b-74f249456a00"
	cloudForkChildID  = "019b7d6d-65cc-75b5-bf5b-74f249456a23"
)

// cloudForkTestBackend serves one Cloud requester over the shared prepared
// source fake and installs it for the interactive Cloud transport.
func cloudForkTestBackend(t *testing.T, source *preparedCloudSource) *cloudbackend.Client {
	t.Helper()
	backend := cloudbackend.Connect(context.Background(), source, nil)
	t.Cleanup(backend.Close)
	previous := openCloudTUIAppServerForSession
	openCloudTUIAppServerForSession = func(context.Context, *cli.RootOptions) (cloudAppServerRequester, error) {
		return backend, nil
	}
	t.Cleanup(func() { openCloudTUIAppServerForSession = previous })
	return backend
}

// cloudForkChildActivation describes an independent child of the parent.
func cloudForkChildActivation(parent string) func(string) (*cloudclient.ThreadActivation, error) {
	return func(threadID string) (*cloudclient.ThreadActivation, error) {
		if threadID != cloudForkChildID {
			return &cloudclient.ThreadActivation{
				Thread: cloudclient.ThreadSnapshot{ID: threadID, Status: map[string]any{"type": "idle"}},
			}, nil
		}
		forkedFrom := parent
		return &cloudclient.ThreadActivation{
			Thread: cloudclient.ThreadSnapshot{
				ID: threadID, ForkedFromID: &forkedFrom, Status: map[string]any{"type": "idle"},
			},
			Model:         "gpt-5",
			ModelProvider: "openai",
		}, nil
	}
}

func TestCloudForkOpensOnlyTheChildLikeRust(t *testing.T) {
	var gotParent string
	var gotLastTurn *string
	source := &preparedCloudSource{
		activate: cloudForkChildActivation(cloudForkParentID),
		fork: func(_ context.Context, threadID string, lastTurnID *string) (string, error) {
			gotParent = threadID
			gotLastTurn = lastTurnID
			return cloudForkChildID, nil
		},
	}
	cloudForkTestBackend(t, source)

	summary, err := interactiveRemoteCloudFork(context.Background(), appserverdaemon.NewCloudEndpoint(), cloudForkParentID)
	if err != nil {
		t.Fatalf("cloud fork: %v", err)
	}
	if gotParent != cloudForkParentID || gotLastTurn != nil {
		t.Fatalf("fork request = %q, %v", gotParent, gotLastTurn)
	}
	if summary == nil || summary.ThreadID != cloudForkChildID {
		t.Fatalf("fork summary = %#v, want the child conversation", summary)
	}
	if summary.ForkedFromID != cloudForkParentID {
		t.Fatalf("fork lineage = %q, want %q", summary.ForkedFromID, cloudForkParentID)
	}
}

func TestCloudForkRejectsAnInvalidChildIDLikeRust(t *testing.T) {
	for _, child := range []string{"", strings.ReplaceAll(cloudForkChildID, "-", ""), cloudForkParentID} {
		source := &preparedCloudSource{
			activate: cloudForkChildActivation(cloudForkParentID),
			fork: func(context.Context, string, *string) (string, error) {
				return child, nil
			},
		}
		cloudForkTestBackend(t, source)
		_, err := interactiveRemoteCloudFork(context.Background(), appserverdaemon.NewCloudEndpoint(), cloudForkParentID)
		if err == nil || err.Error() != "Cloud returned an invalid fork ID. Check your chats before retrying." {
			t.Fatalf("invalid fork ID %q error = %v", child, err)
		}
	}
}

func TestCloudForkReportsTheResumeCommandWhenTheChildCannotOpenLikeRust(t *testing.T) {
	offline := errors.New("offline")
	source := &preparedCloudSource{
		activate: func(string) (*cloudclient.ThreadActivation, error) {
			return nil, offline
		},
		fork: func(context.Context, string, *string) (string, error) {
			return cloudForkChildID, nil
		},
	}
	cloudForkTestBackend(t, source)
	_, err := interactiveRemoteCloudFork(context.Background(), appserverdaemon.NewCloudEndpoint(), cloudForkParentID)
	if err == nil {
		t.Fatal("the child attachment failure was accepted")
	}
	message := err.Error()
	first := strings.SplitN(message, "\n", 2)[0]
	want := "Fork created. To open it, run codex --cloud resume " + cloudForkChildID + "."
	if first != want {
		t.Fatalf("recovery line = %q, want %q", first, want)
	}
	if !strings.Contains(message, offline.Error()) {
		t.Fatalf("recovery error = %q, want the attachment failure", message)
	}
}

func TestCloudForkRejectsANonIndependentChildLikeRust(t *testing.T) {
	attached := cloudForkParentID
	source := &preparedCloudSource{
		activate: func(threadID string) (*cloudclient.ThreadActivation, error) {
			return &cloudclient.ThreadActivation{
				Thread: cloudclient.ThreadSnapshot{
					ID: threadID, AttachedToThreadID: &attached, Status: map[string]any{"type": "idle"},
				},
			}, nil
		},
		fork: func(context.Context, string, *string) (string, error) {
			return cloudForkChildID, nil
		},
	}
	cloudForkTestBackend(t, source)
	_, err := interactiveRemoteCloudFork(context.Background(), appserverdaemon.NewCloudEndpoint(), cloudForkParentID)
	if err == nil || !strings.Contains(err.Error(), "Cloud did not return an independent fork of "+cloudForkParentID+".") {
		t.Fatalf("non-independent fork error = %v", err)
	}
	if !strings.HasPrefix(err.Error(), "Fork created. To open it, run codex --cloud resume "+cloudForkChildID+".") {
		t.Fatalf("non-independent fork error = %q, want the resume command first", err.Error())
	}
}

// A safety-buffered retry forks at a turn cutoff, which Cloud cannot honour.
func TestCloudSafetyRetryForkRejectedLikeRust(t *testing.T) {
	command := interactiveRemoteSafetyBufferingRetryCommand(context.Background(), &cli.RootOptions{}, appserverdaemon.NewCloudEndpoint(), nil, cloudForkParentID, "turn-1", "gpt-5", "retry", false, newRemoteTUIBrokers())
	msg := command()
	started, ok := msg.(codextea.StreamStartedMsg)
	if !ok {
		t.Fatalf("message = %T, want StreamStartedMsg", msg)
	}
	text := ""
	for message := range started.Messages {
		if event, ok := message.(codextea.ThreadEventMsg); ok && event.Event.Error != nil {
			text = event.Event.Error.Message
		}
	}
	if text != cloudForkConfigurationUnsupportedMessage {
		t.Fatalf("safety retry error = %q, want %q", text, cloudForkConfigurationUnsupportedMessage)
	}
}
