package streaming

import (
	"strings"
	"testing"
)

func TestTableHoldbackTreatsIndentedFenceTextAsPlainContentLikeRust(t *testing.T) {
	for _, prefix := range []string{"    ```sh\n", "\t```sh\n"} {
		source := prefix + "| Key | Description |\n| --- | --- |\n"
		want := TableHoldbackState{Kind: TableHoldbackConfirmed, SourceStart: len(prefix)}
		if got := TableHoldbackStateFor(source); got != want {
			t.Errorf("prefix %q state = %#v, want %#v", prefix, got, want)
		}
	}
}

func TestTableHoldbackResetsAtExactCompletedBoundaryLikeRust(t *testing.T) {
	prefix := "> ```text\n> quoted code\n"
	scanner := NewTableHoldbackScanner()
	scanner.Scan(prefix, 0)
	if got := scanner.State().Kind; got != TableHoldbackFence {
		t.Fatalf("quoted prefix state = %v, want %v", got, TableHoldbackFence)
	}

	source := prefix + "City | Count\n--- | ---\n"
	want := TableHoldbackState{Kind: TableHoldbackConfirmed, SourceStart: len(prefix)}
	if got := func() TableHoldbackState {
		scanner.Scan(source, len(prefix))
		return scanner.State()
	}(); got != want {
		t.Fatalf("state after exact completed boundary = %#v, want %#v", got, want)
	}
}

func TestStreamControllerQuotedMarkerDoesNotCloseUnquotedFenceLikeRust(t *testing.T) {
	controller := NewStreamController(40)
	controller.Push("```rust\n> ```\n")
	tail := strings.Join(controller.CurrentTailLines(), "\n")

	controller.Push("let x = 1;")
	if got := strings.Join(controller.CurrentTailLines(), "\n"); got != tail {
		t.Fatalf("code leaked into prose preview:\nbefore: %q\nafter:  %q", tail, got)
	}

	controller.Push("\n| A | B |\n| --- | --- |\n")
	controller.Push("```\n")
	cell, _ := controller.OnCommitTickBatch(1 << 20)
	if cell == nil {
		t.Fatal("closed fence did not release a stable code cell")
	}
	rendered := strings.Join(stripANSILines(cell.DisplayLines(40)), "\n")
	for _, want := range []string{"let x = 1;", "| A | B |", "| --- | --- |"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("released code is missing %q:\n%s", want, rendered)
		}
	}
}

func TestStreamControllerAdjacentFencesResumePreviewLikeRust(t *testing.T) {
	controller := NewStreamController(40)
	controller.Push("> ```text\n> quoted code\n")
	controller.Push("```rust\nlet x = 1;\n```\n")
	controller.OnCommitTickBatch(1 << 20)

	controller.Push("City")
	if got := strings.Join(controller.CurrentTailLines(), "\n"); !strings.Contains(got, "City") {
		t.Fatalf("prose preview did not resume after adjacent fences: %q", got)
	}
	controller.Push(" | Count\n--- | ---\nOslo | 2\n")
	if got := controller.QueuedLines(); got != 0 {
		t.Fatalf("table entered stable queue before its block completed: %d", got)
	}
}
