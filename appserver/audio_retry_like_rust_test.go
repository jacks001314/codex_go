package appserver

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"testing"

	"codex_go/audioutil"
	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/session"
	"codex_go/turn"
)

func wavDataURLWithSamples(t *testing.T, samples uint32) string {
	t.Helper()
	dataLen := samples * 2
	buf := make([]byte, 44+dataLen)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(buf)-8))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], 24000)
	binary.LittleEndian.PutUint32(buf[28:32], 48000)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataLen))
	return "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(buf)
}

func audioSequenceItem(id string, seq uint64, part compact.ContentPart) compact.Item {
	return compact.Item{
		ID: id, Type: "message", Role: "user", HistorySequence: seq,
		Content: []compact.ContentPart{part},
	}
}

func TestAudioInlineRecoveryUsesExactSubmittedClipsLikeRust(t *testing.T) {
	wav := wavDataURLWithSamples(t, 24_000)
	inline := compact.ContentPart{Type: "input_audio", AudioURL: wav}
	history := []compact.Item{audioSequenceItem("inline", 5, inline)}
	projected := []compact.Item{audioSequenceItem("inline", 5, inline)}
	durations := compact.FileAudioDurations{}
	recordingErr := &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, AudioInputErrorKind: string(codexapi.AudioInputRecording)}
	trim, ok := audioInlineRejectedClip(history, projected, durations, recordingErr, turn.SamplingAudioRecoveryInfo{})
	if !ok || trim == nil || len(trim.Edits[0]) != 1 {
		t.Fatalf("single inline recording trim = %#v, %v; want source item 0", trim, ok)
	}
	// A file clip in the same request competes with the inline clip when the
	// failure is RecordingTooLong, even though its own duration fits the limit.
	fileClip := compact.ContentPart{Type: "input_audio", FileID: "file_fit"}
	history = []compact.Item{audioSequenceItem("inline", 5, inline), audioSequenceItem("file", 6, fileClip)}
	projected = []compact.Item{audioSequenceItem("inline", 5, inline), audioSequenceItem("file", 6, fileClip)}
	durations = compact.FileAudioDurations{"file_fit": 10}
	tooLong := &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, AudioInputErrorKind: string(codexapi.AudioInputRecordingTooLong)}
	trim, ok = audioInlineRejectedClip(history, projected, durations, tooLong, turn.SamplingAudioRecoveryInfo{})
	if ok || trim != nil {
		t.Fatalf("competing file clip must block inline attribution: %#v/%v", trim, ok)
	}
}

func TestAudioInlineRecoveryUnmeasuredInlineIsNotOverlongLikeRust(t *testing.T) {
	unmeasurable := compact.ContentPart{Type: "input_audio", AudioURL: "not-an-audio-url"}
	fit := compact.ContentPart{Type: "input_audio", FileID: "file_fit"}
	history := []compact.Item{audioSequenceItem("inline", 5, unmeasurable), audioSequenceItem("file", 6, fit)}
	projected := compact.CloneItems(history)
	tooLong := &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, AudioInputErrorKind: string(codexapi.AudioInputRecordingTooLong)}
	if trim, ok := audioInlineRejectedClip(history, projected, compact.FileAudioDurations{"file_fit": 10}, tooLong, turn.SamplingAudioRecoveryInfo{}); ok || trim != nil {
		t.Fatalf("unmeasurable inline clip with a competing clip must not be treated as overlong: %#v/%v", trim, ok)
	}
	fileClip := compact.ContentPart{Type: "input_audio", FileID: "file_over"}
	history = []compact.Item{audioSequenceItem("inline", 5, compact.ContentPart{Type: "input_audio", AudioURL: wavDataURLWithSamples(t, 24_000)}), audioSequenceItem("file", 6, fileClip)}
	projected = compact.CloneItems(history)
	durations := compact.FileAudioDurations{"file_over": 21 * 60}
	if audioResponsesSamples(fileClip, durations) <= audioutil.MaxResponsesAudioSamples {
		t.Fatal("measured 21-minute file audio must remain overlong")
	}
	trim, ok := audioInlineRejectedClip(history, projected, durations, tooLong, turn.SamplingAudioRecoveryInfo{})
	if ok || trim != nil {
		t.Fatalf("overlong file candidate must compete with inline candidate: %#v/%v", trim, ok)
	}
	fileOnlyHistory := []compact.Item{audioSequenceItem("file", 6, fileClip)}
	if trim, ok := audioInlineRejectedClip(fileOnlyHistory, compact.CloneItems(fileOnlyHistory), durations, tooLong, turn.SamplingAudioRecoveryInfo{}); ok || trim != nil {
		t.Fatalf("file-only candidate cannot be removed as inline: %#v/%v", trim, ok)
	}
}

func TestAudioOpaqueCheckpointReadsHarnessMetadataLikeRust(t *testing.T) {
	wav := wavDataURLWithSamples(t, 24_000)
	inline := compact.ContentPart{Type: "input_audio", AudioURL: wav}
	item := audioSequenceItem("inline", 5, inline)
	checkpoint := compact.Item{Type: "compaction", Data: map[string]any{
		"encrypted_content": "opaque",
		"harness_metadata":  map[string]any{"compaction_without_file_error_sources": true},
	}}
	if audioHasOpaqueCheckpoint([]compact.Item{checkpoint, item}) {
		t.Fatal("clear checkpoint with harness metadata must not block inline removal")
	}
	checkpoint.Data = map[string]any{"encrypted_content": "opaque"}
	if !audioHasOpaqueCheckpoint([]compact.Item{checkpoint, item}) {
		t.Fatal("checkpoint without harness metadata must block inline removal")
	}
	checkpoint.Data = map[string]any{"encrypted_content": "opaque", "harness_metadata": map[string]any{"compaction_without_file_error_sources": false}}
	if !audioHasOpaqueCheckpoint([]compact.Item{checkpoint, item}) {
		t.Fatal("explicit false clear marker must block inline removal")
	}
}

func TestAudioRecoveryUsesPreparedSnapshotNotLiveHistoryLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), Turns: turn.NewTurnService(), ThreadStatus: NewThreadStatusManager(), Models: audioCapableModels()})
	defer router.Close()
	turnStart := uint64(1)
	record := &session.Record{ID: "thread-audio-recovery", Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-audio"}}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	wav := wavDataURLWithSamples(t, 24_000)
	if _, err := router.runtimeAppendItems("thread-audio-recovery", []session.Item{{
		ID: "inline", Type: "message", Role: "user",
		Content: []session.ContentPart{{Type: "input_audio", AudioURL: wav}},
	}}); err != nil {
		t.Fatal(err)
	}
	controller := router.newAudioRecoveryController("thread-audio-recovery", "turn-audio", &turn.TurnStartParams{ThreadID: "thread-audio-recovery"}, &appTurnRunConfig{Model: "gpt-audio"}, turnStart, nil, nil)
	controller.Prepare([]any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_audio", "audio_url": wav}}}})
	// A steer appends live history after the provider received the request.
	if _, err := router.runtimeAppendItems("thread-audio-recovery", []session.Item{{
		ID: "steer", Type: "message", Role: "user", Text: "late steer",
		Content: []session.ContentPart{{Type: "input_text", Text: "late steer"}},
	}}); err != nil {
		t.Fatal(err)
	}
	recrErr := &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, AudioInputErrorKind: string(codexapi.AudioInputRecording)}
	replacement, removed, err := controller.Recover(context.Background(), recrErr, turn.SamplingAudioRecoveryInfo{CanRetry: true})
	if err != nil || replacement != nil || !removed {
		t.Fatalf("Recover() = replacement:%#v removed:%v err:%v, want terminal inline removal", replacement, removed, err)
	}
	updated, err := store.Read(session.ThreadID("thread-audio-recovery"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	foundSteer := false
	for _, item := range updated.Items {
		if item.ID == "steer" || item.Text == "late steer" {
			foundSteer = true
		}
		for _, part := range item.Content {
			if part.AudioURL == wav {
				t.Fatalf("rejected inline audio survived: %#v", updated.Items)
			}
		}
	}
	if !foundSteer {
		t.Fatalf("live suffix appended after submit was dropped: %#v", updated.Items)
	}
}

func TestAudioRecoveryStalePreparedSnapshotIsNotInstalledLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), Turns: turn.NewTurnService(), ThreadStatus: NewThreadStatusManager(), Models: audioCapableModels()})
	defer router.Close()
	record := &session.Record{ID: "thread-audio-stale", Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-audio"}}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	wav := wavDataURLWithSamples(t, 24_000)
	if _, err := router.runtimeAppendItems("thread-audio-stale", []session.Item{{
		ID: "inline", Type: "message", Role: "user",
		Content: []session.ContentPart{{Type: "input_audio", AudioURL: wav}},
	}}); err != nil {
		t.Fatal(err)
	}
	controller := router.newAudioRecoveryController("thread-audio-stale", "turn-audio", &turn.TurnStartParams{ThreadID: "thread-audio-stale"}, &appTurnRunConfig{Model: "gpt-audio"}, 1, nil, nil)
	controller.Prepare(nil)
	// A concurrent rewrite replaces the submitted target item before rejection.
	if _, err := router.runtimeMutateThreadItems(session.ThreadID("thread-audio-stale"), func(items []session.Item) (bool, error) {
		for i := range items {
			if items[i].ID == "inline" {
				items[i].Content = []session.ContentPart{{Type: "input_text", Text: "rewritten by steer"}}
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
	recrErr := &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, AudioInputErrorKind: string(codexapi.AudioInputRecording)}
	_, removed, err := controller.Recover(context.Background(), recrErr, turn.SamplingAudioRecoveryInfo{CanRetry: true})
	if err != nil || removed {
		t.Fatalf("stale snapshot must not install: removed=%v err=%v", removed, err)
	}
}

func TestAudioSessionRejectedClearCheckpointAttributionLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), Models: audioCapableModels()})
	defer router.Close()
	record := &session.Record{ID: "thread-clear", Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-audio"}}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	items := []any{
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_audio", "file_id": "file_a"}}},
		map[string]any{
			"type": "compaction", "encrypted_content": "clear",
			"harness_metadata": map[string]any{"compaction_without_file_error_sources": true},
		},
	}
	err := router.attributeRejectedAudio(context.Background(), "thread-clear", items, &codexapi.APIError{Kind: codexapi.ErrorInvalidAudioInput, AudioInputErrorKind: string(codexapi.AudioInputRecording)})
	_ = err
	if !router.rejectedAudioFileIDs("thread-clear").Has("file_a") {
		t.Fatal("clear checkpoint with harness metadata should still allow attribution")
	}
}
