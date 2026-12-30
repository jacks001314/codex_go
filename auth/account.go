package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var ErrInvalidAccountRequest = errors.New("invalid account request")

type PlanType string

const (
	PlanUnknown                     PlanType = "unknown"
	PlanFree                        PlanType = "free"
	PlanGo                          PlanType = "go"
	PlanPlus                        PlanType = "plus"
	PlanPro                         PlanType = "pro"
	PlanProlite                     PlanType = "prolite"
	PlanProMax                      PlanType = "promax"
	PlanTeam                        PlanType = "team"
	PlanSelfServeBusinessProlite    PlanType = "self_serve_business_prolite"
	PlanSelfServeBusinessUsageBased PlanType = "self_serve_business_usage_based"
	PlanBusiness                    PlanType = "business"
	PlanEnt26                       PlanType = "ent26"
	PlanHcConsumption               PlanType = "hc_consumption"
	PlanLaw                         PlanType = "law"
	PlanFinServ                     PlanType = "finserv"
	PlanEnterpriseCBPAutomation     PlanType = "enterprise_cbp_automation"
	PlanEnterpriseCBPUsageBased     PlanType = "enterprise_cbp_usage_based"
	PlanEnterprise                  PlanType = "enterprise"
	PlanEdu                         PlanType = "edu"
	PlanEduPlus                     PlanType = "edu_plus"
	PlanEduPro                      PlanType = "edu_pro"
	PlanSci                         PlanType = "sci"
	PlanSciPlus                     PlanType = "sci_plus"
)

func (p PlanType) IsBusinessLike() bool {
	switch p {
	case PlanBusiness, PlanEnt26, PlanHcConsumption, PlanLaw, PlanFinServ,
		PlanEnterpriseCBPAutomation, PlanEnterpriseCBPUsageBased:
		return true
	default:
		return false
	}
}

// HasNativeUSDThreadUsage reports whether the plan is billed directly in dollars,
// so the server-reported USD amount describes its usage
// (Rust PlanType::has_native_usd_thread_usage, #66340).
func (p PlanType) HasNativeUSDThreadUsage() bool {
	switch p {
	case PlanEnt26, PlanHcConsumption, PlanLaw, PlanFinServ:
		return true
	default:
		return false
	}
}

// SupportsThreadUsage reports whether billing estimates describe the plan
// (Rust PlanType::supports_thread_usage, #66340).
func (p PlanType) SupportsThreadUsage() bool {
	return p.HasNativeUSDThreadUsage() ||
		p == PlanBusiness ||
		p == PlanEnterpriseCBPUsageBased ||
		p == PlanEnterpriseCBPAutomation
}

// IsEducationLike groups education plans by workspace capabilities without
// losing their SKU identity (Rust PlanType::is_education_like, #39316).
func (p PlanType) IsEducationLike() bool {
	switch p {
	case PlanEdu, PlanEduPlus, PlanEduPro:
		return true
	default:
		return false
	}
}

func (p PlanType) IsTeamLike() bool {
	switch p {
	case PlanTeam, PlanSelfServeBusinessProlite, PlanSelfServeBusinessUsageBased:
		return true
	default:
		return false
	}
}

func (p PlanType) IsWorkspaceAccount() bool {
	return p.IsTeamLike() || p.IsBusinessLike() || p.IsEducationLike() ||
		p == PlanEnterprise || p == PlanSci || p == PlanSciPlus
}

type AccountType string

const (
	AccountAPIKey        AccountType = "apiKey"
	AccountChatGPT       AccountType = "chatgpt"
	AccountAmazonBedrock AccountType = "amazonBedrock"
	AccountGcp           AccountType = "gcp"
)

type Account struct {
	Type                        AccountType `json:"type"`
	Email                       *string     `json:"email,omitempty"`
	PlanType                    PlanType    `json:"planType,omitempty"`
	UsesCodexManagedCredentials bool        `json:"usesCodexManagedCredentials,omitempty"`
	// WorkspaceName is the display name of the selected ChatGPT workspace when
	// the backend reports one (Rust Account::Chatgpt.workspace_name, #57366).
	// It is never inferred from the account id. Rust requires the field for
	// ChatGPT accounts and serializes it as null when unknown.
	WorkspaceName *string `json:"workspaceName"`
}

func (a *Account) MarshalJSON() ([]byte, error) {
	switch a.Type {
	case AccountAPIKey:
		return json.Marshal(struct {
			Type AccountType `json:"type"`
		}{Type: AccountAPIKey})
	case AccountChatGPT:
		plan := a.PlanType
		if plan == "" {
			plan = PlanUnknown
		}
		return json.Marshal(struct {
			Type          AccountType `json:"type"`
			Email         *string     `json:"email"`
			PlanType      PlanType    `json:"planType"`
			WorkspaceName *string     `json:"workspaceName"`
		}{Type: AccountChatGPT, Email: a.Email, PlanType: plan, WorkspaceName: a.WorkspaceName})
	case AccountAmazonBedrock:
		return json.Marshal(struct {
			Type                        AccountType `json:"type"`
			UsesCodexManagedCredentials bool        `json:"usesCodexManagedCredentials"`
		}{Type: AccountAmazonBedrock, UsesCodexManagedCredentials: a.UsesCodexManagedCredentials})
	case AccountGcp:
		return json.Marshal(struct {
			Type AccountType `json:"type"`
		}{Type: AccountGcp})
	default:
		type accountAlias Account
		return json.Marshal(accountAlias(*a))
	}
}

func AccountFromAuth(snapshot *AuthDotJSON) *Account {
	if snapshot == nil {
		return nil
	}
	switch snapshot.Mode() {
	case "api-key":
		return &Account{Type: AccountAPIKey}
	case "chatgpt", "chatgptAuthTokens":
		claims := ChatGPTClaimsFromJWT(stringFromAny(snapshot.Tokens, "access_token"))
		email := firstNonEmptyAccount(
			stringFromAny(snapshot.Tokens, "email"),
			claims.Email,
		)
		plan := firstNonEmptyAccount(
			stringFromAny(snapshot.Tokens, "plan_type"),
			stringFromAny(snapshot.Tokens, "chatgpt_plan_type"),
			claims.PlanType,
		)
		return &Account{
			Type:     AccountChatGPT,
			Email:    stringPtrIfNotEmpty(email),
			PlanType: planFromString(plan),
		}
	case "bedrock-api-key":
		return &Account{Type: AccountAmazonBedrock, UsesCodexManagedCredentials: true}
	case "bedrock-access-keys":
		return &Account{Type: AccountAmazonBedrock, UsesCodexManagedCredentials: true}
	case "personal-access-token":
		return AccountFromPersonalAccessTokenMetadata(personalAccessTokenMetadataFromAuth(snapshot))
	case "agent-identity":
		return accountFromAgentIdentity(snapshot.AgentIdentity)
	default:
		return nil
	}
}

func AccountIDFromAuthForRestrictions(snapshot *AuthDotJSON) string {
	if snapshot == nil {
		return ""
	}
	accountID := firstNonEmptyAccount(
		stringFromAny(snapshot.Tokens, "account_id"),
		stringFromAny(snapshot.Tokens, "chatgpt_account_id"),
		stringFromAny(snapshot.Tokens, "accountId"),
		stringFromAny(snapshot.Tokens, "chatgptAccountId"),
	)
	if accountID != "" {
		return strings.TrimSpace(accountID)
	}
	if snapshot.Mode() == "agent-identity" {
		accountID = accountIDFromAgentIdentity(snapshot.AgentIdentity)
		if accountID != "" {
			return accountID
		}
	}
	for _, key := range []string{"id_token", "access_token"} {
		claims := ChatGPTClaimsFromJWT(stringFromAny(snapshot.Tokens, key))
		if strings.TrimSpace(claims.AccountID) != "" {
			return strings.TrimSpace(claims.AccountID)
		}
	}
	return ""
}

// ChatGPTAccessTokenFromAuth returns the stored OAuth access token. Callers
// that need a ChatGPT login must check AuthDotJSON.Mode first.
func ChatGPTAccessTokenFromAuth(snapshot *AuthDotJSON) string {
	if snapshot == nil {
		return ""
	}
	return strings.TrimSpace(stringFromAny(snapshot.Tokens, "access_token"))
}

func ChatGPTUserIDFromAuth(snapshot *AuthDotJSON) string {
	if snapshot == nil {
		return ""
	}
	userID := firstNonEmptyAccount(
		stringFromAny(snapshot.Tokens, "chatgpt_user_id"),
		stringFromAny(snapshot.Tokens, "user_id"),
		stringFromAny(snapshot.Tokens, "chatgptUserId"),
		stringFromAny(snapshot.Tokens, "userId"),
	)
	if userID != "" {
		return strings.TrimSpace(userID)
	}
	if record := AgentIdentityRecordFromAuth(snapshot); record != nil {
		return strings.TrimSpace(record.ChatGPTUserID)
	}
	for _, key := range []string{"access_token", "id_token"} {
		if value := claimStringFromJWT(stringFromAny(snapshot.Tokens, key), "chatgpt_user_id"); value != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// ChatGPTAccountUserIDFromAuth returns the access token's opaque
// chatgpt_account_user_id claim only when the token's workspace matches the
// selected account (Rust #43524). Missing, malformed, or cross-workspace claims
// return no identity and never fall back to another user ID.
func ChatGPTAccountUserIDFromAuth(snapshot *AuthDotJSON) string {
	if snapshot == nil {
		return ""
	}
	selectedAccountID := firstNonEmptyAccount(
		stringFromAny(snapshot.Tokens, "account_id"),
		stringFromAny(snapshot.Tokens, "chatgpt_account_id"),
		stringFromAny(snapshot.Tokens, "accountId"),
		stringFromAny(snapshot.Tokens, "chatgptAccountId"),
	)
	if selectedAccountID == "" || selectedAccountID != strings.TrimSpace(selectedAccountID) {
		return ""
	}
	accessToken := stringFromAny(snapshot.Tokens, "access_token")
	if strings.TrimSpace(accessToken) == "" {
		return ""
	}
	claims := ChatGPTClaimsFromJWT(accessToken)
	if claims.AccountID != selectedAccountID || claims.AccountUserID == "" || claims.AccountUserID != strings.TrimSpace(claims.AccountUserID) {
		return ""
	}
	return claims.AccountUserID
}

func accountIDFromAgentIdentity(value any) string {
	record := agentIdentityRecordFromAny(value)
	if record != nil {
		return strings.TrimSpace(record.AccountID)
	}
	switch identity := value.(type) {
	case string:
		return strings.TrimSpace(ChatGPTClaimsFromJWT(identity).AccountID)
	default:
		return ""
	}
}

// ChatGPTPlanTypeRawFromAuth returns the unparsed ChatGPT plan string carried by
// the auth snapshot (Rust `CodexAuth::get_chatgpt_plan_type_raw`). Unknown plans
// keep their raw value so callers can tell them apart from a missing plan or
// from a different unrecognized plan.
func ChatGPTPlanTypeRawFromAuth(snapshot *AuthDotJSON) string {
	if snapshot == nil {
		return ""
	}
	if plan := firstNonEmptyAccount(
		stringFromAny(snapshot.Tokens, "plan_type"),
		stringFromAny(snapshot.Tokens, "chatgpt_plan_type"),
		stringFromAny(snapshot.Tokens, "planType"),
		stringFromAny(snapshot.Tokens, "chatgptPlanType"),
	); plan != "" {
		return strings.TrimSpace(plan)
	}
	for _, key := range []string{"access_token", "id_token"} {
		claims := ChatGPTClaimsFromJWT(stringFromAny(snapshot.Tokens, key))
		if strings.TrimSpace(claims.PlanType) != "" {
			return strings.TrimSpace(claims.PlanType)
		}
	}
	return ""
}

func accountFromAgentIdentity(value any) *Account {
	record := agentIdentityRecordFromAny(value)
	if record != nil {
		return &Account{
			Type:     AccountChatGPT,
			Email:    cloneStringPtr(record.Email),
			PlanType: planFromString(string(record.PlanType)),
		}
	}
	token, ok := value.(string)
	if !ok {
		return nil
	}
	claims := ChatGPTClaimsFromJWT(token)
	if strings.TrimSpace(claims.Email) == "" && strings.TrimSpace(claims.PlanType) == "" && strings.TrimSpace(claims.AccountID) == "" {
		return nil
	}
	return &Account{
		Type:     AccountChatGPT,
		Email:    stringPtrIfNotEmpty(claims.Email),
		PlanType: planFromString(claims.PlanType),
	}
}

func agentIdentityRecordFromAny(value any) *AgentIdentityAuthRecord {
	switch identity := value.(type) {
	case *AgentIdentityAuthRecord:
		return identity
	case AgentIdentityAuthRecord:
		record := identity
		return &record
	case map[string]any:
		record := &AgentIdentityAuthRecord{
			AgentRuntimeID:        firstNonEmptyAccount(stringFromAny(identity, "agent_runtime_id"), stringFromAny(identity, "agentRuntimeId")),
			AgentPrivateKey:       firstNonEmptyAccount(stringFromAny(identity, "agent_private_key"), stringFromAny(identity, "agentPrivateKey")),
			AccountID:             firstNonEmptyAccount(stringFromAny(identity, "account_id"), stringFromAny(identity, "accountId"), stringFromAny(identity, "chatgpt_account_id"), stringFromAny(identity, "chatgptAccountId")),
			ChatGPTUserID:         firstNonEmptyAccount(stringFromAny(identity, "chatgpt_user_id"), stringFromAny(identity, "chatgptUserId")),
			PlanType:              planFromString(firstNonEmptyAccount(stringFromAny(identity, "plan_type"), stringFromAny(identity, "planType"), stringFromAny(identity, "chatgpt_plan_type"), stringFromAny(identity, "chatgptPlanType"))),
			ChatGPTAccountFedRAMP: boolFromAny(identity, "chatgpt_account_is_fedramp") || boolFromAny(identity, "chatgptAccountIsFedramp"),
		}
		email := firstNonEmptyAccount(stringFromAny(identity, "email"), stringFromAny(identity, "account_email"), stringFromAny(identity, "accountEmail"))
		record.Email = stringPtrIfNotEmpty(email)
		taskID := firstNonEmptyAccount(stringFromAny(identity, "task_id"), stringFromAny(identity, "taskId"))
		record.TaskID = stringPtrIfNotEmpty(taskID)
		if strings.TrimSpace(record.AccountID) == "" && strings.TrimSpace(record.ChatGPTUserID) == "" && record.Email == nil && record.PlanType == "" {
			return nil
		}
		return record
	default:
		return nil
	}
}

func AgentIdentityRecordFromAuth(snapshot *AuthDotJSON) *AgentIdentityAuthRecord {
	if snapshot == nil || snapshot.Mode() != "agent-identity" {
		return nil
	}
	record := agentIdentityRecordFromAny(snapshot.AgentIdentity)
	if record == nil {
		return nil
	}
	clone := *record
	clone.Email = cloneStringPtr(record.Email)
	clone.TaskID = cloneStringPtr(record.TaskID)
	return &clone
}

func personalAccessTokenMetadataFromAuth(snapshot *AuthDotJSON) *PersonalAccessTokenMetadata {
	if snapshot == nil || snapshot.Tokens == nil {
		return nil
	}
	accountID := stringFromAny(snapshot.Tokens, "chatgpt_account_id")
	userID := stringFromAny(snapshot.Tokens, "chatgpt_user_id")
	planType := stringFromAny(snapshot.Tokens, "chatgpt_plan_type")
	emailValue, ok := snapshot.Tokens["email"]
	var email *string
	switch value := emailValue.(type) {
	case string:
		email = stringPtrIfNotEmpty(value)
	case *string:
		email = cloneStringPtr(value)
	case nil:
	default:
		text := strings.TrimSpace(fmt.Sprint(value))
		email = stringPtrIfNotEmpty(text)
	}
	if accountID == "" && userID == "" && planType == "" && !ok {
		return nil
	}
	return &PersonalAccessTokenMetadata{
		Email:                 email,
		ChatGPTUserID:         userID,
		ChatGPTAccountID:      accountID,
		ChatGPTPlanType:       planType,
		ChatGPTAccountFedRAMP: boolFromAny(snapshot.Tokens, "chatgpt_account_is_fedramp"),
	}
}

type LoginAccountParams struct {
	Type                  AccountType `json:"type"`
	APIKey                string      `json:"apiKey,omitempty"`
	CodexStreamlinedLogin bool        `json:"codexStreamlinedLogin,omitempty"`
	AccessToken           string      `json:"accessToken,omitempty"`
	ChatGPTAccountID      string      `json:"chatgptAccountId,omitempty"`
	ChatGPTPlanType       *string     `json:"chatgptPlanType,omitempty"`
	AccessKeyID           string      `json:"accessKeyId,omitempty"`
	SecretAccessKey       string      `json:"secretAccessKey,omitempty"`
	SessionToken          string      `json:"sessionToken,omitempty"`
	Region                string      `json:"region,omitempty"`
	// ProviderID selects Amazon Bedrock Mantle (amazonBedrock, the default) or
	// Amazon Bedrock Runtime (amazonBedrockRuntime). Rust #62222.
	ProviderID *string `json:"providerId,omitempty"`
}

func (p *LoginAccountParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	switch p.Type {
	case AccountAPIKey:
		return json.Marshal(struct {
			Type   AccountType `json:"type"`
			APIKey string      `json:"apiKey"`
		}{
			Type:   AccountAPIKey,
			APIKey: p.APIKey,
		})
	case AccountChatGPT:
		return json.Marshal(struct {
			Type                  AccountType `json:"type"`
			CodexStreamlinedLogin bool        `json:"codexStreamlinedLogin,omitempty"`
		}{
			Type:                  AccountChatGPT,
			CodexStreamlinedLogin: p.CodexStreamlinedLogin,
		})
	case "chatgptDeviceCode":
		return json.Marshal(struct {
			Type AccountType `json:"type"`
		}{Type: p.Type})
	case "chatgptAuthTokens":
		return json.Marshal(struct {
			Type             AccountType `json:"type"`
			AccessToken      string      `json:"accessToken"`
			ChatGPTAccountID string      `json:"chatgptAccountId"`
			ChatGPTPlanType  *string     `json:"chatgptPlanType"`
		}{
			Type:             p.Type,
			AccessToken:      p.AccessToken,
			ChatGPTAccountID: p.ChatGPTAccountID,
			ChatGPTPlanType:  cloneStringPtr(p.ChatGPTPlanType),
		})
	case AccountAmazonBedrock:
		return json.Marshal(struct {
			Type       AccountType `json:"type"`
			APIKey     string      `json:"apiKey"`
			Region     string      `json:"region"`
			ProviderID *string     `json:"providerId,omitempty"`
		}{
			Type:       AccountAmazonBedrock,
			APIKey:     p.APIKey,
			Region:     p.Region,
			ProviderID: cloneStringPtr(p.ProviderID),
		})
	case "amazonBedrockAccessKeys":
		return json.Marshal(struct {
			Type            AccountType `json:"type"`
			AccessKeyID     string      `json:"accessKeyId"`
			SecretAccessKey string      `json:"secretAccessKey"`
			SessionToken    string      `json:"sessionToken,omitempty"`
			Region          string      `json:"region"`
			ProviderID      *string     `json:"providerId,omitempty"`
		}{
			Type:            p.Type,
			AccessKeyID:     p.AccessKeyID,
			SecretAccessKey: p.SecretAccessKey,
			SessionToken:    p.SessionToken,
			Region:          p.Region,
			ProviderID:      cloneStringPtr(p.ProviderID),
		})
	default:
		type loginAccountParamsAlias LoginAccountParams
		return json.Marshal((*loginAccountParamsAlias)(p))
	}
}

func (p *LoginAccountParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidAccountRequest)
	}
	switch p.Type {
	case AccountAPIKey:
		if strings.TrimSpace(p.APIKey) == "" {
			return fmt.Errorf("%w: apiKey is required", ErrInvalidAccountRequest)
		}
	case AccountChatGPT:
	case "chatgptDeviceCode":
	case "chatgptAuthTokens":
		if strings.TrimSpace(p.AccessToken) == "" {
			return fmt.Errorf("%w: accessToken is required", ErrInvalidAccountRequest)
		}
		if strings.TrimSpace(p.ChatGPTAccountID) == "" {
			return fmt.Errorf("%w: chatgptAccountId is required", ErrInvalidAccountRequest)
		}
	case AccountAmazonBedrock:
		if strings.TrimSpace(p.APIKey) == "" {
			return fmt.Errorf("%w: apiKey is required", ErrInvalidAccountRequest)
		}
		if strings.TrimSpace(p.Region) == "" {
			return fmt.Errorf("%w: region is required", ErrInvalidAccountRequest)
		}
	case "amazonBedrockAccessKeys":
		if strings.TrimSpace(p.AccessKeyID) == "" || strings.TrimSpace(p.SecretAccessKey) == "" {
			return fmt.Errorf("%w: accessKeyId and secretAccessKey are required", ErrInvalidAccountRequest)
		}
		if strings.TrimSpace(p.Region) == "" {
			return fmt.Errorf("%w: region is required", ErrInvalidAccountRequest)
		}
	default:
		return fmt.Errorf("%w: unsupported login type %q", ErrInvalidAccountRequest, p.Type)
	}
	return nil
}

type LoginAccountResponse struct {
	Type            AccountType `json:"type"`
	LoginID         string      `json:"loginId,omitempty"`
	AuthURL         string      `json:"authUrl,omitempty"`
	VerificationURL string      `json:"verificationUrl,omitempty"`
	UserCode        string      `json:"userCode,omitempty"`
}

type CancelLoginAccountParams struct {
	LoginID string `json:"loginId"`
}

func (p *CancelLoginAccountParams) Validate() error {
	if p == nil || strings.TrimSpace(p.LoginID) == "" {
		return fmt.Errorf("%w: loginId is required", ErrInvalidAccountRequest)
	}
	return nil
}

type CancelLoginAccountStatus string

const (
	CancelLoginCanceled CancelLoginAccountStatus = "canceled"
	CancelLoginNotFound CancelLoginAccountStatus = "notFound"
)

type CancelLoginAccountResponse struct {
	Status CancelLoginAccountStatus `json:"status"`
}

type LogoutAccountResponse struct{}

type ChatGPTAuthTokensRefreshReason string

const RefreshUnauthorized ChatGPTAuthTokensRefreshReason = "unauthorized"

type ChatGPTAuthTokensRefreshParams struct {
	Reason            ChatGPTAuthTokensRefreshReason `json:"reason"`
	PreviousAccountID *string                        `json:"previousAccountId"`
}

type ChatGPTAuthTokensRefreshResponse struct {
	AccessToken      string  `json:"accessToken"`
	ChatGPTAccountID string  `json:"chatgptAccountId"`
	ChatGPTPlanType  *string `json:"chatgptPlanType"`
}

// Format redacts the refreshed access token from diagnostic output.
func (r ChatGPTAuthTokensRefreshResponse) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "auth.ChatGPTAuthTokensRefreshResponse{AccessToken:<redacted>, ChatGPTAccountID:%q, ChatGPTPlanType:%v}",
		r.ChatGPTAccountID, r.ChatGPTPlanType)
}

func (r *ChatGPTAuthTokensRefreshResponse) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		AccessToken      string  `json:"accessToken"`
		ChatGPTAccountID string  `json:"chatgptAccountId"`
		ChatGPTPlanType  *string `json:"chatgptPlanType"`
	}{
		AccessToken:      r.AccessToken,
		ChatGPTAccountID: r.ChatGPTAccountID,
		ChatGPTPlanType:  cloneStringPtr(r.ChatGPTPlanType),
	})
}

type GetAccountParams struct {
	RefreshToken bool `json:"refreshToken,omitempty"`
}

type GetAccountResponse struct {
	Account            *Account `json:"account"`
	RequiresOpenAIAuth bool     `json:"requiresOpenaiAuth"`
	// UserID is the canonical ChatGPT user id taken from the same
	// authenticated snapshot as Account (Rust GetAccountResponse.userId,
	// #60004). It is null for API-only, Bedrock and signed-out sessions, and
	// for snapshots that do not carry one.
	UserID *string `json:"userId"`
	// WorkspaceRouting is the discovered routing for the selected ChatGPT
	// workspace (Rust GetAccountResponse.workspaceRouting); null when the
	// account has no ChatGPT workspace or no routing was discovered.
	WorkspaceRouting *WorkspaceRouting `json:"workspaceRouting"`
}

type AccountUpdatedNotification struct {
	AuthMode *string   `json:"authMode"`
	PlanType *PlanType `json:"planType"`
	// Reason is set when initial routing discovery completes for the same
	// authenticated owner (Rust #62145); login, logout and workspace switches
	// serialize it as null.
	Reason *AccountUpdateReason `json:"reason"`
}

// AccountUpdateReason mirrors Rust v2 AccountUpdateReason, the reason carried
// by an account/updated notification.
type AccountUpdateReason string

const (
	// AccountUpdateReasonWorkspaceRoutingReady marks the initial saved-workspace
	// routing notification sent to a connection once discovery resolved for an
	// unchanged authenticated owner.
	AccountUpdateReasonWorkspaceRoutingReady AccountUpdateReason = "workspaceRoutingReady"
	// AccountUpdateReasonUnknown is Rust's catch-all variant.
	AccountUpdateReasonUnknown AccountUpdateReason = "unknown"
)

type GetAccountRateLimitsResponse struct {
	RateLimits            RateLimitSnapshot             `json:"rateLimits"`
	RateLimitsByLimitID   map[string]RateLimitSnapshot  `json:"rateLimitsByLimitId"`
	RateLimitResetCredits *RateLimitResetCreditsSummary `json:"rateLimitResetCredits"`
	// OrdinaryUsageAllowed is the backend decision for ordinary included usage,
	// null when unavailable (clients must not infer recovery).
	OrdinaryUsageAllowed *bool `json:"ordinaryUsageAllowed"`
	// AccountID is the account associated with this usage snapshot, when the
	// backend supplied it.
	AccountID *string `json:"accountId"`
	// RateLimitUpsell is the backend-owned banner payload (snake_case nested
	// keys); null leaves the client's existing UI unchanged.
	RateLimitUpsell json.RawMessage `json:"rateLimitUpsell"`
}

// GetAccountRateLimitsParams carries the usage-read capabilities of the
// requesting client (Rust v2 GetAccountRateLimitsParams, #42358). Capabilities
// are never inferred from the caller's experiment arm.
type GetAccountRateLimitsParams struct {
	// ThreadID scopes a usage read to a loaded thread's provider. Omitted or
	// explicit null both read the global account/provider route. Thread
	// overrides select the provider, but never redirect ChatGPT credentials
	// (Rust GetAccountRateLimitsParams::thread_id).
	ThreadID json.RawMessage `json:"threadId,omitempty"`
	// SupportsLunaReserve lets an eligible ChatGPT session record automatic
	// Luna Reserve fallback exposure after ordinary usage is blocked.
	SupportsLunaReserve bool `json:"supportsLunaReserve,omitempty"`
	// ExcludeResetCreditDetails skips the separate reset-credit detail lookup
	// for background polls; the usage response still carries the available
	// count.
	ExcludeResetCreditDetails bool `json:"excludeResetCreditDetails,omitempty"`
}

// NullableGetAccountRateLimitsParams preserves omitted and null parameters,
// mirroring Rust's Option<GetAccountRateLimitsParams>.
type NullableGetAccountRateLimitsParams = *GetAccountRateLimitsParams

// ThreadIDValue distinguishes omitted/null (ok=false) from an explicit string
// (ok=true, value=raw). A JSON null is treated as no thread scope, matching
// Rust Option<String>; non-string values fail the same way serde would.
func (p GetAccountRateLimitsParams) ThreadIDValue() (string, bool, error) {
	raw := strings.TrimSpace(string(p.ThreadID))
	if raw == "" || raw == "null" {
		return "", false, nil
	}
	var value string
	if err := json.Unmarshal(p.ThreadID, &value); err != nil {
		return "", true, err
	}
	return strings.TrimSpace(value), true, nil
}

func (r *GetAccountRateLimitsResponse) MarshalJSON() ([]byte, error) {
	rateLimits := RateLimitSnapshot{}
	var byLimitID map[string]RateLimitSnapshot
	var resetCredits *RateLimitResetCreditsSummary
	var ordinaryUsageAllowed *bool
	var accountID *string
	var rateLimitUpsell json.RawMessage
	if r != nil {
		rateLimits = cloneRateLimitSnapshot(r.RateLimits)
		byLimitID = cloneRateLimitMap(r.RateLimitsByLimitID)
		resetCredits = cloneRateLimitResetCredits(r.RateLimitResetCredits)
		ordinaryUsageAllowed = cloneBoolValue(r.OrdinaryUsageAllowed)
		accountID = cloneStringPtr(r.AccountID)
		rateLimitUpsell = append(json.RawMessage(nil), r.RateLimitUpsell...)
	}
	return json.Marshal(struct {
		RateLimits            RateLimitSnapshot             `json:"rateLimits"`
		RateLimitsByLimitID   map[string]RateLimitSnapshot  `json:"rateLimitsByLimitId"`
		RateLimitResetCredits *RateLimitResetCreditsSummary `json:"rateLimitResetCredits"`
		OrdinaryUsageAllowed  *bool                         `json:"ordinaryUsageAllowed"`
		AccountID             *string                       `json:"accountId"`
		RateLimitUpsell       json.RawMessage               `json:"rateLimitUpsell"`
	}{
		RateLimits:            rateLimits,
		RateLimitsByLimitID:   byLimitID,
		RateLimitResetCredits: resetCredits,
		OrdinaryUsageAllowed:  ordinaryUsageAllowed,
		AccountID:             accountID,
		RateLimitUpsell:       rateLimitUpsell,
	})
}

type RateLimitSnapshot struct {
	LimitID   *string `json:"limitId"`
	LimitName *string `json:"limitName"`
	// NormalModelSlug is the normal model whose display name and reasoning
	// options describe this quota alias (Rust v2 RateLimitSnapshot).
	NormalModelSlug *string                    `json:"normalModelSlug"`
	Primary         *RateLimitWindow           `json:"primary"`
	Secondary       *RateLimitWindow           `json:"secondary"`
	Credits         *CreditsSnapshot           `json:"credits"`
	IndividualLimit *SpendControlLimitSnapshot `json:"individualLimit"`
	// SpendControlReached is the backend-reported spend-control state; null means
	// unavailable, not a sparse-update recovery.
	SpendControlReached  *bool                 `json:"spendControlReached"`
	PlanType             *PlanType             `json:"planType"`
	RateLimitReachedType *RateLimitReachedType `json:"rateLimitReachedType"`
}

func EmptyRateLimitSnapshot() RateLimitSnapshot {
	return RateLimitSnapshot{}
}

type RateLimitReachedType string

const (
	RateLimitReached                 RateLimitReachedType = "rate_limit_reached"
	WorkspaceOwnerCreditsDepleted    RateLimitReachedType = "workspace_owner_credits_depleted"
	WorkspaceMemberCreditsDepleted   RateLimitReachedType = "workspace_member_credits_depleted"
	WorkspaceOwnerUsageLimitReached  RateLimitReachedType = "workspace_owner_usage_limit_reached"
	WorkspaceMemberUsageLimitReached RateLimitReachedType = "workspace_member_usage_limit_reached"
)

type RateLimitWindow struct {
	UsedPercent        int32  `json:"usedPercent"`
	WindowDurationMins *int64 `json:"windowDurationMins"`
	ResetsAt           *int64 `json:"resetsAt"`
}

type CreditsSnapshot struct {
	HasCredits bool    `json:"hasCredits"`
	Unlimited  bool    `json:"unlimited"`
	Balance    *string `json:"balance"`
}

type SpendControlUnit string

const (
	SpendControlUnitCredit SpendControlUnit = "credit"
	SpendControlUnitUSD    SpendControlUnit = "usd"
)

type SpendControlLimitSnapshot struct {
	Unit             SpendControlUnit `json:"unit"`
	Limit            string           `json:"limit"`
	Used             string           `json:"used"`
	RemainingPercent int32            `json:"remainingPercent"`
	ResetsAt         int64            `json:"resetsAt"`
}

type RateLimitResetCreditsSummary struct {
	AvailableCount int64 `json:"availableCount"`
}

type AccountRateLimitsUpdatedNotification struct {
	RateLimits RateLimitSnapshot `json:"rateLimits"`
}

type ConsumeRateLimitResetCreditParams struct {
	IdempotencyKey string `json:"idempotencyKey"`
}

func (p *ConsumeRateLimitResetCreditParams) Validate() error {
	if p == nil || strings.TrimSpace(p.IdempotencyKey) == "" {
		return fmt.Errorf("%w: idempotencyKey is required", ErrInvalidAccountRequest)
	}
	return nil
}

type ConsumeRateLimitResetCreditOutcome string

const (
	ResetCreditOutcomeReset           ConsumeRateLimitResetCreditOutcome = "reset"
	ResetCreditOutcomeNothingToReset  ConsumeRateLimitResetCreditOutcome = "nothingToReset"
	ResetCreditOutcomeNoCredit        ConsumeRateLimitResetCreditOutcome = "noCredit"
	ResetCreditOutcomeAlreadyRedeemed ConsumeRateLimitResetCreditOutcome = "alreadyRedeemed"
)

type ConsumeRateLimitResetCreditResponse struct {
	Outcome ConsumeRateLimitResetCreditOutcome `json:"outcome"`
}

// GetAccountTokenUsageParams selects the scope of the account usage response.
type GetAccountTokenUsageParams struct {
	// ThreadID, when present, requests estimated usage for this thread instead
	// of account-wide token activity (Rust #38270).
	ThreadID *string `json:"threadId,omitempty"`
}

// GetAccountSecuritySetupResponse mirrors Rust v2::GetAccountSecuritySetupResponse
// (#60082): the optional account-security reminder plus the account identity the
// client verifies before rendering it. An ineligible account reports no notice.
type GetAccountSecuritySetupResponse struct {
	Notice *AccountSecuritySetupNotice `json:"notice,omitempty"`
}

// AccountSecuritySetupNotice is the server-owned reminder copy and action.
type AccountSecuritySetupNotice struct {
	AccountID   string                     `json:"accountId"`
	UserID      string                     `json:"userId"`
	Title       string                     `json:"title"`
	Description string                     `json:"description"`
	Action      AccountSecuritySetupAction `json:"action"`
}

type AccountSecuritySetupAction struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type GetAccountTokenUsageResponse struct {
	Summary           AccountTokenUsageSummary       `json:"summary"`
	DailyUsageBuckets []AccountTokenUsageDailyBucket `json:"dailyUsageBuckets"`
	// ThreadUsage is populated when a thread was requested and its billing
	// route is available (Rust #38270).
	ThreadUsage *ThreadUsage `json:"threadUsage,omitempty"`
}

// AccountVoiceSettingsReadResponse is the ChatGPT account-owned voice
// preference and catalog returned by account/voiceSettings/read.
type AccountVoiceSettingsReadResponse struct {
	Selected string               `json:"selected"`
	Voices   []AccountVoiceOption `json:"voices"`
}

type AccountVoiceOption struct {
	Voice string `json:"voice"`
	Name  string `json:"name"`
}

type AccountVoiceSettingsWriteParams struct {
	Voice string `json:"voice"`
}

type AccountVoiceSettingsWriteResponse struct{}

type AccountTokenUsageSummary struct {
	LifetimeTokens        *int64 `json:"lifetimeTokens"`
	PeakDailyTokens       *int64 `json:"peakDailyTokens"`
	LongestRunningTurnSec *int64 `json:"longestRunningTurnSec"`
	CurrentStreakDays     *int64 `json:"currentStreakDays"`
	LongestStreakDays     *int64 `json:"longestStreakDays"`
}

type AccountTokenUsageDailyBucket struct {
	StartDate string `json:"startDate"`
	Tokens    int64  `json:"tokens"`
}

// ThreadUsage is the estimated billing usage for a requested thread.
type ThreadUsage struct {
	ThreadID                    string `json:"threadId"`
	EstimatedUsageCreditsMicros int64  `json:"estimatedUsageCreditsMicros"`
	EstimatedUsageUSDMicros     *int64 `json:"estimatedUsageUsdMicros"`
	// NativeUsageUSDMicros is the backend's native dollar amount, independent
	// of credit estimates (Rust #57251). Missing means unknown, not zero.
	NativeUsageUSDMicros *int64                      `json:"nativeUsageUsdMicros"`
	Groups               []ThreadUsageBreakdownGroup `json:"groups"`
}

// ThreadUsageBreakdownGroup is one model/speed/reasoning bucket in a thread
// usage estimate.
type ThreadUsageBreakdownGroup struct {
	Model                       *string `json:"model"`
	ReasoningEffort             *string `json:"reasoningEffort"`
	Speed                       *string `json:"speed"`
	EstimatedUsageCreditsMicros int64   `json:"estimatedUsageCreditsMicros"`
	NetNewInputTokens           *int64  `json:"netNewInputTokens"`
	CachedInputTokens           *int64  `json:"cachedInputTokens"`
	InputTokens                 *int64  `json:"inputTokens"`
	OutputTokens                *int64  `json:"outputTokens"`
	TotalTokens                 *int64  `json:"totalTokens"`
}

type WorkspaceMessageType string

const (
	WorkspaceMessageHeadline     WorkspaceMessageType = "headline"
	WorkspaceMessageAnnouncement WorkspaceMessageType = "announcement"
	WorkspaceMessageUnknown      WorkspaceMessageType = "unknown"
)

type WorkspaceMessage struct {
	MessageID   string               `json:"messageId"`
	MessageType WorkspaceMessageType `json:"messageType"`
	MessageBody string               `json:"messageBody"`
	CreatedAt   *int64               `json:"createdAt"`
	ArchivedAt  *int64               `json:"archivedAt"`
}

type GatewayOrganizationMessageState struct {
	ScopeID            string  `json:"scopeId"`
	DismissedMessageID *string `json:"dismissedMessageId"`
}

type DismissOrganizationMessageParams struct {
	ScopeID   string `json:"scopeId"`
	MessageID string `json:"messageId"`
}

type DismissOrganizationMessageResponse struct{}

type GetWorkspaceMessagesResponse struct {
	Gateway        *GatewayOrganizationMessageState `json:"gateway,omitempty"`
	FeatureEnabled bool                             `json:"featureEnabled"`
	Messages       []WorkspaceMessage               `json:"messages"`
}

func (r *GetWorkspaceMessagesResponse) MarshalJSON() ([]byte, error) {
	messages := append([]WorkspaceMessage(nil), r.Messages...)
	if messages == nil {
		messages = []WorkspaceMessage{}
	}
	return json.Marshal(struct {
		Gateway        *GatewayOrganizationMessageState `json:"gateway,omitempty"`
		FeatureEnabled bool                             `json:"featureEnabled"`
		Messages       []WorkspaceMessage               `json:"messages"`
	}{
		Gateway:        r.Gateway,
		FeatureEnabled: r.FeatureEnabled,
		Messages:       messages,
	})
}

type AddCreditsNudgeCreditType string

const (
	AddCreditsNudgeCredits    AddCreditsNudgeCreditType = "credits"
	AddCreditsNudgeUsageLimit AddCreditsNudgeCreditType = "usage_limit"
)

type SendAddCreditsNudgeEmailParams struct {
	CreditType AddCreditsNudgeCreditType `json:"creditType"`
}

func (p *SendAddCreditsNudgeEmailParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidAccountRequest)
	}
	switch p.CreditType {
	case AddCreditsNudgeCredits, AddCreditsNudgeUsageLimit:
		return nil
	default:
		return fmt.Errorf("%w: unsupported creditType %q", ErrInvalidAccountRequest, p.CreditType)
	}
}

type AddCreditsNudgeEmailStatus string

const (
	AddCreditsNudgeEmailSent           AddCreditsNudgeEmailStatus = "sent"
	AddCreditsNudgeEmailCooldownActive AddCreditsNudgeEmailStatus = "cooldown_active"
)

type SendAddCreditsNudgeEmailResponse struct {
	Status AddCreditsNudgeEmailStatus `json:"status"`
}

type AccountLoginCompletedNotification struct {
	LoginID *string `json:"loginId"`
	Success bool    `json:"success"`
	Error   *string `json:"error"`
	// OnboardingEntrypoint echoes the desktop login callback's onboarding
	// entrypoint (Rust DesktopOnboardingEntrypoint, "life_sciences"); null
	// unless the login callback reported one.
	OnboardingEntrypoint *string `json:"onboardingEntrypoint"`
}

// DesktopOnboardingEntrypointLifeSciences is Rust
// DesktopOnboardingEntrypoint::LifeSciences.
const DesktopOnboardingEntrypointLifeSciences = "life_sciences"

type SessionWorkspaceKind string

const (
	SessionWorkspacePersonal  SessionWorkspaceKind = "personal"
	SessionWorkspaceWorkspace SessionWorkspaceKind = "workspace"
)

type SessionWorkspace struct {
	AccountID string                `json:"accountId"`
	Name      *string               `json:"name"`
	ImageURL  *string               `json:"imageUrl"`
	Kind      *SessionWorkspaceKind `json:"kind"`
	// IsDeactivated, IsFedRAMPCompliantWorkspace, and CanAccessWithSession
	// carry the membership policy accountSession/add and accountSession/switch
	// enforce (Rust #67029).
	IsDeactivated               bool  `json:"isDeactivated"`
	IsFedRAMPCompliantWorkspace bool  `json:"isFedrampCompliantWorkspace"`
	CanAccessWithSession        *bool `json:"canAccessWithSession"`
}

type Session struct {
	SessionID                  string             `json:"sessionId"`
	Email                      *string            `json:"email"`
	UserID                     *string            `json:"userId"`
	DisplayName                *string            `json:"displayName"`
	ImageURL                   *string            `json:"imageUrl"`
	LastUsedAt                 int64              `json:"lastUsedAt"`
	IsActive                   bool               `json:"isActive"`
	SelectedWorkspaceAccountID *string            `json:"selectedWorkspaceAccountId"`
	Workspaces                 []SessionWorkspace `json:"workspaces"`
}

func (s *Session) MarshalJSON() ([]byte, error) {
	workspaces := append([]SessionWorkspace(nil), s.Workspaces...)
	if workspaces == nil {
		workspaces = []SessionWorkspace{}
	}
	return json.Marshal(struct {
		SessionID                  string             `json:"sessionId"`
		Email                      *string            `json:"email"`
		UserID                     *string            `json:"userId"`
		DisplayName                *string            `json:"displayName"`
		ImageURL                   *string            `json:"imageUrl"`
		LastUsedAt                 int64              `json:"lastUsedAt"`
		IsActive                   bool               `json:"isActive"`
		SelectedWorkspaceAccountID *string            `json:"selectedWorkspaceAccountId"`
		Workspaces                 []SessionWorkspace `json:"workspaces"`
	}{
		SessionID:                  s.SessionID,
		Email:                      s.Email,
		UserID:                     s.UserID,
		DisplayName:                s.DisplayName,
		ImageURL:                   s.ImageURL,
		LastUsedAt:                 s.LastUsedAt,
		IsActive:                   s.IsActive,
		SelectedWorkspaceAccountID: s.SelectedWorkspaceAccountID,
		Workspaces:                 workspaces,
	})
}

type SessionsResponse struct {
	// SupportsChatGPTAccountSwitching reports whether this server can keep a
	// second ChatGPT login; older servers only switch workspaces within the
	// active login (Rust #67029).
	SupportsChatGPTAccountSwitching bool      `json:"supportsChatgptAccountSwitching"`
	ActiveSessionID                 *string   `json:"activeSessionId"`
	Sessions                        []Session `json:"sessions"`
}

type AccountSessionsAddParams struct {
	SwitchToAddedAccount bool `json:"switchToAddedAccount"`
}

// AccountSessionsAddResponse is the pending browser authorization that adds an
// independently managed ChatGPT login (Rust #67029).
type AccountSessionsAddResponse struct {
	LoginID string `json:"loginId"`
	AuthURL string `json:"authUrl"`
}

type AccountSessionsListParams struct {
	RefreshWorkspaceMetadata bool `json:"refreshWorkspaceMetadata"`
}

type AccountSessionsLogoutParams struct {
	SessionID string `json:"sessionId"`
}

func (p *AccountSessionsLogoutParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidAccountRequest)
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return fmt.Errorf("%w: sessionId is required", ErrInvalidAccountRequest)
	}
	return nil
}

type AccountSessionsSwitchParams struct {
	SessionID string `json:"sessionId"`
	AccountID string `json:"accountId"`
	// AllowBrowserLogin lets Core start a browser sign-in when the selected
	// workspace needs SSO for this login (Rust #57514).
	AllowBrowserLogin bool `json:"allowBrowserLogin,omitempty"`
}

func (p *AccountSessionsSwitchParams) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: params are nil", ErrInvalidAccountRequest)
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return fmt.Errorf("%w: sessionId is required", ErrInvalidAccountRequest)
	}
	if strings.TrimSpace(p.AccountID) == "" {
		return fmt.Errorf("%w: accountId is required", ErrInvalidAccountRequest)
	}
	return nil
}

type AccountSessionsResponse = SessionsResponse
type AccountSession = Session
type AccountSessionWorkspace = SessionWorkspace
type AccountSessionWorkspaceKind = SessionWorkspaceKind

// AccountBrowserLogin is the accountSession/switch response when the requested
// workspace requires a fresh browser sign-in. Open AuthURL and wait for
// account/login/completed for LoginID.
type AccountBrowserLogin struct {
	LoginID string `json:"loginId"`
	AuthURL string `json:"authUrl"`
}

// AccountSessionsSwitchResponse mirrors Rust's untagged
// AccountSessionsSwitchResponse: either a flattened session listing or a
// browser sign-in request.
type AccountSessionsSwitchResponse struct {
	Sessions     *AccountSessionsResponse
	BrowserLogin *AccountBrowserLogin
}

func (r AccountSessionsSwitchResponse) MarshalJSON() ([]byte, error) {
	if r.BrowserLogin != nil {
		return json.Marshal(r.BrowserLogin)
	}
	if r.Sessions != nil {
		return json.Marshal(r.Sessions)
	}
	return json.Marshal(AccountSessionsResponse{})
}

func (r *AccountSessionsSwitchResponse) UnmarshalJSON(data []byte) error {
	var probe struct {
		ActiveSessionID *string   `json:"activeSessionId"`
		Sessions        []Session `json:"sessions"`
		LoginID         string    `json:"loginId"`
		AuthURL         string    `json:"authUrl"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	if probe.LoginID != "" || probe.AuthURL != "" {
		r.Sessions = nil
		r.BrowserLogin = &AccountBrowserLogin{LoginID: probe.LoginID, AuthURL: probe.AuthURL}
		return nil
	}
	r.BrowserLogin = nil
	r.Sessions = &AccountSessionsResponse{ActiveSessionID: probe.ActiveSessionID, Sessions: probe.Sessions}
	return nil
}

func (r *SessionsResponse) MarshalJSON() ([]byte, error) {
	sessions := append([]Session(nil), r.Sessions...)
	if sessions == nil {
		sessions = []Session{}
	}
	return json.Marshal(struct {
		SupportsChatGPTAccountSwitching bool      `json:"supportsChatgptAccountSwitching"`
		ActiveSessionID                 *string   `json:"activeSessionId"`
		Sessions                        []Session `json:"sessions"`
	}{
		SupportsChatGPTAccountSwitching: r.SupportsChatGPTAccountSwitching,
		ActiveSessionID:                 r.ActiveSessionID,
		Sessions:                        sessions,
	})
}

type AccountManager struct {
	mu                  sync.Mutex
	account             *Account
	authMode            *string
	requiresOpenAIAuth  bool
	pendingLogins       map[string]LoginAccountParams
	loginSeq            int
	rateLimits          RateLimitSnapshot
	rateLimitsByLimitID map[string]RateLimitSnapshot
	resetCredits        *RateLimitResetCreditsSummary
	// usageExtras carries the account-bound metadata from the same usage read
	// (Rust GetAccountRateLimitsResponse::ordinary_usage_allowed/account_id/
	// rate_limit_upsell).
	ordinaryUsageAllowed *bool
	rateLimitAccountID   *string
	rateLimitUpsell      json.RawMessage
	redeemedResetKeys    map[string]bool
	usage                GetAccountTokenUsageResponse
	workspaceMessages    GetWorkspaceMessagesResponse
	sessions             []Session
	activeSessionID      *string
	now                  func() time.Time
	authSnapshot         *AuthDotJSON
}

func NewAccountManager() *AccountManager {
	return &AccountManager{
		requiresOpenAIAuth: true,
		pendingLogins:      map[string]LoginAccountParams{},
		redeemedResetKeys:  map[string]bool{},
		workspaceMessages:  GetWorkspaceMessagesResponse{FeatureEnabled: false, Messages: []WorkspaceMessage{}},
		now:                time.Now,
	}
}

func (m *AccountManager) ensureLocked() {
	if m.pendingLogins == nil {
		m.pendingLogins = map[string]LoginAccountParams{}
	}
	if m.redeemedResetKeys == nil {
		m.redeemedResetKeys = map[string]bool{}
	}
	if m.workspaceMessages.Messages == nil {
		m.workspaceMessages.Messages = []WorkspaceMessage{}
	}
	if m.now == nil {
		m.now = time.Now
	}
	if m.account == nil && m.authMode == nil {
		m.requiresOpenAIAuth = true
	}
}

func (m *AccountManager) SetClock(clock func() time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if clock == nil {
		m.now = time.Now
		return
	}
	m.now = clock
}

func (m *AccountManager) SetAccount(account *Account, authMode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.account = cloneAccount(account)
	m.authMode = stringPtrIfNotEmpty(authMode)
	m.requiresOpenAIAuth = account == nil
	m.authSnapshot = nil
}

func (m *AccountManager) AuthSnapshot() *AuthDotJSON {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneAuthDotJSON(m.authSnapshot)
}

func (m *AccountManager) GetAccount(params *GetAccountParams) *GetAccountResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	response := &GetAccountResponse{Account: cloneAccount(m.account), RequiresOpenAIAuth: m.requiresOpenAIAuth}
	// Rust #60004: the id comes from the snapshot the account was built from,
	// so a provider switch can never pair one account with another's id.
	if userID := ChatGPTUserIDFromAuth(m.authSnapshot); userID != "" {
		response.UserID = &userID
	}
	return response
}

func (m *AccountManager) AccountUpdated() *AccountUpdatedNotification {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	var plan *PlanType
	if m.account != nil && m.account.PlanType != "" {
		value := m.account.PlanType
		plan = &value
	}
	return &AccountUpdatedNotification{AuthMode: cloneStringPtr(m.authMode), PlanType: plan}
}

func (m *AccountManager) Login(params *LoginAccountParams) (*LoginAccountResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	switch params.Type {
	case AccountAPIKey:
		m.account = &Account{Type: AccountAPIKey}
		mode := wireAuthModeFromMode("api-key")
		m.authMode = &mode
		m.requiresOpenAIAuth = false
		m.authSnapshot = nil
		return &LoginAccountResponse{Type: AccountAPIKey}, nil
	case AccountChatGPT:
		m.loginSeq++
		loginID := fmt.Sprintf("login-%d", m.loginSeq)
		m.pendingLogins[loginID] = *params
		return &LoginAccountResponse{
			Type:    AccountChatGPT,
			LoginID: loginID,
			AuthURL: "https://chatgpt.com/codex/login?state=" + loginID,
		}, nil
	case "chatgptDeviceCode":
		m.loginSeq++
		loginID := fmt.Sprintf("login-%d", m.loginSeq)
		m.pendingLogins[loginID] = *params
		return &LoginAccountResponse{
			Type:            "chatgptDeviceCode",
			LoginID:         loginID,
			VerificationURL: "https://chatgpt.com/activate",
			UserCode:        fmt.Sprintf("CODEX-%04d", m.loginSeq),
		}, nil
	case "chatgptAuthTokens":
		plan := PlanUnknown
		if params.ChatGPTPlanType != nil {
			plan = planFromString(*params.ChatGPTPlanType)
		}
		snapshot := FromChatGPTAuthTokens(params.AccessToken, params.ChatGPTAccountID, params.ChatGPTPlanType)
		account := AccountFromAuth(&snapshot)
		if plan == PlanUnknown && account != nil {
			plan = account.PlanType
		}
		if account == nil {
			account = &Account{Type: AccountChatGPT, PlanType: plan}
		}
		if account.PlanType == "" {
			account.PlanType = plan
		}
		m.account = account
		mode := "chatgptAuthTokens"
		m.authMode = &mode
		m.requiresOpenAIAuth = true
		m.authSnapshot = cloneAuthDotJSON(&snapshot)
		return &LoginAccountResponse{Type: "chatgptAuthTokens"}, nil
	case "amazonBedrockAccessKeys":
		snapshot := FromBedrockAccessKeys(params.AccessKeyID, params.SecretAccessKey, params.SessionToken, params.Region)
		m.account = &Account{Type: AccountAmazonBedrock, UsesCodexManagedCredentials: true}
		mode := wireAuthModeFromMode("bedrock-access-keys")
		m.authMode = &mode
		m.requiresOpenAIAuth = false
		m.authSnapshot = cloneAuthDotJSON(&snapshot)
		return &LoginAccountResponse{Type: AccountAmazonBedrock}, nil
	case AccountAmazonBedrock:
		snapshot := FromBedrockAPIKey(params.APIKey, params.Region)
		m.account = &Account{Type: AccountAmazonBedrock, UsesCodexManagedCredentials: true}
		mode := wireAuthModeFromMode("bedrock-api-key")
		m.authMode = &mode
		m.requiresOpenAIAuth = false
		m.authSnapshot = cloneAuthDotJSON(&snapshot)
		return &LoginAccountResponse{Type: AccountAmazonBedrock}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported login type %q", ErrInvalidAccountRequest, params.Type)
	}
}

func (m *AccountManager) ApplyAuthSnapshot(snapshot *AuthDotJSON) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	account := AccountFromAuth(snapshot)
	m.account = cloneAccount(account)
	if snapshot != nil && snapshot.Mode() != "unknown" {
		mode := wireAuthModeFromMode(snapshot.Mode())
		m.authMode = &mode
	} else {
		m.authMode = nil
	}
	m.requiresOpenAIAuth = account == nil || (snapshot != nil && snapshot.Mode() != "api-key")
	m.authSnapshot = cloneAuthDotJSON(snapshot)
}

func (m *AccountManager) CancelActiveLogins() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.pendingLogins = map[string]LoginAccountParams{}
}

func (m *AccountManager) CancelLogin(params *CancelLoginAccountParams) (*CancelLoginAccountResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	if _, ok := m.pendingLogins[params.LoginID]; !ok {
		return &CancelLoginAccountResponse{Status: CancelLoginNotFound}, nil
	}
	delete(m.pendingLogins, params.LoginID)
	return &CancelLoginAccountResponse{Status: CancelLoginCanceled}, nil
}

func (m *AccountManager) CompleteLogin(loginID string, account *Account, errMessage string) *AccountLoginCompletedNotification {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	var errPtr *string
	success := strings.TrimSpace(errMessage) == ""
	if !success {
		errPtr = &errMessage
	} else {
		m.account = cloneAccount(account)
		mode := "chatgpt"
		m.authMode = &mode
		m.requiresOpenAIAuth = false
	}
	delete(m.pendingLogins, loginID)
	return &AccountLoginCompletedNotification{
		LoginID: stringPtrIfNotEmpty(loginID),
		Success: success,
		Error:   errPtr,
	}
}

func (m *AccountManager) Logout() *LogoutAccountResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.account = nil
	m.authMode = nil
	m.requiresOpenAIAuth = true
	m.authSnapshot = nil
	return &LogoutAccountResponse{}
}

func (m *AccountManager) SetRateLimits(snapshot RateLimitSnapshot, byLimitID map[string]RateLimitSnapshot, resetCredits *RateLimitResetCreditsSummary) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.rateLimits = cloneRateLimitSnapshot(snapshot)
	m.rateLimitsByLimitID = cloneRateLimitMap(byLimitID)
	m.resetCredits = cloneRateLimitResetCredits(resetCredits)
}

func (m *AccountManager) RateLimits() *GetAccountRateLimitsResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	return &GetAccountRateLimitsResponse{
		RateLimits:            cloneRateLimitSnapshot(m.rateLimits),
		RateLimitsByLimitID:   cloneRateLimitMap(m.rateLimitsByLimitID),
		RateLimitResetCredits: cloneRateLimitResetCredits(m.resetCredits),
		OrdinaryUsageAllowed:  cloneBoolValue(m.ordinaryUsageAllowed),
		AccountID:             cloneStringPtr(m.rateLimitAccountID),
		RateLimitUpsell:       append(json.RawMessage(nil), m.rateLimitUpsell...),
	}
}

// SetRateLimitExtras records the account-bound metadata from the usage read that
// produced the cached rate limits (Rust filters ordinary_usage_allowed and
// rate_limit_upsell on the active account before exposing them).
func (m *AccountManager) SetRateLimitExtras(ordinaryUsageAllowed *bool, accountID *string, upsell json.RawMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.ordinaryUsageAllowed = cloneBoolValue(ordinaryUsageAllowed)
	m.rateLimitAccountID = cloneStringPtr(accountID)
	m.rateLimitUpsell = append(json.RawMessage(nil), upsell...)
}

func (m *AccountManager) RateLimitsUpdated() *AccountRateLimitsUpdatedNotification {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	return &AccountRateLimitsUpdatedNotification{RateLimits: cloneRateLimitSnapshot(m.rateLimits)}
}

func (m *AccountManager) ConsumeResetCredit(params *ConsumeRateLimitResetCreditParams) (*ConsumeRateLimitResetCreditResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	key := strings.TrimSpace(params.IdempotencyKey)
	if m.redeemedResetKeys[key] {
		return &ConsumeRateLimitResetCreditResponse{Outcome: ResetCreditOutcomeAlreadyRedeemed}, nil
	}
	if m.resetCredits == nil || m.resetCredits.AvailableCount <= 0 {
		return &ConsumeRateLimitResetCreditResponse{Outcome: ResetCreditOutcomeNoCredit}, nil
	}
	if m.rateLimits.Primary == nil && m.rateLimits.Secondary == nil {
		return &ConsumeRateLimitResetCreditResponse{Outcome: ResetCreditOutcomeNothingToReset}, nil
	}
	m.resetCredits.AvailableCount--
	m.redeemedResetKeys[key] = true
	resetWindow(m.rateLimits.Primary)
	resetWindow(m.rateLimits.Secondary)
	return &ConsumeRateLimitResetCreditResponse{Outcome: ResetCreditOutcomeReset}, nil
}

func (m *AccountManager) SetTokenUsage(usage GetAccountTokenUsageResponse) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.usage = cloneUsage(usage)
}

func (m *AccountManager) TokenUsage() *GetAccountTokenUsageResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	usage := cloneUsage(m.usage)
	return &usage
}

func (m *AccountManager) SetWorkspaceMessages(response GetWorkspaceMessagesResponse) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.workspaceMessages = cloneWorkspaceMessages(response)
}

func (m *AccountManager) WorkspaceMessages() *GetWorkspaceMessagesResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	response := cloneWorkspaceMessages(m.workspaceMessages)
	return &response
}

func (m *AccountManager) SetSessions(activeSessionID *string, sessions []Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	m.activeSessionID = cloneStringPtr(activeSessionID)
	m.sessions = cloneSessions(sessions)
}

func (m *AccountManager) Sessions() *SessionsResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	return m.sessionsResponseLocked()
}

func (m *AccountManager) ListSessions(params *AccountSessionsListParams) *AccountSessionsResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	return m.sessionsResponseLocked()
}

func (m *AccountManager) AddSession(params *AccountSessionsAddParams) (*AccountSessionsResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	return m.sessionsResponseLocked(), nil
}

func (m *AccountManager) LogoutSession(params *AccountSessionsLogoutParams) (*AccountSessionsResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sessionID := strings.TrimSpace(params.SessionID)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	index := m.sessionIndexLocked(sessionID)
	if index < 0 {
		return nil, fmt.Errorf("%w: account session %q not found", ErrInvalidAccountRequest, sessionID)
	}
	wasActive := m.activeSessionID != nil && *m.activeSessionID == sessionID
	m.sessions = append(m.sessions[:index], m.sessions[index+1:]...)
	if len(m.sessions) == 0 {
		m.activeSessionID = nil
		return m.sessionsResponseLocked(), nil
	}
	if wasActive || m.activeSessionID == nil || m.sessionIndexLocked(*m.activeSessionID) < 0 {
		m.activateFallbackSessionLocked()
	} else {
		m.applyActiveSessionFlagsLocked()
	}
	return m.sessionsResponseLocked(), nil
}

func (m *AccountManager) SwitchSession(params *AccountSessionsSwitchParams) (*AccountSessionsResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	sessionID := strings.TrimSpace(params.SessionID)
	accountID := strings.TrimSpace(params.AccountID)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLocked()
	index := m.sessionIndexLocked(sessionID)
	if index < 0 {
		return nil, fmt.Errorf("%w: account session %q not found", ErrInvalidAccountRequest, sessionID)
	}
	if !sessionHasWorkspaceAccount(&m.sessions[index], accountID) {
		return nil, fmt.Errorf("%w: account %q not found in session %q", ErrInvalidAccountRequest, accountID, sessionID)
	}
	m.sessions[index].SelectedWorkspaceAccountID = stringPtrIfNotEmpty(accountID)
	if m.now != nil {
		m.sessions[index].LastUsedAt = m.now().Unix()
	}
	m.setActiveSessionLocked(sessionID)
	return m.sessionsResponseLocked(), nil
}

func resetWindow(window *RateLimitWindow) {
	if window == nil {
		return
	}
	window.UsedPercent = 0
}

func cloneAccount(account *Account) *Account {
	if account == nil {
		return nil
	}
	clone := *account
	clone.Email = cloneStringPtr(account.Email)
	clone.WorkspaceName = cloneStringPtr(account.WorkspaceName)
	return &clone
}

func cloneRateLimitSnapshot(snapshot RateLimitSnapshot) RateLimitSnapshot {
	snapshot.LimitID = cloneStringPtr(snapshot.LimitID)
	snapshot.LimitName = cloneStringPtr(snapshot.LimitName)
	snapshot.NormalModelSlug = cloneStringPtr(snapshot.NormalModelSlug)
	snapshot.Primary = cloneRateLimitWindow(snapshot.Primary)
	snapshot.Secondary = cloneRateLimitWindow(snapshot.Secondary)
	snapshot.Credits = cloneCredits(snapshot.Credits)
	snapshot.IndividualLimit = cloneSpend(snapshot.IndividualLimit)
	snapshot.SpendControlReached = cloneBoolValue(snapshot.SpendControlReached)
	if snapshot.PlanType != nil {
		value := *snapshot.PlanType
		snapshot.PlanType = &value
	}
	if snapshot.RateLimitReachedType != nil {
		value := *snapshot.RateLimitReachedType
		snapshot.RateLimitReachedType = &value
	}
	return snapshot
}

func cloneRateLimitWindow(window *RateLimitWindow) *RateLimitWindow {
	if window == nil {
		return nil
	}
	clone := *window
	clone.WindowDurationMins = cloneInt64Ptr(window.WindowDurationMins)
	clone.ResetsAt = cloneInt64Ptr(window.ResetsAt)
	return &clone
}

func cloneCredits(credits *CreditsSnapshot) *CreditsSnapshot {
	if credits == nil {
		return nil
	}
	clone := *credits
	clone.Balance = cloneStringPtr(credits.Balance)
	return &clone
}

func cloneSpend(spend *SpendControlLimitSnapshot) *SpendControlLimitSnapshot {
	if spend == nil {
		return nil
	}
	clone := *spend
	return &clone
}

func cloneRateLimitMap(values map[string]RateLimitSnapshot) map[string]RateLimitSnapshot {
	if values == nil {
		return nil
	}
	cloned := make(map[string]RateLimitSnapshot, len(values))
	for key, value := range values {
		cloned[key] = cloneRateLimitSnapshot(value)
	}
	return cloned
}

func cloneRateLimitResetCredits(summary *RateLimitResetCreditsSummary) *RateLimitResetCreditsSummary {
	if summary == nil {
		return nil
	}
	clone := *summary
	return &clone
}

func cloneUsage(usage GetAccountTokenUsageResponse) GetAccountTokenUsageResponse {
	usage.Summary.LifetimeTokens = cloneInt64Ptr(usage.Summary.LifetimeTokens)
	usage.Summary.PeakDailyTokens = cloneInt64Ptr(usage.Summary.PeakDailyTokens)
	usage.Summary.LongestRunningTurnSec = cloneInt64Ptr(usage.Summary.LongestRunningTurnSec)
	usage.Summary.CurrentStreakDays = cloneInt64Ptr(usage.Summary.CurrentStreakDays)
	usage.Summary.LongestStreakDays = cloneInt64Ptr(usage.Summary.LongestStreakDays)
	if usage.DailyUsageBuckets != nil {
		buckets := make([]AccountTokenUsageDailyBucket, len(usage.DailyUsageBuckets))
		copy(buckets, usage.DailyUsageBuckets)
		usage.DailyUsageBuckets = buckets
	}
	return usage
}

func cloneWorkspaceMessages(response GetWorkspaceMessagesResponse) GetWorkspaceMessagesResponse {
	if response.Gateway != nil {
		gateway := *response.Gateway
		gateway.DismissedMessageID = cloneStringPtr(response.Gateway.DismissedMessageID)
		response.Gateway = &gateway
	}
	response.Messages = append([]WorkspaceMessage(nil), response.Messages...)
	for i := range response.Messages {
		response.Messages[i].CreatedAt = cloneInt64Ptr(response.Messages[i].CreatedAt)
		response.Messages[i].ArchivedAt = cloneInt64Ptr(response.Messages[i].ArchivedAt)
	}
	return response
}

func (m *AccountManager) sessionsResponseLocked() *SessionsResponse {
	m.applyActiveSessionFlagsLocked()
	return &SessionsResponse{
		ActiveSessionID: cloneStringPtr(m.activeSessionID),
		Sessions:        cloneSessions(m.sessions),
	}
}

func (m *AccountManager) sessionIndexLocked(sessionID string) int {
	for i := range m.sessions {
		if m.sessions[i].SessionID == sessionID {
			return i
		}
	}
	return -1
}

func (m *AccountManager) setActiveSessionLocked(sessionID string) {
	m.activeSessionID = stringPtrIfNotEmpty(sessionID)
	m.applyActiveSessionFlagsLocked()
}

func (m *AccountManager) activateFallbackSessionLocked() {
	if len(m.sessions) == 0 {
		m.activeSessionID = nil
		return
	}
	m.activeSessionID = stringPtrIfNotEmpty(m.sessions[0].SessionID)
	m.applyActiveSessionFlagsLocked()
}

func (m *AccountManager) applyActiveSessionFlagsLocked() {
	active := ""
	if m.activeSessionID != nil {
		active = strings.TrimSpace(*m.activeSessionID)
	}
	if active == "" && len(m.sessions) > 0 {
		for i := range m.sessions {
			if m.sessions[i].IsActive {
				active = strings.TrimSpace(m.sessions[i].SessionID)
				break
			}
		}
		if active != "" {
			m.activeSessionID = stringPtrIfNotEmpty(active)
		}
	}
	if active != "" && m.sessionIndexLocked(active) < 0 {
		active = ""
		m.activeSessionID = nil
	}
	for i := range m.sessions {
		m.sessions[i].IsActive = active != "" && m.sessions[i].SessionID == active
	}
}

func sessionHasWorkspaceAccount(session *Session, accountID string) bool {
	if session == nil {
		return false
	}
	for i := range session.Workspaces {
		if strings.TrimSpace(session.Workspaces[i].AccountID) == accountID {
			return true
		}
	}
	return false
}

func cloneSessions(sessions []Session) []Session {
	out := make([]Session, len(sessions))
	for i := range sessions {
		out[i] = sessions[i]
		out[i].Email = cloneStringPtr(sessions[i].Email)
		out[i].UserID = cloneStringPtr(sessions[i].UserID)
		out[i].DisplayName = cloneStringPtr(sessions[i].DisplayName)
		out[i].ImageURL = cloneStringPtr(sessions[i].ImageURL)
		out[i].SelectedWorkspaceAccountID = cloneStringPtr(sessions[i].SelectedWorkspaceAccountID)
		out[i].Workspaces = append([]SessionWorkspace(nil), sessions[i].Workspaces...)
		for j := range out[i].Workspaces {
			out[i].Workspaces[j].Name = cloneStringPtr(out[i].Workspaces[j].Name)
			out[i].Workspaces[j].ImageURL = cloneStringPtr(out[i].Workspaces[j].ImageURL)
			if out[i].Workspaces[j].Kind != nil {
				value := *out[i].Workspaces[j].Kind
				out[i].Workspaces[j].Kind = &value
			}
		}
	}
	return out
}

func cloneInt64Ptr(value *int64) *int64 {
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

func cloneBoolValue(value *bool) *bool {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func stringPtrIfNotEmpty(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func wireAuthModeFromMode(mode string) string {
	switch normalizedAuthMode(mode) {
	case "api-key":
		return "apikey"
	case "agent-identity":
		return "agentIdentity"
	case "personal-access-token":
		return "personalAccessToken"
	case "bedrock-api-key":
		return "bedrockApiKey"
	case "bedrock-access-keys":
		return "bedrockAccessKeys"
	default:
		return strings.TrimSpace(mode)
	}
}

func stringFromAny(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	if value, ok := values[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

func boolFromAny(values map[string]any, key string) bool {
	if values == nil {
		return false
	}
	switch value := values[key].(type) {
	case bool:
		return value
	case string:
		return strings.EqualFold(strings.TrimSpace(value), "true")
	default:
		return false
	}
}

func firstNonEmptyAccount(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// PlanTypeFromString mirrors Rust's `PlanType::from_raw_value`: a known plan
// name maps to its variant and anything else is `PlanUnknown`. The tooltip
// policy needs the same plan classification Rust's `get_tooltip` receives.
func PlanTypeFromString(value string) PlanType {
	return planFromString(value)
}

func planFromString(value string) PlanType {
	switch strings.TrimSpace(value) {
	case string(PlanFree):
		return PlanFree
	case string(PlanGo):
		return PlanGo
	case string(PlanPlus):
		return PlanPlus
	case string(PlanPro):
		return PlanPro
	case string(PlanProlite):
		return PlanProlite
	case string(PlanProMax):
		return PlanProMax
	case string(PlanTeam):
		return PlanTeam
	case string(PlanSelfServeBusinessProlite):
		return PlanSelfServeBusinessProlite
	case string(PlanSelfServeBusinessUsageBased):
		return PlanSelfServeBusinessUsageBased
	case string(PlanBusiness):
		return PlanBusiness
	case string(PlanEnt26):
		return PlanEnt26
	case string(PlanHcConsumption):
		return PlanHcConsumption
	case string(PlanLaw):
		return PlanLaw
	case string(PlanFinServ):
		return PlanFinServ
	case string(PlanEnterpriseCBPAutomation):
		return PlanEnterpriseCBPAutomation
	case string(PlanEnterpriseCBPUsageBased):
		return PlanEnterpriseCBPUsageBased
	case string(PlanEnterprise):
		return PlanEnterprise
	case string(PlanEdu):
		return PlanEdu
	case string(PlanEduPlus):
		return PlanEduPlus
	case string(PlanEduPro):
		return PlanEduPro
	case string(PlanSci):
		return PlanSci
	case string(PlanSciPlus):
		return PlanSciPlus
	default:
		return PlanUnknown
	}
}

// IsFedrampAccount mirrors Rust CodexAuth::is_fedramp_account for the account
// types that expose token data: the FedRAMP claim from the token map or the
// JWT claims. Header auth never carries one.
func IsFedrampAccount(snapshot *AuthDotJSON) bool {
	if snapshot == nil {
		return false
	}
	if boolFromAny(snapshot.Tokens, "is_fedramp_account") || boolFromAny(snapshot.Tokens, "chatgpt_account_is_fedramp") {
		return true
	}
	for _, key := range []string{"id_token", "access_token"} {
		if claims := ChatGPTClaimsFromJWT(stringFromAny(snapshot.Tokens, key)); claims.FedRAMP {
			return true
		}
	}
	return false
}
