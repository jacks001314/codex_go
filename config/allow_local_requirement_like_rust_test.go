package config

import "testing"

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
