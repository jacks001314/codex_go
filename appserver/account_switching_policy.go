package appserver

import (
	"errors"
	"strings"

	"codex_go/auth"
	"codex_go/chatgptapi"
)

// Rust parity: codex-rs/app-server/src/request_processors/account_processor/
// account_switching_policy.rs (#67029).
//
// Cross-login eligibility follows the Codex web switcher: a restricted
// membership blocks adding or switching users even when a personal workspace is
// selected.

func checkAccountSwitchPolicy(memberships *chatgptapi.AccountsCheckResponse, selectedWorkspace *string) (chatgptapi.AccountsCheckEntry, error) {
	if memberships == nil || !memberships.InventoryComplete {
		return chatgptapi.AccountsCheckEntry{}, errors.New("Your workspace does not allow adding or switching accounts")
	}
	for index := range memberships.Accounts {
		if !allowsAccountSwitching(memberships.Accounts[index]) {
			return chatgptapi.AccountsCheckEntry{}, errors.New("Your workspace does not allow adding or switching accounts")
		}
	}
	return selectedCommercialWorkspace(memberships, selectedWorkspace)
}

func selectedCommercialWorkspace(memberships *chatgptapi.AccountsCheckResponse, selectedWorkspace *string) (chatgptapi.AccountsCheckEntry, error) {
	unavailable := errors.New("The selected workspace is unavailable")
	if memberships == nil || selectedWorkspace == nil {
		return chatgptapi.AccountsCheckEntry{}, unavailable
	}
	target := strings.TrimSpace(*selectedWorkspace)
	matches := make([]chatgptapi.AccountsCheckEntry, 0, 1)
	for _, account := range memberships.Accounts {
		if account.ID != "" && account.ID == target {
			matches = append(matches, account)
		}
	}
	if len(matches) != 1 || matches[0].IsDeactivated {
		return chatgptapi.AccountsCheckEntry{}, unavailable
	}
	if matches[0].IsGovernmentWorkspace() {
		return chatgptapi.AccountsCheckEntry{}, errors.New("Sign in to switch government workspaces")
	}
	return matches[0], nil
}

// allowsAccountSwitching applies the reported admin setting per plan category.
// A missing plan is never eligible because workspace metadata could not be
// confirmed (Rust allows_account_switching).
func allowsAccountSwitching(account chatgptapi.AccountsCheckEntry) bool {
	if account.PlanType == nil {
		return false
	}
	raw := strings.TrimSpace(*account.PlanType)
	plan := auth.PlanTypeFromString(raw)
	if plan != auth.PlanUnknown && plan != "" {
		if plan.IsTeamLike() {
			if account.SelfServeBusinessAccountSwitchingEnabled == nil {
				return true
			}
			return *account.SelfServeBusinessAccountSwitchingEnabled
		}
		return !plan.IsWorkspaceAccount() ||
			plan.IsEducationLike() ||
			plan == auth.PlanSci ||
			plan == auth.PlanSciPlus ||
			isTrueOrFalse(account.EnableAccountSwitching)
	}
	return raw != "" &&
		(isAccountSwitchingSKU(raw) || isTrueOrFalse(account.EnableAccountSwitching))
}

func isAccountSwitchingSKU(sku string) bool {
	switch sku {
	case "free_workspace", "rosalind_academic", "rosalind_academic_prolite", "quorum", "deprecated_edu", "k12":
		return true
	default:
		return false
	}
}

func isTrueOrFalse(value *bool) bool {
	return value != nil && *value
}

// savedWorkspaces renders membership entries for persistence next to a login.
func savedWorkspaces(accounts *chatgptapi.AccountsCheckResponse) []auth.SavedWorkspace {
	if accounts == nil {
		return []auth.SavedWorkspace{}
	}
	order := make(map[string]int, len(accounts.AccountOrdering))
	for index, accountID := range accounts.AccountOrdering {
		order[accountID] = index
	}
	entries := append([]chatgptapi.AccountsCheckEntry(nil), accounts.Accounts...)
	sortAccountsCheckEntries(entries, order)
	workspaces := make([]auth.SavedWorkspace, 0, len(entries))
	for _, account := range entries {
		workspace := auth.SavedWorkspace{
			AccountID:                   account.ID,
			Name:                        account.Name,
			ImageURL:                    account.ProfilePictureURL,
			IsDeactivated:               account.IsDeactivated,
			IsFedRAMPCompliantWorkspace: account.IsGovernmentWorkspace(),
			CanAccessWithSession:        account.CanAccessWithSession,
		}
		if account.Structure != "" {
			kind := account.Structure
			workspace.Kind = &kind
		}
		workspaces = append(workspaces, workspace)
	}
	return workspaces
}

// sortAccountsCheckEntries orders memberships by account_ordering, keeping
// unknown ids last like Rust's saved_workspaces.
func sortAccountsCheckEntries(entries []chatgptapi.AccountsCheckEntry, order map[string]int) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			left, leftOK := order[entries[j-1].ID]
			right, rightOK := order[entries[j].ID]
			if !leftOK {
				left = len(order) + 1
			}
			if !rightOK {
				right = len(order) + 1
			}
			if left <= right {
				break
			}
			entries[j-1], entries[j] = entries[j], entries[j-1]
		}
	}
}
