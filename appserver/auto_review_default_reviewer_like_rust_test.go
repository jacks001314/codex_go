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

// Rust #66480: an unset approvals reviewer defaults to manual review even for
// otherwise auto-review-eligible sessions. Auto review requires an explicit
// selection or a managed requirement.
func TestTurnApprovalsReviewerDefaultsLikeRust(t *testing.T) {
	eligible := func() *config.Config {
		return &config.Config{Values: map[string]any{
			"approval_policy": "on-request",
			"sandbox_mode":    "workspace-write",
			"features":        map[string]any{"guardian_approval": true},
		}}
	}
	for _, tc := range []struct {
		name   string
		cfg    *config.Config
		params *turn.TurnStartParams
		want   string
	}{
		{
			name: "eligible session still defaults to manual review",
			cfg:  eligible(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "granular approval policy still defaults to manual review",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["approval_policy"] = "granular"
				return cfg
			}(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "explicit manual reviewer wins",
			cfg:  eligible(),
			params: &turn.TurnStartParams{
				ApprovalsReviewer: stringPtr(string(config.ApprovalsReviewerUser)),
			},
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "guardian_approval disabled falls back to manual review",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["features"] = map[string]any{"guardian_approval": false}
				return cfg
			}(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "approval policy that never routes to Guardian stays manual",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["approval_policy"] = "never"
				return cfg
			}(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "uses_trusted approval policy stays manual",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["approval_policy"] = "unless-trusted"
				return cfg
			}(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			// Rust's sandbox_mode_requirement_for_permission_profile maps a
			// profile whose only grants are reads to ReadOnly, so it is not
			// eligible however the profile was selected.
			name: "custom profile with only read grants stays manual",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["permissions"] = map[string]any{
					"dev": map[string]any{"filesystem": map[string]any{":root": "read"}},
				}
				return cfg
			}(),
			params: &turn.TurnStartParams{Permissions: stringPtr("dev")},
			want:   string(config.ApprovalsReviewerUser),
		},
		{
			// A disabled full-access profile maps to DangerFullAccess, not
			// WorkspaceWrite.
			name:   "full access permissions stay manual",
			cfg:    eligible(),
			params: &turn.TurnStartParams{Permissions: stringPtr(":danger-full-access")},
			want:   string(config.ApprovalsReviewerUser),
		},
		{
			name: "read-only permissions stay manual",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["sandbox_mode"] = "read-only"
				return cfg
			}(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "non OpenAI provider stays manual",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["model_provider"] = "custom"
				return cfg
			}(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "managed allow-list without auto_review keeps its default",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Requirements = &config.ConfigRequirements{
					AllowedApprovalsReviewers: []config.ApprovalsReviewer{config.ApprovalsReviewerUser},
				}
				return cfg
			}(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "explicit manual reviewer is preserved",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["approvals_reviewer"] = string(config.ApprovalsReviewerUser)
				cfg.Requirements = &config.ConfigRequirements{
					AllowedApprovalsReviewers: []config.ApprovalsReviewer{
						config.ApprovalsReviewerUser,
						config.ApprovalsReviewerAutoReview,
					},
				}
				return cfg
			}(),
			want: string(config.ApprovalsReviewerUser),
		},
		{
			name: "explicit auto review override wins",
			cfg:  eligible(),
			params: &turn.TurnStartParams{
				ApprovalsReviewer: stringPtr(string(config.ApprovalsReviewerAutoReview)),
			},
			want: string(config.ApprovalsReviewerAutoReview),
		},
		{
			name: "explicit reviewer inside the allow-list is preserved",
			cfg: func() *config.Config {
				cfg := eligible()
				cfg.Values["approvals_reviewer"] = string(config.ApprovalsReviewerGuardianSubagent)
				cfg.Requirements = &config.ConfigRequirements{
					AllowedApprovalsReviewers: []config.ApprovalsReviewer{
						config.ApprovalsReviewerUser,
						config.ApprovalsReviewerGuardianSubagent,
					},
				}
				return cfg
			}(),
			want: string(config.ApprovalsReviewerGuardianSubagent),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := turnApprovalsReviewerForTurn(tc.cfg, tc.params); got != tc.want {
				t.Fatalf("approvals reviewer = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestThreadStartDefaultsApprovalsReviewerLikeRust covers Rust #66480's
// thread-start behavior: the served default is manual review and an explicit
// auto-review override still wins.
func TestThreadStartDefaultsApprovalsReviewerLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		ThreadExtras: NewThreadExtraService(),
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
		Models:       model.NewModelService(nil),
		DefaultCWD:   home,
	})
	sessionConfig := map[string]any{"features.guardian_approval": true}
	workspace := ":workspace"
	start := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:         home,
		Config:      sessionConfig,
		Permissions: &workspace,
	}))
	if start.Error != nil {
		t.Fatalf("thread start error = %+v", start.Error)
	}
	defaulted := start.Result.(*ThreadStartResponse)
	if defaulted.ApprovalsReviewer == nil || *defaulted.ApprovalsReviewer != string(config.ApprovalsReviewerUser) {
		t.Fatalf("default approvals reviewer = %v", defaulted.ApprovalsReviewer)
	}

	autoReview := string(config.ApprovalsReviewerAutoReview)
	overridden := router.Handle(requestWithParams(t, IntID(2), MethodThreadStart, ThreadStartParams{
		CWD:               home,
		Config:            sessionConfig,
		Permissions:       &workspace,
		ApprovalsReviewer: &autoReview,
	}))
	if overridden.Error != nil {
		t.Fatalf("thread start error = %+v", overridden.Error)
	}
	response := overridden.Result.(*ThreadStartResponse)
	if response.ApprovalsReviewer == nil || *response.ApprovalsReviewer != autoReview {
		t.Fatalf("auto-review approvals reviewer = %v", response.ApprovalsReviewer)
	}
}
