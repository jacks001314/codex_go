import pathlib
p = pathlib.Path("appserver/skill_discovery_bounds_like_rust_test.go")
text = p.read_text(encoding="utf-8")
old = '\t\tt.Fatal("a later enabled name rule must re-enable the skill")\n\t}}\n'
new = '\t\tt.Fatal("a later enabled name rule must re-enable the skill")\n\t}\n}\n'
assert old in text
p.write_text(text.replace(old, new), encoding="utf-8", newline="\n")
print("fixed")
