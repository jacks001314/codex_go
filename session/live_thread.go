package session

import (
	"fmt"
	"sync"
)

// LiveThread is the persistence handle for one loaded thread. It serializes
// shutdown against store operations and owns the optional cross-process writer
// lock for histories that require a single writer.
type LiveThread struct {
	state     *liveThreadState
	release   bool
	closeOnce sync.Once
	closeErr  error
}

type liveThreadState struct {
	mu          sync.RWMutex
	store       *Store
	threadID    ThreadID
	historyMode string
	writer      *WriterLock
	closed      bool
	refs        int
	registered  bool
}

// liveThreadRegistry makes a process-owned writer visible to every Router
// serving the same session root. The daemon creates a Router per connection;
// without this registry a fork on a new connection mistakes the live writer
// owned by another connection for a cross-process writer conflict.
var liveThreadRegistry = struct {
	sync.RWMutex
	byKey map[string]*liveThreadState
}{byKey: map[string]*liveThreadState{}}

func liveThreadKey(store *Store, threadID ThreadID) string {
	if store == nil {
		return ""
	}
	return storeRootKey(store.Root()) + "\x00" + string(threadID)
}

func registerLiveThread(liveThread *LiveThread) {
	if liveThread == nil || liveThread.state == nil {
		return
	}
	state := liveThread.state
	key := liveThreadKey(state.store, state.threadID)
	if key == "" {
		return
	}
	liveThreadRegistry.Lock()
	state.mu.Lock()
	if !state.closed {
		liveThreadRegistry.byKey[key] = state
		state.registered = true
	}
	state.mu.Unlock()
	liveThreadRegistry.Unlock()
}

// LiveThread returns the process-owned live persistence handle for threadID
// under this store root. A nil result means the thread is not loaded by this
// process; another process may still own the on-disk writer.
func (s *Store) LiveThread(threadID ThreadID) *LiveThread {
	if s == nil {
		return nil
	}
	liveThreadRegistry.RLock()
	state := liveThreadRegistry.byKey[liveThreadKey(s, threadID)]
	liveThreadRegistry.RUnlock()
	if state == nil {
		return nil
	}
	return &LiveThread{state: state}
}

// LiveThreadInitGuard owns a newly opened handle until initialization commits.
// Callers should defer Discard and take ownership with Commit after all other
// initialization steps have succeeded.
type LiveThreadInitGuard struct {
	liveThread *LiveThread
}

func OpenLiveThread(store *Store, record *Record, retainWriter bool) (*LiveThreadInitGuard, error) {
	return openLiveThread(store, record, retainWriter, false)
}

// OpenLiveThreadWithProcessLease reuses a live handle already owned by this
// process. Daemon transports use it because Rust serves all connections from
// one process-wide ThreadManager; standalone routers keep the ordinary
// competing-writer behavior through OpenLiveThread.
func OpenLiveThreadWithProcessLease(store *Store, record *Record, retainWriter bool) (*LiveThreadInitGuard, error) {
	return openLiveThread(store, record, retainWriter, true)
}

func openLiveThread(store *Store, record *Record, retainWriter bool, reuseProcessLease bool) (*LiveThreadInitGuard, error) {
	if store == nil {
		return nil, fmt.Errorf("thread store is nil")
	}
	if record == nil {
		return nil, fmt.Errorf("%w: record is nil", ErrInvalidThreadID)
	}
	if err := validateThreadID(record.ID); err != nil {
		return nil, err
	}
	if reuseProcessLease {
		key := liveThreadKey(store, record.ID)
		liveThreadRegistry.Lock()
		if state := liveThreadRegistry.byKey[key]; state != nil {
			state.mu.Lock()
			if !state.closed {
				state.refs++
				state.mu.Unlock()
				liveThreadRegistry.Unlock()
				return &LiveThreadInitGuard{liveThread: &LiveThread{state: state, release: true}}, nil
			}
			state.mu.Unlock()
		}
		liveThreadRegistry.Unlock()
	}
	var writer *WriterLock
	var err error
	if retainWriter {
		writer, err = store.AcquireWriter(record.ID)
		if err != nil {
			return nil, err
		}
	}
	state := &liveThreadState{
		store:       store,
		threadID:    record.ID,
		historyMode: record.Metadata.HistoryMode,
		writer:      writer,
		refs:        1,
	}
	return &LiveThreadInitGuard{liveThread: &LiveThread{state: state, release: true}}, nil
}

func (g *LiveThreadInitGuard) LiveThread() *LiveThread {
	if g == nil {
		return nil
	}
	return g.liveThread
}

func (g *LiveThreadInitGuard) Commit() *LiveThread {
	if g == nil {
		return nil
	}
	liveThread := g.liveThread
	g.liveThread = nil
	registerLiveThread(liveThread)
	return liveThread
}

func (g *LiveThreadInitGuard) Discard() error {
	if g == nil || g.liveThread == nil {
		return nil
	}
	liveThread := g.liveThread
	g.liveThread = nil
	return liveThread.Close()
}

func (l *LiveThread) ThreadID() ThreadID {
	if l == nil || l.state == nil {
		return ""
	}
	return l.state.threadID
}

func (l *LiveThread) HistoryMode() string {
	if l == nil || l.state == nil {
		return ""
	}
	return l.state.historyMode
}

func (l *LiveThread) OwnsWriter() bool {
	if l == nil || l.state == nil {
		return false
	}
	l.state.mu.RLock()
	defer l.state.mu.RUnlock()
	return !l.state.closed && l.state.writer != nil
}

func (l *LiveThread) Read(includeArchived bool, includeHistory bool) (*Record, error) {
	if l == nil || l.state == nil {
		return nil, fmt.Errorf("%w: live thread is nil", ErrInvalidThreadID)
	}
	state := l.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed {
		return nil, l.closedError()
	}
	return state.store.Read(state.threadID, includeArchived, includeHistory)
}

func (l *LiveThread) Save(record *Record) error {
	if l == nil || l.state == nil {
		return fmt.Errorf("%w: live thread is nil", ErrInvalidThreadID)
	}
	if record == nil || record.ID != l.ThreadID() {
		return fmt.Errorf("%w: live thread %s cannot save record %v", ErrInvalidThreadID, l.ThreadID(), recordThreadID(record))
	}
	state := l.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed {
		return l.closedError()
	}
	return state.store.Save(record)
}

func (l *LiveThread) AppendItems(items []Item) (*Record, error) {
	if l == nil || l.state == nil {
		return nil, fmt.Errorf("%w: live thread is nil", ErrInvalidThreadID)
	}
	state := l.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed {
		return nil, l.closedError()
	}
	if len(items) == 0 {
		return state.store.Read(state.threadID, true, true)
	}
	return state.store.AppendItems(state.threadID, items)
}

// MutateRecord applies an atomic record mutation through the live persistence
// handle, keeping the same serialization as ordinary live appends and saves.
func (l *LiveThread) MutateRecord(mutate func(*Record) (bool, error)) (*Record, bool, error) {
	if l == nil || l.state == nil {
		return nil, false, fmt.Errorf("%w: live thread is nil", ErrInvalidThreadID)
	}
	state := l.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed {
		return nil, false, l.closedError()
	}
	return state.store.MutateRecord(state.threadID, mutate)
}

// MutateItems applies an atomic item update through the live persistence
// handle, keeping the same serialization as ordinary live appends.
func (l *LiveThread) MutateItems(mutate func([]Item) (bool, error)) (*Record, error) {
	if l == nil || l.state == nil {
		return nil, fmt.Errorf("%w: live thread is nil", ErrInvalidThreadID)
	}
	state := l.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed {
		return nil, l.closedError()
	}
	return state.store.MutateItems(state.threadID, mutate)
}

func (l *LiveThread) UpdateMetadata(patch *MetadataPatch, includeArchived bool) (*Record, error) {
	if l == nil || l.state == nil {
		return nil, fmt.Errorf("%w: live thread is nil", ErrInvalidThreadID)
	}
	state := l.state
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed {
		return nil, l.closedError()
	}
	return state.store.UpdateMetadata(state.threadID, patch, includeArchived)
}

func (l *LiveThread) Close() error {
	if l == nil || l.state == nil || !l.release {
		return nil
	}
	l.closeOnce.Do(func() {
		state := l.state
		key := liveThreadKey(state.store, state.threadID)
		var writer *WriterLock
		liveThreadRegistry.Lock()
		state.mu.Lock()
		if state.refs > 0 {
			state.refs--
		}
		if state.refs == 0 && !state.closed {
			state.closed = true
			writer = state.writer
			state.writer = nil
			if state.registered && liveThreadRegistry.byKey[key] == state {
				delete(liveThreadRegistry.byKey, key)
			}
			state.registered = false
		}
		state.mu.Unlock()
		liveThreadRegistry.Unlock()
		if writer != nil {
			l.closeErr = writer.Close()
		}
	})
	return l.closeErr
}

func (l *LiveThread) closedError() error {
	return fmt.Errorf("%w: live thread %s is closed", ErrConflict, l.ThreadID())
}

func recordThreadID(record *Record) ThreadID {
	if record == nil {
		return ""
	}
	return record.ID
}
