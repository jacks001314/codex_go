package auth

import "testing"

// TestWorkloadIdentityStatusMatchesRust covers the three `login status` blocks
// Rust snapshots in cli/src/login_status_tests.rs (#65317).
func TestWorkloadIdentityStatusMatchesRust(t *testing.T) {
	cases := []struct {
		name    string
		account *WorkloadIdentityAccount
		want    string
	}{
		{
			name: "chatgpt with email",
			account: &WorkloadIdentityAccount{
				Product:     WorkloadIdentityProductChatGPT,
				UserID:      "user-one",
				WorkspaceID: "workspace-one",
				Email:       "service@example.com",
				HasEmail:    true,
			},
			want: "Logged in using workload identity\nChatGPT principal ID: user-one\nWorkspace ID: workspace-one\nAccount email: service@example.com",
		},
		{
			name: "chatgpt without email",
			account: &WorkloadIdentityAccount{
				Product:     WorkloadIdentityProductChatGPT,
				UserID:      "user-one",
				WorkspaceID: "workspace-one",
			},
			want: "Logged in using workload identity\nChatGPT principal ID: user-one\nWorkspace ID: workspace-one",
		},
		{
			name: "api service account",
			account: &WorkloadIdentityAccount{
				Product:   WorkloadIdentityProductAPI,
				UserID:    "service-account-one",
				ProjectID: "project-one",
			},
			want: "Logged in using workload identity\nAPI service account ID: service-account-one\nAPI project ID: project-one",
		},
		{
			name: "unknown account keeps the generic line",
			want: "Logged in using workload identity",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := WorkloadIdentityStatus(testCase.account); got != testCase.want {
				t.Fatalf("status = %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestWorkloadIdentityAccountFromAuthMatchesRust covers the cached metadata
// read: API exchanges report their service account and project, ChatGPT
// exchanges report the principal and workspace, and incomplete metadata keeps
// the generic status line.
func TestWorkloadIdentityAccountFromAuthMatchesRust(t *testing.T) {
	api, ok := WorkloadIdentityAccountFromAuth(&AuthDotJSON{
		AuthMode: "apikey",
		WorkloadIdentity: &WorkloadIdentityAPIMetadata{
			UserID:       "service-account-one",
			APIProjectID: "project-one",
		},
	})
	if !ok || api.Product != WorkloadIdentityProductAPI || api.UserID != "service-account-one" || api.ProjectID != "project-one" {
		t.Fatalf("api account = (%+v, %v)", api, ok)
	}
	if _, ok := WorkloadIdentityAccountFromAuth(&AuthDotJSON{
		AuthMode:         "apikey",
		WorkloadIdentity: &WorkloadIdentityAPIMetadata{UserID: "service-account-one"},
	}); ok {
		t.Fatal("an API account without a project must not report details")
	}

	chatgpt, ok := WorkloadIdentityAccountFromAuth(&AuthDotJSON{
		AuthMode: "chatgptAuthTokens",
		Tokens: map[string]any{
			"user_id":    "user-one",
			"account_id": "workspace-one",
			"email":      "service@example.com",
		},
	})
	if !ok || chatgpt.Product != WorkloadIdentityProductChatGPT || chatgpt.UserID != "user-one" ||
		chatgpt.WorkspaceID != "workspace-one" || !chatgpt.HasEmail || chatgpt.Email != "service@example.com" {
		t.Fatalf("chatgpt account = (%+v, %v)", chatgpt, ok)
	}
	noEmail, ok := WorkloadIdentityAccountFromAuth(&AuthDotJSON{
		AuthMode: "chatgptAuthTokens",
		Tokens: map[string]any{
			"user_id":    "user-one",
			"account_id": "workspace-one",
		},
	})
	if !ok || noEmail.HasEmail {
		t.Fatalf("chatgpt account without email = (%+v, %v)", noEmail, ok)
	}
	if _, ok := WorkloadIdentityAccountFromAuth(&AuthDotJSON{
		AuthMode: "chatgptAuthTokens",
		Tokens:   map[string]any{"account_id": "workspace-one"},
	}); ok {
		t.Fatal("a ChatGPT account without a principal must not report details")
	}
}
