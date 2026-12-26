package appserver

import (
	"context"
	"testing"
	"time"

	promptctx "codex_go/prompt"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/tool"
	"codex_go/turn"
)

func TestSkillTurnDurationMetricsEmitOncePerPluginLikeRust(t *testing.T) {
	metrics := state.NewTaskMetrics()
	router := &RuntimeRouter{services: RuntimeServices{SkillInjectionMetrics: metrics}}
	router.startSkillTurnMetrics("thread-1", "turn-1", "gpt-5.4", "high", time.Now().Add(-2*time.Second))
	router.recordSkillTurnPluginUsage("thread-1", "turn-1", "docs@market")
	router.recordSkillTurnPluginUsage("thread-1", "turn-1", "docs@market")
	router.recordSkillTurnPluginUsage("thread-1", "turn-1", "sample@market")
	router.recordSkillTurnPluginUsage("thread-1", "turn-1", "")
	router.finishSkillTurnMetrics("thread-1", "turn-1", TurnStatusCompleted)

	records := metrics.Records()
	if len(records) != 3 {
		t.Fatalf("metrics = %#v, want one histogram per plugin", records)
	}
	byPlugin := map[string]*state.TaskMetric{}
	for _, record := range records {
		if record.Name != skillTurnDurationMetricName || record.Kind != "histogram" {
			t.Fatalf("metric = %#v, want skill turn duration histogram", record)
		}
		if record.Value < 2 {
			t.Fatalf("duration = %d, want at least 2 seconds", record.Value)
		}
		if record.Tags["model_slug"] != "gpt-5.4" || record.Tags["reasoning_effort"] != "high" || record.Tags["status"] != "completed" {
			t.Fatalf("tags = %#v", record.Tags)
		}
		byPlugin[record.Tags["plugin_id"]] = record
	}
	for _, pluginID := range []string{"docs_market", "sample_market", "unattributed"} {
		if byPlugin[pluginID] == nil {
			t.Fatalf("missing plugin_id %q in %#v", pluginID, byPlugin)
		}
	}

	router.finishSkillTurnMetrics("thread-1", "turn-1", TurnStatusCompleted)
	if got := len(metrics.Records()); got != 3 {
		t.Fatalf("metrics after duplicate finish = %d, want 3", got)
	}
}

func TestSkillTurnDurationMapsTerminalStatusesLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status TurnStatus
		failed bool
		want   string
	}{
		{name: "completed", status: TurnStatusCompleted, want: "completed"},
		{name: "completed after turn error", status: TurnStatusCompleted, failed: true, want: "error"},
		{name: "failed", status: TurnStatusFailed, want: "error"},
		{name: "interrupted", status: TurnStatusInterrupted, want: "aborted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics := state.NewTaskMetrics()
			router := &RuntimeRouter{services: RuntimeServices{SkillInjectionMetrics: metrics}}
			router.startSkillTurnMetrics("thread-status", "turn-status", "gpt-5.4", "medium", time.Now())
			router.recordSkillTurnPluginUsage("thread-status", "turn-status", "docs@market")
			if tc.failed {
				router.markSkillTurnMetricsFailed("thread-status", "turn-status")
			}
			router.finishSkillTurnMetrics("thread-status", "turn-status", tc.status)
			records := metrics.Records()
			if len(records) != 1 || records[0].Tags["status"] != tc.want {
				t.Fatalf("metrics = %#v, want status %q", records, tc.want)
			}
		})
	}
}

func TestImplicitSkillInjectionMetricIncludesPluginAndTurnDimensionsLikeRust(t *testing.T) {
	metrics := state.NewTaskMetrics()
	router := &RuntimeRouter{services: RuntimeServices{SkillInjectionMetrics: metrics}}
	router.startSkillTurnMetrics("thread-implicit", "turn-implicit", "gpt-5.4", "high", time.Now())
	skill := promptctx.InstructionsSkillMetadata{
		Name:        "exec-skill",
		Scope:       "environment",
		LocatorKind: "executor package",
		PackageID:   "authority:exec:exec-skill",
		ResourceID:  "authority:exec:exec-skill/SKILL.md",
		PluginID:    "docs@market",
	}
	provider := router.implicitSkillInvocationEventProvider(
		"thread-implicit",
		"turn-implicit",
		"gpt-5.4",
		&turn.TurnStartParams{},
		[]promptctx.InstructionsSkillMetadata{skill},
	)
	provider(context.Background(), &tool.Invocation{
		ToolName: tool.NamespacedName("skills", "read"),
		Payload: tool.Payload{
			Kind:      tool.PayloadFunction,
			Arguments: `{"package":"authority:exec:exec-skill"}`,
		},
	}, &tool.Output{Success: true})

	records := metrics.Records()
	if len(records) != 1 {
		t.Fatalf("metrics = %#v, want one implicit injection", records)
	}
	record := records[0]
	if record.Name != skillInjectionMetricName || record.Tags["status"] != "ok" || record.Tags["skill"] != "exec-skill" || record.Tags["invoke_type"] != telemetry.SkillInvocationTypeImplicit {
		t.Fatalf("metric = %#v", record)
	}
	if record.Tags["plugin_id"] != "docs_market" || record.Tags["model_slug"] != "gpt-5.4" || record.Tags["reasoning_effort"] != "high" {
		t.Fatalf("attribution tags = %#v", record.Tags)
	}
}

// TestSkillTurnMetricsRetainOriginatingTurnAfterAnotherTurnStartsLikeRust
// covers Rust #70558: a step's skill tools keep the SkillTurnMetrics captured
// when that step's tools were built, even after the same thread starts a later
// turn. The late read must attribute analytics and counters to the original
// turn, and the later turn must remain untouched.
func TestSkillTurnMetricsRetainOriginatingTurnAfterAnotherTurnStartsLikeRust(t *testing.T) {
	analytics := newRecordingTurnEventSink()
	metrics := state.NewTaskMetrics()
	router := &RuntimeRouter{services: RuntimeServices{
		Analytics:             analytics,
		SkillInjectionMetrics: metrics,
	}}
	originalState := router.startSkillTurnMetrics("thread-origin", "turn-a", "gpt-5.4", "high", time.Now().Add(-2*time.Second))
	router.startSkillTurnMetrics("thread-origin", "turn-b", "gpt-5.4-mini", "low", time.Now())
	router.refreshSkillTurnMetricsIdentity("thread-origin", "turn-a", "gpt-5.4", "high")

	sink := router.skillInvocationSinkForTurn("thread-origin", "turn-a", "gpt-5.4", "codex-test", "high").(*turnSkillInvocationSink)
	if sink.state != originalState {
		t.Fatal("sink did not capture the originating turn's shared SkillTurnMetrics")
	}
	sink.RecordSkillInvocation(context.Background(), turn.SkillInvocation{
		AuthorityKind:  "executor",
		AuthorityID:    "env-a",
		PackageID:      "skill://env-a/skills/review",
		MainResource:   "skill://env-a/skills/review/SKILL.md",
		Name:           "review",
		PluginID:       "docs@market",
		RemotePluginID: "plugin-docs",
	})

	select {
	case event := <-analytics.skillInvocation:
		if event.SkillName != "review" {
			t.Fatalf("skill invocation event = %#v", event)
		}
		if got, want := stringPtrValue(event.EventParams.TurnID), "turn-a"; got != want {
			t.Fatalf("turn id = %q, want originating turn %q", got, want)
		}
		if got, want := stringPtrValue(event.EventParams.ModelSlug), "gpt-5.4"; got != want {
			t.Fatalf("model slug = %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for originating-turn skill invocation analytics")
	}

	records := metrics.Records()
	if len(records) != 1 {
		t.Fatalf("metrics = %#v, want one injected counter", records)
	}
	if record := records[0]; record.Name != skillInjectionMetricName || record.Tags["model_slug"] != "gpt-5.4" || record.Tags["reasoning_effort"] != "high" || record.Tags["plugin_id"] != "docs_market" {
		t.Fatalf("injected counter = %#v", record)
	}

	router.finishSkillTurnMetrics("thread-origin", "turn-a", TurnStatusCompleted)
	router.finishSkillTurnMetrics("thread-origin", "turn-b", TurnStatusCompleted)
	durations := metrics.Records()
	if len(durations) != 2 {
		t.Fatalf("metrics after finishing both turns = %d, want injected + turn-a duration only", len(durations))
	}
	var duration *state.TaskMetric
	for _, record := range durations {
		if record.Name == skillTurnDurationMetricName {
			duration = record
		}
	}
	if duration == nil || duration.Tags["model_slug"] != "gpt-5.4" || duration.Tags["reasoning_effort"] != "high" || duration.Tags["plugin_id"] != "docs_market" {
		t.Fatalf("duration metric = %#v, want originating turn identity", duration)
	}
}

// TestSkillTurnMetricsLateRetainedToolKeepsOriginatingTurnUsageLikeRust covers
// Rust #70558's take-once TurnUsage: a Code Mode step still holding the old
// tools keeps reporting analytics and injected counters for its originating
// turn after that turn finished, but it cannot add plugins or emit a second
// duration histogram for the finished turn.
func TestSkillTurnMetricsLateRetainedToolKeepsOriginatingTurnUsageLikeRust(t *testing.T) {
	analytics := newRecordingTurnEventSink()
	metrics := state.NewTaskMetrics()
	router := &RuntimeRouter{services: RuntimeServices{
		Analytics:             analytics,
		SkillInjectionMetrics: metrics,
	}}
	router.startSkillTurnMetrics("thread-late", "turn-a", "gpt-5.4", "high", time.Now())
	sink := router.skillInvocationSinkForTurn("thread-late", "turn-a", "gpt-5.4", "codex-test", "high")
	sink.RecordSkillInvocation(context.Background(), turn.SkillInvocation{
		AuthorityKind: "executor",
		AuthorityID:   "env-a",
		PackageID:     "skill://env-a/skills/review",
		MainResource:  "skill://env-a/skills/review/SKILL.md",
		Name:          "review",
		PluginID:      "docs@market",
	})
	router.finishSkillTurnMetrics("thread-late", "turn-a", TurnStatusCompleted)
	before := metrics.Records()
	if len(before) != 2 {
		t.Fatalf("metrics before late read = %#v, want injected + duration", before)
	}
	// Drain the first analytics event.
	select {
	case event := <-analytics.skillInvocation:
		if got := stringPtrValue(event.EventParams.TurnID); got != "turn-a" {
			t.Fatalf("first event turn id = %q, want turn-a", got)
		}
	case <-time.After(time.Second):
		t.Fatal("missing first skill invocation analytics event")
	}

	sink.RecordSkillInvocation(context.Background(), turn.SkillInvocation{
		AuthorityKind: "executor",
		AuthorityID:   "env-a",
		PackageID:     "skill://env-a/skills/second",
		MainResource:  "skill://env-a/skills/second/SKILL.md",
		Name:          "second",
		PluginID:      "late@market",
	})

	// The retained step still reports its invocation against the originating
	// turn, with that turn's model and reasoning effort.
	select {
	case event := <-analytics.skillInvocation:
		if got := stringPtrValue(event.EventParams.TurnID); got != "turn-a" {
			t.Fatalf("late event turn id = %q, want turn-a", got)
		}
		if event.SkillName != "second" {
			t.Fatalf("late event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for late retained skill invocation analytics")
	}
	after := metrics.Records()
	if len(after) != 3 {
		t.Fatalf("metrics after late read = %#v, want injected + duration + late injected", after)
	}
	late := after[2]
	if late.Name != skillInjectionMetricName || late.Tags["skill"] != "second" || late.Tags["plugin_id"] != "late_market" ||
		late.Tags["model_slug"] != "gpt-5.4" || late.Tags["reasoning_effort"] != "high" {
		t.Fatalf("late injected counter = %#v", late)
	}
	for _, record := range after {
		if record.Name == skillTurnDurationMetricName && record.Tags["plugin_id"] == "late_market" {
			t.Fatalf("late read emitted a duration for the finished turn: %#v", after)
		}
	}
	// A later read after finish must still be deduplicated by the retained
	// step's originating-turn set.
	sink.RecordSkillInvocation(context.Background(), turn.SkillInvocation{
		AuthorityKind: "executor",
		AuthorityID:   "env-a",
		PackageID:     "skill://env-a/skills/second",
		MainResource:  "skill://env-a/skills/second/SKILL.md",
		Name:          "second",
		PluginID:      "late@market",
	})
	if got := len(metrics.Records()); got != 3 {
		t.Fatalf("duplicate late read emitted metrics: %#v", metrics.Records())
	}
}

// TestSkillTurnMetricsHostReadUsesNativePathScopeLikeRust verifies host skill
// reads are keyed as Host{path, scope}: two different host skills that both
// return resource SKILL.md must not collide, and telemetry carries the
// discovered host scope rather than user.
func TestSkillTurnMetricsHostReadUsesNativePathScopeLikeRust(t *testing.T) {
	analytics := newRecordingTurnEventSink()
	metrics := state.NewTaskMetrics()
	router := &RuntimeRouter{services: RuntimeServices{
		Analytics:             analytics,
		SkillInjectionMetrics: metrics,
	}}
	router.startSkillTurnMetrics("thread-host", "turn-host", "gpt-5.4", "high", time.Now())
	sink := router.skillInvocationSinkForTurn("thread-host", "turn-host", "gpt-5.4", "codex-test", "high")
	for _, read := range []turn.SkillInvocation{
		{
			AuthorityKind:  "host",
			MainResource:   "SKILL.md",
			Name:           "first",
			PluginID:       "docs@market",
			HostNativePath: "C:/skills/first/SKILL.md",
			HostScope:      "repo",
		},
		{
			AuthorityKind:  "host",
			MainResource:   "SKILL.md",
			Name:           "second",
			PluginID:       "docs@market",
			HostNativePath: "C:/skills/second/SKILL.md",
			HostScope:      "repo",
		},
	} {
		sink.RecordSkillInvocation(context.Background(), read)
	}
	if records := metrics.Records(); len(records) != 2 {
		t.Fatalf("metrics = %#v, want two distinct host invocations", records)
	}
	first := <-analytics.skillInvocation
	if got := stringPtrValue(first.EventParams.SkillScope); got != "repo" {
		t.Fatalf("skill scope = %q, want repo", got)
	}
	if first.SkillID == "" {
		t.Fatal("missing host skill ID")
	}
	second := <-analytics.skillInvocation
	if first.SkillID == second.SkillID {
		t.Fatalf("host skill IDs collided: %q", first.SkillID)
	}
}

// TestSkillTurnMetricsDedupeDirectAndNestedMainResourceReadLikeRust verifies
// the shared per-turn implicit-invocation set: one direct read and one Code
// Mode-style nested read of the same main resource emit a single event.
func TestSkillTurnMetricsDedupeDirectAndNestedMainResourceReadLikeRust(t *testing.T) {
	analytics := newRecordingTurnEventSink()
	metrics := state.NewTaskMetrics()
	router := &RuntimeRouter{services: RuntimeServices{
		Analytics:             analytics,
		SkillInjectionMetrics: metrics,
	}}
	router.startSkillTurnMetrics("thread-dedupe", "turn-a", "gpt-5.4", "high", time.Now())
	sink := router.skillInvocationSinkForTurn("thread-dedupe", "turn-a", "gpt-5.4", "codex-test", "high")
	invocation := turn.SkillInvocation{
		AuthorityKind: "executor",
		AuthorityID:   "env-a",
		PackageID:     "skill://env-a/skills/review",
		MainResource:  "skill://env-a/skills/review/SKILL.md",
		Name:          "review",
		PluginID:      "docs@market",
	}
	sink.RecordSkillInvocation(context.Background(), invocation)
	sink.RecordSkillInvocation(context.Background(), invocation)
	records := metrics.Records()
	if len(records) != 1 || records[0].Name != skillInjectionMetricName {
		t.Fatalf("metrics = %#v, want one injected counter", records)
	}
	select {
	case event := <-analytics.skillInvocation:
		if event.SkillName != "review" {
			t.Fatalf("event = %#v", event)
		}
	default:
		t.Fatal("missing skill invocation analytics event")
	}
	select {
	case extra := <-analytics.skillInvocation:
		t.Fatalf("duplicate skill invocation analytics event = %#v", extra)
	case <-time.After(50 * time.Millisecond):
	}
}
