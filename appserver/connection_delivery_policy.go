package appserver

import (
	"strings"
	"sync/atomic"
)

// connectionDeliveryPolicy is the single per-connection delivery policy shared
// by the request path and the outbound router (Rust #65738 DeliveryPolicy). The
// experimental API setting and notification opt-outs are published once at
// initialize; broadcast eligibility is a separate latch so targeted startup
// messages can reach a connection that must not yet receive broadcasts.
type connectionDeliveryPolicy struct {
	experimentalAPI bool
	optedOut        map[NotificationMethod]struct{}
	broadcastsOpen  atomic.Bool
}

// newConnectionDeliveryPolicy derives the policy from the initialize
// capabilities exactly like Rust's DeliveryPolicy::new.
func newConnectionDeliveryPolicy(capabilities *InitializeCapabilities) *connectionDeliveryPolicy {
	policy := &connectionDeliveryPolicy{optedOut: map[NotificationMethod]struct{}{}}
	if capabilities == nil {
		return policy
	}
	policy.experimentalAPI = capabilities.ExperimentalAPI
	for _, method := range capabilities.OptOutNotificationMethods {
		method = strings.TrimSpace(method)
		if method == "" {
			continue
		}
		policy.optedOut[NotificationMethod(method)] = struct{}{}
	}
	return policy
}

// optsOut reports an exact-method opt-out for this connection.
func (p *connectionDeliveryPolicy) optsOut(method NotificationMethod) bool {
	if p == nil || strings.TrimSpace(string(method)) == "" {
		return false
	}
	_, ok := p.optedOut[method]
	return ok
}

// openBroadcasts admits this connection to broadcast delivery. Only the host
// that published the policy opens it, after targeted startup messages and
// registration complete (Rust OpenBroadcasts::open).
func (p *connectionDeliveryPolicy) openBroadcasts() {
	if p == nil {
		return
	}
	p.broadcastsOpen.Store(true)
}

// broadcastsAreOpen reports whether the connection may receive broadcasts.
func (p *connectionDeliveryPolicy) broadcastsAreOpen() bool {
	return p != nil && p.broadcastsOpen.Load()
}
