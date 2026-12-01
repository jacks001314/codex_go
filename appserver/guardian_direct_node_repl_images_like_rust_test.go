package appserver

import (
	"strings"
	"testing"

	codexctx "codex_go/context"
	"codex_go/tool"
	"codex_go/turn"
)

// Mirrors Rust #64811: an accepted direct node_repl/cua_repl result contributes
// its screenshots to synchronous review evidence only when multimodal evidence
// is enabled, and its provenance names the MCP server and tool.
func TestGuardianDirectNodeReplScreenshotsLikeRust(t *testing.T) {
	execution := func(callID, source string) *turn.ToolExecutionResult {
		return &turn.ToolExecutionResult{
			Invocation: &tool.Invocation{
				CallID:   callID,
				ToolName: tool.ToolName{Namespace: "mcp__cua_repl", Name: "image_scenario"},
				Source:   source,
			},
			Output: &tool.Output{
				Success: true,
				Data: map[string]any{
					"content": []any{
						map[string]any{"type": "text", "text": "ignored direct text"},
						map[string]any{"type": "image", "data": "AAAA", "mimeType": "IMAGE/PNG", "_meta": map[string]any{}},
					},
				},
			},
		}
	}
	multimodal := guardianProfileTestRouter(t, nil)
	if err := multimodal.threads.RegisterTurn(guardianProfileTestThreadID, "turn-1", nil, 0, &turn.TurnStartParams{
		ThreadID: guardianProfileTestThreadID,
		Config: map[string]any{
			"features": map[string]any{
				"guardian_enhanced_node_repl_transcripts": true,
				"guardian_node_repl_transcript_images":    true,
			},
		},
	}); err != nil {
		t.Fatalf("RegisterTurn: %v", err)
	}
	multimodal.recordNodeReplReviewEvidence(guardianProfileTestThreadID, "turn-1", execution("screenshot-call", ""))
	fragment := multimodal.guardianReviewNodeReplEvidence(guardianProfileTestThreadID, 0)
	if fragment == nil || !fragment.HasImages() {
		t.Fatalf("direct screenshot evidence = %#v", fragment)
	}
	items := fragment.MultimodalInputItems()
	rawItems := make([]any, 0, len(items))
	for _, item := range items {
		rawItems = append(rawItems, item)
	}
	text := textInputItems(rawItems)
	if !strings.Contains(text, "tool=cua_repl.image_scenario call=screenshot-call") {
		t.Fatalf("direct provenance = %q", text)
	}
	if strings.Contains(text, "ignored direct text") {
		t.Fatalf("direct evidence leaked result text: %q", text)
	}
	images := imageInputItems(rawItems)
	if len(images) != 1 || images[0].(map[string]any)["image_url"] != "data:image/png;base64,AAAA" {
		t.Fatalf("direct screenshot items = %#v", images)
	}

	textOnly := guardianProfileTestRouter(t, nil)
	if err := textOnly.threads.RegisterTurn(guardianProfileTestThreadID, "turn-1", nil, 0, &turn.TurnStartParams{
		ThreadID: guardianProfileTestThreadID,
		Config: map[string]any{
			"features": map[string]any{"guardian_enhanced_node_repl_transcripts": true},
		},
	}); err != nil {
		t.Fatalf("RegisterTurn: %v", err)
	}
	textOnly.recordNodeReplReviewEvidence(guardianProfileTestThreadID, "turn-1", execution("screenshot-call", ""))
	if fragment := textOnly.guardianReviewNodeReplEvidence(guardianProfileTestThreadID, 0); fragment != nil {
		t.Fatalf("text-only mode retained direct screenshots: %#v", fragment.MultimodalInputItems())
	}

	plaintext := guardianProfileTestRouter(t, nil)
	if err := plaintext.threads.RegisterTurn(guardianProfileTestThreadID, "turn-1", nil, 0, &turn.TurnStartParams{
		ThreadID: guardianProfileTestThreadID,
		Config: map[string]any{
			"features": map[string]any{
				"guardian_enhanced_node_repl_transcripts": true,
				"guardian_node_repl_transcript_images":    true,
			},
		},
	}); err != nil {
		t.Fatalf("RegisterTurn: %v", err)
	}
	plaintext.recordNodeReplReviewEvidence(guardianProfileTestThreadID, "turn-1", execution("screenshot-call", "direct_plaintext_message"))
	if fragment := plaintext.guardianReviewNodeReplEvidence(guardianProfileTestThreadID, 0); fragment != nil {
		t.Fatalf("plaintext direct call retained evidence: %#v", fragment.MultimodalInputItems())
	}
}

// Mirrors Rust #64811's raw MCP image handling: the screenshot payload and MIME
// type become an inline data URL, non-image MIME types are dropped, and the
// total captured bytes stay within the retention budget.
func TestGuardianNodeReplReviewImageExtractionLikeRust(t *testing.T) {
	output := &tool.Output{Data: map[string]any{"content": []any{
		map[string]any{"type": "image", "data": "AAAA", "mimeType": "image/png"},
		map[string]any{"type": "image", "data": "BBBB", "mimeType": "text/plain"},
		map[string]any{"type": "image", "image_url": "data:image/png;base64,CCCC"},
		map[string]any{"type": "image", "data": "DDDD", "mimeType": "image/png", "_meta": map[string]any{"codex/encryptedContent": true}},
	}}}
	got := nodeReplReviewImageURLs(output)
	want := []string{"data:image/png;base64,AAAA", "data:image/png;base64,CCCC"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("nodeReplReviewImageURLs() = %#v, want %#v", got, want)
	}

	oversized := &tool.Output{Data: map[string]any{"content": []any{
		map[string]any{"type": "image", "data": strings.Repeat("A", codexctx.MaxNodeReplRetainedBytes), "mimeType": "image/png"},
	}}}
	if got := nodeReplReviewImageURLs(oversized); len(got) != 0 {
		t.Fatalf("oversized screenshot was retained: %d entries", len(got))
	}
}
