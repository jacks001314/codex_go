package appserver

// Mirrors Rust #66626 `network_approval.rs`: the live decision and the telemetry
// outcome are resolved together for each network approval.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"codex_go/network"
	"codex_go/telemetry"
	"codex_go/tool"
)

// A host denied while the review was open outranks the approval the user gave:
// the same arm that approves also re-reads the session denials.
func TestNetworkApprovalDeniedDuringReviewOutranksApprovalLikeRust(t *testing.T) {
	router := newNetworkApprovalTestRouter(t, "on-request")
	service := router.networkApproval
	invocation := &tool.Invocation{CallID: "call-denied-during-review", ToolName: tool.PlainName("exec_command")}
	service.registerActiveCall("thread-network", "turn-network", invocation)

	key := networkApprovalKey{threadID: "thread-network", environmentID: "local", protocol: network.ProxyProtocolHTTPSConnect, host: "raced.example", port: 443}
	var prompts atomic.Int32
	router.SetServerRequestSink(ServerRequestSinkFunc(func(request *ServerRequest) {
		prompts.Add(1)
		// A second approval resolves a deny amendment for the same host while
		// this review is open.
		service.publishNetworkDenial(key)
		_, _ = router.requireServerRequests().Resolve(&Response{ID: request.ID, Result: map[string]any{
			"decision": string(CommandExecutionApprovalAccept),
		}})
	}))

	decision := service.Decide(context.Background(), network.ProxyPolicyRequest{
		Protocol:      network.ProxyProtocolHTTPSConnect,
		Host:          "raced.example",
		Port:          443,
		EnvironmentID: "local",
	})
	if prompts.Load() != 1 {
		t.Fatalf("approval requests = %d, want one review", prompts.Load())
	}
	if decision.Allow || decision.Decision != network.ProxyPolicyDecisionDeny {
		t.Fatalf("decision = %#v, want the session denial to outrank the approval", decision)
	}
	if outcome := service.finishActiveCall("thread-network", "turn-network", invocation); !strings.Contains(outcome, `Network access to "https://raced.example:443" was blocked by policy.`) {
		t.Fatalf("active call outcome = %q, want the policy denial", outcome)
	}
}

// The reported outcome follows the policy amendment only when its write landed;
// an applied rule whose write failed reports the session approval it provides.
func TestNetworkApprovalAmendmentResolutionLikeRust(t *testing.T) {
	failed := errors.New("policy write failed")
	for _, testCase := range []struct {
		name      string
		action    NetworkPolicyRuleAction
		saved     error
		wantAllow bool
		want      string
	}{
		{"allow saved", NetworkPolicyRuleAllow, nil, true, telemetry.ToolDecisionApprovedWithNetworkPolicyAllow},
		{"allow applied but unsaved", NetworkPolicyRuleAllow, failed, true, telemetry.ToolDecisionApprovedForSession},
		{"deny saved", NetworkPolicyRuleDeny, nil, false, telemetry.ToolDecisionDeniedWithNetworkPolicyDeny},
		{"deny applied but unsaved", NetworkPolicyRuleDeny, failed, false, telemetry.ToolDecisionDenied},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			allow, decision := networkApprovalAmendmentResolution(testCase.action, testCase.saved)
			if allow != testCase.wantAllow || decision != testCase.want {
				t.Fatalf("resolution = (%t, %q), want (%t, %q)", allow, decision, testCase.wantAllow, testCase.want)
			}
		})
	}
}
