package status

import "testing"

// TestFormatCreditMicrosMatchesRust covers the Rust
// thread_usage_credit_formatting_rounds_to_one_decimal_place vectors (#44970).
func TestFormatCreditMicrosMatchesRust(t *testing.T) {
	cases := []struct {
		micros int64
		want   string
	}{
		{0, "0"},
		{400_000, "0.4"},
		{5_200_000, "5.2"},
		{5_240_000, "5.2"},
		{5_250_000, "5.3"},
		{46_000_000, "46"},
		{1_240_000_000, "1.2K"},
		{12_400_000_000, "12.4K"},
	}
	for _, tc := range cases {
		if got := FormatCreditMicros(tc.micros); got != tc.want {
			t.Errorf("FormatCreditMicros(%d) = %q, want %q", tc.micros, got, tc.want)
		}
	}
	if got := FormatCreditMicros(-1); got != "0" {
		t.Errorf("FormatCreditMicros(-1) = %q, want 0", got)
	}
}

// TestFormatEstimatedUSDMicrosMatchesRust covers the Rust
// format_estimated_usd_micros branches (#44970).
func TestFormatEstimatedUSDMicrosMatchesRust(t *testing.T) {
	cases := []struct {
		micros int64
		want   string
		ok     bool
	}{
		{-1, "", false},
		{0, "~$0.00", true},
		{5, "~$0.000005", true},
		{100, "~$0.0001", true},
		{9_999, "~$0.0100", true},
		{11_000, "~$0.01", true},
		{140_000, "~$0.14", true},
		{200_000, "~$0.20", true},
		{1_000_000, "~$1.00", true},
	}
	for _, tc := range cases {
		got, ok := FormatEstimatedUSDMicros(tc.micros)
		if got != tc.want || ok != tc.ok {
			t.Errorf("FormatEstimatedUSDMicros(%d) = (%q, %v), want (%q, %v)", tc.micros, got, ok, tc.want, tc.ok)
		}
	}
}

// TestThreadCostMicrosMatchesRust covers Rust #57251: ENT26 uses native dollar
// usage and a missing native amount stays unknown instead of falling back to
// the credit estimate.
func TestThreadCostMicrosMatchesRust(t *testing.T) {
	native := int64(750_000)
	estimated := int64(1_820_000)
	if got := ThreadCostMicros(&native, &estimated, PlanTypeEnt26); got == nil || *got != native {
		t.Fatalf("ent26 cost = %v, want native %d", got, native)
	}
	if got := ThreadCostMicros(nil, &estimated, PlanTypeEnt26); got != nil {
		t.Fatalf("ent26 missing native cost = %v, want nil", *got)
	}
	if got := ThreadCostMicros(&native, &estimated, "business"); got == nil || *got != estimated {
		t.Fatalf("business cost = %v, want estimated %d", got, estimated)
	}
}

// TestNativeUSDThreadUsagePlanSetsMatchRust covers Rust #66340: the industry
// consumption SKUs join ENT26 as native-dollar plans, while business and the
// Enterprise usage-based plans keep credit-weighted estimates.
func TestNativeUSDThreadUsagePlanSetsMatchRust(t *testing.T) {
	for _, planType := range []string{"ent26", "hc_consumption", "law", "finserv", " HC_CONSUMPTION "} {
		if !HasNativeUSDThreadUsage(planType) {
			t.Fatalf("plan %q must be billed in native dollars", planType)
		}
		if !SupportsThreadUsage(planType) {
			t.Fatalf("plan %q must support thread usage", planType)
		}
		native := int64(750_000)
		estimated := int64(1_820_000)
		if cost := ThreadCostMicros(&native, &estimated, planType); cost == nil || *cost != native {
			t.Fatalf("ThreadCostMicros(%q) = %v, want the native amount", planType, cost)
		}
		if cost := ThreadCostMicros(nil, &estimated, planType); cost != nil {
			t.Fatalf("ThreadCostMicros(%q) invented %d without native usage", planType, *cost)
		}
	}
	for _, planType := range []string{"business", "enterprise_cbp_usage_based", "enterprise_cbp_automation"} {
		if HasNativeUSDThreadUsage(planType) {
			t.Fatalf("plan %q is credit-weighted", planType)
		}
		if !SupportsThreadUsage(planType) {
			t.Fatalf("plan %q must support thread usage", planType)
		}
	}
	for _, planType := range []string{"", "free", "plus", "team", "enterprise", "unknown"} {
		if SupportsThreadUsage(planType) {
			t.Fatalf("plan %q must not support thread usage", planType)
		}
	}
}
