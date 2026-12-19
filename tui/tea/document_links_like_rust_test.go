package tea

import (
	"runtime"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/appserver"
	codextui "codex_go/tui"
	mousemsg "codex_go/tui/mousemsg"
)

// documentLinkModel paints one assistant message that links to a local file and
// installs the workspace reader so a document target can be resolved.
func documentLinkModel(t *testing.T, target string, withReader bool) (*Model, *[]SidebarDocumentRequest) {
	t.Helper()
	model, _ := newSidebarTabsModel(t)
	requests := &[]SidebarDocumentRequest{}
	if withReader {
		model.onSidebarDocument = func(request SidebarDocumentRequest) SidebarDocumentView {
			*requests = append(*requests, request)
			return SidebarDocumentView{Path: request.Path, Text: "# Guide\n"}
		}
	}
	model.State.AddMessage(codextui.RoleAssistant, "Open [Guide]("+target+") before answering.")
	model.refreshTranscript()
	_ = model.viewString()
	return model, requests
}

// ctrlClickTranscriptColumn presses Ctrl on the painted cell that shows needle.
func ctrlClickTranscriptColumn(t *testing.T, model *Model, needle string) bubbletea.Cmd {
	t.Helper()
	region := model.transcriptSelectionRegion
	if region.w <= 0 || region.h <= 0 {
		t.Fatalf("transcript region not registered: %#v", region)
	}
	for row, line := range region.text {
		column := findDisplayColumn(line, needle)
		if column < 0 {
			continue
		}
		_, cmd := model.Update(mousemsg.MouseMsg{
			X:      region.x + column,
			Y:      region.y + row,
			Action: mousemsg.MouseActionPress,
			Button: mousemsg.MouseButtonLeft,
			Ctrl:   true,
		})
		return cmd
	}
	t.Fatalf("painted text %q not found in %#v", needle, region.text)
	return nil
}

// Rust #61880: with the reader available, a local `.md` link in the transcript
// resolves to the workspace document preview.
func TestTranscriptDocumentLinkOpensPreviewLikeRust(t *testing.T) {
	model, requests := documentLinkModel(t, "/workspace/docs/guide.md", true)
	cmd := ctrlClickTranscriptColumn(t, model, "/workspace/docs/guide.md")
	if cmd == nil {
		t.Fatal("Ctrl-click on a document link did not open the reader")
	}
	runTeaCmd(t, model, cmd)
	if len(*requests) != 1 || (*requests)[0].Path != "/workspace/docs/guide.md" {
		t.Fatalf("document requests = %#v", *requests)
	}
	if (*requests)[0].Link != -1 || (*requests)[0].Location != nil {
		t.Fatalf("request kept a preview link/coordinate: %#v", (*requests)[0])
	}
}

// Rust #68987: a source link stays in the sidebar reader. With no desktop
// handoff installed the TUI still owns the painted local link and opens the
// reader, matching `default_action(...) == None`.
func TestTranscriptSourceLinkStaysInReaderLikeRust(t *testing.T) {
	model, requests := documentLinkModel(t, "/workspace/docs/main.go", true)
	cmd := ctrlClickTranscriptColumn(t, model, "/workspace/docs/main.go")
	if cmd == nil {
		t.Fatal("source link did not open the sidebar reader")
	}
	runTeaCmd(t, model, cmd)
	if len(*requests) != 1 || (*requests)[0].Path != "/workspace/docs/main.go" {
		t.Fatalf("source link requests = %#v", *requests)
	}
	if len(model.transcriptSelectionRegion.documents) == 0 {
		t.Fatal("painted local file link was not recorded")
	}
}

// Rust #61880: without a reader the document target is not claimed by the TUI;
// the terminal still owns the painted file hyperlink.
func TestTranscriptDocumentLinkWithoutReaderIsNotClaimed(t *testing.T) {
	model, requests := documentLinkModel(t, "/workspace/docs/guide.md", false)
	if cmd := ctrlClickTranscriptColumn(t, model, "/workspace/docs/guide.md"); cmd != nil {
		t.Fatalf("document link produced a command without a reader")
	}
	if len(*requests) != 0 {
		t.Fatalf("requests = %#v", *requests)
	}
	if len(model.transcriptSelectionRegion.documents) == 0 {
		t.Fatal("painted document target was not recorded")
	}
}

func TestTranscriptFileRoutingLikeRust(t *testing.T) {
	cases := []struct {
		name   string
		target string
		action codextui.TerminalFileLinkAction
	}{
		{"html opens browser", "/workspace/report.html", codextui.TerminalFileOpenBrowser},
		{"pdf opens default viewer", "/workspace/report.pdf", codextui.TerminalFileOpenDefault},
		{"archive reveals", "/workspace/build.zip", codextui.TerminalFileReveal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model, requests := documentLinkModel(t, tc.target, true)
			got := &[]TranscriptFileOpenRequest{}
			model.onOpenTranscriptFile = func(request TranscriptFileOpenRequest) error {
				*got = append(*got, request)
				return nil
			}
			cmd := ctrlClickTranscriptColumn(t, model, tc.target)
			if cmd == nil {
				t.Fatal("file link did not start a desktop handoff")
			}
			runTeaCmd(t, model, cmd)
			if len(*got) != 1 || (*got)[0].Action != tc.action {
				t.Fatalf("handoff = %#v, want one %q action", *got, tc.action)
			}
			if len(*requests) != 0 {
				t.Fatalf("classified link fell back to the reader: %#v", *requests)
			}
		})
	}
}

func TestTranscriptFileFailureFallsBackOnlyWhileCurrentLikeRust(t *testing.T) {
	model, requests := documentLinkModel(t, "/workspace/report.pdf", true)
	model.onOpenTranscriptFile = func(TranscriptFileOpenRequest) error {
		return errorString("could not open file")
	}
	cmd := ctrlClickTranscriptColumn(t, model, "/workspace/report.pdf")
	if cmd == nil {
		t.Fatal("file link did not start a desktop handoff")
	}
	msg := cmd()
	if _, ok := msg.(TranscriptFileOpenResultMsg); !ok {
		t.Fatalf("cmd result = %T, want TranscriptFileOpenResultMsg", msg)
	}
	_, fallbackCmd := model.Update(msg)
	runTeaCmd(t, model, fallbackCmd)
	if len(*requests) != 1 || (*requests)[0].Path != "/workspace/report.pdf" {
		t.Fatalf("fallback requests = %#v", *requests)
	}

	model, requests = documentLinkModel(t, "/workspace/report.pdf", true)
	model.onOpenTranscriptFile = func(TranscriptFileOpenRequest) error {
		return errorString("could not open file")
	}
	cmd = ctrlClickTranscriptColumn(t, model, "/workspace/report.pdf")
	if cmd == nil {
		t.Fatal("file link did not start a desktop handoff")
	}
	// A newer file click supersedes the pending result, even when the newer
	// gesture opens in the sidebar reader.
	model.State.AddMessage(codextui.RoleAssistant, "Open [Guide](/workspace/docs/guide.md) too.")
	model.refreshTranscript()
	_ = model.viewString()
	region2 := model.transcriptSelectionRegion
	link2 := region2.documents[6][0]
	_, newerCmd := model.Update(mousemsg.MouseMsg{
		X: region2.x + link2.Start + 2, Y: region2.y + 6,
		Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, Ctrl: true,
	})
	runTeaCmd(t, model, newerCmd)
	runTeaCmd(t, model, cmd)
	if len(*requests) != 1 || (*requests)[0].Path != "/workspace/docs/guide.md" {
		t.Fatalf("stale result stole focus from the newer click: %#v", *requests)
	}
}

func TestTranscriptImagePreviewSuppressesDesktopActionLikeRust(t *testing.T) {
	model, requests := documentLinkModel(t, "/workspace/image.png", true)
	handoffs := &[]TranscriptFileOpenRequest{}
	model.onOpenTranscriptFile = func(request TranscriptFileOpenRequest) error {
		*handoffs = append(*handoffs, request)
		return nil
	}
	model.localSession = true
	model.petEnv = map[string]string{"KITTY_WINDOW_ID": "1"}
	accepted := true
	restore := codextui.SetProbedKittyGraphicsForTest(&accepted)
	defer restore()
	cmd := ctrlClickTranscriptColumn(t, model, "/workspace/image.png")
	if cmd == nil {
		t.Fatal("image link did not produce an action")
	}
	runTeaCmd(t, model, cmd)
	if runtime.GOOS == "windows" {
		if len(*handoffs) != 1 || (*handoffs)[0].Action != codextui.TerminalFileOpenDefault {
			t.Fatalf("Windows image link should open with the default app: %#v", *handoffs)
		}
		if len(*requests) != 0 {
			t.Fatalf("Windows image link unexpectedly opened the reader: %#v", *requests)
		}
		return
	}
	if len(*handoffs) != 0 || len(*requests) != 1 {
		t.Fatalf("image preview should stay in the reader: handoffs=%#v requests=%#v", *handoffs, *requests)
	}
}

func TestTerminalFileLinksAllowSSHHostLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sessionCWD = "/workspace"
	model.State.CWD = "/workspace"
	model.threadSettingsConfirmed = true
	model.clipboardEnvironment = &codextui.ClipboardEnvironment{SSHSession: true}
	if !model.terminalFileLinksAvailable() {
		t.Fatal("SSH session suppressed a host-qualified terminal file link")
	}
}

func TestTerminalFileLinksWaitForFreshWorkspaceAfterThreadGapLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	model.sessionCWD = "/workspace"
	model.State.CWD = "/workspace"
	model.threadSettingsConfirmed = true
	model.resetThreadScopedState()
	if model.terminalFileLinksAvailable() {
		t.Fatal("terminal file links stayed enabled after a thread history gap")
	}
	model.State.ThreadID = "parent-a"
	model.applyThreadSettingsUpdated(ThreadSettingsUpdatedMsg{
		ThreadID: "parent-a",
		Settings: appserver.Settings{CWD: "/workspace"},
	})
	if !model.terminalFileLinksAvailable() {
		t.Fatal("terminal file links did not recover after fresh workspace metadata")
	}
}
