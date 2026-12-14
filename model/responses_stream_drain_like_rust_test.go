package model

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"
)

// Rust #68027: a completion event can arrive before the HTTP/1.1 body ends.
// Draining one late [DONE] marker (and no more) lets the connection return to
// the pool without reading an unbounded payload.

type drainPieceReader struct {
	pieces [][]byte
	read   int
}

func (r *drainPieceReader) Read(p []byte) (int, error) {
	if len(r.pieces) == 0 {
		return 0, io.EOF
	}
	piece := r.pieces[0]
	n := copy(p, piece)
	r.read += n
	if n == len(piece) {
		r.pieces = r.pieces[1:]
	} else {
		r.pieces[0] = piece[n:]
	}
	return n, nil
}

type blockingDrainReader struct {
	unblock chan struct{}
}

func (r *blockingDrainReader) Read(p []byte) (int, error) {
	<-r.unblock
	return 0, io.EOF
}

func TestDrainResponsesStreamBodyConsumesSplitDoneLikeRust(t *testing.T) {
	reader := &drainPieceReader{pieces: [][]byte{[]byte("data: [DONE]\r\n"), []byte("\r\n")}}
	started := time.Now()
	drainResponsesStreamBody(reader)
	if reader.read != 16 {
		t.Fatalf("read %d bytes, want the whole DONE marker", reader.read)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("drain took %s", elapsed)
	}
}

func TestDrainResponsesStreamBodyStopsPastTheLimitLikeRust(t *testing.T) {
	reader := &drainPieceReader{pieces: [][]byte{bytes.Repeat([]byte("x"), 100)}}
	drainResponsesStreamBody(reader)
	if reader.read > 17 {
		t.Fatalf("read %d bytes, want at most one byte past the DONE marker", reader.read)
	}
}

func TestDrainResponsesStreamBodyTimesOutOnStallLikeRust(t *testing.T) {
	reader := &blockingDrainReader{unblock: make(chan struct{})}
	started := time.Now()
	drainResponsesStreamBody(reader)
	close(reader.unblock)
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("drain waited %s on a stalled body", elapsed)
	}
}

func TestDrainResponsesStreamBodyCountsOnlyNewBytesLikeRust(t *testing.T) {
	raw := &drainPieceReader{pieces: [][]byte{[]byte("data: [DONE]\r\n\r\n")}}
	buffered := bufio.NewReaderSize(raw, 64)
	if _, err := buffered.Peek(16); err != nil {
		t.Fatalf("buffer the completed marker: %v", err)
	}
	drainResponsesStreamBody(raw)
	if raw.read != 16 {
		t.Fatalf("raw reads = %d, want the buffered marker to stay in the parser", raw.read)
	}
	if buffered.Buffered() != 16 {
		t.Fatalf("buffered = %d, want the parser buffer untouched", buffered.Buffered())
	}
}

func TestResponsesStreamChunkedLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response *http.Response
		want     bool
	}{
		{"chunked", &http.Response{TransferEncoding: []string{"chunked"}}, true},
		{"mixed case", &http.Response{TransferEncoding: []string{"Chunked"}}, true},
		{"content length", &http.Response{TransferEncoding: []string{"identity"}}, false},
		{"none", &http.Response{}, false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := responsesStreamChunked(tc.response); got != tc.want {
				t.Fatalf("responsesStreamChunked() = %t, want %t", got, tc.want)
			}
		})
	}
}
