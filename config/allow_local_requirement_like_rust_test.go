package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Mirrors Rust #65609 ConfigRequirementsToml.allow_local and
// ConfigRequirements::local_allowed: an omitted requirement leaves local
// sessions available, an explicit false forbids them, and higher-precedence
// managed layers win.
func TestAllowLocalRequirementLikeRust(t *testing.T) {
	requirements, err := ParseRequirementsTOML([]byte("allow_local = false\n"))
	if err != nil {
		t.Fatalf("ParseRequirementsTOML() error = %v", err)
	}
	if requirements == nil || requirements.AllowLocal == nil || *requirements.AllowLocal {
		t.Fatalf("allow_local = false parsed as %#v", requirements)
	}
	if requirements.LocalAllowed() {
		t.Fatal("LocalAllowed() = true, want false")
	}

	omitted, err := ParseRequirementsTOML([]byte("allow_remote_control = true\n"))
	if err != nil {
		t.Fatalf("ParseRequirementsTOML() error = %v", err)
	}
	if omitted == nil || omitted.AllowLocal != nil {
		t.Fatalf("omitted allow_local parsed as %#v", omitted)
	}
	if !omitted.LocalAllowed() {
		t.Fatal("LocalAllowed() = false for an omitted requirement, want true")
	}
	var nilRequirements *ConfigRequirements
	if !nilRequirements.LocalAllowed() {
		t.Fatal("LocalAllowed() = false for nil requirements, want true")
	}

	enabled := true
	disabled := false
	merged := mergeConfigRequirements(&ConfigRequirements{AllowLocal: &enabled}, &ConfigRequirements{AllowLocal: &disabled})
	if merged.AllowLocal == nil || *merged.AllowLocal {
		t.Fatalf("merged allow_local = %#v, want the higher-precedence false", merged.AllowLocal)
	}
	kept := mergeConfigRequirements(&ConfigRequirements{AllowLocal: &disabled}, &ConfigRequirements{AllowRemoteControl: &enabled})
	if kept.AllowLocal == nil || *kept.AllowLocal {
		t.Fatalf("merged allow_local = %#v, want the base false preserved", kept.AllowLocal)
	}
	cloned := cloneRequirements(&ConfigRequirements{AllowLocal: &disabled})
	if cloned.AllowLocal == nil || *cloned.AllowLocal {
		t.Fatalf("cloneRequirements() allow_local = %#v", cloned.AllowLocal)
	}
	if configRequirementsEmpty(&ConfigRequirements{AllowLocal: &disabled}) {
		t.Fatal("configRequirementsEmpty() treated allow_local as empty")
	}
	if !configRequirementsEmpty(nil) {
		t.Fatal("configRequirementsEmpty(nil) = false, want true")
	}
}

// TestConfigRequirementsAllowLocalWireShapeLikeRust covers Rust #65353: the
// configRequirements/read projection reports the effective value, so an
// omitted requirement reads as true and an explicit false survives.
func TestConfigRequirementsAllowLocalWireShapeLikeRust(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		want     any
		absentOK bool
	}{
		{name: "omitted defaults to true", body: "allow_remote_control = true\n", want: true},
		{name: "explicit false", body: "allow_local = false\n", want: false},
		{name: "explicit true", body: "allow_local = true\n", want: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(testCase.body), 0o600); err != nil {
				t.Fatalf("WriteFile error = %v", err)
			}
			encoded, err := json.Marshal(NewConfigService(home).Requirements())
			if err != nil {
				t.Fatalf("Marshal error = %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatalf("Unmarshal error = %v", err)
			}
			requirements, ok := decoded["requirements"].(map[string]any)
			if !ok {
				t.Fatalf("requirements = %#v", decoded["requirements"])
			}
			if got := requirements["allowLocal"]; got != testCase.want {
				t.Fatalf("allowLocal = %#v, want %#v (%s)", got, testCase.want, encoded)
			}
		})
	}
}

// TestConfigRequirementsAllowLocalOlderServerDefaultsLikeRust covers Rust
// #65353 decoding: an older server that omits allowLocal leaves local sessions
// available.
func TestConfigRequirementsAllowLocalOlderServerDefaultsLikeRust(t *testing.T) {
	var older ConfigRequirementsReadResponse
	if err := json.Unmarshal([]byte(`{"supportsIndependentSpeedModes":true,"requirements":{"allowRemoteControl":false}}`), &older); err != nil {
		t.Fatalf("Unmarshal error = %v", err)
	}
	if !older.Requirements.LocalAllowed() {
		t.Fatal("an omitted allowLocal must leave local sessions available")
	}
	var explicit ConfigRequirementsReadResponse
	if err := json.Unmarshal([]byte(`{"requirements":{"allowLocal":false}}`), &explicit); err != nil {
		t.Fatalf("Unmarshal error = %v", err)
	}
	if explicit.Requirements.LocalAllowed() {
		t.Fatal("an explicit allowLocal=false must block local sessions")
	}
}
