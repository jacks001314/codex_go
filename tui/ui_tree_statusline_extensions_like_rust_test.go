package tui

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestUITreeTextMaxLinesLikeRust covers Rust b8498ada1c: a text block clamps
// after wrapping, leaves room for later column fields, and paints its ellipsis
// outside a hyperlink.
func TestUITreeTextMaxLinesLikeRust(t *testing.T) {
	const href = "https://example.com/build"
	tree, err := ParseUITree([]byte(`{"type":"box","props":{"direction":"col","gap":0},"children":[{"type":"link","props":{"href":"https://example.com/build"},"children":[{"type":"text","props":{"maxLines":2},"children":["123456789"]}]},"ok"]}`))
	if err != nil {
		t.Fatalf("ParseUITree(maxLines): %v", err)
	}
	lines := tree.Prepare().RenderLines(4, 3)
	if got := uiTreePlainRows(lines); strings.Join(got, "|") != "1234|567…|ok" {
		t.Fatalf("maxLines rows = %#v, want [1234 567… ok]", got)
	}
	if links := lines[1].Hyperlinks; len(links) != 1 || links[0].Start != 0 || links[0].End != 3 || links[0].Destination != href {
		t.Fatalf("clamped link ranges = %#v, want linked 567 and unlinked ellipsis", links)
	}
	for _, value := range []string{"0", "-1", "1.5", "null", "9007199254740992"} {
		input := `{"type":"text","props":{"maxLines":` + value + `},"children":[]}`
		if _, err := ParseUITree([]byte(input)); err == nil {
			t.Fatalf("invalid maxLines %s decoded", value)
		}
	}
}

// TestUITreeDirectionalBoxLikeRust covers Rust 163c555f18: box defaults to a
// vertical column and can explicitly select row layout.
func TestUITreeDirectionalBoxLikeRust(t *testing.T) {
	const defaultColumn = `{"type":"box","props":{"gap":1},"children":[{"type":"text","children":["A"]},{"type":"text","children":["B"]}]}`
	column := MustUITree([]byte(defaultColumn))
	if got := uiTreePlainRows(column.Prepare().RenderLines(4, 4)); strings.Join(got, "|") != "A||B" {
		t.Fatalf("default box rows = %#v, want [A empty B]", got)
	}
	for _, input := range []string{
		defaultColumn,
		`{"type":"box","props":{"direction":"col","gap":1},"children":["A","B"]}`,
	} {
		tree := MustUITree([]byte(input))
		encoded, err := json.Marshal(tree)
		if err != nil {
			t.Fatalf("marshal box %s: %v", input, err)
		}
		var got, want any
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(input), &want); err != nil {
			t.Fatal(err)
		}
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("box round trip = %s, want %s", gotJSON, wantJSON)
		}
	}
	row := MustUITree([]byte(`{"type":"box","props":{"direction":"row","gap":1},"children":[{"type":"text","children":["A"]},{"type":"text","children":["B"]}]}`))
	if got := uiTreePlainRows(row.Prepare().RenderLines(4, 2)); strings.Join(got, "|") != "A B" {
		t.Fatalf("row box rows = %#v, want [A B]", got)
	}
	for _, input := range []string{
		`{"type":"box","props":{},"children":[]}`,
		`{"type":"box","props":{"direction":"row"},"children":[]}`,
		`{"type":"box","props":{"direction":"col"},"children":[]}`,
		`{"type":"col","props":{},"children":[]}`,
		`{"type":"box","props":{"direction":"vertical","gap":0},"children":[]}`,
		`{"type":"box","props":{"gap":0,"justify":"end"},"children":[]}`,
		`{"type":"box","props":{"direction":"col","gap":0,"background":"red"},"children":[]}`,
		`{"type":"box","props":{"direction":"col","gap":0,"wrap":"wrap"},"children":[]}`,
	} {
		if _, err := ParseUITree([]byte(input)); err == nil {
			t.Fatalf("invalid column/box contract decoded: %s", input)
		}
	}
}

// TestUITreeFlexibleSpacerLikeRust covers Rust 8d8de8f693: sibling spacers
// share the remaining main-axis width before justification.
func TestUITreeFlexibleSpacerLikeRust(t *testing.T) {
	tree := MustUITree([]byte(`{"type":"box","props":{"direction":"row","gap":1},"children":["A",{"type":"spacer"},"B",{"type":"spacer"},"C"]}`))
	if got := uiTreePlainRows(tree.Prepare().RenderLines(10, 1)); strings.Join(got, "|") != "A    B   C" {
		t.Fatalf("spacer row = %#v, want [A    B   C]", got)
	}
	roundTrip, err := tree.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(roundTrip), `"type":"spacer"`) != 2 {
		t.Fatalf("spacers did not round-trip: %s", roundTrip)
	}
	vertical := MustUITree([]byte(`{"type":"box","props":{"direction":"row","gap":0},"children":[{"type":"col","props":{"gap":0},"children":["A",{"type":"spacer"},"B",{"type":"spacer"},"C"]},"1\n2\n3\n4\n5\n6"]}`))
	if got := uiTreePlainRows(vertical.Prepare().RenderLines(8, 6)); strings.Join(got, "|") != "A1| 2| 3|B4| 5|C6" {
		t.Fatalf("vertical spacer rows = %#v, want Rust's stretched column", got)
	}
}

// TestUITreeInlineBadgeLikeRust covers Rust 09b1cfd337: a badge is one
// sanitized single-line inline box with one-cell gutters and a semantic role.
func TestUITreeInlineBadgeLikeRust(t *testing.T) {
	tree := MustUITree([]byte(`{"type":"text","children":["A",{"type":"badge","props":{"color":"success"},"children":[" \u001b[31mok\u001b[0m \t \n"]},"B"]}`))
	lines := tree.Prepare().RenderLines(6, 2)
	if got := uiTreePlainRows(lines); strings.Join(got, "|") != "A ok B" {
		t.Fatalf("badge rows = %#v, want [A ok B]", got)
	}
	if len(lines[0].Spans) < 2 {
		t.Fatalf("badge spans = %#v, want a separately styled badge", lines[0].Spans)
	}
	found := false
	for _, span := range lines[0].Spans {
		if strings.Contains(span.Text, "ok") && span.Style.BadgeColor == UIBadgeSuccess {
			found = true
		}
	}
	if !found {
		t.Fatalf("badge spans = %#v, want success semantic role", lines[0].Spans)
	}
	styled := lines[0].RenderStyled("", ColorTrue)
	if !strings.Contains(styled, "\x1b[") || !strings.Contains(styled, "38;") {
		t.Fatalf("semantic badge did not resolve a foreground style: %q", styled)
	}
	for _, role := range []string{"secondary", "info", "success", "warning", "danger"} {
		if _, err := ParseUITree([]byte(`{"type":"badge","props":{"color":"` + role + `"},"children":["ok"]}`)); err != nil {
			t.Fatalf("badge role %q: %v", role, err)
		}
	}
	for _, props := range []string{`{"color":"unknown"}`, `{"color":null}`, `{"color":1}`, `{"extra":true}`} {
		input := `{"type":"badge","props":` + props + `,"children":["ok"]}`
		if _, err := ParseUITree([]byte(input)); err == nil {
			t.Fatalf("invalid badge props decoded: %s", input)
		}
	}
}

// TestUITreeBadgeChildrenCountTowardLimitsLikeRust pins Rust's special
// fixed-string child representation to the same whole-tree safety limits as
// ordinary string nodes.
func TestUITreeBadgeChildrenCountTowardLimitsLikeRust(t *testing.T) {
	badge := func(label string) map[string]any {
		return map[string]any{"type": "badge", "children": []any{label}}
	}
	mustTreeJSON(t, badge(strings.Repeat("x", UITreeMaxTextBytes)))
	if _, err := ParseUITree(mustJSON(t, badge(strings.Repeat("x", UITreeMaxTextBytes+1)))); err == nil {
		t.Fatal("badge label over the text limit decoded")
	}

	children := make([]any, 127)
	for index := range children {
		children[index] = badge("ok")
	}
	mustTreeJSON(t, map[string]any{"type": "text", "children": children})
	children = append(children, badge("ok"))
	if _, err := ParseUITree(mustJSON(t, map[string]any{"type": "text", "children": children})); err == nil {
		t.Fatal("badge string children did not count toward the node limit")
	}

	nested := any(badge("ok"))
	for range 15 {
		nested = map[string]any{"type": "bold", "children": []any{nested}}
	}
	mustTreeJSON(t, nested)
	if _, err := ParseUITree(mustJSON(t, map[string]any{"type": "bold", "children": []any{nested}})); err == nil {
		t.Fatal("badge string child did not count toward the depth limit")
	}
}

func uiTreePlainRows(lines []UILine) []string {
	rows := make([]string, len(lines))
	for index, line := range lines {
		rows[index] = strings.TrimRight(line.Text, " ")
	}
	return rows
}
