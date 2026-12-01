package agentboard

import (
	"context"
	"testing"
)

// TestGuardianHousekeeperResolvesRoutingBatchBudgetLikeRust mirrors Rust
// #65027/#65028: the configured batch limit (default 100,000 estimated tokens)
// sizes a batch, the routing model's input window caps that limit, and a
// messages limit keeps whole records while using the window as the token limit.
func TestGuardianHousekeeperResolvesRoutingBatchBudgetLikeRust(t *testing.T) {
	_, board, delivery, root, _ := guardianInboxFixture(t)
	decide := func(context.Context, GuardianRoutingBatch) (GuardianRoutingDecision, error) {
		return GuardianRoutingDecision{}, nil
	}
	cases := []struct {
		name        string
		options     GuardianHousekeeperOptions
		pending     int
		wantTokens  int
		wantSources int
	}{
		{name: "default tokens", pending: 20, wantTokens: GuardianHousekeeperDefaultBatchTokens, wantSources: 20},
		{
			name:        "configured tokens",
			options:     GuardianHousekeeperOptions{BatchLimit: GuardianHousekeeperBatchLimit{Mode: GuardianHousekeeperBatchTokens, Limit: 50_000}},
			pending:     20,
			wantTokens:  50_000,
			wantSources: 20,
		},
		{
			name:        "model window caps tokens",
			options:     GuardianHousekeeperOptions{ModelInputTokens: 30_000},
			pending:     20,
			wantTokens:  30_000,
			wantSources: 20,
		},
		{
			name:        "messages uses the model window",
			options:     GuardianHousekeeperOptions{BatchLimit: GuardianHousekeeperBatchLimit{Mode: GuardianHousekeeperBatchMessages, Limit: 9}, ModelInputTokens: 120_000},
			pending:     20,
			wantTokens:  120_000,
			wantSources: 9,
		},
		{
			name:        "messages without a window",
			options:     GuardianHousekeeperOptions{BatchLimit: GuardianHousekeeperBatchLimit{Mode: GuardianHousekeeperBatchMessages, Limit: 9}},
			pending:     20,
			wantTokens:  0,
			wantSources: 9,
		},
		{
			name:        "messages keeps every record under the cap",
			options:     GuardianHousekeeperOptions{BatchLimit: GuardianHousekeeperBatchLimit{Mode: GuardianHousekeeperBatchMessages, Limit: 9}},
			pending:     4,
			wantTokens:  0,
			wantSources: 4,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			housekeeper, err := NewGuardianHousekeeperWithOptions(board, root, delivery, decide, tc.options)
			if err != nil {
				t.Fatalf("NewGuardianHousekeeperWithOptions() error = %v", err)
			}
			tokens, sources := housekeeper.batchBudget(tc.pending)
			if tokens != tc.wantTokens || sources != tc.wantSources {
				t.Fatalf("batchBudget(%d) = (%d tokens, %d sources), want (%d, %d)", tc.pending, tokens, sources, tc.wantTokens, tc.wantSources)
			}
		})
	}
}
