package app

// Rust #65364: switching to a Cloud task starts its first turn metadata read and
// its first item page together instead of waiting on one for the other.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"codex_go/appserver"
	"codex_go/cloudbackend"
	"codex_go/cloudclient"
)

// concurrentHistorySource overrides the two history reads of the shared Cloud
// fake so a test can order them.
type concurrentHistorySource struct {
	*preparedCloudSource
	listTurnsHook func(ctx context.Context, request cloudclient.ListTurnsRequest) (cloudclient.HistoryPage[cloudclient.HistoryTurn], error)
	listItemsHook func(ctx context.Context, request cloudclient.ListItemsRequest) (cloudclient.HistoryPage[cloudclient.HistoryItem], error)
}

func (f *concurrentHistorySource) ListTurns(ctx context.Context, request cloudclient.ListTurnsRequest) (cloudclient.HistoryPage[cloudclient.HistoryTurn], error) {
	return f.listTurnsHook(ctx, request)
}

func (f *concurrentHistorySource) ListItems(ctx context.Context, request cloudclient.ListItemsRequest) (cloudclient.HistoryPage[cloudclient.HistoryItem], error) {
	return f.listItemsHook(ctx, request)
}

func cloudHistoryTurnsPageForTest(threadID string) cloudclient.HistoryPage[cloudclient.HistoryTurn] {
	return cloudclient.HistoryPage[cloudclient.HistoryTurn]{
		ThreadID: threadID,
		Data: []cloudclient.HistoryTurn{{
			Summary: cloudclient.TurnSummary{ID: "turn-1", Status: cloudclient.TurnCompleted},
		}},
	}
}

func cloudHistoryItemsPageForTest(threadID string) cloudclient.HistoryPage[cloudclient.HistoryItem] {
	return cloudclient.HistoryPage[cloudclient.HistoryItem]{
		ThreadID: threadID,
		Data: []cloudclient.HistoryItem{{
			TurnID: "turn-1",
			Summary: &cloudclient.ItemSummary{
				Kind: cloudclient.ItemUserMessage,
				User: cloudclient.UserMessageSummary{ID: "item-1", Text: []string{"hello from cloud"}},
			},
		}},
	}
}

func cloudHistoryTestBackend(t *testing.T, source *concurrentHistorySource) *cloudbackend.Client {
	t.Helper()
	backend := cloudbackend.Connect(context.Background(), source, nil)
	t.Cleanup(backend.Close)
	return backend
}

func prepareCloudHistoryForTest(t *testing.T, backend *cloudbackend.Client, threadID string) *cloudbackend.PreparedResume {
	t.Helper()
	settings, prepared, rpcErr := backend.PrepareThreadResume(context.Background(), appserver.ThreadResumeParams{
		ThreadID: threadID, ExcludeTurns: true,
	})
	if rpcErr != nil || prepared == nil || settings.Thread == nil {
		t.Fatalf("prepare = %#v %#v", settings, rpcErr)
	}
	return prepared
}

// The item page waits for the turn metadata read to name its turn; a serialized
// pair would deadlock here instead of loading.
func TestCloudInitialHistoryOverlapsBothReadsLikeRust(t *testing.T) {
	turnsServed := make(chan struct{})
	source := &concurrentHistorySource{
		preparedCloudSource: &preparedCloudSource{},
		listTurnsHook: func(_ context.Context, request cloudclient.ListTurnsRequest) (cloudclient.HistoryPage[cloudclient.HistoryTurn], error) {
			close(turnsServed)
			return cloudHistoryTurnsPageForTest(request.ThreadID), nil
		},
		listItemsHook: func(ctx context.Context, request cloudclient.ListItemsRequest) (cloudclient.HistoryPage[cloudclient.HistoryItem], error) {
			select {
			case <-turnsServed:
			case <-ctx.Done():
				return cloudclient.HistoryPage[cloudclient.HistoryItem]{}, ctx.Err()
			}
			return cloudHistoryItemsPageForTest(request.ThreadID), nil
		},
	}
	backend := cloudHistoryTestBackend(t, source)
	prepared := prepareCloudHistoryForTest(t, backend, "new")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	turns, err := remoteTUILoadCloudInitialHistory(ctx, prepared, "new")
	if err != nil {
		t.Fatalf("initial history: %v", err)
	}
	if len(turns) != 1 || len(turns[0].Items) != 1 {
		t.Fatalf("hydrated turns = %#v", turns)
	}
}

// The item page owns the worker, so its failure is reported ahead of a turn read
// that failed at the same time.
func TestCloudInitialHistoryPrefersTheItemErrorLikeRust(t *testing.T) {
	itemsErr := errors.New("item page exploded")
	turnsErr := errors.New("turn metadata exploded")
	source := &concurrentHistorySource{
		preparedCloudSource: &preparedCloudSource{},
		listTurnsHook: func(context.Context, cloudclient.ListTurnsRequest) (cloudclient.HistoryPage[cloudclient.HistoryTurn], error) {
			return cloudclient.HistoryPage[cloudclient.HistoryTurn]{}, turnsErr
		},
		listItemsHook: func(context.Context, cloudclient.ListItemsRequest) (cloudclient.HistoryPage[cloudclient.HistoryItem], error) {
			return cloudclient.HistoryPage[cloudclient.HistoryItem]{}, itemsErr
		},
	}
	backend := cloudHistoryTestBackend(t, source)
	prepared := prepareCloudHistoryForTest(t, backend, "new")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := remoteTUILoadCloudInitialHistory(ctx, prepared, "new")
	if err == nil || !strings.Contains(err.Error(), itemsErr.Error()) {
		t.Fatalf("initial history error = %v, want the item error", err)
	}
	if strings.Contains(err.Error(), turnsErr.Error()) {
		t.Fatalf("initial history reported the turn error instead: %v", err)
	}
}
