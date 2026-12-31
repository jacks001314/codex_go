package execserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"codex_go/utils"
)

type binaryResponseContextKey struct{}

type binaryResponseContext struct {
	streams *binaryResponseStreams
	write   func(*binaryFrame) error
}

func withBinaryResponseContext(ctx context.Context, streams *binaryResponseStreams, write func(*binaryFrame) error) context.Context {
	return context.WithValue(ctx, binaryResponseContextKey{}, &binaryResponseContext{streams: streams, write: write})
}

func binaryResponseFromContext(ctx context.Context) *binaryResponseContext {
	if ctx == nil {
		return nil
	}
	value, _ := ctx.Value(binaryResponseContextKey{}).(*binaryResponseContext)
	return value
}

type binaryResponseStreams struct {
	mu        sync.Mutex
	active    map[int64]*binaryResponseStream
	outbound  chan struct{}
	cancelAll chan struct{}
	closeOnce sync.Once
}

func newBinaryResponseStreams() *binaryResponseStreams {
	return &binaryResponseStreams{
		active:    map[int64]*binaryResponseStream{},
		outbound:  make(chan struct{}, binaryWindow),
		cancelAll: make(chan struct{}),
	}
}

func binaryResponseStreamsFromContext(ctx context.Context) *binaryResponseStreams {
	if value := binaryResponseFromContext(ctx); value != nil {
		return value.streams
	}
	return nil
}

func (s *binaryResponseStreams) close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() { close(s.cancelAll) })
}

type binaryResponseStream struct {
	id      int64
	streams *binaryResponseStreams
	cancel  chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	credits int
	closed  bool
}

func (s *binaryResponseStreams) reserve(id int64) (*binaryResponseStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.active[id]; exists || len(s.active) >= maxBinaryStreams {
		return nil, requestError(-32600, "response stream unavailable")
	}
	stream := &binaryResponseStream{
		id: id, streams: s, cancel: make(chan struct{}), done: make(chan struct{}),
	}
	s.active[id] = stream
	return stream, nil
}

func (s *binaryResponseStreams) control(control streamControl) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if control.Cancel != nil {
		if stream := s.active[*control.Cancel]; stream != nil {
			delete(s.active, *control.Cancel)
			stream.stop()
		}
		return
	}
	if control.Consumed != nil {
		if stream := s.active[*control.Consumed]; stream != nil {
			stream.mu.Lock()
			if stream.credits > 0 {
				stream.credits--
			}
			stream.mu.Unlock()
		}
	}
}

func (s *binaryResponseStreams) release(stream *binaryResponseStream) {
	if s == nil || stream == nil {
		return
	}
	s.mu.Lock()
	if s.active[stream.id] == stream {
		delete(s.active, stream.id)
	}
	s.mu.Unlock()
}

func (s *binaryResponseStream) stop() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.cancel)
	}
	s.mu.Unlock()
}

func (s *binaryResponseStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *binaryResponseStream) window() int {
	s.streams.mu.Lock()
	defer s.streams.mu.Unlock()
	count := len(s.streams.active)
	if count < 1 {
		count = 1
	}
	window := binaryWindow / count
	if window < 1 {
		window = 1
	}
	return window
}

func (s *binaryResponseStream) nextBlock(ctx context.Context, deadline time.Time) error {
	window := s.window()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.isClosed() {
			return context.Canceled
		}
		if time.Now().After(deadline) {
			return errors.New("response stream timed out")
		}
		s.mu.Lock()
		credits := s.credits
		s.mu.Unlock()
		if credits < window {
			return nil
		}
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-s.cancel:
			timer.Stop()
			return context.Canceled
		case <-s.streams.cancelAll:
			timer.Stop()
			return context.Canceled
		case <-timer.C:
		}
	}
}

func (s *binaryResponseStream) acquireOutbound(ctx context.Context, deadline time.Time) error {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return errors.New("response stream timed out")
	}
	if remaining > binaryStreamStallTimeout {
		remaining = binaryStreamStallTimeout
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case s.streams.outbound <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.cancel:
		return context.Canceled
	case <-s.streams.cancelAll:
		return context.Canceled
	case <-timer.C:
		return errors.New("response stream stalled")
	}
}

func (s *binaryResponseStream) releaseOutbound() {
	select {
	case <-s.streams.outbound:
	default:
	}
}

func (s *binaryResponseStream) sendBody(ctx context.Context, length uint64, source io.Reader, write func(*binaryFrame) error) error {
	deadline := time.Now().Add(binaryStreamTimeout)
	remaining := length
	sent := uint64(0)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.nextBlock(ctx, deadline); err != nil {
			return err
		}
		if err := s.acquireOutbound(ctx, deadline); err != nil {
			return err
		}
		window := s.window()
		needed := (remaining + uint64(maxBinaryBlockBytes) - 1) / uint64(maxBinaryBlockBytes)
		limit := uint64(maxBinaryBlockBytes)
		credits := s.creditsCount()
		if (uint64(credits)+needed)%uint64(window) != 0 {
			limit = sent
			if limit < binaryFirstBlockBytes {
				limit = binaryFirstBlockBytes
			}
			if limit > maxBinaryBlockBytes {
				limit = maxBinaryBlockBytes
			}
		}
		count := remaining
		if count > limit {
			count = limit
		}
		data := make([]byte, count)
		if count > 0 {
			if _, err := io.ReadFull(source, data); err != nil {
				s.releaseOutbound()
				return err
			}
		}
		var contentLength *uint64
		if sent == 0 {
			contentLength = &length
		}
		frame := &binaryFrame{ID: s.id, ContentLength: contentLength, Data: data}
		err := write(frame)
		s.releaseOutbound()
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.credits++
		s.mu.Unlock()
		sent += count
		remaining -= count
		if remaining == 0 {
			// Empty files still have one zero-length initial frame. For
			// non-empty files verify the descriptor did not grow.
			if length > 0 {
				probe := make([]byte, 1)
				read, probeErr := source.Read(probe)
				if probeErr != nil && !errors.Is(probeErr, io.EOF) {
					return probeErr
				}
				if read != 0 {
					return errors.New("file grew during download")
				}
			}
			return nil
		}
	}
}

func (s *binaryResponseStream) creditsCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.credits
}

func (s *binaryResponseStream) resetAtFinish() {}

func (s *binaryResponseStreams) remoteCancel(id int64) {
	s.control(streamControl{Cancel: &id})
}

func binaryStreamError(err error) *requestFailure {
	if err == nil {
		return nil
	}
	var failure *requestFailure
	if errors.As(err, &failure) {
		return failure
	}
	if errors.Is(err, os.ErrNotExist) {
		return &requestFailure{code: -32602, message: "file unavailable"}
	}
	if errors.Is(err, context.Canceled) {
		return &requestFailure{code: -32600, message: "response stream canceled"}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &requestFailure{code: -32603, message: "response stream timed out"}
	}
	return &requestFailure{code: -32602, message: "file unavailable"}
}

func (s *Server) streamFile(ctx context.Context, params *FSReadFileParams, stream *binaryResponseStream, write func(*binaryFrame) error) (any, error) {
	if params == nil {
		return nil, requestError(-32602, "fs/readFile params are required")
	}
	if params.FollowSymlinks == nil || *params.FollowSymlinks {
		if params.CheckConfig != nil {
			return nil, requestError(-32602, "checkConfig requires followSymlinks=false")
		}
		return nil, requestError(-32602, "streaming fs/readFile requires a sandbox and followSymlinks=false")
	}
	if params.CheckConfig != nil {
		contextValue, err := s.checkFileReadContext(ctx, params)
		if err != nil {
			return nil, err
		}
		if contextValue != nil {
			return contextValue, nil
		}
	}
	if params.Sandbox == nil {
		return nil, requestError(-32602, "streaming fs/readFile requires a sandbox and followSymlinks=false")
	}
	source, size, cleanup, err := s.openStreamSource(ctx, params)
	if err != nil {
		return nil, binaryStreamError(err)
	}
	defer cleanup()
	if err := stream.sendBody(ctx, size, source, write); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, requestError(-32600, "response stream canceled")
		}
		return nil, binaryStreamError(err)
	}
	return json.RawMessage("null"), nil
}

type streamSource struct {
	reader io.Reader
}

func (s *Server) openStreamSource(ctx context.Context, params *FSReadFileParams) (io.Reader, uint64, func(), error) {
	required, _, _, _, _, err := prepareFSSandboxForOperation(params.Sandbox, MethodFSReadFile)
	if err != nil {
		return nil, 0, nil, err
	}
	if required {
		// The platform fs helper returns the sandboxed file contents. Spool it
		// in memory to enforce the same sandbox for streamed reads on hosts
		// where the helper cannot hand back a live descriptor.
		response, err := readFileContext(ctx, params)
		if err != nil {
			return nil, 0, nil, err
		}
		data, err := io.ReadAll(io.LimitReader(strings.NewReader(response.DataBase64), int64(maxReadFileBytes)*2))
		if err != nil {
			return nil, 0, nil, err
		}
		decoded, err := decodeBase64(string(data))
		if err != nil {
			return nil, 0, nil, err
		}
		return bytes.NewReader(decoded), uint64(len(decoded)), func() {}, nil
	}
	path, err := resolvePath(params.Path)
	if err != nil {
		return nil, 0, nil, err
	}
	if link, err := noFollowSymlinkComponent(path); err != nil {
		return nil, 0, nil, err
	} else if link != "" {
		return nil, 0, nil, errors.New("file unavailable")
	}
	file, err := openRegularFileForRead(path)
	if err != nil {
		return nil, 0, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, nil, err
	}
	return file, uint64(info.Size()), func() { _ = file.Close() }, nil
}

func decodeBase64(text string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(text)
}

func (s *Server) checkFileReadContext(ctx context.Context, params *FSReadFileParams) (*FileReadContext, error) {
	if params == nil || params.CheckConfig == nil {
		return nil, nil
	}
	check := *params.CheckConfig
	if params.FollowSymlinks == nil || *params.FollowSymlinks {
		return nil, requestError(-32602, "checkConfig requires followSymlinks=false")
	}
	requestedFixture, err := resolvePath(params.Path)
	if err != nil {
		return nil, requestError(-32602, "file unavailable")
	}
	requestedRoot, err := resolvePath(check.CWD)
	if err != nil {
		return nil, requestError(-32602, "file unavailable")
	}
	resolvedFile, err := resolvePath(params.Path)
	if err != nil {
		return nil, requestError(-32602, "file unavailable")
	}
	resolvedFile, err = filepath.EvalSymlinks(resolvedFile)
	if err != nil {
		return nil, requestError(-32602, "file unavailable")
	}
	resolvedRoot, err := resolvePath(check.CWD)
	if err != nil {
		return nil, requestError(-32602, "file unavailable")
	}
	resolvedRoot, err = filepath.EvalSymlinks(resolvedRoot)
	if err != nil {
		return nil, requestError(-32602, "file unavailable")
	}
	check.CWD = fileURIFromNativePath(resolvedRoot)
	reader := s.environmentConfigReaderForRead()
	if reader == nil {
		return nil, requestError(-32603, "executor-local config read is not available")
	}
	config, err := reader.ReadEnvironmentConfig(&check, s.preferMXCValue())
	if err != nil {
		return nil, environmentConfigReadFailure(err)
	}
	contextValue := &FileReadContext{
		Path:   fileURIFromNativePath(resolvedFile),
		Root:   fileURIFromNativePath(resolvedRoot),
		Config: *config,
	}
	if params.Sandbox != nil {
		sandboxRoot, rootErr := resolvePath(params.Sandbox.CWD)
		home, homeErr := resolvePath(params.Sandbox.UserHomeDir)
		configHomeMatches := config.UserHomeDir == nil
		if config.UserHomeDir != nil {
			configHome, err := resolvePath(*config.UserHomeDir)
			configHomeMatches = err == nil && homeErr == nil && samePath(configHome, home)
		}
		if rootErr == nil &&
			samePath(requestedFixture, resolvedFile) &&
			samePath(requestedRoot, resolvedRoot) &&
			samePath(resolvedRoot, sandboxRoot) &&
			!samePath(resolvedFile, resolvedRoot) &&
			isPathWithin(resolvedFile, resolvedRoot) &&
			configHomeMatches &&
			len(config.Config.Layers) == 0 && len(config.Requirements.Layers) == 0 {
			return nil, nil
		}
	}
	return contextValue, nil
}

func fileURIFromNativePath(path string) string {
	uri, err := utils.FromHostNativePath(path)
	if err != nil {
		return path
	}
	return uri.String()
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	return errA == nil && errB == nil && filepath.Clean(aa) == filepath.Clean(bb)
}

func isPathWithin(path, root string) bool {
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || relative == ".." {
		return false
	}
	return true
}
