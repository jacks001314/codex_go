package sandbox

import (
	"encoding/json"
	"errors"
	"strings"
)

// HasTmpdirEntry reports whether the profile carries a `:tmpdir` path, which a
// sandbox binder resolves from the executor environment at launch time.
func HasTmpdirEntry(profile PermissionProfile) bool {
	wire, err := runtimePermissionProfileWire(profile)
	if err != nil || wire.FileSys == nil {
		return false
	}
	for _, entry := range wire.FileSys.Entries {
		if entry.Path.Type == "special" && strings.EqualFold(entry.Path.Value.Kind, "tmpdir") {
			return true
		}
	}
	return false
}

// WithResolvedTmpdir returns a copy of the profile whose `:tmpdir` entries are
// frozen to the given absolute path. The exec-server uses this when a relative
// TMPDIR must be resolved against the executor's cwd before the helper starts
// at the filesystem root (Rust #64976).
func WithResolvedTmpdir(profile PermissionProfile, resolved string) (*PermissionProfile, error) {
	resolved = strings.TrimSpace(resolved)
	if resolved == "" {
		return nil, errors.New("resolved tmpdir is required")
	}
	wire, err := runtimePermissionProfileWire(profile)
	if err != nil {
		return nil, err
	}
	if wire.FileSys == nil {
		return nil, errors.New("permission profile has no restricted filesystem")
	}
	changed := false
	for index, entry := range wire.FileSys.Entries {
		if entry.Path.Type != "special" || !strings.EqualFold(entry.Path.Value.Kind, "tmpdir") {
			continue
		}
		wire.FileSys.Entries[index].Path = rustPermissionFilesystemPath{Type: "path", Path: resolved}
		changed = true
	}
	if !changed {
		clone := profile
		return &clone, nil
	}
	data, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	return ParseRuntimePermissionProfileJSON(string(data))
}

// RuntimeGlobScanMaxDepth returns the deny-glob expansion limit carried by the
// profile's canonical runtime representation. A nil depth means the scan is
// unbounded, matching Rust's `Option<usize>`.
func RuntimeGlobScanMaxDepth(profile PermissionProfile) *int {
	wire, err := runtimePermissionProfileWire(profile)
	if err != nil || wire.FileSys == nil {
		return nil
	}
	return cloneSandboxIntPtr(wire.FileSys.GlobScanMaxDepth)
}

// RuntimeHasDenyGlobEntries reports whether the profile denies reads through at
// least one glob pattern. Only such policies contribute a scan depth when two
// deny policies are merged (Rust #64829).
func RuntimeHasDenyGlobEntries(profile PermissionProfile) bool {
	wire, err := runtimePermissionProfileWire(profile)
	if err != nil || wire.FileSys == nil {
		return false
	}
	for _, entry := range wire.FileSys.Entries {
		if strings.EqualFold(entry.Access, string(FileSystemAccessDeny)) && entry.Path.Type == "glob_pattern" {
			return true
		}
	}
	return false
}

// WithRuntimeGlobScanMaxDepth returns a copy of the profile whose canonical
// representation carries the given deny-glob expansion limit.
func WithRuntimeGlobScanMaxDepth(profile PermissionProfile, depth *int) (*PermissionProfile, error) {
	wire, err := runtimePermissionProfileWire(profile)
	if err != nil {
		return nil, err
	}
	if wire.FileSys == nil {
		if depth == nil {
			clone := profile
			return &clone, nil
		}
		return nil, errors.New("permission profile has no restricted filesystem to bound")
	}
	wire.FileSys.GlobScanMaxDepth = cloneSandboxIntPtr(depth)
	data, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	return ParseRuntimePermissionProfileJSON(string(data))
}

// MergeRuntimeGlobScanMaxDepth combines the deny-glob scan limits of two
// policies. Only a policy that denies a glob pattern contributes a limit; when
// both contribute, bounded limits use the larger depth and an unbounded limit
// keeps the scan unbounded (Rust #64829).
func MergeRuntimeGlobScanMaxDepth(left PermissionProfile, right PermissionProfile) *int {
	leftContributes := RuntimeHasDenyGlobEntries(left)
	rightContributes := RuntimeHasDenyGlobEntries(right)
	if !leftContributes && !rightContributes {
		return nil
	}
	leftDepth := RuntimeGlobScanMaxDepth(left)
	rightDepth := RuntimeGlobScanMaxDepth(right)
	if !leftContributes {
		leftDepth = nil
	}
	if !rightContributes {
		rightDepth = nil
	}
	if leftContributes && leftDepth == nil || rightContributes && rightDepth == nil {
		return nil
	}
	var merged int
	if leftDepth != nil {
		merged = *leftDepth
	}
	if rightDepth != nil && *rightDepth > merged {
		merged = *rightDepth
	}
	if merged == 0 {
		return nil
	}
	return &merged
}

func runtimePermissionProfileWire(profile PermissionProfile) (rustPermissionProfileWire, error) {
	raw, err := RuntimePermissionProfileJSON(profile)
	if err != nil {
		return rustPermissionProfileWire{}, err
	}
	var wire rustPermissionProfileWire
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return rustPermissionProfileWire{}, err
	}
	return wire, nil
}
