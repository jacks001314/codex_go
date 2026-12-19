package appserver

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

// createUniqueDirectory claims a fresh directory at a preferred absolute path,
// adding a suffix on collision (Rust #66359,
// app-server/src/request_processors/fs_processor/unique_directory.rs).
const (
	createUniqueDirectoryMaxBaseNameBytes  = 218
	createUniqueDirectoryMaxChildNameBytes = 255
	createUniqueDirectoryMaxChildren       = 16
	createUniqueDirectoryNumberedAttempts  = 100
	createUniqueDirectoryUUIDAttempts      = 5
)

// CreateUniqueDirectoryParams mirrors Rust FsCreateUniqueDirectoryParams in
// app-server-protocol/src/protocol/v2/fs.rs. Only the path is required; the
// optional fields may be absent or null.
type CreateUniqueDirectoryParams struct {
	// Path is the preferred absolute path; missing ancestors are created. The
	// final component can be up to 218 UTF-8 bytes. Collisions try -2 through
	// -100, then UUID suffixes.
	Path string `json:"path"`
	// ResolveSymlinksThrough is an absolute ancestor of Path through which
	// symlinks may be resolved. By default every component is traversed
	// without following symlinks.
	ResolveSymlinksThrough *string `json:"resolveSymlinksThrough"`
	// Subdirectories are up to 16 distinct immediate children to create after
	// the claim.
	Subdirectories []string `json:"subdirectories"`
}

// CreateUniqueDirectoryResponse mirrors Rust FsCreateUniqueDirectoryResponse.
type CreateUniqueDirectoryResponse struct {
	// Path is the absolute path of the newly claimed directory under the
	// resolved parent.
	Path string `json:"path"`
	// SubdirectoriesCreated reports whether every requested child exists,
	// including when none were requested.
	SubdirectoriesCreated bool `json:"subdirectoriesCreated"`
}

// CreateUniqueDirectory claims a unique directory for the requested params.
func (s *FSService) CreateUniqueDirectory(params *CreateUniqueDirectoryParams) (*CreateUniqueDirectoryResponse, error) {
	if params == nil {
		return nil, fmt.Errorf("%w: params are nil", ErrInvalidFSRequest)
	}
	return createUniqueDirectory(params)
}

func createUniqueDirectory(params *CreateUniqueDirectoryParams) (*CreateUniqueDirectoryResponse, error) {
	parent, baseName, err := prepareUniqueDirectory(params)
	if err != nil {
		return nil, uniqueDirectoryPrepareError{err: err}
	}
	return claimUniqueDirectory(parent, baseName, params.Subdirectories)
}

// uniqueDirectoryPrepareError reports that fs/createUniqueDirectory failed
// before any candidate name was claimed. Ancestors may already exist, so the
// field only guarantees that no claim was attempted (Rust #69012).
type uniqueDirectoryPrepareError struct {
	err error
}

func (e uniqueDirectoryPrepareError) Error() string { return e.err.Error() }

func (e uniqueDirectoryPrepareError) Unwrap() error { return e.err }

func (e uniqueDirectoryPrepareError) JSONRPCErrorData() map[string]any {
	return map[string]any{"directoryClaimAttempted": false}
}

// prepareUniqueDirectory performs every step before a candidate name is
// claimed: input validation, permitted redirect resolution and ancestor
// creation without following links.
func prepareUniqueDirectory(params *CreateUniqueDirectoryParams) (string, string, error) {
	parent, baseName, err := validateUniqueDirectoryInput(params.Path, params.ResolveSymlinksThrough, params.Subdirectories)
	if err != nil {
		return "", "", err
	}
	if params.ResolveSymlinksThrough != nil {
		// Only the explicitly named prefix may be redirected; everything below it
		// is created without following links.
		prefix := *params.ResolveSymlinksThrough
		if mkErr := os.MkdirAll(prefix, 0o755); mkErr != nil {
			return "", "", mkErr
		}
		resolved, resolveErr := resolveRealPath(prefix)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		if _, pathErr := validateUniqueDirectoryPath(resolved); pathErr != nil {
			// The resolved path must be representable in the response before a
			// name is claimed.
			return "", "", pathErr
		}
		parent = filepath.Join(resolved, parent)
	}
	// Everything below the anchor is created without following links
	// (Rust CreateDirectoryOptions{follow_symlinks: false}).
	if mkErr := mkdirAllNoFollow(parent); mkErr != nil {
		return "", "", mkErr
	}
	return parent, baseName, nil
}

func claimUniqueDirectory(parent string, baseName string, subdirectories []string) (*CreateUniqueDirectoryResponse, error) {
	candidates := make([]string, 0, 1+createUniqueDirectoryNumberedAttempts+createUniqueDirectoryUUIDAttempts)
	candidates = append(candidates, baseName)
	for number := 2; number <= createUniqueDirectoryNumberedAttempts; number++ {
		candidates = append(candidates, fmt.Sprintf("%s-%d", baseName, number))
	}
	for attempt := 0; attempt < createUniqueDirectoryUUIDAttempts; attempt++ {
		suffix, uuidErr := newUniqueDirectoryUUID()
		if uuidErr != nil {
			return nil, uuidErr
		}
		candidates = append(candidates, baseName+"-"+suffix)
	}

	for _, name := range candidates {
		path := filepath.Join(parent, name)
		// Exclusive mkdir is the claim. Only an existing entry advances to the
		// next name.
		switch claimErr := os.Mkdir(path, 0o755); {
		case claimErr == nil:
		case errors.Is(claimErr, fs.ErrExist):
			continue
		default:
			return nil, claimErr
		}
		subdirectoriesCreated := createUniqueDirectoryChildren(path, subdirectories)
		if verifyErr := verifyRealDirectory(path); verifyErr != nil {
			return nil, verifyErr
		}
		return &CreateUniqueDirectoryResponse{Path: path, SubdirectoriesCreated: subdirectoriesCreated}, nil
	}
	return nil, fmt.Errorf("%w: unable to create a unique directory", fs.ErrExist)
}

// createUniqueDirectoryChildren attempts every child and reports whether all of
// them were created. A failure keeps the claimed directory and the children that
// did succeed.
func createUniqueDirectoryChildren(path string, children []string) bool {
	complete := true
	for _, child := range children {
		childPath := filepath.Join(path, child)
		if err := os.Mkdir(childPath, 0o755); err != nil {
			complete = false
			continue
		}
		if err := verifyRealDirectory(childPath); err != nil {
			complete = false
		}
	}
	return complete
}

// mkdirAllNoFollow creates any missing ancestors of path while requiring every
// existing ancestor to be a real directory, so a redirect planted below the
// permitted prefix cannot be traversed.
func mkdirAllNoFollow(path string) error {
	volume := filepath.VolumeName(path)
	anchor := volume + string(filepath.Separator)
	if volume == "" {
		anchor = string(filepath.Separator)
	}
	relative, err := filepath.Rel(anchor, path)
	if err != nil {
		return err
	}
	current := anchor
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		switch {
		case statErr == nil:
			redirect, redirectErr := isDirectoryRedirect(current)
			if redirectErr != nil {
				return redirectErr
			}
			if !info.IsDir() || redirect {
				return fmt.Errorf("expected a real directory: %s", current)
			}
		case errors.Is(statErr, fs.ErrNotExist):
			if mkErr := os.Mkdir(current, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				return mkErr
			}
		default:
			return statErr
		}
	}
	return nil
}

func verifyRealDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	redirect, err := isDirectoryRedirect(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || redirect {
		return errors.New("expected a real directory")
	}
	return nil
}

// validateUniqueDirectoryInput returns the parent (relative to the prefix when
// one is supplied) and the preferred name.
func validateUniqueDirectoryInput(path string, prefix *string, children []string) (string, string, error) {
	raw, err := validateUniqueDirectoryPath(path)
	if err != nil {
		return "", "", err
	}
	parent := filepath.Dir(path)
	if parent == path || parent == "" {
		return "", "", jsonRPCInvalidRequest("path must have a parent directory")
	}
	trimmed := strings.TrimRight(raw, `/\`)
	baseName := trimmed
	if index := strings.LastIndexAny(trimmed, `/\`); index >= 0 {
		baseName = trimmed[index+1:]
	}
	// Reserve room for a hyphen and a 36-byte UUID within a 255-byte component.
	if len(baseName) > createUniqueDirectoryMaxBaseNameBytes || !validUniqueDirectoryName(baseName) {
		return "", "", jsonRPCInvalidRequest("path must end in a directory name of up to 218 bytes")
	}
	if len(children) > createUniqueDirectoryMaxChildren {
		return "", "", jsonRPCInvalidRequest("subdirectories must contain at most 16 distinct directory names of up to 255 bytes")
	}
	seen := make(map[string]bool, len(children))
	for _, child := range children {
		if len(child) > createUniqueDirectoryMaxChildNameBytes || !validUniqueDirectoryName(child) || seen[child] {
			return "", "", jsonRPCInvalidRequest("subdirectories must contain at most 16 distinct directory names of up to 255 bytes")
		}
		seen[child] = true
	}
	if prefix != nil {
		if _, err := validateUniqueDirectoryPath(*prefix); err != nil {
			return "", "", err
		}
		relative, relErr := filepath.Rel(*prefix, parent)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", "", jsonRPCInvalidRequest("path must be below resolveSymlinksThrough")
		}
		return relative, baseName, nil
	}
	return parent, baseName, nil
}

// validateUniqueDirectoryPath rejects non-absolute paths, parent traversal,
// embedded NULs and (on Windows) namespaces or components a directory claim
// cannot use.
func validateUniqueDirectoryPath(path string) (string, error) {
	// The claim has to be representable in the JSON response, so a resolved
	// redirect that is not valid UTF-8 is rejected before anything is created.
	if !utf8.ValidString(path) {
		return "", jsonRPCInvalidRequest("expected a UTF-8 path")
	}
	if path == "" || strings.ContainsRune(path, 0) || !filepath.IsAbs(path) {
		return "", jsonRPCInvalidRequest("expected an absolute path without parent traversal")
	}
	// Windows namespace normalization can turn '/' into a separator, so both
	// spellings are checked for traversal.
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return "", jsonRPCInvalidRequest("expected an absolute path without parent traversal")
		}
	}
	if runtime.GOOS == "windows" {
		if err := validateWindowsUniqueDirectoryPath(path); err != nil {
			return "", err
		}
	}
	return path, nil
}

func validateWindowsUniqueDirectoryPath(path string) error {
	rest := path
	switch {
	case strings.HasPrefix(rest, `\\?\UNC\`), strings.HasPrefix(rest, `\\.\UNC\`):
		// VerbatimUNC(server, share) carries no normal component to check.
		rest = skipPathComponents(rest[len(`\\?\UNC\`):], 2)
	case strings.HasPrefix(rest, `\\?\`), strings.HasPrefix(rest, `\\.\`):
		// Only VerbatimDisk is representable; device namespaces are not.
		verbatim := rest[4:]
		if len(verbatim) < 3 || verbatim[1] != ':' || !isWindowsSeparator(verbatim[2]) {
			return jsonRPCInvalidRequest("unsupported path prefix")
		}
		rest = verbatim[2:]
	case strings.HasPrefix(rest, `\\`):
		// UNC(server, share) carries no normal component to check.
		rest = skipPathComponents(rest[2:], 2)
	case len(rest) >= 2 && rest[1] == ':' && isASCIILetter(rest[0]):
		// Disk('C') carries no normal component to check.
		rest = rest[2:]
	default:
		return jsonRPCInvalidRequest("unsupported path prefix")
	}
	for _, part := range strings.Split(strings.ReplaceAll(rest, `\`, "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		if !validUniqueDirectoryName(part) {
			return jsonRPCInvalidRequest("invalid path component")
		}
	}
	return nil
}

// skipPathComponents drops the first count components of path, matching the
// part of a Windows path prefix that Rust's Component::Prefix carries without
// validating it as a normal name.
func skipPathComponents(path string, count int) string {
	for range count {
		trimmed := strings.TrimLeft(path, `/\`)
		if cut := strings.IndexAny(trimmed, `/\`); cut >= 0 {
			path = trimmed[cut:]
			continue
		}
		return ""
	}
	return path
}

func isWindowsSeparator(char byte) bool {
	return char == '\\' || char == '/'
}

func isASCIILetter(char byte) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z')
}

// validUniqueDirectoryName reports whether name can be a claimed directory
// component. The Windows reserved names and characters are rejected only on
// Windows, matching Rust's cfg-gated checks.
func validUniqueDirectoryName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\\:\x00") {
		return false
	}
	if runtime.GOOS != "windows" {
		return true
	}
	if strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".") {
		return false
	}
	if strings.ContainsAny(name, `<>"|?*`) {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 32 {
			return false
		}
	}
	stem := name
	if index := strings.IndexByte(stem, '.'); index >= 0 {
		stem = stem[:index]
	}
	stem = asciiUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	for _, prefix := range []string{"COM", "LPT"} {
		if port, ok := strings.CutPrefix(stem, prefix); ok {
			if len(port) == 1 && port[0] >= '1' && port[0] <= '9' {
				return false
			}
			if port == "¹" || port == "²" || port == "³" {
				return false
			}
		}
	}
	return true
}

// asciiUpper uppercases ASCII letters only, like Rust's to_ascii_uppercase.
func asciiUpper(name string) string {
	upper := []byte(name)
	for index, char := range upper {
		if char >= 'a' && char <= 'z' {
			upper[index] = char - 'a' + 'A'
		}
	}
	return string(upper)
}

// newUniqueDirectoryUUID renders a version 4 UUID like Rust's Uuid::new_v4.
func newUniqueDirectoryUUID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := make([]byte, 32)
	hex.Encode(encoded, raw[:])
	return string(encoded[0:8]) + "-" + string(encoded[8:12]) + "-" + string(encoded[12:16]) + "-" + string(encoded[16:20]) + "-" + string(encoded[20:32]), nil
}
