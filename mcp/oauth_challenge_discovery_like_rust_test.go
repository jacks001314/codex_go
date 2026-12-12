package mcp

import (
	"reflect"
	"testing"
)

// Rust #67359: a resource_metadata pointer is only followed when it stays on
// the configured resource's origin and uses http(s).
func TestMCPOAuthChallengeSelectionKeepsPointerOnOriginLikeRust(t *testing.T) {
	const resource = "https://mcp.example/mcp"
	accepted := map[string]string{
		"same origin":            `Bearer resource_metadata="https://mcp.example/.well-known/oauth-protected-resource/mcp"`,
		"default port dropped":   `Bearer resource_metadata="https://mcp.example:443/meta.json"`,
		"relative pointer":       `Bearer resource_metadata="/meta.json"`,
		"other path same origin": `Bearer resource_metadata="https://mcp.example/other/meta"`,
	}
	for name, header := range accepted {
		metadataURL, _ := mcpOAuthChallengeSelection([]string{header}, resource)
		if metadataURL == "" {
			t.Fatalf("%s: metadata pointer was dropped", name)
		}
	}
	rejected := map[string]string{
		"other origin":      `Bearer resource_metadata="https://evil.example/meta.json"`,
		"other port":        `Bearer resource_metadata="https://mcp.example:8443/meta.json"`,
		"other scheme":      `Bearer resource_metadata="http://mcp.example/meta.json"`,
		"non-web scheme":    `Bearer resource_metadata="file:///etc/passwd"`,
		"protocol-relative": `Bearer resource_metadata="//evil.example/meta.json"`,
	}
	for name, header := range rejected {
		if metadataURL, _ := mcpOAuthChallengeSelection([]string{header}, resource); metadataURL != "" {
			t.Fatalf("%s: metadata pointer %q was followed", name, metadataURL)
		}
	}
}

// Rust #67359: scopes stay with the challenge that carried them, so a
// challenge without a pointer never borrows another challenge's metadata.
func TestMCPOAuthChallengeSelectionKeepsScopesWithTheirChallengeLikeRust(t *testing.T) {
	const resource = "https://mcp.example/mcp"
	header := `Bearer error="insufficient_scope", resource_metadata="https://mcp.example/meta.json", scope="scope-a scope-b", Basic realm="other"`
	metadataURL, scopes := mcpOAuthChallengeSelection([]string{header}, resource)
	if metadataURL != "https://mcp.example/meta.json" {
		t.Fatalf("metadata=%q", metadataURL)
	}
	if !reflect.DeepEqual(scopes, []string{"scope-a", "scope-b"}) {
		t.Fatalf("scopes = %#v", scopes)
	}

	// The first Bearer challenge has no scope; the second has scopes but no
	// pointer, so the scopes must not attach to the first challenge's metadata.
	mixed := []string{
		`Bearer resource_metadata="https://mcp.example/meta.json"`,
		`Bearer scope="other-scope"`,
	}
	if metadataURL, scopes := mcpOAuthChallengeSelection(mixed, resource); metadataURL != "https://mcp.example/meta.json" || len(scopes) != 0 {
		t.Fatalf("mixed: metadata=%q scopes=%#v", metadataURL, scopes)
	}

	// A scope-only challenge keeps contributing its scopes.
	if metadataURL, scopes := mcpOAuthChallengeSelection([]string{`Bearer scope="solo"`}, resource); metadataURL != "" || !reflect.DeepEqual(scopes, []string{"solo"}) {
		t.Fatalf("scope-only: metadata=%q scopes=%#v", metadataURL, scopes)
	}

	// A quoted comma stays inside its value instead of starting a challenge, so
	// it remains one scope token rather than two.
	if _, scopes := mcpOAuthChallengeSelection([]string{`Bearer scope="a,b"`}, resource); !reflect.DeepEqual(scopes, []string{"a,b"}) {
		t.Fatalf("quoted comma scopes = %#v", scopes)
	}
}
