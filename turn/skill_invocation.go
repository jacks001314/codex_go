package turn

import "context"

// SkillInvocation describes one skill use reported by a step's skill tools,
// mirroring Rust's codex_skills::SkillInvocation. The step's skill tools hand
// it to the turn-bound sink so usage stays attributed to the originating turn
// even after Code Mode retains a step's tools past a later turn start (#70558).
type SkillInvocation struct {
	ThreadID       string
	TurnID         string
	ModelID        string
	AuthorityKind  string
	AuthorityID    string
	PackageID      string
	MainResource   string
	Name           string
	PluginID       string
	RemotePluginID string
	HostNativePath string
	HostScope      string
	InvokeType     string
}

// LocatorKind maps the invocation's authority to the prompt metadata locator
// kind the app-server's analytics path expects.
func (i SkillInvocation) LocatorKind() string {
	switch i.AuthorityKind {
	case "orchestrator", "cloud":
		return "orchestrator package"
	case "executor":
		return "executor package"
	case "host":
		return "file"
	default:
		return ""
	}
}

// Scope returns the analytics scope for the invocation: host invocations carry
// their discovered scope, resource-backed ones are reported as the user scope
// Rust assigns executor and cloud skills.
func (i SkillInvocation) Scope() string {
	if i.AuthorityKind == "host" {
		return i.HostScope
	}
	if i.AuthorityKind == "orchestrator" || i.AuthorityKind == "cloud" {
		return ""
	}
	return "user"
}

// SkillInvocationSink receives the skill invocations detected by the step's
// skill tools. The app-server binds the sink to the originating turn's
// SkillTurnMetrics so a retained step keeps reporting to that turn.
type SkillInvocationSink interface {
	RecordSkillInvocation(ctx context.Context, invocation SkillInvocation)
}
