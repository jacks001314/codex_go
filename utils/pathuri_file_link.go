package utils

import (
	"fmt"
	"net/url"
	"strings"
)

// intoFileLink mirrors Rust PathUri::into_file_link (#69076): give equivalent
// file references one key without changing the file they name.
func (u *PathURI) intoFileLink() (*PathURI, error) {
	if u == nil || u.url == nil {
		return nil, &ParseError{Reason: "path URI is nil"}
	}
	depth, ok := u.LexicalDepth()
	if !ok {
		return nil, &ParseError{Reason: "ambiguous file path", Path: u.String()}
	}
	convention, hasConvention := u.InferConvention()
	driveOrShare := hasConvention && convention == ConventionWindows
	root := depth == 0
	if driveOrShare {
		root = depth == 1
	}
	encoded := u.EncodedPath()
	if strings.HasPrefix(encoded, "//") || (driveOrShare && depth == 0) {
		return nil, &ParseError{Reason: "ambiguous UNC server", Path: u.String()}
	}
	if strings.HasSuffix(encoded, "/") && (!root || strings.HasSuffix(encoded, "//")) {
		return nil, &ParseError{Reason: "unexpected trailing separator", Path: u.String()}
	}
	decodedBytes := u.DecodedPathBytes()
	if decodedBytes == nil {
		return nil, &ParseError{Reason: "malformed percent escape", Path: u.String()}
	}
	var canonical strings.Builder
	first := true
	for _, part := range strings.Split(string(decodedBytes), "/") {
		if part == "" {
			continue
		}
		appendPathURISegment(&canonical, []byte(part), first)
		first = false
	}
	if root {
		canonical.WriteString("/")
	}
	raw := canonical.String()
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return nil, &ParseError{Reason: "malformed percent escape", Path: u.String()}
	}
	clone := u.Clone()
	clone.url.Path = decoded
	clone.url.RawPath = raw
	if next, ok := clone.InferConvention(); hasConvention != ok || (ok && next != convention) {
		return nil, &ParseError{Reason: "ambiguous drive letter", Path: u.String()}
	}
	return clone, nil
}

// startsWithDrivePipe mirrors Rust starts_with_drive_pipe: URL parsers treat a
// leading `C|` as a drive even in a POSIX filename.
func startsWithDrivePipe(segment []byte) bool {
	if len(segment) < 2 || !pathURIASCIIAlpha(segment[0]) || segment[1] != '|' {
		return false
	}
	return len(segment) == 2 || segment[2] == '/'
}

// appendPathURISegment mirrors Rust absolute_path_normalization::append_segment:
// encode the bytes a file URL would strip, change or reinterpret.
func appendPathURISegment(builder *strings.Builder, segment []byte, first bool) {
	drivePipe := first && startsWithDrivePipe(segment)
	builder.WriteString("/")
	for _, b := range segment {
		switch {
		case b <= 32 || b == '%' || b == '?' || b == '#' || b == '\\' || b >= 0x7f:
			builder.WriteString(fmt.Sprintf("%%%02X", b))
		case b == '|' && drivePipe:
			builder.WriteString("%7C")
		default:
			builder.WriteByte(b)
		}
	}
}
