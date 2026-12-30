package model

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

func ProvidersFromConfig(values map[string]any, openAIBaseURL string) (map[string]ProviderInfo, error) {
	return ProvidersFromConfigForCWD(values, openAIBaseURL, "")
}

// ProvidersFromConfigForCWD resolves the configured providers for a host whose
// startup working directory is cwd. Rust's apply_default_gcp_auth binds the
// default gcloud command to the startup cwd, so credential paths and an
// explicitly relative auth `cwd` resolve against it rather than against the
// process working directory or CODEX_HOME.
func ProvidersFromConfigForCWD(values map[string]any, openAIBaseURL string, cwd string) (map[string]ProviderInfo, error) {
	configured, err := ConfiguredProviderMap(configValue(values, "model_providers"))
	if err != nil {
		return nil, err
	}
	providers, err := MergeConfiguredProviders(BuiltInProviders(openAIBaseURL), configured)
	if err != nil {
		return nil, err
	}
	// Rust config::apply_default_gcp_auth: a GCP provider without configured
	// auth uses gcloud Application Default Credentials.
	if gcp, ok := providers[GCPProviderID]; ok && gcp.Auth == nil {
		authCWD := resolveProviderAuthCWD(cwd)
		if authCWD == "" {
			authCWD = resolveProviderAuthCWD(stringConfig(values, "cwd"))
		}
		if authCWD == "" {
			authCWD = defaultProviderAuthCWD()
		}
		gcp.Auth = &ProviderAuthInfo{
			Command:           gcpAuthCommand(),
			Args:              []string{"auth", "application-default", "print-access-token"},
			TimeoutMS:         GCPAuthCommandTimeoutMS,
			RefreshIntervalMS: GCPAuthRefreshMS,
			CWD:               authCWD,
		}
		providers[GCPProviderID] = gcp
	}
	return providers, nil
}

func gcpAuthCommand() string {
	if runtime.GOOS == "windows" {
		return "gcloud.cmd"
	}
	return "gcloud"
}

// RequiredModelProviderDefinition resolves one managed `model_providers`
// requirement entry into the complete provider definition the policy requires
// for providerID (Rust #44944 ConfigManager::check_thread_model_provider).
// Bedrock overrides are merged onto the bundled provider; every other provider
// id is used verbatim. A malformed or incomplete definition is an error, so a
// policy that cannot describe a usable provider rejects the request instead of
// silently passing the comparison.
func RequiredModelProviderDefinition(providerID string, definition any) (*ProviderInfo, error) {
	return RequiredModelProviderDefinitionWithBaseURL(providerID, definition, "")
}

// RequiredModelProviderDefinitionWithBaseURL is the retained-thread form: the
// built-in OpenAI provider's inference endpoint comes from the thread route so
// a catalog-only override never redirects inference (Rust #57567).
func RequiredModelProviderDefinitionWithBaseURL(providerID string, definition any, openAIBaseURL string) (*ProviderInfo, error) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return nil, nil
	}
	raw, ok := definition.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("model_providers.%s must be a table", providerID)
	}
	configured, err := ConfiguredProviderMap(map[string]any{providerID: raw})
	if err != nil {
		return nil, err
	}
	provider, ok := configured[providerID]
	if !ok {
		return nil, nil
	}
	if isBedrockProviderID(providerID) || providerID == GCPProviderID || providerID == OpenAIProviderID {
		merged, err := MergeConfiguredProviders(BuiltInProviders(openAIBaseURL), map[string]ProviderInfo{providerID: provider})
		if err != nil {
			return nil, err
		}
		builtIn := merged[providerID]
		return &builtIn, nil
	}
	return &provider, nil
}

// providerCapabilitiesOverrideFromConfig parses a provider's
// `capabilities` table (Rust ModelProviderCapabilities, #50459). Unknown or
// malformed values are rejected like Rust's deny_unknown_fields.
func providerCapabilitiesOverrideFromConfig(values map[string]any) (*ProviderCapabilitiesOverride, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := &ProviderCapabilitiesOverride{}
	for key := range values {
		// Rust's ModelProviderCapabilities marks tool_search_fallback and
		// trusted_guardian_catalog #[serde(skip)]: they are host-only fields, so
		// configuration may contain them without enabling them.
		if key == "tool_search_fallback" || key == "trusted_guardian_catalog" {
			continue
		}
		if key != "external_web_access" && key != "remote_compaction" && key != "cyber_access_programs" && key != "custom_tool_grammar" {
			return nil, fmt.Errorf("model_providers capabilities has unknown field `%s`", key)
		}
	}
	if raw, ok := values["external_web_access"]; ok {
		value, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("model_providers capabilities.external_web_access must be a boolean")
		}
		out.ExternalWebAccess = &value
	}
	if raw, ok := values["cyber_access_programs"]; ok {
		value, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("model_providers capabilities.cyber_access_programs must be a boolean")
		}
		out.CyberAccessPrograms = &value
	}
	if raw, ok := values["custom_tool_grammar"]; ok {
		value, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("model_providers capabilities.custom_tool_grammar must be a boolean")
		}
		out.CustomToolGrammar = &value
	}
	if raw, ok := values["remote_compaction"]; ok {
		text, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("model_providers capabilities.remote_compaction must be a string")
		}
		support := RemoteCompactionSupport(strings.TrimSpace(text))
		switch support {
		case RemoteCompactionUnsupported, RemoteCompactionV2:
			out.RemoteCompaction = &support
		default:
			return nil, fmt.Errorf("model_providers capabilities.remote_compaction must be `unsupported` or `v2`")
		}
	}
	return out, nil
}

func providerCredentialExportTimeoutMSConfig(values map[string]any) (uint64, error) {
	raw := configValue(values, "timeout_ms")
	if raw == nil {
		return DefaultAWSCredentialExportTimeoutMS, nil
	}
	value, ok := uint64FromAny(raw)
	if !ok {
		return 0, fmt.Errorf("provider aws.credential_export.timeout_ms must be a positive integer")
	}
	if value == 0 {
		return 0, fmt.Errorf("provider aws.credential_export.timeout_ms must be non-zero")
	}
	return value, nil
}

func ProviderForConfigID(values map[string]any, providerID string, openAIBaseURL string) (*ProviderInfo, error) {
	return ProviderForConfigIDForCWD(values, providerID, openAIBaseURL, "")
}

// ProviderForConfigIDForCWD is ProviderForConfigID with the host's startup
// working directory, which the default GCP command auth binds to.
func ProviderForConfigIDForCWD(values map[string]any, providerID string, openAIBaseURL string, cwd string) (*ProviderInfo, error) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		providerID = OpenAIProviderID
	}
	if err := ValidateProviderID(providerID); err != nil {
		return nil, err
	}
	providers, err := ProvidersFromConfigForCWD(values, openAIBaseURL, cwd)
	if err != nil {
		return nil, err
	}
	provider, ok := providers[providerID]
	if !ok {
		return nil, fmt.Errorf("Model provider `%s` not found", providerID)
	}
	if err := provider.ValidateForConfigID(providerID); err != nil {
		return nil, err
	}
	return &provider, nil
}

func ConfiguredProviderMap(value any) (map[string]ProviderInfo, error) {
	rawProviders, ok := value.(map[string]any)
	if !ok || len(rawProviders) == 0 {
		return nil, nil
	}
	if err := validateReservedModelProviderIDs(rawProviders); err != nil {
		return nil, err
	}
	out := make(map[string]ProviderInfo, len(rawProviders))
	for id, raw := range rawProviders {
		rawProvider, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("model_providers.%s must be a table", id)
		}
		provider, err := providerInfoFromConfig(rawProvider, false)
		if err != nil {
			return nil, fmt.Errorf("model_providers.%s: %w", id, err)
		}
		if !isBedrockProviderID(id) && id != GCPProviderID && id != OpenAIProviderID {
			// Mirrors Rust validate_model_providers (config/src/config_toml.rs):
			// aws is only supported for the two bundled Bedrock providers and
			// a custom provider name must not be empty. The built-in OpenAI
			// provider accepts a catalog-only override (Rust #57567).
			if provider.AWS != nil {
				return nil, fmt.Errorf("model_providers.%s: provider aws is only supported for `%s` or `%s`", id, AmazonBedrockProviderID, AmazonBedrockRuntimeProviderID)
			}
			if strings.TrimSpace(provider.Name) == "" {
				return nil, fmt.Errorf("model_providers.%s: provider name must not be empty", id)
			}
		}
		switch {
		case isBedrockProviderID(id):
			if provider.Auth != nil && strings.TrimSpace(provider.Auth.Command) == "" {
				return nil, fmt.Errorf("model_providers.%s: provider auth.command must not be empty", id)
			}
			if provider.AWS != nil {
				if err := provider.AWS.ValidateCredentialExport(); err != nil {
					return nil, fmt.Errorf("model_providers.%s: %w", id, err)
				}
			}
		case id == GCPProviderID:
			// Rust validates the credential path before defaults are merged, so a
			// partial `model_providers.gcp` block can supply project/location/auth
			// without a name.
			if err := provider.ValidateGCPCredentialFile(); err != nil {
				return nil, fmt.Errorf("model_providers.%s: %w", id, err)
			}
			if err := provider.Validate(); err != nil {
				return nil, fmt.Errorf("model_providers.%s: %w", id, err)
			}
		default:
			if err := provider.Validate(); err != nil {
				return nil, fmt.Errorf("model_providers.%s: %w", id, err)
			}
		}
		out[id] = *provider
	}
	return out, nil
}

// reservedModelProviderIDs mirrors Rust RESERVED_MODEL_PROVIDER_IDS
// (config/src/config_toml.rs): these ids cannot be overridden by a custom
// model_providers entry; the two Bedrock ids are exempt because their config
// blocks only extend the bundled provider.
var reservedModelProviderIDs = map[string]bool{
	OpenAIProviderID:               true,
	OllamaOSSProviderID:            true,
	LMStudioOSSProviderID:          true,
	AmazonBedrockProviderID:        true,
	AmazonBedrockRuntimeProviderID: true,
	GCPProviderID:                  true,
}

// isReservedProviderOverrideID reports the reserved ids whose config blocks
// only extend the bundled provider (Rust's validate_reserved_model_provider_ids
// exemption for the two Bedrock ids and GCP).
func isReservedProviderOverrideID(id string) bool {
	return isBedrockProviderID(id) || id == GCPProviderID
}

func isBedrockProviderID(id string) bool {
	return id == AmazonBedrockProviderID || id == AmazonBedrockRuntimeProviderID
}

// IsBedrockProviderID reports whether a model provider id names one of the two
// bundled Amazon Bedrock providers. Rust #38470 (d5e256ceb2) added
// `amazon-bedrock-runtime` next to `amazon-bedrock`; both resolve through the
// same Bedrock runtime provider implementation.
func IsBedrockProviderID(id string) bool {
	return isBedrockProviderID(id)
}

func validateReservedModelProviderIDs(rawProviders map[string]any) error {
	var conflicts []string
	for id, raw := range rawProviders {
		if id == OpenAIProviderID {
			// Rust #57567: `[model_providers.openai]` may only set
			// `model_catalog_url`; everything else stays built-in.
			if !openAIProviderCatalogOnlyOverride(raw) {
				conflicts = append(conflicts, "`"+id+"`")
			}
			continue
		}
		if reservedModelProviderIDs[id] && !isReservedProviderOverrideID(id) {
			conflicts = append(conflicts, "`"+id+"`")
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	sort.Strings(conflicts)
	return fmt.Errorf("model_providers contains reserved built-in provider IDs: %s. Built-in providers cannot be overridden. Rename your custom provider (for example, `openai-custom`).", strings.Join(conflicts, ", "))
}

// openAIProviderCatalogOnlyOverride reports whether an
// `[model_providers.openai]` block only sets `model_catalog_url`.
func openAIProviderCatalogOnlyOverride(raw any) bool {
	values, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	provider, err := providerInfoFromConfig(values, false)
	if err != nil || provider == nil {
		return false
	}
	provider.ModelCatalogURL = ""
	return provider.isZero()
}

func ProviderInfoFromConfig(values map[string]any) (*ProviderInfo, error) {
	return providerInfoFromConfig(values, true)
}

func providerInfoFromConfig(values map[string]any, validate bool) (*ProviderInfo, error) {
	provider := &ProviderInfo{
		Name:                    stringConfig(values, "name"),
		BaseURL:                 stringConfig(values, "base_url"),
		ModelCatalogURL:         stringConfig(values, "model_catalog_url"),
		UsageURL:                stringConfig(values, "usage_url"),
		EnvKey:                  stringConfig(values, "env_key"),
		EnvKeyInstructions:      stringConfig(values, "env_key_instructions"),
		ExperimentalBearerToken: stringConfig(values, "experimental_bearer_token"),
		QueryParams:             stringMapConfig(values, "query_params"),
		HTTPHeaders:             stringMapConfig(values, "http_headers"),
		EnvHTTPHeaders:          stringMapConfig(values, "env_http_headers"),
		RequestMaxRetries:       uint64PtrConfig(values, "request_max_retries"),
		StreamMaxRetries:        uint64PtrConfig(values, "stream_max_retries"),
		StreamIdleTimeoutMS:     uint64PtrConfig(values, "stream_idle_timeout_ms"),
		WireAPI:                 WireAPIResponses,
		WebsocketConnectTimeoutMS: uint64PtrConfig(
			values,
			"websocket_connect_timeout_ms",
		),
		RequiresOpenAIAuth:          boolConfig(values, "requires_openai_auth"),
		SupportsWebsockets:          boolConfig(values, "supports_websockets"),
		SupportsStandaloneWebSearch: boolConfig(values, "supports_standalone_web_search"),
		ProjectID:                   optionalStringConfig(values, "project_id"),
		Location:                    optionalStringConfig(values, "location"),
		CredentialFile:              optionalStringConfig(values, "credential_file"),
	}
	if capabilitiesConfig, ok := configValue(values, "capabilities").(map[string]any); ok {
		capabilities, err := providerCapabilitiesOverrideFromConfig(capabilitiesConfig)
		if err != nil {
			return nil, err
		}
		provider.Capabilities = capabilities
	}
	if wireAPI := stringConfig(values, "wire_api"); wireAPI != "" {
		parsed, err := ParseWireAPI(wireAPI)
		if err != nil {
			return nil, err
		}
		provider.WireAPI = parsed
	}
	if authConfig, ok := configValue(values, "auth").(map[string]any); ok {
		auth, err := providerAuthInfoFromConfig(authConfig)
		if err != nil {
			return nil, err
		}
		provider.Auth = auth
	}
	if awsConfig, ok := configValue(values, "aws").(map[string]any); ok {
		provider.AWS = &ProviderAWSAuthInfo{
			Profile: stringConfig(awsConfig, "profile"),
			Region:  stringConfig(awsConfig, "region"),
		}
		if exportConfig, ok := configValue(awsConfig, "credential_export").(map[string]any); ok {
			timeoutMS, err := providerCredentialExportTimeoutMSConfig(exportConfig)
			if err != nil {
				return nil, err
			}
			provider.AWS.CredentialExport = &ProviderCredentialExportInfo{
				Command:   stringConfig(exportConfig, "command"),
				Args:      stringSliceConfig(exportConfig, "args"),
				TimeoutMS: timeoutMS,
			}
		}
		if refreshConfig, ok := configValue(awsConfig, "auth_refresh").(map[string]any); ok {
			timeoutMS, err := providerAuthRefreshTimeoutMSConfig(refreshConfig)
			if err != nil {
				return nil, err
			}
			provider.AWS.AuthRefresh = &ProviderAuthRefreshInfo{
				Command:   stringConfig(refreshConfig, "command"),
				Args:      stringSliceConfig(refreshConfig, "args"),
				TimeoutMS: timeoutMS,
			}
		}
	}
	if rawGateway, exists := values["gateway_oauth"]; exists && rawGateway != nil {
		gatewayConfig, ok := rawGateway.(map[string]any)
		if !ok {
			// A legacy empty gateway_oauth table is treated as absent by the
			// historical config reader. Preserve that compatibility; a named
			// gateway with an empty map is validated as an empty sign-in table.
			if s, isString := rawGateway.(string); isString && strings.TrimSpace(s) == "" {
				// ignored below
			} else {
				return nil, fmt.Errorf("gateway_oauth must be a table")
			}
		} else {
			gateway, err := gatewayOAuthConfigFromConfig(gatewayConfig)
			if err != nil {
				return nil, err
			}
			provider.GatewayOAuth = gateway
		}
	}
	if validate {
		if err := provider.Validate(); err != nil {
			return nil, err
		}
	}
	return provider, nil
}

// gatewayOAuthConfigFromConfig parses Rust's GatewayOAuthConfig (#46482) from a
// model provider configuration table. It accepts the flat OAuth settings form,
// the credential_export form, and Rust #70412's table of named sign-ins.
func gatewayOAuthConfigFromConfig(values map[string]any) (*GatewayOAuthConfig, error) {
	if len(values) == 0 {
		return nil, fmt.Errorf("gateway_oauth requires at least one sign-in with a nonempty name")
	}
	if _, hasExport := values["credential_export"]; hasExport {
		// Export is one source. Reject any other flat OAuth field with a stable
		// message instead of depending on Go's random map iteration order.
		if other := firstGatewayOAuthNonExportField(values); other != "" {
			return nil, fmt.Errorf("gateway_oauth.%s: %w", other, errors.New("choose one gateway credential source: credential_export or OAuth settings (authorization_url, token_url, and client_id)"))
		}
		return gatewayOAuthExportConfigFromConfig(values)
	}
	named := map[string]*GatewayOAuthSettings{}
	for key := range values {
		if isGatewayOAuthTopLevelField(key) {
			continue
		}
		settings, err := gatewayOAuthSettingsFromConfig(values[key], key)
		if err != nil {
			return nil, fmt.Errorf("gateway_oauth.%s: %w", key, err)
		}
		if strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("gateway_oauth requires at least one sign-in with a nonempty name")
		}
		named[key] = settings
	}
	if len(named) > 0 {
		for key := range values {
			if isGatewayOAuthTopLevelField(key) {
				return nil, fmt.Errorf("gateway_oauth.%s: choose one gateway credential source: credential_export, OAuth settings (authorization_url, token_url, and client_id), or a table of named OAuth settings", key)
			}
		}
		return &GatewayOAuthConfig{Named: named, isNamed: true}, nil
	}
	return gatewayOAuthSingleConfigFromConfig(values)
}

// firstGatewayOAuthNonExportField returns a deterministic non-export field for
// the mixed-source diagnostic, or empty when only export fields are present.
func firstGatewayOAuthNonExportField(values map[string]any) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		if key == "credential_export" || key == "delivery" || key == "openai_delivery" {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	return keys[0]
}

// gatewayOAuthTopLevelKeys are the flat GatewayOAuthSettings / Export fields.
func isGatewayOAuthTopLevelField(key string) bool {
	switch key {
	case "authorization_url", "device_authorization_url", "token_url", "client_id",
		"resource", "scopes", "redirect_port", "credentials_store", "delivery",
		"openai_delivery", "credential_export":
		return true
	default:
		return false
	}
}

func gatewayOAuthSettingsFromConfig(raw any, name string) (*GatewayOAuthSettings, error) {
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("gateway_oauth.%s must be a table", name)
	}
	for key := range values {
		if !isGatewayOAuthTopLevelField(key) {
			return nil, fmt.Errorf("unknown gateway_oauth.%s field `%s`", name, key)
		}
	}
	if _, hasExport := values["credential_export"]; hasExport {
		return nil, errors.New("choose one gateway credential source: credential_export or OAuth settings (authorization_url, token_url, and client_id)")
	}
	settings := &GatewayOAuthConfig{}
	if err := populateGatewayOAuthConfig(values, settings); err != nil {
		return nil, err
	}
	return &GatewayOAuthSettings{AuthorizationURL: settings.AuthorizationURL, DeviceAuthorizationURL: settings.DeviceAuthorizationURL, TokenURL: settings.TokenURL, ClientID: settings.ClientID, Resource: settings.Resource, Scopes: settings.Scopes, RedirectPort: settings.RedirectPort, CredentialsStore: settings.CredentialsStore, Delivery: settings.Delivery, OpenAIDelivery: settings.OpenAIDelivery}, nil
}

func gatewayOAuthSingleConfigFromConfig(values map[string]any) (*GatewayOAuthConfig, error) {
	for key := range values {
		if !isGatewayOAuthTopLevelField(key) {
			return nil, fmt.Errorf("unknown gateway_oauth field `%s`", key)
		}
	}
	if _, hasExport := values["credential_export"]; hasExport {
		return gatewayOAuthExportConfigFromConfig(values)
	}
	gateway := &GatewayOAuthConfig{}
	if err := populateGatewayOAuthConfig(values, gateway); err != nil {
		return nil, err
	}
	return gateway, nil
}

func gatewayOAuthExportConfigFromConfig(values map[string]any) (*GatewayOAuthConfig, error) {
	for key := range values {
		switch key {
		case "credential_export", "delivery", "openai_delivery":
		default:
			return nil, errors.New("choose one gateway credential source: credential_export or OAuth settings (authorization_url, token_url, and client_id)")
		}
	}
	export, ok := values["credential_export"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("gateway_oauth.credential_export must be a table")
	}
	for key := range export {
		switch key {
		case "command", "args", "timeout_ms":
		default:
			return nil, fmt.Errorf("gateway_oauth.credential_export has unknown field `%s`", key)
		}
	}
	timeoutMS := uint64(defaultGatewayCredentialExportTimeoutMS)
	if raw := configValue(export, "timeout_ms"); raw != nil {
		value, ok := uint64FromAny(raw)
		if !ok || value == 0 {
			return nil, fmt.Errorf("gateway_oauth.credential_export.timeout_ms must be a positive integer")
		}
		timeoutMS = value
	}
	gateway := &GatewayOAuthConfig{CredentialExport: &GatewayCredentialExportConfig{
		Command:   stringConfig(export, "command"),
		Args:      stringSliceConfig(export, "args"),
		TimeoutMS: &timeoutMS,
	}}
	if err := parseGatewayOAuthDelivery(values, gateway); err != nil {
		return nil, err
	}
	if err := parseGatewayOAuthOpenAIDelivery(values, gateway); err != nil {
		return nil, err
	}
	return gateway, nil
}

func populateGatewayOAuthConfig(values map[string]any, gateway *GatewayOAuthConfig) error {
	if rawStore := configValue(values, "credentials_store"); rawStore != nil {
		store, ok := rawStore.(string)
		if !ok {
			return fmt.Errorf("gateway_oauth.credentials_store must be a string")
		}
		switch strings.TrimSpace(store) {
		case "keyring":
			gateway.CredentialsStore = ""
		case "file":
			gateway.CredentialsStore = "file"
		default:
			return fmt.Errorf("gateway_oauth.credentials_store must be `keyring` or `file`")
		}
	}
	gateway.AuthorizationURL = stringConfig(values, "authorization_url")
	gateway.DeviceAuthorizationURL = stringConfig(values, "device_authorization_url")
	gateway.TokenURL = stringConfig(values, "token_url")
	gateway.ClientID = stringConfig(values, "client_id")
	gateway.Scopes = stringSliceConfig(values, "scopes")
	if resource, ok := configValue(values, "resource").(string); ok {
		gateway.Resource = &resource
	}
	if rawPort := configValue(values, "redirect_port"); rawPort != nil {
		port, ok := uint64FromAny(rawPort)
		if !ok {
			return fmt.Errorf("gateway_oauth.redirect_port must be a positive integer")
		}
		if port == 0 {
			return fmt.Errorf("gateway_oauth requires a nonempty client_id and a nonzero redirect_port")
		}
		value := uint16(port)
		gateway.RedirectPort = &value
	}
	if err := parseGatewayOAuthDelivery(values, gateway); err != nil {
		return err
	}
	return parseGatewayOAuthOpenAIDelivery(values, gateway)
}

func parseGatewayOAuthDelivery(values map[string]any, gateway *GatewayOAuthConfig) error {
	rawDelivery := configValue(values, "delivery")
	if rawDelivery == nil {
		gateway.Delivery = GatewayOAuthDelivery{Kind: "header", Name: "Authorization", Scheme: "Bearer"}
		return nil
	}
	delivery, ok := rawDelivery.(map[string]any)
	if !ok {
		return fmt.Errorf("gateway_oauth.delivery must be a table")
	}
	for key := range delivery {
		switch key {
		case "kind", "name", "scheme":
		default:
			return fmt.Errorf("gateway_oauth.delivery has unknown field `%s`", key)
		}
	}
	kind := strings.TrimSpace(stringConfig(delivery, "kind"))
	switch kind {
	case "header":
		gateway.Delivery = GatewayOAuthDelivery{
			Kind:   kind,
			Name:   stringConfig(delivery, "name"),
			Scheme: stringConfig(delivery, "scheme"),
		}
	case "cookie":
		if configValue(delivery, "scheme") != nil {
			return fmt.Errorf("gateway_oauth.delivery cookie has unknown field `scheme`")
		}
		gateway.Delivery = GatewayOAuthDelivery{Kind: kind, Name: stringConfig(delivery, "name")}
	default:
		return fmt.Errorf("invalid gateway_oauth delivery kind")
	}
	return nil
}

func parseGatewayOAuthOpenAIDelivery(values map[string]any, gateway *GatewayOAuthConfig) error {
	raw := configValue(values, "openai_delivery")
	if raw == nil {
		return nil
	}
	delivery, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("gateway_oauth.openai_delivery must be a table")
	}
	for key := range delivery {
		if key != "kind" && key != "name" {
			return fmt.Errorf("gateway_oauth.openai_delivery has unknown field `%s`", key)
		}
	}
	if strings.TrimSpace(stringConfig(delivery, "kind")) != "header" {
		return fmt.Errorf("invalid gateway_oauth.openai_delivery kind")
	}
	gateway.OpenAIDelivery = &OpenAIDelivery{Kind: "header", Name: stringConfig(delivery, "name")}
	return nil
}
func providerAuthRefreshTimeoutMSConfig(values map[string]any) (uint64, error) {
	raw := configValue(values, "timeout_ms")
	if raw == nil {
		return DefaultProviderAuthTimeoutMS, nil
	}
	value, ok := uint64FromAny(raw)
	if !ok {
		return 0, fmt.Errorf("provider aws.auth_refresh.timeout_ms must be a positive integer")
	}
	if value == 0 {
		return 0, fmt.Errorf("provider aws.auth_refresh.timeout_ms must be non-zero")
	}
	return value, nil
}

func providerAuthInfoFromConfig(values map[string]any) (*ProviderAuthInfo, error) {
	timeoutMS, err := providerAuthTimeoutMSConfig(values)
	if err != nil {
		return nil, err
	}
	return &ProviderAuthInfo{
		Command:           stringConfig(values, "command"),
		Args:              stringSliceConfig(values, "args"),
		TimeoutMS:         timeoutMS,
		RefreshIntervalMS: providerAuthRefreshIntervalMSConfig(values),
		CWD:               providerAuthCWDConfig(values),
	}, nil
}

func providerAuthTimeoutMSConfig(values map[string]any) (uint64, error) {
	raw := configValue(values, "timeout_ms")
	if raw == nil {
		return DefaultProviderAuthTimeoutMS, nil
	}
	value, ok := uint64FromAny(raw)
	if !ok {
		return 0, fmt.Errorf("provider auth.timeout_ms must be a positive integer")
	}
	if value == 0 {
		return 0, fmt.Errorf("provider auth.timeout_ms must be non-zero")
	}
	return value, nil
}

func providerAuthRefreshIntervalMSConfig(values map[string]any) uint64 {
	if configValue(values, "refresh_interval_ms") == nil {
		return DefaultProviderAuthRefreshMS
	}
	return uint64Config(values, "refresh_interval_ms")
}

func providerAuthCWDConfig(values map[string]any) string {
	cwd := stringConfig(values, "cwd")
	if cwd == "" {
		cwd = defaultProviderAuthCWD()
	}
	return resolveProviderAuthCWD(cwd)
}

func defaultProviderAuthCWD() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return cwd
}

func resolveProviderAuthCWD(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return ""
	}
	if filepath.IsAbs(cwd) {
		return filepath.Clean(cwd)
	}
	absolute, err := filepath.Abs(cwd)
	if err != nil {
		return filepath.Clean(cwd)
	}
	return filepath.Clean(absolute)
}

func (p *ProviderInfo) ValidateForConfigID(providerID string) error {
	providerID = strings.TrimSpace(providerID)
	if p != nil && p.AWS != nil && !isBedrockProviderID(providerID) {
		return fmt.Errorf("provider aws is only supported for `%s` or `%s`", AmazonBedrockProviderID, AmazonBedrockRuntimeProviderID)
	}
	if isBedrockProviderID(providerID) {
		return nil
	}
	if providerID == GCPProviderID {
		if err := p.ValidateGCPCredentialFile(); err != nil {
			return err
		}
	}
	if err := p.Validate(); err != nil {
		return err
	}
	return nil
}

func configValue(values map[string]any, key string) any {
	if values == nil {
		return nil
	}
	return values[key]
}

func stringConfig(values map[string]any, key string) string {
	value, _ := configValue(values, key).(string)
	return strings.TrimSpace(value)
}

// optionalStringConfig preserves the difference between an absent key and an
// explicitly empty value. Rust models GCP project_id/location/credential_file
// as Option<String>: a configured empty value must be rejected instead of
// falling back to an environment variable or default.
func optionalStringConfig(values map[string]any, key string) *string {
	value, ok := configValue(values, key).(string)
	if !ok {
		return nil
	}
	return &value
}

func boolConfig(values map[string]any, key string) bool {
	value, _ := configValue(values, key).(bool)
	return value
}

func uint64Config(values map[string]any, key string) uint64 {
	value, _ := uint64FromAny(configValue(values, key))
	return value
}

func uint64PtrConfig(values map[string]any, key string) *uint64 {
	value, ok := uint64FromAny(configValue(values, key))
	if !ok {
		return nil
	}
	return &value
}

func uint64FromAny(value any) (uint64, bool) {
	switch v := value.(type) {
	case int:
		if v >= 0 {
			return uint64(v), true
		}
	case int64:
		if v >= 0 {
			return uint64(v), true
		}
	case float64:
		if v >= 0 && v == float64(uint64(v)) {
			return uint64(v), true
		}
	}
	return 0, false
}

func stringMapConfig(values map[string]any, key string) map[string]string {
	raw, ok := configValue(values, key).(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for name, value := range raw {
		text, ok := value.(string)
		if !ok {
			continue
		}
		out[name] = text
	}
	return out
}

func stringSliceConfig(values map[string]any, key string) []string {
	switch raw := configValue(values, key).(type) {
	case []any:
		out := make([]string, 0, len(raw))
		for _, value := range raw {
			text, ok := value.(string)
			if ok {
				out = append(out, text)
			}
		}
		return out
	case []string:
		return append([]string(nil), raw...)
	default:
		return nil
	}
}
