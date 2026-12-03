package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/model"
	"codex_go/session"
)

// Keeps Rust's thread/resume contract: a concurrent exec resume of a live
// thread fails with the app-server-style conflict before any event is emitted.
func TestRunExecResumeRejectsConcurrentWriterLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "thread-busy",
		SessionID: "thread-busy",
		Title:     "Busy",
		Preview:   "old user",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Items: []session.Item{
			{ID: "old-user", Type: "message", Role: "user", Text: "old user", CreatedAt: now},
			{ID: "old-assistant", Type: "agent_message", Role: "assistant", Text: "old answer", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	owner, err := store.AcquireWriter("thread-busy")
	if err != nil {
		t.Fatalf("AcquireWriter returned error: %v", err)
	}
	defer func() { _ = owner.Close() }()

	runner := NewRunner(home)
	var stdout, stderr bytes.Buffer
	_, err = runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "resume",
			JSON:       true,
			Resume:     cli.ExecResumeOptions{SessionID: "thread-busy", Prompt: "next"},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("Run returned nil error, want active writer conflict")
	}
	want := "thread/resume: thread/resume failed: thread thread-busy already has an active writer (code -32600)"
	if err.Error() != want {
		t.Fatalf("Run error = %q, want %q", err.Error(), want)
	}
	if stdout.Len() != 0 {
		t.Fatalf("Run emitted events before the conflict: %q", stdout.String())
	}
}

// Two independent exec runners resuming one thread must behave like two Codex
// processes: exactly one owns the writer, the other fails fast with Rust's
// thread/resume conflict and no public events.
func TestRunExecResumeConcurrentWritersRejectsOneLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "thread-race",
		SessionID: "thread-race",
		Title:     "Race",
		Preview:   "old user",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Items: []session.Item{
			{ID: "old-user", Type: "message", Role: "user", Text: "old user", CreatedAt: now},
			{ID: "old-assistant", Type: "agent_message", Role: "assistant", Text: "old answer", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWriters := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseWriters()

	newRunner := func() *Runner {
		runner := NewRunner(home)
		runner.Agent = &blockingMessageAgent{message: "concurrent ok", started: started, release: release}
		runner.Now = func() time.Time { return now.Add(time.Minute) }
		return runner
	}
	type outcome struct {
		err    error
		stdout string
	}
	results := make(chan outcome, 2)
	run := func(runner *Runner) {
		var stdout, stderr bytes.Buffer
		_, err := runner.Run(Request{
			Exec: cli.ExecOptions{
				Subcommand: "resume",
				JSON:       true,
				Resume:     cli.ExecResumeOptions{SessionID: "thread-race", Prompt: "next"},
			},
		}, strings.NewReader(""), &stdout, &stderr)
		results <- outcome{err: err, stdout: stdout.String()}
	}
	go run(newRunner())
	go run(newRunner())

	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("neither concurrent resume reached the model call")
	}

	var conflict *outcome
	for conflict == nil {
		select {
		case candidate := <-results:
			if candidate.err == nil {
				t.Fatal("a concurrent resume finished while the writer was held")
			}
			conflict = &candidate
		case <-time.After(15 * time.Second):
			t.Fatal("competing resume did not report the active-writer conflict")
		}
	}
	want := "thread/resume: thread/resume failed: thread thread-race already has an active writer (code -32600)"
	if conflict.err.Error() != want {
		t.Fatalf("conflict error = %q, want %q", conflict.err.Error(), want)
	}
	if conflict.stdout != "" {
		t.Fatalf("losing resume emitted events: %q", conflict.stdout)
	}

	releaseWriters()
	winner := <-results
	if winner.err != nil {
		t.Fatalf("winning resume error: %v", winner.err)
	}
	if !strings.Contains(winner.stdout, "thread.started") || !strings.Contains(winner.stdout, "turn.completed") {
		t.Fatalf("winning resume events = %q", winner.stdout)
	}
}

// A finished exec run must hand the writer to the next process: the deferred
// release is what lets the next resume of the same thread succeed.
func TestRunExecResumeReleasesWriterForNextRunLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "thread-sequential",
		SessionID: "thread-sequential",
		Title:     "Sequential",
		Preview:   "old user",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Items: []session.Item{
			{ID: "old-user", Type: "message", Role: "user", Text: "old user", CreatedAt: now},
			{ID: "old-assistant", Type: "agent_message", Role: "assistant", Text: "old answer", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	runResume := func(prompt string, agent *recordingAgent) {
		runner := NewRunner(home)
		runner.Agent = agent
		runner.Now = func() time.Time { return now.Add(time.Minute) }
		var stdout, stderr bytes.Buffer
		if _, err := runner.Run(Request{
			Exec: cli.ExecOptions{
				Subcommand: "resume",
				Resume:     cli.ExecResumeOptions{SessionID: "thread-sequential", Prompt: prompt},
			},
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("Run(%q) returned error: %v (stderr %q)", prompt, err, stderr.String())
		}
	}
	runResume("first question", &recordingAgent{message: "first answer"})
	second := &recordingAgent{message: "second answer"}
	runResume("second question", second)
	raw, err := json.Marshal(second.request.InputItems)
	if err != nil {
		t.Fatalf("marshal second request: %v", err)
	}
	if !strings.Contains(string(raw), "first answer") {
		t.Fatalf("second resume lost the first writer's turn: %s", raw)
	}
}

type blockingMessageAgent struct {
	message string
	started chan struct{}
	release <-chan struct{}
}

func (a *blockingMessageAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	select {
	case a.started <- struct{}{}:
	default:
	}
	select {
	case <-a.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &model.AgentResponse{
		Message: a.message,
		Items: []model.AgentItem{{
			ID:   "concurrent-message",
			Type: "agent_message",
			Text: a.message,
		}},
		Usage:      model.AgentUsage{InputTokens: 2, OutputTokens: 3},
		Model:      request.Model,
		ProviderID: request.ProviderID,
	}, nil
}

// Rust keeps the writer for live threads, but an ephemeral run never persists a
// rollout, so it must not contend with a real writer for the same thread. The
// persistent contender below proves the lock is still enforced.
func TestRunExecResumeEphemeralSkipsWriterLockLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "thread-ephemeral",
		SessionID: "thread-ephemeral",
		Title:     "Ephemeral",
		Preview:   "old user",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Items: []session.Item{
			{ID: "old-user", Type: "message", Role: "user", Text: "old user", CreatedAt: now},
			{ID: "old-assistant", Type: "agent_message", Role: "assistant", Text: "old answer", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	owner, err := store.AcquireWriter("thread-ephemeral")
	if err != nil {
		t.Fatalf("AcquireWriter returned error: %v", err)
	}
	defer func() { _ = owner.Close() }()

	runner := NewRunner(home)
	runner.Agent = &recordingAgent{message: "ephemeral answer"}
	runner.Now = func() time.Time { return now.Add(time.Minute) }
	var stdout, stderr bytes.Buffer
	if _, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "resume",
			Ephemeral:  true,
			JSON:       true,
			Resume:     cli.ExecResumeOptions{SessionID: "thread-ephemeral", Prompt: "next"},
		},
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("ephemeral resume returned error: %v (stderr %q)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"turn.completed"`) {
		t.Fatalf("ephemeral resume did not complete: %q", stdout.String())
	}

	contender := NewRunner(home)
	contender.Agent = &recordingAgent{message: "should not run"}
	_, err = contender.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "resume",
			JSON:       true,
			Resume:     cli.ExecResumeOptions{SessionID: "thread-ephemeral", Prompt: "next"},
		},
	}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "already has an active writer") {
		t.Fatalf("persistent resume error = %v, want the active writer conflict", err)
	}
}

// Rust's typed request layer names the app-server method it was called with, so
// a fork conflict renders as thread/fork and a resume conflict as thread/resume.
func TestExecThreadWriterErrorNamesAppServerMethodLikeRust(t *testing.T) {
	conflict := fmt.Errorf("%w: thread thread-x already has an active writer", session.ErrConflict)
	if got, want := execThreadWriterError(execThreadForkMethod, conflict).Error(),
		"thread/fork: thread/fork failed: thread thread-x already has an active writer (code -32600)"; got != want {
		t.Fatalf("fork conflict = %q, want %q", got, want)
	}
	if got, want := execThreadWriterError(execThreadResumeMethod, conflict).Error(),
		"thread/resume: thread/resume failed: thread thread-x already has an active writer (code -32600)"; got != want {
		t.Fatalf("resume conflict = %q, want %q", got, want)
	}
	other := errors.New("boom")
	if got := execThreadWriterError(execThreadResumeMethod, other); got != other {
		t.Fatalf("non-conflict error = %v, want it unchanged", got)
	}
	if got := execThreadWriterError(execThreadResumeMethod, nil); got != nil {
		t.Fatalf("nil error = %v, want nil", got)
	}
	if got := execResumeMethodForRequest(&Request{Exec: cli.ExecOptions{Subcommand: "fork"}}); got != execThreadForkMethod {
		t.Fatalf("fork method = %q, want %q", got, execThreadForkMethod)
	}
	if got := execResumeMethodForRequest(&Request{Exec: cli.ExecOptions{Subcommand: "resume"}}); got != execThreadResumeMethod {
		t.Fatalf("resume method = %q, want %q", got, execThreadResumeMethod)
	}
	if got := execResumeMethodForRequest(nil); got != execThreadResumeMethod {
		t.Fatalf("nil request method = %q, want %q", got, execThreadResumeMethod)
	}
}
