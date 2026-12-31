package execserver

import (
	"context"
	"encoding/binary"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	clatter "github.com/shurlinet/go-clatter"
)

// Rust #70350: the inbound Noise WebSocket limit is 256 sockets and one relay
// connection holds at most 256 active Noise streams.
func TestNoiseRelayLimitsMatchRustLikeRust(t *testing.T) {
	if maxActiveNoiseRelayStreams != 256 {
		t.Fatalf("maxActiveNoiseRelayStreams = %d, want 256", maxActiveNoiseRelayStreams)
	}
	if inboundNoiseMaxConnections != 256 {
		t.Fatalf("inboundNoiseMaxConnections = %d, want 256", inboundNoiseMaxConnections)
	}
}

// Rust #70350: the shared physical outgoing queue is sized to the active
// stream limit so 255 busy streams can each queue a frame and a final
// handshake still fits.
func TestNoiseRelayOutgoingQueueLeavesRoomForLastHandshakeLikeRust(t *testing.T) {
	outgoing := newNoiseRelayOutgoingQueue()
	if cap(outgoing.items) != maxActiveNoiseRelayStreams {
		t.Fatalf("outgoing queue capacity = %d, want %d", cap(outgoing.items), maxActiveNoiseRelayStreams)
	}
	for index := 0; index < maxActiveNoiseRelayStreams-1; index++ {
		if err := queueRelayFrame(outgoing, newRelayDataFrame(strconv.Itoa(index), 0, []byte{1})); err != nil {
			t.Fatalf("busy stream %d did not fit in the outgoing queue: %v", index, err)
		}
	}
	if err := queueRelayFrame(outgoing, newRelayHandshakeFrame("joining", []byte{1})); err != nil {
		t.Fatalf("handshake after %d queued streams did not fit: %v", maxActiveNoiseRelayStreams-1, err)
	}
	if err := queueRelayFrame(outgoing, newRelayHandshakeFrame("overflow", []byte{1})); err == nil {
		t.Fatal("outgoing queue accepted a frame past the active stream limit")
	}
}

func startRemoteRelayTestStream(
	t *testing.T,
	conn *websocket.Conn,
	rig *remoteRelayTestRig,
	streamID string,
) *clatter.TransportState {
	t.Helper()
	handshake, err := clatter.NewHybridHandshake(
		clatter.PatternHybridIK,
		true,
		remoteNoiseCipherSuite(),
		clatter.WithStaticKey(rig.harnessIdentity.dh),
		clatter.WithStaticKEMKey(rig.harnessIdentity.kem),
		clatter.WithRemoteStatic(rig.environmentIdentity.dh.Public),
		clatter.WithRemoteStaticKEMKey(rig.environmentIdentity.kem.Public),
		clatter.WithPrologue(noiseChannelPrologue(remoteRelayTestEnvironmentID, remoteRelayTestRegistrationID, streamID)),
	)
	if err != nil {
		t.Fatalf("new HybridIK handshake for stream %q: %v", streamID, err)
	}
	request := make([]byte, clatter.MaxMessageLen)
	requestLen, err := handshake.WriteMessage([]byte("authorization"), request)
	if err != nil {
		handshake.Destroy()
		t.Fatalf("write HybridIK request for stream %q: %v", streamID, err)
	}
	writeRemoteRelayTestFrame(t, conn, newRelayHandshakeFrame(streamID, request[:requestLen]))
	deadline := time.Now().Add(10 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			handshake.Destroy()
			t.Fatalf("timed out waiting for the handshake reply on stream %q", streamID)
		}
		ctx, cancel := context.WithTimeout(context.Background(), remaining)
		messageType, payload, err := conn.Read(ctx)
		cancel()
		if err != nil {
			handshake.Destroy()
			t.Fatalf("read relay frame: %v", err)
		}
		if messageType != websocket.MessageBinary {
			continue
		}
		frame, err := decodeRelayMessageFrame(payload)
		if err != nil || frame.StreamID != streamID {
			continue
		}
		if frame.Kind == relayFrameReset {
			handshake.Destroy()
			t.Fatalf("stream %q was reset instead of completing its handshake", streamID)
		}
		if frame.Kind != relayFrameHandshake {
			continue
		}
		response := make([]byte, clatter.MaxMessageLen)
		responseLen, err := handshake.ReadMessage(frame.HandshakeBytes, response)
		if err != nil {
			handshake.Destroy()
			t.Fatalf("read handshake reply for stream %q: %v", streamID, err)
		}
		if responseLen != 0 {
			handshake.Destroy()
			t.Fatalf("handshake reply payload length = %d, want 0", responseLen)
		}
		transport, err := handshake.Finalize()
		if err != nil {
			t.Fatalf("finalize handshake for stream %q: %v", streamID, err)
		}
		return transport
	}
}

func writeRemoteRelayTestStreamMessage(
	t *testing.T,
	conn *websocket.Conn,
	streamID string,
	seq uint32,
	transport *clatter.TransportState,
	message []byte,
) {
	t.Helper()
	framed := make([]byte, 4, len(message)+4)
	binary.BigEndian.PutUint32(framed, uint32(len(message)))
	framed = append(framed, message...)
	ciphertext := make([]byte, len(framed)+clatter.TagLen)
	ciphertextLen, err := transport.Send(framed, ciphertext)
	if err != nil {
		t.Fatalf("encrypt message for stream %q: %v", streamID, err)
	}
	writeRemoteRelayTestFrame(t, conn, newRelayDataFrame(streamID, seq, ciphertext[:ciphertextLen]))
}

func readRemoteRelayTestStreamMessage(
	t *testing.T,
	conn *websocket.Conn,
	streamID string,
	transport *clatter.TransportState,
) []byte {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for a relay data frame on stream %q", streamID)
		}
		ctx, cancel := context.WithTimeout(context.Background(), remaining)
		messageType, payload, err := conn.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("read relay frame: %v", err)
		}
		if messageType != websocket.MessageBinary {
			continue
		}
		frame, err := decodeRelayMessageFrame(payload)
		if err != nil || frame.StreamID != streamID {
			continue
		}
		if frame.Kind == relayFrameReset {
			t.Fatalf("stream %q was reset", streamID)
		}
		if frame.Kind != relayFrameData {
			continue
		}
		if len(frame.Data.Payload) < clatter.TagLen {
			t.Fatalf("relay ciphertext for stream %q is too short", streamID)
		}
		plaintext := make([]byte, len(frame.Data.Payload)-clatter.TagLen)
		length, err := transport.Receive(frame.Data.Payload, plaintext)
		if err != nil {
			t.Fatalf("decrypt relay data for stream %q: %v", streamID, err)
		}
		if length < 4 {
			t.Fatalf("relay plaintext for stream %q is too short: %d", streamID, length)
		}
		size := int(binary.BigEndian.Uint32(plaintext[:4]))
		if size != length-4 {
			t.Fatalf("relay plaintext length = %d, want %d", size, length-4)
		}
		return plaintext[4:length]
	}
}

// Rust #70350: only the 257th concurrent stream is reset, the rejection never
// evicts an established stream, and a replacement can connect once a slot
// opens.
func TestNoiseRelayActiveStreamLimitResetsOnlyExcessStreamLikeRust(t *testing.T) {
	if testing.Short() {
		t.Skip("saturating 256 Noise streams is slow in -short mode")
	}
	rig := newRemoteRelayTestRig(t, nil)
	transports := make(map[string]*clatter.TransportState, maxActiveNoiseRelayStreams)
	defer func() {
		for _, transport := range transports {
			transport.Destroy()
		}
	}()
	streamIDs := make([]string, 0, maxActiveNoiseRelayStreams)
	for index := 1; index <= maxActiveNoiseRelayStreams; index++ {
		streamID := strconv.Itoa(index)
		transports[streamID] = startRemoteRelayTestStream(t, rig.conn, rig, streamID)
		streamIDs = append(streamIDs, streamID)
	}

	// The excess handshake is reset without touching the established streams.
	excess, err := clatter.NewHybridHandshake(
		clatter.PatternHybridIK,
		true,
		remoteNoiseCipherSuite(),
		clatter.WithStaticKey(rig.harnessIdentity.dh),
		clatter.WithStaticKEMKey(rig.harnessIdentity.kem),
		clatter.WithRemoteStatic(rig.environmentIdentity.dh.Public),
		clatter.WithRemoteStaticKEMKey(rig.environmentIdentity.kem.Public),
		clatter.WithPrologue(noiseChannelPrologue(remoteRelayTestEnvironmentID, remoteRelayTestRegistrationID, "excess")),
	)
	if err != nil {
		t.Fatalf("new excess handshake: %v", err)
	}
	defer excess.Destroy()
	excessRequest := make([]byte, clatter.MaxMessageLen)
	excessLen, err := excess.WriteMessage([]byte("authorization"), excessRequest)
	if err != nil {
		t.Fatalf("write excess handshake request: %v", err)
	}
	writeRemoteRelayTestFrame(t, rig.conn, newRelayHandshakeFrame("excess", excessRequest[:excessLen]))
	readRemoteRelayTestReset(t, rig.conn, "excess")

	// Every established stream still echoes after the rejection: the relay
	// decrypted and routed only the streams that were already admitted, so we
	// probe the first and the last admitted stream.
	for _, streamID := range []string{streamIDs[0], streamIDs[len(streamIDs)-1]} {
		writeRemoteRelayTestStreamMessage(
			t, rig.conn, streamID, 0, transports[streamID],
			[]byte(`{"jsonrpc":"2.0","id":1,"method":"environment/info"}`),
		)
		response := readRemoteRelayTestStreamMessage(t, rig.conn, streamID, transports[streamID])
		if !strings.Contains(string(response), `"id":1`) {
			t.Fatalf("stream %q response = %s, want the request id", streamID, response)
		}
	}

	// Releasing one slot lets a replacement stream complete its handshake.
	writeRemoteRelayTestFrame(t, rig.conn, newRelayResetFrame(streamIDs[0]))
	transports[streamIDs[0]].Destroy()
	delete(transports, streamIDs[0])
	replacement := startRemoteRelayTestStream(t, rig.conn, rig, "replacement")
	transports["replacement"] = replacement
	writeRemoteRelayTestStreamMessage(
		t, rig.conn, "replacement", 0, replacement,
		[]byte(`{"jsonrpc":"2.0","id":2,"method":"environment/info"}`),
	)
	response := readRemoteRelayTestStreamMessage(t, rig.conn, "replacement", replacement)
	if !strings.Contains(string(response), `"id":2`) {
		t.Fatalf("replacement response = %s, want the request id", response)
	}
}
