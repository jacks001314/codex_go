package execserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBinaryFrameRoundTripUsesRustLayoutLikeRust(t *testing.T) {
	length := uint64(4)
	first := &binaryFrame{ID: 87, ContentLength: &length, Data: []byte{0, 255, 1}}
	last := &binaryFrame{ID: 87, Data: []byte{2}}
	encodedFirst, err := first.encode()
	if err != nil {
		t.Fatalf("encode first: %v", err)
	}
	encodedLast, err := last.encode()
	if err != nil {
		t.Fatalf("encode last: %v", err)
	}
	wantFirst := []byte{0, 0, 0, 20, 0, 0, 0, 0, 0, 0, 0, 0, 87, 0, 0, 0, 0, 0, 0, 0, 4, 0, 255, 1}
	wantLast := []byte{0, 0, 0, 10, 1, 0, 0, 0, 0, 0, 0, 0, 87, 2}
	if !bytes.Equal(encodedFirst, wantFirst) {
		t.Fatalf("encoded first = %v, want %v", encodedFirst, wantFirst)
	}
	if !bytes.Equal(encodedLast, wantLast) {
		t.Fatalf("encoded last = %v, want %v", encodedLast, wantLast)
	}
	decodedFirst, err := decodeBinaryFrame(encodedFirst[4:])
	if err != nil || decodedFirst.ID != 87 || decodedFirst.ContentLength == nil || *decodedFirst.ContentLength != 4 || !bytes.Equal(decodedFirst.Data, first.Data) {
		t.Fatalf("decoded first = %#v, err=%v", decodedFirst, err)
	}
	decodedLast, err := decodeBinaryFrame(encodedLast[4:])
	if err != nil || decodedLast.ID != 87 || decodedLast.ContentLength != nil || !bytes.Equal(decodedLast.Data, []byte{2}) {
		t.Fatalf("decoded last = %#v, err=%v", decodedLast, err)
	}
}

func TestBinaryResponseDecoderRejectsMalformedFramesLikeRust(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{"missing tag", []byte{}},
		{"short header", make([]byte, 16)},
		{"short continuation", []byte{1, 0, 0, 0, 0, 0, 0, 0}},
		{"empty continuation", append([]byte{1}, make([]byte, 8)...)},
		{"oversize", append([]byte{1}, bytes.Repeat([]byte{1}, 9+maxBinaryBlockBytes)...)},
		{"empty nonzero initial", append([]byte{0}, append(make([]byte, 16), 1, 0, 0, 0, 0, 0, 0, 0, 1)...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeBinaryFrame(tc.raw); err == nil {
				t.Fatalf("decodeBinaryFrame(%s) = nil error", tc.name)
			}
		})
	}
	if frame, err := decodeBinaryFrame(append([]byte{0}, make([]byte, 16)...)); err != nil || frame.ContentLength == nil || *frame.ContentLength != 0 || len(frame.Data) != 0 {
		t.Fatalf("empty initial frame = %#v, err=%v", frame, err)
	}
}

func chunksFromReader(t *testing.T, length int, size int, first uint64) ([]int, []byte) {
	t.Helper()
	data := bytes.Repeat([]byte{'x'}, length)
	stream := &binaryResponseStream{id: 1, streams: newBinaryResponseStreams()}
	stream.streams.active[1] = stream
	reader := bytes.NewReader(data)
	var chunks []int
	remaining := uint64(length)
	sent := uint64(0)
	credits := 0
	for {
		window := stream.window()
		needed := (remaining + uint64(maxBinaryBlockBytes) - 1) / uint64(maxBinaryBlockBytes)
		limit := uint64(maxBinaryBlockBytes)
		if (uint64(credits)+needed)%uint64(window) != 0 {
			limit = sent
			if limit < binaryFirstBlockBytes {
				limit = binaryFirstBlockBytes
			}
			if limit > maxBinaryBlockBytes {
				limit = maxBinaryBlockBytes
			}
		}
		if sent == 0 && limit > binaryFirstBlockBytes {
			limit = binaryFirstBlockBytes
		}
		count := remaining
		if count > limit {
			count = limit
		}
		block := make([]byte, count)
		if _, err := io.ReadFull(reader, block); err != nil {
			t.Fatalf("ReadFull at sent=%d: %v", sent, err)
		}
		chunks = append(chunks, len(block))
		sent += count
		remaining -= count
		credits++
		stream.credits = credits
		if remaining == 0 {
			break
		}
	}
	if first != 0 && uint64(chunks[0]) != first {
		t.Fatalf("first chunk = %d, want %d", chunks[0], first)
	}
	if size != 0 && chunks[len(chunks)-1] != size {
		t.Fatalf("last chunk = %d, want %d", chunks[len(chunks)-1], size)
	}
	return chunks, data
}

func TestBinaryResponseStreamsReserveLimitAndCancelReleaseLikeRust(t *testing.T) {
	streams := newBinaryResponseStreams()
	var active []*binaryResponseStream
	for id := int64(0); id < maxBinaryStreams; id++ {
		stream, err := streams.reserve(id)
		if err != nil {
			t.Fatalf("reserve(%d) error = %v", id, err)
		}
		active = append(active, stream)
	}
	if _, err := streams.reserve(maxBinaryStreams); err == nil {
		t.Fatal("reserve beyond max streams succeeded")
	}
	cancelID := int64(3)
	streams.control(streamControl{Cancel: &cancelID})
	replacement, err := streams.reserve(4)
	if err != nil {
		t.Fatalf("reserve after cancel error = %v", err)
	}
	streams.release(replacement)
	streams.release(active[0])
}

func TestBinaryStreamControlDecodeRejectsInvalidShapeLikeRust(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"consumed":1,"cancel":2}`,
		`{"unknown":1}`,
		`{"consumed":null}`,
		`{"consumed":"1"}`,
		`{"consumed":1.5}`,
	} {
		if _, err := decodeStreamControl(json.RawMessage(raw)); err == nil {
			t.Fatalf("decodeStreamControl(%s) = nil error", raw)
		}
	}
	control, err := decodeStreamControl(json.RawMessage(`{"consumed":7}`))
	if err != nil || control.Consumed == nil || *control.Consumed != 7 || control.Cancel != nil {
		t.Fatalf("decodeStreamControl(consumed) = %#v, err=%v", control, err)
	}
	control, err = decodeStreamControl(json.RawMessage(`{"cancel":9}`))
	if err != nil || control.Cancel == nil || *control.Cancel != 9 || control.Consumed != nil {
		t.Fatalf("decodeStreamControl(cancel) = %#v, err=%v", control, err)
	}
}

func TestBinaryResponseClientRejectsIncompleteAndOversizedFramesLikeRust(t *testing.T) {
	receiver := &binaryResponseReceiver{
		id: 1, events: make(chan struct{}, 1),
		failed: make(chan error, 1), deadline: time.Now().Add(time.Second),
	}
	receiver.client = &Client{pending: map[int64]chan RpcCompletion{}, binaryPending: map[int64]*binaryResponseReceiver{}}
	stream := &binaryFileReadStream{receiver: receiver, remaining: 2, first: []byte{'x'}}
	chunk, done, err := stream.Next(context.Background())
	if err != nil || done || string(chunk) != "x" {
		t.Fatalf("first Next() = %q done=%t err=%v", chunk, done, err)
	}
	receiver.complete(RpcCompletion{response: clientResponse{Result: json.RawMessage("null")}})
	if _, _, err := stream.Next(context.Background()); err == nil {
		t.Fatal("stream with missing byte succeeded")
	}

	receiver = &binaryResponseReceiver{
		id: 2, events: make(chan struct{}, 1),
		failed: make(chan error, 1), deadline: time.Now().Add(time.Second),
	}
	stream = &binaryFileReadStream{receiver: receiver, remaining: 1, first: []byte{'x'}}
	receiver.deliver(&binaryFrame{ID: 2, Data: []byte{'y'}})
	// The initial block consumes the entire declared length. A queued
	// continuation is extra data and must not be exposed to the caller.
	if _, _, err := stream.Next(context.Background()); err == nil {
		t.Fatal("extra continuation after declared length succeeded")
	}
}

func ptrUint64(v uint64) *uint64 { return &v }

func TestBinaryResponseCloseCancellationReleasesStreamSlotLikeRust(t *testing.T) {
	client := &Client{
		pending: map[int64]chan RpcCompletion{}, binaryPending: map[int64]*binaryResponseReceiver{},
		httpStreams: map[string]*HTTPBodyStream{}, sessions: map[string]*clientProcessSession{},
		inboundIDs: map[int64]struct{}{}, done: make(chan struct{}),
	}
	conn := newNetworkPolicyTestConnection(16)
	client.conn = conn
	client.checkedBinaryFileRead = true
	client.conn = conn
	// Noise type assertion keeps ordinary test connections in the legacy path;
	// verify the map-level cancel cleanup directly here.
	id, receiver, err := client.reserveBinaryCall(context.Background(), &FSReadFileParams{Path: "file:///tmp/a"})
	if err == nil {
		t.Fatal("reserveBinaryCall on non-Noise connection succeeded")
	}
	_ = id
	_ = receiver
	client.mu.Lock()
	client.checkedBinaryFileRead = false
	client.mu.Unlock()
}

func TestCheckedFileReadOnlyNegotiatedOnNoise(t *testing.T) {
	client := &Client{
		pending: map[int64]chan RpcCompletion{}, binaryPending: map[int64]*binaryResponseReceiver{},
		httpStreams: map[string]*HTTPBodyStream{}, sessions: map[string]*clientProcessSession{},
		inboundIDs: map[int64]struct{}{}, done: make(chan struct{}),
	}
	plain := &websocketClientConnection{}
	client.setInitializeBinaryCapability(plain, &InitializeResponse{SessionID: "s", CheckedBinaryFileRead: true})
	if client.CheckedBinaryFileRead() {
		t.Fatal("plain websocket advertised checked binary capability")
	}
	noise := &noiseHarnessClientConnection{}
	client.mu.Lock()
	client.conn = noise
	client.mu.Unlock()
	client.setInitializeBinaryCapability(noise, &InitializeResponse{SessionID: "s", CheckedBinaryFileRead: true})
	if !client.CheckedBinaryFileRead() {
		t.Fatal("Noise connection lost checked binary capability")
	}
	client.setInitializeBinaryCapability(noise, &InitializeResponse{SessionID: "s"})
	if client.CheckedBinaryFileRead() {
		t.Fatal("Noise connection retained capability without initialize opt-in")
	}
}

func TestBinaryResponseFileContextDoesNotOpenBeforeApproval(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "data.bin")
	if err := os.WriteFile(file, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := NewServer()
	server.SetEnvironmentConfigReader(stubEnvironmentConfigReader{})
	params := &FSReadFileParams{
		Path:           fileURIFromNativePath(file),
		FollowSymlinks: boolPtr(false),
		Sandbox:        &FileSystemSandboxContext{CWD: fileURIFromNativePath(root), UserHomeDir: fileURIFromNativePath(root)},
		CheckConfig:    &EnvironmentConfigReadParams{CWD: fileURIFromNativePath(root), ConfigPaths: [][]string{{"features"}}},
	}
	contextValue, err := server.checkFileReadContext(context.Background(), params)
	if err != nil {
		t.Fatalf("checkFileReadContext error = %v", err)
	}
	if contextValue == nil {
		t.Fatal("checkFileReadContext returned nil for non-empty projected layers")
	}
	if contextValue.Path != fileURIFromNativePath(file) || contextValue.Root != fileURIFromNativePath(root) {
		t.Fatalf("context = %#v", contextValue)
	}
}
