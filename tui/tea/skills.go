package tea

import (
	"strconv"
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/appserver"
	chatwidget "codex_go/tui/chatwidget"
)

// skillsCatalogScope identifies the connection and account that own a skill
// catalog (Rust #68763). Catalogs are kept per scope so replacing an editor or
// switching backends never reuses another account's Cloud skills.
func (m *Model) skillsCatalogScope() string {
	if m == nil {
		return ""
	}
	account := ""
	hasChatGPT := false
	if m.State != nil {
		account = strings.ToLower(strings.TrimSpace(m.State.AccountDisplay))
		hasChatGPT = m.State.HasChatGPTAccount
	}
	hasChatGPT = hasChatGPT || m.hasChatGPTAccount
	return m.backendID.String() + "\x00" + account + "\x00" + strconv.FormatBool(hasChatGPT)
}

func skillsCatalogCacheKey(scope string, cwd string) string {
	return scope + "\x00" + strings.TrimSpace(cwd)
}

// installSkillsCatalog publishes a catalog and remembers it for its
// connection/account scope.
func (m *Model) installSkillsCatalog(scope string, cwd string, response appserver.SkillsListResponse) {
	if m == nil {
		return
	}
	if strings.TrimSpace(scope) == "" {
		scope = m.skillsCatalogScope()
	}
	cwd = strings.TrimSpace(cwd)
	if m.skillsInventoryCache == nil {
		m.skillsInventoryCache = map[string]*appserver.SkillsListResponse{}
	}
	stored := response
	m.skillsInventoryCache[skillsCatalogCacheKey(scope, cwd)] = &stored
	m.skillsInventory = &stored
	m.skillsInventoryScope = scope
	m.skillsInventoryCWD = cwd
}

func (m *Model) cachedSkillsCatalog(scope string, cwd string) (*appserver.SkillsListResponse, bool) {
	if m == nil || m.skillsInventoryCache == nil {
		return nil, false
	}
	response, ok := m.skillsInventoryCache[skillsCatalogCacheKey(scope, cwd)]
	return response, ok
}

// skillsInventoryMatchesCurrentConnection reports whether the displayed
// inventory belongs to this connection and directory.
func (m *Model) skillsInventoryMatchesCurrentConnection(cwd string) bool {
	if m == nil || m.skillsInventory == nil {
		return false
	}
	if strings.TrimSpace(m.skillsInventoryCWD) != strings.TrimSpace(cwd) {
		return false
	}
	scope := strings.TrimSpace(m.skillsInventoryScope)
	return scope == "" || scope == m.skillsCatalogScope()
}

// skillsResultMatchesScope drops a lookup that started against an earlier
// account or connection.
func (m *Model) skillsResultMatchesScope(scope string, generation uint64) bool {
	if m == nil {
		return false
	}
	if generation != 0 && generation != m.skillsInventoryGeneration {
		return false
	}
	scope = strings.TrimSpace(scope)
	return scope == "" || scope == m.skillsCatalogScope()
}

// invalidateSkillsCatalog discards every cached catalog after the signed-in
// account changes or access is lost.
func (m *Model) invalidateSkillsCatalog() {
	if m == nil {
		return
	}
	m.skillsInventoryGeneration++
	m.skillsInventoryCache = nil
	m.skillsInventory = nil
	m.skillsInventoryCWD = ""
	m.skillsInventoryErr = ""
	m.skillsInventoryLoading = false
	m.skillsInventoryScope = ""
	m.skillPopup = skillPopupState{}
	m.skillPopupRefreshKey = ""
}

// restoreSkillsCatalogForCurrentConnection swaps in the destination backend's
// cached catalog, or clears a catalog that belonged to the previous backend.
func (m *Model) restoreSkillsCatalogForCurrentConnection() {
	if m == nil {
		return
	}
	scope := m.skillsCatalogScope()
	if strings.TrimSpace(m.skillsInventoryScope) == scope {
		return
	}
	cwd := strings.TrimSpace(m.sessionCWD)
	if cached, ok := m.cachedSkillsCatalog(scope, cwd); ok {
		m.installSkillsCatalog(scope, cwd, *cached)
		return
	}
	if strings.TrimSpace(m.skillsInventoryScope) != "" {
		m.skillsInventory = nil
		m.skillsInventoryCWD = ""
		m.skillsInventoryErr = ""
	}
}

// skillsResultMatchesCurrentCWD reports whether a skills response still
// belongs to the active session directory (Rust #54050 drops queued ListSkills
// commands whose directories exclude the configured working directory).
func (m *Model) skillsResultMatchesCurrentCWD(cwd string) bool {
	if m == nil {
		return false
	}
	resultCWD := strings.TrimSpace(cwd)
	if resultCWD == "" {
		return true
	}
	current := strings.TrimSpace(m.sessionCWD)
	return current == "" || resultCWD == current
}

func (m *Model) applySkillsManageCommand() bubbletea.Cmd {
	if m == nil {
		return nil
	}
	cwd := strings.TrimSpace(m.sessionCWD)
	if m.onReadSkills == nil {
		m.openSkillsBrowser(appserver.SkillsListResponse{}, cwd)
		return nil
	}
	reader := m.onReadSkills
	m.openSelectionViewModal(ModalKindGeneric, skillsLoadingView())
	return func() bubbletea.Msg {
		response, err := reader(cwd, false)
		return SkillsListResultMsg{CWD: cwd, Response: response, Err: err}
	}
}

func (m *Model) applySkillsListResult(message SkillsListResultMsg) {
	if m == nil {
		return
	}
	if message.Err == nil {
		response := message.Response
		m.installSkillsCatalog(m.skillsCatalogScope(), message.CWD, response)
		m.skillsInventoryErr = ""
		m.skillsInventoryLoading = false
		// Rust routes ListSkills through handle_skills_list_result too, so a
		// refresh reports newly active invalid SKILL.md diagnostics.
		m.applySkillLoadWarnings(strings.TrimSpace(message.CWD), response)
		if m.mentionPopup != nil {
			m.mentionPopup.SetCandidates(m.mentionCandidates())
		}
	}
	if message.Err != nil {
		m.openSelectionViewModal(ModalKindGeneric, skillsErrorView("Skills: "+strings.TrimSpace(message.Err.Error())))
		return
	}
	m.openManageSkillsModal(message.Response, message.CWD)
}

func (m *Model) openSkillsBrowser(response appserver.SkillsListResponse, cwd string) {
	if m == nil {
		return
	}
	m.openSelectionViewModal(ModalKindGeneric, chatwidget.NewSkillsBrowserView(response, cwd))
	m.notice = "Skills"
}

func skillsLoadingView() chatwidget.SelectionView {
	return chatwidget.SelectionView{
		ViewID:      "skills-browser",
		Title:       "Skills",
		Subtitle:    "Loading skills...",
		AllowCancel: true,
		Items: []chatwidget.SelectionItem{{
			Name:     "Loading...",
			Disabled: true,
		}},
	}
}

func skillsErrorView(message string) chatwidget.SelectionView {
	return chatwidget.SelectionView{
		ViewID:      "skills-browser",
		Title:       "Skills",
		Subtitle:    strings.TrimSpace(message),
		AllowCancel: true,
		Items: []chatwidget.SelectionItem{{
			Name:            "Close",
			DismissOnSelect: true,
		}},
	}
}
