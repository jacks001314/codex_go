package tea

// cloudVoiceUnavailableMessage is the Rust #67743 notice for a voice toggle on
// a Cloud conversation. A hosted conversation owns its realtime call on the
// server, so the local voice helper must not negotiate one from this client.
const cloudVoiceUnavailableMessage = "Voice mode is unavailable in Cloud threads."
