package mcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	managedconfig "codex_go/config"

	"golang.org/x/oauth2"
)

type OAuthTokenClient struct {
	Client *http.Client
}

type OAuthCodeExchangeOptions struct {
	ServerName                 string
	ServerURL                  string
	ClientID                   string
	ClientSecret               string
	OmitClientSecretFromRecord bool
	Issuer                     string
	AuthorizationEndpoint      string
	TokenEndpoint              string
	RedirectURL                string
	Code                       string
	CodeVerifier               string
	Scopes                     []string
	// TokenEndpointAuthMethod selects Basic or POST client authentication for
	// a confidential registration (Rust #56001). Empty keeps POST, which is
	// also the public-client form.
	TokenEndpointAuthMethod managedconfig.MCPEMATokenEndpointAuthMethod
}

type OAuthRefreshOptions struct {
	ServerName                 string
	ServerURL                  string
	ClientID                   string
	ClientSecret               string
	OmitClientSecretFromRecord bool
	Issuer                     string
	TokenEndpoint              string
	AccessToken                string
	RefreshToken               string
	Scopes                     []string
	ExpiresAtMillis            *int64
}

func NewOAuthTokenClient(client *http.Client) *OAuthTokenClient {
	return &OAuthTokenClient{Client: mcpHTTPClientWithDefaultHeaders(client, nil)}
}

func (c *OAuthTokenClient) ExchangeAuthorizationCode(ctx context.Context, options *OAuthCodeExchangeOptions) (*OAuthTokenSet, error) {
	if options == nil {
		return nil, errors.New("MCP OAuth code exchange options are required")
	}
	if strings.TrimSpace(options.Code) == "" {
		return nil, errors.New("MCP OAuth authorization code is required")
	}
	config, err := oauth2ConfigForCodeExchange(options)
	if err != nil {
		return nil, err
	}
	exchangeOptions := []oauth2.AuthCodeOption{}
	if verifier := strings.TrimSpace(options.CodeVerifier); verifier != "" {
		exchangeOptions = append(exchangeOptions, oauth2.VerifierOption(verifier))
	}
	token, err := config.Exchange(oauth2Context(ctx, c.Client), strings.TrimSpace(options.Code), exchangeOptions...)
	if err != nil {
		return nil, err
	}
	return oauth2TokenToSet(token, &oauthTokenSetOptions{
		ServerName:                 options.ServerName,
		ServerURL:                  options.ServerURL,
		ClientID:                   options.ClientID,
		ClientSecret:               options.ClientSecret,
		OmitClientSecretFromRecord: options.OmitClientSecretFromRecord,
		Issuer:                     options.Issuer,
		Scopes:                     options.Scopes,
	}), nil
}

func (c *OAuthTokenClient) RefreshToken(ctx context.Context, options *OAuthRefreshOptions) (*OAuthTokenSet, error) {
	if options == nil {
		return nil, errors.New("MCP OAuth refresh options are required")
	}
	if strings.TrimSpace(options.RefreshToken) == "" {
		return nil, errors.New("MCP OAuth refresh token is required")
	}
	config, err := oauth2ConfigForRefresh(options)
	if err != nil {
		return nil, err
	}
	current := &oauth2.Token{
		AccessToken:  strings.TrimSpace(options.AccessToken),
		RefreshToken: strings.TrimSpace(options.RefreshToken),
		Expiry:       time.Now().Add(-time.Second),
	}
	// Rust #67359: refresh with the latest granted scopes. golang.org/x/oauth2
	// never sends `scope` on a token request, so the refresh grant carries it
	// through a scoped transport. A response that omits `scope` keeps the
	// previous grant as the recorded value.
	token, err := config.TokenSource(oauth2Context(ctx, c.scopedRefreshClient(options.Scopes)), current).Token()
	if err != nil {
		// Rust #67359: refresh with the latest granted scopes, but retry once
		// without them when the provider explicitly refuses the parameter.
		// Any other failure may have rotated the refresh token, so it is never
		// replayed.
		retryToken, retryErr := c.refreshWithoutScope(ctx, options, current, err)
		if retryErr != nil {
			return nil, err
		}
		token = retryToken
	}
	return oauth2TokenToSet(token, &oauthTokenSetOptions{
		ServerName:                 options.ServerName,
		ServerURL:                  options.ServerURL,
		ClientID:                   options.ClientID,
		ClientSecret:               options.ClientSecret,
		OmitClientSecretFromRecord: options.OmitClientSecretFromRecord,
		Issuer:                     options.Issuer,
		Scopes:                     options.Scopes,
	}), nil
}

// mcpScopeParameterUnsupported is the one refusal that justifies a scope-free
// refresh retry: Salesforce answers a scoped refresh with HTTP 400
// `invalid_request` and this exact description (Rust #67359, rust-sdk#1408).
const mcpScopeParameterUnsupported = "scope parameter not supported"

// refreshWithoutScope retries a refresh without the scope parameter, and only
// when the provider explicitly rejected that parameter. The caller keeps the
// previous grant as the scope fallback, so a response that omits `scope` still
// retains what the provider already granted.
func (c *OAuthTokenClient) refreshWithoutScope(ctx context.Context, options *OAuthRefreshOptions, current *oauth2.Token, cause error) (*oauth2.Token, error) {
	if len(normalizeMCPOAuthScopes(options.Scopes)) == 0 || !mcpRefreshRejectsScopeParameter(cause) {
		return nil, cause
	}
	scopeFree := *options
	scopeFree.Scopes = nil
	config, err := oauth2ConfigForRefresh(&scopeFree)
	if err != nil {
		return nil, err
	}
	return config.TokenSource(oauth2Context(ctx, c.Client), current).Token()
}

// mcpRefreshRejectsScopeParameter reports the explicit "scope parameter not
// supported" refusal on a token request.
func mcpRefreshRejectsScopeParameter(err error) bool {
	var retrieve *oauth2.RetrieveError
	if !errors.As(err, &retrieve) {
		return false
	}
	if retrieve.Response == nil || retrieve.Response.StatusCode != http.StatusBadRequest {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(retrieve.ErrorCode), "invalid_request") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(retrieve.ErrorDescription), mcpScopeParameterUnsupported)
}

// scopedRefreshClient returns a client whose refresh-token requests carry the
// latest granted scopes. The caller's client is left untouched.
func (c *OAuthTokenClient) scopedRefreshClient(scopes []string) *http.Client {
	if c == nil || c.Client == nil {
		return nil
	}
	normalized := normalizeMCPOAuthScopes(scopes)
	if len(normalized) == 0 {
		return c.Client
	}
	base := c.Client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	scoped := *c.Client
	scoped.Transport = &refreshScopeTransport{base: base, scopes: normalized}
	return &scoped
}

// refreshScopeTransport injects the scope parameter into a refresh-token grant.
// Every other request the OAuth client makes is passed through untouched.
type refreshScopeTransport struct {
	base   http.RoundTripper
	scopes []string
}

func (t *refreshScopeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request == nil || request.Body == nil || request.Method != http.MethodPost || len(t.scopes) == 0 {
		return t.base.RoundTrip(request)
	}
	body, err := io.ReadAll(request.Body)
	_ = request.Body.Close()
	if err != nil {
		return nil, err
	}
	scoped, ok := mcpScopeAddedToRefreshBody(body, t.scopes)
	if !ok {
		scoped = body
	}
	request.Body = io.NopCloser(bytes.NewReader(scoped))
	request.ContentLength = int64(len(scoped))
	return t.base.RoundTrip(request)
}

// mcpScopeAddedToRefreshBody adds the scope parameter to a refresh-token form
// body, and reports false for any other grant so the SDK's request is reused.
func mcpScopeAddedToRefreshBody(body []byte, scopes []string) ([]byte, bool) {
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, false
	}
	if form.Get("grant_type") != "refresh_token" || form.Get("scope") != "" {
		return nil, false
	}
	form.Set("scope", strings.Join(scopes, " "))
	return []byte(form.Encode()), true
}

func oauth2ConfigForCodeExchange(options *OAuthCodeExchangeOptions) (*oauth2.Config, error) {
	if strings.TrimSpace(options.ServerName) == "" || strings.TrimSpace(options.ServerURL) == "" {
		return nil, errors.New("MCP OAuth server name and URL are required")
	}
	if strings.TrimSpace(options.ClientID) == "" {
		return nil, errors.New("MCP OAuth client ID is required")
	}
	if strings.TrimSpace(options.TokenEndpoint) == "" {
		return nil, errors.New("MCP OAuth token endpoint is required")
	}
	return &oauth2.Config{
		ClientID: strings.TrimSpace(options.ClientID),
		// Rust #56001 preserves the provisioned secret exactly; only its
		// emptiness is validated when the registration is resolved.
		ClientSecret: options.ClientSecret,
		RedirectURL:  strings.TrimSpace(options.RedirectURL),
		Scopes:       normalizeMCPOAuthScopes(options.Scopes),
		Endpoint: oauth2.Endpoint{
			AuthURL:   strings.TrimSpace(options.AuthorizationEndpoint),
			TokenURL:  strings.TrimSpace(options.TokenEndpoint),
			AuthStyle: oauth2AuthStyle(options.TokenEndpointAuthMethod),
		},
	}, nil
}

// oauth2AuthStyle maps a registered EMA authentication method to the token
// request form. A configured confidential client defaults to Basic (Rust
// #56001); every other case keeps the public-client POST form.
func oauth2AuthStyle(method managedconfig.MCPEMATokenEndpointAuthMethod) oauth2.AuthStyle {
	if method == managedconfig.MCPEMATokenEndpointAuthClientSecretBasic {
		return oauth2.AuthStyleInHeader
	}
	return oauth2.AuthStyleInParams
}

func oauth2ConfigForRefresh(options *OAuthRefreshOptions) (*oauth2.Config, error) {
	if strings.TrimSpace(options.ServerName) == "" || strings.TrimSpace(options.ServerURL) == "" {
		return nil, errors.New("MCP OAuth server name and URL are required")
	}
	if strings.TrimSpace(options.ClientID) == "" {
		return nil, errors.New("MCP OAuth client ID is required")
	}
	if strings.TrimSpace(options.TokenEndpoint) == "" {
		return nil, errors.New("MCP OAuth token endpoint is required")
	}
	return &oauth2.Config{
		ClientID:     strings.TrimSpace(options.ClientID),
		ClientSecret: options.ClientSecret,
		Scopes:       normalizeMCPOAuthScopes(options.Scopes),
		Endpoint: oauth2.Endpoint{
			TokenURL:  strings.TrimSpace(options.TokenEndpoint),
			AuthStyle: oauth2.AuthStyleInParams,
		},
	}, nil
}

type oauthTokenSetOptions struct {
	ServerName                 string
	ServerURL                  string
	ClientID                   string
	ClientSecret               string
	OmitClientSecretFromRecord bool
	Issuer                     string
	Scopes                     []string
}

func oauth2TokenToSet(token *oauth2.Token, options *oauthTokenSetOptions) *OAuthTokenSet {
	if token == nil || options == nil {
		return nil
	}
	tokens := &OAuthTokenSet{
		ServerName:   strings.TrimSpace(options.ServerName),
		ServerURL:    strings.TrimSpace(options.ServerURL),
		ClientID:     strings.TrimSpace(options.ClientID),
		ClientSecret: strings.TrimSpace(options.ClientSecret),
		Issuer:       strings.TrimSpace(options.Issuer),
		AccessToken:  strings.TrimSpace(token.AccessToken),
		RefreshToken: strings.TrimSpace(token.RefreshToken),
		Scopes:       scopesFromOAuth2Token(token, options.Scopes),
	}
	if options.OmitClientSecretFromRecord {
		tokens.ClientSecret = ""
	}
	if !token.Expiry.IsZero() {
		expiresAt := token.Expiry.UnixMilli()
		tokens.ExpiresAtMillis = &expiresAt
	}
	// Rust keeps the full token response, so an enterprise OIDC identity
	// assertion (id_token) must survive the exchange for later validation.
	if idToken, ok := token.Extra("id_token").(string); ok {
		tokens.IDToken = strings.TrimSpace(idToken)
	}
	return tokens
}

func scopesFromOAuth2Token(token *oauth2.Token, fallback []string) []string {
	if token == nil {
		return normalizeMCPOAuthScopes(fallback)
	}
	if raw := token.Extra("scope"); raw != nil {
		switch value := raw.(type) {
		case string:
			if scopes := normalizeMCPOAuthScopes(strings.Fields(value)); len(scopes) > 0 {
				return scopes
			}
		case []string:
			if scopes := normalizeMCPOAuthScopes(value); len(scopes) > 0 {
				return scopes
			}
		case []any:
			values := make([]string, 0, len(value))
			for _, item := range value {
				if text, ok := item.(string); ok {
					values = append(values, text)
				}
			}
			if scopes := normalizeMCPOAuthScopes(values); len(scopes) > 0 {
				return scopes
			}
		}
	}
	return normalizeMCPOAuthScopes(fallback)
}

func oauth2Context(ctx context.Context, client *http.Client) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		return ctx
	}
	return context.WithValue(ctx, oauth2.HTTPClient, client)
}
