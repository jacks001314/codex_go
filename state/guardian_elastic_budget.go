package state

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// GuardianElasticSection names one optional allocation group (Rust #58123).
// Groups are independent of prompt placement: the transcript has separate
// message and tool groups even though they share one section. Required
// evidence, including the reviewed action and manual approvals, bypasses these
// limits.
type GuardianElasticSection string

const (
	GuardianElasticSectionTranscriptMessages GuardianElasticSection = "transcript_messages"
	GuardianElasticSectionTranscriptTools    GuardianElasticSection = "transcript_tools"
	// GuardianElasticSectionTranscriptSelectedExecResults isolates the Code Mode
	// exec outputs the host selected by nested tool name so they receive their
	// own reservation and entry cap (Rust #60914). Omitted, it reserves zero.
	GuardianElasticSectionTranscriptSelectedExecResults GuardianElasticSection = "transcript_selected_exec_results"
	// GuardianElasticSectionTranscriptAudio isolates completed speech from user
	// recordings and tool results when a reviewer configures it (Rust #63368).
	// Omitted, user audio uses the message group and tool audio the tool group,
	// and the group reserves zero.
	GuardianElasticSectionTranscriptAudio GuardianElasticSection = "transcript_audio"
	// Round 1017 (#58388) renamed the remaining groups for the source section
	// that owns their evidence.
	GuardianElasticSectionRootConversationMessages GuardianElasticSection = "root_conversation_messages"
	GuardianElasticSectionRetainedUserInstructions GuardianElasticSection = "retained_user_instructions"
	GuardianElasticSectionTrustedUserAnswers       GuardianElasticSection = "trusted_user_answers"
	GuardianElasticSectionSenderUserMessages       GuardianElasticSection = "sender_user_messages"
	GuardianElasticSectionPlannedAction            GuardianElasticSection = "planned_action"
	GuardianElasticSectionPreviousReviews          GuardianElasticSection = "previous_reviews"
	GuardianElasticSectionTrustedTools             GuardianElasticSection = "trusted_tools"
	GuardianElasticSectionTrustedSkills            GuardianElasticSection = "trusted_skills"
	GuardianElasticSectionTranscriptImages         GuardianElasticSection = "transcript_images"
	GuardianElasticSectionNodeReplEvidence         GuardianElasticSection = "node_repl_evidence"
	GuardianElasticSectionPermissionContext        GuardianElasticSection = "permission_context"

	// Deprecated: pre-#58388 serialized names, retained as aliases so existing
	// configuration keeps decoding into the renamed groups.
	GuardianElasticSectionRootMessages         = GuardianElasticSectionRootConversationMessages
	GuardianElasticSectionRetainedInstructions = GuardianElasticSectionRetainedUserInstructions
	GuardianElasticSectionUserAnswers          = GuardianElasticSectionTrustedUserAnswers
	GuardianElasticSectionSenderMessages       = GuardianElasticSectionSenderUserMessages
	GuardianElasticSectionToolDescriptions     = GuardianElasticSectionPlannedAction
	GuardianElasticSectionImages               = GuardianElasticSectionTranscriptImages
	GuardianElasticSectionReplEvidence         = GuardianElasticSectionNodeReplEvidence
)

// guardianElasticSections is derived from guardianElasticSectionOrder so every
// group is known exactly once, in Rust ElasticSection::ALL order.
var guardianElasticSections = func() map[GuardianElasticSection]bool {
	sections := make(map[GuardianElasticSection]bool, len(guardianElasticSectionOrder))
	for _, section := range guardianElasticSectionOrder {
		sections[section] = true
	}
	return sections
}()

// ParseGuardianElasticSection decodes a canonical or legacy section name.
func ParseGuardianElasticSection(value string) (GuardianElasticSection, error) {
	section := GuardianElasticSection(value)
	if canonical, ok := guardianElasticSectionAliases[value]; ok {
		section = canonical
	}
	if !guardianElasticSections[section] {
		return "", fmt.Errorf("unknown elastic section %q", value)
	}
	return section, nil
}

var guardianElasticSectionAliases = map[string]GuardianElasticSection{
	"root_messages":                    GuardianElasticSectionRootConversationMessages,
	"retained_instructions":            GuardianElasticSectionRetainedUserInstructions,
	"user_answers":                     GuardianElasticSectionTrustedUserAnswers,
	"sender_messages":                  GuardianElasticSectionSenderUserMessages,
	"tool_descriptions":                GuardianElasticSectionPlannedAction,
	"planned_action_tool_descriptions": GuardianElasticSectionPlannedAction,
	"images":                           GuardianElasticSectionTranscriptImages,
	"repl_evidence":                    GuardianElasticSectionNodeReplEvidence,
}

// GuardianElasticLimitsError reports an invalid elastic section policy.
type GuardianElasticLimitsError string

func (e GuardianElasticLimitsError) Error() string { return string(e) }

const (
	GuardianElasticLimitsZeroTokens          GuardianElasticLimitsError = "elastic section token limits must be greater than zero"
	GuardianElasticLimitsEntryExceedsMinimum GuardianElasticLimitsError = "min_total_section_tokens must be at least max_section_entry_tokens"
	GuardianElasticLimitsMaximumBelowMinimum GuardianElasticLimitsError = "max_total_section_tokens must be at least min_total_section_tokens"
)

// GuardianElasticSectionLimits is the demand-capped minimum allocation and
// per-entry text allowance for one optional evidence group. Constructing or
// decoding an invalid policy is rejected, so invalid limits cannot enter
// preparation.
type GuardianElasticSectionLimits struct {
	MinTotalSectionTokens int
	MaxSectionEntryTokens int
	// MaxTotalSectionTokens caps this section's allocation. Nil leaves the
	// request budget as the upper bound (Rust #59011).
	MaxTotalSectionTokens *int
}

// NewGuardianElasticSectionLimits validates one limits pair. A section must
// reserve room for at least one capped entry; that entry may span several
// bounded text parts at delivery, so the entry cap is not limited by the part
// size (Rust #65071).
func NewGuardianElasticSectionLimits(minTotalSectionTokens int, maxSectionEntryTokens int) (GuardianElasticSectionLimits, error) {
	if minTotalSectionTokens <= 0 || maxSectionEntryTokens <= 0 {
		return GuardianElasticSectionLimits{}, GuardianElasticLimitsZeroTokens
	}
	if maxSectionEntryTokens > minTotalSectionTokens {
		return GuardianElasticSectionLimits{}, GuardianElasticLimitsEntryExceedsMinimum
	}
	return GuardianElasticSectionLimits{
		MinTotalSectionTokens: minTotalSectionTokens,
		MaxSectionEntryTokens: maxSectionEntryTokens,
	}, nil
}

// WithMaxTotalSectionTokens sets the section allocation ceiling.
func (l GuardianElasticSectionLimits) WithMaxTotalSectionTokens(maximum int) (GuardianElasticSectionLimits, error) {
	if maximum < l.MinTotalSectionTokens {
		return GuardianElasticSectionLimits{}, GuardianElasticLimitsMaximumBelowMinimum
	}
	value := maximum
	l.MaxTotalSectionTokens = &value
	return l, nil
}

// MarshalJSON emits the wire field names shared with Rust's config.
func (l GuardianElasticSectionLimits) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		MinTotalSectionTokens int  `json:"min_total_section_tokens"`
		MaxSectionEntryTokens int  `json:"max_section_entry_tokens"`
		MaxTotalSectionTokens *int `json:"max_total_section_tokens,omitempty"`
	}{l.MinTotalSectionTokens, l.MaxSectionEntryTokens, l.MaxTotalSectionTokens})
}

// UnmarshalJSON rejects unknown fields and out-of-range limits.
func (l *GuardianElasticSectionLimits) UnmarshalJSON(data []byte) error {
	var fields struct {
		MinTotalSectionTokens int  `json:"min_total_section_tokens"`
		MaxSectionEntryTokens int  `json:"max_section_entry_tokens"`
		MaxTotalSectionTokens *int `json:"max_total_section_tokens"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return err
	}
	limits, err := NewGuardianElasticSectionLimits(fields.MinTotalSectionTokens, fields.MaxSectionEntryTokens)
	if err != nil {
		return err
	}
	if fields.MaxTotalSectionTokens != nil {
		limits, err = limits.WithMaxTotalSectionTokens(*fields.MaxTotalSectionTokens)
		if err != nil {
			return err
		}
	}
	*l = limits
	return nil
}

// GuardianElasticBudgetConfig is the per-group elastic limit configuration
// (Rust ElasticBudgetConfig). It is validated when decoded; it is not an
// activation switch and does not change fixed request preparation.
type GuardianElasticBudgetConfig struct {
	// SelectedExecToolNames lists the exact nested Code Mode tool names whose
	// exec output belongs to transcript_selected_exec_results (Rust #60914).
	SelectedExecToolNames []string
	Sections              map[GuardianElasticSection]GuardianElasticSectionLimits
}

// GuardianSynchronousElasticBudget mirrors Rust's built-in
// `ElasticBudgetConfig::synchronous` (#66443): the per-section policy a
// synchronous Guardian review uses when the host does not override it. The
// minimums total exactly GuardianElasticDefaultMaxInputTokens, so the policy
// validates by construction.
func GuardianSynchronousElasticBudget() (GuardianElasticBudgetConfig, error) {
	sections := make(map[GuardianElasticSection]GuardianElasticSectionLimits, len(guardianElasticSectionOrder))
	// Total-bounded groups: the reservation is also the section ceiling.
	for _, spec := range []struct {
		section GuardianElasticSection
		total   int
		entry   int
	}{
		{GuardianElasticSectionTranscriptMessages, 20_000, 5_000},
		{GuardianElasticSectionTranscriptTools, 10_000, 1_000},
		{GuardianElasticSectionRootConversationMessages, 16_000, 1_000},
		{GuardianElasticSectionNodeReplEvidence, 12_000, 6_000},
	} {
		limits, err := NewGuardianElasticSectionLimits(spec.total, spec.entry)
		if err != nil {
			return GuardianElasticBudgetConfig{}, err
		}
		limits, err = limits.WithMaxTotalSectionTokens(spec.total)
		if err != nil {
			return GuardianElasticBudgetConfig{}, err
		}
		sections[spec.section] = limits
	}
	// Demand-only groups: the reservation is a minimum the demand-capped
	// allocator may grow from unused required evidence.
	for _, spec := range []struct {
		section GuardianElasticSection
		total   int
		entry   int
	}{
		{GuardianElasticSectionRetainedUserInstructions, 16_000, 900},
		{GuardianElasticSectionTrustedUserAnswers, 8_000, 8_000},
		{GuardianElasticSectionSenderUserMessages, 8_000, 8_000},
		{GuardianElasticSectionPlannedAction, 4_000, 4_000},
		{GuardianElasticSectionPreviousReviews, 8_000, 8_000},
		{GuardianElasticSectionTrustedTools, 2_000, 2_000},
		{GuardianElasticSectionTrustedSkills, 2_000, 2_000},
		{GuardianElasticSectionTranscriptImages, 20_000, 9_000},
		{GuardianElasticSectionPermissionContext, 2_000, 2_000},
	} {
		limits, err := NewGuardianElasticSectionLimits(spec.total, spec.entry)
		if err != nil {
			return GuardianElasticBudgetConfig{}, err
		}
		sections[spec.section] = limits
	}
	config := GuardianElasticBudgetConfig{Sections: sections}
	if err := config.Validate(); err != nil {
		return GuardianElasticBudgetConfig{}, err
	}
	return config, nil
}

// GuardianElasticDefaultInstructionTokens mirrors Rust's MAX_INSTRUCTION_TOKENS
// (guardian-context/src/preparation/mod.rs): the synchronous entry cap used as
// the default reservation for every group that is not transcript messages or
// tools.
const GuardianElasticDefaultInstructionTokens = 900

// GuardianElasticDefaultMaxInputTokens mirrors Rust's DEFAULT_MAX_INPUT_TOKENS
// (guardian-context/src/budget.rs): the nominal Guardian input budget that the
// section minimums cannot exceed (Rust #58935, relaxed by #66470).
const GuardianElasticDefaultMaxInputTokens = 128_000

// GuardianElasticSectionMinimumTotalExceeded reports that the section minimums,
// including fallback policies for groups omitted from the map, reserve more than
// GuardianElasticDefaultMaxInputTokens. Lowering one section's reservation no
// longer requires raising another by the same amount (#66470).
type GuardianElasticSectionMinimumTotalExceeded struct{ Total int }

func (e GuardianElasticSectionMinimumTotalExceeded) Error() string {
	return fmt.Sprintf(
		"elastic section minimums total %d tokens, exceeding the limit of %d",
		e.Total, GuardianElasticDefaultMaxInputTokens,
	)
}

// TotalMinimumTokens sums the minimum reservation of every group, including
// the fallback policies used for groups omitted from the configured map.
func (c GuardianElasticBudgetConfig) TotalMinimumTokens() int {
	total := 0
	for _, section := range guardianElasticSectionOrder {
		total += c.SectionLimits(section).MinTotalSectionTokens
	}
	return total
}

// Validate requires the effective section minimums to reserve at most the
// nominal Guardian input budget (Rust ElasticBudgetConfig::validate, #58935,
// relaxed by #66470). Unused required reservations fund optional evidence up to
// each section maximum.
func (c GuardianElasticBudgetConfig) Validate() error {
	if total := c.TotalMinimumTokens(); total > GuardianElasticDefaultMaxInputTokens {
		return GuardianElasticSectionMinimumTotalExceeded{Total: total}
	}
	return nil
}

// SectionLimits returns the configured limits for one group, or the
// synchronous entry caps when the group has no override (Rust
// ElasticBudgetConfig::section_limits, #58388). Omitted groups reserve one
// capped entry as their minimum.
func (c GuardianElasticBudgetConfig) SectionLimits(section GuardianElasticSection) GuardianElasticSectionLimits {
	if limits, ok := c.Sections[section]; ok {
		return limits
	}
	entries := SynchronousContextProfile().Transcript.EntryLimits
	tokens := GuardianElasticDefaultInstructionTokens
	switch section {
	case GuardianElasticSectionTranscriptMessages:
		tokens = entries.MessageTokens
	case GuardianElasticSectionTranscriptTools:
		tokens = entries.ToolTokens
	case GuardianElasticSectionTranscriptSelectedExecResults, GuardianElasticSectionTranscriptAudio:
		// Rust #60914/#63368: selected exec results and audio transcripts use
		// their dedicated groups only when configured.
		return GuardianElasticSectionLimits{}
	}
	if tokens <= 0 {
		tokens = GuardianElasticDefaultInstructionTokens
	}
	return GuardianElasticSectionLimits{MinTotalSectionTokens: tokens, MaxSectionEntryTokens: tokens}
}

// MarshalJSON emits `{"sections": {...}}` with stable group names.
func (c GuardianElasticBudgetConfig) MarshalJSON() ([]byte, error) {
	sections := make(map[string]GuardianElasticSectionLimits, len(c.Sections))
	for section, limits := range c.Sections {
		sections[string(section)] = limits
	}
	return json.Marshal(struct {
		SelectedExecToolNames []string                                `json:"selected_exec_tool_names,omitempty"`
		Sections              map[string]GuardianElasticSectionLimits `json:"sections"`
	}{c.SelectedExecToolNames, sections})
}

// UnmarshalJSON rejects unknown fields, unknown groups and invalid limits.
func (c *GuardianElasticBudgetConfig) UnmarshalJSON(data []byte) error {
	var fields struct {
		SelectedExecToolNames []string                                `json:"selected_exec_tool_names"`
		Sections              map[string]GuardianElasticSectionLimits `json:"sections"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return err
	}
	sections := make(map[GuardianElasticSection]GuardianElasticSectionLimits, len(fields.Sections))
	for name, limits := range fields.Sections {
		section, err := ParseGuardianElasticSection(name)
		if err != nil {
			return err
		}
		if _, duplicate := sections[section]; duplicate {
			return fmt.Errorf("duplicate elastic section %q", name)
		}
		sections[section] = limits
	}
	*c = GuardianElasticBudgetConfig{Sections: sections, SelectedExecToolNames: fields.SelectedExecToolNames}
	return nil
}
