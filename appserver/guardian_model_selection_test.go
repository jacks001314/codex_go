package appserver

import (
	"context"
	"strings"
	"testing"

	"codex_go/config"
	codexctx "codex_go/context"
	"codex_go/model"
	"codex_go/state"
	"codex_go/tool"
	"codex_go/turn"
)

func TestGuardianModelSelectionScopesLateTools(t *testing.T) {
	const threadID, turnID = "model-selection-thread", "model-selection-turn"
	textModel := model.ModelInfo{Slug: "test-text"}
	computerModel := model.ModelInfo{Slug: "test-computer", NodeReplAutoReviewRequired: true}
	router := NewRuntimeRouter(RuntimeServices{
		Config: config.NewConfigService(t.TempDir()),
		Models: model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{textModel, computerModel}})),
	})
	if err := router.threads.RegisterTurn(threadID, turnID, nil, 0, &turn.TurnStartParams{ThreadID: threadID, Model: computerModel.Slug}); err != nil {
		t.Fatal(err)
	}
	router.updateActiveRuntimeTurnAnalytics(threadID, turnID, "", &appTurnRunConfig{Model: computerModel.Slug, ModelInfo: &computerModel, Config: &config.Config{
		Values: map[string]any{"features": map[string]any{"guardian_enhanced_node_repl_transcripts": true}},
	}})
	start := router.guardianSamplingStepContext(threadID, turnID)
	first := start(context.Background(), computerModel.Slug, "low")
	same := start(context.Background(), computerModel.Slug, "high")
	second := start(context.Background(), textModel.Slug, "low")
	last := start(context.Background(), computerModel.Slug, "low")
	firstStep := guardianIssuingStepFor(first, threadID, turnID)
	secondStep := guardianIssuingStepFor(second, threadID, turnID)
	lastStep := guardianIssuingStepFor(last, threadID, turnID)
	if firstStep == nil || secondStep == nil || lastStep == nil || guardianIssuingStepFor(same, threadID, turnID).selection != firstStep.selection ||
		firstStep.selection.generation >= secondStep.selection.generation || secondStep.selection.generation >= lastStep.selection.generation {
		t.Fatalf("selection was not stable within one model or refreshed on switch: %#v %#v %#v", firstStep, secondStep, lastStep)
	}
	if firstStep.evidenceMode != codexctx.NodeReplEvidenceMultimodal || secondStep.evidenceMode != codexctx.NodeReplEvidenceTextOnly {
		t.Fatalf("evidence modes for issuing models = %v and %v", firstStep.evidenceMode, secondStep.evidenceMode)
	}
	for _, evidence := range []struct {
		ctx context.Context
		id  string
	}{{second, "text-step"}, {context.WithoutCancel(first), "computer-step"}} {
		router.recordNodeReplReviewEvidenceForStep(evidence.ctx, threadID, turnID, &turn.ToolExecutionResult{
			Invocation: &tool.Invocation{CallID: evidence.id, ToolName: tool.ToolName{Namespace: "node_repl", Name: "js"}, Source: tool.InvocationSourceCodeMode},
			Output: &tool.Output{Success: true, Data: map[string]any{"content": []any{
				map[string]any{"type": "text", "text": evidence.id},
				map[string]any{"type": "image", "mimeType": "image/png", "data": "AAAA"},
			}}},
		})
	}
	fragment := router.guardianReviewNodeReplEvidence(threadID, 0)
	if fragment == nil || len(fragment.ImageRefs()) != 1 || !strings.Contains(fragment.Body(), "text-step") || !strings.Contains(fragment.Body(), "computer-step") {
		t.Fatalf("evidence recorded out of order = %#v", fragment)
	}
	current := router.guardianServingAuthorization(threadID, turnID)
	if current.ModelSelection != lastStep.selection.generation {
		t.Fatalf("active serving authorization model = %d", current.ModelSelection)
	}
	old := current
	old.ModelSelection = firstStep.selection.generation
	if (state.ServingAssessment{Authorization: old}).AllowsSynchronousReviewSkip(current) {
		t.Fatal("authorization for the first selection matched after switching away and back")
	}
	reviewer := &modelGuardianReviewer{}
	late := reviewer.beginApprovalToolCall(threadID, "old", firstStep.selection)
	reviewer.beginApprovalToolCall(threadID, "new", lastStep.selection)
	reviewer.markScored(threadID, firstStep.selection, late)
	if got := reviewer.scoreLag(threadID, "new", lastStep.selection); got != 1 {
		t.Fatalf("late review modified the active selection's score progress: lag=%d", got)
	}
}
