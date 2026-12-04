package appserver

type connectionNotificationSink struct {
	connectionID string
	send         func(*Notification)
}

// broadcastConnectionID exposes the wrapped connection so the router can apply
// that connection's broadcast eligibility (Rust #65738).
func (s connectionNotificationSink) broadcastConnectionID() string {
	return s.connectionID
}

func (s connectionNotificationSink) Notify(notification *Notification) {
	if s.send != nil {
		s.send(notification)
	}
}

func (s connectionNotificationSink) NotifyToConnection(connectionID string, notification *Notification) {
	if normalizeConnectionID(connectionID) != normalizeConnectionID(s.connectionID) {
		return
	}
	s.Notify(notification)
}
