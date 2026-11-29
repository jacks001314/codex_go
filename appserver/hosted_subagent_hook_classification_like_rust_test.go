package appserver

import (
	"testing"

	"codex_go/session"
)

func TestLifecycleSubagentHookContextClassifiesHostedWorkerLikeRust(t *testing.T) {
	tests := []struct {
		name   string
		record *session.Record
		want   bool
	}{
		{
			name: "hosted worker",
			record: &session.Record{ID: "worker", SessionID: "root", Metadata: session.Metadata{
				Source: string(SessionSourceAppServer), ThreadSource: string(ThreadSourceSubagent),
			}},
			want: true,
		},
		{
			name: "ordinary host thread with inherited session",
			record: &session.Record{ID: "fork", SessionID: "root", Metadata: session.Metadata{
				Source: string(SessionSourceAppServer), ThreadSource: string(ThreadSourceUser),
			}},
		},
		{
			name: "thread spawned worker",
			record: &session.Record{ID: "spawned", SessionID: "spawned", Metadata: session.Metadata{
				Source: string(ThreadSourceKindSubAgentThreadSpawn),
			}},
			want: true,
		},
		{
			name: "synthetic review",
			record: &session.Record{ID: "review", SessionID: "root", Metadata: session.Metadata{
				Source: "subagent_review", ThreadSource: "subagentReview",
			}},
		},
		{
			name: "internal session",
			record: &session.Record{ID: "internal", SessionID: "root", Metadata: session.Metadata{
				Source: internalGuardianSessionSource, ThreadSource: string(ThreadSourceSubagent),
			}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			context := lifecycleSubagentHookContext(test.record)
			if got := context != nil; got != test.want {
				t.Fatalf("lifecycleSubagentHookContext() present = %v, want %v", got, test.want)
			}
		})
	}
}
