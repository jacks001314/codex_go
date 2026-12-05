package appserver

import (
	"context"
	"sync"
	"testing"
	"time"

	"codex_go/agentboard"
	"codex_go/metrics"
	"codex_go/telemetry"
)

// descriptionBytesRecorder captures the bounded histogram observations the
// housekeeper emits for generated channel descriptions.
type descriptionBytesRecorder struct {
	mu     sync.Mutex
	values []int
	bounds [][]float64
	tags   []map[string]string
}

func (r *descriptionBytesRecorder) RecordDuration(string, time.Duration, map[string]string) {}

func (r *descriptionBytesRecorder) Counter(string, int, map[string]string) {}

func (r *descriptionBytesRecorder) Histogram(string, int, map[string]string) {}

func (r *descriptionBytesRecorder) HistogramWithBounds(name string, value int, boundaries []float64, tags map[string]string) {
	if name != telemetry.GuardianHousekeeperDescriptionBytesMetric {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values = append(r.values, value)
	r.bounds = append(r.bounds, append([]float64(nil), boundaries...))
	r.tags = append(r.tags, tags)
}

func guardianDescriptionBytesBatch() agentboard.GuardianRoutingBatch {
	return agentboard.GuardianRoutingBatch{
		Catalog: map[string]*string{"calendar": nil, "mail": nil},
		Sources: []agentboard.GuardianRoutingSource{{
			ID:   agentboard.GuardianEvidenceID{Ordinal: 1},
			Text: `{"id":{"ordinal":1},"original":"hello"}`,
		}},
	}
}

// TestHousekeeperRecordsGeneratedDescriptionBytesLikeRust covers Rust #65727:
// every description a routing answer generates is measured before the
// housekeeper filters, deduplicates or truncates it, with Rust's histogram
// boundaries and no tags.
func TestHousekeeperRecordsGeneratedDescriptionBytesLikeRust(t *testing.T) {
	previous := metrics.Global()
	defer metrics.InstallGlobal(previous)
	recorder := &descriptionBytesRecorder{}
	metrics.InstallGlobal(recorder)

	// The repeated channel and the padded description would lose their
	// generated sizes to housekeeper deduplication and filtering.
	answer := `{"routes":[{"id":1,"channels":["calendar"]}],"descriptions":[` +
		`{"channel":"calendar","description":"spaced calendar digest"},` +
		`{"channel":"calendar","description":"duplicate calendar digest"},` +
		`{"channel":" mail ","description":"  padded mail digest  "}]}`
	decider, err := NewGuardianRoutingDecider(
		func(ctx context.Context, instructions string, input string) (string, error) { return answer, nil },
		GuardianV3DeciderOptions{DescriptionBytes: recordGuardianHousekeeperDescriptionBytes},
	)
	if err != nil {
		t.Fatalf("NewGuardianRoutingDecider() error = %v", err)
	}
	decision, err := decider(context.Background(), guardianDescriptionBytesBatch())
	if err != nil {
		t.Fatalf("decider() error = %v, want the raw updates retained for repair", err)
	}
	if len(decision.Descriptions) != 3 || decision.Descriptions[0].Description != "spaced calendar digest" {
		t.Fatalf("descriptions = %#v, want every generated update", decision.Descriptions)
	}

	recorder.mu.Lock()
	values := append([]int(nil), recorder.values...)
	bounds := append([][]float64(nil), recorder.bounds...)
	tags := append([]map[string]string(nil), recorder.tags...)
	recorder.mu.Unlock()
	want := []int{
		len("spaced calendar digest"),
		len("duplicate calendar digest"),
		len("  padded mail digest  "),
	}
	if len(values) != len(want) {
		t.Fatalf("observed = %#v, want %#v", values, want)
	}
	for i, size := range want {
		if values[i] != size {
			t.Fatalf("observed[%d] = %d, want the generated %d bytes", i, values[i], size)
		}
		if len(bounds[i]) != len(guardianHousekeeperDescriptionBytesBoundaries) || bounds[i][2] != 128 {
			t.Fatalf("bounds[%d] = %#v", i, bounds[i])
		}
		if len(tags[i]) != 0 {
			t.Fatalf("tags[%d] = %#v, want none", i, tags[i])
		}
	}
}

// TestRoutingDecisionKeepsParsingWithoutDescriptionObserverLikeRust keeps the
// plain parser working when no host measures descriptions.
func TestRoutingDecisionKeepsParsingWithoutDescriptionObserverLikeRust(t *testing.T) {
	decision, err := ParseGuardianRoutingDecision(`{"routes":[{"id":1,"channels":["calendar"]}],"descriptions":[{"channel":"calendar","description":"digest"}]}`)
	if err != nil {
		t.Fatalf("ParseGuardianRoutingDecision() error = %v", err)
	}
	if len(decision.Descriptions) != 1 || decision.Descriptions[0].Description != "digest" {
		t.Fatalf("decision = %#v", decision)
	}
}
