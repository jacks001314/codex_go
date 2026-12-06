package tea

import (
	"strings"

	codextui "codex_go/tui"
)

// backendRuntimeOverrides mirrors Rust's `RuntimeOverrides` (tui/src/app/
// resume_preparation.rs, #65410): the interactive settings that belong to one
// backend. They travel with the backend slot instead of living on the app, so
// switching backends cannot carry the outgoing backend's `/cd`, approval
// policy, approvals reviewer or permission profile into the destination.
type backendRuntimeOverrides struct {
	CWD               string
	ApprovalPolicy    string
	ApprovalsReviewer string
	PermissionProfile string
}

// empty reports whether every override is unset, mirroring Rust's
// `ResumePermissions::default()` comparison.
func (o backendRuntimeOverrides) empty() bool {
	return o == backendRuntimeOverrides{}
}

// runtimeOverridesSnapshot reads the live overrides off the model, which is
// what the displayed backend is running with right now.
func (m *Model) runtimeOverridesSnapshot() backendRuntimeOverrides {
	if m == nil {
		return backendRuntimeOverrides{}
	}
	overrides := backendRuntimeOverrides{
		CWD: strings.TrimSpace(firstNonEmpty(m.sessionCWD, m.State.CWD)),
	}
	if m.State != nil {
		overrides.ApprovalPolicy = strings.TrimSpace(m.State.ApprovalPolicy)
		overrides.ApprovalsReviewer = strings.TrimSpace(m.State.ApprovalsReviewer)
		overrides.PermissionProfile = strings.TrimSpace(normalizePermissionProfileID(m.State.Sandbox))
	}
	return overrides
}

// runtimeOverridesFor returns the overrides recorded for one backend. A backend
// this runtime has not visited yet starts from the launch baseline, which is
// how Rust seeds `InitialBackendSessions` with `RuntimeOverrides::default()`.
func (m *Model) runtimeOverridesFor(backendID codextui.BackendID) backendRuntimeOverrides {
	if m == nil {
		return backendRuntimeOverrides{}
	}
	if overrides, ok := m.backendOverrides[backendID]; ok {
		return overrides
	}
	return m.baselineOverrides
}

// saveRuntimeOverrides records the live overrides under one backend. Rust saves
// them on the connection when the app leaves that slot.
func (m *Model) saveRuntimeOverrides(backendID codextui.BackendID) {
	if m == nil {
		return
	}
	if m.backendOverrides == nil {
		m.backendOverrides = map[codextui.BackendID]backendRuntimeOverrides{}
	}
	m.backendOverrides[backendID] = m.runtimeOverridesSnapshot()
}

// adoptRuntimeOverrides installs one backend's overrides on the app. Rust calls
// this only after the switch succeeded (`adopt_runtime_overrides`), and drops a
// saved field whose server-reported value already superseded it.
func (m *Model) adoptRuntimeOverrides(overrides backendRuntimeOverrides, before backendRuntimeOverrides) {
	if m == nil || m.State == nil {
		return
	}
	after := m.runtimeOverridesSnapshot()
	if strings.TrimSpace(overrides.CWD) != "" && after.CWD == before.CWD {
		m.State.CWD = strings.TrimSpace(overrides.CWD)
		m.sessionCWD = strings.TrimSpace(overrides.CWD)
	}
	// A field the resume already supplied wins over the saved override: Rust
	// drops the conflicting override instead of reapplying it.
	if strings.TrimSpace(overrides.ApprovalPolicy) != "" && after.ApprovalPolicy == before.ApprovalPolicy {
		m.State.ApprovalPolicy = strings.TrimSpace(overrides.ApprovalPolicy)
	}
	if strings.TrimSpace(overrides.ApprovalsReviewer) != "" && after.ApprovalsReviewer == before.ApprovalsReviewer {
		m.State.ApprovalsReviewer = strings.TrimSpace(overrides.ApprovalsReviewer)
	}
	if profile := strings.TrimSpace(overrides.PermissionProfile); profile != "" && after.PermissionProfile == before.PermissionProfile {
		m.State.Sandbox = profile
	}
}

// destinationResumeCWD is the working directory a cross-backend resume should
// prepare: the destination backend's own `/cd`, never the outgoing backend's
// (Rust #65410 "resuming a session could use a directory selected with `/cd`
// on a different backend").
func (m *Model) destinationResumeCWD(backendID codextui.BackendID) string {
	if m == nil {
		return ""
	}
	if backendID == m.backendID {
		return strings.TrimSpace(firstNonEmpty(m.sessionCWD, m.State.CWD))
	}
	return strings.TrimSpace(m.runtimeOverridesFor(backendID).CWD)
}
