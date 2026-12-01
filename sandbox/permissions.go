package sandbox

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"codex_go/utils"

	"github.com/bmatcuk/doublestar/v4"
)

const (
	BuiltInPermissionProfileReadOnly         = "read-only"
	BuiltInPermissionProfileWorkspace        = "workspace"
	BuiltInPermissionProfileDangerFullAccess = "danger-full-access"
)

type ActivePermissionProfile struct {
	ID      string
	Extends string
}

func (p *ActivePermissionProfile) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID      string  `json:"id"`
		Extends *string `json:"extends"`
	}{
		ID:      p.ID,
		Extends: stringPtrIfNotEmpty(p.Extends),
	})
}

type PermissionProfile struct {
	Disabled          bool
	SandboxPolicy     *SandboxPolicy
	NetworkEnabled    bool
	DeniedReadEntries []FileSystemSandboxEntry `json:"denyReadEntries,omitempty"`

	runtimeJSON string
}

type AdditionalPermissionProfile struct {
	Network *bool
	// FileSystem lists the additional write roots.
	FileSystem []string
	// ReadFileSystem lists the additional read-only roots (Rust's
	// `fileSystem.read`). A read grant must stay a read grant: the runtime's
	// internal shell-snapshot grant needs exactly one read root and must not
	// silently become a write root.
	ReadFileSystem []string
}

func (p *AdditionalPermissionProfile) UnmarshalJSON(data []byte) error {
	var raw struct {
		Network *struct {
			Enabled *bool `json:"enabled"`
		} `json:"network"`
		FileSystem *struct {
			Read  []string `json:"read"`
			Write []string `json:"write"`
		} `json:"fileSystem"`
		FileSystemSnake *struct {
			Read  []string `json:"read"`
			Write []string `json:"write"`
		} `json:"file_system"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Network = nil
	if raw.Network != nil && raw.Network.Enabled != nil {
		value := *raw.Network.Enabled
		p.Network = &value
	}
	p.FileSystem = nil
	p.ReadFileSystem = nil
	appendRoots := func(read []string, write []string) {
		p.ReadFileSystem = append(p.ReadFileSystem, read...)
		p.FileSystem = append(p.FileSystem, write...)
	}
	if raw.FileSystem != nil {
		appendRoots(raw.FileSystem.Read, raw.FileSystem.Write)
	}
	if raw.FileSystemSnake != nil {
		appendRoots(raw.FileSystemSnake.Read, raw.FileSystemSnake.Write)
	}
	return nil
}

func (p *AdditionalPermissionProfile) MarshalJSON() ([]byte, error) {
	var network *AdditionalNetworkPermissions
	if p.Network != nil {
		network = &AdditionalNetworkPermissions{Enabled: p.Network}
	}
	var fileSystem *AdditionalFileSystemPermissions
	if p.FileSystem != nil || p.ReadFileSystem != nil {
		fileSystem = &AdditionalFileSystemPermissions{
			Read:  append([]string(nil), p.ReadFileSystem...),
			Write: append([]string(nil), p.FileSystem...),
		}
	}
	return json.Marshal(struct {
		Network    *AdditionalNetworkPermissions    `json:"network"`
		FileSystem *AdditionalFileSystemPermissions `json:"fileSystem"`
	}{
		Network:    network,
		FileSystem: fileSystem,
	})
}

type ApprovalPreset struct {
	ID                      string
	Label                   string
	Description             string
	Approval                AskForApproval
	ActivePermissionProfile ActivePermissionProfile
	PermissionProfile       PermissionProfile
}

type SandboxPermissions string

const (
	SandboxPermissionsUseDefault                SandboxPermissions = "use_default"
	SandboxPermissionsRequireEscalated          SandboxPermissions = "require_escalated"
	SandboxPermissionsWithAdditionalPermissions SandboxPermissions = "with_additional_permissions"
)

func ReadOnlyPermissionProfile() PermissionProfile {
	return PermissionProfile{SandboxPolicy: NewReadOnlyPolicy()}
}

func WorkspaceWritePermissionProfile() PermissionProfile {
	return PermissionProfile{SandboxPolicy: NewWorkspaceWritePolicy()}
}

func FullAccessPermissionProfile() PermissionProfile {
	return PermissionProfile{Disabled: true, SandboxPolicy: NewDangerFullAccessPolicy(), NetworkEnabled: true}
}

func BuiltinApprovalPresets() []ApprovalPreset {
	return []ApprovalPreset{
		{
			ID:          "read-only",
			Label:       "Read Only",
			Description: "Codex can read files in the current workspace. Approval is required to edit files or access the internet.",
			Approval:    ApprovalOnRequest,
			ActivePermissionProfile: ActivePermissionProfile{
				ID: BuiltInPermissionProfileReadOnly,
			},
			PermissionProfile: ReadOnlyPermissionProfile(),
		},
		{
			ID:          "auto",
			Label:       "Default",
			Description: "Codex can read and edit files in the current workspace, and run commands. Approval is required to access the internet or edit other files.",
			Approval:    ApprovalOnRequest,
			ActivePermissionProfile: ActivePermissionProfile{
				ID: BuiltInPermissionProfileWorkspace,
			},
			PermissionProfile: WorkspaceWritePermissionProfile(),
		},
		{
			ID:          "full-access",
			Label:       "Full Access",
			Description: "Codex can edit files outside this workspace and access the internet without asking for approval.",
			Approval:    ApprovalNever,
			ActivePermissionProfile: ActivePermissionProfile{
				ID: BuiltInPermissionProfileDangerFullAccess,
			},
			PermissionProfile: FullAccessPermissionProfile(),
		},
	}
}

func BuiltinPermissionProfileForActivePermissionProfile(active *ActivePermissionProfile) (*PermissionProfile, bool) {
	if active == nil || active.Extends != "" {
		return nil, false
	}
	var profile PermissionProfile
	switch active.ID {
	case BuiltInPermissionProfileReadOnly:
		profile = ReadOnlyPermissionProfile()
	case BuiltInPermissionProfileWorkspace:
		profile = WorkspaceWritePermissionProfile()
	case BuiltInPermissionProfileDangerFullAccess:
		profile = FullAccessPermissionProfile()
	default:
		return nil, false
	}
	return &profile, true
}

func (p *PermissionProfile) LegacySandboxPolicy() *SandboxPolicy {
	if p == nil {
		return NewReadOnlyPolicy()
	}
	if p.Disabled {
		return NewDangerFullAccessPolicy()
	}
	if p.SandboxPolicy == nil {
		return NewReadOnlyPolicy()
	}
	return p.SandboxPolicy
}

// CompatibilityWritableRoots mirrors Rust's
// `compatibility_writable_roots_for_permission_profile` (#61784): the legacy
// writable-root projection of the profile, including the workspace-write
// fallback roots the sandbox mounts.
func (p *PermissionProfile) CompatibilityWritableRoots(cwd string) []WritableRoot {
	return p.LegacySandboxPolicy().GetWritableRootsWithCWD(cwd)
}

func (p *PermissionProfile) AllowsNetwork() bool {
	if p == nil {
		return false
	}
	if p.Disabled || p.NetworkEnabled {
		return true
	}
	return p.SandboxPolicy != nil && p.SandboxPolicy.HasFullNetworkAccess()
}

func (p *PermissionProfile) HasDenyReadEntries() bool {
	return p.HasDenyReadEntriesForConvention(utils.NativePathConvention())
}

// HasDenyReadEntriesForConvention reports whether the profile carries a
// read denial that applies on an executor using the given path convention.
// `:slash_tmp` is symbolic only on POSIX executors; an unknown convention keeps
// it as a restriction (Rust #46122 fails closed).
func (p *PermissionProfile) HasDenyReadEntriesForConvention(convention utils.PathConvention) bool {
	if p == nil {
		return false
	}
	for _, entry := range p.DeniedReadEntries {
		if convention == utils.ConventionWindows && isSymbolicSlashTmpPath(entry.Path) {
			continue
		}
		return true
	}
	return false
}

// DeniesReadPath reports whether the profile's explicit deny-read entries
// reject the given filesystem path. Path entries match after cleaning, and
// glob entries are matched with forward-slash normalization.
func (p *PermissionProfile) DeniesReadPath(path string) bool {
	if p == nil {
		return false
	}
	normalized := filepath.ToSlash(filepath.Clean(path))
	for _, entry := range p.DeniedReadEntries {
		if !strings.EqualFold(string(entry.Access), string(FileSystemAccessDeny)) {
			continue
		}
		switch entry.Path.Type {
		case "path", "":
			candidate := filepath.ToSlash(filepath.Clean(entry.Path.Path))
			if strings.EqualFold(normalized, candidate) {
				return true
			}
		case "glob_pattern":
			// Patterns are stored in the host's native spelling, while paths are
			// compared with forward slashes. Normalize the pattern the same way
			// so a Windows deny glob matches (Rust's ReadDenyMatcher does this).
			if ok, _ := doublestar.Match(filepath.ToSlash(entry.Path.Pattern), normalized); ok {
				return true
			}
		}
	}
	return false
}

// IntersectWithReadOnly downgrades the profile's filesystem grants to
// read-only access and restricts network access, mirroring Rust's
// `PermissionProfile::intersect_with_read_only`. A restricted policy keeps its
// entries with every write downgraded to read, so a scoped read allowlist is
// preserved instead of widening to full-disk reads. An unrestricted policy
// intersects to the canonical read-only profile. External enforcement returns
// nil because it belongs to a separate boundary (Rust #38377).
func (p *PermissionProfile) IntersectWithReadOnly() *PermissionProfile {
	if p == nil {
		return nil
	}
	raw, err := RuntimePermissionProfileJSON(*p)
	if err != nil {
		return nil
	}
	var wire rustPermissionProfileWire
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(wire.Type)) {
	case "external":
		return nil
	case "disabled":
		readOnly := ReadOnlyPermissionProfile()
		return &readOnly
	case "managed", "":
	default:
		return nil
	}
	if wire.FileSys == nil || strings.EqualFold(wire.FileSys.Type, "unrestricted") {
		readOnly := ReadOnlyPermissionProfile()
		return &readOnly
	}
	entries := make([]rustPermissionFilesystemEntry, 0, len(wire.FileSys.Entries))
	for _, entry := range wire.FileSys.Entries {
		if strings.EqualFold(entry.Access, string(FileSystemAccessWrite)) {
			entry.Access = string(FileSystemAccessRead)
		}
		entries = append(entries, entry)
	}
	intersected := rustPermissionProfileWire{
		Type: "managed",
		FileSys: &rustPermissionFilesystem{
			Type:             "restricted",
			Entries:          entries,
			GlobScanMaxDepth: cloneSandboxIntPtr(wire.FileSys.GlobScanMaxDepth),
		},
		Network: string(NetworkRestricted),
	}
	data, err := json.Marshal(intersected)
	if err != nil {
		return nil
	}
	profile, err := ParseRuntimePermissionProfileJSON(string(data))
	if err != nil {
		return nil
	}
	return profile
}

func cloneSandboxIntPtr(value *int) *int {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func UnsandboxedExecutionAllowed(profile *PermissionProfile) bool {
	return profile == nil || !profile.HasDenyReadEntries()
}

func SandboxPermissionsPreservingDeniedReads(permissions SandboxPermissions, profile *PermissionProfile) SandboxPermissions {
	if permissions == SandboxPermissionsRequireEscalated && !UnsandboxedExecutionAllowed(profile) {
		return SandboxPermissionsUseDefault
	}
	return permissions
}

func (p *SandboxPermissions) UsesAdditionalPermissions() bool {
	return p != nil && *p == SandboxPermissionsWithAdditionalPermissions
}

func NormalizeAndValidateAdditionalPermissions(
	additionalPermissionsAllowed bool,
	approvalPolicy AskForApproval,
	sandboxPermissions SandboxPermissions,
	additionalPermissions *AdditionalPermissionProfile,
	permissionsPreapproved bool,
	cwd string,
) (*AdditionalPermissionProfile, error) {
	usesAdditionalPermissions := sandboxPermissions == SandboxPermissionsWithAdditionalPermissions
	if !permissionsPreapproved && !additionalPermissionsAllowed && (usesAdditionalPermissions || additionalPermissions != nil) {
		return nil, fmt.Errorf("additional permissions are disabled; enable exec_permission_approvals before using with_additional_permissions")
	}
	if usesAdditionalPermissions {
		if !permissionsPreapproved && approvalPolicy != ApprovalOnRequest {
			return nil, fmt.Errorf("approval policy is %s; reject command - you cannot request additional permissions unless the approval policy is on-request", approvalPolicy)
		}
		if additionalPermissions == nil {
			return nil, fmt.Errorf("missing additional_permissions; provide at least one of network or file_system when using with_additional_permissions")
		}
		normalized, err := NormalizeAdditionalPermissions(*additionalPermissions, cwd)
		if err != nil {
			return nil, err
		}
		if normalized.IsEmpty() {
			return nil, fmt.Errorf("additional_permissions must include at least one requested permission in network or file_system")
		}
		return &normalized, nil
	}
	if additionalPermissions != nil {
		return nil, fmt.Errorf("additional_permissions requires sandbox_permissions set to with_additional_permissions")
	}
	return nil, nil
}

func NormalizeAdditionalPermissions(profile AdditionalPermissionProfile, cwd string) (AdditionalPermissionProfile, error) {
	out := AdditionalPermissionProfile{Network: profile.Network}
	normalize := func(paths []string) ([]string, error) {
		normalized := []string{}
		seen := map[string]bool{}
		for _, path := range paths {
			if err := requireNonEmpty(path, "file_system permission path"); err != nil {
				return nil, err
			}
			if !filepath.IsAbs(path) && cwd != "" {
				path = filepath.Join(cwd, path)
			}
			path = cleanAbs(path)
			if !seen[path] {
				seen[path] = true
				normalized = append(normalized, path)
			}
		}
		return normalized, nil
	}
	normalizedWrite, err := normalize(profile.FileSystem)
	if err != nil {
		return AdditionalPermissionProfile{}, err
	}
	normalizedRead, err := normalize(profile.ReadFileSystem)
	if err != nil {
		return AdditionalPermissionProfile{}, err
	}
	out.FileSystem = normalizedWrite
	out.ReadFileSystem = normalizedRead
	return out, nil
}

func (p *AdditionalPermissionProfile) IsEmpty() bool {
	return p == nil || (p.Network == nil && len(p.FileSystem) == 0 && len(p.ReadFileSystem) == 0)
}

// NormalizeAdditionalPermissionsForExecutor resolves read/write grants against
// the executor cwd. Rust #42314 carries the request cwd as the target
// environment's native representation and converts the preserved value back to
// a PathUri when materializing grants, so a foreign-convention cwd must not be
// joined with host path rules.
func NormalizeAdditionalPermissionsForExecutor(profile AdditionalPermissionProfile, cwd string) (AdditionalPermissionProfile, error) {
	if !additionalPermissionsUseExecutorConvention(cwd) {
		return NormalizeAdditionalPermissions(profile, cwd)
	}
	convention := utils.NativePathConvention()
	nativeCWD := cwd
	if cwdURI, ok := utils.InferredPathURI(cwd); ok {
		if inferred, ok := cwdURI.InferConvention(); ok {
			convention = inferred
		}
		// The convention resolver joins native spellings, so a URI-form cwd is
		// rendered into the executor's native representation first.
		if native := cwdURI.NativePathString(); native != "" {
			nativeCWD = native
		}
	}
	return NormalizeAdditionalPermissionsForConvention(profile, nativeCWD, convention)
}

// NormalizeAdditionalPermissionsForConvention resolves grants under the given
// executor path convention. A grant already spelled with another convention is
// rejected instead of silently reinterpreted (Rust #42314 fails closed when a
// permission path does not match the executor cwd).
func NormalizeAdditionalPermissionsForConvention(profile AdditionalPermissionProfile, cwd string, convention utils.PathConvention) (AdditionalPermissionProfile, error) {
	if convention == "" {
		return NormalizeAdditionalPermissions(profile, cwd)
	}
	out := AdditionalPermissionProfile{Network: profile.Network}
	normalize := func(paths []string) ([]string, error) {
		normalized := []string{}
		seen := map[string]bool{}
		for _, path := range paths {
			if err := requireNonEmpty(path, "file_system permission path"); err != nil {
				return nil, err
			}
			if uri, ok := utils.InferredPathURI(path); ok {
				if inferred, ok := uri.InferConvention(); ok && inferred != convention {
					return nil, fmt.Errorf("permission path %q does not match executor cwd %q", path, cwd)
				}
			}
			resolved := resolvePermissionPathForConvention(FileSystemPath{Type: "path", Path: path}, cwd, convention)
			if resolved == "" {
				return nil, fmt.Errorf("permission path %q does not match executor cwd %q", path, cwd)
			}
			if !seen[resolved] {
				seen[resolved] = true
				normalized = append(normalized, resolved)
			}
		}
		return normalized, nil
	}
	normalizedWrite, err := normalize(profile.FileSystem)
	if err != nil {
		return AdditionalPermissionProfile{}, err
	}
	normalizedRead, err := normalize(profile.ReadFileSystem)
	if err != nil {
		return AdditionalPermissionProfile{}, err
	}
	out.FileSystem = normalizedWrite
	out.ReadFileSystem = normalizedRead
	return out, nil
}

// additionalPermissionsUseExecutorConvention reports whether grants for this
// cwd must be resolved with the executor convention: either the cwd is spelled
// as a path URI, or its convention differs from the host's.
func additionalPermissionsUseExecutorConvention(cwd string) bool {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return false
	}
	if strings.Contains(cwd, "://") {
		return true
	}
	cwdURI, ok := utils.InferredPathURI(cwd)
	if !ok {
		return false
	}
	convention, ok := cwdURI.InferConvention()
	return ok && convention != utils.NativePathConvention()
}

func MergePermissionProfiles(left, right *AdditionalPermissionProfile) *AdditionalPermissionProfile {
	if left == nil && right == nil {
		return nil
	}
	network := (*bool)(nil)
	if left != nil && left.Network != nil {
		value := *left.Network
		network = &value
	}
	if right != nil && right.Network != nil {
		value := *right.Network
		network = &value
	}
	var paths []string
	var readPaths []string
	seen := map[string]bool{}
	seenRead := map[string]bool{}
	appendPaths := func(profile *AdditionalPermissionProfile) {
		if profile == nil {
			return
		}
		for _, path := range profile.FileSystem {
			cleaned := cleanAbs(path)
			if cleaned != "" && !seen[cleaned] {
				seen[cleaned] = true
				paths = append(paths, cleaned)
			}
		}
		for _, path := range profile.ReadFileSystem {
			cleaned := cleanAbs(path)
			if cleaned != "" && !seenRead[cleaned] {
				seenRead[cleaned] = true
				readPaths = append(readPaths, cleaned)
			}
		}
	}
	appendPaths(left)
	appendPaths(right)
	return &AdditionalPermissionProfile{Network: network, FileSystem: paths, ReadFileSystem: readPaths}
}
