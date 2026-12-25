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

replace_once(
    "appserver/skills.go",
    go("""
        // Rust fallback path: system_root/<name>/SKILL.md.
        bundledPath := ""
        relativePath := filepath.Join(replacement.name, SkillFilename)
        if bundledIndex >= 0 {
            bundledPath = out[bundledIndex].Path
        } else if strings.TrimSpace(systemRoot) != "" {
            bundledPath = filepath.Join(strings.TrimSpace(systemRoot), relativePath)
        }
        isDisabledPath := func(path string) bool {
            if path == "" {
                return false
            }
            key := skillPathIdentityKey(path)
            return key != "" && skillPathDisabledByConfig(out, key)
        }
        disabled = disabled || isDisabledPath(bundledPath)
        if !disabled && systemRootTimedOut {
            // The system root could not be canonicalized, so also honor a path
            // opt-out naming another spelling of the expected bundled path.
            disabled = hostedBundledPathOptOut(out, replacement.name, relativePath)
        }"""),
    go("""
        // Rust #70175/#70337: the bundled skill still owns its name and path
        // opt-outs even when a timeout kept it out of the scan, so fall back to
        // its expected path under the system root.
        relativePath := pathpkg.Join(replacement.name, SkillFilename)
        bundledPath := ""
        if bundledIndex >= 0 {
            bundledPath = string(out[bundledIndex].Path)
        } else if strings.TrimSpace(systemRoot) != "" {
            bundledPath = filepath.Join(strings.TrimSpace(systemRoot), filepath.FromSlash(relativePath))
        }
        disabled = disabled || skillConfigDisablesPath(configEntries, replacement.name, bundledPath)
        if !disabled && systemRootTimedOut {
            // The system root could not be canonicalized, so also honor a path
            // opt-out naming another spelling of the expected bundled path.
            for _, entry := range configEntries {
                if strings.TrimSpace(entry.Path) == "" {
                    continue
                }
                if !skillPathHasSuffix(entry.Path, relativePath) {
                    continue
                }
                if skillConfigDisablesPath(configEntries, replacement.name, entry.Path) {
                    disabled = true
                    break
                }
            }
        }"""),
)

replace_once(
    "appserver/skills.go",
    go("""
func dedupBundledAndHostedSkills(entries []SkillsListEntry, systemRoot string, systemRootTimedOut bool) []SkillsListEntry {"""),
    go("""
func dedupBundledAndHostedSkills(entries []SkillsListEntry, configEntries []ConfigEntry, systemRoot string, systemRootTimedOut bool) []SkillsListEntry {"""),
)

# helpers next to applyConfig
replace_once(
    "appserver/skills.go",
    go("""
func parseSkillFrontmatter(contents string, defaultName string) (*parsedSkillFrontmatter, bool) {"""),
    go("""
// skillConfigDisablesPath mirrors Rust SkillConfigRules::resolve_disabled_paths
// for a single (name, path) pair: rules apply in order and later rules win.
func skillConfigDisablesPath(config []ConfigEntry, name string, targetPath string) bool {
    if strings.TrimSpace(targetPath) == "" {
        return false
    }
    targetKey := skillPathIdentityKey(targetPath)
    disabled := false
    for _, cfg := range config {
        if path := strings.TrimSpace(cfg.Path); path != "" {
            if targetKey != "" && skillPathIdentityKey(path) == targetKey {
                disabled = !cfg.Enabled
            }
            continue
        }
        if strings.TrimSpace(cfg.Name) == name {
            disabled = !cfg.Enabled
        }
    }
    return disabled
}

// skillPathHasSuffix reports whether a configured path names a file under a
// skills root with the given slash-separated suffix (Rust Path::ends_with).
func skillPathHasSuffix(candidate string, suffix string) bool {
    normalized := filepath.ToSlash(filepath.Clean(strings.TrimSpace(candidate)))
    suffix = strings.Trim(pathpkg.Clean(suffix), "/")
    if normalized == "" || suffix == "" {
        return false
    }
    if strings.EqualFold(normalized, suffix) {
        return true
    }
    if strings.HasSuffix(normalized, "/"+suffix) {
        return true
    }
    return runtime.GOOS == "windows" && strings.HasSuffix(strings.ToLower(normalized), "/"+strings.ToLower(suffix))
}

func parseSkillFrontmatter(contents string, defaultName string) (*parsedSkillFrontmatter, bool) {"""),
)
print("ok")
