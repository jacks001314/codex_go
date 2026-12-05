package agentboard

import (
	"context"
	"strings"
	"testing"
)

// guardianRoutePosts returns the texts stored in one channel, so a test can say
// which original reached which destination.
func guardianRoutePosts(t *testing.T, board *LocalAgentMessageBoard, root string, channel string) map[string]int {
	t.Helper()
	ctx := context.Background()
	posts, err := board.SearchPosts(ctx, root, PostQuery{ChannelName: &channel, Page: PageRequest{Limit: 50}})
	if err != nil {
		t.Fatalf("SearchPosts(%s) error = %v", channel, err)
	}
	found := map[string]int{}
	for _, post := range posts.Results {
		for _, text := range []string{"one", "two", "three"} {
			if strings.Contains(post.TextPreview, *guardianHousekeeperText(text)) {
				found[text]++
			}
		}
	}
	return found
}

// TestGuardianHousekeeperMatchesRoutesBySourceIDLikeRust mirrors Rust #65644:
// each route names the source it answers, so a reordered reply still reaches the
// right channel, a duplicate or unknown id is ignored after the first route for
// that source, and an unnamed source is consumed without being posted.
func TestGuardianHousekeeperMatchesRoutesBySourceIDLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		ordinals    []uint64
		routes      []GuardianRoute
		wantPosts   map[string]map[string]int
		wantViolate []string
	}{
		{
			name:     "out of order routes follow their ids",
			ordinals: []uint64{1, 2},
			routes: []GuardianRoute{
				{ID: 2, Channels: []string{"beta"}},
				{ID: 1, Channels: []string{"alpha"}},
			},
			wantPosts: map[string]map[string]int{
				"alpha": {"one": 1},
				"beta":  {"two": 1},
			},
		},
		{
			name:     "an omitted source is consumed unpublished",
			ordinals: []uint64{1, 2},
			routes: []GuardianRoute{
				{ID: 1, Channels: []string{"alpha"}},
			},
			wantPosts: map[string]map[string]int{
				"alpha": {"one": 1},
				"beta":  {},
			},
			wantViolate: []string{"missing_route"},
		},
		{
			name:     "a duplicate id keeps the first route",
			ordinals: []uint64{1, 2},
			routes: []GuardianRoute{
				{ID: 1, Channels: []string{"alpha"}},
				{ID: 1, Channels: []string{"beta"}},
				{ID: 2, Channels: []string{"beta"}},
			},
			wantPosts: map[string]map[string]int{
				"alpha": {"one": 1},
				"beta":  {"two": 1},
			},
			wantViolate: []string{"unexpected_route_id"},
		},
		{
			name:     "an id outside the batch is ignored",
			ordinals: []uint64{1, 2},
			routes: []GuardianRoute{
				{ID: 9, Channels: []string{"alpha"}},
				{ID: 1, Channels: []string{"alpha"}},
				{ID: 2, Channels: []string{"beta"}},
			},
			wantPosts: map[string]map[string]int{
				"alpha": {"one": 1},
				"beta":  {"two": 1},
			},
			wantViolate: []string{"unexpected_route_id"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, board, delivery, root, _ := guardianHousekeeperFixture(t)
			for _, channel := range []string{"alpha", "beta"} {
				if err := board.UpsertChannel(ctx, root, UpsertChannelRequest{ChannelName: channel}); err != nil {
					t.Fatalf("seed channel %s: %v", channel, err)
				}
				if _, err := delivery.Inbox(root).SetSubscription(channel, true); err != nil {
					t.Fatalf("subscribe %s: %v", channel, err)
				}
			}
			sources := make([]GuardianRoutingSource, 0, len(testCase.ordinals))
			for _, ordinal := range testCase.ordinals {
				text := []string{"one", "two", "three"}[ordinal-1]
				sources = append(sources, GuardianRoutingSource{ID: GuardianEvidenceID{Ordinal: ordinal}, Text: *guardianHousekeeperText(text)})
			}
			decisions := 0
			var violations []string
			decider := func(context.Context, GuardianRoutingBatch) (GuardianRoutingDecision, error) {
				decisions++
				return GuardianRoutingDecision{Routes: testCase.routes}, nil
			}
			housekeeper, err := NewGuardianHousekeeperWithOptions(board, root, delivery, decider, GuardianHousekeeperOptions{
				OutputViolation: func(reason string) { violations = append(violations, reason) },
			})
			if err != nil {
				t.Fatalf("NewGuardianHousekeeperWithOptions() error = %v", err)
			}
			consumed, err := housekeeper.RouteNext(ctx, sources)
			if err != nil {
				t.Fatalf("RouteNext() error = %v", err)
			}
			// One routing request commits the whole batch: no count-mismatch retry.
			if decisions != 1 {
				t.Fatalf("routing decisions = %d, want one", decisions)
			}
			if consumed != len(sources) {
				t.Fatalf("consumed = %d, want %d", consumed, len(sources))
			}
			for channel, want := range testCase.wantPosts {
				if got := guardianRoutePosts(t, board, root, channel); len(got) != len(want) || anyCountDiffers(got, want) {
					t.Fatalf("%s posts = %#v, want %#v", channel, got, want)
				}
			}
			if diff := stringSliceDiff(violations, testCase.wantViolate); diff != "" {
				t.Fatalf("violations = %#v, want %#v", violations, testCase.wantViolate)
			}
		})
	}
}

func anyCountDiffers(got map[string]int, want map[string]int) bool {
	for text, count := range want {
		if got[text] != count {
			return true
		}
	}
	return false
}

func stringSliceDiff(got []string, want []string) string {
	if len(got) != len(want) {
		return "length"
	}
	for index := range want {
		if got[index] != want[index] {
			return "value"
		}
	}
	return ""
}
