package appserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/keyring"
	"codex_go/mcp"
	"codex_go/network"
	"codex_go/utils"
)

const (
	organizationMessagesStateFile = "organization-message-dismissals.json"
	organizationMessagesLockFile  = "organization-message-dismissals.lock"
	organizationMessagesTimeout   = 10 * time.Second
	organizationMessagesFailure   = "organizationMessageLoadFailed"
	organizationMessagesLogin     = "Sign in to the management gateway to read announcements"
)

type gatewayOrganizationMessages struct {
	ScopeID  string                       `json:"scope_id"`
	Messages []gatewayOrganizationMessage `json:"messages"`
}

type gatewayOrganizationMessage struct {
	MessageID   string `json:"message_id"`
	MessageBody string `json:"message_body"`
	CreatedAt   int64  `json:"created_at"`
	ArchivedAt  *int64 `json:"archived_at"`
}

type organizationMessageDismissal struct {
	MessageID string `json:"message_id"`
}

type organizationMessageLoadError struct {
	err error
}

func (e *organizationMessageLoadError) Error() string { return e.err.Error() }
func (e *organizationMessageLoadError) Unwrap() error { return e.err }
func (e *organizationMessageLoadError) JSONRPCErrorData() map[string]any {
	return map[string]any{"reason": organizationMessagesFailure}
}

// organizationMessagesResponse returns handled=false when managed requirements
// do not select the paired gateway/config-server route. The workspace-message
// caller then keeps its ordinary ChatGPT account flow.
func (r *RuntimeRouter) organizationMessagesResponse(ctx context.Context) (*auth.GetWorkspaceMessagesResponse, bool, error) {
	if r == nil || r.services.Config == nil {
		return nil, false, nil
	}
	service := r.services.Config
	requirements := service.Requirements()
	if requirements == nil || requirements.Requirements == nil ||
		!requirements.Requirements.GatewayEnrolled() || requirements.Requirements.ConfigServer == nil {
		return nil, false, nil
	}
	read, err := service.Read(&config.ConfigReadParams{})
	if err != nil {
		return nil, true, err
	}
	cfg := config.NewConfigFromRead(read)
	server := requirements.Requirements.ConfigServer
	client := network.NewHTTPClient(cfg.RespectSystemProxyEnabled(), organizationMessagesTimeout)
	response, err := r.readGatewayOrganizationMessagesWithClient(ctx, service.CodexHome(), server, cfg, client)
	return response, true, err
}

func (r *RuntimeRouter) readGatewayOrganizationMessagesWithClient(ctx context.Context, codexHome string, server *config.ConfigServer, cfg *config.Config, client *http.Client) (*auth.GetWorkspaceMessagesResponse, error) {
	baseURL, err := server.ValidatedBaseURL()
	if err != nil {
		return nil, err
	}
	endpoint, err := server.OrganizationMessagesURL()
	if err != nil {
		return nil, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, organizationMessagesTimeout)
	defer cancel()
	policy, composed := r.refreshApplicationNetworkPolicy()
	if policy.IsManaged() && composed.IsRestricted() {
		client = network.PolicyHTTPClient(policy, client)
	}
	resolved, err := resolveOrganizationMessagesOAuth(requestCtx, server, client, policy)
	if err != nil {
		return nil, err
	}
	if resolved == nil || resolved.OAuth == nil {
		return nil, errors.New(organizationMessagesLogin)
	}
	manager := auth.NewOAuthSessionManager(configServerOAuthForAppServer(resolved.OAuth), codexHome, client, keyring.New())
	accessToken, err := manager.ResolveAccessTokenWithoutLogin(requestCtx)
	if err != nil {
		if errors.Is(err, auth.ErrGatewayLoginRequired) {
			return nil, errors.New(organizationMessagesLogin)
		}
		return nil, err
	}
	fetch := func(token string) (*gatewayOrganizationMessages, int, error) {
		request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, 0, err
		}
		request.Header.Set("Cache-Control", "no-store")
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(request)
		if err != nil {
			return nil, 0, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, response.Body)
			return nil, response.StatusCode, fmt.Errorf("gateway announcement request returned HTTP %d", response.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
		if err != nil {
			return nil, response.StatusCode, err
		}
		if len(body) > 1<<20 {
			return nil, response.StatusCode, errors.New("gateway announcement response is too large")
		}
		var messages gatewayOrganizationMessages
		if err := json.Unmarshal(body, &messages); err != nil {
			return nil, response.StatusCode, err
		}
		return &messages, response.StatusCode, nil
	}
	messages, status, err := fetch(accessToken)
	if err != nil && status == http.StatusUnauthorized {
		replacement, refreshErr := manager.RefreshAccessToken(requestCtx, accessToken)
		if refreshErr != nil {
			return nil, refreshErr
		}
		messages, _, err = fetch(replacement)
	}
	if err != nil {
		if errors.Is(requestCtx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("Loading gateway announcements timed out.")
		}
		return nil, errors.New("Could not load gateway announcements.")
	}
	active := make([]auth.WorkspaceMessage, 0, 1)
	for _, message := range messages.Messages {
		if message.ArchivedAt != nil {
			continue
		}
		active = append(active, auth.WorkspaceMessage{
			MessageID: message.MessageID, MessageType: auth.WorkspaceMessageAnnouncement,
			MessageBody: message.MessageBody, CreatedAt: int64Pointer(message.CreatedAt), ArchivedAt: message.ArchivedAt,
		})
	}
	if messages.ScopeID == "" || len(active) > 1 {
		return nil, errors.New("The gateway returned invalid announcements")
	}
	for _, message := range active {
		if message.MessageID == "" || strings.TrimSpace(message.MessageBody) == "" {
			return nil, errors.New("The gateway returned invalid announcements")
		}
	}
	identity, _ := json.Marshal([]string{strings.TrimRight(baseURL, "/"), messages.ScopeID})
	sum := sha256.Sum256(identity)
	scopeID := hex.EncodeToString(sum[:])
	saved, err := readOrganizationMessageDismissals(codexHome)
	if err != nil {
		return nil, err
	}
	var dismissed *string
	if acknowledgment, ok := saved[scopeID]; ok {
		for _, message := range active {
			if message.MessageID == acknowledgment.MessageID {
				messageID := acknowledgment.MessageID
				dismissed = &messageID
				break
			}
		}
	}
	return &auth.GetWorkspaceMessagesResponse{
		FeatureEnabled: true,
		Messages:       active,
		Gateway: &auth.GatewayOrganizationMessageState{
			ScopeID: scopeID, DismissedMessageID: dismissed,
		},
	}, nil
}

// resolveOrganizationMessagesOAuth keeps explicit settings authoritative and
// otherwise uses the config server's published authorization metadata. A
// server without OAuth metadata cannot authenticate to a management gateway.
func resolveOrganizationMessagesOAuth(ctx context.Context, server *config.ConfigServer, client *http.Client, policy network.NetworkPolicy) (*config.ConfigServer, error) {
	if server.OAuth != nil {
		return server, nil
	}
	baseURL, err := server.ValidatedBaseURL()
	if err != nil {
		return nil, err
	}
	metadata, scopes, err := mcp.DiscoverConfigServerAuthorizationMetadata(ctx, baseURL, client)
	if err != nil {
		return nil, errors.New("OAuth discovery failed")
	}
	if metadata == nil || strings.TrimSpace(metadata.AuthorizationEndpoint) == "" || strings.TrimSpace(metadata.TokenEndpoint) == "" {
		return nil, nil
	}
	resolved := *server
	oauth := &config.ConfigServerOAuth{
		AuthorizationURL: strings.TrimSpace(metadata.AuthorizationEndpoint),
		TokenURL:         strings.TrimSpace(metadata.TokenEndpoint),
		ClientID:         "codex",
		Scopes:           append([]string(nil), scopes...),
	}
	if raw, ok := metadata.AdditionalFields["device_authorization_endpoint"]; ok {
		var endpoint string
		if json.Unmarshal(raw, &endpoint) == nil && strings.TrimSpace(endpoint) != "" {
			value := strings.TrimSpace(endpoint)
			oauth.DeviceAuthorizationURL = &value
		}
	}
	resolved.OAuth = oauth
	return &resolved, nil
}

func configServerOAuthForAppServer(oauth *config.ConfigServerOAuth) auth.GatewayAuthConfig {
	session := auth.GatewayAuthConfig{
		AuthorizationURL: oauth.AuthorizationURL,
		TokenURL:         oauth.TokenURL,
		ClientID:         oauth.ClientID,
		RedirectPort:     oauth.RedirectPort,
		Scopes:           append([]string(nil), oauth.Scopes...),
	}
	if oauth.DeviceAuthorizationURL != nil {
		session.DeviceAuthorizationURL = *oauth.DeviceAuthorizationURL
	}
	if oauth.Resource != nil {
		session.Resource = *oauth.Resource
	}
	if oauth.CredentialsStore != nil {
		session.CredentialsStore = *oauth.CredentialsStore
	}
	return session
}

func (r *RuntimeRouter) handleDismissOrganizationMessage(request *Request) (*auth.DismissOrganizationMessageResponse, error) {
	var params auth.DismissOrganizationMessageParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	codexHome := r.requireConfig().CodexHome()
	if err := dismissOrganizationMessage(codexHome, params.ScopeID, params.MessageID); err != nil {
		return nil, err
	}
	return &auth.DismissOrganizationMessageResponse{}, nil
}

func dismissOrganizationMessage(codexHome string, scopeID string, messageID string) error {
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(codexHome, organizationMessagesLockFile))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("Another Codex window is saving dismissal. Try again.")
	}
	defer func() { _ = lock.Unlock() }()
	saved, err := readOrganizationMessageDismissals(codexHome)
	if err != nil {
		return err
	}
	saved[scopeID] = organizationMessageDismissal{MessageID: messageID}
	encoded, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return utils.WriteAtomically(filepath.Join(codexHome, organizationMessagesStateFile), string(encoded))
}

func readOrganizationMessageDismissals(codexHome string) (map[string]organizationMessageDismissal, error) {
	contents, err := os.ReadFile(filepath.Join(codexHome, organizationMessagesStateFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]organizationMessageDismissal{}, nil
	}
	if err != nil {
		return nil, err
	}
	saved := map[string]organizationMessageDismissal{}
	if json.Unmarshal(contents, &saved) != nil || saved == nil {
		return map[string]organizationMessageDismissal{}, nil
	}
	return saved, nil
}

func int64Pointer(value int64) *int64 {
	return &value
}
