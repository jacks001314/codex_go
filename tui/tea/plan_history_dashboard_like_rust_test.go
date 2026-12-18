package tea

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codex_go/chatgptapi"
	"codex_go/tui/analytics"
	"codex_go/tui/keymsg"
)

func servingPlanHistoryAnalyticsBackend(t *testing.T, plan string, planStatus int, planBody string) *analyticsTestBackend {
	t.Helper()
	backend := &analyticsTestBackend{}
	backend.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case request.URL.Path == analyticsAccountsCheckPath:
			_, _ = fmt.Fprintf(w, `{"accounts":[{"id":"account-a","plan_type":%q}],"account_ordering":["account-a"]}`, plan)
		case strings.HasSuffix(request.URL.Path, "/usage/plan_limit_history"):
			if planStatus != http.StatusOK {
				http.Error(w, "plan failure", planStatus)
				return
			}
			_, _ = w.Write([]byte(planBody))
		default:
			_, _ = w.Write([]byte(`{"data": []}`))
		}
	}))
	t.Cleanup(backend.server.Close)
	return backend
}

const analyticsPlanHistoryBody = `{
  "data_as_of":"2026-09-15T18:44:59Z",
  "coverage_start":"2026-09-10T00:00:00Z",
  "coverage_complete":true,
  "approximate":true,
  "periods":[
    {"id":"older","window_minutes":300,"plan_type":"plus",
     "starts_at":"2026-09-15T07:00:00Z","ends_at":"2026-09-15T12:00:00Z",
     "accounting_complete":true,"used_basis_points":1000,
     "breakdowns":[{"dimension":"model","rows":[{"key":"alpha","basis_points":1000}]}]},
    {"id":"newer","window_minutes":300,"plan_type":"plus",
     "starts_at":"2026-09-15T12:00:00Z","ends_at":"2026-09-15T17:00:00Z",
     "accounting_complete":true,"used_basis_points":4250,
     "breakdowns":[{"dimension":"model","rows":[{"key":"alpha","basis_points":4250}]}]},
    {"id":"weekly","window_minutes":10080,"plan_type":"plus",
     "starts_at":"2026-09-10T00:00:00Z","ends_at":"2026-09-17T00:00:00Z",
     "accounting_complete":true,"used_basis_points":null,"breakdowns":null}
  ]
}`

func TestAnalyticsConsumerPlanTabLoadsWithoutFeatureGateLikeRust(t *testing.T) {
	backend := servingPlanHistoryAnalyticsBackend(t, "plus", http.StatusOK, analyticsPlanHistoryBody)
	model := newAnalyticsTestModel(t, "plus", backend)
	openAnalyticsFromUsageMenu(t, model)
	waitForAnalyticsLoads(t, model)

	dashboard := model.analyticsDashboard
	if !analyticsSectionInVisiblePlan(dashboard.visibleSections()) {
		t.Fatalf("consumer sections = %v, want Plan", dashboard.visibleSections())
	}
	if _, ok := dashboard.plan.Report.Ready(); !ok {
		t.Fatalf("plan state = %v, want ready", dashboard.plan.Report.State())
	}
	if dashboard.sections[analytics.AnalyticsSectionPlan].History.State() == analytics.AnalyticsLoadStateLoading {
		t.Fatal("Plan started an ordinary daily report load")
	}
	view := stripAnalyticsTestANSI(model.viewString())
	for _, want := range []string{"1 Overview", "2 Usage", "3 Plan", "tab/1–7"} {
		if !strings.Contains(view, want) {
			t.Fatalf("dashboard missing %q after opening:\n%s", want, view)
		}
	}
}

func analyticsSectionInVisiblePlan(sections []analytics.AnalyticsSection) bool {
	for _, section := range sections {
		if section == analytics.AnalyticsSectionPlan {
			return true
		}
	}
	return false
}

func TestAnalyticsPlanUnavailableDoesNotBlockReportsLikeRust(t *testing.T) {
	backend := servingPlanHistoryAnalyticsBackend(t, "plus", http.StatusNotFound, "")
	model := newAnalyticsTestModel(t, "plus", backend)
	openAnalyticsFromUsageMenu(t, model)
	waitForAnalyticsLoads(t, model)

	dashboard := model.analyticsDashboard
	if state := dashboard.plan.Report.State(); state != analytics.AnalyticsLoadStateUnavailable {
		t.Fatalf("plan state = %v, want unavailable", state)
	}
	if state := dashboard.sections[analytics.AnalyticsSectionUsage].History.State(); state != analytics.AnalyticsLoadStateReady {
		t.Fatalf("usage state = %v, want ready", state)
	}
	model.Update(runes("3"))
	plain := stripAnalyticsTestANSI(model.viewString())
	if !strings.Contains(plain, "3 Plan") || !strings.Contains(plain, "Limit history isn't available yet") {
		t.Fatalf("unavailable Plan panel:\n%s", plain)
	}
}

func TestAnalyticsPlanIsConsumerOnlyLikeRust(t *testing.T) {
	for _, plan := range []string{"business", "enterprise"} {
		backend := servingPlanHistoryAnalyticsBackend(t, plan, http.StatusOK, analyticsPlanHistoryBody)
		model := newAnalyticsTestModel(t, plan, backend)
		openAnalyticsFromUsageMenu(t, model)
		waitForAnalyticsLoads(t, model)
		dashboard := model.analyticsDashboard
		if analyticsSectionInVisiblePlan(dashboard.visibleSections()) {
			t.Fatalf("%s sections = %v, should omit Plan", plan, dashboard.visibleSections())
		}
		if dashboard.plan.Report.State() != analytics.AnalyticsLoadStateUnavailable {
			t.Fatalf("%s plan state = %v, want unavailable", plan, dashboard.plan.Report.State())
		}
	}
}

func TestAnalyticsPlanNavigationIsIndependentPerWindowLikeRust(t *testing.T) {
	backend := servingPlanHistoryAnalyticsBackend(t, "plus", http.StatusOK, analyticsPlanHistoryBody)
	model := newAnalyticsTestModel(t, "plus", backend)
	openAnalyticsFromUsageMenu(t, model)
	waitForAnalyticsLoads(t, model)
	dashboard := model.analyticsDashboard
	dashboard.selectSection(analytics.AnalyticsSectionPlan)
	dashboard.sections[analytics.AnalyticsSectionPlan].Group = 2 // model grouping

	model.Update(key(keymsg.KeyRight))
	if dashboard.plan.Window != analytics.PlanWindowWeekly {
		t.Fatalf("window after right = %d, want weekly", dashboard.plan.Window)
	}
	model.Update(runes(" "))
	if dashboard.plan.Expanded[analytics.PlanWindowWeekly] == nil {
		t.Fatalf("weekly period did not expand: %#v", dashboard.plan.Expanded)
	}
	model.Update(key(keymsg.KeyEsc))
	if !dashboard.active || dashboard.plan.Expanded[analytics.PlanWindowWeekly] != nil {
		t.Fatalf("first Esc did not only collapse weekly details: active=%v expanded=%#v", dashboard.active, dashboard.plan.Expanded)
	}
	model.Update(key(keymsg.KeyLeft))
	model.Update(key(keymsg.KeyDown))
	model.Update(key(keymsg.KeyDown))
	if dashboard.plan.Cursor[analytics.PlanWindowFiveHour] != 1 {
		t.Fatalf("cursor did not clamp at last period: %v", dashboard.plan.Cursor)
	}
	model.Update(runes(" "))
	if dashboard.plan.Cursor != [2]int{1, 0} ||
		dashboard.plan.Expanded[analytics.PlanWindowFiveHour] == nil ||
		dashboard.plan.Expanded[analytics.PlanWindowWeekly] != nil {
		t.Fatalf("independent five-hour navigation = cursor %v expanded %#v", dashboard.plan.Cursor, dashboard.plan.Expanded)
	}
	plain := stripAnalyticsTestANSI(model.viewString())
	if !strings.Contains(plain, "Alpha") || !strings.Contains(plain, "10%") {
		t.Fatalf("selected period did not render sorted newest-first model breakdown:\n%s", plain)
	}
}

func TestAnalyticsPlanSnapshotChangeResetsSelectionLikeRust(t *testing.T) {
	state := analytics.DefaultPlanState()
	loadReport := func(report *analytics.Report) {
		state.Report = *analytics.StartAnalyticsLoad(context.Background(), func(context.Context) (*analytics.Report, error) {
			return report, nil
		}, nil)
		deadline := time.Now().Add(time.Second)
		for state.Report.State() == analytics.AnalyticsLoadStateLoading && time.Now().Before(deadline) {
			state.Report.Poll()
			time.Sleep(time.Millisecond)
		}
	}
	first := analyticsPlanHistoryBody
	loadReport(planHistoryReportForDashboardTest(t, first))
	state.Window = analytics.PlanWindowWeekly
	state.Cursor = [2]int{1, 1}
	expanded := "newer"
	state.Expanded[0] = &expanded
	state.Poll()
	if state.Cursor != [2]int{} || state.Expanded[0] != nil {
		t.Fatalf("initial poll did not reset selections: %#v", state)
	}
	state.Cursor = [2]int{1, 1}
	state.Expanded[0] = &expanded
	state.Poll()
	if state.Cursor != [2]int{1, 1} || state.Expanded[0] == nil {
		t.Fatalf("same snapshot reset selections: %#v", state)
	}
	nextBody := strings.Replace(first, `"2026-09-15T18:44:59Z"`, `"2026-09-15T18:45:59Z"`, 1)
	loadReport(planHistoryReportForDashboardTest(t, nextBody))
	state.Poll()
	if state.Cursor != [2]int{} || state.Expanded[0] != nil {
		t.Fatalf("new snapshot kept selections: %#v", state)
	}
}

func planHistoryReportForDashboardTest(t *testing.T, body string) *analytics.Report {
	t.Helper()
	var history chatgptapi.PlanLimitHistory
	if err := json.Unmarshal([]byte(body), &history); err != nil {
		t.Fatalf("decode plan history fixture: %v", err)
	}
	report, err := analytics.ParsePlanHistory(&history)
	if err != nil || report == nil {
		t.Fatalf("ParsePlanHistory() = (%#v, %v)", report, err)
	}
	return report
}
