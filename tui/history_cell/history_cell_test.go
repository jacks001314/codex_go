package historycell

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"codex_go/tui"
	"codex_go/utils"
)

func TestBaseCellsDisplayRawAndHyperlinks(t *testing.T) {
	plain := NewPlainHistoryCell([]string{"one", "two"})
	if got := strings.Join(plain.DisplayLines(10), "|"); got != "one|two" {
		t.Fatalf("plain display = %q", got)
	}
	if got := strings.Join(plain.RawLines(), "|"); got != "one|two" {
		t.Fatalf("plain raw = %q", got)
	}

	wrapped := NewPrefixedWrappedHistoryCell("hello world from codex", "> ", "  ")
	lines := wrapped.DisplayLines(12)
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "> ") {
		t.Fatalf("wrapped lines = %#v", lines)
	}

	web := NewWebHyperlinkHistoryCell([]string{"see https://example.com/a."})
	links := web.DisplayHyperlinkLines(80)
	if len(links) != 1 || len(links[0].Links) != 1 || links[0].Links[0].Destination != "https://example.com/a" {
		t.Fatalf("hyperlinks = %#v", links)
	}

	composite := NewCompositeHistoryCell([]HistoryCell{
		NewPlainHistoryCell([]string{"a"}),
		NewPlainHistoryCell([]string{"b"}),
	})
	if got := strings.Join(composite.DisplayLines(80), "|"); got != "a||b" {
		t.Fatalf("composite display = %q", got)
	}
	if got := strings.Join(composite.RawLines(), "|"); got != "a||b" {
		t.Fatalf("composite raw = %q", got)
	}
}

// TestUserMessagePresentationLikeRust mirrors Rust #57291: typed prompts use
// the default plain presentation, while a spoken prompt keeps the red marker
// and drops the whitespace the marker already supplies.
func TestUserMessagePresentationLikeRust(t *testing.T) {
	plain := NewUserPrompt("hello", nil, nil, nil)
	if plain.IsSpoken() || plain.Presentation != UserMessagePresentationPlain {
		t.Fatalf("new user prompt presentation = %v", plain.Presentation)
	}
	plainLines := plain.DisplayLines(40)
	if !strings.Contains(strings.Join(plainLines, "\n"), ansiUserMessagePrefix) {
		t.Fatalf("plain prompt marker = %#v", plainLines)
	}

	spoken := NewSpokenUserPrompt("  hello")
	if !spoken.IsSpoken() || spoken.Presentation != UserMessagePresentationSpoken {
		t.Fatalf("spoken prompt presentation = %v", spoken.Presentation)
	}
	spokenLines := spoken.DisplayLines(40)
	if !strings.Contains(strings.Join(spokenLines, "\n"), ansiUserMessageSpoken) {
		t.Fatalf("spoken prompt marker = %#v", spokenLines)
	}
	visible := utils.StripANSI(strings.Join(spokenLines, "\n"))
	if !strings.Contains(visible, "\u203a hello") || strings.Contains(visible, "\u203a   hello") {
		t.Fatalf("spoken prompt whitespace handling = %q", visible)
	}
}

// TestAsyncQuestionReplyCellMarkdownLikeRust mirrors Rust #57292: the repeated
// question becomes a two-row `↪ Re:` caption while the answer keeps Markdown
// styling and hyperlinks.
func TestAsyncQuestionReplyCellMarkdownLikeRust(t *testing.T) {
	cell := NewAsyncQuestionReplyCell([]tui.AsyncQuestionReply{{
		QuestionItemID: "question-1",
		Question:       "*Which* database?",
		Answer:         "Use **Postgres**.\n\nSee [the guide](https://example.com/docs).",
	}}, "", "")
	lines := cell.DisplayLines(48)
	joined := strings.Join(lines, "\n")
	plain := utils.StripANSI(joined)
	if !strings.Contains(plain, "\u21aa Re: Which database?") {
		t.Fatalf("caption missing:\n%s", plain)
	}
	if !strings.Contains(joined, "\x1b[3m") || !strings.Contains(joined, "\x1b[1m") {
		t.Fatalf("answer lost Markdown styling:\n%q", joined)
	}
	if !strings.Contains(joined, "\x1b]8;;https://example.com/docs\x07") {
		t.Fatalf("answer lost its hyperlink:\n%q", joined)
	}
	if raw := strings.Join(cell.RawLines(), "\n"); !strings.Contains(raw, "> *Which* database?") {
		t.Fatalf("raw copy text = %q", raw)
	}
}

// TestAsyncQuestionReplyCaptionClippedLikeRust keeps only two question rows and
// marks the overflow with an ellipsis; the answer stays complete.
func TestAsyncQuestionReplyCaptionClippedLikeRust(t *testing.T) {
	question := strings.Repeat("very long question ", 8)
	answer := strings.Repeat("answer line\n", 12)
	cell := NewAsyncQuestionReplyCell([]tui.AsyncQuestionReply{{Question: question, Answer: answer}}, "", "")
	lines := cell.DisplayLines(40)
	plain := utils.StripANSI(strings.Join(lines, "\n"))
	if strings.Count(plain, "Re:") != 1 {
		t.Fatalf("caption prefix count = %d", strings.Count(plain, "Re:"))
	}
	if !strings.Contains(plain, "\u2026") {
		t.Fatalf("overflowing caption is missing its ellipsis:\n%s", plain)
	}
	if strings.Count(plain, "answer line") != 12 {
		t.Fatalf("answer was not kept complete:\n%s", plain)
	}
}

func TestRawLinesFromSourceMatchesRustTranscriptSemantics(t *testing.T) {
	if got := strings.Join(rawLinesFromSource("alpha\n\nbeta\n"), "|"); got != "alpha||beta" {
		t.Fatalf("explicit blank lines = %q", got)
	}
	if got := strings.Join(rawLinesFromSource("alpha\n\n"), "|"); got != "alpha|" {
		t.Fatalf("trailing blank without trailing newline = %q", got)
	}
	if got := rawLinesFromSource(""); len(got) != 0 {
		t.Fatalf("empty source raw lines = %#v", got)
	}
}

func TestUserAndAgentMessageCells(t *testing.T) {
	restoreColors := tui.SetDefaultTerminalColorsForTest(&tui.DefaultColors{
		FG: tui.RGBColor{R: 229, G: 229, B: 229},
		BG: tui.RGBColor{},
	})
	defer restoreColors()
	restoreLevel := tui.SetStdoutColorLevelForTest(tui.ColorANSI256)
	defer restoreLevel()
	user := NewUserPrompt("hello\nworld\n", nil, nil, []string{"https://example.com/image.png", "https://example.com/2.png"})
	display := user.DisplayLines(40)
	joined := strings.Join(display, "\n")
	clean := utils.StripANSI(joined)
	for _, want := range []string{"[image]", "[image 2]", "› hello", "  world"} {
		if !strings.Contains(clean, want) {
			t.Fatalf("user display missing %q:\n%s", want, joined)
		}
	}
	if !strings.Contains(joined, "\x1b[48;5;235m") {
		t.Fatalf("user display should use the Rust-style shaded background:\n%q", joined)
	}
	for _, line := range display {
		if got := tui.DisplayWidth(utils.StripANSI(line)); got != 40 {
			t.Fatalf("user line width = %d, want 40: %q", got, line)
		}
	}
	raw := strings.Join(user.RawLines(), "\n")
	if !strings.Contains(raw, "hello\nworld") || !strings.Contains(raw, "[image 2]") {
		t.Fatalf("user raw = %q", raw)
	}

	agent := NewAgentMessageCell([]string{"assistant says hello", "second line"}, true)
	agentDisplay := strings.Join(agent.DisplayLines(16), "\n")
	if !strings.Contains(agentDisplay, "• assistant") || !strings.Contains(agentDisplay, "  second line") {
		t.Fatalf("agent display:\n%s", agentDisplay)
	}
	if got := strings.Join(agent.RawLines(), "|"); got != "assistant says hello|second line" {
		t.Fatalf("agent raw = %q", got)
	}

	reasoning := NewReasoningSummaryCell("thinking through files", false)
	if got := strings.Join(reasoning.DisplayLines(12), "\n"); !strings.Contains(got, "• thinking") {
		t.Fatalf("reasoning display = %q", got)
	}
	transcriptOnly := NewReasoningSummaryCell("hidden", true)
	if len(transcriptOnly.DisplayLines(80)) != 0 || len(transcriptOnly.RawLines()) != 0 {
		t.Fatalf("transcript only reasoning leaked display/raw")
	}
	titleOnly := NewReasoningSummaryCell("**Confirming backend JSONL source**", false)
	if got := strings.Join(titleOnly.DisplayLines(80), "\n"); !strings.Contains(got, "Confirming backend JSONL source") {
		t.Fatalf("title-only reasoning hidden: %q", got)
	}
}

func TestPlanCells(t *testing.T) {
	cell := NewPlanUpdate("Need to update TUI.", []PlanItemArg{
		{Step: "scan Rust modules", Status: StepCompleted},
		{Step: "port cells", Status: StepInProgress},
		{Step: "write snapshots", Status: StepPending},
	})
	display := strings.Join(cell.DisplayLines(40), "\n")
	for _, want := range []string{"Updated Plan", "✓ scan Rust modules", "▶ port cells", "□ write snapshots"} {
		if !strings.Contains(display, want) {
			t.Fatalf("plan display missing %q:\n%s", want, display)
		}
	}
	raw := strings.Join(cell.RawLines(), "\n")
	for _, want := range []string{"Completed: scan Rust modules", "InProgress: port cells", "Pending: write snapshots"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("plan raw missing %q:\n%s", want, raw)
		}
	}

	empty := NewPlanUpdate("", nil)
	if got := strings.Join(empty.DisplayLines(40), "\n"); !strings.Contains(got, "(no steps provided)") {
		t.Fatalf("empty plan display = %q", got)
	}

	proposed := NewProposedPlan("- one\n- two")
	proposedDisplay := strings.Join(proposed.DisplayLines(40), "\n")
	if !strings.Contains(proposedDisplay, "Proposed Plan") || !strings.Contains(proposedDisplay, "- one") {
		t.Fatalf("proposed display:\n%s", proposedDisplay)
	}
	if got := strings.Join(proposed.RawLines(), "|"); got != "- one|- two" {
		t.Fatalf("proposed raw = %q", got)
	}
}

func TestHookHistoryCells(t *testing.T) {
	running := NewRunningHookRun("preToolUse", "checking command")
	if got := strings.Join(running.DisplayLines(80), "\n"); !strings.Contains(got, "• Running PreToolUse hook: checking command") {
		t.Fatalf("running hook display:\n%s", got)
	}
	if got := strings.Join(running.RawLines(), "|"); got != "Running PreToolUse hook: checking command" {
		t.Fatalf("running hook raw = %q", got)
	}

	completed := NewHookRun("postToolUse", "failed", "", []HookOutputEntry{
		{Kind: HookOutputWarning, Text: "Heads up from the hook"},
		{Kind: HookOutputContext, Text: "Remember the startup checklist."},
		{Kind: HookOutputError, Text: "hook exited with code 7"},
	})
	display := strings.Join(completed.DisplayLines(80), "\n")
	for _, want := range []string{
		"• PostToolUse hook (failed)",
		"warning: Heads up from the hook",
		"hook context: Remember the startup checklist.",
		"error: hook exited with code 7",
	} {
		if !strings.Contains(display, want) {
			t.Fatalf("completed hook display missing %q:\n%s", want, display)
		}
	}
	raw := strings.Join(completed.RawLines(), "\n")
	if !strings.Contains(raw, "PostToolUse hook (failed)") || !strings.Contains(raw, "error: hook exited with code 7") {
		t.Fatalf("completed hook raw:\n%s", raw)
	}
}

func TestApprovalHistoryCells(t *testing.T) {
	approved := NewApprovalDecisionCell(NewCommandApprovalSubject([]string{"/bin/bash", "-lc", "go test ./...\nsecond"}), ReviewApprovedForSession, ApprovalActorUser)
	display := strings.Join(approved.DisplayLines(80), "\n")
	for _, want := range []string{"✔ You approved codex to run go test ./... ... every time this session"} {
		if !strings.Contains(display, want) {
			t.Fatalf("approval display missing %q:\n%s", want, display)
		}
	}

	quoted := NewApprovalDecisionCell(NewCommandApprovalSubject([]string{"foo", "bar baz", "weird&stuff"}), ReviewApproved, ApprovalActorUser)
	if got := strings.Join(quoted.RawLines(), "\n"); !strings.Contains(got, "You approved codex to run foo 'bar baz' 'weird&stuff' this time") {
		t.Fatalf("quoted command raw:\n%s", got)
	}

	fish := NewApprovalDecisionCell(NewCommandApprovalSubject([]string{"fish", "-lc", "echo hello"}), ReviewApproved, ApprovalActorUser)
	if got := strings.Join(fish.RawLines(), "\n"); !strings.Contains(got, "You approved codex to run fish -lc 'echo hello' this time") {
		t.Fatalf("fish command should not be stripped like Rust:\n%s", got)
	}

	powershell := NewApprovalDecisionCell(NewCommandApprovalSubject([]string{"pwsh", "-NoProfile", "-Command", "Get-ChildItem"}), ReviewApproved, ApprovalActorUser)
	if got := strings.Join(powershell.RawLines(), "\n"); !strings.Contains(got, "You approved codex to run Get-ChildItem this time") {
		t.Fatalf("powershell command raw:\n%s", got)
	}

	emptyExecpolicyPrefix := NewApprovalDecisionCell(NewCommandApprovalSubject(nil), ReviewApprovedExecpolicyAmendment, ApprovalActorUser)
	if got := strings.Join(emptyExecpolicyPrefix.RawLines(), "\n"); got != "You approved codex to always run commands that start with " {
		t.Fatalf("empty execpolicy prefix raw = %q", got)
	}

	longGraphemeCommand := strings.Repeat("e\u0301", 90)
	longGrapheme := NewApprovalDecisionCell(NewCommandApprovalSubject([]string{"bash", "-lc", longGraphemeCommand}), ReviewApproved, ApprovalActorUser)
	wantLong := "You approved codex to run " + strings.Repeat("e\u0301", 77) + "... this time"
	if got := strings.Join(longGrapheme.RawLines(), "\n"); !strings.Contains(got, wantLong) {
		t.Fatalf("long grapheme command raw:\n%s\nwant contains:\n%s", got, wantLong)
	}

	denied := NewApprovalDecisionCell(NewNetworkApprovalSubject("api.example.com"), ReviewDenied, ApprovalActorUser)
	if got := strings.Join(denied.DisplayLines(80), "\n"); !strings.Contains(got, "✗ You did not approve codex network access to api.example.com") {
		t.Fatalf("network denial display:\n%s", got)
	}

	allowPolicy := NewApprovalDecisionCell(NewNetworkPolicyApprovalSubject("api.example.com", NetworkPolicyRuleAllow), ReviewNetworkPolicyAmendment, ApprovalActorUser)
	if got := strings.Join(allowPolicy.RawLines(), "\n"); got != "You persisted Codex network access to api.example.com" {
		t.Fatalf("network policy allow raw = %q", got)
	}
	denyPolicy := NewApprovalDecisionCell(NewNetworkPolicyApprovalSubject("api.example.com", NetworkPolicyRuleDeny), ReviewNetworkPolicyAmendment, ApprovalActorUser)
	if got := strings.Join(denyPolicy.DisplayLines(120), "\n"); !strings.Contains(got, "✗ You denied codex network access to api.example.com and saved that rule") {
		t.Fatalf("network policy deny display:\n%s", got)
	}

	patch := NewGuardianDeniedPatchRequest([]string{"a.go", "b.go"})
	if got := strings.Join(patch.RawLines(), "|"); got != "Request denied for codex to apply a patch touching 2 files" {
		t.Fatalf("patch raw = %q", got)
	}

	patchWithWhitespace := NewGuardianDeniedPatchRequest([]string{"  a.go  "})
	if got := strings.Join(patchWithWhitespace.RawLines(), "|"); got != "Request denied for codex to apply a patch touching   a.go  " {
		t.Fatalf("patch whitespace raw = %q", got)
	}
	manyFiles := make([]string, 1000)
	manyPatch := NewGuardianTimedOutPatchRequest(manyFiles)
	if got := strings.Join(manyPatch.RawLines(), "|"); got != "Review timed out before codex could apply a patch touching 1000 files" {
		t.Fatalf("many patch raw = %q", got)
	}

	deniedAction := NewGuardianDeniedActionRequest("  run check  ")
	if got := strings.Join(deniedAction.RawLines(), "|"); got != "Request denied for   run check  " {
		t.Fatalf("guardian denied action raw = %q", got)
	}
	status := NewReviewStatusLine("  still reviewing  ")
	if got := strings.Join(status.RawLines(), "|"); got != "  still reviewing  " {
		t.Fatalf("review status raw = %q", got)
	}
}

func TestRequestUserInputHistoryCell(t *testing.T) {
	cell := NewRequestUserInputResult([]RequestUserInputQuestion{
		{ID: "scope", Question: "Where should this apply?", Options: []string{"Plan", "All"}},
		{ID: "secret", Question: "Enter token", IsSecret: true},
		{ID: "missing", Question: "Anything else?"},
	}, map[string]RequestUserInputAnswer{
		"scope":  {Answers: []string{"All", "user_note: include tests"}},
		"secret": {Answers: []string{"sk-test"}},
	}, true)
	display := strings.Join(cell.DisplayLines(80), "\n")
	for _, want := range []string{
		"• Questions 2/3 answered (interrupted)",
		"  • Where should this apply?",
		"    answer: All",
		"    note: include tests",
		"    answer: ••••••",
		"  • Anything else? (unanswered)",
		"interrupted with 1 unanswered",
	} {
		if !strings.Contains(display, want) {
			t.Fatalf("request_user_input display missing %q:\n%s", want, display)
		}
	}
	raw := strings.Join(cell.RawLines(), "\n")
	for _, want := range []string{"Questions 2/3 answered", "answer: ******", "note: include tests", "(unanswered)"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("request_user_input raw missing %q:\n%s", want, raw)
		}
	}
}

func TestSplitRequestUserInputAnswerPreservesRustWhitespace(t *testing.T) {
	options, note := splitRequestUserInputAnswer(RequestUserInputAnswer{
		Answers: []string{"  All  ", "", "user_note:   keep spacing  "},
	})
	if len(options) != 2 || options[0] != "  All  " || options[1] != "" {
		t.Fatalf("options = %#v", options)
	}
	if note != "  keep spacing  " {
		t.Fatalf("note = %q", note)
	}
}

func TestNoticeHistoryCells(t *testing.T) {
	warning := NewWarningEvent("Careful with this command")
	if got := strings.Join(warning.DisplayLines(80), "\n"); !strings.Contains(got, "⚠ Careful with this command") {
		t.Fatalf("warning display:\n%s", got)
	}

	info := NewInfoEvent("Background task finished", "open /ps")
	if got := strings.Join(info.DisplayLines(80), "\n"); got != "• Background task finished open /ps" {
		t.Fatalf("info display = %q", got)
	}
	info = NewInfoEvent("  Background task finished  ", " open /ps ")
	if got := strings.Join(info.DisplayLines(80), "\n"); got != "•   Background task finished    open /ps " {
		t.Fatalf("info whitespace display = %q", got)
	}
	err := NewErrorEvent(" launch failed ")
	if got := strings.Join(err.DisplayLines(80), "\n"); got != "■  launch failed " {
		t.Fatalf("error whitespace display = %q", got)
	}

	safety := NewSafetyAccessBlockEvent()
	safetyDisplay := strings.Join(safety.DisplayLines(80), "\n")
	if !strings.Contains(safetyDisplay, SafetyAccessBlockTitle) || !strings.Contains(safetyDisplay, "Trusted Access: https://chatgpt.com/r/b749fb02595e04c3007a54375f3f4374") {
		t.Fatalf("safety display:\n%s", safetyDisplay)
	}
	if got := strings.Join(safety.RawLines(), "\n"); !strings.Contains(got, "Eligible researchers can apply for Trusted Access") {
		t.Fatalf("safety raw:\n%s", got)
	}
	cyber := NewCyberPolicyErrorEvent(tui.DaybreakNoticeApply)
	if got := strings.Join(cyber.RawLines(), "\n"); !strings.Contains(got, "you\u2019re doing authorized security work") || !strings.Contains(got, "https://chatgpt.com/admin/status-and-access") {
		t.Fatalf("cyber raw:\n%s", got)
	}

	deprecation := NewDeprecationNotice("Old flag is deprecated", "Use --new instead.")
	if got := strings.Join(deprecation.RawLines(), "|"); got != "Old flag is deprecated|Use --new instead." {
		t.Fatalf("deprecation raw = %q", got)
	}
	deprecation = NewDeprecationNotice("  Old flag is deprecated  ", "  Use --new instead.  ")
	if got := strings.Join(deprecation.RawLines(), "|"); got != "  Old flag is deprecated  |  Use --new instead.  " {
		t.Fatalf("deprecation whitespace raw = %q", got)
	}
	longSummary := NewDeprecationNotice("abcdef ghijkl", "")
	if got := strings.Join(longSummary.DisplayLines(8), "\n"); got != "⚠ abcdef ghijkl" {
		t.Fatalf("deprecation summary should not wrap like Rust = %q", got)
	}
}

func TestFinalMessageSeparatorHistoryCell(t *testing.T) {
	elapsed := int64(125)
	cell := NewFinalMessageSeparator(&elapsed, &RuntimeMetricsSummary{
		ToolCalls:                    RuntimeMetricCountDuration{Count: 2, DurationMS: 1250},
		APICalls:                     RuntimeMetricCountDuration{Count: 1, DurationMS: 900},
		ResponsesAPIOverheadMS:       150,
		ResponsesAPIEngineIAPITTFTMS: 70,
	})
	display := strings.Join(cell.DisplayLines(220), "\n")
	for _, want := range []string{"Worked for 2m 5s", "Local tools: 2 calls (1.2s)", "Inference: 1 call (900ms)", "TTFT: 70ms (iapi)"} {
		if !strings.Contains(display, want) {
			t.Fatalf("separator display missing %q:\n%s", want, display)
		}
	}
	raw := strings.Join(cell.RawLines(), "\n")
	if !strings.Contains(raw, "Responses API overhead: 150ms") {
		t.Fatalf("separator raw:\n%s", raw)
	}

	empty := NewFinalMessageSeparator(nil, nil)
	if got := empty.DisplayLines(8); len(got) != 0 {
		t.Fatalf("empty separator displayed %#v, want no rows", got)
	}
	if raw := empty.RawLines(); len(raw) != 0 {
		t.Fatalf("empty separator raw = %#v", raw)
	}
}

func TestFinalMessageSeparatorCompletionTimestampLikeRust(t *testing.T) {
	today := time.Date(2026, 9, 12, 0, 0, 0, 0, time.Local)
	cases := []struct {
		name        string
		completedAt time.Time
		want        string
	}{
		{
			name:        "same day uses twelve hour clock",
			completedAt: time.Date(2026, 9, 12, 14, 32, 0, 0, time.Local),
			want:        "2:32 PM",
		},
		{
			name:        "other day adds the date",
			completedAt: time.Date(2026, 9, 10, 9, 5, 0, 0, time.Local),
			want:        "Sep 10 at 9:05 AM",
		},
		{
			name:        "other year adds the year",
			completedAt: time.Date(2025, 12, 31, 23, 5, 0, 0, time.Local),
			want:        "Dec 31, 2025 at 11:05 PM",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cell := NewFinalMessageSeparator(nil, nil).WithCompletedAt(tc.completedAt).WithClockFormat(tui.ClockFormatTwelveHour)
			cell.DisplayDate = today
			lines := cell.DisplayLines(80)
			if len(lines) != 1 || !strings.Contains(lines[0], tc.want) {
				t.Fatalf("display = %#v, want %q", lines, tc.want)
			}
			// Short turns still show their timestamp without a duration.
			if strings.Contains(lines[0], "Worked for") {
				t.Fatalf("short completion showed a duration: %#v", lines)
			}
			// The raw line (copy/export path) is unindented and unwrapped.
			if raw := strings.Join(cell.RawLines(), "\n"); !strings.Contains(raw, tc.want) || strings.HasPrefix(raw, "  ") {
				t.Fatalf("raw = %q, want %q", raw, tc.want)
			}
		})
	}
}

func TestFinalMessageSeparatorWrapsMetadataOnNarrowTerminals(t *testing.T) {
	elapsed := int64(3700)
	cell := NewFinalMessageSeparator(&elapsed, &RuntimeMetricsSummary{
		ToolCalls: RuntimeMetricCountDuration{Count: 3, DurationMS: 4200},
	})
	cell.DisplayDate = time.Date(2026, 9, 12, 0, 0, 0, 0, time.Local)
	cell = cell.WithCompletedAt(time.Date(2026, 9, 12, 14, 32, 0, 0, time.Local)).WithClockFormat(tui.ClockFormatTwelveHour)

	lines := cell.DisplayLines(28)
	if len(lines) < 2 {
		t.Fatalf("narrow separator did not wrap: %#v", lines)
	}
	combined := strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
	for _, want := range []string{"Worked for 1h 1m 40s", "2:32 PM", "Local tools: 3 calls (4.2s)"} {
		if !strings.Contains(combined, want) {
			t.Fatalf("wrapped separator missing %q: %#v", want, lines)
		}
	}
	for _, line := range lines {
		if len([]rune(line)) > 28 {
			t.Fatalf("separator line exceeds width: %q", line)
		}
		if !strings.HasPrefix(line, "  ") {
			t.Fatalf("separator line missing indent: %q", line)
		}
	}
}

func TestMCPHistoryCells(t *testing.T) {
	active := NewActiveMcpToolCall("call-1", McpInvocation{Server: "docs", Tool: "lookup", Arguments: `{"q":"rust"}`})
	if got := strings.Join(active.DisplayLines(80), "\n"); !strings.Contains(got, `Calling docs.lookup({"q":"rust"})`) {
		t.Fatalf("active mcp display:\n%s", got)
	}
	if got := active.DisplayLines(22); len(got) < 2 || got[0] != "\u2022 Calling" || !strings.HasPrefix(got[1], "  \u2514 docs.lookup(") {
		t.Fatalf("narrow active MCP call should use Rust's tree layout: %#v", got)
	}

	completed := NewMcpToolCall("call-1", McpInvocation{Server: "docs", Tool: "lookup"}, McpToolResult{Content: []string{"first line\nsecond line"}})
	if got := strings.Join(completed.DisplayLines(80), "\n"); !strings.Contains(got, "Called docs.lookup()") || !strings.Contains(got, "└ first line") {
		t.Fatalf("completed mcp display:\n%s", got)
	}

	failed := NewActiveMcpToolCall("call-2", McpInvocation{Server: "docs", Tool: "bad"})
	failed.MarkFailed("interrupted")
	if got := strings.Join(failed.RawLines(), "|"); !strings.Contains(got, "Error: interrupted") {
		t.Fatalf("failed mcp raw = %q", got)
	}

	// Rust #38044: node_repl.js calls render compactly in history (title +
	// meaningful output), and in full in transcript/raw mode.
	nodeREPL := NewMcpToolCall("call-3", McpInvocation{
		Server:    "node_repl",
		Tool:      "js",
		Arguments: `{"title":"  compute sum  ","code":"1+2"}`,
	}, McpToolResult{Content: []string{"Script completed\nOutput:\n3\n"}})
	display := strings.Join(nodeREPL.DisplayLines(80), "\n")
	if !strings.Contains(display, "compute sum") || strings.Contains(display, "node_repl.js(") {
		t.Fatalf("node_repl compact display should use the title:\n%s", display)
	}
	if !strings.Contains(display, "3") || strings.Contains(display, "Script completed") {
		t.Fatalf("node_repl compact display should show meaningful output only:\n%s", display)
	}
	transcript := strings.Join(nodeREPL.TranscriptLines(80), "\n")
	if !strings.Contains(transcript, "node_repl.js(") || !strings.Contains(transcript, "Script completed") || !strings.Contains(transcript, "Output:") || !strings.Contains(transcript, "3") {
		t.Fatalf("node_repl transcript should keep the full invocation and output:\n%s", transcript)
	}
	raw := strings.Join(nodeREPL.RawLines(), "|")
	if !strings.Contains(raw, "node_repl.js(") || !strings.Contains(raw, "Script completed") {
		t.Fatalf("node_repl raw should keep the full invocation and output:\n%s", raw)
	}
	// Structured zero-exit output JSON is shown as its output field.
	structured := NewMcpToolCall("call-4", McpInvocation{
		Server: "node_repl",
		Tool:   "js",
	}, McpToolResult{Content: []string{`{"exit_code":0,"output":"42"}`}})
	if got := strings.Join(structured.DisplayLines(80), "\n"); !strings.Contains(got, "42") {
		t.Fatalf("node_repl structured output display:\n%s", got)
	}

	empty := EmptyMCPOutput()
	if got := strings.Join(empty.DisplayLines(80), "\n"); !strings.Contains(got, "No MCP servers configured") || !strings.Contains(got, "https://developers.openai.com/codex/mcp") {
		t.Fatalf("empty mcp display:\n%s", got)
	}

	inventory := NewMCPToolsOutputFromStatuses([]McpServerStatus{
		{
			Name:  "docs",
			Auth:  "OAuth",
			Tools: []string{"search", "read"},
			Resources: []McpResource{
				{Name: "guide", URI: "file://guide"},
			},
			ResourceTemplates: []McpResourceTemplate{
				{Name: "topic", URITemplate: "docs://{topic}"},
			},
		},
	}, true)
	if got := strings.Join(inventory.DisplayLines(80), "\n"); !strings.Contains(got, "• Tools: read, search") || !strings.Contains(got, "Resources: guide (file://guide)") {
		t.Fatalf("inventory display:\n%s", got)
	}
	ordered := NewMCPToolsOutputFromStatuses([]McpServerStatus{
		{
			Name:  "docs",
			Auth:  "OAuth",
			Tools: []string{"zeta", "alpha"},
			Resources: []McpResource{
				{Name: "z-resource", URI: "file://z"},
				{Name: "a-resource", URI: "file://a"},
			},
			ResourceTemplates: []McpResourceTemplate{
				{Name: "z-template", URITemplate: "docs://z/{id}"},
				{Name: "a-template", URITemplate: "docs://a/{id}"},
			},
		},
	}, true)
	orderedDisplay := strings.Join(ordered.DisplayLines(120), "\n")
	if !strings.Contains(orderedDisplay, "• Tools: alpha, zeta") {
		t.Fatalf("tools should stay sorted like Rust:\n%s", orderedDisplay)
	}
	if !strings.Contains(orderedDisplay, "Resources: z-resource (file://z), a-resource (file://a)") {
		t.Fatalf("resources should preserve app-server order like Rust:\n%s", orderedDisplay)
	}
	if !strings.Contains(orderedDisplay, "Resource templates: z-template (docs://z/{id}), a-template (docs://a/{id})") {
		t.Fatalf("resource templates should preserve app-server order like Rust:\n%s", orderedDisplay)
	}

	wrapped := NewMCPToolsOutputFromStatuses([]McpServerStatus{{
		Name:          "many-tools",
		RuntimeStatus: "connected",
		Auth:          "Unsupported",
		Tools:         []string{"gamma_tool", "alpha_tool", "beta_tool"},
	}}, true)
	wrappedLines := wrapped.DisplayLines(40)
	foundContinuation := false
	for _, line := range wrappedLines {
		if len([]rune(line)) > 40 {
			t.Fatalf("inventory line exceeds width 40: %q", line)
		}
		if strings.HasPrefix(line, strings.Repeat(" ", len([]rune("    \u2022 Tools: ")))) && strings.Contains(line, "gamma_tool") {
			foundContinuation = true
		}
	}
	if !foundContinuation {
		t.Fatalf("many tools should wrap with an aligned continuation:\n%s", strings.Join(wrappedLines, "\n"))
	}

	compact := NewMCPToolsOutputFromStatuses([]McpServerStatus{
		{Name: "docs", RuntimeStatus: "connected", Auth: "OAuth", Tools: []string{"search", "read"}},
		{Name: "auth", RuntimeStatus: "authenticationRequired", Auth: "OAuth"},
		{Name: "unknown", Auth: "OAuth"},
	}, false)
	compactDisplay := strings.Join(compact.DisplayLines(120), "\n")
	for _, want := range []string{
		"docs: connected (2 tools)",
		"auth: authentication required (0 tools)",
		"unknown: unknown (0 tools)",
		"Use /mcp verbose for tools and resources.",
	} {
		if !strings.Contains(compactDisplay, want) {
			t.Fatalf("compact mcp display missing %q:\n%s", want, compactDisplay)
		}
	}
}

func TestPatchSearchAndSessionHistoryCells(t *testing.T) {
	patch := NewPatchEvent(map[string]tui.FileChange{
		`D:\repo\a.go`: tui.NewAddFileChange("package main\n"),
	}, `D:\repo`)
	patchDisplay := strings.Join(patch.DisplayLines(80), "\n")
	strippedPatch := utils.StripANSI(patchDisplay)
	if !strings.Contains(strippedPatch, "Added a.go (+1 -0)") || !strings.Contains(strippedPatch, "package main") {
		t.Fatalf("patch display:\n%s", patchDisplay)
	}

	failure := NewPatchApplyFailure("bad patch\n")
	if got := strings.Join(failure.DisplayLines(80), "\n"); !strings.Contains(got, "✘ Failed to apply patch") || !strings.Contains(got, "| bad patch") {
		t.Fatalf("patch failure display:\n%s", got)
	}

	longFailureLines := make([]string, 20)
	for i := range longFailureLines {
		longFailureLines[i] = fmt.Sprintf("failure line %02d", i+1)
	}
	longFailure := NewPatchApplyFailure(strings.Join(longFailureLines, "\n"))
	longDisplay := longFailure.DisplayLines(80)
	if len(longDisplay) != 12 {
		t.Fatalf("long patch failure line count = %d, want heading + 5 head + hint + 5 tail: %#v", len(longDisplay), longDisplay)
	}
	joinedLongDisplay := strings.Join(longDisplay, "\n")
	for _, want := range []string{"failure line 01", "… +10 lines (ctrl+t to view transcript)", "failure line 20"} {
		if !strings.Contains(joinedLongDisplay, want) {
			t.Fatalf("long patch failure missing %q:\n%s", want, joinedLongDisplay)
		}
	}

	image := NewImageGenerationCall("img-1", "completed", "a red cube", `D:\repo\out.png`)
	if got := strings.Join(image.DisplayLines(80), "\n"); !strings.Contains(got, "Generated Image") || !strings.Contains(got, "Saved to:") {
		t.Fatalf("image generation display:\n%s", got)
	}

	search := NewWebSearchCall("search-1", "", WebSearchAction{Kind: WebSearchActionFindInPage, URL: "https://example.com", Pattern: "needle"})
	if got := strings.Join(search.DisplayLines(80), "\n"); !strings.Contains(got, "Searched the web for 'needle' in https://example.com") {
		t.Fatalf("search display:\n%s", got)
	}
	activeSearch := NewActiveWebSearchCall("search-2", "codex tui")
	if got := strings.Join(activeSearch.RawLines(), "|"); got != "Searching the web codex tui" {
		t.Fatalf("active search raw = %q", got)
	}

	header := NewSessionHeader("gpt-5", "high", `D:\repo\project`, "1.2.3").WithYoloMode(true)
	headerDisplay := utils.StripANSI(strings.Join(header.DisplayLines(80), "\n"))
	for _, want := range []string{">_ OpenAI Codex (v1.2.3)", "project", "permissions: YOLO mode"} {
		if !strings.Contains(headerDisplay, want) {
			t.Fatalf("session header missing %q:\n%s", want, headerDisplay)
		}
	}
	if strings.Contains(headerDisplay, "model:") {
		t.Fatalf("borderless session header must not carry the boxed model row:\n%s", headerDisplay)
	}
	halfwidthHeader := NewSessionHeader("gpt-5", "", "\uff76\uff9e\uff8a\uff9f", "1")
	for _, line := range halfwidthHeader.DisplayLines(16) {
		if tui.DisplayWidth(line) > 16 {
			t.Fatalf("halfwidth session header exceeds width=%d line=%q", tui.DisplayWidth(line), line)
		}
	}
	info := NewSessionInfo(header, true, true, "")
	if got := strings.Join(info.RawLines(), "\n"); !strings.Contains(got, "/init - create an AGENTS.md") {
		t.Fatalf("session info raw:\n%s", got)
	}
}

func TestExecHistoryCells(t *testing.T) {
	waited := NewUnifiedExecInteraction("go test ./...", "")
	if got := strings.Join(waited.DisplayLines(80), "\n"); !strings.Contains(got, "Waited for background terminal") || !strings.Contains(got, "go test ./...") {
		t.Fatalf("waited display = %q", got)
	}
	if got := strings.Join(waited.RawLines(), "|"); got != "Waited for background terminal: go test ./..." {
		t.Fatalf("waited raw = %q", got)
	}

	interaction := NewUnifiedExecInteraction("python", "print(1)\nprint(2)")
	display := strings.Join(interaction.DisplayLines(80), "\n")
	if !strings.Contains(display, "Interacted with background terminal") || !strings.Contains(display, "└ print(1)") {
		t.Fatalf("interaction display:\n%s", display)
	}
	raw := strings.Join(interaction.RawLines(), "\n")
	if !strings.Contains(raw, "Interacted with background terminal: python") || !strings.Contains(raw, "print(2)") {
		t.Fatalf("interaction raw:\n%s", raw)
	}

	processes := make([]UnifiedExecProcessDetails, 18)
	for i := range processes {
		processes[i] = UnifiedExecProcessDetails{
			CommandDisplay: "command " + string(rune('a'+i)),
			RecentChunks:   []string{"chunk"},
		}
	}
	cell := NewUnifiedExecProcessesOutput(processes)
	lines := strings.Join(cell.DisplayLines(40), "\n")
	if !strings.Contains(lines, "/ps") || !strings.Contains(lines, "Background terminals") || !strings.Contains(lines, "... and 2 more running") {
		t.Fatalf("process lines:\n%s", lines)
	}
	emptyProcesses := UnifiedExecProcessesCell{}
	if got := strings.Join(emptyProcesses.DisplayLines(80), "\n"); !strings.Contains(got, "  • No background terminals running.") {
		t.Fatalf("empty process lines:\n%s", got)
	}
	multiline := UnifiedExecProcessesCell{Processes: []UnifiedExecProcessDetails{{
		CommandDisplay: "echo one\necho two",
		RecentChunks:   []string{"recent output"},
	}}}
	multilineDisplay := strings.Join(multiline.DisplayLines(80), "\n")
	// Rust #48101: line breaks render as ↵ within the 80-grapheme window, so a
	// multiline command that fits shows its later lines instead of a marker.
	if !strings.Contains(multilineDisplay, "  • echo one\u21b5echo two") || !strings.Contains(multilineDisplay, "    ↳ recent output") {
		t.Fatalf("multiline process display:\n%s", multilineDisplay)
	}
	parenthesized := UnifiedExecProcessesCell{Processes: []UnifiedExecProcessDetails{{
		CommandDisplay: "(\n  sleep 120\n)",
	}}}
	if got := strings.Join(parenthesized.DisplayLines(80), "\n"); !strings.Contains(got, "  • (\u21b5  sleep 120\u21b5)") {
		t.Fatalf("parenthesized process display:\n%s", got)
	}
	crlf := UnifiedExecProcessesCell{Processes: []UnifiedExecProcessDetails{{
		CommandDisplay: "sleep 1\r\nsleep 120",
	}}}
	if got := strings.Join(crlf.DisplayLines(80), "\n"); !strings.Contains(got, "  • sleep 1\u21b5sleep 120") {
		t.Fatalf("CRLF process display:\n%s", got)
	}
	// Only a command that exceeds the 80-grapheme window gets the marker.
	long := UnifiedExecProcessesCell{Processes: []UnifiedExecProcessDetails{{
		CommandDisplay: "(\n  " + strings.Repeat("x", 100) + "\n)",
	}}}
	longDisplay := strings.Join(long.DisplayLines(120), "\n")
	if !strings.Contains(longDisplay, "(\u21b5  "+strings.Repeat("x", 76)) || !strings.Contains(longDisplay, " [...]") {
		t.Fatalf("long multiline process display:\n%s", longDisplay)
	}
	narrow := UnifiedExecProcessesCell{Processes: []UnifiedExecProcessDetails{{
		CommandDisplay: "部署计划下一步",
		RecentChunks:   []string{"输出内容很长"},
	}}}
	for _, line := range narrow.DisplayLines(12)[2:] {
		if tui.DisplayWidth(line) > 12 {
			t.Fatalf("process line exceeds width: %q width=%d", line, tui.DisplayWidth(line))
		}
	}
}

func TestCyberPolicyCopyFollowsDaybreakNotice(t *testing.T) {
	learnMore := "Learn more: " + SafetyAccessBlockLearnMoreURL

	apply := NewCyberPolicyErrorEvent(tui.DaybreakNoticeApply)
	if got := strings.Join(apply.RawLines(), "\n"); !strings.Contains(got, "This content can\u2019t be shown") ||
		!strings.Contains(got, "apply for Daybreak to get broader access") ||
		!strings.Contains(got, "Apply for Daybreak: https://chatgpt.com/admin/status-and-access") ||
		!strings.Contains(got, learnMore) {
		t.Fatalf("apply raw:\n%s", got)
	}

	astra := NewCyberPolicyErrorEvent(tui.DaybreakNoticeAstra)
	if got := strings.Join(astra.RawLines(), "\n"); !strings.Contains(got, "Daybreak isn\u2019t available for Astra") ||
		strings.Contains(got, "Apply for Daybreak:") || !strings.Contains(got, "Learn more: "+SafetyAccessAstraLearnMoreURL) {
		t.Fatalf("astra raw:\n%s", got)
	}

	limited := NewCyberPolicyErrorEvent(tui.DaybreakNoticeLimited)
	if got := strings.Join(limited.RawLines(), "\n"); !strings.Contains(got, "We take extra care with some cybersecurity requests.") ||
		strings.Contains(got, "Apply for Daybreak:") || !strings.Contains(got, learnMore) {
		t.Fatalf("limited raw:\n%s", got)
	}

	disabled := NewCyberPolicyErrorEvent(tui.DaybreakNoticeDisabled)
	if got := strings.Join(disabled.RawLines(), "\n"); !strings.Contains(got, "Daybreak is currently off.") ||
		strings.Contains(got, "Apply for Daybreak:") || !strings.Contains(got, learnMore) {
		t.Fatalf("disabled raw:\n%s", got)
	}

	enabled := NewCyberPolicyErrorEvent(tui.DaybreakNoticeEnabled)
	if got := strings.Join(enabled.RawLines(), "\n"); !strings.Contains(got, "Some cybersecurity requests are still limited, even when Daybreak is on.") ||
		strings.Contains(got, "Apply for Daybreak:") || !strings.Contains(got, learnMore) {
		t.Fatalf("enabled raw:\n%s", got)
	}
}

// TestSplitReasoningSummaryParts mirrors Rust's split_reasoning_summary_parts
// matrix: a leading `**header**` is lifted out when a newline follows it, an
// empty HTML-comment placeholder is dropped (keeping a leading placeholder's
// header), and a title-only summary stays as the content.
func TestSplitReasoningSummaryParts(t *testing.T) {
	cases := []struct {
		name        string
		parts       []string
		wantHeader  string
		wantContent string
	}{
		{
			name:        "header and body",
			parts:       []string{"**High level reasoning**\n\nDetailed reasoning goes here."},
			wantHeader:  "**High level reasoning**",
			wantContent: "\n\nDetailed reasoning goes here.",
		},
		{
			name:        "no header",
			parts:       []string{"Detailed reasoning goes here."},
			wantContent: "Detailed reasoning goes here.",
		},
		{
			name:        "unterminated header",
			parts:       []string{"**High level reasoning without closing"},
			wantContent: "**High level reasoning without closing",
		},
		{
			name:        "title only",
			parts:       []string{"**Confirming backend JSONL source**"},
			wantContent: "**Confirming backend JSONL source**",
		},
		{
			name:        "title only with trailing blank body",
			parts:       []string{"**High level reasoning without closing**\n\n  "},
			wantContent: "**High level reasoning without closing**",
		},
		{
			name:        "header and summary",
			parts:       []string{"**High level plan**\n\nWe should fix the bug next."},
			wantHeader:  "**High level plan**",
			wantContent: "\n\nWe should fix the bug next.",
		},
		{
			name: "empty html comment placeholders",
			parts: []string{
				"**Checking the first thing**\n\n<!-- -->",
				"**Checking the second thing**\n\n<!-- -->",
			},
			wantHeader:  "**Checking the first thing**",
			wantContent: "",
		},
		{
			name:        "blank parts skipped",
			parts:       []string{"  ", "**Plan**\n\nDo the work."},
			wantHeader:  "**Plan**",
			wantContent: "\n\nDo the work.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header, content := SplitReasoningSummaryParts(tc.parts)
			if header != tc.wantHeader || content != tc.wantContent {
				t.Fatalf("SplitReasoningSummaryParts(%#v) = %q, %q; want %q, %q",
					tc.parts, header, content, tc.wantHeader, tc.wantContent)
			}
		})
	}
}

// TestNewReasoningSummaryBlockIsTranscriptOnly pins Rust
// new_reasoning_summary_block: the block keeps the renderable content and is
// retained in the expanded transcript only.
func TestNewReasoningSummaryBlockIsTranscriptOnly(t *testing.T) {
	block := NewReasoningSummaryBlock([]string{"**High level reasoning**\n\nDetailed reasoning goes here."})
	if !block.TranscriptOnly {
		t.Fatal("reasoning block is not transcript-only")
	}
	if block.Content != "Detailed reasoning goes here." {
		t.Fatalf("block content = %q", block.Content)
	}
	if lines := block.DisplayLines(80); len(lines) != 0 {
		t.Fatalf("transcript-only block leaked display lines: %#v", lines)
	}
	if lines := block.RawLines(); len(lines) != 0 {
		t.Fatalf("transcript-only block leaked raw lines: %#v", lines)
	}
}
