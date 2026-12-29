package cloudbackend

// Rust #70011: a Cloud archive checks the login that opened this connection
// before stopping the selected task and again before sending. While that check
// is blocked, commands for unrelated tasks can pass the archive in order to
// keep interrupts and history reads responsive. Never let a later request for
// a queued task jump ahead of its own earlier command.

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"codex_go/appserver"
	"codex_go/cloudclient"
)

// cloudArchiveLoginTimeout mirrors Rust CLOUD_ARCHIVE_LOGIN_TIMEOUT. It bounds
// one login verification, including a recheck after an intervening command.
var cloudArchiveLoginTimeout = 8 * time.Second

// archiveLoginWait is the in-flight login check shared across an independent
// command that passes a waiting archive. The deadline is kept across rechecks
// so the intervening command cannot extend the archive's dispatch budget.
type archiveLoginWait struct {
	deadline time.Time
	result   <-chan bool
}

// startArchiveLoginCheck runs LoginCurrent on its own goroutine so a slow
// keyring read cannot block the dispatch worker. The buffered result channel
// lets a timed-out check finish without blocking that goroutine.
func (c *Client) startArchiveLoginCheck(deadline time.Time) *archiveLoginWait {
	result := make(chan bool, 1)
	go func() {
		ok := c != nil && c.recoveryOptions.LoginCurrent != nil && c.recoveryOptions.LoginCurrent()
		result <- ok
	}()
	return &archiveLoginWait{deadline: deadline, result: result}
}

// requestThreadScope returns the conversation a request belongs to. It is the
// Go analogue of Rust ClientRequestSerializationScope::Thread plus the explicit
// thread/turns/list and thread/items/list arms; thread/start and thread/list
// have no thread scope.
func requestThreadScope(method appserver.Method, params json.RawMessage) (string, bool) {
	switch method {
	case appserver.MethodThreadStart, appserver.MethodThreadList,
		appserver.MethodGetAccount, appserver.MethodInitialize,
		appserver.MethodThreadLoadedList:
		return "", false
	}
	var decoded struct {
		ThreadID string `json:"threadId"`
	}
	if len(params) == 0 || json.Unmarshal(params, &decoded) != nil {
		return "", false
	}
	threadID := strings.TrimSpace(decoded.ThreadID)
	if threadID == "" {
		return "", false
	}
	return threadID, true
}

// archiveIndependentMethod mirrors Rust's allowed operations that may pass a
// Cloud archive waiting for its login check.
func archiveIndependentMethod(method appserver.Method) bool {
	switch method {
	case appserver.MethodTurnInterrupt,
		appserver.MethodThreadRealtimeStop,
		appserver.MethodThreadRead,
		appserver.MethodThreadItemsList,
		appserver.MethodThreadTurnsList:
		return true
	default:
		return false
	}
}

// pendingThreadScope reports the task a queued request belongs to, so a later
// read for that task cannot bypass its own earlier command.
func pendingThreadScope(pending *pendingRequest) (string, bool) {
	if pending == nil {
		return "", false
	}
	return requestThreadScope(pending.method, pending.params)
}

// archiveCommandCanBypass reports whether next may run immediately while
// command is waiting for its Cloud login check. A command for the same task or
// for a task that already has a queued command stays in order.
func archiveCommandCanBypass(command *pendingRequest, next *pendingRequest, waiting []*pendingRequest) bool {
	if !archiveIndependentMethod(next.method) {
		return false
	}
	archiveThread, ok := requestThreadScope(command.method, command.params)
	if !ok {
		return false
	}
	nextThread, ok := pendingThreadScope(next)
	if !ok || nextThread == archiveThread {
		return false
	}
	for _, prior := range waiting {
		if priorThread, priorOK := pendingThreadScope(prior); priorOK && priorThread == nextThread {
			return false
		}
	}
	return true
}

// sendArchiveLoginFailure reports the connected sign-in changed without
// blocking the worker if the caller has already abandoned the request.
func sendArchiveLoginFailure(command *pendingRequest) {
	if command == nil || command.reply == nil {
		return
	}
	if command.cancel != nil {
		command.cancel()
	}
	select {
	case command.reply <- requestReply{err: signInChangedRPCError()}:
	default:
	}
}

// cancelArchiveRequest answers an archive whose caller abandoned it before
// dispatch. The Cloud archive must not run after its context is canceled.
func cancelArchiveRequest(command *pendingRequest) {
	if command == nil || command.reply == nil {
		return
	}
	if command.cancel != nil {
		command.cancel()
	}
	message := "request canceled"
	if command.ctx != nil && command.ctx.Err() != nil {
		message = command.ctx.Err().Error()
	}
	select {
	case command.reply <- requestReply{err: &RPCError{Code: internalErrorCode, Message: message}}:
	default:
	}
}

// waitForArchiveLogin runs the Rust #70011 archive preflight loop for command.
// It returns the next command the worker should handle and whether the worker
// should keep running. An independent command is returned immediately after
// the archive is pushed to the front of waiting; the remaining login check is
// retained so it resumes on the next archive pass.
func (c *Client) waitForArchiveLogin(
	ctx context.Context,
	command *pendingRequest,
	threadID string,
	waiting *[]*pendingRequest,
	interrupted **archiveLoginWait,
) (*pendingRequest, bool) {
	var wait *archiveLoginWait
	stale := false
	if *interrupted != nil {
		wait = *interrupted
		*interrupted = nil
		stale = true
	} else {
		deadline := time.Now().Add(cloudArchiveLoginTimeout)
		wait = c.startArchiveLoginCheck(deadline)
	}
	for {
		c.serviceHeldRecovery()
		if command.ctx != nil && command.ctx.Err() != nil {
			cancelArchiveRequest(command)
			return nil, true
		}
		if wait == nil {
			deadline := time.Now().Add(cloudArchiveLoginTimeout)
			wait = c.startArchiveLoginCheck(deadline)
			stale = false
		}
		remaining := time.Until(wait.deadline)
		if remaining <= 0 {
			sendArchiveLoginFailure(command)
			return nil, true
		}
		timer := time.NewTimer(remaining)
		var activeEvents <-chan cloudclient.Event
		var activeErrs <-chan error
		if c.active != nil {
			activeEvents = c.active.events
			activeErrs = c.active.errs
		}
		var requestCh <-chan *pendingRequest = c.requests
		if len(*waiting) >= commandBufferSize {
			// Rust stops receiving while the deferred queue is full, leaving
			// capacity for callers and letting shutdown/Cancel wake the loop.
			requestCh = nil
		}
		var commandDone <-chan struct{}
		if command.ctx != nil {
			commandDone = command.ctx.Done()
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			cancelArchiveRequest(command)
			return nil, false
		case <-commandDone:
			timer.Stop()
			cancelArchiveRequest(command)
			return nil, true
		case <-c.stopping:
			timer.Stop()
			return nil, false
		case current := <-wait.result:
			timer.Stop()
			if !current || !time.Now().Before(wait.deadline) {
				sendArchiveLoginFailure(command)
				return nil, true
			}
			if stale {
				// An intervening command can outlive the read. Finish that
				// read before starting another, preserving the dispatch deadline.
				stale = false
				wait = c.startArchiveLoginCheck(wait.deadline)
				continue
			}
			return command, true
		case <-timer.C:
			sendArchiveLoginFailure(command)
			return nil, true
		case next := <-requestCh:
			timer.Stop()
			if next == nil {
				return nil, false
			}
			if archiveCommandCanBypass(command, next, *waiting) {
				*interrupted = wait
				*waiting = append([]*pendingRequest{command}, (*waiting)...)
				return next, true
			}
			*waiting = append(*waiting, next)
		case event, ok := <-activeEvents:
			timer.Stop()
			c.forwardStreamEvent(c.active, event, ok)
		case err, ok := <-activeErrs:
			timer.Stop()
			c.forwardStreamError(c.active, err, ok)
		}
	}
}
