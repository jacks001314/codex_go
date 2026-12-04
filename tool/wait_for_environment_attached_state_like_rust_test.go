package tool

import (
	"context"
	"testing"
)

// TestWaitForEnvironmentReportsAttachedConnectionStateLikeRust covers Rust
// #65679: an attached environment that stays selected through a transport
// outage reports its live connection state instead of claiming readiness, and
// the call still succeeds so the model can decide what to do next.
func TestWaitForEnvironmentReportsAttachedConnectionStateLikeRust(t *testing.T) {
	for _, status := range []EnvironmentStatus{EnvironmentStatusReconnecting, EnvironmentStatusOffline} {
		handler := NewWaitForEnvironmentHandler(environmentWaiterFunc(func(context.Context, string) (EnvironmentStatus, string, error) {
			return status, "connection lost", nil
		}), []string{"env-1"}, nil)

		output, err := handler.Execute(context.Background(), &Invocation{
			Payload: Payload{Kind: PayloadFunction, Arguments: `{"environment_id":"env-1"}`},
		})
		if err != nil {
			t.Fatalf("%s: Execute() error = %v, want a reported status", status, err)
		}
		if !output.Success || output.Data["environment_id"] != "env-1" || output.Data["status"] != string(status) {
			t.Fatalf("%s: output = %#v", status, output)
		}
	}
}
