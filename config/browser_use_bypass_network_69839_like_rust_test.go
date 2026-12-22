package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestBrowserUseBypassNetworkSandboxPolicyRequirementLikeRust mirrors Rust
// #69839: configRequirements/read exposes browser_use.bypass_network_sandbox_policy
// as browserUse.bypassNetworkSandboxPolicy, keeping explicit true and false, and
// a browser_use table that only sets this field is not treated as empty.
func TestBrowserUseBypassNetworkSandboxPolicyRequirementLikeRust(t *testing.T) {
	for _, want := range []bool{true, false} {
		body := "[browser_use]\nbypass_network_sandbox_policy = " + map[bool]string{true: "true", false: "false"}[want] + "\n"
		requirements, err := ParseRequirementsTOML([]byte(body))
		if err != nil {
			t.Fatalf("ParseRequirementsTOML(%q) error = %v", body, err)
		}
		if requirements == nil || requirements.BrowserUse == nil || requirements.BrowserUse.BypassNetworkSandboxPolicy == nil {
			t.Fatalf("browser_use %s did not parse: %#v", body, requirements)
		}
		if got := *requirements.BrowserUse.BypassNetworkSandboxPolicy; got != want {
			t.Fatalf("bypassNetworkSandboxPolicy = %v, want %v", got, want)
		}
		encoded, err := json.Marshal(requirements)
		if err != nil {
			t.Fatalf("marshal requirements: %v", err)
		}
		wantJSON := `"bypassNetworkSandboxPolicy":` + map[bool]string{true: "true", false: "false"}[want]
		if !strings.Contains(string(encoded), wantJSON) {
			t.Fatalf("requirements JSON = %s, want %s", encoded, wantJSON)
		}
	}

	absent, err := ParseRequirementsTOML([]byte("[browser_use]\nallow_history_access = true\n"))
	if err != nil {
		t.Fatalf("ParseRequirementsTOML error = %v", err)
	}
	if absent == nil || absent.BrowserUse == nil || absent.BrowserUse.BypassNetworkSandboxPolicy != nil {
		t.Fatalf("absent bypassNetworkSandboxPolicy = %#v", absent)
	}
	encoded, err := json.Marshal(absent)
	if err != nil {
		t.Fatalf("marshal absent requirements: %v", err)
	}
	if !strings.Contains(string(encoded), `"bypassNetworkSandboxPolicy":null`) {
		t.Fatalf("absent bypassNetworkSandboxPolicy should serialize as null: %s", encoded)
	}
}

// TestBrowserUseBypassNetworkSandboxPolicyLayerPrecedenceLikeRust mirrors Rust
// #69839 stack precedence: a higher layer replaces the policy only when it
// specifies a value, so an empty [browser_use] table keeps the lower value and
// the other browser policy fields survive a partial override.
func TestBrowserUseBypassNetworkSandboxPolicyLayerPrecedenceLikeRust(t *testing.T) {
	parse := func(body string) *ConfigRequirements {
		t.Helper()
		requirements, err := ParseRequirementsTOML([]byte(body))
		if err != nil {
			t.Fatalf("ParseRequirementsTOML(%q) error = %v", body, err)
		}
		return requirements
	}
	for _, tc := range []struct {
		name     string
		lower    string
		higher   string
		expected bool
	}{
		{"true|empty", "[browser_use]\nbypass_network_sandbox_policy = true", "[browser_use]", true},
		{"false|empty", "[browser_use]\nbypass_network_sandbox_policy = false", "[browser_use]", false},
		{"true|false", "[browser_use]\nbypass_network_sandbox_policy = true", "[browser_use]\nbypass_network_sandbox_policy = false", false},
		{"false|true", "[browser_use]\nbypass_network_sandbox_policy = false", "[browser_use]\nbypass_network_sandbox_policy = true", true},
	} {
		merged := mergeConfigRequirements(parse(tc.lower), parse(tc.higher))
		if merged == nil || merged.BrowserUse == nil || merged.BrowserUse.BypassNetworkSandboxPolicy == nil {
			t.Fatalf("%s: composed browser_use = %#v", tc.name, merged)
		}
		if got := *merged.BrowserUse.BypassNetworkSandboxPolicy; got != tc.expected {
			t.Fatalf("%s: bypassNetworkSandboxPolicy = %v, want %v", tc.name, got, tc.expected)
		}
	}

	merged := mergeConfigRequirements(
		parse("[browser_use]\nallow_webmcp = false\nbypass_network_sandbox_policy = true\n"),
		parse("[browser_use]\nallow_history_access = true\n"),
	)
	if merged == nil || merged.BrowserUse == nil {
		t.Fatalf("partial browser_use override lost the table: %#v", merged)
	}
	if merged.BrowserUse.AllowWebmcp == nil || *merged.BrowserUse.AllowWebmcp {
		t.Fatalf("lower allow_webmcp = %#v", merged.BrowserUse.AllowWebmcp)
	}
	if merged.BrowserUse.BypassNetworkSandboxPolicy == nil || !*merged.BrowserUse.BypassNetworkSandboxPolicy {
		t.Fatalf("lower bypass_network_sandbox_policy = %#v", merged.BrowserUse.BypassNetworkSandboxPolicy)
	}
	if merged.BrowserUse.AllowHistoryAccess == nil || !*merged.BrowserUse.AllowHistoryAccess {
		t.Fatalf("higher allow_history_access = %#v", merged.BrowserUse.AllowHistoryAccess)
	}
}
