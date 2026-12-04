package context

import (
	"fmt"
	"sort"
	"strings"
)

const (
	maxDeferredToolsFragmentBytes        = 4 * 1024
	maxNamesOnlyDeferredFragmentBytes    = 1024
	maxDeferredNamespaceDescriptionRunes = 250
	deferredToolsOmittedLineReserveBytes = 64
	noDeferredNamespacesRemain           = "No deferred tool namespaces remain.\n"
)

// Older clients read the deferred namespace checkpoint as a plain string map and
// can show its values in removal notices, so the names-only bookkeeping uses
// readable markers with a leading space, which a normalized description cannot
// contain. Visibility and the last budget tried stay independent: omitting a
// description update cannot unlist a name (Rust #65680).
const (
	deferredListedNamesOnly  = " (listed by name)"
	deferredOmittedNamesOnly = " (omitted from the names-only hint)"
	deferredListedOnRestore  = " (listed earlier, description omitted)"
	deferredOmittedOnRestore = " (omitted from the expanded hint)"
)

// DeferredNamespaceFormat selects the deferred tools hint layout (Rust
// NamespaceFormat).
type DeferredNamespaceFormat int

const (
	// DeferredNamespacesWithDescriptions lists names with bounded descriptions
	// inside the 4 KiB hint.
	DeferredNamespacesWithDescriptions DeferredNamespaceFormat = iota
	// DeferredNamespacesNamesOnly lists names only inside a 1 KiB hint
	// (`omit_tool_namespace_descriptions`, Rust #65680).
	DeferredNamespacesNamesOnly
)

func (f DeferredNamespaceFormat) maxFragmentBytes() int {
	if f == DeferredNamespacesNamesOnly {
		return maxNamesOnlyDeferredFragmentBytes
	}
	return maxDeferredToolsFragmentBytes
}

func deferredWasOmitted(description string) bool {
	return description == deferredOmittedNamesOnly || description == deferredOmittedOnRestore
}

func deferredIsHintMarker(value string) bool {
	return deferredWasOmitted(value) || value == deferredListedNamesOnly || value == deferredListedOnRestore
}

// deferredAlreadyShown reports whether the checkpoint proves the model already
// saw this entry, so no update row is needed.
func deferredAlreadyShown(old string, description string) bool {
	if old == description {
		return true
	}
	return description == "" && (old == deferredListedNamesOnly || old == deferredListedOnRestore)
}

// deferredOmittedCheckpoint records why a name was left out of the hint. A name
// that was visible before is remembered as listed, so a later removal still
// reports its disconnection.
func deferredOmittedCheckpoint(format DeferredNamespaceFormat, old string, oldKnown bool) string {
	switch {
	case format == DeferredNamespacesNamesOnly:
		return deferredOmittedNamesOnly
	case oldKnown && !deferredWasOmitted(old):
		return deferredListedOnRestore
	default:
		return deferredOmittedOnRestore
	}
}

// DeferredToolsState is the deferred tool namespaces visible to the model for
// one sampling step (Rust ToolsState). The format only changes the rendering and
// the checkpoint markers; the persisted snapshot is the checkpoint.
type DeferredToolsState struct {
	namespaces map[string]string
	format     DeferredNamespaceFormat
}

// NewDeferredToolsState normalizes the catalog for the selected format. A
// names-only hint keeps no descriptions at all.
func NewDeferredToolsState(namespaces map[string]string, format DeferredNamespaceFormat) *DeferredToolsState {
	state := &DeferredToolsState{format: format, namespaces: map[string]string{}}
	if format == DeferredNamespacesNamesOnly {
		for namespace := range namespaces {
			state.namespaces[namespace] = ""
		}
		return state
	}
	state.namespaces = NormalizeDeferredToolNamespaces(namespaces)
	return state
}

func NormalizeDeferredToolNamespaces(namespaces map[string]string) map[string]string {
	if len(namespaces) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(namespaces))
	for namespace, description := range namespaces {
		firstLine := strings.TrimSpace(strings.SplitN(description, "\n", 2)[0])
		runes := []rune(firstLine)
		if len(runes) > maxDeferredNamespaceDescriptionRunes {
			// Rust #48574 truncates at a UTF-8 boundary and appends an ellipsis
			// so a truncated description remains visibly incomplete.
			prefixLen := maxDeferredNamespaceDescriptionRunes - len(deferredDescriptionTruncationSuffix)
			firstLine = string(runes[:prefixLen]) + deferredDescriptionTruncationSuffix
		}
		out[namespace] = firstLine
	}
	return out
}

// DeferredToolsStateFragment renders a with-descriptions hint and discards the
// checkpoint.
func DeferredToolsStateFragment(current map[string]string, previous map[string]string, previousKnown bool) Fragment {
	fragment, _, _ := DeferredToolsStateFragmentWithReport(current, previous, previousKnown, DeferredNamespacesWithDescriptions)
	return fragment
}

// DeferredToolsFragmentReport carries the deferred-namespace block sizes
// measured before and after the format's byte cap (Rust #47873). Snapshot
// reports a full catalog; delta reports only the changed entries.
type DeferredToolsFragmentReport struct {
	Snapshot         bool
	BeforeNamespaces int
	BeforeBytes      int
	AfterNamespaces  int
	AfterBytes       int
}

// DeferredToolsStateFragmentWithReport renders the fragment and returns the
// checkpoint the caller must persist plus the before/after measurements used by
// the deferred-tool telemetry histograms. Unchanged state returns a nil fragment
// and no report.
func DeferredToolsStateFragmentWithReport(current map[string]string, previous map[string]string, previousKnown bool, format DeferredNamespaceFormat) (Fragment, map[string]string, *DeferredToolsFragmentReport) {
	return NewDeferredToolsState(current, format).Render(previous, previousKnown)
}

// Render returns the update fragment, the checkpoint to persist, and the size
// report. A steady catalog emits nothing and keeps the previous checkpoint
// (Rust #65680).
func (s *DeferredToolsState) Render(previous map[string]string, previousKnown bool) (Fragment, map[string]string, *DeferredToolsFragmentReport) {
	if s == nil {
		return nil, nil, nil
	}
	var prior map[string]string
	if previousKnown {
		prior = previous
	}
	if prior != nil && len(prior) == len(s.namespaces) && s.steadyCatalog(prior) {
		return nil, prior, nil
	}
	current := cloneDeferredNamespaces(s.namespaces)
	var body string
	var report DeferredToolsFragmentReport
	switch {
	case prior == nil && len(current) == 0:
		return nil, current, nil
	case prior == nil:
		body, report = renderDeferredNamespaceGroups(
			[]deferredNamespaceGroup{{label: "Deferred tool namespaces", values: current}},
			current, nil, s.format,
		)
	default:
		// Earlier descriptions are still visible in this window.
		if s.format == DeferredNamespacesNamesOnly {
			for name, old := range prior {
				if !deferredWasOmitted(old) {
					if _, ok := current[name]; ok {
						current[name] = old
					}
				}
			}
		}
		added := map[string]string{}
		for name, description := range current {
			if old, ok := prior[name]; ok && deferredAlreadyShown(old, description) {
				continue
			}
			added[name] = description
		}
		removed := map[string]string{}
		for name, description := range prior {
			if _, ok := current[name]; ok {
				continue
			}
			if s.format == DeferredNamespacesNamesOnly || deferredIsHintMarker(description) {
				removed[name] = ""
			} else {
				removed[name] = description
			}
		}
		groups := []deferredNamespaceGroup{
			{label: "Added deferred tool namespaces", values: added},
			{label: "Removed deferred tool namespaces", values: removed},
		}
		// Preserve the ordinary default order for histories that have never used
		// the smaller hint. Tracked updates put removals first.
		var tracked map[string]string
		if s.format == DeferredNamespacesNamesOnly || deferredCheckpointUsesMarkers(prior) {
			tracked = prior
			groups[0], groups[1] = groups[1], groups[0]
		}
		body, report = renderDeferredNamespaceGroups(groups, current, tracked, s.format)
	}
	if s.format == DeferredNamespacesNamesOnly {
		for name, value := range current {
			if value == "" {
				current[name] = deferredListedNamesOnly
			}
		}
	}
	report.Snapshot = prior == nil
	return NewSimpleFragment(RoleDeveloper, "<tools>", "</tools>", body), current, &report
}

// steadyCatalog reports whether the catalog and format still show exactly what
// the checkpoint recorded, so the turn needs no hint update.
func (s *DeferredToolsState) steadyCatalog(previous map[string]string) bool {
	for name, old := range previous {
		description, ok := s.namespaces[name]
		if !ok {
			return false
		}
		if s.format == DeferredNamespacesNamesOnly {
			continue
		}
		if !deferredAlreadyShown(old, description) && old != deferredListedOnRestore && old != deferredOmittedOnRestore {
			return false
		}
	}
	return true
}

func deferredCheckpointUsesMarkers(previous map[string]string) bool {
	for _, value := range previous {
		if deferredIsHintMarker(value) {
			return true
		}
	}
	return false
}

type deferredNamespaceGroup struct {
	label  string
	values map[string]string
}

func renderDeferredNamespaceGroups(groups []deferredNamespaceGroup, current map[string]string, tracked map[string]string, format DeferredNamespaceFormat) (string, DeferredToolsFragmentReport) {
	emptyState := ""
	if len(current) == 0 {
		emptyState = noDeferredNamespacesRemain
	}
	framing := len("<tools>") + len("</tools>") + 1 + len(emptyState)
	fixedBytes := framing
	omissionReserve := 0
	namespacesTotal := 0
	nameBytes := 0
	descriptionBytes := 0
	for _, group := range groups {
		if len(group.values) == 0 {
			continue
		}
		fixedBytes += len(group.label) + len(":\n")
		omissionReserve += deferredToolsOmittedLineReserveBytes
		namespacesTotal += len(group.values)
		for name, description := range group.values {
			nameBytes += len("- ") + len(name) + len("\n")
			if description != "" {
				descriptionBytes += len(": ") + len(description)
			}
		}
	}
	report := DeferredToolsFragmentReport{
		BeforeNamespaces: namespacesTotal,
		BeforeBytes:      fixedBytes + nameBytes + descriptionBytes,
	}
	entryBudget := nonNegative(format.maxFragmentBytes() - fixedBytes)
	renderGroups := groups
	var entries []deferredNamespaceEntry
	if nameBytes > entryBudget && tracked != nil && len(groups) == 2 &&
		(format == DeferredNamespacesNamesOnly || len(groups[0].values) > 0) {
		// Try shorter headings first. If all names now fit, spend the remaining
		// space on descriptions during rollback.
		compact := []deferredNamespaceGroup{
			{label: "Removed", values: groups[0].values},
			{label: "Added", values: groups[1].values},
		}
		headings := 0
		for _, group := range compact {
			if len(group.values) > 0 {
				headings += len(group.label) + len(":\n")
			}
		}
		entryBudget = nonNegative(format.maxFragmentBytes() - (framing + headings))
		if nameBytes > entryBudget {
			return renderCompactDeferredChanges(previousNames(tracked), groups[1].values, current, format, report)
		}
		renderGroups = compact
		entries = renderCompactDeferredRows(compact, entryBudget-nameBytes)
	} else {
		entries = truncateDeferredNamespaceRows(groups, entryBudget, omissionReserve)
	}
	var rendered strings.Builder
	rendered.WriteByte('\n')
	kept := 0
	entryIndex := 0
	for _, group := range renderGroups {
		if len(group.values) == 0 {
			continue
		}
		rendered.WriteString(group.label)
		rendered.WriteString(":\n")
		omitted := 0
		for _, namespace := range sortedDeferredNamespaces(group.values) {
			var entry deferredNamespaceEntry
			if entryIndex < len(entries) {
				entry = entries[entryIndex]
			} else {
				entry = deferredNamespaceEntry{omitted: true}
			}
			entryIndex++
			if !entry.omitted {
				rendered.WriteString(entry.text)
				continue
			}
			omitted++
			if format == DeferredNamespacesNamesOnly || tracked != nil {
				if _, ok := current[namespace]; ok {
					old, oldKnown := tracked[namespace]
					current[namespace] = deferredOmittedCheckpoint(format, old, oldKnown && tracked != nil)
				}
			}
		}
		kept += len(group.values) - omitted
		if omitted > 0 {
			fmt.Fprintf(&rendered, "... %d additional namespaces omitted.\n", omitted)
		}
	}
	rendered.WriteString(emptyState)
	report.AfterNamespaces = kept
	report.AfterBytes = len("<tools>") + rendered.Len() + len("</tools>")
	return rendered.String(), report
}

// renderCompactDeferredChanges reports changes when even the shorter headings
// cannot hold every name. Removal rows take priority over either count: once a
// name leaves the checkpoint its disconnection can no longer be reported
// (Rust #65680).
func renderCompactDeferredChanges(previous map[string]string, added map[string]string, current map[string]string, format DeferredNamespaceFormat, report DeferredToolsFragmentReport) (string, DeferredToolsFragmentReport) {
	removed := make([]string, 0, len(previous))
	for name := range previous {
		if _, ok := current[name]; !ok {
			removed = append(removed, name)
		}
	}
	sort.Strings(removed)
	// Names previously shown in the hint get first claim on the space.
	sort.SliceStable(removed, func(left, right int) bool {
		return !deferredWasOmitted(previous[removed[left]]) && deferredWasOmitted(previous[removed[right]])
	})
	footer := ""
	if len(current) == 0 {
		footer = noDeferredNamespacesRemain
	}
	var body strings.Builder
	body.WriteByte('\n')
	framing := len("<tools>") + len("</tools>") + len(footer)
	maxBytes := format.maxFragmentBytes()
	kept := 0
	changes := []struct {
		verb  string
		names []string
	}{
		{verb: "Removed", names: removed},
		{verb: "Added", names: sortedDeferredNamespaces(added)},
	}
	for _, change := range changes {
		if len(change.names) == 0 {
			continue
		}
		heading := change.verb + ":\n"
		notice := func(count int) string { return fmt.Sprintf("%d more %s\n", count, strings.ToLower(change.verb)) }
		remaining := nonNegative(maxBytes - framing - body.Len() - len(heading))
		if change.verb == "Added" {
			rowBytes := 0
			for _, name := range change.names {
				rowBytes += len("- ") + len(name) + len("\n")
			}
			if rowBytes > remaining {
				remaining = nonNegative(remaining - len(notice(len(change.names))))
			}
		}
		first := true
		omitted := 0
		for _, name := range change.names {
			bytes := len("- ") + len(name) + len("\n")
			if bytes > remaining {
				omitted++
				if _, ok := current[name]; ok {
					old, oldKnown := previous[name]
					current[name] = deferredOmittedCheckpoint(format, old, oldKnown)
				}
				continue
			}
			if first {
				body.WriteString(heading)
				first = false
			}
			body.WriteString("- ")
			body.WriteString(name)
			body.WriteByte('\n')
			remaining -= bytes
			kept++
		}
		if omitted > 0 {
			if text := notice(omitted); framing+body.Len()+len(text) <= maxBytes {
				body.WriteString(text)
			}
		}
	}
	body.WriteString(footer)
	report.AfterNamespaces = kept
	report.AfterBytes = len("<tools>") + body.Len() + len("</tools>")
	return body.String(), report
}

func previousNames(previous map[string]string) map[string]string {
	if previous == nil {
		return map[string]string{}
	}
	return previous
}

func sortedDeferredNamespaces(values map[string]string) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func cloneDeferredNamespaces(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for name, description := range values {
		out[name] = description
	}
	return out
}

func nonNegative(value int) int {
	if value < 0 {
		return 0
	}
	return value
}

func equalStringMaps(left map[string]string, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}
