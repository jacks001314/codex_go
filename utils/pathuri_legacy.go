package utils

import (
	"fmt"
	"net/url"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type LegacyAppPathString struct {
	Value string
}

type LegacyError struct {
	Reason     string
	Path       string
	Convention PathConvention
}

func (e *LegacyError) Error() string {
	if e == nil {
		return ""
	}
	if e.Convention != "" {
		return fmt.Sprintf("%s: %s using %s", e.Reason, e.Path, e.Convention)
	}
	return fmt.Sprintf("%s: %s", e.Reason, e.Path)
}

func NewLegacyAppPathString(value string) LegacyAppPathString {
	return LegacyAppPathString{Value: value}
}

// ResolveExecutorPath resolves path text using the filesystem convention of
// the executor-owned base path rather than the convention of the local host.
func ResolveExecutorPath(base string, path string) (LegacyAppPathString, error) {
	var baseURI *PathURI
	var err error
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(base)), "file:") {
		baseURI, err = Parse(strings.TrimSpace(base))
	} else {
		legacy := NewLegacyAppPathString(strings.TrimSpace(base))
		convention, ok := legacy.InferAbsolutePathConvention()
		if !ok {
			return LegacyAppPathString{}, &LegacyError{Reason: "base path is not absolute", Path: base}
		}
		baseURI, err = legacy.ToPathURI(convention)
	}
	if err != nil {
		return LegacyAppPathString{}, err
	}
	convention, ok := baseURI.InferConvention()
	if !ok {
		return LegacyAppPathString{}, &LegacyError{Reason: "base path convention is unknown", Path: base}
	}
	resolved, err := baseURI.Join(path)
	if err != nil {
		return LegacyAppPathString{}, err
	}
	return LegacyAppPathStringFromURI(resolved, convention)
}

func LegacyAppPathStringFromURI(uri *PathURI, convention PathConvention) (LegacyAppPathString, error) {
	if uri == nil || uri.url == nil {
		return LegacyAppPathString{}, &LegacyError{Reason: "path URI is nil"}
	}
	if data := opaqueFallbackBytes(uri.url); data != nil {
		rendered, ok := renderOpaqueFallback(data, convention)
		if !ok {
			return LegacyAppPathString{}, &LegacyError{Reason: "opaque fallback path URI cannot be recovered as a native path", Path: uri.String(), Convention: convention}
		}
		return LegacyAppPathString{Value: rendered}, nil
	}
	switch convention {
	case ConventionPosix:
		if uri.url.Host != "" {
			return LegacyAppPathString{}, &LegacyError{Reason: "path URI cannot be rendered using POSIX path syntax", Path: uri.String(), Convention: convention}
		}
		segments := uri.segments()
		if len(segments) == 0 {
			return LegacyAppPathString{Value: "/"}, nil
		}
		decoded := make([]string, 0, len(segments))
		for _, segment := range segments {
			decoded = append(decoded, decodeSegmentLossy(segment))
		}
		value := "/" + strings.Join(decoded, "/")
		if strings.HasSuffix(uri.url.EscapedPath(), "/") && !strings.HasSuffix(value, "/") {
			value += "/"
		}
		return LegacyAppPathString{Value: value}, nil
	case ConventionWindows:
		segments := uri.segments()
		if uri.url.Host != "" {
			if len(segments) == 0 {
				return LegacyAppPathString{}, &LegacyError{Reason: "path URI cannot be rendered using Windows path syntax", Path: uri.String(), Convention: convention}
			}
			decoded := make([]string, 0, len(segments))
			for _, segment := range segments {
				decoded = append(decoded, decodeSegmentLossy(segment))
			}
			value := `\\` + uri.url.Host + `\` + strings.Join(decoded, `\`)
			if strings.HasSuffix(uri.url.EscapedPath(), "/") && !strings.HasSuffix(value, `\`) {
				value += `\`
			}
			return LegacyAppPathString{Value: value}, nil
		}
		if len(segments) == 0 || !isWindowsDriveSegment(segments[0]) {
			return LegacyAppPathString{}, &LegacyError{Reason: "path URI cannot be rendered using Windows path syntax", Path: uri.String(), Convention: convention}
		}
		decoded := make([]string, 0, len(segments))
		for _, segment := range segments {
			decoded = append(decoded, decodeSegmentLossy(segment))
		}
		value := decoded[0] + `\`
		if len(decoded) > 1 {
			value += strings.Join(decoded[1:], `\`)
		}
		if strings.HasSuffix(uri.url.EscapedPath(), "/") && !strings.HasSuffix(value, `\`) {
			value += `\`
		}
		return LegacyAppPathString{Value: value}, nil
	default:
		return LegacyAppPathString{}, &LegacyError{Reason: "unknown path convention", Convention: convention}
	}
}

func (p *LegacyAppPathString) ToPathURI(convention PathConvention) (*PathURI, error) {
	if p == nil {
		return nil, &LegacyError{Reason: "path is nil"}
	}
	return FromAbsoluteNativePath(p.Value, convention)
}

// InferAbsolutePathConvention infers the path convention of an absolute API path
// from its spelling. Two leading separators select Windows UNC or namespace
// syntax, including forward and mixed slashes, independently of the host; that
// favors UNC paths over ambiguous double-slash POSIX paths, which callers keep
// by converting with an explicit ConventionPosix. Relative paths report false
// and inferred prefixes still require validation.
func (p *LegacyAppPathString) InferAbsolutePathConvention() (PathConvention, bool) {
	if p == nil {
		return "", false
	}
	bytes := []byte(p.Value)
	hasWindowsDriveRoot := len(bytes) >= 3 && pathURIASCIIAlpha(bytes[0]) && bytes[1] == ':' && isWindowsSeparatorByte(bytes[2])
	hasWindowsUNCRoot := len(bytes) >= 2 && isWindowsSeparatorByte(bytes[0]) && isWindowsSeparatorByte(bytes[1])
	if hasWindowsDriveRoot || hasWindowsUNCRoot {
		return ConventionWindows, true
	}
	if len(bytes) > 0 && bytes[0] == '/' {
		return ConventionPosix, true
	}
	return "", false
}

func (p *LegacyAppPathString) ToInferredPathURI() (*PathURI, bool) {
	convention, ok := p.InferAbsolutePathConvention()
	if !ok {
		return nil, false
	}
	uri, err := p.ToPathURI(convention)
	if err != nil {
		return nil, false
	}
	return uri, true
}

func (p *LegacyAppPathString) RenderForUI() string {
	if p == nil {
		return ""
	}
	uri, ok := p.ToInferredPathURI()
	if !ok {
		return p.Value
	}
	return uri.NativePathString()
}

func decodeSegmentLossy(segment string) string {
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		decoded = segment
	}
	return lossyUTF8String(decoded)
}

// renderOpaqueFallback mirrors Rust render_opaque_fallback (#69103): an opaque
// payload renders only when it encodes an absolute path for the convention.
// POSIX needs a leading `/`; Windows needs a UTF-16LE drive root or a UNC or
// namespace prefix. Invalid UTF-8 becomes the replacement character.
func renderOpaqueFallback(data []byte, convention PathConvention) (string, bool) {
	switch convention {
	case ConventionPosix:
		if len(data) == 0 || data[0] != '/' {
			return "", false
		}
		return lossyUTF8Bytes(data), true
	case ConventionWindows:
		if len(data)%2 != 0 {
			return "", false
		}
		units := make([]uint16, len(data)/2)
		for i := range units {
			units[i] = uint16(data[i*2]) | uint16(data[i*2+1])<<8
		}
		isSeparator := func(value uint16) bool { return value == '\\' || value == '/' }
		hasDriveRoot := len(units) >= 3 && units[0] < 0x80 && pathURIASCIIAlpha(byte(units[0])) && units[1] == ':' && isSeparator(units[2])
		hasNamespaceRoot := len(units) >= 2 && isSeparator(units[0]) && isSeparator(units[1])
		if !hasDriveRoot && !hasNamespaceRoot {
			return "", false
		}
		return string(utf16.Decode(units)), true
	default:
		return "", false
	}
}

// lossyUTF8String mirrors Rust String::from_utf8_lossy: each invalid byte
// becomes the replacement character.
func lossyUTF8String(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	return lossyUTF8Bytes([]byte(text))
}

func lossyUTF8Bytes(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	var builder strings.Builder
	builder.Grow(len(raw))
	for len(raw) > 0 {
		character, size := utf8.DecodeRune(raw)
		if character == utf8.RuneError && size <= 1 {
			builder.WriteRune(utf8.RuneError)
			raw = raw[1:]
			continue
		}
		builder.Write(raw[:size])
		raw = raw[size:]
	}
	return builder.String()
}

// LegacyAppPathStringFromPathURIExact mirrors Rust
// LegacyAppPathString::from_path_uri_exact (#69103): render native text only
// when it still names the same file URI.
func LegacyAppPathStringFromPathURIExact(uri *PathURI, convention PathConvention) (LegacyAppPathString, bool) {
	native, err := LegacyAppPathStringFromURI(uri, convention)
	if err != nil {
		return LegacyAppPathString{}, false
	}
	parsed, err := native.ToPathURI(convention)
	if err != nil || parsed == nil {
		return LegacyAppPathString{}, false
	}
	relative, ok := parsed.RelativePathFrom(uri)
	if !ok || relative != "" {
		return LegacyAppPathString{}, false
	}
	return native, true
}

// LegacyAppPathStringFromInferredPathURIExact renders exact native text using
// the path convention encoded by the URI (Rust from_inferred_path_uri_exact).
func LegacyAppPathStringFromInferredPathURIExact(uri *PathURI) (LegacyAppPathString, bool) {
	if uri == nil {
		return LegacyAppPathString{}, false
	}
	convention, ok := uri.InferConvention()
	if !ok {
		return LegacyAppPathString{}, false
	}
	return LegacyAppPathStringFromPathURIExact(uri, convention)
}

// ImageViewFileReference renders an image-view path spelling for the API and
// returns its environment-qualified link (Rust #69103
// ThreadItemPayload::image_view / LegacyAppPathString::with_file_reference).
// The spelling is either a file URI or a native absolute path; anything else
// stays plain text without a link.
func ImageViewFileReference(spelling string, owner string) (string, *EnvironmentPathURI) {
	spelling = strings.TrimSpace(spelling)
	if spelling == "" {
		return "", nil
	}
	var path *PathURI
	if parsed, err := Parse(spelling); err == nil && parsed != nil {
		path = parsed
	} else {
		legacy := NewLegacyAppPathString(spelling)
		if inferred, ok := legacy.ToInferredPathURI(); ok {
			path = inferred
		}
	}
	if path == nil {
		return spelling, nil
	}
	label, link := WithFileReference(path, strings.TrimSpace(owner))
	return label.Value, link
}

// WithFileReference mirrors Rust LegacyAppPathString::with_file_reference
// (#69103): keep a successful image read visible even if there is no safe
// link. A remote filename alone could open a different file on this computer.
func WithFileReference(path *PathURI, owner string) (LegacyAppPathString, *EnvironmentPathURI) {
	if path == nil {
		return LegacyAppPathString{}, nil
	}
	remote := owner != "" && owner != EnvironmentLocalOwner
	var link *EnvironmentPathURI
	if owner != "" {
		if uri, err := NewEnvironmentPathURI(owner, path); err == nil && uri.Path().CheckFileLinkTarget() == nil {
			link = uri
		}
	}
	label, ok := LegacyAppPathStringFromInferredPathURIExact(path)
	if !ok {
		label = NewLegacyAppPathString(path.String())
	}
	if remote && link == nil {
		return NewLegacyAppPathString("[remote] " + label.Value), nil
	}
	return label, link
}
