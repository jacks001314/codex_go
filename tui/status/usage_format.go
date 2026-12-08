package status

import (
	"math/big"
	"strconv"
	"strings"
)

// Rust parity: codex-rs/tui/src/status/thread_usage.rs (#44970).

// FormatCreditMicros renders a credit amount in micros with a compact suffix
// and at most one decimal place, rounding half up (Rust format_credit_micros).
func FormatCreditMicros(micros int64) string {
	if micros < 0 {
		micros = 0
	}
	value := big.NewInt(micros)
	unit := big.NewInt(1_000_000)
	suffix := ""
	for _, candidate := range []struct {
		unit   int64
		suffix string
	}{
		{1_000_000_000_000_000_000, "T"},
		{1_000_000_000_000_000, "B"},
		{1_000_000_000_000, "M"},
		{1_000_000_000, "K"},
	} {
		candidateUnit := big.NewInt(candidate.unit)
		if value.Cmp(candidateUnit) >= 0 {
			unit = candidateUnit
			suffix = candidate.suffix
			break
		}
	}
	// tenths = (micros * 10 + unit / 2) / unit
	tenths := new(big.Int).Mul(value, big.NewInt(10))
	tenths.Add(tenths, new(big.Int).Div(unit, big.NewInt(2)))
	tenths.Div(tenths, unit)
	whole := new(big.Int).Div(tenths, big.NewInt(10))
	fraction := new(big.Int).Mod(tenths, big.NewInt(10))
	if fraction.Sign() == 0 {
		return whole.String() + suffix
	}
	return whole.String() + "." + fraction.String() + suffix
}

// FormatEstimatedUSDMicros renders an estimated cost in micros, or false when
// the amount is negative (Rust format_estimated_usd_micros -> Option).
func FormatEstimatedUSDMicros(micros int64) (string, bool) {
	if micros < 0 {
		return "", false
	}
	if micros > 0 && micros < 100 {
		return "~$0." + zeroPad(strconv.FormatInt(micros, 10), 6), true
	}
	if micros > 0 && micros < 10_000 {
		tenThousandths := (micros + 50) / 100
		return "~$0." + zeroPad(strconv.FormatInt(tenThousandths, 10), 4), true
	}
	cents := (micros + 5_000) / 10_000
	return "~$" + strconv.FormatInt(cents/100, 10) + "." + zeroPad(strconv.FormatInt(cents%100, 10), 2), true
}

// Plan types the TUI classifies for billing surfaces. Rust keeps the same
// classification on PlanType (#66340).
const (
	PlanTypeEnt26                   = "ent26"
	PlanTypeHcConsumption           = "hc_consumption"
	PlanTypeLaw                     = "law"
	PlanTypeFinServ                 = "finserv"
	PlanTypeBusiness                = "business"
	PlanTypeEnterpriseCBPUsageBased = "enterprise_cbp_usage_based"
	PlanTypeEnterpriseCBPAutomation = "enterprise_cbp_automation"
)

// HasNativeUSDThreadUsage reports whether the plan is billed directly in
// dollars, so the server-reported amount describes its usage
// (Rust PlanType::has_native_usd_thread_usage, #66340).
func HasNativeUSDThreadUsage(planType string) bool {
	switch strings.ToLower(strings.TrimSpace(planType)) {
	case PlanTypeEnt26, PlanTypeHcConsumption, PlanTypeLaw, PlanTypeFinServ:
		return true
	default:
		return false
	}
}

// SupportsThreadUsage reports whether billing estimates describe the plan
// (Rust PlanType::supports_thread_usage, #66340).
func SupportsThreadUsage(planType string) bool {
	switch strings.ToLower(strings.TrimSpace(planType)) {
	case PlanTypeBusiness, PlanTypeEnterpriseCBPUsageBased, PlanTypeEnterpriseCBPAutomation:
		return true
	default:
		return HasNativeUSDThreadUsage(planType)
	}
}

// ThreadCostMicros selects the dollar amount that describes a thread's usage.
// Plans billed in native dollars report that amount, and missing native usage
// means unknown rather than a zero credit estimate
// (Rust status::thread_cost_micros, #57251/#66340).
func ThreadCostMicros(nativeUSD, estimatedUSD *int64, planType string) *int64 {
	if HasNativeUSDThreadUsage(planType) {
		return nativeUSD
	}
	return estimatedUSD
}

func zeroPad(value string, width int) string {
	if len(value) >= width {
		return value
	}
	return strings.Repeat("0", width-len(value)) + value
}
