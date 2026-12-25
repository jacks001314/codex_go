import pathlib
p = pathlib.Path('app/config_server_discovery_like_rust_test.go')
text = p.read_text(encoding='utf-8')
old = '\t"sync/atomic"\n\t"testing"\n'
new = '\t"sync/atomic"\n\t"testing"\n\t"time"\n'
assert old in text, "import anchor missing"
p = p.write_text(text.replace(old, new, 1), encoding='utf-8', newline='\n')
print("import added")
