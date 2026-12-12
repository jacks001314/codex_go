package mcp

import (
	"strings"
	"testing"
)

// Rust #67359: the resource authorization server may add scopes to the bearer,
// but Codex binds the token to the IdP's grant, so a scope outside the ID-JAG
// authorization is rejected instead of widening the enterprise policy.
func TestEMARejectsScopesOutsideIDJAGGrantLikeRust(t *testing.T) {
	granted := map[string]struct{}{"read": {}, "write": {}}
	subset := "read"
	equal := "read write"
	superset := "read write admin"
	for _, testCase := range []struct {
		name       string
		scope      *string
		wantReject bool
	}{
		{name: "omitted scope keeps the grant", scope: nil},
		{name: "subset of the grant", scope: &subset},
		{name: "exactly the grant", scope: &equal},
		{name: "beyond the grant", scope: &superset, wantReject: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			response := &mcpEMAMCPAccessTokenResponse{
				AccessToken: "bearer-token",
				TokenType:   "Bearer",
				Scope:       testCase.scope,
			}
			token, err := response.Validate("https://mcp.example", granted)
			if testCase.wantReject {
				if err == nil || !strings.Contains(err.Error(), "outside the ID-JAG") {
					t.Fatalf("Validate() error = %v, want a scope rejection", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if token == nil || token.AccessToken != "bearer-token" {
				t.Fatalf("token = %#v", token)
			}
		})
	}
}
