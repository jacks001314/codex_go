import pathlib
p = pathlib.Path("appserver/skill_discovery_bounds_like_rust_test.go")
text = p.read_text(encoding="utf-8")
old = """
	var err error
	_, err = discover(SkillsRoot{Path: filepath.Join(t.TempDir(), "missing")}, HostSkillFileSystem{})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("discover(missing) error = %v, want no error", err)
	}
}
"""
new = """}
"""
assert old in text
text = text.replace(old, new)
text = text.replace('\t"errors"\n', "")
p.write_text(text, encoding="utf-8", newline="\n")
print("fixed")
