package turn

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"codex_go/state"
	"codex_go/tool"
)

type SteerMailbox struct {
	mu       sync.Mutex
	items    map[string][]any
	metadata map[string]map[string]string
	// origins carries each stored input's attribution in admission order, aligned
	// with items, so a drain merges them exactly like Rust records every admitted
	// input (#65370).
	origins map[string][]inputOrigin
	// clientUserMessageIDs carries the host-only client correlation IDs aligned
	// with stored items. It is separate from model-visible input and lets the
	// session projection keep identical steered text distinct (#70194).
	clientUserMessageIDs map[string][]string
	// phases carries the turn's mailbox delivery phase (Rust
	// state::MailboxDeliveryPhase, held by TurnState in Rust). The absence of a
	// key is Rust's default CurrentTurn.
	phases map[string]state.MailboxDeliveryPhase
	// finishing carries the turns whose final batch is being recorded (Rust
	// #53452's ActiveTurn::finishing). Input admission is closed for those turns
	// even though their delivery phase has not moved to the next turn, so late
	// mail cannot be queued after the final batch was drained. A turn that is
	// reserved but has not started has no entry and still accepts input.
	finishing map[string]chan struct{}
	// changed is closed and replaced on every enqueue that stores input, so
	// watchers wake without polling (Rust InputQueue::activity_tx).
	changed chan struct{}
	// pendingInjections records the turns holding response items queued by a
	// notifying injection (Rust TurnInputQueue::has_pending_injection, #55644).
	// Inter-agent mail does not count: it wakes a waiter as mailbox activity
	// instead of steering the turn, and passive context does not wake a waiter
	// at all.
	pendingInjections map[string]bool
	// lastActivityKey and lastActivity mirror Rust InputQueue's session-scoped
	// watch value (#58411): the activity published by the most recent notifying
	// write, which a waiter reads after the change signal fires. Rust's receiver
	// covers the whole session, so the value keeps the write's queue key and a
	// thread's waiter ignores activity published for another thread.
	lastActivityKey string
	lastActivity    SteerMailboxActivity
}

type SteerEnqueueParams struct {
	ThreadID       string
	TurnID         string
	InputItems     []any
	ClientMetadata map[string]string
	// ClientUserMessageID is the client correlation id for the admitted user
	// input. It is copied beside the item for session metadata only.
	ClientUserMessageID string `json:"-"`
	// Origin is the attribution of this accepted input (Rust #65370). A nil origin
	// marks injected input - agent mail, hook or Code Mode notifications - which has
	// no verified source and therefore stays ambiguous.
	Origin *inputOrigin
}

type SteerDrainParams struct {
	ThreadID string
	TurnID   string
}

type SteerDrainResult struct {
	InputItems     []any
	ClientMetadata map[string]string
	// ClientUserMessageIDs is aligned with InputItems. Entries are nonempty only
	// for inputs that supplied a host client correlation id.
	ClientUserMessageIDs []string
	// InputOrigin merges the attribution of the drained batches in admission order
	// (Rust #65370 `InputOrigin::record`). It is only recorded when the drain carried
	// an accepted input.
	InputOrigin inputOrigin
}

// enqueueInputOrigin resolves the attribution of one stored input. Injected input
// carries none, so it stays ambiguous like Rust's `InputOrigin::UNKNOWN`.
func enqueueInputOrigin(origin *inputOrigin) inputOrigin {
	if origin == nil {
		return unknownInputOrigin
	}
	return *origin
}

// mergeStoredOrigins folds the attribution of the drained inputs in admission
// order (Rust #65370 `InputOrigin::record`). An empty drain stays unrecorded, so
// the turn keeps whatever attribution it already holds.
func mergeStoredOrigins(origins []inputOrigin) inputOrigin {
	merged := inputOrigin{}
	for _, origin := range origins {
		merged = merged.record(origin)
	}
	return merged
}

func NewSteerMailbox() *SteerMailbox {
	return &SteerMailbox{items: map[string][]any{}}
}

func (m *SteerMailbox) Enqueue(params *SteerEnqueueParams) error {
	if m == nil {
		return fmt.Errorf("%w: steer mailbox is nil", ErrInvalidTurnRequest)
	}
	if params == nil || strings.TrimSpace(params.ThreadID) == "" || strings.TrimSpace(params.TurnID) == "" {
		return fmt.Errorf("%w: threadId and turnId are required", ErrInvalidTurnRequest)
	}
	items := compactInputItems(params.InputItems)
	metadata := compactStringMap(params.ClientMetadata)
	if len(items) == 0 && len(metadata) == 0 {
		return nil
	}
	key := steerMailboxKey(params.ThreadID, params.TurnID)
	m.mu.Lock()
	defer m.mu.Unlock()
	// Rust input_queue.rs::extend_pending_input_and_accept_mailbox_delivery_for_turn_state
	// records a pending injection before it publishes the activity, so a waiter
	// that observes the wake already sees the injection (#55644).
	if steerItemsCarryInjection(items) {
		if m.pendingInjections == nil {
			m.pendingInjections = map[string]bool{}
		}
		m.pendingInjections[key] = true
	}
	m.storeLocked(key, items, metadata, enqueueInputOrigin(params.Origin), alignSteerClientUserMessageIDs(items, params.ClientUserMessageID))
	// Rust input_queue.rs::extend_pending_input_and_accept_mailbox_delivery_for_turn_state:
	// explicit same-turn input (a steered user message) reopens the current turn
	// for mailbox delivery after terminal output closed it.
	if steerItemsHaveUserInput(items) {
		m.setMailboxDeliveryPhaseLocked(key, state.MailboxCurrentTurn)
	}
	return nil
}

// EnqueueIfAcceptingDelivery mirrors Rust
// InputQueue::deliver_mailbox_communication_to_current_turn (#48982): the input
// is stored only while the turn still accepts mailbox delivery. The phase check
// and the store run under the same lock, so a notification that races the turn's
// final answer cannot be queued after delivery closed. It reports whether the
// input was stored; a closed turn keeps the mail out of the queue instead of
// reopening a finalized answer with one more sampling request.
//
// Only inter-agent mail uses this path. Explicit same-turn work (a steered user
// message) goes through Enqueue, which reopens the current turn
// (Rust TurnInputQueue::extend_pending_input_and_accept_mailbox_delivery_for_turn_state).
func (m *SteerMailbox) EnqueueIfAcceptingDelivery(params *SteerEnqueueParams) (bool, error) {
	if m == nil {
		return false, fmt.Errorf("%w: steer mailbox is nil", ErrInvalidTurnRequest)
	}
	if params == nil || strings.TrimSpace(params.ThreadID) == "" || strings.TrimSpace(params.TurnID) == "" {
		return false, fmt.Errorf("%w: threadId and turnId are required", ErrInvalidTurnRequest)
	}
	items := compactInputItems(params.InputItems)
	metadata := compactStringMap(params.ClientMetadata)
	if len(items) == 0 && len(metadata) == 0 {
		return false, nil
	}
	key := steerMailboxKey(params.ThreadID, params.TurnID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.acceptsMailboxDeliveryLocked(key) {
		return false, nil
	}
	m.storeLocked(key, items, metadata, enqueueInputOrigin(params.Origin), alignSteerClientUserMessageIDs(items, params.ClientUserMessageID))
	return true, nil
}

// BeginTurnFinish closes input admission for the turn while its final batch is
// recorded and returns the function that reopens it (Rust #53452: tasks/mod.rs
// sets ActiveTurn.finishing before pending input is drained and drops the guard
// once the final items are recorded). The release wakes every waiter and is safe
// to call more than once.
func (m *SteerMailbox) BeginTurnFinish(threadID string, turnID string) func() {
	if m == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return func() {}
	}
	key := steerMailboxKey(threadID, turnID)
	m.mu.Lock()
	if m.finishing == nil {
		m.finishing = map[string]chan struct{}{}
	}
	if m.finishing[key] == nil {
		m.finishing[key] = make(chan struct{})
	}
	m.mu.Unlock()
	return func() { m.releaseTurnFinish(key) }
}

// releaseTurnFinish reopens the turn and wakes waiters. Releasing twice is a
// no-op, so a deferred release and an explicit one can both run.
func (m *SteerMailbox) releaseTurnFinish(key string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	release := m.finishing[key]
	delete(m.finishing, key)
	if release != nil {
		close(release)
	}
}

// IsTurnFinishing reports whether the turn closed input admission while its final
// batch is recorded (Rust #53452).
func (m *SteerMailbox) IsTurnFinishing(threadID string, turnID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.finishing[steerMailboxKey(threadID, turnID)] != nil
}

// FinishTurnOrTakePending mirrors Rust #58877's atomic finish check: the final
// pending-input check and closing steer admission happen under one lock. When
// input was accepted before admission closed it is returned, admission stays
// open, and the caller must keep sampling in the same turn. Otherwise the turn
// is marked finishing and the caller records its final batch.
func (m *SteerMailbox) FinishTurnOrTakePending(threadID string, turnID string) (*SteerDrainResult, bool) {
	if m == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil, false
	}
	key := steerMailboxKey(threadID, turnID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.acceptsMailboxDeliveryLocked(key) && (len(m.items[key]) > 0 || len(m.metadata[key]) > 0) {
		items := append([]any(nil), m.items[key]...)
		metadata := cloneStringMap(m.metadata[key])
		origin := mergeStoredOrigins(m.origins[key])
		clientIDs := append([]string(nil), m.clientUserMessageIDs[key]...)
		delete(m.items, key)
		delete(m.metadata, key)
		delete(m.origins, key)
		delete(m.clientUserMessageIDs, key)
		delete(m.pendingInjections, key)
		return &SteerDrainResult{InputItems: items, ClientMetadata: metadata, ClientUserMessageIDs: clientIDs, InputOrigin: origin}, true
	}
	if m.finishing == nil {
		m.finishing = map[string]chan struct{}{}
	}
	if m.finishing[key] == nil {
		m.finishing[key] = make(chan struct{})
	}
	return nil, false
}

// WaitForTurnFinish blocks until the turn's final batch is recorded (Rust #53452:
// a late client response or notification waits for `finishing.cancelled()` before
// it is appended to history, so it is recorded after the final batch instead of
// ahead of it). It returns immediately when the turn is not finishing.
func (m *SteerMailbox) WaitForTurnFinish(threadID string, turnID string) {
	if m == nil {
		return
	}
	key := steerMailboxKey(threadID, turnID)
	m.mu.Lock()
	release := m.finishing[key]
	m.mu.Unlock()
	if release != nil {
		<-release
	}
}

// alignSteerClientUserMessageIDs keeps the client correlation id beside the
// item it belongs to. Only the first model-visible user item receives it; host
// notices appended by a router remain unassociated.
func alignSteerClientUserMessageIDs(items []any, clientID string) []string {
	out := make([]string, len(items))
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return out
	}
	for i, item := range items {
		raw, ok := item.(map[string]any)
		if !ok || !strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw["type"])), "message") || !strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw["role"])), "user") {
			continue
		}
		out[i] = clientID
		break
	}
	return out
}

// storeLocked appends the input under an already held lock and wakes watchers.
func (m *SteerMailbox) storeLocked(key string, items []any, metadata map[string]string, origin inputOrigin, clientUserMessageIDs []string) {
	if m.items == nil {
		m.items = map[string][]any{}
	}
	if len(items) > 0 {
		m.items[key] = append(m.items[key], items...)
		if m.origins == nil {
			m.origins = map[string][]inputOrigin{}
		}
		for range items {
			m.origins[key] = append(m.origins[key], origin)
		}
		if m.clientUserMessageIDs == nil {
			m.clientUserMessageIDs = map[string][]string{}
		}
		m.clientUserMessageIDs[key] = append(m.clientUserMessageIDs[key], clientUserMessageIDs...)
	}
	if len(metadata) > 0 {
		if m.metadata == nil {
			m.metadata = map[string]map[string]string{}
		}
		m.metadata[key] = metadata
	}
	// Rust InputQueue publishes the batch activity on its watch channel before a
	// waiter observes the wake (#58411); a notifying write whose batch carries
	// no classified input still reports steering (unwrap_or(Steer)).
	m.lastActivityKey = key
	m.lastActivity = steerItemsActivity(items)
	if m.lastActivity == SteerMailboxActivityNone {
		m.lastActivity = SteerMailboxActivitySteer
	}
	if m.changed != nil {
		close(m.changed)
	}
	m.changed = make(chan struct{})
}

// SteerMailboxActivity mirrors Rust InputQueueActivity: the kind of queued turn
// input that a waiter observes.
type SteerMailboxActivity int

const (
	// SteerMailboxActivityNone reports no queued input that wakes a waiter.
	SteerMailboxActivityNone SteerMailboxActivity = iota
	// SteerMailboxActivityMailbox reports queued inter-agent mail (Rust
	// TurnInput::InterAgentCommunication).
	SteerMailboxActivityMailbox
	// SteerMailboxActivitySteer reports input that steers the turn: a notifying
	// injection, a user message, or a function-call output.
	SteerMailboxActivitySteer
)

// PendingActivity mirrors Rust TurnInputQueue::pending_activity combined with
// InputQueue::subscribe_activity (#55644): steering input wins over mail, and
// passive context alone reports no activity.
func (m *SteerMailbox) PendingActivity(threadID string, turnID string) SteerMailboxActivity {
	if m == nil {
		return SteerMailboxActivityNone
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pendingActivityLocked(steerMailboxKey(threadID, turnID))
}

func (m *SteerMailbox) pendingActivityLocked(key string) SteerMailboxActivity {
	if m.pendingInjections[key] {
		return SteerMailboxActivitySteer
	}
	items := m.items[key]
	if steerItemsHaveUserInput(items) || steerItemsHaveFunctionCallOutput(items) {
		return SteerMailboxActivitySteer
	}
	if steerItemsHaveAgentMail(items) {
		return SteerMailboxActivityMailbox
	}
	return SteerMailboxActivityNone
}

// WatchActivity mirrors Rust InputQueue::subscribe_activity (#55644): it
// InputWaitOutcome mirrors Rust core::InputWaitOutcome (#58411): why a native
// or host input-activity wait finished.
type InputWaitOutcome int

const (
	// InputWaitOutcomeTimedOut reports that the deadline elapsed, the wait was
	// cancelled, or the input-activity source closed.
	InputWaitOutcomeTimedOut InputWaitOutcome = iota
	// InputWaitOutcomeMailboxActivity reports agent mail, including a typed
	// agent message from a notifying injection.
	InputWaitOutcomeMailboxActivity
	// InputWaitOutcomeSteered reports user steering or another kind of
	// notifying input.
	InputWaitOutcomeSteered
)

// SubscribeActivity mirrors Rust InputQueue::subscribe_activity (#58411): it
// subscribes to the mailbox change signal and reports the named turn's pending
// activity under the same lock, so an arrival between the check and the wait
// cannot be missed.
func (m *SteerMailbox) SubscribeActivity(threadID string, turnID string) (<-chan struct{}, SteerMailboxActivity) {
	if m == nil {
		return nil, SteerMailboxActivityNone
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changed == nil {
		m.changed = make(chan struct{})
	}
	return m.changed, m.pendingActivityLocked(steerMailboxKey(threadID, turnID))
}

// LastActivityFor reports the activity of the most recent notifying write for
// threadID (Rust InputQueue's watch value, #58411), or None when the last write
// targeted another thread.
func (m *SteerMailbox) LastActivityFor(threadID string) SteerMailboxActivity {
	if m == nil {
		return SteerMailboxActivityNone
	}
	threadID = strings.TrimSpace(threadID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if steerMailboxKeyThread(m.lastActivityKey) != threadID {
		return SteerMailboxActivityNone
	}
	return m.lastActivity
}

// WaitForInputActivity mirrors Rust thread_input::wait_for_input_activity
// (#58411): it observes input activity without consuming it, following native
// wait_agent behavior. The named turn supplies any already-buffered input;
// later activity is observed thread-wide, so ending or replacing that turn does
// not end the wait. Each call observes independently, and cancelling ctx leaves
// the queued input intact.
func (m *SteerMailbox) WaitForInputActivity(ctx context.Context, threadID string, turnID string, timeout time.Duration) InputWaitOutcome {
	if m == nil {
		return InputWaitOutcomeTimedOut
	}
	if ctx == nil {
		ctx = context.Background()
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" || ctx.Err() != nil {
		return InputWaitOutcomeTimedOut
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		changed, pending := m.SubscribeActivity(threadID, turnID)
		if outcome, ok := inputWaitOutcomeForActivity(pending); ok {
			return outcome
		}
		select {
		case <-ctx.Done():
			return InputWaitOutcomeTimedOut
		case <-timer.C:
			return InputWaitOutcomeTimedOut
		case <-changed:
		}
		if outcome, ok := inputWaitOutcomeForActivity(m.LastActivityFor(threadID)); ok {
			return outcome
		}
	}
}

// inputWaitOutcomeForActivity maps queued activity to a wait outcome, reporting
// false when no input activity is pending.
func inputWaitOutcomeForActivity(activity SteerMailboxActivity) (InputWaitOutcome, bool) {
	switch activity {
	case SteerMailboxActivityMailbox:
		return InputWaitOutcomeMailboxActivity, true
	case SteerMailboxActivitySteer:
		return InputWaitOutcomeSteered, true
	}
	return InputWaitOutcomeTimedOut, false
}

// steerItemsActivity mirrors Rust TurnInput::wait_activity: agent mail is
// mailbox activity and every other queued input steers the turn.
func steerItemsActivity(items []any) SteerMailboxActivity {
	activity := SteerMailboxActivityNone
	for _, item := range items {
		if !steerItemIsAgentMail(item) {
			return SteerMailboxActivitySteer
		}
		activity = SteerMailboxActivityMailbox
	}
	return activity
}

// WatchActivity mirrors Rust InputQueue::subscribe_activity (#55644): it
// subscribes before the first check, then cancels the signal once the turn has
// queued any activity. A waiting tool (clock.sleep) uses it to end its wait,
// unlike WatchUserInput, which only arms code-mode yielding for user messages.
func (m *SteerMailbox) WatchActivity(threadID string, turnID string, signal *tool.YieldSignal) func() {
	return m.watchActivity(threadID, turnID, signal, func(activity SteerMailboxActivity) bool {
		return activity != SteerMailboxActivityNone
	})
}

// WatchSteer mirrors Rust's Steer outcome of subscribe_activity (#55644): it
// cancels the signal only for steering input. wait_agent uses it so queued mail
// keeps its existing notification path and passive context leaves the wait
// asleep.
func (m *SteerMailbox) WatchSteer(threadID string, turnID string, signal *tool.YieldSignal) func() {
	return m.watchActivity(threadID, turnID, signal, func(activity SteerMailboxActivity) bool {
		return activity == SteerMailboxActivitySteer
	})
}

// watchActivity subscribes before the first check, so an arrival between the
// check and the wait cannot be missed, and releases the watcher on return.
func (m *SteerMailbox) watchActivity(threadID string, turnID string, signal *tool.YieldSignal, matches func(SteerMailboxActivity) bool) func() {
	if m == nil || signal == nil {
		return func() {}
	}
	key := steerMailboxKey(threadID, turnID)
	stopped := make(chan struct{})
	released := make(chan struct{})

	m.mu.Lock()
	if m.changed == nil {
		m.changed = make(chan struct{})
	}
	changed := m.changed
	pending := matches(m.pendingActivityLocked(key))
	m.mu.Unlock()
	if pending {
		signal.Cancel()
		return func() {}
	}

	go func() {
		defer close(released)
		for {
			select {
			case <-changed:
				m.mu.Lock()
				pending := matches(m.pendingActivityLocked(key))
				changed = m.changed
				m.mu.Unlock()
				if pending {
					signal.Cancel()
					return
				}
			case <-stopped:
				return
			}
		}
	}()
	return func() {
		close(stopped)
		<-released
	}
}

// WatchUserInput mirrors Rust InputQueue::watch_user_input (#48135): it
// subscribes before the first check so an arrival between the check and the wait
// cannot be missed, then cancels the signal once a queued user message is
// waiting for the turn. Other turn inputs (agent mail, message-board
// notifications) are not instant-interrupt triggers, matching Rust's
// `TurnInputQueue::has_user_input`. The returned function releases the watcher.
func (m *SteerMailbox) WatchUserInput(threadID string, turnID string, signal *tool.YieldSignal) func() {
	if m == nil || signal == nil {
		return func() {}
	}
	key := steerMailboxKey(threadID, turnID)
	stopped := make(chan struct{})
	released := make(chan struct{})

	m.mu.Lock()
	if m.changed == nil {
		m.changed = make(chan struct{})
	}
	changed := m.changed
	pending := steerItemsHaveUserInput(m.items[key])
	m.mu.Unlock()
	if pending {
		signal.Cancel()
		return func() {}
	}

	go func() {
		defer close(released)
		for {
			select {
			case <-changed:
				m.mu.Lock()
				pending := steerItemsHaveUserInput(m.items[key])
				changed = m.changed
				m.mu.Unlock()
				if pending {
					signal.Cancel()
					return
				}
			case <-stopped:
				return
			}
		}
	}()
	return func() {
		close(stopped)
		<-released
	}
}

// steerItemsHaveAgentMail reports whether the queued items carry inter-agent
// mail (Rust TurnInput::InterAgentCommunication). Go renders both agent mail and
// message-board notices as an `agent_message` input item
// (runtimeAgentCommunicationInputItem / execAgentCommunicationInputItem).
func steerItemsHaveAgentMail(items []any) bool {
	for _, item := range items {
		if steerItemIsAgentMail(item) {
			return true
		}
	}
	return false
}

func steerItemIsAgentMail(item any) bool {
	raw, ok := item.(map[string]any)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(raw["type"]))) {
	case "agent_message", "agent_message_board_notification":
		return true
	}
	return false
}

// steerItemsCarryInjection reports whether a notifying enqueue carried a
// response-item injection (Rust #55644 extends
// `TurnInput::ResponseItem` through the accepting variant). Go renders
// inter-agent mail as an `agent_message` item, which Rust models as
// `TurnInput::InterAgentCommunication` and therefore does not count.
func steerItemsCarryInjection(items []any) bool {
	for _, item := range items {
		if !steerItemIsAgentMail(item) {
			return true
		}
	}
	return false
}

// steerItemsHaveFunctionCallOutput mirrors Rust pending_activity's
// `TurnInput::FunctionCallOutput` arm: a queued function-call output steers the
// turn just like a user message.
func steerItemsHaveFunctionCallOutput(items []any) bool {
	for _, item := range items {
		raw, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw["type"])), "function_call_output") {
			return true
		}
	}
	return false
}

// steerItemsHaveUserInput mirrors Rust TurnInputQueue::has_user_input: only a
// queued user message counts, not the agent mail and notification inputs the
// shared mailbox also carries.
func steerItemsHaveUserInput(items []any) bool {
	for _, item := range items {
		raw, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw["type"])), "message") &&
			strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw["role"])), "user") {
			return true
		}
	}
	return false
}

func (m *SteerMailbox) Drain(params *SteerDrainParams) []any {
	return m.DrainWithMetadata(params).InputItems
}

// HasPending reports whether queued input is still waiting for the turn. Rust's
// post-turn compaction skips while the turn's input queue is non-empty
// (#46541); the steer mailbox is Go's queue for input that arrives mid-turn.
// Rust InputQueue::has_pending_input gates the answer on the turn's mailbox
// delivery phase, so late child mail that was deferred to the next turn does not
// keep the current turn open.
func (m *SteerMailbox) HasPending(threadID string, turnID string) bool {
	if m == nil {
		return false
	}
	key := steerMailboxKey(threadID, turnID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.phases[key] == state.MailboxNextTurn {
		return false
	}
	if len(m.items[key]) > 0 {
		return true
	}
	return len(m.metadata[key]) > 0
}

// HasPendingMailboxItems mirrors Rust
// InputQueue::has_pending_mailbox_items (#49262) for mail Go holds in the turn
// queue: inter-agent mail (agent mail and message-board notices) that arrived
// since the queue was last drained, which is the same window in which Rust's
// `mailbox_pending_mails` is non-empty (Rust drains it into the request from
// get_pending_input, Go from the loop's top-of-iteration drain).
//
// Pending *user* input does not count. In Rust a user steer is
// TurnInput::UserInput in the turn's pending input (input_queue.rs has_user_input,
// #48135), never mailbox mail, and mailbox preemption is the one path that cuts a
// response's remaining tool calls short. Go's SteerMailbox carries both kinds of
// input in one queue, so the mail-only predicate is what keeps the preemption
// boundary aligned with upstream.
func (m *SteerMailbox) HasPendingMailboxItems(threadID string, turnID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return steerItemsHaveAgentMail(m.items[steerMailboxKey(threadID, turnID)])
}

// HasPendingUserInput reports whether a queued user message is waiting for the
// turn (Rust TurnInputQueue::has_user_input, #48135).
func (m *SteerMailbox) HasPendingUserInput(threadID string, turnID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return steerItemsHaveUserInput(m.items[steerMailboxKey(threadID, turnID)])
}

// SetMailboxDeliveryPhase mirrors TurnState::set_mailbox_delivery_phase.
func (m *SteerMailbox) SetMailboxDeliveryPhase(threadID string, turnID string, phase state.MailboxDeliveryPhase) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setMailboxDeliveryPhaseLocked(steerMailboxKey(threadID, turnID), phase)
}

func (m *SteerMailbox) setMailboxDeliveryPhaseLocked(key string, phase state.MailboxDeliveryPhase) {
	if phase != state.MailboxNextTurn {
		// CurrentTurn is the default, so it is stored as absence.
		delete(m.phases, key)
		return
	}
	if m.phases == nil {
		m.phases = map[string]state.MailboxDeliveryPhase{}
	}
	m.phases[key] = phase
}

// AcceptMailboxDeliveryForCurrentTurn mirrors
// TurnState::accept_mailbox_delivery_for_current_turn: the turn accepted
// explicit same-turn work again, so queued mail may be consumed by this turn.
func (m *SteerMailbox) AcceptMailboxDeliveryForCurrentTurn(threadID string, turnID string) {
	m.SetMailboxDeliveryPhase(threadID, turnID, state.MailboxCurrentTurn)
}

// AcceptsMailboxDeliveryForCurrentTurn mirrors
// TurnState::accepts_mailbox_delivery_for_current_turn.
func (m *SteerMailbox) AcceptsMailboxDeliveryForCurrentTurn(threadID string, turnID string) bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acceptsMailboxDeliveryLocked(steerMailboxKey(threadID, turnID))
}

// acceptsMailboxDeliveryLocked is AcceptsMailboxDeliveryForCurrentTurn for
// callers that already hold the mailbox lock.
func (m *SteerMailbox) acceptsMailboxDeliveryLocked(key string) bool {
	// Rust #53452 (session/inject.rs::inject_if_running) filters on
	// `turn.finishing.is_none()` before it extends the turn's pending input, so a
	// finishing turn rejects injection even though its phase is still the current
	// turn. The phase check below is the pre-existing terminal-output gate.
	if m.finishing[key] != nil {
		return false
	}
	return m.phases[key] != state.MailboxNextTurn
}

func (m *SteerMailbox) DrainWithMetadata(params *SteerDrainParams) *SteerDrainResult {
	if m == nil || params == nil || strings.TrimSpace(params.ThreadID) == "" || strings.TrimSpace(params.TurnID) == "" {
		return &SteerDrainResult{}
	}
	key := steerMailboxKey(params.ThreadID, params.TurnID)
	m.mu.Lock()
	defer m.mu.Unlock()
	items := append([]any(nil), m.items[key]...)
	metadata := cloneStringMap(m.metadata[key])
	origin := mergeStoredOrigins(m.origins[key])
	clientIDs := append([]string(nil), m.clientUserMessageIDs[key]...)
	delete(m.items, key)
	delete(m.metadata, key)
	delete(m.origins, key)
	delete(m.clientUserMessageIDs, key)
	// Rust take_pending_input_for_turn_state replaces the whole TurnInputQueue,
	// so consuming the injection clears its pending bit.
	delete(m.pendingInjections, key)
	return &SteerDrainResult{InputItems: items, ClientMetadata: metadata, ClientUserMessageIDs: clientIDs, InputOrigin: origin}
}

func (m *SteerMailbox) Clear(params *SteerDrainParams) {
	if m == nil || params == nil || strings.TrimSpace(params.ThreadID) == "" || strings.TrimSpace(params.TurnID) == "" {
		return
	}
	key := steerMailboxKey(params.ThreadID, params.TurnID)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, key)
	delete(m.metadata, key)
	delete(m.origins, key)
	delete(m.clientUserMessageIDs, key)
	delete(m.pendingInjections, key)
}

// Extract removes and returns only the queued input items matching predicate,
// leaving every other item for the caller's normal cleanup. Rust #62348 uses
// this split while interrupting a turn: acknowledged inter-agent mail is
// recorded in history instead of being discarded with the remaining input.
func (m *SteerMailbox) Extract(threadID string, turnID string, predicate func(any) bool) []any {
	if m == nil || predicate == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil
	}
	key := steerMailboxKey(threadID, turnID)
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.items[key]
	if len(items) == 0 {
		return nil
	}
	storedOrigins := m.origins[key]
	storedClientIDs := m.clientUserMessageIDs[key]
	extracted := make([]any, 0, len(items))
	remaining := make([]any, 0, len(items))
	remainingOrigins := make([]inputOrigin, 0, len(storedOrigins))
	remainingClientIDs := make([]string, 0, len(storedClientIDs))
	for index, item := range items {
		if predicate(item) {
			extracted = append(extracted, item)
			continue
		}
		remaining = append(remaining, item)
		if index < len(storedOrigins) {
			remainingOrigins = append(remainingOrigins, storedOrigins[index])
		}
		if index < len(storedClientIDs) {
			remainingClientIDs = append(remainingClientIDs, storedClientIDs[index])
		}
	}
	if len(extracted) == 0 {
		return nil
	}
	if len(remaining) == 0 {
		delete(m.items, key)
		delete(m.origins, key)
		delete(m.clientUserMessageIDs, key)
		delete(m.pendingInjections, key)
	} else {
		m.items[key] = remaining
		if len(remainingOrigins) > 0 {
			m.origins[key] = remainingOrigins
		} else {
			delete(m.origins, key)
		}
		if len(remainingClientIDs) > 0 {
			m.clientUserMessageIDs[key] = remainingClientIDs
		} else {
			delete(m.clientUserMessageIDs, key)
		}
	}
	return extracted
}

func compactInputItems(items []any) []any {
	out := make([]any, 0, len(items))
	for i := range items {
		if items[i] != nil {
			out = append(out, items[i])
		}
	}
	return out
}

func steerMailboxKey(threadID string, turnID string) string {
	return strings.TrimSpace(threadID) + "\x00" + strings.TrimSpace(turnID)
}

// steerMailboxKeyThread extracts the thread from a mailbox queue key.
func steerMailboxKeyThread(key string) string {
	if i := strings.IndexByte(key, 0); i >= 0 {
		return key[:i]
	}
	return key
}
