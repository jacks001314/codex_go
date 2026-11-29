package tea

import (
	"strings"
	"testing"
)

func TestExploringFdSummarySkipsOptionValuesLikeRust(t *testing.T) {
	model := exploringModel()
	command := "fd --max-depth 1 --type f -e py . repro/scripts"
	model.applyItemStarted(startedCommandItem("fd-search", command), 0)
	model.applyItemCompleted(completedCommandItem("fd-search", command, ""))

	view := model.viewString()
	if !strings.Contains(view, "Explored") {
		t.Fatalf("completed fd command did not become explored history:\n%s", view)
	}
	if !strings.Contains(view, "Search . in scripts") {
		t.Fatalf("fd exploring summary did not identify the query and path:\n%s", view)
	}
	if strings.Contains(view, "Search 1 in f") {
		t.Fatalf("fd exploring summary treated option values as operands:\n%s", view)
	}
}
