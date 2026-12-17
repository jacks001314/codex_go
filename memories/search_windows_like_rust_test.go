package memories

import "testing"

func TestMemorySearchWindowsUseLinearMinimalFilterLikeRust(t *testing.T) {
	// Mirrors "alpha\nalpha\nneedle\nmiddle\nalpha\n" with queries alpha and needle.
	lineMatches := [][]bool{
		{true, false},
		{true, false},
		{false, true},
		{false, false},
		{true, false},
	}
	windows := ComputeMemorySearchWindows(lineMatches, 5)
	if len(windows) != 2 {
		t.Fatalf("windows = %#v, want two overlapping minimal matches", windows)
	}
	if windows[0].Start != 1 || windows[0].End != 2 || windows[1].Start != 2 || windows[1].End != 4 {
		t.Fatalf("minimal windows = %#v", windows)
	}
}
