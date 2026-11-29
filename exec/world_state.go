package exec

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/envutil"
	"codex_go/execpolicy"
	"codex_go/features"
	"codex_go/sandbox"
	"codex_go/session"
)

type execEnvironmentWorldState struct {
	Environments map[string]execEnvironmentWorldStateEntry `json:"environments"`
	CurrentDate  string                                    `json:"current_date,omitempty"`
	Timezone     string                                    `json:"timezone,omitempty"`
	Filesystem   string                                    `json:"filesystem,omitempty"`
}

type execEnvironmentWorldStateEntry struct {
	CWD    string `json:"cwd"`
	Status string `json:"status"`
	Shell  string `json:"shell,omitempty"`
}

// execInitialWorldState records the comparison baseline for the exact startup
// fragments and tool catalog the first sampling request made model-visible.
func execInitialWorldState(req *Request, modelID string, now time.Time, options execWorldStateOptions) (json.RawMessage, error) {
	cfg := options.Config
	state := &session.WorldState{
		AgentsMD:                     json.RawMessage(`{}`),
		AppsInstructions:             json.RawMessage(`false`),
		EnvironmentsInstructions:     execWorldStateJSON(features.Enabled(execFeatureSettings(cfg), "deferred_executor")),
		GitAttribution:               json.RawMessage(`false`),
		ManagedDeveloperInstructions: json.RawMessage(`{}`),
		ContextWindowGuidance:        execWorldStateJSON(""),
		PersistentMode:               json.RawMessage(`{}`),
		RealtimeConversation:         json.RawMessage(`{"active":false}`),
		SkillsCatalog:                execWorldStateJSON(map[string]any{"includeInstructions": cfg == nil || cfg.IncludeSkillInstructions()}),
	}

	modelSnapshot, err := session.EncodeModelStateSnapshot(modelID, session.BaseInstructionsHash(options.Instructions))
	if err != nil {
		return nil, fmt.Errorf("encode exec model world state: %w", err)
	}
	state.Model = modelSnapshot

	if cfg == nil || cfg.IncludePermissionsInstructions() {
		permissionOptions := options.PermissionOptions
		permissionOptions.ApprovedCommandPrefixes = nil
		instructions := execPermissionsInstructions(req, options.PermissionProfile, permissionOptions)
		state.PermissionInstructions = execWorldStateJSON(map[string]any{
			"instructions":              sandbox.WorldStateFragmentHash(contextfrag.RoleDeveloper, instructions),
			"approved_command_prefixes": canonicalExecWorldStatePrefixes(options.PermissionOptions.ApprovedCommandPrefixes),
		})
	} else {
		state.ApprovedCommandPrefixes = execWorldStateJSON(canonicalExecWorldStatePrefixes(options.PermissionOptions.ApprovedCommandPrefixes))
	}

	if cfg == nil || cfg.IncludeCollaborationModeInstructions() {
		state.CollaborationMode = execCollaborationWorldState(modelID, options.CollaborationMode)
	}

	if strings.TrimSpace(options.MultiAgentUsageHint) != "" {
		hash := session.TextWorldStateFragmentHash(contextfrag.RoleDeveloper, options.MultiAgentUsageHint)
		state.MultiAgentUsageHint = execWorldStateJSON(hash)
		state.MultiAgentMode = execWorldStateJSON(map[string]any{
			"mode":            execMultiAgentModeSnapshot(options.MultiAgentModeHint),
			"usage_hint_hash": hash,
		})
	} else {
		state.MultiAgentMode = execWorldStateJSON(map[string]any{"mode": nil})
	}

	if strings.TrimSpace(options.HostSkills) != "" {
		state.HostSkillsCatalog = execWorldStateJSON(map[string]any{
			"body":                options.HostSkills,
			"includeInstructions": cfg == nil || cfg.IncludeSkillInstructions(),
		})
	}

	if pluginInstructions := options.PluginInstructions; strings.TrimSpace(pluginInstructions) != "" {
		state.PluginsInstructions = execWorldStateJSON(map[string]any{
			"instructions": session.WorldStateJSONHash(pluginInstructions),
			"catalog":      options.PluginCatalog,
		})
	} else {
		state.PluginsInstructions = json.RawMessage(`false`)
	}

	if cfg == nil || cfg.IncludeEnvironmentContext() {
		environmentTime := options.EnvironmentTime
		if environmentTime.IsZero() {
			environmentTime = now
		}
		environmentSnapshot, snapshotErr := execEnvironmentWorldStateSnapshot(req, options.PermissionProfile, environmentTime, cfg)
		if snapshotErr != nil {
			return nil, snapshotErr
		}
		state.Environments = execWorldStateJSON(environmentSnapshot)
	}

	if len(options.DeferredToolNamespaces) > 0 && features.Enabled(execFeatureSettings(cfg), "deferred_tool_world_state") {
		deferred := make(map[string]string, len(options.DeferredToolNamespaces))
		for namespace, description := range options.DeferredToolNamespaces {
			deferred[strings.TrimSpace(namespace)] = strings.TrimSpace(strings.Split(description, "\n")[0])
		}
		state.Tools = execWorldStateJSON(deferred)
	}

	hashes, err := session.TopLevelToolsHashes(options.ToolDefinitions)
	if err != nil {
		return nil, fmt.Errorf("hash exec top-level tools: %w", err)
	}
	state.TopLevelTools, err = session.EncodeTopLevelToolsSnapshot(hashes)
	if err != nil {
		return nil, fmt.Errorf("encode exec top-level tools: %w", err)
	}

	state.ModelCatalog = execWorldStateJSON(session.TextWorldStateFragmentHash(
		contextfrag.RoleDeveloper,
		"<model_catalog>\nThe previous spawn_agent model catalog no longer applies.\n</model_catalog>",
	))
	return session.EncodeWorldState(state)
}

func canonicalExecWorldStatePrefixes(prefixes [][]string) [][]string {
	canonical := execpolicy.CanonicalCommandPrefixes(prefixes)
	if canonical == nil {
		return [][]string{}
	}
	return canonical
}

func execCollaborationWorldState(modelID string, collaboration map[string]any) json.RawMessage {
	mode := "default"
	instructions := ""
	if collaboration != nil {
		if value := strings.TrimSpace(execStringFromAny(collaboration["mode"])); value != "" {
			mode = value
		}
		if settings, ok := collaboration["settings"].(map[string]any); ok {
			modelID = firstNonEmpty(strings.TrimSpace(execStringFromAny(settings["model"])), modelID)
			instructions = execStringFromAny(settings["developer_instructions"])
		}
	}
	return execWorldStateJSON(map[string]any{
		"mode":         mode,
		"model":        strings.TrimSpace(modelID),
		"instructions": session.TextWorldStateFragmentHash(contextfrag.RoleDeveloper, "<collaboration_mode>"+instructions+"</collaboration_mode>"),
	})
}

func execMultiAgentModeSnapshot(hint string) any {
	hint = strings.TrimSpace(hint)
	switch hint {
	case "":
		return nil
	case "Any earlier instruction enabling proactive multi-agent delegation no longer applies. Do not spawn sub-agents unless the user or applicable AGENTS.md/skill instructions explicitly ask for sub-agents, delegation, or parallel agent work.":
		return "explicitRequestOnly"
	case "Proactive multi-agent delegation is active. Any earlier developer instruction requiring an explicit user request before spawning sub-agents no longer applies. This mode remains active until a later multi-agent mode developer message changes it. User requests override this hint.\n\nIf at any point you can parallelize work by delegating tasks to another agent (no matter if you are root or subagent), you should do so using collaboration tools if it could save time or improve quality.":
		return "proactive"
	default:
		return map[string]string{"custom": hint}
	}
}

func execEnvironmentWorldStateSnapshot(req *Request, permissions *config.SandboxPermissionProfileResolution, now time.Time, cfg *config.Config) (execEnvironmentWorldState, error) {
	cwd := absoluteRequestCWD(req)
	filesystem, err := execFileSystemContext(req, permissions)
	if err != nil {
		return execEnvironmentWorldState{}, fmt.Errorf("render exec world-state filesystem context: %w", err)
	}
	snapshot := execEnvironmentWorldState{
		Environments: map[string]execEnvironmentWorldStateEntry{
			"local": {CWD: filepath.Clean(cwd), Status: "available", Shell: defaultEnvironmentShellName()},
		},
		Filesystem: filesystem,
	}
	if cfg == nil || cfg.IncludeEnvironmentContextTime() {
		if now.IsZero() {
			now = time.Now()
		}
		snapshot.CurrentDate = now.Format("2006-01-02")
		snapshot.Timezone = execEnvironmentTimezoneName(now)
		if features.Enabled(execFeatureSettings(cfg), "utc_environment_date") {
			snapshot.CurrentDate = now.UTC().Format("2006-01-02")
		}
	}
	return snapshot, nil
}

func execEnvironmentTimezoneName(now time.Time) string {
	if name := strings.TrimSpace(now.Location().String()); name != "" && name != "Local" {
		return name
	}
	return envutil.LocalTimezoneName()
}

func execFeatureSettings(cfg *config.Config) map[string]bool {
	if cfg == nil {
		return nil
	}
	return cfg.FeatureSettings()
}

func execWorldStateJSON(value any) json.RawMessage {
	encoded, _ := json.Marshal(value)
	return encoded
}
