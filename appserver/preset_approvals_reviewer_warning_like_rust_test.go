package appserver

import (
	"os"
	"path/filepath"
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

func TestProbePresetReviewerFallbackWarning(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte("allowed_approvals_reviewers = [\"user\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		ThreadExtras: NewThreadExtraService(),
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
		Models:       model.NewModelService(nil),
		DefaultCWD:   home,
	})
	router.SetNotificationSink(sink)
	autoReview := string(config.ApprovalsReviewerAutoReview)
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:               home,
		ApprovalsReviewer: &autoReview,
	}))
	if start.Error != nil {
		t.Fatalf("thread start error = %+v", start.Error)
	}
	response := start.Result.(*ThreadStartResponse)
	if response.ApprovalsReviewer != nil {
		t.Logf("reviewer = %q", *response.ApprovalsReviewer)
	}
	for _, n := range sink.List() {
		t.Logf("notification %s %+v", n.Method, n.Params)
	}
	if len(sink.List()) == 0 {
		t.Fatal("no config warning emitted for the constrained reviewer")
	}
}
