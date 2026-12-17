package plugin

import (
	"log/slog"
	"strings"

	"codex_go/metrics"
)

// RemoteBundleArchiveVerificationErrorType is the install error type Rust
// reports when a remote bundle fails archive verification (#65330).
const RemoteBundleArchiveVerificationErrorType = "remote_bundle_archive_verification"

// PluginInstallTelemetry mirrors Rust's plugin-archive-verification
// `install_telemetry` module (#65330): the archive-specific fields flattened
// into plugin install and install-failed events.
type PluginInstallTelemetry struct {
	// ArchiveVerification is "verified" or "not_required" for a successful
	// remote install, and empty when the install never touched an archive.
	ArchiveVerification string
	// PluginReleaseID attributes a verification failure to one release.
	PluginReleaseID string
	PluginScope     string
	FailureReason   string
}

// RemoteBundleDownloadFailure describes an error before archive verification.
type RemoteBundleDownloadFailure struct {
	MissingURL bool
	Reason     string
	Scope      string
	ReleaseID  string
	Cause      error
}

func (e *RemoteBundleDownloadFailure) Error() string { return e.Cause.Error() }
func (e *RemoteBundleDownloadFailure) Unwrap() error { return e.Cause }

func NormalizeBundleDownloadError(code string) string {
	switch code {
	case "unsigned_blocked", "signature_rejected", "invalid_metadata", "url_unavailable":
		return code
	default:
		return ""
	}
}

func NewRemoteBundleDownloadFailure(cause error, missingURL bool, reason, scope, releaseID string) *RemoteBundleDownloadFailure {
	switch strings.ToUpper(strings.TrimSpace(scope)) {
	case RemoteCatalogScopeGlobal:
		scope = "marketplace"
	case RemoteCatalogScopeWorkspace:
		scope = "workspace"
	case RemoteCatalogScopeUser:
		scope = "user"
	default:
		scope = ""
	}
	if len(releaseID) > 512 || strings.ContainsAny(releaseID, "\r\n\x00") {
		releaseID = ""
	}
	code := "download_error"
	if missingURL {
		reason = NormalizeBundleDownloadError(reason)
		code = reason
		if code == "" {
			code = "unknown"
		}
	} else {
		reason = ""
	}
	const event = "codex.plugins.archive_download_failed"
	metrics.Counter(event, 1, map[string]string{"plugin_scope": scope, "failure_reason": code})
	slog.Info(event, "plugin_scope", scope, "failure_reason", code, "plugin_release_id", releaseID)
	return &RemoteBundleDownloadFailure{MissingURL: missingURL, Reason: reason, Scope: scope, ReleaseID: releaseID, Cause: cause}
}

// PluginInstallTelemetryInstalled reports the verification outcome of a
// successful remote install.
func PluginInstallTelemetryInstalled(verification PluginArchiveVerification) PluginInstallTelemetry {
	return PluginInstallTelemetry{ArchiveVerification: string(verification)}
}

// PluginInstallTelemetryArchiveFailed classifies a failed archive verification:
// the bounded failure code becomes the sub-error type, and the release id is
// carried when the bundle metadata supplied one.
func PluginInstallTelemetryArchiveFailed(failureCode string, releaseID string) (string, string, PluginInstallTelemetry) {
	return RemoteBundleArchiveVerificationErrorType, strings.TrimSpace(failureCode), PluginInstallTelemetry{
		PluginReleaseID: strings.TrimSpace(releaseID),
	}
}

// RemotePluginIDForTelemetry prefers the catalog plugin id for bundle events and
// falls back to the requested id (Rust `PluginInstallTelemetry::remote_plugin_id`).
func RemotePluginIDForTelemetry(requested string, catalog string) string {
	if catalog = strings.TrimSpace(catalog); catalog != "" {
		return catalog
	}
	return strings.TrimSpace(requested)
}
