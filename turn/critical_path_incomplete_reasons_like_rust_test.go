package turn

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"codex_go/tool"
)

// Rust #62357: reasons are deduplicated per turn and keep their first
// observation order.
func TestTimingStateReportsDeduplicatedIncompleteReasonsLikeRust(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	timing := NewTimingState()
	timing.EnableCriticalPath()
	timing.MarkTurnStarted(start)
	timing.InvalidateCriticalPath(CriticalPathReasonCodeModeUnsupported)
	timing.InvalidateCriticalPath(CriticalPathReasonUnattributedUserWait)
	timing.InvalidateCriticalPath(CriticalPathReasonCodeModeUnsupported)

	profile := timing.CompleteProfile(start.Add(time.Second))
	if profile.CriticalPath.Status != CriticalPathStatusIncomplete {
		t.Fatalf("status = %q, want incomplete", profile.CriticalPath.Status)
	}
	want := []string{CriticalPathReasonCodeModeUnsupported, CriticalPathReasonUnattributedUserWait}
	if !reflect.DeepEqual(profile.CriticalPath.IncompleteReasons, want) {
		t.Fatalf("reasons = %#v, want %#v", profile.CriticalPath.IncompleteReasons, want)
	}
}

func TestTimingStateUnclassifiedReasonFallbackLikeRust(t *testing.T) {
	timing := NewTimingState()
	timing.EnableCriticalPath()
	timing.MarkTurnStarted(time.Unix(1_700_000_000, 0))
	timing.InvalidateCriticalPath()
	profile := timing.CompleteProfile(time.Unix(1_700_000_001, 0))
	if !reflect.DeepEqual(profile.CriticalPath.IncompleteReasons, []string{CriticalPathReasonUnclassified}) {
		t.Fatalf("reasons = %#v, want unclassified", profile.CriticalPath.IncompleteReasons)
	}
}

func TestTimingStateMissingTurnStartReasonLikeRust(t *testing.T) {
	timing := NewTimingState()
	timing.EnableCriticalPath()
	timing.InvalidateCriticalPath(CriticalPathReasonCodeModeUnsupported)
	profile := timing.CompleteProfile(time.Unix(1_700_000_001, 0))
	want := []string{CriticalPathReasonCodeModeUnsupported, CriticalPathReasonMissingTurnStart}
	if !reflect.DeepEqual(profile.CriticalPath.IncompleteReasons, want) {
		t.Fatalf("reasons = %#v, want %#v", profile.CriticalPath.IncompleteReasons, want)
	}
}

func TestTimingStateConcurrentReasonsDeduplicateLikeRust(t *testing.T) {
	timing := NewTimingState()
	timing.EnableCriticalPath()
	timing.MarkTurnStarted(time.Unix(1_700_000_000, 0))
	reasons := []string{
		CriticalPathReasonCodeModeUnsupported,
		CriticalPathReasonUnsupportedOperation,
		CriticalPathReasonUnattributedReview,
		CriticalPathReasonUnattributedUserWait,
	}
	var wg sync.WaitGroup
	for iteration := 0; iteration < 8; iteration++ {
		for _, reason := range reasons {
			wg.Add(1)
			go func(reason string) {
				defer wg.Done()
				timing.InvalidateCriticalPath(reason)
			}(reason)
		}
	}
	wg.Wait()
	profile := timing.CompleteProfile(time.Unix(1_700_000_001, 0))
	if len(profile.CriticalPath.IncompleteReasons) != len(reasons) {
		t.Fatalf("reasons = %#v, want each reason once", profile.CriticalPath.IncompleteReasons)
	}
	seen := map[string]bool{}
	for _, reason := range profile.CriticalPath.IncompleteReasons {
		if seen[reason] {
			t.Fatalf("duplicate reason %q in %#v", reason, profile.CriticalPath.IncompleteReasons)
		}
		seen[reason] = true
	}
}

func TestTimingStateSnapshotReportsIncompleteReasonsLikeRust(t *testing.T) {
	timing := NewTimingState()
	timing.EnableCriticalPath()
	timing.MarkTurnStarted(time.Unix(1_700_000_000, 0))
	timing.InvalidateCriticalPath(CriticalPathReasonUnattributedReview)
	report := timing.CriticalPathReportSnapshot()
	if report.Status != CriticalPathStatusIncomplete || len(report.IncompleteReasons) != 1 || report.IncompleteReasons[0] != CriticalPathReasonUnattributedReview {
		t.Fatalf("snapshot = %#v", report)
	}
}

// Rust #66505: built-in exec and wait stages are attributed instead of
// invalidating capture, and a third-party tool that shadows a built-in name is
// unclassified rather than unsupported.
func TestToolPathIncompleteReasonClassifiesLikeRust(t *testing.T) {
	registry := tool.NewRegistry()
	for _, name := range []string{tool.CodeModeExecToolName, tool.CodeModeWaitToolName, "send_input"} {
		if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName(name)}, nil)); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{
		Name:       tool.NamespacedName("external", "send_input"),
		ThirdParty: true,
	}, nil)); err != nil {
		t.Fatalf("register collision: %v", err)
	}
	dispatcher := &ToolDispatcher{router: tool.NewRouter(registry)}
	for _, testCase := range []struct {
		name       string
		invocation *tool.Invocation
		want       string
	}{
		{name: "nil", invocation: nil, want: CriticalPathReasonUnsupportedOperation},
		{name: "built-in exec", invocation: &tool.Invocation{ToolName: tool.PlainName(tool.CodeModeExecToolName)}},
		{name: "built-in wait", invocation: &tool.Invocation{ToolName: tool.PlainName(tool.CodeModeWaitToolName)}},
		{name: "nested exec_command", invocation: &tool.Invocation{Source: ToolTraceSourceCodeMode, ToolName: tool.PlainName("exec_command")}},
		{name: "multi-agent followup name", invocation: &tool.Invocation{ToolName: tool.PlainName("send_input")}, want: CriticalPathReasonUnsupportedOperation},
		{name: "third-party collision", invocation: &tool.Invocation{ToolName: tool.NamespacedName("external", "send_input")}, want: CriticalPathReasonUnclassified},
		{name: "unregistered exec collision", invocation: &tool.Invocation{ToolName: tool.NamespacedName("mcp", tool.CodeModeExecToolName)}},
	} {
		if got := dispatcher.toolPathIncompleteReason(testCase.invocation); got != testCase.want {
			t.Fatalf("%s reason = %q, want %q", testCase.name, got, testCase.want)
		}
	}
}
