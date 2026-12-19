package tui

import (
	"encoding/base64"
	"net/url"
	"os"
	pathpkg "path"
	"runtime"
	"strings"

	"codex_go/shell"
)

// Rust parity: codex-rs/tui/src/terminal_capabilities.rs terminal_file_link_host
// (#68986). A terminal can resolve file URLs on its own host, while an attached
// multiplexer or forwarded session may hand the URL to another machine.
type FileLinkHost struct {
	Named string
	Pane  bool
}

type fileLinkEnvironment struct {
	lookup     func(string) (string, bool)
	stdoutTTY  bool
	terminal   *shell.TerminalInfo
	goos       string
	osHostname func() (string, error)
}

func processFileLinkEnvironment() fileLinkEnvironment {
	return fileLinkEnvironment{
		lookup:     os.LookupEnv,
		stdoutTTY:  stdoutIsTerminal(),
		terminal:   shell.CurrentTerminalInfo(),
		goos:       runtime.GOOS,
		osHostname: os.Hostname,
	}
}

func envPresent(lookup func(string) (string, bool), key string) bool {
	if lookup == nil {
		return false
	}
	_, ok := lookup(key)
	return ok
}

func fileLinkEnvValue(lookup func(string) (string, bool), key string) string {
	if lookup == nil {
		return ""
	}
	value, _ := lookup(key)
	return value
}

func fileLinkNeedsMacOSFallback(info *shell.TerminalInfo, lookup func(string) (string, bool)) bool {
	if info == nil {
		return false
	}
	if info.Name == shell.TerminalWezTerm {
		return true
	}
	if info.Name == shell.TerminalUnknown {
		for _, key := range []string{"WEZTERM_VERSION", "WEZTERM_EXECUTABLE", "WEZTERM_PANE"} {
			if value, ok := lookup(key); ok && value != "" {
				return true
			}
		}
	}
	if info.Name != shell.TerminalGhostty {
		return false
	}
	version := ""
	if info.Version != nil {
		version = strings.TrimSpace(*info.Version)
	}
	return !semverAtLeast(version, 1, 4, 0)
}

// semverAtLeast mirrors terminal_capabilities::reports_at_least for the
// three-part versions used by Ghostty. A prerelease is below its release, while
// a build suffix such as 1.4.0+build remains equal to 1.4.0.
func semverAtLeast(raw string, wantMajor, wantMinor, wantPatch int) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	build := strings.SplitN(raw, "+", 2)
	core := strings.SplitN(build[0], "-", 2)
	parts := strings.Split(core[0], ".")
	if len(parts) != 3 {
		return false
	}
	values := [3]int{}
	for index, part := range parts {
		if part == "" {
			return false
		}
		value := 0
		for _, char := range part {
			if char < '0' || char > '9' {
				return false
			}
			value = value*10 + int(char-'0')
		}
		values[index] = value
	}
	want := [3]int{wantMajor, wantMinor, wantPatch}
	if values != want {
		return values[0] > want[0] ||
			(values[0] == want[0] && (values[1] > want[1] ||
				(values[1] == want[1] && values[2] > want[2])))
	}
	if len(core) == 2 && strings.TrimSpace(core[1]) != "" {
		return false
	}
	return true
}

func paneLocalFiles(info *shell.TerminalInfo, lookup func(string) (string, bool)) bool {
	if info == nil {
		return false
	}
	if info.Name == shell.TerminalVSCode && fileLinkEnvValue(lookup, "REMOTE_CONTAINERS") == "true" {
		return false
	}
	if envPresent(lookup, "SSH_TTY") || envPresent(lookup, "SSH_CONNECTION") || envPresent(lookup, "SSH_CLIENT") {
		return false
	}
	return !envPresent(lookup, "MOSH_IP")
}

func paneLocalFilesForHost(info *shell.TerminalInfo, lookup func(string) (string, bool)) bool {
	if info == nil || envPresent(lookup, "MOSH_IP") {
		return false
	}
	if info.Name == shell.TerminalVSCode && fileLinkEnvValue(lookup, "REMOTE_CONTAINERS") == "true" {
		return false
	}
	return true
}

func directFileSession(info *shell.TerminalInfo, lookup func(string) (string, bool)) bool {
	if info == nil || info.Name == shell.TerminalDumb || info.Multiplexer != nil {
		return false
	}
	if !paneLocalFiles(info, lookup) {
		return false
	}
	if term := fileLinkEnvValue(lookup, "TERM"); term == "dumb" || strings.HasPrefix(term, "screen") || strings.HasPrefix(term, "tmux") {
		return false
	}
	if envPresent(lookup, "TMUX") || envPresent(lookup, "TMUX_PANE") || envPresent(lookup, "ZELLIJ") ||
		envPresent(lookup, "ZELLIJ_SESSION_NAME") || envPresent(lookup, "ZELLIJ_VERSION") {
		return false
	}
	if value, ok := lookup("HERDR_ENV"); ok && value == "1" {
		return false
	}
	if value, ok := lookup("HC_TERMINAL_ID"); ok && value != "" {
		return false
	}
	return true
}

func fileLinkHostFor(info *shell.TerminalInfo, lookup func(string) (string, bool), stdoutTTY bool, goos string, hostname func() (string, error)) (FileLinkHost, bool) {
	if !stdoutTTY || info == nil {
		return FileLinkHost{}, false
	}
	ssh := envPresent(lookup, "SSH_TTY") || envPresent(lookup, "SSH_CONNECTION") || envPresent(lookup, "SSH_CLIENT")
	if (goos == "darwin" || ssh) && fileLinkNeedsMacOSFallback(info, lookup) {
		return FileLinkHost{}, false
	}
	term := fileLinkEnvValue(lookup, "TERM")
	if info.Name == shell.TerminalDumb || term == "dumb" ||
		!paneLocalFilesForHost(info, lookup) ||
		fileLinkEnvValue(lookup, "REMOTE_CONTAINERS") == "true" ||
		envPresent(lookup, "WSL_INTEROP") || envPresent(lookup, "WSL_DISTRO_NAME") {
		return FileLinkHost{}, false
	}
	if info.Name == shell.TerminalRex {
		if value, ok := lookup("REX_BLOCK"); !ok || value == "" {
			return FileLinkHost{}, false
		}
	}
	if (goos == "windows" || info.Name == shell.TerminalRex) && !envPresent(lookup, "STY") && directFileSession(info, lookup) {
		return FileLinkHost{Pane: true}, true
	}
	if !isUnixFileLinkHostPlatform(goos) {
		return FileLinkHost{}, false
	}
	name, err := hostname()
	name = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
	if err != nil || name == "" || name == "localhost" || name == "127.0.0.1" || name == "::1" {
		return FileLinkHost{}, false
	}
	return FileLinkHost{Named: name}, true
}

func isUnixFileLinkHostPlatform(goos string) bool {
	switch goos {
	case "linux", "darwin", "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "illumos", "aix":
		return true
	default:
		return false
	}
}

func TerminalFileLinkHost() (FileLinkHost, bool) {
	env := processFileLinkEnvironment()
	return fileLinkHostFor(env.terminal, env.lookup, env.stdoutTTY, env.goos, env.osHostname)
}

// FileLinkURL builds the OSC 8 destination for a visible document label without
// reading the target file. Relative paths resolve against cwd, and a named host
// is set only for Unix-style URLs that can safely be forwarded.
func FileLinkURL(cwd, destination string, host FileLinkHost) (string, bool) {
	destination = strings.TrimSpace(destination)
	if destination == "" || cwd == "" {
		return "", false
	}
	path := destination
	if !isAbsoluteFileLinkPath(path) {
		path = joinFileLinkPath(cwd, path)
	}
	if strings.ContainsRune(path, '\x00') || strings.ContainsAny(path, "\x07\x1b") {
		return "", false
	}
	native := strings.ReplaceAll(path, "\\", "/")
	if decoded, err := url.PathUnescape(native); err == nil && decoded != "" {
		native = decoded
	}
	native = pathpkg.Clean(native)
	if len(native) >= 2 && native[1] == ':' {
		native = "/" + native
	}
	if !strings.HasPrefix(native, "/") {
		return "", false
	}
	u := &url.URL{Scheme: "file", Path: native}
	if host.Named != "" {
		u.Host = host.Named
	}
	rendered := u.String()
	if len(rendered) > 8192 {
		return "", false
	}
	return rendered, true
}

func isAbsoluteFileLinkPath(path string) bool {
	return strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\\`) ||
		len(path) >= 3 && fileLinkIsASCIIAlpha(path[0]) && path[1] == ':' && (path[2] == '/' || path[2] == '\\')
}

func fileLinkIsASCIIAlpha(char byte) bool {
	return char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z'
}

func joinFileLinkPath(base, path string) string {
	base = strings.ReplaceAll(strings.TrimSpace(base), "\\", "/")
	path = strings.ReplaceAll(strings.TrimSpace(path), "\\", "/")
	if path == "" {
		return base
	}
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = "/"
	}
	return base + "/" + strings.TrimLeft(path, "/")
}

// OSC8Terminator returns the position and length of the terminator in an OSC 8
// destination payload. It mirrors terminal_hyperlinks::oscTerminator.
func OSC8Terminator(text string) (int, int) {
	return oscTerminator(text)
}

// LocalFileLinkDestination reports whether an OSC 8 destination is a local
// file URL that can be rebound to a terminal-host file URL.
func LocalFileLinkDestination(destination string) (string, bool) {
	if !strings.HasPrefix(destination, "file://") {
		return "", false
	}
	parsed, err := url.Parse(destination)
	if err != nil || parsed.Scheme != "file" || parsed.Host != "" {
		return "", false
	}
	path := parsed.Path
	if path == "" {
		return "", false
	}
	return path, true
}

// RewriteLocalFileLinkURL resolves a rendered local file link against cwd and
// builds either a pane-local URL or a host-qualified URL for forwarded panes.
func RewriteLocalFileLinkURL(cwd, destination string, host FileLinkHost) (string, bool) {
	path, ok := LocalFileLinkDestination(destination)
	if !ok {
		return "", false
	}
	if parsed, err := url.PathUnescape(path); err == nil && parsed != "" {
		path = parsed
	}
	return FileLinkURL(cwd, path, host)
}

// StripLocalFileLinkHyperlinks removes OSC 8 wrappers around local file links
// while preserving their visible text and all other terminal hyperlinks.
func StripLocalFileLinkHyperlinks(text string) string {
	return rewriteOSC8FileLinks(text, func(destination string) (string, bool) {
		if _, ok := LocalFileLinkDestination(destination); ok {
			return "", false
		}
		return destination, true
	})
}

// RewriteLocalFileLinkHyperlinks re-targets OSC 8 file links in a rendered
// transcript. Non-file OSC 8 sequences and their visible labels are preserved.
func RewriteLocalFileLinkHyperlinks(text, cwd string, host FileLinkHost) string {
	return rewriteOSC8FileLinks(text, func(destination string) (string, bool) {
		rewritten, ok := RewriteLocalFileLinkURL(cwd, destination, host)
		if !ok {
			return "", false
		}
		return rewritten, true
	})
}

// LocalFileLinkMarkerPrefix identifies an app-internal OSC 8 destination for a
// local file link. The marker remains in painted rows so Ctrl-click can open the
// sidebar reader even when a file URL must not be sent to the terminal.
const LocalFileLinkMarkerPrefix = "codex-file://"

func MarkLocalFileLinkDestination(destination string) string {
	if _, ok := LocalFileLinkDestination(destination); !ok {
		return destination
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte(destination))
	return LocalFileLinkMarkerPrefix + encoded
}

func ResolveLocalFileLinkMarker(destination string) (string, bool) {
	encoded, ok := strings.CutPrefix(destination, LocalFileLinkMarkerPrefix)
	if !ok || encoded == "" {
		return "", false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(decoded) == 0 {
		return "", false
	}
	original := string(decoded)
	if _, ok := LocalFileLinkDestination(original); !ok {
		return "", false
	}
	return original, true
}

// MarkerLocalFileLinkHyperlinks converts rendered transcript file links to the
// app-internal marker without changing their visible labels.
func MarkerLocalFileLinkHyperlinks(text string) string {
	return rewriteOSC8FileLinks(text, func(destination string) (string, bool) {
		if _, ok := LocalFileLinkDestination(destination); ok {
			return MarkLocalFileLinkDestination(destination), true
		}
		return destination, true
	})
}

// ResolveTerminalFileLinkHyperlinks converts app markers into pane-local or
// host-qualified file URLs when terminal links are allowed, and otherwise drops
// only the OSC 8 wrapper. Non-marker links are preserved.
func ResolveTerminalFileLinkHyperlinks(text, cwd string, host FileLinkHost, enabled bool) string {
	return rewriteOSC8FileLinks(text, func(destination string) (string, bool) {
		original, ok := ResolveLocalFileLinkMarker(destination)
		if !ok {
			return destination, true
		}
		if !enabled {
			return "", false
		}
		path, pathOK := LocalFileLinkDestination(original)
		if !pathOK || IsTerminalRevealFileLink(path) {
			return "", false
		}
		rewritten, ok := RewriteLocalFileLinkURL(cwd, original, host)
		if !ok {
			return "", false
		}
		return rewritten, true
	})
}

// IsTerminalRevealFileLink mirrors Rust sidebar_file::default_action Reveal.
// OSC 8 can only open a file, so publishing an archive or installer URL could
// execute it on a terminal that follows labels rather than visible paths.
// TerminalFileLinkAction classifies a local transcript file for the desktop
// handoff. It mirrors Rust sidebar_file::default_action without taking a
// dependency on the TUI model. Source and Markdown files return no action.
type TerminalFileLinkAction string

const (
	TerminalFileOpenDefault TerminalFileLinkAction = "open_default"
	TerminalFileOpenBrowser TerminalFileLinkAction = "open_browser"
	TerminalFileReveal      TerminalFileLinkAction = "reveal"
)

func TerminalFileLinkActionFor(path string, imagePreview bool) (TerminalFileLinkAction, bool) {
	clean := strings.TrimSpace(strings.ReplaceAll(path, "\\", "/"))
	if clean == "" {
		return "", false
	}
	base := clean
	if index := strings.LastIndex(base, "/"); index >= 0 {
		base = base[index+1:]
	}
	base = strings.ToLower(base)
	dot := strings.LastIndex(base, ".")
	if dot < 0 || dot == len(base)-1 {
		return "", false
	}
	ext := base[dot+1:]
	switch ext {
	case "html", "htm":
		return TerminalFileOpenBrowser, true
	case "png", "jpg", "jpeg", "webp":
		if imagePreview {
			return "", false
		}
		return TerminalFileOpenDefault, true
	case "svg", "gif", "heic", "heif", "tif", "tiff", "bmp", "avif", "pdf", "doc", "docx", "odt", "rtf",
		"xls", "xlsx", "ods", "ppt", "pptx", "odp", "mp4", "mov", "webm", "mkv", "m4v", "avi", "mp3", "wav",
		"m4a", "ogg", "flac", "aac":
		return TerminalFileOpenDefault, true
	case "zip", "tar", "gz", "tgz", "7z", "rar", "exe", "app", "dmg", "pkg", "msi", "msix", "command":
		return TerminalFileReveal, true
	case "xz":
		if strings.HasSuffix(base, ".tar.xz") {
			return TerminalFileReveal, true
		}
	}
	return "", false
}

func IsTerminalRevealFileLink(path string) bool {
	action, ok := TerminalFileLinkActionFor(path, false)
	return ok && action == TerminalFileReveal
}

func rewriteOSC8FileLinks(text string, transform func(string) (string, bool)) string {
	if !strings.Contains(text, "\x1b]8;;") {
		return text
	}
	var out strings.Builder
	pos := 0
	for pos < len(text) {
		openRel := strings.Index(text[pos:], "\x1b]8;;")
		if openRel < 0 {
			out.WriteString(text[pos:])
			break
		}
		open := pos + openRel
		out.WriteString(text[pos:open])
		payloadStart := open + len("\x1b]8;;")
		end, terminator := oscTerminator(text[payloadStart:])
		if end < 0 {
			out.WriteString(text[open:])
			break
		}
		destination := text[payloadStart : payloadStart+end]
		bodyStart := payloadStart + end + terminator
		if destination == "" {
			out.WriteString(text[open:bodyStart])
			pos = bodyStart
			continue
		}
		closeRel := strings.Index(text[bodyStart:], "\x1b]8;;")
		if closeRel < 0 {
			out.WriteString(text[open:bodyStart])
			pos = bodyStart
			continue
		}
		close := bodyStart + closeRel
		closePayloadStart := close + len("\x1b]8;;")
		closeEnd, closeTerminator := oscTerminator(text[closePayloadStart:])
		if closeEnd < 0 || text[closePayloadStart:closePayloadStart+closeEnd] != "" {
			out.WriteString(text[open:bodyStart])
			pos = bodyStart
			continue
		}
		body := text[bodyStart:close]
		if rewritten, keep := transform(destination); keep {
			out.WriteString("\x1b]8;;")
			out.WriteString(rewritten)
			out.WriteString("\x07")
			out.WriteString(body)
			out.WriteString("\x1b]8;;\x07")
		} else {
			out.WriteString(body)
		}
		pos = closePayloadStart + closeEnd + closeTerminator
	}
	return out.String()
}
