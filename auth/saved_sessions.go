package auth

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Rust parity: codex-rs/login/src/auth/storage/saved_sessions.rs (#67029).
//
// auth.json stores the active credential with an optional `session` metadata
// block plus, when a second managed ChatGPT login was authorized, an
// `other_sessions` array of complete credentials. Session identifiers come from
// the managed grants, so there is no second identity store.

// SavedWorkspace is one workspace membership remembered for a saved login.
type SavedWorkspace struct {
	AccountID                   string  `json:"account_id"`
	Name                        *string `json:"name"`
	ImageURL                    *string `json:"image_url,omitempty"`
	Kind                        *string `json:"kind,omitempty"`
	IsDeactivated               bool    `json:"is_deactivated,omitempty"`
	IsFedRAMPCompliantWorkspace bool    `json:"is_fedramp_compliant_workspace,omitempty"`
	CanAccessWithSession        *bool   `json:"can_access_with_session,omitempty"`
}

// SavedSessionMetadata is the display metadata persisted next to a login.
type SavedSessionMetadata struct {
	LastUsedAt time.Time        `json:"last_used_at"`
	Workspaces []SavedWorkspace `json:"workspaces,omitempty"`
}

// SavedLogin is one credential in the auth document: the AuthDotJSON fields
// flattened on disk plus its `session` metadata.
type SavedLogin struct {
	Auth    AuthDotJSON
	Session *SavedSessionMetadata
}

// AuthDocument is the complete auth.json record: the active credential that
// ordinary reads receive plus the additional saved logins.
type AuthDocument struct {
	Active        SavedLogin
	OtherSessions []SavedLogin
}

var (
	// ErrSavedLoginMissing reports a saved login that is no longer stored.
	ErrSavedLoginMissing = errors.New("This account is no longer signed in")
	// ErrSavedAccountsFull rejects a third login while two are saved.
	ErrSavedAccountsFull = errors.New("Log out of one of your two accounts to add another")
	// ErrSavedAccountAlreadySignedIn rejects adding the active login again.
	ErrSavedAccountAlreadySignedIn = errors.New("This account is already signed in")
	// ErrSavedAccountsDisabled reports the saved-account surface being off.
	ErrSavedAccountsDisabled = errors.New("Saved accounts are disabled")
	// ErrActiveAccountChanged reports a document edited under a stale login.
	ErrActiveAccountChanged = errors.New("The active account changed")
	// ErrSavedAccountsNeedManagedLogin reports a non-managed credential.
	ErrSavedAccountsNeedManagedLogin = errors.New("Saved accounts require a managed ChatGPT login")
	// ErrSelectedWorkspaceChanged reports a workspace that moved mid-update.
	ErrSelectedWorkspaceChanged = errors.New("The selected workspace changed")
)

// CredentialID returns the stable login identifier for a managed ChatGPT
// credential: the OAuth login owner, falling back to the ChatGPT user id.
func CredentialID(auth *AuthDotJSON) (string, bool) {
	return ManagedAccountSessionID(auth)
}

// NewSavedLogin wraps a credential without metadata.
func NewSavedLogin(auth AuthDotJSON) SavedLogin {
	return SavedLogin{Auth: auth}
}

// NewAuthDocument wraps a single credential as a document.
func NewAuthDocument(auth AuthDotJSON) *AuthDocument {
	return &AuthDocument{Active: NewSavedLogin(auth)}
}

// ID returns the login identifier of the saved credential.
func (l *SavedLogin) ID() (string, bool) {
	if l == nil {
		return "", false
	}
	return CredentialID(&l.Auth)
}

// Metadata returns the persisted metadata or a default derived from the
// credential's last refresh time.
func (l *SavedLogin) Metadata() SavedSessionMetadata {
	if l == nil {
		return SavedSessionMetadata{LastUsedAt: time.Now().UTC()}
	}
	if l.Session != nil {
		return *l.Session
	}
	lastUsed := time.Now().UTC()
	if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(l.Auth.LastRefresh)); err == nil {
		lastUsed = parsed.UTC()
	}
	return SavedSessionMetadata{LastUsedAt: lastUsed}
}

func (l *SavedLogin) markUsed(at time.Time) {
	metadata := l.Metadata()
	metadata.LastUsedAt = at.UTC()
	l.Session = &metadata
}

// Logins returns the active login first, then every saved login.
func (d *AuthDocument) Logins() []*SavedLogin {
	if d == nil {
		return nil
	}
	logins := make([]*SavedLogin, 0, 1+len(d.OtherSessions))
	logins = append(logins, &d.Active)
	for index := range d.OtherSessions {
		logins = append(logins, &d.OtherSessions[index])
	}
	return logins
}

func (d *AuthDocument) loginIndex(id string) int {
	if d == nil {
		return -1
	}
	id = strings.TrimSpace(id)
	for index, login := range d.Logins() {
		if current, ok := login.ID(); ok && current == id {
			return index
		}
	}
	return -1
}

// Login returns the saved login with the requested identifier.
func (d *AuthDocument) Login(id string) (*SavedLogin, error) {
	index := d.loginIndex(id)
	if index < 0 {
		return nil, ErrSavedLoginMissing
	}
	return d.Logins()[index], nil
}

func (d *AuthDocument) loginAt(index int) *SavedLogin {
	if index == 0 {
		return &d.Active
	}
	return &d.OtherSessions[index-1]
}

// CheckSource verifies that the document is still rooted at the expected login.
func (d *AuthDocument) CheckSource(id string) error {
	active, ok := d.Active.ID()
	if !ok || active != strings.TrimSpace(id) {
		return ErrActiveAccountChanged
	}
	return nil
}

// Install replaces either saved user's grant, but never evicts a third user.
func (d *AuthDocument) Install(auth AuthDotJSON) error {
	user := loginUser(&auth)
	if user == "" {
		return ErrSavedLoginMissing
	}
	if loginUser(&d.Active.Auth) != user {
		otherIndex := -1
		for index := range d.OtherSessions {
			if loginUser(&d.OtherSessions[index].Auth) == user {
				otherIndex = index
				break
			}
		}
		if otherIndex < 0 {
			return ErrSavedAccountsFull
		}
		d.Active, d.OtherSessions[otherIndex] = d.OtherSessions[otherIndex], d.Active
	}
	d.Active = NewSavedLogin(auth)
	d.Active.markUsed(time.Now())
	return nil
}

// CanAdd reports whether another login may be saved.
func (d *AuthDocument) CanAdd() error {
	if d == nil {
		return ErrSavedLoginMissing
	}
	if len(d.OtherSessions) > 0 {
		return ErrSavedAccountsFull
	}
	return nil
}

// Add appends a second managed login with the memberships seen for it.
func (d *AuthDocument) Add(auth AuthDotJSON, workspaces []SavedWorkspace) error {
	if err := d.CanAdd(); err != nil {
		return err
	}
	login := NewSavedLogin(auth)
	id, ok := login.ID()
	if !ok {
		return ErrSavedLoginMissing
	}
	activeID, _ := d.Active.ID()
	if activeID == id || loginUser(&d.Active.Auth) == loginUser(&login.Auth) {
		return ErrSavedAccountAlreadySignedIn
	}
	metadata := login.Metadata()
	metadata.LastUsedAt = time.Now().UTC()
	metadata.Workspaces = workspaces
	login.Session = &metadata
	activeMetadata := d.Active.Metadata()
	d.Active.Session = &activeMetadata
	d.OtherSessions = append(d.OtherSessions, login)
	return nil
}

// ReplaceGrant swaps the active credential in place while the saved logins stay
// untouched, so a refresh never drops a second login (Rust #67029
// replace_grant).
func ReplaceGrant(document *AuthDocument, expected AuthDotJSON, updated AuthDotJSON) error {
	if document == nil {
		return errAccountCredentialsChanged
	}
	if !authDotJSONEqual(&document.Active.Auth, &expected) {
		return errAccountCredentialsChanged
	}
	document.Active.Auth = updated
	return nil
}

func loginUser(auth *AuthDotJSON) string {
	if auth == nil {
		return ""
	}
	return strings.TrimSpace(ChatGPTUserIDFromAuth(auth))
}

// SavedAccount is one saved login rendered for accountSession/list.
type SavedAccount struct {
	ID          string
	Metadata    SavedSessionMetadata
	UserID      *string
	Email       *string
	WorkspaceID *string
	Active      bool
}

// Accounts renders every saved login with its display metadata.
func (d *AuthDocument) Accounts() ([]SavedAccount, error) {
	logins := d.Logins()
	accounts := make([]SavedAccount, 0, len(logins))
	for index, login := range logins {
		if login.Auth.Tokens == nil {
			return nil, ErrSavedLoginMissing
		}
		id, ok := login.ID()
		if !ok {
			return nil, ErrSavedLoginMissing
		}
		email := firstNonEmptyAccount(
			stringFromAny(login.Auth.Tokens, "email"),
			ChatGPTClaimsFromJWT(stringFromAny(login.Auth.Tokens, "access_token")).Email,
		)
		accounts = append(accounts, SavedAccount{
			ID:          id,
			Metadata:    login.Metadata(),
			UserID:      stringPtrIfNotEmpty(ChatGPTUserIDFromAuth(&login.Auth)),
			Email:       stringPtrIfNotEmpty(email),
			WorkspaceID: stringPtrIfNotEmpty(AccountIDFromAuthForRestrictions(&login.Auth)),
			Active:      index == 0,
		})
	}
	return accounts, nil
}

// ActiveSavedAccount renders a single credential as the active saved login.
func ActiveSavedAccount(auth *AuthDotJSON) *SavedAccount {
	id, ok := CredentialID(auth)
	if !ok {
		return nil
	}
	return &SavedAccount{
		ID:          id,
		Metadata:    SavedSessionMetadata{LastUsedAt: time.Now().UTC()},
		UserID:      stringPtrIfNotEmpty(ChatGPTUserIDFromAuth(auth)),
		Email:       stringPtrIfNotEmpty(accountEmailFromAuth(auth)),
		WorkspaceID: stringPtrIfNotEmpty(AccountIDFromAuthForRestrictions(auth)),
		Active:      true,
	}
}

func accountEmailFromAuth(auth *AuthDotJSON) string {
	if account := AccountFromAuth(auth); account != nil && account.Email != nil {
		return strings.TrimSpace(*account.Email)
	}
	return ""
}

func (l SavedLogin) MarshalJSON() ([]byte, error) {
	fields, err := authFieldsMap(l.Auth)
	if err != nil {
		return nil, err
	}
	if l.Session != nil {
		session, err := json.Marshal(l.Session)
		if err != nil {
			return nil, err
		}
		fields["session"] = session
	}
	return json.Marshal(fields)
}

func (l *SavedLogin) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	session, hasSession := fields["session"]
	delete(fields, "session")
	auth, err := authFromFieldsMap(fields)
	if err != nil {
		return err
	}
	l.Auth = *auth
	l.Session = nil
	if hasSession && !isJSONNull(session) {
		var metadata SavedSessionMetadata
		if err := json.Unmarshal(session, &metadata); err != nil {
			return err
		}
		l.Session = &metadata
	}
	return nil
}

func (d AuthDocument) MarshalJSON() ([]byte, error) {
	fields, err := authFieldsMap(d.Active.Auth)
	if err != nil {
		return nil, err
	}
	if d.Active.Session != nil {
		session, err := json.Marshal(d.Active.Session)
		if err != nil {
			return nil, err
		}
		fields["session"] = session
	}
	if len(d.OtherSessions) > 0 {
		others, err := json.Marshal(d.OtherSessions)
		if err != nil {
			return nil, err
		}
		fields["other_sessions"] = others
	}
	return json.Marshal(fields)
}

func (d *AuthDocument) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	session, hasSession := fields["session"]
	delete(fields, "session")
	others, hasOthers := fields["other_sessions"]
	delete(fields, "other_sessions")
	auth, err := authFromFieldsMap(fields)
	if err != nil {
		return err
	}
	*d = AuthDocument{Active: NewSavedLogin(*auth)}
	if auth.Mode() != "chatgpt" {
		return nil
	}
	if hasSession && !isJSONNull(session) {
		var metadata SavedSessionMetadata
		if err := json.Unmarshal(session, &metadata); err != nil {
			return err
		}
		d.Active.Session = &metadata
	}
	if hasOthers && !isJSONNull(others) {
		var logins []SavedLogin
		if err := json.Unmarshal(others, &logins); err != nil {
			return err
		}
		d.OtherSessions = logins
	}
	return nil
}

func authFieldsMap(auth AuthDotJSON) (map[string]json.RawMessage, error) {
	data, err := json.Marshal(auth)
	if err != nil {
		return nil, err
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

func authFromFieldsMap(fields map[string]json.RawMessage) (*AuthDotJSON, error) {
	data, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	var auth AuthDotJSON
	if err := json.Unmarshal(data, &auth); err != nil {
		return nil, err
	}
	return &auth, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}
