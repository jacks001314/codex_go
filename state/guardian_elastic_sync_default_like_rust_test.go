package state

import (
	"strings"
	"testing"
)

// Mirrors Rust #66443's behavior gate: a host without a `sync_elastic_budgeting`
// override gets the built-in synchronous policy, and that policy carries a long
// verified user answer which fixed capture drops. Rust's
// guardians_retain_evidence_after_compaction_and_resume asserts the same split
// between the synchronous reviewer (built-in elastic) and the asynchronous one
// (fixed capture).
func TestGuardianSynchronousDefaultBudgetKeepsLongVerifiedAnswerLikeRust(t *testing.T) {
	answer := strings.Repeat("Never publish this repository publicly. ", 200)
	retained := guardianElasticVerifiedAnswerContext(t, "call-1", answer)
	action := Action{Type: "command", Command: "echo hello", CWD: "/workspace"}
	options := BuildPromptOptions{RetainedContext: retained, Presentation: ActionPresentationSyncFull}

	// Fixed capture, which an explicit `sync_elastic_budgeting = false` selects,
	// cannot keep the answer and says so.
	fixedParts, _, err := BuildPromptPartsWithSectionCosts(action, nil, options)
	if err != nil {
		t.Fatalf("BuildPromptPartsWithSectionCosts() error = %v", err)
	}
	fixedText := guardianElasticRenderedText(fixedParts)
	if strings.Contains(fixedText, answer) {
		t.Fatalf("fixed capture delivered the %d byte verified answer", len(answer))
	}
	if !strings.Contains(fixedText, "some verified user answers are unavailable") {
		t.Fatal("fixed capture dropped the answer without the incomplete-evidence notice")
	}

	builtIn, err := GuardianSynchronousElasticBudget()
	if err != nil {
		t.Fatalf("GuardianSynchronousElasticBudget() error = %v", err)
	}
	if total := builtIn.TotalMinimumTokens(); total != GuardianElasticDefaultMaxInputTokens {
		t.Fatalf("built-in policy minimums = %d, want %d", total, GuardianElasticDefaultMaxInputTokens)
	}
	elasticParts, _, err := BuildGuardianElasticPromptPartsWithSectionCosts(
		action,
		nil,
		options,
		builtIn,
		GuardianElasticRequestBudget{MaxInputTokens: GuardianElasticDefaultMaxInputTokens},
		GuardianBudgetOmissionNotice,
	)
	if err != nil {
		t.Fatalf("BuildGuardianElasticPromptPartsWithSectionCosts() error = %v", err)
	}
	elasticText := guardianElasticRenderedText(elasticParts)
	if !strings.Contains(elasticText, answer) {
		t.Fatalf("built-in synchronous policy dropped the %d byte verified answer", len(answer))
	}
	if strings.Contains(elasticText, "some verified user answers are unavailable") {
		t.Fatal("built-in synchronous policy reported the delivered answer as unavailable")
	}
}
