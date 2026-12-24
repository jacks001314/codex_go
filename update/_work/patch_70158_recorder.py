import io
p = 'rollout/rollout.go'
s = io.open(p, encoding='utf-8').read()

old = '''type Recorder struct {
	mu                  sync.Mutex
	path                string
	file                *os.File
	paginated           bool
	threadID            string
	nextOrdinal         uint64
	afterFlush          func(string)
	realtimeSyncPending bool
	directoriesToSync   []string
	directoriesResolved bool
}'''
new = '''type Recorder struct {
	mu                  sync.Mutex
	path                string
	file                *os.File
	paginated           bool
	threadID            string
	nextOrdinal         uint64
	afterFlush          func(string)
	realtimeSyncPending bool
	directoriesToSync   []string
	directoriesResolved bool
	// persistFullMCPArguments is the Rust #70158 `features.truncate_mcp_arguments`
	// opt-out: when set, oversized MCP tool arguments are persisted verbatim
	// instead of being replaced with JSON null.
	persistFullMCPArguments bool
}'''
assert old in s
s = s.replace(old, new, 1)

old2 = '''	// Path pins the created rollout file. The app server records a thread's
	// rollout path when the thread starts, so the recorder must write there even
	// when its own timestamp differs (Rust pins the filename through
	// `RolloutRecorderParams::Create::rollout_id_override`).
	Path string
}'''
new2 = '''	// Path pins the created rollout file. The app server records a thread's
	// rollout path when the thread starts, so the recorder must write there even
	// when its own timestamp differs (Rust pins the filename through
	// `RolloutRecorderParams::Create::rollout_id_override`).
	Path string
	// PersistFullMCPArguments keeps oversized MCP tool arguments in paginated
	// history instead of replacing them with JSON null (Rust #70158).
	PersistFullMCPArguments bool
}'''
assert old2 in s
s = s.replace(old2, new2, 1)

old3 = '''	recorder := &Recorder{
		path:                path,
		file:                file,
		paginated:           strings.EqualFold(strings.TrimSpace(params.HistoryMode), "paginated"),
		threadID:            params.ThreadID,
		directoriesToSync:   directoriesToSync,
		directoriesResolved: true,
	}'''
new3 = '''	recorder := &Recorder{
		path:                    path,
		file:                    file,
		paginated:               strings.EqualFold(strings.TrimSpace(params.HistoryMode), "paginated"),
		threadID:                params.ThreadID,
		directoriesToSync:       directoriesToSync,
		directoriesResolved:     true,
		persistFullMCPArguments: params.PersistFullMCPArguments,
	}'''
assert old3 in s
s = s.replace(old3, new3, 1)

old4 = '''func (r *Recorder) SetAfterFlush(callback func(string)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.afterFlush = callback
	r.mu.Unlock()
}'''
new4 = '''func (r *Recorder) SetAfterFlush(callback func(string)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.afterFlush = callback
	r.mu.Unlock()
}

// SetPersistFullMCPArguments applies the thread owner's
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
assert old4 in s
s = s.replace(old4, new4, 1)

old5 = '''	originalItem := item
	item = applyPersistedItemTruncation(item)'''
new5 = '''	originalItem := item
	r.mu.Lock()
	persistFullMCPArguments := r.persistFullMCPArguments
	r.mu.Unlock()
	item = applyPersistedItemTruncationWithPolicy(item, persistFullMCPArguments)'''
assert old5 in s
s = s.replace(old5, new5, 1)

io.open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
