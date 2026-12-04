package tool

const maxMediaCallIDBytes = 256

// NativeRealtimeOriginKind classifies the inputs that prompted a tool call
// (Rust extension_api::NativeRealtimeOrigin, #65370). The zero value is the
// ambiguous arm, matching Rust's #[default].
type NativeRealtimeOriginKind string

const (
	// NativeRealtimeOriginAmbiguous covers mixed, unverified or unattested
	// input: the host cannot tell which attachment prompted the call.
	NativeRealtimeOriginAmbiguous NativeRealtimeOriginKind = ""
	// NativeRealtimeOriginTyped marks ordinary client-typed input.
	NativeRealtimeOriginTyped NativeRealtimeOriginKind = "typed"
	// NativeRealtimeOriginVoice names the media attachment the embedding host
	// attested, never the thread's active connection or a client-selected
	// logical session.
	NativeRealtimeOriginVoice NativeRealtimeOriginKind = "voice"
)

// NativeRealtimeOrigin is the in-memory attribution for a tool call's input.
// It stays out of model and connector requests, so it is never serialized.
type NativeRealtimeOrigin struct {
	Kind        NativeRealtimeOriginKind
	MediaCallID string
}

// VoiceRealtimeOrigin mirrors Rust's input_origin::voice_origin: only a
// non-empty, bounded identifier of ASCII alphanumerics, '-' or '_' can name a
// media call. Anything else stays ambiguous rather than trusting the value.
func VoiceRealtimeOrigin(mediaCallID string) NativeRealtimeOrigin {
	if mediaCallID == "" || len(mediaCallID) > maxMediaCallIDBytes {
		return NativeRealtimeOrigin{}
	}
	for index := 0; index < len(mediaCallID); index++ {
		c := mediaCallID[index]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return NativeRealtimeOrigin{}
		}
	}
	return NativeRealtimeOrigin{Kind: NativeRealtimeOriginVoice, MediaCallID: mediaCallID}
}

// IsVoice reports whether the origin identifies an attested media call.
func (o NativeRealtimeOrigin) IsVoice() bool {
	return o.Kind == NativeRealtimeOriginVoice && o.MediaCallID != ""
}
