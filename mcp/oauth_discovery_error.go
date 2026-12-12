package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// mcpOAuthDiscoveryDiagnosticPrefix is the prefix rmcp-client puts in front of
// every redacted discovery failure (Rust #67359).
const mcpOAuthDiscoveryDiagnosticPrefix = "OAuth metadata discovery failed: "

// mcpOAuthDiscoveryInputError marks a discovery input this client refuses, such
// as a configured URL that is not http(s). Its message only repeats the URL the
// caller supplied, so it survives redaction unchanged.
type mcpOAuthDiscoveryInputError struct{ message string }

func (e *mcpOAuthDiscoveryInputError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

// mcpOAuthDiscoveryIssuerMismatchError reports published authorization metadata
// whose issuer does not match the document it was fetched from. Both issuers are
// server-supplied URLs, so the message stays fixed (Rust reports the same
// `Authorization server issuer mismatch` text).
type mcpOAuthDiscoveryIssuerMismatchError struct{}

func (*mcpOAuthDiscoveryIssuerMismatchError) Error() string {
	return "Authorization server issuer mismatch"
}

// mcpOAuthDiscoveryDiagnosticError replaces a discovery failure that would
// otherwise carry a server-supplied URL. A cause is only kept when it is a
// context sentinel, whose text is URL-free and whose identity shutdown paths
// match on.
type mcpOAuthDiscoveryDiagnosticError struct {
	reason string
	cause  error
}

func (e *mcpOAuthDiscoveryDiagnosticError) Error() string {
	if e == nil {
		return ""
	}
	return mcpOAuthDiscoveryDiagnosticPrefix + e.reason
}

func (e *mcpOAuthDiscoveryDiagnosticError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func newMCPOAuthDiscoveryDiagnostic(reason string, cause error) error {
	return &mcpOAuthDiscoveryDiagnosticError{reason: reason, cause: cause}
}

// mcpOAuthDiscoveryError ports rmcp-client's `login_discovery_error` (Rust
// #67359). The CLI and the auth-status logs print the whole error chain, so a
// discovery failure must never repeat a URL the server supplied: metadata
// pointers, protected-resource documents and `authorization_servers` entries are
// all server-controlled and may be signed. Each failure therefore becomes a
// fixed diagnostic that keeps only a status code, a redirect verdict, or the
// error's own type.
func mcpOAuthDiscoveryError(err error) error {
	if err == nil {
		return nil
	}
	// Redaction runs at every exported entry point, so an error that already
	// carries a diagnostic must not be rewritten again.
	var diagnostic *mcpOAuthDiscoveryDiagnosticError
	if errors.As(err, &diagnostic) {
		return err
	}
	// A metadata document that parsed but was refused by the issuer/origin
	// binding rules already carries a fixed, URL-free message, and the
	// interactive hand-off treats it as fatal by type.
	var rejection *mcpOAuthIssuerBindingRejection
	if errors.As(err, &rejection) {
		return err
	}
	var issuerMismatch *mcpOAuthDiscoveryIssuerMismatchError
	if errors.As(err, &issuerMismatch) {
		return err
	}
	var input *mcpOAuthDiscoveryInputError
	if errors.As(err, &input) {
		return err
	}
	var statusErr *mcpOAuthMetadataHTTPStatusError
	if errors.As(err, &statusErr) {
		status := strings.TrimSpace(statusErr.Status)
		if status == "" && statusErr.StatusCode != 0 {
			status = fmt.Sprintf("%d", statusErr.StatusCode)
		}
		if status == "" {
			return newMCPOAuthDiscoveryDiagnostic("HTTP transport error", nil)
		}
		return newMCPOAuthDiscoveryDiagnostic("HTTP "+status, nil)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return newMCPOAuthDiscoveryDiagnostic("request timed out", context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return newMCPOAuthDiscoveryDiagnostic("request canceled", context.Canceled)
	case errors.Is(err, errMCPOAuthDiscoveryCrossOriginRedirect):
		return newMCPOAuthDiscoveryDiagnostic("cross-origin redirect rejected", nil)
	case mcpOAuthDiscoveryRedirectLimitExceeded(err):
		return newMCPOAuthDiscoveryDiagnostic("redirect limit exceeded", nil)
	}
	return newMCPOAuthDiscoveryDiagnostic("HTTP transport error", nil)
}

// mcpOAuthDiscoveryRedirectLimitExceeded reports net/http's bounded redirect
// failure, which arrives wrapped with the redirecting URL.
func mcpOAuthDiscoveryRedirectLimitExceeded(err error) bool {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) || urlErr.Err == nil {
		return false
	}
	detail := urlErr.Err.Error()
	return strings.HasPrefix(detail, "stopped after ") && strings.HasSuffix(detail, " redirects")
}
