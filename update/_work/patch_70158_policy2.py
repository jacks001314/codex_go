import io

p = 'rollout/persist_policy.go'
s = io.open(p, encoding='utf-8').read()

old = '''func applyPersistedItemTruncation(raw json.RawMessage) json.RawMessage {
	return applyPersistedItemTruncationWithPolicy(raw, false)
}

// applyPersistedItemTruncationWithPolicy is applyPersistedItemTruncation with
// the Rust #70158 `features.truncate_mcp_arguments=false` opt-out: oversized MCP
// tool arguments persist verbatim instead of being replaced with JSON null.
// Result and error bounds are unaffected, exactly like Rust's
// `truncate_mcp_tool_call`.
func applyPersistedItemTruncationWithPolicy(raw json.RawMessage, persistFullMCPArguments bool) json.RawMessage {
'''
new = '''func applyPersistedItemTruncation(raw json.RawMessage) json.RawMessage {
	return applyPersistedItemTruncationWithPolicy(raw, nil)
}

// applyPersistedItemTruncationWithPolicy is applyPersistedItemTruncation with
// the Rust #70158 `features.truncate_mcp_arguments=false` opt-out: oversized MCP
// tool arguments persist verbatim instead of being replaced with JSON null.
// Result and error bounds are unaffected, exactly like Rust's
// `truncate_mcp_tool_call`. resolvePersistFullMCPArguments is consulted lazily,
// and only for MCP tool call items, so callers pay for the lookup only when the
// policy can apply.
func applyPersistedItemTruncationWithPolicy(raw json.RawMessage, resolvePersistFullMCPArguments func() bool) json.RawMessage {
'''
assert old in s
s = s.replace(old, new, 1)

old2 = '''	case "McpToolCall":
		if !persistFullMCPArguments && truncatePersistedMCPArguments(item) {
			changed = true
		}'''
new2 = '''	case "McpToolCall":
		persistFullMCPArguments := resolvePersistFullMCPArguments != nil && resolvePersistFullMCPArguments()
		if !persistFullMCPArguments && truncatePersistedMCPArguments(item) {
			changed = true
		}'''
assert old2 in s
s = s.replace(old2, new2, 1)
io.open(p, 'w', encoding='utf-8', newline='\n').write(s)

p = 'rollout/rollout.go'
s = io.open(p, encoding='utf-8').read()

old3 = '''	// persistFullMCPArguments is the Rust #70158 `features.truncate_mcp_arguments`
	// opt-out: when set, oversized MCP tool arguments are persisted verbatim
	// instead of being replaced with JSON null.
	persistFullMCPArguments bool
}'''
new3 = '''	// persistFullMCPArguments is the Rust #70158 `features.truncate_mcp_arguments`
	// opt-out: when set, oversized MCP tool arguments are persisted verbatim
	// instead of being replaced with JSON null. persistFullMCPArgumentsLookup
	// resolves the same setting from the thread's configuration on demand, so
	// callers without an already-resolved config can install a lookup.
	persistFullMCPArguments       bool
	persistFullMCPArgumentsLookup func() bool
}'''
assert old3 in s
s = s.replace(old3, new3, 1)

old4 = '''// SetPersistFullMCPArguments applies the thread owner's
// `features.truncate_mcp_arguments` setting to this recorder (Rust #70158).
// Callers set it when opening a recorder for a thread whose configuration is
// already resolved.
func (r *Recorder) SetPersistFullMCPArguments(persist bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.persistFullMCPArguments = persist
	r.mu.Unlock()
}'''
new4 = '''// SetPersistFullMCPArguments applies the thread owner's
// `features.truncate_mcp_arguments` setting to this recorder (Rust #70158).
// Callers set it when opening a recorder for a thread whose configuration is
// already resolved.
func (r *Recorder) SetPersistFullMCPArguments(persist bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.persistFullMCPArguments = persist
	r.persistFullMCPArgumentsLookup = nil
	r.mu.Unlock()
}

// SetPersistFullMCPArgumentsLookup installs a lazy resolver for
// `features.truncate_mcp_arguments` (Rust #70158). It is consulted only when a
// paginated MCP tool call item is persisted.
func (r *Recorder) SetPersistFullMCPArgumentsLookup(lookup func() bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.persistFullMCPArgumentsLookup = lookup
	r.mu.Unlock()
}'''
assert old4 in s
s = s.replace(old4, new4, 1)

old5 = '''	originalItem := item
	r.mu.Lock()
	persistFullMCPArguments := r.persistFullMCPArguments
	r.mu.Unlock()
	item = applyPersistedItemTruncationWithPolicy(item, persistFullMCPArguments)'''
new5 = '''	originalItem := item
	item = applyPersistedItemTruncationWithPolicy(item, r.resolvePersistFullMCPArguments())'''
assert old5 in s
s = s.replace(old5, new5, 1)

old6 = '''func (r *Recorder) AppendItem(item Item) error {'''
new6 = '''// resolvePersistFullMCPArguments returns the recorder's
// `features.truncate_mcp_arguments` opt-out resolver, nil when the setting is
// not configured for this recorder.
func (r *Recorder) resolvePersistFullMCPArguments() func() bool {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	lookup := r.persistFullMCPArgumentsLookup
	persist := r.persistFullMCPArguments
	r.mu.Unlock()
	if lookup != nil {
		return lookup
	}
	if persist {
		return func() bool { return true }
	}
	return nil
}

func (r *Recorder) AppendItem(item Item) error {'''
assert old6 in s
s = s.replace(old6, new6, 1)

io.open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
