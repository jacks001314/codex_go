package agentboard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestGuardianHousekeeperFiltersInvalidDestinationsLikeRust mirrors Rust
// #65777: an answer that mixes valid and invalid destinations no longer rejects
// the whole batch. A destination with an invalid channel name is dropped with an
// invalid_channel violation, a new channel without a description is dropped with
// missing_description, and the originals still reach every valid destination.
// A source left with no destination is consumed with empty_route.
func TestGuardianHousekeeperFiltersInvalidDestinationsLikeRust(t *testing.T) {
	ctx, board, delivery, root, _ := guardianHousekeeperFixture(t)
	if err := board.UpsertChannel(ctx, root, UpsertChannelRequest{ChannelName: "release", Description: "Release policy"}); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	if _, err := delivery.Inbox(root).SetSubscription("release", true); err != nil {
		t.Fatalf("subscribe live inbox: %v", err)
	}
	sources := []GuardianRoutingSource{
		{ID: GuardianEvidenceID{Ordinal: 1}, Text: guardianEvidenceText(1, "first")},
		{ID: GuardianEvidenceID{Ordinal: 2}, Text: guardianEvidenceText(2, "second")},
		{ID: GuardianEvidenceID{Ordinal: 3}, Text: guardianEvidenceText(3, "third")},
		{ID: GuardianEvidenceID{Ordinal: 4}, Text: guardianEvidenceText(4, "fourth")},
	}
	var violations []string
	calls := 0
	decider := func(_ context.Context, batch GuardianRoutingBatch) (GuardianRoutingDecision, error) {
		calls++
		if calls > 1 {
			return GuardianRoutingDecision{Routes: guardianRoutesFor(t, batch.Sources, []string{"release"})}, nil
		}
		return GuardianRoutingDecision{
			Routes: guardianRoutesFor(t, batch.Sources,
				[]string{"release", "unknown", " bad "},
				[]string{"unknown", " bad "},
				[]string{"release"},
			),
			Descriptions: []GuardianDescriptionUpdate{{Channel: " bad ", Description: "Invalid name"}},
		}, nil
	}
	housekeeper, err := NewGuardianHousekeeperWithOptions(board, root, delivery, decider, GuardianHousekeeperOptions{
		OutputViolation: func(reason string) { violations = append(violations, reason) },
	})
	if err != nil {
		t.Fatalf("NewGuardianHousekeeperWithOptions() error = %v", err)
	}
	consumed, err := housekeeper.RouteNext(ctx, sources[:3])
	if err != nil {
		t.Fatalf("RouteNext() error = %v, want the invalid destinations filtered", err)
	}
	if consumed != 3 {
		t.Fatalf("consumed = %d, want the whole batch", consumed)
	}
	if got := strings.Join(violations, ","); got != "invalid_channel,missing_description,empty_route" {
		t.Fatalf("violations = %#v, want invalid_channel, missing_description then empty_route", violations)
	}
	for _, check := range []struct {
		text string
		want int
	}{
		{text: "first", want: 1},
		{text: "second", want: 0},
		{text: "third", want: 1},
	} {
		posts, err := board.SearchPosts(ctx, root, PostQuery{Query: guardianHousekeeperText(check.text), Page: PageRequest{Limit: 10}})
		if err != nil {
			t.Fatalf("SearchPosts(%q) error = %v", check.text, err)
		}
		if len(posts.Results) != check.want {
			t.Fatalf("posts for %q = %d, want %d", check.text, len(posts.Results), check.want)
		}
	}
	for _, name := range []string{"unknown", " bad "} {
		channels, err := board.ListChannels(ctx, root, ChannelQuery{Query: guardianHousekeeperText(name), Page: PageRequest{Limit: 10}})
		if err != nil {
			t.Fatalf("ListChannels(%q) error = %v", name, err)
		}
		if len(channels.Results) != 0 {
			t.Fatalf("invalid destination %q was created: %#v", name, channels.Results)
		}
	}
	// A later valid answer still routes: the invalid destinations did not stop
	// the pass.
	consumed, err = housekeeper.RouteNext(ctx, sources[3:])
	if err != nil {
		t.Fatalf("second RouteNext() error = %v", err)
	}
	if consumed != 1 || calls != 2 {
		t.Fatalf("consumed = %d calls = %d, want one later batch", consumed, calls)
	}
	posts, err := board.SearchPosts(ctx, root, PostQuery{Query: guardianHousekeeperText("fourth"), Page: PageRequest{Limit: 10}})
	if err != nil || len(posts.Results) != 1 {
		t.Fatalf("later original posts = %#v, %v", posts, err)
	}
}

// TestGuardianHousekeeperSkipsUnusableReplyAndRoutesLaterEvidenceLikeRust mirrors
// Rust #65777: an unusable model reply consumes only the originals in that
// request, records the skip, abandons the in-flight sampler history, and leaves
// the housekeeper usable for later evidence.
func TestGuardianHousekeeperSkipsUnusableReplyAndRoutesLaterEvidenceLikeRust(t *testing.T) {
	ctx, board, delivery, root, _ := guardianHousekeeperFixture(t)
	if err := board.UpsertChannel(ctx, root, UpsertChannelRequest{ChannelName: "release", Description: "Release policy"}); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	sources := []GuardianRoutingSource{
		{ID: GuardianEvidenceID{Ordinal: 1}, Text: guardianEvidenceText(1, "first")},
		{ID: GuardianEvidenceID{Ordinal: 2}, Text: guardianEvidenceText(2, "second")},
	}
	var violations []string
	var skipped []string
	sink := &guardianBatchSinkRecorder{}
	calls := 0
	decider := func(_ context.Context, batch GuardianRoutingBatch) (GuardianRoutingDecision, error) {
		calls++
		if calls == 1 {
			return GuardianRoutingDecision{}, NewGuardianRoutingSkippedError("invalid_response")
		}
		return GuardianRoutingDecision{
			Routes:       guardianRoutesFor(t, batch.Sources, []string{"release"}),
			Descriptions: []GuardianDescriptionUpdate{{Channel: "release", Description: "Release policy"}},
		}, nil
	}
	housekeeper, err := NewGuardianHousekeeperWithOptions(board, root, delivery, decider, GuardianHousekeeperOptions{
		BatchSink:       sink,
		OutputViolation: func(reason string) { violations = append(violations, reason) },
		SkippedOriginals: func(reason string, count int) {
			skipped = append(skipped, fmt.Sprintf("%s:%d", reason, count))
		},
	})
	if err != nil {
		t.Fatalf("NewGuardianHousekeeperWithOptions() error = %v", err)
	}
	consumed, err := housekeeper.RouteNext(ctx, sources[:1])
	if err != nil {
		t.Fatalf("RouteNext(skip) error = %v, want the unusable reply skipped", err)
	}
	if consumed != 1 || calls != 1 {
		t.Fatalf("consumed = %d calls = %d, want the skipped batch only", consumed, calls)
	}
	if got := strings.Join(violations, ","); got != "invalid_response" {
		t.Fatalf("violations = %#v, want invalid_response", violations)
	}
	if got := strings.Join(skipped, ","); got != "invalid_response:1" {
		t.Fatalf("skipped originals = %#v, want invalid_response once", skipped)
	}
	if reason, ok := GuardianRoutingSkippedReason(sink.abandonErr); sink.abandons != 1 || !ok || reason != "invalid_response" {
		t.Fatalf("sink abandons = %d err = %v, want the skip disposition", sink.abandons, sink.abandonErr)
	}
	if sink.commits != 0 {
		t.Fatalf("skipped reply committed %d batches", sink.commits)
	}
	if posts, err := board.SearchPosts(ctx, root, PostQuery{Query: guardianHousekeeperText("first"), Page: PageRequest{Limit: 10}}); err != nil || len(posts.Results) != 0 {
		t.Fatalf("skipped original posts = %#v, %v", posts, err)
	}
	// The housekeeper is not stopped: later evidence still routes.
	consumed, err = housekeeper.RouteNext(ctx, sources[1:])
	if err != nil {
		t.Fatalf("RouteNext(later) error = %v", err)
	}
	if consumed != 1 {
		t.Fatalf("later consumed = %d, want 1", consumed)
	}
	housekeeper.CommitBatch()
	if sink.commits != 1 {
		t.Fatalf("commits = %d, want the later accepted batch", sink.commits)
	}
	if posts, err := board.SearchPosts(ctx, root, PostQuery{Query: guardianHousekeeperText("second"), Page: PageRequest{Limit: 10}}); err != nil || len(posts.Results) != 1 {
		t.Fatalf("later original posts = %#v, %v", posts, err)
	}
}

// TestGuardianHousekeeperSkipsMissingAndEmptyRoutesCountsOriginalsLikeRust
// mirrors Rust #65777's record_skipped call for every source an answer leaves
// without destinations: an empty route is empty_route, an unnamed source is
// missing_route, and both count one skipped original.
func TestGuardianHousekeeperSkipsMissingAndEmptyRoutesCountsOriginalsLikeRust(t *testing.T) {
	ctx, board, delivery, root, _ := guardianHousekeeperFixture(t)
	if err := board.UpsertChannel(ctx, root, UpsertChannelRequest{ChannelName: "release"}); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	sources := []GuardianRoutingSource{
		{ID: GuardianEvidenceID{Ordinal: 1}, Text: guardianEvidenceText(1, "first")},
		{ID: GuardianEvidenceID{Ordinal: 2}, Text: guardianEvidenceText(2, "second")},
	}
	var violations []string
	var skipped []string
	calls := 0
	decider := func(_ context.Context, batch GuardianRoutingBatch) (GuardianRoutingDecision, error) {
		calls++
		if calls == 1 {
			return GuardianRoutingDecision{Routes: guardianRoutesFor(t, batch.Sources[:1], []string{})}, nil
		}
		return GuardianRoutingDecision{Routes: guardianRoutesFor(t, batch.Sources, []string{"release"})}, nil
	}
	housekeeper, err := NewGuardianHousekeeperWithOptions(board, root, delivery, decider, GuardianHousekeeperOptions{
		OutputViolation: func(reason string) { violations = append(violations, reason) },
		SkippedOriginals: func(reason string, count int) {
			skipped = append(skipped, fmt.Sprintf("%s:%d", reason, count))
		},
	})
	if err != nil {
		t.Fatalf("NewGuardianHousekeeperWithOptions() error = %v", err)
	}
	consumed, err := housekeeper.RouteNext(ctx, sources)
	if err != nil {
		t.Fatalf("RouteNext() error = %v", err)
	}
	if consumed != len(sources) {
		t.Fatalf("consumed = %d, want the whole batch", consumed)
	}
	if got := strings.Join(violations, ","); got != "empty_route,missing_route" {
		t.Fatalf("violations = %#v, want empty_route then missing_route", violations)
	}
	if got := strings.Join(skipped, ","); got != "empty_route:1,missing_route:1" {
		t.Fatalf("skipped originals = %#v, want one per unroutable source", skipped)
	}
	if queued := delivery.Inbox(root).Len(); queued != 0 {
		t.Fatalf("unroutable sources queued %d posts", queued)
	}
	// The pass continues with a later valid batch.
	consumed, err = housekeeper.RouteNext(ctx, sources[:1])
	if err != nil || consumed != 1 {
		t.Fatalf("later RouteNext() = %d, %v, want the pass to continue", consumed, err)
	}
}

// TestGuardianRoutingSkippedErrorReasonLikeRust pins the typed skip carrier so a
// wrapped production error still classifies as a skip, while ordinary sampling
// failures remain fatal.
func TestGuardianRoutingSkippedErrorReasonLikeRust(t *testing.T) {
	wrapped := fmt.Errorf("decode routing answer: %w", NewGuardianRoutingSkippedError("invalid_response"))
	if reason, ok := GuardianRoutingSkippedReason(wrapped); !ok || reason != "invalid_response" {
		t.Fatalf("wrapped reason = %q, %t; want invalid_response", reason, ok)
	}
	if _, ok := GuardianRoutingSkippedReason(errors.New("transport failed")); ok {
		t.Fatal("ordinary model failure classified as a skip")
	}
	if reason, ok := GuardianRoutingSkippedReason(NewGuardianRoutingSkippedError("  ")); !ok || reason != "invalid_response" {
		t.Fatalf("empty reason = %q, %t; want the default invalid_response", reason, ok)
	}
	const privateCanary = "private-evidence-canary"
	cause := NewGuardianRoutingSkippedErrorWithCause("invalid_response", errors.New(privateCanary))
	if got := cause.Error(); !strings.Contains(got, "invalid_response") || strings.Contains(got, privateCanary) {
		t.Fatalf("skip error = %q, want the reason without model reply content", got)
	}
	if !errors.Is(cause, cause.(*GuardianRoutingSkippedError).Err) {
		t.Fatal("skip error did not preserve its internal cause")
	}
}
