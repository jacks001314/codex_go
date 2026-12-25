import pathlib
p = pathlib.Path('turn/tools_test.go')
text = p.read_text(encoding='utf-8')
anchor = 'func TestSkillReadPageHonorsEscapedAndMultibyteBudgetsLikeRust(t *testing.T) {'
test = '''// Rust #70550: the cursor fingerprint is computed once per resource and reused
// for each candidate offset while sizing a page, so every page from the same
// contents carries the same fingerprint and a different offset.
func TestSkillReadPageReusesCursorFingerprintLikeRust(t *testing.T) {
	contents := strings.Repeat("skill body line\\n", 200)
	fingerprint := skillToolFingerprint(contents)
	seenCursors := 0
	start := 0
	for {
		response, err := skillReadPage("skill://budget/SKILL.md", contents, nil, start, 512)
		if err != nil {
			t.Fatalf("skillReadPage(start=%d) error = %v", start, err)
		}
		if response.NextCursor == nil {
			break
		}
		seenCursors++
		cursorFingerprint, offsetText, ok := strings.Cut(*response.NextCursor, ":")
		if !ok {
			t.Fatalf("cursor %q is missing its offset", *response.NextCursor)
		}
		if cursorFingerprint != fingerprint {
			t.Fatalf("cursor fingerprint = %q, want the reused %q", cursorFingerprint, fingerprint)
		}
		next, err := parseSkillToolCursor(response.NextCursor, contents, "skills.read")
		if err != nil {
			t.Fatalf("parseSkillToolCursor() error = %v", err)
		}
		if strconv.Itoa(next) != offsetText {
			t.Fatalf("cursor offset = %q, want %d", offsetText, next)
		}
		start = next
	}
	if seenCursors == 0 {
		t.Fatal("pagination never produced a cursor")
	}
}

'''
assert anchor in text
text = text.replace(anchor, test + anchor, 1)
p.write_text(text, encoding='utf-8', newline='\n')
print('test added')
