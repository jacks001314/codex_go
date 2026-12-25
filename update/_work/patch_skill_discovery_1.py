import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

TAB = "\t"

def go(src: str) -> str:
    lines = []
    for line in src.strip("\n").split("\n"):
        stripped = line.lstrip(" ")
        indent = len(line) - len(stripped)
        lines.append(TAB * (indent // 4) + stripped)
    return "\n".join(lines)

# R1: timeout helpers
replace_once(
    "appserver/skills.go",
    'var ErrInvalidSkillsRequest = errors.New("invalid skills request")\n\ntype SkillsListParams struct {',
    go("""
var ErrInvalidSkillsRequest = errors.New("invalid skills request")

// skillDiscoveryTimeout bounds each filesystem lookup during skill discovery
// (Rust #70175/#70337 with_discovery_timeout). It is a variable so tests can
// shorten the deadline.
var skillDiscoveryTimeout = 60 * time.Second

// errSkillDiscoveryTimeout is what a discovery lookup reports once it exceeds
// skillDiscoveryTimeout (Rust io::ErrorKind::TimedOut).
var errSkillDiscoveryTimeout = errors.New("timed out")

// withSkillDiscoveryTimeout runs one discovery filesystem operation under
// skillDiscoveryTimeout. A timed-out operation is abandoned, so the caller can
// skip the affected root or skill while healthy siblings still load.
func withSkillDiscoveryTimeout[T any](operation func() (T, error)) (T, error) {
    var zero T
    type outcome struct {
        value T
        err   error
    }
    results := make(chan outcome, 1)
    go func() {
        value, err := operation()
        results <- outcome{value: value, err: err}
    }()
    timer := time.NewTimer(skillDiscoveryTimeout)
    defer timer.Stop()
    select {
    case result := <-results:
        return result.value, result.err
    case <-timer.C:
        return zero, errSkillDiscoveryTimeout
    }
}

// skillDiscoveryStat, skillDiscoveryReadFile and skillDiscoveryEvalSymlinks
// are the bounded filesystem lookups every skill discovery path goes through.
func skillDiscoveryStat(access SkillFileSystem, path string) (os.FileInfo, error) {
    return withSkillDiscoveryTimeout(func() (os.FileInfo, error) {
        return skillFileSystemOrHost(access).Stat(path)
    })
}

func skillDiscoveryReadFile(access SkillFileSystem, path string) ([]byte, error) {
    return withSkillDiscoveryTimeout(func() ([]byte, error) {
        return skillFileSystemOrHost(access).ReadFile(path)
    })
}

func skillDiscoveryEvalSymlinks(access SkillFileSystem, path string) (string, error) {
    return withSkillDiscoveryTimeout(func() (string, error) {
        return skillFileSystemOrHost(access).EvalSymlinks(path)
    })
}

// canonicalizeSkillRoot mirrors Rust canonicalize_skill_root (#70337): resolve a
// skill root under the discovery timeout. A timeout is an error so the caller
// skips the root instead of falling back to an unresolved symlink, which could
// bypass a path-based opt-out; any other failure keeps the unresolved path.
func canonicalizeSkillRoot(access SkillFileSystem, path string) (string, error) {
    resolved, err := skillDiscoveryEvalSymlinks(access, path)
    if err == nil {
        return filepath.Clean(resolved), nil
    }
    if errors.Is(err, errSkillDiscoveryTimeout) {
        return "", errors.New("timed out resolving skill root")
    }
    return filepath.Clean(path), nil
}

// canonicalizeSkillPath mirrors Rust's per-skill canonicalize (#70337): a
// timed-out lookup must not fall back to the unresolved path, so it is an
// error; any other failure keeps the discovered path.
func canonicalizeSkillPath(access SkillFileSystem, path string) (string, error) {
    resolved, err := skillDiscoveryEvalSymlinks(access, path)
    if err == nil {
        return filepath.Clean(resolved), nil
    }
    if errors.Is(err, errSkillDiscoveryTimeout) {
        return "", errors.New("timed out resolving skill path")
    }
    return filepath.Clean(path), nil
}

// skillRootTimeoutError reports a root whose canonicalization timed out. Rust
// keeps root-level load errors even for the system scope, which per-skill
// errors drop.
func skillRootTimeoutError(path string, cwds []string, err error) SkillErrorInfo {
    return SkillErrorInfo{Path: filepath.Clean(path), Message: err.Error(), ApplicableCWDs: append([]string(nil), cwds...)}
}

type SkillsListParams struct {"""),
)

# R2: response fields
replace_once(
    "appserver/skills.go",
    go("""
type SkillsListResponse struct {
    Data   []SkillsListEntry `json:"data,omitempty"`
    Skills []SkillsListEntry `json:"skills"`
    Errors []SkillErrorInfo  `json:"-"`
}"""),
    go("""
type SkillsListResponse struct {
    Data   []SkillsListEntry `json:"data,omitempty"`
    Skills []SkillsListEntry `json:"skills"`
    Errors []SkillErrorInfo  `json:"-"`
    // SystemRoot is the canonical path of the first system skill root and
    // SystemRootTimedOut records that resolving it timed out (Rust #70175/#70337
    // HostSkillRootSnapshot.root and root_timed_out). Deduplicating bundled
    // skills uses both to keep honoring path-based opt-outs.
    SystemRoot         string `json:"-"`
    SystemRootTimedOut bool   `json:"-"`
}"""),
)

# R3: cache entry
replace_once(
    "appserver/skills.go",
    go("""
type skillsCacheEntry struct {
    skills []SkillsListEntry
    errors []SkillErrorInfo
}"""),
    go("""
type skillsCacheEntry struct {
    skills             []SkillsListEntry
    errors             []SkillErrorInfo
    systemRoot         string
    systemRootTimedOut bool
}"""),
)

# R4a: cache hit
replace_once(
    "appserver/skills.go",
    go("""
    if !params.ForceReload {
        if cached, ok := s.cache[key]; ok {
            s.touchCacheKeyLocked(key)
            return skillsListResponse(cloneSkills(cached.skills), cloneSkillErrors(cached.errors), params.CWDs, bundledEnabled), nil
        }
    }"""),
    go("""
    if !params.ForceReload {
        if cached, ok := s.cache[key]; ok {
            s.touchCacheKeyLocked(key)
            response := skillsListResponse(cloneSkills(cached.skills), cloneSkillErrors(cached.errors), params.CWDs, bundledEnabled)
            response.SystemRoot = cached.systemRoot
            response.SystemRootTimedOut = cached.systemRootTimedOut
            return response, nil
        }
    }"""),
)

# R4b: root loop
replace_once(
    "appserver/skills.go",
    go("""
    entries := make([]SkillsListEntry, 0)
    skillErrors := make([]SkillErrorInfo, 0)
    for rootOrder, root := range roots {
        found, foundErrors, err := discover(root, s.fileSystemForRoot(root, params.FileSystem))
        if err != nil {
            return nil, err
        }
        for i := range found {
            prefixPluginSkillNames(&found[i], root.PluginNamespace)
        }
        setSkillRootOrder(found, rootOrder)
        entries = append(entries, found...)
        skillErrors = append(skillErrors, foundErrors...)
    }"""),
    go("""
    entries := make([]SkillsListEntry, 0)
    skillErrors := make([]SkillErrorInfo, 0)
    systemRoot := ""
    systemRootTimedOut := false
    systemRootSeen := false
    for rootOrder, root := range roots {
        found, foundErrors, outcome, err := discoverSkillRoot(root, s.fileSystemForRoot(root, params.FileSystem))
        if err != nil {
            return nil, err
        }
        if !systemRootSeen && strings.EqualFold(strings.TrimSpace(root.Scope), "system") {
            systemRootSeen = true
            systemRoot = outcome.canonicalRoot
            systemRootTimedOut = outcome.timedOut
        }
        for i := range found {
            prefixPluginSkillNames(&found[i], root.PluginNamespace)
        }
        setSkillRootOrder(found, rootOrder)
        entries = append(entries, found...)
        skillErrors = append(skillErrors, foundErrors...)
    }"""),
)

# R4c: root order key
replace_once(
    "appserver/skills.go",
    go("""
            if strings.EqualFold(entries[i].Scope, scope) {
                key := canonicalSkillRootForIdentity(entries[i].Root)"""),
    go("""
            if strings.EqualFold(entries[i].Scope, scope) {
                // The root is already canonical from discovery (Rust snapshot.root).
                key := filepath.Clean(entries[i].Root)"""),
)

# R4d: cache store
replace_once(
    "appserver/skills.go",
    go("""
    s.cacheSkillsLocked(key, skillsCacheEntry{skills: cloneSkills(entries), errors: cloneSkillErrors(skillErrors)})
    return skillsListResponse(entries, skillErrors, params.CWDs, bundledEnabled), nil
}"""),
    go("""
    s.cacheSkillsLocked(key, skillsCacheEntry{
        skills:             cloneSkills(entries),
        errors:             cloneSkillErrors(skillErrors),
        systemRoot:         systemRoot,
        systemRootTimedOut: systemRootTimedOut,
    })
    response := skillsListResponse(entries, skillErrors, params.CWDs, bundledEnabled)
    response.SystemRoot = systemRoot
    response.SystemRootTimedOut = systemRootTimedOut
    return response, nil
}"""),
)
print("part1 ok")
