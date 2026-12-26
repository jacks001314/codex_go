// Package retainedctx ports Rust's `codex-history` retained-context model: the
// bounded, host-owned evidence families (verified answers, retained user and
// assistant messages, sender deliveries) that live outside the model's
// compaction contract, together with their storage limits, checkpoint restore,
// rollback, reconciliation and legacy-recovery rules.
//
// Go's `history` package is the counterpart of Rust's `message-history` crate
// (the global history.jsonl), so this model lives in its own package.
package retainedctx

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
)

const (
	// MaxFamilyRecords is Rust's `MAX_FAMILY_RECORDS`.
	MaxFamilyRecords = 8
	// MaxRecordBytes is Rust's `MAX_RECORD_BYTES`.
	MaxRecordBytes = 16_384
	// MaxFamilyBytes is Rust's `MAX_FAMILY_BYTES`.
	MaxFamilyBytes = 65_536
)

// VerifiedQuestionAnswer is an original assistant question and host-verified
// user reply, never an inferred permission.
type VerifiedQuestionAnswer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// VerifiedAnswer is one accepted request_user_input response. Identity is local
// to the owning thread. An omitted payload records incomplete evidence rather
// than keeping a partial grant.
type VerifiedAnswer struct {
	TurnID    string                   `json:"turn_id"`
	CallID    string                   `json:"call_id"`
	Questions []VerifiedQuestionAnswer `json:"questions"`
}

// RetainedUserMessage is original conversational text retained outside model
// summarization for review. The owning family supplies the source role;
// assistant text never establishes authorization.
type RetainedUserMessage struct {
	TurnID    string          `json:"turn_id"`
	MessageID *string         `json:"message_id,omitempty"`
	Text      string          `json:"text"`
	Complete  bool            `json:"complete"`
	Origin    UserInputOrigin `json:"origin,omitempty"`
	Phase     *string         `json:"phase,omitempty"`
}

// MarshalJSON omits the ordinary-user origin, mirroring Rust's
// `skip_serializing_if = "UserInputOrigin::is_user"`.
func (m RetainedUserMessage) MarshalJSON() ([]byte, error) {
	type wire struct {
		TurnID    string          `json:"turn_id"`
		MessageID *string         `json:"message_id,omitempty"`
		Text      string          `json:"text"`
		Complete  bool            `json:"complete"`
		Origin    UserInputOrigin `json:"origin,omitempty"`
		Phase     *string         `json:"phase,omitempty"`
	}
	out := wire{
		TurnID:    m.TurnID,
		MessageID: m.MessageID,
		Text:      m.Text,
		Complete:  m.Complete,
		Phase:     m.Phase,
	}
	if !m.Origin.IsUser() {
		out.Origin = m.Origin
	}
	return marshalNoEscape(out)
}

// UnmarshalJSON treats a missing origin as ordinary input, mirroring Rust's
// defaulted `origin` field.
func (m *RetainedUserMessage) UnmarshalJSON(data []byte) error {
	type wire struct {
		TurnID    string          `json:"turn_id"`
		MessageID *string         `json:"message_id,omitempty"`
		Text      string          `json:"text"`
		Complete  bool            `json:"complete"`
		Origin    UserInputOrigin `json:"origin"`
		Phase     *string         `json:"phase,omitempty"`
	}
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	m.TurnID = decoded.TurnID
	m.MessageID = decoded.MessageID
	m.Text = decoded.Text
	m.Complete = decoded.Complete
	m.Origin = UserInputOriginUser
	if decoded.Origin != "" {
		m.Origin = decoded.Origin
	}
	m.Phase = decoded.Phase
	return nil
}

// RetainedInputSource mirrors Rust's `RetainedInputSource`: local facts use
// their acceptance counter, copied parent instructions use prefix order.
type RetainedInputSource struct {
	Inherited bool
	Order     *uint64
}

// LocalInputSource records a locally accepted input with an optional accepted
// order.
func LocalInputSource(order *uint64) RetainedInputSource {
	return RetainedInputSource{Order: order}
}

// InheritedInputSource records a copied parent instruction.
func InheritedInputSource() RetainedInputSource {
	return RetainedInputSource{Inherited: true}
}

// AcceptanceOrder returns the local acceptance counter, which parent counters
// never establish.
func (s RetainedInputSource) AcceptanceOrder() (uint64, bool) {
	if s.Inherited || s.Order == nil {
		return 0, false
	}
	return *s.Order, true
}

// GuardianRetainedOmissions records which retained-section omission notices a
// complete Guardian message delivered (Rust `GuardianRetainedOmissions`).
type GuardianRetainedOmissions struct {
	UserInstructions bool `json:"user_instructions"`
	AssistantContext bool `json:"assistant_context"`
}

// HarnessMetadata is the retained model's view of Rust's `CodexHarnessMetadata`.
// Go persists harness metadata as an untyped map, so this type carries only the
// members the retained-context model consumes.
type HarnessMetadata struct {
	// GuardianSources are the complete retained records this Guardian message
	// actually delivered (Rust `CodexHarnessMetadata::guardian_sources`). A
	// consumer deduplicates a retained source it has already received from these
	// host-observed revisions.
	GuardianSources []RetainedSource `json:"guardian_sources,omitempty"`
	// GuardianSenderSource is the complete sender snapshot a Guardian message
	// actually delivered (Rust `CodexHarnessMetadata::guardian_sender_source`).
	// It stays out of GuardianSources so older readers can skip the sender role.
	GuardianSenderSource *RetainedSource `json:"guardian_sender_source,omitempty"`
	// GuardianSourceOrderGuidance records that this complete message delivered
	// the meaning of the retained source-order labels, so a later review reuses
	// them instead of resending the guidance.
	GuardianSourceOrderGuidance bool `json:"guardian_source_order_guidance,omitempty"`
	// GuardianRetainedOmissions records the omission availability delivered by the
	// complete retained-instructions section (Rust `guardian_retained_omissions`).
	GuardianRetainedOmissions *GuardianRetainedOmissions `json:"guardian_retained_omissions,omitempty"`
	// RetainedSource is the host-observed version captured when the item was
	// recorded (Rust `CodexHarnessMetadata::retained_source`): it carries the
	// delivery proof a replay restores instead of minting a new revision.
	RetainedSource *RetainedSource `json:"retained_source,omitempty"`
	// ClientAuthored records a developer message supplied by an app-server
	// client. Rust always serializes this member, so it carries no `omitempty`.
	// New decisions use RetainAcrossWindows; this member only interprets older
	// rollouts.
	ClientAuthored bool `json:"client_authored"`
	// RetainAcrossWindows is the per-item override of the thread's context-window
	// retention policy (Rust `CodexHarnessMetadata::retain_across_windows`).
	RetainAcrossWindows *bool `json:"retain_across_windows,omitempty"`
	// RetainInChildren overrides inheritance by spawned agents, including
	// full-history forks (Rust `CodexHarnessMetadata::retain_in_children`). An
	// older rollout that only pinned retain_across_windows inherits too.
	RetainInChildren *bool `json:"retain_in_children,omitempty"`
	// HistoryTruncationTokenLimit is the originating history budget in tokens,
	// reused when replaying persisted history. Rust renames it on the wire.
	HistoryTruncationTokenLimit *uint64 `json:"fallback_token_limit_override,omitempty"`
	// DeliveredAssistantMessage is the bounded assistant text a successful
	// messaging tool result confirmed, captured after input hooks (Rust
	// `CodexHarnessMetadata::delivered_assistant_message`). The host retains it as
	// an assistant message at the originating call's position.
	DeliveredAssistantMessage *string `json:"delivered_assistant_message,omitempty"`
	// DeliveredAssistantMessageIncomplete records that the confirmed delivery
	// exceeded the configured record limit and was omitted (Rust #62828).
	DeliveredAssistantMessageIncomplete bool `json:"delivered_assistant_message_incomplete,omitempty"`
	// HarnessAuthoredConfiguration marks a response-configuration update created
	// by the Codex harness itself rather than a client.
	HarnessAuthoredConfiguration bool `json:"harness_authored_configuration,omitempty"`
	// CompactionModelHash is the producer compatibility hash of an opaque
	// compaction item, never the currently selected model.
	CompactionModelHash *string `json:"compaction_model_hash,omitempty"`
	UserInputOrder      *uint64 `json:"user_input_order,omitempty"`
	// CompactionOutput marks output generated for compaction, which is not an
	// original user-visible assistant message.
	CompactionOutput bool `json:"compaction_output,omitempty"`
	// InheritedUserMessage marks copied parent user/assistant context, which must
	// not become child-local authorization.
	InheritedUserMessage bool                `json:"inherited_user_message,omitempty"`
	SenderUserMessages   *SenderUserMessages `json:"sender_user_messages,omitempty"`
}

// GuardianDeliverySources returns every retained source this Guardian message
// actually delivered, including the saved sender snapshot
// (Rust `CodexHarnessMetadata::guardian_delivery_sources`).
func (m *HarnessMetadata) GuardianDeliverySources() []RetainedSource {
	if m == nil {
		return nil
	}
	sources := make([]RetainedSource, 0, len(m.GuardianSources)+1)
	sources = append(sources, m.GuardianSources...)
	if m.GuardianSenderSource != nil {
		sources = append(sources, *m.GuardianSenderSource)
	}
	return sources
}

// ConfirmedDelivery mirrors `CodexHarnessMetadata::confirmed_delivery`: an
// omitted delivery reports incomplete with no text; otherwise the captured text
// is complete exactly when it is non-empty. ok is false when this item recorded
// no confirmed delivery at all.
func (m *HarnessMetadata) ConfirmedDelivery() (text string, incomplete bool, ok bool) {
	if m == nil {
		return "", false, false
	}
	if m.DeliveredAssistantMessageIncomplete {
		return "", true, true
	}
	if m.DeliveredAssistantMessage == nil {
		return "", false, false
	}
	return *m.DeliveredAssistantMessage, *m.DeliveredAssistantMessage == "", true
}

// MarkRetainedSourcesIncomplete mirrors
// `CodexHarnessMetadata::mark_retained_sources_incomplete`: a shortened message
// no longer proves delivery of a complete original, so every retained source it
// carried loses its delivery proof and the ordering guidance stops counting as
// delivered.
func (m *HarnessMetadata) MarkRetainedSourcesIncomplete() {
	if m == nil {
		return
	}
	m.GuardianSourceOrderGuidance = false
	m.GuardianRetainedOmissions = nil
	m.GuardianSenderSource = nil
	if m.RetainedSource != nil {
		m.RetainedSource.Complete = false
	}
	for i := range m.GuardianSources {
		m.GuardianSources[i].Complete = false
	}
}

// RetainedInputSourceFromMetadata mirrors
// `impl From<Option<&CodexHarnessMetadata>> for RetainedInputSource`.
func RetainedInputSourceFromMetadata(metadata *HarnessMetadata) RetainedInputSource {
	if metadata != nil && metadata.InheritedUserMessage {
		return InheritedInputSource()
	}
	var order *uint64
	if metadata != nil {
		order = metadata.UserInputOrder
	}
	return LocalInputSource(order)
}

// RetainedContextOrder is inherited prefix order or the owning thread's local
// acceptance order. The counters have separate scopes and must not be compared
// without their origin.
type RetainedContextOrder struct {
	Inherited bool
	Order     uint64
}

// Less orders inherited prefixes before local acceptance order.
func (o RetainedContextOrder) Less(other RetainedContextOrder) bool {
	if o.Inherited != other.Inherited {
		return o.Inherited
	}
	return o.Order < other.Order
}

// RetainedContextEntry is a borrowed view of host evidence across the retained
// families. Exactly one field is set.
type RetainedContextEntry struct {
	UserMessage      *RetainedUserMessage
	AssistantMessage *RetainedUserMessage
	VerifiedAnswer   *VerifiedAnswer
}

// OrderedEntry pairs retained evidence with its persisted order.
type OrderedEntry struct {
	Order RetainedContextOrder
	Entry RetainedContextEntry
}

// RetainedContextEvent is a sparse, model-invisible update. Only the host may
// produce these records.
type RetainedContextEvent struct {
	Answer VerifiedAnswer
	// AcceptanceOrder is absent in legacy events, which retain their recorded
	// ordering.
	AcceptanceOrder *uint64
}

// MarshalJSON emits Rust's internally tagged `verified_answer` payload.
func (e RetainedContextEvent) MarshalJSON() ([]byte, error) {
	type wire struct {
		Type            string                   `json:"type"`
		TurnID          string                   `json:"turn_id"`
		CallID          string                   `json:"call_id"`
		Questions       []VerifiedQuestionAnswer `json:"questions"`
		AcceptanceOrder *uint64                  `json:"acceptance_order,omitempty"`
	}
	questions := e.Answer.Questions
	if questions == nil {
		questions = []VerifiedQuestionAnswer{}
	}
	return marshalNoEscape(wire{
		Type:            "verified_answer",
		TurnID:          e.Answer.TurnID,
		CallID:          e.Answer.CallID,
		Questions:       questions,
		AcceptanceOrder: e.AcceptanceOrder,
	})
}

// UnmarshalJSON requires an event of the known `verified_answer` variant.
func (e *RetainedContextEvent) UnmarshalJSON(data []byte) error {
	type wire struct {
		Type            string                   `json:"type"`
		TurnID          string                   `json:"turn_id"`
		CallID          string                   `json:"call_id"`
		Questions       []VerifiedQuestionAnswer `json:"questions"`
		AcceptanceOrder *uint64                  `json:"acceptance_order"`
	}
	var decoded wire
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	e.Answer = VerifiedAnswer{TurnID: decoded.TurnID, CallID: decoded.CallID, Questions: decoded.Questions}
	if e.Answer.Questions == nil {
		e.Answer.Questions = []VerifiedQuestionAnswer{}
	}
	e.AcceptanceOrder = decoded.AcceptanceOrder
	return nil
}

// Bound bounds a persisted event before it enters the rollout or the live
// snapshot.
func (e *RetainedContextEvent) Bound() {
	if e == nil {
		return
	}
	if recordBytes(e.Answer) <= MaxRecordBytes {
		return
	}
	e.Answer.Questions = nil
	// IDs are correlation metadata, not model-visible authorization text.
	e.Answer.TurnID = truncateToBoundary(e.Answer.TurnID, 1_024)
	e.Answer.CallID = truncateToBoundary(e.Answer.CallID, 1_024)
}

// bound bounds one retained record by clearing its text when the serialized
// record or its text exceeds the per-record budget.
func (m *RetainedUserMessage) bound(maxRecordBytes int) {
	if len(m.Text) <= maxRecordBytes && recordBytes(*m) <= maxRecordBytes {
		return
	}
	m.Text = ""
	m.Complete = false
	m.TurnID = truncateToBoundary(m.TurnID, 1_024)
	if m.MessageID != nil {
		truncated := truncateToBoundary(*m.MessageID, 1_024)
		m.MessageID = &truncated
	}
}

// RecordBytes reports the wire size of one retained record.
func RecordBytes(value any) int {
	return recordBytes(value)
}

func recordBytes(value any) int {
	encoded, err := marshalNoEscape(value)
	if err != nil {
		return MaxRecordBytes + 1
	}
	return len(encoded)
}

// orderedUserMessage is one retained user or assistant record with its order.
type orderedUserMessage struct {
	Value     RetainedUserMessage
	Revision  *ResponseItemID
	Inherited bool
	Order     uint64
}

func (e *orderedUserMessage) key() RetainedContextOrder {
	if e.Inherited {
		return RetainedContextOrder{Inherited: true, Order: e.Order}
	}
	return RetainedContextOrder{Order: e.Order}
}

// MarshalJSON flattens the record, mirroring serde's `#[serde(flatten)]`.
func (e orderedUserMessage) MarshalJSON() ([]byte, error) {
	return marshalOrdered(e.Value, e.Revision, e.Inherited, e.Order)
}

// UnmarshalJSON splits the flattened record back into its order and value.
func (e *orderedUserMessage) UnmarshalJSON(data []byte) error {
	revision, inherited, order, err := unmarshalOrdered(data, &e.Value)
	if err != nil {
		return err
	}
	e.Revision = revision
	e.Inherited = inherited
	e.Order = order
	return nil
}

// orderedVerifiedAnswer is one retained verified answer with its order.
type orderedVerifiedAnswer struct {
	Value     VerifiedAnswer
	Revision  *ResponseItemID
	Inherited bool
	Order     uint64
}

func (e *orderedVerifiedAnswer) key() RetainedContextOrder {
	if e.Inherited {
		return RetainedContextOrder{Inherited: true, Order: e.Order}
	}
	return RetainedContextOrder{Order: e.Order}
}

// MarshalJSON flattens the answer, mirroring serde's `#[serde(flatten)]`.
func (e orderedVerifiedAnswer) MarshalJSON() ([]byte, error) {
	return marshalOrdered(e.Value, e.Revision, e.Inherited, e.Order)
}

// UnmarshalJSON splits the flattened answer back into its order and value.
func (e *orderedVerifiedAnswer) UnmarshalJSON(data []byte) error {
	revision, inherited, order, err := unmarshalOrdered(data, &e.Value)
	if err != nil {
		return err
	}
	e.Revision = revision
	e.Inherited = inherited
	e.Order = order
	return nil
}

// orderedSenderUserMessages is one retained sender delivery with its order.
type orderedSenderUserMessages struct {
	Value     SenderUserMessages
	Revision  *ResponseItemID
	Inherited bool
	Order     uint64
}

func (e *orderedSenderUserMessages) key() RetainedContextOrder {
	if e.Inherited {
		return RetainedContextOrder{Inherited: true, Order: e.Order}
	}
	return RetainedContextOrder{Order: e.Order}
}

// MarshalJSON flattens the delivery, mirroring serde's `#[serde(flatten)]`.
func (e orderedSenderUserMessages) MarshalJSON() ([]byte, error) {
	return marshalOrdered(e.Value, e.Revision, e.Inherited, e.Order)
}

// UnmarshalJSON splits the flattened delivery back into its order and value.
func (e *orderedSenderUserMessages) UnmarshalJSON(data []byte) error {
	revision, inherited, order, err := unmarshalOrdered(data, &e.Value)
	if err != nil {
		return err
	}
	e.Revision = revision
	e.Inherited = inherited
	e.Order = order
	return nil
}

// RetainedContext is a bounded snapshot of retained families, persisted with the
// parent compaction checkpoint. Facts live until their instruction boundary is
// rolled back; compaction does not expire them. The families are unexported, as
// in Rust, so only the retained model's own admission rules can mutate them.
type RetainedContext struct {
	verifiedAnswers             []orderedVerifiedAnswer
	verifiedAnswersIncomplete   bool
	userMessages                []orderedUserMessage
	userMessagesIncomplete      bool
	assistantMessages           []orderedUserMessage
	assistantMessagesIncomplete bool
	nextOrder                   uint64
	senderDeliveries            []orderedSenderUserMessages
	// messageRetention is the recorder policy owning this history. nil keeps
	// the fixed record and family limits.
	messageRetention *MessageRetention
	// pendingAssistantOrders reserves an assistant message's acceptance order
	// when its source stream starts (#47584), before the completed message is
	// recorded. The reservation is consumed by the matching record.
	pendingAssistantOrders map[string]uint64
}

// MarshalJSON keeps empty families as `[]` and always emits `next_order`.
func (c RetainedContext) MarshalJSON() ([]byte, error) {
	answers, err := marshalList(c.verifiedAnswers)
	if err != nil {
		return nil, err
	}
	users, err := marshalList(c.userMessages)
	if err != nil {
		return nil, err
	}
	assistants, err := marshalList(c.assistantMessages)
	if err != nil {
		return nil, err
	}
	fields := map[string]any{
		"verified_answers":              answers,
		"incomplete":                    c.verifiedAnswersIncomplete,
		"user_messages":                 users,
		"user_messages_incomplete":      c.userMessagesIncomplete,
		"assistant_messages":            assistants,
		"assistant_messages_incomplete": c.assistantMessagesIncomplete,
		"next_order":                    c.nextOrder,
	}
	if len(c.senderDeliveries) > 0 {
		deliveries, err := marshalList(c.senderDeliveries)
		if err != nil {
			return nil, err
		}
		fields["sender_deliveries"] = deliveries
	}
	if c.messageRetention != nil {
		fields["message_retention"] = c.messageRetention
	}
	return marshalNoEscape(fields)
}

// UnmarshalJSON mirrors Rust's field defaults, including the legacy rule that a
// checkpoint without retained user restrictions is incomplete.
func (c *RetainedContext) UnmarshalJSON(data []byte) error {
	var wire struct {
		VerifiedAnswers             []orderedVerifiedAnswer     `json:"verified_answers"`
		VerifiedAnswersIncomplete   bool                        `json:"incomplete"`
		UserMessages                []orderedUserMessage        `json:"user_messages"`
		UserMessagesIncomplete      *bool                       `json:"user_messages_incomplete"`
		AssistantMessages           []orderedUserMessage        `json:"assistant_messages"`
		AssistantMessagesIncomplete bool                        `json:"assistant_messages_incomplete"`
		NextOrder                   uint64                      `json:"next_order"`
		SenderDeliveries            []orderedSenderUserMessages `json:"sender_deliveries"`
		MessageRetention            *MessageRetention           `json:"message_retention"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	c.verifiedAnswers = wire.VerifiedAnswers
	c.verifiedAnswersIncomplete = wire.VerifiedAnswersIncomplete
	c.userMessages = wire.UserMessages
	c.userMessagesIncomplete = true
	if wire.UserMessagesIncomplete != nil {
		c.userMessagesIncomplete = *wire.UserMessagesIncomplete
	}
	c.assistantMessages = wire.AssistantMessages
	c.assistantMessagesIncomplete = wire.AssistantMessagesIncomplete
	c.nextOrder = wire.NextOrder
	c.senderDeliveries = wire.SenderDeliveries
	c.messageRetention = wire.MessageRetention.Clone()
	return nil
}

// Clone returns a deep copy of the retained snapshot.
func (c *RetainedContext) Clone() *RetainedContext {
	if c == nil {
		return nil
	}
	cloned := *c
	cloned.verifiedAnswers = append([]orderedVerifiedAnswer(nil), c.verifiedAnswers...)
	for i := range cloned.verifiedAnswers {
		cloned.verifiedAnswers[i].Value.Questions = append(
			[]VerifiedQuestionAnswer(nil), c.verifiedAnswers[i].Value.Questions...)
		if revision := cloned.verifiedAnswers[i].Revision; revision != nil {
			value := *revision
			cloned.verifiedAnswers[i].Revision = &value
		}
	}
	cloned.userMessages = cloneOrderedUserMessages(c.userMessages)
	cloned.assistantMessages = cloneOrderedUserMessages(c.assistantMessages)
	cloned.senderDeliveries = append([]orderedSenderUserMessages(nil), c.senderDeliveries...)
	for i := range cloned.senderDeliveries {
		if revision := cloned.senderDeliveries[i].Revision; revision != nil {
			value := *revision
			cloned.senderDeliveries[i].Revision = &value
		}
	}
	cloned.messageRetention = c.messageRetention.Clone()
	if len(c.pendingAssistantOrders) > 0 {
		cloned.pendingAssistantOrders = make(map[string]uint64, len(c.pendingAssistantOrders))
		for messageID, order := range c.pendingAssistantOrders {
			cloned.pendingAssistantOrders[messageID] = order
		}
	}
	return &cloned
}

func cloneOrderedUserMessages(items []orderedUserMessage) []orderedUserMessage {
	cloned := append([]orderedUserMessage(nil), items...)
	for i := range cloned {
		if cloned[i].Value.MessageID != nil {
			value := *cloned[i].Value.MessageID
			cloned[i].Value.MessageID = &value
		}
		if cloned[i].Value.Phase != nil {
			value := *cloned[i].Value.Phase
			cloned[i].Value.Phase = &value
		}
		if cloned[i].Revision != nil {
			value := *cloned[i].Revision
			cloned[i].Revision = &value
		}
	}
	return cloned
}

func boundFamily[T any](items *[]T, key func(*T) RetainedContextOrder, incomplete *bool) {
	boundFamilyWithLimit(items, key, incomplete, MaxFamilyRecords, MaxFamilyBytes)
}

func boundFamilyWithLimit[T any](items *[]T, key func(*T) RetainedContextOrder, incomplete *bool, maxRecords int, maxBytes int) {
	// Queued instructions can be recorded after later-accepted answers. Evict by
	// acceptance order, not by the order in which persistence happened to finish.
	sort.SliceStable(*items, func(i, j int) bool {
		return key(&(*items)[i]).Less(key(&(*items)[j]))
	})
	for len(*items) > maxRecords || familyBytes(*items) > maxBytes {
		*items = (*items)[1:]
		*incomplete = true
	}
}

// WithRetention installs the recorder policy that owns this history.
func (c *RetainedContext) WithRetention(retention *MessageRetention) *RetainedContext {
	if c != nil {
		c.messageRetention = retention.Clone()
	}
	return c
}

// MessageRetentionPolicy returns the recorder policy, if any.
func (c *RetainedContext) MessageRetentionPolicy() *MessageRetention {
	if c == nil {
		return nil
	}
	return c.messageRetention.Clone()
}

// RetainsOriginalAssistantMessages reports whether an Elastic entry limit lets
// this recorder admit whole assistant messages (Rust #62828).
func (c *RetainedContext) RetainsOriginalAssistantMessages() bool {
	return c != nil && c.messageRetention != nil
}

// RetainsOriginalUserMessages reports whether user instructions have a
// configured Elastic entry limit.
func (c *RetainedContext) RetainsOriginalUserMessages() bool {
	return c != nil && c.messageRetention != nil && c.messageRetention.UserRecordBytes != nil
}

// ElasticAssistantRecordBytes returns the configured per-record limit, if any.
func (c *RetainedContext) ElasticAssistantRecordBytes() (int, bool) {
	if c == nil || c.messageRetention == nil || c.messageRetention.AssistantRecordBytes == nil {
		return 0, false
	}
	return *c.messageRetention.AssistantRecordBytes, true
}

// AssistantRecordBytes returns the effective assistant record limit.
func (c *RetainedContext) AssistantRecordBytes() int {
	if limit, ok := c.ElasticAssistantRecordBytes(); ok {
		return limit
	}
	return MaxRecordBytes
}

// UserRecordBytes returns the effective user instruction record limit.
func (c *RetainedContext) UserRecordBytes() int {
	if c != nil && c.messageRetention != nil && c.messageRetention.UserRecordBytes != nil {
		return *c.messageRetention.UserRecordBytes
	}
	return MaxRecordBytes
}

// boundAssistantFamily applies the assistant family budget; a recorder with an
// Elastic entry limit keeps every admitted record and is bounded by bytes only.
func (c *RetainedContext) boundAssistantFamily() {
	maxRecords := MaxFamilyRecords
	if c.RetainsOriginalAssistantMessages() {
		maxRecords = int(^uint(0) >> 1)
	}
	boundFamilyWithLimit(&c.assistantMessages, func(item *orderedUserMessage) RetainedContextOrder {
		return item.key()
	}, &c.assistantMessagesIncomplete, maxRecords, MaxFamilyBytes)
}

// boundUserFamily applies the user instruction family budget.
func (c *RetainedContext) boundUserFamily() {
	maxRecords := MaxFamilyRecords
	if c.RetainsOriginalUserMessages() {
		maxRecords = int(^uint(0) >> 1)
	}
	boundFamilyWithLimit(&c.userMessages, func(item *orderedUserMessage) RetainedContextOrder {
		return item.key()
	}, &c.userMessagesIncomplete, maxRecords, MaxFamilyBytes)
}

// EmptyWithSameLimits clears retained evidence while keeping the recorder policy.
func (c *RetainedContext) EmptyWithSameLimits() *RetainedContext {
	if c == nil {
		return &RetainedContext{}
	}
	return (&RetainedContext{}).WithRetention(c.messageRetention)
}

// FixedMessageView projects the message families for consumers using the Fixed
// retention window (Rust #62828): eight records, the fixed record limit, and no
// Elastic per-record policy. It returns the receiver when nothing changes.
func (c *RetainedContext) FixedMessageView() *RetainedContext {
	if c == nil {
		return nil
	}
	if len(c.assistantMessages) <= MaxFamilyRecords && len(c.userMessages) <= MaxFamilyRecords &&
		c.AssistantRecordBytes() <= MaxRecordBytes && c.UserRecordBytes() <= MaxRecordBytes {
		return c
	}
	view := c.Clone()
	view.messageRetention = nil
	for i := range view.assistantMessages {
		view.assistantMessages[i].Value.bound(MaxRecordBytes)
	}
	for i := range view.userMessages {
		view.userMessages[i].Value.bound(MaxRecordBytes)
	}
	view.boundAssistantFamily()
	view.boundUserFamily()
	return view
}

func familyBytes[T any](items []T) int {
	encoded, err := marshalNoEscape(items)
	if err != nil {
		return MaxFamilyBytes + 1
	}
	return len(encoded)
}

// HasOmittedAssistantMessages reports observed storage loss or a retained
// assistant message that cannot be delivered whole. False does not establish
// complete capture coverage for legacy history.
func (c *RetainedContext) HasOmittedAssistantMessages() bool {
	if c.assistantMessagesIncomplete {
		return true
	}
	for i := range c.assistantMessages {
		if !c.assistantMessages[i].Value.Complete {
			return true
		}
	}
	return false
}

func (c *RetainedContext) nextInheritedOrder() uint64 {
	var next uint64
	for i := range c.userMessages {
		entry := &c.userMessages[i]
		if entry.Inherited && entry.Order+1 > next {
			next = entry.Order + 1
		}
	}
	for i := range c.assistantMessages {
		entry := &c.assistantMessages[i]
		if entry.Inherited && entry.Order+1 > next {
			next = entry.Order + 1
		}
	}
	return next
}

// SenderUserMessages returns the context for the latest delivery still present
// in this task's retained history.
func (c *RetainedContext) SenderUserMessages() *SenderUserMessages {
	if len(c.senderDeliveries) == 0 {
		return nil
	}
	return &c.senderDeliveries[len(c.senderDeliveries)-1].Value
}

// RecordSenderUserMessages retains host metadata with the delivery's acceptance
// order, including during replay.
func (c *RetainedContext) RecordSenderUserMessages(metadata *HarnessMetadata) bool {
	if metadata == nil || metadata.SenderUserMessages == nil {
		return false
	}
	messages := metadata.SenderUserMessages
	for i := range c.senderDeliveries {
		if c.senderDeliveries[i].Value.ReceiverMessageID == messages.ReceiverMessageID {
			return false
		}
	}
	bound := cloneSenderUserMessages(messages)
	bound.Bound()
	order := c.recordOrder(metadata.UserInputOrder)
	c.senderDeliveries = append(c.senderDeliveries, orderedSenderUserMessages{
		Value: *bound,
		Order: order,
	})
	var throwaway bool
	boundFamily(&c.senderDeliveries, func(entry *orderedSenderUserMessages) RetainedContextOrder {
		return entry.key()
	}, &throwaway)
	return true
}

// ReserveOrder reserves order without retaining pending input that hooks may
// reject or cancel.
func (c *RetainedContext) ReserveOrder() uint64 {
	order := c.nextOrder
	c.nextOrder = saturatingAdd(c.nextOrder, 1)
	return order
}

// ReserveAssistantMessageOrder reserves one source message's order once, so a
// user reply accepted before the streamed message completes keeps the
// question-before-reply ordering (#47584).
func (c *RetainedContext) ReserveAssistantMessageOrder(messageID string) uint64 {
	if c == nil {
		return 0
	}
	messageID = strings.TrimSpace(messageID)
	if messageID != "" {
		if order, ok := c.pendingAssistantOrders[messageID]; ok {
			return order
		}
	}
	order := c.ReserveOrder()
	if messageID != "" {
		if c.pendingAssistantOrders == nil {
			c.pendingAssistantOrders = map[string]uint64{}
		}
		c.pendingAssistantOrders[messageID] = order
	}
	return order
}

// TakePendingAssistantMessageOrder consumes a reservation for a completed
// assistant message.
func (c *RetainedContext) TakePendingAssistantMessageOrder(messageID string) (uint64, bool) {
	if c == nil {
		return 0, false
	}
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return 0, false
	}
	order, ok := c.pendingAssistantOrders[messageID]
	if ok {
		delete(c.pendingAssistantOrders, messageID)
	}
	return order, ok
}

func (c *RetainedContext) recordOrder(acceptanceOrder *uint64) uint64 {
	order := c.nextOrder
	if acceptanceOrder != nil {
		order = *acceptanceOrder
	}
	if next := saturatingAdd(order, 1); next > c.nextOrder {
		c.nextOrder = next
	}
	return order
}

// VerifiedAnswers returns retained verified answers in their stored order.
func (c *RetainedContext) VerifiedAnswers() []*VerifiedAnswer {
	out := make([]*VerifiedAnswer, 0, len(c.verifiedAnswers))
	for i := range c.verifiedAnswers {
		out = append(out, &c.verifiedAnswers[i].Value)
	}
	return out
}

// VerifiedAnswersComplete reports whether every retained answer still carries
// its full question set.
func (c *RetainedContext) VerifiedAnswersComplete() bool {
	if c.verifiedAnswersIncomplete {
		return false
	}
	for i := range c.verifiedAnswers {
		if len(c.verifiedAnswers[i].Value.Questions) == 0 {
			return false
		}
	}
	return true
}

// UserMessagesComplete reports whether retained user instructions are complete.
func (c *RetainedContext) UserMessagesComplete() bool {
	if c.HasMissingUserMessages() {
		return false
	}
	for i := range c.userMessages {
		if !c.userMessages[i].Value.Complete {
			return false
		}
	}
	return true
}

// HasMissingUserMessages reports whether instruction records were lost or
// omitted by legacy capture. Bounded excerpts keep their source record and do
// not set this marker.
func (c *RetainedContext) HasMissingUserMessages() bool {
	return c.userMessagesIncomplete
}

// MarkUserMessagesIncomplete records that a skipped instruction leaves a gap
// later checkpoints must preserve.
func (c *RetainedContext) MarkUserMessagesIncomplete() {
	c.userMessagesIncomplete = true
}

// HasInheritedUserMessages reports whether a root checkpoint already contains
// its adopted instruction prefix.
func (c *RetainedContext) HasInheritedUserMessages() bool {
	for i := range c.userMessages {
		if c.userMessages[i].Inherited {
			return true
		}
	}
	return false
}

// OrderedEntries returns retained evidence with its origin and persisted order
// across all families.
func (c *RetainedContext) OrderedEntries() []OrderedEntry {
	entries := make([]OrderedEntry, 0, len(c.verifiedAnswers)+len(c.userMessages)+len(c.assistantMessages))
	for i := range c.verifiedAnswers {
		entries = append(entries, OrderedEntry{
			Order: c.verifiedAnswers[i].key(),
			Entry: RetainedContextEntry{VerifiedAnswer: &c.verifiedAnswers[i].Value},
		})
	}
	for i := range c.userMessages {
		entries = append(entries, OrderedEntry{
			Order: c.userMessages[i].key(),
			Entry: RetainedContextEntry{UserMessage: &c.userMessages[i].Value},
		})
	}
	for i := range c.assistantMessages {
		entries = append(entries, OrderedEntry{
			Order: c.assistantMessages[i].key(),
			Entry: RetainedContextEntry{AssistantMessage: &c.assistantMessages[i].Value},
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].Order.Less(entries[j].Order)
	})
	return entries
}

func saturatingAdd(value uint64, delta uint64) uint64 {
	if value > ^uint64(0)-delta {
		return ^uint64(0)
	}
	return value + delta
}

func messageIDsEqual(left *string, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func userMessagesEqual(left RetainedUserMessage, right RetainedUserMessage) bool {
	return reflect.DeepEqual(left, right)
}
