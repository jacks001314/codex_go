package appserver

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/features"
	"codex_go/session"
)

// recordedDeleteRequest is one captured acknowledgment request.
type recordedDeleteRequest struct {
	Method string
	URL    string
	Auth   string
	Acct   string
	Events []chatgptapiDeleteEvent
}

type chatgptapiDeleteEvent struct {
	EventType   string `json:"event_type"`
	EventParams struct {
		ThreadID  string `json:"thread_id"`
		UserID    string `json:"user_id"`
		AccountID string `json:"account_id"`
	} `json:"event_params"`
}

type deleteReceiptDoer struct {
	mu       sync.Mutex
	requests []recordedDeleteRequest
	status   int
	delay    time.Duration
	// failFirst makes the first call return status even when status is 204.
	failFirst bool
	calls     atomic.Int32
}

func (d *deleteReceiptDoer) Do(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	_ = req.Body.Close()
	var payload struct {
		Events []chatgptapiDeleteEvent `json:"events"`
	}
	_ = json.Unmarshal(body, &payload)
	d.mu.Lock()
	d.requests = append(d.requests, recordedDeleteRequest{
		Method: req.Method,
		URL:    req.URL.String(),
		Auth:   req.Header.Get("Authorization"),
		Acct:   req.Header.Get("ChatGPT-Account-ID"),
		Events: payload.Events,
	})
	status, delay := d.status, d.delay
	d.mu.Unlock()
	call := d.calls.Add(1)
	if d.failFirst && call == 1 {
		return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader("boom")), Header: http.Header{}}, nil
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	if status == 0 {
		status = http.StatusNoContent
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
}

func (d *deleteReceiptDoer) snapshot() []recordedDeleteRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]recordedDeleteRequest(nil), d.requests...)
}

const (
	deleteFixtureUser    = "user-delete-fixture"
	deleteFixtureAccount = "eb8d010d-1f8a-40ab-9f4a-e57332893795"
)

func deleteFixtureAuth() auth.AuthDotJSON {
	claims := fakeJWTAppserver(map[string]any{
		"chatgpt_user_id":    deleteFixtureUser,
		"chatgpt_account_id": deleteFixtureAccount,
	})
	return auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"id_token":           claims,
			"access_token":       "access-delete",
			"refresh_token":      "refresh-delete",
			"chatgpt_user_id":    deleteFixtureUser,
			"chatgpt_account_id": deleteFixtureAccount,
			"account_id":         deleteFixtureAccount,
		},
	}
}

func newDeleteReceiptFixture(t *testing.T, featureLine string, doer *deleteReceiptDoer) (*RuntimeRouter, *session.Store, string) {
	t.Helper()
	clearAuthEnvAppserver(t)
	home := t.TempDir()
	if err := auth.NewStore(home).Save(deleteFixtureAuth()); err != nil {
		t.Fatalf("save auth: %v", err)
	}
	body := "cli_auth_credentials_store = \"file\"\n"
	if featureLine != "" {
		body += featureLine + "\n"
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	store := session.NewStore(home)
	threadRouter := NewRouter(store)
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: threadRouter,
		Config:       config.NewConfigService(home),
		Account:      auth.NewAccountManager(),
		AccountHTTP:  doer,
	})
	t.Cleanup(func() { _ = router.Close() })
	return router, store, home
}

func addDeleteFixtureThread(t *testing.T, store *session.Store, id string, creatorUser string, parent string) session.ThreadID {
	t.Helper()
	now := fixedTime()
	record := &session.Record{
		ID:        session.ThreadID(id),
		SessionID: id,
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:              t.TempDir(),
			ModelProvider:    "openai",
			Source:           "cli",
			CreatorUserID:    creatorUser,
			CreatorAccountID: deleteFixtureAccount,
		},
		ParentThreadID: session.ThreadID(parent),
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("create thread %s: %v", id, err)
	}
	return record.ID
}

func findThreadDeleteRequest(t *testing.T, router *RuntimeRouter, id string) *Response {
	t.Helper()
	return router.Handle(requestWithParams(t, IntID(1), MethodThreadDelete, ThreadDeleteParams{ThreadID: id}))
}

// Mirrors Rust #70230: the feature is under development and disabled by default.
func TestBackendFirstThreadDeleteFeatureRegistryLikeRust(t *testing.T) {
	var spec *features.Spec
	for i := range features.Registry {
		if features.Registry[i].Key == "backend_first_thread_delete" {
			spec = &features.Registry[i]
			break
		}
	}
	if spec == nil {
		t.Fatal("backend_first_thread_delete is missing from Registry")
	}
	if spec.Stage != features.StageUnderDevelopment || spec.DefaultEnabled {
		t.Fatalf("spec = %#v, want under development and disabled by default", *spec)
	}
	if !features.Known("backend_first_thread_delete") {
		t.Fatal("features.Known(backend_first_thread_delete) = false")
	}
	if features.Enabled(map[string]bool{}, "backend_first_thread_delete") {
		t.Fatal("backend_first_thread_delete must not be enabled by default")
	}
}

// Mirrors Rust #70230: local deletion is gated on the backend acknowledgment
// only when the feature is enabled; failures keep the whole subtree intact.
func TestThreadDeleteRequiresBackendAcknowledgmentOnlyWhenEnabledLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name       string
		feature    string
		status     int
		wantCalls  int
		wantDelete bool
	}{
		{"default_off", "", 0, 0, true},
		{"enabled_204", "features.backend_first_thread_delete = true", http.StatusNoContent, 1, true},
		{"enabled_200_rejected", "features.backend_first_thread_delete = true", http.StatusOK, 1, false},
		{"enabled_500_rejected", "features.backend_first_thread_delete = true", http.StatusInternalServerError, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doer := &deleteReceiptDoer{status: tc.status}
			router, store, _ := newDeleteReceiptFixture(t, tc.feature, doer)
			id := addDeleteFixtureThread(t, store, "thread-delete-"+tc.name, deleteFixtureUser, "")
			resp := findThreadDeleteRequest(t, router, string(id))
			requests := doer.snapshot()
			if len(requests) != tc.wantCalls {
				t.Fatalf("acknowledgment calls = %d, want %d", len(requests), tc.wantCalls)
			}
			_, readErr := store.Read(id, true, false)
			if tc.wantDelete {
				if resp.Error != nil {
					t.Fatalf("thread/delete error = %+v, want success", resp.Error)
				}
				if readErr == nil {
					t.Fatal("thread still exists after acknowledged deletion")
				}
				return
			}
			if resp.Error == nil || resp.Error.Message != "Could not record the deletion with ChatGPT. Reconnect and try deleting again." {
				t.Fatalf("thread/delete error = %+v, want receipt failure", resp.Error)
			}
			if readErr != nil {
				t.Fatalf("local thread was removed despite failed receipt: %v", readErr)
			}
		})
	}
}

// Mirrors Rust #70230: eligible threads are batched into one events request
// carrying only owned creators, with the exact event shape.
func TestThreadDeleteReceiptBatchesOwnedSubtreeThreadsLikeRust(t *testing.T) {
	doer := &deleteReceiptDoer{status: http.StatusNoContent}
	router, store, _ := newDeleteReceiptFixture(t, "features.backend_first_thread_delete = true", doer)

	parent := addDeleteFixtureThread(t, store, "delete-parent", deleteFixtureUser, "")
	ownedChild := addDeleteFixtureThread(t, store, "delete-owned-child", deleteFixtureUser, string(parent))
	otherChild := addDeleteFixtureThread(t, store, "delete-other-child", "other-user", string(parent))
	// Unrelated thread owned by the same user must not be part of the batch.
	unrelated := addDeleteFixtureThread(t, store, "delete-unrelated", deleteFixtureUser, "")

	resp := findThreadDeleteRequest(t, router, string(parent))
	requests := doer.snapshot()
	if len(requests) != 1 {
		t.Fatalf("acknowledgment calls = %d, want 1", len(requests))
	}
	if len(requests) > 0 {
		req := requests[0]
		if req.Method != http.MethodPost || !strings.HasSuffix(req.URL, "/backend-api/codex/analytics-events/events") {
			t.Fatalf("request = %s %s", req.Method, req.URL)
		}
		if req.Auth == "" || req.Acct != deleteFixtureAccount {
			t.Fatalf("headers auth=%q account=%q", req.Auth, req.Acct)
		}
		gotIDs := map[string]bool{}
		for _, event := range req.Events {
			if event.EventType != "codex_local_thread_delete_event" ||
				event.EventParams.UserID != deleteFixtureUser ||
				event.EventParams.AccountID != deleteFixtureAccount {
				t.Fatalf("event = %#v", event)
			}
			gotIDs[event.EventParams.ThreadID] = true
		}
		if len(gotIDs) != 2 || !gotIDs[string(parent)] || !gotIDs[string(ownedChild)] || gotIDs[string(otherChild)] || gotIDs[string(unrelated)] {
			t.Fatalf("eligible ids = %#v, want parent + owned child only", gotIDs)
		}
	}
	if resp.Error != nil {
		t.Fatalf("thread/delete error = %+v", resp.Error)
	}
	for _, id := range []session.ThreadID{parent, ownedChild, otherChild} {
		if _, err := store.Read(id, true, false); err == nil {
			t.Fatalf("subtree thread %s still exists after deletion", id)
		}
	}
	if _, err := store.Read(unrelated, true, false); err != nil {
		t.Fatalf("unrelated thread was deleted: %v", err)
	}
}

// Mirrors Rust #70230: the whole receipt phase shares one deadline; a timeout
// keeps the subtree for retry and a later retry succeeds.
func TestThreadDeleteReceiptSharesOneDeadlineLikeRust(t *testing.T) {
	prior := localThreadDeleteReceiptTimeout
	localThreadDeleteReceiptTimeout = 60 * time.Millisecond
	t.Cleanup(func() { localThreadDeleteReceiptTimeout = prior })

	doer := &deleteReceiptDoer{status: http.StatusNoContent, delay: 2 * time.Second}
	router, store, _ := newDeleteReceiptFixture(t, "features.backend_first_thread_delete = true", doer)
	parent := addDeleteFixtureThread(t, store, "delete-timeout-parent", deleteFixtureUser, "")
	child := addDeleteFixtureThread(t, store, "delete-timeout-child", deleteFixtureUser, string(parent))

	started := time.Now()
	resp := findThreadDeleteRequest(t, router, string(parent))
	elapsed := time.Since(started)
	if resp.Error == nil || resp.Error.Message != "Could not record the deletion with ChatGPT. Reconnect and try deleting again." {
		t.Fatalf("thread/delete error = %+v, want receipt failure", resp.Error)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("receipt phase took %v, want bounded by the shared deadline", elapsed)
	}
	for _, id := range []session.ThreadID{parent, child} {
		if _, err := store.Read(id, true, false); err != nil {
			t.Fatalf("subtree thread %s was removed despite timeout: %v", id, err)
		}
	}

	// Retry now succeeds immediately.
	doer.mu.Lock()
	doer.delay = 0
	doer.mu.Unlock()
	retry := findThreadDeleteRequest(t, router, string(parent))
	if retry.Error != nil {
		t.Fatalf("retry thread/delete error = %+v", retry.Error)
	}
	for _, id := range []session.ThreadID{parent, child} {
		if _, err := store.Read(id, true, false); err == nil {
			t.Fatalf("subtree thread %s still exists after retry", id)
		}
	}
}

// Mirrors Rust #70230: ineligible accounts and custom backends skip the
// acknowledgment entirely and keep local deletion behavior.
func TestThreadDeleteReceiptSkippedForIneligibleAccountsLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, home string)
	}{
		{"api_key", func(t *testing.T, home string) {
			if err := auth.NewStore(home).Save(auth.AuthDotJSON{AuthMode: "api-key", OpenAIAPIKey: "sk-test"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"fedramp", func(t *testing.T, home string) {
			snapshot := deleteFixtureAuth()
			snapshot.Tokens["is_fedramp_account"] = true
			if err := auth.NewStore(home).Save(snapshot); err != nil {
				t.Fatal(err)
			}
		}},
		{"custom_backend", func(t *testing.T, home string) {
			if err := os.WriteFile(config.ConfigPath(home), []byte("cli_auth_credentials_store = \"file\"\nchatgpt_base_url = \"https://custom.example/backend-api/\"\nfeatures.backend_first_thread_delete = true\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doer := &deleteReceiptDoer{status: http.StatusInternalServerError}
			router, store, home := newDeleteReceiptFixture(t, "features.backend_first_thread_delete = true", doer)
			tc.setup(t, home)
			id := addDeleteFixtureThread(t, store, "delete-skip-"+tc.name, deleteFixtureUser, "")
			resp := findThreadDeleteRequest(t, router, string(id))
			if len(doer.snapshot()) != 0 {
				t.Fatalf("acknowledgment calls = %d, want 0", len(doer.snapshot()))
			}
			if resp.Error != nil {
				t.Fatalf("thread/delete error = %+v, want local delete", resp.Error)
			}
			if _, err := store.Read(id, true, false); err == nil {
				t.Fatal("thread still exists after skipped acknowledgment")
			}
		})
	}
}
