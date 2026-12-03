package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	codemodev1 "codex_go/codemode/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

// stdioConn adapts a duplex pipe pair to net.Conn so gRPC can run over a host
// process's stdin/stdout (Rust #52723's grpc+stdio transport).
type stdioConn struct {
	reader io.Reader
	writer io.Writer

	closeOnce sync.Once
	closeErr  error
}

func newStdioConn(reader io.Reader, writer io.Writer) *stdioConn {
	return &stdioConn{reader: reader, writer: writer}
}

func (c *stdioConn) Read(buffer []byte) (int, error)  { return c.reader.Read(buffer) }
func (c *stdioConn) Write(buffer []byte) (int, error) { return c.writer.Write(buffer) }

func (c *stdioConn) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		if closer, ok := c.writer.(io.Closer); ok {
			c.closeErr = closer.Close()
		}
		if closer, ok := c.reader.(io.Closer); ok {
			if err := closer.Close(); c.closeErr == nil {
				c.closeErr = err
			}
		}
	})
	return c.closeErr
}

type stdioAddr string

func (a stdioAddr) Network() string { return "stdio" }
func (a stdioAddr) String() string  { return string(a) }

func (c *stdioConn) LocalAddr() net.Addr              { return stdioAddr("stdio-local") }
func (c *stdioConn) RemoteAddr() net.Addr             { return stdioAddr("stdio-remote") }
func (c *stdioConn) SetDeadline(time.Time) error      { return nil }
func (c *stdioConn) SetReadDeadline(time.Time) error  { return nil }
func (c *stdioConn) SetWriteDeadline(time.Time) error { return nil }

// singleConnListener yields one accepted connection (the stdio pipe) to the
// gRPC server.
type singleConnListener struct {
	conn net.Conn
	once sync.Once
	done chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var accepted net.Conn
	l.once.Do(func() { accepted = l.conn })
	if accepted != nil {
		return accepted, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error {
	if l == nil {
		return nil
	}
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *singleConnListener) Addr() net.Addr { return stdioAddr("stdio-listener") }

// RunGrpcStdioHost serves the code-mode host gRPC Transport over stdin/stdout.
func RunGrpcStdioHost(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	server, listener := newGrpcHostServer(ctx)
	// Rust #52723: the host exits when its stdio connection closes. Closing the
	// accepted conn unblocks Accept so Serve returns instead of waiting forever
	// for a replacement connection.
	listener.conn = &connectionCloseNotifier{
		Conn: newStdioConn(stdin, stdout),
		notify: func() {
			_ = listener.Close()
		},
	}
	go func() {
		<-ctx.Done()
		server.Stop()
		_ = listener.Close()
	}()
	err := server.Serve(listener)
	select {
	case <-listener.done:
		if errors.Is(err, net.ErrClosed) || errors.Is(err, grpc.ErrServerStopped) || err == nil {
			return nil
		}
	default:
	}
	return err
}

// RunGrpcTCPHost serves the same gRPC Transport on a TCP listener, matching
// Rust's `--listen grpc://IP:PORT` transport.
func RunGrpcTCPHost(ctx context.Context, address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	return ServeGrpcTCPHost(ctx, listener)
}

// ServeGrpcTCPHost serves the gRPC host on an existing listener until the
// context is cancelled or the server fails.
func ServeGrpcTCPHost(ctx context.Context, listener net.Listener) error {
	if ctx == nil {
		ctx = context.Background()
	}
	server, _ := newGrpcHostServer(ctx)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	var err error
	select {
	case err = <-served:
	case <-ctx.Done():
		server.Stop()
		err = <-served
	}
	if errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func newGrpcHostServer(ctx context.Context) (*grpc.Server, *singleConnListener) {
	ensureGrpcZstdRegistered()
	server := grpc.NewServer(grpcHostServerOptions()...)
	codemodev1.RegisterCodeModeHostServer(server, &grpcStdioHostServer{
		ctx:     ctx,
		metrics: newProcessMetricsSampler(defaultProcessMetricsCollector),
	})
	return server, &singleConnListener{done: make(chan struct{})}
}

// grpcHostServerOptions returns the host server options. The Rust host answers
// HTTP/2 pings and never counts them (tonic/hyper enforce no minimum ping
// interval), so the Go host must not apply gRPC-Go's default policy: that
// policy answers a Rust-aligned 30s idle keepalive with GOAWAY too_many_pings
// after two strikes and kills the transport mid-turn, which surfaces as
// "code-mode remote host unavailable: ... ENHANCE_YOUR_CALM".
func grpcHostServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(ProtocolMaxFrameBytes),
		grpc.MaxSendMsgSize(ProtocolMaxFrameBytes),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			// gRPC-Go replaces a zero MinTime with its five-minute default, which
			// strikes every client keepalive long before the server has been idle
			// that long. A one-second floor is still 30x below the 30s interval
			// both implementations ping at, so an aligned client never strikes
			// while a ping flood is still cut off.
			MinTime:             time.Second,
			PermitWithoutStream: true,
		}),
	}
}

// connectionCloseNotifier closes the single-connection listener when gRPC
// releases the stdio connection.
type connectionCloseNotifier struct {
	net.Conn
	once   sync.Once
	notify func()
}

func (c *connectionCloseNotifier) Close() error {
	err := c.Conn.Close()
	if c.notify != nil {
		c.once.Do(c.notify)
	}
	return err
}

type grpcStdioHostServer struct {
	codemodev1.UnimplementedCodeModeHostServer
	ctx     context.Context
	metrics *processMetricsSampler
}

// GetProcessMetrics reports a bounded host observation without opening a
// session (Rust #57841). A host built without a collector answers UNIMPLEMENTED
// so clients can distinguish unsupported from a failed sample.
func (s *grpcStdioHostServer) GetProcessMetrics(ctx context.Context, _ *codemodev1.GetProcessMetricsRequest) (*codemodev1.GetProcessMetricsResponse, error) {
	if s == nil || s.metrics == nil {
		return nil, status.Error(codes.Unimplemented, "process metrics are unsupported")
	}
	metrics, err := s.metrics.sample(ctx)
	if err != nil {
		return nil, err
	}
	return &codemodev1.GetProcessMetricsResponse{
		ProcessId:               metrics.ProcessID,
		ProcessStartTimeSeconds: metrics.ProcessStartTimeSeconds,
		CpuSecondsTotal:         metrics.CPUSecondsTotal,
		ResidentMemoryBytes:     metrics.ResidentMemoryBytes,
	}, nil
}

// Transport runs the shared code-mode host loop over one framed gRPC stream.
func (s *grpcStdioHostServer) Transport(stream codemodev1.CodeModeHost_TransportServer) error {
	// Rust #57212: compress responses for clients that advertise zstd and keep
	// identity responses for clients that do not.
	_ = grpc.SetSendCompressor(stream.Context(), grpcZstdEncodingName)
	ctx, cancel := context.WithCancel(stream.Context())
	if s.ctx != nil {
		stop := context.AfterFunc(s.ctx, cancel)
		defer stop()
	}
	defer cancel()
	inbound := make(chan ClientToHost, outgoingChannelCapacity)
	readErr := make(chan error, 1)
	go func() {
		defer close(inbound)
		for {
			message, err := stream.Recv()
			if err != nil {
				readErr <- err
				return
			}
			var client ClientToHost
			if err := json.Unmarshal(message.Payload, &client); err != nil {
				readErr <- err
				return
			}
			select {
			case inbound <- client:
			case <-ctx.Done():
				return
			}
		}
	}()
	read := func(message *ClientToHost) (bool, error) {
		select {
		case client, ok := <-inbound:
			if !ok {
				select {
				case err := <-readErr:
					if errors.Is(err, io.EOF) {
						return false, nil
					}
					return false, err
				default:
					return false, nil
				}
			}
			*message = client
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	writer := newGrpcHeartbeatWriter(ctx, stream.Send)
	hostDone := make(chan error, 1)
	go func() {
		hostDone <- runCodemodeHost(ctx, read, writer.write, codemodeHostOptions{
			enforceSessionDelegateLimits: true, sessionHeartbeat: writer.configure,
		})
	}()
	select {
	case err := <-hostDone:
		return err
	case err := <-writer.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
