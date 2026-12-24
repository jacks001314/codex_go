import io
p = 'rollout/persist_policy.go'
s = io.open(p, encoding='utf-8').read()

old = '''func applyPersistedItemTruncation(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}'''
new = '''func applyPersistedItemTruncation(raw json.RawMessage) json.RawMessage {
	return applyPersistedItemTruncationWithPolicy(raw, false)
}

// applyPersistedItemTruncationWithPolicy is applyPersistedItemTruncation with
// the Rust #70158 `features.truncate_mcp_arguments=false` opt-out: oversized MCP
// tool arguments persist verbatim instead of being replaced with JSON null.
// Result and error bounds are unaffected, exactly like Rust's
// `truncate_mcp_tool_call`.
func applyPersistedItemTruncationWithPolicy(raw json.RawMessage, persistFullMCPArguments bool) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}'''
assert old in s
s = s.replace(old, new, 1)

old2 = '''	case "McpToolCall":
		if truncatePersistedMCPArguments(item) {
			changed = true
		}'''
new2 = '''	case "McpToolCall":
		if !persistFullMCPArguments && truncatePersistedMCPArguments(item) {
			changed = true
		}'''
assert old2 in s
s = s.replace(old2, new2, 1)
io.open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
