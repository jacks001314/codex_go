package tea

// Rust parity: codex-rs/tui/src/chatwidget/statusline_reader.rs (#61979).
//
// With `tui_extensions_statusline` enabled, a saved MCP provider renders the
// footer from a JSON UI tree. The widget keeps one read per displayed thread
// and drops every result whose thread, saved selection, or working directory no
// longer matches, so a late response can never paint another thread's footer.

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/config"
	bottompane "codex_go/tui/bottom_pane"
)

const (
	// Rust #65580 names the surface a provider is preparing.
	statuslineProviderInitializing = "Initializing status line…"
	// Rust #61990 replaces the generic failure copy with short status line
	// messages that point at /statusline.
	statuslineProviderUnavailableCopy = "Status line unavailable · /statusline"
	statuslineProviderTimedOutCopy    = "Status line timed out · /statusline"
	statuslineProviderFailedCopy      = "Status line failed · /statusline"
)

// Rust #61981 reads the provider again one second after each successful read and
// bounds a read with a one-second deadline. Both are variables only so tests can
// compress them the way Rust's tests pause the tokio clock.
var (
	// statuslineProviderLookupTimeout is Rust's shared five-second startup
	// deadline. It is a variable only so tests can compress the clock.
	statuslineProviderLookupTimeout = 5 * time.Second
	// statuslineProviderPollInterval refreshes the footer one second after the
	// last successful read completes (Rust #65580 REFRESH_INTERVAL).
	statuslineProviderPollInterval = 1 * time.Second
	// statuslineProviderReadDeadline bounds each read attempt (Rust #65580
	// READ_TIMEOUT).
	statuslineProviderReadDeadline = 5 * time.Second
	// statuslineProviderInputDebounce delays a refresh after the provider input
	// changes (Rust #65580 INPUT_DEBOUNCE).
	statuslineProviderInputDebounce = 300 * time.Millisecond
	// statuslineProviderRetryDelays are Rust #65580 RETRY_DELAYS: a timed-out or
	// rejected read is retried after one second and then two seconds.
	statuslineProviderRetryDelays = []time.Duration{1 * time.Second, 2 * time.Second}
)

var errStatuslineProviderReadTimeout = errors.New("resource read timed out")

// errStatuslineProviderLookupUnavailable marks a lookup that ran out of its
// shared five-second budget while waiting for the selected MCP server to report
// ready. Rust #61993 reports that case as `Status line unavailable`; only a
// lookup call itself exhausting the deadline reports `Status line timed out`.
var errStatuslineProviderLookupUnavailable = errors.New("statusline provider unavailable before the lookup deadline")

// StatuslineProviderReadRequest identifies the saved provider a host resolves
// for one displayed thread and working directory.
type StatuslineProviderReadRequest struct {
	ThreadID         string
	WorkingDirectory string
	Server           string
	Tool             string
	// Advertised is the provider object the picker handed back for this
	// selection (Rust `provider_from_picker`). When set, the host resolves it as
	// ProviderSelection::Discovered, which skips the global inventory query.
	Advertised *StatuslineProvider
}

// StatuslineProvider is one resolved provider advertisement.
type StatuslineProvider struct {
	Found  bool
	Server string
	Tool   string
	Title  string
	URI    string
	// PluginName and MarketplaceName mirror Rust StatuslineProvider::plugin_id.
	// An empty name means the provider is not owned by a plugin.
	PluginName      string
	MarketplaceName string
}

// StatuslineProviderContent is one resource returned by the provider read.
// Rust's decoder accepts exactly one text content whose URI and media type match
// the advertisement; IsText distinguishes text from blob contents.
type StatuslineProviderContent struct {
	URI      string
	MIMEType string
	Text     string
	IsText   bool
}

// StatuslineProviderResourceRequest asks the host to render the provider's
// advertised resource with the displayed thread's statusline snapshot.
type StatuslineProviderResourceRequest struct {
	ThreadID string
	Server   string
	URI      string
	Snapshot map[string]any
}

// activeStatuslineProviderRead is one footer read bound to a thread, selection,
// and working directory. Rust stores the same tuple in ActiveStatuslineRead.
type activeStatuslineProviderRead struct {
	token    uint64
	threadID string
	server   string
	tool     string
	hostCWD  string
	// name is the provider title once resolved; the saved tool name until then.
	// Rust uses it verbatim in the failure copy.
	name string
	uri  string
	// advertised is the picker's provider object, retained so every retry can
	// resolve it with ProviderSelection::Discovered (Rust provider_from_picker).
	advertised *StatuslineProvider
	started    bool
	// failed records a lookup, RPC, deadline, or content failure. Rust #61986
	// cancels the reader on failure, which stops provider snapshot consumers
	// (thread usage, workspace headline) until the reader is reselected.
	failed bool
	// ctx is cancelled when the reader is retired (thread switch, selection
	// change, disconnect), mirroring Rust's CancellationToken in
	// ActiveStatuslineRead's Drop.
	ctx    context.Context
	cancel context.CancelFunc
	// snapshotMu guards the provider input sampled on the update goroutine and
	// read by the read command (Rust's watch channel of snapshots, #65580).
	snapshotMu        sync.Mutex
	snapshot          map[string]any
	snapshotChangedAt time.Time
	// pollDue is the armed refresh and pollGeneration invalidates a timer a
	// newer debounced change replaced. periodicDue is the one-second deadline
	// after the last successful read, which continuous changes never postpone.
	pollDue        time.Time
	pollGeneration uint64
	periodicDue    time.Time
}

// statuslineSnapshotEqual reports whether two sampled inputs are the same
// value, mirroring Rust's comparison of the serialized snapshot.
func statuslineSnapshotEqual(left, right map[string]any) bool {
	return reflect.DeepEqual(left, right)
}

// currentSnapshot returns the input a read attempt should send.
func (r *activeStatuslineProviderRead) currentSnapshot() (map[string]any, time.Time) {
	if r == nil {
		return nil, time.Time{}
	}
	r.snapshotMu.Lock()
	defer r.snapshotMu.Unlock()
	return r.snapshot, r.snapshotChangedAt
}

// noteSnapshot records a sampled input. A change re-arms the pending refresh at
// the debounced due time, never later than the periodic refresh (Rust #65580
// send_if_modified plus the debounced due instant).
func (r *activeStatuslineProviderRead) noteSnapshot(snapshot map[string]any, now time.Time) bubbletea.Cmd {
	if r == nil {
		return nil
	}
	r.snapshotMu.Lock()
	changed := !reflect.DeepEqual(r.snapshot, snapshot)
	if changed {
		r.snapshot = snapshot
		r.snapshotChangedAt = now
	}
	pending := !r.pollDue.IsZero()
	armed := r.pollDue
	periodicDue := r.periodicDue
	r.snapshotMu.Unlock()
	if !changed || !pending {
		return nil
	}
	due := now.Add(statuslineProviderInputDebounce)
	if !periodicDue.IsZero() && periodicDue.Before(due) {
		due = periodicDue
	}
	if due.Equal(armed) {
		return nil
	}
	return r.scheduleRefresh(due)
}

// scheduleRefresh arms the next refresh and invalidates the previous timer.
func (r *activeStatuslineProviderRead) scheduleRefresh(due time.Time) bubbletea.Cmd {
	if r == nil {
		return nil
	}
	r.snapshotMu.Lock()
	r.pollDue = due
	r.pollGeneration++
	generation := r.pollGeneration
	r.snapshotMu.Unlock()
	delay := time.Until(due)
	if delay < 0 {
		delay = 0
	}
	token := r.token
	return bubbletea.Tick(delay, func(time.Time) bubbletea.Msg {
		return statuslineProviderPollMsg{token: token, generation: generation}
	})
}

// consumeRefresh reports whether generation is the armed refresh and clears it.
func (r *activeStatuslineProviderRead) consumeRefresh(generation uint64) bool {
	if r == nil {
		return false
	}
	r.snapshotMu.Lock()
	defer r.snapshotMu.Unlock()
	if generation != r.pollGeneration || r.pollDue.IsZero() {
		return false
	}
	r.pollDue = time.Time{}
	return true
}

// noteReadCompleted remembers when a successful read finished so the periodic
// refresh starts one second later (Rust #65580 last_read.completed_at).
func (r *activeStatuslineProviderRead) noteReadCompleted(at time.Time) {
	if r == nil {
		return
	}
	r.snapshotMu.Lock()
	defer r.snapshotMu.Unlock()
	r.periodicDue = at.Add(statuslineProviderPollInterval)
}

func (r *activeStatuslineProviderRead) isCurrent(m *Model) bool {
	if r == nil || m == nil || m.State == nil {
		return false
	}
	selection := m.selectedStatuslineProvider()
	if selection == nil {
		return false
	}
	return r.threadID == strings.TrimSpace(m.State.ThreadID) &&
		r.server == selection.Server &&
		r.tool == selection.Tool &&
		r.hostCWD == m.statusLineCWD()
}

type statuslineProviderResolveMsg struct {
	token    uint64
	threadID string
	server   string
	tool     string
	provider StatuslineProvider
	err      error
}

type statuslineProviderReadMsg struct {
	token    uint64
	threadID string
	server   string
	contents []StatuslineProviderContent
	err      error
	// completedAt and snapshot place this read on the refresh schedule: Rust
	// #65580 refreshes one second after completion, or sooner when the input the
	// read used is no longer the latest one.
	completedAt time.Time
	snapshot    map[string]any
}

// statuslineProviderPollMsg wakes the armed refresh. generation identifies the
// debounced timer that fired, so a change that re-armed a later read discards
// the stale wake-up (Rust #65580 recomputes the due instant instead).
type statuslineProviderPollMsg struct {
	token      uint64
	generation uint64
}

// StatuslineProviderRPCError marks a provider read the app-server rejected
// (Rust #65580 TypedRequestError::Rejected). The reader retries it; a transport
// failure or an invalid response stops refreshing immediately.
type StatuslineProviderRPCError struct {
	Err error
}

func (e *StatuslineProviderRPCError) Error() string {
	if e == nil || e.Err == nil {
		return "statusline provider request rejected"
	}
	return e.Err.Error()
}

func (e *StatuslineProviderRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewStatuslineProviderRPCError wraps one rejected provider request.
func NewStatuslineProviderRPCError(err error) error {
	if err == nil {
		return nil
	}
	return &StatuslineProviderRPCError{Err: err}
}

// statuslineProviderRetryable mirrors Rust #65580: a timed-out read and an
// app-server rejection are retried, an invalid response and a transport failure
// are not.
func statuslineProviderRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errStatuslineProviderReadTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var rejected *StatuslineProviderRPCError
	return errors.As(err, &rejected)
}

// statuslineReadyGate broadcasts MCP server readiness to the resolving
// goroutine. Rust uses a watch channel: a cold catalog can arrive before the
// selected server finishes starting, and each readiness notification wakes the
// pending lookup.
type statuslineReadyGate struct {
	mu      sync.Mutex
	version uint64
	seen    uint64
	ch      chan struct{}
}

func newStatuslineReadyGate() *statuslineReadyGate {
	return &statuslineReadyGate{ch: make(chan struct{})}
}

func (g *statuslineReadyGate) wait() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.version != g.seen {
		// Rust's watch receiver still reports a readiness notification that
		// arrived before the lookup asked for one, so the retry must not miss it.
		g.seen = g.version
		ready := make(chan struct{})
		close(ready)
		return ready
	}
	return g.ch
}

func (g *statuslineReadyGate) signal() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.version++
	close(g.ch)
	g.ch = make(chan struct{})
}

// consume marks every readiness notification as observed, matching the watch
// receiver after it wakes: a signal that arrives before a retry still wakes it
// exactly once.
func (g *statuslineReadyGate) consume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.version > g.seen {
		g.seen = g.version
	}
}

// selectedStatuslineProvider returns the saved MCP provider that owns the
// footer, or nil for the built-in status line. Rust's
// ChatWidget::selected_statusline_provider gates on read-only history and the
// extensions feature.
func (m *Model) selectedStatuslineProvider() *config.StatusLineProviderSelection {
	if m == nil || m.statuslineDisconnected || m.readOnlyThread {
		return nil
	}
	if !m.customStatuslineEnabled() {
		return nil
	}
	// A host without the resolve/read hooks cannot serve the provider, so the
	// built-in status line keeps the footer instead of showing a permanent
	// initialization row.
	if m.onResolveStatuslineProvider == nil || m.onReadStatuslineProvider == nil {
		return nil
	}
	selection := m.statusLineProvider
	if selection == nil || selection.Default {
		return nil
	}
	if strings.TrimSpace(selection.Server) == "" || strings.TrimSpace(selection.Tool) == "" {
		return nil
	}
	return selection
}

// statuslineProviderSelected reports whether a provider owns the footer.
func (m *Model) statuslineProviderSelected() bool {
	return m.selectedStatuslineProvider() != nil
}

// providerNeedsSnapshot reports whether the provider still consumes the
// statusline snapshot. Rust #61986 provider_needs_snapshot: a failed reader that
// is still current keeps its error footer but stops asking for provider-specific
// usage and workspace-headline data until /statusline reselects it.
func (m *Model) providerNeedsSnapshot() bool {
	if read := m.statuslineProviderRead; read != nil && read.failed && read.isCurrent(m) {
		return false
	}
	return m.statuslineProviderSelected()
}

// statusLineCWD mirrors Rust ChatWidget::status_line_cwd: the thread's current
// working directory, or the launch directory before an attachment.
func (m *Model) statusLineCWD() string {
	if m == nil {
		return ""
	}
	if cwd := strings.TrimSpace(m.sessionCWD); cwd != "" {
		return cwd
	}
	if m.State != nil {
		if cwd := strings.TrimSpace(m.State.CWD); cwd != "" {
			return cwd
		}
	}
	return ""
}

// syncProviderFooterSelection keeps the footer read bound to the live
// selection. It is safe on the render path: no host request starts here and no
// transcript refresh is requested. Rust's refresh_provider_footer performs the
// same reset and leaves the start request to the app event loop.
func (m *Model) syncProviderFooterSelection() {
	if m == nil || m.State == nil {
		return
	}
	selection := m.selectedStatuslineProvider()
	if selection == nil {
		if m.statuslineProviderRead != nil {
			m.retireStatuslineProviderRead()
			// Only provider-owned content is cleared; a host that installed
			// extension content directly keeps it.
			m.statusLineExtension = nil
		}
		return
	}
	if m.statuslineProviderRead != nil && m.statuslineProviderRead.isCurrent(m) {
		return
	}
	m.statuslineProviderToken++
	if m.statuslineProviderToken == 0 {
		m.statuslineProviderToken = 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	advertised := m.takeStatuslinePickedProvider(selection.Server, selection.Tool)
	if advertised == nil && m.statuslineProviderRead != nil {
		previous := m.statuslineProviderRead.advertised
		if previous != nil && previous.Server == selection.Server && previous.Tool == selection.Tool {
			advertised = previous
		}
	}
	read := &activeStatuslineProviderRead{
		token:      m.statuslineProviderToken,
		threadID:   strings.TrimSpace(m.State.ThreadID),
		server:     selection.Server,
		tool:       selection.Tool,
		hostCWD:    m.statusLineCWD(),
		name:       selection.Tool,
		advertised: advertised,
		ctx:        ctx,
		cancel:     cancel,
	}
	if m.statuslineProviderRead != nil {
		m.statuslineProviderRead.cancel()
	}
	m.statuslineProviderRead = read
	m.setProviderFooterText(statuslineProviderInitializing)
}

// retireStatuslineProviderRead cancels the outstanding resolve/read work and
// forgets it. Rust drops ActiveStatuslineRead, whose Drop cancels the token.
func (m *Model) retireStatuslineProviderRead() {
	if m == nil || m.statuslineProviderRead == nil {
		return
	}
	if m.statuslineProviderRead.cancel != nil {
		m.statuslineProviderRead.cancel()
	}
	m.statuslineProviderRead = nil
}

// takeStatuslinePickedProvider consumes the advertisement the picker handed back
// for a matching selection. Rust stores it as provider_from_picker and filters it
// with `provider.id == selection` before the reader can use it.
func (m *Model) takeStatuslinePickedProvider(server string, tool string) *StatuslineProvider {
	picked := m.statuslinePickedProvider
	m.statuslinePickedProvider = nil
	if picked == nil || !picked.Found {
		return nil
	}
	if picked.Server != server || picked.Tool != tool {
		return nil
	}
	return picked
}

// ensureProviderFooterCmd starts the read whose selection was staged by
// syncProviderFooterSelection. Rust sends ReadStep::Start from
// refresh_provider_footer; the bubbletea Update loop is that event loop.
func (m *Model) ensureProviderFooterCmd() bubbletea.Cmd {
	if m == nil || m.statuslineProviderRead == nil {
		return nil
	}
	read := m.statuslineProviderRead
	if read.started || read.threadID == "" {
		return nil
	}
	if m.onResolveStatuslineProvider == nil {
		return nil
	}
	read.started = true
	// Rust samples the input when the reader handles ReadStep::Start, before
	// the lookup can succeed, so the first read already carries the snapshot
	// the displayed thread has now (#65580).
	_ = read.noteSnapshot(m.statuslineState(), time.Now())
	// Rust records provider_started when the reader handles ReadStep::Start,
	// before the lookup can succeed or fail.
	m.statuslineMetrics.Record("codex.statusline.provider_started", nil)
	return m.statuslineProviderResolveCmd(read)
}

// recheckStatuslineInputCmd samples the displayed conversation for the active
// provider reader, mirroring Rust #65580's ChatWidget::recheck_statusline_input,
// which the app run loop calls after queued work and event handlers applied
// their state changes. An unchanged input arms nothing; a change re-arms the
// refresh at the debounced due time unless the periodic read comes first.
func (m *Model) recheckStatuslineInputCmd() bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	read := m.statuslineProviderRead
	if read == nil || read.failed || read.threadID == "" || !read.isCurrent(m) {
		return nil
	}
	return read.noteSnapshot(m.statuslineState(), time.Now())
}

// statuslineProviderResolveCmd resolves the saved provider within five seconds,
// waiting for MCP readiness when the catalog is still cold. The timeout starts
// when the command runs, matching Rust's tokio::time::timeout around lookup.
func (m *Model) statuslineProviderResolveCmd(read *activeStatuslineProviderRead) bubbletea.Cmd {
	resolve := m.onResolveStatuslineProvider
	gate := m.ensureStatuslineReadyGate()
	token := read.token
	request := StatuslineProviderReadRequest{
		ThreadID:         read.threadID,
		WorkingDirectory: read.hostCWD,
		Server:           read.server,
		Tool:             read.tool,
		Advertised:       read.advertised,
	}
	parent := read.ctx
	if parent == nil {
		parent = context.Background()
	}
	return func() bubbletea.Msg {
		ctx, cancel := context.WithTimeout(parent, statuslineProviderLookupTimeout)
		deadline, _ := ctx.Deadline()
		defer cancel()
		for {
			provider, err := resolve(ctx, request)
			if !time.Now().Before(deadline) {
				// Rust #61993 ResolvedStatuslineProvider::lookup reports a timeout
				// whenever resolve finishes at or after the shared deadline, even
				// for an empty catalog or a request error.
				return statuslineProviderResolveMsg{
					token:    token,
					threadID: request.ThreadID,
					server:   request.Server,
					tool:     request.Tool,
					err:      context.DeadlineExceeded,
				}
			}
			if err == nil && provider.Found {
				return statuslineProviderResolveMsg{
					token:    token,
					threadID: request.ThreadID,
					server:   request.Server,
					tool:     request.Tool,
					provider: provider,
				}
			}
			// Rust #61993 retries an empty catalog and request errors after the
			// selected server reports ready, still inside the same deadline.
			select {
			case <-ctx.Done():
				return statuslineProviderResolveMsg{
					token:    token,
					threadID: request.ThreadID,
					server:   request.Server,
					tool:     request.Tool,
					err:      errStatuslineProviderLookupUnavailable,
				}
			case <-gate.wait():
				gate.consume()
				if !time.Now().Before(deadline) {
					return statuslineProviderResolveMsg{
						token:    token,
						threadID: request.ThreadID,
						server:   request.Server,
						tool:     request.Tool,
						err:      errStatuslineProviderLookupUnavailable,
					}
				}
			}
		}
	}
}

// statuslineProviderReadCmd asks the host to render the resolved resource. The
// command runs Rust #65580's whole attempt loop so a retry keeps the footer on
// the last good tree until it settles.
func (m *Model) statuslineProviderReadCmd(read *activeStatuslineProviderRead) bubbletea.Cmd {
	readResource := m.onReadStatuslineProvider
	if readResource == nil || read == nil {
		return nil
	}
	ctx := read.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	request := StatuslineProviderResourceRequest{
		ThreadID: read.threadID,
		Server:   read.server,
		URI:      read.uri,
	}
	return func() bubbletea.Msg {
		return readStatuslineProviderResource(ctx, readResource, request, read)
	}
}

// statuslineProviderAttempt is one in-flight provider read. Rust cannot cancel
// the server's read, so a timed-out attempt stays reachable while the reader
// waits out its retry delay.
type statuslineProviderAttempt struct {
	contents []StatuslineProviderContent
	err      error
	elapsed  time.Duration
}

// readStatuslineProviderResource mirrors Rust #65580's attempt loop: each
// attempt sends the latest sampled input under a five-second deadline, a
// timeout or app-server rejection is retried after one and then two seconds,
// and a transport failure or an exhausted retry budget stops the reader.
func readStatuslineProviderResource(
	ctx context.Context,
	readResource func(context.Context, StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error),
	request StatuslineProviderResourceRequest,
	read *activeStatuslineProviderRead,
) statuslineProviderReadMsg {
	msg := statuslineProviderReadMsg{token: read.token, threadID: request.ThreadID, server: request.Server}
	for attempt := 0; ; attempt++ {
		snapshot, _ := read.currentSnapshot()
		request.Snapshot = snapshot
		contents, err, pending := startStatuslineProviderAttempt(ctx, readResource, request)
		msg.completedAt = time.Now()
		msg.snapshot = snapshot
		if err == nil {
			msg.contents = contents
			return msg
		}
		if !statuslineProviderRetryable(err) || attempt >= len(statuslineProviderRetryDelays) {
			msg.err = err
			return msg
		}
		retryAt := msg.completedAt.Add(statuslineProviderRetryDelays[attempt])
		if pending != nil {
			// Rust retries a timed-out read only if it returns during the
			// delay, and discards a reply that arrives after the deadline.
			select {
			case outcome := <-pending:
				if outcome.err != nil && !statuslineProviderRetryable(outcome.err) {
					msg.err = outcome.err
					return msg
				}
			case <-time.After(time.Until(retryAt)):
				msg.err = errStatuslineProviderReadTimeout
				return msg
			}
		}
		if wait := time.Until(retryAt); wait > 0 {
			time.Sleep(wait)
		}
	}
}

// startStatuslineProviderAttempt runs one read with Rust's five-second
// deadline. When the deadline passes first the pending channel carries the
// late reply for the caller to discard.
func startStatuslineProviderAttempt(
	ctx context.Context,
	readResource func(context.Context, StatuslineProviderResourceRequest) ([]StatuslineProviderContent, error),
	request StatuslineProviderResourceRequest,
) ([]StatuslineProviderContent, error, <-chan statuslineProviderAttempt) {
	results := make(chan statuslineProviderAttempt, 1)
	started := time.Now()
	go func() {
		contents, err := readResource(ctx, request)
		results <- statuslineProviderAttempt{contents: contents, err: err, elapsed: time.Since(started)}
	}()
	timer := time.NewTimer(statuslineProviderReadDeadline)
	defer timer.Stop()
	select {
	case outcome := <-results:
		// A reply can arrive just after the deadline; Rust treats that as a
		// timeout so a slow provider cannot keep the footer on stale content.
		if outcome.elapsed >= statuslineProviderReadDeadline {
			return nil, errStatuslineProviderReadTimeout, nil
		}
		return outcome.contents, outcome.err, nil
	case <-timer.C:
		if err := ctx.Err(); err != nil {
			return nil, err, nil
		}
		return nil, errStatuslineProviderReadTimeout, results
	}
}

// applyStatuslineProviderPoll starts the read the armed refresh belongs to.
func (m *Model) applyStatuslineProviderPoll(msg statuslineProviderPollMsg) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	read := m.statuslineProviderRead
	if read == nil || msg.token != read.token || !read.consumeRefresh(msg.generation) {
		return nil
	}
	if !read.isCurrent(m) {
		m.syncProviderFooterSelection()
		return m.ensureProviderFooterCmd()
	}
	// Rust's due-time read takes whatever the watch holds then, so the model
	// samples the displayed conversation again before the read starts (#65580).
	_ = read.noteSnapshot(m.statuslineState(), time.Now())
	return m.statuslineProviderReadCmd(read)
}

// applyStatuslineProviderResolve continues a read once the provider is known:
// Rust snapshots the widget state on the main thread and then reads the
// resource.
func (m *Model) applyStatuslineProviderResolve(msg statuslineProviderResolveMsg) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	read := m.statuslineProviderRead
	if read == nil || msg.token != read.token || msg.threadID != read.threadID ||
		msg.server != read.server || msg.tool != read.tool {
		return nil
	}
	if !read.isCurrent(m) {
		m.syncProviderFooterSelection()
		return m.ensureProviderFooterCmd()
	}
	if msg.err != nil || !msg.provider.Found {
		read.failed = true
		m.statuslineMetrics.Record("codex.statusline.provider_failed", map[string]string{
			"kind": statuslineProviderFailureKind(msg.err),
		})
		m.setProviderFooterFailure(statuslineProviderLookupFailureCopy(msg.err))
		return nil
	}
	if title := strings.TrimSpace(msg.provider.Title); title != "" {
		read.name = title
	}
	read.uri = strings.TrimSpace(msg.provider.URI)
	return m.statuslineProviderReadCmd(read)
}

// applyStatuslineProviderRead installs the provider's UI tree, or the Rust
// failure copy when the response is missing, malformed, or for another backend.
// A successful read schedules the next poll (Rust #61981).
func (m *Model) applyStatuslineProviderRead(msg statuslineProviderReadMsg) bubbletea.Cmd {
	if m == nil || m.State == nil {
		return nil
	}
	read := m.statuslineProviderRead
	if read == nil || msg.token != read.token || msg.threadID != read.threadID ||
		msg.server != read.server {
		return nil
	}
	if !read.isCurrent(m) {
		m.syncProviderFooterSelection()
		return m.ensureProviderFooterCmd()
	}
	if msg.err != nil {
		read.failed = true
		m.statuslineMetrics.Record("codex.statusline.provider_failed", map[string]string{
			"kind": statuslineProviderFailureKind(msg.err),
		})
		m.setProviderFooterFailure(statuslineProviderReadFailureCopy(msg.err))
		return nil
	}
	tree, err := decodeStatuslineProviderTree(read.uri, msg.contents)
	if err != nil {
		read.failed = true
		// Rust classifies every malformed envelope, URI, media type, or tree as
		// a generic error, never a timeout.
		m.statuslineMetrics.Record("codex.statusline.provider_failed", map[string]string{"kind": "error"})
		m.setProviderFooterFailure(statuslineProviderFailedCopy)
		return nil
	}
	m.SetExtensionStatusLine(&tree)
	completedAt := msg.completedAt
	if completedAt.IsZero() {
		completedAt = time.Now()
	}
	read.noteReadCompleted(completedAt)
	// Rust #65580 refreshes one second after the read completed, or at the
	// debounced due time when the input changed while the read was in flight.
	due := completedAt.Add(statuslineProviderPollInterval)
	if current, changedAt := read.currentSnapshot(); !statuslineSnapshotEqual(current, msg.snapshot) {
		// Rust keeps the periodic read as the ceiling, so continuous input
		// changes cannot postpone the refresh indefinitely (#65580).
		if debounced := changedAt.Add(statuslineProviderInputDebounce); debounced.Before(due) {
			due = debounced
		}
	}
	return read.scheduleRefresh(due)
}

// decodeStatuslineProviderTree mirrors Rust's decode_tree: exactly one text
// content, an advertised URI match, an application/json media type, and a
// parseable UI tree.
func decodeStatuslineProviderTree(uri string, contents []StatuslineProviderContent) (bottompane.StatusLine, error) {
	if len(contents) != 1 {
		return bottompane.StatusLine{}, errors.New("expected one text resource")
	}
	content := contents[0]
	if !content.IsText || strings.TrimSpace(content.MIMEType) == "" {
		return bottompane.StatusLine{}, errors.New("expected one text resource")
	}
	mediaType := strings.TrimSpace(strings.SplitN(content.MIMEType, ";", 2)[0])
	if uri != content.URI || !strings.EqualFold(mediaType, "application/json") {
		return bottompane.StatusLine{}, errors.New("expected application/json at the advertised resource URI")
	}
	line, err := bottompane.StatusLineFromUITreeJSON([]byte(content.Text))
	if err != nil {
		return bottompane.StatusLine{}, err
	}
	return line, nil
}

func (m *Model) setProviderFooterText(text string) {
	if m == nil {
		return
	}
	encoded, err := json.Marshal(text)
	if err != nil {
		return
	}
	line, err := bottompane.StatusLineFromUITreeJSON(encoded)
	if err != nil {
		return
	}
	m.statusLineExtension = &line
	m.reasoningEffortTransition = nil
}

// statuslineProviderReadFailureCopy mirrors Rust's ReadIssue to footer mapping:
// a read that misses its one-second deadline reports a timeout, every other
// transport, RPC, or response failure is a generic status line failure.
func statuslineProviderReadFailureCopy(err error) string {
	if errors.Is(err, errStatuslineProviderReadTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return statuslineProviderTimedOutCopy
	}
	return statuslineProviderFailedCopy
}

// statuslineProviderFailureKind mirrors Rust Failure::metric_kind: only a
// lookup or read that runs out of its deadline reports "timeout"; a provider
// that could not be resolved, a rejected request, and every malformed response
// report "error".
func statuslineProviderFailureKind(err error) string {
	if errors.Is(err, errStatuslineProviderReadTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "error"
}

// statuslineProviderLookupFailureCopy mirrors Rust #61993: the shared five-second
// startup deadline reports a timeout, everything else means the provider could
// not be resolved.
func statuslineProviderLookupFailureCopy(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return statuslineProviderTimedOutCopy
	}
	return statuslineProviderUnavailableCopy
}

func (m *Model) setProviderFooterFailure(message string) {
	m.setProviderFooterText(message)
}

// statuslineProviderServerReady wakes a pending lookup when the selected MCP
// server finishes starting (Rust ChatWidget::server_ready).
func (m *Model) statuslineProviderServerReady(server string) {
	if m == nil {
		return
	}
	read := m.statuslineProviderRead
	if read == nil || read.server != server {
		return
	}
	m.ensureStatuslineReadyGate().signal()
}

func (m *Model) ensureStatuslineReadyGate() *statuslineReadyGate {
	if m.statuslineProviderReady == nil {
		m.statuslineProviderReady = newStatuslineReadyGate()
	}
	return m.statuslineProviderReady
}
