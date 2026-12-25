import pathlib
p = pathlib.Path('sandbox/mxc/prepare_windows_like_rust_test.go')
text = p.read_text(encoding='utf-8')
text = text.replace('\t"codex_go/sandbox"\n', '', 1)
p.write_text(text, encoding='utf-8', newline='\n')
print('removed')
