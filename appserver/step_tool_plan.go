package appserver

import (
	"context"
	"encoding/json"
	"strings"

	"codex_go/config"
	"codex_go/features"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/tool"
	"codex_go/turn"
)

// rememberedTurnToolInputs keeps the non-model half of a turn's tool plan.
// Rust #44242's `built_tools` plans every sampling step from that step's
// captured model while the rest of the inputs (MCP tools, sandbox, skills,
// environments) stay fixed for the turn, so Go keeps the options assembled at
// turn start and re-derives only the model-dependent fields per step.
type rememberedTurnToolInputs struct {
	turnID       string
	model        string
	cwd          string
	params       turn.TurnStartParams
	cfg          *config.Config
	options      *turn.ToolRegistryOptions
	planRevision uint64
}

// rememberTurnToolOptions records the tool options a turn assembled so a later
// sampling step can be planned from its own model. The newest turn of a thread
// replaces the previous one, which keeps the store bounded by the live threads
// without hooking the turn lifecycle.
func (r *RuntimeRouter) rememberTurnToolOptions(threadID string, turnID string, cwd string, params *turn.TurnStartParams, cfg *config.Config, options *turn.ToolRegistryOptions, effectiveModel ...string) {
	if r == nil || params == nil || options == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return
	}
	model := strings.TrimSpace(params.Model)
	if len(effectiveModel) > 0 && strings.TrimSpace(effectiveModel[0]) != "" {
		model = strings.TrimSpace(effectiveModel[0])
	}
	if model == "" {
		model = strings.TrimSpace(options.Model)
	}
	planRevision := r.turnMCPPlanRevision(threadID, turnID)
	inputs := rememberedTurnToolInputs{
		turnID:       turnID,
		model:        model,
		cwd:          strings.TrimSpace(cwd),
		params:       *params,
		cfg:          cfg,
		options:      options,
		planRevision: planRevision,
	}
	r.stepToolPlansMu.Lock()
	if r.stepToolPlans == nil {
		r.stepToolPlans = make(map[string]rememberedTurnToolInputs)
	}
	r.stepToolPlans[threadID] = inputs
	r.stepToolPlansMu.Unlock()
}

// stepToolPlanForTurn returns the per-step plan builder for a turn. A step that
// keeps the turn's model has nothing to rebuild, so it keeps the turn-start
// plan; a step that switches models is planned from that step's own settings.
func (r *RuntimeRouter) stepToolPlanForTurn(threadID string, turnID string) func(string) (*turn.StepToolPlan, error) {
	if r == nil {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return nil
	}
	return func(modelID string) (*turn.StepToolPlan, error) {
		modelID = strings.TrimSpace(modelID)
		r.refreshRememberedTurnMCPInputs(threadID, turnID)
		inputs, ok := r.rememberedTurnToolInputs(threadID, turnID)
		if !ok || modelID == "" {
			return nil, nil
		}
		if modelID == inputs.model {
			// Switching back to the turn's own model restores the plan the
			// turn started with instead of keeping the previous step's.
			return r.restoreTurnToolPlan(inputs)
		}
		return r.buildStepToolPlan(inputs, modelID)
	}
}

func (r *RuntimeRouter) rememberedTurnToolInputs(threadID string, turnID string) (rememberedTurnToolInputs, bool) {
	r.stepToolPlansMu.Lock()
	defer r.stepToolPlansMu.Unlock()
	inputs, ok := r.stepToolPlans[threadID]
	if !ok || inputs.turnID != turnID {
		return rememberedTurnToolInputs{}, false
	}
	return inputs, true
}

// refreshRememberedTurnMCPInputs rebuilds the turn's remembered MCP tool and
// connector options when accepted steer input raised its MCP requirement
// revision (Rust #70068). The MCP service is asked for its current status with
// the accumulated requirements, so an accepted requirement that is still
// starting keeps the following sampling attempt waiting through the optional
// startup grace.
func (r *RuntimeRouter) refreshRememberedTurnMCPInputs(threadID string, turnID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return
	}
	inputs, ok := r.rememberedTurnToolInputs(threadID, turnID)
	if !ok || inputs.options == nil {
		return
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.TurnID != turnID {
		return
	}
	if inputs.planRevision == active.MCPPlanRevision {
		return
	}
	service := r.mcpServiceForThread(threadID, inputs.cfg)
	if service == nil {
		return
	}
	_ = service.WaitForAppsToolRefresh(context.Background())
	var tools []mcp.RuntimeToolInfo
	var connectors []mcp.RuntimeConnector
	if !r.threadIsIsolatedByID(threadID) {
		activeParams := &inputs.params
		if active.Params != nil {
			activeParams = active.Params
		}
		tools, connectors, _ = r.mcpRuntimeInputsForServiceWithRequirementsAndBinding(
			threadID,
			inputs.cfg,
			service,
			active.RequiredMCPServers,
			active.RequiredPlugins,
			r.mcpDiscoveryModelForTurn(inputs.cfg, activeParams, inputs.model),
		)
	}
	options := *inputs.options
	options.MCPTools = cloneRuntimeToolInfosForStep(tools)
	options.MCPConnectors = append([]mcp.RuntimeConnector(nil), connectors...)
	options.EnableMCP = len(tools) > 0
	r.stepToolPlansMu.Lock()
	current, exists := r.stepToolPlans[threadID]
	if exists && current.turnID == turnID {
		current.options = &options
		current.planRevision = active.MCPPlanRevision
		r.stepToolPlans[threadID] = current
	}
	r.stepToolPlansMu.Unlock()
}

// restoreTurnToolPlan rebuilds the plan the turn started with, which a step
// that switches back to the turn's model must use (Rust's `built_tools` plans
// every step from that step's model, so returning to the turn's model restores
// its tools rather than keeping the previous step's).
func (r *RuntimeRouter) restoreTurnToolPlan(inputs rememberedTurnToolInputs) (*turn.StepToolPlan, error) {
	options := *inputs.options
	router, err := turn.BuildToolRouter(&options)
	if err != nil {
		return nil, err
	}
	hostedTools, err := r.hostedToolsForTurnWithConfig(inputs.cfg, &inputs.params)
	if err != nil {
		return nil, err
	}
	return &turn.StepToolPlan{Router: router, HostedTools: hostedTools, ReplaceHostedTools: true}, nil
}

// buildStepToolPlan rebuilds a sampling step's complete tool plan from the
// step's captured model (Rust `built_tools`).
func (r *RuntimeRouter) buildStepToolPlan(inputs rememberedTurnToolInputs, modelID string) (*turn.StepToolPlan, error) {
	options, hostedTools, err := r.stepToolRegistryOptions(inputs, modelID)
	if err != nil {
		return nil, err
	}
	router, err := turn.BuildToolRouter(options)
	if err != nil {
		return nil, err
	}
	return &turn.StepToolPlan{Router: router, HostedTools: hostedTools, ReplaceHostedTools: true}, nil
}

// stepToolRegistryOptions re-derives the model-dependent half of the turn's
// tool options for a later step: the model catalog decides the tool mode,
// apply_patch, the clock and sleep tools, the catalog-declared and
// catalog-described tools, and whether standalone web search or image
// generation stay registered. Everything the turn resolved before sampling
// (MCP tools, sandbox, skills, environments) is reused unchanged.
func (r *RuntimeRouter) stepToolRegistryOptions(inputs rememberedTurnToolInputs, modelID string) (*turn.ToolRegistryOptions, []any, error) {
	options := *inputs.options
	info := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, inputs.cfg, inputs.params.Originator)
	featureSettings := map[string]bool(nil)
	if inputs.cfg != nil {
		featureSettings = inputs.cfg.FeatureSettings()
	}
	options.Model = modelID
	// Keep MCP tools independent from the turn-start slice. A model-switched
	// Search definition is applied to this step only and must never mutate the
	// remembered turn template (Rust #66744).
	options.MCPTools = cloneRuntimeToolInfosForStep(inputs.options.MCPTools)
	if info != nil {
		options.ToolMode = model.ResolveToolMode(info.ToolMode, featureSettings)
	}
	// Rust model_info.apply_patch_tool_type decides whether the step's model is
	// offered apply_patch at all; a missing entry advertises nothing.
	options.EnableApplyPatch = info != nil && strings.TrimSpace(info.ApplyPatchToolType) != ""
	// Rust #41243: the clock and sleep tools follow the step model's declared
	// capabilities, and the current-time reminder decides the clock provider.
	if inputs.cfg != nil {
		modelHasClock := false
		if info != nil {
			for _, supported := range info.ExperimentalSupportedTools {
				if supported == "clock" {
					modelHasClock = true
					break
				}
			}
		}
		options.EnableCurrentTimeTool, options.EnableSleepTool = decideClockToolEnablement(inputs.cfg, &inputs.params, modelHasClock)
		// Rust #66580: the step model's tool mode decides whether the clock is
		// deferred behind Code Mode's ALL_TOOLS discovery.
		options.CurrentTimeToolExposure = currentTimeToolExposure(inputs.cfg, options.ToolMode)
		options.ClockProvider = nil
		if options.EnableCurrentTimeTool {
			if reminder := inputs.cfg.CurrentTimeReminder(); reminder != nil && reminder.ClockSource == config.CurrentTimeSourceExternal {
				// Rust #61382: external clocks come from the host provider.
				if provider, providerErr := r.resolveTimeProviderForConfig(inputs.cfg); providerErr == nil {
					options.ClockProvider = hostClockProvider{provider: provider}
				} else {
					options.ClockProvider = unavailableClockProvider{err: providerErr}
				}
			}
		}
	}
	// The model catalog supplies the tool schemas, guidance and the tools a
	// model declares as supported; a step model sees only its own entries.
	options.ExperimentalSupportedTools = nil
	options.ModelConfirmationPolicies = nil
	options.FunctionDescriptionPrefixes = nil
	options.ModelToolMessages = nil
	options.IndirectDescriptionPrefixes = nil
	options.SendMessageToUserAsyncDescription = nil
	options.SendMessageToUserAsyncParameters = nil
	options.RequestUserInputAsyncDescription = nil
	options.RequestUserInputAsyncParameters = nil
	options.MCPResourceMessages = nil
	options.CodeModeMessages = nil
	options.ContextManagementMessages = nil
	if info != nil {
		options.ExperimentalSupportedTools = append(options.ExperimentalSupportedTools, info.ExperimentalSupportedTools...)
		if messages := info.ModelMessages; messages != nil {
			options.ModelConfirmationPolicies = messages.ConfirmationPolicies
			if modelTools := messages.Tools; modelTools != nil {
				if modelTools.SendMessageToUserAsync != nil {
					options.SendMessageToUserAsyncDescription = modelTools.SendMessageToUserAsync.Description
					options.SendMessageToUserAsyncParameters = modelTools.SendMessageToUserAsync.Parameters
				}
				options.FunctionDescriptionPrefixes = modelTools.FunctionsNamespaceFunctionsDescriptionPrefixes
				options.ModelToolMessages = modelTools
				options.IndirectDescriptionPrefixes = indirectDescriptionPrefixesFromModel(modelTools.IndirectDescriptionPrefixes)
			}
			options.RequestUserInputAsyncDescription = messages.RequestUserInputAsyncDescription()
			options.RequestUserInputAsyncParameters = messages.RequestUserInputAsyncParametersOverride()
			options.MCPResourceMessages = messages.MCPResources()
			options.CodeModeMessages = messages.CodeMode()
			options.ContextManagementMessages = messages.ContextManagementTools()
		}
	}
	// Rust #45124/#47773: the async user-message and request_user_input tools
	// follow the step model's advertised catalog entries as well.
	freeformAsyncRootAgent := !r.turnThreadIsSubagent(inputs.params.ThreadID)
	requestUserInputEnabled := inputs.cfg == nil || inputs.cfg.ExperimentalRequestUserInputEnabled()
	freeformAsyncFeature := inputs.cfg != nil && features.Enabled(featureSettings, "send_message_to_user_async")
	catalogTools := options.ExperimentalSupportedTools
	if requestUserInputAsyncAvailable(freeformAsyncRootAgent, requestUserInputEnabled, catalogTools) {
		options.ExperimentalSupportedTools = append(options.ExperimentalSupportedTools, tool.DefaultRequestUserInputAsyncToolName)
	}
	if freeformAsyncToolAvailable(freeformAsyncRootAgent, catalogTools, freeformAsyncFeature, inputs.cfg != nil && inputs.cfg.SendMessageToUserAsyncSubagents()) {
		options.ExperimentalSupportedTools = append(options.ExperimentalSupportedTools, tool.DefaultSendMessageToUserAsyncToolName)
	}
	// Standalone web search and standalone image generation are model catalog
	// capabilities, so the step model decides whether they stay registered and
	// whether the turn still declares the hosted tools.
	stepParams := inputs.params
	stepParams.Model = modelID
	options.MCPSearch = r.searchMCPOptionsForTurn(inputs.cfg, &stepParams)
	if options.MCPSearch != nil && options.MCPSearch.UseSearchMCP != nil && *options.MCPSearch.UseSearchMCP &&
		!options.MCPSearch.AppsDisabled && strings.TrimSpace(options.MCPSearch.PolicyError) == "" &&
		options.MCPService != nil && len(options.MCPTools) > 0 {
		if selected, selectErr := options.MCPService.SelectSearchToolsForModel(context.Background(), modelID, options.MCPTools); selectErr == nil {
			options.MCPTools = selected
		} else {
			// A failed model-switch listing keeps the original Search definitions
			// for this step; a later step can retry (Rust #66744).
			options.MCPTools = cloneRuntimeToolInfosForStep(inputs.options.MCPTools)
		}
	}
	nativeWebSearchOptions, err := r.webSearchOptionsForTurn(inputs.cfg, &stepParams)
	if err != nil {
		return nil, nil, err
	}
	imageGenerationOptions, err := r.imageGenerationOptionsForTurn(inputs.cfg, &stepParams)
	if err != nil {
		return nil, nil, err
	}
	options.WebSearch = nativeWebSearchOptions
	options.ImageGeneration = imageGenerationOptions
	hostedTools, err := r.hostedToolsForTurnWithConfig(inputs.cfg, &stepParams)
	if err != nil {
		return nil, nil, err
	}
	return &options, hostedTools, nil
}

func cloneRuntimeToolInfosForStep(tools []mcp.RuntimeToolInfo) []mcp.RuntimeToolInfo {
	if len(tools) == 0 {
		return nil
	}
	out := make([]mcp.RuntimeToolInfo, len(tools))
	for i := range tools {
		out[i] = cloneOneRuntimeToolInfo(tools[i])
	}
	return out
}

func cloneOneRuntimeToolInfo(info mcp.RuntimeToolInfo) mcp.RuntimeToolInfo {
	out := info
	out.PluginDisplayNames = append([]string(nil), info.PluginDisplayNames...)
	out.Tool.InputSchema = cloneStepAnyMap(info.Tool.InputSchema)
	if info.OpenAIFileInputOptionalFields != nil {
		out.OpenAIFileInputOptionalFields = make(map[string][]string, len(info.OpenAIFileInputOptionalFields))
		for key, fields := range info.OpenAIFileInputOptionalFields {
			out.OpenAIFileInputOptionalFields[key] = append([]string(nil), fields...)
		}
	}
	out.Meta = cloneStepJSONValue(info.Meta)
	return out
}

func cloneStepAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	cloned, _ := cloneStepJSONValue(in).(map[string]any)
	if cloned == nil {
		cloned = make(map[string]any, len(in))
		for key, value := range in {
			cloned[key] = value
		}
	}
	return cloned
}

func cloneStepJSONValue(value any) any {
	if value == nil {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var cloned any
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		return value
	}
	return cloned
}
