package recap

import (
	"codex_go/rollout"
	"testing"
	"time"
)

func TestAccountScopeAndTimezone(t *testing.T) {
	h := &rollout.SessionMeta{AccountScoped: true, CreatorUserID: "u", CreatorAccountID: "a"}
	p := rollout.RolloutFileName{ThreadID: "t", RolloutID: "t"}
	if !accountIncludes(Account{UserID: "u", AccountID: "a"}, h, p, nil, map[string]*rollout.SessionMeta{}) {
		t.Fatal("matching account excluded")
	}
	if accountIncludes(Account{UserID: "other", AccountID: "a"}, h, p, nil, map[string]*rollout.SessionMeta{}) {
		t.Fatal("other account included")
	}
	at := time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC)
	old := time.Local
	time.Local = time.FixedZone("UTC-2", -2*3600)
	defer func() { time.Local = old }()
	if got := dateInLocal(at); got.Year() != 2025 {
		t.Fatalf("local date = %v", got)
	}
}
