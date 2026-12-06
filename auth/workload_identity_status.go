package auth

import "strings"

// WorkloadIdentityAccount is the account metadata behind an active workload
// identity session (Rust #65317 WorkloadIdentityAccount). Product decides which
// identifiers apply: the ChatGPT principal and workspace, or the API service
// account and project.
type WorkloadIdentityAccount struct {
	Product WorkloadIdentityProduct
	// UserID is the ChatGPT principal ID or the API service account ID.
	UserID string
	// WorkspaceID is the ChatGPT workspace ID; empty for the API product.
	WorkspaceID string
	// Email is the ChatGPT account email when the cached token carries one.
	Email string
	// HasEmail reports whether the cached token carried an email.
	HasEmail bool
	// ProjectID is the API project ID; empty for the ChatGPT product.
	ProjectID string
}

// WorkloadIdentityAccountFromAuth reads the cached account details of the
// selected workload identity without refreshing credentials. It reports false
// when the identifiers a status line needs are missing, so callers keep the
// generic line (Rust #65317 AuthManager::workload_identity_account).
func WorkloadIdentityAccountFromAuth(snapshot *AuthDotJSON) (WorkloadIdentityAccount, bool) {
	if snapshot == nil {
		return WorkloadIdentityAccount{}, false
	}
	if metadata := snapshot.WorkloadIdentity; metadata != nil {
		serviceAccountID := strings.TrimSpace(metadata.UserID)
		projectID := strings.TrimSpace(metadata.APIProjectID)
		if serviceAccountID == "" || projectID == "" {
			return WorkloadIdentityAccount{}, false
		}
		return WorkloadIdentityAccount{
			Product:   WorkloadIdentityProductAPI,
			UserID:    serviceAccountID,
			ProjectID: projectID,
		}, true
	}
	principalID := ChatGPTUserIDFromAuth(snapshot)
	accessToken := ChatGPTAccessTokenFromAuth(snapshot)
	claims := ChatGPTClaimsFromJWT(accessToken)
	workspaceID := firstNonEmptyAccount(
		stringFromAny(snapshot.Tokens, "account_id"),
		stringFromAny(snapshot.Tokens, "chatgpt_account_id"),
		claims.AccountID,
	)
	if principalID == "" || workspaceID == "" {
		return WorkloadIdentityAccount{}, false
	}
	email := firstNonEmptyAccount(stringFromAny(snapshot.Tokens, "email"), claims.Email)
	return WorkloadIdentityAccount{
		Product:     WorkloadIdentityProductChatGPT,
		UserID:      principalID,
		WorkspaceID: workspaceID,
		Email:       email,
		HasEmail:    email != "",
	}, true
}

// WorkloadIdentityStatus renders the `codex login status` block for a workload
// identity session, matching Rust workload_identity_status line for line.
func WorkloadIdentityStatus(account *WorkloadIdentityAccount) string {
	lines := []string{"Logged in using workload identity"}
	switch {
	case account == nil:
	case account.Product == WorkloadIdentityProductAPI:
		lines = append(lines,
			"API service account ID: "+account.UserID,
			"API project ID: "+account.ProjectID,
		)
	default:
		lines = append(lines,
			"ChatGPT principal ID: "+account.UserID,
			"Workspace ID: "+account.WorkspaceID,
		)
		if account.HasEmail {
			lines = append(lines, "Account email: "+account.Email)
		}
	}
	return strings.Join(lines, "\n")
}
