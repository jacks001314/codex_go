package turn

import (
	"strings"
	"sync"

	"codex_go/tool"
)

// inputOrigin mirrors Rust's session::InputOrigin (#65370). Accepted input can
// authorize a tool call, transcript-only input constrains the source without
// authorizing one, and mixed sources make the attribution ambiguous. The record
// stays in memory and never enters model or connector requests.
type inputOrigin struct {
	recorded   bool
	transcript bool
	origin     tool.NativeRealtimeOrigin
}

func acceptedInputOrigin(origin tool.NativeRealtimeOrigin) inputOrigin {
	return inputOrigin{recorded: true, origin: origin}
}

func transcriptInputOrigin(origin tool.NativeRealtimeOrigin) inputOrigin {
	return inputOrigin{recorded: true, transcript: true, origin: origin}
}

// unknownInputOrigin mirrors Rust's `InputOrigin::UNKNOWN`: raw steers can
// imitate any context wrapper and have no verified source.
var unknownInputOrigin = acceptedInputOrigin(tool.NativeRealtimeOrigin{})

// RecoveryTurnTrigger is the turn trigger of a turn continued from a recovered
// interrupted turn (Rust `TurnStartKind::Recovery`). That input is already in
// model history, so tool attribution starts ambiguous (Rust #65370).
const RecoveryTurnTrigger = "daemon_recovery"

// record merges a newly committed input into the turn's attribution, mirroring
// Rust's `InputOrigin::record`.
func (o inputOrigin) record(next inputOrigin) inputOrigin {
	if !o.recorded {
		return next
	}
	if o.origin != next.origin {
		return unknownInputOrigin
	}
	if !o.transcript {
		return o
	}
	return next
}

// forTools reports the attribution a tool call may assume. Transcript-only input
// cannot authorize a tool, so it reports ambiguous.
func (o inputOrigin) forTools() tool.NativeRealtimeOrigin {
	if !o.recorded || o.transcript {
		return tool.NativeRealtimeOrigin{}
	}
	return o.origin
}

// recordedInput reports whether the origin came from a classified input. A drain
// without stored attribution leaves the turn's record untouched.
func (o inputOrigin) recordedInput() bool {
	return o.recorded
}

// SteerOrigin is the attribution of one accepted steer input, i.e. Rust's
// `UserInputMetadata.native_realtime_origin` (#65370).
type SteerOrigin = inputOrigin

// AcceptedSteerOrigin classifies an accepted steer. A host-attested handoff names
// its media call and plain typed input stays typed, while an injection carries no
// origin at all and therefore stays ambiguous.
func AcceptedSteerOrigin(handoffProvenance map[string]any) SteerOrigin {
	if len(handoffProvenance) > 0 {
		return acceptedInputOrigin(tool.VoiceRealtimeOrigin(handoffProvenanceMediaCallID(handoffProvenance)))
	}
	return acceptedInputOrigin(tool.NativeRealtimeOrigin{Kind: tool.NativeRealtimeOriginTyped})
}

// turnStartInputOrigin mirrors Rust's `user_input_metadata` (#65370): an accepted
// realtime handoff carries its admission's origin, a realtime-triggered prompt
// without an attested media call is ambiguous, and anything else is typed input.
func turnStartInputOrigin(turnTrigger string, handoffProvenance map[string]any) inputOrigin {
	if strings.EqualFold(strings.TrimSpace(turnTrigger), RecoveryTurnTrigger) {
		// Rust TurnStartKind::Recovery: recovered prompts are already in model
		// history, but their live provenance cannot be renewed, so a later steer must
		// not reinterpret the recovered input.
		return unknownInputOrigin
	}
	if len(handoffProvenance) > 0 {
		return acceptedInputOrigin(tool.VoiceRealtimeOrigin(handoffProvenanceMediaCallID(handoffProvenance)))
	}
	if strings.EqualFold(strings.TrimSpace(turnTrigger), "realtime") {
		return acceptedInputOrigin(tool.NativeRealtimeOrigin{})
	}
	return acceptedInputOrigin(tool.NativeRealtimeOrigin{Kind: tool.NativeRealtimeOriginTyped})
}

// handoffProvenanceMediaCallID reads the media call id of an accepted handoff.
// Only a host that attested its media connection records one, and an unusable id
// still collapses to ambiguous, exactly like Rust's `AttestedHandoffSource`
// without a live media call.
func handoffProvenanceMediaCallID(provenance map[string]any) string {
	value, _ := provenance["media_call_id"].(string)
	return value
}

// inputOriginTracker is the turn-wide attribution shared by the turn runtime and
// its dispatchers. Rust keeps the same state in the turn context's extension data
// so input committed between model attempts is visible to the next attempt's tool
// calls (Rust #65370).
type inputOriginTracker struct {
	mu     sync.Mutex
	origin inputOrigin
}

// reset seeds a fresh turn's attribution. Rust builds a new turn context per
// turn, so an earlier turn's record must not merge into this one.
func (t *inputOriginTracker) reset(next inputOrigin) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.origin = next
	t.mu.Unlock()
}

func (t *inputOriginTracker) record(next inputOrigin) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.origin = t.origin.record(next)
	t.mu.Unlock()
}

func (t *inputOriginTracker) forTools() tool.NativeRealtimeOrigin {
	if t == nil {
		return tool.NativeRealtimeOrigin{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.origin.forTools()
}
