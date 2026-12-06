package appserver

import (
	"context"
	"math"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/state"
	"codex_go/telemetry"
)

// Rust #65313 (core/src/guardian/input_budget.rs::finalize): an accepted review
// input reports one truncation count per component and disposition, then the
// original, retained and omitted byte totals under the shared section-cost
// bucket family. A reduction that kept every byte is not an observation, and a
// reduction that kept nothing is an omission rather than a truncation.
func TestGuardianReviewTruncationAggregationLikeRust(t *testing.T) {
	metrics := state.NewTaskMetrics()
	reviewer := &modelGuardianReviewer{metrics: metrics}
	truncations := &guardianReviewTruncations{}
	// Two stages shortened the same component, so the byte totals accumulate
	// into one bucket while the count stays per component and disposition.
	truncations.record("conversation_transcript", 100, 40)
	truncations.record("conversation_transcript", 60, 20)
	truncations.record("retained_user_instructions", 80, 0)
	// No reduction at all: the observation must not be reported.
	truncations.record("permissions", 10, 10)
	truncations.record("permissions", 5, 9)
	reviewer.emitGuardianReviewTruncationMetrics(truncations)

	counters := guardianMetricRecords(metrics, telemetry.GuardianReviewTruncationMetric)
	if len(counters) != 2 {
		t.Fatalf("truncation counters = %d, want 2: %#v", len(counters), counters)
	}
	// Rust walks a BTreeMap, so components and dispositions come out sorted.
	if counters[0].Tags["component"] != "conversation_transcript" || counters[0].Tags["disposition"] != "truncated" {
		t.Fatalf("first counter tags = %#v", counters[0].Tags)
	}
	if counters[1].Tags["component"] != "retained_user_instructions" || counters[1].Tags["disposition"] != "omitted" {
		t.Fatalf("second counter tags = %#v", counters[1].Tags)
	}
	for _, counter := range counters {
		if counter.Inc != 1 {
			t.Fatalf("counter %#v = %v, want one count per bucket", counter.Tags, counter.Inc)
		}
	}

	bytesRecords := guardianMetricRecords(metrics, telemetry.GuardianReviewTruncationBytesMetric)
	if len(bytesRecords) != 6 {
		t.Fatalf("byte records = %d, want three measurements per bucket: %#v", len(bytesRecords), bytesRecords)
	}
	want := map[string]int{
		"conversation_transcript/original":    160,
		"conversation_transcript/retained":    60,
		"conversation_transcript/omitted":     100,
		"retained_user_instructions/original": 80,
		"retained_user_instructions/retained": 0,
		"retained_user_instructions/omitted":  80,
	}
	for _, record := range bytesRecords {
		key := record.Tags["component"] + "/" + record.Tags["measurement"]
		expected, ok := want[key]
		if !ok {
			t.Fatalf("unexpected byte record %#v", record.Tags)
		}
		if record.Value != expected {
			t.Fatalf("%s bytes = %v, want %d", key, record.Value, expected)
		}
		if record.Tags["disposition"] == "" {
			t.Fatalf("byte record %#v has no disposition", record.Tags)
		}
		if len(record.Boundaries) != len(telemetry.GuardianContextSectionCostBoundaries) {
			t.Fatalf("byte boundaries = %#v, want the shared section-cost family", record.Boundaries)
		}
	}

	// An input that lost nothing reports nothing.
	empty := state.NewTaskMetrics()
	(&modelGuardianReviewer{metrics: empty}).emitGuardianReviewTruncationMetrics(&guardianReviewTruncations{})
	if records := empty.Records(); len(records) != 0 {
		t.Fatalf("unreduced input reported %d records: %#v", len(records), records)
	}

	// Rust's saturating_add keeps byte totals representable.
	if got := guardianSaturatingBytes(math.MaxInt, 1); got != math.MaxInt {
		t.Fatalf("guardianSaturatingBytes(MaxInt, 1) = %d, want saturation", got)
	}
	if got := guardianSaturatingBytes(4, 3); got != 7 {
		t.Fatalf("guardianSaturatingBytes(4, 3) = %d, want 7", got)
	}
}

// guardianTruncationTestPlan enables synchronous elastic budgeting. The
// section minimums sum to the default request window, as the policy requires,
// while transcript message entries carry the caller's allowance: a small
// allowance forces the accepted input to lose bytes, a large one keeps it whole.
func guardianTruncationTestPlan(transcriptEntryTokens int) guardianReviewPlan {
	values := map[string]any{
		"features": map[string]any{
			"guardianv2": map[string]any{
				"sync_elastic_budgeting": true,
				"sync_elastic_sections": map[string]any{
					"transcript_messages": map[string]any{
						"min_total_section_tokens": 4_000,
						"max_section_entry_tokens": transcriptEntryTokens,
					},
					"transcript_tools": map[string]any{
						"min_total_section_tokens": 114_100,
						"max_section_entry_tokens": 1,
					},
				},
			},
		},
	}
	return guardianReviewPlan{Prepared: &guardianReviewerPreparedOptions{Config: &config.Config{Values: values}}}
}

// TestGuardianReviewReportsAcceptedInputTruncationsLikeRust drives a real
// elastic review: the accepted composition loses part of the transcript entry,
// so the reviewer reports that reduction for the component that supplied the
// evidence. A request whose entries all fit reports nothing.
func TestGuardianReviewReportsAcceptedInputTruncationsLikeRust(t *testing.T) {
	evidence := strings.Repeat("evidence line ", 400)
	review := func(sectionTokens int) *state.TaskMetrics {
		t.Helper()
		metrics := state.NewTaskMetrics()
		reviewer := &modelGuardianReviewer{
			agent: guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
				return &model.AgentResponse{Message: guardianDecisionDurationAssessment}, nil
			}),
			store:      state.NewReviewStore(),
			metrics:    metrics,
			reviewPlan: func(string, string) guardianReviewPlan { return guardianTruncationTestPlan(sectionTokens) },
			transcriptSelection: func(string, guardianTranscriptBudgeting) guardianTranscriptSelection {
				return guardianTranscriptSelection{Entries: []state.GuardianTranscriptEntry{
					{Author: "user", LineRole: "user", Text: evidence},
				}}
			},
		}
		decision, message, err := reviewer.Review(context.Background(), "thread-truncation", "turn-truncation", "call-truncation",
			state.Action{Type: "command", Command: "ls", CWD: t.TempDir()})
		if err != nil {
			t.Fatalf("Review() error = %v", err)
		}
		if decision != state.DecisionApproved {
			t.Fatalf("decision = %q (%s), want approved", decision, message)
		}
		return metrics
	}

	truncated := guardianMetricRecords(review(150), telemetry.GuardianReviewTruncationMetric)
	var bucket *state.TaskMetric
	for _, record := range truncated {
		if record.Tags["component"] == "conversation_transcript" && record.Tags["disposition"] == "truncated" {
			bucket = record
		}
	}
	if bucket == nil {
		t.Fatalf("no conversation_transcript truncation reported: %#v", truncated)
	}
	if bucket.Inc != 1 {
		t.Fatalf("truncation count = %v, want one per component and disposition", bucket.Inc)
	}

	fitted := review(4_000)
	if counters := guardianMetricRecords(fitted, telemetry.GuardianReviewTruncationMetric); len(counters) != 0 {
		t.Fatalf("a fitting request reported %d truncations: %#v", len(counters), counters)
	}
}

// guardianTruncationBucket returns the truncation counter for one component and
// disposition, or nil when the accepted input recorded none.
func guardianTruncationBucket(metrics *state.TaskMetrics, component, disposition string) *state.TaskMetric {
	for _, record := range guardianMetricRecords(metrics, telemetry.GuardianReviewTruncationMetric) {
		if record.Tags["component"] == component && record.Tags["disposition"] == disposition {
			return record
		}
	}
	return nil
}

// guardianTruncationBucketBytes reads the original and retained byte totals of
// one bucket back from its measurements.
func guardianTruncationBucketBytes(metrics *state.TaskMetrics, component, disposition string) (int, int) {
	originalBytes, retainedBytes := 0, 0
	for _, record := range guardianMetricRecords(metrics, telemetry.GuardianReviewTruncationBytesMetric) {
		if record.Tags["component"] != component || record.Tags["disposition"] != disposition {
			continue
		}
		switch record.Tags["measurement"] {
		case "original":
			originalBytes = record.Value
		case "retained":
			retainedBytes = record.Value
		}
	}
	return originalBytes, retainedBytes
}

// Rust #65313 reports image selection as transcript_image omitted bytes, so the
// fixed-budget fallbacks must surface what they dropped.
func TestGuardianImageSelectionReportsOmittedBytesLikeRust(t *testing.T) {
	image := func(url string) any {
		return map[string]any{"type": "image", "image_url": url}
	}
	items := []any{
		map[string]any{"type": "message", "content": "text evidence"},
		image("first-image"),
		image("second-image"),
		map[string]any{"type": "message", "content": "later text"},
	}
	kept, refs, omitted := guardianRetainLastImageItem(items)
	if len(kept) != 3 || len(refs) != 1 || refs[0].Ref != "second-image" {
		t.Fatalf("retain last = %#v refs %#v, want only the last image kept", kept, refs)
	}
	if omitted != len("first-image") {
		t.Fatalf("omitted bytes = %d, want the dropped reference's bytes", omitted)
	}
	dropped, omitted := guardianDropImageItems(kept)
	if len(dropped) != 2 || omitted != len("second-image") {
		t.Fatalf("drop images = %#v (omitted %d), want the text evidence kept", dropped, omitted)
	}
	if _, _, none := guardianRetainLastImageItem(dropped); none != 0 {
		t.Fatalf("image-free items omitted %d bytes, want 0", none)
	}
}

// merge folds the entry-level reductions into the composition's buckets, which
// is how one accepted request reports both stages.
func TestGuardianTruncationMergeLikeRust(t *testing.T) {
	composition := &guardianReviewTruncations{}
	composition.record("conversation_transcript", 100, 60)
	entries := &guardianReviewTruncations{}
	entries.record("conversation_transcript", 40, 0)
	composition.merge(entries)

	metrics := state.NewTaskMetrics()
	(&modelGuardianReviewer{metrics: metrics}).emitGuardianReviewTruncationMetrics(composition)
	if bucket := guardianTruncationBucket(metrics, "conversation_transcript", "truncated"); bucket == nil {
		t.Fatal("merged composition lost its truncated bucket")
	}
	if bucket := guardianTruncationBucket(metrics, "conversation_transcript", "omitted"); bucket == nil {
		t.Fatal("merged entry reductions lost their omitted bucket")
	}
	if original, retained := guardianTruncationBucketBytes(metrics, "conversation_transcript", "truncated"); original != 100 || retained != 60 {
		t.Fatalf("truncated bytes = %d/%d, want the composition's totals", retained, original)
	}

	// Merging into a nil sibling is a no-op rather than a panic.
	var nilTruncations *guardianReviewTruncations
	nilTruncations.merge(composition)
	composition.merge(nil)
}
