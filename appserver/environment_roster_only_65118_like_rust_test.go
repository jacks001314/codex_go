package appserver

import (
	"testing"
)

// TestEnvironmentContextKeepsRosterOnlyInitialUpdateLikeRust mirrors Rust
// #65118: the first environment update is kept until the host roster has been
// attached, emits <environment_context> when the roster is its only content,
// and is dropped when it is still empty. Both the default and per-environment
// formats render the roster the same way.
func TestEnvironmentContextKeepsRosterOnlyInitialUpdateLikeRust(t *testing.T) {
	roster := func() string { return "agent-1: exploring" }
	rosterFragment := "<environment_context>\n  <subagents>\n    agent-1: exploring\n  </subagents>\n</environment_context>"

	tests := []struct {
		name      string
		current   environmentWorldStateSection
		previous  environmentWorldStateSection
		known     bool
		subagents func() string
		want      string
	}{
		{
			name:      "roster only initial update uses the default format",
			current:   environmentWorldStateSection{},
			subagents: roster,
			want:      rosterFragment,
		},
		{
			name:      "roster only initial update uses the per-environment format",
			current:   environmentWorldStateSection{PerEnvironment: true},
			subagents: roster,
			want:      rosterFragment,
		},
		{
			name:      "empty initial update is dropped",
			current:   environmentWorldStateSection{},
			subagents: func() string { return "" },
			want:      "",
		},
		{
			name:      "empty initial update without a roster read is dropped",
			current:   environmentWorldStateSection{},
			subagents: nil,
			want:      "",
		},
		{
			name:      "later turn without changes keeps the roster out of the fragment",
			current:   environmentWorldStateSection{},
			known:     true,
			subagents: roster,
			want:      "",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, fragment := testCase.current.renderDiff(testCase.previous, testCase.known, testCase.subagents)
			if fragment != "" {
				fragment = wrapEnvironmentContext(fragment)
			}
			if fragment != testCase.want {
				t.Fatalf("fragment = %q, want %q", fragment, testCase.want)
			}
		})
	}
}
