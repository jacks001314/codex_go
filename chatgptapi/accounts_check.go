package chatgptapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// Rust parity: codex-rs/backend-client/src/types.rs AccountsCheckResponse /
// AccountEntry. The routing fields drive the app-server's workspace routing
// (workspace_backend_origin + account_routing_override).

// AccountsCheckEntry is one ChatGPT account as reported by the accounts/check
// endpoint.
type AccountsCheckEntry struct {
	ID string `json:"id"`
	// EnableAccountSwitching and SelfServeBusinessAccountSwitchingEnabled are
	// the admin settings accountSession/add and accountSession/switch enforce
	// in addition to the plan category (Rust #67029).
	EnableAccountSwitching                   *bool   `json:"enable_account_switching,omitempty"`
	SelfServeBusinessAccountSwitchingEnabled *bool   `json:"self_serve_business_account_switching_enabled,omitempty"`
	CanAccessWithSession                     *bool   `json:"can_access_with_session,omitempty"`
	SSOConnectionName                        *string `json:"sso_connection_name,omitempty"`
	IsDeactivated                            bool    `json:"is_deactivated,omitempty"`
	IsFedrampCompliant                       bool    `json:"is_fedramp_compliant_workspace,omitempty"`
	PlanType                                 *string `json:"plan_type,omitempty"`
	WorkspaceBackendOrigin                   *string `json:"workspace_backend_origin,omitempty"`
	AccountRoutingOverride                   *string `json:"account_routing_override,omitempty"`
	Name                                     *string `json:"name,omitempty"`
	ProfilePictureURL                        *string `json:"profile_picture_url,omitempty"`
	Structure                                string  `json:"structure,omitempty"`
}

// AccountsCheckResponse mirrors the accounts/check payload.
type AccountsCheckResponse struct {
	// InventoryComplete reports whether the payload listed every membership,
	// which cross-account policy requires before granting access add or
	// switching (Rust #67029).
	InventoryComplete bool
	Accounts          []AccountsCheckEntry
	AccountOrdering   []string
	DefaultAccountID  *string
}

// IsGovernmentWorkspace reports a government workspace when either the FedRAMP
// flag or the backend origin identifies one.
func (e AccountsCheckEntry) IsGovernmentWorkspace() bool {
	return e.IsFedrampCompliant ||
		(e.WorkspaceBackendOrigin != nil && *e.WorkspaceBackendOrigin == "https://gov.chatgpt.com")
}

// UnmarshalJSON mirrors Rust's RawAccountsCheckResponse: `accounts` is either a
// list of entries or a map keyed by account id (ordered by account_ordering).
func (r *AccountsCheckResponse) UnmarshalJSON(data []byte) error {
	var raw struct {
		Accounts         json.RawMessage `json:"accounts"`
		AccountOrdering  []string        `json:"account_ordering"`
		DefaultAccountID *string         `json:"default_account_id"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.AccountOrdering = raw.AccountOrdering
	r.DefaultAccountID = raw.DefaultAccountID
	r.Accounts = nil
	if len(raw.Accounts) == 0 {
		return nil
	}
	var list []AccountsCheckEntry
	if err := json.Unmarshal(raw.Accounts, &list); err == nil {
		r.InventoryComplete = true
		r.Accounts = list
		return nil
	}
	var mapped map[string]struct {
		CanAccessWithSession *bool   `json:"can_access_with_session"`
		SSOConnectionName    *string `json:"sso_connection_name"`
		Account              struct {
			EnableAccountSwitching                   *bool   `json:"enable_account_switching"`
			SelfServeBusinessAccountSwitchingEnabled *bool   `json:"self_serve_business_account_switching_enabled"`
			AccountID                                *string `json:"account_id"`
			PlanType                                 *string `json:"plan_type"`
			Name                                     *string `json:"name"`
			ProfilePictureURL                        *string `json:"profile_picture_url"`
			Structure                                string  `json:"structure"`
			IsDeactivated                            bool    `json:"is_deactivated"`
			IsFedrampCompliant                       bool    `json:"is_fedramp_compliant_workspace"`
			WorkspaceBackendOrigin                   *string `json:"workspace_backend_origin"`
			AccountRoutingOverride                   *string `json:"account_routing_override"`
		} `json:"account"`
	}
	if err := json.Unmarshal(raw.Accounts, &mapped); err != nil {
		return err
	}
	r.InventoryComplete = legacyInventoryComplete(raw.Accounts, mapped, raw.AccountOrdering)
	entries := make([]AccountsCheckEntry, 0, len(mapped))
	for _, accountID := range raw.AccountOrdering {
		entry, ok := mapped[accountID]
		if !ok || entry.Account.AccountID == nil || *entry.Account.AccountID == "" {
			continue
		}
		entries = append(entries, AccountsCheckEntry{
			ID:                                       *entry.Account.AccountID,
			EnableAccountSwitching:                   entry.Account.EnableAccountSwitching,
			SelfServeBusinessAccountSwitchingEnabled: entry.Account.SelfServeBusinessAccountSwitchingEnabled,
			CanAccessWithSession:                     entry.CanAccessWithSession,
			SSOConnectionName:                        entry.SSOConnectionName,
			IsDeactivated:                            entry.Account.IsDeactivated,
			IsFedrampCompliant:                       entry.Account.IsFedrampCompliant,
			PlanType:                                 entry.Account.PlanType,
			WorkspaceBackendOrigin:                   entry.Account.WorkspaceBackendOrigin,
			AccountRoutingOverride:                   entry.Account.AccountRoutingOverride,
			Name:                                     entry.Account.Name,
			ProfilePictureURL:                        entry.Account.ProfilePictureURL,
			Structure:                                entry.Account.Structure,
		})
	}
	r.Accounts = entries
	return nil
}

// legacyInventoryComplete mirrors Rust #67029's completeness check for the
// legacy map payload: the ordering must be unique, name only real members, and
// every entry must be keyed by its own id (or the default alias).
func legacyInventoryComplete(
	raw json.RawMessage,
	mapped map[string]struct {
		CanAccessWithSession *bool   `json:"can_access_with_session"`
		SSOConnectionName    *string `json:"sso_connection_name"`
		Account              struct {
			EnableAccountSwitching                   *bool   `json:"enable_account_switching"`
			SelfServeBusinessAccountSwitchingEnabled *bool   `json:"self_serve_business_account_switching_enabled"`
			AccountID                                *string `json:"account_id"`
			PlanType                                 *string `json:"plan_type"`
			Name                                     *string `json:"name"`
			ProfilePictureURL                        *string `json:"profile_picture_url"`
			Structure                                string  `json:"structure"`
			IsDeactivated                            bool    `json:"is_deactivated"`
			IsFedrampCompliant                       bool    `json:"is_fedramp_compliant_workspace"`
			WorkspaceBackendOrigin                   *string `json:"workspace_backend_origin"`
			AccountRoutingOverride                   *string `json:"account_routing_override"`
		} `json:"account"`
	},
	ordering []string,
) bool {
	ordered := make(map[string]struct{}, len(ordering))
	for _, id := range ordering {
		ordered[id] = struct{}{}
	}
	if len(ordered) != len(ordering) {
		return false
	}
	for key, entry := range mapped {
		id := ""
		if entry.Account.AccountID != nil {
			id = *entry.Account.AccountID
		}
		if id == "" || (key != "default" && key != id) || id == "default" {
			return false
		}
		if _, ok := mapped[id]; !ok {
			return false
		}
		if _, ok := ordered[id]; !ok {
			return false
		}
	}
	for _, id := range ordering {
		if id == "default" {
			return false
		}
		if _, ok := mapped[id]; !ok {
			return false
		}
	}
	return true
}

// GetAccountsCheck fetches the account routing metadata for the current
// credential (Rust BackendClient::get_accounts_check).
func (c *CloudClient) GetAccountsCheck(ctx context.Context) (*AccountsCheckResponse, error) {
	if c == nil {
		return nil, errors.New("cloud client is nil")
	}
	var payload AccountsCheckResponse
	if err := c.doJSON(ctx, http.MethodGet, c.apiPath("accounts", "check"), nil, nil, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}
