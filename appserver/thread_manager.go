package appserver

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"codex_go/attachmentstore"
	"codex_go/config"
	"codex_go/rollout"
	"codex_go/runtimeutil"
	"codex_go/session"
	"codex_go/turn"
)

// ThreadManager owns app-server state whose lifetime is scoped to a loaded
// thread. Router and RuntimeRouter share one instance so writer ownership,
// active turns, subscriptions, diffs, status, and terminal delivery cannot
// drift into independent registries.
type ThreadManager struct {
	turnsMu sync.Mutex
	active  map[string]*activeRuntimeTurn
	diffs   map[string]*runtimeutil.DiffTracker
	// capabilityDiscoveryV2 is retained for idle callers and replaced when a
	// new turn starts (Rust #53736 thread extension data).
	capabilityDiscoveryV2 map[string]*runtimeCapabilityDiscoveryV2Cache
	asyncCompaction       map[string]*asyncCompactionState
	// admittedTurns records reservations admitted by a request that already
	// held a dispatch-time permit when the drain gate closed (Rust
	// TurnAdmission permit retained by queued turn work).
	admittedTurns map[string]*TurnAdmissionPermit
	// admittedWork counts permits taken at dispatch that have not been released
	// yet, so a workspace pause waits for requests that are still preparing a
	// turn (Rust TurnAdmission's active watch).
	admittedWork int
	closing      bool
	// paused closes turn admission while a runtime-wide change (a workspace
	// switch) replaces credentials. Rust #57514 TurnAdmission.pause.
	paused bool
	// admissionResumeHooks run after a workspace pause reopens admission,
	// so work refused during the pause can retry (Rust #62537
	// TurnAdmission::admission_updates).
	admissionResumeHooks []func()
	turnWG               sync.WaitGroup

	ephemeralMu sync.RWMutex
	ephemeral   map[string]*session.Record
	// sharedEphemeral is set by transports that serve each connection with a
	// separate RuntimeRouter. Rust keeps ephemeral threads in the process-wide
	// local thread store; /side forks on one connection and starts its turn on
	// another, so the record must outlive the fork connection.
	sharedEphemeral *sharedEphemeralThreads

	subscriptionsMu sync.Mutex
	subscriptions   map[string]map[string]struct{}

	liveThreadsMu     sync.Mutex
	liveThreads       map[session.ThreadID]*managedLiveThread
	liveProjectionsMu sync.Mutex
	liveProjections   map[string]*liveThreadProjectionState
	// liveProjectionRolloutResolver answers whether a paginated thread has a
	// real rollout path, matching Rust ThreadState::set_listener.
	liveProjectionRolloutResolver func(string) bool
	// openLiveThreadHook is a test seam for deterministic writer-acquisition
	// timing. Production managers use the session writer locks.
	openLiveThreadHook func(store *session.Store, record *session.Record) (*session.LiveThreadInitGuard, error)
	// startupCleanupMu/startupCleanups track cancelled startup acquisitions whose
	// cleanup must wait for the pending writer before closing it (Rust #70552).
	startupCleanupMu   sync.Mutex
	startupCleanups    int
	startupCleanupDone chan struct{}
	// reuseProcessLiveThreads lets daemon connection routers lease the live
	// persistence handle held by another connection in the same process. Rust
	// has one process-wide ThreadManager for all daemon connections.
	reuseProcessLiveThreads bool
	// retainedHook runs after a live thread is retained, outside liveThreadsMu,
	// so the runtime can arm its idle lifecycle without re-entering the lock.
	retainedHook func(string)

	// guardianV3Ready, guardianV3TurnEnded and guardianV3Stopped follow the
	// Guardian v3 host (Rust guardian-v3 thread and turn lifecycle contributors,
	// #62135/#62372). The runtime installs them only when the host is enabled;
	// a retained thread starts its root worker, a finished turn wakes the
	// intake, and a released thread stops the root.
	guardianV3Ready     func(*session.Record)
	guardianV3TurnEnded func(string)
	guardianV3Stopped   func(string)

	// providerRoutes retains the model provider route each live thread started
	// with, so managed policy changes can be detected against it (Rust #44944
	// keeps the thread's resolved Config for the same purpose).
	providerRoutesMu sync.Mutex
	providerRoutes   map[session.ThreadID]threadModelProviderRoute

	// guardianMu guards the managed Guardian policy observation shared by
	// every thread (Rust #62496 ThreadRegistryState). A refresh pauses
	// registration between reserving its revision and publishing, and the
	// published revision orders startup loads and live updates.
	guardianMu                sync.Mutex
	guardianLoader            GuardianPolicyLoader
	guardianLastRevision      int64
	guardianPublished         *config.GuardianPolicySnapshot
	guardianPublishedRevision int64
	guardianRefreshActive     bool
	guardianRefreshDone       chan struct{}

	terminalMu sync.Mutex
	terminals  map[string]struct{}

	statusMu sync.Mutex
	status   *ThreadStatusManager

	attachmentStoreMu sync.RWMutex
	attachmentStore   attachmentstore.Store

	audioTranscriptProviderMu sync.RWMutex
	audioTranscriptProvider   session.AudioTranscriptProvider
}

type liveThreadProjectionState struct {
	mu         sync.Mutex
	projection *liveThreadProjection
}

type sharedEphemeralThreads struct {
	mu      sync.RWMutex
	records map[string]*session.Record
}

func newSharedEphemeralThreads() *sharedEphemeralThreads {
	return &sharedEphemeralThreads{records: map[string]*session.Record{}}
}

func (m *ThreadManager) setSharedEphemeralThreads(shared *sharedEphemeralThreads) {
	if m == nil {
		return
	}
	m.ephemeralMu.Lock()
	m.sharedEphemeral = shared
	m.ephemeralMu.Unlock()
}

func (m *ThreadManager) ephemeralStorage() (*sync.RWMutex, map[string]*session.Record) {
	m.ephemeralMu.RLock()
	shared := m.sharedEphemeral
	m.ephemeralMu.RUnlock()
	if shared != nil {
		return &shared.mu, shared.records
	}
	return &m.ephemeralMu, m.ephemeral
}

// ErrServerDraining is returned when graceful shutdown rejects new work. It
// keeps JSON-RPC invalid-request code -32600 and exposes the structured reason
// clients use to distinguish shutdown from ordinary invalid requests.
var ErrServerDraining = serverDrainingError{}

type serverDrainingError struct{}

func (serverDrainingError) Error() string {
	return "Server is draining; retry after reconnecting"
}

func (serverDrainingError) Unwrap() error {
	return session.ErrConflict
}

func (serverDrainingError) JSONRPCErrorData() map[string]any {
	return map[string]any{"reason": "serverShuttingDown"}
}

func NewThreadManager(status *ThreadStatusManager) *ThreadManager {
	if status == nil {
		status = NewThreadStatusManager()
	}
	return &ThreadManager{
		active:                map[string]*activeRuntimeTurn{},
		diffs:                 map[string]*runtimeutil.DiffTracker{},
		capabilityDiscoveryV2: map[string]*runtimeCapabilityDiscoveryV2Cache{},
		asyncCompaction:       map[string]*asyncCompactionState{},
		ephemeral:             map[string]*session.Record{},
		subscriptions:         map[string]map[string]struct{}{},
		liveThreads:           map[session.ThreadID]*managedLiveThread{},
		liveProjections:       map[string]*liveThreadProjectionState{},
		providerRoutes:        map[session.ThreadID]threadModelProviderRoute{},
		terminals:             map[string]struct{}{},
		status:                status,
		attachmentStore:       attachmentstore.InlineStore{},
	}
}

// SetAttachmentStore injects the storage-neutral attachment backend used by
// this thread manager. A nil store restores the inline passthrough default.
func (m *ThreadManager) SetAttachmentStore(store attachmentstore.Store) {
	if m == nil {
		return
	}
	m.attachmentStoreMu.Lock()
	m.attachmentStore = attachmentstore.StoreOrDefault(store)
	m.attachmentStoreMu.Unlock()
}

// AttachmentStore returns the injected attachment backend, or the inline
// passthrough store when no backend was configured.
func (m *ThreadManager) AttachmentStore() attachmentstore.Store {
	if m == nil {
		return attachmentstore.InlineStore{}
	}
	m.attachmentStoreMu.RLock()
	store := m.attachmentStore
	m.attachmentStoreMu.RUnlock()
	return attachmentstore.StoreOrDefault(store)
}

// SetAudioTranscriptProvider installs the host-owned cache used to pair final
// file-backed audio IDs with completed transcript text. A nil provider disables
// capture without changing the recordings.
func (m *ThreadManager) SetAudioTranscriptProvider(provider session.AudioTranscriptProvider) {
	if m == nil {
		return
	}
	m.audioTranscriptProviderMu.Lock()
	m.audioTranscriptProvider = provider
	m.audioTranscriptProviderMu.Unlock()
}

// AudioTranscriptProvider returns the current host transcript lookup.
func (m *ThreadManager) AudioTranscriptProvider() session.AudioTranscriptProvider {
	if m == nil {
		return nil
	}
	m.audioTranscriptProviderMu.RLock()
	provider := m.audioTranscriptProvider
	m.audioTranscriptProviderMu.RUnlock()
	return provider
}

func (m *ThreadManager) SetStatusManager(status *ThreadStatusManager) {
	if m == nil || status == nil {
		return
	}
	m.statusMu.Lock()
	m.status = status
	m.statusMu.Unlock()
}

func (m *ThreadManager) StatusManager() *ThreadStatusManager {
	if m == nil {
		return NewThreadStatusManager()
	}
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	if m.status == nil {
		m.status = NewThreadStatusManager()
	}
	return m.status
}

// notifyGuardianV3Stopped tells the host that these threads left the process.
// The runtime maps each thread onto its root and ignores non-roots.
func (m *ThreadManager) notifyGuardianV3Stopped(threadIDs []session.ThreadID) {
	hook := m.guardianV3StoppedHook()
	if hook == nil {
		return
	}
	for _, threadID := range threadIDs {
		hook(string(threadID))
	}
}

func (m *ThreadManager) guardianV3TurnEndedHook() func(string) {
	if m == nil {
		return nil
	}
	m.liveThreadsMu.Lock()
	defer m.liveThreadsMu.Unlock()
	return m.guardianV3TurnEnded
}

func (m *ThreadManager) guardianV3StoppedHook() func(string) {
	if m == nil {
		return nil
	}
	m.liveThreadsMu.Lock()
	defer m.liveThreadsMu.Unlock()
	return m.guardianV3Stopped
}

// SetGuardianV3Lifecycle installs the Guardian v3 host callbacks.
func (m *ThreadManager) SetGuardianV3Lifecycle(ready func(*session.Record), turnEnded func(string), stopped func(string)) {
	if m == nil {
		return
	}
	m.liveThreadsMu.Lock()
	m.guardianV3Ready = ready
	m.guardianV3TurnEnded = turnEnded
	m.guardianV3Stopped = stopped
	m.liveThreadsMu.Unlock()
}

func (m *ThreadManager) RetainLiveThread(store *session.Store, record *session.Record) error {
	return m.RetainLiveThreadContext(context.Background(), store, record)
}

// RetainLiveThreadContext opens persistence outside liveThreadsMu, then
// registers the thread. Rust #70552 moved startup persistence acquisition out
// of a held mutex; a cancelled waiter here leaves the pending acquisition with
// StartupPersistence so cleanup waits for it and discards the writer once.
func (m *ThreadManager) RetainLiveThreadContext(ctx context.Context, store *session.Store, record *session.Record) error {
	if m == nil || record == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m.HasLiveThread(record.ID) {
		return nil
	}
	persistence := session.NewStartupPersistence()
	if err := persistence.Acquire(ctx, func() (*session.LiveThreadInitGuard, error) {
		return m.openLiveThread(store, record)
	}); err != nil {
		if isStartupCancellation(err) {
			m.scheduleStartupCleanup(persistence)
		}
		return writerOwnershipError(err)
	}
	guard, err := persistence.Take(context.Background())
	if err != nil {
		return writerOwnershipError(err)
	}
	if guard == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		_ = guard.Discard()
		return writerOwnershipError(err)
	}
	defer func() { _ = guard.Discard() }()
	projectionRetention := m.resolveLiveThreadProjectionRetention(record)
	m.liveThreadsMu.Lock()
	if _, ok := m.liveThreads[record.ID]; ok {
		m.liveThreadsMu.Unlock()
		return nil
	}
	m.liveThreads[record.ID] = &managedLiveThread{persistence: guard.Commit()}
	m.retainLiveThreadProjectionWithRetention(string(record.ID), projectionRetention)
	hook := m.retainedHook
	guardianReady := m.guardianV3Ready
	m.liveThreadsMu.Unlock()
	if hook != nil {
		hook(string(record.ID))
	}
	if guardianReady != nil {
		guardianReady(record)
	}
	return nil
}

// EnableProcessLiveThreadReuse gives this manager daemon connection semantics.
func (m *ThreadManager) EnableProcessLiveThreadReuse() {
	if m == nil {
		return
	}
	m.liveThreadsMu.Lock()
	m.reuseProcessLiveThreads = true
	m.liveThreadsMu.Unlock()
}

func (m *ThreadManager) openLiveThread(store *session.Store, record *session.Record) (*session.LiveThreadInitGuard, error) {
	if m != nil && m.openLiveThreadHook != nil {
		return m.openLiveThreadHook(store, record)
	}
	retainWriter := threadUsesPaginatedHistory(record)
	if m.reusesProcessLiveThreads() {
		return session.OpenLiveThreadWithProcessLease(store, record, retainWriter)
	}
	return session.OpenLiveThread(store, record, retainWriter)
}

func isStartupCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// scheduleStartupCleanup runs the handoff cleanup off the request goroutine:
// the caller returned after cancellation, while the pending acquisition keeps
// owning its writer until StartupPersistence finishes and discards it.
func (m *ThreadManager) scheduleStartupCleanup(persistence *session.StartupPersistence) {
	if m == nil || persistence == nil {
		return
	}
	m.beginStartupCleanup()
	go func() {
		defer m.endStartupCleanup()
		_ = persistence.Discard()
	}()
}

func (m *ThreadManager) beginStartupCleanup() {
	m.startupCleanupMu.Lock()
	if m.startupCleanups == 0 {
		m.startupCleanupDone = make(chan struct{})
	}
	m.startupCleanups++
	m.startupCleanupMu.Unlock()
}

func (m *ThreadManager) endStartupCleanup() {
	m.startupCleanupMu.Lock()
	if m.startupCleanups > 0 {
		m.startupCleanups--
	}
	if m.startupCleanups == 0 && m.startupCleanupDone != nil {
		close(m.startupCleanupDone)
		m.startupCleanupDone = nil
	}
	m.startupCleanupMu.Unlock()
}

// waitStartupCleanups waits until all cancelled startup handoffs have finished
// acquiring and discarding their writers.
func (m *ThreadManager) waitStartupCleanups(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		m.startupCleanupMu.Lock()
		if m.startupCleanups == 0 {
			m.startupCleanupMu.Unlock()
			return nil
		}
		done := m.startupCleanupDone
		m.startupCleanupMu.Unlock()
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (m *ThreadManager) reusesProcessLiveThreads() bool {
	if m == nil {
		return false
	}
	m.liveThreadsMu.Lock()
	defer m.liveThreadsMu.Unlock()
	return m.reuseProcessLiveThreads
}

// LiveThreadRetention owns a persistence acquisition until initialization
// decides whether the thread really became live (Rust #45487
// LiveThreadInitGuard).
//
// Rust keeps the guard for the whole session initialization and only commits
// once it succeeds, so a failure after the writer was installed discards the
// writer instead of leaving it owned by a thread the client never received.
type LiveThreadRetention struct {
	manager *ThreadManager
	record  *session.Record
	guard   *session.LiveThreadInitGuard
	done    bool
}

// ReadRecord reads through the writer acquired by this resume. Writes committed
// by a previous writer before ownership transferred are visible here, so callers
// can restore from authoritative history instead of their pre-acquisition
// snapshot (Rust #49599).
func (retention *LiveThreadRetention) ReadRecord(includeArchived bool, includeHistory bool) (*session.Record, error) {
	if retention == nil || retention.done || retention.guard == nil || retention.guard.LiveThread() == nil {
		return nil, fmt.Errorf("%w: resume persistence is not held", session.ErrConflict)
	}
	return retention.guard.LiveThread().Read(includeArchived, includeHistory)
}

// AcquireLiveThreadRetention opens persistence for a thread that is about to
// become live. It returns nil when the thread is already retained.
func (m *ThreadManager) AcquireLiveThreadRetention(store *session.Store, record *session.Record) (*LiveThreadRetention, error) {
	return m.AcquireLiveThreadRetentionContext(context.Background(), store, record)
}

// AcquireLiveThreadRetentionContext opens persistence outside liveThreadsMu.
// A cancellation while the writer acquisition is pending hands the guard back
// to StartupPersistence and runs cleanup off the request goroutine; cleanup
// waits for that acquisition before discarding the writer (Rust #70552).
func (m *ThreadManager) AcquireLiveThreadRetentionContext(ctx context.Context, store *session.Store, record *session.Record) (*LiveThreadRetention, error) {
	if m == nil || record == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m.HasLiveThread(record.ID) {
		return nil, nil
	}
	persistence := session.NewStartupPersistence()
	if err := persistence.Acquire(ctx, func() (*session.LiveThreadInitGuard, error) {
		return m.openLiveThread(store, record)
	}); err != nil {
		if isStartupCancellation(err) {
			m.scheduleStartupCleanup(persistence)
		}
		return nil, writerOwnershipError(err)
	}
	guard, err := persistence.Take(context.Background())
	if err != nil {
		return nil, writerOwnershipError(err)
	}
	if guard == nil || guard.LiveThread() == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		_ = guard.Discard()
		return nil, writerOwnershipError(err)
	}
	if m.HasLiveThread(record.ID) {
		_ = guard.Discard()
		return nil, nil
	}
	return &LiveThreadRetention{manager: m, record: record, guard: guard}, nil
}

// Commit registers the acquired thread as live and hands its writer to the
// manager.
func (retention *LiveThreadRetention) Commit() {
	if retention == nil || retention.done {
		return
	}
	retention.done = true
	manager := retention.manager
	threadID := retention.record.ID
	projectionRetention := manager.resolveLiveThreadProjectionRetention(retention.record)
	manager.liveThreadsMu.Lock()
	if _, ok := manager.liveThreads[threadID]; ok {
		manager.liveThreadsMu.Unlock()
		_ = retention.guard.Discard()
		return
	}
	manager.liveThreads[threadID] = &managedLiveThread{persistence: retention.guard.Commit()}
	manager.retainLiveThreadProjectionWithRetention(string(threadID), projectionRetention)
	hook := manager.retainedHook
	guardianReady := manager.guardianV3Ready
	manager.liveThreadsMu.Unlock()
	if hook != nil {
		hook(string(threadID))
	}
	if guardianReady != nil {
		guardianReady(retention.record)
	}
}

// Discard releases the acquisition without retaining the thread.
func (retention *LiveThreadRetention) Discard() error {
	if retention == nil || retention.done {
		return nil
	}
	retention.done = true
	return retention.guard.Discard()
}

// SetThreadRetainedHook installs the callback that arms idle eviction after a
// thread becomes live (Rust #52081: persisted children created after a client
// disconnect still receive lifecycle listeners).
func (m *ThreadManager) SetThreadRetainedHook(hook func(string)) {
	if m == nil {
		return
	}
	m.liveThreadsMu.Lock()
	m.retainedHook = hook
	m.liveThreadsMu.Unlock()
}

func (m *ThreadManager) AcquireLifecycleWriters(store *session.Store, threadIDs []session.ThreadID) ([]*session.WriterLock, error) {
	if m == nil {
		return nil, fmt.Errorf("%w: thread manager is nil", ErrInvalidRequest)
	}
	m.liveThreadsMu.Lock()
	defer m.liveThreadsMu.Unlock()
	missing := make([]session.ThreadID, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		if liveThread := m.liveThreads[threadID]; liveThread == nil || !liveThread.persistence.OwnsWriter() {
			missing = append(missing, threadID)
		}
	}
	locks, err := store.AcquireWriters(missing)
	if err != nil {
		return nil, writerOwnershipError(err)
	}
	return locks, nil
}

// CloseLiveThreadsFor closes the managed writers for the listed threads while
// they are still registered. Callers use the outcome to decide whether the
// runtime can be forgotten; ReleaseLiveThreads then removes it.
func (m *ThreadManager) CloseLiveThreadsFor(threadIDs []session.ThreadID) error {
	if m == nil {
		return nil
	}
	m.liveThreadsMu.Lock()
	liveThreads := make([]*managedLiveThread, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		if liveThread := m.liveThreads[threadID]; liveThread != nil {
			liveThreads = append(liveThreads, liveThread)
		}
	}
	m.liveThreadsMu.Unlock()
	var firstErr error
	for i := len(liveThreads) - 1; i >= 0; i-- {
		if err := liveThreads[i].Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (m *ThreadManager) ReleaseLiveThreads(threadIDs []session.ThreadID) {
	if m == nil {
		return
	}
	m.turnsMu.Lock()
	for _, threadID := range threadIDs {
		delete(m.capabilityDiscoveryV2, string(threadID))
	}
	m.turnsMu.Unlock()
	for _, threadID := range threadIDs {
		m.shutdownAsyncCompaction(string(threadID))
	}
	m.liveThreadsMu.Lock()
	liveThreads := make([]*managedLiveThread, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		if liveThread := m.liveThreads[threadID]; liveThread != nil {
			liveThreads = append(liveThreads, liveThread)
			delete(m.liveThreads, threadID)
		}
	}
	m.liveThreadsMu.Unlock()
	m.clearModelProviderRoutes(threadIDs)
	for _, threadID := range threadIDs {
		m.releaseLiveThreadProjection(string(threadID))
	}
	for i := len(liveThreads) - 1; i >= 0; i-- {
		_ = liveThreads[i].Close()
	}
	m.notifyGuardianV3Stopped(threadIDs)
}

func (m *ThreadManager) CloseLiveThreads() error {
	if m == nil {
		return nil
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
	_ = m.waitStartupCleanups(cleanupCtx)
	cancelCleanup()
	m.liveThreadsMu.Lock()
	threadIDs := make([]session.ThreadID, 0, len(m.liveThreads))
	for threadID := range m.liveThreads {
		threadIDs = append(threadIDs, threadID)
	}
	sort.Slice(threadIDs, func(i, j int) bool { return threadIDs[i] < threadIDs[j] })
	liveThreads := make([]*managedLiveThread, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		liveThreads = append(liveThreads, m.liveThreads[threadID])
		delete(m.liveThreads, threadID)
	}
	m.liveThreadsMu.Unlock()
	m.turnsMu.Lock()
	for _, threadID := range threadIDs {
		delete(m.capabilityDiscoveryV2, string(threadID))
	}
	m.turnsMu.Unlock()
	for _, threadID := range threadIDs {
		m.shutdownAsyncCompaction(string(threadID))
	}
	m.clearModelProviderRoutes(threadIDs)
	for _, threadID := range threadIDs {
		m.releaseLiveThreadProjection(string(threadID))
	}
	var closeErr error
	for _, liveThread := range liveThreads {
		if err := liveThread.Close(); closeErr == nil && err != nil {
			closeErr = err
		}
	}
	m.notifyGuardianV3Stopped(threadIDs)
	return closeErr
}

// SetModelProviderRoute records the provider route a live thread started with.
func (m *ThreadManager) SetModelProviderRoute(threadID session.ThreadID, route threadModelProviderRoute) {
	if m == nil || strings.TrimSpace(string(threadID)) == "" {
		return
	}
	m.providerRoutesMu.Lock()
	if m.providerRoutes == nil {
		m.providerRoutes = map[session.ThreadID]threadModelProviderRoute{}
	}
	m.providerRoutes[threadID] = route
	m.providerRoutesMu.Unlock()
}

// ModelProviderRoute returns the retained provider route for a live thread.
func (m *ThreadManager) ModelProviderRoute(threadID session.ThreadID) (threadModelProviderRoute, bool) {
	if m == nil {
		return threadModelProviderRoute{}, false
	}
	m.providerRoutesMu.Lock()
	defer m.providerRoutesMu.Unlock()
	route, ok := m.providerRoutes[threadID]
	return route, ok
}

func (m *ThreadManager) clearModelProviderRoutes(threadIDs []session.ThreadID) {
	if m == nil || len(threadIDs) == 0 {
		return
	}
	m.providerRoutesMu.Lock()
	for _, threadID := range threadIDs {
		delete(m.providerRoutes, threadID)
	}
	m.providerRoutesMu.Unlock()
}

func (m *ThreadManager) LiveThreadCount() int {
	if m == nil {
		return 0
	}
	m.liveThreadsMu.Lock()
	defer m.liveThreadsMu.Unlock()
	return len(m.liveThreads)
}

func (m *ThreadManager) LiveThread(threadID session.ThreadID) *session.LiveThread {
	if m == nil || strings.TrimSpace(string(threadID)) == "" {
		return nil
	}
	m.liveThreadsMu.Lock()
	defer m.liveThreadsMu.Unlock()
	liveThread := m.liveThreads[threadID]
	if liveThread == nil {
		return nil
	}
	return liveThread.persistence
}

// HasLiveThread reports whether a thread is currently loaded in the manager,
// independent of whether its persistence writer has been opened (Rust's
// thread manager tracks the loaded thread itself).
func (m *ThreadManager) HasLiveThread(threadID session.ThreadID) bool {
	if m == nil || strings.TrimSpace(string(threadID)) == "" {
		return false
	}
	m.liveThreadsMu.Lock()
	defer m.liveThreadsMu.Unlock()
	return m.liveThreads[threadID] != nil
}

func (m *ThreadManager) WithRolloutRecorder(threadID session.ThreadID, open func() (*rollout.Recorder, error), apply func(*rollout.Recorder) error) (bool, error) {
	if m == nil || strings.TrimSpace(string(threadID)) == "" {
		return false, nil
	}
	m.liveThreadsMu.Lock()
	liveThread := m.liveThreads[threadID]
	m.liveThreadsMu.Unlock()
	if liveThread == nil {
		return false, nil
	}
	return true, liveThread.withRolloutRecorder(open, apply)
}

type managedLiveThread struct {
	persistence *session.LiveThread
	rolloutMu   sync.Mutex
	closed      bool
}

func (t *managedLiveThread) withRolloutRecorder(open func() (*rollout.Recorder, error), apply func(*rollout.Recorder) error) error {
	if t == nil {
		return fmt.Errorf("%w: managed live thread is nil", session.ErrConflict)
	}
	t.rolloutMu.Lock()
	defer t.rolloutMu.Unlock()
	if t.closed {
		return fmt.Errorf("%w: managed live thread is closed", session.ErrConflict)
	}
	if open == nil {
		return nil
	}
	recorder, err := open()
	if err != nil || recorder == nil {
		return err
	}
	if apply == nil {
		return recorder.Close()
	}
	applyErr := apply(recorder)
	flushErr := recorder.Flush()
	closeErr := recorder.Close()
	if applyErr != nil {
		return applyErr
	}
	if flushErr != nil {
		return flushErr
	}
	if closeErr != nil {
		return closeErr
	}
	return nil
}

func (t *managedLiveThread) Close() error {
	if t == nil {
		return nil
	}
	t.rolloutMu.Lock()
	if t.closed {
		t.rolloutMu.Unlock()
		return nil
	}
	t.closed = true
	t.rolloutMu.Unlock()

	var closeErr error
	if t.persistence != nil {
		if err := t.persistence.Close(); closeErr == nil && err != nil {
			closeErr = err
		}
	}
	return closeErr
}

// TurnAdmissionPermit proves that turn work was admitted before the server
// began draining (Rust TurnAdmission::admit). A transport takes one when it
// reads a mutating request, and the reservation it later makes keeps that
// permit so a drain that starts while the request is preparing does not
// cancel work the client already submitted. Releasing it (once the handler
// returns) lets a workspace pause observe that no admitted work is left.
type TurnAdmissionPermit struct {
	manager *ThreadManager
	once    sync.Once
}

// turnAdmissionBypassPermit stands in for a permit Rust never asks for: an
// explicit follow-up or a native child result finishes turn work its sender
// already admitted, so it may reserve and register while the server drains
// (Rust #62537 reserve_pending_work_turn's `admission = None`). It carries no
// manager, so releasing it is a no-op and it never counts as in-flight admitted
// work.
var turnAdmissionBypassPermit = &TurnAdmissionPermit{}

// errTurnAdmissionPaused rejects new work while a workspace pause replaces
// credentials. Automatic mailbox wakes keep their mail queued and retry it when
// the pause ends (Rust #62537 TurnAdmission::admission_updates).
var errTurnAdmissionPaused = jsonRPCInvalidRequest("Workspace change in progress; retry when it completes")

// Release drops the permit. It is safe to call more than once and on a nil
// permit.
func (p *TurnAdmissionPermit) Release() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if p.manager == nil {
			return
		}
		p.manager.turnsMu.Lock()
		if p.manager.admittedWork > 0 {
			p.manager.admittedWork--
		}
		p.manager.turnsMu.Unlock()
	})
}

// AdmitTurnWork takes an admission permit for a request the transport just
// read. It rejects the request once the drain gate closed or admission paused,
// matching Rust's dispatch-time TurnAdmission::admit.
func (m *ThreadManager) AdmitTurnWork() (*TurnAdmissionPermit, error) {
	if m == nil {
		return nil, fmt.Errorf("%w: thread manager is nil", ErrInvalidRequest)
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	if m.closing {
		return nil, ErrServerDraining
	}
	if m.paused {
		return nil, errTurnAdmissionPaused
	}
	m.admittedWork++
	return &TurnAdmissionPermit{manager: m}, nil
}

func (m *ThreadManager) ReserveTurn(threadID string) error {
	return m.reserveTurn(threadID, nil, false)
}

// ReserveTurnAdmitted reserves a turn for a request holding a dispatch-time
// permit, so a drain that started while the request was preparing does not
// reject it.
func (m *ThreadManager) ReserveTurnAdmitted(threadID string, permit *TurnAdmissionPermit) error {
	return m.reserveTurn(threadID, permit, false)
}

// ReserveTurnWithoutAdmission reserves turn work Rust starts without an
// admission permit: an explicit follow-up or a native child result finishing
// work the sender already admitted (Rust #62537). It may start while the
// server drains or while a workspace pause holds admission closed.
func (m *ThreadManager) ReserveTurnWithoutAdmission(threadID string) error {
	return m.reserveTurn(threadID, nil, true)
}

func (m *ThreadManager) reserveTurn(threadID string, permit *TurnAdmissionPermit, bypassAdmission bool) error {
	if m == nil {
		return fmt.Errorf("%w: thread manager is nil", ErrInvalidRequest)
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	if m.closing && !bypassAdmission && permit == nil {
		return ErrServerDraining
	}
	if m.paused && !bypassAdmission {
		return errTurnAdmissionPaused
	}
	if active := m.active[threadID]; active != nil {
		return fmt.Errorf("%w: thread %s already has active turn %s", session.ErrConflict, threadID, active.TurnID)
	}
	// Rust #62640 keeps the thread's discovery cache across turns; an explicit
	// InvalidateCapabilityDiscoveryV2Cache refreshes it on the next lookup.
	m.active[threadID] = &activeRuntimeTurn{ThreadID: threadID}
	switch {
	case permit != nil:
		if m.admittedTurns == nil {
			m.admittedTurns = make(map[string]*TurnAdmissionPermit)
		}
		m.admittedTurns[threadID] = permit
	case bypassAdmission:
		if m.admittedTurns == nil {
			m.admittedTurns = make(map[string]*TurnAdmissionPermit)
		}
		m.admittedTurns[threadID] = turnAdmissionBypassPermit
	default:
		delete(m.admittedTurns, threadID)
	}
	return nil
}

// turnAdmissionBypassedLocked reports whether the thread's reservation was made
// without admission, so the turn it prepared may register during a drain or a
// workspace pause (Rust #62537).
func (m *ThreadManager) turnAdmissionBypassedLocked(threadID string) bool {
	permit := m.admittedTurns[threadID]
	return permit != nil && permit.manager == nil
}

func (m *ThreadManager) RegisterTurn(threadID string, turnID string, cancel context.CancelFunc, startedAtMS int64, params *turn.TurnStartParams) error {
	return m.registerTurn(threadID, turnID, cancel, startedAtMS, params, false)
}

func (m *ThreadManager) RegisterTrackedTurn(threadID string, turnID string, cancel context.CancelFunc, startedAtMS int64, params *turn.TurnStartParams) error {
	return m.registerTurn(threadID, turnID, cancel, startedAtMS, params, true)
}

func (m *ThreadManager) registerTurn(threadID string, turnID string, cancel context.CancelFunc, startedAtMS int64, params *turn.TurnStartParams, tracked bool) error {
	if m == nil {
		if cancel != nil {
			cancel()
		}
		return fmt.Errorf("%w: thread manager is nil", ErrInvalidRequest)
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	// A reservation admitted before the drain gate closed keeps its permit, so
	// the turn it prepared still registers; everything else observes the gate
	// (Rust keeps the dispatch permit alive while queued turn work runs).
	bypassedAdmission := m.turnAdmissionBypassedLocked(threadID)
	if m.closing && !bypassedAdmission && (m.active[threadID] == nil || m.admittedTurns[threadID] == nil) {
		if cancel != nil {
			cancel()
		}
		return ErrServerDraining
	}
	if m.paused && !bypassedAdmission {
		if cancel != nil {
			cancel()
		}
		return errTurnAdmissionPaused
	}
	if active := m.active[threadID]; active != nil {
		if active.TurnID == "" {
			active.TurnID = turnID
			active.Cancel = cancel
			active.StartedAtMS = startedAtMS
			active.Params = cloneTurnStartParams(params)
			active.Timing = turn.NewTimingState()
			m.ensureDiffLocked(threadID, turnID)
			if tracked {
				m.turnWG.Add(1)
			}
			return nil
		}
		if cancel != nil {
			cancel()
		}
		return fmt.Errorf("%w: thread %s already has active turn %s", session.ErrConflict, threadID, active.TurnID)
	}
	// Rust #62640: registering a turn reuses the thread's inventory cache.
	m.active[threadID] = &activeRuntimeTurn{
		ThreadID: threadID, TurnID: turnID, Cancel: cancel, StartedAtMS: startedAtMS,
		Params: cloneTurnStartParams(params), Timing: turn.NewTimingState(),
	}
	m.ensureDiffLocked(threadID, turnID)
	if tracked {
		m.turnWG.Add(1)
	}
	return nil
}

func (m *ThreadManager) TurnWorkerDone() {
	if m != nil {
		m.turnWG.Done()
	}
}

func (m *ThreadManager) capabilityDiscoveryV2Cache(threadID string) *runtimeCapabilityDiscoveryV2Cache {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	if m.capabilityDiscoveryV2 == nil {
		m.capabilityDiscoveryV2 = map[string]*runtimeCapabilityDiscoveryV2Cache{}
	}
	cache := m.capabilityDiscoveryV2[threadID]
	if cache == nil {
		cache = newRuntimeCapabilityDiscoveryV2Cache()
		m.capabilityDiscoveryV2[threadID] = cache
	}
	return cache
}

// InvalidateCapabilityDiscoveryV2Cache marks every cached executor inventory
// for the thread for a reload on its next lookup (Rust #62640
// CodexThread::invalidate_executor_discovery). Loads already running keep the
// result their readers captured.
func (m *ThreadManager) InvalidateCapabilityDiscoveryV2Cache(threadID string) {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	threadID = strings.TrimSpace(threadID)
	m.turnsMu.Lock()
	cache := m.capabilityDiscoveryV2[threadID]
	m.turnsMu.Unlock()
	if cache == nil || cache.cache == nil {
		return
	}
	cache.cache.Invalidate()
}

// BeginShutdown atomically prevents new turns and takes ownership of every
// turn that has not begun terminal processing yet. Workers that already
// consumed their turn remain covered by WaitForTurnWorkers.
func (m *ThreadManager) BeginShutdown() []*activeRuntimeTurn {
	if m == nil {
		return nil
	}
	m.turnsMu.Lock()
	m.closing = true
	active := make([]*activeRuntimeTurn, 0, len(m.active))
	for threadID, runtimeTurn := range m.active {
		if clone := cloneActiveRuntimeTurn(runtimeTurn); clone != nil {
			active = append(active, clone)
		}
		delete(m.active, threadID)
		if runtimeTurn != nil && runtimeTurn.TurnID != "" {
			delete(m.diffs, activeTurnDiffKey(threadID, runtimeTurn.TurnID))
		}
	}
	m.turnsMu.Unlock()
	sort.Slice(active, func(i, j int) bool {
		if active[i].ThreadID == active[j].ThreadID {
			return active[i].TurnID < active[j].TurnID
		}
		return active[i].ThreadID < active[j].ThreadID
	})
	return active
}

func (m *ThreadManager) WaitForTurnWorkers(ctx context.Context) error {
	if m == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		m.turnWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *ThreadManager) IsClosing() bool {
	if m == nil {
		return true
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	return m.closing
}

// BeginDraining closes turn admission without taking or cancelling active
// turns. Shutdown uses it before waiting for in-flight requests so automatic
// continuations cannot start new work while the connection drains; a later
// BeginShutdown still owns and interrupts the remaining turns (Rust #43959).
func (m *ThreadManager) BeginDraining() {
	if m == nil {
		return
	}
	m.turnsMu.Lock()
	m.closing = true
	m.turnsMu.Unlock()
}

// TurnAdmissionPause keeps turn admission closed until Release is called. A
// dropped pause (released exactly once) restores the previous state.
type TurnAdmissionPause struct {
	manager *ThreadManager
	once    sync.Once
}

// Release allows new turns to start again.
func (p *TurnAdmissionPause) Release() {
	if p == nil || p.manager == nil {
		return
	}
	p.once.Do(func() {
		p.manager.turnsMu.Lock()
		p.manager.paused = false
		closing := p.manager.closing
		hooks := append([]func(){}, p.manager.admissionResumeHooks...)
		p.manager.turnsMu.Unlock()
		if closing {
			return
		}
		// Rust #62537 wakes subscribers of TurnAdmission::admission_updates so
		// queued work retries admission once the temporary pause ends.
		for _, hook := range hooks {
			hook()
		}
	})
}

// RegisterAdmissionResumeHook records a callback that runs after a workspace
// pause reopens turn admission (Rust #62537
// TurnAdmission::admission_updates).
func (m *ThreadManager) RegisterAdmissionResumeHook(hook func()) {
	if m == nil || hook == nil {
		return
	}
	m.turnsMu.Lock()
	m.admissionResumeHooks = append(m.admissionResumeHooks, hook)
	m.turnsMu.Unlock()
}

// PauseTurnAdmission prevents new turns from starting and waits up to ten
// seconds for the active turns to drain (Rust #57514 TurnAdmission::pause).
func (m *ThreadManager) PauseTurnAdmission(ctx context.Context) (*TurnAdmissionPause, error) {
	if m == nil {
		return nil, jsonRPCInvalidRequest("Turn admission is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.turnsMu.Lock()
	if m.closing || m.paused {
		m.turnsMu.Unlock()
		return nil, jsonRPCInvalidRequest("Runtime changes are already paused")
	}
	m.paused = true
	m.turnsMu.Unlock()
	pause := &TurnAdmissionPause{manager: m}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		m.turnsMu.Lock()
		drained := len(m.active) == 0 && m.admittedWork == 0
		m.turnsMu.Unlock()
		if drained {
			return pause, nil
		}
		select {
		case <-ctx.Done():
			pause.Release()
			return nil, jsonRPCInvalidRequest("Turn admission is unavailable")
		case <-deadline.C:
			pause.Release()
			return nil, jsonRPCInvalidRequest("Work is still starting; retry the workspace switch")
		case <-ticker.C:
		}
	}
}

// LiveThreadIDs lists the threads whose runtime is currently loaded.
func (m *ThreadManager) LiveThreadIDs() []session.ThreadID {
	if m == nil {
		return nil
	}
	m.liveThreadsMu.Lock()
	defer m.liveThreadsMu.Unlock()
	ids := make([]session.ThreadID, 0, len(m.liveThreads))
	for threadID := range m.liveThreads {
		ids = append(ids, threadID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (m *ThreadManager) UpdateTurn(threadID string, turnID string, apply func(*activeRuntimeTurn)) bool {
	if m == nil {
		return false
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	active := m.active[threadID]
	if active == nil || active.TurnID != turnID {
		return false
	}
	apply(active)
	return true
}

// TakePendingInitialInput atomically claims the unrecorded input for one live
// turn. The third result reports whether that turn was still registered; a
// false result means cleanup already won the race and owns the submission.
func (m *ThreadManager) TakePendingInitialInput(threadID string, turnID string) (*turn.TurnStartParams, int64, bool) {
	if m == nil {
		return nil, 0, false
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	active := m.active[strings.TrimSpace(threadID)]
	if active == nil || active.TurnID != strings.TrimSpace(turnID) {
		return nil, 0, false
	}
	pending := cloneTurnStartParams(active.PendingInitialInput)
	active.PendingInitialInput = nil
	return pending, active.StartedAtMS, true
}

func (m *ThreadManager) ActiveTurn(threadID string) *activeRuntimeTurn {
	if m == nil {
		return nil
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	return cloneActiveRuntimeTurn(m.active[strings.TrimSpace(threadID)])
}

// WaitTurnEnd waits until one registered turn leaves the active-turn slot so a
// caller that stopped a turn can report the work that actually stopped (Rust
// #61198 agent-tree suspension). The slot is cleared during the turn's own
// teardown, so this never shortens the turn: it only observes the handoff.
func (m *ThreadManager) WaitTurnEnd(ctx context.Context, threadID string, turnID string) error {
	if m == nil || strings.TrimSpace(turnID) == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	threadID = strings.TrimSpace(threadID)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for m.ActiveTurnID(threadID) == turnID {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// ActiveTurnID mirrors Rust #46305 (`ThreadState::active_turn_id`): callers
// that only need the active turn's identity must not pay for a turn snapshot,
// which clones the turn's start parameters and inputs.
func (m *ThreadManager) ActiveTurnID(threadID string) string {
	if m == nil {
		return ""
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	active := m.active[strings.TrimSpace(threadID)]
	if active == nil {
		return ""
	}
	return active.TurnID
}

func (m *ThreadManager) ActiveTurns() []*activeRuntimeTurn {
	if m == nil {
		return nil
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	out := make([]*activeRuntimeTurn, 0, len(m.active))
	for _, active := range m.active {
		if clone := cloneActiveRuntimeTurn(active); clone != nil {
			out = append(out, clone)
		}
	}
	return out
}

func (m *ThreadManager) ConsumeTurn(threadID string, turnID string, clearDiff bool) (*activeRuntimeTurn, bool) {
	if m == nil {
		return nil, false
	}
	m.turnsMu.Lock()
	active := m.active[threadID]
	if active == nil || active.TurnID != turnID {
		m.turnsMu.Unlock()
		return nil, false
	}
	delete(m.active, threadID)
	if clearDiff {
		delete(m.diffs, activeTurnDiffKey(threadID, active.TurnID))
	}
	m.turnsMu.Unlock()
	if hook := m.guardianV3TurnEndedHook(); hook != nil {
		hook(threadID)
	}
	return active, true
}

// ConsumeTurnTracked atomically transfers an active turn to a terminal worker.
// Shutdown either consumes the turn first or observes the worker in turnWG.
func (m *ThreadManager) ConsumeTurnTracked(threadID string, turnID string, clearDiff bool) (*activeRuntimeTurn, bool) {
	if m == nil {
		return nil, false
	}
	m.turnsMu.Lock()
	active := m.active[threadID]
	if active == nil || active.TurnID != turnID {
		m.turnsMu.Unlock()
		return nil, false
	}
	delete(m.active, threadID)
	if clearDiff {
		delete(m.diffs, activeTurnDiffKey(threadID, active.TurnID))
	}
	m.turnWG.Add(1)
	m.turnsMu.Unlock()
	if hook := m.guardianV3TurnEndedHook(); hook != nil {
		hook(threadID)
	}
	return active, true
}

// ConsumeTurnIf atomically takes the active turn only when accept approves it.
// Automatic wake reservations use it so an interrupt and the post-discovery
// revalidation cannot both consume the same reservation.
func (m *ThreadManager) ConsumeTurnIf(threadID string, turnID string, clearDiff bool, accept func(*activeRuntimeTurn) bool) (*activeRuntimeTurn, bool) {
	if m == nil || accept == nil {
		return nil, false
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	active := m.active[threadID]
	if active == nil || active.TurnID != turnID || !accept(active) {
		return nil, false
	}
	delete(m.active, threadID)
	if clearDiff {
		delete(m.diffs, activeTurnDiffKey(threadID, active.TurnID))
	}
	if hook := m.guardianV3TurnEndedHook(); hook != nil {
		hook(threadID)
	}
	return active, true
}

func (m *ThreadManager) DiffTracker(threadID string, turnID string) *runtimeutil.DiffTracker {
	if m == nil {
		return nil
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	return m.ensureDiffLocked(threadID, turnID)
}

func (m *ThreadManager) DiffSnapshot(threadID string, turnID string) string {
	if m == nil {
		return ""
	}
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	tracker := m.diffs[activeTurnDiffKey(threadID, turnID)]
	if tracker == nil || tracker.UnifiedDiff() == nil {
		return ""
	}
	return *tracker.UnifiedDiff()
}

func (m *ThreadManager) ClearDiff(threadID string, turnID string) {
	if m == nil {
		return
	}
	m.turnsMu.Lock()
	delete(m.diffs, activeTurnDiffKey(threadID, turnID))
	m.turnsMu.Unlock()
}

func (m *ThreadManager) ensureDiffLocked(threadID string, turnID string) *runtimeutil.DiffTracker {
	key := activeTurnDiffKey(threadID, turnID)
	tracker := m.diffs[key]
	if tracker == nil {
		tracker = runtimeutil.NewDiffTracker()
		m.diffs[key] = tracker
	}
	return tracker
}

func (m *ThreadManager) Subscribe(threadID string, connectionID string) {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	m.subscriptionsMu.Lock()
	defer m.subscriptionsMu.Unlock()
	connections := m.subscriptions[threadID]
	if connections == nil {
		connections = map[string]struct{}{}
		m.subscriptions[threadID] = connections
	}
	connections[connectionID] = struct{}{}
}

func (m *ThreadManager) Subscribers(threadID string) []string {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	m.subscriptionsMu.Lock()
	defer m.subscriptionsMu.Unlock()
	connections := m.subscriptions[threadID]
	out := make([]string, 0, len(connections))
	for connectionID := range connections {
		out = append(out, connectionID)
	}
	sort.Strings(out)
	return out
}

func (m *ThreadManager) Unsubscribe(threadID string, connectionID string) bool {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return false
	}
	connectionID = normalizeConnectionID(connectionID)
	m.subscriptionsMu.Lock()
	defer m.subscriptionsMu.Unlock()
	connections := m.subscriptions[threadID]
	if _, ok := connections[connectionID]; !ok {
		return false
	}
	delete(connections, connectionID)
	if len(connections) == 0 {
		delete(m.subscriptions, threadID)
	}
	return true
}

func (m *ThreadManager) ClearConnection(connectionID string) {
	if m == nil {
		return
	}
	connectionID = normalizeConnectionID(connectionID)
	m.subscriptionsMu.Lock()
	defer m.subscriptionsMu.Unlock()
	for threadID, connections := range m.subscriptions {
		delete(connections, connectionID)
		if len(connections) == 0 {
			delete(m.subscriptions, threadID)
		}
	}
}

// ThreadsForConnection returns the threads a connection is currently
// subscribed to, so callers can schedule idle work after clearing it.
func (m *ThreadManager) ThreadsForConnection(connectionID string) []string {
	if m == nil {
		return nil
	}
	connectionID = normalizeConnectionID(connectionID)
	m.subscriptionsMu.Lock()
	defer m.subscriptionsMu.Unlock()
	threads := make([]string, 0)
	for threadID, connections := range m.subscriptions {
		if _, ok := connections[connectionID]; ok {
			threads = append(threads, threadID)
		}
	}
	sort.Strings(threads)
	return threads
}

func (m *ThreadManager) ClearThread(threadID string) {
	if m == nil {
		return
	}
	m.subscriptionsMu.Lock()
	delete(m.subscriptions, strings.TrimSpace(threadID))
	m.subscriptionsMu.Unlock()
}

func (m *ThreadManager) ClearSubscriptions() {
	if m == nil {
		return
	}
	m.subscriptionsMu.Lock()
	clear(m.subscriptions)
	m.subscriptionsMu.Unlock()
}

func (m *ThreadManager) EphemeralRecord(threadID session.ThreadID, includeHistory bool) (*session.Record, bool) {
	if m == nil || strings.TrimSpace(string(threadID)) == "" {
		return nil, false
	}
	mu, records := m.ephemeralStorage()
	mu.RLock()
	record, ok := records[string(threadID)]
	if !ok || record == nil {
		mu.RUnlock()
		return nil, false
	}
	// Clone while the read lock is still held. The map entry points at mutable
	// record state that AppendEphemeralItems updates under the write lock; only
	// protecting the map lookup leaves the deep copy racing with those writes.
	clone := cloneRuntimeSessionRecord(record)
	mu.RUnlock()
	if !includeHistory {
		clone.Items = nil
	}
	return clone, true
}

func (m *ThreadManager) SaveEphemeralRecord(record *session.Record) bool {
	if m == nil || record == nil || strings.TrimSpace(string(record.ID)) == "" || !runtimeRecordEphemeral(record) {
		return false
	}
	clone := cloneRuntimeSessionRecord(record)
	clone.Metadata.Extra = ensureRecordExtra(clone.Metadata.Extra)
	clone.Metadata.Extra["ephemeral"] = true
	mu, records := m.ephemeralStorage()
	mu.Lock()
	if existing := records[string(clone.ID)]; existing != nil && len(clone.Items) == 0 && len(existing.Items) > 0 {
		clone.Items = cloneRuntimeSessionItems(existing.Items)
	}
	records[string(clone.ID)] = clone
	mu.Unlock()
	return true
}

func (m *ThreadManager) DeleteEphemeralRecord(threadID session.ThreadID) bool {
	if m == nil || strings.TrimSpace(string(threadID)) == "" {
		return false
	}
	mu, records := m.ephemeralStorage()
	mu.Lock()
	defer mu.Unlock()
	if _, ok := records[string(threadID)]; !ok {
		return false
	}
	delete(records, string(threadID))
	return true
}

// MutateEphemeralRecord applies mutate to a clone under the ephemeral record
// write lock and publishes the replacement atomically with concurrent appends.
func (m *ThreadManager) MutateEphemeralRecord(threadID session.ThreadID, mutate func(*session.Record) (bool, error)) (*session.Record, bool, error) {
	if m == nil || strings.TrimSpace(string(threadID)) == "" || mutate == nil {
		return nil, false, session.ErrThreadNotFound
	}
	mu, records := m.ephemeralStorage()
	mu.Lock()
	defer mu.Unlock()
	record, ok := records[string(threadID)]
	if !ok || record == nil {
		return nil, false, session.ErrThreadNotFound
	}
	// Mutate a clone so an error or a stale candidate cannot leave a partially
	// modified in-memory record behind.
	working := cloneRuntimeSessionRecord(record)
	changed, err := mutate(working)
	if err != nil {
		return nil, false, err
	}
	if changed {
		records[string(threadID)] = working
	}
	return cloneRuntimeSessionRecord(working), changed, nil
}

func (m *ThreadManager) AppendEphemeralItems(threadID session.ThreadID, items []session.Item) (*session.Record, bool) {
	if m == nil || strings.TrimSpace(string(threadID)) == "" {
		return nil, false
	}
	mu, records := m.ephemeralStorage()
	mu.Lock()
	defer mu.Unlock()
	record, ok := records[string(threadID)]
	if !ok || record == nil {
		return nil, false
	}
	now := time.Now().UTC()
	session.EnsureHistorySequences(record.Items)
	appendedStart := len(record.Items)
	appended := make([]session.Item, len(items))
	for i := range items {
		item := cloneRuntimeSessionItem(items[i])
		if item.CreatedAt.IsZero() {
			item.CreatedAt = now
		}
		appended[i] = item
	}
	record.Items = append(record.Items, appended...)
	session.EnsureAppendedHistorySequences(record.Items, appendedStart)
	for i := range appended {
		item := record.Items[appendedStart+i]
		record.UpdatedAt = item.CreatedAt
		record.RecencyAt = item.CreatedAt
		if strings.TrimSpace(record.Preview) == "" {
			// Rust #50462: prefer the delegated-task preview so an ephemeral
			// delegated thread is discoverable before any user follow-up.
			if preview, ok := session.DelegatedItemPreview(&item); ok {
				record.Preview = preview
			} else {
				record.Preview = runtimeSessionItemPreviewText(&item)
			}
		}
	}
	return cloneRuntimeSessionRecord(record), true
}

func (m *ThreadManager) ClearEphemeralRecords() {
	if m == nil {
		return
	}
	// Connection routers clear only their private fallback. Shared transport
	// records belong to the daemon and remain available to the next connection.
	m.ephemeralMu.Lock()
	clear(m.ephemeral)
	m.ephemeralMu.Unlock()
}

func (m *ThreadManager) ShutdownStatuses() []*ThreadStatusNotification {
	status := m.StatusManager()
	threadIDs := status.LoadedThreadIDs()
	notifications := make([]*ThreadStatusNotification, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		if notification := status.NoteThreadShutdown(threadID); notification != nil {
			notifications = append(notifications, notification)
		}
		status.RemoveThread(threadID)
	}
	return notifications
}

func (m *ThreadManager) ClaimTerminal(threadID string, turnID string) bool {
	if m == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return false
	}
	key := activeTurnDiffKey(threadID, turnID)
	m.terminalMu.Lock()
	defer m.terminalMu.Unlock()
	if _, ok := m.terminals[key]; ok {
		return false
	}
	m.terminals[key] = struct{}{}
	return true
}

func cloneActiveRuntimeTurn(active *activeRuntimeTurn) *activeRuntimeTurn {
	if active == nil {
		return nil
	}
	clone := *active
	clone.Params = cloneTurnStartParams(active.Params)
	if active.DaybreakResolution != nil {
		resolution := *active.DaybreakResolution
		clone.DaybreakResolution = &resolution
	}
	clone.PendingInitialInput = cloneTurnStartParams(active.PendingInitialInput)
	clone.TurnClientMetadata = cloneStringMap(active.TurnClientMetadata)
	clone.RequiredMCPServers = append([]string(nil), active.RequiredMCPServers...)
	clone.RequiredPlugins = append([]string(nil), active.RequiredPlugins...)
	return &clone
}

// recordHasOwnRolloutPath reports whether record carries a rollout path that
// belongs to this thread. A fork or spawned child may inherit the parent's
// rollout_path, which must not count as the child's own persistence (Rust
// CodexThread::rollout_path is Some only for the thread's own recorder).
func recordHasOwnRolloutPath(record *session.Record) bool {
	if record == nil || strings.TrimSpace(string(record.ID)) == "" {
		return false
	}
	value := strings.TrimSpace(stringFromMap(record.Metadata.Extra, "rollout_path"))
	if value == "" {
		return false
	}
	parsed, ok := rollout.ParseRolloutFileName(filepath.Base(value))
	return ok && strings.TrimSpace(parsed.ThreadID) == strings.TrimSpace(string(record.ID))
}

// liveThreadProjectionRetention mirrors the listener retention gate in Rust
// ThreadState::set_listener: paginated threads with their own rollout path use
// KeepLatestText; legacy, ephemeral, and path-less threads keep all text.
func liveThreadProjectionRetention(record *session.Record) completedAgentMessageRetention {
	if record == nil || threadRecordEphemeral(record) || !threadUsesPaginatedHistory(record) {
		return completedAgentMessageKeepAll
	}
	if recordHasOwnRolloutPath(record) {
		return completedAgentMessageKeepLatestText
	}
	return completedAgentMessageKeepAll
}

// SetLiveThreadProjectionRolloutResolver installs the router-owned rollout lookup
// used when a live listener decides whether completed agent text may be evicted.
func (m *ThreadManager) SetLiveThreadProjectionRolloutResolver(resolver func(string) bool) {
	if m == nil {
		return
	}
	m.liveProjectionsMu.Lock()
	m.liveProjectionRolloutResolver = resolver
	m.liveProjectionsMu.Unlock()
}

// resolveLiveThreadProjectionRetention calculates retention outside the
// liveThreadsMu and projection locks. The router resolver may inspect the
// manager's live-thread registry, so holding either lock here would deadlock.
func (m *ThreadManager) resolveLiveThreadProjectionRetention(record *session.Record) completedAgentMessageRetention {
	retention := liveThreadProjectionRetention(record)
	if retention == completedAgentMessageKeepLatestText || record == nil ||
		threadRecordEphemeral(record) || !threadUsesPaginatedHistory(record) {
		return retention
	}
	m.liveProjectionsMu.Lock()
	resolver := m.liveProjectionRolloutResolver
	m.liveProjectionsMu.Unlock()
	if resolver == nil || strings.TrimSpace(string(record.ID)) == "" {
		return completedAgentMessageKeepAll
	}
	if resolver(strings.TrimSpace(string(record.ID))) {
		return completedAgentMessageKeepLatestText
	}
	return completedAgentMessageKeepAll
}

func (m *ThreadManager) retainLiveThreadProjectionWithRetention(threadID string, retention completedAgentMessageRetention) {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	threadID = strings.TrimSpace(threadID)
	m.liveProjectionsMu.Lock()
	if m.liveProjections == nil {
		m.liveProjections = map[string]*liveThreadProjectionState{}
	}
	state := m.liveProjections[threadID]
	if state == nil {
		state = &liveThreadProjectionState{projection: liveAllItemsProjection()}
		m.liveProjections[threadID] = state
	}
	m.liveProjectionsMu.Unlock()
	state.mu.Lock()
	state.projection.setCompletedAgentMessageRetention(retention)
	state.mu.Unlock()
}

// retainLiveThreadProjection configures the per-thread projection when a live
// thread listener starts, mirroring Rust ThreadState::set_listener.
func (m *ThreadManager) retainLiveThreadProjection(threadID string, record *session.Record) {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	retention := m.resolveLiveThreadProjectionRetention(record)
	m.retainLiveThreadProjectionWithRetention(threadID, retention)
}

func (m *ThreadManager) liveProjectionForThread(threadID string) *liveThreadProjectionState {
	if m == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	m.liveProjectionsMu.Lock()
	defer m.liveProjectionsMu.Unlock()
	if m.liveProjections == nil {
		m.liveProjections = map[string]*liveThreadProjectionState{}
	}
	state := m.liveProjections[threadID]
	if state == nil {
		state = &liveThreadProjectionState{projection: liveAllItemsProjection()}
		m.liveProjections[threadID] = state
	}
	return state
}

func (m *ThreadManager) liveThreadProjectionSnapshot(threadID string, view TurnItemsView) *Turn {
	state := m.liveProjectionForThread(threadID)
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.projection.currentTurnSnapshot(view)
}

func (m *ThreadManager) liveThreadProjectionObserve(method NotificationMethod, params any) {
	if m == nil || params == nil {
		return
	}
	var threadID string
	switch n := params.(type) {
	case *TurnStartedNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *TurnCompletedNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *ItemStartedNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *ItemCompletedNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *AgentMessageDeltaNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *DeltaNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *ReasoningTextDeltaNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *ReasoningSummaryTextDeltaNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *ReasoningSummaryPartAddedNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *FileChangePatchUpdatedNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	case *ErrorNotification:
		if n != nil {
			threadID = n.ThreadID
		}
	}
	if threadID == "" {
		return
	}
	state := m.liveProjectionForThread(threadID)
	if state == nil {
		return
	}
	state.mu.Lock()
	state.projection.observe(method, params)
	state.mu.Unlock()
}

func (m *ThreadManager) releaseLiveThreadProjection(threadID string) {
	if m == nil {
		return
	}
	m.liveProjectionsMu.Lock()
	delete(m.liveProjections, strings.TrimSpace(threadID))
	m.liveProjectionsMu.Unlock()
}

func (m *ThreadManager) liveProjectionInProgressStartedAtMS(threadID string, turnID string, itemID string) (int64, bool) {
	state := m.liveProjectionForThread(threadID)
	if state == nil {
		return 0, false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.projection.inProgressStartedAtMS(turnID, itemID)
}

func (m *ThreadManager) liveProjectionHasInProgressItem(threadID string, turnID string, itemID string) bool {
	_, ok := m.liveProjectionInProgressStartedAtMS(threadID, turnID, itemID)
	return ok
}

func (m *ThreadManager) releaseLiveProjectionSavedMCPResults(threadID string, entries []ThreadItemEntry) {
	state := m.liveProjectionForThread(threadID)
	if state == nil {
		return
	}
	state.mu.Lock()
	state.projection.releaseSavedMCPResults(entries)
	state.mu.Unlock()
}
