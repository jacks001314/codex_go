package tea

import (
	"fmt"
	"sort"
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"codex_go/appserver"
	"codex_go/features"
	"codex_go/filesearch"
	"codex_go/plugin"
	codextui "codex_go/tui"
	mentionsv2 "codex_go/tui/bottom_pane/mentions_v2"
	chatwidget "codex_go/tui/chatwidget"
	"codex_go/tui/keymsg"
	"codex_go/utils"
)

const skillPopupMaxRows = 8

type skillPopupItem struct {
	Name        string
	DisplayName string
	Description string
	Path        string
	CategoryTag string
}

type skillPopupState struct {
	Active    bool
	Query     string
	Items     []skillPopupItem
	Selected  int
	ScrollTop int
	Loading   bool
	Err       string
}

func (m *Model) refreshSkillPopup() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if m.threadUnavailable {
		m.skillPopup = skillPopupState{}
		m.mentionPopup = nil
		m.skillPopupRefreshKey = ""
		return nil
	}
	// Rust #63054: `$` and `@` tokens in a `!` shell command are literal
	// shell syntax (for example PowerShell's `$env:HTTP_PROXY`), so neither
	// completion popup opens while shell mode owns the draft.
	if m.isBangShellCommand() {
		m.skillPopup = skillPopupState{}
		m.mentionPopup = nil
		m.skillPopupRefreshKey = ""
		return nil
	}
	query, ok := skillPopupQuery(m.composer.Value())
	if !ok && features.Enabled(m.featureSettings, "mentions_v2") {
		m.skillPopup = skillPopupState{}
		m.skillPopupRefreshKey = ""
		return m.refreshMentionPopup()
	}
	if !ok {
		m.skillPopup = skillPopupState{}
		m.mentionPopup = nil
		m.skillPopupRefreshKey = ""
		return nil
	}
	m.mentionPopup = nil
	cwd := strings.TrimSpace(m.sessionCWD)
	scope := m.skillsCatalogScope()
	cacheKey := skillsCatalogCacheKey(scope, cwd)
	// A cached catalog for this connection appears immediately. Lookups for a
	// previous backend or account are never shown (Rust #68763).
	if !m.skillsInventoryMatchesCurrentConnection(cwd) {
		if cached, ok := m.cachedSkillsCatalog(scope, cwd); ok {
			m.installSkillsCatalog(scope, cwd, *cached)
		}
	}
	inventoryReady := m.skillsInventoryMatchesCurrentConnection(cwd)
	inventoryError := m.skillsInventoryErr != "" && m.skillsInventoryCWD == cwd
	if !inventoryReady && !inventoryError {
		m.skillPopup = skillPopupState{
			Active:   true,
			Query:    query,
			Selected: -1,
			Loading:  m.skillsInventoryLoading || m.onReadSkills != nil,
		}
		if m.onReadSkills == nil || m.skillsInventoryLoading {
			return nil
		}
		m.skillsInventoryLoading = true
		m.skillPopupRefreshKey = cacheKey
		reader := m.onReadSkills
		generation := m.skillsInventoryGeneration
		return func() bubbletea.Msg {
			response, err := reader(cwd, false)
			return SkillsInventoryResultMsg{CWD: cwd, Scope: scope, Generation: generation, Response: response, Err: err}
		}
	}
	pluginRoots := skillPluginCacheRoots(m.codexHome)
	frequencies := skillFrequenciesByVersionIndependentKey(m.mentionUsage.frequencies(), pluginRoots)
	items := filterSkillPopupItems(skillPopupItemsFromResponse(*m.skillsInventory, cwd), query, frequencies, pluginRoots)
	selected := 0
	if len(items) == 0 {
		selected = -1
	} else if previous := m.selectedSkillPopupKey(); previous != "" {
		for i, item := range items {
			if skillPopupItemKey(item) == previous {
				selected = i
				break
			}
		}
	}
	m.skillPopup = skillPopupState{
		Active:    true,
		Query:     query,
		Items:     items,
		Selected:  selected,
		ScrollTop: skillPopupScrollTop(m.skillPopup, query),
		Err:       m.skillsInventoryErr,
	}
	if m.onReadSkills == nil || m.skillPopupRefreshKey == cacheKey {
		return nil
	}
	// Opening the picker shows the cached suggestions and refreshes once in the
	// background (Rust #68763).
	m.skillPopupRefreshKey = cacheKey
	m.skillsInventoryLoading = true
	reader := m.onReadSkills
	generation := m.skillsInventoryGeneration
	return func() bubbletea.Msg {
		response, err := reader(cwd, true)
		return SkillsInventoryResultMsg{CWD: cwd, Scope: scope, Generation: generation, Response: response, Err: err}
	}
}

// skillPopupScrollTop keeps the popup window in place while the list is
// refreshed for the same query, mirroring Rust's persistent ScrollState. A new
// filter starts from the top.
func skillPopupScrollTop(previous skillPopupState, query string) int {
	if !previous.Active || previous.Query != query {
		return 0
	}
	return previous.ScrollTop
}

func (m *Model) refreshMentionPopup() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if m.threadUnavailable {
		m.mentionPopup = nil
		return nil
	}
	start, end, query, ok := m.currentMentionPopupTokenRange()
	if !ok {
		m.mentionPopup = nil
		m.mentionDismissedToken = ""
		return nil
	}
	tokenKey := mentionPopupTokenKey(start, end, query)
	if m.mentionPopup == nil && m.mentionDismissedToken == tokenKey {
		return nil
	}
	if m.mentionDismissedToken != "" && m.mentionDismissedToken != tokenKey {
		m.mentionDismissedToken = ""
	}

	newPopup := m.mentionPopup == nil
	previousQuery := ""
	if m.mentionPopup != nil {
		previousQuery = m.mentionPopup.Query
		m.mentionPopup.SetQuery(query)
		m.mentionPopup.SetCandidates(m.mentionCandidates())
	} else {
		m.mentionPopup = mentionsv2.NewPopupWithQuery(m.mentionCandidates(), query)
	}

	commands := []bubbletea.Cmd{}
	cwd := strings.TrimSpace(m.sessionCWD)
	if !m.skillsInventoryLoading && (m.skillsInventory == nil || m.skillsInventoryCWD != cwd) && m.onReadSkills != nil {
		m.skillsInventoryLoading = true
		reader := m.onReadSkills
		commands = append(commands, func() bubbletea.Msg {
			response, err := reader(cwd, false)
			return SkillsInventoryResultMsg{CWD: cwd, Response: response, Err: err}
		})
	}
	if !m.mentionPluginInventoryReady && !m.mentionPluginInventoryLoading && m.onReadPlugins != nil {
		m.mentionPluginInventoryLoading = true
		reader := m.onReadPlugins
		commands = append(commands, func() bubbletea.Msg {
			response, err := reader(cwd, false)
			return MentionPluginInventoryResultMsg{Response: response, Err: err}
		})
	}
	if m.onFuzzyFileSearch != nil && (newPopup || previousQuery != query) {
		m.mentionFileSearchGeneration++
		generation := m.mentionFileSearchGeneration
		cwd := strings.TrimSpace(m.sessionCWD)
		reader := m.onFuzzyFileSearch
		token := "tui-mentions-v2"
		commands = append(commands, func() bubbletea.Msg {
			if newPopup && query != "" {
				_, _ = reader("", cwd, token)
			}
			response, err := reader(query, cwd, token)
			return MentionFileSearchResultMsg{Generation: generation, Query: query, Matches: response.Files, Err: err}
		})
	}
	// Rust task_mentions::spawn_search: a debounced/generation-guarded
	// thread/search + thread/list merge populates the task candidates. An empty
	// query clears them immediately.
	// Task mentions are only offered for threads that host the task-tool
	// namespace (Rust chat_widget.set_task_mentions_enabled).
	if m.taskMentionsEnabled() && (newPopup || previousQuery != query) {
		generation, shared := m.nextTaskSearchGeneration()
		if strings.TrimSpace(query) == "" {
			m.cancelTaskMentionSearch()
			m.mentionTasks = nil
			m.mentionPopup.SetCandidates(m.mentionCandidates())
		} else {
			searcher := m.onSearchTasks
			searchCtx := m.beginTaskMentionSearch()
			currentThreadID := ""
			if m.State != nil {
				currentThreadID = strings.TrimSpace(m.State.ThreadID)
			}
			cwd := strings.TrimSpace(m.sessionCWD)
			commands = append(commands, func() bubbletea.Msg {
				// Rust task_mentions::spawn_search debounces and drops superseded
				// requests before issuing them.
				time.Sleep(taskMentionSearchDebounce)
				if shared.Load() != generation {
					return nil
				}
				matches, err := searcher(searchCtx, query, currentThreadID, cwd)
				return TaskMentionSearchResultMsg{Generation: generation, Query: query, Matches: matches, Err: err}
			})
		}
	}
	return bubbletea.Batch(commands...)
}

func (m *Model) currentMentionPopupTokenRange() (int, int, string, bool) {
	if m == nil {
		return 0, 0, "", false
	}
	text := m.composer.Value()
	lines := strings.Split(text, "\n")
	row := m.composer.Line()
	if row < 0 || row >= len(lines) {
		return 0, 0, "", false
	}
	lineInfo := m.composer.LineInfo()
	cursor := 0
	for i := 0; i < row; i++ {
		cursor += len([]rune(lines[i])) + 1
	}
	cursor += lineInfo.StartColumn + lineInfo.ColumnOffset
	return mentionPopupTokenRangeAtCursor(text, cursor)
}

func mentionPopupTokenRangeAtCursor(text string, cursor int) (int, int, string, bool) {
	runes := []rune(text)
	if cursor < 0 || cursor > len(runes) {
		return 0, 0, "", false
	}
	start := cursor
	for start > 0 && mentionPopupNameRune(runes[start-1]) {
		start--
	}
	end := cursor
	for end < len(runes) && mentionPopupNameRune(runes[end]) {
		end++
	}
	if start == 0 || runes[start-1] != '@' {
		return 0, 0, "", false
	}
	return start - 1, end, string(runes[start:end]), true
}

func mentionPopupNameRune(value rune) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' || value == '-' || value == '_'
}

func mentionPopupTokenKey(start int, end int, query string) string {
	return fmt.Sprintf("%d:%d:%s", start, end, query)
}

func (m *Model) mentionCandidates() []mentionsv2.Candidate {
	return mentionsv2.BuildSearchCatalogWithTasks(m.mentionSkillMetadata(), m.mentionPluginSummaries(), m.mentionTasks)
}

func (m *Model) applyTaskMentionSearchResult(message TaskMentionSearchResultMsg) {
	if m == nil || m.mentionPopup == nil || message.Generation != m.mentionTaskSearchGeneration || message.Query != m.mentionPopup.Query {
		return
	}
	m.cancelTaskMentionSearch()
	if message.Err != nil {
		m.mentionTasks = nil
	} else {
		matches := append([]codextui.TaskMention(nil), message.Matches...)
		for index := range matches {
			matches[index].Cloud = m.threadLabelCloud(matches[index].ThreadID, m.backendID)
		}
		m.mentionTasks = matches
	}
	m.mentionPopup.SetCandidates(m.mentionCandidates())
}

func (m *Model) mentionSkillMetadata() []mentionsv2.SkillMetadata {
	if m == nil || m.skillsInventory == nil {
		return nil
	}
	cwd := strings.TrimSpace(m.sessionCWD)
	skills := chatwidget.EnabledSkillsForMentions(chatwidget.SkillsForCWD(cwd, m.skillsInventory))
	if len(skills) == 0 && len(m.skillsInventory.Data) == 0 {
		skills = chatwidget.EnabledSkillsForMentions(m.skillsInventory.Skills)
	}
	out := make([]mentionsv2.SkillMetadata, 0, len(skills))
	for _, skill := range skills {
		out = append(out, mentionsv2.SkillMetadata{
			Name:        strings.TrimSpace(skill.Name),
			DisplayName: chatwidget.SkillDisplayName(skill),
			Description: chatwidget.SkillDescription(skill),
			Path:        strings.TrimSpace(skill.Path),
		})
	}
	return out
}

func (m *Model) mentionPluginSummaries() []mentionsv2.PluginCapabilitySummary {
	if m == nil {
		return nil
	}
	out := make([]mentionsv2.PluginCapabilitySummary, 0, len(m.mentionPluginInventory))
	for _, item := range m.mentionPluginInventory {
		if !item.Installed || !item.Enabled {
			continue
		}
		description, _ := chatwidget.PluginDescription(item)
		out = append(out, mentionsv2.PluginCapabilitySummary{
			ConfigName:      firstNonEmpty(item.ID, item.Name),
			DisplayName:     firstNonEmpty(chatwidget.PluginDisplayName(item), item.Name, item.ID),
			Description:     description,
			HasSkills:       item.HasSkills,
			MCPServerNames:  append([]string(nil), item.MCPServers...),
			AppConnectorIDs: append([]string(nil), item.AppConnectors...),
		})
	}
	return out
}

func pluginSummariesFromResponse(response plugin.PluginListResponse) []plugin.PluginSummary {
	byID := map[string]plugin.PluginSummary{}
	for _, item := range response.Plugins {
		byID[firstNonEmpty(item.ID, item.Name)] = item
	}
	for _, marketplace := range response.Marketplaces {
		for _, item := range marketplace.Plugins {
			byID[firstNonEmpty(item.ID, item.Name)] = item
		}
	}
	out := make([]plugin.PluginSummary, 0, len(byID))
	for _, item := range byID {
		out = append(out, item)
	}
	return out
}

func (m *Model) applyMentionPluginInventoryResult(message MentionPluginInventoryResultMsg) {
	if m == nil {
		return
	}
	m.mentionPluginInventoryLoading = false
	if message.Err != nil {
		m.mentionPluginInventoryErr = strings.TrimSpace(message.Err.Error())
		m.mentionPluginInventoryReady = true
		return
	}
	m.mentionPluginInventory = pluginSummariesFromResponse(message.Response)
	m.mentionPluginInventoryReady = true
	m.mentionPluginInventoryErr = ""
	if m.mentionPopup != nil {
		m.mentionPopup.SetCandidates(m.mentionCandidates())
	}
}

func (m *Model) applyMentionFileSearchResult(message MentionFileSearchResultMsg) {
	if m == nil || m.mentionPopup == nil || message.Generation != m.mentionFileSearchGeneration || message.Query != m.mentionPopup.Query {
		return
	}
	if message.Err != nil {
		m.mentionPopup.SetFileMatches(message.Query, nil)
		return
	}
	matches := make([]filesearch.FileMatch, len(message.Matches))
	for i, match := range message.Matches {
		matches[i] = match
		matches[i].Indices = filesearch.GraphemeIndicesToScalar(match.Path, match.Indices)
	}
	m.mentionPopup.SetFileMatches(message.Query, matches)
}

func (m *Model) applySkillsInventoryResult(message SkillsInventoryResultMsg) {
	if m == nil {
		return
	}
	// Rust #68763: ignore a lookup that started against an earlier account or
	// connection.
	if !m.skillsResultMatchesScope(message.Scope, message.Generation) {
		return
	}
	m.skillsInventoryLoading = false
	// Rust #54050: a queued skills refresh for a directory that is no longer
	// current must not replace the active inventory.
	if !m.skillsResultMatchesCurrentCWD(message.CWD) {
		return
	}
	cwd := strings.TrimSpace(message.CWD)
	if message.Err != nil {
		// Keep the previous entries when a refresh fails; only report the error
		// when there is nothing cached to show (Rust #68763).
		if m.skillsInventoryMatchesCurrentConnection(cwd) {
			m.skillsInventoryErr = ""
		} else {
			m.skillsInventoryCWD = cwd
			m.skillsInventoryErr = strings.TrimSpace(message.Err.Error())
			if m.skillsInventoryErr == "" {
				m.skillsInventoryErr = "failed to load skills"
			}
		}
	} else {
		scope := strings.TrimSpace(message.Scope)
		if scope == "" {
			scope = m.skillsCatalogScope()
		}
		m.installSkillsCatalog(scope, cwd, message.Response)
		m.skillsInventoryErr = ""
	}
	m.refreshSkillPopup()
}

func (m *Model) updateSkillPopupKey(msg keymsg.KeyMsg) (bubbletea.Cmd, bool) {
	if m == nil {
		return nil, false
	}
	if m.mentionPopup != nil {
		return m.updateMentionPopupKey(msg)
	}
	if !m.skillPopup.Active {
		return nil, false
	}
	switch msg.Type {
	case keymsg.KeyUp, keymsg.KeyCtrlP:
		m.moveSkillPopupSelection(-1)
		return nil, true
	case keymsg.KeyDown, keymsg.KeyCtrlN:
		m.moveSkillPopupSelection(1)
		return nil, true
	case keymsg.KeyEsc:
		m.skillPopup = skillPopupState{}
		m.skillPopupRefreshKey = ""
		return nil, true
	case keymsg.KeyEnter, keymsg.KeyTab:
		if m.insertSelectedSkillPopupItem() {
			return nil, true
		}
	}
	return nil, false
}

func (m *Model) updateMentionPopupKey(msg keymsg.KeyMsg) (bubbletea.Cmd, bool) {
	if m == nil || m.mentionPopup == nil {
		return nil, false
	}
	switch msg.Type {
	case keymsg.KeyUp, keymsg.KeyCtrlP:
		m.mentionPopup.MoveUp()
		return nil, true
	case keymsg.KeyDown, keymsg.KeyCtrlN:
		m.mentionPopup.MoveDown()
		return nil, true
	case keymsg.KeyLeft:
		m.mentionPopup.PreviousSearchMode()
		return nil, true
	case keymsg.KeyRight:
		m.mentionPopup.NextSearchMode()
		return nil, true
	case keymsg.KeyEsc:
		if start, end, query, ok := m.currentMentionPopupTokenRange(); ok {
			m.mentionDismissedToken = mentionPopupTokenKey(start, end, query)
		}
		m.mentionPopup = nil
		return nil, true
	case keymsg.KeyEnter, keymsg.KeyTab:
		selection, selected := m.mentionPopup.SelectedSelection()
		m.mentionPopup = nil
		if selected {
			m.insertMentionSelection(selection)
			return nil, true
		}
		return nil, msg.Type == keymsg.KeyTab
	default:
		return nil, false
	}
}

func (m *Model) insertMentionSelection(selection mentionsv2.Selection) {
	if m == nil {
		return
	}
	start, end, _, ok := m.currentMentionPopupTokenRange()
	if !ok {
		return
	}
	insert := strings.TrimSpace(selection.InsertText)
	if selection.Kind == mentionsv2.SelectionFile {
		insert = strings.TrimSpace(selection.Path)
	}
	if insert == "" {
		return
	}
	runes := []rune(m.composer.Value())
	text := completedMentionValue(string(runes[:start]), insert, string(runes[end:]))
	insertStart := len(string(runes[:start]))
	insertEnd := insertStart + len(insert)
	m.composer.SetValue(text)
	m.composer.CursorEnd()
	// Rust records the mention as an atomic text element so the turn input
	// carries its byte range and placeholder (textarea::insert_element).
	if selection.Kind == mentionsv2.SelectionTool || selection.Kind == mentionsv2.SelectionFile {
		m.registerComposerElement(text, insertStart, insertEnd)
	}
	m.mentionUsage.record(selection.Path)
	if selection.Kind == mentionsv2.SelectionTool {
		m.addComposerMentionBinding(insert + "|" + strings.TrimSpace(selection.Path))
	}
	m.mentionDismissedToken = ""
}

func (m *Model) addComposerMentionBinding(binding string) {
	if m == nil {
		return
	}
	binding = strings.TrimSpace(binding)
	if binding == "" || strings.HasSuffix(binding, "|") {
		return
	}
	for _, existing := range m.composerMentionBindings {
		if existing == binding {
			return
		}
	}
	m.composerMentionBindings = append(m.composerMentionBindings, binding)
}

func (m *Model) moveSkillPopupSelection(delta int) {
	if m == nil || len(m.skillPopup.Items) == 0 {
		return
	}
	next := m.skillPopup.Selected + delta
	switch {
	case next < 0:
		next = len(m.skillPopup.Items) - 1
	case next >= len(m.skillPopup.Items):
		next = 0
	}
	m.skillPopup.Selected = next
	m.skillPopup.ScrollTop = popupVisibleRange(len(m.skillPopup.Items), next, m.skillPopup.ScrollTop, skillPopupMaxRows).start
}

func (m *Model) insertSelectedSkillPopupItem() bool {
	if m == nil || m.skillPopup.Selected < 0 || m.skillPopup.Selected >= len(m.skillPopup.Items) {
		return false
	}
	item := m.skillPopup.Items[m.skillPopup.Selected]
	insert := "$" + strings.TrimSpace(item.Name)
	if _, _, _, ok := mentionPopupTokenRange(m.composer.Value()); ok {
		insert = "@" + strings.TrimSpace(item.Name)
	}
	if insert == "$" || insert == "@" {
		return false
	}
	text := replaceSkillPopupToken(m.composer.Value(), insert)
	m.composer.SetValue(text)
	m.addComposerSkillMentionBinding(item)
	m.mentionUsage.record(item.Path)
	m.skillPopup = skillPopupState{}
	m.skillPopupRefreshKey = ""
	return true
}

func (m *Model) addComposerSkillMentionBinding(item skillPopupItem) {
	if m == nil {
		return
	}
	binding := skillPopupMentionBinding(item)
	if binding == "" {
		return
	}
	m.addComposerMentionBinding(binding)
}

func skillPopupMentionBinding(item skillPopupItem) string {
	name := strings.TrimSpace(item.Name)
	path := strings.TrimSpace(item.Path)
	if name == "" || path == "" {
		return ""
	}
	if !strings.Contains(path, "://") {
		path = "skill://" + path
	} else if !strings.HasPrefix(path, "skill://") && !strings.HasPrefix(path, "environment://") {
		path = "skill://" + path
	} else if strings.HasPrefix(path, "environment://") {
		path = "skill://" + path
	}
	return name + "|" + path
}

func (m *Model) selectedSkillPopupKey() string {
	if m == nil || !m.skillPopup.Active || m.skillPopup.Selected < 0 || m.skillPopup.Selected >= len(m.skillPopup.Items) {
		return ""
	}
	return skillPopupItemKey(m.skillPopup.Items[m.skillPopup.Selected])
}

// skillPopupRows returns the number of rows the skill/mention popup
// currently renders.
func (m *Model) skillPopupRows() int {
	if m == nil {
		return 0
	}
	if m.mentionPopup != nil {
		return m.mentionPopup.CalculateRequiredHeight(firstPositive(m.width, defaultWidth))
	}
	if !m.skillPopup.Active {
		return 0
	}
	if m.skillPopup.Loading || strings.TrimSpace(m.skillPopup.Err) != "" {
		return 1
	}
	if len(m.skillPopup.Items) == 0 {
		return 1
	}
	visible := popupVisibleRange(len(m.skillPopup.Items), m.skillPopup.Selected, m.skillPopup.ScrollTop, skillPopupMaxRows)
	rows := visible.end - visible.start
	// Rust draws the shared picker frame around the rows: an overflow indicator
	// row at each side that is scrolled away from, plus the key hint below
	// (bottom_pane/picker_rows.rs render_rows_single_line and
	// bottom_pane/skill_popup.rs).
	if visible.start > 0 {
		rows++
	}
	if visible.end < len(m.skillPopup.Items) {
		rows++
	}
	return rows + 1
}

func (m *Model) renderSkillPopup() string {
	if m == nil {
		return ""
	}
	if m.mentionPopup != nil {
		width := firstPositive(m.width, defaultWidth)
		height := m.mentionPopup.CalculateRequiredHeight(width)
		return strings.Join(mentionsv2.RenderPopup(m.mentionPopup, width, height), "\n")
	}
	if !m.skillPopup.Active {
		return ""
	}
	width := firstPositive(m.width, defaultWidth)
	if m.skillPopup.Loading {
		return lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Render("  Loading skills...")
	}
	if strings.TrimSpace(m.skillPopup.Err) != "" {
		return lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Render("  Skills: " + fitTerminalLine(m.skillPopup.Err, width-10))
	}
	if len(m.skillPopup.Items) == 0 {
		return lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Render("  no matches")
	}
	visible := popupVisibleRange(len(m.skillPopup.Items), m.skillPopup.Selected, m.skillPopup.ScrollTop, skillPopupMaxRows)
	nameWidth := skillPopupNameWidth(m.skillPopup.Items, width)
	lines := []string{}
	if visible.start > 0 {
		lines = append(lines, skillPopupOverflowHint("↑"))
	}
	for idx := visible.start; idx < visible.end; idx++ {
		item := m.skillPopup.Items[idx]
		selected := idx == m.skillPopup.Selected
		lines = append(lines, skillPopupRenderLine(item, selected, nameWidth, width))
	}
	if visible.end < len(m.skillPopup.Items) {
		lines = append(lines, skillPopupOverflowHint("↓"))
	}
	lines = append(lines, skillPopupHintLine(width))
	return lipgloss.JoinVertical(lipgloss.Left, lines...)
}

func skillPopupOverflowHint(symbol string) string {
	return lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Render(symbol)
}

// skillPopupHintLine mirrors Rust's skill_popup_hint_line: the shared footer is
// inset by two columns and reads "enter insert · esc close".
func skillPopupHintLine(width int) string {
	hint := "  enter insert · esc close"
	return lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Render(codextui.TruncateWithEllipsis(hint, width))
}

func skillPopupQuery(text string) (string, bool) {
	_, _, query, ok := skillPopupTokenRange(text)
	return query, ok
}

func mentionPopupQuery(text string) (string, bool) {
	_, _, query, ok := mentionPopupTokenRange(text)
	return query, ok
}

func skillPopupTokenRange(text string) (int, int, string, bool) {
	if text == "" {
		return 0, 0, "", false
	}
	if strings.ContainsAny(text[len(text)-1:], " \t\r\n") {
		return 0, 0, "", false
	}
	start := strings.LastIndexAny(text, " \t\r\n") + 1
	if start < 0 || start > len(text) {
		return 0, 0, "", false
	}
	token := text[start:]
	if !strings.HasPrefix(token, "$") {
		return 0, 0, "", false
	}
	return start, len(text), strings.TrimPrefix(token, "$"), true
}

// mentionPopupTokenRange mirrors the Rust mentions_v2 trigger: @ starts a
// tool/plugin mention, while $ remains reserved for skills and apps.
func mentionPopupTokenRange(text string) (int, int, string, bool) {
	text = strings.TrimRight(text, "\r\n")
	end := len(text)
	start := end
	for start > 0 {
		b := text[start-1]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_' {
			start--
			continue
		}
		break
	}
	if start == 0 || text[start-1] != '@' {
		return 0, 0, "", false
	}
	return start - 1, end, text[start:end], true
}

func replaceSkillPopupToken(text string, insert string) string {
	start, end, _, ok := skillPopupTokenRange(text)
	if !ok {
		if text != "" && !strings.HasSuffix(text, " ") {
			text += " "
		}
		return text + insert
	}
	return completedMentionValue(text[:start], insert, text[end:])
}

// completedMentionPunctuation is the sentence punctuation a user may already
// have typed directly after a mention when they accept it. Rust #60180 joins
// the completed mention to that punctuation without inserting a space, so
// `$skill,` keeps reading `$skill,` instead of becoming `$skill ,`.
const completedMentionPunctuation = ",.;:!?)]}'\""

// completedMentionValue places one completed mention between the text before and
// after its token. The mention boundary (insert) is whatever the picker chose;
// only the separator is decided here, and both insertion paths share that rule:
// punctuation and existing whitespace attach directly, a following word gets one
// space, and completing at the end of the draft leaves the composer ready for
// the next word.
func completedMentionValue(before string, insert string, after string) string {
	if after == "" {
		return before + insert + " "
	}
	if strings.ContainsRune(completedMentionPunctuation, rune(after[0])) || isComposerWhitespace(after[0]) {
		return before + insert + after
	}
	return before + insert + " " + after
}

func isComposerWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func skillPopupItemsFromResponse(response appserver.SkillsListResponse, cwd string) []skillPopupItem {
	skills := chatwidget.EnabledSkillsForMentions(chatwidget.SkillsForCWD(cwd, &response))
	if len(skills) == 0 && len(response.Data) == 0 {
		skills = chatwidget.EnabledSkillsForMentions(response.Skills)
	}
	items := make([]skillPopupItem, 0, len(skills))
	for _, skill := range skills {
		name := strings.TrimSpace(skill.Name)
		if name == "" {
			continue
		}
		items = append(items, skillPopupItem{
			Name:        name,
			DisplayName: firstNonEmpty(chatwidget.SkillDisplayName(skill), name),
			Description: chatwidget.SkillDescription(skill),
			Path:        strings.TrimSpace(skill.Path),
			CategoryTag: "[Skill]",
		})
	}
	return items
}

type skillPopupMatchTier int

const (
	skillPopupTierExact skillPopupMatchTier = iota
	skillPopupTierPrefix
	skillPopupTierFuzzy
)

func (item skillPopupItem) matchTier(foldedQuery string) skillPopupMatchTier {
	displayName := utils.FoldForMatch(strings.TrimSpace(item.DisplayName))
	insertName := utils.FoldForMatch(strings.TrimPrefix(strings.TrimSpace(item.Name), "$"))
	switch {
	case displayName == foldedQuery || insertName == foldedQuery:
		return skillPopupTierExact
	case strings.HasPrefix(displayName, foldedQuery) || strings.HasPrefix(insertName, foldedQuery):
		return skillPopupTierPrefix
	default:
		return skillPopupTierFuzzy
	}
}

// filterSkillPopupItems mirrors Rust SkillPopup::filtered (#55596): stronger
// match tiers stay ahead of usage preferences, and confirmed selections rank
// within a tier.
func filterSkillPopupItems(items []skillPopupItem, query string, frequencies map[string]int, pluginRoots []string) []skillPopupItem {
	query = strings.TrimSpace(query)
	if query == "" {
		out := append([]skillPopupItem(nil), items...)
		sortSkillPopupItems(out, "", frequencies, pluginRoots)
		return out
	}
	out := []skillPopupItem{}
	for _, item := range items {
		for _, value := range []string{item.Name, item.DisplayName, item.Description} {
			if _, _, ok := utils.FuzzyMatch(strings.TrimSpace(value), query); ok {
				out = append(out, item)
				break
			}
		}
	}
	sortSkillPopupItems(out, utils.FoldForMatch(query), frequencies, pluginRoots)
	return out
}

func sortSkillPopupItems(items []skillPopupItem, query string, frequencies map[string]int, pluginRoots []string) {
	if len(items) < 2 {
		return
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		at, bt := skillPopupTierFuzzy, skillPopupTierFuzzy
		if query != "" {
			at = a.matchTier(query)
			bt = b.matchTier(query)
		}
		if at != bt {
			return at < bt
		}
		af := skillSelectionFrequency(frequencies, a.Path, pluginRoots)
		bf := skillSelectionFrequency(frequencies, b.Path, pluginRoots)
		if af != bf {
			return af > bf
		}
		return a.DisplayName < b.DisplayName
	})
}

// skillPopupNameWidth mirrors Rust's picker row columns
// (bottom_pane/picker_rows.rs COLUMNS): the column is sized from every row of
// the filtered list so scrolling never shifts it, and the description column is
// clamped to min(content_width-1, 70% of content_width).
func skillPopupNameWidth(items []skillPopupItem, contentWidth int) int {
	width := 0
	for _, item := range items {
		if n := codextui.DisplayWidth(item.DisplayName); n > width {
			width = n
		}
	}
	if contentWidth <= 0 {
		return width
	}
	maxDescCol := contentWidth - 1
	if auto := contentWidth * 70 / 100; auto > 1 && auto < maxDescCol {
		maxDescCol = auto
	}
	if limit := maxDescCol - 4; width > limit {
		width = limit
	}
	if width < 0 {
		return 0
	}
	return width
}

func skillPopupRenderLine(item skillPopupItem, selected bool, nameWidth int, width int) string {
	prefix := codextui.SelectionPrefix(selected)
	prefixWidth := codextui.DisplayWidth(prefix)
	tag := strings.TrimSpace(item.CategoryTag)
	tagWidth := codextui.DisplayWidth(tag)
	// Rust selection_row_layout.rs puts the category tag in the description
	// column (max name width + 2, capped at 70% of the popup) and keeps the
	// description to its right; it never right-aligns the tag.
	descCol := prefixWidth + nameWidth + 2
	if limit := width * 70 / 100; descCol > limit {
		descCol = limit
	}
	if descCol > width-1 {
		descCol = width - 1
	}
	if tagWidth > 0 && descCol > width-tagWidth {
		descCol = width - tagWidth
	}
	if descCol < prefixWidth {
		descCol = prefixWidth
	}
	nameLimit := descCol - 2 - prefixWidth
	if nameLimit < 1 {
		nameLimit = 1
	}
	name := codextui.TruncateWithEllipsis(item.DisplayName, nameLimit)
	rawName := padRightDisplay(name, nameLimit)
	descriptionStart := descCol
	if tagWidth > 0 {
		descriptionStart += tagWidth + 1
	}
	descriptionWidth := width - descriptionStart
	description := ""
	if descriptionWidth >= 24 {
		description = codextui.TruncateWithEllipsis(strings.TrimSpace(item.Description), descriptionWidth)
	}
	plain := prefix + rawName
	if pad := descCol - codextui.DisplayWidth(plain); pad > 0 {
		plain += strings.Repeat(" ", pad)
	}
	if tag != "" {
		plain += tag
		if description != "" {
			plain += " "
		}
	}
	plain += description
	if selected {
		return codextui.RenderSelectedRowFilled(plain, width)
	}
	nameStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("15"))
	descriptionStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	line := prefix + nameStyle.Render(rawName)
	if pad := descCol - codextui.DisplayWidth(prefix+rawName); pad > 0 {
		line += strings.Repeat(" ", pad)
	}
	if tag != "" {
		line += descriptionStyle.Render(tag)
		if description != "" {
			line += " "
		}
	}
	line += descriptionStyle.Render(description)
	return line
}

func skillPopupItemKey(item skillPopupItem) string {
	// Rust #51482 matches TUI skill selections by parsed path identity, so the
	// popup keys a candidate by its path identity rather than its text spelling.
	if strings.TrimSpace(item.Path) != "" {
		return chatwidget.SkillPathIdentity(item.Path)
	}
	return strings.TrimSpace(item.Name)
}

func (m *Model) activeComposerMentionBindings(text string) []string {
	if m == nil || len(m.composerMentionBindings) == 0 {
		return nil
	}
	mentions := chatwidget.CollectToolMentions(text, nil)
	atMentions := chatwidget.ExtractToolMentionsFromTextWithSigil(text, '@')
	out := make([]string, 0, len(m.composerMentionBindings))
	for _, binding := range m.composerMentionBindings {
		name := mentionBindingName(binding)
		if name == "" || mentions.Names[name] || atMentions.Names[name] {
			out = append(out, binding)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mentionBindingName(binding string) string {
	binding = strings.TrimSpace(binding)
	if binding == "" {
		return ""
	}
	for _, sep := range []string{"|", "\t", "="} {
		if left, _, ok := strings.Cut(binding, sep); ok {
			return strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(left), "$"), "@")
		}
	}
	if strings.Contains(binding, "://") {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(binding, "$"), "@")
}

func (m *Model) submissionMentionCatalog() chatwidget.SubmissionMentionCatalog {
	if m == nil {
		return chatwidget.SubmissionMentionCatalog{}
	}
	var skills []appserver.SkillsListEntry
	if m.skillsInventory != nil {
		cwd := strings.TrimSpace(m.sessionCWD)
		skills = chatwidget.EnabledSkillsForMentions(chatwidget.SkillsForCWD(cwd, m.skillsInventory))
		if len(skills) == 0 && len(m.skillsInventory.Data) == 0 {
			skills = chatwidget.EnabledSkillsForMentions(m.skillsInventory.Skills)
		}
	}
	return chatwidget.SubmissionMentionCatalog{Skills: skills, Plugins: append([]plugin.PluginSummary(nil), m.mentionPluginInventory...)}
}
