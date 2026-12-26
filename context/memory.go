package context

// MemoryContextFragment mirrors Rust core/src/context/memory.rs:
// `MemoryContextFragment::ReadInstructions` is a developer fragment whose
// content kind is `memories.instructions`, with no visible markers.
//
// The fragment body is already bounded by its producer (V2 chunks at 8,900
// bytes); Body returns the text unchanged so a chunk is never truncated a
// second time and every byte of the summary survives.
type MemoryContextFragment struct {
	Text string
}

// Role returns the fragment author role.
func (f *MemoryContextFragment) Role() string {
	return RoleDeveloper
}

// Markers returns the empty marker pair used by memory read instructions.
func (f *MemoryContextFragment) Markers() (string, string) {
	return "", ""
}

// Body returns the memory read instruction text.
func (f *MemoryContextFragment) Body() string {
	if f == nil {
		return ""
	}
	return f.Text
}

// ContentKind returns the memory read instruction classification.
func (f *MemoryContextFragment) ContentKind() string {
	return MemoryReadInstructionsKind
}
