package config

import (
	"reflect"
	"testing"

	"codex_go/apps"
	"codex_go/sandbox"
)

// TestCloudClientRequirementsAllowsLocalExecutionLikeRust covers Rust #66328's
// connection scenarios: sandbox, web search, computer-use and Windows settings
// are supported local execution policy, and workspace-scoped policy is dropped
// rather than rejected.
func TestCloudClientRequirementsAllowsLocalExecutionLikeRust(t *testing.T) {
	allow := true
	requirements := &ConfigRequirements{
		AllowedSandboxModes:                  []sandbox.SandboxMode{sandbox.SandboxReadOnly},
		AllowedWebSearchModes:                []WebSearchMode{WebSearchMode("live")},
		AllowedWindowsSandboxImplementations: []WindowsSandboxImplementation{"mxc"},
		AllowMXC:                             &allow,
		ComputerUse:                          &ComputerUseRequirements{},
		Hooks:                                &ManagedHooksRequirements{},
		Apps:                                 apps.AppsRequirements{"drive": {}},
		Rules:                                nil,
		AutoReview:                           &AutoReviewRequirements{},
		GuardianPolicyConfig:                 stringPtr("policy"),
		FeatureRequirements:                  map[string]bool{"hooks": true, "codex_hooks": true, "web-search": true},
		AllowedLoginMethods:                  []ForcedLoginMethod{},
		AllowedChatGPTWorkspaces:             []string{"workspace-a"},
		Network:                              &NetworkRequirements{},
		Permissions:                          map[string]any{"network": map[string]any{}},
	}
	scoped, err := CloudClientRequirements(requirements)
	if err != nil {
		t.Fatalf("CloudClientRequirements() error = %v, want nil", err)
	}
	if scoped.Hooks != nil || scoped.Apps != nil || scoped.AutoReview != nil || scoped.GuardianPolicyConfig != nil {
		t.Fatalf("workspace policy survived: %#v", scoped)
	}
	// The hook feature toggles are executor-side; every other feature stays for
	// the reload comparison.
	if want := map[string]bool{"web-search": true}; !reflect.DeepEqual(scoped.FeatureRequirements, want) {
		t.Fatalf("features = %#v, want %#v", scoped.FeatureRequirements, want)
	}
	if scoped.AllowedSandboxModes != nil || scoped.ComputerUse != nil || scoped.AllowMXC != nil {
		t.Fatalf("device policy survived: %#v", scoped)
	}
	if _, ok := requirements.Permissions["network"]; !ok {
		t.Fatal("CloudClientRequirements mutated its input")
	}
}

// TestCloudDeviceClientRequirementsRejectsUnsupportedLikeRust covers the
// requirements Cloud still cannot enforce, including an approval policy the
// selected workspace does not allow.
func TestCloudDeviceClientRequirementsRejectsUnsupportedLikeRust(t *testing.T) {
	allow := true
	if _, err := CloudDeviceClientRequirements(&ConfigRequirements{
		AllowedApprovalPolicies: []sandbox.AskForApproval{sandbox.ApprovalNever},
	}); err == nil || err.Error() != "Cloud cannot enforce managed execution requirements" {
		t.Fatalf("approval policy err = %v, want the Cloud rejection", err)
	}
	if _, err := CloudDeviceClientRequirements(&ConfigRequirements{AllowManagedHooksOnly: &allow}); err == nil {
		t.Fatal("allow_managed_hooks_only was accepted")
	}
	if _, err := CloudDeviceClientRequirements(&ConfigRequirements{
		AllowedWebSearchModes:    []WebSearchMode{WebSearchMode("live")},
		Network:                  &NetworkRequirements{},
		Permissions:              map[string]any{"network": map[string]any{}},
		AllowedChatGPTWorkspaces: []string{"workspace-a"},
	}); err != nil {
		t.Fatalf("supported local execution err = %v, want nil", err)
	}
	if _, err := CloudDeviceClientRequirements(nil); err != nil {
		t.Fatalf("nil requirements err = %v, want nil", err)
	}
}
