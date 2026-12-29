package appserver

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"codex_go/config"
	"codex_go/features"
	"codex_go/modelfacingid"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

// Environment status values, serialized exactly as Rust's EnvironmentStatus
// (codex-rs/core/src/context/world_state/environment.rs, `snake_case`).
const (
	environmentStatusStarting  = "starting"
	environmentStatusAvailable = "available"
	environmentStatusFailed    = "failed"
	// environmentStatusReconnecting and environmentStatusOffline are the
	// attached states of a selected environment whose exec-server connection is
	// recovering or lost (Rust #65679 EnvironmentConnectionState).
	environmentStatusReconnecting = "reconnecting"
	environmentStatusOffline      = "offline"
)

// localEnvironmentID is Rust's `LOCAL_ENVIRONMENT_ID`, the primary environment
// every turn snapshot contains.
const localEnvironmentID = "local"

// environmentWorldStateEnvironment mirrors Rust's EnvironmentSnapshot. Rust
// serializes the struct and then strips null object fields before persisting,
// so a missing shell or error is simply an absent key here.
type environmentWorldStateEnvironment struct {
	CWD           string `json:"cwd"`
	Status        string `json:"status"`
	Shell         string `json:"shell,omitempty"`
	Error         string `json:"error,omitempty"`
	IsPrimary     bool   `json:"is_primary,omitempty"`
	Filesystem    string `json:"filesystem,omitempty"`
	NetworkAccess string `json:"network_access,omitempty"`
	// ModelID is the session-scoped alias the model saw for this environment
	// (Rust EnvironmentSnapshot.model_id, #65218). The snapshot map keeps the
	// registered ID as its key for compatibility with existing rollouts.
	ModelID *string `json:"model_id,omitempty"`
}

// environmentWorldStateSection mirrors Rust's EnvironmentsSnapshot, the
// persisted value of the `environments` world-state section
// (core/src/context/world_state/environment.rs). Go renders the environment
// context from this same value, so the snapshot and the model input cannot
// disagree about what the model has already seen.
type environmentWorldStateSection struct {
	Environments   map[string]environmentWorldStateEnvironment `json:"environments"`
	PerEnvironment bool                                        `json:"per_environment,omitempty"`
	// Roster holds the model-facing environment IDs when the active model
	// defers environment context (Rust #68048 EnvironmentContextMode::Roster).
	// Non-nil switches the section to the roster snapshot shape; the inline
	// environment fields are then omitted.
	Roster []string `json:"roster,omitempty"`
	// UsesModelIDs records whether this snapshot named environments with
	// model-facing aliases. Removal updates need the recorded names, and the
	// mode survives when the last environment detaches (Rust #65218).
	UsesModelIDs bool   `json:"uses_model_ids,omitempty"`
	ShellVersion string `json:"shell_version,omitempty"`
	CurrentDate  string `json:"current_date,omitempty"`
	// Changing the time basis must emit an update even when the date stays
	// the same, so the snapshot records which clock produced the date
	// (core/src/context/world_state/environment.rs #61897).
	CurrentDateIsUTC bool   `json:"current_date_is_utc,omitempty"`
	Timezone         string `json:"timezone,omitempty"`
	Network          string `json:"network,omitempty"`
	Filesystem       string `json:"filesystem,omitempty"`
	Subagents        string `json:"subagents,omitempty"`
}

// environmentWorldStateRemovals reports section values that were visible
// before and must be cleared with a `status="unavailable"` marker.
type environmentWorldStateRemovals struct {
	CurrentDate  bool
	ShellVersion bool
}

// environmentWorldStateTransition is the outcome of comparing the current
// environment state with the persisted snapshot: the fragment the model sees
// this turn (empty when nothing changed) and the one-time removal markers.
type environmentWorldStateTransition struct {
	Fragment string
	Removals environmentWorldStateRemovals
}

// environmentWorldStateUpdate is one entry of Rust's EnvironmentUpdate.
type environmentWorldStateUpdate struct {
	environment environmentWorldStateEnvironment
	unavailable bool
}

// renderedEnvironmentWorldState mirrors Rust's RenderedEnvironments: the
// already-diffed values that go inside `<environment_context>`.
type renderedEnvironmentWorldState struct {
	updates             map[string]environmentWorldStateUpdate
	roster              []string
	legacySingle        bool
	includePrimary      bool
	shellVersion        string
	shellVersionRemoved bool
	currentDate         string
	currentDateRemoved  bool
	currentDateIsUTC    bool
	timezone            string
	network             string
	filesystem          string
	subagents           string
}

// decodeEnvironmentWorldStateSnapshot restores the stored environment section,
// accepting the legacy Go shape (`currentDate`/`shellVersion`) older stores
// wrote before the section followed Rust's snapshot. An absent or undecodable
// section has no known previous values, which Rust models as
// PreviousSectionState::Absent/Unknown: neither reports a removal.
func decodeEnvironmentWorldStateSnapshot(raw json.RawMessage) (environmentWorldStateSection, bool) {
	if len(raw) == 0 {
		return environmentWorldStateSection{}, false
	}
	var section environmentWorldStateSection
	if err := json.Unmarshal(raw, &section); err != nil {
		return environmentWorldStateSection{}, false
	}
	var legacy struct {
		CurrentDate  string `json:"currentDate"`
		ShellVersion string `json:"shellVersion"`
	}
	_ = json.Unmarshal(raw, &legacy)
	if section.CurrentDate == "" {
		section.CurrentDate = strings.TrimSpace(legacy.CurrentDate)
	}
	if section.ShellVersion == "" {
		section.ShellVersion = strings.TrimSpace(legacy.ShellVersion)
	}
	return section.normalized(), true
}

// normalized trims the recorded strings and guarantees the environments map is
// present, matching the shape Rust serializes after removing null fields.
func (s environmentWorldStateSection) normalized() environmentWorldStateSection {
	s.ShellVersion = strings.TrimSpace(s.ShellVersion)
	s.CurrentDate = strings.TrimSpace(s.CurrentDate)
	s.Timezone = strings.TrimSpace(s.Timezone)
	s.Network = strings.TrimSpace(s.Network)
	s.Filesystem = strings.TrimSpace(s.Filesystem)
	s.Subagents = strings.TrimSpace(s.Subagents)
	environments := make(map[string]environmentWorldStateEnvironment, len(s.Environments))
	for id, environment := range s.Environments {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		environment.CWD = strings.TrimSpace(environment.CWD)
		environment.Status = strings.TrimSpace(environment.Status)
		environment.Shell = strings.TrimSpace(environment.Shell)
		environment.Error = strings.TrimSpace(environment.Error)
		environment.Filesystem = strings.TrimSpace(environment.Filesystem)
		environment.NetworkAccess = strings.TrimSpace(environment.NetworkAccess)
		if environment.ModelID != nil {
			alias := strings.TrimSpace(*environment.ModelID)
			if alias == "" {
				environment.ModelID = nil
			} else {
				environment.ModelID = &alias
			}
		}
		environments[id] = environment
	}
	s.Environments = environments
	return s
}

// environmentStatusMode mirrors Rust EnvironmentStatusMode. Inline preserves
// prompt-visible readiness; OnUse omits it and reports it through tool calls.
type environmentStatusMode int

const (
	environmentStatusModeInline environmentStatusMode = iota
	environmentStatusModeOnUse
)

func environmentStatusModeForConfig(cfg *config.Config) environmentStatusMode {
	if cfg != nil && features.Enabled(cfg.FeatureSettings(), "truthful_environment_status") {
		return environmentStatusModeOnUse
	}
	return environmentStatusModeInline
}

func environmentStatusModeForTurnParams(r *RuntimeRouter, params *turn.TurnStartParams) environmentStatusMode {
	if r == nil {
		return environmentStatusModeInline
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		return environmentStatusModeInline
	}
	return environmentStatusModeForConfig(cfg)
}

// environmentWorldStateSectionForTurn preserves the historical inline signature
// for existing callers and tests. New call sites pass the turn status mode
// explicitly via environmentWorldStateSectionForTurnWithMode.
func (r *RuntimeRouter) environmentWorldStateSectionForTurn(ctx context.Context, params *turn.TurnStartParams, date *time.Time, timezone string, shellVersion string, includeTime bool, utcDate bool, perEnvironment bool, filesystemFormat sandbox.FileSystemContextFormat, networkRequirements *config.NetworkRequirements) environmentWorldStateSection {
	return r.environmentWorldStateSectionForTurnWithMode(ctx, params, date, timezone, shellVersion, includeTime, utcDate, perEnvironment, filesystemFormat, networkRequirements, environmentStatusModeInline)
}

// environmentWorldStateSectionForTurnWithMode builds Rust's EnvironmentsState
// from the turn's selected environments. OnUse keeps captured cwd and metadata
// but omits live readiness/error/shell from the prompt.
func (r *RuntimeRouter) environmentWorldStateSectionForTurnWithMode(ctx context.Context, params *turn.TurnStartParams, date *time.Time, timezone string, shellVersion string, includeTime bool, utcDate bool, perEnvironment bool, filesystemFormat sandbox.FileSystemContextFormat, networkRequirements *config.NetworkRequirements, statusMode environmentStatusMode) environmentWorldStateSection {
	section := environmentWorldStateSection{
		Environments:   map[string]environmentWorldStateEnvironment{},
		PerEnvironment: perEnvironment,
		ShellVersion:   shellVersion,
	}
	if includeTime {
		section.Timezone = timezone
		if date != nil {
			if utcDate {
				section.CurrentDate = date.UTC().Format("2006-01-02")
				section.CurrentDateIsUTC = true
			} else {
				section.CurrentDate = date.In(time.Local).Format("2006-01-02")
			}
		}
	}
	environments := r.unifiedExecEnvironmentsForTurn(params)
	usableByID := make(map[string]*tool.UnifiedExecEnvironment, len(environments))
	for index := range environments {
		if id := strings.TrimSpace(environments[index].ID); id != "" {
			usableByID[id] = &environments[index]
		}
	}
	defaultShellName := r.defaultEnvironmentShellName()
	fallbackShell := ""
	if !perEnvironment && len(environments) <= 1 {
		// The implicit local environment reports the shell exec_command will use.
		fallbackShell = defaultShellName
	}
	// Rust #65434 `legacy_display_environment`: the shared (non
	// per_environment_context) prompt has one policy owner, chosen by ID so the
	// selection order cannot change the display. It never selects an executor.
	legacyEnvironmentID := ""
	var legacyEnvironment *tool.UnifiedExecEnvironment
	if !perEnvironment {
		for index := range environments {
			id := strings.TrimSpace(environments[index].ID)
			if id == "" {
				continue
			}
			if shellName := strings.TrimSpace(unifiedEnvironmentShellName(environments[index], fallbackShell)); shellName == "" {
				continue
			}
			if legacyEnvironmentID == "" || id < legacyEnvironmentID {
				legacyEnvironmentID = id
				legacyEnvironment = &environments[index]
			}
		}
	}
	addUsableEnvironment := func(environment *tool.UnifiedExecEnvironment) {
		if environment == nil {
			return
		}
		id := strings.TrimSpace(environment.ID)
		if id == "" {
			return
		}
		cwd := strings.TrimSpace(firstNonEmpty(environment.CWD, turnCWD(params), r.services.DefaultCWD, "."))
		entry := environmentWorldStateEnvironment{CWD: cwd, Status: environmentStatusStarting}
		if statusMode == environmentStatusModeOnUse {
			// Rust project_environment: captured metadata only. Status/error/shell
			// are live readiness and are reported through tools instead.
			entry.Status = environmentStatusAvailable
		} else {
			if shellName := strings.TrimSpace(unifiedEnvironmentShellName(*environment, fallbackShell)); shellName != "" {
				entry.Status = environmentStatusAvailable
				entry.Shell = shellName
			}
			// Rust #65679: an attached environment reports its live connection state,
			// so a selected environment that dropped its exec-server connection is
			// no longer presented to the model as ready.
			if attached, ok := r.attachedEnvironmentWorldStateStatus(id); ok {
				entry.Status = attached
			}
		}
		entry.IsPrimary = !perEnvironment && legacyEnvironmentID != "" && id == legacyEnvironmentID
		if perEnvironment && environment.PermissionProfile != nil {
			if environment.PermissionProfile.AllowsNetwork() {
				entry.NetworkAccess = "enabled"
			} else {
				entry.NetworkAccess = "restricted"
			}
			roots := environment.WorkspaceRoots
			if len(roots) == 0 {
				roots = []string{cwd}
			}
			if filesystem, err := sandbox.RenderFileSystemContextWithFormat(environment.PermissionProfile, cwd, roots, filesystemFormat); err == nil {
				entry.Filesystem = strings.TrimSpace(filesystem)
			}
		}
		section.Environments[id] = entry
	}
	// An explicit selection is part of the model-visible target list even while
	// it is pending, failed, or waiting on an offline remote. Losing that entry
	// would make another environment look like the implicit default.
	if params != nil && len(params.Environments) > 0 {
		for _, selection := range params.Environments {
			id := strings.TrimSpace(selectionEnvironmentID(selection))
			if id == "" {
				continue
			}
			if environment, ok := usableByID[id]; ok {
				addUsableEnvironment(environment)
				continue
			}
			state, stateErr := environmentConfigStateFromAnyMap(selection)
			entry := environmentWorldStateEnvironment{
				CWD:    strings.TrimSpace(firstNonEmpty(environmentSelectionCWD(selection), turnCWD(params), r.services.DefaultCWD, ".")),
				Status: environmentStatusStarting,
			}
			if statusMode == environmentStatusModeOnUse {
				// Rust project_environment for unresolved states: capture cwd only.
				entry.Status = environmentStatusAvailable
				section.Environments[id] = entry
				continue
			}
			switch {
			case stateErr != nil:
				entry.Status = environmentStatusFailed
				entry.Error = stateErr.Error()
			case state.Kind == EnvironmentConfigFailed:
				entry.Status = environmentStatusFailed
				entry.Error = state.Error
			case state.Kind == EnvironmentConfigPending:
				entry.Status = environmentStatusStarting
			case id == localEnvironmentID && !environmentSelectionInheritedOffline(selection):
				// The implicit local executor has no registry record when no
				// provider configured local, but a ready/from-thread local
				// selection is still the host shell.
				if shellName := strings.TrimSpace(defaultShellName); shellName != "" {
					entry.Status = environmentStatusAvailable
					entry.Shell = shellName
				}
				if attached, ok := r.attachedEnvironmentWorldStateStatus(id); ok {
					entry.Status = attached
				}
			default:
				// A resolved configuration with no usable executor generation
				// cannot run this turn. Keep it visible as unavailable rather
				// than fabricating a healthy default.
				entry.Status = environmentStatusFailed
				entry.Error = "environment is unavailable"
			}
			section.Environments[id] = entry
		}
	} else {
		for index := range environments {
			addUsableEnvironment(&environments[index])
		}
		if len(environments) == 0 {
			// Rust's TurnEnvironmentSnapshot always carries the primary local
			// environment; Go's implicit default has no explicit selection.
			entry := environmentWorldStateEnvironment{
				CWD:    strings.TrimSpace(firstNonEmpty(turnCWD(params), r.services.DefaultCWD, ".")),
				Status: environmentStatusStarting,
			}
			if statusMode == environmentStatusModeOnUse {
				entry.Status = environmentStatusAvailable
			} else if shellName := strings.TrimSpace(defaultShellName); shellName != "" {
				entry.Status = environmentStatusAvailable
				entry.Shell = shellName
			}
			section.Environments[localEnvironmentID] = entry
		}
	}
	if legacyEnvironment != nil && legacyEnvironment.PermissionProfile != nil {
		cwd := strings.TrimSpace(firstNonEmpty(legacyEnvironment.CWD, turnCWD(params), r.services.DefaultCWD, "."))
		roots := legacyEnvironment.WorkspaceRoots
		if len(roots) == 0 {
			roots = []string{cwd}
		}
		if filesystem, err := sandbox.RenderFileSystemContextWithFormat(legacyEnvironment.PermissionProfile, cwd, roots, filesystemFormat); err == nil {
			section.Filesystem = strings.TrimSpace(filesystem)
		}
	}
	section.Network = environmentWorldStateNetwork(networkRequirements, perEnvironment)
	r.assignEnvironmentModelIDs(ctx, params, &section)
	return section.normalized()
}

// assignEnvironmentModelIDs renders selected environments with the same
// session-scoped aliases the model saw earlier (Rust #65218). Aliases are
// resolved for every registered ID before any is applied, so a lookup failure
// leaves the whole section on registered names instead of a partial mix.
func (r *RuntimeRouter) assignEnvironmentModelIDs(ctx context.Context, params *turn.TurnStartParams, section *environmentWorldStateSection) {
	if r == nil || params == nil || section == nil || len(section.Environments) == 0 {
		return
	}
	store, err := r.services.SessionModelIDs()
	if err != nil || store == nil {
		return
	}
	sessionID := strings.TrimSpace(params.ThreadID)
	if record, readErr := r.threadRecord(session.ThreadID(sessionID), true, false); readErr == nil && record != nil {
		sessionID = r.modelIDMappingSessionID(record)
	}
	if sessionID == "" {
		return
	}
	aliases := make(map[string]string, len(section.Environments))
	for _, registered := range sortedEnvironmentIDs(section.Environments) {
		key, keyErr := modelfacingid.NewModelIDKey(modelfacingid.RegisteredEnvironmentID(registered))
		if keyErr != nil {
			return
		}
		alias, assignErr := store.GetOrAssign(ctx, sessionID, key)
		if assignErr != nil {
			return
		}
		aliases[registered] = alias.String()
	}
	for registered, alias := range aliases {
		entry := section.Environments[registered]
		value := alias
		entry.ModelID = &value
		section.Environments[registered] = entry
	}
	section.UsesModelIDs = true
}

// modelIDMappingSessionID resolves which session owns the alias namespace.
// Workers share their parent's mapping even when their own rollout has a
// different lifetime (Rust #65438); independent forks copy the mapping when
// they are created and then diverge under their own session ID.
func (r *RuntimeRouter) modelIDMappingSessionID(record *session.Record) string {
	if record == nil {
		return ""
	}
	sessionID := strings.TrimSpace(record.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(string(record.ID))
	}
	if parent := strings.TrimSpace(string(record.ParentThreadID)); parent != "" && sessionID == strings.TrimSpace(string(record.ID)) {
		if parentRecord, err := r.threadRecord(session.ThreadID(parent), true, false); err == nil && parentRecord != nil {
			if value := strings.TrimSpace(parentRecord.SessionID); value != "" {
				sessionID = value
			}
		}
	}
	return sessionID
}

// environmentDisplayName mirrors Rust's display_name: the recorded alias when
// present, otherwise the registered ID.
func environmentDisplayName(registered string, environment environmentWorldStateEnvironment) string {
	if environment.ModelID != nil {
		if alias := strings.TrimSpace(*environment.ModelID); alias != "" {
			return alias
		}
	}
	return registered
}

func sameEnvironmentModelID(left, right *string) bool {
	leftValue, rightValue := "", ""
	if left != nil {
		leftValue = strings.TrimSpace(*left)
	}
	if right != nil {
		rightValue = strings.TrimSpace(*right)
	}
	return leftValue == rightValue
}

// environmentWorldStateSubagents returns the host agent roster the rendered
// environment fragment carries. Rust's WorldState::resolve_host_roster runs
// after the diff selected its updates, so the roster is only read when an
// environment fragment is actually emitted for the model.
func (r *RuntimeRouter) environmentWorldStateSubagents(ctx context.Context, threadID string) string {
	if r == nil {
		return ""
	}
	return strings.Join(r.environmentContextSubagentLines(ctx, strings.TrimSpace(threadID)), "\n")
}

// environmentWorldStateNetwork renders the managed network requirements the
// model sees. With per_environment_context the shared list is labelled as
// thread-wide so it is not mistaken for an environment's own domains.
func environmentWorldStateNetwork(requirements *config.NetworkRequirements, perEnvironment bool) string {
	rendered := strings.TrimSpace(renderThreadNetworkRequirements(requirements))
	if rendered == "" {
		return ""
	}
	if perEnvironment {
		return rendered
	}
	rendered = strings.TrimPrefix(rendered, "<thread_network_requirements>")
	return strings.TrimSuffix(rendered, "</thread_network_requirements>")
}

// renderFull renders Rust's `render_full`: every environment and value, with no
// diff filtering. The compaction window uses it so a missing value is explicit
// rather than reported as unavailable.
func (s environmentWorldStateSection) renderFull(removals environmentWorldStateRemovals, subagents string) string {
	return s.renderFullWithMode(removals, subagents, environmentStatusModeInline)
}

func (s environmentWorldStateSection) renderFullWithMode(removals environmentWorldStateRemovals, subagents string, statusMode environmentStatusMode) string {
	if s.Roster != nil {
		return renderedEnvironmentWorldState{
			roster:    append([]string(nil), s.Roster...),
			subagents: strings.TrimSpace(subagents),
		}.body()
	}
	updates := make(map[string]environmentWorldStateUpdate, len(s.Environments))
	for id, environment := range s.Environments {
		updates[environmentDisplayName(id, environment)] = environmentWorldStateUpdate{environment: environment}
	}
	rendered := renderedEnvironmentWorldState{
		updates:          updates,
		legacySingle:     !s.PerEnvironment && isLegacySingleEnvironmentWithMode(s.Environments, statusMode),
		includePrimary:   !s.PerEnvironment && len(s.Environments) > 1,
		shellVersion:     s.ShellVersion,
		currentDate:      s.CurrentDate,
		currentDateIsUTC: s.CurrentDateIsUTC,
		timezone:         s.Timezone,
		network:          s.Network,
		filesystem:       s.Filesystem,
		subagents:        strings.TrimSpace(subagents),
	}
	if removals.ShellVersion {
		rendered.shellVersion = ""
		rendered.shellVersionRemoved = true
	}
	if removals.CurrentDate {
		rendered.currentDate = ""
		rendered.currentDateRemoved = true
	}
	return rendered.body()
}

// renderDiff mirrors Rust's EnvironmentsState::render_diff: it returns the
// current snapshot and only what changed since the previous one. An empty
// fragment means the model already saw everything in this turn's state.
func (s environmentWorldStateSection) renderDiff(previous environmentWorldStateSection, known bool, subagents func() string) (environmentWorldStateSection, string) {
	return s.renderDiffWithMode(previous, known, subagents, environmentStatusModeInline)
}

func (s environmentWorldStateSection) renderDiffWithMode(previous environmentWorldStateSection, known bool, subagents func() string, statusMode environmentStatusMode) (environmentWorldStateSection, string) {
	current := s.normalized()
	// Rust #65118: the host roster is attached while rendering the first
	// fragment, and it may be the only content the model needs to see.
	initial := !known
	if !known {
		previous = environmentWorldStateSection{}
	} else if !previous.modelIDsConsistent() {
		// An inconsistent saved section cannot tell us which names to remove.
		previous = environmentWorldStateSection{}
	}
	if current.Roster != nil {
		// Rust #68048 roster mode only re-renders when the displayed IDs
		// change; inline snapshots have no roster and always differ.
		if previous.Roster != nil && sameEnvironmentRoster(previous.Roster, current.Roster) {
			return current, ""
		}
		roster := ""
		if subagents != nil {
			roster = strings.TrimSpace(subagents())
		}
		return current, renderedEnvironmentWorldState{roster: append([]string(nil), current.Roster...), subagents: roster}.body()
	}
	if previous.Roster != nil {
		// Returning from roster mode restates every inline value.
		initial = true
		previous = environmentWorldStateSection{}
	}
	shellVersionAdded := current.ShellVersion != "" && previous.ShellVersion == ""
	// Rust #65434: a snapshot that still carries the legacy designation has to
	// be restated when the layout switches to per_environment_context, because
	// the labels disappear with the layout.
	formatChanged := current.PerEnvironment != previous.PerEnvironment ||
		(current.PerEnvironment && previous.hasLegacyDesignation())
	turnContextValuesChanged := formatChanged ||
		current.ShellVersion != previous.ShellVersion ||
		current.CurrentDate != previous.CurrentDate ||
		current.CurrentDateIsUTC != previous.CurrentDateIsUTC ||
		current.Timezone != previous.Timezone ||
		current.Network != previous.Network ||
		current.Filesystem != previous.Filesystem
	multipleEnvironments := len(current.Environments) > 1
	previousMultipleEnvironments := len(previous.Environments) > 1
	updates := make(map[string]environmentWorldStateUpdate, len(current.Environments))
	// Record removals first so a current entry wins if it reuses a displayed
	// name (Rust render_diff, #65218).
	for _, registered := range sortedEnvironmentIDs(previous.Environments) {
		old := previous.Environments[registered]
		if currentEnvironment, exists := current.Environments[registered]; exists &&
			sameEnvironmentModelID(currentEnvironment.ModelID, old.ModelID) {
			continue
		}
		updates[environmentDisplayName(registered, old)] = environmentWorldStateUpdate{unavailable: true}
	}
	for _, registered := range sortedEnvironmentIDs(current.Environments) {
		environment := current.Environments[registered]
		previousEnvironment, exists := previous.Environments[registered]
		if exists &&
			!formatChanged &&
			multipleEnvironments == previousMultipleEnvironments &&
			!(shellVersionAdded && previousEnvironment.Shell == "") &&
			sameEnvironmentModelID(environment.ModelID, previousEnvironment.ModelID) &&
			environment.sameDiffValueWithMode(previousEnvironment, statusMode) {
			continue
		}
		updates[environmentDisplayName(registered, environment)] = environmentWorldStateUpdate{environment: environment}
	}
	// The naming mode survives when the last environment detaches, so a later
	// removal notice still names what the model saw.
	if len(current.Environments) == 0 && previous.UsesModelIDs {
		current.UsesModelIDs = true
	}
	if !initial && len(updates) == 0 && !turnContextValuesChanged {
		return current, ""
	}
	roster := ""
	if subagents != nil {
		roster = strings.TrimSpace(subagents())
	}
	rendered := renderedEnvironmentWorldState{
		updates:             updates,
		legacySingle:        !current.PerEnvironment && isLegacySingleEnvironmentWithMode(current.Environments, statusMode) && allEnvironmentUpdatesCurrent(updates),
		includePrimary:      !current.PerEnvironment && (multipleEnvironments || previousMultipleEnvironments),
		shellVersion:        current.ShellVersion,
		shellVersionRemoved: current.ShellVersion == "" && previous.ShellVersion != "",
		currentDate:         current.CurrentDate,
		currentDateRemoved:  current.CurrentDate == "" && previous.CurrentDate != "",
		currentDateIsUTC:    currentDateBasis(current, previous),
		timezone:            current.Timezone,
		network:             current.Network,
		filesystem:          current.Filesystem,
		subagents:           roster,
	}
	// An initial update that has nothing to report after the roster read is
	// dropped instead of emitting an empty <environment_context> (Rust #65118).
	if rendered.isEmpty() {
		return current, ""
	}
	return current, rendered.body()
}

// isEmpty mirrors Rust's RenderedEnvironments::is_empty: no environment
// updates, no turn-context values, and no host roster.
func (r renderedEnvironmentWorldState) isEmpty() bool {
	if r.roster != nil {
		return false
	}
	return len(r.updates) == 0 &&
		r.shellVersion == "" &&
		!r.shellVersionRemoved &&
		r.currentDate == "" &&
		!r.currentDateRemoved &&
		r.timezone == "" &&
		r.network == "" &&
		r.filesystem == "" &&
		r.subagents == ""
}

// currentDateBasis keeps the previous clock basis when the date disappeared, so
// the unavailable marker names the element the model actually saw (#61897).
func currentDateBasis(current, previous environmentWorldStateSection) bool {
	if current.CurrentDate != "" {
		return current.CurrentDateIsUTC
	}
	return previous.CurrentDateIsUTC
}

// sameDiffValue mirrors Rust's EnvironmentSnapshot::has_same_diff_value: a
// shell that appears or disappears on its own does not restate the
// environment, because the rendered context never showed it.
func (e environmentWorldStateEnvironment) sameDiffValue(other environmentWorldStateEnvironment) bool {
	return e.sameDiffValueWithMode(other, environmentStatusModeInline)
}

func (e environmentWorldStateEnvironment) sameDiffValueWithMode(other environmentWorldStateEnvironment, statusMode environmentStatusMode) bool {
	if e.CWD != other.CWD ||
		e.IsPrimary != other.IsPrimary ||
		e.Filesystem != other.Filesystem ||
		e.NetworkAccess != other.NetworkAccess {
		return false
	}
	if statusMode == environmentStatusModeOnUse {
		// Ignore readiness changes, but still publish a newly discovered shell.
		if e.Shell == "" {
			return true
		}
		return e.Shell == other.Shell
	}
	if e.Status != other.Status ||
		e.Error != other.Error {
		return false
	}
	if e.Shell != "" && other.Shell != "" {
		return e.Shell == other.Shell
	}
	return true
}

func (s environmentWorldStateSection) modelIDsConsistent() bool {
	for _, environment := range s.Environments {
		if (environment.ModelID != nil) != s.UsesModelIDs {
			return false
		}
	}
	return true
}

// hasLegacyDesignation reports whether a snapshot still marks a policy owner,
// i.e. it was recorded in the shared (non per_environment_context) layout.
func (s environmentWorldStateSection) hasLegacyDesignation() bool {
	for _, environment := range s.Environments {
		if environment.IsPrimary {
			return true
		}
	}
	return false
}

func isLegacySingleEnvironment(environments map[string]environmentWorldStateEnvironment) bool {
	return isLegacySingleEnvironmentWithMode(environments, environmentStatusModeInline)
}

func isLegacySingleEnvironmentWithMode(environments map[string]environmentWorldStateEnvironment, statusMode environmentStatusMode) bool {
	if len(environments) != 1 {
		return false
	}
	for _, environment := range environments {
		if statusMode == environmentStatusModeOnUse {
			return environment.IsPrimary
		}
		return environment.Status == environmentStatusAvailable
	}
	return false
}

func allEnvironmentUpdatesCurrent(updates map[string]environmentWorldStateUpdate) bool {
	for _, update := range updates {
		if update.unavailable {
			return false
		}
	}
	return true
}

// sameEnvironmentRoster compares the displayed IDs of two roster snapshots.
func sameEnvironmentRoster(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

// environmentStatusForModel mirrors Rust's model-facing status serialization:
// the session snapshot calls a healthy environment "available", while the
// model sees "ready" (Rust #68048 EnvironmentStatus::serialize_for_model).
func environmentStatusForModel(status string) string {
	if status == environmentStatusAvailable {
		return "ready"
	}
	return status
}

// rosterSection converts an inline environment snapshot into the roster shape
// used when the model defers environment context (Rust #68048).
func (s environmentWorldStateSection) rosterSection() environmentWorldStateSection {
	ids := make([]string, 0, len(s.Environments))
	for registered, environment := range s.Environments {
		ids = append(ids, environmentDisplayName(registered, environment))
	}
	sort.Strings(ids)
	return environmentWorldStateSection{Roster: ids}
}

func sortedEnvironmentIDs(environments map[string]environmentWorldStateEnvironment) []string {
	ids := make([]string, 0, len(environments))
	for id := range environments {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func sortedEnvironmentUpdateIDs(updates map[string]environmentWorldStateUpdate) []string {
	ids := make([]string, 0, len(updates))
	for id := range updates {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// body renders the fragment content. It starts with a newline so the wrapper
// markers enclose Rust's exact `<environment_context>\n  ...` layout.
func (r renderedEnvironmentWorldState) body() string {
	var b strings.Builder
	if r.roster != nil {
		for _, id := range r.roster {
			b.WriteString("<environment id=\"")
			pushEnvironmentXMLEscaped(&b, id)
			b.WriteString("\"/>")
		}
	} else {
		b.WriteString("\n")
	}
	if r.legacySingle {
		for _, id := range sortedEnvironmentUpdateIDs(r.updates) {
			update := r.updates[id]
			if update.unavailable {
				continue
			}
			pushEnvironmentValues(&b, update.environment, "  ")
		}
	} else if len(r.updates) > 0 {
		b.WriteString("  <environments>\n")
		for _, id := range sortedEnvironmentUpdateIDs(r.updates) {
			update := r.updates[id]
			b.WriteString("    <environment id=\"")
			pushEnvironmentXMLEscaped(&b, id)
			if update.unavailable {
				b.WriteString("\" status=\"unavailable\" />\n")
				continue
			}
			b.WriteString("\"")
			if r.includePrimary {
				if update.environment.IsPrimary {
					b.WriteString(" primary=\"true\"")
				} else {
					b.WriteString(" primary=\"false\"")
				}
			}
			b.WriteString(">\n")
			pushEnvironmentValues(&b, update.environment, "      ")
			b.WriteString("    </environment>\n")
		}
		b.WriteString("  </environments>\n")
	}
	if r.shellVersionRemoved {
		b.WriteString("  <shell_version status=\"unavailable\" />\n")
	} else {
		pushEnvironmentElement(&b, "shell_version", r.shellVersion)
	}
	dateElement := "current_date"
	if r.currentDateIsUTC {
		dateElement = "current_date_utc"
	}
	if r.currentDateRemoved {
		b.WriteString("  <" + dateElement + " status=\"unavailable\" />\n")
	} else {
		pushEnvironmentElement(&b, dateElement, r.currentDate)
	}
	pushEnvironmentElement(&b, "timezone", r.timezone)
	if r.network != "" {
		b.WriteString("  ")
		b.WriteString(r.network)
		b.WriteByte('\n')
	}
	if r.filesystem != "" {
		b.WriteString("  ")
		b.WriteString(r.filesystem)
		b.WriteByte('\n')
	}
	if r.subagents != "" {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("  <subagents>\n")
		for _, line := range strings.Split(r.subagents, "\n") {
			b.WriteString("    ")
			b.WriteString(line)
			b.WriteByte('\n')
		}
		b.WriteString("  </subagents>\n")
	}
	return b.String()
}

// pushEnvironmentValues mirrors Rust's push_environment_values.
func pushEnvironmentValues(b *strings.Builder, environment environmentWorldStateEnvironment, indent string) {
	b.WriteString(indent)
	b.WriteString("<cwd>")
	pushEnvironmentXMLEscaped(b, environment.CWD)
	b.WriteString("</cwd>\n")
	// Rust #65679 renders every non-available state (Rust's EnvironmentStatus
	// ::as_str): an attached environment reports `ready` only while its
	// connection is healthy, which is omitted.
	if environment.Status != "" && environment.Status != environmentStatusAvailable {
		b.WriteString(indent)
		b.WriteString("<status>")
		b.WriteString(environment.Status)
		b.WriteString("</status>\n")
	}
	if environment.Error != "" {
		b.WriteString(indent)
		b.WriteString("<error>")
		pushEnvironmentXMLEscaped(b, environment.Error)
		b.WriteString("</error>\n")
	}
	if environment.Shell != "" {
		b.WriteString(indent)
		b.WriteString("<shell>")
		pushEnvironmentXMLEscaped(b, environment.Shell)
		b.WriteString("</shell>\n")
	}
	if environment.NetworkAccess != "" {
		b.WriteString(indent)
		b.WriteString("<network access=\"")
		b.WriteString(environment.NetworkAccess)
		b.WriteString("\" />\n")
	}
	if environment.Filesystem != "" {
		b.WriteString(indent)
		b.WriteString(environment.Filesystem)
		b.WriteByte('\n')
	}
}

// attachedEnvironmentWorldStateStatus projects an attached environment's live
// connection state onto the persisted snapshot status (Rust #65679
// EnvironmentStatus::attached). It reports false when the environment is not
// attached, so the caller keeps its startup status.
func (r *RuntimeRouter) attachedEnvironmentWorldStateStatus(environmentID string) (string, bool) {
	if r == nil || r.services.Environment == nil || strings.TrimSpace(environmentID) == "" {
		return "", false
	}
	status, attached := r.services.Environment.AttachedStatus(environmentID)
	if !attached {
		return "", false
	}
	switch status {
	case EnvironmentAttachedReady:
		return environmentStatusAvailable, true
	case EnvironmentAttachedReconnecting:
		return environmentStatusReconnecting, true
	case EnvironmentAttachedOffline:
		return environmentStatusOffline, true
	default:
		return "", false
	}
}

// pushEnvironmentElement mirrors Rust's push_optional_element.
func pushEnvironmentElement(b *strings.Builder, name string, value string) {
	if value == "" {
		return
	}
	b.WriteString("  <")
	b.WriteString(name)
	b.WriteString(">")
	pushEnvironmentXMLEscaped(b, value)
	b.WriteString("</")
	b.WriteString(name)
	b.WriteString(">\n")
}

func pushEnvironmentXMLEscaped(b *strings.Builder, value string) {
	b.WriteString(escapeEnvironmentXML(value))
}

// wrapEnvironmentContext applies the fragment markers.
func wrapEnvironmentContext(body string) string {
	return "<environment_context>" + body + "</environment_context>"
}

// recordEnvironmentWorldState compares the turn's environment state with the
// persisted snapshot, renders the model-visible diff when emitDiff is set, and
// stores the new snapshot. A snapshot the model never saw was never rendered, so
// the persisted value is always the current state of the section, exactly like
// Rust's merge patch after `remove_null_object_fields`.
func (r *RuntimeRouter) recordEnvironmentWorldState(record *session.Record, current environmentWorldStateSection, emitDiff bool, save bool, subagents func() string) (environmentWorldStateTransition, error) {
	return r.recordEnvironmentWorldStateWithMode(record, current, emitDiff, save, subagents, environmentStatusModeInline)
}

func (r *RuntimeRouter) recordEnvironmentWorldStateWithMode(record *session.Record, current environmentWorldStateSection, emitDiff bool, save bool, subagents func() string, statusMode environmentStatusMode) (environmentWorldStateTransition, error) {
	transition := environmentWorldStateTransition{}
	if record == nil {
		return transition, nil
	}
	current = current.normalized()
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return transition, err
	}
	previous, known := decodeEnvironmentWorldStateSnapshot(state.Environments)
	if emitDiff {
		var fragment string
		current, fragment = current.renderDiffWithMode(previous, known, subagents, statusMode)
		transition.Fragment = fragment
		if known {
			transition.Removals.CurrentDate = previous.CurrentDate != "" && current.CurrentDate == ""
			transition.Removals.ShellVersion = previous.ShellVersion != "" && current.ShellVersion == ""
		}
	}
	snapshot, err := json.Marshal(current)
	if err != nil {
		return transition, err
	}
	if sameJSONValue(state.Environments, snapshot) {
		return transition, nil
	}
	state.Environments = json.RawMessage(snapshot)
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		return transition, err
	}
	if save && r != nil {
		// Ephemeral threads live only in memory under a single writer, so their
		// whole record can be saved without racing a history replacement.
		if r.saveEphemeralThreadRecord(record) {
			return transition, nil
		}
		// Persist only the snapshot. A history replacement (rewind, rollback,
		// or a compaction install) can land while the host roster read is
		// outstanding, and saving this record's stale item list would restore
		// the replaced history (Rust #59531).
		updated, err := r.runtimeUpdateThreadMetadata(record.ID, &session.MetadataPatch{WorldState: record.Metadata.WorldState}, true)
		if err != nil {
			return transition, err
		}
		if updated != nil {
			record.Metadata.WorldState = updated.Metadata.WorldState
		}
	}
	return transition, nil
}
