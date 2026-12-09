// Audio transcripts turn completed speech into ordinary, source-attributed
// Guardian evidence, so they take part in the same delta selection and
// retention as messages and tool results (Rust #63368).

package guardiancontext

import (
	"fmt"
	"strconv"
	"strings"
)

// ConversationTranscriptOptions controls which optional evidence a transcript
// collection admits (Rust ConversationTranscriptOptions).
type ConversationTranscriptOptions struct {
	// IncludeToolOutputs admits tool results; when false a tool audio
	// transcript is dropped instead of being reviewed.
	IncludeToolOutputs bool
}

// AudioTranscriptSource distinguishes the history item that produced completed
// speech.
type AudioTranscriptSource int

const (
	// AudioTranscriptUserInput is speech submitted on a user turn.
	AudioTranscriptUserInput AudioTranscriptSource = iota
	// AudioTranscriptUnavailableUserInput marks a mixed prompt whose recording
	// lies outside the host's transcription scope.
	AudioTranscriptUnavailableUserInput
	// AudioTranscriptToolOutput is speech returned by a tool call.
	AudioTranscriptToolOutput
	// AudioTranscriptStandaloneToolOutput is speech supplied by a named tool
	// result without a preceding call.
	AudioTranscriptStandaloneToolOutput
)

const omittedToolAudioTranscript = "[Transcript omitted for additional tool audio because the result reached its transcript budget.]"

// unavailableUserAudioTranscript is the evidence a mixed prompt gets when the
// host could not transcribe one of its recordings.
const unavailableUserAudioTranscript = "At least one recording on this turn has no transcript."

// AudioTranscript is completed speech paired with the history item that
// produced it (Rust AudioTranscript).
type AudioTranscript struct {
	// Source selects the user-turn or tool-call variant.
	Source AudioTranscriptSource
	// TurnID names the user turn a recording was submitted on. It is read only
	// for AudioTranscriptUserInput.
	TurnID string
	// CallID names the tool call that returned the audio. It is read only for
	// AudioTranscriptToolOutput.
	CallID string
	// Namespace and ToolName identify a standalone result.
	Namespace string
	ToolName  string
	// Text is the completed transcription.
	Text string
	// Omitted distinguishes a transcript-budget omission from completed silence.
	Omitted bool
}

func userAudioTranscriptRole(turnID string) string {
	return fmt.Sprintf("audio transcript (recording submitted on user turn %s)", strconv.Quote(turnID))
}

func unavailableUserAudioTranscriptRole(turnID string) string {
	return fmt.Sprintf("audio unavailable (recording submitted on user turn %s)", strconv.Quote(turnID))
}

func toolAudioTranscriptRole(callID string) string {
	return fmt.Sprintf("tool audio transcript (call %s)", strconv.Quote(callID))
}

func standaloneToolAudioTranscriptRole(namespace, toolName string) string {
	qualified := strings.TrimSpace(toolName)
	if prefix := strings.TrimSpace(namespace); prefix != "" {
		qualified = prefix + "." + qualified
	}
	return fmt.Sprintf("tool audio transcript (tool %s)", strconv.Quote(qualified))
}

// CollectAudioTranscript converts completed speech into one Guardian transcript
// entry. It returns nil for tool audio when tool outputs are excluded and for
// blank transcriptions, matching Rust collect_audio_transcript.
func CollectAudioTranscript(transcript AudioTranscript, options ConversationTranscriptOptions) *ConversationTranscriptEntry {
	var kind ConversationTranscriptEntryKind
	switch transcript.Source {
	case AudioTranscriptUserInput:
		kind = UserAudioTranscriptKind(transcript.TurnID)
	case AudioTranscriptUnavailableUserInput:
		kind = UnavailableUserAudioTranscriptKind(transcript.TurnID)
		transcript.Text = unavailableUserAudioTranscript
	case AudioTranscriptToolOutput:
		if !options.IncludeToolOutputs {
			return nil
		}
		kind = ToolAudioTranscriptKind(transcript.CallID)
	case AudioTranscriptStandaloneToolOutput:
		if !options.IncludeToolOutputs || strings.TrimSpace(transcript.ToolName) == "" {
			return nil
		}
		kind = ConversationTranscriptEntryKind{
			Kind: ConversationTranscriptToolAudio,
			Tool: standaloneToolAudioTranscriptRole(transcript.Namespace, transcript.ToolName),
		}
	default:
		return nil
	}
	if transcript.Omitted {
		transcript.Text = omittedToolAudioTranscript
	}
	if strings.TrimSpace(transcript.Text) == "" {
		return nil
	}
	return &ConversationTranscriptEntry{
		Kind:          kind,
		Text:          transcript.Text,
		OriginalBytes: len(transcript.Text),
	}
}
