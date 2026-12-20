package utils

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"
)

const (
	FileScheme       = "file"
	badPathURIPrefix = "file:///%00/bad/path/"
)

func CrossPlatformBase(value string) string {
	value = strings.TrimRight(value, `/\`)
	if value == "" {
		return ""
	}
	if index := strings.LastIndexAny(value, `/\`); index >= 0 {
		return value[index+1:]
	}
	return value
}

func CrossPlatformSlash(value string) string {
	return path.Clean(strings.ReplaceAll(value, `\`, `/`))
}

func CrossPlatformRelative(root string, value string) (string, bool) {
	root = CrossPlatformSlash(root)
	value = CrossPlatformSlash(value)
	if root == "." || value == "." {
		return "", false
	}
	if strings.EqualFold(root, value) {
		return ".", true
	}
	prefix := strings.TrimSuffix(root, "/") + "/"
	if len(value) <= len(prefix) || !strings.EqualFold(value[:len(prefix)], prefix) {
		return "", false
	}
	return value[len(prefix):], true
}

type PathConvention string

const (
	ConventionPosix   PathConvention = "posix"
	ConventionWindows PathConvention = "windows"
)

type PathURI struct {
	url *url.URL
}

type ParseError struct {
	Reason string
	Path   string
}

func (e *ParseError) Error() string {
	if e == nil {
		return ""
	}
	if e.Path == "" {
		return e.Reason
	}
	return fmt.Sprintf("%s: %s", e.Reason, e.Path)
}

func Parse(raw string) (*PathURI, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != FileScheme {
		return nil, &ParseError{Reason: "unsupported path URI scheme `" + parsed.Scheme + "`"}
	}
	if parsed.User != nil {
		return nil, &ParseError{Reason: "credentials are not allowed in path URIs"}
	}
	if parsed.Port() != "" {
		return nil, &ParseError{Reason: "ports are not allowed in path URIs"}
	}
	if parsed.RawQuery != "" {
		return nil, &ParseError{Reason: "query parameters are not allowed in path URIs"}
	}
	if parsed.Fragment != "" {
		return nil, &ParseError{Reason: "fragments are not allowed in path URIs"}
	}
	if parsed.Host == "localhost" || parsed.Host == "LOCALHOST" {
		parsed.Host = ""
	}
	if strings.Contains(strings.ToLower(parsed.EscapedPath()), "%00") && opaqueFallbackBytes(parsed) == nil {
		return nil, &ParseError{Reason: "invalid file URI path", Path: raw}
	}
	// Rust #68671: native parents can disappear on readback, so a file URL
	// carrying a `.` or `..` path segment is not a stable path reference.
	for _, part := range strings.Split(parsed.EscapedPath(), "/") {
		if part == "." || part == ".." {
			return nil, &ParseError{Reason: "invalid file URI path", Path: raw}
		}
	}
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	// Rust's url crate serializes a file URI with an empty authority as
	// `file:///…`; Go marks such a URL OmitHost and would print `file:/…`.
	parsed.OmitHost = false
	return &PathURI{url: parsed}, nil
}

func FromAbsoluteNativePath(nativePath string, convention PathConvention) (*PathURI, error) {
	switch convention {
	case ConventionPosix:
		if !strings.HasPrefix(nativePath, "/") {
			return nil, &ParseError{Reason: "path is not absolute", Path: nativePath}
		}
		return fromSegments("", splitAndClean(nativePath, ConventionPosix, true), strings.HasSuffix(nativePath, "/"))
	case ConventionWindows:
		return fromWindowsPath(nativePath)
	default:
		return nil, &ParseError{Reason: "unknown path convention", Path: string(convention)}
	}
}

func FromHostNativePath(nativePath string) (*PathURI, error) {
	if !filepath.IsAbs(nativePath) {
		return nil, &ParseError{Reason: "path is not absolute", Path: nativePath}
	}
	if runtime.GOOS == "windows" {
		return FromAbsoluteNativePath(nativePath, ConventionWindows)
	}
	return FromAbsoluteNativePath(filepath.ToSlash(nativePath), ConventionPosix)
}

func (u *PathURI) String() string {
	if u == nil || u.url == nil {
		return ""
	}
	return u.url.String()
}

func (u *PathURI) MarshalJSON() ([]byte, error) {
	return json.Marshal(u.String())
}

func (u *PathURI) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := Parse(raw)
	if err != nil {
		return err
	}
	*u = *parsed
	return nil
}

func (u *PathURI) EncodedPath() string {
	if u == nil || u.url == nil {
		return ""
	}
	return u.url.EscapedPath()
}

// DecodedPathBytes returns the percent-decoded URI path bytes without the
// authority. Mirrors Rust PathUri::decoded_path_bytes (#41209): the result is
// byte-oriented, so a POSIX path that is not valid UTF-8 keeps its original
// bytes. A malformed escape fails closed with nil.
func (u *PathURI) DecodedPathBytes() []byte {
	if u == nil || u.url == nil {
		return nil
	}
	decoded, err := url.PathUnescape(u.EncodedPath())
	if err != nil {
		return nil
	}
	return []byte(decoded)
}

func (u *PathURI) Host() string {
	if u == nil || u.url == nil {
		return ""
	}
	return u.url.Host
}

// windowsIdentityPathBytes returns the decoded path bytes used for Windows
// identity comparisons, or false when the URI does not use the Windows
// convention, is an opaque fallback, or contains percent-encoded native path
// separators (which fail closed). Mirrors Rust PathUri::windows_identity_path_bytes.
func (u *PathURI) windowsIdentityPathBytes() ([]byte, bool) {
	if u == nil || u.url == nil {
		return nil, false
	}
	convention, ok := u.InferConvention()
	if !ok || convention != ConventionWindows {
		return nil, false
	}
	if opaqueFallbackBytes(u.url) != nil {
		return nil, false
	}
	for _, segment := range u.segments() {
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return nil, false
		}
		if strings.Contains(decoded, "/") || strings.Contains(decoded, `\`) {
			return nil, false
		}
	}
	decoded := u.DecodedPathBytes()
	if decoded == nil {
		return nil, false
	}
	return decoded, true
}

// Equal reports URI equality. Windows paths compare ASCII-case-insensitively
// on their decoded identity bytes; POSIX paths remain case-sensitive. Mirrors
// Rust PathUri PartialEq (4cb8676d3a, #37129).
func (u *PathURI) Equal(other *PathURI) bool {
	if u == nil || other == nil {
		return false
	}
	if u.String() == other.String() {
		return true
	}
	path, ok := u.windowsIdentityPathBytes()
	otherPath, otherOK := other.windowsIdentityPathBytes()
	if !ok || !otherOK {
		return false
	}
	return u.Host() == other.Host() && bytesEqualFoldASCII(path, otherPath)
}

func bytesEqualFoldASCII(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if toASCIILower(a[i]) != toASCIILower(b[i]) {
			return false
		}
	}
	return true
}

// IdentityKey returns the canonical identity string used for set membership and
// map keys. It is exactly consistent with Equal: POSIX paths and opaque
// fallbacks use the canonical URI string, while Windows paths use the host plus
// the decoded, ASCII-folded identity bytes so equivalent case and separator
// spellings collapse to one key. Mirrors Rust PathUri's Hash/PartialEq pair
// (#51482).
func (u *PathURI) IdentityKey() string {
	if u == nil || u.url == nil {
		return ""
	}
	path, ok := u.windowsIdentityPathBytes()
	if !ok {
		return "uri\x00" + u.String()
	}
	folded := make([]byte, len(path))
	for i := range path {
		folded[i] = toASCIILower(path[i])
	}
	return "windows\x00" + u.Host() + "\x00" + string(folded)
}

// InferredPathURI resolves the path URI a caller-supplied path text denotes,
// mirroring Rust's
// `PathUri::from_host_native_path(..).or_else(|| LegacyAppPathString::from_string(..).to_inferred_path_uri())`
// chain (#51482): an explicit `file:` URI wins, then an absolute host path,
// then an absolute foreign spelling such as Windows text observed on Linux or
// macOS. ok is false when the text has no URI representation, in which case
// callers fall back to their own (for example text) comparison.
func InferredPathURI(value string) (*PathURI, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, false
	}
	if strings.Contains(value, "://") {
		if uri, err := Parse(value); err == nil && uri != nil {
			return uri, true
		}
	}
	if uri, err := FromHostNativePath(value); err == nil && uri != nil {
		return uri, true
	}
	if uri, err := Parse(value); err == nil && uri != nil {
		return uri, true
	}
	legacy := NewLegacyAppPathString(value)
	if uri, ok := legacy.ToInferredPathURI(); ok && uri != nil {
		return uri, true
	}
	return nil, false
}

// PathIdentityKey returns the identity key for a caller-supplied path text, or
// ok=false when the text has no URI representation. Callers that must keep
// matching such text fall back to comparing the normalized text itself.
func PathIdentityKey(value string) (string, bool) {
	uri, ok := InferredPathURI(value)
	if !ok {
		return "", false
	}
	return uri.IdentityKey(), true
}

// Overlaps returns whether the lexical subtrees rooted at these URIs overlap.
// The second return is false when either URI does not expose unambiguous
// lexical components (opaque fallback or encoded native separators) so the
// caller can fail closed. Equal URIs overlap even when opaque. Mirrors Rust
// PathUri::overlaps (#41001).
func (u *PathURI) Overlaps(other *PathURI) (bool, bool) {
	if u == nil || other == nil {
		return false, false
	}
	if u.Equal(other) {
		return true, true
	}
	if _, ok := u.LexicalDepth(); !ok {
		return false, false
	}
	if _, ok := other.LexicalDepth(); !ok {
		return false, false
	}
	return u.StartsWith(other) || other.StartsWith(u), true
}

// IsOpaque returns true for a fallback URI that losslessly stores native path
// bytes (Rust PathUri::is_opaque).
func (u *PathURI) IsOpaque() bool {
	if u == nil || u.url == nil {
		return false
	}
	return opaqueFallbackBytes(u.url) != nil
}

// LexicalDepth returns the number of non-empty path segments when this URI is
// safe for lexical containment. Opaque fallback URIs and segments containing
// encoded native separators return false because they do not expose
// unambiguous component boundaries. Mirrors Rust PathUri::lexical_depth (#41001).
func (u *PathURI) LexicalDepth() (int, bool) {
	if u == nil || u.url == nil {
		return 0, false
	}
	if opaqueFallbackBytes(u.url) != nil {
		return 0, false
	}
	if u.hasEncodedWindowsSeparators() {
		return 0, false
	}
	if _, ok := u.InferConvention(); !ok {
		return 0, false
	}
	segments := nonEmptySegments(u.segments())
	for _, segment := range segments {
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return 0, false
		}
		if strings.Contains(decoded, "/") || strings.Contains(decoded, `\`) {
			return 0, false
		}
	}
	return len(segments), true
}

// JoinDescendant lexically resolves a relative native path that remains at or
// below this URI. Absolute, Windows drive-relative, and escaping paths are
// rejected. Mirrors Rust PathUri::join_descendant (#41001).
func (u *PathURI) JoinDescendant(nativePath string) (*PathURI, error) {
	descendant, err := u.Join(nativePath)
	if err != nil {
		return nil, err
	}
	convention, ok := u.InferConvention()
	if !ok {
		return nil, &ParseError{Reason: "invalid file URI path", Path: u.String()}
	}
	if strings.HasPrefix(nativePath, "/") {
		return nil, &ParseError{Reason: "path must resolve to a relative descendant when joining a path URI", Path: nativePath}
	}
	if convention == ConventionWindows {
		if strings.HasPrefix(nativePath, `\`) || isDriveRelative(nativePath) {
			return nil, &ParseError{Reason: "path must resolve to a relative descendant when joining a path URI", Path: nativePath}
		}
		// Rust #41001 also rejects any segment carrying a drive or alternate
		// data stream separator, so a fully qualified path cannot be mistaken
		// for a descendant of the base.
		for _, segment := range PathSegments(ConventionWindows, nativePath) {
			if strings.Contains(segment, ":") {
				return nil, &ParseError{Reason: "path must resolve to a relative descendant when joining a path URI", Path: nativePath}
			}
		}
	}
	if !descendant.StartsWith(u) {
		return nil, &ParseError{Reason: "path must resolve to a relative descendant when joining a path URI", Path: nativePath}
	}
	return descendant, nil
}

func toASCIILower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func (u *PathURI) Basename() (string, bool) {
	segments := u.segments()
	for i := len(segments) - 1; i >= 0; i-- {
		if segments[i] == "" {
			continue
		}
		decoded, err := url.PathUnescape(segments[i])
		if err != nil {
			return segments[i], true
		}
		return decoded, true
	}
	return "", false
}

func (u *PathURI) InferConvention() (PathConvention, bool) {
	if u == nil || u.url == nil {
		return "", false
	}
	if data := opaqueFallbackBytes(u.url); data != nil {
		// Rust #49388: a UTF-16LE Windows separator starts with `"\\0"`, so only a
		// bare leading slash designates a POSIX root.
		if len(data) > 0 && data[0] == '/' && !(len(data) >= 2 && data[1] == 0) {
			return ConventionPosix, true
		}
		if len(data)%2 != 0 {
			return "", false
		}
		values := make([]uint16, len(data)/2)
		for i := range values {
			values[i] = uint16(data[i*2]) | uint16(data[i*2+1])<<8
		}
		if len(values) < 2 {
			return "", false
		}
		// Rust #49388: either Windows separator is accepted in both positions of an
		// opaque UNC prefix, and the drive letter must fit in one ASCII byte.
		first, second := values[0], values[1]
		hasDrive := first < 0x80 && pathURIASCIIAlpha(byte(first)) && second == ':'
		isSeparator := func(value uint16) bool { return value == '\\' || value == '/' }
		hasUNCPrefix := isSeparator(first) && isSeparator(second)
		if hasDrive || hasUNCPrefix {
			return ConventionWindows, true
		}
		return "", false
	}
	if u.url.Host != "" {
		return ConventionWindows, true
	}
	for _, segment := range u.segments() {
		if segment == "" {
			continue
		}
		if isWindowsDriveSegment(segment) {
			return ConventionWindows, true
		}
		return ConventionPosix, true
	}
	return ConventionPosix, true
}

func (u *PathURI) NativePathString() string {
	convention, ok := u.InferConvention()
	if !ok {
		return u.String()
	}
	rendered, err := LegacyAppPathStringFromURI(u, convention)
	if err != nil {
		return u.String()
	}
	return rendered.Value
}

func (u *PathURI) HostNativePath() (string, error) {
	convention := ConventionPosix
	if runtime.GOOS == "windows" {
		convention = ConventionWindows
	}
	inferred, ok := u.InferConvention()
	if !ok || inferred != convention {
		return "", &ParseError{Reason: "path URI uses a foreign path convention", Path: u.String()}
	}
	// Rust #40423: reject encoded native separators on Windows before converting
	// so decoding cannot reinterpret URI segment boundaries.
	if convention == ConventionWindows && u.hasEncodedWindowsSeparators() {
		return "", &ParseError{Reason: "path URI contains encoded native path separators", Path: u.String()}
	}
	rendered, err := LegacyAppPathStringFromURI(u, convention)
	if err != nil {
		return "", &ParseError{Reason: "path URI is not valid on this host", Path: u.String()}
	}
	if !filepath.IsAbs(rendered.Value) {
		return "", &ParseError{Reason: "path is not absolute", Path: rendered.Value}
	}
	return rendered.Value, nil
}

// hasEncodedWindowsSeparators reports whether any URI path segment, once
// percent-decoded, contains a native Windows path separator ('/' or '\'),
// which would let decoding reinterpret URI segment boundaries. Mirrors Rust
// #40423 containment_path_segments fail-closed behavior.
func (u *PathURI) hasEncodedWindowsSeparators() bool {
	if u == nil || u.url == nil {
		return false
	}
	for _, segment := range u.segments() {
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return true
		}
		if strings.Contains(decoded, "/") || strings.Contains(decoded, `\`) {
			return true
		}
	}
	return false
}

func (u *PathURI) Parent() (*PathURI, bool) {
	if u == nil || u.url == nil {
		return nil, false
	}
	if opaqueFallbackBytes(u.url) != nil {
		return nil, false
	}
	convention, ok := u.InferConvention()
	if !ok {
		return nil, false
	}
	segments := decodedNonEmptySegments(u.segments())
	anchorDepth := 0
	if convention == ConventionWindows {
		anchorDepth = 1
	}
	if len(segments) <= anchorDepth {
		return nil, false
	}
	segments = segments[:len(segments)-1]
	parent, err := fromSegments(u.url.Host, segments, false)
	if err != nil {
		return nil, false
	}
	return parent, true
}

func (u *PathURI) Ancestors() []*PathURI {
	out := []*PathURI{}
	for current := u; current != nil; {
		out = append(out, current.Clone())
		parent, ok := current.Parent()
		if !ok {
			break
		}
		current = parent
	}
	return out
}

func (u *PathURI) StartsWith(base *PathURI) bool {
	if u == nil || base == nil {
		return false
	}
	if u.Equal(base) {
		return true
	}
	if opaqueFallbackBytes(u.url) != nil || opaqueFallbackBytes(base.url) != nil {
		return false
	}
	if u.Host() != base.Host() {
		return false
	}
	uConvention, uOK := u.InferConvention()
	baseConvention, baseOK := base.InferConvention()
	if uOK != baseOK || (uOK && uConvention != baseConvention) {
		return false
	}
	convention := uConvention
	if !uOK {
		convention = ConventionPosix
	}
	segments, ok := pathURIContainmentSegments(u.url, convention)
	if !ok {
		return false
	}
	baseSegments, ok := pathURIContainmentSegments(base.url, convention)
	if !ok {
		return false
	}
	// Rust #65069 compares the prefix from iterators, so a candidate shorter
	// than its base fails without decoding either side again.
	for _, baseSegment := range baseSegments {
		if len(segments) == 0 {
			return false
		}
		segment := segments[0]
		segments = segments[1:]
		if !pathURIPrefixSegmentEqual(segment, baseSegment, convention) {
			return false
		}
	}
	return true
}

// pathURIContainmentSegments returns the non-empty URI path segments of one
// containment operand. Rust #65069 checks the whole encoded path for native
// separators, including a suffix beyond the matched prefix, and decodes only
// when the path carries escapes.
func pathURIContainmentSegments(value *url.URL, convention PathConvention) ([]string, bool) {
	if value == nil {
		return nil, false
	}
	escaped := value.EscapedPath()
	segments := nonEmptySegments(strings.Split(strings.TrimPrefix(escaped, "/"), "/"))
	needsDecode := strings.ContainsRune(escaped, '%') || (convention == ConventionWindows && strings.ContainsRune(escaped, '\\'))
	if needsDecode {
		for _, segment := range segments {
			decoded, err := url.PathUnescape(segment)
			if err != nil {
				return nil, false
			}
			if strings.ContainsRune(decoded, '/') || (convention == ConventionWindows && strings.ContainsRune(decoded, '\\')) {
				return nil, false
			}
		}
	}
	return segments, true
}

// pathURIPrefixSegmentEqual compares one URI path segment. Plain POSIX
// segments compare as bytes; only escaped segments need decoding.
func pathURIPrefixSegmentEqual(segment string, baseSegment string, convention PathConvention) bool {
	if segment == baseSegment {
		return true
	}
	if convention == ConventionWindows && strings.EqualFold(segment, baseSegment) {
		return true
	}
	if convention != ConventionWindows && !strings.ContainsRune(segment, '%') && !strings.ContainsRune(baseSegment, '%') {
		return false
	}
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		return false
	}
	baseDecoded, err := url.PathUnescape(baseSegment)
	if err != nil {
		return false
	}
	if convention == ConventionWindows {
		return strings.EqualFold(decoded, baseDecoded)
	}
	return decoded == baseDecoded
}

func (u *PathURI) Join(nativePath string) (*PathURI, error) {
	if strings.ContainsRune(nativePath, '\x00') {
		return nil, &ParseError{Reason: "invalid file URI path", Path: nativePath}
	}
	if nativePath == "" {
		return u.Clone(), nil
	}
	convention, ok := u.InferConvention()
	if !ok {
		return nil, &ParseError{Reason: "invalid file URI path", Path: u.String()}
	}
	if absolute, err := FromAbsoluteNativePath(nativePath, convention); err == nil {
		return absolute, nil
	}
	if convention == ConventionWindows && isDriveRelative(nativePath) {
		segments := decodedNonEmptySegments(u.segments())
		drive := nativePath[0]
		if len(segments) == 0 || !isWindowsDriveSegment(segments[0]) || !strings.EqualFold(segments[0][:1], string(drive)) {
			return nil, &ParseError{Reason: "invalid file URI path", Path: nativePath}
		}
		nativePath = nativePath[2:]
	}
	if opaqueFallbackBytes(u.url) != nil {
		return nil, &ParseError{Reason: "invalid file URI path", Path: u.String()}
	}
	segments := decodedNonEmptySegments(u.segments())
	anchorDepth := 0
	if convention == ConventionWindows {
		anchorDepth = 1
	}
	relative := nativePath
	if convention == ConventionWindows {
		relative = strings.ReplaceAll(relative, `\`, "/")
		if strings.HasPrefix(relative, "/") && !strings.HasPrefix(relative, "//") {
			segments = segments[:anchorDepth]
			relative = strings.TrimLeft(relative, "/")
		}
	}
	for _, component := range strings.Split(relative, "/") {
		switch component {
		case "", ".":
			continue
		case "..":
			if len(segments) > anchorDepth {
				segments = segments[:len(segments)-1]
			}
		default:
			segments = append(segments, component)
		}
	}
	return fromSegments(u.url.Host, segments, strings.HasSuffix(relative, "/"))
}

func (u *PathURI) Clone() *PathURI {
	if u == nil || u.url == nil {
		return nil
	}
	clone := *u.url
	return &PathURI{url: &clone}
}

func (u *PathURI) segments() []string {
	if u == nil || u.url == nil {
		return nil
	}
	escaped := strings.TrimPrefix(u.url.EscapedPath(), "/")
	if escaped == "" {
		return nil
	}
	return strings.Split(escaped, "/")
}

func fromWindowsPath(nativePath string) (*PathURI, error) {
	if normalized, ok := NormalizeWindowsDevicePath(nativePath); ok {
		if strings.HasPrefix(normalized, `\\`) {
			components := strings.FieldsFunc(strings.TrimPrefix(normalized, `\\`), func(ch rune) bool { return ch == '\\' || ch == '/' })
			if len(components) < 2 || components[0] == "." || components[0] == ".." || components[1] == "." || components[1] == ".." {
				return windowsOpaquePathURI(nativePath)
			}
		}
		uri, err := fromUnnormalizedWindowsPath(normalized)
		if err != nil || (strings.HasPrefix(normalized, `\\`) && (uri == nil || uri.Host() == "")) {
			return windowsOpaquePathURI(nativePath)
		}
		return uri, nil
	}
	if strings.HasPrefix(nativePath, `\\?\`) || strings.HasPrefix(nativePath, `\\.\`) {
		return windowsOpaquePathURI(nativePath)
	}
	return fromUnnormalizedWindowsPath(nativePath)
}

func fromUnnormalizedWindowsPath(nativePath string) (*PathURI, error) {
	normalized := strings.ReplaceAll(nativePath, `\`, "/")
	bytes := []byte(normalized)
	if len(bytes) >= 3 && pathURIASCIIAlpha(bytes[0]) && bytes[1] == ':' && bytes[2] == '/' {
		return fromSegments("", splitAndClean(normalized, ConventionWindows, false), strings.HasSuffix(normalized, "/"))
	}
	if strings.HasPrefix(normalized, "//") {
		rest := strings.TrimPrefix(normalized, "//")
		parts := strings.Split(rest, "/")
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return nil, &ParseError{Reason: "path is not absolute", Path: nativePath}
		}
		host := parts[0]
		return fromSegments(host, cleanSegments(parts[1:]), strings.HasSuffix(normalized, "/"))
	}
	return nil, &ParseError{Reason: "path is not absolute", Path: nativePath}
}

// NormalizeWindowsDevicePath removes Windows drive and UNC namespace aliases
// without consulting the host operating system.
func NormalizeWindowsDevicePath(nativePath string) (string, bool) {
	for _, prefix := range []string{`\\?\UNC\`, `\\.\UNC\`} {
		if strings.HasPrefix(nativePath, prefix) {
			return `\\` + strings.TrimPrefix(nativePath, prefix), true
		}
	}
	for _, prefix := range []string{`\\?\`, `\\.\`} {
		if strings.HasPrefix(nativePath, prefix) {
			value := strings.TrimPrefix(nativePath, prefix)
			if isWindowsAbsolutePath(value) {
				return value, true
			}
		}
	}
	return "", false
}

func isWindowsAbsolutePath(value string) bool {
	bytes := []byte(value)
	return len(bytes) >= 3 && pathURIASCIIAlpha(bytes[0]) && bytes[1] == ':' && (bytes[2] == '\\' || bytes[2] == '/')
}

func windowsOpaquePathURI(nativePath string) (*PathURI, error) {
	encoded := utf16.Encode([]rune(nativePath))
	data := make([]byte, 0, len(encoded)*2)
	for _, value := range encoded {
		data = append(data, byte(value), byte(value>>8))
	}
	raw := badPathURIPrefix + base64.RawURLEncoding.EncodeToString(data)
	return Parse(raw)
}

func opaqueFallbackBytes(uri *url.URL) []byte {
	if uri == nil {
		return nil
	}
	encoded := strings.TrimPrefix(uri.String(), badPathURIPrefix)
	if encoded == uri.String() || encoded == "" || strings.Contains(encoded, "/") {
		return nil
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || base64.RawURLEncoding.EncodeToString(data) != encoded {
		return nil
	}
	return data
}

func fromSegments(host string, segments []string, trailingSlash bool) (*PathURI, error) {
	escaped := make([]string, 0, len(segments))
	for _, segment := range segments {
		if segment == "" {
			continue
		}
		escaped = append(escaped, escapeSegment(segment))
	}
	escapedPath := "/" + strings.Join(escaped, "/")
	if trailingSlash && !strings.HasSuffix(escapedPath, "/") {
		escapedPath += "/"
	}
	if len(escaped) == 0 && trailingSlash {
		escapedPath = "/"
	}
	raw := "file://"
	if host != "" {
		raw += host
	}
	raw += escapedPath
	return Parse(raw)
}

func splitAndClean(nativePath string, convention PathConvention, trimLeading bool) []string {
	pathText := nativePath
	if convention == ConventionWindows {
		pathText = strings.ReplaceAll(pathText, `\`, "/")
	}
	if trimLeading {
		pathText = strings.TrimPrefix(pathText, "/")
	}
	return cleanSegments(strings.Split(pathText, "/"))
}

func cleanSegments(segments []string) []string {
	out := make([]string, 0, len(segments))
	for _, segment := range segments {
		switch segment {
		case "", ".":
			continue
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, segment)
		}
	}
	return out
}

func nonEmptySegments(segments []string) []string {
	out := make([]string, 0, len(segments))
	for _, segment := range segments {
		if segment != "" {
			out = append(out, segment)
		}
	}
	return out
}

func decodedNonEmptySegments(segments []string) []string {
	out := nonEmptySegments(segments)
	for i := range out {
		if decoded, err := url.PathUnescape(out[i]); err == nil {
			out[i] = decoded
		}
	}
	return out
}

func escapeSegment(segment string) string {
	return (&url.URL{Path: segment}).EscapedPath()
}

func isWindowsDriveSegment(segment string) bool {
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		decoded = segment
	}
	bytes := []byte(decoded)
	return len(bytes) == 2 && pathURIASCIIAlpha(bytes[0]) && bytes[1] == ':'
}

func isDriveRelative(nativePath string) bool {
	bytes := []byte(nativePath)
	return len(bytes) >= 2 && pathURIASCIIAlpha(bytes[0]) && bytes[1] == ':' && (len(bytes) == 2 || (bytes[2] != '\\' && bytes[2] != '/'))
}

func pathURIASCIIAlpha(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
}

// isWindowsSeparatorByte reports whether ch is one of the two separators that
// Windows path syntax accepts in place of the other.
func isWindowsSeparatorByte(ch byte) bool {
	return ch == '\\' || ch == '/'
}

func PathSegments(convention PathConvention, pathText string) []string {
	if convention == ConventionWindows {
		return strings.FieldsFunc(pathText, func(ch rune) bool { return ch == '/' || ch == '\\' })
	}
	return strings.Split(pathText, "/")
}

func LexicalClean(pathText string, convention PathConvention) string {
	if convention == ConventionWindows {
		pathText = strings.ReplaceAll(pathText, `\`, "/")
		cleaned := path.Clean(pathText)
		return strings.ReplaceAll(cleaned, "/", `\`)
	}
	return path.Clean(pathText)
}
