package appserver

import (
	"testing"

	"codex_go/auth"
)

// Rust parity: codex-rs/app-server/tests/suite/v2/account_workspace_switching.rs
// accountSession/add (#67029).

func savedAccountMemberships() string {
	return `{
		"accounts": {
			"workspace-a": {"account": {"account_id": "workspace-a", "name": "Alpha", "structure": "personal", "plan_type": "plus"}},
			"workspace-b": {"account": {"account_id": "workspace-b", "name": "Bravo", "structure": "workspace", "plan_type": "plus"}}
		},
		"account_ordering": ["workspace-a", "workspace-b"]
	}`
}

func savedAccountCredential(user string, workspace string, loginOwner string) auth.AuthDotJSON {
	return auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"id_token": fakeJWTAppserver(map[string]any{
				"chatgpt_account_id": workspace,
				"chatgpt_user_id":    user,
			}),
			"access_token":   "access-" + workspace,
			"refresh_token":  "refresh-" + loginOwner,
			"account_id":     workspace,
			"login_owner_id": loginOwner,
		},
	}
}

func TestAccountSessionAddRejectsSwitchToAddedAccountLikeRust(t *testing.T) {
	backend := &workspaceSwitchBackend{memberships: savedAccountMemberships()}
	router, _, _ := workspaceSwitchFixture(t, backend, "workspace-a")
	initializeExperimentalConnection(t, router, "conn-add")
	request := requestWithParams(t, IntID(2), MethodAccountSessionAdd, auth.AccountSessionsAddParams{SwitchToAddedAccount: true})
	request.ConnectionID = "conn-add"
	response := router.Handle(request)
	if response.Error == nil || response.Error.Message != "Use accountSession/switch after adding an account" {
		t.Fatalf("accountSession/add = %+v", response.Error)
	}
}

func TestAccountSessionAddRequiresSavedAccountsLikeRust(t *testing.T) {
	auth.ClearSavedAccountsPolicy()
	t.Cleanup(auth.ClearSavedAccountsPolicy)
	backend := &workspaceSwitchBackend{memberships: savedAccountMemberships()}
	router, _, _ := workspaceSwitchFixture(t, backend, "workspace-a")
	initializeExperimentalConnection(t, router, "conn-add")
	request := requestWithParams(t, IntID(2), MethodAccountSessionAdd, auth.AccountSessionsAddParams{})
	request.ConnectionID = "conn-add"
	response := router.Handle(request)
	if response.Error == nil || response.Error.Message != auth.ErrSavedAccountsDisabled.Error() {
		t.Fatalf("accountSession/add = %+v", response.Error)
	}
}

func TestAccountSessionAddRejectsThirdLoginLikeRust(t *testing.T) {
	auth.SetSavedAccountsPolicy(true)
	t.Cleanup(auth.ClearSavedAccountsPolicy)
	backend := &workspaceSwitchBackend{memberships: savedAccountMemberships()}
	router, _, home := workspaceSwitchFixture(t, backend, "workspace-a")
	store := auth.NewStore(home)
	second := savedAccountCredential("user-2", "workspace-b", "login-2")
	if err := store.EditSessions(func(document *auth.AuthDocument) error {
		return document.Add(second, nil)
	}); err != nil {
		t.Fatalf("add saved login: %v", err)
	}
	initializeExperimentalConnection(t, router, "conn-add")
	request := requestWithParams(t, IntID(2), MethodAccountSessionAdd, auth.AccountSessionsAddParams{})
	request.ConnectionID = "conn-add"
	response := router.Handle(request)
	if response.Error == nil || response.Error.Message != auth.ErrSavedAccountsFull.Error() {
		t.Fatalf("accountSession/add = %+v", response.Error)
	}
}

func TestAccountSessionAddStartsBrowserLoginLikeRust(t *testing.T) {
	auth.SetSavedAccountsPolicy(true)
	t.Cleanup(auth.ClearSavedAccountsPolicy)
	backend := &workspaceSwitchBackend{memberships: savedAccountMemberships()}
	router, _, home := workspaceSwitchFixture(t, backend, "workspace-a")
	initializeExperimentalConnection(t, router, "conn-add")
	request := requestWithParams(t, IntID(2), MethodAccountSessionAdd, auth.AccountSessionsAddParams{})
	request.ConnectionID = "conn-add"
	response := router.Handle(request)
	if response.Error != nil {
		t.Fatalf("accountSession/add = %+v", response.Error)
	}
	result, ok := response.Result.(*auth.AccountSessionsAddResponse)
	if !ok || result.LoginID == "" || result.AuthURL == "" {
		t.Fatalf("accountSession/add result = %#v", response.Result)
	}
	cancel := requestWithParams(t, IntID(3), MethodCancelLoginAccount, auth.CancelLoginAccountParams{LoginID: result.LoginID})
	cancel.ConnectionID = "conn-add"
	if cancelResponse := router.Handle(cancel); cancelResponse.Error != nil {
		t.Fatalf("account/login/cancel = %+v", cancelResponse.Error)
	}
	// The pending login never replaced the active credential.
	store := auth.NewStore(home)
	document, err := store.LoadDocument()
	if err != nil {
		t.Fatalf("LoadDocument() = %v", err)
	}
	if id, _ := document.Active.ID(); id != "login-1" {
		t.Fatalf("active login = %q, want login-1", id)
	}
	if len(document.OtherSessions) != 0 {
		t.Fatalf("cancelled login was persisted: %#v", document.OtherSessions)
	}
}

func TestAccountSessionListReportsSavedLoginsLikeRust(t *testing.T) {
	auth.SetSavedAccountsPolicy(true)
	t.Cleanup(auth.ClearSavedAccountsPolicy)
	backend := &workspaceSwitchBackend{memberships: savedAccountMemberships()}
	router, _, home := workspaceSwitchFixture(t, backend, "workspace-a")
	store := auth.NewStore(home)
	second := savedAccountCredential("user-2", "workspace-b", "login-2")
	if err := store.EditSessions(func(document *auth.AuthDocument) error {
		return document.Add(second, []auth.SavedWorkspace{{AccountID: "workspace-b"}})
	}); err != nil {
		t.Fatalf("add saved login: %v", err)
	}
	initializeExperimentalConnection(t, router, "conn-list")
	request := requestWithParams(t, IntID(2), MethodAccountSessionList, auth.AccountSessionsListParams{})
	request.ConnectionID = "conn-list"
	response := router.Handle(request)
	if response.Error != nil {
		t.Fatalf("accountSession/list = %+v", response.Error)
	}
	result := response.Result.(*auth.AccountSessionsResponse)
	if !result.SupportsChatGPTAccountSwitching {
		t.Fatal("accountSession/list did not report saved-account support")
	}
	if result.ActiveSessionID == nil || *result.ActiveSessionID != "login-1" || len(result.Sessions) != 2 {
		t.Fatalf("list result = %+v", result)
	}
	if !result.Sessions[0].IsActive || result.Sessions[1].IsActive {
		t.Fatalf("session activity flags = %+v", result.Sessions)
	}
	if result.Sessions[1].SessionID != "login-2" || len(result.Sessions[1].Workspaces) != 1 {
		t.Fatalf("saved session = %+v", result.Sessions[1])
	}
}
