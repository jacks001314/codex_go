package state

import (
	"strings"
	"testing"
)

// TestGuardianTemplatePolicySlotsLikeRust mirrors Rust #70352: a managed
// reviewer template must carry the tenant slot and, when extra policy is
// configured, the extra-policy slot. The bundled trusted template carries both.
func TestGuardianTemplatePolicySlotsLikeRust(t *testing.T) {
	cases := []struct {
		name     string
		template string
		hasExtra bool
		want     bool
	}{
		{name: "tenant only without extra", template: "Rules: {{ tenant_policy_config }}", want: true},
		{name: "tenant only with extra rejected", template: "Rules: {{ tenant_policy_config }}", hasExtra: true, want: false},
		{name: "extra without tenant rejected", template: "Extra: {{ extra_policy }}", want: false},
		{name: "both slots", template: "Rules: {{ tenant_policy_config }}\nMore: {{ extra_policy }}", hasExtra: true, want: true},
		{name: "empty rejected", template: "", want: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := GuardianTemplateHasPolicySlots(testCase.template, testCase.hasExtra); got != testCase.want {
				t.Fatalf("GuardianTemplateHasPolicySlots(%q, %v) = %v, want %v", testCase.template, testCase.hasExtra, got, testCase.want)
			}
		})
	}
	bundled := GuardianPolicyTemplate()
	if !GuardianTemplateHasPolicySlots(bundled, false) || !GuardianTemplateHasPolicySlots(bundled, true) {
		t.Fatal("bundled trusted template must carry every managed policy slot")
	}
	if !strings.Contains(bundled, guardianPolicyPlaceholder) || !strings.Contains(bundled, guardianExtraPolicyPlaceholder) {
		t.Fatal("bundled template lost a managed policy placeholder")
	}
}
