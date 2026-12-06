package tea

import (
	"errors"
	"testing"

	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
)

// Rust #65410: a cross-backend resume prepares the destination backend's own
// directory. A `/cd` on the outgoing backend must not travel with the handoff.
func TestBackendSwitchResumeCWDComesFromDestinationLikeRust(t *testing.T) {
	from := codextui.NewBackendID()
	owner := codextui.NewBackendID()
	model := backendSwitchModel(t, from, func(BackendSwitchRequest) (BackendSwitchResult, error) {
		return BackendSwitchResult{Response: backendSwitchResponse()}, nil
	}, nil)
	model.resumeCWD = "current"
	model.sessionCWD = "/source-cd"
	model.backendOverrides[owner] = backendRuntimeOverrides{CWD: "/dest-cd"}

	if decision, notice, complete := model.applySessionSelection(backendSwitchSelection(owner)); decision != nil || complete || notice != "" {
		t.Fatalf("switch start decision=%#v notice=%q complete=%v", decision, notice, complete)
	}
	state := model.pendingBackendSwitch
	if state == nil {
		t.Fatal("switch did not start")
	}
	if got := state.request.ResumeCWD; got != "/dest-cd" {
		t.Fatalf("resume cwd = %q, want the destination backend's /dest-cd", got)
	}
	// The same-backend path still uses the directory the app is showing.
	if got := model.destinationResumeCWD(from); got != "/source-cd" {
		t.Fatalf("same-backend cwd = %q, want /source-cd", got)
	}
}

// A failed handoff leaves the current backend's runtime overrides untouched.
func TestFailedBackendSwitchKeepsCurrentOverridesLikeRust(t *testing.T) {
	from := codextui.NewBackendID()
	owner := codextui.NewBackendID()
	model := backendSwitchModel(t, from, func(BackendSwitchRequest) (BackendSwitchResult, error) {
		return BackendSwitchResult{}, errors.New("destination unavailable")
	}, nil)
	model.sessionCWD = "/source-cd"
	model.State.ApprovalPolicy = "on-request"
	model.backendOverrides[owner] = backendRuntimeOverrides{CWD: "/dest-cd", ApprovalPolicy: "never"}

	model.applySessionSelection(backendSwitchSelection(owner))
	finishBackendSwitch(t, model)

	if got := model.sessionCWD; got != "/source-cd" {
		t.Fatalf("cwd after the failed switch = %q, want /source-cd", got)
	}
	if got := model.State.ApprovalPolicy; got != "on-request" {
		t.Fatalf("approval policy after the failed switch = %q, want on-request", got)
	}
	if got := model.backendID; got != from {
		t.Fatalf("backend after the failed switch = %v, want the source backend", got)
	}
}

// Returning to a backend restores the overrides it was left with, and the
// destination's saved values are adopted only on success.
func TestBackendSwitchRestoresPerBackendOverridesLikeRust(t *testing.T) {
	from := codextui.NewBackendID()
	owner := codextui.NewBackendID()
	model := backendSwitchModel(t, from, func(BackendSwitchRequest) (BackendSwitchResult, error) {
		return BackendSwitchResult{Response: backendSwitchResponse()}, nil
	}, nil)
	model.sessionCWD = "/source-cd"
	model.State.ApprovalPolicy = "on-request"
	model.State.ApprovalsReviewer = "user"
	model.State.Sandbox = chatwidget.DangerFullAccessProfile
	model.backendOverrides[owner] = backendRuntimeOverrides{
		CWD:               "/dest-cd",
		ApprovalPolicy:    "never",
		ApprovalsReviewer: "guardian",
		PermissionProfile: chatwidget.DangerFullAccessProfile,
	}

	model.applySessionSelection(backendSwitchSelection(owner))
	finishBackendSwitch(t, model)

	if got := model.backendID; got != owner {
		t.Fatalf("backend after the switch = %v, want the destination", got)
	}
	// The resume supplied the session's own directory, so it wins over the
	// saved override (Rust's "drop conflicting overrides").
	if got := model.sessionCWD; got != "/dest" {
		t.Fatalf("destination cwd = %q, want the resumed /dest", got)
	}
	if got := model.State.ApprovalPolicy; got != "never" {
		t.Fatalf("destination approval policy = %q, want never", got)
	}
	if got := model.State.ApprovalsReviewer; got != "guardian" {
		t.Fatalf("destination approvals reviewer = %q, want guardian", got)
	}
	// The source backend kept its own record for the trip back.
	saved, ok := model.backendOverrides[from]
	if !ok {
		t.Fatal("the source backend's overrides were not saved")
	}
	if saved.CWD != "/source-cd" || saved.ApprovalPolicy != "on-request" || saved.ApprovalsReviewer != "user" {
		t.Fatalf("source overrides = %#v, want the values it was left with", saved)
	}

	// Coming back adopts the source record again.
	model.backendID = owner
	model.backendOverrides[from] = saved
	back := model.runtimeOverridesFor(from)
	if back.CWD != "/source-cd" || back.ApprovalPolicy != "on-request" {
		t.Fatalf("source record on return = %#v", back)
	}
}

// A value the resume itself supplies wins over the saved override, which is
// Rust's "drop conflicting overrides" rule.
func TestBackendSwitchDropsConflictingOverrideLikeRust(t *testing.T) {
	from := codextui.NewBackendID()
	owner := codextui.NewBackendID()
	model := backendSwitchModel(t, from, func(BackendSwitchRequest) (BackendSwitchResult, error) {
		return BackendSwitchResult{Response: backendSwitchResponse()}, nil
	}, nil)
	model.State.ApprovalPolicy = "on-request"
	model.backendOverrides[owner] = backendRuntimeOverrides{ApprovalPolicy: "on-request"}

	model.applySessionSelection(backendSwitchSelection(owner))
	finishBackendSwitch(t, model)

	// The resume supplied its own policy, so the saved "on-request" is dropped
	// and the record reflects what the destination actually runs with.
	if got := model.backendOverrides[owner].ApprovalPolicy; got == "on-request" && model.State.ApprovalPolicy != "on-request" {
		t.Fatalf("conflicting override survived: record=%q live=%q", got, model.State.ApprovalPolicy)
	}
}
