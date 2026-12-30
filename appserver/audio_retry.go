package appserver

import (
	"context"
	"errors"
	"strings"
	"time"

	"codex_go/audiofiles"
	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/session"
	"codex_go/turn"
)

const maxAudioRetries = 3

// audioRejectionRecovery mirrors Rust compact_audio::Recovery. It owns the
// exact submitted history snapshot for one sampling attempt, performs at most
// three combined-limit evictions, and removes a single unambiguous inline
// recording before returning the original terminal error.
func (r *RuntimeRouter) audioRejectionRecovery(
	threadID string,
	turnID string,
	params *turn.TurnStartParams,
	runConfig *appTurnRunConfig,
	turnStartSequence uint64,
	liveItems *session.LiveThreadItems,
	liveRecorder *appTurnItemRecorder,
) turn.AudioRejectionRecovery {
	if r == nil || runConfig == nil {
		return nil
	}
	retries := 0
	return func(ctx context.Context, rejectionErr error, info turn.SamplingAudioRecoveryInfo) (*turn.AudioTrimResult, bool, error) {
		if rejectionErr == nil || info.OutputStarted || !audiofiles.IsInvalidAudioInput(rejectionErr) {
			return nil, false, nil
		}
		record, err := r.threadRecord(session.ThreadID(threadID), true, true)
		if err != nil || record == nil {
			return nil, false, err
		}
		snapshot := compactItemsFromSessionItems(record.Items)
		projected, ok := r.audioTrimProjectionForCheckpoint(threadID, snapshot)
		if !ok {
			return nil, false, nil
		}
		if audiofiles.IsCombinedAudioTooLarge(rejectionErr) {
			if !info.CanRetry || retries >= maxAudioRetries {
				return nil, false, nil
			}
			if !r.allowsAutoCompactionForThread(threadID) {
				return nil, false, codexapi.NewCombinedTooLargeAudioError(compact.CombinedAudioAutomaticCompactionDisabled)
			}
			trim, found := audioOldestEvictableClip(snapshot, projected, turnStartSequence)
			if !found {
				return nil, false, nil
			}
			installed, changed, installErr := r.installAudioCheckpoint(threadID, turnID, params, record.Items, trim)
			if installErr != nil || !changed {
				return nil, false, installErr
			}
			if liveItems != nil {
				_ = liveItems.Rebase(nil)
			}
			if liveRecorder != nil {
				liveRecorder.reset()
			}
			retries++
			replacement, replaceErr := r.audioCheckpointReplacement(installed, info, record)
			return replacement, false, replaceErr
		}
		// Inline recording errors are terminal: remove only the unambiguous
		// occurrence from exact submitted history, install the projection, and
		// continue to fail with the original provider error.
		trim, found := audioInlineRejectedClip(snapshot, projected, rejectionErr, info)
		if !found {
			return nil, false, nil
		}
		_, changed, installErr := r.installAudioCheckpoint(threadID, turnID, params, record.Items, trim)
		if installErr != nil {
			return nil, false, installErr
		}
		if changed {
			if liveItems != nil {
				_ = liveItems.Rebase(nil)
			}
			if liveRecorder != nil {
				liveRecorder.reset()
			}
		}
		return nil, changed, nil
	}
}

func (r *RuntimeRouter) audioCheckpointReplacement(installed []session.Item, info turn.SamplingAudioRecoveryInfo, record *session.Record) (*turn.AudioTrimResult, error) {
	history := compactItemsFromSessionItems(installed)
	historyItems := session.InputItemsFromItems(sessionItemsFromCompactItems(history, time.Now().UTC()), &session.HistoryBuildOptions{
		IncludeToolOutputs: true,
		CWD:                strings.TrimSpace(record.Metadata.CWD),
	})
	return &turn.AudioTrimResult{
		HistoryOffset:                info.HistoryOffset,
		HistoryItemCount:             info.HistoryItemCount,
		Items:                        historyItems,
		ResetPreviousResponse:        true,
		DiscardWebsocketContinuation: true,
	}, nil
}

func audioOldestEvictableClip(history []compact.Item, projected []compact.Item, turnStart uint64) (*compact.AudioTrim, bool) {
	if countAudioParts(projected) < 2 {
		return nil, false
	}
	sampled := compact.MaxSampledThrough(projected)
	for i := range projected {
		if compact.IsRequiredForTurn(projected[i], turnStart, sampled) {
			continue
		}
		parts := compact.AudioPartsForItem(projected[i])
		if len(parts) == 0 {
			continue
		}
		sourceIndex := -1
		if projected[i].HistorySequence != 0 {
			for j := range history {
				if history[j].HistorySequence == projected[i].HistorySequence && sameAudioCheckpointItemIdentity(history[j], projected[i]) {
					sourceIndex = j
					break
				}
			}
		}
		if sourceIndex < 0 {
			return nil, false
		}
		sourceParts := compact.AudioPartsForItem(history[sourceIndex])
		if len(sourceParts) == 0 {
			return nil, false
		}
		part := sourceParts[0]
		projectedPart, _ := compact.AudioPartAt(projected[i], parts[0])
		for _, candidate := range sourceParts {
			sourcePart, _ := compact.AudioPartAt(history[sourceIndex], candidate)
			if sourcePart.FileID == projectedPart.FileID && sourcePart.AudioURL == projectedPart.AudioURL && sourcePart.Type == projectedPart.Type {
				part = candidate
				break
			}
		}
		return &compact.AudioTrim{Edits: compact.AudioEdits{sourceIndex: []int{part}}}, true
	}
	return nil, false
}

func audioInlineRejectedClip(history []compact.Item, projected []compact.Item, rejectionErr error, info turn.SamplingAudioRecoveryInfo) (*compact.AudioTrim, bool) {
	kind := audioInputErrorKindForError(rejectionErr)
	if kind != codexapi.AudioInputRecordingTooLong && !(kind == codexapi.AudioInputRecording && countAudioParts(projected) == 1) {
		return nil, false
	}
	var candidate *compact.AudioTrim
	candidates := 0
	sampled := compact.MaxSampledThrough(projected)
	for i := range projected {
		parts := compact.AudioPartsForItem(projected[i])
		for _, partIndex := range parts {
			part, _ := compact.AudioPartAt(projected[i], partIndex)
			if strings.TrimSpace(part.AudioURL) == "" {
				continue
			}
			if kind == codexapi.AudioInputRecordingTooLong && part.AudioURL != "" {
				// Keep duration-based filtering when measured metadata is available.
				seconds, ok := audioDurationSeconds(projected[i], part)
				if ok && seconds <= 20*60 {
					continue
				}
			}
			if projected[i].HistorySequence == 0 || projected[i].HistorySequence <= sampled {
				continue
			}
			sourceIndex := -1
			for j := range history {
				if history[j].HistorySequence == projected[i].HistorySequence && sameAudioCheckpointItemIdentity(history[j], projected[i]) {
					sourceIndex = j
					break
				}
			}
			if sourceIndex < 0 {
				continue
			}
			sourceParts := compact.AudioPartsForItem(history[sourceIndex])
			sourcePart := sourceParts[0]
			if len(sourceParts) > partIndex && partIndex < len(sourceParts) {
				sourcePart = sourceParts[partIndex]
			}
			_ = sourcePart
			candidates++
			if candidates > 1 {
				return nil, false
			}
			candidate = &compact.AudioTrim{Edits: compact.AudioEdits{sourceIndex: []int{partIndex}}}
		}
	}
	if candidates != 1 || candidate == nil {
		return nil, false
	}
	return candidate, true
}

func audioDurationSeconds(item compact.Item, part compact.ContentPart) (int, bool) {
	_ = item
	_ = part
	return 0, false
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
