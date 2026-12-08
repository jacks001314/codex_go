package chatgptapi

import (
	"encoding/json"
	"testing"
)

func TestTaskResponseJSONShape(t *testing.T) {
	pr := NewExternalPullRequestResponse("pr-link", "turn-1", NewGitPullRequest(7, "https://example/pr/7", "open", false, true))
	task := NewTaskResponse("task-1", "Fix bug", false, []ExternalPullRequestResponse{*pr})
	data, err := json.Marshal(task)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if decoded["external_pull_requests"] == nil || decoded["id"] != "task-1" {
		t.Fatalf("unexpected json: %s", data)
	}
}

func TestRateLimitPayloadDefaultsGuest(t *testing.T) {
	payload := NewRateLimitStatusPayload("")
	if payload.PlanType != PlanGuest {
		t.Fatalf("plan = %s", payload.PlanType)
	}
	payload.RateLimit = NewRateLimitStatusDetails(true, false)
	if !payload.RateLimit.Allowed || payload.RateLimit.LimitReached {
		t.Fatalf("unexpected rate limit: %#v", payload.RateLimit)
	}
}

func TestRateLimitPayloadPreservesEnt26Plan(t *testing.T) {
	var payload RateLimitStatusPayload
	if err := json.Unmarshal([]byte(`{"plan_type":"ent26"}`), &payload); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if payload.PlanType != PlanEnt26 {
		t.Fatalf("plan = %q, want ent26", payload.PlanType)
	}
	if snapshots := RateLimitSnapshotsFromPayload(&payload); len(snapshots) != 1 || snapshots[0].PlanType != PlanEnt26 {
		t.Fatalf("snapshots = %#v", snapshots)
	}
}

func TestRateLimitPayloadPreservesEnterpriseAutomationPlan(t *testing.T) {
	var payload RateLimitStatusPayload
	if err := json.Unmarshal([]byte(`{"plan_type":"enterprise_cbp_automation"}`), &payload); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if payload.PlanType != PlanEnterpriseCbpAutomation {
		t.Fatalf("plan = %q, want enterprise_cbp_automation", payload.PlanType)
	}
	if snapshots := RateLimitSnapshotsFromPayload(&payload); len(snapshots) != 1 || snapshots[0].PlanType != PlanEnterpriseCbpAutomation {
		t.Fatalf("snapshots = %#v", snapshots)
	}
}

func TestRateLimitPayloadPreservesEduPlans(t *testing.T) {
	for planType, wire := range map[PlanType]string{
		PlanEduPlus: "edu_plus",
		PlanEduPro:  "edu_pro",
	} {
		var payload RateLimitStatusPayload
		if err := json.Unmarshal([]byte(`{"plan_type":"`+wire+`"}`), &payload); err != nil {
			t.Fatalf("Unmarshal(%s) error = %v", wire, err)
		}
		if payload.PlanType != planType {
			t.Fatalf("plan = %q, want %q", payload.PlanType, planType)
		}
		if snapshots := RateLimitSnapshotsFromPayload(&payload); len(snapshots) != 1 || snapshots[0].PlanType != planType {
			t.Fatalf("snapshots = %#v", snapshots)
		}
	}
}

func TestConstructorsInitializeRequiredFields(t *testing.T) {
	title := true
	item := NewTaskListItem("task", "Title", &title, true, false)
	if item.ID != "task" || item.HasGeneratedTitle == nil || !item.Archived {
		t.Fatalf("unexpected item: %#v", item)
	}
	credits := NewCreditStatusDetails(true, true)
	if !credits.HasCredits || !credits.Unlimited {
		t.Fatalf("unexpected credits: %#v", credits)
	}
}

func TestRateLimitSnapshotsFromPayload(t *testing.T) {
	balance := "9.99"
	payload := &RateLimitStatusPayload{
		PlanType: PlanPro,
		RateLimit: &RateLimitStatusDetails{
			PrimaryWindow: &RateLimitWindowSnapshot{
				UsedPercent:        42.5,
				LimitWindowSeconds: 3600,
				ResetsAt:           123,
			},
			SecondaryWindow: &RateLimitWindowSnapshot{
				UsedPercent:        84,
				LimitWindowSeconds: 86400,
				ResetsAt:           456,
			},
		},
		Credits: &CreditStatusDetails{HasCredits: true, Unlimited: false, Balance: &balance},
		SpendControl: &SpendControlStatusDetails{IndividualLimit: &SpendControlLimitDetails{
			Limit:            "25000",
			Used:             "8000",
			RemainingPercent: 68,
			ResetsAt:         789,
		}},
		RateLimitReachedType: &RateLimitReachedType{Type: WorkspaceMemberCreditsDepleted},
		AdditionalRateLimits: []AdditionalRateLimitDetails{{
			LimitName:      "Other",
			MeteredFeature: "codex_other",
			RateLimit: &RateLimitStatusDetails{PrimaryWindow: &RateLimitWindowSnapshot{
				UsedPercent:        70,
				LimitWindowSeconds: 900,
				ResetsAt:           987,
			}},
		}},
	}

	snapshots := RateLimitSnapshotsFromPayload(payload)
	if len(snapshots) != 2 {
		t.Fatalf("snapshots len = %d", len(snapshots))
	}
	if snapshots[0].LimitID == nil || *snapshots[0].LimitID != "codex" {
		t.Fatalf("primary snapshot = %#v", snapshots[0])
	}
	if snapshots[0].Primary == nil || snapshots[0].Primary.UsedPercent != 42.5 || snapshots[0].Primary.WindowDurationMins == nil || *snapshots[0].Primary.WindowDurationMins != 60 {
		t.Fatalf("primary window = %#v", snapshots[0].Primary)
	}
	if snapshots[0].Credits == nil || snapshots[0].Credits.Balance == nil || *snapshots[0].Credits.Balance != "9.99" {
		t.Fatalf("credits = %#v", snapshots[0].Credits)
	}
	if snapshots[0].IndividualLimit == nil || snapshots[0].IndividualLimit.RemainingPercent != 68 {
		t.Fatalf("individual limit = %#v", snapshots[0].IndividualLimit)
	}
	if snapshots[0].RateLimitReachedType == nil || *snapshots[0].RateLimitReachedType != WorkspaceMemberCreditsDepleted {
		t.Fatalf("reached type = %#v", snapshots[0].RateLimitReachedType)
	}
	if snapshots[1].LimitID == nil || *snapshots[1].LimitID != "codex_other" || snapshots[1].Primary == nil || snapshots[1].Primary.WindowDurationMins == nil || *snapshots[1].Primary.WindowDurationMins != 15 {
		t.Fatalf("additional snapshot = %#v", snapshots[1])
	}
}

// Mirrors Rust #42372: the usage endpoint carries normal_model_slug outside the
// OpenAPI model, and only the additional (alias) snapshots publish it. The
// primary "codex" snapshot stays nil.
func TestRateLimitSnapshotsCarryNormalModelSlugFromUsagePayload(t *testing.T) {
	raw := `{
		"plan_type": "pro",
		"rate_limit": {"allowed": true, "limit_reached": false},
		"additional_rate_limits": [
			{
				"limit_name": "Luna Reserve",
				"metered_feature": "codex_luna_reserve",
				"normal_model_slug": "gpt-6-sol",
				"rate_limit": {
					"allowed": true,
					"limit_reached": false,
					"primary_window": {"used_percent": 37.4, "limit_window_seconds": 900}
				}
			}
		]
	}`
	var payload RateLimitStatusPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("unmarshal usage payload: %v", err)
	}
	snapshots := RateLimitSnapshotsFromPayload(&payload)
	if len(snapshots) != 2 {
		t.Fatalf("snapshots len = %d, want 2", len(snapshots))
	}
	if snapshots[0].NormalModelSlug != nil {
		t.Fatalf("primary snapshot slug = %v, want nil", *snapshots[0].NormalModelSlug)
	}
	reserve := snapshots[1]
	if reserve.LimitID == nil || *reserve.LimitID != "codex_luna_reserve" || reserve.LimitName == nil || *reserve.LimitName != "Luna Reserve" {
		t.Fatalf("reserve snapshot = %#v", reserve)
	}
	if reserve.NormalModelSlug == nil || *reserve.NormalModelSlug != "gpt-6-sol" {
		t.Fatalf("reserve slug = %v, want gpt-6-sol", reserve.NormalModelSlug)
	}
}

// TestRateLimitPayloadPreservesIndustryConsumptionPlans covers Rust #66340:
// the backend plan enum carries hc_consumption, law and finserv, and the rate
// limit snapshot keeps the SKU intact.
func TestRateLimitPayloadPreservesIndustryConsumptionPlans(t *testing.T) {
	for _, tc := range []struct {
		wire string
		plan PlanType
	}{
		{"hc_consumption", PlanHcConsumption},
		{"law", PlanLaw},
		{"finserv", PlanFinServ},
	} {
		var payload RateLimitStatusPayload
		if err := json.Unmarshal([]byte(`{"plan_type":"`+tc.wire+`"}`), &payload); err != nil {
			t.Fatalf("%s: Unmarshal() error = %v", tc.wire, err)
		}
		if payload.PlanType != tc.plan {
			t.Fatalf("plan = %q, want %q", payload.PlanType, tc.wire)
		}
		snapshots := RateLimitSnapshotsFromPayload(&payload)
		if len(snapshots) != 1 || snapshots[0].PlanType != tc.plan {
			t.Fatalf("%s snapshots = %#v", tc.wire, snapshots)
		}
	}
}
