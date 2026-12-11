package execserver

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// Rust #67159 (007add6ac6): writes to one target run in arrival order even
// though the rest of a connection dispatches concurrently. A blocked stdin
// chunk must only hold back later chunks for that same process, while another
// process keeps flowing.
func TestExecServerWriteOrderChainsPerTargetLikeRust(t *testing.T) {
	var order execServerWriteOrder
	processA := execServerWriteTarget{processID: "a"}

	firstPrevious, firstDone := order.enqueue(processA)
	if firstPrevious != nil {
		t.Fatalf("first writer for a process waited on %v, want a fresh lane", firstPrevious)
	}
	secondPrevious, secondDone := order.enqueue(processA)
	if secondPrevious != firstDone {
		t.Fatalf("second writer for the same process waited on %v, want the first writer", secondPrevious)
	}
	if previous, _ := order.enqueue(execServerWriteTarget{processID: "b"}); previous != nil {
		t.Fatalf("another process's writer waited on %v, want its own lane", previous)
	}
	fileSystem := execServerWriteTarget{fileSystem: true}
	fsPrevious, fsDone := order.enqueue(fileSystem)
	if fsPrevious != nil {
		t.Fatalf("first filesystem writer waited on %v, want a fresh lane", fsPrevious)
	}
	if previous, _ := order.enqueue(fileSystem); previous != fsDone {
		t.Fatalf("second filesystem writer waited on %v, want the first writer", previous)
	}

	// Releasing a writer only unblocks its own successor.
	select {
	case <-firstDone:
		t.Fatal("first writer released before it finished")
	default:
	}
	order.release(processA, firstDone)
	select {
	case <-secondDone:
		t.Fatal("second writer released with the first writer")
	default:
	}
	select {
	case <-firstDone:
	default:
		t.Fatal("releasing the first writer left it waiting")
	}
	order.release(processA, secondDone)
	// A later write starts a fresh chain once the lane retired.
	if previous, done := order.enqueue(processA); previous != nil {
		t.Fatalf("writer after the lane retired waited on %v, want a fresh lane", previous)
	} else {
		order.release(processA, done)
	}
	order.release(fileSystem, fsDone)
}

// The ordered lane covers filesystem mutations and per-process stdin only.
func TestExecServerWriteTargetClassificationLikeRust(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		params  string
		want    execServerWriteTarget
		ordered bool
	}{
		{name: "open replace", method: MethodFSOpen, params: `{"handleId":"h","path":"file:///tmp/f","mode":"replace"}`, want: execServerWriteTarget{fileSystem: true}, ordered: true},
		{name: "open read", method: MethodFSOpen, params: `{"handleId":"h","path":"file:///tmp/f","mode":"read"}`},
		{name: "open default mode", method: MethodFSOpen, params: `{"handleId":"h","path":"file:///tmp/f"}`},
		{name: "write file", method: MethodFSWriteFile, params: `{}`, want: execServerWriteTarget{fileSystem: true}, ordered: true},
		{name: "write block", method: MethodFSWriteBlock, params: `{}`, want: execServerWriteTarget{fileSystem: true}, ordered: true},
		{name: "create directory", method: MethodFSCreateDirectory, params: `{}`, want: execServerWriteTarget{fileSystem: true}, ordered: true},
		{name: "remove", method: MethodFSRemove, params: `{}`, want: execServerWriteTarget{fileSystem: true}, ordered: true},
		{name: "copy", method: MethodFSCopy, params: `{}`, want: execServerWriteTarget{fileSystem: true}, ordered: true},
		{name: "read file is not a write", method: MethodFSReadFile, params: `{}`},
		{name: "stdin write", method: MethodProcessWrite, params: `{"processId":"a","chunk":"YQ==","writeId":"w"}`, want: execServerWriteTarget{processID: "a"}, ordered: true},
		{name: "stdin write trims id", method: MethodProcessWrite, params: `{"processId":" a ","chunk":"YQ==","writeId":"w"}`, want: execServerWriteTarget{processID: "a"}, ordered: true},
		{name: "stdin write without process", method: MethodProcessWrite, params: `{"chunk":"YQ==","writeId":"w"}`},
		{name: "stdin write blank process", method: MethodProcessWrite, params: `{"processId":" ","chunk":"YQ==","writeId":"w"}`},
		{name: "positional params stay unordered", method: MethodProcessWrite, params: `["a","YQ==","w"]`},
		{name: "process read is not a write", method: MethodProcessRead, params: `{"processId":"a"}`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			target, ordered := execServerWriteTargetFor(test.method, json.RawMessage(test.params))
			if ordered != test.ordered {
				t.Fatalf("%s ordered = %v, want %v", test.method, ordered, test.ordered)
			}
			if target != test.want {
				t.Fatalf("%s target = %#v, want %#v", test.method, target, test.want)
			}
		})
	}
}

// writeOrderIdleStdinHelperEnv marks the idle child the dispatcher regression
// starts. It never reads stdin, so a large write fills the pipe and blocks on
// that process's write lane.
const writeOrderIdleStdinHelperEnv = "CODEX_EXEC_WRITE_ORDER_HELPER"

// TestExecServerWriteOrderIdleStdinHelper is the process the regression below
// starts: it stays alive without draining stdin and then exits, releasing the
// blocked write.
func TestExecServerWriteOrderIdleStdinHelper(t *testing.T) {
	if os.Getenv(writeOrderIdleStdinHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	time.Sleep(700 * time.Millisecond)
}

// Rust's dispatcher regression: block the first write, check that later writes to
// the same process complete in order, and check that a write to another process
// completes before the first write is released.
func TestConcurrentDispatchOrdersStdinWritesPerProcessLikeRust(t *testing.T) {
	server := NewServer()
	defer server.shutdownSessions()

	client, peer := net.Pipe()
	serveDone := make(chan error, 1)
	go func() {
		defer peer.Close()
		serveDone <- server.serveConnectionStream(context.Background(), peer, peer)
	}()
	t.Cleanup(func() {
		_ = client.Close()
		select {
		case <-serveDone:
		case <-time.After(10 * time.Second):
			t.Error("serveConnectionStream did not stop")
		}
	})

	type responseLine struct {
		id string
		at time.Time
	}
	responses := make(chan responseLine, 16)
	go func() {
		scanner := bufio.NewScanner(client)
		scanner.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			var decoded struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(line, &decoded)
			if len(decoded.ID) == 0 {
				// Notifications (process output, exit) carry no id.
				continue
			}
			responses <- responseLine{id: strings.Trim(string(decoded.ID), `"`), at: time.Now()}
		}
		close(responses)
	}()
	send := func(request string) {
		if _, err := client.Write([]byte(request + "\n")); err != nil {
			t.Fatalf("write request: %v", err)
		}
	}
	nextResponse := func(t *testing.T, timeout time.Duration) responseLine {
		t.Helper()
		select {
		case line, ok := <-responses:
			if !ok {
				t.Fatal("connection closed before the expected response")
			}
			return line
		case <-time.After(timeout):
			t.Fatal("timed out waiting for a response")
		}
		return responseLine{}
	}

	send(`{"id":0,"method":"initialize","params":{"clientName":"write-order"}}`)
	if response := nextResponse(t, 15*time.Second); response.id != "0" {
		t.Fatalf("initialize response id = %q", response.id)
	}
	send(`{"method":"initialized","params":{}}`)
	cwd := fileURI(t.TempDir())
	for _, processID := range []string{"a", "b"} {
		params, err := json.Marshal(ExecParams{
			ProcessID: processID,
			Argv:      []string{os.Args[0], "-test.run=^TestExecServerWriteOrderIdleStdinHelper$"},
			CWD:       cwd,
			EnvPolicy: &ExecEnvPolicy{Inherit: "core", IgnoreDefaultExcludes: true},
			Env:       map[string]string{writeOrderIdleStdinHelperEnv: "1"},
			PipeStdin: true,
		})
		if err != nil {
			t.Fatalf("marshal process/start: %v", err)
		}
		send(`{"id":"start-` + processID + `","method":"` + MethodProcessStart + `","params":` + string(params) + `}`)
		response := nextResponse(t, 20*time.Second)
		if response.id != "start-"+processID {
			t.Fatalf("process/start response id = %q, want start-%s", response.id, processID)
		}
	}

	// The child never reads stdin, so this chunk fills the pipe and blocks while
	// holding the process's write lane.
	blockedChunk := base64.StdEncoding.EncodeToString(make([]byte, 1<<20))
	smallChunk := base64.StdEncoding.EncodeToString([]byte("queued"))
	send(`{"id":3,"method":"` + MethodProcessWrite + `","params":{"processId":"a","chunk":"` + blockedChunk + `","writeId":"first"}}`)
	send(`{"id":"same-process","method":"` + MethodProcessWrite + `","params":{"processId":"a","chunk":"` + smallChunk + `","writeId":"second"}}`)
	send(`{"id":"other-process","method":"` + MethodProcessWrite + `","params":{"processId":"b","chunk":"` + smallChunk + `","writeId":"independent"}}`)

	// Another process is not behind the blocked lane.
	if response := nextResponse(t, 5*time.Second); response.id != "other-process" {
		t.Fatalf("first settled response = %q, want the other process to pass the blocked lane", response.id)
	}
	// The blocked write really is blocked: nothing from process "a" settles while
	// its pipe is full, so the lane - not scheduling luck - holds the next chunk.
	select {
	case line := <-responses:
		t.Fatalf("process a settled %q while its first write was blocked", line.id)
	case <-time.After(150 * time.Millisecond):
	}
	// The same process only settles after the blocked write, and in arrival order.
	if response := nextResponse(t, 20*time.Second); response.id != "3" {
		t.Fatalf("second settled response = %q, want the blocked write to settle first", response.id)
	}
	if response := nextResponse(t, 20*time.Second); response.id != "same-process" {
		t.Fatalf("third settled response = %q, want the queued write to follow the blocked one", response.id)
	}
}
