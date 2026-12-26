package appserver

import (
	"strings"
	"time"

	"codex_go/auth"
	"codex_go/model"
	"codex_go/rollout"
)

// responsesRateLimitToAuth mirrors Rust's conversion from the core wire
// snapshot into app-server v2's RateLimitSnapshot.
func responsesRateLimitToAuth(snapshot model.ResponsesRateLimitSnapshot) auth.RateLimitSnapshot {
	limitID := "codex"
	if snapshot.HasLimitID {
		limitID = strings.TrimSpace(snapshot.LimitID)
	} else if strings.TrimSpace(snapshot.LimitID) != "" {
		limitID = strings.TrimSpace(snapshot.LimitID)
	}
	return auth.RateLimitSnapshot{
		LimitID:              stringPtrAllowEmpty(limitID),
		LimitName:            nullableStringPtrAllowEmpty(snapshot.LimitName),
		NormalModelSlug:      nullableStringPtrAllowEmpty(snapshot.NormalModelSlug),
		Primary:              responsesRateLimitWindowToAuth(snapshot.Primary),
		Secondary:            responsesRateLimitWindowToAuth(snapshot.Secondary),
		Credits:              responsesCreditsToAuth(snapshot.Credits),
		IndividualLimit:      responsesSpendControlToAuth(snapshot.IndividualLimit),
		SpendControlReached:  cloneBoolPtr(snapshot.SpendControlReached),
		PlanType:             responsesPlanTypeToAuth(snapshot.PlanType),
		RateLimitReachedType: responsesRateLimitReachedTypeToAuth(snapshot.RateLimitReachedType),
	}
}

func responsesRateLimitWindowToAuth(window *model.ResponsesRateLimitWindow) *auth.RateLimitWindow {
	if window == nil {
		return nil
	}
	return &auth.RateLimitWindow{
		UsedPercent:        roundedRateLimitPercent(window.UsedPercent),
		WindowDurationMins: cloneInt64PtrAppserver(window.WindowDurationMins),
		ResetsAt:           cloneInt64PtrAppserver(window.ResetsAt),
	}
}

func responsesCreditsToAuth(credits *model.ResponsesCreditsSnapshot) *auth.CreditsSnapshot {
	if credits == nil {
		return nil
	}
	return &auth.CreditsSnapshot{
		HasCredits: credits.HasCredits,
		Unlimited:  credits.Unlimited,
		Balance:    cloneStringPtrAppserver(credits.Balance),
	}
}

func responsesSpendControlToAuth(snapshot *model.ResponsesSpendControlSnapshot) *auth.SpendControlLimitSnapshot {
	if snapshot == nil {
		return nil
	}
	unit := auth.SpendControlUnitCredit
	if strings.EqualFold(strings.TrimSpace(snapshot.Unit), string(auth.SpendControlUnitUSD)) {
		unit = auth.SpendControlUnitUSD
	}
	return &auth.SpendControlLimitSnapshot{
		Unit:             unit,
		Limit:            snapshot.Limit,
		Used:             snapshot.Used,
		RemainingPercent: snapshot.RemainingPercent,
		ResetsAt:         snapshot.ResetsAt,
	}
}

func responsesPlanTypeToAuth(value string) *auth.PlanType {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	normalized := auth.PlanTypeFromString(strings.TrimSpace(value))
	return &normalized
}

func responsesRateLimitReachedTypeToAuth(value string) *auth.RateLimitReachedType {
	switch strings.TrimSpace(value) {
	case string(auth.RateLimitReached):
		typed := auth.RateLimitReached
		return &typed
	case string(auth.WorkspaceOwnerCreditsDepleted):
		typed := auth.WorkspaceOwnerCreditsDepleted
		return &typed
	case string(auth.WorkspaceMemberCreditsDepleted):
		typed := auth.WorkspaceMemberCreditsDepleted
		return &typed
	case string(auth.WorkspaceOwnerUsageLimitReached):
		typed := auth.WorkspaceOwnerUsageLimitReached
		return &typed
	case string(auth.WorkspaceMemberUsageLimitReached):
		typed := auth.WorkspaceMemberUsageLimitReached
		return &typed
	default:
		return nil
	}
}

// mergeAuthRateLimitSnapshot mirrors Rust SessionState::set_rate_limits: only
// credits, individual_limit, spend_control_reached and plan_type are inherited
// from the previous snapshot. Primary/secondary, names and reached type are
// intentionally replaced wholesale.
func mergeAuthRateLimitSnapshot(previous auth.RateLimitSnapshot, next auth.RateLimitSnapshot) auth.RateLimitSnapshot {
	if next.LimitID == nil {
		value := "codex"
		next.LimitID = &value
	}
	if next.Credits == nil {
		next.Credits = cloneAuthCredits(previous.Credits)
	}
	if next.IndividualLimit == nil {
		next.IndividualLimit = cloneAuthSpend(previous.IndividualLimit)
	}
	if next.SpendControlReached == nil {
		next.SpendControlReached = cloneBoolPtr(previous.SpendControlReached)
	}
	if next.PlanType == nil {
		next.PlanType = clonePlanType(previous.PlanType)
	}
	return cloneAppRateLimitSnapshot(next)
}

func clonePlanType(value *auth.PlanType) *auth.PlanType {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// authRateLimitToRolloutMap mirrors Rust protocol::protocol::RateLimitSnapshot
// serialization for rollout token_count.rate_limits.
func authRateLimitToRolloutMap(snapshot auth.RateLimitSnapshot) map[string]any {
	var limitID any
	if snapshot.LimitID != nil {
		limitID = *snapshot.LimitID
	}
	out := map[string]any{
		"limit_id":                limitID,
		"limit_name":              nullableExactStringPtr(snapshot.LimitName),
		"primary":                 authRateLimitWindowToRollout(snapshot.Primary),
		"secondary":               authRateLimitWindowToRollout(snapshot.Secondary),
		"credits":                 authCreditsToRollout(snapshot.Credits),
		"individual_limit":        authSpendToRollout(snapshot.IndividualLimit),
		"spend_control_reached":   nullableBoolPtr(snapshot.SpendControlReached),
		"plan_type":               nullablePlanType(snapshot.PlanType),
		"rate_limit_reached_type": nullableRateLimitReachedType(snapshot.RateLimitReachedType),
	}
	if snapshot.NormalModelSlug != nil && *snapshot.NormalModelSlug != "" {
		out["normal_model_slug"] = *snapshot.NormalModelSlug
	}
	return out
}

func authRateLimitWindowToRollout(window *auth.RateLimitWindow) any {
	if window == nil {
		return nil
	}
	windowMins := any(nil)
	if window.WindowDurationMins != nil {
		windowMins = *window.WindowDurationMins
	}
	resetsAt := any(nil)
	if window.ResetsAt != nil {
		resetsAt = *window.ResetsAt
	}
	return map[string]any{
		"used_percent":   float64(window.UsedPercent),
		"window_minutes": windowMins,
		"resets_at":      resetsAt,
	}
}

func authCreditsToRollout(credits *auth.CreditsSnapshot) any {
	if credits == nil {
		return nil
	}
	return map[string]any{
		"has_credits": credits.HasCredits,
		"unlimited":   credits.Unlimited,
		"balance":     nullableExactStringPtr(credits.Balance),
	}
}

func authSpendToRollout(spend *auth.SpendControlLimitSnapshot) any {
	if spend == nil {
		return nil
	}
	unit := string(spend.Unit)
	if unit == "" {
		unit = string(auth.SpendControlUnitCredit)
	}
	return map[string]any{
		"unit":              unit,
		"limit":             spend.Limit,
		"used":              spend.Used,
		"remaining_percent": spend.RemainingPercent,
		"resets_at":         spend.ResetsAt,
	}
}

func nullableString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func nullableStringPtr(value *string) any {
	if value == nil {
		return nil
	}
	return nullableString(*value)
}

func nullableExactStringPtr(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func stringPtrAllowEmpty(value string) *string {
	return &value
}

func nullableStringPtrAllowEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func cloneStringPtrAllowEmpty(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func nullableBoolPtr(value *bool) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullablePlanType(value *auth.PlanType) any {
	if value == nil || strings.TrimSpace(string(*value)) == "" {
		return nil
	}
	return string(*value)
}

func nullableRateLimitReachedType(value *auth.RateLimitReachedType) any {
	if value == nil || strings.TrimSpace(string(*value)) == "" {
		return nil
	}
	return string(*value)
}

func responseRateLimitToAppNotification(snapshot auth.RateLimitSnapshot) AccountRateLimitsUpdatedNotification {
	return AccountRateLimitsUpdatedNotification{RateLimits: cloneAppRateLimitSnapshot(snapshot)}
}

func (r *RuntimeRouter) applyRuntimeRateLimits(threadID string, turnID string, incoming *model.ResponsesRateLimitSnapshot) auth.RateLimitSnapshot {
	merged := r.applyRuntimeRateLimitsWithoutRecorder(threadID, incoming)
	if rec := r.activeTurnRecorder(strings.TrimSpace(threadID), turnID); rec != nil {
		rec.recordRateLimits(merged)
	}
	return merged
}

func (r *RuntimeRouter) applyRuntimeRateLimitsWithoutRecorder(threadID string, incoming *model.ResponsesRateLimitSnapshot) auth.RateLimitSnapshot {
	if r == nil || incoming == nil || strings.TrimSpace(threadID) == "" {
		return auth.RateLimitSnapshot{}
	}
	threadID = strings.TrimSpace(threadID)
	next := responsesRateLimitToAuth(*incoming)
	r.rateLimitMu.Lock()
	if r.latestRateLimits == nil {
		r.latestRateLimits = map[string]auth.RateLimitSnapshot{}
	}
	merged := mergeAuthRateLimitSnapshot(r.latestRateLimits[threadID], next)
	r.latestRateLimits[threadID] = merged
	r.rateLimitMu.Unlock()
	return cloneAppRateLimitSnapshot(merged)
}

func (r *RuntimeRouter) latestRuntimeRateLimits(threadID string) (auth.RateLimitSnapshot, bool) {
	if r == nil {
		return auth.RateLimitSnapshot{}, false
	}
	r.rateLimitMu.Lock()
	defer r.rateLimitMu.Unlock()
	snapshot, ok := r.latestRateLimits[strings.TrimSpace(threadID)]
	if !ok {
		return auth.RateLimitSnapshot{}, false
	}
	return cloneAppRateLimitSnapshot(snapshot), true
}

func (r *RuntimeRouter) forgetRuntimeRateLimits(threadID string) {
	if r == nil {
		return
	}
	r.rateLimitMu.Lock()
	delete(r.latestRateLimits, strings.TrimSpace(threadID))
	r.rateLimitMu.Unlock()
}

func (r *RuntimeRouter) notifyRateLimitsUpdated(snapshot auth.RateLimitSnapshot) {
	if r == nil {
		return
	}
	r.notify(NotificationAccountRateLimitsUpdated, &AccountRateLimitsUpdatedNotification{
		RateLimits: cloneAppRateLimitSnapshot(snapshot),
	})
}

func (r *RuntimeRouter) activeTurnRecorder(threadID string, turnID string) *appTurnItemRecorder {
	if r == nil || r.threads == nil {
		return nil
	}
	r.threads.turnsMu.Lock()
	defer r.threads.turnsMu.Unlock()
	active := r.threads.active[strings.TrimSpace(threadID)]
	if active == nil || strings.TrimSpace(turnID) != "" && active.TurnID != strings.TrimSpace(turnID) {
		return nil
	}
	return active.Recorder
}

func (r *RuntimeRouter) flushRuntimeRateLimits(threadID string) {
	if r == nil {
		return
	}
	if rec := r.activeTurnRecorder(threadID, ""); rec != nil {
		rec.flushTokenCount("", nil)
		return
	}
	snapshot, ok := r.latestRuntimeRateLimits(threadID)
	if !ok {
		return
	}
	now := time.Now().UTC()
	_ = r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTokenCount(nil, authRateLimitToRolloutMap(snapshot), now)
	})
	r.notifyRateLimitsUpdated(snapshot)
}

func cloneAuthCredits(credits *auth.CreditsSnapshot) *auth.CreditsSnapshot {
	if credits == nil {
		return nil
	}
	cloned := *credits
	cloned.Balance = cloneStringPtrAppserver(credits.Balance)
	return &cloned
}

func cloneAuthSpend(spend *auth.SpendControlLimitSnapshot) *auth.SpendControlLimitSnapshot {
	if spend == nil {
		return nil
	}
	cloned := *spend
	return &cloned
}

func cloneAppRateLimitSnapshot(snapshot auth.RateLimitSnapshot) auth.RateLimitSnapshot {
	snapshot.LimitID = cloneStringPtrAllowEmpty(snapshot.LimitID)
	snapshot.LimitName = cloneStringPtrAllowEmpty(snapshot.LimitName)
	snapshot.NormalModelSlug = cloneStringPtrAllowEmpty(snapshot.NormalModelSlug)
	if snapshot.Primary != nil {
		cloned := *snapshot.Primary
		cloned.WindowDurationMins = cloneInt64PtrAppserver(snapshot.Primary.WindowDurationMins)
		cloned.ResetsAt = cloneInt64PtrAppserver(snapshot.Primary.ResetsAt)
		snapshot.Primary = &cloned
	}
	if snapshot.Secondary != nil {
		cloned := *snapshot.Secondary
		cloned.WindowDurationMins = cloneInt64PtrAppserver(snapshot.Secondary.WindowDurationMins)
		cloned.ResetsAt = cloneInt64PtrAppserver(snapshot.Secondary.ResetsAt)
		snapshot.Secondary = &cloned
	}
	snapshot.Credits = cloneAuthCredits(snapshot.Credits)
	snapshot.IndividualLimit = cloneAuthSpend(snapshot.IndividualLimit)
	snapshot.SpendControlReached = cloneBoolPtr(snapshot.SpendControlReached)
	snapshot.PlanType = clonePlanType(snapshot.PlanType)
	if snapshot.RateLimitReachedType != nil {
		value := *snapshot.RateLimitReachedType
		snapshot.RateLimitReachedType = &value
	}
	return snapshot
}

func (r *RuntimeRouter) runtimeRolloutPath(threadID string) (string, error) {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return "", nil
	}
	home := r.rolloutHome()
	if strings.TrimSpace(home) == "" {
		return "", nil
	}
	path, err := rollout.FindThreadPath(home, strings.TrimSpace(threadID), false)
	if err == nil {
		return path, nil
	}
	return rollout.FindThreadPath(home, strings.TrimSpace(threadID), true)
}
