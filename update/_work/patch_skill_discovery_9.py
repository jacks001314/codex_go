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

# cache entry carries the effective config that produced the snapshot
replace_once(
    "appserver/skills.go",
    go("""
type skillsCacheEntry struct {
    skills             []SkillsListEntry
    errors             []SkillErrorInfo
    systemRoot         string
    systemRootTimedOut bool
}"""),
    go("""
type skillsCacheEntry struct {
    skills             []SkillsListEntry
    errors             []SkillErrorInfo
    systemRoot         string
    systemRootTimedOut bool
    configEntries      []ConfigEntry
}"""),
)

replace_once(
    "appserver/skills.go",
    go("""
    // SystemRoot is the canonical path of the first system skill root and
    // SystemRootTimedOut records that resolving it timed out (Rust #70175/#70337
    // HostSkillRootSnapshot.root and root_timed_out). Deduplicating bundled
    // skills uses both to keep honoring path-based opt-outs.
    SystemRoot         string `json:"-"`
    SystemRootTimedOut bool   `json:"-"`
}"""),
    go("""
    // SystemRoot is the canonical path of the first system skill root and
    // SystemRootTimedOut records that resolving it timed out (Rust #70175/#70337
    // HostSkillRootSnapshot.root and root_timed_out). Deduplicating bundled
    // skills uses both to keep honoring path-based opt-outs.
    SystemRoot         string `json:"-"`
    SystemRootTimedOut bool   `json:"-"`
    // effectiveConfig is the merged skill config the listing applied, used to
    // resolve opt-outs for a bundled skill whose own root failed to load.
    effectiveConfig []ConfigEntry
}"""),
)

replace_once(
    "appserver/skills.go",
    go("""
            response := skillsListResponse(cloneSkills(cached.skills), cloneSkillErrors(cached.errors), params.CWDs, bundledEnabled)
            response.SystemRoot = cached.systemRoot
            response.SystemRootTimedOut = cached.systemRootTimedOut
            return response, nil"""),
    go("""
            response := skillsListResponse(cloneSkills(cached.skills), cloneSkillErrors(cached.errors), params.CWDs, bundledEnabled)
            response.SystemRoot = cached.systemRoot
            response.SystemRootTimedOut = cached.systemRootTimedOut
            response.effectiveConfig = cloneConfigEntries(cached.configEntries)
            return response, nil"""),
)

replace_once(
    "appserver/skills.go",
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
    return response, nil"""),
    go("""
    s.cacheSkillsLocked(key, skillsCacheEntry{
        skills:             cloneSkills(entries),
        errors:             cloneSkillErrors(skillErrors),
        systemRoot:         systemRoot,
        systemRootTimedOut: systemRootTimedOut,
        configEntries:      cloneConfigEntries(configEntries),
    })
    response := skillsListResponse(entries, skillErrors, params.CWDs, bundledEnabled)
    response.SystemRoot = systemRoot
    response.SystemRootTimedOut = systemRootTimedOut
    response.effectiveConfig = cloneConfigEntries(configEntries)
    return response, nil"""),
)
print("ok")
