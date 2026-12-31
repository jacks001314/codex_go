package appserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"codex_go/remotecontrol"
)

const (
	remoteControlTransportWriteTimeout       = 5 * time.Second
	remoteControlTransportStatusPollInterval = 100 * time.Millisecond
)

type RemoteControlTransportServer struct {
	Router             *RuntimeRouter
	Events             <-chan remotecontrol.RemoteClientTransportEvent
	WriteTimeout       time.Duration
	StatusPollInterval time.Duration

	mu               sync.Mutex
	connections      map[remotecontrol.RemoteClientConnectionID]*remoteControlTransportConnection
	requests         sync.WaitGroup
	requestMu        sync.Mutex
	requestSeq       uint64
	lastRemoteStatus *remotecontrol.StatusChangedNotification
	transportCtx     context.Context
}

type remoteControlTransportConnection struct {
	remoteID     remotecontrol.RemoteClientConnectionID
	connectionID string
	writer       chan remotecontrol.RemoteClientOutgoingMessage
	disconnect   func()
	initialized  bool
	// authOwner is the authentication ownership generation that opened this
	// connection. Remote-control connections are the only ones bound to an auth
	// owner (Rust ConnectionAuth, #44341): once it changes, the connection's
	// incoming messages and queued RPCs are rejected so work cannot carry over to
	// a different signed-in user or account.
	authOwner uint64

	// ctx scopes requests to this peer connection. Closing the peer cancels
	// pending startup persistence acquisitions so they hand off their guards to
	// cleanup instead of blocking for the writer (Rust #70552).
	ctx    context.Context
	cancel context.CancelFunc
}

type remoteControlRecipient struct {
	connection      *remoteControlTransportConnection
	experimentalAPI bool
}

func NewRemoteControlTransportServer(router *RuntimeRouter, events <-chan remotecontrol.RemoteClientTransportEvent) *RemoteControlTransportServer {
	if router != nil {
		// Remote-control peers are a network origin (Rust ConnectionOrigin::
		// RemoteControl), never the in-process default used by embedded clients.
		router.SetRequestTransport("remote_control")
	}
	return &RemoteControlTransportServer{
		Router: router,
		Events: events,
	}
}

func ServeRemoteControlTransport(ctx context.Context, router *RuntimeRouter, events <-chan remotecontrol.RemoteClientTransportEvent) error {
	return NewRemoteControlTransportServer(router, events).Serve(ctx)
}

func (s *RemoteControlTransportServer) Serve(ctx context.Context) error {
	if s == nil || s.Router == nil {
		return fmt.Errorf("%w: remote control transport router is not configured", ErrInvalidRequest)
	}
	if s.Events == nil {
		return fmt.Errorf("%w: remote control transport event channel is nil", ErrInvalidRequest)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	s.transportCtx = ctx
	s.mu.Unlock()
	s.ensure()
	s.setLastRemoteControlStatus(s.Router.requireRemote().StatusChanged())
	s.Router.SetNotificationSink(remoteControlNotificationSink{server: s, ctx: ctx})
	s.Router.SetServerRequestSink(remoteControlServerRequestSink{server: s})
	s.Router.SetDeferredGoalNotifications(true)
	defer s.Router.SetDeferredGoalNotifications(false)
	defer s.Router.SetNotificationSink(nil)
	defer s.Router.SetServerRequestSink(nil)

	statusCtx, cancelStatus := context.WithCancel(ctx)
	defer cancelStatus()
	go s.pollRemoteControlStatus(statusCtx)

	for {
		select {
		case <-ctx.Done():
			s.cancelConnections()
			s.requests.Wait()
			return nil
		case event, ok := <-s.Events:
			if !ok {
				s.cancelConnections()
				s.requests.Wait()
				return nil
			}
			s.handleEvent(ctx, event)
		}
	}
}

func (s *RemoteControlTransportServer) handleEvent(ctx context.Context, event remotecontrol.RemoteClientTransportEvent) {
	switch event.Type {
	case remotecontrol.RemoteClientConnectionOpened:
		s.openConnection(event)
	case remotecontrol.RemoteClientConnectionClosed:
		s.closeConnection(event.ConnectionID)
	case remotecontrol.RemoteClientIncomingMessage:
		s.handleIncomingMessage(ctx, event)
	}
}

func (s *RemoteControlTransportServer) openConnection(event remotecontrol.RemoteClientTransportEvent) {
	if event.ConnectionID == 0 || event.Writer == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	if previous := s.connections[event.ConnectionID]; previous != nil && previous.cancel != nil {
		previous.cancel()
	}
	parentCtx := s.transportCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	connectionCtx, cancelConnection := context.WithCancel(parentCtx)
	s.connections[event.ConnectionID] = &remoteControlTransportConnection{
		remoteID:     event.ConnectionID,
		connectionID: remoteControlConnectionIDString(event.ConnectionID),
		writer:       event.Writer,
		disconnect:   event.Disconnect,
		authOwner:    connectionAuthOwner(s.Router),
		ctx:          connectionCtx,
		cancel:       cancelConnection,
	}
}

func (s *RemoteControlTransportServer) closeConnection(remoteID remotecontrol.RemoteClientConnectionID) {
	conn := s.removeConnection(remoteID)
	if conn == nil {
		return
	}
	if conn.cancel != nil {
		conn.cancel()
	}
	s.Router.ConnectionClosed(conn.connectionID)
}

// cancelConnections cancels every peer's in-flight request scope. Serve uses it
// when its own event loop stops so startup persistence acquisitions are handed
// off before request drain (Rust #70552).
func (s *RemoteControlTransportServer) cancelConnections() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.connections {
		if conn != nil && conn.cancel != nil {
			conn.cancel()
		}
	}
}

func (s *RemoteControlTransportServer) handleIncomingMessage(ctx context.Context, event remotecontrol.RemoteClientTransportEvent) {
	if len(bytes.TrimSpace(event.Message)) == 0 {
		return
	}
	response, request := decodeJSONLine(s.Router, event.Message)
	if request == nil {
		if response != nil {
			s.sendValueToRemoteID(ctx, event.ConnectionID, response)
			if typed, ok := response.(*Response); ok {
				for _, effect := range typed.SideEffects {
					effect()
				}
			}
		}
		return
	}
	conn := s.connection(event.ConnectionID)
	if conn == nil {
		return
	}
	if !s.connectionAuthCurrent(conn) {
		return
	}
	request.ConnectionID = conn.connectionID
	s.requestMu.Lock()
	s.requestSeq++
	scopeSeq := s.requestSeq
	s.requestMu.Unlock()
	request.deferredNotificationScope = fmt.Sprintf("%s#%d", conn.connectionID, scopeSeq)
	if conn.ctx != nil {
		request.hostContext = conn.ctx
	} else {
		request.hostContext = ctx
	}
	if !conn.initialized && request.Method != MethodInitialize {
		s.sendValueToRemoteID(ctx, event.ConnectionID, ErrorResponse(request.ID, -32600, "Not initialized", nil))
		return
	}
	if request.Method == MethodInitialize {
		response := s.Router.Handle(request)
		if response != nil && response.Error == nil {
			s.markInitialized(event.ConnectionID)
		}
		if response != nil {
			s.sendValueToRemoteID(ctx, event.ConnectionID, response)
			for _, effect := range response.SideEffects {
				effect()
			}
			for _, notification := range s.Router.FlushDeferredNotificationsForRequest(request) {
				s.sendValueToRemoteID(ctx, event.ConnectionID, notification)
			}
			if response.Error == nil {
				// Targeted startup delivery precedes broadcast eligibility
				// (Rust finish_json_initialize, #65738).
				if notification := s.Router.initializeRemoteControlStatusNotification(); notification != nil {
					s.sendValueToRemoteID(ctx, event.ConnectionID, notification)
				}
				s.Router.openConnectionBroadcasts(remoteControlConnectionIDString(event.ConnectionID))
			}
		}
		return
	}
	s.requests.Add(1)
	go func() {
		defer s.requests.Done()
		// Re-check before the handler starts: a change detected after admission
		// must not let the queued RPC run under the previous owner (Rust #44341
		// closes the connection's RPC gate so queued handlers never acquire a
		// permit).
		if !s.connectionAuthCurrent(conn) {
			return
		}
		response := s.Router.Handle(request)
		if response != nil {
			s.sendValueToRemoteID(ctx, event.ConnectionID, response)
			for _, effect := range response.SideEffects {
				effect()
			}
			for _, notification := range s.Router.FlushDeferredNotificationsForRequest(request) {
				s.sendValueToRemoteID(ctx, event.ConnectionID, notification)
			}
		}
	}()
}

func (s *RemoteControlTransportServer) broadcastNotification(ctx context.Context, notification *Notification) {
	if notification == nil {
		return
	}
	if notification.Method == NotificationRemoteControlStatusChanged {
		s.setLastRemoteControlStatus(s.Router.requireRemote().StatusChanged())
	}
	for _, recipient := range s.selectRecipients(outboundBroadcast, "", notification.Method) {
		s.sendValueToConnection(ctx, recipient.connection, notification)
	}
}

func (s *RemoteControlTransportServer) sendNotificationToConnection(ctx context.Context, connectionID string, notification *Notification) {
	if notification == nil {
		return
	}
	for _, recipient := range s.selectRecipients(outboundTargeted, connectionID, notification.Method) {
		s.sendValueToConnection(ctx, recipient.connection, notification)
	}
}

func (s *RemoteControlTransportServer) pollRemoteControlStatus(ctx context.Context) {
	ticker := time.NewTicker(s.statusPollInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			status := s.Router.requireRemote().StatusChanged()
			if s.remoteControlStatusUnchanged(status) {
				continue
			}
			s.setLastRemoteControlStatus(status)
			s.broadcastNotification(ctx, NewRemoteControlStatusChangedNotification(status))
		}
	}
}

func (s *RemoteControlTransportServer) sendServerRequestToConnection(ctx context.Context, connectionID string, request *ServerRequest) {
	for _, recipient := range s.selectRecipients(outboundTargeted, connectionID, "") {
		wireRequest := serverRequestForExperimentalAPI(request, recipient.experimentalAPI)
		s.sendValueToConnection(ctx, recipient.connection, wireRequest)
	}
}

func (s *RemoteControlTransportServer) broadcastServerRequest(ctx context.Context, request *ServerRequest) {
	for _, recipient := range s.selectRecipients(outboundBroadcast, "", "") {
		wireRequest := serverRequestForExperimentalAPI(request, recipient.experimentalAPI)
		s.sendValueToConnection(ctx, recipient.connection, wireRequest)
	}
}

// selectRecipients snapshots every eligible writer and its delivery settings
// before any writer can block. A connection that finishes initialization while
// an earlier recipient is blocked starts with the next broadcast (Rust #65745).
func (s *RemoteControlTransportServer) selectRecipients(audience outboundAudience, connectionID string, method NotificationMethod) []remoteControlRecipient {
	if s == nil || s.Router == nil {
		return nil
	}
	target := normalizeConnectionID(connectionID)
	connections := s.connectionSnapshot(audience == outboundBroadcast)
	recipients := make([]remoteControlRecipient, 0, len(connections))
	for _, conn := range connections {
		if conn == nil || (audience == outboundTargeted && conn.connectionID != target) {
			continue
		}
		policy, selected := s.Router.selectOutboundRecipient(conn.connectionID, audience, method)
		if !selected {
			continue
		}
		recipients = append(recipients, remoteControlRecipient{
			connection:      conn,
			experimentalAPI: policy.experimentalAPI,
		})
	}
	return recipients
}

func (s *RemoteControlTransportServer) sendValueToRemoteID(ctx context.Context, remoteID remotecontrol.RemoteClientConnectionID, value any) {
	conn := s.connection(remoteID)
	if conn == nil {
		return
	}
	s.sendValueToConnection(ctx, conn, value)
}

func (s *RemoteControlTransportServer) sendValueToConnection(ctx context.Context, conn *remoteControlTransportConnection, value any) {
	if conn == nil || conn.writer == nil || value == nil {
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		response, ok := value.(*Response)
		if !ok || response == nil {
			return
		}
		data, err = json.Marshal(ErrorResponse(
			response.ID,
			JSONRPCInternalErrorCode,
			"failed to serialize response: "+err.Error(),
			nil,
		))
		if err != nil {
			return
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	writeCtx, cancel := context.WithTimeout(ctx, s.writeTimeout())
	defer cancel()
	select {
	case conn.writer <- remotecontrol.RemoteClientOutgoingMessage{Message: data, ItemPage: remoteControlItemPageResponse(value)}:
	case <-writeCtx.Done():
		if conn.disconnect != nil {
			conn.disconnect()
		}
		s.closeConnection(conn.remoteID)
	}
}

// remoteControlItemPageResponse reports whether value answers thread/items/list,
// which the websocket transport logs with frame and write timing (Rust
// #59497).
func remoteControlItemPageResponse(value any) bool {
	response, ok := value.(*Response)
	if !ok || response == nil {
		return false
	}
	switch result := response.Result.(type) {
	case *ThreadItemsListResponse:
		return result != nil
	case ThreadItemsListResponse:
		return true
	default:
		return false
	}
}

func (s *RemoteControlTransportServer) connection(remoteID remotecontrol.RemoteClientConnectionID) *remoteControlTransportConnection {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	conn := s.connections[remoteID]
	if conn == nil {
		return nil
	}
	copy := *conn
	return &copy
}

func (s *RemoteControlTransportServer) markInitialized(remoteID remotecontrol.RemoteClientConnectionID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	if conn := s.connections[remoteID]; conn != nil {
		conn.initialized = true
	}
}

func (s *RemoteControlTransportServer) removeConnection(remoteID remotecontrol.RemoteClientConnectionID) *remoteControlTransportConnection {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	conn := s.connections[remoteID]
	delete(s.connections, remoteID)
	if conn == nil {
		return nil
	}
	copy := *conn
	return &copy
}

func (s *RemoteControlTransportServer) connectionSnapshot(initializedOnly bool) []*remoteControlTransportConnection {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	connections := make([]*remoteControlTransportConnection, 0, len(s.connections))
	for _, conn := range s.connections {
		if initializedOnly && !conn.initialized {
			continue
		}
		copy := *conn
		connections = append(connections, &copy)
	}
	return connections
}

// connectionAuthOwner captures a connection's authentication ownership
// generation (Rust ConnectionAuth::capture, #44341).
func connectionAuthOwner(router *RuntimeRouter) uint64 {
	if router == nil {
		return 0
	}
	return router.authOwnerRevisionSnapshot()
}

// connectionAuthCurrent reports whether the connection still belongs to the
// router's current authentication owner.
func (s *RemoteControlTransportServer) connectionAuthCurrent(conn *remoteControlTransportConnection) bool {
	if s == nil || conn == nil {
		return false
	}
	return conn.authOwner == connectionAuthOwner(s.Router)
}

func (s *RemoteControlTransportServer) remoteControlStatusUnchanged(status *remotecontrol.StatusChangedNotification) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return remoteControlStatusChangedNotificationEqual(s.lastRemoteStatus, status)
}

func (s *RemoteControlTransportServer) setLastRemoteControlStatus(status *remotecontrol.StatusChangedNotification) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRemoteStatus = cloneRemoteControlStatusChangedNotification(status)
}

func (s *RemoteControlTransportServer) ensure() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
}

func (s *RemoteControlTransportServer) ensureLocked() {
	if s.connections == nil {
		s.connections = map[remotecontrol.RemoteClientConnectionID]*remoteControlTransportConnection{}
	}
}

func (s *RemoteControlTransportServer) writeTimeout() time.Duration {
	if s != nil && s.WriteTimeout > 0 {
		return s.WriteTimeout
	}
	return remoteControlTransportWriteTimeout
}

func (s *RemoteControlTransportServer) statusPollInterval() time.Duration {
	if s != nil && s.StatusPollInterval > 0 {
		return s.StatusPollInterval
	}
	return remoteControlTransportStatusPollInterval
}

type remoteControlServerRequestSink struct {
	server *RemoteControlTransportServer
}

func (s remoteControlServerRequestSink) SendServerRequest(request *ServerRequest) {
	if s.server != nil {
		s.server.broadcastServerRequest(context.Background(), request)
	}
}

func (s remoteControlServerRequestSink) SendServerRequestToConnection(connectionID string, request *ServerRequest) {
	if s.server != nil {
		s.server.sendServerRequestToConnection(context.Background(), connectionID, request)
	}
}

type remoteControlNotificationSink struct {
	server *RemoteControlTransportServer
	ctx    context.Context
}

func (s remoteControlNotificationSink) Notify(notification *Notification) {
	if s.server != nil {
		s.server.broadcastNotification(s.ctx, notification)
	}
}

func (s remoteControlNotificationSink) NotifyToConnection(connectionID string, notification *Notification) {
	if s.server != nil {
		s.server.sendNotificationToConnection(s.ctx, connectionID, notification)
	}
}

func remoteControlConnectionIDString(id remotecontrol.RemoteClientConnectionID) string {
	return fmt.Sprintf("remote-control-%d", id)
}

func cloneRemoteControlStatusChangedNotification(status *remotecontrol.StatusChangedNotification) *remotecontrol.StatusChangedNotification {
	if status == nil {
		return nil
	}
	clone := *status
	if status.EnvironmentID != nil {
		value := *status.EnvironmentID
		clone.EnvironmentID = &value
	}
	return &clone
}

func remoteControlStatusChangedNotificationEqual(left *remotecontrol.StatusChangedNotification, right *remotecontrol.StatusChangedNotification) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Status == right.Status &&
		left.ServerName == right.ServerName &&
		left.InstallationID == right.InstallationID &&
		remoteControlStringPtrEqual(left.EnvironmentID, right.EnvironmentID)
}

func remoteControlStringPtrEqual(left *string, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}
