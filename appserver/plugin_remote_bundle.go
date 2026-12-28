package appserver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"codex_go/plugin"
)

const (
	remotePluginBundleMaxDownloadBytes  int64 = 50 * 1024 * 1024
	remotePluginBundleMaxExtractedBytes int64 = 250 * 1024 * 1024
	remotePluginInstallMetadataFilename       = ".codex-remote-plugin-install.json"
)

// remotePluginArchiveSigningContext carries what the archive signing-key
// request needs: the authenticated Plugin Service base URL and the resolved
// request headers (Rust #63487 RemotePluginArchiveDownload::verify).
type remotePluginArchiveSigningContext struct {
	ServiceBaseURL string
	Headers        http.Header
	ReleaseID      string
	Scope          string
}

func ensureRemoteInstalledPluginCache(ctx context.Context, client interface {
	Do(*http.Request) (*http.Response, error)
}, codexHome string, marketplaceName string, candidate remoteInstalledPlugin, signing remotePluginArchiveSigningContext) (string, error) {
	return ensureRemoteInstalledPluginCacheWithKeys(ctx, client, codexHome, marketplaceName, candidate, signing, nil)
}

// ensureRemoteInstalledPluginCacheWithKeys carries the owner's signing-key
// cache so one materialization pass reuses a listing across its plugins
// (Rust #63490/#63491).
func ensureRemoteInstalledPluginCacheWithKeys(ctx context.Context, client interface {
	Do(*http.Request) (*http.Response, error)
}, codexHome string, marketplaceName string, candidate remoteInstalledPlugin, signing remotePluginArchiveSigningContext, signingKeys *plugin.SigningKeyCache) (string, error) {
	unlock := lockRemotePluginCache(codexHome)
	defer unlock()
	name := strings.TrimSpace(candidate.Name)
	pluginBase := filepath.Join(codexHome, "plugins", "cache", marketplaceName, name)
	activeRoot := activeRemotePluginRoot(pluginBase)
	if len(strings.TrimSpace(candidate.ID)) > plugin.MaxRemotePluginIDBytes {
		return activeRoot, fmt.Errorf("remote plugin ID exceeds its byte limit")
	}
	version := ""
	if candidate.Release.Version != nil {
		version = strings.TrimSpace(*candidate.Release.Version)
	}
	if version != "" && filepath.Base(activeRoot) == version {
		if err := validateCachedRemotePluginRoot(activeRoot, name); err != nil {
			return "", err
		}
		// Rust #61865: a same-version cache counts only when its install receipt
		// proves ownership. Receipts written before this check are migrated in
		// place; a conflicting or unreadable receipt forces a fresh download so
		// a failed replacement keeps the original receipt.
		switch persisted, err := readRemotePluginInstallMetadata(pluginBase); {
		case err == nil && persisted == strings.TrimSpace(candidate.ID):
			return activeRoot, nil
		case err == nil && persisted == "":
			if err := writeRemotePluginInstallMetadata(pluginBase, candidate.ID); err != nil {
				return activeRoot, err
			}
			return activeRoot, nil
		}
	}
	if version == "" || candidate.Release.BundleDownloadURL == nil || strings.TrimSpace(*candidate.Release.BundleDownloadURL) == "" {
		if activeRoot == "" {
			if version != "" {
				return "", plugin.NewRemoteBundleDownloadFailure(fmt.Errorf("remote plugin %q did not provide a bundle download URL", name), true, candidate.Release.BundleDownloadError, candidate.Scope, candidate.Release.ReleaseID)
			}
			return "", nil
		}
		if err := validateCachedRemotePluginRoot(activeRoot, name); err != nil {
			return "", err
		}
		return activeRoot, nil
	}
	if err := validateRemotePluginPathSegment(name); err != nil {
		return activeRoot, err
	}
	if err := validateRemotePluginPathSegment(marketplaceName); err != nil {
		return activeRoot, err
	}
	if err := validateRemotePluginVersion(version); err != nil {
		return activeRoot, err
	}
	bundleURL := strings.TrimSpace(*candidate.Release.BundleDownloadURL)
	if err := validateRemotePluginBundleURL(bundleURL); err != nil {
		return activeRoot, plugin.NewRemoteBundleDownloadFailure(err, false, "", candidate.Scope, candidate.Release.ReleaseID)
	}
	bundle, err := downloadRemotePluginBundle(ctx, client, bundleURL)
	if err != nil {
		return activeRoot, plugin.NewRemoteBundleDownloadFailure(err, false, "", candidate.Scope, candidate.Release.ReleaseID)
	}
	if err := verifyRemotePluginArchiveBundle(ctx, client, signing, signingKeys, candidate.Release.Signing, bundle); err != nil {
		return activeRoot, err
	}
	installedRoot, err := installRemotePluginBundle(codexHome, marketplaceName, name, version, candidate.ID, candidate.Release.AppManifest, bundle)
	if err != nil {
		return activeRoot, err
	}
	return installedRoot, nil
}

// verifyRemotePluginArchiveBundle checks a downloaded archive before its bytes
// reach extraction (Rust #63487/#63489). A release without signing metadata
// keeps the legacy path; metadata that exists must verify against the
// authenticated Plugin Service release key.
func verifyRemotePluginArchiveBundle(ctx context.Context, client interface {
	Do(*http.Request) (*http.Response, error)
}, signing remotePluginArchiveSigningContext, signingKeys *plugin.SigningKeyCache, raw json.RawMessage, archive []byte) error {
	err := verifyRemotePluginArchiveBundleWithTelemetry(ctx, client, signing, signingKeys, raw, archive, "", "")
	if typed, ok := err.(*plugin.PluginArchiveVerificationError); ok && typed != nil {
		typed.SetContext(signing.ReleaseID, signing.Scope)
	}
	return err
}

func verifyRemotePluginArchiveBundleWithTelemetry(ctx context.Context, client interface {
	Do(*http.Request) (*http.Response, error)
}, signing remotePluginArchiveSigningContext, signingKeys *plugin.SigningKeyCache, raw json.RawMessage, archive []byte, releaseID, scope string) error {
	classify := func(err error) error {
		if typed, ok := err.(*plugin.PluginArchiveVerificationError); ok && typed != nil {
			typed.SetContext(releaseID, scope)
		}
		return err
	}
	metadata := plugin.ParsePluginArchiveSigning(raw)
	if !metadata.Present && !metadata.Malformed {
		return nil
	}
	if metadata.Malformed {
		return classify(pluginArchiveVerificationError(plugin.PluginArchiveMalformedMetadataCode))
	}
	baseURL := strings.TrimRight(strings.TrimSpace(signing.ServiceBaseURL), "/")
	if baseURL == "" {
		return classify(pluginArchiveVerificationError(plugin.PluginArchiveSigningKeysUnavailableCode))
	}
	var keys []plugin.PluginArchiveSigningKey
	if signingKeys != nil {
		// Rust #63490: reuse the Plugin Service listing for this endpoint and
		// credential scope instead of fetching the keys for every archive.
		key, err := signingKeys.LookupPluginArchiveSigningKey(ctx, plugin.HTTPDoer(client), baseURL, signing.Headers, metadata.KeyID)
		if err != nil {
			return classify(wrapPluginArchiveVerificationFailure(err))
		}
		keys = []plugin.PluginArchiveSigningKey{key}
	} else {
		fetched, err := plugin.FetchPluginArchiveSigningKeys(ctx, plugin.HTTPDoer(client), baseURL+plugin.PluginArchiveSigningKeysPath, signing.Headers)
		if err != nil {
			return classify(wrapPluginArchiveVerificationFailure(err))
		}
		keys = fetched
	}
	if _, _, err := plugin.VerifyPluginArchive(archive, metadata, keys); err != nil {
		return classify(wrapPluginArchiveVerificationFailure(err))
	}
	return nil
}

// pluginArchiveVerificationError reports one bounded failure category so the
// install error never carries signature or key material.
func attachRemotePluginArchiveVerificationContext(err error, releaseID, scope string) error {
	var typed *plugin.PluginArchiveVerificationError
	if errors.As(err, &typed) {
		typed.SetContext(releaseID, scope)
	}
	return err
}

func pluginArchiveVerificationError(code string) error {
	return wrapPluginArchiveVerificationFailure(plugin.PluginArchivePreparationFailure(code))
}

func wrapPluginArchiveVerificationFailure(err error) error {
	return fmt.Errorf("plugin archive verification failed: %s (%w)", plugin.PluginArchiveFailureCode(err), err)
}

func activeRemotePluginRoot(pluginBase string) string {
	entries, err := os.ReadDir(pluginBase)
	if err != nil {
		return ""
	}
	versions := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || validateRemotePluginVersion(entry.Name()) != nil {
			continue
		}
		versions = append(versions, entry.Name())
	}
	if len(versions) == 0 {
		return ""
	}
	for _, version := range versions {
		if version == "local" {
			return filepath.Join(pluginBase, version)
		}
	}
	sort.SliceStable(versions, func(i int, j int) bool {
		return compareRemotePluginVersions(versions[i], versions[j]) < 0
	})
	return filepath.Join(pluginBase, versions[len(versions)-1])
}

func validateCachedRemotePluginRoot(root string, expectedName string) error {
	if strings.TrimSpace(root) == "" {
		return fmt.Errorf("remote plugin cache root is empty")
	}
	contents, err := os.ReadFile(filepath.Join(root, ".codex-plugin", "plugin.json"))
	if err != nil {
		return fmt.Errorf("remote plugin cache is missing plugin.json: %w", err)
	}
	var manifest struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(contents, &manifest); err != nil {
		return fmt.Errorf("remote plugin cache has invalid plugin.json: %w", err)
	}
	if strings.TrimSpace(manifest.Name) != expectedName {
		return fmt.Errorf("plugin.json name %q does not match remote plugin name %q", manifest.Name, expectedName)
	}
	return nil
}

func compareRemotePluginVersions(left string, right string) int {
	leftVersion, leftOK := parseRemoteSemver(left)
	rightVersion, rightOK := parseRemoteSemver(right)
	if !leftOK || !rightOK {
		return strings.Compare(left, right)
	}
	for index := range leftVersion.core {
		if leftVersion.core[index] < rightVersion.core[index] {
			return -1
		}
		if leftVersion.core[index] > rightVersion.core[index] {
			return 1
		}
	}
	if len(leftVersion.pre) == 0 && len(rightVersion.pre) != 0 {
		return 1
	}
	if len(leftVersion.pre) != 0 && len(rightVersion.pre) == 0 {
		return -1
	}
	for index := 0; index < len(leftVersion.pre) && index < len(rightVersion.pre); index++ {
		leftPart, rightPart := leftVersion.pre[index], rightVersion.pre[index]
		leftNumber, leftNumeric := parseRemoteSemverNumber(leftPart)
		rightNumber, rightNumeric := parseRemoteSemverNumber(rightPart)
		switch {
		case leftNumeric && rightNumeric && leftNumber != rightNumber:
			if leftNumber < rightNumber {
				return -1
			}
			return 1
		case leftNumeric != rightNumeric:
			if leftNumeric {
				return -1
			}
			return 1
		case leftPart != rightPart:
			return strings.Compare(leftPart, rightPart)
		}
	}
	if len(leftVersion.pre) < len(rightVersion.pre) {
		return -1
	}
	if len(leftVersion.pre) > len(rightVersion.pre) {
		return 1
	}
	return 0
}

type remoteSemver struct {
	core [3]uint64
	pre  []string
}

func parseRemoteSemver(value string) (remoteSemver, bool) {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "v") {
		return remoteSemver{}, false
	}
	value = strings.SplitN(value, "+", 2)[0]
	parts := strings.SplitN(value, "-", 2)
	coreParts := strings.Split(parts[0], ".")
	if len(coreParts) != 3 {
		return remoteSemver{}, false
	}
	var parsed remoteSemver
	for index, part := range coreParts {
		number, ok := parseRemoteSemverNumber(part)
		if !ok || len(part) > 1 && part[0] == '0' {
			return remoteSemver{}, false
		}
		parsed.core[index] = number
	}
	if len(parts) == 2 {
		if parts[1] == "" {
			return remoteSemver{}, false
		}
		parsed.pre = strings.Split(parts[1], ".")
		for _, identifier := range parsed.pre {
			if identifier == "" {
				return remoteSemver{}, false
			}
			for _, character := range identifier {
				if character != '-' && (character < '0' || character > '9') && (character < 'A' || character > 'Z') && (character < 'a' || character > 'z') {
					return remoteSemver{}, false
				}
			}
			if _, numeric := parseRemoteSemverNumber(identifier); numeric && len(identifier) > 1 && identifier[0] == '0' {
				return remoteSemver{}, false
			}
		}
	}
	return parsed, true
}

func parseRemoteSemverNumber(value string) (uint64, bool) {
	if value == "" {
		return 0, false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return 0, false
		}
	}
	number, err := strconv.ParseUint(value, 10, 64)
	return number, err == nil
}

func validateRemotePluginPathSegment(value string) error {
	value = strings.TrimSpace(value)
	if value == "" || value == "." || value == ".." || filepath.Base(value) != value || strings.ContainsAny(value, `/\\`) {
		return fmt.Errorf("invalid remote plugin path segment %q", value)
	}
	return nil
}

func validateRemotePluginVersion(version string) error {
	if err := validateRemotePluginPathSegment(version); err != nil {
		return err
	}
	return nil
}

func validateRemotePluginBundleURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("invalid remote plugin bundle URL: %s", remotePluginBundleURLParseReason(err))
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if parsed.Scheme == "http" && os.Getenv("CODEX_TEST_ALLOW_HTTP_REMOTE_PLUGIN_BUNDLE_DOWNLOADS") == "1" && isLoopbackBundleHost(parsed.Hostname()) {
		return nil
	}
	return fmt.Errorf("unsupported remote plugin bundle URL scheme %q", parsed.Scheme)
}

// remotePluginBundleURLHost keeps only the host of a bundle download URL.
// Rust #58165 treats the URL as a secret because its query string can carry a
// signature token, so diagnostics name the host instead of the full URL.
func remotePluginBundleURLHost(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return "unknown-host"
	}
	return parsed.Hostname()
}

// remotePluginBundleURLParseReason strips the echoed input from a net/url or
// net/http error. Both types embed the failing URL in their text, which would
// leak the signature token (Rust #58165 keeps only the parse error).
func remotePluginBundleURLParseReason(err error) string {
	if err == nil {
		return "missing host"
	}
	return sanitizedRemotePluginBundleCause(err).Error()
}

// sanitizedRemotePluginBundleCause unwraps the URL-carrying layers of an
// http.Client or url.Parse error down to the transport or parse cause.
func sanitizedRemotePluginBundleCause(err error) error {
	for {
		urlErr, ok := err.(*url.Error)
		if !ok || urlErr.Err == nil {
			return err
		}
		err = urlErr.Err
	}
}

// sanitizedRemotePluginBundleError drops the request URL from an error's text
// while preserving its cause chain for errors.Is and errors.As.
type sanitizedRemotePluginBundleError struct {
	cause   error
	message string
}

func (e *sanitizedRemotePluginBundleError) Error() string { return e.message }

func (e *sanitizedRemotePluginBundleError) Unwrap() error { return e.cause }

func sanitizeRemotePluginBundleError(err error) error {
	if err == nil {
		return nil
	}
	sanitized := sanitizedRemotePluginBundleCause(err)
	if sanitized == err {
		return err
	}
	return &sanitizedRemotePluginBundleError{cause: err, message: sanitized.Error()}
}

func isLoopbackBundleHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	return net.ParseIP(host).IsLoopback()
}

func downloadRemotePluginBundle(ctx context.Context, client interface {
	Do(*http.Request) (*http.Response, error)
}, bundleURL string) ([]byte, error) {
	host := remotePluginBundleURLHost(bundleURL)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, bundleURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create remote plugin bundle download request: %s", remotePluginBundleURLParseReason(err))
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("failed to send remote plugin bundle download request to %s: %w", host, sanitizeRemotePluginBundleError(err))
	}
	defer response.Body.Close()
	if response.Request != nil && response.Request.URL != nil {
		if finalHost := response.Request.URL.Hostname(); finalHost != "" {
			host = finalHost
		}
		if err := validateRemotePluginBundleURL(response.Request.URL.String()); err != nil {
			return nil, fmt.Errorf("remote plugin bundle download from %s resolved to unsupported URL scheme %q", host, response.Request.URL.Scheme)
		}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 8*1024))
		return nil, fmt.Errorf("remote plugin bundle download from %s failed with status %d: %s", host, response.StatusCode, strings.TrimSpace(string(body)))
	}
	if response.ContentLength > remotePluginBundleMaxDownloadBytes {
		return nil, fmt.Errorf("remote plugin bundle download from %s exceeded maximum download size", host)
	}
	contents, err := io.ReadAll(io.LimitReader(response.Body, remotePluginBundleMaxDownloadBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(contents)) > remotePluginBundleMaxDownloadBytes {
		return nil, fmt.Errorf("remote plugin bundle download from %s exceeded maximum download size", host)
	}
	return contents, nil
}

func installRemotePluginBundle(codexHome string, marketplaceName string, pluginName string, version string, remotePluginID string, appManifest json.RawMessage, bundle []byte) (string, error) {
	if err := validateRemotePluginPathSegment(marketplaceName); err != nil {
		return "", err
	}
	// Keep staging inside the marketplace cache directory so activation renames
	// stay on the marketplace's filesystem (Rust #70157).
	pluginBase := filepath.Join(codexHome, "plugins", "cache", marketplaceName, pluginName)
	stagingRoot := filepath.Join(filepath.Dir(pluginBase), plugin.RemotePluginStagingDir)
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil {
		return "", err
	}
	if info, err := os.Lstat(stagingRoot); err != nil {
		return "", err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("remote plugin staging path must be a real directory")
	}
	extractRoot, err := os.MkdirTemp(stagingRoot, "remote-plugin-bundle-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(extractRoot)
	if err := extractRemotePluginBundle(bundle, extractRoot); err != nil {
		return "", err
	}
	manifestPath := filepath.Join(extractRoot, ".codex-plugin", "plugin.json")
	manifestContents, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", fmt.Errorf("remote plugin bundle did not contain .codex-plugin/plugin.json: %w", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestContents, &manifest); err != nil {
		return "", fmt.Errorf("invalid remote plugin manifest: %w", err)
	}
	if strings.TrimSpace(fmt.Sprint(manifest["name"])) != pluginName {
		return "", fmt.Errorf("plugin.json name does not match remote plugin name %q", pluginName)
	}
	if marketplaceName == remoteInstalledGlobalMarketplace {
		manifest["version"] = version
		updated, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			return "", err
		}
		updated = append(updated, '\n')
		if err := os.WriteFile(manifestPath, updated, 0o600); err != nil {
			return "", err
		}
		if len(appManifest) != 0 && string(appManifest) != "null" {
			appsPath := ".app.json"
			if configured, ok := manifest["apps"].(string); ok && strings.TrimSpace(configured) != "" {
				appsPath = strings.TrimPrefix(filepath.Clean(configured), "."+string(filepath.Separator))
			}
			if filepath.IsAbs(appsPath) || strings.HasPrefix(appsPath, ".."+string(filepath.Separator)) || appsPath == ".." {
				return "", fmt.Errorf("plugin apps path escapes plugin root")
			}
			outputPath := filepath.Join(extractRoot, appsPath)
			if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
				return "", err
			}
			var value any
			if err := json.Unmarshal(appManifest, &value); err != nil {
				return "", err
			}
			contents, err := json.MarshalIndent(value, "", "  ")
			if err != nil {
				return "", err
			}
			if err := os.WriteFile(outputPath, append(contents, '\n'), 0o600); err != nil {
				return "", err
			}
		}
	}

	targetRoot := filepath.Join(pluginBase, version)
	if err := os.MkdirAll(pluginBase, 0o755); err != nil {
		return "", err
	}
	backupRoot := ""
	if info, err := os.Stat(targetRoot); err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("remote plugin cache target is not a directory")
		}
		backupRoot = targetRoot + ".backup"
		_ = os.RemoveAll(backupRoot)
		if err := os.Rename(targetRoot, backupRoot); err != nil {
			return "", err
		}
	}
	if err := os.Rename(extractRoot, targetRoot); err != nil {
		if backupRoot != "" {
			_ = os.Rename(backupRoot, targetRoot)
		}
		return "", err
	}
	if backupRoot != "" {
		_ = os.RemoveAll(backupRoot)
	}
	for _, entry := range mustReadDir(pluginBase) {
		if entry.IsDir() && entry.Name() != version && validateRemotePluginVersion(entry.Name()) == nil {
			_ = os.RemoveAll(filepath.Join(pluginBase, entry.Name()))
		}
	}
	if err := writeRemotePluginInstallMetadata(pluginBase, remotePluginID); err != nil {
		return targetRoot, err
	}
	return targetRoot, nil
}

// RemotePluginBundleInstallParams describes one catalog-driven remote bundle
// install for CLI callers (Rust #42150).
type RemotePluginBundleInstallParams struct {
	CodexHome           string
	MarketplaceName     string
	PluginName          string
	Version             string
	RemotePluginID      string
	BundleDownloadURL   string
	BundleDownloadError string
	Scope               string
	ReleaseID           string
	Signing             json.RawMessage
	Catalog             *plugin.RemoteCatalogOptions
	AppManifest         json.RawMessage
}

// InstallRemotePluginBundle downloads and materializes one remote plugin
// bundle. The caller owns catalog/auth state and local plugin registration.
func InstallRemotePluginBundle(ctx context.Context, client interface {
	Do(*http.Request) (*http.Response, error)
}, params *RemotePluginBundleInstallParams) (string, error) {
	root, _, err := InstallRemotePluginBundleWithVerification(ctx, client, params)
	return root, err
}

// InstallRemotePluginBundleWithVerification materializes one remote bundle and
// reports whether its archive was cryptographically verified.
func InstallRemotePluginBundleWithVerification(ctx context.Context, client interface {
	Do(*http.Request) (*http.Response, error)
}, params *RemotePluginBundleInstallParams) (string, plugin.PluginArchiveVerification, error) {
	if params == nil {
		return "", "", fmt.Errorf("remote plugin bundle install params are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	bundleURL := strings.TrimSpace(params.BundleDownloadURL)
	if bundleURL == "" {
		return "", "", plugin.NewRemoteBundleDownloadFailure(fmt.Errorf("remote plugin %q did not provide a bundle download URL", params.PluginName), true, params.BundleDownloadError, params.Scope, params.ReleaseID)
	}
	if err := validateRemotePluginBundleURL(bundleURL); err != nil {
		return "", "", plugin.NewRemoteBundleDownloadFailure(err, false, "", params.Scope, params.ReleaseID)
	}
	bundle, err := downloadRemotePluginBundle(ctx, client, bundleURL)
	if err != nil {
		return "", "", plugin.NewRemoteBundleDownloadFailure(err, false, "", params.Scope, params.ReleaseID)
	}
	var signing remotePluginArchiveSigningContext
	if params.Catalog != nil && plugin.ParsePluginArchiveSigning(params.Signing).Present {
		signing.ServiceBaseURL = strings.TrimRight(strings.TrimSpace(params.Catalog.BaseURL), "/")
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, signing.ServiceBaseURL+plugin.PluginArchiveSigningKeysPath, nil)
		if err != nil {
			return "", "", attachRemotePluginArchiveVerificationContext(pluginArchiveVerificationError(plugin.PluginArchiveSigningKeysUnavailableCode), params.ReleaseID, params.Scope)
		}
		request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(params.Catalog.AccessToken))
		if account := strings.TrimSpace(params.Catalog.AccountID); account != "" {
			request.Header.Set("ChatGPT-Account-ID", account)
		}
		request.Header.Set("OAI-Product-Sku", firstNonEmpty(params.Catalog.ProductSKU, plugin.CODEXProductSKU))
		if err := plugin.ApplyRuntimeAuth(ctx, request, params.Catalog.RuntimeAuth); err != nil {
			return "", "", attachRemotePluginArchiveVerificationContext(pluginArchiveVerificationError(plugin.PluginArchiveSigningKeysUnavailableCode), params.ReleaseID, params.Scope)
		}
		signing.Headers = request.Header
	}
	signing.ReleaseID = params.ReleaseID
	signing.Scope = params.Scope
	if err := verifyRemotePluginArchiveBundle(ctx, client, signing, nil, params.Signing, bundle); err != nil {
		return "", "", attachRemotePluginArchiveVerificationContext(err, params.ReleaseID, params.Scope)
	}
	verification := plugin.PluginArchiveNotRequired
	if plugin.ParsePluginArchiveSigning(params.Signing).Present {
		verification = plugin.PluginArchiveVerified
	}
	root, err := installRemotePluginBundle(
		strings.TrimSpace(params.CodexHome),
		strings.TrimSpace(params.MarketplaceName),
		strings.TrimSpace(params.PluginName),
		strings.TrimSpace(params.Version),
		strings.TrimSpace(params.RemotePluginID),
		params.AppManifest,
		bundle,
	)
	return root, verification, err
}

func extractRemotePluginBundle(bundle []byte, destination string) error {
	gzipReader, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		return err
	}
	defer gzipReader.Close()
	archive := tar.NewReader(gzipReader)
	var extracted int64
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		clean := filepath.Clean(filepath.FromSlash(header.Name))
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("plugin bundle entry %q escapes extraction root", header.Name)
		}
		outputPath := filepath.Join(destination, clean)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(outputPath, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			extracted += header.Size
			if extracted > remotePluginBundleMaxExtractedBytes {
				return fmt.Errorf("remote plugin bundle exceeds maximum extracted size")
			}
			if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
				return err
			}
			file, err := os.OpenFile(outputPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, copyErr := io.CopyN(file, archive, header.Size)
			closeErr := file.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("plugin bundle entry %q is a link", header.Name)
		default:
			return fmt.Errorf("plugin bundle entry %q has unsupported type", header.Name)
		}
	}
}

func writeRemotePluginInstallMetadata(pluginBase string, remotePluginID string) error {
	remotePluginID = strings.TrimSpace(remotePluginID)
	if remotePluginID == "" {
		return fmt.Errorf("remote plugin id must not be blank")
	}
	if len(remotePluginID) > plugin.MaxRemotePluginIDBytes {
		return fmt.Errorf("remote plugin ID exceeds its byte limit")
	}
	if err := os.MkdirAll(pluginBase, 0o755); err != nil {
		return err
	}
	contents, err := json.MarshalIndent(map[string]any{"schema_version": 1, "remote_plugin_id": remotePluginID}, "", "  ")
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp(pluginBase, ".remote-plugin-install-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(append(contents, '\n')); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	target := filepath.Join(pluginBase, remotePluginInstallMetadataFilename)
	_ = os.Remove(target)
	return os.Rename(temporaryPath, target)
}

// readRemotePluginInstallMetadata returns the cached remote identity. An empty
// string with a nil error means the cache predates install receipts.
func readRemotePluginInstallMetadata(pluginBase string) (string, error) {
	remotePluginID, found, err := plugin.ReadRemotePluginIDFile(filepath.Join(pluginBase, remotePluginInstallMetadataFilename))
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return remotePluginID, nil
}

// lockRemotePluginCache serializes remote plugin cache writes per codex home
// (Rust #68024). Go performs the blocking download and extraction inline, so
// holding the lock for the whole pass keeps a second writer from changing the
// same cache while the first is still running.
func lockRemotePluginCache(codexHome string) func() {
	key := filepath.Clean(codexHome)
	remotePluginCacheGate.Lock()
	writer := remotePluginCacheGate.writers[key]
	if writer == nil {
		writer = &sync.Mutex{}
		remotePluginCacheGate.writers[key] = writer
	}
	remotePluginCacheGate.Unlock()
	writer.Lock()
	return writer.Unlock
}

var remotePluginCacheGate = struct {
	sync.Mutex
	writers map[string]*sync.Mutex
}{writers: map[string]*sync.Mutex{}}

func removeStaleRemoteInstalledPluginCaches(codexHome string, installed map[string]map[string]struct{}) error {
	for _, marketplaceName := range []string{
		remoteInstalledGlobalMarketplace,
		remoteInstalledUserMarketplace,
		remoteInstalledWorkspaceMarketplace,
		remoteInstalledWorkspaceSharedMarketplace,
	} {
		marketplaceRoot := filepath.Join(codexHome, "plugins", "cache", marketplaceName)
		entries, err := os.ReadDir(marketplaceRoot)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			if _, ok := installed[marketplaceName][entry.Name()]; ok {
				continue
			}
			path := filepath.Join(marketplaceRoot, entry.Name())
			if entry.IsDir() {
				if err := os.RemoveAll(path); err != nil {
					return err
				}
			} else if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func mustReadDir(path string) []os.DirEntry {
	entries, _ := os.ReadDir(path)
	return entries
}
