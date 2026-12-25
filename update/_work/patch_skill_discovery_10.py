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

# 1) host_skill_provider.go
replace_once(
    "appserver/host_skill_provider.go",
    go("""
    response, err := r.services.Skills.List(listParams)
    if err != nil {
        return nil, nil, err
    }
    entries := cloneSkills(response.Skills)"""),
    go("""
    response, err := r.services.Skills.List(listParams)
    if err != nil {
        return nil, nil, err
    }
    entries := cloneSkills(response.Skills)
    systemRoot := response.SystemRoot
    systemRootTimedOut := response.SystemRootTimedOut
    configEntries := cloneConfigEntries(response.effectiveConfig)"""),
)

replace_once(
    "appserver/host_skill_provider.go",
    go("""
    entries = dedupBundledAndHostedSkills(entries)
    warnings := make([]string, 0, len(response.Errors))"""),
    go("""
    entries = dedupBundledAndHostedSkills(entries, configEntries, systemRoot, systemRootTimedOut)
    warnings := make([]string, 0, len(response.Errors))"""),
)

# 2) runtime_router.go handleSkillsList
replace_once(
    "appserver/runtime_router.go",
    go("""
    entries := append(cloneSkills(response.Skills), pluginEntries...)
    entries = dedupeSkillsByPath(entries)
    entries = dedupBundledAndHostedSkills(entries)"""),
    go("""
    entries := append(cloneSkills(response.Skills), pluginEntries...)
    entries = dedupeSkillsByPath(entries)
    configEntries := cloneConfigEntries(response.effectiveConfig)
    entries = dedupBundledAndHostedSkills(entries, configEntries, response.SystemRoot, response.SystemRootTimedOut)"""),
)

# 3) runtime_router.go skillMetadataForMCPRequirements
replace_once(
    "appserver/runtime_router.go",
    go("""
    var entries []SkillsListEntry
    if !skipHostSkillDiscovery {
        response, err := r.services.Skills.List(listParams)
        if err != nil || response == nil {
            return nil
        }
        entries = cloneSkills(response.Skills)
    }
    if !skipHostSkillDiscovery && (r.services.WorkspaceCodexPluginsEnabled == nil || *r.services.WorkspaceCodexPluginsEnabled) {
        if pluginEntries, pluginErr := r.pluginSkillEntriesForRuntime(threadID); pluginErr == nil {
            if pluginEntries, pluginErr = r.services.Skills.applyConfigEntries(pluginEntries, listParams.Config); pluginErr == nil {
                entries = append(entries, pluginEntries...)
            }
        }
    }
    entries = dedupBundledAndHostedSkills(entries)"""),
    go("""
    var entries []SkillsListEntry
    systemRoot := ""
    systemRootTimedOut := false
    var configEntries []ConfigEntry
    if !skipHostSkillDiscovery {
        response, err := r.services.Skills.List(listParams)
        if err != nil || response == nil {
            return nil
        }
        entries = cloneSkills(response.Skills)
        systemRoot = response.SystemRoot
        systemRootTimedOut = response.SystemRootTimedOut
        configEntries = cloneConfigEntries(response.effectiveConfig)
    }
    if !skipHostSkillDiscovery && (r.services.WorkspaceCodexPluginsEnabled == nil || *r.services.WorkspaceCodexPluginsEnabled) {
        if pluginEntries, pluginErr := r.pluginSkillEntriesForRuntime(threadID); pluginErr == nil {
            if pluginEntries, pluginErr = r.services.Skills.applyConfigEntries(pluginEntries, listParams.Config); pluginErr == nil {
                entries = append(entries, pluginEntries...)
            }
        }
    }
    entries = dedupBundledAndHostedSkills(entries, configEntries, systemRoot, systemRootTimedOut)"""),
)

# 4) turn_runtime.go instructionsWithSkillsContextForTurn
replace_once(
    "appserver/turn_runtime.go",
    go("""
    var skillEntries []SkillsListEntry
    if !skipHostSkillDiscovery {
        response, err := r.services.Skills.List(listParams)
        if err != nil {
            return "", nil, nil, err
        }
        hostWarnings := make([]string, 0, len(response.Errors))
        for _, skillErr := range response.Errors {
            hostWarnings = append(hostWarnings, fmt.Sprintf("Failed to load skill at %s: %s", skillErr.Path, skillErr.Message))
        }
        r.notifySkillWarnings(threadID, hostWarnings)
        skillEntries = cloneSkills(response.Skills)
    }"""),
    go("""
    var skillEntries []SkillsListEntry
    systemRoot := ""
    systemRootTimedOut := false
    var configEntries []ConfigEntry
    if !skipHostSkillDiscovery {
        response, err := r.services.Skills.List(listParams)
        if err != nil {
            return "", nil, nil, err
        }
        hostWarnings := make([]string, 0, len(response.Errors))
        for _, skillErr := range response.Errors {
            hostWarnings = append(hostWarnings, fmt.Sprintf("Failed to load skill at %s: %s", skillErr.Path, skillErr.Message))
        }
        r.notifySkillWarnings(threadID, hostWarnings)
        skillEntries = cloneSkills(response.Skills)
        systemRoot = response.SystemRoot
        systemRootTimedOut = response.SystemRootTimedOut
        configEntries = cloneConfigEntries(response.effectiveConfig)
    }"""),
)

replace_once(
    "appserver/turn_runtime.go",
    go("""
    skillEntries = dedupBundledAndHostedSkills(skillEntries)
    hostSkillEntries := cloneSkills(skillEntries)"""),
    go("""
    skillEntries = dedupBundledAndHostedSkills(skillEntries, configEntries, systemRoot, systemRootTimedOut)
    hostSkillEntries := cloneSkills(skillEntries)"""),
)
print("ok")
