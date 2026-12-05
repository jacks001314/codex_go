package appserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/agent"
	"codex_go/agentboard"
	"codex_go/metrics"
	"codex_go/model"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/utils"
)

// TestGuardianV3SamplerSkipsTruncatedReplyLikeRust mirrors Rust #65777: an
// output-token-limited reply is SampleOutcome::Skipped, not a fatal sampling
// error. The in-flight input is abandoned and the next request starts from the
// last committed history.
func TestGuardianV3SamplerSkipsTruncatedReplyLikeRust(t *testing.T) {
	recorder := &guardianSamplerRecorder{
		errs: []error{model.ResponseIncompleteError{Reason: "max_output_tokens"}},
	}
	sampler, _ := newGuardianSamplerForTest(recorder, GuardianV3HousekeeperSamplerOptions{InputLimit: 100000})
	ctx := context.Background()

	_, err := sampler.Sample(ctx, "instructions", `{"batch":1}`)
	reason, skipped := agentboard.GuardianRoutingSkippedReason(err)
	if !skipped || reason != "invalid_response" {
		t.Fatalf("Sample() error = %v, want the invalid_response skip", err)
	}
	if history := sampler.History(); len(history) != 0 {
		t.Fatalf("truncated batch stayed in the history: %#v", history)
	}
	if _, err := sampler.Sample(ctx, "instructions", `{"batch":2}`); err != nil {
		t.Fatalf("second Sample() error = %v", err)
	}
	if prompt := recorder.promptAt(1); strings.Contains(prompt, `{"batch":1}`) {
		t.Fatalf("skipped batch stayed in the next prompt: %q", prompt)
	}
}

// TestGuardianV3SamplerSkipsMissingReplyLikeRust covers a runner that returns no
// response at all: the housekeeper must continue instead of stopping.
func TestGuardianV3SamplerSkipsMissingReplyLikeRust(t *testing.T) {
	calls := 0
	prompts := []string{}
	runner := guardianAgentFunc(func(_ context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
		prompts = append(prompts, request.Prompt)
		calls++
		if calls == 1 {
			return nil, nil
		}
		return &model.AgentResponse{ResponseID: "resp", Message: `{"routes":[]}`}, nil
	})
	sampler := newGuardianV3HousekeeperSampler(func() (model.AgentRunner, string, error) {
		return runner, "guardian", nil
	}, GuardianV3HousekeeperSamplerOptions{InputLimit: 100000})
	ctx := context.Background()

	_, err := sampler.Sample(ctx, "instructions", `{"batch":1}`)
	reason, skipped := agentboard.GuardianRoutingSkippedReason(err)
	if !skipped || reason != "invalid_response" {
		t.Fatalf("Sample() error = %v, want the invalid_response skip", err)
	}
	if history := sampler.History(); len(history) != 0 {
		t.Fatalf("missing reply stayed in the history: %#v", history)
	}
	if _, err := sampler.Sample(ctx, "instructions", `{"batch":2}`); err != nil {
		t.Fatalf("second Sample() error = %v", err)
	}
	if len(prompts) != 2 || strings.Contains(prompts[1], `{"batch":1}`) {
		t.Fatalf("second prompt = %q, want only the new batch", prompts[1])
	}
}

// TestGuardianV3SamplerKeepsFatalModelErrorsLikeRust keeps every other transport
// or model failure fatal, including a non-max_output_tokens incomplete response.
func TestGuardianV3SamplerKeepsFatalModelErrorsLikeRust(t *testing.T) {
	cases := map[string]error{
		"transport failure":      errors.New("provider unavailable"),
		"content filter":         model.ResponseIncompleteError{Reason: "content_filter"},
		"interrupted incomplete": model.ResponseIncompleteError{Reason: "interrupted"},
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			recorder := &guardianSamplerRecorder{errs: []error{failure}}
			sampler, _ := newGuardianSamplerForTest(recorder, GuardianV3HousekeeperSamplerOptions{InputLimit: 100000})
			ctx := context.Background()
			_, err := sampler.Sample(ctx, "instructions", `{"batch":1}`)
			if err == nil {
				t.Fatal("fatal model failure reported no error")
			}
			if _, skipped := agentboard.GuardianRoutingSkippedReason(err); skipped {
				t.Fatalf("fatal model failure classified as a skip: %v", err)
			}
			if history := sampler.History(); len(history) != 0 {
				t.Fatalf("failed batch stayed in the history: %#v", history)
			}
		})
	}
}

// TestGuardianRoutingDeciderMarksMalformedAnswerUnusableLikeRust covers the
// decider half of Rust #65777: an empty or undecodable answer is a typed skip,
// not a fatal housekeeper error. Raw description updates stay repairable input.
func TestGuardianRoutingDeciderMarksMalformedAnswerUnusableLikeRust(t *testing.T) {
	batch := agentboard.GuardianRoutingBatch{
		Catalog: map[string]*string{"release": nil},
		Sources: []agentboard.GuardianRoutingSource{{
			ID:   agentboard.GuardianEvidenceID{Ordinal: 1},
			Text: `{"id":{"ordinal":1},"original":"first"}`,
		}},
	}
	for name, answer := range map[string]string{
		"invalid json":      `{`,
		"empty answer":      "   ",
		"missing routes":    `{"descriptions":[]}`,
		"trailing document": `{"routes":[],"descriptions":[]} {}`,
		"private field":     `{"private-evidence-canary":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			decider, err := NewGuardianRoutingDecider(func(context.Context, string, string) (string, error) {
				return answer, nil
			}, GuardianV3DeciderOptions{})
			if err != nil {
				t.Fatalf("NewGuardianRoutingDecider() error = %v", err)
			}
			_, err = decider(context.Background(), batch)
			reason, skipped := agentboard.GuardianRoutingSkippedReason(err)
			if !skipped || reason != "invalid_response" {
				t.Fatalf("decider() error = %v, want the invalid_response skip", err)
			}
			if strings.Contains(err.Error(), "private-evidence-canary") {
				t.Fatalf("decider() leaked model reply content: %v", err)
			}
		})
	}
	decider, err := NewGuardianRoutingDecider(func(context.Context, string, string) (string, error) {
		return `{"routes":[{"id":1,"channels":["release","absent"]}],"descriptions":[{"channel":"release","description":"x"},{"channel":"release","description":"y"},{"channel":"  ","description":" padded "}]}`, nil
	}, GuardianV3DeciderOptions{})
	if err != nil {
		t.Fatalf("NewGuardianRoutingDecider() error = %v", err)
	}
	decision, err := decider(context.Background(), batch)
	if err != nil {
		t.Fatalf("repairable answer rejected: %v", err)
	}
	if len(decision.Routes) != 1 || len(decision.Routes[0].Channels) != 2 {
		t.Fatalf("routes = %#v, want the raw destinations", decision.Routes)
	}
	if len(decision.Descriptions) != 3 || decision.Descriptions[1].Description != "y" || decision.Descriptions[2].Channel != "  " {
		t.Fatalf("descriptions = %#v, want every raw update", decision.Descriptions)
	}
}

// TestGuardianV3SamplerKeepsHistoryAfterSkippedReplyUnderPressureLikeRust
// mirrors Rust #65777's history-retention case: a request omits a retained
// batch under window pressure, the reply is truncated and skipped, and the
// prior batch is still available for the next request because only a committed
// reply evicts it.
func TestGuardianV3SamplerKeepsHistoryAfterSkippedReplyUnderPressureLikeRust(t *testing.T) {
	instructions := "instructions"
	inputOne := strings.Repeat(`{"batch":1}`, 20)
	inputTwo := strings.Repeat(`{"batch":2}`, 40)
	inputThree := `{}`
	answer := `{"routes":[{"id":1,"channels":["ops"]}]}`
	fixedTokens := utils.ApproxTokenCount(instructions)
	inputOneTokens := utils.ApproxTokenCount(inputOne)
	retainedAfterFirst := inputOneTokens + utils.ApproxTokenCount(answer)
	recorder := &guardianSamplerRecorder{
		answers: []string{answer, answer, answer},
		errs:    []error{nil, model.ResponseIncompleteError{Reason: "max_output_tokens"}, nil},
	}
	sampler, _ := newGuardianSamplerForTest(recorder, GuardianV3HousekeeperSamplerOptions{
		// The first batch alone fits; the larger second request has to omit it.
		InputLimit: fixedTokens + inputOneTokens + retainedAfterFirst - 1,
	})
	ctx := context.Background()

	if _, err := sampler.Sample(ctx, instructions, inputOne); err != nil {
		t.Fatalf("first Sample() error = %v", err)
	}
	sampler.CommitRoutingBatch()
	if history := sampler.History(); len(history) != 2 {
		t.Fatalf("history after first commit = %#v", history)
	}
	_, err := sampler.Sample(ctx, instructions, inputTwo)
	if reason, skipped := agentboard.GuardianRoutingSkippedReason(err); !skipped || reason != "invalid_response" {
		t.Fatalf("truncated Sample() error = %v, want the invalid_response skip", err)
	}
	if prompt := recorder.promptAt(1); strings.Contains(prompt, inputOne) {
		t.Fatalf("pressure request kept the omitted batch: %q", prompt)
	}
	// Skipping the reply must not evict the omitted batch.
	if history := sampler.History(); len(history) != 2 {
		t.Fatalf("history after skip = %#v, want the first batch retained", history)
	}
	if _, err := sampler.Sample(ctx, instructions, inputThree); err != nil {
		t.Fatalf("third Sample() error = %v", err)
	}
	prompt := recorder.promptAt(2)
	if !strings.Contains(prompt, inputOne) || !strings.Contains(prompt, answer) {
		t.Fatalf("later prompt = %q, want the retained first batch", prompt)
	}
	if strings.Contains(prompt, inputTwo) {
		t.Fatalf("later prompt carried the skipped batch: %q", prompt)
	}
}

// TestGuardianHousekeeperRoutesAfterInvalidAnswerLikeRust exercises the real
// sampler, decider and housekeeper together: an invalid answer consumes only its
// batch and the next original still routes.
func TestGuardianHousekeeperRoutesAfterInvalidAnswerLikeRust(t *testing.T) {
	ctx := context.Background()
	sqliteConfig, err := state.NewSqliteConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const root = "guardian-unusable-reply"
	board, err := agentboard.NewGuardianLocalBoard(sqliteConfig, root).ReadWrite().Open(ctx,
		stubMessageBoardHost{members: map[string]agent.AgentPath{root: agent.AgentPathRoot}})
	if err != nil {
		t.Fatalf("open board: %v", err)
	}
	t.Cleanup(board.Close)
	delivery := agentboard.NewGuardianLiveDelivery(root)

	recorder := &guardianSamplerRecorder{answers: []string{
		`{`,
		`{"routes":[{"id":2,"channels":["release"]}],"descriptions":[{"channel":"release","description":"shipping"}]}`,
	}}
	sampler, _ := newGuardianSamplerForTest(recorder, GuardianV3HousekeeperSamplerOptions{InputLimit: 100000})
	decider, err := NewGuardianRoutingDecider(sampler.Sample, GuardianV3DeciderOptions{})
	if err != nil {
		t.Fatalf("NewGuardianRoutingDecider() error = %v", err)
	}
	var violations []string
	var skipped []string
	housekeeper, err := agentboard.NewGuardianHousekeeperWithOptions(board, root, delivery, decider, agentboard.GuardianHousekeeperOptions{
		BatchSink:       sampler,
		OutputViolation: func(reason string) { violations = append(violations, reason) },
		SkippedOriginals: func(reason string, count int) {
			skipped = append(skipped, fmt.Sprintf("%s:%d", reason, count))
		},
	})
	if err != nil {
		t.Fatalf("NewGuardianHousekeeperWithOptions() error = %v", err)
	}
	sources := []agentboard.GuardianRoutingSource{
		{ID: agentboard.GuardianEvidenceID{Ordinal: 1}, Text: `{"id":{"ordinal":1},"original":"first"}`},
		{ID: agentboard.GuardianEvidenceID{Ordinal: 2}, Text: `{"id":{"ordinal":2},"original":"second"}`},
	}
	consumed, err := housekeeper.RouteNext(ctx, sources[:1])
	if err != nil {
		t.Fatalf("RouteNext(invalid) error = %v", err)
	}
	if consumed != 1 {
		t.Fatalf("consumed = %d, want the invalid batch", consumed)
	}
	// The root worker commits after every RouteNext that returned nil.
	housekeeper.CommitBatch()
	if got := strings.Join(violations, ","); got != "invalid_response" {
		t.Fatalf("violations = %#v, want invalid_response", violations)
	}
	if got := strings.Join(skipped, ","); got != "invalid_response:1" {
		t.Fatalf("skipped originals = %#v, want invalid_response:1", skipped)
	}
	if history := sampler.History(); len(history) != 0 {
		t.Fatalf("invalid reply stayed in the routing history: %#v", history)
	}
	if posts, err := board.SearchPosts(ctx, root, agentboard.PostQuery{Query: ptrString("first"), Page: agentboard.PageRequest{Limit: 10}}); err != nil || len(posts.Results) != 0 {
		t.Fatalf("skipped original posts = %#v, %v", posts, err)
	}
	consumed, err = housekeeper.RouteNext(ctx, sources[1:])
	if err != nil {
		t.Fatalf("RouteNext(later) error = %v", err)
	}
	if consumed != 1 {
		t.Fatalf("later consumed = %d, want 1", consumed)
	}
	housekeeper.CommitBatch()
	posts, err := board.SearchPosts(ctx, root, agentboard.PostQuery{Query: ptrString("second"), Page: agentboard.PageRequest{Limit: 10}})
	if err != nil || len(posts.Results) != 1 {
		t.Fatalf("later original posts = %#v, %v", posts, err)
	}
	if prompt := recorder.promptAt(1); strings.Contains(prompt, `"original":"first"`) {
		t.Fatalf("skipped batch entered the later prompt: %q", prompt)
	}
	if channels, err := board.ListChannels(ctx, root, agentboard.ChannelQuery{Query: ptrString("release"), Page: agentboard.PageRequest{Limit: 10}}); err != nil || len(channels.Results) != 1 || channels.Results[0].Description == nil || *channels.Results[0].Description != "shipping" {
		t.Fatalf("release channel = %#v, %v", channels, err)
	}
}

// guardianSkippedOriginalsRecorder captures the skipped_originals counter.
type guardianSkippedOriginalsRecorder struct {
	mu     sync.Mutex
	values []int
	tags   []map[string]string
}

func (r *guardianSkippedOriginalsRecorder) RecordDuration(string, time.Duration, map[string]string) {}

func (r *guardianSkippedOriginalsRecorder) Counter(name string, value int, tags map[string]string) {
	if name != telemetry.GuardianHousekeeperSkippedOriginalsMetric {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values = append(r.values, value)
	r.tags = append(r.tags, tags)
}

func (r *guardianSkippedOriginalsRecorder) Histogram(string, int, map[string]string) {}

func (r *guardianSkippedOriginalsRecorder) HistogramWithBounds(string, int, []float64, map[string]string) {
}

// TestGuardianHousekeeperRecordsSkippedOriginalsMetricLikeRust pins Rust
// #65777's new codex.guardian_v3.housekeeper.skipped_originals counter and the
// lifecycle wiring that feeds it.
func TestGuardianHousekeeperRecordsSkippedOriginalsMetricLikeRust(t *testing.T) {
	previous := metrics.Global()
	defer metrics.InstallGlobal(previous)
	recorder := &guardianSkippedOriginalsRecorder{}
	metrics.InstallGlobal(recorder)

	options := guardianV3HousekeeperOptions(nil, nil, 0)
	if options.SkippedOriginals == nil {
		t.Fatal("guardianV3HousekeeperOptions() did not wire SkippedOriginals")
	}
	options.SkippedOriginals("invalid_response", 3)
	options.SkippedOriginals("empty_route", 1)
	options.SkippedOriginals("missing_route", 0)

	recorder.mu.Lock()
	values := append([]int(nil), recorder.values...)
	tags := append([]map[string]string(nil), recorder.tags...)
	recorder.mu.Unlock()
	if len(values) != 2 || values[0] != 3 || values[1] != 1 {
		t.Fatalf("observed = %#v, want the skipped original counts", values)
	}
	if tags[0]["reason"] != "invalid_response" || tags[1]["reason"] != "empty_route" {
		t.Fatalf("tags = %#v, want the skip reasons", tags)
	}
}
