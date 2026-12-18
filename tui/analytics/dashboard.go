package analytics

import (
	"strconv"
	"strings"
	"time"

	"codex_go/auth"
	"codex_go/chatgptapi"
)

// AnalyticsGroupOptions lists the groupings offered for a section. Usage
// offers attributed consumer groupings only when attribution is complete;
// credits follow the plan's supported breakdowns
// (Rust AnalyticsView::group_options, #45764).
func AnalyticsGroupOptions(section AnalyticsSection, business, consumerAttribution bool, creditGroups []int) []int {
	switch {
	case section == AnalyticsSectionUsage && business:
		return []int{6, 2}
	case section == AnalyticsSectionUsage && consumerAttribution:
		return []int{1, 2, 0, 3}
	case section == AnalyticsSectionUsage:
		return []int{0, 2}
	case section == AnalyticsSectionCredits:
		if len(creditGroups) == 0 {
			return []int{0}
		}
		return creditGroups
	case section == AnalyticsSectionActivity:
		return []int{2, 0}
	case section == AnalyticsSectionSummary:
		return []int{0, 1, 2}
	case section == AnalyticsSectionPlan:
		return []int{1, 2, 0, 3}
	default:
		return nil
	}
}

// AnalyticsConsumerAttribution reports whether a non-business account has
// complete usage attribution (Rust AnalyticsView::consumer_attribution).
func AnalyticsConsumerAttribution(business bool, attributedUsage *bool) bool {
	if business {
		return false
	}
	return attributedUsage == nil || *attributedUsage
}

// AnalyticsSectionTabLabel is the compact report tab and overview card label
// (Rust analytics/chrome.rs AnalyticsView::tab_label, #46863).
func AnalyticsSectionTabLabel(section AnalyticsSection, business bool) string {
	switch section {
	case AnalyticsSectionSummary:
		return "Overview"
	case AnalyticsSectionUsage:
		if business {
			return "Tokens"
		}
		return "Usage"
	case AnalyticsSectionCredits:
		return "Credits"
	case AnalyticsSectionActivity:
		return "Messages"
	case AnalyticsSectionPlugins:
		return "Plugins"
	case AnalyticsSectionSkills:
		return "Skills"
	case AnalyticsSectionChats:
		return "Chats"
	case AnalyticsSectionPlan:
		return "Plan"
	default:
		return ""
	}
}

// AnalyticsDashboardOptions describes the overview grid. History renders one
// card's body at the given inner size.
type AnalyticsDashboardOptions struct {
	Width               int
	Height              int
	Visible             []AnalyticsSection
	Section             AnalyticsSection
	Ranges              [3]int
	Groups              [AnalyticsSectionCount]int
	Business            bool
	ConsumerAttribution bool
	TokenModel          *string
	// Chats supplies the Top chats overview rows; the card never uses the
	// history renderer (Rust #45765).
	Chats       *AnalyticsChats
	ChatMessage string
	ChatReady   bool
	// Tasks supplies the consumer Top chats card (Rust #45768).
	Tasks       *AnalyticsTaskChats
	TaskMessage string
	TaskReady   bool
	ChatMetric  int
	// Profile supplies the account Summary card (Rust #45769).
	Profile        *chatgptapi.AccountProfile
	ProfileMessage string
	ProfileReady   bool
	Plan           *auth.PlanType
	// PlanHistory and PlanState supply the separate allowance-history tab.
	// They are independent of the daily report History callback.
	PlanHistory    *Report
	PlanState      *PlanState
	PlanMessage    string
	PlanReady      bool
	TwentyFourHour bool
	// Theme supplies the activity accent for the Summary token calendar
	// (Rust #46897).
	Theme string
	// EndDate anchors the Summary token calendar; an unset value would place
	// every bucket in the future and render an empty grid.
	EndDate   time.Time
	ModelName func(string) string
	History   func(section AnalyticsSection, width, height int) []string
}

// AnalyticsDashboardLines renders the bordered overview cards and returns the
// row range of the focused card. Card heights depend on the viewport only.
func AnalyticsDashboardLines(opts AnalyticsDashboardOptions) ([]string, int, int) {
	if opts.Width <= 0 {
		return nil, 0, 0
	}
	count := 1
	if opts.Width >= 104 {
		count = 2
	}
	cardWidth := opts.Width
	if count == 2 {
		cardWidth = (opts.Width - 4) / 2
	}
	visible := opts.Visible
	rows := (len(visible) + count - 1) / count
	if rows < 1 {
		rows = 1
	}
	cardHeight := (opts.Height - 2) / rows
	if cardHeight < 16 {
		cardHeight = 16
	}
	if cardHeight > 24 {
		cardHeight = 24
	}
	innerWidth := cardWidth - 4
	if innerWidth < 1 {
		innerWidth = 1
	}
	innerHeight := cardHeight - 4
	if innerHeight < 1 {
		innerHeight = 1
	}
	var lines []string
	selectionStart, selectionEnd := 0, 0
	for row := 0; row*count < len(visible); row++ {
		end := (row + 1) * count
		if end > len(visible) {
			end = len(visible)
		}
		chunk := visible[row*count : end]
		cards := make([][]string, 0, len(chunk))
		for column, section := range chunk {
			card := analyticsDashboardCard(opts, section, row*count+column+1, cardWidth, innerWidth, innerHeight)
			cards = append(cards, card)
		}
		for _, section := range chunk {
			if section == opts.Section {
				selectionStart = len(lines)
				selectionEnd = len(lines) + cardHeight
			}
		}
		if len(cards) == 2 {
			lines = append(lines, analyticsJoinColumns(cards[0], cards[1], cardWidth)...)
		} else if len(cards) == 1 {
			lines = append(lines, cards[0]...)
		}
		if (row+1)*count < len(visible) {
			lines = append(lines, "")
		}
	}
	return lines, selectionStart, selectionEnd
}

func analyticsDashboardCard(
	opts AnalyticsDashboardOptions,
	section AnalyticsSection,
	position int,
	cardWidth int,
	innerWidth int,
	innerHeight int,
) []string {
	focused := section == opts.Section
	content := []string{""}
	if section != AnalyticsSectionChats && section != AnalyticsSectionSummary && section != AnalyticsSectionPlan {
		rangeDays := 7
		if opts.Ranges[section.RangeGroup(opts.Business)] != 0 {
			rangeDays = 30
		}
		header := strconv.Itoa(rangeDays) + "d"
		if section == AnalyticsSectionUsage && opts.Business {
			model := "All models"
			if opts.TokenModel != nil && *opts.TokenModel != "" {
				model = *opts.TokenModel
			}
			header += " · " + model
		}
		content[0] = header
	}
	if section == AnalyticsSectionUsage || section == AnalyticsSectionCredits || section == AnalyticsSectionActivity || section == AnalyticsSectionPlan {
		groupLabel := "By " + strings.ToLower(section.GroupLabel(opts.Groups[section], opts.ConsumerAttribution))
		if section == AnalyticsSectionPlan {
			content[0] = groupLabel
		} else {
			content = append(content, groupLabel)
		}
	}
	if section == AnalyticsSectionSummary {
		content = AnalyticsSummaryLines(AnalyticsSummaryOptions{
			Profile: opts.Profile,
			Message: opts.ProfileMessage,
			Ready:   opts.ProfileReady,
			Plan:    opts.Plan,
			Zoomed:  false,
			View:    opts.Groups[section],
			EndDate: opts.EndDate,
			Width:   innerWidth,
			Theme:   opts.Theme,
		})
	} else if section == AnalyticsSectionChats {
		if opts.Business {
			content = AnalyticsChatOverviewLines(opts.Chats, opts.ChatMessage, opts.ChatReady, innerWidth)
		} else {
			content = AnalyticsTaskPanelLines(AnalyticsTaskPanelOptions{
				Chats:   opts.Tasks,
				Message: opts.TaskMessage,
				Ready:   opts.TaskReady,
				Metric:  opts.ChatMetric,
				Width:   innerWidth,
			}).Lines
		}
	} else if section == AnalyticsSectionPlan {
		content = append(content, AnalyticsPlanPanelLines(AnalyticsPlanPanelOptions{
			Report:         opts.PlanHistory,
			State:          opts.PlanState,
			Message:        opts.PlanMessage,
			Ready:          opts.PlanReady,
			ModelName:      opts.ModelName,
			Width:          innerWidth,
			Zoomed:         false,
			TwentyFourHour: opts.TwentyFourHour,
			Group:          opts.Groups[section],
		}).Lines...)
	} else if opts.History != nil {
		historyHeight := innerHeight - 13
		if historyHeight < 1 {
			historyHeight = 1
		}
		content = append(content, opts.History(section, innerWidth, historyHeight)...)
	}
	content = analyticsWrapLines(content, innerWidth)
	if len(content) > innerHeight {
		content = content[:innerHeight]
		content[innerHeight-1] = "… z to maximize"
	}
	for len(content) < innerHeight {
		content = append(content, "")
	}
	label := " " + strconv.Itoa(position) + " " + AnalyticsSectionTabLabel(section, opts.Business) + " "
	title := "  "
	if focused {
		title = " ▸"
	}
	title += label
	title = analyticsTruncate(title, cardWidth-3)
	top := "╭─" + title
	remaining := cardWidth - analyticsDisplayWidth(title) - 3
	if remaining < 0 {
		remaining = 0
	}
	top += strings.Repeat("─", remaining) + "╮"
	lines := []string{top, analyticsColumns("│", "│", cardWidth)}
	for _, line := range content {
		line = analyticsTruncate(line, innerWidth)
		padding := cardWidth - analyticsDisplayWidth(line) - 3
		if padding < 0 {
			padding = 0
		}
		lines = append(lines, "│ "+line+strings.Repeat(" ", padding)+"│")
	}
	lines = append(lines, analyticsColumns("│", "│", cardWidth))
	lines = append(lines, "╰"+strings.Repeat("─", cardWidth-2)+"╯")
	return lines
}
