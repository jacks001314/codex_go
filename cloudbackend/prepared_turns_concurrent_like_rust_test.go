package cloudbackend

// Rust #65364: turn metadata for a prepared Cloud resume reads straight from
// the Cloud client, so it never queues behind the worker serving the item page,
// and a retiring scope cancels it.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/appserver"
	"codex_go/cloudclient"
)

func preparedTurnsSource(itemsStarted chan struct{}, itemsRelease chan struct{}) *fakeCloud {
	return &fakeCloud{
		activate: preparedActivation,
		attach: func(context.Context, string) (<-chan cloudclient.Event, <-chan error, error) {
			return make(chan cloudclient.Event), make(chan error), nil
		},
		listTurns: func(_ context.Context, request cloudclient.ListTurnsRequest) (cloudclient.HistoryPage[cloudclient.HistoryTurn], error) {
			return cloudclient.HistoryPage[cloudclient.HistoryTurn]{
				ThreadID: request.ThreadID,
				Data:     []cloudclient.HistoryTurn{{Summary: cloudclient.TurnSummary{ID: "turn-1", Status: cloudclient.TurnCompleted}}},
			}, nil
		},
		listItems: func(_ context.Context, request cloudclient.ListItemsRequest) (cloudclient.HistoryPage[cloudclient.HistoryItem], error) {
			close(itemsStarted)
			<-itemsRelease
			return cloudclient.HistoryPage[cloudclient.HistoryItem]{ThreadID: request.ThreadID}, nil
		},
	}
}

// A turn-metadata read must not wait for the item page occupying the worker.
func TestPreparedTurnsLoadWhileTheItemWorkerIsBusyLikeRust(t *testing.T) {
	itemsStarted := make(chan struct{})
	itemsRelease := make(chan struct{})
	client := Connect(context.Background(), preparedTurnsSource(itemsStarted, itemsRelease), nil)
	defer client.Close()

	ctx := context.Background()
	settings, prepared, rpcErr := client.PrepareThreadResume(ctx, appserver.ThreadResumeParams{ThreadID: "t", ExcludeTurns: true})
	if rpcErr != nil || prepared == nil || settings.Thread == nil {
		t.Fatalf("prepare = %#v %#v", settings, rpcErr)
	}

	itemsDone := make(chan struct{})
	go func() {
		defer close(itemsDone)
		_, _ = prepared.Request(ctx, appserver.MethodThreadItemsList, appserver.ThreadItemsListParams{ThreadID: "t"})
	}()
	select {
	case <-itemsStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the item read never reached the worker")
	}

	readTurns := func() (json.RawMessage, *RPCError) {
		turnsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return prepared.Request(turnsCtx, appserver.MethodThreadTurnsList, appserver.ThreadTurnsListParams{
			ThreadID:  "t",
			ItemsView: appserver.TurnItemsNotLoaded,
		})
	}
	result, rpcErr := readTurns()
	if rpcErr != nil || !strings.Contains(string(result), `"turn-1"`) {
		t.Fatalf("turns while the item worker is busy = %s, %#v", result, rpcErr)
	}

	close(itemsRelease)
	<-itemsDone
}

// Retiring the scope cancels a turn-metadata read instead of leaving it
// outstanding.
func TestPreparedTurnsReadFailsAfterScopeRetiresLikeRust(t *testing.T) {
	itemsStarted := make(chan struct{})
	itemsRelease := make(chan struct{})
	close(itemsRelease)
	client := Connect(context.Background(), preparedTurnsSource(itemsStarted, itemsRelease), nil)
	defer client.Close()

	ctx := context.Background()
	settings, prepared, rpcErr := client.PrepareThreadResume(ctx, appserver.ThreadResumeParams{ThreadID: "t", ExcludeTurns: true})
	if rpcErr != nil || prepared == nil || settings.Thread == nil {
		t.Fatalf("prepare = %#v %#v", settings, rpcErr)
	}
	if rpcErr := prepared.Commit(ctx); rpcErr != nil {
		t.Fatalf("commit: %#v", rpcErr)
	}
	_, rpcErr = prepared.Request(ctx, appserver.MethodThreadTurnsList, appserver.ThreadTurnsListParams{
		ThreadID:  "t",
		ItemsView: appserver.TurnItemsNotLoaded,
	})
	if rpcErr == nil || !strings.Contains(rpcErr.Message, errPreparedResumeEnded.Error()) {
		t.Fatalf("turns after commit = %#v", rpcErr)
	}
}

// A turn-metadata read already in flight ends as soon as the scope retires.
func TestInFlightPreparedTurnsReadEndsWithTheScopeLikeRust(t *testing.T) {
	turnsStarted := make(chan struct{})
	turnsRelease := make(chan struct{})
	fake := &fakeCloud{
		activate: preparedActivation,
		attach: func(context.Context, string) (<-chan cloudclient.Event, <-chan error, error) {
			return make(chan cloudclient.Event), make(chan error), nil
		},
		listTurns: func(context.Context, cloudclient.ListTurnsRequest) (cloudclient.HistoryPage[cloudclient.HistoryTurn], error) {
			close(turnsStarted)
			<-turnsRelease
			return cloudclient.HistoryPage[cloudclient.HistoryTurn]{}, nil
		},
	}
	client := Connect(context.Background(), fake, nil)
	defer client.Close()

	ctx := context.Background()
	settings, prepared, rpcErr := client.PrepareThreadResume(ctx, appserver.ThreadResumeParams{ThreadID: "t", ExcludeTurns: true})
	if rpcErr != nil || prepared == nil || settings.Thread == nil {
		t.Fatalf("prepare = %#v %#v", settings, rpcErr)
	}
	type outcome struct {
		rpcErr *RPCError
	}
	finished := make(chan outcome, 1)
	go func() {
		_, rpcErr := prepared.Request(ctx, appserver.MethodThreadTurnsList, appserver.ThreadTurnsListParams{
			ThreadID:  "t",
			ItemsView: appserver.TurnItemsNotLoaded,
		})
		finished <- outcome{rpcErr: rpcErr}
	}()
	select {
	case <-turnsStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn read never reached the Cloud client")
	}
	prepared.Discard()
	select {
	case result := <-finished:
		if result.rpcErr == nil || !strings.Contains(result.rpcErr.Message, errPreparedResumeEnded.Error()) {
			t.Fatalf("turns after discard = %#v", result.rpcErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("discarding the scope did not end the in-flight turn read")
	}
	close(turnsRelease)
}
