package utils

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Rust parity: codex-rs/utils/path-uri/src/environment_path_uri.rs and
// registered_path.rs.
//
// EnvironmentPathURI is an environment-qualified file link (`env://<owner>/…`).
// It keeps the environment that owns a path next to the path itself, so a
// replaying reader cannot mistake a remote path for a local file.

const (
	EnvironmentPathScheme  = "env"
	environmentOwnerPrefix = "env"
	EnvironmentLocalOwner  = "local"
)

// EnvironmentFileOwnerKind tells a registered owner from a chat alias.
type EnvironmentFileOwnerKind string

const (
	EnvironmentFileOwnerRegistered EnvironmentFileOwnerKind = "registered"
	EnvironmentFileOwnerAlias      EnvironmentFileOwnerKind = "alias"
)

// EnvironmentFileOwner mirrors Rust EnvironmentFileOwner (#69097): a file
// reader can receive a registered URI or a link copied from a model reply.
// Only the originating chat can resolve an alias.
type EnvironmentFileOwner struct {
	Kind EnvironmentFileOwnerKind
	ID   string
}

func (o EnvironmentFileOwner) IsRegistered() bool {
	return o.Kind == EnvironmentFileOwnerRegistered
}

func (o EnvironmentFileOwner) IsAlias() bool {
	return o.Kind == EnvironmentFileOwnerAlias
}

// EnvironmentPathURI mirrors Rust's EnvironmentPathUri: a registered
// environment id plus the PathUri of a file in that environment.
type EnvironmentPathURI struct {
	owner string
	path  *PathURI
}

// SupportsEnvironmentOwner mirrors Rust `EnvironmentPathUri::supports_owner`:
// registrations are case-sensitive lowercase ids, never an empty id, `r`, or
// the model-facing `env<digits>` alias namespace.
func SupportsEnvironmentOwner(id string) bool {
	if id == "" || id == "r" {
		return false
	}
	if rest, ok := strings.CutPrefix(id, environmentOwnerPrefix); ok {
		if rest != "" && allASCIIDigits(rest) {
			return false
		}
	}
	if strings.Trim(id, "-") != id {
		return false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-') {
			return false
		}
	}
	return true
}

// SupportsRemoteOwner mirrors Rust `EnvironmentPathUri::supports_remote_owner`:
// the fixed local executor is not a remote registration.
func SupportsRemoteOwner(id string) bool {
	return id != EnvironmentLocalOwner && SupportsEnvironmentOwner(id)
}

func allASCIIDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return len(value) > 0
}

// parseModelEnvironmentID mirrors Rust `ModelEnvironmentId::from_str`: a
// canonical model-facing alias such as `env731`.
func parseModelEnvironmentID(value string) (string, bool) {
	digits, ok := strings.CutPrefix(value, environmentOwnerPrefix)
	if !ok || digits == "" {
		return "", false
	}
	parsed, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return "", false
	}
	canonical := environmentOwnerPrefix + strconv.FormatUint(parsed, 10)
	if !strings.EqualFold(value, canonical) {
		return "", false
	}
	return canonical, true
}

// ParseEnvironmentPath mirrors Rust `parse_environment_path` (#69097): check a
// registered or chat link before handing it to a file reader. The caller still
// has to resolve the owner and authorize access.
func ParseEnvironmentPath(value string) (EnvironmentFileOwner, *PathURI, error) {
	owner, path, err := parseEnvironmentReference(value)
	if err != nil {
		return EnvironmentFileOwner{}, nil, err
	}
	if err := path.CheckFileLinkTarget(); err != nil {
		return EnvironmentFileOwner{}, nil, err
	}
	return owner, path, nil
}

func parseEnvironmentReference(value string) (EnvironmentFileOwner, *PathURI, error) {
	scheme, rest, ok := strings.Cut(value, "://")
	if !ok || !strings.EqualFold(scheme, EnvironmentPathScheme) {
		return EnvironmentFileOwner{}, nil, &ParseError{Reason: "expected env://", Path: value}
	}
	ownerText, pathText, ok := strings.Cut(rest, "/")
	if !ok {
		return EnvironmentFileOwner{}, nil, &ParseError{Reason: "missing absolute path", Path: value}
	}
	uri, err := parseEnvironmentLinkPath(pathText)
	if err != nil {
		return EnvironmentFileOwner{}, nil, err
	}
	uri, err = uri.intoFileLink()
	if err != nil {
		return EnvironmentFileOwner{}, nil, err
	}
	// Fold URI host case only. Registration keys themselves are case sensitive.
	owner := strings.ToLower(ownerText)
	if SupportsEnvironmentOwner(owner) {
		return EnvironmentFileOwner{Kind: EnvironmentFileOwnerRegistered, ID: owner}, uri, nil
	}
	alias, ok := parseModelEnvironmentID(owner)
	if !ok {
		return EnvironmentFileOwner{}, nil, &ParseError{Reason: "expected a model environment name such as env731", Path: value}
	}
	if !utf8ModelPath(uri) {
		return EnvironmentFileOwner{}, nil, &ParseError{Reason: "Model file references require a UTF-8 path", Path: value}
	}
	return EnvironmentFileOwner{Kind: EnvironmentFileOwnerAlias, ID: alias}, uri, nil
}

// utf8ModelPath mirrors Rust require_model_path: a registered file can retain
// arbitrary Unix bytes, while tool arguments are text.
func utf8ModelPath(uri *PathURI) bool {
	return utf8Valid(uri.DecodedPathBytes())
}

func utf8Valid(data []byte) bool {
	for len(data) > 0 {
		b := data[0]
		if b < 0x80 {
			data = data[1:]
			continue
		}
		var size int
		switch {
		case b&0xE0 == 0xC0:
			size = 2
		case b&0xF0 == 0xE0:
			size = 3
		case b&0xF8 == 0xF0:
			size = 4
		default:
			return false
		}
		if len(data) < size {
			return false
		}
		rest := data[1:size]
		switch size {
		case 2:
			if rest[0]&0xC0 != 0x80 || b < 0xC2 {
				return false
			}
		case 3:
			if rest[0]&0xC0 != 0x80 || rest[1]&0xC0 != 0x80 {
				return false
			}
			if b == 0xE0 && rest[0] < 0xA0 || b == 0xED && rest[0] >= 0xA0 {
				return false
			}
		case 4:
			if rest[0]&0xC0 != 0x80 || rest[1]&0xC0 != 0x80 || rest[2]&0xC0 != 0x80 {
				return false
			}
			if b == 0xF0 && rest[0] < 0x90 || b == 0xF4 && rest[0] >= 0x90 {
				return false
			}
		}
		data = data[size:]
	}
	return true
}

// NewEnvironmentPathURI builds a registered environment file link. The path
// must be a file link: an unambiguous, non-trailing path (Rust into_file_link).
func NewEnvironmentPathURI(environmentID string, path *PathURI) (*EnvironmentPathURI, error) {
	if !SupportsEnvironmentOwner(environmentID) {
		return nil, &ParseError{Reason: "expected a lowercase environment ID", Path: environmentID}
	}
	if path == nil || path.url == nil {
		return nil, &ParseError{Reason: "path URI is nil"}
	}
	link, err := path.intoFileLink()
	if err != nil {
		return nil, err
	}
	return &EnvironmentPathURI{owner: environmentID, path: link}, nil
}

// NewEnvironmentPathURIFromNativePath builds an environment file link from an
// absolute native path, mirroring Rust
// `PathUri::for_file_link(path).and_then(|p| EnvironmentPathUri::new(owner, p).ok())`.
func NewEnvironmentPathURIFromNativePath(environmentID string, nativePath string) (*EnvironmentPathURI, error) {
	nativePath = strings.TrimSpace(nativePath)
	if nativePath == "" {
		return nil, &ParseError{Reason: "path is empty"}
	}
	uri, err := FromHostNativePath(nativePath)
	if err != nil || uri == nil {
		return nil, &ParseError{Reason: "path is not an absolute host path", Path: nativePath}
	}
	return NewEnvironmentPathURI(environmentID, uri)
}

// ParseEnvironmentPathURI parses wire text (`env://<owner>/<path>`). Chat
// aliases are rejected: they are not stable enough to store.
func ParseEnvironmentPathURI(raw string) (*EnvironmentPathURI, error) {
	owner, path, err := parseEnvironmentReference(raw)
	if err != nil {
		return nil, err
	}
	if !owner.IsRegistered() {
		return nil, &ParseError{Reason: "expected a registered file owner", Path: raw}
	}
	return &EnvironmentPathURI{owner: owner.ID, path: path}, nil
}

func (e *EnvironmentPathURI) EnvironmentID() string {
	if e == nil {
		return ""
	}
	return e.owner
}

func (e *EnvironmentPathURI) Path() *PathURI {
	if e == nil {
		return nil
	}
	return e.path
}

func (e *EnvironmentPathURI) String() string {
	if e == nil || e.path == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(EnvironmentPathScheme)
	b.WriteString("://")
	b.WriteString(e.owner)
	if host := e.path.Host(); host != "" {
		b.WriteString("//")
		b.WriteString(host)
	}
	b.WriteString(e.path.EncodedPath())
	return b.String()
}

func (e *EnvironmentPathURI) MarshalJSON() ([]byte, error) {
	return json.Marshal(e.String())
}

func (e *EnvironmentPathURI) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := ParseEnvironmentPathURI(raw)
	if err != nil {
		return err
	}
	*e = *parsed
	return nil
}

// parseEnvironmentLinkPath mirrors Rust PathUri::parse_link_path: parse the
// part after the owner slash and reject URL rewrites such as a parent segment
// disappearing, C| becoming C: or server 1 becoming 0.0.0.1.
func parseEnvironmentLinkPath(text string) (*PathURI, error) {
	server := ""
	hasServer := false
	if unc, ok := strings.CutPrefix(text, "/"); ok {
		host, _, found := strings.Cut(unc, "/")
		if !found {
			return nil, &ParseError{Reason: "missing UNC share", Path: text}
		}
		server, hasServer = host, true
	}
	if err := checkPercentEscapes(text); err != nil {
		return nil, err
	}
	for i := 0; i < len(text); i++ {
		b := text[i]
		if b <= 32 || b == '\\' || b == 0x7f {
			return nil, &ParseError{Reason: "file URL would change the path", Path: text}
		}
	}
	parsed, err := url.Parse("file:/" + text)
	if err != nil {
		return nil, &ParseError{Reason: fmt.Sprintf("invalid file URI path: %v", err), Path: text}
	}
	relativePath := text
	if unc, ok := strings.CutPrefix(text, "/"); ok {
		if _, rest, found := strings.Cut(unc, "/"); found {
			relativePath = rest
		}
	}
	if !hasServer {
		// WHATWG URL parsing rewrites a leading Windows drive letter (`C|` to
		// `C:`) in a hostless file URL; Rust's url crate would name another
		// file instead of the one the reference spells.
		firstSegment, _, _ := strings.Cut(relativePath, "/")
		if startsWithDrivePipe([]byte(firstSegment)) {
			return nil, &ParseError{Reason: "file URL would change the path", Path: text}
		}
	}
	// URL parsers drop single- and double-dot path segments; reject text that
	// would be rewritten instead of naming the same file.
	for _, segment := range strings.Split(relativePath, "/") {
		decodedSegment, ok := decodePercentBinary(segment)
		if !ok || string(decodedSegment) == "." || string(decodedSegment) == ".." {
			return nil, &ParseError{Reason: "file URL would change the path", Path: text}
		}
	}
	if !percentDecodedEqual(relativePath, strings.TrimPrefix(parsed.EscapedPath(), "/")) {
		return nil, &ParseError{Reason: "file URL would change the path", Path: text}
	}
	uri, err := Parse(parsed.String())
	if err != nil {
		return nil, err
	}
	if hasServer && (uri.Host() == "" || !strings.EqualFold(uri.Host(), server) || !fileServerMatchesURLHost(server)) {
		return nil, &ParseError{Reason: "file URL would change the UNC server", Path: text}
	}
	return uri, nil
}

func percentDecodedEqual(left string, right string) bool {
	leftBytes, ok := decodePercentBinary(left)
	if !ok {
		return false
	}
	rightBytes, ok := decodePercentBinary(right)
	if !ok {
		return false
	}
	return string(leftBytes) == string(rightBytes)
}

func decodePercentBinary(value string) ([]byte, bool) {
	if !strings.Contains(value, "%") {
		return []byte(value), true
	}
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return nil, false
	}
	return []byte(decoded), true
}

func checkPercentEscapes(text string) error {
	for i := 0; i < len(text); i++ {
		if text[i] != '%' {
			continue
		}
		if i+2 >= len(text) || !isASCIIHexDigit(text[i+1]) || !isASCIIHexDigit(text[i+2]) {
			return &ParseError{Reason: "malformed percent escape", Path: text}
		}
	}
	return nil
}

func isASCIIHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

// EnvironmentPathURIFromWire decodes an optional `env://` file link. Empty or
// unusable text leaves the link unset, matching an older server.
func EnvironmentPathURIFromWire(raw string) *EnvironmentPathURI {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	parsed, err := ParseEnvironmentPathURI(trimmed)
	if err != nil {
		return nil
	}
	return parsed
}

// RegisteredPath mirrors Rust RegisteredPath: a saved patch records its
// executor even if its ID cannot be a URI host. Use the same native file
// comparisons as PathURI.
type RegisteredPath struct {
	EnvironmentID string   `json:"environment_id"`
	Path          *PathURI `json:"path"`
}

// NewRegisteredPath builds a RegisteredPath from an environment ID and a URI.
func NewRegisteredPath(environmentID string, path *PathURI) RegisteredPath {
	return RegisteredPath{EnvironmentID: environmentID, Path: path}
}

// RegisteredPathFromAny decodes a persisted registered path
// (`{"environment_id": ..., "path": "file:///..."}`) from a session or rollout
// map, and accepts the in-process value the runtime already holds. Invalid or
// incomplete values leave the path unset.
func RegisteredPathFromAny(value any) *RegisteredPath {
	switch typed := value.(type) {
	case *RegisteredPath:
		if typed == nil || typed.Path == nil {
			return nil
		}
		return typed
	case RegisteredPath:
		if typed.Path == nil {
			return nil
		}
		copied := typed
		return &copied
	}
	fields, ok := value.(map[string]any)
	if !ok || fields == nil {
		return nil
	}
	id, _ := fields["environment_id"].(string)
	if strings.TrimSpace(id) == "" {
		id, _ = fields["environmentId"].(string)
	}
	pathText, _ := fields["path"].(string)
	if strings.TrimSpace(id) == "" || strings.TrimSpace(pathText) == "" {
		return nil
	}
	uri, err := Parse(strings.TrimSpace(pathText))
	if err != nil || uri == nil {
		return nil
	}
	registered := NewRegisteredPath(strings.TrimSpace(id), uri)
	return &registered
}

// ResolveURI mirrors Rust RegisteredPath::resolve_uri (#69076/#69097): resolve
// a patch path against the registered working directory and reject targets
// that must not become file links. A directory spelling or unsafe target keeps
// the filename and diff available but produces no link.
func (r RegisteredPath) ResolveURI(pathText string) *EnvironmentPathURI {
	if r.Path == nil {
		return nil
	}
	convention, ok := r.Path.InferConvention()
	if !ok {
		return nil
	}
	segments := pathSegmentsPreserveEmpty(convention, pathText)
	if len(segments) == 0 {
		return nil
	}
	switch segments[len(segments)-1] {
	case "", ".", "..":
		return nil
	}
	joined, err := r.Path.Join(pathText)
	if err != nil {
		return nil
	}
	if err := joined.CheckFileLinkTarget(); err != nil {
		return nil
	}
	uri, err := NewEnvironmentPathURI(r.EnvironmentID, joined)
	if err != nil {
		return nil
	}
	return uri
}

// pathSegmentsPreserveEmpty mirrors Rust PathConvention::path_segments: POSIX
// paths split on `/`, Windows paths split on both separators, and empty
// segments are retained so a trailing separator stays visible.
func pathSegmentsPreserveEmpty(convention PathConvention, pathText string) []string {
	if convention == ConventionWindows {
		pathText = strings.ReplaceAll(pathText, `\`, "/")
	}
	return strings.Split(pathText, "/")
}
