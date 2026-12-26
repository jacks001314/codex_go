package appserver

import (
	"context"
	"errors"
	"strings"
	"time"

	"codex_go/auth"
	"codex_go/chatgptapi"
	"codex_go/config"
	"codex_go/features"
	"codex_go/metrics"
	"codex_go/model"
	"codex_go/session"
)

const (
	// backendFirstThreadDeleteFeature gates the optional backend-first delete
	// acknowledgment (Rust #70230).
	backendFirstThreadDeleteFeature = "backend_first_thread_delete"
	// threadDeleteReceiptErrorMessage is the only receipt failure detail exposed
	// to clients. Transport details stay in classified metrics (Rust #70230).
	threadDeleteReceiptErrorMessage = "Could not record the deletion with ChatGPT. Reconnect and try deleting again."
	// threadDeleteOwnerErrorMessage is reported when local ownership metadata
	// cannot be read.
	threadDeleteOwnerErrorMessage = "Could not verify the local session owner. Try deleting again."
	// threadDeleteAccountChangedMessage is reported when the signed-in account
	// changes while the receipt phase is in flight.
	threadDeleteAccountChangedMessage = "The ChatGPT account changed. Switch back and try deleting again."
)

// localThreadDeleteReceiptTimeout bounds the entire receipt phase: owner
// resolution, credential refresh, and the acknowledgment request share one
// deadline (Rust #70230). It is a variable so tests can shorten the window.
var localThreadDeleteReceiptTimeout = 5 * time.Second

const (
	threadDeleteOperationCountMetric    = "codex.app_server.thread_delete"
	threadDeleteOperationDurationMetric = "codex.app_server.thread_delete.duration"
)

// recordThreadDeleteOperation records one phase of the thread/delete operation
// through the process-global metrics recorder (Rust #70230
// `record_global_operation`).
func recordThreadDeleteOperation(duration time.Duration, tags map[string]string) {
	_ = metrics.RecordGlobalOperation(
		threadDeleteOperationCountMetric,
		threadDeleteOperationDurationMetric,
		duration,
		tags,
	)
}

// deleteRequestScope returns the ChatGPT user/account pair eligible to record a
// local deletion receipt. It returns false for non-ChatGPT auth, FedRAMP
// accounts, and any resolved backend other than the commercial default
// (Rust #70230 `delete_request_scope`).
func deleteRequestScope(snapshot *auth.AuthDotJSON, backend config.ChatGPTBackendURL) (string, string, bool) {
	if snapshot == nil || auth.IsFedrampAccount(snapshot) {
		return "", "", false
	}
	switch snapshot.Mode() {
	case "chatgpt", "chatgptAuthTokens", "personal-access-token":
	default:
		return "", "", false
	}
	if strings.TrimRight(backend.Resolve(snapshot.Mode(), snapshot.OpenAIAPIKey), "/") != strings.TrimRight(config.DefaultChatGPTBaseURL, "/") {
		return "", "", false
	}
	userID := strings.TrimSpace(auth.ChatGPTUserIDFromAuth(snapshot))
	accountID := strings.TrimSpace(auth.AccountIDFromAuthForRestrictions(snapshot))
	if userID == "" || accountID == "" {
		return "", "", false
	}
	return userID, accountID, true
}

// recordLocalThreadDeleteRequests implements Rust #70230: when
// features.backend_first_thread_delete is enabled for an eligible ChatGPT
// account, batch one analytics-event deletion receipt for threads whose
// recorded creator matches the signed-in user and workspace. Local deletion is
// gated on the receipt; skipped accounts and unmatched subtrees behave as
// before.
func (r *RuntimeRouter) recordLocalThreadDeleteRequests(ctx context.Context, threadIDs []session.ThreadID) error {
	if r == nil {
		return nil
	}
	cfg := r.effectiveConfigForSessionTelemetry()
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), backendFirstThreadDeleteFeature) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	started := time.Now()
	phaseCtx, cancel := context.WithTimeout(ctx, localThreadDeleteReceiptTimeout)
	defer cancel()

	outcome, errKind := r.runLocalThreadDeleteReceipts(phaseCtx, threadIDs)
	tags := map[string]string{"phase": "receipt", "outcome": outcome}
	if errKind != "" {
		tags["error_kind"] = errKind
	}
	recordThreadDeleteOperation(time.Since(started), tags)
	if outcome == "error" {
		return errors.New(threadDeleteReceiptErrorMessage)
	}
	return nil
}

// runLocalThreadDeleteReceipts performs the bounded receipt phase and returns
// the outcome ("acknowledged", "skipped", "error") plus a bounded error kind.
func (r *RuntimeRouter) runLocalThreadDeleteReceipts(ctx context.Context, threadIDs []session.ThreadID) (string, string) {
	scopeUser, scopeAccount, ok := deleteRequestScope(r.cachedAccountAuthSnapshot(false), r.chatGPTBackendURL())
	if !ok {
		return "skipped", ""
	}
	owned := make([]string, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		creatorUser, creatorAccount, err := r.localThreadDeleteCreator(threadID)
		if err != nil {
			if errors.Is(err, session.ErrThreadNotFound) {
				continue
			}
			return "error", "local"
		}
		if strings.TrimSpace(creatorUser) == scopeUser && strings.TrimSpace(creatorAccount) == scopeAccount {
			owned = append(owned, string(threadID))
		}
	}
	if len(owned) == 0 {
		return "skipped", ""
	}
	authSnapshot := r.cachedAccountAuthSnapshot(true)
	if authSnapshot == nil {
		return "error", "auth"
	}
	if r.accountScopeChangedForDelete(authSnapshot, scopeUser, scopeAccount) {
		return "error", "auth"
	}
	headers, err := model.AuthHeadersFromAuth(*authSnapshot)
	if err != nil {
		return "error", "auth"
	}
	baseURL := r.localThreadDeleteBackendURL()
	if baseURL == "" {
		return "error", "auth"
	}
	client := chatgptapi.NewCloudClientWithoutRedirects(&chatgptapi.CloudClientOptions{
		BaseURL:     baseURL,
		Headers:     headers.Headers,
		HTTPClient:  r.accountHTTPClient(),
		RuntimeAuth: r.accountRuntimeAuth(baseURL),
	})
	if err := client.RecordLocalThreadDeleteRequests(ctx, owned, scopeUser, scopeAccount); err != nil {
		return "error", chatgptapi.DeleteRequestErrorKind(err)
	}
	return "acknowledged", ""
}

// localThreadDeleteBackendURL returns the acknowledgment endpoint. The scope
// check above already required the resolved commercial default; host-injected
// transports (tests) intercept that origin through AccountHTTP.
func (r *RuntimeRouter) localThreadDeleteBackendURL() string {
	return config.DefaultChatGPTBaseURL
}

// accountScopeChangedForDelete reports whether the refreshed credential no
// longer matches the scope captured before ownership filtering.
func (r *RuntimeRouter) accountScopeChangedForDelete(snapshot *auth.AuthDotJSON, userID, accountID string) bool {
	refreshedUser, refreshedAccount, ok := deleteRequestScope(snapshot, r.chatGPTBackendURL())
	if !ok {
		return true
	}
	return refreshedUser != userID || refreshedAccount != accountID
}

// localThreadDeleteCreator resolves one thread's recorded creator, preferring
// the state DB row and falling back to the rollout/session metadata for threads
// that have not been indexed yet (Rust #70230).
func (r *RuntimeRouter) localThreadDeleteCreator(threadID session.ThreadID) (string, string, error) {
	if r.services.StateRuntime != nil {
		row, err := r.services.StateRuntime.GetThreadRow(context.Background(), string(threadID))
		if err != nil {
			return "", "", err
		}
		if row != nil {
			return strings.TrimSpace(row.CreatorUserID.String), strings.TrimSpace(row.CreatorAccountID.String), nil
		}
	}
	if r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return "", "", nil
	}
	record, err := r.threadRecord(threadID, true, false)
	if err != nil {
		return "", "", err
	}
	if record == nil {
		return "", "", nil
	}
	return strings.TrimSpace(record.Metadata.CreatorUserID), strings.TrimSpace(record.Metadata.CreatorAccountID), nil
}
