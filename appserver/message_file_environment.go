package appserver

import (
	"context"
	"strings"

	"codex_go/model"
	"codex_go/protocol"
	"codex_go/turn"
	"codex_go/utils"
)

// messageFileEnvironmentForTurn resolves an unambiguous remote environment.
func (r *RuntimeRouter) messageFileEnvironmentForTurn(threadID, turnID string) *protocol.MessageFileEnvironment {
	if r == nil || r.services.Environment == nil {
		return nil
	}
	selections := r.currentTurnEnvironmentSelections(threadID, turnID)
	if len(selections) != 1 {
		return nil
	}
	return r.messageFileEnvironmentForSelection(selections[0])
}

func (r *RuntimeRouter) messageFileEnvironmentForSelection(selection map[string]any) *protocol.MessageFileEnvironment {
	state, err := environmentConfigStateFromAnyMap(selection)
	if err != nil || state.Kind == EnvironmentConfigPending || state.Kind == EnvironmentConfigFailed {
		return nil
	}
	environmentID := selectionEnvironmentID(selection)
	if environmentID == "" || environmentID == "local" {
		return nil
	}
	// The implicit local environment is not registered. A selected record
	// therefore identifies a remote executor, matching Environment::is_remote.
	if _, ok := r.environmentRecordForSelection(selection); !ok {
		return nil
	}
	rawCWD := strings.TrimSpace(firstNonEmpty(
		threadItemStringFromAnyMap(selection, "cwd"),
		threadItemStringFromAnyMap(selection, "CWD"),
	))
	cwd, ok := messageFilePath(rawCWD)
	if !ok {
		return nil
	}
	rawRoots := stringSliceFromAny(firstNonNil(selection["workspaceRoots"], selection["workspace_roots"]))
	if len(rawRoots) == 0 && state.Kind == EnvironmentConfigReady && state.Config != nil {
		rawRoots = append([]string(nil), state.Config.WorkspaceRoots...)
	}
	if len(rawRoots) == 0 {
		rawRoots = []string{rawCWD}
	}
	roots := make([]string, 0, len(rawRoots))
	for _, rawRoot := range rawRoots {
		if root, ok := messageFilePath(rawRoot); ok {
			roots = append(roots, root)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	return &protocol.MessageFileEnvironment{
		EnvironmentID:  environmentID,
		CWD:            stringPointer(cwd),
		WorkspaceRoots: roots,
	}
}

type messageFileEnvironmentKey struct{}

func (r *RuntimeRouter) runtimeSamplingStepContext(threadID, turnID string) func(context.Context, string, string) context.Context {
	guardianContext := r.guardianSamplingStepContext(threadID, turnID)
	return func(ctx context.Context, modelID, effort string) context.Context {
		ctx = guardianContext(ctx, modelID, effort)
		// Rust #69525: the renderer selected in the turn's extension store
		// labels this step's streamed assistant text and completed messages.
		if renderer := r.agentMessageRendererForTurn(turnID); renderer != nil {
			ctx = turn.WithAgentMessageRenderer(ctx, renderer)
		}
		// Rust #70565: the step's session telemetry is exposed as
		// ExtensionMetrics only while the session's exporter is active.
		if session := r.sessionTelemetryForThread(threadID); session != nil {
			if modelID = strings.TrimSpace(modelID); modelID != "" {
				session.WithModel(modelID, modelID)
			}
			if session.MetricsEnabled() {
				ctx = turn.WithExtensionMetrics(ctx, session)
			}
		}
		return context.WithValue(ctx, messageFileEnvironmentKey{}, r.messageFileEnvironmentForTurn(threadID, turnID))
	}
}

// agentMessageRendererForTurn reads the renderer an extension selected for the
// turn's sampling steps (Rust #69525 `AgentMessageRenderer`).
func (r *RuntimeRouter) agentMessageRendererForTurn(turnID string) *turn.AgentMessageRenderer {
	if r == nil {
		return nil
	}
	value, ok := r.internalHost.turnStore(turnID).Get(AgentMessageRendererExtensionKey)
	if !ok {
		return nil
	}
	renderer, _ := value.(*turn.AgentMessageRenderer)
	return renderer
}

// messageFilePath mirrors Rust's LegacyAppPathString::from(PathUri) round-trip
// guard. A lossy conversion could resolve a relative link against the wrong
// directory, so those locations are omitted.
func messageFilePath(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	uri, ok := utils.InferredPathURI(raw)
	if !ok || uri == nil {
		return "", false
	}
	native := uri.NativePathString()
	legacy := utils.NewLegacyAppPathString(native)
	roundTrip, ok := legacy.ToInferredPathURI()
	if !ok || roundTrip == nil || !roundTrip.Equal(uri) {
		return "", false
	}
	return native, true
}

func annotateAgentItemFileEnvironment(item *model.AgentItem, environment *protocol.MessageFileEnvironment) {
	if item == nil || environment == nil || (item.Type != "message" && item.Type != "agent_message") {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	item.Data["fileEnvironment"] = *environment
}

func agentItemMessageFileEnvironment(item model.AgentItem) *protocol.MessageFileEnvironment {
	return threadItemMessageFileEnvironment(item.Data)
}

func projectAgentItemFileEnvironment(ctx context.Context, item *model.AgentItem) {
	environment, _ := ctx.Value(messageFileEnvironmentKey{}).(*protocol.MessageFileEnvironment)
	annotateAgentItemFileEnvironment(item, environment)
}

func messageFileEnvironmentFromAgentLoopResult(result *turn.AgentLoopResult) *protocol.MessageFileEnvironment {
	if result == nil {
		return nil
	}
	responses := result.ModelResponses()
	for i := len(responses) - 1; i >= 0; i-- {
		response := responses[i]
		if response == nil {
			continue
		}
		for j := len(response.Items) - 1; j >= 0; j-- {
			item := response.Items[j]
			if item.Type != "message" && item.Type != "agent_message" {
				continue
			}
			if strings.TrimSpace(item.Text) == "" {
				continue
			}
			if delivery := strings.TrimSpace(stringFromAny(item.Data["delivery"])); delivery != "" {
				continue
			}
			return agentItemMessageFileEnvironment(item)
		}
	}
	return nil
}
