package appserver

import (
	"strings"
	"testing"

	"codex_go/turn"
)

// TestMultiAgentModeHintKeepsHostedSkillGuidanceLikeRust mirrors Rust #65551:
// with native multi-agent tools disabled, a custom mode hint still carries the
// instruction to read the hosted multi-agent skill, and an empty override keeps
// only that guidance.
func TestMultiAgentModeHintKeepsHostedSkillGuidanceLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		extraConfig string
		wantPrefix  string
		wantExact   string
	}{
		{
			name:        "custom hint",
			extraConfig: "disable_native_tools = true\nmulti_agent_mode_hint_text = \"Delegate only for refactors.\"\n",
			wantExact:   "Delegate only for refactors.\n\n" + hostedMultiAgentSkillGuidance + "\n",
		},
		{
			name:        "empty override",
			extraConfig: "disable_native_tools = true\nmulti_agent_mode_hint_text = \"\"\n",
			wantExact:   "\n" + hostedMultiAgentSkillGuidance + "\n",
		},
		{
			name:        "multi-line custom hint",
			extraConfig: "disable_native_tools = true\nmulti_agent_mode_hint_text = \"Read the skill first.\"\n",
			wantExact:   "Read the skill first.\n\n" + hostedMultiAgentSkillGuidance + "\n",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			const threadID = "thread-multi-agent-mode-hint"
			router := newMultiAgentWorldStateTestRouter(t, threadID, testCase.extraConfig)
			cfg := router.effectiveConfigForSessionTelemetry()
			item, err := router.multiAgentModeInputItem(threadID, cfg, &turn.TurnStartParams{ThreadID: threadID})
			if err != nil {
				t.Fatalf("multiAgentModeInputItem() error = %v", err)
			}
			texts := messageInputTextsForRole([]any{item}, "developer")
			if len(texts) != 1 {
				t.Fatalf("mode texts = %#v", texts)
			}
			if !strings.Contains(texts[0], testCase.wantExact) {
				t.Fatalf("mode text = %q, want %q", texts[0], testCase.wantExact)
			}
		})
	}
}

// TestMultiAgentModeHintSkipsSkillGuidanceWithNativeTools keeps the guidance
// out of a custom hint while native multi-agent tools are enabled.
func TestMultiAgentModeHintSkipsSkillGuidanceWithNativeTools(t *testing.T) {
	const threadID = "thread-multi-agent-mode-hint-native"
	router := newMultiAgentWorldStateTestRouter(t, threadID, "multi_agent_mode_hint_text = \"Delegate only for refactors.\"\n")
	cfg := router.effectiveConfigForSessionTelemetry()
	item, err := router.multiAgentModeInputItem(threadID, cfg, &turn.TurnStartParams{ThreadID: threadID})
	if err != nil {
		t.Fatalf("multiAgentModeInputItem() error = %v", err)
	}
	texts := messageInputTextsForRole([]any{item}, "developer")
	if len(texts) != 1 || !strings.Contains(texts[0], "Delegate only for refactors.") {
		t.Fatalf("mode texts = %#v, want the bare hint", texts)
	}
	if strings.Contains(texts[0], hostedMultiAgentSkillGuidance) {
		t.Fatalf("mode text = %q, want no skill guidance with native tools", texts[0])
	}
}

// TestWithHostedMultiAgentSkillGuidanceIsIdempotentLikeRust keeps a hint that
// already names the skill from gaining a second copy.
func TestWithHostedMultiAgentSkillGuidanceIsIdempotentLikeRust(t *testing.T) {
	carrying := "Read the skill.\n\n" + hostedMultiAgentSkillGuidance + "\n"
	if got := withHostedMultiAgentSkillGuidance(carrying, true); got != carrying {
		t.Fatalf("withHostedMultiAgentSkillGuidance() = %q, want %q", got, carrying)
	}
	if got := withHostedMultiAgentSkillGuidance("hint", false); got != "hint" {
		t.Fatalf("withHostedMultiAgentSkillGuidance() with native tools = %q, want %q", got, "hint")
	}
}
