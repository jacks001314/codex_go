package appserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gofrs/flock"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/utils"
)

func gatewayOrganizationRequirements(serverURL string, withOAuth bool) string {
	body := "[gateway]\nname = \"Test Gateway\"\nbase_url = \"" + serverURL + "\"\n"
	if withOAuth {
		body += "\n[gateway.auth]\n" +
			"authorization_url = \"" + serverURL + "/authorize\"\n" +
			"token_url = \"" + serverURL + "/token\"\n" +
			"client_id = \"organization-client\"\n" +
			"credentials_store = \"file\"\n"
	}
	return body
}

func configureGatewayOrganizationRequirements(t *testing.T, home string, content string) *config.ConfigService {
	t.Helper()
	requirements, err := config.ParseRequirementsTOML([]byte(content))
	if err != nil {
		t.Fatalf("parse requirements: %v", err)
	}
	service := config.NewConfigService(home)
	service.SetRequirements(requirements)
	return service
}

func organizationCredentialID(home string, oauth *config.ConfigServerOAuth) string {
	digest := sha256.New()
	resource := ""
	if oauth.Resource != nil {
		resource = *oauth.Resource
	}
	for _, value := range []string{home, oauth.AuthorizationURL, oauth.TokenURL, oauth.ClientID, resource} {
		digest.Write([]byte(value))
		digest.Write([]byte{0})
	}
	for _, scope := range oauth.Scopes {
		digest.Write([]byte(scope))
		digest.Write([]byte{0})
	}
	return "provider-oauth|" + hex.EncodeToString(digest.Sum(nil))
}

func writeOrganizationOAuthToken(t *testing.T, home string, oauth *config.ConfigServerOAuth) {
	t.Helper()
	token, err := json.Marshal(map[string]string{
		"access_token":     "gateway-token",
		"refresh_token":    "old-refresh",
		"authorization_id": "grant-1",
	})
	if err != nil {
		t.Fatalf("marshal token: %v", err)
	}
	contents, err := json.Marshal(map[string]string{
		organizationCredentialID(home, oauth): string(token),
	})
	if err != nil {
		t.Fatalf("marshal credentials: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(home, "secrets"), 0o755); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "secrets", "gateway_oauth.json"), contents, 0o600); err != nil {
		t.Fatalf("write gateway credential: %v", err)
	}
}

func configReadForOrganizationMessages(t *testing.T, service *config.ConfigService) *config.Config {
	t.Helper()
	read, err := service.Read(&config.ConfigReadParams{})
	if err != nil {
		t.Fatalf("config read: %v", err)
	}
	return config.NewConfigFromRead(read)
}

func TestGatewayOrganizationMessagesUseIndependentGrantAndRetryUnauthorizedOnce(t *testing.T) {
	var requests atomic.Int32
	var tokenRequests atomic.Int32
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenRequests.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"refreshed-token","token_type":"bearer","refresh_token":"next-refresh"}`))
			return
		}
		if r.URL.Path != "/v1/organization-messages" || r.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("gateway request path=%q cache=%q", r.URL.Path, r.Header.Get("Cache-Control"))
		}
		if r.Header.Get("ChatGPT-Account-ID") != "" {
			t.Errorf("gateway received ChatGPT account header %q", r.Header.Get("ChatGPT-Account-ID"))
		}
		if r.Header.Get("Authorization") != "Bearer refreshed-token" {
			requests.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"scope_id": "workspace-user",
			"messages": []map[string]any{{"message_id": "announcement-1", "message_body": "Read carefully", "created_at": 123}},
		})
	}))
	defer gateway.Close()
	home := t.TempDir()
	service := configureGatewayOrganizationRequirements(t, home, gatewayOrganizationRequirements(gateway.URL, true))
	router := NewRuntimeRouter(RuntimeServices{Config: service})
	defer router.Close()
	if err := utils.WriteAtomically(filepath.Join(home, "secrets", "gateway_oauth.json"), `{}`); err != nil {
		t.Fatalf("init credential file: %v", err)
	}
	oauth := service.Requirements().Requirements.ConfigServer.OAuth
	writeOrganizationOAuthToken(t, home, oauth)
	response, err := router.readGatewayOrganizationMessagesWithClient(
		context.Background(), home, service.Requirements().Requirements.ConfigServer,
		configReadForOrganizationMessages(t, service), gateway.Client(),
	)
	if err != nil {
		t.Fatalf("read gateway messages: %v", err)
	}
	if response.Gateway == nil || len(response.Messages) != 1 || requests.Load() != 2 || tokenRequests.Load() != 1 {
		t.Fatalf("response=%+v requests=%d refresh=%d", response, requests.Load(), tokenRequests.Load())
	}
	baseURL, _ := service.Requirements().Requirements.ConfigServer.ValidatedBaseURL()
	identity, _ := json.Marshal([]string{strings.TrimRight(baseURL, "/"), "workspace-user"})
	digest := sha256.Sum256(identity)
	if response.Gateway.ScopeID != hex.EncodeToString(digest[:]) || response.Gateway.DismissedMessageID != nil {
		t.Fatalf("gateway state = %+v", response.Gateway)
	}
	if response.Messages[0].MessageID != "announcement-1" || response.Messages[0].MessageType != auth.WorkspaceMessageAnnouncement ||
		response.Messages[0].CreatedAt == nil || *response.Messages[0].CreatedAt != 123 {
		t.Fatalf("workspace message = %+v", response.Messages[0])
	}
}

func TestGatewayOrganizationMessagesFilterArchivedAndRejectInvalidPayloads(t *testing.T) {
	var body atomic.Value
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/organization-messages" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer gateway.Close()
	home := t.TempDir()
	service := configureGatewayOrganizationRequirements(t, home, gatewayOrganizationRequirements(gateway.URL, true))
	router := NewRuntimeRouter(RuntimeServices{Config: service})
	defer router.Close()
	cfg := configReadForOrganizationMessages(t, service)
	server := service.Requirements().Requirements.ConfigServer
	if err := utils.WriteAtomically(filepath.Join(home, "secrets", "gateway_oauth.json"), `{}`); err != nil {
		t.Fatalf("init credential file: %v", err)
	}
	writeOrganizationOAuthToken(t, home, server.OAuth)

	body.Store([]byte(`{"scope_id":"scope","messages":[{"message_id":"old","message_body":"old","created_at":1,"archived_at":2},{"message_id":"live","message_body":" live ","created_at":3}]}`))
	response, err := router.readGatewayOrganizationMessagesWithClient(context.Background(), home, server, cfg, gateway.Client())
	if err != nil {
		t.Fatalf("read filtered messages: %v", err)
	}
	if len(response.Messages) != 1 || response.Messages[0].MessageID != "live" {
		t.Fatalf("messages = %+v", response.Messages)
	}

	for _, invalid := range []string{
		`{"scope_id":"","messages":[]}`,
		`{"scope_id":"scope","messages":[{"message_id":"a","message_body":"a","created_at":1},{"message_id":"b","message_body":"b","created_at":2}]}`,
		`{"scope_id":"scope","messages":[{"message_id":"","message_body":"a","created_at":1}]}`,
		`{"scope_id":"scope","messages":[{"message_id":"a","message_body":"   ","created_at":1}]}`,
	} {
		body.Store([]byte(invalid))
		if _, err := router.readGatewayOrganizationMessagesWithClient(context.Background(), home, server, cfg, gateway.Client()); err == nil {
			t.Fatalf("invalid payload %s was accepted", invalid)
		}
	}
}

func TestGatewayOrganizationMessagesKeepOrdinaryPathOutsideEnrollment(t *testing.T) {
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" || r.URL.Path == "/.well-known/oauth-authorization-server/team" {
			http.NotFound(w, r)
			return
		}
		t.Errorf("unexpected gateway request %q", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer gateway.Close()
	home := t.TempDir()
	service := configureGatewayOrganizationRequirements(t, home, "[config_server]\nbase_url = \""+gateway.URL+"\"\n")
	router := NewRuntimeRouter(RuntimeServices{Config: service})
	defer router.Close()
	if _, handled, err := router.organizationMessagesResponse(context.Background()); handled || err != nil {
		t.Fatalf("organizationMessagesResponse handled=%v err=%v, want ordinary path", handled, err)
	}
}

func TestGatewayOrganizationMessagesFailureCarriesReason(t *testing.T) {
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer gateway.Close()
	home := t.TempDir()
	service := configureGatewayOrganizationRequirements(t, home, gatewayOrganizationRequirements(gateway.URL, true))
	router := NewRuntimeRouter(RuntimeServices{Config: service})
	defer router.Close()
	response := router.Handle(requestWithParams(t, IntID(1), MethodGetWorkspaceMessages, map[string]any{}))
	if response.Error == nil || response.Error.Code != -32603 ||
		response.Error.Data["reason"] != organizationMessagesFailure ||
		response.Error.Message != organizationMessagesLogin {
		t.Fatalf("response error = %+v", response.Error)
	}
}

func TestDismissOrganizationMessagePersistsWithoutNetworkAndHonorsLock(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, organizationMessagesStateFile)
	if err := os.WriteFile(state, []byte(`{"existing":{"message_id":"m0"}}`), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := dismissOrganizationMessage(home, "scope-1", "message-1"); err != nil {
		t.Fatalf("dismissOrganizationMessage() error = %v", err)
	}
	saved, err := readOrganizationMessageDismissals(home)
	if err != nil {
		t.Fatalf("read dismissals: %v", err)
	}
	if saved["scope-1"].MessageID != "message-1" || saved["existing"].MessageID != "m0" {
		t.Fatalf("saved dismissals = %+v", saved)
	}

	held := flock.New(filepath.Join(home, organizationMessagesLockFile))
	locked, err := held.TryLock()
	if err != nil || !locked {
		t.Fatalf("hold dismissal lock = %v %v", locked, err)
	}
	err = dismissOrganizationMessage(home, "scope-2", "message-2")
	unlockErr := held.Unlock()
	if unlockErr != nil {
		t.Fatalf("unlock held lock: %v", unlockErr)
	}
	if err == nil || err.Error() != "Another Codex window is saving dismissal. Try again." {
		t.Fatalf("lock conflict error = %v", err)
	}
}

func TestOrganizationMessageDismissalsTreatCorruptFileAsEmpty(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, organizationMessagesStateFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	saved, err := readOrganizationMessageDismissals(home)
	if err != nil || len(saved) != 0 {
		t.Fatalf("corrupt dismissals = %+v, %v", saved, err)
	}
}

func TestOrganizationMessageGatewayResponseWireShapeLikeRust(t *testing.T) {
	response := auth.GetWorkspaceMessagesResponse{
		FeatureEnabled: true,
		Messages:       []auth.WorkspaceMessage{{MessageID: "m1", MessageType: auth.WorkspaceMessageAnnouncement, MessageBody: "body", CreatedAt: int64Pointer(42)}},
		Gateway:        &auth.GatewayOrganizationMessageState{ScopeID: "scope"},
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	for _, field := range []string{`"gateway"`, `"scopeId":"scope"`, `"dismissedMessageId":null`} {
		if !strings.Contains(string(encoded), field) {
			t.Fatalf("response JSON %s missing %s", encoded, field)
		}
	}
	ordinary, err := json.Marshal(auth.GetWorkspaceMessagesResponse{FeatureEnabled: false, Messages: []auth.WorkspaceMessage{}})
	if err != nil || strings.Contains(string(ordinary), `"gateway"`) {
		t.Fatalf("ordinary response JSON = %s, %v", ordinary, err)
	}
}
