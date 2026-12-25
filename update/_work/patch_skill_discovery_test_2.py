import pathlib
p = pathlib.Path("appserver/skill_discovery_bounds_like_rust_test.go")
text = p.read_text(encoding="utf-8")
old_body = 'body := "---\nname: " + name + "\ndescription: " + description + "\n---\nbody\n"'
new_body = 'body := "---\\nname: " + name + "\\ndescription: " + description + "\\n---\\nbody\\n"'
assert old_body in text
text = text.replace(old_body, new_body)
old_meta = '[]byte("policy:\n  allow_implicit_invocation: false\n")'
new_meta = '[]byte("policy:\\n  allow_implicit_invocation: false\\n")'
if old_meta in text:
    text = text.replace(old_meta, new_meta)
p.write_text(text, encoding="utf-8", newline="\n")
print("fixed")
