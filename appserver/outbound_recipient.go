package appserver

import "strings"

// outboundAudience distinguishes targeted delivery from broadcasts. Targeted
// stable messages may pass before a policy is published; broadcasts require an
// opened policy once one exists for the connection.
type outboundAudience uint8

const (
	outboundTargeted outboundAudience = iota
	outboundBroadcast
)

type outboundRecipientPolicy struct {
	experimentalAPI bool
}

// selectOutboundRecipient applies all per-connection notification filters in
// one step and captures the delivery settings used later by the writer. This
// mirrors Rust #65745's OutboundConnectionState::select.
func (r *RuntimeRouter) selectOutboundRecipient(connectionID string, audience outboundAudience, method NotificationMethod) (outboundRecipientPolicy, bool) {
	connectionID = normalizeConnectionID(connectionID)
	if r == nil || strings.TrimSpace(connectionID) == "" {
		return outboundRecipientPolicy{}, true
	}
	if audience == outboundBroadcast && r.connectionClosed(connectionID) {
		return outboundRecipientPolicy{}, false
	}
	r.clientInfoMu.RLock()
	policy, published := r.deliveryPolicies[connectionID]
	published = published && policy != nil
	if published && audience == outboundBroadcast && !policy.broadcastsAreOpen() {
		r.clientInfoMu.RUnlock()
		return outboundRecipientPolicy{}, false
	}
	experimentalAPI := published && policy.experimentalAPI
	optedOut := published && policy.optsOut(method)
	r.clientInfoMu.RUnlock()
	if strings.TrimSpace(string(method)) != "" {
		if optedOut || (experimentalNotificationMethod(method) && !experimentalAPI) {
			return outboundRecipientPolicy{}, false
		}
	}
	return outboundRecipientPolicy{experimentalAPI: experimentalAPI}, true
}

// experimentalNotificationMethod mirrors the #[experimental] variants in
// app-server-protocol's ServerNotification enum at the frozen Rust baseline.
func experimentalNotificationMethod(method NotificationMethod) bool {
	switch method {
	case NotificationThreadReadStateChanged,
		NotificationThreadPredictionUpdated,
		NotificationThreadQueueChanged,
		NotificationProjectChanged,
		NotificationThreadProjectUpdated,
		NotificationThreadEnvironmentConnected,
		NotificationThreadEnvironmentDisconnected,
		NotificationThreadSettingsUpdated,
		NotificationThreadSampleTextDelta,
		NotificationStrictReviewRequired,
		NotificationProcessOutputDelta,
		NotificationThreadSearchPartial,
		NotificationProcessExited,
		NotificationMCPServerEventStream,
		NotificationTurnModerationMetadata,
		NotificationThreadRealtimeStarted,
		NotificationThreadRealtimeItemAdded,
		NotificationThreadRealtimeItemStarted,
		NotificationThreadRealtimeItemTranscriptDelta,
		NotificationThreadRealtimeItemCompleted,
		NotificationThreadRealtimeTranscriptDelta,
		NotificationThreadRealtimeTranscriptDone,
		NotificationThreadRealtimeOutputAudioDelta,
		NotificationThreadRealtimeSDP,
		NotificationThreadRealtimeError,
		NotificationThreadRealtimeClosed:
		return true
	default:
		return false
	}
}
