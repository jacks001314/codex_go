package appserver

import (
	"context"
	"errors"
	"strings"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/features"
)

// Rust parity: codex-rs/app-server/src/request_processors/account_processor/
// workspace_switching.rs add_account_session / SavedAccountWorkspaceLoader
// (#67029).

func (r *RuntimeRouter) handleAccountSessionAdd(request *Request) (*auth.AccountSessionsAddResponse, error) {
	var params auth.AccountSessionsAddParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.addAccountSession(&params, r.authStorageOriginatorForRequest(request))
}

// addAccountSession starts a browser authorization that saves an independently
// managed ChatGPT login next to the active one.
func (r *RuntimeRouter) addAccountSession(params *auth.AccountSessionsAddParams, originator string) (*auth.AccountSessionsAddResponse, error) {
	if params != nil && params.SwitchToAddedAccount {
		return nil, jsonRPCInvalidRequest("Use accountSession/switch after adding an account")
	}
	if r.activeLoginInProgress() {
		return nil, jsonRPCInvalidRequest("Finish or cancel the current sign-in before adding an account")
	}
	source := r.cachedAccountAuthSnapshot(true)
	if source == nil || r.externalChatGPTAuthActive() {
		return nil, jsonRPCInvalidRequest("Authentication is unavailable")
	}
	store := auth.NewStoreWithOptions(r.codexHomeForRollout(), r.authStoreOptionsForOriginator(originator))
	if !store.SavedAccountsEnabled() {
		return nil, jsonRPCInvalidRequest(auth.ErrSavedAccountsDisabled.Error())
	}
	login, err := auth.NewAddAccountLogin(store, *source, &savedAccountWorkspaceLoader{router: r})
	if err != nil {
		return nil, jsonRPCInvalidRequest(err.Error())
	}
	if err := login.CanAdd(); err != nil {
		return nil, jsonRPCInvalidRequest(err.Error())
	}
	if err := r.authorizeCrossAccountSource(source); err != nil {
		return nil, err
	}
	loginParams := auth.LoginAccountParams{Type: auth.AccountChatGPT}
	response, err := r.requireAccount().Login(&loginParams)
	if err != nil {
		login.Cancel()
		return nil, err
	}
	options := r.accountOAuthOptionsForOriginator(originator)
	options.AddAccountLogin = login
	if err := r.startAccountLoginRuntimeWithOptions(&loginParams, response, options, nil); err != nil {
		login.Cancel()
		_, _ = r.requireAccount().CancelLogin(&auth.CancelLoginAccountParams{LoginID: response.LoginID})
		return nil, err
	}
	return &auth.AccountSessionsAddResponse{LoginID: response.LoginID, AuthURL: response.AuthURL}, nil
}

// authorizeCrossAccountSource enforces the source login's workspace policy
// before a second login may be authorized.
func (r *RuntimeRouter) authorizeCrossAccountSource(source *auth.AuthDotJSON) error {
	if source == nil {
		return jsonRPCInvalidRequest("Authentication is unavailable")
	}
	if auth.IsFedrampAccount(source) {
		return jsonRPCInvalidRequest("Account switching is unavailable in government workspaces")
	}
	accountID := strings.TrimSpace(auth.AccountIDFromAuthForRestrictions(source))
	var selected *string
	if accountID != "" {
		selected = &accountID
	}
	memberships, err := r.workspaceMemberships(source)
	if err != nil {
		return err
	}
	if _, err := checkAccountSwitchPolicy(memberships, selected); err != nil {
		return jsonRPCInvalidRequest(err.Error())
	}
	return nil
}

// savedAccountWorkspaceLoader checks the incoming account's memberships with
// its own access token before the credential is committed.
type savedAccountWorkspaceLoader struct {
	router *RuntimeRouter
}

func (l *savedAccountWorkspaceLoader) LoadSavedAccountWorkspaces(ctx context.Context, accessToken string, workspaceID string) ([]auth.SavedWorkspace, error) {
	if l == nil || l.router == nil {
		return nil, errors.New("The source account changed")
	}
	r := l.router
	source := r.cachedAccountAuthSnapshot(false)
	if source == nil {
		return nil, errors.New("The source account changed")
	}
	sourceMemberships, err := r.workspaceMemberships(source)
	if err != nil {
		return nil, err
	}
	sourceAccountID := strings.TrimSpace(auth.AccountIDFromAuthForRestrictions(source))
	var selected *string
	if sourceAccountID != "" {
		selected = &sourceAccountID
	}
	if _, err := checkAccountSwitchPolicy(sourceMemberships, selected); err != nil {
		return nil, err
	}
	incoming := auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"access_token": strings.TrimSpace(accessToken),
			"account_id":   strings.TrimSpace(workspaceID),
		},
	}
	client, err := r.accountBackendClient(&incoming)
	if err != nil {
		return nil, errors.New("Could not authenticate the new account")
	}
	requestCtx, cancel := context.WithTimeout(ctx, workspaceMembershipTimeout)
	defer cancel()
	memberships, err := client.GetAccountsCheck(requestCtx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(requestCtx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("Checking the new account’s workspace permissions timed out")
		}
		return nil, errors.New("Could not check the new account’s workspace permissions")
	}
	workspace := strings.TrimSpace(workspaceID)
	if _, err := checkAccountSwitchPolicy(memberships, &workspace); err != nil {
		return nil, err
	}
	return savedWorkspaces(memberships), nil
}

// featureEnabled reports the effective runtime value of one feature after
// feature-enablement overrides are applied.
func (r *RuntimeRouter) featureEnabled(key string) bool {
	if r == nil || r.services.Config == nil {
		return false
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return false
	}
	return features.Enabled(config.NewConfigFromRead(read).FeatureSettings(), key)
}
