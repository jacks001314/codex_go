package model

// Shared gateway OAuth session used by both inference and telemetry.
//
// Rust parity: model-provider/src/gateway_auth.rs
// GatewayAuthManager::shared_oauth_session and codex-login's
// `impl GatewayTokenProvider for OAuthSessionManager` (#66513).

import (
	"context"

	"codex_go/auth"
)

// GatewayOAuthSession resolves a saved gateway login, or refreshes exactly the
// credential rejected by a 401. It never starts an interactive login.
type GatewayOAuthSession interface {
	AccessToken(ctx context.Context, rejected string) (string, error)
}

type gatewayOAuthSession struct {
	manager *auth.GatewayAuthManager
}

func (s gatewayOAuthSession) AccessToken(ctx context.Context, rejected string) (string, error) {
	if rejected == "" {
		return s.manager.ResolveAccessTokenWithoutLogin(ctx)
	}
	return s.manager.RefreshAccessToken(ctx, rejected)
}

// SharedGatewayOAuthSession returns the process-shared gateway OAuth session so
// telemetry observes the same refreshed credentials as inference.
func SharedGatewayOAuthSession(settings *GatewayOAuthSettings, codexHome string) (GatewayOAuthSession, error) {
	manager, err := sharedGatewayAuthManagerByConfig(gatewayAuthConfigFromSettings(settings), codexHome)
	if err != nil || manager == nil {
		return nil, err
	}
	return gatewayOAuthSession{manager: manager}, nil
}
