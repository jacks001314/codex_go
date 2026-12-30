package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"codex_go/network"
)

const (
	DefaultStreamIdleTimeoutMS       uint64 = 300000
	DefaultStreamMaxRetries          uint64 = 5
	DefaultRequestMaxRetries         uint64 = 4
	DefaultWebsocketConnectTimeoutMS uint64 = 15000
	DefaultProviderAuthTimeoutMS     uint64 = 5000
	DefaultProviderAuthRefreshMS     uint64 = 300000
	// DefaultAWSCredentialExportTimeoutMS mirrors Rust
	// DEFAULT_AWS_CREDENTIAL_EXPORT_TIMEOUT_MS (#44028).
	DefaultAWSCredentialExportTimeoutMS uint64 = 30000
	// MaxAWSCredentialExportOutputBytes bounds credential-export command output
	// (Rust MAX_CREDENTIAL_OUTPUT_BYTES).
	MaxAWSCredentialExportOutputBytes        = 64 * 1024
	MaxStreamMaxRetries               uint64 = 100
	MaxRequestMaxRetries              uint64 = 100

	OpenAIProviderID                 = "openai"
	OpenAIProviderName               = "OpenAI"
	OpenAIActorAuthorizationHeader   = "x-openai-actor-authorization"
	ChatGPTCodexBaseURL              = "https://chatgpt.com/backend-api/codex"
	AmazonBedrockProviderID          = "amazon-bedrock"
	AmazonBedrockProviderName        = "Amazon Bedrock"
	AmazonBedrockRuntimeProviderID   = "amazon-bedrock-runtime"
	AmazonBedrockRuntimeProviderName = "Amazon Bedrock Runtime"
	AmazonBedrockDefaultBaseURL      = "https://bedrock-mantle.us-east-1.api.aws/openai/v1"
	AmazonBedrockBearerTokenEnv      = "AWS_BEARER_TOKEN_BEDROCK"
	AmazonBedrockMantleServiceName   = "bedrock-mantle"
	// AmazonBedrockRuntimeServiceName mirrors Rust BEDROCK_RUNTIME_SERVICE_NAME
	// (amazon_bedrock/runtime.rs, #38470 d5e256ceb2): the regional
	// `bedrock-runtime` endpoint is signed with SigV4 service `bedrock`, not the
	// Mantle front door's `bedrock-mantle`.
	AmazonBedrockRuntimeServiceName = "bedrock"
	AmazonBedrockMantleClientHeader = "x-amzn-mantle-client-agent"
	AmazonBedrockMantleClientValue  = "codex"
	AmazonBedrockGPT55ModelID       = "openai.gpt-5.5"
	AmazonBedrockGPT56SolModelID    = "openai.gpt-5.6-sol"
	AmazonBedrockGPT56TerraModelID  = "openai.gpt-5.6-terra"
	AmazonBedrockGPT56LunaModelID   = "openai.gpt-5.6-luna"
	// AmazonBedrockGPT61SolModelID/GPT6SolModelID/GPT6LunaModelID are the
	// Bedrock slugs for the bundled GPT-6 generation: Rust #47347
	// (df30941072) added GPT-6 Sol and Luna, Rust #49339 (a6e9eaa9bd) added
	// GPT-6.1 Sol.
	AmazonBedrockGPT61SolModelID = "openai.gpt-6.1-sol"
	// AmazonBedrockGPT61TerraModelID is the Bedrock slug for GPT-6.1 Terra
	// (Rust #57293).
	AmazonBedrockGPT61TerraModelID = "openai.gpt-6.1-terra"
	// AmazonBedrockGPT62SolModelID / AmazonBedrockGPT62AstraModelID are the
	// Bedrock slugs Rust #62106 added alongside the bundled GPT-6.2 entries.
	AmazonBedrockGPT62SolModelID   = "openai.gpt-6.2-sol"
	AmazonBedrockGPT62AstraModelID = "openai.gpt-6.2-astra"
	// AmazonBedrockGPT63AstraModelID is the Bedrock slug for the bundled
	// GPT-6.3 Astra entry (Rust #67276), which leads both Bedrock catalogs.
	AmazonBedrockGPT63AstraModelID = "openai.gpt-6.3-astra"
	AmazonBedrockGPT6SolModelID    = "openai.gpt-6-sol"
	AmazonBedrockGPT6LunaModelID   = "openai.gpt-6-luna"
	// AmazonBedrockGPT6AstraModelID is the Bedrock slug for the bundled
	// gpt-6-astra model (Rust #42619).
	AmazonBedrockGPT6AstraModelID = "openai.gpt-6-astra"
	// AmazonBedrockRuntimeGlobalGPT56LunaModelID /
	// AmazonBedrockRuntimeGlobalGPT56TerraModelID mirror Rust
	// AMAZON_BEDROCK_RUNTIME_GLOBAL_GPT_5_6_LUNA_MODEL_ID /
	// AMAZON_BEDROCK_RUNTIME_GLOBAL_GPT_5_6_TERRA_MODEL_ID
	// (model-provider-info/src/lib.rs, #38470): the `global.` cross-region
	// variants the Bedrock Runtime endpoint prefers for background work.
	AmazonBedrockRuntimeGlobalGPT56LunaModelID  = "global.openai.gpt-5.6-luna"
	AmazonBedrockRuntimeGlobalGPT56TerraModelID = "global.openai.gpt-5.6-terra"
	// Google Cloud Vertex AI's OpenAI-compatible provider (Rust #56265).
	GCPProviderID                           = "gcp"
	GCPProviderName                         = "Google Cloud Vertex AI"
	GCPDefaultLocation                      = "global"
	GCPProjectEnvVar                        = "GOOGLE_CLOUD_PROJECT"
	GCPLocationEnvVar                       = "GOOGLE_CLOUD_LOCATION"
	GCPCredentialFileEnvVar                 = "GOOGLE_APPLICATION_CREDENTIALS"
	GCPAuthCommandTimeoutMS                 = 30_000
	GCPAuthRefreshMS                        = 3_000_000
	LegacyOllamaChatProviderID              = "ollama-chat"
	OllamaChatProviderRemovedMessage        = "`ollama-chat` is no longer supported.\nHow to fix: replace `ollama-chat` with `ollama` in `model_provider`, `oss_provider`, or `--local-provider`.\nMore info: https://github.com/openai/codex/discussions/7782"
	LMStudioOSSProviderID                   = "lmstudio"
	OllamaOSSProviderID                     = "ollama"
	DefaultLMStudioPort              uint16 = 1234
	DefaultOllamaPort                uint16 = 11434
)

const chatWireAPIRemovedMessage = "`wire_api = \"chat\"` is no longer supported.\nHow to fix: set `wire_api = \"responses\"` in your provider config.\nMore info: https://github.com/openai/codex/discussions/7782"

type WireAPI string

const (
	WireAPIResponses WireAPI = "responses"
)

func ParseWireAPI(value string) (WireAPI, error) {
	switch strings.TrimSpace(strings.ToLower(value)) {
	case "", string(WireAPIResponses):
		return WireAPIResponses, nil
	case "chat":
		return "", errors.New(chatWireAPIRemovedMessage)
	default:
		return "", fmt.Errorf("unknown wire_api %q", value)
	}
}

func ValidateProviderID(providerID string) error {
	if strings.TrimSpace(providerID) == LegacyOllamaChatProviderID {
		return errors.New(OllamaChatProviderRemovedMessage)
	}
	return nil
}

type ProviderAuthInfo struct {
	Command           string   `json:"command,omitempty"`
	Args              []string `json:"args,omitempty"`
	TimeoutMS         uint64   `json:"timeout_ms,omitempty"`
	RefreshIntervalMS uint64   `json:"refresh_interval_ms,omitempty"`
	CWD               string   `json:"cwd,omitempty"`
	// Env carries extra environment variables for the auth command. It is
	// runtime-only: GCP's credential_file is passed as
	// GOOGLE_APPLICATION_CREDENTIALS here without changing the parent process
	// environment (Rust #57188).
	Env map[string]string `json:"-"`
}

// Format redacts provider authentication command arguments from diagnostic
// output while preserving them for JSON serialization and execution.
func (p ProviderAuthInfo) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "model.ProviderAuthInfo{Command:%q, Args:%s, TimeoutMS:%d, RefreshIntervalMS:%d, CWD:%q}",
		p.Command, redactedFormatValue, p.TimeoutMS, p.RefreshIntervalMS, p.CWD)
}

type ProviderAWSAuthInfo struct {
	Profile string `json:"profile,omitempty"`
	Region  string `json:"region,omitempty"`
	// CredentialExport mirrors Rust #44028: a command whose JSON output supplies
	// SigV4 signing credentials for Amazon Bedrock.
	CredentialExport *ProviderCredentialExportInfo `json:"credential_export,omitempty"`
	// AuthRefresh mirrors Rust #39410: an `aws` command that refreshes
	// expired AWS SDK credentials for Bedrock sessions, plus a timeout.
	AuthRefresh *ProviderAuthRefreshInfo `json:"auth_refresh,omitempty"`
}

type ProviderCredentialExportInfo struct {
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	TimeoutMS uint64   `json:"timeout_ms,omitempty"`
}

// Format redacts credential-export arguments from diagnostic output.
func (c ProviderCredentialExportInfo) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "model.ProviderCredentialExportInfo{Command:%q, Args:%s, TimeoutMS:%d}",
		c.Command, redactedFormatValue, c.TimeoutMS)
}

// ValidateCredentialExport mirrors Rust ModelProviderInfo::validate (#44028):
// credential export must not be combined with a shared profile, and its
// command must be a non-empty absolute path or bare executable name.
func (a *ProviderAWSAuthInfo) ValidateCredentialExport() error {
	if a == nil || a.CredentialExport == nil {
		return nil
	}
	if strings.TrimSpace(a.Profile) != "" {
		return errors.New("provider aws.credential_export cannot be combined with aws.profile")
	}
	if strings.TrimSpace(a.CredentialExport.Command) == "" {
		return errors.New("provider aws.credential_export.command must not be empty")
	}
	if !providerCommandIsAbsoluteOrBare(a.CredentialExport.Command) {
		return errors.New("provider aws.credential_export.command must be an absolute path or a bare executable name")
	}
	return nil
}

type ProviderAuthRefreshInfo struct {
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	TimeoutMS uint64   `json:"timeout_ms,omitempty"`
}

// Format redacts auth-refresh arguments from diagnostic output.
func (a ProviderAuthRefreshInfo) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "model.ProviderAuthRefreshInfo{Command:%q, Args:%s, TimeoutMS:%d}",
		a.Command, redactedFormatValue, a.TimeoutMS)
}

// CurrentUserSpend is the decoded monthly gateway usage response (Rust
// codex-api endpoint::CurrentUserSpend). It preserves decimal strings and only
// accepts the exact wire shape documented by Rust: one UTC monthly period with
// USD amounts and a valid positive duration.
type CurrentUserSpend struct {
	UsedUSD     string
	LimitUSD    string
	UsedPercent *int32
	Reached     bool
	PeriodStart int64
	ResetsAt    int64
}

type currentUserSpendWire struct {
	Reached      *bool                     `json:"reached"`
	UsagePeriods *[]currentUsagePeriodWire `json:"usage_periods"`
}

type currentUsagePeriodWire struct {
	Period              *string             `json:"period"`
	PeriodStart         *int64              `json:"period_start"`
	PeriodEnd           *int64              `json:"period_end"`
	CurrentUsageAmount  *currentUsageAmount `json:"current_usage_amount"`
	EffectiveUsageLimit json.RawMessage     `json:"effective_usage_limit"`
}

type currentUsageAmount struct {
	Amount *string `json:"amount"`
	Unit   *string `json:"unit"`
}

func parseUSDNanos(value string) (uint64, uint64, bool) {
	wholePart, fraction, ok := strings.Cut(value, ".")
	if !ok || wholePart == "" || len(fraction) < 2 || len(fraction) > 9 {
		return 0, 0, false
	}
	for _, ch := range wholePart {
		if ch < '0' || ch > '9' {
			return 0, 0, false
		}
	}
	for _, ch := range fraction {
		if ch < '0' || ch > '9' {
			return 0, 0, false
		}
	}
	var whole uint64
	for _, ch := range wholePart {
		if whole > (^uint64(0)-uint64(ch-'0'))/10 {
			return 0, 0, false
		}
		whole = whole*10 + uint64(ch-'0')
	}
	fractionValue := uint64(0)
	for _, ch := range fraction {
		fractionValue = fractionValue*10 + uint64(ch-'0')
	}
	for i := len(fraction); i < 9; i++ {
		fractionValue *= 10
	}
	return whole, fractionValue, true
}

// DecodeCurrentUserSpend parses Rust's monthly usage JSON. It rejects missing
// or malformed fields, non-monthly periods, non-USD units, invalid decimals,
// overflowing whole-dollar values, and non-positive period durations.
func DecodeCurrentUserSpend(body []byte) (CurrentUserSpend, bool) {
	var wire currentUserSpendWire
	if err := json.Unmarshal(body, &wire); err != nil || wire.Reached == nil || wire.UsagePeriods == nil || len(*wire.UsagePeriods) != 1 {
		return CurrentUserSpend{}, false
	}
	period := (*wire.UsagePeriods)[0]
	if period.Period == nil || *period.Period != "month" || period.PeriodStart == nil || period.PeriodEnd == nil ||
		period.CurrentUsageAmount == nil || period.CurrentUsageAmount.Amount == nil || period.CurrentUsageAmount.Unit == nil ||
		*period.CurrentUsageAmount.Unit != "usd" || *period.PeriodEnd <= *period.PeriodStart ||
		(*period.PeriodStart < 0 && *period.PeriodEnd > math.MaxInt64+*period.PeriodStart) {
		return CurrentUserSpend{}, false
	}
	usedWhole, usedFraction, ok := parseUSDNanos(*period.CurrentUsageAmount.Amount)
	if !ok {
		return CurrentUserSpend{}, false
	}
	// Only an explicit JSON null means uncapped. The field is required by Rust
	// (serde deserialize_with Option::deserialize), so a missing field is invalid.
	if len(period.EffectiveUsageLimit) == 0 {
		return CurrentUserSpend{}, false
	}
	limit := ""
	var usedPercent *int32
	if rawLimit := strings.TrimSpace(string(period.EffectiveUsageLimit)); rawLimit != "null" {
		var limitAmount currentUsageAmount
		if err := json.Unmarshal(period.EffectiveUsageLimit, &limitAmount); err != nil ||
			limitAmount.Amount == nil || limitAmount.Unit == nil || *limitAmount.Unit != "usd" {
			return CurrentUserSpend{}, false
		}
		limitWhole, limitFraction, valid := parseUSDNanos(*limitAmount.Amount)
		if !valid {
			return CurrentUserSpend{}, false
		}
		used := new(big.Int).SetUint64(usedWhole)
		used.Mul(used, big.NewInt(1_000_000_000))
		used.Add(used, new(big.Int).SetUint64(usedFraction))
		limitNanos := new(big.Int).SetUint64(limitWhole)
		limitNanos.Mul(limitNanos, big.NewInt(1_000_000_000))
		limitNanos.Add(limitNanos, new(big.Int).SetUint64(limitFraction))
		if used.Cmp(limitNanos) >= 0 {
			value := int32(100)
			usedPercent = &value
		} else {
			// Match Rust's ties-to-even rounding of used * 100 / limit in u128.
			if limitNanos.Sign() > 0 {
				scaled := new(big.Int).Mul(used, big.NewInt(100))
				percent := new(big.Int).Quo(scaled, limitNanos)
				remainder := new(big.Int).Rem(scaled, limitNanos)
				twice := new(big.Int).Lsh(remainder, 1)
				cmp := twice.Cmp(limitNanos)
				if cmp > 0 || (cmp == 0 && percent.Bit(0) == 1) {
					percent.Add(percent, big.NewInt(1))
				}
				if percent.IsInt64() {
					value := int32(percent.Int64())
					usedPercent = &value
				} else {
					value := int32(100)
					usedPercent = &value
				}
			}
		}
		limit = *limitAmount.Amount
	}
	return CurrentUserSpend{
		UsedUSD:     *period.CurrentUsageAmount.Amount,
		LimitUSD:    limit,
		UsedPercent: usedPercent,
		Reached:     *wire.Reached,
		PeriodStart: *period.PeriodStart,
		ResetsAt:    *period.PeriodEnd,
	}, true
}

// GatewayOAuthConfig mirrors Rust model-provider-info's GatewayOAuthConfig
// (#46482, #70412): secondary OAuth credentials delivered alongside the
// provider's primary authentication. The flat fields describe the single OAuth
// form; Named contains Rust's table of named sign-ins and wins when non-empty.
type GatewayOAuthConfig struct {
	AuthorizationURL string `json:"authorization_url,omitempty"`
	// DeviceAuthorizationURL enables device-code sign-in for terminals that
	// cannot open a browser (Rust #59822).
	DeviceAuthorizationURL string   `json:"device_authorization_url,omitempty"`
	TokenURL               string   `json:"token_url,omitempty"`
	ClientID               string   `json:"client_id,omitempty"`
	Resource               *string  `json:"resource,omitempty"`
	Scopes                 []string `json:"scopes,omitempty"`
	RedirectPort           *uint16  `json:"redirect_port,omitempty"`
	// CredentialsStore selects where this gateway's OAuth grants are stored
	// (Rust #58219 GatewayOAuthConfig::credentials_store). The empty value is
	// the keyring-backed default and stays out of the serialized identity.
	CredentialsStore string `json:"credentials_store,omitempty"`
	// CredentialExport replaces browser OAuth with a command that prints the
	// gateway access token (Rust #59787).
	CredentialExport *GatewayCredentialExportConfig `json:"credential_export,omitempty"`
	Delivery         GatewayOAuthDelivery           `json:"delivery"`
	// OpenAIDelivery forwards the model provider's selected credential to a
	// custom header when gateway delivery is Authorization (Rust #70412).
	OpenAIDelivery *OpenAIDelivery `json:"openai_delivery,omitempty"`
	// Named maps nonempty sign-in names to their OAuth settings. Rust uses an
	// untagged enum: the named form is a bare map of sign-in names, not a
	// "named" field. MarshalJSON emits that shape so model-catalog identities
	// match Rust. isNamed also preserves the named arm when the map is empty.
	Named   map[string]*GatewayOAuthSettings `json:"-"`
	isNamed bool
}

// gatewayOAuthSettingsWire is Rust's GatewayOAuthSettings serde shape. It is
// shared by the flat OAuth form and each named sign-in.
type gatewayOAuthSettingsWire struct {
	AuthorizationURL       string               `json:"authorization_url"`
	DeviceAuthorizationURL string               `json:"device_authorization_url,omitempty"`
	TokenURL               string               `json:"token_url"`
	ClientID               string               `json:"client_id"`
	Resource               *string              `json:"resource"`
	Scopes                 []string             `json:"scopes"`
	RedirectPort           *uint16              `json:"redirect_port"`
	CredentialsStore       string               `json:"credentials_store,omitempty"`
	Delivery               GatewayOAuthDelivery `json:"delivery"`
	OpenAIDelivery         *OpenAIDelivery      `json:"openai_delivery,omitempty"`
}

func (s GatewayOAuthSettings) wire() gatewayOAuthSettingsWire {
	delivery := s.Delivery
	if strings.TrimSpace(delivery.Kind) == "" {
		delivery = delivery.Effective()
	}
	return gatewayOAuthSettingsWire{
		AuthorizationURL:       s.AuthorizationURL,
		DeviceAuthorizationURL: s.DeviceAuthorizationURL,
		TokenURL:               s.TokenURL,
		ClientID:               s.ClientID,
		Resource:               s.Resource,
		Scopes:                 append([]string{}, s.Scopes...),
		RedirectPort:           s.RedirectPort,
		CredentialsStore:       s.CredentialsStore,
		Delivery:               delivery,
		OpenAIDelivery:         cloneOpenAIDelivery(s.OpenAIDelivery),
	}
}

// MarshalJSON mirrors Rust's untagged GatewayOAuthConfig serialization:
// OAuth settings object, a bare map of named sign-ins, or export plus delivery.
func (c GatewayOAuthConfig) MarshalJSON() ([]byte, error) {
	if c.UsesCredentialExport() {
		return json.Marshal(struct {
			CredentialExport *GatewayCredentialExportConfig `json:"credential_export"`
			Delivery         GatewayOAuthDelivery           `json:"delivery"`
			OpenAIDelivery   *OpenAIDelivery                `json:"openai_delivery,omitempty"`
		}{
			CredentialExport: c.CredentialExport,
			Delivery:         effectiveGatewayOAuthDelivery(c.Delivery),
			OpenAIDelivery:   c.OpenAIDelivery,
		})
	}
	if c.IsNamed() {
		names := make([]string, 0, len(c.Named))
		for name := range c.Named {
			names = append(names, name)
		}
		sort.Strings(names)
		named := make(map[string]gatewayOAuthSettingsWire, len(names))
		for _, name := range names {
			if settings := c.Named[name]; settings != nil {
				named[name] = settings.wire()
			} else {
				named[name] = gatewayOAuthSettingsWire{Delivery: GatewayOAuthDelivery{}.Effective()}
			}
		}
		return json.Marshal(named)
	}
	settings := c.SingleSettings()
	if settings == nil {
		return json.Marshal(gatewayOAuthSettingsWire{Delivery: GatewayOAuthDelivery{}.Effective()})
	}
	return json.Marshal(settings.wire())
}

// MarshalJSON emits Rust's GatewayOAuthSettings shape, including the default
// delivery when it was omitted (serde default on GatewayOAuthDelivery).
func (s GatewayOAuthSettings) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.wire())
}

func cloneOpenAIDelivery(value *OpenAIDelivery) *OpenAIDelivery {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func effectiveGatewayOAuthDelivery(delivery GatewayOAuthDelivery) GatewayOAuthDelivery {
	return delivery.Effective()
}

// GatewayOAuthSettings is one named sign-in's OAuth configuration (Rust #70412).
type GatewayOAuthSettings struct {
	AuthorizationURL       string               `json:"authorization_url"`
	DeviceAuthorizationURL string               `json:"device_authorization_url,omitempty"`
	TokenURL               string               `json:"token_url"`
	ClientID               string               `json:"client_id"`
	Resource               *string              `json:"resource,omitempty"`
	Scopes                 []string             `json:"scopes,omitempty"`
	RedirectPort           *uint16              `json:"redirect_port,omitempty"`
	CredentialsStore       string               `json:"credentials_store,omitempty"`
	Delivery               GatewayOAuthDelivery `json:"delivery"`
	OpenAIDelivery         *OpenAIDelivery      `json:"openai_delivery,omitempty"`
}

// OpenAIDelivery is Rust's tagged OpenAiDelivery enum (currently only Header).
type OpenAIDelivery struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// GatewayOAuthGatewaySSO is the reserved named sign-in used for usage and
// telemetry (Rust GatewayOAuthConfig::GATEWAY_SSO).
const GatewayOAuthGatewaySSO = "gateway_sso"

// GatewayOAuthDelivery is Rust's tagged delivery enum: `{kind: "header", name,
// scheme}` or `{kind: "cookie", name}`. Scheme defaults to "Bearer" for the
// header kind.
type GatewayOAuthDelivery struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Scheme string `json:"scheme,omitempty"`
}

// Effective returns the delivery Rust's serde default applies when the field
// is omitted: Authorization: Bearer (Rust #57313).
func (d GatewayOAuthDelivery) Effective() GatewayOAuthDelivery {
	if strings.TrimSpace(d.Kind) == "" {
		return GatewayOAuthDelivery{Kind: "header", Name: "Authorization", Scheme: "Bearer"}
	}
	return d
}

// IsAuthorizationBearer reports whether the gateway token rides in the
// primary Authorization bearer slot (Rust `is_authorization_bearer`).
func (d GatewayOAuthDelivery) IsAuthorizationBearer() bool {
	effective := d.Effective()
	return effective.Kind == "header" &&
		strings.EqualFold(strings.TrimSpace(effective.Name), "authorization") &&
		strings.EqualFold(effective.HeaderScheme(), "bearer")
}

// EffectiveHeaderName returns the request header the delivery writes, and an
// empty string for an unknown kind. It mirrors Rust's `header` computation in
// GatewayOAuthConfig::validate.
func (d GatewayOAuthDelivery) EffectiveHeaderName() string {
	switch effective := d.Effective(); effective.Kind {
	case "header":
		return effective.Name
	case "cookie":
		return "cookie"
	}
	return ""
}

// HeaderScheme returns the delivery scheme, applying Rust's "Bearer" default.
func (d GatewayOAuthDelivery) HeaderScheme() string {
	if d.Kind == "header" && d.Scheme == "" {
		return "Bearer"
	}
	return d.Scheme
}

// IsNamed reports whether this config is Rust's Named sign-in arm.
func (c *GatewayOAuthConfig) IsNamed() bool {
	return c != nil && (c.isNamed || c.Named != nil)
}

// GatewayOAuthGatewaySSO returns the settings used for usage and telemetry:
// the single OAuth settings, or the reserved gateway_sso entry of a named map.
func (c *GatewayOAuthConfig) GatewayOAuthGatewaySSO() *GatewayOAuthSettings {
	if c == nil {
		return nil
	}
	if c.IsNamed() {
		return c.Named[GatewayOAuthGatewaySSO]
	}
	return c.SingleSettings()
}

// SingleSettings converts the flat OAuth fields into Rust's settings shape.
func (c *GatewayOAuthConfig) SingleSettings() *GatewayOAuthSettings {
	if c == nil || c.CredentialExport != nil || c.IsNamed() {
		return nil
	}
	return &GatewayOAuthSettings{
		AuthorizationURL:       c.AuthorizationURL,
		DeviceAuthorizationURL: c.DeviceAuthorizationURL,
		TokenURL:               c.TokenURL,
		ClientID:               c.ClientID,
		Resource:               cloneGatewayStringPtr(c.Resource),
		Scopes:                 append([]string(nil), c.Scopes...),
		RedirectPort:           c.RedirectPort,
		CredentialsStore:       c.CredentialsStore,
		Delivery:               c.Delivery,
		OpenAIDelivery:         cloneOpenAIDelivery(c.OpenAIDelivery),
	}
}

// OpenAIDelivery returns the first configured OpenAI delivery (Rust #70412).
func (c *GatewayOAuthConfig) EffectiveOpenAIDelivery() *OpenAIDelivery {
	if c == nil {
		return nil
	}
	if c.IsNamed() {
		names := make([]string, 0, len(c.Named))
		for name := range c.Named {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if settings := c.Named[name]; settings != nil && settings.OpenAIDelivery != nil {
				return settings.OpenAIDelivery
			}
		}
		return nil
	}
	return c.OpenAIDelivery
}

// ForwardsCredentials reports whether named sign-ins or openai_delivery put
// credentials in custom headers and need redirects rejected (Rust #70412).
func (c *GatewayOAuthConfig) ForwardsCredentials() bool {
	return c != nil && (c.IsNamed() || c.EffectiveOpenAIDelivery() != nil)
}

// RejectsRedirects reports whether requests using these credentials must reject
// redirects (Rust GatewayOAuthConfig::rejects_redirects).
func (c *GatewayOAuthConfig) RejectsRedirects() bool {
	return c != nil && (c.UsesCredentialExport() || c.ForwardsCredentials())
}

// RequiresGatewayOrigin reports whether the gateway bearer must only be sent
// to the configured gateway origin (Rust #57313/#70412).
func (c *GatewayOAuthConfig) RequiresGatewayOrigin() bool {
	if c == nil {
		return false
	}
	if c.IsNamed() || c.UsesCredentialExport() {
		return true
	}
	return c.Delivery.IsAuthorizationBearer()
}

// ForUsage returns a provider copy that sends only gateway_sso for named
// sign-ins, clearing openai_delivery (Rust read_provider_usage #70412). The
// returned copy keeps the provider name, base URL, query parameters and gateway
// credential store but strips all other credentials and headers.
func (c *GatewayOAuthConfig) ForUsage(provider *ProviderInfo) *ProviderInfo {
	if c == nil || provider == nil {
		return provider
	}
	if !c.IsNamed() {
		return provider
	}
	sso := c.Named[GatewayOAuthGatewaySSO]
	if sso == nil {
		return provider
	}
	usage := &ProviderInfo{
		Name:        provider.Name,
		BaseURL:     provider.BaseURL,
		UsageURL:    provider.UsageURL,
		QueryParams: cloneStringMap(provider.QueryParams),
		GatewayOAuth: &GatewayOAuthConfig{
			AuthorizationURL:       sso.AuthorizationURL,
			DeviceAuthorizationURL: sso.DeviceAuthorizationURL,
			TokenURL:               sso.TokenURL,
			ClientID:               sso.ClientID,
			Resource:               cloneGatewayStringPtr(sso.Resource),
			Scopes:                 append([]string(nil), sso.Scopes...),
			RedirectPort:           sso.RedirectPort,
			CredentialsStore:       sso.CredentialsStore,
			Delivery:               sso.Delivery,
		},
	}
	return usage
}

// ForGatewayUsage builds the provider used by a usage request: named sign-ins
// use only gateway_sso, and non-named providers keep their normal primary auth
// plus gateway credentials.
func (c *GatewayOAuthConfig) ForGatewayUsage(provider *ProviderInfo) *ProviderInfo {
	if provider == nil {
		return nil
	}
	return c.ForUsage(provider)
}

// reservedGatewayOAuthHeaders are the authentication, routing/framing and
// internal protocol headers the delivery must not overwrite.
var reservedGatewayOAuthHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"host":                true,
	"content-length":      true,
	"transfer-encoding":   true,
	"connection":          true,
	"upgrade":             true,
	"chatgpt-account-id":  true,
}

var reservedGatewayOAuthHeaderPrefixes = []string{"x-codex-", "x-openai-", "sec-websocket-"}

// Validate mirrors Rust's GatewayOAuthConfig::validate (#46482/#70412): the
// config is rejected when combined with AWS authentication, when an endpoint is
// not HTTPS (loopback HTTP aside) or carries userinfo or a fragment, when the
// delivery header/scheme is invalid or reserved, when deliveries collide, or
// when named sign-ins share a grant with incompatible login flows. Error text
// never echoes the offending URL.
func (c *GatewayOAuthConfig) Validate(provider *ProviderInfo) error {
	if c == nil {
		return nil
	}
	if provider == nil {
		return errors.New("gateway_oauth requires a provider")
	}
	if provider.AWS != nil || provider.IsAmazonBedrock() {
		return errors.New("provider gateway_oauth cannot be combined with AWS authentication")
	}
	if strings.TrimSpace(provider.BaseURL) == "" {
		return errors.New("gateway_oauth requires base_url")
	}
	if err := validateGatewayOAuthURL(provider.BaseURL, "base_url"); err != nil {
		return err
	}
	if c.RequiresGatewayOrigin() {
		for _, target := range []struct {
			field string
			value string
		}{
			{"model_catalog_url", provider.ModelCatalogURL},
			{"usage_url", provider.UsageURL},
		} {
			if strings.TrimSpace(target.value) == "" {
				continue
			}
			if err := validateGatewayOAuthURL(target.value, target.field); err != nil {
				return err
			}
			if !gatewayOAuthSameOrigin(provider.BaseURL, target.value) {
				return fmt.Errorf("Codex would send gateway credentials to another origin. Set %s to a URL with the same scheme, host, and port as base_url, or remove %s.", target.field, target.field)
			}
		}
	}
	claimed := map[string]bool{}
	if c.CredentialExport != nil {
		if strings.TrimSpace(c.AuthorizationURL) != "" || strings.TrimSpace(c.TokenURL) != "" ||
			strings.TrimSpace(c.ClientID) != "" || c.IsNamed() {
			return errors.New("choose one gateway credential source: credential_export or OAuth settings (authorization_url, token_url, and client_id)")
		}
		if !validCredentialExportCommand(strings.TrimSpace(c.CredentialExport.Command)) {
			return errors.New("gateway_oauth.credential_export command must be an absolute path or a bare executable name")
		}
		return validateGatewayOAuthDelivery(provider, c.Delivery, c.OpenAIDelivery, claimed)
	}
	if c.IsNamed() {
		if provider.IsGCP() {
			return errors.New("Named gateway sign-ins require a custom provider name. Google Cloud Vertex AI uses built-in authentication.")
		}
		if len(c.Named) == 0 {
			return errors.New("gateway_oauth requires at least one sign-in with a nonempty name")
		}
		if strings.TrimSpace(provider.UsageURL) != "" && c.GatewayOAuthGatewaySSO() == nil {
			return errors.New("usage_url requires a gateway_oauth.gateway_sso sign-in")
		}
		type loginFlowKey struct {
			authorizationURL string
			tokenURL         string
			clientID         string
			resource         string
			scopes           string
			store            string
		}
		type loginFlow struct {
			redirectPort           *uint16
			deviceAuthorizationURL string
		}
		flows := map[loginFlowKey]loginFlow{}
		for name, settings := range c.Named {
			if strings.TrimSpace(name) == "" {
				return errors.New("gateway_oauth requires at least one sign-in with a nonempty name")
			}
			if settings == nil {
				return fmt.Errorf("gateway_oauth.%s: settings must be a table", name)
			}
			if err := settings.validate(provider, claimed); err != nil {
				return fmt.Errorf("gateway_oauth.%s: %w", name, err)
			}
			key := loginFlowKey{
				authorizationURL: settings.AuthorizationURL,
				tokenURL:         settings.TokenURL,
				clientID:         settings.ClientID,
				resource:         derefOptionalString(settings.Resource),
				scopes:           strings.Join(settings.Scopes, "\x00"),
				store:            settings.CredentialsStore,
			}
			flow := loginFlow{redirectPort: settings.RedirectPort, deviceAuthorizationURL: settings.DeviceAuthorizationURL}
			if other, exists := flows[key]; exists && !sameGatewayLoginFlow(other, flow) {
				return fmt.Errorf("gateway_oauth.%s: sign-ins sharing a credential must use the same redirect_port and device_authorization_url", name)
			}
			flows[key] = flow
		}
		return nil
	}
	settings := c.SingleSettings()
	if settings == nil {
		return errors.New("choose one gateway credential source: credential_export, OAuth settings (authorization_url, token_url, and client_id), or a table of named OAuth settings")
	}
	return settings.validate(provider, claimed)
}

func derefOptionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func sameGatewayLoginFlow(left, right struct {
	redirectPort           *uint16
	deviceAuthorizationURL string
}) bool {
	if left.deviceAuthorizationURL != right.deviceAuthorizationURL {
		return false
	}
	switch {
	case left.redirectPort == nil && right.redirectPort == nil:
		return true
	case left.redirectPort == nil || right.redirectPort == nil:
		return false
	default:
		return *left.redirectPort == *right.redirectPort
	}
}

func (s *GatewayOAuthSettings) validate(provider *ProviderInfo, claimed map[string]bool) error {
	if err := validateGatewayOAuthURL(s.AuthorizationURL, "gateway_oauth.authorization_url"); err != nil {
		return err
	}
	if strings.TrimSpace(s.DeviceAuthorizationURL) != "" {
		if err := validateGatewayOAuthURL(s.DeviceAuthorizationURL, "gateway_oauth.device_authorization_url"); err != nil {
			return err
		}
	}
	if err := validateGatewayOAuthURL(s.TokenURL, "gateway_oauth.token_url"); err != nil {
		return err
	}
	if strings.TrimSpace(s.ClientID) == "" || (s.RedirectPort != nil && *s.RedirectPort == 0) {
		return errors.New("gateway_oauth requires a nonempty client_id and a nonzero redirect_port")
	}
	return validateGatewayOAuthDelivery(provider, s.Delivery, s.OpenAIDelivery, claimed)
}

func validateGatewayOAuthDelivery(provider *ProviderInfo, delivery GatewayOAuthDelivery, openaiDelivery *OpenAIDelivery, claimed map[string]bool) error {
	openaiHeader := ""
	if openaiDelivery != nil {
		if strings.TrimSpace(openaiDelivery.Kind) != "header" {
			return errors.New("gateway_oauth.openai_delivery invalid kind")
		}
		name := openaiDelivery.Name
		if !isGatewayOAuthHeaderName(name) || reservedGatewayOAuthHeaders[strings.ToLower(name)] ||
			hasGatewayOAuthReservedPrefix(strings.ToLower(name)) {
			return errors.New("gateway_oauth.openai_delivery uses a reserved or invalid header. Choose a custom header accepted by your gateway")
		}
		openaiHeader = strings.ToLower(name)
	}
	effective := delivery.Effective()
	if openaiHeader != "" && !(provider.RequiresOpenAIAuth && effective.IsAuthorizationBearer()) {
		return errors.New("gateway_oauth.openai_delivery requires requires_openai_auth = true and gateway delivery in Authorization.")
	}
	header := ""
	if effective.IsAuthorizationBearer() {
		if provider.IsGCP() {
			return errors.New("Google Cloud uses the Authorization header for its own token. Remove gateway_oauth to use the built-in Google Cloud provider")
		}
		if openaiHeader == "" && (provider.RequiresOpenAIAuth || strings.TrimSpace(provider.EnvKey) != "" ||
			strings.TrimSpace(provider.ExperimentalBearerToken) != "" || provider.HasCommandAuth()) {
			return errors.New("Header conflict. Codex is configured to send both the model provider credential and the gateway token in the Authorization header. Set gateway_oauth.delivery to a different header or cookie that your gateway accepts for its token.")
		}
		header = "authorization"
	} else {
		switch effective.Kind {
		case "header":
			if !isGatewayOAuthHeaderName(effective.Name) {
				return errors.New("gateway_oauth.delivery needs a valid HTTP header name, such as X-Gateway-Auth")
			}
			scheme := effective.HeaderScheme()
			lowered := strings.ToLower(effective.Name)
			if !isGatewayOAuthToken(scheme) || reservedGatewayOAuthHeaders[lowered] ||
				hasGatewayOAuthReservedPrefix(lowered) {
				return errors.New("invalid or reserved gateway_oauth delivery header or scheme")
			}
			header = lowered
		case "cookie":
			if !isGatewayOAuthToken(effective.Name) {
				return errors.New("invalid gateway_oauth cookie name")
			}
			header = "cookie"
		default:
			return errors.New("invalid gateway_oauth delivery kind")
		}
	}
	for name := range provider.HTTPHeaders {
		if strings.EqualFold(name, header) || (openaiHeader != "" && strings.EqualFold(name, openaiHeader)) {
			return fmt.Errorf("The %s header is also set in http_headers or env_http_headers. Remove the duplicate header or choose a different gateway delivery.", name)
		}
	}
	for name := range provider.EnvHTTPHeaders {
		if strings.EqualFold(name, header) || (openaiHeader != "" && strings.EqualFold(name, openaiHeader)) {
			return fmt.Errorf("The %s header is also set in http_headers or env_http_headers. Remove the duplicate header or choose a different gateway delivery.", name)
		}
	}
	for _, claimedHeader := range []string{header, openaiHeader} {
		if claimedHeader == "" {
			continue
		}
		if claimed[claimedHeader] {
			return fmt.Errorf("Multiple credentials use the %s header. Choose a different gateway_oauth delivery for each sign-in.", claimedHeader)
		}
		claimed[claimedHeader] = true
	}
	return nil
}

// gatewayOAuthSameOrigin compares the scheme, host, and effective port of
// two validated URLs (Rust url::Origin equality).
func gatewayOAuthSameOrigin(left string, right string) bool {
	leftScheme, leftHost, leftPort := gatewayOAuthURLOrigin(left)
	rightScheme, rightHost, rightPort := gatewayOAuthURLOrigin(right)
	return leftScheme == rightScheme && leftHost == rightHost && leftPort == rightPort
}

func gatewayOAuthURLOrigin(raw string) (string, string, string) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme, host, port
}

func hasGatewayOAuthReservedPrefix(name string) bool {
	for _, prefix := range reservedGatewayOAuthHeaderPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func isGatewayOAuthHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for index := 0; index < len(name); index++ {
		ch := name[index]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", rune(ch)):
		default:
			return false
		}
	}
	return true
}

func isGatewayOAuthToken(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		ch := value[index]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", rune(ch)):
		default:
			return false
		}
	}
	return true
}

// validateGatewayOAuthURL mirrors Rust's validate_url: HTTPS, or HTTP for a
// loopback host, without userinfo or a fragment.
func validateGatewayOAuthURL(value string, field string) error {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("invalid %s URL", field)
	}
	if parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("%s must use HTTPS (or loopback HTTP), without userinfo or a fragment", field)
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if gatewayOAuthHostIsLoopback(parsed.Hostname()) {
			return nil
		}
	}
	return fmt.Errorf("%s must use HTTPS (or loopback HTTP), without userinfo or a fragment", field)
}

func gatewayOAuthHostIsLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// RemoteCompactionSupport mirrors Rust's RemoteCompactionSupport: whether a
// provider supports the remote context-compaction protocol (snake_case values).
type RemoteCompactionSupport string

const (
	// RemoteCompactionUnsupported uses local compaction.
	RemoteCompactionUnsupported RemoteCompactionSupport = "unsupported"
	// RemoteCompactionV2 sends compaction_trigger items over the Responses endpoint.
	RemoteCompactionV2 RemoteCompactionSupport = "v2"
)

// ProviderCapabilitiesOverride mirrors Rust's ModelProviderCapabilities:
// optional API capability overrides for a custom provider. Unspecified
// capabilities inherit the provider's existing defaults (Rust #50459).
type ProviderCapabilitiesOverride struct {
	// ExternalWebAccess controls whether hosted web search may access the live web.
	ExternalWebAccess *bool `json:"external_web_access,omitempty"`
	// RemoteCompaction overrides the remote compaction protocol.
	RemoteCompaction *RemoteCompactionSupport `json:"remote_compaction,omitempty"`
	// CyberAccessPrograms lets a non-OpenAI provider opt into Cyber access
	// programs (Rust #58190 ModelProviderCapabilities::cyber_access_programs).
	CyberAccessPrograms *bool `json:"cyber_access_programs,omitempty"`
	// CustomToolGrammar turns the grammar encoding for free-form custom tools
	// off for providers that only accept free-form text custom tools.
	CustomToolGrammar *bool `json:"custom_tool_grammar,omitempty"`
	// ToolSearchFallback lets a trusted host opt its Codex endpoint into tool
	// search when the model catalog has no entry for the requested slug (Rust
	// #68087 ModelProviderCapabilities::tool_search_fallback). Like Rust's
	// `#[serde(skip)]`, configuration cannot set it: only host code may.
	ToolSearchFallback bool `json:"-"`
	// TrustedGuardianCatalog reports that the host vouches for this provider's
	// route to the first-party Guardian catalog (Rust #70352
	// ModelProviderCapabilities::trusted_guardian_catalog). Like Rust's
	// `#[serde(skip)]`, configuration cannot set it: only host code may.
	TrustedGuardianCatalog bool `json:"-"`
}

// SupportsCyberAccessPrograms mirrors Rust
// ModelProviderInfo::supports_cyber_access_programs: the OpenAI provider always
// qualifies, and every other provider only with an explicit capability opt-in.
func (p ProviderInfo) SupportsCyberAccessPrograms(providerID string) bool {
	if strings.TrimSpace(providerID) == OpenAIProviderID {
		return true
	}
	return p.Capabilities != nil && p.Capabilities.CyberAccessPrograms != nil && *p.Capabilities.CyberAccessPrograms
}

// SupportsCustomToolGrammar resolves whether the provider accepts Responses
// custom tools whose format is a constrained grammar. The grammar encoding
// stays enabled by default; a provider that only implements free-form text
// custom tools opts out with capabilities.custom_tool_grammar.
func (p ProviderInfo) SupportsCustomToolGrammar() bool {
	if p.Capabilities != nil && p.Capabilities.CustomToolGrammar != nil {
		return *p.Capabilities.CustomToolGrammar
	}
	return true
}

// UsesFirstPartyAuthPath mirrors Rust `provider_uses_first_party_auth_path`:
// the provider authenticates solely through the first-party OpenAI login.
func (p ProviderInfo) UsesFirstPartyAuthPath() bool {
	return p.RequiresOpenAIAuth &&
		strings.TrimSpace(p.EnvKey) == "" &&
		strings.TrimSpace(p.ExperimentalBearerToken) == "" &&
		p.Auth == nil && p.AWS == nil
}

// HostTrustsGuardianCatalog mirrors Rust #70352 `host_trusts_guardian_catalog`:
// a host can vouch for a custom provider's route to the first-party Guardian
// catalog by setting `capabilities.trusted_guardian_catalog`.
func (p ProviderInfo) HostTrustsGuardianCatalog() bool {
	return p.Capabilities != nil && p.Capabilities.TrustedGuardianCatalog
}

// SupportsToolSearchFallback mirrors Rust #68087
// `OpenAiModelsEndpoint::supports_tool_search_fallback`: tool search may stand
// in for missing catalog metadata on the default ChatGPT Codex inference
// route, or on a Codex endpoint a trusted host opted in through
// `capabilities.tool_search_fallback`. Either way the credential must be a
// Codex backend session, so API-key providers never pick it up.
func (p ProviderInfo) SupportsToolSearchFallback(providerID string, codexBackendAuth bool) bool {
	if !p.UsesFirstPartyAuthPath() || !codexBackendAuth {
		return false
	}
	if p.Capabilities != nil && p.Capabilities.ToolSearchFallback {
		return true
	}
	if strings.TrimSpace(providerID) != OpenAIProviderID {
		return false
	}
	return normalCodexInferenceBaseURL(p.BaseURL) == ChatGPTCodexBaseURL
}

// normalCodexInferenceBaseURL normalizes a provider base URL the way Rust's
// `url::Url` round-trip does before comparing it with CHATGPT_CODEX_BASE_URL:
// an explicit default port and a trailing `/.` still name the same route.
func normalCodexInferenceBaseURL(baseURL string) string {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return ChatGPTCodexBaseURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return ""
	}
	authority := parsed.Hostname()
	port := parsed.Port()
	if (parsed.Scheme == "https" && port == "443") || (parsed.Scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		authority += ":" + port
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(parsed.Path, "/"))
	if cleaned == "/" {
		cleaned = ""
	}
	return parsed.Scheme + "://" + authority + cleaned
}

type ProviderInfo struct {
	Name    string `json:"name,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
	// ModelCatalogURL is an optional full URL for a Codex-native model catalog
	// (Rust `model_catalog_url`). When unset, OpenAI discovery uses the Codex
	// backend unless BaseURL overrides the inference endpoint.
	ModelCatalogURL         string            `json:"model_catalog_url,omitempty"`
	UsageURL                string            `json:"usage_url,omitempty"`
	EnvKey                  string            `json:"env_key,omitempty"`
	EnvKeyInstructions      string            `json:"env_key_instructions,omitempty"`
	ExperimentalBearerToken string            `json:"experimental_bearer_token,omitempty"`
	Auth                    *ProviderAuthInfo `json:"auth,omitempty"`
	// GatewayOAuth carries secondary OAuth credentials required by the
	// provider's gateway (Rust #46482).
	GatewayOAuth              *GatewayOAuthConfig  `json:"gateway_oauth,omitempty"`
	AWS                       *ProviderAWSAuthInfo `json:"aws,omitempty"`
	WireAPI                   WireAPI              `json:"wire_api,omitempty"`
	QueryParams               map[string]string    `json:"query_params,omitempty"`
	HTTPHeaders               map[string]string    `json:"http_headers,omitempty"`
	EnvHTTPHeaders            map[string]string    `json:"env_http_headers,omitempty"`
	RequestMaxRetries         *uint64              `json:"request_max_retries,omitempty"`
	StreamMaxRetries          *uint64              `json:"stream_max_retries,omitempty"`
	StreamIdleTimeoutMS       *uint64              `json:"stream_idle_timeout_ms,omitempty"`
	WebsocketConnectTimeoutMS *uint64              `json:"websocket_connect_timeout_ms,omitempty"`
	// RequiresOpenAIAuth reports whether the provider requires an OpenAI API
	// key or ChatGPT login token (Rust #49118). When true, the user sees a
	// login screen on first run and credentials are stored through the backend
	// selected by cli_auth_credentials_store. When false (the default), the
	// login screen is skipped and EnvKey names the environment variable that
	// supplies the API key.
	RequiresOpenAIAuth          bool `json:"requires_openai_auth,omitempty"`
	SupportsWebsockets          bool `json:"supports_websockets,omitempty"`
	SupportsStandaloneWebSearch bool `json:"supports_standalone_web_search,omitempty"`
	// Capabilities carries optional API capability overrides for a custom
	// Responses-compatible provider (Rust ModelProviderCapabilities, #50459).
	Capabilities *ProviderCapabilitiesOverride `json:"capabilities,omitempty"`
	// ProjectID, Location, and CredentialFile are the built-in GCP provider's
	// configurable overrides (Rust model-provider-info fields of the same name).
	// CredentialFile is an absolute path to an Application Default Credentials
	// file; it is passed as GOOGLE_APPLICATION_CREDENTIALS only to the provider
	// auth command.
	ProjectID      *string `json:"project_id,omitempty"`
	Location       *string `json:"location,omitempty"`
	CredentialFile *string `json:"credential_file,omitempty"`
	// IncludeInternalMetadata is Rust's runtime-only
	// `ModelProviderInfo::include_internal_metadata` grant: a provider carrying it
	// may receive internal tool metadata even when its endpoint would fail the
	// destination check. It can never be loaded from or written to serialized
	// provider configuration (Rust `#[serde(skip)]`/`#[schemars(skip)]`), and a
	// provider received through remote configuration keeps it false.
	IncludeInternalMetadata bool `json:"-"`
}

const redactedFormatValue = "<redacted>"

// Format keeps provider credentials out of diagnostic output while preserving
// the struct's JSON representation and request behavior.
func (p ProviderInfo) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "model.ProviderInfo{Name:%q, BaseURL:%q, EnvKey:%q, ExperimentalBearerToken:%s, Auth:%s, QueryParams:%s, HTTPHeaders:%s, EnvHTTPHeaders:%s}",
		p.Name,
		p.BaseURL,
		p.EnvKey,
		redactedFormatValue,
		redactedFormatValue,
		redactedFormatValue,
		redactedFormatValue,
		redactedFormatValue,
	)
}

type APIProvider struct {
	Name              string
	BaseURL           string
	QueryParams       map[string]string
	Headers           http.Header
	Auth              *ProviderAuthInfo
	RequestMaxRetries uint64
	StreamMaxRetries  uint64
	StreamIdleTimeout time.Duration
	// IncludeInternalMetadata mirrors the provider definition's runtime-only grant
	// (Rust `ModelProvider::include_internal_metadata`).
	IncludeInternalMetadata bool
}

// Format redacts query, header, and command-auth credentials from diagnostics.
func (p APIProvider) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "model.APIProvider{Name:%q, BaseURL:%q, QueryParams:%s, Headers:%s, Auth:%s}",
		p.Name,
		p.BaseURL,
		redactedFormatValue,
		redactedFormatValue,
		redactedFormatValue,
	)
}

// IsGCP reports whether this provider is the built-in Google Cloud provider.
func (p *ProviderInfo) IsGCP() bool {
	return p != nil && p.Name == GCPProviderName
}

// ValidateGCPCredentialFile mirrors Rust validate_gcp_credential_file: a GCP
// credential override must be an absolute path.
func (p *ProviderInfo) ValidateGCPCredentialFile() error {
	if p != nil && p.CredentialFile != nil && !filepath.IsAbs(*p.CredentialFile) {
		return errors.New("provider credential_file must be an absolute path")
	}
	return nil
}

func (p *ProviderInfo) usesBuiltinAuth() bool {
	if p == nil {
		return false
	}
	switch strings.TrimSpace(p.Name) {
	case OpenAIProviderName, AmazonBedrockProviderName, AmazonBedrockRuntimeProviderName, GCPProviderName:
		return true
	default:
		return false
	}
}
func (p *ProviderInfo) Validate() error {
	if p.IsGCP() {
		if err := p.ValidateGCPCredentialFile(); err != nil {
			return err
		}
	}
	if strings.TrimSpace(p.UsageURL) != "" {
		if err := validateGatewayOAuthURL(p.UsageURL, "usage_url"); err != nil {
			return err
		}
		if p.usesBuiltinAuth() {
			return errors.New("usage_url requires a custom provider")
		}
	}
	if p.GatewayOAuth != nil {
		if err := p.GatewayOAuth.Validate(p); err != nil {
			return err
		}
	}
	if p.AWS != nil {
		if p.SupportsWebsockets {
			return errors.New("provider aws cannot be combined with supports_websockets")
		}
		var conflicts []string
		if p.EnvKey != "" {
			conflicts = append(conflicts, "env_key")
		}
		if p.ExperimentalBearerToken != "" {
			conflicts = append(conflicts, "experimental_bearer_token")
		}
		if p.Auth != nil {
			conflicts = append(conflicts, "auth")
		}
		if p.RequiresOpenAIAuth {
			conflicts = append(conflicts, "requires_openai_auth")
		}
		if len(conflicts) > 0 {
			return fmt.Errorf("provider aws cannot be combined with %s", strings.Join(conflicts, ", "))
		}
		if export := p.AWS.CredentialExport; export != nil {
			if err := p.AWS.ValidateCredentialExport(); err != nil {
				return err
			}
		}
	}

	if p.Auth == nil {
		return nil
	}
	if strings.TrimSpace(p.Auth.Command) == "" {
		return errors.New("provider auth.command must not be empty")
	}
	var conflicts []string
	if p.EnvKey != "" {
		conflicts = append(conflicts, "env_key")
	}
	if p.ExperimentalBearerToken != "" {
		conflicts = append(conflicts, "experimental_bearer_token")
	}
	if p.RequiresOpenAIAuth {
		conflicts = append(conflicts, "requires_openai_auth")
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("provider auth cannot be combined with %s", strings.Join(conflicts, ", "))
	}
	return nil
}

func (p *ProviderInfo) ToAPIProvider(authMode string) (APIProvider, error) {
	baseURL := p.BaseURL
	if baseURL == "" {
		if usesChatGPTCodexBaseURL(authMode) {
			baseURL = ChatGPTCodexBaseURL
		} else {
			baseURL = "https://api.openai.com/v1"
		}
	}
	headers := p.BuildHeaderMap()
	return APIProvider{
		Name:                    p.Name,
		BaseURL:                 baseURL,
		QueryParams:             cloneMap(p.QueryParams),
		Headers:                 headers,
		Auth:                    cloneProviderAuthInfo(p.Auth),
		RequestMaxRetries:       p.EffectiveRequestMaxRetries(),
		StreamMaxRetries:        p.EffectiveStreamMaxRetries(),
		StreamIdleTimeout:       p.EffectiveStreamIdleTimeout(),
		IncludeInternalMetadata: p.IncludeInternalMetadata,
	}, nil
}

// ApplyManagedResidency mirrors Rust's `enforce_managed_residency`: a managed
// residency requirement adds the internal residency header to every request the
// provider makes (and, because the header map is digested, to the model-catalog
// identity). An empty requirement leaves the provider untouched.
func (p *APIProvider) ApplyManagedResidency(residency string) {
	if p == nil {
		return
	}
	residency = strings.TrimSpace(residency)
	if residency == "" {
		return
	}
	if p.Headers == nil {
		p.Headers = http.Header{}
	}
	p.Headers.Set(ResidencyHeaderName, residency)
}

func (p *ProviderInfo) BuildHeaderMap() http.Header {
	headers := http.Header{}
	for key, value := range p.HTTPHeaders {
		if !validProviderHeaderName(key) || !validProviderHeaderValue(value) {
			continue
		}
		headers.Set(key, value)
	}
	for header, envKey := range p.EnvHTTPHeaders {
		value := strings.TrimSpace(os.Getenv(envKey))
		if value == "" || !validProviderHeaderName(header) || !validProviderHeaderValue(value) {
			continue
		}
		headers.Set(header, value)
	}
	return headers
}

func validProviderHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func validProviderHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '\t' {
			continue
		}
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func (p *ProviderInfo) APIKey() (string, error) {
	if strings.TrimSpace(p.EnvKey) == "" {
		return "", nil
	}
	value := strings.TrimSpace(os.Getenv(p.EnvKey))
	if value == "" {
		if p.EnvKeyInstructions != "" {
			return "", fmt.Errorf("environment variable %s is required: %s", p.EnvKey, p.EnvKeyInstructions)
		}
		return "", fmt.Errorf("environment variable %s is required", p.EnvKey)
	}
	return value, nil
}

func (p *ProviderInfo) EffectiveRequestMaxRetries() uint64 {
	if p.RequestMaxRetries == nil {
		return DefaultRequestMaxRetries
	}
	return minUint64(*p.RequestMaxRetries, MaxRequestMaxRetries)
}

func (p *ProviderInfo) EffectiveStreamMaxRetries() uint64 {
	if p.StreamMaxRetries == nil {
		return DefaultStreamMaxRetries
	}
	return minUint64(*p.StreamMaxRetries, MaxStreamMaxRetries)
}

func (p *ProviderInfo) EffectiveStreamIdleTimeout() time.Duration {
	if p.StreamIdleTimeoutMS == nil {
		return time.Duration(DefaultStreamIdleTimeoutMS) * time.Millisecond
	}
	return time.Duration(*p.StreamIdleTimeoutMS) * time.Millisecond
}

func (p *ProviderInfo) EffectiveWebsocketConnectTimeout() time.Duration {
	if p.WebsocketConnectTimeoutMS == nil {
		return time.Duration(DefaultWebsocketConnectTimeoutMS) * time.Millisecond
	}
	return time.Duration(*p.WebsocketConnectTimeoutMS) * time.Millisecond
}

func (p *ProviderInfo) IsOpenAI() bool {
	return p.Name == OpenAIProviderName
}

// SupportsCodexBackendRoutes reports whether this OpenAI provider may route
// inference through the Codex backend. Mirrors Rust
// ModelProviderInfo::supports_codex_backend_routes (#40892): true when no
// base_url is set (the default OpenAI backend) or when the base URL ends with
// "/backend-api/codex". The route now serves every inference, with Guardian
// reviews identified by the `x-codex-guardian` header (Rust #45736).
func (p *ProviderInfo) SupportsCodexBackendRoutes() bool {
	if p == nil || !p.IsOpenAI() {
		return false
	}
	baseURL := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if baseURL == "" {
		return true
	}
	return strings.HasSuffix(baseURL, "/backend-api/codex")
}

func (p *ProviderInfo) IsAmazonBedrock() bool {
	if p == nil {
		return false
	}
	name := strings.TrimSpace(p.Name)
	return strings.EqualFold(name, AmazonBedrockProviderName) ||
		strings.EqualFold(name, AmazonBedrockRuntimeProviderName) ||
		strings.EqualFold(name, AmazonBedrockProviderID) ||
		strings.EqualFold(name, AmazonBedrockRuntimeProviderID)
}

// IsAmazonBedrockRuntime mirrors Rust ModelProviderInfo::is_amazon_bedrock_runtime
// (model-provider-info/src/lib.rs, #38470): true only for the Bedrock Runtime
// provider, which serves the regional bedrock-runtime endpoint and owns its own
// cross-region model catalog and background-model preferences.
func (p *ProviderInfo) IsAmazonBedrockRuntime() bool {
	if p == nil {
		return false
	}
	name := strings.TrimSpace(p.Name)
	return strings.EqualFold(name, AmazonBedrockRuntimeProviderName) ||
		strings.EqualFold(name, AmazonBedrockRuntimeProviderID)
}

func (p *ProviderInfo) UsesOpenAIActorAuthorization() bool {
	if p.RequiresOpenAIAuth {
		return false
	}
	for name, value := range p.HTTPHeaders {
		if strings.EqualFold(name, OpenAIActorAuthorizationHeader) && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

// RemoteCompactionSupport resolves the provider's remote context-compaction
// protocol: explicit `capabilities.remote_compaction` overrides the default
// (v2 for OpenAI/Azure/Bedrock, unsupported otherwise) (Rust #50459).
func (p *ProviderInfo) RemoteCompactionSupport() RemoteCompactionSupport {
	if p == nil {
		return RemoteCompactionUnsupported
	}
	if p.Capabilities != nil && p.Capabilities.RemoteCompaction != nil {
		return *p.Capabilities.RemoteCompaction
	}
	if p.IsOpenAI() || IsAzureResponsesProvider(p.Name, p.BaseURL) || p.IsAmazonBedrock() {
		return RemoteCompactionV2
	}
	return RemoteCompactionUnsupported
}

func (p *ProviderInfo) SupportsRemoteCompaction() bool {
	return p.RemoteCompactionSupport() == RemoteCompactionV2
}

// ExternalWebAccess resolves whether hosted web search may access the live web:
// explicit `capabilities.external_web_access` overrides the default (enabled
// except for the Bedrock provider) (Rust #50459).
func (p *ProviderInfo) ExternalWebAccess() bool {
	if p == nil {
		return true
	}
	if p.Capabilities != nil && p.Capabilities.ExternalWebAccess != nil {
		return *p.Capabilities.ExternalWebAccess
	}
	if p.IsAmazonBedrock() {
		return false
	}
	return true
}

func (p *ProviderInfo) HasCommandAuth() bool {
	return p.Auth != nil
}

// HasProviderAPIKey reports whether explicit provider configuration supplies
// API-key authentication (Rust `has_provider_api_key`). This takes precedence
// over any unrelated first-party login used by the model picker.
func (p *ProviderInfo) HasProviderAPIKey() bool {
	if p == nil {
		return false
	}
	return strings.TrimSpace(p.EnvKey) != "" || strings.TrimSpace(p.ExperimentalBearerToken) != ""
}

// SupportsAPIKeyModels reports whether the provider serves an authoritative
// model catalog for OpenAI API keys (Rust
// `ModelsEndpointClient::supports_api_key_models`). An explicit model catalog
// URL always qualifies; the default OpenAI provider qualifies only while no
// custom base URL overrides the inference endpoint.
func (p *ProviderInfo) SupportsAPIKeyModels() bool {
	if p == nil {
		return false
	}
	if strings.TrimSpace(p.ModelCatalogURL) != "" {
		return true
	}
	return p.IsOpenAI() && strings.TrimSpace(p.BaseURL) == ""
}

func cloneProviderAuthInfo(info *ProviderAuthInfo) *ProviderAuthInfo {
	if info == nil {
		return nil
	}
	env := make(map[string]string, len(info.Env))
	for key, value := range info.Env {
		env[key] = value
	}
	if len(env) == 0 {
		env = nil
	}
	return &ProviderAuthInfo{
		Command:           info.Command,
		Args:              append([]string(nil), info.Args...),
		TimeoutMS:         info.TimeoutMS,
		RefreshIntervalMS: info.RefreshIntervalMS,
		CWD:               info.CWD,
		Env:               env,
	}
}

func cloneProviderAWSAuthInfoConfig(info *ProviderAWSAuthInfo) *ProviderAWSAuthInfo {
	if info == nil {
		return nil
	}
	clone := *info
	if info.CredentialExport != nil {
		export := *info.CredentialExport
		export.Args = append([]string(nil), info.CredentialExport.Args...)
		clone.CredentialExport = &export
	}
	if info.AuthRefresh != nil {
		refresh := *info.AuthRefresh
		refresh.Args = append([]string(nil), info.AuthRefresh.Args...)
		clone.AuthRefresh = &refresh
	}
	return &clone
}

// providerCommandIsAbsoluteOrBare mirrors Rust's AwsCredentialExport command
// check (#44028): the executable must be an absolute path or a single bare
// name, so relative paths and directory-qualified names are rejected.
func providerCommandIsAbsoluteOrBare(command string) bool {
	if filepath.IsAbs(command) {
		return true
	}
	return command != "" && filepath.Base(command) == command && !strings.ContainsAny(command, `/\`)
}

func CreateOpenAIProvider(baseURL string) ProviderInfo {
	return ProviderInfo{
		Name:                        OpenAIProviderName,
		BaseURL:                     baseURL,
		WireAPI:                     WireAPIResponses,
		HTTPHeaders:                 map[string]string{VersionHeaderName: CodexBuildVersion()},
		EnvHTTPHeaders:              map[string]string{"OpenAI-Organization": "OPENAI_ORGANIZATION", "OpenAI-Project": "OPENAI_PROJECT"},
		RequiresOpenAIAuth:          true,
		SupportsWebsockets:          true,
		SupportsStandaloneWebSearch: true,
		// Rust create_openai_provider: the built-in OpenAI provider may receive
		// internal tool metadata at any endpoint, including an overridden one.
		IncludeInternalMetadata: true,
	}
}

// CreateGCPProvider mirrors Rust ModelProviderInfo::create_gcp_provider. Config
// loading supplies the default command auth after resolving its working
// directory.
func CreateGCPProvider() ProviderInfo {
	return ProviderInfo{
		Name:               GCPProviderName,
		WireAPI:            WireAPIResponses,
		RequiresOpenAIAuth: false,
		SupportsWebsockets: false,
	}
}

// GCPRuntimeBaseURL mirrors Rust model-provider gcp::vertex_base_url: the
// configured project/location win over GOOGLE_CLOUD_PROJECT /
// GOOGLE_CLOUD_LOCATION, and the location defaults to `global`.
func GCPRuntimeBaseURL(info *ProviderInfo, environmentProject string, environmentLocation string) (string, error) {
	var configuredProject *string
	var configuredLocation *string
	if info != nil {
		configuredProject = info.ProjectID
		configuredLocation = info.Location
	}
	// An explicitly configured (Some) project/location wins even when it trims
	// to an empty string: Rust must reject that value instead of falling back to
	// the environment (empty_configured_project_does_not_fall_back_to_environment).
	project := ""
	projectName := GCPProjectEnvVar
	if configuredProject != nil {
		project = strings.TrimSpace(*configuredProject)
		projectName = "model_providers.gcp.project_id"
	} else {
		project = strings.TrimSpace(environmentProject)
	}
	if configuredProject == nil && project == "" {
		return "", fmt.Errorf(
			"Missing environment variable: `%s`. Set model_providers.gcp.project_id or %s to your Google Cloud project ID, or configure model_providers.gcp.base_url.",
			GCPProjectEnvVar, GCPProjectEnvVar,
		)
	}
	location := ""
	locationName := GCPLocationEnvVar
	if configuredLocation != nil {
		location = strings.TrimSpace(*configuredLocation)
		locationName = "model_providers.gcp.location"
	} else {
		location = strings.TrimSpace(environmentLocation)
		if location == "" {
			location = GCPDefaultLocation
		}
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{projectName, project},
		{locationName, location},
	} {
		if !validGCPResourceName(field.value) {
			return "", fmt.Errorf("%s must be non-empty and contain only ASCII letters, digits, and hyphens", field.name)
		}
	}
	return fmt.Sprintf("https://aiplatform.googleapis.com/v1/projects/%s/locations/%s/publishers/openai/v1", project, location), nil
}

func validGCPResourceName(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '-' {
			continue
		}
		return false
	}
	return true
}

// MergeGCPProviderOverrides mirrors Rust merge_gcp_provider_overrides: only
// base_url, auth, http_headers, project_id, location, and credential_file may
// change on the built-in provider.
func MergeGCPProviderOverrides(builtIn *ProviderInfo, overrides ProviderInfo) error {
	if err := overrides.ValidateGCPCredentialFile(); err != nil {
		return fmt.Errorf("model_providers.%s %s", GCPProviderID, err)
	}
	if err := overrides.Validate(); err != nil {
		return fmt.Errorf("model_providers.%s %s", GCPProviderID, err)
	}
	baseURL := overrides.BaseURL
	overrides.BaseURL = ""
	auth := overrides.Auth
	overrides.Auth = nil
	credentialFile := overrides.CredentialFile
	overrides.CredentialFile = nil
	httpHeaders := overrides.HTTPHeaders
	overrides.HTTPHeaders = nil
	projectID := overrides.ProjectID
	overrides.ProjectID = nil
	location := overrides.Location
	overrides.Location = nil
	if !(&overrides).isZero() {
		return fmt.Errorf("model_providers.%s only supports changing `base_url`, `auth`, `http_headers`, `project_id`, `location`, and `credential_file`; other non-default provider fields are not supported", GCPProviderID)
	}
	if builtIn == nil {
		return nil
	}
	builtIn.ProjectID = projectID
	builtIn.Location = location
	builtIn.CredentialFile = credentialFile
	if baseURL != "" {
		builtIn.BaseURL = baseURL
	}
	if auth != nil {
		builtIn.Auth = cloneProviderAuthInfo(auth)
	}
	if len(httpHeaders) > 0 {
		if builtIn.HTTPHeaders == nil {
			builtIn.HTTPHeaders = map[string]string{}
		}
		for name, value := range httpHeaders {
			builtIn.HTTPHeaders[name] = value
		}
	}
	return nil
}

func CreateAmazonBedrockProvider(aws *ProviderAWSAuthInfo) ProviderInfo {
	if aws == nil {
		aws = &ProviderAWSAuthInfo{}
	}
	return ProviderInfo{
		Name: AmazonBedrockProviderName,
		// An empty base URL means the runtime derives the regional Mantle endpoint.
		BaseURL:            "",
		AWS:                &ProviderAWSAuthInfo{Profile: aws.Profile, Region: aws.Region},
		WireAPI:            WireAPIResponses,
		HTTPHeaders:        map[string]string{AmazonBedrockMantleClientHeader: AmazonBedrockMantleClientValue},
		RequiresOpenAIAuth: false,
		SupportsWebsockets: false,
	}
}

// CreateAmazonBedrockRuntimeProvider mirrors Rust
// create_amazon_bedrock_runtime_provider (model-provider-info/src/lib.rs): the
// runtime variant shares the Bedrock setup but drops the Mantle client header.
func CreateAmazonBedrockRuntimeProvider(aws *ProviderAWSAuthInfo) ProviderInfo {
	provider := CreateAmazonBedrockProvider(aws)
	provider.Name = AmazonBedrockRuntimeProviderName
	return provider
}

func CreateOSSProvider(defaultProviderPort uint16, wireAPI WireAPI) ProviderInfo {
	port := defaultProviderPort
	if value := strings.TrimSpace(os.Getenv("CODEX_OSS_PORT")); value != "" {
		if parsed, err := strconv.ParseUint(value, 10, 16); err == nil {
			port = uint16(parsed)
		}
	}
	baseURL := strings.TrimSpace(os.Getenv("CODEX_OSS_BASE_URL"))
	if baseURL == "" {
		baseURL = fmt.Sprintf("http://localhost:%d/v1", port)
	}
	return CreateOSSProviderWithBaseURL(baseURL, wireAPI)
}

func CreateOSSProviderWithBaseURL(baseURL string, wireAPI WireAPI) ProviderInfo {
	if wireAPI == "" {
		wireAPI = WireAPIResponses
	}
	return ProviderInfo{
		Name:               "gpt-oss",
		BaseURL:            baseURL,
		WireAPI:            wireAPI,
		RequiresOpenAIAuth: false,
		SupportsWebsockets: false,
	}
}

func BuiltInProviders(openAIBaseURL string) map[string]ProviderInfo {
	return map[string]ProviderInfo{
		OpenAIProviderID:               CreateOpenAIProvider(openAIBaseURL),
		AmazonBedrockProviderID:        CreateAmazonBedrockProvider(nil),
		AmazonBedrockRuntimeProviderID: CreateAmazonBedrockRuntimeProvider(nil),
		GCPProviderID:                  CreateGCPProvider(),
		OllamaOSSProviderID:            CreateOSSProvider(DefaultOllamaPort, WireAPIResponses),
		LMStudioOSSProviderID:          CreateOSSProvider(DefaultLMStudioPort, WireAPIResponses),
	}
}

func MergeConfiguredProviders(providers map[string]ProviderInfo, configured map[string]ProviderInfo) (map[string]ProviderInfo, error) {
	out := cloneProviderMap(providers)
	for key, provider := range configured {
		if key == OpenAIProviderID {
			// Rust #57567: the built-in provider keeps its identity,
			// authentication, and inference routing; only catalog routing is
			// configurable through `[model_providers.openai]`.
			if catalogURL := provider.ModelCatalogURL; catalogURL != "" {
				if err := validateBuiltinOpenAICatalogURL(catalogURL); err != nil {
					return nil, err
				}
				if builtIn, ok := out[key]; ok {
					builtIn.ModelCatalogURL = catalogURL
					out[key] = builtIn
				}
			}
			continue
		}
		if key == GCPProviderID {
			builtIn := out[key]
			if err := MergeGCPProviderOverrides(&builtIn, provider); err != nil {
				return nil, err
			}
			out[key] = builtIn
			continue
		}
		if isBedrockProviderID(key) {
			baseURLOverride := provider.BaseURL
			provider.BaseURL = ""
			authOverride := provider.Auth
			provider.Auth = nil
			awsOverride := provider.AWS
			provider.AWS = nil
			httpHeadersOverride := provider.HTTPHeaders
			provider.HTTPHeaders = nil
			if !(&provider).isZero() {
				return nil, fmt.Errorf("model_providers.%s only supports changing `base_url`, `auth`, `http_headers`, `aws.profile`, `aws.region`, `aws.credential_export`, and `aws.auth_refresh`; other non-default provider fields are not supported", key)
			}
			builtIn := out[key]
			builtIn.BaseURL = baseURLOverride
			builtIn.Auth = cloneProviderAuthInfo(authOverride)
			if awsOverride != nil {
				builtIn.AWS = cloneProviderAWSAuthInfoConfig(awsOverride)
			}
			if len(httpHeadersOverride) > 0 {
				if builtIn.HTTPHeaders == nil {
					builtIn.HTTPHeaders = map[string]string{}
				}
				for name, value := range httpHeadersOverride {
					builtIn.HTTPHeaders[name] = value
				}
			}
			out[key] = builtIn
			continue
		}
		if _, exists := out[key]; !exists {
			out[key] = provider
		}
	}
	return out, nil
}

// validateBuiltinOpenAICatalogURL enforces Rust #57567's catalog destination
// rules for the built-in OpenAI provider: HTTPS, an allowed ChatGPT host, and
// no embedded credentials.
func validateBuiltinOpenAICatalogURL(catalogURL string) error {
	const message = "model_providers.openai.model_catalog_url must use an allowed ChatGPT host. If you need to use a 3rd party host, configure a custom model_provider"
	parsed, err := url.Parse(catalogURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return errors.New(message)
	}
	if parsed.User != nil {
		return errors.New(message)
	}
	if !network.IsAllowedChatGPTHost(parsed.Hostname()) {
		return errors.New(message)
	}
	return nil
}

func IsAzureResponsesProvider(name, baseURL string) bool {
	if strings.EqualFold(name, "azure") {
		return true
	}
	baseURL = strings.ToLower(baseURL)
	for _, marker := range []string{
		"openai.azure.",
		"cognitiveservices.azure.",
		"aoai.azure.",
		"azure-api.",
		"azurefd.",
		"windows.net/openai",
	} {
		if strings.Contains(baseURL, marker) {
			return true
		}
	}
	return false
}

func usesChatGPTCodexBaseURL(authMode string) bool {
	switch authMode {
	case "chatgpt", "chatgptAuthTokens", "chatgpt-auth-tokens", "agent-identity", "personal-access-token":
		return true
	default:
		return false
	}
}

func cloneProviderMap(in map[string]ProviderInfo) map[string]ProviderInfo {
	out := make(map[string]ProviderInfo, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (p *ProviderInfo) isZero() bool {
	return p.Name == "" &&
		p.BaseURL == "" &&
		p.ModelCatalogURL == "" &&
		p.UsageURL == "" &&
		p.EnvKey == "" &&
		p.EnvKeyInstructions == "" &&
		p.ExperimentalBearerToken == "" &&
		p.Auth == nil &&
		p.AWS == nil &&
		(p.WireAPI == "" || p.WireAPI == WireAPIResponses) &&
		len(p.QueryParams) == 0 &&
		len(p.HTTPHeaders) == 0 &&
		len(p.EnvHTTPHeaders) == 0 &&
		p.RequestMaxRetries == nil &&
		p.StreamMaxRetries == nil &&
		p.StreamIdleTimeoutMS == nil &&
		p.WebsocketConnectTimeoutMS == nil &&
		p.Capabilities == nil &&
		p.ProjectID == nil &&
		p.Location == nil &&
		p.CredentialFile == nil &&
		!p.RequiresOpenAIAuth &&
		!p.SupportsWebsockets
}

func minUint64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}
