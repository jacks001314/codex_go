package mcp

import (
	"net/url"
	"strings"
)

// mcpAuthChallenge is one WWW-Authenticate challenge: its scheme plus the
// parameters that followed it.
type mcpAuthChallenge struct {
	scheme string
	params map[string]string
}

// mcpOAuthChallengeSelection picks the discovery pointer and its scopes from the
// resource's WWW-Authenticate challenges. Each challenge keeps its own scopes
// with its own metadata pointer, and a pointer is used only when it resolves to
// an http(s) URL on the configured resource's origin (Rust #67359), so
// discovery never follows a pointer that leaves the resource.
func mcpOAuthChallengeSelection(headers []string, serverURL string) (string, []string) {
	resource, resourceErr := url.Parse(strings.TrimSpace(serverURL))
	var scopesWithoutPointer []string
	for _, header := range headers {
		for _, challenge := range splitMCPAuthChallenges(header) {
			if !strings.EqualFold(challenge.scheme, "Bearer") {
				continue
			}
			scopes := normalizeMCPOAuthScopes(strings.Fields(challenge.params["scope"]))
			if resolved, ok := mcpOAuthSameOriginResourceMetadata(resource, resourceErr, challenge.params["resource_metadata"]); ok {
				return resolved, scopes
			}
			if len(scopesWithoutPointer) == 0 && len(scopes) > 0 {
				// A challenge that only advertises scopes still contributes them,
				// but it never borrows another challenge's pointer.
				scopesWithoutPointer = scopes
			}
		}
	}
	return "", scopesWithoutPointer
}

// mcpOAuthSameOriginResourceMetadata resolves a `resource_metadata` pointer and
// reports it only when it is an absolute http(s) URL on the resource's origin.
func mcpOAuthSameOriginResourceMetadata(resource *url.URL, resourceErr error, pointer string) (string, bool) {
	pointer = strings.TrimSpace(pointer)
	if pointer == "" || resourceErr != nil || resource == nil {
		return "", false
	}
	parsed, err := url.Parse(pointer)
	if err != nil {
		return "", false
	}
	if !parsed.IsAbs() {
		if resource == nil {
			return "", false
		}
		resolved, resolveErr := resource.Parse(pointer)
		if resolveErr != nil {
			return "", false
		}
		parsed = resolved
	}
	if !mcpOAuthWebScheme(parsed.Scheme) || !mcpOAuthWebScheme(resource.Scheme) {
		return "", false
	}
	if mcpOAuthOrigin(parsed) != mcpOAuthOrigin(resource) {
		return "", false
	}
	return parsed.String(), true
}

func mcpOAuthWebScheme(scheme string) bool {
	return strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")
}

// mcpOAuthOrigin renders scheme://host with the default port removed so an
// explicit :443 or :80 still compares equal to its implicit form.
func mcpOAuthOrigin(parsed *url.URL) string {
	if parsed == nil {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Host)
	switch {
	case scheme == "http" && strings.HasSuffix(host, ":80"):
		host = strings.TrimSuffix(host, ":80")
	case scheme == "https" && strings.HasSuffix(host, ":443"):
		host = strings.TrimSuffix(host, ":443")
	}
	return scheme + "://" + host
}

// splitMCPAuthChallenges splits a header into challenges. A segment whose first
// token already contains '=' is a parameter of the challenge in progress;
// anything else starts a new challenge with that token as its scheme.
func splitMCPAuthChallenges(header string) []mcpAuthChallenge {
	var challenges []mcpAuthChallenge
	for _, segment := range mcpAuthSplitUnquoted(header) {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			continue
		}
		first := segment
		if fields := strings.Fields(segment); len(fields) > 0 {
			first = fields[0]
		}
		if strings.Contains(first, "=") {
			if len(challenges) == 0 {
				continue
			}
			name, value, ok := mcpAuthParam(segment)
			if !ok {
				continue
			}
			current := &challenges[len(challenges)-1]
			if _, exists := current.params[name]; !exists {
				current.params[name] = value
			}
			continue
		}
		fields := strings.Fields(segment)
		challenge := mcpAuthChallenge{scheme: fields[0], params: map[string]string{}}
		if len(fields) > 1 {
			if name, value, ok := mcpAuthParam(strings.Join(fields[1:], " ")); ok {
				challenge.params[name] = value
			}
		}
		challenges = append(challenges, challenge)
	}
	return challenges
}

// mcpAuthParam reads one auth-param segment as name=value, where the name is the
// last token before the first '='.
func mcpAuthParam(segment string) (string, string, bool) {
	equals := strings.IndexByte(segment, '=')
	if equals <= 0 {
		return "", "", false
	}
	nameFields := strings.Fields(segment[:equals])
	if len(nameFields) == 0 {
		return "", "", false
	}
	name := strings.ToLower(nameFields[len(nameFields)-1])
	raw := strings.TrimSpace(segment[equals+1:])
	if raw == "" {
		return name, "", true
	}
	if raw[0] == '"' {
		value, ok := mcpAuthQuotedValue(raw)
		if !ok {
			return name, "", true
		}
		return name, value, true
	}
	return name, strings.Fields(raw)[0], true
}

// mcpAuthQuotedValue reads a quoted-string, honouring backslash escapes.
func mcpAuthQuotedValue(raw string) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' {
		return "", false
	}
	var value strings.Builder
	for index := 1; index < len(raw); index++ {
		switch raw[index] {
		case '\\':
			index++
			if index >= len(raw) {
				return "", false
			}
			value.WriteByte(raw[index])
		case '"':
			return value.String(), true
		default:
			value.WriteByte(raw[index])
		}
	}
	return "", false
}

// mcpAuthSplitUnquoted splits on top-level commas, keeping quoted commas intact.
func mcpAuthSplitUnquoted(header string) []string {
	var segments []string
	start := 0
	inQuotes := false
	for index := 0; index < len(header); index++ {
		switch header[index] {
		case '\\':
			if inQuotes && index+1 < len(header) {
				index++
			}
		case '"':
			inQuotes = !inQuotes
		case ',':
			if !inQuotes {
				segments = append(segments, header[start:index])
				start = index + 1
			}
		}
	}
	segments = append(segments, header[start:])
	return segments
}
