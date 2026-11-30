package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"codex_go/tool"
)

type stdioHostServer struct {
	ctx     context.Context
	read    func(*ClientToHost) (bool, error)
	writeFn func(any) error

	writeMu         sync.Mutex
	mu              sync.Mutex
	sessions        map[SessionID]*stdioHostSession
	seen            map[SessionID]struct{}
	requests        map[RequestID]*stdioHostRequest
	pending         map[DelegateRequestID]chan delegateHostResult
	pendingCount    int
	pendingSession  map[SessionID]int
	activeCells     map[activeCellKey]struct{}
	delegateLimit   int
	activeCellLimit int
	enforceSessions bool
	nextDelegate    atomic.Int64
	wg              sync.WaitGroup
	// toolPreloads are the trusted host helpers each cell installs when its
	// catalog exposes the matching nested tool (Rust #62430 HostState).
	toolPreloads     []tool.CodeModeToolPreload
	sessionHeartbeat func(SessionID, uint32)
}

type codemodeHostOptions struct {
	sessionHeartbeat func(SessionID, uint32)
	// enforceSessionDelegateLimits mirrors the structured gRPC service, where
	// each session owns a callback budget in addition to the shared host budget.
	enforceSessionDelegateLimits bool
	// toolPreloads are the trusted helpers this host installs in every session
	// (Rust #62430 run_stdio_with_tool_preloads).
	toolPreloads []tool.CodeModeToolPreload
}

type activeCellKey struct {
	sessionID SessionID
	cellID    CellID
}

// stdioHostRequest tracks one in-flight host request. The yield signal is the
// per-request preempt token Rust hands to the runtime (#48123): an
// `operation/yield` frame cancels it so the observation ends early while the
// cell keeps running.
type stdioHostRequest struct {
	kind   string
	cancel context.CancelFunc
	yield  *tool.YieldSignal
}

type delegateHostResult struct {
	response DelegateResponse
	err      error
}

func RunStdioHost(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	return RunStdioHostWithToolPreloads(ctx, stdin, stdout, nil)
}

// RunStdioHostWithToolPreloads serves the stdio protocol with the host's trusted
// tool helpers, mirroring Rust #62430 run_stdio_with_tool_preloads.
func RunStdioHostWithToolPreloads(ctx context.Context, stdin io.Reader, stdout io.Writer, preloads []ToolPreload) error {
	reader := NewFramedReader(stdin)
	writer := NewFramedWriter(stdout)
	return runCodemodeHost(
		ctx,
		func(message *ClientToHost) (bool, error) { return reader.Read(message) },
		func(message any) error { return writer.Write(message) },
		codemodeHostOptions{toolPreloads: toolPreloadsForHost(preloads)},
	)
}

// runCodemodeHost runs the code-mode host protocol over an arbitrary message
// transport. Rust's gRPC stdio host serves the same logic over a framed gRPC
// stream (#52723).
func runCodemodeHost(ctx context.Context, read func(*ClientToHost) (bool, error), write func(any) error, options codemodeHostOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	host := &stdioHostServer{
		ctx: ctx, read: read, writeFn: write,
		sessions: map[SessionID]*stdioHostSession{}, seen: map[SessionID]struct{}{},
		requests: map[RequestID]*stdioHostRequest{}, pending: map[DelegateRequestID]chan delegateHostResult{},
		pendingSession: map[SessionID]int{}, activeCells: map[activeCellKey]struct{}{},
		delegateLimit: LegacyMaxPendingDelegateCalls, activeCellLimit: MaxActiveCells,
		enforceSessions:  options.enforceSessionDelegateLimits,
		toolPreloads:     options.toolPreloads,
		sessionHeartbeat: options.sessionHeartbeat,
	}
	if err := host.negotiate(); err != nil {
		return err
	}
	for {
		var message ClientToHost
		ok, err := host.read(&message)
		if err != nil {
			host.shutdown()
			return fmt.Errorf("failed to read code-mode client message: %w", err)
		}
		if !ok {
			host.shutdown()
			return nil
		}
		switch message.Type {
		case "operation/request":
			host.startRequest(message.ID, message.Request)
		case "operation/cancel":
			host.cancelRequest(message.ID)
		case "operation/yield":
			host.yieldRequest(message.ID)
		case "delegate/response":
			host.completeDelegate(message.DelegateID, message.DelegateResponse)
		case "connection/hello":
			host.shutdown()
			return errors.New("received a second code-mode client hello")
		}
	}
}

func (h *stdioHostServer) negotiate() error {
	var first ClientToHost
	ok, err := h.read(&first)
	if err != nil {
		return fmt.Errorf("failed to read code-mode client hello: %w", err)
	}
	if !ok {
		return nil
	}
	if first.Type != "connection/hello" || first.Hello == nil {
		_ = h.write(HandshakeRejected(InvalidHello("first message must be connection/hello")))
		return errors.New("first message must be connection/hello")
	}
	versions, _ := NewSupportedProtocolVersions(ProtocolV1)
	if !(&first.Hello.SupportedVersions).Contains(ProtocolV1) {
		return h.write(HandshakeRejected(NoCompatibleVersion(versions)))
	}
	// Rust #48123: the host advertises the supported optional capabilities the
	// client asked for, and rejects a required capability it cannot provide.
	supported := CapabilitySet{}
	for _, name := range []string{SessionCellExecutionResourceLimitsCapability, YieldObservationCapability, LargeDelegateCapacityCapability, ToolCatalogCapability} {
		if capability, err := NewCapability(name); err == nil {
			supported = append(supported, capability)
		}
	}
	hostCapabilities := CapabilitySet{}
	for _, capability := range first.Hello.RequiredCapabilities {
		if !(&supported).Contains(capability) {
			return h.write(HandshakeRejected(MissingRequiredCapability(capability)))
		}
		if !(&hostCapabilities).Contains(capability) {
			hostCapabilities = append(hostCapabilities, capability)
		}
	}
	for _, capability := range first.Hello.OptionalCapabilities {
		if (&supported).Contains(capability) && !(&hostCapabilities).Contains(capability) {
			hostCapabilities = append(hostCapabilities, capability)
		}
	}
	if (&hostCapabilities).Contains(Capability(LargeDelegateCapacityCapability)) {
		h.delegateLimit = MaxPendingDelegateCalls
	} else {
		h.delegateLimit = LegacyMaxPendingDelegateCalls
	}
	return h.write(HostHelloMessage(HostHello{SelectedVersion: ProtocolV1, Capabilities: hostCapabilities}))
}

func (h *stdioHostServer) startRequest(id RequestID, request *HostRequest) {
	requestCtx, cancel := context.WithCancel(h.ctx)
	kind := ""
	if request != nil {
		kind = request.Method
	}
	entry := &stdioHostRequest{kind: kind, cancel: cancel, yield: tool.NewYieldSignal()}
	h.mu.Lock()
	if len(h.requests) >= maxInFlightRequests {
		h.mu.Unlock()
		cancel()
		_ = h.write(HostOperationResponse(id, ResultErr[HostResponse]("code-mode host has too many in-flight requests")))
		return
	}
	if _, exists := h.requests[id]; exists {
		h.mu.Unlock()
		cancel()
		_ = h.write(HostOperationResponse(id, ResultErr[HostResponse](fmt.Sprintf("duplicate code-mode request ID %d", id))))
		return
	}
	h.requests[id] = entry
	h.mu.Unlock()
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		defer func() {
			h.mu.Lock()
			delete(h.requests, id)
			h.mu.Unlock()
			cancel()
		}()
		h.handleRequest(requestCtx, id, request, entry.yield)
	}()
}

func (h *stdioHostServer) handleRequest(ctx context.Context, id RequestID, request *HostRequest, yield *tool.YieldSignal) {
	if request == nil {
		_ = h.write(HostOperationResponse(id, ResultErr[HostResponse]("host request is nil")))
		return
	}
	switch request.Method {
	case "session/open":
		h.mu.Lock()
		_, active := h.sessions[request.SessionID]
		_, reused := h.seen[request.SessionID]
		if !active && !reused {
			session := newStdioHostSession(h, request.SessionID, request.MCPResultDedup != nil && *request.MCPResultDedup)
			if request.OutputTruncation != nil {
				session.outputTruncation = *request.OutputTruncation
			}
			h.sessions[request.SessionID] = session
			h.seen[request.SessionID] = struct{}{}
			if h.sessionHeartbeat != nil {
				h.sessionHeartbeat(request.SessionID, request.HeartbeatIntervalSeconds)
			}
		}
		h.mu.Unlock()
		if active || reused {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse](fmt.Sprintf("code-mode session ID `%s` was reused", request.SessionID))))
			return
		}
		_ = h.write(HostOperationResponse(id, ResultOK(SessionReady(request.SessionID))))
	case "session/execute":
		session := h.session(request.SessionID)
		if session == nil {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse](fmt.Sprintf("unknown code-mode session %s", request.SessionID))))
			return
		}
		if request.Request == nil {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse]("session/execute request is required")))
			return
		}
		if err := request.Request.Validate(); err != nil {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse]("invalid code-mode execute request: "+err.Error())))
			return
		}
		definitions, err := session.resolveHostCatalog(request.Request)
		if err != nil {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse](err.Error())))
			return
		}
		cellID := session.nextCellID()
		if !h.reserveActiveCell(request.SessionID, cellID) {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse]("code-mode host has too many active cells")))
			return
		}
		if err := h.write(HostOperationResponse(id, ResultOK(ExecutionStarted(cellID)))); err != nil {
			h.releaseActiveCell(request.SessionID, cellID)
			return
		}
		response := session.execute(ctx, cellID, request.Request, definitions, yield)
		_ = h.write(InitialResponse(id, ResultOK(response)))
		if response.Variant != "Yielded" {
			h.releaseActiveCell(request.SessionID, cellID)
			_ = h.write(CellClosed(request.SessionID, cellID))
		}
	case "session/wait":
		session := h.session(request.SessionID)
		if session == nil {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse](fmt.Sprintf("unknown code-mode session %s", request.SessionID))))
			return
		}
		outcome := session.wait(ctx, request.Wait, false, yield)
		_ = h.write(HostOperationResponse(id, ResultOK(WaitCompleted(outcome))))
		if outcome.Response.Variant != "Yielded" {
			h.releaseActiveCell(request.SessionID, outcome.Response.CellID)
			_ = h.write(CellClosed(request.SessionID, outcome.Response.CellID))
		}
	case "session/terminate":
		session := h.session(request.SessionID)
		if session == nil {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse](fmt.Sprintf("unknown code-mode session %s", request.SessionID))))
			return
		}
		// The terminating observation's maxOutputTokens budget is accepted for
		// server-truncated sessions; client-mode sessions ignore it (Rust #57272).
		outcome := session.wait(ctx, &WaitRequest{CellID: request.CellID, MaxOutputTokens: request.MaxOutputTokens}, true, yield)
		_ = h.write(HostOperationResponse(id, ResultOK(WaitCompleted(outcome))))
		h.releaseActiveCell(request.SessionID, request.CellID)
		_ = h.write(CellClosed(request.SessionID, request.CellID))
	case "session/shutdown":
		h.mu.Lock()
		session := h.sessions[request.SessionID]
		delete(h.sessions, request.SessionID)
		if h.sessionHeartbeat != nil {
			h.sessionHeartbeat(request.SessionID, 0)
		}
		h.releaseSessionActiveCellsLocked(request.SessionID)
		h.mu.Unlock()
		if session == nil {
			_ = h.write(HostOperationResponse(id, ResultErr[HostResponse](fmt.Sprintf("unknown code-mode session %s", request.SessionID))))
			return
		}
		session.shutdown(ctx)
		_ = h.write(HostOperationResponse(id, ResultOK(SessionClosed(request.SessionID))))
	default:
		_ = h.write(HostOperationResponse(id, ResultErr[HostResponse](fmt.Sprintf("unknown code mode host method %s", request.Method))))
	}
}

func (h *stdioHostServer) session(id SessionID) *stdioHostSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id]
}

func (h *stdioHostServer) cancelRequest(id RequestID) {
	h.mu.Lock()
	entry := h.requests[id]
	h.mu.Unlock()
	if entry != nil {
		entry.cancel()
	}
}

// yieldRequest mirrors Rust HostState::yield_request / RequestRegistry
// ::yield_observation: only an execute or wait observation can be yielded, and
// an unknown or already finished request id is ignored.
func (h *stdioHostServer) yieldRequest(id RequestID) {
	h.mu.Lock()
	entry := h.requests[id]
	h.mu.Unlock()
	if entry == nil {
		return
	}
	switch entry.kind {
	case "session/execute", "session/wait":
		entry.yield.Cancel()
	}
}

func (h *stdioHostServer) requestDelegate(ctx context.Context, sessionID SessionID, request DelegateRequest) (DelegateResponse, error) {
	id := DelegateRequestID(h.nextDelegate.Add(1))
	response := make(chan delegateHostResult, 1)
	h.mu.Lock()
	if err := h.reserveDelegateBudgetLocked(sessionID); err != nil {
		h.mu.Unlock()
		return DelegateResponse{}, err
	}
	h.pending[id] = response
	h.mu.Unlock()
	defer h.releaseDelegateBudget(sessionID)
	if err := h.write(DelegateRequestMessage(id, sessionID, request)); err != nil {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		return DelegateResponse{}, err
	}
	select {
	case result := <-response:
		return result.response, result.err
	case <-ctx.Done():
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
		_ = h.write(CancelDelegateRequest(id))
		return DelegateResponse{}, ctx.Err()
	}
}

// reserveDelegateBudgetLocked enforces the negotiated shared-host budget and,
// for the structured gRPC transport, the owning session's independent budget.
func (h *stdioHostServer) reserveDelegateBudgetLocked(sessionID SessionID) error {
	limit := h.delegateLimit
	if limit <= 0 {
		limit = LegacyMaxPendingDelegateCalls
	}
	if h.enforceSessions && h.pendingSession[sessionID] >= limit {
		return errors.New("code-mode session has too many pending delegate calls")
	}
	if h.pendingCount >= limit {
		return errors.New("code-mode host has too many pending delegate calls")
	}
	h.pendingCount++
	h.pendingSession[sessionID]++
	return nil
}

func (h *stdioHostServer) reserveDelegateBudget(sessionID SessionID) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reserveDelegateBudgetLocked(sessionID)
}

func (h *stdioHostServer) releaseDelegateBudget(sessionID SessionID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pendingCount > 0 {
		h.pendingCount--
	}
	if h.pendingSession[sessionID] <= 1 {
		delete(h.pendingSession, sessionID)
	} else {
		h.pendingSession[sessionID]--
	}
}

func (h *stdioHostServer) reserveActiveCell(sessionID SessionID, cellID CellID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	limit := h.activeCellLimit
	if limit <= 0 {
		limit = MaxActiveCells
	}
	if len(h.activeCells) >= limit {
		return false
	}
	h.activeCells[activeCellKey{sessionID: sessionID, cellID: cellID}] = struct{}{}
	return true
}

func (h *stdioHostServer) releaseActiveCell(sessionID SessionID, cellID CellID) {
	h.mu.Lock()
	delete(h.activeCells, activeCellKey{sessionID: sessionID, cellID: cellID})
	h.mu.Unlock()
}

func (h *stdioHostServer) releaseSessionActiveCellsLocked(sessionID SessionID) {
	for key := range h.activeCells {
		if key.sessionID == sessionID {
			delete(h.activeCells, key)
		}
	}
}

func (h *stdioHostServer) completeDelegate(id DelegateRequestID, result *WireResult[DelegateResponse]) {
	h.mu.Lock()
	pending := h.pending[id]
	delete(h.pending, id)
	h.mu.Unlock()
	if pending == nil {
		return
	}
	response, err := result.IntoResult()
	pending <- delegateHostResult{response: response, err: err}
}

func (h *stdioHostServer) write(message any) error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	return h.writeFn(message)
}

func (h *stdioHostServer) shutdown() {
	h.mu.Lock()
	requests := make([]*stdioHostRequest, 0, len(h.requests))
	for _, entry := range h.requests {
		requests = append(requests, entry)
	}
	sessions := make([]*stdioHostSession, 0, len(h.sessions))
	for _, session := range h.sessions {
		sessions = append(sessions, session)
	}
	h.sessions = map[SessionID]*stdioHostSession{}
	h.activeCells = map[activeCellKey]struct{}{}
	h.mu.Unlock()
	for _, entry := range requests {
		entry.cancel()
	}
	for _, session := range sessions {
		session.shutdown(context.Background())
	}
	h.wg.Wait()
}

type stdioHostSession struct {
	host         *stdioHostServer
	id           SessionID
	registry     *tool.Registry
	exec         tool.Executor
	waitExecutor tool.Executor
	definitions  map[string]struct{}
	nextCell     atomic.Uint64
	// outputTruncation records the session-level setting requested at
	// session/open. Server mode bounds every observation with its own budget;
	// client mode returns raw output for the caller to truncate (Rust #57272).
	outputTruncation OutputTruncation
	// mcpResultDedup records whether text() omits a duplicate MCP text fallback
	// (Rust #63540); it is captured when the session opens.
	mcpResultDedup bool
	// catalogMu guards the session-local tool-catalog revision (Rust #61846).
	catalogMu       sync.Mutex
	catalogRevision uint64
	catalogTools    []ProtocolToolDefinition
}

func newStdioHostSession(host *stdioHostServer, id SessionID, mcpResultDedup bool) *stdioHostSession {
	registry := tool.NewRegistry()
	// Rust #63540: the session opens its code-mode runtime with the requested
	// text() deduplication so every cell of the session prints the same way.
	runtime := tool.NewCodeModeRuntimeWithOptions(nil, false, tool.CodeModeSessionOptions{MCPResultDedup: mcpResultDedup})
	execExecutor, waitExecutor := runtime.Executors(registry)
	return &stdioHostSession{host: host, id: id, registry: registry, exec: execExecutor, waitExecutor: waitExecutor, definitions: map[string]struct{}{}, outputTruncation: OutputTruncationClient, mcpResultDedup: mcpResultDedup}
}

func (s *stdioHostSession) nextCellID() CellID {
	return NewCellID(fmt.Sprintf("cell-%d", s.nextCell.Add(1)))
}

func (s *stdioHostSession) execute(ctx context.Context, cellID CellID, request *ExecuteRequest, definitions []ProtocolToolDefinition, yield *tool.YieldSignal) RuntimeResponse {
	allowed, err := s.registerDefinitions(definitions)
	if err != nil {
		message := err.Error()
		return Result(cellID, nil, &message)
	}
	source := hostSourceWithOptions(request.Source, request.YieldTimeMS, request.MaxOutputTokens)
	invocation := &tool.Invocation{
		CallID:  request.ToolCallID,
		Payload: tool.Payload{Kind: tool.PayloadCustom, Input: source},
		Context: map[string]any{
			tool.CodeModeCellIDContextKey:       cellID.String(),
			tool.CodeModeEnabledToolsContextKey: allowed,
			// #48123: the request's preempt signal lets an `operation/yield`
			// frame end this observation while the cell keeps running.
			tool.CodeModePreemptContextKey:         yield,
			tool.CodeModeHostObservationContextKey: true,
		},
	}
	invocation.Context[tool.CodeModeCellClosedContextKey] = tool.CodeModeCellClosedFunc(func() {
		s.host.releaseActiveCell(s.id, cellID)
	})
	if len(s.host.toolPreloads) > 0 {
		invocation.Context[tool.CodeModeToolPreloadsContextKey] = s.host.toolPreloads
	}
	invocation.Context["code_mode_notify"] = tool.CodeModeNotifyFunc(func(callID, text string) {
		_, _ = s.host.requestDelegate(ctx, s.id, NotifyRequest(callID, cellID, text))
	})
	output, execErr := s.exec.Execute(ctx, invocation)
	return s.observeResponse(cellID, output, execErr, request.MaxOutputTokens)
}

func (s *stdioHostSession) wait(ctx context.Context, request *WaitRequest, terminate bool, yield *tool.YieldSignal) WaitOutcome {
	if request == nil || strings.TrimSpace(request.CellID.String()) == "" {
		cellID := CellID("")
		if request != nil {
			cellID = request.CellID
		}
		message := "cell_id is required"
		return MissingCell(Result(cellID, nil, &message))
	}
	arguments, _ := json.Marshal(map[string]any{
		"cell_id": request.CellID.String(), "yield_time_ms": request.YieldTimeMS, "terminate": terminate,
	})
	output, err := s.waitExecutor.Execute(ctx, &tool.Invocation{
		CallID:  "wait-" + request.CellID.String(),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: string(arguments)},
		Context: map[string]any{tool.CodeModePreemptContextKey: yield, tool.CodeModeHostObservationContextKey: true},
	})
	if err != nil && strings.Contains(err.Error(), "not found") {
		message := err.Error()
		return MissingCell(Result(request.CellID, nil, &message))
	}
	response := s.observeResponse(request.CellID, output, err, request.MaxOutputTokens)
	return LiveCell(response)
}

func (s *stdioHostSession) shutdown(ctx context.Context) {
	for value := uint64(1); value <= s.nextCell.Load(); value++ {
		cellID := NewCellID(fmt.Sprintf("cell-%d", value))
		_ = s.wait(ctx, &WaitRequest{CellID: cellID}, true, nil)
	}
}

func (s *stdioHostSession) registerDefinitions(definitions []ProtocolToolDefinition) (map[string]struct{}, error) {
	allowed := make(map[string]struct{}, len(definitions))
	for _, definition := range definitions {
		name := tool.ToolName{Name: definition.ToolName.Name}
		if definition.ToolName.Namespace != nil {
			name.Namespace = *definition.ToolName.Namespace
		}
		allowed[name.Key()] = struct{}{}
		if _, exists := s.definitions[name.Key()]; exists {
			continue
		}
		spec, err := hostToolSpec(name, definition)
		if err != nil {
			return nil, err
		}
		executor := &stdioHostNestedExecutor{host: s.host, sessionID: s.id, spec: spec, kind: definition.Kind}
		if err := s.registry.Register(executor); err != nil {
			return nil, err
		}
		s.definitions[name.Key()] = struct{}{}
	}
	return allowed, nil
}

type stdioHostNestedExecutor struct {
	host      *stdioHostServer
	sessionID SessionID
	spec      tool.Spec
	kind      ProtocolToolKind
}

func (e *stdioHostNestedExecutor) Spec() tool.Spec { return e.spec }

func (e *stdioHostNestedExecutor) Execute(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	cellID := ""
	if invocation != nil && invocation.Context != nil {
		cellID, _ = invocation.Context[tool.CodeModeCellIDContextKey].(string)
	}
	input := json.RawMessage(invocation.Payload.Arguments)
	if e.kind == ProtocolToolKindFreeform {
		input, _ = json.Marshal(invocation.Payload.Input)
	}
	response, err := e.host.requestDelegate(ctx, e.sessionID, InvokeToolRequest(NestedToolCall{
		CellID: NewCellID(cellID), RuntimeToolCallID: invocation.CallID,
		ToolName:         ToolName{Name: invocation.ToolName.Name, Namespace: stringPointer(invocation.ToolName.Namespace)},
		ProtocolToolKind: e.kind, Input: input,
	}))
	if err != nil {
		return nil, err
	}
	if response.Type != "tool/result" {
		return nil, errors.New("code-mode client returned an invalid tool result")
	}
	var result map[string]any
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return nil, err
	}
	success, _ := result["success"].(bool)
	body := fmt.Sprint(result["output"])
	if rawBody, ok := result["body"].(string); ok && strings.TrimSpace(rawBody) != "" {
		body = rawBody
	}
	errorText, _ := result["error"].(string)
	// Rust #63540: the client's per-call format decides whether this cell may
	// print the result without a duplicated MCP text fallback.
	return &tool.Output{CallID: invocation.CallID, ToolName: invocation.ToolName, Success: success, Body: body, Error: errorText, Data: result, CodeModeResultFormat: response.ResultFormat}, nil
}

func hostToolSpec(name tool.ToolName, definition ProtocolToolDefinition) (tool.Spec, error) {
	spec := tool.Spec{Name: name, Description: definition.Description, InputSchemaMaxBytes: definition.InputSchemaMaxBytes}
	if definition.Kind == ProtocolToolKindFreeform {
		var grammar struct {
			Syntax     string `json:"syntax"`
			Definition string `json:"definition"`
		}
		if err := json.Unmarshal(definition.InputSchema, &grammar); err != nil {
			return tool.Spec{}, err
		}
		spec.Freeform = &tool.FreeformSpec{Syntax: grammar.Syntax, Definition: grammar.Definition}
	} else if len(definition.InputSchema) > 0 {
		if err := json.Unmarshal(definition.InputSchema, &spec.InputSchema); err != nil {
			return tool.Spec{}, err
		}
	}
	if len(definition.OutputSchema) > 0 && string(definition.OutputSchema) != "null" {
		if err := json.Unmarshal(definition.OutputSchema, &spec.OutputSchema); err != nil {
			return tool.Spec{}, err
		}
	}
	return spec, nil
}

func hostSourceWithOptions(source string, yieldTimeMS *uint64, maxOutputTokens *int) string {
	if yieldTimeMS == nil && maxOutputTokens == nil {
		return source
	}
	options := map[string]any{}
	if yieldTimeMS != nil {
		options["yield_time_ms"] = *yieldTimeMS
	}
	if maxOutputTokens != nil {
		options["max_output_tokens"] = *maxOutputTokens
	}
	encoded, _ := json.Marshal(options)
	return "// @exec: " + string(encoded) + "\n" + source
}

// observeResponse renders a host observation under the session's output policy.
// Server truncation bounds the typed items with the observation's own budget and
// sends an independently bounded diagnostic (Rust #57870).
func (s *stdioHostSession) observeResponse(cellID CellID, output *tool.Output, err error, maxOutputTokens *int) RuntimeResponse {
	response := hostRuntimeResponse(cellID, output, err)
	if s == nil {
		return response
	}
	// Server truncation bounds the typed items with the observation's own
	// budget, labels a completed error inside those items, and sends an
	// independently bounded diagnostic (Rust #57272/#57870).
	response.ContentItems, response.ErrorText = renderSessionObservation(s.outputTruncation, response.ContentItems, maxOutputTokens, response.ErrorText)
	return response
}

// withoutTrailingFailureItem removes the executor's own `Script error:` block so
// the observation carries the diagnostic exactly once.
func withoutTrailingFailureItem(items []ContentItem, diagnostic string) []ContentItem {
	if n := len(items); n > 0 && items[n-1].Type == "input_text" && items[n-1].Text == scriptErrorLabel+diagnostic {
		return items[:n-1]
	}
	return items
}

func hostRuntimeResponse(cellID CellID, output *tool.Output, err error) RuntimeResponse {
	items := hostContentItems(output)
	if err != nil {
		message := err.Error()
		return Result(cellID, items, &message)
	}
	if output != nil && output.Data != nil {
		if running, _ := output.Data["running"].(bool); running {
			return Yielded(cellID, items)
		}
		if terminated, _ := output.Data["terminated"].(bool); terminated {
			return Terminated(cellID, items)
		}
		// A failed script is a completed Result that carries its diagnostic, not
		// a successful observation with an unlabeled error block (Rust's
		// RuntimeResponse::Result { error_text }). The in-process executor already
		// appended the labeled block, so drop that copy and let the observation
		// policy re-add it: client mode hands the error to the caller, server mode
		// charges the labeled item against the observation budget.
		if !output.Success {
			if diagnostic, ok := output.Data["error_text"].(string); ok && diagnostic != "" {
				return Result(cellID, withoutTrailingFailureItem(items, diagnostic), &diagnostic)
			}
		}
	}
	response := Result(cellID, items, nil)
	// The in-process host measures buffering with the same cells its exec/wait
	// handlers own (Rust #55653).
	response.ResultBufferedForNS = uint64DataValue(output, "result_buffered_for_ns")
	return response
}

// uint64DataValue reads a uint64-style tool output data field.
func uint64DataValue(output *tool.Output, key string) uint64 {
	if output == nil || output.Data == nil {
		return 0
	}
	switch value := output.Data[key].(type) {
	case uint64:
		return value
	case int:
		if value > 0 {
			return uint64(value)
		}
	case int64:
		if value > 0 {
			return uint64(value)
		}
	case float64:
		if value > 0 {
			return uint64(value)
		}
	}
	return 0
}

func hostContentItems(output *tool.Output) []ContentItem {
	if output == nil {
		return nil
	}
	if output.Data != nil {
		if raw, ok := output.Data["content_items"]; ok {
			encoded, _ := json.Marshal(raw)
			var items []ContentItem
			if json.Unmarshal(encoded, &items) == nil {
				return items
			}
		}
	}
	if output.Body == "" {
		return nil
	}
	return []ContentItem{InputText(output.Body)}
}

func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
