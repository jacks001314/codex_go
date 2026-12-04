package context

import (
	"fmt"
	"strings"
	"testing"
)

// deferredToolsText renders one deferred-tools fragment the way the model sees
// it, so a test can compare whole `<tools>` blocks with Rust's expectations.
func deferredToolsText(fragment Fragment) string {
	rendered := Render(fragment)
	if rendered == nil {
		return ""
	}
	return rendered.Content
}

// TestDeferredNamesOnlyBudgetIncludesFramingLikeRust ports Rust #65680's
// `names_only_budget_includes_framing_and_is_shared_across_delta_groups`: the
// 1 KiB cap counts the wrapper and headings, and both rows still fit exactly.
func TestDeferredNamesOnlyBudgetIncludesFramingLikeRust(t *testing.T) {
	namespace := strings.Repeat("界", 325)
	state := NewDeferredToolsState(map[string]string{
		"a":       "First service",
		namespace: "Second service",
	}, DeferredNamespacesNamesOnly)

	fragment, _, report := state.Render(nil, false)
	wantSnapshot := "<tools>\nDeferred tool namespaces:\n- a\n- " + namespace + "\n</tools>"
	if got := deferredToolsText(fragment); got != wantSnapshot || len(got) != 1024 {
		t.Fatalf("names-only snapshot = %d bytes %q, want 1024 %q", len(got), got, wantSnapshot)
	}
	if report == nil || !report.Snapshot || report.BeforeNamespaces != 2 || report.AfterNamespaces != 2 ||
		report.BeforeBytes != 1024 || report.AfterBytes != 1024 {
		t.Fatalf("snapshot report = %+v", report)
	}

	delta, _, _ := state.Render(map[string]string{"removed": "Old service"}, true)
	wantDelta := "<tools>\nRemoved:\n- removed\nAdded:\n- a\n- " + namespace + "\n</tools>"
	if got := deferredToolsText(delta); got != wantDelta || len(got) != 1024 {
		t.Fatalf("names-only delta = %d bytes %q, want 1024 %q", len(got), got, wantDelta)
	}
}

// TestDeferredNamesOnlyShortensHeadingsBeforeOmittingNamesLikeRust ports Rust's
// `names_only_shortens_both_headings_before_omitting_any_names`: shorter
// headings are tried first so no name has to be dropped.
func TestDeferredNamesOnlyShortensHeadingsBeforeOmittingNamesLikeRust(t *testing.T) {
	previous := map[string]string{}
	var rows strings.Builder
	for i := 0; i < 20; i++ {
		name := padDeferredName(i)
		previous[name] = ""
		rows.WriteString("- " + name + "\n")
	}
	added := strings.Repeat("a", 60)
	state := NewDeferredToolsState(map[string]string{added: ""}, DeferredNamespacesNamesOnly)

	delta, _, _ := state.Render(previous, true)
	want := "<tools>\nRemoved:\n" + rows.String() + "Added:\n- " + added + "\n</tools>"
	if got := deferredToolsText(delta); got != want {
		t.Fatalf("delta = %q, want %q", got, want)
	}
}

// TestDeferredNamesOnlyKeepsRemovalsOverAdditionCountsLikeRust ports Rust's
// `names_only_never_displaces_a_removal_for_an_addition_count`: removal rows win
// over an addition count, and a catalog accumulated across turns can fill the
// whole hint with removals.
func TestDeferredNamesOnlyKeepsRemovalsOverAdditionCountsLikeRust(t *testing.T) {
	initial := map[string]string{}
	var rows strings.Builder
	for i := 0; i < 20; i++ {
		name := padDeferredName(i)
		initial[name] = ""
		rows.WriteString("- " + name + "\n")
	}
	longest := strings.Repeat("z", 59)
	initial[longest] = ""
	rows.WriteString("- " + longest + "\n")

	snapshot, checkpoint, _ := NewDeferredToolsState(initial, DeferredNamespacesNamesOnly).Render(nil, false)
	if snapshot == nil {
		t.Fatal("initial names-only hint missing")
	}
	for name, value := range checkpoint {
		if value != deferredListedNamesOnly {
			t.Fatalf("checkpoint[%q] = %q, want %q", name, value, deferredListedNamesOnly)
		}
	}

	state := NewDeferredToolsState(map[string]string{strings.Repeat("a", 60): ""}, DeferredNamespacesNamesOnly)
	delta, _, _ := state.Render(checkpoint, true)
	want := "<tools>\nRemoved:\n" + rows.String() + "1 more added\n</tools>"
	if got := deferredToolsText(delta); got != want {
		t.Fatalf("delta = %q, want %q", got, want)
	}

	full := strings.Repeat("r", 996)
	delta, _, _ = state.Render(map[string]string{full: ""}, true)
	wantFull := "<tools>\nRemoved:\n- " + full + "\n</tools>"
	if got := deferredToolsText(delta); got != wantFull || len(got) != 1024 {
		t.Fatalf("full removal = %d bytes %q, want 1024 %q", len(got), got, wantFull)
	}
}

// TestDeferredNamesOnlyDeltasIgnoreEarlierDescriptionsLikeRust ports Rust's
// `names_only_deltas_ignore_descriptions_from_earlier_checkpoints`: an update to
// a description is not a delta in names-only mode, and restoring the expanded
// hint reports both names again.
func TestDeferredNamesOnlyDeltasIgnoreEarlierDescriptionsLikeRust(t *testing.T) {
	previous := map[string]string{
		"kept":    "Old description",
		"removed": "Removed description",
	}
	namespaces := map[string]string{
		"added": "New service",
		"kept":  "Updated description",
	}
	state := NewDeferredToolsState(namespaces, DeferredNamespacesNamesOnly)

	snapshot, checkpoint, _ := state.Render(previous, true)
	want := "<tools>\nRemoved deferred tool namespaces:\n- removed\nAdded deferred tool namespaces:\n- added\n</tools>"
	if got := deferredToolsText(snapshot); got != want {
		t.Fatalf("names-only delta = %q, want %q", got, want)
	}
	if checkpoint["added"] != deferredListedNamesOnly || checkpoint["kept"] != "Old description" {
		t.Fatalf("checkpoint = %#v", checkpoint)
	}

	if fragment, steady, _ := state.Render(checkpoint, true); fragment != nil || len(steady) != len(checkpoint) {
		t.Fatalf("steady catalog emitted %q with checkpoint %#v", deferredToolsText(fragment), steady)
	}

	restored, _, _ := NewDeferredToolsState(namespaces, DeferredNamespacesWithDescriptions).Render(checkpoint, true)
	wantRestored := "<tools>\nAdded deferred tool namespaces:\n- added: New service\n- kept: Updated description\n</tools>"
	if got := deferredToolsText(restored); got != wantRestored {
		t.Fatalf("restored delta = %q, want %q", got, wantRestored)
	}
}

// TestTogglingNamesOnlyKeepsContextLikeRust ports Rust's
// `toggling_names_only_preserves_descriptions_already_in_context`: neither
// direction of the format switch re-reports a namespace the model already saw.
func TestTogglingNamesOnlyKeepsContextLikeRust(t *testing.T) {
	namespaces := map[string]string{"app": "Existing description"}
	namesOnly := NewDeferredToolsState(namespaces, DeferredNamespacesNamesOnly)
	expanded := NewDeferredToolsState(namespaces, DeferredNamespacesWithDescriptions)

	fragment, checkpoint, _ := namesOnly.Render(namespaces, true)
	if fragment != nil {
		t.Fatalf("switching to names-only emitted %q", deferredToolsText(fragment))
	}
	restoredFragment, restored, _ := expanded.Render(checkpoint, true)
	if restoredFragment != nil {
		t.Fatalf("restoring descriptions emitted %q", deferredToolsText(restoredFragment))
	}
	if len(restored) != len(namespaces) || restored["app"] != "Existing description" {
		t.Fatalf("restored checkpoint = %#v", restored)
	}
}

func padDeferredName(index int) string {
	return fmt.Sprintf("%043d", index)
}
