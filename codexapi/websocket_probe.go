package codexapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// ResponsesWebsocketTrackingHeaders are the allowlisted upgrade headers a
// handshake probe retains for diagnostics. Every other header value can carry
// credentials and is dropped (Rust #57597).
var ResponsesWebsocketTrackingHeaders = []string{
	"x-request-id",
	"x-oai-request-id",
	"cf-ray",
	"x-ms-request-id",
}

// ResponsesWebsocketClose is close-frame evidence captured by a probe. String
// keeps the code and hides the server-supplied reason.
type ResponsesWebsocketClose struct {
	Code   string
	Reason string
}

func (c ResponsesWebsocketClose) String() string {
	return fmt.Sprintf("ResponsesWebsocketClose{code:%s reason:[redacted]}", c.Code)
}

// ResponsesWebsocketProbe is the evidence a successful handshake-only probe
// leaves behind. String redacts the URL and header values.
type ResponsesWebsocketProbe struct {
	URL                string
	Status             int
	Headers            http.Header
	ReasoningIncluded  bool
	ServerModelPresent bool
	ImmediateClose     *ResponsesWebsocketClose
}

func (p *ResponsesWebsocketProbe) String() string {
	if p == nil {
		return "ResponsesWebsocketProbe<nil>"
	}
	return fmt.Sprintf(
		"ResponsesWebsocketProbe{status:%d reasoning_included:%t server_model_present:%t immediate_close:%v url:[redacted] headers:[redacted]}",
		p.Status, p.ReasoningIncluded, p.ServerModelPresent, p.ImmediateClose,
	)
}

// ResponsesWebsocketProbeFailureStage is the failure boundary established by
// typed evidence.
type ResponsesWebsocketProbeFailureStage string

const (
	ResponsesWebsocketProbeFailureStageTLS     ResponsesWebsocketProbeFailureStage = "tls"
	ResponsesWebsocketProbeFailureStageUnknown ResponsesWebsocketProbeFailureStage = "unknown"
)

// ResponsesWebsocketProbeError preserves the underlying probe error together
// with any upgrade evidence received before it. String redacts wire values.
type ResponsesWebsocketProbeError struct {
	Err     error
	Stage   ResponsesWebsocketProbeFailureStage
	Status  int
	Headers http.Header
	// Kind is the terminal provider classification of a rejected upgrade body,
	// when the body carries one (Rust #58434). Diagnostic renderers use it to
	// name the failure without echoing the body.
	Kind APIErrorKind
}

func (e *ResponsesWebsocketProbeError) Error() string {
	return "Responses WebSocket probe failed"
}

func (e *ResponsesWebsocketProbeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *ResponsesWebsocketProbeError) String() string {
	if e == nil {
		return "ResponsesWebsocketProbeError<nil>"
	}
	return fmt.Sprintf("ResponsesWebsocketProbeError{stage:%s status:%d kind:%s error:[redacted] headers:[redacted]}", e.Stage, e.Status, e.Kind)
}

// terminalProviderErrorKindFromResponse classifies a rejected upgrade body with
// the audio validation codes Rust's parse_terminal_provider_error recognizes at
// HTTP 400 (Rust #58434). Only the classification leaves this helper; the body
// never reaches diagnostics.
func terminalProviderErrorKindFromResponse(response *http.Response) APIErrorKind {
	if response == nil || response.Body == nil {
		return ""
	}
	status := response.StatusCode
	if status != http.StatusBadRequest && status != http.StatusForbidden {
		return ""
	}
	// The WebSocket client retains at most the first kilobyte of the body for
	// debugging, so read exactly that prefix.
	body, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	if err != nil {
		return ""
	}
	var payload struct {
		Error struct {
			Code *string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Error.Code == nil {
		return ""
	}
	switch *payload.Error.Code {
	case "audio_too_large", "audio_too_short", "invalid_audio", "invalid_audio_data",
		"invalid_audio_format", "missing_audio_sample_rate":
		if status == http.StatusBadRequest {
			return ErrorInvalidAudioInput
		}
	case "daybreak_red_strong_session_required":
		// Rust #67964: a rejected upgrade can demand a stronger sign-in.
		if status == http.StatusForbidden {
			return ErrorStrongSessionRequired
		}
	}
	return ""
}

// ResponsesWebsocketProbeOptions configures a probe. The dial options carry the
// same headers and TLS/proxy behavior the production connection uses.
type ResponsesWebsocketProbeOptions struct {
	DialOptions           *websocket.DialOptions
	ImmediateCloseTimeout time.Duration
}

// ProbeResponsesWebsocket opens a Responses WebSocket, records the upgrade
// status and allowlisted tracking headers, and waits briefly for an immediate
// close. A read failure after the upgrade still returns those upgrade values in
// the probe error (Rust #57597).
func ProbeResponsesWebsocket(ctx context.Context, endpoint string, options *ResponsesWebsocketProbeOptions) (*ResponsesWebsocketProbe, *ResponsesWebsocketProbeError) {
	if ctx == nil {
		ctx = context.Background()
	}
	var dialOptions *websocket.DialOptions
	grace := time.Duration(0)
	if options != nil {
		dialOptions = options.DialOptions
		grace = options.ImmediateCloseTimeout
	}
	conn, response, err := websocket.Dial(ctx, endpoint, dialOptions)
	if err != nil {
		probeErr := &ResponsesWebsocketProbeError{
			Err:   err,
			Stage: ResponsesWebsocketProbeFailureStageUnknown,
		}
		if response != nil {
			probeErr.Status = response.StatusCode
			probeErr.Headers = AllowlistedWebsocketTrackingHeaders(response.Header)
			probeErr.Kind = terminalProviderErrorKindFromResponse(response)
		}
		if websocketProbeErrorIsTLS(err) {
			probeErr.Stage = ResponsesWebsocketProbeFailureStageTLS
		}
		return nil, probeErr
	}
	status := http.StatusSwitchingProtocols
	headers := http.Header{}
	if response != nil {
		status = response.StatusCode
		headers = AllowlistedWebsocketTrackingHeaders(response.Header)
	}
	probe := &ResponsesWebsocketProbe{
		URL:                endpoint,
		Status:             status,
		Headers:            headers,
		ReasoningIncluded:  HTTPHeaderPresent(responseHeaderOf(response), "x-reasoning-included"),
		ServerModelPresent: HTTPHeaderPresent(responseHeaderOf(response), "openai-model", "x-openai-model"),
	}
	immediateClose, readErr := ResponsesWebsocketImmediateClose(conn, grace)
	_ = conn.Close(websocket.StatusNormalClosure, "probe completed")
	if readErr != nil {
		return nil, &ResponsesWebsocketProbeError{
			Err:     readErr,
			Stage:   ResponsesWebsocketProbeFailureStageUnknown,
			Status:  status,
			Headers: headers,
		}
	}
	probe.ImmediateClose = immediateClose
	return probe, nil
}

// ResponsesWebsocketImmediateClose waits up to grace for a close frame. A
// timeout is not an immediate close; an empty close frame is recorded as code
// 1005 by the WebSocket implementation.
func ResponsesWebsocketImmediateClose(conn *websocket.Conn, grace time.Duration) (*ResponsesWebsocketClose, error) {
	if conn == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	_, _, err := conn.Read(ctx)
	if err == nil {
		return nil, nil
	}
	var closeErr websocket.CloseError
	if errors.As(err, &closeErr) {
		code := int(closeErr.Code)
		if code == 0 {
			code = int(websocket.StatusNoStatusRcvd)
		}
		return &ResponsesWebsocketClose{Code: strconv.Itoa(code), Reason: closeErr.Reason}, nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, nil
	}
	return nil, err
}

// AllowlistedWebsocketTrackingHeaders copies only the request-correlation
// headers a probe may retain.
func AllowlistedWebsocketTrackingHeaders(headers http.Header) http.Header {
	allowlisted := http.Header{}
	for _, name := range ResponsesWebsocketTrackingHeaders {
		for _, value := range headers.Values(name) {
			allowlisted.Add(name, value)
		}
	}
	return allowlisted
}

// HTTPHeaderPresent reports whether any of the named headers carries a value.
func HTTPHeaderPresent(headers http.Header, names ...string) bool {
	for _, name := range names {
		if len(headers.Values(name)) > 0 {
			return true
		}
	}
	return false
}

func responseHeaderOf(response *http.Response) http.Header {
	if response == nil {
		return nil
	}
	return response.Header
}

// websocketProbeErrorIsTLS mirrors Rust's typed TLS classification: the
// WebSocket layer can wrap certificate failures in an I/O error, so the whole
// chain is inspected.
func websocketProbeErrorIsTLS(err error) bool {
	var verificationError *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	var recordHeaderError tls.RecordHeaderError
	return errors.As(err, &verificationError) ||
		errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameError) ||
		errors.As(err, &recordHeaderError)
}

// RedactedWebsocketProbeDebug renders probe evidence without wire values for
// debug logs and doctor output.
func RedactedWebsocketProbeDebug(probe *ResponsesWebsocketProbe) string {
	return strings.TrimSpace(probe.String())
}
