package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/semver"
)

const (
	// DefaultPluginVersion is the version used when a plugin has no explicit version.
	DefaultPluginVersion = "local"

	// PluginsCacheDir is the directory under codex home for installed plugin files.
	PluginsCacheDir = "plugins/cache"

	// PluginsDataDir is the directory under codex home for plugin runtime data.
	PluginsDataDir = "plugins/data"

	// RemotePluginInstallMetadataFile is the filename for remote plugin identifier metadata.
	RemotePluginInstallMetadataFile = ".codex-remote-plugin-install.json"

	// RemotePluginStagingDir lives inside each marketplace cache directory so
	// staging and activation stay on the same filesystem (Rust #70157).
	RemotePluginStagingDir = ".remote-plugin-install-staging"

	// RemotePluginInstallMetadataSchemaVersion is the current schema version for remote metadata.
	RemotePluginInstallMetadataSchemaVersion = 1
)

// PluginInstallResult holds the result of a plugin installation into the store.
type PluginInstallResult struct {
	PluginID      *PluginId
	PluginVersion string
	InstalledPath string
}

// ActivePluginInstallation identifies the currently active package version and
// root directory for an installed plugin.
type ActivePluginInstallation struct {
	PluginID *PluginId
	Version  string
	Root     string
}

// PluginStoreError represents an error from the PluginStore.
type PluginStoreError struct {
	message string
	cause   error
}

func (e *PluginStoreError) Error() string {
	if e.cause != nil {
		return e.message + ": " + e.cause.Error()
	}
	return e.message
}

func (e *PluginStoreError) Unwrap() error {
	return e.cause
}

// IsNotFound returns true if the error is because a plugin was not found.
func (e *PluginStoreError) NotFound() bool {
	return strings.Contains(e.Error(), "is not installed")
}

func newPluginStoreError(msg string, cause error) *PluginStoreError {
	return &PluginStoreError{message: msg, cause: cause}
}

func pluginStoreIOError(context string, cause error) *PluginStoreError {
	return newPluginStoreError("plugin store io error: "+context, cause)
}

func pluginStoreInvalidError(msg string) *PluginStoreError {
	return newPluginStoreError(msg, nil)
}

// RemotePluginInstallMetadata stores the remote identity of an installed plugin.
type remotePluginInstallMetadata struct {
	SchemaVersion  uint8  `json:"schema_version"`
	RemotePluginID string `json:"remote_plugin_id"`
}

// PluginStore is a persistent registry of installed plugins with version tracking.
//
// Installed plugins are stored on disk under the cache directory with the layout:
//
//	<root>/<marketplace_name>/<plugin_name>/<version>/
//
// Active version selection prefers "local" (the default version), then the highest
// semver-comparable version. Remote plugins store their remote identity in a
// .codex-remote-plugin-install.json metadata file at the plugin base root.
type PluginStore struct {
	codexHome string
	root      string
	dataRoot  string
	// manifests reuses parsed manifest revisions across every workflow that
	// loads plugins through this store (Rust #49099). It is a pointer so copies
	// of one store share the cache, while independently created stores stay
	// isolated; nil disables caching.
	manifests *manifestCache
}

// NewPluginStore creates a PluginStore rooted at the given codex home directory.
func NewPluginStore(codexHome string) (*PluginStore, error) {
	codexHome = strings.TrimSpace(codexHome)
	if codexHome == "" {
		return nil, pluginStoreInvalidError("codex home must not be empty")
	}
	root := filepath.Join(codexHome, PluginsCacheDir)
	dataRoot := filepath.Join(codexHome, PluginsDataDir)
	return &PluginStore{
		codexHome: codexHome,
		root:      root,
		dataRoot:  dataRoot,
		manifests: newManifestCache(),
	}, nil
}

// LoadPluginManifest parses the plugin's manifest, reusing the store's cached
// parse when the manifest revision (contents and Codex overlay) is unchanged.
// Files are reread on every call, so edits and overlay changes stay visible
// (Rust #49099).
func (s *PluginStore) LoadPluginManifest(pluginRoot string) (*resolvedPluginManifest, error) {
	if s == nil {
		return loadPluginManifest(pluginRoot)
	}
	return parsePluginManifestAtRoot(pluginRoot, s.manifests)
}

// Root returns the cache root directory.
func (s *PluginStore) Root() string {
	return s.root
}

// CodexHome returns the codex home directory.
func (s *PluginStore) CodexHome() string {
	return s.codexHome
}

// DataRoot returns the runtime data root directory.
func (s *PluginStore) DataRoot() string {
	return s.dataRoot
}

// PluginBaseRoot returns the base directory for a plugin (without version suffix).
func (s *PluginStore) PluginBaseRoot(pluginID *PluginId) string {
	if pluginID == nil {
		return ""
	}
	return filepath.Join(s.root, pluginID.MarketplaceName, pluginID.PluginName)
}

// PluginRoot returns the versioned directory for a plugin.
func (s *PluginStore) PluginRoot(pluginID *PluginId, pluginVersion string) string {
	if pluginID == nil {
		return ""
	}
	return filepath.Join(s.PluginBaseRoot(pluginID), pluginVersion)
}

// PluginDataRoot returns the runtime data directory for a plugin.
func (s *PluginStore) PluginDataRoot(pluginID *PluginId) string {
	if pluginID == nil {
		return ""
	}
	return filepath.Join(s.dataRoot, pluginID.PluginName+"-"+pluginID.MarketplaceName)
}

// ActivePluginVersion returns the currently active version for a plugin.
// Prefers "local" as the default version, otherwise picks the highest semver-comparable version.
func (s *PluginStore) ActivePluginVersion(pluginID *PluginId) (string, bool) {
	if pluginID == nil {
		return "", false
	}
	baseRoot := s.PluginBaseRoot(pluginID)
	entries, err := os.ReadDir(baseRoot)
	if err != nil {
		return "", false
	}
	var versions []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		version := entry.Name()
		if err := ValidatePluginVersionSegment(version); err != nil {
			continue
		}
		versions = append(versions, version)
	}
	if len(versions) == 0 {
		return "", false
	}

	// Prefer "local"
	for _, v := range versions {
		if v == DefaultPluginVersion {
			return DefaultPluginVersion, true
		}
	}
	// Pick highest by semver, fallback to lexicographic
	sort.SliceStable(versions, func(i, j int) bool {
		return comparePluginVersions(versions[i], versions[j]) >= 0
	})
	return versions[0], true
}

// CachedPluginPath returns the cache path for an already selected installed
// version without scanning the store again. It mirrors Rust
// `PluginsManager::cached_plugin_path` (#70388, #70617): the key and version are
// validated, but the directory is not required to exist.
func (s *PluginStore) CachedPluginPath(pluginKey string, version *string) *string {
	if s == nil || version == nil {
		return nil
	}
	pluginVersion := *version
	if ValidatePluginVersionSegment(pluginVersion) != nil {
		return nil
	}
	pluginID, err := ParsePluginId(pluginKey)
	if err != nil || pluginID == nil {
		return nil
	}
	root := s.PluginRoot(pluginID, pluginVersion)
	if root == "" {
		return nil
	}
	return &root
}

// ActivePluginInstallation returns the active installed version and its cache
// root, mirroring Rust `PluginStore::active_plugin_installation` (#70617).
func (s *PluginStore) ActivePluginInstallation(pluginID *PluginId) (ActivePluginInstallation, bool) {
	if s == nil || pluginID == nil {
		return ActivePluginInstallation{}, false
	}
	version, ok := s.ActivePluginVersion(pluginID)
	if !ok || version == "" {
		return ActivePluginInstallation{}, false
	}
	root := s.PluginRoot(pluginID, version)
	if root == "" {
		return ActivePluginInstallation{}, false
	}
	return ActivePluginInstallation{PluginID: pluginID.Clone(), Version: version, Root: root}, true
}

// MatchingRemoteInstallation returns the active installed package only when its
// persisted remote identity matches the requested remote catalog plugin and the
// package still carries a manifest, mirroring Rust
// `PluginsManager::matching_remote_installation` (#70617).
func (s *PluginStore) MatchingRemoteInstallation(pluginKey string, remotePluginID string) (ActivePluginInstallation, bool) {
	if s == nil {
		return ActivePluginInstallation{}, false
	}
	pluginID, err := ParsePluginId(pluginKey)
	if err != nil || pluginID == nil {
		return ActivePluginInstallation{}, false
	}
	if remotePluginID == "" {
		return ActivePluginInstallation{}, false
	}
	installation, ok := s.ActivePluginInstallation(pluginID)
	if !ok || installation.Root == "" {
		return ActivePluginInstallation{}, false
	}
	// A missing or mismatched install receipt leaves ownership unproven.
	persisted, err := s.RemotePluginID(pluginID)
	if err != nil || persisted != remotePluginID {
		return ActivePluginInstallation{}, false
	}
	if manifestPath, err := findPluginManifestPath(installation.Root); err != nil || manifestPath == "" {
		return ActivePluginInstallation{}, false
	}
	return installation, true
}

// ActivePluginRoot returns the root directory for the currently active plugin version.
func (s *PluginStore) ActivePluginRoot(pluginID *PluginId) (string, bool) {
	version, ok := s.ActivePluginVersion(pluginID)
	if !ok {
		return "", false
	}
	return s.PluginRoot(pluginID, version), true
}

// IsInstalled returns whether a plugin is currently installed.
func (s *PluginStore) IsInstalled(pluginID *PluginId) bool {
	_, ok := s.ActivePluginVersion(pluginID)
	return ok
}

// LocalRemotePluginVersion reports the version of the materialized remote
// package that matches its catalog identity (Rust
// `PluginsManager::local_remote_plugin_version`, #61865).
//
// A cached package only counts when its install receipt names the same remote
// plugin and the package still carries a plugin manifest. The version is the
// installed directory name, which can differ from the catalog's advertised
// version.
func (s *PluginStore) LocalRemotePluginVersion(pluginKey string, remotePluginID string) (string, bool) {
	installation, ok := s.MatchingRemoteInstallation(pluginKey, remotePluginID)
	if !ok {
		return "", false
	}
	return installation.Version, true
}

// RemotePluginID reads the remote plugin identifier from the installed plugin's metadata.
func (s *PluginStore) RemotePluginID(pluginID *PluginId) (string, error) {
	if !s.IsInstalled(pluginID) {
		return "", pluginStoreInvalidError(fmt.Sprintf("plugin %q is not installed", pluginID.Key()))
	}
	path := s.remotePluginInstallMetadataPath(pluginID)
	remoteID, found, err := ReadRemotePluginIDFile(path)
	if err != nil {
		var invalid *RemotePluginMetadataInvalidError
		if errors.As(err, &invalid) {
			return "", pluginStoreInvalidError(err.Error())
		}
		return "", pluginStoreIOError("failed to read remote plugin install metadata", err)
	}
	if !found {
		return "", nil
	}
	return remoteID, nil
}

// WriteRemotePluginID writes the remote plugin identifier to the installed plugin's metadata.
func (s *PluginStore) WriteRemotePluginID(pluginID *PluginId, remotePluginID string) error {
	if !s.IsInstalled(pluginID) {
		return pluginStoreInvalidError(fmt.Sprintf(
			"cannot write remote identity for uninstalled plugin %q", pluginID.Key()))
	}
	remotePluginID = strings.TrimSpace(remotePluginID)
	if remotePluginID == "" {
		return pluginStoreInvalidError("invalid remote plugin install metadata: remote plugin id must not be blank")
	}
	if len(remotePluginID) > MaxRemotePluginIDBytes {
		return pluginStoreInvalidError("remote plugin ID exceeds its byte limit")
	}
	path := s.remotePluginInstallMetadataPath(pluginID)
	parent := filepath.Dir(path)
	data, err := json.MarshalIndent(remotePluginInstallMetadata{
		SchemaVersion:  RemotePluginInstallMetadataSchemaVersion,
		RemotePluginID: remotePluginID,
	}, "", "  ")
	if err != nil {
		return pluginStoreInvalidError(fmt.Sprintf("failed to serialize remote plugin install metadata: %v", err))
	}
	data = append(data, '\n')
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return pluginStoreIOError("failed to create remote plugin metadata directory", err)
	}
	// Write atomically via temp file
	tmp, err := os.CreateTemp(parent, ".codex-remote-plugin-install-")
	if err != nil {
		return pluginStoreIOError("failed to create temporary remote plugin install metadata", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return pluginStoreIOError("failed to write remote plugin install metadata", err)
	}
	tmp.Close()
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return pluginStoreIOError("failed to persist remote plugin install metadata", err)
	}
	return nil
}

// Install copies a plugin source directory into the store, determining the version from
// the plugin manifest. Returns the installed plugin id, version, and path.
func (s *PluginStore) Install(sourcePath string, pluginID *PluginId) (*PluginInstallResult, error) {
	return s.installWithManifest(sourcePath, pluginID, nil)
}

// InstallWithFallbackManifest copies a plugin into the store and writes the
// marketplace entry metadata as a manifest when the source carries none,
// mirroring Rust PluginStore::install_with_fallback_manifest (#70386).
func (s *PluginStore) InstallWithFallbackManifest(sourcePath string, pluginID *PluginId, fallbackManifest []byte) (*PluginInstallResult, error) {
	if len(fallbackManifest) == 0 {
		fallbackManifest = nil
	}
	return s.installWithManifest(sourcePath, pluginID, fallbackManifest)
}

// InstallWithVersion copies a plugin source directory into the store with an explicit version.
func (s *PluginStore) InstallWithVersion(sourcePath string, pluginID *PluginId, pluginVersion string) (*PluginInstallResult, error) {
	return s.installWithVersionAndManifest(sourcePath, pluginID, pluginVersion, nil)
}

// InstallWithVersionAndFallbackManifest is InstallWithVersion with marketplace
// entry metadata as the fallback manifest, mirroring Rust
// PluginStore::install_with_version_and_fallback_manifest.
func (s *PluginStore) InstallWithVersionAndFallbackManifest(sourcePath string, pluginID *PluginId, pluginVersion string, fallbackManifest []byte) (*PluginInstallResult, error) {
	if len(fallbackManifest) == 0 {
		fallbackManifest = nil
	}
	return s.installWithVersionAndManifest(sourcePath, pluginID, pluginVersion, fallbackManifest)
}

// PluginVersionForSourceWithFallbackManifest resolves the store version the
// same way installation will, using entry metadata only when the source has
// no readable on-disk manifest.
func PluginVersionForSourceWithFallbackManifest(sourcePath string, fallbackManifest []byte) (string, error) {
	if len(fallbackManifest) == 0 {
		fallbackManifest = nil
	}
	return pluginVersionForInstallManifest(sourcePath, fallbackManifest)
}

func (s *PluginStore) installWithManifest(sourcePath string, pluginID *PluginId, fallbackManifest []byte) (*PluginInstallResult, error) {
	manifest := resolveInstallManifest(sourcePath, fallbackManifest)
	pluginVersion, err := pluginVersionForInstallManifest(sourcePath, manifest)
	if err != nil {
		return nil, err
	}
	return s.installWithVersionAndManifest(sourcePath, pluginID, pluginVersion, manifest)
}

func (s *PluginStore) installWithVersionAndManifest(sourcePath string, pluginID *PluginId, pluginVersion string, fallbackManifest []byte) (*PluginInstallResult, error) {
	sourceInfo, err := os.Stat(sourcePath)
	if err != nil {
		return nil, pluginStoreIOError("failed to stat plugin source path", err)
	}
	if !sourceInfo.IsDir() {
		return nil, pluginStoreInvalidError(fmt.Sprintf("plugin source path is not a directory: %s", sourcePath))
	}

	manifest := resolveInstallManifest(sourcePath, fallbackManifest)
	pluginName, err := pluginNameForSource(sourcePath, manifest)
	if err != nil {
		return nil, err
	}
	if pluginName != pluginID.PluginName {
		return nil, pluginStoreInvalidError(fmt.Sprintf(
			"plugin.json name %q does not match marketplace plugin name %q", pluginName, pluginID.PluginName))
	}
	if err := ValidatePluginVersionSegment(pluginVersion); err != nil {
		return nil, pluginStoreInvalidError(err.Error())
	}

	installedPath := s.PluginRoot(pluginID, pluginVersion)
	if err := replacePluginRootAtomically(sourcePath, s.PluginBaseRoot(pluginID), pluginVersion, fallbackManifest); err != nil {
		return nil, err
	}
	// Remove any stale remote metadata
	s.removeRemotePluginInstallMetadata(pluginID)

	return &PluginInstallResult{
		PluginID:      pluginID.Clone(),
		PluginVersion: pluginVersion,
		InstalledPath: installedPath,
	}, nil
}

// Uninstall removes a plugin from the store.
func (s *PluginStore) Uninstall(pluginID *PluginId) error {
	if pluginID == nil {
		return nil
	}
	return removeExistingTarget(s.PluginBaseRoot(pluginID))
}

func (s *PluginStore) remotePluginInstallMetadataPath(pluginID *PluginId) string {
	return filepath.Join(s.PluginBaseRoot(pluginID), RemotePluginInstallMetadataFile)
}

func (s *PluginStore) removeRemotePluginInstallMetadata(pluginID *PluginId) error {
	path := s.remotePluginInstallMetadataPath(pluginID)
	if err := os.Remove(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return pluginStoreIOError("failed to remove remote plugin install metadata", err)
	}
	return nil
}

// PluginVersionForSource retrieves the version from a plugin's manifest at the given source path.
func PluginVersionForSource(sourcePath string) (string, error) {
	return pluginVersionForInstallManifest(sourcePath, nil)
}

func pluginVersionForInstallManifest(sourcePath string, fallbackManifest []byte) (string, error) {
	version, err := pluginManifestVersionForSource(sourcePath, fallbackManifest)
	if err != nil {
		return "", err
	}
	if version == "" {
		version = DefaultPluginVersion
	}
	if err := ValidatePluginVersionSegment(version); err != nil {
		return "", pluginStoreInvalidError(err.Error())
	}
	return version, nil
}

// ValidatePluginVersionSegment validates a plugin version string.
// The version must not be empty, must not be "." or "..", and must contain only
// ASCII alphanumeric, '.', '+', '_', and '-' characters.
func ValidatePluginVersionSegment(version string) error {
	if version == "" {
		return fmt.Errorf("invalid plugin version: must not be empty")
	}
	if version == "." || version == ".." {
		return fmt.Errorf("invalid plugin version: path traversal is not allowed")
	}
	for _, ch := range version {
		if ch > 127 {
			return fmt.Errorf("invalid plugin version: only ASCII letters, digits, '.', '+', '_', and '-' are allowed")
		}
		b := byte(ch)
		if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
			b == '-' || b == '_' || b == '.' || b == '+') {
			return fmt.Errorf("invalid plugin version: only ASCII letters, digits, '.', '+', '_', and '-' are allowed")
		}
	}
	return nil
}

// ComparePluginVersions compares two plugin version strings using semver when possible,
// falling back to lexicographic comparison. Returns negative if a < b, 0 if equal,
// positive if a > b.
func ComparePluginVersions(a, b string) int {
	return comparePluginVersions(a, b)
}

func comparePluginVersions(a, b string) int {
	aSemver := semverToCanonical(a)
	bSemver := semverToCanonical(b)
	if aSemver != "" && bSemver != "" {
		return semver.Compare(aSemver, bSemver)
	}
	return strings.Compare(a, b)
}

// semverToCanonical converts a string to a canonical semver prefix if possible.
// Returns empty string if not parseable as semver.
func semverToCanonical(v string) string {
	// Rust's semver::Version::parse accepts bare `MAJOR.MINOR.PATCH` strings
	// and rejects a `v` prefix. golang.org/x/mod/semver uses the opposite
	// convention, so add the prefix for validation and comparison.
	if strings.HasPrefix(v, "v") {
		return ""
	}
	candidate := "v" + v
	if semver.IsValid(candidate) {
		return candidate
	}
	return ""
}

func resolveInstallManifest(sourcePath string, fallbackManifest []byte) []byte {
	// A real plugin manifest always wins. The fallback only fills the gap for marketplace
	// sources that cannot be changed in place because they may be user-owned directories.
	if fallbackManifest != nil {
		manifestPath := findPluginManifestPathOnly(sourcePath)
		if manifestPath != "" {
			return nil // OnDisk takes priority
		}
	}
	return fallbackManifest
}

func findPluginManifestPathOnly(sourcePath string) string {
	path, _ := findPluginManifestPath(sourcePath)
	return path
}

func pluginManifestVersionForSource(sourcePath string, fallbackManifest []byte) (string, error) {
	manifest := resolveInstallManifest(sourcePath, fallbackManifest)
	var data []byte
	var err error
	if manifest != nil {
		data = manifest
	} else {
		manifestPath := findPluginManifestPathOnly(sourcePath)
		if manifestPath == "" {
			return "", pluginStoreInvalidError("missing plugin.json")
		}
		data, err = os.ReadFile(manifestPath)
		if err != nil {
			return "", pluginStoreIOError("failed to read plugin.json", err)
		}
	}

	var raw struct {
		Version any `json:"version"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", pluginStoreInvalidError(fmt.Sprintf("failed to parse plugin.json: %v", err))
	}
	if raw.Version == nil {
		return "", nil
	}
	switch v := raw.Version.(type) {
	case string:
		version := strings.TrimSpace(v)
		if version == "" {
			return "", nil
		}
		return version, nil
	default:
		return "", pluginStoreInvalidError("invalid plugin version in plugin.json: expected string")
	}
}

func pluginNameForSource(sourcePath string, fallbackManifest []byte) (string, error) {
	manifest := resolveInstallManifest(sourcePath, fallbackManifest)
	var data []byte
	var err error
	if manifest != nil {
		data = manifest
	} else {
		manifestPath := findPluginManifestPathOnly(sourcePath)
		if manifestPath == "" {
			return "", pluginStoreInvalidError("missing or invalid plugin.json")
		}
		data, err = os.ReadFile(manifestPath)
		if err != nil {
			return "", pluginStoreIOError("failed to read plugin.json", err)
		}
	}

	var raw struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", pluginStoreInvalidError(fmt.Sprintf("failed to parse plugin.json: %v", err))
	}
	pluginName := strings.TrimSpace(raw.Name)
	if pluginName == "" {
		return "", pluginStoreInvalidError("plugin name is missing in plugin.json")
	}
	if err := ValidatePluginSegment(pluginName, "plugin name"); err != nil {
		return "", pluginStoreInvalidError(err.Error())
	}
	return pluginName, nil
}

func removeExistingTarget(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	return os.RemoveAll(path)
}

// validatePluginStagingRoot creates and validates one marketplace's staging
// directory. A symlink or non-directory at that path is rejected so staging
// cannot be redirected into the live cache or another filesystem.
func validatePluginStagingRoot(stagingRoot string) error {
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil {
		return pluginStoreIOError("failed to create plugin staging directory", err)
	}
	info, err := os.Lstat(stagingRoot)
	if err != nil {
		return pluginStoreIOError("failed to inspect plugin staging directory", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return pluginStoreInvalidError("plugin staging path must be a real directory")
	}
	return nil
}

func replacePluginRootAtomically(source string, targetRoot string, pluginVersion string, fallbackManifest []byte) error {
	parent := filepath.Dir(targetRoot)
	if parent == "" {
		return pluginStoreInvalidError("plugin cache path has no parent")
	}

	if err := os.MkdirAll(parent, 0o755); err != nil {
		return pluginStoreIOError("failed to create plugin cache directory", err)
	}

	pluginDirName := filepath.Base(targetRoot)
	if pluginDirName == "" || pluginDirName == "." || pluginDirName == string(filepath.Separator) {
		return pluginStoreInvalidError("plugin cache path has no directory name")
	}

	stagingRoot := filepath.Join(parent, RemotePluginStagingDir)
	if err := validatePluginStagingRoot(stagingRoot); err != nil {
		return err
	}
	stagedDir, err := os.MkdirTemp(stagingRoot, "plugin-install-")
	if err != nil {
		return pluginStoreIOError("failed to create temporary plugin cache directory", err)
	}
	defer os.RemoveAll(stagedDir)

	stagedRoot := filepath.Join(stagedDir, pluginDirName)
	stagedVersionRoot := filepath.Join(stagedRoot, pluginVersion)

	// Rust #39590: capture the on-disk manifest (regular file, no symlinked
	// components) before copying so a staged copy cannot change precedence.
	var sourceManifestRelative string
	var sourceManifestContents []byte
	if fallbackManifest == nil {
		manifestPath, findErr := findPluginManifestPath(source)
		if findErr != nil {
			return findErr
		}
		if manifestPath == "" {
			return pluginStoreInvalidError("missing plugin.json")
		}
		if err := rejectSymlinkedPluginManifestPath(source, manifestPath); err != nil {
			return err
		}
		rel, relErr := filepath.Rel(source, manifestPath)
		if relErr != nil || strings.HasPrefix(filepath.ToSlash(rel), "..") {
			return pluginStoreInvalidError("plugin manifest is outside the plugin source")
		}
		sourceManifestRelative = rel
		data, readErr := os.ReadFile(manifestPath)
		if readErr != nil {
			return pluginStoreIOError("failed to read plugin.json", readErr)
		}
		sourceManifestContents = data
	} else {
		sourceManifestRelative = filepath.Join(".codex-plugin", "plugin.json")
		sourceManifestContents = fallbackManifest
	}

	if err := copyDirRecursive(source, stagedVersionRoot); err != nil {
		return err
	}

	// Inject fallback manifest if provided
	if fallbackManifest != nil {
		manifestPath := filepath.Join(stagedVersionRoot, ".codex-plugin", "plugin.json")
		manifestParent := filepath.Dir(manifestPath)
		if err := os.MkdirAll(manifestParent, 0o755); err != nil {
			return pluginStoreIOError("failed to create plugin manifest directory", err)
		}
		if err := os.WriteFile(manifestPath, fallbackManifest, 0o600); err != nil {
			return pluginStoreIOError("failed to write fallback plugin manifest", err)
		}
	}

	stagedManifestPath, stagedFindErr := findPluginManifestPath(stagedVersionRoot)
	if stagedFindErr != nil {
		return stagedFindErr
	}
	if stagedManifestPath == "" ||
		filepath.Clean(stagedManifestPath) != filepath.Clean(filepath.Join(stagedVersionRoot, sourceManifestRelative)) {
		return pluginStoreInvalidError("plugin manifest changed during installation staging")
	}
	stagedContents, stagedReadErr := os.ReadFile(stagedManifestPath)
	if stagedReadErr != nil {
		return pluginStoreIOError("failed to read staged plugin.json", stagedReadErr)
	}
	if !bytes.Equal(stagedContents, sourceManifestContents) {
		return pluginStoreInvalidError("plugin manifest contents changed during installation staging")
	}

	targetVersionRoot := filepath.Join(targetRoot, pluginVersion)
	targetExists := false
	if _, err := os.Stat(targetRoot); err == nil {
		targetExists = true
	}
	_, targetVersionExists := os.Stat(targetVersionRoot)
	localOwned := true
	receiptPath := filepath.Join(targetRoot, RemotePluginInstallMetadataFile)
	if info, receiptErr := os.Lstat(receiptPath); receiptErr == nil {
		localOwned = false // a symlink, directory, invalid or remote receipt replaces the whole entry
		if info.Mode().IsRegular() {
			if _, found, err := ReadRemotePluginIDFile(receiptPath); err == nil && !found {
				localOwned = true
			}
		}
	} else if !os.IsNotExist(receiptErr) {
		localOwned = false
	}

	// Local upgrades can move just the new version into place when the entry is
	// locally owned and the version is new. A remote-owned entry is replaced
	// atomically as a whole so its install receipt is preserved.
	if targetExists && os.IsNotExist(targetVersionExists) && localOwned {
		if err := os.Rename(stagedVersionRoot, targetVersionRoot); err != nil {
			return pluginStoreIOError("failed to activate updated plugin cache version", err)
		}
		// Clean up old versions
		_ = removeOldPluginVersions(targetRoot, pluginVersion)
		return nil
	}

	if targetExists {
		// Backup existing target, then replace. The backup shares the
		// marketplace staging directory so both renames stay on one filesystem.
		backupDir, err := os.MkdirTemp(stagingRoot, "plugin-backup-")
		if err != nil {
			return pluginStoreIOError("failed to create plugin cache backup directory", err)
		}
		backupRoot := filepath.Join(backupDir, pluginDirName)
		if err := os.Rename(targetRoot, backupRoot); err != nil {
			os.RemoveAll(backupDir)
			return pluginStoreIOError("failed to back up plugin cache entry", err)
		}
		if err := os.Rename(stagedRoot, targetRoot); err != nil {
			// Rollback
			os.Rename(backupRoot, targetRoot)
			return pluginStoreIOError("failed to activate updated plugin cache entry", err)
		}
		os.RemoveAll(backupDir)
	} else {
		if err := os.Rename(stagedRoot, targetRoot); err != nil {
			return pluginStoreIOError("failed to activate plugin cache entry", err)
		}
	}

	return nil
}

func removeOldPluginVersions(targetRoot string, currentVersion string) error {
	entries, err := os.ReadDir(targetRoot)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		version := entry.Name()
		if version == currentVersion {
			continue
		}
		if ValidatePluginVersionSegment(version) != nil {
			continue
		}
		if err := os.RemoveAll(filepath.Join(targetRoot, version)); err != nil {
			if oldPluginVersionWouldStayActive(version, currentVersion) {
				return pluginStoreInvalidError(fmt.Sprintf(
					"failed to activate updated plugin cache version %q while %q remains active", currentVersion, version))
			}
		}
	}
	return nil
}

func oldPluginVersionWouldStayActive(oldVersion string, newVersion string) bool {
	return oldVersion == DefaultPluginVersion || comparePluginVersions(oldVersion, newVersion) > 0
}

// rejectSymlinkedPluginManifestPath rejects a plugin manifest whose final path
// or ancestor directories are symbolic links, which could let a lower-
// precedence manifest take its place during installation staging (Rust
// #39590).
func rejectSymlinkedPluginManifestPath(source string, manifestPath string) error {
	if info, err := os.Lstat(manifestPath); err != nil {
		return pluginStoreIOError("failed to stat plugin manifest", err)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return pluginStoreInvalidError(fmt.Sprintf("plugin manifest %q must be a regular file", manifestPath))
	}
	rel, err := filepath.Rel(source, filepath.Dir(manifestPath))
	if err != nil || strings.HasPrefix(filepath.ToSlash(rel), "..") {
		return pluginStoreInvalidError("plugin manifest is outside the plugin source")
	}
	dir := source
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		dir = filepath.Join(dir, part)
		if info, statErr := os.Lstat(dir); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return pluginStoreInvalidError(fmt.Sprintf("plugin manifest directory %q is a symbolic link", dir))
		}
	}
	return nil
}

func copyDirRecursive(source string, target string) error {
	if err := os.MkdirAll(target, 0o755); err != nil {
		return pluginStoreIOError("failed to create plugin target directory", err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return pluginStoreIOError("failed to read plugin source directory", err)
	}
	for _, entry := range entries {
		sourcePath := filepath.Join(source, entry.Name())
		targetPath := filepath.Join(target, entry.Name())
		if entry.IsDir() {
			if err := copyDirRecursive(sourcePath, targetPath); err != nil {
				return err
			}
		} else {
			if err := copyFile(sourcePath, targetPath); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(source string, target string) error {
	srcFile, err := os.Open(source)
	if err != nil {
		return pluginStoreIOError("failed to open source file", err)
	}
	defer srcFile.Close()

	dstFile, err := os.Create(target)
	if err != nil {
		return pluginStoreIOError("failed to create target file", err)
	}
	defer dstFile.Close()

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		return pluginStoreIOError("failed to copy file", err)
	}

	// Copy file mode
	srcInfo, err := os.Stat(source)
	if err == nil {
		if err := os.Chmod(target, srcInfo.Mode()); err != nil {
			return pluginStoreIOError("failed to set file permissions", err)
		}
	}

	return nil
}

// Ensure interfaces
var _ fs.FileInfo = nil
