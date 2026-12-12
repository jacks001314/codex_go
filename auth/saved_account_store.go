package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"codex_go/keyring"
)

// Rust parity: codex-rs/login/src/auth/storage_commit.rs SavedAccountPolicy and
// the document-level operations on CommittedStorage (#67029).
//
// Saved accounts are enabled only when the app-server's feature policy decided
// so; a standalone CLI has no assignment and therefore keeps whatever second
// login is already stored without ever adding a third.

var savedAccountsPolicy = struct {
	sync.RWMutex
	decision *bool
}{}

// SetSavedAccountsPolicy records this process's saved-account decision.
func SetSavedAccountsPolicy(enabled bool) {
	savedAccountsPolicy.Lock()
	defer savedAccountsPolicy.Unlock()
	decision := enabled
	savedAccountsPolicy.decision = &decision
}

// ClearSavedAccountsPolicy returns the process to "no assignment" like a
// standalone CLI.
func ClearSavedAccountsPolicy() {
	savedAccountsPolicy.Lock()
	defer savedAccountsPolicy.Unlock()
	savedAccountsPolicy.decision = nil
}

func savedAccountsDecision() *bool {
	savedAccountsPolicy.RLock()
	defer savedAccountsPolicy.RUnlock()
	if savedAccountsPolicy.decision == nil {
		return nil
	}
	decision := *savedAccountsPolicy.decision
	return &decision
}

// savedAccountsExplicitlyDisabled reports an assignment that turned saved
// accounts off, which drops a stored second login on the next plain save.
func savedAccountsExplicitlyDisabled() bool {
	decision := savedAccountsDecision()
	return decision != nil && !*decision
}

// SavedAccountsEnabled reports whether a persistent store may hold a second
// login in this process.
func (s *Store) SavedAccountsEnabled() bool {
	if s == nil || s.options.Mode == AuthCredentialsStoreEphemeral {
		return false
	}
	decision := savedAccountsDecision()
	return decision != nil && *decision
}

// LoadDocument reads the complete auth record, including saved logins.
func (s *Store) LoadDocument() (*AuthDocument, error) {
	authStorageCommitMu.Lock()
	defer authStorageCommitMu.Unlock()
	return s.backend().LoadDocument()
}

// LoadSessions reads the auth record for account-session listing. Without the
// saved-account assignment only the active credential is visible.
func (s *Store) LoadSessions(enabled bool) (*AuthDocument, error) {
	if !enabled {
		authStorageCommitMu.Lock()
		auth, err := s.backend().LoadAccountGrant()
		authStorageCommitMu.Unlock()
		if err != nil || auth == nil {
			return nil, err
		}
		return NewAuthDocument(*auth), nil
	}
	return s.LoadDocument()
}

// EditSessions applies edit to the stored document under the credential locks
// and writes the result back. Saved accounts must be enabled.
func (s *Store) EditSessions(edit func(*AuthDocument) error) error {
	guard, err := s.lockForWrite()
	if err != nil {
		return err
	}
	defer guard.release()
	commit, err := s.lockCommit()
	if err != nil {
		return err
	}
	defer commit.release()
	if !s.SavedAccountsEnabled() {
		return ErrSavedAccountsDisabled
	}
	document, err := s.backend().LoadDocument()
	if err != nil {
		return err
	}
	if err := edit(document); err != nil {
		return err
	}
	if document == nil {
		_, err := s.deleteLocked()
		return err
	}
	if len(document.OtherSessions) == 0 {
		return s.saveLocked(document.Active.Auth)
	}
	return s.saveDocumentLocked(document)
}

// SavedAccounts lists every login stored next to the active credential.
func (s *Store) SavedAccounts() ([]SavedAccount, error) {
	document, err := s.LoadDocument()
	if err != nil {
		return nil, err
	}
	if document == nil {
		return nil, ErrSavedLoginMissing
	}
	return document.Accounts()
}

// InactiveGrantsForLogout returns the grants of the saved non-active logins so
// logout can revoke them even when account switching is turned off.
func (s *Store) InactiveGrantsForLogout() ([]AuthDotJSON, error) {
	document, err := s.LoadDocument()
	if err != nil {
		return nil, err
	}
	if document == nil {
		return nil, nil
	}
	grants := make([]AuthDotJSON, 0, len(document.OtherSessions))
	for index := range document.OtherSessions {
		grants = append(grants, document.OtherSessions[index].Auth)
	}
	return grants, nil
}

// SafeToAutoLogout reports whether automatic recovery may delete the store
// without dropping a hidden login.
func (s *Store) SafeToAutoLogout() (bool, error) {
	document, err := s.backend().LoadDocument()
	if err != nil {
		document, err = s.backend().LoadDocument()
	}
	if err != nil {
		return false, err
	}
	return document == nil || len(document.OtherSessions) == 0, nil
}

// CacheSavedWorkspaces refreshes the persisted memberships of one saved login.
func (s *Store) CacheSavedWorkspaces(id string, expectedWorkspace *string, workspaces []SavedWorkspace) error {
	document, err := s.LoadDocument()
	if err != nil {
		return err
	}
	if document == nil {
		return ErrSavedLoginMissing
	}
	source, ok := document.Active.ID()
	if !ok {
		return ErrSavedLoginMissing
	}
	if len(document.OtherSessions) == 0 {
		return nil
	}
	login, err := document.Login(id)
	if err != nil {
		return err
	}
	expected := ""
	if expectedWorkspace != nil {
		expected = strings.TrimSpace(*expectedWorkspace)
	}
	if login.Session != nil && savedWorkspacesEqual(login.Session.Workspaces, workspaces) {
		return nil
	}
	return s.EditSessions(func(current *AuthDocument) error {
		if current == nil {
			return ErrSavedLoginMissing
		}
		if err := current.CheckSource(source); err != nil {
			return err
		}
		target, err := current.Login(id)
		if err != nil {
			return err
		}
		if strings.TrimSpace(AccountIDFromAuthForRestrictions(&target.Auth)) != expected {
			return ErrSelectedWorkspaceChanged
		}
		metadata := target.Metadata()
		metadata.Workspaces = workspaces
		target.Session = &metadata
		return nil
	})
}

func savedWorkspacesEqual(left, right []SavedWorkspace) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if !savedWorkspaceEqual(left[index], right[index]) {
			return false
		}
	}
	return true
}

func savedWorkspaceEqual(left, right SavedWorkspace) bool {
	if left.AccountID != right.AccountID ||
		left.IsDeactivated != right.IsDeactivated ||
		left.IsFedRAMPCompliantWorkspace != right.IsFedRAMPCompliantWorkspace {
		return false
	}
	if !stringPointersEqual(left.Name, right.Name) ||
		!stringPointersEqual(left.ImageURL, right.ImageURL) ||
		!stringPointersEqual(left.Kind, right.Kind) {
		return false
	}
	if (left.CanAccessWithSession == nil) != (right.CanAccessWithSession == nil) {
		return false
	}
	if left.CanAccessWithSession != nil && *left.CanAccessWithSession != *right.CanAccessWithSession {
		return false
	}
	return true
}

func stringPointersEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// saveCommitted writes auth while preserving a second login that is already
// stored (Rust CommittedStorage::save).
func (s *Store) saveCommitted(auth AuthDotJSON) error {
	if auth.Mode() != "chatgpt" || !s.SavedAccountsEnabled() {
		return s.saveLocked(auth)
	}
	document, err := s.backend().LoadDocument()
	if err != nil {
		if isInvalidCredentialJSON(err) {
			return s.saveLocked(auth)
		}
		return err
	}
	if document == nil || len(document.OtherSessions) == 0 {
		return s.saveLocked(auth)
	}
	if err := document.Install(auth); err != nil {
		return err
	}
	return s.saveDocumentLocked(document)
}

func (s *Store) saveDocumentLocked(document *AuthDocument) (err error) {
	backend := s.backend()
	if _, ok := backend.(*autoAuthStorage); ok {
		return backend.SaveDocument(document)
	}
	attempt := newStorageAttempt(s.options.Mode, s.options.KeyringBackend, "save", s.options.Originator)
	defer attempt.finish()
	err = backend.SaveDocument(document)
	attempt.recordSaveAttempt(storageTelemetryStoreName(backend), err)
	if s.options.Mode == AuthCredentialsStoreKeyring && err != nil {
		attempt.recordSecureError(err)
	}
	if err != nil {
		return err
	}
	ClearPermanentRefreshFailure(s.CodexHome)
	return nil
}

// DeleteForLogout removes the credential record and reports every OAuth grant
// it contained so logout can revoke both saved logins.
func (s *Store) DeleteForLogout(grants *[]AuthDotJSON) (bool, error) {
	return s.deleteRecord(grants)
}

// deleteRecord removes the stored credential atomically. With grants it uses the
// per-store logout path, which reports the removed grants of each physical store
// only after that store's deletion succeeded (Rust #67029).
func (s *Store) deleteRecord(grants *[]AuthDotJSON) (bool, error) {
	// A missing file-store home contains no credentials to delete; never create
	// one just to leave a lock behind (Rust #58251).
	if s.options.Mode == AuthCredentialsStoreFile {
		if _, err := os.Stat(s.CodexHome); errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
	}
	guard, err := s.lockForWrite()
	if err != nil {
		return false, err
	}
	defer guard.release()
	commit, err := s.lockCommit()
	if err != nil {
		return false, err
	}
	defer commit.release()
	if grants == nil {
		return s.deleteLocked()
	}
	return s.deleteForLogoutLocked(grants)
}

func (s *Store) deleteForLogoutLocked(grants *[]AuthDotJSON) (removed bool, err error) {
	backend := s.backend()
	if _, ok := backend.(*autoAuthStorage); ok {
		removed, err = backend.DeleteForLogout(grants)
		if err != nil {
			return false, err
		}
		ClearPermanentRefreshFailure(s.CodexHome)
		return removed, nil
	}
	attempt := newStorageAttempt(s.options.Mode, s.options.KeyringBackend, "delete", s.options.Originator)
	defer attempt.finish()
	removed, err = backend.DeleteForLogout(grants)
	actualStore := storageTelemetryStoreName(backend)
	if isSecureStorageStore(actualStore) {
		actualStore = "multiple"
	}
	attempt.recordDeleteAttempt(actualStore, removed, err)
	if err != nil {
		return false, err
	}
	ClearPermanentRefreshFailure(s.CodexHome)
	return removed, nil
}

// collectLogoutGrants salvages every revocable grant from a raw record,
// decoding credentials separately so damaged session metadata cannot block
// revocation.
func collectLogoutGrants(grants *[]AuthDotJSON, record []byte) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(record, &fields); err != nil {
		return
	}
	others, hasOthers := fields["other_sessions"]
	delete(fields, "other_sessions")
	delete(fields, "session")
	if root, err := authFromFieldsMap(fields); err == nil {
		appendLogoutGrant(grants, *root)
	}
	if !hasOthers || isJSONNull(others) {
		return
	}
	var logins []AuthDotJSON
	if err := json.Unmarshal(others, &logins); err != nil {
		var raws []json.RawMessage
		if err := json.Unmarshal(others, &raws); err != nil {
			return
		}
		for _, raw := range raws {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				continue
			}
			delete(fields, "session")
			if auth, err := authFromFieldsMap(fields); err == nil {
				appendLogoutGrant(grants, *auth)
			}
		}
		return
	}
	for _, login := range logins {
		appendLogoutGrant(grants, login)
	}
}

// appendLogoutGrant adds only distinct OAuth grants for revoked credentials.
func appendLogoutGrant(grants *[]AuthDotJSON, auth AuthDotJSON) {
	if auth.Mode() != "chatgpt" {
		return
	}
	token, _, ok := revocableToken(&auth)
	if !ok {
		return
	}
	for _, existing := range *grants {
		if current, _, ok := revocableToken(&existing); ok && current == token {
			return
		}
	}
	*grants = append(*grants, auth)
}


func (s *fileAuthStorage) LoadDocument() (*AuthDocument, error) {
	data, err := readAuthFile(s.store.Path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeStoredAuthDocument("failed to deserialize CLI auth from file", data)
}

func (s *fileAuthStorage) SaveDocument(document *AuthDocument) error {
	if err := os.MkdirAll(s.store.CodexHome, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	return writeAuthFileAtomically(s.store.Path(), append(data, '\n'))
}


func (s *keyringAuthStorage) LoadDocument() (*AuthDocument, error) {
	if err := s.keyringUnavailable(); err != nil {
		return nil, err
	}
	value, err := s.keyring.Get(authKeyringService, authStoreKey(s.codexHome))
	if errors.Is(err, ErrKeyringSecretNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, credentialStorageContext("failed to load CLI auth from keyring", err)
	}
	return decodeStoredAuthDocument("failed to deserialize CLI auth from keyring", []byte(value))
}

func (s *keyringAuthStorage) SaveDocument(document *AuthDocument) error {
	if err := s.keyringUnavailable(); err != nil {
		return err
	}
	data, err := json.Marshal(document)
	if err != nil {
		return err
	}
	if err := s.keyring.Set(authKeyringService, authStoreKey(s.codexHome), string(data)); err != nil {
		if errors.Is(err, keyring.ErrUnavailable) {
			err = fmt.Errorf("%w: %v", ErrKeyringUnavailable, err)
		}
		err = credentialStorageContext("failed to write OAuth tokens to keyring", err)
		if s.mode == AuthCredentialsStoreKeyring {
			slog.Warn(err.Error())
		}
		return err
	}
	attempt := newStorageAttempt(s.mode, s.backend, "cleanup", s.originator)
	removed, cleanupErr := (&fileAuthStorage{store: NewStore(s.codexHome)}).Delete()
	attempt.recordDeleteAttempt("file", removed, cleanupErr)
	attempt.finish()
	if cleanupErr != nil {
		slog.Warn("failed to remove CLI auth fallback file", "error", cleanupErr)
	}
	return nil
}


func (s *autoAuthStorage) LoadDocument() (*AuthDocument, error) {
	attempt := newStorageAttempt(AuthCredentialsStoreAuto, s.keyring.backend, "load", s.originator)
	defer attempt.finish()
	document, err := s.keyring.LoadDocument()
	if err == nil && document != nil {
		attempt.recordLoadAttempt(s.keyring.telemetryStoreName(), &document.Active.Auth, err)
		return document, nil
	}
	if err != nil {
		attempt.recordSecureError(err)
		slog.Warn("failed to load CLI auth from keyring, falling back to file storage", "error", err)
	}
	document, err = s.file.LoadDocument()
	attempt.recordLoadAttempt("file", nil, err)
	return document, err
}

func (s *autoAuthStorage) SaveDocument(document *AuthDocument) error {
	attempt := newStorageAttempt(AuthCredentialsStoreAuto, s.keyring.backend, "save", s.originator)
	defer attempt.finish()
	err := s.keyring.SaveDocument(document)
	attempt.recordSaveAttempt(s.keyring.telemetryStoreName(), err)
	if err == nil {
		return nil
	}
	attempt.recordSecureError(err)
	slog.Warn("failed to save auth to keyring, falling back to file storage", "error", err)
	err = s.file.SaveDocument(document)
	attempt.recordSaveAttempt("file", err)
	return err
}


func (s *ephemeralAuthStorage) LoadDocument() (*AuthDocument, error) {
	auth, err := s.Load()
	if err != nil || auth == nil {
		return nil, err
	}
	return NewAuthDocument(*auth), nil
}

func (s *ephemeralAuthStorage) SaveDocument(*AuthDocument) error {
	return errors.New("Saved accounts require persistent storage")
}
