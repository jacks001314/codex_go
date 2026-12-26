package state

import (
	"encoding/json"
	"fmt"
	"strings"

	"codex_go/context"
	"codex_go/retainedctx"
)

// BuildGuardianElasticPromptPartsWithSectionCosts composes the synchronous
// Guardian prompt as allocation-aware sections. Each section keeps its item
// boundaries through entry caps and whole-entry selection, then renders in the
// same order and format as BuildPromptPartsWithSectionCosts.
func BuildGuardianElasticPromptPartsWithSectionCosts(
	action Action,
	transcript []GuardianTranscriptEntry,
	options BuildPromptOptions,
	config GuardianElasticBudgetConfig,
	budget GuardianElasticRequestBudget,
	omissionNotice string,
) ([]GuardianPromptPart, []GuardianPromptSectionCost, error) {
	parts, costs, _, err := BuildGuardianElasticPromptPartsWithSectionCostsAndTruncations(
		action, transcript, options, config, budget, omissionNotice,
	)
	return parts, costs, err
}

// BuildGuardianElasticPromptPartsWithSectionCostsAndTruncations is the same
// admission as BuildGuardianElasticPromptPartsWithSectionCosts and also returns
// the reductions the accepted composition went through, so a caller can report
// the evidence it lost (Rust #65313).
func BuildGuardianElasticPromptPartsWithSectionCostsAndTruncations(
	action Action,
	transcript []GuardianTranscriptEntry,
	options BuildPromptOptions,
	config GuardianElasticBudgetConfig,
	budget GuardianElasticRequestBudget,
	omissionNotice string,
) ([]GuardianPromptPart, []GuardianPromptSectionCost, []GuardianElasticTruncation, error) {
	parts, costs, truncations, _, err := BuildGuardianElasticPromptPartsWithSectionCostsAndTruncationsAndMetadata(
		action, transcript, options, config, budget, omissionNotice,
	)
	return parts, costs, truncations, err
}

// BuildGuardianElasticPromptPartsWithSectionCostsAndTruncationsAndMetadata
// performs the same admission and also returns the complete delivery metadata
// recorded by the sections that actually survived selection (Rust #70342).
func BuildGuardianElasticPromptPartsWithSectionCostsAndTruncationsAndMetadata(
	action Action,
	transcript []GuardianTranscriptEntry,
	options BuildPromptOptions,
	config GuardianElasticBudgetConfig,
	budget GuardianElasticRequestBudget,
	omissionNotice string,
) ([]GuardianPromptPart, []GuardianPromptSectionCost, []GuardianElasticTruncation, *retainedctx.HarnessMetadata, error) {
	if err := action.Validate(); err != nil {
		return nil, nil, nil, nil, err
	}
	sections, err := composeGuardianElasticPromptSections(action, transcript, options, config)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	contextValue := GuardianElasticContext{Sections: sections}
	prepared, err := PrepareGuardianElasticEntries(contextValue, config)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	admitted, err := EnforceGuardianElasticBudgetWithDedup(
		prepared,
		config,
		budget,
		omissionNotice,
		func(contextValue *GuardianElasticContext, selected map[[2]int]bool) (bool, error) {
			return rededuplicateGuardianElasticRetained(contextValue, selected, options)
		},
	)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	admitGuardianElasticEnclosingCall(&admitted, action, options, config, budget)
	parts, costs, err := renderGuardianElasticPromptParts(admitted)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return parts, costs, admitted.Truncations, GuardianElasticDeliveryMetadata(admitted), nil
}

func composeGuardianElasticPromptSections(
	action Action,
	transcript []GuardianTranscriptEntry,
	options BuildPromptOptions,
	config GuardianElasticBudgetConfig,
) ([]GuardianElasticSectionOutput, error) {
	var sections []GuardianElasticSectionOutput
	add := func(id string, items []GuardianElasticItem, native bool) {
		if len(items) == 0 {
			return
		}
		sections = append(sections, GuardianElasticSectionOutput{ID: id, Items: items, Native: native})
	}
	if items := RootConversationElasticItems(options.RootUserAuthorization); len(items) > 0 {
		// Rust #59003 keeps root-conversation framing and host notices whole
		// while allowing the user and assistant evidence inside to be capped.
		add("root_conversation", items, false)
	}
	// Rust #70342: sender snapshots carry an immutable delivery source. They
	// stay uncapped until prepared and are removed again if admitted reviewer
	// history or the selected transcript already delivered that delivery ID.
	if !SenderMessagesDelivered(options.RetainedContext, GuardianTranscriptRetainedSources(transcript), options.ReviewerHistory, true) {
		if items := GuardianElasticSenderSectionItems(options.RetainedContext); len(items) > 0 {
			add("sender_user_messages", items, false)
		}
	}
	retainedFragments := renderRetainedInstructions(options.RetainedContext, true)
	retained := OriginalRetainedInstructionSections(options.RetainedContext, options.Presentation)
	retained = ApplyRetainedOmissionDeduplication(retained, options.PreviousRetainedOmissions, HasLegacyRetainedOrder(options.RetainedContext))
	add("retained_user_instructions", guardianElasticRetainedItemsWithSources(retained.Instructions, retainedFragments), false)
	if options.Presentation != ActionPresentationAsync {
		assistantItems := guardianElasticRetainedItemsWithSources(retained.AssistantContext, retainedFragments)
		for index := range assistantItems {
			assistantItems[index].Retention = GuardianElasticOptional(GuardianElasticPriorityCommentary)
		}
		add("retained_assistant_context", assistantItems, false)
	}
	if items := TrustedUserAnswersSectionItems(CollectOriginalVerifiedAnswers(options.RetainedContext).Fragments); len(items) > 0 {
		add("trusted_user_answers", guardianElasticVerifiedAnswerItems(items), false)
	}

	// Rust #63368 gives completed audio transcripts their own group only when
	// the reviewer configured transcript_audio; otherwise user audio keeps the
	// message group and tool audio the tool group.
	_, reserveAudio := config.Sections[GuardianElasticSectionTranscriptAudio]
	audioRetention := func(entry GuardianTranscriptEntry) GuardianElasticRetention {
		if reserveAudio && entry.AudioTranscript {
			return GuardianElasticOptional(GuardianElasticPriorityAudioTranscript)
		}
		return entry.Retention()
	}
	transcriptText := []GuardianElasticItem{{Text: "Recent transcript:\n", Retention: GuardianElasticRequired(), Protected: true}}
	flushTranscript := func() {
		if len(transcriptText) > 0 {
			add("conversation_transcript", transcriptText, false)
			transcriptText = nil
		}
	}
	for _, entry := range transcript {
		if len(entry.Native) > 0 {
			flushTranscript()
			add("conversation_transcript", guardianElasticNativeItems(entry.Native, entry.Retention()), true)
			continue
		}
		line := strings.TrimSpace(entry.Render(options.TranscriptFormat))
		if line == "" {
			continue
		}
		item := GuardianElasticItem{
			Text:      "- " + line + "\n",
			Retention: audioRetention(entry),
			Source:    entry.RetainedSource,
		}
		if entry.AudioTranscript {
			label := strings.TrimSpace(entry.LineRole)
			if label == "" {
				label = strings.TrimSpace(entry.Label)
			}
			item.TranscriptLabel = label
		}
		transcriptText = append(transcriptText, item)
	}
	if options.TranscriptOmissionNote != "" {
		transcriptText = append(transcriptText, GuardianElasticItem{
			Text: options.TranscriptOmissionNote + "\n", Retention: GuardianElasticRequired(), Protected: true,
		})
	}
	flushTranscript()

	if options.NodeReplEvidence != nil {
		if rendered := context.Render(options.NodeReplEvidence); rendered != nil && strings.TrimSpace(rendered.Content) != "" {
			add("node_repl_evidence", []GuardianElasticItem{{
				Text: rendered.Content, Retention: GuardianElasticRequired(), Protected: true,
			}}, false)
		}
	}
	if items := PermissionContextSectionItems(options.PermissionContext); len(items) > 0 {
		add("permissions", guardianElasticTextItems(items, GuardianElasticRequired(), true), false)
	}
	if options.Presentation == ActionPresentationAsync {
		if len(retained.AssistantContext) > 0 {
			assistantItems := guardianElasticRetainedItemsWithSources(retained.AssistantContext, retainedFragments)
			for index := range assistantItems {
				assistantItems[index].Retention = GuardianElasticOptional(GuardianElasticPriorityCommentary)
			}
			add("retained_assistant_context", assistantItems, false)
		}
	}
	actionPrompt, argumentsTruncated, err := joinPlannedAction(action, options.Presentation, options.PlannedActionEntryTokens)
	if err != nil {
		return nil, err
	}
	options.recordPlannedActionTruncated(argumentsTruncated)
	if strings.TrimSpace(actionPrompt) != "" {
		add("planned_action", []GuardianElasticItem{{Text: actionPrompt, Retention: GuardianElasticRequired(), Exact: true, Protected: true}}, false)
	}
	if descriptions := renderGuardianToolDescriptions(action); descriptions != "" {
		add("planned_action", []GuardianElasticItem{{Text: descriptions, Retention: GuardianElasticOptional(GuardianElasticPriorityCommentary)}}, false)
	}
	if strings.TrimSpace(action.Type) == ActionNativeToolCall {
		if _, _, ok := GuardianNativeFunctionCall(action.NativeCall); !ok {
			return nil, fmt.Errorf("guardian native tool call review requires a function call")
		}
		if GuardianNativeFunctionCallTokens(action.NativeCall) > GuardianNativeToolCallMaxTokens {
			return nil, fmt.Errorf("Guardian native tool call evidence exceeds the %d-token review limit", GuardianNativeToolCallMaxTokens)
		}
		add("planned_action", guardianElasticNativeItems(action.NativeCall, GuardianElasticRequired()), true)
	}
	return sections, nil
}

// GuardianElasticPriorityCommentary is the optional non-tool transcript group.
const GuardianElasticPriorityCommentary = "commentary"

func (e GuardianTranscriptEntry) Retention() GuardianElasticRetention {
	if !e.Optional {
		return GuardianElasticRequired()
	}
	if e.SelectedExecResult {
		// Rust #60914: the host reserved this exec output's evidence separately
		// from ordinary tool output.
		return GuardianElasticOptional(GuardianElasticPrioritySelectedExecResult)
	}
	role := strings.ToLower(strings.TrimSpace(e.LineRole + " " + e.Label + " " + e.Author))
	if strings.Contains(role, "tool") {
		return GuardianElasticOptional(GuardianElasticPriorityTool)
	}
	return GuardianElasticOptional(GuardianElasticPriorityCommentary)
}

func guardianElasticTextItems(items []string, retention GuardianElasticRetention, protectFraming bool) []GuardianElasticItem {
	out := make([]GuardianElasticItem, 0, len(items))
	for _, item := range items {
		protected := protectFraming && guardianElasticPromptFraming(item)
		out = append(out, GuardianElasticItem{Text: item, Retention: retention, Protected: protected})
	}
	return out
}

// guardianElasticVerifiedAnswerItems marks the trusted-answer section as
// verified evidence: every item, including the section framing, is kept or
// dropped whole because the section is rendered from accepted
// request_user_input answers (#59902).
func guardianElasticVerifiedAnswerItems(items []string) []GuardianElasticItem {
	out := make([]GuardianElasticItem, 0, len(items))
	for _, item := range items {
		out = append(out, GuardianElasticItem{
			Text:           item,
			Retention:      GuardianElasticRequired(),
			VerifiedAnswer: true,
		})
	}
	return out
}

// guardianElasticRetainedFragmentItems wraps rendered retained fragments as
// elastic items while preserving each original's complete source. Section
// markers and omission notices carry no source and stay protected.
func guardianElasticRetainedFragmentItems(fragments []RetainedInstructionItem, legacy bool, instructions bool) []GuardianElasticItem {
	if !instructions && len(fragments) == 0 {
		return nil
	}
	items := make([]RetainedInstructionItem, 0, len(fragments)+2)
	if instructions {
		start := retainedUserInstructionsStart
		if legacy {
			start = retainedUserInstructionsLegacyStart
		}
		items = append(items, RetainedInstructionItem{Content: start, Kind: RetainedInstructionFraming})
	}
	items = append(items, fragments...)
	if instructions {
		items = append(items, RetainedInstructionItem{Content: retainedUserInstructionsEnd, Kind: RetainedInstructionFraming})
	} else {
		items = append([]RetainedInstructionItem{{Content: retainedAssistantContextStart, Kind: RetainedInstructionFraming}}, items...)
		items = append(items, RetainedInstructionItem{Content: retainedAssistantContextEnd, Kind: RetainedInstructionFraming})
	}
	out := make([]GuardianElasticItem, 0, len(items))
	for _, item := range items {
		policy := RetainedInstructionPolicy(item.Kind)
		retention := GuardianElasticRequired()
		if !policy.Required {
			retention = GuardianElasticOptional(policy.Priority)
		}
		out = append(out, GuardianElasticItem{
			Text:      item.Content + "\n",
			Retention: retention,
			Protected: guardianElasticPromptFraming(item.Content),
			Source:    item.Source,
		})
	}
	return out
}

// guardianElasticApplyOmissionDeduplication applies the same suppression and
// availability-change rules as ApplyRetainedOmissionDeduplication while
// retaining each surviving instruction item's source metadata.
func guardianElasticApplyOmissionDeduplication(instructions, assistant []GuardianElasticItem, previous *GuardianRetainedOmissions, legacy bool) []GuardianElasticItem {
	if previous == nil || hasSplitAssistantOmissionSectionTexts(assistant) {
		return instructions
	}
	plainInstructions := make([]string, 0, len(instructions))
	for _, item := range instructions {
		plainInstructions = append(plainInstructions, item.Text)
	}
	plainAssistant := make([]string, 0, len(assistant))
	for _, item := range assistant {
		plainAssistant = append(plainAssistant, item.Text)
	}
	deduped := ApplyRetainedOmissionDeduplication(RetainedInstructionSections{Instructions: plainInstructions, AssistantContext: plainAssistant}, previous, legacy)
	// Fast path: unchanged text keeps source identity exactly.
	if len(deduped.Instructions) == len(instructions) && len(deduped.AssistantContext) == len(assistant) {
		same := true
		for i := range instructions {
			if deduped.Instructions[i] != instructions[i].Text {
				same = false
				break
			}
		}
		for i := range assistant {
			if deduped.AssistantContext[i] != assistant[i].Text {
				same = false
				break
			}
		}
		if same {
			return instructions
		}
	}
	// Rebuild from matching original items so surviving originals keep Sources.
	out := make([]GuardianElasticItem, 0, len(deduped.Instructions))
	for _, text := range deduped.Instructions {
		if found, ok := guardianElasticItemByText(instructions, text); ok {
			out = append(out, found)
			continue
		}
		out = append(out, guardianElasticFramingItem(text))
	}
	return out
}

func hasSplitAssistantOmissionSectionTexts(items []GuardianElasticItem) bool {
	notice := RetainedAssistantOmissionNotice()
	for _, item := range items {
		if strings.TrimRight(item.Text, "\n") == strings.TrimRight(notice, "\n") {
			return true
		}
	}
	return false
}

func guardianElasticItemByText(items []GuardianElasticItem, text string) (GuardianElasticItem, bool) {
	for _, item := range items {
		if item.Text == text {
			return item, true
		}
	}
	return GuardianElasticItem{}, false
}

func guardianElasticFramingItem(text string) GuardianElasticItem {
	return GuardianElasticItem{
		Text:      text,
		Retention: GuardianElasticRequired(),
		Protected: true,
	}
}

func guardianElasticRetainedItems(items []string) []GuardianElasticItem {
	out := make([]GuardianElasticItem, 0, len(items))
	for _, item := range items {
		retention := GuardianElasticRequired()
		if strings.HasPrefix(strings.TrimSpace(item), "assistant:") {
			retention = GuardianElasticOptional(GuardianElasticPriorityCommentary)
		}
		out = append(out, GuardianElasticItem{
			Text: item, Retention: retention, Protected: guardianElasticPromptFraming(item),
		})
	}
	return out
}

// guardianElasticRetainedItemsWithSources preserves complete sources on the
// rendered fixed/elastic retained items so delivery metadata can be recorded.
func guardianElasticRetainedItemsWithSources(items []string, fragments []RetainedInstructionItem) []GuardianElasticItem {
	byText := make(map[string]*retainedctx.RetainedSource, len(fragments))
	for _, fragment := range fragments {
		byText[fragment.Content+"\n"] = fragment.Source
	}
	out := guardianElasticRetainedItems(items)
	for index := range out {
		if source, ok := byText[out[index].Text]; ok {
			out[index].Source = source
		}
	}
	return out
}

func guardianElasticPromptFraming(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, ">>>") ||
		strings.HasPrefix(trimmed, "Host notice:") ||
		strings.HasPrefix(trimmed, "Host:")
}

func guardianElasticNativeItems(native json.RawMessage, retention GuardianElasticRetention) []GuardianElasticItem {
	call := append([]byte(nil), native...)
	items := []GuardianElasticItem{{Native: call, Retention: retention}}
	if output, ok := GuardianNativeFunctionCallEvidenceOutput(json.RawMessage(call)); ok {
		items = append(items, GuardianElasticItem{Native: append([]byte(nil), output...), Retention: retention})
	}
	return items
}

func rededuplicateGuardianElasticRetained(
	contextValue *GuardianElasticContext,
	selected map[[2]int]bool,
	options BuildPromptOptions,
) (bool, error) {
	if contextValue == nil || options.RetainedContext == nil {
		return false, nil
	}
	sources := contextValue.RequiredTranscriptSources(selected)
	fragments := renderRetainedInstructions(options.RetainedContext, true)
	remaining := removeDeliveredRetainedInstructions(fragments, sources, options.ReviewerHistory, true)
	var updated RetainedInstructionSections
	if options.Presentation == ActionPresentationAsync {
		updated = retainedInstructionSectionPair(remaining, HasLegacyRetainedOrder(options.RetainedContext))
	} else {
		updated = RetainedInstructionSections{Instructions: retainedInstructionsSectionItems(remaining, HasLegacyRetainedOrder(options.RetainedContext))}
	}
	updated = ApplyRetainedOmissionDeduplication(updated, options.PreviousRetainedOmissions, HasLegacyRetainedOrder(options.RetainedContext))
	oldInstructions := guardianElasticPromptItemsByID(*contextValue, "retained_user_instructions")
	oldAssistant := guardianElasticPromptItemsByID(*contextValue, "retained_assistant_context")
	newInstructions := guardianElasticRetainedItemsWithSources(updated.Instructions, remaining)
	newAssistant := guardianElasticRetainedItemsWithSources(updated.AssistantContext, remaining)
	for index := range newAssistant {
		newAssistant[index].Retention = GuardianElasticOptional(GuardianElasticPriorityCommentary)
	}
	changed := !guardianElasticPromptItemTextEqual(oldInstructions, newInstructions) ||
		!guardianElasticPromptItemTextEqual(oldAssistant, newAssistant) ||
		!guardianElasticPromptItemIdentityEqual(oldInstructions, newInstructions) ||
		!guardianElasticPromptItemIdentityEqual(oldAssistant, newAssistant)
	oldSender := guardianElasticPromptItemsByID(*contextValue, "sender_user_messages")
	senderDropped := len(oldSender) > 0 && SenderMessagesDelivered(options.RetainedContext, sources, options.ReviewerHistory, true)
	changed = changed || senderDropped
	if !changed {
		return false, nil
	}
	guardianElasticReplacePromptItems(contextValue, "retained_user_instructions", newInstructions)
	guardianElasticReplacePromptItems(contextValue, "retained_assistant_context", newAssistant)
	if senderDropped {
		guardianElasticReplacePromptItems(contextValue, "sender_user_messages", nil)
	}
	truncations := contextValue.Truncations[:0]
	for _, observation := range contextValue.Truncations {
		if observation.Source != nil && !observation.Source.Complete {
			if observation.Component == "sender_user_messages" && senderDropped {
				continue
			}
			if observation.Component == "retained_user_instructions" || observation.Component == "retained_assistant_context" {
				if !guardianRetainedFragmentsContainSource(remaining, observation.Source) {
					continue
				}
			}
		}
		truncations = append(truncations, observation)
	}
	contextValue.Truncations = truncations
	return true, nil
}

func guardianRetainedFragmentsContainSource(fragments []RetainedInstructionItem, source *retainedctx.RetainedSource) bool {
	if source == nil {
		return false
	}
	for _, fragment := range fragments {
		if fragment.Source != nil && *fragment.Source == *source {
			return true
		}
	}
	return false
}

func guardianElasticPromptItemsByID(contextValue GuardianElasticContext, id string) []GuardianElasticItem {
	var items []GuardianElasticItem
	for _, section := range contextValue.Sections {
		if section.ID == id && !section.Native {
			items = append(items, section.Items...)
		}
	}
	return items
}

func guardianElasticReplacePromptItems(contextValue *GuardianElasticContext, id string, items []GuardianElasticItem) {
	if contextValue == nil {
		return
	}
	replaced := false
	sections := make([]GuardianElasticSectionOutput, 0, len(contextValue.Sections)+1)
	for _, section := range contextValue.Sections {
		if section.ID != id || section.Native {
			sections = append(sections, section)
			continue
		}
		if !replaced {
			if len(items) > 0 {
				section.Items = append([]GuardianElasticItem(nil), items...)
				sections = append(sections, section)
			}
			replaced = true
		}
	}
	if !replaced && len(items) > 0 {
		sections = append(sections, GuardianElasticSectionOutput{ID: id, Items: append([]GuardianElasticItem(nil), items...)})
	}
	contextValue.Sections = sections
}

func guardianElasticPromptItemIdentityEqual(left, right []GuardianElasticItem) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		ls, rs := left[index].Source, right[index].Source
		if ls == nil || rs == nil {
			if ls != rs {
				return false
			}
			continue
		}
		if *ls != *rs {
			return false
		}
	}
	return true
}

func guardianElasticPromptItemTextEqual(left, right []GuardianElasticItem) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].Text != right[index].Text || len(left[index].Native) != len(right[index].Native) {
			return false
		}
	}
	return true
}

func renderGuardianElasticPromptParts(contextValue GuardianElasticContext) ([]GuardianPromptPart, []GuardianPromptSectionCost, error) {
	var pending []guardianPromptSection
	var parts []GuardianPromptPart
	var costs []GuardianPromptSectionCost
	recordCost := func(section string, textBytes int, imageBytes int, imageCount int) {
		if textBytes == 0 && imageBytes == 0 && imageCount == 0 {
			return
		}
		if len(costs) > 0 && costs[len(costs)-1].Section == section {
			costs[len(costs)-1].TextBytes += textBytes
			costs[len(costs)-1].ImageBytes += imageBytes
			costs[len(costs)-1].ImageCount += imageCount
			return
		}
		costs = append(costs, GuardianPromptSectionCost{Section: section, TextBytes: textBytes, ImageBytes: imageBytes, ImageCount: imageCount})
	}
	flush := func() {
		for _, section := range pending {
			trimmed := strings.TrimRight(section.text, "\n")
			if strings.TrimSpace(trimmed) == "" {
				continue
			}
			recordCost(section.id, len(trimmed), 0, 0)
			if len(parts) > 0 && len(parts[len(parts)-1].Native) == 0 {
				trimmed = parts[len(parts)-1].Text + "\n\n" + trimmed
				parts = parts[:len(parts)-1]
			}
			for _, chunk := range SplitGuardianTextParts(trimmed, GuardianMaxTextPartBytes) {
				parts = append(parts, GuardianPromptPart{Text: chunk})
			}
		}
		pending = nil
	}
	for _, section := range contextValue.Sections {
		if section.ID == "intro" {
			continue
		}
		if section.Native {
			flush()
			for _, item := range section.Items {
				if len(item.Native) == 0 {
					continue
				}
				native := append(json.RawMessage(nil), item.Native...)
				parts = append(parts, GuardianPromptPart{Native: native})
				recordCost(section.ID, len(native), 0, 0)
			}
			continue
		}
		var text strings.Builder
		for _, item := range section.Items {
			text.WriteString(item.Text)
		}
		if text.Len() > 0 {
			pending = append(pending, guardianPromptSection{id: section.ID, text: text.String()})
		}
	}
	flush()
	return parts, costs, nil
}
