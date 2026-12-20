package utils

import (
	"runtime"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// RelativePathFrom mirrors Rust PathUri::relative_path_from: it renders this
// URI relative to an ancestor base using the path convention inferred from
// the URIs, never the routing host's. Percent-escaped native path separators
// fail closed, and opaque fallback URIs are only relative to themselves.
func (u *PathURI) RelativePathFrom(base *PathURI) (string, bool) {
	if u == nil || base == nil || u.url == nil || base.url == nil {
		return "", false
	}
	if u.Equal(base) {
		return "", true
	}
	if opaqueFallbackBytes(u.url) != nil || opaqueFallbackBytes(base.url) != nil {
		return "", false
	}
	convention, ok := u.InferConvention()
	baseConvention, baseOK := base.InferConvention()
	if !ok || !baseOK || convention != baseConvention {
		return "", false
	}
	// Rust's URL parser stores hosts lowercased; Go's keeps the input case.
	if !bytesEqualFoldASCII([]byte(u.Host()), []byte(base.Host())) {
		return "", false
	}
	segments, ok := pathURIContainmentSegments(u.url, convention)
	if !ok {
		return "", false
	}
	baseSegments, ok := pathURIContainmentSegments(base.url, convention)
	if !ok {
		return "", false
	}
	remaining, ok := stripNativePathSegmentsPrefix(segments, baseSegments, convention)
	if !ok {
		return "", false
	}
	separator := "/"
	if convention == ConventionWindows {
		separator = `\`
	}
	decoded := make([]string, 0, len(remaining))
	for _, segment := range remaining {
		decoded = append(decoded, decodeURIPathSegment(segment))
	}
	return strings.Join(decoded, separator), true
}

// stripNativePathSegmentsPrefix mirrors Rust strip_native_path_segments_prefix:
// the base must be a complete prefix of the candidate's path segments.
func stripNativePathSegmentsPrefix(path []string, base []string, convention PathConvention) ([]string, bool) {
	if len(path) < len(base) {
		return nil, false
	}
	for i := range base {
		if !nativePathSegmentEqual(path[i], base[i], convention) {
			return nil, false
		}
	}
	return path[len(base):], true
}

func nativePathSegmentEqual(path string, base string, convention PathConvention) bool {
	if convention == ConventionWindows {
		if bytesEqualFoldASCII([]byte(path), []byte(base)) {
			return true
		}
		return bytesEqualFoldASCII(
			[]byte(decodeURIPathSegment(path)),
			[]byte(decodeURIPathSegment(base)),
		)
	}
	if path == base {
		return true
	}
	if !strings.ContainsRune(path, '%') && !strings.ContainsRune(base, '%') {
		return false
	}
	pathBytes, ok := decodePercentBinary(path)
	if !ok {
		return false
	}
	baseBytes, ok := decodePercentBinary(base)
	if !ok {
		return false
	}
	return string(pathBytes) == string(baseBytes)
}

// decodeURIPathSegment mirrors Rust decode_uri_path: percent-decode when the
// result is valid UTF-8, otherwise keep the encoded spelling.
func decodeURIPathSegment(segment string) string {
	decoded, ok := decodePercentBinary(segment)
	if !ok || !utf8.Valid(decoded) {
		return segment
	}
	return string(decoded)
}

// RelativePathTo mirrors Rust PathUri::relative_path_to (#69499). Unlike
// RelativePathFrom, it can reach a sibling through `..`. Only text that
// resolves to the exact file is returned, even under a byte-valued cwd.
func (u *PathURI) RelativePathTo(target *PathURI) (string, bool) {
	if u == nil || target == nil || u.url == nil || target.url == nil {
		return "", false
	}
	if u.url.Opaque != "" || target.url.Opaque != "" {
		return "", false
	}
	if u.url.Scheme != target.url.Scheme || u.url.Port() != target.url.Port() ||
		!bytesEqualFoldASCII([]byte(u.Host()), []byte(target.Host())) {
		return "", false
	}
	basePath := u.EncodedPath()
	targetPath := target.EncodedPath()
	if !strings.HasPrefix(basePath, "/") || !strings.HasPrefix(targetPath, "/") {
		return "", false
	}
	if !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}
	relative := makeRelativeURLPath(basePath, targetPath)
	name, ok := decodePercentUTF8(relative)
	if !ok || name == "" {
		return "", false
	}
	joined, err := u.Join(name)
	if err != nil || joined == nil || joined.String() != target.String() {
		return "", false
	}
	return name, true
}

// decodePercentUTF8 mirrors urlencoding::decode: strict UTF-8 percent decode
// that preserves '+' literally and fails on invalid UTF-8.
func decodePercentUTF8(value string) (string, bool) {
	decoded, ok := decodePercentBinary(value)
	if !ok || !utf8.Valid(decoded) {
		return "", false
	}
	return string(decoded), true
}

// makeRelativeURLPath mirrors url::Url::make_relative for a base path that
// already ends with a slash (Rust pop_if_empty().push("")).
func makeRelativeURLPath(basePath string, targetPath string) string {
	baseDir, baseFilename := extractPathFilename(basePath)
	targetDir, targetFilename := extractPathFilename(targetPath)
	baseSegments := strings.Split(baseDir, "/")
	targetSegments := strings.Split(targetDir, "/")
	common := 0
	for common < len(baseSegments) && common < len(targetSegments) && baseSegments[common] == targetSegments[common] {
		common++
	}
	var relative strings.Builder
	for _, segment := range baseSegments[common:] {
		if segment == "" {
			break
		}
		if relative.Len() > 0 {
			relative.WriteByte('/')
		}
		relative.WriteString("..")
	}
	for _, segment := range targetSegments[common:] {
		if relative.Len() > 0 {
			relative.WriteByte('/')
		}
		relative.WriteString(segment)
	}
	if relative.Len() > 0 || baseFilename != targetFilename {
		if targetFilename == "" {
			relative.WriteByte('/')
		} else {
			if relative.Len() > 0 {
				relative.WriteByte('/')
			}
			relative.WriteString(targetFilename)
		}
	}
	return relative.String()
}

func extractPathFilename(value string) (string, string) {
	lastSlash := strings.LastIndex(value, "/")
	if lastSlash < 0 {
		lastSlash = 0
	}
	directory := value[:lastSlash]
	filename := value[lastSlash:]
	if filename == "" {
		return directory, ""
	}
	return directory, filename[1:]
}

// ForFileLink mirrors Rust PathUri::for_file_link (#69144): return a clickable
// URL only if opening it preserves the original filename.
func ForFileLink(nativePath string) *PathURI {
	if runtime.GOOS != "windows" {
		// A parent can cross a symlink. A trailing slash requires a directory.
		uri, err := FromHostNativePath(nativePath)
		if err != nil || uri == nil {
			return nil
		}
		if decoded := uri.DecodedPathBytes(); decoded == nil || string(decoded) != nativePath {
			return nil
		}
		link, err := uri.intoFileLink()
		if err != nil {
			return nil
		}
		return link
	}
	if !utf8.ValidString(nativePath) {
		return nil
	}
	verbatim := strings.HasPrefix(nativePath, `\\?\`)
	for _, segment := range strings.FieldsFunc(nativePath, func(ch rune) bool {
		return ch == '\\' || ch == '/'
	}) {
		if segment == "." || segment == ".." {
			return nil
		}
	}
	if verbatim {
		rest := strings.TrimPrefix(nativePath, `\\?\`)
		if strings.ContainsRune(rest, '/') || strings.Contains(rest, `\\`) {
			return nil
		}
	}
	uri, err := fromWindowsPath(nativePath)
	if err != nil || uri == nil {
		return nil
	}
	link, err := uri.intoFileLink()
	if err != nil {
		return nil
	}
	if err := link.CheckFileLinkTarget(); err != nil {
		return nil
	}
	// Ordinary Windows link handlers can still be limited to MAX_PATH.
	if verbatim && len(utf16.Encode([]rune(link.NativePathString()))) >= 260 {
		return nil
	}
	return link
}
