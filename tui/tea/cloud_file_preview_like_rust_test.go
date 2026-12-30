package tea

import (
	"strings"
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
)

// Rust #70212: a Cloud reply uses the computer and workspace attached to that
// item, and a second computer at the same path gets a distinct tab.
func TestCloudTranscriptLinksUseMessageEnvironmentAndKeepSeparateTabsLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.cloudDocuments = true
	model.State.ThreadID = "thread-cloud"
	var requests []SidebarDocumentRequest
	model.onSidebarDocument = func(request SidebarDocumentRequest) SidebarDocumentView {
		requests = append(requests, request)
		cloud := request.FileEnvironment != nil
		root := ""
		if cloud {
			root = strings.TrimSpace(request.FileEnvironment.EnvironmentID) + "\x00file:///workspace"
		}
		path := request.Path
		if strings.HasPrefix(path, "/") {
			path = "file://" + path
		}
		return SidebarDocumentView{Path: path, Cloud: cloud, CloudRoot: root, Text: "# Guide\n"}
	}
	cwd := "/workspace"
	model.State.Messages = []codextui.Message{
		{Role: codextui.RoleAssistant, Text: "Open [Guide](sandbox:/workspace/guide.md)", FileEnvironment: &protocol.MessageFileEnvironment{EnvironmentID: "vm_A", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}},
		{Role: codextui.RoleAssistant, Text: "Open [Guide](sandbox:/workspace/guide.md)", FileEnvironment: &protocol.MessageFileEnvironment{EnvironmentID: "vm_B", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}},
	}
	model.refreshTranscript()
	_ = model.viewString()
	region := model.transcriptSelectionRegion
	if len(region.documents) == 0 {
		t.Fatal("cloud sandbox links were not recorded in the painted transcript")
	}
	var found map[string]bool = map[string]bool{}
	for _, rowLinks := range region.documents {
		for _, link := range rowLinks {
			if link.FileEnvironment == nil {
				t.Fatal("transcript link has no originating FileEnvironment")
			}
			found[link.FileEnvironment.EnvironmentID] = true
			_, cmd := model.openDocumentLinkTarget(link)
			runTeaCmd(t, model, cmd)
		}
	}
	if !found["vm_A"] || !found["vm_B"] {
		t.Fatalf("environments seen = %#v", found)
	}
	// Each rendered link (label and destination) points at the same tab.
	tabs := model.sidebarDocumentsFor(model.currentThreadID())
	environments := map[string]bool{}
	for _, tab := range tabs {
		if tab.FileEnvironment != nil {
			environments[tab.FileEnvironment.EnvironmentID] = true
		}
	}
	if len(environments) != 2 || !environments["vm_A"] || !environments["vm_B"] {
		t.Fatalf("tabs = %d environments=%#v, want separate tabs for vm_A and vm_B", len(tabs), environments)
	}
	if len(requests) == 0 {
		t.Fatalf("requests = %#v", requests)
	}
	for _, request := range requests {
		if request.FileEnvironment == nil {
			t.Fatalf("request lost FileEnvironment: %#v", request)
		}
	}
	for _, request := range requests {
		if strings.TrimSpace(request.Path) != "/workspace/guide.md" {
			t.Fatalf("request path = %q", request.Path)
		}
	}
}

func TestCloudSidebarReloadAndLinkFollowKeepEnvironmentAndRoot(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.cloudDocuments = true
	model.State.ThreadID = "thread-cloud"
	cwd := "/workspace/docs"
	environment := &protocol.MessageFileEnvironment{EnvironmentID: "vm_A", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	var requests []SidebarDocumentRequest
	model.onSidebarDocument = func(request SidebarDocumentRequest) SidebarDocumentView {
		requests = append(requests, request)
		return SidebarDocumentView{Path: request.Path, Cloud: true, CloudRoot: "vm_A\x00file:///workspace", Text: "[Next](next.md)\n"}
	}
	cmd := model.openSidebarDocumentAtEnvironment("file:///workspace/docs/guide.md", -1, nil, environment, "")
	runTeaCmd(t, model, cmd)
	tabs := model.sidebarDocumentsFor(model.currentThreadID())
	if len(tabs) != 1 || !tabs[0].Cloud || tabs[0].CloudRoot == "" || tabs[0].FileEnvironment == nil {
		t.Fatalf("cloud tab = %#v", tabs)
	}
	if tabs[0].watchStamp != "" {
		t.Fatalf("cloud tab got a local watch stamp: %q", tabs[0].watchStamp)
	}
	cmd = model.reloadSidebarDocument(tabs[0], -1, nil)
	runTeaCmd(t, model, cmd)
	if len(requests) != 2 || requests[1].CloudRoot != tabs[0].CloudRoot || requests[1].FileEnvironment == nil || requests[1].FileEnvironment.EnvironmentID != "vm_A" {
		t.Fatalf("reload requests = %#v", requests)
	}
	// The Cloud document link stays on the originating computer and root.
	next := model.sidebarDocumentLinks(tabs[0])
	if len(next) != 1 || next[0].Path != "next.md" {
		t.Fatalf("cloud document links = %#v", next)
	}
	cmd = model.followSidebarDocumentLinkIndex(tabs[0], 0)
	runTeaCmd(t, model, cmd)
	last := requests[len(requests)-1]
	if last.FileEnvironment == nil || last.FileEnvironment.EnvironmentID != "vm_A" || !strings.Contains(last.Path, "/workspace/docs/next.md") || last.CloudRoot != tabs[0].CloudRoot {
		t.Fatalf("follow request = %#v", last)
	}
}

func TestCloudSidebarReusesResolvedTabAndWatchesNoLocalPathLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.cloudDocuments = true
	model.State.ThreadID = "thread-cloud"
	cwd := "/workspace"
	environment := &protocol.MessageFileEnvironment{EnvironmentID: "vm_A", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	var requests []SidebarDocumentRequest
	model.onSidebarDocument = func(request SidebarDocumentRequest) SidebarDocumentView {
		requests = append(requests, request)
		path := request.Path
		if strings.HasPrefix(path, "/") {
			path = "file://" + path
		}
		return SidebarDocumentView{Path: path, Cloud: true, CloudRoot: environment.EnvironmentID + "\x00file:///workspace", Text: "# Guide\n"}
	}
	cmd := model.openSidebarDocumentAtEnvironment("/workspace/guide.md", -1, nil, environment, "")
	runTeaCmd(t, model, cmd)
	tabs := model.sidebarDocumentsFor(model.currentThreadID())
	if len(tabs) != 1 {
		t.Fatalf("tabs = %d", len(tabs))
	}
	if model.sidebarDocumentHasWatchableTab() {
		t.Fatal("Cloud tab is watchable as a local file")
	}
	if cmd := model.sidebarDocumentWatchCmd(); cmd != nil {
		t.Fatal("Cloud tab armed local watch")
	}
	if cmds := model.sidebarDocumentReloadChangedCmds(); len(cmds) != 0 {
		t.Fatalf("Cloud tab scheduled local reload: %d", len(cmds))
	}
	// Reopening the same Cloud file uses the resolved URI and root instead of
	// creating a duplicate tab.
	cmd = model.openSidebarDocumentAtEnvironment("file:///workspace/guide.md", -1, nil, environment, "")
	if cmd != nil {
		t.Fatal("resolved Cloud tabs were not reused")
	}
	if got := len(model.sidebarDocumentsFor(model.currentThreadID())); got != 1 || len(requests) != 1 {
		t.Fatalf("tabs=%d requests=%d", got, len(requests))
	}
	// A different computer at the same path still gets its own tab.
	other := *environment
	other.EnvironmentID = "vm_B"
	cmd = model.openSidebarDocumentAtEnvironment("file:///workspace/guide.md", -1, nil, &other, "")
	runTeaCmd(t, model, cmd)
	if got := len(model.sidebarDocumentsFor(model.currentThreadID())); got != 2 {
		t.Fatalf("different Cloud environment reused a tab: %d", got)
	}
}

func TestCloudStreamingLinkUsesStartedEnvironmentBeforeCompletionLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.cloudDocuments = true
	model.State.ThreadID = "thread-cloud"
	cwd := "/workspace"
	environment := &protocol.MessageFileEnvironment{EnvironmentID: "vm_A", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	model.applyItemStarted(&protocol.ThreadItem{ID: "live", Type: "agent_message", FileEnvironment: environment}, 0)
	model.appendAssistantDelta("live", "Open [Guide](sandbox:/workspace/guide.md)")
	model.refreshTranscript()
	_ = model.viewString()
	region := model.transcriptSelectionRegion
	var found bool
	for _, links := range region.documents {
		for _, link := range links {
			if link.FileEnvironment != nil && link.FileEnvironment.EnvironmentID == "vm_A" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("streamingCloud link lost environment: %#v messages=%#v", region.documents, model.State.Messages)
	}
	model.applyItemCompleted(&protocol.ThreadItem{ID: "live", Type: "agent_message", Text: "Open [Guide](sandbox:/workspace/guide.md)"})
	// completer supplies its environment from the pending start record too.
	model.refreshTranscript()
	_ = model.viewString()
	if model.State.Messages[len(model.State.Messages)-1].FileEnvironment == nil {
		t.Fatal("completed message lost start environment")
	}
}

func TestCloudSidebarRetiresOnDisconnectAndReopenReadsAgainLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.cloudDocuments = true
	model.State.ThreadID = "thread-cloud"
	cwd := "/workspace"
	environment := &protocol.MessageFileEnvironment{EnvironmentID: "vm_A", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	var requests int
	model.onSidebarDocument = func(request SidebarDocumentRequest) SidebarDocumentView {
		requests++
		return SidebarDocumentView{Path: "file:///workspace/guide.md", Cloud: true, CloudRoot: request.FileEnvironment.EnvironmentID + "\x00file:///workspace", Text: "# Guide\n"}
	}
	runTeaCmd(t, model, model.openSidebarDocumentAtEnvironment("/workspace/guide.md", -1, nil, environment, ""))
	tab := model.sidebarDocumentsFor(model.currentThreadID())[0]
	model.setAppServerDisconnected(true)
	if tab.View.Err == "" || tab.CloudRoot == "" {
		t.Fatalf("Cloud tab was not retired: %#v", tab)
	}
	cmd := model.openSidebarDocumentAtEnvironment("/workspace/guide.md", -1, nil, environment, "")
	if cmd == nil {
		t.Fatal("reopening a retired Cloud tab did not start a read")
	}
	runTeaCmd(t, model, cmd)
	tabs := model.sidebarDocumentsFor(model.currentThreadID())
	if requests != 2 || len(tabs) != 1 || tabs[0].View.Err != "" {
		t.Fatalf("reopen requests=%d tab=%#v", requests, tabs)
	}
}

func TestCloudOverlayLinkUsesMessageEnvironmentAtPaintedRowLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.onSidebarDocument = func(request SidebarDocumentRequest) SidebarDocumentView {
		cwd := "/workspace"
		envID := "vm_A"
		if request.FileEnvironment != nil && request.FileEnvironment.EnvironmentID != "" {
			envID = request.FileEnvironment.EnvironmentID
		}
		if request.FileEnvironment != nil && request.FileEnvironment.CWD != nil {
			cwd = *request.FileEnvironment.CWD
		}
		_ = cwd
		return SidebarDocumentView{Path: request.Path, Cloud: true, CloudRoot: envID + "\x00file:///workspace", Text: "# Guide\n"}
	}
	model.cloudDocuments = true
	model.State.ThreadID = "thread-cloud"
	model.width, model.height = 80, 24
	cwd := "/workspace"
	envA := &protocol.MessageFileEnvironment{EnvironmentID: "vm_A", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	envB := &protocol.MessageFileEnvironment{EnvironmentID: "vm_B", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	model.State.Messages = []codextui.Message{
		{Role: codextui.RoleAssistant, Text: "First [Guide](sandbox:/workspace/guide.md)", FileEnvironment: envA},
		{Role: codextui.RoleAssistant, Text: "Second [Guide](sandbox:/workspace/guide.md)", FileEnvironment: envB},
	}
	model.refreshTranscript()
	model.openTranscriptOverlay()
	if model.overlay == nil {
		t.Fatal("overlay not opened")
	}
	_, ranges := model.renderTranscriptOverlayRanged()
	content := model.overlay.Content()
	rows := strings.Split(content, "\n")
	hitRow := -1
	for row, line := range rows {
		if strings.Contains(line, "Second") {
			hitRow = row
			break
		}
	}
	if hitRow < 0 || len(content) == 0 || len(ranges) != 2 {
		t.Fatalf("hit row=%d ranges=%v", hitRow, ranges)
	}
	var destination string
	for _, rowLinks := range documentLinkRanges(content) {
		_ = rowLinks
	}
	// Find the painted destination on the hit row without relying on a specific
	// terminal color profile.
	plain := strings.Split(content, "\n")
	for row, line := range plain {
		for _, link := range codextui.TerminalLinksInLine(line) {
			if row == hitRow {
				destination = link.Destination
				break
			}
		}
	}
	if destination == "" {
		t.Fatalf("no Cloud link painted on second message row %d: %q", hitRow, rows[hitRow])
	}
	if env := model.overlayMessageEnvironmentAt(hitRow); env == nil || env.EnvironmentID != "vm_B" {
		t.Fatalf("overlay row environment = %#v, want vm_B", env)
	}
	// Direct callback mirrors activation of that painted row.
	if cmd := model.openTranscriptOverlayLinkAt(destination, hitRow); cmd == nil {
		t.Fatal("overlay Cloud link did not produce an open command")
	}
}

func TestCloudSignInChangedRetiresAllCloudTabsLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.cloudDocuments = true
	model.State.ThreadID = "thread-cloud"
	cwd := "/workspace"
	env := &protocol.MessageFileEnvironment{EnvironmentID: "vm_A", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	model.onSidebarDocument = func(request SidebarDocumentRequest) SidebarDocumentView {
		return SidebarDocumentView{Path: "file:///workspace/guide.md", Cloud: true, CloudRoot: env.EnvironmentID + "\x00file:///workspace", Text: "# Guide\n"}
	}
	runTeaCmd(t, model, model.openSidebarDocumentAtEnvironment("/workspace/guide.md", -1, nil, env, ""))
	runTeaCmd(t, model, model.openSidebarDocumentAtEnvironment("/workspace/other.md", -1, nil, env, ""))
	tabs := model.sidebarDocumentsFor(model.currentThreadID())
	if len(tabs) != 2 {
		t.Fatalf("tabs=%d", len(tabs))
	}
	model.applySidebarDocumentLoaded(SidebarDocumentLoadedMsg{
		ParentThreadID: model.currentThreadID(),
		ID:             tabs[0].ID,
		View:           SidebarDocumentView{Cloud: true, Path: tabs[0].Path, CloudRoot: tabs[0].CloudRoot, Err: cloudArchiveSignInChanged},
	})
	for _, tab := range tabs {
		if tab.View.Err == "" {
			t.Fatalf("Cloud tab stayed readable after sign-in change: %#v", tab)
		}
	}
}

func TestCloudOlderHistoryPagePreservesReplyFileEnvironmentLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.cloudDocuments = true
	model.State.ThreadID = "thread-history"
	cwd := "/workspace"
	env := &protocol.MessageFileEnvironment{EnvironmentID: "vm_old", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	page := OlderHistoryPage{Messages: []codextui.Message{{
		Role:            codextui.RoleAssistant,
		Text:            "Open [Guide](sandbox:/workspace/guide.md)",
		RawText:         "Open [Guide](sandbox:/workspace/guide.md)",
		ItemID:          "old-reply",
		FileEnvironment: env,
	}}}
	model.olderHistoryCursor = "cursor-1"
	model.applyOlderHistoryPage("thread-history", page, nil)
	if len(model.State.Messages) == 0 || model.State.Messages[0].FileEnvironment == nil || model.State.Messages[0].FileEnvironment.EnvironmentID != "vm_old" {
		t.Fatalf("older page messages = %#v", model.State.Messages)
	}
}
