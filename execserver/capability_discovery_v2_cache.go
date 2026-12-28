package execserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
)

type cachedV2Discovery struct {
	response *DiscoverV2CapabilitiesResponse
}

type v2DiscoveryManager struct {
	mu sync.Mutex

	watcher               *fsnotify.Watcher
	registrationSucceeded bool
	dirty                 bool
	entries               map[string]cachedV2Discovery
	prewarmDone           chan struct{}
	prewarmed             []v2CapabilityLocation
	prewarmWarnings       []string
}

func newV2DiscoveryManager() *v2DiscoveryManager {
	m := &v2DiscoveryManager{
		entries: map[string]cachedV2Discovery{}, prewarmDone: make(chan struct{}),
	}
	go m.prewarmLocations()
	return m
}

func (m *v2DiscoveryManager) Snapshot(params *DiscoverV2CapabilitiesParams) (*DiscoverV2CapabilitiesResponse, error) {
	if m == nil {
		return discoverCapabilitiesV2(params)
	}
	<-m.prewarmDone
	forceReload := params != nil && params.ForceReload
	m.mu.Lock()
	m.ensureWatcherLocked()
	locations := append([]v2CapabilityLocation(nil), m.prewarmed...)
	warnings := append([]string(nil), m.prewarmWarnings...)
	key := v2DiscoveryCacheKey(params)
	if !forceReload && m.registrationSucceeded && !m.dirty {
		if cached, ok := m.entries[key]; ok {
			m.mu.Unlock()
			return cached.response, nil
		}
	}
	m.mu.Unlock()

	// Rust #62675: an invalidated context asks the executor to rescan its files
	// instead of reusing the startup snapshot, and the refreshed result then
	// replaces the entry so ordinary requests can reuse it.
	if forceReload {
		locations, warnings = v2DefaultCapabilityLocations()
	}
	response, err := discoverCapabilitiesV2WithLocations(params, locations, warnings)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.entries[key] = cachedV2Discovery{response: response}
	m.dirty = false
	m.mu.Unlock()
	return response, nil
}

func (m *v2DiscoveryManager) prewarmLocations() {
	locations, warnings := v2DefaultCapabilityLocations()
	m.mu.Lock()
	m.prewarmed = locations
	m.prewarmWarnings = warnings
	m.mu.Unlock()
	close(m.prewarmDone)
}

func (m *v2DiscoveryManager) ensureWatcherLocked() {
	if m.watcher != nil {
		return
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return
	}
	roots := []string{filepath.Join(fsHelperCodexHome(), "skills"), filepath.Join(fsHelperCodexHome(), "plugins", "cache")}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".agents", "skills"))
	}
	if systemRoot := v2SystemSkillsRoot(); systemRoot != "" {
		roots = append(roots, systemRoot)
	}
	succeeded := true
	for _, root := range roots {
		if !watchExistingAncestor(watcher, root) {
			succeeded = false
		}
	}
	excluded := v2DiscoveryWatcherExclusions(fsHelperCodexHome(), roots)
	m.watcher = watcher
	m.registrationSucceeded = succeeded
	go func() {
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				// Staging churn must not invalidate discovery. A rename that
				// crosses the staging boundary still reports its live side
				// (Rust #70157).
				if v2DiscoveryWatcherPathExcluded(event.Name, excluded) {
					continue
				}
				m.mu.Lock()
				m.dirty = true
				m.mu.Unlock()
			case _, ok := <-watcher.Errors:
				if !ok {
					return
				}
				m.mu.Lock()
				m.registrationSucceeded = false
				m.dirty = true
				m.mu.Unlock()
			}
		}
	}()
}

// v2DiscoveryWatcherExclusions lists per-marketplace plugin staging directories
// plus any symlink aliases of those directories. Each marketplace can be a
// separate mount, so its staging directory lives inside it (Rust #70157).
func v2DiscoveryWatcherExclusions(codexHome string, watchedRoots []string) []string {
	cacheRoot := filepath.Join(strings.TrimSpace(codexHome), "plugins", "cache")
	var canonical []string
	addUnique := func(list *[]string, path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		cleaned := filepath.Clean(path)
		for _, existing := range *list {
			if existing == cleaned {
				return
			}
		}
		*list = append(*list, cleaned)
	}
	addStaging := func(path string) {
		addUnique(&canonical, path)
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			addUnique(&canonical, resolved)
		}
	}
	addStaging(filepath.Join(cacheRoot, ".remote-plugin-install-staging"))
	if entries, err := os.ReadDir(cacheRoot); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			addStaging(filepath.Join(cacheRoot, entry.Name(), ".remote-plugin-install-staging"))
		}
	}
	// A watched root can resolve through a symlink or be replaced by an existing
	// ancestor when it does not exist yet. Map exclusions onto those paths.
	var excluded []string
	for _, path := range canonical {
		addUnique(&excluded, path)
	}
	for _, root := range watchedRoots {
		base := watchedRootForExclusion(root)
		if base == "" {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(base); err == nil {
			base = resolved
		}
		for _, staging := range canonical {
			relative, err := filepath.Rel(filepath.Clean(root), staging)
			if err != nil || relative == "." || strings.HasPrefix(relative, "..") {
				continue
			}
			addUnique(&excluded, filepath.Join(base, relative))
		}
	}
	return excluded
}

// watchedRootForExclusion mirrors watchExistingAncestor: the deepest existing
// directory at or above path is the one fsnotify actually watches.
func watchedRootForExclusion(path string) string {
	for candidate := filepath.Clean(path); ; candidate = filepath.Dir(candidate) {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
		if filepath.Dir(candidate) == candidate {
			return ""
		}
	}
}

func v2DiscoveryWatcherPathExcluded(path string, excluded []string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	cleaned := filepath.Clean(path)
	for _, segment := range strings.FieldsFunc(cleaned, func(r rune) bool { return r == '/' || r == '\\' }) {
		if segment == ".remote-plugin-install-staging" {
			return true
		}
	}
	candidates := []string{cleaned}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		candidates = append(candidates, filepath.Clean(resolved))
	}
	for _, excludedRoot := range excluded {
		for _, candidate := range candidates {
			if pathsWithin(candidate, excludedRoot) {
				return true
			}
		}
	}
	return false
}

func pathsWithin(path string, root string) bool {
	if path == "" || root == "" {
		return false
	}
	if path == root {
		return true
	}
	expected := root + string(filepath.Separator)
	if runtime.GOOS == "windows" {
		return strings.HasPrefix(strings.ToLower(path), strings.ToLower(expected))
	}
	return strings.HasPrefix(path, expected)
}

func watchExistingAncestor(watcher *fsnotify.Watcher, path string) bool {
	for candidate := filepath.Clean(path); ; candidate = filepath.Dir(candidate) {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return watcher.Add(candidate) == nil
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return false
		}
	}
}

func (m *v2DiscoveryManager) markDirty() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.dirty = true
	m.mu.Unlock()
}

func v2DiscoveryCacheKey(params *DiscoverV2CapabilitiesParams) string {
	if params == nil {
		return ""
	}
	// Reload controls how the entry is populated, not which inventory it
	// identifies (Rust #62675 DiscoveryCacheKey).
	keyParams := *params
	keyParams.ForceReload = false
	data, err := json.Marshal(&keyParams)
	if err != nil {
		return ""
	}
	return string(data)
}
