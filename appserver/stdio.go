package appserver

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"codex_go/session"
)

type StdioServer struct {
	router *RuntimeRouter
}

type StdioOptions struct {
	CodexHome      string
	StoreRoot      string
	RuntimeOptions *RuntimeRouterOptions
}

func NewStdioServer(router *RuntimeRouter) *StdioServer {
	// Rust stamps `rpc.transport = "stdio"` on the request span.
	router.SetRequestTransport("stdio")
	return &StdioServer{router: router}
}

func NewDefaultStdioServer(options *StdioOptions) *StdioServer {
	if options == nil {
		options = &StdioOptions{}
	}
	codexHome := strings.TrimSpace(options.CodexHome)
	if codexHome == "" {
		codexHome = ".gcode"
	}
	storeRoot := strings.TrimSpace(options.StoreRoot)
	if storeRoot == "" {
		storeRoot = filepath.Join(codexHome, "sessions")
	}
	store := session.NewStore(storeRoot)
	prepared, ownedStateRuntime, err := prepareSharedStateRuntime(context.Background(), codexHome, options.RuntimeOptions)
	if ownedStateRuntime != nil {
		prepared.closeStateRuntimeOnRouterClose = true
	}
	if prepared != nil && prepared.logDBInstallation != nil {
		prepared.closeLogDBInstallationOnRouterClose = true
	}
	router := NewDefaultRuntimeRouterWithOptions(store, codexHome, prepared)
	router.startupErr = err
	return NewStdioServer(router)
}

func (s *StdioServer) Serve(stdin io.Reader, stdout io.Writer) error {
	if s == nil || s.router == nil {
		return errors.New("app-server stdio router is not configured")
	}
	defer s.router.Close()
	if err := s.router.StartupError(); err != nil {
		return err
	}
	return serveJSONLineConnection(s.router, stdin, stdout)
}

// stdioShutdownWatchdogTimeout bounds app-server teardown after EOF or SIGTERM
// (Rust #44523).
const stdioShutdownWatchdogTimeout = 45 * time.Second

// ServeWithShutdown runs the standalone app-server stdio connection with
// EOF/SIGTERM cleanup and a bounded shutdown watchdog. On Unix, SIGTERM cancels
// the connection so cleanup runs (owned commands terminate, session-end hooks
// execute); if teardown stalls past the watchdog the process exits with status
// 1 instead of hanging.
func (s *StdioServer) ServeWithShutdown(stdin io.Reader, stdout io.Writer) error {
	if s == nil || s.router == nil {
		return errors.New("app-server stdio router is not configured")
	}
	if err := s.router.StartupError(); err != nil {
		return err
	}
	watchdog := &stdioShutdownWatchdog{timeout: stdioShutdownWatchdogTimeout}
	defer watchdog.disarm()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopSignals := installStdioShutdownSignals(ctx, cancel, watchdog.arm)
	defer stopSignals()
	err := serveJSONLineConnectionContext(s.router, ctx, stdin, stdout, watchdog.arm)
	s.router.Close()
	return err
}

type stdioShutdownWatchdog struct {
	timeout time.Duration
	// onTimeout overrides the default exit behavior in tests.
	onTimeout func()

	mu       sync.Mutex
	timer    *time.Timer
	disarmed bool
}

// arm starts the shutdown deadline. The first EOF or SIGTERM wins so a later
// signal never extends the deadline.
func (w *stdioShutdownWatchdog) arm() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.disarmed || w.timer != nil {
		return
	}
	w.timer = time.AfterFunc(w.timeout, func() {
		if w.onTimeout != nil {
			w.onTimeout()
			return
		}
		fmt.Fprintln(os.Stderr, "app-server shutdown timed out; exiting")
		os.Exit(1)
	})
}

// disarm stops the deadline once teardown finished. The deadline only guards
// shutdown work: a timer left running after Serve returns would terminate the
// hosting process (or a test binary running later tests) even though shutdown
// already completed.
func (w *stdioShutdownWatchdog) disarm() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.disarmed = true
	if w.timer != nil {
		w.timer.Stop()
	}
}

// fileReadResponseBufferSize batches the small chunks emitted by the streaming
// base64 encoder (Rust #62599's FILE_RESPONSE_BUFFER_SIZE).
const fileReadResponseBufferSize = 64 * 1024

// streamableFileReadResponse reports the fs/readFile response and bytes a
// stdio write can stream instead of eagerly encoding them (Rust #62599).
func streamableFileReadResponse(value any) (*Response, []byte, bool) {
	response, ok := value.(*Response)
	if !ok || response == nil || response.Error != nil {
		return nil, nil, false
	}
	file, ok := response.Result.(*ReadFileResponse)
	if !ok || file == nil || len(file.Data) == 0 {
		return nil, nil, false
	}
	return response, file.Data, true
}

// writeStreamedFileReadResponse writes an OK fs/readFile response as
// `{"id":...,"result":{"dataBase64":"..."}}` without materializing the encoded
// payload. The caller holds the connection's write lock.
func writeStreamedFileReadResponse(out io.Writer, response *Response, data []byte) error {
	envelope, err := json.Marshal(struct {
		JSONRPC string    `json:"jsonrpc,omitempty"`
		ID      RequestID `json:"id"`
	}{JSONRPC: response.JSONRPC, ID: response.ID})
	if err != nil {
		return err
	}
	if len(envelope) == 0 || envelope[len(envelope)-1] != '}' {
		return errors.New("fs/readFile response envelope is not an object")
	}
	buffered := bufio.NewWriterSize(out, fileReadResponseBufferSize)
	if _, err := buffered.Write(envelope[:len(envelope)-1]); err != nil {
		return err
	}
	if _, err := buffered.WriteString(`,"result":{"dataBase64":"`); err != nil {
		return err
	}
	encoder := base64.NewEncoder(base64.StdEncoding, buffered)
	if _, err := encoder.Write(data); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	if _, err := buffered.WriteString("\"}}\n"); err != nil {
		return err
	}
	return buffered.Flush()
}

func serveJSONLineConnection(router *RuntimeRouter, stdin io.Reader, stdout io.Writer) error {
	return serveJSONLineConnectionContext(router, context.Background(), stdin, stdout, nil)
}

// serveJSONLineConnectionContext serves a JSON-line connection until stdin
// reaches EOF or ctx is cancelled (Rust #44523). onShutdown runs once when the
// read loop ends so callers can arm a bounded shutdown watchdog before cleanup.
func serveJSONLineConnectionContext(router *RuntimeRouter, ctx context.Context, stdin io.Reader, stdout io.Writer, onShutdown func()) error {
	if router == nil {
		return errors.New("app-server json-line router is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	connectionID := "stdio"
	connectionCtx, cancelConnection := context.WithCancel(ctx)
	defer cancelConnection()
	var writeMu sync.Mutex
	var errMu sync.Mutex
	var writeErr error
	setWriteErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		defer errMu.Unlock()
		if writeErr == nil {
			writeErr = err
		}
	}
	writeJSONLine := func(value any) error {
		// Rust #62599: stream an fs/readFile payload instead of allocating the
		// base64 string and a complete JSON frame before writing.
		if response, data, ok := streamableFileReadResponse(value); ok {
			writeMu.Lock()
			defer writeMu.Unlock()
			return writeStreamedFileReadResponse(stdout, response, data)
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = stdout.Write(append(data, '\n'))
		return err
	}
	router.SetNotificationSink(connectionNotificationSink{
		connectionID: connectionID,
		send: func(notification *Notification) {
			setWriteErr(writeJSONLine(notification))
		},
	})
	router.SetDeferredGoalNotifications(true)
	defer router.SetDeferredGoalNotifications(false)
	router.SetServerRequestSink(connectionServerRequestSink{
		connectionID: connectionID,
		router:       router,
		send: func(request *ServerRequest) {
			setWriteErr(writeJSONLine(request))
		},
	})
	defer router.SetNotificationSink(nil)
	defer router.SetServerRequestSink(nil)

	var requests sync.WaitGroup
	requestSeq := 0
	started := make(chan struct{})
	close(started)
	lineCh := make(chan string)
	scanErrCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			select {
			case lineCh <- scanner.Text():
			case <-ctx.Done():
				scanErrCh <- nil
				return
			}
		}
		scanErrCh <- scanner.Err()
	}()
	var scanErr error
readLoop:
	for {
		select {
		case <-ctx.Done():
			break readLoop
		case err := <-scanErrCh:
			scanErr = err
			break readLoop
		case rawLine := <-lineCh:
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			response, request := decodeJSONLineWithConnection(router, connectionID, []byte(line))
			if request == nil {
				if response != nil {
					setWriteErr(writeJSONLine(response))
					if typed, ok := response.(*Response); ok {
						for _, effect := range typed.SideEffects {
							effect()
						}
					}
				}
				continue
			}
			request.ConnectionID = connectionID
			request.hostContext = connectionCtx
			requestSeq++
			request.deferredNotificationScope = fmt.Sprintf("%s#%d", connectionID, requestSeq)
			if admitErr := router.admitDispatchedRequest(request); admitErr != nil {
				setWriteErr(writeJSONLine(turnAdmissionErrorResponse(request, admitErr)))
				continue
			}
			waitForPrevious := started
			started = make(chan struct{})
			startedForRequest := started
			requests.Add(1)
			go func(request *Request) {
				defer requests.Done()
				defer request.releaseTurnAdmission()
				<-waitForPrevious
				if processID := commandExecProcessIDForStdioOrdering(request); processID != "" {
					go func() {
						waitForCommandExecRegistration(router, processID, 500*time.Millisecond)
						close(startedForRequest)
					}()
				} else if request.Method != MethodInitialize {
					close(startedForRequest)
				}
				response := router.Handle(request)
				if request.Method == MethodInitialize {
					close(startedForRequest)
				}
				if response != nil {
					setWriteErr(writeJSONLine(response))
					for _, effect := range response.SideEffects {
						effect()
					}
					// Rust writes the thread/goal/* response before the
					// thread/goal/updated|cleared notification; flush any
					// notifications the handler deferred so they follow their
					// response on the wire.
					for _, notification := range router.FlushDeferredNotificationsForRequest(request) {
						setWriteErr(writeJSONLine(notification))
					}
					if request.Method == MethodInitialize && response.Error == nil {
						// Rust finish_json_initialize: targeted startup messages,
						// then registration, and only then broadcast eligibility
						// (#65738).
						if notification := router.initializeRemoteControlStatusNotification(); notification != nil {
							setWriteErr(writeJSONLine(notification))
						}
						router.notifyWorkspaceRoutingToConnection(connectionID)
						router.openConnectionBroadcasts(connectionID)
					}
				}
			}(request)
		}
	}
	if onShutdown != nil {
		onShutdown()
	}
	// EOF ends this connection just like a SIGTERM cancellation. Cancel the
	// request scope before draining so a pending startup persistence acquisition
	// hands off its guard instead of blocking the connection forever (Rust #70552).
	cancelConnection()
	// Close turn admission before waiting for in-flight requests so automatic
	// continuations cannot start new work while the connection drains
	// (Rust #43959). Active turns keep running until Router.Close.
	router.BeginDraining()
	// A pending remote-control enrollment must stop before RPC drain, otherwise
	// it keeps the process and its thread writers alive after stdio EOF
	// (Rust #42668).
	router.CancelRemoteControlOperations()
	// Rust releases user-verification ownership when the transport closes, not
	// after unrelated RPC handlers drain (#43715).
	router.releaseUserVerificationConnection(connectionID)
	requests.Wait()
	router.ConnectionClosed(connectionID)
	if scanErr != nil {
		return scanErr
	}
	errMu.Lock()
	defer errMu.Unlock()
	return writeErr
}

func (s *StdioServer) handleLine(data []byte) any {
	response, request := decodeJSONLine(s.router, data)
	if request == nil {
		return response
	}
	return s.router.Handle(request)
}

func (s *StdioServer) decodeLine(data []byte) (any, *Request) {
	return decodeJSONLine(s.router, data)
}

func decodeJSONLine(router *RuntimeRouter, data []byte) (any, *Request) {
	return decodeJSONLineWithConnection(router, "", data)
}

// stdioMessage is the single JSON-RPC decode of one stdio line. The reader
// classifies the message (client response, notification, or request) and reuses
// the parsed fields for dispatch, so a line is never parsed twice (Rust #65596).
type stdioMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      RequestID        `json:"id"`
	Method  *Method          `json:"method"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Trace   *W3CTraceContext `json:"trace,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *ResponseError   `json:"error,omitempty"`
}

func parseStdioMessage(data []byte) (*stdioMessage, error) {
	var message stdioMessage
	if err := json.Unmarshal(data, &message); err != nil {
		return nil, err
	}
	return &message, nil
}

func decodeJSONLineWithConnection(router *RuntimeRouter, connectionID string, data []byte) (any, *Request) {
	message, err := parseStdioMessage(data)
	if err != nil {
		var envelope struct {
			ID RequestID `json:"id"`
		}
		_ = json.Unmarshal(data, &envelope)
		return ErrorResponse(envelope.ID, requestValidationErrorCode(err), fmt.Sprintf("invalid request: %v", err), nil), nil
	}
	if message.Method == nil {
		if isStdioResponseMessage(message) {
			return resolveStdioResponse(router, connectionID, message), nil
		}
		return invalidStdioRequestResponse(message, fmt.Errorf("%w: method is required", ErrInvalidRequest)), nil
	}
	if message.ID.IsZero() {
		// A client notification has no response and never reaches dispatch.
		return nil, nil
	}
	request := &Request{
		JSONRPC: message.JSONRPC,
		ID:      message.ID,
		Method:  *message.Method,
		Params:  message.Params,
		Trace:   message.Trace,
	}
	if err := request.Validate(); err != nil {
		return invalidStdioRequestResponse(message, err), nil
	}
	return nil, request
}

func invalidStdioRequestResponse(message *stdioMessage, err error) *Response {
	id := RequestID{}
	if message != nil {
		id = message.ID
	}
	return ErrorResponse(id, requestValidationErrorCode(err), fmt.Sprintf("invalid request: %v", err), nil)
}

// resolveStdioResponse consumes a client response for a pending server request.
// The caller already classified the message, so an unknown id is dropped.
func resolveStdioResponse(router *RuntimeRouter, connectionID string, message *stdioMessage) any {
	response := Response{JSONRPC: message.JSONRPC, ID: message.ID, Error: message.Error}
	if len(message.Result) > 0 {
		var result any
		if err := json.Unmarshal(message.Result, &result); err != nil {
			return ErrorResponse(message.ID, JSONRPCInvalidRequestErrorCode, fmt.Sprintf("invalid response: %v", err), nil)
		}
		response.Result = result
	}
	if router != nil {
		router.resolveServerResponseFromConnection(connectionID, &response)
	}
	return nil
}

func commandExecProcessIDForStdioOrdering(request *Request) string {
	if request == nil || request.Method != MethodCommandExec {
		return ""
	}
	var params struct {
		ProcessID          *string `json:"processId,omitempty"`
		TTY                bool    `json:"tty,omitempty"`
		StreamStdin        bool    `json:"streamStdin,omitempty"`
		StreamStdoutStderr bool    `json:"streamStdoutStderr,omitempty"`
	}
	if err := request.DecodeParams(&params); err != nil {
		return ""
	}
	if params.ProcessID == nil || strings.TrimSpace(*params.ProcessID) == "" {
		return ""
	}
	if params.TTY || params.StreamStdin || params.StreamStdoutStderr {
		return strings.TrimSpace(*params.ProcessID)
	}
	return ""
}

func (s *StdioServer) waitForCommandExecRegistration(processID string, timeout time.Duration) {
	waitForCommandExecRegistration(s.router, processID, timeout)
}

func waitForCommandExecRegistration(router *RuntimeRouter, processID string, timeout time.Duration) {
	if router == nil || strings.TrimSpace(processID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := router.requireCommandExec().activeCommandExec(processID); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *StdioServer) handleServerResponseLine(data []byte) (any, bool) {
	return handleServerResponseLine(s.router, data)
}

func handleServerResponseLine(router *RuntimeRouter, data []byte) (any, bool) {
	return handleServerResponseLineFromConnection(router, "", data)
}

func handleServerResponseLineFromConnection(router *RuntimeRouter, connectionID string, data []byte) (any, bool) {
	message, err := parseStdioMessage(data)
	if err != nil || !isStdioResponseMessage(message) {
		return nil, false
	}
	return resolveStdioResponse(router, connectionID, message), true
}

// isStdioResponseMessage reports whether a parsed line answers a pending server
// request: no method, a caller id, and a result or error payload.
func isStdioResponseMessage(message *stdioMessage) bool {
	return message != nil && message.Method == nil && !message.ID.IsZero() &&
		(len(message.Result) > 0 || message.Error != nil)
}
