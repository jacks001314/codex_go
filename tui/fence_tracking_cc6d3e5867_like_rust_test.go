package tui

import "testing"

func TestFenceTrackerRequiresMatchingBlockquoteContextLikeRust(t *testing.T) {
	tests := []struct {
		name          string
		opener        string
		foreignCloser string
		closer        string
	}{
		{
			name:          "quoted",
			opener:        "> ```sh",
			foreignCloser: "```",
			closer:        "> ```",
		},
		{
			name:          "unquoted",
			opener:        "```sh",
			foreignCloser: "> ```",
			closer:        "```",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tracker := NewFenceTracker()
			tracker.Advance(test.opener)
			if got := tracker.Kind(); got != FenceOther {
				t.Fatalf("after opener kind = %v, want %v", got, FenceOther)
			}
			tracker.Advance(test.foreignCloser)
			if got := tracker.Kind(); got != FenceOther {
				t.Fatalf("foreign closer changed kind = %v, want %v", got, FenceOther)
			}
			tracker.Advance(test.closer)
			if got := tracker.Kind(); got != FenceOutside {
				t.Fatalf("matching closer kind = %v, want %v", got, FenceOutside)
			}
		})
	}
}

func TestFenceTrackerRejectsIndentedFenceMarkersLikeRust(t *testing.T) {
	for _, line := range []string{"    ```sh", "\t```sh"} {
		tracker := NewFenceTracker()
		tracker.Advance(line)
		if got := tracker.Kind(); got != FenceOutside {
			t.Errorf("Advance(%q) kind = %v, want %v", line, got, FenceOutside)
		}
	}
}
