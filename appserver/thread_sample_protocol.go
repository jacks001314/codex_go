package appserver

// Thread sample protocol types (Rust #55339). A sample runs one model request on
// a private ephemeral fork so clients can inspect a hypothetical response
// without changing the source thread.

type ThreadSampleParams struct {
	ThreadID       string `json:"threadId"`
	ExpectedTurnID string `json:"expectedTurnId"`
	Prompt         string `json:"prompt"`
	// Model overrides the model for this sample only (Rust #62419). Omitting it
	// or passing null inherits the source thread's model.
	Model  *string `json:"model,omitempty"`
	Effort *string `json:"effort,omitempty"`
	// ThreadSource overrides the ephemeral fork's thread source (#56364).
	// ThreadSource is a wire string: "user", "subagent", "guardian_review",
	// "memory_consolidation", or a feature name such as
	// "composer_predictions". The default is "thread_sample".
	ThreadSource *string `json:"threadSource,omitempty"`
	TurnTrigger  *string `json:"turnTrigger,omitempty"`
	// ResponsesAPIClientMetadata enriches the sample turn's Responses API
	// turn metadata (#56031). Reserved keys such as turn_trigger cannot
	// override the explicit request fields.
	ResponsesAPIClientMetadata map[string]string `json:"responsesapiClientMetadata,omitempty"`
	// DisableMCP disables MCP servers when the inherited window uses
	// incremental tools on Responses Lite (Rust #57287).
	DisableMCP bool `json:"disableMCP,omitempty"`
	// InterruptOnCancel overrides upstream interruption on cancellation for
	// this sample; nil inherits the parent configuration (Rust #57864).
	InterruptOnCancel *bool `json:"interruptOnCancel,omitempty"`
	// AllowInProgressTurn samples a snapshot of the latest turn while the
	// source keeps running (Rust #60620). The source is not stopped, so pending
	// tool calls may appear as aborted in the copy.
	AllowInProgressTurn bool `json:"allowInProgressTurn,omitempty"`
	// Stream asks for provisional assistant text over `thread/sample/textDelta`
	// before the RPC completes (Rust #65167). The final response stays
	// authoritative: discard provisional text when it carries no text or the
	// request fails.
	Stream bool `json:"stream,omitempty"`
}

type ThreadSampleResponse struct {
	SourceTurnID      string  `json:"sourceTurnId"`
	ResponseID        string  `json:"responseId"`
	Text              *string `json:"text"`
	InputTokens       *int64  `json:"inputTokens"`
	CachedInputTokens *int64  `json:"cachedInputTokens"`
	OutputTokens      *int64  `json:"outputTokens"`
}

type ThreadSampleCancelParams struct {
	RequestID RequestID `json:"requestId"`
}

type ThreadSampleCancelResponse struct{}

// ThreadSampleTextDeltaNotification carries provisional sample text. It is
// delivered only to the connection that issued the `thread/sample` request and
// echoes that request's id so replies stay attributable.
type ThreadSampleTextDeltaNotification struct {
	// RequestID is the id of the `thread/sample` request on this connection.
	RequestID RequestID `json:"requestId"`
	// Delta is provisional text; the final RPC response decides whether the
	// sample is usable.
	Delta string `json:"delta"`
}
