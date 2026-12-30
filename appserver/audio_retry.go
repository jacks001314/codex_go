package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"codex_go/audiofiles"
	"codex_go/audioutil"
	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/session"
	"codex_go/turn"
)

const maxAudioRetries = 3

// submittedAudioSnapshot mirrors Rust compact_audio::Recovery::prepare. It owns
// the exact submitted history, measured durations and projected clips for one
// sampling attempt; rejection recovery never re-reads live history.
type submittedAudioSnapshot struct {
	record     *session.Record
	history    []compact.Item
	projected  []compact.Item
	durations  compact.FileAudioDurations
	submission []any
}

// audioRecoveryController keeps core's Recovery state across AgentLoop retries
// while capturing the exact model submission for terminal attribution.
type audioRecoveryController struct {
	r                 *RuntimeRouter
	threadID          string
	turnID            string
	params            *turn.TurnStartParams
	runConfig         *appTurnRunConfig
	turnStartSequence uint64
	liveItems         *session.LiveThreadItems
	liveRecorder      *appTurnItemRecorder
	mu                sync.Mutex
	prepared          *submittedAudioSnapshot
	retries           int
	lastSubmission    []any
}

func (r *RuntimeRouter) newAudioRecoveryController(
	threadID string,
	turnID string,
	params *turn.TurnStartParams,
	runConfig *appTurnRunConfig,
	turnStartSequence uint64,
	liveItems *session.LiveThreadItems,
	liveRecorder *appTurnItemRecorder,
) *audioRecoveryController {
	if r == nil || runConfig == nil {
		return nil
	}
	return &audioRecoveryController{
		r: r, threadID: threadID, turnID: turnID, params: params, runConfig: runConfig,
		turnStartSequence: turnStartSequence, liveItems: liveItems, liveRecorder: liveRecorder,
	}
}

// Prepare captures one exact sampling submission before the provider sees it.
func (c *audioRecoveryController) Prepare(submission []any) {
	if c == nil || c.r == nil {
		return
	}
	record, err := c.r.threadRecord(session.ThreadID(c.threadID), true, true)
	if err != nil || record == nil {
		c.mu.Lock()
		c.prepared = nil
		c.mu.Unlock()
		return
	}
	history := compactItemsFromSessionItems(record.Items)
	durations := c.r.compactFileAudioDurations(c.threadID)
	projected, ok := c.r.audioTrimProjectionForCheckpoint(c.threadID, history)
	if !ok {
		projected = compact.CloneItems(history)
	}
	c.mu.Lock()
	c.prepared = &submittedAudioSnapshot{
		record:     cloneRuntimeSessionRecord(record),
		history:    compact.CloneItems(history),
		projected:  compact.CloneItems(projected),
		durations:  cloneFileAudioDurations(durations),
		submission: cloneInputItems(submission),
	}
	c.lastSubmission = cloneInputItems(submission)
	c.mu.Unlock()
}

// LastInputItems returns the exact input of the last submitted attempt.
func (c *audioRecoveryController) LastInputItems() []any {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneInputItems(c.lastSubmission)
}

// Recover handles an audio rejection against the exact prepared snapshot.
func (c *audioRecoveryController) Recover(ctx context.Context, rejectionErr error, info turn.SamplingAudioRecoveryInfo) (*turn.AudioTrimResult, bool, error) {
	if c == nil || c.r == nil || rejectionErr == nil || info.OutputStarted || !audiofiles.IsInvalidAudioInput(rejectionErr) {
		return nil, false, nil
	}
	c.mu.Lock()
	snapshot := c.prepared
	c.prepared = nil
	c.mu.Unlock()
	if snapshot == nil || snapshot.record == nil {
		return nil, false, nil
	}
	if audiofiles.IsCombinedAudioTooLarge(rejectionErr) {
		c.mu.Lock()
		retries := c.retries
		c.mu.Unlock()
		if !info.CanRetry || retries >= maxAudioRetries {
			return nil, false, nil
		}
		if !c.r.allowsAutoCompactionForThread(c.threadID) {
			return nil, false, codexapi.NewCombinedTooLargeAudioError(compact.CombinedAudioAutomaticCompactionDisabled)
		}
		trim, found := audioOldestEvictableClip(snapshot.history, snapshot.projected, c.turnStartSequence)
		if !found {
			return nil, false, nil
		}
		installed, changed, installErr := c.r.installAudioCheckpoint(c.threadID, c.turnID, c.params, snapshot.record.Items, snapshot.durations, trim)
		if installErr != nil || !changed {
			return nil, false, installErr
		}
		if c.liveItems != nil {
			_ = c.liveItems.Rebase(nil)
		}
		if c.liveRecorder != nil {
			c.liveRecorder.reset()
		}
		c.mu.Lock()
		c.retries++
		c.mu.Unlock()
		replacement, replaceErr := c.r.audioCheckpointReplacement(installed, info, snapshot.record, snapshot.durations)
		return replacement, false, replaceErr
	}
	// Inline recording errors are terminal: remove only the unambiguous exact
	// occurrence from the submitted history and keep the original error.
	trim, found := audioInlineRejectedClip(snapshot.history, snapshot.projected, snapshot.durations, rejectionErr, info)
	if !found {
		return nil, false, nil
	}
	_, changed, installErr := c.r.installAudioCheckpointWithLiveSuffix(c.threadID, c.turnID, c.params, snapshot.record.Items, snapshot.durations, trim, true)
	if installErr != nil {
		return nil, false, installErr
	}
	if changed {
		if c.liveItems != nil {
			_ = c.liveItems.Rebase(nil)
		}
		if c.liveRecorder != nil {
			c.liveRecorder.reset()
		}
	}
	return nil, changed, nil
}

func cloneFileAudioDurations(durations compact.FileAudioDurations) compact.FileAudioDurations {
	if durations == nil {
		return nil
	}
	out := make(compact.FileAudioDurations, len(durations))
	for id, seconds := range durations {
		out[id] = seconds
	}
	return out
}

func cloneInputItems(items []any) []any {
	if items == nil {
		return nil
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		if raw, err := json.Marshal(item); err == nil {
			var decoded any
			if json.Unmarshal(raw, &decoded) == nil {
				out = append(out, decoded)
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

func (r *RuntimeRouter) audioCheckpointReplacement(installed []session.Item, info turn.SamplingAudioRecoveryInfo, record *session.Record, durations compact.FileAudioDurations) (*turn.AudioTrimResult, error) {
	history := compactItemsFromSessionItems(installed)
	historyItems := session.InputItemsFromItems(sessionItemsFromCompactItems(history, time.Now().UTC()), &session.HistoryBuildOptions{
		IncludeToolOutputs: true,
		CWD:                strings.TrimSpace(record.Metadata.CWD),
	})
	_ = durations
	return &turn.AudioTrimResult{
		HistoryOffset:                info.HistoryOffset,
		HistoryItemCount:             info.HistoryItemCount,
		Items:                        historyItems,
		ResetPreviousResponse:        true,
		DiscardWebsocketContinuation: true,
	}, nil
}

func audioOldestEvictableClip(history []compact.Item, projected []compact.Item, turnStart uint64) (*compact.AudioTrim, bool) {
	clips := audioLocatedClips(history, projected)
	if len(clips) < 2 {
		return nil, false
	}
	sampled := compact.MaxSampledThrough(projected)
	for _, clip := range clips {
		if clip.sourceIndex < 0 || clip.sourceIndex >= len(history) {
			continue
		}
		if compact.IsRequiredForTurn(history[clip.sourceIndex], turnStart, sampled) {
			continue
		}
		return &compact.AudioTrim{Edits: compact.AudioEdits{clip.sourceIndex: []int{clip.sourcePart}}}, true
	}
	return nil, false
}

type audioClipLocation struct {
	sourceIndex int
	sourcePart  int
	part        compact.ContentPart
	sequence    uint64
}

// audioLocatedClips mirrors Rust locate_clips: map every projected audio part
// back to the exact source occurrence by history sequence and reference.
func audioLocatedClips(history []compact.Item, projected []compact.Item) []audioClipLocation {
	var clips []audioClipLocation
	for i := range projected {
		for _, projectedPartIndex := range compact.AudioPartsForItem(projected[i]) {
			part, ok := compact.AudioPartAt(projected[i], projectedPartIndex)
			if !ok {
				continue
			}
			seq := projected[i].HistorySequence
			if seq == 0 {
				continue
			}
			sourceIndex := -1
			for j := range history {
				if history[j].HistorySequence == seq && sameAudioCheckpointItemIdentity(history[j], projected[i]) {
					sourceIndex = j
					break
				}
			}
			if sourceIndex < 0 {
				continue
			}
			sourcePart := audioFindMatchingPartIndex(history[sourceIndex], part)
			if sourcePart < 0 {
				continue
			}
			clips = append(clips, audioClipLocation{
				sourceIndex: sourceIndex,
				sourcePart:  sourcePart,
				part:        part,
				sequence:    seq,
			})
		}
	}
	return clips
}

func audioFindMatchingPartIndex(item compact.Item, wanted compact.ContentPart) int {
	for _, index := range compact.AudioPartsForItem(item) {
		part, ok := compact.AudioPartAt(item, index)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(part.Type), strings.TrimSpace(wanted.Type)) &&
			strings.TrimSpace(part.FileID) == strings.TrimSpace(wanted.FileID) &&
			strings.TrimSpace(part.AudioURL) == strings.TrimSpace(wanted.AudioURL) {
			return index
		}
	}
	return -1
}

func audioInlineRejectedClip(history []compact.Item, projected []compact.Item, durations compact.FileAudioDurations, rejectionErr error, info turn.SamplingAudioRecoveryInfo) (*compact.AudioTrim, bool) {
	_ = info
	kind := audioInputErrorKindForError(rejectionErr)
	clips := audioLocatedClips(history, projected)
	only := len(clips) == 1
	if kind != codexapi.AudioInputRecordingTooLong && !(kind == codexapi.AudioInputRecording && only) {
		return nil, false
	}
	if audioHasOpaqueCheckpoint(history) {
		return nil, false
	}
	sampled := compact.MaxSampledThrough(history)
	var candidates []audioClipLocation
	for _, clip := range clips {
		if !only && audioResponsesSamples(clip.part, durations) <= audioutil.MaxResponsesAudioSamples {
			continue
		}
		candidates = append(candidates, clip)
	}
	if len(candidates) == 0 {
		return nil, false
	}
	first := candidates[0]
	if !audioReferenceIsInline(first.part) || len(candidates) != 1 {
		return nil, false
	}
	if first.sequence == 0 || first.sequence <= sampled {
		return nil, false
	}
	return &compact.AudioTrim{Edits: compact.AudioEdits{first.sourceIndex: []int{first.sourcePart}}}, true
}

func audioReferenceIsInline(part compact.ContentPart) bool {
	return strings.TrimSpace(part.AudioURL) != ""
}

func audioResponsesSamples(part compact.ContentPart, durations compact.FileAudioDurations) uint64 {
	if audioURL := strings.TrimSpace(part.AudioURL); audioURL != "" {
		if samples, ok := audioutil.AudioSampleCount(audioURL); ok && samples > 0 {
			return samples
		}
		return audioutil.MaxResponsesAudioSamples
	}
	if fileID := strings.TrimSpace(part.FileID); fileID != "" {
		if seconds, ok := durations[fileID]; ok && seconds > 0 {
			ticks := seconds * float64(audioutil.ResponsesSampleRate)
			if ticks < 1 {
				ticks = 1
			}
			samples := uint64(ticks)
			if float64(samples) < ticks {
				samples++
			}
			return samples
		}
	}
	return audioutil.MaxResponsesAudioSamples
}

func audioHasOpaqueCheckpoint(items []compact.Item) bool {
	for i := range items {
		itemType := strings.ToLower(strings.TrimSpace(items[i].Type))
		if itemType != "compaction" && itemType != "context_compaction" {
			continue
		}
		if !audiofiles.CompactionWithoutFileErrorSources(items[i].Data["harness_metadata"]) {
			return true
		}
		if itemType == "context_compaction" && compactionEncryptedContent(&items[i]) == "" {
			return true
		}
	}
	return false
}

func audioInputErrorKindForError(err error) codexapi.AudioInputErrorKind {
	var apiErr *codexapi.APIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return ""
	}
	if apiErr.AudioInputErrorKind != "" {
		return codexapi.AudioInputErrorKind(apiErr.AudioInputErrorKind)
	}
	return codexapi.AudioInputErrorKindFor(apiErr.AudioValidationCode, apiErr.Message)
}
