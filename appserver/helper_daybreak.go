package appserver

// Rust parity: codex-rs/core/src/agent/helper_daybreak.rs and
// helper_daybreak/turn.rs (#60749, #60773). A native helper inherits the
// spawning turn's saved Daybreak choice, and its own saved preference takes
// precedence on later turns.

import (
	"errors"
	"fmt"
	"strings"

	"codex_go/auth"
	"codex_go/features"
	modelpkg "codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

const helperDaybreakAccountChanged = "The account for this thread's saved Daybreak choice has changed."

// helperDaybreakIntent is the choice and account captured when a helper was
// spawned, plus the program the parent turn had already resolved.
type helperDaybreakIntent struct {
	choice    modelpkg.SavedDaybreakChoice
	accountID string
	inherited string
	// parentBound marks an inherited program the parent resolved from its own
	// saved intent, which may stand in for a helper model without catalog
	// metadata (Rust #67965 InheritedProgram). An explicit turn override never
	// sets it.
	parentBound bool
	recorded    bool
}

// daybreakTurnResolution captures the account-bound choice resolved for an
// automatic goal turn. It is turn-scoped and is never persisted as a thread
// preference: a helper spawned by this goal inherits this exact choice while
// the next foreground turn returns to the server's normal default selection.
type daybreakTurnResolution struct {
	choice    modelpkg.SavedDaybreakChoice
	accountID string
	program   string
}

// helperDaybreakResolutionForTurn returns the saved-choice resolution recorded
// on an active goal turn, if any.
func (r *RuntimeRouter) helperDaybreakResolutionForTurn(threadID, turnID string) (daybreakTurnResolution, bool) {
	if r == nil || r.threads == nil {
		return daybreakTurnResolution{}, false
	}
	active := r.threads.ActiveTurn(strings.TrimSpace(threadID))
	if active == nil || active.DaybreakResolution == nil {
		return daybreakTurnResolution{}, false
	}
	if turnID = strings.TrimSpace(turnID); turnID != "" && active.TurnID != turnID {
		return daybreakTurnResolution{}, false
	}
	return *active.DaybreakResolution, true
}

// recordHelperDaybreakIntent keeps the spawn-time intent for one helper thread.
func (r *RuntimeRouter) recordHelperDaybreakIntent(threadID string, intent helperDaybreakIntent) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return
	}
	r.helperDaybreakMu.Lock()
	defer r.helperDaybreakMu.Unlock()
	if r.helperDaybreak == nil {
		r.helperDaybreak = map[string]helperDaybreakIntent{}
	}
	intent.recorded = true
	r.helperDaybreak[threadID] = intent
}

// helperDaybreakIntentFor returns the intent recorded at spawn, if any.
func (r *RuntimeRouter) helperDaybreakIntentFor(threadID string) (helperDaybreakIntent, bool) {
	if r == nil {
		return helperDaybreakIntent{}, false
	}
	r.helperDaybreakMu.Lock()
	defer r.helperDaybreakMu.Unlock()
	intent, ok := r.helperDaybreak[strings.TrimSpace(threadID)]
	return intent, ok
}

// helperDaybreakPropagationEnabled mirrors the disabled-by-default
// `daybreak_program_propagation` feature resolved from the parent turn.
func (c *runtimeAgentController) helperDaybreakPropagationEnabled() bool {
	if c == nil || c.router == nil {
		return false
	}
	active := c.router.threads.ActiveTurn(c.parentID)
	if active == nil || active.Params == nil {
		return false
	}
	cfg, err := c.router.effectiveConfigForTurn(active.Params)
	if err != nil || cfg == nil {
		return false
	}
	if !features.Enabled(cfg.FeatureSettings(), "daybreak_program_propagation") {
		return false
	}
	// Rust #62879 spawn.rs: a root must join at startup. Rust #68044 also
	// allows an automatic goal turn on an unenrolled thread to carry its own
	// resolved choice to a child.
	if _, ok := c.router.helperDaybreakResolutionForTurn(c.parentID, c.parentTurnID); ok {
		return true
	}
	return c.router.daybreakProgramPropagationEnrolled(c.parentID)
}

// helperDaybreakOwner reports the ChatGPT account that may own a saved Daybreak
// choice, mirroring Rust helper_daybreak::eligible_owner.
func (r *RuntimeRouter) helperDaybreakOwner() (string, bool) {
	return r.helperDaybreakOwnerForParams(nil)
}

// helperDaybreakOwnerForParams mirrors Rust eligible_owner: a ChatGPT account
// always qualifies, and an API-key credential qualifies when the feature is on.
func (r *RuntimeRouter) helperDaybreakOwnerForParams(params *turn.TurnStartParams) (string, bool) {
	if r == nil {
		return "", false
	}
	snapshot := r.currentCachedAuthSnapshot()
	if snapshot == nil {
		return "", false
	}
	eligible := modelpkg.AuthHasChatGPTAccount(snapshot)
	if !eligible && modelpkg.AuthIsAPIKey(snapshot) {
		cfg, err := r.effectiveConfigForTurn(params)
		eligible = err == nil && cfg != nil && features.Enabled(cfg.FeatureSettings(), "api_key_cyber_access_programs")
	}
	if !eligible {
		return "", false
	}
	if modelpkg.AuthIsAPIKey(snapshot) {
		// An API key has no stable account identifier. Retain a non-secret
		// fingerprint so the same key can inherit its choice without persisting
		// the credential or conflating it with another key.
		owner := auth.CredentialOwnerKey(snapshot)
		return owner, owner != ""
	}
	accountID := strings.TrimSpace(auth.AccountIDFromAuthForRestrictions(snapshot))
	return accountID, accountID != ""
}

// resolveGoalDaybreakTurn mirrors Rust #68044's DaybreakTurnAdmission for an
// automatic goal. The setting is read again at every continuation, while the
// resulting program stays private to this turn. A model that requires Daybreak
// selects it even when the saved preference is off or unset, without changing
// the persisted thread preference.
func (r *RuntimeRouter) resolveGoalDaybreakTurn(params *turn.TurnStartParams) (*daybreakTurnResolution, error) {
	if r == nil || params == nil || strings.TrimSpace(params.ThreadID) == "" {
		return nil, nil
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		return nil, err
	}
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "daybreak_program_propagation") {
		return nil, nil
	}
	providerID := firstNonEmpty(providerFromTurnStart(params), stringConfigValue(cfg, "model_provider"), modelpkg.OpenAIProviderID)
	providerInfo := providerInfoForConfig(cfg)
	if strings.TrimSpace(providerID) != modelpkg.OpenAIProviderID || !providerUsesFirstPartyAuthPath(providerInfo) || !providerInfo.SupportsCyberAccessPrograms(providerID) {
		return nil, nil
	}
	owner, eligible := r.helperDaybreakOwnerForParams(params)
	if !eligible {
		return nil, nil
	}
	record, err := r.threadRecord(session.ThreadID(params.ThreadID), false, false)
	if err != nil {
		return nil, fmt.Errorf("Could not read the Daybreak preference for thread %s: %v", params.ThreadID, err)
	}
	if record == nil {
		return &daybreakTurnResolution{choice: modelpkg.SavedDaybreakChoiceUnset, accountID: owner}, nil
	}
	saved := record.Metadata.DaybreakEnabled
	savedChoice := modelpkg.SavedDaybreakChoiceFrom(saved)
	// A saved goal preference is usable only for the ChatGPT creator that
	// originally selected it. Threads created before creator metadata existed
	// remain compatible because absent IDs do not mismatch.
	if savedChoice != modelpkg.SavedDaybreakChoiceUnset {
		snapshot := r.currentCachedAuthSnapshot()
		creatorUserID := strings.TrimSpace(record.Metadata.CreatorUserID)
		creatorAccountID := strings.TrimSpace(record.Metadata.CreatorAccountID)
		if snapshot != nil && ((creatorUserID != "" && auth.ChatGPTUserIDFromAuth(snapshot) != creatorUserID) ||
			(creatorAccountID != "" && auth.AccountIDFromAuthForRestrictions(snapshot) != creatorAccountID)) {
			return nil, errors.New(helperDaybreakAccountChanged)
		}
	}
	modelID := strings.TrimSpace(params.Model)
	if modelID == "" {
		modelID = strings.TrimSpace(record.Metadata.Model)
	}
	info := r.modelInfoForRuntimeWithConfig(modelID, cfg)
	var required bool
	if info != nil && info.AvailableAccessPrograms != nil {
		required = info.AvailableAccessPrograms.RequiresDaybreak()
	}
	choice := savedChoice
	if required {
		choice = modelpkg.SavedDaybreakChoiceOn
	}
	program, err := helperDaybreakSelectProgram(info, choice)
	if err != nil {
		return nil, err
	}
	if savedChoice == modelpkg.SavedDaybreakChoiceUnset && program == "" {
		if previous, ok := r.helperDaybreakResolutionForTurn(params.ThreadID, params.ParentTurnID); ok && helperDaybreakCatalogLacksPrograms(info) {
			program = previous.program
		}
	}
	params.CoreCyberAccessProgram = program
	return &daybreakTurnResolution{choice: choice, accountID: owner, program: program}, nil
}

// helperDaybreakSelectProgram mirrors Rust select_program. Missing catalog
// metadata or a model that cannot advertise Daybreak treats On as the server
// default (no program). Off must explicitly send Standard because omitting it
// can re-enable Daybreak on the server.
func helperDaybreakSelectProgram(info *modelpkg.ModelInfo, choice modelpkg.SavedDaybreakChoice) (string, error) {
	if info == nil || info.AvailableAccessPrograms == nil || len(info.AvailableAccessPrograms.Cyber) == 0 {
		if choice == modelpkg.SavedDaybreakChoiceOff {
			return string(modelpkg.CyberAccessProgramStandard), nil
		}
		return "", nil
	}
	programs := info.AvailableAccessPrograms
	if selected := programs.SelectSaved(choice); selected != nil {
		return string(*selected), nil
	}
	switch choice {
	case modelpkg.SavedDaybreakChoiceOn:
		if standard := programs.Standard(); standard != nil {
			return string(*standard), nil
		}
	case modelpkg.SavedDaybreakChoiceOff:
		return "", fmt.Errorf("Model %s does not advertise Standard. Choose a model that supports turning Daybreak off.", helperDaybreakModelSlug(info))
	}
	return "", nil
}

// helperDaybreakAdaptInherited keeps an inherited program when the child model
// advertises it and otherwise adapts a Daybreak Blue/Red choice to the child's
// available Daybreak program (Blue before Red, Rust #60773).
func helperDaybreakAdaptInherited(info *modelpkg.ModelInfo, program string) string {
	program = strings.TrimSpace(program)
	if program == "" || info == nil || info.AvailableAccessPrograms == nil {
		return program
	}
	programs := info.AvailableAccessPrograms.Cyber
	advertised := func(candidate modelpkg.CyberAccessProgram) bool {
		for _, value := range programs {
			if value == candidate {
				return true
			}
		}
		return false
	}
	switch modelpkg.CyberAccessProgram(program) {
	case modelpkg.CyberAccessProgramDaybreakBlue, modelpkg.CyberAccessProgramDaybreakRed:
		if advertised(modelpkg.CyberAccessProgram(program)) {
			return program
		}
		for _, candidate := range []modelpkg.CyberAccessProgram{
			modelpkg.CyberAccessProgramDaybreakBlue,
			modelpkg.CyberAccessProgramDaybreakRed,
		} {
			if advertised(candidate) {
				return string(candidate)
			}
		}
		// The child model cannot use Daybreak, so the inherited program is dropped.
		return ""
	default:
		return program
	}
}

// resolveHelperDaybreakProgram resolves the program a helper turn should send.
// The helper's own saved preference wins; otherwise the choice inherited at
// spawn applies, and an implicit program is adapted to the child's model.
func (c *runtimeAgentController) resolveHelperDaybreakProgram(threadID string, record *session.Record) (string, error) {
	inherited := c.cyberAccessProgram
	if !c.helperDaybreakPropagationEnabled() {
		return inherited, nil
	}
	intent, hasIntent := c.router.helperDaybreakIntentFor(threadID)
	if hasIntent && intent.inherited != "" {
		inherited = intent.inherited
	}
	providerID := ""
	modelID := ""
	var saved *bool
	if record != nil {
		providerID = strings.TrimSpace(record.Metadata.ModelProvider)
		modelID = strings.TrimSpace(record.Metadata.Model)
		saved = record.Metadata.DaybreakEnabled
	}
	if providerID != "" && providerID != modelpkg.OpenAIProviderID {
		return inherited, nil
	}
	info := c.router.modelInfoForRuntime(modelID)
	if saved != nil {
		return helperDaybreakSelectProgram(info, modelpkg.SavedDaybreakChoiceFrom(saved))
	}
	if hasIntent && intent.choice != modelpkg.SavedDaybreakChoiceUnset {
		accountID, eligible := c.router.helperDaybreakOwnerForParams(activeTurnParams(c.router, c.parentID))
		if !eligible || accountID != intent.accountID {
			return "", errors.New(helperDaybreakAccountChanged)
		}
		program, err := helperDaybreakSelectProgram(info, intent.choice)
		if err != nil {
			return "", err
		}
		// Rust #67965: a helper that inherits the parent's saved choice keeps the
		// account-bound program the parent resolved when its own model carries no
		// catalog metadata to select from.
		if program == "" && intent.parentBound && helperDaybreakCatalogLacksPrograms(info) {
			return inherited, nil
		}
		return program, nil
	}
	return helperDaybreakAdaptInherited(info, inherited), nil
}

// recordSpawnHelperDaybreakIntent captures the parent's saved choice for a new
// native helper. A failed metadata read is returned when the parent had no
// explicit program, so the child is not silently started without its choice.
func (c *runtimeAgentController) recordSpawnHelperDaybreakIntent(threadID string) error {
	if !c.helperDaybreakPropagationEnabled() {
		return nil
	}
	intent := helperDaybreakIntent{inherited: c.cyberAccessProgram}
	intent.accountID, _ = c.router.helperDaybreakOwnerForParams(activeTurnParams(c.router, c.parentID))
	if resolution, ok := c.router.helperDaybreakResolutionForTurn(c.parentID, c.parentTurnID); ok {
		// The automatic goal already resolved the thread setting for this
		// turn. A picker change while the goal is running affects the next
		// turn, while its child receives this goal's exact choice.
		intent.choice = resolution.choice
		intent.accountID = resolution.accountID
		if resolution.program != "" {
			intent.inherited = resolution.program
			intent.parentBound = true
		}
		c.router.recordHelperDaybreakIntent(threadID, intent)
		return nil
	}
	if parent, err := c.router.threadRecord(session.ThreadID(c.parentID), false, false); err == nil && parent != nil {
		if parent.Metadata.DaybreakEnabled != nil {
			intent.choice = modelpkg.SavedDaybreakChoiceFrom(parent.Metadata.DaybreakEnabled)
		}
	} else if err != nil && strings.TrimSpace(c.cyberAccessProgram) == "" {
		return fmt.Errorf("Could not read the Daybreak preference for thread %s: %v", c.parentID, err)
	}
	intent.parentBound = c.parentHelperDaybreakProgramBound(intent)
	c.router.recordHelperDaybreakIntent(threadID, intent)
	return nil
}

// parentHelperDaybreakProgramBound mirrors Rust's InheritedProgram::from_turn:
// the parent's program may stand in for a child model without catalog metadata
// only when the parent turn resolved it from its own saved intent. A program the
// turn request selected explicitly has independent, turn-scoped semantics.
func (c *runtimeAgentController) parentHelperDaybreakProgramBound(intent helperDaybreakIntent) bool {
	if strings.TrimSpace(intent.inherited) == "" || intent.choice == modelpkg.SavedDaybreakChoiceUnset {
		return false
	}
	active := c.router.threads.ActiveTurn(c.parentID)
	if active == nil || active.Params == nil {
		return false
	}
	return active.Params.CyberAccessProgram == nil
}

// helperDaybreakCatalogLacksPrograms reports a model the catalog did not
// describe, so no saved choice can select a program from it.
func helperDaybreakCatalogLacksPrograms(info *modelpkg.ModelInfo) bool {
	return info == nil || info.AvailableAccessPrograms == nil || len(info.AvailableAccessPrograms.Cyber) == 0
}

func activeTurnParams(router *RuntimeRouter, threadID string) *turn.TurnStartParams {
	if router == nil || router.threads == nil {
		return nil
	}
	if active := router.threads.ActiveTurn(threadID); active != nil {
		return active.Params
	}
	return nil
}

// helperDaybreakModelSlug reports the model a saved choice had to be checked
// against.
func helperDaybreakModelSlug(info *modelpkg.ModelInfo) string {
	if info == nil {
		return ""
	}
	return strings.TrimSpace(info.Slug)
}
