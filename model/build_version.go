package model

import (
	"net/http"
	"os"
	"strings"

	"codex_go/runtimeauth"
)

// buildVersion is stamped into release binaries through -ldflags, matching
// doctor/appserver/mcp. It is the value the version header carries for
// first-party OpenAI destinations (Rust env!("CARGO_PKG_VERSION") in
// model-provider/src/provider.rs).
var buildVersion = "0.0.0"

// VersionHeaderName is the header OpenAI endpoints inspect to identify the
// client build that issued a request.
const VersionHeaderName = "version"

// CodexBuildVersion reports the packaged CLI version for request headers.
func CodexBuildVersion() string {
	if value := strings.TrimSpace(os.Getenv("CODEX_GO_VERSION")); value != "" {
		return value
	}
	if value := strings.TrimSpace(buildVersion); value != "" {
		return value
	}
	return "0.0.0"
}

// applyOpenAIRequestVersionHeader mirrors Rust
// ConfiguredModelProvider::request_provider_and_auth: a request to a first-party
// OpenAI destination carries the build version, replacing a stale configured
// value, while other destinations keep their configured headers.
func applyOpenAIRequestVersionHeader(provider *APIProvider) {
	if provider == nil || !runtimeauth.IsOpenAIAPIURL(provider.BaseURL) {
		return
	}
	if provider.Headers == nil {
		provider.Headers = http.Header{}
	}
	provider.Headers.Set(VersionHeaderName, CodexBuildVersion())
}
