package config

import (
	"fmt"
	"sort"
	"strings"
)

const (
	TokenBudgetReminderMessageTemplateMaxBytes = 2000
	TokenBudgetGuidanceMessageMaxBytes         = 2000
	AutoCompactFallbackPromptMaxBytes          = 2000
	// HarnessV1HistoryNotesAPIVersion is the hosted history/notes contract that
	// keeps hosted note bodies in agent.thread_hint (Rust #69032).
	HarnessV1HistoryNotesAPIVersion           = "harness_v1"
	DefaultTokenBudgetReminderMessageTemplate = "Your context window is nearly exhausted (only {n_remaining} tokens remaining) and will be automatically reset for you soon. Once reset, message items in current context window will be cleared in the new window, but notes and history items will be persistent across windows."
)

type TokenBudgetDefaults struct {
	Enabled                  bool
	UseHistoryNotesExtension bool
	// HistoryNotesAPIVersion mirrors the model's hosted history/notes contract
	// (Rust #69032). "harness_v1" keeps hosted note bodies in agent.thread_hint.
	HistoryNotesAPIVersion          string
	ReminderThresholdTokens         int
	ReminderMessageTemplate         string
	GuidanceMessage                 string
	AutoCompactFallbackPrompt       string
	AutoCompactFallbackBufferTokens int
}

type TokenBudgetConfig struct {
	Enabled                         bool
	UseHistoryNotesExtension        bool
	ContextWindowAsToolOutput       bool
	ReminderThresholdTokens         *int
	ReminderMessageTemplate         string
	GuidanceMessage                 string
	AutoCompactFallbackPrompt       string
	AutoCompactFallbackBufferTokens *int
}

// Clone returns an independent copy of the token-budget preferences.
func (c *TokenBudgetConfig) Clone() *TokenBudgetConfig {
	if c == nil {
		return nil
	}
	clone := *c
	if c.ReminderThresholdTokens != nil {
		value := *c.ReminderThresholdTokens
		clone.ReminderThresholdTokens = &value
	}
	if c.AutoCompactFallbackBufferTokens != nil {
		value := *c.AutoCompactFallbackBufferTokens
		clone.AutoCompactFallbackBufferTokens = &value
	}
	return &clone
}

// HistoryNotesEnabled mirrors Rust Config::history_notes_enabled (#69017): the
// resolved token-budget preference is the one gate the history-notes tools, the
// prompt context, and history ingestion all share.
func (c *TokenBudgetConfig) HistoryNotesEnabled() bool {
	return c != nil && c.UseHistoryNotesExtension
}

func (c *Config) TokenBudgetConfig() (*TokenBudgetConfig, error) {
	return c.TokenBudgetConfigWithDefaults(nil)
}

// HistoryNotesEnabled reports the configured history-notes gate on a turn
// configuration before model-owned token-budget defaults are resolved against
// the step's model (Rust Config::history_notes_enabled, #69017).
func (c *Config) HistoryNotesEnabled() bool {
	if c == nil {
		return false
	}
	budget, err := c.TokenBudgetConfig()
	return err == nil && budget.HistoryNotesEnabled()
}

func (c *Config) TokenBudgetConfigWithDefaults(defaults *TokenBudgetDefaults) (*TokenBudgetConfig, error) {
	out := &TokenBudgetConfig{ReminderMessageTemplate: DefaultTokenBudgetReminderMessageTemplate}
	if c == nil || c.Values == nil {
		return out, nil
	}
	features, _ := c.Values["features"].(map[string]any)
	raw := features["token_budget"]
	if _, configured := features["token_budget"]; !configured {
		if defaults == nil || !defaults.Enabled {
			return out, nil
		}
		out.Enabled = true
		out.UseHistoryNotesExtension = defaults.UseHistoryNotesExtension
		candidate := *out
		applyTokenBudgetDefaults(&candidate, defaults)
		if validateTokenBudgetConfig(&candidate) == nil {
			return &candidate, nil
		}
		return out, nil
	}
	if enabled, ok := raw.(bool); ok {
		out.Enabled = enabled
		if enabled && defaults != nil {
			candidate := *out
			applyTokenBudgetDefaults(&candidate, defaults)
			if validateTokenBudgetConfig(&candidate) == nil {
				return &candidate, nil
			}
		}
		return out, nil
	}
	table, ok := raw.(map[string]any)
	if !ok {
		return out, nil
	}
	out.Enabled, _ = table["enabled"].(bool)
	hasExplicitSettings := false
	for key := range table {
		// Rust #39830/#61452: the history-notes gate and the context-window
		// rendering mode are switches, not explicit token-budget overrides.
		if key != "enabled" && key != "use_history_notes_extension" && key != "context_window_as_tool_output" {
			hasExplicitSettings = true
			break
		}
	}
	if value, ok := table["use_history_notes_extension"].(bool); ok {
		out.UseHistoryNotesExtension = value
	}
	if value, ok := table["context_window_as_tool_output"].(bool); ok {
		out.ContextWindowAsToolOutput = value
	}
	if out.Enabled && !hasExplicitSettings && defaults != nil {
		candidate := *out
		applyTokenBudgetDefaults(&candidate, defaults)
		if err := validateTokenBudgetConfig(&candidate); err == nil {
			return &candidate, nil
		}
	}
	if rawThreshold, exists := table["reminder_threshold_tokens"]; exists {
		value, ok := configPositiveInt(rawThreshold)
		if !ok {
			return nil, fmt.Errorf("features.token_budget.reminder_threshold_tokens must be positive")
		}
		out.ReminderThresholdTokens = &value
	}
	if value, ok := table["reminder_message_template"].(string); ok {
		out.ReminderMessageTemplate = strings.TrimSpace(value)
	}
	if value, ok := table["guidance_message"].(string); ok {
		out.GuidanceMessage = strings.TrimSpace(value)
	}
	if value, ok := table["auto_compact_fallback_prompt"].(string); ok {
		out.AutoCompactFallbackPrompt = strings.TrimSpace(value)
	}
	if rawBuffer, exists := table["auto_compact_fallback_buffer_tokens"]; exists {
		value, ok := configPositiveInt(rawBuffer)
		if !ok {
			return nil, fmt.Errorf("features.token_budget.auto_compact_fallback_buffer_tokens must be positive")
		}
		out.AutoCompactFallbackBufferTokens = &value
	}
	if err := validateTokenBudgetConfig(out); err != nil {
		return nil, err
	}
	return out, nil
}

// HasExplicitTokenBudgetConfig reports whether the user or a config layer
// supplied features.token_budget. Model defaults may activate the feature only
// when this is false (Rust token_budget::apply_model_defaults, #41803).
func (c *Config) HasExplicitTokenBudgetConfig() bool {
	if c == nil || c.Values == nil {
		return false
	}
	features, _ := c.Values["features"].(map[string]any)
	_, configured := features["token_budget"]
	return configured
}

// ExplicitTokenBudgetDisabled reports whether features.token_budget is
// explicitly disabled (`token_budget = false` or `token_budget.enabled = false`)
// in any config layer, including session overrides. Rust #70026 checks the
// effective layer stack so an explicit opt-out is never reactivated behind the
// user's back by experimental context management.
func (c *Config) ExplicitTokenBudgetDisabled() bool {
	if c == nil {
		return false
	}
	layers := cloneLayers(c.featureLayers)
	sort.SliceStable(layers, func(i, j int) bool {
		return layers[i].Name.Precedence() < layers[j].Name.Precedence()
	})
	for _, layer := range layers {
		if layer.DisabledReason != nil {
			continue
		}
		if values, ok := layer.Config.(map[string]any); ok && tokenBudgetDisabledInValues(values) {
			return true
		}
	}
	return tokenBudgetDisabledInValues(c.Values)
}

func tokenBudgetDisabledInValues(values map[string]any) bool {
	if values == nil {
		return false
	}
	features, _ := values["features"].(map[string]any)
	raw, configured := features["token_budget"]
	if !configured {
		return false
	}
	if enabled, ok := raw.(bool); ok {
		return !enabled
	}
	if table, ok := raw.(map[string]any); ok {
		enabled, ok := table["enabled"].(bool)
		return ok && !enabled
	}
	return false
}

// HasExplicitTokenBudgetSettings reports whether the resolved configuration
// supplies token-budget values beyond activation and the history-notes gate.
// Rust token_budget::has_explicit_settings uses the same distinction when it
// decides whether a step's model-owned defaults may replace the values.
func (c *Config) HasExplicitTokenBudgetSettings() bool {
	if c == nil || c.Values == nil {
		return false
	}
	features, _ := c.Values["features"].(map[string]any)
	table, _ := features["token_budget"].(map[string]any)
	for key := range table {
		if key != "enabled" && key != "use_history_notes_extension" && key != "context_window_as_tool_output" {
			return true
		}
	}
	return false
}

// UseModelTokenBudgetDefaults reports whether a turn should resolve model-owned
// defaults for each sampling step. Activation gates alone do not count as an
// explicit token-budget setting, matching Rust has_explicit_settings.
func (c *Config) UseModelTokenBudgetDefaults(defaults *TokenBudgetDefaults, featureEnabled bool) bool {
	if c == nil || c.HasExplicitTokenBudgetSettings() {
		return false
	}
	if c.Requirements != nil {
		if enabled, pinned := c.Requirements.FeatureRequirements["token_budget"]; pinned && !enabled {
			return false
		}
	}
	if featureEnabled {
		return true
	}
	// An explicit disabled value must not be overridden by model metadata.
	return !c.HasExplicitTokenBudgetConfig() && defaults != nil && defaults.Enabled
}

// ResolveTokenBudgetConfig resolves captured turn preferences against a
// model's defaults. Callers must capture the preferences once per turn so a
// config reload cannot change later steps of the same turn.
func ResolveTokenBudgetConfig(configured *TokenBudgetConfig, useModelDefaults bool, defaults *TokenBudgetDefaults, featureEnabled bool) *TokenBudgetConfig {
	resolved := configured.Clone()
	if resolved == nil {
		resolved = &TokenBudgetConfig{}
	}
	resolved.Enabled = resolved.Enabled || featureEnabled
	// Rust #69032: hosted note bodies belong in agent.thread_hint, even with
	// custom budget prompts, so the harness contract renders the context window
	// as tool output.
	if defaults != nil && resolved.UseHistoryNotesExtension && strings.TrimSpace(defaults.HistoryNotesAPIVersion) == HarnessV1HistoryNotesAPIVersion {
		resolved.ContextWindowAsToolOutput = true
	}
	if !useModelDefaults || defaults == nil {
		return resolved
	}

	threshold := defaults.ReminderThresholdTokens
	buffer := defaults.AutoCompactFallbackBufferTokens
	candidate := &TokenBudgetConfig{
		Enabled:                         resolved.Enabled || defaults.Enabled,
		UseHistoryNotesExtension:        resolved.UseHistoryNotesExtension,
		ContextWindowAsToolOutput:       resolved.ContextWindowAsToolOutput,
		ReminderThresholdTokens:         &threshold,
		ReminderMessageTemplate:         strings.TrimSpace(defaults.ReminderMessageTemplate),
		GuidanceMessage:                 strings.TrimSpace(defaults.GuidanceMessage),
		AutoCompactFallbackPrompt:       strings.TrimSpace(defaults.AutoCompactFallbackPrompt),
		AutoCompactFallbackBufferTokens: &buffer,
	}
	if err := validateTokenBudgetConfig(candidate); err != nil {
		return resolved
	}
	return candidate
}

func applyTokenBudgetDefaults(out *TokenBudgetConfig, defaults *TokenBudgetDefaults) {
	if out == nil || defaults == nil {
		return
	}
	threshold := defaults.ReminderThresholdTokens
	buffer := defaults.AutoCompactFallbackBufferTokens
	out.ReminderThresholdTokens = &threshold
	out.ReminderMessageTemplate = strings.TrimSpace(defaults.ReminderMessageTemplate)
	out.GuidanceMessage = strings.TrimSpace(defaults.GuidanceMessage)
	out.AutoCompactFallbackPrompt = strings.TrimSpace(defaults.AutoCompactFallbackPrompt)
	out.AutoCompactFallbackBufferTokens = &buffer
}

func validateTokenBudgetConfig(value *TokenBudgetConfig) error {
	if value == nil {
		return nil
	}
	if value.ReminderThresholdTokens != nil && *value.ReminderThresholdTokens <= 0 {
		return fmt.Errorf("features.token_budget.reminder_threshold_tokens must be positive")
	}
	if strings.TrimSpace(value.ReminderMessageTemplate) == "" {
		return fmt.Errorf("features.token_budget.reminder_message_template must not be empty")
	}
	if len(value.ReminderMessageTemplate) > TokenBudgetReminderMessageTemplateMaxBytes {
		return fmt.Errorf("features.token_budget.reminder_message_template must not exceed %d bytes", TokenBudgetReminderMessageTemplateMaxBytes)
	}
	if len(value.GuidanceMessage) > TokenBudgetGuidanceMessageMaxBytes {
		return fmt.Errorf("features.token_budget.guidance_message must not exceed %d bytes", TokenBudgetGuidanceMessageMaxBytes)
	}
	if len(value.AutoCompactFallbackPrompt) > AutoCompactFallbackPromptMaxBytes {
		return fmt.Errorf("features.token_budget.auto_compact_fallback_prompt must not exceed %d bytes", AutoCompactFallbackPromptMaxBytes)
	}
	if value.AutoCompactFallbackPrompt != "" && value.AutoCompactFallbackBufferTokens == nil {
		return fmt.Errorf("features.token_budget.auto_compact_fallback_buffer_tokens is required when auto_compact_fallback_prompt is set")
	}
	if value.AutoCompactFallbackBufferTokens != nil && *value.AutoCompactFallbackBufferTokens <= 0 {
		return fmt.Errorf("features.token_budget.auto_compact_fallback_buffer_tokens must be positive")
	}
	return nil
}

// RecentNotes mirrors Rust's `RecentNotes` enum (#70013): what recent-note
// preloading contributes to the thread hint independently of Notes tool
// access.
type RecentNotes string

const (
	RecentNotesNone    RecentNotes = "none"
	RecentNotesNames   RecentNotes = "names"
	RecentNotesContent RecentNotes = "content"
)

// NotesToolConfig mirrors Rust's `NotesToolConfig` (#70013). Nil fields mean
// "follow the active token-budget default".
type NotesToolConfig struct {
	Enabled *bool
	Recent  *RecentNotes
}

// HistoryNotesConfig mirrors Rust's `HistoryNotesConfig` (#70013): the single
// selection shared by tool registration, history ingestion, and window hints.
type HistoryNotesConfig struct {
	History     bool
	Notes       bool
	RecentNotes RecentNotes
}

// Enabled reports whether any history/notes surface (tools or recent-note
// preloading) is active for this step.
func (c HistoryNotesConfig) Enabled() bool {
	return c.History || c.Notes || c.RecentNotes != RecentNotesNone
}

// HistoryNotes resolves the independent tools.history, tools.notes.enabled,
// and tools.notes.recent settings against the active token-budget preference
// (Rust Config::history_notes, #70013).
func (c *Config) HistoryNotes() HistoryNotesConfig {
	return c.historyNotesWithDefaults(c.HistoryNotesEnabled())
}

// HistoryNotesWithExperimentalContext resolves the selection when experimental
// context management activates the history-notes extension. Explicit
// tools.history / tools.notes settings still win over the experimental default
// (Rust #70013/#70026).
func (c *Config) HistoryNotesWithExperimentalContext() HistoryNotesConfig {
	return c.historyNotesWithDefaults(true)
}

func (c *Config) historyNotesWithDefaults(defaults bool) HistoryNotesConfig {
	history := defaults
	notes := defaults
	recent := RecentNotesNone
	recentExplicit := false
	if c != nil && c.Values != nil {
		if tools, ok := c.Values["tools"].(map[string]any); ok {
			if value, ok := tools["history"].(bool); ok {
				history = value
			}
			if noteTable, ok := tools["notes"].(map[string]any); ok {
				if value, ok := noteTable["enabled"].(bool); ok {
					notes = value
				}
				if value, ok := noteTable["recent"].(string); ok {
					recentExplicit = true
					switch RecentNotes(strings.TrimSpace(value)) {
					case RecentNotesNames:
						recent = RecentNotesNames
					case RecentNotesContent:
						recent = RecentNotesContent
					case RecentNotesNone:
						recent = RecentNotesNone
					}
				}
			}
		}
	}
	if !recentExplicit && notes {
		recent = RecentNotesContent
	}
	return HistoryNotesConfig{History: history, Notes: notes, RecentNotes: recent}
}

// DisableHistoryNotes overrides inherited tools and automatic preloading for
// isolated sessions, Guardian reviewers, and temporary TUI requests (#70013).
func (c *Config) DisableHistoryNotes() {
	if c == nil {
		return
	}
	if c.Values == nil {
		c.Values = map[string]any{}
	}
	tools, _ := c.Values["tools"].(map[string]any)
	if tools == nil {
		tools = map[string]any{}
		c.Values["tools"] = tools
	}
	tools["history"] = false
	noteTable, _ := tools["notes"].(map[string]any)
	noteTable = cloneConfigMap(noteTable)
	noteTable["enabled"] = false
	noteTable["recent"] = string(RecentNotesNone)
	tools["notes"] = noteTable
}

func cloneConfigMap(values map[string]any) map[string]any {
	if values == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}
