package bottompane

import (
	"reflect"
	"testing"
)

func TestFuzzySkillScoreUsesUnicodeCaseFoldingLikeRust(t *testing.T) {
	tests := []struct {
		name      string
		candidate string
		query     string
	}{
		{name: "capital sigma", candidate: "ΟΣ", query: "ΟΣ"},
		{name: "final sigma", candidate: "ΟΣ", query: "ος"},
		{name: "sigma variants", candidate: "ος", query: "σ"},
		{name: "long s", candidate: "ſ", query: "s"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, ok := fuzzySkillScore(test.candidate, test.query); !ok {
				t.Fatalf("fuzzySkillScore(%q, %q) did not match", test.candidate, test.query)
			}
		})
	}
}

func TestSkillPopupFoldedExactRanksBeforeFoldedPrefixLikeRust(t *testing.T) {
	popup := NewSkillPopup([]MentionItem{
		mention("tool-οστ", []string{"tool-οστ"}, "[Skill]", 0),
		mention("tool-ος", []string{"tool-ος"}, "[Skill]", 1),
	})
	popup.SetQuery("tool-οσ")
	names := make([]string, 0, len(popup.filteredItems()))
	for _, idx := range popup.filteredItems() {
		names = append(names, popup.Mentions[idx].DisplayName)
	}
	if want := []string{"tool-ος", "tool-οστ"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("folded skill order = %#v, want %#v", names, want)
	}
}

func TestSlashCommandPrefixRejectsFuzzyOnlyMatchesLikeRust(t *testing.T) {
	flags := BuiltinCommandFlags{
		CollaborationModesEnabled:   true,
		ConnectorsEnabled:           true,
		PluginsCommandEnabled:       true,
		TokenActivityCommandEnabled: true,
		ServiceTierCommandsEnabled:  true,
		GoalCommandEnabled:          true,
	}
	if !HasSlashCommandPrefix("sta", flags, nil) {
		t.Fatal("canonical status prefix did not match")
	}
	for _, query := range []string{"ſtatus", "mdl", "ac"} {
		if HasSlashCommandPrefix(query, flags, nil) {
			t.Fatalf("fuzzy-only slash query %q matched", query)
		}
	}
}
