package config

import (
	"os"
	"strings"
	"testing"

	codexctx "codex_go/context"
	"codex_go/retainedctx"
	"codex_go/state"
)

// TestOnlySyncUsesElasticBudgetingByDefaultLikeRust covers Rust #66443:
// synchronous Guardian reviews select the built-in elastic policy when the switch
// is unset, an explicit false keeps fixed budgeting, and asynchronous elastic
// budgeting still requires an explicit opt-in.
func TestOnlySyncUsesElasticBudgetingByDefaultLikeRust(t *testing.T) {
	load := func(t *testing.T, body string) *Config {
		t.Helper()
		home := t.TempDir()
		if err := os.WriteFile(ConfigPath(home), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadWithOptions(home, nil)
		if err != nil {
			t.Fatalf("LoadWithOptions() error = %v", err)
		}
		return cfg
	}

	t.Run("unset switch uses the built-in sync policy", func(t *testing.T) {
		cfg := load(t, "[features.guardianv2]\nenabled = true\n")
		sync, err := cfg.GuardianSyncElasticBudget()
		if err != nil {
			t.Fatalf("GuardianSyncElasticBudget() error = %v", err)
		}
		if sync == nil {
			t.Fatal("GuardianSyncElasticBudget() = nil, want the built-in policy")
		}
		if err := sync.Validate(); err != nil {
			t.Fatalf("built-in policy validate error = %v", err)
		}
		// The built-in minimums reserve exactly the nominal Guardian budget.
		if total := sync.TotalMinimumTokens(); total != state.GuardianElasticDefaultMaxInputTokens {
			t.Fatalf("built-in policy minimums total = %d, want %d", total, state.GuardianElasticDefaultMaxInputTokens)
		}
		if got := cfg.GuardianContextBudgeting(); got != codexctx.GuardianContextBudgetingElastic {
			t.Fatalf("GuardianContextBudgeting() = %v, want elastic", got)
		}
		if policy := cfg.GuardianRetentionPolicy(); policy == nil {
			t.Fatal("GuardianRetentionPolicy() = nil, want the elastic-derived limits")
		}
		if async, err := cfg.GuardianAsyncElasticBudget(); err != nil || async != nil {
			t.Fatalf("GuardianAsyncElasticBudget() = %#v, %v, want nil (opt-in only)", async, err)
		}
		// Rust #66443 keeps TranscriptMessages at 20k/5k and TrustedUserAnswers
		// as a single 8k entry.
		messages := sync.SectionLimits(state.GuardianElasticSectionTranscriptMessages)
		if messages.MinTotalSectionTokens != 20000 || messages.MaxSectionEntryTokens != 5000 {
			t.Fatalf("transcript messages limits = %#v", messages)
		}
		if messages.MaxTotalSectionTokens == nil || *messages.MaxTotalSectionTokens != 20000 {
			t.Fatalf("transcript messages total cap = %#v, want 20000", messages.MaxTotalSectionTokens)
		}
		answers := sync.SectionLimits(state.GuardianElasticSectionTrustedUserAnswers)
		if answers.MinTotalSectionTokens != 8000 || answers.MaxSectionEntryTokens != 8000 {
			t.Fatalf("trusted user answers limits = %#v", answers)
		}
		// Groups the built-in policy omits keep their zero reservation.
		selected := sync.SectionLimits(state.GuardianElasticSectionTranscriptSelectedExecResults)
		if selected.MinTotalSectionTokens != 0 || selected.MaxSectionEntryTokens != 0 {
			t.Fatalf("selected exec results limits = %#v, want zero", selected)
		}
	})

	t.Run("hosts without a guardianv2 policy use the built-in default", func(t *testing.T) {
		// Rust resolves the built-in policy whenever `sync_elastic_budgeting` is
		// absent, including configurations that never mention guardianv2.
		for name, body := range map[string]string{
			"empty config":     "",
			"bare switch":      "features.guardianv2 = true\n",
			"unrelated fields": "model = \"gpt-5\"\n",
		} {
			t.Run(name, func(t *testing.T) {
				cfg := load(t, body)
				sync, err := cfg.GuardianSyncElasticBudget()
				if err != nil || sync == nil {
					t.Fatalf("GuardianSyncElasticBudget() = %#v, %v, want the built-in policy", sync, err)
				}
				if got := cfg.GuardianContextBudgeting(); got != codexctx.GuardianContextBudgetingElastic {
					t.Fatalf("GuardianContextBudgeting() = %v, want elastic", got)
				}
			})
		}
	})
	t.Run("explicit false keeps fixed budgeting", func(t *testing.T) {
		cfg := load(t, "[features.guardianv2]\nenabled = true\nsync_elastic_budgeting = false\n")
		sync, err := cfg.GuardianSyncElasticBudget()
		if err != nil || sync != nil {
			t.Fatalf("GuardianSyncElasticBudget() = %#v, %v, want nil", sync, err)
		}
		if got := cfg.GuardianContextBudgeting(); got != codexctx.GuardianContextBudgetingFixed {
			t.Fatalf("GuardianContextBudgeting() = %v, want fixed", got)
		}
		if policy := cfg.GuardianRetentionPolicy(); policy != nil {
			t.Fatalf("GuardianRetentionPolicy() = %#v, want the fixed window", policy)
		}
	})

	t.Run("explicit true uses the configured sections", func(t *testing.T) {
		cfg := load(t, `[features.guardianv2]
enabled = true
sync_elastic_budgeting = true
[features.guardianv2.sync_elastic_sections.trusted_skills]
min_total_section_tokens = 113000
max_section_entry_tokens = 1
`)
		sync, err := cfg.GuardianSyncElasticBudget()
		if err != nil || sync == nil {
			t.Fatalf("GuardianSyncElasticBudget() = %#v, %v", sync, err)
		}
		limits := sync.SectionLimits(state.GuardianElasticSectionTrustedSkills)
		if limits.MinTotalSectionTokens != 113000 || limits.MaxSectionEntryTokens != 1 {
			t.Fatalf("configured trusted skills limits = %#v", limits)
		}
		// Omitted groups fall back to the per-section defaults, not to the
		// built-in synchronous policy.
		messages := sync.SectionLimits(state.GuardianElasticSectionTranscriptMessages)
		if messages.MinTotalSectionTokens == 20000 {
			t.Fatalf("transcript messages limits = %#v, want the fallback policy", messages)
		}
	})
}

// TestSynchronousDefaultBudgetCarriesLongVerifiedAnswerLikeRust closes the loop
// Rust #66443 opened: the default configuration resolves the built-in elastic
// policy, that policy delivers a long verified user answer to the synchronous
// reviewer, and the explicit fixed opt-out drops it with the incomplete-evidence
// notice.
func TestSynchronousDefaultBudgetCarriesLongVerifiedAnswerLikeRust(t *testing.T) {
	answer := strings.Repeat("Never publish this repository publicly. ", 200)
	retained := &retainedctx.RetainedContext{}
	retained.Record(retainedctx.RetainedContextEvent{
		Answer: retainedctx.VerifiedAnswer{
			TurnID:    "turn-1",
			CallID:    "call-1",
			Questions: []retainedctx.VerifiedQuestionAnswer{{Question: "Proceed?", Answer: answer}},
		},
	})
	action := state.Action{Type: "command", Command: "echo hello", CWD: "/workspace"}
	options := state.BuildPromptOptions{RetainedContext: retained, Presentation: state.ActionPresentationSyncFull}

	sync, err := loadGuardianConfig(t, "[features.guardianv2]\nenabled = true\n").GuardianSyncElasticBudget()
	if err != nil || sync == nil {
		t.Fatalf("GuardianSyncElasticBudget() = %#v, %v, want the built-in policy", sync, err)
	}
	parts, _, err := state.BuildGuardianElasticPromptPartsWithSectionCosts(
		action,
		nil,
		options,
		*sync,
		state.GuardianElasticRequestBudget{MaxInputTokens: state.GuardianElasticDefaultMaxInputTokens},
		state.GuardianBudgetOmissionNotice,
	)
	if err != nil {
		t.Fatalf("BuildGuardianElasticPromptPartsWithSectionCosts() error = %v", err)
	}
	prompt := renderedGuardianPrompt(parts)
	if !strings.Contains(prompt, answer) {
		t.Fatalf("default configuration dropped the %d byte verified answer", len(answer))
	}
	if strings.Contains(prompt, "some verified user answers are unavailable") {
		t.Fatal("default configuration reported the delivered answer as unavailable")
	}

	fixedCfg := loadGuardianConfig(t, "[features.guardianv2]\nenabled = true\nsync_elastic_budgeting = false\n")
	if budget, err := fixedCfg.GuardianSyncElasticBudget(); err != nil || budget != nil {
		t.Fatalf("GuardianSyncElasticBudget() = %#v, %v, want nil", budget, err)
	}
	fixedParts, _, err := state.BuildPromptPartsWithSectionCosts(action, nil, options)
	if err != nil {
		t.Fatalf("BuildPromptPartsWithSectionCosts() error = %v", err)
	}
	fixedPrompt := renderedGuardianPrompt(fixedParts)
	if strings.Contains(fixedPrompt, answer) {
		t.Fatalf("fixed budgeting delivered the %d byte verified answer without the elastic policy", len(answer))
	}
	if !strings.Contains(fixedPrompt, "some verified user answers are unavailable") {
		t.Fatal("fixed budgeting dropped the answer without the incomplete-evidence notice")
	}
}

func loadGuardianConfig(t *testing.T, body string) *Config {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(ConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWithOptions(home, nil)
	if err != nil {
		t.Fatalf("LoadWithOptions() error = %v", err)
	}
	return cfg
}

func renderedGuardianPrompt(parts []state.GuardianPromptPart) string {
	var builder strings.Builder
	for _, part := range parts {
		builder.WriteString(part.Text)
	}
	return builder.String()
}
