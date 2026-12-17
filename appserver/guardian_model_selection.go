package appserver

import (
	"context"
	"reflect"

	"codex_go/config"
	codexctx "codex_go/context"
	"codex_go/features"
	"codex_go/model"
)

type guardianModelSelection struct {
	generation uint64
	slug       string
	info       *model.ModelInfo
	origin     model.ModelOrigin
	// Accessed under the reviewer's score mutex.
	scoreProgress guardianScoreProgress
}

type guardianIssuingStep struct {
	threadID     string
	turnID       string
	selection    *guardianModelSelection
	effort       string
	evidenceMode codexctx.NodeReplReviewEvidenceMode
	maxToolLag   int
}

type guardianIssuingStepKey struct{}

func guardianIssuingStepFor(ctx context.Context, threadID, turnID string) *guardianIssuingStep {
	if ctx == nil {
		return nil
	}
	step, _ := ctx.Value(guardianIssuingStepKey{}).(*guardianIssuingStep)
	if step == nil || step.threadID != threadID || step.turnID != turnID {
		return nil
	}
	return step
}

func (r *RuntimeRouter) guardianSamplingStepContext(threadID, turnID string) func(context.Context, string, string) context.Context {
	return func(ctx context.Context, slug, effort string) context.Context {
		active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
		if active == nil {
			return ctx
		}
		cfg := r.guardianTurnConfig(active)
		info := capturedModelInfoForRunConfig(active.RunConfig, slug)
		origin := model.ModelOrigin("")
		if info != nil {
			origin = active.RunConfig.ModelOrigin
		} else {
			info = r.modelInfoForRuntimeWithConfig(slug, cfg)
		}
		if origin == "" {
			origin = r.guardianCatalogModelOrigin(cfg, slug)
		}
		var selected *guardianModelSelection
		r.threads.UpdateTurn(threadID, turnID, func(live *activeRuntimeTurn) {
			previous := live.GuardianModelSelection
			if previous != nil && previous.slug == slug && previous.origin == origin && reflect.DeepEqual(previous.info, info) {
				selected = previous
				return
			}
			selected = &guardianModelSelection{generation: 1, slug: slug, info: info, origin: origin}
			if previous != nil {
				selected.generation = previous.generation + 1
			}
			live.GuardianModelSelection = selected
		})
		if selected == nil {
			return ctx
		}
		return context.WithValue(ctx, guardianIssuingStepKey{}, &guardianIssuingStep{
			threadID: threadID, turnID: turnID, selection: selected, effort: effort,
			evidenceMode: guardianNodeReplEvidenceMode(cfg, info), maxToolLag: guardianMaxToolCallLag(cfg, info),
		})
	}
}

func guardianNodeReplEvidenceMode(cfg *config.Config, info *model.ModelInfo) codexctx.NodeReplReviewEvidenceMode {
	if cfg == nil {
		return codexctx.NodeReplEvidenceDisabled
	}
	settings := cfg.FeatureSettings()
	return codexctx.NodeReplReviewEvidenceModeFor(
		nodeReplAutoReviewRequiredForModel(info),
		features.Enabled(settings, "guardian_enhanced_node_repl_transcripts"),
		features.Enabled(settings, "guardian_node_repl_transcript_images"),
	)
}
