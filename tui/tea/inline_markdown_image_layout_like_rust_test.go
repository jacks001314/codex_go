package tea

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bubbletea "charm.land/bubbletea/v2"
	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/pets"
	"codex_go/tui/transcript_image"
	"codex_go/utils"
)

func TestInlineMarkdownImageReplacesLabelAtItsReplyPositionLikeRust(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "chart.png")
	state := codextui.NewState(nil)
	state.Messages = []codextui.Message{{
		Role: codextui.RoleAssistant,
		Text: "Before ![Build chart](chart.png) after.\n\n" +
			"![missing](missing.png) and ![remote](https://example.com/chart.png).",
	}}
	preview := &transcript_image.TranscriptImage{Columns: 8, Rows: 2}
	resolver := func(message codextui.Message, _ bool) *transcript_image.TranscriptImage {
		if message.ImagePath == path && message.ImageGenerated {
			return preview
		}
		return nil
	}

	content, _, plans, rows := renderTranscriptLayout(
		nil, state, false, 48, "", false, nil, cwd, false, resolver, false, false, "inline-markdown-image",
	)
	plain := utils.StripANSI(content)
	if strings.Contains(plain, "Build chart") {
		t.Fatalf("loaded image kept its painted label:\n%s", plain)
	}
	for _, fallback := range []string{"missing", "remote"} {
		if !strings.Contains(plain, fallback) {
			t.Errorf("fallback %q missing from painted rows:\n%s", fallback, plain)
		}
	}
	if len(plans) != 1 {
		t.Fatalf("plans = %#v, want one inline preview", plans)
	}
	plan := plans[0]
	if plan.image != preview || !plan.leftAligned || plan.leftInset != 2 || plan.rows != 2 {
		t.Fatalf("inline plan = %#v", plan)
	}
	if plan.contentRow <= 0 || plan.contentRow+plan.rows >= len(rows) {
		t.Fatalf("inline plan row = %d/%d inside %#v", plan.contentRow, len(rows), rows)
	}
	if before := utils.StripANSI(rows[plan.contentRow-1]); strings.TrimSpace(strings.TrimPrefix(before, "•")) != "Before" {
		t.Fatalf("row before image = %q", before)
	}
	if after := utils.StripANSI(rows[plan.contentRow+plan.rows]); strings.TrimSpace(after) != "after." {
		t.Fatalf("row after image = %q", after)
	}
}

func TestInlineMarkdownImageFileChangeInvalidatesTranscriptLayoutLikeRust(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "later.png")
	state := codextui.NewState(nil)
	state.Messages = []codextui.Message{{Role: codextui.RoleAssistant, Text: "![later](later.png)"}}
	resolver := func(message codextui.Message, _ bool) *transcript_image.TranscriptImage {
		if _, err := os.Stat(message.ImagePath); err != nil {
			return nil
		}
		return &transcript_image.TranscriptImage{Columns: 8, Rows: 1}
	}
	var cache transcriptMessageCache
	first, _, firstPlans, _ := renderTranscriptLayout(
		&cache, state, false, 40, "", false, nil, cwd, false, resolver, false, false, "inline-file-state",
	)
	if len(firstPlans) != 0 || !strings.Contains(utils.StripANSI(first), "later") {
		t.Fatalf("missing image fallback = %q plans %#v", utils.StripANSI(first), firstPlans)
	}
	writeTranscriptTestPNGFile(t, path, 16, 16)
	second, _, secondPlans, _ := renderTranscriptLayout(
		&cache, state, false, 40, "", false, nil, cwd, false, resolver, false, false, "inline-file-state",
	)
	if len(secondPlans) != 1 || strings.Contains(utils.StripANSI(second), "later") {
		t.Fatalf("created image layout = %q plans %#v", utils.StripANSI(second), secondPlans)
	}
}

func TestInlineMarkdownImageKeepsLabelWhenPreviewDoesNotFitLikeRust(t *testing.T) {
	cwd := t.TempDir()
	state := codextui.NewState(nil)
	state.Messages = []codextui.Message{{Role: codextui.RoleAssistant, Text: "![Build chart](chart.png)"}}
	resolver := func(message codextui.Message, _ bool) *transcript_image.TranscriptImage {
		if message.ImagePath == "" {
			return nil
		}
		return &transcript_image.TranscriptImage{Columns: 40, Rows: 2}
	}

	content, _, plans, _ := renderTranscriptLayout(
		nil, state, false, 20, "", false, nil, cwd, false, resolver, false, false, "inline-markdown-image-narrow",
	)
	if len(plans) != 0 {
		t.Fatalf("narrow layout planned previews: %#v", plans)
	}
	if plain := utils.StripANSI(content); !strings.Contains(plain, "Build chart") {
		t.Fatalf("narrow fallback lost label: %q", plain)
	}
}

func TestInlineMarkdownImagesReplaceMultipleAndMultilineLabelsLikeRust(t *testing.T) {
	cwd := t.TempDir()
	for _, name := range []string{"first.png", "second.png"} {
		writeTranscriptTestPNGFile(t, filepath.Join(cwd, name), 16, 16)
	}
	state := codextui.NewState(nil)
	state.Messages = []codextui.Message{{
		Role: codextui.RoleAssistant,
		Text: "![first](first.png)![](second.png)\n\nBefore ![two\nlines](second.png) after.",
	}}
	resolver := func(message codextui.Message, _ bool) *transcript_image.TranscriptImage {
		if message.ImagePath == "" {
			return nil
		}
		return &transcript_image.TranscriptImage{Columns: 4, Rows: 1}
	}

	content, _, plans, _ := renderTranscriptLayout(
		nil, state, false, 48, "", false, nil, cwd, false, resolver, false, false, "inline-multiple",
	)
	plain := utils.StripANSI(content)
	if len(plans) != 3 {
		t.Fatalf("plans = %#v, want three inline previews; content=%q", plans, plain)
	}
	for _, label := range []string{"first", "two", "lines"} {
		if strings.Contains(plain, label) {
			t.Errorf("loaded label fragment %q remained in %q", label, plain)
		}
	}
	if !strings.Contains(plain, "Before") || !strings.Contains(plain, "after.") {
		t.Fatalf("surrounding prose lost: %q", plain)
	}
}

func TestInlineMarkdownImageUsesTheModelImagePipelineLikeRust(t *testing.T) {
	cwd := t.TempDir()
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	path := filepath.Join(cwd, "chart.png")
	if err := os.WriteFile(path, png, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if _, err := transcript_image.LoadGenerated(path, 80, pets.ImageProtocolKitty, transcript_image.CellSize{}, false); err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	state := codextui.NewState(nil)
	state.Messages = []codextui.Message{{
		Role: codextui.RoleAssistant,
		Text: "Before ![Build chart](chart.png) after.\n\n![missing](missing.png)",
	}}
	model := NewModel(state, Options{
		Width:            80,
		Height:           24,
		LocalSession:     true,
		PetEnv:           map[string]string{"KITTY_WINDOW_ID": "1"},
		SessionPickerCWD: cwd,
	})
	events := make(chan bubbletea.Msg, 1)
	model.frames.attach(func(message bubbletea.Msg) { events <- message })
	model.viewString()

	plain := utils.StripANSI(model.transcriptContent())
	if strings.Contains(plain, "Before\n") && !strings.Contains(plain, "Build chart") {
		t.Fatalf("image decoded synchronously before the background result: %q", plain)
	}
	select {
	case message := <-events:
		model.Update(message)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the inline image decoder")
	}
	plain = utils.StripANSI(model.transcriptContent())
	if len(model.transcriptImagePlans) != 1 {
		t.Fatalf("plans = %#v, want one preview; content=%q", model.transcriptImagePlans, plain)
	}
	if strings.Contains(plain, "Build chart") || strings.Contains(plain, "chart.png") {
		t.Fatalf("loaded image kept its label: %q", plain)
	}
	for _, text := range []string{"Before", "after.", "missing"} {
		if !strings.Contains(plain, text) {
			t.Errorf("content missing %q: %q", text, plain)
		}
	}
}

func TestInlineMarkdownImagesLoadOnlyForVisibleRepliesLikeRust(t *testing.T) {
	cwd := t.TempDir()
	offscreen := filepath.Join(cwd, "offscreen.png")
	visible := filepath.Join(cwd, "visible.png")
	writeTranscriptTestPNGFile(t, offscreen, 8, 8)
	writeTranscriptTestPNGFile(t, visible, 8, 8)

	original := loadInlineMarkdownImage
	loaded := make(chan string, 2)
	loadInlineMarkdownImage = func(path string, _ int, _ pets.ImageProtocol, _ transcript_image.CellSize, _ bool) (*transcript_image.TranscriptImage, error) {
		loaded <- path
		return &transcript_image.TranscriptImage{Columns: 1, Rows: 1}, nil
	}
	defer func() { loadInlineMarkdownImage = original }()

	state := codextui.NewState(nil)
	model := NewModel(state, Options{
		Width:            80,
		Height:           12,
		LocalSession:     true,
		PetEnv:           map[string]string{"KITTY_WINDOW_ID": "1"},
		SessionPickerCWD: cwd,
	})
	events := make(chan bubbletea.Msg, 1)
	model.frames.attach(func(message bubbletea.Msg) { events <- message })
	state.AddHistoryMessage(codextui.Message{
		Role: codextui.RoleAssistant,
		Text: "![offscreen](offscreen.png)\n\n" + strings.Repeat("old line\n\n", 24),
	})
	state.AddHistoryMessage(codextui.Message{
		Role: codextui.RoleAssistant,
		Text: "Latest ![visible](visible.png) reply.",
	})
	model.activityFollow = true
	model.refreshTranscript()
	if !model.transcript.AtBottom() {
		t.Fatalf("transcript not at bottom: offset=%d max=%d height=%d lines=%d", model.transcript.YOffset, model.transcript.maxYOffset(), model.transcript.Height, len(model.transcript.lines))
	}
	model.viewString()

	select {
	case path := <-loaded:
		if path != visible {
			t.Fatalf("first decoded path = %q, want visible %q", path, visible)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the visible image decoder")
	}
	select {
	case path := <-loaded:
		t.Fatalf("decoded extra offscreen image %q", path)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestInlineMarkdownImageDoesNotLoadWhileReplyIsStreamingLikeRust(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "streaming.png")
	writeTranscriptTestPNGFile(t, path, 8, 8)

	original := loadInlineMarkdownImage
	loaded := make(chan string, 1)
	loadInlineMarkdownImage = func(path string, _ int, _ pets.ImageProtocol, _ transcript_image.CellSize, _ bool) (*transcript_image.TranscriptImage, error) {
		loaded <- path
		return &transcript_image.TranscriptImage{Columns: 1, Rows: 1}, nil
	}
	defer func() { loadInlineMarkdownImage = original }()

	state := codextui.NewState(nil)
	state.AddHistoryMessage(codextui.Message{
		Role:   codextui.RoleAssistant,
		ItemID: "streaming-reply",
		Text:   "![streaming](streaming.png)",
	})
	model := NewModel(state, Options{
		Width:            80,
		Height:           24,
		LocalSession:     true,
		PetEnv:           map[string]string{"KITTY_WINDOW_ID": "1"},
		SessionPickerCWD: cwd,
	})
	events := make(chan bubbletea.Msg, 1)
	model.frames.attach(func(message bubbletea.Msg) { events <- message })
	state.Status = "running"
	model.viewString()
	select {
	case path := <-loaded:
		t.Fatalf("decoded streaming image %q", path)
	case <-time.After(50 * time.Millisecond):
	}

	state.Status = "idle"
	model.viewString()
	select {
	case got := <-loaded:
		if got != path {
			t.Fatalf("decoded path = %q, want %q", got, path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the completed reply image")
	}
}

func TestInlineMarkdownImageLoadsAfterRealTurnCompletionLikeRust(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "completed.png")
	writeTranscriptTestPNGFile(t, path, 8, 8)

	original := loadInlineMarkdownImage
	loaded := make(chan string, 1)
	loadInlineMarkdownImage = func(path string, _ int, _ pets.ImageProtocol, _ transcript_image.CellSize, _ bool) (*transcript_image.TranscriptImage, error) {
		loaded <- path
		return &transcript_image.TranscriptImage{Columns: 1, Rows: 1}, nil
	}
	defer func() { loadInlineMarkdownImage = original }()

	model := NewModel(codextui.NewState(nil), Options{
		Width:            80,
		Height:           24,
		LocalSession:     true,
		PetEnv:           map[string]string{"KITTY_WINDOW_ID": "1"},
		SessionPickerCWD: cwd,
	})
	events := make(chan bubbletea.Msg, 1)
	model.frames.attach(func(message bubbletea.Msg) { events <- message })
	model.Update(ThreadEventMsg{Event: protocol.TurnStartedWithID("turn-image")})
	text := "Before ![completed](completed.png) after."
	model.Update(ThreadEventMsg{Event: protocol.AgentMessageDelta("reply-image", text)})
	model.viewString()
	select {
	case got := <-loaded:
		t.Fatalf("decoded streaming image %q", got)
	case <-time.After(50 * time.Millisecond):
	}

	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(
		protocol.AgentMessageItemWithPhase("reply-image", text, messagePhaseFinalAnswer),
	)})
	if got := model.Transcript.activeAssistantDeltaItemID; got != "reply-image" {
		t.Fatalf("active stream after item completion = %q, want reply-image until the turn ends", got)
	}
	model.Update(ThreadEventMsg{Event: protocol.TurnCompletedWithID(protocol.Usage{}, "turn-image")})
	model.viewString()
	if got := model.Transcript.activeAssistantDeltaItemID; got != "" {
		t.Fatalf("active stream after turn completion = %q, want closed", got)
	}
	select {
	case got := <-loaded:
		if got != path {
			t.Fatalf("decoded path = %q, want %q", got, path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the completed reply image")
	}
}
