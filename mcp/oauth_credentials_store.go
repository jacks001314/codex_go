package mcp

import (
	"errors"
	"strings"

	"codex_go/keyring"
)

// OAuthCredentialsStoreMode mirrors Rust
// codex_config::types::OAuthCredentialsStoreMode for `mcp_oauth_credentials_store`.
type OAuthCredentialsStoreMode string

const (
	// OAuthCredentialsStoreAuto is Rust's default: prefer the keyring and fall
	// back to the credentials file when keyring storage is unavailable.
	OAuthCredentialsStoreAuto OAuthCredentialsStoreMode = "auto"
	// OAuthCredentialsStoreFile stores credentials in
	// CODEX_HOME/.credentials.json.
	OAuthCredentialsStoreFile OAuthCredentialsStoreMode = "file"
	// OAuthCredentialsStoreKeyring requires keyring storage and fails when it is
	// unavailable (Rust: "Keyring when available, otherwise fail").
	OAuthCredentialsStoreKeyring OAuthCredentialsStoreMode = "keyring"
	// OAuthCredentialsStoreDisabled skips local MCP OAuth credential reads,
	// writes, deletes, and login so the host can supply authentication itself
	// (Rust #65700).
	OAuthCredentialsStoreDisabled OAuthCredentialsStoreMode = "disabled"
)

// MCPOAuthStorageDisabledError is the refusal Rust #65700 reports when a local
// login or token save is attempted while `mcp_oauth_credentials_store` is
// "disabled".
const MCPOAuthStorageDisabledError = "local MCP OAuth credential storage is disabled by `mcp_oauth_credentials_store`"

// EnsureOAuthStorageEnabled rejects local MCP OAuth login before discovery,
// callback setup, or credential access (Rust ensure_oauth_storage_enabled).
func EnsureOAuthStorageEnabled(mode OAuthCredentialsStoreMode) error {
	if mode == OAuthCredentialsStoreDisabled {
		return errors.New(MCPOAuthStorageDisabledError)
	}
	return nil
}

// OAuthStorageEnabled reports whether the mode permits local credential
// storage. Rust converts the configured enum into EnabledStoreMode once, and
// every read, write, delete, and login path then requires it.
func OAuthStorageEnabled(mode OAuthCredentialsStoreMode) bool {
	return mode != OAuthCredentialsStoreDisabled
}

// ParseOAuthCredentialsStoreMode parses a configured mode, mirroring Rust's
// serde enum: an unrecognized value is invalid.
func ParseOAuthCredentialsStoreMode(value string) (OAuthCredentialsStoreMode, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", string(OAuthCredentialsStoreAuto):
		return OAuthCredentialsStoreAuto, true
	case string(OAuthCredentialsStoreFile):
		return OAuthCredentialsStoreFile, true
	case string(OAuthCredentialsStoreKeyring):
		return OAuthCredentialsStoreKeyring, true
	case string(OAuthCredentialsStoreDisabled):
		return OAuthCredentialsStoreDisabled, true
	default:
		return "", false
	}
}

// MCPOAuthKeyringAvailable reports whether an OS keyring backend is available
// for MCP OAuth credentials. It is a var so tests can pin the unavailable
// behavior deterministically.
var MCPOAuthKeyringAvailable = keyring.Available()

// MCPOAuthKeyringUnavailableError reports that keyring credential storage was
// requested but no keyring backend is available.
const MCPOAuthKeyringUnavailableError = "MCP OAuth keyring storage is unavailable; set mcp_oauth_credentials_store = \"file\" or \"auto\""

// runtimeOAuthCredentialsStoreMode reads the global
// `mcp_oauth_credentials_store` value; an invalid mode falls back to auto here
// and is rejected during config load (Rust's enum deserialization).
func runtimeOAuthCredentialsStoreMode(values map[string]any) OAuthCredentialsStoreMode {
	if values == nil {
		return OAuthCredentialsStoreAuto
	}
	for _, key := range []string{"mcp_oauth_credentials_store", "mcpOauthCredentialsStore"} {
		raw, ok := values[key].(string)
		if !ok {
			continue
		}
		if mode, valid := ParseOAuthCredentialsStoreMode(raw); valid {
			return mode
		}
	}
	return OAuthCredentialsStoreAuto
}
