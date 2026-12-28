package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"codex_go/apps"
	"codex_go/execpolicy"
	featureflags "codex_go/features"
	"codex_go/network"
	"codex_go/plugin"
	"codex_go/sandbox"
)

var ErrInvalidConfigRequest = errors.New("invalid config request")

const appServerManagedConfigPathEnv = "CODEX_APP_SERVER_MANAGED_CONFIG_PATH"

// AppServerManagedConfigPath returns the managed-configuration override the
// embedded app server applies (CODEX_APP_SERVER_MANAGED_CONFIG_PATH), or an
// empty string when no override is set. Client-side readers of the
// configuration layers reuse it so preferences they resolve locally see the
// same managed layer as the session they launch (Rust #64641 builds the TUI's
// client preferences from the final `ConfigLayerStack`, not from a bootstrap
// parse that never saw the managed layer).
func AppServerManagedConfigPath() string {
	override, ok := os.LookupEnv(appServerManagedConfigPathEnv)
	if !ok {
		return ""
	}
	return strings.TrimSpace(override)
}

type ConfigWriteErrorCode string

const (
	ConfigWriteLayerReadonly       ConfigWriteErrorCode = "configLayerReadonly"
	ConfigWriteRequirementReadonly ConfigWriteErrorCode = "configRequirementReadonly"
	ConfigWriteVersionConflict     ConfigWriteErrorCode = "configVersionConflict"
	ConfigWriteValidation          ConfigWriteErrorCode = "configValidationError"
	ConfigWritePathNotFound        ConfigWriteErrorCode = "configPathNotFound"
	ConfigWriteSchemaUnknown       ConfigWriteErrorCode = "configSchemaUnknownKey"
	ConfigWriteUserLayerAbsent     ConfigWriteErrorCode = "userLayerNotFound"
)

type ConfigWriteError struct {
	Code ConfigWriteErrorCode
	Err  error
}

func (e *ConfigWriteError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *ConfigWriteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is keeps write validation errors in the invalid-request family even when the
// payload carries Rust's unprefixed ConfigManagerError message.
func (e *ConfigWriteError) Is(target error) bool {
	return e != nil && target == ErrInvalidConfigRequest
}

func (e *ConfigWriteError) JSONRPCErrorData() map[string]any {
	if e == nil || e.Code == "" {
		return nil
	}
	return map[string]any{"config_write_error_code": string(e.Code)}
}

func configWriteErrorf(code ConfigWriteErrorCode, format string, args ...any) error {
	return &ConfigWriteError{
		Code: code,
		Err:  fmt.Errorf("%w: %s", ErrInvalidConfigRequest, fmt.Sprintf(format, args...)),
	}
}

type LayerSourceType string

const (
	LayerSourceMDM                         LayerSourceType = "mdm"
	LayerSourcePackagedDefaults            LayerSourceType = "packagedDefaults"
	LayerSourceSystem                      LayerSourceType = "system"
	LayerSourceEnterpriseManaged           LayerSourceType = "enterpriseManaged"
	LayerSourceUser                        LayerSourceType = "user"
	LayerSourceProject                     LayerSourceType = "project"
	LayerSourceSessionFlags                LayerSourceType = "sessionFlags"
	LayerSourceLegacyManagedConfigFromFile LayerSourceType = "legacyManagedConfigTomlFromFile"
	LayerSourceLegacyManagedConfigFromMDM  LayerSourceType = "legacyManagedConfigTomlFromMdm"
)

type LayerSource struct {
	Type                LayerSourceType `json:"type"`
	Domain              string          `json:"domain,omitempty"`
	Key                 string          `json:"key,omitempty"`
	File                string          `json:"file,omitempty"`
	ID                  string          `json:"id,omitempty"`
	Name                string          `json:"name,omitempty"`
	Profile             *string         `json:"profile,omitempty"`
	DotCodexFolder      string          `json:"dotCodexFolder,omitempty"`
	HooksDotCodexFolder string          `json:"-"`
}

func (s LayerSource) MarshalJSON() ([]byte, error) {
	switch s.Type {
	case LayerSourcePackagedDefaults:
		return json.Marshal(struct {
			Type LayerSourceType `json:"type"`
			File string          `json:"file"`
		}{Type: s.Type, File: s.File})
	case LayerSourceMDM:
		return json.Marshal(struct {
			Type   LayerSourceType `json:"type"`
			Domain string          `json:"domain"`
			Key    string          `json:"key"`
		}{Type: s.Type, Domain: s.Domain, Key: s.Key})
	case LayerSourceSystem:
		return json.Marshal(struct {
			Type LayerSourceType `json:"type"`
			File string          `json:"file"`
		}{Type: s.Type, File: s.File})
	case LayerSourceEnterpriseManaged:
		return json.Marshal(struct {
			Type LayerSourceType `json:"type"`
			ID   string          `json:"id"`
			Name string          `json:"name"`
		}{Type: s.Type, ID: s.ID, Name: s.Name})
	case LayerSourceUser:
		return json.Marshal(struct {
			Type    LayerSourceType `json:"type"`
			File    string          `json:"file"`
			Profile *string         `json:"profile"`
		}{Type: s.Type, File: s.File, Profile: cloneStringPtr(s.Profile)})
	case LayerSourceProject:
		return json.Marshal(struct {
			Type           LayerSourceType `json:"type"`
			DotCodexFolder string          `json:"dotCodexFolder"`
		}{Type: s.Type, DotCodexFolder: s.DotCodexFolder})
	case LayerSourceSessionFlags, LayerSourceLegacyManagedConfigFromMDM:
		return json.Marshal(struct {
			Type LayerSourceType `json:"type"`
		}{Type: s.Type})
	case LayerSourceLegacyManagedConfigFromFile:
		return json.Marshal(struct {
			Type LayerSourceType `json:"type"`
			File string          `json:"file"`
		}{Type: s.Type, File: s.File})
	default:
		type layerSourceAlias LayerSource
		return json.Marshal(layerSourceAlias(s))
	}
}

func (s *LayerSource) Precedence() int16 {
	if s == nil {
		return -1
	}
	switch s.Type {
	case LayerSourcePackagedDefaults:
		return -10
	case LayerSourceMDM:
		return 0
	case LayerSourceSystem:
		return 10
	case LayerSourceEnterpriseManaged:
		return 15
	case LayerSourceUser:
		if s.Profile != nil {
			return 21
		}
		return 20
	case LayerSourceProject:
		return 25
	case LayerSourceSessionFlags:
		return 30
	case LayerSourceLegacyManagedConfigFromFile:
		return 40
	case LayerSourceLegacyManagedConfigFromMDM:
		return 50
	default:
		return 100
	}
}

type LayerMetadata struct {
	Name    LayerSource `json:"name"`
	Version string      `json:"version"`
}

type Layer struct {
	Name           LayerSource `json:"name"`
	Version        string      `json:"version"`
	Config         any         `json:"config"`
	DisabledReason *string     `json:"disabledReason,omitempty"`
}

// HasLaunchSetting mirrors Rust codex-rs/tui/src/app/new_session.rs
// has_launch_setting (#44693): a key counts as an explicit launch choice when it
// is supplied by a generic `-c key=value` override, or when the
// highest-precedence layer that supplies it is the user layer with an
// explicitly selected profile. Settings shadowed by a higher-precedence layer
// (for example project configuration) do not count, so managed new-thread
// defaults may still apply.
//
// layers must be ordered from lowest to highest precedence (the order returned
// by ConfigService.Read with IncludeLayers).
func HasLaunchSetting(layers []Layer, cliKVOverrides []string, key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	for _, override := range cliKVOverrides {
		if strings.TrimSpace(override) == key {
			return true
		}
	}
	for index := len(layers) - 1; index >= 0; index-- {
		values, ok := layers[index].Config.(map[string]any)
		if !ok {
			continue
		}
		if _, present := values[key]; !present {
			continue
		}
		return layers[index].Name.Type == LayerSourceUser && layers[index].Name.Profile != nil
	}
	return false
}

type ConfigReadParams struct {
	IncludeLayers bool    `json:"includeLayers,omitempty"`
	CWD           *string `json:"cwd,omitempty"`
}

type ConfigReadResponse struct {
	Config  map[string]any           `json:"config"`
	Origins map[string]LayerMetadata `json:"origins"`
	Layers  []Layer                  `json:"layers,omitempty"`
	// featureLayers carries the in-memory precedence sources for runtime
	// views built with NewConfigFromRead. It is not part of the RPC contract.
	featureLayers []Layer
}

func (r *ConfigReadResponse) MarshalJSON() ([]byte, error) {
	configValues := configValuesForJSON(r.Config)
	origins := make(map[string]LayerMetadata, len(r.Origins))
	for key, value := range r.Origins {
		origins[key] = value
	}
	payload := map[string]any{
		"config":  configValues,
		"origins": origins,
	}
	if r.Layers != nil {
		payload["layers"] = cloneLayers(r.Layers)
	}
	return json.Marshal(payload)
}

var configRequiredNullableKeys = []string{
	"model",
	"review_model",
	"model_context_window",
	"model_auto_compact_token_limit",
	"model_auto_compact_token_limit_scope",
	"model_catalog_json",
	"model_post_turn_compact_threshold_percent",
	"model_provider",
	"approval_policy",
	"approvals_reviewer",
	"sandbox_mode",
	"sandbox_workspace_write",
	"allow_symlinked_codex_home",
	"forced_chatgpt_workspace_id",
	"forced_login_method",
	"web_search",
	"tools",
	"instructions",
	"developer_instructions",
	"compact_prompt",
	"model_reasoning_effort",
	"model_reasoning_summary",
	"model_verbosity",
	"service_tier",
	"analytics",
	"apps",
	"browser_use",
	"computer_use",
	"desktop",
}

func configValuesForJSON(values map[string]any) map[string]any {
	out := cloneMap(values)
	for _, key := range configRequiredNullableKeys {
		if _, ok := out[key]; !ok {
			out[key] = nil
		}
	}
	normalizeSandboxWorkspaceWriteConfig(out)
	normalizeToolsConfig(out)
	normalizeAnalyticsConfig(out)
	normalizeAppsConfig(out)
	return out
}

func normalizeSandboxWorkspaceWriteConfig(values map[string]any) {
	object, ok := values["sandbox_workspace_write"].(map[string]any)
	if !ok {
		return
	}
	normalized := cloneMap(object)
	setDefaultJSONField(normalized, "writable_roots", []any{})
	setDefaultJSONField(normalized, "network_access", false)
	setDefaultJSONField(normalized, "exclude_tmpdir_env_var", false)
	setDefaultJSONField(normalized, "exclude_slash_tmp", false)
	values["sandbox_workspace_write"] = normalized
}

func normalizeToolsConfig(values map[string]any) {
	object, ok := values["tools"].(map[string]any)
	if !ok {
		return
	}
	normalized := cloneMap(object)
	if webSearch, ok := normalized["web_search"].(map[string]any); ok {
		webSearch = cloneMap(webSearch)
		setDefaultJSONField(webSearch, "context_size", nil)
		setDefaultJSONField(webSearch, "allowed_domains", nil)
		setDefaultJSONField(webSearch, "location", nil)
		if location, ok := webSearch["location"].(map[string]any); ok {
			location = cloneMap(location)
			setDefaultJSONField(location, "country", nil)
			setDefaultJSONField(location, "region", nil)
			setDefaultJSONField(location, "city", nil)
			setDefaultJSONField(location, "timezone", nil)
			webSearch["location"] = location
		}
		normalized["web_search"] = webSearch
	} else {
		normalized["web_search"] = nil
	}
	values["tools"] = normalized
}

func normalizeAnalyticsConfig(values map[string]any) {
	object, ok := values["analytics"].(map[string]any)
	if !ok {
		return
	}
	normalized := cloneMap(object)
	setDefaultJSONField(normalized, "enabled", nil)
	values["analytics"] = normalized
}

func normalizeAppsConfig(values map[string]any) {
	object, ok := values["apps"].(map[string]any)
	if !ok {
		return
	}
	normalized := cloneMap(object)
	if defaults, ok := normalized["_default"].(map[string]any); ok {
		defaults = cloneMap(defaults)
		setDefaultJSONField(defaults, "enabled", true)
		setDefaultJSONField(defaults, "approvals_reviewer", nil)
		setDefaultJSONField(defaults, "destructive_enabled", true)
		setDefaultJSONField(defaults, "open_world_enabled", true)
		setDefaultJSONField(defaults, "default_tools_approval_mode", nil)
		normalized["_default"] = defaults
	} else {
		setDefaultJSONField(normalized, "_default", nil)
	}
	for key, value := range normalized {
		if key == "_default" {
			continue
		}
		app, ok := value.(map[string]any)
		if !ok {
			continue
		}
		app = cloneMap(app)
		setDefaultJSONField(app, "enabled", true)
		setDefaultJSONField(app, "approvals_reviewer", nil)
		setDefaultJSONField(app, "destructive_enabled", nil)
		setDefaultJSONField(app, "open_world_enabled", nil)
		setDefaultJSONField(app, "default_tools_approval_mode", nil)
		setDefaultJSONField(app, "default_tools_enabled", nil)
		// Rust #46035: the protocol AppConfig serializes omit_tools_from as null
		// when unset.
		setDefaultJSONField(app, "omit_tools_from", nil)
		if tools, ok := app["tools"].(map[string]any); ok {
			tools = cloneMap(tools)
			for toolName, toolValue := range tools {
				tool, ok := toolValue.(map[string]any)
				if !ok {
					continue
				}
				tool = cloneMap(tool)
				setDefaultJSONField(tool, "enabled", nil)
				setDefaultJSONField(tool, "approval_mode", nil)
				// Rust #62360: AppToolConfig carries a per-tool approvals_reviewer
				// that serializes as null when unset.
				setDefaultJSONField(tool, "approvals_reviewer", nil)
				tools[toolName] = tool
			}
			app["tools"] = tools
		} else {
			setDefaultJSONField(app, "tools", nil)
		}
		// Rust #42047: the protocol AppConfig serializes links as null when
		// absent, and an explicitly empty `[apps.<id>.links]` table as {}.
		// Each AppLinkConfig also serializes both optional fields as null.
		if links, ok := app["links"].(map[string]any); ok {
			links = cloneMap(links)
			for linkID, linkValue := range links {
				link, ok := linkValue.(map[string]any)
				if !ok {
					continue
				}
				link = cloneMap(link)
				setDefaultJSONField(link, "approvals_reviewer", nil)
				setDefaultJSONField(link, "default_tools_approval_mode", nil)
				links[linkID] = link
			}
			app["links"] = links
		} else {
			setDefaultJSONField(app, "links", nil)
		}
		normalized[key] = app
	}
	values["apps"] = normalized
}

func setDefaultJSONField(values map[string]any, key string, value any) {
	if _, ok := values[key]; ok {
		return
	}
	values[key] = cloneDefaultJSONValue(value)
}

func cloneDefaultJSONValue(value any) any {
	switch typed := value.(type) {
	case []any:
		return append([]any(nil), typed...)
	case map[string]any:
		return cloneMap(typed)
	default:
		return typed
	}
}

type MergeStrategy string

const (
	MergeReplace MergeStrategy = "replace"
	MergeUpsert  MergeStrategy = "upsert"
)

type WriteStatus string

const (
	WriteOK           WriteStatus = "ok"
	WriteOKOverridden WriteStatus = "okOverridden"
)

type ConfigValueWriteParams struct {
	KeyPath         string        `json:"keyPath"`
	Value           any           `json:"value"`
	MergeStrategy   MergeStrategy `json:"mergeStrategy"`
	FilePath        *string       `json:"filePath,omitempty"`
	ExpectedVersion *string       `json:"expectedVersion,omitempty"`
}

func (p *ConfigValueWriteParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidConfigRequest)
	}
	if strings.TrimSpace(p.KeyPath) == "" {
		return fmt.Errorf("%w: keyPath is required", ErrInvalidConfigRequest)
	}
	switch p.MergeStrategy {
	case "", MergeReplace, MergeUpsert:
		return nil
	default:
		return fmt.Errorf("%w: unsupported mergeStrategy %q", ErrInvalidConfigRequest, p.MergeStrategy)
	}
}

type ConfigEdit struct {
	KeyPath       string        `json:"keyPath"`
	Value         any           `json:"value"`
	MergeStrategy MergeStrategy `json:"mergeStrategy"`
}

func (e *ConfigEdit) Validate() error {
	if e == nil || strings.TrimSpace(e.KeyPath) == "" {
		return fmt.Errorf("%w: keyPath is required", ErrInvalidConfigRequest)
	}
	switch e.MergeStrategy {
	case "", MergeReplace, MergeUpsert:
		return nil
	default:
		return fmt.Errorf("%w: unsupported mergeStrategy %q", ErrInvalidConfigRequest, e.MergeStrategy)
	}
}

type ConfigBatchWriteParams struct {
	Edits            []ConfigEdit `json:"edits"`
	FilePath         *string      `json:"filePath,omitempty"`
	ExpectedVersion  *string      `json:"expectedVersion,omitempty"`
	ReloadUserConfig bool         `json:"reloadUserConfig,omitempty"`
}

func (p *ConfigBatchWriteParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidConfigRequest)
	}
	for i := range p.Edits {
		if err := p.Edits[i].Validate(); err != nil {
			return err
		}
	}
	return nil
}

type OverriddenMetadata struct {
	Message         string        `json:"message"`
	OverridingLayer LayerMetadata `json:"overridingLayer"`
	EffectiveValue  any           `json:"effectiveValue"`
}

type SkillConfigWriteParams struct {
	Name    string `json:"name,omitempty"`
	Path    string `json:"path,omitempty"`
	Enabled bool   `json:"enabled"`
}

func (p *SkillConfigWriteParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidConfigRequest)
	}
	hasName := strings.TrimSpace(p.Name) != ""
	hasPath := strings.TrimSpace(p.Path) != ""
	if hasName == hasPath {
		return fmt.Errorf("%w: skills/config/write requires exactly one of path or name", ErrInvalidConfigRequest)
	}
	return nil
}

type ConfigWriteResponse struct {
	Status             WriteStatus         `json:"status"`
	Version            string              `json:"version"`
	FilePath           string              `json:"filePath"`
	OverriddenMetadata *OverriddenMetadata `json:"overriddenMetadata"`
}

type ConfigRequirementsReadResponse struct {
	// SupportsIndependentSpeedModes reports whether Fast and Ultra Fast
	// requirements are enforced independently. Older servers omit this field and
	// clients then use Fast mode as a shared speed gate (Rust #51253).
	SupportsIndependentSpeedModes *bool               `json:"supportsIndependentSpeedModes"`
	Requirements                  *ConfigRequirements `json:"requirements"`
}

// AuthCredentialsStoreMode mirrors Rust codex_config::types::AuthCredentialsStoreMode
// used by the managed cli_auth_credentials_store requirement (#39043).
type AuthCredentialsStoreMode string

const (
	AuthCredentialsStoreFile      AuthCredentialsStoreMode = "file"
	AuthCredentialsStoreKeyring   AuthCredentialsStoreMode = "keyring"
	AuthCredentialsStoreAuto      AuthCredentialsStoreMode = "auto"
	AuthCredentialsStoreEphemeral AuthCredentialsStoreMode = "ephemeral"
)

var supportedExperimentalFeatureEnablement = []string{
	"auth_elicitation",
	"memories",
	"mentions_v2",
	"remote_control",
	"remote_plugin",
	"tool_suggest",
	"truncate_mcp_arguments",
}

type ConfigRequirements struct {
	AllowedApprovalPolicies              []sandbox.AskForApproval       `json:"allowedApprovalPolicies,omitempty"`
	AllowedApprovalsReviewers            []ApprovalsReviewer            `json:"allowedApprovalsReviewers,omitempty"`
	AllowedSandboxModes                  []sandbox.SandboxMode          `json:"allowedSandboxModes,omitempty"`
	AllowedWindowsSandboxImplementations []WindowsSandboxImplementation `json:"allowedWindowsSandboxImplementations,omitempty"`
	// AllowMXC is the managed `windows.allow_mxc` requirement (Rust #49642,
	// WindowsRequirementsToml.allow_mxc). When it is false an explicit
	// `windows.sandbox = "mxc"` is rejected at load and automatic MXC selection
	// is disabled. It is internal, like Permissions/GuardianPolicyConfig, and
	// stays off the app-server wire schema.
	AllowMXC *bool `json:"-"`
	// RequireMXC is the managed `windows.require_mxc` requirement (Rust
	// #52193). When true, Windows hosts must select the MXC backend.
	RequireMXC                *bool           `json:"-"`
	AllowedPermissionProfiles map[string]bool `json:"allowedPermissionProfiles,omitempty"`
	DefaultPermissions        *string         `json:"defaultPermissions,omitempty"`
	// Permissions carries the managed [permissions] profile catalog from
	// requirements (Rust ConfigRequirementsToml.permissions, #39752). It is
	// internal and not part of the app-server wire ConfigRequirements schema.
	Permissions                map[string]any  `json:"-"`
	AllowedWebSearchModes      []WebSearchMode `json:"allowedWebSearchModes,omitempty"`
	AllowManagedHooksOnly      *bool           `json:"allowManagedHooksOnly,omitempty"`
	AllowBrowserAndComputerUse *bool           `json:"allowBrowserAndComputerUse,omitempty"`
	AllowAppshots              *bool           `json:"allowAppshots,omitempty"`
	AllowRemoteControl         *bool           `json:"allowRemoteControl,omitempty"`
	// AllowLocal is the managed `allow_local` requirement (Rust #65609
	// ConfigRequirementsToml.allow_local): when false, Core refuses to
	// initialize a session on this device even with a remote executor. An
	// omitted requirement leaves local sessions available.
	AllowLocal          *bool                     `json:"-"`
	ComputerUse         *ComputerUseRequirements  `json:"computerUse,omitempty"`
	BrowserUse          *BrowserUseRequirements   `json:"browserUse,omitempty"`
	InAppBrowser        *InAppBrowserRequirements `json:"inAppBrowser,omitempty"`
	AutoReview          *AutoReviewRequirements   `json:"autoReview,omitempty"`
	FeatureRequirements map[string]bool           `json:"featureRequirements,omitempty"`
	// RuntimeAuthMode pins `features.runtime_agent_instances.mode` (Rust
	// FeatureRequirementsToml.runtime_auth_mode, #60014). It is internal and
	// stays off the app-server wire schema.
	RuntimeAuthMode  *RuntimeAuthModeRequirement `json:"-"`
	Hooks            *ManagedHooksRequirements   `json:"hooks,omitempty"`
	EnforceResidency *ResidencyRequirement       `json:"enforceResidency,omitempty"`
	Application      *ApplicationRequirements    `json:"application,omitempty"`
	Network          *NetworkRequirements        `json:"network,omitempty"`
	// networkRequirementLayerValues keeps the raw network declarations this
	// requirements document supplied so a later managed layer can compose domain
	// rules with it (Rust #62882). It is internal and stays off the wire schema.
	networkRequirementLayerValues map[string]any            `json:"-"`
	Models                        *ModelsRequirements       `json:"models,omitempty"`
	AllowedLoginMethods           []ForcedLoginMethod       `json:"allowedLoginMethods,omitempty"`
	AllowedChatGPTWorkspaces      []string                  `json:"allowedChatGPTWorkspaces,omitempty"`
	CliAuthCredentialsStore       *AuthCredentialsStoreMode `json:"cliAuthCredentialsStore,omitempty"`
	ChatgptBaseURL                *string                   `json:"chatgptBaseUrl,omitempty"`
	// ConfigServer is the local managed requirement selecting a customer-hosted
	// configuration server (Rust ConfigRequirementsToml.config_server). Only
	// local managed requirements may configure it, so it stays off the
	// app-server wire schema and is dropped from cloud-managed layers.
	ConfigServer                    *ConfigServer `json:"-"`
	AdditionalDeveloperInstructions *string       `json:"additionalDeveloperInstructions,omitempty"`
	// GuardianPolicyConfig is the managed `guardian_policy_config` requirement
	// (Rust ConfigRequirementsToml.guardian_policy_config): it replaces the
	// `# Policy Configuration` section of the Guardian reviewer prompt. Like
	// Permissions it is internal and not part of the app-server wire schema.
	GuardianPolicyConfig *string `json:"-"`
	// Rules is the managed `[rules]` exec-policy requirement (Rust #58045
	// ConfigRequirementsToml.rules). It is internal, like Permissions, and stays
	// off the app-server wire schema; the checkpoint decision `prompt-user` is
	// only accepted here.
	Rules *execpolicy.RequirementsPolicy `json:"-"`
	// GuardianExtraPolicy is the managed `guardian_extra_policy` requirement
	// (Rust ConfigRequirementsToml.guardian_extra_policy, #47125): it fills the
	// Guardian template's `{{ extra_policy }}` slot and replaces the
	// `[auto_review] extra_policy` config value. Internal, like
	// GuardianPolicyConfig.
	GuardianExtraPolicy *string `json:"-"`
	// ModelProvider is the exact provider selection required by managed
	// policy (Rust #44650).
	ModelProvider *string `json:"modelProvider,omitempty"`
	// AllowedModelProviders is the managed inference route allowlist. Nil means
	// unrestricted compatibility; an explicit empty list permits no inference.
	AllowedModelProviders           []string `json:"allowedModelProviders,omitempty"`
	gatewayEnrollment               bool     `json:"-"`
	gatewayExplicitAllowedProviders bool     `json:"-"`
	gatewayImplicitProviderPin      bool     `json:"-"`
	// ModelProviders are complete required provider definitions, using
	// config.toml field names and values.
	ModelProviders map[string]any `json:"modelProviders,omitempty"`
	// SQLiteHome, LogDir, and ModelCatalogJSON are exact managed path
	// requirements (Rust ConfigRequirementsToml sqlite_home/log_dir/
	// model_catalog_json). They override the configured values.
	SQLiteHome *string `json:"sqliteHome,omitempty"`
	// UnsafeEnforceSQLiteJournalMode is the managed
	// `unsafe_enforce_sqlite_journal_mode` requirement (Rust #57225): existing
	// WAL databases on NFS are migrated to DELETE before writable pools open.
	UnsafeEnforceSQLiteJournalMode *bool   `json:"unsafeEnforceSqliteJournalMode,omitempty"`
	LogDir                         *string `json:"logDir,omitempty"`
	ModelCatalogJSON               *string `json:"modelCatalogJson,omitempty"`
	CheckForUpdateOnStartup        *bool   `json:"checkForUpdateOnStartup,omitempty"`
	AllowLoginShell                *bool   `json:"allowLoginShell,omitempty"`
	// Feedback is the managed feedback-collection requirement (Rust
	// ConfigRequirementsToml.feedback).
	Feedback *FeedbackRequirements `json:"feedback,omitempty"`
	// Otel carries managed OpenTelemetry requirements (Rust #57638/#57649/#57658).
	Otel       *OtelRequirements               `json:"otel,omitempty"`
	MCPServers map[string]MCPServerRequirement `json:"-"`
	Plugins    map[string]PluginRequirements   `json:"-"`
	// Marketplaces carries the managed marketplace source allowlist (Rust
	// ConfigRequirementsToml.marketplaces, #41953). It is internal policy and
	// stays off the app-server wire schema.
	Marketplaces *plugin.MarketplaceRequirements `json:"-"`
	// Apps carries the managed app requirements (Rust
	// ConfigRequirementsToml.apps): app disablement and per-tool approval
	// modes enforced by Cloud/MDM layers. Internal, like MCPServers/Plugins.
	Apps apps.AppsRequirements `json:"-"`
}

// LocalAllowed reports whether managed requirements allow Codex sessions to
// start on this device; an omitted requirement leaves it available (Rust
// ConfigRequirements::local_allowed).
func (r *ConfigRequirements) LocalAllowed() bool {
	return r == nil || r.AllowLocal == nil || *r.AllowLocal
}

// UnmarshalJSON decodes the app-server wire requirements. AllowLocal keeps its
// managed-requirement pointer (Rust #65353 relies on an omitted allowLocal
// leaving local sessions available), so the projected boolean is read
// separately from the struct tags that hide the internal policy fields.
func (r *ConfigRequirements) UnmarshalJSON(data []byte) error {
	if r == nil {
		return nil
	}
	type wireRequirements ConfigRequirements
	var decoded wireRequirements
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var projected struct {
		AllowLocal *bool `json:"allowLocal"`
	}
	if err := json.Unmarshal(data, &projected); err != nil {
		return err
	}
	*r = ConfigRequirements(decoded)
	r.AllowLocal = projected.AllowLocal
	return nil
}

func (r *ConfigRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		AllowedApprovalPolicies              []sandbox.AskForApproval       `json:"allowedApprovalPolicies"`
		AllowedApprovalsReviewers            []ApprovalsReviewer            `json:"allowedApprovalsReviewers"`
		AllowedSandboxModes                  []sandbox.SandboxMode          `json:"allowedSandboxModes"`
		AllowedWindowsSandboxImplementations []WindowsSandboxImplementation `json:"allowedWindowsSandboxImplementations"`
		AllowedPermissionProfiles            map[string]bool                `json:"allowedPermissionProfiles"`
		DefaultPermissions                   *string                        `json:"defaultPermissions"`
		AllowedWebSearchModes                []WebSearchMode                `json:"allowedWebSearchModes"`
		AllowManagedHooksOnly                *bool                          `json:"allowManagedHooksOnly"`
		AllowBrowserAndComputerUse           *bool                          `json:"allowBrowserAndComputerUse"`
		AllowAppshots                        *bool                          `json:"allowAppshots"`
		AllowRemoteControl                   *bool                          `json:"allowRemoteControl"`
		AllowLocal                           bool                           `json:"allowLocal"`
		ComputerUse                          *ComputerUseRequirements       `json:"computerUse"`
		BrowserUse                           *BrowserUseRequirements        `json:"browserUse"`
		InAppBrowser                         *InAppBrowserRequirements      `json:"inAppBrowser"`
		AutoReview                           *AutoReviewRequirements        `json:"autoReview"`
		FeatureRequirements                  map[string]bool                `json:"featureRequirements"`
		Hooks                                *ManagedHooksRequirements      `json:"hooks"`
		EnforceResidency                     *ResidencyRequirement          `json:"enforceResidency"`
		Application                          *ApplicationRequirements       `json:"application"`
		Network                              *NetworkRequirements           `json:"network"`
		Models                               *ModelsRequirements            `json:"models"`
		AllowedLoginMethods                  []ForcedLoginMethod            `json:"allowedLoginMethods"`
		AllowedChatGPTWorkspaces             []string                       `json:"allowedChatGPTWorkspaces"`
		CliAuthCredentialsStore              *AuthCredentialsStoreMode      `json:"cliAuthCredentialsStore"`
		ChatgptBaseURL                       *string                        `json:"chatgptBaseUrl"`
		AdditionalDeveloperInstructions      *string                        `json:"additionalDeveloperInstructions"`
		ModelProvider                        *string                        `json:"modelProvider"`
		AllowedModelProviders                []string                       `json:"allowedModelProviders"`
		ModelProviders                       map[string]any                 `json:"modelProviders"`
		SQLiteHome                           *string                        `json:"sqliteHome"`
		UnsafeEnforceSQLiteJournalMode       *bool                          `json:"unsafeEnforceSqliteJournalMode"`
		LogDir                               *string                        `json:"logDir"`
		ModelCatalogJSON                     *string                        `json:"modelCatalogJson"`
		CheckForUpdateOnStartup              *bool                          `json:"checkForUpdateOnStartup"`
		AllowLoginShell                      *bool                          `json:"allowLoginShell"`
		Feedback                             *FeedbackRequirements          `json:"feedback"`
		Otel                                 *wireOtelRequirements          `json:"otel"`
	}{
		AllowedApprovalPolicies:              permissionPoliciesOrNil(r.AllowedApprovalPolicies),
		AllowedApprovalsReviewers:            approvalsReviewersOrNil(r.AllowedApprovalsReviewers),
		AllowedSandboxModes:                  sandboxModesOrNil(r.AllowedSandboxModes),
		AllowedWindowsSandboxImplementations: windowsSandboxImplementationsOrNil(r.AllowedWindowsSandboxImplementations),
		AllowedPermissionProfiles:            cloneBoolMap(r.AllowedPermissionProfiles),
		DefaultPermissions:                   cloneStringPtr(r.DefaultPermissions),
		AllowedWebSearchModes:                webSearchModesOrNil(r.AllowedWebSearchModes),
		AllowManagedHooksOnly:                cloneBoolPtr(r.AllowManagedHooksOnly),
		AllowBrowserAndComputerUse:           cloneBoolPtr(r.AllowBrowserAndComputerUse),
		AllowAppshots:                        cloneBoolPtr(r.AllowAppshots),
		AllowRemoteControl:                   cloneBoolPtr(r.AllowRemoteControl),
		AllowLocal:                           r.LocalAllowed(),
		ComputerUse:                          cloneComputerUse(r.ComputerUse),
		BrowserUse:                           cloneBrowserUse(r.BrowserUse),
		InAppBrowser:                         cloneInAppBrowser(r.InAppBrowser),
		AutoReview:                           cloneAutoReview(r.AutoReview),
		FeatureRequirements:                  cloneBoolMap(r.FeatureRequirements),
		Hooks:                                cloneManagedHooks(r.Hooks),
		EnforceResidency:                     cloneResidencyRequirementPtr(r.EnforceResidency),
		Application:                          cloneApplicationRequirements(r.Application),
		Network:                              cloneNetwork(r.Network),
		Models:                               cloneModels(r.Models),
		AllowedLoginMethods:                  forcedLoginMethodsOrNil(r.AllowedLoginMethods),
		AllowedChatGPTWorkspaces:             stringSliceOrNil(r.AllowedChatGPTWorkspaces),
		CliAuthCredentialsStore:              cloneAuthCredentialsStoreMode(r.CliAuthCredentialsStore),
		ChatgptBaseURL:                       cloneStringPtr(r.ChatgptBaseURL),
		AdditionalDeveloperInstructions:      cloneStringPtr(r.AdditionalDeveloperInstructions),
		ModelProvider:                        cloneStringPtr(r.ModelProvider),
		AllowedModelProviders:                stringSliceOrNil(r.AllowedModelProviders),
		ModelProviders:                       cloneAnyMapOrNil(r.ModelProviders),
		SQLiteHome:                           cloneStringPtr(r.SQLiteHome),
		UnsafeEnforceSQLiteJournalMode:       cloneBoolPtr(r.UnsafeEnforceSQLiteJournalMode),
		LogDir:                               cloneStringPtr(r.LogDir),
		ModelCatalogJSON:                     cloneStringPtr(r.ModelCatalogJSON),
		CheckForUpdateOnStartup:              cloneBoolPtr(r.CheckForUpdateOnStartup),
		AllowLoginShell:                      cloneBoolPtr(r.AllowLoginShell),
		Feedback:                             cloneFeedbackRequirements(r.Feedback),
		Otel:                                 otelRequirementsForWire(r.Otel),
	})
}

func cloneFeedbackRequirements(value *FeedbackRequirements) *FeedbackRequirements {
	if value == nil {
		return nil
	}
	return &FeedbackRequirements{Enabled: cloneBoolPtr(value.Enabled)}
}

// cloneAnyMapOrNil deep-clones a JSON object while preserving nil, so absent
// managed fields serialize as null rather than {}.
func cloneAnyMapOrNil(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	return cloneMap(values)
}

// AutoReviewRequiredForModel mirrors Rust's auto_review_required_for_model
// (codex-rs/config/src/config_requirements.rs, Rust 208f05b233): a model slug
// (or its exact provider-alias suffix) listed in auto_review.required_on_models
// must run with on-request approvals and the auto_review reviewer.
func (r *ConfigRequirements) AutoReviewRequiredForModel(model string) bool {
	if r == nil || r.AutoReview == nil || len(r.AutoReview.RequiredOnModels) == 0 {
		return false
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	if idx := strings.Index(model, "/"); idx > 0 {
		namespace := model[:idx]
		suffix := model[idx+1:]
		if strings.Contains(suffix, "/") || !simpleModelNamespace(namespace) {
			return false
		}
		model = suffix
	}
	for _, slug := range r.AutoReview.RequiredOnModels {
		if slug == model {
			return true
		}
	}
	return false
}

func simpleModelNamespace(namespace string) bool {
	if namespace == "" {
		return false
	}
	for _, character := range namespace {
		if !((character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '_' || character == '-') {
			return false
		}
	}
	return true
}

type BrowserUseRequirements struct {
	Extension                     *BrowserUseExtensionRequirements  `json:"extension,omitempty"`
	AllowWebmcp                   *bool                             `json:"allowWebmcp"`
	BypassNetworkSandboxPolicy    *bool                             `json:"bypassNetworkSandboxPolicy"`
	AllowHistoryAccess            *bool                             `json:"allowHistoryAccess,omitempty"`
	DisableAutoReview             *bool                             `json:"disableAutoReview,omitempty"`
	AllowGlobalPersistentApproval *bool                             `json:"allowGlobalPersistentApproval,omitempty"`
	DefaultOriginPolicy           *BrowserUseOriginPolicy           `json:"defaultOriginPolicy,omitempty"`
	Origins                       map[string]BrowserUseOriginPolicy `json:"origins,omitempty"`
}

// BrowserUseExtensionRequirements mirrors Rust's
// BrowserUseExtensionRequirements (#51194): the managed request headers the
// browser extension should send.
type BrowserUseExtensionRequirements struct {
	RequestHeaders *[]RequestHeader `json:"requestHeaders"`
}

// RequestHeader mirrors Rust's RequestHeader (#51194).
type RequestHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func (r *BrowserUseRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Extension                     *BrowserUseExtensionRequirements  `json:"extension"`
		AllowWebmcp                   *bool                             `json:"allowWebmcp"`
		BypassNetworkSandboxPolicy    *bool                             `json:"bypassNetworkSandboxPolicy"`
		AllowHistoryAccess            *bool                             `json:"allowHistoryAccess"`
		DisableAutoReview             *bool                             `json:"disableAutoReview"`
		AllowGlobalPersistentApproval *bool                             `json:"allowGlobalPersistentApproval"`
		DefaultOriginPolicy           *BrowserUseOriginPolicy           `json:"defaultOriginPolicy"`
		Origins                       map[string]BrowserUseOriginPolicy `json:"origins"`
	}{
		Extension:                     cloneBrowserUseExtensionRequirements(r.Extension),
		AllowWebmcp:                   cloneBoolPtr(r.AllowWebmcp),
		BypassNetworkSandboxPolicy:    cloneBoolPtr(r.BypassNetworkSandboxPolicy),
		AllowHistoryAccess:            cloneBoolPtr(r.AllowHistoryAccess),
		DisableAutoReview:             cloneBoolPtr(r.DisableAutoReview),
		AllowGlobalPersistentApproval: cloneBoolPtr(r.AllowGlobalPersistentApproval),
		DefaultOriginPolicy:           cloneBrowserUseOriginPolicy(r.DefaultOriginPolicy),
		Origins:                       cloneBrowserUseOriginPolicies(r.Origins),
	})
}

// BrowserUseOriginPolicy mirrors Rust's BrowserUseOriginPolicy requirements and
// config per-origin policy (#39995, #40018).
type BrowserUseOriginPolicy struct {
	Access                 *AllowDenyRequirement             `json:"access,omitempty"`
	Downloads              *AllowDenyRequirement             `json:"downloads,omitempty"`
	Uploads                *AllowDenyRequirement             `json:"uploads,omitempty"`
	FullCDPAccess          *AllowDenyRequirement             `json:"fullCdpAccess,omitempty"`
	AutoReview             *AllowDenyRequirement             `json:"autoReview,omitempty"`
	PersistentApproval     *bool                             `json:"persistentApproval,omitempty"`
	AccessApprovalLifetime *BrowserUseAccessApprovalLifetime `json:"accessApprovalLifetime,omitempty"`
}

func (p *BrowserUseOriginPolicy) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Access                 *AllowDenyRequirement             `json:"access"`
		Downloads              *AllowDenyRequirement             `json:"downloads"`
		Uploads                *AllowDenyRequirement             `json:"uploads"`
		FullCDPAccess          *AllowDenyRequirement             `json:"fullCdpAccess"`
		AutoReview             *AllowDenyRequirement             `json:"autoReview"`
		PersistentApproval     *bool                             `json:"persistentApproval"`
		AccessApprovalLifetime *BrowserUseAccessApprovalLifetime `json:"accessApprovalLifetime"`
	}{
		Access:                 cloneAllowDenyRequirementPtr(p.Access),
		Downloads:              cloneAllowDenyRequirementPtr(p.Downloads),
		Uploads:                cloneAllowDenyRequirementPtr(p.Uploads),
		FullCDPAccess:          cloneAllowDenyRequirementPtr(p.FullCDPAccess),
		AutoReview:             cloneAllowDenyRequirementPtr(p.AutoReview),
		PersistentApproval:     cloneBoolPtr(p.PersistentApproval),
		AccessApprovalLifetime: cloneBrowserUseAccessApprovalLifetimePtr(p.AccessApprovalLifetime),
	})
}

// InAppBrowserRequirements mirrors Rust's managed in-app browser settings
// policy (Rust #39720): whether external browser settings imports are allowed.
type InAppBrowserRequirements struct {
	AllowExternalBrowserSettingsImport *bool `json:"allowExternalBrowserSettingsImport,omitempty"`
}

func (r *InAppBrowserRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		AllowExternalBrowserSettingsImport *bool `json:"allowExternalBrowserSettingsImport"`
	}{
		AllowExternalBrowserSettingsImport: cloneBoolPtr(r.AllowExternalBrowserSettingsImport),
	})
}

// AutoReviewRequirements mirrors Rust's AutoReviewRequirementsToml plus the
// ignore-rule exposure from `auto_review.ignore_rules` (Rust 208f05b233 and
// 2e3a1702c2). requiredOnModels lists model slugs that must run with
// on-request approvals and the auto_review reviewer; ignoreRules lists models
// that ignore saved command-prefix approvals.
type AutoReviewRequirements struct {
	RequiredOnModels []string `json:"requiredOnModels,omitempty"`
	IgnoreRules      []string `json:"ignoreRules,omitempty"`
}

func (r *AutoReviewRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		RequiredOnModels []string `json:"requiredOnModels"`
		IgnoreRules      []string `json:"ignoreRules"`
	}{
		RequiredOnModels: stringSliceOrNil(r.RequiredOnModels),
		IgnoreRules:      stringSliceOrNil(r.IgnoreRules),
	})
}

// FeedbackRequirements mirrors Rust's FeedbackRequirements /
// FeedbackConfigToml: the managed feedback-collection switch.
type FeedbackRequirements struct {
	Enabled *bool `json:"enabled,omitempty"`
}

func (r *FeedbackRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Enabled *bool `json:"enabled"`
	}{
		Enabled: cloneBoolPtr(r.Enabled),
	})
}

type ApprovalsReviewer string

const (
	ApprovalsReviewerUser             ApprovalsReviewer = "user"
	ApprovalsReviewerAutoReview       ApprovalsReviewer = "auto_review"
	ApprovalsReviewerGuardianSubagent ApprovalsReviewer = "guardian_subagent"
)

type WindowsSandboxSetupMode string

const (
	WindowsSandboxSetupDisabled   WindowsSandboxSetupMode = "disabled"
	WindowsSandboxSetupDefault    WindowsSandboxSetupMode = "default"
	WindowsSandboxSetupElevated   WindowsSandboxSetupMode = "elevated"
	WindowsSandboxSetupUnelevated WindowsSandboxSetupMode = "unelevated"
)

// WindowsSandboxImplementation mirrors Rust's app-server
// WindowsSandboxImplementation (#45737): the Windows sandbox backends a managed
// policy may allow. It is deliberately distinct from WindowsSandboxSetupMode,
// which only describes the legacy elevated/unelevated setup choice and cannot
// represent the native (MXC) backend.
type WindowsSandboxImplementation string

const (
	WindowsSandboxImplementationElevated   WindowsSandboxImplementation = "elevated"
	WindowsSandboxImplementationUnelevated WindowsSandboxImplementation = "unelevated"
	WindowsSandboxImplementationMxc        WindowsSandboxImplementation = "mxc"
)

// ParseWindowsSandboxImplementation validates one allowed-implementation entry.
// Rust's requirements TOML enum only carries the legacy elevated/unelevated
// backends, while the app-server wire type also defines mxc, so all three are
// accepted here and anything else is rejected rather than silently stored.
func ParseWindowsSandboxImplementation(value string) (WindowsSandboxImplementation, error) {
	normalized := WindowsSandboxImplementation(strings.ToLower(strings.TrimSpace(value)))
	switch normalized {
	case WindowsSandboxImplementationElevated, WindowsSandboxImplementationUnelevated, WindowsSandboxImplementationMxc:
		return normalized, nil
	default:
		return "", fmt.Errorf("%w: invalid allowed Windows sandbox implementation %q", ErrInvalidConfigRequest, value)
	}
}

func ResolveAllowedWindowsSandboxSetupMode(requirements *ConfigRequirements, requested WindowsSandboxSetupMode) (WindowsSandboxSetupMode, error) {
	resolved := requested
	if resolved == WindowsSandboxSetupDefault {
		resolved = WindowsSandboxSetupUnelevated
	}
	switch resolved {
	case WindowsSandboxSetupElevated, WindowsSandboxSetupUnelevated:
	default:
		return "", fmt.Errorf("%w: invalid Windows sandbox setup mode: unsupported mode %q", ErrInvalidConfigRequest, requested)
	}
	if requirements == nil || len(requirements.AllowedWindowsSandboxImplementations) == 0 {
		return resolved, nil
	}
	for _, allowed := range requirements.AllowedWindowsSandboxImplementations {
		// The legacy setup RPC can only request the elevated/unelevated
		// backends; a policy that allows mxc additionally leaves those two
		// subject to the same allow-list.
		if WindowsSandboxSetupMode(allowed) == resolved {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("%w: invalid Windows sandbox setup mode: %s is not allowed", ErrInvalidConfigRequest, requested)
}

type WebSearchMode string

const (
	WebSearchDisabled WebSearchMode = "disabled"
	WebSearchEnabled  WebSearchMode = "enabled"
)

type ComputerUseRequirements struct {
	AllowLockedComputerUse  *bool                           `json:"allowLockedComputerUse,omitempty"`
	AllowPersistentApproval *bool                           `json:"allowPersistentApproval,omitempty"`
	DefaultAppAccess        *AllowDenyRequirement           `json:"defaultAppAccess,omitempty"`
	Macos                   *ComputerUseMacosRequirements   `json:"macos,omitempty"`
	Windows                 *ComputerUseWindowsRequirements `json:"windows,omitempty"`
}

func (r *ComputerUseRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		AllowLockedComputerUse  *bool                           `json:"allowLockedComputerUse"`
		AllowPersistentApproval *bool                           `json:"allowPersistentApproval"`
		DefaultAppAccess        *AllowDenyRequirement           `json:"defaultAppAccess"`
		Macos                   *ComputerUseMacosRequirements   `json:"macos"`
		Windows                 *ComputerUseWindowsRequirements `json:"windows"`
	}{
		AllowLockedComputerUse:  cloneBoolPtr(r.AllowLockedComputerUse),
		AllowPersistentApproval: cloneBoolPtr(r.AllowPersistentApproval),
		DefaultAppAccess:        cloneAllowDenyRequirementPtr(r.DefaultAppAccess),
		Macos:                   cloneComputerUseMacos(r.Macos),
		Windows:                 cloneComputerUseWindows(r.Windows),
	})
}

// ComputerUseMacosRequirements mirrors Rust's macOS bundle-id requirements
// (#39995, #40018).
type ComputerUseMacosRequirements struct {
	BundleIDs map[string]AllowDenyRequirement `json:"bundleIds,omitempty"`
}

func (r *ComputerUseMacosRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		BundleIDs map[string]AllowDenyRequirement `json:"bundleIds"`
	}{
		BundleIDs: cloneAllowDenyMap(r.BundleIDs),
	})
}

// ComputerUseWindowsRequirements mirrors Rust's Windows AUMID / executable
// requirements (#39995, #40018).
type ComputerUseWindowsRequirements struct {
	Aumids map[string]AllowDenyRequirement    `json:"aumids,omitempty"`
	Exes   []ComputerUseWindowsExeRequirement `json:"exes,omitempty"`
}

func (r *ComputerUseWindowsRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Aumids map[string]AllowDenyRequirement    `json:"aumids"`
		Exes   []ComputerUseWindowsExeRequirement `json:"exes"`
	}{
		Aumids: cloneAllowDenyMap(r.Aumids),
		Exes:   cloneComputerUseWindowsExes(r.Exes),
	})
}

type ComputerUseWindowsExeRequirement struct {
	PublisherName string               `json:"publisherName"`
	ProductName   string               `json:"productName"`
	BinaryName    *string              `json:"binaryName,omitempty"`
	Access        AllowDenyRequirement `json:"access"`
}

func (r *ComputerUseWindowsExeRequirement) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		PublisherName string               `json:"publisherName"`
		ProductName   string               `json:"productName"`
		BinaryName    *string              `json:"binaryName"`
		Access        AllowDenyRequirement `json:"access"`
	}{
		PublisherName: r.PublisherName,
		ProductName:   r.ProductName,
		BinaryName:    cloneStringPtr(r.BinaryName),
		Access:        r.Access,
	})
}

type ModelsRequirements struct {
	NewThread *NewThreadModelDefaults `json:"newThread,omitempty"`
}

func (r *ModelsRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		NewThread *NewThreadModelDefaults `json:"newThread"`
	}{
		NewThread: cloneNewThreadModelDefaults(r.NewThread),
	})
}

type NewThreadModelDefaults struct {
	Model                *string `json:"model,omitempty"`
	ModelReasoningEffort *string `json:"modelReasoningEffort,omitempty"`
	ServiceTier          *string `json:"serviceTier,omitempty"`
}

func (d *NewThreadModelDefaults) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Model                *string `json:"model"`
		ModelReasoningEffort *string `json:"modelReasoningEffort"`
		ServiceTier          *string `json:"serviceTier"`
	}{
		Model:                cloneStringPtr(d.Model),
		ModelReasoningEffort: cloneStringPtr(d.ModelReasoningEffort),
		ServiceTier:          cloneStringPtr(d.ServiceTier),
	})
}

type ResidencyRequirement string

const ResidencyUS ResidencyRequirement = "us"

type NetworkRequirements struct {
	Enabled                          *bool                        `json:"enabled,omitempty"`
	HTTPPort                         *uint16                      `json:"httpPort,omitempty"`
	SOCKSPort                        *uint16                      `json:"socksPort,omitempty"`
	TransparentTCP                   *bool                        `json:"transparentTcp,omitempty"`
	AllowUpstreamProxy               *bool                        `json:"allowUpstreamProxy,omitempty"`
	DangerouslyAllowNonLoopbackProxy *bool                        `json:"dangerouslyAllowNonLoopbackProxy,omitempty"`
	DangerouslyAllowAllUnixSockets   *bool                        `json:"dangerouslyAllowAllUnixSockets,omitempty"`
	Domains                          map[string]NetworkPermission `json:"domains,omitempty"`
	ReviewDomains                    []string                     `json:"reviewDomains,omitempty"`
	ManagedAllowedDomainsOnly        *bool                        `json:"managedAllowedDomainsOnly,omitempty"`
	AllowedDomains                   []string                     `json:"allowedDomains,omitempty"`
	DeniedDomains                    []string                     `json:"deniedDomains,omitempty"`
	UnixSockets                      map[string]NetworkPermission `json:"unixSockets,omitempty"`
	AllowUnixSockets                 []string                     `json:"allowUnixSockets,omitempty"`
	AllowLocalBinding                *bool                        `json:"allowLocalBinding,omitempty"`
	HeaderInjections                 []NetworkHeaderInjection     `json:"headerInjections,omitempty"`
}

func (r *NetworkRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Enabled                          *bool                        `json:"enabled"`
		HTTPPort                         *uint16                      `json:"httpPort"`
		SOCKSPort                        *uint16                      `json:"socksPort"`
		TransparentTCP                   *bool                        `json:"transparentTcp"`
		AllowUpstreamProxy               *bool                        `json:"allowUpstreamProxy"`
		DangerouslyAllowNonLoopbackProxy *bool                        `json:"dangerouslyAllowNonLoopbackProxy"`
		DangerouslyAllowAllUnixSockets   *bool                        `json:"dangerouslyAllowAllUnixSockets"`
		Domains                          map[string]NetworkPermission `json:"domains"`
		ReviewDomains                    []string                     `json:"reviewDomains"`
		ManagedAllowedDomainsOnly        *bool                        `json:"managedAllowedDomainsOnly"`
		AllowedDomains                   []string                     `json:"allowedDomains"`
		DeniedDomains                    []string                     `json:"deniedDomains"`
		UnixSockets                      map[string]NetworkPermission `json:"unixSockets"`
		AllowUnixSockets                 []string                     `json:"allowUnixSockets"`
		AllowLocalBinding                *bool                        `json:"allowLocalBinding"`
		HeaderInjections                 []NetworkHeaderInjection     `json:"headerInjections"`
	}{
		Enabled:                          cloneBoolPtr(r.Enabled),
		HTTPPort:                         cloneUint16Ptr(r.HTTPPort),
		SOCKSPort:                        cloneUint16Ptr(r.SOCKSPort),
		TransparentTCP:                   cloneBoolPtr(r.TransparentTCP),
		AllowUpstreamProxy:               cloneBoolPtr(r.AllowUpstreamProxy),
		DangerouslyAllowNonLoopbackProxy: cloneBoolPtr(r.DangerouslyAllowNonLoopbackProxy),
		DangerouslyAllowAllUnixSockets:   cloneBoolPtr(r.DangerouslyAllowAllUnixSockets),
		Domains:                          cloneNetworkMap(r.Domains),
		ReviewDomains:                    stringSliceOrNil(r.ReviewDomains),
		ManagedAllowedDomainsOnly:        cloneBoolPtr(r.ManagedAllowedDomainsOnly),
		AllowedDomains:                   stringSliceOrNil(r.AllowedDomains),
		DeniedDomains:                    stringSliceOrNil(r.DeniedDomains),
		UnixSockets:                      cloneNetworkMap(r.UnixSockets),
		AllowUnixSockets:                 stringSliceOrNil(r.AllowUnixSockets),
		AllowLocalBinding:                cloneBoolPtr(r.AllowLocalBinding),
		HeaderInjections:                 cloneNetworkHeaderInjections(r.HeaderInjections),
	})
}

// NetworkHeaderInjection describes a requirements-only header annotation for
// matching network requests (Rust #42173). It does not change whether
// non-matching requests are allowed.
type NetworkHeaderInjection struct {
	Host         string            `json:"host"`
	Methods      []string          `json:"methods"`
	PathPrefixes []string          `json:"pathPrefixes"`
	Headers      map[string]string `json:"headers"`
}

type NetworkPermission string

const (
	NetworkAllow NetworkPermission = "allow"
	NetworkDeny  NetworkPermission = "deny"
)

// ApplicationRequirements carries managed requirements for application traffic,
// separate from agent network permissions (Rust #42417).
type ApplicationRequirements struct {
	Network *ApplicationNetworkRequirements `json:"network"`
}

func (r *ApplicationRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Network *ApplicationNetworkRequirements `json:"network"`
	}{Network: cloneApplicationNetworkRequirements(r.Network)})
}

// ApplicationNetworkRequirements describes an exact-domain allow/deny policy
// for application traffic. When enabled, only explicitly allowed domains may
// be contacted.
type ApplicationNetworkRequirements struct {
	Enabled bool                         `json:"enabled"`
	Domains map[string]NetworkPermission `json:"domains"`
}

func (r *ApplicationNetworkRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Enabled bool                         `json:"enabled"`
		Domains map[string]NetworkPermission `json:"domains"`
	}{
		Enabled: r.Enabled,
		Domains: cloneNetworkMap(r.Domains),
	})
}

type ManagedHooksRequirements struct {
	ManagedDir        *string               `json:"managedDir,omitempty"`
	WindowsManagedDir *string               `json:"windowsManagedDir,omitempty"`
	PreModelRequest   []ConfiguredHookGroup `json:"PreModelRequest"`
	PostModelRequest  []ConfiguredHookGroup `json:"PostModelRequest"`
	PreToolUse        []ConfiguredHookGroup `json:"PreToolUse"`
	PermissionRequest []ConfiguredHookGroup `json:"PermissionRequest"`
	PostToolUse       []ConfiguredHookGroup `json:"PostToolUse"`
	PreCompact        []ConfiguredHookGroup `json:"PreCompact"`
	PostCompact       []ConfiguredHookGroup `json:"PostCompact"`
	SessionStart      []ConfiguredHookGroup `json:"SessionStart"`
	SessionEnd        []ConfiguredHookGroup `json:"SessionEnd"`
	UserPromptSubmit  []ConfiguredHookGroup `json:"UserPromptSubmit"`
	SubagentStart     []ConfiguredHookGroup `json:"SubagentStart"`
	SubagentStop      []ConfiguredHookGroup `json:"SubagentStop"`
	Stop              []ConfiguredHookGroup `json:"Stop"`
	Interrupt         []ConfiguredHookGroup `json:"Interrupt"`
}

func (r *ManagedHooksRequirements) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ManagedDir        *string               `json:"managedDir"`
		WindowsManagedDir *string               `json:"windowsManagedDir"`
		PreModelRequest   []ConfiguredHookGroup `json:"PreModelRequest"`
		PostModelRequest  []ConfiguredHookGroup `json:"PostModelRequest"`
		PreToolUse        []ConfiguredHookGroup `json:"PreToolUse"`
		PermissionRequest []ConfiguredHookGroup `json:"PermissionRequest"`
		PostToolUse       []ConfiguredHookGroup `json:"PostToolUse"`
		PreCompact        []ConfiguredHookGroup `json:"PreCompact"`
		PostCompact       []ConfiguredHookGroup `json:"PostCompact"`
		SessionStart      []ConfiguredHookGroup `json:"SessionStart"`
		SessionEnd        []ConfiguredHookGroup `json:"SessionEnd"`
		UserPromptSubmit  []ConfiguredHookGroup `json:"UserPromptSubmit"`
		SubagentStart     []ConfiguredHookGroup `json:"SubagentStart"`
		SubagentStop      []ConfiguredHookGroup `json:"SubagentStop"`
		Stop              []ConfiguredHookGroup `json:"Stop"`
		Interrupt         []ConfiguredHookGroup `json:"Interrupt"`
	}{
		ManagedDir:        cloneStringPtr(r.ManagedDir),
		WindowsManagedDir: cloneStringPtr(r.WindowsManagedDir),
		PreModelRequest:   hookGroupsForJSON(r.PreModelRequest),
		PostModelRequest:  hookGroupsForJSON(r.PostModelRequest),
		PreToolUse:        hookGroupsForJSON(r.PreToolUse),
		PermissionRequest: hookGroupsForJSON(r.PermissionRequest),
		PostToolUse:       hookGroupsForJSON(r.PostToolUse),
		PreCompact:        hookGroupsForJSON(r.PreCompact),
		PostCompact:       hookGroupsForJSON(r.PostCompact),
		SessionStart:      hookGroupsForJSON(r.SessionStart),
		SessionEnd:        hookGroupsForJSON(r.SessionEnd),
		UserPromptSubmit:  hookGroupsForJSON(r.UserPromptSubmit),
		SubagentStart:     hookGroupsForJSON(r.SubagentStart),
		SubagentStop:      hookGroupsForJSON(r.SubagentStop),
		Stop:              hookGroupsForJSON(r.Stop),
		Interrupt:         hookGroupsForJSON(r.Interrupt),
	})
}

type ConfiguredHookGroup struct {
	Matcher *string                 `json:"matcher"`
	Hooks   []ConfiguredHookHandler `json:"hooks"`
}

type ConfiguredHookHandler struct {
	Type           string         `json:"type"`
	Command        string         `json:"command,omitempty"`
	CommandWindows *string        `json:"commandWindows,omitempty"`
	Server         string         `json:"server,omitempty"`
	Tool           string         `json:"tool,omitempty"`
	Input          map[string]any `json:"input,omitempty"`
	TimeoutSec     *uint64        `json:"timeoutSec,omitempty"`
	Async          bool           `json:"async,omitempty"`
	StatusMessage  *string        `json:"statusMessage,omitempty"`
	// AdditionalContextLimit is the approximate token threshold for spilling
	// plaintext hook additionalContext to disk. MCP hooks clamp unsupported
	// values to 10,000 during discovery (Rust #63922).
	AdditionalContextLimit *uint64 `json:"additionalContextLimit,omitempty"`
	// OnFailure is the per-handler failure policy (Rust #62831), serialized as
	// a nullable `onFailure` on command and MCP tool handlers.
	OnFailure *string `json:"onFailure"`
}

func (h *ConfiguredHookHandler) MarshalJSON() ([]byte, error) {
	switch h.Type {
	case "command":
		return json.Marshal(struct {
			Type                   string  `json:"type"`
			Command                string  `json:"command"`
			CommandWindows         *string `json:"commandWindows"`
			TimeoutSec             *uint64 `json:"timeoutSec"`
			Async                  bool    `json:"async"`
			StatusMessage          *string `json:"statusMessage"`
			AdditionalContextLimit *uint64 `json:"additionalContextLimit,omitempty"`
			OnFailure              *string `json:"onFailure"`
		}{
			Type:                   h.Type,
			Command:                h.Command,
			CommandWindows:         cloneStringPtr(h.CommandWindows),
			TimeoutSec:             cloneUint64Ptr(h.TimeoutSec),
			Async:                  h.Async,
			StatusMessage:          cloneStringPtr(h.StatusMessage),
			AdditionalContextLimit: cloneUint64Ptr(h.AdditionalContextLimit),
			OnFailure:              cloneStringPtr(h.OnFailure),
		})
	case "prompt", "agent":
		return json.Marshal(struct {
			Type string `json:"type"`
		}{Type: h.Type})
	case "mcp_tool":
		return json.Marshal(struct {
			Type                   string         `json:"type"`
			Server                 string         `json:"server"`
			Tool                   string         `json:"tool"`
			Input                  map[string]any `json:"input"`
			TimeoutSec             *uint64        `json:"timeoutSec"`
			StatusMessage          *string        `json:"statusMessage"`
			AdditionalContextLimit *uint64        `json:"additionalContextLimit,omitempty"`
			OnFailure              *string        `json:"onFailure"`
		}{
			Type: h.Type, Server: h.Server, Tool: h.Tool, Input: cloneMap(h.Input),
			TimeoutSec: cloneUint64Ptr(h.TimeoutSec), StatusMessage: cloneStringPtr(h.StatusMessage),
			AdditionalContextLimit: cloneUint64Ptr(h.AdditionalContextLimit),
			OnFailure:              cloneStringPtr(h.OnFailure),
		})
	default:
		type configuredHookHandlerAlias ConfiguredHookHandler
		return json.Marshal((*configuredHookHandlerAlias)(h))
	}
}

type MigrationItemType string

const (
	MigrationAgentsMD        MigrationItemType = "AGENTS_MD"
	MigrationConfig          MigrationItemType = "CONFIG"
	MigrationSkills          MigrationItemType = "SKILLS"
	MigrationPlugins         MigrationItemType = "PLUGINS"
	MigrationMCPServerConfig MigrationItemType = "MCP_SERVER_CONFIG"
	MigrationSubagents       MigrationItemType = "SUBAGENTS"
	MigrationHooks           MigrationItemType = "HOOKS"
	MigrationCommands        MigrationItemType = "COMMANDS"
	MigrationMemory          MigrationItemType = "MEMORY"
	MigrationSessions        MigrationItemType = "SESSIONS"
)

type MemoryFileMigration struct {
	ProjectKey    string  `json:"projectKey"`
	CWD           *string `json:"cwd"`
	SourcePath    string  `json:"sourcePath"`
	SourceFile    string  `json:"sourceFile"`
	ContentSHA256 string  `json:"contentSha256"`
}

type MigrationDetails struct {
	Plugins     []PluginMigration     `json:"plugins"`
	Skills      []NamedMigration      `json:"skills"`
	Sessions    []SessionMigration    `json:"sessions"`
	MCPServers  []NamedMigration      `json:"mcpServers"`
	Hooks       []NamedMigration      `json:"hooks"`
	Subagents   []NamedMigration      `json:"subagents"`
	Commands    []NamedMigration      `json:"commands"`
	MemoryFiles []MemoryFileMigration `json:"memoryFiles"`
}

func (d *MigrationDetails) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Plugins     []PluginMigration     `json:"plugins"`
		Skills      []NamedMigration      `json:"skills"`
		Sessions    []SessionMigration    `json:"sessions"`
		MCPServers  []NamedMigration      `json:"mcpServers"`
		Hooks       []NamedMigration      `json:"hooks"`
		Subagents   []NamedMigration      `json:"subagents"`
		Commands    []NamedMigration      `json:"commands"`
		MemoryFiles []MemoryFileMigration `json:"memoryFiles"`
	}{
		Plugins:     pluginMigrationsForJSON(d.Plugins),
		Skills:      namedMigrationsForJSON(d.Skills),
		Sessions:    sessionMigrationsForJSON(d.Sessions),
		MCPServers:  namedMigrationsForJSON(d.MCPServers),
		Hooks:       namedMigrationsForJSON(d.Hooks),
		Subagents:   namedMigrationsForJSON(d.Subagents),
		Commands:    namedMigrationsForJSON(d.Commands),
		MemoryFiles: memoryFileMigrationsForJSON(d.MemoryFiles),
	})
}

type PluginMigration struct {
	MarketplaceName string   `json:"marketplaceName"`
	PluginNames     []string `json:"pluginNames"`
}

type NamedMigration struct {
	Name string `json:"name"`
}

type SessionMigration struct {
	Path  string  `json:"path"`
	CWD   string  `json:"cwd"`
	Title *string `json:"title"`
}

type ExternalAgentConfigMigrationItem struct {
	ItemType    MigrationItemType `json:"itemType"`
	Description string            `json:"description"`
	CWD         *string           `json:"cwd"`
	Details     *MigrationDetails `json:"details"`
}

type ExternalAgentConfigDetectParams struct {
	IncludeHome       bool     `json:"includeHome,omitempty"`
	CWDs              []string `json:"cwds,omitempty"`
	MaxSessionAgeDays *uint32  `json:"maxSessionAgeDays,omitempty"`
	MaxSessions       *uint32  `json:"maxSessions,omitempty"`
	Source            *string  `json:"source,omitempty"`
	MigrationSource   *string  `json:"migrationSource,omitempty"`
}

type ExternalAgentConfigDetectResponse struct {
	Items      []ExternalAgentConfigMigrationItem        `json:"items"`
	Connectors []ExternalAgentDetectedConnectorCandidate `json:"connectors"`
}

type ExternalAgentDetectedConnectorSource string

const (
	ExternalAgentConnectorRemoteMCPServersConfig ExternalAgentDetectedConnectorSource = "remoteMcpServersConfig"
	ExternalAgentConnectorSessionToolUse         ExternalAgentDetectedConnectorSource = "sessionToolUse"
)

type ExternalAgentDetectedConnectorCandidate struct {
	Name         string                               `json:"name"`
	SessionCount uint32                               `json:"sessionCount"`
	Source       ExternalAgentDetectedConnectorSource `json:"source"`
}

func (r *ExternalAgentConfigDetectResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Items      []ExternalAgentConfigMigrationItem        `json:"items"`
		Connectors []ExternalAgentDetectedConnectorCandidate `json:"connectors"`
	}{
		Items:      migrationItemsForJSON(r.Items),
		Connectors: detectedConnectorCandidatesForJSON(r.Connectors),
	})
}

func (r *ExternalAgentConfigDetectResponse) UnmarshalJSON(data []byte) error {
	var wire struct {
		Items      []ExternalAgentConfigMigrationItem        `json:"items"`
		Connectors []ExternalAgentDetectedConnectorCandidate `json:"connectors"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Items = migrationItemsForJSON(wire.Items)
	r.Connectors = detectedConnectorCandidatesForJSON(wire.Connectors)
	return nil
}

type ExternalAgentConfigImportParams struct {
	MigrationItems  []ExternalAgentConfigMigrationItem `json:"migrationItems"`
	Source          *string                            `json:"source"`
	ProviderID      *string                            `json:"providerId"`
	MigrationSource *string                            `json:"migrationSource,omitempty"`
}

type ExternalAgentConfigImportResponse struct {
	ImportID string `json:"importId"`
}

type ExternalAgentConfigImportItemTypeSuccess struct {
	ItemType MigrationItemType `json:"itemType"`
	CWD      *string           `json:"cwd"`
	Source   *string           `json:"source"`
	Target   *string           `json:"target"`
	Title    *string           `json:"title"`
}

type ExternalAgentConfigImportItemTypeFailure struct {
	ItemType     MigrationItemType `json:"itemType"`
	ErrorType    *string           `json:"errorType"`
	SubErrorType *string           `json:"subErrorType"`
	FailureStage string            `json:"failureStage"`
	Message      string            `json:"message"`
	CWD          *string           `json:"cwd"`
	Source       *string           `json:"source"`
}

type ExternalAgentConfigImportTypeResult struct {
	ItemType  MigrationItemType                          `json:"itemType"`
	Successes []ExternalAgentConfigImportItemTypeSuccess `json:"successes"`
	Failures  []ExternalAgentConfigImportItemTypeFailure `json:"failures"`
}

func (r *ExternalAgentConfigImportTypeResult) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ItemType  MigrationItemType                          `json:"itemType"`
		Successes []ExternalAgentConfigImportItemTypeSuccess `json:"successes"`
		Failures  []ExternalAgentConfigImportItemTypeFailure `json:"failures"`
	}{
		ItemType:  r.ItemType,
		Successes: importSuccessesForJSON(r.Successes),
		Failures:  importFailuresForJSON(r.Failures),
	})
}

type ExternalAgentConfigImportHistoryRecordParams struct {
	ProviderID      string                                                   `json:"providerId"`
	ItemTypeResults []ExternalAgentConfigImportHistoryRecordTypeResultParams `json:"itemTypeResults"`
}

type ExternalAgentConfigImportHistoryRecordSuccessParams struct {
	ItemType MigrationItemType `json:"itemType"`
	CWD      *string           `json:"cwd"`
	Source   *string           `json:"source"`
	Target   *string           `json:"target"`
	Title    *string           `json:"title"`
}

type ExternalAgentConfigImportHistoryRecordTypeResultParams struct {
	ItemType  MigrationItemType                                     `json:"itemType"`
	Successes []ExternalAgentConfigImportHistoryRecordSuccessParams `json:"successes"`
	Failures  []ExternalAgentConfigImportItemTypeFailure            `json:"failures"`
}

type ExternalAgentConfigImportHistoryRecordResponse struct {
	ImportID string `json:"importId"`
}

type ExternalAgentConfigImportHistory struct {
	ImportID      string                                     `json:"importId"`
	ProviderID    *string                                    `json:"providerId"`
	CompletedAtMS int64                                      `json:"completedAtMs"`
	Successes     []ExternalAgentConfigImportItemTypeSuccess `json:"successes"`
	Failures      []ExternalAgentConfigImportItemTypeFailure `json:"failures"`
}

func (h *ExternalAgentConfigImportHistory) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ImportID      string                                     `json:"importId"`
		ProviderID    *string                                    `json:"providerId"`
		CompletedAtMS int64                                      `json:"completedAtMs"`
		Successes     []ExternalAgentConfigImportItemTypeSuccess `json:"successes"`
		Failures      []ExternalAgentConfigImportItemTypeFailure `json:"failures"`
	}{
		ImportID:      h.ImportID,
		ProviderID:    cloneStringPtr(h.ProviderID),
		CompletedAtMS: h.CompletedAtMS,
		Successes:     importSuccessesForJSON(h.Successes),
		Failures:      importFailuresForJSON(h.Failures),
	})
}

type ExternalAgentConfigImportHistoriesReadResponse struct {
	Data []ExternalAgentConfigImportHistory `json:"data"`
	// Connectors lists the connectors referenced by imported sessions (Rust
	// ExternalAgentConfigImportHistoriesReadResponse::connectors); always
	// present, empty when nothing was detected.
	Connectors []ExternalAgentImportedConnectorCandidate `json:"connectors"`
}

func (r *ExternalAgentConfigImportHistoriesReadResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Data       []ExternalAgentConfigImportHistory        `json:"data"`
		Connectors []ExternalAgentImportedConnectorCandidate `json:"connectors"`
	}{
		Data:       importHistoriesForJSON(r.Data),
		Connectors: importConnectorCandidatesForJSON(r.Connectors),
	})
}

// importConnectorCandidatesForJSON keeps the required `connectors` array
// present (an empty array, never null).
func importConnectorCandidatesForJSON(in []ExternalAgentImportedConnectorCandidate) []ExternalAgentImportedConnectorCandidate {
	out := make([]ExternalAgentImportedConnectorCandidate, len(in))
	copy(out, in)
	return out
}

type ExternalAgentConfigImportProgressNotification struct {
	ImportID        string                                `json:"importId"`
	ItemTypeResults []ExternalAgentConfigImportTypeResult `json:"itemTypeResults"`
}

func (n *ExternalAgentConfigImportProgressNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ImportID        string                                `json:"importId"`
		ItemTypeResults []ExternalAgentConfigImportTypeResult `json:"itemTypeResults"`
	}{
		ImportID:        n.ImportID,
		ItemTypeResults: importTypeResultsForJSON(n.ItemTypeResults),
	})
}

type ExternalAgentConfigImportCompletedNotification struct {
	ImportID        string                                `json:"importId"`
	ItemTypeResults []ExternalAgentConfigImportTypeResult `json:"itemTypeResults"`
}

func (n *ExternalAgentConfigImportCompletedNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ImportID        string                                `json:"importId"`
		ItemTypeResults []ExternalAgentConfigImportTypeResult `json:"itemTypeResults"`
	}{
		ImportID:        n.ImportID,
		ItemTypeResults: importTypeResultsForJSON(n.ItemTypeResults),
	})
}

type ExternalAgentConfigImportOutcome struct {
	ItemResults          []ExternalAgentConfigImportTypeResult
	PendingSessionItems  []ExternalAgentConfigMigrationItem
	PendingPluginImports []ExternalAgentConfigMigrationItem
}

type TextPosition struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

type TextRange struct {
	Start TextPosition `json:"start"`
	End   TextPosition `json:"end"`
}

type ConfigWarningNotification struct {
	Summary string     `json:"summary"`
	Details *string    `json:"details"`
	Path    *string    `json:"path,omitempty"`
	Range   *TextRange `json:"range,omitempty"`
}

func (n *ConfigWarningNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Summary string     `json:"summary"`
		Details *string    `json:"details"`
		Path    *string    `json:"path,omitempty"`
		Range   *TextRange `json:"range,omitempty"`
	}{
		Summary: n.Summary,
		Details: cloneStringPtr(n.Details),
		Path:    cloneStringPtr(n.Path),
		Range:   cloneTextRangePtr(n.Range),
	})
}

func NewMigrationDetails() *MigrationDetails {
	return &MigrationDetails{
		Plugins:     []PluginMigration{},
		Skills:      []NamedMigration{},
		Sessions:    []SessionMigration{},
		MCPServers:  []NamedMigration{},
		Hooks:       []NamedMigration{},
		Subagents:   []NamedMigration{},
		Commands:    []NamedMigration{},
		MemoryFiles: []MemoryFileMigration{},
	}
}

func MigrationItemsNeedRuntimeRefresh(items []ExternalAgentConfigMigrationItem) bool {
	for i := range items {
		switch items[i].ItemType {
		case MigrationConfig, MigrationSkills, MigrationMCPServerConfig, MigrationHooks, MigrationCommands, MigrationPlugins:
			return true
		}
	}
	return false
}

func ExternalAgentMigrationItemOrder(itemType MigrationItemType) int {
	switch itemType {
	case MigrationConfig:
		return 0
	case MigrationSkills:
		return 1
	case MigrationAgentsMD:
		return 2
	case MigrationPlugins:
		return 3
	case MigrationMCPServerConfig:
		return 4
	case MigrationSubagents:
		return 5
	case MigrationHooks:
		return 6
	case MigrationCommands:
		return 7
	case MigrationMemory:
		return 8
	case MigrationSessions:
		return 9
	default:
		return 100
	}
}

func CloneMigrationDetails(details *MigrationDetails) *MigrationDetails {
	if details == nil {
		return nil
	}
	out := NewMigrationDetails()
	out.Plugins = make([]PluginMigration, len(details.Plugins))
	for i := range details.Plugins {
		out.Plugins[i] = PluginMigration{
			MarketplaceName: details.Plugins[i].MarketplaceName,
			PluginNames:     append([]string(nil), details.Plugins[i].PluginNames...),
		}
	}
	out.Skills = cloneNamedMigrations(details.Skills)
	out.Sessions = make([]SessionMigration, len(details.Sessions))
	for i := range details.Sessions {
		out.Sessions[i] = SessionMigration{
			Path:  details.Sessions[i].Path,
			CWD:   details.Sessions[i].CWD,
			Title: cloneStringPtr(details.Sessions[i].Title),
		}
	}
	out.MCPServers = cloneNamedMigrations(details.MCPServers)
	out.Hooks = cloneNamedMigrations(details.Hooks)
	out.Subagents = cloneNamedMigrations(details.Subagents)
	out.Commands = cloneNamedMigrations(details.Commands)
	out.MemoryFiles = cloneMemoryFileMigrations(details.MemoryFiles)
	return out
}

func CloneExternalAgentMigrationItem(item *ExternalAgentConfigMigrationItem) ExternalAgentConfigMigrationItem {
	if item == nil {
		return ExternalAgentConfigMigrationItem{}
	}
	return ExternalAgentConfigMigrationItem{
		ItemType:    item.ItemType,
		Description: item.Description,
		CWD:         cloneStringPtr(item.CWD),
		Details:     CloneMigrationDetails(item.Details),
	}
}

func BuildExternalAgentImportResult(importID string, results []ExternalAgentConfigImportTypeResult) *ExternalAgentConfigImportCompletedNotification {
	merged := map[MigrationItemType]*ExternalAgentConfigImportTypeResult{}
	for i := range results {
		result := results[i]
		slot := merged[result.ItemType]
		if slot == nil {
			slot = &ExternalAgentConfigImportTypeResult{ItemType: result.ItemType}
			merged[result.ItemType] = slot
		}
		slot.Successes = append(slot.Successes, cloneImportSuccesses(result.Successes)...)
		slot.Failures = append(slot.Failures, cloneImportFailures(result.Failures)...)
	}
	out := make([]ExternalAgentConfigImportTypeResult, 0, len(merged))
	for _, result := range merged {
		out = append(out, *result)
	}
	sort.SliceStable(out, func(i int, j int) bool {
		left := ExternalAgentMigrationItemOrder(out[i].ItemType)
		right := ExternalAgentMigrationItemOrder(out[j].ItemType)
		if left != right {
			return left < right
		}
		return out[i].ItemType < out[j].ItemType
	})
	return &ExternalAgentConfigImportCompletedNotification{
		ImportID:        importID,
		ItemTypeResults: out,
	}
}

func ValidatePendingSessionImports(items []ExternalAgentConfigMigrationItem) (selected []SessionMigration, result *ExternalAgentConfigImportTypeResult) {
	result = &ExternalAgentConfigImportTypeResult{ItemType: MigrationSessions}
	seen := map[string]bool{}
	for i := range items {
		if items[i].ItemType != MigrationSessions || items[i].Details == nil {
			continue
		}
		for _, session := range items[i].Details.Sessions {
			path := strings.TrimSpace(session.Path)
			if path == "" {
				result.Failures = append(result.Failures, ExternalAgentConfigImportItemTypeFailure{
					ItemType:     MigrationSessions,
					SubErrorType: stringPtrIfNotEmpty("session_not_detected"),
					FailureStage: "session_missing",
					Message:      "external agent session path is required",
					CWD:          cloneStringPtr(items[i].CWD),
				})
				continue
			}
			if seen[path] {
				continue
			}
			seen[path] = true
			selected = append(selected, SessionMigration{Path: path, CWD: session.CWD, Title: cloneStringPtr(session.Title)})
		}
	}
	if len(selected) == 0 && len(result.Failures) == 0 {
		return nil, nil
	}
	return selected, result
}

func ExternalAgentImportSuccessesForItem(item *ExternalAgentConfigMigrationItem, source *string) []ExternalAgentConfigImportItemTypeSuccess {
	if item == nil {
		return nil
	}
	makeSuccess := func(itemSource *string, target *string) ExternalAgentConfigImportItemTypeSuccess {
		if itemSource == nil {
			itemSource = source
		}
		return ExternalAgentConfigImportItemTypeSuccess{
			ItemType: item.ItemType,
			CWD:      cloneStringPtr(item.CWD),
			Source:   cloneStringPtr(itemSource),
			Target:   cloneStringPtr(target),
		}
	}
	if item.Details == nil {
		return []ExternalAgentConfigImportItemTypeSuccess{
			makeSuccess(source, stringPtrIfNotEmpty(strings.ToLower(string(item.ItemType)))),
		}
	}
	var successes []ExternalAgentConfigImportItemTypeSuccess
	switch item.ItemType {
	case MigrationPlugins:
		for _, pluginGroup := range item.Details.Plugins {
			for _, pluginName := range pluginGroup.PluginNames {
				pluginName = strings.TrimSpace(pluginName)
				if pluginName == "" {
					continue
				}
				sourceValue := strings.TrimSpace(pluginGroup.MarketplaceName)
				if sourceValue != "" {
					sourceValue += "/" + pluginName
				}
				successes = append(successes, makeSuccess(stringPtrIfNotEmpty(sourceValue), stringPtrIfNotEmpty(pluginName)))
			}
		}
	case MigrationSkills:
		for _, skill := range item.Details.Skills {
			successes = append(successes, makeSuccess(stringPtrIfNotEmpty(skill.Name), stringPtrIfNotEmpty(skill.Name)))
		}
	case MigrationSessions:
		for _, session := range item.Details.Sessions {
			if strings.TrimSpace(session.Path) == "" {
				continue
			}
			target := strings.TrimSpace(session.Path)
			if session.Title != nil && strings.TrimSpace(*session.Title) != "" {
				target = strings.TrimSpace(*session.Title)
			}
			successes = append(successes, makeSuccess(stringPtrIfNotEmpty(session.Path), stringPtrIfNotEmpty(target)))
		}
	case MigrationMCPServerConfig:
		for _, server := range item.Details.MCPServers {
			successes = append(successes, makeSuccess(stringPtrIfNotEmpty(server.Name), stringPtrIfNotEmpty(server.Name)))
		}
	case MigrationHooks:
		for _, hook := range item.Details.Hooks {
			successes = append(successes, makeSuccess(stringPtrIfNotEmpty(hook.Name), stringPtrIfNotEmpty(hook.Name)))
		}
	case MigrationSubagents:
		for _, subagent := range item.Details.Subagents {
			successes = append(successes, makeSuccess(stringPtrIfNotEmpty(subagent.Name), stringPtrIfNotEmpty(subagent.Name)))
		}
	case MigrationCommands:
		for _, command := range item.Details.Commands {
			successes = append(successes, makeSuccess(stringPtrIfNotEmpty(command.Name), stringPtrIfNotEmpty(command.Name)))
		}
	}
	if len(successes) == 0 && !migrationDetailsHasEntries(item) {
		successes = append(successes, makeSuccess(source, stringPtrIfNotEmpty(strings.ToLower(string(item.ItemType)))))
	}
	return successes
}

func migrationDetailsHasEntries(item *ExternalAgentConfigMigrationItem) bool {
	if item == nil || item.Details == nil {
		return false
	}
	switch item.ItemType {
	case MigrationPlugins:
		return len(item.Details.Plugins) > 0
	case MigrationSkills:
		return len(item.Details.Skills) > 0
	case MigrationSessions:
		return len(item.Details.Sessions) > 0
	case MigrationMCPServerConfig:
		return len(item.Details.MCPServers) > 0
	case MigrationHooks:
		return len(item.Details.Hooks) > 0
	case MigrationSubagents:
		return len(item.Details.Subagents) > 0
	case MigrationCommands:
		return len(item.Details.Commands) > 0
	case MigrationMemory:
		return len(item.Details.MemoryFiles) > 0
	default:
		return false
	}
}

type ConfigService struct {
	mu                    sync.Mutex
	codexHome             string
	profile               string
	userConfig            string
	packagedDefaultsLayer *Layer
	requirements          *ConfigRequirements
	requirementsOverride  bool
	// localRequirements is what the home's requirements file supplied, retained
	// even after a host installs an effective override. Rust's local application
	// load (config/src/loader/application.rs) reads exactly the sources that
	// exist before a cloud bootstrap, so the app-server can authorize bootstrap
	// and login traffic under the local policy while the effective one - which
	// may depend on a cloud fetch - is still unknown.
	localRequirements *ConfigRequirements
	// guardianRequirements is the Guardian-owned subset published by the last
	// policy refresh, remembered so an MCP-scoped reload of requirements.toml
	// keeps that policy (Rust #62276 retain_guardian_policy_from). Guardian
	// requirements only participate once a publication happened.
	guardianRequirements          *ConfigRequirements
	guardianRequirementsPublished bool
	// loginPolicyRequirements is the requirements snapshot the running login
	// policy was built from. Rust's AuthManager keeps that policy for the life of
	// the process, so configRequirements/read reports it even after requirement
	// files change on disk (#45495).
	loginPolicyRequirements *ConfigRequirements
	warnings                []ConfigWarningNotification
	managedLayers           []Layer
	// managedLayersOverride records a host-installed managed layer stack; a
	// file refresh must not replace it (Rust #57175).
	managedLayersOverride bool
	// managedReloadMu serializes managed-file reloads. A reload reads the file
	// outside s.mu to keep IO off the read path, so without this lock two
	// reloads could publish out of order and a slower reload could replace a
	// newer file state with an older one.
	managedReloadMu sync.Mutex
	// cloudConfigLoader supplies the latest config-server bundle on each read
	// (Rust ConfigManager::current_managed_config_loader).
	cloudConfigLoader *CloudConfigLoader
	// managedBundleApplied, when set, runs after a read applies a managed
	// bundle that differs from the previously applied one (Rust #66513
	// pending_gateway: the first successful Gateway bundle can supply both OAuth
	// discovery and the exporter settings).
	managedBundleApplied func()
	// appliedManagedBundle is the last bundle a read merged, so repeated reads
	// of an unchanged bundle do not re-announce the policy.
	appliedManagedBundle *CloudConfigBundle
	featureDefaults      map[string]bool
	importHistory        []ExternalAgentConfigImportHistory
	nextImportID         int
	externalAgentHome    string
	now                  func() time.Time
	// memoryImportMu guards the host-supplied external-memory pipeline settings
	// (Rust #56414/#56462); they are read while the import mutex is held.
	memoryImportMu sync.RWMutex
	memoryImport   MemoryImportSettings
}

func NewConfigService(codexHome string) *ConfigService {
	service := &ConfigService{codexHome: codexHome, externalAgentHome: defaultExternalAgentHome(), now: time.Now}
	service.loadRequirementsFromHome()
	service.loadManagedConfigLayerFromEnv(true)
	service.captureLoginPolicyRequirements()
	return service
}

func (s *ConfigService) SetExternalAgentHome(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.externalAgentHome = strings.TrimSpace(path)
}

func NewProfileConfigService(codexHome string, profile string) *ConfigService {
	service := NewConfigService(codexHome)
	service.SetProfile(profile)
	return service
}

func (s *ConfigService) CodexHome() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codexHome
}

func (s *ConfigService) SetProfile(profile string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profile = strings.TrimSpace(profile)
	s.userConfig = ""
}

func (s *ConfigService) SetUserConfigPath(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userConfig = strings.TrimSpace(path)
}

func (s *ConfigService) SetClock(clock func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clock == nil {
		s.now = time.Now
		return
	}
	s.now = clock
}

func (s *ConfigService) SetRequirements(requirements *ConfigRequirements) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requirements = cloneRequirements(requirements)
	s.requirementsOverride = true
	s.loginPolicyRequirements = cloneRequirements(s.requirements)
}

// SetRequirementsIfDifferentFromLoaded preserves file-backed requirements
// when the caller passes the same startup snapshot, while still treating a
// genuinely different value as an explicit override.
func (s *ConfigService) SetRequirementsIfDifferentFromLoaded(requirements *ConfigRequirements) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reflect.DeepEqual(s.requirements, requirements) {
		return
	}
	s.requirements = cloneRequirements(requirements)
	s.requirementsOverride = true
	s.loginPolicyRequirements = cloneRequirements(s.requirements)
}

// captureLoginPolicyRequirements freezes the requirements the running login
// policy is derived from.
func (s *ConfigService) captureLoginPolicyRequirements() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loginPolicyRequirements = cloneRequirements(s.requirements)
}

// LoginPolicyRequirements returns the requirements snapshot the running login
// policy was built from, or the current requirements when the service has no
// snapshot yet (Rust AuthManager::allowed_login_methods, #45495).
func (s *ConfigService) LoginPolicyRequirements() *ConfigRequirements {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loginPolicyRequirements != nil {
		return cloneRequirements(s.loginPolicyRequirements)
	}
	return cloneRequirements(s.requirements)
}

func (s *ConfigService) ReloadRequirementsFromHome() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.requirementsOverride {
		s.mu.Unlock()
		return nil
	}
	home := s.codexHome
	s.mu.Unlock()
	requirements, err := LoadRequirementsFile(filepath.Join(home, "requirements.toml"))
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.localRequirements = cloneRequirements(requirements)
	if s.guardianRequirementsPublished {
		// Rust #62276: an MCP-scoped refresh reloads the managed files without
		// discarding a Guardian policy published while it was loading.
		s.requirements = MergeGuardianRequirements(requirements, s.guardianRequirements)
	} else {
		s.requirements = cloneRequirements(requirements)
	}
	s.mu.Unlock()
	return nil
}

// requirementsSnapshot copies the effective requirements for loaders that run
// outside the lock, so a concurrent reload cannot race the merge.
func (s *ConfigService) requirementsSnapshot() *ConfigRequirements {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneRequirements(s.requirements)
}

// LocalRequirements returns the requirements the home's file supplied, without
// any effective override a host installed afterwards, or nil when the load
// failed. Rust's local application load reads the same pre-cloud sources, so the
// app-server authorizes bootstrap traffic with them.
func (s *ConfigService) LocalRequirements() *ConfigRequirements {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneRequirements(s.localRequirements)
}

func (s *ConfigService) loadRequirementsFromHome() {
	if s == nil || strings.TrimSpace(s.codexHome) == "" {
		return
	}
	path := filepath.Join(s.codexHome, "requirements.toml")
	requirements, err := LoadRequirementsFile(path)
	if err != nil {
		details := err.Error()
		s.mu.Lock()
		s.warnings = append(s.warnings, ConfigWarningNotification{
			Summary: "Invalid managed requirements; ignoring.",
			Details: &details,
			Path:    &path,
		})
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.requirements = requirements
	s.localRequirements = cloneRequirements(requirements)
	s.mu.Unlock()
}

func (s *ConfigService) loadManagedConfigLayerFromEnv(reset bool) {
	if s == nil || strings.TrimSpace(s.codexHome) == "" {
		return
	}
	layer, warning := s.managedConfigLayerFromEnv()
	// Drop and rebuild under one lock: a concurrent read must never observe the
	// window where the previous layer is gone and the new one is not added yet.
	s.mu.Lock()
	defer s.mu.Unlock()
	if reset {
		s.managedLayers = nil
	}
	if warning != nil {
		s.warnings = append(s.warnings, *warning)
	}
	if layer != nil {
		s.managedLayers = append(s.managedLayers, *layer)
	}
}

// managedConfigLayerFromEnv reads the app-server managed configuration without
// touching service state, so callers can swap the layer in atomically.
func (s *ConfigService) managedConfigLayerFromEnv() (*Layer, *ConfigWarningNotification) {
	override, ok := os.LookupEnv(appServerManagedConfigPathEnv)
	if !ok || strings.TrimSpace(override) == "" {
		// Rust #38947: on Windows the default CODEX_HOME/managed_config.toml is
		// ignored. When the deprecated file still exists, surface the startup
		// warning directing users to the supported locations.
		if shouldIgnoreDefaultManagedConfig("") {
			deprecated := managedConfigPath(s.codexHome, "")
			if pathExists(deprecated) {
				details := fmt.Sprintf(
					"Ignoring deprecated managed config file at %s; CODEX_HOME/managed_config.toml is no longer supported on Windows. Use %%ProgramData%%\\OpenAI\\Codex\\requirements.toml for enforced settings or config.toml for defaults.",
					deprecated,
				)
				return nil, &ConfigWarningNotification{
					Summary: "Ignoring deprecated managed config file.",
					Details: &details,
					Path:    &deprecated,
				}
			}
		}
		return nil, nil
	}
	path := managedConfigPath(s.codexHome, override)
	values, exists, err := loadConfigFileIfExists(path)
	if err != nil {
		details := err.Error()
		return nil, &ConfigWarningNotification{
			Summary: "Invalid managed configuration; ignoring.",
			Details: &details,
			Path:    &path,
		}
	}
	if !exists {
		return nil, nil
	}
	return &Layer{
		Name:    LayerSource{Type: LayerSourceLegacyManagedConfigFromFile, File: path},
		Version: configVersion(values),
		Config:  cloneMap(values),
	}, nil
}
func (s *ConfigService) SetWarnings(warnings []ConfigWarningNotification) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.warnings = cloneConfigWarnings(warnings)
}

func (s *ConfigService) Warnings() []ConfigWarningNotification {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneConfigWarnings(s.warnings)
}

func (s *ConfigService) SetManagedLayers(layers []Layer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.managedLayers = cloneLayers(layers)
	s.managedLayersOverride = true
}

// SetCloudConfigLoader installs the managed-configuration loader whose latest
// config-server bundle joins every read. Rust #57175 keeps the config server's
// loader and its refresh worker for the app-server's lifetime, so protocol
// clients observe refreshed managed values instead of the startup snapshot.
func (s *ConfigService) SetCloudConfigLoader(loader *CloudConfigLoader) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cloudConfigLoader = loader
}

// CloudConfigLoader reports the managed-configuration loader installed by the
// host, so a runtime refresh can load Guardian policy from the same source the
// configuration reads use (Rust ConfigManager::current_managed_config_loader).
func (s *ConfigService) CloudConfigLoader() *CloudConfigLoader {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cloudConfigLoader
}

// SetManagedBundleAppliedHook installs a callback that runs after a read
// applies a managed bundle that changed since the previous application
// (Rust #66513 pending_gateway). The app server uses it to rebuild telemetry
// exporters once managed discovery supplies the gateway enrollment, because the
// first successful Gateway bundle can arrive after the exporters were built.
func (s *ConfigService) SetManagedBundleAppliedHook(hook func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.managedBundleApplied = hook
}

// PublishGuardianPolicyRequirements replaces the Guardian-owned requirements
// with a published snapshot's and keeps every other managed constraint, so the
// next config read and configRequirements/read report the refreshed policy
// (Rust #62496 publishes policy onto the live configuration).
func (s *ConfigService) PublishGuardianPolicyRequirements(requirements *ConfigRequirements) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requirements = MergeGuardianRequirements(s.requirements, requirements)
	s.guardianRequirements = cloneRequirements(requirements)
	s.guardianRequirementsPublished = true
}

// refreshManagedConfigFromFiles re-reads requirements.toml and the app-server
// managed configuration path before a read (Rust
// ConfigManager::load_latest_config). Host-installed overrides win.
func (s *ConfigService) refreshManagedConfigFromFiles() {
	if s == nil {
		return
	}
	s.managedReloadMu.Lock()
	defer s.managedReloadMu.Unlock()
	if err := s.ReloadRequirementsFromHome(); err != nil {
		details := err.Error()
		path := filepath.Join(s.CodexHome(), "requirements.toml")
		s.appendConfigWarningOnce(ConfigWarningNotification{
			Summary: "Invalid managed requirements; ignoring.",
			Details: &details,
			Path:    &path,
		})
	}
	s.mu.Lock()
	managedLayersOverride := s.managedLayersOverride
	s.mu.Unlock()
	if managedLayersOverride {
		return
	}
	s.loadManagedConfigLayerFromEnv(true)
}

// applyCloudConfigBundle merges the loader's latest enterprise-managed values
// and requirements into one read, mirroring the managed-configuration stage of
// LoadWithOptions. The base requirements are the freshly reloaded file ones, so
// repeated reads never compound the fetched policy.
func (s *ConfigService) applyCloudConfigBundle(values map[string]any) error {
	if s == nil || values == nil {
		return nil
	}
	s.mu.Lock()
	loader := s.cloudConfigLoader
	requirements := cloneRequirements(s.requirements)
	codexHome := s.codexHome
	s.mu.Unlock()
	if loader == nil {
		return nil
	}
	snapshot := loader.GetSnapshot()
	if snapshot.Err != nil {
		return snapshot.Err
	}
	// Rust #56055 runtime_refresh: a refreshed bundle must still come from the
	// configuration server the local requirements select, so a swapped
	// endpoint cannot silently take over the managed policy.
	var requiredServer *ConfigServer
	if requirements != nil {
		requiredServer = requirements.ConfigServer
	}
	if err := ValidateAppliedConfigServer(snapshot.ConfigServer, requiredServer); err != nil {
		return err
	}
	bundle := snapshot.Bundle
	if bundle == nil || bundle.IsEmpty() {
		return nil
	}
	merged, _, err := applyCloudConfigBundleWithFilesystemSource(values, requirements, *bundle, codexHome)
	if err != nil {
		return err
	}
	applyManagedApprovalsReviewerGuardianV2Override(values, merged)
	applyManagedAuthBackendOverride(values, merged)
	applyManagedModelProviderOverride(values, merged)
	applyManagedExactOverrides(values, merged)
	applyManagedOtelOverrides(values, merged)
	if err := applyManagedConstrainedOverrides(values, merged); err != nil {
		return err
	}
	s.mu.Lock()
	s.requirements = cloneRequirements(merged)
	announce := !cloudConfigBundlesEqual(s.appliedManagedBundle, bundle)
	if announce {
		s.appliedManagedBundle = cloneCloudConfigBundle(bundle)
	}
	hook := s.managedBundleApplied
	s.mu.Unlock()
	// Announce outside s.mu: the hook wakes the telemetry reloader, and a hook
	// that re-entered the service would deadlock on this lock.
	if announce && hook != nil {
		hook()
	}
	return nil
}

// SetPackagedDefaultsLayer installs an optional package-supplied configuration
// file as the lowest-precedence configuration layer. A configured path that is
// missing on disk is an error (mirrors the Rust loader behavior).
func (s *ConfigService) SetPackagedDefaultsLayer(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	values, exists, err := loadConfigFileIfExists(path)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("packaged defaults config file %s not found", path)
	}
	// Rust #61211 keeps the packaged layer's choice for diagnostics and ignores
	// it in effective values; --strict-config rejects it (#61915).
	s.mu.Lock()
	defer s.mu.Unlock()
	s.packagedDefaultsLayer = &Layer{
		Name:    LayerSource{Type: LayerSourcePackagedDefaults, File: path},
		Version: configVersion(values),
		Config:  cloneMap(values),
	}
	return nil
}

// ApplyFeatureEnablementDefaults overlays runtime feature enablement defaults
// onto a configuration loaded outside ConfigService.Read (for example the
// per-turn loader). Explicit user or request values keep precedence.
func (s *ConfigService) ApplyFeatureEnablementDefaults(cfg *Config) {
	if s == nil || cfg == nil {
		return
	}
	if cfg.Values == nil {
		cfg.Values = map[string]any{}
	}
	s.applyFeatureEnablementDefaults(cfg.Values, nil)
}

func (s *ConfigService) SetFeatureEnablementDefaults(enablement map[string]bool) {
	if s == nil || len(enablement) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.featureDefaults == nil {
		s.featureDefaults = map[string]bool{}
	}
	for key, enabled := range enablement {
		key = strings.TrimSpace(key)
		if key != "" {
			s.featureDefaults[key] = enabled
		}
	}
}

func (s *ConfigService) Read(params *ConfigReadParams) (*ConfigReadResponse, error) {
	if params == nil {
		params = &ConfigReadParams{}
	}
	s.refreshManagedConfigFromFiles()
	profile := s.currentProfile()
	if cwd := configReadCWD(params); cwd != "" {
		layers, err := s.readLayersForCWD(cwd, profile)
		if err != nil {
			return nil, err
		}
		return s.readResponseForLayers(layers, params)
	}
	userLayers, err := s.userConfigLayersForRead(profile, false)
	if err != nil {
		return nil, err
	}
	layers := s.readLayers(userLayers...)
	return s.readResponseForLayers(layers, params)
}

// ReadDefaults mirrors Rust's ConfigManager::load_default_config for the
// plugin startup tasks: user and project configuration are ignored, while
// packaged defaults and enterprise-managed layers stay active. Rust selects
// this loader when the initial app-server config load is invalid (#42149).
func (s *ConfigService) ReadDefaults(cwd string) (*ConfigReadResponse, error) {
	s.refreshManagedConfigFromFiles()
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		cwd = strings.TrimSpace(s.codexHome)
	}
	layers, err := s.readLayersForCWDOptions(cwd, "", true, true)
	if err != nil {
		return nil, err
	}
	return s.readResponseForLayers(layers, &ConfigReadParams{})
}

func (s *ConfigService) readResponseForLayers(layers []Layer, params *ConfigReadParams) (*ConfigReadResponse, error) {
	values, origins := mergeConfigLayers(layers)
	if err := s.applyCloudConfigBundle(values); err != nil {
		return nil, err
	}
	// ConfigManager projects provider requirements into config/read even when
	// there is no config-server bundle. This also prevents local endpoint and
	// provider tables from redirecting an allowlisted managed route (#65776).
	requirements := s.requirementsSnapshot()
	applyManagedModelProviderOverride(values, requirements)
	pruneManagedModelProviderOrigins(origins, requirements)
	s.applyFeatureEnablementDefaults(values, origins)
	applySupportedFeatureEnablement(values)
	if err := s.validateMCPEMAAuthConfig(layers, values); err != nil {
		return nil, err
	}
	s.recordStartupWarnings(layers, values)
	response := &ConfigReadResponse{
		Config:        values,
		Origins:       origins,
		featureLayers: cloneLayers(layers),
	}
	if params != nil && params.IncludeLayers {
		response.Layers = cloneLayers(rpcLayers(layers))
	}
	return response, nil
}

func pruneManagedModelProviderOrigins(origins map[string]LayerMetadata, requirements *ConfigRequirements) {
	if len(origins) == 0 || requirements == nil {
		return
	}
	for path := range origins {
		switch {
		case requirements.ModelProvider != nil && path == "model_provider":
			delete(origins, path)
		case requirements.AllowedModelProviders != nil && (path == "model_provider" || path == "openai_base_url" || path == "model_providers" || strings.HasPrefix(path, "model_providers.")):
			delete(origins, path)
		case requirements.ManagesChatGPTRoute() && path == "chatgpt_base_url":
			delete(origins, path)
		}
	}
}

// recordStartupWarnings merges the requirement-driven startup warnings for the
// effective configuration into the service's config warnings, mirroring Rust's
// app-server, which pushes `config.startup_warnings` into its
// ConfigWarningNotification list. Duplicates are ignored, matching Rust's
// initial-warning dedup.
func (s *ConfigService) recordStartupWarnings(layers []Layer, values map[string]any) {
	if s == nil || values == nil {
		return
	}
	s.mu.Lock()
	requirements := cloneRequirements(s.requirements)
	s.mu.Unlock()
	if warning, err := statusLineProviderWarning(layers, false); err == nil && warning != "" {
		s.appendConfigWarningOnce(ConfigWarningNotification{Summary: warning})
	}
	for _, warning := range StartupWarnings(values, requirements) {
		s.appendConfigWarningOnce(ConfigWarningNotification{Summary: warning})
	}
}

func (s *ConfigService) appendConfigWarningOnce(warning ConfigWarningNotification) {
	if s == nil {
		return
	}
	cloned := ConfigWarningNotification{
		Summary: warning.Summary,
		Details: cloneStringPtr(warning.Details),
		Path:    cloneStringPtr(warning.Path),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.warnings {
		if existing.Summary == cloned.Summary &&
			stringPtrEqual(existing.Details, cloned.Details) &&
			stringPtrEqual(existing.Path, cloned.Path) {
			return
		}
	}
	s.warnings = append(s.warnings, cloned)
}

// validateMCPEMAAuthConfig enforces enterprise MCP authorization provenance at
// the config read boundary (Rust #44832): the trusted IdP must come from one
// non-project layer, projects cannot re-enable or downgrade enterprise
// registrations, and use_xaa must be opted in from a non-project layer or a
// managed requirement.
func (s *ConfigService) validateMCPEMAAuthConfig(layers []Layer, values map[string]any) error {
	if values == nil {
		return nil
	}
	xaaEnabled := false
	if featuresTable, ok := values["features"].(map[string]any); ok {
		if enabled, ok := featuresTable[XAAFeatureKey()].(bool); ok {
			xaaEnabled = enabled
		}
	}
	servers, _ := values["mcp_servers"].(map[string]any)
	var featureRequirement *bool
	s.mu.Lock()
	if s.requirements != nil && s.requirements.FeatureRequirements != nil {
		if enabled, ok := s.requirements.FeatureRequirements[XAAFeatureKey()]; ok {
			value := enabled
			featureRequirement = &value
		}
	}
	s.mu.Unlock()
	_, err := ResolveMCPEnterpriseManagedAuth(layers, nil, servers, xaaEnabled, featureRequirement)
	return err
}

func (s *ConfigService) applyFeatureEnablementDefaults(values map[string]any, origins map[string]LayerMetadata) {
	if s == nil || values == nil {
		return
	}
	s.mu.Lock()
	defaults := cloneBoolMap(s.featureDefaults)
	s.mu.Unlock()
	if len(defaults) == 0 {
		return
	}
	featuresValue, ok := values["features"].(map[string]any)
	if !ok {
		featuresValue = map[string]any{}
		values["features"] = featuresValue
	}
	origin := LayerMetadata{Name: LayerSource{Type: LayerSourceSessionFlags}}
	for key, enabled := range defaults {
		if _, exists := featuresValue[key]; exists {
			continue
		}
		featuresValue[key] = enabled
		if origins != nil {
			origins["features."+key] = origin
		}
	}
}

func configReadCWD(params *ConfigReadParams) string {
	if params == nil {
		return ""
	}
	if params.CWD == nil {
		return ""
	}
	return strings.TrimSpace(*params.CWD)
}

// ProviderSetting is one `model_providers.<id>.<key>` field in a provider
// setup write. A nil Value clears the field from the user configuration.
type ProviderSetting struct {
	Key   string
	Value *string
}

// PreparedProviderWrite is a validated provider setup write together with the
// active user layer version it was previewed against.
type PreparedProviderWrite struct {
	Edits           []ConfigEdit
	ExpectedVersion string
}

// PrepareProviderConfig mirrors Rust ConfigManager::prepare_provider_config
// (#57394): it validates a provider setup against the effective layer stack
// without writing, rejects settings pinned by requirements, and returns the
// previewed provider table plus the user version to commit.
func (s *ConfigService) PrepareProviderConfig(providerID string, settings []ProviderSetting) (*PreparedProviderWrite, map[string]any, error) {
	return s.PrepareProviderConfigForCWD("", providerID, settings)
}

// PrepareProviderConfigForCWD is PrepareProviderConfig with the app-server's
// startup working directory. Rust previews against the complete startup layer
// stack (including packaged defaults and project config), which the RPC layer
// list hides, and resolves project config relative to that cwd.
func (s *ConfigService) PrepareProviderConfigForCWD(cwd string, providerID string, settings []ProviderSetting) (*PreparedProviderWrite, map[string]any, error) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return nil, nil, fmt.Errorf("%w: provider id is required", ErrInvalidConfigRequest)
	}
	layers, err := s.startupConfigLayers(cwd, s.currentProfile())
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	requirements := cloneRequirements(s.requirements)
	s.mu.Unlock()
	requiredProvider := ""
	if requirements != nil && requirements.ModelProvider != nil {
		requiredProvider = strings.TrimSpace(*requirements.ModelProvider)
	}
	if requirements != nil {
		if err := requirements.CheckModelProvider(providerID); err != nil {
			return nil, nil, configWriteErrorf(ConfigWriteRequirementReadonly, "%s", err)
		}
	}
	var edits []ConfigEdit
	if requiredProvider == "" {
		edits = append(edits, ConfigEdit{KeyPath: "model_provider", Value: providerID, MergeStrategy: MergeReplace})
	} else if requiredProvider != providerID {
		return nil, nil, configWriteErrorf(ConfigWriteRequirementReadonly, "Cannot select `%s` because requirements set `model_provider` to `%s`.", providerID, requiredProvider)
	}
	for _, setting := range settings {
		keyPath := "model_providers." + providerID + "." + setting.Key
		value := any(nil)
		if setting.Value != nil {
			value = *setting.Value
		}
		edits = append(edits, ConfigEdit{KeyPath: keyPath, Value: value, MergeStrategy: MergeReplace})
	}
	for i := range edits {
		if err := validateWritableKeyPath(edits[i].KeyPath, edits[i].Value); err != nil {
			return nil, nil, err
		}
		if err := rejectRequirementForPath(requirements, edits[i].KeyPath); err != nil {
			return nil, nil, err
		}
	}
	userIndex, userValues, expectedVersion := activeUserLayer(layers)
	if userValues == nil {
		userValues = map[string]any{}
	}
	pending := cloneMap(userValues)
	for i := range edits {
		applyEdit(pending, &edits[i])
	}
	previewLayers := cloneLayers(layers)
	if userIndex >= 0 {
		previewLayers[userIndex].Config = cloneMap(pending)
	} else {
		previewLayers = append(previewLayers, Layer{Name: LayerSource{Type: LayerSourceUser}, Version: expectedVersion, Config: cloneMap(pending)})
	}
	effective, _ := mergeConfigLayers(previewLayers)
	for _, edit := range edits {
		actual, present := valueAtPath(effective, edit.KeyPath)
		expected := edit.Value
		matches := expected == nil && !present
		if expected != nil {
			matches = present && valuesEqual(actual, expected)
		}
		if matches {
			continue
		}
		source := overridingLayerForPath(previewLayers, edit.KeyPath)
		if source == "" {
			source = "Overridden by another configuration layer"
		}
		return nil, nil, configWriteErrorf(ConfigWriteLayerReadonly, "Cannot configure `%s`: %s", edit.KeyPath, source)
	}
	providers, _ := effective["model_providers"].(map[string]any)
	providerTable, _ := providers[providerID].(map[string]any)
	return &PreparedProviderWrite{Edits: edits, ExpectedVersion: expectedVersion}, cloneMap(providerTable), nil
}

func activeUserLayer(layers []Layer) (int, map[string]any, string) {
	for i := len(layers) - 1; i >= 0; i-- {
		if layers[i].Name.Type != LayerSourceUser {
			continue
		}
		values, _ := layers[i].Config.(map[string]any)
		return i, values, layers[i].Version
	}
	return -1, nil, configVersion(map[string]any{})
}

func rejectRequirementForPath(requirements *ConfigRequirements, keyPath string) error {
	if requirements == nil {
		return nil
	}
	parts := splitKeyPath(keyPath)
	if len(parts) == 0 {
		return nil
	}
	switch parts[0] {
	case "model_provider":
		if requirements.ModelProvider != nil {
			return configWriteErrorf(ConfigWriteRequirementReadonly, "`model_provider` is managed by requirements and cannot be changed")
		}
	case "model_providers":
		if requirements.AllowedModelProviders != nil {
			return configWriteErrorf(ConfigWriteRequirementReadonly, "`model_providers` is managed by allowed_model_providers and cannot be changed")
		}
		if len(parts) > 1 {
			if _, ok := requirements.ModelProviders[parts[1]]; ok {
				return configWriteErrorf(ConfigWriteRequirementReadonly, "`model_providers.%s` is managed by requirements and cannot be changed", parts[1])
			}
		}
	}
	return nil
}

// startupConfigLayers loads the complete layer stack Rust previews against:
// packaged defaults, user, project (when cwd is a trusted project), profile,
// and managed layers. Read's IncludeLayers response hides packaged defaults and
// has no project layer without a cwd, so previewing from it would both omit a
// real override source and misreport one.
func (s *ConfigService) startupConfigLayers(cwd string, profile string) ([]Layer, error) {
	if cwd = strings.TrimSpace(cwd); cwd != "" {
		return s.readLayersForCWD(cwd, profile)
	}
	userLayers, err := s.userConfigLayersForRead(profile, false)
	if err != nil {
		return nil, err
	}
	return s.readLayers(userLayers...), nil
}

// overridingLayerForPath returns Rust's override_message for the
// highest-precedence layer that supplies keyPath.
func overridingLayerForPath(layers []Layer, keyPath string) string {
	for i := len(layers) - 1; i >= 0; i-- {
		values, ok := layers[i].Config.(map[string]any)
		if !ok {
			continue
		}
		if _, present := valueAtPath(values, keyPath); !present {
			continue
		}
		return configOverrideMessage(layers[i].Name)
	}
	return ""
}

// configOverrideMessage mirrors Rust app-server override_message
// (config_manager_service.rs).
func configOverrideMessage(source LayerSource) string {
	switch source.Type {
	case LayerSourcePackagedDefaults:
		return fmt.Sprintf("Overridden by packaged defaults: %s", source.File)
	case LayerSourceMDM:
		return fmt.Sprintf("Overridden by managed policy (MDM): %s", source.Domain)
	case LayerSourceSystem:
		return fmt.Sprintf("Overridden by managed config (system): %s", source.File)
	case LayerSourceEnterpriseManaged:
		return fmt.Sprintf("Overridden by enterprise-managed config: %s", source.Name)
	case LayerSourceProject:
		return fmt.Sprintf("Overridden by project config: %s/config.toml", source.DotCodexFolder)
	case LayerSourceSessionFlags:
		return "Overridden by session flags"
	case LayerSourceUser:
		return fmt.Sprintf("Overridden by user config: %s", source.File)
	case LayerSourceLegacyManagedConfigFromFile:
		return fmt.Sprintf("Overridden by legacy managed_config.toml: %s", source.File)
	case LayerSourceLegacyManagedConfigFromMDM:
		return "Overridden by legacy managed configuration from MDM"
	default:
		name := strings.TrimSpace(string(source.Type))
		if name == "" {
			name = "another configuration layer"
		}
		return fmt.Sprintf("Overridden by %s", name)
	}
}

func (s *ConfigService) WriteValue(params *ConfigValueWriteParams) (*ConfigWriteResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	return s.BatchWrite(&ConfigBatchWriteParams{
		Edits: []ConfigEdit{{
			KeyPath:       params.KeyPath,
			Value:         params.Value,
			MergeStrategy: params.MergeStrategy,
		}},
		FilePath:        params.FilePath,
		ExpectedVersion: params.ExpectedVersion,
	})
}

func (s *ConfigService) BatchWrite(params *ConfigBatchWriteParams) (*ConfigWriteResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	allowedPath, err := s.currentUserConfigPath()
	if err != nil {
		return nil, err
	}
	path := allowedPath
	if params.FilePath != nil && strings.TrimSpace(*params.FilePath) != "" {
		path = *params.FilePath
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: filePath must be absolute", ErrInvalidConfigRequest)
	}
	if !pathsMatchAfterNormalization(allowedPath, path) {
		return nil, configWriteErrorf(ConfigWriteLayerReadonly, "Only writes to the user config are allowed")
	}
	values, err := loadConfigFile(path)
	if err != nil {
		return nil, err
	}
	values = cloneMap(values)
	documentText := readConfigDocumentText(path)
	previousOrder := tomlDocumentTopLevelOrder(documentText)
	currentVersion := configVersion(values)
	if params.ExpectedVersion != nil && *params.ExpectedVersion != currentVersion {
		return nil, configWriteErrorf(ConfigWriteVersionConflict, "Configuration was modified since last read. Fetch latest version and retry.")
	}
	credentialBatch := newCredentialProviderBatch(values)
	writtenFeatures := make(map[string]struct{})
	writtenSegments := make([][]string, 0, len(params.Edits))
	for i := range params.Edits {
		if err := s.rejectManagedAuthWrite(params.Edits[i].KeyPath, params.Edits[i].Value); err != nil {
			return nil, err
		}
		if err := validateWritableKeyPath(params.Edits[i].KeyPath, params.Edits[i].Value); err != nil {
			return nil, err
		}
		segments := splitKeyPath(params.Edits[i].KeyPath)
		recordWrittenManagedFeature(writtenFeatures, segments, params.Edits[i].Value)
		writtenSegments = append(writtenSegments, append([]string(nil), segments...))
		credentialBatch.prepareEdit(values, &params.Edits[i])
		applyEdit(values, &params.Edits[i])
		if err := validateCredentialProviderWriteResult(values, params.Edits[i].KeyPath); err != nil {
			return nil, err
		}
		credentialBatch.reconcileAfterEdit(values, &params.Edits[i])
	}
	if err := validateManagedFeatureSettingsForWrite(values, writtenFeatures, writtenSegments, s.requirementsSnapshot()); err != nil {
		return nil, &ConfigWriteError{
			Code: ConfigWriteValidation,
			Err:  fmt.Errorf("Invalid configuration: %v", err),
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	rendered := renderTOML(orderedConfigValues(values, previousOrder))
	if editsReplaceOnlyMCPTables(params.Edits) {
		// Rust edits the document in place (core/src/config/edit.rs
		// replace_mcp_servers), so comments, multi-line strings and unrelated
		// sections keep their exact bytes instead of being re-serialized.
		servers := orderedMCPTable(values["mcp_servers"])
		if spliced, ok := spliceMCPTablesIntoDocument(documentText, servers); ok {
			rendered = spliced
		}
	}
	if err := os.WriteFile(path, []byte(rendered), 0o600); err != nil {
		return nil, err
	}
	response := &ConfigWriteResponse{
		Status:   WriteOK,
		Version:  configVersion(values),
		FilePath: path,
	}
	if overridden := s.overriddenMetadataAfterWrite(params.Edits); overridden != nil {
		response.Status = WriteOKOverridden
		response.OverriddenMetadata = overridden
	}
	return response, nil
}

// orderedMCPTable returns the mcp_servers value in the ordered form the
// document splicer expects. Configuration parsed from disk and tables written
// by applyEdit are plain maps, so converting them keeps the in-place splice
// path working instead of handing it a nil table (which drops every server).
func orderedMCPTable(value any) *OrderedTable {
	switch table := value.(type) {
	case *OrderedTable:
		return table
	case map[string]any:
		ordered := NewOrderedTable()
		names := make([]string, 0, len(table))
		for name := range table {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			ordered.Set(name, table[name])
		}
		return ordered
	default:
		return nil
	}
}

// editsReplaceOnlyMCPTables reports whether a batch only rewrites the
// mcp_servers table with a replace merge, the edit shape `codex mcp add` and
// `codex mcp remove` issue.
func editsReplaceOnlyMCPTables(edits []ConfigEdit) bool {
	if len(edits) == 0 {
		return false
	}
	for _, edit := range edits {
		if strings.TrimSpace(edit.KeyPath) != "mcp_servers" || edit.MergeStrategy != MergeReplace {
			return false
		}
	}
	return true
}

// rejectManagedAuthWrite mirrors Rust config_processor write rejection for
// exact managed requirements (#39043): cli_auth_credentials_store and
// chatgpt_base_url become read-only through config write APIs when a managed
// requirement pins them.
func (s *ConfigService) rejectManagedAuthWrite(keyPath string, value any) error {
	requirements := s.requirementsSnapshot()
	if requirements == nil {
		return nil
	}
	parts := splitKeyPath(keyPath)
	if len(parts) == 0 {
		return nil
	}
	// Managed OTEL requirements pin exact fields, including individual
	// span-attribute and tracestate entries, while unmanaged siblings stay
	// writable (Rust #57658).
	if field := otelRequirementForConfigPath(requirements.Otel, parts); field != "" {
		return configWriteErrorf(ConfigWriteRequirementReadonly, "`%s` is managed by requirements and cannot be changed", field)
	}
	if len(parts) != 1 {
		// Provider IDs may contain dots, so compare the remaining path against
		// the managed provider IDs (Rust #44650).
		if len(parts) > 1 && parts[0] == "model_providers" && requirements.AllowedModelProviders != nil {
			return configWriteErrorf(ConfigWriteRequirementReadonly, "model_providers is managed by allowed_model_providers and cannot be written")
		}
		if len(parts) > 1 && parts[0] == "model_providers" && len(requirements.ModelProviders) > 0 {
			rest := strings.Join(parts[1:], ".")
			for id := range requirements.ModelProviders {
				if rest == id || strings.HasPrefix(rest, id+".") {
					return configWriteErrorf(ConfigWriteRequirementReadonly, "model_providers.%s is managed by requirements and cannot be written", id)
				}
			}
		}
		return nil
	}
	switch parts[0] {
	case "cli_auth_credentials_store":
		if requirements.CliAuthCredentialsStore != nil {
			return configWriteErrorf(ConfigWriteValidation, "cli_auth_credentials_store is managed by requirements and cannot be written")
		}
	case "chatgpt_base_url":
		if requirements.ChatgptBaseURL != nil || requirements.ManagesChatGPTRoute() {
			return configWriteErrorf(ConfigWriteRequirementReadonly, "chatgpt_base_url is managed by requirements and cannot be written")
		}
	case "model_provider":
		if requirements.ModelProvider != nil {
			return configWriteErrorf(ConfigWriteRequirementReadonly, "model_provider is managed by requirements and cannot be written")
		}
		if requirements.AllowedModelProviders != nil {
			// Rust checks policy only for a string selection. A null value removes
			// the saved choice and falls back to the first allowed provider; other
			// value types are left to ordinary config validation.
			if id, ok := value.(string); ok {
				if err := requirements.CheckModelProvider(id); err != nil {
					return configWriteErrorf(ConfigWriteRequirementReadonly, "%s", err)
				}
			}
		}
	case "model_providers":
		if requirements.AllowedModelProviders != nil || len(requirements.ModelProviders) > 0 {
			return configWriteErrorf(ConfigWriteRequirementReadonly, "model_providers is managed by requirements and cannot be written")
		}
	case "openai_base_url":
		if requirements.AllowedModelProviders != nil {
			return configWriteErrorf(ConfigWriteRequirementReadonly, "openai_base_url is managed by allowed_model_providers and cannot be written")
		}
	}
	return nil
}

func pathsMatchAfterNormalization(expected string, provided string) bool {
	expected = normalizeConfigWritePath(expected)
	provided = normalizeConfigWritePath(provided)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(expected, provided)
	}
	return expected == provided
}

func normalizeConfigWritePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	if absolute, err := filepath.Abs(path); err == nil {
		return filepath.Clean(absolute)
	}
	return filepath.Clean(path)
}

func (s *ConfigService) WriteSkillConfig(params *SkillConfigWriteParams) (*ConfigWriteResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	path, err := s.currentUserConfigPath()
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: filePath must be absolute", ErrInvalidConfigRequest)
	}
	values, err := loadConfigFile(path)
	if err != nil {
		return nil, err
	}
	values = cloneMap(values)
	applySkillConfigEdit(values, params)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	previousOrder := tomlDocumentTopLevelOrder(readConfigDocumentText(path))
	if err := os.WriteFile(path, []byte(renderTOML(orderedConfigValues(values, previousOrder))), 0o600); err != nil {
		return nil, err
	}
	return &ConfigWriteResponse{
		Status:   WriteOK,
		Version:  configVersion(values),
		FilePath: path,
	}, nil
}

func (s *ConfigService) overriddenMetadataAfterWrite(edits []ConfigEdit) *OverriddenMetadata {
	if len(edits) == 0 {
		return nil
	}
	read, err := s.Read(&ConfigReadParams{})
	if err != nil || read == nil {
		return nil
	}
	userPrecedence := int16(20)
	if profile := s.currentProfile(); profile != "" {
		userPrecedence = 21
	}
	for i := range edits {
		keyPath := strings.TrimSpace(edits[i].KeyPath)
		if override := credentialProviderSourceOverride(read, keyPath, edits[i].Value, userPrecedence); override != nil {
			return override
		}
		effective, ok := valueAtPath(read.Config, keyPath)
		if !ok {
			continue
		}
		if valuesEqual(effective, edits[i].Value) {
			continue
		}
		origin := read.Origins[keyPath]
		// Only report an override when the effective layer has strictly higher
		// precedence than the user layer (Rust #38179): clearing a user value
		// falls back to the packaged default without a false override, and a
		// value the user set themselves is not "overridden".
		if origin.Name.Precedence() <= userPrecedence {
			continue
		}
		effectiveValue := effective
		if parts := splitKeyPath(keyPath); len(parts) > 0 && parts[0] == "otel" {
			if redacted, ok := redactedOtelValueAtPath(read.Config, parts); ok {
				effectiveValue = redacted
			}
		}
		return &OverriddenMetadata{
			Message:         fmt.Sprintf("%s was written but is overridden by a higher-priority config layer", keyPath),
			OverridingLayer: origin,
			EffectiveValue:  effectiveValue,
		}
	}
	return nil
}

// redactedOtelValueAtPath mirrors Rust #57654's write-override redaction: mask
// the complete effective `otel` table before extracting the written path, so an
// overridden exporter or an individual header credential (whose name may itself
// contain dots) never reaches the response.
func redactedOtelValueAtPath(values map[string]any, parts []string) (any, bool) {
	otel, ok := values["otel"].(map[string]any)
	if !ok {
		return nil, false
	}
	redacted := cloneMap(otel)
	RedactOtelExporterHeaders(redacted)
	value := getAtPath(map[string]any{"otel": redacted}, parts)
	if value == nil {
		return nil, false
	}
	return value, true
}

// credentialProviderSourceOverride mirrors #44241's override reporting: a write
// that adds (or edits) a features.network_proxy.credentials provider which the
// merge then omits because a higher-priority provider owns the same env source
// is reported as overridden by that provider, instead of silently vanishing.
func credentialProviderSourceOverride(read *ConfigReadResponse, keyPath string, value any, userPrecedence int16) *OverriddenMetadata {
	if read == nil {
		return nil
	}
	parts := splitKeyPath(keyPath)
	if len(parts) < 4 || parts[0] != "features" || parts[1] != "network_proxy" || parts[2] != "credentials" {
		return nil
	}
	providerID := parts[3]
	credentials, _ := getAtPath(read.Config, []string{"features", "network_proxy", "credentials"}).(map[string]any)
	if _, present := credentials[providerID]; present {
		// The provider survived the merge; the generic origin precedence check
		// covers a value that is nevertheless shadowed.
		return nil
	}
	written, _ := value.(map[string]any)
	writtenSources := stringSliceFromAny(written["env"])
	if len(writtenSources) == 0 {
		return nil
	}
	for otherID, raw := range credentials {
		if otherID == providerID {
			continue
		}
		provider, _ := raw.(map[string]any)
		if !credentialSourcesOverlap(writtenSources, stringSliceFromAny(provider["env"])) {
			continue
		}
		origin := read.Origins["features.network_proxy.credentials."+otherID]
		if origin.Name.Precedence() <= userPrecedence {
			continue
		}
		return &OverriddenMetadata{
			Message: fmt.Sprintf(
				"features.network_proxy.credentials.%s was written but its credential sources are owned by provider %s in a higher-priority config layer",
				providerID, otherID),
			OverridingLayer: origin,
			EffectiveValue:  provider,
		}
	}
	return nil
}

func (s *ConfigService) readLayers(userLayers ...Layer) []Layer {
	managed := s.managedLayersForRead()
	packagedDefaults := s.packagedDefaultsLayerForRead()
	layers := make([]Layer, 0, 1+len(userLayers)+len(managed))
	if packagedDefaults != nil {
		layers = append(layers, *packagedDefaults)
	}
	layers = append(layers, userLayers...)
	layers = append(layers, managed...)
	sort.SliceStable(layers, func(i int, j int) bool {
		return layers[i].Name.Precedence() < layers[j].Name.Precedence()
	})
	return layers
}

func (s *ConfigService) readLayersForCWD(cwd string, profile string) ([]Layer, error) {
	return s.readLayersForCWDOptions(cwd, profile, false, false)
}

// userConfigLayersForRead builds the user layer stack in the same order as
// Rust's load_config_layers_state: the base config.toml layer, then a selected
// profile-v2 layer (<profile>.config.toml), even when that profile file is
// absent. The base layer remains below the profile layer, and both stay below
// project (25). A service configured with SetUserConfigPath uses that single
// path as the active user layer.
func (s *ConfigService) userConfigLayersForRead(profile string, ignoreUserConfig bool) ([]Layer, error) {
	profile = strings.TrimSpace(profile)
	basePath := ConfigPath(s.codexHome)
	baseValues := map[string]any{}
	if !ignoreUserConfig {
		var err error
		baseValues, err = loadConfigFile(basePath)
		if err != nil {
			return nil, err
		}
	}
	if err := validateProfileV2LegacyConflict(s.codexHome, profile, baseValues, ignoreUserConfig); err != nil {
		return nil, err
	}
	layers := []Layer{{
		Name:    LayerSource{Type: LayerSourceUser, File: basePath},
		Version: configVersion(baseValues),
		Config:  cloneMap(baseValues),
	}}

	activePath := basePath
	activeProfile := profile
	activeProfileValue := stringPtrIfNotEmpty(profile)
	if s.userConfig != "" && normalizeConfigWritePath(s.userConfig) != normalizeConfigWritePath(basePath) {
		activePath = s.userConfig
		activeProfileValue = stringPtrIfNotEmpty(profile)
	} else if profile != "" {
		profilePath, err := ResolveProfileConfigPath(s.codexHome, profile)
		if err != nil {
			return nil, err
		}
		activePath = profilePath
	}
	if normalizeConfigWritePath(activePath) == normalizeConfigWritePath(basePath) {
		return layers, nil
	}

	activeValues := map[string]any{}
	if !ignoreUserConfig {
		var err error
		activeValues, _, err = loadConfigFileIfExists(activePath)
		if err != nil {
			return nil, err
		}
	}
	name := LayerSource{Type: LayerSourceUser, File: activePath, Profile: activeProfileValue}
	if s.userConfig != "" && activeProfile == "" {
		name.Profile = nil
	}
	layers = append(layers, Layer{
		Name:    name,
		Version: configVersion(activeValues),
		Config:  cloneMap(activeValues),
	})
	return layers, nil
}

// readLayersForCWDOptions loads the effective layer stack for a workspace.
// ignoreUserConfig and ignoreProjectConfig mirror Rust's LoaderOverrides used
// by the plugin startup fallback loader (#42149).
func (s *ConfigService) readLayersForCWDOptions(cwd string, profile string, ignoreUserConfig bool, ignoreProjectConfig bool) ([]Layer, error) {
	userLayers, err := s.userConfigLayersForRead(profile, ignoreUserConfig)
	if err != nil {
		return nil, err
	}
	packagedDefaults := s.packagedDefaultsLayerForRead()
	layers := []Layer{}
	if packagedDefaults != nil {
		layers = append(layers, *packagedDefaults)
	}
	layers = append(layers, userLayers...)
	managedLayers := s.managedLayersForRead()
	// Rust #44241: the project sanitizer reads the credential-broker state and
	// provider env bindings from the trusted layers (packaged defaults, user,
	// managed) before project config is merged.
	trustedBrokerValues := map[string]any{}
	if packagedDefaults != nil {
		if values, ok := packagedDefaults.Config.(map[string]any); ok {
			mergeConfigMaps(trustedBrokerValues, cloneMap(values))
		}
	}
	for _, userLayer := range userLayers {
		if values, ok := userLayer.Config.(map[string]any); ok {
			mergeConfigMaps(trustedBrokerValues, cloneMap(values))
		}
	}
	for _, managed := range managedLayers {
		if values, ok := managed.Config.(map[string]any); ok {
			mergeConfigMaps(trustedBrokerValues, cloneMap(values))
		}
	}
	// #52302: the broker state also honours the managed credential-masking
	// requirement, so the project sanitizer protects shell settings exactly
	// like the loader does (Rust config/src/loader/mod.rs:995-1031).
	brokerState := CredentialBrokerProjectStateForValuesWithRequirements(trustedBrokerValues, s.requirementsSnapshot())
	trustedProviderEnvKeys := CredentialBrokerProviderEnvKeys(trustedBrokerValues)
	if !ignoreProjectConfig && ProjectConfigEnabled(userLayersValue(userLayers), cwd) {
		for _, dotCodexFolder := range ProjectDotCodexFolders(cwd) {
			path := filepath.Join(dotCodexFolder, "config.toml")
			projectValues, exists, err := loadConfigFileIfExists(path)
			if err != nil {
				return nil, err
			}
			if exists {
				resolveProjectRelativeConfigValues(projectValues, dotCodexFolder)
				sanitizeProjectConfigValues(projectValues, brokerState, trustedProviderEnvKeys)
			}
			layers = append(layers, Layer{
				Name: LayerSource{
					Type:                LayerSourceProject,
					File:                path,
					DotCodexFolder:      dotCodexFolder,
					HooksDotCodexFolder: ProjectHooksDotCodexFolder(cwd, dotCodexFolder),
				},
				Version: configVersion(projectValues),
				Config:  cloneMap(projectValues),
			})
		}
	}
	layers = append(layers, managedLayers...)
	return layers, nil
}

// userLayersValue merges user layers low to high for project-trust discovery.
func userLayersValue(layers []Layer) map[string]any {
	values := map[string]any{}
	for _, layer := range layers {
		if layer.Config == nil {
			continue
		}
		if table, ok := layer.Config.(map[string]any); ok {
			mergeConfigMaps(values, cloneMap(table))
		}
	}
	return values
}

// packagedDefaultsLayerForRead returns the explicit packaged-defaults layer
// when one was installed via SetPackagedDefaultsLayer; otherwise it returns
// the embedded packaged defaults, which are always installed as the
// lowest-precedence layer (Rust #38179).
func (s *ConfigService) packagedDefaultsLayerForRead() *Layer {
	s.mu.Lock()
	explicit := cloneLayerPtr(s.packagedDefaultsLayer)
	s.mu.Unlock()
	if explicit != nil {
		return explicit
	}
	values, err := embeddedDefaultsValues()
	if err != nil {
		return nil
	}
	file := ""
	if exe, err := os.Executable(); err == nil {
		file = exe
	}
	return &Layer{
		Name:    LayerSource{Type: LayerSourcePackagedDefaults, File: file},
		Version: configVersion(values),
		Config:  cloneMap(values),
	}
}

// rpcLayers filters the packaged-defaults layer out of the config RPC layer
// list (Rust #38179): packaged defaults contribute to the effective config but
// are not surfaced as a layer or origin.
func rpcLayers(layers []Layer) []Layer {
	out := make([]Layer, 0, len(layers))
	for i := range layers {
		if layers[i].Name.Type == LayerSourcePackagedDefaults {
			continue
		}
		out = append(out, layers[i])
	}
	return out
}

func (s *ConfigService) managedLayersForRead() []Layer {
	s.mu.Lock()
	managed := cloneLayers(s.managedLayers)
	s.mu.Unlock()
	sort.SliceStable(managed, func(i int, j int) bool {
		return managed[i].Name.Precedence() < managed[j].Name.Precedence()
	})
	return managed
}

func mergeConfigLayers(layers []Layer) (map[string]any, map[string]LayerMetadata) {
	values := map[string]any{}
	origins := map[string]LayerMetadata{}
	for i := range layers {
		layerValues, ok := layers[i].Config.(map[string]any)
		if !ok {
			continue
		}
		layerValues = cloneMap(layerValues)
		// Rust #61211/#61915: project settings and packaged defaults never
		// contribute a statusline provider, and an invalid selection from a
		// provider-capable layer becomes "default" in effective values while the
		// stored layer keeps the configured choice.
		layerValues = effectiveStatusLineLayerValues(layers[i].Name, layerValues)
		// Mirrors Rust merge_toml_values (config/src/merge.rs): the RPC-visible
		// effective config uses the same normalization/structured-feature merge
		// as the loader, including credential-provider source displacement
		// (#44241).
		mergeConfigMaps(values, layerValues)
		// Packaged defaults contribute to the effective config but stay out of
		// origin metadata (Rust #38179).
		if layers[i].Name.Type == LayerSourcePackagedDefaults {
			continue
		}
		fillOrigins("", layerValues, LayerMetadata{Name: layers[i].Name, Version: layers[i].Version}, origins)
	}
	pruneDisplacedCredentialProviderOrigins(values, origins)
	if mergePluginApps(values) {
		projectPluginAppsOrigins(values, origins)
	}
	return values, origins
}

// pruneDisplacedCredentialProviderOrigins mirrors #44241: a provider removed by
// a higher-priority provider's overlapping source ownership must not appear in
// the config origins.
func pruneDisplacedCredentialProviderOrigins(values map[string]any, origins map[string]LayerMetadata) {
	if len(origins) == 0 {
		return
	}
	credentials, _ := getAtPath(values, []string{"features", "network_proxy", "credentials"}).(map[string]any)
	const prefix = "features.network_proxy.credentials."
	for path := range origins {
		rest, ok := strings.CutPrefix(path, prefix)
		if !ok {
			continue
		}
		id := rest
		if index := strings.Index(rest, "."); index >= 0 {
			id = rest[:index]
		}
		if _, present := credentials[id]; !present {
			delete(origins, path)
		}
	}
}

func cloneLayers(layers []Layer) []Layer {
	if layers == nil {
		return nil
	}
	out := make([]Layer, len(layers))
	for i := range layers {
		out[i] = cloneLayer(&layers[i])
	}
	return out
}

func cloneLayerPtr(layer *Layer) *Layer {
	if layer == nil {
		return nil
	}
	cloned := cloneLayer(layer)
	return &cloned
}

func cloneLayer(layer *Layer) Layer {
	cloned := *layer
	if configMap, ok := layer.Config.(map[string]any); ok {
		cloned.Config = cloneMap(configMap)
	}
	if layer.DisabledReason != nil {
		value := *layer.DisabledReason
		cloned.DisabledReason = &value
	}
	return cloned
}

func (s *ConfigService) currentProfile() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.profile
}

func (s *ConfigService) currentUserConfigPath() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userConfig != "" {
		return s.userConfig, nil
	}
	if s.profile != "" {
		path, err := ResolveProfileConfigPath(s.codexHome, s.profile)
		if err != nil {
			return "", err
		}
		return path, nil
	}
	return ConfigPath(s.codexHome), nil
}

func (s *ConfigService) Requirements() *ConfigRequirementsReadResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Rust's app-server config_processor answers `Some(true)` unconditionally
	// (#51253): the server enforces Fast and Ultra Fast policies independently.
	supportsIndependentSpeedModes := true
	return &ConfigRequirementsReadResponse{
		SupportsIndependentSpeedModes: &supportsIndependentSpeedModes,
		Requirements:                  cloneRequirements(s.requirements),
	}
}

func (s *ConfigService) DetectExternalAgentConfig(params *ExternalAgentConfigDetectParams) *ExternalAgentConfigDetectResponse {
	if params == nil {
		params = &ExternalAgentConfigDetectParams{}
	}
	migrationSource := normalizeExternalMigrationSource(params.MigrationSource)
	skillMode := externalSkillImportModeForSource(params.MigrationSource)
	items := make([]ExternalAgentConfigMigrationItem, 0, len(params.CWDs)+1)
	if params.IncludeHome {
		if migrationSource == externalMigrationSourceCursor {
			items = append(items, s.detectExternalCursorMigrations(externalMigrationScope{})...)
		} else {
			items = append(items, s.detectExternalCoreMigrations(externalMigrationScope{}, skillMode)...)
		}
		if item, ok := s.detectExternalSessionMigrationForSource(migrationSource, params); ok {
			items = append(items, item)
		}
	}
	for _, cwd := range params.CWDs {
		root := externalRepoRoot(cwd)
		if root == "" {
			continue
		}
		if migrationSource == externalMigrationSourceCursor {
			items = append(items, s.detectExternalCursorMigrations(externalMigrationScope{repoRoot: root})...)
		} else {
			items = append(items, s.detectExternalCoreMigrations(externalMigrationScope{repoRoot: root}, skillMode)...)
		}
	}
	if params.IncludeHome {
		if migrationSource == externalMigrationSourceClaude {
			if item, ok := s.detectExternalMemoryMigration(params.CWDs); ok {
				items = append(items, item)
			}
		}
	}
	return &ExternalAgentConfigDetectResponse{
		Items:      items,
		Connectors: s.DetectExternalSessionConnectors(params.MigrationSource, externalMigrationItemSessions(items)),
	}
}

// externalMigrationItemSessions flattens the session migrations carried by the
// detect items, keeping only paths that still exist (Rust filters
// `session.path.is_file()` before connector detection).
func externalMigrationItemSessions(items []ExternalAgentConfigMigrationItem) []SessionMigration {
	var sessions []SessionMigration
	for _, item := range items {
		if item.Details == nil {
			continue
		}
		for _, session := range item.Details.Sessions {
			if strings.TrimSpace(session.Path) == "" {
				continue
			}
			if _, err := os.Stat(session.Path); err != nil {
				continue
			}
			sessions = append(sessions, session)
		}
	}
	return sessions
}

// RecordDetectedExternalSessionConnectors persists the connector names
// attributed to the detected sessions (Rust's detect handler recording
// detected_connector_records) so a later connector-candidates read can report
// them.
func (s *ConfigService) RecordDetectedExternalSessionConnectors(params *ExternalAgentConfigDetectParams, items []ExternalAgentConfigMigrationItem) error {
	if s == nil {
		return nil
	}
	migrationSource := (*string)(nil)
	if params != nil {
		migrationSource = params.MigrationSource
	}
	sessions := externalMigrationItemSessions(items)
	if len(sessions) == 0 {
		return nil
	}
	return RecordDetectedExternalSessionConnectors(s.codexHome, s.DetectExternalSessionConnectorNamesBySourcePath(migrationSource, sessions))
}

func (s *ConfigService) ImportExternalAgentConfig(params *ExternalAgentConfigImportParams) (*ExternalAgentConfigImportResponse, *ExternalAgentConfigImportCompletedNotification) {
	return s.ImportExternalAgentConfigWithResults(params, nil)
}

func (s *ConfigService) ImportExternalAgentConfigWithResults(params *ExternalAgentConfigImportParams, additional []ExternalAgentConfigImportTypeResult) (*ExternalAgentConfigImportResponse, *ExternalAgentConfigImportCompletedNotification) {
	response, typeResults := s.StartExternalAgentConfigImport(params, false)
	typeResults = append(typeResults, additional...)
	return response, s.CompleteExternalAgentConfigImport(response.ImportID, params, typeResults)
}

// StartExternalAgentConfigImport reserves a stable import ID and applies the
// migration items that must finish before the app-server response is sent.
func (s *ConfigService) StartExternalAgentConfigImport(params *ExternalAgentConfigImportParams, deferPlugins bool) (*ExternalAgentConfigImportResponse, []ExternalAgentConfigImportTypeResult) {
	if params == nil {
		params = &ExternalAgentConfigImportParams{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	importID := s.nextExternalAgentImportIDLocked()
	var typeResults []ExternalAgentConfigImportTypeResult
	if _, validation := ValidatePendingSessionImports(params.MigrationItems); validation != nil && len(validation.Failures) > 0 {
		typeResults = append(typeResults, *validation)
	}
	typeResults = append(typeResults, s.importExternalAgentConfigItemsLocked(params, deferPlugins)...)
	return &ExternalAgentConfigImportResponse{ImportID: importID}, typeResults
}

// ImportExternalAgentConfigItems processes a deferred subset without reserving
// another import ID or recording a second history entry.
func (s *ConfigService) ImportExternalAgentConfigItems(params *ExternalAgentConfigImportParams) []ExternalAgentConfigImportTypeResult {
	if params == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.importExternalAgentConfigItemsLocked(params, false)
}

func (s *ConfigService) importExternalAgentConfigItemsLocked(params *ExternalAgentConfigImportParams, deferPlugins bool) []ExternalAgentConfigImportTypeResult {
	migrationSource := normalizeExternalMigrationSource(params.MigrationSource)
	skillMode := externalSkillImportModeForSource(params.MigrationSource)
	var typeResults []ExternalAgentConfigImportTypeResult
	for i := range params.MigrationItems {
		item := params.MigrationItems[i]
		if item.ItemType == MigrationSessions || deferPlugins && item.ItemType == MigrationPlugins {
			continue
		}
		if item.ItemType == MigrationMemory {
			result := s.importExternalMemory(&item, params.Source)
			typeResults = append(typeResults, result)
			continue
		}
		if migrationSource == externalMigrationSourceCursor {
			result := s.importExternalCursorMigration(item)
			typeResults = append(typeResults, result)
			continue
		}
		if item.ItemType == MigrationConfig || item.ItemType == MigrationSkills || item.ItemType == MigrationAgentsMD {
			result := s.importExternalCoreMigration(item, skillMode)
			typeResults = append(typeResults, result)
			continue
		}
		if item.ItemType == MigrationMCPServerConfig || item.ItemType == MigrationCommands || item.ItemType == MigrationSubagents {
			result := s.importExternalToolsMigration(item)
			typeResults = append(typeResults, result)
			continue
		}
		if item.ItemType == MigrationHooks {
			result := s.importExternalHooksMigration(item)
			typeResults = append(typeResults, result)
			continue
		}
		if item.ItemType == MigrationPlugins {
			result := s.importExternalPluginsMigration(item)
			typeResults = append(typeResults, result)
			continue
		}
		itemSuccesses := ExternalAgentImportSuccessesForItem(&item, params.Source)
		typeResults = append(typeResults, ExternalAgentConfigImportTypeResult{
			ItemType:  item.ItemType,
			Successes: itemSuccesses,
			Failures:  []ExternalAgentConfigImportItemTypeFailure{},
		})
	}
	return typeResults
}

func (s *ConfigService) CompleteExternalAgentConfigImport(importID string, params *ExternalAgentConfigImportParams, typeResults []ExternalAgentConfigImportTypeResult) *ExternalAgentConfigImportCompletedNotification {
	if params == nil {
		params = &ExternalAgentConfigImportParams{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	notification := BuildExternalAgentImportResult(importID, typeResults)
	history := ExternalAgentConfigImportHistory{
		ImportID:      importID,
		ProviderID:    cloneStringPtr(params.ProviderID),
		CompletedAtMS: s.now().UTC().UnixMilli(),
		Successes:     collectImportSuccesses(notification.ItemTypeResults),
		Failures:      collectImportFailures(notification.ItemTypeResults),
	}
	s.importHistory = append(s.importHistory, history)
	return notification
}

func (s *ConfigService) nextExternalAgentImportIDLocked() string {
	if s.nextImportID <= len(s.importHistory) {
		s.nextImportID = len(s.importHistory) + 1
	}
	importID := fmt.Sprintf("import-%d", s.nextImportID)
	s.nextImportID++
	return importID
}

func (s *ConfigService) ImportHistories() *ExternalAgentConfigImportHistoriesReadResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ExternalAgentConfigImportHistory, len(s.importHistory))
	for i := range s.importHistory {
		out[i] = cloneImportHistory(&s.importHistory[i])
	}
	return &ExternalAgentConfigImportHistoriesReadResponse{
		Data:       out,
		Connectors: ImportedConnectorCandidates(s.codexHome),
	}
}

func (s *ConfigService) RecordExternalAgentImportHistory(params *ExternalAgentConfigImportHistoryRecordParams) *ExternalAgentConfigImportHistoryRecordResponse {
	if params == nil {
		params = &ExternalAgentConfigImportHistoryRecordParams{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	importID := s.nextExternalAgentImportIDLocked()
	providerID := strings.TrimSpace(params.ProviderID)
	history := ExternalAgentConfigImportHistory{
		ImportID:      importID,
		ProviderID:    stringPtrIfNotEmpty(providerID),
		CompletedAtMS: s.now().UTC().UnixMilli(),
		Successes:     collectImportHistoryRecordSuccesses(params.ItemTypeResults),
		Failures:      collectImportHistoryRecordFailures(params.ItemTypeResults),
	}
	s.importHistory = append(s.importHistory, history)
	return &ExternalAgentConfigImportHistoryRecordResponse{ImportID: importID}
}

func applyEdit(root map[string]any, edit *ConfigEdit) {
	strategy := edit.MergeStrategy
	if strategy == "" {
		strategy = MergeReplace
	}
	parts := splitKeyPath(edit.KeyPath)
	if edit.Value == nil {
		deleteAtPath(root, parts)
		return
	}
	value := edit.Value
	// Mirrors Rust ConfigDocument::apply (core/config/edit.rs): writing a
	// boolean toggle to an existing structured feature table stores it in the
	// feature's toggle field instead of replacing the table, preserving nested
	// configuration such as `features.sleep_tool.mode` (#41243) or
	// `features.send_message_to_user_async.subagents` (#63069).
	if feature, structured := structuredFeatureName(parts); structured {
		toggleField := featureflags.ToggleField(feature)
		switch typed := value.(type) {
		case bool:
			if _, isTable := getAtPath(root, parts).(map[string]any); isTable {
				parts = append(parts, toggleField)
			}
		case map[string]any:
			if len(typed) == 1 {
				if toggleValue, ok := typed[toggleField]; ok {
					parts = append(parts, toggleField)
					value = toggleValue
				}
			}
		}
	}
	if strategy == MergeUpsert {
		existing, ok := getAtPath(root, parts).(map[string]any)
		incoming, incomingOK := edit.Value.(map[string]any)
		if ok && incomingOK {
			merged := cloneMap(existing)
			cloudConfigMergeMap(merged, cloneMap(incoming))
			setAtPath(root, parts, merged)
			return
		}
	}
	setAtPath(root, parts, value)
}

func deleteAtPath(root map[string]any, parts []string) bool {
	if root == nil || len(parts) == 0 {
		return len(root) == 0
	}
	if len(parts) == 1 {
		delete(root, parts[0])
		return len(root) == 0
	}
	next, ok := root[parts[0]].(map[string]any)
	if !ok {
		return len(root) == 0
	}
	if deleteAtPath(next, parts[1:]) {
		delete(root, parts[0])
	}
	return len(root) == 0
}

func applySkillConfigEdit(root map[string]any, params *SkillConfigWriteParams) bool {
	if root == nil || params == nil {
		return false
	}
	selector := skillConfigEditSelector(params)
	if selector == nil {
		return false
	}
	skills, ok := root["skills"].(map[string]any)
	if !ok {
		if params.Enabled {
			return false
		}
		skills = map[string]any{}
		root["skills"] = skills
	}
	entries := skillConfigTables(skills["config"])
	index := -1
	for i := range entries {
		if skillConfigTableMatchesSelector(entries[i], selector) {
			index = i
			break
		}
	}

	mutated := false
	if params.Enabled {
		if index >= 0 {
			entries = append(entries[:index], entries[index+1:]...)
			mutated = true
		}
	} else {
		entry := map[string]any{"enabled": false}
		if selector.Name != "" {
			entry["name"] = selector.Name
		} else {
			entry["path"] = selector.Path
		}
		if index >= 0 {
			if !valuesEqual(entries[index], entry) {
				entries[index] = entry
				mutated = true
			}
		} else {
			entries = append(entries, entry)
			mutated = true
		}
	}

	if len(entries) == 0 {
		delete(skills, "config")
		if len(skills) == 0 {
			delete(root, "skills")
		}
		return mutated
	}
	skills["config"] = entries
	return mutated
}

type skillConfigSelector struct {
	Name string
	Path string
}

func skillConfigEditSelector(params *SkillConfigWriteParams) *skillConfigSelector {
	if params == nil {
		return nil
	}
	name := strings.TrimSpace(params.Name)
	path := strings.TrimSpace(params.Path)
	switch {
	case name != "" && path == "":
		return &skillConfigSelector{Name: name}
	case path != "" && name == "":
		return &skillConfigSelector{Path: normalizeSkillConfigPath(path)}
	default:
		return nil
	}
}

func skillConfigTableMatchesSelector(table map[string]any, selector *skillConfigSelector) bool {
	if table == nil || selector == nil {
		return false
	}
	name, hasName := table["name"].(string)
	path, hasPath := table["path"].(string)
	name = strings.TrimSpace(name)
	path = strings.TrimSpace(path)
	if selector.Name != "" {
		return hasName && !hasPath && name == selector.Name
	}
	if selector.Path != "" {
		return hasPath && !hasName && normalizeSkillConfigPath(path) == selector.Path
	}
	return false
}

func skillConfigTables(value any) []map[string]any {
	switch v := value.(type) {
	case []map[string]any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			out = append(out, cloneMap(item))
		}
		return out
	default:
		return nil
	}
}

func normalizeSkillConfigPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	} else if absolute, absErr := filepath.Abs(path); absErr == nil {
		path = absolute
	}
	return filepath.Clean(path)
}

// validateCredentialProviderWriteResult mirrors Rust #44241's write validation:
// a write that leaves a complete credential provider under
// features.network_proxy.credentials must pass the credential broker's compile
// rules before anything is persisted. Incomplete drafts and explicit deletions
// are allowed, and validation runs on the merged result so a partial upsert of
// an existing provider is still checked.
func validateCredentialProviderWriteResult(values map[string]any, keyPath string) error {
	parts := splitKeyPath(keyPath)
	if len(parts) < 3 || parts[0] != "features" || parts[1] != "network_proxy" || parts[2] != "credentials" {
		return nil
	}
	switch {
	case len(parts) == 3:
		table, ok := getAtPath(values, parts).(map[string]any)
		if !ok {
			return nil
		}
		for id, raw := range table {
			provider, ok := raw.(map[string]any)
			if !ok || !credentialProviderDefinitionComplete(provider) {
				continue
			}
			if _, err := network.ParseCredentialProviderConfigs(map[string]any{id: provider}); err != nil {
				return configWriteErrorf(ConfigWriteValidation, "%s", err.Error())
			}
		}
	case len(parts) >= 4:
		providerPath := parts[:4]
		provider, ok := getAtPath(values, providerPath).(map[string]any)
		if !ok {
			// Explicit deletion (or a non-table draft) is allowed.
			return nil
		}
		if !credentialProviderDefinitionComplete(provider) {
			return nil
		}
		if _, err := network.ParseCredentialProviderConfigs(map[string]any{providerPath[3]: provider}); err != nil {
			return configWriteErrorf(ConfigWriteValidation, "%s", err.Error())
		}
	}
	return nil
}

// credentialProviderDefinitionComplete reports whether a provider table carries
// every field the compile rules require, i.e. it is no longer an incomplete
// draft. Drafts are intentionally not validated.
func credentialProviderDefinitionComplete(provider map[string]any) bool {
	if len(stringSliceFromAny(provider["env"])) == 0 {
		return false
	}
	if len(stringSliceFromAny(provider["patterns"])) == 0 {
		return false
	}
	if len(stringSliceFromAny(provider["url_prefixes"])) == 0 && strings.TrimSpace(anyStringValue(provider["url_prefix_from_env"])) == "" {
		return false
	}
	if len(stringSliceFromAny(provider["auth"])) == 0 {
		return false
	}
	return true
}

func anyStringValue(value any) string {
	text, _ := value.(string)
	return text
}

// credentialProviderBatch mirrors Rust's CredentialProviderEdits (#44241) for a
// config write batch: provider definitions are snapshotted so an ordered batch
// can restore a displaced provider before a later source upsert, and each edit
// reconciles source ownership with the same displacement rule as the config
// merge.
type credentialProviderBatch struct {
	definitions map[string]any
}

func newCredentialProviderBatch(values map[string]any) *credentialProviderBatch {
	table, _ := getAtPath(values, []string{"features", "network_proxy", "credentials"}).(map[string]any)
	if table == nil {
		return &credentialProviderBatch{}
	}
	return &credentialProviderBatch{definitions: cloneMap(table)}
}

// prepareEdit restores a provider's snapshotted definition before an Upsert that
// re-declares its `env` source, so a partial update of a provider displaced
// earlier in the batch keeps its inherited settings (patterns, prefixes, auth).
func (b *credentialProviderBatch) prepareEdit(values map[string]any, edit *ConfigEdit) {
	if b == nil || len(b.definitions) == 0 || edit == nil {
		return
	}
	strategy := edit.MergeStrategy
	if strategy == "" {
		strategy = MergeReplace
	}
	if strategy != MergeUpsert {
		return
	}
	_, overlay := credentialProviderEditOverlay(edit)
	table, _ := getAtPath(values, []string{"features", "network_proxy", "credentials"}).(map[string]any)
	if table == nil {
		return
	}
	for id, rawOverlay := range overlay {
		overlayProvider, ok := rawOverlay.(map[string]any)
		if !ok || overlayProvider["env"] == nil {
			continue
		}
		original, ok := b.definitions[id].(map[string]any)
		if !ok {
			continue
		}
		current, _ := table[id].(map[string]any)
		if reflect.DeepEqual(normalizeJSONValue(current), normalizeJSONValue(original)) {
			continue
		}
		table[id] = cloneMap(original)
	}
}

// reconcileAfterEdit applies credential source displacement to the file's
// provider table after an edit, using the overlay's `env` (or the provider's
// current value) as the owning sources.
func (b *credentialProviderBatch) reconcileAfterEdit(values map[string]any, edit *ConfigEdit) {
	if edit == nil {
		return
	}
	_, overlay := credentialProviderEditOverlay(edit)
	if len(overlay) == 0 {
		return
	}
	table, _ := getAtPath(values, []string{"features", "network_proxy", "credentials"}).(map[string]any)
	if table == nil {
		return
	}
	resolved := map[string]any{}
	for id, rawOverlay := range overlay {
		overlayProvider, ok := rawOverlay.(map[string]any)
		if ok && overlayProvider["env"] != nil {
			resolved[id] = overlayProvider
			continue
		}
		if current, ok := table[id]; ok {
			resolved[id] = current
		}
	}
	if len(resolved) == 0 {
		return
	}
	displaceCredentialProvidersBySource(table, resolved)
}

// credentialProviderEditOverlay returns the provider ids an edit touches and a
// sparse provider overlay for the edit (mirroring Rust sparse_overlay for the
// credentials path). It returns an empty overlay for edits outside
// features.network_proxy.credentials.
func credentialProviderEditOverlay(edit *ConfigEdit) ([]string, map[string]any) {
	if edit == nil {
		return nil, nil
	}
	parts := splitKeyPath(edit.KeyPath)
	if len(parts) < 3 || parts[0] != "features" || parts[1] != "network_proxy" || parts[2] != "credentials" {
		return nil, nil
	}
	if edit.Value == nil {
		return nil, nil
	}
	if len(parts) == 3 {
		table, ok := edit.Value.(map[string]any)
		if !ok {
			return nil, nil
		}
		return parts, cloneMap(table)
	}
	var value any = edit.Value
	for index := len(parts) - 1; index > 3; index-- {
		value = map[string]any{parts[index]: value}
	}
	return parts, map[string]any{parts[3]: value}
}

func validateWritableKeyPath(keyPath string, value any) error {
	if value == nil {
		return nil
	}
	parts := splitKeyPath(keyPath)
	if len(parts) == 0 {
		return fmt.Errorf("%w: keyPath is required", ErrInvalidConfigRequest)
	}
	switch parts[0] {
	case "profile":
		if len(parts) == 1 {
			return configWriteErrorf(ConfigWriteValidation, "`profile` is a legacy config selector and can no longer be written; use `--profile <name>` with `<name>.config.toml` instead")
		}
	case "profiles":
		return configWriteErrorf(ConfigWriteValidation, "`profiles` contains legacy config profile tables and can no longer be written; use `--profile <name>` with `<name>.config.toml` instead")
	case "approval_policy":
		if text, ok := value.(string); ok && strings.EqualFold(strings.TrimSpace(text), "untrusted") {
			return configWriteErrorf(ConfigWriteValidation, `approval_policy = "untrusted" is no longer supported; remove this setting`)
		}
	}
	return nil
}

func splitKeyPath(path string) []string {
	parts := splitDottedPathRespectingQuotes(path)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.Trim(strings.TrimSpace(part), `"'`)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func getAtPath(root any, parts []string) any {
	var current any = root
	for _, part := range parts {
		values, _, _, ok := tableView(current)
		if !ok {
			return nil
		}
		current = values[part]
	}
	return current
}

func valueAtPath(root map[string]any, keyPath string) (any, bool) {
	parts := splitKeyPath(keyPath)
	if len(parts) == 0 {
		return nil, false
	}
	value := getAtPath(root, parts)
	return value, value != nil
}

func valuesEqual(left any, right any) bool {
	return reflect.DeepEqual(normalizeJSONValue(left), normalizeJSONValue(right))
}

func setAtPath(root map[string]any, parts []string, value any) {
	if len(parts) == 0 {
		return
	}
	current := root
	for _, part := range parts[:len(parts)-1] {
		next, ok := current[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			current[part] = next
		}
		current = next
	}
	current[parts[len(parts)-1]] = normalizeJSONValue(value)
}

func normalizeJSONValue(value any) any {
	switch v := value.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i
		}
		if f, err := v.Float64(); err == nil {
			return f
		}
	case int:
		return int64(v)
	case int8:
		return int64(v)
	case int16:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case uint:
		return uint64(v)
	case uint8:
		return uint64(v)
	case uint16:
		return uint64(v)
	case uint32:
		return uint64(v)
	case uint64:
		return v
	case float32:
		floatValue := float64(v)
		if floatValue == float64(int64(floatValue)) {
			return int64(floatValue)
		}
		return floatValue
	case float64:
		if v == float64(int64(v)) {
			return int64(v)
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			out[key] = normalizeJSONValue(value)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = normalizeJSONValue(v[i])
		}
		return out
	}
	return value
}

func applySupportedFeatureEnablement(values map[string]any) {
	if values == nil {
		return
	}
	featuresValue, ok := values["features"].(map[string]any)
	if !ok {
		featuresValue = map[string]any{}
		values["features"] = featuresValue
	}
	defaults := defaultSupportedFeatureEnablement()
	for _, key := range supportedExperimentalFeatureEnablement {
		if _, exists := featuresValue[key]; exists {
			continue
		}
		featuresValue[key] = defaults[key]
	}
}

func defaultSupportedFeatureEnablement() map[string]bool {
	return map[string]bool{
		"auth_elicitation":       false,
		"memories":               false,
		"mentions_v2":            true,
		"remote_control":         false,
		"remote_plugin":          true,
		"tool_suggest":           true,
		"truncate_mcp_arguments": true,
	}
}

func fillOrigins(prefix string, values map[string]any, origin LayerMetadata, out map[string]LayerMetadata) {
	for key, value := range values {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		out[path] = origin
		fillOriginChildren(path, value, origin, out)
	}
}

func fillOriginChildren(prefix string, value any, origin LayerMetadata, out map[string]LayerMetadata) {
	switch typed := value.(type) {
	case map[string]any:
		fillOrigins(prefix, typed, origin, out)
	case []any:
		for index, item := range typed {
			path := fmt.Sprintf("%s.%d", prefix, index)
			out[path] = origin
			fillOriginChildren(path, item, origin, out)
		}
	}
}

// OrderedTable is a config table whose keys keep the order they were set in, so
// a write renders it the way toml_edit renders an edited document instead of
// sorting the keys. An implicit table has no header of its own: Rust inserts
// `mcp_servers` as an implicit table (core/config/edit.rs replace_mcp_servers),
// so only the per-server tables reach the file.
type OrderedTable struct {
	Keys     []string
	Values   map[string]any
	Implicit bool
}

func NewOrderedTable() *OrderedTable {
	return &OrderedTable{Values: map[string]any{}}
}

func (t *OrderedTable) Set(key string, value any) *OrderedTable {
	if t == nil {
		return t
	}
	if t.Values == nil {
		t.Values = map[string]any{}
	}
	if _, exists := t.Values[key]; !exists {
		t.Keys = append(t.Keys, key)
	}
	t.Values[key] = value
	return t
}

// MarshalJSON keeps the config fingerprint and the JSON views independent of the
// rendering order, like the plain maps they replace.
func (t *OrderedTable) MarshalJSON() ([]byte, error) {
	if t == nil {
		return []byte("null"), nil
	}
	return json.Marshal(t.Values)
}

// tableView resolves plain maps and ordered tables into the key order the
// writer should follow, and reports whether the table hides its own header.
func tableView(value any) (map[string]any, []string, bool, bool) {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return typed, keys, false, true
	case *OrderedTable:
		if typed == nil {
			return nil, nil, false, false
		}
		keys := make([]string, 0, len(typed.Values))
		for _, key := range typed.Keys {
			if _, ok := typed.Values[key]; ok {
				keys = append(keys, key)
			}
		}
		return typed.Values, keys, typed.Implicit, true
	default:
		return nil, nil, false, false
	}
}

// readConfigDocumentText returns the config document as written on disk so a
// write can keep the top-level key order it already had. A missing file simply
// yields no order.
func readConfigDocumentText(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(stripUTF8BOM(data))
}

// orderedConfigValues wraps the top-level config table so renderTOML follows the
// order the document already used and appends new keys at the end, like
// toml_edit editing a document in place (core/config/edit.rs). An empty order
// keeps the sorted rendering.
func orderedConfigValues(values map[string]any, order []string) any {
	if len(order) == 0 || len(values) == 0 {
		return values
	}
	ordered := NewOrderedTable()
	seen := make(map[string]bool, len(values))
	for _, key := range order {
		if seen[key] {
			continue
		}
		value, ok := values[key]
		if !ok {
			continue
		}
		seen[key] = true
		ordered.Set(key, value)
	}
	rest := make([]string, 0, len(values))
	for key := range values {
		if !seen[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	for _, key := range rest {
		ordered.Set(key, values[key])
	}
	return ordered
}

// tomlDocumentTopLevelOrder lists the document's top-level keys in
// first-appearance order: root key-value lines before the first table header
// and table headers, both in the order the file declares them.
func tomlDocumentTopLevelOrder(text string) []string {
	if text == "" {
		return nil
	}
	var order []string
	seen := map[string]bool{}
	claim := func(key string) {
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		order = append(order, key)
	}
	inTable := false
	multi := ""
	depth := 0
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if multi != "" {
			if strings.Contains(line, multi) {
				multi = ""
			}
			continue
		}
		if depth > 0 {
			depth += strings.Count(line, "[") - strings.Count(line, "]")
			if depth < 0 {
				depth = 0
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[[") {
			inTable = true
			claim(tomlTableHeaderKey(line, "[[", "]]"))
			continue
		}
		if strings.HasPrefix(line, "[") {
			inTable = true
			claim(tomlTableHeaderKey(line, "[", "]"))
			continue
		}
		equals := strings.Index(line, "=")
		if equals <= 0 {
			continue
		}
		if !inTable {
			claim(tomlUnquoteKey(strings.TrimSpace(line[:equals])))
		}
		multi, depth = tomlValueContinuation(line[equals+1:])
	}
	return order
}

// tomlTableHeaderKey reads the first key of a table header, dropping any nested
// path, so `[mcp_servers.alpha.env]` reports `mcp_servers`.
func tomlTableHeaderKey(line string, open string, close string) string {
	body := strings.TrimPrefix(line, open)
	if end := strings.Index(body, close); end >= 0 {
		body = body[:end]
	}
	return tomlUnquoteKey(strings.TrimSpace(body))
}

// tomlUnquoteKey returns the first dotted segment of a TOML key, unquoted.
func tomlUnquoteKey(key string) string {
	if strings.HasPrefix(key, "\"") {
		if end := strings.Index(key[1:], "\""); end >= 0 {
			return key[1 : 1+end]
		}
		return ""
	}
	if idx := strings.Index(key, "."); idx >= 0 {
		key = key[:idx]
	}
	return strings.TrimSpace(key)
}

// tomlValueContinuation reports whether a value keeps the line open: a
// multi-line string delimiter or an unclosed array.
func tomlValueContinuation(value string) (string, int) {
	for _, delimiter := range []string{"\"\"\"", "'''"} {
		if strings.Count(value, delimiter)%2 == 1 {
			return delimiter, 0
		}
	}
	depth := strings.Count(value, "[") - strings.Count(value, "]")
	if depth < 0 {
		depth = 0
	}
	return "", depth
}

func renderTOML(values any) string {
	var builder strings.Builder
	renderScalarSection(&builder, values)
	// Sections render in the order collectSections walks the tables: sorted keys
	// for plain maps and insertion order for OrderedTable, which is what
	// toml_edit keeps for a document that an edit only touched in place.
	for _, section := range collectSections(values, nil) {
		if builder.Len() > 0 && !strings.HasSuffix(builder.String(), "\n\n") {
			builder.WriteByte('\n')
		}
		builder.WriteString("[")
		builder.WriteString(formatTOMLPath(section))
		builder.WriteString("]\n")
		renderScalarSection(&builder, getAtPath(values, section))
	}
	for _, section := range collectArrayTableSections(values, nil) {
		tables, ok := tomlArrayTables(getAtPath(values, section))
		if !ok {
			continue
		}
		for _, table := range tables {
			if builder.Len() > 0 && !strings.HasSuffix(builder.String(), "\n\n") {
				builder.WriteByte('\n')
			}
			builder.WriteString("[[")
			builder.WriteString(formatTOMLPath(section))
			builder.WriteString("]]\n")
			renderScalarSection(&builder, table)
		}
	}
	return builder.String()
}

func renderScalarSection(builder *strings.Builder, table any) {
	values, keys, _, ok := tableView(table)
	if !ok {
		return
	}
	for _, key := range keys {
		value := values[key]
		if _, _, _, nested := tableView(value); nested {
			continue
		}
		if _, nested := tomlArrayTables(value); nested {
			continue
		}
		builder.WriteString(key)
		builder.WriteString(" = ")
		builder.WriteString(formatTOMLValue(value))
		builder.WriteByte('\n')
	}
}

func collectSections(table any, prefix []string) [][]string {
	values, keys, _, ok := tableView(table)
	if !ok {
		return nil
	}
	var sections [][]string
	for _, key := range keys {
		child := values[key]
		if _, _, implicit, nested := tableView(child); nested {
			path := append(append([]string(nil), prefix...), key)
			// toml_edit only writes a header for a table that owns key-values:
			// a table that exists purely to parent sub-tables stays implicit,
			// so `[features.network_proxy]` keeps no `[features]` header.
			if !implicit && hasDirectValues(child) {
				sections = append(sections, path)
			}
			sections = append(sections, collectSections(child, path)...)
		}
	}
	return sections
}

// hasDirectValues reports whether the table holds a key-value of its own, as
// opposed to only nesting other tables.
func hasDirectValues(table any) bool {
	values, keys, _, ok := tableView(table)
	if !ok {
		return false
	}
	for _, key := range keys {
		if _, _, _, nested := tableView(values[key]); nested {
			continue
		}
		if _, arrayTable := tomlArrayTables(values[key]); arrayTable {
			continue
		}
		return true
	}
	return false
}

func collectArrayTableSections(table any, prefix []string) [][]string {
	values, keys, _, ok := tableView(table)
	if !ok {
		return nil
	}
	var sections [][]string
	for _, key := range keys {
		value := values[key]
		path := append(append([]string(nil), prefix...), key)
		if _, ok := tomlArrayTables(value); ok {
			sections = append(sections, path)
			continue
		}
		if _, _, _, nested := tableView(value); nested {
			sections = append(sections, collectArrayTableSections(value, path)...)
		}
	}
	return sections
}

func tomlArrayTables(value any) ([]map[string]any, bool) {
	tables := skillConfigTables(value)
	return tables, len(tables) > 0
}

func formatTOMLPath(parts []string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if isBareTOMLKey(part) {
			out = append(out, part)
			continue
		}
		out = append(out, strconv.Quote(part))
	}
	return strings.Join(out, ".")
}

func isBareTOMLKey(value string) bool {
	if value == "" {
		return false
	}
	for _, ch := range value {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-' {
			continue
		}
		return false
	}
	return true
}

func formatTOMLValue(value any) string {
	switch v := value.(type) {
	case string:
		return strconv.Quote(v)
	case bool:
		if v {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case []string:
		parts := make([]string, len(v))
		for i := range v {
			parts[i] = formatTOMLValue(v[i])
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []any:
		parts := make([]string, len(v))
		for i := range v {
			parts[i] = formatTOMLValue(v[i])
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		return formatTOMLInlineTable(v)
	case map[string]string:
		converted := make(map[string]any, len(v))
		for key, value := range v {
			converted[key] = value
		}
		return formatTOMLInlineTable(converted)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return strconv.Quote(fmt.Sprint(v))
		}
		return strconv.Quote(string(data))
	}
}

func formatTOMLInlineTable(values map[string]any) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, formatTOMLInlineKey(key)+" = "+formatTOMLValue(values[key]))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func formatTOMLInlineKey(value string) string {
	if isBareTOMLKey(value) {
		return value
	}
	return strconv.Quote(value)
}

// configVersion fingerprints the values of one configuration layer. It backs both the
// layer versions reported by config/read and the optimistic-concurrency check on writes
// (Rust ConfigLayerEntry::version, codex-rs/config/src/state.rs), and it is the
// canonical TOML fingerprint of #49295: see VersionForTOML.
func configVersion(values map[string]any) string {
	return VersionForTOML(values)
}

func cloneRequirements(requirements *ConfigRequirements) *ConfigRequirements {
	if requirements == nil {
		return nil
	}
	clone := *requirements
	clone.AllowedApprovalPolicies = cloneSlice(requirements.AllowedApprovalPolicies)
	clone.AllowedApprovalsReviewers = cloneSlice(requirements.AllowedApprovalsReviewers)
	clone.AllowedSandboxModes = cloneSlice(requirements.AllowedSandboxModes)
	clone.AllowedWindowsSandboxImplementations = cloneSlice(requirements.AllowedWindowsSandboxImplementations)
	clone.AllowMXC = cloneBoolPtr(requirements.AllowMXC)
	clone.RequireMXC = cloneBoolPtr(requirements.RequireMXC)
	clone.AllowedPermissionProfiles = cloneBoolMap(requirements.AllowedPermissionProfiles)
	clone.Permissions = cloneMap(requirements.Permissions)
	clone.networkRequirementLayerValues = cloneMap(requirements.networkRequirementLayerValues)
	clone.AllowedWebSearchModes = cloneSlice(requirements.AllowedWebSearchModes)
	clone.FeatureRequirements = cloneBoolMap(requirements.FeatureRequirements)
	clone.DefaultPermissions = cloneStringPtr(requirements.DefaultPermissions)
	clone.AdditionalDeveloperInstructions = cloneStringPtr(requirements.AdditionalDeveloperInstructions)
	clone.GuardianPolicyConfig = cloneStringPtr(requirements.GuardianPolicyConfig)
	clone.GuardianExtraPolicy = cloneStringPtr(requirements.GuardianExtraPolicy)
	clone.Rules = requirements.Rules.Clone()
	clone.AllowManagedHooksOnly = cloneBoolPtr(requirements.AllowManagedHooksOnly)
	clone.AllowBrowserAndComputerUse = cloneBoolPtr(requirements.AllowBrowserAndComputerUse)
	clone.AllowAppshots = cloneBoolPtr(requirements.AllowAppshots)
	clone.AllowRemoteControl = cloneBoolPtr(requirements.AllowRemoteControl)
	clone.AllowLocal = cloneBoolPtr(requirements.AllowLocal)
	clone.ComputerUse = cloneComputerUse(requirements.ComputerUse)
	clone.BrowserUse = cloneBrowserUse(requirements.BrowserUse)
	clone.AutoReview = cloneAutoReview(requirements.AutoReview)
	clone.Hooks = cloneManagedHooks(requirements.Hooks)
	clone.EnforceResidency = cloneResidencyRequirementPtr(requirements.EnforceResidency)
	clone.Application = cloneApplicationRequirements(requirements.Application)
	clone.Network = cloneNetwork(requirements.Network)
	clone.Models = cloneModels(requirements.Models)
	clone.MCPServers = cloneMCPServerRequirements(requirements.MCPServers)
	clone.Plugins = clonePluginRequirements(requirements.Plugins)
	clone.Marketplaces = plugin.CloneMarketplaceRequirements(requirements.Marketplaces)
	clone.Apps = apps.CloneAppsRequirements(requirements.Apps)
	clone.CliAuthCredentialsStore = cloneAuthCredentialsStoreMode(requirements.CliAuthCredentialsStore)
	clone.ChatgptBaseURL = cloneStringPtr(requirements.ChatgptBaseURL)
	clone.ConfigServer = cloneConfigServer(requirements.ConfigServer)
	clone.ModelProvider = cloneStringPtr(requirements.ModelProvider)
	clone.AllowedModelProviders = stringSliceOrNil(requirements.AllowedModelProviders)
	clone.gatewayEnrollment = requirements.gatewayEnrollment
	clone.gatewayExplicitAllowedProviders = requirements.gatewayExplicitAllowedProviders
	clone.gatewayImplicitProviderPin = requirements.gatewayImplicitProviderPin
	clone.ModelProviders = cloneAnyMapOrNil(requirements.ModelProviders)
	clone.SQLiteHome = cloneStringPtr(requirements.SQLiteHome)
	clone.UnsafeEnforceSQLiteJournalMode = cloneBoolPtr(requirements.UnsafeEnforceSQLiteJournalMode)
	clone.LogDir = cloneStringPtr(requirements.LogDir)
	clone.ModelCatalogJSON = cloneStringPtr(requirements.ModelCatalogJSON)
	clone.CheckForUpdateOnStartup = cloneBoolPtr(requirements.CheckForUpdateOnStartup)
	clone.AllowLoginShell = cloneBoolPtr(requirements.AllowLoginShell)
	clone.Feedback = cloneFeedbackRequirements(requirements.Feedback)
	clone.Otel = cloneOtelRequirements(requirements.Otel)
	return &clone
}

func cloneAutoReview(value *AutoReviewRequirements) *AutoReviewRequirements {
	if value == nil {
		return nil
	}
	return &AutoReviewRequirements{
		RequiredOnModels: stringSliceOrNil(value.RequiredOnModels),
		IgnoreRules:      stringSliceOrNil(value.IgnoreRules),
	}
}

func cloneMCPServerRequirements(values map[string]MCPServerRequirement) map[string]MCPServerRequirement {
	if values == nil {
		return nil
	}
	out := make(map[string]MCPServerRequirement, len(values))
	for name, requirement := range values {
		cloned := requirement
		if requirement.Identity != nil {
			identity := *requirement.Identity
			identity.Command = cloneStringPtr(requirement.Identity.Command)
			identity.URL = cloneStringPtr(requirement.Identity.URL)
			cloned.Identity = &identity
		}
		if requirement.Command != nil {
			command := *requirement.Command
			command.Args = append([]MCPServerValueMatcher(nil), requirement.Command.Args...)
			cloned.Command = &command
		}
		if requirement.URL != nil {
			urlMatcher := *requirement.URL
			cloned.URL = &urlMatcher
		}
		out[name] = cloned
	}
	return out
}

func clonePluginRequirements(values map[string]PluginRequirements) map[string]PluginRequirements {
	if values == nil {
		return nil
	}
	out := make(map[string]PluginRequirements, len(values))
	for name, requirement := range values {
		cloned := requirement
		if requirement.MCPServers != nil {
			servers := cloneMCPServerRequirements(*requirement.MCPServers)
			cloned.MCPServers = &servers
		}
		out[name] = cloned
	}
	return out
}

func cloneSlice[T any](values []T) []T {
	if values == nil {
		return nil
	}
	return append([]T{}, values...)
}

func cloneConfigWarnings(warnings []ConfigWarningNotification) []ConfigWarningNotification {
	if warnings == nil {
		return nil
	}
	out := make([]ConfigWarningNotification, len(warnings))
	for i := range warnings {
		out[i] = ConfigWarningNotification{
			Summary: warnings[i].Summary,
			Details: cloneStringPtr(warnings[i].Details),
			Path:    cloneStringPtr(warnings[i].Path),
			Range:   cloneTextRangePtr(warnings[i].Range),
		}
	}
	return out
}

func cloneComputerUse(value *ComputerUseRequirements) *ComputerUseRequirements {
	if value == nil {
		return nil
	}
	return &ComputerUseRequirements{
		AllowLockedComputerUse:  cloneBoolPtr(value.AllowLockedComputerUse),
		AllowPersistentApproval: cloneBoolPtr(value.AllowPersistentApproval),
		DefaultAppAccess:        cloneAllowDenyRequirementPtr(value.DefaultAppAccess),
		Macos:                   cloneComputerUseMacos(value.Macos),
		Windows:                 cloneComputerUseWindows(value.Windows),
	}
}

func cloneBrowserUse(value *BrowserUseRequirements) *BrowserUseRequirements {
	if value == nil {
		return nil
	}
	return &BrowserUseRequirements{
		Extension:                     cloneBrowserUseExtensionRequirements(value.Extension),
		AllowWebmcp:                   cloneBoolPtr(value.AllowWebmcp),
		BypassNetworkSandboxPolicy:    cloneBoolPtr(value.BypassNetworkSandboxPolicy),
		AllowHistoryAccess:            cloneBoolPtr(value.AllowHistoryAccess),
		DisableAutoReview:             cloneBoolPtr(value.DisableAutoReview),
		AllowGlobalPersistentApproval: cloneBoolPtr(value.AllowGlobalPersistentApproval),
		DefaultOriginPolicy:           cloneBrowserUseOriginPolicy(value.DefaultOriginPolicy),
		Origins:                       cloneBrowserUseOriginPolicies(value.Origins),
	}
}

func cloneBrowserUseExtensionRequirements(value *BrowserUseExtensionRequirements) *BrowserUseExtensionRequirements {
	if value == nil {
		return nil
	}
	return &BrowserUseExtensionRequirements{RequestHeaders: cloneRequestHeaders(value.RequestHeaders)}
}

func cloneRequestHeaders(value *[]RequestHeader) *[]RequestHeader {
	if value == nil {
		return nil
	}
	out := append([]RequestHeader(nil), (*value)...)
	return &out
}

func cloneAllowDenyRequirementPtr(value *AllowDenyRequirement) *AllowDenyRequirement {
	if value == nil {
		return nil
	}
	out := *value
	return &out
}

func cloneBrowserUseAccessApprovalLifetimePtr(value *BrowserUseAccessApprovalLifetime) *BrowserUseAccessApprovalLifetime {
	if value == nil {
		return nil
	}
	out := *value
	return &out
}

func cloneBrowserUseOriginPolicy(value *BrowserUseOriginPolicy) *BrowserUseOriginPolicy {
	if value == nil {
		return nil
	}
	return &BrowserUseOriginPolicy{
		Access:                 cloneAllowDenyRequirementPtr(value.Access),
		Downloads:              cloneAllowDenyRequirementPtr(value.Downloads),
		Uploads:                cloneAllowDenyRequirementPtr(value.Uploads),
		FullCDPAccess:          cloneAllowDenyRequirementPtr(value.FullCDPAccess),
		AutoReview:             cloneAllowDenyRequirementPtr(value.AutoReview),
		PersistentApproval:     cloneBoolPtr(value.PersistentApproval),
		AccessApprovalLifetime: cloneBrowserUseAccessApprovalLifetimePtr(value.AccessApprovalLifetime),
	}
}

func cloneBrowserUseOriginPolicies(values map[string]BrowserUseOriginPolicy) map[string]BrowserUseOriginPolicy {
	if values == nil {
		return nil
	}
	out := make(map[string]BrowserUseOriginPolicy, len(values))
	for key, value := range values {
		out[key] = *cloneBrowserUseOriginPolicy(&value)
	}
	return out
}

func cloneComputerUseMacos(value *ComputerUseMacosRequirements) *ComputerUseMacosRequirements {
	if value == nil {
		return nil
	}
	return &ComputerUseMacosRequirements{BundleIDs: cloneAllowDenyMap(value.BundleIDs)}
}

func cloneComputerUseWindows(value *ComputerUseWindowsRequirements) *ComputerUseWindowsRequirements {
	if value == nil {
		return nil
	}
	return &ComputerUseWindowsRequirements{
		Aumids: cloneAllowDenyMap(value.Aumids),
		Exes:   cloneComputerUseWindowsExes(value.Exes),
	}
}

func cloneComputerUseWindowsExes(values []ComputerUseWindowsExeRequirement) []ComputerUseWindowsExeRequirement {
	if values == nil {
		return nil
	}
	out := make([]ComputerUseWindowsExeRequirement, len(values))
	for i, value := range values {
		out[i] = value
		out[i].BinaryName = cloneStringPtr(value.BinaryName)
	}
	return out
}

func cloneAllowDenyMap(values map[string]AllowDenyRequirement) map[string]AllowDenyRequirement {
	if values == nil {
		return nil
	}
	out := make(map[string]AllowDenyRequirement, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func cloneInAppBrowser(value *InAppBrowserRequirements) *InAppBrowserRequirements {
	if value == nil {
		return nil
	}
	return &InAppBrowserRequirements{AllowExternalBrowserSettingsImport: cloneBoolPtr(value.AllowExternalBrowserSettingsImport)}
}

func cloneManagedHooks(value *ManagedHooksRequirements) *ManagedHooksRequirements {
	if value == nil {
		return nil
	}
	return &ManagedHooksRequirements{
		ManagedDir:        cloneStringPtr(value.ManagedDir),
		WindowsManagedDir: cloneStringPtr(value.WindowsManagedDir),
		PreModelRequest:   hookGroupsForJSON(value.PreModelRequest),
		PostModelRequest:  hookGroupsForJSON(value.PostModelRequest),
		PreToolUse:        hookGroupsForJSON(value.PreToolUse),
		PermissionRequest: hookGroupsForJSON(value.PermissionRequest),
		PostToolUse:       hookGroupsForJSON(value.PostToolUse),
		PreCompact:        hookGroupsForJSON(value.PreCompact),
		PostCompact:       hookGroupsForJSON(value.PostCompact),
		SessionStart:      hookGroupsForJSON(value.SessionStart),
		SessionEnd:        hookGroupsForJSON(value.SessionEnd),
		UserPromptSubmit:  hookGroupsForJSON(value.UserPromptSubmit),
		SubagentStart:     hookGroupsForJSON(value.SubagentStart),
		SubagentStop:      hookGroupsForJSON(value.SubagentStop),
		Stop:              hookGroupsForJSON(value.Stop),
		Interrupt:         hookGroupsForJSON(value.Interrupt),
	}
}

func cloneResidencyRequirementPtr(value *ResidencyRequirement) *ResidencyRequirement {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneNetwork(value *NetworkRequirements) *NetworkRequirements {
	if value == nil {
		return nil
	}
	clone := *value
	clone.Enabled = cloneBoolPtr(value.Enabled)
	clone.HTTPPort = cloneUint16Ptr(value.HTTPPort)
	clone.SOCKSPort = cloneUint16Ptr(value.SOCKSPort)
	clone.TransparentTCP = cloneBoolPtr(value.TransparentTCP)
	clone.AllowUpstreamProxy = cloneBoolPtr(value.AllowUpstreamProxy)
	clone.DangerouslyAllowNonLoopbackProxy = cloneBoolPtr(value.DangerouslyAllowNonLoopbackProxy)
	clone.DangerouslyAllowAllUnixSockets = cloneBoolPtr(value.DangerouslyAllowAllUnixSockets)
	clone.Domains = cloneNetworkMap(value.Domains)
	clone.ReviewDomains = stringSliceOrNil(value.ReviewDomains)
	clone.ManagedAllowedDomainsOnly = cloneBoolPtr(value.ManagedAllowedDomainsOnly)
	clone.AllowedDomains = stringSliceOrNil(value.AllowedDomains)
	clone.DeniedDomains = stringSliceOrNil(value.DeniedDomains)
	clone.UnixSockets = cloneNetworkMap(value.UnixSockets)
	clone.AllowUnixSockets = stringSliceOrNil(value.AllowUnixSockets)
	clone.AllowLocalBinding = cloneBoolPtr(value.AllowLocalBinding)
	clone.HeaderInjections = cloneNetworkHeaderInjections(value.HeaderInjections)
	return &clone
}

func cloneNetworkHeaderInjections(values []NetworkHeaderInjection) []NetworkHeaderInjection {
	if values == nil {
		return nil
	}
	out := make([]NetworkHeaderInjection, len(values))
	for i, value := range values {
		headers := map[string]string{}
		for name, header := range value.Headers {
			headers[name] = header
		}
		out[i] = NetworkHeaderInjection{
			Host:         value.Host,
			Methods:      append([]string(nil), value.Methods...),
			PathPrefixes: append([]string(nil), value.PathPrefixes...),
			Headers:      headers,
		}
	}
	return out
}

func cloneApplicationRequirements(value *ApplicationRequirements) *ApplicationRequirements {
	if value == nil {
		return nil
	}
	return &ApplicationRequirements{Network: cloneApplicationNetworkRequirements(value.Network)}
}

func cloneApplicationNetworkRequirements(value *ApplicationNetworkRequirements) *ApplicationNetworkRequirements {
	if value == nil {
		return nil
	}
	return &ApplicationNetworkRequirements{Enabled: value.Enabled, Domains: cloneNetworkMap(value.Domains)}
}

func cloneModels(value *ModelsRequirements) *ModelsRequirements {
	if value == nil {
		return nil
	}
	clone := *value
	clone.NewThread = cloneNewThreadModelDefaults(value.NewThread)
	return &clone
}

func cloneNewThreadModelDefaults(value *NewThreadModelDefaults) *NewThreadModelDefaults {
	if value == nil {
		return nil
	}
	return &NewThreadModelDefaults{
		Model:                cloneStringPtr(value.Model),
		ModelReasoningEffort: cloneStringPtr(value.ModelReasoningEffort),
		ServiceTier:          cloneStringPtr(value.ServiceTier),
	}
}

func cloneMap(values map[string]any) map[string]any {
	if values == nil {
		return map[string]any{}
	}
	cloned := make(map[string]any, len(values))
	for key, value := range values {
		switch typed := value.(type) {
		case map[string]any:
			cloned[key] = cloneMap(typed)
		case []any:
			array := make([]any, len(typed))
			for i := range typed {
				array[i] = normalizeJSONValue(typed[i])
			}
			cloned[key] = array
		default:
			cloned[key] = typed
		}
	}
	return cloned
}

func cloneBoolMap(values map[string]bool) map[string]bool {
	if values == nil {
		return nil
	}
	cloned := make(map[string]bool, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func permissionPoliciesOrNil(values []sandbox.AskForApproval) []sandbox.AskForApproval {
	if values == nil {
		return nil
	}
	out := make([]sandbox.AskForApproval, len(values))
	copy(out, values)
	return out
}

func approvalsReviewersOrNil(values []ApprovalsReviewer) []ApprovalsReviewer {
	if values == nil {
		return nil
	}
	out := make([]ApprovalsReviewer, len(values))
	copy(out, values)
	return out
}

func sandboxModesOrNil(values []sandbox.SandboxMode) []sandbox.SandboxMode {
	if values == nil {
		return nil
	}
	out := make([]sandbox.SandboxMode, len(values))
	copy(out, values)
	return out
}

func windowsSandboxModesOrNil(values []WindowsSandboxSetupMode) []WindowsSandboxSetupMode {
	if values == nil {
		return nil
	}
	out := make([]WindowsSandboxSetupMode, len(values))
	copy(out, values)
	return out
}

func windowsSandboxImplementationsOrNil(values []WindowsSandboxImplementation) []WindowsSandboxImplementation {
	if values == nil {
		return nil
	}
	out := make([]WindowsSandboxImplementation, len(values))
	copy(out, values)
	return out
}

func webSearchModesOrNil(values []WebSearchMode) []WebSearchMode {
	if values == nil {
		return nil
	}
	out := make([]WebSearchMode, len(values))
	copy(out, values)
	return out
}

func stringSliceOrNil(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	copy(out, values)
	return out
}

func forcedLoginMethodsOrNil(values []ForcedLoginMethod) []ForcedLoginMethod {
	if values == nil {
		return nil
	}
	out := make([]ForcedLoginMethod, len(values))
	copy(out, values)
	return out
}

// ProjectRequirementsWithAllowedLoginMethods mirrors Rust's
// map_requirements_to_api: the effective login methods are always reported on
// the requirements the app server returns, and a host with no managed
// requirements still returns a requirements object when the running policy
// restricts login methods (an empty list permits no login method). The
// unrestricted default keeps `requirements: null`.
func ProjectRequirementsWithAllowedLoginMethods(requirements *ConfigRequirements, allowed []ForcedLoginMethod) *ConfigRequirements {
	if requirements == nil {
		if forcedLoginMethodsUnrestricted(allowed) {
			return nil
		}
		requirements = &ConfigRequirements{}
	}
	projected := cloneRequirements(requirements)
	if projected == nil {
		projected = &ConfigRequirements{}
	}
	// A non-nil slice distinguishes "no method is permitted" ([]) from an
	// absent field (null).
	effective := make([]ForcedLoginMethod, len(allowed))
	copy(effective, allowed)
	projected.AllowedLoginMethods = effective
	return projected
}

func forcedLoginMethodsUnrestricted(methods []ForcedLoginMethod) bool {
	return len(methods) == 2 && methods[0] == ForcedLoginMethodAPI && methods[1] == ForcedLoginMethodChatGPT
}

func cloneNetworkMap(values map[string]NetworkPermission) map[string]NetworkPermission {
	if values == nil {
		return nil
	}
	cloned := make(map[string]NetworkPermission, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneUint16Ptr(value *uint16) *uint16 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneUint64Ptr(value *uint64) *uint64 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

// stringPtrEqual compares two optional strings by value.
func stringPtrEqual(left *string, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func cloneAuthCredentialsStoreMode(value *AuthCredentialsStoreMode) *AuthCredentialsStoreMode {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneTextRangePtr(value *TextRange) *TextRange {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneNamedMigrations(values []NamedMigration) []NamedMigration {
	out := make([]NamedMigration, len(values))
	copy(out, values)
	return out
}

func cloneMemoryFileMigrations(values []MemoryFileMigration) []MemoryFileMigration {
	out := make([]MemoryFileMigration, len(values))
	for i := range values {
		out[i] = values[i]
		out[i].CWD = cloneStringPtr(values[i].CWD)
	}
	return out
}

func memoryFileMigrationsForJSON(values []MemoryFileMigration) []MemoryFileMigration {
	out := cloneMemoryFileMigrations(values)
	if out == nil {
		return []MemoryFileMigration{}
	}
	return out
}

func pluginMigrationsForJSON(values []PluginMigration) []PluginMigration {
	if values == nil {
		return []PluginMigration{}
	}
	out := make([]PluginMigration, len(values))
	for i := range values {
		out[i] = PluginMigration{
			MarketplaceName: values[i].MarketplaceName,
			PluginNames:     stringSliceForJSON(values[i].PluginNames),
		}
	}
	return out
}

func namedMigrationsForJSON(values []NamedMigration) []NamedMigration {
	out := cloneNamedMigrations(values)
	if out == nil {
		return []NamedMigration{}
	}
	return out
}

func sessionMigrationsForJSON(values []SessionMigration) []SessionMigration {
	if values == nil {
		return []SessionMigration{}
	}
	out := make([]SessionMigration, len(values))
	for i := range values {
		out[i] = SessionMigration{
			Path:  values[i].Path,
			CWD:   values[i].CWD,
			Title: cloneStringPtr(values[i].Title),
		}
	}
	return out
}

func migrationItemsForJSON(values []ExternalAgentConfigMigrationItem) []ExternalAgentConfigMigrationItem {
	if values == nil {
		return []ExternalAgentConfigMigrationItem{}
	}
	out := make([]ExternalAgentConfigMigrationItem, len(values))
	for i := range values {
		out[i] = CloneExternalAgentMigrationItem(&values[i])
	}
	return out
}

func detectedConnectorCandidatesForJSON(values []ExternalAgentDetectedConnectorCandidate) []ExternalAgentDetectedConnectorCandidate {
	if len(values) == 0 {
		return []ExternalAgentDetectedConnectorCandidate{}
	}
	return append([]ExternalAgentDetectedConnectorCandidate(nil), values...)
}

func importTypeResultsForJSON(values []ExternalAgentConfigImportTypeResult) []ExternalAgentConfigImportTypeResult {
	if values == nil {
		return []ExternalAgentConfigImportTypeResult{}
	}
	out := make([]ExternalAgentConfigImportTypeResult, len(values))
	for i := range values {
		out[i] = ExternalAgentConfigImportTypeResult{
			ItemType:  values[i].ItemType,
			Successes: importSuccessesForJSON(values[i].Successes),
			Failures:  importFailuresForJSON(values[i].Failures),
		}
	}
	return out
}

func importSuccessesForJSON(values []ExternalAgentConfigImportItemTypeSuccess) []ExternalAgentConfigImportItemTypeSuccess {
	out := cloneImportSuccesses(values)
	if out == nil {
		return []ExternalAgentConfigImportItemTypeSuccess{}
	}
	return out
}

func importFailuresForJSON(values []ExternalAgentConfigImportItemTypeFailure) []ExternalAgentConfigImportItemTypeFailure {
	out := cloneImportFailures(values)
	if out == nil {
		return []ExternalAgentConfigImportItemTypeFailure{}
	}
	return out
}

func importHistoriesForJSON(values []ExternalAgentConfigImportHistory) []ExternalAgentConfigImportHistory {
	if values == nil {
		return []ExternalAgentConfigImportHistory{}
	}
	out := make([]ExternalAgentConfigImportHistory, len(values))
	for i := range values {
		out[i] = cloneImportHistory(&values[i])
	}
	return out
}

func stringSliceForJSON(values []string) []string {
	out := append([]string(nil), values...)
	if out == nil {
		return []string{}
	}
	return out
}

func hookGroupsForJSON(values []ConfiguredHookGroup) []ConfiguredHookGroup {
	if values == nil {
		return []ConfiguredHookGroup{}
	}
	out := make([]ConfiguredHookGroup, len(values))
	for i := range values {
		out[i] = ConfiguredHookGroup{
			Matcher: cloneStringPtr(values[i].Matcher),
			Hooks:   append([]ConfiguredHookHandler(nil), values[i].Hooks...),
		}
		for j := range out[i].Hooks {
			out[i].Hooks[j].CommandWindows = cloneStringPtr(out[i].Hooks[j].CommandWindows)
			if out[i].Hooks[j].TimeoutSec != nil {
				value := *out[i].Hooks[j].TimeoutSec
				out[i].Hooks[j].TimeoutSec = &value
			}
			out[i].Hooks[j].StatusMessage = cloneStringPtr(out[i].Hooks[j].StatusMessage)
			out[i].Hooks[j].Input = cloneMap(out[i].Hooks[j].Input)
		}
		if out[i].Hooks == nil {
			out[i].Hooks = []ConfiguredHookHandler{}
		}
	}
	return out
}

func cloneImportSuccesses(values []ExternalAgentConfigImportItemTypeSuccess) []ExternalAgentConfigImportItemTypeSuccess {
	out := make([]ExternalAgentConfigImportItemTypeSuccess, len(values))
	for i := range values {
		out[i] = ExternalAgentConfigImportItemTypeSuccess{
			ItemType: values[i].ItemType,
			CWD:      cloneStringPtr(values[i].CWD),
			Source:   cloneStringPtr(values[i].Source),
			Target:   cloneStringPtr(values[i].Target),
			Title:    cloneStringPtr(values[i].Title),
		}
	}
	return out
}

func cloneImportFailures(values []ExternalAgentConfigImportItemTypeFailure) []ExternalAgentConfigImportItemTypeFailure {
	out := make([]ExternalAgentConfigImportItemTypeFailure, len(values))
	for i := range values {
		out[i] = ExternalAgentConfigImportItemTypeFailure{
			ItemType:     values[i].ItemType,
			ErrorType:    cloneStringPtr(values[i].ErrorType),
			SubErrorType: cloneStringPtr(values[i].SubErrorType),
			FailureStage: values[i].FailureStage,
			Message:      values[i].Message,
			CWD:          cloneStringPtr(values[i].CWD),
			Source:       cloneStringPtr(values[i].Source),
		}
	}
	return out
}

func collectImportFailures(values []ExternalAgentConfigImportTypeResult) []ExternalAgentConfigImportItemTypeFailure {
	var out []ExternalAgentConfigImportItemTypeFailure
	for i := range values {
		out = append(out, cloneImportFailures(values[i].Failures)...)
	}
	return out
}

func collectImportSuccesses(values []ExternalAgentConfigImportTypeResult) []ExternalAgentConfigImportItemTypeSuccess {
	var out []ExternalAgentConfigImportItemTypeSuccess
	for i := range values {
		out = append(out, cloneImportSuccesses(values[i].Successes)...)
	}
	return out
}

func collectImportHistoryRecordSuccesses(values []ExternalAgentConfigImportHistoryRecordTypeResultParams) []ExternalAgentConfigImportItemTypeSuccess {
	var out []ExternalAgentConfigImportItemTypeSuccess
	for i := range values {
		for j := range values[i].Successes {
			success := values[i].Successes[j]
			out = append(out, ExternalAgentConfigImportItemTypeSuccess{
				ItemType: success.ItemType,
				CWD:      cloneStringPtr(success.CWD), Source: cloneStringPtr(success.Source),
				Target: cloneStringPtr(success.Target), Title: cloneStringPtr(success.Title),
			})
		}
	}
	return out
}

func collectImportHistoryRecordFailures(values []ExternalAgentConfigImportHistoryRecordTypeResultParams) []ExternalAgentConfigImportItemTypeFailure {
	var out []ExternalAgentConfigImportItemTypeFailure
	for i := range values {
		out = append(out, cloneImportFailures(values[i].Failures)...)
	}
	return out
}

func cloneImportHistory(value *ExternalAgentConfigImportHistory) ExternalAgentConfigImportHistory {
	if value == nil {
		return ExternalAgentConfigImportHistory{}
	}
	return ExternalAgentConfigImportHistory{
		ImportID:      value.ImportID,
		ProviderID:    cloneStringPtr(value.ProviderID),
		CompletedAtMS: value.CompletedAtMS,
		Successes:     cloneImportSuccesses(value.Successes),
		Failures:      cloneImportFailures(value.Failures),
	}
}

func stringPtrIfNotEmpty(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}
