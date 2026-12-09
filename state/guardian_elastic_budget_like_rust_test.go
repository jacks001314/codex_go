package state

import (
	"encoding/json"
	"testing"
)

// TestGuardianElasticSectionConfigValidatesEntryLimitsLikeRust covers Rust
// #58123: elastic section policies round-trip and reject empty quotas,
// oversized entries and minimums that cannot hold one capped entry.
func TestGuardianElasticSectionConfigValidatesEntryLimitsLikeRust(t *testing.T) {
	cap := GuardianMaxTextPartEstimatedTokens
	valid := map[string]any{
		"sections": map[string]any{
			"transcript_tools": map[string]any{
				"min_total_section_tokens": cap,
				"max_section_entry_tokens": cap,
			},
		},
	}
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("Marshal error = %v", err)
	}
	var parsed GuardianElasticBudgetConfig
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("Unmarshal error = %v", err)
	}
	roundTrip, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("Marshal parsed error = %v", err)
	}
	var want, got any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("Unmarshal want error = %v", err)
	}
	if err := json.Unmarshal(roundTrip, &got); err != nil {
		t.Fatalf("Unmarshal got error = %v", err)
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if string(wantJSON) != string(gotJSON) {
		t.Fatalf("round trip = %s, want %s", gotJSON, wantJSON)
	}
	limits := parsed.Sections[GuardianElasticSectionTranscriptTools]
	if limits.MinTotalSectionTokens != cap || limits.MaxSectionEntryTokens != cap {
		t.Fatalf("limits = %#v", limits)
	}

	for _, tc := range []struct {
		minimum  int
		entryCap int
	}{
		{0, cap},
		{cap, 0},
		{cap - 1, cap},
	} {
		invalid := map[string]any{
			"sections": map[string]any{
				"transcript_tools": map[string]any{
					"min_total_section_tokens": tc.minimum,
					"max_section_entry_tokens": tc.entryCap,
				},
			},
		}
		body, err := json.Marshal(invalid)
		if err != nil {
			t.Fatalf("Marshal invalid error = %v", err)
		}
		var decoded GuardianElasticBudgetConfig
		if err := json.Unmarshal(body, &decoded); err == nil {
			t.Fatalf("decoded invalid limits min=%d entry=%d", tc.minimum, tc.entryCap)
		}
	}

	unknownSection := []byte(`{"sections":{"unknown_group":{"min_total_section_tokens":1,"max_section_entry_tokens":1}}}`)
	var decoded GuardianElasticBudgetConfig
	if err := json.Unmarshal(unknownSection, &decoded); err == nil {
		t.Fatal("decoded an unknown elastic section")
	}
	unknownField := []byte(`{"sections":{},"extra":true}`)
	if err := json.Unmarshal(unknownField, &decoded); err == nil {
		t.Fatal("decoded an unknown config field")
	}
	if _, err := NewGuardianElasticSectionLimits(cap, cap); err != nil {
		t.Fatalf("NewGuardianElasticSectionLimits() error = %v", err)
	}
	// Rust #65071: an entry cap may exceed the delivery part size as long as it
	// fits the section minimum; delivery splits the entry into bounded parts.
	if _, err := NewGuardianElasticSectionLimits(cap+5, cap+1); err != nil {
		t.Fatalf("entry cap above the part size error = %v", err)
	}
}

// TestGuardianSynchronousElasticBudgetMatchesRustLikeRust pins the built-in
// synchronous policy table from Rust #66443 (`ElasticBudgetConfig::synchronous`):
// four total-bounded groups carry a section ceiling, nine demand-only groups
// reserve a minimum, and the two opt-in-only groups stay at zero.
func TestGuardianSynchronousElasticBudgetMatchesRustLikeRust(t *testing.T) {
	want := map[GuardianElasticSection]struct {
		minimum int
		entry   int
		maximum int
	}{
		GuardianElasticSectionTranscriptMessages:       {20_000, 5_000, 20_000},
		GuardianElasticSectionTranscriptTools:          {10_000, 1_000, 10_000},
		GuardianElasticSectionRootConversationMessages: {16_000, 1_000, 16_000},
		GuardianElasticSectionNodeReplEvidence:         {12_000, 6_000, 12_000},
		GuardianElasticSectionRetainedUserInstructions: {16_000, 900, 0},
		GuardianElasticSectionTrustedUserAnswers:       {8_000, 8_000, 0},
		GuardianElasticSectionSenderUserMessages:       {8_000, 8_000, 0},
		GuardianElasticSectionPlannedAction:            {4_000, 4_000, 0},
		GuardianElasticSectionPreviousReviews:          {8_000, 8_000, 0},
		GuardianElasticSectionTrustedTools:             {2_000, 2_000, 0},
		GuardianElasticSectionTrustedSkills:            {2_000, 2_000, 0},
		GuardianElasticSectionTranscriptImages:         {20_000, 9_000, 0},
		GuardianElasticSectionPermissionContext:        {2_000, 2_000, 0},
	}
	policy, err := GuardianSynchronousElasticBudget()
	if err != nil {
		t.Fatalf("GuardianSynchronousElasticBudget() error = %v", err)
	}
	if len(policy.Sections) != len(want) {
		t.Fatalf("built-in policy declares %d sections, want %d", len(policy.Sections), len(want))
	}
	for section, limits := range want {
		got := policy.SectionLimits(section)
		if got.MinTotalSectionTokens != limits.minimum || got.MaxSectionEntryTokens != limits.entry {
			t.Fatalf("%s limits = %#v, want minimum %d entry %d", section, got, limits.minimum, limits.entry)
		}
		switch {
		case limits.maximum == 0 && got.MaxTotalSectionTokens != nil:
			t.Fatalf("%s total cap = %d, want the request budget", section, *got.MaxTotalSectionTokens)
		case limits.maximum != 0 && (got.MaxTotalSectionTokens == nil || *got.MaxTotalSectionTokens != limits.maximum):
			t.Fatalf("%s total cap = %#v, want %d", section, got.MaxTotalSectionTokens, limits.maximum)
		}
	}
	// Groups the built-in policy omits keep the zero reservation from Rust
	// #60914/#63368 instead of the instruction fallback.
	for _, section := range []GuardianElasticSection{
		GuardianElasticSectionTranscriptSelectedExecResults,
		GuardianElasticSectionTranscriptAudio,
	} {
		if got := policy.SectionLimits(section); got != (GuardianElasticSectionLimits{}) {
			t.Fatalf("%s limits = %#v, want zero", section, got)
		}
	}
	// The minimums spend the nominal budget exactly, so the policy validates.
	if total := policy.TotalMinimumTokens(); total != GuardianElasticDefaultMaxInputTokens {
		t.Fatalf("built-in minimums total = %d, want %d", total, GuardianElasticDefaultMaxInputTokens)
	}
	if err := policy.Validate(); err != nil {
		t.Fatalf("built-in policy validate error = %v", err)
	}
}
