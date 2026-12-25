import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

path = "turn/agent_loop.go"

replace_once(path,
"""		var steer *SteerDrainResult
		var steerErr error
		if workBudgetAllowsNewWork(request) {
			steer, steerErr = drainSteerChecked(l.steerMailbox, request)
			if steerErr != nil {
				return nil, steerErr
			}
		}
""",
"""		var steer *SteerDrainResult
		var steerErr error
		canTakeInput := workBudgetAllowsNewWork(request)
		if canTakeInput {
			steer, steerErr = drainSteerChecked(l.steerMailbox, request)
			if steerErr != nil {
				return nil, steerErr
			}
		}
		drainedInput := steer != nil && len(steer.InputItems) > 0
""")

replace_once(path,
"""		sampling := timing.BeginSampling(l.now(), l.turnMetrics)
""",
"""		// Rust #48135: an instant-interrupt sampling request owns a preemption
		// signal whose watcher cancels it as soon as the turn's queued input
		// holds a user message. The signal reaches every code-mode call this
		// request issues through the step context, including calls received later
		// in the same response.
		stepPreempt, stopStepPreempt := l.dispatcher.BeginStepPreempt(l.steerMailbox)
		// Rust #70124 (StepSelection::AfterSteerCheck): a steer can arrive after
		// the queue was drained but while the step was still being prepared. Only
		// a continuation whose drain left nothing behind rechecks for one, so the
		// opening prompt is always sent first: even a context-only opener must
		// send its prompt before a late steer can end the turn.
		if stepPreempt != nil && iteration > 0 && canTakeInput && !drainedInput && stepPreempt.Cancelled() {
			// Pick up the steer before opening a request that would be
			// interrupted immediately. Nothing was sent, so the abandoned attempt
			// must not consume an iteration.
			if stopStepPreempt != nil {
				stopStepPreempt()
			}
			iteration--
			continue
		}
		sampling := timing.BeginSampling(l.now(), l.turnMetrics)
""")

replace_once(path,
"""		// Rust #48135: an instant-interrupt sampling request owns a preemption
		// signal whose watcher cancels it as soon as the turn's queued input
		// holds a user message. The signal reaches every code-mode call this
		// request issues through the step context, including calls received later
		// in the same response.
		stepPreempt, stopStepPreempt := l.dispatcher.BeginStepPreempt(l.steerMailbox)
		if stepPreempt != nil {
			stepCtx = tool.WithCodeModePreempt(stepCtx, stepPreempt)
		}
""",
"""		if stepPreempt != nil {
			stepCtx = tool.WithCodeModePreempt(stepCtx, stepPreempt)
		}
""")

print("done")
