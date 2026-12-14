package agentsoverview

import (
	"fmt"
	"testing"
)

// Rust #67996 agent_center::navigation::select_section moves the selection to
// the first task of the next or previous rendered group, and stops at the list
// ends when no further group exists.
func TestSelectSectionJumpsToGroupStartsLikeRust(t *testing.T) {
	view := New([]Row{
		{ThreadID: "a1", Group: GroupWorking},
		{ThreadID: "a2", Group: GroupWorking},
		{ThreadID: "b1", Group: GroupReady},
		{ThreadID: "b2", Group: GroupReady},
	}, "", false)
	view.State.Grouping = GroupingStatus
	view.Selected = 0

	view.SelectSection(true)
	if got := view.Rows[view.Selected].ThreadID; got != "b1" {
		t.Fatalf("next group selected %q, want the first task of the next group", got)
	}
	view.SelectSection(true)
	if got := view.Rows[view.Selected].ThreadID; got != "b2" {
		t.Fatalf("next group past the last group selected %q, want the last selectable row", got)
	}
	view.SelectSection(true)
	if got := view.Rows[view.Selected].ThreadID; got != "b2" {
		t.Fatalf("next group at the end selected %q, want the last selectable row", got)
	}
	view.SelectSection(false)
	if got := view.Rows[view.Selected].ThreadID; got != "b1" {
		t.Fatalf("previous group selected %q, want this group's heading", got)
	}
	view.SelectSection(false)
	if got := view.Rows[view.Selected].ThreadID; got != "a1" {
		t.Fatalf("previous group selected %q, want the first task of the previous group", got)
	}
	view.SelectSection(false)
	if got := view.Rows[view.Selected].ThreadID; got != "a1" {
		t.Fatalf("previous group at the top selected %q, want the first selectable row", got)
	}
}

// Rust #67996 treats "Show more" as the row after the last group: moving down
// from the final task lands on it and keeps it selected, and moving up from it
// lands on the last group's heading.
func TestSelectSectionTreatsShowMoreAsAfterTheLastGroupLikeRust(t *testing.T) {
	rows := make([]Row, 0, 15)
	for i := 0; i < 15; i++ {
		rows = append(rows, Row{ThreadID: fmt.Sprintf("task-%02d", i), Group: GroupReady})
	}
	view := New(rows, "", false)
	view.State.Grouping = GroupingStatus
	view.SetHistoryPaging(true)
	view.Selected = ShowMoreIndex
	if !view.ShowMoreSelected() {
		t.Fatal("expected the Show more row to be selectable")
	}

	view.SelectSection(true)
	if !view.ShowMoreSelected() {
		t.Fatal("moving down from Show more should keep it selected at the list end")
	}
	view.SelectSection(false)
	if view.ShowMoreSelected() {
		t.Fatal("moving up from Show more should land on the last group")
	}
	if got := view.Selected; got != 0 {
		t.Fatalf("selected = %d, want the last group's first task", got)
	}

	// Only the first page is rendered, so the last selectable task precedes the
	// Show more row.
	view.Selected = 9
	view.SelectSection(true)
	if !view.ShowMoreSelected() {
		t.Fatal("moving down from the last task should select Show more")
	}
}

// A selection that is no longer rendered (for example while filtering) leaves
// the section keys inert instead of jumping from an unknown position.
func TestSelectSectionIgnoresHiddenSelectionLikeRust(t *testing.T) {
	view := New([]Row{
		{ThreadID: "a1", Group: GroupWorking},
		{ThreadID: "a2", Group: GroupWorking},
	}, "", false)
	view.State.Grouping = GroupingStatus
	view.Selected = 7
	view.SelectSection(true)
	if got := view.Selected; got != 7 {
		t.Fatalf("selected = %d, want the unrendered index untouched", got)
	}
}