package agentboard

import (
	"context"
	"strings"
	"testing"
)

// guardianBatchLimitFixture seeds one routed channel, builds a housekeeper with
// the given options and records every batch size the decider sees.
func guardianBatchLimitFixture(t *testing.T, options GuardianHousekeeperOptions, records int) (context.Context, *GuardianHousekeeper, *[]int, []GuardianRoutingSource) {
	t.Helper()
	ctx, board, delivery, root, _ := guardianHousekeeperFixture(t)
	if err := board.UpsertChannel(ctx, root, UpsertChannelRequest{ChannelName: "existing", Description: "kept"}); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	batchSizes := []int{}
	decide := func(_ context.Context, batch GuardianRoutingBatch) (GuardianRoutingDecision, error) {
		batchSizes = append(batchSizes, len(batch.Sources))
		routes := make([][]string, len(batch.Sources))
		for index := range routes {
			routes[index] = []string{"existing"}
		}
		return GuardianRoutingDecision{Routes: guardianRoutesFor(t, batch.Sources, routes...)}, nil
	}
	housekeeper, err := NewGuardianHousekeeperWithOptions(board, root, delivery, decide, options)
	if err != nil {
		t.Fatalf("NewGuardianHousekeeperWithOptions() error = %v", err)
	}
	text := strings.Repeat("x", 44*1024)
	sources := make([]GuardianRoutingSource, 0, records)
	for ordinal := 1; ordinal <= records; ordinal++ {
		sources = append(sources, GuardianRoutingSource{
			ID:   GuardianEvidenceID{Ordinal: uint64(ordinal)},
			Text: guardianEvidenceText(uint64(ordinal), text),
		})
	}
	return ctx, housekeeper, &batchSizes, sources
}

// TestGuardianHousekeeperDefaultTokenBatchLimitLikeRust mirrors Rust #65027: an
// unset batch_limit groups eight 44 KiB records into one routing batch and
// leaves the ninth for the next pass.
func TestGuardianHousekeeperDefaultTokenBatchLimitLikeRust(t *testing.T) {
	ctx, housekeeper, batchSizes, sources := guardianBatchLimitFixture(t, GuardianHousekeeperOptions{}, 9)
	routed, err := housekeeper.RouteNext(ctx, sources)
	if err != nil {
		t.Fatalf("RouteNext() error = %v", err)
	}
	if routed != 8 || len(*batchSizes) != 1 || (*batchSizes)[0] != 8 {
		t.Fatalf("first batch routed %d, sizes %v; want 8", routed, *batchSizes)
	}
	routed, err = housekeeper.RouteNext(ctx, sources[routed:])
	if err != nil {
		t.Fatalf("second RouteNext() error = %v", err)
	}
	if routed != 1 || len(*batchSizes) != 2 || (*batchSizes)[1] != 1 {
		t.Fatalf("second batch routed %d, sizes %v; want 1", routed, *batchSizes)
	}
}

// TestGuardianHousekeeperMessageBatchLimitLikeRust mirrors Rust #65028: a
// messages limit routes nine records in the first batch even though they exceed
// the default token budget, and defers the tenth.
func TestGuardianHousekeeperMessageBatchLimitLikeRust(t *testing.T) {
	ctx, housekeeper, batchSizes, large := guardianBatchLimitFixture(t, GuardianHousekeeperOptions{
		MaxInputBytes: 10 * GuardianRoutingMaxSourceJSONBytes,
		BatchLimit:    GuardianHousekeeperBatchLimit{Mode: GuardianHousekeeperBatchMessages, Limit: 9},
	}, 10)
	routed, err := housekeeper.RouteNext(ctx, large)
	if err != nil {
		t.Fatalf("RouteNext() error = %v", err)
	}
	if routed != 9 || len(*batchSizes) != 1 || (*batchSizes)[0] != 9 {
		t.Fatalf("first batch routed %d, sizes %v; want 9", routed, *batchSizes)
	}
	routed, err = housekeeper.RouteNext(ctx, large[routed:])
	if err != nil {
		t.Fatalf("second RouteNext() error = %v", err)
	}
	if routed != 1 || len(*batchSizes) != 2 || (*batchSizes)[1] != 1 {
		t.Fatalf("second batch routed %d, sizes %v; want 1", routed, *batchSizes)
	}
}
