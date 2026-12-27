package appserver

import "testing"

func TestThreadItemCommandStatusAndAggregatedOutputLikeRust(t *testing.T) {
	cases := []struct {
		decision string
		want     string
	}{
		{"deny", string(CommandExecutionDeclined)},
		{"decline", string(CommandExecutionDeclined)},
		{"cancel", string(CommandExecutionDeclined)},
		{"turnTransition", string(CommandExecutionDeclined)},
		{"error", string(CommandExecutionFailed)},
	}
	for _, tc := range cases {
		item := ThreadItem{Data: map[string]any{
			"status":            "completed",
			"approval_decision": tc.decision,
			"aggregated_output": "rejected",
		}}
		if got := string(threadItemCommandStatus(&item)); got != tc.want {
			t.Fatalf("decision %q status = %q, want %q", tc.decision, got, tc.want)
		}
		if got := threadItemAggregatedOutput(&item); got == nil || *got != "rejected" {
			t.Fatalf("decision %q aggregated output = %#v", tc.decision, got)
		}
	}
}
