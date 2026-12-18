// Package analytics holds the TUI's account-usage report models. Plan history
// mirrors Rust's tui/src/analytics/plan.rs (#45766): period IDs are
// snapshot-scoped, unknown accounting stays unknown, and only the five-hour and
// weekly windows are accepted.
package analytics

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"codex_go/chatgptapi"
)

const (
	maxPlanHistoryPeriods = 1000
	fiveHourWindowMinutes = 300
	weeklyWindowMinutes   = 10080
)

// Plan window buckets, in report order.
const (
	PlanWindowFiveHour = 0
	PlanWindowWeekly   = 1
)

// Period is one parsed allowance window.
type Period struct {
	ID         string
	Start      time.Time
	End        time.Time
	Complete   bool
	Used       *float64
	Breakdowns []chatgptapi.PlanLimitBreakdown
}

// Report is a validated plan history snapshot.
type Report struct {
	AsOf             time.Time
	CoverageStart    *time.Time
	CoverageComplete bool
	Approximate      bool
	Periods          [2][]Period
}

// PlanState mirrors Rust analytics/plan.rs State. Each allowance window keeps
// an independent selection and optional expanded period. A later snapshot
// resets selections so a period-scoped ID never applies to another snapshot.
type PlanState struct {
	Report   AnalyticsLoad[Report]
	Window   int
	Cursor   [2]int
	Expanded [2]*string
	snapshot time.Time
}

// DefaultPlanState starts on the five-hour window with no selected details.
func DefaultPlanState() PlanState {
	return PlanState{Report: UnavailableAnalyticsLoad[Report]()}
}

// Poll advances the plan request and resets period navigation when the report
// snapshot changes (Rust plan::State::poll).
func (s *PlanState) Poll() {
	if s == nil {
		return
	}
	s.Report.Poll()
	var snapshot time.Time
	if report, ready := s.Report.Ready(); ready {
		snapshot = report.AsOf
	}
	if !snapshot.Equal(s.snapshot) {
		s.snapshot = snapshot
		s.Cursor = [2]int{}
		s.Expanded = [2]*string{}
	}
}

// SelectedPeriod returns the currently highlighted allowance period.
func (s *PlanState) SelectedPeriod() (*Period, bool) {
	if s == nil {
		return nil, false
	}
	report, ready := s.Report.Ready()
	if !ready || s.Window < 0 || s.Window >= len(report.Periods) {
		return nil, false
	}
	cursor := s.Cursor[s.Window]
	if cursor < 0 || cursor >= len(report.Periods[s.Window]) {
		return nil, false
	}
	return &report.Periods[s.Window][cursor], true
}

// ParsePlanHistory validates a server snapshot. A snapshot without
// data_as_of has no report, matching Rust.
func ParsePlanHistory(history *chatgptapi.PlanLimitHistory) (*Report, error) {
	if history == nil || history.DataAsOf == nil {
		return nil, nil
	}
	asOf, err := parsePlanTimestamp(*history.DataAsOf)
	if err != nil {
		return nil, err
	}
	var coverageStart *time.Time
	if history.CoverageStart != nil {
		start, err := parsePlanTimestamp(*history.CoverageStart)
		if err != nil {
			return nil, err
		}
		coverageStart = &start
	}
	if len(history.Periods) > maxPlanHistoryPeriods {
		return nil, errors.New("Plan history contains too many periods.")
	}
	report := &Report{
		AsOf:             asOf,
		CoverageStart:    coverageStart,
		CoverageComplete: history.CoverageComplete,
		Approximate:      history.ApproximateOrDefault(),
	}
	seen := make(map[string]bool, len(history.Periods))
	for _, period := range history.Periods {
		window, ok := planWindowIndex(period.WindowMinutes)
		if !ok {
			return nil, errors.New("Unsupported plan history window.")
		}
		start, err := parsePlanTimestamp(period.StartsAt)
		if err != nil {
			return nil, err
		}
		end, err := parsePlanTimestamp(period.EndsAt)
		if err != nil {
			return nil, err
		}
		if !start.Before(end) || seen[period.ID] || !finitePtr(period.UsedBasisPoints) ||
			!finiteBreakdowns(period.Breakdowns) {
			return nil, errors.New("Invalid plan history period.")
		}
		seen[period.ID] = true
		report.Periods[window] = append(report.Periods[window], Period{
			ID:         period.ID,
			Start:      start,
			End:        end,
			Complete:   period.AccountingComplete,
			Used:       period.UsedBasisPoints,
			Breakdowns: period.Breakdowns,
		})
	}
	for window := range report.Periods {
		sort.SliceStable(report.Periods[window], func(left, right int) bool {
			return report.Periods[window][left].Start.After(report.Periods[window][right].Start)
		})
	}
	return report, nil
}

func parsePlanTimestamp(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	if err != nil {
		return time.Time{}, errors.New("Invalid plan history timestamp.")
	}
	return parsed.UTC(), nil
}

func planWindowIndex(minutes uint32) (int, bool) {
	switch minutes {
	case fiveHourWindowMinutes:
		return PlanWindowFiveHour, true
	case weeklyWindowMinutes:
		return PlanWindowWeekly, true
	default:
		return 0, false
	}
}

func finitePtr(value *float64) bool {
	return value == nil || !math.IsNaN(*value) && !math.IsInf(*value, 0)
}

func finiteBreakdowns(groups []chatgptapi.PlanLimitBreakdown) bool {
	for _, group := range groups {
		for _, row := range group.Rows {
			if math.IsNaN(row.BasisPoints) || math.IsInf(row.BasisPoints, 0) {
				return false
			}
		}
	}
	return true
}

// WindowLabel names one bucket the way the panel header does.
func WindowLabel(window int) string {
	if window == PlanWindowWeekly {
		return "weekly"
	}
	return "5-hour"
}

// PercentLabel renders hundredths of a percent. Unknown usage stays unknown
// rather than becoming zero.
func PercentLabel(basisPoints *float64) string {
	if basisPoints == nil {
		return "unknown"
	}
	percent := *basisPoints / 100
	return strconv.FormatFloat(percent, 'f', 1, 64) + "%"
}

// DimensionLabel names one breakdown dimension.
func DimensionLabel(dimension chatgptapi.PlanLimitDimension) string {
	switch dimension {
	case chatgptapi.PlanLimitDimensionThreadSource:
		return "thread source"
	case chatgptapi.PlanLimitDimensionTurnTrigger:
		return "turn start"
	case chatgptapi.PlanLimitDimensionModel:
		return "model"
	case chatgptapi.PlanLimitDimensionSurface:
		return "surface"
	default:
		return "other"
	}
}

// RenderPlanHistory renders a report as transcript lines. Narrow widths
// truncate each line rather than dropping rows.
func RenderPlanHistory(report *Report, width int) []string {
	if report == nil {
		return []string{"Plan history unavailable for this account."}
	}
	if width <= 0 {
		width = 80
	}
	freshness := "snapshot as of " + report.AsOf.Format(time.RFC3339)
	if report.Approximate {
		freshness += " (approximate)"
	}
	coverage := "coverage complete"
	if !report.CoverageComplete {
		if report.CoverageStart != nil {
			coverage = "coverage from " + report.CoverageStart.Format(time.RFC3339)
		} else {
			coverage = "coverage incomplete"
		}
	}
	lines := []string{"Plan usage history", freshness + " \u00b7 " + coverage}
	for window := range report.Periods {
		periods := report.Periods[window]
		lines = append(lines, WindowLabel(window)+" periods")
		if len(periods) == 0 {
			lines = append(lines, "  no periods reported")
			continue
		}
		for _, period := range periods {
			lines = append(lines, renderPlanPeriod(period))
			lines = append(lines, renderPlanBreakdowns(period)...)
		}
	}
	for i, line := range lines {
		lines[i] = truncateLine(line, width)
	}
	return lines
}

func renderPlanPeriod(period Period) string {
	line := fmt.Sprintf("  %s \u2192 %s  %s",
		period.Start.Format("2006-01-02 15:04"),
		period.End.Format("2006-01-02 15:04"),
		PercentLabel(period.Used))
	if !period.Complete {
		line += " (incomplete accounting)"
	}
	return line
}

func renderPlanBreakdowns(period Period) []string {
	if len(period.Breakdowns) == 0 {
		return nil
	}
	var lines []string
	for _, group := range period.Breakdowns {
		rows := make([]string, 0, len(group.Rows))
		sorted := append([]chatgptapi.PlanLimitValue(nil), group.Rows...)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Key < sorted[j].Key })
		for _, row := range sorted {
			rows = append(rows, row.Key+" "+PercentLabel(&row.BasisPoints))
		}
		lines = append(lines, "    "+DimensionLabel(group.Dimension)+": "+strings.Join(rows, ", "))
	}
	return lines
}

func truncateLine(line string, width int) string {
	runes := []rune(line)
	if len(runes) <= width {
		return line
	}
	if width <= 3 {
		return string(runes[:width])
	}
	return string(runes[:width-3]) + "..."
}

// AnalyticsPlanPanelOptions configures the allowance-history panel shared by
// the maximized Plan tab and its overview card.
type AnalyticsPlanPanelOptions struct {
	Report         *Report
	State          *PlanState
	Message        string
	Ready          bool
	ModelName      func(string) string
	Width          int
	Zoomed         bool
	TwentyFourHour bool
	Group          int
}

// AnalyticsPlanPanel is the rendered allowance table and its selectable row.
type AnalyticsPlanPanel struct {
	Lines          []string
	SelectionStart int
	SelectionEnd   int
}

// AnalyticsPlanPanelLines renders the five-hour and weekly allowance history
// in the layout used by the Analytics Plan tab. In the overview each table
// shows its newest period; the maximized view shows every sorted period and
// expands only the selected row.
func AnalyticsPlanPanelLines(opts AnalyticsPlanPanelOptions) AnalyticsPlanPanel {
	width := opts.Width
	if width < 1 {
		width = 1
	}
	sideBySide := width >= 100
	tableWidth := width
	if sideBySide {
		tableWidth = (width - 4) / 2
		if tableWidth < 1 {
			tableWidth = 1
		}
	}
	state := opts.State
	if state == nil {
		state = &PlanState{Window: PlanWindowFiveHour}
	}
	window := state.Window
	if window < 0 || window > PlanWindowWeekly {
		window = PlanWindowFiveHour
	}
	dimension := chatgptapi.PlanLimitDimensionSurface
	if opts.Group == 1 {
		dimension = chatgptapi.PlanLimitDimensionThreadSource
	} else if opts.Group == 2 {
		dimension = chatgptapi.PlanLimitDimensionModel
	} else if opts.Group == 3 {
		dimension = chatgptapi.PlanLimitDimensionTurnTrigger
	}
	tables := make([][]string, 2)
	selections := [][2]int{{0, 2}, {0, 2}}
	for index, title := range []string{"5-hour limits", "Weekly limits"} {
		marker := " "
		if window == index {
			marker = "›"
		}
		lines := []string{marker + " " + title, ""}
		selectionStart, selectionEnd := 0, 2
		if opts.Ready && opts.Report != nil {
			periods := opts.Report.Periods[index]
			if len(periods) == 0 {
				if opts.Report.CoverageComplete {
					lines = append(lines, "No limit periods in this date range")
				} else {
					lines = append(lines, "Limit history isn't available yet")
				}
			}
			limit := len(periods)
			if !opts.Zoomed && limit > 1 {
				limit = 1
			}
			for periodIndex := 0; periodIndex < limit; periodIndex++ {
				period := periods[periodIndex]
				start := len(lines)
				selected := state.Cursor[index] == periodIndex
				labelMarker := " "
				if selected && window == index {
					labelMarker = "›"
				}
				label := fmt.Sprintf("%s %s – %s", labelMarker,
					formatPlanClock(period.Start, opts.TwentyFourHour),
					formatPlanClock(period.End, opts.TwentyFourHour))
				if !period.Start.After(opts.Report.AsOf) && period.End.After(opts.Report.AsOf) {
					label += " *"
				}
				amount := "Not available"
				if period.Used != nil {
					amount = analyticsAmount(*period.Used/100) + "%"
				}
				lines = append(lines, analyticsColumns(label, amount, tableWidth))
				expanded := state.Expanded[index] != nil && *state.Expanded[index] == period.ID
				if opts.Zoomed && expanded {
					if !period.Complete {
						lines = append(lines, "  Some usage is unavailable; this period may be incomplete")
					}
					hasBreakdown := false
					for _, breakdown := range period.Breakdowns {
						if breakdown.Dimension != dimension {
							continue
						}
						hasBreakdown = true
						for _, breakdownRow := range breakdown.Rows {
							key := breakdownRow.Key
							if dimension == chatgptapi.PlanLimitDimensionTurnTrigger {
								key = "start-" + key
							}
							rowLabel := key
							if dimension == chatgptapi.PlanLimitDimensionModel {
								if opts.ModelName != nil {
									rowLabel = opts.ModelName(key)
								}
							} else {
								rowLabel = AccountAnalyticsLabel(key)
							}
							lines = append(lines, analyticsColumns("  "+rowLabel,
								analyticsAmount(breakdownRow.BasisPoints/100)+"%", tableWidth))
						}
					}
					if !hasBreakdown {
						lines = append(lines, "  Breakdown isn't available for this period")
					}
				}
				if selected {
					selectionStart, selectionEnd = start, len(lines)
				}
			}
		} else if !opts.Ready {
			message := opts.Message
			if message == "" || message == analyticsUnavailableMessage {
				message = "Limit history isn't available yet"
			}
			lines = append(lines, message)
		}
		wrapped := make([]string, 0, len(lines))
		wrappedSelection := [2]int{}
		for lineIndex, line := range lines {
			if lineIndex == selectionStart {
				wrappedSelection[0] = len(wrapped)
			}
			for _, part := range analyticsWrap(line, tableWidth) {
				wrapped = append(wrapped, analyticsTruncateToWidth(part, tableWidth))
			}
			if lineIndex+1 == selectionEnd {
				wrappedSelection[1] = len(wrapped)
			}
		}
		tables[index] = wrapped
		selections[index] = wrappedSelection
	}
	selection := selections[window]
	var lines []string
	if sideBySide {
		lines = analyticsJoinColumns(tables[0], tables[1], tableWidth)
	} else {
		if window == 1 {
			offset := len(tables[0]) + 1
			selection[0] += offset
			selection[1] += offset
		}
		lines = append(lines, tables[0]...)
		lines = append(lines, "")
		lines = append(lines, tables[1]...)
	}
	if opts.Group == 3 {
		lines = append(lines, "By turn start includes Tasks only; percentages use the full period limit")
	}
	if opts.Ready && opts.Report != nil {
		if !opts.Report.CoverageComplete {
			lines = append(lines, "Some periods aren't available yet")
		}
		lines = append(lines, "Usage as of "+formatPlanUTCLabel(opts.Report.AsOf, opts.TwentyFourHour)+" UTC · * current at last update")
		if opts.Report.CoverageStart != nil {
			lines = append(lines, "Available since "+formatPlanUTCLabel(*opts.Report.CoverageStart, opts.TwentyFourHour)+" UTC")
		}
		if opts.Report.Approximate {
			lines = append(lines, "Amounts and period boundaries are approximate; recent activity may be delayed")
		}
	}
	if selection[0] < 0 {
		selection[0] = 0
	}
	if selection[1] > len(lines) {
		selection[1] = len(lines)
	}
	wrapped := make([]string, 0, len(lines))
	wrappedStart, wrappedEnd := 0, 0
	for index, line := range lines {
		if index == selection[0] {
			wrappedStart = len(wrapped)
		}
		wrapped = append(wrapped, analyticsWrap(line, width)...)
		if index+1 == selection[1] {
			wrappedEnd = len(wrapped)
		}
	}
	return AnalyticsPlanPanel{Lines: wrapped, SelectionStart: wrappedStart, SelectionEnd: wrappedEnd}
}

func formatPlanClock(value time.Time, twentyFourHour bool) string {
	if twentyFourHour {
		return value.Format("Jan 2 15:04")
	}
	return value.Format("Jan 2 3:04 PM")
}

func formatPlanUTCLabel(value time.Time, twentyFourHour bool) string {
	if twentyFourHour {
		return value.Format("Jan 2 15:04")
	}
	return value.Format("Jan 2 3:04 PM")
}
