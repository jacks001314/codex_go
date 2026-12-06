package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/model"
	"codex_go/state"
)

// guardianFeedbackRecordsForReview drives one review and returns the records the
// reviewer exported, plus the review ID it announced when preparation started.
func guardianFeedbackRecordsForReview(t *testing.T, reviewer *modelGuardianReviewer, action state.Action) ([]guardianReviewFeedbackRecord, string) {
	t.Helper()
	resetGuardianFeedbackRecordsForTest()
	t.Cleanup(resetGuardianFeedbackRecordsForTest)
	var reviewID string
	var records []guardianReviewFeedbackRecord
	reviewer.feedbackCaptureEnabled = func(string) bool { return true }
	reviewer.notify = func(_ string, event *state.Event) {
		if event != nil && reviewID == "" && event.Status == state.StatusInProgress {
			reviewID = event.ID
		}
	}
	reviewer.persistFeedback = func(_ string, record []byte) {
		var parsed guardianReviewFeedbackRecord
		if err := json.Unmarshal(record, &parsed); err != nil {
			t.Fatalf("record did not parse: %v (%q)", err, record)
		}
		records = append(records, parsed)
	}
	if _, _, _, err := reviewer.review(context.Background(), "thread", "turn", "call", action); err != nil {
		t.Fatalf("review error = %v", err)
	}
	return records, reviewID
}

func guardianFeedbackRecordField(t *testing.T, data []byte, key string) (any, bool) {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("record did not parse: %v (%q)", err, data)
	}
	value, ok := decoded[key]
	return value, ok
}

// Rust #65276: a turn can hold several reviews and reconsideration can produce
// several responses for one review, so a failure report names the review and
// the provider request/response that produced the recorded decision.
func TestGuardianReviewFeedbackCarriesReviewAndProviderIDsLikeRust(t *testing.T) {
	resetGuardianFeedbackRecordsForTest()
	t.Cleanup(resetGuardianFeedbackRecordsForTest)
	action := state.Action{Type: "command", Command: "rm -rf build", CWD: "/repo"}
	capture := &guardianReviewFeedbackCapture{
		model:    "review-model",
		reviewID: "review-7",
	}
	capture.selectResponse(&model.AgentResponse{
		Message:    guardianDenyAssessment,
		RequestID:  "req-verdict",
		ResponseID: "verdict",
	})
	data := capture.record("thread-ids", "turn-1", guardianReviewMetricAttribution{TerminalStatus: "denied", FailureReason: "none"}, action)
	if len(data) == 0 {
		t.Fatal("record() returned no bytes for a denial")
	}
	records := parseGuardianFeedbackAttachment(t, guardianReviewFailuresAttachment([]string{"thread-ids"}))
	if len(records) != 1 {
		t.Fatalf("records = %#v, want one denial", records)
	}
	record := records[0]
	if record.ReviewID == nil || *record.ReviewID != "review-7" {
		t.Fatalf("review_id = %#v, want review-7", record.ReviewID)
	}
	if record.ReviewerRequestID == nil || *record.ReviewerRequestID != "req-verdict" {
		t.Fatalf("reviewer_request_id = %#v, want req-verdict", record.ReviewerRequestID)
	}
	if record.ReviewerResponseID == nil || *record.ReviewerResponseID != "verdict" {
		t.Fatalf("reviewer_response_id = %#v, want verdict", record.ReviewerResponseID)
	}
	if record.Status != "denied" || record.Decision == nil || *record.Decision != guardianDenyAssessment {
		t.Fatalf("record = %#v, want the raw denial", record)
	}
}

// Rust serializes the correlation fields unconditionally, so a review without a
// provider response still writes the keys with a null value.
func TestGuardianReviewFeedbackKeepsUnknownCorrelationFieldsNullLikeRust(t *testing.T) {
	resetGuardianFeedbackRecordsForTest()
	t.Cleanup(resetGuardianFeedbackRecordsForTest)
	action := state.Action{Type: "command", Command: "rm -rf build", CWD: "/repo"}
	capture := &guardianReviewFeedbackCapture{decisionText: guardianDenyAssessment}
	data := capture.record("thread-unknown", "turn-1", guardianReviewMetricAttribution{TerminalStatus: "denied", FailureReason: "none"}, action)
	if len(data) == 0 {
		t.Fatal("record() returned no bytes for a denial")
	}
	for _, key := range []string{"review_id", "reviewer_request_id", "reviewer_response_id"} {
		value, ok := guardianFeedbackRecordField(t, data, key)
		if !ok {
			t.Fatalf("%s missing from %s", key, data)
		}
		if value != nil {
			t.Fatalf("%s = %#v, want null", key, value)
		}
	}
}

// Rust #65276: a reconsidered denial reports the IDs of the second response,
// while a retry that cannot replace the denial keeps the original denial and
// its IDs.
func TestGuardianReconsiderationReportsTheSelectedDenialIDsLikeRust(t *testing.T) {
	action := state.Action{Type: "command", Command: "ls", CWD: t.TempDir()}

	t.Run("valid second denial replaces the reported IDs", func(t *testing.T) {
		calls := 0
		reviewer := &modelGuardianReviewer{
			agent: guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
				calls++
				if calls == 1 {
					return &model.AgentResponse{
						Message:    guardianReconsiderationAssessment("deny", "first"),
						RequestID:  "req-first",
						ResponseID: "first-denial",
					}, nil
				}
				return &model.AgentResponse{
					Message:    guardianReconsiderationAssessment("deny", "second"),
					RequestID:  "req-second",
					ResponseID: "second-denial",
				}, nil
			}),
			store:      state.NewReviewStore(),
			reviewPlan: func(string, string) guardianReviewPlan { return guardianReconsiderationPlan(true, "") },
		}
		records, reviewID := guardianFeedbackRecordsForReview(t, reviewer, action)
		if calls != 2 {
			t.Fatalf("agent calls = %d, want the reconsideration attempt", calls)
		}
		if len(records) != 1 {
			t.Fatalf("records = %#v, want one denial", records)
		}
		record := records[0]
		if record.ReviewerResponseID == nil || *record.ReviewerResponseID != "second-denial" {
			t.Fatalf("reviewer_response_id = %#v, want the selected second denial", record.ReviewerResponseID)
		}
		if record.ReviewerRequestID == nil || *record.ReviewerRequestID != "req-second" {
			t.Fatalf("reviewer_request_id = %#v, want req-second", record.ReviewerRequestID)
		}
		if record.Decision == nil || *record.Decision != guardianReconsiderationAssessment("deny", "second") {
			t.Fatalf("decision = %#v, want the second denial", record.Decision)
		}
		if reviewID == "" || record.ReviewID == nil || *record.ReviewID != reviewID {
			t.Fatalf("review_id = %#v, want the announced review %q", record.ReviewID, reviewID)
		}
	})

	t.Run("invalid retry keeps the original denial IDs", func(t *testing.T) {
		calls := 0
		reviewer := &modelGuardianReviewer{
			agent: guardianAgentFunc(func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
				calls++
				if calls == 1 {
					return &model.AgentResponse{
						Message:    guardianReconsiderationAssessment("deny", "first"),
						RequestID:  "req-first",
						ResponseID: "first-denial",
					}, nil
				}
				return &model.AgentResponse{
					Message:    "not an assessment",
					RequestID:  "req-broken",
					ResponseID: "broken-retry",
				}, nil
			}),
			store:      state.NewReviewStore(),
			reviewPlan: func(string, string) guardianReviewPlan { return guardianReconsiderationPlan(true, "") },
		}
		records, _ := guardianFeedbackRecordsForReview(t, reviewer, action)
		if calls != 2 {
			t.Fatalf("agent calls = %d, want the failed reconsideration attempt", calls)
		}
		if len(records) != 1 {
			t.Fatalf("records = %#v, want one denial", records)
		}
		record := records[0]
		if record.Status != "denied" {
			t.Fatalf("status = %q, want denied", record.Status)
		}
		if record.ReviewerResponseID == nil || *record.ReviewerResponseID != "first-denial" {
			t.Fatalf("reviewer_response_id = %#v, want the standing first denial", record.ReviewerResponseID)
		}
		if record.ReviewerRequestID == nil || *record.ReviewerRequestID != "req-first" {
			t.Fatalf("reviewer_request_id = %#v, want req-first", record.ReviewerRequestID)
		}
		if record.Decision == nil || !strings.Contains(*record.Decision, "first") {
			t.Fatalf("decision = %#v, want the first denial", record.Decision)
		}
	})
}
