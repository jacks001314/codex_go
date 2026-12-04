package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/agentboard"
)

// Rust #65610: the routing batch tells the model how many routes it must answer
// with, and a wrong count is sampled again before anything reaches the board.
func TestGuardianRoutingInputCarriesSourceCountLikeRust(t *testing.T) {
	input, err := GuardianHousekeeperInputJSON(agentboard.GuardianRoutingBatch{
		Catalog: map[string]*string{"ops": ptrString("deployments")},
		Sources: []agentboard.GuardianRoutingSource{
			{ID: agentboard.GuardianEvidenceID{Ordinal: 1}, Text: `{"original":1}`},
			{ID: agentboard.GuardianEvidenceID{Ordinal: 2}, Text: `{"original":2}`},
		},
	}, 0)
	if err != nil {
		t.Fatalf("GuardianHousekeeperInputJSON() error = %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &decoded); err != nil {
		t.Fatalf("routing input is not JSON: %v", err)
	}
	if got := string(decoded["source_count"]); got != "2" {
		t.Fatalf("source_count = %s, want 2", got)
	}
}

// Rust #65610 `housekeeping_retries_incomplete_response_before_publication`: one
// wrong route count is sampled again with the same input, and only the corrected
// answer is returned.
func TestGuardianV3HousekeeperSamplerRetriesWrongRouteCountLikeRust(t *testing.T) {
	recorder := &guardianSamplerRecorder{answers: []string{`{"routes":[["ops"]]}`, `{"routes":[["ops"],["ci"]]}`}}
	var violations []string
	sampler, _ := newGuardianSamplerForTest(recorder, GuardianV3HousekeeperSamplerOptions{
		InputLimit:      100000,
		OutputViolation: func(reason string) { violations = append(violations, reason) },
	})
	answer, err := sampler.Sample(context.Background(), "route the evidence", `{"source_count":2,"catalog":{},"sources":[]}`)
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	if answer != `{"routes":[["ops"],["ci"]]}` {
		t.Fatalf("Sample() answer = %q, want the retried answer", answer)
	}
	if recorder.callCount() != 2 {
		t.Fatalf("model calls = %d, want the batch retried once", recorder.callCount())
	}
	if recorder.promptAt(0) != recorder.promptAt(1) {
		t.Fatalf("retry input changed: %q then %q", recorder.promptAt(0), recorder.promptAt(1))
	}
	if len(violations) != 1 || violations[0] != "route_count" {
		t.Fatalf("violations = %#v, want one route_count", violations)
	}
}

// Rust #65610: a second wrong count fails the batch instead of publishing a
// partial routing answer.
func TestGuardianV3HousekeeperSamplerFailsAfterTwoWrongRouteCountsLikeRust(t *testing.T) {
	recorder := &guardianSamplerRecorder{answers: []string{`{"routes":[["ops"]]}`, `{"routes":[["ops"]]}`}}
	var violations []string
	sampler, _ := newGuardianSamplerForTest(recorder, GuardianV3HousekeeperSamplerOptions{
		InputLimit:      100000,
		OutputViolation: func(reason string) { violations = append(violations, reason) },
	})
	_, err := sampler.Sample(context.Background(), "route the evidence", `{"source_count":3,"catalog":{},"sources":[]}`)
	if err == nil || !strings.Contains(err.Error(), "wrong number of routes twice") {
		t.Fatalf("Sample() error = %v, want the twice-wrong-count failure", err)
	}
	if recorder.callCount() != 2 {
		t.Fatalf("model calls = %d, want exactly one retry", recorder.callCount())
	}
	if len(violations) != 2 || violations[0] != "route_count" || violations[1] != "route_count" {
		t.Fatalf("violations = %#v, want two route_count reports", violations)
	}
	if history := sampler.History(); len(history) != 0 {
		t.Fatalf("history = %#v, want the failed batch abandoned", history)
	}
}

// An answer the routing parser cannot read is a decoding error, not a count
// mismatch, so it is never retried.
func TestGuardianV3HousekeeperSamplerDoesNotRetryUnreadableAnswerLikeRust(t *testing.T) {
	recorder := &guardianSamplerRecorder{answers: []string{`not json`, `{"routes":[["ops"]]}`}}
	sampler, _ := newGuardianSamplerForTest(recorder, GuardianV3HousekeeperSamplerOptions{InputLimit: 100000})
	answer, err := sampler.Sample(context.Background(), "route the evidence", `{"source_count":1,"catalog":{},"sources":[]}`)
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	if answer != "not json" {
		t.Fatalf("Sample() answer = %q, want the unreadable answer passed through", answer)
	}
	if recorder.callCount() != 1 {
		t.Fatalf("model calls = %d, want no retry", recorder.callCount())
	}
}
