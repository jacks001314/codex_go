import io
p = 'features/features.go'
s = io.open(p, encoding='utf-8').read()
anchor = '''	// Rust (codex-rs/features/src/lib.rs #58890): restrict CLI resume of
	// attributed local threads to their creator.
	{Key: "cli_resume_account_check", Stage: StageUnderDevelopment, DefaultEnabled: false},'''
new = '''	// Rust (codex-rs/features/src/lib.rs #58890): restrict CLI resume of
	// attributed local threads to their creator.
	{Key: "cli_resume_account_check", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #70158: paginated history saves oversized MCP tool arguments as null
	// unless this flag is turned off, in which case the full arguments persist.
	{Key: "truncate_mcp_arguments", Stage: StageStable, DefaultEnabled: true},'''
assert anchor in s
s = s.replace(anchor, new, 1)
io.open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
