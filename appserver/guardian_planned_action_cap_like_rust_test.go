package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/model"
	"codex_go/state"
	"codex_go/turn"
)

const plannedActionCapPlannedActionJSON = "Planned action JSON:\n"

// guardianPlannedActionCapConfig builds the opt-in elastic policy Rust #65577
// exercises: the planned-action group takes its entry cap and funds the rest of
// the default budget, so the section minimums still sum to
// DEFAULT_MAX_INPUT_TOKENS.
func guardianPlannedActionCapConfig(t *testing.T, entryTokens int) string {
	t.Helper()
	defaults := state.GuardianElasticBudgetConfig{}
	plannedAction := defaults.SectionLimits(state.GuardianElasticSectionPlannedAction).MinTotalSectionTokens
	minimum := state.GuardianElasticDefaultMaxInputTokens - defaults.TotalMinimumTokens() + plannedAction
	return fmt.Sprintf(`
[features.guardianv2]
sync_elastic_budgeting = true

[features.guardianv2.sync_elastic_sections.planned_action]
min_total_section_tokens = %d
max_section_entry_tokens = %d
`, minimum, entryTokens)
}

// TestGuardianPlannedActionEntryCapFollowsTheElasticPolicyLikeRust pins where the
// cap comes from: no elastic policy leaves the planned action unbounded, and an
// elastic policy always supplies one, including the default reservation for a
// group that was not configured (Rust #65577).
func TestGuardianPlannedActionEntryCapFollowsTheElasticPolicyLikeRust(t *testing.T) {
	if got := guardianPlannedActionEntryTokens(nil); got != 0 {
		t.Fatalf("cap without an elastic policy = %d, want no cap", got)
	}
	defaults := state.GuardianElasticBudgetConfig{}
	want := defaults.SectionLimits(state.GuardianElasticSectionPlannedAction).MaxSectionEntryTokens
	if got := guardianPlannedActionEntryTokens(&defaults); got != want || got <= 0 {
		t.Fatalf("cap from the default elastic policy = %d, want %d", got, want)
	}
	limits, err := state.NewGuardianElasticSectionLimits(900, 400)
	if err != nil {
		t.Fatalf("NewGuardianElasticSectionLimits() error = %v", err)
	}
	configured := state.GuardianElasticBudgetConfig{
		Sections: map[state.GuardianElasticSection]state.GuardianElasticSectionLimits{
			state.GuardianElasticSectionPlannedAction: limits,
		},
	}
	if got := guardianPlannedActionEntryTokens(&configured); got != 400 {
		t.Fatalf("cap from the configured policy = %d, want 400", got)
	}
}

type guardianPlannedActionCapHarness struct {
	reviewer  *modelGuardianReviewer
	requests  []*model.AgentRequest
	completed chan *ItemGuardianApprovalReviewCompletedNotification
}

// newGuardianPlannedActionCapHarness prepares a synchronous Guardian review whose
// elastic policy caps the planned-action entry at entryTokens. The transcript is
// empty so the reviewed action is the only evidence under test.
func newGuardianPlannedActionCapHarness(t *testing.T, entryTokens int, agent guardianAgentFunc) *guardianPlannedActionCapHarness {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte(guardianPlannedActionCapConfig(t, entryTokens)), 0o600); err != nil {
		t.Fatalf("write config error = %v", err)
	}
	const (
		threadID = "thread-planned-action-cap"
		turnID   = "turn-planned-action-cap"
		modelID  = "gpt-5.4"
	)
	catalog := []model.ModelInfo{{Slug: modelID, Visibility: "list", SupportedInAPI: true}}
	harness := &guardianPlannedActionCapHarness{completed: make(chan *ItemGuardianApprovalReviewCompletedNotification, 8)}
	capturing := guardianAgentFunc(func(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
		clone := *request
		clone.InputItems = append([]any(nil), request.InputItems...)
		harness.requests = append(harness.requests, &clone)
		return agent(ctx, request)
	})
	router := NewRuntimeRouter(RuntimeServices{
		Agent:        capturing,
		Config:       config.NewConfigService(home),
		Models:       model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: catalog})),
		ThreadStatus: NewThreadStatusManager(),
	})
	router.SetNotificationSink(NotificationSinkFunc(func(notification *Notification) {
		if completed, ok := notification.Params.(*ItemGuardianApprovalReviewCompletedNotification); ok {
			harness.completed <- completed
		}
	}))
	t.Cleanup(func() { _ = router.Close() })
	params := &turn.TurnStartParams{ThreadID: threadID, Model: modelID}
	if err := router.registerActiveRuntimeTurn(threadID, turnID, func() {}, time.Now().UnixMilli(), params); err != nil {
		t.Fatalf("register turn error = %v", err)
	}
	router.updateActiveRuntimeTurnAnalytics(threadID, turnID, "", &appTurnRunConfig{Model: modelID})
	reviewer, ok := router.ensureGuardianReviewerWithPrewarm(capturing, false).(*modelGuardianReviewer)
	if !ok {
		t.Fatal("Guardian reviewer has an unexpected type")
	}
	reviewer.transcriptSelection = func(string, guardianTranscriptBudgeting) guardianTranscriptSelection {
		return guardianTranscriptSelection{}
	}
	reviewer.transcriptSnapshot = nil
	reviewer.syncImageContextWindow = func(string, string) (int64, bool) { return 50_000, true }
	harness.reviewer = reviewer
	return harness
}

// guardianRequestText returns every string the reviewer request would send,
// decoded so JSON escaping cannot hide the reviewed document.
func guardianRequestText(request *model.AgentRequest) string {
	var builder strings.Builder
	builder.WriteString(request.Prompt)
	var collect func(value any)
	collect = func(value any) {
		switch typed := value.(type) {
		case string:
			builder.WriteString("\n")
			builder.WriteString(typed)
		case []any:
			for _, element := range typed {
				collect(element)
			}
		case map[string]any:
			for _, element := range typed {
				collect(element)
			}
		}
	}
	for _, item := range request.InputItems {
		encoded, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			continue
		}
		collect(decoded)
	}
	return builder.String()
}

// guardianReviewedActionDocument extracts the planned-action JSON the reviewer
// measured, the way Rust's `Planned action JSON:` framing exposes it.
func guardianReviewedActionDocument(t *testing.T, text string) map[string]any {
	t.Helper()
	index := strings.LastIndex(text, plannedActionCapPlannedActionJSON)
	if index < 0 {
		t.Fatalf("reviewer request has no planned action:\n%s", text)
	}
	action, _, ok := strings.Cut(text[index+len(plannedActionCapPlannedActionJSON):], ">>> APPROVAL REQUEST END")
	if !ok {
		t.Fatalf("planned action framing is not closed:\n%s", text)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(action)), &document); err != nil {
		t.Fatalf("planned action JSON error = %v\n%s", err, action)
	}
	return document
}

// plannedActionCapArguments mirrors Rust's fixture: the repeated `x\"end` keeps
// escaped content in the middle of the payload, so the preview also proves the
// beginning/end split survives escaping.
func plannedActionCapArguments() (map[string]any, string) {
	title := "Lunch" + strings.Repeat(`x\"end`, 180)
	return map[string]any{"title": title, "starts_at": "2026-03-10T12:00:00Z"}, title
}

func plannedActionCapAction() state.Action {
	arguments, _ := plannedActionCapArguments()
	return state.Action{
		Type:        "mcp_tool_call",
		Server:      "calendar",
		ToolName:    "calendar_create_event",
		ConnectorID: "calendar",
		Arguments:   arguments,
	}
}

// TestGuardianPlannedActionCapPreviewsOversizedMCPArgumentsLikeRust mirrors Rust
// #65577's MCP approval integration coverage: an oversized planned action keeps
// its metadata, becomes a marked beginning/end preview, reports
// reviewed_action_truncated, and the approved call keeps its full arguments.
func TestGuardianPlannedActionCapPreviewsOversizedMCPArgumentsLikeRust(t *testing.T) {
	const entryTokens = 400
	harness := newGuardianPlannedActionCapHarness(t, entryTokens, func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
		return &model.AgentResponse{Message: `{"riskLevel":"low","userAuthorization":"high","outcome":"allow","rationale":"preview"}`}, nil
	})
	arguments, title := plannedActionCapArguments()
	action := plannedActionCapAction()
	decision, message, err := harness.reviewer.Review(context.Background(), "thread-planned-action-cap", "turn-planned-action-cap", "call-planned-action-cap", action)
	if err != nil {
		t.Fatalf("Guardian review error = %v", err)
	}
	if decision != state.DecisionApproved {
		t.Fatalf("decision = %q, message = %q", decision, message)
	}
	if len(harness.requests) != 1 {
		t.Fatalf("reviewer requests = %d, want 1", len(harness.requests))
	}
	document := guardianReviewedActionDocument(t, guardianRequestText(harness.requests[0]))
	if _, present := document["arguments"]; present {
		t.Fatal("the review kept the oversized arguments")
	}
	preview, ok := document["arguments_preview"].(string)
	if !ok {
		t.Fatalf("arguments_preview = %#v", document["arguments_preview"])
	}
	if !strings.HasPrefix(preview, `{"starts_at":`) || !strings.HasSuffix(preview, `end"}`) {
		t.Fatalf("preview = %q, want the sorted beginning and end of the arguments", preview)
	}
	if strings.Count(preview, "<truncated />") != 1 {
		t.Fatalf("preview = %q, want one truncation marker", preview)
	}
	if document["server"] != "calendar" || document["tool_name"] != "calendar_create_event" {
		t.Fatalf("preview lost the action metadata: %#v", document)
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("Marshal reviewed action error = %v", err)
	}
	if limit := state.GuardianElasticSenderTextEntryBytes(entryTokens); len(encoded) > limit {
		t.Fatalf("reviewed entry = %d bytes, want <= %d", len(encoded), limit)
	}
	if arguments["title"] != title {
		t.Fatal("the reviewed action lost its full arguments")
	}
	select {
	case completed := <-harness.completed:
		if !completed.guardianReviewedActionTruncated {
			t.Fatal("review analytics did not report reviewed_action_truncated")
		}
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("timed out waiting for the Guardian review notification")
	}
}

// TestGuardianPlannedActionCapRefusesUnfittableMetadataLikeRust mirrors Rust
// #65577's refusal: when the metadata and marker cannot fit the entry cap, the
// review fails closed before any reviewer request is sent.
func TestGuardianPlannedActionCapRefusesUnfittableMetadataLikeRust(t *testing.T) {
	harness := newGuardianPlannedActionCapHarness(t, 1, func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
		t.Error("an unfittable planned action reached the reviewer")
		return nil, nil
	})
	decision, message, err := harness.reviewer.Review(context.Background(), "thread-planned-action-cap", "turn-planned-action-cap", "call-planned-action-cap", plannedActionCapAction())
	if err != nil {
		t.Fatalf("Guardian review error = %v", err)
	}
	if decision != state.DecisionDenied {
		t.Fatalf("decision = %q, want the review to fail closed", decision)
	}
	const refusal = "Automatic approval review failed: evidence exceeds limits for section planned_action"
	if !strings.HasPrefix(message, refusal) {
		t.Fatalf("message = %q, want %q", message, refusal)
	}
	if len(harness.requests) != 0 {
		t.Fatalf("reviewer requests = %d, want none", len(harness.requests))
	}
}

// TestGuardianPlannedActionCapSurvivesARetryLikeRust mirrors Rust #65577's retry
// coverage: the truncation flag of an earlier attempt survives the attempt that
// finally decides the review.
func TestGuardianPlannedActionCapSurvivesARetryLikeRust(t *testing.T) {
	attempts := 0
	harness := newGuardianPlannedActionCapHarness(t, 400, func(context.Context, *model.AgentRequest) (*model.AgentResponse, error) {
		attempts++
		if attempts == 1 {
			return nil, &codexapi.APIError{Kind: codexapi.ErrorServerOverloaded, Message: "overloaded"}
		}
		return &model.AgentResponse{Message: `{"riskLevel":"low","userAuthorization":"high","outcome":"allow","rationale":"retried"}`}, nil
	})
	decision, message, err := harness.reviewer.Review(context.Background(), "thread-planned-action-cap", "turn-planned-action-cap", "call-planned-action-cap", plannedActionCapAction())
	if err != nil {
		t.Fatalf("Guardian review error = %v", err)
	}
	if decision != state.DecisionApproved || attempts != 2 {
		t.Fatalf("decision = %q, attempts = %d, message = %q", decision, attempts, message)
	}
	select {
	case completed := <-harness.completed:
		if !completed.guardianReviewedActionTruncated {
			t.Fatal("the retried review dropped reviewed_action_truncated")
		}
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("timed out waiting for the Guardian review notification")
	}
}

// TestGuardianPlannedActionTruncationIsStickyLikeRust covers the store half of
// the retry contract: a later complete attempt never clears the flag.
func TestGuardianPlannedActionTruncationIsStickyLikeRust(t *testing.T) {
	store := state.NewReviewStore()
	event, err := store.Start("turn-planned-action-cap", "call-planned-action-cap", state.Action{Type: "command", Command: "echo hello", CWD: "/workspace"})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if !store.SetReviewedActionTruncated(event.ID, true) {
		t.Fatal("SetReviewedActionTruncated() missed the review")
	}
	if !store.SetReviewedActionTruncated(event.ID, false) {
		t.Fatal("SetReviewedActionTruncated() missed the review")
	}
	stored, ok := store.Get(event.ID)
	if !ok || stored == nil {
		t.Fatal("review vanished from the store")
	}
	if !stored.ReviewedActionTruncated {
		t.Fatal("a later complete attempt cleared reviewed_action_truncated")
	}
	if store.SetReviewedActionTruncated("unknown-review", true) {
		t.Fatal("SetReviewedActionTruncated() accepted an unknown review")
	}
}
