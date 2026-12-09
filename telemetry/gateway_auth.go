package telemetry

// Binds OTLP/HTTP exports to one managed gateway signal endpoint.
//
// Rust parity: codex-otel/src/network_policy.rs GatewayAuth / GatewayTokenProvider
// and codex-otel/src/otlp.rs build_async_http_client (#66513).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"codex_go/model"
)

// GatewayTokenProvider resolves a saved login, or refreshes exactly the
// credential rejected by a 401. Implementations must never start an interactive
// login from a background export.
type GatewayTokenProvider interface {
	// AccessToken returns the gateway access token. An empty rejected value asks
	// for the saved login; a non-empty one asks to refresh exactly that token.
	AccessToken(ctx context.Context, rejected string) (string, error)
}

// GatewayAuth binds credentials to one complete, administrator-selected signal
// endpoint (Rust GatewayAuth).
type GatewayAuth struct {
	Endpoint string
	Delivery model.GatewayOAuthDelivery
	Session  GatewayTokenProvider
}

// gatewayCredentialHeader encodes only the gateway credential; the caller owns
// the destination and every other header (Rust GatewayOAuthDelivery::header).
func gatewayCredentialHeader(delivery model.GatewayOAuthDelivery, token string) (string, string, error) {
	if token == "" {
		return "", "", errors.New("gateway access token is empty")
	}
	effective := delivery.Effective()
	var name, value string
	switch effective.Kind {
	case "header":
		name = effective.Name
		value = effective.HeaderScheme() + " " + token
	case "cookie":
		name = "Cookie"
		value = effective.Name + "=" + token
	default:
		return "", "", errors.New("invalid gateway header")
	}
	if !httpguts.ValidHeaderFieldName(name) {
		return "", "", errors.New("invalid gateway header")
	}
	if !httpguts.ValidHeaderFieldValue(value) {
		return "", "", errors.New("invalid gateway OAuth token header")
	}
	return name, value, nil
}

// gatewayAuthTransport mirrors GatewayAuth::send: it checks the actual request
// destination, replaces every collector credential with the gateway one, and
// replays the identical batch once after an HTTP 401.
type gatewayAuthTransport struct {
	auth *GatewayAuth
	next http.RoundTripper
}

var (
	errGatewayDestination = errors.New("unexpected gateway OTLP destination or credentials")
	errGatewayRedirect    = errors.New("unexpected OTLP redirect")
)

func (t *gatewayAuthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if t == nil || t.auth == nil {
		return t.next.RoundTrip(request)
	}
	auth := t.auth
	if request == nil || request.URL == nil {
		return nil, errGatewayDestination
	}
	delivery := auth.Delivery.Effective()
	if delivery.Kind != "header" {
		return nil, errors.New("OTLP gateway export requires OAuth header delivery")
	}
	name := delivery.Name
	// Check the actual SDK request, including any environment overrides, before
	// looking up a credential. Redirects are disabled in the client.
	if request.URL.String() != auth.Endpoint ||
		request.Header.Get(name) != "" ||
		request.Header.Get("Authorization") != "" ||
		request.Header.Get("Host") != "" ||
		(request.Host != "" && request.Host != request.URL.Host) {
		return nil, errGatewayDestination
	}
	// The OTLP SDK can add collector credentials from the environment. Keep only
	// the headers that describe the encoded batch on both attempts.
	kept := make(http.Header, 2)
	for _, header := range []string{"Content-Type", "Content-Encoding"} {
		if values := request.Header.Values(header); len(values) > 0 {
			kept[header] = values
		}
	}
	payload, err := readGatewayRequestBody(request)
	if err != nil {
		return nil, err
	}
	build := func(token string) (*http.Request, error) {
		headerName, headerValue, err := gatewayCredentialHeader(delivery, token)
		if err != nil {
			return nil, err
		}
		replay := request.Clone(request.Context())
		replay.Header = kept.Clone()
		replay.Header.Set(headerName, headerValue)
		replay.Body = io.NopCloser(bytes.NewReader(payload))
		replay.ContentLength = int64(len(payload))
		replay.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(payload)), nil
		}
		return replay, nil
	}
	token, err := auth.Session.AccessToken(request.Context(), "")
	if err != nil {
		return nil, fmt.Errorf("no usable gateway OAuth login for OTLP: %w", err)
	}
	first, err := build(token)
	if err != nil {
		return nil, err
	}
	response, err := t.next.RoundTrip(first)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusUnauthorized {
		return rejectGatewayRedirect(response)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()

	fresh, err := auth.Session.AccessToken(request.Context(), token)
	if err != nil {
		return nil, fmt.Errorf("gateway OAuth refresh failed for OTLP: %w", err)
	}
	second, err := build(fresh)
	if err != nil {
		return nil, err
	}
	response, err = t.next.RoundTrip(second)
	if err != nil {
		return nil, err
	}
	return rejectGatewayRedirect(response)
}

// rejectGatewayRedirect mirrors the client's post-send check: a redirect is a
// failure, never a new destination for the bound credential.
func rejectGatewayRedirect(response *http.Response) (*http.Response, error) {
	if response == nil || response.StatusCode < 300 || response.StatusCode >= 400 {
		return response, nil
	}
	if response.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		_ = response.Body.Close()
	}
	return nil, errGatewayRedirect
}

func readGatewayRequestBody(request *http.Request) ([]byte, error) {
	if request.Body == nil {
		return nil, nil
	}
	defer func() { _ = request.Body.Close() }()
	payload, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	return payload, nil
}

// buildGatewayOTLPHTTPClient builds the OTLP/HTTP client for a gateway signal:
// redirects are refused and every request carries the bound gateway credential.
func buildGatewayOTLPHTTPClient(tlsOptions *OTLPHTTPTLSConfig, timeout time.Duration, auth *GatewayAuth) (HTTPDoer, bool, error) {
	client, requireHTTPS, err := buildOTLPHTTPClientWithRedirects(tlsOptions, timeout, false)
	if err != nil {
		return nil, false, err
	}
	httpClient, ok := client.(*http.Client)
	if !ok {
		return nil, false, errors.New("gateway OTLP exports require an HTTP client")
	}
	httpClient.Transport = &gatewayAuthTransport{auth: auth, next: httpClient.Transport}
	return httpClient, requireHTTPS, nil
}

// gatewayHeadersHelperConflict mirrors otlp.rs: the gateway credential replaces
// collector credentials instead of composing with them.
func gatewayHeadersHelperConflict(auth *GatewayAuth) error {
	if auth == nil {
		return nil
	}
	if strings.TrimSpace(auth.Endpoint) == "" {
		return errors.New("OTLP gateway export requires a signal endpoint")
	}
	if auth.Session == nil {
		return errors.New("OTLP gateway export requires an OAuth session")
	}
	return nil
}
