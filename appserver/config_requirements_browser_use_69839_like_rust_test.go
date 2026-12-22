package appserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"codex_go/config"
)

func readConfigRequirementsWire(t *testing.T, requirementsTOML string) map[string]any {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(requirementsTOML), 0o600); err != nil {
		t.Fatalf("write requirements.toml: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("[browser_use]\nallow_webmcp = true"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
	response := router.Handle(requestWithParams(t, IntID(1), MethodConfigRequirementsRead, map[string]any{}))
	if response.Error != nil {
		t.Fatalf("configRequirements/read error: %+v", response.Error)
	}
	encoded, err := json.Marshal(response.Result)
	if err != nil {
		t.Fatalf("marshal configRequirements/read result: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatalf("unmarshal configRequirements/read result: %v", err)
	}
	return wire
}

// TestConfigRequirementsReadPreservesBrowserUsePolicyLikeRust mirrors Rust
// #69839 (codex-rs/app-server/tests/suite/v2/config_requirements_browser_use_tests.rs):
// managed requirements expose browserUse as a nullable wire object, keep
// explicit true and false for allowWebmcp and bypassNetworkSandboxPolicy, treat
// an empty [browser_use] table as no requirements, and a config.toml browser_use
// table never populates the requirements response.
func TestConfigRequirementsReadPreservesBrowserUsePolicyLikeRust(t *testing.T) {
	browserUseCase := func(allowHistoryAccess, allowWebmcp, bypassNetworkSandboxPolicy any) map[string]any {
		return map[string]any{
			"extension":                     nil,
			"allowWebmcp":                   allowWebmcp,
			"bypassNetworkSandboxPolicy":    bypassNetworkSandboxPolicy,
			"allowHistoryAccess":            allowHistoryAccess,
			"disableAutoReview":             nil,
			"allowGlobalPersistentApproval": nil,
			"defaultOriginPolicy":           nil,
			"origins":                       nil,
		}
	}
	cases := []struct {
		contents string
		want     map[string]any
	}{
		{"", nil},
		{"[browser_use]", nil},
		{"[browser_use]\nallow_history_access = true", browserUseCase(true, nil, nil)},
		{"[browser_use]\nallow_webmcp = true", browserUseCase(nil, true, nil)},
		{"[browser_use]\nallow_webmcp = false", browserUseCase(nil, false, nil)},
		{"[browser_use]\nbypass_network_sandbox_policy = true", browserUseCase(nil, nil, true)},
		{"[browser_use]\nbypass_network_sandbox_policy = false", browserUseCase(nil, nil, false)},
	}
	for _, testCase := range cases {
		wire := readConfigRequirementsWire(t, testCase.contents)
		if testCase.want == nil {
			want := map[string]any{"requirements": nil, "supportsIndependentSpeedModes": true}
			if !reflect.DeepEqual(wire, want) {
				t.Fatalf("wire = %#v, want %#v for %q", wire, want, testCase.contents)
			}
			continue
		}
		if wire["supportsIndependentSpeedModes"] != true {
			t.Fatalf("supportsIndependentSpeedModes = %#v, want true for %q", wire["supportsIndependentSpeedModes"], testCase.contents)
		}
		requirements, ok := wire["requirements"].(map[string]any)
		if !ok {
			t.Fatalf("requirements = %#v, want an object for %q", wire["requirements"], testCase.contents)
		}
		if got := requirements["browserUse"]; !reflect.DeepEqual(got, testCase.want) {
			t.Fatalf("browserUse = %#v, want %#v for %q", got, testCase.want, testCase.contents)
		}
	}
}
