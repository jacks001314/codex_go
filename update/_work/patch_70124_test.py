import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

path = "turn/late_steer_recheck_like_rust_test.go"

replace_once(path,
"""import (
	"context"
	"testing"

	"codex_go/model"
	"codex_go/tool"
)""",
"""import (
	"context"
	"sync"
	"testing"

	"codex_go/model"
	"codex_go/tool"
)""")

replace_once(path,
"""		// The second iteration's preparation is where the steer lands, after
		// that iteration already drained an empty queue.
		PreSamplingValidation: func(_ context.Context, iteration int) error {
			if iteration == 1 {
				if err := mailbox.Enqueue(&SteerEnqueueParams{
					ThreadID:   "t1",
					TurnID:     "turn-1",
					InputItems: []any{queuedUserMessage("change course")},
				}); err != nil {
					return err
				}
			}
			return nil
		},""",
"""		// The second iteration's preparation is where the steer lands, after
		// that iteration already drained an empty queue. The retry re-runs the
		// same iteration, so the steer is queued exactly once.
		PreSamplingValidation: func(_ context.Context, iteration int) error {
			if iteration != 1 || steered {
				return nil
			}
			steered = true
			return mailbox.Enqueue(&SteerEnqueueParams{
				ThreadID:   "t1",
				TurnID:     "turn-1",
				InputItems: []any{queuedUserMessage("change course")},
			})
		},""")

replace_once(path,
"""	runtime := newLateSteerRuntime(t, agent, mailbox, true)

	result, err := runtime.Run(context.Background(), &AgentLoopRequest{""",
"""	runtime := newLateSteerRuntime(t, agent, mailbox, true)
	steered := false

	result, err := runtime.Run(context.Background(), &AgentLoopRequest{""")

replace_once(path,
"""	runtime := newLateSteerRuntime(t, agent, mailbox, false)

	result, err := runtime.Run(context.Background(), &AgentLoopRequest{
		Prompt:       "do some work",
		ThreadID:     "t1",
		TurnID:       "turn-1",
		SteerMailbox: mailbox,
		PreSamplingValidation: func(_ context.Context, iteration int) error {
			if iteration == 1 {
				if err := mailbox.Enqueue(&SteerEnqueueParams{
					ThreadID:   "t1",
					TurnID:     "turn-1",
					InputItems: []any{queuedUserMessage("change course")},
				}); err != nil {
					return err
				}
			}
			return nil
		},
	})""",
"""	runtime := newLateSteerRuntime(t, agent, mailbox, false)
	var once sync.Once

	result, err := runtime.Run(context.Background(), &AgentLoopRequest{
		Prompt:       "do some work",
		ThreadID:     "t1",
		TurnID:       "turn-1",
		SteerMailbox: mailbox,
		PreSamplingValidation: func(_ context.Context, iteration int) error {
			if iteration != 1 {
				return nil
			}
			var enqueueErr error
			once.Do(func() {
				enqueueErr = mailbox.Enqueue(&SteerEnqueueParams{
					ThreadID:   "t1",
					TurnID:     "turn-1",
					InputItems: []any{queuedUserMessage("change course")},
				})
			})
			return enqueueErr
		},
	})""")
print("done")
