package execserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// StreamedFile is a descriptor length and a checked stream beginning with the
// first block. Treat the file as complete only after the stream ends without
// an error (Rust #71239).
type StreamedFile struct {
	Size   uint64
	Stream *binaryFileReadStream
}

// PendingFileRead carries policy inputs produced on one physical connection.
// Resuming the same logical session does not preserve this authorization.
type PendingFileRead struct {
	Context FileReadContext
	client  *Client
	conn    clientConnection
}

// CheckedFileRead is either a started body or inputs for the caller's policy
// engine. Only the second outcome permits a subsequent open.
type CheckedFileRead struct {
	Stream  *StreamedFile
	Pending *PendingFileRead
}

type binaryResponseReceiver struct {
	id       int64
	client   *Client
	conn     clientConnection
	mu       sync.Mutex
	frames   []*binaryFrame
	statuses []RpcCompletion
	events   chan struct{}
	failed   chan error
	deadline time.Time
	once     sync.Once
	failOnce sync.Once
}

func newBinaryResponseReceiver(client *Client, conn clientConnection, id int64, status chan RpcCompletion) *binaryResponseReceiver {
	receiver := &binaryResponseReceiver{
		id: id, client: client, conn: conn,
		events: make(chan struct{}, 1),
		failed: make(chan error, 1), deadline: time.Now().Add(binaryStreamTimeout),
	}
	go func() {
		select {
		case completion := <-status:
			receiver.mu.Lock()
			receiver.statuses = append(receiver.statuses, completion)
			receiver.mu.Unlock()
			select {
			case receiver.events <- struct{}{}:
			default:
			}
		case <-receiver.failed:
		}
	}()
	return receiver
}

func (r *binaryResponseReceiver) deliver(frame *binaryFrame) {
	if r == nil || frame == nil {
		return
	}
	r.mu.Lock()
	if len(r.frames)+len(r.statuses) >= binaryWindow+32 {
		r.mu.Unlock()
		r.fail(errors.New("binary response frame window exceeded"))
		return
	}
	r.frames = append(r.frames, frame)
	r.mu.Unlock()
	select {
	case r.events <- struct{}{}:
	default:
	}
}

func (r *binaryResponseReceiver) complete(completion RpcCompletion) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.statuses = append(r.statuses, completion)
	r.mu.Unlock()
	select {
	case r.events <- struct{}{}:
	default:
	}
}

func (r *binaryResponseReceiver) fail(err error) {
	if r == nil {
		return
	}
	r.failOnce.Do(func() {
		if err == nil {
			err = errors.New("exec-server transport disconnected")
		}
		select {
		case r.failed <- err:
		default:
		}
	})
}

func (r *binaryResponseReceiver) removeFromClient() {
	if r == nil || r.client == nil {
		return
	}
	r.client.removeBinaryPending(r.id, r)
}

func (r *binaryResponseReceiver) cancelAndRelease(ctx context.Context) {
	if r == nil || r.client == nil {
		return
	}
	r.removeFromClient()
	r.client.mu.Lock()
	_, pending := r.client.pending[r.id]
	if pending {
		delete(r.client.pending, r.id)
	}
	current := r.client.conn
	r.client.mu.Unlock()
	if pending && current == r.conn {
		if ctx == nil {
			ctx = context.Background()
		}
		controlCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_ = r.client.writeControlExact(controlCtx, r.conn, false, r.id)
	}
}

func (r *binaryResponseReceiver) sendConsumed(ctx context.Context) {
	if r == nil || r.client == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	controlCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// Credits are best effort: a full writer eventually times out on the
	// producer, while the client must keep draining already ordered frames.
	_ = r.client.writeControlExact(controlCtx, r.conn, true, r.id)
}

func (c *Client) writeControlExact(ctx context.Context, conn clientConnection, consumed bool, id int64) error {
	if c == nil || conn == nil {
		return errors.New("exec-server client is disconnected")
	}
	data, err := encodeStreamControl(consumed, id)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	current := c.conn
	closed := c.closed
	c.mu.Unlock()
	if closed || current != conn {
		return errors.New("executor connection changed during stream control")
	}
	return conn.Write(ctx, data)
}

func (c *Client) removeBinaryPending(id int64, receiver *binaryResponseReceiver) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if current := c.binaryPending[id]; current == receiver {
		delete(c.binaryPending, id)
	}
	c.mu.Unlock()
}

func (c *Client) deliverBinaryFrame(frame *binaryFrame) {
	if c == nil || frame == nil {
		return
	}
	c.mu.Lock()
	receiver := c.binaryPending[frame.ID]
	c.mu.Unlock()
	if receiver == nil {
		// Late frames from a canceled or abandoned stream are discarded.
		return
	}
	receiver.deliver(frame)
}

func isClientBinaryCapableConnection(conn clientConnection) bool {
	_, ok := conn.(clientBinaryFrameConnection)
	return ok
}

func (c *Client) setInitializeBinaryCapability(conn clientConnection, initialized *InitializeResponse) {
	if c == nil {
		return
	}
	_, noiseTransport := conn.(*noiseHarnessClientConnection)
	capable := initialized != nil && initialized.CheckedBinaryFileRead && noiseTransport
	c.mu.Lock()
	c.checkedBinaryFileRead = capable
	c.mu.Unlock()
}

// CheckedBinaryFileRead reports whether the current physical connection
// advertised sandboxed no-follow binary file responses during initialize.
func (c *Client) CheckedBinaryFileRead() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checkedBinaryFileRead && c.conn != nil && isClientBinaryCapableConnection(c.conn)
}

func (c *Client) reserveBinaryCall(ctx context.Context, params *FSReadFileParams) (int64, *binaryResponseReceiver, error) {
	if c == nil {
		return 0, nil, errors.New("exec-server client is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.ensureConnected(ctx); err != nil {
		return 0, nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return 0, nil, errors.New("exec-server client is closed")
	}
	conn := c.conn
	if !c.checkedBinaryFileRead || !isClientBinaryCapableConnection(conn) {
		return 0, nil, errBinaryFileReadUnsupported
	}
	id := c.nextID
	c.nextID++
	responseCh := make(chan RpcCompletion, 1)
	receiver := newBinaryResponseReceiver(c, conn, id, responseCh)
	if c.binaryPending == nil {
		c.binaryPending = map[int64]*binaryResponseReceiver{}
	}
	c.pending[id] = responseCh
	c.binaryPending[id] = receiver
	return id, receiver, nil
}

var errBinaryFileReadUnsupported = errors.New("checked binary file read is unavailable in this environment session")

func (c *Client) writeRequestOnConnection(ctx context.Context, conn clientConnection, data []byte) error {
	if conn == nil {
		return errors.New("exec-server client is disconnected")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	current := c.conn
	closed := c.closed
	c.mu.Unlock()
	if closed || current != conn {
		return errors.New("executor connection changed during binary file request")
	}
	if err := conn.Write(ctx, data); err != nil {
		return c.failTransport(conn, err)
	}
	return nil
}

func (c *Client) startBinaryFileRead(ctx context.Context, conn clientConnection, path string, sandbox *FileSystemSandboxContext, check *EnvironmentConfigReadParams) (*CheckedFileRead, error) {
	if c == nil {
		return nil, errors.New("exec-server client is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if conn != nil {
		c.mu.Lock()
		current := c.conn
		closed := c.closed
		c.mu.Unlock()
		if closed || current != conn {
			return nil, errors.New("executor connection changed during file authorization")
		}
	}
	normalized := FSReadFileParams{
		Path:           path,
		Sandbox:        sandbox,
		FollowSymlinks: boolPtr(false),
		StreamResponse: true,
		CheckConfig:    check,
	}
	wire, err := normalizeFSReadFileParams(&normalized)
	if err != nil {
		return nil, err
	}
	id, receiver, err := c.reserveBinaryCall(ctx, wire)
	if err != nil {
		return nil, err
	}
	if conn != nil && receiver.conn != conn {
		receiver.removeFromClient()
		c.cancelCall(id)
		return nil, errors.New("executor connection changed during file authorization")
	}
	request := clientRequestEnvelope(id, MethodFSReadFile, wire, traceContextFromContext(ctx))
	data, err := json.Marshal(request)
	if err != nil {
		receiver.cancelAndRelease(ctx)
		return nil, err
	}
	if err := c.writeRequestOnConnection(ctx, receiver.conn, data); err != nil {
		receiver.removeFromClient()
		c.cancelCall(id)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, err
	}
	emitExecServerTraceEvent(ctx, execServerRequestEnqueuedEvent, map[string]string{"rpc.method": MethodFSReadFile})

	firstFrame, completion, err := receiver.waitFirst(ctx)
	if err != nil {
		receiver.cancelAndRelease(ctx)
		return nil, err
	}
	if firstFrame == nil {
		if completion.err != nil {
			receiver.removeFromClient()
			return nil, completion.err
		}
		response := completion.response
		if response.Error != nil {
			receiver.removeFromClient()
			return nil, &rpcServerError{Method: MethodFSReadFile, Code: response.Error.Code, Message: response.Error.Message}
		}
		if len(response.Result) == 0 || string(response.Result) == "null" {
			receiver.removeFromClient()
			return nil, errors.New("missing initial binary frame")
		}
		var contextValue FileReadContext
		if err := json.Unmarshal(response.Result, &contextValue); err != nil {
			receiver.removeFromClient()
			return nil, err
		}
		return &CheckedFileRead{Pending: &PendingFileRead{
			Context: contextValue,
			client:  c,
			conn:    receiver.conn,
		}}, nil
	}
	if firstFrame.ContentLength == nil {
		receiver.cancelAndRelease(ctx)
		return nil, errors.New("missing response length")
	}
	if sandbox == nil {
		receiver.cancelAndRelease(ctx)
		return nil, errors.New("unsolicited file body")
	}
	if uint64(len(firstFrame.Data)) > *firstFrame.ContentLength {
		receiver.cancelAndRelease(ctx)
		return nil, errors.New("response exceeded declared length")
	}
	stream := &binaryFileReadStream{
		receiver:  receiver,
		remaining: *firstFrame.ContentLength,
		first:     append([]byte(nil), firstFrame.Data...),
	}
	return &CheckedFileRead{Stream: &StreamedFile{Size: *firstFrame.ContentLength, Stream: stream}}, nil
}

func (c *Client) FSReadFileStreamNegotiated(ctx context.Context, path string, sandbox *FileSystemSandboxContext) (*StreamedFile, error) {
	if c == nil || !c.CheckedBinaryFileRead() {
		return nil, nil
	}
	checked, err := c.startBinaryFileRead(ctx, nil, path, sandbox, nil)
	if err != nil {
		return nil, err
	}
	if checked == nil || checked.Stream == nil {
		return nil, errors.New("unexpected file read context")
	}
	return checked.Stream, nil
}

func (c *Client) FSReadFileStreamChecked(ctx context.Context, path string, check EnvironmentConfigReadParams, sandbox *FileSystemSandboxContext) (*CheckedFileRead, error) {
	if c == nil || !c.CheckedBinaryFileRead() {
		return nil, nil
	}
	return c.startBinaryFileRead(ctx, nil, path, sandbox, &check)
}

// Open consumes the policy decision without retrying or waiting for recovery.
func (p *PendingFileRead) Open(ctx context.Context, sandbox *FileSystemSandboxContext) (*StreamedFile, error) {
	if p == nil || p.client == nil || p.conn == nil {
		return nil, errors.New("file read authorization is incomplete")
	}
	p.client.mu.Lock()
	current := p.client.conn
	closed := p.client.closed
	advertised := p.client.checkedBinaryFileRead
	p.client.mu.Unlock()
	if closed || current != p.conn || !advertised {
		return nil, errors.New("executor connection changed during file authorization")
	}
	checked, err := p.client.startBinaryFileRead(ctx, p.conn, p.Context.Path, sandbox, nil)
	if err != nil {
		return nil, err
	}
	if checked == nil || checked.Stream == nil {
		return nil, errors.New("unexpected file read context")
	}
	return checked.Stream, nil
}

func (r *binaryResponseReceiver) waitFirst(ctx context.Context) (*binaryFrame, RpcCompletion, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	remaining := time.Until(r.deadline)
	if remaining <= 0 {
		return nil, RpcCompletion{}, context.DeadlineExceeded
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	return r.waitEvent(ctx, timer)
}

func (r *binaryResponseReceiver) waitNext(ctx context.Context) (*binaryFrame, RpcCompletion, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	remaining := time.Until(r.deadline)
	if remaining <= 0 {
		return nil, RpcCompletion{}, context.DeadlineExceeded
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	return r.waitEvent(ctx, timer)
}

func (r *binaryResponseReceiver) popEvent() (*binaryFrame, RpcCompletion, error, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.frames) > 0 {
		frame := r.frames[0]
		r.frames = r.frames[1:]
		return frame, RpcCompletion{}, nil, true
	}
	if len(r.statuses) > 0 {
		completion := r.statuses[0]
		r.statuses = r.statuses[1:]
		return nil, completion, nil, true
	}
	return nil, RpcCompletion{}, nil, false
}

func (r *binaryResponseReceiver) waitEvent(ctx context.Context, timer *time.Timer) (*binaryFrame, RpcCompletion, error) {
	for {
		if frame, completion, err, ok := r.popEvent(); ok {
			return frame, completion, err
		}
		select {
		case <-r.events:
		case err := <-r.failed:
			if frame, completion, _, ok := r.popEvent(); ok && frame != nil {
				return frame, completion, nil
			}
			return nil, RpcCompletion{}, err
		case <-ctx.Done():
			return nil, RpcCompletion{}, ctx.Err()
		case <-timer.C:
			return nil, RpcCompletion{}, context.DeadlineExceeded
		}
	}
}

type binaryFileReadStream struct {
	mu        sync.Mutex
	receiver  *binaryResponseReceiver
	remaining uint64
	first     []byte
	done      bool
	err       error
}

func (s *binaryFileReadStream) failLocked(err error) ([]byte, bool, error) {
	s.done = true
	s.err = err
	if s.receiver != nil {
		s.receiver.cancelAndRelease(context.Background())
	}
	return nil, true, err
}

func (s *binaryFileReadStream) finishLocked() ([]byte, bool, error) {
	s.done = true
	if s.receiver != nil {
		s.receiver.removeFromClient()
	}
	return nil, true, nil
}

func (s *binaryFileReadStream) Next(ctx context.Context) ([]byte, bool, error) {
	if s == nil || s.receiver == nil {
		return nil, true, errors.New("file read stream is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil, true, s.err
	}
	if len(s.first) > 0 {
		data := append([]byte(nil), s.first...)
		s.first = nil
		if uint64(len(data)) > s.remaining {
			return s.failLocked(errors.New("response exceeded declared length"))
		}
		s.remaining -= uint64(len(data))
		if s.remaining == 0 {
			// The initial frame may already contain the entire file. We still
			// need the terminal JSON-RPC null to prove completion.
			for {
				frame, completion, err := s.receiver.waitNext(ctx)
				if err != nil {
					return s.failLocked(err)
				}
				if frame != nil {
					return s.failLocked(errors.New("response exceeded declared length"))
				}
				if completion.err != nil {
					return s.failLocked(completion.err)
				}
				response := completion.response
				if response.Error != nil {
					return s.failLocked(&rpcServerError{Method: MethodFSReadFile, Code: response.Error.Code, Message: response.Error.Message})
				}
				if !(len(response.Result) == 0 || string(response.Result) == "null") {
					return s.failLocked(errors.New("incomplete binary response"))
				}
				return data, true, nil
			}
		}
		return data, false, nil
	}
	for {
		if s.remaining > 0 {
			s.receiver.sendConsumed(ctx)
		}
		frame, completion, err := s.receiver.waitNext(ctx)
		if err != nil {
			return s.failLocked(err)
		}
		if frame == nil {
			if completion.err != nil {
				return s.failLocked(completion.err)
			}
			response := completion.response
			if response.Error != nil {
				return s.failLocked(&rpcServerError{Method: MethodFSReadFile, Code: response.Error.Code, Message: response.Error.Message})
			}
			if !(len(response.Result) == 0 || string(response.Result) == "null") {
				return s.failLocked(errors.New("incomplete binary response"))
			}
			if s.remaining != 0 {
				return s.failLocked(io.ErrUnexpectedEOF)
			}
			return s.finishLocked()
		}
		if frame.ContentLength != nil {
			return s.failLocked(errors.New("duplicate initial binary frame"))
		}
		if uint64(len(frame.Data)) > s.remaining {
			return s.failLocked(errors.New("response exceeded declared length"))
		}
		if len(frame.Data) == 0 {
			continue
		}
		s.remaining -= uint64(len(frame.Data))
		return append([]byte(nil), frame.Data...), false, nil
	}
}

func (s *binaryFileReadStream) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return s.err
	}
	s.done = true
	s.err = context.Canceled
	if s.receiver != nil {
		s.receiver.cancelAndRelease(ctx)
	}
	return nil
}

func boolPtr(v bool) *bool { return &v }

var _ = fmt.Sprintf
