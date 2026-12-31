package appserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"codex_go/agent"
	"codex_go/compact"
	"codex_go/config"
	"codex_go/eventmap"
	"codex_go/gitutil"
	"codex_go/mcp"
	"codex_go/memories"
	"codex_go/model"
	"codex_go/realtime"
	"codex_go/rollout"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/state"
	"codex_go/telemetry"
	"codex_go/utils"

	"github.com/google/uuid"
)

type Router struct {
	store      *session.Store
	now        func() time.Time
	spawnGraph agent.Store
	threads    *ThreadManager
	state      *state.StateRuntime
	// turnMetadata stages per-turn facts from committed thread history (Rust
	// #66364). It is nil until the router is given a state runtime.
	turnMetadata *TurnMetadataCache
	// modelIDs is the session alias authority the runtime installs when it owns
	// a thread store (Rust #65438). Forks created through the lower-level
	// router copy aliases from it.
	modelIDs state.SessionModelIDStore
	// retainClientDeveloperMessages reports whether client-authored developer
	// messages should be marked in persisted rollout history (#38243). The
	// lower-level Router is feature-agnostic, so the runtime installs this
	// predicate.
	retainClientDeveloperMessages func() bool
	// persistFullMCPArguments reports whether the thread's
	// `features.truncate_mcp_arguments` opt-out keeps oversized MCP tool
	// arguments in paginated history instead of replacing them with JSON null
	// (Rust #70158). The lower-level Router is feature-agnostic, so the runtime
	// installs this predicate.
	persistFullMCPArguments func(threadID session.ThreadID) bool
	// resumeModelProviderCheck, when installed by the runtime, validates the
	// provider a resume would use before any override rewrites the thread's
	// settings (Rust #57840's ConfigManager::load_for_resume).
	resumeModelProviderCheck func(record *session.Record, params *ThreadResumeParams) error
	// resumeAccountCheck, when installed by the runtime, rejects a CLI resume of
	// a thread attributed to another ChatGPT account or workspace (Rust #58890).
	resumeAccountCheck func(record *session.Record, clientName string) error
	// localSessionGate, when installed by the runtime, reports why managed
	// requirements forbid initializing a session on this device (Rust #65609
	// Session::initialize). Loaded threads keep running and reading saved
	// history stays available.
	localSessionGate func() error
	// daybreakProgramPropagationEnrollment decides whether a newly started root
	// thread joins the Daybreak propagation experiment (Rust #62879). The
	// runtime installs it with the thread-start config and managed requirements.
	daybreakProgramPropagationEnrollment func(params *ThreadStartParams) bool
	// daybreakEnrollments keeps the Daybreak propagation enrollment this router
	// observed for live threads. Rust #62879 stores it in the loaded thread's
	// extension data, never in the rollout, so the map is dropped when a thread
	// unloads and stored reads report null.
	daybreakEnrollmentMu sync.Mutex
	daybreakEnrollments  map[session.ThreadID]bool
	// tracer, when set by the runtime that built the OTEL provider, instruments
	// every request with Rust's `app_server.request` span.
	tracer *telemetry.Tracer
	// requestTransport names the app-server transport serving this router. Rust
	// stamps it as `rpc.transport` on the request span; the in-process path uses
	// "in-process" (app_server_tracing.rs).
	requestTransport string
	// messageBoardCleanup, when installed by the runtime, removes the shared
	// discussion boards owned by permanently deleted thread roots. It mirrors
	// Rust's local thread store `thread_data_cleanup` callback, which runs
	// regardless of whether the message-board feature is currently enabled.
	messageBoardCleanup func(threadIDs []session.ThreadID) error
	// backendDeleteAck, when installed by the runtime, gate local thread
	// deletion on a ChatGPT backend acknowledgment before any local cleanup
	// (Rust #70230). It is only invoked when the runtime enables
	// features.backend_first_thread_delete and skips ineligible accounts when
	// disabled or inapplicable.
	backendDeleteAck func(ctx context.Context, threadIDs []session.ThreadID) error
	// creatorIdentity captures the authenticated ChatGPT user/account when a
	// thread or fork is created (Rust #47113). Nil leaves both fields absent.
	creatorIdentity func() (userID string, accountID string)
	// defaultHistoryMode is the store's history-mode default for a new
	// non-ephemeral thread (Rust ThreadStore::default_history_mode). The bare
	// Router keeps the compatibility default; the runtime installs Paginated
	// for the local store (Rust #47900).
	defaultHistoryMode ThreadHistoryMode
	// deferThreadStartRollout lets the RuntimeRouter create the rollout after
	// thread/start finalizes config, instructions and originator metadata, so
	// the rollout's session_meta reflects the final thread rather than the
	// provisional request-only values.
	deferThreadStartRollout bool
	historyInitMu           sync.RWMutex
	// historyInitializations classifies the runtime that currently owns each
	// loaded thread. Persisted records seed the value, while cold resumes and
	// forks override it for this runtime without rewriting history metadata.
	historyInitializations map[session.ThreadID]session.HistoryInitialization
}

// SetTracer installs the OTEL tracer used for request spans (Rust instruments
// each app-server request with an `app_server.request` span carrying the RPC
// method).
func (r *Router) SetTracer(tracer *telemetry.Tracer) {
	if r == nil {
		return
	}
	r.tracer = tracer
}

// SetMessageBoardCleanup installs the hook that removes the shared discussion
// boards owned by permanently deleted thread roots (Rust's local thread store
// `thread_data_cleanup` callback).
func (r *Router) SetMessageBoardCleanup(cleanup func(threadIDs []session.ThreadID) error) {
	if r == nil {
		return
	}
	r.messageBoardCleanup = cleanup
}

// SetLocalSessionGate installs the managed-requirements gate that rejects
// initializing a session on this device (Rust #65609).
func (r *Router) SetLocalSessionGate(gate func() error) {
	if r == nil {
		return
	}
	r.localSessionGate = gate
}

// checkLocalSessionAllowed rejects a thread this device may not initialize.
func (r *Router) checkLocalSessionAllowed() error {
	if r == nil || r.localSessionGate == nil {
		return nil
	}
	return r.localSessionGate()
}

func (r *Router) SetCreatorIdentity(identity func() (string, string)) {
	if r == nil {
		return
	}
	r.creatorIdentity = identity
}

// SetRequestTransport stamps the transport name the request span reports. The
// stdio, unix-socket, and websocket servers install their own name; a router
// used in process keeps Rust's "in-process" default.
func (r *Router) SetRequestTransport(transport string) {
	if r == nil {
		return
	}
	r.requestTransport = strings.TrimSpace(transport)
}

// defaultRequestTransport mirrors app_server_tracing.rs::typed_request_span for
// in-process callers, which stamp the transport as "in-process".
const defaultRequestTransport = "in-process"

// startRequestSpan starts Rust's `app_server.request` span, or returns nil when
// tracing is off.
func (r *Router) startRequestSpan(request *Request) *telemetry.Span {
	if r == nil {
		return nil
	}
	return startRequestSpan(r.tracer, request, r.requestTransport)
}

// startRequestSpan copies app_server_tracing.rs::app_server_request_span_template:
// the RPC method becomes the span name (Rust's `otel.name` field), the kind is
// `server`, and the RPC and connection identity are recorded as attributes.
func startRequestSpan(tracer *telemetry.Tracer, request *Request, transport string) *telemetry.Span {
	if tracer == nil || request == nil {
		return nil
	}
	if strings.TrimSpace(transport) == "" {
		transport = defaultRequestTransport
	}
	method := string(request.Method)
	span := tracer.StartSpanWithKind(method, telemetry.SpanKindServer, map[string]string{
		"rpc.system":               "jsonrpc",
		"rpc.method":               method,
		"rpc.transport":            transport,
		"rpc.request_id":           request.ID.String(),
		"app_server.connection_id": request.normalizedConnectionID(),
		"app_server.api_version":   "v2",
	})
	// The request span continues an inbound trace when the client attached one,
	// otherwise the process's TRACEPARENT trace
	// (app_server_tracing.rs::attach_parent_context).
	if request.Trace != nil && strings.TrimSpace(request.Trace.Traceparent) != "" {
		context, ok := telemetry.ParseTraceContext(request.Trace.Traceparent, request.Trace.Tracestate)
		if !ok || !span.SetParentContext(context) {
			slog.Warn("ignoring invalid inbound request trace carrier",
				"rpc_method", method, "rpc_request_id", request.ID.String())
		}
	} else if context, ok := telemetry.TraceContextFromEnv(); ok {
		span.SetParentContext(context)
	}
	return span
}

func NewRouter(store *session.Store) *Router {
	threads := NewThreadManager(nil)
	router := &Router{
		store:                  store,
		now:                    time.Now,
		threads:                threads,
		defaultHistoryMode:     ThreadHistoryLegacy,
		historyInitializations: map[session.ThreadID]session.HistoryInitialization{},
		daybreakEnrollments:    map[session.ThreadID]bool{},
	}
	if store != nil {
		codexHome := codexHomeFromSessionStore(store)
		store.SetPhysicalHistoryResolver(func(position session.HistoryPosition) (*session.ResolvedPhysicalHistory, error) {
			items, turns, err := rollout.ResolveHistoryPrefix(codexHome, rollout.HistoryPosition{
				ThreadID: string(position.ThreadID), EndOrdinalExclusive: position.EndOrdinalExclusive, EndByteOffset: position.EndByteOffset,
			})
			if err != nil {
				return nil, err
			}
			return &session.ResolvedPhysicalHistory{Items: items, RolloutTurns: turns}, nil
		})
	}
	return router
}

// SetDefaultHistoryMode selects the history mode for thread/start requests
// that omit historyMode. Rust #47900 gives the local store a paginated default
// while preserving explicit legacy selection.
func (r *Router) SetDefaultHistoryMode(mode ThreadHistoryMode) {
	if r == nil {
		return
	}
	switch mode {
	case ThreadHistoryLegacy, ThreadHistoryPaginated:
		r.defaultHistoryMode = mode
	}
}

// setDaybreakProgramPropagationEnrollment records whether a thread in this
// router joined the Daybreak propagation experiment (Rust #62879 enrollment
// lives on the loaded thread, not in the rollout). A nil enrollment records
// false: a stored or cold thread never re-enters the experiment.
func (r *Router) setDaybreakProgramPropagationEnrollment(threadID session.ThreadID, enrolled *bool) {
	if r == nil || strings.TrimSpace(string(threadID)) == "" {
		return
	}
	value := false
	if enrolled != nil {
		value = *enrolled
	}
	r.daybreakEnrollmentMu.Lock()
	if r.daybreakEnrollments == nil {
		r.daybreakEnrollments = map[session.ThreadID]bool{}
	}
	r.daybreakEnrollments[threadID] = value
	r.daybreakEnrollmentMu.Unlock()
}

// forgetDaybreakProgramPropagationEnrollment drops the enrollment of a thread
// that stopped being live, so later reads report stored metadata only.
func (r *Router) forgetDaybreakProgramPropagationEnrollment(threadID session.ThreadID) {
	if r == nil {
		return
	}
	r.daybreakEnrollmentMu.Lock()
	delete(r.daybreakEnrollments, threadID)
	r.daybreakEnrollmentMu.Unlock()
}

// daybreakProgramPropagationEnrollmentValue reports the enrollment this router
// recorded for threadID, whether or not the thread is still loaded.
func (r *Router) daybreakProgramPropagationEnrollmentValue(threadID session.ThreadID) (bool, bool) {
	if r == nil {
		return false, false
	}
	r.daybreakEnrollmentMu.Lock()
	defer r.daybreakEnrollmentMu.Unlock()
	value, ok := r.daybreakEnrollments[threadID]
	return value, ok
}

// applyLiveDaybreakProgramPropagationEnrollment fills the session-local
// enrollment on a record read for a live thread, mirroring Rust's
// apply_live_thread_settings projection of the loaded thread.
func (r *Router) applyLiveDaybreakProgramPropagationEnrollment(record *session.Record) {
	if r == nil || record == nil || !r.threadManager().HasLiveThread(record.ID) {
		return
	}
	if value, ok := r.daybreakProgramPropagationEnrollmentValue(record.ID); ok {
		enrolled := value
		record.DaybreakProgramPropagationEnrolled = &enrolled
	}
}

func (r *Router) setHistoryInitialization(threadID session.ThreadID, initialization session.HistoryInitialization) {
	if r == nil || strings.TrimSpace(string(threadID)) == "" || initialization == "" {
		return
	}
	r.historyInitMu.Lock()
	defer r.historyInitMu.Unlock()
	if r.historyInitializations == nil {
		r.historyInitializations = map[session.ThreadID]session.HistoryInitialization{}
	}
	r.historyInitializations[threadID] = initialization
}

func (r *Router) historyInitializationForThread(threadID session.ThreadID) session.HistoryInitialization {
	if r == nil {
		return ""
	}
	r.historyInitMu.RLock()
	initialization := r.historyInitializations[threadID]
	r.historyInitMu.RUnlock()
	if initialization != "" {
		return initialization
	}
	record, err := r.readThreadRecord(threadID, true, false)
	if err != nil || record == nil {
		return ""
	}
	return session.HistoryInitializationFromExtra(record.Metadata.Extra)
}

func (r *Router) Close() error {
	if r == nil {
		return nil
	}
	// Rust #66364 ties the cache to the store it observes, so closing the router
	// releases the cache database too.
	return errors.Join(r.threadManager().CloseLiveThreads(), r.turnMetadata.Close())
}

func (r *Router) threadManager() *ThreadManager {
	if r.threads == nil {
		r.threads = NewThreadManager(nil)
	}
	return r.threads
}

func (r *Router) retainLiveThread(record *session.Record) error {
	return r.retainLiveThreadContext(context.Background(), record)
}

func (r *Router) retainLiveThreadContext(ctx context.Context, record *session.Record) error {
	return r.threadManager().RetainLiveThreadContext(ctx, r.store, record)
}

// acquireLiveThreadRetention opens thread persistence without marking the
// thread live yet, so a failed initialization can discard the writer
// (Rust #45487 LiveThreadInitGuard).
func (r *Router) acquireLiveThreadRetention(record *session.Record) (*LiveThreadRetention, error) {
	return r.acquireLiveThreadRetentionContext(context.Background(), record)
}

func (r *Router) acquireLiveThreadRetentionContext(ctx context.Context, record *session.Record) (*LiveThreadRetention, error) {
	return r.threadManager().AcquireLiveThreadRetentionContext(ctx, r.store, record)
}

func (r *Router) acquireLifecycleWriters(threadIDs []session.ThreadID) ([]*session.WriterLock, error) {
	return r.threadManager().AcquireLifecycleWriters(r.store, threadIDs)
}

// liveThreadForFork resolves a source writer owned by any Router in this
// process. Rust's LocalThreadStore shares its live-writer registry across every
// app-server connection; Go's connection-scoped ThreadManager needs this store
// lookup to preserve the same fork behavior.
func (r *Router) liveThreadForFork(threadID session.ThreadID) *session.LiveThread {
	if r == nil {
		return nil
	}
	if liveThread := r.threadManager().LiveThread(threadID); liveThread != nil {
		return liveThread
	}
	if r.store != nil {
		if liveThread := r.store.LiveThread(threadID); liveThread != nil && liveThread.OwnsWriter() {
			return liveThread
		}
	}
	return nil
}

// acquireForkSourceWriter takes the lifecycle writer only when no Router in
// this process already owns the source. A live source is read through that
// process-owned handle, while a writer from another process still reaches the
// ordinary acquisition error.
func (r *Router) acquireForkSourceWriter(threadID session.ThreadID) ([]*session.WriterLock, error) {
	if r.liveThreadForFork(threadID) != nil {
		return nil, nil
	}
	return r.acquireLifecycleWriters([]session.ThreadID{threadID})
}

// acquireMetadataRolloutWriter mirrors Rust #44138's ownership step for legacy
// rollout metadata patches: take the thread writer lock before any store or
// SQLite write so a competing writer is rejected up front instead of racing the
// appended SessionMeta. A live paginated thread already owns its writer and is
// reused instead of re-acquired.
func (r *Router) acquireMetadataRolloutWriter(threadID session.ThreadID) (*session.WriterLock, func(), error) {
	acquired, err := r.acquireLifecycleWriters([]session.ThreadID{threadID})
	if err != nil {
		return nil, nil, err
	}
	var lock *session.WriterLock
	if len(acquired) > 0 {
		lock = acquired[0]
	}
	return lock, func() { closeTemporaryWriters(acquired) }, nil
}

func (r *Router) releaseLiveThreads(threadIDs []session.ThreadID) {
	r.threadManager().ReleaseLiveThreads(threadIDs)
	for _, threadID := range threadIDs {
		r.forgetDaybreakProgramPropagationEnrollment(threadID)
	}
}

func (r *Router) readThreadRecordForFork(threadID session.ThreadID, includeArchived bool, includeHistory bool) (*session.Record, error) {
	if liveThread := r.liveThreadForFork(threadID); liveThread != nil {
		record, err := liveThread.Read(includeArchived, includeHistory)
		if err == nil {
			r.applyIndexedThreadName(record)
			if includeHistory {
				record = refreshRouterForkRecordHistory(record)
			}
		}
		return record, err
	}
	return r.readThreadRecord(threadID, includeArchived, includeHistory)
}

// readPaginatedThreadRecordFromState returns only the metadata needed to
// prepare a reference-backed fork. Rust's paginated fork path resolves the
// physical history boundary through thread_history instead of hydrating the
// complete rollout or legacy JSON snapshot first.
func (r *Router) readPaginatedThreadRecordFromState(threadID session.ThreadID) (*session.Record, bool, error) {
	if r == nil || r.state == nil || r.store == nil {
		return nil, false, nil
	}
	row, err := r.state.GetThreadRow(context.Background(), string(threadID))
	if err != nil {
		return nil, false, err
	}
	if row == nil || !strings.EqualFold(strings.TrimSpace(row.HistoryMode), string(ThreadHistoryPaginated)) {
		return nil, false, nil
	}
	options := session.ListOptions{Archived: row.Archived, Relation: &session.RelationFilter{}}
	records := RecordsFromStateRows([]state.ThreadListRow{*row}, nil, options)
	if len(records) != 1 {
		return nil, false, nil
	}
	record := &records[0]
	if stored, readErr := r.store.ReadMetadata(threadID, true); readErr == nil && stored != nil {
		stateMetadata := record.Metadata
		stored.Metadata.CWD = stateMetadata.CWD
		stored.Metadata.Model = stateMetadata.Model
		stored.Metadata.ModelProvider = stateMetadata.ModelProvider
		stored.Metadata.Source = stateMetadata.Source
		stored.Metadata.ThreadSource = stateMetadata.ThreadSource
		stored.Metadata.HistoryMode = stateMetadata.HistoryMode
		stored.Metadata.MemoryMode = stateMetadata.MemoryMode
		stored.Metadata.SandboxPolicy = stateMetadata.SandboxPolicy
		stored.Metadata.ApprovalPolicy = stateMetadata.ApprovalPolicy
		extra := ensureRecordExtra(stored.Metadata.Extra)
		for key, value := range stateMetadata.Extra {
			extra[key] = value
		}
		stored.Metadata.Extra = extra
		stored.Archived = record.Archived
		stored.CreatedAt = record.CreatedAt
		stored.UpdatedAt = record.UpdatedAt
		stored.RecencyAt = record.RecencyAt
		stored.Preview = record.Preview
		stored.ParentThreadID = record.ParentThreadID
		stored.AttachedThreadParentID = record.AttachedThreadParentID
		if strings.TrimSpace(stored.Title) == "" {
			stored.Title = record.Title
		}
		record = stored
	}
	return record, true, nil
}

// appendLiveThreadItemsForFork copies a running turn's completed items into the
// fork as local items. The suffix cannot join the source record before
// ForkRecord: a paginated fork's HistoryBase refers to the source's durable
// items, so appending to that snapshot would make the base exceed its source.
// Appending after ForkRecord keeps the reference valid while still making the
// fork see the same in-flight transcript as Rust's live thread store.
func (r *Router) appendLiveThreadItemsForFork(sourceThreadID session.ThreadID, record *session.Record, mode session.ForkMode, excludeTurns bool) {
	if r == nil || r.store == nil || record == nil || excludeTurns || mode == session.ForkNone {
		return
	}
	live := r.store.LiveItems(sourceThreadID)
	if live == nil {
		return
	}
	record.Items = append(record.Items, session.MissingItems(record.Items, live.Snapshot())...)
}

func (r *Router) readThreadRecord(threadID session.ThreadID, includeArchived bool, includeHistory bool) (*session.Record, error) {
	var record *session.Record
	var err error
	if liveThread := r.threadManager().LiveThread(threadID); liveThread != nil {
		record, err = liveThread.Read(includeArchived, includeHistory)
	} else {
		record, err = r.store.Read(threadID, includeArchived, includeHistory)
	}
	if err == nil {
		r.applyIndexedThreadName(record)
		r.applyLiveDaybreakProgramPropagationEnrollment(record)
		if includeHistory {
			record = refreshRouterForkRecordHistory(record)
		}
	}
	return record, err
}

// refreshRouterForkRecordHistory refreshes only the inherited prefix of a root
// reference-backed fork. It returns a copy so callers never mutate cached live
// records or write inherited changes back into the child store.
func refreshRouterForkRecordHistory(record *session.Record) *session.Record {
	if record == nil || len(record.Items) == 0 || !forkRootHasInheritedHistory(record) ||
		!boolFromMap(record.Metadata.Extra, forkRestoreContextWindowExtraKey) {
		return record
	}
	windowID, _ := record.Metadata.Extra["auto_compact_context_window_id"].(string)
	windowID = strings.TrimSpace(windowID)
	if windowID == "" {
		return record
	}
	prefixEnd := record.InheritedItems
	if prefixEnd <= 0 || prefixEnd > len(record.Items) {
		return record
	}
	prefix, changed := refreshRootForkContextWindowItems(record.Items[:prefixEnd], windowID)
	if !changed {
		return record
	}
	cloned := cloneRuntimeSessionRecord(record)
	copy(cloned.Items[:prefixEnd], prefix)
	return cloned
}

func (r *Router) saveThreadRecord(record *session.Record) error {
	if record != nil {
		if liveThread := r.threadManager().LiveThread(record.ID); liveThread != nil {
			return liveThread.Save(record)
		}
	}
	return r.store.Save(record)
}

func (r *Router) updateThreadMetadata(threadID session.ThreadID, patch *session.MetadataPatch, includeArchived bool) (*session.Record, error) {
	var record *session.Record
	var err error
	if liveThread := r.threadManager().LiveThread(threadID); liveThread != nil {
		record, err = liveThread.UpdateMetadata(patch, includeArchived)
	} else {
		record, err = r.store.UpdateMetadata(threadID, patch, includeArchived)
	}
	if err == nil {
		r.applyLiveDaybreakProgramPropagationEnrollment(record)
	}
	return record, err
}

func (r *Router) appendThreadItems(threadID session.ThreadID, items []session.Item) (*session.Record, error) {
	var record *session.Record
	var err error
	if liveThread := r.threadManager().LiveThread(threadID); liveThread != nil {
		record, err = liveThread.AppendItems(items)
	} else {
		record, err = r.store.AppendItems(threadID, items)
	}
	if err == nil {
		r.applyLiveDaybreakProgramPropagationEnrollment(record)
	}
	return record, err
}

func closeTemporaryWriters(locks []*session.WriterLock) {
	for i := len(locks) - 1; i >= 0; i-- {
		_ = locks[i].Close()
	}
}

func writerOwnershipError(err error) error {
	if errors.Is(err, session.ErrConflict) {
		return jsonRPCInvalidRequest(strings.TrimPrefix(err.Error(), session.ErrConflict.Error()+": "))
	}
	return err
}

// threadStoreMutationError mirrors Rust's `thread_store_mutation_error`
// (#54664): a conflict or invalid-request detail reaches the client as an
// invalid request, while every other store category keeps the operation
// context and stays an internal failure. The categories added by #54664 are
// deliberately in that second group: ErrRetryable and ErrOutcomeUnknown carry
// information for the operation owner only, neither one triggers a retry here,
// and an unknown write outcome must never be reported as a client mistake.
func threadStoreMutationError(operation string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, session.ErrConflict):
		return jsonRPCInvalidRequest(strings.TrimPrefix(err.Error(), session.ErrConflict.Error()+": "))
	case errors.Is(err, session.ErrInvalidThreadID):
		return jsonRPCInvalidRequest(strings.TrimPrefix(err.Error(), session.ErrInvalidThreadID.Error()+": "))
	}
	return fmt.Errorf("failed to %s session: %w", operation, err)
}

func (r *Router) SetClock(clock func() time.Time) {
	if clock == nil {
		r.now = time.Now
		return
	}
	r.now = clock
}

func (r *Router) SetSpawnGraph(store agent.Store) {
	if r == nil {
		return
	}
	r.spawnGraph = store
}

func (r *Router) SetStateRuntime(runtime *state.StateRuntime) {
	if r == nil {
		return
	}
	r.state = runtime
	// Rust #66364 starts the cache with the thread store the app server uses, so
	// its worker observes committed history in writer order.
	r.turnMetadata = StartTurnMetadataCache(runtime)
}

func (r *Router) createThreadRollout(record *session.Record, now time.Time) error {
	if record == nil {
		return nil
	}
	// Materialization is idempotent: a deferred/started rollout may already
	// exist, and callers (tests, resume, archive) may still ask to ensure it.
	// Only an existing canonical file owned by this logical thread can satisfy
	// the request; an inherited `rollout_path` may still name the parent.
	if path := strings.TrimSpace(r.threadRolloutPath(record)); path != "" {
		if parsed, parsedOK := rollout.ParseRolloutFileName(filepath.Base(path)); parsedOK &&
			parsed.ThreadID == string(record.ID) {
			if _, ok := rollout.ExistingRolloutPath(path); ok {
				return nil
			}
		}
	}
	recorder, err := r.newThreadRolloutRecorder(record, now)
	if err != nil || recorder == nil {
		return err
	}
	defer recorder.Close()
	return appendThreadRolloutRecord(recorder, record, now)
}

// seedCopiedSubagentHistory persists a spawned child's inherited model context
// as its own rollout prefix and returns the first ordinal that belongs to the
// child's own history (Rust ForkPersistence::CopiedDeferred +
// LiveThread::create_with_inherited_model_context). The child record carries
// the copied items because its fork skipped the history_base reference.
func (r *Router) seedCopiedSubagentHistory(record *session.Record) (uint64, error) {
	if r == nil || record == nil {
		return 0, nil
	}
	if existing, err := r.findThreadRolloutPath(record.ID, record.Archived); err == nil && strings.TrimSpace(existing) != "" {
		// A live rollout already owns the prefix; Rust's spawn path only seeds
		// the copied context when the child thread is created. The inherited
		// `rollout_path` extra still points at the parent, so only the
		// discovery by the child's own id counts.
		return 0, nil
	}
	if err := r.createThreadRollout(record, record.CreatedAt); err != nil {
		return 0, err
	}
	path := strings.TrimSpace(r.threadRolloutPath(record))
	if path == "" {
		return 0, fmt.Errorf("rollout path for spawned child %s is unavailable", record.ID)
	}
	// The copied prefix occupies every record written so far; the next ordinal
	// starts the child's own history (Rust stores prefix item count + 1, which
	// is the same first-free ordinal here because the head already consumed one).
	boundary, err := rollout.CountRolloutRecords(path)
	if err != nil {
		return 0, err
	}
	if boundary == 0 {
		return 0, fmt.Errorf("spawned child %s has an empty rollout", record.ID)
	}
	if err := rollout.RewriteSubagentHistoryStartBoundary(path, boundary); err != nil {
		return 0, err
	}
	// The durable rollout is the source of truth; projection is best-effort and
	// the recorder's after-flush hook reconciles it on the child's first turn.
	if err := r.materializeThreadHistory(record.ID, path); err != nil {
		slog.Warn("could not project copied subagent history", "thread_id", record.ID, "error", err)
	}
	return boundary, nil
}

func appendThreadRolloutRecord(recorder *rollout.Recorder, record *session.Record, now time.Time) error {
	if recorder == nil || record == nil {
		return nil
	}
	record = session.LocalRecord(record)
	if len(record.Metadata.RolloutTurns) == 0 {
		return rollout.AppendSessionItems(recorder, record.Items, now)
	}
	snapshots := make(map[string]session.TurnSnapshot, len(record.Metadata.RolloutTurns))
	for _, snapshot := range record.Metadata.RolloutTurns {
		turnID := strings.TrimSpace(snapshot.ID)
		if turnID == "" {
			continue
		}
		snapshot.ID = turnID
		snapshots[turnID] = snapshot
	}
	if len(snapshots) == 0 {
		return rollout.AppendSessionItems(recorder, record.Items, now)
	}
	for _, group := range runtimeForkTurnItemGroups(record.Items, record.CreatedAt) {
		snapshot, ok := snapshots[group.TurnID]
		if !ok {
			if err := recorder.AppendTurnStarted(group.TurnID, group.StartedAt); err != nil {
				return err
			}
			if err := rollout.AppendSessionItems(recorder, group.Items, now); err != nil {
				return err
			}
			if err := recorder.AppendTurnCompleteWithRoot("", group.TurnID, group.CompletedAt, runtimeForkDurationMS(group.StartedAt, group.CompletedAt)); err != nil {
				return err
			}
			continue
		}
		startedAt := timeFromUnixSnapshot(snapshot.StartedAt, group.StartedAt)
		completedAt := timeFromUnixSnapshot(snapshot.CompletedAt, group.CompletedAt)
		durationMS := int64FromSnapshot(snapshot.DurationMS, runtimeForkDurationMS(startedAt, completedAt))
		rootTurnID := strings.TrimSpace(snapshot.RootTurnID)
		clientTurnID := strings.TrimSpace(snapshot.ClientTurnID)
		if err := recorder.AppendTurnStartedWithRootAndClientTurnID(rootTurnID, group.TurnID, clientTurnID, startedAt); err != nil {
			return err
		}
		if err := rollout.AppendSessionItems(recorder, group.Items, now); err != nil {
			return err
		}
		switch turnStatusFromSnapshot(snapshot.Status) {
		case TurnStatusFailed:
			if err := recorder.AppendTurnError(snapshot.ErrorMessage, completedAt); err != nil {
				return err
			}
			if err := recorder.AppendTurnCompleteWithRootAndClientTurnID(rootTurnID, group.TurnID, clientTurnID, completedAt, durationMS); err != nil {
				return err
			}
		case TurnStatusInProgress, TurnStatusInterrupted:
			// Rust #64704 closes a turn that never finished with the original
			// identity and start time and no completion timing; its snapshot
			// carries no completion time, which separates it from a turn that a
			// terminal event interrupted.
			if turnStatusFromSnapshot(snapshot.Status) == TurnStatusInProgress ||
				(snapshot.CompletedAt == nil && snapshot.DurationMS == nil) {
				if err := recorder.AppendUnfinishedTurnAbortedWithClientTurnID(rootTurnID, group.TurnID, clientTurnID, startedAt); err != nil {
					return err
				}
				continue
			}
			var turnError *rollout.TurnAbortedError
			if message := strings.TrimSpace(snapshot.ErrorMessage); message != "" || snapshot.CodexErrorInfo != nil {
				turnError = &rollout.TurnAbortedError{Message: message, CodexErrorInfo: snapshot.CodexErrorInfo}
			}
			if err := recorder.AppendTurnAbortedWithRootAndClientTurnIDAndError(rootTurnID, group.TurnID, clientTurnID, "interrupted", turnError, completedAt, durationMS); err != nil {
				return err
			}
		default:
			if err := recorder.AppendTurnCompleteWithRootAndClientTurnID(rootTurnID, group.TurnID, clientTurnID, completedAt, durationMS); err != nil {
				return err
			}
		}
	}
	return nil
}

func timeFromUnixSnapshot(value *int64, fallback time.Time) time.Time {
	if value != nil && *value > 0 {
		return time.Unix(*value, 0).UTC()
	}
	if !fallback.IsZero() {
		return fallback.UTC()
	}
	return time.Now().UTC()
}

func int64FromSnapshot(value *int64, fallback int64) int64 {
	if value != nil {
		return *value
	}
	return fallback
}

func (r *Router) newThreadRolloutRecorder(record *session.Record, now time.Time) (*rollout.Recorder, error) {
	if r == nil || r.store == nil || record == nil {
		return nil, nil
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if codexHome == "" {
		return nil, nil
	}
	// The thread recorded its rollout path at start; write the rollout there so
	// the record's path and the created file always agree.
	recordedPath := ""
	if value, ok := record.Metadata.Extra["rollout_path"].(string); ok {
		candidate := strings.TrimSpace(value)
		// A forked or copied record can inherit the source's path; only pin the
		// path that embeds this thread's own id (Rust's rollout filename always
		// carries the conversation id).
		if parsed, ok := rollout.ParseRolloutFileName(filepath.Base(candidate)); ok &&
			parsed.ThreadID == string(record.ID) {
			recordedPath = candidate
		}
	}
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome:                   codexHome,
		Path:                        recordedPath,
		SessionID:                   record.SessionID,
		SessionPrefix:               record.Metadata.SessionPrefix,
		ThreadID:                    string(record.ID),
		ForkedFromID:                string(record.ForkedFromID),
		AttachedThread:              record.AttachedThreadParentID != "",
		Source:                      record.Metadata.Source,
		ThreadSource:                record.Metadata.ThreadSource,
		Originator:                  record.Metadata.Originator,
		CWD:                         record.Metadata.CWD,
		Model:                       record.Metadata.Model,
		ModelProvider:               record.Metadata.ModelProvider,
		HistoryMode:                 record.Metadata.HistoryMode,
		HistoryBase:                 rolloutHistoryPositionFromRecord(record.HistoryBase),
		SubagentHistoryStartOrdinal: record.Metadata.SubagentHistoryStartOrdinal,
		MemoryMode:                  record.Metadata.MemoryMode,
		ParentThreadID:              string(record.ParentThreadID),
		BaseInstructions:            record.Metadata.BaseInstructions,
		BaseInstructionsProvenance:  cloneSessionBaseInstructionsProvenance(record.Metadata.BaseInstructionsProvenance),
		AgentNickname:               record.Metadata.AgentNickname,
		AgentRole:                   record.Metadata.AgentRole,
		AgentPath:                   record.Metadata.AgentPath,
		DynamicTools:                record.Metadata.DynamicTools,
		SelectedCapabilityRoots:     record.Metadata.SelectedCapabilityRoots,
		MultiAgentVersion:           record.Metadata.MultiAgentVersion,
		ContextWindow:               record.Metadata.ContextWindow,
		CLIVersion:                  record.Metadata.CLIVersion,
		Git:                         record.Metadata.Git,
		ShortEnvironmentIDs:         record.Metadata.ShortEnvironmentIDs,
		Extra:                       record.Metadata.Extra,
		Now:                         now,
	})
	if err != nil {
		return nil, err
	}
	r.configureThreadHistoryRecorder(recorder, record.ID)
	return recorder, nil
}

func rolloutHistoryPositionFromRecord(value *session.HistoryPosition) *rollout.HistoryPosition {
	if value == nil || value.EndOrdinalExclusive == 0 || value.EndByteOffset == 0 {
		return nil
	}
	return &rollout.HistoryPosition{
		ThreadID:            string(value.ThreadID),
		EndOrdinalExclusive: value.EndOrdinalExclusive,
		EndByteOffset:       value.EndByteOffset,
	}
}

func (r *Router) configureThreadHistoryRecorder(recorder *rollout.Recorder, threadID session.ThreadID) {
	if r == nil || recorder == nil {
		return
	}
	if r.persistFullMCPArguments != nil {
		persist := r.persistFullMCPArguments
		recorder.SetPersistFullMCPArgumentsLookup(func() bool { return persist(threadID) })
	}
	paginated := recorder.IsPaginated()
	// Rust #63456: a rollback-journal pool (network filesystem) defers the
	// SQLite projection on the live write path, so a long journal lock cannot
	// stall recording thread activity; history pages materialize on demand.
	deferProjection := paginated && r.threadHistoryPrefersRollbackJournal()
	recorder.SetAfterFlush(func(path string) {
		if r.state != nil {
			_ = r.state.ReconcileRollout(context.Background(), path, false)
		}
		if paginated && !deferProjection {
			_ = r.materializeThreadHistory(threadID, path)
		}
	})
}

// threadHistoryPrefersRollbackJournal reports whether the thread history
// database keeps SQLite's rollback journal instead of WAL (Rust #63456).
func (r *Router) threadHistoryPrefersRollbackJournal() bool {
	if r == nil {
		return false
	}
	if r.state != nil {
		return r.state.SQLite().PrefersRollbackJournal()
	}
	config, err := state.NewSqliteConfig(rustSQLiteHome(codexHomeFromSessionStore(r.store)))
	if err != nil {
		return false
	}
	return config.PrefersRollbackJournal()
}

func (r *Router) materializeThreadHistory(threadID session.ThreadID, path string) error {
	if r == nil || strings.TrimSpace(string(threadID)) == "" || strings.TrimSpace(path) == "" {
		return nil
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if codexHome == "" {
		return nil
	}
	// Only the plain rollout's length is a decoded JSONL byte offset; a
	// compressed file's size cannot be compared with the saved projection
	// offset (Rust #62085).
	flushedLen := plainRolloutLength(path)
	if r.state != nil {
		db, err := r.state.ThreadHistoryDB(context.Background())
		if err != nil {
			return err
		}
		return r.state.MaterializeThreadHistoryDurableSuffix(context.Background(), db, string(threadID), path, flushedLen)
	}
	sqliteHome := rustSQLiteHome(codexHome)
	// Rust #63456 bounds a rollback-journal pool's acquire wait; outside a
	// runtime the history database is opened directly, so apply the same bound
	// here.
	ctx, cancel := context.Background(), func() {}
	if config, err := state.NewSqliteConfig(sqliteHome); err == nil {
		ctx, cancel = config.AcquireContext(ctx)
	}
	defer cancel()
	db, err := state.OpenThreadHistoryDB(ctx, sqliteHome)
	if err != nil {
		return err
	}
	defer db.Close()
	return state.MaterializeThreadHistoryDurableSuffix(context.Background(), db, string(threadID), path, flushedLen)
}

// plainRolloutLength mirrors Rust's flush probe (#62085): the plain rollout
// file's length, or nil when it is missing or not a regular file.
func plainRolloutLength(path string) *uint64 {
	info, err := os.Stat(rollout.PlainRolloutPath(path))
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	length := uint64(info.Size())
	return &length
}

func (r *Router) appendThreadMetadataRollout(record *session.Record, now time.Time, writer *session.WriterLock) error {
	if r == nil || r.store == nil || record == nil {
		return nil
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if codexHome == "" {
		return nil
	}
	path, err := r.findThreadRolloutPath(record.ID, record.Archived)
	if err != nil {
		return nil
	}
	var recorder *rollout.Recorder
	if writer != nil {
		recorder, err = rollout.ResumeWithWriter(path, writer)
	} else {
		recorder, err = rollout.Resume(path)
	}
	if err != nil {
		return err
	}
	r.configureThreadHistoryRecorder(recorder, record.ID)
	defer recorder.Close()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return recorder.AppendLine(rollout.Line{
		Type:      "session_meta",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Meta:      rolloutSessionMetaFromRecord(record),
	})
}

func rolloutSessionMetaFromRecord(record *session.Record) *rollout.SessionMeta {
	if record == nil {
		return nil
	}
	createdAt := record.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	var runtimeWorkspaceRoots *[]string
	if roots := stringSliceFromAny(record.Metadata.Extra["runtime_workspace_roots"]); len(roots) > 0 {
		copied := append([]string{}, roots...)
		runtimeWorkspaceRoots = &copied
	}
	// The rollout SessionMeta wire carries Rust's public identity/settings
	// fields. Go's internal Extra bookkeeping (init flags, selected catalog,
	// rollout path, ...) stays out of the rollout head.
	git := map[string]string{}
	if record.Metadata.Git != nil {
		if value := strings.TrimSpace(record.Metadata.Git["commit_hash"]); value != "" {
			git["commit_hash"] = value
		} else if value := strings.TrimSpace(record.Metadata.Git["sha"]); value != "" {
			git["commit_hash"] = value
		}
		if value := strings.TrimSpace(record.Metadata.Git["branch"]); value != "" {
			git["branch"] = value
		}
		if value := strings.TrimSpace(record.Metadata.Git["repository_url"]); value != "" {
			git["repository_url"] = value
		} else if value := strings.TrimSpace(record.Metadata.Git["origin_url"]); value != "" {
			git["repository_url"] = value
		}
	}
	if len(git) == 0 {
		git = nil
	}
	cliVersion := strings.TrimSpace(record.Metadata.CLIVersion)
	if cliVersion == "" {
		cliVersion = appServerVersion()
	}
	accountScoped := true
	modelProvider := strings.TrimSpace(record.Metadata.ModelProvider)
	if modelProvider == "" {
		modelProvider = model.OpenAIProviderID
	}
	return &rollout.SessionMeta{
		AccountScoped:              accountScoped,
		ID:                         string(record.ID),
		SessionID:                  record.SessionID,
		ForkedFromID:               string(record.ForkedFromID),
		AttachedThread:             record.AttachedThreadParentID != "",
		Timestamp:                  createdAt.Format("2006-01-02T15:04:05.000Z"),
		CWD:                        record.Metadata.CWD,
		Source:                     record.Metadata.Source,
		ThreadSource:               record.Metadata.ThreadSource,
		Originator:                 record.Metadata.Originator,
		ModelProvider:              modelProvider,
		HistoryMode:                record.Metadata.HistoryMode,
		HistoryBase:                rolloutHistoryPositionFromRecord(record.HistoryBase),
		MemoryMode:                 record.Metadata.MemoryMode,
		ParentThreadID:             string(record.ParentThreadID),
		BaseInstructions:           record.Metadata.BaseInstructions,
		BaseInstructionsProvenance: cloneSessionBaseInstructionsProvenance(record.Metadata.BaseInstructionsProvenance),
		AgentNickname:              record.Metadata.AgentNickname,
		AgentRole:                  record.Metadata.AgentRole,
		AgentPath:                  record.Metadata.AgentPath,
		DynamicTools:               cloneRawMessages(record.Metadata.DynamicTools),
		SelectedCapabilityRoots:    cloneRawMessages(record.Metadata.SelectedCapabilityRoots),
		MultiAgentVersion:          record.Metadata.MultiAgentVersion,
		ContextWindow:              append(json.RawMessage(nil), record.Metadata.ContextWindow...),
		CLIVersion:                 cliVersion,
		Git:                        git,
		RuntimeWorkspaceRoots:      runtimeWorkspaceRoots,
		ShortEnvironmentIDs:        record.Metadata.ShortEnvironmentIDs,
	}
}

func (r *Router) appendThreadRollout(threadID session.ThreadID, items []session.Item, now time.Time) error {
	if r == nil || r.store == nil {
		return nil
	}
	path, err := r.findThreadRolloutPath(threadID, false)
	if err != nil {
		return nil
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	r.configureThreadHistoryRecorder(recorder, threadID)
	defer recorder.Close()
	return rollout.AppendSessionItems(recorder, items, now)
}

func (r *Router) appendThreadSettingsApplied(threadID session.ThreadID, approvalPolicy string, now time.Time) error {
	return r.appendThreadSettingsAppliedWithOwner(threadID, approvalPolicy, "", now)
}

func (r *Router) appendThreadSettingsAppliedWithOwner(threadID session.ThreadID, approvalPolicy, cwd string, now time.Time) error {
	return r.appendThreadSettingsAppliedWithSnapshot(threadID, approvalPolicy, cwd, nil, now)
}

func (r *Router) appendThreadSettingsAppliedWithSnapshot(threadID session.ThreadID, approvalPolicy, cwd string, collaborationMode json.RawMessage, now time.Time) error {
	return r.appendThreadSettingsAppliedWithWorkspaceRoots(threadID, approvalPolicy, cwd, collaborationMode, nil, now)
}

func (r *Router) appendThreadSettingsAppliedWithWorkspaceRoots(threadID session.ThreadID, approvalPolicy, cwd string, collaborationMode json.RawMessage, runtimeWorkspaceRoots *[]string, now time.Time) error {
	return r.appendThreadSettingsAppliedSnapshot(threadID, rollout.ThreadSettingsApplied{
		ApprovalPolicy:        approvalPolicy,
		CWD:                   cwd,
		CollaborationMode:     collaborationMode,
		RuntimeWorkspaceRoots: runtimeWorkspaceRoots,
	}, now)
}

func (r *Router) appendThreadSettingsAppliedSnapshot(threadID session.ThreadID, settings rollout.ThreadSettingsApplied, now time.Time) error {
	if r == nil || r.store == nil || (strings.TrimSpace(settings.ApprovalPolicy) == "" &&
		strings.TrimSpace(settings.ApprovalsReviewer) == "" &&
		strings.TrimSpace(settings.CWD) == "" &&
		settings.ServiceTier == nil &&
		settings.ReasoningSummary == nil &&
		settings.Personality == nil &&
		len(settings.CollaborationMode) == 0 &&
		settings.RuntimeWorkspaceRoots == nil &&
		len(settings.PermissionProfile) == 0 &&
		len(settings.ActivePermissionProfile) == 0) {
		return nil
	}
	path, err := r.findThreadRolloutPath(threadID, false)
	if err != nil {
		return nil
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	r.configureThreadHistoryRecorder(recorder, threadID)
	defer recorder.Close()
	return recorder.AppendThreadSettingsAppliedSnapshot(string(threadID), settings, now)
}

func (r *Router) latestPersistedApprovalPolicy(record *session.Record) (string, bool) {
	if r == nil || record == nil {
		return "", false
	}
	path := r.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return "", false
	}
	// Rust probes for the rollout before opening a reader, so a missing rollout
	// never pays the reader's representation-transition retry budget.
	if _, ok := rollout.ExistingRolloutPath(path); !ok {
		return "", false
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return "", false
	}
	return rollout.LatestPersistedApprovalPolicy(lines)
}

// latestPersistedOwnedThreadCWD returns the working directory recorded on the
// resumed thread's latest owned settings snapshot (Rust #41567). Fork-copied
// snapshots owned by another thread are ignored so a forked session does not
// inherit a foreign cwd.
func (r *Router) latestPersistedOwnedThreadCWD(threadID string, record *session.Record) string {
	if r == nil || record == nil {
		return ""
	}
	path := r.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return ""
	}
	if _, ok := rollout.ExistingRolloutPath(path); !ok {
		return ""
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return ""
	}
	return rollout.LastPersistedOwnedThreadCWD(threadID, lines)
}

// latestPersistedOwnedThreadSettings returns the newest settings snapshot
// explicitly owned by the resumed thread (Rust #43848). Unlike the cwd helper
// it also restores the runtime workspace root selection recorded on that
// snapshot.
func (r *Router) latestPersistedOwnedThreadSettings(threadID string, record *session.Record) (rollout.ThreadSettingsSnapshot, bool) {
	if r == nil || record == nil {
		return rollout.ThreadSettingsSnapshot{}, false
	}
	path := r.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return rollout.ThreadSettingsSnapshot{}, false
	}
	if _, ok := rollout.ExistingRolloutPath(path); !ok {
		return rollout.ThreadSettingsSnapshot{}, false
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return rollout.ThreadSettingsSnapshot{}, false
	}
	return rollout.LatestPersistedOwnedThreadSettings(threadID, lines)
}

// latestPersistedCollaborationMode returns the collaboration mode to report on
// resume (Rust #45519): the mode saved on the thread's latest owned settings
// snapshot, then the last legacy TurnContext, then the compact world-state
// section Go records when a thread setting changes.
func (r *Router) latestPersistedCollaborationMode(threadID string, record *session.Record) *CollaborationMode {
	if r == nil || record == nil {
		return nil
	}
	if path := r.threadRolloutPath(record); strings.TrimSpace(path) != "" {
		if _, ok := rollout.ExistingRolloutPath(path); ok {
			if lines, _, err := rollout.Load(path); err == nil {
				if mode := collaborationModeFromRaw(rollout.LatestPersistedCollaborationMode(threadID, lines)); mode != nil {
					return mode
				}
			}
		}
	}
	if len(record.Metadata.WorldState) > 0 {
		if state, err := session.DecodeWorldState(record.Metadata.WorldState); err == nil && state != nil {
			if mode := collaborationModeFromRaw(state.CollaborationMode); mode != nil {
				return mode
			}
		}
	}
	return nil
}

// collaborationModeFromRaw decodes a persisted collaboration-mode document into
// the protocol type, reporting nil when the payload is absent or malformed.
func collaborationModeFromRaw(raw json.RawMessage) *CollaborationMode {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var mode CollaborationMode
	if err := json.Unmarshal(raw, &mode); err != nil {
		return nil
	}
	if strings.TrimSpace(string(mode.Mode)) == "" {
		return nil
	}
	return &mode
}

func (r *Router) appendThreadCompacted(threadID session.ThreadID, message string, replacement []session.Item, windowNumber *uint64, now time.Time) error {
	if r == nil || r.store == nil {
		return nil
	}
	path, err := r.findThreadRolloutPath(threadID, false)
	if err != nil {
		return nil
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	r.configureThreadHistoryRecorder(recorder, threadID)
	defer recorder.Close()
	items := make([]rollout.Item, 0, len(replacement))
	for i := range replacement {
		item := rollout.ItemFromSessionItem(&replacement[i])
		if item == nil {
			continue
		}
		items = append(items, *item)
	}
	// Rust #51402: the checkpoint carries the window it starts
	// (`CompactedItem::window_number`) plus the resume metadata, so a cold resume
	// restores the newest regular turn's provenance from the checkpoint instead
	// of falling back to the model-context root. The read side only accepts a
	// checkpoint that names a window
	// (`rollout/turn_attribution_reconstruction.go::selectAttributionCheckpoint`,
	// mirroring Rust `select_input_compaction`), so the window number is part of
	// the contract rather than decoration.
	//
	// The Router-level path starts no turn of its own, so `last_started_turn_id`
	// stays absent; the reader falls back to the saved attribution's own turn id
	// and Rust's standalone compaction turn has no Go counterpart here.
	resume := checkpointResumeMetadata(recorder.Path(), string(threadID), "")
	return recorder.AppendCompactedWithResumeMetadata(message, items, nil, resume, windowNumber, now)
}

// advanceRecordWindowNumber advances the conversation-window number persisted on
// a thread record and returns the new value. Installing compacted history starts
// a new window (Rust `Session::advance_auto_compact_window`), so the
// Router-level compaction path advances the number exactly like the runtime path
// keeps its in-memory counter in step (`RuntimeRouter.advanceWindowNumber`). A
// thread that never recorded a window starts at 1, matching a runtime compaction
// of a fresh thread.
func advanceRecordWindowNumber(record *session.Record) uint64 {
	if record == nil {
		return 0
	}
	extra := ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra = extra
	current := uint64(0)
	if raw, ok := extra["auto_compact_window_number"]; ok && raw != nil {
		if parsed, err := strconv.ParseUint(strings.TrimSpace(fmt.Sprint(raw)), 10, 64); err == nil {
			current = parsed
		}
	}
	next := current + 1
	extra["auto_compact_window_number"] = next
	return next
}

func (r *Router) threadRolloutPath(record *session.Record) string {
	if r == nil || r.store == nil || record == nil {
		return ""
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if codexHome == "" {
		return ""
	}
	path, err := r.findThreadRolloutPath(record.ID, record.Archived)
	if err == nil {
		return path
	}
	if value, ok := record.Metadata.Extra["rollout_path"].(string); ok && strings.TrimSpace(value) != "" {
		candidate := strings.TrimSpace(value)
		if parsed, parsedOK := rollout.ParseRolloutFileName(filepath.Base(candidate)); parsedOK &&
			parsed.ThreadID == string(record.ID) {
			return candidate
		}
	}
	return ""
}

func (r *Router) attachRolloutTurnSnapshots(record *session.Record) {
	if r == nil || record == nil {
		return
	}
	path := r.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return
	}
	// Rust probes for the rollout before reading it; a thread whose rollout has
	// not been materialized yet is a normal outcome and must not pay the
	// reader's representation-transition retry budget.
	if _, ok := rollout.ExistingRolloutPath(path); !ok {
		return
	}
	rolloutRecord, err := rollout.RecordFromPath(path, record.Archived)
	if err != nil || rolloutRecord == nil || len(rolloutRecord.Metadata.RolloutTurns) == 0 {
		return
	}
	if len(rolloutRecord.Metadata.RolloutTurns) >= len(record.Metadata.RolloutTurns) {
		record.Metadata.RolloutTurns = rolloutRecord.Metadata.RolloutTurns
	}
}

func codexHomeFromSessionStore(store *session.Store) string {
	if store == nil {
		return ""
	}
	root := store.Root()
	if filepath.Base(root) == "sessions" {
		return filepath.Dir(root)
	}
	return root
}

func (r *Router) applyIndexedThreadName(record *session.Record) {
	if r == nil || record == nil {
		return
	}
	name, found, err := rollout.FindThreadNameByID(codexHomeFromSessionStore(r.store), string(record.ID))
	if err != nil || !found {
		return
	}
	record.Title = name
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	if strings.TrimSpace(name) == "" {
		delete(record.Metadata.Extra, explicitThreadNameExtraKey)
	} else {
		record.Metadata.Extra[explicitThreadNameExtraKey] = true
	}
}

// compactItemsFromSessionItems converts the record's items into the history the
// model actually sees.
//
// Rust keeps display projections (TurnItems) out of ContextManager entirely;
// Go stores them in Record.Items next to the response items, so every caller
// that estimates, summarizes or replays history must filter them the same way
// session.InputItemsFromRecord does. Otherwise a commandExecution carrying its
// aggregated output is charged (and compacted) as if the model had received it
// twice.
func compactItemsFromSessionItems(items []session.Item) []compact.Item {
	items = session.HistoryItemsFromActiveCompaction(items)
	out := make([]compact.Item, 0, len(items))
	for i := range items {
		item := items[i]
		if !session.ModelVisibleHistoryItem(&item) {
			continue
		}
		compactItem := compact.Item{
			ID:                     item.ID,
			Type:                   item.Type,
			Role:                   item.Role,
			Name:                   item.Name,
			Namespace:              item.Namespace,
			CallID:                 item.CallID,
			Text:                   item.Text,
			Kind:                   compactKindFromSessionItem(&item),
			TurnID:                 sessionItemTurnIDForCompaction(&item),
			Created:                item.CreatedAt,
			Data:                   cloneAnyMapForRouter(item.Data),
			Raw:                    append(json.RawMessage(nil), item.Raw...),
			HistorySequence:        session.ItemHistorySequence(&item),
			SampledThroughSequence: session.ItemSampledThroughSequence(&item),
		}
		for j := range item.Content {
			compactItem.Content = append(compactItem.Content, compact.ContentPart{
				Type:     item.Content[j].Type,
				Text:     item.Content[j].Text,
				ImageURL: item.Content[j].ImageURL,
				FileID:   item.Content[j].FileID,
				AudioURL: item.Content[j].AudioURL,
				Detail:   item.Content[j].Detail,
			})
		}
		out = append(out, compactItem)
	}
	return out
}

// sessionItemTurnIDForCompaction reads the exact turn id attached to a stored
// item. Rust keeps it in internal_chat_message_metadata_passthrough.turn_id and
// restores it through set_turn_id_if_missing during compaction replacement.
func sessionItemTurnIDForCompaction(item *session.Item) string {
	if item == nil {
		return ""
	}
	if turnID := firstNonEmpty(
		stringFromMap(item.Metadata, "turnId"),
		stringFromMap(item.Metadata, "turn_id"),
		stringFromMap(item.Data, "turnId"),
		stringFromMap(item.Data, "turn_id"),
	); turnID != "" {
		return strings.TrimSpace(turnID)
	}
	if len(item.Raw) > 0 {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil {
			if passthrough, ok := object["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
				return strings.TrimSpace(firstNonEmpty(stringFromMap(passthrough, "turn_id"), stringFromMap(passthrough, "turnId")))
			}
		}
	}
	return ""
}

func compactKindFromSessionItem(item *session.Item) string {
	if item == nil {
		return ""
	}
	if kind := firstNonEmpty(stringFromMap(item.Metadata, "kind"), stringFromMap(item.Data, "kind")); kind != "" {
		return kind
	}
	if item.Type == "message" && item.Role == "user" {
		if kind := compactedUserMessageKindFromSessionItem(item); kind != "" {
			return kind
		}
		// Hidden harness context (environment, goal, hooks, etc.) must not be
		// relabeled as a real user turn. Compaction retention drops it unless a
		// later rule explicitly keeps it.
		return "contextual_user_message"
	}
	return item.Type
}

func compactedUserMessageKindFromSessionItem(item *session.Item) string {
	if item == nil || item.Role != "user" {
		return ""
	}
	content := sessionItemEventmapContent(item)
	if len(content) > 0 {
		parsed, ok := eventmap.ParseTurnItem(&eventmap.ResponseItem{
			Kind:    eventmap.ResponseMessage,
			ID:      item.ID,
			Role:    item.Role,
			Content: content,
		})
		if !ok || parsed == nil {
			return ""
		}
		switch parsed.Kind {
		case eventmap.TurnUserMessage, eventmap.TurnHookPrompt:
			return string(parsed.Kind)
		}
		return ""
	}
	if storedKind := firstNonEmpty(stringFromMap(item.Metadata, "kind"), stringFromMap(item.Data, "kind")); storedKind == "user_message" || storedKind == "hook_prompt" {
		return string(eventmap.TurnUserMessage)
	}
	return ""
}

func sessionItemEventmapContent(item *session.Item) []eventmap.ContentItem {
	if item == nil {
		return nil
	}
	if len(item.Content) > 0 {
		out := make([]eventmap.ContentItem, len(item.Content))
		for i, part := range item.Content {
			out[i] = eventmap.ContentItem{
				Kind:     eventmap.ContentKind(strings.ToLower(strings.TrimSpace(part.Type))),
				Text:     part.Text,
				ImageURL: part.ImageURL,
				FileID:   part.FileID,
				AudioURL: part.AudioURL,
			}
			if part.Detail != nil {
				out[i].Detail = *part.Detail
			}
		}
		return out
	}
	if len(item.Raw) > 0 {
		var payload struct {
			Content []map[string]any `json:"content"`
		}
		if json.Unmarshal(item.Raw, &payload) == nil && len(payload.Content) > 0 {
			out := make([]eventmap.ContentItem, 0, len(payload.Content))
			for _, block := range payload.Content {
				kind := eventmap.ContentKind(strings.ToLower(strings.TrimSpace(stringFromAny(block["type"]))))
				out = append(out, eventmap.ContentItem{
					Kind:     kind,
					Text:     stringFromAny(block["text"]),
					ImageURL: stringFromAny(block["image_url"]),
					FileID:   stringFromAny(block["file_id"]),
					AudioURL: stringFromAny(block["audio_url"]),
					Detail:   stringFromAny(block["detail"]),
				})
			}
			return out
		}
	}
	text := strings.TrimSpace(item.Text)
	if text == "" {
		return nil
	}
	return []eventmap.ContentItem{{Kind: eventmap.ContentInputText, Text: text}}
}

func compactItemTurnIDFromData(item *compact.Item) string {
	if item == nil {
		return ""
	}
	if turnID := firstNonEmpty(
		stringFromMap(item.Data, "turnId"),
		stringFromMap(item.Data, "turn_id"),
	); turnID != "" {
		return strings.TrimSpace(turnID)
	}
	if passthrough, ok := item.Data["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
		return strings.TrimSpace(firstNonEmpty(stringFromMap(passthrough, "turn_id"), stringFromMap(passthrough, "turnId")))
	}
	if len(item.Raw) > 0 {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil {
			if passthrough, ok := object["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
				return strings.TrimSpace(firstNonEmpty(stringFromMap(passthrough, "turn_id"), stringFromMap(passthrough, "turnId")))
			}
			if turnID := firstNonEmpty(stringFromMap(object, "turnId"), stringFromMap(object, "turn_id")); turnID != "" {
				return strings.TrimSpace(turnID)
			}
		}
	}
	return ""
}

func sessionItemsFromCompactItems(items []compact.Item, now time.Time) []session.Item {
	out := make([]session.Item, 0, len(items))
	for i := range items {
		item := items[i]
		metadata := map[string]any{
			"compact": true,
			"kind":    item.Kind,
		}
		turnID := strings.TrimSpace(item.TurnID)
		if turnID == "" {
			turnID = compactItemTurnIDFromData(&item)
		}
		if turnID != "" {
			metadata["turnId"] = turnID
		}
		sessionItem := session.Item{
			ID:        firstNonEmpty(item.ID, "compact-"+safeIdentifier(fmt.Sprintf("%d", i))),
			Type:      item.Type,
			Role:      item.Role,
			Text:      compact.ItemText(&item),
			Name:      item.Name,
			Namespace: item.Namespace,
			CallID:    item.CallID,
			Status:    stringValueFromMap(item.Data, "status"),
			CreatedAt: item.Created,
			Metadata:  metadata,
			Data:      cloneAnyMapForRouter(item.Data),
			Raw:       append(json.RawMessage(nil), item.Raw...),
		}
		if sessionItem.CreatedAt.IsZero() {
			sessionItem.CreatedAt = now
		}
		if item.HistorySequence != 0 || item.SampledThroughSequence != 0 {
			fields := map[string]any{}
			if item.HistorySequence != 0 {
				fields["history_sequence"] = item.HistorySequence
			}
			if item.SampledThroughSequence != 0 {
				fields["sampled_through_sequence"] = item.SampledThroughSequence
			}
			session.MergeItemHarnessMetadata(&sessionItem, fields)
		}
		for j := range item.Content {
			sessionItem.Content = append(sessionItem.Content, session.ContentPart{
				Type:     item.Content[j].Type,
				Text:     item.Content[j].Text,
				ImageURL: item.Content[j].ImageURL,
				FileID:   item.Content[j].FileID,
				AudioURL: item.Content[j].AudioURL,
				Detail:   item.Content[j].Detail,
			})
		}
		out = append(out, sessionItem)
	}
	return out
}

func conversationSummaryFromRecord(record *session.Record, maxChars int) string {
	if record == nil {
		return ""
	}
	if record.Metadata.Extra != nil {
		if summary, ok := record.Metadata.Extra["compaction_summary"].(string); ok && strings.TrimSpace(summary) != "" {
			return strings.TrimSpace(summary)
		}
	}
	summary := strings.TrimSpace(compact.SummarizeLocally(compactItemsFromSessionItems(record.Items), maxChars))
	if summary != "" {
		return summary
	}
	return strings.TrimSpace(record.Preview)
}

func conversationSummaryDataFromRecord(record *session.Record, path string, maxChars int) *ConversationSummary {
	if record == nil {
		return conversationSummaryFromText("", "")
	}
	summaryText := conversationSummaryFromRecord(record, maxChars)
	preview := strings.TrimSpace(record.Preview)
	if preview == "" {
		preview = summaryText
	}
	updatedAt := conversationSummaryTime(record.UpdatedAt)
	if updatedAt == nil {
		updatedAt = conversationSummaryTime(record.CreatedAt)
	}
	return &ConversationSummary{
		ConversationID: string(record.ID),
		Path:           path,
		Preview:        preview,
		Timestamp:      conversationSummaryTime(record.CreatedAt),
		UpdatedAt:      updatedAt,
		ModelProvider:  firstNonEmpty(record.Metadata.ModelProvider, record.Metadata.Model),
		CWD:            record.Metadata.CWD,
		CLIVersion:     record.Metadata.CLIVersion,
		Source:         SessionSourceFromString(record.Metadata.Source),
		GitInfo:        conversationGitInfoFromMap(record.Metadata.Git),
	}
}

func conversationSummaryFromText(text string, conversationID string) *ConversationSummary {
	return &ConversationSummary{
		ConversationID: strings.TrimSpace(conversationID),
		Preview:        strings.TrimSpace(text),
		Source:         SessionSourceUnknown,
	}
}

func conversationSummaryTime(value time.Time) *string {
	if value.IsZero() {
		return nil
	}
	formatted := value.UTC().Format("2006-01-02T15:04:05.000Z")
	return &formatted
}

func conversationGitInfoFromMap(values map[string]string) *ConversationGitInfo {
	if len(values) == 0 {
		return nil
	}
	info := &ConversationGitInfo{
		SHA:    stringPtrIfNotEmpty(values["sha"]),
		Branch: stringPtrIfNotEmpty(values["branch"]),
	}
	if origin := strings.TrimSpace(firstNonEmpty(values["origin_url"], values["originUrl"])); origin != "" {
		if sanitized, err := gitutil.SanitizeGitURL(origin); err == nil {
			info.OriginURL = &sanitized
		}
	}
	if info.SHA == nil && info.Branch == nil && info.OriginURL == nil {
		return nil
	}
	return info
}

func cloneAnyMapForRouter(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func threadStartExtra(params *ThreadStartParams) map[string]any {
	if params == nil {
		return nil
	}
	extra := map[string]any{}
	extra[pendingSessionStartSourceExtraKey] = string(threadStartSessionStartSource(params))
	extra[session.HistoryInitializationExtraKey] = string(session.HistoryInitializationNew)
	if params.ExperimentalRawEvents {
		extra[experimentalRawEventsExtraKey] = true
	}
	if params.BaseInstructions != nil && strings.TrimSpace(*params.BaseInstructions) == "" {
		extra["suppress_model_instructions"] = true
	}
	if params.ServiceName != nil && strings.TrimSpace(*params.ServiceName) != "" {
		extra["metrics_service_name"] = strings.TrimSpace(*params.ServiceName)
	}
	if len(params.DynamicTools) > 0 {
		tools := jsonValuesFromRawMessages(params.DynamicTools)
		if len(tools) > 0 {
			extra["dynamic_tools"] = tools
		}
	}
	applyThreadAllowedToolsExtra(extra, params.AllowedTools)
	threadStartIsolationExtra(extra, params)
	configOverrides := threadConfigOverridesWithUseSearchMcp(params.Config, params.UseSearchMcp)
	if len(configOverrides) > 0 {
		extra = ensureRecordExtra(extra)
		extra["config"] = cloneAnyMapForRouter(threadConfigWithoutUnloadDelay(configOverrides))
	}
	if len(extra) == 0 {
		return nil
	}
	return extra
}

func applyThreadAllowedToolsExtra(extra map[string]any, allowed *[]string) {
	if extra == nil {
		return
	}
	if allowed == nil {
		delete(extra, "allowed_tools")
		return
	}
	cleaned := make([]string, 0, len(*allowed))
	seen := map[string]struct{}{}
	for _, name := range *allowed {
		if name = strings.TrimSpace(name); name != "" {
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			cleaned = append(cleaned, name)
		}
	}
	extra["allowed_tools"] = cleaned
}

func threadAllowedToolsFromRecord(record *session.Record) *[]string {
	if record == nil || record.Metadata.Extra == nil {
		return nil
	}
	raw, present := record.Metadata.Extra["allowed_tools"]
	if !present {
		return nil
	}
	values := stringSliceFromAny(raw)
	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			cleaned = append(cleaned, value)
		}
	}
	return &cleaned
}

func threadStartHistoryModeError(params *ThreadStartParams) error {
	if params == nil {
		return nil
	}
	historyMode := strings.TrimSpace(string(params.HistoryMode))
	if historyMode == "" || strings.EqualFold(historyMode, string(ThreadHistoryLegacy)) || strings.EqualFold(historyMode, string(ThreadHistoryPaginated)) {
		return nil
	}
	return jsonRPCInvalidRequest(fmt.Sprintf("unsupported historyMode %q", params.HistoryMode))
}

func threadLifecycleSandboxPermissionsError(permissions *string, sandbox any) error {
	if permissions != nil && turnStartSandboxPolicyPresent(sandbox) {
		return jsonRPCInvalidRequest("`permissions` cannot be combined with `sandbox`")
	}
	return nil
}

func jsonValuesFromRawMessages(values []json.RawMessage) []any {
	if len(values) == 0 {
		return nil
	}
	out := make([]any, 0, len(values))
	for _, raw := range values {
		if len(raw) == 0 {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err == nil && value != nil {
			out = append(out, value)
		}
	}
	return out
}

func cloneRawMessages(values []json.RawMessage) []json.RawMessage {
	if len(values) == 0 {
		return nil
	}
	out := make([]json.RawMessage, 0, len(values))
	for _, value := range values {
		if len(value) == 0 {
			continue
		}
		out = append(out, append(json.RawMessage(nil), value...))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func rawSelectedCapabilityRoots(values []SelectedCapabilityRoot) []json.RawMessage {
	if len(values) == 0 {
		return nil
	}
	out := make([]json.RawMessage, 0, len(values))
	for i := range values {
		data, err := json.Marshal(values[i])
		if err != nil || len(data) == 0 {
			continue
		}
		out = append(out, json.RawMessage(data))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (r *Router) Handle(request *Request) *Response {
	if err := request.Validate(); err != nil {
		if request == nil {
			return ErrorResponse(RequestID{}, -32600, err.Error(), nil)
		}
		return ErrorResponse(request.ID, requestValidationErrorCode(err), err.Error(), nil)
	}
	if r == nil || r.store == nil {
		return ErrorResponse(request.ID, -32603, "thread store is not configured", nil)
	}
	// Rust records an `app_server.request` span per request (outgoing_message.rs).
	if span := r.startRequestSpan(request); span != nil {
		defer span.End()
	}
	result, err := r.dispatch(request)
	if err != nil {
		return ErrorResponse(request.ID, errorCode(err), jsonRPCErrorMessage(err), jsonRPCErrorData(err))
	}
	return OK(request.ID, result)
}

func (r *Router) dispatch(request *Request) (any, error) {
	switch request.Method {
	case MethodThreadStart:
		return r.handleThreadStart(request)
	case MethodThreadResume:
		return r.handleThreadResume(request)
	case MethodThreadRead:
		return r.handleThreadRead(request)
	case MethodThreadFork:
		return r.handleThreadFork(request)
	case MethodThreadArchive:
		return r.handleThreadArchive(request)
	case MethodThreadReadStateUpdate:
		return r.handleThreadReadStateUpdate(request)
	case MethodThreadUnarchive:
		return r.handleThreadUnarchive(request)
	case MethodThreadDelete:
		return r.handleThreadDelete(request)
	case MethodThreadIncrementElicitation, MethodThreadIncrementElicitationLegacy:
		return r.handleThreadIncrementElicitation(request)
	case MethodThreadDecrementElicitation, MethodThreadDecrementElicitationLegacy:
		return r.handleThreadDecrementElicitation(request)
	case MethodThreadSetName, MethodThreadNameSet:
		return r.handleThreadSetName(request)
	case MethodThreadUnsubscribe:
		return r.handleThreadUnsubscribe(request)
	case MethodThreadMemoryModeSet:
		return r.handleThreadMemoryModeSet(request)
	case MethodMemoryReset:
		return r.handleMemoryReset(request)
	case MethodRolloutCompress:
		return r.handleRolloutCompress(request)
	case MethodThreadCompactStart:
		return r.handleThreadCompactStart(request)
	case MethodThreadApproveGuardianDeniedAction:
		return r.handleThreadApproveGuardianDeniedAction(request)
	case MethodThreadMetadataUpdate:
		return r.handleThreadMetadataUpdate(request)
	case MethodThreadAttachmentAdd:
		return r.handleThreadAttachmentAdd(request)
	case MethodThreadAttachmentList:
		return r.handleThreadAttachmentList(request)
	case MethodThreadAttachmentOwnerList:
		return r.handleThreadAttachmentOwnerList(request)
	case MethodThreadAttachmentRemove:
		return r.handleThreadAttachmentRemove(request)
	case MethodThreadSectionMove:
		return r.handleThreadSectionMove(request)
	case MethodThreadSectionCreate:
		return r.handleThreadSectionCreate(request)
	case MethodThreadSectionUpdate:
		return r.handleThreadSectionUpdate(request)
	case MethodThreadSectionDelete:
		return r.handleThreadSectionDelete(request)
	case MethodThreadList:
		return r.handleThreadList(request)
	case MethodThreadSectionList:
		return r.handleThreadSectionList(request)
	case MethodThreadSearch:
		return r.handleThreadSearch(request)
	case MethodThreadSearchStream:
		return r.handleThreadSearchStream(request, nil)
	case MethodThreadSearchCancel, MethodThreadSearchStreamCancel:
		return r.handleThreadSearchCancel()
	case MethodThreadSearchOccurrences:
		return r.handleThreadSearchOccurrences(request)
	case MethodThreadLoadedList:
		return r.handleThreadLoadedList(request)
	case MethodThreadItemsList:
		return r.handleThreadItemsList(request)
	case MethodThreadTimelineList:
		return r.handleThreadTimelineList(request)
	case MethodThreadRealtimeList:
		return r.handleThreadRealtimeList(request)
	case MethodThreadItemsRead:
		return r.handleThreadItemsRead(request)
	case MethodThreadImagesRead:
		return r.handleThreadImagesRead(request)
	case MethodThreadTurnsList:
		return r.handleThreadTurnsList(request)
	case MethodThreadMetadataList:
		return r.handleThreadMetadataList(request)
	case MethodThreadRevert:
		return r.handleThreadRevert(request)
	case MethodThreadQueueAdd:
		return r.handleThreadQueueAdd(request)
	case MethodThreadQueueList:
		return r.handleThreadQueueList(request)
	case MethodThreadQueueUpdate:
		return r.handleThreadQueueUpdate(request)
	case MethodThreadQueueDelete:
		return r.handleThreadQueueDelete(request)
	case MethodThreadQueueReorder:
		return r.handleThreadQueueReorder(request)
	case MethodThreadInjectItems:
		return r.handleThreadInjectItems(request)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknownMethod, request.Method)
	}
}

func (r *Router) handleThreadStart(request *Request) (*ThreadStartResponse, error) {
	var params ThreadStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if err := threadStartHistoryModeError(&params); err != nil {
		return nil, err
	}
	if err := threadLifecycleSandboxPermissionsError(params.Permissions, params.Sandbox); err != nil {
		return nil, err
	}
	if err := r.checkLocalSessionAllowed(); err != nil {
		return nil, err
	}
	if params.Ephemeral && params.DaybreakEnabled != nil {
		// Rust #45513: an ephemeral thread cannot save the initial Daybreak
		// preference.
		return nil, jsonRPCInvalidRequest("daybreakEnabled is not supported for ephemeral threads")
	}
	threadID := newThreadID()
	now := r.now().UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	historyMode := string(params.HistoryMode)
	if historyMode == "" {
		historyMode = string(r.defaultHistoryMode)
		if historyMode == "" {
			historyMode = string(ThreadHistoryLegacy)
		}
	}
	threadSource := ""
	if params.ThreadSource != nil {
		threadSource = string(*params.ThreadSource)
	}
	cwd := effectiveThreadStartCWD(&params, routerDefaultCWD(r))
	precomputedPath := rollout.PathForThread(codexHomeFromSessionStore(r.store), string(threadID), now)
	extra := threadStartExtra(&params)
	runtimeWorkspaceRoots := threadRuntimeWorkspaceRoots(cwd, params.RuntimeWorkspaceRoots)
	if strings.TrimSpace(precomputedPath) != "" {
		extra = ensureRecordExtra(extra)
		extra["rollout_path"] = precomputedPath
	}
	if len(runtimeWorkspaceRoots) > 0 {
		extra = ensureRecordExtra(extra)
		extra["runtime_workspace_roots"] = append([]string(nil), runtimeWorkspaceRoots...)
	}
	serviceTier := threadLifecycleServiceTierForModel(nil, params.ServiceTierSet, params.ServiceTier, params.Model)
	record := &session.Record{
		ID:        threadID,
		SessionID: threadStartSessionID(&params, threadID),
		Preview:   params.Prompt,
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:           cwd,
			Model:         params.Model,
			ModelProvider: params.ModelProvider,
			ServiceTier:   serviceTier,
			// Rust's stdio app-server transport defaults every new thread's
			// session source to VSCode, and Go's raw app-server mirrors that
			// client-agnostic default so thread/list and session metadata agree.
			Source:                  string(SessionSourceVsCode),
			ThreadSource:            threadSource,
			DaybreakEnabled:         cloneOptionalBool(params.DaybreakEnabled),
			HistoryMode:             historyMode,
			SessionPrefix:           session.PrefixForSessionID(string(threadID)),
			DynamicTools:            cloneRawMessages(params.DynamicTools),
			SelectedCapabilityRoots: rawSelectedCapabilityRoots(params.SelectedCapabilityRoots),
			Extra:                   extra,
		},
	}
	record.Metadata.CreatorUserID, record.Metadata.CreatorAccountID = r.creatorIdentityForThread()
	if r.recordAccountScoped() {
		record.Metadata.AccountScoped = true
	}
	if window := newContextWindowID(); window != "" {
		record.Metadata.ContextWindow = json.RawMessage(`{"window_id":` + strconv.Quote(window) + `}`)
	}
	if gitInfo, ok := utils.CollectGitInfoFromDir(cwd); ok && gitInfo != nil {
		record.Metadata.Git = map[string]string{
			"sha":            strings.TrimSpace(gitInfo.CommitHash),
			"branch":         strings.TrimSpace(gitInfo.Branch),
			"origin_url":     strings.TrimSpace(gitInfo.RepositoryURL),
			"commit_hash":    strings.TrimSpace(gitInfo.CommitHash),
			"repository_url": strings.TrimSpace(gitInfo.RepositoryURL),
		}
	}
	if r.daybreakProgramPropagationEnrollment != nil {
		enrolled := r.daybreakProgramPropagationEnrollment(&params)
		record.DaybreakProgramPropagationEnrolled = &enrolled
	}
	if err := r.store.Create(record); err != nil {
		return nil, err
	}
	r.setHistoryInitialization(record.ID, session.HistoryInitializationNew)
	if err := r.retainLiveThreadContext(hostRequestContext(request), record); err != nil {
		_ = r.store.Delete(record.ID)
		return nil, err
	}
	r.setDaybreakProgramPropagationEnrollment(record.ID, record.DaybreakProgramPropagationEnrolled)
	if !params.Ephemeral && !r.deferThreadStartRollout && len(record.Items) > 0 {
		if err := r.createThreadRollout(record, now); err != nil {
			r.releaseLiveThreads([]session.ThreadID{record.ID})
			_ = r.store.Delete(record.ID)
			return nil, err
		}
	}
	path := r.threadRolloutPath(record)
	thread := BuildThread(record, path, true)
	if thread != nil {
		thread.Status = IdleStatus()
	}
	return &ThreadStartResponse{
		Thread:                  thread,
		CWD:                     cwd,
		RuntimeWorkspaceRoots:   runtimeWorkspaceRoots,
		ActivePermissionProfile: activePermissionProfileFromID(params.Permissions),
		ServiceTier:             stringPtrIfNotEmpty(serviceTier),
		DisabledPluginIDs:       disabledPluginIDsFromRecord(record),
		IsolatedDynamicTools:    threadStartRequestsIsolation(&params),
	}, nil
}

func (r *Router) creatorIdentityForThread() (string, string) {
	if r == nil || r.creatorIdentity == nil {
		return "", ""
	}
	userID, accountID := r.creatorIdentity()
	return strings.TrimSpace(userID), strings.TrimSpace(accountID)
}

func newThreadID() session.ThreadID {
	if id, err := uuid.NewV7(); err == nil {
		return session.ThreadID(id.String())
	}
	return session.ThreadID(uuid.NewString())
}

func effectiveThreadStartCWD(params *ThreadStartParams, fallback string) string {
	if params != nil {
		if cwd := strings.TrimSpace(params.CWD); cwd != "" {
			return cwd
		}
	}
	return strings.TrimSpace(fallback)
}

func routerDefaultCWD(r *Router) string {
	if cwd := processCWD(); cwd != "" {
		return cwd
	}
	if r != nil && r.store != nil {
		return strings.TrimSpace(codexHomeFromSessionStore(r.store))
	}
	return ""
}

func processCWD() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(cwd)
}

// mergeResumeMetadata copies the metadata mutations made by a cold resume
// onto the complete persisted record loaded for a metadata-only resume.
func mergeResumeMetadata(updated, persisted *session.Record) *session.Record {
	if persisted == nil {
		return updated
	}
	if updated == nil {
		return persisted
	}
	persisted.Metadata = updated.Metadata
	return persisted
}

// refreshedResumeRecord reads the stored snapshot again while the resume holds
// writer ownership. A previous writer can commit after readThreadRecord and
// before AcquireLiveThreadRetention; restoring the pre-acquisition snapshot would
// drop that history (Rust #49599). A missing store record keeps the rollout-path
// fallback that produced the initial snapshot.
func (r *Router) refreshedResumeRecord(retention *LiveThreadRetention, snapshot *session.Record, includeHistory bool) (*session.Record, error) {
	if retention == nil || snapshot == nil {
		return snapshot, nil
	}
	record, err := retention.ReadRecord(true, includeHistory)
	if errors.Is(err, session.ErrThreadNotFound) {
		return snapshot, nil
	}
	if err != nil {
		return nil, err
	}
	r.applyIndexedThreadName(record)
	return record, nil
}

func (r *Router) handleThreadResume(request *Request) (response *ThreadResumeResponse, err error) {
	var params ThreadResumeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if err := threadLifecycleSandboxPermissionsError(params.Permissions, params.Sandbox); err != nil {
		return nil, err
	}
	includeTurns := !params.ExcludeTurns
	if params.HistorySet {
		if err := r.checkLocalSessionAllowed(); err != nil {
			return nil, err
		}
		return r.handleThreadResumeHistory(request, &params, includeTurns)
	}
	var sourceID session.ThreadID
	var record *session.Record
	explicitRolloutPath := params.Path != nil && strings.TrimSpace(*params.Path) != ""
	if explicitRolloutPath {
		record, err = r.readThreadRecordFromRolloutPath(*params.Path, true, includeTurns)
		if err != nil {
			return nil, err
		}
		sourceID = record.ID
		if record != nil && record.Archived {
			return nil, threadResumeArchivedError(sourceID)
		}
	} else {
		sourceID, err = threadResumeSourceID(&params)
		if err != nil {
			return nil, err
		}
		record, err = r.readThreadRecord(sourceID, true, includeTurns)
		if err == nil && record != nil && record.Archived {
			return nil, threadResumeArchivedError(sourceID)
		}
		if err == nil && unmaterializedThread(record) {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("no rollout found for thread id %s", sourceID))
		}
		if err != nil {
			record, err = r.readThreadRecordFromRollout(sourceID, true, includeTurns)
			if err != nil {
				return nil, err
			}
			if record != nil && record.Archived {
				return nil, threadResumeArchivedError(sourceID)
			}
		}
	}
	if r.resumeAccountCheck != nil {
		clientName := ""
		if params.ClientName != nil {
			clientName = strings.TrimSpace(*params.ClientName)
		}
		if err := r.resumeAccountCheck(record, clientName); err != nil {
			return nil, err
		}
	}
	// Rust #57840: resume admits only the provider the current configuration
	// selects, so a chat never silently continues under another provider.
	if r.resumeModelProviderCheck != nil {
		if err := r.resumeModelProviderCheck(record, &params); err != nil {
			return nil, err
		}
	}
	// Rust #67973: an isolated thread has no saved context to rebuild, so it
	// cannot be resumed.
	if r.threadIsIsolated(record) {
		return nil, jsonRPCInvalidRequest(cannotResumeIsolatedThreadMessage)
	}
	paginatedResume := false
	if r.state != nil {
		mode, found, modeErr := r.threadHistoryModeWithRepair(sourceID)
		if modeErr != nil {
			return nil, modeErr
		}
		paginatedResume = found && strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated))
	}
	// Rust has one process-wide ThreadManager for all app-server connections.
	// Go uses one Router per connection, so consult the process live-thread
	// registry as well as this connection's manager.
	sourceWasLive := r.threadManager().LiveThread(record.ID) != nil ||
		(r.threadManager().reusesProcessLiveThreads() && r.store != nil && r.store.LiveThread(record.ID) != nil)
	if !sourceWasLive {
		// Rust #65609: a cold resume initializes a session, so the device policy
		// applies; a loaded thread keeps running.
		if err := r.checkLocalSessionAllowed(); err != nil {
			return nil, err
		}
	}
	// Rust #45487: the writer acquired for a cold resume stays owned by this
	// request until the resume succeeds, so a later failure discards it instead
	// of leaving persistence acquired for a thread the client never received.
	retention, retainErr := r.acquireLiveThreadRetentionContext(hostRequestContext(request), record)
	if retainErr != nil {
		return nil, retainErr
	}
	if retention != nil {
		defer func() {
			if err != nil {
				_ = retention.Discard()
				return
			}
			retention.Commit()
			r.setDaybreakProgramPropagationEnrollment(record.ID, record.DaybreakProgramPropagationEnrolled)
		}()
	}
	if !sourceWasLive && !explicitRolloutPath && retention != nil {
		record, err = r.refreshedResumeRecord(retention, record, includeTurns)
		if err != nil {
			return nil, err
		}
	}
	if includeTurns && !paginatedResume {
		r.attachRolloutTurnSnapshots(record)
	}
	var paginatedTurns []Turn
	if includeTurns && paginatedResume {
		paginatedTurns, err = r.loadPaginatedThreadFullTurns(string(sourceID))
		if err != nil {
			return nil, err
		}
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	applyThreadAllowedToolsExtra(record.Metadata.Extra, params.AllowedTools)
	var restoredSettings restoredThreadSettings
	var restoredModelSettings persistedModelSettings
	if !sourceWasLive {
		// Rust #57227: a cold resume restores the permissions the thread
		// acknowledged instead of the stale TurnContext recorded by a running
		// turn. A live thread's current settings are already authoritative.
		restoredSettings = r.restorePersistedResumeSettings(record, &params)
		if params.Permissions != nil {
			if profile := strings.TrimSpace(*params.Permissions); profile != "" && record.Metadata.ActivePermissionProfile != profile {
				record.Metadata.ActivePermissionProfile = profile
				restoredSettings.changed = true
			}
		}
		// Rust #55923: the resumed model selections come from the thread-owned
		// settings snapshot unless the caller overrode them explicitly.
		var modelChanged bool
		restoredModelSettings, modelChanged = r.restoreColdResumeModelSettings(record, &params)
		if modelChanged {
			restoredSettings.changed = true
		}
	}
	if restoredSettings.changed {
		// A metadata-only resume (excludeTurns) avoids loading history into the
		// response snapshot. Persist restored metadata against the complete
		// record so Save cannot overwrite the stored item list with nil.
		persisted := record
		if !includeTurns {
			persisted, err = r.readThreadRecord(record.ID, true, true)
			if err != nil {
				return nil, err
			}
			persisted = mergeResumeMetadata(record, persisted)
		}
		if err := r.saveThreadRecord(persisted); err != nil {
			return nil, err
		}
	}
	if !sourceWasLive {
		// Rust #62879: a cold resume has no live attachment, so the new session
		// reports false even when propagation is enabled at startup.
		enrolled := false
		record.DaybreakProgramPropagationEnrolled = &enrolled
		r.setHistoryInitialization(record.ID, session.HistoryInitializationColdResume)
	} else if existing := r.historyInitializationForThread(record.ID); existing != "" {
		r.setHistoryInitialization(record.ID, existing)
	}
	path := r.threadRolloutPath(record)
	if params.Path != nil && strings.TrimSpace(*params.Path) != "" {
		path = strings.TrimSpace(*params.Path)
	}
	// Rust #41567: a cold resume without an explicit cwd restores the thread's
	// owned settings snapshot cwd (not a fork-copied one from another thread).
	ownedCWD := r.latestPersistedOwnedThreadCWD(string(record.ID), record)
	cwd := firstNonEmpty(stringPtrValue(params.CWD), ownedCWD, record.Metadata.CWD)
	runtimeWorkspaceRoots, err := r.resumedThreadRuntimeWorkspaceRoots(record, cwd, params.RuntimeWorkspaceRoots)
	if err != nil {
		return nil, err
	}
	thread := BuildThread(record, path, includeTurns && !paginatedResume)
	if thread != nil {
		thread.Status = IdleStatus()
		if includeTurns && paginatedResume {
			thread.Turns = paginatedTurns
		}
	}
	approvalPolicy := restoredSettings.approvalPolicyResponse(params.ApprovalPolicy)
	if approvalPolicy == nil {
		if value, ok := r.latestPersistedApprovalPolicy(record); ok {
			approvalPolicy = value
		}
	}
	if approvalPolicy == nil {
		if value, ok := params.Config["approval_policy"]; ok {
			if _, valid := parseTurnApprovalPolicy(value); valid {
				approvalPolicy = value
			}
		}
	}
	if approvalPolicy == nil && record != nil && strings.TrimSpace(record.Metadata.ApprovalPolicy) != "" {
		approvalPolicy = record.Metadata.ApprovalPolicy
	}
	response = &ThreadResumeResponse{
		Thread:                  thread,
		CWD:                     cwd,
		Model:                   firstNonEmpty(stringPtrValue(params.Model), record.Metadata.Model),
		ModelProvider:           firstNonEmpty(stringPtrValue(params.ModelProvider), record.Metadata.ModelProvider),
		ServiceTier:             resumeServiceTier(&params, record, restoredModelSettings),
		ApprovalPolicy:          approvalPolicy,
		ApprovalsReviewer:       restoredSettings.approvalsReviewerResponse(params.ApprovalsReviewer),
		CollaborationMode:       r.latestPersistedCollaborationMode(string(sourceID), record),
		Sandbox:                 params.Sandbox,
		RuntimeWorkspaceRoots:   runtimeWorkspaceRoots,
		InstructionSources:      threadRecordInstructionSources(record),
		ActivePermissionProfile: restoredSettings.activePermissionProfileResponse(params.Permissions),
		DisabledPluginIDs:       disabledPluginIDsFromRecord(record),
	}
	if paginatedResume {
		var head *state.ThreadHistoryHead
		head, err = r.paginatedResumeHistoryHead(string(sourceID))
		if err != nil {
			return nil, err
		}
		response.TurnsBackwardsCursor = head.TurnsBackwardsCursor
		response.ItemsBackwardsCursor = head.ItemsBackwardsCursor
		response.ItemsRevision = head.ItemsRevision
	} else if r.state == nil {
		cursorRecord := record
		if !includeTurns {
			if params.Path != nil && strings.TrimSpace(*params.Path) != "" {
				cursorRecord, err = r.readThreadRecordFromRolloutPath(*params.Path, true, true)
			} else {
				cursorRecord, err = r.readThreadRecord(sourceID, true, true)
				if err != nil {
					cursorRecord, err = r.readThreadRecordFromRollout(sourceID, true, true)
				}
			}
			if err != nil {
				return nil, err
			}
			r.attachRolloutTurnSnapshots(cursorRecord)
		}
		response.TurnsBackwardsCursor, response.ItemsBackwardsCursor = threadResumeHeadCursors(cursorRecord)
	}
	if ShouldRedactThreadResumePayloads(params.ClientName) && response.Thread != nil {
		response.Thread.Turns = RedactThreadResumePayloads(response.Thread.Turns)
	}
	if params.InitialTurnsPage != nil {
		var page *TurnsPage
		if paginatedResume {
			page, err = r.buildPaginatedResumeInitialTurnsPage(string(sourceID), params.InitialTurnsPage, nil)
		} else {
			pageRecord := record
			if !includeTurns {
				if params.Path != nil && strings.TrimSpace(*params.Path) != "" {
					pageRecord, err = r.readThreadRecordFromRolloutPath(*params.Path, true, true)
				} else {
					pageRecord, err = r.readThreadRecord(sourceID, true, true)
					if err != nil {
						pageRecord, err = r.readThreadRecordFromRollout(sourceID, true, true)
					}
				}
				if err == nil {
					r.attachRolloutTurnSnapshots(pageRecord)
				}
			}
			if err == nil {
				page, err = BuildTurnsResponse(pageRecord, &ThreadTurnsListParams{
					ThreadID:      string(sourceID),
					Limit:         params.InitialTurnsPage.Limit,
					SortDirection: params.InitialTurnsPage.SortDirection,
					ItemsView:     params.InitialTurnsPage.ItemsView,
				})
			}
		}
		if err != nil {
			return nil, err
		}
		if ShouldRedactThreadResumePayloads(params.ClientName) {
			page = RedactTurnsPagePayloads(page)
		}
		response.InitialTurnsPage = page
	}
	// Rust #43848 checkpoints the effective settings during resume so an
	// override survives another resume even before a turn runs. Go retains the
	// thread while handling the request, so this must not depend on whether the
	// source was already live.
	r.checkpointThreadResumeSettings(record.ID, record, response, runtimeWorkspaceRoots)
	return response, nil
}

// paginatedResumeHistoryHead reads the newest turn and item cursors together with
// the persisted-items revision (Rust #66798 `read_history_head`): one store call
// keeps the cursors and the revision on a single SQLite snapshot, and no item
// payloads are loaded for a paginated resume.
func (r *Router) paginatedResumeHistoryHead(threadID string) (*state.ThreadHistoryHead, error) {
	head, err := r.state.ReadThreadHistoryHead(context.Background(), threadID)
	if err != nil {
		return nil, paginatedThreadHistoryError(err, false)
	}
	return head, nil
}

func (r *Router) buildPaginatedResumeInitialTurnsPage(threadID string, params *ThreadInitialPageParams, options *turnsResponseOptions) (*TurnsPage, error) {
	if params == nil {
		return nil, nil
	}
	return r.buildPaginatedThreadTurnsResponse(&ThreadTurnsListParams{
		ThreadID: threadID, Limit: params.Limit, SortDirection: params.SortDirection, ItemsView: params.ItemsView,
	}, options)
}

func (r *Router) loadPaginatedThreadFullTurns(threadID string) ([]Turn, error) {
	return r.loadPaginatedThreadFullTurnsWithOptions(threadID, nil)
}

func (r *Router) loadPaginatedThreadFullTurnsWithOptions(threadID string, options *turnsResponseOptions) ([]Turn, error) {
	limit := threadTurnsMaxLimit
	var cursor *string
	turns := []Turn{}
	for {
		page, err := r.buildPaginatedThreadTurnsResponse(&ThreadTurnsListParams{
			ThreadID: threadID, Cursor: cursor, Limit: &limit, SortDirection: SortAsc, ItemsView: TurnItemsFull,
		}, options)
		if err != nil {
			return nil, err
		}
		turns = append(turns, page.Data...)
		if page.NextCursor == nil {
			return turns, nil
		}
		if cursor != nil && *cursor == *page.NextCursor {
			return nil, fmt.Errorf("failed to load full thread turns for %s: thread store returned a repeated cursor", threadID)
		}
		cursor = page.NextCursor
	}
}

func (r *Router) handleThreadResumeHistory(request *Request, params *ThreadResumeParams, includeTurns bool) (response *ThreadResumeResponse, err error) {
	if r == nil || r.store == nil {
		return nil, fmt.Errorf("%w: router is not configured", ErrInvalidRequest)
	}
	now := r.now().UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	items, err := sessionItemsFromResumeHistory(params.History, now)
	if err != nil {
		return nil, err
	}
	threadID := session.ThreadID("thread-history-" + safeIdentifier(request.ID.String()) + "-" + safeIdentifier(fmt.Sprintf("%d", now.UnixNano())))
	modelID := stringPtrValue(params.Model)
	serviceTier := threadLifecycleServiceTierForModel(nil, params.ServiceTierSet, params.ServiceTier, modelID)
	cwd := stringPtrValue(params.CWD)
	runtimeWorkspaceRoots := threadRuntimeWorkspaceRoots(cwd, params.RuntimeWorkspaceRoots)
	extra := map[string]any{
		"history_resume":                      true,
		session.HistoryInitializationExtraKey: string(session.HistoryInitializationSuppliedHistory),
	}
	if len(runtimeWorkspaceRoots) > 0 {
		extra["runtime_workspace_roots"] = append([]string(nil), runtimeWorkspaceRoots...)
	}
	record := &session.Record{
		ID:        threadID,
		SessionID: string(threadID),
		Preview:   historyPreview(items),
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:           cwd,
			Model:         modelID,
			ModelProvider: stringPtrValue(params.ModelProvider),
			ServiceTier:   serviceTier,
			Source:        string(SessionSourceVsCode),
			HistoryMode:   string(ThreadHistoryLegacy),
			SessionPrefix: session.PrefixForSessionID(string(threadID)),
			Extra:         extra,
		},
		Items: items,
	}
	// Rust #57840: supplied-history resume validates the requested provider
	// before the new thread becomes durable.
	if r.resumeModelProviderCheck != nil {
		if checkErr := r.resumeModelProviderCheck(record, params); checkErr != nil {
			return nil, checkErr
		}
	}
	if err := r.store.Create(record); err != nil {
		return nil, err
	}
	r.setHistoryInitialization(record.ID, session.HistoryInitializationSuppliedHistory)
	// Rust #62879: supplied history is inherited context, so the new session
	// starts outside the Daybreak propagation experiment.
	enrolled := false
	record.DaybreakProgramPropagationEnrolled = &enrolled
	// Rust #45487: a supplied-history resume creates a thread with inherited
	// context, so it acquires persistence like thread creation and releases the
	// writer if initialization fails.
	retention, retainErr := r.acquireLiveThreadRetentionContext(hostRequestContext(request), record)
	if retainErr != nil {
		_ = r.store.Delete(record.ID)
		return nil, retainErr
	}
	if retention != nil {
		defer func() {
			if err != nil {
				_ = retention.Discard()
				r.deleteThreadRollouts(record.ID)
				_ = r.store.Delete(record.ID)
				return
			}
			retention.Commit()
			r.setDaybreakProgramPropagationEnrollment(record.ID, record.DaybreakProgramPropagationEnrolled)
		}()
	}
	if err := r.createThreadRollout(record, now); err != nil {
		return nil, err
	}
	path := r.threadRolloutPath(record)
	response = &ThreadResumeResponse{
		Thread:                  BuildThread(record, path, true),
		Model:                   modelID,
		ModelProvider:           stringPtrValue(params.ModelProvider),
		CWD:                     cwd,
		ServiceTier:             stringPtrIfNotEmpty(serviceTier),
		RuntimeWorkspaceRoots:   runtimeWorkspaceRoots,
		ActivePermissionProfile: activePermissionProfileFromID(params.Permissions),
		DisabledPluginIDs:       disabledPluginIDsFromRecord(record),
	}
	if r.state == nil {
		response.TurnsBackwardsCursor, response.ItemsBackwardsCursor = threadResumeHeadCursors(record)
	}
	if params.InitialTurnsPage != nil {
		page, err := BuildTurnsResponse(record, &ThreadTurnsListParams{
			ThreadID:      string(threadID),
			Limit:         params.InitialTurnsPage.Limit,
			SortDirection: params.InitialTurnsPage.SortDirection,
			ItemsView:     params.InitialTurnsPage.ItemsView,
		})
		if err != nil {
			return nil, err
		}
		response.InitialTurnsPage = page
	}
	if !includeTurns && response.Thread != nil {
		response.Thread.Turns = []Turn{}
	}
	if ShouldRedactThreadResumePayloads(params.ClientName) && response.Thread != nil {
		response.Thread.Turns = RedactThreadResumePayloads(response.Thread.Turns)
		if response.InitialTurnsPage != nil {
			response.InitialTurnsPage.Data = RedactThreadResumePayloads(response.InitialTurnsPage.Data)
		}
	}
	return response, nil
}

func threadResumeHeadCursors(record *session.Record) (*string, *string) {
	if record == nil {
		return nil, nil
	}
	turns := turnsFromRecord(record)
	var turnsCursor *string
	if len(turns) > 0 {
		if cursor, err := serializeThreadTurnsCursor(turns[len(turns)-1].ID, true); err == nil {
			turnsCursor = stringPtrIfNotEmpty(cursor)
		}
	}
	hasItems := false
	for i := range record.Items {
		if !sessionItemIsHiddenThreadItem(&record.Items[i]) {
			hasItems = true
			break
		}
	}
	var itemsCursor *string
	if hasItems {
		itemsCursor = stringPtrIfNotEmpty("0")
	}
	return turnsCursor, itemsCursor
}

func resumeServiceTier(params *ThreadResumeParams, record *session.Record, restored persistedModelSettings) *string {
	modelID := ""
	if record != nil {
		modelID = record.Metadata.Model
	}
	if params != nil && params.Model != nil {
		modelID = stringPtrValue(params.Model)
	}
	if params != nil && (params.ServiceTierSet || params.ServiceTier != nil) {
		return stringPtrIfNotEmpty(effectiveSelectedServiceTier(nil, threadLifecycleServiceTier(params.ServiceTierSet, params.ServiceTier), modelID))
	}
	// Rust #55923 restores the selected tier from the thread-owned snapshot and
	// reports the effective (model-filtered) value, so an unsupported saved
	// tier stays persisted without reaching the response.
	if restored.ServiceTier != nil {
		return stringPtrIfNotEmpty(effectiveSelectedServiceTier(nil, *restored.ServiceTier, modelID))
	}
	if record != nil && strings.TrimSpace(record.Metadata.ServiceTier) != "" {
		return cloneString(&record.Metadata.ServiceTier)
	}
	return nil
}

func threadLifecycleServiceTier(set bool, value *string) string {
	if set && value == nil {
		return model.ServiceTierDefaultRequestValue
	}
	return model.NormalizeServiceTierRequestValue(stringPtrValue(value))
}

func threadLifecycleServiceTierForModel(service *model.ModelService, set bool, value *string, modelID string) string {
	return threadLifecycleServiceTierForRequest(service, threadLifecycleServiceTier(set, value), modelID)
}

func threadLifecycleServiceTierForRequest(service *model.ModelService, requested string, modelID string) string {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return ""
	}
	if requested == model.ServiceTierDefaultRequestValue {
		return model.ServiceTierDefaultRequestValue
	}
	if service == nil {
		service = model.NewModelService(nil)
	}
	info := service.Info(&model.ModelInfoReadParams{Model: strings.TrimSpace(modelID), RefreshStrategy: string(model.RefreshOffline)})
	return model.ServiceTierForSelectedRequest(info, requested)
}

func threadRuntimeWorkspaceRoots(cwd string, roots []string) []string {
	values := roots
	if len(values) == 0 {
		values = []string{cwd}
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		cleaned := cleanRuntimeWorkspaceRoot(value)
		if cleaned == "" {
			continue
		}
		seen := false
		for _, existing := range out {
			if sameAppPath(existing, cleaned) {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, cleaned)
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

func cleanRuntimeWorkspaceRoot(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "/") {
		return pathpkg.Clean(strings.ReplaceAll(value, `\`, "/"))
	}
	if !isAbsoluteAppPath(value) {
		if absolute, err := filepath.Abs(value); err == nil {
			value = absolute
		}
	}
	return filepath.Clean(value)
}

func threadRecordRuntimeWorkspaceRoots(record *session.Record, cwd string, roots []string) []string {
	if roots != nil {
		return threadRuntimeWorkspaceRoots(cwd, roots)
	}
	if record != nil {
		if stored := stringSliceFromAny(record.Metadata.Extra["runtime_workspace_roots"]); len(stored) > 0 {
			return retargetRuntimeWorkspaceRoots(stored, record.Metadata.CWD, cwd)
		}
	}
	return threadRuntimeWorkspaceRoots(cwd, nil)
}

// resumedThreadRuntimeWorkspaceRoots mirrors Rust #43848's resume selection:
// an explicit request value wins; otherwise the newest owned settings snapshot
// is authoritative (even when it records no roots); startup metadata is only
// consulted when the thread has no owned snapshot at all. Restored roots are
// retargeted from the saved cwd and validated for the current host.
func (r *Router) resumedThreadRuntimeWorkspaceRoots(record *session.Record, cwd string, requested []string) ([]string, error) {
	if requested != nil {
		return threadRuntimeWorkspaceRoots(cwd, requested), nil
	}
	if record == nil {
		return threadRuntimeWorkspaceRoots(cwd, nil), nil
	}
	if snapshot, ok := r.latestPersistedOwnedThreadSettings(string(record.ID), record); ok {
		if snapshot.RuntimeWorkspaceRoots == nil {
			// The snapshot is authoritative. Missing roots do not resurrect a
			// stale selection from startup metadata.
			return threadRuntimeWorkspaceRoots(cwd, nil), nil
		}
		roots := retargetRuntimeWorkspaceRoots(*snapshot.RuntimeWorkspaceRoots, snapshot.CWD, cwd)
		if err := validateRestoredRuntimeWorkspaceRoots(roots); err != nil {
			return nil, err
		}
		return roots, nil
	}
	if stored := stringSliceFromAny(record.Metadata.Extra["runtime_workspace_roots"]); len(stored) > 0 {
		roots := retargetRuntimeWorkspaceRoots(stored, record.Metadata.CWD, cwd)
		if err := validateRestoredRuntimeWorkspaceRoots(roots); err != nil {
			return nil, err
		}
		return roots, nil
	}
	return threadRuntimeWorkspaceRoots(cwd, nil), nil
}

// retargetRuntimeWorkspaceRoots mirrors Rust #43848's
// replace_path_and_deduplicate: a cwd-only update replaces the saved cwd root
// while preserving additional roots, and the result is deduplicated.
func retargetRuntimeWorkspaceRoots(stored []string, oldCWD string, newCWD string) []string {
	if len(stored) == 0 {
		return threadRuntimeWorkspaceRoots(newCWD, nil)
	}
	target := strings.TrimSpace(newCWD)
	if target == "" {
		target = oldCWD
	}
	out := make([]string, 0, len(stored)+1)
	for _, root := range stored {
		if oldCWD != "" && sameAppPath(root, oldCWD) {
			root = target
		}
		cleaned := cleanRuntimeWorkspaceRoot(root)
		if cleaned == "" {
			continue
		}
		seen := false
		for _, existing := range out {
			if sameAppPath(existing, cleaned) {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, cleaned)
		}
	}
	if len(out) == 0 {
		return threadRuntimeWorkspaceRoots(target, nil)
	}
	return out
}

// validateRestoredRuntimeWorkspaceRoots mirrors Rust #43848's current-host
// validation: saved executor paths from another OS must not be reused
// silently. Callers can provide runtimeWorkspaceRoots explicitly to override.
func validateRestoredRuntimeWorkspaceRoots(roots []string) error {
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		if _, err := utils.FromHostNativePath(root); err != nil {
			return &restoredRuntimeWorkspaceRootsError{message: fmt.Sprintf(
				"cannot restore workspace root `%s` on this host: %v. Pass `runtimeWorkspaceRoots` with valid local paths or an empty list.",
				root, err,
			)}
		}
	}
	return nil
}

// restoredRuntimeWorkspaceRootsError mirrors Rust's invalid_params response
// for a saved workspace root that cannot be parsed on the current host.
type restoredRuntimeWorkspaceRootsError struct {
	message string
}

func (e *restoredRuntimeWorkspaceRootsError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

func (e *restoredRuntimeWorkspaceRootsError) Unwrap() error {
	return ErrInvalidParams
}

func (e *restoredRuntimeWorkspaceRootsError) Is(target error) bool {
	return target == ErrInvalidParams
}

func recordModelPtr(record *session.Record) *string {
	if record == nil {
		return nil
	}
	value := strings.TrimSpace(record.Metadata.Model)
	if value == "" {
		return nil
	}
	return &value
}

func recordModelProviderPtr(record *session.Record) *string {
	if record == nil {
		return nil
	}
	value := strings.TrimSpace(record.Metadata.ModelProvider)
	if value == "" {
		return nil
	}
	return &value
}

// checkpointThreadResumeSettings writes the settings a cold resume made
// effective, including any explicit runtimeWorkspaceRoots override, so the
// next resume restores the same selection when no turn has run (Rust #43848).
func (r *Router) checkpointThreadResumeSettings(threadID session.ThreadID, record *session.Record, response *ThreadResumeResponse, roots []string) {
	if r == nil || response == nil || strings.TrimSpace(string(threadID)) == "" {
		return
	}
	approvalPolicy := ""
	if value, ok := response.ApprovalPolicy.(string); ok {
		approvalPolicy = strings.TrimSpace(value)
	}
	var collaborationMode json.RawMessage
	if response.CollaborationMode != nil {
		if encoded, err := json.Marshal(response.CollaborationMode); err == nil {
			collaborationMode = encoded
		}
	}
	settings := rollout.ThreadSettingsApplied{
		Model:             strings.TrimSpace(response.Model),
		ModelProviderID:   strings.TrimSpace(response.ModelProvider),
		ApprovalPolicy:    approvalPolicy,
		CWD:               response.CWD,
		ServiceTier:       threadRecordSelectedServiceTier(record),
		ReasoningSummary:  threadRecordReasoningSummary(record),
		Personality:       threadRecordPersonality(record),
		CollaborationMode: collaborationMode,
	}
	if response.ApprovalsReviewer != nil {
		settings.ApprovalsReviewer = strings.TrimSpace(*response.ApprovalsReviewer)
	}
	if settings.Model == "" {
		settings.Model = strings.TrimSpace(record.Metadata.Model)
	}
	if settings.ModelProviderID == "" {
		settings.ModelProviderID = strings.TrimSpace(record.Metadata.ModelProvider)
	}
	// Rust #59272: a resumed thread keeps the requested selection it restored,
	// not the effective value a requirement imposed.
	if record != nil {
		if overrides := threadRecordConfigOverrides(record); overrides != nil {
			if value, _ := overrides["requested_approvals_reviewer"].(string); strings.TrimSpace(value) != "" {
				reviewer := strings.TrimSpace(value)
				settings.RequestedApprovalsReviewer = &reviewer
			}
		}
	}
	if response.ActivePermissionProfile != nil {
		if encoded, err := json.Marshal(response.ActivePermissionProfile); err == nil {
			settings.ActivePermissionProfile = encoded
		}
	} else if record != nil {
		// Rust #57227: an unnamed base profile survives only while no named
		// profile applies, and only when it came from an attributable snapshot.
		if raw, ok := record.Metadata.Extra["permission_profile"]; ok && raw != nil {
			if encoded, err := json.Marshal(raw); err == nil {
				settings.PermissionProfile = encoded
			}
		}
	}
	snapshotRoots := append([]string{}, roots...)
	settings.RuntimeWorkspaceRoots = &snapshotRoots
	// Rust #56250: resuming with unchanged settings must not append another
	// checkpoint, but changed settings persist even when no turn follows.
	if r.threadSettingsCheckpointMatches(threadID, record, settings) {
		return
	}
	_ = r.appendThreadSettingsAppliedSnapshot(threadID, settings, r.now())
}

// threadSettingsCheckpointMatches reports whether the latest settings snapshot
// owned by threadID already records settings.
func (r *Router) threadSettingsCheckpointMatches(threadID session.ThreadID, record *session.Record, settings rollout.ThreadSettingsApplied) bool {
	if r == nil || r.store == nil || record == nil || strings.TrimSpace(string(threadID)) == "" {
		return false
	}
	path := r.threadRolloutPath(record)
	if strings.TrimSpace(path) == "" {
		return false
	}
	if _, ok := rollout.ExistingRolloutPath(path); !ok {
		return false
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return false
	}
	persisted, ok := rollout.LatestPersistedOwnedThreadSettingsApplied(string(threadID), lines)
	return ok && rollout.ThreadSettingsAppliedEqual(persisted, settings)
}

func setThreadRecordRuntimeWorkspaceRoots(record *session.Record, roots []string) {
	if record == nil {
		return
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	if len(roots) > 0 {
		record.Metadata.Extra["runtime_workspace_roots"] = append([]string(nil), roots...)
		return
	}
	delete(record.Metadata.Extra, "runtime_workspace_roots")
}

func threadRecordInstructionSources(record *session.Record) []string {
	if record == nil {
		return []string{}
	}
	raw := stringSliceFromAny(record.Metadata.Extra["instruction_sources"])
	if len(raw) == 0 {
		return []string{}
	}
	sources := []string{}
	for _, source := range raw {
		sources = appendInstructionSource(sources, source)
	}
	if sources == nil {
		return []string{}
	}
	return sources
}

func setThreadRecordInstructionSources(record *session.Record, sources []string) {
	if record == nil {
		return
	}
	cleaned := []string{}
	for _, source := range sources {
		cleaned = appendInstructionSource(cleaned, source)
	}
	if len(cleaned) == 0 {
		if len(record.Metadata.Extra) > 0 {
			delete(record.Metadata.Extra, "instruction_sources")
		}
		return
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra["instruction_sources"] = append([]string(nil), cleaned...)
}

func threadResumeSourceID(params *ThreadResumeParams) (session.ThreadID, error) {
	if params == nil {
		return "", fmt.Errorf("%w: threadId is required", ErrInvalidRequest)
	}
	if params.Path != nil && strings.TrimSpace(*params.Path) != "" {
		threadID, err := rollout.ThreadIDFromPath(*params.Path)
		if err != nil {
			return "", err
		}
		return session.ThreadID(threadID), nil
	}
	return session.ThreadID(params.ThreadID), nil
}

func threadResumeArchivedError(threadID session.ThreadID) error {
	id := strings.TrimSpace(string(threadID))
	return jsonRPCInvalidRequest(fmt.Sprintf("session %s is archived. Run `codex unarchive %s` to unarchive it first.", id, id))
}

func (r *Router) readThreadRecordFromRollout(threadID session.ThreadID, includeArchived bool, includeHistory bool) (*session.Record, error) {
	if r == nil || r.store == nil {
		return nil, session.ErrThreadNotFound
	}
	for _, archived := range []bool{false, true} {
		if archived && !includeArchived {
			continue
		}
		path, err := r.findThreadRolloutPath(threadID, archived)
		if err != nil {
			continue
		}
		record, err := rollout.RecordFromPathResolved(codexHomeFromSessionStore(r.store), path, archived)
		if err != nil {
			return nil, err
		}
		if !includeHistory {
			record.Items = nil
		}
		r.applyIndexedThreadName(record)
		return record, nil
	}
	return nil, fmt.Errorf("%w: %s", session.ErrThreadNotFound, threadID)
}

func (r *Router) readThreadRecordFromRolloutPath(path string, includeArchived bool, includeHistory bool) (*session.Record, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: rollout path is required", ErrInvalidRequest)
	}
	// Rust resolves the requested path to whichever representation currently exists
	// (`thread-store/src/local/read_thread.rs::resolve_requested_rollout_path`, #54008),
	// so the logical `.jsonl` path a client obtained from thread/list keeps working
	// after startup compression replaced the file with its `.zst` sibling.
	resolved, ok := rollout.ExistingRolloutPath(trimmed)
	if !ok {
		// Rust inspects the requested metadata before resolving, so a directory keeps
		// reporting the directory error instead of a resolution miss.
		if info, statErr := os.Stat(trimmed); statErr == nil && info.IsDir() {
			return nil, fmt.Errorf("%w: path is a directory: %s", ErrInvalidRequest, trimmed)
		}
		return nil, fmt.Errorf("%w: failed to resolve rollout path `%s`: file does not exist", ErrInvalidRequest, trimmed)
	}
	archived := rolloutPathArchived(resolved)
	if archived && !includeArchived {
		return nil, fmt.Errorf("%w: %s", session.ErrThreadArchived, trimmed)
	}
	record, err := rollout.RecordFromPathResolved(codexHomeFromSessionStore(r.store), resolved, archived)
	if err != nil {
		return nil, err
	}
	if !includeHistory {
		record.Items = nil
	}
	r.applyIndexedThreadName(record)
	return record, nil
}

func rolloutPathArchived(path string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(path))
	for _, part := range strings.Split(cleaned, "/") {
		if part == rollout.ArchivedSessionsSubdir {
			return true
		}
	}
	return false
}

func (r *Router) repairThreadRecordFromRollout(threadID session.ThreadID) (*session.Record, error) {
	record, err := r.readThreadRecordFromRollout(threadID, true, true)
	if err != nil {
		return nil, err
	}
	if err := r.saveThreadRecord(record); err != nil {
		return nil, err
	}
	return record, nil
}

func (r *Router) repairThreadRecordFromActiveRollout(threadID session.ThreadID) (*session.Record, error) {
	record, err := r.readThreadRecordFromRollout(threadID, false, true)
	if err != nil {
		return nil, err
	}
	if err := r.saveThreadRecord(record); err != nil {
		return nil, err
	}
	return record, nil
}

func (r *Router) handleThreadRead(request *Request) (*ThreadReadResponse, error) {
	var params ThreadReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	record, err := r.readThreadRecord(session.ThreadID(params.ThreadID), true, params.IncludeTurns)
	if err != nil {
		record, err = r.readThreadRecordFromRollout(session.ThreadID(params.ThreadID), true, params.IncludeTurns)
		if err != nil {
			return nil, threadReadError(params.ThreadID, err)
		}
	}
	var paginatedTurns []Turn
	paginatedRead := false
	if params.IncludeTurns {
		if r.threadRolloutMissing(record) && !threadUsesPaginatedHistory(record) {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s is not materialized yet; includeTurns is unavailable before first user message", record.ID))
		}
		if r.state != nil {
			mode, found, modeErr := r.threadHistoryModeWithRepair(session.ThreadID(params.ThreadID))
			if modeErr != nil {
				return nil, modeErr
			}
			paginatedRead = found && strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated))
		}
		if paginatedRead {
			// Rust #57256: paginated reads come from the thread history store,
			// whose visible lineage stops at an attached fork's parent bookmark.
			paginatedTurns, err = r.loadPaginatedThreadFullTurns(params.ThreadID)
			if err != nil {
				return nil, err
			}
		} else {
			r.attachRolloutTurnSnapshots(record)
		}
	}
	path := r.threadRolloutPath(record)
	response := &ThreadReadResponse{Thread: BuildThread(record, path, params.IncludeTurns)}
	if response.Thread != nil && r.threadManager().LiveThread(session.ThreadID(params.ThreadID)) != nil {
		// Rust #61837: a loaded thread reuses the metadata it already read, so
		// its stored title is trimmed there instead of being re-read, and a
		// legacy thread never promotes a preview-equal title into a name.
		response.Thread.Name = displayThreadTitle(response.Thread.HistoryMode, response.Thread.Preview, response.Thread.Name)
	}
	if paginatedRead && response.Thread != nil {
		response.Thread.Turns = paginatedTurns
	}
	attachThreadReadState(r.state, response)
	return response, nil
}

func threadReadError(threadID string, err error) error {
	if errors.Is(err, session.ErrThreadNotFound) {
		return jsonRPCInvalidRequest(fmt.Sprintf("thread not loaded: %s", strings.TrimSpace(threadID)))
	}
	return err
}

func (r *Router) handleThreadFork(request *Request) (*ThreadForkResponse, error) {
	var params ThreadForkParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if err := threadLifecycleSandboxPermissionsError(params.Permissions, params.Sandbox); err != nil {
		return nil, err
	}
	if err := r.checkLocalSessionAllowed(); err != nil {
		return nil, err
	}
	mode := params.HistoryMode
	if mode == "" {
		mode = session.ForkAll
	}
	sourceID, err := threadForkSourceID(&params)
	if err != nil {
		return nil, err
	}
	sourceLocks, err := r.acquireForkSourceWriter(sourceID)
	if err != nil {
		return nil, err
	}
	defer closeTemporaryWriters(sourceLocks)
	sourceWasLive := r.liveThreadForFork(sourceID) != nil
	var sourceRecord *session.Record
	if params.Path != nil && strings.TrimSpace(*params.Path) != "" {
		sourceRecord, err = r.readThreadRecordFromRolloutPath(*params.Path, true, true)
		if err != nil {
			return nil, err
		}
	} else {
		if !sourceWasLive {
			var found bool
			sourceRecord, found, err = r.readPaginatedThreadRecordFromState(sourceID)
			if err != nil {
				return nil, err
			}
			if found {
				err = nil
			}
		}
		if sourceRecord == nil {
			sourceRecord, err = r.readThreadRecordForFork(sourceID, true, true)
		}
		if err != nil {
			sourceRecord, err = r.readThreadRecordFromRollout(sourceID, true, true)
			if err != nil {
				return nil, err
			}
		}
	}
	if sourceRecord != nil && sourceRecord.Archived {
		return nil, threadResumeArchivedError(sourceRecord.ID)
	}
	if params.AttachToSource {
		if r.state == nil {
			return nil, methodNotFound("attached threads is not supported yet")
		}
		if !threadUsesPaginatedHistory(sourceRecord) {
			return nil, jsonRPCInvalidRequest("attachToSource requires a paginated parent")
		}
	}
	if unmaterializedThread(sourceRecord) && !threadUsesPaginatedHistory(sourceRecord) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("no rollout found for thread id %s", sourceRecord.ID))
	}
	if err := validatePaginatedForkParams(sourceRecord, &params); err != nil {
		return nil, err
	}
	if !threadUsesPaginatedHistory(sourceRecord) {
		r.attachRolloutTurnSnapshots(sourceRecord)
	}
	forkOptions := session.ForkOptions{
		Mode:         mode,
		LastN:        params.LastN,
		LastTurnID:   params.LastTurnID,
		BeforeTurnID: params.BeforeTurnID,
		Ephemeral:    params.Ephemeral,
		Now:          r.now().UTC(),
	}
	if params.InheritedSessionID != nil {
		// Rust #61945: only a host-started fork may name the root session.
		forkOptions.SessionID = strings.TrimSpace(*params.InheritedSessionID)
	}
	if historyBase, prepared, prepareErr := r.preparePaginatedForkHistoryBase(sourceRecord, &params); prepareErr != nil {
		return nil, prepareErr
	} else if prepared {
		forkOptions.HistoryBase = historyBase
		forkOptions.HistoryBaseSet = true
	}
	record, err := r.store.ForkRecord(sourceRecord, forkOptions)
	if err != nil {
		return nil, threadForkRecordError(err)
	}
	if err := r.copyForkSessionModelIDs(sourceRecord.SessionID, record.SessionID); err != nil {
		_ = r.store.Delete(record.ID)
		return nil, fmt.Errorf("failed to copy session model IDs for fork: %w", err)
	}
	// Rust #62879: a fork starts without live propagation enrollment.
	enrolled := false
	record.DaybreakProgramPropagationEnrolled = &enrolled
	if strings.TrimSpace(params.BeforeTurnID) == "" && strings.TrimSpace(params.LastTurnID) == "" {
		r.appendLiveThreadItemsForFork(sourceID, record, mode, params.ExcludeTurns)
	}
	// Rust #60559: a reference-backed fork has no local opening user message in
	// its own rollout, so inherit the preview the source carries.
	if strings.TrimSpace(record.Preview) == "" && mode != session.ForkNone {
		record.Preview = r.inheritedForkPreview(sourceRecord)
	}
	if params.AttachToSource {
		// Attached forks are saved forks of their resolved source; unlike a
		// spawned agent, the relationship never enters the spawn graph.
		record.AttachedThreadParentID = record.ForkedFromID
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	initialization := session.HistoryInitializationColdFork
	if sourceWasLive {
		initialization = session.HistoryInitializationWarmFork
	}
	record.Metadata.Extra[session.HistoryInitializationExtraKey] = string(initialization)
	r.setHistoryInitialization(record.ID, initialization)
	// Rust's app-server fork does not inherit the source thread's session
	// source; the new thread is created under the app-server transport's
	// default source (VSCode for the stdio transport).
	record.Metadata.Source = string(SessionSourceVsCode)
	record.Metadata.CreatorUserID, record.Metadata.CreatorAccountID = r.creatorIdentityForThread()
	if !params.Ephemeral {
		record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
		record.Metadata.Extra["rollout_path"] = rollout.PathForThread(codexHomeFromSessionStore(r.store), string(record.ID), record.CreatedAt)
		if err := r.retainLiveThreadContext(hostRequestContext(request), record); err != nil {
			_ = r.store.Delete(record.ID)
			return nil, err
		}
		r.setDaybreakProgramPropagationEnrollment(record.ID, record.DaybreakProgramPropagationEnrolled)
	}
	applyThreadForkName(record, sourceRecord)
	if params.ThreadSource != nil {
		value := string(*params.ThreadSource)
		record.Metadata.ThreadSource = value
	}
	applyThreadForkOverrides(record, &params)
	if record.Metadata.Extra == nil {
		record.Metadata.Extra = map[string]any{}
	}
	if r != nil {
		cfg, cfgErr := config.LoadWithOptions(codexHomeFromSessionStore(r.store), &config.LoadOptions{CWD: record.Metadata.CWD})
		if cfgErr != nil || cfg == nil {
			cfg = &config.Config{Values: map[string]any{}}
		}
		applyRuntimeConfigOverrides(cfg, threadRecordConfigOverrides(record))
		_ = resetForkConversationWindowForConfig(record, cfg)
	}
	restoredForkSettings := restoredThreadSettings{}
	if sourceRecord != nil {
		// Rust #57227: a fork restores the permissions its source thread
		// acknowledged, whether the source is live or cold.
		restoredForkSettings = r.restorePersistedForkSettings(sourceRecord, record, &params)
	}
	// Rust #45579: a non-ephemeral fork owns a copy of the source thread's
	// current attachments (fresh ids and timestamps, same identities and
	// payloads) and publishes it with the fork; an ephemeral fork carries none.
	applyThreadForkAttachments(sourceRecord, record, params.Ephemeral, r.now().UTC())
	// Rust #44349: a forked thread reports `fork`, not `startup`, so startup
	// hooks do not re-run for inherited context.
	setThreadRecordPendingSessionStartSource(record, SessionStartSourceFork)
	runtimeWorkspaceRoots := threadRecordRuntimeWorkspaceRoots(record, record.Metadata.CWD, nil)
	if !params.Ephemeral {
		if err := r.saveThreadRecord(record); err != nil {
			r.rollbackThreadForkInitialization(record)
			return nil, err
		}
	}
	if !params.Ephemeral && explicitThreadName(record) {
		if err := rollout.AppendThreadName(codexHomeFromSessionStore(r.store), string(record.ID), record.Title); err != nil {
			r.rollbackThreadForkInitialization(record)
			return nil, err
		}
	}
	if !params.Ephemeral && params.DeferGoalContinuation {
		if _, err := r.inheritThreadGoalSnapshot(sourceRecord.ID, record.ID); err != nil {
			r.rollbackThreadForkInitialization(record)
			return nil, fmt.Errorf("failed to inherit source thread goal: %w", err)
		}
	}
	if !params.Ephemeral {
		if err := r.createThreadRollout(record, record.CreatedAt); err != nil {
			r.rollbackThreadForkInitialization(record)
			return nil, err
		}
	}
	if params.AttachToSource && r.state != nil && !params.Ephemeral {
		// Rust persists the attached fork's canonical rollout before it becomes
		// visible to database-only discovery, so indexing must follow creation.
		path := r.threadRolloutPath(record)
		if strings.TrimSpace(path) != "" {
			if err := r.state.ReconcileRollout(context.Background(), path, false); err != nil {
				r.rollbackThreadForkInitialization(record)
				return nil, fmt.Errorf("failed to index attached thread: %w", err)
			}
		}
	}
	// Rust #60559: persist the inherited preview so a reference-backed fork is
	// listed before it records its first local turn.
	if !params.Ephemeral && r.state != nil && strings.TrimSpace(record.Preview) != "" {
		if _, err := r.state.SetThreadPreviewIfEmpty(context.Background(), string(record.ID), record.Preview); err != nil {
			r.rollbackThreadForkInitialization(record)
			return nil, fmt.Errorf("failed to record inherited preview: %w", err)
		}
	}
	if params.ExcludeTurns {
		record.Items = nil
	}
	path := ""
	if !params.Ephemeral {
		path = r.threadRolloutPath(record)
	}
	thread := BuildThread(record, path, !params.ExcludeTurns)
	if thread != nil {
		thread.Status = IdleStatus()
	}
	if thread != nil && !params.Ephemeral && !params.ExcludeTurns && thread.HistoryMode == ThreadHistoryPaginated && r.state != nil {
		if turns, turnsErr := r.loadPaginatedThreadFullTurns(string(record.ID)); turnsErr == nil {
			thread.Turns = turns
		}
	}
	return &ThreadForkResponse{
		Thread:                  thread,
		ApprovalPolicy:          restoredForkSettings.approvalPolicyResponse(params.ApprovalPolicy),
		ApprovalsReviewer:       restoredForkSettings.approvalsReviewerResponse(params.ApprovalsReviewer),
		CWD:                     record.Metadata.CWD,
		Model:                   record.Metadata.Model,
		ModelProvider:           record.Metadata.ModelProvider,
		Sandbox:                 params.Sandbox,
		ServiceTier:             stringPtrIfNotEmpty(record.Metadata.ServiceTier),
		ReasoningEffort:         stringPtrIfNotEmpty(threadRecordReasoningEffort(record)),
		RuntimeWorkspaceRoots:   runtimeWorkspaceRoots,
		DisabledPluginIDs:       disabledPluginIDsFromRecord(record),
		ActivePermissionProfile: restoredForkSettings.activePermissionProfileResponse(params.Permissions),
	}, nil
}

// inheritedForkPreview derives the preview a reference-backed fork inherits
// (Rust #60559). Paginated sources keep their transcript in the thread history
// store, so the opening user message may be absent from the loaded record; the
// stored preview then seeds the fork instead, and the transcript supplies it
// when compaction removed the opening message from the model context.
func (r *Router) inheritedForkPreview(source *session.Record) string {
	if source == nil {
		return ""
	}
	if preview := strings.TrimSpace(source.Preview); preview != "" {
		return preview
	}
	if preview := historyPreview(source.Items); preview != "" {
		return preview
	}
	if r == nil || r.state == nil || !threadUsesPaginatedHistory(source) {
		return ""
	}
	page, err := r.state.ListThreadHistoryItems(context.Background(), state.ThreadHistoryListItemsParams{
		ThreadID: string(source.ID), PageSize: 64, SortDirection: state.ThreadHistorySortAsc,
	})
	if err != nil || page == nil {
		return ""
	}
	now := r.now().UTC()
	items := make([]session.Item, 0, len(page.Items))
	for index := range page.Items {
		raw := ThreadResumeHistoryItem(page.Items[index].ItemJSON)
		item, err := sessionItemFromResumeHistory(&raw, now, index)
		if err != nil || item.ID == "" {
			continue
		}
		items = append(items, item)
	}
	return historyPreview(items)
}

func validatePaginatedForkParams(source *session.Record, params *ThreadForkParams) error {
	// Rust #51884 prediction forks inherit the parent's persisted history even
	// though the fork itself is ephemeral.
	if params != nil && params.ExperimentalPredictionMode {
		return nil
	}
	if threadUsesPaginatedHistory(source) && params != nil && params.Ephemeral && !params.ExcludeTurns {
		return jsonRPCInvalidRequest("ephemeral paginated thread/fork requires `excludeTurns: true`")
	}
	return nil
}

func (r *Router) preparePaginatedForkHistoryBase(source *session.Record, params *ThreadForkParams) (*session.HistoryPosition, bool, error) {
	if !threadUsesPaginatedHistory(source) || r == nil || r.state == nil {
		return nil, false, nil
	}
	// A fresh paginated thread has a planned rollout path but no physical
	// history yet. Its latest fork boundary is the empty prefix, so querying the
	// SQLite lineage would incorrectly classify the absent rollout as corrupt.
	if unmaterializedThread(source) && (params == nil || (strings.TrimSpace(params.LastTurnID) == "" && strings.TrimSpace(params.BeforeTurnID) == "")) {
		return nil, true, nil
	}
	kind := state.ThreadHistoryForkLatest
	turnID := ""
	if params != nil {
		if strings.TrimSpace(params.LastTurnID) != "" {
			kind, turnID = state.ThreadHistoryForkThroughTurn, strings.TrimSpace(params.LastTurnID)
		} else if strings.TrimSpace(params.BeforeTurnID) != "" {
			kind, turnID = state.ThreadHistoryForkBeforeTurn, strings.TrimSpace(params.BeforeTurnID)
		}
	}
	position, err := r.state.PreparePaginatedFork(context.Background(), codexHomeFromSessionStore(r.store), string(source.ID), kind, turnID)
	if err != nil {
		return nil, true, paginatedForkPrepareError(err)
	}
	if position == nil {
		return nil, true, nil
	}
	return &session.HistoryPosition{
		ThreadID: session.ThreadID(position.ThreadID), EndOrdinalExclusive: position.EndOrdinalExclusive, EndByteOffset: position.EndByteOffset,
	}, true, nil
}

func paginatedForkPrepareError(err error) error {
	var historyErr *state.ThreadHistoryError
	if errors.As(err, &historyErr) {
		switch historyErr.Kind {
		case state.ThreadHistoryInvalidRequest:
			return jsonRPCInvalidRequest(historyErr.Error())
		case state.ThreadHistoryUnsupported:
			return methodNotFound("paginated_threads is not supported yet")
		case state.ThreadHistoryNotFound:
			return jsonRPCInvalidRequest("no rollout found for thread id " + historyErr.ThreadID)
		}
	}
	return fmt.Errorf("failed to prepare paginated fork: %w", err)
}

func (r *Router) rollbackThreadForkInitialization(record *session.Record) {
	if r == nil || r.store == nil || record == nil {
		return
	}
	r.releaseLiveThreads([]session.ThreadID{record.ID})
	r.deleteThreadRollouts(record.ID)
	_ = r.store.Delete(record.ID)
}

func threadForkRecordError(err error) error {
	if errors.Is(err, session.ErrInvalidThreadID) && (strings.Contains(err.Error(), "lastTurnId") || strings.Contains(err.Error(), "beforeTurnId")) {
		message := strings.TrimPrefix(err.Error(), session.ErrInvalidThreadID.Error()+": ")
		return jsonRPCInvalidRequest(message)
	}
	return err
}

func activePermissionProfileFromID(value *string) *sandbox.ActivePermissionProfile {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	return &sandbox.ActivePermissionProfile{ID: strings.TrimSpace(*value)}
}

func applyThreadForkOverrides(record *session.Record, params *ThreadForkParams) {
	if record == nil || params == nil {
		return
	}
	if params.CWD != nil {
		record.Metadata.CWD = stringPtrValue(params.CWD)
	}
	if params.Model != nil {
		record.Metadata.Model = stringPtrValue(params.Model)
	}
	if params.ModelProvider != nil {
		record.Metadata.ModelProvider = stringPtrValue(params.ModelProvider)
	}
	if params.BaseInstructions != nil {
		record.Metadata.BaseInstructions = stringPtrValue(params.BaseInstructions)
		record.Metadata.BaseInstructionsProvenance = &session.BaseInstructionsProvenance{Type: session.BaseInstructionsProvenanceCustom}
	}
	if params.DeveloperInstructions != nil {
		record.Metadata.Instructions = stringPtrValue(params.DeveloperInstructions)
	}
	if params.Permissions != nil {
		record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
		record.Metadata.Extra["permissions"] = stringPtrValue(params.Permissions)
	}
	runtimeWorkspaceRoots := threadRecordRuntimeWorkspaceRoots(record, record.Metadata.CWD, nil)
	if params.CWD != nil || params.RuntimeWorkspaceRoots != nil {
		updatedCWD := firstNonEmpty(stringPtrValue(params.CWD), record.Metadata.CWD)
		runtimeWorkspaceRoots = threadRuntimeWorkspaceRoots(updatedCWD, params.RuntimeWorkspaceRoots)
	}
	setThreadRecordRuntimeWorkspaceRoots(record, runtimeWorkspaceRoots)
	if params.Config != nil || params.UseSearchMcp != nil {
		record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
		overrides := mergeTurnConfigOverrides(threadRecordConfigOverrides(record), params.Config)
		overrides = threadConfigOverridesWithUseSearchMcp(overrides, params.UseSearchMcp)
		record.Metadata.Extra["config"] = threadConfigWithoutUnloadDelay(overrides)
		// Rust side_fork_config (#60319) hands the fork the new thread's Config,
		// so a `daybreak` override is that thread's saved preference too.
		if enabled, ok := threadConfigBoolValue(overrides, "daybreak"); ok {
			record.Metadata.DaybreakEnabled = &enabled
		}
	}
	if params.ServiceTierSet || params.ServiceTier != nil {
		record.Metadata.ServiceTier = threadLifecycleServiceTierForModel(nil, params.ServiceTierSet, params.ServiceTier, record.Metadata.Model)
	}
}

// threadConfigBoolValue reads one boolean fork config override. The config map
// arrives decoded from JSON, so the value is either a bool or its string form.
func threadConfigBoolValue(values map[string]any, key string) (bool, bool) {
	if len(values) == 0 {
		return false, false
	}
	switch value := values[key].(type) {
	case bool:
		return value, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		if err == nil {
			return parsed, true
		}
	}
	return false, false
}

func cloneSessionBaseInstructionsProvenance(value *session.BaseInstructionsProvenance) *session.BaseInstructionsProvenance {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

const explicitThreadNameExtraKey = "thread_name_explicit"

func applyThreadForkName(record *session.Record, source *session.Record) {
	if record == nil {
		return
	}
	if explicitThreadName(source) {
		record.Title = strings.TrimSpace(source.Title)
		record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
		record.Metadata.Extra[explicitThreadNameExtraKey] = true
		return
	}
	record.Title = ""
	if record.Metadata.Extra != nil {
		delete(record.Metadata.Extra, explicitThreadNameExtraKey)
	}
}

func explicitThreadName(record *session.Record) bool {
	if record == nil || strings.TrimSpace(record.Title) == "" {
		return false
	}
	return boolFromMap(record.Metadata.Extra, explicitThreadNameExtraKey)
}

func ensureRecordExtra(values map[string]any) map[string]any {
	if values != nil {
		return values
	}
	return map[string]any{}
}

func threadForkSourceID(params *ThreadForkParams) (session.ThreadID, error) {
	if params == nil {
		return "", fmt.Errorf("%w: threadId or path is required", ErrInvalidRequest)
	}
	if params.Path != nil && strings.TrimSpace(*params.Path) != "" {
		path := strings.TrimSpace(*params.Path)
		// Rust resolves a requested rollout path to whichever representation currently
		// exists before it derives the source thread
		// (thread-store/src/local/read_thread.rs:202-263 `resolve_requested_rollout_path`,
		// #54008), so a fork requested through the logical `.jsonl` path a client got
		// from thread/list keeps working after startup compression replaced that file
		// with its `.zst` sibling.
		resolved, ok := rollout.ExistingRolloutPath(path)
		if !ok {
			// Rust inspects the requested metadata before resolving, so a directory keeps
			// reporting the directory error instead of a resolution miss.
			if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
				return "", fmt.Errorf("%w: path is a directory: %s", ErrInvalidRequest, path)
			}
			return "", fmt.Errorf("%w: failed to resolve rollout path `%s`: file does not exist", ErrInvalidRequest, path)
		}
		threadID, err := rollout.ThreadIDFromPath(resolved)
		if err != nil {
			return "", err
		}
		return session.ThreadID(threadID), nil
	}
	return session.ThreadID(params.ThreadID), nil
}

func (r *Router) archiveSubtreeThreadIDs(root session.ThreadID) ([]session.ThreadID, error) {
	threadIDs, err := r.store.SubtreeThreadIDs(root)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) || !r.threadRolloutExists(root, false) {
			return nil, err
		}
		threadIDs = []session.ThreadID{root}
	}
	return r.appendSpawnGraphDescendants(threadIDs, root)
}

func (r *Router) deleteSubtreeThreadIDs(root session.ThreadID) ([]session.ThreadID, error) {
	threadIDs, err := r.store.SubtreeThreadIDs(root)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		threadIDs = []session.ThreadID{root}
		withGraph, graphErr := r.appendSpawnGraphDescendants(threadIDs, root)
		if graphErr != nil {
			return nil, graphErr
		}
		if len(withGraph) == 1 && !r.threadRolloutExistsAny(root) {
			return nil, err
		}
		return withGraph, nil
	}
	return r.appendSpawnGraphDescendants(threadIDs, root)
}

func (r *Router) appendSpawnGraphDescendants(ids []session.ThreadID, root session.ThreadID) ([]session.ThreadID, error) {
	if r == nil || r.spawnGraph == nil || root == "" {
		return ids, nil
	}
	descendants, err := r.spawnGraph.ListThreadSpawnDescendants(string(root), nil)
	if err != nil {
		return nil, err
	}
	if len(descendants) == 0 {
		return ids, nil
	}
	out := append([]session.ThreadID(nil), ids...)
	seen := make(map[session.ThreadID]struct{}, len(out)+len(descendants))
	for _, id := range out {
		seen[id] = struct{}{}
	}
	for _, descendant := range descendants {
		threadID := session.ThreadID(strings.TrimSpace(descendant))
		if threadID == "" {
			continue
		}
		if _, ok := seen[threadID]; ok {
			continue
		}
		seen[threadID] = struct{}{}
		out = append(out, threadID)
	}
	return out, nil
}

func (r *Router) handleThreadArchive(request *Request) (*ThreadArchiveResponse, error) {
	var params ThreadArchiveParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	threadIDs, err := r.archiveSubtreeThreadIDs(session.ThreadID(params.ThreadID))
	if err != nil {
		return nil, err
	}
	lifecycleLocks, err := r.acquireLifecycleWriters(threadIDs)
	if err != nil {
		return nil, err
	}
	defer closeTemporaryWriters(lifecycleLocks)
	// Rust #48828: a fresh thread has no rollout until its first turn. Persist
	// the loaded persistent thread before looking it up for archival so a
	// thread without turns can be archived.
	if err := r.materializeThreadForArchive(session.ThreadID(params.ThreadID)); err != nil {
		return nil, err
	}
	if rootRecord, readErr := r.readThreadRecord(session.ThreadID(params.ThreadID), true, false); readErr == nil && unmaterializedThread(rootRecord) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("no rollout found for thread id %s", params.ThreadID))
	} else if readErr != nil && !errors.Is(readErr, session.ErrThreadNotFound) {
		return nil, threadStoreMutationError("archive", readErr)
	}
	archivedThreadIDs := make([]session.ThreadID, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		storeArchived := false
		if err := r.store.Archive(threadID); err != nil && !errors.Is(err, session.ErrThreadNotFound) {
			return nil, threadStoreMutationError("archive", err)
		} else if err == nil {
			storeArchived = true
		}
		rolloutFound, rolloutArchived := r.archiveThreadRollout(threadID, true)
		if rolloutFound && !rolloutArchived {
			if storeArchived {
				_, _ = r.store.Unarchive(threadID)
			}
			continue
		}
		if storeArchived || rolloutArchived {
			archivedThreadIDs = append(archivedThreadIDs, threadID)
		}
	}
	r.releaseLiveThreads(archivedThreadIDs)
	return &ThreadArchiveResponse{archivedThreadIDs: archivedThreadIDs}, nil
}

func (r *Router) handleThreadUnarchive(request *Request) (*ThreadUnarchiveResponse, error) {
	var params ThreadUnarchiveParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	root := session.ThreadID(params.ThreadID)
	// Rust #57635: archiving a thread archives its spawned descendants, so
	// unarchiving restores the whole subtree. Discovery is best effort: a
	// failure falls back to restoring only the requested thread.
	threadIDs := r.unarchiveSubtreeThreadIDs(root)
	response, err := r.unarchiveSingleThread(root)
	if err != nil {
		return nil, err
	}
	response.RestoredThreadIDs = []session.ThreadID{root}
	for _, threadID := range threadIDs[1:] {
		// An active descendant was not archived with the parent (or was
		// unarchived independently already); leave it alone.
		if !r.threadIsArchived(threadID) {
			continue
		}
		if _, err := r.unarchiveSingleThread(threadID); err != nil {
			slog.Warn("failed to unarchive spawned descendant thread", "thread_id", threadID, "error", err)
			continue
		}
		response.RestoredThreadIDs = append(response.RestoredThreadIDs, threadID)
	}
	return response, nil
}

// unarchiveSubtreeThreadIDs returns the root followed by its spawned
// descendants. Rust falls back to the root alone when descendant discovery
// fails, and so does Go.
func (r *Router) unarchiveSubtreeThreadIDs(root session.ThreadID) []session.ThreadID {
	threadIDs, err := r.archiveSubtreeThreadIDs(root)
	if err != nil || len(threadIDs) == 0 {
		return []session.ThreadID{root}
	}
	if threadIDs[0] != root {
		out := make([]session.ThreadID, 0, len(threadIDs)+1)
		out = append(out, root)
		for _, threadID := range threadIDs {
			if threadID != root {
				out = append(out, threadID)
			}
		}
		return out
	}
	return threadIDs
}

// threadIsArchived reports whether the thread's persisted record is archived.
// Descendant restoration only needs this flag, not a hydrated thread, so it
// mirrors ThreadStore::read_thread(include_archived) by falling back to the
// archived rollout when the store has no record (Rust #57635).
func (r *Router) threadIsArchived(threadID session.ThreadID) bool {
	if r == nil || r.store == nil || threadID == "" {
		return false
	}
	if record, err := r.store.Read(threadID, true, false); err == nil && record != nil {
		return record.Archived
	}
	record, err := r.readThreadRecordFromRollout(threadID, true, false)
	return err == nil && record != nil && record.Archived
}

// unarchiveSingleThread restores one thread's record and owned rollouts.
func (r *Router) unarchiveSingleThread(threadID session.ThreadID) (*ThreadUnarchiveResponse, error) {
	record, err := r.store.Unarchive(threadID)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, threadStoreMutationError("unarchive", err)
		}
		archivedRecord, readErr := r.readThreadRecordFromRollout(threadID, true, false)
		if readErr != nil || !archivedRecord.Archived {
			return nil, threadStoreMutationError("unarchive", err)
		}
		r.archiveThreadRollout(archivedRecord.ID, false)
		if restoredRecord, restoreErr := r.readThreadRecordFromRollout(archivedRecord.ID, false, false); restoreErr == nil {
			archivedRecord = restoredRecord
		} else {
			archivedRecord.Archived = false
		}
		path := r.threadRolloutPath(archivedRecord)
		return &ThreadUnarchiveResponse{Thread: BuildThread(archivedRecord, path, false)}, nil
	}
	r.archiveThreadRollout(record.ID, false)
	path := r.threadRolloutPath(record)
	return &ThreadUnarchiveResponse{Thread: BuildThread(record, path, false)}, nil
}

func (r *Router) archiveThreadRollout(threadID session.ThreadID, archived bool) (bool, bool) {
	if r == nil || r.store == nil || threadID == "" {
		return false, false
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if codexHome == "" {
		return false, false
	}
	path, err := r.findThreadRolloutPath(threadID, !archived)
	if err != nil {
		return false, false
	}
	if archived {
		// Mirrors Rust `archive_thread_with_paths` (#41908): the active-only
		// rollout index decides which owned rollouts still have to move, so
		// already archived history is never scanned and every owned active
		// rollout (compressed originals and reverted replacements included)
		// is archived together with the selected one.
		var archivedPath string
		archivedPath, err = rollout.ArchiveThreadRollouts(codexHome, []string{string(threadID)}, path)
		if err == nil && r.state != nil {
			_ = r.state.MarkThreadArchived(context.Background(), string(threadID), archivedPath, time.Now().UTC())
		}
		return true, err == nil
	}
	// Mirrors Rust `unarchive_thread` (#54060): the requested rollout and every
	// other archived rollout owned by the thread (compressed originals and
	// reverted replacements included) are restored, and only the requested
	// rollout's restored path is reported.
	var restoredPath string
	restoredPath, err = rollout.RestoreThreadRollouts(codexHome, string(threadID), path)
	if err == nil && r.state != nil {
		_ = r.state.MarkThreadUnarchived(context.Background(), string(threadID), restoredPath)
	}
	return true, err == nil
}

func (r *Router) handleThreadDelete(request *Request) (*ThreadDeleteResponse, error) {
	var params ThreadDeleteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Rust #60466: the delete is rejected before destructive cleanup when the
	// diagnostic logs database never opened, so saved conversations and their
	// rollouts survive a failed delete.
	if r.state != nil {
		if diagErr := r.state.DiagnosticLogsError(); diagErr != nil {
			return nil, fmt.Errorf("failed to delete thread: %w", diagErr)
		}
	}
	threadIDs, err := r.deleteSubtreeThreadIDs(session.ThreadID(params.ThreadID))
	if err != nil {
		return nil, threadDeleteError(params.ThreadID, err)
	}
	if err := r.ensureNoAttachedThreads(threadIDs); err != nil {
		return nil, err
	}
	lifecycleLocks, err := r.acquireLifecycleWriters(threadIDs)
	if err != nil {
		return nil, err
	}
	defer closeTemporaryWriters(lifecycleLocks)
	// Rust #70230: when features.backend_first_thread_delete is enabled on a
	// non-FedRAMP default ChatGPT backend, require one 204 acknowledgment for
	// the eligible threads in the subtree before any local deletion. The whole
	// receipt phase shares a five-second deadline; failure leaves the subtree
	// intact for retry.
	if r.backendDeleteAck != nil {
		if ackErr := r.backendDeleteAck(context.Background(), threadIDs); ackErr != nil {
			return nil, ackErr
		}
	}
	deleteOrder := session.DeleteOrderForSubtree(threadIDs)
	// Rust's local thread store runs its `thread_data_cleanup` callback as soon
	// as the reference and writer checks pass, before rollout removal. Keeping
	// that order makes a cleanup failure retryable (Rust #47029).
	if r.messageBoardCleanup != nil {
		if err := r.messageBoardCleanup(threadIDs); err != nil {
			return nil, err
		}
	}
	for _, threadID := range deleteOrder {
		if err := r.store.Delete(threadID); err != nil && !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		// Rust #63456: an existing history database must be reachable before any
		// rollout is removed, and rollouts are unlinked before their projection
		// checkpoints are cleared so a queued batch cannot recreate deleted rows.
		if r.state != nil {
			if err := r.state.EnsureThreadHistoryDB(context.Background()); err != nil {
				return nil, err
			}
		}
		rolloutIDs, err := r.deleteThreadRolloutsStrict(threadID)
		if err != nil {
			return nil, err
		}
		if r.state != nil {
			for _, rolloutID := range rolloutIDs {
				if err := r.state.DeleteThreadHistory(context.Background(), rolloutID); err != nil {
					return nil, err
				}
			}
		}
		if err := rollout.RemoveThreadNameEntries(codexHomeFromSessionStore(r.store), string(threadID)); err != nil {
			return nil, err
		}
	}
	if r.state != nil {
		ids := make([]string, 0, len(threadIDs))
		for _, threadID := range threadIDs {
			ids = append(ids, string(threadID))
		}
		if _, err := r.state.DeleteThreadsStrict(context.Background(), ids); err != nil {
			return nil, err
		}
	}
	r.releaseLiveThreads(threadIDs)
	return &ThreadDeleteResponse{}, nil
}

// ensureNoAttachedThreads mirrors Rust's LocalThreadStore
// `ensure_no_attached_threads` (#56351): a source remains undeletable while any
// saved fork is attached to it. The check reads the shared state database, so a
// second store instance sees the same attachment edge.
func (r *Router) ensureNoAttachedThreads(threadIDs []session.ThreadID) error {
	if r == nil || r.state == nil || len(threadIDs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(threadIDs))
	for _, threadID := range threadIDs {
		ids = append(ids, string(threadID))
	}
	child, err := r.state.FirstAttachedThreadID(context.Background(), ids)
	if err != nil {
		return err
	}
	if child == "" {
		return nil
	}
	return jsonRPCInvalidRequest(fmt.Sprintf("cannot delete thread while attached thread %s exists; delete the attached thread first", child))
}

func threadDeleteError(threadID string, err error) error {
	if errors.Is(err, session.ErrThreadNotFound) {
		return jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(threadID)))
	}
	return err
}

func (r *Router) deleteThreadRollouts(threadID session.ThreadID) {
	_, _ = r.deleteThreadRolloutsStrict(threadID)
}

// deleteThreadRolloutsStrict mirrors Rust's reference-index deletion: every
// immutable rollout owned by the logical thread is discovered before deletion
// and each physical rollout id is returned so the caller clears every matching
// projection checkpoint.
func (r *Router) deleteThreadRolloutsStrict(threadID session.ThreadID) ([]string, error) {
	if r == nil || r.store == nil || threadID == "" {
		return nil, nil
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if codexHome == "" {
		return nil, nil
	}
	copies, err := rollout.FindThreadRolloutCopies(codexHome, string(threadID))
	if err != nil {
		return nil, err
	}
	rolloutIDs := make([]string, 0, len(copies))
	seenIDs := make(map[string]struct{}, len(copies))
	for _, path := range copies {
		if parsed, ok := rollout.ParseRolloutFileName(filepath.Base(path)); ok && parsed.RolloutID != "" {
			if _, seen := seenIDs[parsed.RolloutID]; !seen {
				seenIDs[parsed.RolloutID] = struct{}{}
				rolloutIDs = append(rolloutIDs, parsed.RolloutID)
			}
		}
		if err := rollout.Delete(path); err != nil && !strings.Contains(err.Error(), "rollout not found:") {
			return nil, err
		}
	}
	if _, seen := seenIDs[string(threadID)]; !seen {
		rolloutIDs = append(rolloutIDs, string(threadID))
	}
	return rolloutIDs, nil
}

func (r *Router) threadRolloutExists(threadID session.ThreadID, archived bool) bool {
	if r == nil || r.store == nil || threadID == "" {
		return false
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if codexHome == "" {
		return false
	}
	_, err := r.findThreadRolloutPath(threadID, archived)
	return err == nil
}

func (r *Router) findThreadRolloutPath(threadID session.ThreadID, archived bool) (string, error) {
	if r == nil || r.store == nil || strings.TrimSpace(string(threadID)) == "" {
		return "", session.ErrThreadNotFound
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if codexHome == "" {
		return "", session.ErrThreadNotFound
	}
	var unverified string
	if r.state != nil {
		if dbPath, found, err := r.state.FindRolloutPathByID(context.Background(), string(threadID), &archived); err == nil && found {
			if existing, ok := rollout.ExistingRolloutPath(dbPath); ok {
				if actualID, verifyErr := rollout.ThreadIDFromPath(existing); verifyErr == nil {
					if actualID == string(threadID) {
						return existing, nil
					}
				} else {
					unverified = existing
				}
			}
		}
	}
	path, err := rollout.FindThreadPath(codexHome, string(threadID), archived)
	if err == nil {
		if r.state != nil {
			_ = r.state.ReadRepairRolloutPath(context.Background(), string(threadID), path, archived)
		}
		return path, nil
	}
	if unverified != "" {
		return unverified, nil
	}
	return "", err
}

func (r *Router) threadRolloutExistsAny(threadID session.ThreadID) bool {
	return r.threadRolloutExists(threadID, false) || r.threadRolloutExists(threadID, true)
}

func (r *Router) handleThreadIncrementElicitation(request *Request) (*ThreadIncrementElicitationResponse, error) {
	var params ThreadIncrementElicitationParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	record, err := r.readThreadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		record, err = r.repairThreadRecordFromRollout(session.ThreadID(params.ThreadID))
		if err != nil {
			return nil, err
		}
	}
	record.Metadata.ElicitationCount++
	record.UpdatedAt = r.now().UTC()
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now().UTC()
	}
	if err := r.saveThreadRecord(record); err != nil {
		return nil, err
	}
	count := record.Metadata.ElicitationCount
	return &ThreadIncrementElicitationResponse{Count: count, Paused: count > 0}, nil
}

func (r *Router) handleThreadDecrementElicitation(request *Request) (*ThreadDecrementElicitationResponse, error) {
	var params ThreadDecrementElicitationParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	record, err := r.readThreadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		record, err = r.repairThreadRecordFromRollout(session.ThreadID(params.ThreadID))
		if err != nil {
			return nil, err
		}
	}
	if record.Metadata.ElicitationCount <= 0 {
		return nil, fmt.Errorf("%w: out-of-band elicitation counter is already zero", ErrInvalidRequest)
	}
	record.Metadata.ElicitationCount--
	record.UpdatedAt = r.now().UTC()
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now().UTC()
	}
	if err := r.saveThreadRecord(record); err != nil {
		return nil, err
	}
	count := record.Metadata.ElicitationCount
	return &ThreadDecrementElicitationResponse{Count: count, Paused: count > 0}, nil
}

// materializeNamedPaginatedThread persists the live rollout of a paginated
// thread that is named before its first turn, so the named thread can be
// resumed immediately or after an app-server restart (Rust #49785
// `update_thread_metadata` persists the live recorder before the SQLite
// write). A legacy thread keeps the pre-existing behavior: naming it does not
// materialize a rollout.
func (r *Router) materializeNamedPaginatedThread(threadID session.ThreadID) error {
	if r == nil {
		return nil
	}
	liveThread := r.threadManager().LiveThread(threadID)
	if liveThread == nil {
		// Rust gates on `live_writer::rollout_path(store, thread_id).is_ok()`:
		// without a live recorder there is nothing to persist.
		return nil
	}
	record, err := liveThread.Read(true, false)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) {
			return nil
		}
		return threadStoreMutationError("archive", err)
	}
	if record == nil || threadRecordEphemeral(record) {
		// Rust persists through the in-memory store for an ephemeral thread,
		// which never writes a rollout file.
		return nil
	}
	if !threadUsesPaginatedHistory(record) {
		return nil
	}
	if path := strings.TrimSpace(r.threadRolloutPath(record)); path != "" {
		if _, statErr := os.Stat(path); statErr == nil {
			return nil
		}
	}
	now := record.CreatedAt
	if now.IsZero() {
		now = r.now().UTC()
	}
	if err := r.createThreadRollout(record, now); err != nil {
		// Rust propagates a failed persist before saving the name.
		return jsonRPCInvalidRequest(fmt.Sprintf("failed to name session: %v", err))
	}
	return nil
}

func (r *Router) handleThreadSetName(request *Request) (*ThreadSetNameResponse, error) {
	var params ThreadSetNameParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	patch := &session.MetadataPatch{Title: &params.Name}
	threadID := session.ThreadID(params.ThreadID)
	if err := r.materializeNamedPaginatedThread(threadID); err != nil {
		return nil, err
	}
	record, err := r.updateThreadMetadata(threadID, patch, false)
	if err != nil {
		if errors.Is(err, session.ErrThreadArchived) {
			return nil, threadResumeArchivedError(threadID)
		}
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		if _, repairErr := r.repairThreadRecordFromActiveRollout(threadID); repairErr != nil {
			return nil, threadMetadataWriteError(params.ThreadID, repairErr)
		}
		record, err = r.updateThreadMetadata(threadID, patch, false)
		if err != nil {
			if errors.Is(err, session.ErrThreadArchived) {
				return nil, threadResumeArchivedError(threadID)
			}
			return nil, threadMetadataWriteError(params.ThreadID, err)
		}
	}
	if err := r.markExplicitThreadName(record); err != nil {
		return nil, err
	}
	return &ThreadSetNameResponse{}, nil
}

func (r *Router) markExplicitThreadName(record *session.Record) error {
	if r == nil || r.store == nil || record == nil {
		return nil
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra[explicitThreadNameExtraKey] = true
	if err := r.saveThreadRecord(record); err != nil {
		return err
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if err := updateRustStateThreadName(codexHome, string(record.ID), record.Title); err != nil {
		return fmt.Errorf("failed to update sqlite thread name: %w", err)
	}
	if err := rollout.AppendThreadName(codexHome, string(record.ID), record.Title); err != nil {
		return fmt.Errorf("failed to index thread name: %w", err)
	}
	return nil
}

func threadMetadataWriteError(threadID string, err error) error {
	if errors.Is(err, session.ErrThreadNotFound) {
		return jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(threadID)))
	}
	return err
}

func (r *Router) handleThreadUnsubscribe(request *Request) (*ThreadUnsubscribeResponse, error) {
	var params ThreadUnsubscribeParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if _, err := r.store.Load(session.ThreadID(params.ThreadID)); err != nil {
		if errors.Is(err, session.ErrThreadNotFound) {
			return &ThreadUnsubscribeResponse{Status: ThreadUnsubscribeStatusNotLoaded}, nil
		}
		return nil, err
	}
	return &ThreadUnsubscribeResponse{Status: ThreadUnsubscribeStatusNotSubscribed}, nil
}

func (r *Router) handleThreadMemoryModeSet(request *Request) (*ThreadMemoryModeSetResponse, error) {
	var params ThreadMemoryModeSetParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	threadID := session.ThreadID(params.ThreadID)
	record, err := r.readThreadRecord(threadID, false, true)
	if err != nil {
		if errors.Is(err, session.ErrThreadArchived) {
			return nil, threadResumeArchivedError(threadID)
		}
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		record, err = r.repairThreadRecordFromActiveRollout(threadID)
		if err != nil {
			return nil, threadMetadataWriteError(params.ThreadID, err)
		}
	}
	record.Metadata.MemoryMode = string(params.Mode)
	// Rust #44138: a legacy memory-mode patch takes cross-process ownership
	// before the store or SQLite write so a competing writer is rejected before
	// any part of the patch is committed. Paginated metadata lives in SQLite and
	// stops before the legacy SessionMeta append.
	var metadataWriter *session.WriterLock
	releaseWriter := func() {}
	if !threadUsesPaginatedHistory(record) {
		var lockErr error
		metadataWriter, releaseWriter, lockErr = r.acquireMetadataRolloutWriter(threadID)
		if lockErr != nil {
			return nil, lockErr
		}
	}
	defer releaseWriter()
	record.UpdatedAt = r.now().UTC()
	record.RecencyAt = record.UpdatedAt
	if err := r.saveThreadRecord(record); err != nil {
		return nil, err
	}
	if !threadUsesPaginatedHistory(record) {
		if err := r.appendThreadMetadataRollout(record, r.now().UTC(), metadataWriter); err != nil {
			return nil, err
		}
	}
	if err := updateRustStateThreadMemoryMode(codexHomeFromSessionStore(r.store), params.ThreadID, params.Mode); err != nil {
		return nil, fmt.Errorf("failed to update sqlite thread memory mode: %w", err)
	}
	return &ThreadMemoryModeSetResponse{}, nil
}

func (r *Router) handleMemoryReset(request *Request) (*MemoryResetResponse, error) {
	if r == nil || r.store == nil {
		return nil, fmt.Errorf("%w: router is not configured", ErrInvalidRequest)
	}
	codexHome := codexHomeFromSessionStore(r.store)
	var err error
	if r.state != nil {
		err = r.state.ClearAllMemoryData(context.Background())
	} else {
		err = clearRustMemoriesSQLiteData(codexHome)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to clear memory rows in memories db: %w", err)
	}
	if err := memories.ClearRootsContents(codexHome); err != nil {
		return nil, fmt.Errorf("failed to clear memory directories under %s: %w", codexHome, err)
	}
	return &MemoryResetResponse{}, nil
}

// handleRolloutCompress mirrors Rust's `rollout/compress` request processor
// (#46020): it schedules a best-effort background compression pass for cold
// local rollouts and immediately acknowledges the trigger.
func (r *Router) handleRolloutCompress(request *Request) (*RolloutCompressResponse, error) {
	if r == nil || r.store == nil {
		return nil, fmt.Errorf("%w: router is not configured", ErrInvalidRequest)
	}
	codexHome := codexHomeFromSessionStore(r.store)
	if strings.TrimSpace(codexHome) == "" {
		return nil, fmt.Errorf("%w: rollout/compress requires a local codex home", ErrInvalidRequest)
	}
	rollout.SpawnRolloutCompressionWorker(codexHome, rollout.RolloutCompressionTriggerRPC)
	return &RolloutCompressResponse{}, nil
}

func (r *Router) handleThreadCompactStart(request *Request) (*ThreadCompactStartResponse, error) {
	var params ThreadCompactStartParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	record, err := r.readThreadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		record, err = r.repairThreadRecordFromRollout(session.ThreadID(params.ThreadID))
		if err != nil {
			return nil, err
		}
	}
	compacted, err := compact.CompactLocally(&compact.Request{
		ThreadID: params.ThreadID,
		Trigger:  compact.TriggerManual,
		Reason:   compact.ReasonUserRequested,
		Phase:    compact.PhaseStandaloneTurn,
		History:  compactItemsFromSessionItems(record.Items),
	}, 4000, nil, false)
	if err != nil {
		return nil, err
	}
	now := r.now().UTC()
	// Rust #51188 (`compact::assemble_compaction_history`): the replaced
	// window's recorded declaration prefix opens the rebuilt history, ahead of
	// the compaction summary. Capture it before the replacement overwrites the
	// history (the runtime compaction path does the same).
	declarationPrefix := incrementalDeclarationPrefixItems(record.Items)
	compactedItems := sessionItemsFromCompactItems(compacted.NewHistory, now)
	// A standalone manual compaction writes its own durable replacement; give
	// items that predate turn_id pass-through a synthetic compaction identity so a
	// paginated rollout append can encode them (Rust set_turn_id_if_missing).
	stampCompactionItemsTurnIDIfMissing(compactedItems, "compact-"+safeIdentifier(params.ThreadID))
	// Rust `Session::checkpoint_sampling`: the replacement acknowledges the
	// sampling prefix of the history it replaces before it is installed.
	session.CheckpointSampling(compactedItems, record.Items)
	record.Items = compactedItems
	record.UpdatedAt = now
	record.RecencyAt = now
	if record.Metadata.Extra == nil {
		record.Metadata.Extra = map[string]any{}
	}
	record.Metadata.Extra["compacted_at"] = now.Format(time.RFC3339Nano)
	record.Metadata.Extra["compaction_summary"] = compacted.Summary
	// The compaction starts a new conversation window; persist the advanced
	// number with the record and stamp it on the checkpoint below.
	windowNumber := advanceRecordWindowNumber(record)
	// Rust #51188: place the prefix ahead of the rebuilt history and record the
	// new window's catalog baseline before the checkpoint is written. Rust has a
	// single compaction entry, so this legacy `ThreadRouter` path mirrors the
	// runtime path (`compactThreadWithHistory`) even though RuntimeRouter
	// intercepts `thread/compact/start` in production; the two must not drift.
	// `TestRouterThreadCompactStartPlacesToolCatalogBeforeSummaryLikeRust` keeps
	// this call honest (it is otherwise production-unreachable).
	if err := placeIncrementalCatalogBeforeCompactedHistory(record, declarationPrefix, windowNumber, "", nil); err != nil {
		return nil, err
	}
	if err := r.saveThreadRecord(record); err != nil {
		return nil, err
	}
	_ = r.appendThreadCompacted(record.ID, compacted.Summary, record.Items, &windowNumber, now)
	return &ThreadCompactStartResponse{}, nil
}

func (r *Router) handleThreadApproveGuardianDeniedAction(request *Request) (*ThreadApproveGuardianDeniedActionResponse, error) {
	var params ThreadApproveGuardianDeniedActionParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if _, err := r.store.Load(session.ThreadID(params.ThreadID)); err != nil {
		return nil, err
	}
	return &ThreadApproveGuardianDeniedActionResponse{}, nil
}

func (r *Router) handleThreadMetadataUpdate(request *Request) (*ThreadMetadataUpdateResponse, error) {
	var params ThreadMetadataUpdateParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	current, err := r.readThreadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		current, err = r.repairThreadRecordFromRollout(session.ThreadID(params.ThreadID))
		if err != nil {
			return nil, threadMetadataWriteError(params.ThreadID, err)
		}
	}
	patch, err := MetadataPatchToSessionWithExisting(&params, current.Metadata.Git)
	if err != nil {
		return nil, err
	}
	// Rust #44138: a legacy git-info patch takes cross-process ownership before
	// the store or SQLite write so a competing writer is rejected before any
	// part of the patch is committed. Paginated metadata lives in SQLite only.
	var metadataWriter *session.WriterLock
	releaseWriter := func() {}
	if params.GitInfo != nil && !threadUsesPaginatedHistory(current) {
		var lockErr error
		metadataWriter, releaseWriter, lockErr = r.acquireMetadataRolloutWriter(session.ThreadID(params.ThreadID))
		if lockErr != nil {
			return nil, lockErr
		}
	}
	defer releaseWriter()
	record, err := r.updateThreadMetadata(session.ThreadID(params.ThreadID), &patch, true)
	if err != nil {
		return nil, threadMetadataWriteError(params.ThreadID, err)
	}
	if params.GitInfo != nil {
		if !threadUsesPaginatedHistory(record) {
			if err := r.appendThreadMetadataRollout(record, r.now().UTC(), metadataWriter); err != nil {
				return nil, err
			}
		}
		if err := updateRustStateThreadGitInfo(codexHomeFromSessionStore(r.store), params.ThreadID, record.Metadata.Git); err != nil {
			return nil, fmt.Errorf("failed to update sqlite thread git metadata: %w", err)
		}
	}
	path := r.threadRolloutPath(record)
	return &ThreadMetadataUpdateResponse{Thread: BuildThread(record, path, false)}, nil
}

func (r *Router) handleThreadSectionMove(request *Request) (*ThreadSectionMoveResponse, error) {
	var params ThreadSectionMoveParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// Rust #39523: a fresh non-ephemeral thread has no persisted rollout or
	// preview until its first turn. Materialize it before applying an explicit
	// section move so the thread stays visible in section-filtered lists.
	if err := r.materializeThreadForSectionMove(session.ThreadID(params.ThreadID)); err != nil {
		return nil, err
	}
	var beforeThreadID *session.ThreadID
	if params.BeforeThreadID != nil {
		value := session.ThreadID(*params.BeforeThreadID)
		beforeThreadID = &value
	}
	_, err := r.store.MoveThreadToSection(session.ThreadID(params.ThreadID), params.SectionID.Value, beforeThreadID)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrThreadNotFound):
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(params.ThreadID)))
		case errors.Is(err, session.ErrThreadSectionMissing):
			sectionID := ""
			if params.SectionID.Value != nil {
				sectionID = strings.TrimSpace(*params.SectionID.Value)
			}
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread section not found: %s", sectionID))
		default:
			return nil, jsonRPCInvalidRequest(err.Error())
		}
	}
	return &ThreadSectionMoveResponse{}, nil
}

// materializeThreadForArchive flushes the rollout of a loaded, non-ephemeral
// thread before archival, so a thread that has no turns yet can be archived
// (Rust #48828 `thread_archive_response`). Rust persists only a thread that the
// thread manager still holds (`get_thread`) and skips ephemeral threads;
// everything else keeps the pre-existing rollout lookup, which reports
// "no rollout found for thread id" for an unmaterialized record.
func (r *Router) materializeThreadForArchive(threadID session.ThreadID) error {
	if r == nil {
		return nil
	}
	liveThread := r.threadManager().LiveThread(threadID)
	if liveThread == nil {
		// A cold thread is not the loaded thread Rust persists; leaving it alone
		// keeps archive's missing-rollout behavior for cold threads.
		return nil
	}
	record, err := liveThread.Read(true, false)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) {
			return nil
		}
		return err
	}
	if record == nil || threadRecordEphemeral(record) {
		// Rust: an ephemeral thread must not be persisted.
		return nil
	}
	if path := strings.TrimSpace(r.threadRolloutPath(record)); path != "" {
		if _, statErr := os.Stat(path); statErr == nil {
			return nil
		}
	}
	now := record.CreatedAt
	if now.IsZero() {
		now = r.now().UTC()
	}
	if err := r.createThreadRollout(record, now); err != nil {
		// Rust maps a failed `persist_thread` to the archive mutation error.
		return threadStoreMutationError("archive", err)
	}
	return nil
}

// threadRecordEphemeral reports whether a record belongs to an ephemeral
// thread (Rust's `config_snapshot().ephemeral`).
func threadRecordEphemeral(record *session.Record) bool {
	if record == nil {
		return false
	}
	return boolFromMap(record.Metadata.Extra, "ephemeral")
}

// materializeThreadForSectionMove flushes a non-ephemeral thread's rollout
// when it exists in the store but has no persisted file yet (Rust #39523).
func (r *Router) materializeThreadForSectionMove(threadID session.ThreadID) error {
	if r == nil {
		return nil
	}
	record, err := r.readThreadRecord(threadID, true, false)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) {
			return jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(string(threadID))))
		}
		return jsonRPCInvalidRequest(err.Error())
	}
	if record == nil {
		return jsonRPCInvalidRequest(fmt.Sprintf("thread not found: %s", strings.TrimSpace(string(threadID))))
	}
	path := r.threadRolloutPath(record)
	if strings.TrimSpace(path) != "" {
		if _, statErr := os.Stat(path); statErr == nil {
			return nil
		}
	}
	now := record.CreatedAt
	if now.IsZero() {
		now = r.now().UTC()
	}
	if err := r.createThreadRollout(record, now); err != nil {
		return jsonRPCInvalidRequest(fmt.Sprintf("failed to materialize thread rollout: %v", err))
	}
	return nil
}

func (r *Router) handleThreadSectionCreate(request *Request) (*ThreadSectionCreateResponse, error) {
	var params ThreadSectionCreateParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	section, err := r.store.CreateSection(params.Name, sessionAppearanceFromProtocol(params.Appearance))
	if err != nil {
		return nil, jsonRPCInvalidRequest(err.Error())
	}
	return &ThreadSectionCreateResponse{Section: protocolSectionFromStore(section)}, nil
}

func (r *Router) handleThreadSectionUpdate(request *Request) (*ThreadSectionUpdateResponse, error) {
	var params ThreadSectionUpdateParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	section, err := r.store.UpdateSection(params.SectionID, params.Name, sessionAppearanceFromProtocol(params.Appearance), params.AppearanceSet)
	if err != nil {
		if errors.Is(err, session.ErrThreadSectionMissing) {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread section not found: %s", strings.TrimSpace(params.SectionID)))
		}
		return nil, jsonRPCInvalidRequest(err.Error())
	}
	return &ThreadSectionUpdateResponse{Section: protocolSectionFromStore(section)}, nil
}

func (r *Router) handleThreadSectionDelete(request *Request) (*ThreadSectionDeleteResponse, error) {
	var params ThreadSectionDeleteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if err := r.store.DeleteSection(params.SectionID); err != nil {
		if errors.Is(err, session.ErrThreadSectionMissing) {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread section not found: %s", strings.TrimSpace(params.SectionID)))
		}
		return nil, jsonRPCInvalidRequest(err.Error())
	}
	return &ThreadSectionDeleteResponse{Deleted: true}, nil
}

func sessionAppearanceFromProtocol(appearance *ThreadSectionAppearance) *session.ThreadSectionAppearance {
	if appearance == nil {
		return nil
	}
	return &session.ThreadSectionAppearance{
		Icon:  cloneStringPtrAppserver(appearance.Icon),
		Color: cloneStringPtrAppserver(appearance.Color),
	}
}

func protocolSectionFromStore(section *session.ThreadSection) ThreadSection {
	if section == nil {
		return ThreadSection{}
	}
	out := ThreadSection{ID: section.ID, Name: section.Name}
	if section.Appearance != nil {
		out.Appearance = &ThreadSectionAppearance{
			Icon:  cloneStringPtrAppserver(section.Appearance.Icon),
			Color: cloneStringPtrAppserver(section.Appearance.Color),
		}
	}
	return out
}

func (r *Router) handleThreadList(request *Request) (*ThreadListResponse, error) {
	var params ThreadListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	options, err := BuildListOptions(&params)
	if err != nil {
		return nil, err
	}
	if params.AttachedToThreadID != nil && r.state == nil {
		return nil, methodNotFound("attached threads is not supported yet")
	}
	var page *session.Page
	if r.state != nil {
		// Rust #61446: requests with includedThreadIds always use indexed
		// metadata and never scan rollouts for repairs.
		if !params.UseStateDBOnly && params.IncludedThreadIDs == nil {
			r.repairStateThreadListing(options.Search != "")
		}
		page, err = r.listRecordsFromState(options)
		if err != nil && (params.UseStateDBOnly || params.IncludedThreadIDs != nil) {
			// Rust #51602 (`RolloutRecorder::list_threads_with_db_fallback`): a
			// database-only listing that cannot query the state database fails
			// with -32603 and Rust's "failed to list threads from state
			// database" message rather than looking like exhausted history.
			return nil, fmt.Errorf("failed to list threads from state database: %w", err)
		}
	} else {
		records, readErr := r.store.AllRecords()
		if readErr != nil {
			return nil, readErr
		}
		records = materializedThreadRecords(records)
		if params.UseStateDBOnly {
			page, err = session.ListRecords(records, options)
		} else {
			page, err = r.listRecordsIncludingRollouts(records, options)
		}
	}
	if err != nil {
		return nil, err
	}
	response, err := BuildListResponse(page, r.store, false)
	if err != nil {
		return nil, err
	}
	attachThreadListReadStates(r.state, response)
	return response, nil
}

func (r *Router) repairStateThreadListing(fullReconcile bool) {
	if r == nil || r.state == nil || r.store == nil {
		return
	}
	codexHome := codexHomeFromSessionStore(r.store)
	for _, archived := range []bool{false, true} {
		paths, err := rollout.CollectRolloutPaths(filepath.Join(codexHome, map[bool]string{false: rollout.SessionsSubdir, true: rollout.ArchivedSessionsSubdir}[archived]))
		if err != nil {
			continue
		}
		for _, path := range paths {
			threadID, err := rollout.ThreadIDFromPath(path)
			if err != nil {
				continue
			}
			if fullReconcile {
				_ = r.state.ReconcileRollout(context.Background(), path, archived)
			} else {
				_ = r.state.ReadRepairRolloutPath(context.Background(), threadID, path, archived)
				if archived {
					r.repairInterruptedThreadArchive(codexHome, path)
				}
			}
		}
	}
}

// repairInterruptedThreadArchive finishes an archive whose selected active rollout
// is gone and whose archived copy is this thread's file (Rust #68009
// repair_moved_archive). Archive and unarchive can restore the same row, so the
// selected file stays pinned under the thread's writer lock; a scan retries later
// and therefore skips a live writer.
func (r *Router) repairInterruptedThreadArchive(codexHome, archivedPath string) {
	if r == nil || r.state == nil || r.store == nil {
		return
	}
	home := filepath.Clean(codexHome)
	archivedPath = filepath.Clean(archivedPath)
	threadID, err := rollout.ThreadIDFromPath(archivedPath)
	if err != nil || strings.TrimSpace(threadID) == "" {
		return
	}
	selected, found, err := r.state.SelectedRolloutPath(context.Background(), threadID)
	if err != nil || !found || selected == archivedPath {
		return
	}
	active := filepath.Clean(rollout.PlainRolloutPath(selected))
	if !strings.HasPrefix(active, filepath.Join(home, rollout.SessionsSubdir)+string(filepath.Separator)) ||
		filepath.Clean(rollout.PlainRolloutPath(archivedPath)) != filepath.Join(home, rollout.ArchivedSessionsSubdir, filepath.Base(active)) {
		return
	}
	lock, err := r.store.TryAcquireForPublication(session.ThreadID(threadID))
	if err != nil {
		return
	}
	defer func() { _ = lock.Release() }()
	if _, exists := rollout.ExistingRolloutPath(active); exists {
		return
	}
	_, _ = r.state.RepairArchivedRollout(context.Background(), threadID, selected, archivedPath)
}

// stateThreadListRequiresPreview mirrors Rust's `push_thread_filters_with_preview`
// (#48199): the plain active collection only lists threads with a discoverable
// preview, while the archived collection, a relation listing
// (`include_empty_preview = relation_filter.is_some()`) and a specific-section
// listing keep threads whose preview is empty. An unsectioned listing is not
// exempt.
func stateThreadListRequiresPreview(options session.ListOptions) bool {
	if options.Archived || options.Relation != nil {
		return false
	}
	return !(options.SectionSet && options.SectionID != nil)
}

func (r *Router) listRecordsFromState(options session.ListOptions) (*session.Page, error) {
	rows, err := r.state.ListThreadRows(context.Background())
	if err != nil {
		return nil, err
	}
	// Rust #61866: a direct SQLite listing keeps each row's own title and
	// section metadata. Legacy rows still fall back to the session index with
	// the existing title precedence, resolved in one batch.
	indexedNames := r.legacyIndexedThreadNames(rows)
	return session.ListRecords(RecordsFromStateRows(rows, indexedNames, options), options)
}

// RecordsFromStateRows projects indexed SQLite thread metadata into the
// session records consumed by listings. It keeps the resume picker on the same
// state-database-only path Rust uses (thread-store/src/local/list_threads.rs);
// callers that need filtering or pagination pass the records to ListRecords.
func RecordsFromStateRows(rows []state.ThreadListRow, indexedNames map[string]string, options session.ListOptions) []session.Record {
	records := make([]session.Record, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		path, exists := rollout.ExistingRolloutPath(row.RolloutPath)
		if !exists {
			continue
		}
		// Rust's SQLite listing hides threads without a discoverable preview from
		// the plain active collection; the archived collection, a relation
		// listing and a specific-section listing all keep them (#48199).
		if stateThreadListRequiresPreview(options) && nullString(row.Preview) == "" &&
			!(options.IncludeAttachedThreads && nullString(row.AttachedThreadParentID) != "") {
			continue
		}
		record := session.Record{
			ID:                     session.ThreadID(row.ID),
			SessionID:              row.ID,
			ParentThreadID:         session.ThreadID(nullString(row.ParentThreadID)),
			AttachedThreadParentID: session.ThreadID(nullString(row.AttachedThreadParentID)),
			Title:                  listedThreadNameFromRow(row, indexedNames[row.ID]),
			// Rust falls back to the indexed first user message when the
			// stored preview is empty (stored_thread_from_state_metadata).
			Preview:   firstNonEmpty(nullString(row.Preview), nullString(row.FirstUserMessage)),
			Archived:  row.Archived,
			CreatedAt: time.UnixMilli(row.CreatedAtMS).UTC(),
			UpdatedAt: time.UnixMilli(row.UpdatedAtMS).UTC(),
			RecencyAt: time.UnixMilli(row.RecencyAtMS).UTC(),
			Metadata: session.Metadata{
				CreatorUserID:    nullString(row.CreatorUserID),
				CreatorAccountID: nullString(row.CreatorAccountID),
				CWD:              nullString(row.CWD),
				Model:            nullString(row.Model),
				ModelProvider:    nullString(row.ModelProvider),
				Source:           row.Source,
				ThreadSource:     nullString(row.ThreadSource),
				HistoryMode:      row.HistoryMode,
				MemoryMode:       nullString(row.MemoryMode),
				AgentNickname:    nullString(row.AgentNickname),
				AgentRole:        nullString(row.AgentRole),
				AgentPath:        nullString(row.AgentPath),
				CLIVersion:       nullString(row.CLIVersion),
				SandboxPolicy:    nullString(row.SandboxPolicy),
				ApprovalPolicy:   nullString(row.ApprovalMode),
				Extra: map[string]any{
					"rollout_path":       path,
					"rollout_title":      nullString(row.Title),
					"first_user_message": nullString(row.FirstUserMessage),
					"reasoning_effort":   nullString(row.ReasoningEffort),
					"tokens_used":        row.TokensUsed,
				},
			},
		}
		if row.Name.Valid && strings.TrimSpace(row.Name.String) != "" {
			record.Metadata.Extra[explicitThreadNameExtraKey] = true
		}
		if row.GitSHA.Valid || row.GitBranch.Valid || row.GitOriginURL.Valid {
			record.Metadata.Git = map[string]string{
				"sha":        nullString(row.GitSHA),
				"branch":     nullString(row.GitBranch),
				"origin_url": nullString(row.GitOriginURL),
			}
		}
		if row.SectionID.Valid {
			record.Section = &session.ThreadSection{ID: row.SectionID.String, Name: nullString(row.SectionName)}
		}
		if row.SectionPosition.Valid {
			position := row.SectionPosition.Int64
			record.SectionPosition = &position
		}
		if row.SectionEnteredAtMS.Valid {
			entered := time.UnixMilli(row.SectionEnteredAtMS.Int64).UTC()
			record.SectionEnteredAt = &entered
		}
		records = append(records, record)
	}
	return records
}

func nullString(value sql.NullString) string {
	if value.Valid {
		return value.String
	}
	return ""
}

// listedThreadNameFromRow mirrors Rust's listed_thread_name
// (thread-store/src/local/helpers.rs, #61866). A paginated row only uses its
// stored SQLite name. A legacy row prefers its distinct rollout title, unless
// that title is the derived Guardian label, in which case the session-index name
// wins; otherwise the index name is the fallback.
func listedThreadNameFromRow(row *state.ThreadListRow, indexedName string) string {
	if row == nil {
		return ""
	}
	sqliteName := strings.TrimSpace(nullString(row.Name))
	if strings.EqualFold(strings.TrimSpace(row.HistoryMode), string(ThreadHistoryPaginated)) {
		return sqliteName
	}
	title := strings.TrimSpace(nullString(row.Title))
	// has_guardian_default_title: only a Guardian review source may treat the
	// label as derived rather than a user title.
	guardianDefault := title == session.GuardianThreadTitle &&
		session.IsGuardianReviewSource(row.Source)
	indexedName = strings.TrimSpace(indexedName)
	distinct := distinctThreadMetadataTitle(title, nullString(row.FirstUserMessage))
	if guardianDefault {
		if indexedName != "" {
			return indexedName
		}
		return distinct
	}
	if distinct != "" {
		return distinct
	}
	return indexedName
}

// distinctThreadMetadataTitle mirrors Rust's distinct_thread_metadata_title: a
// derived title is only distinct when it is nonempty and does not just repeat
// the first user message.
func distinctThreadMetadataTitle(title string, firstUserMessage string) string {
	title = strings.TrimSpace(title)
	if title == "" || title == strings.TrimSpace(firstUserMessage) {
		return ""
	}
	return title
}

// legacyIndexedThreadNames reads the session index once for the legacy rows of
// a SQLite listing (Rust #61866 resolve_thread_names). Failures stay best
// effort so a broken index cannot fail the listing.
func (r *Router) legacyIndexedThreadNames(rows []state.ThreadListRow) map[string]string {
	if r == nil {
		return nil
	}
	return IndexedThreadNamesForRows(codexHomeFromSessionStore(r.store), rows)
}

// IndexedThreadNamesForRows resolves the legacy session-index names the
// state-database listing uses as its title fallback. Rust resolves these in one
// batch (thread-store/src/local/helpers.rs resolve_thread_names).
func IndexedThreadNamesForRows(codexHome string, rows []state.ThreadListRow) map[string]string {
	if len(rows) == 0 {
		return nil
	}
	ids := map[string]struct{}{}
	for i := range rows {
		if strings.EqualFold(strings.TrimSpace(rows[i].HistoryMode), string(ThreadHistoryPaginated)) {
			continue
		}
		if id := strings.TrimSpace(rows[i].ID); id != "" {
			ids[id] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	names, err := rollout.FindThreadNamesByIDs(codexHome, ids)
	if err != nil {
		return nil
	}
	return names
}

func (r *Router) handleThreadSectionList(request *Request) (*ThreadSectionListResponse, error) {
	var params ThreadSectionListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	limit := defaultPageSize
	if params.Limit != nil {
		limit = *params.Limit
		if limit < 1 {
			limit = 1
		}
		if limit > maxThreadListPageSize {
			limit = maxThreadListPageSize
		}
	}
	cursor := ""
	if params.Cursor != nil {
		cursor = strings.TrimSpace(*params.Cursor)
	}
	sections, next, err := r.store.ListSections(cursor, limit)
	if err != nil {
		return nil, err
	}
	data := make([]ThreadSection, 0, len(sections))
	for _, section := range sections {
		data = append(data, ThreadSection{ID: section.ID, Name: section.Name})
	}
	return &ThreadSectionListResponse{Data: data, NextCursor: stringPtrIfNotEmpty(next)}, nil
}

func materializedThreadRecords(records []session.Record) []session.Record {
	out := make([]session.Record, 0, len(records))
	for i := range records {
		if !unmaterializedThread(&records[i]) {
			out = append(out, records[i])
		}
	}
	return out
}

func (r *Router) listRecordsIncludingRollouts(records []session.Record, options session.ListOptions) (*session.Page, error) {
	return r.listRecordsIncludingRolloutsObserved(records, options, nil)
}

// listRecordsIncludingRolloutsObserved mirrors listRecordsIncludingRollouts and
// forwards matched records to observer while the final page is still being
// assembled (Rust #62132 thread/search/stream).
func (r *Router) listRecordsIncludingRolloutsObserved(records []session.Record, options session.ListOptions, observer *session.ListObserver) (*session.Page, error) {
	records = append([]session.Record(nil), records...)
	seen := make(map[session.ThreadID]bool, len(records))
	for i := range records {
		seen[records[i].ID] = true
	}
	stateCount := len(records)
	codexHome := codexHomeFromSessionStore(r.store)
	for _, archived := range []bool{false, true} {
		rolloutPage, err := rollout.ListThreads(codexHome, rollout.ListOptions{
			Archived: archived, PageSize: 0, IncludeAttachedThreads: options.IncludeAttachedThreads,
			IncludedThreadIDs: rolloutIncludedThreadIDs(options.IncludedThreadIDs),
			// Rust's rollout recorder requires a discoverable preview for
			// ordinary listings (PreviewFilter::RequirePreview).
			RequirePreview: true,
		})
		if err != nil {
			continue
		}
		for i := range rolloutPage.Items {
			threadID := session.ThreadID(rolloutPage.Items[i].ThreadID)
			if threadID == "" || seen[threadID] {
				continue
			}
			record := rollout.RecordFromThreadItem(rolloutPage.Items[i])
			if record == nil {
				continue
			}
			records = append(records, *record)
			seen[record.ID] = true
		}
	}
	r.enrichRolloutListingNames(records[stateCount:])
	return session.ListRecordsObserved(records, options, observer)
}

// enrichRolloutListingNames mirrors Rust's best-effort rollout-listing name
// enrichment (thread-store/src/local/helpers.rs resolve_thread_names, #61866):
// legacy threads without a derived title take their latest session-index name.
// A broken index leaves the listing unchanged.
func (r *Router) enrichRolloutListingNames(records []session.Record) {
	if r == nil || len(records) == 0 {
		return
	}
	ids := map[string]struct{}{}
	for i := range records {
		if !records[i].FromRollout || strings.TrimSpace(records[i].Title) != "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(records[i].Metadata.HistoryMode), string(ThreadHistoryPaginated)) {
			continue
		}
		if id := strings.TrimSpace(string(records[i].ID)); id != "" {
			ids[id] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return
	}
	names, err := rollout.FindThreadNamesByIDs(codexHomeFromSessionStore(r.store), ids)
	if err != nil {
		return
	}
	for i := range records {
		if strings.TrimSpace(records[i].Title) != "" {
			continue
		}
		name := strings.TrimSpace(names[string(records[i].ID)])
		if name == "" {
			continue
		}
		records[i].Title = name
		records[i].Metadata.Extra = ensureRecordExtra(records[i].Metadata.Extra)
		records[i].Metadata.Extra[explicitThreadNameExtraKey] = true
	}
}

func rolloutIncludedThreadIDs(ids *[]session.ThreadID) []string {
	if ids == nil {
		return nil
	}
	out := make([]string, 0, len(*ids))
	for _, id := range *ids {
		out = append(out, string(id))
	}
	return out
}

func (r *Router) handleThreadItemsList(request *Request) (*ThreadItemsListResponse, error) {
	var params ThreadItemsListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r.state != nil {
		mode, _, err := r.threadHistoryModeWithRepair(session.ThreadID(params.ThreadID))
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated)) {
			page, err := r.buildPaginatedThreadItemsResponse(&params)
			if err != nil {
				return nil, err
			}
			return r.deferThreadItemsImages(&params, page), nil
		}
		return nil, methodNotFound("thread/items/list is not supported yet")
	}
	record, err := r.readThreadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		record, err = r.readThreadRecordFromRollout(session.ThreadID(params.ThreadID), true, true)
		if err != nil {
			return nil, threadItemsListReadError(params.ThreadID, err)
		}
	}
	if unmaterializedThread(record) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s is not materialized yet; thread/items/list is unavailable before first user message", record.ID))
	}
	page, err := BuildItemsResponse(record, &params)
	if err != nil {
		return nil, err
	}
	return r.deferThreadItemsImages(&params, page), nil
}

// handleThreadItemsRead ports Rust's experimental thread/items/read (#52637):
// persisted items from one turn, filtered by id, in canonical stored order.
// Clients may defer inline images and saved output the same way a
// turn-scoped item list does (Rust #67260).
func (r *Router) handleThreadItemsRead(request *Request) (*ThreadItemsReadResponse, error) {
	var params ThreadItemsReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	page, err := r.threadItemsRead(&params)
	if err != nil {
		return nil, err
	}
	return r.deferThreadItemsReadImages(&params, page), nil
}

// handleThreadImagesRead ports Rust's thread/images/read (#66785): one inline
// image from a saved item, identified by thread, turn, item and content index.
func (r *Router) handleThreadImagesRead(request *Request) (*ThreadImageReadResponse, error) {
	var params ThreadImageReadParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return r.threadImageRead(&params)
}

func (r *Router) threadImageRead(params *ThreadImageReadParams) (*ThreadImageReadResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	page, err := r.threadItemsRead(&ThreadItemsReadParams{
		ThreadID: params.ThreadID,
		TurnID:   params.TurnID,
		ItemIDs:  []string{params.ItemID},
	})
	if err != nil {
		return nil, err
	}
	return threadImageReadFromEntries(params, page.Data)
}

// threadItemsRead loads one by-id item page and applies the read's output
// deferral (Rust #67260 applies it where the entries are built).
func (r *Router) threadItemsRead(params *ThreadItemsReadParams) (*ThreadItemsReadResponse, error) {
	page, err := r.readThreadItemsPage(params)
	if err != nil {
		return nil, err
	}
	page = applyThreadItemsReadOutputDeferral(page, params)
	return page, nil
}

// readThreadItemsPage serves one thread/items/read page with the full saved
// payloads; deferral is applied by the caller.
func (r *Router) readThreadItemsPage(params *ThreadItemsReadParams) (*ThreadItemsReadResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r.state != nil {
		mode, _, err := r.threadHistoryModeWithRepair(session.ThreadID(params.ThreadID))
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated)) {
			return r.readPaginatedThreadItems(params)
		}
	}
	record, err := r.readThreadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		record, err = r.readThreadRecordFromRollout(session.ThreadID(params.ThreadID), true, true)
		if err != nil {
			return nil, threadItemsListReadError(params.ThreadID, err)
		}
	}
	if unmaterializedThread(record) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s is not materialized yet; thread/items/read is unavailable before first user message", record.ID))
	}
	return BuildItemsReadResponse(record, params)
}

// readPaginatedThreadItems queries the state store with an item-id filter so a
// request never scans unrelated history (Rust #52637 adds the same filter to
// the thread store).
func (r *Router) readPaginatedThreadItems(params *ThreadItemsReadParams) (*ThreadItemsReadResponse, error) {
	turnID := strings.TrimSpace(params.TurnID)
	seen := make(map[string]bool, len(params.ItemIDs))
	response := &ThreadItemsReadResponse{}
	var position *state.ThreadHistoryListItemsPosition
	for page := 0; page < 1000; page++ {
		result, err := r.state.ListThreadHistoryItems(context.Background(), state.ThreadHistoryListItemsParams{
			ThreadID:      params.ThreadID,
			TurnID:        &turnID,
			ItemIDs:       params.ItemIDs,
			Position:      position,
			PageSize:      MaxThreadItemsReadIDs,
			SortDirection: state.ThreadHistorySortAsc,
		})
		if err != nil {
			return nil, paginatedThreadHistoryError(err, true, false)
		}
		for _, stored := range result.Items {
			if seen[stored.ItemID] {
				continue
			}
			seen[stored.ItemID] = true
			item, err := deserializeStateThreadItem(stored)
			if err != nil {
				return nil, err
			}
			response.Data = append(response.Data, ThreadItemEntry{
				TurnID:        stored.TurnID,
				Item:          item,
				StartedAtMS:   stored.StartedAtMS,
				CompletedAtMS: stored.CompletedAtMS,
			})
		}
		if result.NextCursor == nil || len(seen) >= len(params.ItemIDs) {
			break
		}
		position = &state.ThreadHistoryListItemsPosition{Cursor: result.NextCursor}
	}
	return response, nil
}

func (r *Router) handleThreadTurnsList(request *Request) (*TurnsPage, error) {
	var params ThreadTurnsListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r.state != nil {
		mode, found, err := r.threadHistoryModeWithRepair(session.ThreadID(params.ThreadID))
		if err != nil {
			return nil, err
		}
		if found && strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated)) {
			page, err := r.buildPaginatedThreadTurnsResponse(&params, nil)
			if err != nil {
				return nil, err
			}
			return r.deferThreadTurnsImages(&params, page), nil
		}
	}
	record, err := r.readThreadRecord(session.ThreadID(params.ThreadID), true, true)
	if err != nil {
		record, err = r.readThreadRecordFromRollout(session.ThreadID(params.ThreadID), true, true)
		if err != nil {
			return nil, threadTurnsListReadError(params.ThreadID, err)
		}
	}
	if r.threadRolloutMissing(record) {
		return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s is not materialized yet; thread/turns/list is unavailable before first user message", record.ID))
	}
	r.attachRolloutTurnSnapshots(record)
	page, err := BuildTurnsResponse(record, &params)
	if err != nil {
		return nil, err
	}
	return r.deferThreadTurnsImages(&params, page), nil
}

// handleThreadMetadataList ports Rust's experimental thread/metadata/list
// (#66420): saved facts across a thread, newest turns first, or one turn when
// turnId scopes the listing.
func (r *Router) handleThreadMetadataList(request *Request) (*ThreadMetadataListResponse, error) {
	var params ThreadMetadataListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r.state == nil || r.turnMetadata == nil {
		return nil, methodNotFound("list_metadata is not supported yet")
	}
	return r.listThreadMetadata(params)
}

func (r *Router) threadHistoryModeWithRepair(threadID session.ThreadID) (string, bool, error) {
	if r == nil || r.state == nil {
		return "", false, nil
	}
	ctx := context.Background()
	mode, found, err := r.state.ThreadHistoryMode(ctx, string(threadID))
	if err != nil || found {
		return mode, found, err
	}
	for _, archived := range []bool{false, true} {
		if _, findErr := r.findThreadRolloutPath(threadID, archived); findErr == nil {
			break
		}
	}
	return r.state.ThreadHistoryMode(ctx, string(threadID))
}

func (r *Router) buildPaginatedThreadItemsResponse(params *ThreadItemsListParams) (*ThreadItemsListResponse, error) {
	limit := threadItemsDefaultLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	if limit < 1 {
		limit = 1
	}
	if limit > threadItemsMaxLimit {
		limit = threadItemsMaxLimit
	}
	direction := state.ThreadHistorySortAsc
	if params.SortDirection == SortDesc {
		direction = state.ThreadHistorySortDesc
	}
	position, err := ThreadItemsListPositionForParams(params)
	if err != nil {
		return nil, err
	}
	page, err := r.state.ListThreadHistoryItems(context.Background(), state.ThreadHistoryListItemsParams{
		ThreadID:      params.ThreadID,
		TurnID:        params.TurnID,
		Position:      position,
		PageSize:      limit,
		SortDirection: direction,
	})
	if err != nil {
		// Rust #48151: an item anchor that cannot be resolved is invalid params
		// rather than a generic invalid request.
		anchored := position != nil && position.Anchor != nil
		return nil, paginatedThreadHistoryError(err, true, anchored)
	}
	data := make([]ThreadItemEntry, 0, len(page.Items))
	for _, stored := range page.Items {
		item, err := deserializeStateThreadItem(stored)
		if err != nil {
			return nil, err
		}
		data = append(data, ThreadItemEntry{
			TurnID:        stored.TurnID,
			Item:          item,
			StartedAtMS:   stored.StartedAtMS,
			CompletedAtMS: stored.CompletedAtMS,
		})
	}
	data = applyThreadItemOutputDeferral(data, params)
	return &ThreadItemsListResponse{Data: data, NextCursor: page.NextCursor, BackwardsCursor: page.BackwardsCursor}, nil
}

// handleThreadTimelineList ports Rust's experimental thread/timeline/list
// (#40508): ordinary items, realtime items, and turn boundaries interleaved in
// canonical rollout order.
func (r *Router) handleThreadTimelineList(request *Request) (*ThreadTimelineListResponse, error) {
	var params ThreadTimelineListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r.state == nil {
		return nil, methodNotFound("thread/timeline/list is not supported yet")
	}
	limit := threadItemsDefaultLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	if limit < 1 {
		limit = 1
	}
	if limit > threadItemsMaxLimit {
		limit = threadItemsMaxLimit
	}
	page, err := r.state.ListThreadTimeline(context.Background(), state.ThreadTimelineListParams{
		ThreadID: params.ThreadID,
		Cursor:   params.Cursor,
		PageSize: limit,
	})
	if err != nil {
		return nil, paginatedTimelineHistoryError(err)
	}
	return buildThreadTimelineResponse(page)
}

// buildThreadTimelineResponse converts a stored timeline page into the v2
// app-server response.
func buildThreadTimelineResponse(page *state.ThreadTimelinePage) (*ThreadTimelineListResponse, error) {
	response := &ThreadTimelineListResponse{
		Data:                             make([]ThreadTimelineEntry, 0, len(page.Entries)),
		NextCursor:                       page.NextCursor,
		ActiveRealtimeSessionAtPageStart: page.ActiveRealtimeSessionAtPageStart,
	}
	for _, stored := range page.Entries {
		switch stored.Kind {
		case state.ThreadTimelineItem:
			item, err := deserializeStateThreadItem(state.ThreadHistoryItem{
				TurnID:        stored.TurnID,
				ItemID:        stored.ID,
				ItemJSON:      stored.ItemJSON,
				StartedAtMS:   stored.StartedAtMS,
				CompletedAtMS: stored.CompletedAtMS,
			})
			if err != nil {
				return nil, err
			}
			response.Data = append(response.Data, ThreadTimelineEntry{
				Type:     ThreadTimelineEntryItem,
				Position: stored.Position,
				TurnID:   stored.TurnID,
				Item:     &item,
			})
		case state.ThreadTimelineRealtimeItem:
			var item realtime.RealtimeItem
			if err := item.UnmarshalRolloutJSON(stored.RealtimeItemJSON); err != nil {
				return nil, fmt.Errorf("failed to deserialize realtime timeline item %s: %w", stored.ID, err)
			}
			response.Data = append(response.Data, ThreadTimelineEntry{
				Type:     ThreadTimelineEntryRealtime,
				Position: stored.Position,
				Realtime: &item,
			})
		case state.ThreadTimelineTurnStarted:
			response.Data = append(response.Data, ThreadTimelineEntry{
				Type:      ThreadTimelineEntryTurnStarted,
				Position:  stored.Position,
				TurnID:    stored.TurnID,
				StartedAt: stored.StartedAt,
			})
		case state.ThreadTimelineTurnCompleted:
			response.Data = append(response.Data, ThreadTimelineEntry{
				Type:        ThreadTimelineEntryTurnCompleted,
				Position:    stored.Position,
				TurnID:      stored.TurnID,
				Status:      TurnStatus(stored.Status),
				Error:       stored.ErrorJSON,
				StartedAt:   stored.StartedAt,
				CompletedAt: stored.CompletedAt,
				DurationMS:  stored.DurationMS,
			})
		default:
			return nil, fmt.Errorf("unknown stored thread timeline entry kind %d", stored.Kind)
		}
	}
	return response, nil
}

// paginatedTimelineHistoryError maps thread-store failures for
// thread/timeline/list.
func paginatedTimelineHistoryError(err error) error {
	var historyErr *state.ThreadHistoryError
	if errors.As(err, &historyErr) {
		switch historyErr.Kind {
		case state.ThreadHistoryInvalidRequest:
			return jsonRPCInvalidRequest(historyErr.Error())
		case state.ThreadHistoryUnsupported:
			return methodNotFound("thread/timeline/list is not supported yet")
		case state.ThreadHistoryNotFound:
			return jsonRPCInvalidRequest("no rollout found for thread id " + historyErr.ThreadID)
		}
	}
	return fmt.Errorf("failed to list thread timeline: %w", err)
}

// handleThreadRealtimeList ports Rust's experimental thread/realtime/list
// (#61480): persisted frames and receipts read through an immutable snapshot.
func (r *Router) handleThreadRealtimeList(request *Request) (*ThreadRealtimeListResponse, error) {
	var params ThreadRealtimeListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r.state == nil {
		return unsupportedThreadRealtimeResponse(), nil
	}
	limit := 100
	if params.Limit != nil {
		limit = *params.Limit
	}
	var order state.ThreadRealtimeOrder
	if params.Order != nil {
		order = state.ThreadRealtimeOrder(*params.Order)
	}
	page, err := r.state.ListThreadRealtime(context.Background(), state.ThreadRealtimeListParams{
		ThreadID:                params.ThreadID,
		SessionID:               params.SessionID,
		FromObservedAtMS:        params.FromObservedAtMS,
		ToObservedAtMS:          params.ToObservedAtMS,
		Order:                   order,
		AfterPosition:           params.AfterPosition,
		EventID:                 params.EventID,
		Cursor:                  params.Cursor,
		PageSize:                limit,
		SnapshotEnd:             params.SnapshotEnd,
		RequiredThroughPosition: params.RequiredThroughPosition,
	})
	if err != nil {
		return nil, paginatedRealtimeHistoryError(err)
	}
	return buildThreadRealtimeResponse(page)
}

func buildThreadRealtimeResponse(page *state.ThreadRealtimePage) (*ThreadRealtimeListResponse, error) {
	response := &ThreadRealtimeListResponse{
		Data:                      make([]ThreadRealtimeEntry, 0, len(page.Data)),
		NextCursor:                page.NextCursor,
		SnapshotEnd:               page.SnapshotEnd,
		ProjectedThroughItemIndex: page.ProjectedThroughItemIndex,
		Coverage:                  ThreadRealtimeCoverage(page.Coverage),
	}
	for _, stored := range page.Data {
		var item realtime.RealtimeItem
		if err := item.UnmarshalRolloutJSON(stored.ItemJSON); err != nil {
			return nil, fmt.Errorf("failed to deserialize realtime history item at position %d: %w", stored.Position, err)
		}
		response.Data = append(response.Data, ThreadRealtimeEntry{Position: stored.Position, Item: item})
	}
	return response, nil
}

func unsupportedThreadRealtimeResponse() *ThreadRealtimeListResponse {
	return &ThreadRealtimeListResponse{
		Data:     []ThreadRealtimeEntry{},
		Coverage: ThreadRealtimeCoverageUnsupported,
	}
}

func paginatedRealtimeHistoryError(err error) error {
	var historyErr *state.ThreadHistoryError
	if errors.As(err, &historyErr) {
		switch historyErr.Kind {
		case state.ThreadHistoryInvalidRequest:
			return jsonRPCInvalidRequest(historyErr.Error())
		case state.ThreadHistoryUnsupported:
			return methodNotFound("thread/realtime/list is not supported yet")
		case state.ThreadHistoryNotFound:
			return jsonRPCInvalidRequest("no rollout found for thread id " + historyErr.ThreadID)
		}
	}
	return fmt.Errorf("failed to list realtime history: %w", err)
}

func (r *Router) buildPaginatedThreadTurnsResponse(params *ThreadTurnsListParams, options *turnsResponseOptions) (*TurnsPage, error) {
	limit := threadTurnsDefaultLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	if limit < 1 {
		limit = 1
	}
	if limit > threadTurnsMaxLimit {
		limit = threadTurnsMaxLimit
	}
	direction := state.ThreadHistorySortDesc
	if params.SortDirection == SortAsc {
		direction = state.ThreadHistorySortAsc
	}
	itemsView := params.ItemsView
	if itemsView == "" {
		itemsView = TurnItemsSummary
	}
	storedView := state.ThreadHistoryItemsNotLoaded
	if itemsView == TurnItemsSummary {
		storedView = state.ThreadHistoryItemsSummary
	}
	// Only summary pages carry saved metadata, and only for connections that
	// enabled experimentalApi (Rust #66420 thread_turns_list_response_inner).
	experimental := options != nil && options.ExperimentalAPI && itemsView == TurnItemsSummary
	page, err := r.state.ListThreadHistoryTurns(context.Background(), state.ThreadHistoryListTurnsParams{
		ThreadID:       params.ThreadID,
		Cursor:         params.Cursor,
		PageSize:       limit,
		SortDirection:  direction,
		ItemsView:      storedView,
		IncludeSources: experimental,
	})
	if err != nil {
		return nil, paginatedThreadHistoryError(err, false)
	}
	turns := make([]Turn, 0, len(page.Turns))
	var metadata []*ThreadTurnMetadataPage
	var metadataDB *sql.DB
	if experimental {
		metadataDB = r.turnMetadata.openReader(page.Turns)
		metadata = make([]*ThreadTurnMetadataPage, 0, len(page.Turns))
	}
	for _, stored := range page.Turns {
		turn, err := stateThreadTurnToAPI(stored, itemsView)
		if err != nil {
			return nil, err
		}
		if itemsView == TurnItemsFull {
			items, err := r.loadPaginatedTurnFullItems(params.ThreadID, turn.ID)
			if err != nil {
				return nil, err
			}
			turn.Items = items
		}
		turns = append(turns, turn)
		if experimental {
			metadata = append(metadata, turnMetadataRecords(metadataDB, stored, nil, turnMetadataEmbeddedRecords))
		}
	}
	if options == nil {
		normalizeThreadTurnsStatus(turns, IdleStatus(), false)
	} else {
		normalizeThreadTurnsStatus(turns, options.LoadedStatus, options.HasLiveRunningThread)
	}
	// Rust #66798 reports the revision for a `notLoaded` page. Rust #67279 also
	// reports it on an eligible local experimental `summary` page, where a client
	// may reuse completed turns' summary items once the summary, resume and a fresh
	// `notLoaded` read all return the same non-null revision. A stable summary page
	// carries no metadata to reuse, so it still omits the revision.
	var itemsRevision *string
	if itemsView == TurnItemsNotLoaded || experimental {
		itemsRevision = page.ItemsRevision
	}
	return &TurnsPage{Data: turns, Metadata: metadata, NextCursor: page.NextCursor, BackwardsCursor: page.BackwardsCursor, ItemsRevision: itemsRevision}, nil
}

func (r *Router) loadPaginatedTurnFullItems(threadID, turnID string) ([]ThreadItem, error) {
	var cursor *string
	items := []ThreadItem{}
	for {
		var position *state.ThreadHistoryListItemsPosition
		if cursor != nil {
			position = &state.ThreadHistoryListItemsPosition{Cursor: cursor}
		}
		page, err := r.state.ListThreadHistoryItems(context.Background(), state.ThreadHistoryListItemsParams{
			ThreadID: threadID, TurnID: &turnID, Position: position, PageSize: threadItemsMaxLimit, SortDirection: state.ThreadHistorySortAsc,
		})
		if err != nil {
			return nil, paginatedThreadHistoryError(err, false)
		}
		for _, stored := range page.Items {
			item, err := deserializeStateThreadItem(stored)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		if page.NextCursor == nil {
			return items, nil
		}
		if cursor != nil && *cursor == *page.NextCursor {
			return nil, fmt.Errorf("failed to load full turn items for %s: thread store returned a repeated cursor", turnID)
		}
		cursor = page.NextCursor
	}
}

func deserializeStateThreadItem(stored state.ThreadHistoryItem) (ThreadItem, error) {
	var item ThreadItem
	if err := json.Unmarshal(stored.ItemJSON, &item); err != nil {
		return ThreadItem{}, fmt.Errorf("failed to deserialize stored thread item %s: %w", stored.ItemID, err)
	}
	// Rust #57172: history reads expose the lifecycle times recorded for the
	// item, falling back to the persisted columns when the payload omits them.
	if item.StartedAtMS == nil {
		item.StartedAtMS = cloneInt64(stored.StartedAtMS)
	}
	if item.CompletedAtMS == nil {
		item.CompletedAtMS = cloneInt64(stored.CompletedAtMS)
	}
	return item, nil
}

func stateThreadTurnToAPI(stored state.ThreadHistoryTurn, itemsView TurnItemsView) (Turn, error) {
	turn := Turn{
		ID: stored.TurnID, Items: []ThreadItem{}, ItemsView: itemsView, Status: TurnStatus(stored.Status),
		ClientTurnID: trimmedStringPtr(stored.ClientTurnID),
		RootTurnID:   trimmedStringPtr(stored.RootTurnID),
		StartedAt:    stored.StartedAt, CompletedAt: stored.CompletedAt, DurationMS: stored.DurationMS,
	}
	if len(stored.ErrorJSON) > 0 {
		var decoded struct {
			Message                string         `json:"message"`
			CodexErrorInfo         CodexErrorInfo `json:"codexErrorInfo"`
			CodexErrorInfoSnake    CodexErrorInfo `json:"codex_error_info"`
			AdditionalDetails      *string        `json:"additionalDetails"`
			AdditionalDetailsSnake *string        `json:"additional_details"`
		}
		if err := json.Unmarshal(stored.ErrorJSON, &decoded); err != nil {
			return Turn{}, fmt.Errorf("failed to deserialize stored turn error %s: %w", stored.TurnID, err)
		}
		info := decoded.CodexErrorInfo
		if info == nil {
			info = decoded.CodexErrorInfoSnake
		}
		details := decoded.AdditionalDetails
		if details == nil {
			details = decoded.AdditionalDetailsSnake
		}
		turn.Error = &TurnError{Message: decoded.Message, CodexErrorInfo: info, AdditionalDetails: details}
	}
	for _, storedItem := range stored.Items {
		item, err := deserializeStateThreadItem(storedItem)
		if err != nil {
			return Turn{}, err
		}
		turn.Items = append(turn.Items, item)
	}
	return turn, nil
}

func paginatedThreadHistoryError(err error, itemsMethod bool, anchored ...bool) error {
	var historyErr *state.ThreadHistoryError
	if errors.As(err, &historyErr) {
		switch historyErr.Kind {
		case state.ThreadHistoryInvalidRequest:
			// Rust #48151: a store rejection of an item-anchor position is
			// invalid params (-32602), not a generic invalid request.
			if len(anchored) > 0 && anchored[0] {
				return invalidParams(historyErr.Error())
			}
			return jsonRPCInvalidRequest(historyErr.Error())
		case state.ThreadHistoryUnsupported:
			if itemsMethod {
				return methodNotFound("thread/items/list is not supported yet")
			}
			return methodNotFound(historyErr.Operation + " is not supported yet")
		case state.ThreadHistoryNotFound:
			return jsonRPCInvalidRequest("no rollout found for thread id " + historyErr.ThreadID)
		}
	}
	return fmt.Errorf("failed to list thread history: %w", err)
}

func threadItemsListReadError(threadID string, err error) error {
	if errors.Is(err, session.ErrThreadNotFound) {
		return jsonRPCInvalidRequest(fmt.Sprintf("no rollout found for thread id %s", strings.TrimSpace(threadID)))
	}
	return err
}

func threadTurnsListReadError(threadID string, err error) error {
	if errors.Is(err, session.ErrThreadNotFound) {
		return jsonRPCInvalidRequest(fmt.Sprintf("thread not loaded: %s", strings.TrimSpace(threadID)))
	}
	return err
}

func (r *Router) handleThreadSearch(request *Request) (*ThreadSearchResponse, error) {
	return r.searchThreads(request, nil)
}

// threadSearchProgress carries the streaming half of `thread/search/stream`
// (Rust #62132): provisional rows discovered before the authoritative page, and
// the caller's abandonment signal.
type threadSearchProgress struct {
	// Streaming marks the experimental delivery: only streaming searches carry
	// the provisional-row cap and the tighter searchTerm limit.
	Streaming bool
	// Emit receives provisional rows in discovery order. Returning false stops
	// further rows without stopping the search.
	Emit func([]ThreadSearchResult) bool
	// Stopped reports that the caller no longer needs the result.
	Stopped func() bool
}

// handleThreadSearchStream mirrors handleThreadSearch for the experimental
// streaming method: the final page is identical, and callers may observe
// provisional matches while the scan runs.
func (r *Router) handleThreadSearchStream(request *Request, progress *threadSearchProgress) (*ThreadSearchResponse, error) {
	return r.searchThreads(request, progress)
}

// handleThreadSearchCancel acknowledges a connection-scoped cancellation
// request (Rust #62132). The interrupted search fails on its own once it stops,
// and unknown or repeated cancellations are harmless, so this always succeeds.
func (r *Router) handleThreadSearchCancel() (*ThreadSearchCancelResponse, error) {
	return &ThreadSearchCancelResponse{}, nil
}

func (r *Router) searchThreads(request *Request, progress *threadSearchProgress) (*ThreadSearchResponse, error) {
	var params ThreadSearchParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	searchTerm := strings.TrimSpace(params.SearchTerm)
	if progress != nil && progress.Streaming {
		if err := validateThreadSearchStreamTerm(searchTerm); err != nil {
			return nil, err
		}
	}
	listParams := &ThreadListParams{
		CurrentAccountOnly:     params.CurrentAccountOnly,
		HistoryAccount:         params.HistoryAccount,
		Cursor:                 params.Cursor,
		Limit:                  params.Limit,
		SortKey:                params.SortKey,
		SortDirection:          params.SortDirection,
		SourceKinds:            append([]ThreadSourceKind(nil), params.SourceKinds...),
		Archived:               params.Archived,
		SearchTerm:             &searchTerm,
		IncludeAttachedThreads: params.IncludeAttachedThreads,
	}
	options, err := BuildListOptions(listParams)
	if err != nil {
		return nil, err
	}
	records, err := r.store.AllRecords()
	if err != nil {
		return nil, err
	}
	var observer *session.ListObserver
	if progress != nil {
		observer = &session.ListObserver{Stopped: progress.Stopped}
		if progress.Emit != nil {
			observer.Report = func(batch []session.Record) bool {
				return progress.Emit(r.threadSearchResults(batch, searchTerm))
			}
			// Rust #62132 caps provisional rows at min(page_size, 8) so a
			// streaming search never front-runs more rows than the page holds.
			observer.MaxRows = min(options.PageSize, threadSearchProgressRowLimit)
		}
	}
	page, err := r.listRecordsIncludingRolloutsObserved(records, options, observer)
	if err != nil {
		if errors.Is(err, session.ErrListCancelled) {
			return nil, jsonRPCInvalidRequest("thread search cancelled")
		}
		return nil, err
	}
	data := r.threadSearchResults(page.Records, searchTerm)
	var next *string
	if page.NextCursor != "" {
		next = &page.NextCursor
	}
	var backwards *string
	if page.BackwardsCursor != "" {
		backwards = &page.BackwardsCursor
	}
	return &ThreadSearchResponse{Data: data, NextCursor: next, BackwardsCursor: backwards}, nil
}

// threadSearchProgressRowLimit mirrors Rust's PROGRESS_RESULT_LIMIT: at most
// this many provisional rows precede the authoritative search response.
const threadSearchProgressRowLimit = 8

// threadSearchResults renders stored records as search rows. Provisional
// batches and the final page share it so both carry the same thread metadata
// and snippet.
func (r *Router) threadSearchResults(records []session.Record, searchTerm string) []ThreadSearchResult {
	data := make([]ThreadSearchResult, 0, len(records))
	for i := range records {
		record := &records[i]
		r.applyLiveDaybreakProgramPropagationEnrollment(record)
		thread := BuildThread(record, r.threadRolloutPath(record), false)
		if thread == nil {
			continue
		}
		data = append(data, ThreadSearchResult{Thread: *thread, Snippet: searchSnippet(record, searchTerm)})
	}
	return data
}

func (r *Router) handleThreadSearchOccurrences(request *Request) (*ThreadSearchOccurrencesResponse, error) {
	var params ThreadSearchOccurrencesParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r.state != nil {
		mode, found, err := r.threadHistoryModeWithRepair(session.ThreadID(strings.TrimSpace(params.ThreadID)))
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, jsonRPCInvalidRequest("no rollout found for thread id " + strings.TrimSpace(params.ThreadID))
		}
		if !strings.EqualFold(strings.TrimSpace(mode), string(ThreadHistoryPaginated)) {
			return nil, methodNotFound("thread/searchOccurrences is not supported yet")
		}
		return r.buildPaginatedThreadSearchOccurrencesResponse(&params)
	}
	record, err := r.readThreadRecord(session.ThreadID(strings.TrimSpace(params.ThreadID)), true, true)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		record, err = r.repairThreadRecordFromRollout(session.ThreadID(strings.TrimSpace(params.ThreadID)))
		if err != nil {
			return nil, err
		}
	}
	return buildThreadSearchOccurrences(record, &params)
}

func (r *Router) buildPaginatedThreadSearchOccurrencesResponse(params *ThreadSearchOccurrencesParams) (*ThreadSearchOccurrencesResponse, error) {
	pageSize := threadSearchOccurrencesDefaultLimit
	if params.Limit != nil {
		pageSize = int(*params.Limit)
	}
	if pageSize < 1 {
		pageSize = 1
	}
	if pageSize > threadSearchOccurrencesMaxLimit {
		pageSize = threadSearchOccurrencesMaxLimit
	}
	page, err := r.state.SearchThreadHistoryOccurrences(context.Background(), state.ThreadHistorySearchOccurrencesParams{
		ThreadID: params.ThreadID, SearchTerm: params.SearchTerm, Cursor: params.Cursor, PageSize: pageSize,
	})
	if err != nil {
		var historyErr *state.ThreadHistoryError
		if errors.As(err, &historyErr) {
			switch historyErr.Kind {
			case state.ThreadHistoryInvalidRequest:
				return nil, jsonRPCInvalidRequest(historyErr.Error())
			case state.ThreadHistoryUnsupported:
				return nil, methodNotFound(historyErr.Operation + " is not supported yet")
			case state.ThreadHistoryNotFound:
				return nil, jsonRPCInvalidRequest("no rollout found for thread id " + historyErr.ThreadID)
			}
		}
		return nil, fmt.Errorf("failed to search thread occurrences: %w", err)
	}
	data := make([]ThreadSearchOccurrence, 0, len(page.Items))
	for _, item := range page.Items {
		data = append(data, ThreadSearchOccurrence{
			TurnID: item.TurnID, ItemID: item.ItemID, Snippet: item.Snippet,
			SnippetMatchRange: ThreadSearchTextRange{Start: item.SnippetMatchRange.Start, End: item.SnippetMatchRange.End},
			TurnCursor:        item.TurnCursor,
		})
	}
	return &ThreadSearchOccurrencesResponse{Data: data, NextCursor: page.NextCursor}, nil
}

func (r *Router) handleThreadLoadedList(request *Request) (*ThreadLoadedListResponse, error) {
	var params ThreadLoadedListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	page, err := r.store.List(session.ListOptions{PageSize: 0, SortKey: session.SortCreatedAt, SortDirection: session.SortAsc})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(page.Records))
	for i := range page.Records {
		ids = append(ids, string(page.Records[i].ID))
	}
	sort.Strings(ids)
	total := len(ids)
	start := 0
	if params.Cursor != nil && strings.TrimSpace(*params.Cursor) != "" {
		cursor := strings.TrimSpace(*params.Cursor)
		index := sort.SearchStrings(ids, cursor)
		if index < total && ids[index] == cursor {
			start = index + 1
		} else {
			start = index
		}
	}
	if start >= total {
		return &ThreadLoadedListResponse{Data: []string{}}, nil
	}
	limit := total - start
	if params.Limit != nil {
		limit = *params.Limit
		if limit < 1 {
			limit = 1
		}
	}
	end := start + limit
	if end > total {
		end = total
	}
	var next *string
	if end < total {
		value := ids[end-1]
		next = &value
	}
	return &ThreadLoadedListResponse{Data: append([]string(nil), ids[start:end]...), NextCursor: next}, nil
}

func (r *Router) handleThreadRevert(request *Request) (*ThreadRevertResponse, error) {
	var params ThreadRevertParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	threadID := session.ThreadID(strings.TrimSpace(params.ThreadID))
	record, err := r.store.Revert(threadID, params.BeforeTurnID)
	if err != nil {
		if errors.Is(err, session.ErrThreadNotFound) {
			return nil, jsonRPCInvalidRequest(fmt.Sprintf("thread %s not found", threadID))
		}
		if errors.Is(err, session.ErrInvalidThreadID) {
			return nil, jsonRPCInvalidRequest(err.Error())
		}
		return nil, err
	}
	if record.Metadata.Extra == nil {
		record.Metadata.Extra = map[string]any{}
	}
	path := r.threadRolloutPath(record)
	turnsCursor, itemsCursor := threadResumeHeadCursors(record)
	return &ThreadRevertResponse{
		Thread:               BuildThread(record, path, false),
		TurnsBackwardsCursor: turnsCursor,
		ItemsBackwardsCursor: itemsCursor,
	}, nil
}

func (r *Router) handleThreadQueueAdd(request *Request) (*ThreadQueueAddResponse, error) {
	var params ThreadQueueAddParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	threadID := session.ThreadID(strings.TrimSpace(params.ThreadID))
	input, err := r.resolveQueuedAttachmentPaths(threadID, params.Input)
	if err != nil {
		return nil, err
	}
	submission, err := r.store.EnqueueSubmission(threadID, session.QueuedSubmission{
		Input:               input,
		ClientUserMessageID: strings.TrimSpace(params.ClientUserMessageID),
	})
	if err != nil {
		return nil, threadQueueError(err)
	}
	return &ThreadQueueAddResponse{QueuedSubmission: queuedSubmissionFromSession(submission)}, nil
}

func (r *Router) handleThreadQueueList(request *Request) (*ThreadQueueListResponse, error) {
	var params ThreadQueueListParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	cursor := ""
	if params.Cursor != nil {
		cursor = *params.Cursor
	}
	limit := 0
	if params.Limit != nil {
		limit = *params.Limit
	}
	submissions, nextCursor, err := r.store.ListQueueSubmissions(session.ThreadID(strings.TrimSpace(params.ThreadID)), cursor, limit)
	if err != nil {
		return nil, threadQueueError(err)
	}
	data := make([]QueuedSubmission, len(submissions))
	for i := range submissions {
		data[i] = *queuedSubmissionFromSession(&submissions[i])
	}
	response := &ThreadQueueListResponse{Data: data}
	if strings.TrimSpace(nextCursor) != "" {
		response.NextCursor = stringPtrIfNotEmpty(nextCursor)
	}
	return response, nil
}

func (r *Router) handleThreadQueueUpdate(request *Request) (*ThreadQueueUpdateResponse, error) {
	var params ThreadQueueUpdateParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	threadID := session.ThreadID(strings.TrimSpace(params.ThreadID))
	input, err := r.resolveQueuedAttachmentPaths(threadID, params.Input)
	if err != nil {
		return nil, err
	}
	submission, err := r.store.UpdateQueueSubmission(threadID, strings.TrimSpace(params.QueuedSubmissionID), input)
	if err != nil {
		return nil, threadQueueError(err)
	}
	return &ThreadQueueUpdateResponse{QueuedSubmission: queuedSubmissionFromSession(submission)}, nil
}

// resolveQueuedAttachmentPaths resolves relative local image and audio paths in
// a queued submission against the thread's working directory (Rust #61359), so
// a relative attachment names the thread's file even when the app server runs
// from a different directory. Absolute paths keep their meaning, and a relative
// path that cannot be resolved to an absolute path is rejected.
func (r *Router) resolveQueuedAttachmentPaths(threadID session.ThreadID, input []any) ([]any, error) {
	resolved := append([]any(nil), input...)
	cwd := ""
	cwdLoaded := false
	for index, item := range resolved {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch strings.TrimSpace(stringFromAny(entry["type"])) {
		case "localImage", "local_image", "localAudio", "local_audio":
		default:
			continue
		}
		path := strings.TrimSpace(stringFromAny(entry["path"]))
		if path == "" || filepath.IsAbs(path) {
			continue
		}
		if !cwdLoaded {
			cwdLoaded = true
			var err error
			if cwd, err = r.queuedSubmissionThreadCWD(threadID); err != nil {
				return nil, threadQueueError(err)
			}
		}
		joined := filepath.Join(cwd, path)
		if strings.TrimSpace(cwd) == "" || !filepath.IsAbs(joined) {
			return nil, jsonRPCInvalidRequest("local queued attachment path cannot be resolved against the thread working directory")
		}
		clone := make(map[string]any, len(entry))
		for key, value := range entry {
			clone[key] = value
		}
		clone["path"] = joined
		resolved[index] = clone
	}
	return resolved, nil
}

// queuedSubmissionThreadCWD reports the directory queued attachment paths are
// relative to. Queued submissions are persisted with the thread record, so its
// stored working directory covers both the loaded and the unloaded case.
func (r *Router) queuedSubmissionThreadCWD(threadID session.ThreadID) (string, error) {
	record, err := r.store.Read(threadID, true, false)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(record.Metadata.CWD), nil
}

func (r *Router) handleThreadQueueDelete(request *Request) (*ThreadQueueDeleteResponse, error) {
	var params ThreadQueueDeleteParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	deleted, err := r.store.DeleteQueueSubmission(session.ThreadID(strings.TrimSpace(params.ThreadID)), strings.TrimSpace(params.QueuedSubmissionID))
	if err != nil {
		return nil, threadQueueError(err)
	}
	return &ThreadQueueDeleteResponse{Deleted: deleted}, nil
}

func (r *Router) handleThreadQueueReorder(request *Request) (*ThreadQueueReorderResponse, error) {
	var params ThreadQueueReorderParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if err := r.store.ReorderQueueSubmissions(session.ThreadID(strings.TrimSpace(params.ThreadID)), append([]string(nil), params.QueuedSubmissionIDs...)); err != nil {
		return nil, threadQueueError(err)
	}
	return &ThreadQueueReorderResponse{}, nil
}

func queuedSubmissionFromSession(submission *session.QueuedSubmission) *QueuedSubmission {
	if submission == nil {
		return nil
	}
	return &QueuedSubmission{
		ID:                  submission.ID,
		Input:               append([]any(nil), submission.Input...),
		ClientUserMessageID: submission.ClientUserMessageID,
	}
}

func threadQueueError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, session.ErrThreadNotFound) {
		return jsonRPCInvalidRequest(err.Error())
	}
	if errors.Is(err, session.ErrConflict) || errors.Is(err, session.ErrInvalidThreadID) {
		return jsonRPCInvalidRequest(err.Error())
	}
	return err
}

func (r *Router) handleThreadInjectItems(request *Request) (*ThreadInjectItemsResponse, error) {
	params, err := decodeThreadInjectItemsParams(request)
	if err != nil {
		return nil, err
	}
	if err := params.Validate(); err != nil {
		return nil, err
	}
	now := r.now().UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	retainClientDeveloperMessages := r != nil && r.retainClientDeveloperMessages != nil && r.retainClientDeveloperMessages()
	_, injectedItems, err := injectedSessionItemsForRequest(params, now, retainClientDeveloperMessages)
	if err != nil {
		return nil, err
	}
	// SessionItems precede the wire items so a fork receives the live parent
	// suffix before the side-conversation boundary that closes it.
	items := make([]session.Item, 0, len(params.SessionItems)+len(injectedItems))
	items = append(items, params.SessionItems...)
	items = append(items, injectedItems...)
	record, err := r.appendThreadItems(session.ThreadID(params.ThreadID), items)
	if err != nil {
		if !errors.Is(err, session.ErrThreadNotFound) {
			return nil, err
		}
		if _, repairErr := r.repairThreadRecordFromRollout(session.ThreadID(params.ThreadID)); repairErr != nil {
			return nil, repairErr
		}
		record, err = r.appendThreadItems(session.ThreadID(params.ThreadID), items)
		if err != nil {
			return nil, err
		}
	}
	_ = r.appendThreadRollout(record.ID, items, now)
	return &ThreadInjectItemsResponse{}, nil
}

// decodeThreadInjectItemsParams prefers the in-process params object so
// host-only fields such as SessionItems survive the JSON boundary.
func decodeThreadInjectItemsParams(request *Request) (*ThreadInjectItemsParams, error) {
	if request != nil {
		switch params := request.InternalParams.(type) {
		case *ThreadInjectItemsParams:
			if params != nil {
				clone := *params
				clone.Items = append([]json.RawMessage(nil), params.Items...)
				clone.SessionItems = cloneRuntimeSessionItems(params.SessionItems)
				return &clone, nil
			}
		case ThreadInjectItemsParams:
			clone := params
			clone.Items = append([]json.RawMessage(nil), params.Items...)
			clone.SessionItems = cloneRuntimeSessionItems(params.SessionItems)
			return &clone, nil
		}
	}
	if request == nil {
		return nil, jsonRPCInvalidRequest("thread/injectItems requires a request")
	}
	var params ThreadInjectItemsParams
	if err := request.DecodeParams(&params); err != nil {
		return nil, err
	}
	return &params, nil
}

func ParseRequest(data []byte) (*Request, error) {
	var request Request
	if err := json.Unmarshal(data, &request); err != nil {
		return nil, err
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	return &request, nil
}

func MarshalMessage(value any) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func errorCode(err error) int {
	var mcpRemoteErr *mcp.MCPRemoteError
	if errors.As(err, &mcpRemoteErr) {
		return int(mcpRemoteErr.Code)
	}
	var rpcCoded interface{ RPCErrorCode() (int64, bool) }
	if errors.As(err, &rpcCoded) {
		if code, ok := rpcCoded.RPCErrorCode(); ok {
			return int(code)
		}
	}
	var codedErr *jsonRPCCodedError
	if errors.As(err, &codedErr) {
		return codedErr.code
	}
	switch {
	case errors.Is(err, ErrUnknownMethod):
		return JSONRPCMethodNotFoundErrorCode
	case errors.Is(err, ErrJSONRPCInvalidRequest):
		return JSONRPCInvalidRequestErrorCode
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrInvalidParams), errors.Is(err, session.ErrInvalidThreadID):
		return JSONRPCInvalidParamsErrorCode
	case errors.Is(err, session.ErrThreadNotFound):
		return -32004
	case errors.Is(err, session.ErrConflict):
		return -32009
	default:
		return JSONRPCInternalErrorCode
	}
}

// jsonRPCErrorMessage returns the structural MCP error message for a
// *mcp.MCPRemoteError, otherwise err.Error(). This preserves the remote MCP
// protocol error text on app-server responses (Rust #41196 mcp_operation_error).
func jsonRPCErrorMessage(err error) string {
	var mcpRemoteErr *mcp.MCPRemoteError
	if errors.As(err, &mcpRemoteErr) {
		return strings.TrimSpace(mcpRemoteErr.Message)
	}
	var wireMessage interface{ JSONRPCErrorMessage() string }
	if errors.As(err, &wireMessage) {
		if message := strings.TrimSpace(wireMessage.JSONRPCErrorMessage()); message != "" {
			return message
		}
	}
	return err.Error()
}

// requestValidationErrorCode classifies Request.Validate errors on the wire.
// Generic validation failures keep Rust's invalid_request (-32600), while the
// obsolete-field rejection surfaces as invalid_params (-32602) like Rust's
// reject_removed_permission_profile (#38919).
func requestValidationErrorCode(err error) int {
	if errors.Is(err, ErrInvalidParams) {
		return JSONRPCInvalidParamsErrorCode
	}
	return JSONRPCInvalidRequestErrorCode
}

type methodNotFoundError struct {
	message string
}

func (e *methodNotFoundError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

func (e *methodNotFoundError) Unwrap() error {
	return ErrUnknownMethod
}

func (e *methodNotFoundError) Is(target error) bool {
	return target == ErrUnknownMethod
}

func methodNotFound(message string) error {
	return &methodNotFoundError{message: message}
}

func paginatedRolloutHistory(record *session.Record) bool {
	return record != nil && record.FromRollout && strings.EqualFold(strings.TrimSpace(record.Metadata.HistoryMode), string(ThreadHistoryPaginated))
}

func threadUsesPaginatedHistory(record *session.Record) bool {
	return record != nil && strings.EqualFold(strings.TrimSpace(record.Metadata.HistoryMode), string(ThreadHistoryPaginated))
}

// threadRolloutMissing reports whether an unmaterialized record still has no
// rollout file anywhere the store resolves one. Rust's read gates resolve the
// rollout path through the thread store, which follows an archived thread to
// its archived rollout; #48828 made archiving a thread without turns reachable,
// so the includeTurns and turns-list gates must see the archived file instead
// of the record's original `rollout_path` (which archival moved away).
func (r *Router) threadRolloutMissing(record *session.Record) bool {
	if !unmaterializedThread(record) {
		return false
	}
	if r == nil || record == nil {
		return true
	}
	path := strings.TrimSpace(r.threadRolloutPath(record))
	if path == "" {
		return true
	}
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

func unmaterializedThread(record *session.Record) bool {
	if record == nil || record.FromRollout || len(record.Items) > 0 {
		return false
	}
	path, _ := record.Metadata.Extra["rollout_path"].(string)
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

func safeIdentifier(value string) string {
	if value == "" {
		return "0"
	}
	var builder strings.Builder
	for _, char := range value {
		switch {
		case char >= 'a' && char <= 'z':
			builder.WriteRune(char)
		case char >= 'A' && char <= 'Z':
			builder.WriteRune(char)
		case char >= '0' && char <= '9':
			builder.WriteRune(char)
		case char == '-' || char == '_':
			builder.WriteRune(char)
		default:
			builder.WriteByte('-')
		}
	}
	result := strings.Trim(builder.String(), "-_")
	if result == "" {
		return "0"
	}
	return result
}
