package auth

import (
	"context"
	"errors"
	"sync/atomic"
)

// Rust parity: codex-rs/login/src/auth/manager/saved_accounts.rs (#67029).
//
// AddAccountLogin binds a browser add-account callback to its initiating login
// and credential store, so the second login can only be committed while the
// active login is still the one that authorized it.

// SavedAccountWorkspaceLoader retrieves the incoming account's memberships and
// enforces its workspace policy before the credential is committed.
type SavedAccountWorkspaceLoader interface {
	LoadSavedAccountWorkspaces(ctx context.Context, accessToken string, workspaceID string) ([]SavedWorkspace, error)
}

// AddAccountLogin is the one-shot binding for a second-login browser callback.
type AddAccountLogin struct {
	store    *Store
	sourceID string
	source   AuthDotJSON
	loader   SavedAccountWorkspaceLoader
	accepts  atomic.Bool
}

// NewAddAccountLogin captures the login that authorizes the new account.
func NewAddAccountLogin(store *Store, source AuthDotJSON, loader SavedAccountWorkspaceLoader) (*AddAccountLogin, error) {
	if store == nil {
		return nil, ErrSavedLoginMissing
	}
	if source.Mode() != "chatgpt" {
		return nil, ErrSavedAccountsNeedManagedLogin
	}
	id, ok := CredentialID(&source)
	if !ok {
		return nil, ErrSavedLoginMissing
	}
	login := &AddAccountLogin{store: store, sourceID: id, source: source, loader: loader}
	login.accepts.Store(true)
	return login, nil
}

// SourceAuth is the credential that authorized the pending login.
func (l *AddAccountLogin) SourceAuth() AuthDotJSON {
	if l == nil {
		return AuthDotJSON{}
	}
	return l.source
}

// CanAdd rejects a third login before any browser authorization starts.
func (l *AddAccountLogin) CanAdd() error {
	if l == nil || l.store == nil {
		return ErrSavedLoginMissing
	}
	document, err := l.store.LoadDocument()
	if err != nil {
		return err
	}
	if document == nil {
		return ErrSavedLoginMissing
	}
	return document.CanAdd()
}

// Cancel releases the pending callback so a racing shutdown cannot commit.
func (l *AddAccountLogin) Cancel() {
	if l != nil {
		l.accepts.Store(false)
	}
}

func (l *AddAccountLogin) checkSource(document *AuthDocument) error {
	if document == nil {
		return ErrSavedLoginMissing
	}
	if err := document.CheckSource(l.sourceID); err != nil {
		return err
	}
	current := document.Active.Auth.Tokens
	if current == nil {
		return ErrSavedLoginMissing
	}
	if !sameAccountGrant(l.source.Tokens, current) ||
		(tokenLoginOwnerID(current) == "" && tokenRefreshToken(current) != tokenRefreshToken(l.source.Tokens)) {
		return errors.New("The login that requested this account changed")
	}
	return nil
}

// Save commits the new login next to the active credential.
func (l *AddAccountLogin) Save(auth AuthDotJSON, workspaces []SavedWorkspace) error {
	if l == nil || l.store == nil {
		return ErrSavedLoginMissing
	}
	return l.store.EditSessions(func(document *AuthDocument) error {
		if err := l.checkSource(document); err != nil {
			return err
		}
		// Shutdown and persistence compete for the same one-shot callback.
		if !l.accepts.Swap(false) {
			return errors.New("Account sign-in was cancelled")
		}
		return document.Add(auth, workspaces)
	})
}

// SaveBrowserTokens persists a completed add-account browser login. The new
// credential's own memberships are checked before it is stored.
func (l *AddAccountLogin) SaveBrowserTokens(ctx context.Context, tokens *ExchangedTokens) error {
	if tokens == nil {
		return errors.New("tokens are required")
	}
	idClaims := ChatGPTClaimsFromJWT(tokens.IDToken)
	accessClaims := ChatGPTClaimsFromJWT(tokens.AccessToken)
	workspace := ""
	if idClaims != nil {
		workspace = idClaims.AccountID
	}
	if workspace == "" {
		return errors.New("Missing workspace in the new login")
	}
	if idClaims.FedRAMP || idClaims.UserID == "" || idClaims.UserID != accessClaims.UserID ||
		accessClaims.AccountID != workspace {
		return errors.New("This login cannot be added to the saved accounts")
	}
	workspaces := []SavedWorkspace{}
	if l.loader != nil {
		loaded, err := l.loader.LoadSavedAccountWorkspaces(ctx, tokens.AccessToken, workspace)
		if err != nil {
			return err
		}
		workspaces = loaded
	}
	return l.Save(authDotJSONFromExchangedTokens(tokens), workspaces)
}
