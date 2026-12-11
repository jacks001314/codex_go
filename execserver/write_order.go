package execserver

import (
	"encoding/json"
	"strings"
	"sync"
)

// execServerWriteTarget names one ordered writer lane on a connection (Rust
// #67159 `WriteTarget`): every filesystem mutation shares one lane, while stdin
// writes are ordered per process so a blocked chunk only holds back later
// chunks for that process.
type execServerWriteTarget struct {
	fileSystem bool
	processID  string
}

// execServerWriteOrder chains writers for the same target in arrival order.
// Enqueue happens on the connection's read loop, so the chain follows arrival
// order; each writer waits only for its predecessor.
type execServerWriteOrder struct {
	mu   sync.Mutex
	tail map[execServerWriteTarget]chan struct{}
}

// enqueue records this request as the newest writer for target and returns the
// predecessor's completion channel plus this writer's own.
func (o *execServerWriteOrder) enqueue(target execServerWriteTarget) (<-chan struct{}, chan struct{}) {
	done := make(chan struct{})
	o.mu.Lock()
	previous := o.tail[target]
	if o.tail == nil {
		o.tail = map[execServerWriteTarget]chan struct{}{}
	}
	o.tail[target] = done
	o.mu.Unlock()
	return previous, done
}

// release closes this writer's completion channel, dropping the lane when no
// later writer took it over so a much later write starts a fresh chain.
func (o *execServerWriteOrder) release(target execServerWriteTarget, done chan struct{}) {
	o.mu.Lock()
	if o.tail[target] == done {
		delete(o.tail, target)
	}
	o.mu.Unlock()
	close(done)
}

// execServerWriteTargetFor classifies a request as an ordered writer, mirroring
// Rust's `mutates_files` set plus the per-process stdin lane. Go's exec-server
// accepts only named parameters, so the positional forms Rust also reads can
// never reach a handler here.
func execServerWriteTargetFor(method string, params json.RawMessage) (execServerWriteTarget, bool) {
	switch method {
	case MethodFSOpen:
		// A read open observes the file system; only a replacement mutates it.
		var fields struct {
			Mode string `json:"mode"`
		}
		_ = json.Unmarshal(params, &fields)
		if fields.Mode != fsOpenModeReplace {
			return execServerWriteTarget{}, false
		}
		return execServerWriteTarget{fileSystem: true}, true
	case MethodFSWriteFile, MethodFSWriteBlock, MethodFSCreateDirectory, MethodFSRemove, MethodFSCopy:
		return execServerWriteTarget{fileSystem: true}, true
	case MethodProcessWrite:
		var fields struct {
			ProcessID string `json:"processId"`
		}
		_ = json.Unmarshal(params, &fields)
		processID := strings.TrimSpace(fields.ProcessID)
		if processID == "" {
			return execServerWriteTarget{}, false
		}
		return execServerWriteTarget{processID: processID}, true
	}
	return execServerWriteTarget{}, false
}

// connectionHandshakeComplete reports whether concurrent dispatch may start,
// mirroring Rust's `initialized` gate: requests that arrive before the handshake
// finishes stay sequential so they cannot observe half-built session state.
func connectionHandshakeComplete(state *connectionProtocolState) bool {
	if state == nil {
		return true
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.initialized
}
