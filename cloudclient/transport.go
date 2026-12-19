package cloudclient

// Cloud gRPC requests share one HTTP/2 connection pool (Rust #68992). Status
// metadata is validated before it is trusted: a corrupt status can never
// acknowledge a mutation, it retires the connection that produced it, and only
// the read that observed it retries once on the replacement pool (Rust #68999).
// Diagnostics keep the status shape and correlation ids but never the raw value
// or the socket addresses (Rust #69025).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/net/http2"
	"golang.org/x/net/proxy"
	"google.golang.org/grpc/codes"
)

const (
	grpcFrameHeaderBytes = 5
	cloudConnectTimeout  = 30 * time.Second
	cloudUserAgent       = "codex-cloud-client/go"
	// attachSetupPeek bounds how long setup waits for trailers that are already
	// on their way, so an immediately rejected Attach still retries as setup.
	attachSetupPeek = 25 * time.Millisecond
	// statusDetailsHeader is the native binary details metadata. Tonic panics
	// when it cannot decode the base64, so the encoding is checked first.
	statusDetailsHeader = "grpc-status-details-bin"
)

// errCompressedMessage reports a compressed response message; this client
// negotiates identity encoding only.
var errCompressedMessage = errors.New("cloudclient: compressed gRPC message received")

// readMethod reports whether an RPC only reads Cloud state. Resume, prewarm and
// every mutation may already have been admitted, so only reads retry.
func readMethod(method string) bool {
	switch method {
	case threadServiceReadThreadMethod, threadServiceListThreadsMethod,
		threadServiceListTurnsMethod, threadServiceListItemsMethod:
		return true
	}
	return false
}

// httpPool shares one HTTP/2 connection pool across Cloud requests. A pool
// generation that returned a corrupt gRPC status is retired so later requests
// reconnect, without interrupting streams that are still open.
type httpPool struct {
	endpoint *url.URL
	proxy    *url.URL
	loopback bool
	seed     maphash.Seed

	mu      sync.Mutex
	current *poolGeneration
	closed  bool
}

// poolGeneration is one replaceable connection pool.
type poolGeneration struct {
	transport *http2.Transport
	client    *http.Client
}

func newHTTPPool(endpoint *url.URL) *httpPool {
	pool := &httpPool{
		endpoint: endpoint,
		loopback: endpoint.Scheme == "http",
		seed:     maphash.MakeSeed(),
	}
	if !pool.loopback {
		// Plaintext credentials must never leave loopback through an outbound proxy.
		pool.proxy = endpointProxy(endpoint)
	}
	pool.current = pool.build()
	return pool
}

// endpointProxy resolves the environment proxy for the fixed Cloud origin.
func endpointProxy(endpoint *url.URL) *url.URL {
	proxyURL, err := http.ProxyFromEnvironment(&http.Request{
		URL: &url.URL{Scheme: endpoint.Scheme, Host: endpoint.Host},
	})
	if err != nil {
		return nil
	}
	return proxyURL
}

func (p *httpPool) build() *poolGeneration {
	transport := &http2.Transport{
		ReadIdleTimeout:    keepAliveInterval,
		PingTimeout:        keepAliveTimeout,
		DisableCompression: true,
		DialTLSContext:     p.dial,
	}
	if p.loopback {
		transport.AllowHTTP = true
	} else {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return &poolGeneration{transport: transport, client: &http.Client{Transport: transport}}
}

// dial opens one HTTP/2 connection, tunnelling through the environment proxy
// when the origin is not loopback.
func (p *httpPool) dial(ctx context.Context, network, addr string, config *tls.Config) (net.Conn, error) {
	conn, err := p.dialOrigin(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if p.loopback {
		return conn, nil
	}
	return handshakeHTTP2(ctx, conn, config, addr)
}

func (p *httpPool) dialOrigin(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: cloudConnectTimeout}
	if p.proxy == nil {
		return dialer.DialContext(ctx, network, addr)
	}
	switch strings.ToLower(p.proxy.Scheme) {
	case "socks5", "socks5h":
		return p.dialSocks(ctx, dialer, network, addr)
	case "https":
		conn, err := dialer.DialContext(ctx, network, proxyAddress(p.proxy, "443"))
		if err != nil {
			return nil, err
		}
		tunnel, err := handshakeHTTP2(ctx, conn, &tls.Config{MinVersion: tls.VersionTLS12}, p.proxy.Host)
		if err != nil {
			return nil, err
		}
		return p.connectTunnel(tunnel, addr)
	default:
		conn, err := dialer.DialContext(ctx, network, proxyAddress(p.proxy, "80"))
		if err != nil {
			return nil, err
		}
		return p.connectTunnel(conn, addr)
	}
}

func (p *httpPool) dialSocks(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	var auth *proxy.Auth
	if p.proxy.User != nil {
		password, _ := p.proxy.User.Password()
		auth = &proxy.Auth{User: p.proxy.User.Username(), Password: password}
	}
	proxyDialer, err := proxy.SOCKS5(network, proxyAddress(p.proxy, "1080"), auth, dialer)
	if err != nil {
		return nil, err
	}
	contextDialer, ok := proxyDialer.(proxy.ContextDialer)
	if !ok {
		return proxyDialer.Dial(network, addr)
	}
	return contextDialer.DialContext(ctx, network, addr)
}

// connectTunnel performs the HTTP CONNECT handshake that carries gRPC through
// an outbound proxy.
func (p *httpPool) connectTunnel(conn net.Conn, addr string) (net.Conn, error) {
	if deadline, ok := conn.(interface{ SetDeadline(time.Time) error }); ok {
		_ = deadline.SetDeadline(time.Now().Add(cloudConnectTimeout))
	}
	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Scheme: "https", Host: addr},
		Host:   addr,
		Header: http.Header{"User-Agent": []string{cloudUserAgent}},
	}
	if p.proxy.User != nil {
		password, _ := p.proxy.User.Password()
		request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString(
			[]byte(p.proxy.User.Username()+":"+password)))
	}
	if err := request.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("cloudclient: proxy CONNECT returned %s", response.Status)
	}
	if deadline, ok := conn.(interface{ SetDeadline(time.Time) error }); ok {
		_ = deadline.SetDeadline(time.Time{})
	}
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

func proxyAddress(proxyURL *url.URL, defaultPort string) string {
	if _, _, err := net.SplitHostPort(proxyURL.Host); err == nil {
		return proxyURL.Host
	}
	return net.JoinHostPort(proxyURL.Hostname(), defaultPort)
}

// handshakeHTTP2 completes the TLS handshake and negotiates HTTP/2 with ALPN.
func handshakeHTTP2(ctx context.Context, conn net.Conn, config *tls.Config, addr string) (net.Conn, error) {
	clone := &tls.Config{MinVersion: tls.VersionTLS12}
	if config != nil {
		clone = config.Clone()
	}
	if clone.ServerName == "" {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		clone.ServerName = host
	}
	clone.NextProtos = []string{http2.NextProtoTLS}
	handshakeCtx, cancel := context.WithTimeout(ctx, cloudConnectTimeout)
	defer cancel()
	tlsConn := tls.Client(conn, clone)
	if err := tlsConn.HandshakeContext(handshakeCtx); err != nil {
		conn.Close()
		return nil, err
	}
	return tlsConn, nil
}

// bufferedConn keeps bytes a proxy handshake already read past the response.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(buffer []byte) (int, error) {
	return c.reader.Read(buffer)
}

func (p *httpPool) generation() *poolGeneration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current
}

// retire replaces a pool that returned a corrupt status. The generation that
// produced it is replaced only while it is still the current one, so a late
// response cannot retire a newer connection.
func (p *httpPool) retire(source *poolGeneration) {
	p.mu.Lock()
	if p.closed || p.current != source {
		p.mu.Unlock()
		return
	}
	p.current = p.build()
	p.mu.Unlock()
	source.transport.CloseIdleConnections()
}

func (p *httpPool) close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	generation := p.current
	p.current = nil
	p.mu.Unlock()
	generation.transport.CloseIdleConnections()
	return nil
}

// connectionIdentity is a client-local hash of the socket pair that carried a
// response. A stream keeps the id of the connection that opened it even after
// another request retired the pool.
type connectionIdentity struct {
	id uint64
	ok bool
}

func (p *httpPool) connectionIdentity(local, remote net.Addr) connectionIdentity {
	if local == nil || remote == nil {
		return connectionIdentity{}
	}
	var hash maphash.Hash
	hash.SetSeed(p.seed)
	hash.WriteString(local.Network())
	hash.WriteString(local.String())
	hash.WriteByte(0)
	hash.WriteString(remote.Network())
	hash.WriteString(remote.String())
	return connectionIdentity{id: hash.Sum64(), ok: true}
}

// grpcClient is the Cloud gRPC transport. Every request of one client shares
// the connection pool of its origin.
type grpcClient struct {
	pool        *httpPool
	credentials Credentials
}

// Invoke runs one unary Cloud RPC. A read that observed a malformed status
// retries once on the replacement pool; mutations and Resume never replay.
func (c *grpcClient) Invoke(ctx context.Context, method string, request rawMessage, response *rawMessage) error {
	mutation := !readMethod(method)
	malformed := &atomic.Bool{}
	err := c.invokeOnce(ctx, method, request, response, mutation, malformed)
	if err == nil || mutation || !malformed.Load() {
		return err
	}
	return c.invokeOnce(ctx, method, request, response, mutation, &atomic.Bool{})
}

func (c *grpcClient) invokeOnce(ctx context.Context, method string, request rawMessage, response *rawMessage, mutation bool, malformed *atomic.Bool) error {
	exchange, err := c.pool.begin(ctx, c.credentials, method, request, mutation, malformed)
	if err != nil {
		return err
	}
	defer exchange.close()
	if err := exchange.failure(); err != nil {
		return err
	}
	message, received, err := exchange.reader.next()
	if err != nil {
		return exchange.transportError(err)
	}
	if err := exchange.finish(); err != nil {
		return err
	}
	if !received {
		// A response message is part of both the read and the mutation contract.
		return ErrInvalidResponse
	}
	*response = append((*response)[:0], message...)
	return nil
}

// Close releases the pooled connections of the client.
func (c *grpcClient) Close() error {
	if c == nil || c.pool == nil {
		return nil
	}
	return c.pool.close()
}

// callExchange is one HTTP/2 request/response exchange.
type callExchange struct {
	pool      *httpPool
	source    *poolGeneration
	ctx       context.Context
	method    string
	mutation  bool
	malformed *atomic.Bool

	response  *http.Response
	reader    *grpcFrameReader
	identity  connectionIdentity
	headerIDs []string

	initialStatus    string
	hasInitialStatus bool
	terminal         error
	finished         bool
}

// begin sends one gRPC request and validates the initial metadata. A terminal
// outcome from the initial headers is reported by failure().
func (p *httpPool) begin(ctx context.Context, credentials Credentials, method string, payload rawMessage, mutation bool, malformed *atomic.Bool) (*callExchange, error) {
	source := p.generation()
	if source == nil {
		// A closed client never opens another connection.
		return nil, ErrClientBuild
	}
	request, err := p.newRequest(ctx, credentials, method, payload)
	if err != nil {
		return nil, ErrClientBuild
	}
	exchange := &callExchange{pool: p, source: source, ctx: ctx, method: method, mutation: mutation, malformed: malformed}
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if info.Conn != nil {
			// Capture the socket now so late trailers keep the original connection.
			exchange.identity = p.connectionIdentity(info.Conn.LocalAddr(), info.Conn.RemoteAddr())
		}
	}}
	response, err := source.client.Do(request.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if err != nil {
		return nil, transportFailure(ctx, err)
	}
	exchange.response = response
	exchange.reader = &grpcFrameReader{reader: response.Body}
	exchange.headerIDs = correlationIDs(response.Header)
	validation := validateStatusBlock(response.Header, nil)
	if !validation.present {
		return exchange, nil
	}
	exchange.hasInitialStatus = true
	exchange.initialStatus = validation.values[0]
	switch {
	case validation.malformed:
		exchange.reportMalformed("headers", validation, nil)
		exchange.terminal = &RpcError{Status: RpcStatus{Code: codes.Unknown, Message: "malformed gRPC status"}}
	case validation.code == codes.OK && mutation:
		// Only a final trailer can acknowledge a send. Retire the connection so
		// the unconfirmed response cannot be reused.
		p.retire(source)
		exchange.terminal = ErrInvalidResponse
	case validation.code != codes.OK:
		exchange.terminal = &RpcError{Status: RpcStatus{
			Code: validation.code, Message: validation.message, Details: validation.details,
		}}
	}
	return exchange, nil
}

func (e *callExchange) failure() error {
	return e.terminal
}

// finish drains the response body and validates the final status. Mutations
// require an explicit final status after the response message.
func (e *callExchange) finish() error {
	if e.finished {
		return e.terminal
	}
	e.finished = true
	if e.terminal != nil {
		return e.terminal
	}
	if _, err := io.Copy(io.Discard, e.response.Body); err != nil {
		e.terminal = transportFailure(e.ctx, err)
		return e.terminal
	}
	trailers := e.response.Trailer
	var initial *string
	if e.hasInitialStatus {
		initial = &e.initialStatus
	}
	validation := validateStatusBlock(trailers, initial)
	if validation.malformed {
		e.reportMalformed("trailers", validation, trailers)
		e.terminal = &RpcError{Status: RpcStatus{Code: codes.Unknown, Message: "malformed gRPC status"}}
		return e.terminal
	}
	if !validation.present {
		if e.mutation {
			// A mutation needs an explicit final status; a clean EOF cannot
			// acknowledge a send.
			e.pool.retire(e.source)
			e.terminal = ErrInvalidResponse
			return e.terminal
		}
		e.terminal = &RpcError{Status: RpcStatus{Code: codes.Unknown, Message: "missing gRPC status"}}
		return e.terminal
	}
	if validation.code != codes.OK {
		e.terminal = &RpcError{Status: RpcStatus{
			Code: validation.code, Message: validation.message, Details: validation.details,
		}}
		return e.terminal
	}
	return nil
}

func (e *callExchange) close() {
	if e.response != nil && e.response.Body != nil {
		_ = e.response.Body.Close()
	}
}

func (e *callExchange) transportError(err error) error {
	return transportFailure(e.ctx, err)
}

func (e *callExchange) reportMalformed(location string, validation statusValidation, trailers http.Header) {
	attributes := []any{
		// RPC paths are static constants in this client. Never log the URL.
		"rpc", methodName(e.method),
		"location", location,
		"reason", validation.reason,
		"status_shape", validation.shape,
		"status_bytes", validation.bytes,
		"status_count", validation.count,
		"request_ids", strings.Join(e.headerIDs, ", "),
	}
	if e.identity.ok {
		attributes = append(attributes, "connection_id", e.identity.id)
	}
	if trailers != nil {
		attributes = append(attributes, "trailer_ids", strings.Join(correlationIDs(trailers), ", "))
	}
	slog.Warn("malformed Cloud gRPC status", attributes...)
	e.pool.retire(e.source)
	if e.malformed != nil {
		e.malformed.Store(true)
	}
}

func methodName(method string) string {
	if index := strings.LastIndex(method, "/"); index >= 0 {
		return method[index+1:]
	}
	return method
}

func (p *httpPool) newRequest(ctx context.Context, credentials Credentials, method string, payload rawMessage) (*http.Request, error) {
	target := *p.endpoint
	target.Path = method
	target.RawPath = ""
	body := encodeGRPCFrame(payload)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("content-type", "application/grpc")
	request.Header.Set("te", "trailers")
	request.Header.Set("user-agent", cloudUserAgent)
	request.Header.Set("authorization", "Bearer "+credentials.BearerToken)
	request.Header.Set("chatgpt-account-id", credentials.AccountID)
	return request, nil
}

func encodeGRPCFrame(payload rawMessage) []byte {
	frame := make([]byte, grpcFrameHeaderBytes+len(payload))
	binary.BigEndian.PutUint32(frame[1:grpcFrameHeaderBytes], uint32(len(payload)))
	copy(frame[grpcFrameHeaderBytes:], payload)
	return frame
}

// grpcFrameReader splits a gRPC message stream from an HTTP/2 response body.
type grpcFrameReader struct {
	reader io.Reader
}

// next returns the next response message. received is false when the stream
// ended cleanly, in which case the caller reads the final trailers.
func (r *grpcFrameReader) next() (rawMessage, bool, error) {
	var header [grpcFrameHeaderBytes]byte
	if _, err := io.ReadFull(r.reader, header[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if header[0] != 0 {
		return nil, false, errCompressedMessage
	}
	size := int(binary.BigEndian.Uint32(header[1:grpcFrameHeaderBytes]))
	if size < 0 || size > maxMessageBytes {
		return nil, false, ErrInvalidResponse
	}
	payload := make(rawMessage, size)
	if _, err := io.ReadFull(r.reader, payload); err != nil {
		return nil, false, err
	}
	return payload, true, nil
}

// transportFailure maps a transport error to the Cloud client's error surface.
func transportFailure(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return ErrTimeout
		}
		return &RpcError{Status: RpcStatus{Code: codes.Canceled}}
	}
	if errors.Is(err, ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return ErrTimeout
	}
	if errors.Is(err, context.Canceled) {
		return &RpcError{Status: RpcStatus{Code: codes.Canceled}}
	}
	return &RpcError{Status: RpcStatus{Code: codes.Unavailable, Message: "transport: gRPC transport failed"}}
}

// statusValidation is the parsed shape of one gRPC status block, either the
// initial headers or the final trailers.
type statusValidation struct {
	present   bool
	malformed bool
	reason    string
	shape     string
	bytes     int
	count     int
	values    []string
	code      codes.Code
	message   string
	details   []byte
}

// validateStatusBlock mirrors the native status check: only one well-formed
// status value may be trusted, initial success must agree with the final
// status, and corrupt binary details are refused before they are decoded.
func validateStatusBlock(block http.Header, initial *string) statusValidation {
	if len(block) == 0 {
		return statusValidation{}
	}
	values := block.Values("grpc-status")
	if len(values) == 0 {
		return statusValidation{}
	}
	validation := statusValidation{present: true, count: len(values), values: values}
	status := values[0]
	validation.shape = statusShape(status)
	validation.bytes = len(status)
	var detailsErr error
	if encoded := block.Values(statusDetailsHeader); len(encoded) > 0 {
		details, err := decodeBinaryMetadata(encoded[0])
		validation.details = details
		detailsErr = err
	}
	code, message, parsed := parseGRPCStatus(status, block.Get("grpc-message"))
	switch {
	case initial != nil && (*initial != "0" || status != "0"):
		validation.reason = "conflicting_status"
	case detailsErr != nil:
		validation.reason = "invalid_details"
	case validation.count > 1:
		validation.reason = "multiple_statuses"
	case parsed:
		validation.code = code
		validation.message = message
		return validation
	case canonicalStatusCode(status):
		validation.reason = "invalid_message"
	default:
		validation.reason = "invalid_status"
	}
	validation.malformed = true
	return validation
}

// canonicalStatusCode reports whether value spells a gRPC status code the way
// the native client accepts it.
func canonicalStatusCode(value string) bool {
	if len(value) == 1 {
		return value[0] >= '0' && value[0] <= '9'
	}
	return len(value) == 2 && value[0] == '1' && value[1] >= '0' && value[1] <= '6'
}

func parseGRPCStatus(status string, message string) (codes.Code, string, bool) {
	code, ok := parseStatusCode(status)
	if !ok {
		return codes.Unknown, "", false
	}
	decoded, decodedOK := decodeGRPCMessage(message)
	if !decodedOK {
		// Tonic reports an undecodable message as Unknown, which is
		// indistinguishable from a genuine UNKNOWN status.
		return codes.Unknown, "", false
	}
	return code, decoded, true
}

func parseStatusCode(status string) (codes.Code, bool) {
	number, err := strconv.ParseInt(status, 10, 32)
	if err != nil || number < 0 || number > int64(codes.Unauthenticated) {
		return codes.Unknown, false
	}
	return codes.Code(number), true
}

// decodeGRPCMessage decodes the percent-encoded grpc-message trailer.
func decodeGRPCMessage(message string) (string, bool) {
	if !strings.Contains(message, "%") {
		return message, utf8.ValidString(message)
	}
	var builder strings.Builder
	builder.Grow(len(message))
	for index := 0; index < len(message); index++ {
		if message[index] != '%' {
			builder.WriteByte(message[index])
			continue
		}
		if index+2 >= len(message) {
			return "", false
		}
		value, err := strconv.ParseUint(message[index+1:index+3], 16, 8)
		if err != nil {
			return "", false
		}
		builder.WriteByte(byte(value))
		index += 2
	}
	decoded := builder.String()
	return decoded, utf8.ValidString(decoded)
}

func statusShape(status string) string {
	switch {
	case status == "":
		return "empty"
	case strings.Contains(status, ","):
		return "contains_comma"
	case allDigits(status):
		return "digits"
	case isASCII(status):
		return "non_numeric"
	default:
		return "non_ascii"
	}
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return true
}

func isASCII(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// decodeBinaryMetadata decodes a binary gRPC metadata value.
func decodeBinaryMetadata(value string) ([]byte, error) {
	if decoded, err := base64.StdEncoding.DecodeString(value); err == nil {
		return decoded, nil
	}
	return base64.RawStdEncoding.DecodeString(value)
}

// correlationIDHeaders are the response headers that can identify a request.
var correlationIDHeaders = []string{
	"x-request-id", "x-oai-request-id", "x-openai-request-id", "x-ms-request-id", "cf-ray",
}

// correlationIDs keeps only validated request ids. Bare UUIDs and hex strings
// could be account ids or credentials, even in these headers (Rust #69025).
func correlationIDs(headers http.Header) []string {
	if len(headers) == 0 {
		return nil
	}
	var ids []string
	for _, name := range correlationIDHeaders {
		for _, value := range headers.Values(name) {
			if !validCorrelationID(name, value) {
				continue
			}
			ids = append(ids, name+": "+value)
			break
		}
	}
	return ids
}

func validCorrelationID(name, value string) bool {
	if name == "cf-ray" {
		// A Cloudflare Ray id is 16 hex digits with a datacenter suffix.
		if len(value) != 20 || value[16] != '-' {
			return false
		}
		if !isHex(value[:16]) {
			return false
		}
		for index := 17; index < 20; index++ {
			if value[index] < 'A' || value[index] > 'Z' {
				return false
			}
		}
		return true
	}
	for _, prefix := range []string{"req_", "req-"} {
		trimmed, ok := strings.CutPrefix(value, prefix)
		if ok {
			return len(trimmed) == 32 && isHex(trimmed)
		}
	}
	return false
}

func isHex(value string) bool {
	for index := 0; index < len(value); index++ {
		character := value[index]
		switch {
		case character >= '0' && character <= '9':
		case character >= 'a' && character <= 'f':
		case character >= 'A' && character <= 'F':
		default:
			return false
		}
	}
	return len(value) > 0
}

// grpcStream is one server-streaming Cloud RPC.
type grpcStream struct {
	exchange *callExchange
	messages chan grpcStreamMessage
	done     chan struct{}
	once     sync.Once
	pending  []grpcStreamMessage
}

type grpcStreamMessage struct {
	payload rawMessage
	err     error
	ended   bool
}

// OpenStream starts a server-streaming RPC. Only setup retries a malformed
// status: after hand-off an error ends the stream so the caller can reconnect.
func (c *grpcClient) OpenStream(ctx context.Context, method string, payload rawMessage) (*grpcStream, error) {
	malformed := &atomic.Bool{}
	stream, err := c.openStreamOnce(ctx, method, payload, malformed)
	if err != nil && malformed.Load() {
		return c.openStreamOnce(ctx, method, payload, &atomic.Bool{})
	}
	return stream, err
}

func (c *grpcClient) openStreamOnce(ctx context.Context, method string, payload rawMessage, malformed *atomic.Bool) (*grpcStream, error) {
	exchange, err := c.pool.begin(ctx, c.credentials, method, payload, false, malformed)
	if err != nil {
		return nil, err
	}
	if err := exchange.failure(); err != nil {
		exchange.close()
		return nil, err
	}
	stream := &grpcStream{exchange: exchange, messages: make(chan grpcStreamMessage, 1), done: make(chan struct{})}
	go stream.read()
	// Check for trailers already available at setup without waiting for an idle
	// thread or consuming its first event.
	select {
	case message := <-stream.messages:
		if message.err != nil || message.ended {
			stream.close()
			if message.err != nil {
				return nil, message.err
			}
			return nil, &RpcError{Status: RpcStatus{Code: codes.Unknown, Message: "missing gRPC status"}}
		}
		stream.pending = append(stream.pending, message)
	case <-time.After(attachSetupPeek):
	}
	return stream, nil
}

func (s *grpcStream) read() {
	defer close(s.messages)
	for {
		payload, received, err := s.exchange.reader.next()
		if err != nil {
			s.deliver(grpcStreamMessage{err: s.exchange.transportError(err)})
			return
		}
		if !received {
			if finishErr := s.exchange.finish(); finishErr != nil {
				s.deliver(grpcStreamMessage{err: finishErr})
				return
			}
			s.deliver(grpcStreamMessage{ended: true})
			return
		}
		if !s.deliver(grpcStreamMessage{payload: payload}) {
			return
		}
	}
}

func (s *grpcStream) deliver(message grpcStreamMessage) bool {
	select {
	case s.messages <- message:
		return true
	case <-s.done:
		return false
	}
}

// Recv returns the next streamed message and reports io.EOF once the server
// ended the stream with a final success status.
func (s *grpcStream) Recv() (rawMessage, error) {
	if len(s.pending) > 0 {
		message := s.pending[0]
		s.pending = s.pending[1:]
		if message.err != nil {
			return nil, message.err
		}
		if message.ended {
			return nil, io.EOF
		}
		return message.payload, nil
	}
	message, ok := <-s.messages
	if !ok {
		return nil, io.EOF
	}
	if message.err != nil {
		return nil, message.err
	}
	if message.ended {
		return nil, io.EOF
	}
	return message.payload, nil
}

// Close detaches the stream without answering any approval.
func (s *grpcStream) Close() {
	if s == nil {
		return
	}
	s.close()
}

func (s *grpcStream) close() {
	s.once.Do(func() {
		close(s.done)
		s.exchange.close()
	})
}
