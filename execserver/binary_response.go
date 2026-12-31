package execserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Binary response framing for negotiated Noise connections (Rust #71239).
// The authenticated Noise record stream carries a four-byte big-endian length
// around each application message. Binary frames use the same outer length;
// the first byte inside distinguishes a header (0) from a continuation (1).
const (
	maxBinaryBlockBytes       = 512 * 1024
	binaryWindow              = 16
	maxBinaryStreams          = 4
	binaryFirstBlockBytes     = 8 * 1024
	binaryStreamStallTimeout  = 30 * time.Second
	defaultBinaryStreamTime   = 600 * time.Second
	binaryFrameHeaderSize     = 1 + 8 + 8
	binaryFrameContinuationSz = 1 + 8
)

var binaryStreamTimeout = defaultBinaryStreamTime

type binaryFrame struct {
	ID            int64
	ContentLength *uint64
	Data          []byte
}

func (f *binaryFrame) encode() ([]byte, error) {
	if f == nil {
		return nil, errors.New("binary response frame is nil")
	}
	if len(f.Data) > maxBinaryBlockBytes {
		return nil, errors.New("invalid binary response frame")
	}
	frameLen := binaryFrameContinuationSz + len(f.Data)
	if f.ContentLength != nil {
		frameLen = binaryFrameHeaderSize + len(f.Data)
	}
	out := make([]byte, 4+frameLen)
	binary.BigEndian.PutUint32(out[:4], uint32(frameLen))
	if f.ContentLength == nil {
		out[4] = 1
		binary.BigEndian.PutUint64(out[5:13], uint64(f.ID))
		copy(out[13:], f.Data)
	} else {
		out[4] = 0
		binary.BigEndian.PutUint64(out[5:13], uint64(f.ID))
		binary.BigEndian.PutUint64(out[13:21], *f.ContentLength)
		copy(out[21:], f.Data)
	}
	return out, nil
}

func decodeBinaryFrame(payload []byte) (*binaryFrame, error) {
	invalid := func() (*binaryFrame, error) {
		return nil, errors.New("invalid binary response frame")
	}
	if len(payload) == 0 {
		return invalid()
	}
	tag := payload[0]
	var frame binaryFrame
	switch {
	case tag == 0 && len(payload) >= binaryFrameHeaderSize:
		length := binary.BigEndian.Uint64(payload[9:17])
		frame.ContentLength = &length
		frame.Data = append([]byte(nil), payload[17:]...)
	case tag == 1 && len(payload) >= binaryFrameContinuationSz:
		frame.Data = append([]byte(nil), payload[9:]...)
	default:
		return invalid()
	}
	frame.ID = int64(binary.BigEndian.Uint64(payload[1:9]))
	if len(frame.Data) > maxBinaryBlockBytes ||
		(frame.ContentLength == nil && len(frame.Data) == 0) ||
		(frame.ContentLength != nil && *frame.ContentLength < uint64(len(frame.Data))) {
		return invalid()
	}
	return &frame, nil
}

type streamControl struct {
	Consumed *int64
	Cancel   *int64
}

func decodeStreamControl(raw json.RawMessage) (streamControl, error) {
	var object map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&object); err != nil {
		return streamControl{}, errors.New("invalid parameters for " + MethodStreamControl)
	}
	if len(object) != 1 {
		return streamControl{}, errors.New("invalid parameters for " + MethodStreamControl)
	}
	for key, value := range object {
		var id int64
		if len(value) == 0 || strings.TrimSpace(string(value)) == "null" || json.Unmarshal(value, &id) != nil {
			return streamControl{}, errors.New("invalid parameters for " + MethodStreamControl)
		}
		switch key {
		case "consumed":
			return streamControl{Consumed: &id}, nil
		case "cancel":
			return streamControl{Cancel: &id}, nil
		default:
			return streamControl{}, errors.New("invalid parameters for " + MethodStreamControl)
		}
	}
	return streamControl{}, errors.New("invalid parameters for " + MethodStreamControl)
}

func encodeStreamControl(consumed bool, id int64) ([]byte, error) {
	params := map[string]int64{"cancel": id}
	if consumed {
		params = map[string]int64{"consumed": id}
	}
	return json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  MethodStreamControl,
		"params":  params,
	})
}

// Noise buffered outbound lines are internal to the Go relay bridge. The
// physical wire still receives an ordinary length-framed binary response.
const internalBinaryOutboundMarker = "CGBN1:"

func encodeInternalBinaryOutbound(frame *binaryFrame) ([]byte, error) {
	encoded, err := frame.encode()
	if err != nil {
		return nil, err
	}
	line := make([]byte, 0, len(internalBinaryOutboundMarker)+len(encoded)*2+1)
	line = append(line, internalBinaryOutboundMarker...)
	line = append(line, []byte(fmt.Sprintf("%x", encoded))...)
	line = append(line, '\n')
	return line, nil
}

func decodeInternalBinaryOutbound(line []byte) ([]byte, bool, error) {
	line = bytes.TrimSuffix(line, []byte{'\n'})
	if !bytes.HasPrefix(line, []byte(internalBinaryOutboundMarker)) {
		return nil, false, nil
	}
	hexPayload := line[len(internalBinaryOutboundMarker):]
	if len(hexPayload) == 0 || len(hexPayload)%2 != 0 {
		return nil, true, errors.New("invalid internal binary outbound frame")
	}
	decoded := make([]byte, len(hexPayload)/2)
	for i := range decoded {
		high, ok1 := hexNibble(hexPayload[i*2])
		low, ok2 := hexNibble(hexPayload[i*2+1])
		if !ok1 || !ok2 {
			return nil, true, errors.New("invalid internal binary outbound frame")
		}
		decoded[i] = high<<4 | low
	}
	if len(decoded) < 4 || int(binary.BigEndian.Uint32(decoded[:4])) != len(decoded)-4 {
		return nil, true, errors.New("invalid internal binary outbound frame")
	}
	return decoded, true, nil
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// frameLengthPrefixed wraps a JSON message with the Noise four-byte length.
func frameLengthPrefixed(message []byte) ([]byte, error) {
	if len(message) == 0 || len(message) > maxNoiseJSONRPCMessageLen {
		return nil, errors.New("Noise relay JSON-RPC message has invalid length")
	}
	framed := make([]byte, 4, len(message)+4)
	binary.BigEndian.PutUint32(framed, uint32(len(message)))
	return append(framed, message...), nil
}

type clientInboundFrame struct {
	message []byte
	binary  *binaryFrame
}

// clientBinaryFrameConnection is implemented by transports that can
// distinguish negotiated binary response frames from JSON-RPC messages.
type clientBinaryFrameConnection interface {
	readClientInboundFrame(context.Context) (clientInboundFrame, error)
}

func inboundClientMessage(raw []byte) (clientInboundFrame, error) {
	if len(raw) > 0 && (raw[0] == 0 || raw[0] == 1) {
		frame, err := decodeBinaryFrame(raw)
		if err != nil {
			return clientInboundFrame{}, err
		}
		return clientInboundFrame{binary: frame}, nil
	}
	if !json.Valid(raw) {
		return clientInboundFrame{}, errors.New("JSON-RPC message is invalid")
	}
	return clientInboundFrame{message: raw}, nil
}

// streamWaitError is a cancellation-aware helper for binary response deadlines.
func streamWaitError(deadline time.Time, ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return fmt.Errorf("response stream timed out: %w", context.DeadlineExceeded)
	}
	return nil
}

func streamReadAllBounded(reader io.Reader, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("response exceeds declared length")
	}
	return data, nil
}

// synchronizedWriter serializes JSON-RPC lines and binary frames emitted from
// the same exec-server connection so they cannot interleave mid-line.
type synchronizedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *synchronizedWriter) Write(p []byte) (int, error) {
	if s == nil || s.w == nil {
		return 0, errors.New("binary response writer is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// readRemoteRelayPeerLine reads one application line from the internal Noise
// stream pipe. Binary response frames are emitted through a tagged internal
// line rather than JSON, so the JSON validity check applies only to JSON lines.
func readRemoteRelayPeerLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		line = append(line, fragment...)
		if len(line) > maxNoiseJSONRPCMessageLen+1 {
			return nil, errors.New("Noise relay message exceeds maximum length")
		}
		if err == nil {
			line = bytes.TrimSuffix(line, []byte{'\n'})
			if len(line) == 0 {
				return nil, errors.New("Noise relay message is empty")
			}
			if bytes.HasPrefix(line, []byte(internalBinaryOutboundMarker)) {
				return line, nil
			}
			if !json.Valid(line) {
				return nil, errors.New("Noise relay JSON-RPC message is invalid")
			}
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}
