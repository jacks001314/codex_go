package utils

import (
	"net/url"
	"strings"
)

// IsWindowsDeviceName mirrors Rust is_windows_device_name (#69097): Win32
// checks for DOS devices only in the final component of a drive path. NUL can
// be a parent directory, or an ordinary file on a share.
func IsWindowsDeviceName(name string) bool {
	base, _, _ := strings.Cut(name, ".")
	stem := strings.TrimRight(base, " ")
	if matchesASCIIFold(stem, []string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$"}) {
		return true
	}
	port, hasPort := trimDevicePortSuffix(stem)
	return hasPort && matchesASCIIFold(port, []string{"COM", "LPT"})
}

func trimDevicePortSuffix(stem string) (string, bool) {
	runes := []rune(stem)
	if len(runes) == 0 {
		return "", false
	}
	last := runes[len(runes)-1]
	if (last >= '1' && last <= '9') || last == '¹' || last == '²' || last == '³' {
		return string(runes[:len(runes)-1]), true
	}
	return "", false
}

func matchesASCIIFold(value string, choices []string) bool {
	for _, choice := range choices {
		if strings.EqualFold(value, choice) {
			return true
		}
	}
	return false
}

// CheckFileLinkTarget mirrors Rust PathUri::check_file_link_target (#69097):
// reject Windows device, stream and IPC targets before offering or following a
// file link. This does not authorize access to the file.
func (u *PathURI) CheckFileLinkTarget() error {
	if convention, ok := u.InferConvention(); ok && convention == ConventionWindows {
		return checkWindowsFileAccess(u)
	}
	return nil
}

func checkWindowsFileAccess(uri *PathURI) error {
	if uri == nil || uri.url == nil || uri.IsOpaque() {
		return &ParseError{Reason: "expected a Windows file path"}
	}
	decoded, err := url.PathUnescape(uri.EncodedPath())
	if err != nil {
		return &ParseError{Reason: "expected a UTF-8 Windows path"}
	}
	if !strings.HasPrefix(decoded, "/") {
		return &ParseError{Reason: "invalid Windows filename"}
	}
	parts := strings.Split(decoded[1:], "/")
	root := parts[0]
	rest := parts[1:]
	last := ""
	if len(rest) > 0 {
		last = rest[len(rest)-1]
	}
	invalid := func(value string) bool {
		return strings.TrimRight(value, " .") == "" || windowsInvalidFilenameChars(value)
	}
	if host := uri.Host(); host != "" {
		if invalid(host) || invalid(root) || matchesASCIIFold(root, []string{"pipe", "mailslot", "IPC$"}) {
			return &ParseError{Reason: "invalid UNC server or share"}
		}
	} else if IsWindowsDeviceName(last) {
		return &ParseError{Reason: "invalid Windows filename"}
	}
	if strings.HasSuffix(last, " ") {
		return &ParseError{Reason: "invalid Windows filename"}
	}
	for _, segment := range rest {
		if strings.HasSuffix(segment, ".") || windowsInvalidFilenameChars(segment) {
			return &ParseError{Reason: "invalid Windows filename"}
		}
	}
	return nil
}

func windowsInvalidFilenameChars(name string) bool {
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b <= 31 || b == '<' || b == '>' || b == ':' || b == '"' || b == '|' || b == '?' || b == '*' {
			return true
		}
	}
	return false
}
