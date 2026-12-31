package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

type mcpTaskPrompt struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type mcpTaskInputEvent struct {
	key   string
	value any
	err   error
}

type mcpTaskDriver struct {
	ctx            context.Context
	client         *httpClient
	stdio          *stdioClient
	serverName     string
	threadID       string
	turnID         string
	itemID         string
	roots          []MCPRoot
	elicitation    MCPElicitationHandler
	progress       MCPProgressHandler
	features       mcpClientFeatures
	meta           any
	metaForSession func(json.RawMessage) (any, error)
	lease          *mcpChatLease
	requestTimeout time.Duration
	initial        mcpTask
	current        mcpTask
	started        time.Time
	answered       map[string]struct{}
	collected      map[string]any
	prompts        map[string]*mcpTaskPrompt
	events         chan mcpTaskInputEvent
	schedule       mcpPollSchedule
	progressState  mcpTaskProgressTracker
	terminal       bool
	result         *MCPToolCallResponse
	sleep          func(context.Context, time.Duration) error
}

func newMCPTaskDriver(ctx context.Context, progress MCPProgressHandler, initial mcpTask) *mcpTaskDriver {
	if ctx == nil {
		ctx = context.Background()
	}
	return &mcpTaskDriver{
		ctx:           ctx,
		progress:      progress,
		features:      mcpClientFeatures{},
		initial:       initial,
		current:       initial,
		answered:      map[string]struct{}{},
		collected:     map[string]any{},
		prompts:       map[string]*mcpTaskPrompt{},
		events:        make(chan mcpTaskInputEvent, 16),
		progressState: mcpTaskProgressTracker{handler: progress},
		sleep:         sleepMCPTaskContext,
	}
}

func sleepMCPTaskContext(ctx context.Context, delay time.Duration) error {
	return sleepMCPTaskContextWithClose(ctx, nil, delay)
}

func (d *mcpTaskDriver) closeWaiter() <-chan struct{} {
	if d == nil {
		return nil
	}
	if d.stdio != nil {
		return d.stdio.connectionCloseWaiter()
	}
	if d.client != nil {
		return d.client.connectionCloseWaiter()
	}
	return nil
}

func (d *mcpTaskDriver) leaseCancelWaiter() <-chan struct{} {
	if d == nil || d.lease == nil {
		return nil
	}
	return d.lease.cancelWaiter()
}

func (d *mcpTaskDriver) sleepContext(ctx context.Context, delay time.Duration) error {
	return sleepMCPTaskContextWithCloses(ctx, d.closeWaiter(), d.leaseCancelWaiter(), delay)
}

func sleepMCPTaskContextWithClose(ctx context.Context, closed <-chan struct{}, delay time.Duration) error {
	return sleepMCPTaskContextWithCloses(ctx, closed, nil, delay)
}

func sleepMCPTaskContextWithCloses(ctx context.Context, closed <-chan struct{}, leaseCancel <-chan struct{}, delay time.Duration) error {
	if delay <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-closed:
			return io.ErrClosedPipe
		case <-leaseCancel:
			return errMCPConnectionLeaseReleased
		default:
			return nil
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		return io.ErrClosedPipe
	case <-leaseCancel:
		return errMCPConnectionLeaseReleased
	case <-timer.C:
		return nil
	}
}

func (d *mcpTaskDriver) notificationFields() *MCPProgressNotification {
	return &MCPProgressNotification{
		ServerName: strings.TrimSpace(d.serverName),
		ThreadID:   strings.TrimSpace(d.threadID),
		TurnID:     strings.TrimSpace(d.turnID),
		ItemID:     strings.TrimSpace(d.itemID),
	}
}

func (d *mcpTaskDriver) connectionClosed() bool {
	if d.client != nil {
		return d.client.closeRequested.Load()
	}
	if d.stdio != nil {
		return !d.stdio.connectionAlive()
	}
	return true
}

func (d *mcpTaskDriver) leaseCancelled() bool {
	return d != nil && d.lease != nil && d.lease.isCancelled()
}

func (d *mcpTaskDriver) sendTaskRPC(ctx context.Context, method string, params any, out any) error {
	if d.client != nil {
		return d.client.taskRPC(ctx, d, method, params, out)
	}
	if d.stdio != nil {
		return d.stdio.taskRPC(ctx, d, method, params, out)
	}
	return errors.New("MCP task connection is unavailable")
}

// stdioTaskRPC sends tasks/get, tasks/update or tasks/cancel on an accepted
// stdio connection. Task follow-ups retain the caller's original metadata,
// advertise the tasks extension, and do not replay the original tools/call.
func (c *stdioClient) taskRPC(ctx context.Context, driver *mcpTaskDriver, method string, params any, out any) error {
	if c == nil {
		return io.ErrClosedPipe
	}
	if !c.connectionAlive() {
		return io.ErrClosedPipe
	}
	if ctx == nil {
		ctx = context.Background()
	}
	options := &stdioCallOptions{}
	if driver != nil {
		options = &stdioCallOptions{
			ServerName:  driver.serverName,
			ThreadID:    driver.threadID,
			TurnID:      driver.turnID,
			ItemID:      driver.itemID,
			Roots:       driver.roots,
			Elicitation: driver.elicitation,
			Progress:    driver.progress,
			Lease:       driver.lease,
		}
	}
	requestParams := params
	if object, err := mcpParamsObject(params); err == nil {
		clone := cloneAnyMap(object)
		if clone == nil {
			clone = map[string]any{}
		}
		if driver != nil && driver.meta != nil {
			meta, _ := clone["_meta"].(map[string]any)
			meta = cloneAnyMap(meta)
			if meta == nil {
				meta = map[string]any{}
			}
			if base, ok := driver.meta.(map[string]any); ok {
				for key, value := range base {
					if _, protected := meta[key]; !protected {
						meta[key] = cloneJSONValue(value)
					}
				}
			}
			clone["_meta"] = meta
		}
		requestParams = clone
	}
	features := c.clientFeatures()
	if driver != nil {
		features = driver.features
	}
	features = mcpClientFeaturesWithTasks(features, true)
	if driver != nil && driver.meta != nil {
		requestParams = mcpParamsWithTasksClientCapabilities(requestParams, features)
	}
	requestParams = mcpParamsWithProtocolMetadataForFeatures(requestParams, c.protocolModeSnapshot(), features)
	if c.protocolModeSnapshot() == MCPProtocol20260728 {
		// Protocol metadata rebuilds clientCapabilities from features. Make sure
		// the task extension is present even when the base features are minimal.
		requestParams = mcpParamsWithTasksClientCapabilities(requestParams, features)
		requestParams = mcpParamsWithProtocolMetadataForFeatures(requestParams, c.protocolModeSnapshot(), mcpClientFeaturesWithTasks(features, true))
	}
	response, err := c.doRequestWithFeatures(ctx, options, method, requestParams, mcpClientFeaturesWithTasks(features, true))
	if err != nil {
		return err
	}
	if response.Error != nil {
		return newMCPRemoteError(method, response.Error)
	}
	if response.Result == nil {
		if method == "tasks/get" {
			return errors.New("unexpected MCP task response")
		}
		return errors.New("unexpected MCP task acknowledgement")
	}
	if method == "tasks/get" {
		if err := validateMCPTaskResponse(*response.Result); err != nil {
			return err
		}
		if out != nil {
			return json.Unmarshal(*response.Result, out)
		}
		return nil
	}
	if err := validateMCPTaskAck(*response.Result); err != nil {
		return err
	}
	if out != nil {
		return json.Unmarshal(*response.Result, out)
	}
	return nil
}

func (d *mcpTaskDriver) pollOnce(remaining time.Duration) (*mcpDetailedTask, error) {
	var raw json.RawMessage
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	ctx, cancel := context.WithTimeout(d.ctx, remaining)
	defer cancel()
	if err := d.sendTaskRPC(ctx, "tasks/get", map[string]any{"taskId": d.initial.TaskID}, &raw); err != nil {
		var tooLarge *mcpHTTPResponseTooLargeError
		if errors.As(err, &tooLarge) {
			tooLarge.TaskPoll = true
		}
		return nil, err
	}
	return decodeMCPGetTaskResult(raw, d.initial.TaskID)
}

func decodeMCPGetTaskResult(raw json.RawMessage, expectedTaskID string) (*mcpDetailedTask, error) {
	var payload mcpTaskPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, errors.New("unexpected MCP task response")
	}
	detailed, err := payload.detailed()
	if err != nil {
		return nil, err
	}
	if detailed.Task.TaskID != expectedTaskID {
		return nil, errors.New("MCP task identity changed")
	}
	return &detailed, nil
}

func (d *mcpTaskDriver) poll(interval time.Duration) (*mcpDetailedTask, error) {
	timeout := d.requestTimeout
	if timeout <= 0 {
		timeout = mcpTaskDefaultRequestTimeout
	}
	deadline := time.Now().Add(timeout)
	attempt := 0
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, redactMCPTaskError(nilContextError(d.ctx, context.DeadlineExceeded))
		}
		detailed, err := d.pollOnce(remaining)
		if err == nil {
			return detailed, nil
		}
		retryDelay, ok := mcpTaskPollRetryDelay(err, attempt)
		if !ok {
			return nil, redactMCPTaskError(err)
		}
		delay := interval
		if retryDelay > delay {
			delay = retryDelay
		}
		if delay >= time.Until(deadline) {
			return nil, redactMCPTaskError(err)
		}
		if err := d.sleepContext(d.ctx, delay); err != nil {
			return nil, redactMCPTaskError(err)
		}
		attempt++
	}
}

func nilContextError(ctx context.Context, fallback error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return fallback
}

func mcpTaskPollRetryDelay(err error, attempt int) (time.Duration, bool) {
	if attempt < 0 || attempt >= len(mcpTaskPollRetryDelays) {
		return 0, false
	}
	if !isRetryableMCPStreamableHTTPError(err) {
		return 0, false
	}
	delay := mcpTaskPollRetryDelays[attempt]
	var statusErr *mcpHTTPStatusError
	if errors.As(err, &statusErr) && statusErr.RetryAfter > delay {
		delay = statusErr.RetryAfter
	}
	return delay, true
}

func (d *mcpTaskDriver) finish() (*MCPToolCallResponse, error) {
	defer func() {
		d.clearInputs()
		d.cancelPendingTask()
	}()
	if d.ctx == nil {
		d.ctx = context.Background()
	}
	// Rust initializes the TTL clock when PendingTask::drive begins, after the
	// accepted task response has been returned to the caller.
	d.started = time.Now()
	if d.current.TaskID == "" {
		d.current = d.initial
	}
	d.progressState.report(d.ctx, d.notificationFields(), &d.current)
	for {
		if d.connectionClosed() {
			return nil, redactMCPTaskError(io.ErrClosedPipe)
		}
		if d.leaseCancelled() {
			return nil, redactMCPTaskError(errMCPConnectionLeaseReleased)
		}
		interval := d.schedule.nextDelay(&d.current, time.Since(d.started))
		if d.readyForUpdate() {
			if err := d.sendInputUpdate(); err != nil {
				return nil, err
			}
			if d.terminal {
				return d.result, nil
			}
			continue
		}
		if len(d.prompts) == 0 && len(d.collected) == 0 {
			if err := d.sleepContext(d.ctx, interval); err != nil {
				return nil, redactMCPTaskError(err)
			}
			detailed, err := d.poll(interval)
			if err != nil {
				return nil, err
			}
			done, err := d.applyDetailed(detailed)
			if err != nil {
				return nil, err
			}
			if done {
				return d.result, nil
			}
			continue
		}
		ready, err := d.waitForInputsOrInterval(interval)
		if err != nil {
			return nil, redactMCPTaskError(err)
		}
		if ready {
			if err := d.sendInputUpdate(); err != nil {
				return nil, err
			}
			if d.terminal {
				return d.result, nil
			}
			continue
		}
		detailed, err := d.poll(interval)
		if err != nil {
			return nil, err
		}
		done, err := d.applyDetailed(detailed)
		if err != nil {
			return nil, err
		}
		if done {
			return d.result, nil
		}
	}
}

func (d *mcpTaskDriver) readyForUpdate() bool {
	return len(d.prompts) == 0 && len(d.collected) > 0
}

func (d *mcpTaskDriver) waitForInputsOrInterval(interval time.Duration) (bool, error) {
	if d.readyForUpdate() {
		return true, nil
	}
	closed := d.closeWaiter()
	leaseCancel := d.leaseCancelWaiter()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return false, d.ctx.Err()
		case <-closed:
			return false, io.ErrClosedPipe
		case <-leaseCancel:
			return false, errMCPConnectionLeaseReleased
		case event := <-d.events:
			d.acceptInputEvent(event)
			if d.readyForUpdate() {
				return true, nil
			}
		case <-timer.C:
			return false, nil
		}
	}
}

func (d *mcpTaskDriver) acceptInputEvent(event mcpTaskInputEvent) {
	prompt, ok := d.prompts[event.key]
	if !ok || prompt == nil {
		return
	}
	delete(d.prompts, event.key)
	if prompt.cancel != nil {
		prompt.cancel()
	}
	if event.err != nil {
		d.collected[event.key] = event
		return
	}
	d.collected[event.key] = event.value
}

func (d *mcpTaskDriver) sendInputUpdate() error {
	responses := make(map[string]any, len(d.collected))
	for key, value := range d.collected {
		if event, ok := value.(mcpTaskInputEvent); ok && event.err != nil {
			return event.err
		}
		responses[key] = value
	}
	if len(responses) == 0 {
		return nil
	}
	d.schedule.fallback = 0
	for key := range responses {
		d.answered[key] = struct{}{}
	}
	d.collected = map[string]any{}
	timeout := d.requestTimeout
	if timeout <= 0 {
		timeout = mcpTaskDefaultRequestTimeout
	}
	ctx, cancel := context.WithTimeout(d.ctx, timeout)
	defer cancel()
	if err := d.sendTaskRPC(ctx, "tasks/update", map[string]any{
		"taskId":         d.initial.TaskID,
		"inputResponses": responses,
	}, nil); err != nil {
		if challenge, ok := mcpTaskAuthChallengeError(err); ok {
			d.terminal = true
			d.result = challenge
			return nil
		}
		return redactMCPTaskError(err)
	}
	return nil
}

// mcpTaskAuthChallengeError mirrors Rust's authentication-required task
// handling: a 401 WWW-Authenticate challenge from tasks/update becomes an
// error-shaped CallToolResult carrying the challenge in _meta, rather than a
// transport failure error.
func mcpTaskAuthChallengeError(err error) (*MCPToolCallResponse, bool) {
	var statusErr *mcpHTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusUnauthorized || len(statusErr.WWWAuthenticate) == 0 {
		return nil, false
	}
	isError := true
	return &MCPToolCallResponse{
		Content: []MCPToolCallContent{{
			Type: "text",
			Text: "Authentication required",
		}},
		IsError: &isError,
		Meta: map[string]any{
			"mcp/www_authenticate": append([]string(nil), statusErr.WWWAuthenticate...),
		},
	}, true
}

func (d *mcpTaskDriver) cancelPendingTask() {
	if d == nil || d.terminal {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), 5*time.Second)
	defer cancel()
	_ = d.sendTaskRPC(ctx, "tasks/cancel", map[string]any{"taskId": d.initial.TaskID}, nil)
}

func (d *mcpTaskDriver) clearInputs() {
	for _, prompt := range d.prompts {
		if prompt != nil && prompt.cancel != nil {
			prompt.cancel()
		}
	}
	d.prompts = map[string]*mcpTaskPrompt{}
	d.answered = map[string]struct{}{}
	d.collected = map[string]any{}
}

func (d *mcpTaskDriver) applyDetailed(detailed *mcpDetailedTask) (bool, error) {
	if detailed == nil {
		return false, errors.New("MCP task response is nil")
	}
	if detailed.Task.TaskID != d.initial.TaskID {
		return false, errors.New("MCP task identity changed")
	}
	d.current = detailed.Task
	switch detailed.Task.Status {
	case mcpTaskStatusWorking:
		d.progressState.report(d.ctx, d.notificationFields(), &detailed.Task)
		d.clearInputs()
		return false, nil
	case mcpTaskStatusInputRequired:
		if len(detailed.InputRequests) == 0 {
			return false, errors.New("empty MCP task input round")
		}
		d.progressState.report(d.ctx, d.notificationFields(), &detailed.Task)
		keys := make([]string, 0, len(detailed.InputRequests))
		for key := range detailed.InputRequests {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			req := detailed.InputRequests[key]
			if rpcErr := validateMCPToolInputRequest(req.Method, req.Params, d.features); rpcErr != nil {
				return false, newMCPRemoteError(req.Method, rpcErr)
			}
		}
		for key := range d.answered {
			if _, ok := detailed.InputRequests[key]; !ok {
				delete(d.answered, key)
			}
		}
		for key := range d.collected {
			if _, ok := detailed.InputRequests[key]; !ok {
				delete(d.collected, key)
			}
		}
		for key, prompt := range d.prompts {
			if _, ok := detailed.InputRequests[key]; !ok {
				if prompt != nil && prompt.cancel != nil {
					prompt.cancel()
				}
				delete(d.prompts, key)
			}
		}
		for _, key := range keys {
			if _, ok := d.answered[key]; ok {
				continue
			}
			if _, ok := d.collected[key]; ok {
				continue
			}
			if _, ok := d.prompts[key]; ok {
				continue
			}
			req := detailed.InputRequests[key]
			base := contextWithMCPClientContextAndRoots(d.ctx, d.threadID, d.turnID, d.itemID, d.roots)
			promptCtx, cancel := context.WithCancel(base)
			d.prompts[key] = &mcpTaskPrompt{ctx: promptCtx, cancel: cancel}
			go func(key string, req mcpTaskInputRequest, promptCtx context.Context) {
				value, rpcErr := mcpToolInputRequestResult(promptCtx, d.serverName, d.elicitation, req.Method, nextMCPInputRequestIDValue(), req.Params)
				var err error
				if rpcErr != nil {
					err = newMCPRemoteError(req.Method, rpcErr)
				}
				select {
				case d.events <- mcpTaskInputEvent{key: key, value: value, err: err}:
				case <-promptCtx.Done():
				case <-d.ctx.Done():
				}
			}(key, req, promptCtx)
		}
		return false, nil
	case mcpTaskStatusCompleted:
		d.terminal = true
		response, err := decodeMCPTaskToolResult(detailed.Result)
		if err != nil {
			return false, err
		}
		d.result = response
		return true, nil
	case mcpTaskStatusFailed:
		d.terminal = true
		var rpcErr stdioRPCError
		if err := json.Unmarshal(detailed.Error, &rpcErr); err != nil {
			return false, errors.New("unexpected MCP task response")
		}
		return false, &mcpTaskProtocolError{
			Code: rpcErr.Code, Message: rpcErr.Message,
			Data: append(json.RawMessage(nil), rpcErr.Data...), JSONMethod: "tasks/get",
		}
	case mcpTaskStatusCancelled:
		d.terminal = true
		return false, errors.New("MCP task was cancelled")
	default:
		return false, errors.New("unsupported MCP task status")
	}
}
