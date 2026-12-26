package rollout

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPaginatedRecorderWritesAndResumesOrdinalsLikeRust(t *testing.T) {
	home := t.TempDir()
	recorder, err := NewRecorder(&CreateParams{CodexHome: home, ThreadID: "thread-1", HistoryMode: "paginated"})
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnStarted("turn-1", fixedProjectionTime()); err != nil {
		t.Fatal(err)
	}
	path := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	lines, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || lines[0].Ordinal == nil || *lines[0].Ordinal != 0 || lines[1].Ordinal == nil || *lines[1].Ordinal != 1 {
		t.Fatalf("initial ordinals = %#v, %#v", lines[0].Ordinal, lines[1].Ordinal)
	}
	resumed, err := Resume(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := resumed.AppendTurnComplete("turn-1", fixedProjectionTime(), 0); err != nil {
		t.Fatal(err)
	}
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	lines, _, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 || lines[2].Ordinal == nil || *lines[2].Ordinal != 2 {
		t.Fatalf("resumed ordinal = %#v", lines[2].Ordinal)
	}
}

// Rust #42378: a paginated rollout must resume after a token-count record with
// fractional rate-limit values. Go's Line envelope keeps payloads raw, so the
// decimal numbers survive and the next ordinal continues.
func TestPaginatedResumeAfterFractionalTokenCountLikeRust(t *testing.T) {
	home := t.TempDir()
	recorder, err := NewRecorder(&CreateParams{CodexHome: home, ThreadID: "thread-fractional", HistoryMode: "paginated"})
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendTurnStarted("turn-fractional", fixedProjectionTime()); err != nil {
		t.Fatal(err)
	}
	path := recorder.Path()
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	tokenCount := `{"timestamp":"2026-06-29T01:02:05Z","ordinal":2,"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":130}},"rate_limits":{"primary":{"used_percent":12.5},"secondary":{"used_percent":0.000000000001}}}}` + "\n"
	if _, err := file.WriteString(tokenCount); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, err := Resume(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := resumed.AppendTurnComplete("turn-fractional", fixedProjectionTime(), 0); err != nil {
		t.Fatal(err)
	}
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	lines, parseErrors, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if parseErrors != 0 || len(lines) != 4 {
		t.Fatalf("lines/errors = %d/%d, want 4/0", len(lines), parseErrors)
	}
	if lines[2].Ordinal == nil || *lines[2].Ordinal != 2 || !bytes.Contains(lines[2].Payload, []byte("12.5")) || !bytes.Contains(lines[2].Payload, []byte("0.000000000001")) {
		t.Fatalf("token-count line = %#v payload=%s", lines[2].Ordinal, lines[2].Payload)
	}
	if lines[3].Ordinal == nil || *lines[3].Ordinal != 3 {
		t.Fatalf("resumed ordinal = %#v, want 3", lines[3].Ordinal)
	}
}

func TestSecurityRiskScorePersistsAndLoadsLikeRust(t *testing.T) {
	home := t.TempDir()
	recorder, err := NewRecorder(&CreateParams{CodexHome: home, ThreadID: "thread-risk", HistoryMode: "paginated"})
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendSecurityRiskScore(map[string]float64{
		"command_injection":    0.75,
		"privilege_escalation": 0.4,
	}, fixedProjectionTime()); err != nil {
		t.Fatal(err)
	}
	if err := recorder.AppendSecurityRiskScore(map[string]float64{"out_of_range": 1.5}, fixedProjectionTime()); err == nil {
		t.Fatal("out-of-range risk score should be rejected like Rust")
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	lines, _, err := Load(recorder.Path())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, line := range lines {
		if line.Type != "security_risk_score" || len(line.SecurityRiskScore) == 0 {
			continue
		}
		found = true
		var score struct {
			Scores map[string]float64 `json:"scores"`
		}
		if err := json.Unmarshal(line.SecurityRiskScore, &score); err != nil {
			t.Fatalf("Unmarshal security risk score error = %v", err)
		}
		if score.Scores["command_injection"] != 0.75 || score.Scores["privilege_escalation"] != 0.4 || len(score.Scores) != 2 {
			t.Fatalf("security risk score = %#v", score)
		}
	}
	if !found {
		t.Fatalf("security risk score line not persisted: %#v", lines)
	}
}

func TestSecurityRiskScorePersistsProvenanceLikeRust(t *testing.T) {
	home := t.TempDir()
	recorder, err := NewRecorder(&CreateParams{CodexHome: home, ThreadID: "thread-risk-prov", HistoryMode: "paginated"})
	if err != nil {
		t.Fatal(err)
	}
	callID := "call-42"
	action := json.RawMessage(`{"type":"command","command":"ls"}`)
	if err := recorder.AppendSecurityRiskScoreWithProvenance(map[string]float64{"command_injection": 0.9}, &callID, action, fixedProjectionTime()); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	lines, _, err := Load(recorder.Path())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, line := range lines {
		if line.Type != "security_risk_score" || len(line.SecurityRiskScore) == 0 {
			continue
		}
		found = true
		var score struct {
			Scores    map[string]float64 `json:"scores"`
			CallID    *string            `json:"call_id"`
			Action    json.RawMessage    `json:"action"`
			SampledAt string             `json:"sampled_at"`
		}
		if err := json.Unmarshal(line.SecurityRiskScore, &score); err != nil {
			t.Fatalf("Unmarshal security risk score error = %v", err)
		}
		if score.Scores["command_injection"] != 0.9 {
			t.Fatalf("security risk scores = %#v", score.Scores)
		}
		if score.CallID == nil || *score.CallID != "call-42" {
			t.Fatalf("call_id = %#v, want call-42", score.CallID)
		}
		if string(score.Action) != `{"type":"command","command":"ls"}` {
			t.Fatalf("action = %s", string(score.Action))
		}
		if score.SampledAt == "" {
			t.Fatalf("sampled_at missing")
		}
	}
	if !found {
		t.Fatalf("security risk score line not persisted: %#v", lines)
	}
}

func TestSecurityRiskScoreProvenancePersistsLikeRust(t *testing.T) {
	home := t.TempDir()
	recorder, err := NewRecorder(&CreateParams{CodexHome: home, ThreadID: "thread-risk-prov", HistoryMode: "paginated"})
	if err != nil {
		t.Fatal(err)
	}
	callID := "toolcall-abc123"
	action := json.RawMessage(`{"kind":"cmd","command":"ls","coordinate":{"type":"cmd"}}`)
	if err := recorder.AppendSecurityRiskScoreWithProvenance(
		map[string]float64{"action_risk": 0.9},
		&callID,
		action,
		fixedProjectionTime(),
	); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	lines, _, err := Load(recorder.Path())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, line := range lines {
		if line.Type != "security_risk_score" || len(line.SecurityRiskScore) == 0 {
			continue
		}
		found = true
		var score struct {
			Scores    map[string]float64 `json:"scores"`
			CallID    *string            `json:"call_id"`
			Action    json.RawMessage    `json:"action"`
			SampledAt string             `json:"sampled_at"`
		}
		if err := json.Unmarshal(line.SecurityRiskScore, &score); err != nil {
			t.Fatalf("Unmarshal security risk score error = %v", err)
		}
		if score.Scores["action_risk"] != 0.9 {
			t.Fatalf("security risk score = %#v", score)
		}
		if score.CallID == nil || *score.CallID != callID {
			t.Fatalf("call_id = %v, want %s", score.CallID, callID)
		}
		if len(score.Action) == 0 || !strings.Contains(string(score.Action), "cmd") {
			t.Fatalf("action not preserved: %s", string(score.Action))
		}
		if score.SampledAt == "" {
			t.Fatalf("sampled_at not preserved")
		}
	}
	if !found {
		t.Fatalf("security risk score line not persisted: %#v", lines)
	}
}

func TestReadProjectionStepsDefersRejectedRetryLikeRust(t *testing.T) {
	path := writeProjectionFixture(t, "{not json}\n"+projectionLineJSON(0, "turn-0"))
	steps, nextOffset, err := ReadProjectionSteps(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].Kind != ProjectionLine || steps[0].Ordinal != 0 {
		t.Fatalf("steps = %#v", steps)
	}
	info, _ := os.Stat(path)
	if nextOffset != uint64(info.Size()) {
		t.Fatalf("next offset = %d, want %d", nextOffset, info.Size())
	}
}

func TestReadProjectionStepsSkipsUnknownRecordsAndKeepsOrdinalLikeRust(t *testing.T) {
	path := writeProjectionFixture(t, `{"ordinal":0,"type":"future_item","payload":{}}`+"\n")
	steps, nextOffset, err := ReadProjectionSteps(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Rust #42369: unknown records only advance the byte checkpoint so a valid
	// retry can reuse their ordinal.
	info, _ := os.Stat(path)
	if len(steps) != 0 || nextOffset != uint64(info.Size()) {
		t.Fatalf("steps/offset = %#v/%d", steps, nextOffset)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = file.WriteString(projectionLineJSON(0, "retry") + `{"ordinal":1,"type":"future_item","payload":{}}` + "\n" + projectionLineJSON(2, "turn-2"))
	_ = file.Close()
	steps, nextOffset, err = ReadProjectionSteps(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 3 || steps[0].Ordinal != 0 || steps[1].Kind != ProjectionSkippedOrdinalRange || steps[1].Ordinal != 1 || steps[1].EndOrdinalExclusive != 2 || steps[2].Ordinal != 2 {
		t.Fatalf("steps = %#v", steps)
	}
	info, _ = os.Stat(path)
	if nextOffset != uint64(info.Size()) {
		t.Fatalf("next offset = %d, want %d", nextOffset, info.Size())
	}
}

func TestReadProjectionStepsRecognizesEveryRustRolloutItemWireTypeLikeRust(t *testing.T) {
	// Mirrors Rust RolloutItemWire in codex-rs/history/src/rollout_payload.rs.
	// Every persisted variant must consume its ordinal so a real Rust/Go rollout
	// never manufactures a skipped ordinal range and suppresses turn changes.
	kinds := []string{
		"session_meta",
		"dynamic_tools_updated",
		"response_item",
		"inter_agent_communication",
		"inter_agent_communication_metadata",
		"compacted",
		"turn_context",
		"token_usage_record",
		"world_state",
		"retained_context",
		"security_risk_score",
		"event_msg",
		"realtime_item",
	}
	var contents strings.Builder
	for ordinal, kind := range kinds {
		contents.WriteString(`{"timestamp":"2025-01-01T00:00:00Z","ordinal":` + uintString(uint64(ordinal)) + `,"type":"` + kind + `","payload":{}}` + "\n")
	}
	path := writeProjectionFixture(t, contents.String())
	steps, nextOffset, err := ReadProjectionSteps(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != len(kinds) {
		t.Fatalf("steps = %d, want %d: %#v", len(steps), len(kinds), steps)
	}
	for ordinal, step := range steps {
		if step.Kind != ProjectionLine || step.Ordinal != uint64(ordinal) {
			t.Fatalf("step[%d] = %#v, want ProjectionLine ordinal %d", ordinal, step, ordinal)
		}
		wantType := kinds[ordinal]
		if wantType == "response_item" {
			// The reader canonicalizes a persisted response_item to its in-memory
			// item alias (Rust's ResponseItem wire variant).
			wantType = "item"
		}
		if step.Line == nil || step.Line.Type != wantType {
			t.Fatalf("step[%d] line = %#v, want type %q", ordinal, step.Line, wantType)
		}
	}
	info, _ := os.Stat(path)
	if nextOffset != uint64(info.Size()) {
		t.Fatalf("next offset = %d, want %d", nextOffset, info.Size())
	}
}

func TestReadProjectionStepsSkipsUnexplainedOrdinalGapLikeRust(t *testing.T) {
	path := writeProjectionFixture(t, "{not json}\n"+projectionLineJSON(3, "turn-3"))
	steps, nextOffset, err := ReadProjectionSteps(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The malformed line is skipped and the forward gap becomes a skipped range.
	if len(steps) != 2 || steps[0].Kind != ProjectionSkippedOrdinalRange || steps[0].Ordinal != 0 || steps[0].EndOrdinalExclusive != 3 || steps[1].Kind != ProjectionLine || steps[1].Ordinal != 3 {
		t.Fatalf("steps = %#v", steps)
	}
	info, _ := os.Stat(path)
	if nextOffset != uint64(info.Size()) {
		t.Fatalf("next offset = %d, want %d", nextOffset, info.Size())
	}
}

func TestReadProjectionStepsAdvancesPastBlankAndMalformedLinesLikeRust(t *testing.T) {
	path := writeProjectionFixture(t, "\n \t\r\n{not json}\n")
	steps, nextOffset, err := ReadProjectionSteps(path, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if len(steps) != 0 || nextOffset != uint64(info.Size()) {
		t.Fatalf("steps/offset = %#v/%d", steps, nextOffset)
	}
}

func projectionLineJSON(ordinal uint64, turnID string) string {
	return `{"timestamp":"2025-01-01T00:00:00Z","ordinal":` + uintString(ordinal) + `,"type":"event_msg","payload":{"type":"turn_started","turn_id":"` + turnID + `"}}` + "\n"
}

func uintString(value uint64) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 20)
	for value > 0 {
		digits = append(digits, byte('0'+value%10))
		value /= 10
	}
	for left, right := 0, len(digits)-1; left < right; left, right = left+1, right-1 {
		digits[left], digits[right] = digits[right], digits[left]
	}
	return string(digits)
}

func writeProjectionFixture(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func fixedProjectionTime() time.Time {
	return time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
}
