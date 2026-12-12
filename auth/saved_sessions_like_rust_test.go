package auth

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Rust parity: codex-rs/login/src/auth/storage/saved_sessions_tests.rs (#67029).

func savedSessionCredential(t *testing.T, user string, workspace string) AuthDotJSON {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"email": user + "@example.test",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":    user,
			"chatgpt_account_id": workspace,
		},
	})
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	return AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"id_token":      "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig",
			"access_token":  "access-" + user,
			"refresh_token": "refresh-" + user,
			"account_id":    workspace,
		},
	}
}

func newSavedSessionStore(t *testing.T) (*Store, string) {
	t.Helper()
	home := t.TempDir()
	t.Cleanup(ClearSavedAccountsPolicy)
	SetSavedAccountsPolicy(true)
	return NewStore(home), home
}

func TestSavedSessionsSecondLoginSurvivesRefreshUntilExplicitDisable(t *testing.T) {
	store, home := newSavedSessionStore(t)
	first := savedSessionCredential(t, "ada", "team-a")
	second := savedSessionCredential(t, "kai", "team-b")
	if err := store.Save(first); err != nil {
		t.Fatalf("Save(first) = %v", err)
	}
	if err := store.EditSessions(func(document *AuthDocument) error {
		return document.Add(second, []SavedWorkspace{{AccountID: "team-b"}})
	}); err != nil {
		t.Fatalf("EditSessions(add) = %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if loaded == nil || authDotJSONEqual(loaded, &first) == false {
		t.Fatalf("Load() = %#v, want the active credential only", loaded)
	}
	encoded, err := json.Marshal(loaded)
	if err != nil {
		t.Fatalf("marshal loaded credential: %v", err)
	}
	var exposed map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &exposed); err != nil {
		t.Fatalf("decode loaded credential: %v", err)
	}
	for _, key := range []string{"other_sessions", "session"} {
		if _, ok := exposed[key]; ok {
			t.Fatalf("ordinary reads must not expose %q: %s", key, encoded)
		}
	}
	document, err := store.LoadDocument()
	if err != nil {
		t.Fatalf("LoadDocument() = %v", err)
	}
	if len(document.OtherSessions) != 1 {
		t.Fatalf("other logins = %d, want 1", len(document.OtherSessions))
	}
	if login, err := document.Login("kai"); err != nil || login.Session == nil ||
		len(login.Session.Workspaces) != 1 {
		t.Fatalf("saved login metadata = %#v (%v)", login, err)
	}

	refreshed := first
	refreshed.Tokens = map[string]any{}
	for key, value := range first.Tokens {
		refreshed.Tokens[key] = value
	}
	refreshed.Tokens["refresh_token"] = "rotated"
	if err := store.ReplaceIfCurrent(&first, refreshed); err != nil {
		t.Fatalf("ReplaceIfCurrent() = %v", err)
	}
	document, err = store.LoadDocument()
	if err != nil {
		t.Fatalf("LoadDocument() after refresh = %v", err)
	}
	if len(document.OtherSessions) != 1 {
		t.Fatalf("refresh dropped the saved login: %#v", document)
	}
	if got := tokenRefreshToken(document.Active.Auth.Tokens); got != "rotated" {
		t.Fatalf("active refresh token = %q", got)
	}

	// A third login is refused while two are saved.
	if err := store.EditSessions(func(document *AuthDocument) error {
		return document.Add(savedSessionCredential(t, "third", "team-c"), nil)
	}); err == nil {
		t.Fatal("EditSessions(third) succeeded, want ErrSavedAccountsFull")
	}

	// Explicitly disabling saved accounts hides the stored login immediately and
	// drops it on the next plain write.
	SetSavedAccountsPolicy(false)
	sessions, err := store.LoadSessions(false)
	if err != nil {
		t.Fatalf("LoadSessions(false) = %v", err)
	}
	if len(sessions.OtherSessions) != 0 {
		t.Fatalf("disabled listing exposed a saved login: %#v", sessions)
	}
	if safe, err := store.SafeToAutoLogout(); err != nil || safe {
		t.Fatalf("SafeToAutoLogout() = %v, %v, want false", safe, err)
	}
	if err := store.EditSessions(func(*AuthDocument) error { return nil }); err == nil {
		t.Fatal("EditSessions succeeded while saved accounts are disabled")
	}
	if err := store.Save(first); err != nil {
		t.Fatalf("Save(first) = %v", err)
	}
	record, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("read auth.json: %v", err)
	}
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(record, &stored); err != nil {
		t.Fatalf("decode auth.json: %v", err)
	}
	if _, ok := stored["other_sessions"]; ok {
		t.Fatalf("disabled save kept other_sessions: %s", record)
	}
}

func TestSavedSessionsRejectDuplicateAndUnmanagedLogin(t *testing.T) {
	store, _ := newSavedSessionStore(t)
	first := savedSessionCredential(t, "ada", "team-a")
	if err := store.Save(first); err != nil {
		t.Fatalf("Save() = %v", err)
	}
	if err := store.EditSessions(func(document *AuthDocument) error {
		return document.Add(first, nil)
	}); err != ErrSavedAccountAlreadySignedIn {
		t.Fatalf("Add(active) = %v, want ErrSavedAccountAlreadySignedIn", err)
	}
	// The same ChatGPT user with a different workspace is still the same login.
	otherWorkspace := savedSessionCredential(t, "ada", "team-z")
	if err := store.EditSessions(func(document *AuthDocument) error {
		return document.Add(otherWorkspace, nil)
	}); err != ErrSavedAccountAlreadySignedIn {
		t.Fatalf("Add(same user) = %v, want ErrSavedAccountAlreadySignedIn", err)
	}
	if _, err := NewAddAccountLogin(store, FromAPIKey("sk-test"), nil); err != ErrSavedAccountsNeedManagedLogin {
		t.Fatalf("NewAddAccountLogin(api key) = %v", err)
	}
}

func TestSavedSessionsInstallReplacesSavedUserGrant(t *testing.T) {
	store, _ := newSavedSessionStore(t)
	first := savedSessionCredential(t, "ada", "team-a")
	second := savedSessionCredential(t, "kai", "team-b")
	third := savedSessionCredential(t, "third", "team-c")
	if err := store.Save(first); err != nil {
		t.Fatalf("Save(first) = %v", err)
	}
	if err := store.EditSessions(func(document *AuthDocument) error {
		return document.Add(second, nil)
	}); err != nil {
		t.Fatalf("EditSessions(add) = %v", err)
	}
	// A fresh sign-in for the saved user swaps which login is active.
	reauth := savedSessionCredential(t, "kai", "team-b")
	reauth.Tokens["refresh_token"] = "refresh-kai-2"
	if err := store.Save(reauth); err != nil {
		t.Fatalf("Save(reauth) = %v", err)
	}
	document, err := store.LoadDocument()
	if err != nil {
		t.Fatalf("LoadDocument() = %v", err)
	}
	activeID, _ := document.Active.ID()
	if activeID != "kai" {
		t.Fatalf("active login = %q, want kai", activeID)
	}
	if len(document.OtherSessions) != 1 {
		t.Fatalf("saved logins = %d, want 1", len(document.OtherSessions))
	}
	savedID, _ := document.OtherSessions[0].ID()
	if savedID != "ada" {
		t.Fatalf("saved login = %q, want ada", savedID)
	}
	// A third user cannot evict either saved login.
	if err := store.Save(third); err == nil {
		t.Fatal("Save(third) succeeded, want ErrSavedAccountsFull")
	}
}

func TestSavedSessionsExplicitSignInRecoversMalformedRecord(t *testing.T) {
	home := t.TempDir()
	t.Cleanup(ClearSavedAccountsPolicy)
	first := savedSessionCredential(t, "ada", "team-a")
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal credential: %v", err)
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatalf("decode credential: %v", err)
	}
	record["other_sessions"] = json.RawMessage(`"invalid"`)
	corrupt, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	path := filepath.Join(home, "auth.json")
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	SetSavedAccountsPolicy(true)
	store := NewStore(home)
	if _, err := store.Load(); err == nil {
		t.Fatal("Load() decoded a malformed saved login")
	}
	if _, err := store.SafeToAutoLogout(); err == nil {
		t.Fatal("SafeToAutoLogout() ignored the malformed record")
	}
	if err := store.ReplaceIfCurrent(&first, first); err == nil {
		t.Fatal("ReplaceIfCurrent() repaired a malformed record")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != string(corrupt) {
		t.Fatalf("malformed record was rewritten: %s (%v)", data, err)
	}
	// An explicit sign-in is allowed to replace it.
	if err := store.Save(first); err != nil {
		t.Fatalf("Save(first) = %v", err)
	}
	document, err := store.LoadDocument()
	if err != nil {
		t.Fatalf("LoadDocument() = %v", err)
	}
	if len(document.OtherSessions) != 0 {
		t.Fatalf("recovered record kept saved logins: %#v", document)
	}
}

func TestSavedSessionsLogoutCollectsEveryGrant(t *testing.T) {
	store, _ := newSavedSessionStore(t)
	first := savedSessionCredential(t, "ada", "team-a")
	second := savedSessionCredential(t, "kai", "team-b")
	if err := store.Save(first); err != nil {
		t.Fatalf("Save(first) = %v", err)
	}
	if err := store.EditSessions(func(document *AuthDocument) error {
		return document.Add(second, nil)
	}); err != nil {
		t.Fatalf("EditSessions(add) = %v", err)
	}
	var grants []AuthDotJSON
	removed, err := store.DeleteForLogout(&grants)
	if err != nil || !removed {
		t.Fatalf("DeleteForLogout() = %v, %v", removed, err)
	}
	if len(grants) != 2 {
		t.Fatalf("revoked grants = %d, want 2", len(grants))
	}
	tokens := map[string]string{}
	for _, grant := range grants {
		tokens[tokenRefreshToken(grant.Tokens)] = "present"
	}
	for _, want := range []string{"refresh-ada", "refresh-kai"} {
		if tokens[want] != "present" {
			t.Fatalf("missing revoked grant %q in %v", want, tokens)
		}
	}
	if _, err := store.Load(); err != nil {
		t.Fatalf("Load() after logout = %v", err)
	}
}

func TestSavedSessionsLogoutToleratesMalformedSessionMetadata(t *testing.T) {
	home := t.TempDir()
	first := savedSessionCredential(t, "ada", "team-a")
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal credential: %v", err)
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatalf("decode credential: %v", err)
	}
	record["other_sessions"] = json.RawMessage(`"invalid"`)
	corrupt, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), corrupt, 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	var grants []AuthDotJSON
	removed, err := NewStore(home).DeleteForLogout(&grants)
	if err != nil || !removed {
		t.Fatalf("DeleteForLogout() = %v, %v", removed, err)
	}
	if len(grants) != 1 || tokenRefreshToken(grants[0].Tokens) != "refresh-ada" {
		t.Fatalf("revoked grants = %#v", grants)
	}
}

func TestSavedSessionsCacheWorkspaceMetadata(t *testing.T) {
	store, _ := newSavedSessionStore(t)
	first := savedSessionCredential(t, "ada", "team-a")
	second := savedSessionCredential(t, "kai", "team-b")
	if err := store.Save(first); err != nil {
		t.Fatalf("Save(first) = %v", err)
	}
	if err := store.EditSessions(func(document *AuthDocument) error {
		return document.Add(second, nil)
	}); err != nil {
		t.Fatalf("EditSessions(add) = %v", err)
	}
	workspace := "team-b"
	workspaces := []SavedWorkspace{{AccountID: "team-b", Name: stringPointer("Team B")}}
	if err := store.CacheSavedWorkspaces("kai", &workspace, workspaces); err != nil {
		t.Fatalf("CacheSavedWorkspaces() = %v", err)
	}
	document, err := store.LoadDocument()
	if err != nil {
		t.Fatalf("LoadDocument() = %v", err)
	}
	login, err := document.Login("kai")
	if err != nil || login.Session == nil || len(login.Session.Workspaces) != 1 {
		t.Fatalf("cached login = %#v (%v)", login, err)
	}
	// A saved login whose selected workspace moved rejects the update (Rust
	// cache_saved_workspaces).
	updated := []SavedWorkspace{{AccountID: "team-b"}, {AccountID: "team-d"}}
	stale := "team-c"
	if err := store.CacheSavedWorkspaces("kai", &stale, updated); err != ErrSelectedWorkspaceChanged {
		t.Fatalf("CacheSavedWorkspaces(stale) = %v", err)
	}
}

func stringPointer(value string) *string {
	return &value
}
