package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"codex_go/apps"
	"codex_go/model"
	"codex_go/network"
	"codex_go/plugin"
	"codex_go/sandbox"
)

func LoadRequirementsFile(path string) (*ConfigRequirements, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	context, err := NewHostConfigPathContext(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	requirements, err := ParseRequirementsTOMLWithPathContext(data, context)
	if err != nil {
		return nil, err
	}
	// Rust #62110 validates the helper while composing the system requirements
	// layer, so a relative command never reaches the exporter setup.
	if err := validateManagedOtelHeadersHelper(requirements, context); err != nil {
		return nil, err
	}
	return requirements, nil
}

func ParseRequirementsTOML(data []byte) (*ConfigRequirements, error) {
	return ParseRequirementsTOMLWithBaseDir(data, "")
}

// ParseRequirementsTOMLWithBaseDir parses a requirements document, resolving
// filesystem denials against the directory that owns the document (Rust #44669).
func ParseRequirementsTOMLWithBaseDir(data []byte, baseDir string) (*ConfigRequirements, error) {
	context, err := NewHostConfigPathContext(baseDir)
	if err != nil {
		return nil, err
	}
	return ParseRequirementsTOMLWithPathContext(data, context)
}

// ParseRequirementsTOMLWithPathContext parses requirements using explicit path
// facts for relative and home-relative filesystem denials.
func ParseRequirementsTOMLWithPathContext(data []byte, context *ConfigPathContext) (*ConfigRequirements, error) {
	values, err := parseRequirementsTOMLValues(data)
	if err != nil {
		return nil, err
	}
	// Capture the raw network declarations before aliases are normalized or the
	// nested table is lifted, so managed layers can compose them (Rust #62882).
	networkLayerValues := managedNetworkRequirementLayerValues(values)
	if permissions, ok := values["permissions"].(map[string]any); ok {
		if err := resolveFilesystemDenyReadPathsWithContext(permissions, context); err != nil {
			return nil, err
		}
	}
	requirements, err := configRequirementsFromValidatedMap(values)
	if err != nil {
		return nil, err
	}
	if requirements != nil {
		requirements.networkRequirementLayerValues = networkLayerValues
	}
	if err := resolveOtelRequirementPaths(requirements, context); err != nil {
		return nil, err
	}
	return requirements, nil
}

func parseRequirementsTOMLValues(data []byte) (map[string]any, error) {
	values := map[string]any{}
	if err := toml.Unmarshal(stripUTF8BOM(data), &values); err != nil {
		return nil, err
	}
	return values, nil
}

// normalizeNetworkRequirementAliases mirrors Rust #57286: `network_proxy` is
// the canonical managed network requirements table and `experimental_network`
// remains a compatibility alias. A single layer may not declare both (Rust's
// serde duplicate-field error), and either spelling is renamed before layers
// are merged so precedence and source tracking stay intact.
func normalizeNetworkRequirementAliases(values map[string]any) error {
	if values == nil {
		return nil
	}
	_, hasCanonical := values["network_proxy"]
	legacy, hasLegacy := values["experimental_network"]
	if hasCanonical && hasLegacy {
		return fmt.Errorf("duplicate field `network_proxy`")
	}
	if !hasLegacy {
		return nil
	}
	values["network_proxy"] = legacy
	delete(values, "experimental_network")
	return nil
}

func configRequirementsFromValidatedMap(values map[string]any) (*ConfigRequirements, error) {
	_, gatewayEnrollment := values["gateway"]
	_, explicitGatewayAllowlist := values["allowed_model_providers"]
	if !explicitGatewayAllowlist {
		_, explicitGatewayAllowlist = values["allowedModelProviders"]
	}
	// Rust #63476: expand the local `[gateway]` enrollment shorthand before the
	// individual requirement tables are parsed, so its config-server and
	// provider settings go through the same validation as hand-written ones.
	if err := expandGatewayRequirements(values); err != nil {
		return nil, err
	}
	if err := normalizeNetworkRequirementAliases(values); err != nil {
		return nil, err
	}
	if err := liftPermissionsNetworkRequirement(values); err != nil {
		return nil, err
	}
	if err := rejectReservedPermissionsCredentialsRequirement(values); err != nil {
		return nil, err
	}
	if raw, ok := values["network_proxy"]; ok {
		networkValues, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid type for network_proxy: expected table")
		}
		if err := validateNetworkRequirementsTOML(networkValues); err != nil {
			return nil, err
		}
	}
	requirements, err := configRequirementsFromMap(values)
	if err != nil {
		return nil, err
	}
	if err := validatePermissionProfileRequirements(requirements); err != nil {
		return nil, err
	}
	if requirements != nil && gatewayEnrollment {
		requirements.gatewayEnrollment = true
		requirements.gatewayExplicitAllowedProviders = explicitGatewayAllowlist
		if requirements.ModelProvider == nil && len(requirements.AllowedModelProviders) == 1 && requirements.AllowedModelProviders[0] == "gateway" {
			provider := "gateway"
			requirements.ModelProvider = &provider
			requirements.gatewayImplicitProviderPin = true
		}
	}
	return requirements, nil
}

// gatewayProviderNameReserved reports whether a `[gateway]` provider name
// would shadow built-in authentication or turn on Azure-only behavior
// (Rust `uses_builtin_auth` / `is_azure_provider_name`).
func gatewayProviderNameReserved(name string) bool {
	switch name {
	case model.OpenAIProviderName, model.AmazonBedrockProviderName, model.AmazonBedrockRuntimeProviderName, model.GCPProviderName:
		return true
	}
	return strings.EqualFold(name, "azure")
}

// gatewayAuthProviderValues copies the shared gateway OAuth configuration into
// the `model_providers.gateway.gateway_oauth` table. Rust uses one
// ConfigServerOAuth for both destinations; Go's ConfigServerOAuth does not
// model `credentials_store`, so that key is forwarded untouched and validated
// by the provider parser instead.
func gatewayAuthProviderValues(auth map[string]any) map[string]any {
	values := map[string]any{}
	for _, key := range []string{
		"authorization_url", "authorizationUrl",
		"token_url", "tokenUrl",
		"device_authorization_url", "deviceAuthorizationUrl",
		"client_id", "clientId",
		"resource",
		"scopes",
		"redirect_port", "redirectPort",
		"credentials_store", "credentialsStore",
	} {
		if value, ok := auth[key]; ok {
			values[key] = value
		}
	}
	return values
}

// expandGatewayRequirements turns a local `[gateway]` enrollment into the
// config-server and model-provider requirements it stands for (Rust #63476).
// The enrollment supplies one base URL for managed configuration at the gateway
// root and a required Responses provider at `/v1` with model discovery at
// `/v1/models`, both authenticated with the same OAuth settings.
func expandGatewayRequirements(values map[string]any) error {
	if values == nil {
		return nil
	}
	raw, present := values["gateway"]
	if !present {
		return nil
	}
	delete(values, "gateway")
	table, ok := raw.(map[string]any)
	if !ok {
		return errors.New("invalid type for gateway: expected table")
	}
	for name := range table {
		switch name {
		case "name", "base_url", "baseUrl", "auth":
		default:
			return fmt.Errorf("gateway: unknown field `%s`, expected `name`, `base_url` or `auth`", name)
		}
	}
	baseURL, ok := stringAnyKey(table, "base_url", "baseUrl")
	if !ok || strings.TrimSpace(baseURL) == "" {
		return errors.New("gateway: missing field `base_url`")
	}
	auth, ok := mapAnyKey(table, "auth")
	if !ok {
		return errors.New("gateway: missing field `auth`")
	}
	serverValues := map[string]any{"base_url": baseURL, "oauth": auth}
	server, err := ConfigServerFromMap(serverValues)
	if err != nil {
		return fmt.Errorf("gateway: %s", strings.ReplaceAll(err.Error(), "config_server", "gateway"))
	}
	root, err := server.ValidatedBaseURL()
	if err != nil {
		return fmt.Errorf("gateway: %s", strings.ReplaceAll(err.Error(), "config_server", "gateway"))
	}
	root = strings.TrimSuffix(root, "/")

	name := "Gateway"
	if configured, ok := stringAnyKey(table, "name"); ok && strings.TrimSpace(configured) != "" {
		name = strings.TrimSpace(configured)
	}
	if gatewayProviderNameReserved(name) {
		return errors.New("gateway: gateway.name must be a non-empty, non-reserved provider name")
	}

	// A single layer may not configure the same destination twice. The
	// selection itself may name another approved route after #65810.
	if _, present := values["config_server"]; present {
		return errors.New("[gateway] supplies config_server; remove the separate requirement")
	}
	if providers, ok := mapAnyKey(values, "model_providers", "modelProviders"); ok {
		if _, present := providers["gateway"]; present {
			return errors.New("[gateway] supplies model_providers.gateway; remove the separate requirement")
		}
	}

	values["config_server"] = map[string]any{"base_url": root, "oauth": auth}
	allowed, present := stringListAnyKey(values, "allowed_model_providers", "allowedModelProviders")
	allowed = prependUniqueString("gateway", allowed)
	if !present {
		allowed = []string{"gateway"}
	}
	values["allowed_model_providers"] = allowed
	providers, _ := mapAnyKey(values, "model_providers", "modelProviders")
	if providers == nil {
		providers = map[string]any{}
	}
	providers["gateway"] = map[string]any{
		"name":                 name,
		"base_url":             root + "/v1",
		"model_catalog_url":    root + "/v1/models",
		"wire_api":             "responses",
		"requires_openai_auth": false,
		"gateway_oauth":        gatewayAuthProviderValues(auth),
	}
	values["model_providers"] = providers
	return nil
}

func prependUniqueString(value string, values []string) []string {
	out := []string{value}
	for _, item := range values {
		item = strings.TrimSpace(item)
		if item == "" || item == value {
			continue
		}
		out = append(out, item)
	}
	return out
}

// permissionsNetworkReservedProfileError mirrors Rust #58182: in
// requirements.toml `permissions.network` is reserved for shared network
// constraints and cannot name a permission profile.
const permissionsNetworkReservedProfileError = "`permissions.network` in requirements.toml is reserved for shared network constraints; rename the managed profile (for example, to `network-access`) and update `default_permissions`, `allowed_permission_profiles`, and `extends`; check saved session profile references. Profiles named `network` in config.toml remain valid"

// permissionsCredentialsReservedProfileError mirrors Rust #62358:
// `permissions.credentials` in requirements.toml is reserved for shared
// credential policy and must be omitted until it accepts settings.
const permissionsCredentialsReservedProfileError = "`permissions.credentials` in requirements.toml is reserved for shared credential policy; rename the managed profile (for example, to `credential-access`) and update `default_permissions`, `allowed_permission_profiles`, and `extends`; check saved session profile references. Profiles named `credentials` in config.toml remain valid"

// rejectReservedPermissionsCredentialsRequirement enforces Rust #62358's
// reserved credentials table. An empty table, or a legacy managed profile that
// carries profile fields, is a migration error; any other shape is rejected as
// an unknown field because the shared table accepts no settings yet. Profiles
// named `credentials` in config.toml stay valid.
func rejectReservedPermissionsCredentialsRequirement(values map[string]any) error {
	permissions, ok := values["permissions"].(map[string]any)
	if !ok {
		return nil
	}
	raw, present := permissions["credentials"]
	if !present {
		return nil
	}
	table, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("invalid type for permissions.credentials: expected table")
	}
	if len(table) == 0 {
		return fmt.Errorf("%s", permissionsCredentialsReservedProfileError)
	}
	for _, key := range []string{"description", "extends", "workspace_roots", "filesystem", "network"} {
		if _, reserved := table[key]; reserved {
			return fmt.Errorf("%s", permissionsCredentialsReservedProfileError)
		}
	}
	return fmt.Errorf("permissions.credentials: unknown field `%s`, there are no fields", sortedStringKeys(table)[0])
}

// liftPermissionsNetworkRequirement moves a `permissions.network` constraint
// table to the top-level managed network requirement (Rust #58182), rejecting
// the reserved profile spellings and a second managed-network surface.
func liftPermissionsNetworkRequirement(values map[string]any) error {
	if values == nil {
		return nil
	}
	permissions, ok := values["permissions"].(map[string]any)
	if !ok {
		return nil
	}
	raw, present := permissions["network"]
	if !present {
		return nil
	}
	table, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("invalid type for permissions.network: expected table")
	}
	if len(table) == 0 {
		return fmt.Errorf("%s", permissionsNetworkReservedProfileError)
	}
	for _, key := range []string{"description", "extends", "workspace_roots", "filesystem", "network"} {
		if _, reserved := table[key]; reserved {
			return fmt.Errorf("%s", permissionsNetworkReservedProfileError)
		}
	}
	if topLevel, ok := values["network_proxy"].(map[string]any); ok {
		// Rust #61391: a source may publish both spellings only when they
		// describe the same policy. Older executors still read the legacy
		// field, so both tables stay published.
		if !networkRequirementsDescribeSamePolicy(topLevel, table) {
			return fmt.Errorf("legacy and permissions.network requirements must describe the same network policy")
		}
		// Go publishes the legacy table as the managed network requirement and
		// never treats `permissions.network` as a profile.
		delete(permissions, "network")
		if len(permissions) == 0 {
			delete(values, "permissions")
		}
		return nil
	}
	values["network_proxy"] = table
	delete(permissions, "network")
	if len(permissions) == 0 {
		delete(values, "permissions")
	}
	return nil
}

// networkRequirementsDescribeSamePolicy compares two managed network tables by
// the selector identities the proxy uses, keeping allow and deny contributions
// distinct (Rust #61391 NetworkRequirementsToml::describes_same_policy).
func networkRequirementsDescribeSamePolicy(left, right map[string]any) bool {
	if !equalManagedNetworkStringSets(managedNetworkDomainRules(left), managedNetworkDomainRules(right)) {
		return false
	}
	if !equalManagedNetworkStringSets(managedNetworkReviewPatterns(left), managedNetworkReviewPatterns(right)) {
		return false
	}
	leftRest := cloneMap(left)
	rightRest := cloneMap(right)
	delete(leftRest, "domains")
	delete(rightRest, "domains")
	delete(leftRest, "review_domains")
	delete(rightRest, "review_domains")
	return reflect.DeepEqual(leftRest, rightRest)
}

func managedNetworkDomainRules(values map[string]any) map[string]struct{} {
	rules := map[string]struct{}{}
	domains, _ := values["domains"].(map[string]any)
	for pattern, raw := range domains {
		permission := strings.ToLower(strings.TrimSpace(fmt.Sprint(raw)))
		rules[permission+"\\x00"+managedNetworkDomainPatternIdentity(permission, pattern)] = struct{}{}
	}
	return rules
}

func managedNetworkReviewPatterns(values map[string]any) map[string]struct{} {
	patterns := map[string]struct{}{}
	for _, pattern := range managedNetworkStringList(values["review_domains"]) {
		identity, err := network.CanonicalReviewProxyPattern(pattern)
		if err != nil {
			// Unsupported patterns retain their exact spelling, so they can never
			// compare equal to a valid selector (Rust #61351).
			identity = pattern
		}
		patterns[identity] = struct{}{}
	}
	return patterns
}

func managedNetworkStringList(raw any) []string {
	switch value := raw.(type) {
	case []string:
		return value
	case []any:
		out := make([]string, 0, len(value))
		for _, entry := range value {
			out = append(out, fmt.Sprint(entry))
		}
		return out
	default:
		return nil
	}
}

func equalManagedNetworkStringSets(left, right map[string]struct{}) bool {
	if len(left) != len(right) {
		return false
	}
	for key := range left {
		if _, ok := right[key]; !ok {
			return false
		}
	}
	return true
}

// managedNetworkDomainPatternIdentity uses the proxy's permission-specific
// comparison key (Rust #61351): grants keep IPv6 spelling and local wildcard
// ports, while denials compare unscoped IPv6 literals by address. Unsupported
// patterns retain their exact spelling and can never compare equal to a valid
// selector.
func managedNetworkDomainPatternIdentity(permission string, pattern string) string {
	var identity string
	var err error
	if permission == strings.ToLower(string(NetworkDeny)) {
		identity, err = network.CanonicalDenyProxyPattern(pattern)
	} else {
		identity, err = network.CanonicalAllowProxyPattern(pattern)
	}
	if err != nil {
		return pattern
	}
	return identity
}

// validatePermissionProfileRequirements mirrors Rust's
// validate_required_permission_profile_catalog: a managed default_permissions
// requires an allowed_permission_profiles allow-list, and the required default
// (explicit or the implicit workspace profile) must exist in the allow-list.
func validatePermissionProfileRequirements(requirements *ConfigRequirements) error {
	if requirements == nil {
		return nil
	}
	if requirements.AllowedPermissionProfiles == nil {
		if requirements.DefaultPermissions != nil {
			return fmt.Errorf("requirements.toml default_permissions requires allowed_permission_profiles")
		}
		return nil
	}
	allowed := requirements.AllowedPermissionProfiles
	fallback := ""
	if requirements.DefaultPermissions != nil {
		fallback = strings.TrimSpace(*requirements.DefaultPermissions)
	}
	if fallback == "" {
		implicit, ok := requirementDefaultPermissionProfile(allowed)
		if !ok {
			return fmt.Errorf("requirements.toml default_permissions must be set unless allowed_permission_profiles allows both `:workspace` and `:read-only`")
		}
		fallback = implicit
	}
	if !permissionProfileAllowedByRequirements(allowed, fallback) {
		return fmt.Errorf("requirements.toml default_permissions `%s` must be allowed by allowed_permission_profiles", fallback)
	}
	return nil
}

func browserUseRequirementsFromMap(values map[string]any) (*BrowserUseRequirements, error) {
	var out BrowserUseRequirements
	if nested, ok := mapAnyKey(values, "extension"); ok {
		extension, err := browserUseExtensionRequirementsFromMap(nested)
		if err != nil {
			return nil, err
		}
		out.Extension = extension
	}
	if value, ok := boolAnyKey(values, "allow_webmcp", "allowWebmcp"); ok {
		out.AllowWebmcp = &value
	}
	if value, ok := boolAnyKey(values, "bypass_network_sandbox_policy", "bypassNetworkSandboxPolicy"); ok {
		out.BypassNetworkSandboxPolicy = &value
	}
	if value, ok := boolAnyKey(values, "allow_history_access", "allowHistoryAccess"); ok {
		out.AllowHistoryAccess = &value
	}
	if value, ok := boolAnyKey(values, "disable_auto_review", "disableAutoReview"); ok {
		out.DisableAutoReview = &value
	}
	if value, ok := boolAnyKey(values, "allow_global_persistent_approval", "allowGlobalPersistentApproval"); ok {
		out.AllowGlobalPersistentApproval = &value
	}
	if nested, ok := mapAnyKey(values, "default_origin_policy", "defaultOriginPolicy"); ok {
		out.DefaultOriginPolicy = browserUseOriginPolicyFromMap(nested)
	}
	if nested, ok := mapAnyKey(values, "origins"); ok {
		out.Origins = browserUseOriginPoliciesFromMap(nested)
	}
	// Mirrors Rust BrowserUseRequirementsToml::is_empty: a browser_use table
	// without any set field (including an extension table with no headers) is
	// treated as absent.
	if browserUseRequirementsIsEmpty(&out) {
		return nil, nil
	}
	return &out, nil
}

// browserUseExtensionRequirementsFromMap parses
// `[browser_use.extension]` (Rust #51194). Malformed entries are rejected like
// Rust's `deny_unknown_fields` + required `name`/`value`.
func browserUseExtensionRequirementsFromMap(values map[string]any) (*BrowserUseExtensionRequirements, error) {
	var out BrowserUseExtensionRequirements
	raw, ok := anyKey(values, "request_headers", "requestHeaders")
	if !ok {
		return &out, nil
	}
	headers, err := requestHeadersFromAny(raw)
	if err != nil {
		return nil, err
	}
	out.RequestHeaders = &headers
	return &out, nil
}

func requestHeadersFromAny(value any) ([]RequestHeader, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("browser_use.extension.request_headers must be an array")
	}
	headers := make([]RequestHeader, 0, len(items))
	for i := range items {
		entry, ok := items[i].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("browser_use.extension.request_headers[%d] must be a table", i)
		}
		for key := range entry {
			if key != "name" && key != "value" {
				return nil, fmt.Errorf("browser_use.extension.request_headers[%d] has unknown field `%s`", i, key)
			}
		}
		name, nameOK := entry["name"].(string)
		headerValue, valueOK := entry["value"].(string)
		if !nameOK {
			return nil, fmt.Errorf("browser_use.extension.request_headers[%d] requires a string `name`", i)
		}
		if !valueOK {
			return nil, fmt.Errorf("browser_use.extension.request_headers[%d] requires a string `value`", i)
		}
		headers = append(headers, RequestHeader{Name: name, Value: headerValue})
	}
	return headers, nil
}

func browserUseRequirementsIsEmpty(r *BrowserUseRequirements) bool {
	if r == nil {
		return true
	}
	extensionEmpty := r.Extension == nil || r.Extension.RequestHeaders == nil
	return extensionEmpty &&
		r.AllowWebmcp == nil &&
		r.BypassNetworkSandboxPolicy == nil &&
		r.AllowHistoryAccess == nil &&
		r.DisableAutoReview == nil &&
		r.AllowGlobalPersistentApproval == nil &&
		r.DefaultOriginPolicy == nil &&
		len(r.Origins) == 0
}

func browserUseOriginPoliciesFromMap(values map[string]any) map[string]BrowserUseOriginPolicy {
	if values == nil {
		return nil
	}
	out := make(map[string]BrowserUseOriginPolicy, len(values))
	for name, nested := range values {
		if table, ok := nested.(map[string]any); ok {
			out[name] = *browserUseOriginPolicyFromMap(table)
		}
	}
	return out
}

func browserUseOriginPolicyFromMap(values map[string]any) *BrowserUseOriginPolicy {
	var out BrowserUseOriginPolicy
	if value, ok := allowDenyAnyKey(values, "access"); ok {
		out.Access = &value
	}
	if value, ok := allowDenyAnyKey(values, "downloads"); ok {
		out.Downloads = &value
	}
	if value, ok := allowDenyAnyKey(values, "uploads"); ok {
		out.Uploads = &value
	}
	if value, ok := allowDenyAnyKey(values, "full_cdp_access", "fullCdpAccess"); ok {
		out.FullCDPAccess = &value
	}
	if value, ok := allowDenyAnyKey(values, "auto_review", "autoReview"); ok {
		out.AutoReview = &value
	}
	if value, ok := boolAnyKey(values, "persistent_approval", "persistentApproval"); ok {
		out.PersistentApproval = &value
	}
	if value, ok := stringAnyKey(values, "access_approval_lifetime", "accessApprovalLifetime"); ok {
		lifetime := BrowserUseAccessApprovalLifetime(value)
		out.AccessApprovalLifetime = &lifetime
	}
	return &out
}

func allowDenyAnyKey(values map[string]any, keys ...string) (AllowDenyRequirement, bool) {
	for _, key := range keys {
		if raw, ok := values[key]; ok {
			value, ok := raw.(string)
			if !ok {
				return "", false
			}
			return AllowDenyRequirement(value), true
		}
	}
	return "", false
}

func inAppBrowserRequirementsFromMap(values map[string]any) *InAppBrowserRequirements {
	var out InAppBrowserRequirements
	if value, ok := boolAnyKey(values, "allow_external_browser_settings_import", "allowExternalBrowserSettingsImport"); ok {
		out.AllowExternalBrowserSettingsImport = &value
	}
	return &out
}

func ConfigRequirementsFromMap(values map[string]any) *ConfigRequirements {
	requirements, _ := configRequirementsFromMap(values)
	return requirements
}

func configRequirementsFromMap(values map[string]any) (*ConfigRequirements, error) {
	if len(values) == 0 {
		return nil, nil
	}
	remoteConfigs, err := parseRemoteSandboxConfigs(values)
	if err != nil {
		return nil, err
	}
	return configRequirementsFromMapWithResolver(values, remoteConfigs, nil)
}

// configRequirementsFromMapWithResolver is the shared core of
// configRequirementsFromMap and the deterministic hostname-injectable variant
// used by the parity differential (Rust apply_remote_sandbox_config takes the
// hostname explicitly; a nil resolver falls back to os.Hostname()).
func configRequirementsFromMapWithResolver(values map[string]any, remoteConfigs []RemoteSandboxConfig, resolver HostnameResolver) (*ConfigRequirements, error) {
	if len(values) == 0 {
		return nil, nil
	}
	if err := normalizeNetworkRequirementAliases(values); err != nil {
		return nil, err
	}
	var out ConfigRequirements
	if values, ok := stringListAnyKey(values, "allowed_approval_policies", "allowedApprovalPolicies"); ok {
		out.AllowedApprovalPolicies = make([]sandbox.AskForApproval, 0, len(values))
		for _, value := range values {
			out.AllowedApprovalPolicies = append(out.AllowedApprovalPolicies, sandbox.AskForApproval(value))
		}
	}
	if values, ok := stringListAnyKey(values, "allowed_approvals_reviewers", "allowedApprovalsReviewers"); ok {
		out.AllowedApprovalsReviewers = make([]ApprovalsReviewer, 0, len(values))
		for _, value := range values {
			out.AllowedApprovalsReviewers = append(out.AllowedApprovalsReviewers, ApprovalsReviewer(value))
		}
	}
	if values, ok := stringListAnyKey(values, "allowed_sandbox_modes", "allowedSandboxModes"); ok {
		out.AllowedSandboxModes = make([]sandbox.SandboxMode, 0, len(values))
		for _, value := range values {
			out.AllowedSandboxModes = append(out.AllowedSandboxModes, sandbox.SandboxMode(value))
		}
	}
	applyRemoteSandboxConfig(&out, remoteConfigs, resolver)
	if values, ok := stringListAnyKey(values, "allowed_windows_sandbox_implementations", "allowedWindowsSandboxImplementations"); ok {
		implementations, err := windowsSandboxImplementationsFromStrings(values)
		if err != nil {
			return nil, err
		}
		out.AllowedWindowsSandboxImplementations = implementations
	}
	// Rust ConfigRequirementsToml.windows (WindowsRequirementsToml): the managed
	// Windows sandbox implementation restriction. Rust #46554 removed the
	// sandbox_private_desktop setting (legacy sandboxes always use a private
	// desktop), so any value in the table is ignored.
	if nested, ok := mapAnyKey(values, "windows"); ok {
		implementations, present, err := windowsSandboxImplementationsFromMap(nested)
		if err != nil {
			return nil, err
		}
		if present {
			out.AllowedWindowsSandboxImplementations = implementations
		}
		// Rust #49642: `windows.allow_mxc = false` is a managed requirement that
		// rejects an explicit `windows.sandbox = "mxc"` and disables automatic
		// MXC selection (WindowsRequirementsToml.allow_mxc).
		if value, ok := boolAnyKey(nested, "allow_mxc", "allowMxc"); ok {
			out.AllowMXC = &value
		}
		if value, ok := boolAnyKey(nested, "require_mxc", "requireMxc"); ok {
			out.RequireMXC = &value
		}
	}
	if values, ok := boolMapAnyKey(values, "allowed_permission_profiles", "allowedPermissionProfiles"); ok {
		out.AllowedPermissionProfiles = values
	}
	if value, ok := stringAnyKey(values, "default_permissions", "defaultPermissions"); ok {
		out.DefaultPermissions = &value
	}
	// Rust ConfigRequirementsToml exact path/boolean requirements
	// (sqlite_home, log_dir, model_catalog_json, check_for_update_on_startup,
	// allow_login_shell) and the managed feedback switch.
	if value, ok := stringAnyKey(values, "sqlite_home", "sqliteHome"); ok {
		out.SQLiteHome = &value
	}
	if value, ok := boolAnyKey(values, "unsafe_enforce_sqlite_journal_mode", "unsafeEnforceSqliteJournalMode"); ok {
		out.UnsafeEnforceSQLiteJournalMode = &value
	}
	if value, ok := stringAnyKey(values, "log_dir", "logDir"); ok {
		out.LogDir = &value
	}
	if value, ok := stringAnyKey(values, "model_catalog_json", "modelCatalogJson"); ok {
		out.ModelCatalogJSON = &value
	}
	if value, ok := boolAnyKey(values, "check_for_update_on_startup", "checkForUpdateOnStartup"); ok {
		out.CheckForUpdateOnStartup = &value
	}
	if value, ok := boolAnyKey(values, "allow_login_shell", "allowLoginShell"); ok {
		out.AllowLoginShell = &value
	}
	if nested, ok := mapAnyKey(values, "feedback"); ok {
		if value, ok := boolAnyKey(nested, "enabled"); ok {
			out.Feedback = &FeedbackRequirements{Enabled: &value}
		}
	}
	if value, ok := stringAnyKey(values, "additional_developer_instructions", "additionalDeveloperInstructions"); ok {
		out.AdditionalDeveloperInstructions = &value
	}
	if value, ok := stringAnyKey(values, "guardian_policy_config", "guardianPolicyConfig"); ok {
		out.GuardianPolicyConfig = &value
	}
	if raw, ok := mapAnyKey(values, "rules"); ok {
		policy, err := rulesRequirementFromAny(raw)
		if err != nil {
			return nil, err
		}
		out.Rules = policy
	}
	if value, ok := stringAnyKey(values, "guardian_extra_policy", "guardianExtraPolicy"); ok {
		out.GuardianExtraPolicy = &value
	}
	if nested, ok := mapAnyKey(values, "permissions"); ok {
		out.Permissions = cloneMap(nested)
	}
	if values, ok := stringListAnyKey(values, "allowed_web_search_modes", "allowedWebSearchModes"); ok {
		out.AllowedWebSearchModes = make([]WebSearchMode, 0, len(values))
		for _, value := range values {
			out.AllowedWebSearchModes = append(out.AllowedWebSearchModes, WebSearchMode(value))
		}
	}
	if value, ok := boolAnyKey(values, "allow_managed_hooks_only", "allowManagedHooksOnly"); ok {
		out.AllowManagedHooksOnly = &value
	}
	if value, ok := boolAnyKey(values, "allow_browser_and_computer_use", "allowBrowserAndComputerUse"); ok {
		out.AllowBrowserAndComputerUse = &value
	}
	if value, ok := boolAnyKey(values, "allow_appshots", "allowAppshots"); ok {
		out.AllowAppshots = &value
	}
	if value, ok := boolAnyKey(values, "allow_remote_control", "allowRemoteControl"); ok {
		out.AllowRemoteControl = &value
	}
	if value, ok := boolAnyKey(values, "allow_local", "allowLocal"); ok {
		out.AllowLocal = &value
	}
	if nested, ok := mapAnyKey(values, "computer_use", "computerUse"); ok {
		out.ComputerUse = computerUseRequirementsFromMap(nested)
	}
	// Rust 2994f545a7 (#37132): local requirements.toml allowlists for login
	// methods and ChatGPT workspaces; these fields are ignored when they
	// appear in cloud-provided requirements.
	if values, ok := stringListAnyKey(values, "allowed_login_methods", "allowedLoginMethods"); ok {
		out.AllowedLoginMethods = make([]ForcedLoginMethod, 0, len(values))
		for _, value := range values {
			method := ForcedLoginMethod(strings.ToLower(strings.TrimSpace(value)))
			if method != ForcedLoginMethodAPI && method != ForcedLoginMethodChatGPT {
				// Rust deserializes the enum, so an unknown method fails the whole
				// requirements load instead of silently narrowing the policy (#45495).
				return nil, fmt.Errorf("invalid allowed_login_methods value %q: expected api or chatgpt", value)
			}
			out.AllowedLoginMethods = append(out.AllowedLoginMethods, method)
		}
	}
	if values, ok := stringListAnyKey(values, "allowed_chatgpt_workspaces", "allowedChatGPTWorkspaces"); ok {
		// An explicit empty list restricts ChatGPT logins to no workspace, which
		// differs from an absent key (#45495), so keep it non-nil.
		out.AllowedChatGPTWorkspaces = append([]string{}, values...)
	}
	// Rust 0f21cb3413 (#39043): exact managed authentication backend settings.
	// These are local-only requirements and are dropped from cloud layers in
	// applyCloudConfigBundle.
	if value, ok := stringAnyKey(values, "cli_auth_credentials_store", "cliAuthCredentialsStore"); ok {
		mode := AuthCredentialsStoreMode(strings.ToLower(strings.TrimSpace(value)))
		switch mode {
		case AuthCredentialsStoreFile, AuthCredentialsStoreKeyring, AuthCredentialsStoreAuto, AuthCredentialsStoreEphemeral:
			out.CliAuthCredentialsStore = &mode
		default:
			return nil, fmt.Errorf("invalid cli_auth_credentials_store mode %q: expected file, keyring, auto, or ephemeral", value)
		}
	}
	if value, ok := stringAnyKey(values, "chatgpt_base_url", "chatgptBaseUrl"); ok && strings.TrimSpace(value) != "" {
		baseURL := strings.TrimSpace(value)
		out.ChatgptBaseURL = &baseURL
	}
	// Rust ConfigRequirementsToml.config_server: a customer-hosted managed
	// configuration server is a local administration requirement.
	if nested, ok := mapAnyKey(values, "config_server", "configServer"); ok {
		server, err := ConfigServerFromMap(nested)
		if err != nil {
			return nil, fmt.Errorf("config_server: %w", err)
		}
		out.ConfigServer = server
	}
	// Rust #44650: managed model provider selection and definitions.
	if value, ok := stringAnyKey(values, "model_provider", "modelProvider"); ok && strings.TrimSpace(value) != "" {
		provider := strings.TrimSpace(value)
		out.ModelProvider = &provider
	}
	if providers, ok := stringListAnyKey(values, "allowed_model_providers", "allowedModelProviders"); ok {
		out.AllowedModelProviders = append([]string{}, providers...)
	}
	if nested, ok := mapAnyKey(values, "model_providers", "modelProviders"); ok && len(nested) > 0 {
		out.ModelProviders = cloneMap(nested)
	}
	if nested, ok := mapAnyKey(values, "browser_use", "browserUse"); ok {
		parsed, err := browserUseRequirementsFromMap(nested)
		if err != nil {
			return nil, err
		}
		out.BrowserUse = parsed
	}
	if nested, ok := mapAnyKey(values, "in_app_browser", "inAppBrowser"); ok {
		out.InAppBrowser = inAppBrowserRequirementsFromMap(nested)
	}
	if nested, ok := mapAnyKey(values, "auto_review", "autoReview"); ok {
		out.AutoReview = autoReviewRequirementsFromMap(nested)
	}
	if values, ok := boolMapAnyKey(values, "feature_requirements", "featureRequirements", "features"); ok {
		out.FeatureRequirements = values
	}
	runtimeAuthMode, runtimeEnabled, err := runtimeAuthModeRequirementFromMap(values)
	if err != nil {
		return nil, err
	}
	if runtimeAuthMode != nil {
		out.RuntimeAuthMode = runtimeAuthMode
	}
	if runtimeEnabled != nil {
		if out.FeatureRequirements == nil {
			out.FeatureRequirements = map[string]bool{}
		}
		out.FeatureRequirements["runtime_agent_instances"] = *runtimeEnabled
	}
	if nested, ok := mapAnyKey(values, "hooks"); ok {
		out.Hooks = managedHooksRequirementsFromMap(nested)
	}
	if value, ok := stringAnyKey(values, "enforce_residency", "enforceResidency"); ok {
		residency := ResidencyRequirement(value)
		out.EnforceResidency = &residency
	}
	if nested, ok := mapAnyKey(values, "network_proxy"); ok {
		out.Network = networkRequirementsFromMap(nested)
	}
	if nested, ok := mapAnyKey(values, "application"); ok {
		parsed, err := applicationRequirementsFromMap(nested)
		if err != nil {
			return nil, err
		}
		out.Application = parsed
	}
	if nested, ok := mapAnyKey(values, "models"); ok {
		out.Models = modelsRequirementsFromMap(nested)
	}
	if nested, ok := mapAnyKey(values, "mcp_servers", "mcpServers"); ok {
		parsed, err := mcpServerRequirementsFromMap(nested)
		if err != nil {
			return nil, err
		}
		out.MCPServers = parsed
	}
	if nested, ok := mapAnyKey(values, "plugins"); ok {
		parsed, err := pluginRequirementsFromMap(nested)
		if err != nil {
			return nil, err
		}
		out.Plugins = parsed
	}
	if nested, ok := mapAnyKey(values, "marketplaces"); ok {
		parsed, err := marketplaceRequirementsFromMap(nested)
		if err != nil {
			return nil, err
		}
		out.Marketplaces = parsed
	}
	if nested, ok := mapAnyKey(values, "otel"); ok {
		parsed, err := otelRequirementsFromMap(nested)
		if err != nil {
			return nil, err
		}
		out.Otel = parsed
	}
	if nested, ok := mapAnyKey(values, "apps"); ok {
		parsed, err := apps.AppsRequirementsFromMap(nested)
		if err != nil {
			return nil, err
		}
		out.Apps = parsed
	}
	if configRequirementsEmpty(&out) {
		return nil, nil
	}
	return &out, nil
}

func autoReviewRequirementsFromMap(values map[string]any) *AutoReviewRequirements {
	if len(values) == 0 {
		return nil
	}
	out := AutoReviewRequirements{}
	if values, ok := stringListAnyKey(values, "required_on_models", "requiredOnModels"); ok {
		out.RequiredOnModels = append([]string(nil), values...)
	}
	if values, ok := stringListAnyKey(values, "ignore_rules", "ignoreRules"); ok {
		out.IgnoreRules = append([]string(nil), values...)
	}
	if len(out.RequiredOnModels) == 0 && len(out.IgnoreRules) == 0 {
		return nil
	}
	return &out
}

func mcpServerRequirementsFromMap(values map[string]any) (map[string]MCPServerRequirement, error) {
	out := make(map[string]MCPServerRequirement, len(values))
	for name, raw := range values {
		table, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid MCP requirement %q: expected table", name)
		}
		requirement, err := mcpServerRequirementFromMap(table)
		if err != nil {
			return nil, fmt.Errorf("invalid MCP requirement %q: %w", name, err)
		}
		out[name] = requirement
	}
	return out, nil
}

func pluginRequirementsFromMap(values map[string]any) (map[string]PluginRequirements, error) {
	out := make(map[string]PluginRequirements, len(values))
	for pluginID, raw := range values {
		table, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid plugin requirement %q: expected table", pluginID)
		}
		var requirement PluginRequirements
		if servers, configured := mapAnyKey(table, "mcp_servers", "mcpServers"); configured {
			parsed, err := mcpServerRequirementsFromMap(servers)
			if err != nil {
				return nil, fmt.Errorf("invalid plugin requirement %q: %w", pluginID, err)
			}
			requirement.MCPServers = &parsed
		}
		out[pluginID] = requirement
	}
	return out, nil
}

func marketplaceRequirementsFromMap(values map[string]any) (*plugin.MarketplaceRequirements, error) {
	out := &plugin.MarketplaceRequirements{
		AllowedSources:    map[string]plugin.MarketplaceAllowedSource{},
		RequirementSource: managedRequirementSource,
	}
	for key := range values {
		switch key {
		case "restrict_to_allowed_sources", "restrictToAllowedSources", "allowed_sources", "allowedSources":
		default:
			return nil, fmt.Errorf("marketplaces has unknown field `%s`", key)
		}
	}
	if raw, ok := anyKey(values, "restrict_to_allowed_sources", "restrictToAllowedSources"); ok {
		restricted, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("marketplaces.restrict_to_allowed_sources must be a boolean")
		}
		out.RestrictToAllowedSources = &restricted
	}
	allowedSources, ok := mapAnyKey(values, "allowed_sources", "allowedSources")
	if !ok {
		if _, present := anyKey(values, "allowed_sources", "allowedSources"); present {
			return nil, fmt.Errorf("marketplaces.allowed_sources must be a table")
		}
		return out, nil
	}
	for key, raw := range allowedSources {
		table, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid marketplace allowed source `%s`: expected table", key)
		}
		allowed, err := marketplaceAllowedSourceFromMap(key, table)
		if err != nil {
			return nil, err
		}
		out.AllowedSources[key] = allowed
	}
	return out, nil
}

func marketplaceAllowedSourceFromMap(key string, values map[string]any) (plugin.MarketplaceAllowedSource, error) {
	var out plugin.MarketplaceAllowedSource
	for field := range values {
		switch field {
		case "source", "url", "ref", "host_pattern", "hostPattern", "path":
		default:
			return plugin.MarketplaceAllowedSource{}, fmt.Errorf("invalid marketplace allowed source `%s`: unknown field `%s`", key, field)
		}
	}
	if raw, ok := anyKey(values, "source"); ok {
		text, ok := raw.(string)
		if !ok {
			return plugin.MarketplaceAllowedSource{}, fmt.Errorf("invalid marketplace allowed source `%s`: source must be a string", key)
		}
		kind := plugin.MarketplaceAllowedSourceKind(strings.TrimSpace(text))
		switch kind {
		case plugin.MarketplaceAllowedSourceGit, plugin.MarketplaceAllowedSourceHostPattern, plugin.MarketplaceAllowedSourceLocal:
			out.Source = &kind
		default:
			return plugin.MarketplaceAllowedSource{}, fmt.Errorf("invalid marketplace allowed source `%s`: unsupported source `%s`", key, text)
		}
	}
	assignString := func(target **string, names ...string) error {
		raw, ok := anyKey(values, names...)
		if !ok {
			return nil
		}
		text, ok := raw.(string)
		if !ok {
			return fmt.Errorf("invalid marketplace allowed source `%s`: %s must be a string", key, names[0])
		}
		value := text
		*target = &value
		return nil
	}
	for _, field := range []struct {
		target **string
		names  []string
	}{
		{&out.URL, []string{"url"}},
		{&out.RefName, []string{"ref"}},
		{&out.HostPattern, []string{"host_pattern", "hostPattern"}},
		{&out.Path, []string{"path"}},
	} {
		if err := assignString(field.target, field.names...); err != nil {
			return plugin.MarketplaceAllowedSource{}, err
		}
	}
	return out, nil
}

func mcpServerRequirementFromMap(values map[string]any) (MCPServerRequirement, error) {
	identity, ok := mapAnyKey(values, "identity")
	if !ok || len(values) != 1 {
		return MCPServerRequirement{}, fmt.Errorf("identity table is required")
	}
	if command, ok := stringAnyKey(identity, "command"); ok {
		requirement := MCPServerRequirement{Identity: &MCPServerIdentity{Command: &command}}
		return requirement, requirement.Validate()
	}
	if rawURL, ok := stringAnyKey(identity, "url"); ok {
		requirement := MCPServerRequirement{Identity: &MCPServerIdentity{URL: &rawURL}}
		return requirement, requirement.Validate()
	}
	if command, ok := mapAnyKey(identity, "command"); ok {
		executable, _ := stringAnyKey(command, "executable")
		args, err := mcpServerValueMatchersFromAny(command["args"])
		if err != nil {
			return MCPServerRequirement{}, err
		}
		requirement := MCPServerRequirement{Command: &MCPServerCommandMatcher{Executable: executable, Args: args}}
		return requirement, requirement.Validate()
	}
	if urlMatcher, ok := mapAnyKey(identity, "url"); ok {
		matcher, err := mcpServerValueMatcherFromMap(urlMatcher)
		if err != nil {
			return MCPServerRequirement{}, err
		}
		requirement := MCPServerRequirement{URL: &matcher}
		return requirement, requirement.Validate()
	}
	return MCPServerRequirement{}, fmt.Errorf("identity requires command or url")
}

func mcpServerValueMatchersFromAny(raw any) ([]MCPServerValueMatcher, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("command args must be an array")
	}
	out := make([]MCPServerValueMatcher, 0, len(items))
	for index, rawItem := range items {
		table, ok := rawItem.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("command arg matcher %d must be a table", index)
		}
		matcher, err := mcpServerValueMatcherFromMap(table)
		if err != nil {
			return nil, fmt.Errorf("command arg matcher %d: %w", index, err)
		}
		out = append(out, matcher)
	}
	return out, nil
}

func mcpServerValueMatcherFromMap(values map[string]any) (MCPServerValueMatcher, error) {
	kind, _ := stringAnyKey(values, "match")
	matcher := MCPServerValueMatcher{Match: kind}
	switch kind {
	case "exact", "prefix":
		matcher.Value, _ = stringAnyKey(values, "value")
		if len(values) != 2 {
			return MCPServerValueMatcher{}, fmt.Errorf("%s matcher requires only match and value", kind)
		}
	case "regex":
		matcher.Expression, _ = stringAnyKey(values, "expression")
		if len(values) != 2 {
			return MCPServerValueMatcher{}, fmt.Errorf("regex matcher requires only match and expression")
		}
	default:
		return MCPServerValueMatcher{}, fmt.Errorf("unsupported matcher %q", kind)
	}
	return matcher, matcher.Validate()
}

func computerUseRequirementsFromMap(values map[string]any) *ComputerUseRequirements {
	var out ComputerUseRequirements
	if value, ok := boolAnyKey(values, "allow_locked_computer_use", "allowLockedComputerUse"); ok {
		out.AllowLockedComputerUse = &value
	}
	if value, ok := boolAnyKey(values, "allow_persistent_approval", "allowPersistentApproval"); ok {
		out.AllowPersistentApproval = &value
	}
	if value, ok := allowDenyAnyKey(values, "default_app_access", "defaultAppAccess"); ok {
		out.DefaultAppAccess = &value
	}
	if nested, ok := mapAnyKey(values, "macos"); ok {
		out.Macos = computerUseMacosRequirementsFromMap(nested)
	}
	if nested, ok := mapAnyKey(values, "windows"); ok {
		out.Windows = computerUseWindowsRequirementsFromMap(nested)
	}
	return &out
}

func computerUseMacosRequirementsFromMap(values map[string]any) *ComputerUseMacosRequirements {
	var out ComputerUseMacosRequirements
	if nested, ok := mapAnyKey(values, "bundle_ids", "bundleIds"); ok {
		out.BundleIDs = allowDenyMapFromMap(nested)
	}
	return &out
}

func computerUseWindowsRequirementsFromMap(values map[string]any) *ComputerUseWindowsRequirements {
	var out ComputerUseWindowsRequirements
	if nested, ok := mapAnyKey(values, "aumids"); ok {
		out.Aumids = allowDenyMapFromMap(nested)
	}
	if raw, ok := values["exes"]; ok {
		items, ok := raw.([]any)
		if !ok {
			items = nil
		}
		out.Exes = computerUseWindowsExesFromList(items)
	}
	return &out
}

func computerUseWindowsExesFromList(values []any) []ComputerUseWindowsExeRequirement {
	out := make([]ComputerUseWindowsExeRequirement, 0, len(values))
	for _, raw := range values {
		table, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		var item ComputerUseWindowsExeRequirement
		item.PublisherName, _ = stringAnyKey(table, "publisher_name", "publisherName")
		item.ProductName, _ = stringAnyKey(table, "product_name", "productName")
		if value, ok := stringAnyKey(table, "binary_name", "binaryName"); ok {
			item.BinaryName = &value
		}
		if value, ok := allowDenyAnyKey(table, "access"); ok {
			item.Access = value
		}
		out = append(out, item)
	}
	return out
}

func allowDenyMapFromMap(values map[string]any) map[string]AllowDenyRequirement {
	if values == nil {
		return nil
	}
	out := make(map[string]AllowDenyRequirement, len(values))
	for key, raw := range values {
		if value, ok := raw.(string); ok {
			out[key] = AllowDenyRequirement(value)
		}
	}
	return out
}

func managedHooksRequirementsFromMap(values map[string]any) *ManagedHooksRequirements {
	var out ManagedHooksRequirements
	if value, ok := stringAnyKey(values, "managed_dir", "managedDir"); ok {
		out.ManagedDir = &value
	}
	if value, ok := stringAnyKey(values, "windows_managed_dir", "windowsManagedDir"); ok {
		out.WindowsManagedDir = &value
	}
	out.PreToolUse = hookGroupsAnyKey(values, "PreToolUse", "pre_tool_use", "preToolUse")
	out.PermissionRequest = hookGroupsAnyKey(values, "PermissionRequest", "permission_request", "permissionRequest")
	out.PostToolUse = hookGroupsAnyKey(values, "PostToolUse", "post_tool_use", "postToolUse")
	out.PreCompact = hookGroupsAnyKey(values, "PreCompact", "pre_compact", "preCompact")
	out.PostCompact = hookGroupsAnyKey(values, "PostCompact", "post_compact", "postCompact")
	out.SessionStart = hookGroupsAnyKey(values, "SessionStart", "session_start", "sessionStart")
	out.SessionEnd = hookGroupsAnyKey(values, "SessionEnd", "session_end", "sessionEnd")
	out.UserPromptSubmit = hookGroupsAnyKey(values, "UserPromptSubmit", "user_prompt_submit", "userPromptSubmit")
	out.SubagentStart = hookGroupsAnyKey(values, "SubagentStart", "subagent_start", "subagentStart")
	out.SubagentStop = hookGroupsAnyKey(values, "SubagentStop", "subagent_stop", "subagentStop")
	out.Stop = hookGroupsAnyKey(values, "Stop", "stop")
	return &out
}

func networkRequirementsFromMap(values map[string]any) *NetworkRequirements {
	var out NetworkRequirements
	if value, ok := boolAnyKey(values, "enabled"); ok {
		out.Enabled = &value
	}
	if value, ok := uint16AnyKey(values, "http_port", "httpPort"); ok {
		out.HTTPPort = &value
	}
	if value, ok := uint16AnyKey(values, "socks_port", "socksPort"); ok {
		out.SOCKSPort = &value
	}
	if value, ok := boolAnyKey(values, "transparent_tcp", "transparentTcp"); ok {
		out.TransparentTCP = &value
	}
	if value, ok := boolAnyKey(values, "allow_upstream_proxy", "allowUpstreamProxy"); ok {
		out.AllowUpstreamProxy = &value
	}
	if value, ok := boolAnyKey(values, "dangerously_allow_non_loopback_proxy", "dangerouslyAllowNonLoopbackProxy"); ok {
		out.DangerouslyAllowNonLoopbackProxy = &value
	}
	if value, ok := boolAnyKey(values, "dangerously_allow_all_unix_sockets", "dangerouslyAllowAllUnixSockets"); ok {
		out.DangerouslyAllowAllUnixSockets = &value
	}
	if value, ok := networkPermissionMapAnyKey(values, "domains"); ok {
		out.Domains = value
	}
	if value, ok := stringListAnyKey(values, "review_domains", "reviewDomains"); ok {
		out.ReviewDomains = value
	}
	if value, ok := boolAnyKey(values, "managed_allowed_domains_only", "managedAllowedDomainsOnly"); ok {
		out.ManagedAllowedDomainsOnly = &value
	}
	if value, ok := stringListAnyKey(values, "allowed_domains", "allowedDomains"); ok {
		out.AllowedDomains = value
	}
	if value, ok := stringListAnyKey(values, "denied_domains", "deniedDomains"); ok {
		out.DeniedDomains = value
	}
	if value, ok := networkPermissionMapAnyKey(values, "unix_sockets", "unixSockets"); ok {
		out.UnixSockets = value
	}
	if value, ok := stringListAnyKey(values, "allow_unix_sockets", "allowUnixSockets"); ok {
		out.AllowUnixSockets = value
	}
	if value, ok := boolAnyKey(values, "allow_local_binding", "allowLocalBinding"); ok {
		out.AllowLocalBinding = &value
	}
	if value, ok := values["header_injections"]; ok {
		out.HeaderInjections = networkHeaderInjectionsFromAny(value)
	}
	normalizeLegacyNetworkRequirements(&out)
	return &out
}

func networkHeaderInjectionsFromAny(value any) []NetworkHeaderInjection {
	switch raw := value.(type) {
	case []map[string]any:
		out := make([]NetworkHeaderInjection, 0, len(raw))
		for _, entry := range raw {
			out = append(out, networkHeaderInjectionFromMap(entry))
		}
		return out
	case []any:
		out := make([]NetworkHeaderInjection, 0, len(raw))
		for _, entry := range raw {
			if table, ok := entry.(map[string]any); ok {
				out = append(out, networkHeaderInjectionFromMap(table))
			}
		}
		return out
	default:
		return nil
	}
}

func networkHeaderInjectionFromMap(values map[string]any) NetworkHeaderInjection {
	var out NetworkHeaderInjection
	if value, ok := stringAnyKey(values, "host"); ok {
		out.Host = value
	}
	out.Methods, _ = stringListAnyKey(values, "methods")
	out.PathPrefixes, _ = stringListAnyKey(values, "path_prefixes", "pathPrefixes")
	out.Headers = map[string]string{}
	if raw, ok := values["headers"]; ok {
		if table, ok := raw.(map[string]any); ok {
			for name, value := range table {
				if header, ok := value.(string); ok {
					out.Headers[name] = header
				}
			}
		}
	}
	return out
}

func validateNetworkRequirementsTOML(values map[string]any) error {
	if _, hasDomains := values["domains"]; hasDomains {
		if _, hasAllowed := values["allowed_domains"]; hasAllowed {
			return fmt.Errorf("`domains` cannot be combined with legacy `allowed_domains` or `denied_domains` in managed network requirements")
		}
		if _, hasDenied := values["denied_domains"]; hasDenied {
			return fmt.Errorf("`domains` cannot be combined with legacy `allowed_domains` or `denied_domains` in managed network requirements")
		}
	}
	if _, hasUnixSockets := values["unix_sockets"]; hasUnixSockets {
		if _, hasLegacy := values["allow_unix_sockets"]; hasLegacy {
			return fmt.Errorf("`unix_sockets` cannot be combined with legacy `allow_unix_sockets` in managed network requirements")
		}
	}

	for _, key := range []string{
		"enabled",
		"transparent_tcp",
		"allow_upstream_proxy",
		"dangerously_allow_non_loopback_proxy",
		"dangerously_allow_all_unix_sockets",
		"managed_allowed_domains_only",
		"allow_local_binding",
	} {
		if raw, ok := values[key]; ok {
			if _, ok := raw.(bool); !ok {
				return fmt.Errorf("invalid type for network_proxy.%s: expected boolean", key)
			}
		}
	}
	for _, key := range []string{"http_port", "socks_port"} {
		if raw, ok := values[key]; ok {
			if _, ok := strictTOMLUint16(raw); !ok {
				return fmt.Errorf("invalid value for network_proxy.%s: expected an integer from 0 through 65535", key)
			}
		}
	}
	for _, key := range []string{"allowed_domains", "denied_domains", "allow_unix_sockets"} {
		if raw, ok := values[key]; ok {
			if !strictTOMLStringList(raw) {
				return fmt.Errorf("invalid type for network_proxy.%s: expected an array of strings", key)
			}
		}
	}
	for _, key := range []string{"domains", "unix_sockets"} {
		if raw, ok := values[key]; ok {
			if err := validateNetworkPermissionTable(key, raw); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateNetworkPermissionTable(key string, raw any) error {
	values, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("invalid type for network_proxy.%s: expected table", key)
	}
	for pattern, rawPermission := range values {
		permission, ok := rawPermission.(string)
		if !ok || (permission != string(NetworkAllow) && permission != string(NetworkDeny)) {
			return fmt.Errorf("invalid value for network_proxy.%s.%s: expected `allow` or `deny`", key, pattern)
		}
	}
	return nil
}

func strictTOMLUint16(value any) (uint16, bool) {
	switch value := value.(type) {
	case int64:
		if value >= 0 && value <= 65535 {
			return uint16(value), true
		}
	case uint64:
		if value <= 65535 {
			return uint16(value), true
		}
	}
	return 0, false
}

func strictTOMLStringList(value any) bool {
	items, ok := value.([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		if _, ok := item.(string); !ok {
			return false
		}
	}
	return true
}

func normalizeLegacyNetworkRequirements(out *NetworkRequirements) {
	if out == nil {
		return
	}
	if out.Domains == nil && (out.AllowedDomains != nil || out.DeniedDomains != nil) {
		entries := make(map[string]NetworkPermission, len(out.AllowedDomains)+len(out.DeniedDomains))
		for _, pattern := range out.AllowedDomains {
			entries[pattern] = NetworkAllow
		}
		for _, pattern := range out.DeniedDomains {
			entries[pattern] = NetworkDeny
		}
		if len(entries) > 0 {
			out.Domains = entries
		}
	}
	out.AllowedDomains = nil
	out.DeniedDomains = nil
	if out.UnixSockets == nil && out.AllowUnixSockets != nil {
		entries := make(map[string]NetworkPermission, len(out.AllowUnixSockets))
		for _, path := range out.AllowUnixSockets {
			entries[path] = NetworkAllow
		}
		if len(entries) > 0 {
			out.UnixSockets = entries
		}
	}
	out.AllowUnixSockets = nil
}

func applicationRequirementsFromMap(values map[string]any) (*ApplicationRequirements, error) {
	if len(values) == 0 {
		return nil, nil
	}
	nested, ok := mapAnyKey(values, "network")
	if !ok {
		return nil, nil
	}
	network, err := applicationNetworkRequirementsFromMap(nested)
	if err != nil {
		return nil, err
	}
	return &ApplicationRequirements{Network: network}, nil
}

func applicationNetworkRequirementsFromMap(values map[string]any) (*ApplicationNetworkRequirements, error) {
	enabled := true
	if value, ok := boolAnyValue(values["enabled"]); ok {
		enabled = value
	}
	domains := map[string]NetworkPermission{}
	if raw, ok := values["domains"]; ok {
		nested, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("application.network.domains must be a table")
		}
		for domain, rawPermission := range nested {
			normalized, err := normalizeApplicationNetworkDomain(domain)
			if err != nil {
				return nil, err
			}
			permission, ok := networkPermissionFromAny(rawPermission)
			if !ok {
				return nil, fmt.Errorf("application.network.domains.%s must be \"allow\" or \"deny\"", domain)
			}
			if _, exists := domains[normalized]; exists {
				return nil, fmt.Errorf("duplicate application.network domain after normalization: %q", domain)
			}
			domains[normalized] = permission
		}
	}
	return &ApplicationNetworkRequirements{Enabled: enabled, Domains: domains}, nil
}

func normalizeApplicationNetworkDomain(domain string) (string, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	domain = strings.TrimSuffix(domain, ".")
	if len(domain) > 253 {
		return "", fmt.Errorf("application.network.domains requires exact ASCII domain names without URLs, ports, or wildcards")
	}
	for _, label := range strings.Split(domain, ".") {
		if len(label) == 0 || len(label) > 63 {
			return "", fmt.Errorf("application.network.domains requires exact ASCII domain names without URLs, ports, or wildcards")
		}
		for i, r := range label {
			valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
			if !valid || (i == 0 && r == '-') || (i == len(label)-1 && r == '-') {
				return "", fmt.Errorf("application.network.domains requires exact ASCII domain names without URLs, ports, or wildcards")
			}
		}
	}
	return domain, nil
}

func networkPermissionFromAny(value any) (NetworkPermission, bool) {
	raw, ok := value.(string)
	if !ok {
		return "", false
	}
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case string(NetworkAllow):
		return NetworkAllow, true
	case string(NetworkDeny):
		return NetworkDeny, true
	default:
		return "", false
	}
}

func modelsRequirementsFromMap(values map[string]any) *ModelsRequirements {
	var out ModelsRequirements
	if nested, ok := mapAnyKey(values, "new_thread", "newThread"); ok {
		models := &NewThreadModelDefaults{}
		if value, ok := stringAnyKey(nested, "model"); ok {
			models.Model = &value
		}
		if value, ok := stringAnyKey(nested, "model_reasoning_effort", "modelReasoningEffort"); ok {
			models.ModelReasoningEffort = &value
		}
		if value, ok := stringAnyKey(nested, "service_tier", "serviceTier"); ok {
			models.ServiceTier = &value
		}
		out.NewThread = models
	}
	return &out
}

func hookGroupsAnyKey(values map[string]any, keys ...string) []ConfiguredHookGroup {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]ConfiguredHookGroup, 0, len(items))
	for _, item := range items {
		groupMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		group := ConfiguredHookGroup{}
		if value, ok := stringAnyKey(groupMap, "matcher"); ok {
			group.Matcher = &value
		}
		if hooks, ok := hookHandlersAnyKey(groupMap, "hooks"); ok {
			group.Hooks = hooks
		}
		out = append(out, group)
	}
	return out
}

func hookHandlersAnyKey(values map[string]any, keys ...string) ([]ConfiguredHookHandler, bool) {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return nil, false
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	out := make([]ConfiguredHookHandler, 0, len(items))
	for _, item := range items {
		handlerMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		handler := ConfiguredHookHandler{}
		if value, ok := stringAnyKey(handlerMap, "type"); ok {
			handler.Type = value
		}
		if value, ok := stringAnyKey(handlerMap, "command"); ok {
			handler.Command = value
		}
		if value, ok := stringAnyKey(handlerMap, "command_windows", "commandWindows"); ok {
			handler.CommandWindows = &value
		}
		if value, ok := stringAnyKey(handlerMap, "server"); ok {
			handler.Server = value
		}
		if value, ok := stringAnyKey(handlerMap, "tool"); ok {
			handler.Tool = value
		}
		if value, ok := mapAnyKey(handlerMap, "input"); ok {
			handler.Input = cloneMap(value)
		}
		if value, ok := uint64AnyKey(handlerMap, "timeout_sec", "timeoutSec", "timeout"); ok {
			handler.TimeoutSec = &value
		}
		if value, ok := boolAnyKey(handlerMap, "async"); ok {
			handler.Async = value
		}
		if value, ok := stringAnyKey(handlerMap, "status_message", "statusMessage"); ok {
			handler.StatusMessage = &value
		}
		if value, ok := uint64AnyKey(handlerMap, "additional_context_limit", "additionalContextLimit"); ok {
			handler.AdditionalContextLimit = &value
		}
		if value, ok := stringAnyKey(handlerMap, "onFailure", "on_failure"); ok {
			// Rust's HookFailurePolicy enum accepts only these two values.
			switch value {
			case "continue", "block":
				handler.OnFailure = &value
			}
		}
		out = append(out, handler)
	}
	return out, true
}

func configRequirementsEmpty(value *ConfigRequirements) bool {
	return value == nil ||
		(value.AllowedApprovalPolicies == nil &&
			value.AllowedApprovalsReviewers == nil &&
			value.AllowedSandboxModes == nil &&
			value.AllowedWindowsSandboxImplementations == nil &&
			value.AllowMXC == nil &&
			value.RequireMXC == nil &&
			value.AllowedPermissionProfiles == nil &&
			value.DefaultPermissions == nil &&
			value.AdditionalDeveloperInstructions == nil &&
			value.GuardianPolicyConfig == nil &&
			value.GuardianExtraPolicy == nil &&
			value.Rules == nil &&
			value.Permissions == nil &&
			value.AllowedWebSearchModes == nil &&
			value.AllowManagedHooksOnly == nil &&
			value.AllowBrowserAndComputerUse == nil &&
			value.AllowAppshots == nil &&
			value.AllowRemoteControl == nil &&
			value.AllowLocal == nil &&
			value.ComputerUse == nil &&
			value.BrowserUse == nil &&
			value.InAppBrowser == nil &&
			value.AutoReview == nil &&
			value.FeatureRequirements == nil &&
			value.Hooks == nil &&
			value.EnforceResidency == nil &&
			value.Application == nil &&
			value.Network == nil &&
			value.Models == nil &&
			otelRequirementsEmpty(value.Otel) &&
			value.AllowedLoginMethods == nil &&
			value.AllowedChatGPTWorkspaces == nil &&
			value.CliAuthCredentialsStore == nil &&
			value.ChatgptBaseURL == nil &&
			value.ConfigServer == nil &&
			value.ModelProvider == nil &&
			value.AllowedModelProviders == nil &&
			value.ModelProviders == nil &&
			value.SQLiteHome == nil &&
			value.UnsafeEnforceSQLiteJournalMode == nil &&
			value.LogDir == nil &&
			value.ModelCatalogJSON == nil &&
			value.CheckForUpdateOnStartup == nil &&
			value.AllowLoginShell == nil &&
			value.Feedback == nil &&
			value.MCPServers == nil &&
			value.Plugins == nil &&
			value.Marketplaces.IsEmpty() &&
			len(value.Apps) == 0)
}

// windowsSandboxImplementationsFromMap parses
// `[windows] allowed_sandbox_implementations` (Rust WindowsRequirementsToml).
// An empty list is rejected, mirroring Rust's ConstraintError::empty_field, and
// entries are validated against Rust's implementation enum instead of being
// stored verbatim.
func windowsSandboxImplementationsFromMap(values map[string]any) ([]WindowsSandboxImplementation, bool, error) {
	raw, ok := anyKey(values, "allowed_sandbox_implementations", "allowedSandboxImplementations")
	if !ok {
		return nil, false, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, false, fmt.Errorf("windows.allowed_sandbox_implementations must be a list")
	}
	if len(list) == 0 {
		return nil, false, fmt.Errorf("windows.allowed_sandbox_implementations must not be empty")
	}
	out := make([]WindowsSandboxImplementation, 0, len(list))
	for _, item := range list {
		value, ok := item.(string)
		if !ok {
			return nil, false, fmt.Errorf("windows.allowed_sandbox_implementations entries must be strings")
		}
		implementation, err := ParseWindowsSandboxImplementation(value)
		if err != nil {
			return nil, false, err
		}
		out = append(out, implementation)
	}
	return out, true, nil
}

// windowsSandboxImplementationsFromStrings validates the app-server wire
// spelling of the allowed-implementation list.
func windowsSandboxImplementationsFromStrings(values []string) ([]WindowsSandboxImplementation, error) {
	out := make([]WindowsSandboxImplementation, 0, len(values))
	for _, value := range values {
		implementation, err := ParseWindowsSandboxImplementation(value)
		if err != nil {
			return nil, err
		}
		out = append(out, implementation)
	}
	return out, nil
}

func mapAnyKey(values map[string]any, keys ...string) (map[string]any, bool) {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return nil, false
	}
	nested, ok := raw.(map[string]any)
	return nested, ok
}

func stringAnyKey(values map[string]any, keys ...string) (string, bool) {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return "", false
	}
	value, ok := raw.(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(value), true
}

func boolAnyKey(values map[string]any, keys ...string) (bool, bool) {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return false, false
	}
	switch value := raw.(type) {
	case bool:
		return value, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		if err == nil {
			return parsed, true
		}
	}
	return false, false
}

func uint16AnyKey(values map[string]any, keys ...string) (uint16, bool) {
	parsed, ok := uint64AnyKey(values, keys...)
	if !ok || parsed > 65535 {
		return 0, false
	}
	return uint16(parsed), true
}

func uint64AnyKey(values map[string]any, keys ...string) (uint64, bool) {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return 0, false
	}
	switch value := raw.(type) {
	case int64:
		if value >= 0 {
			return uint64(value), true
		}
	case int:
		if value >= 0 {
			return uint64(value), true
		}
	case uint64:
		return value, true
	case string:
		parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		if err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func stringListAnyKey(values map[string]any, keys ...string) ([]string, bool) {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return nil, false
	}
	out := stringListFromConfigValue(raw)
	if out == nil {
		return []string{}, true
	}
	return out, true
}

func boolMapAnyKey(values map[string]any, keys ...string) (map[string]bool, bool) {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return nil, false
	}
	nested, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	out := make(map[string]bool, len(nested))
	for key, rawValue := range nested {
		if value, ok := boolAnyValue(rawValue); ok {
			out[key] = value
		}
	}
	return out, true
}

func networkPermissionMapAnyKey(values map[string]any, keys ...string) (map[string]NetworkPermission, bool) {
	raw, ok := anyKey(values, keys...)
	if !ok {
		return nil, false
	}
	nested, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	out := make(map[string]NetworkPermission, len(nested))
	for key, rawValue := range nested {
		value, ok := rawValue.(string)
		if !ok {
			continue
		}
		switch strings.TrimSpace(strings.ToLower(value)) {
		case string(NetworkAllow):
			out[key] = NetworkAllow
		case string(NetworkDeny):
			out[key] = NetworkDeny
		}
	}
	return out, true
}

func boolAnyValue(value any) (bool, bool) {
	switch typed := value.(type) {
	case bool:
		return typed, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(typed))
		return parsed, err == nil
	default:
		return false, false
	}
}

func anyKey(values map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if value, ok := values[key]; ok {
			return value, true
		}
	}
	return nil, false
}
