package plugin

import "strings"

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
