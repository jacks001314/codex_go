package state

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestGuardianElasticSectionMinimumsReserveInputBudgetLikeRust covers Rust
// #58935 as relaxed by #66470: every effective section minimum, including the
// fallback policy for a group omitted from the map, must add up to at most
// DEFAULT_MAX_INPUT_TOKENS, so lowering one reservation no longer requires
// raising another.
func TestGuardianElasticSectionMinimumsReserveInputBudgetLikeRust(t *testing.T) {
	defaults := GuardianElasticBudgetConfig{}
	if got, want := defaults.TotalMinimumTokens(), 15_900; got != want {
		t.Fatalf("default TotalMinimumTokens() = %d, want %d", got, want)
	}
	// Below the limit is accepted now.
	if err := defaults.Validate(); err != nil {
		t.Fatalf("default Validate() error = %v, want the fallback minimums accepted", err)
	}

	complete := guardianElasticCompleteMinimumBudget(t, defaults)
	if got, want := complete.TotalMinimumTokens(), GuardianElasticDefaultMaxInputTokens; got != want {
		t.Fatalf("completed TotalMinimumTokens() = %d, want %d", got, want)
	}
	if err := complete.Validate(); err != nil {
		t.Fatalf("completed Validate() error = %v", err)
	}

	limits := complete.SectionLimits(GuardianElasticSectionTrustedSkills)
	adjusted := func(t *testing.T, adjustment int) GuardianElasticBudgetConfig {
		t.Helper()
		sectionLimits, err := NewGuardianElasticSectionLimits(
			limits.MinTotalSectionTokens+adjustment,
			limits.MaxSectionEntryTokens,
		)
		if err != nil {
			t.Fatalf("NewGuardianElasticSectionLimits() error = %v", err)
		}
		sectionLimits.WithMaxTotalSectionTokens(sectionLimits.MinTotalSectionTokens)
		config := complete
		config.Sections = map[GuardianElasticSection]GuardianElasticSectionLimits{
			GuardianElasticSectionTrustedSkills: sectionLimits,
		}
		return config
	}

	t.Run("below the limit is accepted", func(t *testing.T) {
		config := adjusted(t, -1)
		if got, want := config.TotalMinimumTokens(), GuardianElasticDefaultMaxInputTokens-1; got != want {
			t.Fatalf("TotalMinimumTokens() = %d, want %d", got, want)
		}
		if err := config.Validate(); err != nil {
			t.Fatalf("Validate() error = %v, want a reduced reservation total accepted", err)
		}
	})

	t.Run("above the limit is rejected with the totals", func(t *testing.T) {
		config := adjusted(t, 1)
		err := config.Validate()
		var exceeded GuardianElasticSectionMinimumTotalExceeded
		if !errors.As(err, &exceeded) {
			t.Fatalf("Validate() error = %v, want GuardianElasticSectionMinimumTotalExceeded", err)
		}
		if want := GuardianElasticDefaultMaxInputTokens + 1; exceeded.Total != want {
			t.Fatalf("exceeded total = %d, want %d", exceeded.Total, want)
		}
		message := exceeded.Error()
		for _, want := range []string{fmt.Sprintf("%d tokens", GuardianElasticDefaultMaxInputTokens+1), fmt.Sprintf("limit of %d", GuardianElasticDefaultMaxInputTokens)} {
			if !strings.Contains(message, want) {
				t.Fatalf("error = %q, want it to report %q", message, want)
			}
		}
	})
}

// guardianElasticCompleteMinimumBudget funds the difference on trusted skills,
// the same way Rust's budget_tests::complete_minimum_budget fixture does. The
// other twelve groups keep their fallback reservations.
func guardianElasticCompleteMinimumBudget(t *testing.T, config GuardianElasticBudgetConfig) GuardianElasticBudgetConfig {
	t.Helper()
	limits := config.SectionLimits(GuardianElasticSectionTrustedSkills)
	minimum := limits.MinTotalSectionTokens + GuardianElasticDefaultMaxInputTokens - config.TotalMinimumTokens()
	completed, err := NewGuardianElasticSectionLimits(minimum, limits.MaxSectionEntryTokens)
	if err != nil {
		t.Fatalf("NewGuardianElasticSectionLimits(%d, %d) error = %v", minimum, limits.MaxSectionEntryTokens, err)
	}
	sections := make(map[GuardianElasticSection]GuardianElasticSectionLimits, len(config.Sections)+1)
	for section, limits := range config.Sections {
		sections[section] = limits
	}
	sections[GuardianElasticSectionTrustedSkills] = completed
	config.Sections = sections
	return config
}
